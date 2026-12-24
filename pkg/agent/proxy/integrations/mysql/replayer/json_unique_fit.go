package replayer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	// maxJSONParamBytes bounds single JSON parameter/literal parsing so giant
	// blobs never consume unbounded memory during key-order comparison.
	maxJSONParamBytes = 1 << 20
	// maxJSONParamDepth bounds recursive JSON comparison depth.
	maxJSONParamDepth = 64
	// maxUniqueFitCandidates bounds the number of drifted same-statement
	// candidates examined for JSON key-order or dynamicval unique-fit matching.
	maxUniqueFitCandidates = 512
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
	return sameJSONStringValueWith(recStr, liveStr, nil)
}

// sameJSONStringValueWith compares two JSON object/array strings structurally,
// optionally invoking leafExcuse("json:"+key, recVal, liveVal) on differing
// scalar leaves (both strings or both numbers).
func sameJSONStringValueWith(recStr, liveStr string, leafExcuse func(fieldPath, recVal, liveVal string) bool) bool {
	if len(recStr) > maxJSONParamBytes || len(liveStr) > maxJSONParamBytes {
		return false
	}
	if !isJSONContainerString(recStr) || !isJSONContainerString(liveStr) {
		return false
	}
	rv, ok := decodeStrictJSONContainer(recStr)
	if !ok {
		return false
	}
	lv, ok := decodeStrictJSONContainer(liveStr)
	if !ok {
		return false
	}
	return sameJSONValue(rv, lv, "", 0, leafExcuse)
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

func sameJSONValue(a, b any, key string, depth int, leafExcuse func(fieldPath, recVal, liveVal string) bool) bool {
	if depth > maxJSONParamDepth {
		return false
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, valA := range av {
			valB, exists := bv[k]
			if !exists || !sameJSONValue(valA, valB, k, depth+1, leafExcuse) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !sameJSONValue(av[i], bv[i], key, depth+1, leafExcuse) {
				return false
			}
		}
		return true
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		if sameJSONNumber(string(av), string(bv)) {
			return true
		}
		if leafExcuse != nil {
			return leafExcuse("json:"+key, string(av), string(bv))
		}
		return false
	case string:
		bv, ok := b.(string)
		if !ok {
			return false
		}
		if av == bv {
			return true
		}
		if leafExcuse != nil {
			return leafExcuse("json:"+key, av, bv)
		}
		return false
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case nil:
		return b == nil
	default:
		return false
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

// extractStringForJSONOrDynamic extracts a comparable string from a parameter
// or literal value. Plain strings are returned directly; binary "$bin"
// envelopes (such as MYSQL_TYPE_JSON / MYSQL_TYPE_BLOB sent as []byte) are
// base64-decoded when the drifted path points at the "$bin" leaf.
func extractStringValue(v any, isBinLeaf bool) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	if !isBinLeaf {
		return s, true
	}
	if len(s) > base64.StdEncoding.EncodedLen(maxJSONParamBytes) {
		return "", false
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// isExcusedValuePath reports whether fullPath refers to a user value field
// (EXECUTE parameter value, COM_QUERY inline literal, or read query attribute)
// eligible for JSON key-order or dynamicval value excusal. Structural fields
// (type, unsigned, name, query.template) are never excused.
func isExcusedValuePath(fullPath string) (isBin bool, ok bool) {
	if strings.HasPrefix(fullPath, "body.query.literals.") {
		return false, true
	}
	if strings.HasPrefix(fullPath, "body.parameters.") {
		if strings.HasSuffix(fullPath, ".value") {
			return false, true
		}
		if strings.HasSuffix(fullPath, ".value.$bin") {
			return true, true
		}
		if strings.HasSuffix(fullPath, ".value.$ts") {
			return false, true
		}
		return false, false
	}
	if strings.HasPrefix(fullPath, "body.attributes.") {
		if strings.HasSuffix(fullPath, ".value") || strings.HasSuffix(fullPath, ".value.$ts") {
			return false, true
		}
		if strings.HasSuffix(fullPath, ".value.$bin") {
			return true, true
		}
		return false, false
	}
	return false, false
}

// allowsExcusedDrift reports whether every drifted field of mock (under
// strictGate.compare) is a value field excused by either JSON key-order
// equivalence (when allowJSON is true) or extraExcuse (e.g. dynamicval).
// Missing fields, extra fields, type changes, or structural template changes
// are NEVER excused.
func (g *strictGate) allowsExcusedDrift(mock *models.Mock, verdicts *map[*models.Mock]gateVerdict, leftOut []string, allowJSON bool, extraExcuse func(fieldPath, recVal, liveVal string) bool) bool {
	if !g.hasLiveBody() || mock == nil {
		return false
	}
	// Ensure strict comparison ran so v.drift is populated.
	if g.compare(g.strictEngine(), verdicts, mock, leftOut...) {
		return true
	}
	v, ok := (*verdicts)[mock]
	if !ok || len(v.drift) == 0 {
		return false
	}
	recBytes, recOK := g.recordedBody(mock)
	liveBytes, liveOK := g.bodyFor(mock)
	if !recOK || !liveOK {
		return false
	}
	recMap, ok := decodeJSONBodyMap(recBytes)
	if !ok {
		return false
	}
	liveMap, ok := decodeJSONBodyMap(liveBytes)
	if !ok {
		return false
	}
	for path := range v.drift {
		isBin, eligible := isExcusedValuePath(path)
		if !eligible {
			return false
		}
		rv, rFound := lookupJSONBodyPath(recMap, path)
		lv, lFound := lookupJSONBodyPath(liveMap, path)
		if !rFound || !lFound {
			return false
		}
		// Require matching value string/number representation (never excuse
		// null vs string, object vs string, or bool vs string).
		rs, rStr := extractStringValue(rv, isBin)
		ls, lStr := extractStringValue(lv, isBin)
		if !rStr || !lStr {
			// Also allow numeric JSONNumber values for dynamicval (e.g.
			// carried last_insert_id / sequence ids in EXECUTE integer params).
			rn, rNum := rv.(json.Number)
			ln, lNum := lv.(json.Number)
			if !rNum || !lNum || extraExcuse == nil {
				return false
			}
			if !extraExcuse(path, string(rn), string(ln)) {
				return false
			}
			continue
		}
		if allowJSON && sameJSONStringValueWith(rs, ls, extraExcuse) {
			continue
		}
		if extraExcuse != nil && extraExcuse(path, rs, ls) {
			continue
		}
		return false
	}
	return true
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
	ba, ea := json.Marshal(ra.Message)
	bb, eb := json.Marshal(rb.Message)
	if ea != nil || eb != nil {
		return false
	}
	return bytes.Equal(ba, bb) && ra.StoredQuery() == rb.StoredQuery()
}
