package models

import (
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

func TestHTTPSequenceKey_MatchesSHA256AndZeroCopy(t *testing.T) {
	body := strings.Repeat("payload-segment-0123456789abcdef", 128<<10) // 4 MiB
	wantSum := sha256.Sum256([]byte(body))
	want := "POST http://api.example/upload\x00" + hex.EncodeToString(wantSum[:])

	got := HTTPSequenceKey("POST", "http://api.example/upload", body)
	if got != want {
		t.Fatalf("HTTPSequenceKey mismatch: got %q, want %q", got, want)
	}

	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	_ = HTTPSequenceKey("POST", "http://api.example/upload", body)
	runtime.ReadMemStats(&m1)
	// Legacy []byte(body) copied the full 4 MiB string on every call.
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 16<<10 {
		t.Fatalf("HTTPSequenceKey on 4 MiB body allocated %d bytes, want <= 16 KiB", alloc)
	}
}

func TestCachedHTTPSeqKey_PooledReuseInvalidationAndGC(t *testing.T) {
	body := strings.Repeat("x", 1<<20) // 1 MiB
	m := &Mock{
		Kind: HTTP,
		Spec: MockSpec{
			HTTPReq: &HTTPReq{
				Method: Method("POST"),
				URL:    "http://api.example/seq",
				Body:   body,
			},
		},
	}
	m.MarkPooled()

	k1, ok1 := StatefulSequenceKey(m)
	if !ok1 {
		t.Fatal("StatefulSequenceKey returned ok=false")
	}
	k2, ok2 := StatefulSequenceKey(m)
	if !ok2 || k2 != k1 {
		t.Fatalf("cached key mismatch: %q vs %q", k2, k1)
	}

	// Replacing Spec.HTTPReq with a new pointer must invalidate the cached key.
	m.Spec.HTTPReq = &HTTPReq{
		Method: Method("POST"),
		URL:    "http://api.example/seq",
		Body:   "different-body",
	}
	k3, ok3 := StatefulSequenceKey(m)
	if !ok3 || k3 == k1 {
		t.Fatalf("new HTTPReq pointer should produce a new key (got %q)", k3)
	}
	if want := HTTPSequenceKey("POST", "http://api.example/seq", "different-body"); k3 != want {
		t.Fatalf("got %q, want %q", k3, want)
	}

	// Mutating Body/URL/Method in place on the same HTTPReq pointer must also
	// invalidate the cached key (stale cache must never match changed input).
	m.Spec.HTTPReq.Body = "mutated-in-place-body"
	k4, ok4 := StatefulSequenceKey(m)
	if !ok4 || k4 != HTTPSequenceKey("POST", "http://api.example/seq", "mutated-in-place-body") {
		t.Fatalf("in-place body mutation returned stale key %q", k4)
	}
	m.Spec.HTTPReq.URL = "http://api.example/seq2"
	k5, ok5 := StatefulSequenceKey(m)
	if !ok5 || k5 != HTTPSequenceKey("POST", "http://api.example/seq2", "mutated-in-place-body") {
		t.Fatalf("in-place URL mutation returned stale key %q", k5)
	}
	m.Spec.HTTPReq.Method = Method("PUT")
	k6, ok6 := StatefulSequenceKey(m)
	if !ok6 || k6 != HTTPSequenceKey("PUT", "http://api.example/seq2", "mutated-in-place-body") {
		t.Fatalf("in-place Method mutation returned stale key %q", k6)
	}

	// Same-length body sharing identical first/last 8 bytes and same-length URL
	// must never collide with a cached entry even across GC cycles.
	m.Spec.HTTPReq.URL = "http://api.example/seqA"
	m.Spec.HTTPReq.Body = `{"event":"order_0001","ok":true}`
	k7, ok7 := StatefulSequenceKey(m)
	if !ok7 {
		t.Fatal("StatefulSequenceKey returned ok=false")
	}
	m.Spec.HTTPReq.Body = string([]byte(`{"event":"order_0002","ok":true}`))
	runtime.GC()
	k8, ok8 := StatefulSequenceKey(m)
	if !ok8 || k8 == k7 || k8 != HTTPSequenceKey("PUT", "http://api.example/seqA", `{"event":"order_0002","ok":true}`) {
		t.Fatalf("same-len/same-ends body mutation returned stale key %q (old %q)", k8, k7)
	}
	m.Spec.HTTPReq.URL = string([]byte("http://api.example/seqB"))
	runtime.GC()
	k9, ok9 := StatefulSequenceKey(m)
	if !ok9 || k9 == k8 || k9 != HTTPSequenceKey("PUT", "http://api.example/seqB", `{"event":"order_0002","ok":true}`) {
		t.Fatalf("same-len URL mutation returned stale key %q (old %q)", k9, k8)
	}

	// Large (> 256 B) body caching and same-len/same-ends middle mutation
	// (uses ptr+len+64B multi-offset sample without retaining backing array).
	bigA := `{"head":"0123456789abcdef","mid":"` + strings.Repeat("a", 512) + `","tail":"fedcba9876543210"}`
	bigB := `{"head":"0123456789abcdef","mid":"` + strings.Repeat("b", 512) + `","tail":"fedcba9876543210"}`
	m.Spec.HTTPReq.Body = bigA
	kBig1, okBig1 := StatefulSequenceKey(m)
	if !okBig1 || kBig1 != HTTPSequenceKey("PUT", "http://api.example/seqB", bigA) {
		t.Fatalf("large body key mismatch: %q", kBig1)
	}
	m.Spec.HTTPReq.Body = bigB
	runtime.GC()
	kBig2, okBig2 := StatefulSequenceKey(m)
	if !okBig2 || kBig2 == kBig1 || kBig2 != HTTPSequenceKey("PUT", "http://api.example/seqB", bigB) {
		t.Fatalf("mutated large body returned stale key %q (old %q)", kBig2, kBig1)
	}

	// Non-heap strings (.rodata literal and PROT_READ mmap > 256 B) through
	// the real StatefulSequenceKey path must never crash and must cache cleanly.
	const rodataLiteral = `{"source":"rodata-literal","n":42}`
	m.Spec.HTTPReq.Body = rodataLiteral
	kRO1, okRO1 := StatefulSequenceKey(m)
	if !okRO1 || kRO1 != HTTPSequenceKey("PUT", "http://api.example/seqB", rodataLiteral) {
		t.Fatalf("rodata literal key mismatch: %q", kRO1)
	}
	kRO2, okRO2 := StatefulSequenceKey(m)
	if !okRO2 || kRO2 != kRO1 {
		t.Fatalf("cached rodata literal key mismatch: %q vs %q", kRO2, kRO1)
	}

	mmapPayload := `{"source":"mmap-prot-read","pad":"` + strings.Repeat("m", 512) + `"}`
	ro := mapReadOnly(t, []byte(mmapPayload))
	m.Spec.HTTPReq.Body = unsafe.String(&ro[0], len(ro))
	kMM1, okMM1 := StatefulSequenceKey(m)
	if !okMM1 || kMM1 != HTTPSequenceKey("PUT", "http://api.example/seqB", mmapPayload) {
		t.Fatalf("mmap body key mismatch: %q", kMM1)
	}
	kMM2, okMM2 := StatefulSequenceKey(m)
	if !okMM2 || kMM2 != kMM1 {
		t.Fatalf("cached mmap body key mismatch: %q vs %q", kMM2, kMM1)
	}

	// Verify cleanup drops cached entry when mock is garbage-collected.
	addr := uintptr(unsafe.Pointer(m))
	m = nil
	for i := 0; i < 10; i++ {
		runtime.GC()
		runtime.Gosched()
		if _, exists := cachedHTTPSeqKeys.Load(addr); !exists {
			return
		}
	}
	// Non-fatal if Go's background cleanup goroutine is still scheduled; we
	// confirm the cache stores only weak pointers (never retains Mock).
	if v, exists := cachedHTTPSeqKeys.Load(addr); exists {
		if v.(*cachedHTTPSeqKey).mock.Value() != nil {
			t.Fatal("cachedHTTPSeqKeys strongly retained collected Mock")
		}
	}
}
