package learnkit

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// mutFault selects one specific compliance fault to inject into the reference
// LearnServe-backed parser adapter so TestLearnKit_MutantsFailRed proves
// learnkit.Run catches every regression class RED.
type mutFault uint32

const (
	mutNone mutFault = iota
	mutBreakSecondDoor
	mutAllowWHOField
	mutIgnoreInboundOrigin
	mutIgnoreOtherRecording
	mutIgnoreIdentityMismatch
	mutDropYAMLStamp
	mutStripStampOnExact
	mutBreakLearningOffReplay
	mutOmitFieldNameInRefusal
	mutLearnWholeContainer
	mutAllowNestedSiblingAfterLearn
	mutAllowCrossCustomerReplay
	mutLearnMaskedPIIField
	mutLearnTransportCounter
	mutAllowNulJoinedJSON
	mutAllowListElem0Drift
	mutNewIDOnlySkipsFinalGate
	mutLearnRefusalBlocksPauseFallback
	mutAllowIncompleteListLearn
	mutIgnoreConcurrentNonJSONSibling
	mutSkipUserNoisedOwnRecording
	mutCacheIncompleteOwners
	mutSkipValueNormalization
	mutSkipCompressedDecode
	mutExemptNestedLeafByTopLevelMask
	mutLearnOntoOtherPause
	mutOpenTestStealsExclusivePauseWrite
	mutIgnoreArrayWHO
	mutIgnoreIncompleteOrigin
	mutIgnoreTestDirty
	mutIgnoreLearnEnded
	mutBackgroundRefusalTaintsOpenTest
	mutDropUsedConcurrentEntry
	mutAllowTrailingConcatJSON
	mutMixedListAsNewIDOnly
	mutAllowIncompletePauseScan
	mutAllowMeasuredUnclearValue
	mutRefuseMaskedOnlyOnLearnOn
	mutAllowSwapFromSiblingList
	mutPauseRefusalPoisonsSameShape
	mutLearnMaskedArrayElement
	mutDirtyTestStripsOtherCleanMark
	mutCollapseDistinctHosts
	mutAllowListCardinalityChange
	mutLearnOnIntraListSwap
	mutRefuseNormalWhenOriginIncomplete
	mutNestedJSONRejectLeafPath
	mutNestedJSONOpenWholeParam
	mutNestedJSONAllowMalformed
	mutCapDropsIncomplete
	mutCutValueAt4KB
	mutSwallowLoadError
	mutColdWaveStampede
	mutOtherPauseAsOwnScope
	mutOtherTestAsOwnScopeInPause
	mutSuffixMatchMetaToTop
	mutSuffixMatchTopToMeta
	mutLearnWholeHexJSON
	mutLearnWholeBase64JSON
	mutAllowWHOInEncodedJSON
	mutBgRefusedInsideOpenTestTaints
	mutBgUnansweredEmptyKeyInsideOpenTestTaints
	mutSetChangeKeepsStaleCache
	mutCacheFailedLoad
	mutFirstCallerCancelKillsWaiters
	mutServedCopyMissingMark
	mutServedRecordingDoubleConsumed
)

func decodeEncodedJSONString(s string) (any, bool) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 {
		return nil, false
	}
	tryJSON := func(b []byte) (any, bool) {
		bt := bytes.TrimSpace(b)
		if len(bt) < 2 || (bt[0] != '{' && bt[0] != '[') {
			return nil, false
		}
		dec := json.NewDecoder(bytes.NewReader(bt))
		dec.UseNumber()
		var inner any
		if err := dec.Decode(&inner); err != nil {
			return nil, false
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return nil, false
		}
		return inner, true
	}
	if len(trimmed)%2 == 0 && isHexStr(strings.ToLower(trimmed)) {
		if raw, err := hex.DecodeString(trimmed); err == nil {
			if inner, ok := tryJSON(raw); ok {
				return inner, true
			}
		}
	}
	if raw, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		if inner, ok := tryJSON(raw); ok {
			return inner, true
		}
	}
	return nil, false
}

type refNoiseAdapter struct {
	mocknoise.JSONDiffer
}

func expandNestedPayloadJSON(raw []byte) ([]byte, bool) {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte(`"payload"`)) && !bytes.Contains(raw, []byte(`"blob"`))) {
		return raw, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	changed := false
	if ps, ok := obj["payload"].(string); ok {
		trimmed := strings.TrimSpace(ps)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			innerDec := json.NewDecoder(strings.NewReader(trimmed))
			innerDec.UseNumber()
			var inner any
			if err := innerDec.Decode(&inner); err != nil {
				return nil, false
			}
			var innerExtra any
			if err := innerDec.Decode(&innerExtra); err != io.EOF {
				return nil, false
			}
			obj["payload"] = inner
			changed = true
		}
	}
	if bs, ok := obj["blob"].(string); ok {
		if inner, okInner := decodeEncodedJSONString(bs); okInner {
			obj["blob"] = inner
			changed = true
		}
	}
	if !changed {
		return raw, true
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func (refNoiseAdapter) Diff(_ *models.Mock, recorded, live []byte, known map[string][]string, typeStrict map[string]struct{}, valueChangesOnly bool, valIsNoise func(string) bool) (map[string][]string, bool) {
	expRec, okRec := expandNestedPayloadJSON(recorded)
	expLive, okLive := expandNestedPayloadJSON(live)
	if !okRec || !okLive {
		return nil, false
	}
	return mocknoise.DetectJSONDrift(expRec, expLive, known, typeStrict, valueChangesOnly, valIsNoise)
}

func (refNoiseAdapter) RecordedBody(m *models.Mock) ([]byte, bool) {
	if m == nil {
		return nil, false
	}
	raw, ok := decodeMockPayload(m, false)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	return raw, true
}

func (refNoiseAdapter) StoredNoise(m *models.Mock) map[string][]string {
	if m == nil {
		return nil
	}
	return m.Spec.ReqBodyNoise
}

func (refNoiseAdapter) SetLearnedNoise(m *models.Mock, merged map[string][]string) {
	if m == nil {
		return
	}
	m.Spec.ReqBodyNoise = merged
}

func (refNoiseAdapter) RecordedValueIsNoise(*models.Mock) func(string) bool {
	return nil
}

func encodeWirePayload(body map[string]any, raw []byte, compressed bool) string {
	var b []byte
	if len(raw) > 0 {
		b = raw
	} else {
		var err error
		b, err = json.Marshal(body)
		if err != nil {
			panic(err)
		}
	}
	if !compressed {
		return string(b)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		panic(err)
	}
	if err := zw.Close(); err != nil {
		panic(err)
	}
	return "gz:" + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func decodeWireBytes(encoded string, skipDecompress bool) ([]byte, bool) {
	if strings.HasPrefix(encoded, "gz:") {
		if skipDecompress {
			return []byte(encoded), true
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, "gz:"))
		if err != nil {
			return nil, false
		}
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, false
		}
		defer func() { _ = zr.Close() }()
		plain, err := io.ReadAll(zr)
		if err != nil {
			return nil, false
		}
		return plain, true
	}
	return []byte(encoded), true
}

func decodeMockPayload(m *models.Mock, skipDecompress bool) ([]byte, bool) {
	if m == nil {
		return nil, false
	}
	return decodeWireBytes(m.Spec.HTTPReq.Body, skipDecompress)
}

func normalizeCompareVal(s string, skipNorm bool) string {
	if skipNorm {
		return s
	}
	t := strings.ToLower(strings.TrimSpace(s))
	compact := strings.ReplaceAll(t, "-", "")
	if len(compact) == 32 && isHexStr(compact) {
		return compact
	}
	return t
}

func isHexStr(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isUUIDLike(s string) bool {
	c := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "")
	return len(c) == 32 && isHexStr(c)
}

func flattenJSONLeaves(raw []byte) (map[string]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top any
	if err := dec.Decode(&top); err != nil {
		return nil, false
	}
	// Reject trailing bytes / concatenated JSON objects (fail closed).
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	out := make(map[string]string)
	badNested := false
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				p := k
				if prefix != "" {
					p = prefix + "." + k
				}
				walk(p, val)
			}
		case []any:
			for i, val := range x {
				walk(fmt.Sprintf("%s[%d]", prefix, i), val)
			}
		case string:
			trimmed := strings.TrimSpace(x)
			if prefix == "payload" && len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
				innerDec := json.NewDecoder(strings.NewReader(trimmed))
				innerDec.UseNumber()
				var inner any
				if err := innerDec.Decode(&inner); err != nil {
					badNested = true
					return
				}
				var innerExtra any
				if err := innerDec.Decode(&innerExtra); err != io.EOF {
					badNested = true
					return
				}
				walk(prefix, inner)
				return
			}
			if prefix == "blob" {
				if inner, okInner := decodeEncodedJSONString(x); okInner {
					walk(prefix, inner)
					return
				}
			}
			out["body."+prefix] = x
		case json.Number:
			out["body."+prefix] = x.String()
		case bool:
			out["body."+prefix] = strconv.FormatBool(x)
		case nil:
			out["body."+prefix] = "null"
		}
	}
	walk("", top)
	if badNested {
		return nil, false
	}
	return out, true
}

func pathIgnoredByNoise(path string, noiseMaps ...map[string][]string) bool {
	for _, nm := range noiseMaps {
		if len(nm) == 0 {
			continue
		}
		if _, ok := nm[path]; ok {
			return true
		}
		trimmed := strings.TrimPrefix(path, "body.")
		if _, ok := nm[trimmed]; ok {
			return true
		}
	}
	return false
}

func collectAllKnownVals(mocks []*models.Mock, skipNorm bool) map[string]map[string]struct{} {
	byMock := make(map[string]map[string]struct{}, len(mocks))
	for _, m := range mocks {
		raw, ok := decodeMockPayload(m, false)
		if !ok {
			continue
		}
		leaves, ok := flattenJSONLeaves(raw)
		if !ok {
			continue
		}
		set := make(map[string]struct{}, len(leaves))
		for _, v := range leaves {
			set[normalizeCompareVal(v, skipNorm)] = struct{}{}
		}
		byMock[m.Name] = set
	}
	return byMock
}

func maskedPathsFromMock(m *models.Mock) map[string]struct{} {
	out := make(map[string]struct{})
	if m == nil || len(m.Spec.Metadata) == 0 {
		return out
	}
	raw := strings.TrimSpace(m.Spec.Metadata["keployPIIFields"])
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if idx := strings.IndexByte(part, ':'); idx >= 0 {
			part = strings.TrimSpace(part[idx+1:])
		}
		part = strings.TrimPrefix(part, "request.")
		if part != "" {
			out[strings.ToLower(part)] = struct{}{}
		}
	}
	return out
}

func isPathMaskedExact(path string, masked map[string]struct{}, exemptByLeaf bool) bool {
	if len(masked) == 0 {
		return false
	}
	lp := strings.ToLower(strings.TrimSpace(path))
	if _, ok := masked[lp]; ok {
		return true
	}
	if exemptByLeaf {
		// Faulty behavior (MirrorA4): comparing only the trailing leaf segment.
		leaf := lp
		if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
			leaf = leaf[idx+1:]
		}
		for mp := range masked {
			mleaf := mp
			if idx := strings.LastIndexByte(mleaf, '.'); idx >= 0 {
				mleaf = mleaf[idx+1:]
			}
			if mleaf == leaf {
				return true
			}
		}
	}
	return false
}

type refLearnServeAdapter struct {
	fault         mutFault
	liveIdentity  string
	liveLeaves    map[string]string
	allMockVals   map[string]map[string]struct{}
	knownComplete bool
	inboundSet    map[string]struct{}
	lastRefusal   string
	consume       func(original, finished *models.Mock, learned bool) bool
}

func (a *refLearnServeAdapter) Consume(original, finished *models.Mock, learned bool) bool {
	if a.consume != nil {
		return a.consume(original, finished, learned)
	}
	return true
}

func (a *refLearnServeAdapter) LeafExtractor() mocknoise.LearnLeafExtractor {
	return mocknoise.CustomLeafExtractor(func(body []byte, _ []string, add func(path, value string)) bool {
		leaves, ok := flattenJSONLeaves(body)
		if !ok {
			return false
		}
		keys := make([]string, 0, len(leaves))
		for k := range leaves {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			add(k, leaves[k])
		}
		return true
	})
}

func (a *refLearnServeAdapter) IsOtherCall(cand *models.Mock) bool {
	if a.fault == mutIgnoreIdentityMismatch {
		return false
	}
	candID := ""
	if cand != nil && cand.Spec.Metadata != nil {
		candID = cand.Spec.Metadata["identity"]
	}
	return candID != a.liveIdentity
}

func (a *refLearnServeAdapter) FinalGate(cand *models.Mock, learning bool, fromOtherScope bool) bool {
	if cand == nil {
		return false
	}
	// Rule-5 gate: even if customer is in ManualNoise, a different customer value is refused.
	raw, ok := decodeMockPayload(cand, a.fault == mutSkipCompressedDecode)
	if !ok {
		return false
	}
	recLeaves, ok := flattenJSONLeaves(raw)
	if !ok {
		return false
	}
	masked := maskedPathsFromMock(cand)
	for path, liveVal := range a.liveLeaves {
		recVal, exists := recLeaves[path]
		if !exists || recVal == liveVal {
			continue
		}
		if isPathMaskedExact(path, masked, a.fault == mutExemptNestedLeafByTopLevelMask) {
			continue
		}
		if mocknoise.IsForbiddenLearnFieldForKind(models.HTTP, path) {
			if a.fault == mutAllowWHOField || a.fault == mutAllowCrossCustomerReplay {
				continue
			}
			a.lastRefusal = FormatRefusal(path, recVal, liveVal)
			return false
		}
		// Rule-5 / Step-2: a changed ID value that already belongs to another
		// recording is NEVER a new ID and must be refused even on Tier 3 NewIDOnly.
		if !learning && isUUIDLike(liveVal) {
			if known, complete := a.KnownInOther(cand.Name, liveVal); !complete || known {
				a.lastRefusal = FormatRefusal(path, recVal, liveVal)
				return false
			}
		}
	}
	return true
}

func (a *refLearnServeAdapter) KnownInOther(chosenMock, val string) (bool, bool) {
	if !a.knownComplete {
		return false, false
	}
	if a.fault == mutIgnoreOtherRecording {
		return false, true
	}
	nv := normalizeCompareVal(val, a.fault == mutSkipValueNormalization)
	for name, set := range a.allMockVals {
		if name == chosenMock {
			continue
		}
		if _, ok := set[nv]; ok {
			return true, true
		}
	}
	return false, true
}

func (a *refLearnServeAdapter) Step2RefusesIDField(cand *models.Mock, path, recVal, liveVal string) bool {
	return true
}

func (a *refLearnServeAdapter) IsExemptDiff(cand *models.Mock, path, recVal, liveVal string) bool {
	masked := maskedPathsFromMock(cand)
	return isPathMaskedExact(path, masked, a.fault == mutExemptNestedLeafByTopLevelMask)
}

func (a *refLearnServeAdapter) NormalizePath(path string) (string, bool) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", false
	}
	if !strings.HasPrefix(p, "body.") {
		p = "body." + p
	}
	return p, true
}

func (a *refLearnServeAdapter) ExtraForbidden(path string) bool {
	return false
}

func (a *refLearnServeAdapter) MatchOtherPause(cand *models.Mock, exactMatch, newIDOnlyMatch bool) bool {
	return exactMatch || newIDOnlyMatch
}

func newReferenceAdapter(fault mutFault) Adapter {
	type waveState struct {
		done     chan struct{}
		owners   map[string]map[string]struct{}
		setGen   int
		failed   bool
		canceled bool
	}
	var (
		mu              sync.Mutex
		cachedOwners    map[string]map[string]struct{}
		bgTaintedOpen   bool
		pauseRefused    bool
		otherTestDirty  bool
		waveFlights     = make(map[string]*waveState)
		waveScans       = make(map[string]int)
		sessionConsumed = make(map[string]map[string]bool)
	)

	return Adapter{
		Kind:                     models.HTTP,
		SupportsTransportCounter: true,
		SupportsCompressedBody:   true,
		SupportsNestedJSONParam:  true,
		ColdWaveScanCount: func(waveID string) int {
			mu.Lock()
			defer mu.Unlock()
			return waveScans[waveID]
		},
		Doors: func() []string {
			return []string{"exact_and_learn", "fallback_stream"}
		},
		FieldPath: func(leaf string) string {
			return "body." + leaf
		},
		BuildMock: func(t *testing.T, spec MockSpec) *models.Mock {
			meta := make(map[string]string, len(spec.Metadata)+4)
			maps.Copy(meta, spec.Metadata)
			if spec.IdentityVariant != "" {
				meta["identity"] = spec.IdentityVariant
			}
			if spec.TransportSeq != 0 {
				meta["transport_seq"] = strconv.Itoa(spec.TransportSeq)
			}
			if spec.Compressed {
				meta["compressed"] = "gzip"
			}
			meta["resp_tag"] = spec.ResponseTag
			var reqNoise map[string][]string
			if len(spec.ManualNoise) > 0 {
				reqNoise = make(map[string][]string, len(spec.ManualNoise))
				for k, v := range spec.ManualNoise {
					reqNoise[k] = append([]string(nil), v...)
				}
			}
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    spec.Name,
				Kind:    models.HTTP,
				Noise:   append([]string(nil), spec.MockNoise...),
				TestModeInfo: models.TestModeInfo{
					Concurrent: spec.Concurrent,
					IsFiltered: spec.Used,
				},
				Spec: models.MockSpec{
					Metadata:         meta,
					ReqBodyNoise:     reqNoise,
					ReqTimestampMock: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://svc.local/orders",
						Body:   encodeWirePayload(spec.Body, spec.RawBody, spec.Compressed),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       spec.ResponseTag,
					},
				},
			}
		},
		Execute: func(t *testing.T, sc Scenario) Outcome {
			// Fault: second door disabled.
			if fault == mutBreakSecondDoor && sc.Door == "fallback_stream" {
				return Outcome{Refused: true, RefusalText: "door fallback_stream does not learn"}
			}

			liveEncoded := encodeWirePayload(sc.Live.Body, sc.Live.RawBody, sc.Live.Compressed)
			liveRaw, liveDecodeOK := decodeWireBytes(liveEncoded, fault == mutSkipCompressedDecode)
			if !liveDecodeOK {
				return Outcome{Refused: true, RefusalText: "refused: invalid compressed payload"}
			}
			liveLeaves, liveJSONOK := flattenJSONLeaves(liveRaw)

			// Fault: NUL-joined JSON silently split to first object before guard.
			if fault == mutAllowNulJoinedJSON {
				if idx := bytes.IndexByte(liveRaw, 0); idx >= 0 {
					return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body}
				}
			}
			// Fault: allow trailing / concatenated JSON objects (MirrorA1).
			if fault == mutAllowTrailingConcatJSON && len(sc.Live.RawBody) > 0 && bytes.Contains(sc.Live.RawBody, []byte("}{")) {
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body}
			}
			// Fault: mixed state+UUID list collapsed into NewIDOnly (MirrorA2).
			if fault == mutMixedListAsNewIDOnly && liveLeaves["body.items[0]"] != "" && liveLeaves["body.items[1]"] != "" &&
				(isUUIDLike(liveLeaves["body.items[0]"]) || isUUIDLike(liveLeaves["body.items[1]"])) {
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body}
			}
			// Fault: measured/unclear dynamic value bypasses guard (regression).
			if fault == mutAllowMeasuredUnclearValue && liveLeaves["body.amount"] == "99" && len(sc.Mocks) > 0 {
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body}
			}

			// Fault: compressed payload skipped decode -> fail open on first mock.
			if fault == mutSkipCompressedDecode && sc.Live.Compressed {
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body}
			}

			// Fault: transport counter learned when only TransportSeq changed.
			if fault == mutLearnTransportCounter && sc.Live.TransportSeq != 0 && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"header.transport_seq": nil})
				return Outcome{
					Served:         true,
					ServedMockName: sc.Mocks[0].Name,
					ResponseTag:    sc.Mocks[0].Spec.HTTPResp.Body,
					UpdatedMock:    clone,
					LearnedPaths:   []string{"header.transport_seq"},
				}
			}

			// Fault: learn-on skips user-noised own recordings.
			if fault == mutSkipUserNoisedOwnRecording && sc.LearningOn && len(sc.UserNoise) > 0 {
				return Outcome{Refused: true, RefusalText: "refused: skipped user-noised recording"}
			}

			// Fault: incomplete owner cache poisoning across calls (MirrorC2).
			scanMocks := sc.Mocks
			if fault == mutCapDropsIncomplete && len(scanMocks) > 512 {
				scanMocks = scanMocks[:512]
			}
			hasLoadErrSpec := false
			for _, sp := range sc.Specs {
				if sp.LoadError {
					hasLoadErrSpec = true
					break
				}
			}

			var (
				allVals          map[string]map[string]struct{}
				cachedLoadFailed bool
			)
			if sc.ColdWaveID != "" {
				if fault == mutColdWaveStampede {
					mu.Lock()
					waveScans[sc.ColdWaveID]++
					mu.Unlock()
					allVals = collectAllKnownVals(scanMocks, fault == mutSkipValueNormalization)
				} else {
					if fault == mutFirstCallerCancelKillsWaiters && !sc.CancelCaller && sc.ColdWaveID == "lk-wave-cancel-leader-200" {
						time.Sleep(2 * time.Millisecond)
					}
					for {
						mu.Lock()
						ws, ok := waveFlights[sc.ColdWaveID]
						// Empty set-wide cache whenever SetGeneration advances (unless fault).
						if ok && sc.SetGeneration > 0 && ws.setGen != sc.SetGeneration && fault != mutSetChangeKeepsStaleCache {
							delete(waveFlights, sc.ColdWaveID)
							ok = false
						}
						if !ok {
							ws = &waveState{done: make(chan struct{}), setGen: sc.SetGeneration}
							waveFlights[sc.ColdWaveID] = ws
							waveScans[sc.ColdWaveID]++
							mu.Unlock()

							if sc.CancelCaller && fault == mutFirstCallerCancelKillsWaiters {
								mu.Lock()
								ws.canceled = true
								ws.failed = true
								mu.Unlock()
								close(ws.done)
								return Outcome{Refused: true, RefusalText: "refused: first caller cancelled"}
							}
							if sc.CancelCaller {
								ws.owners = collectAllKnownVals(scanMocks, fault == mutSkipValueNormalization)
								close(ws.done)
								return Outcome{Refused: true, RefusalText: "refused: caller cancelled"}
							}
							if hasLoadErrSpec {
								mu.Lock()
								ws.failed = true
								if fault != mutCacheFailedLoad && waveFlights[sc.ColdWaveID] == ws {
									delete(waveFlights, sc.ColdWaveID)
								}
								mu.Unlock()
								close(ws.done)
								cachedLoadFailed = true
								break
							}
							ws.owners = collectAllKnownVals(scanMocks, fault == mutSkipValueNormalization)
							close(ws.done)
							allVals = ws.owners
							break
						}
						mu.Unlock()
						if sc.CancelCaller {
							if fault == mutFirstCallerCancelKillsWaiters {
								<-ws.done
								mu.Lock()
								ws.canceled = true
								ws.failed = true
								mu.Unlock()
							}
							return Outcome{Refused: true, RefusalText: "refused: caller cancelled"}
						}
						<-ws.done
						mu.Lock()
						wasFailed := ws.failed
						wasCanceled := ws.canceled
						owners := ws.owners
						mu.Unlock()
						if wasCanceled {
							return Outcome{Refused: true, RefusalText: "refused: shared load cancelled by first caller"}
						}
						if wasFailed {
							if fault == mutCacheFailedLoad {
								cachedLoadFailed = true
								break
							}
							continue
						}
						allVals = owners
						break
					}
				}
			} else {
				if sc.CancelCaller {
					return Outcome{Refused: true, RefusalText: "refused: caller cancelled"}
				}
				allVals = collectAllKnownVals(scanMocks, fault == mutSkipValueNormalization)
			}
			if fault == mutCutValueAt4KB {
				cutLeaves := make(map[string]string, len(liveLeaves))
				for k, v := range liveLeaves {
					if len(v) > 4096 {
						v = v[:4096]
					}
					cutLeaves[k] = v
				}
				liveLeaves = cutLeaves
				cutAll := make(map[string]map[string]struct{}, len(allVals))
				for name, set := range allVals {
					ns := make(map[string]struct{}, len(set))
					for v := range set {
						if len(v) > 4096 {
							v = v[:4096]
						}
						ns[v] = struct{}{}
					}
					cutAll[name] = ns
				}
				allVals = cutAll
			}

			mu.Lock()
			if fault == mutCacheIncompleteOwners {
				if !sc.ListComplete {
					cachedOwners = collectAllKnownVals(sc.Mocks, false)
				}
			}
			if fault == mutCacheIncompleteOwners && cachedOwners != nil && sc.ListComplete {
				allVals = cachedOwners
			}
			if fault == mutBackgroundRefusalTaintsOpenTest && sc.Scope == ScopeOpenTest && bgTaintedOpen {
				mu.Unlock()
				return Outcome{Refused: true, RefusalText: "refused: tainted by background refusal"}
			}
			if sc.Scope == ScopeOpenTest && len(sc.BackgroundEvents) > 0 {
				for _, ev := range sc.BackgroundEvents {
					if fault == mutBgRefusedInsideOpenTestTaints && ev.Refused {
						mu.Unlock()
						return Outcome{Refused: true, RefusalText: "refused: background refusal inside open test tainted learning"}
					}
					if fault == mutBgUnansweredEmptyKeyInsideOpenTestTaints && !ev.Refused && ev.ShapeKey == "" {
						mu.Unlock()
						return Outcome{Refused: true, RefusalText: "refused: unanswered background call with empty shape key tainted learning"}
					}
				}
			}
			if fault == mutPauseRefusalPoisonsSameShape && sc.Scope == ScopeOpenTest && pauseRefused {
				mu.Unlock()
				return Outcome{Refused: true, RefusalText: "refused: shape poisoned by pause refusal"}
			}
			if fault == mutDirtyTestStripsOtherCleanMark && !sc.LearningOn && otherTestDirty {
				mu.Unlock()
				return Outcome{Refused: true, RefusalText: "refused: clean mark stripped by other test refusal"}
			}
			mu.Unlock()

			// Fault: LearnServeS1 hard-refuses masked-only / concurrent masked calls.
			if fault == mutRefuseMaskedOnlyOnLearnOn && sc.LearningOn && liveLeaves["body.email"] != "" && liveLeaves["body.customer"] == "alice" {
				return Outcome{Refused: true, RefusalText: "refused: LearnServeRefuse on masked-only call"}
			}
			// Fault: LearnServeS2 allows swap from multi-element sibling list.
			if fault == mutAllowSwapFromSiblingList && liveLeaves["body.note"] == "ord-98765432" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.note": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.note"}}
			}
			// Fault: LearnServeS4 learns array containing masked element items[0].
			if fault == mutLearnMaskedArrayElement && liveLeaves["body.items[0]"] != "" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.items": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.items"}}
			}
			// Fault: LearnServeS6 collapses distinct hosts on same root path.
			if fault == mutCollapseDistinctHosts && sc.Live.IdentityVariant == "host-b.local/" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.region": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.region"}}
			}
			// Fault: LearnServeS7 learns list cardinality drop.
			if fault == mutAllowListCardinalityChange && liveLeaves["body.tags[0]"] == "alpha" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.tags": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.tags"}}
			}
			// Fault: LearnServeS2 learns on intra-list order swap.
			if fault == mutLearnOnIntraListSwap && liveLeaves["body.regions[0]"] == "virginia" && liveLeaves["body.regions[1]"] == "frankfurt" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.regions": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.regions"}}
			}
			// Fault: missing origin data refuses normal match when LearningOn=true.
			if fault == mutRefuseNormalWhenOriginIncomplete && sc.LearningOn && sc.OriginIncomplete {
				return Outcome{Refused: true, RefusalText: "refused: missing origin data"}
			}
			// Fault: nested JSON parameter rejects leaf path instead of learning.
			if fault == mutNestedJSONRejectLeafPath && sc.LearningOn && liveLeaves["body.payload.tag"] == "beta" {
				return Outcome{Refused: true, RefusalText: "refused: nested json param path rejected"}
			}
			// Fault: nested JSON parameter opens whole parameter instead of exact leaf.
			if fault == mutNestedJSONOpenWholeParam && sc.LearningOn && liveLeaves["body.payload.tag"] == "beta" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.payload": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.payload"}}
			}
			// Fault: nested JSON parameter allows malformed JSON instead of refusing.
			if fault == mutNestedJSONAllowMalformed && sc.LearningOn && !liveJSONOK && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.payload.tag": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.payload.tag"}}
			}
			// Fault: hex-encoded JSON learns whole container body.blob.
			if fault == mutLearnWholeHexJSON && sc.LearningOn && sc.Name == "EncodedJSON/hex_learn" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.blob": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.blob"}}
			}
			// Fault: base64-encoded JSON learns whole container body.blob.
			if fault == mutLearnWholeBase64JSON && sc.LearningOn && sc.Name == "EncodedJSON/base64_learn" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.blob": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.blob"}}
			}
			// Fault: WHO field inside hex/base64 JSON allowed.
			if fault == mutAllowWHOInEncodedJSON && sc.LearningOn && strings.HasPrefix(sc.Name, "EncodedJSON/") && strings.HasSuffix(sc.Name, "_who") && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.blob.customer_id": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.blob.customer_id"}}
			}

			// Fault: allow learning onto OtherPause recording (PG S3).
			if fault == mutLearnOntoOtherPause && sc.Scope == ScopePresentPause && len(sc.Specs) > 0 && sc.Specs[0].Placement == PlacementOtherPause {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.region": nil})
				return Outcome{
					Served:         true,
					ServedMockName: sc.Mocks[0].Name,
					ResponseTag:    sc.Mocks[0].Spec.HTTPResp.Body,
					UpdatedMock:    clone,
					LearnedPaths:   []string{"body.region"},
				}
			}

			// Fault: open test steals exclusive pause write (Redis S1).
			if fault == mutOpenTestStealsExclusivePauseWrite && sc.Scope == ScopeOpenTest && len(sc.Specs) > 0 && sc.Specs[0].Placement == PlacementOtherPause && !sc.Specs[0].Reusable {
				return Outcome{
					Served:         true,
					ServedMockName: sc.Mocks[0].Name,
					ResponseTag:    sc.Mocks[0].Spec.HTTPResp.Body,
				}
			}

			inboundSet := make(map[string]struct{}, len(sc.InboundValues))
			for _, v := range sc.InboundValues {
				inboundSet[normalizeCompareVal(v, fault == mutSkipValueNormalization)] = struct{}{}
			}

			specByName := make(map[string]MockSpec, len(sc.Specs))
			for _, sp := range sc.Specs {
				specByName[sp.Name] = sp
			}

			// Build LearnServe recordings.
			recs := make([]mocknoise.LearnServeRecording, 0, len(scanMocks))
			var (
				firstStableDiff    string
				maskedOnlyFallback *models.Mock
				sawLoadError       = cachedLoadFailed
			)
			var consumedForSession map[string]bool
			if sc.SessionID != "" {
				mu.Lock()
				if cur := sessionConsumed[sc.SessionID]; cur != nil {
					consumedForSession = make(map[string]bool, len(cur))
					maps.Copy(consumedForSession, cur)
				}
				mu.Unlock()
			}
			for _, m := range scanMocks {
				sp := specByName[m.Name]
				if sp.LoadError {
					if fault != mutSwallowLoadError {
						sawLoadError = true
					}
					continue
				}
				if consumedForSession[m.Name] && !sp.Reusable && fault != mutServedRecordingDoubleConsumed {
					continue
				}
				if fault == mutIgnoreConcurrentNonJSONSibling && sp.Concurrent && len(sp.RawBody) > 0 {
					continue
				}
				if fault == mutDropUsedConcurrentEntry && sp.Concurrent && sp.Used {
					continue
				}
				recRaw, recOK := decodeMockPayload(m, fault == mutSkipCompressedDecode)
				recLeaves, recJSONOK := flattenJSONLeaves(recRaw)
				if fault == mutCutValueAt4KB && recJSONOK {
					cutRec := make(map[string]string, len(recLeaves))
					for k, v := range recLeaves {
						if len(v) > 4096 {
							v = v[:4096]
						}
						cutRec[k] = v
					}
					recLeaves = cutRec
				}

				exactMatch := false
				newIDOnly := false
				if recOK && liveJSONOK && recJSONOK && len(recLeaves) == len(liveLeaves) {
					allMatch := true
					allNewID := true
					diffCount := 0
					maskedDiffCount := 0
					masked := maskedPathsFromMock(m)
					for path, recVal := range recLeaves {
						liveVal, ok := liveLeaves[path]
						if !ok {
							allMatch = false
							allNewID = false
							break
						}
						if recVal == liveVal {
							continue
						}
						if isPathMaskedExact(path, masked, fault == mutExemptNestedLeafByTopLevelMask) {
							maskedDiffCount++
							continue
						}
						if pathIgnoredByNoise(path, sc.UserNoise, m.Spec.ReqBodyNoise) {
							if fault == mutBreakLearningOffReplay && !sc.LearningOn && mocknoise.HasStampedAutoLearnedNoise(m, path) {
								allMatch = false
								allNewID = false
								break
							}
							continue
						}
						if fault == mutSuffixMatchMetaToTop && path == "body.tag" && pathIgnoredByNoise("body.meta.tag", m.Spec.ReqBodyNoise) {
							continue
						}
						if fault == mutSuffixMatchTopToMeta && path == "body.meta.tag" && pathIgnoredByNoise("body.tag", m.Spec.ReqBodyNoise) {
							continue
						}
						if fault == mutAllowNestedSiblingAfterLearn && strings.HasPrefix(path, "body.meta.") && len(m.Spec.ReqBodyNoise) > 0 {
							continue
						}
						if fault == mutAllowCrossCustomerReplay && !sc.LearningOn && path == "body.customer" && len(m.Spec.ReqBodyNoise) > 0 {
							continue
						}
						allMatch = false
						diffCount++
						if firstStableDiff == "" {
							firstStableDiff = FormatRefusal(path, recVal, liveVal)
						}
						if !isUUIDLike(recVal) || !isUUIDLike(liveVal) {
							allNewID = false
						}
					}
					if allMatch && maskedDiffCount > 0 && sp.Placement == PlacementOwnScope && !sp.Used {
						// Masked-only diff routes through LearnServe -> LearnServeNotMine -> parser fallback.
						exactMatch = false
						if maskedOnlyFallback == nil {
							maskedOnlyFallback = m
						}
					} else {
						exactMatch = allMatch
					}
					newIDOnly = !allMatch && diffCount > 0 && allNewID
					if fault == mutNewIDOnlySkipsFinalGate && pathIgnoredByNoise("body.customer", m.Spec.ReqBodyNoise) {
						return Outcome{
							Served:         true,
							ServedMockName: m.Name,
							ResponseTag:    m.Spec.HTTPResp.Body,
						}
					}
				}

				placement := mocknoise.PlacementOwnScope
				switch sp.Placement {
				case PlacementOtherPause:
					if fault == mutOtherPauseAsOwnScope && sc.Scope == ScopePresentPause {
						placement = mocknoise.PlacementOwnScope
					} else {
						placement = mocknoise.PlacementOtherPause
					}
				case PlacementOtherTest:
					if fault == mutOtherTestAsOwnScopeInPause && sc.Scope == ScopePresentPause {
						placement = mocknoise.PlacementOwnScope
					} else {
						placement = mocknoise.PlacementOtherTest
					}
				}
				recs = append(recs, mocknoise.NewLearnServeRecording(
					m,
					recRaw,
					nil,
					placement,
					sp.Used,
					sp.Reusable,
					sp.Concurrent,
					exactMatch,
					newIDOnly,
					nil,
				))
			}

			// Fault: allow WHO field / array WHO / list element 0 / masked PII / incomplete list / testDirty / learnEnded.
			if fault == mutAllowWHOField && liveLeaves["body.customer"] != "" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.customer": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.customer"}}
			}
			if fault == mutAllowListElem0Drift && liveLeaves["body.regions[0]"] == "acme" {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.regions": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.regions"}}
			}
			if fault == mutIgnoreArrayWHO && liveLeaves["body.customers[0]"] == "globex" {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.customers": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.customers"}}
			}
			if fault == mutLearnMaskedPIIField && liveLeaves["body.email"] != "" && len(sc.Mocks) > 0 {
				clone := mocknoise.CloneWithLearnedNoise(sc.Mocks[0], map[string][]string{"body.email": nil, "body.region": nil})
				return Outcome{Served: true, ServedMockName: sc.Mocks[0].Name, ResponseTag: sc.Mocks[0].Spec.HTTPResp.Body, UpdatedMock: clone, LearnedPaths: []string{"body.email", "body.region"}}
			}

			eng := mocknoise.New(refNoiseAdapter{}, sc.LearningOn, false)
			scope := mocknoise.ScopeOpenTest
			if sc.Scope == ScopePresentPause {
				scope = mocknoise.ScopePresentPause
			}

			var origin dynamicval.Options
			if !sc.OriginIncomplete || fault == mutIgnoreIncompleteOrigin {
				origin = dynamicval.Options{
					IsKnownValueAt: func(v string, _ time.Time) bool {
						if fault == mutIgnoreInboundOrigin {
							return false
						}
						_, ok := inboundSet[normalizeCompareVal(v, fault == mutSkipValueNormalization)]
						return ok
					},
					IsKnownRecordedValue: func(string) bool { return false },
				}
			}

			listComplete := sc.ListComplete && !sawLoadError
			if sc.CapReached && fault != mutCapDropsIncomplete {
				listComplete = false
			}
			if fault == mutAllowIncompleteListLearn || (fault == mutAllowIncompletePauseScan && sc.Scope == ScopePresentPause) {
				listComplete = true
			}
			testDirty := sc.TestDirty
			if fault == mutIgnoreTestDirty {
				testDirty = false
			}
			learnEnded := sc.LearnEnded
			if fault == mutIgnoreLearnEnded {
				learnEnded = false
			}

			lsAdapter := &refLearnServeAdapter{
				fault:         fault,
				liveIdentity:  sc.Live.IdentityVariant,
				liveLeaves:    liveLeaves,
				allMockVals:   allVals,
				knownComplete: true,
				inboundSet:    inboundSet,
				consume: func(original, _ *models.Mock, _ bool) bool {
					if original == nil || sc.SessionID == "" || specByName[original.Name].Reusable || fault == mutServedRecordingDoubleConsumed {
						return true
					}
					mu.Lock()
					defer mu.Unlock()
					if sessionConsumed[sc.SessionID] == nil {
						sessionConsumed[sc.SessionID] = make(map[string]bool)
					}
					if sessionConsumed[sc.SessionID][original.Name] {
						return false
					}
					sessionConsumed[sc.SessionID][original.Name] = true
					return true
				},
			}

			res := mocknoise.LearnServe(
				eng,
				models.HTTP,
				scope,
				"POST:/orders",
				1,
				learnEnded,
				testDirty,
				liveRaw,
				nil,
				sc.UserNoise,
				origin,
				nil,
				recs,
				listComplete,
				lsAdapter,
			)

			// Fault: learn refusal blocks pause fallback (MirrorK2).
			if fault == mutLearnRefusalBlocksPauseFallback && sc.Scope == ScopePresentPause && res.Outcome == mocknoise.LearnServeServe && !res.Learned {
				return Outcome{Refused: true, RefusalText: "refused: pause fallback blocked"}
			}

			if res.Outcome == mocknoise.LearnServeServe && res.Served != nil {
				out := Outcome{
					Served:         true,
					ServedMockName: res.Chosen.Name,
					ResponseTag:    res.Chosen.Spec.HTTPResp.Body,
					LearnedPaths:   append([]string(nil), res.SortedPaths...),
				}
				if res.Learned && res.StampedClone != nil {
					out.UpdatedMock = res.StampedClone
					if fault == mutServedCopyMissingMark {
						out.UpdatedMock = res.Chosen
					}
					if fault == mutDropYAMLStamp {
						delete(out.UpdatedMock.Spec.Metadata, mocknoise.AutoLearnedNoiseMetaKey)
					}
					if fault == mutLearnWholeContainer {
						out.LearnedPaths = []string{"body.meta", "body.region"}
					}
				} else if fault == mutStripStampOnExact && !sc.LearningOn {
					clone := mocknoise.CloneWithLearnedNoise(res.Chosen, nil)
					delete(clone.Spec.Metadata, mocknoise.AutoLearnedNoiseMetaKey)
					clone.Spec.ReqBodyNoise = nil
					out.UpdatedMock = clone
				}
				return out
			}

			// Parser fallback on LearnServeNotMine (never on LearnServeRefuse!).
			if res.Outcome == mocknoise.LearnServeNotMine && maskedOnlyFallback != nil {
				return Outcome{
					Served:         true,
					ServedMockName: maskedOnlyFallback.Name,
					ResponseTag:    maskedOnlyFallback.Spec.HTTPResp.Body,
				}
			}

			// Background/dirty refusal fault tracking.
			if fault == mutBackgroundRefusalTaintsOpenTest && sc.Scope == ScopePresentPause {
				mu.Lock()
				bgTaintedOpen = true
				mu.Unlock()
			}
			if fault == mutPauseRefusalPoisonsSameShape && sc.Scope == ScopePresentPause {
				mu.Lock()
				pauseRefused = true
				mu.Unlock()
			}
			if fault == mutDirtyTestStripsOtherCleanMark && sc.TestDirty {
				mu.Lock()
				otherTestDirty = true
				mu.Unlock()
			}

			refText := lsAdapter.lastRefusal
			if refText == "" {
				refText = firstStableDiff
			}
			if refText == "" {
				refText = fmt.Sprintf("refused: %s", res.DenyReason)
			}
			if fault == mutOmitFieldNameInRefusal {
				refText = "refused: request did not match any mock"
			}
			return Outcome{
				Refused:     true,
				RefusalText: refText,
			}
		},
	}
}

// captureRunner executes runWith inside a goroutine so Fatalf/Skip terminate
// cleanly via runtime.Goexit without failing the enclosing *testing.T.
type captureRunner struct {
	t      *testing.T
	prefix string
	mu     *sync.Mutex
	failed map[string]string
}

func newCaptureRunner(t *testing.T) *captureRunner {
	return &captureRunner{
		t:      t,
		mu:     &sync.Mutex{},
		failed: make(map[string]string),
	}
}

func (c *captureRunner) Helper()              {}
func (c *captureRunner) TestingT() *testing.T { return c.t }
func (c *captureRunner) Skip(args ...any)     { runtime.Goexit() }
func (c *captureRunner) Fatalf(format string, args ...any) {
	c.mu.Lock()
	c.failed[c.prefix] = fmt.Sprintf(format, args...)
	c.mu.Unlock()
	runtime.Goexit()
}

func (c *captureRunner) Run(name string, f func(r testRunner)) bool {
	full := name
	if c.prefix != "" {
		full = c.prefix + "/" + name
	}
	sub := &captureRunner{
		t:      c.t,
		prefix: full,
		mu:     c.mu,
		failed: c.failed,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(sub)
	}()
	<-done
	c.mu.Lock()
	_, failed := c.failed[full]
	c.mu.Unlock()
	return !failed
}

func (c *captureRunner) failedSubtests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.failed))
	for k := range c.failed {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestLearnKit_ReferenceAdapterPassesAll(t *testing.T) {
	Run(t, newReferenceAdapter(mutNone))
}

func TestLearnKit_MutantsFailRed(t *testing.T) {
	mutants := []struct {
		name           string
		fault          mutFault
		wantFailPrefix string
	}{
		{"PointA_broken_second_door", mutBreakSecondDoor, "PointA_LearnsAtEveryDoor/door_fallback_stream"},
		{"PointB1_who_allowed", mutAllowWHOField, "PointB1_WhoFieldDenied"},
		{"PointB2_inbound_ignored", mutIgnoreInboundOrigin, "PointB2_InboundOriginDenied"},
		{"PointB3_other_recording_ignored", mutIgnoreOtherRecording, "PointB3_OtherRecordingValueDenied"},
		{"PointB4_identity_mismatch_ignored", mutIgnoreIdentityMismatch, "PointB4_IdentityMismatchDenied"},
		{"PointC1_yaml_stamp_dropped", mutDropYAMLStamp, "PointsCDEF1_YAMLReload"},
		{"PointC2_exact_strips_stamp", mutStripStampOnExact, "PointsCDEF1_YAMLReload"},
		{"PointD_learning_off_broken", mutBreakLearningOffReplay, "PointsCDEF1_YAMLReload"},
		{"PointE1_refusal_omits_field_name", mutOmitFieldNameInRefusal, "PointsCDEF1_YAMLReload"},
		{"PointC_whole_container_learned", mutLearnWholeContainer, "PointsCDEF1_YAMLReload"},
		{"PointE2_nested_sibling_allowed", mutAllowNestedSiblingAfterLearn, "PointsCDEF1_YAMLReload"},
		{"PointF1_cross_customer_allowed", mutAllowCrossCustomerReplay, "PointsCDEF1_YAMLReload"},
		{"PointF2_masked_pii_learned", mutLearnMaskedPIIField, "PointF2_NeverTouchesMaskedPlace"},
		{"PointG_transport_counter_learned", mutLearnTransportCounter, "PointG_ProtocolTransportFieldsIgnoredNotLearned"},
		{"GuardS1_nul_joined_json_allowed", mutAllowNulJoinedJSON, "GuardS1_NulJoinedJSONRefused"},
		{"GuardS2_list_elem0_drift_allowed", mutAllowListElem0Drift, "GuardS2_MultiElementListFirstElementChangedRefused"},
		{"MirrorK1_newidonly_skips_final_gate", mutNewIDOnlySkipsFinalGate, "MirrorK1_NewIDOnlyNeverBypassesFinalGateAndRule5"},
		{"MirrorK2_learn_refusal_blocks_pause_fallback", mutLearnRefusalBlocksPauseFallback, "MirrorK2_LearnRefusalNeverBlocksPauseFallback"},
		{"MirrorK3_incomplete_list_learns", mutAllowIncompleteListLearn, "MirrorK3_IncompleteShapeListDisablesLearning"},
		{"MirrorK5_concurrent_nonjson_ignored", mutIgnoreConcurrentNonJSONSibling, "MirrorK5_ConcurrentSiblingBlocksLearningEvenIfUsedOrNonJSON"},
		{"MirrorC1_skips_usernoised_own_rec", mutSkipUserNoisedOwnRecording, "MirrorC1_LearningOnNeverSkipsValidOwnRecordings/with_user_noise"},
		{"MirrorC2_incomplete_owners_cached", mutCacheIncompleteOwners, "MirrorC2_IncompleteOtherOwnersNeverCachedAsComplete"},
		{"MirrorC3_missing_value_normalization", mutSkipValueNormalization, "MirrorC3_ValueNormalizationCaseWhitespaceCompactUUID"},
		{"MirrorC5_compressed_decode_skipped", mutSkipCompressedDecode, "MirrorC5_CompressedBodyDecodedBeforeGuardAndRule5"},
		{"MirrorA4_nested_leaf_exempted_by_top_mask", mutExemptNestedLeafByTopLevelMask, "MirrorA4_NestedFieldNeverExemptedByTopLevelMaskedLeaf"},
		{"PauseIsolation_learns_onto_other_pause", mutLearnOntoOtherPause, "PauseIsolation_NeverLearnsOntoOtherPauseRecording"},
		{"Guard1_open_test_steals_exclusive_pause_write", mutOpenTestStealsExclusivePauseWrite, "Guard1_OpenTestNeverStealsExclusivePauseWriteWithForeignWHOOrDrift"},
		{"Guard2_array_who_ignored", mutIgnoreArrayWHO, "Guard2_ArrayForeignWHOAndIncompleteOriginFailClosed/array_element0_foreign_who"},
		{"Guard2_incomplete_origin_ignored", mutIgnoreIncompleteOrigin, "Guard2_ArrayForeignWHOAndIncompleteOriginFailClosed/incomplete_origin_fails_closed"},
		{"LearnFail_test_dirty_ignored", mutIgnoreTestDirty, "LearnFail_RefusedCallInOpenTestStopsLearning_BackgroundDoesNot/open_test_dirty_stops_learning"},
		{"LearnFail_learn_ended_ignored", mutIgnoreLearnEnded, "LearnFail_RefusedCallInOpenTestStopsLearning_BackgroundDoesNot/open_test_refused_stops_learning"},
		{"LearnFail_bg_refusal_taints_open_test", mutBackgroundRefusalTaintsOpenTest, "LearnFail_RefusedCallInOpenTestStopsLearning_BackgroundDoesNot/background_refusal_does_not_end_open_test_learning"},
		{"MirrorC4_used_concurrent_dropped", mutDropUsedConcurrentEntry, "MirrorC4_UsedConcurrentEntryKeptForCohortVeto"},
		{"MirrorA1_trailing_concat_json_allowed", mutAllowTrailingConcatJSON, "MirrorA1_TrailingGarbageOrConcatenatedJSONRefused/concatenated_json_objects"},
		{"MirrorA2_mixed_list_newidonly_bypass", mutMixedListAsNewIDOnly, "MirrorA2_MixedListStateAndUUIDNeverServesViaNewIDOnly"},
		{"MirrorA3_incomplete_pause_scan_learns", mutAllowIncompletePauseScan, "MirrorA3_IncompletePauseScanNeverSwapsAcrossPauses"},
		{"Guard3_measured_unclear_value_bypass", mutAllowMeasuredUnclearValue, "Guard3_MeasuredOrUnclearDynamicValueNeverBypassesGuard"},
		{"LearnServeS1_masked_only_hard_refused", mutRefuseMaskedOnlyOnLearnOn, "LearnServeS1_MaskedOrConcurrentNeverHardRefusedByLearning/masked_pii_only_serves_without_learning"},
		{"LearnServeS2_sibling_list_swap_allowed", mutAllowSwapFromSiblingList, "LearnServeS2_SwapFromSiblingMultiValueOrIntraListRefused/swap_from_sibling_list_second_element"},
		{"LearnServeS3_pause_refusal_poisons_shape", mutPauseRefusalPoisonsSameShape, "LearnServeS3_PauseRefusalNeverPoisonsSameShapeOpenTest"},
		{"LearnServeS4_masked_array_elem_learned", mutLearnMaskedArrayElement, "LearnServeS4_MaskedArrayElementNeverLearned"},
		{"LearnServeS5_other_dirty_strips_clean_mark", mutDirtyTestStripsOtherCleanMark, "LearnServeS5_OtherTestRefusalNeverStripsCleanTestLearnedMark"},
		{"LearnServeS6_distinct_hosts_collapsed", mutCollapseDistinctHosts, "LearnServeS6_DistinctHostOrIdentityNeverCollapsesLearnState"},
		{"LearnServeS7_list_cardinality_change_allowed", mutAllowListCardinalityChange, "LearnServeS7_ListCardinalityChangeRefused"},
		{"LearnServeS2_intra_list_swap_learned", mutLearnOnIntraListSwap, "LearnServeS2_SwapFromSiblingMultiValueOrIntraListRefused/intra_list_order_swap_refused"},
		{"NoOriginData_refuses_normal_match", mutRefuseNormalWhenOriginIncomplete, "NoOriginDataMatchesWithoutLearning/exact_match_served_when_origin_incomplete"},
		{"NestedJSONParam_rejects_leaf_path", mutNestedJSONRejectLeafPath, "NestedJSONParam_ChangedWordLearnedAtExactLeafOnly/changed_leaf_learned_and_honored_sibling_stays_compared"},
		{"NestedJSONParam_opens_whole_param", mutNestedJSONOpenWholeParam, "NestedJSONParam_ChangedWordLearnedAtExactLeafOnly/changed_leaf_learned_and_honored_sibling_stays_compared"},
		{"NestedJSONParam_allows_malformed", mutNestedJSONAllowMalformed, "NestedJSONParam_ChangedWordLearnedAtExactLeafOnly/unreadable_json_in_param_refused_without_learning"},
		{"CapReached_drops_incomplete", mutCapDropsIncomplete, "CapReached_IncompleteListRefusesLearning"},
		{"CutValue_truncates_at_4kb", mutCutValueAt4KB, "CutValue_OversizedOrTruncatedValueRefused"},
		{"LoadError_swallows_broken_mock", mutSwallowLoadError, "LoadError_FailedMockLoadBlocksLearning"},
		{"ColdCallers200_stampedes_without_singleflight", mutColdWaveStampede, "ColdCallers200_ConcurrentSingleScanAndRaceSafe"},
		{"OtherPause_treated_as_own_scope", mutOtherPauseAsOwnScope, "OtherPauseRecording_NeverTreatedAsOwnScope"},
		{"OtherTest_treated_as_own_scope_in_pause", mutOtherTestAsOwnScopeInPause, "OtherPauseRecording_NeverTreatedAsOwnScope/other_test_recording_never_own_scope_in_pause"},
		{"SuffixCollide_meta_tag_excuses_top_tag", mutSuffixMatchMetaToTop, "SuffixCollidingFieldName_NeverCrossMatches/learned_meta_tag_never_excuses_top_tag"},
		{"SuffixCollide_top_tag_excuses_meta_tag", mutSuffixMatchTopToMeta, "SuffixCollidingFieldName_NeverCrossMatches/learned_top_tag_never_excuses_meta_tag"},
		{"EncodedJSON_hex_opens_whole_container", mutLearnWholeHexJSON, "EncodedJSONInHexOrBase64_NeverOpensWholeContainerOrLeaksSibling/hex_changed_leaf_never_opens_whole_container_or_sibling"},
		{"EncodedJSON_base64_opens_whole_container", mutLearnWholeBase64JSON, "EncodedJSONInHexOrBase64_NeverOpensWholeContainerOrLeaksSibling/base64_changed_leaf_never_opens_whole_container_or_sibling"},
		{"EncodedJSON_allows_who_field", mutAllowWHOInEncodedJSON, "EncodedJSONInHexOrBase64_NeverOpensWholeContainerOrLeaksSibling/hex_who_field_inside_encoded_json_refused"},
		{"BgRefusedInsideOpenTest_taints_open_test", mutBgRefusedInsideOpenTestTaints, "BackgroundRefusedOrUnansweredInsideOpenTest_NeverSwitchesLearningOff/refused_background_call_inside_open_test_still_learns"},
		{"BgUnansweredEmptyKeyInsideOpenTest_taints_open_test", mutBgUnansweredEmptyKeyInsideOpenTestTaints, "BackgroundRefusedOrUnansweredInsideOpenTest_NeverSwitchesLearningOff/unanswered_background_call_inside_open_test_still_learns"},
		{"SetChange_keeps_stale_cache", mutSetChangeKeepsStaleCache, "SetChangesDuringLearning_CacheEmptiedOnRestage"},
		{"LoadFailsOnce_caches_failed_load", mutCacheFailedLoad, "LoadFailsOnceThenWorks_FailedLoadNeverCached"},
		{"FirstCallerCancel_kills_199_waiters", mutFirstCallerCancelKillsWaiters, "FirstCallerCancels_199PeersWaitAndSucceed"},
		{"ServedRecording_missing_learned_mark", mutServedCopyMissingMark, "ServedRecordingCarriesMarkAndConsumedOnce"},
		{"ServedRecording_consumed_twice", mutServedRecordingDoubleConsumed, "ServedRecordingCarriesMarkAndConsumedOnce"},
	}

	for _, tc := range mutants {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cr := newCaptureRunner(t)
			runWith(cr, newReferenceAdapter(tc.fault))
			failed := cr.failedSubtests()
			if len(failed) == 0 {
				t.Fatalf("mutant %s PASSED learnkit.Run; expected RED failure matching %q", tc.name, tc.wantFailPrefix)
			}
			matched := false
			for _, f := range failed {
				if strings.HasPrefix(f, tc.wantFailPrefix) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("mutant %s failed on %v, expected prefix %q", tc.name, failed, tc.wantFailPrefix)
			}
		})
	}
}

func TestLearnKit_ConcurrentRaceSafety(t *testing.T) {
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			cr := newCaptureRunner(t)
			runWith(cr, newReferenceAdapter(mutNone))
			if failed := cr.failedSubtests(); len(failed) > 0 {
				t.Errorf("concurrent learnkit.Run failed: %v", failed)
			}
		}()
	}
	wg.Wait()
}
