package replay

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"go.keploy.io/server/v3/pkg/models"
)

// recordedTestResp holds the structured leaf values and scalar tokens extracted
// strictly from a test case's RECORDED response (HTTP or gRPC). Live replay
// responses are NEVER read here, so a regression can never pick an answer that
// hides it.
type recordedTestResp struct {
	byKey   map[string]map[string]bool
	allVals map[string]bool
	rawText string
	tokens  map[string]bool
}

type mockAnswerValues struct {
	byKey   map[string]map[string]bool
	allVals map[string]bool
	rawText string
	tokens  map[string]bool
}

func (sp *sharePlan) setRecordedResponses(testCases []*models.TestCase) {
	if sp == nil {
		return
	}
	resps := make(map[string]recordedTestResp, len(testCases))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		resps[tc.Name] = extractTestResponseValues(tc)
	}
	sp.recordedResp = resps
}

func extractTestResponseValues(tc *models.TestCase) recordedTestResp {
	out := recordedTestResp{
		byKey:   map[string]map[string]bool{},
		allVals: map[string]bool{},
		tokens:  map[string]bool{},
	}
	var parts []string
	switch tc.Kind {
	case models.GRPC_EXPORT:
		if tc.GrpcResp.Body.DecodedData != "" {
			body := tc.GrpcResp.Body.DecodedData
			parts = append(parts, body)
			collectJSONLeaves(body, out.byKey, out.allVals)
		}
		for k, v := range tc.GrpcResp.Headers.OrdinaryHeaders {
			addLeafVal(out.byKey, out.allVals, strings.ToLower(k), v)
			parts = append(parts, v)
		}
	default:
		body := tc.HTTPResp.EffectiveBody()
		if body != "" {
			parts = append(parts, body)
			collectJSONLeaves(body, out.byKey, out.allVals)
		}
		for k, v := range tc.HTTPResp.Header {
			lk := strings.ToLower(k)
			if lk == "date" || lk == "content-length" || lk == "content-type" || lk == "connection" || lk == "keep-alive" {
				continue
			}
			addLeafVal(out.byKey, out.allVals, lk, v)
			parts = append(parts, v)
		}
	}
	out.rawText = strings.Join(parts, "\n")
	for _, tok := range extractAnswerTokens(out.rawText) {
		out.tokens[tok] = true
	}
	return out
}

func extractMockAnswerValues(m *models.Mock, keys models.ConcurrentKeys) mockAnswerValues {
	out := mockAnswerValues{
		byKey:   map[string]map[string]bool{},
		allVals: map[string]bool{},
		tokens:  map[string]bool{},
	}
	if m == nil {
		return out
	}
	var parts []string
	if m.Spec.HTTPResp != nil {
		body := m.Spec.HTTPResp.EffectiveBody()
		if body != "" {
			parts = append(parts, body)
			collectJSONLeaves(body, out.byKey, out.allVals)
		}
		for k, v := range m.Spec.HTTPResp.Header {
			lk := strings.ToLower(k)
			if lk == "date" || lk == "content-length" || lk == "content-type" {
				continue
			}
			addLeafVal(out.byKey, out.allVals, lk, v)
			parts = append(parts, v)
		}
	}
	for _, mr := range m.Spec.MongoResponses {
		switch msg := mr.Message.(type) {
		case *models.MongoOpMessage:
			for _, sec := range msg.Sections {
				parts = append(parts, sec)
				collectEmbeddedJSONLeaves(sec, out.byKey, out.allVals)
			}
		case *models.MongoOpReply:
			for _, doc := range msg.Documents {
				parts = append(parts, doc)
				collectEmbeddedJSONLeaves(doc, out.byKey, out.allVals)
			}
		}
	}
	if m.Spec.PostgresV3 != nil && m.Spec.PostgresV3.Query != nil && m.Spec.PostgresV3.Query.Response != nil {
		resp := m.Spec.PostgresV3.Query.Response
		for _, row := range resp.Rows {
			for idx, cell := range row {
				val, ok := scalarString(cell.Value)
				if !ok || val == "" {
					continue
				}
				colName := ""
				if idx < len(resp.RowDescription) {
					colName = strings.ToLower(resp.RowDescription[idx].Name)
				}
				if colName != "" {
					addLeafVal(out.byKey, out.allVals, colName, val)
				} else {
					out.allVals[val] = true
				}
				parts = append(parts, val)
				collectJSONLeaves(val, out.byKey, out.allVals)
			}
		}
	}
	for _, g := range m.Spec.GenericResponses {
		if g.Message != nil && g.Message[0].Data != "" {
			parts = append(parts, g.Message[0].Data)
			collectJSONLeaves(g.Message[0].Data, out.byKey, out.allVals)
		}
	}
	if len(parts) == 0 && keys.Answer != nil {
		if ans, ok := keys.Answer(m, nil); ok && ans != "" {
			parts = append(parts, ans)
			collectJSONLeaves(ans, out.byKey, out.allVals)
			out.allVals[ans] = true
		}
	}
	out.rawText = strings.Join(parts, "\n")
	for _, tok := range extractAnswerTokens(out.rawText) {
		out.tokens[tok] = true
	}
	return out
}

func addLeafVal(byKey map[string]map[string]bool, allVals map[string]bool, key, val string) {
	if val == "" {
		return
	}
	lk := strings.ToLower(key)
	if lk != "" {
		if byKey[lk] == nil {
			byKey[lk] = map[string]bool{}
		}
		byKey[lk][val] = true
	}
	allVals[val] = true
}

func collectJSONLeaves(raw string, byKey map[string]map[string]bool, allVals map[string]bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return
	}
	var doc any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return
	}
	walkJSONLeaves("", doc, byKey, allVals)
}

// collectEmbeddedJSONLeaves parses JSON objects embedded inside MongoDB
// SectionSingle / SectionSequence strings (e.g. "{ SectionSingle msg: { ... } }").
func collectEmbeddedJSONLeaves(s string, byKey map[string]map[string]bool, allVals map[string]bool) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 0 {
		return
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		var doc any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&doc); err == nil {
			walkJSONLeaves("", doc, byKey, allVals)
			return
		}
	}
	// Find embedded JSON objects/arrays after ':' markers (e.g. "msg: {...}", "msgs: [...]").
	for i := 0; i < len(s); i++ {
		if s[i] != '{' && s[i] != '[' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(s[i:]))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err == nil {
			walkJSONLeaves("", doc, byKey, allVals)
			off := int(dec.InputOffset())
			if off > 0 {
				i += off - 1
			}
		}
	}
}

// unwrapExtendedJSON extracts the scalar string value of MongoDB extended JSON
// wrappers like {"$numberInt":"1"}, {"$numberLong":"1"}, {"$numberDouble":"1.0"},
// {"$oid":"..."}, {"$date":{"$numberLong":"..."}}, or {"$numberDecimal":"..."}.
func unwrapExtendedJSON(m map[string]any) (string, bool) {
	if len(m) != 1 {
		return "", false
	}
	for k, v := range m {
		switch k {
		case "$numberInt", "$numberLong", "$numberDouble", "$numberDecimal", "$oid":
			if s, ok := scalarString(v); ok {
				return s, true
			}
		case "$date":
			if s, ok := scalarString(v); ok {
				return s, true
			}
			if inner, ok := v.(map[string]any); ok {
				return unwrapExtendedJSON(inner)
			}
		}
	}
	return "", false
}

func scalarString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, x != ""
	case json.Number:
		return x.String(), true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		return "", false
	}
}

func walkJSONLeaves(key string, v any, byKey map[string]map[string]bool, allVals map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if unwrapped, ok := unwrapExtendedJSON(x); ok {
			addLeafVal(byKey, allVals, key, unwrapped)
			return
		}
		for k, val := range x {
			walkJSONLeaves(k, val, byKey, allVals)
		}
	case []any:
		for _, elem := range x {
			walkJSONLeaves(key, elem, byKey, allVals)
		}
	default:
		if s, ok := scalarString(v); ok {
			addLeafVal(byKey, allVals, key, s)
		}
	}
}

func extractAnswerTokens(s string) []string {
	var out []string
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			out = append(out, s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

// pairClassFromRecording attempts to uniquely pair each mock in class with a
// test in tests using ONLY the recorded mock answers and the tests' recorded
// responses (never live responses). Returns (pairing, true) iff there is
// exactly ONE consistent bijection between class and tests.
func pairClassFromRecording(class []string, tests []string, info map[string]*shareInfo, recResp map[string]recordedTestResp) (map[string]string, bool) {
	n := len(class)
	if n < 2 || len(tests) != n || len(recResp) == 0 {
		return nil, false
	}
	ans := make([]mockAnswerValues, n)
	for i, name := range class {
		in := info[name]
		if in == nil || in.mock == nil {
			return nil, false
		}
		ans[i] = extractMockAnswerValues(in.mock, in.keys)
	}
	resps := make([]recordedTestResp, n)
	for j, t := range tests {
		r, ok := recResp[t]
		if !ok || (len(r.byKey) == 0 && len(r.allVals) == 0 && len(r.tokens) == 0) {
			return nil, false
		}
		resps[j] = r
	}

	// Collect keys whose values differ across the mocks in class.
	allKeys := map[string]bool{}
	for _, a := range ans {
		for k := range a.byKey {
			allKeys[k] = true
		}
	}
	diffKeys := map[string]bool{}
	for k := range allKeys {
		// Compare value sets across all mocks in class; if not all identical, k differentiates.
		first := valueSetKey(ans[0].byKey[k])
		for i := 1; i < n; i++ {
			if valueSetKey(ans[i].byKey[k]) != first {
				diffKeys[k] = true
				break
			}
		}
	}

	// For each mock i, find values in allVals / tokens that are NOT present in
	// every mock of class (distinguishing values).
	commonVals := map[string]int{}
	for _, a := range ans {
		for v := range a.allVals {
			commonVals[v]++
		}
	}
	distVals := make([]map[string]bool, n)
	for i, a := range ans {
		distVals[i] = map[string]bool{}
		for v := range a.allVals {
			if commonVals[v] < n {
				distVals[i][v] = true
			}
		}
	}
	// All values across all mocks for each differentiating key, so we can detect
	// contradictions (test response holds another mock's value for key k).
	compat := make([][]bool, n)
	for i := 0; i < n; i++ {
		compat[i] = make([]bool, n)
		for j := 0; j < n; j++ {
			compat[i][j] = mockCompatibleWithRecordedResp(ans[i], distVals[i], diffKeys, resps[j], ans, i)
		}
	}

	// Count perfect matchings (bijections mock i -> test j), stopping at 2.
	usedTest := make([]bool, n)
	cur := make([]int, n)
	var found []int
	matchings := 0
	var dfs func(i int)
	dfs = func(i int) {
		if matchings >= 2 {
			return
		}
		if i == n {
			matchings++
			if matchings == 1 {
				found = append([]int(nil), cur...)
			}
			return
		}
		for j := 0; j < n; j++ {
			if usedTest[j] || !compat[i][j] {
				continue
			}
			usedTest[j] = true
			cur[i] = j
			dfs(i + 1)
			usedTest[j] = false
			if matchings >= 2 {
				return
			}
		}
	}
	dfs(0)
	if matchings != 1 {
		return nil, false
	}
	pairing := make(map[string]string, n)
	for i, name := range class {
		pairing[name] = tests[found[i]]
	}
	return pairing, true
}

func mockCompatibleWithRecordedResp(a mockAnswerValues, distVals map[string]bool, diffKeys map[string]bool, r recordedTestResp, allAns []mockAnswerValues, selfIdx int) bool {
	// 1. Check differentiating keys shared with the test's recorded response.
	matchedKey := false
	for k := range diffKeys {
		respVals := r.byKey[k]
		if len(respVals) == 0 {
			continue
		}
		mockVals := a.byKey[k]
		if len(mockVals) == 0 {
			continue
		}
		// Does the response carry one of this mock's values at key k?
		hit := false
		for rv := range respVals {
			if mockVals[rv] {
				hit = true
				break
			}
		}
		if !hit {
			// Contradiction: response has key k with a value that does NOT match mock a.
			return false
		}
		matchedKey = true
	}
	if matchedKey {
		return true
	}

	// 2. Fallback: match distinguishing scalar values (e.g. when response renames
	// a field or embeds the value in plain text), requiring at least one
	// distinguishing value of mock a to appear in r and no other mock's
	// exclusive distinguishing value to contradict it.
	if len(distVals) == 0 {
		return false
	}
	matchedVal := false
	for v := range distVals {
		if r.allVals[v] || (len(v) >= 2 && r.tokens[v]) {
			matchedVal = true
			break
		}
	}
	if !matchedVal {
		return false
	}
	// Check whether r contains a value that belongs ONLY to another mock's
	// distinguishing set and not to self.
	for otherIdx, oa := range allAns {
		if otherIdx == selfIdx {
			continue
		}
		for v := range oa.allVals {
			if a.allVals[v] {
				continue
			}
			// Value v is absent from mock a; if it is unique to other mocks and
			// appears as a structured leaf in r, only reject when v is not also
			// present in a.
			if r.allVals[v] {
				return false
			}
		}
	}
	return true
}

func valueSetKey(m map[string]bool) string {
	if len(m) == 0 {
		return ""
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return fmt.Sprintf("%q", ks)
}
