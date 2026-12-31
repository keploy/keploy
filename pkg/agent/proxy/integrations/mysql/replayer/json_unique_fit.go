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
	"sync"
	"time"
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
	// maxUnorderedListLen bounds the remaining unmatched differing elements
	// entering bipartite matching after O(N) exact canonical-key stripping on
	// reordered JSON arrays and SQL IN (...) lists.
	maxUnorderedListLen = 4096
	// maxBipartitePairChecks covers 64 * 64 = 4,096 pairwise checks while
	// maxBipartiteDFSSteps separately caps Kuhn augmenting-path DFS work so
	// dense or adversarial graphs stay strictly bounded.
	maxBipartitePairChecks = 4096
	maxBipartiteDFSSteps   = 16384
)

type mysqlValueKind uint8

const (
	valKindNone mysqlValueKind = iota
	valKindPlain
	valKindBin
	valKindTS
	valKindQueryTemplate
	valKindRawQuery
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
	v, _ := sameJSONStringValueVerdict(context.Background(), recStr, liveStr, false, nil)
	return v == dynamicval.VerdictAppMinted
}

// sameJSONStringValueUnordered reports whether recStr and liveStr are both
// valid JSON objects or arrays that are structurally equal independent of
// object key order AND JSON array element order (preserving value types and
// exact numeric value).
func sameJSONStringValueUnordered(recStr, liveStr string) bool {
	v, _ := sameJSONStringValueVerdict(context.Background(), recStr, liveStr, true, nil)
	return v == dynamicval.VerdictAppMinted
}

type cachedJSONVal struct {
	parsed any
	ok     bool
}

type recJSONCacheKey struct {
	mock *models.Mock
	path string
}

const maxMySQLRecJSONCacheBytes = 4 << 20

type mysqlRecJSONCache struct {
	mu       sync.Mutex
	bytes    int
	bodyMaps map[*models.Mock]map[string]any
	jsonVals map[recJSONCacheKey]cachedJSONVal
}

func newMySQLRecJSONCache() *mysqlRecJSONCache {
	return &mysqlRecJSONCache{
		bodyMaps: make(map[*models.Mock]map[string]any, 64),
		jsonVals: make(map[recJSONCacheKey]cachedJSONVal, 64),
	}
}

func approxMySQLRecJSONEntryBytes(rawBytes int) int {
	est := rawBytes * 4
	if est < 256 {
		return 256
	}
	return est
}

func (c *mysqlRecJSONCache) getBodyMap(m *models.Mock) (map[string]any, bool) {
	c.mu.Lock()
	v, ok := c.bodyMaps[m]
	c.mu.Unlock()
	return v, ok
}

func (c *mysqlRecJSONCache) setBodyMap(m *models.Mock, v map[string]any, rawBytes int) {
	est := approxMySQLRecJSONEntryBytes(rawBytes)
	c.mu.Lock()
	if _, exists := c.bodyMaps[m]; !exists {
		if c.bytes+est > maxMySQLRecJSONCacheBytes {
			c.mu.Unlock()
			return
		}
		c.bytes += est
	}
	c.bodyMaps[m] = v
	c.mu.Unlock()
}

func (c *mysqlRecJSONCache) getJSON(k recJSONCacheKey) (cachedJSONVal, bool) {
	c.mu.Lock()
	v, ok := c.jsonVals[k]
	c.mu.Unlock()
	return v, ok
}

func (c *mysqlRecJSONCache) setJSON(k recJSONCacheKey, v cachedJSONVal, rawBytes int) {
	est := approxMySQLRecJSONEntryBytes(rawBytes)
	c.mu.Lock()
	if _, exists := c.jsonVals[k]; !exists {
		if c.bytes+est > maxMySQLRecJSONCacheBytes {
			c.mu.Unlock()
			return
		}
		c.bytes += est
	}
	c.jsonVals[k] = v
	c.mu.Unlock()
}

// sameJSONStringValueVerdict compares two JSON object/array strings
// structurally, optionally ignoring JSON array element order and optionally
// invoking leafEval("json:"+key, recVal, liveVal) on differing scalar leaves.
// Returns VerdictAppMinted on exact/app-minted equivalence, VerdictUnclear if
// at least one leaf was unclear (and none different), or VerdictDifferent.
func sameJSONStringValueVerdict(ctx context.Context, recStr, liveStr string, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	return sameJSONStringValueVerdictCached(ctx, recStr, liveStr, allowUnorderedArrays, leafEval, nil, nil)
}

func sameJSONStringValueVerdictCached(
	ctx context.Context,
	recStr, liveStr string,
	allowUnorderedArrays bool,
	leafEval mysqlLeafEvaluator,
	decodeRec func() (any, bool),
	decodeLive func() (any, bool),
) (dynamicval.Verdict, string) {
	if len(recStr) > maxJSONParamBytes || len(liveStr) > maxJSONParamBytes {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "json_over_limit"
		}
		return dynamicval.VerdictDifferent, "json_too_large"
	}
	if !isJSONContainerString(recStr) || !isJSONContainerString(liveStr) {
		return dynamicval.VerdictDifferent, "not_json_container"
	}
	var rv, lv any
	var ok bool
	if decodeRec != nil {
		rv, ok = decodeRec()
	} else {
		rv, ok = decodeStrictJSONContainer(recStr)
	}
	if !ok {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "invalid_recorded_json"
		}
		return dynamicval.VerdictDifferent, "invalid_recorded_json"
	}
	if decodeLive != nil {
		lv, ok = decodeLive()
	} else {
		lv, ok = decodeStrictJSONContainer(liveStr)
	}
	if !ok {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "invalid_live_json"
		}
		return dynamicval.VerdictDifferent, "invalid_live_json"
	}
	orderedNodes := 0
	return sameJSONValueVerdict(ctx, rv, lv, "", 0, allowUnorderedArrays, leafEval, &orderedNodes)
}

type mysqlStrictJSONCacheEntry struct {
	val any
	ok  bool
}

var (
	mysqlStrictJSONCacheMu sync.RWMutex
	mysqlStrictJSONCache   map[string]mysqlStrictJSONCacheEntry
)

const (
	mysqlStrictJSONCacheMaxEntries = 1024
	mysqlStrictJSONCacheMaxBytes   = 4096
)

func decodeStrictJSONContainer(s string) (any, bool) {
	if len(s) > 0 && len(s) <= mysqlStrictJSONCacheMaxBytes {
		mysqlStrictJSONCacheMu.RLock()
		if e, hit := mysqlStrictJSONCache[s]; hit {
			mysqlStrictJSONCacheMu.RUnlock()
			return e.val, e.ok
		}
		mysqlStrictJSONCacheMu.RUnlock()
	}
	v, ok := decodeStrictJSONContainerUncached(s)
	if len(s) > 0 && len(s) <= mysqlStrictJSONCacheMaxBytes {
		mysqlStrictJSONCacheMu.Lock()
		if mysqlStrictJSONCache == nil || len(mysqlStrictJSONCache) >= mysqlStrictJSONCacheMaxEntries {
			mysqlStrictJSONCache = make(map[string]mysqlStrictJSONCacheEntry, 128)
		}
		mysqlStrictJSONCache[s] = mysqlStrictJSONCacheEntry{val: v, ok: ok}
		mysqlStrictJSONCacheMu.Unlock()
	}
	return v, ok
}

func decodeStrictJSONContainerUncached(s string) (any, bool) {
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

func mysqlScalarLeafText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return string(x), true
	case bool:
		return strconv.FormatBool(x), true
	case nil:
		return "null", true
	default:
		return "", false
	}
}

func sameJSONValueVerdict(ctx context.Context, a, b any, key string, depth int, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator, orderedNodes *int) (dynamicval.Verdict, string) {
	if ctx != nil && ctx.Err() != nil {
		return dynamicval.VerdictDifferent, "canceled"
	}
	if depth > maxJSONParamDepth {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "json_depth_limit"
		}
		return dynamicval.VerdictDifferent, "json_depth_limit"
	}
	*orderedNodes++
	if *orderedNodes > maxJSONOrderedNodes {
		if leafEval != nil {
			return dynamicval.VerdictUnclear, "json_node_limit"
		}
		return dynamicval.VerdictDifferent, "json_node_limit"
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return dynamicval.VerdictDifferent, "json_object_mismatch"
		}
		overall := dynamicval.VerdictAppMinted
		unclearReason := ""
		var unmatchedA []string
		var nestedKeys []string
		pref := ""
		if key != "" {
			pref = key + "."
		}
		for k, valA := range av {
			valB, exists := bv[k]
			if !exists {
				if leafEval == nil {
					return dynamicval.VerdictDifferent, "json_missing_key"
				}
				unmatchedA = append(unmatchedA, k)
				continue
			}
			switch valA.(type) {
			case map[string]any, []any:
				nestedKeys = append(nestedKeys, k)
				continue
			}
			v, r := sameJSONValueVerdict(ctx, valA, valB, pref+k, depth+1, allowUnorderedArrays, leafEval, orderedNodes)
			if v == dynamicval.VerdictDifferent {
				return dynamicval.VerdictDifferent, r
			}
			if v == dynamicval.VerdictUnclear {
				if isMySQLStructuralUnclearReason(r) || r == dynamicval.ReasonAppStartCollidingValue {
					overall = dynamicval.VerdictUnclear
					unclearReason = r
				} else if overall != dynamicval.VerdictUnclear {
					overall = dynamicval.VerdictUnclear
					unclearReason = r
				}
			}
		}
		for _, k := range nestedKeys {
			v, r := sameJSONValueVerdict(ctx, av[k], bv[k], pref+k, depth+1, allowUnorderedArrays, leafEval, orderedNodes)
			if v == dynamicval.VerdictDifferent {
				return dynamicval.VerdictDifferent, r
			}
			if v == dynamicval.VerdictUnclear {
				if isMySQLStructuralUnclearReason(r) {
					overall = dynamicval.VerdictUnclear
					unclearReason = r
				} else if overall != dynamicval.VerdictUnclear {
					overall = dynamicval.VerdictUnclear
					unclearReason = r
				}
			}
		}
		if len(unmatchedA) > 0 {
			unmatchedB := make([]string, 0, len(unmatchedA))
			for k := range bv {
				if _, exists := av[k]; !exists {
					unmatchedB = append(unmatchedB, k)
				}
			}
			if len(unmatchedA) != len(unmatchedB) {
				return dynamicval.VerdictDifferent, "json_missing_key"
			}
			sort.Strings(unmatchedA)
			sort.Strings(unmatchedB)
			canceled := func() bool { return ctx != nil && ctx.Err() != nil }
			if len(unmatchedA) == 1 {
				// One unequal key left on each side: judge directly like a single value.
				kv, kr := leafEval("json_key:"+key, unmatchedA[0], unmatchedB[0])
				if kv == dynamicval.VerdictDifferent {
					return dynamicval.VerdictDifferent, "json_missing_key"
				}
				vv, vr := sameJSONValueVerdict(ctx, av[unmatchedA[0]], bv[unmatchedB[0]], "", depth+1, allowUnorderedArrays, leafEval, orderedNodes)
				if vv == dynamicval.VerdictDifferent {
					return dynamicval.VerdictDifferent, "json_missing_key"
				}
				if kv == dynamicval.VerdictUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(kr)) {
					overall = dynamicval.VerdictUnclear
					unclearReason = kr
				}
				if vv == dynamicval.VerdictUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(vr)) {
					overall = dynamicval.VerdictUnclear
					unclearReason = vr
				}
				return overall, unclearReason
			}
			if len(unmatchedA) > maxUnorderedListLen {
				return dynamicval.VerdictUnclear, "unordered_limit_exceeded"
			}
			outcomes, okMatch, limitHit := matchBipartiteOutcomesWithLimit(len(unmatchedA), len(unmatchedB), func(ri, lj int) mysqlBipartiteOutcome {
				wordVsID := dynamicval.IsPlainWordVsDynamicListPair(unmatchedA[ri], unmatchedB[lj])
				kv, kr := leafEval("json_key:"+key, unmatchedA[ri], unmatchedB[lj])
				if kv == dynamicval.VerdictDifferent {
					return mysqlBipartiteOutcome{matched: false}
				}
				vv, vr := sameJSONValueVerdict(ctx, av[unmatchedA[ri]], bv[unmatchedB[lj]], "", depth+1, allowUnorderedArrays, leafEval, orderedNodes)
				if vv == dynamicval.VerdictDifferent {
					return mysqlBipartiteOutcome{matched: false}
				}
				anyU := kv == dynamicval.VerdictUnclear || vv == dynamicval.VerdictUnclear
				ur := kr
				if isMySQLStructuralUnclearReason(vr) || ur == "" {
					ur = vr
				}
				return mysqlBipartiteOutcome{matched: true, anyUnclear: anyU, wordVsID: wordVsID, dynDiffs: 1, unclearReason: ur}
			}, canceled)
			if limitHit {
				return dynamicval.VerdictUnclear, "unordered_limit_exceeded"
			}
			if !okMatch {
				return dynamicval.VerdictDifferent, "json_missing_key"
			}
			for _, o := range outcomes {
				if o.anyUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(o.unclearReason)) {
					overall = dynamicval.VerdictUnclear
					unclearReason = o.unclearReason
				}
			}
		}
		return overall, unclearReason
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return dynamicval.VerdictDifferent, "json_array_len_mismatch"
		}
		// Fast path: in-order comparison first. When len(av)^2 exceeds the
		// bipartite pair budget (65+ elements), count positional mismatches so
		// an in-order array with a single proven different element (not a
		// reordered list) is refused before falling through to the unordered
		// >64 Unclear limit.
		orderedOverall := dynamicval.VerdictAppMinted
		orderedUnclear := ""
		orderedOK := true
		posDiffCount := 0
		checkAllPos := allowUnorderedArrays && (len(av) > maxUnorderedListLen || len(av)*len(av) > maxBipartitePairChecks)
		arrKey := key + "[]"
		for i := range av {
			v, r := sameJSONValueVerdict(ctx, av[i], bv[i], arrKey, depth+1, allowUnorderedArrays, leafEval, orderedNodes)
			if v == dynamicval.VerdictDifferent {
				orderedOK = false
				posDiffCount++
				if !checkAllPos || posDiffCount >= 2 {
					break
				}
				continue
			}
			if v == dynamicval.VerdictUnclear {
				if isMySQLStructuralUnclearReason(r) {
					orderedOverall = dynamicval.VerdictUnclear
					orderedUnclear = r
				} else if orderedOverall != dynamicval.VerdictUnclear {
					orderedOverall = dynamicval.VerdictUnclear
					orderedUnclear = r
				}
			}
		}
		if orderedOK && orderedOverall == dynamicval.VerdictAppMinted {
			return dynamicval.VerdictAppMinted, ""
		}
		if orderedOK && orderedOverall == dynamicval.VerdictUnclear && orderedUnclear == "measured runtime value" {
			if allowUnorderedArrays && len(av) > 1 {
				if uv, _ := sameJSONArrayUnordered(ctx, av, bv, arrKey, depth+1, nil, orderedNodes); uv == dynamicval.VerdictAppMinted {
					return dynamicval.VerdictAppMinted, ""
				}
			}
			return orderedOverall, orderedUnclear
		}
		if checkAllPos && posDiffCount == 1 && orderedUnclear != "json_node_limit" && orderedUnclear != "json_depth_limit" {
			return dynamicval.VerdictDifferent, "json_array_order_mismatch"
		}
		if !allowUnorderedArrays || len(av) <= 1 {
			if orderedOK {
				return orderedOverall, orderedUnclear
			}
			return dynamicval.VerdictDifferent, "json_array_order_mismatch"
		}
		uv, ur := sameJSONArrayUnordered(ctx, av, bv, arrKey, depth+1, leafEval, orderedNodes)
		if uv == dynamicval.VerdictAppMinted {
			return dynamicval.VerdictAppMinted, ""
		}
		if orderedOK {
			return orderedOverall, orderedUnclear
		}
		return uv, ur
	case json.Number:
		if bv, ok := b.(json.Number); ok {
			if sameJSONNumber(string(av), string(bv)) {
				return dynamicval.VerdictAppMinted, ""
			}
			if leafEval != nil {
				rs, ls := normalizeEpochNumberPair(string(av), string(bv))
				return leafEval("json:"+key, rs, ls)
			}
			return dynamicval.VerdictDifferent, "json_number_mismatch"
		}
		if lTxt, ok := mysqlScalarLeafText(b); ok && leafEval != nil && string(av) != lTxt {
			return leafEval("json:"+key, string(av), lTxt)
		}
		return dynamicval.VerdictDifferent, "json_type_mismatch"
	case string:
		if bv, ok := b.(string); ok {
			if av == bv {
				return dynamicval.VerdictAppMinted, ""
			}
			if leafEval != nil {
				return leafEval("json:"+key, av, bv)
			}
			return dynamicval.VerdictDifferent, "json_string_mismatch"
		}
		if lTxt, ok := mysqlScalarLeafText(b); ok && leafEval != nil && av != lTxt {
			return leafEval("json:"+key, av, lTxt)
		}
		return dynamicval.VerdictDifferent, "json_type_mismatch"
	case bool:
		if bv, ok := b.(bool); ok && av == bv {
			return dynamicval.VerdictAppMinted, ""
		}
		if lTxt, ok := mysqlScalarLeafText(b); ok && leafEval != nil {
			rTxt := strconv.FormatBool(av)
			if _, sameType := b.(bool); sameType || rTxt != lTxt {
				return leafEval("json:"+key, rTxt, lTxt)
			}
		}
		return dynamicval.VerdictDifferent, "json_bool_mismatch"
	case nil:
		if b == nil {
			return dynamicval.VerdictAppMinted, ""
		}
		if lTxt, ok := mysqlScalarLeafText(b); ok && leafEval != nil && lTxt != "null" {
			return leafEval("json:"+key, "null", lTxt)
		}
		return dynamicval.VerdictDifferent, "json_null_mismatch"
	default:
		return dynamicval.VerdictDifferent, "json_unknown_type"
	}
}

type mysqlBipartiteOutcome struct {
	matched       bool
	anyUnclear    bool
	wordVsID      bool
	dynDiffs      int
	unclearReason string
}

type mysqlBipartiteEdge struct {
	lIdx int
	out  mysqlBipartiteOutcome
}

// matchBipartiteOutcomes computes a complete 1-to-1 matching between nR
// recorded and nL live elements (nR == nL) by evaluating each (ri, lj) pair at
// most once, immediately refusing any partnerless element on either side, and
// running Kuhn augmenting-path DFS under two separate deterministic budgets
// (maxBipartitePairChecks=4,096 pair checks; maxBipartiteDFSSteps=16,384 search
// steps) and cancellation checks. Limit exhaustion is reported via limitHit so
// callers treat exhausted limits as VerdictUnclear rather than refusing.
func matchBipartiteOutcomes(
	nR, nL int,
	pairFn func(ri, lj int) mysqlBipartiteOutcome,
	canceled func() bool,
) ([]mysqlBipartiteOutcome, bool) {
	edges, ok, _ := matchBipartiteOutcomesWithLimit(nR, nL, pairFn, canceled)
	return edges, ok
}

func matchBipartiteOutcomesWithLimit(
	nR, nL int,
	pairFn func(ri, lj int) mysqlBipartiteOutcome,
	canceled func() bool,
) ([]mysqlBipartiteOutcome, bool, bool) {
	if nR != nL || nR <= 0 {
		return nil, false, false
	}
	adj := make([][]mysqlBipartiteEdge, nR)
	liveHasEdge := make([]bool, nL)
	pairChecks := 0
	for ri := 0; ri < nR; ri++ {
		if canceled != nil && canceled() {
			return nil, false, false
		}
		for lj := 0; lj < nL; lj++ {
			pairChecks++
			if canceled != nil && canceled() {
				return nil, false, false
			}
			if pairChecks > maxBipartitePairChecks {
				return nil, false, true
			}
			sub := pairFn(ri, lj)
			if !sub.matched {
				continue
			}
			adj[ri] = append(adj[ri], mysqlBipartiteEdge{lIdx: lj, out: sub})
			liveHasEdge[lj] = true
		}
		if len(adj[ri]) == 0 {
			return nil, false, false
		}
		// Prefer confirmed app-made edges ahead of unclear edges, then fewer diffs.
		for a := 1; a < len(adj[ri]); a++ {
			cur := adj[ri][a]
			b := a - 1
			for b >= 0 && mysqlBipartiteEdgeBetter(cur.out, adj[ri][b].out) {
				adj[ri][b+1] = adj[ri][b]
				b--
			}
			adj[ri][b+1] = cur
		}
	}
	for lj := 0; lj < nL; lj++ {
		if !liveHasEdge[lj] {
			return nil, false, false
		}
	}

	matchL := make([]int, nL)
	for lj := range matchL {
		matchL[lj] = -1
	}
	matchedR := make([]bool, nR)
	matchEdge := make([]mysqlBipartiteOutcome, nR)

	// Initial 1-pass greedy matching over free neighbors collapses all-alike
	// dense cohorts (K_{n,n}) to O(n) with zero DFS augmentations while
	// leaving any stranded items for bounded Kuhn augmenting-path DFS below.
	for ri := 0; ri < nR; ri++ {
		for _, e := range adj[ri] {
			if matchL[e.lIdx] < 0 {
				matchL[e.lIdx] = ri
				matchedR[ri] = true
				matchEdge[ri] = e.out
				break
			}
		}
	}

	visited := make([]int, nL)
	visitGen := 0
	dfsSteps := 0
	dfsLimitHit := false
	var dfs func(ri int) bool
	dfs = func(ri int) bool {
		if canceled != nil && canceled() {
			return false
		}
		for _, e := range adj[ri] {
			dfsSteps++
			if canceled != nil && canceled() {
				return false
			}
			if dfsSteps > maxBipartiteDFSSteps {
				dfsLimitHit = true
				return false
			}
			if visited[e.lIdx] == visitGen {
				continue
			}
			visited[e.lIdx] = visitGen
			if matchL[e.lIdx] < 0 || dfs(matchL[e.lIdx]) {
				matchL[e.lIdx] = ri
				matchEdge[ri] = e.out
				return true
			}
		}
		return false
	}

	for ri := 0; ri < nR; ri++ {
		if matchedR[ri] {
			continue
		}
		visitGen++
		if !dfs(ri) {
			return nil, false, dfsLimitHit
		}
	}
	return matchEdge, true, false
}

func mysqlBipartiteEdgeBetter(a, b mysqlBipartiteOutcome) bool {
	if a.wordVsID != b.wordVsID {
		return !a.wordVsID
	}
	if a.anyUnclear != b.anyUnclear {
		return !a.anyUnclear
	}
	return a.dynDiffs < b.dynDiffs
}

// sameJSONArrayUnordered checks whether two equal-length JSON arrays match as
// multisets. Exact elements are stripped first in O(N) via canonical keys with
// no length limit (matching SQL IN-list stripping) so large reordered arrays of
// plain values (e.g. 5,000 IDs) are served in O(N). Only the remaining
// differing elements enter the shared matchBipartiteOutcomes helper (bounded by
// maxUnorderedListLen, 4,096 pair checks / 16,384 DFS steps, immediate
// zero-partner refusal, and ctx cancellation).
func sameJSONArrayUnordered(ctx context.Context, av, bv []any, key string, depth int, leafEval mysqlLeafEvaluator, orderedNodes *int) (dynamicval.Verdict, string) {
	n := len(av)
	if n != len(bv) {
		return dynamicval.VerdictDifferent, "json_array_mismatch"
	}

	ka := make([]string, n)
	kb := make([]string, n)
	canonOK := true
	for i := 0; i < n; i++ {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return dynamicval.VerdictDifferent, "canceled"
		}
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
	if len(remA) > maxUnorderedListLen {
		return dynamicval.VerdictUnclear, "unordered_limit_exceeded"
	}

	if len(remA) == 1 {
		// One unequal element left on each side: judge directly like a single value
		// so dynamicval decides (never refused by an extra word-vs-id rule).
		pairNodes := 0
		v, r := sameJSONValueVerdict(ctx, remA[0], remB[0], key, depth, true, leafEval, &pairNodes)
		if v == dynamicval.VerdictDifferent {
			return dynamicval.VerdictDifferent, "json_array_multiset_mismatch"
		}
		return v, r
	}
	canceled := func() bool { return ctx != nil && ctx.Err() != nil }
	matchedEdges, ok, limitHit := matchBipartiteOutcomesWithLimit(len(remA), len(remB), func(ri, lj int) mysqlBipartiteOutcome {
		wordVsID := false
		if sa, okA := remA[ri].(string); okA {
			if sb, okB := remB[lj].(string); okB && dynamicval.IsPlainWordVsDynamicListPair(sa, sb) {
				wordVsID = true
			}
		}
		pairNodes := 0
		v, r := sameJSONValueVerdict(ctx, remA[ri], remB[lj], key, depth, true, leafEval, &pairNodes)
		if v == dynamicval.VerdictDifferent {
			return mysqlBipartiteOutcome{}
		}
		return mysqlBipartiteOutcome{
			matched:       true,
			anyUnclear:    v == dynamicval.VerdictUnclear,
			wordVsID:      wordVsID,
			dynDiffs:      1,
			unclearReason: r,
		}
	}, canceled)
	if limitHit {
		return dynamicval.VerdictUnclear, "unordered_limit_exceeded"
	}
	if !ok {
		return dynamicval.VerdictDifferent, "json_array_multiset_mismatch"
	}
	var firstReason string
	var anyUnclear bool
	for _, e := range matchedEdges {
		if e.anyUnclear {
			anyUnclear = true
			if isMySQLStructuralUnclearReason(e.unclearReason) {
				return dynamicval.VerdictUnclear, e.unclearReason
			}
			if firstReason == "" {
				firstReason = e.unclearReason
			}
		}
	}
	if anyUnclear {
		if firstReason != "" {
			return dynamicval.VerdictUnclear, firstReason
		}
		return dynamicval.VerdictUnclear, "json_array_unclear"
	}
	return dynamicval.VerdictAppMinted, ""
}

func canonicalJSONNumberKey(s string) (string, bool) {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		if i == 0 {
			return "N:0", true
		}
		return "N:" + strconv.FormatInt(i, 10), true
	}
	if u, err := strconv.ParseUint(s, 10, 64); err == nil {
		return "N:" + strconv.FormatUint(u, 10), true
	}
	if len(s) > 128 {
		return "N:" + s, true
	}
	if eIdx := strings.IndexAny(s, "eE"); eIdx >= 0 && eIdx+1 < len(s) {
		exp, err := strconv.Atoi(s[eIdx+1:])
		if err != nil || exp > 1024 || exp < -1024 {
			return "", false
		}
	}
	if r, ok := new(big.Rat).SetString(s); ok {
		return "N:" + r.RatString(), true
	}
	return "N:" + s, true
}

func canonicalOrderFreeJSONKey(v any, depth int) (string, bool) {
	nodes := 0
	return canonicalOrderFreeJSONKeyBounded(v, depth, &nodes)
}

func canonicalOrderFreeJSONKeyBounded(v any, depth int, nodes *int) (string, bool) {
	if depth > maxJSONParamDepth {
		return "", false
	}
	*nodes++
	if *nodes > maxJSONOrderedNodes {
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
		return canonicalJSONNumberKey(string(x))
	case []any:
		if len(x) > maxUnorderedListLen {
			return "", false
		}
		parts := make([]string, len(x))
		for i, elem := range x {
			k, ok := canonicalOrderFreeJSONKeyBounded(elem, depth+1, nodes)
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
			vk, ok := canonicalOrderFreeJSONKeyBounded(x[k], depth+1, nodes)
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
	if fullPath == "body.query" {
		return valKindRawQuery, -1, true
	}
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
// quotes and MySQL backslash escapes) from body.query.literals.* tokens so
// dynamicval classifies plain words and plain numbers accurately as
// VerdictDifferent rather than seeing SQL quotes as punctuation.
func unquoteSQLLiteral(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		inner := s[1 : len(s)-1]
		if !strings.ContainsAny(inner, "'\\") {
			return inner
		}
		var b strings.Builder
		b.Grow(len(inner))
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				switch inner[i+1] {
				case '\'', '\\', '"':
					b.WriteByte(inner[i+1])
					i++
					continue
				}
			}
			if inner[i] == '\'' && i+1 < len(inner) && inner[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			b.WriteByte(inner[i])
		}
		return b.String()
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
func evaluateBinaryBytesPair(ctx context.Context, path string, rb, lb []byte, allowJSON, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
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
	return evaluateUTF8StringPair(ctx, path, string(rb), string(lb), allowJSON, allowUnorderedArrays, leafEval)
}

// decodeStoredNonASCIIUTF8Base64 delegates to the shared dual-reading helper
// in dynamicval.
func decodeStoredNonASCIIUTF8Base64(s string) (string, bool) {
	return dynamicval.DecodeStoredNonASCIIUTF8Base64(s)
}

type mysqlWireStringPair struct {
	rawRec, rawLive string
	decRec, decLive string
	rDec, lDec      bool
}

func resolveMySQLWireStringPair(rec, live string) (pair mysqlWireStringPair, equal bool, oneSideOnly bool, bothDecoded bool) {
	sp, eq, one, both := dynamicval.ResolveWireBase64UTF8Pair(rec, live)
	return mysqlWireStringPair{
		rawRec:  sp.RawRec,
		rawLive: sp.RawLive,
		decRec:  sp.DecRec,
		decLive: sp.DecLive,
		rDec:    sp.RecDecoded,
		lDec:    sp.LiveDecoded,
	}, eq, one, both
}

func mysqlWireStringReadings(v any) []any {
	return dynamicval.WireBase64UTF8Readings(v)
}

func evaluateUTF8StringPair(ctx context.Context, path, rs, ls string, allowJSON, allowUnorderedArrays bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	return evaluateUTF8StringPairWithCache(ctx, path, rs, ls, allowJSON, allowUnorderedArrays, leafEval, nil, nil)
}

func evaluateUTF8StringPairWithCache(
	ctx context.Context,
	path, rs, ls string,
	allowJSON, allowUnorderedArrays bool,
	leafEval mysqlLeafEvaluator,
	decodeRec func(string) (any, bool),
	decodeLive func(string) (any, bool),
) (dynamicval.Verdict, string) {
	if rs == ls {
		return dynamicval.VerdictAppMinted, ""
	}
	// Check base64-encoded 16-byte RFC 4122 dynamic UUIDs FIRST (as MySQL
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
	// Dual-reading rule via shared dynamicval.ResolveWireBase64UTF8Pair /
	// EvaluateWireBase64UTF8Pair.
	pair, equal, _, _ := resolveMySQLWireStringPair(rs, ls)
	if equal {
		return dynamicval.VerdictAppMinted, ""
	}
	if allowJSON {
		rJSON := isJSONContainerString(pair.decRec)
		lJSON := isJSONContainerString(pair.decLive)
		if rJSON && lJSON {
			var getR, getL func() (any, bool)
			if decodeRec != nil && !pair.rDec {
				getR = func() (any, bool) { return decodeRec(pair.decRec) }
			}
			if decodeLive != nil && !pair.lDec {
				getL = func() (any, bool) { return decodeLive(pair.decLive) }
			}
			var rParsedOK, lParsedOK bool
			if getR != nil {
				_, rParsedOK = getR()
			} else {
				_, rParsedOK = decodeStrictJSONContainer(pair.decRec)
			}
			if getL != nil {
				_, lParsedOK = getL()
			} else {
				_, lParsedOK = decodeStrictJSONContainer(pair.decLive)
			}
			if rParsedOK && lParsedOK {
				return sameJSONStringValueVerdictCached(ctx, pair.decRec, pair.decLive, allowUnorderedArrays, leafEval, getR, getL)
			}
			if rParsedOK != lParsedOK {
				return dynamicval.VerdictDifferent, "json_vs_plain_text"
			}
		}
		if rJSON != lJSON {
			if rJSON {
				var ok bool
				if decodeRec != nil && !pair.rDec {
					_, ok = decodeRec(pair.decRec)
				} else {
					_, ok = decodeStrictJSONContainer(pair.decRec)
				}
				if ok {
					return dynamicval.VerdictDifferent, "json_vs_plain_text"
				}
			} else {
				var ok bool
				if decodeLive != nil && !pair.lDec {
					_, ok = decodeLive(pair.decLive)
				} else {
					_, ok = decodeStrictJSONContainer(pair.decLive)
				}
				if ok {
					return dynamicval.VerdictDifferent, "json_vs_plain_text"
				}
			}
		}
	}
	if leafEval == nil {
		return dynamicval.VerdictDifferent, "value_diff"
	}
	return leafEval(path, rs, ls)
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

// hasSQLValuesKeyword is a quick precheck for multi-row INSERT VALUES/VALUE
// statements so Tier 2B skips AST parsing on queries without row tuples.
func hasSQLValuesKeyword(sqlText string) bool {
	if len(sqlText) < 11 {
		return false
	}
	upper := strings.ToUpper(sqlText)
	if indexWholeSQLWord(upper, "INSERT") < 0 && indexWholeSQLWord(upper, "REPLACE") < 0 {
		return false
	}
	return indexWholeSQLWord(upper, "VALUES") >= 0 || indexWholeSQLWord(upper, "VALUE") >= 0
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
func evalInListElemPair(ctx context.Context, path string, rv, lv any, isLiteral bool, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	if rRaw, rBin := extractJSONValueBinaryBytes(rv); rBin {
		if lRaw, lBin := extractJSONValueBinaryBytes(lv); lBin {
			return evaluateBinaryBytesPair(ctx, path, rRaw, lRaw, false, false, leafEval)
		}
		return dynamicval.VerdictDifferent, "in_list_type_mismatch"
	}
	if rx, rStr := rv.(string); rStr {
		if lx, lStr := lv.(string); lStr {
			if isLiteral {
				rx = unquoteSQLLiteral(rx)
				lx = unquoteSQLLiteral(lx)
			}
			return evaluateUTF8StringPair(ctx, path, rx, lx, false, false, leafEval)
		}
	}
	if rx, rNum := rv.(json.Number); rNum {
		if lx, lNum := lv.(json.Number); lNum {
			rs, ls := normalizeEpochNumberPair(string(rx), string(lx))
			return leafEval(path, rs, ls)
		}
	}
	if rTxt, rOK := mysqlScalarLeafText(rv); rOK && leafEval != nil {
		if lTxt, lOK := mysqlScalarLeafText(lv); lOK {
			if isLiteral {
				if _, isStr := rv.(string); isStr {
					rTxt = unquoteSQLLiteral(rTxt)
				}
				if _, isStr := lv.(string); isStr {
					lTxt = unquoteSQLLiteral(lTxt)
				}
			}
			if rTxt != lTxt {
				return leafEval(path, rTxt, lTxt)
			}
		}
	}
	return dynamicval.VerdictDifferent, "in_list_type_mismatch"
}

// excusedInListDriftPaths returns the set of drift paths in vDrift that belong
// to a SQL IN / NOT IN tuple whose recorded and live elements match as a
// multiset (exact O(N) canonical-key stripping with no length cap, then shared
// matchBipartiteOutcomesWithLimit on ONLY the remaining unmatched tail when
// leafEval != nil). Any item with zero matching partners is refused
// immediately; exhausted work/size limits return VerdictUnclear unless a
// single positional mismatch is proven before the limit.
func excusedInListDriftPaths(ctx context.Context, vDrift map[string][]string, recMap, liveMap map[string]any, inGroups *sqlFieldNames, leafEval mysqlLeafEvaluator) (map[string]struct{}, dynamicval.Verdict, string, string) {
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

	canceled := func() bool { return ctx != nil && ctx.Err() != nil }

	checkGroups := func(groups [][]int, makePath func(int) string, isLiteral bool) {
		for _, grp := range groups {
			if canceled() {
				return
			}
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
				if j&0xff == 0 && canceled() {
					return
				}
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
			// O(N) exact canonical-key stripping first (no length cap; only
			// remaining unmatched differing elements enter bipartite matching).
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
			singleOrderedInDiff := func() bool {
				posDiffs := 0
				for i := range grp {
					if canceled() {
						return false
					}
					rk, ok1 := canonicalInListElemKey(recVals[i], isLiteral)
					lk, ok2 := canonicalInListElemKey(liveVals[i], isLiteral)
					if ok1 && ok2 && rk == lk {
						continue
					}
					p := makePath(grp[i])
					ev, er := evalInListElemPair(ctx, p, recVals[i], liveVals[i], isLiteral, leafEval)
					if ev == dynamicval.VerdictUnclear && (er == "json_node_limit" || er == "json_depth_limit") {
						return false
					}
					if ev == dynamicval.VerdictDifferent {
						posDiffs++
						if posDiffs >= 2 {
							return false
						}
					}
				}
				return posDiffs == 1
			}
			if len(remRec) > maxUnorderedListLen {
				if singleOrderedInDiff() {
					continue
				}
				markGroup(grp, makePath)
				overall = dynamicval.VerdictUnclear
				unclearPath = makePath(grp[remRec[0]])
				unclearReason = "unordered_limit_exceeded"
				continue
			}
			if len(remRec) == 1 {
				// One unequal item left on each side: judge directly like a single value.
				p := makePath(grp[remRec[0]])
				ev, er := evalInListElemPair(ctx, p, recVals[remRec[0]], liveVals[remLive[0]], isLiteral, leafEval)
				if ev == dynamicval.VerdictDifferent {
					continue
				}
				markGroup(grp, makePath)
				if ev == dynamicval.VerdictUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(er)) {
					overall = dynamicval.VerdictUnclear
					unclearPath = p
					unclearReason = er
					if unclearReason == "" {
						unclearReason = "in_list_unclear"
					}
				}
				continue
			}
			matchedEdges, ok, limitHit := matchBipartiteOutcomesWithLimit(len(remRec), len(remLive), func(ri, lj int) mysqlBipartiteOutcome {
				rv, lv := recVals[remRec[ri]], liveVals[remLive[lj]]
				wordVsID := false
				if rs, okR := rv.(string); okR {
					if ls, okL := lv.(string); okL {
						if isLiteral {
							rs = unquoteSQLLiteral(rs)
							ls = unquoteSQLLiteral(ls)
						}
						if dynamicval.IsPlainWordVsDynamicListPair(rs, ls) {
							wordVsID = true
						}
					}
				}
				p := makePath(grp[remRec[ri]])
				ev, er := evalInListElemPair(ctx, p, rv, lv, isLiteral, leafEval)
				if ev == dynamicval.VerdictDifferent {
					return mysqlBipartiteOutcome{}
				}
				return mysqlBipartiteOutcome{
					matched:       true,
					anyUnclear:    ev == dynamicval.VerdictUnclear,
					wordVsID:      wordVsID,
					dynDiffs:      1,
					unclearReason: er,
				}
			}, canceled)
			if limitHit {
				if singleOrderedInDiff() {
					continue
				}
				markGroup(grp, makePath)
				overall = dynamicval.VerdictUnclear
				unclearPath = makePath(grp[remRec[0]])
				unclearReason = "unordered_limit_exceeded"
				continue
			}
			if !ok {
				continue
			}
			markGroup(grp, makePath)
			for ri, e := range matchedEdges {
				if e.anyUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(e.unclearReason)) {
					overall = dynamicval.VerdictUnclear
					unclearPath = makePath(grp[remRec[ri]])
					unclearReason = e.unclearReason
					if unclearReason == "" {
						unclearReason = "in_list_unclear"
					}
					if isMySQLStructuralUnclearReason(unclearReason) {
						break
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
	// Multi-row INSERT VALUES row-order matching: match rows as an
	// unordered multiset via O(N) exact row stripping first, then bounded
	// bipartite matching on remaining rows (limits return Unclear).
	checkRowGroups := func(groups [][][]int, makePath func(int) string, isLiteral bool) {
		for _, rows := range groups {
			if canceled() {
				return
			}
			if len(rows) < 2 {
				continue
			}
			width := len(rows[0])
			if width == 0 {
				continue
			}
			hasDrift := false
			for _, row := range rows {
				for _, idx := range row {
					if _, ok := vDrift[makePath(idx)]; ok {
						hasDrift = true
						break
					}
				}
				if hasDrift {
					break
				}
			}
			if !hasDrift {
				continue
			}
			n := len(rows)
			recRows := make([][]any, n)
			liveRows := make([][]any, n)
			recKeys := make([]string, n)
			liveKeys := make([]string, n)
			valid := true
			for r := 0; r < n; r++ {
				if r&0xff == 0 && canceled() {
					return
				}
				if len(rows[r]) != width {
					valid = false
					break
				}
				recRows[r] = make([]any, width)
				liveRows[r] = make([]any, width)
				var rkBuf, lkBuf strings.Builder
				for c, idx := range rows[r] {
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
					recRows[r][c] = rv
					liveRows[r][c] = lv
					if c > 0 {
						rkBuf.WriteByte(0)
						lkBuf.WriteByte(0)
					}
					rkBuf.WriteString(rk)
					lkBuf.WriteString(lk)
				}
				if !valid {
					break
				}
				recKeys[r] = rkBuf.String()
				liveKeys[r] = lkBuf.String()
			}
			if !valid {
				continue
			}
			markAllRows := func() {
				for _, row := range rows {
					markGroup(row, makePath)
				}
			}
			liveBuckets := make(map[string][]int, n)
			for j, lk := range liveKeys {
				liveBuckets[lk] = append(liveBuckets[lk], j)
			}
			var remRec []int
			for i, rk := range recKeys {
				if idxs := liveBuckets[rk]; len(idxs) > 0 {
					liveBuckets[rk] = idxs[1:]
				} else {
					remRec = append(remRec, i)
				}
			}
			if len(remRec) == 0 {
				markAllRows()
				continue
			}
			if leafEval == nil {
				continue
			}
			evalRowPair := func(ri, lj int) (dynamicval.Verdict, string, int) {
				rowVerdict := dynamicval.VerdictAppMinted
				rowReason := ""
				diffs := 0
				for c := 0; c < width; c++ {
					rv, lv := recRows[ri][c], liveRows[lj][c]
					rk, ok1 := canonicalInListElemKey(rv, isLiteral)
					lk, ok2 := canonicalInListElemKey(lv, isLiteral)
					if ok1 && ok2 && rk == lk {
						continue
					}
					diffs++
					p := makePath(rows[ri][c])
					ev, er := evalInListElemPair(ctx, p, rv, lv, isLiteral, leafEval)
					if ev == dynamicval.VerdictDifferent {
						return dynamicval.VerdictDifferent, er, diffs
					}
					if ev == dynamicval.VerdictUnclear && (rowVerdict != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(er)) {
						rowVerdict = dynamicval.VerdictUnclear
						rowReason = er
					}
				}
				return rowVerdict, rowReason, diffs
			}
			// M3: compare row i against row i FIRST. If every row fits in
			// order, return that verdict directly without an unordered-limit
			// notice. Only rows that are Different in order enter unordered
			// pairing (up to 64 rows), so a >64-row batch with 2 changed
			// amounts is cleanly refused while 100 in-order rows with fresh
			// UUIDs stay VerdictAppMinted.
			const maxUnorderedRowPairLen = 64
			var diffOrder []int
			inOrderOverall := dynamicval.VerdictAppMinted
			inOrderUPath, inOrderUReason := "", ""
			for ri := range rows {
				if canceled() {
					break
				}
				rv, rr, diffs := evalRowPair(ri, ri)
				if diffs == 0 {
					continue
				}
				if rv == dynamicval.VerdictDifferent {
					diffOrder = append(diffOrder, ri)
					continue
				}
				if rv == dynamicval.VerdictUnclear && (inOrderOverall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(rr)) {
					inOrderOverall = dynamicval.VerdictUnclear
					inOrderUPath = makePath(rows[ri][0])
					inOrderUReason = rr
					if inOrderUReason == "" {
						inOrderUReason = "insert_rows_unclear"
					}
				}
			}
			if canceled() {
				continue
			}
			if len(diffOrder) == 0 {
				markAllRows()
				if inOrderOverall == dynamicval.VerdictUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(inOrderUReason)) {
					overall = dynamicval.VerdictUnclear
					unclearPath = inOrderUPath
					unclearReason = inOrderUReason
				}
				continue
			}
			if len(diffOrder) == 1 {
				// Exactly one row differs in order — cannot be explained by row swapping.
				continue
			}
			if len(diffOrder) > maxUnorderedRowPairLen {
				// Strip equal rows across positions first (e.g. >64 moved rows
				// where only <=64 rows actually differ, such as 98 equal moved
				// rows + 2 changed amounts -> refuse cleanly).
				if len(remRec) <= maxUnorderedRowPairLen {
					remLive := make([]int, 0, len(remRec))
					for _, idxs := range liveBuckets {
						remLive = append(remLive, idxs...)
					}
					if len(remLive) == len(remRec) {
						sort.Ints(remLive)
						matchedEdges, ok, limitHit := matchBipartiteOutcomesWithLimit(len(remRec), len(remLive), func(ri, lj int) mysqlBipartiteOutcome {
							rv, rr, diffs := evalRowPair(remRec[ri], remLive[lj])
							if rv == dynamicval.VerdictDifferent {
								return mysqlBipartiteOutcome{}
							}
							return mysqlBipartiteOutcome{
								matched:       true,
								anyUnclear:    rv == dynamicval.VerdictUnclear,
								dynDiffs:      diffs,
								unclearReason: rr,
							}
						}, canceled)
						if limitHit {
							markAllRows()
							overall = dynamicval.VerdictUnclear
							unclearPath = makePath(rows[remRec[0]][0])
							unclearReason = "unordered_limit_exceeded"
							continue
						}
						if !ok {
							continue
						}
						markAllRows()
						for ri, e := range matchedEdges {
							if e.anyUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(e.unclearReason)) {
								overall = dynamicval.VerdictUnclear
								unclearPath = makePath(rows[remRec[ri]][0])
								unclearReason = e.unclearReason
								if unclearReason == "" {
									unclearReason = "insert_rows_unclear"
								}
								if isMySQLStructuralUnclearReason(unclearReason) {
									break
								}
							}
						}
						continue
					}
				}
				markAllRows()
				overall = dynamicval.VerdictUnclear
				unclearPath = makePath(rows[diffOrder[0]][0])
				unclearReason = "unordered_limit_exceeded"
				continue
			}
			matchedEdges, ok, limitHit := matchBipartiteOutcomesWithLimit(len(diffOrder), len(diffOrder), func(ri, lj int) mysqlBipartiteOutcome {
				rv, rr, diffs := evalRowPair(diffOrder[ri], diffOrder[lj])
				if rv == dynamicval.VerdictDifferent {
					return mysqlBipartiteOutcome{}
				}
				return mysqlBipartiteOutcome{
					matched:       true,
					anyUnclear:    rv == dynamicval.VerdictUnclear,
					dynDiffs:      diffs,
					unclearReason: rr,
				}
			}, canceled)
			if limitHit {
				markAllRows()
				overall = dynamicval.VerdictUnclear
				unclearPath = makePath(rows[diffOrder[0]][0])
				unclearReason = "unordered_limit_exceeded"
				continue
			}
			if !ok {
				continue
			}
			markAllRows()
			if inOrderOverall == dynamicval.VerdictUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(inOrderUReason)) {
				overall = dynamicval.VerdictUnclear
				unclearPath = inOrderUPath
				unclearReason = inOrderUReason
			}
			for ri, e := range matchedEdges {
				if e.anyUnclear && (overall != dynamicval.VerdictUnclear || isMySQLStructuralUnclearReason(e.unclearReason)) {
					overall = dynamicval.VerdictUnclear
					unclearPath = makePath(rows[diffOrder[ri]][0])
					unclearReason = e.unclearReason
					if unclearReason == "" {
						unclearReason = "insert_rows_unclear"
					}
					if isMySQLStructuralUnclearReason(unclearReason) {
						break
					}
				}
			}
		}
	}
	if len(inGroups.paramRowGroups) > 0 {
		checkRowGroups(inGroups.paramRowGroups, func(i int) string {
			return "body.parameters." + strconv.Itoa(i) + ".value"
		}, false)
	}
	if len(inGroups.litRowGroups) > 0 {
		checkRowGroups(inGroups.litRowGroups, func(i int) string {
			return "body.query.literals." + strconv.Itoa(i)
		}, true)
	}
	return excused, overall, unclearPath, unclearReason
}

// allowsExcusedDriftVerdict reports whether every drifted field of mock (under
// strictGate.compare) is a value field excused by JSON equivalence (when
// allowJSON is true), SQL IN (...) list-order equivalence (when allowUnorderedArrays
// is true and inGroups != nil), or leafEval (three-way dynamicval.Verdict).
var mysqlExecParamPathTable = [16]string{
	"body.parameters.0.value",
	"body.parameters.1.value",
	"body.parameters.2.value",
	"body.parameters.3.value",
	"body.parameters.4.value",
	"body.parameters.5.value",
	"body.parameters.6.value",
	"body.parameters.7.value",
	"body.parameters.8.value",
	"body.parameters.9.value",
	"body.parameters.10.value",
	"body.parameters.11.value",
	"body.parameters.12.value",
	"body.parameters.13.value",
	"body.parameters.14.value",
	"body.parameters.15.value",
}

func mysqlExecParamPath(idx int) string {
	if idx >= 0 && idx < len(mysqlExecParamPathTable) {
		return mysqlExecParamPathTable[idx]
	}
	return "body.parameters." + strconv.Itoa(idx) + ".value"
}

// allowsExcusedExecDirectFastPath evaluates plain UTF-8 string COM_STMT_EXECUTE
// parameter diffs directly on the decoded *mysql.StmtExecutePacket without
// marshaling/unmarshaling JSON bodies or building intermediate map[string]any
// trees. Returns handled=false for any noise mark, IN/row group, query
// attribute, non-string/JSON/invalid-UTF-8 parameter, or metadata mismatch so
// the full JSON gate handles those cases identically.
func (g *strictGate) allowsExcusedExecDirectFastPath(
	ctx context.Context,
	mock *models.Mock,
	inGroups *sqlFieldNames,
	leafEval mysqlLeafEvaluator,
	tracker *mysqlUnclearTracker,
) (handled, fit bool, verdict dynamicval.Verdict, unclearPath, unclearReason string) {
	if g.live == nil || g.live.Header == nil || g.live.Header.Type != comStmtExecute || leafEval == nil {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	if mock == nil || len(mock.Spec.MySQLRequests) != 1 || mock.Spec.MySQLRequests[0].Header == nil || mock.Spec.MySQLRequests[0].Header.Type != comStmtExecute {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	if inGroups != nil && (len(inGroups.paramInGroups) > 0 || len(inGroups.paramRowGroups) > 0) {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	liveQ := g.live.StoredQuery()
	recQ := mock.Spec.MySQLRequests[0].StoredQuery()
	if liveQ == "" || liveQ != recQ {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	actExec, okA := g.live.Message.(*mysql.StmtExecutePacket)
	recExec, okR := mock.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	if !okA || !okR || actExec == nil || recExec == nil {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	if actExec.Status != recExec.Status || actExec.Flags != recExec.Flags ||
		actExec.IterationCount != recExec.IterationCount || actExec.ParameterCount != recExec.ParameterCount {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	n := len(actExec.Parameters)
	if n == 0 || n != len(recExec.Parameters) || n != actExec.ParameterCount {
		return false, false, dynamicval.VerdictDifferent, "", ""
	}
	// Pre-validate every parameter is a plain non-JSON UTF-8 string with matching
	// wire type and no query attributes before invoking leafEval.
	for k := 0; k < n; k++ {
		lp := &actExec.Parameters[k]
		rp := &recExec.Parameters[k]
		if lp.Name != "" || rp.Name != "" || lp.Type != rp.Type || lp.Unsigned != rp.Unsigned {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
		ls, lOK := lp.Value.(string)
		rs, rOK := rp.Value.(string)
		if !lOK || !rOK {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
		if ls == rs {
			continue
		}
		if !utf8.ValidString(ls) || !utf8.ValidString(rs) || isJSONContainerString(ls) || isJSONContainerString(rs) {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
		if _, ok := decodeStoredNonASCIIUTF8Base64(ls); ok {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
		if _, ok := decodeStoredNonASCIIUTF8Base64(rs); ok {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
		if _, ok := decodeBase64Exact16(ls); ok {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
		if _, ok := decodeBase64Exact16(rs); ok {
			return false, false, dynamicval.VerdictDifferent, "", ""
		}
	}
	overall := dynamicval.VerdictAppMinted
	uPath, uReason := "", ""
	for k := 0; k < n; k++ {
		if ctx != nil && ctx.Err() != nil {
			return true, false, dynamicval.VerdictDifferent, "", ""
		}
		ls := actExec.Parameters[k].Value.(string)
		rs := recExec.Parameters[k].Value.(string)
		if ls == rs {
			continue
		}
		path := mysqlExecParamPath(k)
		fv, fr := leafEval(path, rs, ls)
		if fv == dynamicval.VerdictDifferent {
			return true, false, dynamicval.VerdictDifferent, "", ""
		}
		if fr != "noise_mark" {
			if lctx := g.getLearnedMarkCtx(); lctx != nil {
				if lctx.blocksMarkedPath(mock, g.shapeNoise(), path) {
					return true, false, dynamicval.VerdictDifferent, "", ""
				}
				if fv == dynamicval.VerdictUnclear && lctx.blocksUnmarkedUnclearPath(mock, path, rs, ls) {
					return true, false, dynamicval.VerdictDifferent, "", ""
				}
			}
		}
		if fv == dynamicval.VerdictUnclear {
			if isMySQLStructuralUnclearReason(fr) {
				tracker.noteNonMeasured()
			}
			if fr != "noise_mark" && tracker != nil && isMySQLBodyPathNoisy(mock, g, path, rs, ls) {
				tracker.markedNoiseUnclear++
			}
			if overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				uPath = path
				uReason = fr
			}
		}
	}
	return true, true, overall, uPath, uReason
}

// explicitNoiseAllowsMock reports whether explicit ReqBodyNoise, user body
// noise, or sibling shape noise admits mock for the live command.
func (g *strictGate) explicitNoiseAllowsMock(mock *models.Mock) bool {
	if g == nil || mock == nil {
		return false
	}
	if len(mock.Spec.ReqBodyNoise) == 0 && len(g.userBodyNoise) == 0 && len(g.shapeNoise()) == 0 {
		return false
	}
	if g.live != nil && g.live.Header != nil && g.live.Header.Type == comQuery {
		return g.allowsLiterals(mock) && g.allows(mock)
	}
	return g.allowsDrift(mock)
}

func (g *strictGate) allowsExcusedDriftVerdict(ctx context.Context, mock *models.Mock, verdicts *map[*models.Mock]gateVerdict, leftOut []string, allowJSON, allowUnorderedArrays bool, inGroups *sqlFieldNames, leafEval mysqlLeafEvaluator, tracker *mysqlUnclearTracker) (bool, dynamicval.Verdict, string, string) {
	if !g.hasLiveBody() || mock == nil {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	// Ensure strict comparison ran so v.drift is populated.
	// Noise marks only determine whether a candidate may fit; ranking runs
	// as if no field were marked so every differing field is scored by
	// dynamicval and clock distance. Marks are consulted only to permit a
	// VerdictDifferent field to fit as VerdictUnclear.
	hasBodyNoiseMarks := leafEval != nil && (len(mock.Spec.ReqBodyNoise) > 0 || len(g.userBodyNoise) > 0 || len(g.shapeNoise()) > 0)
	if !hasBodyNoiseMarks && len(leftOut) == 0 && (g.engine == nil || !g.engine.StrictEnabled()) {
		if handled, fit, v, uPath, uReason := g.allowsExcusedExecDirectFastPath(ctx, mock, inGroups, leafEval, tracker); handled {
			return fit, v, uPath, uReason
		}
	}
	var drift map[string][]string
	if hasBodyNoiseMarks {
		structuralOnly := widenedBodyNoise(nil, executeNoiseParams(mock, g.live), leftOut)
		recorded, recordedOK := g.recordedJSONBody(mock)
		unmarkedMock := *mock
		unmarkedMock.Spec.ReqBodyNoise = nil
		unmarkedAllowed, unmarkedDrift := g.strictEngine().StrictRejectRecordedJSONBody(&unmarkedMock, recorded, recordedOK, g.bodyDocFor(mock), structuralOnly)
		if unmarkedAllowed {
			return true, dynamicval.VerdictAppMinted, "", ""
		}
		if len(unmarkedDrift) == 0 {
			return false, dynamicval.VerdictDifferent, "", ""
		}
		drift = unmarkedDrift
	} else {
		if g.compare(g.strictEngine(), verdicts, mock, leftOut...) {
			return true, dynamicval.VerdictAppMinted, "", ""
		}
		v, ok := (*verdicts)[mock]
		if !ok || len(v.drift) == 0 {
			return false, dynamicval.VerdictDifferent, "", ""
		}
		drift = v.drift
	}
	recMap, ok := g.recBodyMapFor(mock)
	if !ok {
		return false, dynamicval.VerdictDifferent, "", ""
	}
	liveMap, ok := g.liveBodyMapFor(mock)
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
		excusedIn, inVerdict, inUPath, inUReason = excusedInListDriftPaths(ctx, drift, recMap, liveMap, inGroups, leafEval)
		if inVerdict == dynamicval.VerdictUnclear {
			if isMySQLStructuralUnclearReason(inUReason) {
				tracker.noteNonMeasured()
			}
			overall = dynamicval.VerdictUnclear
			unclearPath = inUPath
			unclearReason = inUReason
		}
	}

	var evaluatedBinParents map[string]struct{}
	var deferredHeavy []string
	noiseChecked := false
	noiseAllowed := false
	gateNoiseAllowsMock := func() bool {
		if noiseChecked {
			return noiseAllowed
		}
		noiseChecked = true
		if leafEval == nil || mock == nil {
			return false
		}
		hasNoise := len(mock.Spec.ReqBodyNoise) > 0 || len(g.userBodyNoise) > 0 || len(g.shapeNoise()) > 0 || (g.engine != nil && g.engine.StrictEnabled())
		if !hasNoise {
			return false
		}
		if g.live != nil && g.live.Header != nil && g.live.Header.Type == comQuery {
			noiseAllowed = g.allowsLiterals(mock) && g.allows(mock)
		} else {
			noiseAllowed = g.allowsDrift(mock)
		}
		return noiseAllowed
	}

	gateNoiseAllowsPath := func(path string) bool {
		if gateNoiseAllowsMock() {
			return true
		}
		if leafEval == nil || mock == nil || path == "" {
			return false
		}
		// When a candidate combines an unmarked app-minted field (such as a
		// bare UUID) with a wildcard noise-marked field (such as a stamped
		// auto-learned plain word), gateNoiseAllowsMock() rejects the whole
		// body because the unmarked UUID is not in ReqBodyNoise. Permit this
		// specific path if user/mock/shape noise explicitly covers it as a
		// wildcard and learned-mark rules do not block it.
		if mysqlUserNoiseCoversKey(g.userBodyNoise, path) && !autoLearnPathHasRegexGuard(g.userBodyNoise, path) {
			return true
		}
		hasWildcardMark := func(nm map[string][]string) bool {
			if len(nm) == 0 {
				return false
			}
			for _, candKey := range []string{path, strings.TrimPrefix(path, "body.")} {
				if pats, ok := nm[candKey]; ok && len(pats) == 0 {
					return true
				}
			}
			return false
		}
		if !hasWildcardMark(mock.Spec.ReqBodyNoise) && !hasWildcardMark(g.shapeNoise()) {
			return false
		}
		if lctx := g.getLearnedMarkCtx(); lctx != nil && lctx.blocksMarkedPath(mock, g.shapeNoise(), path) {
			return false
		}
		return true
	}

	evalDriftPath := func(path string, deferHeavy bool) (bool, bool) {
		if ctx != nil && ctx.Err() != nil {
			return false, false
		}
		if _, inExcused := excusedIn[path]; inExcused {
			return true, false
		}
		// When a recorded []byte parameter round-trips through mockdb YAML,
		// yaml.v3 reloads it as []any of byte integers (marshaled as a JSON
		// array) while the live []byte marshals as {"$type":"bin","data":"..."}.
		// mocknoise reports drift on the parent ".value" and/or its envelope
		// sub-paths (".value.$type", ".value.data"). Collapse those sub-paths
		// onto their parent ".value" ONLY when one side is a real "$type":"bin"
		// envelope and BOTH sides decode as valid binary byte slices.
		if binParent, isBinSub := binaryYAMLParentPath(path, recMap, liveMap); isBinSub {
			if deferHeavy {
				return true, true
			}
			if evaluatedBinParents != nil {
				if _, done := evaluatedBinParents[binParent]; done {
					return true, false
				}
			} else {
				evaluatedBinParents = make(map[string]struct{}, 2)
			}
			evaluatedBinParents[binParent] = struct{}{}
			path = binParent
		}
		valKind, paramIdx, eligible := classifyExcusedValuePath(path, recMap, liveMap)
		if !eligible {
			return false, false
		}
		rv, rFound := lookupJSONBodyPath(recMap, path)
		lv, lFound := lookupJSONBodyPath(liveMap, path)
		if !rFound || !lFound {
			return false, false
		}
		// M2b: defer JSON and binary parameter evaluations until all cheap
		// plain scalar parameters have been checked so a differing plain
		// parameter drops the recording immediately without decoding JSON.
		if deferHeavy {
			if valKind == valKindBin {
				return true, true
			}
			if valKind == valKindPlain {
				if rs, rStr := rv.(string); rStr {
					if ls, lStr := lv.(string); lStr && (isJSONContainerString(rs) || isJSONContainerString(ls)) {
						return true, true
					}
				}
			}
		}

		var fv dynamicval.Verdict
		var fr string
		prevUnclear := 0
		if tracker != nil {
			prevUnclear = tracker.unclearLeaves
		}

		switch valKind {
		case valKindRawQuery:
			rSQL, rOK := rv.(string)
			lSQL, lOK := lv.(string)
			if !rOK || !lOK {
				return false, false
			}
			fv, fr = evaluateRawSQLQueryDrift(ctx, rSQL, lSQL, leafEval)
		case valKindBin:
			rB64, rOK := rv.(string)
			lB64, lOK := lv.(string)
			if !rOK || !lOK {
				return false, false
			}
			rb, rDec := decodeBase64Bounded(rB64)
			lb, lDec := decodeBase64Bounded(lB64)
			if !rDec || !lDec {
				if leafEval != nil {
					fv, fr = dynamicval.VerdictUnclear, "binary_over_limit"
					goto checkVerdict
				}
				return false, false
			}
			fv, fr = evaluateBinaryBytesPair(ctx, path, rb, lb, allowJSON, allowUnorderedArrays, leafEval)

		case valKindQueryTemplate:
			if leafEval == nil {
				return false, false
			}
			rTpl, rOK := rv.(string)
			lTpl, lOK := lv.(string)
			if !rOK || !lOK {
				return false, false
			}
			tablePairs, ok := extractSQLDifferingTablePairs(rTpl, lTpl)
			if ok && len(tablePairs) > 0 {
				fv = dynamicval.VerdictAppMinted
				for _, tp := range tablePairs {
					tv, tr := leafEval(path, tp[0], tp[1])
					if tv == dynamicval.VerdictDifferent {
						return false, false
					}
					if tv == dynamicval.VerdictUnclear && fv != dynamicval.VerdictUnclear {
						fv = dynamicval.VerdictUnclear
						fr = tr
					}
				}
				goto checkVerdict
			}
			// Walk Fix-along 1: unary leading minus on an inlined numeric literal
			// (e.g. VALUES (:kp_lit_1) vs VALUES (-:kp_lit_1)). Keep schema_noise
			// and redacted_places untouched, and evaluate the signed literal value
			// through dynamicval (or honor per-literal ReqBodyNoise/userBodyNoise).
			signedDiffs, sOK := extractSQLSignedLiteralDiffs(rTpl, lTpl)
			if !sOK || len(signedDiffs) == 0 {
				return false, false
			}
			fv = dynamicval.VerdictAppMinted
			for _, sd := range signedDiffs {
				litPath := "body.query.literals." + strconv.Itoa(sd.litIdx)
				rLitRaw, rHas := lookupJSONBodyPath(recMap, litPath)
				lLitRaw, lHas := lookupJSONBodyPath(liveMap, litPath)
				if !rHas || !lHas {
					return false, false
				}
				rTxt, rStrOK := mysqlScalarLeafText(rLitRaw)
				lTxt, lStrOK := mysqlScalarLeafText(lLitRaw)
				if !rStrOK || !lStrOK {
					return false, false
				}
				if sd.recNeg {
					rTxt = "-" + rTxt
				}
				if sd.liveNeg {
					lTxt = "-" + lTxt
				}
				tv, tr := leafEval(litPath, rTxt, lTxt)
				if tv == dynamicval.VerdictDifferent {
					if isMySQLBodyPathNoisy(mock, g, litPath, rTxt, lTxt) {
						tracker.noteNonMeasured()
						tv, tr = dynamicval.VerdictUnclear, "noise_mark"
					} else {
						return false, false
					}
				} else if tv == dynamicval.VerdictUnclear && tracker != nil && isMySQLBodyPathNoisy(mock, g, litPath, rTxt, lTxt) {
					tracker.markedNoiseUnclear++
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
				return false, false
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
							fv, fr = evaluateBinaryBytesPair(ctx, path, rRawBytes, lRawBytes, allowJSON, allowUnorderedArrays, leafEval)
							goto checkVerdict
						}
					}
					if rRawStr, rIsStr := rp.Value.(string); rIsStr {
						if lRawStr, lIsStr := lp.Value.(string); lIsStr {
							if !utf8.ValidString(rRawStr) || !utf8.ValidString(lRawStr) {
								fv, fr = evaluateBinaryBytesPair(ctx, path, []byte(rRawStr), []byte(lRawStr), false, false, leafEval)
								goto checkVerdict
							}
						}
					}
				}
			}

			if rRawBytes, rIsBin := extractJSONValueBinaryBytes(rv); rIsBin {
				if lRawBytes, lIsBin := extractJSONValueBinaryBytes(lv); lIsBin {
					fv, fr = evaluateBinaryBytesPair(ctx, path, rRawBytes, lRawBytes, allowJSON, allowUnorderedArrays, leafEval)
					goto checkVerdict
				}
			}
			if rs, rStr := rv.(string); rStr {
				if ls, lStr := lv.(string); lStr {
					if strings.HasPrefix(path, "body.query.literals.") {
						rs = unquoteSQLLiteral(rs)
						ls = unquoteSQLLiteral(ls)
					}
					jsonLeafEval := leafEval
					if leafEval != nil && hasBodyNoiseMarks {
						jsonLeafEval = func(fp, rLeaf, lLeaf string) (dynamicval.Verdict, string) {
							v, r := leafEval(fp, rLeaf, lLeaf)
							if rel, ok := strings.CutPrefix(fp, "json:"); ok && rel != "" {
								lp := path + "." + rel
								noisy := isMySQLBodyPathNoisy(mock, g, lp, rLeaf, lLeaf)
								if v == dynamicval.VerdictDifferent && noisy {
									if lctx := g.getLearnedMarkCtx(); lctx == nil || !lctx.blocksMarkedPath(mock, g.shapeNoise(), lp) {
										tracker.noteNonMeasured()
										return dynamicval.VerdictUnclear, "noise_mark"
									}
								} else if v == dynamicval.VerdictUnclear && !noisy && mysqlJSONSubpathHasIdentity("", rel) {
									return dynamicval.VerdictDifferent, "json_identity_leaf"
								}
							}
							return v, r
						}
					}
					fv, fr = evaluateUTF8StringPairWithCache(
						ctx, path, rs, ls, allowJSON, allowUnorderedArrays, jsonLeafEval,
						func(raw string) (any, bool) { return g.cachedRecJSON(mock, path, raw) },
						func(raw string) (any, bool) { return g.cachedLiveJSON(path, raw) },
					)
					goto checkVerdict
				}
			}
			if rn, rNum := rv.(json.Number); rNum {
				if ln, lNum := lv.(json.Number); lNum {
					if leafEval == nil {
						return false, false
					}
					// Supports integers AND decimal/float epoch ms (normalizing
					// scientific notation from encoding/json float64 marshaling
					// when both sides are valid 10-digit or 13-digit epoch values).
					rs, ls := normalizeEpochNumberPair(string(rn), string(ln))
					fv, fr = leafEval(path, rs, ls)
					goto checkVerdict
				}
			}
			if rTxt, rOK := mysqlScalarLeafText(rv); rOK && leafEval != nil {
				if lTxt, lOK := mysqlScalarLeafText(lv); lOK {
					if strings.HasPrefix(path, "body.query.literals.") {
						if _, isStr := rv.(string); isStr {
							rTxt = unquoteSQLLiteral(rTxt)
						}
						if _, isStr := lv.(string); isStr {
							lTxt = unquoteSQLLiteral(lTxt)
						}
					}
					if rTxt != lTxt {
						fv, fr = leafEval(path, rTxt, lTxt)
						goto checkVerdict
					}
				}
			}
			if gateNoiseAllowsMock() {
				tracker.noteNonMeasured()
				fv, fr = dynamicval.VerdictUnclear, "noise_mark"
				goto checkVerdict
			}
			return false, false
		default:
			if gateNoiseAllowsMock() {
				tracker.noteNonMeasured()
				fv, fr = dynamicval.VerdictUnclear, "noise_mark"
				goto checkVerdict
			}
			return false, false
		}

	checkVerdict:
		if fv == dynamicval.VerdictDifferent {
			if gateNoiseAllowsPath(path) {
				tracker.noteNonMeasured()
				fv, fr = dynamicval.VerdictUnclear, "noise_mark"
			} else {
				return false, false
			}
		}
		if fr != "noise_mark" {
			if lctx := g.getLearnedMarkCtx(); lctx != nil {
				if lctx.blocksMarkedPath(mock, g.shapeNoise(), path) {
					return false, false
				}
				if fv == dynamicval.VerdictUnclear {
					if rTxt, rOK := mysqlScalarLeafText(rv); rOK {
						if lTxt, lOK := mysqlScalarLeafText(lv); lOK {
							if strings.HasPrefix(path, "body.query.literals.") {
								if _, isStr := rv.(string); isStr {
									rTxt = unquoteSQLLiteral(rTxt)
								}
								if _, isStr := lv.(string); isStr {
									lTxt = unquoteSQLLiteral(lTxt)
								}
							}
							if lctx.blocksUnmarkedUnclearPath(mock, path, rTxt, lTxt) {
								return false, false
							}
						}
					}
				}
			}
		}
		if fv == dynamicval.VerdictUnclear {
			if isMySQLStructuralUnclearReason(fr) {
				tracker.noteNonMeasured()
			}
			if fr != "noise_mark" && tracker != nil && tracker.unclearLeaves > prevUnclear {
				rStr, _ := rv.(string)
				lStr, _ := lv.(string)
				if isMySQLBodyPathNoisy(mock, g, path, rStr, lStr) {
					tracker.markedNoiseUnclear++
				}
			}
			if overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				unclearPath = path
				unclearReason = fr
			}
		}
		return true, false
	}

	deferHeavy := len(drift) > 1
	for path := range drift {
		ok, deferred := evalDriftPath(path, deferHeavy)
		if !ok {
			return false, dynamicval.VerdictDifferent, "", ""
		}
		if deferred {
			deferredHeavy = append(deferredHeavy, path)
		}
	}
	for _, path := range deferredHeavy {
		ok, _ := evalDriftPath(path, false)
		if !ok {
			return false, dynamicval.VerdictDifferent, "", ""
		}
	}
	return true, overall, unclearPath, unclearReason
}

type mysqlExcusedPick struct {
	mock          *models.Mock
	verdict       dynamicval.Verdict
	lookAlike     bool
	masked        bool
	measuredOnly  bool
	unclearPath   string
	unclearReason string
	clockZonePin  *dynamicval.ClockZonePin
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

// pickExcusedMySQLMockWithOpts selects the earliest unused fitting candidate
// from cands (first testsOwn(m)==true, then the rest if none of the open
// test's own fit) in recorded order across tiered precedence:
//   - Tier 2A: pure JSON key-order equivalence (strict array order).
//   - Tier 2B: pure JSON unordered-array, SQL IN (...) list-order, and
//     multi-row INSERT VALUES row-order equivalence (1 per-set notice).
//   - Tier 3A (VerdictAppMinted): dynamicval + JSON + IN-list + INSERT rows.
//   - Tier 3B (VerdictUnclear, only when 0 Tier 3A fits): first unused fitting
//     recording in recorded order with 1 per-set notice; distinct business
//     fields (VerdictDifferent) are always refused.
//
// When appMadeOrOrderOnly is true (a repeated equal write checking for an
// unused own recording before refusing), only testsOwn(m) candidates differing
// solely by order (Tier 2A/2B) or VerdictAppMinted (Tier 3A) may answer, with
// one per-set notice; VerdictUnclear and non-own recordings are never served.
func pickExcusedMySQLMockWithOpts(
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
	appMadeOrOrderOnly bool,
	probed bool,
) mysqlExcusedPick {
	if len(cands) == 0 || gate == nil {
		return mysqlExcusedPick{}
	}
	if appMadeOrOrderOnly && testsOwn != nil {
		ownOnly := make([]*models.Mock, 0, len(cands))
		for _, m := range cands {
			if m != nil && testsOwn(m) {
				ownOnly = append(ownOnly, m)
			}
		}
		if len(ownOnly) == 0 {
			return mysqlExcusedPick{}
		}
		cands = ownOnly
	}

	// Tier 2A & 2B: pure JSON equivalence (key-order, then unordered arrays)
	// and SQL IN (...) list-order equivalence (learn round only; normal replay
	// does one single pass in recorded order below).
	var fnames sqlFieldNames
	fnamesParsed := false
	getFNames := func() sqlFieldNames {
		if !fnamesParsed {
			fnames = extractSQLValueFieldNames(sqlText)
			fnamesParsed = true
		}
		return fnames
	}
	queryOrPrepareSQL := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		for i := range m.Spec.MySQLRequests {
			switch pkt := m.Spec.MySQLRequests[i].Message.(type) {
			case *mysql.QueryPacket:
				if pkt != nil && pkt.Query != "" {
					return pkt.Query
				}
			case *mysql.StmtPreparePacket:
				if pkt != nil && pkt.Query != "" {
					return pkt.Query
				}
			}
		}
		return ""
	}
	isComQuery := req.Header != nil && req.Header.Type == comQuery
	isComQueryOrPrepare := req.Header != nil && (req.Header.Type == comQuery || req.Header.Type == comStmtPrepare)
	rejectEmptyMaskedQuery := func(m *models.Mock) bool {
		if !isComQuery || m == nil || len(m.Noise) == 0 {
			return false
		}
		recSQL := queryOrPrepareSQL(m)
		return recSQL != "" && queryHasEmptyMaskedLiteral(sqlStatementIdentity(recSQL), sqlText, m.Noise)
	}
	// During an active learn round only pure JSON / IN-list / INSERT row-order
	// equivalence runs (Tier 2A/2B, no dynamicval). During normal replay we
	// NEVER run two full passes over all candidates first: evalTier evaluates
	// each candidate in recorded order in a single pass and stops at the first
	// fit.
	learnRound := isMySQLLearnRound(ctx)
	if !learnRound && integrations.MockReplaySession(mockDb) {
		return mysqlExcusedPick{}
	}
	if learnRound {
		mayHaveJSON := mysqlRequestMayHaveJSON(req, sqlText)
		mayHaveInList := hasSQLInKeyword(sqlText)
		mayHaveRowGroups := hasSQLValuesKeyword(sqlText)
		if mayHaveJSON {
			isLearnWrite := sqlText != "" && !sqlIsReadOnly(sqlText)
			if first, _ := pickFirstOrderedExcusedMock(ctx, cands, testsOwn, false, func(m *models.Mock) bool {
				if rejectEmptyMaskedQuery(m) {
					return false
				}
				if isLearnWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
					return false
				}
				fit, v, _, _ := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, leftOut, true, false, nil, nil, nil)
				return fit && v == dynamicval.VerdictAppMinted
			}); first != nil {
				if appMadeOrOrderOnly && !probed {
					noticeMySQLDynamicLookAlikeOnce(logger, mockDb, sqlLogShape(sqlText))
				}
				return mysqlExcusedPick{mock: first, verdict: dynamicval.VerdictAppMinted, lookAlike: appMadeOrOrderOnly}
			}
		}
		if mayHaveJSON || mayHaveInList || mayHaveRowGroups {
			var inPtr *sqlFieldNames
			if mayHaveInList || mayHaveRowGroups {
				fn := getFNames()
				if len(fn.paramInGroups) > 0 || len(fn.litInGroups) > 0 || len(fn.paramRowGroups) > 0 || len(fn.litRowGroups) > 0 {
					inPtr = &fn
				}
			}
			if mayHaveJSON || inPtr != nil {
				isLearnWrite := sqlText != "" && !sqlIsReadOnly(sqlText)
				if first, lookAlike := pickFirstOrderedExcusedMock(ctx, cands, testsOwn, true, func(m *models.Mock) bool {
					if rejectEmptyMaskedQuery(m) {
						return false
					}
					if isLearnWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
						return false
					}
					fit, v, _, _ := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, leftOut, mayHaveJSON, true, inPtr, nil, nil)
					return fit && v == dynamicval.VerdictAppMinted
				}); first != nil {
					if (lookAlike || appMadeOrOrderOnly) && !probed {
						noticeMySQLDynamicLookAlikeOnce(logger, mockDb, sqlLogShape(sqlText))
					}
					return mysqlExcusedPick{mock: first, verdict: dynamicval.VerdictAppMinted, lookAlike: lookAlike || appMadeOrOrderOnly}
				}
			}
		}
		return mysqlExcusedPick{}
	}

	// Fast plain-integer reject before building the set-wide origin index:
	// when every candidate differs from a live COM_QUERY or COM_STMT_EXECUTE
	// solely in plain non-date integers outside calendar-unit, measured,
	// INTERVAL, or RAND() slots (with no noise marks, observed-changing
	// provider, or unread/inbound-bound origin), ask the shared dynamicval
	// judge per pair (without building the set-wide origin index) and fast-
	// reject only when dynamicval returns VerdictDifferent. Inside a test,
	// restrict strictly to single-slot named-column queries so IN-lists,
	// tuple swaps, and multi-slot JSON/seed expressions always run full
	// Tier 2/3 evaluation.
	isOutsideView := integrations.IsOutsideTest(mockDb)
	if req.Header != nil && (req.Header.Type == comQuery || req.Header.Type == comStmtExecute) &&
		!integrations.MockReplaySession(mockDb) &&
		(!isOutsideView || (appMadeOrOrderOnly && sqlIsReadOnly(sqlText))) {
		if _, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider); !hasOCP {
			inbound, unread := integrations.InboundOriginOf(mockDb)
			lowSQL := strings.ToLower(sqlText)
			inTestUnsafeSQL := !isOutsideView && (strings.Contains(lowSQL, "interval") || strings.Contains(lowSQL, "rand(") || strings.Contains(lowSQL, "json_"))
			if (isOutsideView || !unread) && !inTestUnsafeSQL {
				judgeNow := integrations.AppClockNow(mockDb, time.Now())
				canReject := false
				if req.Header.Type == comQuery {
					if ls := extractQueryShape(sqlText); ls != nil && ls.ok && len(ls.literals) > 0 && (isOutsideView || len(ls.literals) == 1) {
						fn := getFNames()
						allPlainIntOnly := true
						if !isOutsideView && (len(fn.litCols) == 0 || fn.litCols[0] == "" || (len(fn.litWriteCol) > 0 && fn.litWriteCol[0])) {
							allPlainIntOnly = false
						}
						for _, m := range cands {
							if !allPlainIntOnly {
								break
							}
							if m == nil || len(m.Spec.MySQLRequests) == 0 {
								continue
							}
							if mysqlMockHasRequestMaskOrNoise(m) {
								allPlainIntOnly = false
								break
							}
							recSQL := queryMockSQL(m)
							rs := extractQueryShape(recSQL)
							if rs == nil || !rs.ok || rs.template != ls.template || len(rs.literals) != len(ls.literals) {
								allPlainIntOnly = false
								break
							}
							sawDiff := false
							for k := range ls.literals {
								lv := unquoteSQLLiteral(ls.literals[k])
								rv := unquoteSQLLiteral(rs.literals[k])
								if lv == rv {
									continue
								}
								sawDiff = true
								if !isMySQLPlainNonDateInt(rv) || !isMySQLPlainNonDateInt(lv) {
									allPlainIntOnly = false
									break
								}
								if !isOutsideView && inbound != nil && (inbound.FromOutside(lv) || len(inbound.LookupInboundRecHashes(lv)) > 0) {
									allPlainIntOnly = false
									break
								}
								if !isOutsideView && k < len(fn.litCols) && (dynamicval.IsMeasuredEqualValue(fn.litCols[k], lv) || dynamicval.IsMeasuredEqualValue(fn.litCols[k], rv)) {
									allPlainIntOnly = false
									break
								}
								if mysqlPlainIntSlotMayBeCalendarUnit(sqlText, false, k, rv, lv) {
									allPlainIntOnly = false
									break
								}
								if !isOutsideView {
									colName := ""
									if k < len(fn.litCols) {
										colName = fn.litCols[k]
									}
									jOpts := dynamicval.Options{
										RecordedAt: m.Spec.ReqTimestampMock,
										Now:        judgeNow,
										FieldName:  colName,
									}
									if v, _, _ := dynamicval.MatchFieldValueVerdict(colName, rv, lv, jOpts); v != dynamicval.VerdictDifferent {
										allPlainIntOnly = false
										break
									}
								}
							}
							if !allPlainIntOnly || !sawDiff {
								allPlainIntOnly = false
								break
							}
						}
						canReject = allPlainIntOnly
					}
				} else if ae, ok := req.Message.(*mysql.StmtExecutePacket); ok && ae != nil {
					lps := executeOwnParameters(ae, -1)
					liveNorm := sqlStatementIdentity(sqlText)
					if len(lps) == 1 && liveNorm != "" {
						fn := getFNames()
						allPlainIntOnly := true
						if !isOutsideView && (len(fn.paramCols) == 0 || fn.paramCols[0] == "" || (len(fn.paramWriteCol) > 0 && fn.paramWriteCol[0])) {
							allPlainIntOnly = false
						}
						for _, m := range cands {
							if !allPlainIntOnly {
								break
							}
							if m == nil || len(m.Spec.MySQLRequests) == 0 {
								continue
							}
							if mysqlMockHasRequestMaskOrNoise(m) {
								allPlainIntOnly = false
								break
							}
							var expExec *mysql.StmtExecutePacket
							recSQL := ""
							for j := range m.Spec.MySQLRequests {
								if ep, ok2 := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok2 && ep != nil {
									expExec = ep
									recSQL = m.Spec.MySQLRequests[j].StoredQuery()
									break
								}
							}
							if expExec == nil || recSQL == "" || !strings.EqualFold(sqlStatementIdentity(recSQL), liveNorm) || len(expExec.Parameters) != len(lps) {
								allPlainIntOnly = false
								break
							}
							sawDiff := false
							for k := range lps {
								lv, lOK := rawMySQLParamScalarText(lps[k].Value)
								rv, rOK := rawMySQLParamScalarText(expExec.Parameters[k].Value)
								if !lOK || !rOK {
									allPlainIntOnly = false
									break
								}
								if lv == rv {
									continue
								}
								sawDiff = true
								if !isMySQLPlainNonDateInt(rv) || !isMySQLPlainNonDateInt(lv) {
									allPlainIntOnly = false
									break
								}
								if !isOutsideView && inbound != nil && (inbound.FromOutside(lv) || len(inbound.LookupInboundRecHashes(lv)) > 0) {
									allPlainIntOnly = false
									break
								}
								if !isOutsideView && k < len(fn.paramCols) && (dynamicval.IsMeasuredEqualValue(fn.paramCols[k], lv) || dynamicval.IsMeasuredEqualValue(fn.paramCols[k], rv)) {
									allPlainIntOnly = false
									break
								}
								if mysqlPlainIntSlotMayBeCalendarUnit(liveNorm, true, k, rv, lv) {
									allPlainIntOnly = false
									break
								}
								if !isOutsideView {
									colName := ""
									if k < len(fn.paramCols) {
										colName = fn.paramCols[k]
									}
									jOpts := dynamicval.Options{
										RecordedAt: m.Spec.ReqTimestampMock,
										Now:        judgeNow,
										FieldName:  colName,
									}
									if v, _, _ := dynamicval.MatchFieldValueVerdict(colName, rv, lv, jOpts); v != dynamicval.VerdictDifferent {
										allPlainIntOnly = false
										break
									}
								}
							}
							if !allPlainIntOnly || !sawDiff {
								allPlainIntOnly = false
								break
							}
						}
						canReject = allPlainIntOnly
					}
				}
				if canReject {
					return mysqlExcusedPick{}
				}
			}
		}
	}

	// Tier 3 (dynamicval three-way Verdict): build baseOpts ONCE per call on
	// the held store so Now and origin index are pinned across all candidates.
	var baseOpts dynamicval.Options
	if probed {
		baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
	} else {
		baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
	}
	baseOpts.AppZone = mysqlAppZoneOf(ctx)
	fn := getFNames()
	attrNames := extractLiveAttrNames(req)
	shape := sqlLogShape(sqlText)
	lookAlikeAlreadyNotified := probed || hasMySQLDynamicNotice(mockDb, "lookalike:"+shape)

	isWrite := sqlText != "" && !sqlIsReadOnly(sqlText)
	isLockCall := integrations.ClassifyLockShape(sqlText, "")
	isOutsideWrite := isWrite && integrations.IsOutsideTest(mockDb)
	liveDateSlots := countMySQLLiveDateSlots(req, sqlText, -1)
	liveReqDateSlots := 0
	if liveDateSlots > 0 {
		liveReqDateSlots = countMySQLLiveReqDateSlots(mockDb, req, sqlText, -1, baseOpts)
	}
	var spentMemo mysqlSpentClockWriteMemo
	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		var bestLitKnownApp *models.Mock
		var bestLitKnownAppPin *dynamicval.ClockZonePin
		bestLitKnownAppScore := 0
		var firstLitApp *models.Mock
		var firstLitAppPin *dynamicval.ClockZonePin
		firstLitAppConflict := false
		firstLitAppSingleDiff := false
		firstLitAppRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		var bestKnownAppMinted *models.Mock
		var bestKnownAppMintedPin *dynamicval.ClockZonePin
		bestKnownAppMatches := 0
		var firstAppMinted *models.Mock
		var firstAppMintedPin *dynamicval.ClockZonePin
		firstAppConflict := false
		firstAppSingleDiff := false
		firstAppRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		appMintedCount := 0

		var bestLitKnownUnclear *models.Mock
		var bestLitKnownUnclearPin *dynamicval.ClockZonePin
		bestLitKnownUnclearScore := 0
		bestLitKnownUnclearPath, bestLitKnownUnclearReason := "", ""
		var firstLitUnclear *models.Mock
		var firstLitUnclearPin *dynamicval.ClockZonePin
		firstLitUnclearConflict := false
		firstLitUnclearRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		firstLitUnclearPath, firstLitUnclearReason := "", ""
		var bestKnownUnclear *models.Mock
		var bestKnownUnclearPin *dynamicval.ClockZonePin
		bestKnownUnclearMatches := 0
		bestKnownUnclearPath, bestKnownUnclearReason := "", ""
		var firstUnclear *models.Mock
		var firstUnclearPin *dynamicval.ClockZonePin
		firstUnclearConflict := false
		firstUnclearRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		unclearPath, unclearReason := "", ""
		commitReturn := func(p mysqlExcusedPick, pin *dynamicval.ClockZonePin) (mysqlExcusedPick, bool) {
			if !probed && pin != nil {
				baseOpts.ClockZonePin.CommitFrom(pin)
			}
			return p, true
		}

		hitCap := false
		evaluated := 0
		maskedKey, hasMaskedKey := activeMaskedPairTestKey(mockDb)
		var maskedState *mysqlMaskedPairState
		if hasMaskedKey {
			maskedState = getMySQLMaskedPairState(mockDb)
		}
		tablePairMem := getMySQLTablePairMemory(mockDb)
		liveTplForTable := sqlText
		if isComQuery && sqlText != "" {
			if ls := extractQueryShape(sqlText); ls != nil && ls.template != "" {
				liveTplForTable = ls.template
			}
		}
		extractTablePairsForMock := func(m *models.Mock) ([][2]string, bool) {
			if !isComQueryOrPrepare || m == nil || sqlText == "" {
				return nil, false
			}
			recSQL := queryOrPrepareSQL(m)
			if recSQL == "" || recSQL == sqlText {
				return nil, false
			}
			recCmp, liveCmp := recSQL, sqlText
			if isComQuery {
				if rs := extractQueryShape(recSQL); rs != nil && rs.template != "" && liveTplForTable != "" {
					recCmp, liveCmp = rs.template, liveTplForTable
				}
			}
			if recCmp == liveCmp {
				return nil, false
			}
			return extractSQLDifferingTablePairs(recCmp, liveCmp)
		}
		scoreTablePairs := func(m *models.Mock) (score int, conflicts int, hasDiffTable bool) {
			tps, ok := extractTablePairsForMock(m)
			if !ok || len(tps) == 0 {
				return 0, 0, false
			}
			hasDiffTable = true
			if tablePairMem.HasAny() {
				for _, tp := range tps {
					if tablePairMem.Matches(tp[0], tp[1]) {
						score++
					} else if tablePairMem.Conflicts(tp[0], tp[1]) {
						conflicts++
					}
				}
			}
			return score, conflicts, hasDiffTable
		}
		scoreKnownPair := func(m *models.Mock) (score int, conflicts int, hasDiffTable bool) {
			if hasMaskedKey && maskedState != nil && m != nil && len(m.Noise) > 0 {
				matches, c := maskedState.score(maskedKey, extractMaskedCandidatePairs(req, m, sqlText, gate))
				if matches > 0 && c == 0 {
					score += matches
				}
				conflicts += c
			}
			ts, tc, diffTbl := scoreTablePairs(m)
			if tc == 0 {
				score += ts
			}
			conflicts += tc
			return score, conflicts, diffTbl
		}

		hasLiveMaskedPair := false
		if hasMaskedKey && maskedState != nil {
			hasLiveMaskedPair = maskedState.hasAnyLiveValue(maskedKey, liveMaskedValuesForCheck(req, sqlText, -1))
		}
		needKnownPairScan := hasLiveMaskedPair || tablePairMem.HasAny()

		origEvalCands := promoteMySQLLongTextCandsWithOpts(cands, req, sqlText, -1, baseOpts, false)
		evalCands := origEvalCands
		// For non-write replay scans with no inbound-bound request dates and no
		// known-pair tie-break, evaluate unserved recordings (in recorded order)
		// before already-served recordings (in recorded order). This preserves
		// the exact candidate set and betterThan precedence (unserved outranks
		// served) while eliminating O(N^2) re-evaluation of the already-served
		// prefix on every repeated read.
		unservedPartitioned := false
		unservedEnd := len(evalCands)
		if !isWrite && !needKnownPairScan && liveReqDateSlots == 0 && len(evalCands) > 1 {
			var unserved, served []*models.Mock
			for _, cm := range origEvalCands {
				if cm == nil || (testsOwn != nil && testsOwn(cm) != wantOwn) {
					continue
				}
				if isMySQLMockServedInReplay(mockDb, cm.Name) {
					served = append(served, cm)
				} else {
					unserved = append(unserved, cm)
				}
			}
			if len(served) > 0 {
				unservedPartitioned = true
				unservedEnd = len(unserved)
				reordered := make([]*models.Mock, 0, len(unserved)+len(served))
				reordered = append(reordered, unserved...)
				reordered = append(reordered, served...)
				evalCands = reordered
			}
		}
		callComputeOverlap := mysqlCallShouldComputeFieldOverlap(gate, mysqlCandsHaveReqBodyNoise(origEvalCands))
		var rcLookup mysqlRandomCodeLookup
		if isWrite {
			rcLookup = newMySQLWriteRandomCodeLookup(mockDb, req, sqlText, origEvalCands)
		}
		seenPtr := make(map[*models.Mock]struct{}, min(len(evalCands), 32))
		seenName := make(map[string]struct{}, min(len(evalCands), 32))
		unclearHits, appStartColl := 0, false
		for candIdx, m := range evalCands {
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
				if firstLitApp != nil || firstAppMinted != nil || firstLitUnclear != nil || firstUnclear != nil || !wantOwn || evaluated >= maxUniqueFitCandidates*8 {
					hitCap = true
					break
				}
			}
			// Refuse COM_QUERY candidates whose masked recorded literal is
			// matched against an empty live literal, even when another column
			// is dynamic or UNCLEAR.
			if rejectEmptyMaskedQuery(m) {
				continue
			}
			isOutsideCand := integrations.IsOutsideTest(mockDb) || !wantOwn || mysqlMockIsOutsideTest(mockDb, m, wantOwn)
			if isOutsideWrite {
				if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
			} else if isWrite && !wantOwn && mysqlIsInOpenTest(mockDb) {
				if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || isMySQLMockServedInReplay(mockDb, m.Name) {
					continue
				}
			} else if isWrite && mysqlMockIsOutsideTest(mockDb, m, wantOwn) && (isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || isMySQLMockServedInReplay(mockDb, m.Name)) {
				continue
			}
			candOpts := baseOpts
			candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			if mysqlCandidateHasClockDistanceMismatch(mockDb, m, gate, sqlText, req, candOpts, isWrite, appMadeOrOrderOnly, isOutsideCand, &spentMemo) {
				continue
			}
			evaluated++
			var tracker mysqlUnclearTracker
			eval := newMySQLDynamicValVerdictEvaluatorWithRandomCode(ctx, candOpts, m, fn, attrNames, &tracker, rcLookup)
			fit, v, uPath, uReason := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, leftOut, true, true, &fn, eval, &tracker)
			if !fit {
				continue
			}
			litMatch := isLiteralMaskedCandidate(req, m, sqlText, gate)
			km, kc, diffTbl := scoreKnownPair(m)
			candRank := mysqlBuildCandRank(mockDb, req, m, sqlText, -1, baseOpts, v, &tracker, evaluated, callComputeOverlap)
			clockRankDone := liveDateSlots == 0 || tracker.strictClockDates > 0 || tracker.sameMonthDates > 0 || len(origEvalCands) > 32 || (liveReqDateSlots > 0 && candRank.knownReqDateEqual >= liveReqDateSlots)
			singleSlotDiff := !unservedPartitioned || tracker.outsideGuardKind() == dynamicval.KindTimestamp || candRank.diffLeaves <= 1 || candRank.equalNonDateLeaves == 0
			servedSatisfied := !candRank.served || (unservedPartitioned && candIdx >= unservedEnd)
			unclearOK := candRank.unclear == 0 || (v == dynamicval.VerdictAppMinted && len(origEvalCands) > 32)
			datesSatisfied := servedSatisfied && singleSlotDiff && unclearOK && candRank.knownReqDateEqual >= liveReqDateSlots && clockRankDone
			switch v {
			case dynamicval.VerdictAppMinted:
				if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
					continue
				}
				if tracker.diffLeaves > 0 {
					// On outside reads, a masked JSON leaf (e.g. email) never
					// excuses a differing clear identity leaf (e.g. customer ->
					// sawNonClockAppMinted) and never bypasses outside-recording
					// guards when a clear identity leaf differed. When only
					// correlation IDs (request_id), timestamps, and masked
					// leaves differed (sawNonClockAppMinted == false), the clear
					// identity matched and the recording may answer cleanly.
					if !isWrite && isOutsideCand && tracker.sawMaskedLeaf && tracker.sawNonClockAppMinted {
						continue
					}
					markedNoise := gate.explicitNoiseAllowsMock(m) || (tracker.sawMaskedLeaf && (isWrite || !tracker.sawNonClockAppMinted))
					if !mysqlOutsideChangedAllowed(mockDb, m, dynamicval.VerdictAppMinted, tracker.outsideGuardKind(), markedNoise, isWrite) {
						continue
					}
					if !isWrite && !markedNoise && isOutsideCand && tracker.outsideGuardKind() != dynamicval.KindTimestamp &&
						!isMySQLAtAppStart(mockDb) &&
						!mysqlReadOnlyDiffersInFilterWithRowKey(req, m, sqlText) &&
						mysqlOutsideNonTimeReadHasMultipleDistinctRecordedValues(origEvalCands, req, sqlText) {
						continue
					}
				}
				appMintedCount++
				if litMatch {
					if kc == 0 && km > bestLitKnownAppScore {
						bestLitKnownApp = m
						bestLitKnownAppPin = candOpts.ClockZonePin
						bestLitKnownAppScore = km
					}
					betterLitApp := firstLitApp == nil || (firstLitAppConflict && kc == 0)
					if !betterLitApp && kc == 0 && !firstLitAppConflict {
						if isOutsideWrite {
							b, _ := candRank.outsideWriteBetter(firstLitAppRank)
							betterLitApp = b
						} else {
							betterLitApp = candRank.betterThan(firstLitAppRank)
						}
					}
					firstLitServedOK := (!firstLitAppRank.served || (unservedPartitioned && candIdx >= unservedEnd)) && (!unservedPartitioned || firstLitAppSingleDiff)
					firstLitUnclearOK := firstLitAppRank.unclear == 0 || len(origEvalCands) > 32
					if betterLitApp {
						firstLitApp = m
						firstLitAppPin = candOpts.ClockZonePin
						firstLitAppConflict = kc > 0
						firstLitAppSingleDiff = singleSlotDiff
						firstLitAppRank = candRank
						if !isOutsideWrite && kc == 0 && datesSatisfied && firstLitUnclear == nil && !needKnownPairScan && (!tablePairMem.HasAny() || !diffTbl) && (lookAlikeAlreadyNotified || appMadeOrOrderOnly) {
							return commitReturn(mysqlExcusedPick{
								mock:      firstLitApp,
								verdict:   dynamicval.VerdictAppMinted,
								lookAlike: appMadeOrOrderOnly,
							}, firstLitAppPin)
						}
					} else if !isOutsideWrite && kc == 0 && firstLitServedOK && firstLitUnclearOK && firstLitAppRank.knownReqDateEqual >= liveReqDateSlots && (liveDateSlots == 0 || len(origEvalCands) > 32 || firstLitAppRank.strictClockDates > 0 || firstLitAppRank.sameMonthDates > 0 || (liveReqDateSlots > 0 && firstLitAppRank.knownReqDateEqual >= liveReqDateSlots)) && firstLitUnclear == nil && !needKnownPairScan && (!tablePairMem.HasAny() || !diffTbl) {
						// Found >= 2 literal VerdictAppMinted fits (including
						// masked or noise-rule look-alikes): stop scanning in
						// O(1) and serve the earliest unused recording in order.
						return commitReturn(mysqlExcusedPick{
							mock:      firstLitApp,
							verdict:   dynamicval.VerdictAppMinted,
							lookAlike: true,
						}, firstLitAppPin)
					}
				} else {
					if kc == 0 && km > bestKnownAppMatches {
						bestKnownAppMinted = m
						bestKnownAppMintedPin = candOpts.ClockZonePin
						bestKnownAppMatches = km
					}
					betterApp := firstAppMinted == nil || (firstAppConflict && kc == 0)
					if !betterApp && kc == 0 && !firstAppConflict {
						if isOutsideWrite {
							b, _ := candRank.outsideWriteBetter(firstAppRank)
							betterApp = b
						} else {
							betterApp = candRank.betterThan(firstAppRank)
						}
					}
					firstAppServedOK := (!firstAppRank.served || (unservedPartitioned && candIdx >= unservedEnd)) && (!unservedPartitioned || firstAppSingleDiff)
					firstAppUnclearOK := firstAppRank.unclear == 0 || len(origEvalCands) > 32
					if betterApp {
						firstAppMinted = m
						firstAppMintedPin = candOpts.ClockZonePin
						firstAppConflict = kc > 0
						firstAppSingleDiff = singleSlotDiff
						firstAppRank = candRank
						if !isOutsideWrite && kc == 0 && datesSatisfied && firstUnclear == nil && !needKnownPairScan && (!tablePairMem.HasAny() || !diffTbl) && (lookAlikeAlreadyNotified || appMadeOrOrderOnly) {
							return commitReturn(mysqlExcusedPick{
								mock:      firstAppMinted,
								verdict:   dynamicval.VerdictAppMinted,
								lookAlike: appMadeOrOrderOnly,
							}, firstAppMintedPin)
						}
					} else if !isOutsideWrite && kc == 0 && firstAppServedOK && firstAppUnclearOK && firstAppRank.knownReqDateEqual >= liveReqDateSlots && (liveDateSlots == 0 || len(origEvalCands) > 32 || firstAppRank.strictClockDates > 0 || firstAppRank.sameMonthDates > 0 || (liveReqDateSlots > 0 && firstAppRank.knownReqDateEqual >= liveReqDateSlots)) && firstUnclear == nil && !needKnownPairScan && (!tablePairMem.HasAny() || !diffTbl) {
						return commitReturn(mysqlExcusedPick{
							mock:      firstAppMinted,
							verdict:   dynamicval.VerdictAppMinted,
							lookAlike: true,
						}, firstAppMintedPin)
					}
				}
			case dynamicval.VerdictUnclear:
				unmarkedUnclear := tracker.unclearLeaves - tracker.markedNoiseUnclear
				markedNoise := unmarkedUnclear <= 0 && (uReason == "noise_mark" || tracker.markedNoiseUnclear > 0)
				measuredOnly := tracker.onlyMeasured()
				effVerdict := v
				effKind := tracker.outsideGuardKind()
				if unmarkedUnclear <= 0 && tracker.unclearLockField == "" && (tracker.strictClockDates > 0 || tracker.sameMonthDates > 0) {
					effVerdict = dynamicval.VerdictAppMinted
				}
				if measuredOnly && unmarkedUnclear <= 0 && tracker.unclearLockField == "" && !tracker.sawNonClockAppMinted {
					effVerdict = dynamicval.VerdictAppMinted
					effKind = dynamicval.KindTimestamp
				}
				if !mysqlOutsideChangedAllowed(mockDb, m, effVerdict, effKind, markedNoise, isWrite, integrations.LockNameRefusalPolicy(isLockCall, tracker.unclearLockField)) {
					continue
				}
				if !markedNoise && integrations.BorrowedByChangedCall(mockDb, m.Name, effVerdict) {
					continue
				}
				if (isWrite && isOutsideCand && tracker.sawShortUnrecognizedCode) || (appMadeOrOrderOnly && !measuredOnly && uReason != dynamicval.ReasonAppStartCollidingValue) {
					continue
				}
				unclearHits, appStartColl = unclearHits+1, appStartColl || uReason == dynamicval.ReasonAppStartCollidingValue
				if litMatch {
					if kc == 0 && km > bestLitKnownUnclearScore {
						bestLitKnownUnclear = m
						bestLitKnownUnclearPin = candOpts.ClockZonePin
						bestLitKnownUnclearScore = km
						bestLitKnownUnclearPath = uPath
						bestLitKnownUnclearReason = uReason
					}
					betterLitUnclear := firstLitUnclear == nil || (firstLitUnclearConflict && kc == 0)
					if !betterLitUnclear && kc == 0 && !firstLitUnclearConflict {
						if isOutsideWrite {
							betterLitUnclear, _ = candRank.outsideWriteBetter(firstLitUnclearRank)
						} else {
							betterLitUnclear = candRank.betterThan(firstLitUnclearRank)
						}
					}
					if betterLitUnclear {
						firstLitUnclear = m
						firstLitUnclearPin = candOpts.ClockZonePin
						firstLitUnclearConflict = kc > 0
						firstLitUnclearRank = candRank
						firstLitUnclearPath = uPath
						firstLitUnclearReason = uReason
						unclearDatesSatisfied := (!candRank.served || (unservedPartitioned && candIdx >= unservedEnd)) && candRank.knownReqDateEqual >= liveReqDateSlots && clockRankDone
						if !isOutsideWrite && uReason != dynamicval.ReasonAppStartCollidingValue && kc == 0 && unclearDatesSatisfied && !candRank.overlapScorable && !needKnownPairScan && (!tablePairMem.HasAny() || !diffTbl) &&
							firstLitApp == nil && firstAppMinted == nil && firstUnclear == nil &&
							len(evalCands) >= 5 && mysqlNoLaterExactInCands(evalCands, evalCands[candIdx+1:], req, sqlText, m, baseOpts, isWrite && !isOutsideCand) {
							return commitReturn(mysqlExcusedPick{
								mock:          firstLitUnclear,
								verdict:       dynamicval.VerdictUnclear,
								measuredOnly:  measuredOnly,
								unclearPath:   firstLitUnclearPath,
								unclearReason: firstLitUnclearReason,
							}, firstLitUnclearPin)
						}
					}
				} else {
					if kc == 0 && km > bestKnownUnclearMatches {
						bestKnownUnclear = m
						bestKnownUnclearPin = candOpts.ClockZonePin
						bestKnownUnclearMatches = km
						bestKnownUnclearPath = uPath
						bestKnownUnclearReason = uReason
					}
					betterUnclear := firstUnclear == nil || (firstUnclearConflict && kc == 0)
					if !betterUnclear && kc == 0 && !firstUnclearConflict {
						if isOutsideWrite {
							betterUnclear, _ = candRank.outsideWriteBetter(firstUnclearRank)
						} else {
							betterUnclear = candRank.betterThan(firstUnclearRank)
						}
					}
					if betterUnclear {
						firstUnclear = m
						firstUnclearPin = candOpts.ClockZonePin
						firstUnclearConflict = kc > 0
						firstUnclearRank = candRank
						unclearPath = uPath
						unclearReason = uReason
						unclearDatesSatisfied := (!candRank.served || (unservedPartitioned && candIdx >= unservedEnd)) && candRank.knownReqDateEqual >= liveReqDateSlots && clockRankDone
						if !isOutsideWrite && uReason != dynamicval.ReasonAppStartCollidingValue && kc == 0 && unclearDatesSatisfied && !candRank.overlapScorable && !needKnownPairScan && (!tablePairMem.HasAny() || !diffTbl) &&
							firstLitApp == nil && firstAppMinted == nil && firstLitUnclear == nil &&
							len(evalCands) >= 5 && mysqlNoLaterExactInCands(evalCands, evalCands[candIdx+1:], req, sqlText, m, baseOpts, isWrite && !isOutsideCand) {
							return commitReturn(mysqlExcusedPick{
								mock:          firstUnclear,
								verdict:       dynamicval.VerdictUnclear,
								measuredOnly:  measuredOnly,
								unclearPath:   unclearPath,
								unclearReason: unclearReason,
							}, firstUnclearPin)
						}
					}
				}
			}
		}

		// Priority: literal match first, then known pair, then recorded order.
		appLookAlike := hitCap || appMintedCount >= 2
		if bestLitKnownApp != nil {
			return commitReturn(mysqlExcusedPick{
				mock:      bestLitKnownApp,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, bestLitKnownAppPin)
		}
		if firstLitApp != nil {
			if firstLitUnclear != nil && !firstLitUnclearConflict && firstLitUnclearRank.betterThan(firstLitAppRank) {
				return commitReturn(mysqlExcusedPick{
					mock:          firstLitUnclear,
					verdict:       dynamicval.VerdictUnclear,
					lookAlike:     hitCap,
					measuredOnly:  appMadeOrOrderOnly,
					unclearPath:   firstLitUnclearPath,
					unclearReason: firstLitUnclearReason,
				}, firstLitUnclearPin)
			}
			return commitReturn(mysqlExcusedPick{
				mock:      firstLitApp,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, firstLitAppPin)
		}
		if bestKnownAppMinted != nil {
			return commitReturn(mysqlExcusedPick{
				mock:      bestKnownAppMinted,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, bestKnownAppMintedPin)
		}
		if firstAppMinted != nil {
			if firstUnclear != nil && !firstUnclearConflict && firstUnclearRank.betterThan(firstAppRank) {
				return commitReturn(mysqlExcusedPick{
					mock:          firstUnclear,
					verdict:       dynamicval.VerdictUnclear,
					lookAlike:     hitCap,
					measuredOnly:  appMadeOrOrderOnly,
					unclearPath:   unclearPath,
					unclearReason: unclearReason,
				}, firstUnclearPin)
			}
			return commitReturn(mysqlExcusedPick{
				mock:      firstAppMinted,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, firstAppMintedPin)
		}
		if appStartColl && unclearHits > 1 {
			return mysqlExcusedPick{}, false
		}
		if bestLitKnownUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          bestLitKnownUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   bestLitKnownUnclearPath,
				unclearReason: bestLitKnownUnclearReason,
			}, bestLitKnownUnclearPin)
		}
		if firstLitUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          firstLitUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   firstLitUnclearPath,
				unclearReason: firstLitUnclearReason,
			}, firstLitUnclearPin)
		}
		if bestKnownUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          bestKnownUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   bestKnownUnclearPath,
				unclearReason: bestKnownUnclearReason,
			}, bestKnownUnclearPin)
		}
		if firstUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          firstUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   unclearPath,
				unclearReason: unclearReason,
			}, firstUnclearPin)
		}
		return mysqlExcusedPick{}, false
	}

	pick, decided := evalTier(true)
	lent := false
	if !decided && testsOwn != nil && !appMadeOrOrderOnly {
		allowOutsideTier := true
		if isWrite && mysqlIsInOpenTest(mockDb) {
			outsideNames := make(map[string]struct{}, 4)
			outsideTotal := 0
			addOutsideCand := func(m *models.Mock) {
				if m == nil || testsOwn(m) {
					return
				}
				if m.Name != "" {
					if _, dup := outsideNames[m.Name]; dup {
						return
					}
					outsideNames[m.Name] = struct{}{}
				}
				outsideTotal++
			}
			for _, m := range cands {
				addOutsideCand(m)
				if outsideTotal >= 2 {
					break
				}
			}
			if outsideTotal == 1 && mockDb != nil {
				// Earlier beats of the same outside background write loop may
				// already have been consumed and filtered out of cands; count
				// all recorded outside beats of this statement shape so the
				// final unused beat is still eligible while a single-recording
				// startup write stays refused.
				var wantKey mysqlWriteShapeKey
				wantOK := false
				if req.Header != nil && sqlText != "" {
					if id := sqlStatementIdentity(sqlText); id != "" {
						switch req.Header.Type {
						case comQuery:
							wantKey = mysqlWriteShapeKey{reqType: comQuery, shape: maskSQLLiterals(id)}
							wantOK = true
						case comStmtExecute:
							wantKey = mysqlWriteShapeKey{reqType: comStmtExecute, shape: foldKey(id)}
							wantOK = true
						}
					}
				}
				mockShapeKey := func(m *models.Mock) (mysqlWriteShapeKey, bool) {
					r := m.Spec.MySQLRequests[0]
					if r.Header == nil {
						return mysqlWriteShapeKey{}, false
					}
					switch r.Header.Type {
					case comQuery:
						if qp, ok := r.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
							if id := sqlStatementIdentity(qp.Query); id != "" {
								return mysqlWriteShapeKey{reqType: comQuery, shape: maskSQLLiterals(id)}, true
							}
						}
					case comStmtExecute:
						if q := r.StoredQuery(); q != "" {
							if id := sqlStatementIdentity(q); id != "" {
								return mysqlWriteShapeKey{reqType: comStmtExecute, shape: foldKey(id)}, true
							}
						}
					}
					return mysqlWriteShapeKey{}, false
				}
				checkExtra := func(list []*models.Mock) {
					for _, m := range list {
						if outsideTotal >= 2 {
							return
						}
						if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || testsOwn(m) {
							continue
						}
						if wantOK {
							k, ok := mockShapeKey(m)
							if !ok {
								continue
							}
							if k != wantKey {
								recSQL := queryOrPrepareSQL(m)
								if recSQL == "" && len(m.Spec.MySQLRequests) == 1 {
									recSQL = m.Spec.MySQLRequests[0].StoredQuery()
								}
								if recSQL == "" || !sqlCouldDifferInDynamicTable(sqlStatementIdentity(recSQL), sqlStatementIdentity(sqlText)) {
									continue
								}
							}
						}
						addOutsideCand(m)
					}
				}
				if list, err := mockDb.GetStartupMocks(); err == nil {
					checkExtra(list)
				}
				if outsideTotal < 2 {
					checkExtra(servedOutsideWriteMocks(mockDb))
				}
			}
			allowOutsideTier = outsideTotal >= 2
			if !allowOutsideTier && outsideTotal == 1 && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlText)), "UPDATE ") {
				for _, m := range cands {
					if m != nil && !testsOwn(m) {
						if _, isPureOK := mysqlPureOKReceipt(m); isPureOK {
							allowOutsideTier = true
							break
						}
					}
				}
			}
		}
		if allowOutsideTier {
			pick, _ = evalTier(false)
			lent = pick.mock != nil
		}
	}
	if appMadeOrOrderOnly && pick.verdict != dynamicval.VerdictAppMinted && !pick.measuredOnly {
		return mysqlExcusedPick{}
	}
	if pick.mock != nil && !probed {
		if mem := getMySQLTablePairMemory(mockDb); mem != nil && sqlText != "" && isComQueryOrPrepare {
			if recSQL := queryOrPrepareSQL(pick.mock); recSQL != "" && recSQL != sqlText {
				recCmp, liveCmp := recSQL, sqlText
				if isComQuery {
					if rs := extractQueryShape(recSQL); rs != nil && rs.template != "" {
						if ls := extractQueryShape(sqlText); ls != nil && ls.template != "" {
							recCmp, liveCmp = rs.template, ls.template
						}
					}
				}
				if recCmp != liveCmp {
					if tps, ok := extractSQLDifferingTablePairs(recCmp, liveCmp); ok {
						for _, tp := range tps {
							mem.Record(tp[0], tp[1])
						}
					}
				}
			}
		}
		if pick.verdict == dynamicval.VerdictUnclear {
			mockName := ""
			if pick.mock != nil {
				mockName = pick.mock.Name
			}
			noticeMySQLUnclearOnce(logger, mockDb, mockName, pick.unclearPath, pick.unclearReason, shape)
		} else if pick.lookAlike || appMadeOrOrderOnly || lent || mysqlMockIsOutsideTest(mockDb, pick.mock, true) {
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
	appMadeOrOrderOnly bool,
	probed bool,
) mysqlExcusedPick {
	if len(cands) == 0 || gate == nil || liveSQL == "" || isMySQLLearnRound(ctx) || integrations.MockReplaySession(mockDb) {
		return mysqlExcusedPick{}
	}
	var baseOpts dynamicval.Options
	if probed {
		baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
	} else {
		baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
	}
	baseOpts.AppZone = mysqlAppZoneOf(ctx)
	fnames := extractSQLValueFieldNames(liveSQL)
	attrNames := extractLiveAttrNames(req)
	shape := sqlLogShape(liveSQL)
	lookAlikeAlreadyNotified := probed || hasMySQLDynamicNotice(mockDb, "lookalike:"+shape)
	isLockCall := integrations.ClassifyLockShape(liveSQL, "")
	liveDateSlots := countMySQLLiveDateSlots(req, liveSQL, -1)
	liveReqDateSlots := 0
	if liveDateSlots > 0 {
		liveReqDateSlots = countMySQLLiveReqDateSlots(mockDb, req, liveSQL, -1, baseOpts)
	}
	var spentMemo mysqlSpentClockWriteMemo

	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		var bestLitKnownApp *models.Mock
		var bestLitKnownAppPin *dynamicval.ClockZonePin
		bestLitKnownAppScore := 0
		var firstLitApp *models.Mock
		var firstLitAppPin *dynamicval.ClockZonePin
		firstLitAppConflict := false
		firstLitAppRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		var bestKnownAppMinted *models.Mock
		var bestKnownAppMintedPin *dynamicval.ClockZonePin
		bestKnownAppMatches := 0
		var firstAppMinted *models.Mock
		var firstAppMintedPin *dynamicval.ClockZonePin
		firstAppConflict := false
		firstAppRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		appMintedCount := 0

		var bestLitKnownUnclear *models.Mock
		var bestLitKnownUnclearPin *dynamicval.ClockZonePin
		bestLitKnownUnclearScore := 0
		bestLitKnownUnclearPath, bestLitKnownUnclearReason := "", ""
		var firstLitUnclear *models.Mock
		var firstLitUnclearPin *dynamicval.ClockZonePin
		firstLitUnclearConflict := false
		firstLitUnclearRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		firstLitUnclearPath, firstLitUnclearReason := "", ""
		var bestKnownUnclear *models.Mock
		var bestKnownUnclearPin *dynamicval.ClockZonePin
		bestKnownUnclearMatches := 0
		bestKnownUnclearPath, bestKnownUnclearReason := "", ""
		var firstUnclear *models.Mock
		var firstUnclearPin *dynamicval.ClockZonePin
		firstUnclearConflict := false
		firstUnclearRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		unclearPath, unclearReason := "", ""
		commitReturn := func(p mysqlExcusedPick, pin *dynamicval.ClockZonePin) (mysqlExcusedPick, bool) {
			if !probed && pin != nil {
				baseOpts.ClockZonePin.CommitFrom(pin)
			}
			return p, true
		}

		hitCap := false
		evaluated := 0
		maskedKey, hasMaskedKey := activeMaskedPairTestKey(mockDb)
		var maskedState *mysqlMaskedPairState
		if hasMaskedKey {
			maskedState = getMySQLMaskedPairState(mockDb)
		}
		tablePairMem := getMySQLTablePairMemory(mockDb)
		scoreKnownPair := func(m *models.Mock, tps [][2]string) (int, int) {
			score := 0
			conflicts := 0
			if hasMaskedKey && maskedState != nil && m != nil && len(m.Noise) > 0 {
				matches, c := maskedState.score(maskedKey, extractMaskedCandidatePairs(req, m, liveSQL, gate))
				if matches > 0 && c == 0 {
					score += matches
				}
				conflicts += c
			}
			if tablePairMem.HasAny() {
				ts, tc := 0, 0
				for _, tp := range tps {
					if tablePairMem.Matches(tp[0], tp[1]) {
						ts++
					} else if tablePairMem.Conflicts(tp[0], tp[1]) {
						tc++
					}
				}
				if tc == 0 {
					score += ts
				}
				conflicts += tc
			}
			return score, conflicts
		}

		hasLiveMaskedPair := false
		if hasMaskedKey && maskedState != nil {
			hasLiveMaskedPair = maskedState.hasAnyLiveValue(maskedKey, liveMaskedValuesForCheck(req, liveSQL, -1))
		}
		needKnownPairScan := hasLiveMaskedPair || tablePairMem.HasAny()

		evalCands := promoteMySQLLongTextCandsWithOpts(cands, req, liveSQL, -1, baseOpts, false)
		callComputeOverlap := mysqlCallShouldComputeFieldOverlap(gate, mysqlCandsHaveReqBodyNoise(evalCands))
		var rcLookup mysqlRandomCodeLookup
		if liveSQL != "" && !sqlIsReadOnly(liveSQL) {
			rcLookup = newMySQLWriteRandomCodeLookup(mockDb, req, liveSQL, evalCands)
		}
		seenPtr := make(map[*models.Mock]struct{}, min(len(evalCands), 32))
		seenName := make(map[string]struct{}, min(len(evalCands), 32))
		for _, m := range evalCands {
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
				if firstLitApp != nil || firstAppMinted != nil || firstLitUnclear != nil || firstUnclear != nil || !wantOwn || evaluated >= maxUniqueFitCandidates*8 {
					hitCap = true
					break
				}
			}
			isDynWrite := liveSQL != "" && !sqlIsReadOnly(liveSQL)
			isOutsideDynWrite := isDynWrite && integrations.IsOutsideTest(mockDb)
			isOutsideDyn := integrations.IsOutsideTest(mockDb) || mysqlMockIsOutsideTest(mockDb, m, wantOwn)
			if isOutsideDynWrite {
				if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
			} else if isDynWrite && !wantOwn && mysqlIsInOpenTest(mockDb) {
				if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) || isMySQLMockServedInReplay(mockDb, m.Name) {
					continue
				}
			} else if isDynWrite && mysqlMockIsOutsideTest(mockDb, m, wantOwn) && (isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || isMySQLMockServedInReplay(mockDb, m.Name)) {
				continue
			}
			candOpts := baseOpts
			candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			if mysqlCandidateHasClockDistanceMismatch(mockDb, m, gate, liveSQL, req, candOpts, isDynWrite, appMadeOrOrderOnly, isOutsideDyn, &spentMemo) {
				continue
			}
			evaluated++
			recSQL := gate.queries[m]
			tablePairs, ok := extractSQLDifferingTablePairs(recSQL, liveSQL)
			if !ok || len(tablePairs) == 0 {
				continue
			}
			var tracker mysqlUnclearTracker
			eval := newMySQLDynamicValVerdictEvaluatorWithRandomCode(ctx, candOpts, m, fnames, attrNames, &tracker, rcLookup)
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
			fit, pv, uPath, uReason := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, nil, true, true, &fnames, eval, &tracker)
			if !fit {
				continue
			}
			overall := pv
			if tableVerdict == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				uPath = "body.query.template"
				uReason = tableUnclearReason
			}
			measuredOnly := overall == dynamicval.VerdictUnclear && tracker.onlyMeasured()
			litMatch := isLiteralMaskedCandidate(req, m, liveSQL, gate)
			km, kc := scoreKnownPair(m, tablePairs)
			candRank := mysqlBuildCandRank(mockDb, req, m, liveSQL, -1, baseOpts, overall, &tracker, evaluated, callComputeOverlap)
			clockRankDone := liveDateSlots == 0 || tracker.strictClockDates > 0 || tracker.sameMonthDates > 0 || len(evalCands) > 32 || (liveReqDateSlots > 0 && candRank.knownReqDateEqual >= liveReqDateSlots)
			datesSatisfied := !candRank.served && candRank.unclear == 0 && candRank.knownReqDateEqual >= liveReqDateSlots && clockRankDone
			switch overall {
			case dynamicval.VerdictAppMinted:
				if isDynWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
					continue
				}
				if tracker.diffLeaves > 0 {
					markedNoise := gate.explicitNoiseAllowsMock(m)
					if !mysqlOutsideChangedAllowed(mockDb, m, dynamicval.VerdictAppMinted, tracker.outsideGuardKind(), markedNoise, isDynWrite) {
						continue
					}
				}
				appMintedCount++
				if litMatch {
					if kc == 0 && km > bestLitKnownAppScore {
						bestLitKnownApp = m
						bestLitKnownAppPin = candOpts.ClockZonePin
						bestLitKnownAppScore = km
					}
					betterLitApp := firstLitApp == nil || (firstLitAppConflict && kc == 0)
					if !betterLitApp && kc == 0 && !firstLitAppConflict {
						if isOutsideDynWrite {
							b, _ := candRank.outsideWriteBetter(firstLitAppRank)
							betterLitApp = b
						} else {
							betterLitApp = candRank.betterThan(firstLitAppRank)
						}
					}
					if betterLitApp {
						firstLitApp = m
						firstLitAppPin = candOpts.ClockZonePin
						firstLitAppConflict = kc > 0
						firstLitAppRank = candRank
						if !isOutsideDynWrite && kc == 0 && datesSatisfied && firstLitUnclear == nil && !needKnownPairScan && (lookAlikeAlreadyNotified || appMadeOrOrderOnly) {
							return commitReturn(mysqlExcusedPick{
								mock:      firstLitApp,
								verdict:   dynamicval.VerdictAppMinted,
								lookAlike: appMadeOrOrderOnly,
							}, firstLitAppPin)
						}
					} else if !isOutsideDynWrite && kc == 0 && !firstLitAppRank.served && firstLitAppRank.unclear == 0 && firstLitAppRank.knownReqDateEqual >= liveReqDateSlots && (liveDateSlots == 0 || len(evalCands) > 32 || firstLitAppRank.strictClockDates > 0 || firstLitAppRank.sameMonthDates > 0 || (liveReqDateSlots > 0 && firstLitAppRank.knownReqDateEqual >= liveReqDateSlots)) && firstLitUnclear == nil && !needKnownPairScan {
						return commitReturn(mysqlExcusedPick{
							mock:      firstLitApp,
							verdict:   dynamicval.VerdictAppMinted,
							lookAlike: true,
						}, firstLitAppPin)
					}
				} else {
					if kc == 0 && km > bestKnownAppMatches {
						bestKnownAppMinted = m
						bestKnownAppMintedPin = candOpts.ClockZonePin
						bestKnownAppMatches = km
					}
					betterApp := firstAppMinted == nil || (firstAppConflict && kc == 0)
					if !betterApp && kc == 0 && !firstAppConflict {
						if isOutsideDynWrite {
							b, _ := candRank.outsideWriteBetter(firstAppRank)
							betterApp = b
						} else {
							betterApp = candRank.betterThan(firstAppRank)
						}
					}
					if betterApp {
						firstAppMinted = m
						firstAppMintedPin = candOpts.ClockZonePin
						firstAppConflict = kc > 0
						firstAppRank = candRank
						if !isOutsideDynWrite && kc == 0 && datesSatisfied && firstUnclear == nil && !needKnownPairScan && (lookAlikeAlreadyNotified || appMadeOrOrderOnly) {
							return commitReturn(mysqlExcusedPick{
								mock:      firstAppMinted,
								verdict:   dynamicval.VerdictAppMinted,
								lookAlike: appMadeOrOrderOnly,
							}, firstAppMintedPin)
						}
					} else if !isOutsideDynWrite && kc == 0 && !firstAppRank.served && firstAppRank.unclear == 0 && firstAppRank.knownReqDateEqual >= liveReqDateSlots && (liveDateSlots == 0 || len(evalCands) > 32 || firstAppRank.strictClockDates > 0 || firstAppRank.sameMonthDates > 0 || (liveReqDateSlots > 0 && firstAppRank.knownReqDateEqual >= liveReqDateSlots)) && firstUnclear == nil && !needKnownPairScan {
						return commitReturn(mysqlExcusedPick{
							mock:      firstAppMinted,
							verdict:   dynamicval.VerdictAppMinted,
							lookAlike: true,
						}, firstAppMintedPin)
					}
				}
			case dynamicval.VerdictUnclear:
				unmarkedUnclear := tracker.unclearLeaves - tracker.markedNoiseUnclear
				markedNoise := unmarkedUnclear <= 0 && (uReason == "noise_mark" || tracker.markedNoiseUnclear > 0)
				effVerdict := overall
				effKind := tracker.outsideGuardKind()
				if unmarkedUnclear <= 0 && tracker.unclearLockField == "" && (tracker.strictClockDates > 0 || tracker.sameMonthDates > 0) {
					effVerdict = dynamicval.VerdictAppMinted
				}
				if measuredOnly && unmarkedUnclear <= 0 && tracker.unclearLockField == "" && !tracker.sawNonClockAppMinted {
					effVerdict = dynamicval.VerdictAppMinted
					effKind = dynamicval.KindTimestamp
				}
				if !mysqlOutsideChangedAllowed(mockDb, m, effVerdict, effKind, markedNoise, isDynWrite, integrations.LockNameRefusalPolicy(isLockCall, tracker.unclearLockField)) {
					continue
				}
				if !markedNoise && integrations.BorrowedByChangedCall(mockDb, m.Name, effVerdict) {
					continue
				}
				if (isDynWrite && isOutsideDyn && tracker.sawShortUnrecognizedCode) || (appMadeOrOrderOnly && !measuredOnly) {
					continue
				}
				if litMatch {
					if kc == 0 && km > bestLitKnownUnclearScore {
						bestLitKnownUnclear = m
						bestLitKnownUnclearPin = candOpts.ClockZonePin
						bestLitKnownUnclearScore = km
						bestLitKnownUnclearPath = uPath
						bestLitKnownUnclearReason = uReason
					}
					betterLitUnclear := firstLitUnclear == nil || (firstLitUnclearConflict && kc == 0)
					if !betterLitUnclear && kc == 0 && !firstLitUnclearConflict {
						if isOutsideDynWrite {
							betterLitUnclear, _ = candRank.outsideWriteBetter(firstLitUnclearRank)
						} else {
							betterLitUnclear = candRank.betterThan(firstLitUnclearRank)
						}
					}
					if betterLitUnclear {
						firstLitUnclear = m
						firstLitUnclearPin = candOpts.ClockZonePin
						firstLitUnclearConflict = kc > 0
						firstLitUnclearRank = candRank
						firstLitUnclearPath = uPath
						firstLitUnclearReason = uReason
					}
				} else {
					if kc == 0 && km > bestKnownUnclearMatches {
						bestKnownUnclear = m
						bestKnownUnclearPin = candOpts.ClockZonePin
						bestKnownUnclearMatches = km
						bestKnownUnclearPath = uPath
						bestKnownUnclearReason = uReason
					}
					betterUnclear := firstUnclear == nil || (firstUnclearConflict && kc == 0)
					if !betterUnclear && kc == 0 && !firstUnclearConflict {
						if isOutsideDynWrite {
							betterUnclear, _ = candRank.outsideWriteBetter(firstUnclearRank)
						} else {
							betterUnclear = candRank.betterThan(firstUnclearRank)
						}
					}
					if betterUnclear {
						firstUnclear = m
						firstUnclearPin = candOpts.ClockZonePin
						firstUnclearConflict = kc > 0
						firstUnclearRank = candRank
						unclearPath = uPath
						unclearReason = uReason
					}
				}
			}
		}

		appLookAlike := hitCap || appMintedCount >= 2
		if bestLitKnownApp != nil {
			return commitReturn(mysqlExcusedPick{
				mock:      bestLitKnownApp,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, bestLitKnownAppPin)
		}
		if firstLitApp != nil {
			if firstLitUnclear != nil && !firstLitUnclearConflict && firstLitUnclearRank.betterThan(firstLitAppRank) {
				return commitReturn(mysqlExcusedPick{
					mock:          firstLitUnclear,
					verdict:       dynamicval.VerdictUnclear,
					lookAlike:     hitCap,
					measuredOnly:  appMadeOrOrderOnly,
					unclearPath:   firstLitUnclearPath,
					unclearReason: firstLitUnclearReason,
				}, firstLitUnclearPin)
			}
			return commitReturn(mysqlExcusedPick{
				mock:      firstLitApp,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, firstLitAppPin)
		}
		if bestKnownAppMinted != nil {
			return commitReturn(mysqlExcusedPick{
				mock:      bestKnownAppMinted,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, bestKnownAppMintedPin)
		}
		if firstAppMinted != nil {
			if firstUnclear != nil && !firstUnclearConflict && firstUnclearRank.betterThan(firstAppRank) {
				return commitReturn(mysqlExcusedPick{
					mock:          firstUnclear,
					verdict:       dynamicval.VerdictUnclear,
					lookAlike:     hitCap,
					measuredOnly:  appMadeOrOrderOnly,
					unclearPath:   unclearPath,
					unclearReason: unclearReason,
				}, firstUnclearPin)
			}
			return commitReturn(mysqlExcusedPick{
				mock:      firstAppMinted,
				verdict:   dynamicval.VerdictAppMinted,
				lookAlike: appLookAlike,
			}, firstAppMintedPin)
		}
		if bestLitKnownUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          bestLitKnownUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   bestLitKnownUnclearPath,
				unclearReason: bestLitKnownUnclearReason,
			}, bestLitKnownUnclearPin)
		}
		if firstLitUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          firstLitUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   firstLitUnclearPath,
				unclearReason: firstLitUnclearReason,
			}, firstLitUnclearPin)
		}
		if bestKnownUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          bestKnownUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   bestKnownUnclearPath,
				unclearReason: bestKnownUnclearReason,
			}, bestKnownUnclearPin)
		}
		if firstUnclear != nil {
			return commitReturn(mysqlExcusedPick{
				mock:          firstUnclear,
				verdict:       dynamicval.VerdictUnclear,
				lookAlike:     hitCap,
				measuredOnly:  appMadeOrOrderOnly,
				unclearPath:   unclearPath,
				unclearReason: unclearReason,
			}, firstUnclearPin)
		}
		return mysqlExcusedPick{}, false
	}

	pick, decided := evalTier(true)
	lent := false
	isDynWrite := liveSQL != "" && !sqlIsReadOnly(liveSQL)
	if !decided && testsOwn != nil && !appMadeOrOrderOnly {
		allowOutsideTier := true
		if isDynWrite && mysqlIsInOpenTest(mockDb) {
			outsideNames := make(map[string]struct{}, 4)
			outsideTotal := 0
			addOutsideCand := func(m *models.Mock) {
				if m == nil || testsOwn(m) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					return
				}
				if m.Name != "" {
					if _, dup := outsideNames[m.Name]; dup {
						return
					}
					outsideNames[m.Name] = struct{}{}
				}
				outsideTotal++
			}
			for _, m := range cands {
				addOutsideCand(m)
			}
			if outsideTotal == 1 && mockDb != nil {
				liveID := sqlStatementIdentity(liveSQL)
				checkExtra := func(list []*models.Mock) {
					for _, m := range list {
						if outsideTotal >= 2 {
							return
						}
						if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || testsOwn(m) {
							continue
						}
						r := m.Spec.MySQLRequests[0]
						if r.Header == nil || r.Header.Type != comStmtExecute {
							continue
						}
						recQ := gate.queries[m]
						if recQ == "" {
							recQ = sqlStatementIdentity(r.StoredQuery())
						}
						if recQ == "" || (!strings.EqualFold(recQ, liveID) && !sqlCouldDifferInDynamicTable(recQ, liveID)) {
							continue
						}
						addOutsideCand(m)
					}
				}
				if list, err := mockDb.GetStartupMocks(); err == nil {
					checkExtra(list)
				}
				if outsideTotal < 2 {
					checkExtra(servedOutsideWriteMocks(mockDb))
				}
			}
			allowOutsideTier = outsideTotal >= 2
			if !allowOutsideTier && outsideTotal == 1 && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(liveSQL)), "UPDATE ") {
				for _, m := range cands {
					if m != nil && !testsOwn(m) {
						if _, isPureOK := mysqlPureOKReceipt(m); isPureOK {
							allowOutsideTier = true
							break
						}
					}
				}
			}
		}
		if allowOutsideTier {
			pick, _ = evalTier(false)
			lent = pick.mock != nil
		}
	}
	if appMadeOrOrderOnly && pick.verdict != dynamicval.VerdictAppMinted && !pick.measuredOnly {
		return mysqlExcusedPick{}
	}
	if pick.mock != nil && !probed {
		if mem := getMySQLTablePairMemory(mockDb); mem != nil {
			if recSQL := gate.queries[pick.mock]; recSQL != "" {
				if tps, ok := extractSQLDifferingTablePairs(recSQL, liveSQL); ok {
					for _, tp := range tps {
						mem.Record(tp[0], tp[1])
					}
				}
			}
		}
		if pick.verdict == dynamicval.VerdictUnclear {
			mockName := ""
			if pick.mock != nil {
				mockName = pick.mock.Name
			}
			noticeMySQLUnclearOnce(logger, mockDb, mockName, pick.unclearPath, pick.unclearReason, shape)
		} else if pick.lookAlike || appMadeOrOrderOnly || lent || mysqlMockIsOutsideTest(mockDb, pick.mock, true) {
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

type rawSQLLitKind uint8

const (
	rawLitString rawSQLLitKind = iota
	rawLitHex
	rawLitNum
)

type rawSQLLiteral struct {
	val  string
	kind rawSQLLitKind
}

// maskAndExtractRawSQLLiterals scans SQL that Vitess could not split into a
// structured queryShape (such as XA START/END/PREPARE/COMMIT or LOAD DATA),
// replacing unambiguous single-quoted string literals (?s), 0x/X'...' hex
// literals (?x), and numeric literals (?n) with placeholders while keeping all
// keywords, backquoted/double-quoted identifiers, comments, unterminated
// quotes, table names, and clauses verbatim.
func maskAndExtractRawSQLLiterals(sql string) (string, []rawSQLLiteral) {
	var b strings.Builder
	b.Grow(len(sql))
	var lits []rawSQLLiteral
	isHexByte := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '`':
			j := scanQuoted(sql, i, '`')
			b.WriteString(sql[i:j])
			i = j
		case c == '"':
			j := scanQuoted(sql, i, '"')
			if j >= i+2 && sql[j-1] == '"' && precededBySQLKeywordFold(sql[:i], "INFILE") {
				b.WriteString("?l")
				lits = append(lits, rawSQLLiteral{val: unquoteDoubleQuotedSQLLiteral(sql[i:j]), kind: rawLitString})
				i = j
				continue
			}
			b.WriteString(sql[i:j])
			i = j
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				end := i + 2 + closeAt + 2
				b.WriteString(sql[i:end])
				i = end
				continue
			}
			b.WriteString(sql[i:])
			i = len(sql)
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-' && (i+2 == len(sql) || sql[i+2] == ' ' || sql[i+2] == '\t' || sql[i+2] == '\n' || sql[i+2] == '\r'):
			nl := strings.IndexByte(sql[i:], '\n')
			if nl < 0 {
				b.WriteString(sql[i:])
				i = len(sql)
			} else {
				b.WriteString(sql[i : i+nl+1])
				i += nl + 1
			}
		case c == '#':
			nl := strings.IndexByte(sql[i:], '\n')
			if nl < 0 {
				b.WriteString(sql[i:])
				i = len(sql)
			} else {
				b.WriteString(sql[i : i+nl+1])
				i += nl + 1
			}
		case (c == 'x' || c == 'X') && i+1 < len(sql) && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			j := scanQuoted(sql, i+1, '\'')
			if j < i+3 || sql[j-1] != '\'' {
				// Unterminated hex quote: copy verbatim so different tails never collapse.
				b.WriteString(sql[i:j])
				i = j
				continue
			}
			b.WriteString("?l")
			lits = append(lits, rawSQLLiteral{val: sql[i+2 : j-1], kind: rawLitHex})
			i = j
		case c == '0' && i+2 < len(sql) && (sql[i+1] == 'x' || sql[i+1] == 'X') && isHexByte(sql[i+2]) && (i == 0 || !isIdentByte(sql[i-1])):
			j := i + 2
			for j < len(sql) && isHexByte(sql[j]) {
				j++
			}
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteString("?l")
			lits = append(lits, rawSQLLiteral{val: sql[i+2 : j], kind: rawLitHex})
			i = j
		case c == '\'':
			j := scanQuoted(sql, i, '\'')
			if j < i+2 || sql[j-1] != '\'' {
				// Unterminated string quote: copy verbatim.
				b.WriteString(sql[i:j])
				i = j
				continue
			}
			b.WriteString("?l")
			lits = append(lits, rawSQLLiteral{val: unquoteSQLLiteral(sql[i:j]), kind: rawLitString})
			i = j
		case isSignedNumericLiteralStart(sql, i):
			j := scanSignedNumericLiteral(sql, i)
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteString("?l")
			lits = append(lits, rawSQLLiteral{val: sql[i:j], kind: rawLitNum})
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), lits
}

// evaluateRawSQLQueryDrift compares two unparsed raw SQL strings (e.g. XA
// statements or LOAD DATA) by stripping non-executable trace comments via
// sqlStatementIdentity, requiring identical SQL structure outside literals,
// and judging every differing literal through dynamicval.
func evaluateRawSQLQueryDrift(ctx context.Context, recSQL, liveSQL string, leafEval mysqlLeafEvaluator) (dynamicval.Verdict, string) {
	recNorm := sqlStatementIdentity(recSQL)
	liveNorm := sqlStatementIdentity(liveSQL)
	if recNorm == "" {
		recNorm = recSQL
	}
	if liveNorm == "" {
		liveNorm = liveSQL
	}
	if recNorm == liveNorm {
		return dynamicval.VerdictAppMinted, ""
	}
	if leafEval == nil || recNorm == "" || liveNorm == "" {
		return dynamicval.VerdictDifferent, "raw_sql_diff"
	}
	recMasked, recLits := maskAndExtractRawSQLLiterals(recNorm)
	liveMasked, liveLits := maskAndExtractRawSQLLiterals(liveNorm)
	if recMasked != liveMasked || len(recLits) != len(liveLits) || len(recLits) == 0 {
		return dynamicval.VerdictDifferent, "raw_sql_structure_diff"
	}
	overall := dynamicval.VerdictAppMinted
	reason := ""
	for i := range recLits {
		rl, ll := recLits[i], liveLits[i]
		if rl.val == ll.val {
			if rl.kind != ll.kind {
				return dynamicval.VerdictDifferent, "raw_sql_literal_kind_diff"
			}
			continue
		}
		if ctx != nil && ctx.Err() != nil {
			return dynamicval.VerdictDifferent, "canceled"
		}
		litPath := "body.query.literals." + strconv.Itoa(i)
		var v dynamicval.Verdict
		var r string
		if rl.kind == rawLitHex && ll.kind == rawLitHex {
			// Delegate hex XA xids (0x... / X'...') to the value judge first,
			// falling back to the shared hex/token judge so >=8-hex xids are
			// UNCLEAR at worst while short/static hex stays refused.
			v, r = leafEval(litPath, rl.val, ll.val)
			if v == dynamicval.VerdictDifferent {
				v, r = leafEval("body.query.template", "xid_"+rl.val, "xid_"+ll.val)
			}
		} else {
			// Paths, URLs, file names (LOAD DATA INFILE / FROM S3 including
			// date folders and dt=...), and numeric/mixed literals all go to the
			// shared value judge (dynamicval), never refused by literal kind.
			v, r = leafEval(litPath, rl.val, ll.val)
		}
		if v == dynamicval.VerdictDifferent {
			return dynamicval.VerdictDifferent, r
		}
		if v == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
			overall = dynamicval.VerdictUnclear
			reason = r
		}
	}
	return overall, reason
}

func precededBySQLKeywordFold(prefix, kw string) bool {
	end := len(prefix)
	for end > 0 && (prefix[end-1] == ' ' || prefix[end-1] == '\t' || prefix[end-1] == '\n' || prefix[end-1] == '\r') {
		end--
	}
	if end < len(kw) {
		return false
	}
	start := end - len(kw)
	if !strings.EqualFold(prefix[start:end], kw) {
		return false
	}
	return start == 0 || !isIdentByte(prefix[start-1])
}

func unquoteDoubleQuotedSQLLiteral(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		inner := s[1 : len(s)-1]
		inner = strings.ReplaceAll(inner, `""`, `"`)
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		return inner
	}
	return s
}
