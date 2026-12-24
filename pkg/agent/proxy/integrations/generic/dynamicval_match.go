package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	maxGenericDynamicValBytes      = 2 * 1024 * 1024
	oversizedPrefixBytes           = 64 * 1024
	maxGenericDynamicJSONNodes     = 65536
	maxGenericDynamicJSONDepth     = 32
	maxGenericDynamicArrayOrder    = 64
	maxBipartitePairChecks         = 4096
	maxBipartiteDFSSteps           = 16384
	maxGenericDynamicLineCount     = 2048
	maxGenericDynamicTokCount      = 512
	maxGenericDynamicEchoEntries   = 4096
	maxGenericBinaryUUIDSlots      = 4
	maxGenericDynamicParsedEntries = 4096
	maxGenericDynamicParsedBytes   = 8 * 1024 * 1024
	maxGenericDynamicTotalNodes    = 8 * 1024 * 1024
	maxGenericDynamicScopes        = 64
)

type genericVerdictKind uint8

const (
	verdictSame genericVerdictKind = iota
	verdictAppMade
	verdictUnclear
	verdictDifferent
)

func (k genericVerdictKind) String() string {
	switch k {
	case verdictSame:
		return "same"
	case verdictAppMade:
		return "app_made"
	case verdictUnclear:
		return "unclear"
	case verdictDifferent:
		return "different"
	default:
		return "unknown"
	}
}

type genericRefusalReason string

const (
	reasonMethod        genericRefusalReason = "method"
	reasonPathShape     genericRefusalReason = "path_shape"
	reasonCommand       genericRefusalReason = "command"
	reasonTableName     genericRefusalReason = "table_name"
	reasonKeyMismatch   genericRefusalReason = "key_mismatch"
	reasonItemCount     genericRefusalReason = "item_count"
	reasonMeaningHeader genericRefusalReason = "meaning_header"
	reasonDynamicVal    genericRefusalReason = "dynamicval_different"
)

type genericMatchVerdict struct {
	kind   genericVerdictKind
	reason genericRefusalReason
	place  string
}

// refuseGeneric is the sole constructor of verdictDifferent in the generic
// parser. Every refusal MUST name one of the closed-list reasons and a place.
func refuseGeneric(reason genericRefusalReason, place string) genericMatchVerdict {
	if place == "" {
		place = "payload"
	}
	return genericMatchVerdict{
		kind:   verdictDifferent,
		reason: reason,
		place:  place,
	}
}

func sameVerdict() genericMatchVerdict {
	return genericMatchVerdict{kind: verdictSame}
}

func appMadeVerdict() genericMatchVerdict {
	return genericMatchVerdict{kind: verdictAppMade}
}

func unclearVerdict(place string) genericMatchVerdict {
	return genericMatchVerdict{kind: verdictUnclear, place: place}
}

func (v genericMatchVerdict) isRefused() bool {
	return v.kind == verdictDifferent
}

var genericDynamicLiveJSONDecodeCount atomic.Int64

type compiledJSONObjEntry struct {
	key string
	val any
}

type compiledJSONObj struct {
	scalars    []compiledJSONObjEntry
	containers []compiledJSONObjEntry
	byKey      map[string]any
}

type preparedGenericPayload struct {
	raw         []byte
	isUTF8      bool
	isJSON      bool
	jsonKind    uint8 // 0=none, 1=object, 2=array, 3=other
	jsonLen     int
	jsonVal     any
	linesOnce   sync.Once
	lines       []textLinePart
	approxBytes int
}

func (p *preparedGenericPayload) getLines() []textLinePart {
	if p == nil {
		return nil
	}
	p.linesOnce.Do(func() {
		p.lines = splitLinesPreserveEOL(string(p.raw))
	})
	return p.lines
}

func compileJSONValue(v any) (any, int) {
	switch tv := v.(type) {
	case map[string]any:
		obj := &compiledJSONObj{
			byKey: make(map[string]any, len(tv)),
		}
		approx := 64 + len(tv)*48
		for k, child := range tv {
			compiledChild, childBytes := compileJSONValue(child)
			approx += len(k) + childBytes
			obj.byKey[k] = compiledChild
			switch compiledChild.(type) {
			case []any, *compiledJSONObj:
				obj.containers = append(obj.containers, compiledJSONObjEntry{key: k, val: compiledChild})
			default:
				obj.scalars = append(obj.scalars, compiledJSONObjEntry{key: k, val: compiledChild})
			}
		}
		slices.SortFunc(obj.scalars, func(a, b compiledJSONObjEntry) int {
			_, aStr := a.val.(string)
			_, bStr := b.val.(string)
			if aStr != bStr {
				if !aStr {
					return -1
				}
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		slices.SortFunc(obj.containers, func(a, b compiledJSONObjEntry) int {
			return strings.Compare(a.key, b.key)
		})
		return obj, approx
	case []any:
		out := make([]any, len(tv))
		approx := 32 + len(tv)*16
		for i, child := range tv {
			compiledChild, childBytes := compileJSONValue(child)
			out[i] = compiledChild
			approx += childBytes
		}
		return out, approx
	case string:
		return tv, len(tv) + 16
	case json.Number:
		return tv, len(tv) + 16
	default:
		return tv, 16
	}
}

func isUTF8TextPayload(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for _, b := range raw {
		if b < 0x20 && b != '\t' && b != '\r' && b != '\n' {
			return false
		}
		if b == 0x7f {
			return false
		}
	}
	return true
}

func prepareGenericPayload(raw []byte, countLive bool) *preparedGenericPayload {
	p := &preparedGenericPayload{
		raw:         raw,
		isUTF8:      isUTF8TextPayload(raw),
		approxBytes: len(raw) + 96,
	}
	if !p.isUTF8 {
		return p
	}
	trim := bytes.TrimSpace(raw)
	if looksLikeJSONContainer(trim) {
		if countLive {
			genericDynamicLiveJSONDecodeCount.Add(1)
		}
		if decoded, ok := decodeJSONUseNumber(trim); ok {
			compiled, approx := compileJSONValue(decoded)
			p.isJSON = true
			p.jsonVal = compiled
			p.approxBytes += approx
			switch cv := compiled.(type) {
			case *compiledJSONObj:
				p.jsonKind = 1
				p.jsonLen = len(cv.byKey)
			case []any:
				p.jsonKind = 2
				p.jsonLen = len(cv)
			default:
				p.jsonKind = 3
			}
		}
	}
	return p
}

type genericDynamicBinding struct {
	rec  string
	live string
}

type genericDynamicMatchOutcome struct {
	index         int
	bindings      []genericDynamicBinding
	echoEpoch     uint64
	scopeKey      genericDynamicScopeKey
	hasScope      bool
	unclear       bool
	unclearField  string
	unclearReason string
	lookAlike     bool
}

type genericDynamicEchoSlot struct{}

type genericDynamicScopeKey struct {
	scope        string
	stagingEpoch uint64
}

type genericAnsweredOwnLive struct {
	liveDigest [32]byte
	liveLen    int
	mock       *models.Mock
}

type genericDynamicScopeBindings struct {
	bound             map[string]string
	revBound          map[string]string
	answeredOwnLive   map[uint64][]genericAnsweredOwnLive
	answeredOwnCount  int
	noticed           bool
	unclearNoticed    bool
	incompleteNoticed bool
}

type genericDynamicEchoState struct {
	mu                   sync.Mutex
	ownConsumeMu         sync.Mutex
	epoch                uint64
	parsed               map[*models.Mock]*preparedGenericPayload
	parsedBytes          int
	scopes               map[genericDynamicScopeKey]*genericDynamicScopeBindings
	scopeOrder           []genericDynamicScopeKey
	setNoticed           bool
	setUnclearNoticed    bool
	setIncompleteNoticed bool
}

type genericRootUnwrapper interface {
	RootMockMemDb() integrations.MockMemDb
}

func unwrapGenericRootDB(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		u, ok := cur.(genericRootUnwrapper)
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

func genericDynamicSetEpoch(db integrations.MockMemDb) (uint64, bool) {
	if gen, ok := integrations.RecordedSetGenOf(db); ok && gen != 0 {
		return gen, true
	}
	if ep, ok := integrations.StagingEpochOf(db); ok && ep != 0 {
		return ep, true
	}
	if call := integrations.MarkCallRound(db); call.Read() {
		if ep := call.Epoch(); ep != 0 {
			return ep, true
		}
	}
	return 0, false
}

func genericDynamicScopeKeyOf(db integrations.MockMemDb) (genericDynamicScopeKey, bool) {
	if db == nil {
		return genericDynamicScopeKey{}, false
	}
	stagingEp, hasStg := integrations.StagingEpochOf(db)
	if !hasStg || stagingEp == 0 {
		if call := integrations.MarkCallRound(db); call.Read() {
			stagingEp = call.Epoch()
		}
	}
	scope := integrations.DynamicScopeKeyOf(db)
	return genericDynamicScopeKey{scope: scope, stagingEpoch: stagingEp}, true
}

func (s *genericDynamicEchoState) dropIfStale(db integrations.MockMemDb, restageEvent bool) bool {
	curEpoch, hasEpoch := genericDynamicSetEpoch(db)
	s.mu.Lock()
	defer s.mu.Unlock()
	// On an actual WhenRestaged callback (e.g. SetScopeMocks -count=2 rerun
	// where RecordedSetGen may stay unchanged), drop per-scope echo bindings so
	// a rerun never inherits stale bindings from a prior run. On the post-arm
	// check (restageEvent == false), drop ONLY if the epoch actually moved so
	// concurrent calls on the same epoch are never wiped.
	if restageEvent {
		s.scopes = nil
		s.scopeOrder = nil
		s.setNoticed = false
		s.setUnclearNoticed = false
		s.setIncompleteNoticed = false
	}
	if !hasEpoch || curEpoch == 0 || !integrations.KeptGeneration(curEpoch) || (s.epoch != 0 && curEpoch != s.epoch) {
		s.epoch = 0
		s.parsed = nil
		s.parsedBytes = 0
		s.scopes = nil
		s.scopeOrder = nil
		s.setNoticed = false
		s.setUnclearNoticed = false
		s.setIncompleteNoticed = false
		return true
	}
	return false
}

func (s *genericDynamicEchoState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapGenericRootDB(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, genericDynamicEchoSlot{}, func() {
		if !s.dropIfStale(target, true) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.dropIfStale(target, false)
}

func getGenericDynamicEcho(db integrations.MockMemDb) (*genericDynamicEchoState, uint64, genericDynamicScopeKey, bool) {
	if db == nil {
		return nil, 0, genericDynamicScopeKey{}, false
	}
	if t := reflect.TypeOf(db); t != nil && !t.Comparable() {
		return nil, 0, genericDynamicScopeKey{}, false
	}
	epoch, hasEpoch := genericDynamicSetEpoch(db)
	if !hasEpoch || epoch == 0 || !integrations.KeptGeneration(epoch) {
		return nil, 0, genericDynamicScopeKey{}, false
	}
	scopeKey, hasScope := genericDynamicScopeKeyOf(db)
	kept, ok := integrations.Keep(db, genericDynamicEchoSlot{}, func() any {
		return &genericDynamicEchoState{}
	})
	if !ok {
		return nil, epoch, scopeKey, false
	}
	st := kept.(*genericDynamicEchoState)
	needArm := false
	st.mu.Lock()
	if st.epoch != 0 && epoch < st.epoch {
		st.mu.Unlock()
		return nil, 0, genericDynamicScopeKey{}, false
	}
	if st.parsed == nil || epoch > st.epoch {
		st.epoch = epoch
		st.parsed = make(map[*models.Mock]*preparedGenericPayload)
		st.parsedBytes = 0
		st.scopes = nil
		st.scopeOrder = nil
		st.setNoticed = false
		st.setUnclearNoticed = false
		st.setIncompleteNoticed = false
		needArm = true
	}
	if hasScope {
		if st.scopes == nil {
			st.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
		}
		if _, exists := st.scopes[scopeKey]; !exists {
			st.evictOldestScopeLocked()
			st.scopes[scopeKey] = &genericDynamicScopeBindings{
				bound:    make(map[string]string),
				revBound: make(map[string]string),
			}
			st.scopeOrder = append(st.scopeOrder, scopeKey)
		}
	}
	st.mu.Unlock()
	if needArm {
		st.armWhenRestaged(db)
	}
	return st, epoch, scopeKey, hasScope
}

func (s *genericDynamicEchoState) lookup(scopeKey genericDynamicScopeKey, hasScope bool, rec string) (string, bool) {
	if s == nil || !hasScope {
		return "", false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	if sc == nil {
		s.mu.Unlock()
		return "", false
	}
	v, ok := sc.bound[rec]
	s.mu.Unlock()
	return v, ok
}

func (s *genericDynamicEchoState) lookupReverse(scopeKey genericDynamicScopeKey, hasScope bool, live string) (string, bool) {
	if s == nil || !hasScope {
		return "", false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	if sc == nil {
		s.mu.Unlock()
		return "", false
	}
	v, ok := sc.revBound[live]
	s.mu.Unlock()
	return v, ok
}

func (s *genericDynamicEchoState) hasBindings(scopeKey genericDynamicScopeKey, hasScope bool) bool {
	if s == nil || !hasScope {
		return false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	has := sc != nil && len(sc.bound) > 0
	s.mu.Unlock()
	return has
}

const maxGenericAnsweredOwnLiveEntries = 4096

func hashChunksSHA256(chunks [][]byte) ([32]byte, int) {
	h := sha256.New()
	total := 0
	for _, ch := range chunks {
		if len(ch) > 0 {
			_, _ = h.Write(ch)
			total += len(ch)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, total
}

// consumeOwnAndRecordLive atomically consumes an own mock and files it under
// the SHA-256 digest and byte length of the live request bytes it answered, so
// Door (b) repeat detection matches identical live calls in O(1) bounded memory
// (never recorded bytes of a mock taken by a look-alike) without racing
// concurrent identical live requests.
func consumeOwnAndRecordLive(serving, db integrations.MockMemDb, matched, updated *models.Mock, useOutsidePool, outside bool, reqBuff [][]byte, reqKey uint64) bool {
	if outside || integrations.OutsideTestView(db) {
		return consumeGenericMock(serving, db, matched, updated, useOutsidePool, false)
	}
	st, epoch, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		return consumeGenericMock(serving, db, matched, updated, useOutsidePool, false)
	}
	st.ownConsumeMu.Lock()
	defer st.ownConsumeMu.Unlock()
	if !consumeGenericMock(serving, db, matched, updated, useOutsidePool, false) {
		return false
	}
	digest, total := hashChunksSHA256(reqBuff)
	if total == 0 {
		return true
	}
	st.mu.Lock()
	if epoch == 0 || st.epoch == epoch {
		if st.scopes == nil {
			st.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
		}
		sc := st.scopes[scopeKey]
		if sc == nil {
			st.evictOldestScopeLocked()
			sc = &genericDynamicScopeBindings{
				bound:    make(map[string]string),
				revBound: make(map[string]string),
			}
			st.scopes[scopeKey] = sc
			st.scopeOrder = append(st.scopeOrder, scopeKey)
		}
		if sc.answeredOwnCount < maxGenericAnsweredOwnLiveEntries {
			if sc.answeredOwnLive == nil {
				sc.answeredOwnLive = make(map[uint64][]genericAnsweredOwnLive)
			}
			sc.answeredOwnLive[reqKey] = append(sc.answeredOwnLive[reqKey], genericAnsweredOwnLive{
				liveDigest: digest,
				liveLen:    total,
				mock:       matched,
			})
			sc.answeredOwnCount++
		}
	}
	st.mu.Unlock()
	return true
}

func lookupAnsweredOwnLive(db integrations.MockMemDb, reqBuff [][]byte, reqKey uint64) (*models.Mock, bool) {
	if db == nil || len(reqBuff) == 0 || integrations.OutsideTestView(db) {
		return nil, false
	}
	if _, oneView := answeredExchanges(db); !oneView {
		return nil, false
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		return nil, false
	}
	st.ownConsumeMu.Lock()
	defer st.ownConsumeMu.Unlock()
	st.mu.Lock()
	defer st.mu.Unlock()
	sc := st.scopes[scopeKey]
	if sc == nil || len(sc.answeredOwnLive) == 0 {
		return nil, false
	}
	bucket := sc.answeredOwnLive[reqKey]
	if len(bucket) == 0 {
		return nil, false
	}
	digest, total := hashChunksSHA256(reqBuff)
	for i := len(bucket) - 1; i >= 0; i-- {
		if bucket[i].mock != nil && bucket[i].liveLen == total && bucket[i].liveDigest == digest {
			return bucket[i].mock, true
		}
	}
	return nil, false
}

func recordGenericDynamicBindings(db integrations.MockMemDb, out genericDynamicMatchOutcome) {
	if len(out.bindings) == 0 {
		return
	}
	echo, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if echo == nil {
		return
	}
	if out.hasScope {
		scopeKey = out.scopeKey
		hasScope = true
	}
	if !hasScope {
		return
	}
	echo.recordBindings(out.echoEpoch, scopeKey, out.bindings)
}

func (s *genericDynamicEchoState) recordBindings(epoch uint64, scopeKey genericDynamicScopeKey, bindings []genericDynamicBinding) {
	if s == nil || len(bindings) == 0 {
		return
	}
	s.mu.Lock()
	if epoch != 0 && s.epoch != epoch {
		s.mu.Unlock()
		return
	}
	if s.scopes == nil {
		s.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
	}
	sc := s.scopes[scopeKey]
	if sc == nil {
		s.evictOldestScopeLocked()
		sc = &genericDynamicScopeBindings{
			bound:    make(map[string]string),
			revBound: make(map[string]string),
		}
		s.scopes[scopeKey] = sc
		s.scopeOrder = append(s.scopeOrder, scopeKey)
	}
	for _, b := range bindings {
		if b.rec != "" && b.live != "" {
			if _, exists := sc.bound[b.rec]; !exists && len(sc.bound) < maxGenericDynamicEchoEntries {
				if _, revExists := sc.revBound[b.live]; !revExists {
					sc.bound[b.rec] = b.live
					sc.revBound[b.live] = b.rec
				}
			}
		}
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) evictOldestScopeLocked() {
	for len(s.scopes) >= maxGenericDynamicScopes && len(s.scopeOrder) > 0 {
		oldest := s.scopeOrder[0]
		s.scopeOrder = s.scopeOrder[1:]
		delete(s.scopes, oldest)
	}
}

func (s *genericDynamicEchoState) boundCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := 0
	for _, sc := range s.scopes {
		n += len(sc.bound)
	}
	s.mu.Unlock()
	return n
}

func (s *genericDynamicEchoState) parsedCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := len(s.parsed)
	s.mu.Unlock()
	return n
}

func (s *genericDynamicEchoState) getOrPrepareCandidate(mock *models.Mock, epoch uint64) *preparedGenericPayload {
	if mock == nil {
		return nil
	}
	if s != nil {
		s.mu.Lock()
		if s.parsed != nil && (epoch == 0 || s.epoch == epoch) {
			if cached, ok := s.parsed[mock]; ok {
				s.mu.Unlock()
				return cached
			}
		}
		s.mu.Unlock()
	}
	recBytes, ok := recordedPayloadsBytes(mock.Spec.GenericRequests, maxGenericDynamicValBytes)
	if !ok || len(recBytes) == 0 {
		return nil
	}
	prep := prepareGenericPayload(recBytes, false)
	if s != nil {
		s.mu.Lock()
		if s.parsed != nil && (epoch == 0 || s.epoch == epoch) {
			if _, exists := s.parsed[mock]; !exists &&
				len(s.parsed) < maxGenericDynamicParsedEntries &&
				s.parsedBytes+prep.approxBytes <= maxGenericDynamicParsedBytes {
				s.parsed[mock] = prep
				s.parsedBytes += prep.approxBytes
			}
		}
		s.mu.Unlock()
	}
	return prep
}

func noteGenericDynamicIndexIncomplete(logger *zap.Logger, db integrations.MockMemDb, opts dynamicval.Options) {
	if logger == nil || (!opts.IndexIncomplete && len(opts.SkippedBodies) == 0) {
		return
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if strings.HasPrefix(scopeKey.scope, "exact:") {
			if !st.setIncompleteNoticed {
				st.setIncompleteNoticed = true
				first = true
			}
		} else if sc := st.scopes[scopeKey]; sc != nil && !sc.incompleteNoticed {
			sc.incompleteNoticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if !first {
		return
	}
	logger.Info("generic: dynamic-value origin index incomplete or skipped bodies (one notice per test set; failing closed on app-minted matches)",
		zap.Bool("index_incomplete", opts.IndexIncomplete),
		zap.Strings("skipped_bodies", opts.SkippedBodies))
}

func noteGenericDynamicValServe(logger *zap.Logger, db integrations.MockMemDb, mockName string, out genericDynamicMatchOutcome) {
	if logger == nil {
		return
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if out.hasScope {
		scopeKey = out.scopeKey
		hasScope = true
	}
	if out.unclear {
		first := st == nil || !hasScope
		if st != nil && hasScope {
			st.mu.Lock()
			if strings.HasPrefix(scopeKey.scope, "exact:") {
				if !st.setUnclearNoticed {
					st.setUnclearNoticed = true
					first = true
				}
			} else if sc := st.scopes[scopeKey]; sc != nil && !sc.unclearNoticed {
				sc.unclearNoticed = true
				first = true
			}
			st.mu.Unlock()
		}
		field := out.unclearField
		if field == "" {
			field = "payload"
		}
		reason := out.unclearReason
		if reason == "" {
			reason = "unclear_changing_value"
		}
		if first {
			logger.Info("generic: served unclear changing value (one notice per test set; further matches logged at debug)",
				zap.String("mock", mockName),
				zap.String("field", field),
				zap.String("reason", reason),
				zap.Bool("look_alike_recorded_order", out.lookAlike))
			return
		}
		logger.Debug("generic: served unclear changing value",
			zap.String("mock", mockName),
			zap.String("field", field),
			zap.String("reason", reason),
			zap.Bool("look_alike_recorded_order", out.lookAlike))
		return
	}

	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if strings.HasPrefix(scopeKey.scope, "exact:") {
			if !st.setNoticed {
				st.setNoticed = true
				first = true
			}
		} else if sc := st.scopes[scopeKey]; sc != nil && !sc.noticed {
			sc.noticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if first {
		logger.Info("generic: matched call using dynamic value rules (one notice per test set; further matches logged at debug)",
			zap.String("mock", mockName),
			zap.Bool("look_alike_recorded_order", out.lookAlike))
		return
	}
	logger.Debug("generic: matched call using dynamic value rules",
		zap.String("mock", mockName),
		zap.Bool("look_alike_recorded_order", out.lookAlike))
}

type genericDynamicFit struct {
	idx                 int
	mock                *models.Mock
	recPrep             *preparedGenericPayload
	recordedAt          time.Time
	bindings            []genericDynamicBinding
	usedDyn             bool
	usedExistingBinding bool
	echoConflict        bool
	usedArrayReorder    bool
	isJSON              bool
	anyUnclear          bool
	unclearField        string
	unclearReason       string
	opaqueBinaryDiff    bool
	cassExecDiff        bool
}

func (f genericDynamicFit) isOpaqueBinaryDiff() bool {
	return f.opaqueBinaryDiff || f.unclearReason == "binary_frame_diff"
}

func (f genericDynamicFit) isCassandraExecuteDiff() bool {
	return !f.isOpaqueBinaryDiff() && (f.cassExecDiff || f.unclearReason == "cassandra_execute_diff")
}

const minBinaryFrameDiffSim = 0.4

func binaryFitSimilarity(f genericDynamicFit, liveBytes []byte, liveStream byteStream, req *sentRequest, reqBuffs [][]byte, minSim float64, scratch *[]byte, old *[][][]byte) float64 {
	if f.mock != nil && len(f.mock.Spec.GenericRequests) > 0 && len(f.mock.Noise) > 0 && len(reqBuffs) > 0 {
		recorded := f.mock.Spec.GenericRequests
		nc := util.NewNoiseChecker(f.mock.Noise)
		if *scratch == nil {
			*scratch = make([]byte, streamScratchSize)
		}
		sim, noisy := bytesSimilarityWithThreshold(recorded, nc, req, minSim, *scratch)
		if noisy {
			if pieces := similarPieceSpans(recorded, reqBuffs, old); pieces != nil {
				if s := pieceSimilaritySpans(recorded, nc, pieces, *scratch); s > sim {
					sim = s
				}
			}
			return sim
		}
	}
	if f.recPrep == nil || len(f.recPrep.raw) == 0 {
		return 0
	}
	return exactJaccardStreams(
		len(f.recPrep.raw),
		chunksByteStream([][]byte{f.recPrep.raw}),
		len(liveBytes),
		liveStream,
		minSim,
	)
}

func pickMostSimilarBinaryFitWithFloor(cands []genericDynamicFit, liveBytes []byte, reqBuffs [][]byte, minSim float64) (genericDynamicFit, bool) {
	if len(cands) == 0 {
		return genericDynamicFit{}, false
	}
	if len(liveBytes) == 0 {
		return cands[0], true
	}
	if len(cands) == 1 && minSim < 0 {
		return cands[0], true
	}
	liveStream := chunksByteStream([][]byte{liveBytes})
	req := newSentRequest(reqBuffs)
	var scratch []byte
	var old [][][]byte
	bestIdx := -1
	bestSim := minSim
	for i, f := range cands {
		if (f.recPrep == nil || len(f.recPrep.raw) == 0) && (f.mock == nil || len(f.mock.Spec.GenericRequests) == 0) {
			continue
		}
		sim := binaryFitSimilarity(f, liveBytes, liveStream, req, reqBuffs, bestSim, &scratch, &old)
		if sim > bestSim {
			bestSim = sim
			bestIdx = i
		}
	}
	if bestIdx == -1 {
		if minSim < 0 {
			return cands[0], true
		}
		return genericDynamicFit{}, false
	}
	return cands[bestIdx], true
}

func pickTieredGenericDynamicFit(cands []genericDynamicFit, liveBytes []byte, reqBuffs [][]byte) (genericDynamicFit, bool) {
	var cassFits, binFits []genericDynamicFit
	for _, f := range cands {
		switch {
		case f.isOpaqueBinaryDiff():
			binFits = append(binFits, f)
		case f.isCassandraExecuteDiff():
			cassFits = append(cassFits, f)
		default:
			return f, true
		}
	}
	if len(cassFits) > 0 {
		if best, ok := pickMostSimilarBinaryFitWithFloor(cassFits, liveBytes, reqBuffs, -1.0); ok {
			return best, true
		}
	}
	if len(binFits) > 0 {
		return pickMostSimilarBinaryFitWithFloor(binFits, liveBytes, reqBuffs, minBinaryFrameDiffSim)
	}
	return genericDynamicFit{}, false
}

func pickBestGenericDynamicFit(fits []genericDynamicFit, liveBytes []byte, reqBuffs [][]byte) (genericDynamicFit, bool) {
	if len(fits) == 0 {
		return genericDynamicFit{}, false
	}
	if len(fits) == 1 && !fits[0].isOpaqueBinaryDiff() {
		return fits[0], true
	}
	var bound, okFits, conflict []genericDynamicFit
	for _, f := range fits {
		switch {
		case f.usedExistingBinding && !f.echoConflict:
			bound = append(bound, f)
		case !f.echoConflict:
			okFits = append(okFits, f)
		default:
			conflict = append(conflict, f)
		}
	}
	if len(bound) > 0 {
		if best, ok := pickTieredGenericDynamicFit(bound, liveBytes, reqBuffs); ok {
			return best, true
		}
	}
	if len(okFits) > 0 {
		if best, ok := pickTieredGenericDynamicFit(okFits, liveBytes, reqBuffs); ok {
			return best, true
		}
	}
	if len(conflict) > 0 {
		return pickTieredGenericDynamicFit(conflict, liveBytes, reqBuffs)
	}
	return genericDynamicFit{}, false
}

// findDynamicValMatchOutcomeWithOpts searches tcsMocks under exact matching for
// a matching recording (or recorded-order look-alike recordings differing only
// in app-minted, unclear, or reordered places) using baseOpts built ONCE at
// call arrival and decoding liveBytes at most ONCE.
func findDynamicValMatchOutcomeWithOpts(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternal(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, true, true)
}

func findDynamicValMatchOutcomeInternal(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, useEcho, allowUnclear bool) genericDynamicMatchOutcome {
	none := genericDynamicMatchOutcome{index: -1}
	if ctx != nil && ctx.Err() != nil {
		return none
	}
	if len(tcsMocks) == 0 || len(reqBuffs) == 0 || integrations.OutsideTestView(db) {
		return none
	}
	total := totalBytes(reqBuffs)
	if total == 0 {
		return none
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(db)
	if useEcho && (baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0) {
		noteGenericDynamicIndexIncomplete(logger, db, baseOpts)
	}

	matchEcho, matchHasScope := echo, hasScope
	if !useEcho {
		matchEcho, matchHasScope = nil, false
	}
	scopeHasBindings := useEcho && matchEcho.hasBindings(scopeKey, matchHasScope)

	var liveBytes []byte
	var livePrep *preparedGenericPayload
	var livePrefix []byte
	liveOversized := total > maxGenericDynamicValBytes
	if liveOversized {
		livePrefix = joinChunksPrefix(reqBuffs, oversizedPrefixBytes)
	} else {
		liveBytes = joinChunksBounded(reqBuffs, total)
		livePrep = prepareGenericPayload(liveBytes, true)
	}

	var orderedAppFits []genericDynamicFit
	var reorderedAppFits []genericDynamicFit
	var unclearFits []genericDynamicFit
	totalWork := 0

	for idx, mock := range tcsMocks {
		if ctx != nil && ctx.Err() != nil {
			return none
		}
		if mock == nil || len(mock.Spec.GenericRequests) == 0 {
			continue
		}
		if totalWork > maxGenericDynamicTotalNodes {
			if len(orderedAppFits) == 0 && len(reorderedAppFits) == 0 && len(unclearFits) == 0 {
				unclearFits = append(unclearFits, genericDynamicFit{
					idx:           idx,
					recordedAt:    mock.Spec.ReqTimestampMock,
					usedDyn:       true,
					anyUnclear:    true,
					unclearField:  "payload",
					unclearReason: "work_limit_exceeded",
				})
			}
			break
		}

		// Oversized path (> 2 MiB on either side): inspect bounded prefix
		// without multi-MiB decode allocations; refuse only a proven
		// difference found BEFORE the limit, else serve as verdictUnclear
		// naming "size_limit_exceeded".
		var recPrep *preparedGenericPayload
		candLivePrep := livePrep
		var candNoise *util.NoiseChecker
		usedMasked := false
		if !liveOversized && !hasRedactedRequestNoise(mock) {
			recPrep = echo.getOrPrepareCandidate(mock, echoEpoch)
		}
		if liveOversized || (recPrep == nil && recordedPayloadsExceedsLimit(mock.Spec.GenericRequests, maxGenericDynamicValBytes)) {
			recPrefix, recTotal, decOK := recordedPayloadsPrefix(mock.Spec.GenericRequests, oversizedPrefixBytes)
			if !decOK {
				unclearFits = append(unclearFits, genericDynamicFit{
					idx:           idx,
					recordedAt:    mock.Spec.ReqTimestampMock,
					usedDyn:       true,
					anyUnclear:    true,
					unclearField:  "payload",
					unclearReason: "decode_unclear",
				})
				continue
			}
			lp := livePrefix
			if lp == nil {
				lp = liveBytes
				if len(lp) > oversizedPrefixBytes {
					lp = lp[:oversizedPrefixBytes]
				}
			}
			opts := baseOpts
			opts.RecordedAt = mock.Spec.ReqTimestampMock
			ovSess := newDynamicMatchSession(ctx, opts, matchEcho, scopeKey, matchHasScope)
			v := matchOversizedPayloads(ovSess, recPrefix, lp, recTotal, total)
			if ovSess.aborted {
				return none
			}
			totalWork += *ovSess.budget + 1
			if v.isRefused() {
				continue
			}
			unclearFits = append(unclearFits, genericDynamicFit{
				idx:           idx,
				recordedAt:    mock.Spec.ReqTimestampMock,
				bindings:      ovSess.bindings,
				usedDyn:       true,
				echoConflict:  ovSess.echoConflict,
				anyUnclear:    true,
				unclearField:  "payload",
				unclearReason: "size_limit_exceeded",
			})
			continue
		}

		if hasRedactedRequestNoise(mock) {
			if recUnmasked, liveUnmasked, hasWholeMasked, ok := stripMaskedPiecesForDynamicVal(mock, reqBuffs, liveBytes); ok {
				recPrep = prepareGenericPayload(recUnmasked, false)
				candLivePrep = prepareGenericPayload(liveUnmasked, true)
				candNoise = util.NewNoiseChecker(mock.Noise)
				usedMasked = true
			} else if hasWholeMasked {
				if newSentRequest(reqBuffs).isRecordedMasked(mock.Spec.GenericRequests, util.NewNoiseChecker(mock.Noise)) {
					unclearFits = append(unclearFits, genericDynamicFit{
						idx:           idx,
						recordedAt:    mock.Spec.ReqTimestampMock,
						usedDyn:       true,
						anyUnclear:    true,
						unclearField:  "masked_piece",
						unclearReason: "masked_variable_length",
					})
				}
				continue
			} else {
				recPrep = echo.getOrPrepareCandidate(mock, echoEpoch)
				if recPrep == nil || livePrep == nil {
					continue
				}
				candNoise = util.NewNoiseChecker(mock.Noise)
				usedMasked = true
			}
		}
		if recPrep == nil || len(recPrep.raw) == 0 {
			continue
		}
		if candLivePrep.isJSON && recPrep.isJSON && (candLivePrep.jsonKind != recPrep.jsonKind || candLivePrep.jsonLen != recPrep.jsonLen) {
			totalWork++
			continue
		}
		opts := baseOpts
		opts.RecordedAt = mock.Spec.ReqTimestampMock
		res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, candLivePrep, opts, matchEcho, scopeKey, matchHasScope, true, candNoise, &totalWork)
		if res.aborted {
			return none
		}
		if !res.matched {
			continue
		}
		anyUnclear := res.anyUnclear || usedMasked
		unclearField := res.unclearField
		unclearReason := res.unclearReason
		if usedMasked && unclearReason == "" {
			unclearField = "masked_piece"
			unclearReason = "masked_and_dynamic"
		}
		fit := genericDynamicFit{
			idx:                 idx,
			mock:                mock,
			recPrep:             recPrep,
			recordedAt:          mock.Spec.ReqTimestampMock,
			bindings:            res.bindings,
			usedDyn:             res.usedDyn,
			usedExistingBinding: res.usedExistingBinding,
			echoConflict:        res.echoConflict,
			usedArrayReorder:    res.usedArrayReorder,
			isJSON:              res.isJSON,
			anyUnclear:          anyUnclear,
			unclearField:        unclearField,
			unclearReason:       unclearReason,
			opaqueBinaryDiff:    res.opaqueBinaryDiff,
			cassExecDiff:        res.cassExecDiff,
		}
		if anyUnclear {
			unclearFits = append(unclearFits, fit)
		} else if res.usedArrayReorder {
			reorderedAppFits = append(reorderedAppFits, fit)
		} else {
			orderedAppFits = append(orderedAppFits, fit)
		}
		if !useEcho {
			if !fit.isOpaqueBinaryDiff() {
				break
			}
			rankLiveBytes := liveBytes
			if len(rankLiveBytes) == 0 {
				rankLiveBytes = livePrefix
			}
			if _, ok := pickMostSimilarBinaryFitWithFloor([]genericDynamicFit{fit}, rankLiveBytes, reqBuffs, minBinaryFrameDiffSim); ok {
				break
			}
		}
		if !scopeHasBindings && len(orderedAppFits) >= 2 {
			// When the scope holds no existing echo bindings, no later
			// candidate can outrank orderedAppFits[0] via usedExistingBinding,
			// and len >= 2 already establishes lookAlike = true.
			break
		}
	}

	// Exact-array-order fits always outrank unordered-array fits so an
	// unordered-array recording can never steal an exact-array-order match.
	pickAppFits := orderedAppFits
	if len(pickAppFits) == 0 {
		pickAppFits = reorderedAppFits
	}
	if len(pickAppFits) == 1 {
		f := pickAppFits[0]
		return genericDynamicMatchOutcome{
			index:     f.idx,
			bindings:  f.bindings,
			echoEpoch: echoEpoch,
			scopeKey:  scopeKey,
			hasScope:  hasScope,
		}
	}
	rankLiveBytes := liveBytes
	if len(rankLiveBytes) == 0 {
		rankLiveBytes = livePrefix
	}
	if len(pickAppFits) > 1 {
		// List rule & look-alike rule: multiple unused recordings matching the
		// live call only via exact bytes, reordered lists/keys, or proven
		// app-made values are served in recorded order (with any already-bound
		// test pair winning over recorded order) and one notice per set --
		// without pairwise comparison between recordings.
		f, ok := pickBestGenericDynamicFit(pickAppFits, rankLiveBytes, reqBuffs)
		if !ok {
			return none
		}
		return genericDynamicMatchOutcome{
			index:     f.idx,
			bindings:  f.bindings,
			echoEpoch: echoEpoch,
			scopeKey:  scopeKey,
			hasScope:  hasScope,
			lookAlike: true,
		}
	}
	if !allowUnclear {
		return none
	}
	if len(unclearFits) >= 1 {
		// Look-alike rule: one or more unused recordings differing only at
		// app-made, unclear, or reordered places are served in recorded order
		// (with any already-bound pair winning over recorded order, structured
		// fits winning over cassandra_execute_diff and opaque
		// binary_frame_diff, cassandra_execute_diff ranked by similarity with
		// no floor, and opaque binary_frame_diff ranked by v3.13.23 binary
		// similarity with the 0.4 floor) and one Info notice per set.
		f, ok := pickBestGenericDynamicFit(unclearFits, rankLiveBytes, reqBuffs)
		if !ok {
			return none
		}
		return genericDynamicMatchOutcome{
			index:         f.idx,
			bindings:      f.bindings,
			echoEpoch:     echoEpoch,
			scopeKey:      scopeKey,
			hasScope:      hasScope,
			unclear:       true,
			unclearField:  f.unclearField,
			unclearReason: f.unclearReason,
			lookAlike:     len(unclearFits) > 1,
		}
	}
	return none
}

func joinChunksBounded(chunks [][]byte, total int) []byte {
	if len(chunks) == 1 {
		return chunks[0]
	}
	out := make([]byte, 0, total)
	for _, ch := range chunks {
		out = append(out, ch...)
	}
	return out
}

func joinChunksPrefix(chunks [][]byte, maxBytes int) []byte {
	out := make([]byte, 0, min(maxBytes, totalBytes(chunks)))
	for _, ch := range chunks {
		remain := maxBytes - len(out)
		if remain <= 0 {
			break
		}
		if len(ch) > remain {
			out = append(out, ch[:remain]...)
			break
		}
		out = append(out, ch...)
	}
	return out
}

func recordedPayloadsExceedsLimit(recorded []models.Payload, limit int) bool {
	total := 0
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			total += len(msg.Data)
			if total > limit {
				return true
			}
		case binaryPayload:
			if exceedsBase64DecodedLimit(msg.Data, limit-total) {
				return true
			}
			// Estimate decoded length conservatively without decoding.
			nonWS := len(msg.Data)
			if strings.ContainsAny(msg.Data, " \t\r\n") {
				nonWS = 0
				for i := 0; i < len(msg.Data); i++ {
					switch msg.Data[i] {
					case ' ', '\t', '\r', '\n':
						continue
					}
					nonWS++
				}
			}
			total += (nonWS / 4) * 3
			if total > limit {
				return true
			}
		default:
			return false
		}
	}
	return false
}

func decodeBase64Prefix(data string, maxBytes int) ([]byte, int, bool) {
	if maxBytes <= 0 {
		return nil, 0, true
	}
	// Collect up to ((maxBytes+2)/3)*4 non-whitespace base64 characters so we
	// decode ONLY the bounded prefix without allocating multi-MiB buffers.
	needEnc := ((maxBytes + 2) / 3) * 4
	clean := make([]byte, 0, min(needEnc, len(data)))
	totalNonWS := 0
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		totalNonWS++
		if len(clean) < needEnc {
			clean = append(clean, c)
		}
	}
	// Trim to multiple of 4 unless we consumed the entire input.
	if totalNonWS > len(clean) {
		clean = clean[:(len(clean)/4)*4]
	}
	if len(clean) == 0 {
		return nil, 0, true
	}
	dec, err := base64.StdEncoding.DecodeString(string(clean))
	if err != nil {
		dec, err = base64.RawStdEncoding.DecodeString(string(clean))
		if err != nil {
			return nil, 0, false
		}
	}
	if len(dec) > maxBytes {
		dec = dec[:maxBytes]
	}
	approxTotal := (totalNonWS / 4) * 3
	if approxTotal < len(dec) {
		approxTotal = len(dec)
	}
	return dec, approxTotal, true
}

func recordedPayloadsPrefix(recorded []models.Payload, maxBytes int) ([]byte, int, bool) {
	var out []byte
	totalEst := 0
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return nil, 0, false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			totalEst += len(msg.Data)
			if len(out) < maxBytes {
				take := min(maxBytes-len(out), len(msg.Data))
				out = append(out, msg.Data[:take]...)
			}
		case binaryPayload:
			remain := maxBytes - len(out)
			if remain > 0 {
				dec, est, ok := decodeBase64Prefix(msg.Data, remain)
				if !ok {
					return nil, 0, false
				}
				out = append(out, dec...)
				totalEst += est
			} else {
				totalEst += (len(msg.Data) / 4) * 3
			}
		default:
			return nil, 0, false
		}
	}
	return out, totalEst, true
}

func parseLeadingJSONScalars(prefix []byte) (map[string]any, bool) {
	trim := bytes.TrimSpace(prefix)
	if len(trim) == 0 || trim[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trim))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, false
	}
	out := make(map[string]any, 16)
	for len(out) < 64 {
		ktok, err := dec.Token()
		if err != nil {
			break
		}
		if d, ok := ktok.(json.Delim); ok && d == '}' {
			break
		}
		key, ok := ktok.(string)
		if !ok {
			break
		}
		vtok, err := dec.Token()
		if err != nil {
			break
		}
		if _, isDelim := vtok.(json.Delim); isDelim {
			// Skip shallow nested containers up to prefix boundary.
			depth := 1
			for depth > 0 {
				nt, err := dec.Token()
				if err != nil {
					return out, true
				}
				if nd, ok := nt.(json.Delim); ok {
					if nd == '{' || nd == '[' {
						depth++
					} else {
						depth--
					}
				}
			}
			continue
		}
		out[key] = vtok
	}
	return out, true
}

// matchOversizedPayloads compares bounded prefixes of payloads exceeding
// maxGenericDynamicValBytes. Any proven closed-list difference found BEFORE
// the limit refuses; otherwise returns verdictUnclear naming
// "size_limit_exceeded".
func matchOversizedPayloads(sess *dynamicMatchSession, recPrefix, livePrefix []byte, recTotal, liveTotal int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	// Check leading complete AMQP 0-9-1 frames inside the prefix.
	rFrames := parseLeadingAMQP091Frames(recPrefix)
	lFrames := parseLeadingAMQP091Frames(livePrefix)
	if len(rFrames) > 0 && len(lFrames) > 0 {
		n := min(len(rFrames), len(lFrames))
		for i := 0; i < n; i++ {
			rf, lf := rFrames[i], lFrames[i]
			if rf.frameType != lf.frameType {
				return refuseGeneric(reasonCommand, "amqp_frame_type")
			}
			if rf.channel != lf.channel {
				return refuseGeneric(reasonCommand, "amqp_channel")
			}
			switch rf.frameType {
			case 1:
				if v := matchAMQP091Method(sess, rf.payload, lf.payload); v.isRefused() {
					return v
				}
			case 2:
				if len(rf.payload) >= 14 && len(lf.payload) >= 14 {
					rClass := binary.BigEndian.Uint16(rf.payload[0:2])
					lClass := binary.BigEndian.Uint16(lf.payload[0:2])
					if rClass != lClass {
						return refuseGeneric(reasonCommand, "amqp_content_class")
					}
					if rClass == 60 {
						if v := matchAMQP091BasicProperties(sess, rf.payload[12:], lf.payload[12:]); v.isRefused() {
							return v
						}
					}
				}
			}
		}
		return sess.markUnclear("payload", "size_limit_exceeded")
	}

	rUTF8 := utf8.Valid(recPrefix)
	lUTF8 := utf8.Valid(livePrefix)
	if rUTF8 && lUTF8 {
		rTrim := bytes.TrimSpace(recPrefix)
		lTrim := bytes.TrimSpace(livePrefix)
		rLooksJSON := len(rTrim) > 0 && (rTrim[0] == '{' || rTrim[0] == '[')
		lLooksJSON := len(lTrim) > 0 && (lTrim[0] == '{' || lTrim[0] == '[')
		if rLooksJSON != lLooksJSON && (recTotal <= maxGenericDynamicValBytes || liveTotal <= maxGenericDynamicValBytes) {
			return refuseGeneric(reasonKeyMismatch, "payload")
		}
		if len(rTrim) > 0 && rTrim[0] == '{' && len(lTrim) > 0 && lTrim[0] == '{' {
			rScalars, rOK := parseLeadingJSONScalars(rTrim)
			lScalars, lOK := parseLeadingJSONScalars(lTrim)
			if rOK && lOK {
				keys := make([]string, 0, len(rScalars))
				for k := range rScalars {
					if _, exists := lScalars[k]; exists {
						keys = append(keys, k)
					}
				}
				slices.Sort(keys)
				for _, k := range keys {
					if v := matchJSONNodes(sess, k, rScalars[k], lScalars[k], 0); v.isRefused() {
						return v
					}
					if sess.aborted {
						return genericMatchVerdict{}
					}
				}
			}
			return sess.markUnclear("payload", "size_limit_exceeded")
		}
		// Non-JSON UTF-8 text: compare complete leading lines inside the prefix.
		rLines := splitLinesPreserveEOL(string(recPrefix))
		lLines := splitLinesPreserveEOL(string(livePrefix))
		// Drop the last possibly truncated line if payload exceeded prefix.
		if recTotal > len(recPrefix) && len(rLines) > 0 {
			rLines = rLines[:len(rLines)-1]
		}
		if liveTotal > len(livePrefix) && len(lLines) > 0 {
			lLines = lLines[:len(lLines)-1]
		}
		nLines := min(len(rLines), len(lLines))
		if nLines > maxGenericDynamicLineCount {
			nLines = maxGenericDynamicLineCount
		}
		for i := 0; i < nLines; i++ {
			if rLines[i].body == lLines[i].body {
				continue
			}
			if v := matchStructuredLine(sess, rLines[i].body, lLines[i].body, i == 0); v.isRefused() {
				return v
			}
			if sess.aborted {
				return genericMatchVerdict{}
			}
		}
		return sess.markUnclear("payload", "size_limit_exceeded")
	}
	return sess.markUnclear("payload", "size_limit_exceeded")
}

// judgeGenericPair judges a recorded/live raw byte pair through the closed-list
// generic verdict engine. Returns verdictSame, verdictAppMade, verdictUnclear,
// or verdictDifferent(reason, place).
func judgeGenericPair(ctx context.Context, recRaw, liveRaw []byte, opts dynamicval.Options) genericMatchVerdict {
	if ctx != nil && ctx.Err() != nil {
		return genericMatchVerdict{}
	}
	if bytes.Equal(recRaw, liveRaw) {
		return sameVerdict()
	}
	if len(recRaw) > maxGenericDynamicValBytes || len(liveRaw) > maxGenericDynamicValBytes {
		rp := recRaw
		if len(rp) > oversizedPrefixBytes {
			rp = rp[:oversizedPrefixBytes]
		}
		lp := liveRaw
		if len(lp) > oversizedPrefixBytes {
			lp = lp[:oversizedPrefixBytes]
		}
		sess := newDynamicMatchSession(ctx, opts, nil, genericDynamicScopeKey{}, false)
		return matchOversizedPayloads(sess, rp, lp, len(recRaw), len(liveRaw))
	}
	recPrep := prepareGenericPayload(recRaw, false)
	livePrep := prepareGenericPayload(liveRaw, false)
	res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, livePrep, opts, nil, genericDynamicScopeKey{}, false, true, nil, nil)
	return res.verdict
}

func recordedPayloadsBytes(recorded []models.Payload, limit int) ([]byte, bool) {
	var out []byte
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return nil, false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			if len(out)+len(msg.Data) > limit {
				return nil, false
			}
			out = append(out, msg.Data...)
		case binaryPayload:
			if exceedsBase64DecodedLimit(msg.Data, limit-len(out)) {
				return nil, false
			}
			dec, err := util.DecodeBase64(msg.Data)
			if err != nil || len(out)+len(dec) > limit {
				return nil, false
			}
			out = append(out, dec...)
		default:
			return nil, false
		}
	}
	return out, true
}

// exceedsBase64DecodedLimit reports whether base64-encoded data would decode to
// more than remain bytes without allocating or decoding large binary mocks.
func exceedsBase64DecodedLimit(data string, remain int) bool {
	if remain < 0 {
		return true
	}
	maxEnc := ((remain / 3) + 1) * 4
	if len(data) <= maxEnc {
		return false
	}
	if !strings.ContainsAny(data, " \t\r\n") {
		return true
	}
	nonWS := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			continue
		}
		nonWS++
		if nonWS > maxEnc {
			return true
		}
	}
	return false
}

type dynamicMatchResult struct {
	matched             bool
	aborted             bool
	verdict             genericMatchVerdict
	bindings            []genericDynamicBinding
	usedDyn             bool
	usedExistingBinding bool
	echoConflict        bool
	usedArrayReorder    bool
	isJSON              bool
	anyUnclear          bool
	unclearField        string
	unclearReason       string
	opaqueBinaryDiff    bool
	cassExecDiff        bool
}

type dynamicMatchSession struct {
	ctx                  context.Context
	opts                 dynamicval.Options
	echo                 *genericDynamicEchoState
	scopeKey             genericDynamicScopeKey
	hasScope             bool
	local                map[string]string
	localRev             map[string]string
	bindings             []genericDynamicBinding
	usedDyn              bool
	usedExistingBinding  bool
	echoConflict         bool
	aborted              bool
	dynCount             int
	anyUnclear           bool
	unclearCount         int
	usedArrayReorder     bool
	allowUnorderedArrays bool
	unclearField         string
	unclearReason        string
	opaqueBinaryDiff     bool
	cassExecDiff         bool
	budget               *int
	embeddedJSONDepth    int
	noiseChecker         *util.NoiseChecker
}

func newDynamicMatchSession(ctx context.Context, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool) *dynamicMatchSession {
	used := 0
	return &dynamicMatchSession{
		ctx:                  ctx,
		opts:                 opts,
		echo:                 echo,
		scopeKey:             scopeKey,
		hasScope:             hasScope,
		allowUnorderedArrays: true,
		budget:               &used,
	}
}

func (s *dynamicMatchSession) clone() *dynamicMatchSession {
	return &dynamicMatchSession{
		ctx:                  s.ctx,
		opts:                 s.opts,
		echo:                 s.echo,
		scopeKey:             s.scopeKey,
		hasScope:             s.hasScope,
		local:                cloneStringMap(s.local),
		localRev:             cloneStringMap(s.localRev),
		bindings:             append([]genericDynamicBinding(nil), s.bindings...),
		usedDyn:              s.usedDyn,
		usedExistingBinding:  s.usedExistingBinding,
		echoConflict:         s.echoConflict,
		aborted:              s.aborted,
		dynCount:             s.dynCount,
		anyUnclear:           s.anyUnclear,
		unclearCount:         s.unclearCount,
		usedArrayReorder:     s.usedArrayReorder,
		allowUnorderedArrays: s.allowUnorderedArrays,
		unclearField:         s.unclearField,
		unclearReason:        s.unclearReason,
		opaqueBinaryDiff:     s.opaqueBinaryDiff,
		cassExecDiff:         s.cassExecDiff,
		budget:               s.budget,
		embeddedJSONDepth:    s.embeddedJSONDepth,
		noiseChecker:         s.noiseChecker,
	}
}

func (s *dynamicMatchSession) adopt(other *dynamicMatchSession) {
	s.local = other.local
	s.localRev = other.localRev
	s.bindings = other.bindings
	s.usedDyn = other.usedDyn
	s.usedExistingBinding = other.usedExistingBinding
	s.echoConflict = other.echoConflict
	s.aborted = s.aborted || other.aborted
	s.dynCount = other.dynCount
	s.anyUnclear = other.anyUnclear
	s.unclearCount = other.unclearCount
	s.usedArrayReorder = other.usedArrayReorder
	s.unclearField = other.unclearField
	s.unclearReason = other.unclearReason
	s.opaqueBinaryDiff = other.opaqueBinaryDiff
	s.cassExecDiff = other.cassExecDiff
}

func (s *dynamicMatchSession) canceled() bool {
	if s.aborted {
		return true
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		s.aborted = true
		return true
	}
	return false
}

func (s *dynamicMatchSession) budgetExceeded() bool {
	return s.budget != nil && *s.budget > maxGenericDynamicJSONNodes
}

func (s *dynamicMatchSession) consumeNode() bool {
	if s.budget == nil {
		n := 1
		s.budget = &n
		return true
	}
	*s.budget++
	return *s.budget <= maxGenericDynamicJSONNodes
}

func (s *dynamicMatchSession) markUnclear(field, reason string) genericMatchVerdict {
	s.usedDyn = true
	s.anyUnclear = true
	s.unclearCount++
	if reason == "binary_frame_diff" {
		s.opaqueBinaryDiff = true
	}
	if s.unclearReason == "" {
		if field == "" {
			field = "payload"
		}
		if reason == "" {
			reason = "unclear_changing_value"
		}
		s.unclearField = field
		s.unclearReason = reason
	}
	return unclearVerdict(field)
}

func (s *dynamicMatchSession) bindLocal(recVal, liveVal string, persist bool) {
	if s.local == nil {
		s.local = make(map[string]string, 4)
		s.localRev = make(map[string]string, 4)
	}
	s.local[recVal] = liveVal
	s.localRev[liveVal] = recVal
	if persist {
		s.bindings = append(s.bindings, genericDynamicBinding{rec: recVal, live: liveVal})
	}
}

type bindingCheckStatus uint8

const (
	bindingNone bindingCheckStatus = iota
	bindingMatched
	bindingConflict
)

func (s *dynamicMatchSession) checkExistingBinding(recVal, liveVal string) bindingCheckStatus {
	if prev, exists := s.local[recVal]; exists {
		if prev == liveVal {
			s.usedDyn = true
			s.dynCount++
			return bindingMatched
		}
		return bindingConflict
	}
	if prevRec, exists := s.localRev[liveVal]; exists && prevRec != recVal {
		return bindingConflict
	}
	if prev, exists := s.echo.lookup(s.scopeKey, s.hasScope, recVal); exists {
		if prev == liveVal {
			if s.local != nil {
				s.local[recVal] = liveVal
				s.localRev[liveVal] = recVal
			}
			s.usedDyn = true
			s.usedExistingBinding = true
			s.dynCount++
			return bindingMatched
		}
		return bindingConflict
	}
	if prevRec, exists := s.echo.lookupReverse(s.scopeKey, s.hasScope, liveVal); exists && prevRec != recVal {
		return bindingConflict
	}
	return bindingNone
}

// tryProvenDynamicValue attempts a strictly proven VerdictAppMinted match
// (never returning a refusal and never marking unclear) for probe paths that
// will fall back to structural or full dynamicval matching if false.
func (s *dynamicMatchSession) tryProvenDynamicValue(fieldName, recVal, liveVal string) bool {
	if recVal == liveVal {
		return true
	}
	if recVal == "" || liveVal == "" {
		return false
	}
	switch s.checkExistingBinding(recVal, liveVal) {
	case bindingMatched:
		return true
	case bindingConflict:
		return false
	}
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, s.opts)
	if verdict != dynamicval.VerdictAppMinted {
		return false
	}
	s.usedDyn = true
	s.dynCount++
	if kind != dynamicval.KindTimestamp {
		s.bindLocal(recVal, liveVal, true)
	}
	return true
}

func (s *dynamicMatchSession) matchDynamicValue(fieldName, recVal, liveVal string) genericMatchVerdict {
	if recVal == liveVal {
		return sameVerdict()
	}
	if recVal == "" || liveVal == "" {
		return refuseGeneric(reasonDynamicVal, fieldName)
	}
	switch s.checkExistingBinding(recVal, liveVal) {
	case bindingMatched:
		return appMadeVerdict()
	case bindingConflict:
		// A known echo pair is ONLY an ordering preference, never a hard
		// refusal. Still refuse if dynamicval itself says Different.
		verdict, _, _ := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, s.opts)
		if verdict == dynamicval.VerdictDifferent {
			return refuseGeneric(reasonDynamicVal, fieldName)
		}
		s.echoConflict = true
		s.dynCount++
		return s.markUnclear(fieldName, "echo_conflict")
	}
	verdict, kind, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, s.opts)
	switch verdict {
	case dynamicval.VerdictAppMinted:
		s.usedDyn = true
		s.dynCount++
		// Timestamps advance continuously on the live clock and must not be pinned
		// in per-run echo bindings (two calls recorded in the same second can
		// legitimately replay across a 1-second boundary).
		if kind != dynamicval.KindTimestamp {
			s.bindLocal(recVal, liveVal, true)
		}
		return appMadeVerdict()
	case dynamicval.VerdictUnclear:
		// Structure rule: JSON container vs plain text refuses; JSON container
		// on both sides is compared structurally via matchJSONBytes (depth <= 2)
		// so inner dynamic values serve while changed business fields refuse.
		recIsJSON := looksLikeJSONContainerStr(recVal) && len(recVal) <= maxGenericDynamicValBytes && json.Valid([]byte(recVal))
		liveIsJSON := looksLikeJSONContainerStr(liveVal) && len(liveVal) <= maxGenericDynamicValBytes && json.Valid([]byte(liveVal))
		if recIsJSON != liveIsJSON {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		if recIsJSON && s.embeddedJSONDepth < 2 {
			sub := s.clone()
			sub.embeddedJSONDepth = s.embeddedJSONDepth + 1
			v := matchJSONBytes(sub, []byte(recVal), []byte(liveVal))
			if sub.aborted {
				s.aborted = true
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				return v
			}
			s.adopt(sub)
			return s.markUnclear(fieldName, reason)
		}
		s.dynCount++
		// Never bind VerdictUnclear values in local echo maps.
		return s.markUnclear(fieldName, reason)
	default:
		return refuseGeneric(reasonDynamicVal, fieldName)
	}
}

func makeDynamicMatchResult(sess *dynamicMatchSession, v genericMatchVerdict, isJSON bool) dynamicMatchResult {
	if sess.aborted {
		return dynamicMatchResult{aborted: true}
	}
	if v.isRefused() {
		return dynamicMatchResult{verdict: v}
	}
	if v.kind == verdictSame && (sess.anyUnclear || sess.usedDyn) {
		if sess.anyUnclear {
			v = unclearVerdict(sess.unclearField)
		} else {
			v = appMadeVerdict()
		}
	} else if v.kind == verdictAppMade && sess.anyUnclear {
		v = unclearVerdict(sess.unclearField)
	}
	return dynamicMatchResult{
		matched:             true,
		verdict:             v,
		bindings:            sess.bindings,
		usedDyn:             sess.usedDyn,
		usedExistingBinding: sess.usedExistingBinding,
		echoConflict:        sess.echoConflict,
		usedArrayReorder:    sess.usedArrayReorder,
		isJSON:              isJSON,
		anyUnclear:          sess.anyUnclear,
		unclearField:        sess.unclearField,
		unclearReason:       sess.unclearReason,
		opaqueBinaryDiff:    sess.opaqueBinaryDiff,
		cassExecDiff:        sess.cassExecDiff,
	}
}

func matchGenericDynamicPreparedWithArraysNoise(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, totalWork *int) dynamicMatchResult {
	if ctx != nil && ctx.Err() != nil {
		return dynamicMatchResult{aborted: true}
	}
	if recPrep == nil || livePrep == nil {
		return dynamicMatchResult{}
	}
	if bytes.Equal(recPrep.raw, livePrep.raw) {
		return dynamicMatchResult{matched: true, verdict: sameVerdict()}
	}
	if recPrep.isUTF8 && livePrep.isUTF8 {
		sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		sess.allowUnorderedArrays = allowUnorderedArrays
		sess.noiseChecker = noiseChecker
		defer func() {
			if totalWork != nil && sess.budget != nil {
				*totalWork += *sess.budget + 1
			}
		}()

		if recPrep.isJSON && livePrep.isJSON {
			v := matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
			return makeDynamicMatchResult(sess, v, true)
		}
		if recPrep.isJSON != livePrep.isJSON {
			return dynamicMatchResult{verdict: refuseGeneric(reasonKeyMismatch, "payload")}
		}

		v := matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines())
		if !sess.aborted && !v.isRefused() {
			return makeDynamicMatchResult(sess, v, false)
		}
		if !sess.aborted && matchBinaryObjectPayload(recPrep.raw, livePrep.raw, true) {
			uv := sess.markUnclear("binary_body", "binary_object_diff")
			return makeDynamicMatchResult(sess, uv, false)
		}
		// Never fall through to binary UUID matching for valid UTF-8 text:
		// ASCII '@'-'O' at byte 6 plus UTF-8 continuation bytes at byte 8
		// would otherwise mimic RFC 4122 UUID v4 version/variant bits.
		return makeDynamicMatchResult(sess, v, false)
	}

	if recPrep.isUTF8 != livePrep.isUTF8 {
		// One payload is pure UTF-8 text and the other is a binary wire frame:
		// allow only when both carry the same binary container magic (e.g. an
		// ASCII-only PDF vs a binary-stream PDF); otherwise refuse cleanly so
		// text mocks never steal binary frames or vice versa.
		binSess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		binSess.allowUnorderedArrays = allowUnorderedArrays
		binSess.noiseChecker = noiseChecker
		defer func() {
			if totalWork != nil && binSess.budget != nil {
				*totalWork += *binSess.budget + 1
			}
		}()
		if handled, v := matchBinaryObjectWithPrefix(binSess, recPrep.raw, livePrep.raw); handled {
			return makeDynamicMatchResult(binSess, v, false)
		}
		if matchBinaryObjectPayload(recPrep.raw, livePrep.raw, false) {
			uv := binSess.markUnclear("binary_body", "binary_object_diff")
			return makeDynamicMatchResult(binSess, uv, false)
		}
		return dynamicMatchResult{verdict: refuseGeneric(reasonKeyMismatch, "payload")}
	}

	// Binary wire frames: check 16-byte binary UUIDs, AMQP 0-9-1 frames,
	// Cassandra native opcodes, binary container types, 8-byte/varint binary
	// timestamps, printable text/JSON runs (equal or variable length), and
	// binary object containers (PDF/ZIP/PNG/JPEG/GZIP).
	binSess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
	binSess.allowUnorderedArrays = allowUnorderedArrays
	binSess.noiseChecker = noiseChecker
	defer func() {
		if totalWork != nil && binSess.budget != nil {
			*totalWork += *binSess.budget + 1
		}
	}()
	if handled, v := matchBinaryUUIDSegments(binSess, recPrep.raw, livePrep.raw); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if handled, v := matchAMQP091Frames(binSess, recPrep.raw, livePrep.raw); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if hasAMQP091FramePrefix(recPrep.raw) != hasAMQP091FramePrefix(livePrep.raw) {
		return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "amqp_frame_type")}
	}
	if rOp, rCass := parseCassandraRequestOpcode(recPrep.raw); rCass {
		if lOp, lCass := parseCassandraRequestOpcode(livePrep.raw); lCass && rOp != lOp {
			return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "cassandra_opcode")}
		}
	}
	if rLDAPOp, rLDAP := parseLDAPBERRequestOp(recPrep.raw); rLDAP || func() bool { _, ok := parseLDAPBERRequestOp(livePrep.raw); return ok }() {
		lLDAPOp, lLDAP := parseLDAPBERRequestOp(livePrep.raw)
		if rLDAP != lLDAP {
			return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "ldap_frame_type")}
		}
		if rLDAPOp != lLDAPOp {
			return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "ldap_opcode")}
		}
	}
	if rObj, lObj := detectBinaryObjectMagic(recPrep.raw), detectBinaryObjectMagic(livePrep.raw); (rObj >= 0 || lObj >= 0) && rObj != lObj {
		return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "binary_object_type")}
	}
	if handled, v := matchBinaryTimestampSegments(binSess, recPrep.raw, livePrep.raw); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	rExecID, rExec := parseCassandraExecutePrepID(recPrep.raw)
	lExecID, lExec := parseCassandraExecutePrepID(livePrep.raw)
	sameCassExec := rExec && lExec && bytes.Equal(rExecID, lExecID)
	if handled, v := matchBinaryFramedTextRuns(binSess, recPrep.raw, livePrep.raw); handled {
		if !v.isRefused() && sameCassExec && binSess.anyUnclear {
			binSess.opaqueBinaryDiff = false
			binSess.cassExecDiff = true
			if binSess.unclearReason == "binary_frame_diff" {
				binSess.unclearField = "cassandra_execute"
				binSess.unclearReason = "cassandra_execute_diff"
			}
		}
		return makeDynamicMatchResult(binSess, v, false)
	}
	if matchBinaryObjectPayload(recPrep.raw, livePrep.raw, false) {
		uv := binSess.markUnclear("binary_body", "binary_object_diff")
		return makeDynamicMatchResult(binSess, uv, false)
	}
	if sameCassExec {
		binSess.cassExecDiff = true
		uv := binSess.markUnclear("cassandra_execute", "cassandra_execute_diff")
		return makeDynamicMatchResult(binSess, uv, false)
	}
	uv := binSess.markUnclear("binary_frame", "binary_frame_diff")
	return makeDynamicMatchResult(binSess, uv, false)
}

func hasAMQP091FramePrefix(raw []byte) bool {
	if len(raw) < 8 || len(raw) > maxGenericDynamicValBytes {
		return false
	}
	ft := raw[0]
	if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
		return false
	}
	sz := binary.BigEndian.Uint32(raw[3:7])
	if uint64(sz)+8 > uint64(len(raw)) {
		return false
	}
	return raw[7+int(sz)] == 0xce
}

func parseCassandraRequestOpcode(raw []byte) (byte, bool) {
	if len(raw) < 9 {
		return 0, false
	}
	ver := raw[0]
	if ver < 0x03 || ver > 0x05 {
		return 0, false
	}
	if raw[1]&^0x0f != 0 {
		return 0, false
	}
	op := raw[4]
	switch op {
	case 0x01, 0x05, 0x07, 0x09, 0x0a, 0x0b, 0x0d, 0x0f:
	default:
		return 0, false
	}
	bodyLen := binary.BigEndian.Uint32(raw[5:9])
	if uint64(bodyLen)+9 != uint64(len(raw)) {
		return 0, false
	}
	return op, true
}

// parseCassandraExecutePrepID extracts the prepared statement ID from a
// structurally valid Cassandra native v3..v5 EXECUTE (0x0a) frame.
func parseCassandraExecutePrepID(raw []byte) ([]byte, bool) {
	op, ok := parseCassandraRequestOpcode(raw)
	if !ok || op != 0x0a || len(raw) < 12 {
		return nil, false
	}
	prepLen := int(binary.BigEndian.Uint16(raw[9:11]))
	if prepLen == 0 || prepLen > 64 || 11+prepLen > len(raw) {
		return nil, false
	}
	return raw[11 : 11+prepLen], true
}

func parseBERLength(raw []byte, pos int) (int, int, bool) {
	if pos >= len(raw) {
		return 0, 0, false
	}
	b := raw[pos]
	if b < 0x80 {
		return int(b), pos + 1, true
	}
	nBytes := int(b & 0x7f)
	if nBytes == 0 || nBytes > 4 || pos+1+nBytes > len(raw) {
		return 0, 0, false
	}
	length := 0
	for i := 0; i < nBytes; i++ {
		length = (length << 8) | int(raw[pos+1+i])
	}
	if length < 0x80 {
		return 0, 0, false
	}
	return length, pos + 1 + nBytes, true
}

// parseLDAPBERRequestOp validates an RFC 4511 LDAPv3 BER request envelope
// (SEQUENCE { messageID INTEGER, protocolOp CHOICE, controls OPTIONAL }) and
// returns the application request tag and true when raw is an LDAP request.
func parseLDAPBERRequestOp(raw []byte) (byte, bool) {
	if len(raw) < 7 || raw[0] != 0x30 {
		return 0, false
	}
	seqLen, pos, ok := parseBERLength(raw, 1)
	if !ok || seqLen < 5 {
		return 0, false
	}
	seqEnd := pos + seqLen
	// Integer messageID (tag 0x02, length 1..4, non-negative).
	if pos >= len(raw) || raw[pos] != 0x02 {
		return 0, false
	}
	idLen, idStart, ok := parseBERLength(raw, pos+1)
	if !ok || idLen < 1 || idLen > 4 || idStart+idLen >= len(raw) {
		return 0, false
	}
	if raw[idStart]&0x80 != 0 {
		return 0, false
	}
	opPos := idStart + idLen
	if opPos >= len(raw) {
		return 0, false
	}
	op := raw[opPos]
	switch op {
	case 0x42, // UnbindRequest
		0x4a, // DelRequest
		0x50, // AbandonRequest
		0x60, // BindRequest
		0x63, // SearchRequest
		0x66, // ModifyRequest
		0x68, // AddRequest
		0x6c, // ModifyDNRequest
		0x6e, // CompareRequest
		0x77: // ExtendedRequest
	default:
		return 0, false
	}
	opLen, opBodyStart, ok := parseBERLength(raw, opPos+1)
	if !ok {
		return 0, false
	}
	opEnd := opBodyStart + opLen
	if seqEnd == len(raw) {
		if opEnd == seqEnd {
			return op, true
		}
		if opEnd < seqEnd && raw[opEnd] == 0xa0 {
			ctrlLen, ctrlStart, ok := parseBERLength(raw, opEnd+1)
			if ok && ctrlStart+ctrlLen == seqEnd {
				return op, true
			}
		}
		return 0, false
	}
	// Accept self-consistent BER envelope headers whose declared sequence end
	// matches opEnd closely even on short test/partial frames.
	if opEnd == seqEnd && opBodyStart < len(raw) && seqEnd > len(raw) && seqEnd <= len(raw)+16 {
		return op, true
	}
	return 0, false
}

func detectBinaryObjectMagic(raw []byte) int {
	for idx, spec := range genericBinaryObjectSpecs {
		pos := bytes.Index(raw, spec.magic)
		if pos < 0 || len(raw)-pos < spec.minBody {
			continue
		}
		if spec.isPDF {
			if pos > 0 && raw[pos-1] != '\n' {
				continue
			}
			if isUTF8TextPayload(raw) && !bytes.HasSuffix(bytes.TrimSpace(raw), []byte("%%EOF")) {
				continue
			}
		}
		return idx
	}
	return -1
}

const minGenericBinaryTextRunBytes = 8

type amqp091Frame struct {
	frameType byte
	channel   uint16
	payload   []byte
}

func parseAMQP091Frames(b []byte) ([]amqp091Frame, bool) {
	if len(b) < 8 || len(b) > maxGenericDynamicValBytes {
		return nil, false
	}
	var frames []amqp091Frame
	pos := 0
	for pos < len(b) {
		if len(b)-pos < 8 {
			return nil, false
		}
		ft := b[pos]
		if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
			return nil, false
		}
		ch := binary.BigEndian.Uint16(b[pos+1 : pos+3])
		szU32 := binary.BigEndian.Uint32(b[pos+3 : pos+7])
		if szU32 > uint32(len(b)-pos-8) {
			return nil, false
		}
		sz := int(szU32)
		if ft == 8 && sz != 0 {
			return nil, false
		}
		if b[pos+7+sz] != 0xce {
			return nil, false
		}
		frames = append(frames, amqp091Frame{
			frameType: ft,
			channel:   ch,
			payload:   b[pos+7 : pos+7+sz],
		})
		pos += 8 + sz
	}
	return frames, len(frames) > 0
}

// parseLeadingAMQP091Frames parses any complete leading AMQP 0-9-1 frames from
// a bounded prefix of an oversized payload (> 2 MiB) so method/property diffs
// before the oversized body still refuse cleanly.
func parseLeadingAMQP091Frames(b []byte) []amqp091Frame {
	var frames []amqp091Frame
	pos := 0
	for len(b)-pos >= 8 {
		ft := b[pos]
		if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
			return nil
		}
		ch := binary.BigEndian.Uint16(b[pos+1 : pos+3])
		szU32 := binary.BigEndian.Uint32(b[pos+3 : pos+7])
		if szU32 > uint32(len(b)-pos-8) {
			break
		}
		sz := int(szU32)
		if ft == 8 && sz != 0 {
			return nil
		}
		if b[pos+7+sz] != 0xce {
			return nil
		}
		frames = append(frames, amqp091Frame{
			frameType: ft,
			channel:   ch,
			payload:   b[pos+7 : pos+7+sz],
		})
		pos += 8 + sz
	}
	return frames
}

func readAMQPShortStr(b []byte, pos int) (string, int, bool) {
	if pos >= len(b) {
		return "", pos, false
	}
	n := int(b[pos])
	pos++
	if pos+n > len(b) {
		return "", pos, false
	}
	return string(b[pos : pos+n]), pos + n, true
}

func readAMQPLongBytes(b []byte, pos int) ([]byte, int, bool) {
	if pos+4 > len(b) {
		return nil, pos, false
	}
	nU32 := binary.BigEndian.Uint32(b[pos : pos+4])
	pos += 4
	if nU32 > uint32(len(b)-pos) {
		return nil, pos, false
	}
	n := int(nU32)
	return b[pos : pos+n], pos + n, true
}

type amqp091FieldVal struct {
	kind byte
	raw  []byte
}

func readAMQP091FieldVal(b []byte, pos int) (amqp091FieldVal, int, bool) {
	if pos >= len(b) {
		return amqp091FieldVal{}, pos, false
	}
	kind := b[pos]
	pos++
	var raw []byte
	var ok bool
	switch kind {
	case 'S', 'F', 'x', 'A':
		raw, pos, ok = readAMQPLongBytes(b, pos)
		if !ok {
			return amqp091FieldVal{}, pos, false
		}
	case 't', 'b', 'B':
		if pos+1 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+1]
		pos++
	case 's', 'u', 'U':
		if pos+2 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+2]
		pos += 2
	case 'I', 'i', 'f':
		if pos+4 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+4]
		pos += 4
	case 'D':
		if pos+5 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+5]
		pos += 5
	case 'l', 'L', 'T', 'd':
		if pos+8 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+8]
		pos += 8
	case 'V':
		raw = nil
	default:
		return amqp091FieldVal{}, pos, false
	}
	return amqp091FieldVal{kind: kind, raw: raw}, pos, true
}

func parseAMQP091FieldTable(b []byte) (map[string]amqp091FieldVal, []string, bool) {
	out := make(map[string]amqp091FieldVal)
	var order []string
	pos := 0
	for pos < len(b) {
		key, nextPos, ok := readAMQPShortStr(b, pos)
		if !ok || nextPos >= len(b) {
			return nil, nil, false
		}
		if _, dup := out[key]; dup {
			return nil, nil, false
		}
		val, valEnd, ok := readAMQP091FieldVal(b, nextPos)
		if !ok {
			return nil, nil, false
		}
		out[key] = val
		order = append(order, key)
		pos = valEnd
	}
	return out, order, pos == len(b)
}

func parseAMQP091FieldArray(b []byte) ([]amqp091FieldVal, bool) {
	var out []amqp091FieldVal
	pos := 0
	for pos < len(b) {
		val, nextPos, ok := readAMQP091FieldVal(b, pos)
		if !ok {
			return nil, false
		}
		out = append(out, val)
		pos = nextPos
	}
	return out, pos == len(b)
}

func formatAMQP091NumericVal(v amqp091FieldVal) (string, bool) {
	switch v.kind {
	case 'b':
		return strconv.FormatInt(int64(int8(v.raw[0])), 10), true
	case 'B':
		return strconv.FormatUint(uint64(v.raw[0]), 10), true
	case 's':
		return strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(v.raw))), 10), true
	case 'u', 'U':
		return strconv.FormatUint(uint64(binary.BigEndian.Uint16(v.raw)), 10), true
	case 'I':
		return strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(v.raw))), 10), true
	case 'i':
		return strconv.FormatUint(uint64(binary.BigEndian.Uint32(v.raw)), 10), true
	case 'l':
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(v.raw)), 10), true
	case 'L', 'T':
		return strconv.FormatUint(binary.BigEndian.Uint64(v.raw), 10), true
	case 'f':
		f := math.Float32frombits(binary.BigEndian.Uint32(v.raw))
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return "", false
		}
		return strconv.FormatFloat(float64(f), 'f', -1, 32), true
	case 'd':
		f := math.Float64frombits(binary.BigEndian.Uint64(v.raw))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		if math.Abs(f) > 1e18 {
			return strconv.FormatFloat(f, 'g', -1, 64), true
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	case 'D':
		scale := v.raw[0]
		unscaled := int32(binary.BigEndian.Uint32(v.raw[1:5]))
		neg := unscaled < 0
		var u uint64
		if neg {
			u = uint64(-int64(unscaled))
		} else {
			u = uint64(unscaled)
		}
		digits := strconv.FormatUint(u, 10)
		var out string
		if scale == 0 {
			out = digits
		} else if int(scale) >= len(digits) {
			out = "0." + strings.Repeat("0", int(scale)-len(digits)) + digits
		} else {
			cut := len(digits) - int(scale)
			out = digits[:cut] + "." + digits[cut:]
		}
		if neg {
			out = "-" + out
		}
		return out, true
	default:
		return "", false
	}
}

func matchAMQP091FieldVal(sess *dynamicMatchSession, key string, rv, lv amqp091FieldVal, depth int) genericMatchVerdict {
	if rv.kind != lv.kind {
		rNum, rOK := formatAMQP091NumericVal(rv)
		lNum, lOK := formatAMQP091NumericVal(lv)
		if rOK && lOK {
			return sess.matchDynamicValue(key, rNum, lNum)
		}
		return refuseGeneric(reasonDynamicVal, key)
	}
	if bytes.Equal(rv.raw, lv.raw) {
		return sameVerdict()
	}
	switch rv.kind {
	case 'S':
		return matchTokenOrSegmented(sess, key, string(rv.raw), string(lv.raw))
	case 't':
		rBool := "false"
		if rv.raw[0] != 0 {
			rBool = "true"
		}
		lBool := "false"
		if lv.raw[0] != 0 {
			lBool = "true"
		}
		return sess.matchDynamicValue(key, rBool, lBool)
	case 'b', 'B', 's', 'u', 'U', 'I', 'i', 'l', 'L', 'T', 'f', 'd', 'D':
		rNum, rOK := formatAMQP091NumericVal(rv)
		lNum, lOK := formatAMQP091NumericVal(lv)
		if !rOK || !lOK {
			return sess.markUnclear(key, "amqp_float_nan_inf")
		}
		return sess.matchDynamicValue(key, rNum, lNum)
	case 'x':
		if handled, v := matchBinaryUUIDSegments(sess, rv.raw, lv.raw); handled {
			return v
		}
		if handled, v := matchBinaryTimestampSegments(sess, rv.raw, lv.raw); handled {
			return v
		}
		return sess.markUnclear(key, "amqp_byte_array_diff")
	case 'F':
		return matchAMQP091FieldTable(sess, rv.raw, lv.raw, depth+1)
	case 'A':
		return matchAMQP091FieldArray(sess, key, rv.raw, lv.raw, depth+1)
	case 'V':
		return sameVerdict()
	default:
		return sess.markUnclear(key, "amqp_unknown_field_type")
	}
}

func matchAMQP091FieldArray(sess *dynamicMatchSession, key string, rArr, lArr []byte, depth int) genericMatchVerdict {
	if bytes.Equal(rArr, lArr) {
		return sameVerdict()
	}
	if depth > 4 {
		return sess.markUnclear(key, "depth_limit_exceeded")
	}
	if !sess.consumeNode() {
		return sess.markUnclear(key, "work_limit_exceeded")
	}
	rVals, rOK := parseAMQP091FieldArray(rArr)
	lVals, lOK := parseAMQP091FieldArray(lArr)
	if !rOK || !lOK {
		return sess.markUnclear(key, "amqp_parse_unclear")
	}
	if len(rVals) != len(lVals) {
		return refuseGeneric(reasonItemCount, key)
	}
	for i := range rVals {
		if !sess.consumeNode() {
			return sess.markUnclear(key, "work_limit_exceeded")
		}
		if v := matchAMQP091FieldVal(sess, key, rVals[i], lVals[i], depth); v.isRefused() {
			return v
		}
		if sess.aborted {
			return genericMatchVerdict{}
		}
	}
	return appMadeVerdict()
}

func matchAMQP091FieldTable(sess *dynamicMatchSession, rTbl, lTbl []byte, depth int) genericMatchVerdict {
	if bytes.Equal(rTbl, lTbl) {
		return sameVerdict()
	}
	if depth > 4 {
		return sess.markUnclear("amqp_headers", "depth_limit_exceeded")
	}
	if !sess.consumeNode() {
		return sess.markUnclear("amqp_headers", "work_limit_exceeded")
	}
	rMap, rOrder, rOK := parseAMQP091FieldTable(rTbl)
	lMap, lOrder, lOK := parseAMQP091FieldTable(lTbl)
	if !rOK || !lOK {
		return sess.markUnclear("amqp_headers", "amqp_parse_unclear")
	}
	if len(rMap) != len(lMap) {
		return refuseGeneric(reasonKeyMismatch, "amqp_headers")
	}
	keys := make([]string, 0, len(rMap))
	for k := range rMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !sess.consumeNode() {
			return sess.markUnclear(k, "work_limit_exceeded")
		}
		rv := rMap[k]
		lv, exists := lMap[k]
		if !exists {
			return refuseGeneric(reasonKeyMismatch, k)
		}
		if v := matchAMQP091FieldVal(sess, k, rv, lv, depth); v.isRefused() {
			return v
		}
		if sess.aborted {
			return genericMatchVerdict{}
		}
	}
	if !slices.Equal(rOrder, lOrder) {
		sess.usedArrayReorder = true
	}
	return appMadeVerdict()
}

func matchAMQP091BasicProperties(sess *dynamicMatchSession, rProps, lProps []byte) genericMatchVerdict {
	if len(rProps) < 2 || len(lProps) < 2 {
		return sess.markUnclear("amqp_properties", "amqp_parse_unclear")
	}
	rFlags := binary.BigEndian.Uint16(rProps[:2])
	lFlags := binary.BigEndian.Uint16(lProps[:2])
	if rFlags != lFlags {
		const meaningMask uint16 = (1 << 15) | (1 << 14) | (1 << 12) | (1 << 11) | (1 << 4)
		if (rFlags^lFlags)&meaningMask != 0 {
			return refuseGeneric(reasonMeaningHeader, "amqp_properties")
		}
		return refuseGeneric(reasonKeyMismatch, "amqp_properties")
	}
	if bytes.Equal(rProps, lProps) {
		return sameVerdict()
	}
	// Continuation flag (bit 0) or reserved bit 1: unparsed extension -> Unclear.
	if rFlags&0x0003 != 0 {
		return sess.markUnclear("amqp_properties", "amqp_parse_unclear")
	}
	rPos, lPos := 2, 2
	matchMeaningShort := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs != ls {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}
	matchDynamicShort := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs == ls {
			return sameVerdict()
		}
		return matchTokenOrSegmented(sess, fieldName, rs, ls)
	}
	matchMeaningOctet := func(fieldName string) genericMatchVerdict {
		if rPos >= len(rProps) || lPos >= len(lProps) {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rb, lb := rProps[rPos], lProps[lPos]
		rPos++
		lPos++
		if rb != lb {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}

	// AMQP 0-9-1 Basic properties in exact wire bit order (bits 15 down to 2).
	if rFlags&(1<<15) != 0 { // content-type
		if v := matchMeaningShort("content_type"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<14) != 0 { // content-encoding
		if v := matchMeaningShort("content_encoding"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<13) != 0 { // headers (field-table)
		rTbl, rNext, rOK := readAMQPLongBytes(rProps, rPos)
		lTbl, lNext, lOK := readAMQPLongBytes(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear("amqp_headers", "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if v := matchAMQP091FieldTable(sess, rTbl, lTbl, 0); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<12) != 0 { // delivery-mode
		if v := matchMeaningOctet("delivery_mode"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<11) != 0 { // priority
		if v := matchMeaningOctet("priority"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<10) != 0 { // correlation-id
		if v := matchDynamicShort("correlation_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<9) != 0 { // reply-to
		if v := matchDynamicShort("reply_to"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<8) != 0 { // expiration
		if v := matchDynamicShort("expiration"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<7) != 0 { // message-id
		if v := matchDynamicShort("message_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<6) != 0 { // timestamp (8-byte BE uint64 epoch seconds)
		if rPos+8 > len(rProps) || lPos+8 > len(lProps) {
			return sess.markUnclear("timestamp", "amqp_parse_unclear")
		}
		rTS := binary.BigEndian.Uint64(rProps[rPos : rPos+8])
		lTS := binary.BigEndian.Uint64(lProps[lPos : lPos+8])
		rPos += 8
		lPos += 8
		if rTS != lTS {
			if v := sess.matchDynamicValue("timestamp", strconv.FormatUint(rTS, 10), strconv.FormatUint(lTS, 10)); v.isRefused() {
				return v
			}
		}
	}
	if rFlags&(1<<5) != 0 { // type
		if v := matchDynamicShort("type"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<4) != 0 { // user-id
		if v := matchMeaningShort("user_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<3) != 0 { // app-id
		if v := matchDynamicShort("app_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<2) != 0 { // cluster-id
		if v := matchDynamicShort("cluster_id"); v.isRefused() {
			return v
		}
	}
	if rPos != len(rProps) || lPos != len(lProps) {
		return sess.markUnclear("amqp_properties", "amqp_parse_unclear")
	}
	return appMadeVerdict()
}

func matchAMQP091Method(sess *dynamicMatchSession, rPay, lPay []byte) genericMatchVerdict {
	if bytes.Equal(rPay, lPay) {
		return sameVerdict()
	}
	if len(rPay) < 4 || len(lPay) < 4 {
		return sess.markUnclear("amqp_method", "amqp_parse_unclear")
	}
	rClass := binary.BigEndian.Uint16(rPay[0:2])
	rMethod := binary.BigEndian.Uint16(rPay[2:4])
	lClass := binary.BigEndian.Uint16(lPay[0:2])
	lMethod := binary.BigEndian.Uint16(lPay[2:4])
	if rClass != lClass || rMethod != lMethod {
		return refuseGeneric(reasonCommand, "amqp_method")
	}
	rPos, lPos := 4, 4

	readReserved2 := func() bool {
		if rPos+2 > len(rPay) || lPos+2 > len(lPay) {
			return false
		}
		rPos += 2
		lPos += 2
		return true
	}
	matchShortField := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rPay, rPos)
		ls, lNext, lOK := readAMQPShortStr(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs == ls {
			return sameVerdict()
		}
		return matchTokenOrSegmented(sess, fieldName, rs, ls)
	}
	matchExactShortField := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rPay, rPos)
		ls, lNext, lOK := readAMQPShortStr(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs != ls {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}
	matchFlagsOctet := func(fieldName string) genericMatchVerdict {
		if rPos >= len(rPay) || lPos >= len(lPay) {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rb, lb := rPay[rPos], lPay[lPos]
		rPos++
		lPos++
		if rb != lb {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}
	matchArgsTable := func(fieldName string) genericMatchVerdict {
		rTbl, rNext, rOK := readAMQPLongBytes(rPay, rPos)
		lTbl, lNext, lOK := readAMQPLongBytes(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		return matchAMQP091FieldTable(sess, rTbl, lTbl, 0)
	}

	switch (uint32(rClass) << 16) | uint32(rMethod) {
	case (10 << 16) | 11: // connection.start-ok
		if v := matchArgsTable("client_properties"); v.isRefused() {
			return v
		}
		if v := matchExactShortField("mechanism"); v.isRefused() {
			return v
		}
		rResp, rNext, rOK := readAMQPLongBytes(rPay, rPos)
		lResp, lNext, lOK := readAMQPLongBytes(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear("sasl_response", "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if !bytes.Equal(rResp, lResp) {
			if utf8.Valid(rResp) && utf8.Valid(lResp) {
				if v := matchTokenOrSegmented(sess, "sasl_response", string(rResp), string(lResp)); v.isRefused() {
					return v
				}
			} else {
				sess.markUnclear("sasl_response", "amqp_binary_sasl")
			}
		}
		if v := matchShortField("locale"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("connection_start_ok", "amqp_parse_unclear")
		}
		return appMadeVerdict()

	case (60 << 16) | 40: // basic.publish
		if !readReserved2() {
			return sess.markUnclear("basic_publish", "amqp_parse_unclear")
		}
		if !bytes.Equal(rPay[4:6], lPay[4:6]) {
			return sess.markUnclear("basic_publish", "amqp_reserved_diff")
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("routing_key"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_publish_flags"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("basic_publish", "amqp_parse_unclear")
		}
		return appMadeVerdict()

	case (50 << 16) | 10: // queue.declare
		if !readReserved2() {
			return sess.markUnclear("queue_declare", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_declare_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("queue_declare_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 20: // queue.bind
		if !readReserved2() {
			return sess.markUnclear("queue_bind", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("routing_key"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_bind_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("queue_bind_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 50: // queue.unbind
		if !readReserved2() {
			return sess.markUnclear("queue_unbind", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("routing_key"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("queue_unbind_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 30: // queue.purge
		if !readReserved2() {
			return sess.markUnclear("queue_purge", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_purge_flags"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 40: // queue.delete
		if !readReserved2() {
			return sess.markUnclear("queue_delete", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_delete_flags"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (60 << 16) | 20: // basic.consume
		if !readReserved2() {
			return sess.markUnclear("basic_consume", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchShortField("consumer_tag"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_consume_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("basic_consume_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (10 << 16) | 40: // connection.open
		if v := matchShortField("virtual_host"); v.isRefused() {
			return v
		}
		// reserved-1 (deprecated shortstr) + reserved-2 (deprecated 1-byte bit)
		if _, rNext, rOK := readAMQPShortStr(rPay, rPos); rOK {
			if _, lNext, lOK := readAMQPShortStr(lPay, lPos); lOK {
				rPos, lPos = rNext, lNext
				if rPos < len(rPay) && lPos < len(lPay) {
					rPos++
					lPos++
				}
			}
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("connection_open", "amqp_parse_unclear")
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()

	case (40 << 16) | 10: // exchange.declare
		if !readReserved2() {
			return sess.markUnclear("exchange_declare", "amqp_parse_unclear")
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("exchange_type"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("exchange_declare_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("exchange_declare_args"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("exchange_declare", "amqp_parse_unclear")
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()

	case (60 << 16) | 70: // basic.get
		if !readReserved2() {
			return sess.markUnclear("basic_get", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_get_flags"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("basic_get", "amqp_parse_unclear")
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()

	case (60 << 16) | 30: // basic.cancel
		if v := matchShortField("consumer_tag"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_cancel_flags"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	default:
		// Same AMQP class+method with differing args we do not parse -> Unclear.
		return sess.markUnclear("amqp_method", "amqp_method_args")
	}
}

func collectAMQP091Body(frames []amqp091Frame, start int, channel uint16) ([]byte, int) {
	end := start
	total := 0
	for end < len(frames) && frames[end].frameType == 3 && frames[end].channel == channel {
		total += len(frames[end].payload)
		end++
	}
	if end == start {
		return nil, start
	}
	if end == start+1 {
		return frames[start].payload, end
	}
	out := make([]byte, 0, total)
	for i := start; i < end; i++ {
		out = append(out, frames[i].payload...)
	}
	return out, end
}

func matchAMQP091Body(sess *dynamicMatchSession, recBody, liveBody []byte) genericMatchVerdict {
	if bytes.Equal(recBody, liveBody) {
		return sameVerdict()
	}
	if len(recBody) > maxGenericDynamicValBytes || len(liveBody) > maxGenericDynamicValBytes {
		rp := recBody
		if len(rp) > oversizedPrefixBytes {
			rp = rp[:oversizedPrefixBytes]
		}
		lp := liveBody
		if len(lp) > oversizedPrefixBytes {
			lp = lp[:oversizedPrefixBytes]
		}
		return matchOversizedPayloads(sess, rp, lp, len(recBody), len(liveBody))
	}
	recPrep := prepareGenericPayload(recBody, false)
	livePrep := prepareGenericPayload(liveBody, false)
	if recPrep.isUTF8 && livePrep.isUTF8 {
		if recPrep.isJSON && livePrep.isJSON {
			return matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
		}
		if recPrep.isJSON != livePrep.isJSON {
			return refuseGeneric(reasonKeyMismatch, "amqp_body")
		}
		// Single-word / bare-token plain-text body (e.g. bare job UUID or
		// single status word): judge via matchTokenOrSegmented so bare UUIDs
		// serve while changed static words refuse via dynamicval.
		if !bytes.ContainsAny(recBody, " \t\r\n") && !bytes.ContainsAny(liveBody, " \t\r\n") {
			return matchTokenOrSegmented(sess, "body", string(recBody), string(liveBody))
		}
		v := matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines())
		if !v.isRefused() || sess.aborted {
			return v
		}
		if matchBinaryObjectPayload(recBody, liveBody, true) {
			return sess.markUnclear("binary_body", "binary_object_diff")
		}
		return v
	}
	if handled, v := matchBinaryUUIDSegments(sess, recBody, liveBody); handled {
		return v
	}
	if handled, v := matchBinaryTimestampSegments(sess, recBody, liveBody); handled {
		return v
	}
	if handled, v := matchBinaryFramedTextRuns(sess, recBody, liveBody); handled {
		if !v.isRefused() && (sess.opaqueBinaryDiff || sess.unclearReason == "binary_frame_diff") {
			sess.opaqueBinaryDiff = false
			if sess.unclearReason == "binary_frame_diff" {
				sess.unclearField = "amqp_body"
				sess.unclearReason = "binary_amqp_body"
			}
		}
		return v
	}
	if matchBinaryObjectPayload(recBody, liveBody, false) {
		return sess.markUnclear("binary_body", "binary_object_diff")
	}
	// Binary AMQP body (e.g. protobuf/msgpack without text runs): treat
	// differing opaque binary bytes as Unclear so they serve with one notice.
	return sess.markUnclear("amqp_body", "binary_amqp_body")
}

// matchAMQP091Frames parses and compares AMQP 0-9-1 wire frame sequences
// (method, content header, content body, heartbeat ending in 0xCE). Frame
// types, channels, method class+id, and meaning properties (content-type,
// content-encoding, delivery-mode, priority, user-id) refuse via refuseGeneric;
// dynamic method names, headers, properties, and bodies are judged via
// dynamicval without falling through to raw binary text runs.
func matchAMQP091Frames(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	recFrames, rOK := parseAMQP091Frames(recRaw)
	if !rOK {
		return false, genericMatchVerdict{}
	}
	liveFrames, lOK := parseAMQP091Frames(liveRaw)
	if !lOK {
		// Recorded payload is valid AMQP 0-9-1; walk live frames to detect an
		// invalid AMQP frame type byte (e.g. 0x04) carrying the 0xCE frame
		// terminator so corrupted frame types refuse as reasonCommand rather
		// than falling through to binary text runs.
		pos := 0
		for len(liveRaw)-pos >= 8 {
			ft := liveRaw[pos]
			szU32 := binary.BigEndian.Uint32(liveRaw[pos+3 : pos+7])
			if szU32 > uint32(len(liveRaw)-pos-8) {
				break
			}
			sz := int(szU32)
			if liveRaw[pos+7+sz] != 0xce {
				break
			}
			if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
				return true, refuseGeneric(reasonCommand, "amqp_frame_type")
			}
			pos += 8 + sz
		}
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	ri, li := 0, 0
	for ri < len(recFrames) && li < len(liveFrames) {
		if probe.canceled() {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
		if !probe.consumeNode() {
			uv := probe.markUnclear("amqp_frames", "work_limit_exceeded")
			sess.adopt(probe)
			return true, uv
		}
		rf, lf := recFrames[ri], liveFrames[li]
		if rf.frameType != lf.frameType {
			return true, refuseGeneric(reasonCommand, "amqp_frame_type")
		}
		if rf.channel != lf.channel {
			return true, refuseGeneric(reasonCommand, "amqp_channel")
		}
		switch rf.frameType {
		case 1: // Method
			if v := matchAMQP091Method(probe, rf.payload, lf.payload); v.isRefused() {
				return true, v
			}
			ri++
			li++
		case 8: // Heartbeat
			ri++
			li++
		case 2: // Content Header (+ following Type-3 Content Body frames)
			if len(rf.payload) < 14 || len(lf.payload) < 14 {
				uv := probe.markUnclear("amqp_header", "amqp_parse_unclear")
				sess.adopt(probe)
				return true, uv
			}
			rClassID := binary.BigEndian.Uint16(rf.payload[0:2])
			lClassID := binary.BigEndian.Uint16(lf.payload[0:2])
			rWeight := binary.BigEndian.Uint16(rf.payload[2:4])
			lWeight := binary.BigEndian.Uint16(lf.payload[2:4])
			if rClassID != lClassID {
				return true, refuseGeneric(reasonCommand, "amqp_content_class")
			}
			if rWeight != 0 || lWeight != 0 {
				uv := probe.markUnclear("amqp_header", "amqp_parse_unclear")
				sess.adopt(probe)
				return true, uv
			}
			rBodySize := binary.BigEndian.Uint64(rf.payload[4:12])
			lBodySize := binary.BigEndian.Uint64(lf.payload[4:12])
			ri++
			li++
			var recBody, liveBody []byte
			recBody, ri = collectAMQP091Body(recFrames, ri, rf.channel)
			liveBody, li = collectAMQP091Body(liveFrames, li, lf.channel)
			if uint64(len(recBody)) != rBodySize || uint64(len(liveBody)) != lBodySize {
				uv := probe.markUnclear("amqp_body", "amqp_parse_unclear")
				sess.adopt(probe)
				return true, uv
			}
			if rClassID == 60 {
				if v := matchAMQP091BasicProperties(probe, rf.payload[12:], lf.payload[12:]); v.isRefused() {
					return true, v
				}
			} else if !bytes.Equal(rf.payload[12:], lf.payload[12:]) {
				probe.markUnclear("amqp_properties", "amqp_non_basic_props")
			}
			if v := matchAMQP091Body(probe, recBody, liveBody); v.isRefused() {
				return true, v
			}
		case 3: // Standalone Content Body sequence
			var recBody, liveBody []byte
			recBody, ri = collectAMQP091Body(recFrames, ri, rf.channel)
			liveBody, li = collectAMQP091Body(liveFrames, li, lf.channel)
			if v := matchAMQP091Body(probe, recBody, liveBody); v.isRefused() {
				return true, v
			}
		default:
			uv := probe.markUnclear("amqp_frame", "amqp_unknown_frame")
			sess.adopt(probe)
			return true, uv
		}
		if probe.aborted {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
	}
	if ri != len(recFrames) || li != len(liveFrames) {
		return true, refuseGeneric(reasonItemCount, "amqp_frames")
	}
	if !probe.usedDyn && !probe.anyUnclear {
		probe.usedArrayReorder = true
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func nextPrintableTextStep(b []byte, i int) (int, bool) {
	c := b[i]
	if c < utf8.RuneSelf {
		if (c >= 0x20 && c <= 0x7e) || c == '\t' || c == '\r' || c == '\n' {
			return 1, true
		}
		return 1, false
	}
	r, size := utf8.DecodeRune(b[i:])
	if r == utf8.RuneError || size <= 1 || !unicode.IsPrint(r) {
		return 1, false
	}
	return size, true
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

type binaryTextRun struct {
	start int
	end   int
	data  []byte
}

func isMeaningfulBinaryTextRun(run []byte) bool {
	if len(run) < 4 {
		return false
	}
	letters := 0
	hasJSON := false
	allWord := true
	for _, c := range run {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			letters++
		} else if c == '{' || c == '}' || c == '[' || c == ']' || c == '"' || c == ':' {
			hasJSON = true
			allWord = false
		} else if (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' && c != '/' {
			allWord = false
		}
	}
	if len(run) >= minGenericBinaryTextRunBytes {
		return letters >= 2 || hasJSON
	}
	return allWord && letters >= 3
}

func isAllASCIILetters(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func extractBinaryTextRuns(raw []byte) []binaryTextRun {
	var runs []binaryTextRun
	n := len(raw)
	i := 0
	for i < n {
		_, ok := nextPrintableTextStep(raw, i)
		if !ok {
			i++
			continue
		}
		end := i
		for end < n {
			step, p := nextPrintableTextStep(raw, end)
			if !p {
				break
			}
			end += step
		}
		seg := raw[i:end]
		if isMeaningfulBinaryTextRun(seg) || (len(seg) == 3 && i > 0 && raw[i-1] == 3 && isAllASCIILetters(seg)) {
			runs = append(runs, binaryTextRun{start: i, end: end, data: seg})
		}
		i = end
	}
	return runs
}

func isEpochBand64(v uint64) (string, bool) {
	// 2000-01-01 to 2100-01-01 in seconds, milliseconds, or microseconds.
	// Note: top 12 bits are always 0 (v <= 4.1e15 < 2^52), so printable ASCII
	// words can never masquerade as 8-byte epoch timestamps.
	if v >= 946684800 && v <= 4102444800 {
		return strconv.FormatUint(v, 10), true
	}
	if v >= 946684800000 && v <= 4102444800000 {
		return strconv.FormatUint(v, 10), true
	}
	if v >= 946684800000000 && v <= 4102444800000000 {
		// Convert microseconds to 13-digit milliseconds for dynamicval.MatchTimestamp.
		return strconv.FormatUint(v/1000, 10), true
	}
	return "", false
}

// matchBinaryEpochSpans checks whether every differing byte between equal-length
// recRaw and liveRaw is contained in 1..4 8-byte (s/ms/us BE/LE) or 4-byte
// (s BE/LE) epoch timestamps accepted by dynamicval.
func matchBinaryEpochSpans(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	n := len(recRaw)
	if n != len(liveRaw) || n < 4 {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	pos := 0
	matchedSlots := 0
	for pos < n {
		if recRaw[pos] == liveRaw[pos] {
			pos++
			continue
		}
		if matchedSlots >= maxGenericBinaryUUIDSlots {
			return false, genericMatchVerdict{}
		}
		firstDiff := pos
		// Find extent of consecutive differing bytes within an 8-byte window.
		lastDiff := firstDiff
		for k := firstDiff + 1; k < n && k < firstDiff+8; k++ {
			if recRaw[k] != liveRaw[k] {
				lastDiff = k
			}
		}
		found := false
		// Try 8-byte BE and LE windows covering [firstDiff, lastDiff].
		if n >= 8 {
			lo := lastDiff - 7
			if lo < 0 {
				lo = 0
			}
			hi := firstDiff
			if hi > n-8 {
				hi = n - 8
			}
			for w := lo; w <= hi && !found; w++ {
				if rs, ls, ok := isBinaryEpochWindowValid(recRaw[w:w+8], liveRaw[w:w+8], true, probe.opts); ok {
					if probe.tryProvenDynamicValue("", rs, ls) {
						pos = w + 8
						matchedSlots++
						found = true
						break
					}
				}
				if rs, ls, ok := isBinaryEpochWindowValid(recRaw[w:w+8], liveRaw[w:w+8], false, probe.opts); ok {
					if probe.tryProvenDynamicValue("", rs, ls) {
						pos = w + 8
						matchedSlots++
						found = true
						break
					}
				}
			}
		}
		if !found {
			return false, genericMatchVerdict{}
		}
	}
	if matchedSlots == 0 {
		return false, genericMatchVerdict{}
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func parseProtobufTimestampMsg(b []byte) (secs uint64, ok bool) {
	pos := 0
	hasSecs := false
	for pos < len(b) {
		tag, tn := binary.Uvarint(b[pos:])
		if tn <= 0 {
			return 0, false
		}
		pos += tn
		if tag&0x07 != 0 {
			return 0, false
		}
		val, vn := binary.Uvarint(b[pos:])
		if vn <= 0 {
			return 0, false
		}
		pos += vn
		switch tag >> 3 {
		case 1:
			if _, valid := isEpochBand64(val); !valid {
				return 0, false
			}
			secs = val
			hasSecs = true
		case 2:
			if val >= 1000000000 {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	return secs, hasSecs && pos == len(b)
}

// hasMatchingProtobufTag reports whether recRaw[:rValPos] and liveRaw[:lValPos]
// immediately end with the same valid 1-byte (field 1..15) or 2-byte
// (field 16..2047) protobuf field tag carrying wantWireType.
func hasMatchingProtobufTag(recRaw, liveRaw []byte, rValPos, lValPos, minR, minL int, wantWireType byte) bool {
	if rValPos-1 < minR || lValPos-1 < minL {
		return false
	}
	b := recRaw[rValPos-1]
	if b != liveRaw[lValPos-1] || (b&0x80) != 0 {
		return false
	}
	if (b>>3) >= 1 && (b&0x07) == wantWireType {
		return true
	}
	if b != 0 && rValPos-2 >= minR && lValPos-2 >= minL &&
		(recRaw[rValPos-2]&0x80) != 0 && recRaw[rValPos-2] == liveRaw[lValPos-2] &&
		(recRaw[rValPos-2]&0x07) == wantWireType {
		return true
	}
	return false
}

// matchProtobufVarintTimestamps checks whether recRaw and liveRaw (equal or
// different length) differ ONLY in 1..4 protobuf varint epoch timestamps or
// google.protobuf.Timestamp length-delimited submessages.
func matchProtobufVarintTimestamps(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if len(recRaw) < 2 || len(liveRaw) < 2 {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	ri, li := 0, 0
	lastMatchR, lastMatchL := 0, 0
	matched := 0
	for ri < len(recRaw) && li < len(liveRaw) {
		if recRaw[ri] == liveRaw[li] {
			ri++
			li++
			continue
		}
		if matched >= maxGenericBinaryUUIDSlots {
			return false, genericMatchVerdict{}
		}
		// Case 1: nested google.protobuf.Timestamp submessage. Handles BOTH
		// variable-length submessages (diff at length varint, back == 0) AND
		// equal-length submessages (length byte matched earlier; backtrack
		// <= 24 bytes to the preceding wire-type-2 tag+length).
		maxBack := min(24, min(ri-lastMatchR, li-lastMatchL))
		matchedTS := false
		for back := 0; back <= maxBack; back++ {
			rLenPos := ri - back
			lLenPos := li - back
			if rLenPos-1 < lastMatchR || lLenPos-1 < lastMatchL {
				break
			}
			if !hasMatchingProtobufTag(recRaw, liveRaw, rLenPos, lLenPos, lastMatchR, lastMatchL, 2) {
				continue
			}
			rLen, rLN := binary.Uvarint(recRaw[rLenPos:])
			lLen, lLN := binary.Uvarint(liveRaw[lLenPos:])
			if rLN <= 0 || lLN <= 0 || rLen < 2 || rLen > 24 || lLen < 2 || lLen > 24 {
				continue
			}
			rEnd := rLenPos + rLN + int(rLen)
			lEnd := lLenPos + lLN + int(lLen)
			if rEnd > len(recRaw) || lEnd > len(liveRaw) || ri >= rEnd || li >= lEnd {
				continue
			}
			rSec, rOK := parseProtobufTimestampMsg(recRaw[rLenPos+rLN : rEnd])
			lSec, lOK := parseProtobufTimestampMsg(liveRaw[lLenPos+lLN : lEnd])
			if !rOK || !lOK {
				continue
			}
			if rSec != lSec {
				if v := probe.matchDynamicValue("timestamp", strconv.FormatUint(rSec, 10), strconv.FormatUint(lSec, 10)); v.isRefused() {
					return false, genericMatchVerdict{}
				}
			} else {
				// Equal seconds with differing field 2 (nanos) may also match a
				// non-timestamp two-int submessage (e.g. {id, qty}); emit an
				// UNCLEAR notice rather than silent AppMade.
				probe.markUnclear("timestamp", "protobuf_timestamp_nanos")
			}
			ri = rEnd
			li = lEnd
			lastMatchR = ri
			lastMatchL = li
			matched++
			matchedTS = true
			break
		}
		if matchedTS {
			continue
		}
		// Case 2: direct varint epoch timestamp (wire-type-0 tag precedes varint).
		rStart, lStart := ri, li
		for rStart > lastMatchR && (recRaw[rStart-1]&0x80) != 0 && ri-rStart < 9 {
			rStart--
		}
		for lStart > lastMatchL && (liveRaw[lStart-1]&0x80) != 0 && li-lStart < 9 {
			lStart--
		}
		if !hasMatchingProtobufTag(recRaw, liveRaw, rStart, lStart, lastMatchR, lastMatchL, 0) {
			return false, genericMatchVerdict{}
		}
		rVal, rN := binary.Uvarint(recRaw[rStart:])
		lVal, lN := binary.Uvarint(liveRaw[lStart:])
		if rN <= 0 || lN <= 0 {
			return false, genericMatchVerdict{}
		}
		rs, rOK := isEpochBand64(rVal)
		ls, lOK := isEpochBand64(lVal)
		if !rOK || !lOK {
			return false, genericMatchVerdict{}
		}
		if rs != ls {
			if v := probe.matchDynamicValue("timestamp", rs, ls); v.isRefused() {
				return false, genericMatchVerdict{}
			}
		} else {
			probe.usedDyn = true
			probe.dynCount++
		}
		ri = rStart + rN
		li = lStart + lN
		lastMatchR = ri
		lastMatchL = li
		matched++
	}
	if ri != len(recRaw) || li != len(liveRaw) || matched == 0 {
		return false, genericMatchVerdict{}
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func matchBinaryTimestampSegments(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if handled, v := matchBinaryEpochSpans(sess, recRaw, liveRaw); handled {
		return true, v
	}
	if handled, v := matchProtobufVarintTimestamps(sess, recRaw, liveRaw); handled {
		return true, v
	}
	return false, genericMatchVerdict{}
}

const maxAmbiguousBinaryEpochClockDist = 2 * time.Hour

// epochBand64WithUnit classifies an 8-byte unsigned Unix epoch timestamp into
// its unit band (1=s, 2=ms, 3=us) and returns the full-precision decimal
// string natively parsed by dynamicval.MatchTimestamp.
func epochBand64WithUnit(v uint64) (string, int, bool) {
	if v >= 946684800 && v <= 4102444800 {
		return strconv.FormatUint(v, 10), 1, true
	}
	if v >= 946684800000 && v <= 4102444800000 {
		return strconv.FormatUint(v, 10), 2, true
	}
	if v >= 946684800000000 && v <= 4102444800000000 {
		return strconv.FormatUint(v, 10), 3, true
	}
	return "", 0, false
}

func epochBand64Time(v uint64, unit int) time.Time {
	switch unit {
	case 1:
		return time.Unix(int64(v), 0).UTC()
	case 2:
		return time.UnixMilli(int64(v)).UTC()
	case 3:
		return time.UnixMicro(int64(v)).UTC()
	default:
		return time.Time{}
	}
}

func isAllPrintableASCII(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// isBinaryEpochWindowValid validates a differing 8-byte binary Unix epoch pair
// (BE or LE) with dynamicval.MatchTimestamp using an empty FieldName (keeping
// strict short-replay guards). When either side's payload bytes are all
// printable ASCII (e.g. a 0x00 0x06 length prefix + 6-byte word or code such
// as "FAILED" vs "PAUSED", "FAILED" vs "P12345", or "EU-100" vs "US-100"),
// each side must also lie within 2 hours of its own clock so past business
// values inside the 400-day window are never treated as timestamps.
func isBinaryEpochWindowValid(recBytes, liveBytes []byte, bigEndian bool, opts dynamicval.Options) (string, string, bool) {
	var rb, lb uint64
	if bigEndian {
		rb = binary.BigEndian.Uint64(recBytes)
		lb = binary.BigEndian.Uint64(liveBytes)
	} else {
		rb = binary.LittleEndian.Uint64(recBytes)
		lb = binary.LittleEndian.Uint64(liveBytes)
	}
	if rb == lb || rb < 946684800 || rb > 4102444800000000 || lb < 946684800 || lb > 4102444800000000 {
		return "", "", false
	}
	rs, ru, ok1 := epochBand64WithUnit(rb)
	if !ok1 {
		return "", "", false
	}
	ls, lu, ok2 := epochBand64WithUnit(lb)
	if !ok2 || ru != lu {
		return "", "", false
	}
	var rText, lText []byte
	switch ru {
	case 1:
		if bigEndian {
			rText, lText = recBytes[4:8], liveBytes[4:8]
		} else {
			rText, lText = recBytes[0:4], liveBytes[0:4]
		}
	default:
		if bigEndian {
			rText, lText = recBytes[2:8], liveBytes[2:8]
		} else {
			rText, lText = recBytes[0:6], liveBytes[0:6]
		}
	}
	if isAllPrintableASCII(rText) || isAllPrintableASCII(lText) {
		if opts.RecordedAt.IsZero() {
			return "", "", false
		}
		now := opts.Now
		if now.IsZero() {
			now = time.Now().UTC()
		}
		rd := epochBand64Time(rb, ru).Sub(opts.RecordedAt)
		ld := epochBand64Time(lb, lu).Sub(now)
		if rd < -maxAmbiguousBinaryEpochClockDist || rd > maxAmbiguousBinaryEpochClockDist ||
			ld < -maxAmbiguousBinaryEpochClockDist || ld > maxAmbiguousBinaryEpochClockDist {
			return "", "", false
		}
	}
	checkOpts := opts
	checkOpts.FieldName = ""
	if !dynamicval.MatchTimestamp(rs, ls, checkOpts) {
		return "", "", false
	}
	return rs, ls, true
}

// dropPairedEpochPhantomRuns removes short (<= 6 byte) ASCII runs that fall
// wholly inside a differing paired 8-byte binary Unix epoch timestamp validated
// by isBinaryEpochWindowValid (e.g. a Cassandra microsecond timestamp whose
// middle bytes fall in printable ASCII during certain hours of the day).
// Running this unconditionally prevents both run-count mismatches and false
// text-run comparisons when one or both sides contain accidental ASCII
// timestamp bytes.
func dropPairedEpochPhantomRuns(sess *dynamicMatchSession, recRaw, liveRaw []byte, recRuns, liveRuns []binaryTextRun) ([]binaryTextRun, []binaryTextRun) {
	if len(recRaw) < 8 || len(liveRaw) < 8 {
		return recRuns, liveRuns
	}
	isEpochPairAt := func(recOff, liveOff int) bool {
		if recOff < 0 || recOff+8 > len(recRaw) || liveOff < 0 || liveOff+8 > len(liveRaw) {
			return false
		}
		if _, _, ok := isBinaryEpochWindowValid(recRaw[recOff:recOff+8], liveRaw[liveOff:liveOff+8], true, sess.opts); ok {
			return true
		}
		_, _, ok := isBinaryEpochWindowValid(recRaw[recOff:recOff+8], liveRaw[liveOff:liveOff+8], false, sess.opts)
		return ok
	}
	isPhantom := func(r binaryTextRun, srcLen int, isRec bool) bool {
		// Top 12 bits of any 2000..2100 8-byte BE/LE epoch timestamp are zero,
		// so an accidental printable-ASCII run inside one cannot exceed 6 bytes.
		if r.end-r.start > 6 {
			return false
		}
		minOff := r.end - 8
		if minOff < 0 {
			minOff = 0
		}
		maxOff := r.start
		if maxOff+8 > srcLen {
			maxOff = srcLen - 8
		}
		delta := len(liveRaw) - len(recRaw)
		for off := minOff; off <= maxOff; off++ {
			if isRec {
				if isEpochPairAt(off, off) || (delta != 0 && isEpochPairAt(off, off+delta)) {
					return true
				}
			} else {
				if isEpochPairAt(off, off) || (delta != 0 && isEpochPairAt(off-delta, off)) {
					return true
				}
			}
		}
		return false
	}
	var filtRec []binaryTextRun
	for _, r := range recRuns {
		if !isPhantom(r, len(recRaw), true) {
			filtRec = append(filtRec, r)
		}
	}
	var filtLive []binaryTextRun
	for _, r := range liveRuns {
		if !isPhantom(r, len(liveRaw), false) {
			filtLive = append(filtLive, r)
		}
	}
	return filtRec, filtLive
}

// matchBinaryFramedTextRuns matches two non-UTF-8 binary frames (equal or
// different length, e.g. Cassandra QUERY, MQTT QoS 1 with variable-length JSON,
// protobuf with string/JSON fields, LDAP filters) by aligning their meaningful
// printable text runs. Any changed plain word or JSON field inside a text run
// refuses via dynamicval; if all text runs match, changed non-printable binary
// bytes (including 8-byte timestamps and length varints) serve as app-made or
// verdictUnclear with one notice.
func matchBinaryFramedTextRuns(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if len(recRaw) < 4 || len(liveRaw) < 4 || len(recRaw) > maxGenericDynamicValBytes || len(liveRaw) > maxGenericDynamicValBytes {
		return false, genericMatchVerdict{}
	}
	// If both carry the same binary object magic (PDF/ZIP/PNG/JPEG/GZIP), let
	// matchBinaryObjectWithPrefix handle framing prefix + object body cleanly.
	if handled, v := matchBinaryObjectWithPrefix(sess, recRaw, liveRaw); handled {
		return true, v
	}
	recRuns := extractBinaryTextRuns(recRaw)
	liveRuns := extractBinaryTextRuns(liveRaw)
	if len(recRuns) == 0 || len(liveRuns) == 0 {
		return false, genericMatchVerdict{}
	}
	recRuns, liveRuns = dropPairedEpochPhantomRuns(sess, recRaw, liveRaw, recRuns, liveRuns)
	if len(recRuns) == 0 || len(liveRuns) == 0 {
		return false, genericMatchVerdict{}
	}
	if len(recRuns) != len(liveRuns) {
		return true, sess.markUnclear("binary_text_runs", "binary_frame_diff")
	}

	probe := sess.clone()
	runsChanged := false
	for idx := range recRuns {
		if probe.canceled() {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
		if bytes.Equal(recRuns[idx].data, liveRuns[idx].data) {
			continue
		}
		runsChanged = true
		if v := matchBinaryTextRun(probe, recRuns[idx].data, liveRuns[idx].data); v.isRefused() {
			return true, v
		}
		if probe.aborted {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
	}

	// Check whether non-run binary bytes outside the text runs are identical.
	nonRunEqual := len(recRaw) == len(liveRaw)
	if nonRunEqual {
		rOff := 0
		for idx := range recRuns {
			if recRuns[idx].start != liveRuns[idx].start || recRuns[idx].end != liveRuns[idx].end ||
				!bytes.Equal(recRaw[rOff:recRuns[idx].start], liveRaw[rOff:liveRuns[idx].start]) {
				nonRunEqual = false
				break
			}
			rOff = recRuns[idx].end
		}
		if nonRunEqual && !bytes.Equal(recRaw[rOff:], liveRaw[rOff:]) {
			nonRunEqual = false
		}
	}

	if nonRunEqual {
		if !runsChanged {
			return false, genericMatchVerdict{}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return true, unclearVerdict(probe.unclearField)
		}
		return true, appMadeVerdict()
	}

	// Non-run binary bytes differ (e.g. Cassandra 8-byte us timestamp, MQTT
	// remaining-length varint, protobuf field length/varint). First check if
	// every non-run binary gap of equal length is a valid epoch timestamp.
	allBinaryGapsTimestamp := len(recRaw) == len(liveRaw)
	if allBinaryGapsTimestamp {
		rOff := 0
		for idx := range recRuns {
			if recRuns[idx].start != liveRuns[idx].start || recRuns[idx].end != liveRuns[idx].end {
				allBinaryGapsTimestamp = false
				break
			}
			rGap := recRaw[rOff:recRuns[idx].start]
			lGap := liveRaw[rOff:liveRuns[idx].start]
			if !bytes.Equal(rGap, lGap) {
				if ok, _ := matchBinaryEpochSpans(probe, rGap, lGap); !ok {
					allBinaryGapsTimestamp = false
					break
				}
			}
			rOff = recRuns[idx].end
		}
		if allBinaryGapsTimestamp {
			rGap := recRaw[rOff:]
			lGap := liveRaw[rOff:]
			if !bytes.Equal(rGap, lGap) {
				if ok, _ := matchBinaryEpochSpans(probe, rGap, lGap); !ok {
					allBinaryGapsTimestamp = false
				}
			}
		}
	}
	if allBinaryGapsTimestamp && !probe.anyUnclear {
		sess.adopt(probe)
		return true, appMadeVerdict()
	}
	// Changed non-printable binary bytes (or variable-length binary framing)
	// with matching text runs -> verdictUnclear (served, 1 notice). When the
	// matched text runs cover at least half of both frames (e.g. MQTT QoS 1
	// variable-length JSON, protobuf string frames), mark as structured
	// binary_framed_text; when mostly opaque binary bytes differ (e.g. a short
	// header followed by a 4 KiB random body), mark as binary_frame_diff so
	// Point 23's v3.13.23 similarity ranking and 0.4 floor apply.
	recRunBytes, liveRunBytes := 0, 0
	for idx := range recRuns {
		recRunBytes += len(recRuns[idx].data)
		liveRunBytes += len(liveRuns[idx].data)
	}
	reason := "binary_frame_diff"
	if recRunBytes*2 >= len(recRaw) && liveRunBytes*2 >= len(liveRaw) {
		reason = "binary_framed_text"
	}
	uv := probe.markUnclear("binary_bytes", reason)
	sess.adopt(probe)
	return true, uv
}

func extractFramedJSONFromRun(run []byte) ([]byte, bool) {
	const maxPad = 8
	n := len(run)
	if n < 2 {
		return nil, false
	}
	startLimit := min(maxPad, n-2)
	for start := 0; start <= startLimit; start++ {
		if run[start] != '{' && run[start] != '[' {
			continue
		}
		wantClose := byte('}')
		if run[start] == '[' {
			wantClose = ']'
		}
		endLimit := n - 1 - maxPad
		if endLimit < start+1 {
			endLimit = start + 1
		}
		for i := n - 1; i >= endLimit; i-- {
			if run[i] != wantClose {
				continue
			}
			sub := run[start : i+1]
			if json.Valid(sub) {
				return sub, true
			}
		}
	}
	return nil, false
}

func matchBinaryTextRun(sess *dynamicMatchSession, recRun, liveRun []byte) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if !sess.consumeNode() {
		return sess.markUnclear("binary_text_run", "work_limit_exceeded")
	}
	// Strip a printable 1-byte protobuf/framing length prefix stuck onto the
	// first word (e.g. 0x4c 'L' + "Order ..." vs 0x4d 'M' + "Order ...") when
	// the leading byte tracks the exact run-length difference.
	if len(recRun) > 2 && len(liveRun) > 2 && recRun[0] != liveRun[0] &&
		recRun[1] == liveRun[1] &&
		int(recRun[0]) >= 32 && int(recRun[0]) <= len(recRun)-1 &&
		int(liveRun[0]) >= 32 && int(liveRun[0]) <= len(liveRun)-1 &&
		int(recRun[0])-int(liveRun[0]) == len(recRun)-len(liveRun) {
		recRun = recRun[1:]
		liveRun = liveRun[1:]
	}
	recPrep := prepareGenericPayload(recRun, false)
	livePrep := prepareGenericPayload(liveRun, false)
	if recPrep.isJSON && livePrep.isJSON {
		return matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
	}
	if rJSON, rOK := extractFramedJSONFromRun(recRun); rOK {
		if lJSON, lOK := extractFramedJSONFromRun(liveRun); lOK {
			rSub := prepareGenericPayload(rJSON, false)
			lSub := prepareGenericPayload(lJSON, false)
			if rSub.isJSON && lSub.isJSON {
				return matchJSONNodes(sess, "", rSub.jsonVal, lSub.jsonVal, 0)
			}
		}
	}
	// Single-token printable run (e.g. LDAP filter "(whenChanged>=20261223100500.0Z)",
	// Spring connection name "rabbitConnectionFactory#4e7095ac:0", semicolon
	// key=value list "OP=GET_CFG;ROLE=timezone;...", or plain word "paid" vs
	// "void"): judge via matchSingleStructuredToken so semicolon key=value
	// fields remain own structural units while unclear runs serve with notice.
	if !bytes.ContainsAny(recRun, " \t\r\n") && !bytes.ContainsAny(liveRun, " \t\r\n") {
		rs, ls := string(recRun), string(liveRun)
		if len(rs) > 1 && len(ls) > 1 && rs[0] == ls[0] && !isASCIIAlphaNum(rs[0]) && rs[0] != '(' && rs[0] != '/' {
			if v := matchSingleStructuredToken(sess, "", rs[1:], ls[1:], false); !v.isRefused() {
				return v
			}
		}
		return matchSingleStructuredToken(sess, "", rs, ls, false)
	}
	return matchStructuredLinesPreparedWithMode(sess, recPrep.getLines(), livePrep.getLines(), true)
}

// matchBinaryUUIDSegments matches two equal-length binary payloads whose ONLY
// differing bytes are 1..maxGenericBinaryUUIDSlots 16-byte RFC 4122 UUIDs.
// Random/time UUIDs (v1/v4/v6/v7) and deterministic v3/v5 UUIDs are delegated
// to dynamicval (refusing known carried-over UUIDs via reasonDynamicVal;
// non-known v3/v5 UUIDs serve as verdictUnclear with one notice).
func matchBinaryUUIDSegments(sess *dynamicMatchSession, recBytes, liveBytes []byte) (bool, genericMatchVerdict) {
	if len(recBytes) != len(liveBytes) || len(recBytes) < 16 {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	handled, v := matchBinaryUUIDAt(probe, recBytes, liveBytes, 0, 0, maxGenericBinaryUUIDSlots)
	if !handled {
		return false, genericMatchVerdict{}
	}
	if !v.isRefused() {
		sess.adopt(probe)
	}
	return true, v
}

func matchBinaryUUIDAt(sess *dynamicMatchSession, recBytes, liveBytes []byte, pos, minStart, slotsLeft int) (bool, genericMatchVerdict) {
	n := len(recBytes)
	for pos < n && recBytes[pos] == liveBytes[pos] {
		pos++
	}
	if pos == n {
		if slotsLeft < maxGenericBinaryUUIDSlots {
			if sess.anyUnclear {
				return true, unclearVerdict(sess.unclearField)
			}
			return true, appMadeVerdict()
		}
		return false, genericMatchVerdict{}
	}
	if slotsLeft == 0 {
		return false, genericMatchVerdict{}
	}
	firstDiff := pos
	winLo := firstDiff - 15
	if winLo < minStart {
		winLo = minStart
	}
	winHi := firstDiff
	if winHi > n-16 {
		winHi = n - 16
	}
	var sawRefusal genericMatchVerdict
	for w := winLo; w <= winHi; w++ {
		rSlice := recBytes[w : w+16]
		lSlice := liveBytes[w : w+16]
		if isDeterministicBinaryUUID16(rSlice) && isDeterministicBinaryUUID16(lSlice) {
			probe := sess.clone()
			v := probe.matchDynamicValue("uuid", formatUUID16(rSlice), formatUUID16(lSlice))
			if v.isRefused() {
				if bytes.Equal(recBytes[w+16:], liveBytes[w+16:]) {
					sawRefusal = v
				}
				continue
			}
			if !probe.anyUnclear {
				probe.markUnclear("binary_uuid", "deterministic_uuid")
			}
			if ok, tailV := matchBinaryUUIDAt(probe, recBytes, liveBytes, w+16, w+16, slotsLeft-1); ok {
				if !tailV.isRefused() {
					sess.adopt(probe)
					return true, tailV
				}
				sawRefusal = tailV
			}
			continue
		}
		if !isDynamicBinaryUUID16(rSlice) || !isDynamicBinaryUUID16(lSlice) {
			continue
		}
		probe := sess.clone()
		v := probe.matchDynamicValue("uuid", formatUUID16(rSlice), formatUUID16(lSlice))
		if v.isRefused() {
			if bytes.Equal(recBytes[w+16:], liveBytes[w+16:]) {
				sawRefusal = v
			}
			continue
		}
		if ok, tailV := matchBinaryUUIDAt(probe, recBytes, liveBytes, w+16, w+16, slotsLeft-1); ok {
			if !tailV.isRefused() {
				sess.adopt(probe)
				return true, tailV
			}
			sawRefusal = tailV
		}
	}
	if sawRefusal.isRefused() {
		return true, sawRefusal
	}
	return false, genericMatchVerdict{}
}

func isDeterministicBinaryUUID16(b []byte) bool {
	if len(b) != 16 {
		return false
	}
	ver := b[6] >> 4
	if ver != 3 && ver != 5 {
		return false
	}
	if (b[8] & 0xc0) != 0x80 {
		return false
	}
	var seen [256]bool
	distinct := 0
	for _, c := range b {
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return distinct >= 6
}

func isDynamicBinaryUUID16(b []byte) bool {
	if len(b) != 16 {
		return false
	}
	ver := b[6] >> 4
	// Allow random/time UUID versions only (v1, v4, v6, v7); reject v3/v5
	// deterministic hash UUIDs and non-UUID binary data.
	if ver != 1 && ver != 4 && ver != 6 && ver != 7 {
		return false
	}
	// RFC 4122 variant bits 10xxxxxx.
	if (b[8] & 0xc0) != 0x80 {
		return false
	}
	var seen [256]bool
	distinct := 0
	for _, c := range b {
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return distinct >= 6
}

func formatUUID16(b []byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}

func normalizeJSONNumberForDynamicVal(s string) (string, bool) {
	if !strings.ContainsAny(s, "eE") {
		return s, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return s, false
	}
	// Expand scientific-notation float64 values ONLY inside the two discrete
	// float64-exact Unix epoch bands (10-digit sec and 13-digit ms, 2000..2100)
	// so plain business floats in 14..19-digit gaps never become snowflakes.
	inSecBand := f >= 946684800 && f <= 4102444800
	inMsBand := f >= 946684800000 && f <= 4102444800000
	if !inSecBand && !inMsBand {
		return s, false
	}
	return strconv.FormatFloat(f, 'f', -1, 64), true
}

func looksLikeJSONContainer(b []byte) bool {
	if len(b) < 2 {
		return false
	}
	return (b[0] == '{' && b[len(b)-1] == '}') || (b[0] == '[' && b[len(b)-1] == ']')
}

func decodeJSONUseNumber(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return val, true
}

func matchJSONBytes(sess *dynamicMatchSession, recRaw, liveRaw []byte) genericMatchVerdict {
	recVal, ok1 := decodeJSONUseNumber(recRaw)
	liveVal, ok2 := decodeJSONUseNumber(liveRaw)
	if !ok1 || !ok2 {
		return sess.markUnclear("json", "json_parse_unclear")
	}
	recCompiled, _ := compileJSONValue(recVal)
	liveCompiled, _ := compileJSONValue(liveVal)
	return matchJSONNodes(sess, "", recCompiled, liveCompiled, 0)
}

func singularArrayFieldName(fieldName string) string {
	if len(fieldName) > 2 && (fieldName[len(fieldName)-1] == 's' || fieldName[len(fieldName)-1] == 'S') &&
		!dynamicval.IsOpaqueTokenFieldName(fieldName) && !dynamicval.IsCredentialFieldName(fieldName) {
		cand := fieldName[:len(fieldName)-1]
		if dynamicval.IsOpaqueTokenFieldName(cand) || dynamicval.IsCredentialFieldName(cand) {
			return cand
		}
	}
	return fieldName
}

func matchJSONNodes(sess *dynamicMatchSession, fieldName string, recVal, liveVal any, depth int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if depth > maxGenericDynamicJSONDepth {
		return sess.markUnclear(fieldName, "depth_limit_exceeded")
	}
	if !sess.consumeNode() {
		return sess.markUnclear(fieldName, "work_limit_exceeded")
	}

	switch rv := recVal.(type) {
	case nil:
		if liveVal == nil {
			return sameVerdict()
		}
		return refuseGeneric(reasonDynamicVal, fieldName)
	case bool:
		lv, ok := liveVal.(bool)
		if !ok || rv != lv {
			return refuseGeneric(reasonDynamicVal, fieldName)
		}
		return sameVerdict()
	case string:
		lv, ok := liveVal.(string)
		if !ok {
			return refuseGeneric(reasonDynamicVal, fieldName)
		}
		if rv == lv {
			return sameVerdict()
		}
		if handled, v := sess.matchInlineMaskedHeaderValue(fieldName, rv, lv); handled {
			return v
		}
		if fieldName != "" && (dynamicval.IsCredentialHeader(fieldName) || strings.EqualFold(fieldName, "cookie") || dynamicval.IsCorrelationHeader(fieldName)) {
			if _, ok := dynamicval.MatchHeader(fieldName, rv, lv, sess.opts); ok {
				sess.usedDyn = true
				sess.dynCount++
				return appMadeVerdict()
			}
			return sess.matchDynamicValue(fieldName, rv, lv)
		}
		return matchTokenOrSegmented(sess, fieldName, rv, lv)
	case json.Number:
		lv, ok := liveVal.(json.Number)
		if !ok {
			return refuseGeneric(reasonDynamicVal, fieldName)
		}
		rs, ls := rv.String(), lv.String()
		if rs == ls {
			return sameVerdict()
		}
		if strings.ContainsAny(rs, "eE") || strings.ContainsAny(ls, "eE") {
			rNorm, rSci := normalizeJSONNumberForDynamicVal(rs)
			lNorm, lSci := normalizeJSONNumberForDynamicVal(ls)
			if rSci && lSci && rNorm != lNorm {
				return sess.matchDynamicValue(fieldName, rNorm, lNorm)
			}
			return sess.matchDynamicValue(fieldName, rs, ls)
		}
		// Fast path identical to dynamicval.MatchFieldValueVerdict: short
		// plain integers (<= 6 ASCII digits, non-scientific) are always
		// VerdictDifferent (never timestamps, epochs, dates, or hex-IDs).
		if len(rs) <= 6 && len(ls) <= 6 && isAllASCIIDigits(rs) && isAllASCIIDigits(ls) {
			return refuseGeneric(reasonDynamicVal, fieldName)
		}
		return sess.matchDynamicValue(fieldName, rs, ls)
	case []any:
		lv, ok := liveVal.([]any)
		if !ok {
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if len(rv) != len(lv) {
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if len(rv) == 0 {
			return sameVerdict()
		}
		elemField := singularArrayFieldName(fieldName)
		if len(rv) == 1 {
			return matchJSONNodes(sess, elemField, rv[0], lv[0], depth+1)
		}
		ordered := sess.clone()
		orderedOK := true
		var orderedVerdict genericMatchVerdict
		for i := range rv {
			v := matchJSONNodes(ordered, elemField, rv[i], lv[i], depth+1)
			if ordered.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				orderedOK = false
				orderedVerdict = v
				break
			}
		}
		if orderedOK && ordered.anyUnclear == sess.anyUnclear {
			sess.adopt(ordered)
			return appMadeVerdict()
		}
		if sess.allowUnorderedArrays {
			unord := sess.clone()
			uv := matchUnorderedJSONArray(unord, elemField, rv, lv, depth+1)
			if unord.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if uv.isRefused() {
				return uv
			}
			// When an in-order match already succeeded (with an unclear item)
			// and unordered search only fell back to unclear (e.g. >64 items,
			// work budget, or depth limit), preserve ordered and its element
			// echo bindings instead of adopting the limit fallback.
			if orderedOK && unord.anyUnclear {
				sess.adopt(ordered)
				if ordered.anyUnclear {
					return unclearVerdict(ordered.unclearField)
				}
				return appMadeVerdict()
			}
			sess.adopt(unord)
			return uv
		}
		if orderedOK {
			sess.adopt(ordered)
			if ordered.anyUnclear {
				return unclearVerdict(ordered.unclearField)
			}
			return appMadeVerdict()
		}
		return orderedVerdict
	case *compiledJSONObj:
		lv, ok := liveVal.(*compiledJSONObj)
		if !ok {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		if len(rv.byKey) != len(lv.byKey) {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		// Visit shared keys in pre-sorted deterministic order (scalars first,
		// containers second) so scalar diffs refuse before deep containers or
		// large arrays and echo bindings establish before sub-objects.
		var recOnly []string
		for _, e := range rv.scalars {
			if lChild, exists := lv.byKey[e.key]; exists {
				if v := matchJSONNodes(sess, e.key, e.val, lChild, depth+1); v.isRefused() {
					return v
				}
				if sess.aborted {
					return genericMatchVerdict{}
				}
			} else {
				recOnly = append(recOnly, e.key)
			}
		}
		for _, e := range rv.containers {
			if lChild, exists := lv.byKey[e.key]; exists {
				if v := matchJSONNodes(sess, e.key, e.val, lChild, depth+1); v.isRefused() {
					return v
				}
				if sess.aborted {
					return genericMatchVerdict{}
				}
			} else {
				recOnly = append(recOnly, e.key)
			}
		}
		if len(recOnly) == 0 {
			return appMadeVerdict()
		}
		liveOnly := make([]string, 0, len(recOnly))
		for _, e := range lv.scalars {
			if _, exists := rv.byKey[e.key]; !exists {
				liveOnly = append(liveOnly, e.key)
			}
		}
		for _, e := range lv.containers {
			if _, exists := rv.byKey[e.key]; !exists {
				liveOnly = append(liveOnly, e.key)
			}
		}
		if len(recOnly) != len(liveOnly) {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		return matchDynamicObjectKeys(sess, rv.byKey, lv.byKey, recOnly, liveOnly, depth)
	default:
		return sess.markUnclear(fieldName, "json_unknown_type")
	}
}

type genericBipartiteOutcome struct {
	matched        bool
	rememberedHits int
	anyUnclear     bool
	dynDiffs       int
	lIdx           int
}

type genericBipartiteEdge struct {
	lIdx int
	out  genericBipartiteOutcome
}

type bipartiteStatus uint8

const (
	bipartiteMatched bipartiteStatus = iota
	bipartiteNoMatch
	bipartiteBudget
	bipartiteCanceled
)

func bipartiteEdgeBetter(a, b genericBipartiteOutcome) bool {
	if a.rememberedHits != b.rememberedHits {
		return a.rememberedHits > b.rememberedHits
	}
	if a.anyUnclear != b.anyUnclear {
		return !a.anyUnclear
	}
	return a.dynDiffs < b.dynDiffs
}

// matchBipartiteOutcomes computes a complete 1-to-1 matching between nR
// recorded and nL live elements (nR == nL). Stage 1 prefers proven (non-unclear)
// pairs first; if Stage 1 locking leaves remaining items without partners, it
// falls back to a single-stage augmenting-path search over all edges (ordered
// proven-first) so proven-first locking can never deadlock a valid matching.
// Distinguishes bipartiteNoMatch (real mismatch) from bipartiteBudget (limit
// reached -> verdictUnclear) and bipartiteCanceled (ctx canceled -> abort).
func matchBipartiteOutcomes(
	nR, nL int,
	pairFn func(ri, lj int) genericBipartiteOutcome,
	canceled func() bool,
	budgetExceeded func() bool,
) ([]genericBipartiteOutcome, bool, bipartiteStatus) {
	if nR != nL || nR <= 0 {
		return nil, false, bipartiteNoMatch
	}
	provenAdj := make([][]genericBipartiteEdge, nR)
	allAdj := make([][]genericBipartiteEdge, nR)
	liveHasEdge := make([]bool, nL)
	pairChecks := 0
	sortEdges := func(edges []genericBipartiteEdge) {
		for a := 1; a < len(edges); a++ {
			cur := edges[a]
			b := a - 1
			for b >= 0 && bipartiteEdgeBetter(cur.out, edges[b].out) {
				edges[b+1] = edges[b]
				b--
			}
			edges[b+1] = cur
		}
	}
	for ri := 0; ri < nR; ri++ {
		if canceled != nil && canceled() {
			return nil, false, bipartiteCanceled
		}
		if budgetExceeded != nil && budgetExceeded() {
			return nil, false, bipartiteBudget
		}
		for lj := 0; lj < nL; lj++ {
			pairChecks++
			if pairChecks > maxBipartitePairChecks || (budgetExceeded != nil && budgetExceeded()) {
				return nil, false, bipartiteBudget
			}
			if canceled != nil && canceled() {
				return nil, false, bipartiteCanceled
			}
			sub := pairFn(ri, lj)
			if budgetExceeded != nil && budgetExceeded() {
				return nil, false, bipartiteBudget
			}
			if !sub.matched {
				continue
			}
			sub.lIdx = lj
			edge := genericBipartiteEdge{lIdx: lj, out: sub}
			allAdj[ri] = append(allAdj[ri], edge)
			if !sub.anyUnclear {
				provenAdj[ri] = append(provenAdj[ri], edge)
			}
			liveHasEdge[lj] = true
		}
		if len(allAdj[ri]) == 0 {
			return nil, false, bipartiteNoMatch
		}
		sortEdges(provenAdj[ri])
		sortEdges(allAdj[ri])
	}
	for lj := 0; lj < nL; lj++ {
		if !liveHasEdge[lj] {
			return nil, false, bipartiteNoMatch
		}
	}
	if canceled != nil && canceled() {
		return nil, false, bipartiteCanceled
	}

	dfsSteps := 0
	runMaxMatching := func(adj [][]genericBipartiteEdge, size int) ([]genericBipartiteOutcome, []int, []bool, bipartiteStatus) {
		matchL := make([]int, size)
		for b := range matchL {
			matchL[b] = -1
		}
		matchedR := make([]bool, size)
		edgesOut := make([]genericBipartiteOutcome, size)
		for a := 0; a < size; a++ {
			for _, e := range adj[a] {
				if matchL[e.lIdx] < 0 {
					matchL[e.lIdx] = a
					matchedR[a] = true
					edgesOut[a] = e.out
					break
				}
			}
		}
		visited := make([]int, size)
		visitGen := 0
		failStatus := bipartiteNoMatch
		var dfs func(a int) bool
		dfs = func(a int) bool {
			if canceled != nil && canceled() {
				failStatus = bipartiteCanceled
				return false
			}
			for _, e := range adj[a] {
				dfsSteps++
				if canceled != nil && canceled() {
					failStatus = bipartiteCanceled
					return false
				}
				if dfsSteps > maxBipartiteDFSSteps || (budgetExceeded != nil && budgetExceeded()) {
					failStatus = bipartiteBudget
					return false
				}
				if visited[e.lIdx] == visitGen {
					continue
				}
				visited[e.lIdx] = visitGen
				if matchL[e.lIdx] < 0 || dfs(matchL[e.lIdx]) {
					matchL[e.lIdx] = a
					edgesOut[a] = e.out
					return true
				}
				if failStatus != bipartiteNoMatch {
					return false
				}
			}
			return false
		}
		for a := 0; a < size; a++ {
			if matchedR[a] || len(adj[a]) == 0 {
				continue
			}
			visitGen++
			if dfs(a) {
				matchedR[a] = true
			} else if failStatus != bipartiteNoMatch {
				return nil, nil, nil, failStatus
			}
		}
		return edgesOut, matchL, matchedR, bipartiteMatched
	}

	// Stage 1: maximum-cardinality matching using only proven (non-unclear) pairs.
	matchEdge, provenMatchL, provenMatchedR, st1 := runMaxMatching(provenAdj, nR)
	if st1 != bipartiteMatched {
		return nil, false, st1
	}

	var remR, remL []int
	remLPos := make([]int, nL)
	for lj := 0; lj < nL; lj++ {
		if provenMatchL[lj] < 0 {
			remLPos[lj] = len(remL)
			remL = append(remL, lj)
		} else {
			remLPos[lj] = -1
		}
	}
	ambiguous := false
	for ri := 0; ri < nR; ri++ {
		if provenMatchedR[ri] {
			if len(provenAdj[ri]) > 1 {
				ambiguous = true
			}
		} else {
			remR = append(remR, ri)
		}
	}
	if len(remR) == 0 {
		return matchEdge, ambiguous, bipartiteMatched
	}

	// Stage 2: match remaining elements on remR x remL.
	stage2OK := len(remR) == len(remL)
	if stage2OK {
		k := len(remR)
		remAdj := make([][]genericBipartiteEdge, k)
		remLiveHasEdge := make([]bool, k)
		for a, ri := range remR {
			for _, e := range allAdj[ri] {
				b := remLPos[e.lIdx]
				if b < 0 {
					continue
				}
				remAdj[a] = append(remAdj[a], genericBipartiteEdge{lIdx: b, out: e.out})
				remLiveHasEdge[b] = true
			}
			if len(remAdj[a]) == 0 {
				stage2OK = false
				break
			}
			if len(remAdj[a]) > 1 {
				ambiguous = true
			}
		}
		if stage2OK {
			for b := 0; b < k; b++ {
				if !remLiveHasEdge[b] {
					stage2OK = false
					break
				}
			}
		}
		if stage2OK {
			remMatchEdge, _, remMatchedR, st2 := runMaxMatching(remAdj, k)
			if st2 == bipartiteCanceled || st2 == bipartiteBudget {
				return nil, false, st2
			}
			for a := 0; a < k; a++ {
				if !remMatchedR[a] {
					stage2OK = false
					break
				}
			}
			if stage2OK {
				for a, ri := range remR {
					matchEdge[ri] = remMatchEdge[a]
				}
				return matchEdge, ambiguous, bipartiteMatched
			}
		}
	}

	// Fallback: minimum-unclear (maximum-proven) complete bipartite matching
	// over allAdj via successive shortest augmenting paths (proven edge cost=0,
	// unclear edge cost=1). Accepted ONLY if the total number of proven edges
	// equals provenCount (so Stage 1 tie-breaking deadlocks are resolved, while
	// a proven pair like UUID-to-UUID is never broken into two unclear
	// word-to-UUID pairs to bypass a VerdictDifferent word mismatch).
	provenCount := nR - len(remR)
	if provenCount == 0 {
		// No proven edges existed at all; single-stage allAdj matching suffices.
		allEdges, _, allMatchedR, stAll := runMaxMatching(allAdj, nR)
		if stAll != bipartiteMatched {
			return nil, false, stAll
		}
		ambAll := false
		for ri := 0; ri < nR; ri++ {
			if !allMatchedR[ri] {
				return nil, false, bipartiteNoMatch
			}
			if len(allAdj[ri]) > 1 {
				ambAll = true
			}
		}
		return allEdges, ambAll, bipartiteMatched
	}
	// Successive shortest augmenting path (Bellman-Ford over bipartite graph of
	// size nR <= 64) to find a complete matching maximizing proven edges.
	const infCost = 1 << 28
	mR := make([]int, nR)
	mL := make([]int, nL)
	mEdge := make([]genericBipartiteOutcome, nR)
	for i := range mR {
		mR[i] = -1
		mL[i] = -1
	}
	edgeLookup := func(ri, lj int) (genericBipartiteOutcome, bool) {
		for _, e := range allAdj[ri] {
			if e.lIdx == lj {
				return e.out, true
			}
		}
		return genericBipartiteOutcome{}, false
	}
	edgeCost := func(o genericBipartiteOutcome) int {
		if o.anyUnclear {
			return 1
		}
		return 0
	}
	for aug := 0; aug < nR; aug++ {
		if canceled != nil && canceled() {
			return nil, false, bipartiteCanceled
		}
		// Nodes: 0..nR-1 are left (rec), nR..2*nR-1 are right (live).
		dist := make([]int, 2*nR)
		prevNode := make([]int, 2*nR)
		for i := range dist {
			dist[i] = infCost
			prevNode[i] = -1
		}
		for ri := 0; ri < nR; ri++ {
			if mR[ri] < 0 {
				dist[ri] = 0
			}
		}
		for iter := 0; iter < 2*nR; iter++ {
			updated := false
			for ri := 0; ri < nR; ri++ {
				if dist[ri] == infCost {
					continue
				}
				for _, e := range allAdj[ri] {
					dfsSteps++
					if dfsSteps > maxBipartiteDFSSteps || (budgetExceeded != nil && budgetExceeded()) {
						return nil, false, bipartiteBudget
					}
					if mR[ri] == e.lIdx {
						continue
					}
					c := edgeCost(e.out)
					if dist[ri]+c < dist[nR+e.lIdx] {
						dist[nR+e.lIdx] = dist[ri] + c
						prevNode[nR+e.lIdx] = ri
						updated = true
					}
				}
			}
			for lj := 0; lj < nL; lj++ {
				if mL[lj] < 0 || dist[nR+lj] == infCost {
					continue
				}
				ri := mL[lj]
				c := -edgeCost(mEdge[ri])
				if dist[nR+lj]+c < dist[ri] {
					dist[ri] = dist[nR+lj] + c
					prevNode[ri] = nR + lj
					updated = true
				}
			}
			if !updated {
				break
			}
		}
		bestL, bestD := -1, infCost
		for lj := 0; lj < nL; lj++ {
			if mL[lj] < 0 && dist[nR+lj] < bestD {
				bestD = dist[nR+lj]
				bestL = lj
			}
		}
		if bestL < 0 {
			return nil, false, bipartiteNoMatch
		}
		cur := nR + bestL
		for cur >= 0 {
			p := prevNode[cur]
			if p < 0 {
				break
			}
			if cur >= nR {
				ri, lj := p, cur-nR
				out, _ := edgeLookup(ri, lj)
				mR[ri] = lj
				mL[lj] = ri
				mEdge[ri] = out
			}
			cur = p
		}
	}
	gotProven := 0
	ambAll := false
	for ri := 0; ri < nR; ri++ {
		if mR[ri] < 0 {
			return nil, false, bipartiteNoMatch
		}
		if !mEdge[ri].anyUnclear {
			gotProven++
		}
		if len(allAdj[ri]) > 1 {
			ambAll = true
		}
	}
	if gotProven < provenCount {
		return nil, false, bipartiteNoMatch
	}
	return mEdge, ambAll, bipartiteMatched
}

// matchUnorderedJSONArray matches two JSON arrays whose elements appear in a
// different order, including when elements ALSO carry newly minted dynamic
// values (UUIDs, timestamps, tokens) in the same call. Exact-value elements are
// paired first in O(N) via canonicalJSONNodeKey, then each remaining pair is
// compared once (with canonical-key deduplication) and matched via proven-first
// matchBipartiteOutcomes. Budget/depth/64-item exhaustion returns verdictUnclear
// naming the limit; only proven mismatches refuse.
func matchUnorderedJSONArray(sess *dynamicMatchSession, fieldName string, rv, lv []any, depth int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if depth > maxGenericDynamicJSONDepth {
		return sess.markUnclear(fieldName, "depth_limit_exceeded")
	}
	n := len(rv)
	recMatched := make([]bool, n)
	liveUsed := make([]bool, n)
	recCanons := make([]string, n)
	liveCanons := make([]string, n)
	reordered := false

	// Pass 1: pair exact-value equal elements in O(N) without size cap so large
	// reordered static arrays (e.g. >64 items) match cleanly without notice.
	liveByCanon := make(map[string][]int, n)
	for j := 0; j < n; j++ {
		k := canonicalJSONNodeKey(lv[j])
		liveCanons[j] = k
		liveByCanon[k] = append(liveByCanon[k], j)
	}
	for i := 0; i < n; i++ {
		k := canonicalJSONNodeKey(rv[i])
		recCanons[i] = k
		if js := liveByCanon[k]; len(js) > 0 {
			j := js[0]
			liveByCanon[k] = js[1:]
			recMatched[i] = true
			liveUsed[j] = true
			if i != j {
				reordered = true
			}
		}
	}

	var remRec, remLive []int
	for i := 0; i < n; i++ {
		if !recMatched[i] {
			remRec = append(remRec, i)
		}
		if !liveUsed[i] {
			remLive = append(remLive, i)
		}
	}
	m := len(remRec)
	if m == 0 {
		if reordered {
			sess.usedArrayReorder = true
		}
		return appMadeVerdict()
	}
	if m != len(remLive) {
		return refuseGeneric(reasonItemCount, fieldName)
	}
	if m == 1 {
		work := sess.clone()
		v := matchJSONNodes(work, fieldName, rv[remRec[0]], lv[remLive[0]], depth)
		if work.aborted {
			sess.aborted = true
			return genericMatchVerdict{}
		}
		if v.isRefused() {
			return v
		}
		if reordered || remRec[0] != remLive[0] {
			work.usedArrayReorder = true
		}
		sess.adopt(work)
		return v
	}
	if m > maxGenericDynamicArrayOrder {
		return sess.markUnclear(fieldName, "array_order_limit_exceeded")
	}

	work := sess.clone()
	canceled := func() bool {
		return work.canceled()
	}
	budgetExceeded := func() bool {
		return work.budgetExceeded()
	}
	type canonPair struct{ r, l string }
	memo := make(map[canonPair]genericBipartiteOutcome, m*m)
	var firstRefusal genericMatchVerdict
	matchEdges, ambiguous, status := matchBipartiteOutcomes(m, m, func(u, v int) genericBipartiteOutcome {
		cp := canonPair{r: recCanons[remRec[u]], l: liveCanons[remLive[v]]}
		if cached, ok := memo[cp]; ok {
			return cached
		}
		probe := work.clone()
		prevDyn := probe.dynCount
		prevUnclear := probe.anyUnclear
		prevExisting := probe.usedExistingBinding
		ver := matchJSONNodes(probe, fieldName, rv[remRec[u]], lv[remLive[v]], depth)
		if probe.aborted {
			work.aborted = true
			return genericBipartiteOutcome{}
		}
		if ver.isRefused() {
			if !firstRefusal.isRefused() {
				firstRefusal = ver
			}
			memo[cp] = genericBipartiteOutcome{}
			return genericBipartiteOutcome{}
		}
		remHits := 0
		if probe.usedExistingBinding && !prevExisting {
			remHits = 1
		}
		out := genericBipartiteOutcome{
			matched:        true,
			rememberedHits: remHits,
			anyUnclear:     probe.anyUnclear && !prevUnclear,
			dynDiffs:       probe.dynCount - prevDyn,
		}
		memo[cp] = out
		return out
	}, canceled, budgetExceeded)
	switch status {
	case bipartiteCanceled:
		sess.aborted = true
		return genericMatchVerdict{}
	case bipartiteBudget:
		return sess.markUnclear(fieldName, "work_limit_exceeded")
	case bipartiteNoMatch:
		if firstRefusal.isRefused() {
			return firstRefusal
		}
		return refuseGeneric(reasonDynamicVal, fieldName)
	}

	// Re-apply matched pairs in recorded order onto work. If any element had >1
	// indistinguishable partner, avoid persisting ambiguous element bindings.
	beforeBindingsLen := len(work.bindings)
	applyMatched := func(target *dynamicMatchSession, order []int) genericMatchVerdict {
		for u := 0; u < m; u++ {
			v := matchJSONNodes(target, fieldName, rv[remRec[u]], lv[remLive[order[u]]], depth)
			if target.aborted {
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				return v
			}
		}
		if target.anyUnclear {
			return unclearVerdict(target.unclearField)
		}
		return appMadeVerdict()
	}
	order := make([]int, m)
	for u := 0; u < m; u++ {
		order[u] = matchEdges[u].lIdx
	}
	vRes := applyMatched(work, order)
	if work.aborted {
		sess.aborted = true
		return genericMatchVerdict{}
	}
	if (vRes.isRefused() || work.echoConflict) && m == 2 {
		// When 2 elements share a cross-element dynamic UUID (e.g. linked list
		// [{id:u1,next:u2},{id:u2,next:u3}]), check the sole alternate pairing
		// so consistent cross-element echo bindings are preserved in O(1).
		alt := sess.clone()
		altOrder := []int{1 - order[0], 1 - order[1]}
		altV := applyMatched(alt, altOrder)
		if !alt.aborted && !altV.isRefused() && !alt.echoConflict {
			work = alt
			order = altOrder
			vRes = altV
			ambiguous = false
		}
	}
	if vRes.isRefused() {
		return vRes
	}
	for u := 0; u < m; u++ {
		if remRec[u] != remLive[order[u]] {
			reordered = true
			break
		}
	}
	if ambiguous {
		work.bindings = work.bindings[:beforeBindingsLen]
		work.usedArrayReorder = true
	} else if reordered {
		work.usedArrayReorder = true
	}
	sess.adopt(work)
	return vRes
}

func matchDynamicObjectKeys(sess *dynamicMatchSession, rv, lv map[string]any, recOnly, liveOnly []string, depth int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if depth > maxGenericDynamicJSONDepth {
		return sess.markUnclear("object_keys", "depth_limit_exceeded")
	}
	if len(recOnly) == 1 {
		rk, lk := recOnly[0], liveOnly[0]
		if kv := matchTokenOrSegmented(sess, "", rk, lk); kv.isRefused() {
			return refuseGeneric(reasonKeyMismatch, rk)
		}
		return matchJSONNodes(sess, rk, rv[rk], lv[lk], depth+1)
	}
	slices.Sort(recOnly)
	slices.Sort(liveOnly)
	m := len(recOnly)
	if m != len(liveOnly) {
		return refuseGeneric(reasonKeyMismatch, "object_keys")
	}
	if m > maxGenericDynamicArrayOrder {
		return sess.markUnclear("object_keys", "array_order_limit_exceeded")
	}

	work := sess.clone()
	canceled := func() bool {
		return work.canceled()
	}
	budgetExceeded := func() bool {
		return work.budgetExceeded()
	}
	var firstRefusal genericMatchVerdict
	matchEdges, ambiguous, status := matchBipartiteOutcomes(m, m, func(u, v int) genericBipartiteOutcome {
		rk, lk := recOnly[u], liveOnly[v]
		probe := work.clone()
		if !probe.consumeNode() {
			return genericBipartiteOutcome{}
		}
		prevDyn := probe.dynCount
		prevUnclear := probe.anyUnclear
		prevExisting := probe.usedExistingBinding
		kv := matchTokenOrSegmented(probe, "", rk, lk)
		if kv.isRefused() {
			if !firstRefusal.isRefused() {
				firstRefusal = refuseGeneric(reasonKeyMismatch, rk)
			}
			return genericBipartiteOutcome{}
		}
		vv := matchJSONNodes(probe, rk, rv[rk], lv[lk], depth+1)
		if probe.aborted {
			work.aborted = true
			return genericBipartiteOutcome{}
		}
		if vv.isRefused() {
			if !firstRefusal.isRefused() {
				firstRefusal = vv
			}
			return genericBipartiteOutcome{}
		}
		remHits := 0
		if probe.usedExistingBinding && !prevExisting {
			remHits = 1
		}
		return genericBipartiteOutcome{
			matched:        true,
			rememberedHits: remHits,
			anyUnclear:     probe.anyUnclear && !prevUnclear,
			dynDiffs:       probe.dynCount - prevDyn,
		}
	}, canceled, budgetExceeded)
	switch status {
	case bipartiteCanceled:
		sess.aborted = true
		return genericMatchVerdict{}
	case bipartiteBudget:
		return sess.markUnclear("object_keys", "work_limit_exceeded")
	case bipartiteNoMatch:
		if firstRefusal.isRefused() {
			return firstRefusal
		}
		return refuseGeneric(reasonKeyMismatch, "object_keys")
	}
	beforeBindingsLen := len(work.bindings)
	for u := 0; u < m; u++ {
		rk, lk := recOnly[u], liveOnly[matchEdges[u].lIdx]
		if kv := matchTokenOrSegmented(work, "", rk, lk); kv.isRefused() {
			return refuseGeneric(reasonKeyMismatch, rk)
		}
		if vv := matchJSONNodes(work, rk, rv[rk], lv[lk], depth+1); vv.isRefused() {
			return vv
		}
		if work.aborted {
			sess.aborted = true
			return genericMatchVerdict{}
		}
	}
	if ambiguous {
		work.bindings = work.bindings[:beforeBindingsLen]
		work.usedArrayReorder = true
	}
	sess.adopt(work)
	if work.anyUnclear {
		return unclearVerdict(work.unclearField)
	}
	return appMadeVerdict()
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

type textLinePart struct {
	body string
	eol  string
}

func splitLinesPreserveEOL(s string) []textLinePart {
	var parts []textLinePart
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			eol := "\n"
			end := i
			if i > start && s[i-1] == '\r' {
				eol = "\r\n"
				end = i - 1
			}
			parts = append(parts, textLinePart{body: s[start:end], eol: eol})
			start = i + 1
		}
	}
	if start < len(s) || len(parts) == 0 {
		parts = append(parts, textLinePart{body: s[start:], eol: ""})
	}
	return parts
}

func isPlainCommandVerb(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if c != '_' && c != '-' {
			return false
		}
	}
	return hasAlpha && s[0] != '_' && s[0] != '-'
}

func allNonEmptyLinesAreJSON(lines []textLinePart) bool {
	found := false
	for _, l := range lines {
		t := bytes.TrimSpace([]byte(l.body))
		if len(t) == 0 {
			continue
		}
		if !looksLikeJSONContainer(t) || !json.Valid(t) {
			return false
		}
		found = true
	}
	return found
}

func matchStructuredLinesPrepared(sess *dynamicMatchSession, recLines, liveLines []textLinePart) genericMatchVerdict {
	return matchStructuredLinesPreparedWithMode(sess, recLines, liveLines, false)
}

func matchStructuredLinesPreparedWithMode(sess *dynamicMatchSession, recLines, liveLines []textLinePart, inBinaryRun bool) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if len(recLines) == 0 && len(liveLines) == 0 {
		return sameVerdict()
	}
	if len(recLines) != len(liveLines) {
		if len(recLines) > 0 && len(liveLines) > 0 {
			rToks, _ := splitLineTokens(recLines[0].body)
			lToks, _ := splitLineTokens(liveLines[0].body)
			if !inBinaryRun && len(rToks) > 0 && len(lToks) > 0 && rToks[0] != lToks[0] &&
				isPlainCommandVerb(rToks[0]) && isPlainCommandVerb(lToks[0]) {
				return refuseGeneric(reasonCommand, "line_0_command")
			}
			if allNonEmptyLinesAreJSON(recLines) && allNonEmptyLinesAreJSON(liveLines) {
				return refuseGeneric(reasonItemCount, "ndjson_lines")
			}
		}
		return sess.markUnclear("lines", "line_count_unclear")
	}
	limit := len(recLines)
	hitLimit := false
	if limit > maxGenericDynamicLineCount {
		limit = maxGenericDynamicLineCount
		hitLimit = true
	}
	for i := 0; i < limit; i++ {
		if sess.canceled() {
			return genericMatchVerdict{}
		}
		if recLines[i].eol != liveLines[i].eol {
			sess.markUnclear("lines", "line_eol_unclear")
		}
		rl, ll := recLines[i].body, liveLines[i].body
		if rl == ll {
			continue
		}
		if v := matchStructuredLineWithMode(sess, rl, ll, i == 0, inBinaryRun); v.isRefused() {
			return v
		}
		if sess.aborted {
			return genericMatchVerdict{}
		}
	}
	if hitLimit {
		return sess.markUnclear("lines", "line_limit_exceeded")
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func matchStructuredLine(sess *dynamicMatchSession, rl, ll string, isFirstLine bool) genericMatchVerdict {
	return matchStructuredLineWithMode(sess, rl, ll, isFirstLine, false)
}

func matchStructuredLineWithMode(sess *dynamicMatchSession, rl, ll string, isFirstLine, inBinaryRun bool) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	rt := bytes.TrimSpace([]byte(rl))
	lt := bytes.TrimSpace([]byte(ll))
	if looksLikeJSONContainer(rt) && looksLikeJSONContainer(lt) && json.Valid(rt) && json.Valid(lt) {
		return matchJSONBytes(sess, rt, lt)
	}

	// Header-style "Name: Value" lines (e.g. text RPC / wire headers).
	if rName, rVal, rOK := splitHeaderLine(rl); rOK {
		if lName, lVal, lOK := splitHeaderLine(ll); lOK {
			if rName != lName {
				return refuseGeneric(reasonKeyMismatch, rName)
			}
			if handled, v := sess.matchInlineMaskedHeaderValue(rName, rVal, lVal); handled {
				return v
			}
			if dynamicval.IsCredentialHeader(rName) || strings.EqualFold(rName, "cookie") || dynamicval.IsCorrelationHeader(rName) {
				if kind, ok := dynamicval.MatchHeader(rName, rVal, lVal, sess.opts); ok {
					sess.usedDyn = true
					sess.dynCount++
					if kind != dynamicval.KindTimestamp && dynamicval.IsCorrelationHeader(rName) {
						switch sess.checkExistingBinding(rVal, lVal) {
						case bindingMatched:
							return appMadeVerdict()
						case bindingConflict:
							sess.echoConflict = true
							return sess.markUnclear(rName, "echo_conflict")
						}
						sess.bindLocal(rVal, lVal, true)
					}
					return appMadeVerdict()
				}
				return sess.matchDynamicValue(rName, rVal, lVal)
			}
			if looksLikeJSONContainer([]byte(rVal)) && looksLikeJSONContainer([]byte(lVal)) &&
				json.Valid([]byte(rVal)) && json.Valid([]byte(lVal)) {
				return matchJSONBytes(sess, []byte(rVal), []byte(lVal))
			}
			return matchTokenOrSegmented(sess, rName, rVal, lVal)
		}
	}

	rToks, rSeps := splitLineTokens(rl)
	lToks, lSeps := splitLineTokens(ll)
	if len(rToks) == 0 || len(lToks) == 0 {
		if len(rToks) == 0 && len(lToks) == 0 {
			return sess.markUnclear("line", "spacing_unclear")
		}
		return sess.markUnclear("line", "token_count_unclear")
	}
	if !inBinaryRun && rToks[0] != lToks[0] && isPlainCommandVerb(rToks[0]) && isPlainCommandVerb(lToks[0]) {
		return refuseGeneric(reasonCommand, "command")
	}
	if len(rToks) != len(lToks) {
		return sess.markUnclear("line", "token_count_unclear")
	}
	if len(rSeps) != len(lSeps) {
		sess.markUnclear("line", "spacing_unclear")
	} else {
		for i := range rSeps {
			if rSeps[i] != lSeps[i] {
				sess.markUnclear("line", "spacing_unclear")
				break
			}
		}
	}
	limit := len(rToks)
	hitLimit := false
	if limit > maxGenericDynamicTokCount {
		limit = maxGenericDynamicTokCount
		hitLimit = true
	}
	for i := 0; i < limit; i++ {
		if sess.canceled() {
			return genericMatchVerdict{}
		}
		rTok, lTok := rToks[i], lToks[i]
		if rTok == lTok {
			continue
		}
		if i == 0 {
			if v := matchSingleStructuredToken(sess, "", rTok, lTok, isFirstLine && !inBinaryRun); v.isRefused() {
				return v
			}
			continue
		}
		hint := inferFieldHint(rToks, i)
		if v := matchSingleStructuredToken(sess, hint, rTok, lTok, false); v.isRefused() {
			return v
		}
	}
	if hitLimit {
		return sess.markUnclear("tokens", "token_limit_exceeded")
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func splitHeaderLine(line string) (name, val string, ok bool) {
	idx := strings.Index(line, ": ")
	if idx <= 0 {
		return "", "", false
	}
	name = line[:idx]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !isValid {
			return "", "", false
		}
	}
	return name, line[idx+2:], true
}

func splitLineTokens(line string) (tokens []string, seps []string) {
	i := 0
	n := len(line)
	for i < n {
		sepStart := i
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		seps = append(seps, line[sepStart:i])
		if i >= n {
			break
		}
		tokStart := i
		quote := byte(0)
		if line[i] == '\'' || line[i] == '"' {
			quote = line[i]
			i++
			for i < n && line[i] != quote {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if i < n {
				i++
			}
		} else if line[i] == '{' || line[i] == '[' {
			depth := 0
			inStr := false
			for i < n {
				ch := line[i]
				if inStr {
					if ch == '\\' && i+1 < n {
						i += 2
						continue
					}
					if ch == '"' {
						inStr = false
					}
				} else {
					switch ch {
					case '"':
						inStr = true
					case '{', '[':
						depth++
					case '}', ']':
						depth--
						if depth == 0 {
							i++
							goto tokDone
						}
					}
				}
				i++
			}
		} else {
			for i < n && line[i] != ' ' && line[i] != '\t' {
				i++
			}
		}
	tokDone:
		tokens = append(tokens, line[tokStart:i])
	}
	return tokens, seps
}

func inferFieldHint(toks []string, idx int) string {
	if idx <= 0 {
		return ""
	}
	prev := strings.ToLower(strings.TrimRight(toks[idx-1], ":="))
	switch prev {
	case "auth", "bearer":
		return "token"
	case "sess", "session", "sessions":
		return "session_id"
	case "expirations":
		return "expiration"
	case "token", "nonce", "id", "request_id", "trace_id", "timestamp", "ts", "time", "key":
		return prev
	}
	return ""
}

func matchSingleStructuredToken(sess *dynamicMatchSession, hint, rTok, lTok string, posZero bool) genericMatchVerdict {
	if rTok == lTok {
		return sameVerdict()
	}
	if looksLikeJSONContainer([]byte(rTok)) && looksLikeJSONContainer([]byte(lTok)) &&
		json.Valid([]byte(rTok)) && json.Valid([]byte(lTok)) {
		return matchJSONBytes(sess, []byte(rTok), []byte(lTok))
	}
	// Semicolon-delimited key=value fields (e.g. "item=book;qty=1"): each
	// key=value entry is an own structural field whose value refusal stays
	// refused, while differing trailing/extra piece counts stay guarded by
	// whole-value dynamicval.
	if (strings.IndexByte(rTok, ';') >= 0 || strings.IndexByte(lTok, ';') >= 0) &&
		strings.IndexByte(rTok, '=') > 0 && strings.IndexByte(lTok, '=') > 0 {
		rParts := strings.Split(rTok, ";")
		lParts := strings.Split(lTok, ";")
		n := min(len(rParts), len(lParts))
		probe := sess.clone()
		for i := 0; i < n; i++ {
			if rParts[i] == lParts[i] {
				continue
			}
			if rEq := strings.IndexByte(rParts[i], '='); rEq > 0 {
				if lEq := strings.IndexByte(lParts[i], '='); lEq == rEq && rParts[i][:rEq] == lParts[i][:lEq] {
					if v := matchSingleStructuredToken(probe, rParts[i][:rEq], rParts[i], lParts[i], false); v.isRefused() {
						return v
					}
					continue
				}
			}
			if v := matchSingleStructuredToken(probe, hint, rParts[i], lParts[i], false); v.isRefused() {
				return guardCutPieceVerdict(sess, hint, rTok, lTok, v)
			}
		}
		if len(rParts) != len(lParts) {
			return guardCutPieceVerdict(sess, hint, rTok, lTok, refuseGeneric(reasonItemCount, hint))
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return unclearVerdict(probe.unclearField)
		}
		return appMadeVerdict()
	}
	// Structured key=value token (own unit, allowed at any position including 0).
	if rEq := strings.IndexByte(rTok, '='); rEq > 0 {
		if lEq := strings.IndexByte(lTok, '='); lEq == rEq && rTok[:rEq] == lTok[:lEq] {
			field := rTok[:rEq]
			if handled, v := sess.matchInlineMaskedValue(field, rTok, lTok); handled {
				return v
			}
			rv, lv := rTok[rEq+1:], lTok[lEq+1:]
			if looksLikeJSONContainer([]byte(rv)) && looksLikeJSONContainer([]byte(lv)) &&
				json.Valid([]byte(rv)) && json.Valid([]byte(lv)) {
				return matchJSONBytes(sess, []byte(rv), []byte(lv))
			}
			rvUnq, lvUnq, ok := stripMatchingQuotes(rv, lv)
			if !ok {
				return sess.markUnclear(field, "quote_mismatch_unclear")
			}
			return matchTokenOrSegmented(sess, field, rvUnq, lvUnq)
		}
	}
	if posZero {
		if isPlainCommandVerb(rTok) && isPlainCommandVerb(lTok) {
			return refuseGeneric(reasonCommand, "command")
		}
		// Non-command position-0 token (e.g. log timestamp "2026-12-23T10:00:00Z"
		// or "[2026-12-23]"): judge via matchTokenOrSegmented rather than refusing.
		return matchTokenOrSegmented(sess, hint, rTok, lTok)
	}
	if handled, v := sess.matchInlineMaskedValue(hint, rTok, lTok); handled {
		return v
	}
	rvUnq, lvUnq, ok := stripMatchingQuotes(rTok, lTok)
	if !ok {
		return sess.markUnclear(hint, "quote_mismatch_unclear")
	}
	return matchTokenOrSegmented(sess, hint, rvUnq, lvUnq)
}

func (s *dynamicMatchSession) matchInlineMaskedValue(fieldName, rv, lv string) (bool, genericMatchVerdict) {
	if s.noiseChecker == nil || !s.noiseChecker.IsNoisy(rv) {
		return false, genericMatchVerdict{}
	}
	if len(lv) > 0 {
		return true, s.markUnclear(fieldName, "masked_inline_value")
	}
	return true, refuseGeneric(reasonDynamicVal, fieldName)
}

func (s *dynamicMatchSession) matchInlineMaskedHeaderValue(fieldName, rv, lv string) (bool, genericMatchVerdict) {
	if handled, v := s.matchInlineMaskedValue(fieldName, rv, lv); handled {
		return true, v
	}
	if s.noiseChecker == nil {
		return false, genericMatchVerdict{}
	}
	if rScheme, rRest, ok1 := strings.Cut(rv, " "); ok1 && rScheme != "" && rRest != "" {
		if lScheme, lRest, ok2 := strings.Cut(lv, " "); ok2 && strings.EqualFold(rScheme, lScheme) {
			if handled, v := s.matchInlineMaskedValue(fieldName, rRest, lRest); handled {
				return true, v
			}
		}
	}
	return false, genericMatchVerdict{}
}

func stripMatchingQuotes(a, b string) (string, string, bool) {
	if len(a) >= 2 && (a[0] == '\'' || a[0] == '"') && a[len(a)-1] == a[0] {
		if len(b) < 2 || b[0] != a[0] || b[len(b)-1] != a[0] {
			return "", "", false
		}
		return a[1 : len(a)-1], b[1 : len(b)-1], true
	}
	if len(b) >= 2 && (b[0] == '\'' || b[0] == '"') && b[len(b)-1] == b[0] {
		return "", "", false
	}
	return a, b, true
}

// dateTimeShape classifies common date/time string formats so they are
// NEVER split on ':', '/', '-', or '.' into plain numbers before dynamicval.
type dateTimeShape uint8

const (
	dtShapeNone      dateTimeShape = iota
	dtShapeHM                      // HH:MM
	dtShapeHMS                     // HH:MM:SS[.frac][tz]
	dtShapeYMD_Dash                // YYYY-MM-DD
	dtShapeYMD_Slash               // YYYY/MM/DD[ HH:MM[:SS...]]
	dtShapeDMY_Slash               // DD/MM/YYYY or MM/DD/YYYY[ HH:MM[:SS...]]
	dtShapeYMD_Dot                 // YYYY.MM.DD[ HH:MM[:SS...]]
	dtShapeDMY_Dash                // DD-MM-YYYY or MM-DD-YYYY[ HH:MM[:SS...]]
	dtShapeYMD_HM                  // YYYY-MM-DD[T ]HH:MM
	dtShapeYMD_HMS                 // YYYY-MM-DD[T ]HH:MM:SS[.frac][tz]
	dtShapeLDAP                    // YYYYMMDDHHMMSS[.0]Z
)

func isTwoDigitRange(s string, lo, hi int) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	v := int(s[0]-'0')*10 + int(s[1]-'0')
	return v >= lo && v <= hi
}

func isFourDigitYear(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	return y >= 1900 && y <= 2199
}

func isTimeHM(s string) bool {
	return len(s) == 5 && s[2] == ':' && isTwoDigitRange(s[0:2], 0, 23) && isTwoDigitRange(s[3:5], 0, 59)
}

func isTimeHMSWithOptFracTZ(s string) bool {
	if len(s) < 8 || s[2] != ':' || s[5] != ':' {
		return false
	}
	if !isTwoDigitRange(s[0:2], 0, 23) || !isTwoDigitRange(s[3:5], 0, 59) || !isTwoDigitRange(s[6:8], 0, 60) {
		return false
	}
	pos := 8
	if pos < len(s) && s[pos] == '.' {
		pos++
		start := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == start || pos-start > 9 {
			return false
		}
	}
	if pos == len(s) {
		return true
	}
	switch s[pos] {
	case 'Z', 'z':
		return pos+1 == len(s)
	case '+', '-':
		rest := s[pos+1:]
		switch len(rest) {
		case 2, 4:
			return isAllASCIIDigits(rest)
		case 5:
			return rest[2] == ':' && isAllASCIIDigits(rest[:2]) && isAllASCIIDigits(rest[3:])
		}
	}
	return false
}

func dateTimeShapeOf(s string) dateTimeShape {
	if len(s) < 5 || len(s) > 40 {
		return dtShapeNone
	}
	if isTimeHM(s) {
		return dtShapeHM
	}
	if isTimeHMSWithOptFracTZ(s) {
		return dtShapeHMS
	}
	// LDAP GeneralizedTime: YYYYMMDDHHMMSSZ or YYYYMMDDHHMMSS.0Z
	if (len(s) == 15 || len(s) == 17) && (s[len(s)-1] == 'Z' || s[len(s)-1] == 'z') && isAllASCIIDigits(s[:14]) && isFourDigitYear(s[:4]) {
		if len(s) == 15 || (s[14] == '.' && s[15] >= '0' && s[15] <= '9') {
			return dtShapeLDAP
		}
	}
	if len(s) >= 10 {
		datePart := s[:10]
		rest := ""
		hasTime := false
		if len(s) > 10 {
			if s[10] != ' ' && s[10] != 'T' {
				return dtShapeNone
			}
			rest = s[11:]
			hasTime = true
		}
		if datePart[4] == '-' && datePart[7] == '-' && isFourDigitYear(datePart[:4]) &&
			isTwoDigitRange(datePart[5:7], 1, 12) && isTwoDigitRange(datePart[8:10], 1, 31) {
			if !hasTime {
				return dtShapeYMD_Dash
			}
			if isTimeHM(rest) {
				return dtShapeYMD_HM
			}
			if isTimeHMSWithOptFracTZ(rest) {
				return dtShapeYMD_HMS
			}
			return dtShapeNone
		}
		if datePart[4] == '/' && datePart[7] == '/' && isFourDigitYear(datePart[:4]) &&
			isTwoDigitRange(datePart[5:7], 1, 12) && isTwoDigitRange(datePart[8:10], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeYMD_Slash
			}
			return dtShapeNone
		}
		if datePart[2] == '/' && datePart[5] == '/' && isFourDigitYear(datePart[6:10]) &&
			isTwoDigitRange(datePart[0:2], 1, 31) && isTwoDigitRange(datePart[3:5], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeDMY_Slash
			}
			return dtShapeNone
		}
		if datePart[4] == '.' && datePart[7] == '.' && isFourDigitYear(datePart[:4]) &&
			isTwoDigitRange(datePart[5:7], 1, 12) && isTwoDigitRange(datePart[8:10], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeYMD_Dot
			}
			return dtShapeNone
		}
		if datePart[2] == '-' && datePart[5] == '-' && isFourDigitYear(datePart[6:10]) &&
			isTwoDigitRange(datePart[0:2], 1, 31) && isTwoDigitRange(datePart[3:5], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeDMY_Dash
			}
			return dtShapeNone
		}
	}
	return dtShapeNone
}

func isDateOrTimeShapePair(a, b string) bool {
	sa := dateTimeShapeOf(a)
	return sa != dtShapeNone && sa == dateTimeShapeOf(b)
}

// guardCutPieceVerdict ensures a cut piece (substrings split on ':', ';',
// or shared prefix/suffix) NEVER refuses when dynamicval on the WHOLE value
// returns VerdictUnclear (or VerdictAppMinted).
func guardCutPieceVerdict(sess *dynamicMatchSession, fieldName, wholeRec, wholeLive string, cutV genericMatchVerdict) genericMatchVerdict {
	if !cutV.isRefused() || sess.aborted {
		return cutV
	}
	wholeVerdict, wholeKind, wholeReason := dynamicval.MatchFieldValueVerdict(fieldName, wholeRec, wholeLive, sess.opts)
	switch wholeVerdict {
	case dynamicval.VerdictAppMinted:
		sess.usedDyn = true
		sess.dynCount++
		if wholeKind != dynamicval.KindTimestamp {
			sess.bindLocal(wholeRec, wholeLive, true)
		}
		return appMadeVerdict()
	case dynamicval.VerdictUnclear:
		return sess.markUnclear(fieldName, wholeReason)
	default:
		return cutV
	}
}

// matchTokenOrSegmented compares rv against lv directly via dynamicval, or when
// they share a constant delimiter-bounded prefix/suffix (e.g. "session:<uuid>",
// "/orders/<uuid>/status", "tok:<random>") extracts echo pairs and app-made
// segments while keeping whole date/time shapes unsplit and ensuring cut pieces
// never refuse when dynamicval calls the whole value Unclear.
func matchTokenOrSegmented(sess *dynamicMatchSession, fieldName, rv, lv string) genericMatchVerdict {
	if rv == lv {
		return sameVerdict()
	}
	if handled, v := sess.matchInlineMaskedValue(fieldName, rv, lv); handled {
		return v
	}
	// Structure rule: JSON container vs plain text MUST refuse before any
	// ';' or ':' splitting; JSON on both sides is compared structurally.
	recIsJSON := looksLikeJSONContainerStr(rv) && len(rv) <= maxGenericDynamicValBytes && json.Valid([]byte(rv))
	liveIsJSON := looksLikeJSONContainerStr(lv) && len(lv) <= maxGenericDynamicValBytes && json.Valid([]byte(lv))
	if recIsJSON != liveIsJSON {
		return refuseGeneric(reasonKeyMismatch, fieldName)
	}
	if recIsJSON && liveIsJSON {
		return sess.matchDynamicValue(fieldName, rv, lv)
	}
	// Before ANY split, if both sides share a date or time shape, pass the
	// WHOLE value to dynamicval once and use that verdict.
	if isDateOrTimeShapePair(rv, lv) {
		return sess.matchDynamicValue(fieldName, rv, lv)
	}
	// Own structural units: URLs and slash-delimited paths/queries.
	if handled, v := matchURLOrPathStructured(sess, fieldName, rv, lv); handled {
		return v
	}
	// Cut pieces below (';', ':', shared prefix/suffix) are used to find echo
	// pairs and app-made parts, and guarded by guardCutPieceVerdict.
	if strings.IndexByte(rv, ';') >= 0 || strings.IndexByte(lv, ';') >= 0 {
		rParts := strings.Split(rv, ";")
		lParts := strings.Split(lv, ";")
		if len(rParts) != len(lParts) {
			return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonItemCount, fieldName))
		}
		probe := sess.clone()
		for i := range rParts {
			if rParts[i] == lParts[i] {
				continue
			}
			if v := matchSingleStructuredToken(probe, fieldName, rParts[i], lParts[i], false); v.isRefused() {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, v)
			}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return unclearVerdict(probe.unclearField)
		}
		return appMadeVerdict()
	}
	// Colon-prefixed ISO timestamps (e.g. "event:2026-12-23T10:12:00Z").
	if rPre, rTS, rok := splitColonISOTimestamp(rv); rok {
		if lPre, lTS, lok := splitColonISOTimestamp(lv); lok {
			probe := sess.clone()
			if rPre != lPre {
				if pv := matchTokenOrSegmented(probe, fieldName, rPre, lPre); pv.isRefused() {
					return guardCutPieceVerdict(sess, fieldName, rv, lv, pv)
				}
			}
			if tv := probe.matchDynamicValue(fieldName, rTS, lTS); tv.isRefused() {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, tv)
			}
			sess.adopt(probe)
			if probe.anyUnclear {
				return unclearVerdict(probe.unclearField)
			}
			return appMadeVerdict()
		}
		return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, fieldName))
	}
	if _, _, lok := splitColonISOTimestamp(lv); lok {
		return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, fieldName))
	}
	// Colon-delimited compound keys (non-URL, non-ISO timestamp).
	if (strings.IndexByte(rv, ':') > 0 || strings.IndexByte(lv, ':') > 0) &&
		!strings.Contains(rv, "://") && !strings.Contains(lv, "://") &&
		!isISOTimestampPrefix(rv) && !isISOTimestampPrefix(lv) &&
		!strings.ContainsAny(rv, " \t\r\n") && !strings.ContainsAny(lv, " \t\r\n") {
		rParts := strings.Split(rv, ":")
		lParts := strings.Split(lv, ":")
		if len(rParts) != len(lParts) {
			return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonItemCount, fieldName))
		}
		if len(rParts) > 1 {
			probe := sess.clone()
			for i := range rParts {
				if rParts[i] == lParts[i] {
					continue
				}
				segField := fieldName
				if (segField == "" || isGenericContainerFieldName(segField)) && i > 0 {
					if hint := extractPrefixFieldHint(rParts[i-1] + ":"); hint != "" {
						segField = hint
					}
				}
				switch probe.checkExistingBinding(rParts[i], lParts[i]) {
				case bindingMatched:
					continue
				case bindingConflict:
					verdict, _, _ := dynamicval.MatchFieldValueVerdict(segField, rParts[i], lParts[i], probe.opts)
					if verdict == dynamicval.VerdictDifferent {
						return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
					}
					probe.echoConflict = true
					probe.markUnclear(segField, "echo_conflict")
					continue
				}
				if probe.tryProvenDynamicValue(segField, rParts[i], lParts[i]) ||
					matchRoundedMinuteBucket(probe, segField, rParts[i], lParts[i]) {
					continue
				}
				if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(probe, segField, rParts[i], lParts[i]); matched {
					continue
				} else if refused {
					return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
				}
				if sv := probe.matchDynamicValue(segField, rParts[i], lParts[i]); sv.isRefused() {
					return guardCutPieceVerdict(sess, fieldName, rv, lv, sv)
				}
			}
			sess.adopt(probe)
			if probe.anyUnclear {
				return unclearVerdict(probe.unclearField)
			}
			return appMadeVerdict()
		}
	}
	// Peel any shared delimited prefix/suffix to find echo pairs and app-made
	// parts (guarded so a cut piece never refuses a whole Unclear value).
	if !isBareStandardBase64Binary(rv) || !isBareStandardBase64Binary(lv) {
		if prefix, rMid, lMid, _, ok := splitSharedDelimitedCore(rv, lv); ok {
			segField := fieldName
			if segField == "" || isGenericContainerFieldName(segField) {
				if hint := extractPrefixFieldHint(prefix); hint != "" {
					segField = hint
				}
			}
			probe := sess.clone()
			switch probe.checkExistingBinding(rMid, lMid) {
			case bindingMatched:
				sess.adopt(probe)
				return appMadeVerdict()
			case bindingConflict:
				verdict, _, _ := dynamicval.MatchFieldValueVerdict(segField, rMid, lMid, probe.opts)
				if verdict != dynamicval.VerdictDifferent {
					probe.echoConflict = true
					uv := probe.markUnclear(segField, "echo_conflict")
					sess.adopt(probe)
					return uv
				}
				return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
			}
			if probe.tryProvenDynamicValue(segField, rMid, lMid) ||
				matchRoundedMinuteBucket(probe, segField, rMid, lMid) {
				sess.adopt(probe)
				return appMadeVerdict()
			}
			if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(probe, segField, rMid, lMid); matched {
				sess.adopt(probe)
				if probe.anyUnclear {
					return unclearVerdict(probe.unclearField)
				}
				return appMadeVerdict()
			} else if refused {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
			}
			if probe.tryProvenDynamicValue(fieldName, rv, lv) {
				sess.adopt(probe)
				return appMadeVerdict()
			}
			if sv := probe.matchDynamicValue(segField, rMid, lMid); !sv.isRefused() {
				sess.adopt(probe)
				return sv
			} else {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, sv)
			}
		}
	}
	if sess.tryProvenDynamicValue(fieldName, rv, lv) {
		return appMadeVerdict()
	}
	if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(sess, fieldName, rv, lv); matched {
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()
	} else if refused {
		return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, fieldName))
	}
	return sess.matchDynamicValue(fieldName, rv, lv)
}

func isGenericContainerFieldName(fieldName string) bool {
	switch strings.ToLower(fieldName) {
	case "key", "name", "k":
		return true
	}
	return false
}

func looksLikeJSONContainerStr(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 {
		return false
	}
	return (trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') ||
		(trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')
}

func canonicalJSONNodeKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "N"
	case bool:
		if x {
			return "B1"
		}
		return "B0"
	case json.Number:
		return "D:" + x.String()
	case string:
		return "S:" + strconv.Itoa(len(x)) + ":" + x
	case []any:
		var b strings.Builder
		b.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(canonicalJSONNodeKey(el))
		}
		b.WriteByte(']')
		return b.String()
	case *compiledJSONObj:
		var b strings.Builder
		b.WriteByte('{')
		first := true
		for _, e := range x.scalars {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(strconv.Itoa(len(e.key)))
			b.WriteByte(':')
			b.WriteString(e.key)
			b.WriteByte('=')
			b.WriteString(canonicalJSONNodeKey(e.val))
		}
		for _, e := range x.containers {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(strconv.Itoa(len(e.key)))
			b.WriteByte(':')
			b.WriteString(e.key)
			b.WriteByte('=')
			b.WriteString(canonicalJSONNodeKey(e.val))
		}
		b.WriteByte('}')
		return b.String()
	default:
		return "?"
	}
}

func isCompactOrISODate(s string) bool {
	if len(s) == 8 {
		for i := 0; i < 8; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return s[0] == '2' && s[1] == '0'
	}
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
			if s[idx] < '0' || s[idx] > '9' {
				return false
			}
		}
		return s[0] == '2' && s[1] == '0'
	}
	return false
}

func parseUnixMinuteBucket(s string) (int64, bool) {
	if len(s) != 8 {
		return 0, false
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 20000000 || v > 40000000 {
		return 0, false
	}
	return v, true
}

func matchRoundedMinuteBucket(sess *dynamicMatchSession, fieldName, rMid, lMid string) bool {
	if rMid == lMid {
		return false
	}
	if sess.opts.IndexIncomplete || sess.opts.RecordedAt.IsZero() {
		return false
	}
	rMin, ok1 := parseUnixMinuteBucket(rMid)
	lMin, ok2 := parseUnixMinuteBucket(lMid)
	if !ok1 || !ok2 {
		return false
	}
	if sess.opts.IsKnownValue != nil && (sess.opts.IsKnownValue(rMid) || sess.opts.IsKnownValue(lMid)) {
		return false
	}
	if sess.opts.WasAnsweredBefore != nil && sess.opts.WasAnsweredBefore(rMid, sess.opts.RecordedAt) {
		return false
	}
	rSec := strconv.FormatInt(rMin*60, 10)
	lSec := strconv.FormatInt(lMin*60, 10)
	opts := sess.opts
	opts.FieldName = fieldName
	if !dynamicval.MatchTimestamp(rSec, lSec, opts) {
		return false
	}
	sess.usedDyn = true
	sess.dynCount++
	return true
}

func startsLikeNameOrPath(s string) bool {
	if len(s) == 0 {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '/'
}

func splitDelimitedCalendarSuffix(s string) (prefix, suf string, ok bool) {
	if !startsLikeNameOrPath(s) {
		return "", "", false
	}
	for _, sufLen := range []int{10, 8, 7, 6, 4} {
		if len(s) <= sufLen+1 {
			continue
		}
		i := len(s) - sufLen
		if !isNamePartDelim(s[i-1]) {
			continue
		}
		cand := s[i:]
		if _, _, dOK := parseCalendarDateToken(cand); dOK {
			return s[:i], cand, true
		}
		if _, _, _, ymOK := parseYearMonthToken(cand); ymOK {
			return s[:i], cand, true
		}
		if _, yOK := parsePlainYearToken(cand); yOK {
			return s[:i], cand, true
		}
	}
	return "", "", false
}

func isCanonicalUUID36(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func containsURLOrQuerySyntax(s string) bool {
	return strings.Contains(s, "://") || strings.ContainsAny(s, "?&=# \t\r\n")
}

func hasHTTPURLSchemeStr(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

func hasURLQueryKeyFold(q url.Values, lowerKey string) bool {
	for k := range q {
		if strings.EqualFold(k, lowerKey) {
			return true
		}
	}
	return false
}

func isPresignedURLQuery(q url.Values) bool {
	if hasURLQueryKeyFold(q, "x-amz-signature") && (hasURLQueryKeyFold(q, "x-amz-credential") || hasURLQueryKeyFold(q, "x-amz-date")) {
		return true
	}
	if hasURLQueryKeyFold(q, "x-goog-signature") && (hasURLQueryKeyFold(q, "x-goog-credential") || hasURLQueryKeyFold(q, "x-goog-date")) {
		return true
	}
	return hasURLQueryKeyFold(q, "sig") && (hasURLQueryKeyFold(q, "se") || hasURLQueryKeyFold(q, "st") || hasURLQueryKeyFold(q, "sv") || hasURLQueryKeyFold(q, "sp"))
}

func isRotatingPresignedQueryKey(key string) bool {
	switch strings.ToLower(key) {
	case "x-amz-signature", "x-amz-credential", "x-amz-date", "x-amz-security-token",
		"x-goog-signature", "x-goog-credential", "x-goog-date", "x-goog-security-token",
		"sig", "se", "st", "sv", "sp", "signature", "expires", "token":
		return true
	}
	return false
}

func matchURLOrPathStructured(sess *dynamicMatchSession, fieldName, rv, lv string) (bool, genericMatchVerdict) {
	rHTTP, lHTTP := hasHTTPURLSchemeStr(rv), hasHTTPURLSchemeStr(lv)
	if rHTTP != lHTTP {
		return true, refuseGeneric(reasonPathShape, fieldName)
	}
	if rHTTP && lHTTP {
		// Run proven dynamicval URL matching (AWS SigV4, GCS V4, Azure SAS,
		// and multi-param dynamic query URLs) before structural fallback.
		if sess.tryProvenDynamicValue(fieldName, rv, lv) {
			return true, appMadeVerdict()
		}
		u1, err1 := url.Parse(rv)
		u2, err2 := url.Parse(lv)
		if err1 != nil || err2 != nil {
			return true, sess.markUnclear(fieldName, "url_parse_error")
		}
		if !strings.EqualFold(u1.Scheme, u2.Scheme) ||
			u1.Opaque != u2.Opaque ||
			u1.Fragment != u2.Fragment ||
			u1.ForceQuery != u2.ForceQuery {
			return true, refuseGeneric(reasonPathShape, fieldName)
		}
		if (u1.User == nil) != (u2.User == nil) || (u1.User != nil && u1.User.String() != u2.User.String()) {
			return true, refuseGeneric(reasonMeaningHeader, fieldName)
		}
		q1, qErr1 := url.ParseQuery(u1.RawQuery)
		q2, qErr2 := url.ParseQuery(u2.RawQuery)
		probe := sess.clone()
		if u1.Host != u2.Host {
			if u1.Hostname() != u2.Hostname() {
				if v := probe.matchDynamicValue(fieldName, u1.Hostname(), u2.Hostname()); v.isRefused() {
					return true, v
				}
			}
			if u1.Port() != u2.Port() {
				// Callback URL with random local/ephemeral port -> Unclear (never refuse).
				probe.markUnclear(fieldName, "url_port_unclear")
			}
		}
		rEscPath, lEscPath := u1.EscapedPath(), u2.EscapedPath()
		if rEscPath != lEscPath {
			if v := matchSlashPathSegments(probe, fieldName, rEscPath, lEscPath); v.isRefused() {
				return true, v
			}
		}
		if u1.RawQuery != u2.RawQuery {
			if qErr1 != nil || qErr2 != nil {
				uv := probe.markUnclear(fieldName, "query_parse_error")
				sess.adopt(probe)
				return true, uv
			}
			if isPresignedURLQuery(q1) || isPresignedURLQuery(q2) {
				if len(q1) != len(q2) {
					return true, refuseGeneric(reasonKeyMismatch, fieldName)
				}
				keys := make([]string, 0, len(q1))
				for k := range q1 {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					rvList := q1[k]
					lvList, exists := q2[k]
					if !exists {
						return true, refuseGeneric(reasonKeyMismatch, k)
					}
					if len(rvList) != len(lvList) {
						return true, refuseGeneric(reasonItemCount, k)
					}
					for i := range rvList {
						if rvList[i] == lvList[i] {
							continue
						}
						if isRotatingPresignedQueryKey(k) {
							if v := probe.matchDynamicValue(k, rvList[i], lvList[i]); v.isRefused() {
								return true, v
							}
						} else {
							if v := matchTokenOrSegmented(probe, k, rvList[i], lvList[i]); v.isRefused() {
								return true, v
							}
						}
					}
				}
				sess.adopt(probe)
				if probe.anyUnclear {
					return true, unclearVerdict(probe.unclearField)
				}
				return true, appMadeVerdict()
			}
			if v := matchParsedQueryValues(probe, q1, q2); v.isRefused() {
				return true, v
			}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return true, unclearVerdict(probe.unclearField)
		}
		return true, appMadeVerdict()
	}

	// Relative slash-prefixed path or path?query (including single-segment
	// paths like AMQP vhost "/prod" vs "/staging" and multi-segment paths like
	// "/tenants/<uuid1>/jobs/<uuid2>?attempt=1"). Skip bare standard base64
	// binary blobs (such as JPEG "/9j/...") so they reach VerdictUnclear.
	if len(rv) > 1 && len(lv) > 1 && strings.HasPrefix(rv, "/") && strings.HasPrefix(lv, "/") &&
		!strings.ContainsAny(rv, " \t\r\n") && !strings.ContainsAny(lv, " \t\r\n") {
		if isBareStandardBase64Binary(rv) && isBareStandardBase64Binary(lv) {
			return false, genericMatchVerdict{}
		}
		rPath, rQuery, rHasQ := strings.Cut(rv, "?")
		lPath, lQuery, lHasQ := strings.Cut(lv, "?")
		if rHasQ != lHasQ {
			return true, refuseGeneric(reasonPathShape, fieldName)
		}
		probe := sess.clone()
		if rPath != lPath {
			if v := matchSlashPathSegments(probe, fieldName, rPath, lPath); v.isRefused() {
				return true, v
			}
		}
		if rHasQ && rQuery != lQuery {
			q1, err1 := url.ParseQuery(rQuery)
			q2, err2 := url.ParseQuery(lQuery)
			if err1 != nil || err2 != nil {
				uv := probe.markUnclear(fieldName, "query_parse_error")
				sess.adopt(probe)
				return true, uv
			}
			if v := matchParsedQueryValues(probe, q1, q2); v.isRefused() {
				return true, v
			}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return true, unclearVerdict(probe.unclearField)
		}
		return true, appMadeVerdict()
	}

	return false, genericMatchVerdict{}
}

func isBareStandardBase64Binary(s string) bool {
	if len(s) < 32 || s[0] != '/' {
		return false
	}
	if strings.IndexByte(s, '?') >= 0 || strings.IndexByte(s, ':') >= 0 {
		return false
	}
	hasPad := strings.HasSuffix(s, "=")
	if (hasPad && len(s)%4 != 0) || len(s)%4 == 1 {
		return false
	}
	var hasUpper, hasLower, hasDigit, hasPlus bool
	slashCount := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '+':
			hasPlus = true
		case c == '/':
			slashCount++
		case c == '=':
			if i < len(s)-2 || (i == len(s)-2 && s[len(s)-1] != '=') {
				return false
			}
		default:
			return false
		}
	}
	var dec []byte
	var err error
	if hasPad || len(s)%4 == 0 {
		dec, err = base64.StdEncoding.DecodeString(s)
	} else {
		dec, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil || len(dec) < 24 {
		return false
	}
	// JPEG standard base64 always starts with "/9j/" (0xFF 0xD8 0xFF).
	if bytes.HasPrefix(dec, []byte{0xff, 0xd8, 0xff}) {
		return true
	}
	if !hasUpper || !hasLower || !hasDigit || (!hasPlus && !hasPad) {
		return false
	}
	if slashCount*10 > len(s) {
		return false
	}
	nonPrint := 0
	for _, b := range dec {
		if (b < 0x20 && b != '\t' && b != '\r' && b != '\n') || b >= 0x7f {
			nonPrint++
		}
	}
	return nonPrint*4 >= len(dec)
}

func isPathDateYearSeg(s string) bool {
	y, ok := parsePlainYearToken(s)
	return ok && y >= 1970 && y <= 2100
}

func isPathDateMonthSeg(s string) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	m := int(s[0]-'0')*10 + int(s[1]-'0')
	return m >= 1 && m <= 12
}

func isPathDateDaySeg(s string) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	d := int(s[0]-'0')*10 + int(s[1]-'0')
	return d >= 1 && d <= 31
}

func matchSlashPathSegments(sess *dynamicMatchSession, fieldName, rPath, lPath string) genericMatchVerdict {
	rSegs := strings.Split(rPath, "/")
	lSegs := strings.Split(lPath, "/")
	if len(rSegs) != len(lSegs) {
		return refuseGeneric(reasonPathShape, fieldName)
	}
	for i := 0; i < len(rSegs); i++ {
		if i+2 < len(rSegs) &&
			isPathDateYearSeg(rSegs[i]) && isPathDateMonthSeg(rSegs[i+1]) && isPathDateDaySeg(rSegs[i+2]) &&
			isPathDateYearSeg(lSegs[i]) && isPathDateMonthSeg(lSegs[i+1]) && isPathDateDaySeg(lSegs[i+2]) {
			if rSegs[i] != lSegs[i] || rSegs[i+1] != lSegs[i+1] || rSegs[i+2] != lSegs[i+2] {
				rDate := rSegs[i] + "-" + rSegs[i+1] + "-" + rSegs[i+2]
				lDate := lSegs[i] + "-" + lSegs[i+1] + "-" + lSegs[i+2]
				if v := matchCalendarDatePair(sess, fieldName, rDate, lDate); v.isRefused() {
					return v
				}
				i += 2
				continue
			}
		}
		if i+1 < len(rSegs) &&
			isPathDateYearSeg(rSegs[i]) && isPathDateMonthSeg(rSegs[i+1]) &&
			isPathDateYearSeg(lSegs[i]) && isPathDateMonthSeg(lSegs[i+1]) {
			if rSegs[i] != lSegs[i] || rSegs[i+1] != lSegs[i+1] {
				rYM := rSegs[i] + "-" + rSegs[i+1]
				lYM := lSegs[i] + "-" + lSegs[i+1]
				if !matchYearOrYearMonthSuffix(sess, fieldName, rYM, lYM) {
					return refuseGeneric(reasonDynamicVal, fieldName)
				}
				i++
				continue
			}
		}
		if rSegs[i] == lSegs[i] {
			continue
		}
		segField := fieldName
		if (segField == "" || isGenericContainerFieldName(segField) || strings.EqualFold(segField, "url") || strings.EqualFold(segField, "path")) && i > 0 {
			if hint := extractPrefixFieldHint(rSegs[i-1] + "/"); hint != "" {
				segField = hint
			}
		}
		if v := matchTokenOrSegmented(sess, segField, rSegs[i], lSegs[i]); v.isRefused() {
			return v
		}
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func matchParsedQueryValues(sess *dynamicMatchSession, q1, q2 url.Values) genericMatchVerdict {
	if len(q1) != len(q2) {
		return refuseGeneric(reasonKeyMismatch, "query")
	}
	keys := make([]string, 0, len(q1))
	for k := range q1 {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		rvList := q1[k]
		lvList, exists := q2[k]
		if !exists {
			return refuseGeneric(reasonKeyMismatch, k)
		}
		if len(rvList) != len(lvList) {
			return refuseGeneric(reasonItemCount, k)
		}
		for i := range rvList {
			if rvList[i] == lvList[i] {
				continue
			}
			if v := matchTokenOrSegmented(sess, k, rvList[i], lvList[i]); v.isRefused() {
				return v
			}
		}
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func splitDelimitedCalendarOrNumericSuffix(s string) (prefix, suf string, isCal bool, ok bool) {
	if !startsLikeNameOrPath(s) || isCanonicalUUID36(s) || containsURLOrQuerySyntax(s) {
		return "", "", false, false
	}
	if pre, cal, calOK := splitDelimitedCalendarSuffix(s); calOK {
		return pre, cal, true, true
	}
	// Trailing plain ASCII digits after a name delimiter (e.g. "tenant_17",
	// "batch_12345", "shard-3").
	end := len(s)
	start := end
	for start > 0 && s[start-1] >= '0' && s[start-1] <= '9' {
		start--
	}
	if start < end && start >= 2 && isNamePartDelim(s[start-1]) {
		return s[:start], s[start:], false, true
	}
	return "", "", false, false
}

// matchDelimitedNameDateOrMinuteSuffixStatus handles app-made date,
// year-month, year, or minute suffixes in underscored, hyphenated, or dotted
// names (e.g. "events_20261223", "events_2026_11" -> "events_2026_12",
// "events_2026" -> "events_2027", "rl_user1_29967240"). It refuses ONLY when
// dynamicval itself classifies the differing name prefixes as VerdictDifferent;
// all other non-matches return (false, false) so dynamicval remains the sole
// value refusal judge.
func matchDelimitedNameDateOrMinuteSuffixStatus(sess *dynamicMatchSession, fieldName, rv, lv string) (matched, refused bool) {
	if !startsLikeNameOrPath(rv) || !startsLikeNameOrPath(lv) {
		return false, false
	}
	if isCanonicalUUID36(rv) || isCanonicalUUID36(lv) {
		return false, false
	}
	if containsURLOrQuerySyntax(rv) || containsURLOrQuerySyntax(lv) {
		return false, false
	}
	if rPre, rSuf, rCal, rok := splitDelimitedCalendarOrNumericSuffix(rv); rok {
		if lPre, lSuf, lCal, lok := splitDelimitedCalendarOrNumericSuffix(lv); lok {
			if rPre != lPre {
				rBase, lBase := rPre[:len(rPre)-1], lPre[:len(lPre)-1]
				if rBase == lBase {
					return false, false
				}
				preVerdict, _, _ := dynamicval.MatchFieldValueVerdict(fieldName, rBase, lBase, sess.opts)
				if preVerdict == dynamicval.VerdictDifferent {
					return false, true
				}
				if preVerdict == dynamicval.VerdictAppMinted && rPre[len(rPre)-1] == lPre[len(lPre)-1] && (rCal || lCal) {
					probe := sess.clone()
					if !probe.tryProvenDynamicValue(fieldName, rBase, lBase) {
						return false, false
					}
					if rSuf == lSuf {
						sess.adopt(probe)
						return true, false
					}
					if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
						if !matchCalendarDatePair(probe, fieldName, rSuf, lSuf).isRefused() {
							sess.adopt(probe)
							return true, false
						}
						return false, false
					}
					if matchYearOrYearMonthSuffix(probe, fieldName, rSuf, lSuf) {
						sess.adopt(probe)
						return true, false
					}
					return false, false
				}
				return false, false
			}
			if rCal || lCal {
				if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
					if !matchCalendarDatePair(sess, fieldName, rSuf, lSuf).isRefused() {
						return true, false
					}
					return false, false
				}
				if matchYearOrYearMonthSuffix(sess, fieldName, rSuf, lSuf) {
					return true, false
				}
				return false, false
			}
		}
	}
	minLen := len(rv)
	if len(lv) < minLen {
		minLen = len(lv)
	}
	cp := 0
	for cp < minLen && rv[cp] == lv[cp] {
		cp++
	}
	for i := cp; i >= 1; i-- {
		if !isNamePartDelim(rv[i-1]) {
			continue
		}
		rSuf, lSuf := rv[i:], lv[i:]
		if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
			if !matchCalendarDatePair(sess, fieldName, rSuf, lSuf).isRefused() {
				return true, false
			}
		}
		if matchYearOrYearMonthSuffix(sess, fieldName, rSuf, lSuf) {
			return true, false
		}
		if matchRoundedMinuteBucket(sess, fieldName, rSuf, lSuf) {
			return true, false
		}
	}
	return false, false
}

func isAllASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseYearMonthToken(s string) (year, month int, sep byte, ok bool) {
	switch len(s) {
	case 6:
		for i := 0; i < 6; i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0, 0, 0, false
			}
		}
		y, _ := strconv.Atoi(s[:4])
		m, _ := strconv.Atoi(s[4:6])
		if y < 1970 || y > 2100 || m < 1 || m > 12 {
			return 0, 0, 0, false
		}
		return y, m, 0, true
	case 7:
		if s[4] != '_' && s[4] != '-' && s[4] != '.' {
			return 0, 0, 0, false
		}
		for _, idx := range []int{0, 1, 2, 3, 5, 6} {
			if s[idx] < '0' || s[idx] > '9' {
				return 0, 0, 0, false
			}
		}
		y, _ := strconv.Atoi(s[:4])
		m, _ := strconv.Atoi(s[5:7])
		if y < 1970 || y > 2100 || m < 1 || m > 12 {
			return 0, 0, 0, false
		}
		return y, m, s[4], true
	default:
		return 0, 0, 0, false
	}
}

func parsePlainYearToken(s string) (int, bool) {
	if len(s) != 4 {
		return 0, false
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	y, _ := strconv.Atoi(s)
	if y < 1970 || y > 2100 {
		return 0, false
	}
	return y, true
}

func matchesClockYearMonth(t time.Time, year, month int) bool {
	u := t.UTC()
	if u.Year() == year && int(u.Month()) == month {
		return true
	}
	l := t.In(time.Local)
	return l.Year() == year && int(l.Month()) == month
}

func matchesClockYear(t time.Time, year int) bool {
	return t.UTC().Year() == year || t.In(time.Local).Year() == year
}

func parseCalendarDateToken(s string) (time.Time, byte, bool) {
	switch len(s) {
	case 8:
		if !isAllASCIIDigits(s) || s[0] != '2' || s[1] != '0' {
			return time.Time{}, 0, false
		}
		t, err := time.Parse("20060102", s)
		if err != nil {
			return time.Time{}, 0, false
		}
		return t, 0, true
	case 10:
		if (s[4] == '-' && s[7] == '-') || (s[4] == '.' && s[7] == '.') {
			sep := s[4]
			iso := s
			if sep == '.' {
				iso = s[:4] + "-" + s[5:7] + "-" + s[8:10]
			}
			t, err := time.Parse("2006-01-02", iso)
			if err != nil {
				return time.Time{}, 0, false
			}
			return t, sep, true
		}
	}
	return time.Time{}, 0, false
}

func isCalendarDateToken(s string) bool {
	_, _, ok := parseCalendarDateToken(s)
	return ok
}

func matchCalendarDatePair(sess *dynamicMatchSession, fieldName, rDateStr, lDateStr string) genericMatchVerdict {
	rt, rSep, rok := parseCalendarDateToken(rDateStr)
	lt, lSep, lok := parseCalendarDateToken(lDateStr)
	if !rok || !lok || rSep != lSep {
		return refuseGeneric(reasonDynamicVal, fieldName)
	}
	return sess.matchDynamicValue(fieldName, rt.Format("2006-01-02"), lt.Format("2006-01-02"))
}

func formatYearMonthISO(y, m int) string {
	var buf [7]byte
	buf[0] = byte('0' + (y/1000)%10)
	buf[1] = byte('0' + (y/100)%10)
	buf[2] = byte('0' + (y/10)%10)
	buf[3] = byte('0' + y%10)
	buf[4] = '-'
	buf[5] = byte('0' + (m/10)%10)
	buf[6] = byte('0' + m%10)
	return string(buf[:])
}

func matchYearOrYearMonthSuffix(sess *dynamicMatchSession, fieldName, rSuf, lSuf string) bool {
	if rSuf == lSuf {
		return false
	}
	ry, rm, rSep, rYM := parseYearMonthToken(rSuf)
	ly, lm, lSep, lYM := parseYearMonthToken(lSuf)
	if rYM && lYM && rSep == lSep {
		now := sess.opts.Now
		if now.IsZero() {
			now = time.Now()
		}
		if !sess.opts.IndexIncomplete && !sess.opts.RecordedAt.IsZero() &&
			(sess.opts.IsKnownValue == nil || (!sess.opts.IsKnownValue(rSuf) && !sess.opts.IsKnownValue(lSuf))) &&
			(sess.opts.WasAnsweredBefore == nil || !sess.opts.WasAnsweredBefore(rSuf, sess.opts.RecordedAt)) &&
			matchesClockYearMonth(sess.opts.RecordedAt, ry, rm) && matchesClockYearMonth(now, ly, lm) {
			sess.usedDyn = true
			sess.dynCount++
			return true
		}
		return !sess.matchDynamicValue(fieldName, formatYearMonthISO(ry, rm), formatYearMonthISO(ly, lm)).isRefused()
	}
	rYear, rYOK := parsePlainYearToken(rSuf)
	lYear, lYOK := parsePlainYearToken(lSuf)
	if rYOK && lYOK {
		now := sess.opts.Now
		if now.IsZero() {
			now = time.Now()
		}
		if !sess.opts.IndexIncomplete && !sess.opts.RecordedAt.IsZero() &&
			(sess.opts.IsKnownValue == nil || (!sess.opts.IsKnownValue(rSuf) && !sess.opts.IsKnownValue(lSuf))) &&
			(sess.opts.WasAnsweredBefore == nil || !sess.opts.WasAnsweredBefore(rSuf, sess.opts.RecordedAt)) &&
			matchesClockYear(sess.opts.RecordedAt, rYear) && matchesClockYear(now, lYear) {
			sess.usedDyn = true
			sess.dynCount++
			return true
		}
	}
	return false
}

// matchBinaryObjectWithPrefix handles binary payloads that share a recognizable
// binary container magic (PDF, ZIP, PNG, JPEG, GZIP). If their framing prefix
// before the magic is equal, the differing object body is verdictUnclear; if
// their framing prefix differs (e.g. "UPLOAD report.pdf\n" vs "UPLOAD other.pdf\n"),
// the framing prefix is judged structurally so a changed filename/command refuses.
func matchBinaryObjectWithPrefix(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if len(recRaw) == 0 || len(liveRaw) == 0 {
		return false, genericMatchVerdict{}
	}
	for _, spec := range genericBinaryObjectSpecs {
		ri := bytes.Index(recRaw, spec.magic)
		if ri < 0 {
			continue
		}
		li := bytes.Index(liveRaw, spec.magic)
		if li < 0 {
			continue
		}
		if len(recRaw)-ri < spec.minBody || len(liveRaw)-li < spec.minBody {
			continue
		}
		if spec.isPDF {
			if (ri > 0 && recRaw[ri-1] != '\n') || (li > 0 && liveRaw[li-1] != '\n') {
				continue
			}
			if (isUTF8TextPayload(recRaw) && !bytes.HasSuffix(bytes.TrimSpace(recRaw), []byte("%%EOF"))) ||
				(isUTF8TextPayload(liveRaw) && !bytes.HasSuffix(bytes.TrimSpace(liveRaw), []byte("%%EOF"))) {
				continue
			}
		}
		if (ri == 0) != (li == 0) {
			return true, refuseGeneric(reasonCommand, "binary_prefix")
		}
		rPre, lPre := recRaw[:ri], liveRaw[:li]
		if bytes.Equal(rPre, lPre) {
			return true, sess.markUnclear("binary_body", "binary_object_diff")
		}
		if utf8.Valid(rPre) && utf8.Valid(lPre) {
			rPrep := prepareGenericPayload(rPre, false)
			lPrep := prepareGenericPayload(lPre, false)
			if v := matchStructuredLinesPrepared(sess, rPrep.getLines(), lPrep.getLines()); v.isRefused() {
				return true, v
			}
			return true, sess.markUnclear("binary_body", "binary_object_diff")
		}
		return true, sess.markUnclear("binary_prefix", "binary_prefix_diff")
	}
	return false, genericMatchVerdict{}
}

type genericBinaryObjectSpec struct {
	magic   []byte
	minBody int
	isPDF   bool
}

var genericBinaryObjectSpecs = []genericBinaryObjectSpec{
	{magic: []byte("%PDF-"), minBody: 12, isPDF: true},
	{magic: []byte("PK\x03\x04"), minBody: 22},
	{magic: []byte("\x89PNG\r\n\x1a\n"), minBody: 24},
	{magic: []byte("\xff\xd8\xff"), minBody: 16},
	{magic: []byte("\x1f\x8b\x08"), minBody: 18},
}

// matchBinaryObjectPayload reports whether recRaw and liveRaw carry the same
// recognizable binary object container (PDF, ZIP, PNG, JPEG, GZIP) either from
// byte 0 or immediately after an identical framing prefix. Differing bytes
// inside the object body are treated as VerdictUnclear (served in recorded
// order with one Info notice per set), while differing framing prefixes,
// trailing text metadata, mismatched container formats, and short opaque binary
// RPC frames stay refused.
func matchBinaryObjectPayload(recRaw, liveRaw []byte, bothUTF8 bool) bool {
	if len(recRaw) == 0 || len(liveRaw) == 0 {
		return false
	}
	for _, spec := range genericBinaryObjectSpecs {
		if bothUTF8 && !spec.isPDF {
			continue
		}
		ri := bytes.Index(recRaw, spec.magic)
		if ri < 0 {
			continue
		}
		li := bytes.Index(liveRaw, spec.magic)
		if li != ri {
			continue
		}
		if len(recRaw)-ri < spec.minBody || len(liveRaw)-li < spec.minBody {
			continue
		}
		if bothUTF8 {
			if ri > 0 && recRaw[ri-1] != '\n' {
				continue
			}
			if !bytes.HasSuffix(bytes.TrimSpace(recRaw), []byte("%%EOF")) ||
				!bytes.HasSuffix(bytes.TrimSpace(liveRaw), []byte("%%EOF")) {
				continue
			}
		}
		if bytes.Equal(recRaw[:ri], liveRaw[:li]) {
			return true
		}
	}
	return false
}

func decodeGenericPayloadPiece(p models.Payload, limit int) ([]byte, bool) {
	if len(p.Message) != 1 {
		return nil, false
	}
	msg := p.Message[0]
	switch msg.Type {
	case models.String:
		if len(msg.Data) > limit {
			return nil, false
		}
		return []byte(msg.Data), true
	case binaryPayload:
		if exceedsBase64DecodedLimit(msg.Data, limit) {
			return nil, false
		}
		dec, err := util.DecodeBase64(msg.Data)
		if err != nil || len(dec) > limit {
			return nil, false
		}
		return dec, true
	default:
		return nil, false
	}
}

// stripMaskedPiecesForDynamicVal validates every obfuscator-masked piece in
// mock.Spec.GenericRequests (by byte length and text character-class/separator
// shape) and returns the remaining unmasked recorded and live bytes so a
// recording combining a masked secret with an app-made or UNCLEAR field is
// judged on its unmasked content instead of refused outright.
func stripMaskedPiecesForDynamicVal(mock *models.Mock, reqBuffs [][]byte, liveBytes []byte) (recUnmasked, liveUnmasked []byte, hasWholeMasked, ok bool) {
	if mock == nil || len(mock.Noise) == 0 || len(mock.Spec.GenericRequests) == 0 {
		return nil, nil, false, false
	}
	nc := util.NewNoiseChecker(mock.Noise)
	recs := mock.Spec.GenericRequests
	noisy := make([]bool, len(recs))
	noisyCount := 0
	for i, p := range recs {
		if len(p.Message) != 1 {
			return nil, nil, false, false
		}
		if nc.IsNoisy(p.Message[0].Data) {
			noisy[i] = true
			noisyCount++
		}
	}
	if noisyCount == 0 {
		return nil, nil, false, false
	}
	if noisyCount == len(recs) {
		return nil, nil, true, false
	}

	if len(reqBuffs) == len(recs) {
		alignedOK := true
		skippedMasked := false
		var recOut, liveOut []byte
		for i, p := range recs {
			if noisy[i] {
				if !maskedPieceChunksMatch(p, [][]byte{reqBuffs[i]}) {
					alignedOK = false
					break
				}
				skippedMasked = true
				continue
			}
			b, decOK := decodeGenericPayloadPiece(p, maxGenericDynamicValBytes-len(recOut))
			if !decOK {
				alignedOK = false
				break
			}
			if skippedMasked && len(recOut) > 0 {
				// Preserve a line boundary across an excised masked piece so
				// non-adjacent text pieces (e.g. "HELLO v1" + "GET balance")
				// are never glued into one synthetic token ("v1GET").
				recOut = append(recOut, '\n')
				liveOut = append(liveOut, '\n')
			}
			skippedMasked = false
			recOut = append(recOut, b...)
			liveOut = append(liveOut, reqBuffs[i]...)
		}
		if alignedOK && len(recOut) > 0 && len(liveOut) > 0 {
			return recOut, liveOut, true, true
		}
	}

	lead := 0
	for lead < len(recs) && noisy[lead] {
		lead++
	}
	trail := len(recs)
	for trail > lead && noisy[trail-1] {
		trail--
	}
	for i := lead; i < trail; i++ {
		if noisy[i] {
			return nil, nil, true, false
		}
	}
	var recOut []byte
	for i := lead; i < trail; i++ {
		b, decOK := decodeGenericPayloadPiece(recs[i], maxGenericDynamicValBytes-len(recOut))
		if !decOK {
			return nil, nil, true, false
		}
		recOut = append(recOut, b...)
	}
	if len(recOut) == 0 {
		return nil, nil, true, false
	}
	// Never slice a valid JSON document in half as a coalesced non-JSON
	// prefix/suffix masked exchange (e.g. "GET /zk/tag " + masked tail must
	// not strip the last N bytes of an unrelated JSON payload).
	if recOut[0] != '{' && recOut[0] != '[' {
		trimLive := bytes.TrimSpace(liveBytes)
		if looksLikeJSONContainer(trimLive) && json.Valid(trimLive) {
			return nil, nil, true, false
		}
	}
	lo, hi := 0, len(liveBytes)
	fixedOK := true
	for i := 0; i < lead; i++ {
		n := recordedPieceLen(recs[i])
		if n < 0 || lo+n > hi || !maskedPieceChunksMatch(recs[i], [][]byte{liveBytes[lo : lo+n]}) {
			fixedOK = false
			break
		}
		lo += n
	}
	if fixedOK {
		for i := len(recs) - 1; i >= trail; i-- {
			n := recordedPieceLen(recs[i])
			if n < 0 || hi-n < lo || !maskedPieceChunksMatch(recs[i], [][]byte{liveBytes[hi-n : hi]}) {
				fixedOK = false
				break
			}
			hi -= n
		}
	}
	if fixedOK && lo < hi {
		trimRec := bytes.TrimSpace(recOut)
		if looksLikeJSONContainer(trimRec) && json.Valid(trimRec) {
			if !json.Valid(bytes.TrimSpace(liveBytes[lo:hi])) {
				fixedOK = false
			}
		}
		if fixedOK && trail < len(recs) {
			if lastCh := recOut[len(recOut)-1]; lastCh == ' ' || lastCh == '\t' || lastCh == '\n' {
				if liveBytes[hi-1] != lastCh {
					fixedOK = false
				}
			}
		}
		if fixedOK && lead > 0 {
			if firstCh := recOut[0]; firstCh == ' ' || firstCh == '\t' || firstCh == '\n' {
				if liveBytes[lo] != firstCh {
					fixedOK = false
				}
			}
		}
	}
	if fixedOK && lo < hi {
		return recOut, liveBytes[lo:hi], true, true
	}
	// Variable-length coalesced leading masked piece before a JSON/object
	// payload (e.g. shorter or longer masked key/login prepended to JSON body).
	if lead == 1 && trail == len(recs) && (recOut[0] == '{' || recOut[0] == '[') {
		if splitIdx := bytes.IndexByte(liveBytes, recOut[0]); splitIdx > 0 &&
			maskedPieceChunksMatch(recs[0], [][]byte{liveBytes[:splitIdx]}) {
			return recOut, liveBytes[splitIdx:], true, true
		}
	}
	// Variable-length coalesced trailing masked piece after a dynamic unmasked
	// prefix (e.g. JSON body or whitespace-delimited command followed by a
	// shorter or longer masked key/token).
	if lead == 0 && trail == len(recs)-1 {
		lastRec := recs[len(recs)-1]
		if (recOut[0] == '{' && recOut[len(recOut)-1] == '}') || (recOut[0] == '[' && recOut[len(recOut)-1] == ']') {
			if closeIdx := bytes.LastIndexByte(liveBytes, recOut[len(recOut)-1]); closeIdx >= 0 && closeIdx+1 < len(liveBytes) &&
				json.Valid(bytes.TrimSpace(liveBytes[:closeIdx+1])) &&
				maskedPieceChunksMatch(lastRec, [][]byte{liveBytes[closeIdx+1:]}) {
				return recOut, liveBytes[:closeIdx+1], true, true
			}
		} else if len(lastRec.Message) == 1 && lastRec.Message[0].Type == models.String && !hasASCIIWhitespace(lastRec.Message[0].Data) {
			if lastCh := recOut[len(recOut)-1]; lastCh == ' ' || lastCh == '\t' || lastCh == '\n' {
				if splitIdx := bytes.LastIndexByte(liveBytes, lastCh); splitIdx >= 0 && splitIdx+1 < len(liveBytes) &&
					maskedPieceChunksMatch(lastRec, [][]byte{liveBytes[splitIdx+1:]}) {
					return recOut, liveBytes[:splitIdx+1], true, true
				}
			}
		}
	}
	return nil, nil, true, false
}

func isNamePartDelim(b byte) bool {
	switch b {
	case '_', '-', '.', ':', '/':
		return true
	}
	return false
}

func isISOTimestampPrefix(s string) bool {
	return len(s) >= 19 && (s[10] == 'T' || s[10] == ' ') && isCompactOrISODate(s[:10])
}

func isStrictISOTimestamp(s string) bool {
	if !isISOTimestampPrefix(s) {
		return false
	}
	if s[13] != ':' || s[16] != ':' {
		return false
	}
	for _, idx := range []int{11, 12, 14, 15, 17, 18} {
		if s[idx] < '0' || s[idx] > '9' {
			return false
		}
	}
	pos := 19
	if pos < len(s) && s[pos] == '.' {
		pos++
		fracStart := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == fracStart || pos-fracStart > 9 {
			return false
		}
	}
	if pos == len(s) {
		return true
	}
	switch s[pos] {
	case 'Z', 'z':
		return pos+1 == len(s)
	case '+', '-':
		rest := s[pos+1:]
		switch len(rest) {
		case 2, 4:
			return isAllASCIIDigits(rest)
		case 5:
			return rest[2] == ':' && isAllASCIIDigits(rest[:2]) && isAllASCIIDigits(rest[3:])
		default:
			return false
		}
	default:
		return false
	}
}

func splitColonISOTimestamp(s string) (prefix, ts string, ok bool) {
	for i := 1; i+20 <= len(s); i++ {
		if s[i] == ':' && isStrictISOTimestamp(s[i+1:]) {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

// hasOwnDynamicValMatch reports whether any of the open test's own Generic
// recordings (spent or unspent) matches reqBuffs via dynamicval rules, so
// OwnRepeatRead hides the startup pool for repeated dynamic-ID calls and
// prevents an extra call from stealing a startup recording.
func hasOwnDynamicValMatch(ctx context.Context, db integrations.MockMemDb, reqBuffs [][]byte) bool {
	if db == nil || len(reqBuffs) == 0 || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	ol, ok := db.(integrations.OwnedLister)
	if !ok {
		return false
	}
	_, owned, ok := ol.OwnedRecordings()
	if !ok || len(owned) == 0 {
		return false
	}
	var ownGeneric []*models.Mock
	for _, m := range owned {
		if m != nil && m.Kind == models.GENERIC && len(m.Spec.GenericRequests) > 0 {
			ownGeneric = append(ownGeneric, m)
		}
	}
	if len(ownGeneric) == 0 {
		return false
	}
	baseOpts := integrations.DynamicValOptions(db, time.Time{})
	out := findDynamicValMatchOutcomeInternal(ctx, ownGeneric, reqBuffs, db, baseOpts, zap.NewNop(), false, true)
	return out.index >= 0
}

func isSegmentDelim(b byte) bool {
	switch b {
	case ':', '/', '=', '|', ';', ',', '?', '&':
		return true
	}
	return false
}

func splitSharedDelimitedCore(a, b string) (prefix, aMid, bMid, suffix string, ok bool) {
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	// Find longest common prefix ending at a delimiter.
	p := 0
	for p < minLen && a[p] == b[p] {
		p++
	}
	for p > 0 && !isSegmentDelim(a[p-1]) {
		p--
	}
	// Find longest common suffix starting at a delimiter.
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	for s > 0 && !isSegmentDelim(a[len(a)-s]) {
		s--
	}
	if p == 0 && s == 0 {
		return "", "", "", "", false
	}
	aMid = a[p : len(a)-s]
	bMid = b[p : len(b)-s]
	if aMid == "" || bMid == "" {
		return "", "", "", "", false
	}
	// Reject if the differing core itself spans multiple delimiter-separated
	// fields (except RFC3339/ISO timestamps containing ':' or tokens containing '=').
	if strings.IndexByte(aMid, '/') >= 0 || strings.IndexByte(bMid, '/') >= 0 ||
		strings.IndexByte(aMid, '|') >= 0 || strings.IndexByte(bMid, '|') >= 0 ||
		strings.IndexByte(aMid, '&') >= 0 || strings.IndexByte(bMid, '&') >= 0 {
		return "", "", "", "", false
	}
	if (strings.IndexByte(aMid, ':') >= 0 || strings.IndexByte(bMid, ':') >= 0) &&
		(!isISOTimestampPrefix(aMid) || !isISOTimestampPrefix(bMid)) {
		return "", "", "", "", false
	}
	return a[:p], aMid, bMid, a[len(a)-s:], true
}

func extractPrefixFieldHint(prefix string) string {
	trimmed := strings.TrimRight(prefix, ":/=|;,?& ")
	if trimmed == "" {
		return ""
	}
	lastDelim := strings.LastIndexAny(trimmed, ":/=|;,?& ")
	if lastDelim >= 0 {
		trimmed = trimmed[lastDelim+1:]
	}
	switch strings.ToLower(trimmed) {
	case "sess", "session", "sessions":
		return "session_id"
	case "expirations":
		return "expiration"
	}
	return trimmed
}

func hasRedactedRequestNoise(mock *models.Mock) bool {
	if mock == nil || len(mock.Noise) == 0 {
		return false
	}
	nc := util.NewNoiseChecker(mock.Noise)
	if nc == nil {
		return false
	}
	for _, p := range mock.Spec.GenericRequests {
		for _, msg := range p.Message {
			if nc.IsNoisy(msg.Data) || nc.IsNoisyWithin(msg.Data) {
				return true
			}
		}
	}
	return false
}
