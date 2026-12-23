package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// wholeRunNow returns the replay clock for timestamp proximity checks.
// Tests may override it to verify clock-window boundaries deterministically.
var wholeRunNow = time.Now

// wholeRunMatchedOutKey carries an optional *[]string sink in ctx so matchOf
// can record clear live scalar values once across every matchCascade return
// path (strictIndexed, keyedStrictRead, variableStage, matchGiantStrict,
// strictServe, and misses) while excluding only fields matched via
// wholeRunChangingFallback.
type wholeRunMatchedOutKey struct{}

func wholeRunChangingReader(mockDb integrations.MockMemDb) integrations.WholeRunChangingValuesReader {
	r := integrations.WholeRunChangingValuesFor(mockDb)
	if r == nil || !r.WholeRunChangingValues() {
		return nil
	}
	return r
}

// wholeRunMaxBodyDecodeBytes and wholeRunMaxJSONArrays bound JSON decoding and
// array walking in whole-run changing-value matching and clear-value tracking.
// Any request exceeding either cap fails closed (gives up on changing-value
// matching and marks clear-value tracking overflowed so generic opaque tokens
// are refused rather than guessed).
const (
	wholeRunMaxBodyDecodeBytes = 256 << 10
	wholeRunMaxJSONArrays      = 64
)

// wholeRunChangingFallback runs ONLY on a strict miss during whole-run
// (non-per-test) `keploy mock replay`. It scans unconsumed recordings in
// strict recorded order, requiring EVERY single field diff from strictDiff to
// satisfy the shared dynamicval closed per-run allowlist. Any plain business
// value, structural/type/presence mismatch, or compound mutation (e.g. changed
// UUID + changed amount) is strictly refused.
func (h *HTTP) wholeRunChangingFallback(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	mockDb integrations.MockMemDb,
	n strictNoise,
) (*models.Mock, []string) {
	reader := wholeRunChangingReader(mockDb)
	if reader == nil || input == nil || len(pool) == 0 {
		return nil, nil
	}
	if len(input.body) > wholeRunMaxBodyDecodeBytes {
		reader.MarkWholeRunClearOverflow()
		return nil, nil
	}
	liveByPath, liveTrunc := collectLiveRequestScalars(input)
	if liveTrunc {
		reader.MarkWholeRunClearOverflow()
		return nil, nil
	}
	now := wholeRunNow()

	var best *models.Mock
	bestDiffCount := 0
	var bestFields []string

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, nil
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if len(m.Spec.HTTPReq.Body) > wholeRunMaxBodyDecodeBytes {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		diffs := strictDiff(ctx, input, live, m, n)
		if len(diffs) == 0 {
			continue
		}
		diffPaths := collectDiffPaths(diffs)
		var unchangedCounts map[string]int
		unchangedReady := false
		recTrunc := false
		clearCount := func(v string) int {
			if !unchangedReady {
				var recByPath map[string]string
				recByPath, recTrunc = collectRecordedRequestScalars(m)
				if !recTrunc {
					unchangedCounts = countUnchangedScalars(recByPath, liveByPath, diffPaths)
				}
				unchangedReady = true
			}
			if recTrunc {
				// Fail closed on opaque-token clear check if the recorded body
				// exceeded the JSON scalar scan cap.
				return 2
			}
			return 1 + unchangedCounts[v]
		}
		opts := dynamicval.Options{
			RecordedAt: m.Spec.ReqTimestampMock,
			Now:        now,
			SeenClear:  reader.SeenWholeRunClearValue,
			// Count 1 for the differing field itself plus any appearance in
			// genuinely UNCHANGED ("clear") fields of the same request: a
			// correlated per-run request ID echoed across X-Request-Id (even
			// when auto-excused as a flaky header) + ?req_id= + body.requestId
			// has unchanged=0 -> count 1 (allowed), while a token also present
			// identically in any unchanged field has count >= 2 (strictly refused).
			RecClearCount:  clearCount,
			LiveClearCount: clearCount,
		}
		fields, ok := wholeRunDiffsAllowed(diffs, liveByPath, opts)
		if !ok {
			continue
		}
		// Prefer strictly fewer differing fields; break ties strictly in
		// recorded pool order (lowest index wins).
		if best == nil || len(fields) < bestDiffCount {
			best = m
			bestDiffCount = len(fields)
			bestFields = fields
		}
	}
	return best, bestFields
}

func (h *HTTP) logWholeRunChangingMatch(mockDb integrations.MockMemDb, mockName string, fields []string) {
	if len(fields) == 0 || h.Logger == nil {
		return
	}
	reader := wholeRunChangingReader(mockDb)
	if reader == nil {
		return
	}
	added := reader.RecordWholeRunMatchedFields(fields)
	if len(added) == 0 {
		return
	}
	slices.Sort(added)
	h.Logger.Info("keploy: matched changing values in memory",
		zap.String("mock", mockName),
		zap.Strings("fields", added),
		zap.String("summary", fmt.Sprintf("keploy: matched changing values [%s] in memory (deterministic per-run allowlist; strict matching remains active for all other fields)", strings.Join(added, ", "))),
	)
}

func recordWholeRunLiveClearValues(mockDb integrations.MockMemDb, input *req, matchedFields []string) {
	reader := wholeRunChangingReader(mockDb)
	if reader == nil || input == nil {
		return
	}
	scanInput := input
	if len(input.body) > wholeRunMaxBodyDecodeBytes {
		reader.MarkWholeRunClearOverflow()
		cp := *input
		cp.body = nil
		scanInput = &cp
	}
	matched := make(map[string]bool, len(matchedFields))
	for _, f := range matchedFields {
		matched[f] = true
	}
	liveByPath, truncated := collectLiveRequestScalars(scanInput)
	if truncated {
		reader.MarkWholeRunClearOverflow()
	}
	var clearVals []string
	for path, val := range liveByPath {
		if matched[path] || len(val) < dynamicval.MinOpaqueTokenLen {
			continue
		}
		if strings.HasPrefix(path, "header.") && dynamicval.IsCorrelationHeader(strings.TrimPrefix(path, "header.")) {
			continue
		}
		clearVals = append(clearVals, val)
	}
	if len(clearVals) > 0 {
		reader.RecordWholeRunClearValues(clearVals)
	}
}

func wholeRunDiffsAllowed(
	diffs []strictField,
	liveByPath map[string]string,
	opts dynamicval.Options,
) ([]string, bool) {
	if len(diffs) == 0 {
		return nil, false
	}
	var fields []string
	opaqueRecToLive := make(map[string]string)
	opaqueLiveToRec := make(map[string]string)
	checkOpaqueConsistent := func(kind dynamicval.Kind, recVal, liveVal string) bool {
		if kind != dynamicval.KindOpaqueToken {
			return true
		}
		if prev, ok := opaqueRecToLive[recVal]; ok && prev != liveVal {
			return false
		}
		if prev, ok := opaqueLiveToRec[liveVal]; ok && prev != recVal {
			return false
		}
		opaqueRecToLive[recVal] = liveVal
		opaqueLiveToRec[liveVal] = recVal
		return true
	}
	for _, sf := range diffs {
		d := sf.diff
		// Hard rejection on any non-value diff (missing/extra key, type
		// change, absent header, etc.) or empty value.
		if d.Kind != models.DiffKindValueChanged {
			return nil, false
		}
		// Never excuse method, destination, raw unparsed body, or pattern-
		// refused / declared-clock-refused fields.
		if d.Path == "method" || d.Path == "host" || d.Path == "container" || d.Path == "body" {
			return nil, false
		}
		if sf.why != "" {
			return nil, false
		}
		if d.Expected == "" || d.Actual == "" {
			return nil, false
		}
		if d.Path == "path" {
			segFields, ok := wholeRunPathDiffAllowed(d.Expected, d.Actual, opts, checkOpaqueConsistent)
			if !ok {
				return nil, false
			}
			fields = append(fields, segFields...)
			continue
		}
		if strings.HasPrefix(d.Path, "header.") {
			hdrName := strings.ToLower(strings.TrimPrefix(d.Path, "header."))
			kind, ok := dynamicval.MatchHeader(hdrName, d.Expected, d.Actual, opts)
			if !ok || !checkOpaqueConsistent(kind, d.Expected, d.Actual) {
				return nil, false
			}
			fields = append(fields, "header."+hdrName)
			continue
		}
		if strings.HasPrefix(d.Path, "query.") || strings.HasPrefix(d.Path, "body.") {
			kind, ok := dynamicval.MatchValue(d.Expected, d.Actual, opts)
			if !ok || !checkOpaqueConsistent(kind, d.Expected, d.Actual) {
				return nil, false
			}
			if _, ok := liveByPath[d.Path]; !ok && strings.HasPrefix(d.Path, "body.") && strings.HasSuffix(d.Expected, " elements") {
				return nil, false
			}
			fields = append(fields, d.Path)
			continue
		}
		return nil, false
	}
	if len(fields) == 0 {
		return nil, false
	}
	return fields, true
}

func collectDiffPaths(diffs []strictField) map[string]bool {
	paths := make(map[string]bool, len(diffs))
	for _, sf := range diffs {
		p := sf.diff.Path
		if strings.HasPrefix(p, "header.") {
			paths["header."+strings.ToLower(strings.TrimPrefix(p, "header."))] = true
			continue
		}
		if p == "path" {
			recSegs := strings.Split(sf.diff.Expected, "/")
			liveSegs := strings.Split(sf.diff.Actual, "/")
			if len(recSegs) == len(liveSegs) {
				for i := range recSegs {
					if recSegs[i] != liveSegs[i] {
						paths[fmt.Sprintf("path[%d]", i)] = true
					}
				}
			}
			continue
		}
		paths[p] = true
	}
	return paths
}

func countUnchangedScalars(recByPath, liveByPath map[string]string, diffPaths map[string]bool) map[string]int {
	counts := make(map[string]int, len(liveByPath))
	for path, liveVal := range liveByPath {
		if diffPaths[path] {
			continue
		}
		if recVal, ok := recByPath[path]; ok && recVal == liveVal {
			counts[liveVal]++
		}
	}
	return counts
}

func wholeRunPathDiffAllowed(
	recPath, livePath string,
	opts dynamicval.Options,
	checkOpaqueConsistent func(dynamicval.Kind, string, string) bool,
) ([]string, bool) {
	if strings.HasPrefix(recPath, "/") != strings.HasPrefix(livePath, "/") ||
		strings.HasSuffix(recPath, "/") != strings.HasSuffix(livePath, "/") {
		return nil, false
	}
	recSegs := strings.Split(recPath, "/")
	liveSegs := strings.Split(livePath, "/")
	if len(recSegs) != len(liveSegs) {
		return nil, false
	}
	var fields []string
	for i := range recSegs {
		if recSegs[i] == liveSegs[i] {
			continue
		}
		if recSegs[i] == "" || liveSegs[i] == "" {
			return nil, false
		}
		kind, ok := dynamicval.MatchIDOrToken(recSegs[i], liveSegs[i], opts)
		if !ok || !checkOpaqueConsistent(kind, recSegs[i], liveSegs[i]) {
			return nil, false
		}
		fields = append(fields, fmt.Sprintf("path[%d]", i))
	}
	if len(fields) == 0 {
		return nil, false
	}
	return fields, true
}

func collectLiveRequestScalars(input *req) (map[string]string, bool) {
	byPath := make(map[string]string)
	add := func(path, val string) {
		if val == "" {
			return
		}
		byPath[path] = val
	}
	if input == nil {
		return byPath, false
	}
	if input.url != nil {
		for i, seg := range strings.Split(input.url.Path, "/") {
			if seg != "" {
				add(fmt.Sprintf("path[%d]", i), seg)
			}
		}
		for name, vals := range input.url.Query() {
			add("query."+name, strings.Join(vals, ", "))
		}
	}
	for name, vals := range input.header {
		add("header."+strings.ToLower(name), strings.Join(vals, ","))
	}
	truncated := collectJSONBodyScalars(input.body, add)
	return byPath, truncated
}

func collectRecordedRequestScalars(m *models.Mock) (map[string]string, bool) {
	byPath := make(map[string]string)
	add := func(path, val string) {
		if val == "" {
			return
		}
		byPath[path] = val
	}
	if m == nil || m.Spec.HTTPReq == nil {
		return byPath, false
	}
	recPath, recQuery := recordedStrictURL(m)
	for i, seg := range strings.Split(recPath, "/") {
		if seg != "" {
			add(fmt.Sprintf("path[%d]", i), seg)
		}
	}
	for name, vals := range recQuery {
		add("query."+name, strings.Join(vals, ", "))
	}
	for _, name := range sortedStringKeys(m.Spec.HTTPReq.Header) {
		add("header."+strings.ToLower(name), m.Spec.HTTPReq.Header[name])
	}
	truncated := collectJSONBodyScalars([]byte(m.Spec.HTTPReq.Body), add)
	return byPath, truncated
}

func collectJSONBodyScalars(raw []byte, add func(path, val string)) bool {
	if len(raw) > wholeRunMaxBodyDecodeBytes {
		return true
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root interface{}
	if err := dec.Decode(&root); err != nil {
		return false
	}
	arrays := 0
	return walkJSONScalars("body", root, add, &arrays)
}

func walkJSONScalars(prefix string, v interface{}, add func(path, val string), arrays *int) bool {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, child := range t {
			if walkJSONScalars(prefix+"."+k, child, add, arrays) {
				return true
			}
		}
	case []interface{}:
		*arrays++
		if *arrays > wholeRunMaxJSONArrays {
			return true
		}
		for i, child := range t {
			if walkJSONScalars(fmt.Sprintf("%s[%d]", prefix, i), child, add, arrays) {
				return true
			}
		}
	case string:
		add(prefix, t)
	case json.Number:
		add(prefix, t.String())
	}
	return false
}
