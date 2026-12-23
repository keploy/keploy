package http

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// fnv64a is a stack-allocated FNV-1a 64-bit hash identical to hash/fnv.New64a
// without heap-allocating a hash.Hash64 interface value.
type fnv64a uint64

func newFNV64a() fnv64a { return fnv64a(fnvOffset64) }

func (h *fnv64a) writeByte(b byte) {
	x := uint64(*h)
	x ^= uint64(b)
	x *= fnvPrime64
	*h = fnv64a(x)
}

func (h *fnv64a) writeBytes(p []byte) {
	x := uint64(*h)
	for _, b := range p {
		x ^= uint64(b)
		x *= fnvPrime64
	}
	*h = fnv64a(x)
}

func (h *fnv64a) writeString(s string) {
	x := uint64(*h)
	for i := 0; i < len(s); i++ {
		x ^= uint64(s[i])
		x *= fnvPrime64
	}
	*h = fnv64a(x)
}

func (h *fnv64a) tag(t byte, n int) {
	var buf [1 + binary.MaxVarintLen64]byte
	buf[0] = t
	k := 1 + binary.PutUvarint(buf[1:], uint64(n))
	h.writeBytes(buf[:k])
}

// bodyNoiseMask describes the canonical set of learned JSON body noise paths
// (from MockSpec.ReqBodyNoise) used to bucket recordings with ReqBodyNoise
// without scanning every recording on the path.
//
// Invariant: two JSON bodies that strictDiff (jsonDiffs) holds equal under
// this mock's ReqBodyNoise (with no keploy.yml userBodyNoise, no body clocks,
// no redacted values, and no env rewrites) ALWAYS produce the exact same
// masked print. Masked scalars hash their JSON kind (matching jsonDiffs's
// strict type check); masked containers still walk keys and elements so
// presence, key sets, array lengths, and leaf types remain checked.
type bodyNoiseMask struct {
	sig          string
	sigHash      uint64
	paths        []string
	exactSet     map[string]struct{}
	topLevelOnly bool
	topKeys      map[string]struct{}
}

// covers reports whether exact (learn dialect, e.g. "body.items[0].id") or
// legacy (request-matcher dialect, e.g. "body.items[].id") is excused by m,
// matching strictKnown.learnedNoiseAt exactly.
func (m *bodyNoiseMask) covers(exact, legacy string) bool {
	if m == nil {
		return false
	}
	if _, ok := m.exactSet[exact]; ok {
		return true
	}
	if legacy != "" && legacy != exact {
		if _, ok := m.exactSet[legacy]; ok {
			return true
		}
	}
	for _, p := range m.paths {
		if strings.HasPrefix(exact, p+".") || strings.HasPrefix(exact, p+"[") {
			return true
		}
	}
	return false
}

const bodyNoiseMaskCacheCap = 256

var bodyNoiseMaskCache struct {
	mu sync.RWMutex
	m  map[string]*bodyNoiseMask
}

// extractBodyNoiseMask extracts the canonical body-noise mask from
// reqBodyNoise. Returns:
//   - (nil, true) when reqBodyNoise contains no "body*" keys (e.g. only
//     header.* or url.query.* noise), meaning the body compares plainly.
//   - (mask, true) when every "body*" key is a valid child path ("body.*" or
//     "body[*") and can be safely masked during JSON printing.
//   - (nil, false) when any key is whole-body "body" or malformed ("body..."
//     not followed by '.' or '['), so the recording must stay unbucketed.
func extractBodyNoiseMask(reqBodyNoise map[string][]string) (*bodyNoiseMask, bool) {
	if len(reqBodyNoise) == 0 {
		return nil, true
	}
	var stackPaths [24]string
	paths := stackPaths[:0]
	for k := range reqBodyNoise {
		if !strings.HasPrefix(k, "body") {
			continue
		}
		if len(k) == 4 {
			// Whole-body noise ("body") cannot be safely narrowed.
			return nil, false
		}
		if k[4] != '.' && k[4] != '[' {
			return nil, false
		}
		paths = append(paths, k)
	}
	if len(paths) == 0 {
		return nil, true
	}
	if len(paths) > 1 {
		sort.Strings(paths)
	}
	// Build canonical signature using NUL separator (JSON keys in paths rarely
	// contain NUL, and even if one did, sig uniqueness is preserved by exactSet
	// and strictDiff remains the final authority).
	var sb strings.Builder
	totalLen := len(paths) - 1
	for _, p := range paths {
		totalLen += len(p)
	}
	sb.Grow(totalLen)
	for i, p := range paths {
		if i > 0 {
			sb.WriteByte(0)
		}
		sb.WriteString(p)
	}
	sig := sb.String()

	bodyNoiseMaskCache.mu.RLock()
	if cached := bodyNoiseMaskCache.m[sig]; cached != nil {
		bodyNoiseMaskCache.mu.RUnlock()
		return cached, true
	}
	bodyNoiseMaskCache.mu.RUnlock()

	ownedPaths := slices.Clone(paths)
	exactSet := make(map[string]struct{}, len(ownedPaths))
	topLevelOnly := true
	for _, p := range ownedPaths {
		exactSet[p] = struct{}{}
		if !strings.HasPrefix(p, "body.") || strings.IndexAny(p[5:], ".[") >= 0 {
			topLevelOnly = false
		}
	}
	var topKeys map[string]struct{}
	if topLevelOnly {
		topKeys = make(map[string]struct{}, len(ownedPaths))
		for _, p := range ownedPaths {
			topKeys[p[5:]] = struct{}{}
		}
	}
	h := newFNV64a()
	h.writeString(sig)
	mask := &bodyNoiseMask{
		sig:          sig,
		sigHash:      uint64(h),
		paths:        ownedPaths,
		exactSet:     exactSet,
		topLevelOnly: topLevelOnly,
		topKeys:      topKeys,
	}

	bodyNoiseMaskCache.mu.Lock()
	if bodyNoiseMaskCache.m == nil || len(bodyNoiseMaskCache.m) >= bodyNoiseMaskCacheCap {
		bodyNoiseMaskCache.m = map[string]*bodyNoiseMask{}
	}
	if existing := bodyNoiseMaskCache.m[sig]; existing != nil {
		bodyNoiseMaskCache.mu.Unlock()
		return existing, true
	}
	bodyNoiseMaskCache.m[sig] = mask
	bodyNoiseMaskCache.mu.Unlock()
	return mask, true
}

// maskedPrint computes the noise-masked JSON body print for a recording m
// whose body is not filed by plainPrint (specifically len(m.Spec.ReqBodyNoise) > 0).
//
// Returns (mask, sum, ok):
//   - ok == false: recording cannot be safely narrowed (must go to unprinted/rest).
//   - ok == true, mask == nil: ReqBodyNoise had only non-body keys (e.g. header.*),
//     so sum is a plain bodyPrint.
//   - ok == true, mask != nil: sum is the masked JSON body print under mask.
func maskedPrint(m *models.Mock) (*bodyNoiseMask, uint64, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, 0, false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || len(m.Spec.ReqBodyNoise) == 0 || bodyClock(m.Spec.Clocks) {
		return nil, 0, false
	}
	switch mediaTypeKey(headerValue(r.Header, "Content-Type")) {
	case "application/x-www-form-urlencoded", "multipart/form-data":
		return nil, 0, false
	}
	var redacted func(string) bool
	if len(m.Noise) > 0 {
		k := strictKnown{values: util.NewNoiseChecker(m.Noise)}
		if k.redacted(r.Body) {
			return nil, 0, false
		}
		redacted = k.redacted
	}
	mask, ok := extractBodyNoiseMask(m.Spec.ReqBodyNoise)
	if !ok {
		return nil, 0, false
	}
	raw := recordedBody(r)
	if mask == nil {
		sum, ok := bodyPrint(raw, redacted)
		return nil, sum, ok
	}
	sum, ok := maskedJSONBodyPrint(raw, mask, redacted)
	if !ok {
		return nil, 0, false
	}
	return mask, sum, true
}

// maskedLiveBodyPrint computes the masked JSON body print for a live request
// body under mask. Returns (0, false) when body is not a JSON object/array or
// cannot be printed.
func maskedLiveBodyPrint(body []byte, mask *bodyNoiseMask) (uint64, bool) {
	if mask == nil {
		return bodyPrint(body, nil)
	}
	return maskedJSONBodyPrint(body, mask, nil)
}

// isJSONObjectOrArrayTrimmed reports whether trimmed body bytes start with '{' or '['.
func isJSONObjectOrArrayTrimmed(b []byte) bool {
	i := skipFastJSONWS(b, 0)
	return i < len(b) && (b[i] == '{' || b[i] == '[')
}

// maskedJSONBodyPrint hashes a JSON object or array body under mask.
// If redacted is non-nil, ANY scalar (even inside a masked path, because
// jsonDiffs excuses a missing live key when its recorded scalar is redacted)
// that redacted reports causes ok=false so the recording stays unbucketed.
func maskedJSONBodyPrint(body []byte, mask *bodyNoiseMask, redacted func(string) bool) (uint64, bool) {
	if !isJSONObjectOrArrayTrimmed(body) {
		return 0, false
	}
	if redacted == nil {
		if sum, ok, handled := fastPrintJSON(body, mask); handled {
			return sum, ok
		}
	}
	v, isJSON := decodeJSONDoc(body)
	if !isJSON {
		return 0, false
	}
	switch v.(type) {
	case map[string]interface{}, []interface{}:
	default:
		return 0, false
	}
	h := newFNV64a()
	h.writeByte('J')
	if !printMaskedJSON(&h, v, "body", "", false, mask, redacted) {
		return 0, false
	}
	return uint64(h), true
}

// printMaskedJSON is the reference decoded-JSON masked hasher used as the
// fallback for escapes, non-ASCII, duplicate keys, or redacted-scalar checks.
// Its output is bit-for-bit identical to fastPrintJSON when mask != nil and to
// printJSON when mask == nil.
func printMaskedJSON(h *fnv64a, v interface{}, exact, risk string, masked bool, mask *bodyNoiseMask, redacted func(string) bool) bool {
	if mask != nil && !masked && risk != "" {
		masked = mask.covers(exact, "body."+risk)
	}
	switch t := v.(type) {
	case map[string]interface{}:
		h.tag('o', len(t))
		keys := make([]string, 0, len(t))
		for key := range t {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			h.tag('k', len(key))
			h.writeString(key)
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			if !printMaskedJSON(h, t[key], exact+"."+key, childRisk, masked, mask, redacted) {
				return false
			}
		}
		return true
	case []interface{}:
		h.tag('a', len(t))
		for i, e := range t {
			if !printMaskedJSON(h, e, exact+"["+strconv.Itoa(i)+"]", risk+"[]", masked, mask, redacted) {
				return false
			}
		}
		return true
	}
	if redacted != nil && redacted(scalarText(v)) {
		return false
	}
	if masked {
		switch v.(type) {
		case string:
			h.tag('M', 's')
		case json.Number:
			h.tag('M', 'n')
		case bool:
			h.tag('M', 'b')
		case nil:
			h.tag('M', 'z')
		default:
			return false
		}
		return true
	}
	switch t := v.(type) {
	case string:
		h.tag('s', len(t))
		h.writeString(t)
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return false
		}
		if f == 0 {
			f = 0
		}
		var buf [9]byte
		buf[0] = 'n'
		binary.LittleEndian.PutUint64(buf[1:9], math.Float64bits(f))
		h.writeBytes(buf[:])
	case bool:
		if t {
			h.tag('t', 0)
		} else {
			h.tag('f', 0)
		}
	case nil:
		h.tag('z', 0)
	default:
		return false
	}
	return true
}

const maxFastJSONDepth = 32

type jsonKVSpan struct {
	key      []byte
	valStart int
	valEnd   int
}

// fastPrintJSON hashes a valid ASCII JSON document directly from bytes with
// zero heap allocations for typical request bodies, producing the EXACT same
// FNV-1a 64-bit hash as printBody/printJSON (when mask == nil) or
// printMaskedJSON (when mask != nil).
//
// Returns (sum, ok, handled). When handled is false (escapes, non-ASCII,
// duplicate object keys, dot/bracket in object keys under a mask, depth > 32,
// or invalid/non-JSON bytes), the caller falls back to decodeJSONDoc.
func fastPrintJSON(b []byte, mask *bodyNoiseMask) (sum uint64, ok bool, handled bool) {
	pos := skipFastJSONWS(b, 0)
	if pos >= len(b) {
		return 0, false, false
	}
	// Quick reject for clearly non-JSON payloads before doing work.
	switch b[pos] {
	case '{', '[', '"', 't', 'f', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
	default:
		return 0, false, false
	}
	end, valid := skipFastJSONValue(b, pos, 0)
	if !valid {
		return 0, false, false
	}
	if skipFastJSONWS(b, end) != len(b) {
		return 0, false, false
	}
	h := newFNV64a()
	h.writeByte('J')
	var exactBuf, legacyBuf [128]byte
	exactPath := append(exactBuf[:0], "body"...)
	legacyPath := append(legacyBuf[:0], "body"...)
	if !hashFastJSONValue(&h, b, pos, end, 0, false, mask, exactPath, legacyPath) {
		return 0, false, false
	}
	return uint64(h), true, true
}

func skipFastJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// skipFastJSONString scans a JSON string starting at b[pos] == '"'.
// Returns handled=false on any backslash escape, control char, or non-ASCII byte.
func skipFastJSONString(b []byte, pos int) (int, bool) {
	if pos >= len(b) || b[pos] != '"' {
		return 0, false
	}
	i := pos + 1
	for i < len(b) {
		c := b[i]
		if c == '"' {
			return i + 1, true
		}
		if c == '\\' || c < 0x20 || c >= 0x80 {
			return 0, false
		}
		i++
	}
	return 0, false
}

// skipFastJSONNumber validates and skips an RFC 8259 JSON number starting at pos.
func skipFastJSONNumber(b []byte, pos int) (int, bool) {
	i := pos
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return 0, false
	}
	if b[i] == '0' {
		i++
		if i < len(b) && b[i] >= '0' && b[i] <= '9' {
			return 0, false
		}
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return 0, false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return 0, false
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i, true
}

func skipFastJSONValue(b []byte, pos, depth int) (int, bool) {
	if depth > maxFastJSONDepth || pos >= len(b) {
		return 0, false
	}
	switch b[pos] {
	case '"':
		return skipFastJSONString(b, pos)
	case '{':
		i := skipFastJSONWS(b, pos+1)
		if i < len(b) && b[i] == '}' {
			return i + 1, true
		}
		for {
			endKey, ok := skipFastJSONString(b, i)
			if !ok {
				return 0, false
			}
			i = skipFastJSONWS(b, endKey)
			if i >= len(b) || b[i] != ':' {
				return 0, false
			}
			i = skipFastJSONWS(b, i+1)
			endVal, ok := skipFastJSONValue(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipFastJSONWS(b, endVal)
			if i >= len(b) {
				return 0, false
			}
			if b[i] == '}' {
				return i + 1, true
			}
			if b[i] != ',' {
				return 0, false
			}
			i = skipFastJSONWS(b, i+1)
		}
	case '[':
		i := skipFastJSONWS(b, pos+1)
		if i < len(b) && b[i] == ']' {
			return i + 1, true
		}
		for {
			endVal, ok := skipFastJSONValue(b, i, depth+1)
			if !ok {
				return 0, false
			}
			i = skipFastJSONWS(b, endVal)
			if i >= len(b) {
				return 0, false
			}
			if b[i] == ']' {
				return i + 1, true
			}
			if b[i] != ',' {
				return 0, false
			}
			i = skipFastJSONWS(b, i+1)
		}
	case 't':
		if pos+4 <= len(b) && b[pos+1] == 'r' && b[pos+2] == 'u' && b[pos+3] == 'e' {
			return pos + 4, true
		}
		return 0, false
	case 'f':
		if pos+5 <= len(b) && b[pos+1] == 'a' && b[pos+2] == 'l' && b[pos+3] == 's' && b[pos+4] == 'e' {
			return pos + 5, true
		}
		return 0, false
	case 'n':
		if pos+4 <= len(b) && b[pos+1] == 'u' && b[pos+2] == 'l' && b[pos+3] == 'l' {
			return pos + 4, true
		}
		return 0, false
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return skipFastJSONNumber(b, pos)
	default:
		return 0, false
	}
}

func hashFastJSONValue(h *fnv64a, b []byte, pos, end, depth int, masked bool, mask *bodyNoiseMask, exactPath, legacyPath []byte) bool {
	switch b[pos] {
	case '{':
		var stackBuf [24]jsonKVSpan
		kvs := stackBuf[:0]
		i := skipFastJSONWS(b, pos+1)
		if i < end && b[i] != '}' {
			for {
				endKey, ok := skipFastJSONString(b, i)
				if !ok {
					return false
				}
				key := b[i+1 : endKey-1]
				if mask != nil && !masked && (bytes.IndexByte(key, '.') >= 0 || bytes.IndexByte(key, '[') >= 0) {
					// Key containing '.' or '[' could interact with prefix matching
					// in learnedNoiseAt; defer to reference decoded walker.
					return false
				}
				i = skipFastJSONWS(b, endKey)
				i = skipFastJSONWS(b, i+1) // past ':'
				valStart := i
				valEnd, ok := skipFastJSONValue(b, valStart, depth+1)
				if !ok {
					return false
				}
				kvs = append(kvs, jsonKVSpan{key: key, valStart: valStart, valEnd: valEnd})
				i = skipFastJSONWS(b, valEnd)
				if b[i] == '}' {
					break
				}
				i = skipFastJSONWS(b, i+1) // past ','
			}
		}
		// Sort keys lexicographically.
		if len(kvs) <= 32 {
			for j := 1; j < len(kvs); j++ {
				cur := kvs[j]
				k := j - 1
				for k >= 0 && bytes.Compare(kvs[k].key, cur.key) > 0 {
					kvs[k+1] = kvs[k]
					k--
				}
				kvs[k+1] = cur
			}
		} else {
			slices.SortFunc(kvs, func(a, c jsonKVSpan) int {
				return bytes.Compare(a.key, c.key)
			})
		}
		// Reject duplicate object keys to match encoding/json's last-key-wins map semantics.
		for j := 1; j < len(kvs); j++ {
			if bytes.Equal(kvs[j-1].key, kvs[j].key) {
				return false
			}
		}
		h.tag('o', len(kvs))
		for _, kv := range kvs {
			h.tag('k', len(kv.key))
			h.writeBytes(kv.key)
			childMasked := masked
			var childExact, childLegacy []byte
			if mask != nil && !masked {
				if mask.topLevelOnly {
					if depth == 0 {
						_, childMasked = mask.topKeys[string(kv.key)]
					}
				} else {
					exactLen, legacyLen := len(exactPath), len(legacyPath)
					childExact = append(append(exactPath[:exactLen:exactLen], '.'), kv.key...)
					childLegacy = append(append(legacyPath[:legacyLen:legacyLen], '.'), kv.key...)
					if _, ok := mask.exactSet[string(childExact)]; ok {
						childMasked = true
					} else if _, ok := mask.exactSet[string(childLegacy)]; ok {
						childMasked = true
					}
				}
			}
			if !hashFastJSONValue(h, b, kv.valStart, kv.valEnd, depth+1, childMasked, mask, childExact, childLegacy) {
				return false
			}
		}
		return true

	case '[':
		var stackElems [16][2]int
		elems := stackElems[:0]
		i := skipFastJSONWS(b, pos+1)
		if i < end && b[i] != ']' {
			for {
				elStart := i
				elEnd, ok := skipFastJSONValue(b, elStart, depth+1)
				if !ok {
					return false
				}
				elems = append(elems, [2]int{elStart, elEnd})
				i = skipFastJSONWS(b, elEnd)
				if b[i] == ']' {
					break
				}
				i = skipFastJSONWS(b, i+1) // past ','
			}
		}
		h.tag('a', len(elems))
		for idx, el := range elems {
			childMasked := masked
			var childExact, childLegacy []byte
			if mask != nil && !masked && !mask.topLevelOnly {
				exactLen, legacyLen := len(exactPath), len(legacyPath)
				childExact = append(exactPath[:exactLen:exactLen], '[')
				childExact = strconv.AppendInt(childExact, int64(idx), 10)
				childExact = append(childExact, ']')
				childLegacy = append(legacyPath[:legacyLen:legacyLen], '[', ']')
				if _, ok := mask.exactSet[string(childExact)]; ok {
					childMasked = true
				} else if _, ok := mask.exactSet[string(childLegacy)]; ok {
					childMasked = true
				}
			}
			if !hashFastJSONValue(h, b, el[0], el[1], depth+1, childMasked, mask, childExact, childLegacy) {
				return false
			}
		}
		return true

	case '"':
		if masked {
			h.tag('M', 's')
			return true
		}
		s := b[pos+1 : end-1]
		h.tag('s', len(s))
		h.writeBytes(s)
		return true

	case 't':
		if masked {
			h.tag('M', 'b')
			return true
		}
		h.tag('t', 0)
		return true

	case 'f':
		if masked {
			h.tag('M', 'b')
			return true
		}
		h.tag('f', 0)
		return true

	case 'n':
		if masked {
			h.tag('M', 'z')
			return true
		}
		h.tag('z', 0)
		return true

	default:
		// JSON number.
		if masked {
			h.tag('M', 'n')
			return true
		}
		numStr := unsafe.String(&b[pos], end-pos)
		f, err := strconv.ParseFloat(numStr, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return false
		}
		if f == 0 {
			f = 0
		}
		var buf [9]byte
		buf[0] = 'n'
		binary.LittleEndian.PutUint64(buf[1:9], math.Float64bits(f))
		h.writeBytes(buf[:])
		return true
	}
}
