package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpWindowExactPrefix     = "P\x00"
	httpWindowCoarsePrefix    = "I\x00"
	httpWindowExactBodyPrefix = "B\x00"
	httpWindowFieldPrefix     = "F\x00"
	httpWindowMaxBodyKeyBytes = 64 << 10
	httpWindowMaxFieldKeys    = 16
	httpWindowMinFieldValLen  = 6
	httpWindowMaxFieldValLen  = 128

	httpMetaMaxHosts       = 512
	httpMetaMaxCohorts     = 4096
	httpMetaMaxBodyHashes  = 32768
	httpMetaMaxLoginHashes = 32768

	httpCohortHasAppMintedPath      uint16 = 1 << 0
	httpCohortHasClock              uint16 = 1 << 1
	httpCohortHasNoiseOrRedacted    uint16 = 1 << 2
	httpCohortHasDataFreeOrLogin    uint16 = 1 << 3
	httpCohortHasConsumeSaturate    uint16 = 1 << 4
	httpCohortHasConsumeNonSaturate uint16 = 1 << 5
	httpCohortHasBodyDynamicHint    uint16 = 1 << 6
	httpCohortHasExplicitTestOwner  uint16 = 1 << 7
	httpCohortHasNonEchoingResp     uint16 = 1 << 8
)

type httpCohortMeta struct {
	count                uint32
	distinctExactPaths   uint8
	flags                uint16
	firstExactPath       string
	hasKeyOrderSig       bool
	keyOrderSig          uint64
	hasUniformHeaderHost bool
	headerHostSig        uint64
	minReqTSNano         int64
	maxReqTSNano         int64
	hasZeroReqTS         bool
	hasFirstRespHash     bool
	firstReqBodyHash     uint64
	firstRespBodyHash    uint64
	lastReqBodyHash      uint64
	lastRespBodyHash     uint64
	bodyHashesComplete   bool
	bodyHashes           map[uint64]struct{}
	loginHashesComplete  bool
	loginHashes          map[uint64]struct{}
}

func httpLoginValHash(lk, normVal string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(lk))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(normVal))
	return h.Sum64()
}

type httpGlobalPoolMeta struct {
	hasRedactedURL           bool
	hasAnyURLNoiseOrRedacted bool
	hasLoginWall             bool
	hostsComplete            bool
	hosts                    map[string]struct{}
	cohortsComplete          bool
	cohorts                  map[string]*httpCohortMeta
	exactSketch              [4096]uint8
	exactConsumeSketch       [4096]uint8
}

type httpWindowMetaAccumulator struct {
	meta httpGlobalPoolMeta
}

func newHTTPWindowMetaAccumulator() *httpWindowMetaAccumulator {
	return &httpWindowMetaAccumulator{
		meta: httpGlobalPoolMeta{
			hostsComplete:   true,
			hosts:           make(map[string]struct{}, 8),
			cohortsComplete: true,
			cohorts:         make(map[string]*httpCohortMeta, 32),
		},
	}
}

func httpSegmentMayMatchAppMintedID(seg string) bool {
	if seg == "" {
		return false
	}
	if isAppMintedIDToken(seg) {
		return true
	}
	if len(seg) >= 12 {
		return true
	}
	if len(seg) >= 6 {
		hasDigit := false
		hasNonDigit := false
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
			} else {
				hasNonDigit = true
			}
		}
		if hasDigit && hasNonDigit {
			return true
		}
	}
	return false
}

func httpPathOrQueryMayMatchAppMintedID(path, rawQuery string) bool {
	for _, seg := range pathSegments(path) {
		if httpSegmentMayMatchAppMintedID(seg) {
			return true
		}
	}
	if rawQuery != "" {
		if queryHasAppMintedIDValue(rawQuery) {
			return true
		}
		rem := rawQuery
		for rem != "" {
			part := rem
			if i := strings.IndexByte(rem, '&'); i >= 0 {
				part = rem[:i]
				rem = rem[i+1:]
			} else {
				rem = ""
			}
			if eq := strings.IndexByte(part, '='); eq >= 0 && httpSegmentMayMatchAppMintedID(part[eq+1:]) {
				return true
			}
		}
	}
	return false
}

// canonicalPlainBodyHash returns a deterministic FNV-1a-64 digest and an exact
// ordered-key signature ONLY for flat JSON objects (no nested objects/arrays,
// no escapes, no floats, <= httpWindowMaxBodyKeyBytes). Every non-JSON body
// (multipart, form, XML, plain text, empty) returns (0, 0, false) so callers
// stay strictly fail-closed and match plainFlatJSONObjectDiffers semantics.
func canonicalPlainBodyHash(body []byte) (bodyHash uint64, keyOrderSig uint64, ok bool) {
	bh, kh, _, ok := canonicalPlainBodyHashCount(body)
	return bh, kh, ok
}

func canonicalPlainBodyHashCount(body []byte) (bodyHash uint64, keyOrderSig uint64, pairCount int, ok bool) {
	if len(body) > httpWindowMaxBodyKeyBytes {
		return 0, 0, 0, false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return 0, 0, 0, false
	}
	i := 1
	skipWS := func() {
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t' || trimmed[i] == '\r' || trimmed[i] == '\n') {
			i++
		}
	}
	readQuoted := func() ([]byte, bool) {
		if i >= len(trimmed) || trimmed[i] != '"' {
			return nil, false
		}
		start := i
		i++
		for i < len(trimmed) {
			if trimmed[i] == '\\' {
				return nil, false
			}
			if trimmed[i] == '"' {
				i++
				return trimmed[start:i], true
			}
			i++
		}
		return nil, false
	}
	readPlainScalar := func() ([]byte, bool) {
		if i >= len(trimmed) {
			return nil, false
		}
		if trimmed[i] == '"' {
			return readQuoted()
		}
		if trimmed[i] == '{' || trimmed[i] == '[' {
			return nil, false
		}
		start := i
		for i < len(trimmed) && trimmed[i] != ',' && trimmed[i] != '}' && trimmed[i] != ' ' && trimmed[i] != '\t' && trimmed[i] != '\r' && trimmed[i] != '\n' {
			if trimmed[i] == '.' || trimmed[i] == 'e' || trimmed[i] == 'E' {
				return nil, false
			}
			i++
		}
		if i == start {
			return nil, false
		}
		tok := trimmed[start:i]
		// Accept only canonical JSON literals (true/false/null) or canonical
		// JSON integers (no -0, no leading zero like 01, no leading '+').
		if !bytes.Equal(tok, []byte("true")) && !bytes.Equal(tok, []byte("false")) && !bytes.Equal(tok, []byte("null")) {
			j := 0
			if tok[0] == '-' {
				j = 1
				if j >= len(tok) || tok[j] == '0' {
					return nil, false
				}
			}
			if len(tok)-j > 1 && tok[j] == '0' {
				return nil, false
			}
			for ; j < len(tok); j++ {
				if tok[j] < '0' || tok[j] > '9' {
					return nil, false
				}
			}
		}
		return tok, true
	}
	bh := fnv.New64a()
	kh := fnv.New64a()
	var seenKeys [16][]byte
	for {
		skipWS()
		if i >= len(trimmed) {
			return 0, 0, 0, false
		}
		if trimmed[i] == '}' {
			i++
			if i != len(trimmed) {
				return 0, 0, 0, false
			}
			break
		}
		k, okK := readQuoted()
		if !okK {
			return 0, 0, 0, false
		}
		if pairCount >= len(seenKeys) {
			return 0, 0, 0, false
		}
		for idx := 0; idx < pairCount; idx++ {
			if bytes.Equal(seenKeys[idx], k) {
				return 0, 0, 0, false
			}
		}
		seenKeys[pairCount] = k
		skipWS()
		if i >= len(trimmed) || trimmed[i] != ':' {
			return 0, 0, 0, false
		}
		i++
		skipWS()
		v, okV := readPlainScalar()
		if !okV {
			return 0, 0, 0, false
		}
		pairCount++
		valKind := byte('i')
		if len(v) > 0 {
			switch v[0] {
			case '"':
				valKind = 's'
			case 't', 'f', 'n':
				valKind = 'b'
			}
		}
		_, _ = kh.Write(k)
		_, _ = kh.Write([]byte{valKind, 0})
		_, _ = bh.Write(k)
		_, _ = bh.Write([]byte{':'})
		_, _ = bh.Write(v)
		_, _ = bh.Write([]byte{0})
		skipWS()
		if i >= len(trimmed) {
			return 0, 0, 0, false
		}
		if trimmed[i] == ',' {
			i++
			continue
		}
		if trimmed[i] == '}' {
			i++
			if i != len(trimmed) {
				return 0, 0, 0, false
			}
			break
		}
		return 0, 0, 0, false
	}
	if pairCount == 0 {
		return 0, 0, 0, false
	}
	return bh.Sum64(), kh.Sum64(), pairCount, true
}

func httpMockHeaderHostSig(host, rawQuery string, hdr map[string]string, respStatus int) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(host))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rawQuery))
	_, _ = h.Write([]byte{0})
	if respStatus > 0 {
		var sb [4]byte
		sb[0] = byte(respStatus >> 24)
		sb[1] = byte(respStatus >> 16)
		sb[2] = byte(respStatus >> 8)
		sb[3] = byte(respStatus)
		_, _ = h.Write(sb[:])
	}
	_, _ = h.Write([]byte{0})
	if len(hdr) > 0 {
		type kv struct{ k, v string }
		items := make([]kv, 0, len(hdr))
		for k, v := range hdr {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "content-length" || lk == "date" {
				continue
			}
			items = append(items, kv{k: lk, v: strings.TrimSpace(v)})
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].k != items[j].k {
				return items[i].k < items[j].k
			}
			return items[i].v < items[j].v
		})
		for _, it := range items {
			_, _ = h.Write([]byte(it.k))
			_, _ = h.Write([]byte{'='})
			_, _ = h.Write([]byte(it.v))
			_, _ = h.Write([]byte{0})
		}
	}
	return h.Sum64()
}

func httpBodyHasDynamicHintFast(body string) bool {
	if len(body) == 0 {
		return false
	}
	inStr := false
	inVal := false
	valStart := 0
	colonSeen := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				if inVal {
					if val := body[valStart:i]; len(val) >= 6 && (isAppMintedIDToken(val) || strings.ContainsRune(val, '_')) {
						return true
					}
					inVal = false
				}
				inStr = false
				continue
			}
			if inVal && (c == ':' || c == '-' || c == '/') {
				return true
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
			if colonSeen {
				inVal = true
				valStart = i + 1
				colonSeen = false
			}
		case ':':
			colonSeen = true
		case ',', '}':
			colonSeen = false
			inVal = false
		}
	}
	return false
}

func bytesContainsBoundedToken(haystack, needle []byte) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	off := 0
	for off <= len(haystack)-len(needle) {
		idx := bytes.Index(haystack[off:], needle)
		if idx < 0 {
			return false
		}
		pos := off + idx
		leftOK := pos == 0 || !isASCIIAlnum(rune(haystack[pos-1]))
		rightPos := pos + len(needle)
		rightOK := rightPos == len(haystack) || !isASCIIAlnum(rune(haystack[rightPos]))
		if leftOK && rightOK {
			return true
		}
		off = pos + 1
	}
	return false
}

// collectFlatJSONNonBoolScalars parses a flat JSON object and collects up to 16
// non-boolean, non-null scalar values (unquoted strings and canonical integers).
// Nested objects/arrays, escapes, and floats fail closed (ok=false).
func collectFlatJSONNonBoolScalars(body []byte, dst *[16][]byte) (n int, ok bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return 0, false
	}
	i := 1
	skipWS := func() {
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t' || trimmed[i] == '\r' || trimmed[i] == '\n') {
			i++
		}
	}
	readQuoted := func() ([]byte, bool) {
		if i >= len(trimmed) || trimmed[i] != '"' {
			return nil, false
		}
		start := i
		i++
		for i < len(trimmed) {
			if trimmed[i] == '\\' {
				return nil, false
			}
			if trimmed[i] == '"' {
				i++
				return trimmed[start:i], true
			}
			i++
		}
		return nil, false
	}
	readScalar := func() ([]byte, byte, bool) {
		if i >= len(trimmed) {
			return nil, 0, false
		}
		if trimmed[i] == '"' {
			q, okQ := readQuoted()
			if !okQ {
				return nil, 0, false
			}
			return q[1 : len(q)-1], 's', true
		}
		if trimmed[i] == '{' || trimmed[i] == '[' {
			return nil, 0, false
		}
		start := i
		for i < len(trimmed) && trimmed[i] != ',' && trimmed[i] != '}' && trimmed[i] != ' ' && trimmed[i] != '\t' && trimmed[i] != '\r' && trimmed[i] != '\n' {
			if trimmed[i] == '.' || trimmed[i] == 'e' || trimmed[i] == 'E' {
				return nil, 0, false
			}
			i++
		}
		if i == start {
			return nil, 0, false
		}
		tok := trimmed[start:i]
		if bytes.Equal(tok, []byte("true")) || bytes.Equal(tok, []byte("false")) || bytes.Equal(tok, []byte("null")) {
			return tok, 'b', true
		}
		j := 0
		if tok[0] == '-' {
			j = 1
			if j >= len(tok) || tok[j] == '0' {
				return nil, 0, false
			}
		}
		if len(tok)-j > 1 && tok[j] == '0' {
			return nil, 0, false
		}
		for ; j < len(tok); j++ {
			if tok[j] < '0' || tok[j] > '9' {
				return nil, 0, false
			}
		}
		return tok, 'i', true
	}
	pairs := 0
	for {
		skipWS()
		if i >= len(trimmed) {
			return 0, false
		}
		if trimmed[i] == '}' {
			i++
			return n, i == len(trimmed) && pairs > 0
		}
		if _, okK := readQuoted(); !okK {
			return 0, false
		}
		skipWS()
		if i >= len(trimmed) || trimmed[i] != ':' {
			return 0, false
		}
		i++
		skipWS()
		val, kind, okV := readScalar()
		if !okV {
			return 0, false
		}
		pairs++
		if kind != 'b' && len(val) > 0 {
			if n >= len(dst) {
				return 0, false
			}
			dst[n] = val
			n++
		}
		skipWS()
		if i >= len(trimmed) {
			return 0, false
		}
		if trimmed[i] == ',' {
			i++
			continue
		}
		if trimmed[i] == '}' {
			i++
			return n, i == len(trimmed) && pairs > 0
		}
		return 0, false
	}
}

// httpRespBodyEchoesPlainReq reports whether a non-spilled HTTP response body
// provably echoes at least one non-boolean, non-null scalar value from reqBody
// (exact leaf scalar equality for JSON object responses; bounded token match
// for plain-text responses). Constant receipts ({"status":"queued"},
// {"received":true}), server-minted receipts ({"receipt_id":"rcpt-1"}), and
// spilled/missing responses return echoes=false so the homogeneous giant fast
// path fails closed to the full scan.
func httpRespBodyEchoesPlainReq(reqBody []byte, m *models.Mock) (echoes bool, respHash uint64) {
	if m == nil || m.HasSpilledResponse() || m.Spec.HTTPResp == nil {
		return false, 0
	}
	respBody := bytes.TrimSpace([]byte(m.Spec.HTTPResp.EffectiveBody()))
	if len(respBody) == 0 {
		return false, 0
	}
	rh := fnv.New64a()
	_, _ = rh.Write(respBody)
	respHash = rh.Sum64()

	var reqVals [16][]byte
	nReq, okReq := collectFlatJSONNonBoolScalars(reqBody, &reqVals)
	if !okReq || nReq == 0 {
		return false, respHash
	}
	if respBody[0] == '{' {
		var respVals [16][]byte
		nResp, okResp := collectFlatJSONNonBoolScalars(respBody, &respVals)
		if !okResp || nResp == 0 {
			return false, respHash
		}
		for i := 0; i < nReq; i++ {
			for j := 0; j < nResp; j++ {
				if bytes.Equal(reqVals[i], respVals[j]) {
					return true, respHash
				}
			}
		}
		return false, respHash
	}
	if respBody[0] == '[' {
		return false, respHash
	}
	for i := 0; i < nReq; i++ {
		if bytesContainsBoundedToken(respBody, reqVals[i]) {
			return true, respHash
		}
	}
	return false, respHash
}

func (a *httpWindowMetaAccumulator) recordCohort(key, normExactPath string, flags uint16, trackBody bool, body []byte, respEchoes bool, respHash uint64, loginHashes []uint64, headerHostSig uint64, reqTSNano int64) {
	if key == "" || !a.meta.cohortsComplete {
		return
	}
	cm, ok := a.meta.cohorts[key]
	if !ok {
		if len(a.meta.cohorts) >= httpMetaMaxCohorts {
			a.meta.cohorts = nil
			a.meta.cohortsComplete = false
			return
		}
		cm = &httpCohortMeta{
			distinctExactPaths:   1,
			firstExactPath:       normExactPath,
			hasUniformHeaderHost: true,
			headerHostSig:        headerHostSig,
			minReqTSNano:         reqTSNano,
			maxReqTSNano:         reqTSNano,
			hasZeroReqTS:         reqTSNano <= 0,
			bodyHashesComplete:   trackBody,
			loginHashesComplete:  true,
		}
		a.meta.cohorts[key] = cm
	} else {
		if cm.distinctExactPaths == 1 && cm.firstExactPath != normExactPath {
			cm.distinctExactPaths = 2
			cm.firstExactPath = ""
			cm.bodyHashesComplete = false
			cm.bodyHashes = nil
		}
		if cm.hasUniformHeaderHost && cm.headerHostSig != headerHostSig {
			cm.hasUniformHeaderHost = false
		}
		if reqTSNano <= 0 {
			cm.hasZeroReqTS = true
		} else {
			if cm.minReqTSNano <= 0 || reqTSNano < cm.minReqTSNano {
				cm.minReqTSNano = reqTSNano
			}
			if reqTSNano > cm.maxReqTSNano {
				cm.maxReqTSNano = reqTSNano
			}
		}
	}
	cm.count++
	cm.flags |= flags
	if cm.loginHashesComplete && len(loginHashes) > 0 {
		if cm.loginHashes == nil {
			cm.loginHashes = make(map[uint64]struct{}, len(loginHashes))
		}
		for _, lh := range loginHashes {
			if _, exists := cm.loginHashes[lh]; !exists {
				if len(cm.loginHashes) >= httpMetaMaxLoginHashes {
					cm.loginHashesComplete = false
					cm.loginHashes = nil
					break
				}
				cm.loginHashes[lh] = struct{}{}
			}
		}
	}
	if !trackBody {
		cm.bodyHashesComplete = false
		cm.bodyHashes = nil
	} else if cm.bodyHashesComplete {
		bh, kSig, okBH := canonicalPlainBodyHash(body)
		if !okBH {
			cm.bodyHashesComplete = false
			cm.bodyHashes = nil
		} else if cm.hasKeyOrderSig && cm.keyOrderSig != kSig {
			cm.bodyHashesComplete = false
			cm.bodyHashes = nil
		} else {
			if !cm.hasKeyOrderSig {
				cm.hasKeyOrderSig = true
				cm.keyOrderSig = kSig
			}
			if !respEchoes {
				cm.flags |= httpCohortHasNonEchoingResp
			} else if !cm.hasFirstRespHash {
				cm.hasFirstRespHash = true
				cm.firstReqBodyHash = bh
				cm.firstRespBodyHash = respHash
				cm.lastReqBodyHash = bh
				cm.lastRespBodyHash = respHash
			} else {
				if (bh != cm.firstReqBodyHash && respHash == cm.firstRespBodyHash) ||
					(bh != cm.lastReqBodyHash && respHash == cm.lastRespBodyHash) {
					cm.flags |= httpCohortHasNonEchoingResp
				}
				cm.lastReqBodyHash = bh
				cm.lastRespBodyHash = respHash
			}
			if cm.bodyHashes == nil {
				cm.bodyHashes = make(map[uint64]struct{}, 8)
			}
			if _, exists := cm.bodyHashes[bh]; !exists {
				if len(cm.bodyHashes) >= httpMetaMaxBodyHashes {
					cm.bodyHashesComplete = false
					cm.bodyHashes = nil
				} else {
					cm.bodyHashes[bh] = struct{}{}
				}
			}
		}
	}
}

func (a *httpWindowMetaAccumulator) Add(m *models.Mock) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return
	}
	if mockHasRedactedURLSlot(m) || mockMayHaveMaskedURL(m) {
		a.meta.hasRedactedURL = true
		a.meta.hasAnyURLNoiseOrRedacted = true
	}
	if !a.meta.hasAnyURLNoiseOrRedacted {
		if learnsURL(m) || hasVariables(m) {
			a.meta.hasAnyURLNoiseOrRedacted = true
		} else {
			for ck := range m.Spec.Clocks {
				if strings.HasPrefix(ck, "url") {
					a.meta.hasAnyURLNoiseOrRedacted = true
					break
				}
			}
		}
	}
	if !a.meta.hasLoginWall && mockMayContributeToLoginWall(m) {
		a.meta.hasLoginWall = true
	}
	dest := recordedDestination(m)
	host := strings.ToLower(strings.TrimSpace(dest.host))
	if a.meta.hostsComplete {
		if host == "" {
			a.meta.hostsComplete = false
		} else if _, exists := a.meta.hosts[host]; !exists {
			if len(a.meta.hosts) >= httpMetaMaxHosts {
				a.meta.hostsComplete = false
			} else {
				a.meta.hosts[host] = struct{}{}
			}
		}
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		a.meta.cohortsComplete = false
		return
	}
	rawQuery := ""
	if idx := strings.IndexByte(m.Spec.HTTPReq.URL, '?'); idx >= 0 && idx+1 < len(m.Spec.HTTPReq.URL) {
		rawQuery = m.Spec.HTTPReq.URL[idx+1:]
	}
	var flags uint16
	if httpPathOrQueryMayMatchAppMintedID(path, rawQuery) {
		flags |= httpCohortHasAppMintedPath
	}
	if len(m.Spec.Clocks) > 0 || pathHasClockOrDateHint(path) || strings.Contains(rawQuery, ":") || strings.Contains(rawQuery, "-") {
		flags |= httpCohortHasClock
	}
	if httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || mockHasRedactedURLSlot(m) || mockMayHaveMaskedURL(m) || hasVariables(m) || m.Spec.HTTPReq.BodyUndecoded {
		flags |= httpCohortHasNoiseOrRedacted
	}
	if isHTTPDataFreeResp(m) || isHTTPExtraTrivialAckForMeta(m) || mockHasOutsideLoginHeader(m) || (len(m.Spec.HTTPReq.Body) > 0 && bodyHasLoginOrSTSContextFast(m.Spec.HTTPReq.Body)) {
		flags |= httpCohortHasDataFreeOrLogin
	}
	if m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
		flags |= httpCohortHasConsumeSaturate
	} else {
		flags |= httpCohortHasConsumeNonSaturate
	}
	if len(m.Spec.HTTPReq.Body) > 0 && httpBodyHasDynamicHintFast(m.Spec.HTTPReq.Body) {
		flags |= httpCohortHasBodyDynamicHint
	}
	if m.Spec.Metadata != nil && (m.Spec.Metadata["test_name"] != "" || m.Spec.Metadata["testName"] != "") {
		flags |= httpCohortHasExplicitTestOwner
	}
	var loginHashes []uint64
	var loginNC *util.NoiseChecker
	loginNCBuilt := false
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		tv := strings.TrimSpace(rv)
		if tv == "" {
			continue
		}
		if !loginNCBuilt && len(m.Noise) > 0 {
			loginNCBuilt = true
			loginNC = util.NewNoiseChecker(m.Noise)
		}
		if httpLoginHeaderIsMasked(lk, tv, m.Noise, loginNC, nil, m.Spec.Metadata) {
			continue
		}
		if rn := models.NormalizeLoginWallValue(lk, rv); rn != "" {
			loginHashes = append(loginHashes, httpLoginValHash(lk, rn))
		}
	}
	normExact := normalizeExactPath(path)
	exactKey := httpWindowExactKey(method, path)
	coarseKey := httpWindowCoarseKey(method, path)
	// Increment the 4 KB conservative sketch for exactKey so
	// httpExactPathCohortSmallOrZero works in O(1) even when a set holds
	// 30,000 distinct dynamic exact paths (without blowing cohorts cap).
	eh := fnv.New64a()
	_, _ = eh.Write([]byte(exactKey))
	slot := eh.Sum64() & 4095
	if a.meta.exactSketch[slot] < 255 {
		a.meta.exactSketch[slot]++
	}
	if len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0 || len(m.Spec.Clocks) > 0 || hasVariables(m) {
		for _, rk := range recordedRequestKeys(m) {
			if len(rk) > 0 && rk[0] == '~' {
				lh := fnv.New64a()
				_, _ = lh.Write([]byte(rk))
				lslot := lh.Sum64() & 4095
				if a.meta.exactSketch[lslot] < 255 {
					a.meta.exactSketch[lslot]++
				}
				break
			}
		}
	}
	if m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
		a.meta.exactConsumeSketch[slot] |= 1
	} else {
		a.meta.exactConsumeSketch[slot] |= 2
	}
	trackBody := method != http.MethodGet && method != http.MethodHead &&
		!m.Spec.HTTPReq.BodyUndecoded &&
		!isMultipartMediaType(mediaTypeKey(headerValue(m.Spec.HTTPReq.Header, "Content-Type")))
	respStatus := 0
	if m.Spec.HTTPResp != nil {
		respStatus = m.Spec.HTTPResp.StatusCode
	}
	hhSig := httpMockHeaderHostSig(host, rawQuery, m.Spec.HTTPReq.Header, respStatus)
	var reqTSNano int64
	if !m.Spec.ReqTimestampMock.IsZero() {
		reqTSNano = m.Spec.ReqTimestampMock.UnixNano()
	}
	reqBodyBytes := recordedBody(m.Spec.HTTPReq)
	respEchoes := false
	var respHash uint64
	if trackBody {
		respEchoes, respHash = httpRespBodyEchoesPlainReq(reqBodyBytes, m)
	}
	a.recordCohort(coarseKey, normExact, flags, trackBody, reqBodyBytes, respEchoes, respHash, loginHashes, hhSig, reqTSNano)
}

func isHTTPExtraTrivialAckForMeta(m *models.Mock) bool {
	if m == nil || m.HasSpilledResponse() || m.Spec.HTTPResp == nil {
		return false
	}
	resp := m.Spec.HTTPResp
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	b := strings.TrimSpace(resp.EffectiveBody())
	switch strings.ToLower(b) {
	case "ok", "pong", `{"status":"up"}`, `{"status": "up"}`, `{"partialsuccess":{}}`, `{"partialsuccess": {}}`:
		return true
	}
	return false
}

func isUUIDShaped36(s string) bool {
	return len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-'
}

func pathHasClockOrDateHint(path string) bool {
	if strings.ContainsRune(path, ':') {
		return true
	}
	for _, seg := range pathSegments(path) {
		if isAppMintedIDToken(seg) || isUUIDShaped36(seg) {
			continue
		}
		if len(seg) >= 8 && strings.ContainsRune(seg, '-') {
			digits := 0
			for i := 0; i < len(seg); i++ {
				if seg[i] >= '0' && seg[i] <= '9' {
					digits++
				}
			}
			if digits >= 6 {
				return true
			}
		}
	}
	return false
}

func mockMayContributeToLoginWall(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for k, v := range m.Spec.HTTPReq.Header {
		tv := strings.TrimSpace(v)
		if tv == "" {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		if httpLoginHeaderRedactedForMock(m, lk, tv) {
			continue
		}
		return true
	}
	if m.HasSpilledResponse() {
		return true
	}
	if m.Spec.HTTPResp != nil {
		for k, v := range m.Spec.HTTPResp.Header {
			if strings.EqualFold(strings.TrimSpace(k), "set-cookie") && strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// httpLoginWallIndexFor returns the per-set LoginWallIndex for HTTP, skipping
// a full-set disk scan in O(1) when DiskMocks' ingest accumulator confirms
// zero HTTP recordings carry any login-wall header, Set-Cookie, or spilled
// response (and no candidate in cands carries one either).
func httpLoginWallIndexFor(mockDb integrations.MockMemDb, cands []*models.Mock) *models.LoginWallIndex {
	if meta, ok := httpGlobalPoolMetaOf(mockDb); ok && !meta.hasLoginWall {
		candHas := false
		for _, m := range cands {
			if mockMayContributeToLoginWall(m) {
				candHas = true
				break
			}
		}
		if !candHas {
			return models.NewLoginWallIndex(integrations.RecordedWindowScheduleOf(mockDb))
		}
	}
	return integrations.LoginWallIndexFor(mockDb, models.HTTP, cands)
}

func mockHasOutsideLoginHeader(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for k, v := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(k)
		if !models.IsLoginWallHeader(lk) && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		if httpLoginHeaderRedactedForMock(m, lk, strings.TrimSpace(v)) {
			continue
		}
		return true
	}
	return false
}

func liveHasOutsideLoginHeader(h http.Header) bool {
	for k := range h {
		lk := strings.ToLower(k)
		if models.IsLoginWallHeader(lk) || isOutsideWriteCredentialHeader(lk) {
			return true
		}
	}
	return false
}

func asciiHasPrefixFold(s string, pos int, needleLower string) bool {
	nl := len(needleLower)
	if pos+nl > len(s) {
		return false
	}
	for j := 0; j < nl; j++ {
		b := s[pos+j]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != needleLower[j] {
			return false
		}
	}
	return true
}

// bodyHasLoginOrSTSContextFast performs a single-pass, zero-allocation ASCII
// case-insensitive check for login/OAuth/STS body keywords during DiskMocks.Add.
func bodyHasLoginOrSTSContextFast(body string) bool {
	n := len(body)
	if n < 5 {
		return false
	}
	limit := n - 4
	for i := 0; i <= limit; i++ {
		c0 := body[i]
		if c0 >= 'A' && c0 <= 'Z' {
			c0 += 'a' - 'A'
		}
		switch c0 {
		case 'a':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'c' && asciiHasPrefixFold(body, i, "access_token") {
				return true
			}
			if c1 == 's' && (asciiHasPrefixFold(body, i, "assertion") || asciiHasPrefixFold(body, i, "assumerole")) {
				return true
			}
		case 'c':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if (c1 == 'l' && asciiHasPrefixFold(body, i, "client_secret")) ||
				(c1 == 'r' && asciiHasPrefixFold(body, i, "credential")) ||
				(c1 == 's' && asciiHasPrefixFold(body, i, "csrf")) {
				return true
			}
		case 'g':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'r' && asciiHasPrefixFold(body, i, "grant_type") {
				return true
			}
		case 'i':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'd' && asciiHasPrefixFold(body, i, "id_token") {
				return true
			}
		case 'n':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'o' && asciiHasPrefixFold(body, i, "nonce") {
				return true
			}
		case 'p':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'a' && asciiHasPrefixFold(body, i, "password") {
				return true
			}
		case 'r':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'e' && (asciiHasPrefixFold(body, i, "refresh_token") ||
				asciiHasPrefixFold(body, i, "request_id") ||
				asciiHasPrefixFold(body, i, "requestid")) {
				return true
			}
		case 's':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'e' && (asciiHasPrefixFold(body, i, "secret") || asciiHasPrefixFold(body, i, "sessiontoken")) {
				return true
			}
		case 't':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if (c1 == 'o' && asciiHasPrefixFold(body, i, "token")) ||
				(c1 == 'r' && (asciiHasPrefixFold(body, i, "trace_id") || asciiHasPrefixFold(body, i, "traceid"))) {
				return true
			}
		case 'w':
			c1 := body[i+1]
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c1 == 'e' && asciiHasPrefixFold(body, i, "webidentitytoken") {
				return true
			}
		}
	}
	return false
}

func (a *httpWindowMetaAccumulator) Result() any {
	return &a.meta
}

func cloneHTTPGlobalPoolMeta(src *httpGlobalPoolMeta) *httpGlobalPoolMeta {
	if src == nil {
		return &newHTTPWindowMetaAccumulator().meta
	}
	cp := &httpGlobalPoolMeta{
		hasRedactedURL:           src.hasRedactedURL,
		hasAnyURLNoiseOrRedacted: src.hasAnyURLNoiseOrRedacted,
		hasLoginWall:             src.hasLoginWall,
		hostsComplete:            src.hostsComplete,
		cohortsComplete:          src.cohortsComplete,
		exactSketch:              src.exactSketch,
		exactConsumeSketch:       src.exactConsumeSketch,
	}
	if src.hostsComplete && len(src.hosts) > 0 {
		cp.hosts = make(map[string]struct{}, len(src.hosts))
		for h := range src.hosts {
			cp.hosts[h] = struct{}{}
		}
	} else if src.hostsComplete {
		cp.hosts = make(map[string]struct{}, 4)
	}
	if src.cohortsComplete && len(src.cohorts) > 0 {
		cp.cohorts = make(map[string]*httpCohortMeta, len(src.cohorts))
		for k, cm := range src.cohorts {
			if cm == nil {
				continue
			}
			cmCp := &httpCohortMeta{
				count:                cm.count,
				distinctExactPaths:   cm.distinctExactPaths,
				flags:                cm.flags,
				firstExactPath:       cm.firstExactPath,
				hasKeyOrderSig:       cm.hasKeyOrderSig,
				keyOrderSig:          cm.keyOrderSig,
				hasUniformHeaderHost: cm.hasUniformHeaderHost,
				headerHostSig:        cm.headerHostSig,
				minReqTSNano:         cm.minReqTSNano,
				maxReqTSNano:         cm.maxReqTSNano,
				hasZeroReqTS:         cm.hasZeroReqTS,
				hasFirstRespHash:     cm.hasFirstRespHash,
				firstReqBodyHash:     cm.firstReqBodyHash,
				firstRespBodyHash:    cm.firstRespBodyHash,
				lastReqBodyHash:      cm.lastReqBodyHash,
				lastRespBodyHash:     cm.lastRespBodyHash,
				bodyHashesComplete:   cm.bodyHashesComplete,
				loginHashesComplete:  cm.loginHashesComplete,
			}
			if cm.bodyHashesComplete && len(cm.bodyHashes) > 0 {
				cmCp.bodyHashes = make(map[uint64]struct{}, len(cm.bodyHashes))
				for bh := range cm.bodyHashes {
					cmCp.bodyHashes[bh] = struct{}{}
				}
			}
			if cm.loginHashesComplete && len(cm.loginHashes) > 0 {
				cmCp.loginHashes = make(map[uint64]struct{}, len(cm.loginHashes))
				for lh := range cm.loginHashes {
					cmCp.loginHashes[lh] = struct{}{}
				}
			}
			cp.cohorts[k] = cmCp
		}
	} else if src.cohortsComplete {
		cp.cohorts = make(map[string]*httpCohortMeta, 8)
	}
	return cp
}

// MergeWindowMeta implements integrations.MergeableWindowMeta, returning a new
// immutable *httpGlobalPoolMeta combining m with other across two DiskMocks
// stores (per-test + session).
func (m *httpGlobalPoolMeta) MergeWindowMeta(other any) any {
	o, ok := other.(*httpGlobalPoolMeta)
	if !ok || o == nil {
		return cloneHTTPGlobalPoolMeta(m)
	}
	out := cloneHTTPGlobalPoolMeta(m)
	out.hasRedactedURL = out.hasRedactedURL || o.hasRedactedURL
	out.hasAnyURLNoiseOrRedacted = out.hasAnyURLNoiseOrRedacted || o.hasAnyURLNoiseOrRedacted
	out.hasLoginWall = out.hasLoginWall || o.hasLoginWall
	for i := range out.exactSketch {
		sum := int(out.exactSketch[i]) + int(o.exactSketch[i])
		if sum > 255 {
			sum = 255
		}
		out.exactSketch[i] = uint8(sum)
		out.exactConsumeSketch[i] |= o.exactConsumeSketch[i]
	}
	if !out.hostsComplete || !o.hostsComplete {
		out.hostsComplete = false
		out.hosts = nil
	} else {
		for h := range o.hosts {
			if _, exists := out.hosts[h]; !exists {
				if len(out.hosts) >= httpMetaMaxHosts {
					out.hostsComplete = false
					out.hosts = nil
					break
				}
				out.hosts[h] = struct{}{}
			}
		}
	}
	if !out.cohortsComplete || !o.cohortsComplete {
		out.cohortsComplete = false
		out.cohorts = nil
	} else {
		for k, ocm := range o.cohorts {
			if ocm == nil {
				continue
			}
			ecm, exists := out.cohorts[k]
			if !exists {
				if len(out.cohorts) >= httpMetaMaxCohorts {
					out.cohortsComplete = false
					out.cohorts = nil
					break
				}
				cmCp := &httpCohortMeta{
					count:                ocm.count,
					distinctExactPaths:   ocm.distinctExactPaths,
					flags:                ocm.flags,
					firstExactPath:       ocm.firstExactPath,
					hasKeyOrderSig:       ocm.hasKeyOrderSig,
					keyOrderSig:          ocm.keyOrderSig,
					hasUniformHeaderHost: ocm.hasUniformHeaderHost,
					headerHostSig:        ocm.headerHostSig,
					minReqTSNano:         ocm.minReqTSNano,
					maxReqTSNano:         ocm.maxReqTSNano,
					hasZeroReqTS:         ocm.hasZeroReqTS,
					hasFirstRespHash:     ocm.hasFirstRespHash,
					firstReqBodyHash:     ocm.firstReqBodyHash,
					firstRespBodyHash:    ocm.firstRespBodyHash,
					lastReqBodyHash:      ocm.lastReqBodyHash,
					lastRespBodyHash:     ocm.lastRespBodyHash,
					bodyHashesComplete:   ocm.bodyHashesComplete,
					loginHashesComplete:  ocm.loginHashesComplete,
				}
				if ocm.bodyHashesComplete && len(ocm.bodyHashes) > 0 {
					cmCp.bodyHashes = make(map[uint64]struct{}, len(ocm.bodyHashes))
					for bh := range ocm.bodyHashes {
						cmCp.bodyHashes[bh] = struct{}{}
					}
				}
				if ocm.loginHashesComplete && len(ocm.loginHashes) > 0 {
					cmCp.loginHashes = make(map[uint64]struct{}, len(ocm.loginHashes))
					for lh := range ocm.loginHashes {
						cmCp.loginHashes[lh] = struct{}{}
					}
				}
				out.cohorts[k] = cmCp
				continue
			}
			ecm.count += ocm.count
			ecm.flags |= ocm.flags
			if ocm.hasFirstRespHash {
				if !ecm.hasFirstRespHash {
					ecm.hasFirstRespHash = true
					ecm.firstReqBodyHash = ocm.firstReqBodyHash
					ecm.firstRespBodyHash = ocm.firstRespBodyHash
					ecm.lastReqBodyHash = ocm.lastReqBodyHash
					ecm.lastRespBodyHash = ocm.lastRespBodyHash
				} else {
					if (ecm.firstReqBodyHash != ocm.firstReqBodyHash && ecm.firstRespBodyHash == ocm.firstRespBodyHash) ||
						(ecm.lastReqBodyHash != ocm.firstReqBodyHash && ecm.lastRespBodyHash == ocm.firstRespBodyHash) ||
						(ecm.firstReqBodyHash != ocm.lastReqBodyHash && ecm.firstRespBodyHash == ocm.lastRespBodyHash) {
						ecm.flags |= httpCohortHasNonEchoingResp
					}
					ecm.lastReqBodyHash = ocm.lastReqBodyHash
					ecm.lastRespBodyHash = ocm.lastRespBodyHash
				}
			}
			if !ecm.loginHashesComplete || !ocm.loginHashesComplete {
				ecm.loginHashesComplete = false
				ecm.loginHashes = nil
			} else if len(ocm.loginHashes) > 0 {
				if ecm.loginHashes == nil {
					ecm.loginHashes = make(map[uint64]struct{}, len(ocm.loginHashes))
				}
				for lh := range ocm.loginHashes {
					if _, has := ecm.loginHashes[lh]; !has {
						if len(ecm.loginHashes) >= httpMetaMaxLoginHashes {
							ecm.loginHashesComplete = false
							ecm.loginHashes = nil
							break
						}
						ecm.loginHashes[lh] = struct{}{}
					}
				}
			}
			if ecm.hasUniformHeaderHost && (!ocm.hasUniformHeaderHost || ecm.headerHostSig != ocm.headerHostSig) {
				ecm.hasUniformHeaderHost = false
			}
			if ocm.hasZeroReqTS {
				ecm.hasZeroReqTS = true
			}
			if ocm.minReqTSNano > 0 && (ecm.minReqTSNano <= 0 || ocm.minReqTSNano < ecm.minReqTSNano) {
				ecm.minReqTSNano = ocm.minReqTSNano
			}
			if ocm.maxReqTSNano > ecm.maxReqTSNano {
				ecm.maxReqTSNano = ocm.maxReqTSNano
			}
			if ecm.distinctExactPaths >= 2 || ocm.distinctExactPaths >= 2 || ecm.firstExactPath != ocm.firstExactPath {
				ecm.distinctExactPaths = 2
				ecm.firstExactPath = ""
				ecm.bodyHashesComplete = false
				ecm.bodyHashes = nil
			} else if ecm.bodyHashesComplete {
				if !ocm.bodyHashesComplete || (ecm.hasKeyOrderSig && ocm.hasKeyOrderSig && ecm.keyOrderSig != ocm.keyOrderSig) {
					ecm.bodyHashesComplete = false
					ecm.bodyHashes = nil
				} else {
					if !ecm.hasKeyOrderSig && ocm.hasKeyOrderSig {
						ecm.hasKeyOrderSig = true
						ecm.keyOrderSig = ocm.keyOrderSig
					}
					for bh := range ocm.bodyHashes {
						if ecm.bodyHashes == nil {
							ecm.bodyHashes = make(map[uint64]struct{}, len(ocm.bodyHashes))
						}
						if _, has := ecm.bodyHashes[bh]; !has {
							if len(ecm.bodyHashes) >= httpMetaMaxBodyHashes {
								ecm.bodyHashesComplete = false
								ecm.bodyHashes = nil
								break
							}
							ecm.bodyHashes[bh] = struct{}{}
						}
					}
				}
			}
		}
	}
	return out
}

// WithExtraMocks implements integrations.MergeableWindowMeta, returning a new
// immutable *httpGlobalPoolMeta incorporating resident off-disk HTTP mocks.
func (m *httpGlobalPoolMeta) WithExtraMocks(mocks []*models.Mock) any {
	hasHTTP := false
	for _, mk := range mocks {
		if mk != nil && mk.Kind == models.HTTP && mk.Spec.HTTPReq != nil {
			hasHTTP = true
			break
		}
	}
	if !hasHTTP {
		return m
	}
	acc := &httpWindowMetaAccumulator{meta: *cloneHTTPGlobalPoolMeta(m)}
	for _, mk := range mocks {
		acc.Add(mk)
	}
	return &acc.meta
}

func httpGlobalPoolMetaOf(mockDb integrations.MockMemDb) (*httpGlobalPoolMeta, bool) {
	if mockDb == nil || httpCompareBypassFastPaths.Load() {
		return nil, false
	}
	raw := integrations.WindowGlobalPoolMeta(mockDb, models.HTTP)
	if raw == nil {
		return nil, false
	}
	meta, ok := raw.(*httpGlobalPoolMeta)
	return meta, ok && meta != nil
}

// httpSetMayHaveRedactedURL reports whether URL redaction is registered AND
// the staged HTTP set may contain at least one redacted/masked URL recording.
// When DiskMocks' HTTP ingest accumulator confirms zero redacted URLs across
// the entire set, returns false in O(1) even when enterprise registered
// SetURLRedaction globally.
func httpSetMayHaveRedactedURL(mockDb integrations.MockMemDb) bool {
	if !hasURLRedaction() {
		return false
	}
	if meta, ok := httpGlobalPoolMetaOf(mockDb); ok {
		return meta.hasRedactedURL
	}
	return true
}

// httpGlobalPoolHasHost answers in O(1) whether the staged HTTP recorded set
// contains target's hostname when DiskMocks' ingest accumulator tracked all
// HTTP hosts completely.
func httpGlobalPoolHasHost(mockDb integrations.MockMemDb, target destination) (has bool, authoritative bool) {
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok || !meta.hostsComplete {
		return false, false
	}
	h := strings.ToLower(strings.TrimSpace(target.host))
	if h == "" {
		return false, true
	}
	_, exists := meta.hosts[h]
	return exists, true
}

func httpCohortMetaOf(mockDb integrations.MockMemDb, key string) *httpCohortMeta {
	if key == "" {
		return nil
	}
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok || !meta.cohortsComplete {
		return nil
	}
	return meta.cohorts[key]
}

// httpCoarseKeyFromWindowKey maps an exact ("P\x00..."), coarse ("I\x00..."),
// or exact-body ("B\x00...") HTTP window key to its coarse cohort key in
// httpGlobalPoolMeta.cohorts.
func httpCoarseKeyFromWindowKey(key string) string {
	switch {
	case strings.HasPrefix(key, httpWindowCoarsePrefix):
		return key
	case strings.HasPrefix(key, httpWindowExactPrefix):
		rest := strings.TrimPrefix(key[len(httpWindowExactPrefix):], "p")
		if sp := strings.IndexByte(rest, ' '); sp > 0 && sp+1 < len(rest) {
			return httpWindowCoarseKey(rest[:sp], rest[sp+1:])
		}
	case strings.HasPrefix(key, httpWindowExactBodyPrefix):
		rest := key[len(httpWindowExactBodyPrefix):]
		if nul := strings.IndexByte(rest, '\x00'); nul > 0 {
			rest = rest[:nul]
		}
		rest = strings.TrimPrefix(rest, "p")
		if sp := strings.IndexByte(rest, ' '); sp > 0 && sp+1 < len(rest) {
			return httpWindowCoarseKey(rest[:sp], rest[sp+1:])
		}
	}
	return ""
}

// httpCohortContainsLiveLogin reports in O(1) whether any normalized login-wall
// header value on the live request appears in the cohort's recorded 64-bit hash
// summary. When authoritative is true and contains is false, no recording in
// the cohort can match the live login value (e.g. a freshly renewed bearer JWT,
// AWS SigV4 signature, or a cohort whose recorded login tokens were masked), so
// giant stream matching can stop at the first fit instead of decoding the
// entire cohort.
func httpCohortContainsLiveLogin(mockDb integrations.MockMemDb, coarseKey string, liveH map[string]string) (contains bool, authoritative bool) {
	cm := httpCohortMetaOf(mockDb, coarseKey)
	if cm == nil || !cm.loginHashesComplete {
		return false, false
	}
	for lk, lv := range liveH {
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		if ln := models.NormalizeLoginWallValue(lk, lv); ln != "" {
			if _, ok := cm.loginHashes[httpLoginValHash(lk, ln)]; ok {
				return true, true
			}
		}
	}
	return false, true
}

// liveHasSigV4Authorization reports whether liveH carries a freshly signed
// AWS SigV4 Authorization header (which is unique per request timestamp/nonce).
func liveHasSigV4Authorization(liveH map[string]string) bool {
	auth := strings.TrimSpace(liveH["authorization"])
	return len(auth) > len("aws4-hmac-sha256 ") && strings.EqualFold(auth[:len("aws4-hmac-sha256 ")], "aws4-hmac-sha256 ")
}

// httpCohortSingleOrNoLogin reports whether the cohort metadata is complete and
// contains at most one distinct recorded normalized login-wall value.
func httpCohortSingleOrNoLogin(mockDb integrations.MockMemDb, coarseKey string) bool {
	cm := httpCohortMetaOf(mockDb, coarseKey)
	return cm != nil && cm.loginHashesComplete && len(cm.loginHashes) <= 1
}

// httpCohortConsumeModeHomogeneous reports whether every window key's coarse
// cohort is provably homogeneous in ConsumeMode (all ConsumeCursorSaturate OR
// zero ConsumeCursorSaturate). Deferring spent mocks in mergeHTTPGiantChunks
// is safe only on homogeneous cohorts; on mixed ConsumeCursorSaturate +
// ConsumeReuse cohorts, deferring a spent ConsumeCursorSaturate mock ahead of
// an unspent ConsumeReuse mock causes streamExactBody to pick the ConsumeReuse
// mock instead of entering resolveGiantLaxCursor.
func httpCohortConsumeModeHomogeneous(mockDb integrations.MockMemDb, keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	meta, hasMeta := httpGlobalPoolMetaOf(mockDb)
	for _, k := range keys {
		ck := httpCoarseKeyFromWindowKey(k)
		cm := httpCohortMetaOf(mockDb, ck)
		if cm == nil {
			return false
		}
		hasSat := (cm.flags & httpCohortHasConsumeSaturate) != 0
		hasNonSat := (cm.flags & httpCohortHasConsumeNonSaturate) != 0
		if hasSat && hasNonSat {
			// When a coarse route mixes ConsumeModes across distinct exact paths
			// (e.g. GET /own/1500001 ConsumeCursorSaturate vs GET /own/1000002
			// ConsumeReuse), check the conservative per-exact-key sketch so an
			// exact-path cohort that is itself homogeneous still qualifies.
			if hasMeta && meta != nil && strings.HasPrefix(k, httpWindowExactPrefix) {
				eh := fnv.New64a()
				_, _ = eh.Write([]byte(k))
				bits := meta.exactConsumeSketch[eh.Sum64()&4095]
				if bits != 0 && (bits&3) != 3 {
					continue
				}
			}
			return false
		}
	}
	return true
}

// httpGapExactBodyDefinitelyAbsent reports in O(1) whether an outside-of-test
// gap call on a giant exact-path write cohort (e.g. POST /v1/orders) is
// provably absent from every recording in that cohort (zero clocks, zero
// noise/redacted URLs, zero login/receipt mocks, and canonical body hash not
// present in any recorded body of that cohort).
func httpGapExactBodyDefinitelyAbsent(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string, bodyNoiseEmpty bool) bool {
	if input == nil || input.url == nil || mockDb == nil || !isOutsideCallInGap(mockDb) {
		return false
	}
	if envrewrite.Active(ctx) || len(urlNoise) > 0 || !bodyNoiseEmpty || httpSetMayHaveRedactedURL(mockDb) {
		return false
	}
	if requestHasClockDateOrTime(input) || requestHasOutsideLoginOrEphemeralKey(input) || requestHasAppMintedIDToken(input) {
		return false
	}
	em := httpCohortMetaOf(mockDb, httpWindowCoarseKey(input.method, input.url.Path))
	if em == nil || em.distinctExactPaths != 1 || em.firstExactPath != normalizeExactPath(input.url.Path) || !em.bodyHashesComplete {
		return false
	}
	if (em.flags & (httpCohortHasClock | httpCohortHasNoiseOrRedacted | httpCohortHasDataFreeOrLogin)) != 0 {
		return false
	}
	bh, kSig, okBH := canonicalPlainBodyHash(input.body)
	if !okBH || !em.hasKeyOrderSig || em.keyOrderSig != kSig {
		return false
	}
	_, exists := em.bodyHashes[bh]
	return !exists
}

// httpPlainBodyProvablyAbsentInSet reports in O(1) whether NO HTTP recording
// anywhere in mockDb's staged set can satisfy strictFitsMock(ctx, input, live,
// m, n). Used by notOwnedRecordingBefore to avoid scanning thousands of
// off-heap disk mocks on every refusal when the live plain JSON write body is
// provably absent from every recording in the set.
func httpPlainBodyProvablyAbsentInSet(ctx context.Context, mockDb integrations.MockMemDb, input *req, n strictNoise) bool {
	if httpCompareBypassFastPaths.Load() || input == nil || input.url == nil || len(input.body) == 0 || mockDb == nil {
		return false
	}
	if envrewrite.Active(ctx) || len(n.url) > 0 || !n.body.Empty() || n.loose() || n.sources != nil || httpSetMayHaveRedactedURL(mockDb) {
		return false
	}
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok || !meta.cohortsComplete || meta.hasRedactedURL || meta.hasAnyURLNoiseOrRedacted {
		return false
	}
	em := meta.cohorts[httpWindowCoarseKey(input.method, input.url.Path)]
	if em == nil {
		return true
	}
	if !em.bodyHashesComplete || em.distinctExactPaths != 1 || em.firstExactPath != normalizeExactPath(input.url.Path) {
		return false
	}
	if (em.flags & (httpCohortHasClock | httpCohortHasNoiseOrRedacted)) != 0 {
		return false
	}
	bh, kSig, okBH := canonicalPlainBodyHash(input.body)
	if !okBH || !em.hasKeyOrderSig || em.keyOrderSig != kSig {
		return false
	}
	_, exists := em.bodyHashes[bh]
	return !exists
}

// httpCohortSpansSinglePause reports whether 100% of recordings in em carry
// valid non-zero ReqTimestampMock values, have no explicit test owner, and
// fall strictly inside a single pause gap (zero overlap with any test window).
func httpCohortSpansSinglePause(mockDb integrations.MockMemDb, em *httpCohortMeta) bool {
	if em == nil || em.hasZeroReqTS || em.minReqTSNano <= 0 || em.maxReqTSNano <= 0 || em.minReqTSNano > em.maxReqTSNano {
		return false
	}
	if (em.flags & httpCohortHasExplicitTestOwner) != 0 {
		return false
	}
	sched := integrations.RecordedWindowScheduleOf(mockDb)
	if sched == nil || sched.Len() == 0 {
		return true
	}
	minT := time.Unix(0, em.minReqTSNano)
	maxT := time.Unix(0, em.maxReqTSNano)
	n := sched.Len()
	for i := 0; i < n; i++ {
		w := sched.Window(i)
		if !w.End.Before(minT) && !w.Start.After(maxT) {
			return false
		}
		if w.End.Before(minT) && i+1 < n && sched.Window(i+1).Start.After(maxT) {
			return true
		}
	}
	return maxT.Before(sched.Window(0).Start) || minT.After(sched.Window(n-1).End)
}

// httpGiantPlainWriteBodyAbsentInHomogeneousCohort reports whether a giant
// write cohort was inspected 100% completely at DiskMocks ingest time
// (bodyHashesComplete == true, zero clocks/noise/redaction/data-free/login/
// body-dynamic hints/explicit test owners, single exact path, uniform
// host+headers+query+status, single JSON key-order+scalar-type signature) AND
// input's canonical plain body hash is provably absent from every recording in
// the cohort. A cut-off cohort (bodyHashesComplete == false) NEVER returns
// true here.
func httpGiantPlainWriteBodyAbsentInHomogeneousCohort(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	coarseWinKey string,
	urlNoise []string,
	bodyNoiseEmpty bool,
) bool {
	if httpCompareBypassFastPaths.Load() || input == nil || input.url == nil || mockDb == nil || len(input.body) == 0 {
		return false
	}
	if !isNarrowOutsideHTTPWrite(input) {
		return false
	}
	if envrewrite.Active(ctx) || len(urlNoise) > 0 || !bodyNoiseEmpty || httpSetMayHaveRedactedURL(mockDb) {
		return false
	}
	if requestHasClockDateOrTime(input) || requestHasOutsideLoginOrEphemeralKey(input) || requestHasAppMintedIDToken(input) {
		return false
	}
	if httpBodyHasDynamicHintFast(string(input.body)) {
		return false
	}
	if coarseWinKey == "" {
		coarseWinKey = httpWindowCoarseKey(input.method, input.url.Path)
	}
	em := httpCohortMetaOf(mockDb, coarseWinKey)
	if em == nil || !em.bodyHashesComplete || !em.hasUniformHeaderHost ||
		em.distinctExactPaths != 1 || em.firstExactPath != normalizeExactPath(input.url.Path) {
		return false
	}
	if (em.flags & (httpCohortHasClock | httpCohortHasNoiseOrRedacted | httpCohortHasDataFreeOrLogin | httpCohortHasBodyDynamicHint | httpCohortHasExplicitTestOwner | httpCohortHasNonEchoingResp)) != 0 {
		return false
	}
	bh, kSig, okBH := canonicalPlainBodyHash(input.body)
	if !okBH || !em.hasKeyOrderSig || em.keyOrderSig != kSig {
		return false
	}
	_, exists := em.bodyHashes[bh]
	return !exists
}

// httpExactPathCohortSmallOrZero reports whether the exact (method, path)
// plus matching learned-path cohort in DiskMocks has at most 64 recordings
// (including 0 for unknown paths or unseen IDs), making direct
// RangeRecordedSetByKeys O(1) with zero full-set snapshot build.
func httpExactPathCohortSmallOrZero(mockDb integrations.MockMemDb, method, path string) bool {
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok {
		return false
	}
	eh := fnv.New64a()
	_, _ = eh.Write([]byte(httpWindowExactKey(method, path)))
	exactCount := int(meta.exactSketch[eh.Sum64()&4095])
	if exactCount > 64 {
		return false
	}
	lh := fnv.New64a()
	_, _ = lh.Write([]byte(requestKeyLearned(method, len(pathSegments(path)))))
	learnedCount := int(meta.exactSketch[lh.Sum64()&4095])
	return exactCount+learnedCount <= 64
}

func init() {
	integrations.RegisterWindowKeyExtractor(models.HTTP, extractHTTPWindowKeys)
	integrations.RegisterWindowIngestAccumulator(models.HTTP, func() integrations.WindowIngestAccumulator {
		return newHTTPWindowMetaAccumulator()
	})
}

func httpWindowExactKey(method, path string) string {
	return httpWindowExactPrefix + pathKey(method, path)
}

func httpWindowCoarseKey(method, path string) string {
	return httpWindowCoarsePrefix + idKey(method, foldHTTPWindowISOTimestamps(path))
}

func foldHTTPWindowISOTimestamps(path string) string {
	if !strings.ContainsAny(path, "Tt ") || !strings.ContainsRune(path, ':') {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	last := 0
	for i := 0; i < len(path); {
		if n, ok := matchWindowISOTimestampAt(path, i); ok {
			b.WriteString(path[last:i])
			b.WriteString("2000-01-01")
			i += n
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return path
	}
	b.WriteString(path[last:])
	return b.String()
}

func matchWindowISOTimestampAt(seg string, i int) (int, bool) {
	if i > 0 {
		p := seg[i-1]
		if (p >= 'a' && p <= 'z') || (p >= 'A' && p <= 'Z') || (p >= '0' && p <= '9') {
			return 0, false
		}
	}
	rem := seg[i:]
	if len(rem) < 19 || rem[4] != '-' || rem[7] != '-' || (rem[10] != 'T' && rem[10] != 't' && rem[10] != ' ') || rem[13] != ':' || rem[16] != ':' {
		return 0, false
	}
	for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
		if rem[idx] < '0' || rem[idx] > '9' {
			return 0, false
		}
	}
	pos := 19
	if pos < len(rem) && rem[pos] == '.' {
		fracStart := pos + 1
		fracEnd := fracStart
		for fracEnd < len(rem) && fracEnd-fracStart < 9 && rem[fracEnd] >= '0' && rem[fracEnd] <= '9' {
			fracEnd++
		}
		if fracEnd == fracStart {
			return 0, false
		}
		pos = fracEnd
	}
	if pos < len(rem) {
		switch rem[pos] {
		case 'Z', 'z':
			pos++
		case '+', '-':
			if pos+5 < len(rem) && rem[pos+3] == ':' {
				pos += 6
			} else if pos+4 < len(rem) {
				pos += 5
			}
		}
	}
	if pos < len(rem) {
		c := rem[pos]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return 0, false
		}
	}
	return pos, true
}

func httpWindowExactBodyKey(method, path, body string) string {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return ""
	}
	sum := sha256.Sum256([]byte(body))
	return httpWindowExactBodyPrefix + pathKey(method, path) + "\x00" + hex.EncodeToString(sum[:16])
}

func httpWindowExactBodyKeyBytes(method, path string, body []byte) string {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return ""
	}
	sum := sha256.Sum256(body)
	return httpWindowExactBodyPrefix + pathKey(method, path) + "\x00" + hex.EncodeToString(sum[:16])
}

func httpWindowKeysFor(method, path string) []string {
	exact := httpWindowExactKey(method, path)
	coarse := httpWindowCoarseKey(method, path)
	if exact == coarse {
		return []string{exact}
	}
	return []string{exact, coarse}
}

func httpWindowKeysForWithBody(method, path, body string) []string {
	keys := httpWindowKeysFor(method, path)
	if bk := httpWindowExactBodyKey(method, path, body); bk != "" {
		keys = append(keys, bk)
	}
	return keys
}

func httpWindowKeysForWithBodyBytes(method, path string, body []byte) []string {
	keys := httpWindowKeysFor(method, path)
	if bk := httpWindowExactBodyKeyBytes(method, path, body); bk != "" {
		keys = append(keys, bk)
	}
	return keys
}

func splitHTTPWindowKeys(keys []string) (exactKey, coarseKey, bodyKey string) {
	for _, k := range keys {
		switch {
		case strings.HasPrefix(k, httpWindowExactPrefix):
			exactKey = k
		case strings.HasPrefix(k, httpWindowCoarsePrefix):
			coarseKey = k
		case strings.HasPrefix(k, httpWindowExactBodyPrefix):
			bodyKey = k
		}
	}
	if coarseKey == "" {
		coarseKey = exactKey
	}
	return exactKey, coarseKey, bodyKey
}

var httpNarrowProbeDisabled atomic.Bool

func httpWindowIsDateLike(v string) bool {
	if len(v) == 10 && v[4] == '-' && v[7] == '-' {
		for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
			if v[i] < '0' || v[i] > '9' {
				return false
			}
		}
		return true
	}
	if len(v) >= 19 {
		if _, ok := matchWindowISOTimestampAt(v, 0); ok {
			return true
		}
	}
	return false
}

func httpDecodeJSONObject(body []byte) (map[string]any, bool) {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return nil, false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || len(doc) == 0 {
		return nil, false
	}
	return doc, true
}

func httpExtractJSONFieldKeys(exactKey string, doc map[string]any) ([]string, map[string]string, map[string]struct{}) {
	if exactKey == "" || len(doc) == 0 {
		return nil, nil, nil
	}
	var out []string
	var keyToPath map[string]string
	var covered map[string]struct{}
	var walk func(prefix string, obj map[string]any, depth int)
	walk = func(prefix string, obj map[string]any, depth int) {
		if depth > 2 || len(out) >= httpWindowMaxFieldKeys {
			return
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(out) >= httpWindowMaxFieldKeys {
				return
			}
			full := k
			if prefix != "" {
				full = prefix + "." + k
			}
			switch v := obj[k].(type) {
			case string:
				sv := strings.TrimSpace(v)
				if len(sv) >= httpWindowMinFieldValLen && len(sv) <= httpWindowMaxFieldValLen {
					fk := httpWindowFieldPrefix + exactKey + "\x00" + full + "\x00" + sv
					out = append(out, fk)
					if covered == nil {
						covered = make(map[string]struct{}, 4)
						keyToPath = make(map[string]string, 4)
					}
					covered[full] = struct{}{}
					keyToPath[fk] = full
				}
			case json.Number:
				sv := v.String()
				if len(sv) >= httpWindowMinFieldValLen && len(sv) <= httpWindowMaxFieldValLen {
					fk := httpWindowFieldPrefix + exactKey + "\x00" + full + "\x00" + sv
					out = append(out, fk)
					if covered == nil {
						covered = make(map[string]struct{}, 4)
						keyToPath = make(map[string]string, 4)
					}
					covered[full] = struct{}{}
					keyToPath[fk] = full
				}
			case map[string]any:
				if depth < 2 {
					walk(full, v, depth+1)
				}
			}
		}
	}
	walk("", doc, 1)
	return out, keyToPath, covered
}

// httpWindowJSONFieldKeys extracts up to httpWindowMaxFieldKeys identifying
// scalar JSON field keys ("F\x00<exactKey>\x00<field>\x00<value>") from a JSON
// object body (up to depth 2), including date/timestamp strings (6..128 bytes)
// while skipping trivial short/oversized values. These keys are indexed at
// DiskMocks.Add time in compactKeyIndex (zero Go pointers) so giant cohorts
// (such as 3,300+ start recordings sharing one route where request_id and/or
// date change while customer stays recorded) resolve in ~1 disk load instead
// of streaming the full cohort.
func httpWindowJSONFieldKeys(exactKey string, body []byte) []string {
	if exactKey == "" {
		return nil
	}
	doc, ok := httpDecodeJSONObject(body)
	if !ok {
		return nil
	}
	keys, _, _ := httpExtractJSONFieldKeys(exactKey, doc)
	return keys
}

type httpNarrowPlan struct {
	exactKey        string
	narrowKey       string
	narrowKeys      []string
	narrowTotal     int
	narrowKeyToPath map[string]string
	narrowKeyToVal  map[string]string
	liveDoc         map[string]any
	presentLiveKeys map[string]struct{}
	presentPaths    map[string]struct{}
	wideKeys        map[string]struct{}
	widePaths       map[string]struct{}
	coveredPaths    map[string]struct{}
}

// httpBuildNarrowPlan probes every indexed live JSON scalar field key against
// the compact in-memory window key index (zero disk body reads). It records
// ALL live field keys with >=1 indexed entry (even when >64), tracks all narrow
// keys in [1, 64] (for safe strong-owner union when a weak counter collides),
// and picks the narrowest key in [1, 64]. Fails closed (nil) when disabled,
// non-JSON, no key qualifies, or the compact key index overflowed.
func httpBuildNarrowPlan(mockDb integrations.MockMemDb, exactKey string, body []byte) *httpNarrowPlan {
	if httpNarrowProbeDisabled.Load() || exactKey == "" {
		return nil
	}
	doc, ok := httpDecodeJSONObject(body)
	if !ok {
		return nil
	}
	fkeys, keyToPath, covered := httpExtractJSONFieldKeys(exactKey, doc)
	if len(fkeys) == 0 {
		return nil
	}
	const maxNarrow = 64
	bestKey, present, okSel := integrations.SelectNarrowWindowKeys(mockDb, models.HTTP, fkeys, maxNarrow)
	if !okSel {
		return nil
	}
	presentPaths := make(map[string]struct{}, len(present))
	var (
		narrowKeys      []string
		narrowTotal     int
		narrowKeyToPath map[string]string
		narrowKeyToVal  map[string]string
		wideKeys        map[string]struct{}
		widePaths       map[string]struct{}
	)
	for _, k := range fkeys {
		if _, isPres := present[k]; !isPres {
			continue
		}
		p := keyToPath[k]
		if p != "" {
			presentPaths[p] = struct{}{}
		}
		cnt, okCnt := integrations.WindowKeyIndexCount(mockDb, models.HTTP, k)
		if okCnt && cnt >= 1 && cnt <= maxNarrow {
			narrowKeys = append(narrowKeys, k)
			narrowTotal += cnt
			if narrowKeyToPath == nil {
				narrowKeyToPath = make(map[string]string, 4)
				narrowKeyToVal = make(map[string]string, 4)
			}
			narrowKeyToPath[k] = p
			if idx := strings.LastIndexByte(k, 0); idx >= 0 && idx+1 < len(k) {
				narrowKeyToVal[k] = k[idx+1:]
			}
		} else {
			if wideKeys == nil {
				wideKeys = make(map[string]struct{}, 4)
				widePaths = make(map[string]struct{}, 4)
			}
			wideKeys[k] = struct{}{}
			if p != "" {
				widePaths[p] = struct{}{}
			}
		}
	}
	return &httpNarrowPlan{
		exactKey:        exactKey,
		narrowKey:       bestKey,
		narrowKeys:      narrowKeys,
		narrowTotal:     narrowTotal,
		narrowKeyToPath: narrowKeyToPath,
		narrowKeyToVal:  narrowKeyToVal,
		liveDoc:         doc,
		presentLiveKeys: present,
		presentPaths:    presentPaths,
		wideKeys:        wideKeys,
		widePaths:       widePaths,
		coveredPaths:    covered,
	}
}

func httpJSONValueEqual(a, b any) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		return ok && av.String() == bv.String()
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !httpJSONValueEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			rv, exists := bv[k]
			if !exists || !httpJSONValueEqual(v, rv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func httpJSONUncoveredEqual(prefix string, liveMap, recMap map[string]any, covered, present map[string]struct{}) bool {
	if len(liveMap) != len(recMap) {
		return false
	}
	for k, lv := range liveMap {
		rv, exists := recMap[k]
		if !exists {
			return false
		}
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		if _, isCovered := covered[full]; isCovered {
			if _, isPresent := present[full]; isPresent {
				if !httpJSONValueEqual(lv, rv) {
					return false
				}
				continue
			}
			switch lvT := lv.(type) {
			case string:
				rvT, ok := rv.(string)
				if !ok {
					return false
				}
				rsv := strings.TrimSpace(rvT)
				if len(rsv) < httpWindowMinFieldValLen || len(rsv) > httpWindowMaxFieldValLen {
					return false
				}
				if httpWindowIsDateLike(strings.TrimSpace(lvT)) != httpWindowIsDateLike(rsv) {
					return false
				}
			case json.Number:
				rvN, ok := rv.(json.Number)
				if !ok {
					return false
				}
				rsv := rvN.String()
				if len(rsv) < httpWindowMinFieldValLen || len(rsv) > httpWindowMaxFieldValLen {
					return false
				}
			default:
				return false
			}
			continue
		}
		if lm, okL := lv.(map[string]any); okL {
			rm, okR := rv.(map[string]any)
			if !okR || !httpJSONUncoveredEqual(full, lm, rm, covered, present) {
				return false
			}
			continue
		}
		if !httpJSONValueEqual(lv, rv) {
			return false
		}
	}
	return true
}

// matches verifies BEFORE scoring/claiming that mk holds EVERY live field value
// present in the index AND differs in no field the index does not cover
// (arrays, depth > 2, fields past httpWindowMaxFieldKeys, short/long strings,
// booleans, nulls, or dates/timestamps). Otherwise the caller falls back to the
// full path.
func (p *httpNarrowPlan) matches(mk *models.Mock) bool {
	if p == nil || mk == nil || mk.Spec.HTTPReq == nil {
		return false
	}
	recDoc, ok := httpDecodeJSONObject([]byte(mk.Spec.HTTPReq.Body))
	if !ok {
		return false
	}
	recKeys, _, _ := httpExtractJSONFieldKeys(p.exactKey, recDoc)
	if len(recKeys) < len(p.presentLiveKeys) {
		return false
	}
	recSet := make(map[string]struct{}, len(recKeys))
	for _, rk := range recKeys {
		recSet[rk] = struct{}{}
	}
	for lk := range p.presentLiveKeys {
		if _, has := recSet[lk]; !has {
			return false
		}
	}
	return httpJSONUncoveredEqual("", p.liveDoc, recDoc, p.coveredPaths, p.presentPaths)
}

// matchesUnion verifies that mk has the exact same JSON keyset as p.liveDoc,
// holds EVERY wide (>64) live key, and differs in no uncovered JSON field
// (arrays, depth > 2, fields past httpWindowMaxFieldKeys, short/long strings,
// booleans, nulls, or dates/timestamps), allowing differences only on the
// colliding narrow scalar keys (<=64) and absent covered keys (with matching
// JSON type, date-likeness, and indexed length bounds).
func (p *httpNarrowPlan) matchesUnion(mk *models.Mock) bool {
	if p == nil || mk == nil || mk.Spec.HTTPReq == nil {
		return false
	}
	recDoc, ok := httpDecodeJSONObject([]byte(mk.Spec.HTTPReq.Body))
	if !ok {
		return false
	}
	if len(p.wideKeys) > 0 {
		recKeys, _, _ := httpExtractJSONFieldKeys(p.exactKey, recDoc)
		if len(recKeys) < len(p.wideKeys) {
			return false
		}
		recSet := make(map[string]struct{}, len(recKeys))
		for _, rk := range recKeys {
			recSet[rk] = struct{}{}
		}
		for wk := range p.wideKeys {
			if _, has := recSet[wk]; !has {
				return false
			}
		}
	}
	return httpJSONUncoveredEqual("", p.liveDoc, recDoc, p.coveredPaths, p.widePaths)
}

func (p *httpNarrowPlan) holdsAllKeys(mk *models.Mock, reqKeys []string) bool {
	if len(reqKeys) == 0 {
		return true
	}
	if mk == nil || mk.Spec.HTTPReq == nil {
		return false
	}
	recKeys := httpWindowJSONFieldKeys(p.exactKey, []byte(mk.Spec.HTTPReq.Body))
	if len(recKeys) < len(reqKeys) {
		return false
	}
	recSet := make(map[string]struct{}, len(recKeys))
	for _, rk := range recKeys {
		recSet[rk] = struct{}{}
	}
	for _, rk := range reqKeys {
		if _, has := recSet[rk]; !has {
			return false
		}
	}
	return true
}

func httpMockHasAnyNarrowKey(m *models.Mock, exactKey string, narrowKeys []string, narrowVals []string) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	body := m.Spec.HTTPReq.Body
	if !strings.ContainsRune(body, '\\') {
		anyVal := false
		for _, nv := range narrowVals {
			if nv == "" || strings.Contains(body, nv) {
				anyVal = true
				break
			}
		}
		if !anyVal {
			return false
		}
	}
	method, path, ok := indexedRequest(m)
	if !ok || httpWindowExactKey(method, path) != exactKey {
		return false
	}
	fkeys := httpWindowJSONFieldKeys(exactKey, []byte(body))
	for _, fk := range fkeys {
		for _, nk := range narrowKeys {
			if fk == nk {
				return true
			}
		}
	}
	return false
}

type httpPreloadedNarrowKey struct{}
type httpNarrowAbortedKey struct{}

type httpPreloadedNarrow struct {
	narrowKeys []string
	cands      []*models.Mock
}

func httpMockHasNarrowKey(m *models.Mock, exactKey, narrowKey, narrowVal string) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	body := m.Spec.HTTPReq.Body
	if narrowVal != "" && !strings.ContainsRune(body, '\\') && !strings.Contains(body, narrowVal) {
		return false
	}
	method, path, ok := indexedRequest(m)
	if !ok || httpWindowExactKey(method, path) != exactKey {
		return false
	}
	for _, fk := range httpWindowJSONFieldKeys(exactKey, []byte(m.Spec.HTTPReq.Body)) {
		if fk == narrowKey {
			return true
		}
	}
	return false
}

// loadVerifiedHTTPNarrowCands loads the <=64 candidates under plan.narrowKey
// once and verifies plan.matches on EVERY candidate belonging to plan.narrowKey
// (both off-heap and resident). When a single-key check fails only because two
// or more narrow keys (<=64 total) collide across different recordings (e.g. a
// weak call_no/request_id counter colliding while a strong owner UUID identifies
// the recording on an outside write), it loads the union of all narrow keys
// once and accepts ONLY when every union candidate satisfies plan.matchesUnion
// (identical wide keys + uncovered fields + host) and at least one unused
// candidate holds every strong narrow owner key. Otherwise it returns (nil,
// nil, false) so the caller executes the exact unmodified full/ShapeBucketIndex
// path.
func loadVerifiedHTTPNarrowCands(ctx context.Context, mockDb integrations.MockMemDb, perTestMocks []*models.Mock, input *req, plan *httpNarrowPlan) ([]string, []*models.Mock, bool) {
	if plan == nil || plan.narrowKey == "" {
		return nil, nil, false
	}
	narrowVal := ""
	if idx := strings.LastIndexByte(plan.narrowKey, 0); idx >= 0 && idx+1 < len(plan.narrowKey) {
		narrowVal = plan.narrowKey[idx+1:]
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return nil, nil, false
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return nil, nil, false
	}
	if otPool, _, ok := integrations.OutsideTestPool(mockDb, models.HTTP); ok && len(otPool) > 0 {
		resSession = otPool
	}
	trySingle := func() ([]*models.Mock, bool) {
		var narrowPerTest []*models.Mock
		for _, m := range perTestMocks {
			if !httpMockHasNarrowKey(m, plan.exactKey, plan.narrowKey, narrowVal) {
				continue
			}
			if !plan.matches(m) {
				return nil, false
			}
			narrowPerTest = append(narrowPerTest, m)
		}
		var narrowRes []*models.Mock
		seenRes := make(map[*models.Mock]struct{}, len(startup)+len(resSession))
		for _, list := range [][]*models.Mock{startup, resSession} {
			for _, m := range list {
				if m == nil {
					continue
				}
				if _, dup := seenRes[m]; dup {
					continue
				}
				seenRes[m] = struct{}{}
				if !httpMockHasNarrowKey(m, plan.exactKey, plan.narrowKey, narrowVal) {
					continue
				}
				if !plan.matches(m) {
					return nil, false
				}
				narrowRes = append(narrowRes, m)
			}
		}
		var cands []*models.Mock
		allMatch := true
		sErr := mergeHTTPGiantChunksWithDeferResidentCtx(ctx, mockDb, narrowPerTest, narrowRes, true, []string{plan.narrowKey}, 64, nil, func(raw []*models.Mock) bool {
			for _, m := range raw {
				if m == nil {
					continue
				}
				if !plan.matches(m) {
					allMatch = false
					return false
				}
				cands = append(cands, m)
			}
			return true
		})
		if sErr != nil || !allMatch || len(cands) == 0 {
			return nil, false
		}
		return cands, true
	}
	if cands, ok := trySingle(); ok {
		return []string{plan.narrowKey}, cands, true
	}
	// Multi-key narrow union fallback for colliding weak counters beside a
	// strong owner field (e.g. call_no/request_id colliding while customer UUID
	// has 1..64 recordings): safe on both outside writes and read-like POSTs
	// with outside-pause guard because strong owner fields identify the
	// recording and the union contains 100% of recordings in the entire set
	// holding any narrow key, while every union member matches all wide (>64)
	// keys and uncovered fields (and any union miss falls back to the full
	// cohort).
	if len(plan.narrowKeys) < 2 || plan.narrowTotal > 64 || input == nil ||
		!hasOutsideGuardPhaseInfo(mockDb) ||
		liveHasOutsideLoginHeader(input.header) {
		return nil, nil, false
	}
	if maxBoot, known := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.HTTP, plan.exactKey); !known || maxBoot > 0 {
		return nil, nil, false
	}
	var strongNarrowKeys []string
	narrowVals := make([]string, len(plan.narrowKeys))
	for i, nk := range plan.narrowKeys {
		v := plan.narrowKeyToVal[nk]
		narrowVals[i] = v
		if integrations.IsStrongOutsideFieldValue(v) {
			strongNarrowKeys = append(strongNarrowKeys, nk)
		}
	}
	if len(strongNarrowKeys) == 0 {
		return nil, nil, false
	}
	var narrowPerTest []*models.Mock
	for _, m := range perTestMocks {
		if !httpMockHasAnyNarrowKey(m, plan.exactKey, plan.narrowKeys, narrowVals) {
			continue
		}
		if !plan.matchesUnion(m) {
			return nil, nil, false
		}
		narrowPerTest = append(narrowPerTest, m)
	}
	var narrowRes []*models.Mock
	seenRes := make(map[*models.Mock]struct{}, len(startup)+len(resSession))
	for _, list := range [][]*models.Mock{startup, resSession} {
		for _, m := range list {
			if m == nil {
				continue
			}
			if _, dup := seenRes[m]; dup {
				continue
			}
			seenRes[m] = struct{}{}
			if !httpMockHasAnyNarrowKey(m, plan.exactKey, plan.narrowKeys, narrowVals) {
				continue
			}
			if !plan.matchesUnion(m) {
				return nil, nil, false
			}
			narrowRes = append(narrowRes, m)
		}
	}
	liveHost := strings.TrimSpace(input.header.Get("Host"))
	if liveHost == "" && input.url != nil {
		liveHost = strings.TrimSpace(input.url.Host)
	}
	isUsed := outsideUsedOf(mockDb)
	var cands []*models.Mock
	seenCand := make(map[string]struct{}, plan.narrowTotal)
	allMatch := true
	hasUnusedStrong := false
	sErr := mergeHTTPGiantChunksWithDeferResidentCtx(ctx, mockDb, narrowPerTest, narrowRes, true, plan.narrowKeys, 64, nil, func(raw []*models.Mock) bool {
		for _, m := range raw {
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seenCand[m.Name]; dup {
					continue
				}
				seenCand[m.Name] = struct{}{}
			}
			if liveHost != "" && m.Spec.HTTPReq != nil {
				if mh := strings.TrimSpace(m.Spec.HTTPReq.Header["Host"]); mh != "" && !strings.EqualFold(mh, liveHost) {
					allMatch = false
					return false
				}
			}
			if !plan.matchesUnion(m) {
				allMatch = false
				return false
			}
			if !hasUnusedStrong && (isUsed == nil || !isUsed(m.Name)) && plan.holdsAllKeys(m, strongNarrowKeys) {
				hasUnusedStrong = true
			}
			cands = append(cands, m)
		}
		return true
	})
	if sErr != nil || !allMatch || !hasUnusedStrong || len(cands) == 0 {
		return nil, nil, false
	}
	return plan.narrowKeys, cands, true
}

// extractHTTPWindowKeys classifies an HTTP/1 mock for Pass-2 unfiltered disk
// windowing. Mocks carrying variables, learned URL places, OpenAtStop
// faults, Expect: 100-continue refusals, type:config (including recordOne
// passthrough mocks), unparseable URLs, or registered models.RegisterWindowPin
// predicates (such as enterprise SQS mocks) stay permanently pinned resident.
//
// All other HTTP/1 mocks are indexed under BOTH exact pathKey(method, path)
// and coarse idKey(method, path) from lax_keyed.go (grouping dynamic ID
// segments like /orders/123 and /orders/456 together while keeping exact-path
// cohorts small even when a coarse dynamic template exceeds 4,096 mocks).
func extractHTTPWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, true, 0
	}
	if m.Spec.Metadata["type"] == "config" {
		return nil, true, 0
	}
	if hasVariables(m) || learnsURLPath(m) || isOpenAtStop(m) || isExpectContinueRefused(m) || pathHasRedactedSegment(m) {
		return nil, true, 0
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		return nil, true, 0
	}
	keys := httpWindowKeysForWithBody(method, path, m.Spec.HTTPReq.Body)
	if len(m.Spec.HTTPReq.Body) > 0 && len(keys) > 0 {
		if fkeys := httpWindowJSONFieldKeys(keys[0], []byte(m.Spec.HTTPReq.Body)); len(fkeys) > 0 {
			keys = append(keys, fkeys...)
		}
	}
	return keys, false, 0
}

// ensureHTTPWindowCohort guarantees that every off-heap unfiltered HTTP/1 mock
// matching input's exact pathKey and coarse idKey(method, path) is resident
// before any HTTP pass runs. If urlNoise or envrewrite is active, or if an
// Expect: 100-continue refusal check hits a deferred giant cohort (whose
// accepted mocks must be visible to refusedOrderPool), HTTP/1 is auto-pinned
// resident for the rest of the set.
func (h *HTTP) ensureHTTPWindowCohort(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) ([]string, error) {
	if mockDb == nil || !integrations.WindowKindActive(mockDb, models.HTTP) {
		return nil, nil
	}
	if len(urlNoise) > 0 {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "urlNoise"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if envrewrite.Active(ctx) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "envrewrite"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if input == nil || input.url == nil {
		return nil, nil
	}
	keys := httpWindowKeysForWithBodyBytes(input.method, input.url.Path, input.body)
	if err := integrations.EnsureWindowCohort(mockDb, models.HTTP, keys...); err != nil {
		return nil, err
	}
	if expectContinueRefusedOnly(ctx) && len(keys) > 0 && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, keys[0]) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "expectContinueRefusedGiant"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return keys, nil
}

func mockOrderLess(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a != nil
	}
	if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	return a.TestModeInfo.ID < b.TestModeInfo.ID
}

// outsideUsedOf returns a predicate reporting whether a recording name has
// already been served outside a test in the current staging (via either a
// keeping door or a delete door), unwrapping MockMemDb wrappers when needed.
func outsideUsedOf(db integrations.MockMemDb) func(string) bool {
	type outsideUsedReader interface{ OutsideUsed(string) bool }
	type baseProvider interface{ BaseMockDb() integrations.MockMemDb }
	var baseFn func(string) bool
	cur := db
	for cur != nil {
		if ou, ok := cur.(outsideUsedReader); ok {
			baseFn = ou.OutsideUsed
			break
		}
		bp, ok := cur.(baseProvider)
		if !ok {
			break
		}
		next := bp.BaseMockDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	if baseFn == nil {
		baseFn = mockSpentOf(db)
	}
	if sv, hasSV := integrations.SequenceViewOf(db); hasSV && sv.Test == "" && sv.Cursor != nil {
		cursor := sv.Cursor
		return func(name string) bool {
			if name == "" {
				return false
			}
			if baseFn != nil && baseFn(name) {
				return true
			}
			return cursor.MockCursorIndex("served\x00"+name, 2) > 0
		}
	}
	return baseFn
}

// mergeHTTPGiantChunks yields bounded canonical chunks (size <= chunkSize) for
// a giant HTTP cohort (>4096) in exact MockManager tier order without wrapping
// mockDb:
//  1. perTest mocks (if supplied by the caller);
//  2. startup mocks (GetStartupMocks — strictly ahead of session mocks, never
//     interleaved with m.unfiltered's independent SortOrder space);
//  3. two-pointer merge of resident session mocks (GetSessionScopedMocks) and
//     off-heap giant-cohort mocks (StreamWindowOffHeapCohort, filtered through
//     WindowChunkFilter) in exact canonical (SortOrder, ID) order.
func mergeHTTPGiantChunks(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	return mergeHTTPGiantChunksCtx(context.Background(), mockDb, perTest, keys, chunkSize, visit)
}

func mergeHTTPGiantChunksCtx(ctx context.Context, mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	return mergeHTTPGiantChunksWithDeferResidentCtx(ctx, mockDb, perTest, nil, false, keys, chunkSize, nil, visit)
}

func mergeHTTPGiantChunksWithDeferResident(mockDb integrations.MockMemDb, perTest []*models.Mock, residentOverride []*models.Mock, useResidentOverride bool, keys []string, chunkSize int, extraDefer func(string) bool, visit func(chunk []*models.Mock) bool) error {
	return mergeHTTPGiantChunksWithDeferResidentCtx(context.Background(), mockDb, perTest, residentOverride, useResidentOverride, keys, chunkSize, extraDefer, visit)
}

func mergeHTTPGiantChunksWithDeferResidentCtx(ctx context.Context, mockDb integrations.MockMemDb, perTest []*models.Mock, residentOverride []*models.Mock, useResidentOverride bool, keys []string, chunkSize int, extraDefer func(string) bool, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	var (
		startup    []*models.Mock
		resSession []*models.Mock
		isOT       bool
		err        error
	)
	if useResidentOverride {
		resSession = residentOverride
		isOT = true
	} else {
		startup, err = mockDb.GetStartupMocks()
		if err != nil {
			return err
		}
		resSession, err = mockDb.GetSessionScopedMocks()
		if err != nil {
			return err
		}
		if otPool, _, ok := integrations.OutsideTestPool(mockDb, models.HTTP); ok && len(otPool) > 0 {
			resSession = otPool
			isOT = true
		}
	}
	baseSpent := outsideUsedOf(mockDb)
	isSpent := baseSpent
	if extraDefer != nil {
		if baseSpent != nil {
			isSpent = func(name string) bool {
				return baseSpent(name) || extraDefer(name)
			}
		} else {
			isSpent = extraDefer
		}
	}

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	for _, m := range perTest {
		if !push(m) {
			return nil
		}
	}
	allowDeferSpent := extraDefer != nil || httpCohortConsumeModeHomogeneous(mockDb, keys)
	seenStartup := make(map[*models.Mock]struct{}, len(startup))
	var deferredSpent []*models.Mock
	for _, m := range startup {
		if m == nil {
			continue
		}
		seenStartup[m] = struct{}{}
		if allowDeferSpent && isOT && m.Name != "" && isSpent(m.Name) {
			deferredSpent = append(deferredSpent, m)
			continue
		}
		if !push(m) {
			return nil
		}
	}

	// Filter resident session mocks to HTTP only (preserving canonical tree order).
	// Outside a test, defer already-spent resident mocks until after off-heap
	// unspent chunks when the cohort is homogeneous in ConsumeMode so unused
	// off-heap recordings rank before spent resident recordings without hiding
	// a spent ConsumeCursorSaturate mock behind an unspent ConsumeReuse mock.
	resHTTP := make([]*models.Mock, 0, len(resSession))
	for _, m := range resSession {
		if m == nil || m.Kind != models.HTTP {
			continue
		}
		if _, dup := seenStartup[m]; dup {
			continue
		}
		if allowDeferSpent && isOT && m.Name != "" && isSpent(m.Name) {
			deferredSpent = append(deferredSpent, m)
			continue
		}
		resHTTP = append(resHTTP, m)
	}

	ri := 0
	offChunkSize := chunkSize
	if chunkSize > maxHTTPGiantStreamChunk {
		releaseGiant, okSlot := acquireHTTPGiantStreamSlot(ctx, mockDb)
		if !okSlot {
			return ctx.Err()
		}
		defer releaseGiant()
		offChunkSize = maxHTTPGiantStreamChunk
	}
	if allowDeferSpent && isSpent != nil && !httpCompareBypassFastPaths.Load() {
		// Skip spent off-heap mock names by metadata BEFORE decoding (PG/MySQL
		// partitioned streaming): Phase 1 decodes only unused off-heap mocks
		// merged with unused resident mocks; if Phase 1 stops early on an exact
		// unused match, Phase 2 never decodes any spent off-heap mock.
		if err := integrations.StreamWindowOffHeapCohortPartitioned(
			mockDb,
			models.HTTP,
			keys,
			offChunkSize,
			isSpent,
			func(offChunk []*models.Mock) bool {
				for _, om := range offChunk {
					for ri < len(resHTTP) && mockOrderLess(resHTTP[ri], om) {
						if !push(resHTTP[ri]) {
							return false
						}
						ri++
					}
					if !push(om) {
						return false
					}
				}
				return true
			},
			func() bool {
				for !stopped && ri < len(resHTTP) {
					if !push(resHTTP[ri]) {
						return false
					}
					ri++
				}
				if !stopped {
					flush()
				}
				if stopped {
					return false
				}
				for _, sm := range deferredSpent {
					if !push(sm) {
						return false
					}
				}
				if !stopped {
					flush()
				}
				return !stopped
			},
			func(deferredChunk []*models.Mock) bool {
				for _, om := range deferredChunk {
					if !push(om) {
						return false
					}
				}
				return true
			},
		); err != nil {
			return err
		}
		if !stopped {
			flush()
		}
		return nil
	}
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, offChunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			for ri < len(resHTTP) && mockOrderLess(resHTTP[ri], om) {
				if !push(resHTTP[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(resHTTP) {
		if !push(resHTTP[ri]) {
			break
		}
		ri++
	}
	for _, sm := range deferredSpent {
		if stopped || !push(sm) {
			break
		}
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantByReqTime streams all candidate HTTP mocks (perTest, startup,
// resident session, and off-heap giant cohort) in exact record order
// (recordedBefore: ReqTimestampMock) for stateful cursor resolution.
// Unlike mergeHTTPGiantChunks (which orders by SortOrder and moves served
// resident mocks to the end), merging by ReqTimestampMock keeps SortOrder-bumped
// resident mocks in their original recorded slot so cursor index N always picks
// the exact N-th recording in record order without bulk-inserting the cohort.
func mergeHTTPGiantByReqTime(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}

	// Collect all in-memory HTTP candidates (perTest + startup + resident session)
	// deduplicated by name and sorted by recordedBefore (ReqTimestampMock).
	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	offChunkSize := chunkSize
	if chunkSize > maxHTTPGiantStreamChunk {
		releaseGiant, _ := acquireHTTPGiantStreamSlot(context.Background(), mockDb)
		defer releaseGiant()
		offChunkSize = maxHTTPGiantStreamChunk
	}
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, offChunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenInMem[om.Name]; dup {
					continue
				}
			}
			for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
				if !push(inMem[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(inMem) {
		if !push(inMem[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantStagedByReqTime streams ALL staged HTTP mocks for a giant
// cohort (perTest, startup, resident session, stagedOf(mockDb) including spent
// or unoffered resident mocks, and raw unfiltered off-heap staged mocks via
// StreamWindowOffHeapCohortStaged) in exact record order (recordedBefore) for
// exact-serving stateful sequence walks.
func mergeHTTPGiantStagedByReqTime(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}
	stagedRes := stagedOf(mockDb)

	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	addInMem(stagedRes)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohortStaged(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenInMem[om.Name]; dup {
					continue
				}
			}
			for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
				if !push(inMem[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(inMem) {
		if !push(inMem[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantStagedByReqTimePartitioned streams only non-deferred (unserved)
// staged HTTP mocks for a giant cohort in exact recordedBefore order without
// decoding any off-heap mock whose name satisfies deferName. Callers use it as
// Phase 1 of streamExactSequenceWalk when no test window is open: if Phase 1
// finds the first live unserved member in O(chunkSize) loads, served recordings
// are never decoded; if Phase 1 finds none, the caller falls back to the full
// mergeHTTPGiantStagedByReqTime walk for saturation/exhaustion.
func mergeHTTPGiantStagedByReqTimePartitioned(
	mockDb integrations.MockMemDb,
	perTest []*models.Mock,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visit func(chunk []*models.Mock) bool,
) error {
	if chunkSize <= 0 {
		chunkSize = 64
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}
	stagedRes := stagedOf(mockDb)

	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
				if deferName != nil && deferName(m.Name) {
					continue
				}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	addInMem(stagedRes)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohortPartitioned(
		mockDb,
		models.HTTP,
		keys,
		chunkSize,
		deferName,
		func(offChunk []*models.Mock) bool {
			for _, om := range offChunk {
				if om != nil && om.Name != "" {
					if _, dup := seenInMem[om.Name]; dup {
						continue
					}
					if deferName != nil && deferName(om.Name) {
						continue
					}
				}
				for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
					if !push(inMem[ri]) {
						return false
					}
					ri++
				}
				if !push(om) {
					return false
				}
			}
			return true
		},
		func() bool {
			for !stopped && ri < len(inMem) {
				if !push(inMem[ri]) {
					break
				}
				ri++
			}
			if !stopped {
				flush()
			}
			// Never decode deferred (already-served) mocks in Phase 1.
			return false
		},
		nil,
	); err != nil {
		return err
	}
	return nil
}
