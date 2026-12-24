package integrations

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// DynamicValKnownProvider is an optional MockMemDb capability supplying known
// values from the open test's inbound request and the staged mock set (Rule 1).
// Stores that implement this interface (such as test doubles) provide O(1)
// known-value lookups directly into DynamicValOptions.
type DynamicValKnownProvider interface {
	// DynamicValKnownValue reports whether v came from outside (any recorded
	// answer or the open test's inbound request).
	DynamicValKnownValue(v string) bool
	// DynamicValRecordedValue reports whether v appears anywhere in the
	// recorded set of mocks (any mock, count >= 1).
	DynamicValRecordedValue(v string) bool
}

// DynamicValObservedChangingProvider is an optional MockMemDb capability
// reporting whether an explicit multi-round observation proved fieldName
// changing (Rule 3).
type DynamicValObservedChangingProvider interface {
	DynamicValObservedChanging(fieldName string) bool
}

type dynamicValCacheSlot struct{}

type originBuildFlight struct {
	done  chan struct{}
	known *dynamicval.KnownSet
	whole bool
}

// dynamicValSetCache caches the frozen hash-only origin index once per staged
// set (keyed by StagingEpochOf(db)), with single-flight deduplication across
// concurrent goroutines and per-build WhenRestaged invalidation so every
// restaging (2nd, 3rd, 4th, ...) drops the previous index cleanly.
type dynamicValSetCache struct {
	mu       sync.Mutex
	epoch    uint64
	built    bool
	known    *dynamicval.KnownSet
	inFlight map[uint64]*originBuildFlight
}

// invalidateIfStale clears the cached KnownSet whenever db's live staging epoch
// has moved, closed (0), or become uncacheable. Returns true if the cache was
// cleared (or is not currently built), and false if the cache is still valid
// for db's current epoch (e.g. a mid-epoch window slide that called
// letDerivedGo without advancing stagingEpoch).
func (c *dynamicValSetCache) invalidateIfStale(db MockMemDb) bool {
	cur, ok := StagingEpochOf(db)
	c.mu.Lock()
	if !c.built {
		c.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !KeptGeneration(cur) || cur != c.epoch {
		c.built = false
		c.known = nil
		c.mu.Unlock()
		return true
	}
	c.mu.Unlock()
	return false
}

type rootMockMemDbUnwrapper interface {
	RootMockMemDb() MockMemDb
}

func unwrapRootMockMemDb(db MockMemDb) MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		u, ok := cur.(rootMockMemDbUnwrapper)
		if !ok {
			break
		}
		next := u.RootMockMemDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// armWhenRestaged registers a WhenRestaged callback that releases the cached
// KnownSet when the staging epoch advances or closes, and re-arms itself if a
// mid-epoch letDerivedGo (e.g. per-test window slide) consumed the callback
// while the staging epoch stayed valid. Unwraps per-call wrappers (heldScope)
// to the underlying store so callbacks never retain per-call scopes, and guards
// against synchronous re-entrant re-arm inside WhenRestaged.
func (c *dynamicValSetCache) armWhenRestaged(db MockMemDb) {
	target := unwrapRootMockMemDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(target, dynamicValCacheSlot{}, func() {
		if !c.invalidateIfStale(target) && !inArm.Load() {
			c.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(target)
}

func (c *dynamicValSetCache) getOrBuild(db MockMemDb) (*dynamicval.KnownSet, bool) {
	epoch, hasEpoch := StagingEpochOf(db)
	if !hasEpoch || epoch == 0 || !KeptGeneration(epoch) {
		// Uncacheable epoch (closed, moved heldScope, or elsewhere view):
		// fail closed rather than caching a partial/stale index.
		return nil, false
	}

	c.mu.Lock()
	if c.built && c.epoch == epoch {
		ks := c.known
		c.mu.Unlock()
		return ks, ks != nil
	}
	if c.inFlight == nil {
		c.inFlight = make(map[uint64]*originBuildFlight)
	}
	if f, waiting := c.inFlight[epoch]; waiting {
		c.mu.Unlock()
		<-f.done
		return f.known, f.whole
	}
	f := &originBuildFlight{done: make(chan struct{})}
	c.inFlight[epoch] = f
	c.mu.Unlock()

	ks, whole := buildOriginIndex(db)
	epochAfter, okAfter := StagingEpochOf(db)
	if !whole || !okAfter || epochAfter != epoch || !KeptGeneration(epochAfter) {
		ks = nil
		whole = false
	}

	stored := false
	c.mu.Lock()
	f.known = ks
	f.whole = whole
	delete(c.inFlight, epoch)
	// Store ONLY if epoch is strictly greater than c.epoch (valid epochs start
	// at 1 and increase monotonically) so a lagging build can never regress
	// c.epoch backwards even after a newer epoch was already invalidated.
	if whole && ks != nil && epoch > c.epoch {
		c.epoch = epoch
		c.built = true
		c.known = ks
		stored = true
	}
	close(f.done)
	c.mu.Unlock()

	if stored {
		// Re-register WhenRestaged on EVERY stored build (never sync.Once)
		// because MockManager.letDerivedGo clears registered callbacks on each
		// restaging. armWhenRestaged uses the epoch-agnostic invalidateIfStale
		// check and re-arms across mid-epoch window slides so subsequent
		// restagings and Close() always release the cached KnownSet.
		c.armWhenRestaged(db)
	}
	return ks, whole
}

func alwaysKnownValue(string) bool { return true }

// DynamicValOriginIndex returns the frozen set-wide origin index and the open
// test's inbound origin index for db, along with whether a complete exact-mode
// index is available (in either exact serving or armed mock-replay exact
// matching). When complete is false, callers must fail closed.
func DynamicValOriginIndex(db MockMemDb) (setIdx *dynamicval.KnownSet, inboundIdx *dynamicval.KnownSet, complete bool) {
	if db == nil || !ExactMatching(db) {
		return nil, nil, false
	}
	inbound, unread := InboundOriginOf(db)
	if unread {
		return nil, nil, false
	}
	if v, ok := Keep(db, dynamicValCacheSlot{}, func() any { return &dynamicValSetCache{} }); ok {
		if cache, ok := v.(*dynamicValSetCache); ok && cache != nil {
			ks, whole := cache.getOrBuild(db)
			if !whole || ks == nil {
				return nil, nil, false
			}
			return ks, inbound, true
		}
	}
	// Store does not implement ParserKeep: build once without caching, still
	// requiring a complete exact-mode set.
	ks, whole := buildOriginIndex(db)
	if !whole || ks == nil {
		return nil, nil, false
	}
	return ks, inbound, true
}

// DynamicValOptions builds dynamicval.Options for a single parser match call
// from db and the candidate recording's recordedAt timestamp.
//
// In exact mode with a complete staged set index:
//   - IsKnownValue(v) returns true iff v came from outside (any recorded
//     ANSWER or the open test's INBOUND request). Values seen only in outgoing
//     requests return false ("made by the app").
//   - IsKnownRecordedValue(v) returns true iff v appeared anywhere in the
//     recorded set (any recorded request or answer, count >= 1).
//   - Now is read from the application's clock (and zone) at call arrival,
//     falling back to host wall time when unset.
//   - IsObservedChanging is populated ONLY when db explicitly implements
//     DynamicValObservedChangingProvider (no cross-call guessing).
//
// Fail-closed: when no complete index is available (nil db, store not in exact
// mode, older proxy without SetRecordedAll, moved staging, unread inbound
// request, or disk load error), both IsKnownValue and IsKnownRecordedValue
// return true so dynamicval refuses every diff and today's guards stay.
func DynamicValOptions(db MockMemDb, recordedAt time.Time) dynamicval.Options {
	opts := dynamicval.Options{
		RecordedAt: recordedAt,
		Now:        AppClockNow(db, time.Now()),
	}
	if db == nil {
		opts.IsKnownValue = alwaysKnownValue
		opts.IsKnownRecordedValue = alwaysKnownValue
		return opts
	}

	if ocp, ok := db.(DynamicValObservedChangingProvider); ok {
		opts.IsObservedChanging = ocp.DynamicValObservedChanging
	}

	if kp, ok := db.(DynamicValKnownProvider); ok {
		opts.IsKnownValue = kp.DynamicValKnownValue
		opts.IsKnownRecordedValue = kp.DynamicValRecordedValue
		return opts
	}

	setIdx, inboundIdx, complete := DynamicValOriginIndex(db)
	if !complete || setIdx == nil {
		opts.IsKnownValue = alwaysKnownValue
		opts.IsKnownRecordedValue = alwaysKnownValue
		return opts
	}

	if inboundIdx != nil {
		opts.IsKnownValue = func(v string) bool {
			return inboundIdx.FromOutside(v) || setIdx.FromOutside(v)
		}
		opts.IsCredentialRotation = func(recVal, liveVal string) bool {
			// A live credential copied from the open test's inbound request
			// must NEVER bypass Rule 1 during token rotation.
			if inboundIdx.FromOutside(liveVal) {
				return false
			}
			return setIdx.SameTokenAnswerOrigin(recVal, liveVal)
		}
	} else {
		opts.IsKnownValue = setIdx.FromOutside
		opts.IsCredentialRotation = setIdx.SameTokenAnswerOrigin
	}
	opts.IsKnownRecordedValue = setIdx.InRecordedSet
	return opts
}

func buildOriginIndex(db MockMemDb) (*dynamicval.KnownSet, bool) {
	ks := dynamicval.NewKnownSet()
	reqScratch := dynamicval.NewKnownSet()
	respScratch := dynamicval.NewKnownSet()
	var loadErr error
	incomplete := false
	whole, err := RangeAllRecordedSet(db, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = lerr
			return false
		}
		if m != nil {
			// Spilled HTTP/Mongo responses (>= 8 KiB on DiskMocks) elide
			// Spec.HTTPResp / Spec.MongoResponses until HydrateResponse runs.
			// Hydrate a ShallowCopy so shared resident mocks are never mutated
			// and the hydrated response body is immediately GC-eligible after
			// indexMockOriginSplit returns.
			if m.HasSpilledResponse() {
				cp := m.ShallowCopy()
				if herr := cp.HydrateResponse(); herr != nil {
					loadErr = herr
					return false
				}
				m = cp
			}
			reqScratch.Reset()
			respScratch.Reset()
			if !indexMockOriginSplit(reqScratch, respScratch, m) {
				incomplete = true
				return false
			}
			ks.MergeMockOrigin(reqScratch, respScratch)
		}
		return true
	})
	if err != nil || loadErr != nil || !whole || incomplete {
		return nil, false
	}
	ks.Freeze()
	return ks, true
}

func indexMockOriginSplit(reqKS, respKS *dynamicval.KnownSet, m *models.Mock) bool {
	if m == nil {
		return true
	}
	spec := &m.Spec

	// 1. HTTP/1.x
	if req := spec.HTTPReq; req != nil {
		if !indexHTTPRequest(reqKS, req) {
			return false
		}
	}
	if resp := spec.HTTPResp; resp != nil {
		epKey := httpEndpointKey(spec.HTTPReq)
		if !indexHTTPResponse(respKS, epKey, resp) {
			return false
		}
	}

	// 2. HTTP/2
	if req := spec.HTTP2Req; req != nil {
		indexHTTP2Request(reqKS, req)
	}
	if resp := spec.HTTP2Resp; resp != nil {
		epKey := http2EndpointKey(spec.HTTP2Req)
		indexHTTP2Response(respKS, epKey, resp)
	}

	// 3. gRPC
	if req := spec.GRPCReq; req != nil {
		indexGRPCRequest(reqKS, req)
	}
	if resp := spec.GRPCResp; resp != nil {
		epKey := grpcEndpointKey(spec.GRPCReq)
		indexGRPCResponse(respKS, epKey, resp)
	}

	// 4. Generic / Redis / Kafka / Aerospike / Pulsar / Couchbase / Memcached / HBase / ZooKeeper
	for i := range spec.GenericRequests {
		indexGenericPayload(reqKS, &spec.GenericRequests[i], false)
	}
	for i := range spec.GenericResponses {
		indexGenericPayload(respKS, &spec.GenericResponses[i], true)
	}

	// 5. MongoDB (direct decoded wire structures — no json.Marshal escaping)
	for i := range spec.MongoRequests {
		indexMongoMessage(reqKS, spec.MongoRequests[i].Message, false)
	}
	for i := range spec.MongoResponses {
		indexMongoMessage(respKS, spec.MongoResponses[i].Message, true)
	}

	// 6. MySQL (direct decoded packet structures — no json.Marshal escaping)
	for i := range spec.MySQLRequests {
		indexMySQLMessage(reqKS, spec.MySQLRequests[i].Message, false)
	}
	for i := range spec.MySQLResponses {
		if spec.MySQLResponses[i].Payload != "" {
			indexMaybeBase64(respKS, spec.MySQLResponses[i].Payload, true)
		}
		indexMySQLMessage(respKS, spec.MySQLResponses[i].Message, true)
	}

	// 7. Postgres V1/V2 (direct decoded packet structures — no json.Marshal escaping)
	for i := range spec.PostgresRequestsV2 {
		for j := range spec.PostgresRequestsV2[i].Packets {
			indexAnyDecoded(reqKS, spec.PostgresRequestsV2[i].Packets[j].Message, false, 0)
		}
	}
	for i := range spec.PostgresResponsesV2 {
		if spec.PostgresResponsesV2[i].Payload != "" {
			indexMaybeBase64(respKS, spec.PostgresResponsesV2[i].Payload, true)
		}
		for j := range spec.PostgresResponsesV2[i].Packets {
			indexAnyDecoded(respKS, spec.PostgresResponsesV2[i].Packets[j].Message, true, 0)
		}
	}

	// 8. Postgres V3 (separated request SQL/binds/literals vs response rows/data/catalog/session)
	if pg3 := spec.PostgresV3; pg3 != nil {
		indexPostgresV3(reqKS, respKS, pg3)
	}

	// 9. DNS
	if req := spec.DNSReq; req != nil && req.Name != "" {
		reqKS.AddRequestScalar(req.Name)
		reqKS.AddRequestTokensFromText(req.Name)
	}
	if resp := spec.DNSResp; resp != nil {
		for _, a := range resp.Answers {
			respKS.AddAnswerScalar(a)
			respKS.AddAnswerTokensFromText(a)
		}
		for _, ns := range resp.Ns {
			respKS.AddAnswerScalar(ns)
			respKS.AddAnswerTokensFromText(ns)
		}
		for _, ex := range resp.Extra {
			respKS.AddAnswerScalar(ex)
			respKS.AddAnswerTokensFromText(ex)
		}
	}
	return true
}

func isTimeResponseHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "date", "expires", "last-modified", "if-modified-since", "if-unmodified-since":
		return true
	}
	return false
}

func indexHTTPRequest(ks *dynamicval.KnownSet, req *models.HTTPReq) bool {
	// If the recorded request body was offloaded to assets (BodyRef) or stored
	// compressed/undecoded, we cannot inspect all request tokens safely; fail
	// closed rather than claiming complete == true.
	if req.BodyRef.Path != "" || (req.BodyUndecoded && isNonIdentityContentEncoding(req.Header)) {
		return false
	}
	ks.AddRequestTokensFromText(req.URL)
	for _, v := range req.URLParams {
		ks.AddRequestScalar(v)
		ks.AddRequestTokensFromText(v)
	}
	for _, v := range req.Header {
		ks.AddRequestScalar(v)
		ks.AddRequestTokensFromText(v)
	}
	for _, f := range req.Form {
		for _, v := range f.Values {
			ks.AddRequestScalar(v)
			ks.AddRequestTokensFromText(v)
		}
		for _, fc := range f.FileContents {
			if len(fc) > 0 {
				ks.AddRequestTokensFromText(string(fc))
			}
		}
	}
	if req.Body != "" {
		ks.AddRequestTokensFromText(req.Body)
	}
	if len(req.BodyRaw) > 0 {
		ks.AddRequestTokensFromText(string(req.BodyRaw))
	}
	if req.Binary != "" {
		indexMaybeBase64(ks, req.Binary, false)
	}
	return true
}

func isNonIdentityContentEncoding(headers map[string]string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Encoding") {
			enc := strings.ToLower(strings.TrimSpace(v))
			if enc != "" && enc != "identity" {
				return true
			}
		}
	}
	return false
}

func indexHTTPResponse(ks *dynamicval.KnownSet, epKey string, resp *models.HTTPResp) bool {
	// If the recorded response body was skipped or stored compressed/undecoded,
	// we cannot inspect its external values safely; fail closed rather than
	// claiming complete == true and missing external IDs.
	if resp.BodySkipped || (resp.BodyUndecoded && isNonIdentityContentEncoding(resp.Header)) {
		return false
	}
	for k, v := range resp.Header {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	if resp.Body != "" {
		ks.AddAnswerTokensFromText(resp.Body)
		indexTokenAnswerJSON(ks, epKey, resp.Body)
	}
	if len(resp.BodyRaw) > 0 {
		bodyStr := string(resp.BodyRaw)
		ks.AddAnswerTokensFromText(bodyStr)
		indexTokenAnswerJSON(ks, epKey, bodyStr)
	}
	for _, chunk := range resp.StreamBody {
		for _, field := range chunk.Data {
			if field.Value != "" {
				ks.AddAnswerScalar(field.Value)
				ks.AddAnswerTokensFromText(field.Value)
				indexTokenAnswerJSON(ks, epKey, field.Value)
			}
		}
	}
	if resp.Binary != "" {
		indexMaybeBase64(ks, resp.Binary, true)
	}
	return true
}

func indexHTTP2Request(ks *dynamicval.KnownSet, req *models.HTTP2Req) {
	ks.AddRequestTokensFromText(req.URL)
	if req.Authority != "" {
		ks.AddRequestScalar(req.Authority)
	}
	for _, v := range req.Headers {
		ks.AddRequestScalar(v)
		ks.AddRequestTokensFromText(v)
	}
	if req.Body != "" {
		ks.AddRequestTokensFromText(req.Body)
	}
}

func indexHTTP2Response(ks *dynamicval.KnownSet, epKey string, resp *models.HTTP2Resp) {
	for k, v := range resp.Headers {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Trailers {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	if resp.Body != "" {
		ks.AddAnswerTokensFromText(resp.Body)
		indexTokenAnswerJSON(ks, epKey, resp.Body)
	}
}

func indexGRPCRequest(ks *dynamicval.KnownSet, req *models.GrpcReq) {
	for _, v := range req.Headers.PseudoHeaders {
		ks.AddRequestScalar(v)
		ks.AddRequestTokensFromText(v)
	}
	for _, v := range req.Headers.OrdinaryHeaders {
		ks.AddRequestScalar(v)
		ks.AddRequestTokensFromText(v)
	}
	if req.Body.DecodedData != "" {
		ks.AddRequestTokensFromText(req.Body.DecodedData)
	}
	for i := range req.AdditionalMessages {
		if req.AdditionalMessages[i].DecodedData != "" {
			ks.AddRequestTokensFromText(req.AdditionalMessages[i].DecodedData)
		}
	}
}

func indexGRPCResponse(ks *dynamicval.KnownSet, epKey string, resp *models.GrpcResp) {
	for k, v := range resp.Headers.PseudoHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Headers.OrdinaryHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Trailers.PseudoHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Trailers.OrdinaryHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		ks.AddAnswerScalar(v)
		ks.AddAnswerTokensFromText(v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	if resp.Body.DecodedData != "" {
		ks.AddAnswerTokensFromText(resp.Body.DecodedData)
		indexTokenAnswerJSON(ks, epKey, resp.Body.DecodedData)
	}
	for i := range resp.AdditionalMessages {
		if d := resp.AdditionalMessages[i].DecodedData; d != "" {
			ks.AddAnswerTokensFromText(d)
			indexTokenAnswerJSON(ks, epKey, d)
		}
	}
}

func indexGenericPayload(ks *dynamicval.KnownSet, p *models.Payload, isAnswer bool) {
	if p == nil {
		return
	}
	for i := range p.Message {
		msg := &p.Message[i]
		if msg.Data == "" {
			continue
		}
		// Keploy's real binary recorder writes Type == "binary" (with base64
		// payload data); also accept "base64" for explicit fixtures.
		if strings.EqualFold(msg.Type, "binary") || strings.EqualFold(msg.Type, "base64") {
			indexMaybeBase64(ks, msg.Data, isAnswer)
			continue
		}
		if isAnswer {
			ks.AddAnswerTokensFromText(msg.Data)
		} else {
			ks.AddRequestTokensFromText(msg.Data)
		}
	}
}

func indexMaybeBase64(ks *dynamicval.KnownSet, raw string, isAnswer bool) {
	if raw == "" {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err == nil && len(decoded) > 0 {
		text := string(decoded)
		if isAnswer {
			ks.AddAnswerTokensFromText(text)
		} else {
			ks.AddRequestTokensFromText(text)
		}
		return
	}
	if isAnswer {
		ks.AddAnswerTokensFromText(raw)
	} else {
		ks.AddRequestTokensFromText(raw)
	}
}

func indexMongoMessage(ks *dynamicval.KnownSet, msg interface{}, isAnswer bool) {
	if msg == nil {
		return
	}
	addText := ks.AddRequestTokensFromText
	if isAnswer {
		addText = ks.AddAnswerTokensFromText
	}
	switch v := msg.(type) {
	case *models.MongoOpMessage:
		if v == nil {
			return
		}
		for _, sec := range v.Sections {
			addText(sec)
		}
	case models.MongoOpMessage:
		for _, sec := range v.Sections {
			addText(sec)
		}
	case *models.MongoOpQuery:
		if v == nil {
			return
		}
		addText(v.Query)
		addText(v.ReturnFieldsSelector)
	case models.MongoOpQuery:
		addText(v.Query)
		addText(v.ReturnFieldsSelector)
	case *models.MongoOpReply:
		if v == nil {
			return
		}
		for _, doc := range v.Documents {
			addText(doc)
		}
	case models.MongoOpReply:
		for _, doc := range v.Documents {
			addText(doc)
		}
	case *models.MongoOpUpdate:
		if v == nil {
			return
		}
		addText(v.Selector)
		addText(v.Update)
	case models.MongoOpUpdate:
		addText(v.Selector)
		addText(v.Update)
	case *models.MongoOpInsert:
		if v == nil {
			return
		}
		for _, doc := range v.Documents {
			addText(doc)
		}
	case models.MongoOpInsert:
		for _, doc := range v.Documents {
			addText(doc)
		}
	case *models.MongoOpDelete:
		if v == nil {
			return
		}
		addText(v.Selector)
	case models.MongoOpDelete:
		addText(v.Selector)
	case *models.MongoOpUnknown:
		if v != nil && len(v.Data) > 0 {
			addText(string(v.Data))
		}
	case models.MongoOpUnknown:
		if len(v.Data) > 0 {
			addText(string(v.Data))
		}
	default:
		indexAnyDecoded(ks, msg, isAnswer, 0)
	}
}

func indexMySQLMessage(ks *dynamicval.KnownSet, msg interface{}, isAnswer bool) {
	if msg == nil {
		return
	}
	addText := ks.AddRequestTokensFromText
	addVal := ks.AddRequestScalar
	if isAnswer {
		addText = ks.AddAnswerTokensFromText
		addVal = ks.AddAnswerScalar
	}
	switch v := msg.(type) {
	case *mysql.QueryPacket:
		if v == nil {
			return
		}
		addText(v.Query)
		for _, p := range v.Parameters {
			indexMySQLValue(ks, p.Value, isAnswer)
		}
	case mysql.QueryPacket:
		addText(v.Query)
		for _, p := range v.Parameters {
			indexMySQLValue(ks, p.Value, isAnswer)
		}
	case *mysql.StmtPreparePacket:
		if v != nil {
			addText(v.Query)
		}
	case mysql.StmtPreparePacket:
		addText(v.Query)
	case *mysql.StmtExecutePacket:
		if v == nil {
			return
		}
		for _, p := range v.Parameters {
			indexMySQLValue(ks, p.Value, isAnswer)
		}
	case mysql.StmtExecutePacket:
		for _, p := range v.Parameters {
			indexMySQLValue(ks, p.Value, isAnswer)
		}
	case *mysql.StmtSendLongDataPacket:
		if v != nil && len(v.Data) > 0 {
			addText(string(v.Data))
		}
	case *mysql.TextResultSet:
		if v == nil {
			return
		}
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			for _, col := range row.Values {
				indexMySQLValue(ks, col.Value, isAnswer)
			}
		}
	case *mysql.BinaryProtocolResultSet:
		if v == nil {
			return
		}
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			for _, col := range row.Values {
				indexMySQLValue(ks, col.Value, isAnswer)
			}
		}
	case *mysql.OKPacket:
		if v != nil && v.Info != "" {
			addVal(v.Info)
			addText(v.Info)
		}
	case *mysql.ERRPacket:
		if v != nil && v.ErrorMessage != "" {
			addText(v.ErrorMessage)
		}
	default:
		indexAnyDecoded(ks, msg, isAnswer, 0)
	}
}

func indexMySQLValue(ks *dynamicval.KnownSet, val interface{}, isAnswer bool) {
	if val == nil {
		return
	}
	indexAnyDecoded(ks, val, isAnswer, 0)
}

func indexPostgresV3(reqKS, respKS *dynamicval.KnownSet, pg3 *models.PostgresV3Spec) {
	if pg3 == nil {
		return
	}
	if q := pg3.Query; q != nil {
		if q.SQLNormalized != "" {
			reqKS.AddRequestTokensFromText(q.SQLNormalized)
		}
		for _, cell := range q.BindValues {
			indexAnyDecoded(reqKS, cell.Value, false, 0)
		}
		for _, cell := range q.Literals {
			indexAnyDecoded(reqKS, cell.Value, false, 0)
		}
		if resp := q.Response; resp != nil {
			for _, row := range resp.Rows {
				for _, cell := range row {
					indexAnyDecoded(respKS, cell.Value, true, 0)
				}
			}
			if resp.CommandComplete != "" {
				respKS.AddAnswerTokensFromText(resp.CommandComplete)
			}
			if resp.Error != nil {
				indexAnyDecoded(respKS, resp.Error, true, 0)
			}
			if resp.CopyOut != nil {
				for _, chunk := range resp.CopyOut.Data {
					if len(chunk) > 0 {
						respKS.AddAnswerTokensFromText(string(chunk))
					}
				}
			}
		}
	}
	if d := pg3.Data; d != nil {
		for _, row := range d.Rows {
			for _, cell := range row {
				indexAnyDecoded(respKS, cell.Value, true, 0)
			}
		}
	}
	if c := pg3.Catalog; c != nil {
		for _, mt := range c.MigrationState {
			for _, row := range mt.Rows {
				for _, cell := range row {
					indexAnyDecoded(respKS, cell.Value, true, 0)
				}
			}
		}
	}
	if s := pg3.Session; s != nil {
		for _, v := range s.ParameterStatus {
			respKS.AddAnswerScalar(v)
			respKS.AddAnswerTokensFromText(v)
		}
	}
}

// indexAnyDecoded recursively walks decoded Go values (strings, byte slices,
// numbers, maps, slices, structs) without json.Marshal escaping.
func indexAnyDecoded(ks *dynamicval.KnownSet, v interface{}, isAnswer bool, depth int) {
	if v == nil || depth > 16 {
		return
	}
	addScalar := func(s string) {
		if s == "" {
			return
		}
		if isAnswer {
			ks.AddAnswerScalar(s)
			ks.AddAnswerTokensFromText(s)
		} else {
			ks.AddRequestScalar(s)
			ks.AddRequestTokensFromText(s)
		}
	}
	switch x := v.(type) {
	case time.Time, *time.Time:
		// Skip time.Time and *time.Time (including typed-nil *time.Time) so
		// recorded timestamps never panic or poison KnownSet.
		return
	case string:
		addScalar(x)
		return
	case []byte:
		if len(x) > 0 {
			addScalar(string(x))
		}
		return
	case int:
		addScalar(strconv.Itoa(x))
		return
	case int32:
		addScalar(strconv.FormatInt(int64(x), 10))
		return
	case int64:
		addScalar(strconv.FormatInt(x, 10))
		return
	case uint32:
		addScalar(strconv.FormatUint(uint64(x), 10))
		return
	case uint64:
		addScalar(strconv.FormatUint(x, 10))
		return
	case float64:
		addScalar(strconv.FormatFloat(x, 'f', -1, 64))
		return
	case json.Number:
		addScalar(x.String())
		return
	case fmt.Stringer:
		// Guard typed-nil pointers implementing fmt.Stringer before calling
		// String() so nil pointers inside decoded structs never panic.
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return
		}
		addScalar(x.String())
		return
	case map[string]interface{}:
		for _, mv := range x {
			indexAnyDecoded(ks, mv, isAnswer, depth+1)
		}
		return
	case []interface{}:
		for _, elem := range x {
			indexAnyDecoded(ks, elem, isAnswer, depth+1)
		}
		return
	case []string:
		for _, s := range x {
			addScalar(s)
		}
		return
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.String:
		addScalar(rv.String())
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 && rv.Kind() == reflect.Slice {
			if bs := rv.Bytes(); len(bs) > 0 {
				addScalar(string(bs))
			}
			return
		}
		n := rv.Len()
		for i := 0; i < n; i++ {
			indexAnyDecoded(ks, rv.Index(i).Interface(), isAnswer, depth+1)
		}
	case reflect.Map:
		iter := rv.MapRange()
		for iter.Next() {
			indexAnyDecoded(ks, iter.Value().Interface(), isAnswer, depth+1)
		}
	case reflect.Struct:
		if rv.Type() == reflect.TypeOf(time.Time{}) {
			return
		}
		nf := rv.NumField()
		for i := 0; i < nf; i++ {
			f := rv.Field(i)
			if !f.CanInterface() {
				continue
			}
			indexAnyDecoded(ks, f.Interface(), isAnswer, depth+1)
		}
	}
}

func httpEndpointKey(req *models.HTTPReq) string {
	if req == nil {
		return ""
	}
	host := ""
	path := stripQuery(req.URL)
	if u, err := url.Parse(req.URL); err == nil {
		host = u.Host
		if u.Path != "" {
			path = u.Path
		}
	}
	if host == "" {
		for k, v := range req.Header {
			if strings.EqualFold(k, "host") {
				host = v
				break
			}
		}
	}
	return "http:" + strings.ToUpper(string(req.Method)) + ":" + strings.ToLower(strings.TrimSpace(host)) + ":" + path
}

func http2EndpointKey(req *models.HTTP2Req) string {
	if req == nil {
		return ""
	}
	return "http2:" + strings.ToUpper(string(req.Method)) + ":" + strings.ToLower(strings.TrimSpace(req.Authority)) + ":" + stripQuery(req.URL)
}

func grpcEndpointKey(req *models.GrpcReq) string {
	if req == nil {
		return ""
	}
	auth := req.Headers.PseudoHeaders[":authority"]
	path := req.Headers.PseudoHeaders[":path"]
	return "grpc:" + strings.ToLower(strings.TrimSpace(auth)) + ":" + stripQuery(path)
}

func stripQuery(rawURL string) string {
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		return rawURL[:idx]
	}
	return rawURL
}

func isTokenAnswerFieldName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "access_token", "accesstoken", "refresh_token", "refreshtoken",
		"id_token", "idtoken", "session_token", "sessiontoken",
		"security_token", "securitytoken", "auth_token", "authtoken",
		"bearer_token", "bearertoken", "token", "jwt", "accesskeyid",
		"secretaccesskey", "x-amz-security-token":
		return true
	}
	return false
}

func indexResponseHeaderToken(ks *dynamicval.KnownSet, epKey, headerName, value string) {
	if epKey == "" || value == "" {
		return
	}
	low := strings.ToLower(strings.TrimSpace(headerName))
	switch low {
	case "set-cookie":
		// Extract cookie value before the first ';', then after '='.
		part := value
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			part = part[:semi]
		}
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			tok := strings.Trim(strings.TrimSpace(part[eq+1:]), `"`)
			if len(tok) >= 6 {
				ks.AddTokenAnswer(epKey, tok)
			}
		}
	case "authorization", "x-auth-token", "x-session-token", "x-access-token":
		tok := strings.TrimSpace(value)
		if sp := strings.IndexByte(tok, ' '); sp > 0 {
			tok = strings.TrimSpace(tok[sp+1:])
		}
		if len(tok) >= 6 {
			ks.AddTokenAnswer(epKey, tok)
		}
	}
}

func containsFoldASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			sc := s[i+j]
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if sc != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func indexTokenAnswerJSON(ks *dynamicval.KnownSet, epKey, body string) {
	if epKey == "" || len(body) < 10 {
		return
	}
	trimmed := strings.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return
	}
	// Zero-allocation ASCII pre-check so non-token responses (including 16 MiB
	// payloads) return immediately without allocating or parsing JSON.
	if !containsFoldASCII(trimmed, "token") && !containsFoldASCII(trimmed, "jwt") && !containsFoldASCII(trimmed, "accesskey") {
		return
	}
	// Stream tokens via json.NewDecoder (zero full-document map allocation on
	// multi-MB bodies) while matching object key -> string value pairs at any
	// nesting depth without overflowing a fixed stack.
	dec := json.NewDecoder(strings.NewReader(trimmed))
	type frame struct {
		isObj    bool
		expectK  bool
		lastKey  string
		isTokKey bool
	}
	var stackBuf [16]frame
	stack := stackBuf[:0]
	for {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				if n := len(stack); n > 0 && stack[n-1].isObj {
					stack[n-1].expectK = true
					stack[n-1].isTokKey = false
				}
				stack = append(stack, frame{isObj: true, expectK: true})
			case '[':
				if n := len(stack); n > 0 && stack[n-1].isObj {
					stack[n-1].expectK = true
					stack[n-1].isTokKey = false
				}
				stack = append(stack, frame{isObj: false})
			case '}', ']':
				if n := len(stack); n > 0 {
					stack = stack[:n-1]
				}
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].isObj {
				top := &stack[n-1]
				if top.expectK {
					top.lastKey = v
					top.isTokKey = isTokenAnswerFieldName(v)
					top.expectK = false
				} else {
					if top.isTokKey && len(v) >= 6 {
						ks.AddTokenAnswer(epKey, v)
					}
					top.expectK = true
					top.isTokKey = false
				}
			}
		default:
			if n := len(stack); n > 0 && stack[n-1].isObj && !stack[n-1].expectK {
				stack[n-1].expectK = true
				stack[n-1].isTokKey = false
			}
		}
	}
}
