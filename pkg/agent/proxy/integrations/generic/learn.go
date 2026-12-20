package generic

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	genericSpanPrefix = "span."
	maxLearnedSpans   = 8
)

// genericLearnedDelta holds learned noise, clocks, and variables discovered
// during round-F pairing for a Generic TCP exchange.
type genericLearnedDelta struct {
	noise     map[string][]string
	clocks    map[string]models.ClockOffset
	variables models.MockVariables
}

// decodedGenericRequest returns the raw wire bytes of a recorded Generic
// request by concatenating its recorded pieces. ok is false if any piece is
// malformed or unreadable.
func decodedGenericRequest(recorded []models.Payload) ([]byte, bool) {
	if len(recorded) == 0 {
		return nil, false
	}
	var out []byte
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return nil, false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			out = append(out, msg.Data...)
		case binaryPayload:
			b, err := util.DecodeBase64(msg.Data)
			if err != nil {
				return nil, false
			}
			out = append(out, b...)
		default:
			return nil, false
		}
	}
	return out, true
}

// matchesWithLearnedNoise reports whether liveBytes matches mock's recorded
// Generic request modulo learned byte-range spans ("span.<start>:<end>") or
// learned JSON body fields ("body.<path>" / "<path>") in Spec.ReqBodyNoise,
// Spec.Clocks, or Spec.Variables. All fixed bytes outside learned spans/fields
// are verified byte-for-byte.
func matchesWithLearnedNoise(mock *models.Mock, liveBytes []byte) bool {
	if mock == nil || (len(mock.Spec.ReqBodyNoise) == 0 && len(mock.Spec.Clocks) == 0 && len(mock.Spec.Variables) == 0) {
		return false
	}
	recBytes, ok := decodedGenericRequest(mock.Spec.GenericRequests)
	if !ok {
		return false
	}

	keys := collectGenericNoiseKeys(mock)
	if len(keys) == 0 {
		return false
	}

	// 1. Learned byte-range spans ("span.<start>:<end>").
	if spans, ok := parseLearnedSpans(keys); ok && len(spans) > 0 {
		return bytesEqualOutsideSpans(recBytes, liveBytes, spans)
	}

	// 2. Learned JSON fields on JSON-framed Generic TCP payloads.
	var recDoc, liveDoc any
	if json.Unmarshal(recBytes, &recDoc) == nil && json.Unmarshal(liveBytes, &liveDoc) == nil {
		return jsonEqualWithNoise(recDoc, liveDoc, "", keys)
	}
	return false
}

func collectGenericNoiseKeys(mock *models.Mock) map[string]bool {
	keys := make(map[string]bool, len(mock.Spec.ReqBodyNoise)+len(mock.Spec.Clocks)+len(mock.Spec.Variables))
	for k := range mock.Spec.ReqBodyNoise {
		keys[strings.TrimPrefix(strings.ToLower(k), "body.")] = true
	}
	for k := range mock.Spec.Clocks {
		keys[strings.TrimPrefix(strings.ToLower(k), "body.")] = true
	}
	for _, v := range mock.Spec.Variables {
		for _, p := range v.Use {
			keys[strings.TrimPrefix(strings.ToLower(p), "body.")] = true
		}
		if v.Bind != "" {
			keys[strings.TrimPrefix(strings.ToLower(v.Bind), "body.")] = true
		}
	}
	return keys
}

type byteSpan struct {
	start, end int
}

func parseLearnedSpans(keys map[string]bool) ([]byteSpan, bool) {
	var spans []byteSpan
	for k := range keys {
		rest, ok := strings.CutPrefix(k, genericSpanPrefix)
		if !ok {
			continue
		}
		parts := strings.SplitN(rest, ":", 2)
		if len(parts) != 2 {
			return nil, false
		}
		s, err1 := strconv.Atoi(parts[0])
		e, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || s < 0 || e <= s {
			return nil, false
		}
		spans = append(spans, byteSpan{start: s, end: e})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	return spans, len(spans) > 0
}

func bytesEqualOutsideSpans(rec, live []byte, spans []byteSpan) bool {
	if len(rec) != len(live) {
		return false
	}
	pos := 0
	for _, sp := range spans {
		if sp.end > len(rec) {
			return false
		}
		if sp.start > pos {
			if !bytes.Equal(rec[pos:sp.start], live[pos:sp.start]) {
				return false
			}
		}
		if sp.end > pos {
			pos = sp.end
		}
	}
	if pos < len(rec) {
		return bytes.Equal(rec[pos:], live[pos:])
	}
	return true
}

func jsonEqualWithNoise(rec, live any, prefix string, noise map[string]bool) bool {
	if prefix != "" && noise[strings.ToLower(prefix)] {
		// Type-strict: both sides must have the same JSON value kind.
		return jsonKindOf(rec) == jsonKindOf(live)
	}
	switch r := rec.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok || len(r) != len(l) {
			return false
		}
		for k, rv := range r {
			lv, exists := l[k]
			if !exists {
				return false
			}
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			if !jsonEqualWithNoise(rv, lv, next, noise) {
				return false
			}
		}
		return true
	case []any:
		l, ok := live.([]any)
		if !ok || len(r) != len(l) {
			return false
		}
		for i := range r {
			next := strconv.Itoa(i)
			if prefix != "" {
				next = prefix + "." + next
			}
			if !jsonEqualWithNoise(r[i], l[i], next, noise) {
				return false
			}
		}
		return true
	default:
		return rec == live
	}
}

func jsonKindOf(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case nil:
		return "null"
	default:
		return "other"
	}
}

func flattenGenericJSON(v any, prefix string, out map[string]learn.Leaf) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			flattenGenericJSON(child, next, out)
		}
	case []any:
		for i, child := range x {
			next := strconv.Itoa(i)
			if prefix != "" {
				next = prefix + "." + next
			}
			flattenGenericJSON(child, next, out)
		}
	case string:
		out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.String, Value: x}
	case float64:
		out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.Number, Value: strconv.FormatFloat(x, 'f', -1, 64)}
	case bool:
		out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.Bool, Value: strconv.FormatBool(x)}
	case nil:
		out["body."+prefix] = learn.Leaf{Path: "body." + prefix, Noise: prefix, Type: learn.Null, Value: "null"}
	}
}

// diffByteSpans computes minimal contiguous byte spans where a and b differ.
func diffByteSpans(a, b []byte) []byteSpan {
	if len(a) != len(b) || len(a) == 0 {
		return nil
	}
	var spans []byteSpan
	i := 0
	for i < len(a) {
		if a[i] == b[i] {
			i++
			continue
		}
		start := i
		for i < len(a) && a[i] != b[i] {
			i++
		}
		// Merge adjacent spans separated by <= 2 identical bytes (e.g. hex
		// digits that happened to match inside a single UUID or timestamp).
		if len(spans) > 0 && start-spans[len(spans)-1].end <= 2 {
			spans[len(spans)-1].end = i
		} else {
			spans = append(spans, byteSpan{start: start, end: i})
		}
	}
	return spans
}

func spanLeafValue(b []byte) string {
	if utf8.Valid(b) && util.IsASCII(string(b)) {
		return string(b)
	}
	return hex.EncodeToString(b)
}

// tryGenericLearn attempts round-F pairing via learn.Tracker for Generic TCP
// exchanges when exact byte matching missed on dynamic values (embedded
// timestamps, UUIDs, request IDs in JSON or fixed-frame binary TCP payloads).
func tryGenericLearn(ctx context.Context, logger *zap.Logger, candidates []*models.Mock, reqBuff [][]byte) (int, genericLearnedDelta) {
	tracker := learn.TrackerFrom(ctx)
	if tracker == nil || tracker.LearnEnded() || len(candidates) == 0 {
		return -1, genericLearnedDelta{}
	}
	liveBytes := newSentRequest(reqBuff).bytes()
	if len(liveBytes) == 0 {
		return -1, genericLearnedDelta{}
	}

	now := time.Now()
	_, earlier, _, _, _ := tracker.Places()
	dc := tracker.DriftsOf(ctx)

	var liveJSON any
	liveIsJSON := json.Unmarshal(liveBytes, &liveJSON) == nil

	matchedIdx := -1
	var matchedDelta genericLearnedDelta
	var matchedDrifted []string
	var matchedNames []string

	for idx, cand := range candidates {
		recBytes, ok := decodedGenericRequest(cand.Spec.GenericRequests)
		if !ok || len(recBytes) == 0 {
			continue
		}
		var recShape, liveShape learn.Shape
		var drifted []string
		bothJSON := false

		if liveIsJSON {
			var recJSON any
			if json.Unmarshal(recBytes, &recJSON) == nil {
				bothJSON = true
				recLeaves := make(map[string]learn.Leaf)
				liveLeaves := make(map[string]learn.Leaf)
				flattenGenericJSON(recJSON, "", recLeaves)
				flattenGenericJSON(liveJSON, "", liveLeaves)
				if len(recLeaves) == len(liveLeaves) && len(recLeaves) > 0 {
					structuralMismatch := false
					for path, rl := range recLeaves {
						ll, exists := liveLeaves[path]
						if !exists || ll.Type != rl.Type {
							structuralMismatch = true
							break
						}
						if ll.Value != rl.Value {
							drifted = append(drifted, path)
						}
					}
					if structuralMismatch {
						drifted = nil
					} else if len(drifted) > 0 {
						recShape = learn.Shape{Leaves: recLeaves}
						liveShape = learn.Shape{Leaves: liveLeaves}
					}
				}
			}
		}

		if !bothJSON && len(drifted) == 0 && len(recBytes) == len(liveBytes) {
			spans := diffByteSpans(recBytes, liveBytes)
			if len(spans) == 0 || len(spans) > maxLearnedSpans {
				continue
			}
			diffBytes := 0
			for _, sp := range spans {
				diffBytes += sp.end - sp.start
			}
			// Require at least half the frame to be fixed protocol bytes.
			if diffBytes*2 > len(recBytes) {
				continue
			}
			recLeaves := make(map[string]learn.Leaf, len(spans))
			liveLeaves := make(map[string]learn.Leaf, len(spans))
			for _, sp := range spans {
				key := fmt.Sprintf("%s%d:%d", genericSpanPrefix, sp.start, sp.end)
				path := "body." + key
				recLeaves[path] = learn.Leaf{Path: path, Noise: key, Type: learn.String, Value: spanLeafValue(recBytes[sp.start:sp.end])}
				liveLeaves[path] = learn.Leaf{Path: path, Noise: key, Type: learn.String, Value: spanLeafValue(liveBytes[sp.start:sp.end])}
				drifted = append(drifted, path)
			}
			recShape = learn.Shape{Leaves: recLeaves}
			liveShape = learn.Shape{Leaves: liveLeaves}
		}

		if len(drifted) == 0 {
			continue
		}
		sort.Strings(drifted)

		win := tracker.CallWindow(cand, candidates, now)
		classified := learn.ClassifyFollowing(dc, drifted, liveShape, recShape, cand.Spec.ReqTimestampMock, earlier, nil, nil, win, nil)
		if len(classified) != len(drifted) {
			continue
		}

		var delta genericLearnedDelta
		allAllowed := true
		for _, item := range classified {
			path := item.Recorded.Path
			noiseKey := item.Recorded.Noise
			if noiseKey == "" {
				noiseKey = strings.TrimPrefix(path, "body.")
			}
			switch item.Kind {
			case learn.KindNoise, learn.KindEcho:
				if delta.noise == nil {
					delta.noise = make(map[string][]string)
				}
				delta.noise[noiseKey] = nil
			case learn.KindClockOffset:
				if item.Offset != nil {
					if delta.clocks == nil {
						delta.clocks = make(map[string]models.ClockOffset)
					}
					delta.clocks[path] = *item.Offset
				} else {
					allAllowed = false
				}
			case learn.KindClockRead:
				if item.Read != nil {
					if delta.clocks == nil {
						delta.clocks = make(map[string]models.ClockOffset)
					}
					delta.clocks[path] = *item.Read
				} else {
					allAllowed = false
				}
			case learn.KindVariable:
				if delta.variables == nil {
					delta.variables = make(models.MockVariables)
				}
				varName := "var_" + strings.ReplaceAll(strings.ReplaceAll(noiseKey, ".", "_"), ":", "_")
				delta.variables[varName] = models.MockVariable{
					Recorded: item.Recorded.Value,
					Use:      []string{path},
				}
			default:
				allAllowed = false
			}
			if !allAllowed {
				break
			}
		}
		if !allAllowed {
			continue
		}

		matchedNames = append(matchedNames, cand.Name)
		if len(matchedNames) == 1 {
			matchedIdx = idx
			matchedDelta = delta
			matchedDrifted = drifted
		}
	}
	// Refuse ambiguous pairing: if more than one candidate classifies, pairing
	// the first could cross-pair two recordings differing in key+timestamp and
	// falsely learn the key as noise.
	if len(matchedNames) > 1 {
		if logger != nil {
			logger.Debug("Generic TCP learn round refused ambiguous pairing",
				zap.Strings("candidates", matchedNames))
		}
		return -1, genericLearnedDelta{}
	}
	if len(matchedNames) == 1 {
		if logger != nil {
			logger.Debug("Generic TCP learn round paired drifted exchange",
				zap.String("mock", candidates[matchedIdx].Name),
				zap.Strings("drifted", matchedDrifted))
		}
		return matchedIdx, matchedDelta
	}
	return -1, genericLearnedDelta{}
}

func applyGenericLearnedDelta(spec *models.MockSpec, delta genericLearnedDelta) {
	if len(delta.noise) > 0 {
		merged := make(map[string][]string, len(spec.ReqBodyNoise)+len(delta.noise))
		maps.Copy(merged, spec.ReqBodyNoise)
		maps.Copy(merged, delta.noise)
		spec.ReqBodyNoise = merged
	}
	if len(delta.clocks) > 0 {
		merged := make(map[string]models.ClockOffset, len(spec.Clocks)+len(delta.clocks))
		maps.Copy(merged, spec.Clocks)
		maps.Copy(merged, delta.clocks)
		spec.Clocks = merged
	}
	if len(delta.variables) > 0 {
		merged := make(models.MockVariables, len(spec.Variables)+len(delta.variables))
		maps.Copy(merged, spec.Variables)
		maps.Copy(merged, delta.variables)
		spec.Variables = merged
	}
}

// boundedByteSimilarity returns a cheap O(min(len, 4096)) byte-level
// similarity in [0, 1] used ONLY to pick the closest candidate for mismatch
// diagnostics (never for serving).
func boundedByteSimilarity(a, b []byte) float64 {
	const capBytes = 4096
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	maxLen := max(len(a), len(b))
	if maxLen == 0 {
		return 0
	}
	n := min(len(a), len(b))
	if n > capBytes {
		n = capBytes
	}
	same := 0
	for i := 0; i < n; i++ {
		if a[i] == b[i] {
			same++
		}
	}
	denom := maxLen
	if denom > capBytes {
		denom = capBytes
	}
	// Penalize length difference proportionally.
	lenRatio := float64(min(len(a), len(b))) / float64(maxLen)
	return (float64(same) / float64(denom)) * lenRatio
}
