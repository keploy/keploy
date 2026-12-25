package http

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// dynamicMaskedBucket indexes a route bucket's recordings by a 64-bit
// fingerprint that masks user noise AND recognized dynamic scalars (UUIDs,
// ULIDs, ObjectIDs, KSUIDs, JWTs, timestamps, prefixed structured IDs,
// opaque/credential tokens in hinted fields) while preserving every static
// field (including multi-KiB prose/text fields) verbatim.
//
// When a large homogeneous route bucket (>16 recordings) encounters an unclear
// or non-matching leading candidate, querying dynamicMaskedBucket jumps in O(1)
// directly to any later recording whose static fields match the live request
// (differing only in recognized dynamic values) without scanning the bucket.
type dynamicMaskedBucket struct {
	byFP     map[uint64][]int
	fallback []int

	cursorMu    sync.Mutex
	cursorStamp uint64
	fpCursors   map[uint64]int
}

func (b *dynamicMaskedBucket) getCursor(stamp uint64, fp uint64) int {
	if b == nil || stamp == 0 {
		return 0
	}
	b.cursorMu.Lock()
	defer b.cursorMu.Unlock()
	if b.cursorStamp != stamp {
		return 0
	}
	return b.fpCursors[fp]
}

func (b *dynamicMaskedBucket) advanceCursor(stamp uint64, fp uint64, next int) {
	if b == nil || stamp == 0 || next <= 0 {
		return
	}
	b.cursorMu.Lock()
	defer b.cursorMu.Unlock()
	if b.cursorStamp != stamp {
		b.cursorStamp = stamp
		b.fpCursors = make(map[uint64]int, 4)
	} else if b.fpCursors == nil {
		b.fpCursors = make(map[uint64]int, 4)
	}
	if next > b.fpCursors[fp] {
		b.fpCursors[fp] = next
	}
}

// buildDynamicMaskedBucket builds a dynamicMaskedBucket over entries[pos[i]]
// (when pos != nil) storing the index i into pos, OR directly over entries[i]
// (when pos == nil) storing index i into entries.
func buildDynamicMaskedBucket(entries []*models.Mock, pos []int, n strictNoise) *dynamicMaskedBucket {
	count := len(entries)
	if pos != nil {
		count = len(pos)
	}
	b := &dynamicMaskedBucket{
		byFP: make(map[uint64][]int, count),
	}
	for i := 0; i < count; i++ {
		var m *models.Mock
		if pos != nil {
			m = entries[pos[i]]
		} else {
			m = entries[i]
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if fp, ok := dynamicMaskedRecordedFingerprint(m, n); ok {
			b.byFP[fp] = append(b.byFP[fp], i)
		} else {
			b.fallback = append(b.fallback, i)
		}
	}
	return b
}

func dynamicMaskedNoiseKey(n strictNoise) (string, bool) {
	bKey, ok := bodyNoiseCacheKey(n)
	if !ok {
		return "", false
	}
	return urlNoiseKey(n.url) + "\x00" + bKey, true
}

func dynamicMaskedLiveFingerprint(input *req, n strictNoise) (uint64, bool) {
	if input == nil || input.url == nil {
		return 0, false
	}
	mt := mediaTypeKey(input.header.Get("Content-Type"))
	if isMultipartMediaType(mt) {
		return 0, false
	}
	qh, qOK := dynamicMaskedQueryHash(input.url.RawQuery, n)
	if !qOK {
		return 0, false
	}
	bh, bOK := dynamicMaskedBodyHash(mt, input.body, n)
	if !bOK {
		return 0, false
	}
	return combineDynamicMaskedFP(qh, bh), true
}

func dynamicMaskedRecordedFingerprint(m *models.Mock, n strictNoise) (uint64, bool) {
	if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
		return 0, false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || len(m.Spec.ReqBodyNoise) > 0 || bodyClock(m.Spec.Clocks) || mockMadeWithPIIMasking(m) {
		return 0, false
	}
	mt := mediaTypeKey(headerValue(r.Header, "Content-Type"))
	if isMultipartMediaType(mt) {
		return 0, false
	}
	if len(m.Noise) > 0 {
		// Response-only m.Noise does not redact request body; fail closed
		// into fallback only if m.Noise redacts any request body/URL value.
		k := strictKnown{values: util.NewNoiseChecker(m.Noise)}
		if k.redacted(r.Body) || k.redacted(r.URL) {
			return 0, false
		}
	}
	_, recQuery := recordedStrictURL(m)
	qh, qOK := dynamicMaskedQueryValuesHash(recQuery, n)
	if !qOK {
		return 0, false
	}
	bh, bOK := dynamicMaskedBodyHash(mt, recordedBody(r), n)
	if !bOK {
		return 0, false
	}
	return combineDynamicMaskedFP(qh, bh), true
}

func combineDynamicMaskedFP(qh, bh uint64) uint64 {
	return mix64(qh ^ mix64(bh^0x9e3779b97f4a7c15))
}

func dynMaskFNVByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	return h * fnvPrime64
}

func dynMaskFNVString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func dynMaskFNVBytes(b []byte) uint64 {
	h := fnvOffset64
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}

func dynamicMaskedQueryHash(rawQuery string, n strictNoise) (uint64, bool) {
	if rawQuery == "" {
		return mix64(0x11), true
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, false
	}
	return dynamicMaskedQueryValuesHash(vals, n)
}

func dynamicMaskedQueryValuesHash(vals url.Values, n strictNoise) (uint64, bool) {
	if len(vals) == 0 {
		return mix64(0x11), true
	}
	if _, presigned := parsePresignedSigV4(vals); presigned {
		return 0, false
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		if len(n.url) > 0 && maskURLNoise(k+"=x", n.url) != k+"=x" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return mix64(0x11), true
	}
	sort.Strings(keys)
	h := fnvOffset64
	for _, k := range keys {
		h = dynMaskFNVString(h, k)
		h = dynMaskFNVByte(h, '=')
		vs := vals[k]
		if len(vs) == 1 {
			mv, _ := maskDynamicScalar("query."+k, vs[0], false)
			h = dynMaskFNVString(h, mv)
		} else {
			masked := make([]string, len(vs))
			for i, v := range vs {
				masked[i], _ = maskDynamicScalar("query."+k, v, false)
			}
			sort.Strings(masked)
			for i, mv := range masked {
				if i > 0 {
					h = dynMaskFNVByte(h, 0x1f)
				}
				h = dynMaskFNVString(h, mv)
			}
		}
		h = dynMaskFNVByte(h, '&')
	}
	return mix64(h ^ uint64('Q')), true
}

func dynamicMaskedBodyHash(mt string, body []byte, n strictNoise) (uint64, bool) {
	if len(body) == 0 {
		return mix64(0x22), true
	}
	if mt == "application/x-www-form-urlencoded" {
		return dynamicMaskedFormHash(body, n)
	}
	return streamDynamicMaskedBodyPrint(body, n.body)
}

func dynamicMaskedFormHash(body []byte, n strictNoise) (uint64, bool) {
	vals, err := url.ParseQuery(string(body))
	if err != nil {
		return 0, false
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		if !n.body.Empty() && n.body.Covers(k, "", false) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := fnvOffset64
	for _, k := range keys {
		h = dynMaskFNVString(h, k)
		h = dynMaskFNVByte(h, '=')
		hasPat := false
		if !n.body.Empty() {
			if _, pats, matched := n.body.Entry(k); matched && len(pats) > 0 {
				hasPat = true
			}
		}
		vs := vals[k]
		if len(vs) == 1 {
			v := vs[0]
			if hasPat {
				v = "\x00N"
			} else {
				v, _ = maskDynamicScalar("body."+k, v, false)
			}
			h = dynMaskFNVString(h, v)
		} else {
			masked := make([]string, len(vs))
			for i, v := range vs {
				if hasPat {
					masked[i] = "\x00N"
				} else {
					masked[i], _ = maskDynamicScalar("body."+k, v, false)
				}
			}
			sort.Strings(masked)
			for i, mv := range masked {
				if i > 0 {
					h = dynMaskFNVByte(h, 0x1f)
				}
				h = dynMaskFNVString(h, mv)
			}
		}
		h = dynMaskFNVByte(h, '&')
	}
	return mix64(h ^ uint64('F')), true
}

const (
	dynMaskNoiseSentinel  uint64 = 0x51a7b3c9d2e4f601
	dynMaskScalarSentinel uint64 = 0x62b8c4dae3f50712
)

// streamDynamicMaskedBodyPrint hashes a JSON body in a single streaming pass,
// masking user body noise (nl) and recognized dynamic scalar values while
// keeping static fields (including multi-KiB text values) verbatim and
// zero-copy. Non-JSON bodies fall back to hashing raw bytes (or dynamic-masked
// scalar if short).
func streamDynamicMaskedBodyPrint(body []byte, nl matcher.NoiseLookup) (uint64, bool) {
	if len(body) == 0 {
		return mix64(0x22), true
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
	root, st := streamHashDynMaskValue(dec, body, 0, nl, stackBuf[:0])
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
		h, ok := hashDynMaskJSONValue(v, "", nl)
		if !ok {
			return 0, false
		}
		return mix64(h ^ uint64('J')), true
	default:
		return rawBodyPrint(body), true
	}
}

func streamHashDynMaskValue(dec *jsontext.Decoder, body []byte, depth int, nl matcher.NoiseLookup, riskBuf []byte) (uint64, streamPrintStatus) {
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
				kh = dynMaskFNVBytes(kb)
				riskBuf = append(riskBuf, kb...)
			} else {
				kh = dynMaskFNVString(fnvOffset64, ks)
				riskBuf = append(riskBuf, ks...)
			}
			if seenCount < bodyPrintSmallObjKeys {
				for i := 0; i < seenCount; i++ {
					if seenSmall[i] == kh {
						return 0, spFallbackDup
					}
				}
				seenSmall[seenCount] = kh
				seenCount++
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
			childPath := string(riskBuf)
			var noisy, hasPat bool
			if !nl.Empty() {
				_, pats, matched := nl.Entry(childPath)
				noisy = matched && len(pats) == 0
				hasPat = matched && len(pats) > 0
			}
			if noisy {
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				riskBuf = riskBuf[:prevLen]
				continue
			}
			var vh uint64
			if hasPat && !isJSONContainerKind(dec.PeekKind()) {
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				vh = dynMaskNoiseSentinel
			} else {
				var vst streamPrintStatus
				vh, vst = streamHashDynMaskValue(dec, body, depth+1, nl, riskBuf)
				if vst != spOK {
					return 0, vst
				}
			}
			riskBuf = riskBuf[:prevLen]
			eh := mix64(kh ^ mix64(vh+0x9e3779b97f4a7c15))
			sumAdd += eh
			sumXor ^= eh
			count++
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return mix64(sumAdd ^ mix64(sumXor) ^ (uint64(count) << 32) ^ uint64('O')), spOK

	case '[':
		if depth+1 > bodyPrintMaxDepth {
			return 0, spInvalidJSON
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		h := uint64('A')
		n := 0
		allSmallInts := true
		var intVals [7]int64
		for dec.PeekKind() != ']' {
			var vh uint64
			pathStr := string(riskBuf)
			var elemNoisy, elemHasPat bool
			if !nl.Empty() {
				_, pats, matched := nl.Entry(pathStr)
				elemNoisy = matched && len(pats) == 0
				elemHasPat = matched && len(pats) > 0
			}
			if elemNoisy {
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				vh = dynMaskNoiseSentinel
				allSmallInts = false
			} else if elemHasPat && !isJSONContainerKind(dec.PeekKind()) {
				if err := dec.SkipValue(); err != nil {
					return 0, spInvalidJSON
				}
				vh = dynMaskNoiseSentinel
				allSmallInts = false
			} else {
				if allSmallInts && n < 7 && dec.PeekKind() == '0' {
					raw, err := dec.ReadValue()
					if err != nil {
						return 0, spInvalidJSON
					}
					if iv, okInt := parseSmallIntBytes(raw); okInt {
						intVals[n] = iv
					} else {
						allSmallInts = false
					}
					vh = hashDynMaskNumberBytes(pathStr, raw)
				} else {
					allSmallInts = false
					var vst streamPrintStatus
					vh, vst = streamHashDynMaskValue(dec, body, depth+1, nl, riskBuf)
					if vst != spOK {
						return 0, vst
					}
				}
			}
			h = mix64(h ^ vh ^ uint64(n+1))
			n++
		}
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		if allSmallInts && looksLikeJavaDateIntArray(intVals[:n]) {
			return dynMaskScalarSentinel, spOK
		}
		return mix64(h ^ uint64(n)), spOK

	case '"':
		sb, ss, isB, ok := readJSONStringZeroCopy(dec, body)
		if !ok {
			return 0, spInvalidJSON
		}
		if isB {
			return hashDynMaskStringBytes(string(riskBuf), sb), spOK
		}
		return hashDynMaskString(string(riskBuf), ss), spOK

	case '0':
		raw, err := dec.ReadValue()
		if err != nil {
			return 0, spInvalidJSON
		}
		return hashDynMaskNumberBytes(string(riskBuf), raw), spOK

	case 't':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return mix64(0x11), spOK

	case 'f':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return mix64(0x22), spOK

	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return 0, spInvalidJSON
		}
		return mix64(0x33), spOK

	default:
		return 0, spInvalidJSON
	}
}

func hashDynMaskJSONValue(v interface{}, path string, nl matcher.NoiseLookup) (uint64, bool) {
	switch x := v.(type) {
	case map[string]interface{}:
		var sumAdd, sumXor uint64
		count := 0
		for k, val := range x {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			var noisy, hasPat bool
			if !nl.Empty() {
				_, pats, matched := nl.Entry(childPath)
				noisy = matched && len(pats) == 0
				hasPat = matched && len(pats) > 0
			}
			if noisy {
				continue
			}
			var vh uint64
			if hasPat && !isGoJSONContainer(val) {
				vh = dynMaskNoiseSentinel
			} else {
				var ok bool
				vh, ok = hashDynMaskJSONValue(val, childPath, nl)
				if !ok {
					return 0, false
				}
			}
			eh := mix64(dynMaskFNVString(fnvOffset64, k) ^ mix64(vh+0x9e3779b97f4a7c15))
			sumAdd += eh
			sumXor ^= eh
			count++
		}
		return mix64(sumAdd ^ mix64(sumXor) ^ (uint64(count) << 32) ^ uint64('O')), true
	case []interface{}:
		if _, ok := dynamicval.FormatDateArray(x); ok {
			return dynMaskScalarSentinel, true
		}
		h := uint64('A')
		for i, val := range x {
			var vh uint64
			var elemNoisy, elemHasPat bool
			if !nl.Empty() {
				_, pats, matched := nl.Entry(path)
				elemNoisy = matched && len(pats) == 0
				elemHasPat = matched && len(pats) > 0
			}
			if elemNoisy {
				vh = dynMaskNoiseSentinel
			} else if elemHasPat && !isGoJSONContainer(val) {
				vh = dynMaskNoiseSentinel
			} else {
				var ok bool
				vh, ok = hashDynMaskJSONValue(val, path, nl)
				if !ok {
					return 0, false
				}
			}
			h = mix64(h ^ vh ^ uint64(i+1))
		}
		return mix64(h ^ uint64(len(x))), true
	case string:
		return hashDynMaskString(path, x), true
	case json.Number:
		return hashDynMaskNumberBytes(path, []byte(x.String())), true
	case bool:
		if x {
			return mix64(0x11), true
		}
		return mix64(0x22), true
	case nil:
		return mix64(0x33), true
	default:
		return 0, false
	}
}

func hashDynMaskStringBytes(fieldPath string, b []byte) uint64 {
	// Fast O(1) guard: values larger than dynamicval.MaxJWTLen (16 KiB) can
	// never be recognized dynamic scalars; hash their bytes verbatim zero-copy.
	if len(b) == 0 || len(b) > dynamicval.MaxJWTLen {
		return mix64(dynMaskFNVBytes(b) ^ uint64('S'))
	}
	if !maybeDynamicScalarBytes(fieldPath, b) {
		return mix64(dynMaskFNVBytes(b) ^ uint64('S'))
	}
	masked, changed := maskDynamicScalar(fieldPath, string(b), false)
	if !changed {
		return mix64(dynMaskFNVBytes(b) ^ uint64('S'))
	}
	if masked == "\x00D" {
		return dynMaskScalarSentinel
	}
	return mix64(dynMaskFNVString(fnvOffset64, masked) ^ uint64('D'))
}

func hashDynMaskString(fieldPath, s string) uint64 {
	if len(s) == 0 || len(s) > dynamicval.MaxJWTLen {
		return mix64(dynMaskFNVString(fnvOffset64, s) ^ uint64('S'))
	}
	masked, changed := maskDynamicScalar(fieldPath, s, false)
	if !changed {
		return mix64(dynMaskFNVString(fnvOffset64, s) ^ uint64('S'))
	}
	if masked == "\x00D" {
		return dynMaskScalarSentinel
	}
	return mix64(dynMaskFNVString(fnvOffset64, masked) ^ uint64('D'))
}

func isGoJSONContainer(v interface{}) bool {
	switch v.(type) {
	case map[string]interface{}, []interface{}:
		return true
	default:
		return false
	}
}

func hashDynMaskNumberBytes(fieldPath string, raw []byte) uint64 {
	if len(raw) >= 10 && len(raw) <= 32 {
		if _, changed := maskDynamicScalar(fieldPath, string(raw), true); changed {
			return dynMaskScalarSentinel
		}
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err == nil {
		if f == 0 {
			f = 0
		}
		return fnv64aNumber(math.Float64bits(f))
	}
	return mix64(dynMaskFNVBytes(raw) ^ uint64('N'))
}

// maybeDynamicScalarBytes is a zero-allocation prefilter for JSON strings.
// It avoids converting static prose/words/short strings to Go strings.
func maybeDynamicScalarBytes(fieldPath string, b []byte) bool {
	n := len(b)
	if n < 8 || n > dynamicval.MaxJWTLen {
		return false
	}
	if isDigestFieldPath(fieldPath) {
		return false
	}
	// Quick check for obvious static sentences/prose containing spaces (except
	// HTTP/RFC1123/naive timestamps which are <= 64 bytes).
	if n > 64 {
		// Only JWTs, presigned URLs, or long opaque/base64 tokens in hinted
		// fields can exceed 64 bytes.
		if bytes.HasPrefix(b, []byte("eyJ")) || bytes.HasPrefix(b, []byte("http://")) || bytes.HasPrefix(b, []byte("https://")) {
			return true
		}
		return dynamicval.IsOpaqueTokenFieldName(fieldPath) || dynamicval.IsCredentialFieldName(fieldPath)
	}
	return true
}

func isDigestFieldPath(fieldPath string) bool {
	if fieldPath == "" {
		return false
	}
	leaf := fieldPath
	if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	low := strings.ToLower(leaf)
	return strings.Contains(low, "md5") ||
		strings.Contains(low, "sha1") ||
		strings.Contains(low, "sha256") ||
		strings.Contains(low, "sha512") ||
		strings.Contains(low, "digest") ||
		strings.Contains(low, "checksum") ||
		strings.Contains(low, "iban") ||
		low == "etag" || low == "hash"
}

// maskDynamicScalar normalizes recognized dynamic scalars (UUID, UUIDNoDash,
// ULID, ObjectID, KSUID, JWT, timestamps/dates/epochs, prefixed structured
// IDs, presigned URLs, and hinted opaque/credential/hex/snowflake tokens) to
// canonical placeholders while leaving static values verbatim.
func maskDynamicScalar(fieldPath, val string, isNumber bool) (string, bool) {
	n := len(val)
	if n == 0 || n > dynamicval.MaxJWTLen {
		return val, false
	}
	if isDigestFieldPath(fieldPath) {
		return val, false
	}
	if isNumber {
		if looksLikeEpochNumber(val) {
			return "\x00D", true
		}
		if dynamicval.IsOpaqueTokenFieldName(fieldPath) && dynamicval.IsSnowflake(val) {
			return "\x00D", true
		}
		return val, false
	}
	// Bare structured dynamic IDs.
	switch n {
	case 36:
		if val[8] == '-' && (dynamicval.IsUUID(val) || isUUIDv1467Syntax(val)) {
			return "\x00D", true
		}
	case 32:
		if dynamicval.IsUUIDNoDash(val) {
			return "\x00D", true
		}
	case 27:
		if dynamicval.IsKSUID(val) {
			return "\x00D", true
		}
	case 26:
		if dynamicval.IsULID(val) {
			return "\x00D", true
		}
	case 24:
		if dynamicval.IsObjectID(val) {
			return "\x00D", true
		}
	}
	// JWTs.
	if n >= 32 && strings.HasPrefix(val, "eyJ") && dynamicval.IsJWT(val) {
		return "\x00D", true
	}
	// Braced UUID/structured ID: "{<id>}".
	if n >= 26 && n <= 40 && val[0] == '{' && val[n-1] == '}' {
		inner := val[1 : n-1]
		if isBareDynamicStructuredID(inner) {
			return "{\x00D}", true
		}
	}
	// Prefixed structured ID: "<prefix><delim><uuid|ulid|objectid|ksuid>".
	if n > 24 && n <= 96 {
		if sep := strings.LastIndexAny(val, "_-:/"); sep >= 0 && sep+24 <= n {
			suffix := val[sep+1:]
			if isBareDynamicStructuredID(suffix) {
				return val[:sep+1] + "\x00D", true
			}
			// UUIDs contain '-', so also check suffixes of length 36 preceded
			// by a delimiter when the last '-' was inside the UUID itself.
			if n > 36 {
				dPos := n - 37
				c := val[dPos]
				if (c == '_' || c == '-' || c == ':' || c == '/' || c == '.') && dynamicval.IsUUID(val[dPos+1:]) {
					return val[:dPos+1] + "\x00D", true
				}
			}
		}
	}
	// Timestamps / dates / epoch strings.
	if n >= 8 && n <= 64 && looksLikeDynamicTimestampString(val) {
		return "\x00D", true
	}
	// Presigned URLs (keep scheme+host+path verbatim, mask signing query).
	if (strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://")) &&
		(strings.Contains(val, "X-Amz-Signature=") || strings.Contains(val, "X-Goog-Signature=") || strings.Contains(val, "Signature=") || strings.Contains(val, "&sig=") || strings.Contains(val, "?sig=")) {
		if q := strings.IndexByte(val, '?'); q > 0 {
			return val[:q+1] + "\x00D", true
		}
	}
	// Hinted opaque / credential token fields.
	if dynamicval.IsOpaqueTokenFieldName(fieldPath) || dynamicval.IsCredentialFieldName(fieldPath) {
		if dynamicval.IsHexID(val) || dynamicval.IsBase64Token(val) || dynamicval.IsHighEntropyOpaqueToken(val) || dynamicval.IsSnowflake(val) {
			return "\x00D", true
		}
	}
	return val, false
}

func isBareDynamicStructuredID(s string) bool {
	switch len(s) {
	case 36:
		return s[8] == '-' && (dynamicval.IsUUID(s) || isUUIDv1467Syntax(s))
	case 32:
		return dynamicval.IsUUIDNoDash(s)
	case 27:
		return dynamicval.IsKSUID(s)
	case 26:
		return dynamicval.IsULID(s)
	case 24:
		return dynamicval.IsObjectID(s)
	default:
		return false
	}
}

// isUUIDv1467Syntax reports whether s is a 36-char RFC 4122/9562 UUID of
// dynamic version (1, 4, 6, or 7) and RFC variant (8, 9, a, b), without the
// entropy floor so synthetic test fixtures (e.g. 11111111-1111-4111-8111-...)
// still index cleanly while v3/v5/nil UUIDs remain verbatim.
func isUUIDv1467Syntax(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	ver := s[14]
	if ver != '1' && ver != '4' && ver != '6' && ver != '7' {
		return false
	}
	v := s[19]
	if v != '8' && v != '9' && v != 'a' && v != 'b' && v != 'A' && v != 'B' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func looksLikeEpochNumber(s string) bool {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	intPart := s
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		intPart = s[:dot]
		frac := s[dot+1:]
		if len(frac) == 0 || len(frac) > 9 {
			return false
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return false
			}
		}
	}
	n := len(intPart)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return false
	}
	for i := 0; i < n; i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return false
		}
	}
	// Require 10-digit prefix to be in [1000000000, 4102444800] (2001..2100).
	return intPart[:10] >= "1000000000" && intPart[:10] <= "4102444800"
}

func looksLikeDynamicTimestampString(s string) bool {
	n := len(s)
	if n < 8 || n > 64 {
		return false
	}
	c0 := s[0]
	if c0 >= '0' && c0 <= '9' {
		if looksLikeEpochNumber(s) {
			return true
		}
		// ISO-8601 / RFC3339 / YYYY-MM-DD / YYYY/MM/DD.
		if n >= 10 && (s[4] == '-' || s[4] == '/') && s[7] == s[4] &&
			isASCIIDigit(s[1]) && isASCIIDigit(s[2]) && isASCIIDigit(s[3]) &&
			isASCIIDigit(s[5]) && isASCIIDigit(s[6]) && isASCIIDigit(s[8]) && isASCIIDigit(s[9]) {
			if n == 10 {
				return true
			}
			if s[10] == 'T' || s[10] == 't' || s[10] == ' ' {
				return true
			}
		}
		// Compact ISO8601 basic: YYYYMMDDTHHMMSSZ (16 chars, e.g. X-Amz-Date).
		if n == 16 && s[8] == 'T' && s[15] == 'Z' {
			allDigits := true
			for i := 0; i < 15; i++ {
				if i == 8 {
					continue
				}
				if !isASCIIDigit(s[i]) {
					allDigits = false
					break
				}
			}
			if allDigits {
				return true
			}
		}
		return false
	}
	// RFC1123 / RFC1123Z / RFC850 / ANSIC weekday prefixes.
	if n >= 20 && (c0 == 'M' || c0 == 'T' || c0 == 'W' || c0 == 'F' || c0 == 'S') {
		if _, err := time.Parse(time.RFC1123, s); err == nil {
			return true
		}
		if _, err := time.Parse(time.RFC1123Z, s); err == nil {
			return true
		}
		if _, err := time.Parse(time.ANSIC, s); err == nil {
			return true
		}
	}
	return false
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func parseSmallIntBytes(raw []byte) (int64, bool) {
	if len(raw) == 0 || len(raw) > 12 {
		return 0, false
	}
	var v int64
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
		v = v*10 + int64(raw[i]-'0')
	}
	return v, true
}

func looksLikeJavaDateIntArray(vals []int64) bool {
	n := len(vals)
	if n != 3 && (n < 5 || n > 7) {
		return false
	}
	yr, mo, dy := vals[0], vals[1], vals[2]
	if yr < 1970 || yr > 2100 || mo < 1 || mo > 12 || dy < 1 || dy > 31 {
		return false
	}
	if n >= 5 {
		if vals[3] < 0 || vals[3] > 23 || vals[4] < 0 || vals[4] > 59 {
			return false
		}
	}
	if n >= 6 && (vals[5] < 0 || vals[5] > 59) {
		return false
	}
	if n == 7 && (vals[6] < 0 || vals[6] > 999999999) {
		return false
	}
	return true
}
