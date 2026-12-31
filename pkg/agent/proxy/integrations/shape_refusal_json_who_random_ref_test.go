package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// refJSONNode preserves raw JSON structure without any size, depth, or
// duplicate-key cap so the reference walker sees every leaf and duplicate key.
type refJSONField struct {
	key string
	val any
}

type refJSONObj struct {
	fields []refJSONField
}

func refParseJSONUnlimited(raw []byte) (any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	v, ok := refDecodeValue(dec)
	if !ok {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

func refDecodeValue(dec *json.Decoder) (any, bool) {
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, true
	}
	switch delim {
	case '{':
		var obj refJSONObj
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, false
			}
			ks, ok := kt.(string)
			if !ok {
				return nil, false
			}
			val, ok := refDecodeValue(dec)
			if !ok {
				return nil, false
			}
			obj.fields = append(obj.fields, refJSONField{key: ks, val: val})
		}
		end, err := dec.Token()
		if err != nil || end != json.Delim('}') {
			return nil, false
		}
		return obj, true
	case '[':
		var arr []any
		for dec.More() {
			val, ok := refDecodeValue(dec)
			if !ok {
				return nil, false
			}
			arr = append(arr, val)
		}
		end, err := dec.Token()
		if err != nil || end != json.Delim(']') {
			return nil, false
		}
		return arr, true
	default:
		return nil, false
	}
}

type refWHOKey struct {
	field string
	value string
	who   bool
}

type refWHOResult struct {
	keys        map[refWHOKey]struct{}
	marks       map[string]struct{}
	mustUnknown bool
}

func refStripEmptyBrackets(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "[]", "")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	return strings.Trim(s, ".")
}

// refIsWHOValuePrefix requires a separator behind a pure-letter prefix word
// (e.g. "acc-", "acc_", "cust-"), never matching inside a UUID ("2ef5acc8-...",
// "9acc0aa7-...") or a pure hex run ("acc01234deadbeef").
func refIsWHOValuePrefix(val string) bool {
	s := strings.TrimSpace(val)
	if len(s) < 3 {
		return false
	}
	isHex := func(b byte) bool {
		return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
	}
	isPureHexRun := func(str string) bool {
		if len(str) == 0 {
			return false
		}
		for i := 0; i < len(str); i++ {
			if !isHex(str[i]) {
				return false
			}
		}
		return true
	}
	// Reject standard 8-4-4-4-12 UUIDs and pure hex strings.
	if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
		if isPureHexRun(s[0:8]) && isPureHexRun(s[9:13]) && isPureHexRun(s[14:18]) && isPureHexRun(s[19:23]) && isPureHexRun(s[24:36]) {
			return false
		}
	}
	if isPureHexRun(s) {
		return false
	}
	sepIdx := strings.IndexAny(s, "-_:/.")
	if sepIdx <= 0 || sepIdx+1 >= len(s) {
		return false
	}
	prefix := s[:sepIdx]
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return mocknoise.IsWHOValuePrefix(s)
}

// refWalkJSONWHO is a plain reference walker without any size, depth, or
// pair-field limit: marks and PII entries are matched via mocknoise.MaybeSamePlace
// and every leaf is visited.
func refWalkJSONWHO(raw []byte, opts JSONWHOExtractOptions) refWHOResult {
	out := refWHOResult{
		keys:  make(map[refWHOKey]struct{}),
		marks: make(map[string]struct{}),
	}
	extraKind := strings.ToLower(strings.TrimSpace(string(opts.MockKind)))
	piiRaw, hasWhole, piiTrunc := parseJSONWHOPIIFields(opts.PIIFieldsRaw, extraKind)
	if piiTrunc {
		out.mustUnknown = true
		return out
	}
	piiMarks := make([]string, 0, len(piiRaw))
	for _, e := range piiRaw {
		if hasWhole && (e == "pii" || e == "custom") {
			out.mustUnknown = true
			return out
		}
		if m := strings.TrimSpace(e); m != "" {
			piiMarks = append(piiMarks, m)
		}
	}
	explicitMarks := make([]string, 0, len(opts.MarkedFields))
	for m := range opts.MarkedFields {
		if im := strings.TrimSpace(m); im != "" {
			explicitMarks = append(explicitMarks, im)
		}
	}
	matchesAny := func(list []string, p string) bool {
		for _, m := range list {
			if mocknoise.MaybeSamePlace(m, p) {
				return true
			}
		}
		return false
	}

	record := func(path, leaf, val string, hintWHO, parentWHO, isBool bool) {
		p := refStripEmptyBrackets(path)
		if p == "" {
			return
		}
		if matchesAny(explicitMarks, path) {
			out.marks[p] = struct{}{}
			return
		}
		piiHit := matchesAny(piiMarks, path)
		who := hintWHO || piiHit
		if !who && !isBool && ((parentWHO && isJSONWHOChildLeaf(leaf)) || refIsWHOValuePrefix(val)) {
			who = true
		}
		if isBool && !piiHit {
			who = false
		}
		if val == "" {
			return
		}
		if isShapeRefusalRedactedPlaceholder(val) {
			if who || opts.IncludePlainNonWHO {
				out.marks[p] = struct{}{}
			}
			return
		}
		if !who && !opts.IncludePlainNonWHO {
			return
		}
		out.keys[refWHOKey{field: p, value: val, who: who}] = struct{}{}
	}

	var walk func(node any, path, leaf string, keyWHO, parentWHO bool) bool
	walk = func(node any, path, leaf string, keyWHO, parentWHO bool) bool {
		switch v := node.(type) {
		case nil:
			return true
		case refJSONObj:
			var pairFields, pairVals []string
			var sawNullVal, sawNonNullVal, pairConflict bool
			for _, f := range v.fields {
				nk := strings.ToLower(strings.TrimSpace(f.key))
				if nk == "" || strings.ContainsAny(nk, "*[]") {
					return false
				}
				cp := joinJSONWHOPath(path, nk)
				cWHO := mocknoise.IsWHOField(nk) || matchesAny(piiMarks, cp)
				switch nk {
				case "field", "name", "key":
					if s, ok := f.val.(string); ok {
						lv := strings.ToLower(strings.TrimSpace(s))
						if lv != "" {
							if strings.ContainsAny(lv, "*[]") {
								return false
							}
							cand := joinJSONWHOPath(path, lv)
							if mocknoise.IsWHOField(lv) || matchesAny(piiMarks, cand) {
								pairFields = append(pairFields, lv)
							}
						}
					}
				case "value", "val":
					switch pv := f.val.(type) {
					case nil:
						sawNullVal = true
					case string:
						sawNonNullVal = true
						if ts := strings.TrimSpace(pv); ts != "" {
							pairVals = append(pairVals, ts)
						}
					case json.Number:
						sawNonNullVal = true
						if ts := strings.TrimSpace(string(pv)); ts != "" {
							pairVals = append(pairVals, ts)
						}
					case bool:
						// booleans are never WHO filter values
					case []any:
						for _, elem := range pv {
							switch ev := elem.(type) {
							case nil:
								sawNullVal = true
							case string:
								sawNonNullVal = true
								if ts := strings.TrimSpace(ev); ts != "" {
									pairVals = append(pairVals, ts)
								}
							case json.Number:
								sawNonNullVal = true
								if ts := strings.TrimSpace(string(ev)); ts != "" {
									pairVals = append(pairVals, ts)
								}
							case bool:
							default:
								pairConflict = true
							}
						}
					default:
						pairConflict = true
					}
				}
				if !walk(f.val, cp, nk, cWHO, keyWHO) {
					return false
				}
			}
			if len(pairFields) > 0 && (len(pairVals) > 0 || pairConflict || (sawNullVal && sawNonNullVal)) {
				if pairConflict || (sawNullVal && sawNonNullVal) {
					out.mustUnknown = true
					return true
				}
				for _, pf := range pairFields {
					pp := joinJSONWHOPath(path, pf)
					for _, pv := range pairVals {
						record(pp, pf, pv, true, false, false)
					}
				}
			}
			return true
		case []any:
			for _, elem := range v {
				if !walk(elem, path, leaf, keyWHO, keyWHO) {
					return false
				}
			}
			return true
		case string:
			s := strings.TrimSpace(v)
			if (leaf == "messagebody" || leaf == "raw_body") && len(s) >= 2 && (s[0] == '{' || s[0] == '[') {
				inner, ok := refParseJSONUnlimited([]byte(s))
				if !ok {
					out.mustUnknown = true
					return true
				}
				return walk(inner, path, leaf, false, false)
			}
			record(path, leaf, s, keyWHO, parentWHO, false)
			return true
		case json.Number:
			record(path, leaf, strings.TrimSpace(string(v)), keyWHO, parentWHO, false)
			return true
		case bool:
			record(path, leaf, strconv.FormatBool(v), keyWHO, parentWHO, true)
			return true
		default:
			return false
		}
	}

	root, ok := refParseJSONUnlimited(raw)
	if !ok {
		out.mustUnknown = true
		return out
	}
	if !walk(root, normalizeJSONWHOPrefix(opts.PathPrefix), "", false, false) {
		out.mustUnknown = true
		return out
	}
	// Drop any key whose index-free path is already marked.
	for k := range out.keys {
		if _, marked := out.marks[k.field]; marked {
			delete(out.keys, k)
		}
	}
	return out
}

func canonicalizeExtractResult(res JSONWHOExtractResult) (map[refWHOKey]struct{}, map[string]struct{}) {
	marks := make(map[string]struct{}, len(res.MarkedFields))
	for _, m := range res.MarkedFields {
		if im := refStripEmptyBrackets(m); im != "" {
			marks[im] = struct{}{}
		}
	}
	keys := make(map[refWHOKey]struct{}, len(res.Keys))
	for _, k := range res.Keys {
		f := refStripEmptyBrackets(k.Field)
		if f == "" {
			continue
		}
		if _, marked := marks[f]; marked {
			continue
		}
		keys[refWHOKey{field: f, value: k.Value, who: k.Who}] = struct{}{}
	}
	return keys, marks
}

func formatRefKeys(m map[refWHOKey]struct{}) string {
	lines := make([]string, 0, len(m))
	for k := range m {
		v := k.value
		if len(v) > 80 {
			v = v[:80] + fmt.Sprintf("...(%dB)", len(k.value))
		}
		lines = append(lines, fmt.Sprintf("%s=%q(who=%v)", k.field, v, k.who))
	}
	sort.Strings(lines)
	return "[" + strings.Join(lines, ", ") + "]"
}

func formatRefMarks(m map[string]struct{}) string {
	lines := make([]string, 0, len(m))
	for k := range m {
		lines = append(lines, k)
	}
	sort.Strings(lines)
	return "[" + strings.Join(lines, ", ") + "]"
}

func equalKeyMaps(a, b map[refWHOKey]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func equalMarkMaps(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func generateRandomExtractorCase(rng *rand.Rand, idx int) ([]byte, JSONWHOExtractOptions) {
	whoKeys := []string{"email", "customer_id", "phone", "tenant_id", "user_id", "account_id", "owner_id", "client_id", "member_id"}
	nonWHOKeys := []string{"note", "status", "request_id", "region", "mail", "contact", "tag", "title"}
	whoVals := []string{
		"alice@example.test", "bob@example.test", "carol@example.test",
		"cust-101", "cust-202", "usr-77", "acct-99",
		"acc-42", "acc_99",
		"[REDACTED]", "KEPLOY_REDACTED",
	}
	plainVals := []string{
		"ok", "pending", "eu-west", "req-42", "gold", "",
		"2ef5acc8-0351-47b8-a812-b80ceb3a79c9",
		"9acc0aa7-1111-4222-8333-444455556666",
		"acc01234-5678-4abc-8def-123456789abc",
		"acc01234deadbeef",
	}

	randScalar := func(wantWHO bool) string {
		r := rng.Intn(10)
		switch r {
		case 0:
			return "null"
		case 1:
			if rng.Intn(2) == 0 {
				return "true"
			}
			return "false"
		case 2:
			return strconv.Itoa(100000 + rng.Intn(900000))
		default:
			var s string
			if wantWHO {
				s = whoVals[rng.Intn(len(whoVals))]
			} else {
				s = plainVals[rng.Intn(len(plainVals))]
			}
			b, _ := json.Marshal(s)
			return string(b)
		}
	}

	var genObj func(depth int) string
	var genVal func(depth int, wantWHO bool) string

	genFilterObj := func() string {
		var parts []string
		// Sometimes emit >8 duplicate WHO fields to exercise S7.
		nFields := 1
		if rng.Intn(25) == 0 {
			nFields = 9 + rng.Intn(2)
		} else if rng.Intn(6) == 0 {
			nFields = 2
		}
		fieldPart := func(j int) string {
			fk := []string{"field", "name", "key"}[rng.Intn(3)]
			wf := whoKeys[j%len(whoKeys)]
			return fmt.Sprintf("%q:%q", fk, wf)
		}
		valPart := func() string {
			vk := []string{"value", "val"}[rng.Intn(2)]
			switch rng.Intn(6) {
			case 0:
				// Conflicting null BEFORE real value (S6) or real value before null.
				v := whoVals[rng.Intn(len(whoVals))]
				vb, _ := json.Marshal(v)
				if rng.Intn(2) == 0 {
					return fmt.Sprintf("%q:null,%q:%s", vk, vk, string(vb))
				}
				return fmt.Sprintf("%q:%s,%q:null", vk, string(vb), vk)
			case 1:
				// Array filter value ["c1", "c2"].
				v1, _ := json.Marshal(whoVals[rng.Intn(len(whoVals))])
				v2, _ := json.Marshal(whoVals[rng.Intn(len(whoVals))])
				return fmt.Sprintf("%q:[%s,%s]", vk, string(v1), string(v2))
			case 2:
				return fmt.Sprintf("%q:null", vk)
			case 3:
				return fmt.Sprintf("%q:true", vk)
			default:
				v, _ := json.Marshal(whoVals[rng.Intn(len(whoVals))])
				return fmt.Sprintf("%q:%s", vk, string(v))
			}
		}
		vp := valPart()
		if rng.Intn(2) == 0 {
			// Reverse order: value BEFORE field.
			parts = append(parts, vp)
			for j := 0; j < nFields; j++ {
				parts = append(parts, fieldPart(j))
			}
		} else {
			for j := 0; j < nFields; j++ {
				parts = append(parts, fieldPart(j))
			}
			parts = append(parts, vp)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}

	genVal = func(depth int, wantWHO bool) string {
		if depth <= 0 {
			return randScalar(wantWHO)
		}
		switch rng.Intn(8) {
		case 0:
			return genObj(depth - 1)
		case 1:
			// 1D or 2D array.
			n := 1 + rng.Intn(3)
			elems := make([]string, n)
			for i := 0; i < n; i++ {
				elems[i] = genVal(depth-1, wantWHO)
			}
			return "[" + strings.Join(elems, ",") + "]"
		default:
			return randScalar(wantWHO)
		}
	}

	genObj = func(depth int) string {
		n := 1 + rng.Intn(4)
		parts := make([]string, 0, n)
		used := make(map[string]bool, n)
		for i := 0; i < n; i++ {
			var k string
			var v string
			roll := rng.Intn(14)
			switch {
			case roll == 0 && depth > 0:
				k = "filters"
				v = "[" + genFilterObj() + "," + genFilterObj() + "]"
			case roll == 1 && depth > 0:
				k = "items"
				// Often put non-WHO in elem 0 and WHO in elem 1 to test indexed marks.
				e0 := fmt.Sprintf(`{"note":%s}`, randScalar(false))
				e1 := fmt.Sprintf(`{"email":%s,"mail":%s,"phone":%s}`, randScalar(true), randScalar(true), randScalar(true))
				v = "[" + e0 + "," + e1 + "]"
			case roll == 2 && depth > 0:
				k = "user"
				v = fmt.Sprintf(`{"id":%s,"request_id":%s,"name":%s}`, randScalar(true), randScalar(false), randScalar(true))
			case roll == 3:
				// Stringified JSON inside MessageBody or raw_body (including >4KiB S3 & nested depth 2 S4).
				if rng.Intn(2) == 0 {
					k = "MessageBody"
				} else {
					k = "raw_body"
				}
				var inner string
				switch rng.Intn(5) {
				case 0:
					// >4KiB embedded JSON with WHO inside (S3).
					inner = fmt.Sprintf(`{"email":%q,"pad":%q}`, whoVals[rng.Intn(len(whoVals))], strings.Repeat("x", 4500))
				case 1:
					// Nested 3-level MessageBody (innerDepth == 2, S4).
					l3 := fmt.Sprintf(`{"email":%q}`, whoVals[rng.Intn(len(whoVals))])
					l2b, _ := json.Marshal(l3)
					l2 := fmt.Sprintf(`{"MessageBody":%s}`, string(l2b))
					l1b, _ := json.Marshal(l2)
					inner = fmt.Sprintf(`{"MessageBody":%s}`, string(l1b))
				case 2:
					// Truncated / invalid JSON inside MessageBody.
					inner = `{"email":"broken@example.test"`
				default:
					inner = fmt.Sprintf(`{"email":%s,"customer_id":%s}`, randScalar(true), randScalar(true))
				}
				b, _ := json.Marshal(inner)
				v = string(b)
			case roll == 4:
				// Long (>4KiB) plain or WHO text.
				if rng.Intn(2) == 0 {
					k = "note"
				} else {
					k = "email"
				}
				b, _ := json.Marshal(strings.Repeat("a", 4300))
				v = string(b)
			case roll < 9:
				k = whoKeys[rng.Intn(len(whoKeys))]
				v = genVal(depth-1, true)
			default:
				k = nonWHOKeys[rng.Intn(len(nonWHOKeys))]
				v = genVal(depth-1, false)
			}
			if used[k] {
				continue
			}
			used[k] = true
			parts = append(parts, fmt.Sprintf("%q:%s", k, v))
		}
		if len(parts) == 0 {
			return `{"email":"fallback@example.test"}`
		}
		return "{" + strings.Join(parts, ",") + "}"
	}

	var bodyStr string
	if rng.Intn(10) == 0 {
		// Root JSON array.
		bodyStr = "[" + genObj(2) + "," + genObj(2) + "]"
	} else {
		bodyStr = genObj(2 + rng.Intn(2))
	}

	opts := JSONWHOExtractOptions{
		IncludePlainNonWHO: rng.Intn(4) == 0,
	}
	if rng.Intn(3) != 0 {
		opts.PathPrefix = "body"
	}

	// Marks with and without array index (including literal "body.body" and
	// dot-flattened "body.headers.1.value").
	markPool := []string{
		"body.items[0].email",
		"body.items[1].email",
		"body.items[].email",
		"body.items.email",
		"body.filters[0].customer_id",
		"body.filters[].customer_id",
		"body.user",
		"body.email",
		"body.body",
		"body.headers.1.value",
	}
	if nMarks := rng.Intn(3); nMarks > 0 {
		opts.MarkedFields = make(map[string]struct{}, nMarks)
		for i := 0; i < nMarks; i++ {
			opts.MarkedFields[markPool[rng.Intn(len(markPool))]] = struct{}{}
		}
	}

	// PIIFieldsRaw with and without index, plus protocol wrappers & generic whole-body label (S5).
	piiPool := []string{
		"",
		"",
		"email: body.items[0].mail",
		"email: body.items[].mail",
		"email: grpc.body.2",
		"email: grpc.body.1[0].2[0]",
		"email: body.headers.1.value",
		"email: body.body",
		"email: request.body.MessageBody",
		"email: aerospike.meta.raw_body",
		"email: mongo.[].mail",
		"email: kafka.body.topics[].partitions[].recordBatches[].records[].value.contact",
		"email: generic.p1.mail",
		"pii: memcached",
	}
	opts.PIIFieldsRaw = piiPool[rng.Intn(len(piiPool))]
	if opts.PIIFieldsRaw == "pii: memcached" {
		opts.MockKind = models.Kind("Memcached")
	}
	_ = idx
	return []byte(bodyStr), opts
}

func TestExtractJSONWHOPlaces_10kRandomParityWithPlainReferenceWalker(t *testing.T) {
	// "acc" inside a UUID or pure-hex run on a non-WHO field (request_id /
	// line_id) must never be tagged Who=true, whereas separator-delimited
	// prefixes ("acc-42", "acc_99") remain WHO.
	t.Run("HexUUIDAccNotWHO_SeparatorAccIsWHO", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			opts JSONWHOExtractOptions
		}{
			{
				name: "uuid_containing_acc_on_request_id",
				body: `{"request_id":"2ef5acc8-0351-47b8-a812-b80ceb3a79c9","line_id":"9acc0aa7-1111-4222-8333-444455556666","note":"acc01234deadbeef","email":"alice@example.test"}`,
				opts: JSONWHOExtractOptions{PathPrefix: "body"},
			},
			{
				name: "uuid_starting_with_acc_and_separator_acc_on_note",
				body: `{"request_id":"acc01234-5678-4abc-8def-123456789abc","note":"acc-42","memo":"acc_99"}`,
				opts: JSONWHOExtractOptions{PathPrefix: "body"},
			},
		}
		for _, tc := range cases {
			got := ExtractJSONWHOPlaces([]byte(tc.body), tc.opts)
			ref := refWalkJSONWHO([]byte(tc.body), tc.opts)
			if !got.Complete {
				t.Fatalf("%s: expected Complete=true", tc.name)
			}
			gotKeys, gotMarks := canonicalizeExtractResult(got)
			if !equalKeyMaps(gotKeys, ref.keys) || !equalMarkMaps(gotMarks, ref.marks) {
				t.Errorf("%s: WHO parity mismatch:\n  gotKeys=%s\n  refKeys=%s\n  gotMarks=%s\n  refMarks=%s\n  body=%s",
					tc.name, formatRefKeys(gotKeys), formatRefKeys(ref.keys), formatRefMarks(gotMarks), formatRefMarks(ref.marks), tc.body)
			}
		}
	})

	t.Run("MaybeSamePlace_ProtobufAndEnvelopeParity", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			opts JSONWHOExtractOptions
		}{
			{
				name: "grpc_wire_tag_2_marked_3_clear",
				body: `{"2":["alice@example.test"],"3":["bob@example.test"]}`,
				opts: JSONWHOExtractOptions{PathPrefix: "body", MarkedFields: map[string]struct{}{"grpc.body.2": {}}, IncludePlainNonWHO: true},
			},
			{
				name: "grpc_nested_1_0_2_0_marked_1_3_clear",
				body: `{"1":[{"2":["alice@example.test"],"3":["bob@example.test"]}]}`,
				opts: JSONWHOExtractOptions{PathPrefix: "body", MarkedFields: map[string]struct{}{"grpc.body.1[0].2[0]": {}}, IncludePlainNonWHO: true},
			},
			{
				name: "dot_flattened_headers_index_1",
				body: `{"headers":[{"value":"alice@example.test"}]}`,
				opts: JSONWHOExtractOptions{PathPrefix: "body", MarkedFields: map[string]struct{}{"body.headers.1.value": {}}, IncludePlainNonWHO: true},
			},
			{
				name: "literal_body_array_field",
				body: `{"body":["alice@example.test"]}`,
				opts: JSONWHOExtractOptions{PathPrefix: "body", MarkedFields: map[string]struct{}{"body.body": {}}, IncludePlainNonWHO: true},
			},
		}
		for _, tc := range cases {
			got := ExtractJSONWHOPlaces([]byte(tc.body), tc.opts)
			ref := refWalkJSONWHO([]byte(tc.body), tc.opts)
			if !got.Complete {
				t.Fatalf("%s: expected Complete=true", tc.name)
			}
			gotKeys, gotMarks := canonicalizeExtractResult(got)
			if !equalKeyMaps(gotKeys, ref.keys) || !equalMarkMaps(gotMarks, ref.marks) {
				t.Errorf("%s: parity mismatch:\n  gotKeys=%s\n  refKeys=%s\n  gotMarks=%s\n  refMarks=%s\n  body=%s",
					tc.name, formatRefKeys(gotKeys), formatRefKeys(ref.keys), formatRefMarks(gotMarks), formatRefMarks(ref.marks), tc.body)
			}
		}
	})

	const fixedSeed int64 = 202612302015
	const (
		totalBodies = 10000
		maxLogged   = 8
	)
	rng := rand.New(rand.NewSource(fixedSeed))

	var (
		completeCount int
		whoHitCount   int
		failCount     int
		logged        int
	)
	logFailure := func(iter int, body []byte, opts JSONWHOExtractOptions, msg string) {
		failCount++
		if logged < maxLogged {
			logged++
			bodyPreview := string(body)
			if len(bodyPreview) > 600 {
				bodyPreview = bodyPreview[:600] + fmt.Sprintf("...(%d bytes)", len(body))
			}
			t.Errorf("seed=%d iter=%d: %s\n  opts: prefix=%q pii=%q marks=%v plainNonWHO=%v\n  body: %s",
				fixedSeed, iter, msg, opts.PathPrefix, opts.PIIFieldsRaw, opts.MarkedFields, opts.IncludePlainNonWHO, bodyPreview)
		}
	}

	for i := 0; i < totalBodies; i++ {
		body, opts := generateRandomExtractorCase(rng, i)
		ref := refWalkJSONWHO(body, opts)
		got := ExtractJSONWHOPlaces(body, opts)

		// Invariant 1: Complete=true means exact parity with the unlimited
		// reference walker's places and marks (and never Complete=true when
		// the reference flagged a mandatory UNKNOWN condition).
		if got.Complete {
			completeCount++
			if len(got.Keys) > 0 {
				whoHitCount++
			}
			if ref.mustUnknown {
				logFailure(i, body, opts, fmt.Sprintf("got Complete=true where reference requires UNKNOWN (keys=%v marks=%v)", got.Keys, got.MarkedFields))
				continue
			}
			gotKeys, gotMarks := canonicalizeExtractResult(got)
			if !equalKeyMaps(gotKeys, ref.keys) || !equalMarkMaps(gotMarks, ref.marks) {
				logFailure(i, body, opts, fmt.Sprintf("parity mismatch:\n  gotKeys=%s\n  refKeys=%s\n  gotMarks=%s\n  refMarks=%s",
					formatRefKeys(gotKeys), formatRefKeys(ref.keys), formatRefMarks(gotMarks), formatRefMarks(ref.marks)))
				continue
			}
		}

		// Invariant 2: A live call equal to its own recording is NEVER
		// ShapeRefusalDefinitelyNone in ShapeRefusalIndex.Query.
		db := newShapeRefusalTestDB()
		rec := &models.Mock{Name: fmt.Sprintf("rec-%d", i), Kind: models.HTTP}
		idxRes := LoadOrBuildShapeRefusalIndex(context.Background(), db, ShapeRefusalConfig{
			Kind:  models.HTTP,
			Shape: fmt.Sprintf("POST:/rand-%d", i),
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				visit(rec)
				return nil
			},
			Extract: func(m *models.Mock) ShapeRefusalRecordingFacts {
				if !got.Complete {
					return ShapeRefusalRecordingFacts{Name: m.Name, Undecided: true, BareReceipt: true}
				}
				return ShapeRefusalRecordingFacts{
					Name:         m.Name,
					Keys:         got.Keys,
					MarkedFields: got.MarkedFields,
					BareReceipt:  true,
				}
			},
		})
		if idxRes.Index != nil && got.Complete && len(got.Keys) > 0 {
			liveOpts := opts
			liveOpts.PIIFieldsRaw = ""
			live := ExtractJSONWHOPlaces(body, liveOpts)
			if live.Complete && len(live.Keys) > 0 {
				q := idxRes.Index.Query(live.Keys, true, opts.MarkedFields)
				if q.Outcome == ShapeRefusalDefinitelyNone {
					logFailure(i, body, opts, fmt.Sprintf("live==recording returned ShapeRefusalDefinitelyNone (recKeys=%v recMarks=%v liveKeys=%v)",
						got.Keys, got.MarkedFields, live.Keys))
				}
			}
		}
	}

	t.Logf("seed=%d total=%d complete=%d withKeys=%d failures=%d", fixedSeed, totalBodies, completeCount, whoHitCount, failCount)
	if failCount > 0 {
		t.Fatalf("seed=%d: %d/%d random extractor parity/self-query failures (first %d printed above)", fixedSeed, failCount, totalBodies, logged)
	}
	if completeCount < totalBodies/4 || whoHitCount < totalBodies/5 {
		t.Fatalf("seed=%d: extractor returned Complete=true too rarely (complete=%d withKeys=%d of %d)", fixedSeed, completeCount, whoHitCount, totalBodies)
	}
}

// TestExtractJSONWHOPlaces_PlainReferenceWalkerCleanCases confirms the plain
// unlimited reference walker matches ExtractJSONWHOPlaces exactly on clean
// bodies that hit none of the 3d087333 bugs or per-place limits.
func TestExtractJSONWHOPlaces_PlainReferenceWalkerCleanCases(t *testing.T) {
	cases := []struct {
		name string
		body string
		opts JSONWHOExtractOptions
	}{
		{
			name: "nested_user_and_array_who",
			body: `{"user":{"id":"u-42","request_id":"req-1"},"items":[{"email":"alice@example.test"},{"email":"bob@example.test"}],"phone":9876543210}`,
			opts: JSONWHOExtractOptions{PathPrefix: "body"},
		},
		{
			name: "filter_pairs_both_orders_and_array_val",
			body: `{"filters":[{"field":"customer_id","value":"cust-1"},{"value":["cust-2","cust-3"],"name":"customer_id"}]}`,
			opts: JSONWHOExtractOptions{PathPrefix: "body"},
		},
		{
			name: "embedded_message_body_and_redacted_mark",
			body: `{"MessageBody":"{\"email\":\"alice@example.test\",\"tenant_id\":\"[REDACTED]\"}","status":"ok"}`,
			opts: JSONWHOExtractOptions{PathPrefix: "body", PIIFieldsRaw: "email: request.body.MessageBody", IncludePlainNonWHO: true},
		},
		{
			name: "explicit_unindexed_mark_and_plain_non_who",
			body: `{"email":"alice@example.test","region":"eu-west","note":"hello"}`,
			opts: JSONWHOExtractOptions{
				PathPrefix:         "body",
				MarkedFields:       map[string]struct{}{"body.region": {}},
				IncludePlainNonWHO: true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := refWalkJSONWHO([]byte(tc.body), tc.opts)
			got := ExtractJSONWHOPlaces([]byte(tc.body), tc.opts)
			if ref.mustUnknown || !got.Complete {
				t.Fatalf("clean case %s expected Complete=true (ref.mustUnknown=%v got.Complete=%v)", tc.name, ref.mustUnknown, got.Complete)
			}
			gotKeys, gotMarks := canonicalizeExtractResult(got)
			if !equalKeyMaps(gotKeys, ref.keys) || !equalMarkMaps(gotMarks, ref.marks) {
				t.Fatalf("clean case %s mismatch:\n  gotKeys=%s\n  refKeys=%s\n  gotMarks=%s\n  refMarks=%s",
					tc.name, formatRefKeys(gotKeys), formatRefKeys(ref.keys), formatRefMarks(gotMarks), formatRefMarks(ref.marks))
			}
		})
	}
}
