package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func legacyHashBody(body []byte, redacted func(string) bool, rejectPathKeys bool) (uint64, bool) {
	v, isJSON := decodeJSONDoc(body)
	if !isJSON {
		return rawBodyPrint(body), true
	}
	if rejectPathKeys && !pathKeys(v) {
		return 0, false
	}
	h, ok := hashJSONValue(v, redacted)
	if !ok {
		return 0, false
	}
	return mix64(h ^ uint64('J')), true
}

func TestStreamBodyPrint_DifferentialAgainstDecodedHash(t *testing.T) {
	cases := []struct {
		name string
		body []byte
	}{
		{"empty", nil},
		{"plain_text", []byte("not json at all")},
		{"empty_obj", []byte(`{}`)},
		{"empty_arr", []byte(`[]`)},
		{"simple_obj", []byte(`{"a":1,"b":"two","c":true,"d":false,"e":null}`)},
		{"reordered_obj", []byte(`{"e":null,"d":false,"c":true,"b":"two","a":1}`)},
		{"duplicate_keys_last_wins", []byte(`{"a":1,"b":2,"a":3}`)},
		{"duplicate_keys_nested", []byte(`{"outer":{"k":"first","k":"second"},"arr":[1,2]}`)},
		{"escaped_strings", []byte(`{"k\u0031":"val\n\t\"\\\u0041"}`)},
		{"neg_zero_vs_zero", []byte(`{"z":-0,"z2":0.0}`)},
		{"large_number_overflow", []byte(`{"big":1e500}`)},
		{"small_number_underflow", []byte(`{"tiny":1e-500}`)},
		{"nested_arrays", []byte(`[[1,2],[3,[4,5]]]`)},
		{"path_key_dot", []byte(`{"a.b":1}`)},
		{"path_key_bracket", []byte(`{"a[0]":1}`)},
		{"trailing_garbage", []byte(`{"a":1} junk`)},
		{"two_json_values", []byte(`{"a":1}{"b":2}`)},
		{"invalid_utf8", []byte("{\"s\":\"\xff\xfe\"}")},
		{"lone_surrogate", []byte(`{"s":"\uD800"}`)},
	}

	// Build a >64-key object (exercises seenSet upgrade path in streamHashValue).
	var wide bytes.Buffer
	wide.WriteByte('{')
	for i := 0; i < 80; i++ {
		if i > 0 {
			wide.WriteByte(',')
		}
		wide.WriteString(`"key_`)
		wide.WriteString(strings.Repeat("k", i%5+1))
		wide.WriteByte('_')
		wide.WriteString(string(rune('a' + (i % 26))))
		wide.WriteString(string(rune('0' + (i / 26))))
		wide.WriteString(`":`)
		wide.WriteString(string(rune('0' + (i % 10))))
	}
	wide.WriteByte('}')
	cases = append(cases, struct {
		name string
		body []byte
	}{"wide_80_keys", wide.Bytes()})

	redactors := []struct {
		name string
		fn   func(string) bool
	}{
		{"none", nil},
		{"redact_two", func(s string) bool { return s == "two" || s == "true" || s == "1" }},
	}

	for _, tc := range cases {
		for _, red := range redactors {
			for _, rejectPath := range []bool{false, true} {
				gotH, gotOK := streamBodyPrint(tc.body, red.fn, rejectPath)
				wantH, wantOK := legacyHashBody(tc.body, red.fn, rejectPath)
				if gotOK != wantOK || (wantOK && gotH != wantH) {
					t.Fatalf("%s (red=%s rejectPath=%v): got (%#x, %v), want (%#x, %v)",
						tc.name, red.name, rejectPath, gotH, gotOK, wantH, wantOK)
				}
			}
		}
	}

	// Commutativity invariants:
	h1, ok1 := bodyPrint([]byte(`{"a":1,"b":{"x":true,"y":[1,2]}}`), nil)
	h2, ok2 := bodyPrint([]byte(`{"b":{"y":[1,2],"x":true},"a":1.0}`), nil)
	if !ok1 || !ok2 || h1 != h2 {
		t.Fatalf("reordered JSON objects must share print: (%#x,%v) vs (%#x,%v)", h1, ok1, h2, ok2)
	}
	hArr1, _ := bodyPrint([]byte(`[1,2]`), nil)
	hArr2, _ := bodyPrint([]byte(`[2,1]`), nil)
	if hArr1 == hArr2 {
		t.Fatal("reordered JSON arrays must NOT share print")
	}
	hEsc1, _ := bodyPrint([]byte(`{"k":"\u0041"}`), nil)
	hEsc2, _ := bodyPrint([]byte(`{"k":"A"}`), nil)
	if hEsc1 != hEsc2 {
		t.Fatalf("escaped vs unescaped string must share print: %#x vs %#x", hEsc1, hEsc2)
	}
	if _, ok := learnPrint([]byte(`{"a.b":1}`)); ok {
		t.Fatal("learnPrint must reject dotted key")
	}
	if _, ok := bodyPrint([]byte(`{"a.b":1}`), nil); !ok {
		t.Fatal("bodyPrint must accept dotted key")
	}
}

func FuzzStreamBodyPrint_MatchesDecodedHash(f *testing.F) {
	for _, s := range []string{
		`{}`, `[]`, `{"a":1,"b":"x"}`, `{"a":1,"a":2}`, `{"a.b":1}`,
		`{"s":"\u0041\n"}`, `{"n":-0}`, `not-json`, `{"a":1} extra`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		redactors := []func(string) bool{
			nil,
			func(s string) bool { return s == "secret" || s == "123" || s == "true" || s == "null" },
		}
		for _, red := range redactors {
			for _, rejectPath := range []bool{false, true} {
				gotH, gotOK := streamBodyPrint(data, red, rejectPath)
				wantH, wantOK := legacyHashBody(data, red, rejectPath)
				if gotOK != wantOK || (wantOK && gotH != wantH) {
					t.Fatalf("red=%v rejectPath=%v data=%q: got (%#x,%v), want (%#x,%v)",
						red != nil, rejectPath, data, gotH, gotOK, wantH, wantOK)
				}
			}
		}
	})
}

func TestStreamBodyPrint_LargePayloadBoundedAllocsAndProtRead(t *testing.T) {
	var buf bytes.Buffer
	buf.Grow(4 << 20)
	buf.WriteString(`{"records":[`)
	for i := 0; buf.Len() < (4<<20)-128; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(`{"id":99,"msg":"plain-text-record-payload-0123456789abcdef","ok":true,"n":3.14}`)
	}
	buf.WriteString(`]}`)
	raw := buf.Bytes()

	ro := mapReadOnly(t, raw)

	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	h1, ok1 := bodyPrint(ro, nil)
	h2, ok2 := learnPrint(ro)
	runtime.ReadMemStats(&m1)
	if !ok1 || !ok2 || h1 != h2 {
		t.Fatalf("4 MiB prints failed or diverged: (%#x,%v) vs (%#x,%v)", h1, ok1, h2, ok2)
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 512<<10 {
		t.Fatalf("bodyPrint+learnPrint on 4 MiB JSON allocated %d bytes, want <= 512 KiB", alloc)
	}
}

func TestStreamBodyPrint_SingleLargeStringBoundedAllocsAndProtRead(t *testing.T) {
	// One single 4 MiB JSON string value (e.g., base64 upload) on PROT_READ memory:
	// reading through *bytes.Buffer lets jsontext scan in place without 4x
	// buffer doubling (~16 MiB).
	payload := strings.Repeat("QUJD", 1<<20)
	raw := []byte(`{"id":2,"file":"` + payload + `"}`)
	reordered := []byte(`{"file":"` + payload + `","id":2}`)
	ro := mapReadOnly(t, raw)
	roReordered := mapReadOnly(t, reordered)

	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	hBody, okBody := bodyPrint(ro, nil)
	runtime.ReadMemStats(&m1)
	allocBody := m1.TotalAlloc - m0.TotalAlloc

	runtime.GC()
	runtime.ReadMemStats(&m0)
	hLearn, okLearn := learnPrint(ro)
	runtime.ReadMemStats(&m1)
	allocLearn := m1.TotalAlloc - m0.TotalAlloc

	t.Logf("streamBodyPrint single 4 MiB string on PROT_READ: bodyPrint alloc=%d bytes, learnPrint alloc=%d bytes", allocBody, allocLearn)

	if !okBody || !okLearn || hBody != hLearn {
		t.Fatalf("4 MiB single-string prints failed or diverged: (%#x,%v) vs (%#x,%v)", hBody, okBody, hLearn, okLearn)
	}
	if allocBody > 64<<10 {
		t.Fatalf("bodyPrint on single 4 MiB string allocated %d bytes, want <= 64 KiB", allocBody)
	}
	if allocLearn > 64<<10 {
		t.Fatalf("learnPrint on single 4 MiB string allocated %d bytes, want <= 64 KiB", allocLearn)
	}

	// Differential parity against decodeJSONDoc + hashJSONValue and key-order commutativity.
	wantH, wantOK := legacyHashBody(ro, nil, false)
	if !wantOK || hBody != wantH {
		t.Fatalf("4 MiB single-string bodyPrint (%#x,%v) != legacy (%#x,%v)", hBody, okBody, wantH, wantOK)
	}
	hReordered, okReordered := bodyPrint(roReordered, nil)
	if !okReordered || hReordered != hBody {
		t.Fatalf("reordered 4 MiB single-string print (%#x,%v) != (%#x,%v)", hReordered, okReordered, hBody, okBody)
	}

	// Pooled path (<= 64 KiB): single 40 KiB string must stay bounded on PROT_READ
	// and must not retain heap slices in bodyPrintDecPool after return.
	smallRaw := []byte(`{"id":2,"file":"` + strings.Repeat("QUJD", 10<<10) + `"}`)
	smallRO := mapReadOnly(t, smallRaw)
	hSmallWant, okSmallWant := legacyHashBody(smallRO, nil, false)
	if !okSmallWant {
		t.Fatal("legacyHashBody failed on 40 KiB single string")
	}
	// Warm pool, then assert bounded allocs.
	_, _ = bodyPrint(smallRO, nil)
	runtime.GC()
	runtime.ReadMemStats(&m0)
	hSmall, okSmall := bodyPrint(smallRO, nil)
	runtime.ReadMemStats(&m1)
	if !okSmall || hSmall != hSmallWant {
		t.Fatalf("pooled 40 KiB single-string print (%#x,%v) != (%#x,%v)", hSmall, okSmall, hSmallWant, okSmallWant)
	}
	if allocSmall := m1.TotalAlloc - m0.TotalAlloc; allocSmall > 8<<10 {
		t.Fatalf("pooled 40 KiB single-string bodyPrint allocated %d bytes, want <= 8 KiB", allocSmall)
	}

	w := func() weak.Pointer[byte] {
		buf := append([]byte(nil), smallRaw...)
		if _, ok := bodyPrint(buf, nil); !ok {
			t.Fatal("bodyPrint heap 40 KiB returned false")
		}
		return weak.Make(&buf[0])
	}()
	runtime.GC()
	if w.Value() != nil {
		t.Fatal("bodyPrintDecPool retained input slice after streamBodyPrint returned")
	}
}

func TestRecordedBodyType_SeparateWeakCacheAndDefaultModeHeap(t *testing.T) {
	// 1. Calling recordedBodyType must NOT populate parsedRecordings.
	m := &models.Mock{
		Kind: models.HTTP,
		Name: "bodytype-only",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://api.example/v1/orders?a=1&b=2",
				Header: map[string]string{"Host": "api.example", "Content-Type": "application/json"},
				Body:   `{"id":1,"ok":true}`,
			},
		},
	}
	beforeParses := recordedParsings.Load()
	if got := recordedBodyType(m); got != models.JSON {
		t.Fatalf("recordedBodyType = %q, want JSON", got)
	}
	if got := recordedParsings.Load() - beforeParses; got != 0 {
		t.Fatalf("recordedBodyType parsed %d parsedRecordings entries, want 0", got)
	}
	if _, loaded := parsedRecordings.Load(uintptr(unsafe.Pointer(m))); loaded {
		t.Fatal("recordedBodyType populated parsedRecordings")
	}

	// 2. Stale-address isolation: another mock's entry at m's address is ignored
	// and its cleanup must not drop m's own entry.
	other := &models.Mock{
		Kind: models.HTTP,
		Name: "other-bt",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://api.example/other", Body: `<xml/>`},
		},
	}
	addr := uintptr(unsafe.Pointer(m))
	stale := &cachedBodyType{
		mock:      weak.Make(other),
		req:       weak.Make(m.Spec.HTTPReq),
		bodyLen:   len(m.Spec.HTTPReq.Body),
		bodySmall: m.Spec.HTTPReq.Body,
		typ:       models.XML,
	}
	recordedBodyTypes.Store(addr, stale)
	if got := recordedBodyType(m); got != models.JSON {
		t.Fatalf("read %q through another mock's cachedBodyType, want JSON", got)
	}
	forgetRecordedBodyType(bodyTypeCleanupKey{addr: addr, mock: stale.mock})
	if v, ok := recordedBodyTypes.Load(addr); !ok || v.(*cachedBodyType).mock.Value() != m {
		t.Fatal("another mock's cleanup dropped m's cachedBodyType entry")
	}
	runtime.KeepAlive(other)

	// 3. ExactViewVerify catches a tampered cachedBodyType entry on both
	// recordedBodyType and parsedOf.
	wasVerify := integrations.ExactViewVerify.Load()
	integrations.ExactViewVerify.Store(true)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	v, ok := recordedBodyTypes.Load(addr)
	if !ok {
		t.Fatal("expected cachedBodyType entry for m")
	}
	v.(*cachedBodyType).typ = models.XML
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "cached bodyType of bodytype-only") {
				t.Fatalf("recordedBodyType verify recover() = %v, want cached bodyType panic", r)
			}
		}()
		recordedBodyType(m)
	}()
	// Populate parsedRecordings once, then verify parsedOf checks recordedBodyTypes too.
	if v, ok := recordedBodyTypes.Load(addr); ok {
		v.(*cachedBodyType).typ = models.JSON
	}
	parsedOf(m)
	if v, ok := recordedBodyTypes.Load(addr); ok {
		v.(*cachedBodyType).typ = models.XML
	}
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "cached bodyType of bodytype-only") {
				t.Fatalf("parsedOf verify recover() = %v, want cached bodyType panic", r)
			}
		}()
		parsedOf(m)
	}()
	if v, ok := recordedBodyTypes.Load(addr); ok {
		v.(*cachedBodyType).typ = models.JSON
	}
	integrations.ExactViewVerify.Store(wasVerify)

	// 4. GC cleanup: entry drops when mock is collected, and a single GC frees
	// both HTTPReq and large Body backing array immediately (zero retention).
	goneAddr, goneMock, goneReq, goneBody := func() (uintptr, weak.Pointer[models.Mock], weak.Pointer[models.HTTPReq], weak.Pointer[byte]) {
		gm := &models.Mock{
			Kind: models.HTTP,
			Name: "gone-bt",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://api.example/gone",
					Body:   `{"pad":"` + strings.Repeat("z", 1<<20) + `"}`,
				},
			},
		}
		if got := recordedBodyType(gm); got != models.JSON {
			t.Fatalf("recordedBodyType(gone) = %q, want JSON", got)
		}
		return uintptr(unsafe.Pointer(gm)), weak.Make(gm), weak.Make(gm.Spec.HTTPReq), weak.Make(unsafe.StringData(gm.Spec.HTTPReq.Body))
	}()
	runtime.GC()
	if goneReq.Value() != nil {
		t.Error("recordedBodyTypes retained HTTPReq past the GC that freed the mock")
	}
	if goneBody.Value() != nil {
		t.Error("recordedBodyTypes retained large Body past the GC that freed the mock")
	}
	held := func() bool {
		v, ok := recordedBodyTypes.Load(goneAddr)
		return ok && v.(*cachedBodyType).mock == goneMock
	}
	for i := 0; i < 1000 && held(); i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if held() {
		t.Fatal("recordedBodyTypes entry was not cleaned up after mock collection")
	}

	// 5. Default-mode heap growth over 20,000 recordings with 10 headers each
	// (200 B and 2,000 B bodies): must stay well below parsedRecordings (~2.2 KB/mock)
	// and create zero parsedRecordings entries.
	const count = 20000
	for _, bodySize := range []int{200, 2000} {
		mocks := make([]*models.Mock, count)
		for i := range mocks {
			hdr := map[string]string{"Host": "api.example", "Content-Type": "application/json"}
			for j := 0; j < 8; j++ {
				hdr[fmt.Sprintf("X-Header-%d", j)] = "some value"
			}
			mocks[i] = &models.Mock{
				Kind: models.HTTP,
				Name: fmt.Sprintf("heap-%d-%d", bodySize, i),
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    fmt.Sprintf("http://api.example/v1/orders?x=%d", i),
						Header: hdr,
						Body:   fmt.Sprintf(`{"id":%d,"pad":"%s"}`, i, strings.Repeat("p", bodySize)),
					},
				},
			}
		}
		heapNow := func() uint64 {
			runtime.GC()
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			return ms.HeapAlloc
		}
		parses0 := recordedParsings.Load()
		h0 := heapNow()
		for _, mk := range mocks {
			if got := recordedBodyType(mk); got != models.JSON {
				t.Fatalf("recordedBodyType = %q, want JSON", got)
			}
		}
		h1 := heapNow()
		parses1 := recordedParsings.Load()
		var perMock uint64
		if h1 > h0 {
			perMock = (h1 - h0) / count
		}
		t.Logf("20000 recordings (body=%d B, 10 headers): recordedBodyTypes heap=%d B/mock, parsedRecordings delta=%d",
			bodySize, perMock, parses1-parses0)
		if parses1 != parses0 {
			t.Fatalf("recordedBodyType materialized %d parsedRecordings entries, want 0", parses1-parses0)
		}
		limit := uint64(1024)
		if bodySize > smallRecordedBodyLimit {
			limit = 800
		}
		if perMock > limit {
			t.Fatalf("recordedBodyType heap growth for body=%d B = %d B/mock, want <= %d B/mock", bodySize, perMock, limit)
		}
		runtime.KeepAlive(mocks)
	}
}

func TestMatchMockBodyType_ByteIdenticalShortCircuitAndCache(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	bigJSON := `{"blob":"` + strings.Repeat("a", 2<<20) + `"}`
	m := &models.Mock{
		Kind: models.HTTP,
		Name: "big-json",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://api.example/big",
				Body:   bigJSON,
			},
		},
	}

	// Identical bytes short-circuit without calling GuessContentType or copying.
	reqBytes := []byte(bigJSON)
	var reqType models.BodyType
	var reqTypeRead bool
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	ok := h.matchMockBodyType(m, reqBytes, &reqType, &reqTypeRead)
	runtime.ReadMemStats(&m1)
	if !ok {
		t.Fatal("byte-identical bodies should match")
	}
	if reqTypeRead {
		t.Fatal("byte-identical short-circuit should not have parsed reqBodyType")
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 8<<10 {
		t.Fatalf("matchMockBodyType identical fast-path allocated %d bytes, want <= 8 KiB", alloc)
	}

	// Non-identical JSON bodies still match via cached recordedBodyType + once-per-call reqType.
	diffJSON := []byte(`{"blob":"b"}`)
	if !h.matchMockBodyType(m, diffJSON, &reqType, &reqTypeRead) {
		t.Fatal("two JSON bodies should match")
	}
	if !reqTypeRead || reqType != models.JSON {
		t.Fatalf("reqType = (%q, %v), want (JSON, true)", reqType, reqTypeRead)
	}
	// Non-JSON body must NOT match JSON mock.
	reqTypeRead = false
	if h.matchMockBodyType(m, []byte("<xml/>"), &reqType, &reqTypeRead) {
		t.Fatal("XML body must not match JSON mock")
	}
	if got := recordedBodyType(m); got != pkg.GuessContentType([]byte(bigJSON)) {
		t.Fatalf("recordedBodyType = %q, want %q", got, pkg.GuessContentType([]byte(bigJSON)))
	}

	// Mutating m.Spec.HTTPReq.Body in place from JSON to XML must invalidate
	// the cached BodyType so a stale cache never lets a mismatched body pass.
	m.Spec.HTTPReq.Body = "<xml><item>1</item></xml>"
	reqTypeRead = false
	if h.matchMockBodyType(m, diffJSON, &reqType, &reqTypeRead) {
		t.Fatal("mutated XML mock must NOT match JSON request via stale cached BodyType")
	}
	reqTypeRead = false
	if !h.matchMockBodyType(m, []byte("<other/>"), &reqType, &reqTypeRead) {
		t.Fatal("mutated XML mock should match XML request")
	}

	// Same-length Body sharing identical first/last 8 bytes must invalidate cache.
	m.Spec.HTTPReq.Body = `{"header":"xxxxxxxx"}`
	if got := recordedBodyType(m); got != models.JSON {
		t.Fatalf("recordedBodyType(valid JSON) = %q, want JSON", got)
	}
	m.Spec.HTTPReq.Body = string([]byte(`{"header":!xxxxxxxx"}`))
	runtime.GC()
	if got := recordedBodyType(m); got == models.JSON {
		t.Fatalf("same-len/same-ends mutated body returned stale JSON BodyType")
	}

	// Mutable BodyRaw (BodyUndecoded == true) must never return a stale cached
	// BodyType when mutated in place (same pointer, length, and head/tail bytes).
	raw := []byte(`{"header":"xxxxxxxx"}`)
	mRaw := &models.Mock{
		Kind: models.HTTP,
		Name: "raw-json",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:        models.Method("POST"),
				URL:           "http://api.example/raw",
				BodyUndecoded: true,
				BodyRaw:       raw,
			},
		},
	}
	if got := recordedBodyType(mRaw); got != models.JSON {
		t.Fatalf("recordedBodyType(BodyRaw JSON) = %q, want JSON", got)
	}
	raw[10] = '!'
	if got := recordedBodyType(mRaw); got == models.JSON {
		t.Fatalf("in-place mutated BodyRaw returned stale JSON BodyType")
	}

	// Non-heap PROT_READ mmap (> 256 B) string must never panic and must
	// cache cleanly without copying or mutating the mapping.
	bigJSONRO := `{"items":[` + strings.Repeat(`"abcdefghij",`, 64) + `"z"]}`
	ro := mapReadOnly(t, []byte(bigJSONRO))
	mRO := &models.Mock{
		Kind: models.HTTP,
		Name: "ro-large-json",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://api.example/ro",
				Body:   unsafe.String(&ro[0], len(ro)),
			},
		},
	}
	if got := recordedBodyType(mRO); got != models.JSON {
		t.Fatalf("recordedBodyType(PROT_READ large JSON) = %q, want JSON", got)
	}
	if got := recordedBodyType(mRO); got != models.JSON {
		t.Fatalf("cached recordedBodyType(PROT_READ large JSON) = %q, want JSON", got)
	}
	// Mutating large (> 256 B) body to same-length invalid JSON must invalidate.
	mRO.Spec.HTTPReq.Body = `{"items":[` + strings.Repeat(`!abcdefghij!,`, 64) + `"z"]}`
	if got := recordedBodyType(mRO); got == models.JSON {
		t.Fatalf("mutated large body returned stale JSON BodyType")
	}
}

func TestRealMatchPath_NonHeapRodataAndMmapStrings(t *testing.T) {
	// Exercise the real HTTP matcher path (MatchBodyType, SchemaMatch,
	// strictMatch, learnedMatchOf, and StatefulSequenceKey) on both a
	// compile-time .rodata literal body and a PROT_READ mmap (> 256 B) body.
	const rodataBody = `{"kind":"rodata","id":7,"items":["a","b"]}`
	mmapRaw := `{"kind":"mmap","id":9,"pad":"` + strings.Repeat("p", 512) + `"}`
	ro := mapReadOnly(t, []byte(mmapRaw))
	mmapBody := unsafe.String(&ro[0], len(ro))

	mRodata := answered(onHost("rodata-mock", "/nonheap", "api.example"), time.Millisecond, 200, `{"ok":"rodata"}`)
	mRodata.Spec.HTTPReq.Method = models.Method("POST")
	mRodata.Spec.HTTPReq.Header = map[string]string{"Host": "api.example", "Content-Type": "application/json"}
	mRodata.Spec.HTTPReq.Body = rodataBody
	mRodata.TestModeInfo.Lifetime = models.LifetimePerTest
	mRodata.MarkPooled()

	mMmap := answered(onHost("mmap-mock", "/nonheap", "api.example"), 2*time.Millisecond, 200, `{"ok":"mmap"}`)
	mMmap.Spec.HTTPReq.Method = models.Method("POST")
	mMmap.Spec.HTTPReq.Header = map[string]string{"Host": "api.example", "Content-Type": "application/json"}
	mMmap.Spec.HTTPReq.Body = mmapBody
	mMmap.TestModeInfo.Lifetime = models.LifetimePerTest
	mMmap.MarkPooled()

	if _, ok := models.StatefulSequenceKey(mRodata); !ok {
		t.Fatal("StatefulSequenceKey(rodata) = false")
	}
	if _, ok := models.StatefulSequenceKey(mMmap); !ok {
		t.Fatal("StatefulSequenceKey(mmap) = false")
	}

	var noVerify atomic.Bool
	h := &HTTP{Logger: zap.NewNop(), verify: &noVerify}
	db := &mockMemDb{mocks: []*models.Mock{mRodata, mMmap}}

	for _, tc := range []struct {
		name     string
		body     []byte
		wantName string
	}{
		{"rodata_literal", []byte(rodataBody), "rodata-mock"},
		{"mmap_prot_read", ro, "mmap-mock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &req{
				method: "POST",
				url:    &url.URL{Path: "/nonheap"},
				header: nethttp.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
				body:   tc.body,
			}

			// Real SchemaMatch -> ExactBodyMatch path (calls MatchBodyType ->
			// recordedBodyType + pkg.IsJSON on both .rodata and mmap strings).
			matched, err := h.SchemaMatch(context.Background(), in, []*models.Mock{mRodata, mMmap}, nil, nil, false)
			if err != nil {
				t.Fatalf("SchemaMatch(%s): %v", tc.name, err)
			}
			if len(matched) != 2 {
				t.Fatalf("SchemaMatch(%s) returned %d mocks, want 2", tc.name, len(matched))
			}
			ok, best := h.ExactBodyMatch(tc.body, matched)
			if !ok || best == nil || best.Name != tc.wantName {
				t.Fatalf("ExactBodyMatch(%s) = (%v, %v), want %s", tc.name, ok, best, tc.wantName)
			}

			// Real strict + learned path (calls bodyPrint / learnPrint / recordedParts).
			live := liveParts(context.Background(), in)
			group, _, err := h.learnedGroupOfLazy(context.Background(), db, db, nil, live, func() learn.Shape {
				return learnNoise{}.shape(live, sameDest)
			}, learnNoise{}, false)
			if err != nil {
				t.Fatalf("learnedGroupOfLazy(%s): %v", tc.name, err)
			}
			if len(group) == 0 {
				t.Fatalf("learnedGroupOfLazy(%s) returned empty group", tc.name)
			}
			if _, ok := bodyPrint(tc.body, nil); !ok {
				t.Fatalf("bodyPrint(%s) = false", tc.name)
			}
		})
	}
}

func TestLearnedGroupOf_EmptyCandidatesSkipsLiveShape(t *testing.T) {
	mPlain := answered(onHost("plain-1", "/items", "api.example"), time.Millisecond, 200, `{"ok":true}`)
	mPlain.Spec.HTTPReq.Method = models.Method("POST")
	mPlain.Spec.HTTPReq.Header = map[string]string{"Host": "api.example"}
	mPlain.Spec.HTTPReq.Body = `{"big":"payload"}`
	mPlain.TestModeInfo.Lifetime = models.LifetimePerTest

	// Empty store: learnedGroupOfLazy must not call liveShapeFn at all.
	var noVerify atomic.Bool
	h := &HTTP{Logger: zap.NewNop(), verify: &noVerify}
	emptyDb := &mockMemDb{}
	var shapeCalls atomic.Int32
	live := liveParts(context.Background(), &req{
		method: "POST",
		url:    &url.URL{Path: "/items"},
		header: nethttp.Header{"Host": {"api.example"}},
		body:   []byte(`{"big":"payload"}`),
	})
	group, _, err := h.learnedGroupOfLazy(context.Background(), emptyDb, emptyDb, nil, live, func() learn.Shape {
		shapeCalls.Add(1)
		return learnNoise{}.shape(live, sameDest)
	}, learnNoise{}, false)
	if err != nil {
		t.Fatalf("learnedGroupOfLazy empty: %v", err)
	}
	if len(group) != 0 {
		t.Fatalf("expected empty group on empty store, got %d", len(group))
	}
	if shapeCalls.Load() != 0 {
		t.Fatalf("liveShapeFn was called %d times on empty store, want 0", shapeCalls.Load())
	}

	// Non-empty store with a matching recording (even with zero prior ReqBodyNoise,
	// as during the learn pass): liveShapeFn MUST be called and place the candidate.
	dbPlain := &mockMemDb{mocks: []*models.Mock{mPlain}}
	group2, _, err := h.learnedGroupOfLazy(context.Background(), dbPlain, dbPlain, nil, live, func() learn.Shape {
		shapeCalls.Add(1)
		return learnNoise{}.shape(live, sameDest)
	}, learnNoise{}, false)
	if err != nil {
		t.Fatalf("learnedGroupOfLazy plain: %v", err)
	}
	if shapeCalls.Load() == 0 {
		t.Fatal("liveShapeFn was NOT called when a candidate existed")
	}
	if len(group2) != 1 || group2[0].Name != "plain-1" {
		t.Fatalf("got group %v, want [plain-1]", group2)
	}
}
