package http

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"hash/fnv"
	"io"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// maxMaskedBodyGroups bounds how many distinct ReqBodyNoise body-mask
// shapes a single (method, path) bucket indexes before additional masks
// fall back to rest. Real services use 1–2 masks per endpoint.
const maxMaskedBodyGroups = 8

// bodyNoiseMask is a canonical set of simple dotted JSON body paths (for
// example "body.ts" or "body.meta.id") whose scalar values may vary while
// their type and presence stay fixed (ReqBodyNoise).
type bodyNoiseMask struct {
	key      string
	exact    map[string]struct{}
	prefixes map[string]struct{}
}

// parseBodyNoiseMask extracts a simple dotted body-field mask from noise
// (Spec.ReqBodyNoise). When rejectQuery is true (learn step), any url.query
// noise rejects the mask because learnPartsPrint includes query parameters.
// Returns (nil, true) when noise has no body.* keys (so the body itself is
// plain); returns (nil, false) when any body key uses array/wildcard syntax
// or covers the whole body.
func parseBodyNoiseMask(noise map[string][]string, rejectQuery bool, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, bool) {
	if len(noise) == 0 {
		return nil, true
	}
	var bodyKeys []string
	for k := range noise {
		switch {
		case k == "body":
			return nil, false
		case strings.HasPrefix(k, "body."):
			suffix := k[len("body."):]
			if suffix == "" || strings.ContainsAny(suffix, "[]*") || strings.HasPrefix(suffix, ".") || strings.HasSuffix(suffix, ".") || strings.Contains(suffix, "..") {
				return nil, false
			}
			bodyKeys = append(bodyKeys, k)
		case rejectQuery && (k == "url.query" || strings.HasPrefix(k, "url.query.")):
			return nil, false
		case strings.HasPrefix(k, "header.") || strings.HasPrefix(k, "url.path.") || (!rejectQuery && (k == "url" || strings.HasPrefix(k, "url."))):
			// Does not affect the printed portion.
		default:
			// Fail closed for any unrecognized or root-array body key (e.g.
			// "body[0].ts", "body[].ts") so we never silently ignore noise.
			return nil, false
		}
	}
	if len(bodyKeys) == 0 {
		return nil, true
	}
	slices.Sort(bodyKeys)
	key := strings.Join(bodyKeys, "\x00")
	if cache != nil {
		if m, ok := cache[key]; ok {
			return m, true
		}
	}
	exact := make(map[string]struct{}, len(bodyKeys))
	prefixes := make(map[string]struct{})
	for _, k := range bodyKeys {
		exact[k] = struct{}{}
		// Record every proper dotted prefix below "body." (e.g. "body.a" for
		// "body.a.b") so the streaming walker knows when to keep tracking
		// paths into nested objects.
		for idx := len("body."); idx < len(k); idx++ {
			if k[idx] == '.' {
				prefixes[k[:idx]] = struct{}{}
			}
		}
	}
	m := &bodyNoiseMask{key: key, exact: exact, prefixes: prefixes}
	if cache != nil {
		cache[key] = m
	}
	return m, true
}

// maskedBodyGroup holds the positions in a bodyBucket that share one
// bodyNoiseMask, filed by their masked JSON print. all keeps every position
// in bucket order so lookups fail closed when the live body cannot be printed
// under mask (e.g. non-JSON, duplicate key, or non-scalar at a masked path).
type maskedBodyGroup struct {
	mask    *bodyNoiseMask
	byPrint map[uint64][]int
	all     []int
}

// bodyBucket is one bucket of an index filed by the bodies of its recordings
// (bodyFilings.file): the positions of the recordings whose body the pass
// compares plainly by their body's print, the positions of recordings with
// simple ReqBodyNoise masks filed by their noise-masked JSON print (masked),
// and the positions of the others (rest), each in the bucket's order, which
// its positions increase in. A call whose body has a print may be only the
// recordings of that print, the masked groups' matching prints, and the rest:
// of a recording whose body the pass compares plainly, it finds no difference
// in the body only where the call's body has the recording's print. The strict
// pass files its recordings by plainPrint, the learn step by learnPlainPrint.
type bodyBucket struct {
	byPrint map[uint64][]int
	masked  []*maskedBodyGroup
	rest    []int
	// next holds monotonic CAS cursors for multi-entry byPrint sub-buckets
	// (nil when every print sub-bucket has <= 1 entry). Used only by record's
	// full-round fast path on owned and pool views (never on sharedIx).
	next    map[uint64]*atomic.Int64
	restCur atomic.Int64
}

func (b *bodyBucket) cursorOf(sum uint64) *atomic.Int64 {
	if b == nil || b.next == nil {
		return nil
	}
	return b.next[sum]
}

func advanceAtomicCursor(c *atomic.Int64, next int) {
	if c == nil {
		return
	}
	for {
		cur := int(c.Load())
		if next <= cur {
			return
		}
		if c.CompareAndSwap(int64(cur), int64(next)) {
			return
		}
	}
}

// bodyFilings are the buckets of one index filed by their recordings'
// bodies, each on the first call that reads it so, kept for the index's
// life: an index's recordings never change while it lasts (those of one
// staging generation, of one shared part, or of one test's view). One call
// files at a time (turn), each recording's body in turn, so a filing holds
// one decoded body; a call whose context ends while it waits or files leaves
// with its error, and the bucket unfiled. filings counts the buckets filed:
// what the rows count to see that a bucket is filed once, on its first call.
type bodyFilings struct {
	turn    chan struct{}
	mu      sync.RWMutex
	filed   map[string]*bodyBucket
	filings *atomic.Int64
}

func newBodyFilings(filings *atomic.Int64) *bodyFilings {
	return &bodyFilings{turn: make(chan struct{}, 1), filed: map[string]*bodyBucket{}, filings: filings}
}

// strictBodyFilings and learnBodyFilings count the buckets the strict pass
// and the learn step filed by their recordings' bodies.
var strictBodyFilings, learnBodyFilings atomic.Int64

// file is the bucket key of the index, its positions ps in the bucket's
// order, filed by print: a recording's print at a position, false where the
// pass compares that recording's body otherwise. A bucket is filed once, on
// the first call that reads it so; key names it.
func (f *bodyFilings) file(ctx context.Context, key string, ps []int, print func(p int) (uint64, bool)) (*bodyBucket, error) {
	return f.fileMasked(ctx, key, ps, print, nil)
}

// fileMasked is file with an optional noise-masked print classifier maskPrint
// for recordings print declined (e.g. ReqBodyNoise on simple dotted body
// paths). Recordings sharing a mask are grouped into up to maxMaskedBodyGroups
// masked sub-buckets; any recording maskPrint declines (or beyond the cap)
// stays in rest.
func (f *bodyFilings) fileMasked(ctx context.Context, key string, ps []int, print func(p int) (uint64, bool), maskPrint func(p int, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, uint64, bool)) (*bodyBucket, error) {
	f.mu.RLock()
	if b, ok := f.filed[key]; ok {
		f.mu.RUnlock()
		return b, nil
	}
	f.mu.RUnlock()
	select {
	case f.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-f.turn }()
	f.mu.RLock()
	if b, ok := f.filed[key]; ok {
		f.mu.RUnlock()
		return b, nil
	}
	f.mu.RUnlock()
	b := &bodyBucket{byPrint: map[uint64][]int{}}
	var maskCache map[string]*bodyNoiseMask
	var maskGroups map[string]*maskedBodyGroup
	addPlain := func(sum uint64, p int) {
		s := append(b.byPrint[sum], p)
		b.byPrint[sum] = s
		if len(s) == 2 {
			if b.next == nil {
				b.next = map[uint64]*atomic.Int64{}
			}
			b.next[sum] = &atomic.Int64{}
		}
	}
	for _, p := range ps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sum, ok := print(p); ok {
			addPlain(sum, p)
			continue
		}
		if maskPrint != nil {
			if maskCache == nil {
				maskCache = map[string]*bodyNoiseMask{}
			}
			if mask, sum, ok := maskPrint(p, maskCache); ok {
				if mask == nil {
					addPlain(sum, p)
					continue
				}
				if maskGroups == nil {
					maskGroups = map[string]*maskedBodyGroup{}
				}
				mg := maskGroups[mask.key]
				if mg == nil && len(b.masked) < maxMaskedBodyGroups {
					mg = &maskedBodyGroup{mask: mask, byPrint: map[uint64][]int{}}
					maskGroups[mask.key] = mg
					b.masked = append(b.masked, mg)
				}
				if mg != nil {
					mg.byPrint[sum] = append(mg.byPrint[sum], p)
					mg.all = append(mg.all, p)
					continue
				}
			}
		}
		b.rest = append(b.rest, p)
	}
	f.filings.Add(1)
	f.mu.Lock()
	f.filed[key] = b
	f.mu.Unlock()
	return b, nil
}

// of are the positions of the bucket a call whose body has the print sum may
// be, in the bucket's order. Any masked groups are included whole (fail
// closed) when called without a live masked printer; use ofMasked when a live
// masked printer is available.
func (b *bodyBucket) of(sum uint64) []int {
	return b.ofMasked(sum, nil)
}

// ofMasked are the positions of the bucket a call whose plain print is sum
// may be, in the bucket's order. For each masked group in b.masked, liveMasked
// computes the call's print under that group's mask; when liveMasked is nil or
// returns ok=false, the entire group (mg.all) is included so lookup fails
// closed.
func (b *bodyBucket) ofMasked(sum uint64, liveMasked func(*bodyNoiseMask) (uint64, bool)) []int {
	same := b.byPrint[sum]
	if len(b.masked) == 0 {
		if len(b.rest) == 0 {
			return same
		}
		if len(same) == 0 {
			return b.rest
		}
		out := append(append(make([]int, 0, len(same)+len(b.rest)), same...), b.rest...)
		slices.Sort(out)
		return out
	}
	var parts [][]int
	total := 0
	if len(same) > 0 {
		parts = append(parts, same)
		total += len(same)
	}
	if len(b.rest) > 0 {
		parts = append(parts, b.rest)
		total += len(b.rest)
	}
	for _, mg := range b.masked {
		var p []int
		if liveMasked != nil {
			if mSum, ok := liveMasked(mg.mask); ok {
				p = mg.byPrint[mSum]
			} else {
				p = mg.all
			}
		} else {
			p = mg.all
		}
		if len(p) > 0 {
			parts = append(parts, p)
			total += len(p)
		}
	}
	switch len(parts) {
	case 0:
		return nil
	case 1:
		return parts[0]
	}
	out := make([]int, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	slices.Sort(out)
	return out
}

// livePrint is the print of a strict call's body where its bucket is read by
// its recordings' bodies (bodyFilings.file), ok false where the call
// compares every recording of its bucket: where keploy.yml declares noise of request bodies
// (an entry excuses a member only the live body has, CoversAdded, or a value
// its patterns cover), where the replay may declare a source of a recording
// (a declared clock rule lets a field of its body change, clocksWith; the
// strict pass runs under the proven switch, which reads them), and where the
// body holds a number keploy cannot read.
func livePrint(db integrations.MockMemDb, n strictNoise, body []byte) (uint64, bool) {
	if !n.body.Empty() || integrations.DeclaresSources(db) {
		return 0, false
	}
	return bodyPrint(body, nil)
}

// plainPrint is the print of m's recorded body (bodyPrint), ok false where
// strictDiff may find no difference in a body of another print: where m
// learned noise of its body or a read of the clock in it (learnedAt), where
// its recorded body is a form or a multipart one (compared key by key and part
// by part), or where its body, or a value in it, is one the obfuscator
// redacted (compared with no live value).
func plainPrint(m *models.Mock) (uint64, bool) {
	r := m.Spec.HTTPReq
	if r.BodyUndecoded {
		return bodyPrint([]byte(r.BodyRaw), nil)
	}
	if len(m.Spec.ReqBodyNoise) > 0 || bodyClock(m.Spec.Clocks) {
		return 0, false
	}
	if mt := mediaTypeKey(headerValue(r.Header, "Content-Type")); mt == "application/x-www-form-urlencoded" || strings.HasPrefix(mt, "multipart/") {
		return 0, false
	}
	if !httpMockHasRequestNoise(m) {
		return bodyPrint(recordedBody(r), nil)
	}
	k := strictKnown{values: util.NewNoiseChecker(m.Noise)}
	if k.redacted(r.Body) {
		return 0, false
	}
	return bodyPrint(recordedBody(r), k.redacted)
}

// strictMaskedPrint computes a noise-masked JSON body print for a recording
// with simple ReqBodyNoise (no body clocks, no form/multipart, no redaction).
// Returns (nil, sum, true) when ReqBodyNoise touches only non-body fields
// (header/url), so the recording files directly under its plain body print;
// returns (mask, sum, true) when body.* paths are masked; returns (nil, 0,
// false) to fail closed into rest.
func strictMaskedPrint(m *models.Mock, cache map[string]*bodyNoiseMask) (*bodyNoiseMask, uint64, bool) {
	r := m.Spec.HTTPReq
	if r == nil || r.BodyUndecoded || len(m.Spec.ReqBodyNoise) == 0 || bodyClock(m.Spec.Clocks) {
		return nil, 0, false
	}
	if mt := mediaTypeKey(headerValue(r.Header, "Content-Type")); mt == "application/x-www-form-urlencoded" || strings.HasPrefix(mt, "multipart/") {
		return nil, 0, false
	}
	// Response-only m.Noise must not disable request-body masked indexing; only
	// fail closed to rest when m.Noise actually redacts the request body.
	var plainSum uint64
	hasPlainSum := false
	if httpMockHasRequestNoise(m) {
		k := strictKnown{values: util.NewNoiseChecker(m.Noise)}
		if k.redacted(r.Body) {
			return nil, 0, false
		}
		sum, ok := bodyPrint(recordedBody(r), k.redacted)
		if !ok {
			return nil, 0, false
		}
		plainSum, hasPlainSum = sum, true
	}
	mask, ok := parseBodyNoiseMask(m.Spec.ReqBodyNoise, false, cache)
	if !ok {
		return nil, 0, false
	}
	if mask == nil {
		if hasPlainSum {
			return nil, plainSum, true
		}
		sum, ok := recordedPlainBodyPrintByReq(r)
		return nil, sum, ok
	}
	sum, ok := recordedMaskedBodyPrintByReq(r, mask)
	return mask, sum, ok
}

// bodyClock reports whether clocks name a place of the request body (the
// learn step's dialect: body, body.items[0].at).
func bodyClock(clocks map[string]models.ClockOffset) bool {
	for p := range clocks {
		if strings.HasPrefix(p, "body") {
			return true
		}
	}
	return false
}

// bodyPrint is the print of a request body: of its JSON document where it is
// one, of its bytes otherwise. Two bodies bodyDiffs finds no difference in,
// for a recording whose body compares plainly (plainPrint), have one print:
// bodyDiffs passes equal bytes, which decode alike, and two documents only
// where they hold the same members, the same elements in the same order and
// scalars sameScalar holds the same (jsonDiffs with no noise, nothing learned
// and nothing redacted). Bodies that differ may share a print, and are then
// confirmed by full comparison. ok is false where a scalar is one redacted
// reports (the recorded side's), or a number does not parse.
func bodyPrint(body []byte, redacted func(string) bool) (uint64, bool) {
	return streamBodyPrint(body, redacted, false)
}

const (
	bodyPrintMaxDepth     = 10000
	bodyPrintSmallObjKeys = 64

	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

type streamPrintStatus uint8

const (
	spOK streamPrintStatus = iota
	spReject
	spFallbackDup
	spInvalidJSON
)

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func fnv64aBytes(tag byte, b []byte) uint64 {
	h := fnvOffset64
	h ^= uint64(tag)
	h *= fnvPrime64
	var lenBuf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lenBuf[:], uint64(len(b)))
	for i := 0; i < n; i++ {
		h ^= uint64(lenBuf[i])
		h *= fnvPrime64
	}
	for i := 0; i < len(b); i++ {
		h ^= uint64(b[i])
		h *= fnvPrime64
	}
	return h
}

func fnv64aString(tag byte, s string) uint64 {
	if len(s) == 0 {
		return fnv64aBytes(tag, nil)
	}
	return fnv64aBytes(tag, unsafe.Slice(unsafe.StringData(s), len(s)))
}

func fnv64aNumber(bits64 uint64) uint64 {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], bits64)
	return fnv64aBytes('n', b[:])
}

func fnv64aConst(tag byte) uint64 {
	h := fnvOffset64
	h ^= uint64(tag)
	h *= fnvPrime64
	return h
}

func finishObjHash(count int, sumAdd, sumXor uint64) uint64 {
	var b [24]byte
	binary.LittleEndian.PutUint64(b[0:8], uint64(count))
	binary.LittleEndian.PutUint64(b[8:16], sumAdd)
	binary.LittleEndian.PutUint64(b[16:24], sumXor)
	return fnv64aBytes('o', b[:])
}

func rawBodyPrint(body []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte{'R'})
	_, _ = h.Write(body)
	return h.Sum64()
}

type pooledBodyPrintDec struct {
	buf bytes.Buffer
	dec *jsontext.Decoder
}

var bodyPrintDecPool = sync.Pool{
	New: func() any {
		p := &pooledBodyPrintDec{}
		p.dec = jsontext.NewDecoder(
			&p.buf,
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		return p
	},
}

const maxPooledJSONBodyBytes = 64 << 10

// streamBodyPrint hashes body in a single O(depth) streaming pass using
// encoding/json/jsontext without materializing a Go interface{} tree. Feeding
// *bytes.Buffer lets jsontext read body in place without doubling an internal
// buffer on large single strings. Object members are combined commutatively
// so key order never changes the print. Any object with a duplicate key
// (detected via a stack slice up to 64 keys and a 64-bit key-hash set above
// 64 keys) falls back to decodeJSONDoc + hashJSONValue using the identical
// commutative hash so last-key-wins semantics stay exact.
func streamBodyPrint(body []byte, redacted func(string) bool, rejectPathKeys bool) (uint64, bool) {
	if len(body) == 0 {
		return rawBodyPrint(body), true
	}
	var dec *jsontext.Decoder
	if len(body) <= maxPooledJSONBodyBytes {
		p := bodyPrintDecPool.Get().(*pooledBodyPrintDec)
		p.buf = *bytes.NewBuffer(body)
		p.dec.Reset(
			&p.buf,
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		dec = p.dec
		defer func() {
			p.buf = bytes.Buffer{}
			p.dec.Reset(&p.buf)
			bodyPrintDecPool.Put(p)
		}()
	} else {
		dec = jsontext.NewDecoder(
			bytes.NewBuffer(body),
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
	}
	root, st := streamHashValue(dec, body, 0, redacted, rejectPathKeys)
	if st == spOK || st == spReject {
		if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
			st = spInvalidJSON
		}
	}
	switch st {
	case spOK:
		return mix64(root ^ uint64('J')), true
	case spReject:
		return 0, false
	case spFallbackDup:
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
	default:
		return rawBodyPrint(body), true
	}
}

func skipJSONWS(body []byte, off int) int {
	for off < len(body) {
		switch body[off] {
		case ' ', '\t', '\r', '\n', ':', ',':
			off++
		default:
			return off
		}
	}
	return off
}

func readJSONStringZeroCopy(dec *jsontext.Decoder, body []byte) (bytesView []byte, strCopy string, isBytes bool, ok bool) {
	start := skipJSONWS(body, int(dec.InputOffset()))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '"' {
		return nil, "", false, false
	}
	end := int(dec.InputOffset())
	if start < end && end <= len(body) && body[start] == '"' && body[end-1] == '"' {
		inner := body[start+1 : end-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return inner, "", true, true
		}
	}
	return nil, tok.String(), false, true
}

func streamHashValue(dec *jsontext.Decoder, body []byte, depth int, redacted func(string) bool, rejectPathKeys bool) (uint64, streamPrintStatus) {
	switch dec.PeekKind() {
	case '{':
		if depth+1 > bodyPrintMaxDepth {
			return 0, spInvalidJSON
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		var seenSmall [bodyPrintSmallObjKeys]uint64
		var seenSet map[uint64]struct{}
		var sumAdd, sumXor uint64
		count := 0
		sawReject := false
		for dec.PeekKind() != '}' {
			if dec.PeekKind() != '"' {
				return 0, spInvalidJSON
			}
			kb, ks, isB, ok := readJSONStringZeroCopy(dec, body)
			if !ok {
				return 0, spInvalidJSON
			}
			var kh uint64
			if isB {
				if rejectPathKeys && bytes.ContainsAny(kb, ".[") {
					sawReject = true
				}
				kh = fnv64aBytes('k', kb)
			} else {
				if rejectPathKeys && strings.ContainsAny(ks, ".[") {
					sawReject = true
				}
				kh = fnv64aString('k', ks)
			}
			if count < bodyPrintSmallObjKeys {
				if slices.Contains(seenSmall[:count], kh) {
					return 0, spFallbackDup
				}
				seenSmall[count] = kh
			} else {
				if seenSet == nil {
					seenSet = make(map[uint64]struct{}, bodyPrintSmallObjKeys*2)
					for _, prev := range seenSmall {
						seenSet[prev] = struct{}{}
					}
				}
				if _, dup := seenSet[kh]; dup {
					return 0, spFallbackDup
				}
				seenSet[kh] = struct{}{}
			}
			vh, vst := streamHashValue(dec, body, depth+1, redacted, rejectPathKeys)
			if vst == spReject {
				// Keep scanning remaining keys so an overwritten duplicate key
				// still triggers spFallbackDup (matching json.Unmarshal last-key-wins).
				sawReject = true
				count++
				continue
			}
			if vst != spOK {
				return 0, vst
			}
			sumAdd += mix64(kh ^ bits.RotateLeft64(vh, 17))
			sumXor ^= mix64(kh + vh)
			count++
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		if sawReject {
			return 0, spReject
		}
		return finishObjHash(count, sumAdd, sumXor), spOK

	case '[':
		if depth+1 > bodyPrintMaxDepth {
			return 0, spInvalidJSON
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		h := fnv64aConst('a')
		count := 0
		sawReject := false
		for dec.PeekKind() != ']' {
			eh, est := streamHashValue(dec, body, depth+1, redacted, rejectPathKeys)
			if est == spReject {
				// Keep validating remaining elements so malformed JSON later in
				// the array still falls through to rawBodyPrint like json.Unmarshal.
				sawReject = true
				count++
				continue
			}
			if est != spOK {
				return 0, est
			}
			h = mix64(h ^ (eh + 0x9e3779b97f4a7c15))
			count++
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		if sawReject {
			return 0, spReject
		}
		return mix64(h ^ uint64(count)), spOK

	case '"':
		sb, ss, isB, ok := readJSONStringZeroCopy(dec, body)
		if !ok {
			return 0, spInvalidJSON
		}
		if isB {
			if redacted != nil {
				sv := ""
				if len(sb) > 0 {
					sv = unsafe.String(unsafe.SliceData(sb), len(sb))
				}
				if redacted(sv) {
					return 0, spReject
				}
			}
			return fnv64aBytes('s', sb), spOK
		}
		if redacted != nil && redacted(ss) {
			return 0, spReject
		}
		return fnv64aString('s', ss), spOK

	case '0':
		start := skipJSONWS(body, int(dec.InputOffset()))
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '0' {
			return 0, spInvalidJSON
		}
		end := int(dec.InputOffset())
		if redacted != nil && start < end && end <= len(body) {
			rawStr := unsafe.String(unsafe.SliceData(body[start:end]), end-start)
			if redacted(rawStr) {
				return 0, spReject
			}
		}
		f, ferr := tok.Float()
		if ferr != nil && !errors.Is(ferr, strconv.ErrRange) {
			return 0, spReject
		}
		if f == 0 {
			f = 0 // -0 and 0 are one value
		}
		return fnv64aNumber(math.Float64bits(f)), spOK

	case 't':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		if redacted != nil && redacted("true") {
			return 0, spReject
		}
		return fnv64aConst('t'), spOK

	case 'f':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		if redacted != nil && redacted("false") {
			return 0, spReject
		}
		return fnv64aConst('f'), spOK

	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		if redacted != nil && redacted("null") {
			return 0, spReject
		}
		return fnv64aConst('z'), spOK

	default:
		return 0, spInvalidJSON
	}
}

// hashJSONValue computes the identical commutative hash as streamHashValue
// over a decoded JSON value (used only on duplicate-key fallback).
func hashJSONValue(v interface{}, redacted func(string) bool) (uint64, bool) {
	switch t := v.(type) {
	case map[string]interface{}:
		var sumAdd, sumXor uint64
		for key, val := range t {
			kh := fnv64aString('k', key)
			vh, ok := hashJSONValue(val, redacted)
			if !ok {
				return 0, false
			}
			sumAdd += mix64(kh ^ bits.RotateLeft64(vh, 17))
			sumXor ^= mix64(kh + vh)
		}
		return finishObjHash(len(t), sumAdd, sumXor), true
	case []interface{}:
		h := fnv64aConst('a')
		for _, e := range t {
			eh, ok := hashJSONValue(e, redacted)
			if !ok {
				return 0, false
			}
			h = mix64(h ^ (eh + 0x9e3779b97f4a7c15))
		}
		return mix64(h ^ uint64(len(t))), true
	}
	if redacted != nil && redacted(scalarText(v)) {
		return 0, false
	}
	switch t := v.(type) {
	case string:
		return fnv64aString('s', t), true
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0, false
		}
		if f == 0 {
			f = 0 // -0 and 0 are one value
		}
		return fnv64aNumber(math.Float64bits(f)), true
	case bool:
		if t {
			return fnv64aConst('t'), true
		}
		return fnv64aConst('f'), true
	case nil:
		return fnv64aConst('z'), true
	default:
		return 0, false
	}
}

// streamBodyPrintMasked hashes a valid JSON body in a single O(depth)
// streaming pass while replacing scalar values at mask.exact paths with
// type-tag sentinels ('S' string, 'N' number, 'B' bool, 'Z' null). Non-JSON
// bodies, duplicate object keys, keys holding '.' or '[', and non-scalar
// values at masked paths return (0, false) so callers fail closed.
func streamBodyPrintMasked(body []byte, mask *bodyNoiseMask) (uint64, bool) {
	if mask == nil {
		return streamBodyPrint(body, nil, true)
	}
	if len(body) == 0 {
		return 0, false
	}
	var dec *jsontext.Decoder
	if len(body) <= maxPooledJSONBodyBytes {
		p := bodyPrintDecPool.Get().(*pooledBodyPrintDec)
		p.buf = *bytes.NewBuffer(body)
		p.dec.Reset(
			&p.buf,
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		dec = p.dec
		defer func() {
			p.buf = bytes.Buffer{}
			p.dec.Reset(&p.buf)
			bodyPrintDecPool.Put(p)
		}()
	} else {
		dec = jsontext.NewDecoder(
			bytes.NewBuffer(body),
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
	}
	var stackBuf [256]byte
	pathBuf := append(stackBuf[:0], "body"...)
	root, st := streamHashMaskedValue(dec, body, 0, mask, pathBuf)
	if st != spOK {
		return 0, false
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return 0, false
	}
	return mix64(root ^ uint64('J')), true
}

func streamHashMaskedValue(dec *jsontext.Decoder, body []byte, depth int, mask *bodyNoiseMask, pathBuf []byte) (uint64, streamPrintStatus) {
	if dec.PeekKind() != '{' {
		return streamHashValue(dec, body, depth, nil, true)
	}
	if depth+1 > bodyPrintMaxDepth {
		return 0, spInvalidJSON
	}
	if _, err := dec.ReadToken(); err != nil {
		return 0, spInvalidJSON
	}
	var seenSmall [bodyPrintSmallObjKeys]uint64
	var seenSet map[uint64]struct{}
	var sumAdd, sumXor uint64
	count := 0
	baseLen := len(pathBuf)
	for dec.PeekKind() != '}' {
		if dec.PeekKind() != '"' {
			return 0, spInvalidJSON
		}
		kb, ks, isB, ok := readJSONStringZeroCopy(dec, body)
		if !ok {
			return 0, spInvalidJSON
		}
		var kh uint64
		if isB {
			if bytes.ContainsAny(kb, ".[") {
				return 0, spReject
			}
			kh = fnv64aBytes('k', kb)
			pathBuf = append(pathBuf[:baseLen], '.')
			pathBuf = append(pathBuf, kb...)
		} else {
			if strings.ContainsAny(ks, ".[") {
				return 0, spReject
			}
			kh = fnv64aString('k', ks)
			pathBuf = append(pathBuf[:baseLen], '.')
			pathBuf = append(pathBuf, ks...)
		}
		if count < bodyPrintSmallObjKeys {
			if slices.Contains(seenSmall[:count], kh) {
				return 0, spReject
			}
			seenSmall[count] = kh
		} else {
			if seenSet == nil {
				seenSet = make(map[uint64]struct{}, bodyPrintSmallObjKeys*2)
				for _, prev := range seenSmall {
					seenSet[prev] = struct{}{}
				}
			}
			if _, dup := seenSet[kh]; dup {
				return 0, spReject
			}
			seenSet[kh] = struct{}{}
		}
		fullPath := unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf))
		var vh uint64
		var vst streamPrintStatus
		if _, masked := mask.exact[fullPath]; masked {
			switch dec.PeekKind() {
			case '"':
				if _, err := dec.ReadToken(); err != nil {
					return 0, spInvalidJSON
				}
				vh, vst = fnv64aConst('S'), spOK
			case '0':
				tok, err := dec.ReadToken()
				if err != nil || tok.Kind() != '0' {
					return 0, spInvalidJSON
				}
				if _, ferr := tok.Float(); ferr != nil && !errors.Is(ferr, strconv.ErrRange) {
					return 0, spReject
				}
				vh, vst = fnv64aConst('N'), spOK
			case 't', 'f':
				if _, err := dec.ReadToken(); err != nil {
					return 0, spInvalidJSON
				}
				vh, vst = fnv64aConst('B'), spOK
			case 'n':
				if _, err := dec.ReadToken(); err != nil {
					return 0, spInvalidJSON
				}
				vh, vst = fnv64aConst('Z'), spOK
			default:
				// Non-scalar (object/array) at a masked path: fail closed.
				return 0, spReject
			}
		} else if _, hasPrefix := mask.prefixes[fullPath]; hasPrefix {
			vh, vst = streamHashMaskedValue(dec, body, depth+1, mask, pathBuf)
		} else {
			vh, vst = streamHashValue(dec, body, depth+1, nil, true)
		}
		if vst != spOK {
			return 0, vst
		}
		sumAdd += mix64(kh ^ bits.RotateLeft64(vh, 17))
		sumXor ^= mix64(kh + vh)
		count++
	}
	if _, err := dec.ReadToken(); err != nil {
		return 0, spInvalidJSON
	}
	return finishObjHash(count, sumAdd, sumXor), spOK
}

// maxOrderMissTableBytes caps the per-document array summary table built by
// streamJSONArraysCtx (~80 bytes per map entry -> ~52k arrays within 4 MiB)
// before failing closed to the full DOM comparison.
const (
	maxOrderMissTableBytes = 4 << 20
	orderMissEntryBytes    = 80
	maxOrderMissArrays     = maxOrderMissTableBytes / orderMissEntryBytes
)

type arraySummary struct {
	count int
	ord1  uint64
	ord2  uint64
	start int
	end   int
}

// streamJSONArraysCtx walks a valid JSON document once in O(depth) memory and
// records a (count, 128-bit ordered hash) summary for every JSON array of
// length >= 2 keyed by its exact path hash, with cooperative ctx cancellation.
//
// Soundness property (when no body noise applies): two JSON arrays at the same
// path with equal count and equal (ord1, ord2) hashes have identical elements
// in identical order (modulo object key order), guaranteeing ArrayReordered is
// false. Any same-length array with a differing ordered hash fails closed to
// the full DOM comparison so drifted-element reorders and partial swaps never
// drop MissUnstableOrder. Invalid JSON, duplicate object keys, depth >
// bodyPrintMaxDepth, path hash collisions, or tables exceeding
// maxOrderMissTableBytes fail closed by returning (nil, false, nil).
func streamJSONArraysCtx(ctx context.Context, body []byte) (map[uint64]arraySummary, bool, error) {
	if len(body) == 0 {
		return nil, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	dec := jsontext.NewDecoder(
		bytes.NewBuffer(body),
		jsontext.AllowInvalidUTF8(true),
		jsontext.AllowDuplicateNames(true),
	)
	out := make(map[uint64]arraySummary, 4)
	var steps int
	_, st, err := streamHashArraysValue(ctx, dec, body, 0, fnv64aConst('R'), out, &steps)
	if err != nil {
		return nil, false, err
	}
	if st != spOK {
		return nil, false, nil
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, false, nil
	}
	return out, true, nil
}

func streamHashArraysValue(ctx context.Context, dec *jsontext.Decoder, body []byte, depth int, pathHash uint64, out map[uint64]arraySummary, steps *int) (uint64, streamPrintStatus, error) {
	*steps++
	if ctx != nil && (*steps&1023) == 0 {
		if err := ctx.Err(); err != nil {
			return 0, spReject, err
		}
	}
	switch dec.PeekKind() {
	case '{':
		if depth+1 > bodyPrintMaxDepth {
			return 0, spInvalidJSON, nil
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		var seenSmall [bodyPrintSmallObjKeys]uint64
		var seenSet map[uint64]struct{}
		var sumAdd, sumXor uint64
		count := 0
		for dec.PeekKind() != '}' {
			if dec.PeekKind() != '"' {
				return 0, spInvalidJSON, nil
			}
			kb, ks, isB, ok := readJSONStringZeroCopy(dec, body)
			if !ok {
				return 0, spInvalidJSON, nil
			}
			var kh uint64
			if isB {
				kh = fnv64aBytes('k', kb)
			} else {
				kh = fnv64aString('k', ks)
			}
			if count < bodyPrintSmallObjKeys {
				if slices.Contains(seenSmall[:count], kh) {
					return 0, spReject, nil
				}
				seenSmall[count] = kh
			} else {
				if seenSet == nil {
					seenSet = make(map[uint64]struct{}, bodyPrintSmallObjKeys*2)
					for _, prev := range seenSmall {
						seenSet[prev] = struct{}{}
					}
				}
				if _, dup := seenSet[kh]; dup {
					return 0, spReject, nil
				}
				seenSet[kh] = struct{}{}
			}
			childPath := mix64(pathHash ^ bits.RotateLeft64(kh, 13))
			vh, vst, err := streamHashArraysValue(ctx, dec, body, depth+1, childPath, out, steps)
			if err != nil || vst != spOK {
				return 0, vst, err
			}
			sumAdd += mix64(kh ^ bits.RotateLeft64(vh, 17))
			sumXor ^= mix64(kh + vh)
			count++
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		return finishObjHash(count, sumAdd, sumXor), spOK, nil

	case '[':
		if depth+1 > bodyPrintMaxDepth {
			return 0, spInvalidJSON, nil
		}
		arrStart := int(dec.InputOffset())
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		h := fnv.New64a()
		_, _ = h.Write([]byte{'['})
		var ord2 uint64 = 0x517cc1b727220a95
		var buf [8]byte
		count := 0
		for dec.PeekKind() != ']' {
			elemPath := mix64(pathHash ^ (uint64(count+1) * 0x9e3779b97f4a7c15))
			eh, est, err := streamHashArraysValue(ctx, dec, body, depth+1, elemPath, out, steps)
			if err != nil || est != spOK {
				return 0, est, err
			}
			binary.LittleEndian.PutUint64(buf[:], eh)
			_, _ = h.Write(buf[:])
			ord2 = mix64(bits.RotateLeft64(ord2, 11) ^ eh ^ uint64(count+1))
			count++
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		arrEnd := int(dec.InputOffset())
		binary.LittleEndian.PutUint64(buf[:], uint64(count))
		_, _ = h.Write(buf[:])
		ord1 := h.Sum64()
		if count >= 2 {
			if _, dup := out[pathHash]; dup || len(out) >= maxOrderMissArrays {
				return 0, spReject, nil
			}
			out[pathHash] = arraySummary{
				count: count,
				ord1:  ord1,
				ord2:  ord2,
				start: arrStart,
				end:   arrEnd,
			}
		}
		return ord1, spOK, nil

	case '"':
		sb, ss, isB, ok := readJSONStringZeroCopy(dec, body)
		if !ok {
			return 0, spInvalidJSON, nil
		}
		if isB {
			return fnv64aBytes('s', sb), spOK, nil
		}
		return fnv64aString('s', ss), spOK, nil

	case '0':
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '0' {
			return 0, spInvalidJSON, nil
		}
		// Hash the exact number token text so >53-bit integers (e.g. snowflake
		// IDs) never collide under float64 rounding; formatting differences
		// (1 vs 1.0) safely fail closed to the DOM comparison.
		return fnv64aString('n', tok.String()), spOK, nil

	case 't':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		return fnv64aConst('t'), spOK, nil

	case 'f':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		return fnv64aConst('f'), spOK, nil

	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON, nil
		}
		return fnv64aConst('z'), spOK, nil

	default:
		return 0, spInvalidJSON, nil
	}
}

// singleElemDiffCannotReorder proves in O(len(recArr)) time and O(1) memory
// (zero whole-array DOM) that matcher.ArrayReordered(recArr, liveArr) is
// necessarily false when:
//  1. recArr and liveArr are valid JSON arrays of equal length where every
//     element i != k is byte-for-byte identical (diffCount == 1);
//  2. recArr[k] and liveArr[k] (bounded <= 64 KiB) have identical leaf paths
//     and differ in at most one leaf (so liveArr[k] already matches L-1 of its
//     L leaves against recArr[k], meaning any j != k must match ALL L leaves
//     to strictly prefer j); AND
//  3. recArr contains no backslash escapes AND at least one plain JSON string
//     leaf of liveArr[k] (quoted `"..."`) does not appear anywhere in recArr
//     outside index k — proving no j != k can match all L leaves of liveArr[k].
//
// Any other shape (diffCount >= 2, > 1 differing leaf, backslash escapes, no
// unique plain string leaf, or oversized element) returns false (fail closed).
func singleElemDiffCannotReorder(recArr, liveArr []byte) bool {
	if idx := bytes.IndexByte(recArr, '['); idx >= 0 {
		recArr = recArr[idx:]
	}
	if idx := bytes.IndexByte(liveArr, '['); idx >= 0 {
		liveArr = liveArr[idx:]
	}
	if len(recArr) < 2 || len(liveArr) < 2 ||
		bytes.IndexByte(recArr, '\\') >= 0 ||
		!utf8.Valid(recArr) || !utf8.Valid(liveArr) {
		return false
	}
	rDec := jsontext.NewDecoder(bytes.NewBuffer(recArr), jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	lDec := jsontext.NewDecoder(bytes.NewBuffer(liveArr), jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	if tok, err := rDec.ReadToken(); err != nil || tok.Kind() != '[' {
		return false
	}
	if tok, err := lDec.ReadToken(); err != nil || tok.Kind() != '[' {
		return false
	}
	diffCount := 0
	var recDiff, liveDiff []byte
	var recBeforeEnd, recAfterStart int
	for rDec.PeekKind() != ']' && lDec.PeekKind() != ']' {
		rs := int(rDec.InputOffset())
		if err := rDec.SkipValue(); err != nil {
			return false
		}
		re := int(rDec.InputOffset())
		ls := int(lDec.InputOffset())
		if err := lDec.SkipValue(); err != nil {
			return false
		}
		le := int(lDec.InputOffset())
		rSlice := bytes.TrimSpace(recArr[rs:re])
		lSlice := bytes.TrimSpace(liveArr[ls:le])
		// Trim leading comma that sits between elements in InputOffset spans.
		if len(rSlice) > 0 && rSlice[0] == ',' {
			rSlice = bytes.TrimSpace(rSlice[1:])
		}
		if len(lSlice) > 0 && lSlice[0] == ',' {
			lSlice = bytes.TrimSpace(lSlice[1:])
		}
		if bytes.Equal(rSlice, lSlice) {
			continue
		}
		diffCount++
		if diffCount > 1 {
			return false
		}
		recDiff = rSlice
		liveDiff = lSlice
		recBeforeEnd = rs
		recAfterStart = re
	}
	if rDec.PeekKind() != ']' || lDec.PeekKind() != ']' {
		return false
	}
	if diffCount == 0 {
		return true
	}
	const maxElemBytes = 512 << 10
	if len(recDiff) > maxElemBytes || len(liveDiff) > maxElemBytes {
		return false
	}
	rVal, ok := decodeJSONForOrderCheck(recDiff)
	if !ok {
		return false
	}
	lVal, ok := decodeJSONForOrderCheck(liveDiff)
	if !ok {
		return false
	}
	rLeaves := map[string]string{}
	lLeaves := map[string]string{}
	var lStrQuoted [][]byte
	if !collectElemLeaves(rVal, "", rLeaves, nil) || !collectElemLeaves(lVal, "", lLeaves, &lStrQuoted) {
		return false
	}
	if len(rLeaves) != len(lLeaves) || len(lLeaves) == 0 {
		return false
	}
	leafDiffs := 0
	for k, lv := range lLeaves {
		rv, exists := rLeaves[k]
		if !exists {
			return false
		}
		if rv != lv {
			leafDiffs++
			if leafDiffs > 1 {
				return false
			}
		}
	}
	if leafDiffs == 0 {
		return true
	}
	recBefore := recArr[1:recBeforeEnd]
	recAfter := recArr[recAfterStart : len(recArr)-1]
	for _, needle := range lStrQuoted {
		if !bytes.Contains(recBefore, needle) && !bytes.Contains(recAfter, needle) {
			return true
		}
	}
	return false
}

func decodeJSONForOrderCheck(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func collectElemLeaves(v any, p string, out map[string]string, strQuoted *[][]byte) bool {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[p] = "{}"
			return true
		}
		for k, child := range x {
			if !collectElemLeaves(child, p+"\x00"+strconv.Quote(k), out, strQuoted) {
				return false
			}
		}
		return true
	case []any:
		return false // nested arrays inside differing element fail closed
	case string:
		out[p] = "s:" + x
		if strQuoted != nil && strings.IndexByte(x, '\\') < 0 && strings.IndexByte(x, '"') < 0 {
			q := make([]byte, len(x)+2)
			q[0] = '"'
			copy(q[1:], x)
			q[len(q)-1] = '"'
			*strQuoted = append(*strQuoted, q)
		}
		return true
	case json.Number:
		out[p] = "n:" + x.String()
		return true
	case bool:
		if x {
			out[p] = "b:1"
		} else {
			out[p] = "b:0"
		}
		return true
	case nil:
		out[p] = "z:"
		return true
	default:
		return false
	}
}

type jsonByteSpan struct {
	start int
	end   int
}

func jsonKindOfToken(k jsontext.Kind) string {
	switch k {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case '0':
		return "number"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "unknown"
	}
}

// streamPlainJSONDiffs compares two plain JSON documents (no learned noise,
// user body noise, clocks, redaction, or env rewrites) without materializing
// full DOM trees, emitting the exact same []strictField list as decodeJSONDoc
// + jsonDiffsTracked. When stopAt > 0, comparison may stop early once at least
// stopAt differences have been found, provided both documents are valid JSON
// (so truncated/corrupt JSON still falls back to bodyChanged()).
func streamPlainJSONDiffs(rec, live []byte, stopAt int) ([]strictField, bool) {
	return streamJSONDiffsMasked(rec, live, nil, stopAt)
}

// streamJSONDiffsMasked compares two JSON documents without materializing
// full DOM trees, excusing same-kind scalar differences at exact simple dotted
// paths in mask (e.g. learned ReqBodyNoise body.ts). Any non-scalar at a
// masked path, type mismatch at a masked path, missing/added masked field,
// dotted/bracketed object key along a masked prefix, or invalid JSON fails
// closed by returning (nil, false) so the caller falls back to full DOM
// comparison.
func streamJSONDiffsMasked(rec, live []byte, mask *bodyNoiseMask, stopAt int) ([]strictField, bool) {
	return streamJSONDiffsMaskedMode(rec, live, mask, stopAt, false)
}

// streamJSONDiffsMaskedLearn matches learn.Compare semantics: JSON numbers
// require exact token text (no float equivalence between "1" and "1.0") and
// object keys containing '.', '[', or ']' fail closed to DOM comparison even
// when mask is nil.
func streamJSONDiffsMaskedLearn(rec, live []byte, mask *bodyNoiseMask, stopAt int) ([]strictField, bool) {
	return streamJSONDiffsMaskedMode(rec, live, mask, stopAt, true)
}

func streamJSONDiffsMaskedMode(rec, live []byte, mask *bodyNoiseMask, stopAt int, learnMode bool) ([]strictField, bool) {
	if len(bytes.TrimSpace(rec)) == 0 || len(bytes.TrimSpace(live)) == 0 {
		return nil, false
	}
	if !utf8.Valid(rec) || !utf8.Valid(live) {
		return nil, false
	}
	// Trim only RFC 8259 leading/trailing whitespace (never ':' or ',') so
	// invalid leading-delimiter payloads fail closed to decodeJSONDoc.
	rStart := 0
	for rStart < len(rec) && (rec[rStart] == ' ' || rec[rStart] == '\t' || rec[rStart] == '\r' || rec[rStart] == '\n') {
		rStart++
	}
	lStart := 0
	for lStart < len(live) && (live[lStart] == ' ' || live[lStart] == '\t' || live[lStart] == '\r' || live[lStart] == '\n') {
		lStart++
	}
	if rStart >= len(rec) || lStart >= len(live) {
		return nil, false
	}
	// Trim trailing whitespace so top-level trailing-token check is exact.
	rEnd := len(rec)
	for rEnd > rStart && (rec[rEnd-1] == ' ' || rec[rEnd-1] == '\t' || rec[rEnd-1] == '\r' || rec[rEnd-1] == '\n') {
		rEnd--
	}
	lEnd := len(live)
	for lEnd > lStart && (live[lEnd-1] == ' ' || live[lEnd-1] == '\t' || live[lEnd-1] == '\r' || live[lEnd-1] == '\n') {
		lEnd--
	}
	var out []strictField
	stoppedEarly := false
	ok := streamDiffJSONSpan(
		rec, live,
		jsonByteSpan{start: rStart, end: rEnd},
		jsonByteSpan{start: lStart, end: lEnd},
		"", "body", mask, stopAt, 0, true, learnMode, &out, &stoppedEarly,
	)
	if !ok {
		return nil, false
	}
	if stoppedEarly {
		// Confirm both full documents are valid JSON (allowing duplicate keys
		// to match encoding/json) before trusting an early stop: invalid JSON
		// on either side would yield a single bodyChanged() diff under
		// decodeJSONDoc, which could beat stopAt >= 2.
		if !isValidJSONAllowDup(rec) || !isValidJSONAllowDup(live) {
			return nil, false
		}
	}
	return out, true
}

func isValidJSONAllowDup(b []byte) bool {
	dec := jsontext.NewDecoder(bytes.NewBuffer(b), jsontext.AllowDuplicateNames(true))
	if err := dec.SkipValue(); err != nil {
		return false
	}
	_, err := dec.ReadToken()
	return errors.Is(err, io.EOF)
}

func streamDiffJSONSpan(
	rec, live []byte,
	rSpan, lSpan jsonByteSpan,
	risk, shape string,
	mask *bodyNoiseMask,
	stopAt, depth int,
	isRoot bool,
	learnMode bool,
	out *[]strictField,
	stoppedEarly *bool,
) bool {
	if depth > bodyPrintMaxDepth {
		return false
	}
	rBytes := rec[rSpan.start:rSpan.end]
	lBytes := live[lSpan.start:lSpan.end]
	// Below root, both spans were already syntax-validated by SkipValue(), so
	// byte-identical subtrees are guaranteed valid and equal with 0 allocs.
	if !isRoot && bytes.Equal(rBytes, lBytes) {
		return true
	}
	name := "body"
	if risk != "" {
		name = "body." + risk
	}
	maskedExact := false
	if mask != nil {
		_, maskedExact = mask.exact[name]
	}
	// Below root, child string spans were already syntax-validated by
	// SkipValue() and UTF-8 validated at entry, so masked strings and simple
	// unescaped strings can be decided without allocating two jsontext decoders.
	if !isRoot && !testDisableLargeBodyFastPaths.Load() && len(rBytes) >= 2 && len(lBytes) >= 2 &&
		rBytes[0] == '"' && lBytes[0] == '"' &&
		rBytes[len(rBytes)-1] == '"' && lBytes[len(lBytes)-1] == '"' {
		if maskedExact {
			return true
		}
		if bytes.IndexByte(rBytes, '\\') < 0 && bytes.IndexByte(lBytes, '\\') < 0 {
			if strings.Contains(risk, "[]") {
				*out = append(*out, shaped(name, shape, models.DiffKindValueChanged, "", ""))
			} else {
				*out = append(*out, shaped(name, shape, models.DiffKindValueChanged, string(rBytes[1:len(rBytes)-1]), string(lBytes[1:len(lBytes)-1])))
			}
			return true
		}
	}
	rDec := jsontext.NewDecoder(bytes.NewBuffer(rBytes), jsontext.AllowDuplicateNames(true))
	lDec := jsontext.NewDecoder(bytes.NewBuffer(lBytes), jsontext.AllowDuplicateNames(true))
	rk := rDec.PeekKind()
	lk := lDec.PeekKind()
	if rk == 0 || lk == 0 {
		return false
	}
	rKind := jsonKindOfToken(rk)
	lKind := jsonKindOfToken(lk)
	if rKind != lKind {
		if maskedExact {
			return false
		}
		// Validate syntax of both spans before reporting a type change so
		// malformed JSON still falls back to decodeJSONDoc -> bodyChanged().
		if err := rDec.SkipValue(); err != nil {
			return false
		}
		if err := lDec.SkipValue(); err != nil {
			return false
		}
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		*out = append(*out, shaped(name, shape, models.DiffKindTypeChanged, rKind, lKind))
		return true
	}

	switch rk {
	case '{':
		if maskedExact {
			// Non-scalar at a masked leaf path: fail closed to full DOM.
			return false
		}
		rEntries, ok := scanJSONObjectSpans(rDec, rBytes, rSpan.start)
		if !ok {
			return false
		}
		lEntries, ok := scanJSONObjectSpans(lDec, lBytes, lSpan.start)
		if !ok {
			return false
		}
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		keys := make([]string, 0, len(rEntries)+len(lEntries))
		for k := range rEntries {
			keys = append(keys, k)
		}
		for k := range lEntries {
			if _, seen := rEntries[k]; !seen {
				keys = append(keys, k)
			}
		}
		if mask != nil || learnMode {
			for _, k := range keys {
				if strings.ContainsAny(k, ".[]") {
					return false
				}
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			if stopAt > 0 && len(*out) >= stopAt {
				*stoppedEarly = true
				return true
			}
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			childName := "body." + childRisk
			childShape := shape + "." + shapeKey(key)
			var childMask *bodyNoiseMask
			if mask != nil {
				if _, isEx := mask.exact[childName]; isEx {
					childMask = mask
				} else if _, isPfx := mask.prefixes[childName]; isPfx {
					childMask = mask
				}
			}
			rs, inRec := rEntries[key]
			ls, inLive := lEntries[key]
			switch {
			case inRec && inLive:
				if !streamDiffJSONSpan(rec, live, rs, ls, childRisk, childShape, childMask, stopAt, depth+1, false, learnMode, out, stoppedEarly) {
					return false
				}
			case !inLive:
				if childMask != nil {
					return false
				}
				*out = append(*out, shaped(childName, childShape, models.DiffKindMissingInLive, "", ""))
			default:
				if childMask != nil {
					return false
				}
				*out = append(*out, shaped(childName, childShape, models.DiffKindMissingInMock, "", ""))
			}
		}
		return true

	case '[':
		if maskedExact {
			return false
		}
		if mask != nil {
			if _, isPfx := mask.prefixes[name]; isPfx {
				return false
			}
		}
		if _, err := rDec.ReadToken(); err != nil {
			return false
		}
		if _, err := lDec.ReadToken(); err != nil {
			return false
		}
		type elemPair struct {
			r jsonByteSpan
			l jsonByteSpan
		}
		var diffPairs []elemPair
		rLen, lLen := 0, 0
		for rDec.PeekKind() != ']' && lDec.PeekKind() != ']' {
			rs, ok := skipJSONValueSpan(rDec, rBytes, rSpan.start)
			if !ok {
				return false
			}
			ls, ok := skipJSONValueSpan(lDec, lBytes, lSpan.start)
			if !ok {
				return false
			}
			if !bytes.Equal(rec[rs.start:rs.end], live[ls.start:ls.end]) {
				diffPairs = append(diffPairs, elemPair{r: rs, l: ls})
			}
			rLen++
			lLen++
		}
		for rDec.PeekKind() != ']' {
			if _, ok := skipJSONValueSpan(rDec, rBytes, rSpan.start); !ok {
				return false
			}
			rLen++
		}
		for lDec.PeekKind() != ']' {
			if _, ok := skipJSONValueSpan(lDec, lBytes, lSpan.start); !ok {
				return false
			}
			lLen++
		}
		if _, err := rDec.ReadToken(); err != nil {
			return false
		}
		if _, err := lDec.ReadToken(); err != nil {
			return false
		}
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		if rLen != lLen {
			f := shaped(name, shape, models.DiffKindValueChanged, strconv.Itoa(rLen)+" elements", strconv.Itoa(lLen)+" elements")
			f.arrayCount = true
			*out = append(*out, f)
			return true
		}
		elemRisk, elemShape := risk+"[]", shape+"[]"
		for _, p := range diffPairs {
			if stopAt > 0 && len(*out) >= stopAt {
				*stoppedEarly = true
				return true
			}
			if !streamDiffJSONSpan(rec, live, p.r, p.l, elemRisk, elemShape, nil, stopAt, depth+1, false, learnMode, out, stoppedEarly) {
				return false
			}
		}
		return true

	case '"':
		rt, rErr := rDec.ReadToken()
		lt, lErr := lDec.ReadToken()
		if rErr != nil || lErr != nil || rt.Kind() != '"' || lt.Kind() != '"' {
			return false
		}
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		if maskedExact {
			return true
		}
		rs, ls := rt.String(), lt.String()
		if rs == ls {
			return true
		}
		f := shaped(name, shape, models.DiffKindValueChanged, rs, ls)
		if strings.Contains(risk, "[]") {
			f.diff.Expected, f.diff.Actual = "", ""
		}
		*out = append(*out, f)
		return true

	case '0':
		rt, rErr := rDec.ReadToken()
		lt, lErr := lDec.ReadToken()
		if rErr != nil || lErr != nil || rt.Kind() != '0' || lt.Kind() != '0' {
			return false
		}
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		if maskedExact {
			return true
		}
		rs := string(bytes.TrimSpace(rBytes))
		ls := string(bytes.TrimSpace(lBytes))
		if rs == ls || (!learnMode && sameScalar(json.Number(rs), json.Number(ls))) {
			return true
		}
		f := shaped(name, shape, models.DiffKindValueChanged, rs, ls)
		if strings.Contains(risk, "[]") {
			f.diff.Expected, f.diff.Actual = "", ""
		}
		*out = append(*out, f)
		return true

	case 't', 'f':
		rt, rErr := rDec.ReadToken()
		lt, lErr := lDec.ReadToken()
		if rErr != nil || lErr != nil {
			return false
		}
		rb, lb := rt.Bool(), lt.Bool()
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		if maskedExact {
			return true
		}
		if rb == lb {
			return true
		}
		f := shaped(name, shape, models.DiffKindValueChanged, strconv.FormatBool(rb), strconv.FormatBool(lb))
		if strings.Contains(risk, "[]") {
			f.diff.Expected, f.diff.Actual = "", ""
		}
		*out = append(*out, f)
		return true

	case 'n':
		if _, err := rDec.ReadToken(); err != nil {
			return false
		}
		if _, err := lDec.ReadToken(); err != nil {
			return false
		}
		if isRoot {
			if _, err := rDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
			if _, err := lDec.ReadToken(); !errors.Is(err, io.EOF) {
				return false
			}
		}
		return true
	}
	return false
}

func skipJSONValueSpan(dec *jsontext.Decoder, local []byte, baseOff int) (jsonByteSpan, bool) {
	start := skipJSONWS(local, int(dec.InputOffset()))
	if start >= len(local) {
		return jsonByteSpan{}, false
	}
	if err := dec.SkipValue(); err != nil {
		return jsonByteSpan{}, false
	}
	end := int(dec.InputOffset())
	if end < start || end > len(local) {
		return jsonByteSpan{}, false
	}
	return jsonByteSpan{start: baseOff + start, end: baseOff + end}, true
}

func scanJSONObjectSpans(dec *jsontext.Decoder, local []byte, baseOff int) (map[string]jsonByteSpan, bool) {
	if _, err := dec.ReadToken(); err != nil {
		return nil, false
	}
	entries := make(map[string]jsonByteSpan)
	for dec.PeekKind() != '}' {
		if dec.PeekKind() != '"' {
			return nil, false
		}
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '"' {
			return nil, false
		}
		key := tok.String()
		sp, ok := skipJSONValueSpan(dec, local, baseOff)
		if !ok {
			return nil, false
		}
		entries[key] = sp
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, false
	}
	return entries, true
}
