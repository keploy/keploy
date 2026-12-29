package mocknoise

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const (
	// maxDeliveredFakesCount bounds how many distinct fake literals are indexed
	// per open test so large answers cannot grow memory unboundedly. When this
	// cap or maxDeliveredFakesBytes is reached, overflow is set and additional
	// literals are not indexed for exact/derived matching; HasAny() remains true
	// so the bounded own-unused same-shape fallback stays available for the open
	// test without unbounded RAM growth.
	maxDeliveredFakesCount = 256
	// maxDeliveredFakesBytes bounds total indexed literal bytes per open test.
	maxDeliveredFakesBytes = 32 << 10
	// minDeliveredFakeExactLen prevents very short tokens (e.g. "1", "01", "US")
	// from entering exact/lower matching and excusing unrelated differing fields.
	minDeliveredFakeExactLen = 4
	// minDeliveredFakeSubstringLen prevents short tokens (e.g. "cust", "user",
	// "1001") from matching unrelated identifiers via substring search.
	minDeliveredFakeSubstringLen = 6
	// maxExtractAnswerCacheEntries caps the process-wide fingerprint cache for
	// ExtractAnswerFakeLiterals so repeated restaging never rescans answers and
	// memory stays strictly bounded with zero *models.Mock references retained.
	maxExtractAnswerCacheEntries = 65536
)

type extractAnswerCacheVal struct {
	entry DeliveredFakeEntry
	ok    bool
}

var (
	extractAnswerCacheMu sync.RWMutex
	extractAnswerCache   = make(map[[16]byte]extractAnswerCacheVal, 256)
)

// DeliveredFakeEntry holds only the lightweight extracted fake literals (never
// a *models.Mock pointer) for a staged masked mock so consumed request and
// response bodies remain eligible for garbage collection.
type DeliveredFakeEntry struct {
	Literals []string
	Legacy   bool
}

// DeliveredFakes tracks fake personal-data values delivered to the currently
// open test by masked dependency answers, so subsequent calls in the same test
// can recognize the delivered fake (plain, lower-cased, SHA-256 hex, or
// URL-encoded/embedded) without disabling exact matching.
//
// All methods are safe for concurrent use and nil-receiver safe.
type DeliveredFakes struct {
	hasAny  atomic.Bool
	version atomic.Uint64

	mu         sync.RWMutex
	exact      map[string]struct{}
	lower      map[string]struct{}
	sha256Hex  map[string]struct{}
	literals   []string
	lowerLits  []string
	hashes     []string
	totalBytes int
	hasLegacy  bool
	overflow   bool
}

// NewDeliveredFakes returns an empty DeliveredFakes tracker.
func NewDeliveredFakes() *DeliveredFakes {
	return &DeliveredFakes{}
}

// HasAny reports whether at least one masked answer was delivered in this scope.
// O(1) lock-free.
func (d *DeliveredFakes) HasAny() bool {
	return d != nil && d.hasAny.Load()
}

// Version returns a monotonically increasing mutation counter (0 when nil or
// empty). Callers caching negative misses snapshot Version() so a second masked
// answer adding a new fake literal invalidates the cached miss immediately.
func (d *DeliveredFakes) Version() uint64 {
	if d == nil {
		return 0
	}
	return d.version.Load()
}

// HasLegacy reports whether a delivered masked answer carried no literal
// patterns in Mock.Noise (for example a legacy field-list-only recording).
func (d *DeliveredFakes) HasLegacy() bool {
	if d == nil || !d.hasAny.Load() {
		return false
	}
	d.mu.RLock()
	v := d.hasLegacy
	d.mu.RUnlock()
	return v
}

// ExtractAnswerFakeLiterals extracts lightweight fake literal strings from a
// mock whose answer carries masked personal-data values without retaining m.
// When m carries an inspectable response payload, only anchored Mock.Noise
// literals that actually appear in m's response are extracted (excluding
// request-only secrets such as Authorization bearer tokens) via a single-pass
// response scan cached per recording fingerprint (zero *models.Mock retention).
// When m's response is spilled/absent, literals appearing only in uncompared
// request auth headers are excluded.
func ExtractAnswerFakeLiterals(m *models.Mock) (DeliveredFakeEntry, bool) {
	if m == nil || !models.MockHasPIIMaskedValues(m) {
		return DeliveredFakeEntry{}, false
	}
	fp, cacheable := extractAnswerCacheKey(m)
	if cacheable {
		extractAnswerCacheMu.RLock()
		cached, hit := extractAnswerCache[fp]
		extractAnswerCacheMu.RUnlock()
		if hit {
			return cached.entry, cached.ok
		}
	}
	entry, ok := extractAnswerFakeLiteralsUncached(m)
	if cacheable {
		extractAnswerCacheMu.Lock()
		if len(extractAnswerCache) >= maxExtractAnswerCacheEntries {
			clear(extractAnswerCache)
		}
		extractAnswerCache[fp] = extractAnswerCacheVal{entry: entry, ok: ok}
		extractAnswerCacheMu.Unlock()
	}
	return entry, ok
}

func extractAnswerCacheKey(m *models.Mock) ([16]byte, bool) {
	if m == nil || m.Name == "" {
		return [16]byte{}, false
	}
	h := sha256.New()
	var buf [8]byte
	_, _ = h.Write([]byte(m.Name))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(m.Kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(m.Spec.Metadata[models.PIIFieldsMetadataKey]))
	_, _ = h.Write([]byte{0})
	binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Noise)))
	_, _ = h.Write(buf[:])
	// Hash all noise patterns (bounded) so mutated Noise invalidates cache.
	limit := len(m.Noise)
	if limit > 512 {
		for i := 0; i < 64; i++ {
			_, _ = h.Write([]byte(m.Noise[i]))
			_, _ = h.Write([]byte{0})
		}
		for i := limit - 64; i < limit; i++ {
			_, _ = h.Write([]byte(m.Noise[i]))
			_, _ = h.Write([]byte{0})
		}
	} else {
		for i := 0; i < limit; i++ {
			_, _ = h.Write([]byte(m.Noise[i]))
			_, _ = h.Write([]byte{0})
		}
	}
	hasResp := mockHasInspectableResponse(m)
	if hasResp {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	if m.Spec.HTTPResp != nil {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.HTTPResp.Body)))
		_, _ = h.Write(buf[:])
		if len(m.Spec.HTTPResp.Body) > 0 {
			head := len(m.Spec.HTTPResp.Body)
			if head > 64 {
				head = 64
			}
			_, _ = h.Write([]byte(m.Spec.HTTPResp.Body[:head]))
		}
	}
	if len(m.Spec.MySQLResponses) > 0 {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.MySQLResponses)))
		_, _ = h.Write(buf[:])
	}
	if len(m.Spec.GenericResponses) > 0 {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.GenericResponses)))
		_, _ = h.Write(buf[:])
		if len(m.Spec.GenericResponses[0].Message) > 0 {
			msg0 := m.Spec.GenericResponses[0].Message[0]
			_, _ = h.Write([]byte(msg0.Type))
			_, _ = h.Write([]byte{0})
			binary.LittleEndian.PutUint64(buf[:], uint64(len(msg0.Data)))
			_, _ = h.Write(buf[:])
			head := len(msg0.Data)
			if head > 64 {
				head = 64
			}
			_, _ = h.Write([]byte(msg0.Data[:head]))
		}
	}
	var full [32]byte
	h.Sum(full[:0])
	var out [16]byte
	copy(out[:], full[:16])
	return out, true
}

func extractAnswerFakeLiteralsUncached(m *models.Mock) (DeliveredFakeEntry, bool) {
	var rawLits []string
	seenRaw := make(map[string]struct{}, min(len(m.Noise), maxDeliveredFakesCount))
	for _, pat := range m.Noise {
		if lit, ok := extractAnchoredLiteral(pat); ok && lit != "" {
			if _, dup := seenRaw[lit]; dup {
				continue
			}
			seenRaw[lit] = struct{}{}
			rawLits = append(rawLits, lit)
		}
	}
	if len(rawLits) == 0 {
		return DeliveredFakeEntry{Legacy: true}, true
	}

	hasInspectableResp := mockHasInspectableResponse(m)
	var filtered []string
	if hasInspectableResp {
		respTexts, hadBrokenBase64 := collectMockResponseTexts(m)
		if len(respTexts) > 0 {
			var tokenSet map[string]struct{}
			if len(rawLits) > 8 {
				tokenSet = buildResponseTokenSet(respTexts)
			}
			for _, lit := range rawLits {
				if len(filtered) >= maxDeliveredFakesCount {
					break
				}
				if tokenSet != nil {
					if _, hit := tokenSet[lit]; hit {
						filtered = append(filtered, lit)
						continue
					}
				}
				if literalInAnyText(lit, respTexts) {
					filtered = append(filtered, lit)
				}
			}
		} else if !hadBrokenBase64 {
			// Protocol response type not directly string-collected (e.g.
			// PostgresV3 structured messages): fall back to mockResponseMatchesNoise,
			// capped at maxDeliveredFakesCount.
			for _, lit := range rawLits {
				if len(filtered) >= maxDeliveredFakesCount {
					break
				}
				if mockResponseMatchesNoise(m, newRequestNoiseMatcher([]string{litToAnchoredPattern(lit)})) {
					filtered = append(filtered, lit)
				}
			}
		}
		if len(filtered) == 0 && hadBrokenBase64 {
			return DeliveredFakeEntry{}, false
		}
	} else {
		authTexts := collectUncomparedRequestAuthTexts(m)
		for _, lit := range rawLits {
			if len(filtered) >= maxDeliveredFakesCount {
				break
			}
			if len(authTexts) > 0 && literalInAnyText(lit, authTexts) {
				continue
			}
			filtered = append(filtered, lit)
		}
	}
	if len(filtered) == 0 {
		if !hasInspectableResp || hasExplicitResponsePIIField(m.Spec.Metadata[models.PIIFieldsMetadataKey]) {
			return DeliveredFakeEntry{Legacy: true}, true
		}
		return DeliveredFakeEntry{}, false
	}
	return DeliveredFakeEntry{Literals: filtered}, true
}

// collectMockResponseTexts extracts response text slices in a single linear
// pass over m's response payload so extracting 1,000 fake literals never
// rescans the mock struct 1,000 times.
func collectMockResponseTexts(m *models.Mock) ([]string, bool) {
	if m == nil {
		return nil, false
	}
	s := &m.Spec
	var out []string
	addStr := func(v string) {
		if v != "" {
			out = append(out, v)
		}
	}
	if s.HTTPResp != nil {
		addStr(s.HTTPResp.Body)
		if len(s.HTTPResp.BodyRaw) > 0 {
			addStr(string(s.HTTPResp.BodyRaw))
		}
		for _, v := range s.HTTPResp.Header {
			addStr(v)
		}
	}
	if s.HTTP2Resp != nil {
		addStr(s.HTTP2Resp.Body)
		for _, v := range s.HTTP2Resp.Headers {
			addStr(v)
		}
		for _, v := range s.HTTP2Resp.Trailers {
			addStr(v)
		}
	}
	if s.GRPCResp != nil {
		addStr(s.GRPCResp.Body.DecodedData)
		for _, v := range s.GRPCResp.Headers.OrdinaryHeaders {
			addStr(v)
		}
		for _, v := range s.GRPCResp.Trailers.OrdinaryHeaders {
			addStr(v)
		}
		for i := range s.GRPCResp.AdditionalMessages {
			addStr(s.GRPCResp.AdditionalMessages[i].DecodedData)
		}
	}
	for i := range s.MySQLResponses {
		resp := &s.MySQLResponses[i]
		addStr(resp.Payload)
		switch msg := resp.Message.(type) {
		case *mysql.TextResultSet:
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for j := range row.Values {
					switch val := row.Values[j].Value.(type) {
					case string:
						addStr(val)
					case []byte:
						if len(val) > 0 {
							addStr(string(val))
						}
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for j := range row.Values {
					switch val := row.Values[j].Value.(type) {
					case string:
						addStr(val)
					case []byte:
						if len(val) > 0 {
							addStr(string(val))
						}
					}
				}
			}
		}
	}
	hadBrokenBase64 := false
	for i := range s.GenericResponses {
		for j := range s.GenericResponses[i].Message {
			msg := s.GenericResponses[i].Message[j]
			if strings.EqualFold(msg.Type, "base64") || strings.EqualFold(msg.Type, "binary") {
				dec, ok := decodeBase64GenericPayload(msg.Data)
				if !ok {
					// Corrupt base64 payload: never fall back to raw text so
					// broken base64 is treated as unknown, never as equal.
					hadBrokenBase64 = true
					continue
				}
				addStr(string(dec))
				if bytes.IndexByte(dec, 0) >= 0 {
					// Decode UTF-16LE views at both even and odd byte offsets
					// so SQL Server TDS responses match regardless of framing.
					if u0 := decodeUTF16LEText(dec); u0 != "" {
						addStr(u0)
					}
					if len(dec) > 1 {
						if u1 := decodeUTF16LEText(dec[1:]); u1 != "" {
							addStr(u1)
						}
					}
				}
				continue
			}
			// Non-binary/non-base64 messages stay plain text (never decoded
			// even if the text happens to look like base64).
			addStr(msg.Data)
		}
	}
	return out, hadBrokenBase64
}

func decodeBase64GenericPayload(data string) ([]byte, bool) {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return nil, false
	}
	if dec, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(dec) > 0 {
		return dec, true
	}
	if dec, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil && len(dec) > 0 {
		return dec, true
	}
	return nil, false
}

func decodeUTF16LEText(raw []byte) string {
	n := len(raw) / 2
	if n == 0 {
		return ""
	}
	u16 := make([]uint16, 0, n)
	for i := 0; i+1 < len(raw); i += 2 {
		v := binary.LittleEndian.Uint16(raw[i : i+2])
		if v == 0 {
			continue
		}
		u16 = append(u16, v)
	}
	if len(u16) == 0 {
		return ""
	}
	return string(utf16.Decode(u16))
}

// buildResponseTokenSet extracts quoted JSON/text values and whitespace/delimiter
// tokens from respTexts in a single linear pass so matching 1,000+ fake literals
// against a large response body is O(1) per literal.
func buildResponseTokenSet(respTexts []string) map[string]struct{} {
	tokens := make(map[string]struct{}, 64)
	const maxTokens = 16384
	for _, t := range respTexts {
		if len(tokens) >= maxTokens {
			break
		}
		// Extract JSON/quoted string spans in one scan.
		for i := 0; i < len(t) && len(tokens) < maxTokens; i++ {
			if t[i] != '"' {
				continue
			}
			j := i + 1
			hasEscape := false
			for j < len(t) {
				if t[j] == '\\' {
					hasEscape = true
					j += 2
					continue
				}
				if t[j] == '"' {
					break
				}
				j++
			}
			if j < len(t) && j > i+1 {
				raw := t[i+1 : j]
				tokens[raw] = struct{}{}
				if hasEscape {
					var unesc string
					if err := json.Unmarshal([]byte(t[i:j+1]), &unesc); err == nil && unesc != "" {
						tokens[unesc] = struct{}{}
					}
				}
				i = j
			}
		}
		// Also include the full string itself (covers single-cell DB columns).
		if len(t) <= 512 && len(tokens) < maxTokens {
			tokens[t] = struct{}{}
		}
	}
	return tokens
}

func litToAnchoredPattern(lit string) string {
	var b strings.Builder
	b.Grow(len(lit) + 8)
	b.WriteByte('^')
	for i := 0; i < len(lit); i++ {
		c := lit[i]
		if isQuoteMetaByte(c) {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('$')
	return b.String()
}

func mockHasInspectableResponse(m *models.Mock) bool {
	if m == nil {
		return false
	}
	s := &m.Spec
	if s.HTTPResp != nil && (s.HTTPResp.Body != "" || len(s.HTTPResp.BodyRaw) > 0 || len(s.HTTPResp.Header) > 0) {
		return true
	}
	if s.HTTP2Resp != nil && (s.HTTP2Resp.Body != "" || len(s.HTTP2Resp.Headers) > 0 || len(s.HTTP2Resp.Trailers) > 0) {
		return true
	}
	if s.GRPCResp != nil && (s.GRPCResp.Body.DecodedData != "" || len(s.GRPCResp.Headers.OrdinaryHeaders) > 0 || len(s.GRPCResp.AdditionalMessages) > 0) {
		return true
	}
	if len(s.MySQLResponses) > 0 || len(s.MongoResponses) > 0 || len(s.GenericResponses) > 0 {
		return true
	}
	if s.PostgresV3 != nil && ((s.PostgresV3.Query != nil && s.PostgresV3.Query.Response != nil) || s.PostgresV3.Data != nil || s.PostgresV3.Catalog != nil || s.PostgresV3.Generator != nil) {
		return true
	}
	if len(s.PostgresResponsesV2) > 0 {
		return true
	}
	if s.DNSResp != nil && len(s.DNSResp.Answers) > 0 {
		return true
	}
	return false
}

func hasExplicitResponsePIIField(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if idx := strings.IndexByte(p, ':'); idx >= 0 {
			p = strings.TrimSpace(p[idx+1:])
		}
		lp := strings.ToLower(p)
		if hasAnyPrefix(lp, "response.", "resp.", "httpresp.", "http_resp.", "http2resp.", "http2_resp.", "grpcresp.", "grpc_resp.") {
			return true
		}
	}
	return false
}

func collectUncomparedRequestAuthTexts(m *models.Mock) []string {
	var out []string
	addHdr := func(k, v string) {
		if v == "" {
			return
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "authorization" || lk == "proxy-authorization" || lk == "cookie" ||
			lk == "x-api-key" || lk == "api-key" || lk == "x-auth-token" {
			out = append(out, v)
		}
	}
	if m.Spec.HTTPReq != nil {
		for k, v := range m.Spec.HTTPReq.Header {
			addHdr(k, v)
		}
	}
	if m.Spec.HTTP2Req != nil {
		for k, v := range m.Spec.HTTP2Req.Headers {
			addHdr(k, v)
		}
	}
	if m.Spec.GRPCReq != nil {
		for k, v := range m.Spec.GRPCReq.Headers.OrdinaryHeaders {
			addHdr(k, v)
		}
	}
	return out
}

func literalInAnyText(lit string, texts []string) bool {
	if lit == "" || len(texts) == 0 {
		return false
	}
	var escaped string
	if strings.ContainsAny(lit, "\"\\<>&\n\r\t") {
		if b, err := json.Marshal(lit); err == nil && len(b) >= 2 {
			escaped = string(b[1 : len(b)-1])
		}
	}
	for _, t := range texts {
		if strings.Contains(t, lit) {
			return true
		}
		if escaped != "" && strings.Contains(t, escaped) {
			return true
		}
	}
	return false
}

// AddEntry records a pre-extracted DeliveredFakeEntry (plus lower-cased and
// SHA-256 hex forms) for the current test scope.
func (d *DeliveredFakes) AddEntry(entry DeliveredFakeEntry) bool {
	if d == nil || (len(entry.Literals) == 0 && !entry.Legacy) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry.Legacy {
		d.hasLegacy = true
	}
	for _, lit := range entry.Literals {
		d.addLiteralLocked(lit)
	}
	d.hasAny.Store(true)
	d.version.Add(1)
	return true
}

// AddFromMock extracts answer fake literals from a served mock whose answer
// carries masked personal-data values and records them (plus lower-cased and
// SHA-256 hex forms) for the current test scope. Returns true if m delivered
// masked answer values.
func (d *DeliveredFakes) AddFromMock(m *models.Mock) bool {
	if d == nil {
		return false
	}
	entry, ok := ExtractAnswerFakeLiterals(m)
	if !ok {
		return false
	}
	return d.AddEntry(entry)
}

// AddLiteral records a single delivered fake literal directly (used when
// merging or testing).
func (d *DeliveredFakes) AddLiteral(lit string) {
	if d == nil || lit == "" {
		return
	}
	d.mu.Lock()
	d.addLiteralLocked(lit)
	d.hasAny.Store(true)
	d.version.Add(1)
	d.mu.Unlock()
}

func (d *DeliveredFakes) addLiteralLocked(lit string) {
	if lit == "" {
		return
	}
	if d.exact == nil {
		d.exact = make(map[string]struct{}, 8)
		d.lower = make(map[string]struct{}, 8)
		d.sha256Hex = make(map[string]struct{}, 16)
	}
	if _, dup := d.exact[lit]; dup {
		return
	}
	if len(d.exact) >= maxDeliveredFakesCount || d.totalBytes+len(lit) > maxDeliveredFakesBytes {
		d.overflow = true
		return
	}
	// Enforce minimum length on exact/lower/hash maps so 1-3 char values
	// ("1", "US") never excuse unrelated fields or grow hashes unboundedly.
	if len(lit) < minDeliveredFakeExactLen {
		return
	}
	low := strings.ToLower(lit)

	rawSum := sha256.Sum256([]byte(lit))
	rawHex := hex.EncodeToString(rawSum[:])
	d.addHashLocked(rawHex)

	if low != lit {
		lowSum := sha256.Sum256([]byte(low))
		lowHex := hex.EncodeToString(lowSum[:])
		d.addHashLocked(lowHex)
	}

	d.exact[lit] = struct{}{}
	d.totalBytes += len(lit)
	d.lower[low] = struct{}{}
	if len(lit) >= minDeliveredFakeSubstringLen {
		d.literals = append(d.literals, lit)
		d.lowerLits = append(d.lowerLits, low)
	}
}

func (d *DeliveredFakes) addHashLocked(h string) {
	if _, dup := d.sha256Hex[h]; dup {
		return
	}
	if len(d.hashes) >= maxDeliveredFakesCount*2 {
		d.overflow = true
		return
	}
	d.sha256Hex[h] = struct{}{}
	d.hashes = append(d.hashes, h)
}

// Merge copies all literals and legacy/overflow markers from other into d.
func (d *DeliveredFakes) Merge(other *DeliveredFakes) {
	if d == nil || other == nil || !other.HasAny() {
		return
	}
	other.mu.RLock()
	lits := make([]string, 0, len(other.exact))
	for k := range other.exact {
		lits = append(lits, k)
	}
	legacy := other.hasLegacy
	overflow := other.overflow
	other.mu.RUnlock()

	d.mu.Lock()
	for _, lit := range lits {
		d.addLiteralLocked(lit)
	}
	if legacy {
		d.hasLegacy = true
	}
	if overflow {
		d.overflow = true
	}
	d.hasAny.Store(true)
	d.version.Add(1)
	d.mu.Unlock()
}

// ContainsLiveFake reports whether liveVal matches or embeds a fake value
// delivered to this test (exact >= 4 chars, lower-cased >= 4 chars, SHA-256 hex
// of exact/lower-cased, or URL query/path-unescaped form).
func (d *DeliveredFakes) ContainsLiveFake(liveVal string) bool {
	if d == nil || !d.hasAny.Load() || liveVal == "" {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.exact) == 0 && len(d.sha256Hex) == 0 {
		return false
	}
	if d.matchesCandidateLocked(liveVal) {
		return true
	}
	if strings.ContainsAny(liveVal, "%+") {
		if q, err := url.QueryUnescape(liveVal); err == nil && q != liveVal && d.matchesCandidateLocked(q) {
			return true
		}
		if p, err := url.PathUnescape(liveVal); err == nil && p != liveVal && d.matchesCandidateLocked(p) {
			return true
		}
	}
	return false
}

func (d *DeliveredFakes) matchesCandidateLocked(s string) bool {
	if s == "" {
		return false
	}
	if len(s) >= minDeliveredFakeExactLen {
		if _, ok := d.exact[s]; ok {
			return true
		}
	}
	low := strings.ToLower(s)
	if len(low) >= minDeliveredFakeExactLen {
		if _, ok := d.lower[low]; ok {
			return true
		}
	}
	if len(low) == 64 {
		if _, ok := d.sha256Hex[low]; ok {
			return true
		}
	}
	if len(s) >= minDeliveredFakeSubstringLen {
		for _, lit := range d.literals {
			if containsBoundedToken(s, lit) {
				return true
			}
		}
		for _, ll := range d.lowerLits {
			if containsBoundedToken(low, ll) {
				return true
			}
		}
	}
	if len(low) >= 64 {
		for _, h := range d.hashes {
			if containsBoundedToken(low, h) {
				return true
			}
		}
	}
	return false
}

// IsDerivedFromLiveFake reports whether liveVal (>= minDeliveredFakeExactLen
// bytes) is a cut or derived fragment of a fake value delivered to this open
// test -- for example phone_last4 ("8841") sliced from a delivered fake phone
// ("+1-555-019-8841" or "+15550198841"), an email local-part or domain, a
// bounded word/token inside a delivered fake, a digits-only prefix or suffix
// of a formatted fake, or an >=8-hex prefix or suffix of a delivered fake's
// SHA-256 hex digest.
//
// Safe for concurrent use and nil-receiver safe. Returns false when liveVal is
// shorter than minDeliveredFakeExactLen (4 bytes) so short unrelated tokens
// never match.
func (d *DeliveredFakes) IsDerivedFromLiveFake(liveVal string) bool {
	if d == nil || !d.hasAny.Load() || len(liveVal) < minDeliveredFakeExactLen {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.lower) == 0 && len(d.hashes) == 0 {
		return false
	}
	if d.isDerivedFromCandidateLocked(liveVal) {
		return true
	}
	if strings.ContainsAny(liveVal, "%+") {
		if q, err := url.QueryUnescape(liveVal); err == nil && q != liveVal && len(q) >= minDeliveredFakeExactLen && d.isDerivedFromCandidateLocked(q) {
			return true
		}
		if p, err := url.PathUnescape(liveVal); err == nil && p != liveVal && len(p) >= minDeliveredFakeExactLen && d.isDerivedFromCandidateLocked(p) {
			return true
		}
	}
	return false
}

func (d *DeliveredFakes) isDerivedFromCandidateLocked(s string) bool {
	if len(s) < minDeliveredFakeExactLen {
		return false
	}
	low := strings.ToLower(s)
	allDigits := isAllASCIIDigits(low)
	for lowLit := range d.lower {
		if len(lowLit) >= len(low) && containsBoundedToken(lowLit, low) {
			return true
		}
		if allDigits {
			if litDigits := asciiDigitsOnly(lowLit); len(litDigits) >= len(low) &&
				(strings.HasPrefix(litDigits, low) || strings.HasSuffix(litDigits, low)) {
				return true
			}
		}
	}
	if len(low) >= 8 && len(low) <= 64 && isAllLowerHex(low) {
		for _, h := range d.hashes {
			if strings.HasPrefix(h, low) || strings.HasSuffix(h, low) {
				return true
			}
		}
	}
	return false
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func asciiDigitsOnly(s string) string {
	var buf [64]byte
	n := 0
	var extra []byte
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			if extra != nil {
				extra = append(extra, s[i])
			} else if n < len(buf) {
				buf[n] = s[i]
				n++
			} else {
				extra = make([]byte, n+1, len(s))
				copy(extra, buf[:n])
				extra[n] = s[i]
			}
		}
	}
	if extra != nil {
		return string(extra)
	}
	if n == 0 {
		return ""
	}
	return string(buf[:n])
}

func isAllLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (d *DeliveredFakes) matchesExactCandidateLocked(s string) bool {
	if s == "" {
		return false
	}
	if len(s) >= minDeliveredFakeExactLen {
		if _, ok := d.exact[s]; ok {
			return true
		}
	}
	low := strings.ToLower(s)
	if len(low) >= minDeliveredFakeExactLen {
		if _, ok := d.lower[low]; ok {
			return true
		}
	}
	if len(low) == 64 {
		if _, ok := d.sha256Hex[low]; ok {
			return true
		}
	}
	return false
}

// MatchLiveDiff reports whether a difference between recVal and liveVal is
// explained by a fake value delivered to this open test:
//   - If BOTH recVal and liveVal carry delivered fakes (e.g. fakeA vs fakeB),
//     returns false so two different masked customers are never conflated.
//   - Exact match (plain, lower-cased, SHA-256 hex, or URL-unescaped) returns
//     true.
//   - Embedded fake inside a longer value returns true ONLY when no ASCII
//     letter or digit touches the fake, the surrounding prefix and suffix match
//     recVal literally, and the replaced span in recVal introduces no separator
//     absent from the fake (so a fake email inside JSON cannot hide a changed
//     amount or suffix).
func (d *DeliveredFakes) MatchLiveDiff(recVal, liveVal string) bool {
	if d == nil || !d.hasAny.Load() || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if len(d.exact) == 0 && len(d.sha256Hex) == 0 {
		return false
	}
	// Two distinct delivered fakes (fakeA vs fakeB) represent two different
	// masked customers and must never match each other.
	if d.matchesCandidateOrURLUnescapedLocked(recVal) && d.matchesCandidateOrURLUnescapedLocked(liveVal) {
		return false
	}
	if d.matchesExactOrURLUnescapedLocked(liveVal) {
		return true
	}
	if d.matchEmbeddedInPairLocked(recVal, liveVal) {
		return true
	}
	if strings.ContainsAny(liveVal, "%+") || strings.ContainsAny(recVal, "%+") {
		rq, rqErr := url.QueryUnescape(recVal)
		lq, lqErr := url.QueryUnescape(liveVal)
		if rqErr == nil && lqErr == nil && (rq != recVal || lq != liveVal) && d.matchEmbeddedInPairLocked(rq, lq) {
			return true
		}
		rp, rpErr := url.PathUnescape(recVal)
		lp, lpErr := url.PathUnescape(liveVal)
		if rpErr == nil && lpErr == nil && (rp != recVal || lp != liveVal) && d.matchEmbeddedInPairLocked(rp, lp) {
			return true
		}
	}
	return false
}

func (d *DeliveredFakes) matchesCandidateOrURLUnescapedLocked(s string) bool {
	if d.matchesCandidateLocked(s) {
		return true
	}
	if strings.ContainsAny(s, "%+") {
		if q, err := url.QueryUnescape(s); err == nil && q != s && d.matchesCandidateLocked(q) {
			return true
		}
		if p, err := url.PathUnescape(s); err == nil && p != s && d.matchesCandidateLocked(p) {
			return true
		}
	}
	return false
}

func (d *DeliveredFakes) matchesExactOrURLUnescapedLocked(s string) bool {
	if d.matchesExactCandidateLocked(s) {
		return true
	}
	if strings.ContainsAny(s, "%+") {
		if q, err := url.QueryUnescape(s); err == nil && q != s && d.matchesExactCandidateLocked(q) {
			return true
		}
		if p, err := url.PathUnescape(s); err == nil && p != s && d.matchesExactCandidateLocked(p) {
			return true
		}
	}
	return false
}

func (d *DeliveredFakes) matchEmbeddedInPairLocked(recVal, liveVal string) bool {
	if recVal == "" || liveVal == "" {
		return false
	}
	if len(liveVal) >= minDeliveredFakeSubstringLen {
		for _, lit := range d.literals {
			if matchEmbeddedBoundedToken(recVal, liveVal, lit, false) {
				return true
			}
		}
		lowLive := strings.ToLower(liveVal)
		lowRec := strings.ToLower(recVal)
		for _, ll := range d.lowerLits {
			if matchEmbeddedBoundedToken(lowRec, lowLive, ll, true) {
				return true
			}
		}
	}
	if len(liveVal) >= 64 {
		lowLive := strings.ToLower(liveVal)
		lowRec := strings.ToLower(recVal)
		for _, h := range d.hashes {
			if matchEmbeddedBoundedToken(lowRec, lowLive, h, true) {
				return true
			}
		}
	}
	return false
}

func containsBoundedToken(haystack, tok string) bool {
	if tok == "" || len(haystack) < len(tok) {
		return false
	}
	offset := 0
	for offset <= len(haystack)-len(tok) {
		rel := strings.Index(haystack[offset:], tok)
		if rel < 0 {
			return false
		}
		start := offset + rel
		end := start + len(tok)
		if hasSpanWordBoundary(haystack, start, end) {
			return true
		}
		offset = start + 1
	}
	return false
}

// matchEmbeddedBoundedToken reuses the shared bounded-token and structural
// separator checks from place_verdict.go (hasSpanWordBoundary and
// matchCompoundSpansWithGaps) so embedded fake matching applies one shared rule
// across both request-mask comparison and delivered-fake matching.
func matchEmbeddedBoundedToken(recVal, liveVal, tok string, fold bool) bool {
	if tok == "" || len(liveVal) < len(tok) {
		return false
	}
	offset := 0
	for offset <= len(liveVal)-len(tok) {
		rel := strings.Index(liveVal[offset:], tok)
		if rel < 0 {
			return false
		}
		start := offset + rel
		end := start + len(tok)
		offset = start + 1
		if !hasSpanWordBoundary(liveVal, start, end) {
			continue
		}
		// Require a non-empty replaced span in recVal alongside matching
		// surrounding prefix/suffix and zero extra structural separators.
		if len(recVal) <= len(liveVal)-len(tok) {
			continue
		}
		if matched, _ := matchCompoundSpansWithGaps(liveVal, recVal, []compoundSpan{{start: start, end: end}}, fold); matched {
			return true
		}
	}
	return false
}

// MatchDiff reports whether a difference between recVal and liveVal is
// explained either because liveVal carries a fake delivered to this test
// (without conflating two distinct delivered fakes or hiding surrounding
// differences) or because recVal on recMock carries a recorded fake value
// whose surrounding context matches liveVal.
// Callers must only pass own-test recordings as recMock so a foreign test's
// recording can never be excused.
func (d *DeliveredFakes) MatchDiff(recVal, liveVal string, recMock *models.Mock) bool {
	if d != nil && d.MatchLiveDiff(recVal, liveVal) {
		return true
	}
	if d != nil && d.ContainsLiveFake(liveVal) {
		return false
	}
	return mockMatchesRecordedFakePair(recMock, recVal, liveVal)
}

func mockMatchesRecordedFakePair(m *models.Mock, recVal, liveVal string) bool {
	if m == nil || len(m.Noise) == 0 || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	type pair struct{ rec, live string }
	pairs := make([]pair, 1, 3)
	pairs[0] = pair{rec: recVal, live: liveVal}
	if strings.ContainsAny(recVal, "%+") || strings.ContainsAny(liveVal, "%+") {
		rq, rqErr := url.QueryUnescape(recVal)
		lq, lqErr := url.QueryUnescape(liveVal)
		if rqErr == nil && lqErr == nil && (rq != recVal || lq != liveVal) {
			pairs = append(pairs, pair{rec: rq, live: lq})
		}
		rp, rpErr := url.PathUnescape(recVal)
		lp, lpErr := url.PathUnescape(liveVal)
		if rpErr == nil && lpErr == nil && (rp != recVal || lp != liveVal) {
			pairs = append(pairs, pair{rec: rp, live: lp})
		}
	}
	var regexPats []string
	for _, pat := range m.Noise {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		if lit, ok := extractAnchoredLiteral(pat); ok {
			lowLit := strings.ToLower(lit)
			for _, pr := range pairs {
				if len(lit) >= minDeliveredFakeExactLen && (pr.rec == lit || strings.EqualFold(pr.rec, lit)) {
					return true
				}
				if len(lit) >= minDeliveredFakeSubstringLen {
					if matchEmbeddedBoundedToken(pr.live, pr.rec, lit, false) ||
						matchEmbeddedBoundedToken(strings.ToLower(pr.live), strings.ToLower(pr.rec), lowLit, true) {
						return true
					}
				}
			}
			continue
		}
		regexPats = append(regexPats, pat)
	}
	if len(regexPats) > 0 {
		nc := util.NewNoiseChecker(regexPats)
		rpm := NewRequestPlaceMatcher(&models.Mock{
			Noise: regexPats,
			Spec:  models.MockSpec{Metadata: map[string]string{models.PIIMetadataKey: "v1:rec"}},
		})
		for _, pr := range pairs {
			if nc.IsNoisy(pr.rec) {
				return true
			}
			if spans := rpm.findCompoundNoiseSpans(pr.rec); len(spans) > 0 {
				if matched, _ := matchCompoundSpansWithGaps(pr.rec, pr.live, spans, false); matched {
					return true
				}
			}
		}
	}
	return false
}

// MockMatchesRecordedFake reports whether recVal on m matches a recorded fake
// pattern carried in m.Noise (anchored exact literal, URL-unescaped, bounded
// embedded literal >= minDeliveredFakeSubstringLen, or regex pattern).
func MockMatchesRecordedFake(m *models.Mock, recVal string) bool {
	if m == nil || len(m.Noise) == 0 || recVal == "" {
		return false
	}
	candidates := make([]string, 1, 3)
	candidates[0] = recVal
	if strings.ContainsAny(recVal, "%+") {
		if q, err := url.QueryUnescape(recVal); err == nil && q != recVal {
			candidates = append(candidates, q)
		}
		if p, err := url.PathUnescape(recVal); err == nil && p != recVal {
			candidates = append(candidates, p)
		}
	}
	var regexPats []string
	for _, pat := range m.Noise {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		if lit, ok := extractAnchoredLiteral(pat); ok {
			lowLit := strings.ToLower(lit)
			for _, c := range candidates {
				if len(lit) >= minDeliveredFakeExactLen && (c == lit || strings.EqualFold(c, lit)) {
					return true
				}
				if len(lit) >= minDeliveredFakeSubstringLen &&
					(containsBoundedToken(c, lit) || containsBoundedToken(strings.ToLower(c), lowLit)) {
					return true
				}
			}
			continue
		}
		regexPats = append(regexPats, pat)
	}
	if len(regexPats) > 0 {
		nc := util.NewNoiseChecker(regexPats)
		rpm := NewRequestPlaceMatcher(&models.Mock{
			Noise: regexPats,
			Spec:  models.MockSpec{Metadata: map[string]string{models.PIIMetadataKey: "v1:rec"}},
		})
		for _, c := range candidates {
			if nc.IsNoisy(c) || len(rpm.findCompoundNoiseSpans(c)) > 0 {
				return true
			}
		}
	}
	return false
}
