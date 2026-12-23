package pkg

import (
	"bytes"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"weak"
)

func legacyIsJSON(body []byte) bool {
	var js interface{}
	return json.Unmarshal(body, &js) == nil
}

func legacyIsCSV(data []byte) bool {
	content := string(data)
	if lines := strings.Split(content, "\n"); len(lines) > 0 {
		return strings.Contains(lines[0], ",")
	}
	return false
}

func TestIsJSON_DifferentialAgainstStdlib(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"whitespace_only", []byte("   \t\r\n  ")},
		{"empty_object", []byte("{}")},
		{"empty_array", []byte("[]")},
		{"scalar_string", []byte(`"hello"`)},
		{"scalar_number", []byte("42.5")},
		{"scalar_neg_zero", []byte("-0")},
		{"scalar_bool_true", []byte("true")},
		{"scalar_bool_false", []byte("false")},
		{"scalar_null", []byte("null")},
		{"nested_valid", []byte(`{"a":[1,2,{"b":"c","d":null,"e":true}]}`)},
		{"duplicate_keys", []byte(`{"a":1,"a":2}`)},
		{"escaped_unicode", []byte(`{"s":"\u0041\n\t\"\\"}`)},
		{"lone_surrogate", []byte(`{"s":"\uD800"}`)},
		{"invalid_utf8_in_string", []byte("{\"s\":\"\xff\xfe\"}")},
		{"number_overflow_1e500", []byte(`{"n":1e500}`)},
		{"number_underflow_1e_minus_500", []byte(`{"n":1e-500}`)},
		{"scalar_overflow", []byte("1e500")},
		{"scalar_underflow", []byte("1e-500")},
		{"trailing_whitespace", []byte("{\"a\":1}  \n\t ")},
		{"trailing_garbage", []byte(`{"a":1} trailing`)},
		{"two_values", []byte(`{"a":1}{"b":2}`)},
		{"trailing_comma_obj", []byte(`{"a":1,}`)},
		{"trailing_comma_arr", []byte(`[1,2,]`)},
		{"truncated_obj", []byte(`{"a":1`)},
		{"truncated_str", []byte(`{"a":"unterminated`)},
		{"control_char_in_string", []byte("{\"a\":\"\x01\"}")},
		{"bom_prefix", []byte("\xef\xbb\xbf{}")},
		{"xml_doc", []byte("<root><a/></root>")},
		{"csv_doc", []byte("a,b,c\n1,2,3\n")},
		{"depth_10000_ok", append(append(bytes.Repeat([]byte("["), 10000), '1'), bytes.Repeat([]byte("]"), 10000)...)},
		{"depth_10001_rejected", append(append(bytes.Repeat([]byte("["), 10001), '1'), bytes.Repeat([]byte("]"), 10001)...)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := IsJSON(tc.data)
			want := legacyIsJSON(tc.data)
			if got != want {
				t.Fatalf("IsJSON(%q) = %v, stdlib json.Unmarshal = %v", tc.name, got, want)
			}
		})
	}
}

func FuzzIsJSON_MatchesStdlib(f *testing.F) {
	for _, s := range []string{
		"", "{}", "[]", `{"a":1,"a":2}`, "1e500", "1e-500", `"\uD800"`,
		`{"a":1} {}`, `{"a":1,}`, "null", "true", "false", "-0", "0.0",
		"{\"x\":\"\xff\"}", "a,b\n1,2",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		if got, want := IsJSON(data), legacyIsJSON(data); got != want {
			t.Fatalf("IsJSON(%q) = %v, want %v", data, got, want)
		}
	})
}

func TestIsCSV_MatchesLegacySplit(t *testing.T) {
	cases := []string{
		"",
		"plain text",
		"a,b,c",
		"a,b,c\n1,2,3\n",
		"header_no_comma\n1,2,3\n",
		"\n1,2,3",
		",",
		"a,b\r\n1,2\r\n",
	}
	for _, s := range cases {
		b := []byte(s)
		if got, want := IsCSV(b), legacyIsCSV(b); got != want {
			t.Fatalf("IsCSV(%q) = %v, want %v", s, got, want)
		}
	}

	large := append([]byte("col1,col2,col3\n"), bytes.Repeat([]byte("x,y,z\n"), 200000)...)
	allocs := testing.AllocsPerRun(5, func() {
		if !IsCSV(large) {
			t.Fatal("expected CSV")
		}
	})
	if allocs != 0 {
		t.Fatalf("IsCSV allocated %.1f times on large payload, want 0", allocs)
	}
}

func TestIsJSON_And_IsCSV_LargePayloadBoundedAllocsAndProtRead(t *testing.T) {
	// Build a 4 MiB valid JSON payload (~20k items).
	var buf bytes.Buffer
	buf.Grow(4 << 20)
	buf.WriteString(`{"items":[`)
	for i := 0; buf.Len() < (4<<20)-128; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(`{"id":12345,"name":"item-payload-value-0123456789","active":true,"tags":["alpha","beta"]}`)
	}
	buf.WriteString(`]}`)
	raw := buf.Bytes()

	// Map payload into PROT_READ memory on Unix (or immutability-checked copy on
	// non-Unix) so any write into the input slice is caught immediately.
	ro := mapReadOnly(t, raw)

	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	ok := IsJSON(ro)
	runtime.ReadMemStats(&m1)
	if !ok {
		t.Fatal("IsJSON returned false on valid 4 MiB JSON")
	}
	// Old json.Unmarshal(&any) allocated ~60+ MiB; streaming jsontext stays tiny.
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 256<<10 {
		t.Fatalf("IsJSON on 4 MiB payload allocated %d bytes, want <= 256 KiB", alloc)
	}
	if IsCSV(ro) != legacyIsCSV(ro) {
		t.Fatal("IsCSV mismatch on PROT_READ payload")
	}
	if got := GuessContentType(ro); got != "JSON" {
		t.Fatalf("GuessContentType(4 MiB JSON) = %q, want JSON", got)
	}
}

func TestIsJSON_SingleLargeStringBoundedAllocsAndProtRead(t *testing.T) {
	// One single 4 MiB string value (e.g., base64 upload) on PROT_READ memory:
	// reading through *bytes.Buffer lets jsontext scan in place without
	// doubling a 4x (~16 MiB) internal buffer.
	raw := []byte(`{"id":2,"file":"` + strings.Repeat("QUJD", 1<<20) + `"}`)
	ro := mapReadOnly(t, raw)

	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	ok := IsJSON(ro)
	runtime.ReadMemStats(&m1)
	alloc := m1.TotalAlloc - m0.TotalAlloc
	t.Logf("IsJSON single 4 MiB string on PROT_READ: ok=%v alloc=%d bytes", ok, alloc)
	if !ok {
		t.Fatal("IsJSON returned false on valid 4 MiB single-string JSON")
	}
	if !legacyIsJSON(ro) {
		t.Fatal("legacyIsJSON disagreed on 4 MiB single-string JSON")
	}
	if alloc > 64<<10 {
		t.Fatalf("IsJSON on single 4 MiB string allocated %d bytes, want <= 64 KiB", alloc)
	}

	// Trailing garbage after a 4 MiB single string must still be rejected on PROT_READ.
	bad := mapReadOnly(t, append(append([]byte(nil), raw...), []byte(" trailing")...))
	if IsJSON(bad) || legacyIsJSON(bad) {
		t.Fatal("IsJSON must reject trailing garbage after 4 MiB single string")
	}

	// Pooled path (<= 64 KiB): single 40 KiB string on PROT_READ must stay
	// bounded and must not retain heap input slices in the pool after return.
	smallRaw := []byte(`{"id":2,"file":"` + strings.Repeat("QUJD", 10<<10) + `"}`)
	smallRO := mapReadOnly(t, smallRaw)
	if !IsJSON(smallRO) {
		t.Fatal("IsJSON returned false on valid 40 KiB single-string JSON")
	}
	// Warm pool, then verify bounded allocs on a pooled single-string call.
	runtime.GC()
	runtime.ReadMemStats(&m0)
	okSmall := IsJSON(smallRO)
	runtime.ReadMemStats(&m1)
	if !okSmall {
		t.Fatal("IsJSON pooled single-string returned false")
	}
	if allocSmall := m1.TotalAlloc - m0.TotalAlloc; allocSmall > 8<<10 {
		t.Fatalf("IsJSON pooled 40 KiB single string allocated %d bytes, want <= 8 KiB", allocSmall)
	}

	w := func() weak.Pointer[byte] {
		buf := append([]byte(nil), smallRaw...)
		if !IsJSON(buf) {
			t.Fatal("IsJSON heap 40 KiB returned false")
		}
		return weak.Make(&buf[0])
	}()
	runtime.GC()
	if w.Value() != nil {
		t.Fatal("isJSONDecPool retained input slice after IsJSON returned")
	}
}
