package generic

import (
	"bytes"
	"context"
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

func prepareGenericPayload(raw []byte, countLive bool) *preparedGenericPayload {
	p := &preparedGenericPayload{
		raw:         raw,
		isUTF8:      utf8.Valid(raw),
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

type genericDynamicScopeBindings struct {
	bound             map[string]string
	revBound          map[string]string
	noticed           bool
	unclearNoticed    bool
	incompleteNoticed bool
}

type genericDynamicEchoState struct {
	mu                   sync.Mutex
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
	recPrep             *preparedGenericPayload
	recordedAt          time.Time
	bindings            []genericDynamicBinding
	usedDyn             bool
	usedExistingBinding bool
	usedArrayReorder    bool
	isJSON              bool
	anyUnclear          bool
	unclearField        string
	unclearReason       string
}

func pickBestGenericDynamicFit(fits []genericDynamicFit) genericDynamicFit {
	for _, f := range fits {
		if f.usedExistingBinding {
			return f
		}
	}
	return fits[0]
}

// findDynamicValMatchOutcomeWithOpts searches tcsMocks under exact matching for
// a matching recording (or recorded-order look-alike recordings differing only
// in app-minted, unclear, or reordered places) using baseOpts built ONCE at
// call arrival and decoding liveBytes at most ONCE.
func findDynamicValMatchOutcomeWithOpts(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternal(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, true)
}

func findDynamicValMatchOutcomeInternal(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, useEcho bool) genericDynamicMatchOutcome {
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
	if total > maxGenericDynamicValBytes {
		// Payloads over the inspection limit must NOT be blindly excused as
		// UNCLEAR (byte-equal oversized payloads already matched in the exact
		// pass before dynamicval; differing oversized payloads fail closed so
		// changed business values above the limit are never silently served).
		return none
	}
	liveBytes := joinChunksBounded(reqBuffs, total)

	if useEcho && (baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0) {
		noteGenericDynamicIndexIncomplete(logger, db, baseOpts)
	}
	livePrep := prepareGenericPayload(liveBytes, true)

	matchEcho, matchHasScope := echo, hasScope
	if !useEcho {
		matchEcho, matchHasScope = nil, false
	}
	scopeHasBindings := useEcho && matchEcho.hasBindings(scopeKey, matchHasScope)

	var orderedAppFits []genericDynamicFit
	var reorderedAppFits []genericDynamicFit
	var unclearFits []genericDynamicFit
	totalWork := 0

	for idx, mock := range tcsMocks {
		if ctx != nil && ctx.Err() != nil {
			return none
		}
		if totalWork > maxGenericDynamicTotalNodes {
			break
		}
		if mock == nil || len(mock.Spec.GenericRequests) == 0 {
			continue
		}
		var recPrep *preparedGenericPayload
		candLivePrep := livePrep
		var candNoise *util.NoiseChecker
		usedMasked := false
		if hasRedactedRequestNoise(mock) {
			if recUnmasked, liveUnmasked, hasWholeMasked, ok := stripMaskedPiecesForDynamicVal(mock, reqBuffs, liveBytes); ok {
				recPrep = prepareGenericPayload(recUnmasked, false)
				candLivePrep = prepareGenericPayload(liveUnmasked, true)
				candNoise = util.NewNoiseChecker(mock.Noise)
				usedMasked = true
			} else if hasWholeMasked {
				continue
			} else {
				recPrep = echo.getOrPrepareCandidate(mock, echoEpoch)
				if recPrep == nil || livePrep == nil || !recPrep.isUTF8 || !livePrep.isUTF8 {
					continue
				}
				candNoise = util.NewNoiseChecker(mock.Noise)
				usedMasked = true
			}
		} else {
			recPrep = echo.getOrPrepareCandidate(mock, echoEpoch)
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
			recPrep:             recPrep,
			recordedAt:          mock.Spec.ReqTimestampMock,
			bindings:            res.bindings,
			usedDyn:             res.usedDyn,
			usedExistingBinding: res.usedExistingBinding,
			usedArrayReorder:    res.usedArrayReorder,
			isJSON:              res.isJSON,
			anyUnclear:          anyUnclear,
			unclearField:        unclearField,
			unclearReason:       unclearReason,
		}
		if anyUnclear {
			unclearFits = append(unclearFits, fit)
		} else if res.usedArrayReorder {
			reorderedAppFits = append(reorderedAppFits, fit)
		} else {
			orderedAppFits = append(orderedAppFits, fit)
		}
		if !useEcho {
			break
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
	if len(pickAppFits) > 1 {
		// List rule & look-alike rule: multiple unused recordings matching the
		// live call only via exact bytes, reordered lists/keys, or proven
		// app-made values are served in recorded order (with any already-bound
		// test pair winning over recorded order) and one notice per set --
		// without pairwise comparison between recordings.
		f := pickBestGenericDynamicFit(pickAppFits)
		return genericDynamicMatchOutcome{
			index:     f.idx,
			bindings:  f.bindings,
			echoEpoch: echoEpoch,
			scopeKey:  scopeKey,
			hasScope:  hasScope,
			lookAlike: true,
		}
	}
	if len(unclearFits) >= 1 {
		// Look-alike rule: one or more unused recordings differing only at
		// app-made, unclear, or reordered places are served in recorded order
		// (with any already-bound pair winning over recorded order) and one
		// Info notice per set.
		f := pickBestGenericDynamicFit(unclearFits)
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
	bindings            []genericDynamicBinding
	usedDyn             bool
	usedExistingBinding bool
	usedArrayReorder    bool
	isJSON              bool
	anyUnclear          bool
	unclearField        string
	unclearReason       string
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
	dynCount             int
	anyUnclear           bool
	unclearCount         int
	usedArrayReorder     bool
	allowUnorderedArrays bool
	unclearField         string
	unclearReason        string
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
		dynCount:             s.dynCount,
		anyUnclear:           s.anyUnclear,
		unclearCount:         s.unclearCount,
		usedArrayReorder:     s.usedArrayReorder,
		allowUnorderedArrays: s.allowUnorderedArrays,
		unclearField:         s.unclearField,
		unclearReason:        s.unclearReason,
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
	s.dynCount = other.dynCount
	s.anyUnclear = other.anyUnclear
	s.unclearCount = other.unclearCount
	s.usedArrayReorder = other.usedArrayReorder
	s.unclearField = other.unclearField
	s.unclearReason = other.unclearReason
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

func (s *dynamicMatchSession) checkExistingBinding(recVal, liveVal string) (decided bool, ok bool) {
	if prev, exists := s.local[recVal]; exists {
		if prev == liveVal {
			s.usedDyn = true
			s.dynCount++
			return true, true
		}
		return true, false
	}
	if prevRec, exists := s.localRev[liveVal]; exists && prevRec != recVal {
		return true, false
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
			return true, true
		}
		return true, false
	}
	if prevRec, exists := s.echo.lookupReverse(s.scopeKey, s.hasScope, liveVal); exists && prevRec != recVal {
		return true, false
	}
	return false, false
}

func (s *dynamicMatchSession) matchDynamicValue(fieldName, recVal, liveVal string) bool {
	return s.matchDynamicValueMode(fieldName, recVal, liveVal, true)
}

func (s *dynamicMatchSession) matchDynamicValueMode(fieldName, recVal, liveVal string, allowUnclear bool) bool {
	if recVal == liveVal {
		return true
	}
	if recVal == "" || liveVal == "" {
		return false
	}
	if decided, ok := s.checkExistingBinding(recVal, liveVal); decided {
		return ok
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
		return true
	case dynamicval.VerdictUnclear:
		if !allowUnclear {
			return false
		}
		// Structure rule: JSON container vs plain text refuses; JSON container
		// on both sides is compared structurally via matchJSONBytes (depth <= 2)
		// so inner dynamic values serve while changed business fields refuse.
		recIsJSON := looksLikeJSONContainerStr(recVal) && len(recVal) <= maxGenericDynamicValBytes && json.Valid([]byte(recVal))
		liveIsJSON := looksLikeJSONContainerStr(liveVal) && len(liveVal) <= maxGenericDynamicValBytes && json.Valid([]byte(liveVal))
		if recIsJSON != liveIsJSON {
			return false
		}
		if recIsJSON && s.embeddedJSONDepth < 2 {
			sub := s.clone()
			sub.embeddedJSONDepth = s.embeddedJSONDepth + 1
			if !matchJSONBytes(sub, []byte(recVal), []byte(liveVal)) {
				return false
			}
			s.adopt(sub)
			s.usedDyn = true
			s.anyUnclear = true
			if s.unclearReason == "" {
				s.unclearField = fieldName
				s.unclearReason = reason
			}
			return true
		}
		s.usedDyn = true
		s.dynCount++
		s.anyUnclear = true
		s.unclearCount++
		if s.unclearReason == "" {
			s.unclearField = fieldName
			s.unclearReason = reason
		}
		s.bindLocal(recVal, liveVal, false)
		return true
	default:
		return false
	}
}

func matchGenericDynamicPreparedWithArraysNoise(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, totalWork *int) dynamicMatchResult {
	if (ctx != nil && ctx.Err() != nil) || recPrep == nil || livePrep == nil || bytes.Equal(recPrep.raw, livePrep.raw) {
		return dynamicMatchResult{}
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
			if matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0) {
				return dynamicMatchResult{
					matched:             true,
					bindings:            sess.bindings,
					usedDyn:             sess.usedDyn,
					usedExistingBinding: sess.usedExistingBinding,
					usedArrayReorder:    sess.usedArrayReorder,
					isJSON:              true,
					anyUnclear:          sess.anyUnclear,
					unclearField:        sess.unclearField,
					unclearReason:       sess.unclearReason,
				}
			}
			return dynamicMatchResult{}
		}

		if matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines()) {
			return dynamicMatchResult{
				matched:             true,
				bindings:            sess.bindings,
				usedDyn:             sess.usedDyn,
				usedExistingBinding: sess.usedExistingBinding,
				usedArrayReorder:    sess.usedArrayReorder,
				anyUnclear:          sess.anyUnclear,
				unclearField:        sess.unclearField,
				unclearReason:       sess.unclearReason,
			}
		}
		if !recPrep.isJSON && !livePrep.isJSON && matchBinaryObjectPayload(recPrep.raw, livePrep.raw, true) {
			return dynamicMatchResult{
				matched:       true,
				usedDyn:       true,
				anyUnclear:    true,
				unclearField:  "binary_body",
				unclearReason: "binary_object_diff",
			}
		}
		// Never fall through to binary UUID matching for valid UTF-8 text:
		// ASCII '@'-'O' at byte 6 plus UTF-8 continuation bytes at byte 8
		// would otherwise mimic RFC 4122 UUID v4 version/variant bits.
		return dynamicMatchResult{}
	}

	// Binary wire frames with fixed framing around 16-byte RFC 4122 random/time
	// binary UUIDs or structured printable text/JSON runs (never VerdictUnclear
	// on arbitrary raw RPC bytes).
	binSess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
	binSess.allowUnorderedArrays = allowUnorderedArrays
	binSess.noiseChecker = noiseChecker
	defer func() {
		if totalWork != nil && binSess.budget != nil {
			*totalWork += *binSess.budget + 1
		}
	}()
	if matchBinaryUUIDSegments(binSess, recPrep.raw, livePrep.raw) {
		return dynamicMatchResult{
			matched:             true,
			bindings:            binSess.bindings,
			usedDyn:             binSess.usedDyn,
			usedExistingBinding: binSess.usedExistingBinding,
		}
	}
	if handled, matched := matchAMQP091Frames(binSess, recPrep.raw, livePrep.raw); handled {
		if !matched {
			return dynamicMatchResult{}
		}
		return dynamicMatchResult{
			matched:             true,
			bindings:            binSess.bindings,
			usedDyn:             binSess.usedDyn,
			usedExistingBinding: binSess.usedExistingBinding,
			usedArrayReorder:    binSess.usedArrayReorder,
			anyUnclear:          binSess.anyUnclear,
			unclearField:        binSess.unclearField,
			unclearReason:       binSess.unclearReason,
		}
	}
	if matchBinaryFramedTextRuns(binSess, recPrep.raw, livePrep.raw) {
		return dynamicMatchResult{
			matched:             true,
			bindings:            binSess.bindings,
			usedDyn:             binSess.usedDyn,
			usedExistingBinding: binSess.usedExistingBinding,
			usedArrayReorder:    binSess.usedArrayReorder,
			anyUnclear:          binSess.anyUnclear,
			unclearField:        binSess.unclearField,
			unclearReason:       binSess.unclearReason,
		}
	}
	if matchBinaryObjectPayload(recPrep.raw, livePrep.raw, false) {
		return dynamicMatchResult{
			matched:       true,
			usedDyn:       true,
			anyUnclear:    true,
			unclearField:  "binary_body",
			unclearReason: "binary_object_diff",
		}
	}
	return dynamicMatchResult{}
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

func parseAMQP091FieldTable(b []byte) (map[string]amqp091FieldVal, bool) {
	out := make(map[string]amqp091FieldVal)
	pos := 0
	for pos < len(b) {
		key, nextPos, ok := readAMQPShortStr(b, pos)
		if !ok || nextPos >= len(b) {
			return nil, false
		}
		if _, dup := out[key]; dup {
			return nil, false
		}
		val, valEnd, ok := readAMQP091FieldVal(b, nextPos)
		if !ok {
			return nil, false
		}
		out[key] = val
		pos = valEnd
	}
	return out, pos == len(b)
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

func matchAMQP091FieldVal(sess *dynamicMatchSession, key string, rv, lv amqp091FieldVal, depth int) bool {
	if rv.kind != lv.kind {
		return false
	}
	if bytes.Equal(rv.raw, lv.raw) {
		return true
	}
	switch rv.kind {
	case 'S':
		return matchTokenOrSegmented(sess, key, string(rv.raw), string(lv.raw))
	case 'T':
		rTS := strconv.FormatUint(binary.BigEndian.Uint64(rv.raw), 10)
		lTS := strconv.FormatUint(binary.BigEndian.Uint64(lv.raw), 10)
		return sess.matchDynamicValue(key, rTS, lTS)
	case 'l', 'L':
		rVal := binary.BigEndian.Uint64(rv.raw)
		lVal := binary.BigEndian.Uint64(lv.raw)
		if rVal > math.MaxInt64 || lVal > math.MaxInt64 {
			return false
		}
		return sess.matchDynamicValueMode(key, strconv.FormatUint(rVal, 10), strconv.FormatUint(lVal, 10), false)
	case 'F':
		return matchAMQP091FieldTable(sess, rv.raw, lv.raw, depth+1)
	case 'A':
		return matchAMQP091FieldArray(sess, key, rv.raw, lv.raw, depth+1)
	default:
		return false
	}
}

func matchAMQP091FieldArray(sess *dynamicMatchSession, key string, rArr, lArr []byte, depth int) bool {
	if bytes.Equal(rArr, lArr) {
		return true
	}
	if depth > 4 || !sess.consumeNode() {
		return false
	}
	rVals, rOK := parseAMQP091FieldArray(rArr)
	lVals, lOK := parseAMQP091FieldArray(lArr)
	if !rOK || !lOK || len(rVals) != len(lVals) {
		return false
	}
	for i := range rVals {
		if !sess.consumeNode() {
			return false
		}
		if !matchAMQP091FieldVal(sess, key, rVals[i], lVals[i], depth) {
			return false
		}
	}
	return true
}

func matchAMQP091FieldTable(sess *dynamicMatchSession, rTbl, lTbl []byte, depth int) bool {
	if bytes.Equal(rTbl, lTbl) {
		return true
	}
	if depth > 4 || !sess.consumeNode() {
		return false
	}
	rMap, rOK := parseAMQP091FieldTable(rTbl)
	lMap, lOK := parseAMQP091FieldTable(lTbl)
	if !rOK || !lOK || len(rMap) != len(lMap) {
		return false
	}
	keys := make([]string, 0, len(rMap))
	for k := range rMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !sess.consumeNode() {
			return false
		}
		rv := rMap[k]
		lv, exists := lMap[k]
		if !exists {
			return false
		}
		if !matchAMQP091FieldVal(sess, k, rv, lv, depth) {
			return false
		}
	}
	sess.usedArrayReorder = true
	return true
}

func matchAMQP091BasicProperties(sess *dynamicMatchSession, rProps, lProps []byte) bool {
	if len(rProps) < 2 || len(lProps) < 2 {
		return false
	}
	rFlags := binary.BigEndian.Uint16(rProps[:2])
	lFlags := binary.BigEndian.Uint16(lProps[:2])
	if rFlags != lFlags {
		return false
	}
	if bytes.Equal(rProps, lProps) {
		return true
	}
	// Continuation flag (bit 0) or reserved bit 1: fall back to exact bytes
	// (already known unequal above).
	if rFlags&0x0003 != 0 {
		return false
	}
	rPos, lPos := 2, 2
	matchExactShort := func() bool {
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK || rs != ls {
			return false
		}
		rPos, lPos = rNext, lNext
		return true
	}
	matchDynamicShort := func(fieldName string) bool {
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK {
			return false
		}
		rPos, lPos = rNext, lNext
		if rs == ls {
			return true
		}
		return matchTokenOrSegmented(sess, fieldName, rs, ls)
	}
	matchExactOctet := func() bool {
		if rPos >= len(rProps) || lPos >= len(lProps) || rProps[rPos] != lProps[lPos] {
			return false
		}
		rPos++
		lPos++
		return true
	}

	// AMQP 0-9-1 Basic properties in exact wire bit order (bits 15 down to 2).
	if rFlags&(1<<15) != 0 && !matchExactShort() { // content-type
		return false
	}
	if rFlags&(1<<14) != 0 && !matchExactShort() { // content-encoding
		return false
	}
	if rFlags&(1<<13) != 0 { // headers (field-table)
		rTbl, rNext, rOK := readAMQPLongBytes(rProps, rPos)
		lTbl, lNext, lOK := readAMQPLongBytes(lProps, lPos)
		if !rOK || !lOK || !matchAMQP091FieldTable(sess, rTbl, lTbl, 0) {
			return false
		}
		rPos, lPos = rNext, lNext
	}
	if rFlags&(1<<12) != 0 && !matchExactOctet() { // delivery-mode
		return false
	}
	if rFlags&(1<<11) != 0 && !matchExactOctet() { // priority
		return false
	}
	if rFlags&(1<<10) != 0 && !matchDynamicShort("correlation_id") { // correlation-id
		return false
	}
	if rFlags&(1<<9) != 0 && !matchDynamicShort("reply_to") { // reply-to
		return false
	}
	if rFlags&(1<<8) != 0 && !matchDynamicShort("expiration") { // expiration
		return false
	}
	if rFlags&(1<<7) != 0 && !matchDynamicShort("message_id") { // message-id
		return false
	}
	if rFlags&(1<<6) != 0 { // timestamp (8-byte BE uint64 epoch seconds)
		if rPos+8 > len(rProps) || lPos+8 > len(lProps) {
			return false
		}
		rTS := binary.BigEndian.Uint64(rProps[rPos : rPos+8])
		lTS := binary.BigEndian.Uint64(lProps[lPos : lPos+8])
		rPos += 8
		lPos += 8
		if rTS != lTS {
			if !sess.matchDynamicValue("timestamp", strconv.FormatUint(rTS, 10), strconv.FormatUint(lTS, 10)) {
				return false
			}
		}
	}
	if rFlags&(1<<5) != 0 && !matchExactShort() { // type
		return false
	}
	if rFlags&(1<<4) != 0 && !matchExactShort() { // user-id
		return false
	}
	if rFlags&(1<<3) != 0 && !matchExactShort() { // app-id
		return false
	}
	if rFlags&(1<<2) != 0 && !matchExactShort() { // cluster-id
		return false
	}
	return rPos == len(rProps) && lPos == len(lProps)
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

func matchAMQP091Body(sess *dynamicMatchSession, recBody, liveBody []byte) bool {
	if bytes.Equal(recBody, liveBody) {
		return true
	}
	if len(recBody) > maxGenericDynamicValBytes || len(liveBody) > maxGenericDynamicValBytes {
		return false
	}
	recPrep := prepareGenericPayload(recBody, false)
	livePrep := prepareGenericPayload(liveBody, false)
	if recPrep.isUTF8 && livePrep.isUTF8 {
		if recPrep.isJSON && livePrep.isJSON {
			return matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
		}
		if matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines()) {
			return true
		}
		if !recPrep.isJSON && !livePrep.isJSON && matchBinaryObjectPayload(recBody, liveBody, true) {
			sess.usedDyn = true
			sess.anyUnclear = true
			if sess.unclearReason == "" {
				sess.unclearField = "binary_body"
				sess.unclearReason = "binary_object_diff"
			}
			return true
		}
		return false
	}
	if matchBinaryUUIDSegments(sess, recBody, liveBody) {
		return true
	}
	if matchBinaryFramedTextRuns(sess, recBody, liveBody) {
		return true
	}
	if matchBinaryObjectPayload(recBody, liveBody, false) {
		sess.usedDyn = true
		sess.anyUnclear = true
		if sess.unclearReason == "" {
			sess.unclearField = "binary_body"
			sess.unclearReason = "binary_object_diff"
		}
		return true
	}
	return false
}

// matchAMQP091Frames parses and compares AMQP 0-9-1 wire frame sequences
// (method, content header, content body, heartbeat ending in 0xCE). Method
// frames, channel numbers, property flags, delivery-mode, priority, and static
// properties must match strictly; dynamic properties (correlation-id, reply-to,
// expiration, message-id, 8-byte binary timestamp, field-table headers) and
// variable-length content bodies are judged via dynamicval with body-size
// verified against the actual Type-3 body length on each side.
func matchAMQP091Frames(sess *dynamicMatchSession, recRaw, liveRaw []byte) (handled, matched bool) {
	recFrames, rOK := parseAMQP091Frames(recRaw)
	if !rOK {
		return false, false
	}
	liveFrames, lOK := parseAMQP091Frames(liveRaw)
	if !lOK {
		return false, false
	}
	probe := sess.clone()
	ri, li := 0, 0
	for ri < len(recFrames) && li < len(liveFrames) {
		if !probe.consumeNode() {
			return true, false
		}
		rf, lf := recFrames[ri], liveFrames[li]
		if rf.frameType != lf.frameType || rf.channel != lf.channel {
			return true, false
		}
		switch rf.frameType {
		case 1: // Method
			if len(rf.payload) < 4 || len(lf.payload) < 4 || !bytes.Equal(rf.payload, lf.payload) {
				return true, false
			}
			ri++
			li++
		case 8: // Heartbeat
			if !bytes.Equal(rf.payload, lf.payload) {
				return true, false
			}
			ri++
			li++
		case 2: // Content Header (+ following Type-3 Content Body frames)
			if len(rf.payload) < 14 || len(lf.payload) < 14 {
				return true, false
			}
			rClassID := binary.BigEndian.Uint16(rf.payload[0:2])
			lClassID := binary.BigEndian.Uint16(lf.payload[0:2])
			rWeight := binary.BigEndian.Uint16(rf.payload[2:4])
			lWeight := binary.BigEndian.Uint16(lf.payload[2:4])
			if rClassID != lClassID || rWeight != 0 || lWeight != 0 {
				return true, false
			}
			rBodySize := binary.BigEndian.Uint64(rf.payload[4:12])
			lBodySize := binary.BigEndian.Uint64(lf.payload[4:12])
			ri++
			li++
			var recBody, liveBody []byte
			recBody, ri = collectAMQP091Body(recFrames, ri, rf.channel)
			liveBody, li = collectAMQP091Body(liveFrames, li, lf.channel)
			if uint64(len(recBody)) != rBodySize || uint64(len(liveBody)) != lBodySize {
				return true, false
			}
			if rClassID == 60 {
				if !matchAMQP091BasicProperties(probe, rf.payload[12:], lf.payload[12:]) {
					return true, false
				}
			} else if !bytes.Equal(rf.payload[12:], lf.payload[12:]) {
				return true, false
			}
			if !matchAMQP091Body(probe, recBody, liveBody) {
				return true, false
			}
		case 3: // Standalone Content Body sequence
			var recBody, liveBody []byte
			recBody, ri = collectAMQP091Body(recFrames, ri, rf.channel)
			liveBody, li = collectAMQP091Body(liveFrames, li, lf.channel)
			if !matchAMQP091Body(probe, recBody, liveBody) {
				return true, false
			}
		default:
			return true, false
		}
	}
	if ri != len(recFrames) || li != len(liveFrames) {
		return true, false
	}
	if !probe.usedDyn && !probe.anyUnclear {
		probe.usedArrayReorder = true
	}
	sess.adopt(probe)
	return true, true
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

// matchBinaryFramedTextRuns matches two equal-length non-UTF-8 binary frames
// (such as AMQP/RabbitMQ publish frames ending in 0xCE) when every byte
// outside maximal printable text runs is strictly equal, all run boundaries
// match, and each differing text run (>= minGenericBinaryTextRunBytes) passes
// the structured JSON/line/token dynamic-value matcher.
func matchBinaryFramedTextRuns(sess *dynamicMatchSession, recRaw, liveRaw []byte) bool {
	if len(recRaw) != len(liveRaw) || len(recRaw) < minGenericBinaryTextRunBytes || len(recRaw) > maxGenericDynamicValBytes {
		return false
	}
	probe := sess.clone()
	n := len(recRaw)
	i := 0
	hasBinary := false
	diffRuns := 0
	for i < n {
		_, rPrint := nextPrintableTextStep(recRaw, i)
		_, lPrint := nextPrintableTextStep(liveRaw, i)
		if rPrint != lPrint {
			return false
		}
		if !rPrint {
			hasBinary = true
			if recRaw[i] != liveRaw[i] {
				return false
			}
			i++
			continue
		}
		rEnd := i
		for rEnd < n {
			step, ok := nextPrintableTextStep(recRaw, rEnd)
			if !ok {
				break
			}
			rEnd += step
		}
		lEnd := i
		for lEnd < n {
			step, ok := nextPrintableTextStep(liveRaw, lEnd)
			if !ok {
				break
			}
			lEnd += step
		}
		if rEnd != lEnd {
			return false
		}
		recRun := recRaw[i:rEnd]
		liveRun := liveRaw[i:lEnd]
		i = rEnd
		if bytes.Equal(recRun, liveRun) {
			continue
		}
		if len(recRun) < minGenericBinaryTextRunBytes {
			return false
		}
		if !matchBinaryTextRun(probe, recRun, liveRun) {
			return false
		}
		diffRuns++
	}
	if !hasBinary || diffRuns == 0 || !probe.usedDyn {
		return false
	}
	sess.adopt(probe)
	return true
}

func extractSharedFramedJSONRun(recRun, liveRun []byte) ([]byte, []byte, bool) {
	const maxFramePad = 8
	n := len(recRun)
	if n != len(liveRun) || n < 2 {
		return nil, nil, false
	}
	limit := maxFramePad
	if limit > n-2 {
		limit = n - 2
	}
	for start := 0; start <= limit; start++ {
		if recRun[start] != liveRun[start] {
			return nil, nil, false
		}
		if recRun[start] != '{' && recRun[start] != '[' {
			continue
		}
		wantClose := byte('}')
		if recRun[start] == '[' {
			wantClose = ']'
		}
		endLimit := n - 1 - maxFramePad
		if endLimit < start+1 {
			endLimit = start + 1
		}
		for i := n - 1; i >= endLimit; i-- {
			if recRun[i] != liveRun[i] {
				break
			}
			if recRun[i] != wantClose {
				continue
			}
			end := i + 1
			if start == 0 && end == n {
				continue
			}
			recSub := recRun[start:end]
			liveSub := liveRun[start:end]
			if json.Valid(recSub) && json.Valid(liveSub) {
				return recSub, liveSub, true
			}
		}
	}
	return nil, nil, false
}

func matchBinaryTextRun(sess *dynamicMatchSession, recRun, liveRun []byte) bool {
	if !sess.consumeNode() {
		return false
	}
	recPrep := prepareGenericPayload(recRun, false)
	livePrep := prepareGenericPayload(liveRun, false)
	if recPrep.isJSON && livePrep.isJSON {
		return matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
	}
	if recJSON, liveJSON, ok := extractSharedFramedJSONRun(recRun, liveRun); ok {
		rSub := prepareGenericPayload(recJSON, false)
		lSub := prepareGenericPayload(liveJSON, false)
		if rSub.isJSON && lSub.isJSON {
			return matchJSONNodes(sess, "", rSub.jsonVal, lSub.jsonVal, 0)
		}
		return false
	}
	prevUnclear := sess.anyUnclear
	if matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines()) {
		// Non-JSON text inside a binary wire frame (e.g. raw RPC with binary
		// framing prefix) requires proven VerdictAppMinted (never VerdictUnclear
		// on a 1-byte mutation like "book" -> "booK").
		return sess.anyUnclear == prevUnclear
	}
	if !bytes.ContainsAny(recRun, " \t\r\n") && !bytes.ContainsAny(liveRun, " \t\r\n") {
		if sess.matchDynamicValueMode("", string(recRun), string(liveRun), false) {
			return true
		}
	}
	if len(recRun) > 1 && recRun[0] == liveRun[0] && !isASCIIAlphaNum(recRun[0]) &&
		!bytes.ContainsAny(recRun[1:], " \t\r\n") && !bytes.ContainsAny(liveRun[1:], " \t\r\n") {
		if sess.matchDynamicValueMode("", string(recRun[1:]), string(liveRun[1:]), false) {
			return true
		}
	}
	return false
}

// matchBinaryUUIDSegments matches two equal-length binary payloads whose ONLY
// differing bytes are 1..maxGenericBinaryUUIDSlots 16-byte RFC 4122 random/time
// binary UUIDs (v1, v4, v6, v7 -- never v3/v5 deterministic) that pass
// dynamicval origin checks as VerdictAppMinted.
func matchBinaryUUIDSegments(sess *dynamicMatchSession, recBytes, liveBytes []byte) bool {
	if len(recBytes) != len(liveBytes) || len(recBytes) < 16 {
		return false
	}
	return matchBinaryUUIDAt(sess, recBytes, liveBytes, 0, 0, maxGenericBinaryUUIDSlots)
}

func matchBinaryUUIDAt(sess *dynamicMatchSession, recBytes, liveBytes []byte, pos, minStart, slotsLeft int) bool {
	n := len(recBytes)
	for pos < n && recBytes[pos] == liveBytes[pos] {
		pos++
	}
	if pos == n {
		return slotsLeft < maxGenericBinaryUUIDSlots
	}
	if slotsLeft == 0 {
		return false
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
	for w := winLo; w <= winHi; w++ {
		rSlice := recBytes[w : w+16]
		lSlice := liveBytes[w : w+16]
		if !isDynamicBinaryUUID16(rSlice) || !isDynamicBinaryUUID16(lSlice) {
			continue
		}
		probe := sess.clone()
		if !probe.matchDynamicValueMode("uuid", formatUUID16(rSlice), formatUUID16(lSlice), false) {
			continue
		}
		if matchBinaryUUIDAt(probe, recBytes, liveBytes, w+16, w+16, slotsLeft-1) {
			sess.adopt(probe)
			return true
		}
	}
	return false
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

func matchJSONBytes(sess *dynamicMatchSession, recRaw, liveRaw []byte) bool {
	recVal, ok1 := decodeJSONUseNumber(recRaw)
	liveVal, ok2 := decodeJSONUseNumber(liveRaw)
	if !ok1 || !ok2 {
		return false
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

func matchJSONNodes(sess *dynamicMatchSession, fieldName string, recVal, liveVal any, depth int) bool {
	if sess.ctx != nil && sess.ctx.Err() != nil {
		return false
	}
	if depth > maxGenericDynamicJSONDepth {
		return false
	}
	if !sess.consumeNode() {
		return false
	}

	switch rv := recVal.(type) {
	case nil:
		return liveVal == nil
	case bool:
		lv, ok := liveVal.(bool)
		return ok && rv == lv
	case string:
		lv, ok := liveVal.(string)
		if !ok {
			return false
		}
		if rv == lv {
			return true
		}
		if handled, matched := sess.matchInlineMaskedHeaderValue(fieldName, rv, lv); handled {
			return matched
		}
		if fieldName != "" && (dynamicval.IsCredentialHeader(fieldName) || strings.EqualFold(fieldName, "cookie")) {
			_, ok := dynamicval.MatchHeader(fieldName, rv, lv, sess.opts)
			if !ok {
				return false
			}
			sess.usedDyn = true
			sess.dynCount++
			return true
		}
		return matchTokenOrSegmented(sess, fieldName, rv, lv)
	case json.Number:
		lv, ok := liveVal.(json.Number)
		if !ok {
			return false
		}
		rs, ls := rv.String(), lv.String()
		if rs == ls {
			return true
		}
		if strings.ContainsAny(rs, "eE") || strings.ContainsAny(ls, "eE") {
			rNorm, rSci := normalizeJSONNumberForDynamicVal(rs)
			lNorm, lSci := normalizeJSONNumberForDynamicVal(ls)
			// Non-epoch scientific floats must never fall through to
			// VerdictUnclear, differing scientific numbers must never equate
			// after float64 rounding, and epoch scientific numbers require
			// proven VerdictAppMinted (never Unclear).
			if (!rSci && !lSci) || rNorm == lNorm {
				return false
			}
			return sess.matchDynamicValueMode(fieldName, rNorm, lNorm, false)
		}
		// Short JSON numbers (<= 9 chars, non-scientific, excluding 8-digit
		// YYYYMMDD compact dates) are always plain numbers (VerdictDifferent):
		// they can never be 8-digit dates, 10/13-digit epochs, 15..19-digit
		// snowflakes, UUIDs, or tokens.
		if len(rs) <= 9 && len(ls) <= 9 && (len(rs) != 8 || len(ls) != 8) {
			return false
		}
		return sess.matchDynamicValue(fieldName, rs, ls)
	case []any:
		lv, ok := liveVal.([]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		if len(rv) == 0 {
			return true
		}
		elemField := singularArrayFieldName(fieldName)
		if len(rv) == 1 {
			return matchJSONNodes(sess, elemField, rv[0], lv[0], depth+1)
		}
		ordered := sess.clone()
		orderedOK := true
		for i := range rv {
			if !matchJSONNodes(ordered, elemField, rv[i], lv[i], depth+1) {
				orderedOK = false
				break
			}
		}
		if orderedOK && ordered.anyUnclear == sess.anyUnclear {
			sess.adopt(ordered)
			return true
		}
		if sess.allowUnorderedArrays {
			if matchUnorderedJSONArray(sess, elemField, rv, lv, depth+1) {
				return true
			}
			if orderedOK && len(rv) > maxGenericDynamicArrayOrder {
				sess.adopt(ordered)
				return true
			}
			return false
		}
		if orderedOK {
			sess.adopt(ordered)
			return true
		}
		return false
	case *compiledJSONObj:
		lv, ok := liveVal.(*compiledJSONObj)
		if !ok || len(rv.byKey) != len(lv.byKey) {
			return false
		}
		// Visit shared keys in pre-sorted deterministic order (scalars first,
		// containers second) without per-call slice/sort allocations so scalar
		// echo bindings establish before arrays/sub-objects.
		var recOnly []string
		for _, e := range rv.scalars {
			if lChild, exists := lv.byKey[e.key]; exists {
				if !matchJSONNodes(sess, e.key, e.val, lChild, depth+1) {
					return false
				}
			} else {
				recOnly = append(recOnly, e.key)
				if len(recOnly) > maxGenericDynamicArrayOrder {
					return false
				}
			}
		}
		for _, e := range rv.containers {
			if lChild, exists := lv.byKey[e.key]; exists {
				if !matchJSONNodes(sess, e.key, e.val, lChild, depth+1) {
					return false
				}
			} else {
				recOnly = append(recOnly, e.key)
				if len(recOnly) > maxGenericDynamicArrayOrder {
					return false
				}
			}
		}
		if len(recOnly) == 0 {
			return true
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
		if len(recOnly) != len(liveOnly) || len(recOnly) > maxGenericDynamicArrayOrder {
			return false
		}
		return matchDynamicObjectKeys(sess, rv.byKey, lv.byKey, recOnly, liveOnly, depth)
	default:
		return false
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
// recorded and nL live elements (nR == nL) by evaluating each (ri, lj) pair at
// most once under maxBipartitePairChecks, immediately refusing any partnerless
// element on either side, locking a maximum-cardinality matching of proven
// (non-unclear) pairs first, and only matching remaining unmatched elements
// with unclear edges under maxBipartiteDFSSteps and cancellation checks.
// Never turns a budget exhaustion or mismatch into a match.
func matchBipartiteOutcomes(
	nR, nL int,
	pairFn func(ri, lj int) genericBipartiteOutcome,
	canceled func() bool,
) ([]genericBipartiteOutcome, bool, bool) {
	if nR != nL || nR <= 0 {
		return nil, false, false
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
			return nil, false, false
		}
		for lj := 0; lj < nL; lj++ {
			pairChecks++
			if pairChecks > maxBipartitePairChecks || (canceled != nil && canceled()) {
				return nil, false, false
			}
			sub := pairFn(ri, lj)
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
			return nil, false, false
		}
		sortEdges(provenAdj[ri])
		sortEdges(allAdj[ri])
	}
	for lj := 0; lj < nL; lj++ {
		if !liveHasEdge[lj] {
			return nil, false, false
		}
	}
	if canceled != nil && canceled() {
		return nil, false, false
	}

	// Stage 1: maximum-cardinality matching using only proven (non-unclear)
	// pairs so proven dynamic IDs/timestamps pair with each other before any
	// unclear edges are considered on the remaining unmatched elements.
	provenMatchL := make([]int, nL)
	for lj := range provenMatchL {
		provenMatchL[lj] = -1
	}
	provenMatchedR := make([]bool, nR)
	matchEdge := make([]genericBipartiteOutcome, nR)
	for ri := 0; ri < nR; ri++ {
		for _, e := range provenAdj[ri] {
			if provenMatchL[e.lIdx] < 0 {
				provenMatchL[e.lIdx] = ri
				provenMatchedR[ri] = true
				matchEdge[ri] = e.out
				break
			}
		}
	}
	visited := make([]int, nL)
	visitGen := 0
	dfsSteps := 0
	budgetFailed := false
	var provenDFS func(ri int) bool
	provenDFS = func(ri int) bool {
		if canceled != nil && canceled() {
			budgetFailed = true
			return false
		}
		for _, e := range provenAdj[ri] {
			dfsSteps++
			if dfsSteps > maxBipartiteDFSSteps || (canceled != nil && canceled()) {
				budgetFailed = true
				return false
			}
			if visited[e.lIdx] == visitGen {
				continue
			}
			visited[e.lIdx] = visitGen
			if provenMatchL[e.lIdx] < 0 || provenDFS(provenMatchL[e.lIdx]) {
				provenMatchL[e.lIdx] = ri
				matchEdge[ri] = e.out
				return true
			}
			if budgetFailed {
				return false
			}
		}
		return false
	}
	for ri := 0; ri < nR; ri++ {
		if provenMatchedR[ri] || len(provenAdj[ri]) == 0 {
			continue
		}
		visitGen++
		if provenDFS(ri) {
			provenMatchedR[ri] = true
		} else if budgetFailed {
			return nil, false, false
		}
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
		return matchEdge, ambiguous, true
	}
	k := len(remR)
	if k != len(remL) {
		return nil, false, false
	}

	// Stage 2: match the remaining unmatched elements using edges restricted
	// to remR x remL (admitting unclear edges only after proven pairs are locked).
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
			return nil, false, false
		}
		if len(remAdj[a]) > 1 {
			ambiguous = true
		}
	}
	for b := 0; b < k; b++ {
		if !remLiveHasEdge[b] {
			return nil, false, false
		}
	}
	remMatchL := make([]int, k)
	for b := range remMatchL {
		remMatchL[b] = -1
	}
	remMatchedR := make([]bool, k)
	remMatchEdge := make([]genericBipartiteOutcome, k)
	for a := 0; a < k; a++ {
		for _, e := range remAdj[a] {
			if remMatchL[e.lIdx] < 0 {
				remMatchL[e.lIdx] = a
				remMatchedR[a] = true
				remMatchEdge[a] = e.out
				break
			}
		}
	}
	remVisited := make([]int, k)
	remVisitGen := 0
	var remDFS func(a int) bool
	remDFS = func(a int) bool {
		if canceled != nil && canceled() {
			return false
		}
		for _, e := range remAdj[a] {
			dfsSteps++
			if dfsSteps > maxBipartiteDFSSteps || (canceled != nil && canceled()) {
				return false
			}
			if remVisited[e.lIdx] == remVisitGen {
				continue
			}
			remVisited[e.lIdx] = remVisitGen
			if remMatchL[e.lIdx] < 0 || remDFS(remMatchL[e.lIdx]) {
				remMatchL[e.lIdx] = a
				remMatchEdge[a] = e.out
				return true
			}
		}
		return false
	}
	for a := 0; a < k; a++ {
		if remMatchedR[a] {
			continue
		}
		remVisitGen++
		if !remDFS(a) {
			return nil, false, false
		}
	}
	for a, ri := range remR {
		matchEdge[ri] = remMatchEdge[a]
	}
	return matchEdge, ambiguous, true
}

// matchUnorderedJSONArray matches two JSON arrays whose elements appear in a
// different order, including when elements ALSO carry newly minted dynamic
// values (UUIDs, timestamps, tokens) in the same call. Exact-value elements are
// paired first in O(N) via canonicalJSONNodeKey, then each remaining pair is
// compared once and matched via proven-first matchBipartiteOutcomes (separate
// pair-check and DFS budgets, immediate partnerless refusal on both sides, ctx
// check, never serving over-limit arrays unconditionally).
func matchUnorderedJSONArray(sess *dynamicMatchSession, fieldName string, rv, lv []any, depth int) bool {
	if (sess.ctx != nil && sess.ctx.Err() != nil) || depth > maxGenericDynamicJSONDepth {
		return false
	}
	n := len(rv)
	recMatched := make([]bool, n)
	liveUsed := make([]bool, n)
	reordered := false

	// Pass 1: pair exact-value equal elements in O(N) without size cap so large
	// reordered static arrays (e.g. >64 items) match cleanly without false refusal.
	liveByCanon := make(map[string][]int, n)
	for j := 0; j < n; j++ {
		k := canonicalJSONNodeKey(lv[j])
		liveByCanon[k] = append(liveByCanon[k], j)
	}
	for i := 0; i < n; i++ {
		k := canonicalJSONNodeKey(rv[i])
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
		return true
	}
	if m != len(remLive) || m > maxGenericDynamicArrayOrder {
		return false
	}
	if m == 1 {
		work := sess.clone()
		if !matchJSONNodes(work, fieldName, rv[remRec[0]], lv[remLive[0]], depth) {
			return false
		}
		if reordered || remRec[0] != remLive[0] {
			work.usedArrayReorder = true
		}
		sess.adopt(work)
		return true
	}

	work := sess.clone()
	canceled := func() bool {
		return (work.ctx != nil && work.ctx.Err() != nil) ||
			(work.budget != nil && *work.budget > maxGenericDynamicJSONNodes)
	}
	matchEdges, ambiguous, ok := matchBipartiteOutcomes(m, m, func(u, v int) genericBipartiteOutcome {
		probe := work.clone()
		prevDyn := probe.dynCount
		prevUnclear := probe.anyUnclear
		prevExisting := probe.usedExistingBinding
		if !matchJSONNodes(probe, fieldName, rv[remRec[u]], lv[remLive[v]], depth) || canceled() {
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
	}, canceled)
	if !ok {
		return false
	}

	// Re-apply matched pairs in recorded order onto work (verifying bijective
	// echo consistency across all matched elements). If any element had >1
	// indistinguishable partner, avoid persisting ambiguous element bindings.
	beforeBindingsLen := len(work.bindings)
	applyMatched := func(target *dynamicMatchSession, order []int) bool {
		for u := 0; u < m; u++ {
			if !matchJSONNodes(target, fieldName, rv[remRec[u]], lv[remLive[order[u]]], depth) {
				return false
			}
		}
		return true
	}
	order := make([]int, m)
	for u := 0; u < m; u++ {
		order[u] = matchEdges[u].lIdx
	}
	applied := applyMatched(work, order)
	if !applied && m == 2 {
		// When 2 elements share a cross-element dynamic UUID (e.g. linked list
		// [{id:u1,next:u2},{id:u2,next:u3}]), check the sole alternate pairing
		// so consistent cross-element echo bindings are preserved in O(1).
		alt := sess.clone()
		altOrder := []int{1 - order[0], 1 - order[1]}
		if applyMatched(alt, altOrder) {
			work = alt
			order = altOrder
			applied = true
			ambiguous = false
		}
	}
	if !applied {
		return false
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
	return true
}

func matchDynamicObjectKeys(sess *dynamicMatchSession, rv, lv map[string]any, recOnly, liveOnly []string, depth int) bool {
	if (sess.ctx != nil && sess.ctx.Err() != nil) || depth > maxGenericDynamicJSONDepth {
		return false
	}
	if len(recOnly) == 1 {
		rk, lk := recOnly[0], liveOnly[0]
		if !matchTokenOrSegmented(sess, "", rk, lk) {
			return false
		}
		return matchJSONNodes(sess, rk, rv[rk], lv[lk], depth+1)
	}
	slices.Sort(recOnly)
	slices.Sort(liveOnly)
	m := len(recOnly)
	if m != len(liveOnly) || m > maxGenericDynamicArrayOrder {
		return false
	}

	work := sess.clone()
	canceled := func() bool {
		return (work.ctx != nil && work.ctx.Err() != nil) ||
			(work.budget != nil && *work.budget > maxGenericDynamicJSONNodes)
	}
	matchEdges, ambiguous, ok := matchBipartiteOutcomes(m, m, func(u, v int) genericBipartiteOutcome {
		rk, lk := recOnly[u], liveOnly[v]
		probe := work.clone()
		if !probe.consumeNode() {
			return genericBipartiteOutcome{}
		}
		prevDyn := probe.dynCount
		prevUnclear := probe.anyUnclear
		if !matchTokenOrSegmented(probe, "", rk, lk) || !matchJSONNodes(probe, rk, rv[rk], lv[lk], depth+1) || canceled() {
			return genericBipartiteOutcome{}
		}
		remHits := 0
		if probe.usedExistingBinding && !work.usedExistingBinding {
			remHits = 1
		}
		return genericBipartiteOutcome{
			matched:        true,
			rememberedHits: remHits,
			anyUnclear:     probe.anyUnclear && !prevUnclear,
			dynDiffs:       probe.dynCount - prevDyn,
		}
	}, canceled)
	if !ok {
		return false
	}
	beforeBindingsLen := len(work.bindings)
	for u := 0; u < m; u++ {
		rk, lk := recOnly[u], liveOnly[matchEdges[u].lIdx]
		if !matchTokenOrSegmented(work, "", rk, lk) || !matchJSONNodes(work, rk, rv[rk], lv[lk], depth+1) {
			return false
		}
	}
	if ambiguous {
		work.bindings = work.bindings[:beforeBindingsLen]
		work.usedArrayReorder = true
	}
	sess.adopt(work)
	return true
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

func matchStructuredLinesPrepared(sess *dynamicMatchSession, recLines, liveLines []textLinePart) bool {
	if len(recLines) != len(liveLines) || len(recLines) > maxGenericDynamicLineCount {
		return false
	}
	for i := range recLines {
		if recLines[i].eol != liveLines[i].eol {
			return false
		}
		rl, ll := recLines[i].body, liveLines[i].body
		if rl == ll {
			continue
		}
		if !matchStructuredLine(sess, rl, ll) {
			return false
		}
	}
	return true
}

func matchStructuredLine(sess *dynamicMatchSession, rl, ll string) bool {
	rt := bytes.TrimSpace([]byte(rl))
	lt := bytes.TrimSpace([]byte(ll))
	if looksLikeJSONContainer(rt) && looksLikeJSONContainer(lt) {
		return matchJSONBytes(sess, rt, lt)
	}

	// Header-style "Name: Value" lines (e.g. text RPC / wire headers).
	if rName, rVal, rOK := splitHeaderLine(rl); rOK {
		if lName, lVal, lOK := splitHeaderLine(ll); lOK && rName == lName {
			if handled, matched := sess.matchInlineMaskedHeaderValue(rName, rVal, lVal); handled {
				return matched
			}
			if dynamicval.IsCredentialHeader(rName) || strings.EqualFold(rName, "cookie") || dynamicval.IsCorrelationHeader(rName) {
				kind, ok := dynamicval.MatchHeader(rName, rVal, lVal, sess.opts)
				if !ok {
					return false
				}
				sess.usedDyn = true
				if kind != dynamicval.KindTimestamp && dynamicval.IsCorrelationHeader(rName) {
					if decided, match := sess.checkExistingBinding(rVal, lVal); decided {
						return match
					}
					sess.bindLocal(rVal, lVal, true)
				}
				return true
			}
			if looksLikeJSONContainer([]byte(rVal)) && looksLikeJSONContainer([]byte(lVal)) {
				return matchJSONBytes(sess, []byte(rVal), []byte(lVal))
			}
			return matchTokenOrSegmented(sess, rName, rVal, lVal)
		}
	}

	rToks, rSeps := splitLineTokens(rl)
	lToks, lSeps := splitLineTokens(ll)
	if len(rToks) != len(lToks) || len(rSeps) != len(lSeps) || len(rToks) > maxGenericDynamicTokCount {
		return false
	}
	for i := range rSeps {
		if rSeps[i] != lSeps[i] {
			return false
		}
	}
	if len(rToks) == 0 {
		return false
	}
	for i := range rToks {
		rTok, lTok := rToks[i], lToks[i]
		if rTok == lTok {
			continue
		}
		// Never allow a bare command verb at position 0 to drift unless it is a
		// structured key=value or JSON payload.
		if i == 0 {
			if !matchSingleStructuredToken(sess, "", rTok, lTok, true) {
				return false
			}
			continue
		}
		hint := inferFieldHint(rToks, i)
		if !matchSingleStructuredToken(sess, hint, rTok, lTok, false) {
			return false
		}
	}
	return true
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

func matchSingleStructuredToken(sess *dynamicMatchSession, hint, rTok, lTok string, posZero bool) bool {
	if looksLikeJSONContainer([]byte(rTok)) && looksLikeJSONContainer([]byte(lTok)) {
		return matchJSONBytes(sess, []byte(rTok), []byte(lTok))
	}
	// Structured key=value token (allowed at any position including 0).
	if rEq := strings.IndexByte(rTok, '='); rEq > 0 {
		if lEq := strings.IndexByte(lTok, '='); lEq == rEq && rTok[:rEq] == lTok[:lEq] {
			field := rTok[:rEq]
			if handled, matched := sess.matchInlineMaskedValue(field, rTok, lTok); handled {
				return matched
			}
			rv, lv := rTok[rEq+1:], lTok[lEq+1:]
			if looksLikeJSONContainer([]byte(rv)) && looksLikeJSONContainer([]byte(lv)) {
				return matchJSONBytes(sess, []byte(rv), []byte(lv))
			}
			rvUnq, lvUnq, ok := stripMatchingQuotes(rv, lv)
			if !ok {
				return false
			}
			return matchTokenOrSegmented(sess, field, rvUnq, lvUnq)
		}
	}
	if posZero {
		return false
	}
	if handled, matched := sess.matchInlineMaskedValue(hint, rTok, lTok); handled {
		return matched
	}
	rvUnq, lvUnq, ok := stripMatchingQuotes(rTok, lTok)
	if !ok {
		return false
	}
	return matchTokenOrSegmented(sess, hint, rvUnq, lvUnq)
}

func (s *dynamicMatchSession) matchInlineMaskedValue(fieldName, rv, lv string) (handled, matched bool) {
	if s.noiseChecker == nil || !s.noiseChecker.IsNoisy(rv) {
		return false, false
	}
	if (rv == "[REDACTED]" && len(lv) > 0) || maskedBytesMatch([]byte(rv), []byte(lv), false) {
		s.usedDyn = true
		s.anyUnclear = true
		if s.unclearReason == "" {
			s.unclearField = fieldName
			s.unclearReason = "masked_inline_value"
		}
		return true, true
	}
	return true, false
}

func (s *dynamicMatchSession) matchInlineMaskedHeaderValue(fieldName, rv, lv string) (handled, matched bool) {
	if handled, matched := s.matchInlineMaskedValue(fieldName, rv, lv); handled {
		return true, matched
	}
	if s.noiseChecker == nil {
		return false, false
	}
	if rScheme, rRest, ok1 := strings.Cut(rv, " "); ok1 && rScheme != "" && rRest != "" {
		if lScheme, lRest, ok2 := strings.Cut(lv, " "); ok2 && strings.EqualFold(rScheme, lScheme) {
			if handled, matched := s.matchInlineMaskedValue(fieldName, rRest, lRest); handled {
				return true, matched
			}
		}
	}
	return false, false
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

// matchTokenOrSegmented compares rv against lv directly via dynamicval, or when
// they share a constant delimiter-bounded prefix/suffix (e.g. "session:<uuid>",
// "/orders/<uuid>/status", "tok:<random>") compares only the differing segment.
func matchTokenOrSegmented(sess *dynamicMatchSession, fieldName, rv, lv string) bool {
	if rv == lv {
		return true
	}
	if handled, matched := sess.matchInlineMaskedValue(fieldName, rv, lv); handled {
		return matched
	}
	// Structure rule: JSON container vs plain text MUST refuse before any
	// ';' or ':' splitting; JSON on both sides is compared structurally.
	recIsJSON := looksLikeJSONContainerStr(rv) && len(rv) <= maxGenericDynamicValBytes && json.Valid([]byte(rv))
	liveIsJSON := looksLikeJSONContainerStr(lv) && len(lv) <= maxGenericDynamicValBytes && json.Valid([]byte(lv))
	if recIsJSON != liveIsJSON {
		return false
	}
	if recIsJSON && liveIsJSON {
		return sess.matchDynamicValue(fieldName, rv, lv)
	}
	// Structure rule: ';' delimited sub-fields (e.g. "item=book;" vs
	// "item=pens;EXTRA") require equal segment count and judge each segment.
	if strings.IndexByte(rv, ';') >= 0 || strings.IndexByte(lv, ';') >= 0 {
		rParts := strings.Split(rv, ";")
		lParts := strings.Split(lv, ";")
		if len(rParts) != len(lParts) {
			return false
		}
		for i := range rParts {
			if rParts[i] == lParts[i] {
				continue
			}
			if !matchSingleStructuredToken(sess, fieldName, rParts[i], lParts[i], false) {
				return false
			}
		}
		return true
	}
	if handled, matched := matchURLOrPathStructured(sess, fieldName, rv, lv); handled {
		return matched
	}
	// Structure rule: colon-prefixed ISO timestamps (e.g.
	// "event:2026-12-23T10:12:00Z") compare the prefix and full RFC3339/ISO
	// timestamp separately so ':' splitting never shreds HH:MM:SS while
	// differing prefixes (e.g. "event" vs "other") still refuse.
	if rPre, rTS, rok := splitColonISOTimestamp(rv); rok {
		if lPre, lTS, lok := splitColonISOTimestamp(lv); lok {
			return (rPre == lPre || matchTokenOrSegmented(sess, fieldName, rPre, lPre)) &&
				sess.matchDynamicValue(fieldName, rTS, lTS)
		}
		return false
	}
	if _, _, lok := splitColonISOTimestamp(lv); lok {
		return false
	}
	// Structure rule: colon-delimited compound keys (non-URL, non-ISO timestamp,
	// e.g. "rl:tenant_a:<min>", "sess:<tok>", "counter:tenantA:2026-12-24")
	// require equal segment count and judge each differing segment independently.
	if (strings.IndexByte(rv, ':') > 0 || strings.IndexByte(lv, ':') > 0) &&
		!strings.Contains(rv, "://") && !strings.Contains(lv, "://") &&
		!isISOTimestampPrefix(rv) && !isISOTimestampPrefix(lv) &&
		!strings.ContainsAny(rv, " \t\r\n") && !strings.ContainsAny(lv, " \t\r\n") {
		rParts := strings.Split(rv, ":")
		lParts := strings.Split(lv, ":")
		if len(rParts) != len(lParts) {
			return false
		}
		if len(rParts) > 1 {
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
				if decided, boundOK := sess.checkExistingBinding(rParts[i], lParts[i]); decided {
					if !boundOK {
						return false
					}
					continue
				}
				if sess.matchDynamicValueMode(segField, rParts[i], lParts[i], false) ||
					matchRoundedMinuteBucket(sess, segField, rParts[i], lParts[i]) {
					continue
				}
				if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(sess, segField, rParts[i], lParts[i]); matched {
					continue
				} else if refused {
					return false
				}
				if sess.matchDynamicValueMode(segField, rParts[i], lParts[i], true) {
					continue
				}
				return false
			}
			return true
		}
	}
	// Peel any shared delimited prefix/suffix FIRST (e.g. "session:<uuid>",
	// "BOOT|svc=api|id=8", "/orders/<uuid>/status") so prefixed and bare
	// occurrences of the same dynamic ID share one echo binding across calls,
	// and a differing field value inside a structured delimited record is judged
	// on that field rather than swallowed as a whole opaque string.
	if !(isBareStandardBase64Binary(rv) && isBareStandardBase64Binary(lv)) {
		if prefix, rMid, lMid, _, ok := splitSharedDelimitedCore(rv, lv); ok {
			segField := fieldName
			if segField == "" || isGenericContainerFieldName(segField) {
				if hint := extractPrefixFieldHint(prefix); hint != "" {
					segField = hint
				}
			}
			if decided, boundOK := sess.checkExistingBinding(rMid, lMid); decided {
				return boundOK
			}
			if sess.matchDynamicValueMode(segField, rMid, lMid, false) {
				return true
			}
			if matchRoundedMinuteBucket(sess, segField, rMid, lMid) {
				return true
			}
			if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(sess, segField, rMid, lMid); matched {
				return true
			} else if refused {
				return false
			}
			if sess.matchDynamicValueMode(fieldName, rv, lv, false) {
				return true
			}
			return sess.matchDynamicValueMode(segField, rMid, lMid, true)
		}
	}
	if sess.matchDynamicValueMode(fieldName, rv, lv, false) {
		return true
	}
	if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(sess, fieldName, rv, lv); matched {
		return true
	} else if refused {
		return false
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
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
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

func matchURLOrPathStructured(sess *dynamicMatchSession, fieldName, rv, lv string) (handled, matched bool) {
	rHTTP, lHTTP := hasHTTPURLSchemeStr(rv), hasHTTPURLSchemeStr(lv)
	if rHTTP != lHTTP {
		return true, false
	}
	if rHTTP && lHTTP {
		// Run proven dynamicval URL matching (AWS SigV4, GCS V4, Azure SAS,
		// and multi-param dynamic query URLs) before structural fallback.
		if sess.matchDynamicValueMode(fieldName, rv, lv, false) {
			return true, true
		}
		u1, err1 := url.Parse(rv)
		u2, err2 := url.Parse(lv)
		if err1 != nil || err2 != nil {
			return true, false
		}
		if !strings.EqualFold(u1.Scheme, u2.Scheme) ||
			u1.Opaque != u2.Opaque ||
			u1.Fragment != u2.Fragment ||
			u1.ForceQuery != u2.ForceQuery {
			return true, false
		}
		if u1.Host != u2.Host {
			if u1.Port() != u2.Port() {
				return true, false
			}
		}
		if (u1.User == nil) != (u2.User == nil) || (u1.User != nil && u1.User.String() != u2.User.String()) {
			return true, false
		}
		q1, qErr1 := url.ParseQuery(u1.RawQuery)
		q2, qErr2 := url.ParseQuery(u2.RawQuery)
		if qErr1 == nil && qErr2 == nil && (isPresignedURLQuery(q1) || isPresignedURLQuery(q2)) {
			// Presigned URLs sign scheme, host, path, and non-rotating params;
			// dynamicval.MatchURL already rejected this pair above.
			return true, false
		}
		probe := sess.clone()
		if u1.Host != u2.Host && !probe.matchDynamicValue(fieldName, u1.Hostname(), u2.Hostname()) {
			return true, false
		}
		rEscPath, lEscPath := u1.EscapedPath(), u2.EscapedPath()
		if rEscPath != lEscPath && !matchSlashPathSegments(probe, fieldName, rEscPath, lEscPath) {
			return true, false
		}
		if u1.RawQuery != u2.RawQuery {
			if qErr1 != nil || qErr2 != nil || !matchParsedQueryValues(probe, q1, q2) {
				return true, false
			}
		}
		sess.adopt(probe)
		return true, true
	}

	// Relative slash-prefixed multi-segment path or path?query (e.g.
	// "/tenants/<uuid1>/jobs/<uuid2>?attempt=1"). Skip bare standard base64
	// binary blobs (such as JPEG "/9j/...") so they reach VerdictUnclear.
	if strings.HasPrefix(rv, "/") && strings.HasPrefix(lv, "/") &&
		!strings.ContainsAny(rv, " \t\r\n") && !strings.ContainsAny(lv, " \t\r\n") &&
		(strings.IndexByte(rv, '?') >= 0 || strings.IndexByte(lv, '?') >= 0 ||
			strings.IndexByte(rv, ':') >= 0 || strings.IndexByte(lv, ':') >= 0 ||
			strings.Count(rv, "/") >= 2 || strings.Count(lv, "/") >= 2) {
		if isBareStandardBase64Binary(rv) && isBareStandardBase64Binary(lv) {
			return false, false
		}
		rPath, rQuery, rHasQ := strings.Cut(rv, "?")
		lPath, lQuery, lHasQ := strings.Cut(lv, "?")
		if rHasQ != lHasQ {
			return true, false
		}
		probe := sess.clone()
		if rPath != lPath && !matchSlashPathSegments(probe, fieldName, rPath, lPath) {
			return true, false
		}
		if rHasQ && rQuery != lQuery {
			q1, err1 := url.ParseQuery(rQuery)
			q2, err2 := url.ParseQuery(lQuery)
			if err1 != nil || err2 != nil || !matchParsedQueryValues(probe, q1, q2) {
				return true, false
			}
		}
		sess.adopt(probe)
		return true, true
	}

	return false, false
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
	if !(hasUpper && hasLower && hasDigit && (hasPlus || hasPad)) {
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

func matchSlashPathSegments(sess *dynamicMatchSession, fieldName, rPath, lPath string) bool {
	rSegs := strings.Split(rPath, "/")
	lSegs := strings.Split(lPath, "/")
	if len(rSegs) != len(lSegs) {
		return false
	}
	for i := 0; i < len(rSegs); i++ {
		if i+2 < len(rSegs) &&
			isPathDateYearSeg(rSegs[i]) && isPathDateMonthSeg(rSegs[i+1]) && isPathDateDaySeg(rSegs[i+2]) &&
			isPathDateYearSeg(lSegs[i]) && isPathDateMonthSeg(lSegs[i+1]) && isPathDateDaySeg(lSegs[i+2]) {
			if rSegs[i] != lSegs[i] || rSegs[i+1] != lSegs[i+1] || rSegs[i+2] != lSegs[i+2] {
				rDate := rSegs[i] + "-" + rSegs[i+1] + "-" + rSegs[i+2]
				lDate := lSegs[i] + "-" + lSegs[i+1] + "-" + lSegs[i+2]
				if !matchCalendarDatePair(sess, fieldName, rDate, lDate) {
					return false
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
					return false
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
		if !matchTokenOrSegmented(sess, segField, rSegs[i], lSegs[i]) {
			return false
		}
	}
	return true
}

func matchParsedQueryValues(sess *dynamicMatchSession, q1, q2 url.Values) bool {
	if len(q1) != len(q2) {
		return false
	}
	keys := make([]string, 0, len(q1))
	for k := range q1 {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		rvList := q1[k]
		lvList, exists := q2[k]
		if !exists || len(rvList) != len(lvList) {
			return false
		}
		for i := range rvList {
			if rvList[i] == lvList[i] {
				continue
			}
			if !matchTokenOrSegmented(sess, k, rvList[i], lvList[i]) {
				return false
			}
		}
	}
	return true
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
					if !probe.matchDynamicValueMode(fieldName, rBase, lBase, false) {
						return false, false
					}
					if rSuf == lSuf {
						sess.adopt(probe)
						return true, false
					}
					if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
						if matchCalendarDatePair(probe, fieldName, rSuf, lSuf) {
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
					if matchCalendarDatePair(sess, fieldName, rSuf, lSuf) {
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
			if matchCalendarDatePair(sess, fieldName, rSuf, lSuf) {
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

func matchCalendarDatePair(sess *dynamicMatchSession, fieldName, rDateStr, lDateStr string) bool {
	rt, rSep, rok := parseCalendarDateToken(rDateStr)
	lt, lSep, lok := parseCalendarDateToken(lDateStr)
	if !rok || !lok || rSep != lSep {
		return false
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
		return sess.matchDynamicValue(fieldName, formatYearMonthISO(ry, rm), formatYearMonthISO(ly, lm))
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
	lo, hi := 0, len(liveBytes)
	for i := 0; i < lead; i++ {
		n := recordedPieceLen(recs[i])
		if n < 0 || lo+n > hi || !maskedPieceChunksMatch(recs[i], [][]byte{liveBytes[lo : lo+n]}) {
			return nil, nil, true, false
		}
		lo += n
	}
	for i := len(recs) - 1; i >= trail; i-- {
		n := recordedPieceLen(recs[i])
		if n < 0 || hi-n < lo || !maskedPieceChunksMatch(recs[i], [][]byte{liveBytes[hi-n : hi]}) {
			return nil, nil, true, false
		}
		hi -= n
	}
	if lo >= hi {
		return nil, nil, true, false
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
	return recOut, liveBytes[lo:hi], true, true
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
	out := findDynamicValMatchOutcomeInternal(ctx, ownGeneric, reqBuffs, db, baseOpts, zap.NewNop(), false)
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
