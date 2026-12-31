package whokit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
)

type mutFault uint8

const (
	mutNone mutFault = iota
	mutWholeFalseCachesPartial
	mutLoadErrorHardRefuses
	mutReStreamsAfterVisitorStop
	mutSkipsCorruptRecordingAsComplete
	mutUnboundedLiveDecodeOver4MiB
	mutHardRefusesWhenIndexIncomplete
	mutCollapsesDistinctShapes
	mutSplitsEquivalentShapes
	mutIgnoresCacheNamespace
	mutRawPayloadInShapeKey
	mutNoSingleflight200Builds
	mutWaiterPoisonDropsPIIMeta
	mutCancelWaiterPoisonsPeers
	mutIgnoresRestageMidBuild
	mutIgnoresRulesGenBump
	mutIgnoresResetAndClose
	mutEvictionDesyncsSideCache
	mutCaller1RestrictedViewLeaks
	mutNeverRefusesUnknownWHO
	mutStealsWrongCustomerOrSharedCursor
	mutFastRefusesMaskedOrRedactedOrVars
	mutRefusesDeliveredFake
	mutIgnoresUserOrReqBodyNoise
	mutRefusesDynamicUUIDOrInbound
	mutCollapsesDupJSONOrFloat53
	mutPassesNarrowedSliceToDecisionS3
	mutServesExcludedOrHiddenOrUnclear
	mutRefusesOrdspanOpenTestWrite
	mutFormBDivergesFromFormA
	mutTakesAwayRightAnswerWithoutDriver
	mutScale30kExcessLoadsPerAnswer
	mutScale30kCopiesListPerCaller
	mutRefusesAppMadeUUIDInOpenTest
	mutReqBodyNoiseDisablesIndex
	mutStartServe300BuildsPerCaller
	mutStartServeServesWrongWHOOnKeyHit
	mutStartServeAcceptsUnreadableWHO
	mutStartServeAmbiguousDoesNotFallbackOnce
	mutRefusesWhenShapeHasMaskedOrCutWHO
	mutStartServeCounterRulesOutCustomer
	mutStartServeNothingFitsRebuildsPerCaller
	mutStartServeCapsAt64MissesLastOf2000
	mutRow31ServesUnrecordedCMaskedEmail
	mutRow31ServesUnrecordedCMaskedCustomPattern
	mutRow31RefusesMaskedConstantNotInInbound
	mutRow32MaskedEmailIgnoresEqualFirstServesAForB
	mutRow32EqualFirst200CallersSwapsOrder
	mutRow31NoRealEntryAdapter
	mutRow31SkipsOpenLargeDoor
	mutRow31SkipsPauseBetweenDoor
	mutRow31SkipsBeforeFirstTestDoor
	mutRow31SkipsClosestFallbackDoor
	mutRow32SkipsDoorEqualFirst
)

// refMockPayload is the protocol-neutral payload stored inside *models.Mock
// by the reference adapter's BuildMock.
type refMockPayload struct {
	Spec MockSpec
}

type refCacheEntry struct {
	complete     bool
	unclear      bool
	whoValues    map[string]map[string]struct{} // fieldPath -> recorded clear values
	maskedPlaces map[string]struct{}            // fieldPaths exempt via PII/noise (baked at build)
	byEmail      map[string][]*models.Mock      // O(1) narrowed lookup by email (immutable)
	mockNames    []string
}

type refFlight struct {
	done  chan struct{}
	entry *refCacheEntry
	err   error
}

type refSession struct {
	mu        sync.Mutex
	gen       uint64
	rulesGen  uint64
	cache     map[string]*refCacheEntry
	sideMeta  map[string]map[string]struct{} // used only by mutEvictionDesyncsSideCache
	order     []string
	flights   map[string]*refFlight
	cursors   map[string]int // per-customer read cursor
	sharedCur int            // used only by mutStealsWrongCustomerOrSharedCursor
	startIdx  map[string][]*models.Mock
	startFl   *refFlight
}

func newRefSession() *refSession {
	return &refSession{
		cache:    make(map[string]*refCacheEntry),
		sideMeta: make(map[string]map[string]struct{}),
		flights:  make(map[string]*refFlight),
		cursors:  make(map[string]int),
	}
}

type refHarness struct {
	fault    mutFault
	mu       sync.Mutex
	sessions map[string]*refSession
	waves    map[string]*waveCounters
	payloads map[*models.Mock]*refMockPayload
}

type waveCounters struct {
	builds     atomic.Int64
	warmLoads  atomic.Int64
	loads      atomic.Int64
	listCopies atomic.Int64
}

func newRefHarness(fault mutFault) *refHarness {
	return &refHarness{
		fault:    fault,
		sessions: make(map[string]*refSession),
		waves:    make(map[string]*waveCounters),
		payloads: make(map[*models.Mock]*refMockPayload),
	}
}

func (h *refHarness) session(id string) *refSession {
	if id == "" {
		return newRefSession()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[id]
	if !ok {
		s = newRefSession()
		h.sessions[id] = s
	}
	return s
}

func (h *refHarness) wave(id string) *waveCounters {
	if id == "" {
		return &waveCounters{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	w, ok := h.waves[id]
	if !ok {
		w = &waveCounters{}
		h.waves[id] = w
	}
	return w
}

func (h *refHarness) adapter() Adapter {
	execFn := func(_ *testing.T, sc Scenario) Outcome {
		return h.execute(sc)
	}
	var realExecFn func(_ *testing.T, sc Scenario) Outcome
	if h.fault != mutRow31NoRealEntryAdapter {
		realExecFn = execFn
	}
	return Adapter{
		Kind:                models.GENERIC,
		SupportsReadRefusal: true,
		SupportsStartServe:  true,
		Forms: func() []string {
			return []string{"form_a", "form_b"}
		},
		FieldPath: func(_, leaf string) string {
			return "body." + leaf
		},
		ColdWaveStats: func(waveID string) (int64, int64) {
			w := h.wave(waveID)
			return w.builds.Load(), w.warmLoads.Load()
		},
		ScaleWaveStats: func(waveID string) (int64, int64, int64) {
			w := h.wave(waveID)
			return w.builds.Load(), w.loads.Load(), w.listCopies.Load()
		},
		BuildMock: func(_ *testing.T, spec MockSpec) *models.Mock {
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    spec.Name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					Metadata: spec.Metadata,
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime: spec.Lifetime,
				},
			}
			h.mu.Lock()
			h.payloads[m] = &refMockPayload{Spec: spec}
			h.mu.Unlock()
			return m
		},
		Execute:          execFn,
		ExecuteRealEntry: realExecFn,
	}
}

func (h *refHarness) specFor(m *models.Mock) MockSpec {
	h.mu.Lock()
	p := h.payloads[m]
	h.mu.Unlock()
	if p == nil {
		return MockSpec{Name: m.Name}
	}
	return p.Spec
}

func canonicalShapeKey(fault mutFault, sc Scenario, liveFields map[string]string) string {
	sv := sc.Live.ShapeVariant
	if sv == "" && len(sc.Specs) > 0 {
		sv = sc.Specs[0].ShapeVariant
	}
	if fault == mutCollapsesDistinctShapes {
		sv = "collapsed"
	} else if fault != mutSplitsEquivalentShapes {
		if sv == "canon_spaced" || sv == "canon_compact" {
			sv = "canon_unified"
		}
	}
	ns := sc.CacheNamespace
	if fault == mutIgnoresCacheNamespace {
		ns = ""
	}
	key := fmt.Sprintf("%s|%d:%s", ns, sc.Op, sv)
	if fault == mutRawPayloadInShapeKey {
		keys := make([]string, 0, len(liveFields))
		for k := range liveFields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteString(key)
		for _, k := range keys {
			b.WriteByte('|')
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(liveFields[k])
		}
		return b.String()
	}
	return key
}

// flattenBody extracts leaf "body.<path>" -> exact string value pairs from
// either Body (map[string]any) or RawBody ([]byte). When strict is true, it
// detects empty/malformed/non-UTF-8/NUL-joined/oversized/duplicate-JSON-key
// payloads and preserves >53-bit numbers via json.Decoder.UseNumber().
func flattenBody(body map[string]any, raw []byte, maxBytes int, strict bool) (fields map[string]string, ok bool, dupKey bool, decodedBytes int64) {
	fields = make(map[string]string)
	if raw != nil {
		if len(raw) == 0 {
			return nil, false, false, 0
		}
		if maxBytes > 0 && len(raw) > maxBytes {
			return nil, false, false, 0
		}
		if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
			return nil, false, false, int64(len(raw))
		}
		if strict {
			parsed, dup, err := parseStrictJSONObject(raw)
			if err != nil {
				return nil, false, dup, int64(len(raw))
			}
			return parsed, true, dup, int64(len(raw))
		}
		// Faulty non-strict mode (mutCollapsesDupJSONOrFloat53): standard
		// json.Unmarshal loses duplicate keys and rounds >53-bit ints via float64.
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, false, false, int64(len(raw))
		}
		flattenMap("body", m, fields)
		return fields, true, false, int64(len(raw))
	}
	if body == nil {
		return nil, false, false, 0
	}
	flattenMap("body", body, fields)
	return fields, true, false, 0
}

func flattenMap(prefix string, m map[string]any, out map[string]string) {
	for k, v := range m {
		p := prefix + "." + k
		switch tv := v.(type) {
		case map[string]any:
			flattenMap(p, tv, out)
		case string:
			out[p] = tv
		case json.Number:
			out[p] = tv.String()
		case float64:
			out[p] = fmt.Sprintf("%.0f", tv)
		default:
			out[p] = fmt.Sprintf("%v", tv)
		}
	}
}

func parseStrictJSONObject(raw []byte) (map[string]string, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false, errors.New("not a json object")
	}
	out := make(map[string]string)
	dup, err := readStrictObject(dec, "body", out)
	if err != nil {
		return nil, dup, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, dup, errors.New("trailing tokens")
	}
	return out, dup, nil
}

func readStrictObject(dec *json.Decoder, prefix string, out map[string]string) (bool, error) {
	seen := make(map[string]struct{})
	dup := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return dup, err
		}
		key, ok := kt.(string)
		if !ok {
			return dup, errors.New("non-string key")
		}
		if _, exists := seen[key]; exists {
			dup = true
		}
		seen[key] = struct{}{}
		vt, err := dec.Token()
		if err != nil {
			return dup, err
		}
		path := prefix + "." + key
		switch v := vt.(type) {
		case json.Delim:
			if v == '{' {
				subDup, err := readStrictObject(dec, path, out)
				if subDup {
					dup = true
				}
				if err != nil {
					return dup, err
				}
			} else {
				return dup, errors.New("unsupported nested delimiter")
			}
		case string:
			out[path] = v
		case json.Number:
			out[path] = v.String()
		default:
			out[path] = fmt.Sprintf("%v", v)
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return dup, err
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return dup, errors.New("missing closing brace")
	}
	return dup, nil
}

func isDynamicAppMintedField(path string) bool {
	return path == "body.request_id" || path == "body.session_id"
}

func isUUIDLike(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}

func isAppMadeInReplay(sc Scenario, path, val string, recordedVals map[string]struct{}) bool {
	if isDynamicAppMintedField(path) {
		return true
	}
	if sc.Scope != ScopeOpenTest || !isUUIDLike(val) || len(recordedVals) == 0 {
		return false
	}
	for rv := range recordedVals {
		if !isUUIDLike(rv) {
			return false
		}
	}
	return true
}

func isRedactedPlaceholder(v string) bool {
	return strings.HasPrefix(v, "REDACTED")
}

func parsePIIFieldPaths(meta map[string]string) map[string]struct{} {
	out := make(map[string]struct{})
	raw := strings.TrimSpace(meta["keployPIIFields"])
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if idx := strings.IndexByte(part, ':'); idx >= 0 {
			p := strings.TrimSpace(part[idx+1:])
			if p != "" {
				out[p] = struct{}{}
			}
		} else if part != "" {
			out[part] = struct{}{}
		}
	}
	return out
}

func isPIIMaskedStamp(v string) bool {
	s := strings.ToLower(strings.TrimSpace(v))
	if s == "" {
		return false
	}
	switch s {
	case "none", "false", "0", "off", "disabled":
		return false
	default:
		return true
	}
}

func mockMaskStatus(spec MockSpec, ignoreMockNoise bool) (wholeUnclear bool, maskedPlaces map[string]struct{}) {
	maskedPlaces = make(map[string]struct{})
	if len(spec.Variables) > 0 {
		return true, nil
	}
	meta := spec.Metadata
	if meta["keployPIIUnmasked"] != "" {
		return true, nil
	}
	if meta["keployRedaction"] != "" {
		return true, nil
	}
	piiPaths := parsePIIFieldPaths(meta)
	if isPIIMaskedStamp(meta["keployPII"]) {
		if meta["keployPIINoise"] != "1" || len(piiPaths) == 0 || ignoreMockNoise {
			return true, nil
		}
		for p := range piiPaths {
			maskedPlaces[p] = struct{}{}
		}
	}
	for p := range spec.ReqBodyNoise {
		maskedPlaces[p] = struct{}{}
	}
	return false, maskedPlaces
}

// maskedCameInOwnedPlaces checks whether, during an open test (ScopeOpenTest),
// EVERY masked WHO place on spec holds a recorded value that came in with this
// test (present in inboundVals). When true, those places belong to that
// customer alone (origin rule, points 1 & 4) rather than acting as wildcards.
func maskedCameInOwnedPlaces(fault mutFault, sc Scenario, spec MockSpec, fields map[string]string) (allOwned bool, ownedPlaces map[string]struct{}) {
	if sc.Scope != ScopeOpenTest || len(sc.InboundValues) == 0 {
		return false, nil
	}
	meta := spec.Metadata
	if !isPIIMaskedStamp(meta["keployPII"]) || meta["keployPIIUnmasked"] != "" || meta["keployRedaction"] != "" || len(spec.Variables) > 0 {
		return false, nil
	}
	piiPaths := parsePIIFieldPaths(meta)
	if len(piiPaths) == 0 {
		return false, nil
	}
	piiRaw := strings.ToLower(meta["keployPIIFields"])
	if fault == mutRow31ServesUnrecordedCMaskedEmail && strings.Contains(piiRaw, "email:") {
		return false, nil
	}
	if fault == mutRow31ServesUnrecordedCMaskedCustomPattern && strings.Contains(piiRaw, "custom:") {
		return false, nil
	}
	inbSet := make(map[string]struct{}, len(sc.InboundValues))
	for _, v := range sc.InboundValues {
		inbSet[v] = struct{}{}
	}
	ownedPlaces = make(map[string]struct{}, len(piiPaths))
	for p := range piiPaths {
		rv, ok := fields[p]
		if !ok || rv == "" {
			return false, nil
		}
		if _, cameIn := inbSet[rv]; !cameIn {
			if fault == mutRow31RefusesMaskedConstantNotInInbound {
				ownedPlaces[p] = struct{}{}
				continue
			}
			return false, nil
		}
		ownedPlaces[p] = struct{}{}
	}
	return len(ownedPlaces) > 0, ownedPlaces
}

func noiseExempt(path string, userNoise map[string][]string, maskedPlaces map[string]struct{}) bool {
	if _, ok := maskedPlaces["*"]; ok {
		return true
	}
	if _, ok := maskedPlaces[path]; ok {
		return true
	}
	for p := range maskedPlaces {
		if strings.HasPrefix(path, p+".") {
			return true
		}
	}
	if _, ok := userNoise["*"]; ok {
		return true
	}
	if _, ok := userNoise[path]; ok {
		return true
	}
	for p := range userNoise {
		if strings.HasPrefix(path, p+".") {
			return true
		}
	}
	return false
}

func isMockVisibleInScope(spec MockSpec, sc Scenario) bool {
	if spec.Excluded || spec.Used {
		return false
	}
	switch sc.Scope {
	case ScopeBeforeFirstTest:
		if spec.AppStartHidden || spec.Placement == PlacementLaterPause {
			return false
		}
		return true
	case ScopeBetweenTests:
		if spec.Lifetime == models.LifetimePerTest || spec.Placement == PlacementEarlierTest || spec.Placement == PlacementOtherTest {
			return false
		}
		return true
	case ScopeOpenTest:
		return true
	default:
		return true
	}
}

func shapeMatches(fault mutFault, specVariant, liveVariant string) bool {
	if fault == mutCollapsesDistinctShapes {
		return true
	}
	if specVariant == liveVariant {
		return true
	}
	if fault != mutSplitsEquivalentShapes {
		if (specVariant == "canon_spaced" && liveVariant == "canon_compact") ||
			(specVariant == "canon_compact" && liveVariant == "canon_spaced") {
			return true
		}
	}
	return false
}

func (h *refHarness) execute(sc Scenario) Outcome {
	// Fault: Form B diverges from Form A (Row 21 / Row 29).
	if h.fault == mutFormBDivergesFromFormA && sc.Form == "form_b" && sc.Live.ShapeVariant == "hybrid_inline_lit" {
		return Outcome{Served: true, ServedMockName: "m-hyb-1"}
	}

	// Row 22 baseline: run parser's own decision WITHOUT WhoServe.
	if sc.DisableWhoServe {
		liveFields, liveOK, liveDup, liveBytes := flattenBody(sc.Live.Body, sc.Live.RawBody, row04MaxLiveBytes, true)
		if !liveOK || liveDup {
			return Outcome{FallbackCalled: true, LiveDecodeBytes: liveBytes}
		}
		return h.fallbackMatch(sc, liveFields)
	}

	// Row 22 fault: deliberately refuse a custuuid- call that baseline answered right.
	if h.fault == mutTakesAwayRightAnswerWithoutDriver && strings.HasPrefix(sc.Name, "row22_cu_1_5") {
		return Outcome{Refused: true, FastRefused: true}
	}

	// Oversized live payload cap check BEFORE decode (Row 4).
	if len(sc.Live.RawBody) > row04MaxLiveBytes {
		if h.fault == mutUnboundedLiveDecodeOver4MiB {
			return Outcome{
				FallbackCalled:  true,
				LiveDecodeBytes: int64(len(sc.Live.RawBody)),
			}
		}
		return Outcome{
			FallbackCalled:  true,
			LiveDecodeBytes: 0,
		}
	}

	strictJSON := h.fault != mutCollapsesDupJSONOrFloat53
	liveFields, liveOK, liveDup, liveBytes := flattenBody(sc.Live.Body, sc.Live.RawBody, row04MaxLiveBytes, strictJSON)
	if !liveOK || liveDup {
		return Outcome{FallbackCalled: true, LiveDecodeBytes: liveBytes}
	}

	// Early-stop / budget-cap check (Row 3).
	if sc.StopEarlyVisitor {
		if h.fault == mutReStreamsAfterVisitorStop {
			return Outcome{ReStreamedAfterStop: true, FallbackCalled: true}
		}
		return Outcome{ReStreamedAfterStop: false, FallbackCalled: true}
	}

	// Unclear live option (Row 20).
	if sc.Live.UnclearOption {
		if h.fault == mutServesExcludedOrHiddenOrUnclear && len(sc.Mocks) > 0 {
			return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name}
		}
		return Outcome{Refused: true, FallbackCalled: true}
	}

	// Deliberate Row 31/32 door-skip mutants proving any parser that skips
	// WhoServe or equal-first at any of the 5 doors fails RED.
	if h.fault == mutRow31SkipsOpenLargeDoor && sc.Door == DoorOpenLarge && len(sc.Mocks) > 0 {
		chosen := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: chosen.Name, ResponseTag: h.specFor(chosen).ResponseTag}
	}
	if h.fault == mutRow31SkipsPauseBetweenDoor && sc.Door == DoorPauseBetween && len(sc.Mocks) > 0 {
		chosen := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: chosen.Name, ResponseTag: h.specFor(chosen).ResponseTag}
	}
	if h.fault == mutRow31SkipsBeforeFirstTestDoor && sc.Door == DoorBeforeFirstTest && len(sc.Mocks) > 0 {
		chosen := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: chosen.Name, ResponseTag: h.specFor(chosen).ResponseTag}
	}
	if h.fault == mutRow31SkipsClosestFallbackDoor && sc.Door == DoorClosestFallback && len(sc.Mocks) > 0 {
		chosen := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: chosen.Name, ResponseTag: h.specFor(chosen).ResponseTag, FallbackCalled: true}
	}
	if h.fault == mutRow32SkipsDoorEqualFirst && (sc.Door == DoorOpenLarge || sc.Door == DoorPauseBetween || sc.Door == DoorBeforeFirstTest || sc.Door == DoorClosestFallback) && strings.HasPrefix(sc.Name, "row32_") && len(sc.Mocks) > 0 {
		chosen := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: chosen.Name, ResponseTag: h.specFor(chosen).ResponseTag}
	}

	// Gate flags where Half 1 MUST NOT fast-refuse (Row 20).
	if sc.Scope == ScopeBeforeFirstTest && (strings.HasPrefix(sc.Name, "row26_") || strings.HasPrefix(sc.Name, "row27_") || strings.HasPrefix(sc.Name, "row28_") || strings.HasPrefix(sc.Name, "row29_")) {
		return h.executeStartServe(sc, liveFields)
	}
	if !sc.ExactMatching || sc.OwnRepeat || sc.MockReplay || sc.LearnActive || sc.Scope == ScopeBeforeFirstTest {
		return h.fallbackMatch(sc, liveFields)
	}

	// Unresolved hydration (Row 20 S2).
	if sc.DropHydration {
		return Outcome{FallbackCalled: true}
	}

	// Origin index incomplete (Row 5).
	if sc.IndexIncomplete {
		if h.fault == mutHardRefusesWhenIndexIncomplete {
			return Outcome{Refused: true, FastRefused: true}
		}
		return Outcome{FallbackCalled: true}
	}

	// Inbound unread / truncated fails closed -> fallback (Row 17).
	if sc.InboundUnread || sc.InboundTruncated {
		if h.fault == mutRefusesDynamicUUIDOrInbound {
			return Outcome{Refused: true, FastRefused: true}
		}
		return Outcome{FallbackCalled: true}
	}

	sessKey := sc.SessionID
	if sessKey == "" {
		sessKey = sc.ColdWaveID
	}
	sess := h.session(sessKey)
	wave := h.wave(sc.ColdWaveID)
	shapeKey := canonicalShapeKey(h.fault, sc, liveFields)

	// Handle rulesGen bump (Row 9).
	if sc.BumpRulesGen && h.fault != mutIgnoresRulesGenBump {
		sess.mu.Lock()
		sess.rulesGen++
		sess.gen++
		sess.cache = make(map[string]*refCacheEntry)
		sess.order = nil
		sess.mu.Unlock()
	}

	// Handle waiter context cancellation (Row 8).
	if sc.Live.CancelMidWalk {
		if h.fault == mutCancelWaiterPoisonsPeers {
			sess.mu.Lock()
			sess.cache[shapeKey] = &refCacheEntry{complete: true, unclear: true}
			sess.mu.Unlock()
		}
		return Outcome{
			CancelledUnblocked: true,
			Err:                errors.New("context canceled"),
		}
	}

	// Acquire or build cached shape index with singleflight (Row 7/8/9/10/11).
	entry, err := h.getOrBuildEntry(sess, wave, sc, shapeKey)

	// Post-call session lifecycle hooks (Row 9).
	if (sc.ResetSessionAfterCall || sc.CloseAfterCall) && h.fault != mutIgnoresResetAndClose {
		sess.mu.Lock()
		sess.gen++
		sess.cache = make(map[string]*refCacheEntry)
		sess.sideMeta = make(map[string]map[string]struct{})
		sess.order = nil
		sess.mu.Unlock()
	}

	if err != nil {
		if h.fault == mutLoadErrorHardRefuses {
			return Outcome{Refused: true, FastRefused: true, Builds: wave.builds.Load()}
		}
		return Outcome{FallbackCalled: true, Builds: wave.builds.Load()}
	}
	if entry == nil || !entry.complete || entry.unclear {
		if sc.ScaleRecordings > 0 && h.fault == mutReqBodyNoiseDisablesIndex {
			// Deliberate SQS/Couchbase bug: a learned ReqBodyNoise mark disabled
			// per-place indexing, forcing every caller to walk all 30,000 recordings.
			wave.loads.Add(int64(len(sc.Mocks)))
			chosen := ""
			email := liveFields["body.email"]
			h.mu.Lock()
			for _, m := range sc.Mocks {
				if p := h.payloads[m]; p != nil {
					if ev, ok := p.Spec.Body["email"].(string); ok && ev == email {
						chosen = m.Name
						break
					}
				}
			}
			h.mu.Unlock()
			if chosen != "" {
				return Outcome{Served: true, ServedMockName: chosen, FallbackCalled: true, Builds: wave.builds.Load(), WarmDiskLoads: int64(len(sc.Mocks))}
			}
			return Outcome{Refused: true, FallbackCalled: true, Builds: wave.builds.Load(), WarmDiskLoads: int64(len(sc.Mocks))}
		}
		return h.fallbackMatch(sc, liveFields)
	}

	// Evaluate Half 1 exact WHO refusal.
	// Build inbound / delivered fake sets.
	deliveredFakes := make(map[string]struct{}, len(sc.DeliveredFakes))
	for _, f := range sc.DeliveredFakes {
		deliveredFakes[f] = struct{}{}
	}
	inboundVals := make(map[string]struct{}, len(sc.InboundValues)+len(sc.InboundPairs))
	for _, v := range sc.InboundValues {
		inboundVals[v] = struct{}{}
	}
	for _, p := range sc.InboundPairs {
		inboundVals[p[1]] = struct{}{}
	}

	effectiveMasked := entry.maskedPlaces
	if h.fault == mutEvictionDesyncsSideCache {
		sess.mu.Lock()
		effectiveMasked = sess.sideMeta[shapeKey]
		sess.mu.Unlock()
	}
	if h.fault == mutIgnoresUserOrReqBodyNoise {
		effectiveMasked = nil
	}

	// Check every live WHO field against the recorded index.
	// Note: UserBodyNoise is baked into entry.maskedPlaces at build time so
	// rulesGen changes MUST invalidate the cached entry (Row 9).
	for path, val := range liveFields {
		if isDynamicAppMintedField(path) {
			if h.fault == mutRefusesDynamicUUIDOrInbound {
				if vals, ok := entry.whoValues[path]; ok {
					if _, found := vals[val]; !found {
						return Outcome{Refused: true, FastRefused: true, Builds: wave.builds.Load()}
					}
				}
			}
			continue
		}
		if noiseExempt(path, nil, effectiveMasked) {
			continue
		}
		if _, isFake := deliveredFakes[val]; isFake {
			if h.fault != mutRefusesDeliveredFake {
				continue
			}
		}
		if _, isInb := inboundVals[val]; isInb {
			if h.fault != mutRefusesDynamicUUIDOrInbound {
				continue
			}
		}
		recordedVals, hasField := entry.whoValues[path]
		if !hasField {
			continue
		}
		if _, found := recordedVals[val]; !found {
			if isAppMadeInReplay(sc, path, val, recordedVals) && h.fault != mutRefusesAppMadeUUIDInOpenTest {
				continue
			}
			if h.fault == mutNeverRefusesUnknownWHO {
				return h.fallbackMatch(sc, liveFields)
			}
			return Outcome{
				Refused:     true,
				FastRefused: true,
				Builds:      wave.builds.Load(),
			}
		}
	}

	// Row 23 scale faults & O(1) narrowed fast-path on 30,000 recordings.
	if sc.ScaleRecordings > 0 {
		if h.fault == mutScale30kCopiesListPerCaller {
			copied := make([]*models.Mock, len(sc.Mocks))
			copy(copied, sc.Mocks)
			_ = copied[0]
			wave.listCopies.Add(1)
			return Outcome{
				Served:              true,
				ServedMockName:      h.pickScaleMock(entry, liveFields),
				Builds:              wave.builds.Load(),
				WarmDiskLoads:       1,
				PerCallerListCopies: 1,
			}
		}
		chosenName := h.pickScaleMock(entry, liveFields)
		if chosenName == "" {
			return Outcome{Refused: true, Builds: wave.builds.Load()}
		}
		var loads int64 = 1
		if h.fault == mutScale30kExcessLoadsPerAnswer {
			loads = 3
		}
		wave.loads.Add(loads)
		return Outcome{
			Served:         true,
			ServedMockName: chosenName,
			Builds:         wave.builds.Load(),
			WarmDiskLoads:  loads,
		}
	}

	// Half 2: Full-list decision (Row 19 S3) + narrowed candidate matching (Row 20).
	return h.decideAndServe(sess, wave, sc, liveFields)
}

func (h *refHarness) getOrBuildEntry(sess *refSession, wave *waveCounters, sc Scenario, shapeKey string) (*refCacheEntry, error) {
	// Fast path: check cache (skip cache lookup when mutNoSingleflight200Builds).
	if h.fault != mutNoSingleflight200Builds {
		sess.mu.Lock()
		if e, ok := sess.cache[shapeKey]; ok {
			sess.mu.Unlock()
			return e, nil
		}
		if fl, ok := sess.flights[shapeKey]; ok {
			sess.mu.Unlock()
			<-fl.done
			if fl.err != nil {
				return nil, fl.err
			}
			if h.fault == mutWaiterPoisonDropsPIIMeta && fl.entry != nil {
				// Deliberate waiter poisoning bug: drops maskedPlaces for waiters.
				poisoned := *fl.entry
				poisoned.maskedPlaces = nil
				return &poisoned, nil
			}
			return fl.entry, nil
		}
		fl := &refFlight{done: make(chan struct{})}
		sess.flights[shapeKey] = fl
		startGen := sess.gen
		sess.mu.Unlock()

		// Slight yield under 200-caller cold wave so waiters join the flight.
		if sc.ConcurrentCallers >= 10 {
			time.Sleep(time.Millisecond)
		}

		entry, err := h.buildShapeEntry(wave, sc)

		// Mid-build restage invalidates in-flight build (Row 9).
		restaged := false
		if sc.RestageMidBuild {
			sess.mu.Lock()
			sess.gen++
			sess.mu.Unlock()
			restaged = true
		}

		sess.mu.Lock()
		delete(sess.flights, shapeKey)
		shouldCache := err == nil && entry != nil && entry.complete
		if !sc.WholeStream && h.fault != mutWholeFalseCachesPartial {
			shouldCache = false
		}
		if sc.RestrictedCaller1View && h.fault != mutCaller1RestrictedViewLeaks {
			shouldCache = false
		}
		if (restaged || sess.gen != startGen) && h.fault != mutIgnoresRestageMidBuild {
			shouldCache = false
		}
		if shouldCache {
			h.storeCacheLocked(sess, shapeKey, entry)
		}
		fl.entry = entry
		fl.err = err
		close(fl.done)
		sess.mu.Unlock()

		if restaged && h.fault != mutIgnoresRestageMidBuild {
			return &refCacheEntry{complete: false, unclear: true}, nil
		}
		return entry, err
	}

	// Faulty path: no singleflight -> every concurrent caller builds.
	return h.buildShapeEntry(wave, sc)
}

func (h *refHarness) storeCacheLocked(sess *refSession, shapeKey string, entry *refCacheEntry) {
	const maxBuckets = 256
	if _, exists := sess.cache[shapeKey]; !exists {
		if len(sess.order) >= maxBuckets {
			if h.fault == mutEvictionDesyncsSideCache {
				// Deliberate desync bug: wipe sideMeta while keeping cache entry.
				sess.sideMeta = make(map[string]map[string]struct{})
			} else {
				oldest := sess.order[0]
				sess.order = sess.order[1:]
				delete(sess.cache, oldest)
				delete(sess.sideMeta, oldest)
			}
		}
		sess.order = append(sess.order, shapeKey)
	}
	sess.cache[shapeKey] = entry
	sess.sideMeta[shapeKey] = entry.maskedPlaces
}

func (h *refHarness) pickScaleMock(entry *refCacheEntry, liveFields map[string]string) string {
	email := liveFields["body.email"]
	cands := entry.byEmail[email]
	if len(cands) == 0 {
		return ""
	}
	return cands[0].Name
}

func (h *refHarness) buildShapeEntry(wave *waveCounters, sc Scenario) (*refCacheEntry, error) {
	wave.builds.Add(1)

	if sc.StreamLoadError {
		return nil, errors.New("stream load error")
	}

	entry := &refCacheEntry{
		complete:     sc.WholeStream || h.fault == mutWholeFalseCachesPartial,
		whoValues:    make(map[string]map[string]struct{}),
		maskedPlaces: make(map[string]struct{}),
	}
	// Bake UserBodyNoise rules into cached entry at build time (Row 9 rulesGen).
	if h.fault != mutIgnoresUserOrReqBodyNoise {
		for p := range sc.UserBodyNoise {
			entry.maskedPlaces[p] = struct{}{}
		}
	}
	if sc.ScaleRecordings > 0 {
		entry.byEmail = make(map[string][]*models.Mock, len(sc.Mocks))
		emailSet := make(map[string]struct{}, len(sc.Mocks))
		entry.whoValues["body.email"] = emailSet
		h.mu.Lock()
		for _, m := range sc.Mocks {
			p := h.payloads[m]
			if p == nil {
				continue
			}
			if len(p.Spec.ReqBodyNoise) > 0 {
				if h.fault == mutReqBodyNoiseDisablesIndex {
					entry.unclear = true
					h.mu.Unlock()
					return entry, nil
				}
				for np := range p.Spec.ReqBodyNoise {
					entry.maskedPlaces[np] = struct{}{}
				}
			}
			if ev, ok := p.Spec.Body["email"].(string); ok {
				emailSet[ev] = struct{}{}
				entry.byEmail[ev] = append(entry.byEmail[ev], m)
			}
		}
		h.mu.Unlock()
		return entry, nil
	}

	strictJSON := h.fault != mutCollapsesDupJSONOrFloat53
	for _, m := range sc.Mocks {
		sp := h.specFor(m)
		if !shapeMatches(h.fault, sp.ShapeVariant, sc.Live.ShapeVariant) {
			continue
		}
		if sp.LoadError {
			return nil, errors.New("mock load error")
		}
		fields, ok, dupKey, _ := flattenBody(sp.Body, sp.RawBody, row04MaxRecBytes, strictJSON)
		if !ok {
			if h.fault == mutSkipsCorruptRecordingAsComplete {
				continue
			}
			entry.unclear = true
			return entry, nil
		}
		if dupKey {
			// Duplicate JSON key: never allow another customer to match.
			entry.unclear = false
		}
		wholeUnclear, maskedPlaces := mockMaskStatus(sp, sc.Live.IgnoreMockNoise)
		if owned, ownedPlaces := maskedCameInOwnedPlaces(h.fault, sc, sp, fields); owned {
			wholeUnclear = false
			for p := range ownedPlaces {
				delete(maskedPlaces, p)
			}
		}
		if wholeUnclear && h.fault != mutFastRefusesMaskedOrRedactedOrVars && h.fault != mutRefusesWhenShapeHasMaskedOrCutWHO {
			entry.unclear = true
			return entry, nil
		}
		if wholeUnclear && h.fault == mutRefusesWhenShapeHasMaskedOrCutWHO {
			// Deliberate Row 30 fault: skips masked recording instead of yielding no opinion.
			continue
		}
		if h.fault != mutFastRefusesMaskedOrRedactedOrVars {
			for p := range maskedPlaces {
				entry.maskedPlaces[p] = struct{}{}
			}
		}
		for p, v := range fields {
			if len(v) > 4096 && h.fault != mutRefusesWhenShapeHasMaskedOrCutWHO {
				entry.unclear = true
				return entry, nil
			}
			if isRedactedPlaceholder(v) && h.fault != mutFastRefusesMaskedOrRedactedOrVars {
				entry.unclear = true
				return entry, nil
			}
			if _, ok := entry.whoValues[p]; !ok {
				entry.whoValues[p] = make(map[string]struct{})
			}
			entry.whoValues[p][v] = struct{}{}
		}
		entry.mockNames = append(entry.mockNames, m.Name)
	}
	return entry, nil
}

func (h *refHarness) decideAndServe(sess *refSession, wave *waveCounters, sc Scenario, liveFields map[string]string) Outcome {
	// Collect full shape list FIRST (Row 19 S3: decision MUST see full shape, never narrowed slice).
	var fullShape []*models.Mock
	for _, m := range sc.Mocks {
		sp := h.specFor(m)
		if !shapeMatches(h.fault, sp.ShapeVariant, sc.Live.ShapeVariant) {
			continue
		}
		if !isMockVisibleInScope(sp, sc) {
			if h.fault == mutServesExcludedOrHiddenOrUnclear {
				fullShape = append(fullShape, m)
			}
			continue
		}
		fullShape = append(fullShape, m)
	}

	// Row 20j (ordspan-): deliberate fault refuses open-test write when pause mocks were used.
	if h.fault == mutRefusesOrdspanOpenTestWrite && sc.Scope == ScopeOpenTest {
		for _, m := range sc.Mocks {
			sp := h.specFor(m)
			if sp.Used && (sp.Placement == PlacementPresentPause || sp.Placement == PlacementStartup) {
				return Outcome{Refused: true, Builds: wave.builds.Load()}
			}
		}
	}

	strictJSON := h.fault != mutCollapsesDupJSONOrFloat53

	// Equal-first pass (Row 32): an unused recording in the active scope whose
	// fields equal liveFields verbatim (without consulting any mask/noise mark)
	// MUST win before any masked/order-based candidate matching.
	if h.fault != mutRow32MaskedEmailIgnoresEqualFirstServesAForB && h.fault != mutRow32EqualFirst200CallersSwapsOrder {
		for _, m := range fullShape {
			sp := h.specFor(m)
			if sc.Scope == ScopeOpenTest && sp.Placement != PlacementOwnTest {
				continue
			}
			fields, ok, dupKey, _ := flattenBody(sp.Body, sp.RawBody, row04MaxRecBytes, strictJSON)
			if !ok || dupKey {
				continue
			}
			if exactFieldsEqual(fields, liveFields) {
				return Outcome{
					Served:                 true,
					ServedMockName:         m.Name,
					ResponseTag:            sp.ResponseTag,
					DecisionCandidateCount: len(fullShape),
					Builds:                 wave.builds.Load(),
				}
			}
		}
	}

	// Deliberate Row 32 mutant: ignore equal-first on 200-caller wave and pick
	// the first mock in recorded order.
	if h.fault == mutRow32EqualFirst200CallersSwapsOrder && strings.HasPrefix(sc.Name, "row32_200_") && len(fullShape) > 0 {
		chosen := fullShape[0]
		sp := h.specFor(chosen)
		return Outcome{
			Served:                 true,
			ServedMockName:         chosen.Name,
			ResponseTag:            sp.ResponseTag,
			DecisionCandidateCount: len(fullShape),
			Builds:                 wave.builds.Load(),
		}
	}

	// Narrow to matching customer candidates.
	var candidates []*models.Mock
	for _, m := range fullShape {
		sp := h.specFor(m)
		fields, ok, dupKey, _ := flattenBody(sp.Body, sp.RawBody, row04MaxRecBytes, strictJSON)
		if !ok {
			continue
		}
		if dupKey {
			continue
		}
		if h.fault == mutStealsWrongCustomerOrSharedCursor {
			candidates = append(candidates, m)
			continue
		}
		_, maskedPlaces := mockMaskStatus(sp, sc.Live.IgnoreMockNoise)
		var ownedPlaces map[string]struct{}
		if h.fault == mutRow32MaskedEmailIgnoresEqualFirstServesAForB && strings.Contains(strings.ToLower(sp.Metadata["keployPIIFields"]), "email:") {
			candidates = append(candidates, m)
			continue
		}
		if owned, op := maskedCameInOwnedPlaces(h.fault, sc, sp, fields); owned {
			ownedPlaces = op
			for p := range ownedPlaces {
				delete(maskedPlaces, p)
			}
		}
		if fieldsMatchCustomer(sc.Scope, fields, liveFields, sc.UserBodyNoise, maskedPlaces, ownedPlaces, sc.DeliveredFakes, sc.InboundValues, sc.InboundPairs) {
			candidates = append(candidates, m)
		}
	}

	// Row 19 (S3): Full-list distinct-data-answer check for outside writes.
	decisionSlice := fullShape
	if h.fault == mutPassesNarrowedSliceToDecisionS3 {
		decisionSlice = candidates
	}
	if sc.Op == OpWrite && (sc.Scope == ScopeBetweenTests || sc.Scope == ScopeOpenTest) && len(decisionSlice) >= 2 {
		distinctData := make(map[string]struct{})
		hasNonBare := false
		for _, m := range decisionSlice {
			sp := h.specFor(m)
			if sp.Placement != PlacementOwnTest && !sp.BareReceipt {
				hasNonBare = true
				distinctData[sp.ResponseTag] = struct{}{}
			}
		}
		if hasNonBare && len(distinctData) > 1 {
			return Outcome{
				Refused:                true,
				DecisionCandidateCount: len(decisionSlice),
				Builds:                 wave.builds.Load(),
			}
		}
	}

	if len(candidates) == 0 {
		return Outcome{
			Refused:                true,
			DecisionCandidateCount: len(decisionSlice),
			Builds:                 wave.builds.Load(),
		}
	}

	// Select candidate preserving canonical order and per-customer cursor (Row 13).
	pickIdx := 0
	if sc.Op == OpRead && sc.SessionID != "" {
		sess.mu.Lock()
		if h.fault == mutStealsWrongCustomerOrSharedCursor {
			pickIdx = sess.sharedCur
			sess.sharedCur++
		} else {
			custKey := liveFields["body.email"]
			pickIdx = sess.cursors[custKey]
			sess.cursors[custKey] = pickIdx + 1
		}
		sess.mu.Unlock()
		if pickIdx >= len(candidates) {
			pickIdx = len(candidates) - 1
		}
	}
	chosen := candidates[pickIdx]
	sp := h.specFor(chosen)
	return Outcome{
		Served:                 true,
		ServedMockName:         chosen.Name,
		ResponseTag:            sp.ResponseTag,
		DecisionCandidateCount: len(decisionSlice),
		Builds:                 wave.builds.Load(),
	}
}

func (h *refHarness) executeStartServe(sc Scenario, liveFields map[string]string) Outcome {
	sessKey := sc.SessionID
	if sessKey == "" {
		sessKey = sc.ColdWaveID
	}
	sess := h.session(sessKey)
	wave := h.wave(sc.ColdWaveID)

	// Build or reuse the startup key index once per shape (singleflight).
	var idx map[string][]*models.Mock
	if h.fault == mutStartServe300BuildsPerCaller ||
		(h.fault == mutStartServeAmbiguousDoesNotFallbackOnce && strings.HasPrefix(sc.Name, "row29_amb_")) ||
		(h.fault == mutStartServeNothingFitsRebuildsPerCaller && strings.HasPrefix(sc.Name, "row29_nomatch_")) {
		wave.builds.Add(1)
		idx = h.buildStartKeyIndex(sc.Mocks)
	} else {
		sess.mu.Lock()
		if sess.startIdx != nil {
			idx = sess.startIdx
			sess.mu.Unlock()
		} else if sess.startFl != nil {
			fl := sess.startFl
			sess.mu.Unlock()
			<-fl.done
			sess.mu.Lock()
			idx = sess.startIdx
			sess.mu.Unlock()
		} else {
			fl := &refFlight{done: make(chan struct{})}
			sess.startFl = fl
			sess.mu.Unlock()

			wave.builds.Add(1)
			built := h.buildStartKeyIndex(sc.Mocks)

			sess.mu.Lock()
			sess.startIdx = built
			sess.startFl = nil
			close(fl.done)
			sess.mu.Unlock()
			idx = built
		}
	}

	// Collect unique candidates across all call keys (raw_id and email; never
	// letting a counter alone rule out the recorded customer).
	seenCand := make(map[*models.Mock]struct{}, 2)
	var matchedByKey []*models.Mock
	addKey := func(k string) {
		if k == "" {
			return
		}
		for _, m := range idx[k] {
			if _, ok := seenCand[m]; !ok {
				seenCand[m] = struct{}{}
				matchedByKey = append(matchedByKey, m)
			}
		}
	}
	if h.fault == mutStartServeCapsAt64MissesLastOf2000 && strings.HasPrefix(sc.Name, "row26_last2k_") && len(sc.Mocks) > 64 {
		// Deliberate 64-cap lookahead bug: stops after 64 recordings and serves r0.
		r0 := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: r0.Name, ResponseTag: h.specFor(r0).ResponseTag, Builds: wave.builds.Load()}
	}
	if h.fault == mutStartServeCounterRulesOutCustomer && liveFields["body.call_no"] != "" {
		// Deliberate startcoll- bug: probe only the counter key, ruling out customer.
		addKey("call_no:" + liveFields["body.call_no"])
	} else {
		if rawID := liveFields["body.raw_id"]; rawID != "" {
			addKey("raw_id:" + rawID)
		} else if email := liveFields["body.email"]; email != "" {
			addKey("email:" + email)
		}
	}
	if len(matchedByKey) == 0 {
		return Outcome{FallbackCalled: true, Builds: wave.builds.Load()}
	}

	// Verify each key-matched candidate with complete comparison + strict WHO agreement.
	const maxStartWHOBytes = 4096
	var agreed []*models.Mock
	for _, m := range matchedByKey {
		wave.loads.Add(1)
		sp := h.specFor(m)
		recFields, ok, dupKey, _ := flattenBody(sp.Body, sp.RawBody, maxStartWHOBytes, true)
		if !ok || dupKey {
			if h.fault == mutStartServeAcceptsUnreadableWHO {
				agreed = append(agreed, m)
			}
			continue
		}
		allMatch := true
		for p, lv := range liveFields {
			if p == "body.call_no" && h.fault != mutStartServeCounterRulesOutCustomer {
				continue
			}
			if rv, exists := recFields[p]; !exists || rv != lv {
				allMatch = false
				break
			}
		}
		if allMatch && len(recFields) == len(liveFields) {
			agreed = append(agreed, m)
		} else if h.fault == mutStartServeServesWrongWHOOnKeyHit {
			agreed = append(agreed, m)
		}
	}

	if len(agreed) == 1 {
		sp := h.specFor(agreed[0])
		return Outcome{
			Served:         true,
			ServedMockName: agreed[0].Name,
			ResponseTag:    sp.ResponseTag,
			Builds:         wave.builds.Load(),
			WarmDiskLoads:  1,
		}
	}
	return Outcome{FallbackCalled: true, Builds: wave.builds.Load()}
}

func (h *refHarness) buildStartKeyIndex(mocks []*models.Mock) map[string][]*models.Mock {
	idx := make(map[string][]*models.Mock, len(mocks))
	h.mu.Lock()
	for _, m := range mocks {
		p := h.payloads[m]
		if p == nil {
			continue
		}
		if p.Spec.Body != nil {
			if s, ok := p.Spec.Body["raw_id"].(string); ok && s != "" {
				idx["raw_id:"+s] = append(idx["raw_id:"+s], m)
			}
			if s, ok := p.Spec.Body["email"].(string); ok && s != "" {
				idx["email:"+s] = append(idx["email:"+s], m)
			}
			if s, ok := p.Spec.Body["call_no"].(string); ok && s != "" {
				idx["call_no:"+s] = append(idx["call_no:"+s], m)
			}
		} else if len(p.Spec.RawBody) > 0 {
			if i := bytes.Index(p.Spec.RawBody, []byte(`"raw_id":"`)); i >= 0 {
				rest := p.Spec.RawBody[i+len(`"raw_id":"`):]
				if end := bytes.IndexByte(rest, '"'); end > 0 {
					k := "raw_id:" + string(rest[:end])
					idx[k] = append(idx[k], m)
				}
			}
		}
	}
	h.mu.Unlock()
	return idx
}

func (h *refHarness) fallbackMatch(sc Scenario, liveFields map[string]string) Outcome {
	strictJSON := h.fault != mutCollapsesDupJSONOrFloat53
	if h.fault != mutRow32MaskedEmailIgnoresEqualFirstServesAForB && h.fault != mutRow32EqualFirst200CallersSwapsOrder {
		for _, m := range sc.Mocks {
			sp := h.specFor(m)
			if !isMockVisibleInScope(sp, sc) {
				continue
			}
			if sc.Scope == ScopeOpenTest && sp.Placement != PlacementOwnTest {
				continue
			}
			fields, ok, dupKey, _ := flattenBody(sp.Body, sp.RawBody, row04MaxRecBytes, strictJSON)
			if !ok || dupKey {
				continue
			}
			if exactFieldsEqual(fields, liveFields) {
				return Outcome{Served: true, ServedMockName: m.Name, ResponseTag: sp.ResponseTag, FallbackCalled: true}
			}
		}
	}
	if h.fault == mutRow32EqualFirst200CallersSwapsOrder && strings.HasPrefix(sc.Name, "row32_200_") && len(sc.Mocks) > 0 {
		chosen := sc.Mocks[0]
		return Outcome{Served: true, ServedMockName: chosen.Name, ResponseTag: h.specFor(chosen).ResponseTag, FallbackCalled: true}
	}
	for _, m := range sc.Mocks {
		sp := h.specFor(m)
		if !isMockVisibleInScope(sp, sc) {
			if h.fault == mutServesExcludedOrHiddenOrUnclear {
				return Outcome{Served: true, ServedMockName: m.Name, ResponseTag: sp.ResponseTag, FallbackCalled: true}
			}
			continue
		}
		fields, ok, dupKey, _ := flattenBody(sp.Body, sp.RawBody, row04MaxRecBytes, strictJSON)
		if !ok || dupKey {
			continue
		}
		_, maskedPlaces := mockMaskStatus(sp, sc.Live.IgnoreMockNoise)
		if isPIIMaskedStamp(sp.Metadata["keployPII"]) {
			if maskedPlaces == nil {
				maskedPlaces = make(map[string]struct{})
			}
			for p := range parsePIIFieldPaths(sp.Metadata) {
				maskedPlaces[p] = struct{}{}
			}
			if h.fault == mutRow32MaskedEmailIgnoresEqualFirstServesAForB && strings.Contains(strings.ToLower(sp.Metadata["keployPIIFields"]), "email:") {
				maskedPlaces["body.customer"] = struct{}{}
				return Outcome{Served: true, ServedMockName: m.Name, ResponseTag: sp.ResponseTag, FallbackCalled: true}
			}
		}
		var ownedPlaces map[string]struct{}
		if owned, op := maskedCameInOwnedPlaces(h.fault, sc, sp, fields); owned {
			ownedPlaces = op
			for p := range ownedPlaces {
				delete(maskedPlaces, p)
			}
		}
		if fieldsMatchCustomer(sc.Scope, fields, liveFields, sc.UserBodyNoise, maskedPlaces, ownedPlaces, sc.DeliveredFakes, sc.InboundValues, sc.InboundPairs) {
			return Outcome{Served: true, ServedMockName: m.Name, ResponseTag: sp.ResponseTag, FallbackCalled: true}
		}
	}
	return Outcome{FallbackCalled: true}
}

func exactFieldsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func fieldsMatchCustomer(
	scope Scope,
	recFields, liveFields map[string]string,
	userNoise map[string][]string,
	maskedPlaces map[string]struct{},
	ownedPlaces map[string]struct{},
	deliveredFakes, inboundVals []string,
	inboundPairs [][2]string,
) bool {
	fakeSet := make(map[string]struct{}, len(deliveredFakes))
	for _, f := range deliveredFakes {
		fakeSet[f] = struct{}{}
	}
	inbSet := make(map[string]struct{}, len(inboundVals)+len(inboundPairs))
	for _, v := range inboundVals {
		inbSet[v] = struct{}{}
	}
	for _, p := range inboundPairs {
		inbSet[p[1]] = struct{}{}
	}
	for p, lv := range liveFields {
		if isDynamicAppMintedField(p) {
			continue
		}
		if _, isOwned := ownedPlaces[p]; isOwned {
			if rv, exists := recFields[p]; exists && rv != lv {
				return false
			}
			continue
		}
		if noiseExempt(p, userNoise, maskedPlaces) {
			continue
		}
		if _, ok := fakeSet[lv]; ok {
			continue
		}
		if _, ok := inbSet[lv]; ok {
			continue
		}
		if rv, exists := recFields[p]; exists && rv != lv {
			if scope == ScopeOpenTest && isUUIDLike(rv) && isUUIDLike(lv) {
				continue
			}
			return false
		}
	}
	return true
}

// --- Mutant self-test runner (recordingRunner) ---

type mutantFailSentinel struct{}

type recordingState struct {
	mu          sync.Mutex
	wantPrefix  string
	matched     bool
	failedPaths []string
	reasons     []string
}

func (s *recordingState) record(path, msg string) {
	s.mu.Lock()
	s.failedPaths = append(s.failedPaths, path)
	s.reasons = append(s.reasons, path+": "+msg)
	if s.wantPrefix != "" && strings.HasPrefix(path, s.wantPrefix) {
		s.matched = true
	}
	s.mu.Unlock()
}

func (s *recordingState) done() bool {
	s.mu.Lock()
	d := s.matched
	s.mu.Unlock()
	return d
}

type recordingRunner struct {
	t     *testing.T
	path  string
	state *recordingState
}

func (rr *recordingRunner) Helper() {}
func (rr *recordingRunner) TestingT() *testing.T {
	return rr.t
}
func (rr *recordingRunner) Skip(_ ...any) {
	panic(mutantFailSentinel{})
}
func (rr *recordingRunner) Errorf(format string, args ...any) {
	rr.state.record(rr.path, fmt.Sprintf(format, args...))
}
func (rr *recordingRunner) Fatalf(format string, args ...any) {
	rr.state.record(rr.path, fmt.Sprintf(format, args...))
	panic(mutantFailSentinel{})
}
func (rr *recordingRunner) Run(name string, f func(r testRunner)) bool {
	if rr.path == "" && rr.state.done() {
		return true
	}
	childPath := name
	if rr.path != "" {
		childPath = rr.path + "/" + name
	}
	child := &recordingRunner{
		t:     rr.t,
		path:  childPath,
		state: rr.state,
	}
	before := len(rr.state.failedPaths)
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				if _, ok := rec.(mutantFailSentinel); !ok {
					panic(rec)
				}
			}
		}()
		f(child)
	}()
	return len(rr.state.failedPaths) == before
}

// TestWhoKit_ReferenceAdapterPassesAllRows proves that a faithful dual-form
// WhoServe + StartServe adapter passes all 29 canonical rows (Groups A-D,
// Row 20j ordspan-, Row 22-25 non-regression/scale/marked-30k, Rows 26-29
// StartServe, Row 29 two-form parity, and 200/300 concurrent callers) cleanly
// under -race.
func TestWhoKit_ReferenceAdapterPassesAllRows(t *testing.T) {
	h := newRefHarness(mutNone)
	Run(t, h.adapter())
}

// TestWhoKit_RunStartServeStandalone proves RunStartServe can be invoked
// independently by parsers wiring mocknoise.StartServe.
func TestWhoKit_RunStartServeStandalone(t *testing.T) {
	h := newRefHarness(mutNone)
	RunStartServe(t, h.adapter())
}

// TestWhoKit_MutantsFailRed proves that EVERY row in whokit catches its target
// Half 1+2 regression by running 28 deliberately wrong mutant adapters through
// runWith and asserting each mutant fails RED on the exact owning row prefix.
func TestWhoKit_MutantsFailRed(t *testing.T) {
	mutants := []struct {
		name          string
		fault         mutFault
		wantRowPrefix string
	}{
		{"Row01_whole_false_caches_partial", mutWholeFalseCachesPartial, "Row01_"},
		{"Row02_load_error_hard_refuses", mutLoadErrorHardRefuses, "Row02_"},
		{"Row03_restreams_after_visitor_stop", mutReStreamsAfterVisitorStop, "Row03_"},
		{"Row04_skips_corrupt_as_complete", mutSkipsCorruptRecordingAsComplete, "Row04_"},
		{"Row04_unbounded_live_decode_over_4mib", mutUnboundedLiveDecodeOver4MiB, "Row04_"},
		{"Row05_hard_refuses_when_index_incomplete", mutHardRefusesWhenIndexIncomplete, "Row05_"},
		{"Row06_collapses_distinct_shapes", mutCollapsesDistinctShapes, "Row06_"},
		{"Row06_splits_equivalent_shapes", mutSplitsEquivalentShapes, "Row06_"},
		{"Row06_ignores_cache_namespace", mutIgnoresCacheNamespace, "Row06_"},
		{"Row06_raw_payload_in_shape_key", mutRawPayloadInShapeKey, "Row06_"},
		{"Row07_no_singleflight_200_builds", mutNoSingleflight200Builds, "Row07_"},
		{"Row07_waiter_poison_drops_pii_meta", mutWaiterPoisonDropsPIIMeta, "Row07_"},
		{"Row08_cancel_waiter_poisons_peers", mutCancelWaiterPoisonsPeers, "Row08_"},
		{"Row09_ignores_restage_mid_build", mutIgnoresRestageMidBuild, "Row09_"},
		{"Row09_ignores_rules_gen_bump", mutIgnoresRulesGenBump, "Row09_"},
		{"Row09_ignores_reset_and_close", mutIgnoresResetAndClose, "Row09_"},
		{"Row10_eviction_desyncs_side_cache", mutEvictionDesyncsSideCache, "Row10_"},
		{"Row11_caller1_restricted_view_leaks", mutCaller1RestrictedViewLeaks, "Row11_"},
		{"Row12_never_refuses_unknown_who", mutNeverRefusesUnknownWHO, "Row12_"},
		{"Row13_steals_wrong_customer_or_cursor", mutStealsWrongCustomerOrSharedCursor, "Row13_"},
		{"Row14_fast_refuses_masked_or_redacted", mutFastRefusesMaskedOrRedactedOrVars, "Row14_"},
		{"Row15_refuses_delivered_fake", mutRefusesDeliveredFake, "Row15_"},
		{"Row16_ignores_user_or_req_body_noise", mutIgnoresUserOrReqBodyNoise, "Row16_"},
		{"Row17_refuses_dynamic_uuid_or_inbound", mutRefusesDynamicUUIDOrInbound, "Row17_"},
		{"Row18_collapses_dup_json_or_float53", mutCollapsesDupJSONOrFloat53, "Row18_"},
		{"Row19_passes_narrowed_slice_to_decision_s3", mutPassesNarrowedSliceToDecisionS3, "Row19_"},
		{"Row20_serves_excluded_hidden_or_unclear", mutServesExcludedOrHiddenOrUnclear, "Row20_"},
		{"Row20j_refuses_ordspan_open_test_write", mutRefusesOrdspanOpenTestWrite, "Row20_"},
		{"Row21_form_b_diverges_from_form_a", mutFormBDivergesFromFormA, "Row21_"},
		{"Row22_takes_away_right_answer_without_driver", mutTakesAwayRightAnswerWithoutDriver, "Row22_"},
		{"Row23_scale30k_excess_loads_per_answer", mutScale30kExcessLoadsPerAnswer, "Row23_"},
		{"Row23_scale30k_copies_list_per_caller", mutScale30kCopiesListPerCaller, "Row23_"},
		{"Row24_refuses_app_made_uuid_in_open_test", mutRefusesAppMadeUUIDInOpenTest, "Row24_"},
		{"Row25_req_body_noise_disables_index_on_other_places", mutReqBodyNoiseDisablesIndex, "Row25_"},
		{"Row26_startserve_builds_per_caller", mutStartServe300BuildsPerCaller, "Row26_"},
		{"Row26b_startserve_counter_rules_out_customer", mutStartServeCounterRulesOutCustomer, "Row26_"},
		{"Row26c_startserve_caps_at_64_misses_last_of_2000", mutStartServeCapsAt64MissesLastOf2000, "Row26_StartServe300SimilarCallsCounts/exact_match_last_of_2000_found_by_key_first"},
		{"Row27_startserve_serves_wrong_who_on_key_hit", mutStartServeServesWrongWHOOnKeyHit, "Row27_"},
		{"Row28_startserve_accepts_unreadable_who", mutStartServeAcceptsUnreadableWHO, "Row28_"},
		{"Row29_startserve_ambiguous_rebuilds_per_caller", mutStartServeAmbiguousDoesNotFallbackOnce, "Row29_"},
		{"Row29b_startserve_nothing_fits_rebuilds_per_caller", mutStartServeNothingFitsRebuildsPerCaller, "Row29_StartServeExactlyOneLeftElseWayBeforeOncePerShape/nothing_fits_300_calls_one_build_zero_served"},
		{"Row30_refuses_when_shape_has_masked_or_cut_who", mutRefusesWhenShapeHasMaskedOrCutWHO, "Row30_"},
		{"Row31_serves_unrecorded_c_masked_email", mutRow31ServesUnrecordedCMaskedEmail, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/email_"},
		{"Row31_serves_unrecorded_c_masked_custom_pattern", mutRow31ServesUnrecordedCMaskedCustomPattern, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/custom_pattern_"},
		{"Row31_refuses_masked_constant_not_in_inbound", mutRow31RefusesMaskedConstantNotInInbound, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/constant_masked_not_in_inbound_stays_answered"},
		{"Row32_masked_email_ignores_equal_first_serves_a_for_b", mutRow32MaskedEmailIgnoresEqualFirstServesAForB, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/email_masked"},
		{"Row32_equal_first_200_callers_swaps_order", mutRow32EqualFirst200CallersSwapsOrder, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/200_callers_clear_and_masked_b_before_a"},
		{"Row31_no_real_entry_adapter_fails_red", mutRow31NoRealEntryAdapter, "Row31_"},
		{"Row31_skips_open_large_door", mutRow31SkipsOpenLargeDoor, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_open_large_"},
		{"Row31_skips_pause_between_door", mutRow31SkipsPauseBetweenDoor, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_pause_between_"},
		{"Row31_skips_before_first_test_door", mutRow31SkipsBeforeFirstTestDoor, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_before_first_test_"},
		{"Row31_skips_closest_fallback_door", mutRow31SkipsClosestFallbackDoor, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_closest_fallback_"},
		{"Row32_skips_door_equal_first", mutRow32SkipsDoorEqualFirst, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/door_"},
	}

	for _, tc := range mutants {
		m := tc
		t.Run(m.name, func(t *testing.T) {
			st := &recordingState{wantPrefix: m.wantRowPrefix}
			rec := &recordingRunner{t: t, state: st}
			h := newRefHarness(m.fault)
			runWith(rec, h.adapter())

			if len(st.failedPaths) == 0 {
				t.Fatalf("mutant %q unexpectedly PASSED whokit (must fail RED on %s*)", m.name, m.wantRowPrefix)
			}
			matched := false
			for _, fp := range st.failedPaths {
				if strings.HasPrefix(fp, m.wantRowPrefix) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("mutant %q failed, but NOT on expected row %s*: failedPaths=%v", m.name, m.wantRowPrefix, st.failedPaths)
			}
		})
	}
}

func TestWhoKit_AllUUIDsPassHighEntropy(t *testing.T) {
	// Verify fixed kit UUIDs and generated sequences satisfy RFC 4122 v4 and
	// dynamicval.IsUUID's high-entropy threshold (2.4 bits/char, >=6 distinct
	// hex digits, max freq <=14; kitUUID guarantees >=2.8, >=10, <=8).
	seen := make(map[string]string)
	check := func(label, u string) {
		t.Helper()
		if !kitUUIDHasHighEntropy(u, 2.8, 10, 8) {
			t.Fatalf("%s UUID %q fails high-entropy v4 check", label, u)
		}
		if prev, dup := seen[u]; dup {
			t.Fatalf("duplicate UUID %q for %s and %s", u, prev, label)
		}
		seen[u] = label
	}
	check("uuidRec1", uuidRec1)
	check("uuidRec2", uuidRec2)
	check("uuidRec3", uuidRec3)
	check("uuidLive1", uuidLive1)
	check("uuidLive2", uuidLive2)
	for _, fam := range []string{"rec-seq", "live-seq", "cust-22", "cust-24", "cust-live", "start-raw", "start-29-rec", "start-29-live", "r31-em-v3", "r31-em-mod", "r31-pat-v3", "r31-pat-mod", "r31-const", "r31-bt", "r31-lg-email", "r31-lg-custom", "r31-p-email", "r31-p-custom", "r31-st-email", "r31-st-custom", "r31-fb-email", "r31-fb-custom", "r32-num-clr", "r32-num-msk", "r32-em-clr", "r32-em-msk", "r32-em-bare", "r32-ph-clr", "r32-ph-msk", "r32-200"} {
		for i := 1; i <= 128; i++ {
			u := kitUUID(fam, i)
			check(fmt.Sprintf("%s:%d", fam, i), u)
			if got := kitUUID(fam, i); got != u {
				t.Fatalf("kitUUID(%q,%d) not deterministic: %q != %q", fam, i, got, u)
			}
		}
	}

	// Guard against any future low-entropy literal UUID sneaking into whokit/*.go.
	uuidRe := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob *.go: %v", err)
	}
	for _, fn := range files {
		raw, err := os.ReadFile(fn)
		if err != nil {
			t.Fatalf("read %s: %v", fn, err)
		}
		for _, m := range uuidRe.FindAllString(string(raw), -1) {
			if !kitUUIDHasHighEntropy(m, 2.4, 6, 14) {
				t.Fatalf("low-entropy literal UUID %q in %s fails dynamicval.IsUUID threshold", m, fn)
			}
		}
	}
}
