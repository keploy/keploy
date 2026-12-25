package mocknoise

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.uber.org/zap"
)

// TestStreamingCorrelationsDifferential verifies that the streaming
// CorrelationsFromMock produces output 100% identical to the legacy
// json.Unmarshal + matcher.Flatten reference (correlationsByFullParse) across
// nested objects, arrays, empty containers, empty keys, duplicate keys (both
// overwriting UUID with non-UUID and vice versa, in requests and responses),
// escaped strings, invalid UTF-8, overflow/underflow numbers, malformed JSON,
// and trailing tokens.
func TestStreamingCorrelationsDifferential(t *testing.T) {
	const (
		u1    = "550e8400-e29b-41d4-a716-446655440000"
		u2    = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		u3    = "7ca7b810-9dad-11d1-80b4-00c04fd430c8"
		hexT  = "deadbeefcafe1234"
		nonce = "aZ09kQ7xP2mN4rT8vB1c"
	)

	cases := []struct {
		name string
		req  string
		resp string
	}{
		{"nested_objects_and_arrays",
			`{"a":{"b":[{"c":"` + u1 + `"},{"c":"` + u2 + `"}]},"emptyObj":{},"emptyArr":[],"flag":true,"nil":null,"num":42.5}`,
			`{"out":[{"x":"` + u1 + `","y":"` + u2 + `"}]}`},
		{"dup_req_uuid_overwritten_by_non_uuid",
			`{"k":"` + u1 + `","k":"static"}`,
			`{"k":"` + u1 + `"}`},
		{"dup_req_uuid_overwritten_by_null",
			`{"k":"` + u1 + `","k":null}`,
			`{"k":"` + u1 + `"}`},
		{"dup_req_uuid_overwritten_by_empty_object",
			`{"k":{"inner":"` + u1 + `"},"k":{}}`,
			`{"k":"` + u1 + `"}`},
		{"dup_req_uuid_overwritten_by_empty_array",
			`{"k":["` + u1 + `"],"k":[]}`,
			`{"k":"` + u1 + `"}`},
		{"dup_req_nested_overwritten_by_different_child",
			`{"k":{"a":"` + u1 + `"},"k":{"b":"static"}}`,
			`{"k":"` + u1 + `"}`},
		{"dup_req_non_uuid_overwritten_by_uuid",
			`{"k":"static","k":"` + u1 + `"}`,
			`{"k":"` + u1 + `"}`},
		{"dup_req_uuid_overwritten_by_second_uuid",
			`{"k":"` + u1 + `","k":"` + u2 + `"}`,
			`{"first":"` + u1 + `","second":"` + u2 + `"}`},
		{"dup_req_interleaved_preserves_sibling",
			`{"a":"` + u1 + `","b":"` + u2 + `","a":"static"}`,
			`{"x":"` + u1 + `","y":"` + u2 + `"}`},
		{"dup_req_in_array_element_preserves_other_element",
			`{"arr":[{"k":"` + u1 + `"},{"k":"` + u2 + `","k":"static"}]}`,
			`{"x":"` + u1 + `","y":"` + u2 + `"}`},
		{"dup_req_outer_overwrites_array_inside_first_key",
			`{"arr":[{"k":"` + u1 + `"}],"arr":[{"m":"static"}]}`,
			`{"x":"` + u1 + `"}`},
		{"dup_resp_uuid_overwritten_by_non_uuid",
			`{"k":"` + u1 + `"}`,
			`{"e":"` + u1 + `","e":"static"}`},
		{"dup_resp_non_uuid_overwritten_by_uuid",
			`{"k":"` + u1 + `"}`,
			`{"e":"static","e":"` + u1 + `"}`},
		{"dup_resp_nested_overwritten_by_empty",
			`{"k":"` + u1 + `"}`,
			`{"e":{"inner":"` + u1 + `"},"e":{}}`},
		{"dup_resp_interleaved_preserves_sibling",
			`{"a":"` + u1 + `","b":"` + u2 + `"}`,
			`{"x":"` + u1 + `","y":"` + u2 + `","x":"nope"}`},
		{"dup_resp_in_array_element_preserves_other_element",
			`{"a":"` + u1 + `","b":"` + u2 + `"}`,
			`{"arr":[{"k":"` + u1 + `"},{"k":"` + u2 + `","k":"nope"}]}`},
		{"empty_keys_nested",
			`{"a":{"":"` + u1 + `"},"":{"b":"` + u2 + `"},"c":{"":{"d":"` + u3 + `"}},"":"` + hexT + `"}`,
			`{"r1":"` + u1 + `","r2":"` + u2 + `","r3":"` + u3 + `","r4":"` + hexT + `"}`},
		{"escaped_keys_and_values",
			`{"k\u0031":"\u003550e8400-e29b-41d4-a716-446655440000","k\"2":"` + nonce + `","k\\3":"` + hexT + `"}`,
			`{"o1":"` + u1 + `","o2":"` + nonce + `","o3":"` + hexT + `"}`},
		{"escaped_duplicate_key_matches_unescaped",
			`{"\u006b":"` + u1 + `","k":"static"}`,
			`{"e":"` + u1 + `"}`},
		{"bare_string_root",
			`"` + u1 + `"`,
			`"` + u1 + `"`},
		{"bare_array_root",
			`["` + u1 + `","` + u2 + `"]`,
			`["` + u2 + `"]`},
		{"array_same_path_multiple_echoed_first_wins",
			`{"ids":["` + u1 + `","` + u2 + `"]}`,
			`{"a":"` + u1 + `","b":"` + u2 + `"}`},
		{"array_same_path_second_echoed_only",
			`{"ids":["` + u1 + `","` + u2 + `"]}`,
			`{"b":"` + u2 + `"}`},
		{"resp_same_value_twice_same_path",
			`{"id":"` + u1 + `"}`,
			`{"echo":["` + u1 + `","` + u1 + `"]}`},
		{"number_overflow_in_req",
			`{"id":"` + u1 + `","big":1e500}`,
			`{"id":"` + u1 + `"}`},
		{"number_underflow_in_req",
			`{"id":"` + u1 + `","tiny":1e-500}`,
			`{"id":"` + u1 + `"}`},
		{"number_overflow_in_resp",
			`{"id":"` + u1 + `"}`,
			`{"id":"` + u1 + `","big":1e500}`},
		{"number_underflow_in_resp",
			`{"id":"` + u1 + `"}`,
			`{"id":"` + u1 + `","tiny":1e-500}`},
		{"trailing_garbage_req",
			`{"id":"` + u1 + `"} junk`,
			`{"id":"` + u1 + `"}`},
		{"trailing_token_req",
			`{"id":"` + u1 + `"}{"b":1}`,
			`{"id":"` + u1 + `"}`},
		{"trailing_garbage_resp",
			`{"id":"` + u1 + `"}`,
			`{"id":"` + u1 + `"} junk`},
		{"trailing_token_resp",
			`{"id":"` + u1 + `"}`,
			`{"id":"` + u1 + `"}{"b":1}`},
		{"malformed_req_truncated",
			`{"id":"` + u1 + `"`,
			`{"id":"` + u1 + `"}`},
		{"malformed_resp_truncated",
			`{"id":"` + u1 + `"}`,
			`{"id":"` + u1 + `"`},
		{"invalid_utf8_in_unrelated_field",
			"{\"id\":\"" + u1 + "\",\"bad\":\"\xff\xfe\"}",
			"{\"id\":\"" + u1 + "\",\"bad\":\"\xff\xfe\"}"},
		{"lone_surrogate_in_unrelated_field",
			`{"id":"` + u1 + `","s":"\uD800"}`,
			`{"id":"` + u1 + `","s":"\uD800"}`},
		{"leading_trailing_unicode_whitespace",
			"\u00a0 \n\t {\"id\":\"" + u1 + "\"} \f\v ",
			"\f {\"id\":\"" + u1 + "\"} \u00a0"},
		{"colliding_dotted_same_uuid_req_and_resp",
			`{"a":{"b":"` + u1 + `"},"a.b":"` + u1 + `"}`,
			`{"a":{"b":"` + u1 + `"},"a.b":"` + u1 + `"}`},
		{"colliding_empty_key_dotted_same_uuid",
			`{"":{"a":"` + u1 + `"},".a":"` + u1 + `"}`,
			`{"":{"a":"` + u1 + `"},".a":"` + u1 + `"}`},
		{"colliding_dotted_empty_obj_preserves_earlier",
			`{"a":{"b":"` + u1 + `"},"a.b":{}}`,
			`{"a.b":"` + u1 + `"}`},
		{"colliding_dotted_reverse_empty_obj_preserves_earlier",
			`{"a.b":"` + u1 + `","a":{"b":{}}}`,
			`{"a.b":"` + u1 + `"}`},
		{"numbers_neg_zero_1_0_1e3",
			`{"id":"` + u1 + `","z":-0,"f":1.0,"e":1e3}`,
			`{"id":"` + u1 + `","z":-0,"f":1.0,"e":1e3}`},
		{"utf8_bom_refused_req",
			"\xef\xbb\xbf{\"id\":\"" + u1 + "\"}",
			`{"id":"` + u1 + `"}`},
		{"utf8_bom_refused_resp",
			`{"id":"` + u1 + `"}`,
			"\xef\xbb\xbf{\"id\":\"" + u1 + "\"}"},
		{"depth_10000_accepted",
			strings.Repeat("[", 10000) + `"` + u1 + `"` + strings.Repeat("]", 10000),
			strings.Repeat("[", 10000) + `"` + u1 + `"` + strings.Repeat("]", 10000)},
		{"depth_10001_refused_req",
			strings.Repeat("[", 10001) + `"` + u1 + `"` + strings.Repeat("]", 10001),
			`"` + u1 + `"`},
		{"depth_10001_refused_resp",
			`"` + u1 + `"`,
			strings.Repeat("[", 10001) + `"` + u1 + `"` + strings.Repeat("]", 10001)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := mockWithBodies(tc.req, tc.resp)
			want := correlationsByFullParse(m)
			got := CorrelationsFromMock(zap.NewNop(), m)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mismatch:\n got  %+v\n want %+v", got, want)
			}
			switch tc.name {
			case "numbers_neg_zero_1_0_1e3", "depth_10000_accepted":
				if len(got) != 1 {
					t.Fatalf("expected 1 correlation for %s, got %+v", tc.name, got)
				}
			case "utf8_bom_refused_req", "utf8_bom_refused_resp", "depth_10001_refused_req", "depth_10001_refused_resp":
				if len(got) != 0 {
					t.Fatalf("expected 0 correlations (refused) for %s, got %+v", tc.name, got)
				}
			}
		})
	}
}

func domHasCollidingDottedPaths(j any) bool {
	switch v := j.(type) {
	case map[string]any:
		seen := make(map[string]string, len(v))
		for k, child := range v {
			if domHasCollidingDottedPaths(child) {
				return true
			}
			nm := matcher.Flatten(child)
			for nk := range nm {
				fk := k
				if nk != "" {
					fk = fk + "." + nk
				}
				if prevK, dup := seen[fk]; dup && prevK != k {
					return true
				}
				seen[fk] = k
			}
		}
	case []any:
		for _, elem := range v {
			if domHasCollidingDottedPaths(elem) {
				return true
			}
		}
	}
	return false
}

func rawHasDupKeyWithDottedAncestor(raw string) bool {
	b := strings.TrimSpace(raw)
	if b == "" {
		return false
	}
	dec := jsontext.NewDecoder(
		strings.NewReader(b),
		jsontext.AllowInvalidUTF8(true),
		jsontext.AllowDuplicateNames(true),
	)
	var walk func(depth int, ancestorDotted bool) bool
	walk = func(depth int, ancestorDotted bool) bool {
		if depth > corrJSONMaxDepth {
			return false
		}
		switch dec.PeekKind() {
		case '{':
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			seen := make(map[string]struct{}, 4)
			hasDup := false
			dotted := ancestorDotted
			for dec.PeekKind() != '}' {
				tok, err := dec.ReadToken()
				if err != nil || tok.Kind() != '"' {
					return false
				}
				k := tok.String()
				if k == "" || strings.IndexByte(k, '.') >= 0 {
					dotted = true
				}
				if _, ok := seen[k]; ok {
					hasDup = true
				} else {
					seen[k] = struct{}{}
				}
				if walk(depth+1, dotted) {
					return true
				}
			}
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			return hasDup && dotted
		case '[':
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			for dec.PeekKind() != ']' {
				if walk(depth+1, ancestorDotted) {
					return true
				}
			}
			if _, err := dec.ReadToken(); err != nil {
				return false
			}
			return false
		default:
			_, _ = dec.ReadToken()
			return false
		}
	}
	return walk(0, false)
}

func hasCollidingDottedInput(body string) bool {
	b := strings.TrimSpace(body)
	if b == "" {
		return false
	}
	var j any
	if err := json.Unmarshal([]byte(b), &j); err != nil {
		return false
	}
	return domHasCollidingDottedPaths(j) || rawHasDupKeyWithDottedAncestor(b)
}

// FuzzCorrelationsFromMock compares streaming CorrelationsFromMock against the
// legacy flattenJSONBody-based correlationsByFullParse reference, skipping
// inputs with colliding dotted paths where legacy map iteration order was
// nondeterministic.
func FuzzCorrelationsFromMock(f *testing.F) {
	const (
		u1    = "550e8400-e29b-41d4-a716-446655440000"
		u2    = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		hexT  = "deadbeefcafe1234"
		nonce = "aZ09kQ7xP2mN4rT8vB1c"
	)
	f.Add(`{"id":"`+u1+`","z":-0,"f":1.0,"e":1e3}`, `{"echo":"`+u1+`"}`)
	f.Add(`{"k":"`+u1+`","k":"static"}`, `{"k":"`+u1+`"}`)
	f.Add(`{"a":{"b":[{"c":"`+u1+`"},{"c":"`+u2+`"}]}}`, `{"out":["`+u2+`","`+u1+`"]}`)
	f.Add(`{"t":"`+hexT+`","n":"`+nonce+`"}`, `{"o":"`+hexT+`","p":"`+nonce+`"}`)
	f.Add("\xef\xbb\xbf{\"id\":\""+u1+"\"}", `{"id":"`+u1+`"}`)
	f.Add(`{"id":"`+u1+`","big":1e500}`, `{"id":"`+u1+`"}`)
	f.Add(`{"id":"`+u1+`"} trailing`, `{"id":"`+u1+`"}`)

	f.Fuzz(func(t *testing.T, req, resp string) {
		if len(req) > 64<<10 || len(resp) > 64<<10 {
			return
		}
		if hasCollidingDottedInput(req) || hasCollidingDottedInput(resp) {
			return
		}
		m := mockWithBodies(req, resp)
		want := correlationsByFullParse(m)
		got := CorrelationsFromMock(zap.NewNop(), m)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("CorrelationsFromMock mismatch:\n req  %q\n resp %q\n got  %+v\n want %+v", req, resp, got, want)
		}
	})
}

// TestStreamingCorrelationsCollidingDottedPaths verifies that colliding dotted
// and empty-key sibling paths in the same JSON object overwrite deterministically
// (last-seen wins, including invalidation by non-kept leaves), while array
// elements continue to append without overwriting prior elements.
func TestStreamingCorrelationsCollidingDottedPaths(t *testing.T) {
	const (
		u1 = "550e8400-e29b-41d4-a716-446655440000"
		u2 = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		u3 = "7ca7b810-9dad-11d1-80b4-00c04fd430c8"
	)

	cases := []struct {
		name      string
		req       string
		resp      string
		wantPaths []string // expected RequestPath=RecordedValue->ResponsePaths
	}{
		{
			name:      "same_uuid_no_duplicate_resp_path",
			req:       `{"a":{"b":"` + u1 + `"},"a.b":"` + u1 + `"}`,
			resp:      `{"a":{"b":"` + u1 + `"},"a.b":"` + u1 + `"}`,
			wantPaths: []string{"body.a.b=" + u1 + "->[body.a.b]"},
		},
		{
			name:      "empty_key_and_dot_same_uuid_no_duplicate",
			req:       `{"":{"a":"` + u1 + `"},".a":"` + u1 + `"}`,
			resp:      `{"":{"a":"` + u1 + `"},".a":"` + u1 + `"}`,
			wantPaths: []string{"body..a=" + u1 + "->[body..a]"},
		},
		{
			name:      "nested_uuid_overwritten_by_dotted_plain_req",
			req:       `{"a":{"b":"` + u1 + `"},"a.b":"plain"}`,
			resp:      `{"a.b":"` + u1 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "dotted_uuid_overwritten_by_nested_plain_req",
			req:       `{"a.b":"` + u1 + `","a":{"b":"plain"}}`,
			resp:      `{"a.b":"` + u1 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "nested_uuid_overwritten_by_dotted_plain_resp",
			req:       `{"a.b":"` + u1 + `"}`,
			resp:      `{"a":{"b":"` + u1 + `"},"a.b":"plain"}`,
			wantPaths: nil,
		},
		{
			name:      "dotted_uuid_overwritten_by_nested_plain_resp",
			req:       `{"a.b":"` + u1 + `"}`,
			resp:      `{"a.b":"` + u1 + `","a":{"b":"plain"}}`,
			wantPaths: nil,
		},
		{
			name:      "dotted_uuid_overwritten_by_number_and_null_and_bool",
			req:       `{"a.b":"` + u1 + `","a":{"b":123},"c.d":"` + u2 + `","c":{"d":null},"e.f":"` + u3 + `","e":{"f":true}}`,
			resp:      `{"r1":"` + u1 + `","r2":"` + u2 + `","r3":"` + u3 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "empty_key_dotted_overwritten_by_plain",
			req:       `{"":{"a":"` + u1 + `"},".a":"plain"}`,
			resp:      `{"r":"` + u1 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "dotted_overwritten_by_empty_key_nested_plain",
			req:       `{".a":"` + u1 + `","":{"a":"plain"}}`,
			resp:      `{"r":"` + u1 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "ancestor_object_collision_across_depth",
			req:       `{"x":{"a":{"b":"` + u1 + `"}},"x.a":{"b":"plain"}}`,
			resp:      `{"r":"` + u1 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "last_seen_uuid_wins_deterministically",
			req:       `{"a":{"b":"` + u1 + `"},"a.b":"` + u2 + `"}`,
			resp:      `{"r1":"` + u1 + `","r2":"` + u2 + `"}`,
			wantPaths: []string{"body.a.b=" + u2 + "->[body.r2]"},
		},
		{
			name:      "array_inside_sibling_overwritten_by_later_dotted_sibling",
			req:       `{"a":{"b":["` + u1 + `","` + u2 + `"]},"a.b":"plain"}`,
			resp:      `{"r1":"` + u1 + `","r2":"` + u2 + `"}`,
			wantPaths: nil,
		},
		{
			name:      "array_elements_still_append_while_inner_sibling_overwrites",
			req:       `{"arr":[{"a":{"b":"` + u1 + `"}},{"a":{"b":"` + u2 + `"},"a.b":"plain"}]}`,
			resp:      `{"r1":"` + u1 + `","r2":"` + u2 + `"}`,
			wantPaths: []string{"body.arr.a.b=" + u1 + "->[body.r1]"},
		},
		{
			name:      "outer_dotted_sibling_overwrites_array_of_objects",
			req:       `{"a":[{"b":"` + u1 + `"},{"b":"` + u2 + `"}],"a.b":"` + u3 + `"}`,
			resp:      `{"r1":"` + u1 + `","r2":"` + u2 + `","r3":"` + u3 + `"}`,
			wantPaths: []string{"body.a.b=" + u3 + "->[body.r3]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := mockWithBodies(tc.req, tc.resp)
			got := CorrelationsFromMock(zap.NewNop(), m)
			var gotPaths []string
			for _, c := range got {
				gotPaths = append(gotPaths, fmt.Sprintf("%s=%s->%v", c.RequestPath, c.RecordedValue, c.ResponsePaths))
			}
			if !reflect.DeepEqual(gotPaths, tc.wantPaths) {
				t.Fatalf("got %v, want %v (full=%+v)", gotPaths, tc.wantPaths, got)
			}
		})
	}
}

// TestStreamingCorrelationsManyDuplicateKeysCompaction exercises the mid-frame
// tombstone compaction path (>1024 overwritten entries interleaved with live
// accepted entries inside a single object so deadInFrame > compactDeadMinCount
// and deadInFrame*2 >= len-frameStart triggers compactFrame).
func TestStreamingCorrelationsManyDuplicateKeysCompaction(t *testing.T) {
	const (
		uKeep  = "550e8400-e29b-41d4-a716-446655440000"
		uLastA = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		uLastB = "7ca7b810-9dad-11d1-80b4-00c04fd430c8"
	)
	var b strings.Builder
	b.WriteByte('{')
	b.WriteString(`"keep":"` + uKeep + `"`)
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&b, `,"dupA":"%08x-1111-4222-8333-%012x"`, i, i)
		fmt.Fprintf(&b, `,"dupB":"%08x-3333-4222-8333-%012x"`, i, i)
		fmt.Fprintf(&b, `,"s%d":"%08x-2222-4333-8444-%012x"`, i, i, i)
	}
	b.WriteString(`,"dupA":"` + uLastA + `","dupB":"` + uLastB + `"}`)

	req := b.String()
	uS0 := fmt.Sprintf("%08x-2222-4333-8444-%012x", 0, 0)
	uS600 := fmt.Sprintf("%08x-2222-4333-8444-%012x", 600, 600)
	resp := fmt.Sprintf(`{"a":"%s","b":"%s","c":"%s","s0":"%s","s600":"%s","stale":"00000000-1111-4222-8333-000000000000"}`,
		uKeep, uLastA, uLastB, uS0, uS600)
	m := mockWithBodies(req, resp)
	want := correlationsByFullParse(m)
	got := CorrelationsFromMock(zap.NewNop(), m)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mismatch:\n got  %+v\n want %+v", got, want)
	}
	if len(got) != 5 {
		t.Fatalf("want 5 correlations (keep + s0 + s600 + final dupA/dupB), got %+v", got)
	}
}

// TestStreamingCorrelationsReadOnlyMemoryGuard maps request and response JSON
// bodies into PROT_READ pages on Unix and asserts that CorrelationsFromMock
// never mutates their backing bytes (which would fault with SIGSEGV).
func TestStreamingCorrelationsReadOnlyMemoryGuard(t *testing.T) {
	const u1 = "550e8400-e29b-41d4-a716-446655440000"
	req := readOnlyString(t, `{"idempotencyKey":"`+u1+`","items":[{"k":"v1","n":1}]}`)
	resp := readOnlyString(t, `{"ok":true,"echo":"`+u1+`"}`)
	m := mockWithBodies(req, resp)
	got := CorrelationsFromMock(zap.NewNop(), m)
	if len(got) != 1 || got[0].RequestPath != "body.idempotencyKey" || got[0].RecordedValue != u1 {
		t.Fatalf("unexpected correlations: %+v", got)
	}
}

// TestStreamingCorrelations64MiBMemoryBound builds a 64 MiB JSON array of
// small objects and verifies that CorrelationsFromMock scans it in O(depth)
// memory: < 2 MiB live heap delta and < 10 MiB total allocations (vs > 2 GiB
// live heap / > 8 GiB allocs with json.Unmarshal + matcher.Flatten).
func TestStreamingCorrelations64MiBMemoryBound(t *testing.T) {
	reqBody := buildCorr64MiBBody()
	m := mockWithBodies(reqBody, `{"status":"ok"}`)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	got := CorrelationsFromMock(zap.NewNop(), m)
	if len(got) != 0 {
		t.Fatalf("want 0 correlations, got %+v", got)
	}

	runtime.ReadMemStats(&after)
	totalAlloc := after.TotalAlloc - before.TotalAlloc
	var liveDelta int64
	if after.HeapAlloc > before.HeapAlloc {
		liveDelta = int64(after.HeapAlloc - before.HeapAlloc)
	}

	// Keep reqBody alive across ReadMemStats so its GC does not skew HeapAlloc.
	runtime.KeepAlive(reqBody)

	const (
		maxLiveDelta  = 2 << 20
		maxTotalAlloc = 10 << 20
	)
	if liveDelta > maxLiveDelta {
		t.Fatalf("64 MiB CorrelationsFromMock live heap delta = %d bytes (%.2f MiB), want < 2 MiB",
			liveDelta, float64(liveDelta)/(1<<20))
	}
	if totalAlloc > maxTotalAlloc {
		t.Fatalf("64 MiB CorrelationsFromMock TotalAlloc = %d bytes (%.2f MiB), want < 10 MiB",
			totalAlloc, float64(totalAlloc)/(1<<20))
	}
}
