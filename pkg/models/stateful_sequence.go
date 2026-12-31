package models

import (
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"strings"
	"sync"
	"unsafe"
	"weak"
)

// A stateful dependency is a request recorded several times with successive
// responses (a counter, a created-then-read row). The HTTP matcher's
// stateful cursor (cursorPick) serves the recordings of one request in record
// order and then saturates on the last (ConsumeCursorSaturate).

// perTestSequencePrefix marks the sequence of per-test recordings
// (StatefulSequenceKey).
const perTestSequencePrefix = "perTest\x00"

// StatefulSequenceKey is the identity the HTTP matcher's stateful cursor
// (cursorPick) groups m's recordings by, and whether m is one it walks: an
// HTTP mock DeriveLifetime gives the record-order cursor
// (ConsumeCursorSaturate). Recordings with the same key are one sequence: the
// same method, URL and body (byte-exact), and the same lifetime class:
// per-test recordings (a recorder that states lifetimes writes them) form
// their own sequences, apart from reusable ones (IsPerTestSequenceKey); a
// replay further narrows a per-test sequence to the open test's own
// recordings, or to those no open test owns.
//
// It is not the identity of every walk. Under the proven switch the strict
// and variable passes (strictCursorPick, pickHit) walk every cursor recording
// that fits the call, which can differ at a noise-excused body field or at a
// variable's place, and so have different keys: those walks have no fixed
// key.
//
// A mock not derived yet is derived on a copy, without a side effect: it does
// not count in LegacyKindFallbackFires, which measures the mocks a replay
// loads to serve, and m is left as it was.
func StatefulSequenceKey(m *Mock) (string, bool) {
	if m == nil || m.Kind != HTTP {
		return "", false
	}
	if d := m.onDisk; d != nil {
		if d.httpCall == nil || !d.httpCall.hasSequence {
			return "", false
		}
	} else if m.Spec.HTTPReq == nil {
		return "", false
	}
	info := m.TestModeInfo
	if !info.LifetimeDerived {
		c := *m
		c.derive(false)
		info = c.TestModeInfo
	}
	if info.Consume != ConsumeCursorSaturate {
		return "", false
	}
	key := httpRequestSequenceKey(m)
	if info.Lifetime == LifetimePerTest {
		key = perTestSequencePrefix + key
	}
	return key, true
}

type cachedHTTPSeqKey struct {
	mock       weak.Pointer[Mock]
	req        weak.Pointer[HTTPReq]
	method     Method
	bodyLen    int
	bodyPtr    uintptr
	bodySmall  string
	bodySample [64]byte
	key        string
}

const smallBodyCacheLimit = 256

// sampleBody64 captures 64 bytes spread across a large (>256B) string without
// retaining its backing array, used alongside pointer and length to detect
// in-place replacements on a reused HTTPReq.
func sampleBody64(s string) [64]byte {
	var out [64]byte
	n := len(s)
	copy(out[0:16], s[0:16])
	copy(out[16:32], s[n/3:n/3+16])
	copy(out[32:48], s[(2*n)/3:(2*n)/3+16])
	copy(out[48:64], s[n-16:n])
	return out
}

func (e *cachedHTTPSeqKey) matchesBody(body string) bool {
	if e.bodyLen != len(body) {
		return false
	}
	if len(body) == 0 {
		return true
	}
	if len(body) <= smallBodyCacheLimit {
		return e.bodySmall == body
	}
	return e.bodyPtr == uintptr(unsafe.Pointer(unsafe.StringData(body))) &&
		e.bodySample == sampleBody64(body)
}

type httpSeqCleanupKey struct {
	addr uintptr
	mock weak.Pointer[Mock]
}

// cachedHTTPSeqKeys caches HTTPSequenceKey per pooled HTTP Mock without adding
// any field to models.Mock or retaining the Mock/HTTPReq/Body backing arrays.
// Entries are dropped automatically when the Mock is garbage-collected.
var cachedHTTPSeqKeys sync.Map // uintptr -> *cachedHTTPSeqKey

func forgetHTTPSeqKey(k httpSeqCleanupKey) {
	if v, ok := cachedHTTPSeqKeys.Load(k.addr); ok && v.(*cachedHTTPSeqKey).mock == k.mock {
		cachedHTTPSeqKeys.CompareAndDelete(k.addr, v)
	}
}

// httpRequestSequenceKey is HTTPSequenceKey of m's request, an HTTP mock with
// one: from its payload when in memory, else what LeavePayloadOnDisk kept.
func httpRequestSequenceKey(m *Mock) string {
	if d := m.onDisk; d != nil {
		if hc := d.httpCall; hc != nil {
			return hc.sequence
		}
		return ""
	}
	if m.Pooled() {
		r := m.Spec.HTTPReq
		addr := uintptr(unsafe.Pointer(m))
		urlStart := len(r.Method) + 1
		urlEnd := urlStart + len(r.URL)
		wantKeyLen := urlEnd + 1 + sha256.Size*2
		if v, ok := cachedHTTPSeqKeys.Load(addr); ok {
			e := v.(*cachedHTTPSeqKey)
			if e.mock.Value() == m && e.req.Value() == r &&
				e.method == r.Method &&
				len(e.key) == wantKeyLen && e.key[urlStart:urlEnd] == r.URL &&
				e.matchesBody(r.Body) {
				return e.key
			}
		}
		key := HTTPSequenceKey(string(r.Method), r.URL, r.Body)
		entry := &cachedHTTPSeqKey{
			mock:    weak.Make(m),
			req:     weak.Make(r),
			method:  r.Method,
			bodyLen: len(r.Body),
			key:     key,
		}
		if len(r.Body) > 0 {
			if len(r.Body) <= smallBodyCacheLimit {
				entry.bodySmall = strings.Clone(r.Body)
			} else {
				entry.bodyPtr = uintptr(unsafe.Pointer(unsafe.StringData(r.Body)))
				entry.bodySample = sampleBody64(r.Body)
			}
		}
		if old, _ := cachedHTTPSeqKeys.Swap(addr, entry); old == nil || old.(*cachedHTTPSeqKey).mock != entry.mock {
			runtime.AddCleanup(m, forgetHTTPSeqKey, httpSeqCleanupKey{addr: addr, mock: entry.mock})
		}
		return key
	}
	return HTTPSequenceKey(string(m.Spec.HTTPReq.Method), m.Spec.HTTPReq.URL, m.Spec.HTTPReq.Body)
}

// HTTPSequenceKey is the request part of a stateful sequence's identity: its
// method, URL and a hash of its body. The HTTP integration's stateful cursor
// is keyed on it.
func HTTPSequenceKey(method, url, body string) string {
	// sha256.Sum256 only reads its input; avoid a full []byte(body) heap copy.
	sum := sha256.Sum256(unsafe.Slice(unsafe.StringData(body), len(body)))
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], sum[:])
	var b strings.Builder
	b.Grow(len(method) + 1 + len(url) + 1 + len(hexBuf))
	b.WriteString(method)
	b.WriteByte(' ')
	b.WriteString(url)
	b.WriteByte('\x00')
	b.Write(hexBuf[:])
	return b.String()
}

// IsPerTestSequenceKey reports whether key, a StatefulSequenceKey, is a
// per-test sequence's.
func IsPerTestSequenceKey(key string) bool {
	return strings.HasPrefix(key, perTestSequencePrefix)
}

// PerTestServedKey prefixes key with perTestSequencePrefix so
// MockManager.resetPerTestCursors drops per-test served marks when a test is
// staged again (preventing test reruns from starting mid-sequence).
func PerTestServedKey(key string) string {
	return perTestSequencePrefix + key
}
