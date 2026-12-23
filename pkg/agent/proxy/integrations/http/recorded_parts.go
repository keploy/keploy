package http

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// parsedRecordings holds each recording's parts (parseRecordedParts), by
// the recording's address, once parsed: the learn step reads every
// recording of the scope on every call, and parsing each again (its URL,
// query, header map, body copy, media type and destination) was most of a
// call's cost, growing with the set. An entry is the recording's only while
// its weak pointer still names it (an address the collector gave to another
// mock names a new one), and goes when the recording does (a cleanup on the
// mock: the store let it go, and no call holds it). A hit takes no lock: a
// sync.Map read and the weak pointers' loads.
//
// An entry reaches nothing of its recording's that grows with it: not its
// recorded request, nor the request's body (recordedParts gives the body
// from the recording at each read). The cleanup that drops an entry runs on
// the runtime's cleanup goroutines after the collection that freed the
// recording, and what the entry reaches is freed only by a collection after
// that: an entry that held the request held its body that long past the
// recording. A test's closed recordings stayed in the agent's heap beside the
// next test's whenever the cleanups ran late (a loaded box; keploy mock
// replay's TestMockReplayHoldsOneTestsRecordingsAtATime read 1.13 tests'
// recordings after a test's close where it holds under half a test's).
var parsedRecordings sync.Map // uintptr (the mock's address) -> *parsedRecording

// recordedBodyTypes caches pkg.GuessContentType of each recorded HTTP
// request body by the mock's address, separate from parsedRecordings so
// default-mode body-type checks do not materialize httpParts or strictURL.
// Entries match only while their weak pointers still name the mock and its
// HTTPReq, and drop automatically when the mock is garbage-collected.
var recordedBodyTypes sync.Map // uintptr (the mock's address) -> *cachedBodyType

const smallRecordedBodyLimit = 256

type cachedBodyType struct {
	mock       weak.Pointer[models.Mock]
	req        weak.Pointer[models.HTTPReq]
	bodyLen    int
	bodyPtr    uintptr
	bodySmall  string
	bodySample [64]byte
	typ        models.BodyType
}

type bodyTypeCleanupKey struct {
	addr uintptr
	mock weak.Pointer[models.Mock]
}

func forgetRecordedBodyType(k bodyTypeCleanupKey) {
	if v, ok := recordedBodyTypes.Load(k.addr); ok && v.(*cachedBodyType).mock == k.mock {
		recordedBodyTypes.CompareAndDelete(k.addr, v)
	}
}

func sampleRecordedBody64(s string) [64]byte {
	var out [64]byte
	n := len(s)
	copy(out[0:16], s[0:16])
	copy(out[16:32], s[n/3:n/3+16])
	copy(out[32:48], s[(2*n)/3:(2*n)/3+16])
	copy(out[48:64], s[n-16:n])
	return out
}

func (c *cachedBodyType) matches(body string) bool {
	if c.bodyLen != len(body) {
		return false
	}
	if len(body) == 0 {
		return true
	}
	if len(body) <= smallRecordedBodyLimit {
		return c.bodySmall == body
	}
	return c.bodyPtr == uintptr(unsafe.Pointer(unsafe.StringData(body))) &&
		c.bodySample == sampleRecordedBody64(body)
}

// parsedRecording is one recording's parts and what they were parsed from:
// the recording and its recorded request, both weakly and by identity (a
// copy or a re-decode of the mock gives it a new request; nothing changes
// one in place), and the container keyer's tally (its destination reads
// which recorded keys are ambiguous). parts holds no body (recordedParts
// gives the recording's). strict is its URL as the strict comparison reads
// it (recordedURL), which parses a path-only URL as a request line, unlike
// the learn step's parts.
type parsedRecording struct {
	mock   weak.Pointer[models.Mock]
	req    weak.Pointer[models.HTTPReq]
	gen    uint64
	parts  httpParts
	strict strictURL
}

// strictURL is a recorded URL's path and query as recordedURL reads them.
type strictURL struct {
	path  string
	query url.Values
}

// strictURLOf is r's URL as the strict comparison reads it; none for a mock
// that recorded no request.
func strictURLOf(r *models.HTTPReq) strictURL {
	if r == nil {
		return strictURL{}
	}
	path, query := recordedURL(r)
	return strictURL{path: path, query: query}
}

// recordedParsings counts the recordings parsed for recordedParts: what the
// rows count to see that a call parses only what it has not seen.
var recordedParsings atomic.Int64

// recordedParts is the recorded request's parts, parsed once per recording
// (parsedRecordings) and read again only when its request or the keyer's
// tally changed. The parts are shared between calls: read only. In the
// exact view's verify mode (integrations.ExactViewVerify) each kept read is
// parsed again and a difference panics.
func recordedParts(m *models.Mock) httpParts {
	p := parsedOf(m).parts
	p.body = recordedBody(m.Spec.HTTPReq)
	return p
}

// recordedBody is r's body as the parts read it: the recorded body's own
// bytes, never a copy (parseRecordedParts), except for legacy pre-decompression
// gzip request recordings (Content-Encoding: gzip with raw gzip magic 0x1f 0x8b
// stored directly in r.Body), which are decompressed once to match decode.go's
// decompressed input.body.
func recordedBody(r *models.HTTPReq) []byte {
	if r.BodyUndecoded {
		return []byte(r.BodyRaw)
	}
	raw := unsafe.Slice(unsafe.StringData(r.Body), len(r.Body))
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		for k, v := range r.Header {
			if strings.EqualFold(k, "Content-Encoding") && strings.Contains(strings.ToLower(v), "gzip") {
				if gr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
					dec, readErr := io.ReadAll(io.LimitReader(gr, pkg.MaxDecompressedSize+1))
					_ = gr.Close()
					if readErr == nil && int64(len(dec)) <= pkg.MaxDecompressedSize {
						return dec
					}
				}
				break
			}
		}
	}
	return raw
}

// recordedStrictURL is the recorded request's path and query as the strict
// comparison reads them (recordedURL), parsed once per recording as
// recordedParts' are, and shared the same way: read only. Simple ASCII URLs
// without query strings, percent-escapes, fragments, or URLParams are sliced
// directly with zero allocations.
func recordedStrictURL(m *models.Mock) (string, url.Values) {
	if m == nil || m.Spec.HTTPReq == nil {
		return "", nil
	}
	if len(m.Spec.HTTPReq.URLParams) == 0 {
		if path, ok := fastURLPathOnly(m.Spec.HTTPReq.URL); ok {
			return path, nil
		}
	}
	s := parsedOf(m).strict
	return s.path, s.query
}

// recordedBodyType is pkg.GuessContentType of m's recorded request body,
// computed lazily once per recording in the recordedBodyTypes weak sidecar
// without materializing parsedRecordings, copying or retaining large
// m.Spec.HTTPReq.Body buffers, or adding any field to models.Mock. Mutable
// BodyRaw (BodyUndecoded) is never cached; small string bodies (<= 256 B)
// compare against a detached clone, and larger string bodies check pointer,
// length, and a 64-byte sample across the body so both non-heap strings
// (.rodata/mmap) and in-place replacements behave safely without retaining
// large backing arrays.
func recordedBodyType(m *models.Mock) models.BodyType {
	r := m.Spec.HTTPReq
	if r.BodyUndecoded {
		return pkg.GuessContentType([]byte(r.BodyRaw))
	}
	addr := uintptr(unsafe.Pointer(m))
	if v, ok := recordedBodyTypes.Load(addr); ok {
		if c := v.(*cachedBodyType); c.mock.Value() == m && c.req.Value() == r && c.matches(r.Body) {
			if integrations.ExactViewVerify.Load() {
				verifyRecordedBodyType(m, r, c)
			}
			return c.typ
		}
	}
	typ := pkg.GuessContentType(unsafe.Slice(unsafe.StringData(r.Body), len(r.Body)))
	entry := &cachedBodyType{
		mock:    weak.Make(m),
		req:     weak.Make(r),
		bodyLen: len(r.Body),
		typ:     typ,
	}
	if len(r.Body) > 0 {
		if len(r.Body) <= smallRecordedBodyLimit {
			entry.bodySmall = strings.Clone(r.Body)
		} else {
			entry.bodyPtr = uintptr(unsafe.Pointer(unsafe.StringData(r.Body)))
			entry.bodySample = sampleRecordedBody64(r.Body)
		}
	}
	if old, _ := recordedBodyTypes.Swap(addr, entry); old == nil || old.(*cachedBodyType).mock != entry.mock {
		runtime.AddCleanup(m, forgetRecordedBodyType, bodyTypeCleanupKey{addr: addr, mock: entry.mock})
	}
	return typ
}

// verifyRecordedBodyType panics when c, a recording's cached body type,
// disagrees with guessing its current body now.
func verifyRecordedBodyType(m *models.Mock, r *models.HTTPReq, c *cachedBodyType) {
	if want := pkg.GuessContentType(unsafe.Slice(unsafe.StringData(r.Body), len(r.Body))); c.typ != want {
		panic(fmt.Sprintf("exact view verify: cached bodyType of %s: cached %q, fresh %q", m.Name, c.typ, want))
	}
}

// fastURLPathOnly returns the exact path models.ParseRequestURL(raw) would
// return with RawQuery == "" for common ASCII path-only or http(s):// URLs
// without percent-encoding, query strings, fragments, userinfo, or IPv6
// literals, using zero allocations. Any other input returns ("", false) so
// callers fall back to net/url.
func fastURLPathOnly(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f || c == '?' || c == '#' || c == '%' || c == '\\' {
			return "", false
		}
	}
	if raw[0] == '/' {
		if len(raw) > 1 && raw[1] == '/' {
			return "", false
		}
		return raw, true
	}
	var rest string
	switch {
	case strings.HasPrefix(raw, "http://"):
		rest = raw[7:]
	case strings.HasPrefix(raw, "https://"):
		rest = raw[8:]
	default:
		return "", false
	}
	slash := strings.IndexByte(rest, '/')
	auth := rest
	if slash >= 0 {
		auth = rest[:slash]
	}
	colon := -1
	for i := 0; i < len(auth); i++ {
		c := auth[i]
		if c == ':' {
			if colon >= 0 {
				return "", false
			}
			colon = i
			continue
		}
		if colon >= 0 {
			if c < '0' || c > '9' {
				return "", false
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_') {
			return "", false
		}
	}
	if slash < 0 {
		return "", true
	}
	return rest[slash:], true
}

// parsedOf is m's entry in parsedRecordings, parsed now when it has none or
// its entry is stale.
func parsedOf(m *models.Mock) *parsedRecording {
	gen := containerkey.Default.RecordedGeneration()
	addr := uintptr(unsafe.Pointer(m))
	prev, _ := parsedRecordings.Load(addr)
	if p, ok := prev.(*parsedRecording); ok && p.mock.Value() == m && p.req.Value() == m.Spec.HTTPReq && p.gen == gen {
		if integrations.ExactViewVerify.Load() {
			verifyRecordedParts(m, p.parts)
			verifyStrictURL(m, p.strict)
			if r := m.Spec.HTTPReq; r != nil && !r.BodyUndecoded {
				if v, ok := recordedBodyTypes.Load(addr); ok {
					if c := v.(*cachedBodyType); c.mock.Value() == m && c.req.Value() == r && c.matches(r.Body) {
						verifyRecordedBodyType(m, r, c)
					}
				}
			}
		}
		return p
	}
	recordedParsings.Add(1)
	p := &parsedRecording{mock: weak.Make(m), req: weak.Make(m.Spec.HTTPReq), gen: gen, parts: keptParts(parseRecordedParts(m)), strict: strictURLOf(m.Spec.HTTPReq)}
	if old, _ := parsedRecordings.Swap(addr, p); old == nil || old.(*parsedRecording).mock != p.mock {
		// The recording's first entry: it goes with the recording, unless
		// another mock has the address by then.
		runtime.AddCleanup(m, forgetParsedRecording, parsedKey{addr: addr, mock: p.mock})
	}
	return p
}

// keptParts is p as an entry keeps it: without the body, which would hold
// the recorded request's body as long as the entry (parsedRecordings).
func keptParts(p httpParts) httpParts {
	p.body = nil
	return p
}

// parsedKey names a recording's entry for its cleanup.
type parsedKey struct {
	addr uintptr
	mock weak.Pointer[models.Mock]
}

// forgetParsedRecording drops a recording's entry once the recording is
// gone, unless a mock the collector placed at its address since has it.
func forgetParsedRecording(k parsedKey) {
	if v, ok := parsedRecordings.Load(k.addr); ok && v.(*parsedRecording).mock == k.mock {
		parsedRecordings.CompareAndDelete(k.addr, v)
	}
}

// verifyRecordedParts panics when kept, a recording's parts as recordedParts
// kept them, is not what parsing the recording now gives.
func verifyRecordedParts(m *models.Mock, kept httpParts) {
	if now := keptParts(parseRecordedParts(m)); !reflect.DeepEqual(now, kept) {
		panic(fmt.Sprintf("exact view verify: recorded parts of %s: kept %+v, parsed now %+v", m.Name, kept, now))
	}
}

// verifyStrictURL panics when kept, a recording's URL as parsedOf kept it for
// the strict comparison, is not what reading the recording now gives.
func verifyStrictURL(m *models.Mock, kept strictURL) {
	if now := strictURLOf(m.Spec.HTTPReq); !reflect.DeepEqual(now, kept) {
		panic(fmt.Sprintf("exact view verify: recorded strict URL of %s: kept %+v, read now %+v", m.Name, kept, now))
	}
}
