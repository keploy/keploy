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
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

const maxMasksPerBucket = 64

type maskedBodySubBucket struct {
	mask    *bodyNoiseMask
	byPrint map[uint64][]int
	all     []int
}

// bodyBucket is one bucket of an index filed by the bodies of its recordings
// (bodyFilings.file / bodyFilings.fileStrict): the positions of the recordings
// whose body the pass compares plainly by their body's print, optional
// ReqBodyNoise-masked JSON sub-buckets (masked), and the positions of the
// others (rest), each in the bucket's order, which its positions increase in. A
// call whose body has a print may be only the recordings of that print, the
// matching masked sub-bucket entries, and the rest.
type bodyBucket struct {
	byPrint map[uint64][]int
	masked  []maskedBodySubBucket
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
	for _, p := range ps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sum, ok := print(p); ok {
			s := append(b.byPrint[sum], p)
			b.byPrint[sum] = s
			if len(s) == 2 {
				if b.next == nil {
					b.next = map[uint64]*atomic.Int64{}
				}
				b.next[sum] = &atomic.Int64{}
			}
		} else {
			b.rest = append(b.rest, p)
		}
	}
	f.filings.Add(1)
	f.mu.Lock()
	f.filed[key] = b
	f.mu.Unlock()
	return b, nil
}

// fileStrict is file extended with ReqBodyNoise-masked JSON sub-buckets for
// the strict pass. Recordings that plainFn prints go into byPrint; those
// maskedFn prints go into either byPrint (when mask == nil, e.g. header-only
// ReqBodyNoise) or a per-mask sub-bucket (up to maxMasksPerBucket distinct
// masks per path); all others go into rest.
func (f *bodyFilings) fileStrict(ctx context.Context, key string, ps []int, plainFn func(p int) (uint64, bool), maskedFn func(p int) (*bodyNoiseMask, uint64, bool)) (*bodyBucket, error) {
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
	var maskIdx map[string]int
	for _, p := range ps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sum, ok := plainFn(p); ok {
			s := append(b.byPrint[sum], p)
			b.byPrint[sum] = s
			if len(s) == 2 {
				if b.next == nil {
					b.next = map[uint64]*atomic.Int64{}
				}
				b.next[sum] = &atomic.Int64{}
			}
			continue
		}
		if mask, sum, ok := maskedFn(p); ok {
			if mask == nil {
				s := append(b.byPrint[sum], p)
				b.byPrint[sum] = s
				if len(s) == 2 {
					if b.next == nil {
						b.next = map[uint64]*atomic.Int64{}
					}
					b.next[sum] = &atomic.Int64{}
				}
				continue
			}
			idx, exists := -1, false
			if maskIdx != nil {
				idx, exists = maskIdx[mask.sig]
			}
			if !exists {
				if len(b.masked) >= maxMasksPerBucket {
					b.rest = append(b.rest, p)
					continue
				}
				if maskIdx == nil {
					maskIdx = make(map[string]int, 4)
				}
				idx = len(b.masked)
				maskIdx[mask.sig] = idx
				b.masked = append(b.masked, maskedBodySubBucket{
					mask:    mask,
					byPrint: map[uint64][]int{},
				})
			}
			sub := &b.masked[idx]
			sub.byPrint[sum] = append(sub.byPrint[sum], p)
			sub.all = append(sub.all, p)
			continue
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
// be, in the bucket's order.
func (b *bodyBucket) of(sum uint64) []int {
	same := b.byPrint[sum]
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

// ofWithBody are the positions of the bucket a strict call whose body has the
// plain print sum and raw bytes liveBody may be, in the bucket's order,
// including matching ReqBodyNoise-masked JSON sub-buckets.
func (b *bodyBucket) ofWithBody(sum uint64, liveBody []byte) []int {
	if len(b.masked) == 0 {
		return b.of(sum)
	}
	var first []int
	var out []int
	add := func(ps []int) {
		if len(ps) == 0 {
			return
		}
		if first == nil && out == nil {
			first = ps
			return
		}
		if out == nil {
			out = make([]int, 0, len(first)+len(ps))
			out = append(out, first...)
			first = nil
		}
		out = append(out, ps...)
	}
	add(b.byPrint[sum])
	isJSONObjOrArr := isJSONObjectOrArrayTrimmed(liveBody)
	for i := range b.masked {
		if !isJSONObjOrArr {
			continue
		}
		sub := &b.masked[i]
		if msum, ok := maskedLiveBodyPrint(liveBody, sub.mask); ok {
			add(sub.byPrint[msum])
		} else {
			// Fail-closed: if liveBody looked like JSON yet could not be
			// masked-printed, include all recordings of this mask sub-bucket.
			add(sub.all)
		}
	}
	add(b.rest)
	if out == nil {
		return first
	}
	slices.Sort(out)
	return out
}

// livePrintFor is livePrint disabled when connection env rewrites are active
// (envrewrite.MatchValue / MatchEmptied may excuse body differences on any
// field).
func livePrintFor(ctx context.Context, db integrations.MockMemDb, n strictNoise, body []byte) (uint64, bool) {
	if ctx != nil && envrewrite.Active(ctx) {
		return 0, false
	}
	return livePrint(db, n, body)
}

// livePrint is the print of a strict call's body where its bucket is read by
// its recordings' bodies (bodyFilings.file), ok false where the call
// compares every recording of its bucket: where keploy.yml declares noise of request bodies
// (an entry excuses a member only the live body has, CoversAdded, or a value
// its patterns cover), where the replay may declare a source of a recording
// (a declared clock rule lets a field of its body change, clocksWith; the
// strict pass runs which reads them), and where the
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
	switch mediaTypeKey(headerValue(r.Header, "Content-Type")) {
	case "application/x-www-form-urlencoded", "multipart/form-data":
		return 0, false
	}
	raw := unsafe.Slice(unsafe.StringData(r.Body), len(r.Body))
	if len(m.Noise) == 0 {
		return bodyPrint(raw, nil)
	}
	k := strictKnown{values: util.NewNoiseChecker(m.Noise)}
	if k.redacted(r.Body) {
		return 0, false
	}
	return bodyPrint(recordedBody(r), k.redacted)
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
