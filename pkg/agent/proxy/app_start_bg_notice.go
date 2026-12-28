package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// maxAppStartDiskBgScan bounds the number of off-heap explicit worker/startup
// recordings decoded from ExactPoolWindow on a single app-start miss so a set
// with thousands of explicit worker mocks cannot trigger an unbounded O(N)
// disk decode storm at startup.
const maxAppStartDiskBgScan = 512

// appStartBucketKey partitions app-start hidden background recordings by
// protocol-native shape within a kind:
//   - Mongo OP_MSG:  (op, collection)
//   - Mongo OP_QUERY: ("$query", fullCollectionName)
//   - HTTP / HTTP2:  (METHOD, path)
type appStartBucketKey struct {
	key1 string
	key2 string
}

type appStartBgIndex struct {
	stagingEpoch uint64
	install      *backgroundInstall
	view         *exactView
	byKind       map[models.Kind]*appStartKindIndex
}

type appStartKindIndex struct {
	buckets map[appStartBucketKey][]*appStartIndexedRec
}

type appStartIndexedRec struct {
	mock *models.Mock
	dest string

	parseOnce sync.Once
	parsed    *parsedRecAppStart
}

type parsedRecAppStart struct {
	ok bool

	// Mongo fields.
	mongoOpMsg    bool
	mongoDB       string
	mongoOp       string
	mongoColl     string
	mongoFullColl string
	mongoClean    map[string]any
	mongoDocs     any
	mongoSeqs     any

	// HTTP / HTTP2 fields.
	httpMethod     string
	httpPath       string
	httpQuery      url.Values
	httpAuth       map[string]string
	httpBody       string
	httpBodyJSON   any
	httpBodyJSONOK bool
}

type parsedLiveAppStartMiss struct {
	kind      models.Kind
	dest      string
	bucketKey appStartBucketKey

	// Mongo fields.
	mongoOpMsg    bool
	mongoDB       string
	mongoOp       string
	mongoColl     string
	mongoFullColl string
	mongoClean    map[string]any
	mongoDocs     any
	mongoSeqs     any

	// HTTP / HTTP2 fields.
	httpMethod     string
	httpTarget     string
	httpPath       string
	httpQuery      url.Values
	httpAuth       map[string]string
	httpBody       string
	httpBodyJSON   any
	httpBodyJSONOK bool
}

// matchesAppStartHiddenBackground reports whether a miss filed before the
// set's first test matches one of the set's later-pause background recordings
// that was hidden solely by IsAppStartHidden.
//
// The start rule itself stays untouched: no recording of a later pause is ever
// served at app start. This check runs only when recording the miss so a
// genuine later-pause background poll (same call and login, equal or differing
// only in a measured timestamp verified by the shared dynamicval judge) is
// classified as a background notice (OutsideTestMisses) in both modes, while a
// start call recorded nowhere, differing in any non-time value, or recorded
// only with another login stays Background=false and still fails the set under
// KEPLOY_PROVEN=1.
func (m *MockManager) matchesAppStartHiddenBackground(ctx context.Context, r *models.MockMismatchReport) bool {
	if m == nil || r == nil || m.closed.Load() {
		return false
	}
	v := m.activeReadView()
	if v == nil || !v.atAppStart || v.startSchedule.Len() == 0 {
		return false
	}
	kind, ok := appStartBackgroundKind(r.Protocol)
	if !ok {
		return false
	}
	wallNow := r.At
	if wallNow.IsZero() {
		wallNow = time.Now()
	}
	liveNow := integrations.AppClockNow(m, wallNow)

	live, ok := m.parseLiveAppStartMiss(kind, r)
	if !ok {
		return false
	}

	if in := m.background.Load(); in != nil {
		if ki := m.getOrBuildAppStartBgKindIndex(v, in, kind); ki != nil {
			for _, entry := range ki.buckets[live.bucketKey] {
				if live.dest != "" && entry.dest != "" && !sameAppStartDestinationNormalized(live.dest, entry.dest) {
					continue
				}
				recParsed := entry.loadParsed(m)
				if recParsed == nil || !recParsed.ok {
					continue
				}
				if appStartParsedMatches(live, entry.mock, recParsed, liveNow) {
					return true
				}
			}
		}
	}
	if pw := m.activeExactPoolWindow(); pw.isActiveFor(m) && ExactPoolKeyPagedKind(kind) {
		diskKeys := live.diskWindowKeys()
		matched := false
		scanned := 0
		pw.StreamBackgroundRecordingsByKeys(ctx, kind, diskKeys, 64, func(name string) bool {
			return m.IsExplicitWorkerOrStartup(name)
		}, func(chunk []models.BackgroundRecording) bool {
			for _, rec := range chunk {
				if scanned >= maxAppStartDiskBgScan {
					return false
				}
				if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
					continue
				}
				scanned++
				recKey, ok := extractRecordedAppStartKey(rec.Mock)
				if !ok || recKey != live.bucketKey {
					continue
				}
				recDest := normalizeAppStartDest(appStartMockDestination(rec.Mock))
				if live.dest != "" && recDest != "" && !sameAppStartDestinationNormalized(live.dest, recDest) {
					continue
				}
				recParsed := m.parseRecordedAppStart(rec.Mock)
				if recParsed != nil && recParsed.ok && appStartParsedMatches(live, rec.Mock, recParsed, liveNow) {
					matched = true
					return false
				}
			}
			return scanned < maxAppStartDiskBgScan
		})
		return matched
	}
	return false
}

func (m *MockManager) getOrBuildAppStartBgKindIndex(v *exactView, in *backgroundInstall, kind models.Kind) *appStartKindIndex {
	epoch := m.stagingEpoch.Load()
	if cur := m.appStartBgIdx.Load(); cur != nil && cur.stagingEpoch == epoch && cur.install == in && cur.view == v {
		if ki, ok := cur.byKind[kind]; ok {
			return ki
		}
	}

	m.appStartBgIdxMu.Lock()
	defer m.appStartBgIdxMu.Unlock()

	epoch = m.stagingEpoch.Load()
	cur := m.appStartBgIdx.Load()
	if cur != nil && cur.stagingEpoch == epoch && cur.install == in && cur.view == v {
		if ki, ok := cur.byKind[kind]; ok {
			return ki
		}
	}

	recs := in.of(kind)
	buckets := make(map[appStartBucketKey][]*appStartIndexedRec)
	for _, rec := range recs {
		if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
			continue
		}
		key, ok := extractRecordedAppStartKey(rec.Mock)
		if !ok {
			continue
		}
		entry := &appStartIndexedRec{
			mock: rec.Mock,
			dest: normalizeAppStartDest(appStartMockDestination(rec.Mock)),
		}
		buckets[key] = append(buckets[key], entry)
	}
	ki := &appStartKindIndex{buckets: buckets}
	m.appStartIndexBuilds.Add(1)

	nextByKind := make(map[models.Kind]*appStartKindIndex, 4)
	if cur != nil && cur.stagingEpoch == epoch && cur.install == in && cur.view == v {
		for k, existing := range cur.byKind {
			nextByKind[k] = existing
		}
	}
	nextByKind[kind] = ki
	m.appStartBgIdx.Store(&appStartBgIndex{
		stagingEpoch: epoch,
		install:      in,
		view:         v,
		byKind:       nextByKind,
	})
	return ki
}

func (e *appStartIndexedRec) loadParsed(m *MockManager) *parsedRecAppStart {
	e.parseOnce.Do(func() {
		e.parsed = m.parseRecordedAppStart(e.mock)
	})
	return e.parsed
}

func (m *MockManager) parseLiveAppStartMiss(kind models.Kind, r *models.MockMismatchReport) (*parsedLiveAppStartMiss, bool) {
	if r == nil {
		return nil, false
	}
	m.appStartLiveParses.Add(1)
	dest := normalizeAppStartDest(r.Destination)
	switch kind {
	case models.Mongo:
		raw := strings.TrimSpace(r.MatchBody)
		if raw == "" {
			raw = strings.TrimSpace(r.ReceivedReq)
		}
		if raw == "" {
			return nil, false
		}
		liveBody, ok := decodeJSONUseNumber([]byte(raw))
		if !ok {
			return nil, false
		}
		liveMap, ok := liveBody.(map[string]any)
		if !ok {
			return nil, false
		}
		if liveCmd, hasCmd := liveMap["cmd"].(map[string]any); hasCmd {
			liveClean := cleanMongoCommandMap(liveCmd)
			liveDB, _ := liveClean["$db"].(string)
			liveOp, liveColl := extractMongoOpAndCollection(liveClean)
			if liveDB == "" || liveOp == "" || liveColl == "" || liveColl == "$cmd" {
				return nil, false
			}
			return &parsedLiveAppStartMiss{
				kind:       models.Mongo,
				dest:       dest,
				bucketKey:  appStartBucketKey{key1: liveOp, key2: liveColl},
				mongoOpMsg: true,
				mongoDB:    liveDB,
				mongoOp:    liveOp,
				mongoColl:  liveColl,
				mongoClean: liveClean,
				mongoDocs:  liveMap["docs"],
				mongoSeqs:  liveMap["seqs"],
			}, true
		}
		if liveFull, hasColl := liveMap["collection"].(string); hasColl {
			if liveFull == "" || strings.HasSuffix(liveFull, ".$cmd") {
				return nil, false
			}
			return &parsedLiveAppStartMiss{
				kind:          models.Mongo,
				dest:          dest,
				bucketKey:     appStartBucketKey{key1: "$query", key2: liveFull},
				mongoOpMsg:    false,
				mongoFullColl: liveFull,
				mongoClean:    cleanMongoCommandMap(asMap(liveMap["query"])),
			}, true
		}
		return nil, false

	case models.HTTP, models.HTTP2:
		method, target, ok := parseHTTPMismatchSummary(r.ActualSummary)
		if !ok {
			return nil, false
		}
		lu, err := url.Parse(strings.TrimSpace(target))
		if err != nil {
			return nil, false
		}
		// Fail closed when live HTTP headers cannot be extracted from ReceivedReq
		// so an unverified live call (e.g. carrying an auth/tenant header when
		// ReceivedReq was not rendered) can never bypass login isolation.
		liveHeaders, ok := extractLiveHTTPHeaders(r)
		if !ok {
			return nil, false
		}
		liveAuth := collectAppStartLoginHeaders(liveHeaders)
		liveBody := extractLiveHTTPBody(r)
		var liveBodyJSON any
		var liveBodyJSONOK bool
		if liveBody != "" {
			liveBodyJSON, liveBodyJSONOK = decodeJSONUseNumber([]byte(liveBody))
		}
		upperMethod := strings.ToUpper(method)
		return &parsedLiveAppStartMiss{
			kind:           kind,
			dest:           dest,
			bucketKey:      appStartBucketKey{key1: upperMethod, key2: lu.Path},
			httpMethod:     upperMethod,
			httpTarget:     target,
			httpPath:       lu.Path,
			httpQuery:      lu.Query(),
			httpAuth:       liveAuth,
			httpBody:       liveBody,
			httpBodyJSON:   liveBodyJSON,
			httpBodyJSONOK: liveBodyJSONOK,
		}, true

	default:
		return nil, false
	}
}

func (live *parsedLiveAppStartMiss) diskWindowKeys() []string {
	if live == nil {
		return nil
	}
	var synth *models.Mock
	switch live.kind {
	case models.HTTP:
		synth = &models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Unix(1, 0),
				HTTPReq: &models.HTTPReq{
					Method: models.Method(live.httpMethod),
					URL:    live.httpTarget,
				},
			},
		}
	case models.HTTP2:
		synth = &models.Mock{
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Unix(1, 0),
				HTTP2Req: &models.HTTP2Req{
					Method: models.Method(live.httpMethod),
					URL:    live.httpTarget,
				},
			},
		}
	default:
		return nil
	}
	keys, pinned, _ := integrations.ExtractWindowKeys(synth)
	if pinned || len(keys) == 0 {
		return nil
	}
	return keys
}

func extractRecordedAppStartKey(rec *models.Mock) (appStartBucketKey, bool) {
	if rec == nil {
		return appStartBucketKey{}, false
	}
	switch rec.Kind {
	case models.Mongo:
		if len(rec.Spec.MongoRequests) != 1 {
			return appStartBucketKey{}, false
		}
		// Fail closed when the recorded MongoDB mock carries an authenticated user
		// login: MockMismatchReport does not carry the live MongoDB connection user,
		// so two distinct authenticated logins on the same $db must never collide.
		if appStartMongoRecordedUser(rec.Spec.Metadata) != "" {
			return appStartBucketKey{}, false
		}
		switch msg := rec.Spec.MongoRequests[0].Message.(type) {
		case *models.MongoOpMessage:
			if msg == nil {
				return appStartBucketKey{}, false
			}
			for _, section := range msg.Sections {
				if !strings.HasPrefix(section, "{ SectionSingle msg:") {
					continue
				}
				payload, ok := extractMongoSectionSingle(section)
				if !ok {
					return appStartBucketKey{}, false
				}
				op, coll, ok := extractMongoOpCollFromJSON(payload)
				if !ok {
					recMap, okFull := extractRecordedMongoCanonical(rec.Spec.MongoRequests)
					if !okFull {
						return appStartBucketKey{}, false
					}
					recCmd, okCmd := recMap["cmd"].(map[string]any)
					if !okCmd {
						return appStartBucketKey{}, false
					}
					op, coll = extractMongoOpAndCollection(recCmd)
				}
				if op == "" || coll == "" || coll == "$cmd" {
					return appStartBucketKey{}, false
				}
				return appStartBucketKey{key1: op, key2: coll}, true
			}
			return appStartBucketKey{}, false
		case *models.MongoOpQuery:
			if msg == nil || msg.FullCollectionName == "" || strings.HasSuffix(msg.FullCollectionName, ".$cmd") {
				return appStartBucketKey{}, false
			}
			return appStartBucketKey{key1: "$query", key2: msg.FullCollectionName}, true
		default:
			return appStartBucketKey{}, false
		}
	case models.HTTP:
		if rec.Spec.HTTPReq == nil {
			return appStartBucketKey{}, false
		}
		method := strings.ToUpper(strings.TrimSpace(string(rec.Spec.HTTPReq.Method)))
		path, ok := extractAppStartURLPath(rec.Spec.HTTPReq.URL)
		if method == "" || !ok {
			return appStartBucketKey{}, false
		}
		return appStartBucketKey{key1: method, key2: path}, true
	case models.HTTP2:
		if rec.Spec.HTTP2Req == nil {
			return appStartBucketKey{}, false
		}
		method := strings.ToUpper(strings.TrimSpace(string(rec.Spec.HTTP2Req.Method)))
		path, ok := extractAppStartURLPath(rec.Spec.HTTP2Req.URL)
		if method == "" || !ok {
			return appStartBucketKey{}, false
		}
		return appStartBucketKey{key1: method, key2: path}, true
	default:
		return appStartBucketKey{}, false
	}
}

func (m *MockManager) parseRecordedAppStart(rec *models.Mock) *parsedRecAppStart {
	if rec == nil {
		return &parsedRecAppStart{}
	}
	m.appStartRecParses.Add(1)
	switch rec.Kind {
	case models.Mongo:
		if len(rec.Spec.MongoRequests) == 0 || appStartMongoRecordedUser(rec.Spec.Metadata) != "" {
			return &parsedRecAppStart{}
		}
		recMap, ok := extractRecordedMongoCanonical(rec.Spec.MongoRequests)
		if !ok {
			return &parsedRecAppStart{}
		}
		if recCmd, hasCmd := recMap["cmd"].(map[string]any); hasCmd {
			recClean := cleanMongoCommandMap(recCmd)
			recDB, _ := recClean["$db"].(string)
			recOp, recColl := extractMongoOpAndCollection(recClean)
			if recDB == "" || recOp == "" || recColl == "" || recColl == "$cmd" {
				return &parsedRecAppStart{}
			}
			return &parsedRecAppStart{
				ok:         true,
				mongoOpMsg: true,
				mongoDB:    recDB,
				mongoOp:    recOp,
				mongoColl:  recColl,
				mongoClean: recClean,
				mongoDocs:  recMap["docs"],
				mongoSeqs:  recMap["seqs"],
			}
		}
		if recFull, hasColl := recMap["collection"].(string); hasColl {
			if recFull == "" || strings.HasSuffix(recFull, ".$cmd") {
				return &parsedRecAppStart{}
			}
			return &parsedRecAppStart{
				ok:            true,
				mongoOpMsg:    false,
				mongoFullColl: recFull,
				mongoClean:    cleanMongoCommandMap(asMap(recMap["query"])),
			}
		}
		return &parsedRecAppStart{}

	case models.HTTP:
		if rec.Spec.HTTPReq == nil {
			return &parsedRecAppStart{}
		}
		return parseRecordedHTTPFields(
			string(rec.Spec.HTTPReq.Method),
			rec.Spec.HTTPReq.URL,
			rec.Spec.HTTPReq.Header,
			rec.Spec.HTTPReq.Body,
		)

	case models.HTTP2:
		if rec.Spec.HTTP2Req == nil {
			return &parsedRecAppStart{}
		}
		return parseRecordedHTTPFields(
			string(rec.Spec.HTTP2Req.Method),
			rec.Spec.HTTP2Req.URL,
			rec.Spec.HTTP2Req.Headers,
			rec.Spec.HTTP2Req.Body,
		)

	default:
		return &parsedRecAppStart{}
	}
}

func parseRecordedHTTPFields(method, rawURL string, headers map[string]string, body string) *parsedRecAppStart {
	ru, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return &parsedRecAppStart{}
	}
	trimmedBody := strings.TrimSpace(body)
	var bodyJSON any
	var bodyJSONOK bool
	if trimmedBody != "" {
		bodyJSON, bodyJSONOK = decodeJSONUseNumber([]byte(trimmedBody))
	}
	return &parsedRecAppStart{
		ok:             true,
		httpMethod:     strings.ToUpper(strings.TrimSpace(method)),
		httpPath:       ru.Path,
		httpQuery:      ru.Query(),
		httpAuth:       collectAppStartLoginHeaders(headers),
		httpBody:       trimmedBody,
		httpBodyJSON:   bodyJSON,
		httpBodyJSONOK: bodyJSONOK,
	}
}

func appStartParsedMatches(live *parsedLiveAppStartMiss, rec *models.Mock, recParsed *parsedRecAppStart, liveNow time.Time) bool {
	if live == nil || rec == nil || recParsed == nil || !recParsed.ok {
		return false
	}
	opts := dynamicval.Options{
		RecordedAt: rec.Spec.ReqTimestampMock,
		Now:        liveNow,
	}
	switch live.kind {
	case models.Mongo:
		if live.mongoOpMsg != recParsed.mongoOpMsg {
			return false
		}
		if live.mongoOpMsg {
			if live.mongoDB != recParsed.mongoDB || live.mongoOp != recParsed.mongoOp || live.mongoColl != recParsed.mongoColl {
				return false
			}
			if !mongoValuesMatchWithClock("", recParsed.mongoClean, live.mongoClean, opts) {
				return false
			}
			if !mongoOptionalSectionMatches("docs", recParsed.mongoDocs, live.mongoDocs, opts) {
				return false
			}
			return mongoOptionalSectionMatches("seqs", recParsed.mongoSeqs, live.mongoSeqs, opts)
		}
		if live.mongoFullColl != recParsed.mongoFullColl {
			return false
		}
		return mongoValuesMatchWithClock("", recParsed.mongoClean, live.mongoClean, opts)

	case models.HTTP, models.HTTP2:
		if live.httpMethod != recParsed.httpMethod || live.httpPath != recParsed.httpPath {
			return false
		}
		if !httpAuthMapsEqual(live.httpAuth, recParsed.httpAuth) {
			return false
		}
		if !httpQueryValuesMatch(live.httpQuery, recParsed.httpQuery, opts) {
			return false
		}
		return httpParsedBodiesMatch(live, recParsed, opts)

	default:
		return false
	}
}

func appStartBackgroundKind(protocol string) (models.Kind, bool) {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "mongodb", "mongo":
		return models.Mongo, true
	case "http":
		return models.HTTP, true
	case "http/2", "http2":
		return models.HTTP2, true
	default:
		return "", false
	}
}

func appStartMockDestination(rec *models.Mock) string {
	if rec == nil {
		return ""
	}
	for _, k := range []string{"destAddr", "destination", "host"} {
		if v := strings.TrimSpace(rec.Spec.Metadata[k]); v != "" {
			return v
		}
	}
	if rec.Spec.HTTPReq != nil {
		for k, v := range rec.Spec.HTTPReq.Header {
			if strings.EqualFold(k, "Host") && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		if u, err := url.Parse(strings.TrimSpace(rec.Spec.HTTPReq.URL)); err == nil && u.Host != "" {
			return u.Host
		}
	}
	if rec.Spec.HTTP2Req != nil && strings.TrimSpace(rec.Spec.HTTP2Req.Authority) != "" {
		return strings.TrimSpace(rec.Spec.HTTP2Req.Authority)
	}
	return ""
}

func sameAppStartDestinationNormalized(na, nb string) bool {
	if na == "" || nb == "" {
		return true
	}
	if na == nb {
		return true
	}
	ha, pa, errA := net.SplitHostPort(na)
	hb, pb, errB := net.SplitHostPort(nb)
	if errA == nil && errB == nil && pa == pb {
		return isLoopbackHost(ha) && isLoopbackHost(hb)
	}
	return false
}

func normalizeAppStartDest(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func isLoopbackHost(h string) bool {
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]")
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

var appStartMongoWireMetaKeys = map[string]struct{}{
	"$clusterTime":     {},
	"lsid":             {},
	"$readPreference":  {},
	"$client":          {},
	"maxTimeMS":        {},
	"txnNumber":        {},
	"startTransaction": {},
	"autocommit":       {},
}

func appStartMongoRecordedUser(meta map[string]string) string {
	for _, k := range []string{"user", "username", "authUser"} {
		if v := strings.TrimSpace(meta[k]); v != "" {
			return v
		}
	}
	return ""
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func mongoOptionalSectionMatches(fieldPath string, recVal, liveVal any, opts dynamicval.Options) bool {
	if recVal == nil && liveVal == nil {
		return true
	}
	if recVal == nil || liveVal == nil {
		return false
	}
	return mongoValuesMatchWithClock(fieldPath, recVal, liveVal, opts)
}

func decodeJSONUseNumber(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func extractRecordedMongoCanonical(reqs []models.MongoRequest) (map[string]any, bool) {
	if len(reqs) != 1 {
		return nil, false
	}
	switch msg := reqs[0].Message.(type) {
	case *models.MongoOpMessage:
		if msg == nil {
			return nil, false
		}
		out := make(map[string]any, 2)
		var seqs map[string]any
		var seqIDs []string
		for _, section := range msg.Sections {
			switch {
			case strings.HasPrefix(section, "{ SectionSingle msg:"):
				payload, ok := extractMongoSectionSingle(section)
				if !ok {
					return nil, false
				}
				v, ok := decodeJSONUseNumber([]byte(payload))
				if !ok {
					return nil, false
				}
				cmd, ok := v.(map[string]any)
				if !ok {
					return nil, false
				}
				out["cmd"] = cmd
			case strings.HasPrefix(section, "{ SectionSingle identifier:"):
				id, docs, ok := extractMongoSectionSequence(section)
				if !ok {
					return nil, false
				}
				if seqs == nil {
					seqs = map[string]any{}
				}
				seqs[id] = docs
				seqIDs = append(seqIDs, id)
			}
		}
		if _, ok := out["cmd"]; !ok {
			return nil, false
		}
		if len(seqIDs) == 1 {
			out["docs"] = seqs[seqIDs[0]]
		} else if len(seqIDs) > 1 {
			out["seqs"] = seqs
		}
		return out, true
	case *models.MongoOpQuery:
		if msg == nil {
			return nil, false
		}
		q, ok := decodeJSONUseNumber([]byte(msg.Query))
		if !ok {
			return nil, false
		}
		return map[string]any{
			"collection": msg.FullCollectionName,
			"query":      q,
		}, true
	default:
		return nil, false
	}
}

func extractMongoSectionSingle(section string) (string, bool) {
	const prefix = "{ SectionSingle msg:"
	const suffix = "}"
	if !strings.HasPrefix(section, prefix) || !strings.HasSuffix(section, suffix) {
		return "", false
	}
	body := strings.TrimSpace(section[len(prefix) : len(section)-len(suffix)])
	return body, body != ""
}

func extractMongoSectionSequence(section string) (string, []any, bool) {
	const prefix = "{ SectionSingle identifier:"
	const marker = ", msgs: ["
	const suffix = "] }"
	if !strings.HasPrefix(section, prefix) || !strings.HasSuffix(section, suffix) {
		return "", nil, false
	}
	rest := section[len(prefix) : len(section)-len(suffix)]
	id, rawMsgs, found := strings.Cut(rest, marker)
	if !found {
		return "", nil, false
	}
	id = strings.TrimSpace(id)
	rawMsgs = strings.TrimSpace(rawMsgs)
	if rawMsgs == "" {
		return id, nil, true
	}
	v, ok := decodeJSONUseNumber([]byte("[" + rawMsgs + "]"))
	if !ok {
		return "", nil, false
	}
	arr, ok := v.([]any)
	return id, arr, ok
}

func cleanMongoCommandMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	_, hasStartTx := in["startTransaction"]
	_, hasAutocommit := in["autocommit"]
	isTxStmt := hasStartTx || hasAutocommit
	for k, v := range in {
		if _, skip := appStartMongoWireMetaKeys[k]; skip {
			continue
		}
		if k == "readConcern" {
			if isTxStmt {
				continue
			}
			if rc, ok := v.(map[string]any); ok {
				rcCopy := make(map[string]any, len(rc))
				for rk, rv := range rc {
					if rk == "afterClusterTime" {
						continue
					}
					rcCopy[rk] = rv
				}
				if len(rcCopy) == 0 {
					continue
				}
				out[k] = rcCopy
				continue
			}
		}
		out[k] = v
	}
	return out
}

var appStartMongoCommands = []string{
	"findAndModify", "aggregate", "mapReduce", "explain",
	"find", "insert", "update", "delete", "count", "distinct",
	"createIndexes", "dropIndexes", "listIndexes", "listCollections",
	"create", "drop", "bulkWrite",
}

var appStartMongoCommandPriority = func() map[string]int {
	m := make(map[string]int, len(appStartMongoCommands))
	for i, op := range appStartMongoCommands {
		m[op] = i
	}
	return m
}()

func extractMongoOpAndCollection(cmd map[string]any) (string, string) {
	for _, op := range appStartMongoCommands {
		if v, ok := cmd[op]; ok {
			if coll, ok := v.(string); ok && coll != "" {
				return op, coll
			}
		}
	}
	return "", ""
}

// extractMongoOpCollFromJSON extracts the top-level MongoDB command and
// collection string from an OP_MSG JSON document without allocating maps or
// decoding nested subdocuments. Respects appStartMongoCommands priority order.
func extractMongoOpCollFromJSON(raw string) (string, string, bool) {
	n := len(raw)
	pos := skipJSONSpaces(raw, 0)
	if pos >= n || raw[pos] != '{' {
		return "", "", false
	}
	pos++
	bestOp, bestColl := "", ""
	bestPrio := -1
	for {
		pos = skipJSONSpaces(raw, pos)
		if pos >= n {
			return "", "", false
		}
		if raw[pos] == '}' {
			return bestOp, bestColl, bestOp != ""
		}
		if raw[pos] == ',' {
			pos = skipJSONSpaces(raw, pos+1)
			if pos >= n {
				return "", "", false
			}
		}
		if raw[pos] != '"' {
			return "", "", false
		}
		key, nextPos, ok := scanJSONStringValue(raw, pos)
		if !ok {
			return "", "", false
		}
		pos = skipJSONSpaces(raw, nextPos)
		if pos >= n || raw[pos] != ':' {
			return "", "", false
		}
		pos = skipJSONSpaces(raw, pos+1)
		if pos >= n {
			return "", "", false
		}
		if prio, isCmd := appStartMongoCommandPriority[key]; isCmd && raw[pos] == '"' {
			val, vNext, ok := scanJSONStringValue(raw, pos)
			if !ok {
				return "", "", false
			}
			if val != "" && (bestPrio < 0 || prio < bestPrio) {
				bestOp, bestColl, bestPrio = key, val, prio
				if bestPrio == 0 {
					return bestOp, bestColl, true
				}
			}
			pos = vNext
			continue
		}
		vNext, ok := skipJSONValue(raw, pos)
		if !ok {
			return "", "", false
		}
		pos = vNext
	}
}

func skipJSONSpaces(s string, pos int) int {
	for pos < len(s) {
		switch s[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func scanJSONStringValue(s string, start int) (string, int, bool) {
	if start >= len(s) || s[start] != '"' {
		return "", start, false
	}
	hasEscape := false
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			hasEscape = true
			i++
			if i >= len(s) {
				return "", start, false
			}
		case '"':
			if !hasEscape {
				return s[start+1 : i], i + 1, true
			}
			u, err := strconv.Unquote(s[start : i+1])
			if err != nil {
				return "", start, false
			}
			return u, i + 1, true
		}
	}
	return "", start, false
}

func skipJSONValue(s string, pos int) (int, bool) {
	if pos >= len(s) {
		return pos, false
	}
	switch s[pos] {
	case '"':
		for i := pos + 1; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
				if i >= len(s) {
					return pos, false
				}
			case '"':
				return i + 1, true
			}
		}
		return pos, false
	case '{', '[':
		depth := 0
		inStr := false
		for i := pos; i < len(s); i++ {
			c := s[i]
			if inStr {
				if c == '\\' {
					i++
					if i >= len(s) {
						return pos, false
					}
					continue
				}
				if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return pos, false
	default:
		i := pos
		for i < len(s) {
			switch s[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				if i == pos {
					return pos, false
				}
				return i, true
			default:
				i++
			}
		}
		return i, i > pos
	}
}

func extractAppStartURLPath(rawURL string) (string, bool) {
	s := strings.TrimSpace(rawURL)
	if strings.IndexByte(s, '%') >= 0 {
		u, err := url.Parse(s)
		if err != nil {
			return "", false
		}
		return u.Path, true
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash:], true
		}
		return "", true
	}
	return s, true
}

// appStartNextField propagates the enclosing domain field name across
// MongoDB query/update operators (e.g. claimedAt.$lte -> "claimedAt",
// update.$set.claimedAt -> "claimedAt") while replacing it whenever a
// non-operator field name is entered (e.g. account_id -> "account_id").
func appStartNextField(curField, key string) string {
	if strings.HasPrefix(key, "$") {
		return curField
	}
	return key
}

func mongoValuesMatchWithClock(fieldName string, recVal, liveVal any, opts dynamicval.Options) bool {
	recStr, recIsDate, recIsNum, okRec := unwrapMongoScalar(recVal)
	liveStr, liveIsDate, liveIsNum, okLive := unwrapMongoScalar(liveVal)
	if okRec || okLive {
		if !okRec || !okLive {
			return false
		}
		if recIsDate != liveIsDate || recIsNum != liveIsNum {
			return false
		}
		if recStr == liveStr {
			return true
		}
		return appStartTimeDriftMatches(fieldName, recStr, liveStr, opts)
	}
	switch va := recVal.(type) {
	case nil:
		return liveVal == nil
	case bool:
		vb, ok := liveVal.(bool)
		return ok && va == vb
	case map[string]any:
		vb, ok := liveVal.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, av := range va {
			bv, exists := vb[k]
			if !exists {
				return false
			}
			if !mongoValuesMatchWithClock(appStartNextField(fieldName, k), av, bv, opts) {
				return false
			}
		}
		return true
	case []any:
		vb, ok := liveVal.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !mongoValuesMatchWithClock(fieldName, va[i], vb[i], opts) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// appStartTimeDriftMatches delegates differing scalar values strictly to the
// shared dynamicval judge and accepts ONLY a measured timestamp (KindTimestamp).
// Non-time numbers (e.g. 10-digit account_id/phone/tenant_id), words, UUIDs,
// and static historical dates are rejected.
func appStartTimeDriftMatches(fieldName, recStr, liveStr string, opts dynamicval.Options) bool {
	if recStr == liveStr {
		return true
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	v, kind, _ := dynamicval.MatchFieldValueVerdict(fieldName, recStr, liveStr, opts)
	return v == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp
}

// unwrapMongoScalar normalizes JSON scalars and Mongo Extended JSON scalar
// wrappers ($numberInt, $numberLong, $numberDouble, $numberDecimal, $date)
// into a canonical string plus type flags so the shared dynamicval judge can
// evaluate time drift without field-blind numeric heuristics.
func unwrapMongoScalar(v any) (val string, isDate bool, isNum bool, ok bool) {
	switch x := v.(type) {
	case string:
		return x, false, false, true
	case json.Number:
		return normalizeJSONNumber(x), false, true, true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), false, true, true
	case int64:
		return strconv.FormatInt(x, 10), false, true, true
	case map[string]any:
		if len(x) != 1 {
			return "", false, false, false
		}
		if rawDate, has := x["$date"]; has {
			iso, parsed := extractMongoDateRFC3339(rawDate)
			if !parsed {
				return "", false, false, false
			}
			return iso, true, false, true
		}
		for _, nk := range []string{"$numberInt", "$numberLong", "$numberDouble", "$numberDecimal"} {
			if raw, has := x[nk]; has {
				switch s := raw.(type) {
				case string:
					return normalizeJSONNumber(json.Number(strings.TrimSpace(s))), false, true, true
				case json.Number:
					return normalizeJSONNumber(s), false, true, true
				case float64:
					return strconv.FormatFloat(s, 'g', -1, 64), false, true, true
				}
			}
		}
	}
	return "", false, false, false
}

func normalizeJSONNumber(n json.Number) string {
	s := strings.TrimSpace(n.String())
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(i, 10)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return s
}

func extractMongoDateRFC3339(raw any) (string, bool) {
	switch d := raw.(type) {
	case string:
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(d))
		if err != nil {
			return "", false
		}
		return t.UTC().Format(time.RFC3339Nano), true
	case json.Number:
		ms, err := d.Int64()
		if err != nil {
			return "", false
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
	case float64:
		return time.UnixMilli(int64(d)).UTC().Format(time.RFC3339Nano), true
	case map[string]any:
		if len(d) == 1 {
			if nl, has := d["$numberLong"]; has {
				switch v := nl.(type) {
				case string:
					ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
					if err != nil {
						return "", false
					}
					return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
				case json.Number:
					ms, err := v.Int64()
					if err != nil {
						return "", false
					}
					return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
				}
			}
		}
	}
	return "", false
}

func isAppStartCredentialHeader(lowerKey string) bool {
	switch lowerKey {
	case "authorization", "proxy-authorization", "cookie",
		"x-api-key", "api-key", "x-auth-token", "x-access-token",
		"x-amz-security-token", "x-amz-credential":
		return true
	}
	return false
}

func isAppStartLoginOrCredHeader(lowerKey string) bool {
	return models.IsLoginWallHeader(lowerKey) || isAppStartCredentialHeader(lowerKey)
}

func parseHTTPMismatchSummary(summary string) (method, target string, ok bool) {
	s := strings.TrimSpace(summary)
	m, rest, found := strings.Cut(s, " ")
	if !found {
		return "", "", false
	}
	m = strings.TrimSpace(m)
	rest = strings.TrimSpace(rest)
	if m == "" || rest == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(rest, ' '); idx >= 0 {
		rest = rest[:idx]
	}
	return m, rest, true
}

func httpQueryValuesMatch(lq, rq url.Values, opts dynamicval.Options) bool {
	if len(lq) != len(rq) {
		return false
	}
	for k, lv := range lq {
		rv, exists := rq[k]
		if !exists || len(lv) != len(rv) {
			return false
		}
		for i := range lv {
			if lv[i] == rv[i] {
				continue
			}
			if appStartTimeDriftMatches(k, rv[i], lv[i], opts) {
				continue
			}
			return false
		}
	}
	return true
}

func httpAuthMapsEqual(liveNorm, recNorm map[string]string) bool {
	if len(recNorm) != len(liveNorm) {
		return false
	}
	for lk, rv := range recNorm {
		lv, exists := liveNorm[lk]
		if !exists || rv != lv {
			return false
		}
	}
	return true
}

func collectAppStartLoginHeaders(h map[string]string) map[string]string {
	var out map[string]string
	for k, v := range h {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isAppStartLoginOrCredHeader(lk) {
			continue
		}
		val := strings.TrimSpace(v)
		if models.IsLoginWallHeader(lk) {
			val = models.NormalizeLoginWallValue(lk, val)
		}
		if out == nil {
			out = make(map[string]string, 4)
		}
		out[lk] = val
	}
	return out
}

func extractLiveHTTPHeaders(r *models.MockMismatchReport) (map[string]string, bool) {
	if r == nil {
		return nil, false
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return nil, false
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if hm, ok := obj["header"].(map[string]any); ok {
				out := make(map[string]string, len(hm))
				for k, v := range hm {
					if s, ok := v.(string); ok {
						out[k] = s
					}
				}
				return out, true
			}
			if hm, ok := obj["headers"].(map[string]any); ok {
				out := make(map[string]string, len(hm))
				for k, v := range hm {
					if s, ok := v.(string); ok {
						out[k] = s
					}
				}
				return out, true
			}
		}
		return nil, false
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	head, _, _ := strings.Cut(norm, "\n\n")
	lines := strings.Split(head, "\n")
	if len(lines) == 0 {
		return nil, false
	}
	out := make(map[string]string)
	sawRequestOrHeader := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if i == 0 && strings.Contains(trimmed, " HTTP/") {
			sawRequestOrHeader = true
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		sawRequestOrHeader = true
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out, sawRequestOrHeader
}

func extractLiveHTTPBody(r *models.MockMismatchReport) string {
	if r == nil {
		return ""
	}
	if mb := strings.TrimSpace(r.MatchBody); mb != "" {
		return mb
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if b, ok := obj["body"].(string); ok {
				return strings.TrimSpace(b)
			}
		}
		return ""
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if _, body, hasBody := strings.Cut(norm, "\n\n"); hasBody {
		return strings.TrimSpace(body)
	}
	return ""
}

func httpParsedBodiesMatch(live *parsedLiveAppStartMiss, rec *parsedRecAppStart, opts dynamicval.Options) bool {
	if rec.httpBody == "" {
		return live.httpBody == ""
	}
	if live.httpBody == "" {
		return false
	}
	if live.httpBody == rec.httpBody {
		return true
	}
	if rec.httpBodyJSONOK && live.httpBodyJSONOK {
		return mongoValuesMatchWithClock("", rec.httpBodyJSON, live.httpBodyJSON, opts)
	}
	return false
}
