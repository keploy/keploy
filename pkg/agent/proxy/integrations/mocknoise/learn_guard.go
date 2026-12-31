package mocknoise

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// AutoLearnedNoiseMetaKey is the per-field metadata key written onto a
// recording when mocknoise.EvaluateLearnGuard approves learning. Older
// versions ignore unknown Spec.Metadata keys; in CI (learning off), MayServe
// still enforces Step 1 (origin) and skips Step 2 (repeats) ONLY for fields
// named in this per-field stamp and present in Spec.ReqBodyNoise.
const AutoLearnedNoiseMetaKey = models.AutoLearnedNoiseMetaKey

const (
	maxLearnValueBytes = 64 * 1024
	maxLearnJSONDepth  = 32
	maxLearnJSONLeaves = 4096
	maxLearnNoticesCap = 4096
)

// LearnScope identifies where in a replay run the live call arrived.
type LearnScope uint8

const (
	// ScopeBeforeFirstTest represents app start before the first test fires.
	// Nothing is ever learned before the first test.
	ScopeBeforeFirstTest LearnScope = iota
	// ScopeOpenTest represents calls inside an active open test window using
	// that open test's own unused recordings.
	ScopeOpenTest
	// ScopePresentPause represents calls in a pause between tests using that
	// pause's own unused recordings (plain-word cross-recording veto stays ON).
	ScopePresentPause
)

// LearnDenyReason is the typed fail-closed reason returned when
// EvaluateLearnGuard denies automatic noise learning.
type LearnDenyReason string

const (
	DenyNone                LearnDenyReason = ""
	DenyOptionOff           LearnDenyReason = "option_off"
	DenyBeforeFirstTest     LearnDenyReason = "before_first_test"
	DenyLearnEnded          LearnDenyReason = "learn_ended"
	DenyTestDirty           LearnDenyReason = "test_dirty"
	DenyMockReplay          LearnDenyReason = "mock_replay"
	DenyOriginIncomplete    LearnDenyReason = "origin_incomplete"
	DenyConcurrentPresent   LearnDenyReason = "concurrent_present"
	DenyNoCandidate         LearnDenyReason = "no_candidate"
	DenyExactOrNewIDExists  LearnDenyReason = "exact_or_newid_exists"
	DenyIdentityOrStructure LearnDenyReason = "identity_or_structure"
	DenyNonComparable       LearnDenyReason = "non_comparable"
	DenyAmbiguousCandidates LearnDenyReason = "ambiguous_candidates"
	DenyForbiddenField      LearnDenyReason = "forbidden_field"
	DenyKnownIDOrStep2      LearnDenyReason = "known_id_or_step2_refused"
	DenyKnownPausePlainWord LearnDenyReason = "known_pause_plain_word"
	DenyKnownStep1Origin    LearnDenyReason = "known_step1_origin"
	DenySwappedPosition     LearnDenyReason = "swapped_position"
	DenyUnsafePathOrValue   LearnDenyReason = "unsafe_path_or_value"
	DenyIncompleteList      LearnDenyReason = "incomplete_list"
	DenyFinalGateRefused    LearnDenyReason = "final_gate_refused"
	DenyResolveFailed       LearnDenyReason = "resolve_failed"
)

// LearnCandidate is one unused own recording of the current open test or
// present pause in recorded order.
type LearnCandidate struct {
	Mock            *models.Mock
	RecordedBody    []byte
	RecordedJSON    *JSONBody
	IdentityChanged bool
	NewIDOnlyMatch  bool
	OtherFieldVals  map[string]string
}

// LearnGuardRequest carries all inputs required to evaluate the shared
// automatic noise-learning rules without importing package integrations
// (zero import cycles).
type LearnGuardRequest struct {
	Engine              *Engine
	Kind                models.Kind
	ShapeKey            string
	SetGen              uint64
	Scope               LearnScope
	LearnEnded          bool
	TestDirty           bool
	HasConcurrent       bool
	LiveBody            []byte
	LiveJSON            *JSONBody
	UserNoise           map[string][]string
	Origin              dynamicval.Options
	Inbound             *dynamicval.KnownSet
	KnownInOther        func(chosenMock, val string) bool
	OtherPauseMatch     *models.Mock
	Step2RefusesIDField func(cand *models.Mock, path, recVal, liveVal string) bool
	IsExemptDiff        func(cand *models.Mock, path, recVal, liveVal string) bool
	NormalizePath       func(path string) (string, bool)
	ExtraForbidden      func(path string) bool
	ExtractLeafVals     func(body []byte, paths []string, add func(path, value string)) bool
	Candidates          []LearnCandidate
}

// LearnDecision is the fail-closed outcome of EvaluateLearnGuard.
type LearnDecision struct {
	Allowed               bool
	Reason                LearnDenyReason
	Chosen                *models.Mock
	AnswerWithoutLearning *models.Mock
	Drift                 map[string][]string
	SortedPaths           []string
}

type jsonLeafEntry struct {
	concretePath string
	wildPath     string
	structShape  string
	val          string
	typ          string
}

type jsonLeafIndex struct {
	concrete          map[string]jsonLeafEntry
	wildcard          map[string][]jsonLeafEntry
	wildShapes        map[string]string
	ambiguous         map[string]struct{}
	unsafePaths       map[string]struct{}
	concreteAmbiguous bool
}

func (idx *jsonLeafIndex) markAmbiguous(path string) {
	if path == "" {
		return
	}
	if idx.ambiguous == nil {
		idx.ambiguous = make(map[string]struct{}, 4)
	}
	idx.ambiguous[path] = struct{}{}
}

func (idx *jsonLeafIndex) isAmbiguous(path string) bool {
	if idx == nil || len(idx.ambiguous) == 0 {
		return false
	}
	_, ok := idx.ambiguous[path]
	return ok
}

func (idx *jsonLeafIndex) markUnsafe(path string) {
	if path == "" {
		return
	}
	if idx.unsafePaths == nil {
		idx.unsafePaths = make(map[string]struct{}, 4)
	}
	idx.unsafePaths[path] = struct{}{}
}

func (idx *jsonLeafIndex) isUnsafe(rawPath, normPath string) bool {
	if idx == nil || len(idx.unsafePaths) == 0 {
		return false
	}
	for _, p := range []string{rawPath, strings.TrimPrefix(rawPath, "body."), normPath, strings.TrimPrefix(normPath, "body.")} {
		if p == "" {
			continue
		}
		if _, ok := idx.unsafePaths[p]; ok {
			return true
		}
	}
	return false
}

type evaluatedLearnCand struct {
	cand                  LearnCandidate
	rawToNorm             map[string]string
	normPaths             []string
	recLeaves             *jsonLeafIndex
	liveLeaves            *jsonLeafIndex
	unmaskedRecVals       map[string][]string
	unmaskedLiveVals      map[string][]string
	unmaskedConcretePaths map[string][]string
	maskedListVeto        map[string]bool
	freshDrift            map[string][]string
}

type candEvalOutcome uint8

const (
	candEvalOK candEvalOutcome = iota
	candEvalSkipNil
	candEvalIdentity
	candEvalNonComp
	candEvalUnsafe
	candEvalExactOrNoFresh
)

// learnPhase1Result is the immutable per-shape Phase-1 output shared by
// reference across concurrent and same-snapshot callers. It retains ONLY the
// minimal-diff candidate indices ([]int) and any early denial -- never any
// *models.Mock pointers or per-candidate jsonLeafIndex graphs.
type learnPhase1Result struct {
	minimalIndices []int
	earlyDeny      LearnDecision
}

type learnRawPathDiff struct {
	rawPath   string
	uRec      []string
	uLive     []string
	anyMasked bool
	isFresh   bool
}

type learnRawCand struct {
	idx     int
	outcome candEvalOutcome
	diffs   []learnRawPathDiff
}

// learnPhase1Raw is the callback-free, immutable per-shape Phase-1 summary
// shared by reference across concurrent and same-snapshot JSON callers. It
// never invokes NormalizePath or IsExemptDiff and retains zero *models.Mock
// pointers or full jsonLeafIndex graphs. Callers reduce it with their own
// NormalizePath and IsExemptDiff callbacks in O(K) with zero JSON reparsing.
type learnPhase1Raw struct {
	allRawPaths []string
	cands       []learnRawCand
	approxBytes int
	overflow    bool
}

type learnPhase1Key struct {
	engine        *Engine
	setGen        uint64
	detectorGen   uint64
	remaskerGen   uint64
	kind          models.Kind
	scope         LearnScope
	shapeKey      string
	liveHash      [32]byte
	userNoiseHash [32]byte
	candsHash     [32]byte
}

type learnPhase1Call struct {
	done chan struct{}
	raw  *learnPhase1Raw
}

const (
	maxLearnPhase1CacheEntries = 64
	maxLearnPhase1RawBytes     = 8 << 20
	maxLearnPhase1CacheBytes   = 16 << 20
	maxLearnPhase1RawPaths     = 64
)

var (
	learnPhase1Mu         sync.Mutex
	learnPhase1InFlight   = make(map[learnPhase1Key]*learnPhase1Call)
	learnPhase1Cache      = make(map[learnPhase1Key]*learnPhase1Raw)
	learnPhase1CacheGen   uint64
	learnPhase1CacheBytes int
)

func writeHashUint64(h hash.Hash, buf *[8]byte, v uint64) {
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func writeHashLenStr(h hash.Hash, buf *[8]byte, s string) {
	writeHashUint64(h, buf, uint64(len(s)))
	if len(s) > 0 {
		_, _ = h.Write([]byte(s))
	}
}

func writeHashLenBytes(h hash.Hash, buf *[8]byte, b []byte) {
	writeHashUint64(h, buf, uint64(len(b)))
	if len(b) > 0 {
		_, _ = h.Write(b)
	}
}

func writeHashStringSlice(h hash.Hash, buf *[8]byte, ss []string) {
	writeHashUint64(h, buf, uint64(len(ss)))
	for _, s := range ss {
		writeHashLenStr(h, buf, s)
	}
}

func writeHashSortedStringMap(h hash.Hash, buf *[8]byte, keysBuf *[]string, m map[string]string) {
	writeHashUint64(h, buf, uint64(len(m)))
	if len(m) == 0 {
		return
	}
	keys := (*keysBuf)[:0]
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeHashLenStr(h, buf, k)
		writeHashLenStr(h, buf, m[k])
	}
	*keysBuf = keys
}

func writeHashSortedNoiseMap(h hash.Hash, buf *[8]byte, keysBuf *[]string, m map[string][]string) {
	writeHashUint64(h, buf, uint64(len(m)))
	if len(m) == 0 {
		return
	}
	keys := (*keysBuf)[:0]
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeHashLenStr(h, buf, k)
		writeHashStringSlice(h, buf, m[k])
	}
	*keysBuf = keys
}

func hashUserNoise(userNoise map[string][]string) [32]byte {
	if len(userNoise) == 0 {
		return [32]byte{}
	}
	h := sha256.New()
	var buf [8]byte
	var keysBuf []string
	writeHashSortedNoiseMap(h, &buf, &keysBuf, userNoise)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func hashLearnCandidates(engine *Engine, cands []LearnCandidate) [32]byte {
	h := sha256.New()
	var buf [8]byte
	var keysBuf []string
	writeHashUint64(h, &buf, uint64(len(cands)))
	for _, c := range cands {
		if c.Mock == nil {
			_, _ = h.Write([]byte{0})
			continue
		}
		flags := byte(1)
		if c.IdentityChanged {
			flags |= 2
		}
		if c.NewIDOnlyMatch {
			flags |= 4
		}
		if c.Mock.TestModeInfo.Concurrent {
			flags |= 8
		}
		_, _ = h.Write([]byte{flags})
		writeHashLenStr(h, &buf, string(c.Mock.Kind))
		writeHashLenStr(h, &buf, c.Mock.Name)
		writeHashUint64(h, &buf, uint64(c.Mock.Spec.ReqTimestampMock.UnixNano()))

		// Stream the full recorded body (including adapter.RecordedBody fallback)
		// directly into the digest without truncating or retaining a copy.
		recRaw := c.RecordedBody
		if len(recRaw) == 0 && c.RecordedJSON != nil {
			recRaw = c.RecordedJSON.Raw()
		}
		recOK := len(recRaw) > 0
		if !recOK && engine != nil && engine.adapter != nil {
			recRaw, recOK = engine.adapter.RecordedBody(c.Mock)
		}
		if recOK {
			_, _ = h.Write([]byte{1})
			writeHashLenBytes(h, &buf, recRaw)
		} else {
			_, _ = h.Write([]byte{0})
		}

		writeHashStringSlice(h, &buf, c.Mock.Noise)
		writeHashSortedNoiseMap(h, &buf, &keysBuf, c.Mock.Spec.ReqBodyNoise)
		if engine != nil && engine.adapter != nil {
			writeHashSortedNoiseMap(h, &buf, &keysBuf, engine.adapter.StoredNoise(c.Mock))
		} else {
			writeHashUint64(h, &buf, 0)
		}

		if hr := c.Mock.Spec.HTTPReq; hr != nil {
			_, _ = h.Write([]byte{1})
			writeHashLenStr(h, &buf, string(hr.Method))
			writeHashLenStr(h, &buf, hr.URL)
			if hr.BodyUndecoded {
				_, _ = h.Write([]byte{1})
			} else {
				_, _ = h.Write([]byte{0})
			}
			writeHashSortedStringMap(h, &buf, &keysBuf, hr.Header)
			writeHashSortedStringMap(h, &buf, &keysBuf, hr.URLParams)
		} else {
			_, _ = h.Write([]byte{0})
		}
		if h2 := c.Mock.Spec.HTTP2Req; h2 != nil {
			_, _ = h.Write([]byte{1})
			writeHashLenStr(h, &buf, string(h2.Method))
			writeHashLenStr(h, &buf, h2.URL)
			writeHashLenStr(h, &buf, h2.Authority)
			writeHashLenStr(h, &buf, h2.Scheme)
			writeHashSortedStringMap(h, &buf, &keysBuf, h2.Headers)
		} else {
			_, _ = h.Write([]byte{0})
		}
		if gr := c.Mock.Spec.GRPCReq; gr != nil {
			_, _ = h.Write([]byte{1})
			writeHashSortedStringMap(h, &buf, &keysBuf, gr.Headers.PseudoHeaders)
			writeHashSortedStringMap(h, &buf, &keysBuf, gr.Headers.OrdinaryHeaders)
		} else {
			_, _ = h.Write([]byte{0})
		}

		// Hash all Spec.Metadata entries canonically (length-prefixed sorted
		// key/value pairs) covering keployPII*, redaction, and AutoLearned tags
		// with zero delimiter ambiguity.
		writeHashSortedStringMap(h, &buf, &keysBuf, c.Mock.Spec.Metadata)
		writeHashSortedStringMap(h, &buf, &keysBuf, c.OtherFieldVals)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func checkLearnGuardPreconditions(req LearnGuardRequest) LearnDecision {
	// Option and scope gate (app start learns nothing; strict-only or option-off learns nothing).
	if req.Engine == nil || !req.Engine.DetectionEnabled() || req.Engine.StrictEnabled() {
		return LearnDecision{Reason: DenyOptionOff}
	}
	if req.LearnEnded {
		return LearnDecision{Reason: DenyLearnEnded}
	}
	if req.TestDirty {
		return LearnDecision{Reason: DenyTestDirty}
	}
	if req.Origin.MockReplay {
		return LearnDecision{Reason: DenyMockReplay}
	}
	if req.Scope == ScopeBeforeFirstTest {
		return LearnDecision{Reason: DenyBeforeFirstTest}
	}

	// Origin index completeness (fail closed when origin data is incomplete or absent).
	if !req.Origin.OriginIndexComplete() {
		return LearnDecision{Reason: DenyOriginIncomplete}
	}
	if req.Origin.IsKnownValueAt == nil && req.Origin.IsKnownValue == nil &&
		req.Origin.IsInboundFieldValue == nil && req.Inbound == nil {
		return LearnDecision{Reason: DenyOriginIncomplete}
	}

	// Cohort eligibility (deny whole call if any Concurrent sibling-test mock is present).
	if req.HasConcurrent {
		return LearnDecision{Reason: DenyConcurrentPresent}
	}
	if len(req.Candidates) == 0 {
		return LearnDecision{Reason: DenyNoCandidate}
	}
	for _, c := range req.Candidates {
		if c.Mock != nil && c.Mock.TestModeInfo.Concurrent {
			return LearnDecision{Reason: DenyConcurrentPresent}
		}
	}

	// Precedence: if any own unused candidate matches except a new ID, never learn.
	for _, c := range req.Candidates {
		if c.Mock == nil || c.IdentityChanged {
			continue
		}
		if c.NewIDOnlyMatch {
			return LearnDecision{Reason: DenyExactOrNewIDExists}
		}
	}
	return LearnDecision{}
}

func shrinkSliceExact[S ~[]E, E any](s S) S {
	if len(s) == 0 {
		return nil
	}
	if cap(s) > len(s) {
		return slices.Clone(s)
	}
	return s
}

// buildLearnPhase1Raw runs the pure, callback-free JSON Phase-1 extraction
// once per shape snapshot (streaming O(1) working heap per candidate, dropping
// every jsonLeafIndex immediately after recording only the differing field
// pairs). Returns overflow=true if diff payload bytes exceed
// maxLearnPhase1RawBytes or distinct raw paths exceed maxLearnPhase1RawPaths.
func buildLearnPhase1Raw(req LearnGuardRequest) *learnPhase1Raw {
	liveRaw := req.LiveBody
	if len(liveRaw) == 0 && req.LiveJSON != nil {
		liveRaw = req.LiveJSON.Raw()
	}
	extractLeaves := newLearnLeafExtractor(req)

	rawPathSeen := make(map[string]string, 8)
	allRawPaths := make([]string, 0, 8)
	candsOut := make([]learnRawCand, 0, min(len(req.Candidates), 64))
	approxBytes := 0
	// Deduplicate repeated short strings within this snapshot (dropped on return).
	intern := make(map[string]string, 64)
	internStr := func(s string) (string, bool) {
		if existing, ok := intern[s]; ok {
			return existing, false
		}
		if len(intern) < 4096 {
			intern[s] = s
		}
		return s, true
	}

	for idx, c := range req.Candidates {
		if c.Mock == nil {
			continue
		}
		if c.IdentityChanged {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalIdentity})
			approxBytes += 40
			if approxBytes > maxLearnPhase1RawBytes {
				return &learnPhase1Raw{overflow: true}
			}
			continue
		}
		recRaw := c.RecordedBody
		if len(recRaw) == 0 && c.RecordedJSON != nil {
			recRaw = c.RecordedJSON.Raw()
		}
		recOK := len(recRaw) > 0
		if !recOK {
			recRaw, recOK = req.Engine.adapter.RecordedBody(c.Mock)
		}
		if !recOK {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalNonComp})
			approxBytes += 40
			if approxBytes > maxLearnPhase1RawBytes {
				return &learnPhase1Raw{overflow: true}
			}
			continue
		}
		drift, comparable := req.Engine.DetectRecorded(c.Mock, recRaw, true, liveRaw, req.UserNoise)
		if !comparable {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalNonComp})
			approxBytes += 40
			if approxBytes > maxLearnPhase1RawBytes {
				return &learnPhase1Raw{overflow: true}
			}
			continue
		}
		rawPaths := make([]string, 0, len(drift))
		for p := range drift {
			rawPaths = append(rawPaths, p)
		}
		sort.Strings(rawPaths)

		recLeaves, recLeavesOK := extractLeaves(recRaw, rawPaths, false)
		liveLeaves, liveLeavesOK := extractLeaves(liveRaw, rawPaths, true)
		if !recLeavesOK || !liveLeavesOK {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalNonComp})
			approxBytes += 40
			if approxBytes > maxLearnPhase1RawBytes {
				return &learnPhase1Raw{overflow: true}
			}
			continue
		}

		stored := req.Engine.adapter.StoredNoise(c.Mock)
		extraPaths, structMismatch := unreportedJSONLeafDiffs(recLeaves, liveLeaves, rawPaths, stored, req.UserNoise)
		if structMismatch {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalIdentity})
			approxBytes += 40
			if approxBytes > maxLearnPhase1RawBytes {
				return &learnPhase1Raw{overflow: true}
			}
			continue
		}
		if len(extraPaths) > 0 {
			rawPaths = append(rawPaths, extraPaths...)
			sort.Strings(rawPaths)
			rawPaths = slices.Compact(rawPaths)
		}
		if len(rawPaths) == 0 {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalExactOrNoFresh})
			approxBytes += 40
			break
		}

		rpm := NewRequestPlaceMatcher(c.Mock)
		diffs := make([]learnRawPathDiff, 0, min(len(rawPaths), 8))
		candOutcome := candEvalOK
		anyFresh := false

		for _, rawPath := range rawPaths {
			if rawPath == "" || strings.HasSuffix(rawPath, ".") {
				candOutcome = candEvalUnsafe
				break
			}
			rp, rpNew := internStr(rawPath)
			if canonical, seen := rawPathSeen[rp]; seen {
				rp = canonical
			} else {
				if len(allRawPaths) >= maxLearnPhase1RawPaths {
					return &learnPhase1Raw{overflow: true}
				}
				rawPathSeen[rp] = rp
				allRawPaths = append(allRawPaths, rp)
				approxBytes += 16
				if rpNew {
					approxBytes += len(rp)
				}
				if approxBytes > maxLearnPhase1RawBytes {
					return &learnPhase1Raw{overflow: true}
				}
			}
			recEntries, okRec := lookupLeafEntries(recLeaves, rp, rp)
			liveEntries, okLive := lookupLeafEntries(liveLeaves, rp, rp)
			if !okRec || !okLive {
				candOutcome = candEvalUnsafe
				break
			}
			uRec, uLive, _, anyMasked, allMasked := filterUnmaskedPairs(rpm, rp, rp, recEntries, liveEntries)
			if allMasked {
				continue
			}
			for i := range uRec {
				s, isNew := internStr(uRec[i])
				uRec[i] = s
				approxBytes += 16
				if isNew {
					approxBytes += len(s)
				}
				if approxBytes > maxLearnPhase1RawBytes {
					return &learnPhase1Raw{overflow: true}
				}
			}
			for i := range uLive {
				s, isNew := internStr(uLive[i])
				uLive[i] = s
				approxBytes += 16
				if isNew {
					approxBytes += len(s)
				}
				if approxBytes > maxLearnPhase1RawBytes {
					return &learnPhase1Raw{overflow: true}
				}
			}
			uRec = shrinkSliceExact(uRec)
			uLive = shrinkSliceExact(uLive)
			isFresh := !noiseMapContainsPath(stored, rp) && !noiseMapContainsPath(req.UserNoise, rp)
			if isFresh {
				anyFresh = true
			}
			diffs = append(diffs, learnRawPathDiff{
				rawPath:   rp,
				uRec:      uRec,
				uLive:     uLive,
				anyMasked: anyMasked,
				isFresh:   isFresh,
			})
			approxBytes += 72
			if approxBytes > maxLearnPhase1RawBytes {
				return &learnPhase1Raw{overflow: true}
			}
		}

		if candOutcome != candEvalOK {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candOutcome})
			approxBytes += 40
		} else if len(diffs) == 0 || !anyFresh {
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalExactOrNoFresh})
			approxBytes += 40
			break
		} else {
			diffs = shrinkSliceExact(diffs)
			candsOut = append(candsOut, learnRawCand{idx: idx, outcome: candEvalOK, diffs: diffs})
			approxBytes += 40
		}
		if approxBytes > maxLearnPhase1RawBytes {
			return &learnPhase1Raw{overflow: true}
		}
	}

	allRawPaths = shrinkSliceExact(allRawPaths)
	candsOut = shrinkSliceExact(candsOut)
	if approxBytes > maxLearnPhase1RawBytes {
		return &learnPhase1Raw{overflow: true}
	}
	return &learnPhase1Raw{
		allRawPaths: allRawPaths,
		cands:       candsOut,
		approxBytes: approxBytes,
	}
}

// reduceLearnPhase1Raw applies THIS caller's NormalizePath and IsExemptDiff
// callbacks over the shared immutable *learnPhase1Raw summary with zero JSON
// reparsing. Any non-identity NormalizePath or overflow falls back directly to
// streaming evaluateLearnGuardPhase1(req) so callbacks never collide.
func reduceLearnPhase1Raw(req LearnGuardRequest, raw *learnPhase1Raw) *learnPhase1Result {
	if raw == nil || raw.overflow {
		return evaluateLearnGuardPhase1(req)
	}
	if req.NormalizePath != nil {
		for _, rp := range raw.allRawPaths {
			mapped, ok := req.NormalizePath(rp)
			if !ok || mapped != rp {
				return evaluateLearnGuardPhase1(req)
			}
		}
	}

	var (
		evalCount      int
		minLen         int
		basePaths      []string
		commonPaths    []string
		minimalIndices []int
		sawIdentity    bool
		sawNonComp     bool
		sawUnsafePath  bool
		normBuf        []string
	)

	for _, rc := range raw.cands {
		switch rc.outcome {
		case candEvalSkipNil:
			continue
		case candEvalIdentity:
			sawIdentity = true
			continue
		case candEvalNonComp:
			sawNonComp = true
			continue
		case candEvalUnsafe:
			sawUnsafePath = true
			continue
		case candEvalExactOrNoFresh:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyExactOrNewIDExists}}
		case candEvalOK:
			normBuf = normBuf[:0]
			hasFresh := false
			candMock := req.Candidates[rc.idx].Mock
			for _, d := range rc.diffs {
				if !d.anyMasked && req.IsExemptDiff != nil && allPairsExempt(req.IsExemptDiff, candMock, d.rawPath, d.uRec, d.uLive) {
					continue
				}
				normBuf = append(normBuf, d.rawPath)
				if d.isFresh {
					hasFresh = true
				}
			}
			if len(normBuf) == 0 || !hasFresh {
				return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyExactOrNewIDExists}}
			}
			if evalCount == 0 {
				minLen = len(normBuf)
				basePaths = append([]string(nil), normBuf...)
				commonPaths = append([]string(nil), normBuf...)
				minimalIndices = append(minimalIndices, rc.idx)
			} else {
				commonPaths = intersectSortedStrings(commonPaths, normBuf)
				if len(normBuf) < minLen {
					minLen = len(normBuf)
					basePaths = append(basePaths[:0], normBuf...)
					minimalIndices = append(minimalIndices[:0], rc.idx)
				} else if len(normBuf) == minLen && slices.Equal(normBuf, basePaths) {
					minimalIndices = append(minimalIndices, rc.idx)
				}
			}
			evalCount++
		}
	}

	if evalCount == 0 {
		switch {
		case sawUnsafePath:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyUnsafePathOrValue}}
		case sawIdentity:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyIdentityOrStructure}}
		case sawNonComp:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyNonComparable}}
		default:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyNoCandidate}}
		}
	}

	if !slices.Equal(basePaths, commonPaths) {
		return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyAmbiguousCandidates}}
	}
	return &learnPhase1Result{minimalIndices: minimalIndices}
}

// acquireLearnPhase1Result returns the Phase-1 minimal candidate indices using
// ONE shared immutable, callback-free *learnPhase1Raw summary per shape
// snapshot across concurrent JSON callers (singleflight coalesced + bounded
// SetGen-evicted cache), then reduces it with THIS caller's NormalizePath and
// IsExemptDiff callbacks. Custom ExtractLeafVals bypasses cache and inFlight.
func acquireLearnPhase1Result(req LearnGuardRequest) *learnPhase1Result {
	if early := checkLearnGuardPreconditions(req); early.Reason != DenyNone {
		return &learnPhase1Result{earlyDeny: early}
	}
	// Custom non-JSON leaf extractors cannot be keyed or coalesced across
	// closure state: bypass both cache and inFlight.
	if req.ExtractLeafVals != nil {
		return evaluateLearnGuardPhase1(req)
	}
	liveRaw := req.LiveBody
	if len(liveRaw) == 0 && req.LiveJSON != nil {
		liveRaw = req.LiveJSON.Raw()
	}
	key := learnPhase1Key{
		engine:        req.Engine,
		setGen:        req.SetGen,
		detectorGen:   registeredDetectorGen.Load(),
		remaskerGen:   registeredRemaskerGen.Load(),
		kind:          req.Kind,
		scope:         req.Scope,
		shapeKey:      req.ShapeKey,
		liveHash:      sha256.Sum256(liveRaw),
		userNoiseHash: hashUserNoise(req.UserNoise),
		candsHash:     hashLearnCandidates(req.Engine, req.Candidates),
	}

	learnPhase1Mu.Lock()
	if req.SetGen > 0 && req.SetGen == learnPhase1CacheGen {
		if cached, ok := learnPhase1Cache[key]; ok {
			learnPhase1Mu.Unlock()
			return reduceLearnPhase1Raw(req, cached)
		}
	}
	if inFlight, ok := learnPhase1InFlight[key]; ok {
		learnPhase1Mu.Unlock()
		<-inFlight.done
		if inFlight.raw != nil {
			return reduceLearnPhase1Raw(req, inFlight.raw)
		}
		// Leader panicked without publishing a summary: compute directly.
		return evaluateLearnGuardPhase1(req)
	}
	call := &learnPhase1Call{done: make(chan struct{})}
	learnPhase1InFlight[key] = call
	learnPhase1Mu.Unlock()

	defer func() {
		learnPhase1Mu.Lock()
		defer learnPhase1Mu.Unlock()
		delete(learnPhase1InFlight, key)
		if call.raw != nil && !call.raw.overflow && req.SetGen > 0 &&
			registeredDetectorGen.Load() == key.detectorGen &&
			registeredRemaskerGen.Load() == key.remaskerGen {
			if req.SetGen != learnPhase1CacheGen {
				clear(learnPhase1Cache)
				learnPhase1CacheGen = req.SetGen
				learnPhase1CacheBytes = 0
			} else if len(learnPhase1Cache) >= maxLearnPhase1CacheEntries || learnPhase1CacheBytes+call.raw.approxBytes > maxLearnPhase1CacheBytes {
				clear(learnPhase1Cache)
				learnPhase1CacheBytes = 0
			}
			learnPhase1Cache[key] = call.raw
			learnPhase1CacheBytes += call.raw.approxBytes
		}
		close(call.done)
	}()

	call.raw = buildLearnPhase1Raw(req)
	return reduceLearnPhase1Raw(req, call.raw)
}

func newLearnLeafExtractor(req LearnGuardRequest) func(raw []byte, paths []string, isLive bool) (*jsonLeafIndex, bool) {
	var (
		liveLeafCache  *jsonLeafIndex
		liveLeafCached bool
		liveLeafPaths  []string
	)
	return func(raw []byte, paths []string, isLive bool) (*jsonLeafIndex, bool) {
		if req.ExtractLeafVals != nil {
			if isLive && liveLeafCached && slices.Equal(paths, liveLeafPaths) {
				return liveLeafCache, liveLeafCache != nil
			}
			idx := &jsonLeafIndex{
				concrete: make(map[string]jsonLeafEntry),
				wildcard: make(map[string][]jsonLeafEntry),
			}
			rawSeen := make(map[string]string)
			seenRawKey := make(map[string]int)
			addedCount := 0
			overflow := false
			appendWildcard := func(normK, k, v string) {
				if existing, ok := idx.concrete[normK]; ok {
					idx.wildcard[normK] = []jsonLeafEntry{{
						wildPath: normK,
						val:      existing.val,
					}}
					delete(idx.concrete, normK)
				}
				if len(v) > maxLearnValueBytes || !utf8.ValidString(v) {
					idx.markUnsafe(normK)
					idx.markUnsafe(k)
				}
				var parts []string
				if strings.IndexByte(v, 0) >= 0 {
					parts = strings.Split(v, "\x00")
				} else {
					parts = []string{v}
				}
				if addedCount+len(parts) > maxLearnJSONLeaves {
					overflow = true
					return
				}
				addedCount += len(parts)
				for _, part := range parts {
					if isUnsafeLearnValuePart(part) {
						idx.markUnsafe(normK)
						idx.markUnsafe(k)
					}
					idx.wildcard[normK] = append(idx.wildcard[normK], jsonLeafEntry{
						wildPath: normK,
						val:      part,
					})
				}
			}
			add := func(k, v string) {
				if overflow {
					return
				}
				normK := strings.TrimPrefix(k, "body.")
				if normK == "" {
					return
				}
				if prev, dup := rawSeen[normK]; dup {
					if prev != v {
						idx.concreteAmbiguous = true
						idx.markAmbiguous(normK)
						idx.markAmbiguous(k)
						seenRawKey[k]++
						appendWildcard(normK, k, v)
						return
					}
					if seenRawKey[k] == 0 {
						seenRawKey[k] = 1
						return
					}
					seenRawKey[k]++
					appendWildcard(normK, k, v)
					return
				}
				rawSeen[normK] = v
				seenRawKey[k] = 1
				if len(v) > maxLearnValueBytes || !utf8.ValidString(v) {
					idx.markUnsafe(normK)
					idx.markUnsafe(k)
				}
				if strings.IndexByte(v, 0) >= 0 {
					parts := strings.Split(v, "\x00")
					if addedCount+len(parts) > maxLearnJSONLeaves {
						overflow = true
						return
					}
					addedCount += len(parts)
					entries := make([]jsonLeafEntry, 0, len(parts))
					for _, part := range parts {
						if isUnsafeLearnValuePart(part) {
							idx.markUnsafe(normK)
							idx.markUnsafe(k)
						}
						entries = append(entries, jsonLeafEntry{
							wildPath: normK,
							val:      part,
						})
					}
					idx.wildcard[normK] = entries
					return
				}
				if addedCount >= maxLearnJSONLeaves {
					overflow = true
					return
				}
				addedCount++
				if isUnsafeLearnValuePart(v) {
					idx.markUnsafe(normK)
					idx.markUnsafe(k)
				}
				concretePath := ""
				if !strings.Contains(normK, "[]") {
					concretePath = normK
				}
				idx.concrete[normK] = jsonLeafEntry{
					concretePath: concretePath,
					wildPath:     normK,
					val:          v,
				}
			}
			if !req.ExtractLeafVals(raw, paths, add) || overflow {
				if isLive {
					liveLeafCache = nil
					liveLeafCached = true
					liveLeafPaths = append(liveLeafPaths[:0], paths...)
				}
				return nil, false
			}
			if isLive {
				liveLeafCache = idx
				liveLeafCached = true
				liveLeafPaths = append(liveLeafPaths[:0], paths...)
			}
			return idx, true
		}
		if isLive && liveLeafCached {
			return liveLeafCache, liveLeafCache != nil
		}
		idx, ok := extractJSONLeafIndex(raw)
		if isLive {
			liveLeafCache = idx
			liveLeafCached = true
		}
		return idx, ok
	}
}

func evalSingleLearnCand(
	req LearnGuardRequest,
	c LearnCandidate,
	liveRaw []byte,
	extractLeaves func(raw []byte, paths []string, isLive bool) (*jsonLeafIndex, bool),
) (evaluatedLearnCand, candEvalOutcome) {
	if c.Mock == nil {
		return evaluatedLearnCand{}, candEvalSkipNil
	}
	if c.IdentityChanged {
		return evaluatedLearnCand{}, candEvalIdentity
	}
	recRaw := c.RecordedBody
	if len(recRaw) == 0 && c.RecordedJSON != nil {
		recRaw = c.RecordedJSON.Raw()
	}
	recOK := len(recRaw) > 0
	if !recOK {
		recRaw, recOK = req.Engine.adapter.RecordedBody(c.Mock)
	}
	if !recOK {
		return evaluatedLearnCand{}, candEvalNonComp
	}

	// Value-only diff through the shared mocknoise engine.
	drift, comparable := req.Engine.DetectRecorded(c.Mock, recRaw, true, liveRaw, req.UserNoise)
	if !comparable {
		return evaluatedLearnCand{}, candEvalNonComp
	}

	rawPaths := make([]string, 0, len(drift))
	for p := range drift {
		rawPaths = append(rawPaths, p)
	}
	sort.Strings(rawPaths)

	recLeaves, recLeavesOK := extractLeaves(recRaw, rawPaths, false)
	liveLeaves, liveLeavesOK := extractLeaves(liveRaw, rawPaths, true)
	if !recLeavesOK || !liveLeavesOK {
		return evaluatedLearnCand{}, candEvalNonComp
	}

	stored := req.Engine.adapter.StoredNoise(c.Mock)
	if req.ExtractLeafVals == nil {
		extraPaths, structMismatch := unreportedJSONLeafDiffs(recLeaves, liveLeaves, rawPaths, stored, req.UserNoise)
		if structMismatch {
			return evaluatedLearnCand{}, candEvalIdentity
		}
		if len(extraPaths) > 0 {
			rawPaths = append(rawPaths, extraPaths...)
			sort.Strings(rawPaths)
		}
	}
	if len(rawPaths) == 0 {
		return evaluatedLearnCand{}, candEvalExactOrNoFresh
	}

	rpm := NewRequestPlaceMatcher(c.Mock)
	rawToNorm := make(map[string]string, len(rawPaths))
	freshDrift := make(map[string][]string, len(rawPaths))
	unmaskedRecVals := make(map[string][]string, len(rawPaths))
	unmaskedLiveVals := make(map[string][]string, len(rawPaths))
	unmaskedConcretePaths := make(map[string][]string, len(rawPaths))
	maskedListVeto := make(map[string]bool)
	normSet := make(map[string]struct{}, len(rawPaths))
	normPaths := make([]string, 0, len(rawPaths))
	nonExemptCount := 0

	for _, rawPath := range rawPaths {
		if rawPath == "" || strings.HasSuffix(rawPath, ".") {
			return evaluatedLearnCand{}, candEvalUnsafe
		}
		normPath := rawPath
		if req.NormalizePath != nil {
			mapped, ok := req.NormalizePath(rawPath)
			if !ok || mapped == "" || strings.HasSuffix(mapped, ".") {
				return evaluatedLearnCand{}, candEvalUnsafe
			}
			normPath = mapped
		}
		recEntries, okRec := lookupLeafEntries(recLeaves, rawPath, normPath)
		liveEntries, okLive := lookupLeafEntries(liveLeaves, rawPath, normPath)
		if !okRec || !okLive {
			return evaluatedLearnCand{}, candEvalUnsafe
		}
		if req.ExtractLeafVals != nil && len(recEntries) != len(liveEntries) {
			return evaluatedLearnCand{}, candEvalUnsafe
		}
		uRec, uLive, uConcrete, anyMasked, allMasked := filterUnmaskedPairs(rpm, rawPath, normPath, recEntries, liveEntries)
		if allMasked {
			continue
		}
		if req.ExtractLeafVals != nil && allLeafEntriesEqual(recEntries, liveEntries) {
			return evaluatedLearnCand{}, candEvalUnsafe
		}
		if !anyMasked && req.IsExemptDiff != nil && allPairsExempt(req.IsExemptDiff, c.Mock, normPath, uRec, uLive) {
			continue
		}
		nonExemptCount++
		if _, exists := normSet[normPath]; !exists {
			normSet[normPath] = struct{}{}
			normPaths = append(normPaths, normPath)
		}
		rawToNorm[rawPath] = normPath
		unmaskedRecVals[rawPath] = uRec
		unmaskedLiveVals[rawPath] = uLive
		unmaskedConcretePaths[rawPath] = uConcrete
		if anyMasked {
			maskedListVeto[rawPath] = true
		}
		if !noiseMapContainsPath(stored, normPath) && !noiseMapContainsPath(req.UserNoise, normPath) {
			freshDrift[normPath] = []string{}
		}
	}
	if nonExemptCount == 0 || len(freshDrift) == 0 {
		return evaluatedLearnCand{}, candEvalExactOrNoFresh
	}
	sort.Strings(normPaths)
	return evaluatedLearnCand{
		cand:                  c,
		rawToNorm:             rawToNorm,
		normPaths:             normPaths,
		recLeaves:             recLeaves,
		liveLeaves:            liveLeaves,
		unmaskedRecVals:       unmaskedRecVals,
		unmaskedLiveVals:      unmaskedLiveVals,
		unmaskedConcretePaths: unmaskedConcretePaths,
		maskedListVeto:        maskedListVeto,
		freshDrift:            freshDrift,
	}, candEvalOK
}

func intersectSortedStrings(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := a[:0]
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, a[i])
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return out
}

// EvaluateLearnGuard enforces all shared automatic noise-learning guards for
// every protocol integration. It is strictly read-only and never mutates any
// mock.
func EvaluateLearnGuard(req LearnGuardRequest) LearnDecision {
	res := evaluateLearnGuardPhase1(req)
	if res.earlyDeny.Reason != DenyNone || len(res.minimalIndices) == 0 {
		return res.earlyDeny
	}
	liveRaw := req.LiveBody
	if len(liveRaw) == 0 && req.LiveJSON != nil {
		liveRaw = req.LiveJSON.Raw()
	}
	extractLeaves := newLearnLeafExtractor(req)
	ev, out := evalSingleLearnCand(req, req.Candidates[res.minimalIndices[0]], liveRaw, extractLeaves)
	if out != candEvalOK {
		return LearnDecision{Reason: DenyNonComparable}
	}
	return validateEvaluatedLearnCand(req, ev)
}

// evaluateLearnGuardPhase1 streams across all candidates in O(K) time with O(1)
// per-candidate working heap (dropping each candidate's leaf maps immediately
// after extracting its sorted normPaths) and returns ONLY the minimal-diff
// candidate indices ([]int) plus any early denial.
func evaluateLearnGuardPhase1(req LearnGuardRequest) *learnPhase1Result {
	if early := checkLearnGuardPreconditions(req); early.Reason != DenyNone {
		return &learnPhase1Result{earlyDeny: early}
	}

	liveRaw := req.LiveBody
	if len(liveRaw) == 0 && req.LiveJSON != nil {
		liveRaw = req.LiveJSON.Raw()
	}
	extractLeaves := newLearnLeafExtractor(req)

	var (
		evalCount      int
		minLen         int
		basePaths      []string
		commonPaths    []string
		minimalIndices []int
		sawIdentity    bool
		sawNonComp     bool
		sawUnsafePath  bool
	)

	for idx, c := range req.Candidates {
		ev, out := evalSingleLearnCand(req, c, liveRaw, extractLeaves)
		switch out {
		case candEvalSkipNil:
			continue
		case candEvalIdentity:
			sawIdentity = true
			continue
		case candEvalNonComp:
			sawNonComp = true
			continue
		case candEvalUnsafe:
			sawUnsafePath = true
			continue
		case candEvalExactOrNoFresh:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyExactOrNewIDExists}}
		case candEvalOK:
			np := ev.normPaths
			if evalCount == 0 {
				minLen = len(np)
				basePaths = np
				commonPaths = append([]string(nil), np...)
				minimalIndices = append(minimalIndices, idx)
			} else {
				commonPaths = intersectSortedStrings(commonPaths, np)
				if len(np) < minLen {
					minLen = len(np)
					basePaths = np
					minimalIndices = append(minimalIndices[:0], idx)
				} else if len(np) == minLen && slices.Equal(np, basePaths) {
					minimalIndices = append(minimalIndices, idx)
				}
			}
			evalCount++
		}
	}

	if evalCount == 0 {
		switch {
		case sawUnsafePath:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyUnsafePathOrValue}}
		case sawIdentity:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyIdentityOrStructure}}
		case sawNonComp:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyNonComparable}}
		default:
			return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyNoCandidate}}
		}
	}

	// Exact subset + tie check: basePaths is a subset of every evaluated
	// candidate's normPaths (and all minimal candidates share basePaths) iff
	// basePaths equals the intersection commonPaths across all evaluated cands.
	if !slices.Equal(basePaths, commonPaths) {
		return &learnPhase1Result{earlyDeny: LearnDecision{Reason: DenyAmbiguousCandidates}}
	}
	return &learnPhase1Result{minimalIndices: minimalIndices}
}

// validateEvaluatedLearnCand runs Phase 2 field-name, origin, swap, ID, and
// pause cross-recording vetoes on a single pre-evaluated candidate.
func validateEvaluatedLearnCand(req LearnGuardRequest, chosen evaluatedLearnCand) LearnDecision {

	// Broadened WHO / entity / table / key / path / op field-name denylist.
	for _, p := range chosen.normPaths {
		if IsForbiddenLearnFieldForKind(req.Kind, p) || (req.ExtraForbidden != nil && req.ExtraForbidden(p)) {
			return LearnDecision{Reason: DenyForbiddenField}
		}
	}
	sortedRawPaths := make([]string, 0, len(chosen.rawToNorm))
	for rawP := range chosen.rawToNorm {
		sortedRawPaths = append(sortedRawPaths, rawP)
	}
	sort.Strings(sortedRawPaths)
	for _, rawP := range sortedRawPaths {
		if IsForbiddenLearnFieldForKind(req.Kind, rawP) || (req.ExtraForbidden != nil && req.ExtraForbidden(rawP)) {
			return LearnDecision{Reason: DenyForbiddenField}
		}
	}

	// Value-level checks in deterministic sorted-path order.
	// Pass 1 evaluates all hard safety/identity/origin/ID vetoes across EVERY
	// drifting field before Pass 2 may return AnswerWithoutLearning.
	chosenAt := chosen.cand.Mock.Spec.ReqTimestampMock
	chosenName := chosen.cand.Mock.Name
	type resolvedFieldVals struct {
		rawPath  string
		normPath string
		recVals  []string
		liveVals []string
		hasID    bool
	}
	resolved := make([]resolvedFieldVals, 0, len(sortedRawPaths))
	for _, rawPath := range sortedRawPaths {
		normPath := chosen.rawToNorm[rawPath]
		recVals, okRec := chosen.unmaskedRecVals[rawPath]
		liveVals, okLive := chosen.unmaskedLiveVals[rawPath]
		concretePaths := chosen.unmaskedConcretePaths[rawPath]
		if !okRec || !okLive || len(recVals) == 0 || len(liveVals) == 0 {
			recEntries, okR := lookupLeafEntries(chosen.recLeaves, rawPath, normPath)
			liveEntries, okL := lookupLeafEntries(chosen.liveLeaves, rawPath, normPath)
			if okR && okL {
				recVals = leafEntryValues(recEntries)
				liveVals = leafEntryValues(liveEntries)
				concretePaths = leafEntryConcretePaths(recEntries)
				okRec, okLive = true, true
			}
		}
		if !okRec || !okLive {
			return LearnDecision{Reason: DenyUnsafePathOrValue}
		}
		if chosen.recLeaves.isUnsafe(rawPath, normPath) || chosen.liveLeaves.isUnsafe(rawPath, normPath) {
			return LearnDecision{Reason: DenyUnsafePathOrValue}
		}

		hasID := false
		for _, rv := range recVals {
			if isUnsafeLearnValue(rv) {
				return LearnDecision{Reason: DenyUnsafePathOrValue}
			}
			if isStep1KnownOrigin(req.Origin, req.Inbound, chosenAt, normPath, rv) {
				return LearnDecision{Reason: DenyKnownStep1Origin}
			}
			if LooksLikeIDValue(rv) {
				hasID = true
			}
		}
		for i, lv := range liveVals {
			if isUnsafeLearnValue(lv) {
				return LearnDecision{Reason: DenyUnsafePathOrValue}
			}
			elemConcrete := ""
			if i < len(concretePaths) {
				elemConcrete = concretePaths[i]
			}
			// Same-recording other-position swap veto.
			if isSwappedWithOtherPosition(chosen.cand.OtherFieldVals, chosen.recLeaves, rawPath, normPath, elemConcrete, lv) {
				return LearnDecision{Reason: DenySwappedPosition}
			}
			// Symmetric Step 1 origin veto on live value.
			if isStep1KnownOrigin(req.Origin, req.Inbound, chosenAt, normPath, lv) {
				return LearnDecision{Reason: DenyKnownStep1Origin}
			}
			if LooksLikeIDValue(lv) {
				hasID = true
			}
		}
		if hasIntraListSwap(chosen.recLeaves, chosen.liveLeaves, rawPath, normPath) {
			return LearnDecision{Reason: DenySwappedPosition}
		}

		// Rule (a): a wildcard/list path covering even ONE masked element is
		// never learned regardless of sibling differences (runs after Step 1
		// so known-origin siblings keep returning DenyKnownStep1Origin).
		if chosen.maskedListVeto[rawPath] {
			return LearnDecision{Reason: DenyUnsafePathOrValue}
		}

		// Both-sides ID shape check and Step-2 ID cohort veto.
		if hasID {
			if req.KnownInOther == nil && req.Origin.IsKnownRecordedValue == nil {
				return LearnDecision{Reason: DenyOriginIncomplete}
			}
			for _, lv := range liveVals {
				if isKnownInOtherRecording(req.Origin, req.KnownInOther, chosenName, lv) {
					return LearnDecision{Reason: DenyKnownIDOrStep2}
				}
			}
			if req.KnownInOther != nil {
				for _, rv := range recVals {
					if isValKnownInOther(req.KnownInOther, chosenName, rv) {
						return LearnDecision{Reason: DenyKnownIDOrStep2}
					}
				}
			}
			if req.Step2RefusesIDField == nil || anyPairRefusedByStep2(req.Step2RefusesIDField, chosen.cand.Mock, normPath, recVals, liveVals) {
				return LearnDecision{Reason: DenyKnownIDOrStep2}
			}
		}

		resolved = append(resolved, resolvedFieldVals{
			rawPath:  rawPath,
			normPath: normPath,
			recVals:  recVals,
			liveVals: liveVals,
			hasID:    hasID,
		})
	}

	// Pass 2: Pause plain-word cross-recording veto. In a pause there is no
	// inbound request, so keep cross-recording veto ON for plain words too.
	// When another pause recorded that plain word with the same rest
	// (OtherPauseMatch != nil), answer with that recording in both modes
	// without learning or refusing.
	if req.Scope == ScopePresentPause {
		for _, rf := range resolved {
			if rf.hasID {
				continue
			}
			if req.OtherPauseMatch == nil && req.KnownInOther == nil && req.Origin.IsKnownRecordedValue == nil {
				return LearnDecision{Reason: DenyOriginIncomplete}
			}
			knownElsewhere := req.OtherPauseMatch != nil
			if !knownElsewhere {
				for _, lv := range rf.liveVals {
					if isKnownInOtherRecording(req.Origin, req.KnownInOther, chosenName, lv) {
						knownElsewhere = true
						break
					}
				}
			}
			if knownElsewhere {
				return LearnDecision{
					Reason:                DenyKnownPausePlainWord,
					AnswerWithoutLearning: req.OtherPauseMatch,
				}
			}
		}
	}

	return LearnDecision{
		Allowed:     true,
		Reason:      DenyNone,
		Chosen:      chosen.cand.Mock,
		Drift:       chosen.freshDrift,
		SortedPaths: chosen.normPaths,
	}
}

// CloneWithLearnedNoise returns a shallow copy of m carrying the merged
// Spec.ReqBodyNoise and the per-field Spec.Metadata[AutoLearnedNoiseMetaKey]
// stamp. The shared pooled *models.Mock is never mutated in place.
func CloneWithLearnedNoise(m *models.Mock, drift map[string][]string) *models.Mock {
	if m == nil || len(drift) == 0 {
		return m
	}
	cp := *m
	cp.Spec.ReqBodyNoise = MergeLearned(m.Spec.ReqBodyNoise, drift)
	meta := make(map[string]string, len(m.Spec.Metadata)+1)
	maps.Copy(meta, m.Spec.Metadata)
	paths := make([]string, 0, len(drift))
	for k := range drift {
		if t := strings.TrimSpace(k); t != "" {
			paths = append(paths, t)
		}
	}
	sort.Strings(paths)
	meta[AutoLearnedNoiseMetaKey] = models.MergeAutoLearnedNoiseStamp(meta[AutoLearnedNoiseMetaKey], models.EncodeAutoLearnedNoiseStamp(paths))
	cp.Spec.Metadata = meta
	return &cp
}

// HasStampedAutoLearnedNoise reports whether field is explicitly stamped in
// m.Spec.Metadata[AutoLearnedNoiseMetaKey] AND present in m.Spec.ReqBodyNoise.
// Never acts mock-wide: unstamped marks and unrelated fields return
// false so they keep full Step 1 + Step 2 checking in CI.
func HasStampedAutoLearnedNoise(m *models.Mock, field string) bool {
	if m == nil || len(m.Spec.Metadata) == 0 || len(m.Spec.ReqBodyNoise) == 0 {
		return false
	}
	raw := m.Spec.Metadata[AutoLearnedNoiseMetaKey]
	if raw == "" {
		return false
	}
	target := canonicalNoiseFieldKey(field)
	if target == "" {
		return false
	}
	stamped := false
	for _, p := range models.SplitAutoLearnedNoiseStamp(raw) {
		if canonicalNoiseFieldKey(p) == target {
			stamped = true
			break
		}
	}
	if !stamped {
		return false
	}
	for k := range m.Spec.ReqBodyNoise {
		if canonicalNoiseFieldKey(k) == target {
			return true
		}
	}
	return false
}

// IsForbiddenLearnField reports whether any segment or identifier token of
// path names a WHO, tenant/entity, credential, routing-key, table, path, or
// operation field that automatic noise learning must never mark.
func IsForbiddenLearnField(path string) bool {
	return IsWHOField(path) || pathMatchesFieldSet(path, true, true)
}

// IsForbiddenLearnFieldForKind applies IsForbiddenLearnField while permitting
// protocol-specific structural root wrappers that carry user payload fields
// beneath them (specifically Mongo OP_MSG's leading "body.cmd.<rest>" and
// "body.frames.<N>.cmd.<rest>" wrappers, while still blocking "body.cmd"
// itself and any nested "*.cmd" field).
func IsForbiddenLearnFieldForKind(kind models.Kind, path string) bool {
	if kind == models.Mongo {
		path = stripMongoCmdWrapper(path)
	}
	return IsWHOField(path) || pathMatchesFieldSet(path, true, true)
}

func stripMongoCmdWrapper(path string) string {
	segs := strings.Split(path, ".")
	if len(segs) < 2 {
		return path
	}
	idx := 0
	firstLower := strings.ToLower(strings.TrimSpace(segs[0]))
	if firstLower == "body" || firstLower == "request" || firstLower == "req" {
		idx = 1
	}
	if idx+1 < len(segs) && strings.EqualFold(strings.TrimSpace(segs[idx]), "frames") && isAllDigitsASCII(strings.TrimSpace(segs[idx+1])) {
		idx += 2
	}
	// Strip ONLY when "cmd" is the immediate wrapper and at least one payload
	// segment follows it (so leaf "body.cmd" and nested "body.cmd.filter.cmd"
	// remain blocked).
	if idx < len(segs)-1 && strings.EqualFold(strings.TrimSpace(segs[idx]), "cmd") {
		out := make([]string, 0, len(segs)-1)
		out = append(out, segs[:idx]...)
		out = append(out, segs[idx+1:]...)
		return strings.Join(out, ".")
	}
	return path
}

func isAllDigitsASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func pathMatchesFieldSet(path string, checkWHO, checkStructural bool) bool {
	if path == "" {
		return false
	}
	segs := strings.Split(path, ".")
	for i, rawSeg := range segs {
		seg := strings.TrimSpace(rawSeg)
		if seg == "" {
			continue
		}
		if idx := strings.IndexByte(seg, '['); idx >= 0 {
			seg = seg[:idx]
		}
		seg = strings.Trim(seg, "\"'` ")
		if seg == "" {
			continue
		}
		lower := strings.ToLower(seg)
		if lower == "body" || lower == "request" || lower == "req" || lower == "payload" || lower == "value" || lower == "data" {
			continue
		}
		norm := strings.ReplaceAll(lower, "-", "_")
		tokens := splitFieldNameTokens(seg)
		if checkWHO {
			if dynamicval.IsCredentialFieldName(lower) || dynamicval.IsCredentialHeader(lower) {
				return true
			}
			if _, ok := exactSegmentOnlyWHOSet[norm]; ok {
				return true
			}
			if _, ok := whoLearnFieldSet[norm]; ok {
				return true
			}
			if sing := singularizeFieldToken(norm); sing != norm {
				if _, ok := whoLearnFieldSet[sing]; ok {
					return true
				}
			}
			for _, tok := range tokens {
				if dynamicval.IsCredentialFieldName(tok) || dynamicval.IsCredentialHeader(tok) {
					return true
				}
				if _, ok := whoLearnFieldSet[tok]; ok {
					return true
				}
				if sing := singularizeFieldToken(tok); sing != tok {
					if dynamicval.IsCredentialFieldName(sing) || dynamicval.IsCredentialHeader(sing) {
						return true
					}
					if _, ok := whoLearnFieldSet[sing]; ok {
						return true
					}
				}
			}
		}
		if checkStructural {
			if matchesFieldWordSet(norm, tokens, routingStructuralLearnFieldSet) {
				return true
			}
			if !isIndexedVerbContainerSegment(segs, i) && matchesFieldWordSet(norm, tokens, verbStructuralLearnFieldSet) {
				return true
			}
		}
	}
	return false
}

func matchesFieldWordSet(norm string, tokens []string, set map[string]struct{}) bool {
	if _, ok := set[norm]; ok {
		return true
	}
	if sing := singularizeFieldToken(norm); sing != norm {
		if _, ok := set[sing]; ok {
			return true
		}
	}
	for _, tok := range tokens {
		if _, ok := set[tok]; ok {
			return true
		}
		if sing := singularizeFieldToken(tok); sing != tok {
			if _, ok := set[sing]; ok {
				return true
			}
		}
	}
	return false
}

// isIndexedVerbContainerSegment reports whether segs[i] is an exact plural
// verb list container (e.g. "actions.1.cells.2.value" or "operations[0].region")
// indexed by a valid array/digit index and followed by at least one substantive
// (non-index, non-bare-wrapper) child segment. Direct verb leaves, terminal
// wrappers ("actions.0.value"), 2D-digit tails ("actions.0.1"), non-digit
// brackets ("actions[x]"), and compound names ("user_actions", "key_ops")
// return false and remain denied.
func isIndexedVerbContainerSegment(segs []string, i int) bool {
	raw := strings.TrimSpace(segs[i])
	if raw == "" {
		return false
	}
	var base string
	var childStart int
	if idx := strings.IndexByte(raw, '['); idx >= 0 {
		if !strings.HasSuffix(raw, "]") {
			return false
		}
		inner := raw[idx+1 : len(raw)-1]
		if inner != "" && !isAllDigitsASCII(inner) {
			return false
		}
		base = strings.ToLower(strings.Trim(raw[:idx], "\"'` "))
		childStart = i + 1
	} else {
		base = strings.ToLower(strings.Trim(raw, "\"'` "))
		if i+1 >= len(segs) || !isAllDigitsASCII(strings.TrimSpace(segs[i+1])) {
			return false
		}
		childStart = i + 2
	}
	if _, ok := exactIndexedVerbContainers[base]; !ok {
		return false
	}
	if childStart >= len(segs) {
		return false
	}
	for j := childStart; j < len(segs); j++ {
		c := strings.TrimSpace(segs[j])
		if bIdx := strings.IndexByte(c, '['); bIdx >= 0 {
			c = c[:bIdx]
		}
		c = strings.ToLower(strings.Trim(c, "\"'` "))
		if c == "" || isAllDigitsASCII(c) {
			continue
		}
		if _, isBare := bareTerminalWrapperSegs[c]; isBare {
			continue
		}
		return true
	}
	return false
}

// splitFieldNameTokens splits a field segment on '-', '_', '/', ':' and ASCII
// camelCase boundaries (e.g. "tenantName" -> ["tenant","name"],
// "x-tenant-id" -> ["x","tenant","id"], "customer_name" -> ["customer","name"]).
func splitFieldNameTokens(seg string) []string {
	var out []string
	start := -1
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		isDelim := c == '_' || c == '-' || c == '/' || c == ':'
		if isDelim {
			if start >= 0 {
				out = append(out, strings.ToLower(seg[start:i]))
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		isUpper := c >= 'A' && c <= 'Z'
		prev := seg[i-1]
		prevLower := prev >= 'a' && prev <= 'z'
		prevDigit := prev >= '0' && prev <= '9'
		nextLower := i+1 < len(seg) && seg[i+1] >= 'a' && seg[i+1] <= 'z'
		prevUpper := prev >= 'A' && prev <= 'Z'
		if isUpper && (prevLower || prevDigit || (prevUpper && nextLower)) {
			out = append(out, strings.ToLower(seg[start:i]))
			start = i
		}
	}
	if start >= 0 {
		out = append(out, strings.ToLower(seg[start:]))
	}
	return out
}

// singularizeFieldToken normalizes common English plural field tokens
// (e.g. "customers" -> "customer", "tenants" -> "tenant", "companies" -> "company",
// "entities" -> "entity") so list/array WHO fields are never missed.
func singularizeFieldToken(tok string) string {
	if len(tok) <= 3 {
		return tok
	}
	if strings.HasSuffix(tok, "ies") && len(tok) > 4 {
		return tok[:len(tok)-3] + "y"
	}
	if strings.HasSuffix(tok, "ss") || strings.HasSuffix(tok, "us") || strings.HasSuffix(tok, "is") {
		return tok
	}
	if strings.HasSuffix(tok, "s") {
		return tok[:len(tok)-1]
	}
	return tok
}

// filterUnmaskedPairs drops masked elements (checking both wildcard and concrete
// indexed paths against keployPIIFields/Mock.Noise) and drops unchanged array
// elements (rv == lv) regardless of whether any mask metadata is present, so
// equal sibling values never trigger false swap or known-origin refusals.
// anyMasked reports whether at least one element on this path was masked.
func filterUnmaskedPairs(rpm *RequestPlaceMatcher, rawPath, normPath string, recEntries, liveEntries []jsonLeafEntry) (uRec, uLive, uConcrete []string, anyMasked, allMasked bool) {
	hasMask := rpm != nil && rpm.hasAnyMaskMeta
	maybeMasked := hasMask && (rpm.maybePIIMaskedPlace(normPath) || (rawPath != normPath && rpm.maybePIIMaskedPlace(rawPath)))
	isMasked := func(concretePath, rv string) bool {
		if !hasMask {
			return false
		}
		if rpm.IsPlaceMasked(normPath, rv) || (rawPath != normPath && rpm.IsPlaceMasked(rawPath, rv)) {
			return true
		}
		if concretePath != "" {
			if rpm.IsPlaceMasked("body."+concretePath, rv) || rpm.IsPlaceMasked(concretePath, rv) {
				return true
			}
		}
		return false
	}
	if len(recEntries) == len(liveEntries) {
		for i, re := range recEntries {
			le := liveEntries[i]
			if isMasked(re.concretePath, re.val) {
				anyMasked = true
				continue
			}
			if re.val == le.val {
				continue
			}
			uRec = append(uRec, re.val)
			uLive = append(uLive, le.val)
			uConcrete = append(uConcrete, re.concretePath)
		}
		if maybeMasked {
			anyMasked = true
		}
		if len(uRec) == 0 {
			if anyMasked {
				return nil, nil, nil, true, true
			}
			return leafEntryValues(recEntries), leafEntryValues(liveEntries), leafEntryConcretePaths(recEntries), false, false
		}
		return uRec, uLive, uConcrete, anyMasked, false
	}
	for _, re := range recEntries {
		if isMasked(re.concretePath, re.val) {
			anyMasked = true
			continue
		}
		uRec = append(uRec, re.val)
		uConcrete = append(uConcrete, re.concretePath)
	}
	if maybeMasked {
		anyMasked = true
	}
	if len(uRec) == 0 {
		return nil, nil, nil, anyMasked, true
	}
	return uRec, leafEntryValues(liveEntries), uConcrete, anyMasked, false
}

// unreportedJSONLeafDiffs cross-checks every concrete JSON leaf between
// recIdx and liveIdx (both values and scalar JSON types) so any array-element
// difference, removed/added field, scalar type change ("5" vs 5, null vs ""),
// or ambiguous concrete key collision (a.b vs a:{b}, k[0] vs k:[...]) fails
// closed or is surfaced for full guard evaluation.
func unreportedJSONLeafDiffs(recIdx, liveIdx *jsonLeafIndex, existing []string, stored, userNoise map[string][]string) ([]string, bool) {
	if recIdx == nil || liveIdx == nil {
		return nil, false
	}
	if recIdx.concreteAmbiguous || liveIdx.concreteAmbiguous {
		return nil, true
	}
	seen := make(map[string]struct{}, len(existing)*2)
	for _, p := range existing {
		seen[p] = struct{}{}
		if !strings.HasPrefix(p, "body.") {
			seen["body."+p] = struct{}{}
		}
	}
	extraSet := make(map[string]struct{})
	for k, re := range recIdx.concrete {
		le, ok := liveIdx.concrete[k]
		if !ok {
			return nil, true
		}
		if re.typ != le.typ || re.structShape != le.structShape {
			return nil, true
		}
		if re.val == le.val {
			continue
		}
		bodyWild := "body." + re.wildPath
		if _, has := seen[bodyWild]; has {
			continue
		}
		if noiseMapContainsPath(stored, bodyWild) || noiseMapContainsPath(userNoise, bodyWild) {
			continue
		}
		extraSet[bodyWild] = struct{}{}
	}
	for k := range liveIdx.concrete {
		if _, ok := recIdx.concrete[k]; !ok {
			return nil, true
		}
	}
	if len(extraSet) == 0 {
		return nil, false
	}
	extra := make([]string, 0, len(extraSet))
	for p := range extraSet {
		extra = append(extra, p)
	}
	sort.Strings(extra)
	return extra, false
}

// LooksLikeIDValue reports whether v looks like an identifier (contains an
// ASCII digit, '@', UUID shape, or phone shape). Plain words such as "eu",
// "us", "ap", "acme", "globex", "paid", "shipped" return false.
func LooksLikeIDValue(v string) bool {
	s := strings.TrimSpace(v)
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || c == '@' {
			return true
		}
	}
	if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
		compact := s[:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
		if isAllHexASCII(compact) {
			return true
		}
	}
	if len(s) == 32 && isAllHexASCII(s) {
		return true
	}
	return false
}

type learnNoticeKey struct {
	setGen   uint64
	kind     models.Kind
	shapeKey string
	fields   string
}

var (
	learnNoticeMu   sync.Mutex
	learnNoticeSeen = make(map[learnNoticeKey]struct{})
)

func noteLearnNoticeSeen(key learnNoticeKey) bool {
	learnNoticeMu.Lock()
	defer learnNoticeMu.Unlock()
	if len(learnNoticeSeen) >= maxLearnNoticesCap {
		clear(learnNoticeSeen)
	}
	_, dup := learnNoticeSeen[key]
	if !dup {
		learnNoticeSeen[key] = struct{}{}
	}
	return dup
}

// EmitLearnNoticeOnce logs ONE Warn notice per (setGen, kind, shapeKey, fields)
// naming the learned mock and saved field paths, and Debug on repeats.
func EmitLearnNoticeOnce(logger *zap.Logger, setGen uint64, kind models.Kind, shapeKey, mockName string, paths []string) {
	if logger == nil || len(paths) == 0 {
		return
	}
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	key := learnNoticeKey{
		setGen:   setGen,
		kind:     kind,
		shapeKey: shapeKey,
		fields:   strings.Join(sorted, ","),
	}
	dup := noteLearnNoticeSeen(key)

	msg := "mock-noise-detection: learned volatile field(s) onto recording"
	fields := []zap.Field{
		zap.String("kind", string(kind)),
		zap.String("mock", mockName),
		zap.Strings("fields", sorted),
	}
	if !dup {
		logger.Warn(msg, fields...)
		return
	}
	if ce := logger.Check(zap.DebugLevel, msg); ce != nil {
		ce.Write(fields...)
	}
}

// ResetLearnNoticesForTest clears the bounded per-set notice dedup cache.
func ResetLearnNoticesForTest() {
	learnNoticeMu.Lock()
	defer learnNoticeMu.Unlock()
	clear(learnNoticeSeen)
}

// exactSegmentOnlyWHOSet holds short WHO/auth abbreviations that match only
// when they are the entire normalized segment (avoiding false positives on
// compound names such as timestamp_ns, elapsed_ns, sub_region, pin_count).
var exactSegmentOnlyWHOSet = map[string]struct{}{
	"ns": {}, "sub": {}, "sig": {}, "pin": {}, "sid": {}, "uid": {},
}

var whoLearnFieldSet = map[string]struct{}{
	// WHO / auth / identity / entity nouns.
	"who": {}, "user": {}, "userid": {}, "user_id": {}, "username": {}, "user_name": {},
	"login": {}, "login_id": {}, "auth": {}, "authid": {}, "auth_id": {},
	"actor": {}, "actorid": {}, "actor_id": {}, "caller": {}, "identity": {}, "principal": {},
	"subject": {}, "session_user": {}, "current_user": {},
	"tenant": {}, "tenantid": {}, "tenant_id": {},
	"customer": {}, "customerid": {}, "customer_id": {}, "cust": {}, "custid": {}, "cust_id": {},
	"org": {}, "orgid": {}, "org_id": {}, "organization": {}, "organization_id": {}, "organisation": {}, "organisation_id": {},
	"company": {}, "companyid": {}, "company_id": {}, "corp": {}, "corporation": {},
	"account": {}, "accountid": {}, "account_id": {}, "account_ref": {}, "acct": {}, "acctid": {}, "acct_id": {},
	"entity": {}, "party": {}, "counterparty": {}, "holder": {}, "profile": {},
	"workspace": {}, "workspaceid": {}, "workspace_id": {},
	"client": {}, "clientid": {}, "client_id": {},
	"merchant": {}, "merchantid": {}, "merchant_id": {},
	"partner": {}, "partnerid": {}, "partner_id": {},
	"owner": {}, "ownerid": {}, "owner_id": {},
	"member": {}, "memberid": {}, "member_id": {},
	"project": {}, "projectid": {}, "project_id": {},
	"namespace": {}, "team": {}, "teamid": {}, "team_id": {},
	"group": {}, "groupid": {}, "group_id": {}, "realm": {},
	"shop": {}, "shopid": {}, "shop_id": {}, "store": {}, "storeid": {}, "store_id": {}, "branch": {}, "branch_id": {},
	"seller": {}, "seller_id": {}, "buyer": {}, "buyer_id": {}, "vendor": {}, "vendor_id": {},
	"payer": {}, "payer_id": {}, "payee": {}, "payee_id": {},
	"recipient": {}, "recipient_id": {}, "sender": {}, "sender_id": {},
	"subscriber": {}, "subscriber_id": {}, "brand": {}, "brand_id": {}, "slug": {},
	"email": {}, "e_mail": {}, "phone": {}, "phone_number": {}, "phonenumber": {}, "ssn": {},
	"role": {}, "roles": {}, "role_id": {}, "scope": {}, "scopes": {}, "permission": {}, "permissions": {}, "assertion": {},
	"credential": {}, "credentials": {}, "password": {}, "passwd": {}, "passphrase": {},
	"secret": {}, "api_key": {}, "apikey": {}, "private_key": {},
	"token": {}, "access_token": {}, "refresh_token": {}, "id_token": {}, "auth_token": {},
	"session": {}, "session_id": {}, "sessionid": {}, "cookie": {}, "bearer": {}, "authorization": {},
	"signature": {}, "hmac": {}, "otp": {},
	"x_amz_signature": {}, "x_amz_credential": {}, "x_amz_security_token": {},
}

// routingStructuralLearnFieldSet holds identity/routing nouns that remain
// forbidden at EVERY path level (including indexed list containers).
var routingStructuralLearnFieldSet = map[string]struct{}{
	"table": {}, "table_name": {}, "tablename": {}, "schema": {}, "database": {}, "db": {}, "collection": {},
	"key": {}, "keyspace": {}, "bucket": {}, "topic": {}, "queue": {}, "queue_url": {}, "queueurl": {}, "queue_name": {}, "queuename": {},
	"path": {}, "znode": {}, "url": {}, "uri": {}, "endpoint": {}, "route": {},
	"acl": {}, "flags": {}, "messagegroupid": {}, "message_group_id": {}, "messagededuplicationid": {}, "message_deduplication_id": {}, "receipthandle": {}, "receipt_handle": {},
}

// verbStructuralLearnFieldSet holds verb/operation nouns that are forbidden as
// leaf/direct fields and compound names, but exempt when serving solely as an
// exact indexed list container with a substantive child segment.
var verbStructuralLearnFieldSet = map[string]struct{}{
	"method": {}, "operation": {}, "op": {}, "ops": {}, "opcode": {}, "command": {}, "cmd": {}, "cmds": {}, "action": {},
}

var exactIndexedVerbContainers = map[string]struct{}{
	"actions": {}, "operations": {}, "ops": {}, "opcodes": {}, "commands": {}, "cmds": {}, "methods": {},
}

var bareTerminalWrapperSegs = map[string]struct{}{
	"value": {}, "val": {}, "data": {}, "payload": {}, "body": {}, "item": {}, "entry": {}, "request": {}, "req": {},
}

func isAllHexASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

func canonicalNoiseFieldKey(field string) string {
	s := strings.ToLower(strings.TrimSpace(field))
	for _, pref := range []string{"req:", "req.", "request."} {
		if after, ok := strings.CutPrefix(s, pref); ok {
			s = after
			break
		}
	}
	for _, pref := range []string{"body:", "body."} {
		if after, ok := strings.CutPrefix(s, pref); ok {
			s = after
			break
		}
	}
	return strings.Trim(s, ".")
}

func noiseMapContainsPath(m map[string][]string, path string) bool {
	if len(m) == 0 {
		return false
	}
	if _, ok := m[path]; ok {
		return true
	}
	target := canonicalNoiseFieldKey(path)
	for k := range m {
		if canonicalNoiseFieldKey(k) == target {
			return true
		}
	}
	return false
}

func isRawJSONContainerBytes(b []byte) bool {
	s := bytes.TrimSpace(b)
	return len(s) >= 2 && ((s[0] == '{' && s[len(s)-1] == '}') || (s[0] == '[' && s[len(s)-1] == ']')) && json.Valid(s)
}

func decodeEncodedJSONContainerDetailed(v string) (decoded []byte, found bool, depthExceeded bool) {
	const maxLayers = 3
	cur := strings.TrimSpace(v)
	if len(cur) < 2 || len(cur) > maxLearnValueBytes {
		return nil, false, false
	}
	if isRawJSONContainerBytes([]byte(cur)) {
		return []byte(cur), true, false
	}
	for layer := 0; layer < maxLayers; layer++ {
		nextBytes, ok := decodeSingleEncodedLayer(cur)
		if !ok || len(nextBytes) < 2 || len(nextBytes) > maxLearnValueBytes {
			return nil, false, false
		}
		if isRawJSONContainerBytes(nextBytes) {
			return nextBytes, true, false
		}
		if !utf8.Valid(nextBytes) {
			return nil, false, false
		}
		next := strings.TrimSpace(string(nextBytes))
		if next == "" || next == cur {
			return nil, false, false
		}
		cur = next
	}
	if _, stillEncoded := decodeSingleEncodedLayer(cur); stillEncoded {
		return nil, false, true
	}
	return nil, false, false
}

func decodeSingleEncodedLayer(s string) ([]byte, bool) {
	if len(s) < 3 || len(s) > maxLearnValueBytes {
		return nil, false
	}
	lower := strings.ToLower(s)

	hexCand := s
	hasHexPrefix := false
	switch {
	case strings.HasPrefix(lower, "hex:"):
		hexCand = strings.TrimSpace(s[4:])
		hasHexPrefix = true
	case strings.HasPrefix(lower, "0x"):
		hexCand = strings.TrimSpace(s[2:])
		hasHexPrefix = true
	}
	compactHex := stripASCIISeparators(hexCand, true)
	if len(compactHex) >= 4 && len(compactHex)%2 == 0 && len(compactHex) <= maxLearnValueBytes*2 && isAllHexASCII(compactHex) {
		if hasHexPrefix || hexStartsWithPrintableASCII(compactHex) {
			if decoded, err := hex.DecodeString(compactHex); err == nil && len(decoded) >= 2 {
				return decoded, true
			}
		}
	}

	b64Cand := s
	switch {
	case strings.HasPrefix(lower, "base64:"):
		b64Cand = strings.TrimSpace(s[7:])
	case strings.HasPrefix(lower, "b64:"):
		b64Cand = strings.TrimSpace(s[4:])
	}
	compactB64 := stripASCIISeparators(b64Cand, false)
	if len(compactB64) >= 3 && isBase64AlphabetASCII(compactB64) {
		unpadded := compactB64
		for trimN := 0; trimN < 2 && strings.HasSuffix(unpadded, "="); trimN++ {
			unpadded = unpadded[:len(unpadded)-1]
		}
		if len(unpadded) >= 3 && len(unpadded)%4 != 1 && !strings.Contains(unpadded, "=") {
			for _, pair := range []struct {
				enc *base64.Encoding
				in  string
			}{
				{base64.StdEncoding, compactB64},
				{base64.RawStdEncoding, unpadded},
				{base64.URLEncoding, compactB64},
				{base64.RawURLEncoding, unpadded},
			} {
				if decoded, err := pair.enc.DecodeString(pair.in); err == nil && len(decoded) >= 2 {
					return decoded, true
				}
			}
		}
	}
	return nil, false
}

func stripASCIISeparators(s string, allowColon bool) string {
	hasSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || (allowColon && c == ':') {
			hasSep = true
			break
		}
	}
	if !hasSep {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || (allowColon && c == ':') {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hexStartsWithPrintableASCII(compactHex string) bool {
	if len(compactHex) < 4 {
		return false
	}
	b, err := hex.DecodeString(compactHex[:2])
	if err != nil || len(b) != 1 {
		return false
	}
	c := b[0]
	return (c >= 0x20 && c <= 0x7E) || c == '\t' || c == '\r' || c == '\n'
}

func isBase64AlphabetASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '-' || c == '_' || c == '=' {
			continue
		}
		return false
	}
	return true
}

func isJSONContainerValue(v string) bool {
	_, found, depthExceeded := decodeEncodedJSONContainerDetailed(v)
	return found || depthExceeded
}

func isUnsafeLearnValuePart(v string) bool {
	s := strings.TrimSpace(v)
	if len(s) >= 20 && strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2 {
		return true
	}
	if isJSONContainerValue(s) {
		return true
	}
	upper := strings.ToUpper(s)
	if strings.Contains(upper, "[REDACTED") || strings.Contains(upper, "KEPLOY_REDACTED") {
		return true
	}
	return false
}

func isUnsafeLearnValue(v string) bool {
	if len(v) > maxLearnValueBytes || !utf8.ValidString(v) {
		return true
	}
	if isUnsafeLearnValuePart(v) {
		return true
	}
	if strings.IndexByte(v, 0) >= 0 {
		for _, part := range strings.Split(v, "\x00") {
			if isUnsafeLearnValuePart(part) {
				return true
			}
		}
	}
	return false
}

func allLeafEntriesEqual(recEntries, liveEntries []jsonLeafEntry) bool {
	if len(recEntries) != len(liveEntries) {
		return false
	}
	for i := range recEntries {
		if recEntries[i].val != liveEntries[i].val {
			return false
		}
	}
	return true
}

func hasIntraListSwap(recIdx, liveIdx *jsonLeafIndex, rawPath, normPath string) bool {
	recEntries, okR := lookupLeafEntries(recIdx, rawPath, normPath)
	liveEntries, okL := lookupLeafEntries(liveIdx, rawPath, normPath)
	if !okR || !okL || len(recEntries) <= 1 || len(recEntries) != len(liveEntries) {
		return false
	}
	recCounts := make(map[string]int, len(recEntries))
	for i := range recEntries {
		if rv := strings.ToLower(strings.TrimSpace(recEntries[i].val)); rv != "" {
			recCounts[rv]++
		}
	}
	for i := range recEntries {
		if recEntries[i].val == liveEntries[i].val {
			continue
		}
		lv := strings.ToLower(strings.TrimSpace(liveEntries[i].val))
		if lv == "" {
			continue
		}
		cnt := recCounts[lv]
		if cnt == 0 {
			continue
		}
		rv := strings.ToLower(strings.TrimSpace(recEntries[i].val))
		if cnt > 1 || rv != lv {
			return true
		}
	}
	return false
}

func learnValueForms(v string) []string {
	norm := strings.TrimSpace(v)
	if norm == "" {
		return nil
	}
	lower := strings.ToLower(norm)
	out := []string{norm}
	if lower != norm {
		out = append(out, lower)
	}
	if len(lower) == 36 && lower[8] == '-' && lower[13] == '-' && lower[18] == '-' && lower[23] == '-' {
		compact := lower[:8] + lower[9:13] + lower[14:18] + lower[19:23] + lower[24:]
		if isAllHexASCII(compact) {
			out = append(out, compact)
		}
	}
	return out
}

func isStep1KnownOrigin(opts dynamicval.Options, inbound *dynamicval.KnownSet, chosenAt time.Time, fieldPath, val string) bool {
	forms := learnValueForms(val)
	if len(forms) == 0 {
		return false
	}
	leaf := fieldPath
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	ansAt := chosenAt
	if ansAt.IsZero() {
		ansAt = opts.RecordedAt
	}
	for _, f := range forms {
		if opts.IsKnownValueAt != nil {
			if opts.IsKnownValueAt(f, chosenAt) {
				return true
			}
		} else if opts.IsKnownValue != nil && opts.IsKnownValue(f) {
			return true
		}
		if opts.WasAnsweredBefore != nil && !ansAt.IsZero() && opts.WasAnsweredBefore(f, ansAt) {
			return true
		}
		if opts.IsKnownWordOrPhrase != nil && opts.IsKnownWordOrPhrase(f) {
			return true
		}
		if opts.WasAnsweredWordBefore != nil && opts.WasAnsweredWordBefore(f, ansAt) {
			return true
		}
		if opts.IsInboundFieldValue != nil {
			if opts.IsInboundFieldValue(fieldPath, f) || (leaf != "" && leaf != fieldPath && opts.IsInboundFieldValue(leaf, f)) {
				return true
			}
		}
		if inbound != nil {
			if inbound.FromOutside(f) || inbound.HasOutsideWordOrPhrase(f) || inbound.HasAnyInboundFieldValue(f) ||
				inbound.HasInboundFieldValue(fieldPath, f) || (leaf != "" && leaf != fieldPath && inbound.HasInboundFieldValue(leaf, f)) {
				return true
			}
		}
	}
	return false
}

func isKnownInOtherRecording(opts dynamicval.Options, knownInOther func(string, string) bool, chosenMock, val string) bool {
	forms := learnValueForms(val)
	if len(forms) == 0 {
		return false
	}
	for _, f := range forms {
		if knownInOther != nil && knownInOther(chosenMock, f) {
			return true
		}
		if opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(f) {
			return true
		}
	}
	return false
}

func isValKnownInOther(knownInOther func(string, string) bool, chosenMock, val string) bool {
	for _, f := range learnValueForms(val) {
		if knownInOther(chosenMock, f) {
			return true
		}
	}
	return false
}

func isSwappedWithOtherPosition(otherVals map[string]string, recIdx *jsonLeafIndex, rawPath, normPath, elemConcretePath, liveVal string) bool {
	liveNorm := strings.ToLower(strings.TrimSpace(liveVal))
	if liveNorm == "" {
		return false
	}
	canonRaw := canonicalNoiseFieldKey(rawPath)
	canonNorm := canonicalNoiseFieldKey(normPath)
	elemConcreteLower := strings.ToLower(strings.TrimSpace(elemConcretePath))
	for k, v := range otherVals {
		ck := canonicalNoiseFieldKey(k)
		if ck == canonRaw || ck == canonNorm {
			continue
		}
		if strings.ToLower(strings.TrimSpace(v)) == liveNorm {
			return true
		}
	}
	if recIdx != nil {
		for k, entry := range recIdx.concrete {
			kl := strings.ToLower(k)
			ck := canonicalNoiseFieldKey(k)
			if elemConcreteLower != "" {
				if kl == elemConcreteLower {
					continue
				}
			} else if kl == canonRaw || kl == canonNorm || ck == canonRaw || ck == canonNorm {
				continue
			}
			if strings.ToLower(strings.TrimSpace(entry.val)) == liveNorm {
				return true
			}
		}
		for k, entries := range recIdx.wildcard {
			kl := strings.ToLower(k)
			ck := canonicalNoiseFieldKey(k)
			if kl == canonRaw || kl == canonNorm || ck == canonRaw || ck == canonNorm {
				continue
			}
			for _, entry := range entries {
				el := strings.ToLower(entry.concretePath)
				if elemConcreteLower != "" && el == elemConcreteLower {
					continue
				}
				if strings.ToLower(strings.TrimSpace(entry.val)) == liveNorm {
					return true
				}
			}
		}
	}
	return false
}

func allPairsExempt(fn func(*models.Mock, string, string, string) bool, cand *models.Mock, normPath string, recVals, liveVals []string) bool {
	if len(recVals) == 0 || len(liveVals) == 0 {
		return false
	}
	if len(recVals) == len(liveVals) {
		for i := range recVals {
			if !fn(cand, normPath, recVals[i], liveVals[i]) {
				return false
			}
		}
		return true
	}
	for _, rv := range recVals {
		for _, lv := range liveVals {
			if !fn(cand, normPath, rv, lv) {
				return false
			}
		}
	}
	return true
}

func anyPairRefusedByStep2(fn func(*models.Mock, string, string, string) bool, cand *models.Mock, normPath string, recVals, liveVals []string) bool {
	if len(recVals) == 0 || len(liveVals) == 0 {
		return true
	}
	if len(recVals) == len(liveVals) {
		for i := range recVals {
			if fn(cand, normPath, recVals[i], liveVals[i]) {
				return true
			}
		}
		return false
	}
	for _, rv := range recVals {
		for _, lv := range liveVals {
			if fn(cand, normPath, rv, lv) {
				return true
			}
		}
	}
	return false
}

func leafEntryValues(entries []jsonLeafEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.val
	}
	return out
}

func leafEntryConcretePaths(entries []jsonLeafEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.concretePath
	}
	return out
}

func lookupLeafEntries(idx *jsonLeafIndex, rawPath, normPath string) ([]jsonLeafEntry, bool) {
	if idx == nil {
		return nil, false
	}
	lookupOne := func(p string) (entries []jsonLeafEntry, ambiguous bool, ok bool) {
		key := strings.TrimPrefix(p, "body.")
		if key == "" {
			return nil, false, false
		}
		// Rule (b)/(d): an ambiguous path text (produced by two distinct places
		// in the body, e.g. literal "k[]" beside array "k" or colliding
		// wildcard templates) fails closed immediately without fallback.
		if idx.isAmbiguous(key) || idx.isAmbiguous(p) {
			return nil, true, false
		}
		if e, exists := idx.concrete[key]; exists {
			return []jsonLeafEntry{e}, false, true
		}
		if es, exists := idx.wildcard[key]; exists && len(es) > 0 {
			return es, false, true
		}
		return nil, false, false
	}
	es, amb, ok := lookupOne(rawPath)
	if amb {
		return nil, false
	}
	if normPath != rawPath {
		normKey := strings.TrimPrefix(normPath, "body.")
		if idx.isAmbiguous(normPath) || idx.isAmbiguous(normKey) {
			return nil, false
		}
	}
	if ok {
		return es, true
	}
	if normPath != rawPath {
		es2, amb2, ok2 := lookupOne(normPath)
		if amb2 || !ok2 {
			return nil, false
		}
		return es2, true
	}
	return nil, false
}

func extractJSONLeafIndex(raw []byte) (*jsonLeafIndex, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	idx := &jsonLeafIndex{
		concrete:   make(map[string]jsonLeafEntry),
		wildcard:   make(map[string][]jsonLeafEntry),
		wildShapes: make(map[string]string),
	}
	if !walkJSONLeaves(doc, "", "", "", false, 0, idx) {
		return nil, false
	}
	return idx, true
}

func appendLeafEntry(idx *jsonLeafIndex, concretePath, wildPath, structShape string, hasArray bool, val, typ string) bool {
	if len(idx.concrete) >= maxLearnJSONLeaves {
		return false
	}
	if prev, dup := idx.concrete[concretePath]; dup {
		idx.concreteAmbiguous = true
		idx.markAmbiguous(concretePath)
		idx.markAmbiguous(wildPath)
		idx.markAmbiguous(prev.wildPath)
	}
	if _, existsInWild := idx.wildcard[concretePath]; existsInWild {
		idx.markAmbiguous(concretePath)
	}
	if hasArray {
		if _, existsInConcrete := idx.concrete[wildPath]; existsInConcrete {
			idx.markAmbiguous(wildPath)
		}
		if prevShape, hasShape := idx.wildShapes[wildPath]; hasShape {
			if prevShape != structShape {
				idx.markAmbiguous(wildPath)
			}
		} else {
			idx.wildShapes[wildPath] = structShape
		}
	}
	e := jsonLeafEntry{
		concretePath: concretePath,
		wildPath:     wildPath,
		structShape:  structShape,
		val:          val,
		typ:          typ,
	}
	idx.concrete[concretePath] = e
	if hasArray {
		idx.wildcard[wildPath] = append(idx.wildcard[wildPath], e)
	}
	return true
}

func walkJSONLeaves(v any, concretePrefix, wildPrefix, shapePrefix string, hasArray bool, depth int, idx *jsonLeafIndex) bool {
	if depth > maxLearnJSONDepth {
		return false
	}
	switch tv := v.(type) {
	case map[string]any:
		if len(tv) == 0 && concretePrefix != "" {
			return appendLeafEntry(idx, concretePrefix, wildPrefix, shapePrefix, hasArray, "", "empty_map")
		}
		keys := make([]string, 0, len(tv))
		for k := range tv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := tv[k]
			nextC := k
			nextW := k
			if concretePrefix != "" {
				nextC = concretePrefix + "." + k
				nextW = wildPrefix + "." + k
			}
			nextS := shapePrefix + "K" + strconv.Itoa(len(k)) + ":" + k + ";"
			if !walkJSONLeaves(child, nextC, nextW, nextS, hasArray, depth+1, idx) {
				return false
			}
		}
	case []any:
		if len(tv) == 0 && concretePrefix != "" {
			return appendLeafEntry(idx, concretePrefix, wildPrefix, shapePrefix, hasArray, "", "empty_array")
		}
		nextW := wildPrefix + "[]"
		nextS := shapePrefix + "A;"
		for i, child := range tv {
			nextC := concretePrefix + "[" + strconv.Itoa(i) + "]"
			if !walkJSONLeaves(child, nextC, nextW, nextS, true, depth+1, idx) {
				return false
			}
		}
	case string:
		if concretePrefix != "" {
			return appendLeafEntry(idx, concretePrefix, wildPrefix, shapePrefix, hasArray, tv, "string")
		}
	case json.Number:
		if concretePrefix != "" {
			return appendLeafEntry(idx, concretePrefix, wildPrefix, shapePrefix, hasArray, tv.String(), "number")
		}
	case bool:
		if concretePrefix != "" {
			return appendLeafEntry(idx, concretePrefix, wildPrefix, shapePrefix, hasArray, strconv.FormatBool(tv), "bool")
		}
	case nil:
		if concretePrefix != "" {
			return appendLeafEntry(idx, concretePrefix, wildPrefix, shapePrefix, hasArray, "", "null")
		}
	}
	return true
}
