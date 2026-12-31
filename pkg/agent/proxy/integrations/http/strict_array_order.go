package http

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// maxArrayOrderBipartitePairs bounds quadratic Kuhn bipartite matching when
// body noise/redaction rules prevent exact canonical element pairing. Above
// this bound, comparison falls back to deterministic O(n log n) masked
// canonical multiset comparison (never a false refusal and never a silent
// match on a non-noisy business field).
const (
	maxArrayOrderBipartitePairs = 8192
	maxArrayOrderDepth          = 10000
)

// strictArrayOrderUniqueFits runs ONLY after the normal strict pass finds zero
// fits (miss). It searches unused recordings in pool whose request head
// (method, destination, path, query, headers) matches strictly and whose JSON
// body matches live when JSON array elements are compared without order.
//
// Under the list rule, multiple unused recordings that equal the live call
// except for JSON array element order are treated as the same request and
// returned in recorded order (open test's own recordings first, same host
// first, one notice per set), with no further comparison between the
// recordings themselves. Recordings differing in anything other than array
// element order are rejected by strictArrayOrderMatchesMock.
func strictArrayOrderUniqueFits(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, n strictNoise, mockDb integrations.MockMemDb) (fits []*models.Mock, reorderedField string, ok bool, err error) {
	if input == nil || len(input.body) == 0 || len(input.body) > maxDynamicBodyBytes || !bytes.Contains(input.body, []byte{'['}) {
		return nil, "", false, nil
	}
	liveDoc, lOK := input.decodedJSON()
	if !lOK {
		return nil, "", false, nil
	}
	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	seen := make(map[*models.Mock]struct{}, len(pool))
	var ownFits, otherFits []*models.Mock
	var ownField, otherField string

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, "", false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
			continue
		}
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			cand = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !cand {
			continue
		}
		field, matched := strictArrayOrderMatchesMock(ctx, input, live, liveDoc, m, n)
		if !matched || field == "" {
			continue
		}
		if own != nil && own(m) {
			ownFits = append(ownFits, m)
			if ownField == "" {
				ownField = field
			}
		} else {
			otherFits = append(otherFits, m)
			if otherField == "" {
				otherField = field
			}
		}
	}

	active := otherFits
	activeField := otherField
	if len(ownFits) > 0 {
		active = ownFits
		activeField = ownField
	}
	if len(active) == 0 {
		return nil, "", false, nil
	}
	// Same host always comes first: narrow to same-host fits whenever any exist.
	if sameHost, _ := partitionByDest(active, live); len(sameHost) > 0 {
		active = sameHost
	}
	if len(active) > 1 {
		sort.SliceStable(active, func(i, j int) bool {
			return recordedBefore(active[i], active[j])
		})
	}
	return active, activeField, true, nil
}

// strictArrayOrderMatchesMock checks whether m matches input on its full
// request head + clocks and matches liveDoc when JSON arrays are compared
// without element order.
func strictArrayOrderMatchesMock(ctx context.Context, input *req, live destination, liveDoc interface{}, m *models.Mock, n strictNoise) (string, bool) {
	r := m.Spec.HTTPReq
	if r == nil || r.BodyUndecoded {
		return "", false
	}
	rec := recordedBody(r)
	if !bytes.Contains(rec, []byte{'['}) {
		return "", false
	}
	recCT := headerValue(r.Header, "Content-Type")
	recMT := mediaTypeKey(recCT)
	if isMultipartMediaType(recMT) {
		return "", false
	}
	if recMT == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(rec)) {
		return "", false
	}
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return "", false
	}
	recDoc, rOK := recordedJSONDoc(r)
	if !rOK {
		return "", false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	st := arrayOrderState{bipartiteBudget: maxArrayOrderBipartitePairs}
	if !k.jsonMatchArrayUnordered(recDoc, liveDoc, "body", "", "body", false, 0, &st) {
		return "", false
	}
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return "", false
	}
	return st.reorderedField, true
}

type arrayOrderState struct {
	bipartiteBudget int
	reorderedField  string
}

func (s *arrayOrderState) stepBipartite() bool {
	if s.bipartiteBudget <= 0 {
		return false
	}
	s.bipartiteBudget--
	return true
}

func (k strictKnown) jsonHasBodyExcusal() bool {
	return len(k.learned) > 0 || len(k.but) > 0 || len(k.clocks) > 0 || len(k.declared) > 0 ||
		!k.n.body.Empty() || k.values != nil || envrewrite.Active(k.envCtx)
}

func (k strictKnown) jsonMatchArrayUnordered(r, l interface{}, exact, risk, shape string, learned bool, depth int, st *arrayOrderState) bool {
	if depth > maxArrayOrderDepth {
		return false
	}
	guarded, liveOK := false, false
	if risk != "" {
		recOK := k.n.body.Covers(risk, scalarText(r), isScalar(r))
		liveOK = k.n.body.Covers(risk, scalarText(l), isScalar(l))
		if recOK && liveOK {
			return true
		}
		if _, pats, has := k.n.body.Entry(risk); has && len(pats) > 0 {
			guarded = true
		}
	}
	if isScalar(r) && k.redacted(scalarText(r)) && (!guarded || liveOK) {
		return true
	}
	learned = !guarded && !k.noiseBarred(exact) && (learned || k.learnedAt(exact, "body."+risk))
	if jsonKind(r) != jsonKind(l) {
		if !guarded && !k.noiseBarred(exact) && l == nil {
			if rs, okR := r.(string); okR {
				if _, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
					return true
				}
			}
		}
		return false
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv := l.(map[string]interface{})
		rkeys := make([]string, 0, len(rv))
		for key := range rv {
			rkeys = append(rkeys, key)
		}
		sort.Strings(rkeys)
		for _, key := range rkeys {
			rc := rv[key]
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			childShape := shape + "." + shapeKey(key)
			lc, inLive := lv[key]
			if !inLive {
				if k.n.body.Covers(childRisk, scalarText(rc), false) || (isScalar(rc) && k.redacted(scalarText(rc)) && !k.guards(childRisk)) {
					continue
				}
				if !k.guards(childRisk) {
					if rs, okR := rc.(string); okR {
						if _, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
							continue
						}
					}
				}
				return false
			}
			if !k.jsonMatchArrayUnordered(rc, lc, exact+"."+key, childRisk, childShape, learned, depth+1, st) {
				return false
			}
		}
		for key := range lv {
			if _, inRec := rv[key]; !inRec {
				childRisk := key
				if risk != "" {
					childRisk = risk + "." + key
				}
				if !k.n.body.CoversAdded(childRisk) {
					return false
				}
			}
		}
		return true
	case []interface{}:
		lv := l.([]interface{})
		if len(rv) != len(lv) {
			return false
		}
		if len(rv) == 0 {
			return true
		}
		// Fast check: try exact order first while snapshotting reorderedField
		// so a failing speculative element compare never pollutes the notice
		// field name with an inner array path.
		savedField := st.reorderedField
		inOrder := true
		for i := range rv {
			if !k.jsonMatchArrayUnordered(rv[i], lv[i], exact+"["+strconv.Itoa(i)+"]", risk+"[]", shape+"[]", learned, depth+1, st) {
				inOrder = false
				break
			}
		}
		if inOrder {
			return true
		}
		st.reorderedField = savedField
		if st.reorderedField == "" {
			st.reorderedField = shape
		}
		// Fast O(n log n) canonical multiset match when no body excusals apply
		// (or when elements match canonically without excusals).
		if !k.jsonHasBodyExcusal() {
			return canonicalMultisetEqual(rv, lv, depth+1)
		}
		return k.jsonArrayBipartiteMatch(rv, lv, exact, risk, shape, learned, depth+1, st)
	default:
		if learned || sameScalar(r, l) {
			return true
		}
		rs, okR := r.(string)
		ls, okL := l.(string)
		if okR && okL && !guarded && !k.noiseBarred(exact) {
			if _, ok := envrewrite.MatchValue(k.envCtx, rs, ls); ok {
				return true
			}
		}
		if okR && okL && !guarded {
			if _, held, _ := k.claimsHeld(exact, rs, ls); held {
				return true
			}
		}
		return false
	}
}

// canonicalMultisetEqual checks whether rv and lv contain the exact same JSON
// values as a multiset (recursively order-insensitive on nested arrays, exact
// on object keys/values and scalar types/numbers).
func canonicalMultisetEqual(rv, lv []interface{}, depth int) bool {
	if len(rv) != len(lv) {
		return false
	}
	rk := make([]string, len(rv))
	lk := make([]string, len(lv))
	for i := range rv {
		var ok bool
		if rk[i], ok = canonicalOrderFreeKey(rv[i], depth); !ok {
			return false
		}
		if lk[i], ok = canonicalOrderFreeKey(lv[i], depth); !ok {
			return false
		}
	}
	sort.Strings(rk)
	sort.Strings(lk)
	for i := range rk {
		if rk[i] != lk[i] {
			return false
		}
	}
	return true
}

func canonicalOrderFreeKey(v interface{}, depth int) (string, bool) {
	if depth > maxArrayOrderDepth {
		return "", false
	}
	switch t := v.(type) {
	case nil:
		return "N", true
	case bool:
		if t {
			return "B1", true
		}
		return "B0", true
	case json.Number:
		s := t.String()
		if len(s) <= 64 && !hasLargeExponent(s) {
			if r, ok := new(big.Rat).SetString(s); ok {
				return "D:" + r.RatString(), true
			}
		}
		return "D:" + s, true
	case string:
		b, _ := json.Marshal(t)
		return "S:" + string(b), true
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteString("O{")
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			sb.Write(kb)
			sb.WriteByte(':')
			vk, ok := canonicalOrderFreeKey(t[k], depth+1)
			if !ok {
				return "", false
			}
			sb.WriteString(vk)
		}
		sb.WriteByte('}')
		return sb.String(), true
	case []interface{}:
		elems := make([]string, len(t))
		for i, e := range t {
			ek, ok := canonicalOrderFreeKey(e, depth+1)
			if !ok {
				return "", false
			}
			elems[i] = ek
		}
		sort.Strings(elems)
		var sb strings.Builder
		sb.WriteString("A[")
		for i, ek := range elems {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(ek)
		}
		sb.WriteByte(']')
		return sb.String(), true
	default:
		return "", false
	}
}

type volatileFieldFlags uint8

const (
	volatileScalar      volatileFieldFlags = 1 << iota // scalar may change across any JSON kind
	volatileTypedScalar                                // scalar may change while keeping its JSON kind
	volatileOmitKey                                    // map key may be absent on live or added on live
)

// collectVolatileElemPaths records relative field paths inside remRec elements
// that may legitimately differ between recorded and live values (body noise,
// learned scalar paths, redacted scalars, envrewrites whose recorded token
// actually appears in the value, or JWT claims). Bucket keys omit only these
// volatile leaf paths so equal-business elements land in the same bucket, and
// every paired element is still verified in full by jsonMatchArrayUnordered
// (zero false greens, zero false refusals).
func (k strictKnown) collectVolatileElemPaths(rv []interface{}, remRec []int, elemExactPrefix, elemRisk string, learned bool, depth int) map[string]volatileFieldFlags {
	volatile := map[string]volatileFieldFlags{}
	envActive := envrewrite.Active(k.envCtx)
	var rewrites []models.EnvRewrite
	if envActive {
		rewrites = models.EnvRewritesOf(k.envCtx)
	}
	matchesAnyEnvRewrite := func(s string) bool {
		for _, rw := range rewrites {
			if rw.Recorded != "" && strings.Contains(s, rw.Recorded) {
				return true
			}
		}
		return false
	}
	var walk func(v interface{}, rel, exact, risk string, l bool, d int)
	walk = func(v interface{}, rel, exact, risk string, l bool, d int) {
		if d > maxArrayOrderDepth {
			return
		}
		guarded := false
		if risk != "" {
			if _, pats, has := k.n.body.Entry(risk); has && len(pats) > 0 {
				guarded = true
			}
			if k.n.body.Covers(risk, scalarText(v), isScalar(v)) || k.n.body.CoversAdded(risk) {
				flags := volatileScalar
				if k.n.body.Covers(risk, "", false) || k.n.body.CoversAdded(risk) {
					flags |= volatileOmitKey
				}
				volatile[rel] |= flags
				return
			}
		}
		l = !guarded && !k.noiseBarred(exact) && (l || k.learnedAt(exact, "body."+risk))
		if isScalar(v) {
			if k.redacted(scalarText(v)) {
				flags := volatileScalar
				if !k.guards(risk) {
					flags |= volatileOmitKey
				}
				volatile[rel] |= flags
				return
			}
			if rs, ok := v.(string); ok && !guarded {
				if envActive && !k.noiseBarred(exact) {
					if _, emptied := envrewrite.MatchEmptied(k.envCtx, rs); emptied {
						volatile[rel] |= volatileScalar | volatileOmitKey
						return
					}
					if matchesAnyEnvRewrite(rs) {
						volatile[rel] |= volatileScalar
						return
					}
				}
				if _, held, _ := k.claimsHeld(exact, rs, rs); held {
					volatile[rel] |= volatileScalar
					return
				}
			}
			if l {
				volatile[rel] |= volatileTypedScalar
			}
			return
		}
		switch t := v.(type) {
		case map[string]interface{}:
			for key, child := range t {
				cRel := key
				if rel != "" {
					cRel = rel + "." + key
				}
				cRisk := key
				if risk != "" {
					cRisk = risk + "." + key
				}
				walk(child, cRel, exact+"."+key, cRisk, l, d+1)
			}
		case []interface{}:
			for idx, child := range t {
				walk(child, rel+"[]", exact+"["+strconv.Itoa(idx)+"]", risk+"[]", l, d+1)
			}
		}
	}
	for _, rIdx := range remRec {
		walk(rv[rIdx], "", elemExactPrefix+"["+strconv.Itoa(rIdx)+"]", elemRisk, learned, depth)
	}
	return volatile
}

// canonicalBusinessBucketKey builds an order-insensitive canonical key for an
// array element over its non-volatile business fields only (preserving map
// structure and array lengths, and skipping only paths in volatile or covered
// by optional/added body noise rules).
func (k strictKnown) canonicalBusinessBucketKey(v interface{}, rel, risk string, volatile map[string]volatileFieldFlags, depth int) (string, bool) {
	if depth > maxArrayOrderDepth {
		return "", false
	}
	if flags := volatile[rel]; flags != 0 && isScalar(v) {
		if flags&volatileScalar != 0 {
			return "V", true
		}
		if flags&volatileTypedScalar != 0 {
			return "V:" + string(jsonKind(v)), true
		}
	}
	if risk != "" && (k.n.body.Covers(risk, scalarText(v), isScalar(v)) || k.n.body.CoversAdded(risk)) {
		return "V", true
	}
	switch t := v.(type) {
	case nil:
		return "N", true
	case bool:
		if t {
			return "B1", true
		}
		return "B0", true
	case json.Number:
		s := t.String()
		if len(s) <= 64 && !hasLargeExponent(s) {
			if r, ok := new(big.Rat).SetString(s); ok {
				return "D:" + r.RatString(), true
			}
		}
		return "D:" + s, true
	case string:
		b, _ := json.Marshal(t)
		return "S:" + string(b), true
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for key := range t {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteString("O{")
		wrote := 0
		for _, key := range keys {
			cRel := key
			if rel != "" {
				cRel = rel + "." + key
			}
			cRisk := key
			if risk != "" {
				cRisk = risk + "." + key
			}
			// Omit optional/added noisy, unguarded redacted, or env-emptied
			// keys from the bucket key so presence differences on excused
			// fields still land in the same bucket; jsonMatchArrayUnordered
			// verifies exact presence rules per pair.
			if volatile[cRel]&volatileOmitKey != 0 || k.n.body.Covers(cRisk, "", false) || k.n.body.CoversAdded(cRisk) {
				continue
			}
			vk, ok := k.canonicalBusinessBucketKey(t[key], cRel, cRisk, volatile, depth+1)
			if !ok {
				return "", false
			}
			if wrote > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(key)
			sb.Write(kb)
			sb.WriteByte(':')
			sb.WriteString(vk)
			wrote++
		}
		sb.WriteByte('}')
		return sb.String(), true
	case []interface{}:
		elems := make([]string, len(t))
		for i, e := range t {
			ek, ok := k.canonicalBusinessBucketKey(e, rel+"[]", risk+"[]", volatile, depth+1)
			if !ok {
				return "", false
			}
			elems[i] = ek
		}
		sort.Strings(elems)
		var sb strings.Builder
		sb.WriteString("A[")
		for i, ek := range elems {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(ek)
		}
		sb.WriteByte(']')
		return sb.String(), true
	default:
		return "", false
	}
}

// matchBucketsVerified partitions remRec and remLive by their non-volatile
// business key in O(n) and verifies EVERY matched (rec, live) pair through the
// full jsonMatchArrayUnordered checker (never skipping guards, redaction,
// clock bars, envrewrite, or container structure).
func (k strictKnown) matchBucketsVerified(rv, lv []interface{}, remRec, remLive []int, exact, risk, shape string, learned bool, depth int, st *arrayOrderState) bool {
	if len(remRec) != len(remLive) {
		return false
	}
	elemRisk := risk + "[]"
	elemShape := shape + "[]"
	volatile := k.collectVolatileElemPaths(rv, remRec, exact, elemRisk, learned, depth)

	recBuckets := make(map[string][]int, len(remRec))
	liveBuckets := make(map[string][]int, len(remLive))
	var bucketOrder []string
	for _, rIdx := range remRec {
		bk, ok := k.canonicalBusinessBucketKey(rv[rIdx], "", elemRisk, volatile, depth)
		if !ok {
			return false
		}
		if _, exists := recBuckets[bk]; !exists {
			bucketOrder = append(bucketOrder, bk)
		}
		recBuckets[bk] = append(recBuckets[bk], rIdx)
	}
	for _, lIdx := range remLive {
		bk, ok := k.canonicalBusinessBucketKey(lv[lIdx], "", elemRisk, volatile, depth)
		if !ok {
			return false
		}
		liveBuckets[bk] = append(liveBuckets[bk], lIdx)
	}
	if len(recBuckets) != len(liveBuckets) {
		return false
	}
	for _, bk := range bucketOrder {
		rb := recBuckets[bk]
		lb := liveBuckets[bk]
		if len(rb) != len(lb) {
			return false
		}
		if len(rb) == 1 {
			rIdx, lIdx := rb[0], lb[0]
			elemExact := exact + "[" + strconv.Itoa(rIdx) + "]"
			if !k.jsonMatchArrayUnordered(rv[rIdx], lv[lIdx], elemExact, elemRisk, elemShape, learned, depth, st) {
				return false
			}
			continue
		}
		if len(rb)*len(lb) <= maxArrayOrderBipartitePairs {
			localSt := arrayOrderState{bipartiteBudget: maxArrayOrderBipartitePairs, reorderedField: st.reorderedField}
			if !k.kuhnVerifyBucket(rv, lv, rb, lb, exact, elemRisk, elemShape, learned, depth, &localSt) {
				return false
			}
			continue
		}
		// Large bucket of elements sharing identical non-volatile business
		// fields: verify each pair directly via jsonMatchArrayUnordered.
		for i := range rb {
			rIdx, lIdx := rb[i], lb[i]
			elemExact := exact + "[" + strconv.Itoa(rIdx) + "]"
			if !k.jsonMatchArrayUnordered(rv[rIdx], lv[lIdx], elemExact, elemRisk, elemShape, learned, depth, st) {
				return false
			}
		}
	}
	return true
}

func (k strictKnown) kuhnVerifyBucket(rv, lv []interface{}, rb, lb []int, exact, elemRisk, elemShape string, learned bool, depth int, st *arrayOrderState) bool {
	m := len(rb)
	adj := make([][]int, m)
	for ri, rIdx := range rb {
		elemExact := exact + "[" + strconv.Itoa(rIdx) + "]"
		for li, lIdx := range lb {
			if !st.stepBipartite() {
				return false
			}
			if k.jsonMatchArrayUnordered(rv[rIdx], lv[lIdx], elemExact, elemRisk, elemShape, learned, depth, st) {
				adj[ri] = append(adj[ri], li)
			}
		}
		if len(adj[ri]) == 0 {
			return false
		}
	}
	matchL := make([]int, m)
	for i := range matchL {
		matchL[i] = -1
	}
	var dfs func(u int, visited []bool) bool
	dfs = func(u int, visited []bool) bool {
		if !st.stepBipartite() {
			return false
		}
		for _, v := range adj[u] {
			if visited[v] {
				continue
			}
			visited[v] = true
			if matchL[v] == -1 || dfs(matchL[v], visited) {
				matchL[v] = u
				return true
			}
		}
		return false
	}
	for u := 0; u < m; u++ {
		visited := make([]bool, m)
		if !dfs(u, visited) {
			return false
		}
	}
	return true
}

// jsonArrayBipartiteMatch finds a 1-to-1 bijection between rv and lv when body
// noise/redaction/envrewrite/clocks are active, pairing exact canonical
// elements first, using bounded Kuhn DFS on small remainders, and falling back
// to O(n) business-field bucketing with full jsonMatchArrayUnordered
// verification when the quadratic remainder exceeds maxArrayOrderBipartitePairs.
func (k strictKnown) jsonArrayBipartiteMatch(rv, lv []interface{}, exact, risk, shape string, learned bool, depth int, st *arrayOrderState) bool {
	n := len(rv)
	// First pair identical canonical elements greedily to shrink the bipartite graph.
	liveByKey := make(map[string][]int, n)
	liveUsed := make([]bool, n)
	var remRec []int
	for j := range lv {
		if key, ok := canonicalOrderFreeKey(lv[j], depth); ok {
			liveByKey[key] = append(liveByKey[key], j)
		}
	}
	for i := range rv {
		if key, ok := canonicalOrderFreeKey(rv[i], depth); ok {
			if q := liveByKey[key]; len(q) > 0 {
				liveUsed[q[0]] = true
				liveByKey[key] = q[1:]
				continue
			}
		}
		remRec = append(remRec, i)
	}
	var remLive []int
	for j := range lv {
		if !liveUsed[j] {
			remLive = append(remLive, j)
		}
	}
	if len(remRec) == 0 {
		return true
	}
	// When quadratic matching exceeds the deterministic pair bound, bucket by
	// non-volatile business fields and verify every pair with full
	// jsonMatchArrayUnordered instead of refusing.
	if len(remRec)*len(remLive) > maxArrayOrderBipartitePairs {
		return k.matchBucketsVerified(rv, lv, remRec, remLive, exact, risk, shape, learned, depth, st)
	}
	elemRisk := risk + "[]"
	elemShape := shape + "[]"
	if k.kuhnVerifyBucket(rv, lv, remRec, remLive, exact, elemRisk, elemShape, learned, depth, st) {
		return true
	}
	if st.bipartiteBudget <= 0 {
		return k.matchBucketsVerified(rv, lv, remRec, remLive, exact, risk, shape, learned, depth, st)
	}
	return false
}

// strictServeArrayOrderFits claims the winning recording from a unique (or
// all-same-request) JSON array-order fit and emits at most one Info notice per
// set naming only the reordered field shape (never values).
func (h *HTTP) strictServeArrayOrderFits(ctx context.Context, input *req, live destination, fits []*models.Mock, arrayField string, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	fits = filterHTTPMayServeCandidates(ctx, mockDb, input, fits, fits)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	fits, outsidePins := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, _, _ = h.filterLoginWallFits(ctx, input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
	member := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		liveDoc, lOK := input.decodedJSON()
		if !lOK {
			return false
		}
		_, ok := strictArrayOrderMatchesMock(ctx, input, live, liveDoc, m, n)
		return ok && httpFinalMayServe(ctx, mockDb, input, m, nil)
	}
	picked, commit, answered := h.strictCursorPickURL(fits, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == "GET" || input.method == "HEAD") && !mockHasDifferingLoginHeader(input, picked, n) {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, nil, nil)
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, true, nil
	}
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
	if commit != nil {
		commit()
	}
	commitOutsideClockPinForServed(mockDb, outsidePins, picked)
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	h.emitArrayOrderNoticeOnce(mockDb, input, served, arrayField)
	return served, nil, false, nil
}

// emitArrayOrderNoticeOnce emits at most one Info notice per set when a
// recording is served via JSON array-order unique-fit (naming the field shape
// only, never request values). Dry-match / moved heldScope stores return nil
// from headerPreferencePairsFor and emit nothing.
func (h *HTTP) emitArrayOrderNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock, field string) {
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	route := noticeRouteKey(input, served)
	if pairs == nil || !pairs.EmitNoticeOnce("array_order:"+route) {
		return
	}
	h.Logger.Info("http: served recording with JSON array in another order",
		zap.String("route", route),
		zap.String("field", field))
}

// hasLargeExponent rejects scientific-notation numbers whose exponent could
// cause big.Rat.SetString to allocate unbounded memory (e.g. 1e9999999).
func hasLargeExponent(s string) bool {
	idx := strings.IndexAny(s, "eE")
	if idx < 0 {
		return false
	}
	exp := s[idx+1:]
	if len(exp) > 0 && (exp[0] == '+' || exp[0] == '-') {
		exp = exp[1:]
	}
	exp = strings.TrimLeft(exp, "0")
	return len(exp) > 4
}
