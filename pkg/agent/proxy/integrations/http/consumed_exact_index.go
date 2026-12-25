package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"math/bits"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	maxBodyNoiseLookupCacheEntries = 64
	maxConsumedNoiseStates         = 8
	maxExactSetNoiseSnapshots      = 8
	noisePatternSentinel           = "\x00__NOISE_PAT__"
)

var (
	bodyNoiseLookupCache      sync.Map // string -> matcher.NoiseLookup
	bodyNoiseLookupCacheCount atomic.Int32
)

// canonicalNoiseMapKey returns a deterministic string encoding of a
// noise map (sorted keys and sorted pattern slices).
func canonicalNoiseMapKey(m map[string][]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\x1e')
		}
		b.WriteString(k)
		b.WriteByte('\x1f')
		pats := m[k]
		if len(pats) == 1 {
			b.WriteString(pats[0])
		} else if len(pats) > 1 {
			cp := append([]string(nil), pats...)
			sort.Strings(cp)
			for j, p := range cp {
				if j > 0 {
					b.WriteByte('\x1d')
				}
				b.WriteString(p)
			}
		}
	}
	return b.String()
}

// cachedBodyNoiseLookup returns an immutable matcher.NoiseLookup for
// bodyNoise, reusing compiled regexes across calls for the same config.
func cachedBodyNoiseLookup(bodyNoise map[string][]string) matcher.NoiseLookup {
	if len(bodyNoise) == 0 {
		return matcher.NoiseLookup{}
	}
	key := canonicalNoiseMapKey(bodyNoise)
	if v, ok := bodyNoiseLookupCache.Load(key); ok {
		return v.(matcher.NoiseLookup)
	}
	nl := matcher.NewNoiseLookup(bodyNoise)
	if bodyNoiseLookupCacheCount.Load() < maxBodyNoiseLookupCacheEntries {
		if _, loaded := bodyNoiseLookupCache.LoadOrStore(key, nl); !loaded {
			bodyNoiseLookupCacheCount.Add(1)
		}
	}
	return nl
}

// bodyNoiseCacheKey returns the cache key for n.body. Returns ("", true) when
// n.body is empty, and ("", false) if n.body is non-empty without raw keys so
// caches never cross-contaminate.
func bodyNoiseCacheKey(n strictNoise) (string, bool) {
	if n.body.Empty() {
		return "", true
	}
	if len(n.userBodyNoiseRaw) == 0 {
		return "", false
	}
	return canonicalNoiseMapKey(n.userBodyNoiseRaw), true
}

// strictNoiseFPKey returns the combined cache key for (n.url, n.body,
// content-type header noise) used by fingerprint caches.
func strictNoiseFPKey(n strictNoise) (string, bool) {
	bKey, ok := bodyNoiseCacheKey(n)
	if !ok {
		return "", false
	}
	ctNoise := headerContentTypeNoisy(n)
	if len(n.url) == 0 && bKey == "" && !ctNoise {
		return "", true
	}
	uKey := urlNoiseKey(n.url)
	if !ctNoise {
		return uKey + "\x01" + bKey, true
	}
	return uKey + "\x01" + bKey + "\x01ct", true
}

func headerContentTypeNoisy(n strictNoise) bool {
	if n.header["content-type"] {
		return true
	}
	_, guarded := n.headerPats["content-type"]
	return guarded
}

func maskedExactPath(path string, urlNoise []*regexp.Regexp) string {
	if len(urlNoise) == 0 {
		return strings.TrimPrefix(normalizeExactPath(path), "/")
	}
	return strings.TrimPrefix(maskURLNoise(path, urlNoise), "/")
}

func canonicalQueryValuesForFP(vals url.Values, urlNoise []*regexp.Regexp) (string, bool) {
	if len(vals) == 0 {
		return "", true
	}
	if _, presigned := parsePresignedSigV4(vals); presigned {
		return "", false
	}
	var copied url.Values
	for k, vs := range vals {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		if copied == nil {
			copied = make(url.Values, len(vals))
		}
		if len(urlNoise) > 0 {
			mv := make([]string, len(vs))
			for i, v := range vs {
				mv[i] = maskURLNoise(v, urlNoise)
			}
			if len(mv) > 1 {
				sort.Strings(mv)
			}
			copied[k] = mv
		} else if len(vs) > 1 {
			sv := append([]string(nil), vs...)
			sort.Strings(sv)
			copied[k] = sv
		} else {
			copied[k] = vs
		}
	}
	if len(copied) == 0 {
		return "", true
	}
	return copied.Encode(), true
}

func canonicalQueryStringForFP(rawQuery string, urlNoise []*regexp.Regexp) (string, bool) {
	if rawQuery == "" {
		return "", true
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		if len(urlNoise) > 0 {
			return maskURLNoise(rawQuery, urlNoise), true
		}
		return rawQuery, true
	}
	return canonicalQueryValuesForFP(vals, urlNoise)
}

func firstNonWSByte(b []byte) (byte, bool) {
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b[i], true
		}
	}
	return 0, false
}

func firstNonWSByteString(s string) (byte, bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return s[i], true
		}
	}
	return 0, false
}

func canonicalFormBodyWithNoise(bodyStr string, nl matcher.NoiseLookup) (encoded string, empty bool, ok bool) {
	vals, err := url.ParseQuery(bodyStr)
	if err != nil {
		return "", false, false
	}
	if nl.Empty() {
		if len(vals) == 0 {
			return "", true, true
		}
		copied := make(url.Values, len(vals))
		for k, vs := range vals {
			if len(vs) > 1 {
				sv := append([]string(nil), vs...)
				sort.Strings(sv)
				copied[k] = sv
			} else {
				copied[k] = vs
			}
		}
		return copied.Encode(), false, true
	}
	copied := make(url.Values, len(vals))
	for k, vs := range vals {
		if nl.Covers(k, "", false) {
			continue
		}
		if _, pats, matched := nl.Entry(k); matched && len(pats) > 0 {
			copied[k] = []string{noisePatternSentinel}
			continue
		}
		if len(vs) > 1 {
			sv := append([]string(nil), vs...)
			sort.Strings(sv)
			copied[k] = sv
		} else {
			copied[k] = vs
		}
	}
	if len(copied) == 0 {
		return "", true, true
	}
	return copied.Encode(), false, true
}

// streamBodyPrintWithNoiseLookup hashes body in a single streaming pass while
// applying keploy.yml's matcher.NoiseLookup rules soundly:
//   - patternless rules covering an object member omit that member (matching
//     jsonDiffsTracked's Covers + CoversAdded excusal);
//   - patternless rules covering an array element replace the element with a
//     constant sentinel while keeping array length;
//   - patterned rules covering a scalar replace the scalar with a constant
//     sentinel (while keeping key presence and recursing into containers).
//
// Two bodies that strictDiff finds equal under nl always produce the same
// print (zero false negatives); any collision is verified by strictFitsMock.
func streamBodyPrintWithNoiseLookup(body []byte, nl matcher.NoiseLookup) (uint64, bool) {
	if nl.Empty() {
		return streamBodyPrint(body, nil, false)
	}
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
	var stackBuf [256]byte
	root, st := streamHashNoiseValue(dec, body, 0, nl, stackBuf[:0])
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
		h, ok := hashJSONValueWithNoise(v, "", nl)
		if !ok {
			return 0, false
		}
		return mix64(h ^ uint64('J')), true
	default:
		return rawBodyPrint(body), true
	}
}

func isJSONContainerKind(k jsontext.Kind) bool {
	return k == '{' || k == '['
}

func streamHashNoiseValue(dec *jsontext.Decoder, body []byte, depth int, nl matcher.NoiseLookup, riskBuf []byte) (uint64, streamPrintStatus) {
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
		seenCount := 0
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
			prevLen := len(riskBuf)
			if prevLen > 0 {
				riskBuf = append(riskBuf, '.')
			}
			if isB {
				kh = fnv64aBytes('k', kb)
				riskBuf = append(riskBuf, kb...)
			} else {
				kh = fnv64aString('k', ks)
				riskBuf = append(riskBuf, ks...)
			}
			if seenCount < bodyPrintSmallObjKeys {
				if slices.Contains(seenSmall[:seenCount], kh) {
					return 0, spFallbackDup
				}
				seenSmall[seenCount] = kh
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
			seenCount++
			childRisk := unsafe.String(unsafe.SliceData(riskBuf), len(riskBuf))
			_, pats, noisy := nl.Entry(childRisk)
			if noisy && len(pats) == 0 {
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				riskBuf = riskBuf[:prevLen]
				continue
			}
			if noisy && len(pats) > 0 && !isJSONContainerKind(dec.PeekKind()) {
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				vh := fnv64aConst('P')
				sumAdd += mix64(kh ^ bits.RotateLeft64(vh, 17))
				sumXor ^= mix64(kh + vh)
				count++
				riskBuf = riskBuf[:prevLen]
				continue
			}
			vh, vst := streamHashNoiseValue(dec, body, depth+1, nl, riskBuf)
			riskBuf = riskBuf[:prevLen]
			if vst == spReject {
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
		riskBuf = append(riskBuf, '[', ']')
		elemRisk := unsafe.String(unsafe.SliceData(riskBuf), len(riskBuf))
		_, elemPats, elemNoisy := nl.Entry(elemRisk)
		h := fnv64aConst('a')
		count := 0
		sawReject := false
		for dec.PeekKind() != ']' {
			var eh uint64
			var est streamPrintStatus
			switch {
			case elemNoisy && len(elemPats) == 0:
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				eh, est = fnv64aConst('A'), spOK
			case elemNoisy && len(elemPats) > 0 && !isJSONContainerKind(dec.PeekKind()):
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				eh, est = fnv64aConst('P'), spOK
			default:
				eh, est = streamHashNoiseValue(dec, body, depth+1, nl, riskBuf)
			}
			if est == spReject {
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
			return fnv64aBytes('s', sb), spOK
		}
		return fnv64aString('s', ss), spOK

	case '0':
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '0' {
			return 0, spInvalidJSON
		}
		f, ferr := tok.Float()
		if ferr != nil && !errors.Is(ferr, strconv.ErrRange) {
			return 0, spReject
		}
		if f == 0 {
			f = 0
		}
		return fnv64aNumber(math.Float64bits(f)), spOK

	case 't':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return fnv64aConst('t'), spOK

	case 'f':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return fnv64aConst('f'), spOK

	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return fnv64aConst('z'), spOK

	default:
		return 0, spInvalidJSON
	}
}

func hashJSONValueWithNoise(v interface{}, risk string, nl matcher.NoiseLookup) (uint64, bool) {
	switch t := v.(type) {
	case map[string]interface{}:
		var sumAdd, sumXor uint64
		count := 0
		for key, val := range t {
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			_, pats, noisy := nl.Entry(childRisk)
			if noisy && len(pats) == 0 {
				continue
			}
			kh := fnv64aString('k', key)
			var vh uint64
			var ok bool
			if noisy && len(pats) > 0 && isScalar(val) {
				vh, ok = fnv64aConst('P'), true
			} else {
				vh, ok = hashJSONValueWithNoise(val, childRisk, nl)
			}
			if !ok {
				return 0, false
			}
			sumAdd += mix64(kh ^ bits.RotateLeft64(vh, 17))
			sumXor ^= mix64(kh + vh)
			count++
		}
		return finishObjHash(count, sumAdd, sumXor), true
	case []interface{}:
		elemRisk := risk + "[]"
		_, elemPats, elemNoisy := nl.Entry(elemRisk)
		h := fnv64aConst('a')
		for _, e := range t {
			var eh uint64
			var ok bool
			switch {
			case elemNoisy && len(elemPats) == 0:
				eh, ok = fnv64aConst('A'), true
			case elemNoisy && len(elemPats) > 0 && isScalar(e):
				eh, ok = fnv64aConst('P'), true
			default:
				eh, ok = hashJSONValueWithNoise(e, elemRisk, nl)
			}
			if !ok {
				return 0, false
			}
			h = mix64(h ^ (eh + 0x9e3779b97f4a7c15))
		}
		return mix64(h ^ uint64(len(t))), true
	case string:
		return fnv64aString('s', t), true
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0, false
		}
		if f == 0 {
			f = 0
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

func exactRequestFingerprintBytesWithNoise(method, path, canonicalQuery, contentType string, body []byte, n strictNoise) ([32]byte, bool) {
	mt := mediaTypeKey(contentType)
	if isMultipartMediaType(mt) {
		return [32]byte{}, false
	}
	if mt == "application/x-www-form-urlencoded" && headerContentTypeNoisy(n) {
		return [32]byte{}, false
	}
	h := sha256.New()
	_, _ = io.WriteString(h, method)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, maskedExactPath(path, n.url))
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, canonicalQuery)
	_, _ = h.Write([]byte{0})

	if len(body) == 0 {
		_, _ = h.Write([]byte{'E'})
		var out [32]byte
		h.Sum(out[:0])
		return out, true
	}

	if mt == "application/x-www-form-urlencoded" {
		first, hasFirst := firstNonWSByte(body)
		isJSON := false
		if hasFirst && (first == '{' || first == '[' || first == '"' || first == 't' || first == 'f' || first == 'n' || first == '-' || (first >= '0' && first <= '9')) {
			_, isJSON = decodeJSONDoc(body)
		}
		if !isJSON {
			if enc, empty, ok := canonicalFormBodyWithNoise(string(body), n.body); ok {
				if empty {
					_, _ = h.Write([]byte{'E'})
				} else {
					_, _ = h.Write([]byte{'F'})
					_, _ = io.WriteString(h, enc)
				}
				var out [32]byte
				h.Sum(out[:0])
				return out, true
			}
			_, _ = h.Write([]byte{'R'})
			_, _ = h.Write(body)
			var out [32]byte
			h.Sum(out[:0])
			return out, true
		}
	}

	if len(body) > 64*1024 {
		first, hasFirst := firstNonWSByte(body)
		if !hasFirst || (first != '{' && first != '[') {
			_, _ = h.Write([]byte{'R'})
			_, _ = h.Write(body)
			var out [32]byte
			h.Sum(out[:0])
			return out, true
		}
	}

	sum, ok := streamBodyPrintWithNoiseLookup(body, n.body)
	if !ok {
		return [32]byte{}, false
	}
	var buf [9]byte
	buf[0] = 'B'
	binary.LittleEndian.PutUint64(buf[1:], sum)
	_, _ = h.Write(buf[:])
	var out [32]byte
	h.Sum(out[:0])
	return out, true
}

// exactRequestFingerprintStringWithNoise computes the identical fingerprint as
// exactRequestFingerprintBytesWithNoise directly from a string body without
// copying large raw bodies onto the heap.
func exactRequestFingerprintStringWithNoise(method, path, canonicalQuery, contentType, body string, n strictNoise) ([32]byte, bool) {
	mt := mediaTypeKey(contentType)
	if isMultipartMediaType(mt) {
		return [32]byte{}, false
	}
	if mt == "application/x-www-form-urlencoded" && headerContentTypeNoisy(n) {
		return [32]byte{}, false
	}
	h := sha256.New()
	_, _ = io.WriteString(h, method)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, maskedExactPath(path, n.url))
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, canonicalQuery)
	_, _ = h.Write([]byte{0})

	if len(body) == 0 {
		_, _ = h.Write([]byte{'E'})
		var out [32]byte
		h.Sum(out[:0])
		return out, true
	}

	bodyView := unsafe.Slice(unsafe.StringData(body), len(body))

	if mt == "application/x-www-form-urlencoded" {
		first, hasFirst := firstNonWSByteString(body)
		isJSON := false
		if hasFirst && (first == '{' || first == '[' || first == '"' || first == 't' || first == 'f' || first == 'n' || first == '-' || (first >= '0' && first <= '9')) {
			_, isJSON = decodeJSONDoc(bodyView)
		}
		if !isJSON {
			if enc, empty, ok := canonicalFormBodyWithNoise(body, n.body); ok {
				if empty {
					_, _ = h.Write([]byte{'E'})
				} else {
					_, _ = h.Write([]byte{'F'})
					_, _ = io.WriteString(h, enc)
				}
				var out [32]byte
				h.Sum(out[:0])
				return out, true
			}
			_, _ = h.Write([]byte{'R'})
			_, _ = io.WriteString(h, body)
			var out [32]byte
			h.Sum(out[:0])
			return out, true
		}
	}

	if len(body) > 64*1024 {
		first, hasFirst := firstNonWSByteString(body)
		if !hasFirst || (first != '{' && first != '[') {
			_, _ = h.Write([]byte{'R'})
			_, _ = io.WriteString(h, body)
			var out [32]byte
			h.Sum(out[:0])
			return out, true
		}
	}

	sum, ok := streamBodyPrintWithNoiseLookup(bodyView, n.body)
	if !ok {
		return [32]byte{}, false
	}
	var buf [9]byte
	buf[0] = 'B'
	binary.LittleEndian.PutUint64(buf[1:], sum)
	_, _ = h.Write(buf[:])
	var out [32]byte
	h.Sum(out[:0])
	return out, true
}

func recordedExactRequestFingerprintWithNoise(m *models.Mock, n strictNoise) ([32]byte, string, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return [32]byte{}, "", false
	}
	r := m.Spec.HTTPReq
	path, vals := recordedStrictURL(m)
	routeKey := string(r.Method) + "\x00" + maskedExactPath(path, n.url)
	if r.BodyUndecoded || len(m.Spec.Clocks) > 0 {
		return [32]byte{}, routeKey, false
	}
	cq, cqOK := canonicalQueryValuesForFP(vals, n.url)
	if !cqOK {
		return [32]byte{}, routeKey, false
	}
	ct := headerValue(r.Header, "Content-Type")
	fp, fpOK := exactRequestFingerprintStringWithNoise(string(r.Method), path, cq, ct, r.Body, n)
	return fp, routeKey, fpOK
}

// consumedExactIndexSlot keys the per-store incremental ConsumedInCallView
// exact-fingerprint index stored via integrations.Keep.
type consumedExactIndexSlot struct{}

type consumedExactState struct {
	viewGen         uint64
	indexedLen      int
	firstPtr        *models.Mock
	lastPtr         *models.Mock
	byFP            map[[32]byte][]*models.Mock
	fallbackByRoute map[string][]*models.Mock
	fallbackWild    map[string][]*models.Mock
}

type consumedExactHolder struct {
	mu      sync.Mutex
	hooked  bool
	states  map[string]*consumedExactState // noiseKey -> state
	declSrc bool
}

func (h *consumedExactHolder) clear() {
	h.mu.Lock()
	clear(h.states)
	h.hooked = false
	h.mu.Unlock()
}

func (st *consumedExactState) reset(viewGen uint64) {
	st.viewGen = viewGen
	st.indexedLen = 0
	st.firstPtr = nil
	st.lastPtr = nil
	clear(st.byFP)
	clear(st.fallbackByRoute)
	clear(st.fallbackWild)
}

func (st *consumedExactState) addMock(cm *models.Mock, n strictNoise, declaresSources bool) {
	if cm == nil || cm.Spec.HTTPReq == nil || hasVariables(cm) {
		return
	}
	r := cm.Spec.HTTPReq
	method := string(r.Method)
	if declaresSources || !isExactLiteralRecording(cm) || r.BodyUndecoded || len(cm.Spec.Clocks) > 0 {
		if learnsURL(cm) {
			if st.fallbackWild == nil {
				st.fallbackWild = make(map[string][]*models.Mock)
			}
			st.fallbackWild[method] = append(st.fallbackWild[method], cm)
			return
		}
		path, _ := recordedStrictURL(cm)
		rk := method + "\x00" + maskedExactPath(path, n.url)
		if st.fallbackByRoute == nil {
			st.fallbackByRoute = make(map[string][]*models.Mock)
		}
		st.fallbackByRoute[rk] = append(st.fallbackByRoute[rk], cm)
		return
	}
	fp, rk, ok := recordedExactRequestFingerprintWithNoise(cm, n)
	if !ok {
		if st.fallbackByRoute == nil {
			st.fallbackByRoute = make(map[string][]*models.Mock)
		}
		st.fallbackByRoute[rk] = append(st.fallbackByRoute[rk], cm)
		return
	}
	if st.byFP == nil {
		st.byFP = make(map[[32]byte][]*models.Mock)
	}
	st.byFP[fp] = append(st.byFP[fp], cm)
}

// hasConsumedExactMatch reports whether any mock in integrations.ConsumedInCallView(db)
// matches input under strictFitsMock and satisfies extraFilter (when non-nil).
//
// In the common path it incrementally indexes newly consumed mocks per
// (open test view, noiseKey) in O(1) amortized time and O(1) lookup, verifying
// every candidate with strictFitsMock so there are zero false positives and
// zero false negatives. When envrewrite is active, noise cannot be keyed, or
// the call's store cannot be cached, it falls back cleanly to a linear scan.
func (h *HTTP) hasConsumedExactMatch(
	ctx context.Context,
	input *req,
	live destination,
	db integrations.MockMemDb,
	sieve strictSieve,
	n strictNoise,
	extraFilter func(*models.Mock) bool,
) bool {
	if input == nil || input.url == nil || db == nil {
		return false
	}
	linearFallback := func() bool {
		consumed, oneView := integrations.ConsumedInCallView(db)
		if !oneView || len(consumed) == 0 {
			return false
		}
		hasEnv := envrewrite.Active(ctx)
		for _, cm := range consumed {
			if cm == nil || cm.Spec.HTTPReq == nil || hasVariables(cm) {
				continue
			}
			if extraFilter != nil && !extraFilter(cm) {
				continue
			}
			if string(cm.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if !hasEnv && !sieve.mayBe(cm) {
				continue
			}
			if strictFitsMock(ctx, input, live, cm, n) {
				return true
			}
		}
		return false
	}

	if envrewrite.Active(ctx) {
		return linearFallback()
	}
	noiseKey, noiseOK := strictNoiseFPKey(n)
	if !noiseOK {
		return linearFallback()
	}
	base, okBase := cacheKeyBase(db)
	if !okBase {
		return linearFallback()
	}
	rawHolder, kept := integrations.Keep(base, consumedExactIndexSlot{}, func() any {
		return &consumedExactHolder{states: make(map[string]*consumedExactState, 2)}
	})
	if !kept {
		return linearFallback()
	}

	holder := rawHolder.(*consumedExactHolder)
	declSrc := integrations.DeclaresSources(db)

	holder.mu.Lock()
	if !holder.hooked {
		holder.hooked = true
		holder.mu.Unlock()
		integrations.WhenRestaged(base, consumedExactIndexSlot{}, func() { holder.clear() })
		holder.mu.Lock()
	}
	if holder.declSrc != declSrc {
		clear(holder.states)
		holder.declSrc = declSrc
	}
	st := holder.states[noiseKey]
	if st == nil {
		if len(holder.states) >= maxConsumedNoiseStates {
			clear(holder.states)
		}
		st = &consumedExactState{}
		holder.states[noiseKey] = st
	}
	curFrom := st.indexedLen
	curGen := st.viewGen
	holder.mu.Unlock()

	// Prefer incremental ConsumedInCallViewSince (O(delta) allocations instead
	// of copying the whole slice on every call). Check emptiness before hashing
	// so calls with zero consumed mocks return in O(1) with zero work.
	if viewGen, total, delta, oneView, supported := integrations.ConsumedInCallViewSince(db, curFrom); supported {
		if !oneView || total == 0 {
			return false
		}
		cq, cqOK := canonicalQueryStringForFP(input.url.RawQuery, n.url)
		if !cqOK {
			return linearFallback()
		}
		liveFP, fpOK := exactRequestFingerprintBytesWithNoise(input.method, input.url.Path, cq, input.header.Get("Content-Type"), input.body, n)
		if !fpOK {
			return linearFallback()
		}
		routeKey := input.method + "\x00" + maskedExactPath(input.url.Path, n.url)
		if curGen != 0 && curGen != viewGen {
			viewGen, total, delta, oneView, supported = integrations.ConsumedInCallViewSince(db, 0)
			if !supported {
				return linearFallback()
			}
			if !oneView || total == 0 {
				return false
			}
			curFrom = 0
		}
		holder.mu.Lock()
		st = holder.states[noiseKey]
		if st == nil {
			st = &consumedExactState{}
			holder.states[noiseKey] = st
		}
		switch {
		case st.viewGen == viewGen && st.indexedLen >= total:
			// Already up to date through total.
		case st.viewGen == viewGen && curFrom <= st.indexedLen && curFrom+len(delta) >= st.indexedLen:
			startIdx := st.indexedLen - curFrom
			for _, cm := range delta[startIdx:] {
				st.addMock(cm, n, declSrc)
			}
			st.indexedLen = curFrom + len(delta)
		case curFrom == 0:
			st.reset(viewGen)
			for _, cm := range delta {
				st.addMock(cm, n, declSrc)
			}
			st.indexedLen = len(delta)
		default:
			holder.mu.Unlock()
			viewGen, total, delta, oneView, supported = integrations.ConsumedInCallViewSince(db, 0)
			if !supported {
				return linearFallback()
			}
			if !oneView || total == 0 {
				return false
			}
			holder.mu.Lock()
			st = holder.states[noiseKey]
			if st == nil {
				st = &consumedExactState{}
				holder.states[noiseKey] = st
			}
			if st.viewGen != viewGen || st.indexedLen < total {
				st.reset(viewGen)
				for _, cm := range delta {
					st.addMock(cm, n, declSrc)
				}
				st.indexedLen = len(delta)
			}
		}
		fpHits := copyMockSlice(st.byFP[liveFP])
		fbRoute := copyMockSlice(st.fallbackByRoute[routeKey])
		fbWild := copyMockSlice(st.fallbackWild[input.method])
		holder.mu.Unlock()

		return verifyConsumedCandidates(ctx, input, live, sieve, n, extraFilter, fpHits, fbRoute, fbWild)
	}

	// Fallback for stores that implement ExactConsumedReader without
	// ExactConsumedSinceReader: read ConsumedInCallView and index only the
	// appended suffix whenever the prefix matches.
	consumed, oneView := integrations.ConsumedInCallView(db)
	if !oneView || len(consumed) == 0 {
		return false
	}
	cq, cqOK := canonicalQueryStringForFP(input.url.RawQuery, n.url)
	if !cqOK {
		return linearFallback()
	}
	liveFP, fpOK := exactRequestFingerprintBytesWithNoise(input.method, input.url.Path, cq, input.header.Get("Content-Type"), input.body, n)
	if !fpOK {
		return linearFallback()
	}
	routeKey := input.method + "\x00" + maskedExactPath(input.url.Path, n.url)
	holder.mu.Lock()
	st = holder.states[noiseKey]
	if st == nil {
		st = &consumedExactState{}
		holder.states[noiseKey] = st
	}
	needReset := len(consumed) < st.indexedLen
	if !needReset && st.indexedLen > 0 {
		if consumed[0] != st.firstPtr || consumed[st.indexedLen-1] != st.lastPtr {
			needReset = true
		}
	}
	if needReset {
		st.reset(0)
	}
	if len(consumed) > st.indexedLen {
		for _, cm := range consumed[st.indexedLen:] {
			st.addMock(cm, n, declSrc)
		}
		st.indexedLen = len(consumed)
		st.firstPtr = consumed[0]
		st.lastPtr = consumed[len(consumed)-1]
	}
	fpHits := copyMockSlice(st.byFP[liveFP])
	fbRoute := copyMockSlice(st.fallbackByRoute[routeKey])
	fbWild := copyMockSlice(st.fallbackWild[input.method])
	holder.mu.Unlock()

	return verifyConsumedCandidates(ctx, input, live, sieve, n, extraFilter, fpHits, fbRoute, fbWild)
}

// recordedBodyNoisePrint computes a noise-normalized body print for m under
// keploy.yml's user body noise n.body, returning (0, false) for recordings
// that must stay in rest (undecoded, learned ReqBodyNoise, body clocks,
// obfuscated noise, form/multipart).
func recordedBodyNoisePrint(m *models.Mock, n strictNoise) (uint64, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return 0, false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || len(m.Spec.ReqBodyNoise) > 0 || bodyClock(m.Spec.Clocks) || len(m.Noise) > 0 {
		return 0, false
	}
	if mt := mediaTypeKey(headerValue(r.Header, "Content-Type")); mt == "application/x-www-form-urlencoded" || isMultipartMediaType(mt) {
		return 0, false
	}
	return streamBodyPrintWithNoiseLookup(recordedBody(r), n.body)
}

// queryBucket indexes a large empty-body route bucket (>16 recordings) by
// canonical query string under urlNoise so GET/HEAD requests with distinct or
// dynamic query parameters narrow in O(1) without scanning the whole bucket.
type queryBucket struct {
	byQuery map[string][]int
	rest    []int
}

func buildQueryBucket(entries []*models.Mock, exact []int, urlNoise []*regexp.Regexp) *queryBucket {
	qb := &queryBucket{byQuery: make(map[string][]int, len(exact))}
	for _, p := range exact {
		m := entries[p]
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		r := m.Spec.HTTPReq
		if r.BodyUndecoded || len(r.Body) > 0 || len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Clocks) > 0 {
			qb.rest = append(qb.rest, p)
			continue
		}
		_, vals := recordedStrictURL(m)
		cq, ok := canonicalQueryValuesForFP(vals, urlNoise)
		if !ok {
			qb.rest = append(qb.rest, p)
			continue
		}
		qb.byQuery[cq] = append(qb.byQuery[cq], p)
	}
	return qb
}

func (qb *queryBucket) of(cq string) []int {
	same := qb.byQuery[cq]
	if len(qb.rest) == 0 {
		return same
	}
	if len(same) == 0 {
		return qb.rest
	}
	out := make([]int, 0, len(same)+len(qb.rest))
	out = append(out, same...)
	out = append(out, qb.rest...)
	slices.Sort(out)
	return out
}

func copyMockSlice(s []*models.Mock) []*models.Mock {
	if len(s) == 0 {
		return nil
	}
	out := make([]*models.Mock, len(s))
	copy(out, s)
	return out
}

func verifyConsumedCandidates(
	ctx context.Context,
	input *req,
	live destination,
	sieve strictSieve,
	n strictNoise,
	extraFilter func(*models.Mock) bool,
	groups ...[]*models.Mock,
) bool {
	for _, g := range groups {
		for _, cm := range g {
			if cm == nil || cm.Spec.HTTPReq == nil || hasVariables(cm) {
				continue
			}
			if extraFilter != nil && !extraFilter(cm) {
				continue
			}
			if string(cm.Spec.HTTPReq.Method) != input.method || !sieve.mayBe(cm) {
				continue
			}
			if strictFitsMock(ctx, input, live, cm, n) {
				return true
			}
		}
	}
	return false
}
