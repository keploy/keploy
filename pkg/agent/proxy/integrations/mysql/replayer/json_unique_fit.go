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
	// maxUniqueFitCandidates bounds the number of drifted same-statement
	// candidates examined for JSON key-order or dynamicval unique-fit matching.
	maxUniqueFitCandidates = 512
	// maxUnorderedJSONArrayLen bounds unordered JSON array element-count for
	// bipartite/multiset matching so work stays strictly bounded (no clock).
	maxUnorderedJSONArrayLen = 64
	// maxUnorderedJSONWork caps total recursive element comparisons inside
	// unordered JSON array matching.
	maxUnorderedJSONWork = 4096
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
		return dynamicval.VerdictDifferent, "json_too_large"
	}
	if !isJSONContainerString(recStr) || !isJSONContainerString(liveStr) {
		return dynamicval.VerdictDifferent, "not_json_container"
	}
	rv, ok := decodeStrictJSONContainer(recStr)
	if !ok {
		return dynamicval.VerdictDifferent, "invalid_recorded_json"
	}
	lv, ok := decodeStrictJSONContainer(liveStr)
	if !ok {
		return dynamicval.VerdictDifferent, "invalid_live_json"
	}
	work := 0
	return sameJSONValueVerdict(rv, lv, "", 0, allowUnorderedArrays, leafEval, &work)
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

func sameJSONValueVerdict(a, b any, key string, depth int, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator, work *int) (dynamicval.Verdict, string) {
	if depth > maxJSONParamDepth {
		return dynamicval.VerdictDifferent, "json_depth_limit"
	}
	*work++
	if *work > maxUnorderedJSONWork {
		return dynamicval.VerdictDifferent, "json_work_limit"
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
			v, r := sameJSONValueVerdict(valA, valB, k, depth+1, allowUnorderedArrays, leafEval, work)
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
			v, r := sameJSONValueVerdict(av[i], bv[i], key, depth+1, allowUnorderedArrays, leafEval, work)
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
		if !allowUnorderedArrays || len(av) <= 1 || len(av) > maxUnorderedJSONArrayLen {
			if orderedOK {
				return orderedOverall, orderedUnclear
			}
			return dynamicval.VerdictDifferent, "json_array_order_mismatch"
		}
		uv, ur := sameJSONArrayUnordered(av, bv, key, depth+1, leafEval, work)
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
// multisets (optionally allowing dynamicval leaves via bounded bipartite
// matching). Prefers all-VerdictAppMinted matchings over VerdictUnclear.
func sameJSONArrayUnordered(av, bv []any, key string, depth int, leafEval mysqlLeafEvaluator, work *int) (dynamicval.Verdict, string) {
	n := len(av)
	if n != len(bv) || n > maxUnorderedJSONArrayLen {
		return dynamicval.VerdictDifferent, "json_array_mismatch"
	}
	// Pure JSON fast path: sort canonical keys when leafEval is nil.
	if leafEval == nil {
		ka := make([]string, n)
		kb := make([]string, n)
		for i := 0; i < n; i++ {
			var okA, okB bool
			ka[i], okA = canonicalOrderFreeJSONKey(av[i], depth)
			kb[i], okB = canonicalOrderFreeJSONKey(bv[i], depth)
			if !okA || !okB {
				return dynamicval.VerdictDifferent, "json_canonical_failed"
			}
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

	// Build edge verdicts between av[i] and bv[j] within the work budget.
	edges := make([][]dynamicval.Verdict, n)
	reasons := make([][]string, n)
	for i := 0; i < n; i++ {
		edges[i] = make([]dynamicval.Verdict, n)
		reasons[i] = make([]string, n)
		for j := 0; j < n; j++ {
			v, r := sameJSONValueVerdict(av[i], bv[j], key, depth, true, leafEval, work)
			if *work > maxUnorderedJSONWork {
				return dynamicval.VerdictDifferent, "json_work_limit"
			}
			edges[i][j] = v
			reasons[i][j] = r
		}
	}

	// Pass 1: try perfect matching using VerdictAppMinted edges only.
	if hasPerfectBipartiteMatch(edges, false) {
		return dynamicval.VerdictAppMinted, ""
	}
	// Pass 2: allow VerdictUnclear edges as well.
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
		if len(x) > maxUnorderedJSONArrayLen {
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
		return leafEval(path, rs, ls)
	}
	return dynamicval.VerdictDifferent, "value_diff"
}

// allowsExcusedDriftVerdict reports whether every drifted field of mock (under
// strictGate.compare) is a value field excused by JSON equivalence (when
// allowJSON is true) or leafEval (three-way dynamicval.Verdict). Returns
// (fit, overallVerdict, unclearPath, unclearReason). Missing fields, extra
// fields, type changes, non-UTF-8 binary BLOB diffs (other than RFC 4122
// BINARY(16) UUIDs), or structural template changes are NEVER excused.
func (g *strictGate) allowsExcusedDriftVerdict(mock *models.Mock, verdicts *map[*models.Mock]gateVerdict, leftOut []string, allowJSON, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (bool, dynamicval.Verdict, string, string) {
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

	for path := range v.drift {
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
			// Go strings (such as BINARY(16) loaded from YAML / wire) are
			// never silently mangled by encoding/json UTF-8 replacement.
			if paramIdx >= 0 && recBundle != nil && g.live != nil {
				rp, rHas := lookupRawExecuteParam(recBundle, paramIdx)
				lp, lHas := lookupRawExecuteParam(g.live, paramIdx)
				if rHas && lHas {
					if rRawStr, rIsStr := rp.Value.(string); rIsStr {
						if lRawStr, lIsStr := lp.Value.(string); lIsStr {
							if !utf8.ValidString(rRawStr) || !utf8.ValidString(lRawStr) {
								fv, fr = evaluateBinaryBytesPair(path, []byte(rRawStr), []byte(lRawStr), false, false, leafEval)
								goto checkVerdict
							}
						}
					}
					if rRawBytes, rIsB := rp.Value.([]byte); rIsB {
						if lRawBytes, lIsB := lp.Value.([]byte); lIsB {
							fv, fr = evaluateBinaryBytesPair(path, rRawBytes, lRawBytes, allowJSON, allowUnorderedArrays, leafEval)
							goto checkVerdict
						}
					}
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

// mysqlCandidatesDifferOnlyInAppMinted reports whether recorded candidates a
// and b represent the same statement differing ONLY in fields excused as
// VerdictAppMinted (or JSON structural equivalence) under baseOpts. Used to
// distinguish genuine look-alike recordings in one test (e.g. 3 INSERTs each
// with a fresh UUID, served in recorded order) from ambiguous candidates that
// differ in real business fields (which must be refused).
func mysqlCandidatesDifferOnlyInAppMinted(g *strictGate, a, b *models.Mock, leftOut []string, baseOpts dynamicval.Options, names sqlFieldNames, attrNames []string) bool {
	if sameRecordedMySQLRequest(a, b) {
		return true
	}
	if a == nil || b == nil || len(a.Spec.MySQLRequests) != 1 || len(b.Spec.MySQLRequests) != 1 {
		return false
	}
	// Both a and b have already been verified against the live request with the
	// full IsKnownRecordedValue check. When checking whether two already-recorded
	// candidates differ ONLY in app-minted values, b's own recorded request
	// values are naturally present in IsKnownRecordedValue — clear that check
	// here while preserving IsKnownValue (answers/inbound) and WasAnsweredBefore.
	pairOpts := baseOpts
	pairOpts.IsKnownRecordedValue = nil
	pairGate := newStrictGate(g.engine, g.logger, g.requestType, &b.Spec.MySQLRequests[0].PacketBundle, g.liveParams, g.liveQuery, g.userBodyNoise)
	pairGate.queries = g.queries
	pairVerdicts := make(map[*models.Mock]gateVerdict, 1)
	eval := newMySQLDynamicValVerdictEvaluator(pairOpts, a, names, attrNames)
	fit, v, _, _ := pairGate.allowsExcusedDriftVerdict(a, &pairVerdicts, leftOut, true, true, eval)
	return fit && v == dynamicval.VerdictAppMinted
}

type mysqlExcusedPick struct {
	mock          *models.Mock
	verdict       dynamicval.Verdict
	lookAlike     bool
	unclearPath   string
	unclearReason string
}

// pickExcusedMySQLMock selects a candidate from cands (first testsOwn(m)==true,
// then the rest if none of the open test's own fit) across tiered precedence:
//   - Tier 2A: pure JSON key-order equivalence (strict array order) — unique
//     fit only (or identical recorded requests served in recorded order).
//   - Tier 2B: pure JSON equivalence with unordered arrays — unique fit only.
//   - Tier 3A (VerdictAppMinted): dynamicval + JSON — unique fit, OR multiple
//     look-alike recordings differing ONLY in app-minted values served in
//     recorded order. Multiple fits differing in business fields are REFUSED.
//   - Tier 3B (VerdictUnclear, only when 0 Tier 3A fits): unique distinct
//     recorded request ONLY (served with 1 per-set notice); >=2 distinct fits
//     are REFUSED.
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

	// Tier 2A & 2B: pure JSON equivalence (key-order, then unordered arrays).
	// Skip when COM_QUERY contains neither JSON container characters ('{' or '[')
	// nor query-attribute parameters (which may carry JSON payloads).
	mayHaveJSON := req.Header == nil || req.Header.Type != comQuery || strings.ContainsAny(sqlText, "{[")
	if !mayHaveJSON {
		if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil && len(qp.Parameters) > 0 {
			mayHaveJSON = true
		}
	}
	if mayHaveJSON {
		if unique, n := pickUniqueExcusedMock(ctx, cands, testsOwn, func(m *models.Mock) bool {
			fit, v, _, _ := gate.allowsExcusedDriftVerdict(m, verdicts, leftOut, true, false, nil)
			return fit && v == dynamicval.VerdictAppMinted
		}); n == 1 && unique != nil {
			return mysqlExcusedPick{mock: unique, verdict: dynamicval.VerdictAppMinted}
		} else if n > 1 {
			return mysqlExcusedPick{}
		}

		if unique, n := pickUniqueExcusedMock(ctx, cands, testsOwn, func(m *models.Mock) bool {
			fit, v, _, _ := gate.allowsExcusedDriftVerdict(m, verdicts, leftOut, true, true, nil)
			return fit && v == dynamicval.VerdictAppMinted
		}); n == 1 && unique != nil {
			return mysqlExcusedPick{mock: unique, verdict: dynamicval.VerdictAppMinted}
		} else if n > 1 {
			return mysqlExcusedPick{}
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
	fnames := extractSQLValueFieldNames(sqlText)
	attrNames := extractLiveAttrNames(req)

	limit := len(cands)
	if limit > maxUniqueFitCandidates {
		limit = maxUniqueFitCandidates
	}

	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		var appFits []*models.Mock
		type unclearFit struct {
			m      *models.Mock
			path   string
			reason string
		}
		var unclearFits []unclearFit

		seenPtr := make(map[*models.Mock]struct{}, limit)
		seenName := make(map[string]struct{}, limit)
		for i := 0; i < limit; i++ {
			if ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}, true
			}
			m := cands[i]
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
			eval := newMySQLDynamicValVerdictEvaluator(baseOpts, m, fnames, attrNames)
			fit, v, uPath, uReason := gate.allowsExcusedDriftVerdict(m, verdicts, leftOut, true, true, eval)
			if !fit {
				continue
			}
			switch v {
			case dynamicval.VerdictAppMinted:
				appFits = append(appFits, m)
			case dynamicval.VerdictUnclear:
				// A recording with regex/secret noise (m.Noise) must keep all
				// non-masked fields exact or proven VerdictAppMinted; never
				// excuse a non-masked diff on a masked recording via VerdictUnclear.
				if len(m.Noise) == 0 {
					unclearFits = append(unclearFits, unclearFit{m: m, path: uPath, reason: uReason})
				}
			}
		}

		// Tier 3A: VerdictAppMinted.
		if len(appFits) == 1 {
			return mysqlExcusedPick{mock: appFits[0], verdict: dynamicval.VerdictAppMinted}, true
		}
		if len(appFits) > 1 {
			first := appFits[0]
			allLookAlike := true
			anyDistinct := false
			for _, other := range appFits[1:] {
				if sameRecordedMySQLRequest(first, other) {
					continue
				}
				anyDistinct = true
				if !mysqlCandidatesDifferOnlyInAppMinted(gate, first, other, leftOut, baseOpts, fnames, attrNames) {
					allLookAlike = false
					break
				}
			}
			if allLookAlike {
				return mysqlExcusedPick{
					mock:      first,
					verdict:   dynamicval.VerdictAppMinted,
					lookAlike: anyDistinct,
				}, true
			}
			// Ambiguous across distinct business values: refuse (do not fall
			// through to unowned tier or VerdictUnclear).
			return mysqlExcusedPick{}, true
		}

		// Tier 3B: VerdictUnclear — serve ONLY if exactly ONE distinct
		// recorded request fits; refuse if >=2 distinct requests fit.
		if len(unclearFits) > 0 {
			first := unclearFits[0]
			for _, other := range unclearFits[1:] {
				if !sameRecordedMySQLRequest(first.m, other.m) {
					return mysqlExcusedPick{}, true
				}
			}
			return mysqlExcusedPick{
				mock:          first.m,
				verdict:       dynamicval.VerdictUnclear,
				unclearPath:   first.path,
				unclearReason: first.reason,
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
// bound parameter to match exactly or via dynamicval/JSON excusal.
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

	limit := len(cands)
	if limit > maxUniqueFitCandidates {
		limit = maxUniqueFitCandidates
	}

	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		var appFits []*models.Mock
		type unclearFit struct {
			m      *models.Mock
			path   string
			reason string
		}
		var unclearFits []unclearFit

		seenPtr := make(map[*models.Mock]struct{}, limit)
		seenName := make(map[string]struct{}, limit)
		for i := 0; i < limit; i++ {
			if ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}, true
			}
			m := cands[i]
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
			fit, pv, uPath, uReason := gate.allowsExcusedDriftVerdict(m, verdicts, nil, true, true, eval)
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
				appFits = append(appFits, m)
			case dynamicval.VerdictUnclear:
				if len(m.Noise) == 0 {
					unclearFits = append(unclearFits, unclearFit{m: m, path: uPath, reason: uReason})
				}
			}
		}

		if len(appFits) == 1 {
			return mysqlExcusedPick{mock: appFits[0], verdict: dynamicval.VerdictAppMinted}, true
		}
		if len(appFits) > 1 {
			first := appFits[0]
			allLookAlike := true
			anyDistinct := false
			for _, other := range appFits[1:] {
				if sameRecordedMySQLRequest(first, other) && gate.queries[first] == gate.queries[other] {
					continue
				}
				anyDistinct = true
				if !mysqlCandidatesDifferOnlyInAppMinted(gate, first, other, nil, baseOpts, fnames, attrNames) {
					allLookAlike = false
					break
				}
			}
			if allLookAlike {
				return mysqlExcusedPick{
					mock:      first,
					verdict:   dynamicval.VerdictAppMinted,
					lookAlike: anyDistinct,
				}, true
			}
			return mysqlExcusedPick{}, true
		}
		if len(unclearFits) > 0 {
			first := unclearFits[0]
			for _, other := range unclearFits[1:] {
				if !sameRecordedMySQLRequest(first.m, other.m) || gate.queries[first.m] != gate.queries[other.m] {
					return mysqlExcusedPick{}, true
				}
			}
			return mysqlExcusedPick{
				mock:          first.m,
				verdict:       dynamicval.VerdictUnclear,
				unclearPath:   first.path,
				unclearReason: first.reason,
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

// pickUniqueExcusedMock scans cands (first those where testsOwn(m) is true,
// then the rest if none of the open test's own recordings fit) and returns
// (match, count) where count==1 means a unique fit (or all fitting recordings
// represent the exact same recorded MySQL request, served in recorded order),
// count==0 means no fit, and count>=2 means ambiguous multi-fit across
// distinct recorded requests (match is nil, fail closed).
func pickUniqueExcusedMock(ctx context.Context, cands []*models.Mock, testsOwn func(*models.Mock) bool, fits func(*models.Mock) bool) (*models.Mock, int) {
	if len(cands) == 0 {
		return nil, 0
	}
	limit := len(cands)
	if limit > maxUniqueFitCandidates {
		limit = maxUniqueFitCandidates
	}
	checkTier := func(wantOwn bool) (*models.Mock, int) {
		var match *models.Mock
		count := 0
		seenPtr := make(map[*models.Mock]struct{}, limit)
		seenName := make(map[string]struct{}, limit)
		for i := 0; i < limit; i++ {
			if ctx != nil && ctx.Err() != nil {
				return nil, 0
			}
			m := cands[i]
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
			if !fits(m) {
				continue
			}
			if match == nil {
				match = m
				count = 1
				continue
			}
			if sameRecordedMySQLRequest(match, m) {
				continue
			}
			return nil, count + 1
		}
		return match, count
	}
	if m, n := checkTier(true); n > 0 {
		if n == 1 {
			return m, 1
		}
		return nil, n // ambiguous inside open test's own recordings
	}
	if testsOwn == nil {
		return nil, 0
	}
	if m, n := checkTier(false); n > 0 {
		if n == 1 {
			return m, 1
		}
		return nil, n
	}
	return nil, 0
}

func sameRecordedMySQLRequest(a, b *models.Mock) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || len(a.Spec.MySQLRequests) == 0 || len(b.Spec.MySQLRequests) == 0 {
		return false
	}
	ra, rb := a.Spec.MySQLRequests[0], b.Spec.MySQLRequests[0]
	if ra.Header == nil || rb.Header == nil || ra.Header.Type != rb.Header.Type {
		return false
	}
	if ra.Header.Type == comStmtExecute {
		eaPkt, aOK := ra.Message.(*mysql.StmtExecutePacket)
		ebPkt, bOK := rb.Message.(*mysql.StmtExecutePacket)
		if !aOK || !bOK || eaPkt == nil || ebPkt == nil {
			return false
		}
		if ra.StoredQuery() != rb.StoredQuery() {
			return false
		}
		// Compare normalized execute packet ignoring per-connection StatementID.
		ca, cb := *eaPkt, *ebPkt
		ca.StatementID = 0
		cb.StatementID = 0
		ba, ea := json.Marshal(ca)
		bb, eb := json.Marshal(cb)
		return ea == nil && eb == nil && bytes.Equal(ba, bb)
	}
	ba, ea := json.Marshal(ra.Message)
	bb, eb := json.Marshal(rb.Message)
	if ea != nil || eb != nil {
		return false
	}
	return bytes.Equal(ba, bb) && ra.StoredQuery() == rb.StoredQuery()
}
