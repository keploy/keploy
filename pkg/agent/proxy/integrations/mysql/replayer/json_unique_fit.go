package replayer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type mysqlLearnRoundCtxKey struct{}

// withMySQLLearnRound marks ctx as running inside an active record learn round
// (opts.Learn && !integrations.LearnEnded(mockDb)).
func withMySQLLearnRound(ctx context.Context, active bool) context.Context {
	if !active {
		return ctx
	}
	return context.WithValue(ctx, mysqlLearnRoundCtxKey{}, true)
}

func isMySQLLearnRound(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(mysqlLearnRoundCtxKey{}).(bool)
	return v
}

const (
	// maxJSONParamBytes bounds single JSON parameter/literal parsing so giant
	// blobs never consume unbounded memory during key-order comparison.
	maxJSONParamBytes = 1 << 20
	// maxJSONParamDepth bounds recursive JSON comparison depth.
	maxJSONParamDepth = 64
	// maxJSONOrderedNodes caps ordered JSON traversal nodes (aligned with the
	// 1 MiB JSON parameter budget so valid <1 MiB JSON docs never hit a cap).
	maxJSONOrderedNodes = 524288
	// maxUniqueFitCandidates bounds the number of eligible drifted candidates
	// evaluated per tier for JSON key-order or dynamicval matching.
	maxUniqueFitCandidates = 512
	// maxUnorderedListLen bounds O(N log N) exact multiset matching for
	// reordered JSON arrays and SQL IN (...) lists.
	maxUnorderedListLen = 4096
	// maxUnorderedJSONArrayLen bounds the remaining differing elements sent to
	// quadratic bipartite matching after stripping exact matches.
	maxUnorderedJSONArrayLen = 64
	// maxUnorderedJSONWork caps recursive comparisons inside quadratic
	// unordered JSON/IN bipartite matching (separate from ordered traversal).
	maxUnorderedJSONWork = 65536
)

type mysqlValueKind uint8

const (
	valKindNone mysqlValueKind = iota
	valKindPlain
	valKindBin
	valKindTS
	valKindQueryTemplate
)

// isJSONContainerString reports whether s (trimmed of ASCII whitespace) is a
// syntactically bracketed JSON object or array. Plain scalar strings ("123",
// "true", "hello") return false so key-order equivalence never reinterprets
// ordinary text or numeric strings.
func isJSONContainerString(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return false
	}
	return (s[0] == '{' && s[len(s)-1] == '}') || (s[0] == '[' && s[len(s)-1] == ']')
}

// sameJSONStringValue reports whether recStr and liveStr are both valid JSON
// objects or arrays that are structurally equal independent of object key
// order (preserving array element order, value types, and exact numeric value).
func sameJSONStringValue(recStr, liveStr string) bool {
	v, _ := sameJSONStringValueVerdict(recStr, liveStr, false, nil)
	return v == dynamicval.VerdictAppMinted
}

// sameJSONStringValueUnordered reports whether recStr and liveStr are both
// valid JSON objects or arrays that are structurally equal independent of
// object key order AND JSON array element order (preserving value types and
// exact numeric value).
func sameJSONStringValueUnordered(recStr, liveStr string) bool {
	v, _ := sameJSONStringValueVerdict(recStr, liveStr, true, nil)
	return v == dynamicval.VerdictAppMinted
}

// sameJSONStringValueVerdict compares two JSON object/array strings
// structurally, optionally ignoring JSON array element order and optionally
// invoking leafEval("json:"+key, recVal, liveVal) on differing scalar leaves.
// Returns VerdictAppMinted on exact/app-minted equivalence, VerdictUnclear if
// at least one leaf was unclear (and none different), or VerdictDifferent.
func sameJSONStringValueVerdict(recStr, liveStr string, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	if len(recStr) > maxJSONParamBytes || len(liveStr) > maxJSONParamBytes {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "json_over_limit"
		}
		return dynamicval.VerdictDifferent, "json_too_large"
	}
	if !isJSONContainerString(recStr) || !isJSONContainerString(liveStr) {
		return dynamicval.VerdictDifferent, "not_json_container"
	}
	rv, ok := decodeStrictJSONContainer(recStr)
	if !ok {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "invalid_recorded_json"
		}
		return dynamicval.VerdictDifferent, "invalid_recorded_json"
	}
	lv, ok := decodeStrictJSONContainer(liveStr)
	if !ok {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "invalid_live_json"
		}
		return dynamicval.VerdictDifferent, "invalid_live_json"
	}
	orderedNodes := 0
	bipartiteWork := 0
	return sameJSONValueVerdict(rv, lv, "", 0, allowUnorderedArrays, leafEval, &orderedNodes, &bipartiteWork, false)
}

func decodeStrictJSONContainer(s string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	// Reject trailing non-whitespace tokens after the first JSON value.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return v, true
	default:
		return nil, false
	}
}

func sameJSONValueVerdict(a, b any, key string, depth int, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator, orderedNodes, bipartiteWork *int, inBipartite bool) (dynamicval.Verdict, string) {
	if depth > maxJSONParamDepth {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "json_depth_limit"
		}
		return dynamicval.VerdictDifferent, "json_depth_limit"
	}
	if inBipartite {
		*bipartiteWork++
		if *bipartiteWork > maxUnorderedJSONWork {
			return dynamicval.VerdictDifferent, "json_work_limit"
		}
	} else {
		*orderedNodes++
		if *orderedNodes > maxJSONOrderedNodes {
			if leafEval != nil {
				return dynamicval.VerdictUnclear, "json_node_limit"
			}
			return dynamicval.VerdictDifferent, "json_node_limit"
		}
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return dynamicval.VerdictDifferent, "json_object_mismatch"
		}
		overall := dynamicval.VerdictAppMinted
		unclearReason := ""
		for k, valA := range av {
			valB, exists := bv[k]
			if !exists {
				return dynamicval.VerdictDifferent, "json_missing_key"
			}
			v, r := sameJSONValueVerdict(valA, valB, k, depth+1, allowUnorderedArrays, leafEval, orderedNodes, bipartiteWork, inBipartite)
			if v == dynamicval.VerdictDifferent {
				return dynamicval.VerdictDifferent, r
			}
			if v == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				unclearReason = r
			}
		}
		return overall, unclearReason
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return dynamicval.VerdictDifferent, "json_array_len_mismatch"
		}
		// Fast path: in-order comparison first.
		orderedOverall := dynamicval.VerdictAppMinted
		orderedUnclear := ""
		orderedOK := true
		for i := range av {
			v, r := sameJSONValueVerdict(av[i], bv[i], key, depth+1, allowUnorderedArrays, leafEval, orderedNodes, bipartiteWork, inBipartite)
			if v == dynamicval.VerdictDifferent {
				orderedOK = false
				break
			}
			if v == dynamicval.VerdictUnclear && orderedOverall != dynamicval.VerdictUnclear {
				orderedOverall = dynamicval.VerdictUnclear
				orderedUnclear = r
			}
		}
		if orderedOK && orderedOverall == dynamicval.VerdictAppMinted {
			return dynamicval.VerdictAppMinted, ""
		}
		if !allowUnorderedArrays || len(av) <= 1 {
			if orderedOK {
				return orderedOverall, orderedUnclear
			}
			return dynamicval.VerdictDifferent, "json_array_order_mismatch"
		}
		uv, ur := sameJSONArrayUnordered(av, bv, key, depth+1, leafEval, orderedNodes, bipartiteWork)
		if uv == dynamicval.VerdictAppMinted {
			return dynamicval.VerdictAppMinted, ""
		}
		if orderedOK {
			return orderedOverall, orderedUnclear
		}
		return uv, ur
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return dynamicval.VerdictDifferent, "json_type_mismatch"
		}
		if sameJSONNumber(string(av), string(bv)) {
			return dynamicval.VerdictAppMinted, ""
		}
		if leafEval != nil {
			return leafEval("json:"+key, string(av), string(bv))
		}
		return dynamicval.VerdictDifferent, "json_number_mismatch"
	case string:
		bv, ok := b.(string)
		if !ok {
			return dynamicval.VerdictDifferent, "json_type_mismatch"
		}
		if av == bv {
			return dynamicval.VerdictAppMinted, ""
		}
		if strings.EqualFold(av, bv) && isASCIIAlphaOnly(av) && isASCIIAlphaOnly(bv) {
			return dynamicval.VerdictDifferent, "case_diff"
		}
		if leafEval != nil {
			return leafEval("json:"+key, av, bv)
		}
		return dynamicval.VerdictDifferent, "json_string_mismatch"
	case bool:
		bv, ok := b.(bool)
		if ok && av == bv {
			return dynamicval.VerdictAppMinted, ""
		}
		return dynamicval.VerdictDifferent, "json_bool_mismatch"
	case nil:
		if b == nil {
			return dynamicval.VerdictAppMinted, ""
		}
		return dynamicval.VerdictDifferent, "json_null_mismatch"
	default:
		return dynamicval.VerdictDifferent, "json_unknown_type"
	}
}

// sameJSONArrayUnordered checks whether two equal-length JSON arrays match as
// multisets. Exact elements are stripped first in O(N) via canonical keys so
// large reordered arrays (>64 elements) with zero or few differing items run
// in O(N). Remaining differing pairs are compared AT MOST ONCE within the
// bipartite work budget, any item with zero matching partners is refused
// immediately, and Kuhn bipartite matching runs on the pairs compared so far
// (a used-up budget NEVER turns "different" into a match).
func sameJSONArrayUnordered(av, bv []any, key string, depth int, leafEval mysqlLeafEvaluator, orderedNodes, bipartiteWork *int) (dynamicval.Verdict, string) {
	n := len(av)
	if n != len(bv) {
		return dynamicval.VerdictDifferent, "json_array_mismatch"
	}
	if n > maxUnorderedListLen {
		return dynamicval.VerdictDifferent, "json_array_over_limit"
	}

	ka := make([]string, n)
	kb := make([]string, n)
	canonOK := true
	for i := 0; i < n; i++ {
		var okA, okB bool
		ka[i], okA = canonicalOrderFreeJSONKey(av[i], depth)
		kb[i], okB = canonicalOrderFreeJSONKey(bv[i], depth)
		if !okA || !okB {
			canonOK = false
			break
		}
	}
	// Pure JSON fast path: O(N log N) canonical-key sort when leafEval is nil.
	if leafEval == nil {
		if !canonOK {
			return dynamicval.VerdictDifferent, "json_canonical_failed"
		}
		sort.Strings(ka)
		sort.Strings(kb)
		for i := 0; i < n; i++ {
			if ka[i] != kb[i] {
				return dynamicval.VerdictDifferent, "json_array_multiset_mismatch"
			}
		}
		return dynamicval.VerdictAppMinted, ""
	}

	// Strip exact-matching elements first via O(N) canonical-key map so only
	// genuinely differing elements enter bipartite matching.
	remA := av
	remB := bv
	if canonOK {
		bBuckets := make(map[string][]int, n)
		for j, k := range kb {
			bBuckets[k] = append(bBuckets[k], j)
		}
		matchedB := make([]bool, n)
		var unA []any
		for i, k := range ka {
			if idxs := bBuckets[k]; len(idxs) > 0 {
				matchedB[idxs[0]] = true
				bBuckets[k] = idxs[1:]
			} else {
				unA = append(unA, av[i])
			}
		}
		if len(unA) == 0 {
			return dynamicval.VerdictAppMinted, ""
		}
		unB := make([]any, 0, len(unA))
		for j, used := range matchedB {
			if !used {
				unB = append(unB, bv[j])
			}
		}
		remA, remB = unA, unB
	}

	m := len(remA)
	if m != len(remB) {
		return dynamicval.VerdictDifferent, "json_array_mismatch"
	}

	// Compare each differing pair AT MOST ONCE within the dedicated quadratic
	// bipartite work budget. Uncompared entries stay VerdictDifferent so a
	// used-up budget NEVER turns "different" into a match.
	edges := make([][]dynamicval.Verdict, m)
	reasons := make([][]string, m)
	for i := 0; i < m; i++ {
		edges[i] = make([]dynamicval.Verdict, m)
		reasons[i] = make([]string, m)
	}
	colHasPartner := make([]bool, m)
	budgetExhausted := false
	for i := 0; i < m; i++ {
		rowHasPartner := false
		rowComplete := true
		for j := 0; j < m; j++ {
			if *bipartiteWork >= maxUnorderedJSONWork {
				rowComplete = false
				budgetExhausted = true
				break
			}
			v, r := sameJSONValueVerdict(remA[i], remB[j], key, depth, true, leafEval, orderedNodes, bipartiteWork, true)
			if *bipartiteWork > maxUnorderedJSONWork {
				edges[i][j] = dynamicval.VerdictDifferent
				rowComplete = false
				budgetExhausted = true
				break
			}
			edges[i][j] = v
			reasons[i][j] = r
			if v != dynamicval.VerdictDifferent {
				rowHasPartner = true
				colHasPartner[j] = true
			}
		}
		if !rowComplete {
			break
		}
		// Any item with zero matching partners is refused immediately.
		if !rowHasPartner {
			return dynamicval.VerdictDifferent, "json_array_no_partner"
		}
	}
	if !budgetExhausted {
		for j := 0; j < m; j++ {
			if !colHasPartner[j] {
				return dynamicval.VerdictDifferent, "json_array_no_partner"
			}
		}
	}

	// Pass 1: try perfect Kuhn matching using VerdictAppMinted edges only.
	if hasPerfectBipartiteMatch(edges, false) {
		return dynamicval.VerdictAppMinted, ""
	}
	// Pass 2: allow VerdictUnclear edges compared within budget.
	if matchR, ok := findPerfectBipartiteMatch(edges, true); ok {
		for j, i := range matchR {
			if i >= 0 && edges[i][j] == dynamicval.VerdictUnclear {
				return dynamicval.VerdictUnclear, reasons[i][j]
			}
		}
		return dynamicval.VerdictUnclear, "json_array_unclear"
	}
	return dynamicval.VerdictDifferent, "json_array_multiset_mismatch"
}

func hasPerfectBipartiteMatch(edges [][]dynamicval.Verdict, allowUnclear bool) bool {
	_, ok := findPerfectBipartiteMatch(edges, allowUnclear)
	return ok
}

func findPerfectBipartiteMatch(edges [][]dynamicval.Verdict, allowUnclear bool) ([]int, bool) {
	n := len(edges)
	matchR := make([]int, n)
	for i := range matchR {
		matchR[i] = -1
	}
	var dfs func(u int, seen []bool) bool
	dfs = func(u int, seen []bool) bool {
		for v := 0; v < n; v++ {
			if seen[v] {
				continue
			}
			ev := edges[u][v]
			if ev == dynamicval.VerdictDifferent {
				continue
			}
			if !allowUnclear && ev != dynamicval.VerdictAppMinted {
				continue
			}
			seen[v] = true
			if matchR[v] == -1 || dfs(matchR[v], seen) {
				matchR[v] = u
				return true
			}
		}
		return false
	}
	for u := 0; u < n; u++ {
		seen := make([]bool, n)
		if !dfs(u, seen) {
			return nil, false
		}
	}
	return matchR, true
}

func canonicalOrderFreeJSONKey(v any, depth int) (string, bool) {
	if depth > maxJSONParamDepth {
		return "", false
	}
	switch x := v.(type) {
	case nil:
		return "null", true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	case string:
		b, err := json.Marshal(x)
		if err != nil {
			return "", false
		}
		return "S:" + string(b), true
	case json.Number:
		s := string(x)
		if len(s) > 128 {
			return "N:" + s, true
		}
		if r, ok := new(big.Rat).SetString(s); ok {
			return "N:" + r.RatString(), true
		}
		return "N:" + s, true
	case []any:
		if len(x) > maxUnorderedListLen {
			return "", false
		}
		parts := make([]string, len(x))
		for i, elem := range x {
			k, ok := canonicalOrderFreeJSONKey(elem, depth+1)
			if !ok {
				return "", false
			}
			parts[i] = k
		}
		sort.Strings(parts)
		return "[" + strings.Join(parts, ",") + "]", true
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return "", false
			}
			vk, ok := canonicalOrderFreeJSONKey(x[k], depth+1)
			if !ok {
				return "", false
			}
			b.Write(kb)
			b.WriteByte(':')
			b.WriteString(vk)
		}
		b.WriteByte('}')
		return b.String(), true
	default:
		return "", false
	}
}

func sameJSONNumber(a, b string) bool {
	if a == b {
		return true
	}
	if ai, errA := strconv.ParseInt(a, 10, 64); errA == nil {
		if bi, errB := strconv.ParseInt(b, 10, 64); errB == nil {
			return ai == bi
		}
	}
	if au, errA := strconv.ParseUint(a, 10, 64); errA == nil {
		if bu, errB := strconv.ParseUint(b, 10, 64); errB == nil {
			return au == bu
		}
	}
	if len(a) > 128 || len(b) > 128 {
		return false
	}
	ra, okA := new(big.Rat).SetString(a)
	rb, okB := new(big.Rat).SetString(b)
	if !okA || !okB {
		return false
	}
	return ra.Cmp(rb) == 0
}

// lookupJSONBodyPath traverses a decoded request JSON body using a dotted path
// produced by mocknoise (e.g. "body.parameters.0.value" or "body.query.literals.1").
func lookupJSONBodyPath(root any, fullPath string) (any, bool) {
	p := strings.TrimPrefix(fullPath, "body.")
	if p == "" {
		return root, true
	}
	cur := root
	for p != "" {
		var seg string
		seg, p, _ = strings.Cut(p, ".")
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

// decodeJSONBodyMap decodes raw JSON bytes into map[string]any using
// json.Number so numeric precision is preserved.
func decodeJSONBodyMap(raw []byte) (map[string]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, false
	}
	return m, true
}

// envelopeTypeOf checks whether the parent JSON object at parentPath carries
// mysql.Parameter.MarshalJSON's "$type" discriminator ("bin" or "ts").
func envelopeTypeOf(root any, parentPath string) string {
	parent, ok := lookupJSONBodyPath(root, parentPath)
	if !ok {
		return ""
	}
	m, ok := parent.(map[string]any)
	if !ok {
		return ""
	}
	t, _ := m["$type"].(string)
	return t
}

// classifyExcusedValuePath checks whether fullPath refers to a user value
// field (EXECUTE parameter value, COM_QUERY inline literal, read query
// attribute) or SQL query template eligible for dynamic table-name excusal.
// Handles BOTH real mysql.Parameter.MarshalJSON envelopes
// ({"$type":"bin","data":...} -> .value.data and {"$type":"ts","value":...} ->
// .value.value) and legacy .$bin/.$ts paths. Structural fields (type, unsigned,
// name, $type) are NEVER excused.
func classifyExcusedValuePath(fullPath string, recMap, liveMap map[string]any) (kind mysqlValueKind, paramIdx int, ok bool) {
	if fullPath == "body.query.template" {
		return valKindQueryTemplate, -1, true
	}
	if strings.HasPrefix(fullPath, "body.query.literals.") {
		return valKindPlain, -1, true
	}
	if rest, isParam := strings.CutPrefix(fullPath, "body.parameters."); isParam {
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 {
			return valKindNone, -1, false
		}
		idx, err := strconv.Atoi(rest[:dot])
		if err != nil || idx < 0 {
			return valKindNone, -1, false
		}
		suffix := rest[dot:]
		return classifyValueSuffix(fullPath, suffix, idx, recMap, liveMap)
	}
	if rest, isAttr := strings.CutPrefix(fullPath, "body.attributes."); isAttr {
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 {
			return valKindNone, -1, false
		}
		suffix := rest[dot:]
		return classifyValueSuffix(fullPath, suffix, -1, recMap, liveMap)
	}
	return valKindNone, -1, false
}

func classifyValueSuffix(fullPath, suffix string, paramIdx int, recMap, liveMap map[string]any) (mysqlValueKind, int, bool) {
	switch suffix {
	case ".value":
		return valKindPlain, paramIdx, true
	case ".value.$bin":
		return valKindBin, paramIdx, true
	case ".value.$ts":
		return valKindTS, paramIdx, true
	case ".value.data":
		parentPath := strings.TrimSuffix(fullPath, ".data")
		if envelopeTypeOf(recMap, parentPath) == "bin" && envelopeTypeOf(liveMap, parentPath) == "bin" {
			return valKindBin, paramIdx, true
		}
		return valKindNone, -1, false
	case ".value.value":
		parentPath := strings.TrimSuffix(fullPath, ".value")
		if envelopeTypeOf(recMap, parentPath) == "ts" && envelopeTypeOf(liveMap, parentPath) == "ts" {
			return valKindTS, paramIdx, true
		}
		return valKindNone, -1, false
	default:
		return valKindNone, -1, false
	}
}

// binaryYAMLParentPath maps a mocknoise drift sub-path beneath a binary
// parameter value (e.g. "body.parameters.1.value.$type" or ".value.data") back
// to its parent ".value" path when one side is a {"$type":"bin","data":...}
// envelope and the other is a YAML-round-tripped byte array (and BOTH sides
// decode cleanly as binary bytes).
func binaryYAMLParentPath(fullPath string, recMap, liveMap map[string]any) (string, bool) {
	if !strings.HasPrefix(fullPath, "body.parameters.") && !strings.HasPrefix(fullPath, "body.attributes.") {
		return "", false
	}
	var parentPath string
	switch {
	case strings.HasSuffix(fullPath, ".value.$type"):
		parentPath = strings.TrimSuffix(fullPath, ".$type")
	case strings.HasSuffix(fullPath, ".value.data"):
		parentPath = strings.TrimSuffix(fullPath, ".data")
	case strings.HasSuffix(fullPath, ".value[]"):
		parentPath = strings.TrimSuffix(fullPath, "[]")
	case strings.HasSuffix(fullPath, ".value"):
		parentPath = fullPath
	default:
		return "", false
	}
	rBinEnv := envelopeTypeOf(recMap, parentPath) == "bin"
	lBinEnv := envelopeTypeOf(liveMap, parentPath) == "bin"
	if rBinEnv == lBinEnv {
		// Both are "$type":"bin" envelopes (handled directly by valKindBin) or
		// neither is (not a YAML byte-array vs bin-envelope mismatch).
		return "", false
	}
	rv, rOK := lookupJSONBodyPath(recMap, parentPath)
	lv, lOK := lookupJSONBodyPath(liveMap, parentPath)
	if !rOK || !lOK {
		return "", false
	}
	if _, ok := extractJSONValueBinaryBytes(rv); !ok {
		return "", false
	}
	if _, ok := extractJSONValueBinaryBytes(lv); !ok {
		return "", false
	}
	return parentPath, true
}

func decodeBase64Bounded(s string) ([]byte, bool) {
	if len(s) > base64.StdEncoding.EncodedLen(maxJSONParamBytes) {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	return b, true
}

// lookupRawExecuteParam fetches the raw Go mysql.Parameter from bundle at idx
// so non-UTF-8 string values (such as YAML-loaded BINARY(16) columns) are
// compared losslessly without json.Marshal UTF-8 replacement mangling.
func lookupRawExecuteParam(bundle *mysql.PacketBundle, idx int) (mysql.Parameter, bool) {
	if bundle == nil || idx < 0 {
		return mysql.Parameter{}, false
	}
	ep, ok := bundle.Message.(*mysql.StmtExecutePacket)
	if !ok || ep == nil || idx >= len(ep.Parameters) {
		return mysql.Parameter{}, false
	}
	return ep.Parameters[idx], true
}

// extractRawBinaryBytes converts a raw Go mysql.Parameter.Value into raw bytes
// when it represents binary data ([]byte, a YAML-round-tripped []any of byte
// integers 0..255, or a non-UTF-8 string).
func extractRawBinaryBytes(v any) ([]byte, bool) {
	switch x := v.(type) {
	case []byte:
		return x, true
	case string:
		if !utf8.ValidString(x) {
			return []byte(x), true
		}
		return nil, false
	case []any:
		if len(x) == 0 {
			return nil, false
		}
		out := make([]byte, len(x))
		for i, elem := range x {
			switch n := elem.(type) {
			case int:
				if n < 0 || n > 255 {
					return nil, false
				}
				out[i] = byte(n)
			case int64:
				if n < 0 || n > 255 {
					return nil, false
				}
				out[i] = byte(n)
			case uint64:
				if n > 255 {
					return nil, false
				}
				out[i] = byte(n)
			case float64:
				if n < 0 || n > 255 || n != float64(int(n)) {
					return nil, false
				}
				out[i] = byte(int(n))
			default:
				return nil, false
			}
		}
		return out, true
	default:
		return nil, false
	}
}

// extractJSONValueBinaryBytes extracts raw bytes from a decoded JSON body
// value (either a {"$type":"bin","data":"<base64>"} envelope or a YAML-round-
// tripped JSON array of byte integers 0..255).
func extractJSONValueBinaryBytes(v any) ([]byte, bool) {
	switch x := v.(type) {
	case map[string]any:
		if t, _ := x["$type"].(string); t == "bin" {
			if b64, ok := x["data"].(string); ok {
				return decodeBase64Bounded(b64)
			}
		}
		return nil, false
	case []any:
		if len(x) == 0 {
			return nil, false
		}
		out := make([]byte, len(x))
		for i, elem := range x {
			switch n := elem.(type) {
			case json.Number:
				iv, err := n.Int64()
				if err != nil || iv < 0 || iv > 255 {
					return nil, false
				}
				out[i] = byte(iv)
			case float64:
				if n < 0 || n > 255 || n != float64(int(n)) {
					return nil, false
				}
				out[i] = byte(int(n))
			default:
				return nil, false
			}
		}
		return out, true
	default:
		return nil, false
	}
}

// unquoteSQLLiteral strips surrounding SQL single quotes (and unescapes doubled
// quotes) from body.query.literals.* tokens so dynamicval classifies plain
// words and plain numbers accurately as VerdictDifferent rather than seeing
// SQL quotes as punctuation.
func unquoteSQLLiteral(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

// normalizeEpochNumberPair converts a pair of decimal/scientific-notation JSON
// numbers (e.g. "1.7980998000005e+12" from encoding/json float64 marshaling)
// into integer 10-digit (epoch sec) or 13-digit (epoch ms) strings ONLY when
// both sides parse cleanly as floats in the same epoch range. Ordinary numbers
// and floats (e.g. prices 19.99 vs 29.99) are returned verbatim.
func normalizeEpochNumberPair(recNum, liveNum string) (string, string) {
	if !strings.ContainsAny(recNum, ".eE") && !strings.ContainsAny(liveNum, ".eE") {
		return recNum, liveNum
	}
	rf, rErr := strconv.ParseFloat(recNum, 64)
	lf, lErr := strconv.ParseFloat(liveNum, 64)
	if rErr != nil || lErr != nil {
		return recNum, liveNum
	}
	inEpochRange := func(f float64) int {
		if f >= 1e9 && f < 1e10 {
			return 10
		}
		if f >= 1e12 && f < 1e13 {
			return 13
		}
		return 0
	}
	rKind, lKind := inEpochRange(rf), inEpochRange(lf)
	if rKind != 0 && rKind == lKind {
		return strconv.FormatInt(int64(rf), 10), strconv.FormatInt(int64(lf), 10)
	}
	return recNum, liveNum
}

// evaluateBinaryBytesPair compares two raw binary byte slices. Non-UTF-8
// binary BLOBs are NEVER silently ignored or passed raw to dynamicval: only a
// pair of 16-byte RFC 4122 dynamic UUIDs (v1/v4/v6/v7, e.g. MySQL BINARY(16))
// is formatted to canonical UUID strings for dynamicval origin + class check.
// Valid UTF-8 byte slices (e.g. MYSQL_TYPE_JSON sent as []byte) follow normal
// JSON / dynamicval evaluation.
func evaluateBinaryBytesPair(path string, rb, lb []byte, allowJSON, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	if bytes.Equal(rb, lb) {
		return dynamicval.VerdictAppMinted, ""
	}
	if !utf8.Valid(rb) || !utf8.Valid(lb) {
		rUUID, rOK := formatBinaryUUID16IfRFC4122(rb)
		lUUID, lOK := formatBinaryUUID16IfRFC4122(lb)
		if rOK && lOK && leafEval != nil {
			return leafEval(path, rUUID, lUUID)
		}
		// Opaque non-UTF-8 binary BLOBs (e.g. Spring Session JDBC
		// setBytes, bcrypt bytes) cannot be turned into text -> UNCLEAR, never
		// automatic 'different' (refuse only when another field differs).
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "binary_blob_unclear"
		}
		return dynamicval.VerdictDifferent, "binary_blob_diff"
	}
	return evaluateUTF8StringPair(path, string(rb), string(lb), allowJSON, allowUnorderedArrays, leafEval)
}

// isASCIIAlphaOnly reports whether s is a non-empty pure ASCII letter word.
func isASCIIAlphaOnly(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func evaluateUTF8StringPair(path, rs, ls string, allowJSON, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	if rs == ls {
		return dynamicval.VerdictAppMinted, ""
	}
	// Pure ASCII letter words differing ONLY in case (e.g. 'acme' vs 'acmE')
	// are distinct business words, never app-minted random values or unclear.
	if strings.EqualFold(rs, ls) && isASCIIAlphaOnly(rs) && isASCIIAlphaOnly(ls) {
		return dynamicval.VerdictDifferent, "case_diff"
	}
	// Check base64-encoded 16-byte RFC 4122 dynamic UUIDs (as MySQL
	// prepared-statement decoding stores non-ASCII BINARY(16) parameters).
	if leafEval != nil {
		if rb, rOK := decodeBase64Exact16(rs); rOK {
			if lb, lOK := decodeBase64Exact16(ls); lOK {
				if rUUID, rU := formatBinaryUUID16IfRFC4122(rb); rU {
					if lUUID, lU := formatBinaryUUID16IfRFC4122(lb); lU {
						return leafEval(path, rUUID, lUUID)
					}
				}
			}
		}
	}
	if allowJSON && isJSONContainerString(rs) && isJSONContainerString(ls) {
		jv, jr := sameJSONStringValueVerdict(rs, ls, allowUnorderedArrays, leafEval)
		if jv != dynamicval.VerdictDifferent {
			return jv, jr
		}
		return dynamicval.VerdictDifferent, jr
	}
	if leafEval != nil {
		fv, fr := leafEval(path, rs, ls)
		// Guard short (<6-char) unrecognized values (e.g. "k0", "k1", "v2")
		// against falling into VerdictUnclear so short keyed lookups stay
		// strictly exact while real opaque IDs (cuid, nanoid, bcrypt, hex,
		// binary blobs, oversized JSON) still pass.
		if fv == dynamicval.VerdictUnclear && (len(rs) < 6 || len(ls) < 6) {
			return dynamicval.VerdictDifferent, "short_value_diff"
		}
		return fv, fr
	}
	return dynamicval.VerdictDifferent, "value_diff"
}

// hasSQLInKeyword performs a cheap case-insensitive check for an IN (...)
// clause so statements without IN never parse SQL during Tier 2.
func hasSQLInKeyword(sqlText string) bool {
	if len(sqlText) < 6 {
		return false
	}
	for i := 1; i+2 < len(sqlText); i++ {
		c := sqlText[i]
		if c != 'i' && c != 'I' {
			continue
		}
		c2 := sqlText[i+1]
		if c2 != 'n' && c2 != 'N' {
			continue
		}
		prev := sqlText[i-1]
		next := sqlText[i+2]
		if (prev == ' ' || prev == '\t' || prev == '\n' || prev == '\r' || prev == ')') &&
			(next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '(') {
			return true
		}
	}
	return false
}

// canonicalInListElemKey renders a JSON-decoded MySQL parameter/literal value
// from strictGate's body map into a type-preserving canonical key for multiset
// comparison of SQL IN (...) tuples. Returns ("", false) for uncomparable shapes.
func canonicalInListElemKey(v any, isLiteral bool) (string, bool) {
	switch x := v.(type) {
	case string:
		if isLiteral {
			return "L:" + x, true
		}
		return "S:" + x, true
	case json.Number:
		if r, ok := new(big.Rat).SetString(strings.TrimSpace(string(x))); ok {
			return "N:" + r.RatString(), true
		}
		return "N:" + string(x), true
	case bool:
		if x {
			return "B:1", true
		}
		return "B:0", true
	case nil:
		return "NULL", true
	case map[string]any:
		// Encoded binary/timestamp envelope ($type:bin / $type:ts).
		b, err := json.Marshal(x)
		if err != nil {
			return "", false
		}
		return "M:" + string(b), true
	default:
		return "", false
	}
}

// evalInListElemPair evaluates two unmatched SQL IN (...) element values using
// leafEval.
func evalInListElemPair(path string, rv, lv any, isLiteral bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	if rRaw, rBin := extractJSONValueBinaryBytes(rv); rBin {
		if lRaw, lBin := extractJSONValueBinaryBytes(lv); lBin {
			return evaluateBinaryBytesPair(path, rRaw, lRaw, false, false, leafEval)
		}
		return dynamicval.VerdictDifferent, "in_list_type_mismatch"
	}
	switch rx := rv.(type) {
	case string:
		lx, ok := lv.(string)
		if !ok {
			return dynamicval.VerdictDifferent, "in_list_type_mismatch"
		}
		if isLiteral {
			rx = unquoteSQLLiteral(rx)
			lx = unquoteSQLLiteral(lx)
		}
		return evaluateUTF8StringPair(path, rx, lx, false, false, leafEval)
	case json.Number:
		lx, ok := lv.(json.Number)
		if !ok {
			return dynamicval.VerdictDifferent, "in_list_type_mismatch"
		}
		rs, ls := normalizeEpochNumberPair(string(rx), string(lx))
		return leafEval(path, rs, ls)
	default:
		return dynamicval.VerdictDifferent, "in_list_type_mismatch"
	}
}

// excusedInListDriftPaths returns the set of drift paths in vDrift that belong
// to a SQL IN / NOT IN tuple whose recorded and live elements match as a
// multiset (exact O(N) canonical-key stripping up to maxUnorderedListLen, then
// single-pass pairwise comparison + Kuhn bipartite matching on ONLY the
// remaining unmatched tail when leafEval != nil). Any item with zero matching
// partners is refused immediately, and a used-up budget never turns
// "different" into a match.
func excusedInListDriftPaths(vDrift map[string][]string, recMap, liveMap map[string]any, inGroups *sqlFieldNames, leafEval mysqlLeafEvaluator) (map[string]struct{}, dynamicval.Verdict, string, string) {
	if inGroups == nil || len(vDrift) == 0 {
		return nil, dynamicval.VerdictAppMinted, "", ""
	}
	var excused map[string]struct{}
	overall := dynamicval.VerdictAppMinted
	unclearPath, unclearReason := "", ""

	markGroup := func(grp []int, makePath func(int) string) {
		if excused == nil {
			excused = make(map[string]struct{}, len(grp))
		}
		for _, idx := range grp {
			excused[makePath(idx)] = struct{}{}
		}
	}

	checkGroups := func(groups [][]int, makePath func(int) string, isLiteral bool) {
		for _, grp := range groups {
			if len(grp) < 2 {
				continue
			}
			hasDrift := false
			for _, idx := range grp {
				if _, ok := vDrift[makePath(idx)]; ok {
					hasDrift = true
					break
				}
			}
			if !hasDrift {
				continue
			}
			n := len(grp)
			recVals := make([]any, n)
			liveVals := make([]any, n)
			recKeys := make([]string, n)
			liveKeys := make([]string, n)
			valid := true
			for j, idx := range grp {
				p := makePath(idx)
				rv, rOK := lookupJSONBodyPath(recMap, p)
				lv, lOK := lookupJSONBodyPath(liveMap, p)
				if !rOK || !lOK {
					valid = false
					break
				}
				rk, ok1 := canonicalInListElemKey(rv, isLiteral)
				lk, ok2 := canonicalInListElemKey(lv, isLiteral)
				if !ok1 || !ok2 {
					valid = false
					break
				}
				recVals[j] = rv
				liveVals[j] = lv
				recKeys[j] = rk
				liveKeys[j] = lk
			}
			if !valid {
				continue
			}
			// O(N) exact canonical-key stripping first (supports large IN lists
			// up to maxUnorderedListLen without hitting quadratic caps).
			liveBuckets := make(map[string][]int, n)
			for j, lk := range liveKeys {
				liveBuckets[lk] = append(liveBuckets[lk], j)
			}
			matchedLive := make([]bool, n)
			var remRec []int
			for i, rk := range recKeys {
				if idxs := liveBuckets[rk]; len(idxs) > 0 {
					matchedLive[idxs[0]] = true
					liveBuckets[rk] = idxs[1:]
				} else {
					remRec = append(remRec, i)
				}
			}
			if len(remRec) == 0 {
				markGroup(grp, makePath)
				continue
			}
			if leafEval == nil {
				continue
			}
			remLive := make([]int, 0, len(remRec))
			for j, used := range matchedLive {
				if !used {
					remLive = append(remLive, j)
				}
			}
			m := len(remRec)
			if m != len(remLive) {
				continue
			}
			edges := make([][]dynamicval.Verdict, m)
			reasons := make([][]string, m)
			for a := 0; a < m; a++ {
				edges[a] = make([]dynamicval.Verdict, m)
				reasons[a] = make([]string, m)
			}
			colHasPartner := make([]bool, m)
			work := 0
			budgetExhausted := false
			noPartner := false
			for a := 0; a < m; a++ {
				p := makePath(grp[remRec[a]])
				rowHasPartner := false
				rowComplete := true
				for b := 0; b < m; b++ {
					if work >= maxUnorderedJSONWork {
						rowComplete = false
						budgetExhausted = true
						break
					}
					work++
					ev, er := evalInListElemPair(p, recVals[remRec[a]], liveVals[remLive[b]], isLiteral, leafEval)
					edges[a][b], reasons[a][b] = ev, er
					if ev != dynamicval.VerdictDifferent {
						rowHasPartner = true
						colHasPartner[b] = true
					}
				}
				if !rowComplete {
					break
				}
				if !rowHasPartner {
					noPartner = true
					break
				}
			}
			if noPartner {
				continue
			}
			if !budgetExhausted {
				for b := 0; b < m; b++ {
					if !colHasPartner[b] {
						noPartner = true
						break
					}
				}
				if noPartner {
					continue
				}
			}
			if hasPerfectBipartiteMatch(edges, false) {
				markGroup(grp, makePath)
				continue
			}
			if matchR, ok := findPerfectBipartiteMatch(edges, true); ok {
				markGroup(grp, makePath)
				if overall != dynamicval.VerdictUnclear {
					overall = dynamicval.VerdictUnclear
					unclearPath = makePath(grp[remRec[0]])
					unclearReason = "in_list_unclear"
					for b, a := range matchR {
						if a >= 0 && edges[a][b] == dynamicval.VerdictUnclear && reasons[a][b] != "" {
							unclearPath = makePath(grp[remRec[a]])
							unclearReason = reasons[a][b]
							break
						}
					}
				}
			}
		}
	}
	if len(inGroups.paramInGroups) > 0 {
		checkGroups(inGroups.paramInGroups, func(i int) string {
			return "body.parameters." + strconv.Itoa(i) + ".value"
		}, false)
	}
	if len(inGroups.litInGroups) > 0 {
		checkGroups(inGroups.litInGroups, func(i int) string {
			return "body.query.literals." + strconv.Itoa(i)
		}, true)
	}
	return excused, overall, unclearPath, unclearReason
}

// allowsExcusedDriftVerdict reports whether every drifted field of mock (under
// strictGate.compare) is a value field excused by JSON equivalence (when
// allowJSON is true), SQL IN (...) list-order equivalence (when allowUnorderedArrays
// is true and inGroups != nil), or leafEval (three-way dynamicval.Verdict).
// Returns (fit, overallVerdict, unclearPath, unclearReason). Missing fields,
// extra fields, type changes, or structural template changes are NEVER excused.
func (g *strictGate) allowsExcusedDriftVerdict(mock *models.Mock, verdicts *map[*models.Mock]gateVerdict, leftOut []string, allowJSON, allowUnorderedArrays bool, inGroups *sqlFieldNames, leafEval mysqlLeafEvaluator) (bool, dynamicval.Verdict, string, string) {
	if !g.hasLiveBody() || mock == nil {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	// Ensure strict comparison ran so v.drift is populated.
	if g.compare(g.strictEngine(), verdicts, mock, leftOut...) {
		return true, dynamicval.VerdictAppMinted, "", ""
	}
	v, ok := (*verdicts)[mock]
	if !ok || len(v.drift) == 0 {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	recBytes, recOK := g.recordedBody(mock)
	liveBytes, liveOK := g.bodyFor(mock)
	if !recOK || !liveOK {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	recMap, ok := decodeJSONBodyMap(recBytes)
	if !ok {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	liveMap, ok := decodeJSONBodyMap(liveBytes)
	if !ok {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	var recBundle *mysql.PacketBundle
	if len(mock.Spec.MySQLRequests) == 1 {
		recBundle = &mock.Spec.MySQLRequests[0].PacketBundle
	}

	overall := dynamicval.VerdictAppMinted
	unclearPath, unclearReason := "", ""

	var excusedIn map[string]struct{}
	if allowUnorderedArrays && inGroups != nil {
		var inVerdict dynamicval.Verdict
		var inUPath, inUReason string
		excusedIn, inVerdict, inUPath, inUReason = excusedInListDriftPaths(v.drift, recMap, liveMap, inGroups, leafEval)
		if inVerdict == dynamicval.VerdictUnclear {
			overall = dynamicval.VerdictUnclear
			unclearPath = inUPath
			unclearReason = inUReason
		}
	}

	var evaluatedBinParents map[string]struct{}

	for path := range v.drift {
		if _, inExcused := excusedIn[path]; inExcused {
			continue
		}
		// When a recorded []byte parameter round-trips through mockdb YAML,
		// yaml.v3 reloads it as []any of byte integers (marshaled as a JSON
		// array) while the live []byte marshals as {"$type":"bin","data":"..."}.
		// mocknoise reports drift on the parent ".value" and/or its envelope
		// sub-paths (".value.$type", ".value.data"). Collapse those sub-paths
		// onto their parent ".value" ONLY when one side is a real "$type":"bin"
		// envelope and BOTH sides decode as valid binary byte slices.
		if binParent, isBinSub := binaryYAMLParentPath(path, recMap, liveMap); isBinSub {
			if evaluatedBinParents != nil {
				if _, done := evaluatedBinParents[binParent]; done {
					continue
				}
			} else {
				evaluatedBinParents = make(map[string]struct{}, 2)
			}
			evaluatedBinParents[binParent] = struct{}{}
			path = binParent
		}
		valKind, paramIdx, eligible := classifyExcusedValuePath(path, recMap, liveMap)
		if !eligible {
			return false, dynamicval.VerdictDifferent, "", ""
		}
		rv, rFound := lookupJSONBodyPath(recMap, path)
		lv, lFound := lookupJSONBodyPath(liveMap, path)
		if !rFound || !lFound {
			return false, dynamicval.VerdictDifferent, "", ""
		}

		var fv dynamicval.Verdict
		var fr string

		switch valKind {
		case valKindBin:
			rB64, rOK := rv.(string)
			lB64, lOK := lv.(string)
			if !rOK || !lOK {
				return false, dynamicval.VerdictDifferent, "", ""
			}
			rb, rDec := decodeBase64Bounded(rB64)
			lb, lDec := decodeBase64Bounded(lB64)
			if !rDec || !lDec {
				if leafEval != nil {
					fv, fr = dynamicval.VerdictUnclear, "binary_over_limit"
					goto checkVerdict
				}
				return false, dynamicval.VerdictDifferent, "", ""
			}
			fv, fr = evaluateBinaryBytesPair(path, rb, lb, allowJSON, allowUnorderedArrays, leafEval)

		case valKindQueryTemplate:
			if leafEval == nil {
				return false, dynamicval.VerdictDifferent, "", ""
			}
			rTpl, rOK := rv.(string)
			lTpl, lOK := lv.(string)
			if !rOK || !lOK {
				return false, dynamicval.VerdictDifferent, "", ""
			}
			tablePairs, ok := extractSQLDifferingTablePairs(rTpl, lTpl)
			if !ok || len(tablePairs) == 0 {
				return false, dynamicval.VerdictDifferent, "", ""
			}
			fv = dynamicval.VerdictAppMinted
			for _, tp := range tablePairs {
				tv, tr := leafEval(path, tp[0], tp[1])
				if tv == dynamicval.VerdictDifferent {
					return false, dynamicval.VerdictDifferent, "", ""
				}
				if tv == dynamicval.VerdictUnclear && fv != dynamicval.VerdictUnclear {
					fv = dynamicval.VerdictUnclear
					fr = tr
				}
			}

		case valKindTS:
			rTS, rOK := rv.(string)
			lTS, lOK := lv.(string)
			if !rOK || !lOK || leafEval == nil {
				return false, dynamicval.VerdictDifferent, "", ""
			}
			fv, fr = leafEval(path, rTS, lTS)

		case valKindPlain:
			// Inspect raw Go Parameter.Value when available so non-UTF-8
			// Go strings and YAML-round-tripped []any byte slices (such as
			// BINARY(16) or 200-byte BLOBs loaded from YAML / wire) are
			// compared losslessly without encoding/json UTF-8 mangling or
			// array-vs-bin-envelope type mismatch.
			if paramIdx >= 0 && recBundle != nil && g.live != nil {
				rp, rHas := lookupRawExecuteParam(recBundle, paramIdx)
				lp, lHas := lookupRawExecuteParam(g.live, paramIdx)
				if rHas && lHas {
					if rRawBytes, rIsBin := extractRawBinaryBytes(rp.Value); rIsBin {
						if lRawBytes, lIsBin := extractRawBinaryBytes(lp.Value); lIsBin {
							fv, fr = evaluateBinaryBytesPair(path, rRawBytes, lRawBytes, allowJSON, allowUnorderedArrays, leafEval)
							goto checkVerdict
						}
					}
					if rRawStr, rIsStr := rp.Value.(string); rIsStr {
						if lRawStr, lIsStr := lp.Value.(string); lIsStr {
							if !utf8.ValidString(rRawStr) || !utf8.ValidString(lRawStr) {
								fv, fr = evaluateBinaryBytesPair(path, []byte(rRawStr), []byte(lRawStr), false, false, leafEval)
								goto checkVerdict
							}
						}
					}
				}
			}

			if rRawBytes, rIsBin := extractJSONValueBinaryBytes(rv); rIsBin {
				if lRawBytes, lIsBin := extractJSONValueBinaryBytes(lv); lIsBin {
					fv, fr = evaluateBinaryBytesPair(path, rRawBytes, lRawBytes, allowJSON, allowUnorderedArrays, leafEval)
					goto checkVerdict
				}
			}
			if rs, rStr := rv.(string); rStr {
				ls, lStr := lv.(string)
				if !lStr {
					return false, dynamicval.VerdictDifferent, "", ""
				}
				if strings.HasPrefix(path, "body.query.literals.") {
					rs = unquoteSQLLiteral(rs)
					ls = unquoteSQLLiteral(ls)
				}
				fv, fr = evaluateUTF8StringPair(path, rs, ls, allowJSON, allowUnorderedArrays, leafEval)
			} else if rn, rNum := rv.(json.Number); rNum {
				ln, lNum := lv.(json.Number)
				if !lNum || leafEval == nil {
					return false, dynamicval.VerdictDifferent, "", ""
				}
				// Supports integers AND decimal/float epoch ms (normalizing
				// scientific notation from encoding/json float64 marshaling
				// when both sides are valid 10-digit or 13-digit epoch values).
				rs, ls := normalizeEpochNumberPair(string(rn), string(ln))
				fv, fr = leafEval(path, rs, ls)
			} else {
				return false, dynamicval.VerdictDifferent, "", ""
			}
		default:
			return false, dynamicval.VerdictDifferent, "", ""
		}

	checkVerdict:
		if fv == dynamicval.VerdictDifferent {
			return false, dynamicval.VerdictDifferent, "", ""
		}
		if fv == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
			overall = dynamicval.VerdictUnclear
			unclearPath = path
			unclearReason = fr
		}
	}
	return true, overall, unclearPath, unclearReason
}

type mysqlExcusedPick struct {
	mock          *models.Mock
	verdict       dynamicval.Verdict
	lookAlike     bool
	unclearPath   string
	unclearReason string
}

// mysqlRequestMayHaveJSON reports whether req's live parameters or SQL text
// could contain a JSON object or array value (a quick O(params) check so
// non-JSON COM_STMT_EXECUTE look-alikes skip Tier 2A/2B without scanning the
// whole candidate slice).
func mysqlRequestMayHaveJSON(req mysql.Request, sqlText string) bool {
	if req.Header == nil {
		return true
	}
	hasJSONParam := func(params []mysql.Parameter) bool {
		for _, p := range params {
			switch v := p.Value.(type) {
			case string:
				if strings.ContainsAny(v, "{[") {
					return true
				}
			case []byte:
				if bytes.IndexByte(v, '{') >= 0 || bytes.IndexByte(v, '[') >= 0 {
					return true
				}
			}
		}
		return false
	}
	switch msg := req.Message.(type) {
	case *mysql.StmtExecutePacket:
		return msg != nil && hasJSONParam(msg.Parameters)
	case *mysql.QueryPacket:
		if strings.ContainsAny(sqlText, "{[") {
			return true
		}
		return msg != nil && hasJSONParam(msg.Parameters)
	default:
		return strings.ContainsAny(sqlText, "{[")
	}
}

// pickExcusedMySQLMock selects the earliest unused fitting candidate from cands
// (first testsOwn(m)==true, then the rest if none of the open test's own fit)
// in recorded order across tiered precedence:
//   - Tier 2A: pure JSON key-order equivalence (strict array order).
//   - Tier 2B: pure JSON unordered-array and/or SQL IN (...) list-order
//     equivalence (1 per-set notice).
//   - Tier 3A (VerdictAppMinted): dynamicval + JSON + IN-list -- stops scanning
//     as soon as the first two unused fitting recordings are seen (O(1) on
//     look-alike pools), with 1 per-set notice only when >=2 candidates fit or
//     scanning stopped at the candidate evaluation cap with a fit.
//   - Tier 3B (VerdictUnclear, only when 0 Tier 3A fits): first unused fitting
//     recording in recorded order with 1 per-set notice; distinct business
//     fields (VerdictDifferent) are always refused.
func pickExcusedMySQLMock(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	verdicts *map[*models.Mock]gateVerdict,
	leftOut []string,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	sqlText string,
	req mysql.Request,
) mysqlExcusedPick {
	if len(cands) == 0 || gate == nil {
		return mysqlExcusedPick{}
	}

	// Tier 2A & 2B: pure JSON equivalence (key-order, then unordered arrays)
	// and SQL IN (...) list-order equivalence. Check the live request first so
	// plain non-JSON COM_STMT_EXECUTE look-alikes skip Tier 2A/2B in O(1)
	// instead of scanning all candidates twice before Tier 3A.
	mayHaveJSON := mysqlRequestMayHaveJSON(req, sqlText)
	var fnames sqlFieldNames
	fnamesParsed := false
	getFNames := func() sqlFieldNames {
		if !fnamesParsed {
			fnames = extractSQLValueFieldNames(sqlText)
			fnamesParsed = true
		}
		return fnames
	}
	mayHaveInList := hasSQLInKeyword(sqlText)
	if mayHaveJSON {
		if first, _ := pickFirstOrderedExcusedMock(ctx, cands, testsOwn, false, func(m *models.Mock) bool {
			fit, v, _, _ := gate.allowsExcusedDriftVerdict(m, verdicts, leftOut, true, false, nil, nil)
			return fit && v == dynamicval.VerdictAppMinted
		}); first != nil {
			return mysqlExcusedPick{mock: first, verdict: dynamicval.VerdictAppMinted}
		}
	}
	if mayHaveJSON || mayHaveInList {
		var inPtr *sqlFieldNames
		if mayHaveInList {
			fn := getFNames()
			if len(fn.paramInGroups) > 0 || len(fn.litInGroups) > 0 {
				inPtr = &fn
			}
		}
		if mayHaveJSON || inPtr != nil {
			if first, lookAlike := pickFirstOrderedExcusedMock(ctx, cands, testsOwn, true, func(m *models.Mock) bool {
				fit, v, _, _ := gate.allowsExcusedDriftVerdict(m, verdicts, leftOut, mayHaveJSON, true, inPtr, nil)
				return fit && v == dynamicval.VerdictAppMinted
			}); first != nil {
				if lookAlike {
					noticeMySQLDynamicLookAlikeOnce(logger, mockDb, sqlLogShape(sqlText))
				}
				return mysqlExcusedPick{mock: first, verdict: dynamicval.VerdictAppMinted, lookAlike: lookAlike}
			}
		}
	}

	// Skip Tier 3 dynamicval excuse ONLY during an active record learn round
	// (opts.Learn && !integrations.LearnEnded(mockDb)), never during normal
	// replay (where proxy.Proxy attaches learn.Tracker with opts.Learn=false)
	// or detect-on-serve auto-replay (opts.NoiseDetection()).
	if isMySQLLearnRound(ctx) {
		return mysqlExcusedPick{}
	}

	// Tier 3 (dynamicval three-way Verdict): build baseOpts ONCE per call on
	// the held store so Now and origin index are pinned across all candidates.
	baseOpts := newMySQLDynamicValBaseOpts(logger, mockDb)
	fn := getFNames()
	attrNames := extractLiveAttrNames(req)

	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		var firstAppMinted *models.Mock
		var firstUnclear *models.Mock
		unclearPath, unclearReason := "", ""
		hitCap := false
		evaluated := 0

		seenPtr := make(map[*models.Mock]struct{}, min(len(cands), 32))
		seenName := make(map[string]struct{}, min(len(cands), 32))
		for _, m := range cands {
			if ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}, true
			}
			if m == nil {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			seenPtr[m] = struct{}{}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					continue
				}
				seenName[m.Name] = struct{}{}
			}
			if testsOwn != nil && testsOwn(m) != wantOwn {
				continue
			}
			if evaluated >= maxUniqueFitCandidates {
				if firstAppMinted != nil || firstUnclear != nil || !wantOwn || evaluated >= maxUniqueFitCandidates*8 {
					hitCap = true
					break
				}
			}
			evaluated++
			eval := newMySQLDynamicValVerdictEvaluator(baseOpts, m, fn, attrNames)
			fit, v, uPath, uReason := gate.allowsExcusedDriftVerdict(m, verdicts, leftOut, true, true, &fn, eval)
			if !fit {
				continue
			}
			switch v {
			case dynamicval.VerdictAppMinted:
				if firstAppMinted == nil {
					firstAppMinted = m
				} else {
					// Found >= 2 VerdictAppMinted fits: stop scanning in O(1)
					// and serve the earliest unused recording in recorded order.
					return mysqlExcusedPick{
						mock:      firstAppMinted,
						verdict:   dynamicval.VerdictAppMinted,
						lookAlike: true,
					}, true
				}
			case dynamicval.VerdictUnclear:
				// A recording with regex/secret noise (m.Noise) must keep all
				// non-masked fields exact or proven VerdictAppMinted; never
				// excuse a non-masked diff on a masked recording via VerdictUnclear.
				if len(m.Noise) == 0 && firstUnclear == nil {
					firstUnclear = m
					unclearPath = uPath
					unclearReason = uReason
				}
			}
		}

		if firstAppMinted != nil {
			return mysqlExcusedPick{
				mock:      firstAppMinted,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: hitCap,
			}, true
		}
		if firstUnclear != nil {
			return mysqlExcusedPick{
				mock:          firstUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				unclearPath:   unclearPath,
				unclearReason: unclearReason,
			}, true
		}
		return mysqlExcusedPick{}, false
	}

	pick, decided := evalTier(true)
	if !decided && testsOwn != nil {
		pick, _ = evalTier(false)
	}
	if pick.mock != nil {
		shape := sqlLogShape(sqlText)
		if pick.verdict == dynamicval.VerdictUnclear {
			noticeMySQLUnclearOnce(logger, mockDb, pick.unclearPath, pick.unclearReason, shape)
		} else if pick.lookAlike {
			noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
		}
	}
	return pick
}

// pickExcusedMySQLExecDynamicTableMock handles COM_STMT_EXECUTE candidates
// whose prepared SQL differs from liveSQL ONLY in dynamic app-made table names
// (e.g. daily_counter_20261223 -> daily_counter_20261224, rate_limit_20261223_1430
// -> rate_limit_20261224_1545, tmp_work_<uuid>), while still requiring every
// bound parameter to match exactly or via dynamicval/JSON/IN-list excusal.
func pickExcusedMySQLExecDynamicTableMock(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	verdicts *map[*models.Mock]gateVerdict,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
) mysqlExcusedPick {
	if len(cands) == 0 || gate == nil || liveSQL == "" || isMySQLLearnRound(ctx) {
		return mysqlExcusedPick{}
	}
	baseOpts := newMySQLDynamicValBaseOpts(logger, mockDb)
	fnames := extractSQLValueFieldNames(liveSQL)
	attrNames := extractLiveAttrNames(req)

	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		var firstAppMinted *models.Mock
		var firstUnclear *models.Mock
		unclearPath, unclearReason := "", ""
		hitCap := false
		evaluated := 0

		seenPtr := make(map[*models.Mock]struct{}, min(len(cands), 32))
		seenName := make(map[string]struct{}, min(len(cands), 32))
		for _, m := range cands {
			if ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}, true
			}
			if m == nil {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			seenPtr[m] = struct{}{}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					continue
				}
				seenName[m.Name] = struct{}{}
			}
			if testsOwn != nil && testsOwn(m) != wantOwn {
				continue
			}
			if evaluated >= maxUniqueFitCandidates {
				if firstAppMinted != nil || firstUnclear != nil || !wantOwn || evaluated >= maxUniqueFitCandidates*8 {
					hitCap = true
					break
				}
			}
			evaluated++
			recSQL := gate.queries[m]
			tablePairs, ok := extractSQLDifferingTablePairs(recSQL, liveSQL)
			if !ok || len(tablePairs) == 0 {
				continue
			}
			eval := newMySQLDynamicValVerdictEvaluator(baseOpts, m, fnames, attrNames)
			tableVerdict := dynamicval.VerdictAppMinted
			tableUnclearReason := ""
			tableOK := true
			for _, tp := range tablePairs {
				tv, tr := eval("body.query.template", tp[0], tp[1])
				if tv == dynamicval.VerdictDifferent {
					tableOK = false
					break
				}
				if tv == dynamicval.VerdictUnclear && tableVerdict != dynamicval.VerdictUnclear {
					tableVerdict = dynamicval.VerdictUnclear
					tableUnclearReason = tr
				}
			}
			if !tableOK {
				continue
			}
			fit, pv, uPath, uReason := gate.allowsExcusedDriftVerdict(m, verdicts, nil, true, true, &fnames, eval)
			if !fit {
				continue
			}
			overall := pv
			if tableVerdict == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				uPath = "body.query.template"
				uReason = tableUnclearReason
			}
			switch overall {
			case dynamicval.VerdictAppMinted:
				if firstAppMinted == nil {
					firstAppMinted = m
				} else {
					return mysqlExcusedPick{
						mock:      firstAppMinted,
						verdict:   dynamicval.VerdictAppMinted,
						lookAlike: true,
					}, true
				}
			case dynamicval.VerdictUnclear:
				if len(m.Noise) == 0 && firstUnclear == nil {
					firstUnclear = m
					unclearPath = uPath
					unclearReason = uReason
				}
			}
		}

		if firstAppMinted != nil {
			return mysqlExcusedPick{
				mock:      firstAppMinted,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: hitCap,
			}, true
		}
		if firstUnclear != nil {
			return mysqlExcusedPick{
				mock:          firstUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				unclearPath:   unclearPath,
				unclearReason: unclearReason,
			}, true
		}
		return mysqlExcusedPick{}, false
	}

	pick, decided := evalTier(true)
	if !decided && testsOwn != nil {
		pick, _ = evalTier(false)
	}
	if pick.mock != nil {
		shape := sqlLogShape(liveSQL)
		if pick.verdict == dynamicval.VerdictUnclear {
			noticeMySQLUnclearOnce(logger, mockDb, pick.unclearPath, pick.unclearReason, shape)
		} else if pick.lookAlike {
			noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
		}
	}
	return pick
}

// pickFirstOrderedExcusedMock scans cands (filtering testsOwn(m) == wantOwn
// BEFORE applying the maxUniqueFitCandidates evaluation cap) and returns the
// earliest unused fitting recording in recorded order, plus lookAlike=true
// only when checkLookAlike is true and >=2 eligible candidates fit or the
// evaluation cap stopped scanning after finding a fit.
func pickFirstOrderedExcusedMock(ctx context.Context, cands []*models.Mock, testsOwn func(*models.Mock) bool, checkLookAlike bool, fits func(*models.Mock) bool) (*models.Mock, bool) {
	if len(cands) == 0 {
		return nil, false
	}
	checkTier := func(wantOwn bool) (*models.Mock, bool) {
		seenPtr := make(map[*models.Mock]struct{}, min(len(cands), 32))
		seenName := make(map[string]struct{}, min(len(cands), 32))
		var first *models.Mock
		evaluated := 0
		for _, m := range cands {
			if ctx != nil && ctx.Err() != nil {
				return nil, false
			}
			if m == nil {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			seenPtr[m] = struct{}{}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					continue
				}
				seenName[m.Name] = struct{}{}
			}
			if testsOwn != nil && testsOwn(m) != wantOwn {
				continue
			}
			if evaluated >= maxUniqueFitCandidates {
				if first != nil || !wantOwn || evaluated >= maxUniqueFitCandidates*8 {
					return first, first != nil
				}
			}
			evaluated++
			if fits(m) {
				if !checkLookAlike {
					return m, false
				}
				if first == nil {
					first = m
				} else {
					return first, true
				}
			}
		}
		return first, false
	}
	if m, lookAlike := checkTier(true); m != nil {
		return m, lookAlike
	}
	if testsOwn == nil {
		return nil, false
	}
	return checkTier(false)
}
