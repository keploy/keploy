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

// maxArrayOrderWork bounds deterministic work per candidate during JSON
// array-order unique-fit comparison (no wall-clock limits).
const maxArrayOrderWork = 8192

// strictArrayOrderUniqueFits runs ONLY after the normal strict pass finds zero
// fits (miss). It searches unused recordings in pool whose request head
// (method, destination, path, query, headers) matches strictly and whose JSON
// body matches live when JSON array elements are compared without order.
//
// A match is returned ONLY when:
//   - exactly ONE unused recording fits in the active tier (open test's own
//     recordings first, else pool), OR
//   - every fitting unused recording in the active tier is the SAME recorded
//     request (for example repeated recordings of one POST call), in which
//     case they are returned in recorded order.
//
// When two or more distinct recorded requests fit, strictArrayOrderUniqueFits
// refuses (returns ok=false) so ambiguous recordings never answer the wrong
// call.
func strictArrayOrderUniqueFits(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, n strictNoise) (fits []*models.Mock, reorderedField string, ok bool, err error) {
	if input == nil || len(input.body) == 0 || !bytes.Contains(input.body, []byte{'['}) {
		return nil, "", false, nil
	}
	liveDoc, lOK := decodeJSONDoc(input.body)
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
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			cand = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !cand {
			continue
		}
		field, matched := strictArrayOrderMatchesMock(ctx, input, live, liveDoc, m, n)
		if !matched {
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
	// Same host always comes first: narrow to same-host fits whenever any exist
	// so two recordings for different hosts on the same path do not falsely
	// collide as ambiguous.
	if sameHost, _ := partitionByDest(active, live); len(sameHost) > 0 {
		active = sameHost
	}
	if len(active) > 1 && !allSameRecordedHTTPRequest(active) {
		return nil, "", false, nil
	}
	if activeField == "" {
		activeField = "body"
	}
	return active, activeField, true, nil
}

// allSameRecordedHTTPRequest reports whether every mock in fits represents the
// exact same recorded HTTP request (same method, URL, semantic headers, and
// body bytes). Used to allow repeated recordings of the same call under the
// "one fit, or all fits are the same request" rule while refusing distinct
// ambiguous recordings.
func allSameRecordedHTTPRequest(fits []*models.Mock) bool {
	if len(fits) <= 1 {
		return true
	}
	ref := fits[0].Spec.HTTPReq
	if ref == nil {
		return false
	}
	refRecBody := recordedBody(ref)
	for _, m := range fits[1:] {
		r := m.Spec.HTTPReq
		if r == nil {
			return false
		}
		if r.Method != ref.Method || r.URL != ref.URL {
			return false
		}
		if !bytes.Equal(recordedBody(r), refRecBody) {
			return false
		}
		if !sameRecordedRequestHeaders(ref.Header, r.Header) {
			return false
		}
	}
	return true
}

func sameRecordedRequestHeaders(a, b map[string]string) bool {
	norm := func(h map[string]string) map[string]string {
		out := make(map[string]string, 4)
		for _, k := range sortedStringKeys(h) {
			lk := strings.ToLower(k)
			if !models.IsRequestMeaningHeader(lk) {
				continue
			}
			if _, dup := out[lk]; !dup {
				out[lk] = h[k]
			}
		}
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for k, v := range na {
		bv, ok := nb[k]
		if !ok || !models.RequestMeaningHeaderEqual(k, v, bv) {
			return false
		}
	}
	return true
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
	recDoc, rOK := decodeJSONDoc(rec)
	if !rOK {
		return "", false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	st := arrayOrderState{budget: maxArrayOrderWork}
	if !k.jsonMatchArrayUnordered(recDoc, liveDoc, "body", "", "body", false, &st) {
		return "", false
	}
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return "", false
	}
	return st.reorderedField, true
}

type arrayOrderState struct {
	budget         int
	reorderedField string
}

func (s *arrayOrderState) step() bool {
	if s.budget <= 0 {
		return false
	}
	s.budget--
	return true
}

func (k strictKnown) jsonHasBodyExcusal() bool {
	return len(k.learned) > 0 || len(k.but) > 0 || len(k.clocks) > 0 || len(k.declared) > 0 ||
		!k.n.body.Empty() || k.values != nil || envrewrite.Active(k.envCtx)
}

func (k strictKnown) jsonMatchArrayUnordered(r, l interface{}, exact, risk, shape string, learned bool, st *arrayOrderState) bool {
	if !st.step() {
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
			if !k.jsonMatchArrayUnordered(rc, lc, exact+"."+key, childRisk, childShape, learned, st) {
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
			if !k.jsonMatchArrayUnordered(rv[i], lv[i], exact+"["+strconv.Itoa(i)+"]", risk+"[]", shape+"[]", learned, st) {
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
			return canonicalMultisetEqual(rv, lv, st)
		}
		return k.jsonArrayBipartiteMatch(rv, lv, exact, risk, shape, learned, st)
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
func canonicalMultisetEqual(rv, lv []interface{}, st *arrayOrderState) bool {
	if len(rv) != len(lv) {
		return false
	}
	rk := make([]string, len(rv))
	lk := make([]string, len(lv))
	for i := range rv {
		var ok bool
		if rk[i], ok = canonicalOrderFreeKey(rv[i], st); !ok {
			return false
		}
		if lk[i], ok = canonicalOrderFreeKey(lv[i], st); !ok {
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

func canonicalOrderFreeKey(v interface{}, st *arrayOrderState) (string, bool) {
	if !st.step() {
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
			vk, ok := canonicalOrderFreeKey(t[k], st)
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
			ek, ok := canonicalOrderFreeKey(e, st)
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

// jsonArrayBipartiteMatch finds a 1-to-1 bijection between rv and lv when body
// noise/redaction/envrewrite/clocks are active, pairing exact canonical
// elements first and using bounded Kuhn DFS on the remainder.
func (k strictKnown) jsonArrayBipartiteMatch(rv, lv []interface{}, exact, risk, shape string, learned bool, st *arrayOrderState) bool {
	n := len(rv)
	// First pair identical canonical elements greedily to shrink the bipartite graph.
	liveByKey := make(map[string][]int, n)
	liveUsed := make([]bool, n)
	var remRec []int
	for j := range lv {
		if key, ok := canonicalOrderFreeKey(lv[j], st); ok {
			liveByKey[key] = append(liveByKey[key], j)
		}
	}
	for i := range rv {
		if key, ok := canonicalOrderFreeKey(rv[i], st); ok {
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
	// Cap remaining quadratic bipartite match deterministically.
	if len(remRec)*len(remLive) > maxArrayOrderWork {
		return false
	}
	m := len(remRec)
	adj := make([][]int, m)
	for ri, rIdx := range remRec {
		elemExact := exact + "[" + strconv.Itoa(rIdx) + "]"
		for li, lIdx := range remLive {
			if !st.step() {
				return false
			}
			if k.jsonMatchArrayUnordered(rv[rIdx], lv[lIdx], elemExact, risk+"[]", shape+"[]", learned, st) {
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
		if !st.step() {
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

// strictServeArrayOrderFits claims the winning recording from a unique (or
// all-same-request) JSON array-order fit and emits at most one Info notice per
// set naming only the reordered field shape (never values).
func (h *HTTP) strictServeArrayOrderFits(ctx context.Context, input *req, live destination, fits []*models.Mock, arrayField string, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	member := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		liveDoc, lOK := decodeJSONDoc(input.body)
		if !lOK {
			return false
		}
		_, ok := strictArrayOrderMatchesMock(ctx, input, live, liveDoc, m, n)
		return ok
	}
	picked, commit, answered := h.strictCursorPick(fits, own, mockDb, statefulMocks, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() {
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
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	h.emitArrayOrderNoticeOnce(mockDb, arrayField)
	return served, nil, false, nil
}

// emitArrayOrderNoticeOnce emits at most one Info notice per set when a
// recording is served via JSON array-order unique-fit (naming the field shape
// only, never request values). Dry-match / moved heldScope stores return nil
// from headerPreferencePairsFor and emit nothing.
func (h *HTTP) emitArrayOrderNoticeOnce(mockDb integrations.MockMemDb, field string) {
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	if pairs == nil || !pairs.EmitNoticeOnce("array_order") {
		return
	}
	h.Logger.Info("http: served recording with JSON array in another order",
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
