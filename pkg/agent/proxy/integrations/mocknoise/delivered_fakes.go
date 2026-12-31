package mocknoise

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"google.golang.org/protobuf/encoding/protowire"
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
	Literals   []string
	Legacy     bool
	Incomplete bool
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

	mu            sync.RWMutex
	exact         map[string]struct{}
	lower         map[string]struct{}
	sha256Hex     map[string]struct{}
	literals      []string
	lowerLits     []string
	hashes        []string
	totalBytes    int
	hasLegacy     bool
	hasIncomplete bool
	overflow      bool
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

// HasIncomplete reports whether any delivered masked answer scan hit its size
// budget before reading the entire response or overflowed its literal/hash
// cap, so callers know the fake set is incomplete and must never refuse based
// on absence from DeliveredFakes.
func (d *DeliveredFakes) HasIncomplete() bool {
	if d == nil || !d.hasAny.Load() {
		return false
	}
	d.mu.RLock()
	v := d.hasIncomplete || d.overflow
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

// hashBoundedBytes hashes the full slice when <= maxHead+maxTail bytes, or
// length + head + tail when larger so equal-prefix bodies never collide.
func hashBoundedBytes(h interface{ Write([]byte) (int, error) }, b []byte) {
	const (
		maxHead = 32 << 10
		maxTail = 32 << 10
	)
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(b)))
	_, _ = h.Write(buf[:])
	if len(b) == 0 {
		return
	}
	if len(b) <= maxHead+maxTail {
		_, _ = h.Write(b)
		return
	}
	_, _ = h.Write(b[:maxHead])
	_, _ = h.Write([]byte{0xff})
	_, _ = h.Write(b[len(b)-maxTail:])
}

func hashBoundedString(h interface{ Write([]byte) (int, error) }, s string) {
	hashBoundedBytes(h, []byte(s))
}

func hashBoundedStringMap(h interface{ Write([]byte) (int, error) }, m map[string]string) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(m)))
	_, _ = h.Write(buf[:])
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i >= 64 {
			break
		}
		hashBoundedString(h, k)
		hashBoundedString(h, m[k])
	}
}

func hashBoundedCellValue(h interface{ Write([]byte) (int, error) }, v any, depth int, budget *int) {
	if v == nil || depth > 6 || *budget <= 0 {
		return
	}
	switch val := v.(type) {
	case string:
		_, _ = h.Write([]byte{'s'})
		hashBoundedString(h, val)
		*budget--
	case []byte:
		_, _ = h.Write([]byte{'b'})
		hashBoundedBytes(h, val)
		*budget--
	case models.PostgresV3CellRaw:
		_, _ = h.Write([]byte{'r'})
		hashBoundedBytes(h, val.Bytes)
		*budget--
	case *models.PostgresV3CellRaw:
		if val != nil {
			_, _ = h.Write([]byte{'r'})
			hashBoundedBytes(h, val.Bytes)
			*budget--
		}
	case map[string]any:
		_, _ = h.Write([]byte{'m'})
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if *budget <= 0 {
				break
			}
			hashBoundedString(h, k)
			hashBoundedCellValue(h, val[k], depth+1, budget)
		}
	case []any:
		_, _ = h.Write([]byte{'a'})
		for i := range val {
			if *budget <= 0 {
				break
			}
			hashBoundedCellValue(h, val[i], depth+1, budget)
		}
	}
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
	_, _ = h.Write([]byte(m.Spec.Metadata[models.PIIMetadataKey]))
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
		hashBoundedString(h, m.Spec.HTTPResp.Body)
		hashBoundedBytes(h, m.Spec.HTTPResp.BodyRaw)
		hashBoundedStringMap(h, m.Spec.HTTPResp.Header)
		if m.Spec.HTTPResp.BodySkipped {
			_, _ = h.Write([]byte{1})
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.HTTPResp.StreamBody)))
		_, _ = h.Write(buf[:])
		for i := range m.Spec.HTTPResp.StreamBody {
			if i >= 16 {
				break
			}
			for j := range m.Spec.HTTPResp.StreamBody[i].Data {
				if j >= 16 {
					break
				}
				f := m.Spec.HTTPResp.StreamBody[i].Data[j]
				hashBoundedString(h, f.Key)
				hashBoundedString(h, f.Value)
			}
		}
	}
	if m.Spec.HTTP2Resp != nil {
		hashBoundedString(h, m.Spec.HTTP2Resp.Body)
		hashBoundedStringMap(h, m.Spec.HTTP2Resp.Headers)
		hashBoundedStringMap(h, m.Spec.HTTP2Resp.Trailers)
	}
	if m.Spec.GRPCResp != nil {
		hashBoundedString(h, m.Spec.GRPCResp.Body.DecodedData)
		hashBoundedStringMap(h, m.Spec.GRPCResp.Headers.OrdinaryHeaders)
		hashBoundedStringMap(h, m.Spec.GRPCResp.Trailers.OrdinaryHeaders)
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.GRPCResp.AdditionalMessages)))
		_, _ = h.Write(buf[:])
		for i := range m.Spec.GRPCResp.AdditionalMessages {
			if i >= 16 {
				break
			}
			hashBoundedString(h, m.Spec.GRPCResp.AdditionalMessages[i].DecodedData)
		}
	}
	if len(m.Spec.MongoResponses) > 0 {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.MongoResponses)))
		_, _ = h.Write(buf[:])
		for i := range m.Spec.MongoResponses {
			if i >= 16 {
				break
			}
			switch msg := m.Spec.MongoResponses[i].Message.(type) {
			case *models.MongoOpMessage:
				if msg == nil {
					continue
				}
				for j, sec := range msg.Sections {
					if j >= 16 {
						break
					}
					hashBoundedString(h, sec)
				}
			case *models.MongoOpReply:
				if msg == nil {
					continue
				}
				for j, doc := range msg.Documents {
					if j >= 16 {
						break
					}
					hashBoundedString(h, doc)
				}
			}
		}
	}
	if m.Spec.PostgresV3 != nil {
		cellBudget := 256
		if m.Spec.PostgresV3.Query != nil && m.Spec.PostgresV3.Query.Response != nil {
			resp := m.Spec.PostgresV3.Query.Response
			binary.LittleEndian.PutUint64(buf[:], uint64(len(resp.Rows)))
			_, _ = h.Write(buf[:])
			for _, row := range resp.Rows {
				for _, cell := range row {
					if cellBudget <= 0 {
						break
					}
					hashBoundedCellValue(h, cell.Value, 0, &cellBudget)
				}
				if cellBudget <= 0 {
					break
				}
			}
			if resp.CopyOut != nil {
				binary.LittleEndian.PutUint64(buf[:], uint64(len(resp.CopyOut.Data)))
				_, _ = h.Write(buf[:])
				for i, pkt := range resp.CopyOut.Data {
					if i >= 16 {
						break
					}
					hashBoundedBytes(h, pkt)
				}
			}
		}
		if m.Spec.PostgresV3.Data != nil {
			binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.PostgresV3.Data.Rows)))
			_, _ = h.Write(buf[:])
			for _, row := range m.Spec.PostgresV3.Data.Rows {
				for _, cell := range row {
					if cellBudget <= 0 {
						break
					}
					hashBoundedCellValue(h, cell.Value, 0, &cellBudget)
				}
				if cellBudget <= 0 {
					break
				}
			}
		}
	}
	if len(m.Spec.MySQLResponses) > 0 {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.MySQLResponses)))
		_, _ = h.Write(buf[:])
		cellBudget := 256
		for i := range m.Spec.MySQLResponses {
			if cellBudget <= 0 {
				break
			}
			resp := &m.Spec.MySQLResponses[i]
			if resp.Payload != "" {
				hashBoundedString(h, resp.Payload)
				cellBudget--
			}
			switch msg := resp.Message.(type) {
			case *mysql.TextResultSet:
				if msg == nil {
					continue
				}
				for _, row := range msg.Rows {
					if row == nil || cellBudget <= 0 {
						break
					}
					for _, col := range row.Values {
						if cellBudget <= 0 {
							break
						}
						switch val := col.Value.(type) {
						case string:
							hashBoundedString(h, val)
							cellBudget--
						case []byte:
							hashBoundedBytes(h, val)
							cellBudget--
						}
					}
				}
			case *mysql.BinaryProtocolResultSet:
				if msg == nil {
					continue
				}
				for _, row := range msg.Rows {
					if row == nil || cellBudget <= 0 {
						break
					}
					for _, col := range row.Values {
						if cellBudget <= 0 {
							break
						}
						switch val := col.Value.(type) {
						case string:
							hashBoundedString(h, val)
							cellBudget--
						case []byte:
							hashBoundedBytes(h, val)
							cellBudget--
						}
					}
				}
			}
		}
	}
	if len(m.Spec.GenericResponses) > 0 {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(m.Spec.GenericResponses)))
		_, _ = h.Write(buf[:])
		for i := range m.Spec.GenericResponses {
			if i >= 16 {
				break
			}
			for j := range m.Spec.GenericResponses[i].Message {
				if j >= 16 {
					break
				}
				msg := m.Spec.GenericResponses[i].Message[j]
				_, _ = h.Write([]byte(msg.Type))
				_, _ = h.Write([]byte{0})
				hashBoundedString(h, msg.Data)
			}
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
	hasInspectableResp := mockHasInspectableResponse(m)
	var scanRes ScanAnswerResult
	if hasInspectableResp {
		scanRes = ScanMockResponseAnswer(m, defaultAnswerScanByteLimit)
	}
	if len(rawLits) == 0 {
		if hasInspectableResp {
			if legacyLits := extractLegacyPIIFieldLiteralsFromScan(m, &scanRes); len(legacyLits) > 0 {
				return DeliveredFakeEntry{Literals: legacyLits, Legacy: true, Incomplete: scanRes.Incomplete}, true
			}
		}
		return DeliveredFakeEntry{Legacy: true, Incomplete: scanRes.Incomplete}, true
	}

	var filtered []string
	if hasInspectableResp {
		respTexts := scanRes.Texts
		hadBrokenBase64 := scanRes.HadBrokenBase64
		if len(respTexts) > 0 || len(scanRes.Fields) > 0 {
			var fieldValSet map[string]struct{}
			if len(scanRes.Fields) > 0 {
				fieldValSet = make(map[string]struct{}, len(scanRes.Fields))
				for _, f := range scanRes.Fields {
					if f.Value != "" {
						fieldValSet[f.Value] = struct{}{}
					}
				}
			}
			var tokenSet map[string]struct{}
			if len(rawLits) > 8 && len(respTexts) > 0 {
				tokenSet = buildResponseTokenSet(respTexts)
			}
			for _, lit := range rawLits {
				if len(filtered) >= maxDeliveredFakesCount {
					break
				}
				if fieldValSet != nil {
					if _, hit := fieldValSet[lit]; hit {
						filtered = append(filtered, lit)
						continue
					}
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
			// Protocol response type not directly string-collected: fall back
			// to mockResponseMatchesNoise, capped at maxDeliveredFakesCount.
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
			return DeliveredFakeEntry{Incomplete: scanRes.Incomplete}, false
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
		if !hasInspectableResp || scanRes.Incomplete || hasExplicitResponsePIIField(m.Spec.Metadata[models.PIIFieldsMetadataKey]) {
			return DeliveredFakeEntry{Legacy: true, Incomplete: scanRes.Incomplete}, true
		}
		return DeliveredFakeEntry{Incomplete: scanRes.Incomplete}, false
	}
	return DeliveredFakeEntry{Literals: filtered, Incomplete: scanRes.Incomplete}, true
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
	if s.HTTPResp != nil && (s.HTTPResp.Body != "" || len(s.HTTPResp.BodyRaw) > 0 || len(s.HTTPResp.Header) > 0 || len(s.HTTPResp.StreamBody) > 0) {
		return true
	}
	if s.HTTP2Resp != nil && (s.HTTP2Resp.Body != "" || len(s.HTTP2Resp.Headers) > 0 || len(s.HTTP2Resp.Trailers) > 0) {
		return true
	}
	if s.GRPCResp != nil && (s.GRPCResp.Body.DecodedData != "" || len(s.GRPCResp.Headers.OrdinaryHeaders) > 0 || len(s.GRPCResp.Trailers.OrdinaryHeaders) > 0 || len(s.GRPCResp.AdditionalMessages) > 0) {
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
	if d == nil || (len(entry.Literals) == 0 && !entry.Legacy && !entry.Incomplete) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry.Legacy {
		d.hasLegacy = true
	}
	if entry.Incomplete {
		d.hasIncomplete = true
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
	incomplete := other.hasIncomplete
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
	if incomplete {
		d.hasIncomplete = true
	}
	d.hasAny.Store(true)
	d.version.Add(1)
	d.mu.Unlock()
}

// LiveFakeCount reports the number of distinct indexed delivered fakes and
// whether legacy, incomplete, or overflow state was recorded.
func (d *DeliveredFakes) LiveFakeCount() (int, bool) {
	if d == nil || !d.hasAny.Load() {
		return 0, false
	}
	d.mu.RLock()
	n := len(d.exact)
	over := d.hasLegacy || d.hasIncomplete || d.overflow || n > maxDeliveredFakesCount
	d.mu.RUnlock()
	return n, over
}

// maxDeliveredFakeLiveScanLen caps liveVal length scanned by
// MayMatchLiveSubstring (matching dynamicval.MaxJWTLen = 16 KiB); longer
// values fail closed (disable shortcut) in O(1).
const maxDeliveredFakeLiveScanLen = 16 << 10

// MayMatchLiveSubstring reports whether liveVal (raw, lower-cased, or URL
// query/path-decoded) matches a delivered fake exactly (>=4 chars or 64-hex
// SHA-256) or contains any delivered fake long enough for substring matching
// (>=6 chars or 64-hex SHA-256) as a plain substring (no delimiter or word
// boundary requirement). Returns true conservatively when legacy, incomplete,
// overflow (>256 fakes / >32 KiB), or oversized (>16 KiB) liveVal state is hit.
func (d *DeliveredFakes) MayMatchLiveSubstring(liveVal string) bool {
	if d == nil || !d.hasAny.Load() || liveVal == "" {
		return false
	}
	if len(liveVal) > maxDeliveredFakeLiveScanLen {
		return true
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.hasLegacy || d.hasIncomplete || d.overflow || len(d.exact) > maxDeliveredFakesCount {
		return true
	}
	if len(d.exact) == 0 && len(d.sha256Hex) == 0 {
		return false
	}
	if d.containsPlainSubstringLocked(liveVal) {
		return true
	}
	if strings.ContainsAny(liveVal, "%+") {
		if q, err := url.QueryUnescape(liveVal); err == nil && q != liveVal && d.containsPlainSubstringLocked(q) {
			return true
		}
		if p, err := url.PathUnescape(liveVal); err == nil && p != liveVal && d.containsPlainSubstringLocked(p) {
			return true
		}
	}
	return false
}

func (d *DeliveredFakes) containsPlainSubstringLocked(s string) bool {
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
			if strings.Contains(s, lit) {
				return true
			}
		}
		for _, ll := range d.lowerLits {
			if strings.Contains(low, ll) {
				return true
			}
		}
	}
	if len(low) >= 64 {
		for _, h := range d.hashes {
			if strings.Contains(low, h) {
				return true
			}
		}
	}
	return false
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

type legacyPIIFieldSpec struct {
	targetFields map[string]struct{}
	piiTypes     map[string]struct{}
	scanShapes   bool
}

func parseLegacyPIIFieldSpec(raw string) legacyPIIFieldSpec {
	spec := legacyPIIFieldSpec{}
	if strings.TrimSpace(raw) == "" {
		return spec
	}
	addField := func(f string) {
		f = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(f, "[]", "")))
		if f == "" {
			return
		}
		if spec.targetFields == nil {
			spec.targetFields = make(map[string]struct{}, 4)
		}
		spec.targetFields[f] = struct{}{}
	}
	addType := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			return
		}
		if spec.piiTypes == nil {
			spec.piiTypes = make(map[string]struct{}, 4)
		}
		spec.piiTypes[t] = struct{}{}
	}
	for _, item := range strings.Split(raw, ",") {
		p := strings.TrimSpace(item)
		if p == "" {
			continue
		}
		piiType := ""
		path := p
		if colon := strings.IndexByte(p, ':'); colon >= 0 {
			piiType = strings.ToLower(strings.TrimSpace(p[:colon]))
			path = strings.TrimSpace(p[colon+1:])
		}
		if piiType != "" {
			addType(piiType)
		}
		if path == "" {
			spec.scanShapes = true
			continue
		}
		segs := strings.Split(path, ".")
		if len(segs) >= 2 {
			last := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(segs[len(segs)-1], "[]", "")))
			if last != "" && last != "body" && last != "response" && last != "resp" && last != "raw_body" && last != "info_command" {
				addField(last)
			} else if piiType != "" {
				addField(piiType)
				spec.scanShapes = true
			}
		} else {
			// Bare protocol tag (e.g. "phone: redis", "phone: grpc", "email").
			if piiType != "" {
				addField(piiType)
				spec.scanShapes = true
			} else {
				addField(path)
				addType(path)
				spec.scanShapes = true
			}
		}
	}
	return spec
}

func (s legacyPIIFieldSpec) matchesField(name string) bool {
	if name == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(name))
	if _, ok := s.targetFields[low]; ok {
		return true
	}
	if s.scanShapes {
		if _, ok := s.piiTypes[low]; ok {
			return true
		}
	}
	return false
}

// extractLegacyPIIFieldLiteralsFromScan extracts masked fake literal values
// from the single shared ScanMockResponseAnswer result when a recording carries
// keployPIIFields metadata without Mock.Noise regex patterns.
func extractLegacyPIIFieldLiteralsFromScan(m *models.Mock, scan *ScanAnswerResult) []string {
	if m == nil || scan == nil {
		return nil
	}
	spec := parseLegacyPIIFieldSpec(m.Spec.Metadata[models.PIIFieldsMetadataKey])
	if len(spec.targetFields) == 0 && len(spec.piiTypes) == 0 {
		return nil
	}

	var out []string
	seen := make(map[string]struct{}, 8)
	addVal := func(v string) {
		v = strings.TrimSpace(v)
		if len(v) < minDeliveredFakeExactLen || len(out) >= maxDeliveredFakesCount {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}

	for _, f := range scan.Fields {
		if len(out) >= maxDeliveredFakesCount {
			break
		}
		if f.Name != "" && spec.matchesField(f.Name) {
			addVal(f.Value)
		}
		if spec.scanShapes && legacyStringMatchesPIITypes(f.Value, spec.piiTypes) {
			addVal(f.Value)
		}
	}
	if spec.scanShapes && len(out) < maxDeliveredFakesCount {
		for _, txt := range scan.Texts {
			if len(out) >= maxDeliveredFakesCount {
				break
			}
			collectLegacyPIIShapeTokens(txt, spec.piiTypes, addVal)
		}
	}
	return out
}

func legacyStringMatchesPIITypes(s string, types map[string]struct{}) bool {
	s = strings.TrimSpace(s)
	if len(s) < minDeliveredFakeExactLen || len(types) == 0 {
		return false
	}
	if _, ok := types["email"]; ok {
		if at := strings.IndexByte(s, '@'); at > 0 && at < len(s)-3 && strings.Contains(s[at+1:], ".") && !strings.ContainsAny(s, " \t\r\n") {
			return true
		}
	}
	if _, ok := types["phone"]; ok {
		digits := 0
		valid := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
			case c == '+' || c == '-' || c == ' ' || c == '(' || c == ')' || c == '.':
			default:
				valid = false
			}
		}
		if valid && digits >= 7 && digits <= 16 {
			return true
		}
	}
	if _, ok := types["ssn"]; ok {
		if len(s) == 11 && s[3] == '-' && s[6] == '-' &&
			isAllASCIIDigits(s[:3]) && isAllASCIIDigits(s[4:6]) && isAllASCIIDigits(s[7:]) {
			return true
		}
	}
	return false
}

func collectLegacyPIIShapeTokens(raw string, types map[string]struct{}, addVal func(string)) {
	if len(types) == 0 || raw == "" {
		return
	}
	// Check quoted values first (handles JSON-like or protobuf text dumps such as
	// `name:"2" root:"+919202260202"`), then whitespace/line-delimited tokens.
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		j := i + 1
		for j < len(raw) && raw[j] != '"' && j-i < 128 {
			if raw[j] == '\\' && j+1 < len(raw) {
				j += 2
				continue
			}
			j++
		}
		if j < len(raw) && raw[j] == '"' && j > i+1 {
			tok := raw[i+1 : j]
			if legacyStringMatchesPIITypes(tok, types) {
				addVal(tok)
			}
			i = j
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if legacyStringMatchesPIITypes(line, types) {
			addVal(line)
			continue
		}
		for _, tok := range strings.Fields(line) {
			tok = strings.Trim(tok, `"'<>,;()[]{}`)
			if legacyStringMatchesPIITypes(tok, types) {
				addVal(tok)
			}
		}
	}
}

func gunzipBounded(b []byte, limit int64) ([]byte, bool, bool) {
	if limit <= 0 {
		return nil, false, false
	}
	gr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, false, false
	}
	defer func() { _ = gr.Close() }()
	out, err := io.ReadAll(io.LimitReader(gr, limit+1))
	if err != nil || len(out) == 0 {
		return nil, false, false
	}
	truncated := int64(len(out)) > limit
	if truncated {
		out = out[:limit]
	}
	return out, truncated, true
}

// collectProtoscopeWireStrings assembles protoscope text back into raw protobuf
// wire bytes and walks length-delimited UTF-8 string payloads recursively.
// Protoscope heuristically prints certain ASCII strings (such as phone numbers
// beginning with '+' = 0x2b) as nested wire blocks ("2: { 5:SGROUP ... }")
// instead of quoted strings, so raw-text scanning alone misses them.
func collectProtoscopeWireStrings(decoded string, visit func(string)) {
	if decoded == "" || visit == nil {
		return
	}
	raw, err := protoscope.NewScanner(decoded).Exec()
	if err != nil || len(raw) == 0 {
		return
	}
	budget := 256
	walkProtobufWireStrings(raw, 0, &budget, visit)
}

func walkProtobufWireStrings(raw []byte, depth int, budget *int, visit func(string)) {
	if depth > 6 || len(raw) == 0 || *budget <= 0 {
		return
	}
	rest := raw
	for len(rest) > 0 && *budget > 0 {
		_, wireType, tagLen := protowire.ConsumeTag(rest)
		if tagLen < 0 {
			return
		}
		rest = rest[tagLen:]
		*budget--
		switch wireType {
		case protowire.VarintType:
			_, n := protowire.ConsumeVarint(rest)
			if n < 0 {
				return
			}
			rest = rest[n:]
		case protowire.Fixed32Type:
			_, n := protowire.ConsumeFixed32(rest)
			if n < 0 {
				return
			}
			rest = rest[n:]
		case protowire.Fixed64Type:
			_, n := protowire.ConsumeFixed64(rest)
			if n < 0 {
				return
			}
			rest = rest[n:]
		case protowire.BytesType:
			b, n := protowire.ConsumeBytes(rest)
			if n < 0 {
				return
			}
			rest = rest[n:]
			if len(b) > 0 {
				if isPrintableUTF8WireString(b) {
					visit(string(b))
				}
				walkProtobufWireStrings(b, depth+1, budget, visit)
			}
		case protowire.StartGroupType:
			return
		default:
			return
		}
	}
}

func isPrintableUTF8WireString(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}
	for _, ch := range b {
		if ch < 0x20 && ch != '\t' && ch != '\n' && ch != '\r' {
			return false
		}
		if ch == 0x7f {
			return false
		}
	}
	return true
}
