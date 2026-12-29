package replay

import (
	"encoding/binary"
	"encoding/json"
	"hash/fnv"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// Overlapping call-shape planner: when overlapping tests make equal calls (or
// calls differing only in recorded app-made values such as own UUIDs or
// timestamps) and ownership was derived from recorded windows (no explicit
// mappings.yaml), "first open test owns it" is only a guess.
//
// Inside each connected overlap component, recordings are grouped by their
// compact 24-byte overlap identity (models.Mock.OverlapKeysWithCoarse: 8-byte
// shapeHash + 8-byte exactHash + 8-byte coarseHash, computed once during
// mocks.yaml decode before payloads are left on disk):
//   - Exact request comes before shape: within each shape group, recordings
//     sharing the same exactHash form their own exact subgroup with its own
//     sweep-line plan (for repeated exact requests, len >= 2).
//   - The shape group's sweep-line plan is used only when no recording of the
//     group matches the live call exactly (e.g., app-minted UUID + now()).
//   - Route-aware eligibility prevents an unrelated concurrent endpoint (e.g.
//     GET /report open during a test's GET /stock -> PUT -> GET /stock) from
//     stealing the first call in the plan and reversing the test's two answers.
//   - Still-to-come tests' planned in-window recordings are ordered after this
//     test's own planned and unplanned recordings, never capped or dropped.

const (
	overlapComponentFallbackCap = 16
	overlapPlanLinearMaxWindows = 32
	// overlapSteadyMinCalls: all-uncertain equal writes on a single endpoint
	// with distinct inbound bodies/queries count as steady one-per-request load
	// when the group has at least this many calls (matching eligWins) or when
	// at least one call's answer finished while only one open window remained;
	// smaller tied groups stay in recorded order so one test's two calls cannot
	// be reversed.
	overlapSteadyMinCalls = 10
)

// overlapInboundRouteKeys extracts two inbound route identities for a test:
//   - baseRoute: HTTP method + path (plus GraphQL operationName or JSON-RPC
//     method when present in a JSON body), or gRPC :path. Used for all write
//     and non-single-exact groups so distinct bodies on the same endpoint
//     (e.g. POST /orders {"item":"a"} vs {"item":"b"}) stay one route and
//     balance cleanly.
//   - exactRoute: baseRoute + verbatim query, body, multipart form / BodyRef,
//     host (:authority), authid caller identity, session cookies, and every
//     non-per-request / non-dynamicval-app-made header (zero <UUID>/<TS>
//     placeholders; canonical UUID spellings normalize to 32 lowercase hex
//     digits). Used for equal-read subgroups, read shape groups, and tied <10
//     write guards so distinct tenants, users, uploads, or queries never swap
//     answers; when a non-empty exactRoute eligibility set misses a recording,
//     it widens ONLY to routes sharing the same baseRoute (never falling back
//     to nil).
func overlapInboundRouteKeys(tc *models.TestCase) (baseRoute, exactRoute string) {
	baseRoute, exactRoute, _, _ = overlapInboundRouteInfo(tc)
	return baseRoute, exactRoute
}

// overlapInboundRouteInfo returns baseRoute, exactRoute, callerKey (hash of
// host/:authority, authid login, session cookies, and kept headers without
// query or body), and maskedAuth (true when a login/credential/cookie/identity
// header is present but masked or unreadable). Components with multiple
// distinct callerKeys or any maskedAuth leave all groups unplanned in recorded
// order so distinct tenants or users never swap answers.
func overlapInboundRouteInfo(tc *models.TestCase) (baseRoute, exactRoute string, callerKey uint64, maskedAuth bool) {
	if tc == nil {
		return "", "", 0, false
	}
	if tc.Kind == models.GRPC_EXPORT || (tc.GrpcReq.Headers.PseudoHeaders != nil && tc.GrpcReq.Headers.PseudoHeaders[":path"] != "") {
		baseRoute = "GRPC " + tc.GrpcReq.Headers.PseudoHeaders[":path"]
		h := fnv.New64a()
		hasDetail := false
		if tc.GrpcReq.Body.DecodedData != "" {
			bh := models.OverlapInboundGRPCKeyHash(tc.GrpcReq.Body.DecodedData)
			writeOverlapRouteU64(h, 0x01, bh)
			hasDetail = true
		}
		for _, extra := range tc.GrpcReq.AdditionalMessages {
			if extra.DecodedData != "" {
				writeOverlapRouteU64(h, 0x02, models.OverlapInboundGRPCKeyHash(extra.DecodedData))
				hasDetail = true
			}
		}
		authority := strings.ToLower(strings.TrimSpace(tc.GrpcReq.Headers.PseudoHeaders[":authority"]))
		callerH := fnv.New64a()
		callerDetail, reqDetail, hdrMasked := writeOverlapInboundHeaders(callerH, h, tc.GrpcReq.Headers.OrdinaryHeaders, authority, tc.GrpcReq.Timestamp, tc.Noise)
		if callerDetail {
			callerKey = callerH.Sum64()
			writeOverlapRouteU64(h, 0x20, callerKey)
			hasDetail = true
		}
		hasDetail = hasDetail || reqDetail
		maskedAuth = hdrMasked
		if !hasDetail && !maskedAuth {
			return baseRoute, baseRoute, 0, false
		}
		exactRoute = baseRoute + "#" + strconv.FormatUint(h.Sum64(), 16)
		if maskedAuth {
			exactRoute += "#masked:" + tc.Name
		}
		return baseRoute, exactRoute, callerKey, maskedAuth
	}
	method := string(tc.HTTPReq.Method)
	raw := tc.HTTPReq.URL
	if method == "" && raw == "" {
		return "", "", 0, false
	}
	path := raw
	if idx := strings.IndexByte(path, '#'); idx >= 0 {
		path = path[:idx]
	}
	rawQuery := ""
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		rawQuery = path[idx+1:]
		path = path[:idx]
	}
	urlHost := ""
	if idx := strings.Index(path, "://"); idx >= 0 {
		rest := path[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			urlHost = strings.ToLower(strings.TrimSpace(rest[:slash]))
			path = rest[slash:]
		} else {
			urlHost = strings.ToLower(strings.TrimSpace(rest))
			path = "/"
		}
	}
	baseRoute = method + " " + path
	if opTag := extractInboundJSONOpTag(tc.HTTPReq.Body); opTag != "" {
		baseRoute += "#" + opTag
	}
	if tc.HTTPResp.StatusCode >= 400 {
		baseRoute += "#err"
	}

	h := fnv.New64a()
	hasDetail := false
	if rawQuery != "" || tc.HTTPReq.Body != "" {
		writeOverlapRouteU64(h, 0x10, models.OverlapInboundKeyHash(rawQuery, tc.HTTPReq.Body))
		hasDetail = true
	}
	if len(tc.HTTPReq.BodyRaw) > 0 && tc.HTTPReq.Body == "" {
		_, _ = h.Write([]byte{0x11})
		_, _ = h.Write(tc.HTTPReq.BodyRaw)
		hasDetail = true
	}
	if len(tc.HTTPReq.Form) > 0 {
		writeOverlapInboundForm(h, tc.HTTPReq.Form)
		hasDetail = true
	}
	if tc.HTTPReq.BodyRef.Path != "" || tc.HTTPReq.BodyRef.Size > 0 {
		_, _ = h.Write([]byte{0x13})
		_, _ = h.Write([]byte(tc.HTTPReq.BodyRef.Path))
		writeOverlapRouteU64(h, 0x14, uint64(tc.HTTPReq.BodyRef.Size))
		hasDetail = true
	}
	callerH := fnv.New64a()
	callerDetail, reqDetail, hdrMasked := writeOverlapInboundHeaders(callerH, h, tc.HTTPReq.Header, urlHost, tc.HTTPReq.Timestamp, tc.Noise)
	if callerDetail {
		callerKey = callerH.Sum64()
		writeOverlapRouteU64(h, 0x20, callerKey)
		hasDetail = true
	}
	hasDetail = hasDetail || reqDetail
	maskedAuth = hdrMasked
	if !hasDetail && !maskedAuth {
		return baseRoute, baseRoute, 0, false
	}
	exactRoute = baseRoute + "#" + strconv.FormatUint(h.Sum64(), 16)
	if maskedAuth {
		exactRoute += "#masked:" + tc.Name
	}
	return baseRoute, exactRoute, callerKey, maskedAuth
}

func writeOverlapRouteU64(h interface{ Write([]byte) (int, error) }, tag byte, v uint64) {
	var buf [9]byte
	buf[0] = tag
	binary.LittleEndian.PutUint64(buf[1:], v)
	_, _ = h.Write(buf[:])
}

func writeOverlapInboundForm(h interface{ Write([]byte) (int, error) }, form []models.FormData) {
	sorted := make([]models.FormData, len(form))
	copy(sorted, form)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
	_, _ = h.Write([]byte{0x12})
	for _, f := range sorted {
		_, _ = h.Write([]byte(f.Key))
		_, _ = h.Write([]byte{'='})
		for _, v := range f.Values {
			writeOverlapRouteU64(h, 'v', models.OverlapInboundKeyHash("", v))
		}
		for _, p := range f.Paths {
			_, _ = h.Write([]byte{'p'})
			_, _ = h.Write([]byte(p))
			_, _ = h.Write([]byte{0})
		}
		for _, fn := range f.FileNames {
			_, _ = h.Write([]byte{'f'})
			_, _ = h.Write([]byte(fn))
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte{0x1f})
	}
}

var overlapPerRequestHeaders = map[string]bool{
	"date":                        true,
	"content-length":              true,
	"connection":                  true,
	"keep-alive":                  true,
	"transfer-encoding":           true,
	"te":                          true,
	"trailer":                     true,
	"upgrade":                     true,
	"proxy-connection":            true,
	"expect":                      true,
	"via":                         true,
	"forwarded":                   true,
	"x-forwarded-for":             true,
	"x-real-ip":                   true,
	"x-forwarded-proto":           true,
	"x-forwarded-port":            true,
	"cf-ray":                      true,
	"cf-connecting-ip":            true,
	"true-client-ip":              true,
	"x-amzn-requestid":            true,
	"x-amz-cf-id":                 true,
	"x-amz-date":                  true,
	"x-amz-security-token":        true,
	"x-amz-content-sha256":        true,
	"x-ms-date":                   true,
	"x-slack-request-timestamp":   true,
	"webhook-timestamp":           true,
	"x-request-start":             true,
	"x-queue-start":               true,
	"x-nonce":                     true,
	"nonce":                       true,
	"x-timestamp":                 true,
	"grpc-timeout":                true,
	"grpc-encoding":               true,
	"grpc-accept-encoding":        true,
	"user-agent":                  true,
	"accept-encoding":             true,
	"accept":                      true,
	"cache-control":               true,
	"pragma":                      true,
	"if-none-match":               true,
	"if-modified-since":           true,
	"content-encoding":            true,
	"dnt":                         true,
	"sec-gpc":                     true,
	"upgrade-insecure-requests":   true,
	"priority":                    true,
	"correlation-id":              true,
	"trace-id":                    true,
	"x-parent-id":                 true,
	"x-datadog-parent-id":         true,
	"x-datadog-sampling-priority": true,
	"x-datadog-origin":            true,
	"x-ot-span-context":           true,
	"x-invocation-id":             true,
}

func isOverlapPerRequestHeader(lk string) bool {
	if lk == "x-amz-credential" {
		return false
	}
	if overlapPerRequestHeaders[lk] || dynamicval.IsCorrelationHeader(lk) {
		return true
	}
	return strings.HasPrefix(lk, "keploy-") ||
		strings.HasPrefix(lk, "x-keploy-") ||
		strings.HasPrefix(lk, "x-b3-") ||
		strings.HasPrefix(lk, "x-envoy-") ||
		strings.HasPrefix(lk, "sec-fetch-") ||
		strings.HasPrefix(lk, "sec-ch-") ||
		strings.HasSuffix(lk, "request-id") ||
		strings.HasSuffix(lk, "trace-id") ||
		strings.HasSuffix(lk, "correlation-id")
}

// extractOverlapSchemeHost extracts the lowercased "scheme://host[:port]" and
// "host[:port]" from an Origin or Referer header value, dropping any path,
// query, or fragment. Returns ("", "") when no host can be parsed.
func extractOverlapSchemeHost(raw string) (schemeHost, host string) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "null") {
		return "", ""
	}
	scheme := ""
	rest := s
	if idx := strings.Index(s, "://"); idx > 0 {
		scheme = strings.ToLower(s[:idx])
		rest = s[idx+3:]
	}
	if cut := strings.IndexAny(rest, "/?#"); cut >= 0 {
		rest = rest[:cut]
	}
	host = strings.ToLower(strings.TrimSpace(rest))
	if host == "" {
		return "", ""
	}
	if scheme != "" {
		return scheme + "://" + host, host
	}
	return host, host
}

func isOverlapNonAuthCookie(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "awsalb", "awsalbcors", "_ga", "_gid", "_gat":
		return true
	}
	return false
}

func isOverlapIdentityHeaderName(lk string) bool {
	for _, kw := range []string{
		"user", "tenant", "org", "account", "client", "auth", "login",
		"member", "workspace", "company", "customer", "project", "realm",
		"namespace", "actor", "principal", "identity", "subject", "owner",
		"role", "scope", "team", "store", "shop", "merchant", "site",
		"group", "session", "vendor", "partner", "brand", "branch",
		"subscriber", "consumer", "caller", "profile",
		"api-key", "apikey", "private-token", "subscription-key",
	} {
		if strings.Contains(lk, kw) {
			return true
		}
	}
	return false
}

func isOverlapAppMadeHeaderValue(v string, recTime time.Time) bool {
	if dynamicval.IsUUID(v) || dynamicval.IsUUIDNoDash(v) ||
		dynamicval.IsULID(v) || dynamicval.IsObjectID(v) ||
		dynamicval.IsKSUID(v) || dynamicval.IsHexID(v) ||
		dynamicval.IsHighEntropyOpaqueToken(v) || dynamicval.IsBase64Token(v) ||
		dynamicval.IsSnowflake(v) {
		return true
	}
	if recTime.IsZero() {
		return false
	}
	next := recTime.Add(2 * time.Second).UTC()
	opts := dynamicval.Options{RecordedAt: recTime, Now: next}
	for _, sample := range []string{
		next.Format(time.RFC3339),
		next.Format(time.RFC3339Nano),
		next.Format(time.RFC1123),
		strconv.FormatInt(next.Unix(), 10),
		strconv.FormatInt(next.UnixMilli(), 10),
	} {
		if dynamicval.MatchTimestamp(v, sample, opts) {
			return true
		}
	}
	return false
}

func overlapHeaderMaskedByNoise(lk string, noise map[string][]string) bool {
	if len(noise) == 0 {
		return false
	}
	want := "header." + lk
	for k := range noise {
		if strings.ToLower(strings.TrimSpace(k)) == want {
			return true
		}
	}
	return false
}

func writeOverlapInboundHeaders(callerH, reqH interface{ Write([]byte) (int, error) }, headers map[string]string, fallbackHost string, recTime time.Time, noise map[string][]string) (callerDetail, reqDetail, maskedAuth bool) {
	host := fallbackHost
	var xfhHost, hdrHost string
	type kv struct {
		lk  string
		val string
	}
	var pairs []kv
	if len(headers) > 0 {
		pairs = make([]kv, 0, len(headers))
		for k, v := range headers {
			lk := strings.ToLower(strings.TrimSpace(k))
			val := strings.TrimSpace(v)
			if lk == "" || val == "" {
				continue
			}
			switch lk {
			case "x-forwarded-host":
				if idx := strings.IndexByte(val, ','); idx >= 0 {
					val = strings.TrimSpace(val[:idx])
				}
				xfhHost = strings.ToLower(val)
				continue
			case "host":
				hdrHost = strings.ToLower(val)
				continue
			}
			pairs = append(pairs, kv{lk: lk, val: val})
		}
	}
	if xfhHost != "" {
		host = xfhHost
	} else if hdrHost != "" {
		host = hdrHost
	}
	if host != "" {
		_, _ = callerH.Write([]byte{0x20})
		_, _ = callerH.Write([]byte(host))
		_, _ = callerH.Write([]byte{0})
		callerDetail = true
	}
	if len(pairs) == 0 {
		return callerDetail, false, false
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].lk != pairs[j].lk {
			return pairs[i].lk < pairs[j].lk
		}
		return pairs[i].val < pairs[j].val
	})
	for _, p := range pairs {
		lk, val := p.lk, p.val
		if isOverlapPerRequestHeader(lk) {
			continue
		}
		if lk == "origin" || lk == "referer" {
			schemeHost, hdrHost := extractOverlapSchemeHost(val)
			// Only cross-origin Origin/Referer host names a distinct caller;
			// same-origin GET (no Origin/Referer) and POST (with same-origin
			// Origin/Referer) keep the same callerKey. Never hash Referer path.
			if hdrHost != "" && hdrHost != host {
				tag := byte(0x26)
				if lk == "referer" {
					tag = 0x27
				}
				_, _ = callerH.Write([]byte{tag})
				_, _ = callerH.Write([]byte(schemeHost))
				_, _ = callerH.Write([]byte{0})
				callerDetail = true
			}
			continue
		}
		if lk == "content-type" {
			if semi := strings.IndexByte(val, ';'); semi >= 0 {
				val = strings.TrimSpace(val[:semi])
			}
			if val == "" {
				continue
			}
			// Content-Type describes the request body format (POST vs GET),
			// never caller identity: fold into reqH (exactRoute) only.
			_, _ = reqH.Write([]byte{0x21})
			_, _ = reqH.Write([]byte(lk))
			_, _ = reqH.Write([]byte{'='})
			_, _ = reqH.Write([]byte(strings.ToLower(val)))
			_, _ = reqH.Write([]byte{0})
			reqDetail = true
			continue
		}
		if dynamicval.IsCredentialHeader(lk) {
			if overlapHeaderMaskedByNoise(lk, noise) {
				maskedAuth = true
				continue
			}
			id, kind := authid.Identity(val)
			if kind == authid.KindUnknown {
				maskedAuth = true
				continue
			}
			_, _ = callerH.Write([]byte{0x22})
			_, _ = callerH.Write([]byte(lk))
			_, _ = callerH.Write([]byte{'='})
			_, _ = callerH.Write([]byte(id))
			_, _ = callerH.Write([]byte{0})
			callerDetail = true
			continue
		}
		if lk == "cookie" {
			if overlapHeaderMaskedByNoise(lk, noise) {
				maskedAuth = true
				continue
			}
			parts := strings.Split(val, ";")
			norm := make([]string, 0, len(parts))
			for _, part := range parts {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				ck, cv := part, ""
				if eq := strings.IndexByte(part, '='); eq >= 0 {
					ck = strings.TrimSpace(part[:eq])
					cv = strings.TrimSpace(part[eq+1:])
				}
				if isOverlapNonAuthCookie(ck) {
					continue
				}
				if authid.IsMasked(cv) {
					maskedAuth = true
					continue
				}
				if id, kind := authid.Identity(cv); kind == authid.KindJWT {
					cv = id
				}
				norm = append(norm, ck+"="+cv)
			}
			if len(norm) > 0 {
				sort.Strings(norm)
				_, _ = callerH.Write([]byte{0x23})
				for _, c := range norm {
					_, _ = callerH.Write([]byte(c))
					_, _ = callerH.Write([]byte{';'})
				}
				_, _ = callerH.Write([]byte{0})
				callerDetail = true
			}
			continue
		}
		if isOverlapIdentityHeaderName(lk) {
			if overlapHeaderMaskedByNoise(lk, noise) || authid.IsMasked(val) {
				maskedAuth = true
				continue
			}
			outVal := val
			if id, kind := authid.Identity(val); kind == authid.KindJWT || kind == authid.KindSigV4 {
				outVal = id
			}
			_, _ = callerH.Write([]byte{0x24})
			_, _ = callerH.Write([]byte(lk))
			_, _ = callerH.Write([]byte{'='})
			_, _ = callerH.Write([]byte(outVal))
			_, _ = callerH.Write([]byte{0})
			callerDetail = true
			continue
		}
		if isOverlapAppMadeHeaderValue(val, recTime) {
			continue
		}
		// Non-identity, non-per-request headers (e.g. X-From, X-Region) enter
		// reqH (exactRoute) only, never callerKey.
		_, _ = reqH.Write([]byte{0x25})
		_, _ = reqH.Write([]byte(lk))
		_, _ = reqH.Write([]byte{'='})
		_, _ = reqH.Write([]byte(val))
		_, _ = reqH.Write([]byte{0})
		reqDetail = true
	}
	return callerDetail, reqDetail, maskedAuth
}

// extractInboundJSONOpTag extracts GraphQL operationName or JSON-RPC method
// (requiring a "jsonrpc" field so plain payment/order "method" fields like
// "card" or "paypal" do not split one endpoint into separate base routes).
func extractInboundJSONOpTag(body string) string {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return ""
	}
	hasOp := strings.Contains(trimmed, `"operationName"`)
	hasRPC := strings.Contains(trimmed, `"jsonrpc"`) && strings.Contains(trimmed, `"method"`)
	if !hasOp && !hasRPC {
		return ""
	}
	var env struct {
		OperationName string `json:"operationName"`
		JSONRPC       string `json:"jsonrpc"`
		Method        string `json:"method"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return ""
	}
	if env.OperationName != "" {
		return "op=" + env.OperationName
	}
	if env.JSONRPC != "" && env.Method != "" {
		return "rpc=" + env.Method
	}
	return ""
}

type overlapShapeKey struct {
	comp int32
	hash uint64
}

type overlapShapeGroup struct {
	comp              int32
	isRead            bool
	isWrite           bool
	isHTTP            bool
	singleExact       bool
	useExactRoute     bool
	unplanned         bool            // true when a partly eligible group leaves a recording uncovered
	routeFiltered     bool            // true when alone-window evidence excluded at least one route
	eligibleRoutes    map[string]bool // nil => all windows in comp are eligible (fast path)
	aloneProvenRoutes map[string]bool // normalized routes whose alone windows showed this group's shape
	mockIdxs          []int32         // indices into op.mocks, strictly ascending (recorded order)
	unconsumedBits    []uint64        // 1 bit per position in mockIdxs: 1 => consumedBy == -1
}

func (g *overlapShapeGroup) initUnconsumedBits() {
	n := len(g.mockIdxs)
	if n == 0 {
		return
	}
	words := (n + 63) >> 6
	bitsSlice := make([]uint64, words)
	for i := 0; i < words-1; i++ {
		bitsSlice[i] = ^uint64(0)
	}
	rem := n & 63
	if rem == 0 {
		bitsSlice[words-1] = ^uint64(0)
	} else {
		bitsSlice[words-1] = (uint64(1) << uint(rem)) - 1
	}
	g.unconsumedBits = bitsSlice
}

func (g *overlapShapeGroup) prevUnconsumed(pos, minPos int) int {
	if pos < minPos || len(g.unconsumedBits) == 0 {
		return -1
	}
	w := pos >> 6
	minW := minPos >> 6
	word := g.unconsumedBits[w] & (^uint64(0) >> (63 - uint(pos&63)))
	if w == minW {
		word &^= (uint64(1) << uint(minPos&63)) - 1
	}
	if word != 0 {
		return (w << 6) + (63 - bits.LeadingZeros64(word))
	}
	for w--; w >= minW; w-- {
		word = g.unconsumedBits[w]
		if w == minW {
			word &^= (uint64(1) << uint(minPos&63)) - 1
		}
		if word != 0 {
			return (w << 6) + (63 - bits.LeadingZeros64(word))
		}
	}
	return -1
}

func (g *overlapShapeGroup) nextUnconsumed(pos, maxPos int) int {
	if pos > maxPos || len(g.unconsumedBits) == 0 {
		return maxPos + 1
	}
	w := pos >> 6
	maxW := maxPos >> 6
	word := g.unconsumedBits[w] &^ ((uint64(1) << uint(pos&63)) - 1)
	if w == maxW {
		word &= ^uint64(0) >> (63 - uint(maxPos&63))
	}
	if word != 0 {
		return (w << 6) + bits.TrailingZeros64(word)
	}
	for w++; w <= maxW; w++ {
		word = g.unconsumedBits[w]
		if w == maxW {
			word &= ^uint64(0) >> (63 - uint(maxPos&63))
		}
		if word != 0 {
			return (w << 6) + bits.TrailingZeros64(word)
		}
	}
	return maxPos + 1
}

type overlapPreWinEntry struct {
	mIdx     int32
	owner    int32
	ownerEnd int64
}

type overlapExactGroup struct {
	shapeGroup     int32
	comp           int32
	isRead         bool
	isWrite        bool
	useExactRoute  bool
	unplanned      bool            // true when len(mockIdxs) > eligible covering windows in a singleExact burst
	eligibleRoutes map[string]bool // nil => all windows in comp are eligible
	mockIdxs       []int32         // indices into op.mocks, strictly ascending (recorded order)
}

type overlapShapePlanStats struct {
	overlapCount    int
	groupedCount    int
	uniqueCount     int
	noKeyCount      int
	groupCount      int
	exactGroupCount int
	reason          string
}

type overlapPlanHeapItem struct {
	wIdx  int32
	count int32
	start int64
	end   int64
}

// initOverlapShapePlan computes connected overlap components and, when
// ownership was derived from windows (fromWindows == true), groups recordings
// by shape key and partitions each shape group into exact-request subgroups,
// running one-pass sweep-line min-heap plans. Always returns explicit
// diagnostic stats so the caller logs why planning is active or inactive.
func (op *overlapPlan) initOverlapShapePlan(fromWindows bool, mockObjs []*models.Mock) overlapShapePlanStats {
	var st overlapShapePlanStats
	nW := len(op.wins)
	if nW < 2 || len(op.mocks) == 0 {
		st.reason = "no overlapping test windows"
		return st
	}

	// Build connected overlap components in one O(W) sweep over sorted windows.
	// Strict overlap: wins[i].start < compEnd. Boundary-touching (==) starts a
	// new component, so non-overlapping tests stay in size-1 components.
	compID := make([]int32, nW)
	var compWinStart, compWinEnd, compSize []int32
	var compMaxEnd []int64
	curComp := int32(0)
	compWinStart = append(compWinStart, 0)
	curEnd := op.wins[0].end
	curSz := int32(1)
	compID[0] = 0
	for i := 1; i < nW; i++ {
		if op.wins[i].start < curEnd {
			compID[i] = curComp
			curSz++
			if op.wins[i].end > curEnd {
				curEnd = op.wins[i].end
			}
		} else {
			compWinEnd = append(compWinEnd, int32(i))
			compSize = append(compSize, curSz)
			compMaxEnd = append(compMaxEnd, curEnd)
			curComp++
			compWinStart = append(compWinStart, int32(i))
			compID[i] = curComp
			curEnd = op.wins[i].end
			curSz = 1
		}
	}
	compWinEnd = append(compWinEnd, int32(nW))
	compSize = append(compSize, curSz)
	compMaxEnd = append(compMaxEnd, curEnd)

	op.compID = compID
	op.compWinStart = compWinStart
	op.compWinEnd = compWinEnd
	op.compSize = compSize

	if !fromWindows {
		st.reason = "explicit mappings.yaml owns overlapping recordings"
		return st
	}
	op.fromWindows = true
	if len(mockObjs) != len(op.mocks) {
		st.reason = "mock objects unavailable for shape planning"
		return st
	}

	// Assign each mock inside a connected overlap component (size >= 2) to its
	// component (disjoint intervals -> single forward pointer, O(M + C)).
	nM := len(op.mocks)
	nC := len(compSize)
	mockComp := make([]int32, nM)
	mockUncertain := make([]bool, nM)
	fineHashes := make([]uint64, nM)
	exactHashes := make([]uint64, nM)
	coarseHashes := make([]uint64, nM)
	hasCoarse := make([]bool, nM)
	mockIsWrite := make([]bool, nM)
	for i := range mockComp {
		mockComp[i] = -1
	}

	var groups []overlapShapeGroup
	groupByKey := make(map[overlapShapeKey]int32)
	var cursorShape map[overlapShapeKey]bool
	cPtr := 0
	for mIdx, m := range op.mocks {
		for cPtr < nC && compMaxEnd[cPtr] < m.at {
			cPtr++
		}
		if cPtr >= nC || op.wins[compWinStart[cPtr]].start > m.at {
			continue
		}
		if compSize[cPtr] < 2 {
			continue
		}
		st.overlapCount++
		mockComp[mIdx] = int32(cPtr)
		mockUncertain[mIdx] = op.atHasStrictOverlap(m.at)
		shapeHash, exactHash, coarseHash, isRead, cls, ok := mockObjs[mIdx].OverlapKeysWithClass()
		if !ok {
			st.noKeyCount++
			continue
		}
		if cls == models.OutsideCallCursor {
			if cursorShape == nil {
				cursorShape = make(map[overlapShapeKey]bool)
			}
			cursorShape[overlapShapeKey{comp: int32(cPtr), hash: shapeHash}] = true
			continue
		}
		isWrite := cls == models.OutsideCallWrite
		isHTTP := mockObjs[mIdx].Kind == models.HTTP || mockObjs[mIdx].Kind == models.HTTP2
		fineHashes[mIdx] = shapeHash
		exactHashes[mIdx] = exactHash
		coarseHashes[mIdx] = coarseHash
		hasCoarse[mIdx] = true
		mockIsWrite[mIdx] = isWrite
		key := overlapShapeKey{comp: int32(cPtr), hash: shapeHash}
		if gID, exists := groupByKey[key]; exists {
			groups[gID].mockIdxs = append(groups[gID].mockIdxs, int32(mIdx))
			if !isRead {
				groups[gID].isRead = false
			}
			if !isWrite {
				groups[gID].isWrite = false
			}
			if !isHTTP {
				groups[gID].isHTTP = false
			}
		} else {
			gID = int32(len(groups))
			groupByKey[key] = gID
			groups = append(groups, overlapShapeGroup{
				comp:     int32(cPtr),
				isRead:   isRead,
				isWrite:  isWrite,
				isHTTP:   isHTTP,
				mockIdxs: []int32{int32(mIdx)},
			})
		}
	}

	op.mockComp = mockComp
	op.mockUncertain = mockUncertain

	// Leave any group whose shape carried a cursor continuation call (e.g. the
	// terminal SELECT page of a PORTAL_SUSPENDED cursor) ungrouped so every
	// page of the cursor stays in recorded order via winUngroupedToConcurrent.
	if len(cursorShape) > 0 {
		kept := groups[:0]
		for _, g := range groups {
			if cursorShape[overlapShapeKey{comp: g.comp, hash: fineHashes[g.mockIdxs[0]]}] {
				continue
			}
			kept = append(kept, g)
		}
		groups = kept
	}

	// Pass 1: collect multi-recording fine-shape groups (len >= 2) and
	// singletons (len == 1). Map each fine group's coarse key so Pass-2
	// singletons sharing the same coarse key (e.g. duration_ms 17 beside 4, 4
	// or elapsed_ms 15 beside 12, 12) merge into that fine group instead of
	// staying ungrouped and reordering a test's own calls.
	var fineGroups []overlapShapeGroup
	var singletons []overlapShapeGroup
	var fineByCoarse map[overlapShapeKey]int32
	for _, g := range groups {
		if len(g.mockIdxs) < 2 {
			singletons = append(singletons, g)
			continue
		}
		fgID := int32(len(fineGroups))
		fineGroups = append(fineGroups, g)
		first := g.mockIdxs[0]
		if hasCoarse[first] {
			if fineByCoarse == nil {
				fineByCoarse = make(map[overlapShapeKey]int32)
			}
			ck := overlapShapeKey{comp: g.comp, hash: coarseHashes[first]}
			if prev, exists := fineByCoarse[ck]; !exists {
				fineByCoarse[ck] = fgID
			} else if prev != fgID {
				fineByCoarse[ck] = -2 // ambiguous coarse key across multiple fine groups
			}
		}
	}

	// Pass 2: merge singletons into an unambiguous matching fine group, or
	// group remaining singletons by coarse template key.
	var fineMerged []bool
	var coarseGroups []overlapShapeGroup
	var coarseByKey map[overlapShapeKey]int32
	for _, sg := range singletons {
		mIdx := sg.mockIdxs[0]
		if !hasCoarse[mIdx] {
			st.uniqueCount++
			continue
		}
		ck := overlapShapeKey{comp: sg.comp, hash: coarseHashes[mIdx]}
		if fineByCoarse != nil {
			// Keep read singletons out of read fine groups (e.g. GET /item?id=2
			// stays out of GET /item?id=1's repeated read group) and keep
			// non-read singletons from flipping a read fine group to non-read.
			if fgID, ok := fineByCoarse[ck]; ok && fgID >= 0 && !sg.isRead && !fineGroups[fgID].isRead {
				fineGroups[fgID].mockIdxs = append(fineGroups[fgID].mockIdxs, mIdx)
				if !sg.isRead {
					fineGroups[fgID].isRead = false
				}
				if !sg.isWrite {
					fineGroups[fgID].isWrite = false
				}
				if !sg.isHTTP {
					fineGroups[fgID].isHTTP = false
				}
				if fineMerged == nil {
					fineMerged = make([]bool, len(fineGroups))
				}
				fineMerged[fgID] = true
				continue
			}
		}
		if coarseByKey == nil {
			coarseByKey = make(map[overlapShapeKey]int32)
		}
		if cgID, exists := coarseByKey[ck]; exists {
			coarseGroups[cgID].mockIdxs = append(coarseGroups[cgID].mockIdxs, mIdx)
			if !sg.isRead {
				coarseGroups[cgID].isRead = false
			}
			if !sg.isWrite {
				coarseGroups[cgID].isWrite = false
			}
			if !sg.isHTTP {
				coarseGroups[cgID].isHTTP = false
			}
		} else {
			cgID = int32(len(coarseGroups))
			coarseByKey[ck] = cgID
			coarseGroups = append(coarseGroups, overlapShapeGroup{
				comp:     sg.comp,
				isRead:   sg.isRead,
				isWrite:  sg.isWrite,
				isHTTP:   sg.isHTTP,
				mockIdxs: []int32{mIdx},
			})
		}
	}

	compact := make([]overlapShapeGroup, 0, len(fineGroups)+len(coarseGroups))
	for i := range fineGroups {
		g := fineGroups[i]
		anyUncertain := false
		for _, mIdx := range g.mockIdxs {
			if mockUncertain[mIdx] {
				anyUncertain = true
				break
			}
		}
		if anyUncertain {
			if fineMerged != nil && fineMerged[i] {
				sort.Slice(g.mockIdxs, func(a, b int) bool { return g.mockIdxs[a] < g.mockIdxs[b] })
			}
			st.groupedCount += len(g.mockIdxs)
			compact = append(compact, g)
		} else {
			st.uniqueCount += len(g.mockIdxs)
		}
	}
	for _, cg := range coarseGroups {
		if len(cg.mockIdxs) < 2 {
			st.uniqueCount += len(cg.mockIdxs)
			continue
		}
		anyUncertain := false
		for _, mIdx := range cg.mockIdxs {
			if mockUncertain[mIdx] {
				anyUncertain = true
				break
			}
		}
		if anyUncertain {
			sort.Slice(cg.mockIdxs, func(i, j int) bool { return cg.mockIdxs[i] < cg.mockIdxs[j] })
			st.groupedCount += len(cg.mockIdxs)
			compact = append(compact, cg)
		} else {
			st.uniqueCount += len(cg.mockIdxs)
		}
	}
	if len(compact) == 0 {
		op.markUngroupedComponentsLocked(nil)
		switch {
		case st.overlapCount == 0:
			st.reason = "no recordings inside overlap components"
		case st.noKeyCount == st.overlapCount:
			st.reason = "all overlap recordings have no call-shape key"
		default:
			st.reason = "no repeated call shapes in overlap components"
		}
		return st
	}

	mockGroup := make([]int32, nM)
	mockExactGroup := make([]int32, nM)
	shapePlanned := make([]int32, nM)
	exactPlanned := make([]int32, nM)
	consumedBy := make([]int32, nM)
	releasedOwner := make([]int32, nM)
	for i := 0; i < nM; i++ {
		mockGroup[i] = -1
		mockExactGroup[i] = -1
		shapePlanned[i] = -1
		exactPlanned[i] = -1
		consumedBy[i] = -1
		releasedOwner[i] = -1
	}

	var compSched []*models.WindowSchedule
	getCompSched := func(c int32) *models.WindowSchedule {
		if compSched == nil {
			compSched = make([]*models.WindowSchedule, nC)
		}
		if compSched[c] != nil {
			return compSched[c]
		}
		ws, we := int(compWinStart[c]), int(compWinEnd[c])
		tws := make([]models.TestWindow, we-ws)
		for i := ws; i < we; i++ {
			w := op.wins[i]
			tws[i-ws] = models.TestWindow{
				TestCase: w.test,
				Start:    time.Unix(0, w.start).UTC(),
				End:      time.Unix(0, w.end).UTC(),
			}
		}
		compSched[c] = models.NewWindowSchedule(tws)
		return compSched[c]
	}

	winNormRt := make([]string, nW)
	for i := 0; i < nW; i++ {
		winNormRt[i] = normalizeOverlapPathIDs(op.winRoute(int32(i), false))
	}
	op.winNormRoute = winNormRt

	routeHasAlone, routeAloneFine, routeAloneCoarse := op.computeAloneRouteShapes(mockObjs, compWinStart, compWinEnd, compSize)

	// Partition each shape group into exact-request subgroups by exactHash
	// and mark every group unplanned so sweep-line planning is inactive.
	// Populate releasedOwner for every grouped recording using
	// models.WindowSchedule (OwnerOfSpan, fallback OwnerOf) so Pass 1 offers
	// the test's own recordings first and Pass 2a offers remaining in-window
	// recordings in recorded order. When alone windows of another route in
	// the recording show zero calls of a group's shape, exclude that route
	// from owning recordings of this group (positive proof on any alone window
	// keeps it eligible; absence of alone windows keeps it eligible).
	exactGroups := make([]overlapExactGroup, 0, len(compact))
	var exactIdxByHash map[uint64]int32
	for gID := range compact {
		g := &compact[gID]

		firstExact := exactHashes[g.mockIdxs[0]]
		allSame := true
		for _, mIdx := range g.mockIdxs {
			mockGroup[mIdx] = int32(gID)
			if exactHashes[mIdx] != firstExact {
				allSame = false
			}
		}
		if allSame {
			g.singleExact = true
			egID := int32(len(exactGroups))
			exactGroups = append(exactGroups, overlapExactGroup{
				shapeGroup: int32(gID),
				comp:       g.comp,
				isRead:     g.isRead,
				isWrite:    g.isWrite,
				unplanned:  true,
				mockIdxs:   g.mockIdxs,
			})
			for _, mIdx := range g.mockIdxs {
				mockExactGroup[mIdx] = egID
			}
		} else {
			if exactIdxByHash == nil {
				exactIdxByHash = make(map[uint64]int32, len(g.mockIdxs))
			} else {
				clear(exactIdxByHash)
			}
			for _, mIdx := range g.mockIdxs {
				eh := exactHashes[mIdx]
				if egID, exists := exactIdxByHash[eh]; exists {
					exactGroups[egID].mockIdxs = append(exactGroups[egID].mockIdxs, mIdx)
					if !mockIsWrite[mIdx] {
						exactGroups[egID].isWrite = false
					}
					mockExactGroup[mIdx] = egID
				} else {
					egID = int32(len(exactGroups))
					exactIdxByHash[eh] = egID
					exactGroups = append(exactGroups, overlapExactGroup{
						shapeGroup: int32(gID),
						comp:       g.comp,
						isRead:     g.isRead,
						isWrite:    mockIsWrite[mIdx],
						unplanned:  true,
						mockIdxs:   []int32{mIdx},
					})
					mockExactGroup[mIdx] = egID
				}
			}
		}

		g.unplanned = true
		g.initUnconsumedBits()
		sched := getCompSched(g.comp)
		ws := compWinStart[g.comp]
		we := compWinEnd[g.comp]

		var filtSched *models.WindowSchedule
		var filtOrig []int32
		routeFiltered := false
		if len(routeHasAlone) > 0 {
			routeHasShape := func(rt string) bool {
				for _, mIdx := range g.mockIdxs {
					if routeAloneFine[overlapRouteHashKey{route: rt, hash: fineHashes[mIdx]}] {
						return true
					}
					if hasCoarse[mIdx] && routeAloneCoarse[overlapRouteHashKey{route: rt, hash: coarseHashes[mIdx]}] {
						return true
					}
				}
				return false
			}
			var excludedRoutes map[string]bool
			for i := int(ws); i < int(we); i++ {
				rt := winNormRt[i]
				if rt == "" || !routeHasAlone[rt] {
					continue
				}
				if excludedRoutes != nil && excludedRoutes[rt] {
					continue
				}
				if g.aloneProvenRoutes != nil && g.aloneProvenRoutes[rt] {
					continue
				}
				if routeHasShape(rt) {
					if g.aloneProvenRoutes == nil {
						g.aloneProvenRoutes = make(map[string]bool)
					}
					g.aloneProvenRoutes[rt] = true
					continue
				}
				if excludedRoutes == nil {
					excludedRoutes = make(map[string]bool)
				}
				excludedRoutes[rt] = true
			}
			if len(excludedRoutes) > 0 {
				routeFiltered = true
				g.routeFiltered = true
				tws := make([]models.TestWindow, 0, int(we-ws))
				filtOrig = make([]int32, 0, int(we-ws))
				for i := int(ws); i < int(we); i++ {
					if excludedRoutes[winNormRt[i]] {
						continue
					}
					w := op.wins[i]
					tws = append(tws, models.TestWindow{
						TestCase: w.test,
						Start:    time.Unix(0, w.start).UTC(),
						End:      time.Unix(0, w.end).UTC(),
					})
					filtOrig = append(filtOrig, int32(i))
				}
				if len(tws) > 0 {
					filtSched = models.NewWindowSchedule(tws)
				}
			}
		}

		for _, mIdx := range g.mockIdxs {
			m := op.mocks[mIdx]
			atT := time.Unix(0, m.at).UTC()
			var resT time.Time
			if m.resAt > m.at {
				resT = time.Unix(0, m.resAt).UTC()
			}
			if routeFiltered {
				if filtSched != nil {
					if idx, ok := filtSched.OwnerOfSpan(atT, resT); ok {
						releasedOwner[mIdx] = filtOrig[idx]
					} else if idx, _, ok := filtSched.OwnerOf(atT, 0); ok {
						releasedOwner[mIdx] = filtOrig[idx]
					}
				}
				continue
			}
			if idx, ok := sched.OwnerOfSpan(atT, resT); ok {
				releasedOwner[mIdx] = ws + int32(idx)
			} else if idx, _, ok := sched.OwnerOf(atT, 0); ok {
				releasedOwner[mIdx] = ws + int32(idx)
			}
		}
	}

	mockGroupPos := make([]int32, nM)
	for i := range mockGroupPos {
		mockGroupPos[i] = -1
	}
	for gID := range compact {
		for pos, mIdx := range compact[gID].mockIdxs {
			mockGroupPos[mIdx] = int32(pos)
		}
	}

	op.hasGroups = true
	op.mockGroup = mockGroup
	op.mockGroupPos = mockGroupPos
	op.mockExactGroup = mockExactGroup
	op.releasedOwner = releasedOwner
	op.groups = compact
	op.exactGroups = exactGroups
	if len(exactGroups) > 0 && len(op.compSize) > 0 {
		var compExactGroups [][]int32
		mockExactPos := make([]int32, nM)
		egFreeBits := make([][]uint64, len(exactGroups))
		for egID, eg := range exactGroups {
			if len(eg.mockIdxs) > 0 {
				words := make([]uint64, (len(eg.mockIdxs)+63)>>6)
				for pos, mIdx := range eg.mockIdxs {
					mockExactPos[mIdx] = int32(pos)
					words[pos>>6] |= 1 << (uint(pos) & 63)
				}
				egFreeBits[egID] = words
			}
			if eg.comp < 0 || int(eg.comp) >= len(op.compSize) || op.compSize[eg.comp] < 2 {
				continue
			}
			if compExactGroups == nil {
				compExactGroups = make([][]int32, len(op.compSize))
			}
			compExactGroups[eg.comp] = append(compExactGroups[eg.comp], int32(egID))
		}
		op.compExactGroups = compExactGroups
		op.mockExactPos = mockExactPos
		op.egFreeBits = egFreeBits
	}
	op.shapePlanned = shapePlanned
	op.exactPlanned = exactPlanned
	op.consumedBy = consumedBy
	op.finished = make([]bool, nW)
	op.shapeDirty = make([]bool, len(compact))
	op.exactDirty = make([]bool, len(exactGroups))
	op.shapeStatGen = make([]uint32, len(compact))
	op.shapeInWinStolen = make([]int32, len(compact))
	op.planScratch = make([]overlapPlanHeapItem, 0, overlapPlanLinearMaxWindows)
	op.markUngroupedComponentsLocked(mockGroup)

	for egID := range exactGroups {
		if len(exactGroups[egID].mockIdxs) >= 2 {
			op.planExactGroupLocked(int32(egID))
		}
	}
	for gID := range compact {
		if !compact[gID].singleExact {
			op.planShapeGroupLocked(int32(gID))
		}
	}
	st.groupCount = len(compact)
	st.exactGroupCount = len(exactGroups)
	st.reason = "active"
	return st
}

func (op *overlapPlan) winRoute(wIdx int32, useExact bool) string {
	if useExact {
		return op.wins[wIdx].exactRoute
	}
	return op.wins[wIdx].route
}

// planMockSliceLocked assigns every unconsumed mock in mockIdxs (belonging to
// overlap component c) to an unfinished eligible open test in recorded order,
// preferring open tests whose own answer came AFTER the call's answer
// (w.end >= m.resAt, falling back to any eligible open window if none is
// left), picking the test with the fewest planned mocks so far. Among ties at
// the minimum count, let S be the test with earliest start and E be the test
// with earliest end: pick S when (at - S.start) < 1/2 * (E.end - resAt),
// otherwise pick E.
//
// Uses a cache-local in-place linear sweep for small components (<= 32 windows)
// and O((|W_c| + |mockIdxs|) log |active|) dual min-heaps for larger ones.
func (op *overlapPlan) planMockSliceLocked(c int32, elig map[string]bool, useExactRoute bool, mockIdxs []int32, dst []int32) {
	wStart := int(op.compWinStart[c])
	wEnd := int(op.compWinEnd[c])
	if wEnd-wStart > overlapPlanLinearMaxWindows {
		op.planMockSliceHeapLocked(wStart, wEnd, elig, useExactRoute, mockIdxs, dst)
		return
	}
	op.planMockSliceLinearLocked(wStart, wEnd, elig, useExactRoute, mockIdxs, dst)
}

func (op *overlapPlan) planMockSliceLinearLocked(wStart, wEnd int, elig map[string]bool, useExactRoute bool, mockIdxs []int32, dst []int32) {
	active := op.planScratch[:0]
	wPtr := wStart

	for _, mIdx := range mockIdxs {
		if op.consumedBy[mIdx] >= 0 {
			dst[mIdx] = -1
			continue
		}
		at := op.mocks[mIdx].at
		for wPtr < wEnd && op.wins[wPtr].start <= at {
			if !op.finished[wPtr] && op.wins[wPtr].end >= at && (elig == nil || elig[op.winRoute(int32(wPtr), useExactRoute)]) {
				active = append(active, overlapPlanHeapItem{
					wIdx:  int32(wPtr),
					count: 0,
					start: op.wins[wPtr].start,
					end:   op.wins[wPtr].end,
				})
			}
			wPtr++
		}
		resAt := op.mocks[mIdx].resAt
		wantRes := resAt > at
		keep := 0
		bestPrefE, bestPrefS := -1, -1
		bestAnyE, bestAnyS := -1, -1
		for i := 0; i < len(active); i++ {
			it := active[i]
			if it.end < at {
				continue
			}
			idx := keep
			active[idx] = it
			keep++

			if wantRes && it.end >= resAt {
				if bestPrefE < 0 || it.count < active[bestPrefE].count {
					bestPrefE, bestPrefS = idx, idx
				} else if it.count == active[bestPrefE].count {
					if it.end < active[bestPrefE].end || (it.end == active[bestPrefE].end && it.wIdx < active[bestPrefE].wIdx) {
						bestPrefE = idx
					}
					if it.start < active[bestPrefS].start || (it.start == active[bestPrefS].start && (it.end < active[bestPrefS].end || (it.end == active[bestPrefS].end && it.wIdx < active[bestPrefS].wIdx))) {
						bestPrefS = idx
					}
				}
			}
			if bestPrefE < 0 {
				if bestAnyE < 0 || it.count < active[bestAnyE].count {
					bestAnyE, bestAnyS = idx, idx
				} else if it.count == active[bestAnyE].count {
					if it.end < active[bestAnyE].end || (it.end == active[bestAnyE].end && it.wIdx < active[bestAnyE].wIdx) {
						bestAnyE = idx
					}
					if it.start < active[bestAnyS].start || (it.start == active[bestAnyS].start && (it.end < active[bestAnyS].end || (it.end == active[bestAnyS].end && it.wIdx < active[bestAnyS].wIdx))) {
						bestAnyS = idx
					}
				}
			}
		}
		active = active[:keep]
		if len(active) == 0 {
			dst[mIdx] = -1
			continue
		}
		bestE, bestS := bestAnyE, bestAnyS
		if bestPrefE >= 0 {
			bestE, bestS = bestPrefE, bestPrefS
		}
		pickIdx := bestE
		if bestS != bestE {
			endRef := resAt
			if endRef < at {
				endRef = at
			}
			dStart := at - active[bestS].start
			dEnd := active[bestE].end - endRef
			if dStart >= 0 && dEnd > 0 && dStart <= math.MaxInt64/2 && 2*dStart < dEnd {
				pickIdx = bestS
			}
		}
		dst[mIdx] = active[pickIdx].wIdx
		active[pickIdx].count++
	}
	op.planScratch = active[:0]
}

type overlapEndHeap []overlapPlanHeapItem

func (h overlapEndHeap) less(i, j int) bool {
	if h[i].count != h[j].count {
		return h[i].count < h[j].count
	}
	if h[i].end != h[j].end {
		return h[i].end < h[j].end
	}
	return h[i].wIdx < h[j].wIdx
}

func (h *overlapEndHeap) pushItem(it overlapPlanHeapItem) {
	*h = append(*h, it)
	s := *h
	j := len(s) - 1
	for j > 0 {
		p := (j - 1) / 2
		if !s.less(j, p) {
			break
		}
		s[p], s[j] = s[j], s[p]
		j = p
	}
}

func (h *overlapEndHeap) popTop() overlapPlanHeapItem {
	s := *h
	top := s[0]
	n := len(s) - 1
	if n == 0 {
		*h = s[:0]
		return top
	}
	s[0] = s[n]
	s = s[:n]
	i := 0
	for {
		c := 2*i + 1
		if c >= n {
			break
		}
		if c+1 < n && s.less(c+1, c) {
			c++
		}
		if !s.less(c, i) {
			break
		}
		s[i], s[c] = s[c], s[i]
		i = c
	}
	*h = s
	return top
}

type overlapStartHeap []overlapPlanHeapItem

func (h overlapStartHeap) less(i, j int) bool {
	if h[i].count != h[j].count {
		return h[i].count < h[j].count
	}
	if h[i].start != h[j].start {
		return h[i].start < h[j].start
	}
	if h[i].end != h[j].end {
		return h[i].end < h[j].end
	}
	return h[i].wIdx < h[j].wIdx
}

func (h *overlapStartHeap) pushItem(it overlapPlanHeapItem) {
	*h = append(*h, it)
	s := *h
	j := len(s) - 1
	for j > 0 {
		p := (j - 1) / 2
		if !s.less(j, p) {
			break
		}
		s[p], s[j] = s[j], s[p]
		j = p
	}
}

func (h *overlapStartHeap) popTop() overlapPlanHeapItem {
	s := *h
	top := s[0]
	n := len(s) - 1
	if n == 0 {
		*h = s[:0]
		return top
	}
	s[0] = s[n]
	s = s[:n]
	i := 0
	for {
		c := 2*i + 1
		if c >= n {
			break
		}
		if c+1 < n && s.less(c+1, c) {
			c++
		}
		if !s.less(c, i) {
			break
		}
		s[i], s[c] = s[c], s[i]
		i = c
	}
	*h = s
	return top
}

// planMockSliceHeapLocked runs the exact same sweep-line assignment as
// planMockSliceLinearLocked in O((|W_c| + |mockIdxs|) log |active|) using dual
// typed min-heaps (earliest-end and earliest-start) with lazy stale/expired
// entry pruning.
func (op *overlapPlan) planMockSliceHeapLocked(wStart, wEnd int, elig map[string]bool, useExactRoute bool, mockIdxs []int32, dst []int32) {
	winLen := wEnd - wStart
	if cap(op.planCounts) < winLen {
		op.planCounts = make([]int32, winLen)
	} else {
		op.planCounts = op.planCounts[:winLen]
		clear(op.planCounts)
	}
	counts := op.planCounts
	heapE := overlapEndHeap(op.planHeapE[:0])
	heapS := overlapStartHeap(op.planHeapS[:0])
	defE := op.planDeferredE[:0]
	defS := op.planDeferredS[:0]
	wPtr := wStart

	cleanTopE := func(at int64) {
		for len(heapE) > 0 {
			top := heapE[0]
			if top.end < at || top.count != counts[int(top.wIdx)-wStart] {
				heapE.popTop()
				continue
			}
			break
		}
	}
	cleanTopS := func(at int64) {
		for len(heapS) > 0 {
			top := heapS[0]
			if top.end < at || top.count != counts[int(top.wIdx)-wStart] {
				heapS.popTop()
				continue
			}
			break
		}
	}

	for _, mIdx := range mockIdxs {
		if op.consumedBy[mIdx] >= 0 {
			dst[mIdx] = -1
			continue
		}
		at := op.mocks[mIdx].at
		for wPtr < wEnd && op.wins[wPtr].start <= at {
			if !op.finished[wPtr] && op.wins[wPtr].end >= at && (elig == nil || elig[op.winRoute(int32(wPtr), useExactRoute)]) {
				it := overlapPlanHeapItem{
					wIdx:  int32(wPtr),
					count: 0,
					start: op.wins[wPtr].start,
					end:   op.wins[wPtr].end,
				}
				heapE.pushItem(it)
				heapS.pushItem(it)
			}
			wPtr++
		}
		cleanTopE(at)
		if len(heapE) == 0 {
			dst[mIdx] = -1
			continue
		}
		resAt := op.mocks[mIdx].resAt
		var bestE, bestS overlapPlanHeapItem
		if resAt > at && heapE[0].end < resAt {
			defE = defE[:0]
			for len(heapE) > 0 {
				top := heapE[0]
				if top.end < at || top.count != counts[int(top.wIdx)-wStart] {
					heapE.popTop()
					continue
				}
				if top.end >= resAt {
					break
				}
				defE = append(defE, heapE.popTop())
			}
			if len(heapE) > 0 {
				bestE = heapE[0]
				defS = defS[:0]
				for len(heapS) > 0 {
					top := heapS[0]
					if top.end < at || top.count != counts[int(top.wIdx)-wStart] {
						heapS.popTop()
						continue
					}
					if top.count > bestE.count || (top.count == bestE.count && top.end >= resAt) {
						break
					}
					defS = append(defS, heapS.popTop())
				}
				if len(heapS) > 0 && heapS[0].count == bestE.count && heapS[0].end >= resAt {
					bestS = heapS[0]
				} else {
					bestS = bestE
				}
				for _, it := range defS {
					heapS.pushItem(it)
				}
				for _, it := range defE {
					heapE.pushItem(it)
				}
			} else {
				for _, it := range defE {
					heapE.pushItem(it)
				}
				cleanTopE(at)
				bestE = heapE[0]
				cleanTopS(at)
				if len(heapS) > 0 && heapS[0].count == bestE.count {
					bestS = heapS[0]
				} else {
					bestS = bestE
				}
			}
		} else {
			bestE = heapE[0]
			cleanTopS(at)
			if resAt > at && len(heapS) > 0 && heapS[0].end < resAt {
				defS = defS[:0]
				for len(heapS) > 0 {
					top := heapS[0]
					if top.end < at || top.count != counts[int(top.wIdx)-wStart] {
						heapS.popTop()
						continue
					}
					if top.count > bestE.count || (top.count == bestE.count && top.end >= resAt) {
						break
					}
					defS = append(defS, heapS.popTop())
				}
				if len(heapS) > 0 && heapS[0].count == bestE.count && heapS[0].end >= resAt {
					bestS = heapS[0]
				} else {
					bestS = bestE
				}
				for _, it := range defS {
					heapS.pushItem(it)
				}
			} else if len(heapS) > 0 && heapS[0].count == bestE.count {
				bestS = heapS[0]
			} else {
				bestS = bestE
			}
		}

		pick := bestE
		if bestS.wIdx != bestE.wIdx {
			endRef := resAt
			if endRef < at {
				endRef = at
			}
			dStart := at - bestS.start
			dEnd := bestE.end - endRef
			if dStart >= 0 && dEnd > 0 && dStart <= math.MaxInt64/2 && 2*dStart < dEnd {
				pick = bestS
			}
		}
		dst[mIdx] = pick.wIdx
		nc := counts[int(pick.wIdx)-wStart] + 1
		counts[int(pick.wIdx)-wStart] = nc
		updated := overlapPlanHeapItem{
			wIdx:  pick.wIdx,
			count: nc,
			start: pick.start,
			end:   pick.end,
		}
		heapE.pushItem(updated)
		heapS.pushItem(updated)
	}
	op.planHeapE = heapE[:0]
	op.planHeapS = heapS[:0]
	op.planDeferredE = defE[:0]
	op.planDeferredS = defS[:0]
}

func (op *overlapPlan) planShapeGroupLocked(gID int32) {
	g := &op.groups[gID]
	if g.unplanned {
		for _, mIdx := range g.mockIdxs {
			op.shapePlanned[mIdx] = -1
		}
		op.shapeDirty[gID] = false
		return
	}
	op.planMockSliceLocked(g.comp, g.eligibleRoutes, g.useExactRoute, g.mockIdxs, op.shapePlanned)
	op.shapeDirty[gID] = false
}

func (op *overlapPlan) planExactGroupLocked(egID int32) {
	eg := &op.exactGroups[egID]
	if eg.unplanned {
		for _, mIdx := range eg.mockIdxs {
			op.exactPlanned[mIdx] = -1
		}
		op.exactDirty[egID] = false
		return
	}
	op.planMockSliceLocked(eg.comp, eg.eligibleRoutes, eg.useExactRoute, eg.mockIdxs, op.exactPlanned)
	op.exactDirty[egID] = false
}

// resetOverlapForRetryCycle clears per-cycle finished and consumed tracking on
// overlapPlan when RetryPassing rewinds the consumed history for a new cycle,
// so no test on cycle N+1 observes stale completion or consumption from cycle N.
func (p *exactPlan) resetOverlapForRetryCycle() {
	if p == nil || p.overlap == nil || (!p.overlap.hasGroups && !p.overlap.hasForced) {
		return
	}
	op := p.overlap
	op.mu.Lock()
	defer op.mu.Unlock()
	clear(op.finished)
	for i := range op.finEndSeg {
		op.finEndSeg[i] = math.MinInt64
	}
	op.rebuildSelUnfinSegLocked()
	for i := range op.consumedBy {
		op.consumedBy[i] = -1
	}
	if !op.hasGroups {
		return
	}
	for gID := range op.groups {
		op.groups[gID].initUnconsumedBits()
		if !op.groups[gID].singleExact {
			op.shapeDirty[gID] = true
		}
	}
	for egID, eg := range op.exactGroups {
		if egID < len(op.egFreeBits) && len(op.egFreeBits[egID]) > 0 {
			words := op.egFreeBits[egID]
			clear(words)
			for pos := range eg.mockIdxs {
				words[pos>>6] |= 1 << (uint(pos) & 63)
			}
		}
		if len(eg.mockIdxs) >= 2 {
			op.exactDirty[egID] = true
		}
	}
}

// noteOverlapBegin clears prior finished/consumed state when test is retried
// so a retried test receives the same deterministic plan as its first run.
func (p *exactPlan) noteOverlapBegin(name string) {
	if p == nil || p.overlap == nil || (!p.overlap.hasGroups && !p.overlap.hasForced) || name == "" {
		return
	}
	op := p.overlap
	op.ensureWinIndex()
	wIdx, ok := op.winIdxByTest[name]
	if !ok {
		return
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if !op.finished[wIdx] {
		return
	}
	op.setFinishedWindowLocked(wIdx, false)
	for mIdx, by := range op.consumedBy {
		if by == wIdx {
			op.consumedBy[mIdx] = -1
			if !op.hasGroups {
				continue
			}
			if gID := op.mockGroup[mIdx]; gID >= 0 {
				if pos := op.mockGroupPos[mIdx]; pos >= 0 {
					op.groups[gID].unconsumedBits[pos>>6] |= uint64(1) << uint(pos&63)
				}
			}
			if egID := op.mockExactGroup[mIdx]; egID >= 0 {
				if int(egID) < len(op.egFreeBits) && mIdx < len(op.mockExactPos) {
					pos := op.mockExactPos[mIdx]
					op.egFreeBits[egID][pos>>6] |= 1 << (uint(pos) & 63)
				}
				if len(op.exactGroups[egID].mockIdxs) >= 2 {
					op.exactDirty[egID] = true
				}
			}
			if gID := op.mockGroup[mIdx]; gID >= 0 && !op.groups[gID].singleExact {
				op.shapeDirty[gID] = true
			}
		}
	}
	if !op.hasGroups {
		return
	}
	// Also dirty any group containing unconsumed grouped mocks inside wIdx's
	// window (handles retry after a 0-mock failed first attempt).
	w := op.wins[wIdx]
	startIdx := sort.Search(len(op.mocks), func(i int) bool { return op.mocks[i].at >= w.start })
	for i := startIdx; i < len(op.mocks) && op.mocks[i].at <= w.end; i++ {
		if op.consumedBy[i] >= 0 || op.mockGroup[i] < 0 {
			continue
		}
		if egID := op.mockExactGroup[i]; egID >= 0 && len(op.exactGroups[egID].mockIdxs) >= 2 {
			op.exactDirty[egID] = true
		}
		if gID := op.mockGroup[i]; !op.groups[gID].singleExact {
			op.shapeDirty[gID] = true
		}
	}
}

// noteOverlapDone records test completion and consumed mocks so stolen mocks
// AND unconsumed mocks left behind by a finished test trigger a lazy replan of
// their exact/shape group for remaining open tests.
func (p *exactPlan) noteOverlapDone(name string, consumed []models.MockState) {
	if p == nil || p.overlap == nil || (!p.overlap.hasGroups && !p.overlap.hasForced) || name == "" {
		return
	}
	op := p.overlap
	op.ensureWinIndex()
	wIdx, ok := op.winIdxByTest[name]
	if !ok {
		return
	}
	op.ensureMockIndex()
	op.mu.Lock()
	defer op.mu.Unlock()
	op.setFinishedWindowLocked(wIdx, true)
	for _, st := range consumed {
		if st.Name == "" {
			continue
		}
		mIdx, found := op.mockIdxByName[st.Name]
		if !found {
			continue
		}
		op.consumedBy[mIdx] = wIdx
		if !op.hasGroups {
			continue
		}
		if gID := op.mockGroup[mIdx]; gID >= 0 {
			if pos := op.mockGroupPos[mIdx]; pos >= 0 {
				op.groups[gID].unconsumedBits[pos>>6] &^= uint64(1) << uint(pos&63)
			}
		}
		if egID := op.mockExactGroup[mIdx]; egID >= 0 {
			if int(egID) < len(op.egFreeBits) && int(mIdx) < len(op.mockExactPos) {
				pos := op.mockExactPos[mIdx]
				op.egFreeBits[egID][pos>>6] &^= 1 << (uint(pos) & 63)
			}
			if len(op.exactGroups[egID].mockIdxs) >= 2 {
				if prev := op.exactPlanned[mIdx]; prev >= 0 && prev != wIdx && !op.finished[prev] {
					op.exactDirty[egID] = true
				}
			}
		}
		if gID := op.mockGroup[mIdx]; gID >= 0 && !op.groups[gID].singleExact {
			if prev := op.shapePlanned[mIdx]; prev >= 0 && prev != wIdx && !op.finished[prev] {
				op.shapeDirty[gID] = true
			}
		}
	}
	if !op.hasGroups {
		return
	}
	// If wIdx finished without consuming a mock planned for wIdx inside its
	// window, mark that group dirty so remaining open tests receive it in
	// recorded order among their planned candidates rather than later.
	w := op.wins[wIdx]
	startIdx := sort.Search(len(op.mocks), func(i int) bool { return op.mocks[i].at >= w.start })
	for i := startIdx; i < len(op.mocks) && op.mocks[i].at <= w.end; i++ {
		if op.consumedBy[i] >= 0 || op.mockGroup[i] < 0 {
			continue
		}
		if egID := op.mockExactGroup[i]; egID >= 0 && len(op.exactGroups[egID].mockIdxs) >= 2 && op.exactPlanned[i] == wIdx {
			op.exactDirty[egID] = true
		}
		if gID := op.mockGroup[i]; !op.groups[gID].singleExact && op.shapePlanned[i] == wIdx {
			op.shapeDirty[gID] = true
		}
	}
}

func (op *overlapPlan) winIsSelected(wIdx int32) bool {
	return op.winSelected == nil || (int(wIdx) >= 0 && int(wIdx) < len(op.winSelected) && op.winSelected[wIdx])
}

// markUngroupedComponentsLocked marks every test window wIdx in an overlap
// component that covers at least one ungrouped uncertain recording (lying in
// >= 2 strictly overlapping windows). Once any ungrouped recording in wIdx's
// window moves to Concurrent, all of wIdx's own ungrouped recordings in the
// same overlap component also go through Concurrent in recorded order so
// Owned never jumps ahead of an earlier ungrouped recording in Concurrent.
func (op *overlapPlan) markUngroupedComponentsLocked(mockGroup []int32) {
	op.initCompSegTreesLocked()
	if len(op.compSize) > 0 && len(op.mockComp) == len(op.mocks) {
		var compUngrouped [][]int32
		for mIdx, c := range op.mockComp {
			if c < 0 || int(c) >= len(op.compSize) || op.compSize[c] < 2 {
				continue
			}
			if len(mockGroup) > 0 && mockGroup[mIdx] >= 0 {
				continue
			}
			if compUngrouped == nil {
				compUngrouped = make([][]int32, len(op.compSize))
			}
			compUngrouped[c] = append(compUngrouped[c], int32(mIdx))
		}
		op.compUngrouped = compUngrouped
	}
	if !op.fromWindows || len(op.mockUncertain) == 0 {
		return
	}
	var uncertainAt []int64
	for mIdx, unc := range op.mockUncertain {
		if !unc {
			continue
		}
		if len(mockGroup) > 0 && mockGroup[mIdx] >= 0 {
			continue
		}
		uncertainAt = append(uncertainAt, op.mocks[mIdx].at)
	}
	if len(uncertainAt) == 0 {
		return
	}
	winFlag := make([]bool, len(op.wins))
	for wIdx, w := range op.wins {
		c := op.compID[wIdx]
		if op.compSize[c] < 2 {
			continue
		}
		idx := sort.Search(len(uncertainAt), func(i int) bool { return uncertainAt[i] >= w.start })
		if idx < len(uncertainAt) && uncertainAt[idx] <= w.end {
			winFlag[wIdx] = true
		}
	}
	op.winUngroupedToConcurrent = winFlag
}

// ownedServing returns test name's Owned slice for ExactServing. When
// ownership was derived from windows (fromWindows == true, no explicit
// mappings.yaml), recordings belonging to a multi-recording shape group,
// ungrouped recordings falling in >= 2 strictly overlapping windows, and any
// other ungrouped recordings of a test in the same overlap component once one
// ungrouped recording in its window moved, are all served through Concurrent
// in planned / recorded order so Owned never reverses a test's own calls.
func (p *exactPlan) ownedServing(name string) []string {
	if p == nil {
		return nil
	}
	raw := p.owned[name]
	if p.overlap == nil || !p.overlap.fromWindows {
		if len(raw) == 0 {
			return nil
		}
		return append([]string(nil), raw...)
	}
	op := p.overlap
	keepList := op.fileKeepOwned[name]
	if len(raw) == 0 && len(keepList) == 0 {
		return nil
	}
	op.ensureWinIndex()
	op.ensureMockIndex()
	wIdx := int32(-1)
	if wi, ok := op.winIdxByTest[name]; ok {
		wIdx = wi
	}
	var out []string
	var seen map[string]struct{}
	for _, n := range raw {
		if mIdx, ok := op.mockIdxByName[n]; ok && op.isMovedToConcurrentForTest(wIdx, mIdx) && !op.isFileKeepOwned(name, n) {
			continue
		}
		if out == nil {
			out = make([]string, 0, len(raw)+len(keepList))
		}
		out = append(out, n)
		if len(keepList) > 0 {
			if seen == nil {
				seen = make(map[string]struct{}, len(raw)+len(keepList))
			}
			seen[n] = struct{}{}
		}
	}
	if len(keepList) > 0 {
		added := false
		for _, n := range keepList {
			if _, ok := seen[n]; ok {
				continue
			}
			out = append(out, n)
			if seen == nil {
				seen = make(map[string]struct{}, len(keepList))
			}
			seen[n] = struct{}{}
			added = true
		}
		// Preserve canonical ascending recorded order (at, recordedNumber, name)
		// when windowOwnershipOf placed an earlier file-listed mock under a
		// narrower or earlier-starting unselected partner window, including
		// equal-timestamp tie-breaks.
		if added && len(out) > 1 {
			sort.SliceStable(out, func(i, j int) bool {
				mi, oki := op.mockIdxByName[out[i]]
				mj, okj := op.mockIdxByName[out[j]]
				if !oki || !okj {
					return false
				}
				return mi < mj
			})
		}
	}
	return out
}

// initFileKeepOwned retains file-listed recordings from a source: keploy test
// mappings.yaml in Owned (unmarked, !Concurrent) for any selected test that
// overlaps an unselected/ignored neighbour, provided no other selected test
// lists the same recording, no selected running neighbour competes for that
// shape group (or ungrouped mock) inside the test's window, and proof does not
// contradict the file within that shape group:
//   - rule (a): a listed recording in the shape group is proven to another test
//   - rule (b): a recording proven to this test lies in its window and is not
//     listed for this test
//
// When a shape group contradicts proof, that group falls back to Concurrent
// planning while ungrouped recordings, other non-contradicting groups of the
// same test, and all-selected runs remain unchanged.
func (op *overlapPlan) initFileKeepOwned(mappingEntries map[string][]models.MockEntry) {
	if !op.fromWindows || len(mappingEntries) == 0 || len(op.winSelected) == 0 {
		return
	}
	op.ensureWinIndex()
	op.ensureMockIndex()

	selectedListCount := make(map[string]int)
	for testName, entries := range mappingEntries {
		wIdx, ok := op.winIdxByTest[testName]
		if !ok || !op.winIsSelected(wIdx) {
			continue
		}
		seen := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			if e.Name == "" {
				continue
			}
			if _, dup := seen[e.Name]; dup {
				continue
			}
			seen[e.Name] = struct{}{}
			selectedListCount[e.Name]++
		}
	}

	var keepOwned map[string][]string
	var keepOwnedSet map[string]map[string]struct{}

	for wIdx, w := range op.wins {
		if !op.winIsSelected(int32(wIdx)) {
			continue
		}
		entries := mappingEntries[w.test]
		if len(entries) == 0 {
			continue
		}
		c := op.compID[wIdx]
		if c < 0 || int(c) >= len(op.compSize) || op.compSize[c] < 2 {
			continue
		}
		ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
		hasUnselectedOverlap := false
		var selOverlapping []int32
		for u := ws; u < we; u++ {
			if u == wIdx {
				continue
			}
			uw := op.wins[u]
			if uw.start >= w.end || w.start >= uw.end {
				continue
			}
			if !op.winIsSelected(int32(u)) {
				hasUnselectedOverlap = true
			} else {
				selOverlapping = append(selOverlapping, int32(u))
			}
		}
		if !hasUnselectedOverlap {
			continue
		}

		// Collect listed mocks and referenced shape groups for w, applying
		// rule (a) immediately if any listed recording in a shape group is
		// proven to belong to another test.
		listedMock := make(map[int32]struct{}, len(entries))
		var listedGroups map[int32]struct{}
		var groupBlocked map[int32]bool
		for _, e := range entries {
			if e.Name == "" {
				continue
			}
			mIdx, ok := op.mockIdxByName[e.Name]
			if !ok {
				continue
			}
			listedMock[mIdx] = struct{}{}
			if op.hasGroups && int(mIdx) < len(op.mockGroup) {
				if gID := op.mockGroup[mIdx]; gID >= 0 {
					if listedGroups == nil {
						listedGroups = make(map[int32]struct{})
					}
					listedGroups[gID] = struct{}{}
					if f := op.forcedOwnerOf(int(mIdx)); f >= 0 && f != int32(wIdx) {
						if groupBlocked == nil {
							groupBlocked = make(map[int32]bool)
						}
						groupBlocked[gID] = true
					}
				}
			}
		}

		// Per-shape-group checks for every group listed by w:
		//   1. Rule (b): any recording of gID inside w's window proven to w
		//      and absent from w's file list contradicts the file for gID.
		//   2. Active selected-neighbour competition inside w's window keeps
		//      gID in Concurrent so window planning stays in control.
		if len(listedGroups) > 0 && (len(selOverlapping) > 0 || op.hasForced) {
			for gID := range listedGroups {
				if groupBlocked[gID] {
					continue
				}
				gm := op.groups[gID].mockIdxs
				startPos := sort.Search(len(gm), func(i int) bool {
					return op.mocks[gm[i]].at >= w.start
				})
				blocked := false
				for i := startPos; i < len(gm); i++ {
					gmIdx := gm[i]
					at := op.mocks[gmIdx].at
					if at > w.end {
						break
					}
					if op.hasForced && op.forcedOwnerOf(int(gmIdx)) == int32(wIdx) {
						if _, listed := listedMock[gmIdx]; !listed {
							blocked = true
							break
						}
					}
					for _, su := range selOverlapping {
						sw := op.wins[su]
						if sw.start <= at && at <= sw.end {
							blocked = true
							break
						}
					}
					if blocked {
						break
					}
				}
				if blocked {
					if groupBlocked == nil {
						groupBlocked = make(map[int32]bool)
					}
					groupBlocked[gID] = true
				}
			}
		}

		var kept []string
		var keptSet map[string]struct{}
		seen := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			if e.Name == "" {
				continue
			}
			if _, dup := seen[e.Name]; dup {
				continue
			}
			seen[e.Name] = struct{}{}
			mIdx, ok := op.mockIdxByName[e.Name]
			if !ok {
				continue
			}
			if selectedListCount[e.Name] > 1 {
				continue
			}
			if f := op.forcedOwnerOf(int(mIdx)); f >= 0 && f != int32(wIdx) {
				continue
			}
			if op.hasGroups && int(mIdx) < len(op.mockGroup) && op.mockGroup[mIdx] >= 0 {
				if groupBlocked[op.mockGroup[mIdx]] {
					continue
				}
			} else if len(selOverlapping) > 0 {
				at := op.mocks[mIdx].at
				selCovers := false
				for _, su := range selOverlapping {
					sw := op.wins[su]
					if sw.start <= at && at <= sw.end {
						selCovers = true
						break
					}
				}
				if selCovers {
					continue
				}
			}
			if keptSet == nil {
				keptSet = make(map[string]struct{}, len(entries))
			}
			kept = append(kept, e.Name)
			keptSet[e.Name] = struct{}{}
		}
		if len(kept) > 0 {
			if keepOwned == nil {
				keepOwned = make(map[string][]string)
				keepOwnedSet = make(map[string]map[string]struct{})
			}
			keepOwned[w.test] = kept
			keepOwnedSet[w.test] = keptSet
		}
	}

	op.fileKeepOwned = keepOwned
	op.fileKeepOwnedSet = keepOwnedSet
}

func (op *overlapPlan) isFileKeepOwned(test, mockName string) bool {
	if op == nil || len(op.fileKeepOwnedSet) == 0 {
		return false
	}
	_, ok := op.fileKeepOwnedSet[test][mockName]
	return ok
}

func (op *overlapPlan) isFileUnprovenComp(c int32) bool {
	return op != nil && c >= 0 && int(c) < len(op.fileUnprovenComp) && op.fileUnprovenComp[c]
}

func (op *overlapPlan) fileUnprovenOwnerOf(mIdx int) int32 {
	if op == nil || mIdx < 0 || mIdx >= len(op.fileUnprovenOwner) {
		return -1
	}
	return op.fileUnprovenOwner[mIdx]
}

func (op *overlapPlan) isMovedToConcurrentForTest(wIdx, mIdx int32) bool {
	if op.hasForced && int(mIdx) < len(op.forcedOwner) && op.forcedOwner[mIdx] >= 0 {
		return true
	}
	if op.hasGroups && int(mIdx) < len(op.mockGroup) && op.mockGroup[mIdx] >= 0 {
		return true
	}
	if !op.fromWindows {
		return false
	}
	if int(mIdx) < len(op.mockUncertain) && op.mockUncertain[mIdx] {
		return true
	}
	if wIdx >= 0 && int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] {
		return int(mIdx) < len(op.mockComp) && op.mockComp[mIdx] == op.compID[wIdx]
	}
	return false
}

func (p *exactPlan) isServedOwnedByTest(test, mockName string) bool {
	if p != nil && p.overlap != nil && p.overlap.isFileKeepOwned(test, mockName) {
		return true
	}
	if !p.isOwnedByTest(test, mockName) {
		return false
	}
	if p == nil || p.overlap == nil || !p.overlap.fromWindows || mockName == "" {
		return true
	}
	op := p.overlap
	op.ensureWinIndex()
	op.ensureMockIndex()
	mIdx, ok := op.mockIdxByName[mockName]
	if !ok {
		return true
	}
	wIdx := int32(-1)
	if wi, ok := op.winIdxByTest[test]; ok {
		wIdx = wi
	}
	return !op.isMovedToConcurrentForTest(wIdx, mIdx)
}

func (p *exactPlan) hasServedOwnedByTest(test string) bool {
	if p == nil || test == "" {
		return false
	}
	if p.overlap != nil && len(p.overlap.fileKeepOwned[test]) > 0 {
		return true
	}
	if len(p.ownedSet[test]) == 0 {
		return false
	}
	if p.overlap == nil || !p.overlap.fromWindows {
		return true
	}
	for _, n := range p.owned[test] {
		if p.isServedOwnedByTest(test, n) {
			return true
		}
	}
	return false
}

// fileBlocksSoftPromote reports whether mappings.yaml per-test names forbid
// promoting a soft-picked recording ahead of testName's later equal read:
// blocked when mappings.yaml lists an entry for testName that omits mockName,
// or when testName has no entry and mappings.yaml lists mockName under another
// test. Returns false when no mappings.yaml was provided.
func (op *overlapPlan) fileBlocksSoftPromote(testName, mockName string) bool {
	if len(op.fileOwnedByTest) == 0 {
		return false
	}
	if owned, hasEntry := op.fileOwnedByTest[testName]; hasEntry {
		return len(owned) < 2 || !owned[mockName]
	}
	return op.fileListedMock[mockName]
}

// keepCrossEndpointEqualOrderLocked reports whether demoting mIdx behind a
// later unconsumed equal-request recording in wIdx's window would swap wIdx's
// own earlier and later reads across a different endpoint otherW whose window
// does not cover that later recording. Same-endpoint overlap (e.g. nested or
// swapped same-route tests) returns false so Tier 1 / Tier 2 separation is
// preserved. For non-read (write) groups, a later recording already forced to
// wIdx does not promote otherW's soft-forced write ahead of wIdx's own write.
func (op *overlapPlan) keepCrossEndpointEqualOrderLocked(wIdx, otherW, mIdx int32) bool {
	if !op.hasGroups || mIdx < 0 || int(mIdx) >= len(op.mockExactGroup) {
		return false
	}
	egID := op.mockExactGroup[mIdx]
	if egID < 0 {
		return false
	}
	isRead := op.exactGroups[egID].isRead
	rSelf := normalizeOverlapPathIDs(op.winRoute(wIdx, false))
	rOther := normalizeOverlapPathIDs(op.winRoute(otherW, false))
	if rSelf == "" || rOther == "" || rSelf == rOther {
		return false
	}
	w := op.wins[wIdx]
	ow := op.wins[otherW]
	for _, jIdx := range op.exactGroups[egID].mockIdxs {
		if jIdx <= mIdx || op.consumedBy[jIdx] >= 0 {
			continue
		}
		jm := op.mocks[jIdx]
		if jm.at < w.start || jm.at > w.end {
			continue
		}
		if ow.start <= jm.reqAt && jm.resAt <= ow.end {
			continue
		}
		if jf := op.forcedOwnerOf(int(jIdx)); jf >= 0 && (jf != wIdx || !isRead) {
			continue
		}
		return true
	}
	return false
}

// inPass1Locked reports whether an unconsumed grouped recording belongs in
// Pass 1 for window wIdx: either it is planned directly for wIdx, or it is in
// a multi-caller/masked-auth unplanned group owned by wIdx under the released
// rule (OwnerOfSpan, else OwnerOf), or it is an unplanned recording in a mixed
// (!singleExact, !unplanned) shape group whose eligible routes are empty
// non-nil (no route proven -> keep all unplanned members in Pass 1 in recorded
// order alongside any planned subgroup), or an unplanned repeated-exact
// recording whose group's eligible routes admit wIdx.
func (op *overlapPlan) inPass1Locked(gID, wIdx, mIdx int32, repeatedExact bool, who int32) bool {
	if who == wIdx {
		return true
	}
	if who >= 0 {
		return false
	}
	g := &op.groups[gID]
	if g.unplanned {
		// Released HTTP matching never ranked in-window reads by inner
		// OwnerOfSpan/OwnerOf; keep unplanned HTTP read recordings in Tier 1
		// in recorded order so an outer test's read-write-read sequence is
		// never reversed by a nested window, while keeping HTTP POST writes
		// and message deliveries on OwnerOfSpan/OwnerOf.
		if g.isHTTP && g.isRead && !op.mocks[mIdx].noLend {
			return true
		}
		if op.releasedOwner == nil {
			return false
		}
		owner := op.releasedOwner[mIdx]
		// When an inner window on a different route is unselected (not running
		// in this selection) and neither Step 1 counts nor Step 2a answer
		// evidence proved it owns mIdx, keep mIdx in recorded order in Pass 1
		// (matching v3.13.23) instead of demoting an outer test's earlier read
		// behind its own later read. Same-route nested partners keep their
		// two-tier separation so an outer test skips the unselected inner call.
		return owner == wIdx || (owner >= 0 && (op.finished[owner] || (!op.winIsSelected(owner) && op.winRoute(owner, false) != op.winRoute(wIdx, false))))
	}
	if g.singleExact {
		return false
	}
	if g.eligibleRoutes != nil && len(g.eligibleRoutes) == 0 {
		return true
	}
	if !repeatedExact {
		return false
	}
	return g.eligibleRoutes == nil || g.eligibleRoutes[op.winRoute(wIdx, g.useExactRoute)]
}

// initCompSegTreesLocked allocates per-component max-end segment trees for
// finished windows (finEndSeg) and selected unfinished windows (selUnfinEndSeg)
// so both finished-partner coverage and earlier-started selected-unfinished
// overlap queries run in O(log S) even with an unfinished spanning test.
func (op *overlapPlan) initCompSegTreesLocked() {
	if len(op.compWinStart) == 0 || op.compFinSegSize != nil {
		return
	}
	compFinSegOff := make([]int32, len(op.compWinStart))
	compFinSegSize := make([]int32, len(op.compWinStart))
	totalSeg := 0
	for c := range op.compWinStart {
		sz := int(op.compWinEnd[c] - op.compWinStart[c])
		if sz < 2 {
			continue
		}
		pow2 := 1
		for pow2 < sz {
			pow2 <<= 1
		}
		compFinSegOff[c] = int32(totalSeg)
		compFinSegSize[c] = int32(pow2)
		totalSeg += 2 * pow2
	}
	op.compFinSegOff = compFinSegOff
	op.compFinSegSize = compFinSegSize
	if totalSeg == 0 {
		return
	}
	finEndSeg := make([]int64, totalSeg)
	selUnfinEndSeg := make([]int64, totalSeg)
	for i := range finEndSeg {
		finEndSeg[i] = math.MinInt64
		selUnfinEndSeg[i] = math.MinInt64
	}
	op.finEndSeg = finEndSeg
	op.selUnfinEndSeg = selUnfinEndSeg
	op.rebuildSelUnfinSegLocked()
}

func (op *overlapPlan) rebuildSelUnfinSegLocked() {
	if len(op.selUnfinEndSeg) == 0 {
		return
	}
	for i := range op.selUnfinEndSeg {
		op.selUnfinEndSeg[i] = math.MinInt64
	}
	for c := range op.compWinStart {
		sz := int(op.compFinSegSize[c])
		if sz == 0 {
			continue
		}
		off := int(op.compFinSegOff[c])
		ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
		for wIdx := ws; wIdx < we; wIdx++ {
			if op.winIsSelected(int32(wIdx)) && (op.finished == nil || !op.finished[wIdx]) {
				op.selUnfinEndSeg[off+sz+(wIdx-ws)] = op.wins[wIdx].end
			}
		}
		for node := sz - 1; node >= 1; node-- {
			l := op.selUnfinEndSeg[off+node*2]
			r := op.selUnfinEndSeg[off+node*2+1]
			if r > l {
				l = r
			}
			op.selUnfinEndSeg[off+node] = l
		}
	}
}

// setFinishedWindowLocked updates op.finished[wIdx] and keeps both component
// segment trees (finEndSeg and selUnfinEndSeg) in exact 1-to-1 sync (including
// on retry when noteOverlapBegin clears op.finished[wIdx]).
func (op *overlapPlan) setFinishedWindowLocked(wIdx int32, done bool) {
	op.finished[wIdx] = done
	if int(wIdx) >= len(op.compID) {
		return
	}
	c := op.compID[wIdx]
	if c < 0 || int(c) >= len(op.compFinSegSize) || op.compFinSegSize[c] == 0 {
		return
	}
	off := int(op.compFinSegOff[c])
	sz := int(op.compFinSegSize[c])
	k := int(wIdx - op.compWinStart[c])
	finVal := int64(math.MinInt64)
	if done {
		finVal = op.wins[wIdx].end
	}
	if op.finEndSeg[off+sz+k] != finVal {
		node := sz + k
		op.finEndSeg[off+node] = finVal
		for node >>= 1; node >= 1; node >>= 1 {
			l := op.finEndSeg[off+node*2]
			r := op.finEndSeg[off+node*2+1]
			if r > l {
				l = r
			}
			op.finEndSeg[off+node] = l
		}
	}
	selUnfinVal := int64(math.MinInt64)
	if !done && op.winIsSelected(wIdx) {
		selUnfinVal = op.wins[wIdx].end
	}
	if len(op.selUnfinEndSeg) > 0 && op.selUnfinEndSeg[off+sz+k] != selUnfinVal {
		node := sz + k
		op.selUnfinEndSeg[off+node] = selUnfinVal
		for node >>= 1; node >= 1; node >>= 1 {
			l := op.selUnfinEndSeg[off+node*2]
			r := op.selUnfinEndSeg[off+node*2+1]
			if r > l {
				l = r
			}
			op.selUnfinEndSeg[off+node] = l
		}
	}
}

// selUnfinEarlierBoundsLocked finds in O(log S) the earliest start timestamp
// among selected unfinished windows u in component c strictly overlapping
// wStart (u.start < wStart && u.end > wStart), or ok=false if none exists.
func (op *overlapPlan) selUnfinEarlierBoundsLocked(c int32, wIdx int32, wStart int64) (minEarlierStart int64, ok bool) {
	if c < 0 || int(c) >= len(op.compFinSegSize) || op.compFinSegSize[c] == 0 || len(op.selUnfinEndSeg) == 0 {
		return 0, false
	}
	ws := int(op.compWinStart[c])
	limit := sort.Search(int(wIdx)-ws, func(k int) bool { return op.wins[ws+k].start >= wStart })
	if limit <= 0 {
		return 0, false
	}
	off := int(op.compFinSegOff[c])
	sz := int(op.compFinSegSize[c])
	var walk func(node, l, r int) int
	walk = func(node, l, r int) int {
		if l >= limit || op.selUnfinEndSeg[off+node] <= wStart {
			return -1
		}
		if l == r {
			return l
		}
		mid := (l + r) >> 1
		if res := walk(node*2, l, mid); res >= 0 {
			return res
		}
		return walk(node*2+1, mid+1, r)
	}
	firstK := walk(1, 0, sz-1)
	if firstK < 0 {
		return 0, false
	}
	return op.wins[ws+firstK].start, true
}

// finBoundsLocked returns the [minStart, maxEnd] span across all finished
// windows in component c in O(log S), or ok=false when no window in c has
// finished yet.
func (op *overlapPlan) finBoundsLocked(c int32) (minStart, maxEnd int64, ok bool) {
	if c < 0 || int(c) >= len(op.compFinSegSize) || op.compFinSegSize[c] == 0 {
		return 0, 0, false
	}
	off := int(op.compFinSegOff[c])
	sz := int(op.compFinSegSize[c])
	root := op.finEndSeg[off+1]
	if root == math.MinInt64 {
		return 0, 0, false
	}
	node := 1
	for node < sz {
		if op.finEndSeg[off+node*2] != math.MinInt64 {
			node *= 2
		} else {
			node = node*2 + 1
		}
	}
	firstIdx := int(op.compWinStart[c]) + (node - sz)
	return op.wins[firstIdx].start, root, true
}

// finPrefixMaxEndLocked returns the maximum end timestamp among finished
// windows in component c at local positions [0..pos] in O(log S).
func (op *overlapPlan) finPrefixMaxEndLocked(c int32, pos int) int64 {
	off := int(op.compFinSegOff[c])
	sz := int(op.compFinSegSize[c])
	l := sz
	r := sz + pos
	best := int64(math.MinInt64)
	for l <= r {
		if l&1 == 1 {
			if v := op.finEndSeg[off+l]; v > best {
				best = v
			}
			l++
		}
		if r&1 == 0 {
			if v := op.finEndSeg[off+r]; v > best {
				best = v
			}
			r--
		}
		l >>= 1
		r >>= 1
	}
	return best
}

// coveredByFinishedLocked reports in O(log S) whether unconsumed outside-window
// recording mIdx lies inside the recorded window of at least one finished test
// in component c (never borrowing from an unselected, ignored, or still-open
// partner even when an unfinished spanning window covers the whole component).
func (op *overlapPlan) coveredByFinishedLocked(c int32, mIdx int32, finMinStart, finMaxEnd int64) bool {
	if op.consumedBy[mIdx] >= 0 {
		return false
	}
	if op.releasedOwner != nil {
		if owner := op.releasedOwner[mIdx]; owner >= 0 && op.finished[owner] {
			return true
		}
	}
	at := op.mocks[mIdx].at
	if at < finMinStart || at > finMaxEnd {
		return false
	}
	ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
	pos := sort.Search(we-ws, func(i int) bool { return op.wins[ws+i].start > at }) - 1
	if pos < 0 {
		return false
	}
	return op.finPrefixMaxEndLocked(c, pos) >= at
}

// overlapCandidatesPlanned computes the ordered candidate list for test wIdx
// when op.hasGroups or op.hasForced is true:
//   - Tier 1: planned / forced in-window recordings for wIdx (emitted in a
//     single pass in ascending recorded order; when wIdx still has open calls
//     in a shape group, a late forced recording stays in recorded order after
//     any earlier unconsumed open call of the same shape group).
//   - Tier 2a: unplanned / finished-test leftover recordings in wIdx's window
//     and other tests' overlapping ungrouped recordings.
//   - Tier 2b: remaining in-window recordings planned (not forced) for
//     still-to-come tests (uncapped, ordering only).
//   - Tier 2 component fallback: nearest unused non-delivery outside-window
//     recordings covered by a finished partner in the same overlap component
//     and not forced to an unselected/ignored test (up to
//     overlapComponentFallbackCap per shape group, O(k log W) via segment tree
//     and bitset), opened as a yes/no hint only when another test already
//     consumed a recording of that shape group inside wIdx's window.
//   - In-window non-delivery recordings soft-forced by Step (2a) evidence to
//     another unfinished test: emitted strictly ahead of pre-window recordings
//     so an inner test's own in-window call always outranks an outer test's
//     older pre-window recording.
//   - Pre-window non-delivery recordings owned by earlier-started overlapping
//     selected unfinished tests (queried in O(log M + K) via max-ownerEnd
//     segment tree, earliest first), kept visible beside in-window recordings
//     with no pre-window hiding.
//   - In-window non-delivery recordings hard-forced by Step (1) counts to
//     another selected unfinished test (dead last so a reordered test is not
//     refused a lazy call; unselected/ignored owners' hard-forced recordings
//     stay hidden).
func (p *exactPlan) overlapCandidatesPlanned(name string, wIdx int32) []string {
	op := p.overlap
	w := op.wins[wIdx]

	op.mu.Lock()
	defer op.mu.Unlock()

	startIdx := sort.Search(len(op.mocks), func(i int) bool { return op.mocks[i].at >= w.start })
	endIdx := startIdx
	for endIdx < len(op.mocks) && op.mocks[endIdx].at <= w.end {
		endIdx++
	}

	op.statGen++
	if op.statGen == 0 {
		clear(op.shapeStatGen)
		op.statGen = 1
	}
	gen := op.statGen
	touched := op.touchedShapes[:0]

	// When wIdx has remaining open calls (partial Step 1 forcing), track any
	// shape group that already saw an unconsumed Pass-2a open recording earlier
	// in wIdx's window so a later forced recording of the same shape group stays
	// in recorded order instead of jumping ahead of wIdx's earlier open calls.
	winHasOpen := op.hasOpenForWin(wIdx)
	var groupSawEarlierOpen2a map[int32]bool
	var groupSawEarlierOwnOpen2a map[int32]bool
	var groupSawEarlierNonForeignOpen2a map[int32]bool
	var deferForcedTo2a map[int]bool
	var promoteSoftTo1 map[int]bool
	var egHasTokenForWin map[int32]bool
	if op.hasForced && len(op.forcedToken) > 0 && op.hasGroups {
		for i := startIdx; i < endIdx; i++ {
			if op.consumedBy[i] >= 0 || !op.isForcedToken(i) || op.forcedOwnerOf(i) != wIdx {
				continue
			}
			if gID := op.mockGroup[i]; gID >= 0 {
				if egHasTokenForWin == nil {
					egHasTokenForWin = make(map[int32]bool)
				}
				egHasTokenForWin[op.mockExactGroup[i]] = true
			}
		}
	}
	isForeignTokenMock := func(i int) bool {
		return op.tokenSet != nil &&
			op.hasUnfinishedSameRouteCoverLocked(i, wIdx) &&
			op.tokenSet.HasUnreferencedProofTokenForWin(i, int(wIdx), w.start, w.end)
	}
	deferUnforcedTo2a := func(i int, egID, who int32) bool {
		return egHasTokenForWin[egID] && who < 0 && i < len(op.mockUncertain) && op.mockUncertain[i] && isForeignTokenMock(i)
	}

	var n1, n2a, n2b, n2bForcedSoft, n2bForcedHard int
	inFileUnprovenComp := op.isFileUnprovenComp(op.compID[wIdx])
	for i := startIdx; i < endIdx; i++ {
		gID := int32(-1)
		if op.hasGroups {
			gID = op.mockGroup[i]
		}
		if gID >= 0 {
			egID := op.mockExactGroup[i]
			repeatedExact := len(op.exactGroups[egID].mockIdxs) >= 2
			if repeatedExact {
				if op.exactDirty[egID] {
					op.planExactGroupLocked(egID)
				}
			} else if op.shapeDirty[gID] {
				op.planShapeGroupLocked(gID)
			}

			if op.shapeStatGen[gID] != gen {
				op.shapeStatGen[gID] = gen
				op.shapeInWinStolen[gID] = 0
				touched = append(touched, gID)
			}
			if op.consumedBy[i] >= 0 {
				if op.consumedBy[i] != wIdx {
					op.shapeInWinStolen[gID]++
				}
				continue
			}

			if forced := op.forcedOwnerOf(i); forced >= 0 {
				switch {
				case forced == wIdx:
					var shouldDefer bool
					switch {
					case !op.isForcedSoft(i):
						shouldDefer = winHasOpen && groupSawEarlierOpen2a[gID]
					case op.isForcedToken(i):
						shouldDefer = winHasOpen && groupSawEarlierNonForeignOpen2a[gID]
					default:
						shouldDefer = winHasOpen && groupSawEarlierOwnOpen2a[gID]
					}
					if shouldDefer {
						if deferForcedTo2a == nil {
							deferForcedTo2a = make(map[int]bool)
						}
						deferForcedTo2a[i] = true
						n2a++
					} else {
						n1++
					}
				case op.isForcedSoft(i) && !op.isForcedToken(i) && !op.fileBlocksSoftPromote(name, op.mocks[i].name) && op.keepCrossEndpointEqualOrderLocked(wIdx, forced, int32(i)):
					if promoteSoftTo1 == nil {
						promoteSoftTo1 = make(map[int]bool)
					}
					promoteSoftTo1[i] = true
					n1++
				case op.finished[forced]:
					if winHasOpen {
						if groupSawEarlierOpen2a == nil {
							groupSawEarlierOpen2a = make(map[int32]bool)
						}
						groupSawEarlierOpen2a[gID] = true
						if groupSawEarlierOwnOpen2a == nil {
							groupSawEarlierOwnOpen2a = make(map[int32]bool)
						}
						groupSawEarlierOwnOpen2a[gID] = true
						if !isForeignTokenMock(i) {
							if groupSawEarlierNonForeignOpen2a == nil {
								groupSawEarlierNonForeignOpen2a = make(map[int32]bool)
							}
							groupSawEarlierNonForeignOpen2a[gID] = true
						}
					}
					n2a++
				default:
					// Recording is forced to another unfinished test: hide it
					// when proven by Step (1) counts and that owner is
					// unselected/ignored, or when it is a message delivery /
					// answer-placed pop; otherwise soft Step (2a) picks emit
					// before pre-window and hard Step (1) picks emit dead last.
					if !op.mocks[i].noLend {
						if op.isForcedSoft(i) {
							n2bForcedSoft++
						} else if op.winIsSelected(forced) {
							n2bForcedHard++
						}
					}
				}
				continue
			}
			if inFileUnprovenComp {
				fo := op.fileUnprovenOwnerOf(i)
				switch {
				case fo == wIdx:
					n1++
				case fo < 0 || op.finished[fo]:
					n2a++
				default:
					n2b++
				}
				continue
			}
			who := op.shapePlanned[i]
			if repeatedExact {
				who = op.exactPlanned[i]
			}
			inPass1 := !deferUnforcedTo2a(i, egID, who) && op.inPass1Locked(gID, wIdx, int32(i), repeatedExact, who)
			switch {
			case inPass1:
				n1++
			case who < 0 || op.finished[who]:
				if winHasOpen {
					if groupSawEarlierOpen2a == nil {
						groupSawEarlierOpen2a = make(map[int32]bool)
					}
					groupSawEarlierOpen2a[gID] = true
					relOwner := int32(-1)
					if op.releasedOwner != nil {
						relOwner = op.releasedOwner[i]
					}
					ownedBySelectedUnfinishedOther := !op.exactGroups[egID].isRead &&
						relOwner >= 0 && relOwner != wIdx &&
						!op.finished[relOwner] && op.winIsSelected(relOwner) &&
						op.innerRouteHasGroupSignLocked(gID, wIdx, relOwner) &&
						(op.exactGroups[egID].isWrite || !op.winHasForcedInGroupLocked(gID, relOwner))
					if !ownedBySelectedUnfinishedOther {
						if groupSawEarlierOwnOpen2a == nil {
							groupSawEarlierOwnOpen2a = make(map[int32]bool)
						}
						groupSawEarlierOwnOpen2a[gID] = true
					}
					if !isForeignTokenMock(i) {
						if groupSawEarlierNonForeignOpen2a == nil {
							groupSawEarlierNonForeignOpen2a = make(map[int32]bool)
						}
						groupSawEarlierNonForeignOpen2a[gID] = true
					}
				}
				n2a++
			default:
				n2b++
			}
			continue
		}
		// Keep ungrouped recordings already taken by another test visible in
		// the candidate list so read-only cold-cache repeat (AllowNames) can
		// serve them to their owner (e.g. singleflight GETs); only skip ones
		// already consumed by wIdx itself.
		if op.consumedBy[i] == wIdx {
			continue
		}
		if forced := op.forcedOwnerOf(i); forced >= 0 {
			switch {
			case forced == wIdx:
				if op.consumedBy[i] >= 0 {
					n2a++
				} else {
					n1++
				}
			case op.finished[forced]:
				n2a++
			default:
				if !op.mocks[i].noLend {
					if op.isForcedSoft(i) {
						n2bForcedSoft++
					} else if op.winIsSelected(forced) {
						n2bForcedHard++
					}
				}
			}
			continue
		}
		if op.mocks[i].noLend && (op.consumedBy[i] >= 0 || (!p.isOwnedByTest(name, op.mocks[i].name) && (op.mocks[i].resAt < w.start || op.mocks[i].resAt > w.end))) {
			continue
		}
		if op.fromWindows && (op.mockUncertain[i] || (int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] && op.mockComp[i] == op.compID[wIdx] && p.isOwnedByTest(name, op.mocks[i].name))) {
			n2a++
			continue
		}
		if p.isOwnedByTest(name, op.mocks[i].name) {
			continue
		}
		if op.windowHasStrictOverlapAt(wIdx, op.mocks[i].at) || op.listedOwnerOverlapsWindow(p, op.mocks[i].name, w) {
			n2a++
		}
	}
	op.touchedShapes = touched[:0]

	needFallback := false
	for _, gID := range touched {
		if op.shapeInWinStolen[gID] > 0 {
			needFallback = true
			break
		}
	}

	capHint := n1 + n2a + n2b + n2bForcedSoft + n2bForcedHard
	if needFallback {
		capHint += overlapComponentFallbackCap
	}
	hasPreWinUngrouped := false
	hasPreWinGrouped := false
	if c := op.compID[wIdx]; c >= 0 {
		hasPreWinUngrouped = int(c) < len(op.compUngrouped) && len(op.compUngrouped[c]) > 0
		hasPreWinGrouped = int(c) < len(op.compExactGroups) && len(op.compExactGroups[c]) > 0
	}
	hasPreWinSlot := hasPreWinUngrouped || hasPreWinGrouped
	if capHint == 0 && !hasPreWinSlot {
		return nil
	}
	out := make([]string, 0, capHint)

	// Tier 1: wIdx's own planned / forced in-window recordings (uncapped,
	// single pass in ascending recorded order). Emitting unique-exact,
	// repeated-exact, and Step (1)/(2) forced recordings together preserves
	// recorded order; parsers still prefer fewer unexplained differences first.
	if n1 > 0 {
		for i := startIdx; i < endIdx; i++ {
			if op.consumedBy[i] >= 0 {
				continue
			}
			if forced := op.forcedOwnerOf(i); forced >= 0 {
				if (forced == wIdx && !deferForcedTo2a[i]) || promoteSoftTo1[i] {
					out = append(out, op.mocks[i].name)
				}
				continue
			}
			if !op.hasGroups {
				continue
			}
			gID := op.mockGroup[i]
			if gID < 0 {
				continue
			}
			if inFileUnprovenComp {
				if op.fileUnprovenOwnerOf(i) == wIdx {
					out = append(out, op.mocks[i].name)
				}
				continue
			}
			egID := op.mockExactGroup[i]
			repeatedExact := len(op.exactGroups[egID].mockIdxs) >= 2
			who := op.shapePlanned[i]
			if repeatedExact {
				who = op.exactPlanned[i]
			}
			if !deferUnforcedTo2a(i, egID, who) && op.inPass1Locked(gID, wIdx, int32(i), repeatedExact, who) {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	// Tier 2a: unplanned and finished-test leftover recordings in window, plus
	// ungrouped overlapping recordings kept in recorded order (uncapped).
	if n2a > 0 {
		for i := startIdx; i < endIdx; i++ {
			gID := int32(-1)
			if op.hasGroups {
				gID = op.mockGroup[i]
			}
			if gID >= 0 {
				if op.consumedBy[i] >= 0 {
					continue
				}
			} else if op.consumedBy[i] == wIdx {
				continue
			}
			if forced := op.forcedOwnerOf(i); forced >= 0 {
				if !promoteSoftTo1[i] && ((forced == wIdx && (deferForcedTo2a[i] || (gID < 0 && op.consumedBy[i] >= 0))) || (forced != wIdx && op.finished[forced])) {
					out = append(out, op.mocks[i].name)
				}
				continue
			}
			if gID >= 0 {
				if inFileUnprovenComp {
					fo := op.fileUnprovenOwnerOf(i)
					if fo < 0 || (fo != wIdx && op.finished[fo]) {
						out = append(out, op.mocks[i].name)
					}
					continue
				}
				egID := op.mockExactGroup[i]
				repeatedExact := len(op.exactGroups[egID].mockIdxs) >= 2
				who := op.shapePlanned[i]
				if repeatedExact {
					who = op.exactPlanned[i]
				}
				if (deferUnforcedTo2a(i, egID, who) || !op.inPass1Locked(gID, wIdx, int32(i), repeatedExact, who)) && (who < 0 || op.finished[who]) {
					out = append(out, op.mocks[i].name)
				}
				continue
			}
			if op.mocks[i].noLend && (op.consumedBy[i] >= 0 || (!p.isOwnedByTest(name, op.mocks[i].name) && (op.mocks[i].resAt < w.start || op.mocks[i].resAt > w.end))) {
				continue
			}
			if op.fromWindows && (op.mockUncertain[i] || (int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] && op.mockComp[i] == op.compID[wIdx] && p.isOwnedByTest(name, op.mocks[i].name))) {
				out = append(out, op.mocks[i].name)
				continue
			}
			if p.isOwnedByTest(name, op.mocks[i].name) {
				continue
			}
			if op.windowHasStrictOverlapAt(wIdx, op.mocks[i].at) || op.listedOwnerOverlapsWindow(p, op.mocks[i].name, w) {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	// Tier 2b: in-window recordings planned (not forced) for another unfinished
	// test (uncapped: ordering only, so no unconsumed open recording is
	// dropped).
	if n2b > 0 {
		for i := startIdx; i < endIdx; i++ {
			if op.consumedBy[i] >= 0 || op.forcedOwnerOf(i) >= 0 || !op.hasGroups {
				continue
			}
			gID := op.mockGroup[i]
			if gID < 0 {
				continue
			}
			if inFileUnprovenComp {
				fo := op.fileUnprovenOwnerOf(i)
				if fo >= 0 && fo != wIdx && !op.finished[fo] {
					out = append(out, op.mocks[i].name)
				}
				continue
			}
			egID := op.mockExactGroup[i]
			who := op.shapePlanned[i]
			if len(op.exactGroups[egID].mockIdxs) >= 2 {
				who = op.exactPlanned[i]
			}
			if who == wIdx || who < 0 || op.finished[who] {
				continue
			}
			out = append(out, op.mocks[i].name)
		}
	}

	// Tier 2 component fallback: yes/no hint gated on shapeInWinStolen[gID] > 0
	// (synchronous calls only; consumedBy != wIdx also counts a neighbour's own
	// call inside this window). Once open, offer every unconsumed non-delivery
	// outside-window recording of gID covered by a finished partner (still
	// hiding recordings forced to an unselected/ignored owner), up to
	// overlapComponentFallbackCap. Emitted before n2bForced so extra calls
	// borrow component leftovers before touching another selected test's forced
	// recordings.
	preFallbackLen := len(out)
	if needFallback {
		c := op.compID[wIdx]
		if finMinStart, finMaxEnd, anyFin := op.finBoundsLocked(c); anyFin {
			isOtherForcedUnselected := func(mIdx int32) bool {
				if op.mocks[mIdx].noLend {
					return true
				}
				if inFileUnprovenComp {
					fo := op.fileUnprovenOwnerOf(int(mIdx))
					if fo >= 0 && fo != wIdx && !op.finished[fo] {
						return true
					}
				}
				f := op.forcedOwnerOf(int(mIdx))
				return f >= 0 && f != wIdx && !op.finished[f] && !op.winIsSelected(f) && !op.isForcedSoft(int(mIdx))
			}
			for _, gID := range touched {
				if op.shapeInWinStolen[gID] <= 0 {
					continue
				}
				g := &op.groups[gID]
				idxs := g.mockIdxs
				minPos := sort.Search(len(idxs), func(pos int) bool { return op.mocks[idxs[pos]].at >= finMinStart })
				maxPos := sort.Search(len(idxs), func(pos int) bool { return op.mocks[idxs[pos]].at > finMaxEnd }) - 1
				if minPos > maxPos {
					continue
				}
				lo := sort.Search(len(idxs), func(pos int) bool { return op.mocks[idxs[pos]].at >= w.start })
				hi := sort.Search(len(idxs), func(pos int) bool { return op.mocks[idxs[pos]].at > w.end })
				left := lo - 1
				if left > maxPos {
					left = maxPos
				}
				right := hi
				if right < minPos {
					right = minPos
				}
				for added := 0; added < overlapComponentFallbackCap && (left >= minPos || right <= maxPos); {
					for left >= minPos {
						left = g.prevUnconsumed(left, minPos)
						if left < minPos {
							break
						}
						if op.coveredByFinishedLocked(c, idxs[left], finMinStart, finMaxEnd) && !isOtherForcedUnselected(idxs[left]) {
							break
						}
						left--
					}
					for right <= maxPos {
						right = g.nextUnconsumed(right, maxPos)
						if right > maxPos {
							break
						}
						if op.coveredByFinishedLocked(c, idxs[right], finMinStart, finMaxEnd) && !isOtherForcedUnselected(idxs[right]) {
							break
						}
						right++
					}
					if left < minPos && right > maxPos {
						break
					}
					pickLeft := false
					if left >= minPos && right > maxPos {
						pickLeft = true
					} else if left >= minPos && right <= maxPos {
						dl := w.start - op.mocks[idxs[left]].at
						dr := op.mocks[idxs[right]].at - w.end
						if dl <= dr {
							pickLeft = true
						}
					}
					if pickLeft {
						out = append(out, op.mocks[idxs[left]].name)
						left--
					} else {
						out = append(out, op.mocks[idxs[right]].name)
						right++
					}
					added++
				}
			}
		}
	}
	postFallbackLen := len(out)

	// In-window non-delivery recordings soft-forced by Step (2a) evidence to
	// another unfinished test: emitted strictly ahead of pre-window recordings
	// so an inner test's own in-window call always outranks an outer test's
	// older pre-window recording of the same exact group.
	if n2bForcedSoft > 0 {
		for i := startIdx; i < endIdx; i++ {
			if op.mocks[i].noLend || !op.isForcedSoft(i) {
				continue
			}
			gID := int32(-1)
			if op.hasGroups {
				gID = op.mockGroup[i]
			}
			if gID >= 0 && op.consumedBy[i] >= 0 {
				continue
			}
			if gID < 0 && op.consumedBy[i] == wIdx {
				continue
			}
			if forced := op.forcedOwnerOf(i); forced >= 0 && !promoteSoftTo1[i] && forced != wIdx && !op.finished[forced] {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	// Pre-window non-delivery recordings owned by earlier-started overlapping
	// selected unfinished tests (e.g. a once-per-process lazy OAuth token POST,
	// gRPC config fetch, or cached settings read recorded in an outer test
	// before an inner test's window opened when inner-first runs inner first).
	// Queried in O(log M + K) via per-group max-ownerEnd segment trees so
	// non-overlapping or unselected earlier partners never leak and reverse or
	// half-selected spanning sets stay linear.
	if hasPreWinSlot {
		c := op.compID[wIdx]
		if _, hasEarlierUnfinished := op.selUnfinEarlierBoundsLocked(c, wIdx, w.start); hasEarlierUnfinished {
			op.ensurePreWinIndexLocked()
			// In-window tiers only emit mocks with at >= w.start, whereas the
			// pre-window trees only visit disjoint mocks with at < w.start.
			// Only Tier 2 component fallback can overlap pre-window recordings.
			var emitted map[string]struct{}
			if postFallbackLen > preFallbackLen {
				emitted = make(map[string]struct{}, postFallbackLen-preFallbackLen)
				for _, n := range out[preFallbackLen:postFallbackLen] {
					emitted[n] = struct{}{}
				}
			}
			if hasPreWinUngrouped && int(c) < len(op.compUngroupedPreWin) && len(op.compUngroupedPreWin[c]) > 0 {
				out = op.emitPreWinTreeLocked(out, op.compUngroupedPreWin[c], int(op.preWinUgSegOff[c]), int(op.preWinUgSegSize[c]), w.start, emitted)
			}
			if hasPreWinGrouped {
				for _, egID := range op.compExactGroups[c] {
					if int(egID) >= len(op.egPreWin) || len(op.egPreWin[egID]) == 0 {
						continue
					}
					out = op.emitPreWinTreeLocked(out, op.egPreWin[egID], int(op.preWinEgSegOff[egID]), int(op.preWinEgSegSize[egID]), w.start, emitted)
				}
			}
		}
	}

	// In-window non-delivery recordings hard-forced by Step (1) counts to
	// another selected unfinished test: emitted dead last (strictly after own,
	// unplanned, open-planned, component fallback, soft-forced, and pre-window)
	// so a reordered test needing a lazy once-per-process call is still
	// answered while unselected/ignored owners' hard-forced calls stay hidden.
	if n2bForcedHard > 0 {
		for i := startIdx; i < endIdx; i++ {
			if op.mocks[i].noLend || op.isForcedSoft(i) {
				continue
			}
			gID := int32(-1)
			if op.hasGroups {
				gID = op.mockGroup[i]
			}
			if gID >= 0 && op.consumedBy[i] >= 0 {
				continue
			}
			if gID < 0 && op.consumedBy[i] == wIdx {
				continue
			}
			if forced := op.forcedOwnerOf(i); forced >= 0 && !promoteSoftTo1[i] && forced != wIdx && !op.finished[forced] && op.winIsSelected(forced) {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

// ensurePreWinIndexLocked lazily builds selected-owner pre-window entry lists
// and their flat max-ownerEnd segment tree for every overlap component's
// ungrouped recordings and exact groups. Called under op.mu after Step (1)/(2a)
// forced ownership is finalized.
func (op *overlapPlan) ensurePreWinIndexLocked() {
	if op.preWinBuilt {
		return
	}
	op.preWinBuilt = true
	nC := len(op.compWinStart)
	nEG := len(op.exactGroups)
	if nC == 0 && nEG == 0 {
		return
	}

	var compSched []*models.WindowSchedule
	ungroupedOwner := func(c, mIdx int32) int32 {
		if f := op.forcedOwnerOf(int(mIdx)); f >= 0 {
			return f
		}
		if c < 0 || int(c) >= nC {
			return -1
		}
		if compSched == nil {
			compSched = make([]*models.WindowSchedule, nC)
		}
		if compSched[c] == nil {
			ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
			tws := make([]models.TestWindow, we-ws)
			for i := ws; i < we; i++ {
				w := op.wins[i]
				tws[i-ws] = models.TestWindow{
					TestCase: w.test,
					Start:    time.Unix(0, w.start).UTC(),
					End:      time.Unix(0, w.end).UTC(),
				}
			}
			compSched[c] = models.NewWindowSchedule(tws)
		}
		ws := op.compWinStart[c]
		m := op.mocks[mIdx]
		atT := time.Unix(0, m.at).UTC()
		var resT time.Time
		if m.resAt > m.at {
			resT = time.Unix(0, m.resAt).UTC()
		}
		if idx, ok := compSched[c].OwnerOfSpan(atT, resT); ok {
			return ws + int32(idx)
		}
		if idx, _, ok := compSched[c].OwnerOf(atT, 0); ok {
			return ws + int32(idx)
		}
		return -1
	}

	totalSeg := 0
	if len(op.compUngrouped) > 0 {
		op.compUngroupedPreWin = make([][]overlapPreWinEntry, len(op.compUngrouped))
		op.preWinUgSegOff = make([]int32, len(op.compUngrouped))
		op.preWinUgSegSize = make([]int32, len(op.compUngrouped))
		for c, ug := range op.compUngrouped {
			if len(ug) == 0 {
				continue
			}
			var entries []overlapPreWinEntry
			for _, mIdx := range ug {
				if op.mocks[mIdx].noLend {
					continue
				}
				owner := ungroupedOwner(int32(c), mIdx)
				if owner < 0 || !op.winIsSelected(owner) {
					continue
				}
				entries = append(entries, overlapPreWinEntry{
					mIdx:     mIdx,
					owner:    owner,
					ownerEnd: op.wins[owner].end,
				})
			}
			if len(entries) > 0 {
				op.compUngroupedPreWin[c] = entries
				op.preWinUgSegOff[c] = int32(totalSeg)
				op.preWinUgSegSize[c] = int32(len(entries))
				totalSeg += 4 * len(entries)
			}
		}
	}

	if nEG > 0 {
		op.egPreWin = make([][]overlapPreWinEntry, nEG)
		op.preWinEgSegOff = make([]int32, nEG)
		op.preWinEgSegSize = make([]int32, nEG)
		for egID := range op.exactGroups {
			idxs := op.exactGroups[egID].mockIdxs
			if len(idxs) == 0 {
				continue
			}
			var entries []overlapPreWinEntry
			for _, mIdx := range idxs {
				if op.mocks[mIdx].noLend {
					continue
				}
				owner := op.forcedOwnerOf(int(mIdx))
				if owner < 0 && int(mIdx) < len(op.releasedOwner) {
					owner = op.releasedOwner[mIdx]
				}
				if owner < 0 || !op.winIsSelected(owner) {
					continue
				}
				entries = append(entries, overlapPreWinEntry{
					mIdx:     mIdx,
					owner:    owner,
					ownerEnd: op.wins[owner].end,
				})
			}
			if len(entries) > 0 {
				op.egPreWin[egID] = entries
				op.preWinEgSegOff[egID] = int32(totalSeg)
				op.preWinEgSegSize[egID] = int32(len(entries))
				totalSeg += 4 * len(entries)
			}
		}
	}

	if totalSeg == 0 {
		return
	}
	seg := make([]int64, totalSeg)
	var build func(entries []overlapPreWinEntry, off, node, l, r int) int64
	build = func(entries []overlapPreWinEntry, off, node, l, r int) int64 {
		if l == r {
			v := entries[l].ownerEnd
			seg[off+node] = v
			return v
		}
		mid := (l + r) >> 1
		lv := build(entries, off, node*2, l, mid)
		rv := build(entries, off, node*2+1, mid+1, r)
		if rv > lv {
			lv = rv
		}
		seg[off+node] = lv
		return lv
	}
	for c, entries := range op.compUngroupedPreWin {
		if len(entries) > 0 {
			build(entries, int(op.preWinUgSegOff[c]), 1, 0, len(entries)-1)
		}
	}
	for egID, entries := range op.egPreWin {
		if len(entries) > 0 {
			build(entries, int(op.preWinEgSegOff[egID]), 1, 0, len(entries)-1)
		}
	}
	op.preWinEndSeg = seg
}

// emitPreWinTreeLocked appends every unconsumed recording in entries[0..hi-1]
// (at < wStart) whose selected owner is still unfinished and strictly overlaps
// wStart (owner.end > wStart), visiting nearest (latest at) first in
// O(log M + K) time.
func (op *overlapPlan) emitPreWinTreeLocked(out []string, entries []overlapPreWinEntry, off, sz int, wStart int64, emitted map[string]struct{}) []string {
	if sz == 0 || op.mocks[entries[0].mIdx].at >= wStart || op.preWinEndSeg[off+1] <= wStart {
		return out
	}
	hi := sort.Search(sz, func(pos int) bool { return op.mocks[entries[pos].mIdx].at >= wStart })
	if hi <= 0 {
		return out
	}
	var walk func(node, l, r int)
	walk = func(node, l, r int) {
		if l >= hi || op.preWinEndSeg[off+node] <= wStart {
			return
		}
		if l == r {
			e := entries[l]
			if op.consumedBy[e.mIdx] >= 0 || op.finished[e.owner] {
				return
			}
			mName := op.mocks[e.mIdx].name
			if emitted != nil {
				if _, dup := emitted[mName]; dup {
					return
				}
			}
			out = append(out, mName)
			return
		}
		mid := (l + r) >> 1
		walk(node*2, l, mid)
		walk(node*2+1, mid+1, r)
	}
	walk(1, 0, sz-1)
	return out
}

// orderOverlapTests returns active in recorded start order (matching
// v3.13.23). Steps (1), (2a), and (2b) enforce proven mock ownership via
// candidate tiers without reordering tests; unproven Step (3) overlaps run
// in recorded start order so cold-cache, multi-database, template-database,
// and row-level-security state is never inverted by an inner-before-outer
// guess.
func (p *exactPlan) orderOverlapTests(active []*models.TestCase) []*models.TestCase {
	return active
}

type overlapRouteHashKey struct {
	route string
	hash  uint64
}

// overlapRangesWithAloneRoutes returns models.OverlapRangesOf(testCases)
// extended with standalone window intervals for routes participating in any
// multi-route overlap component so IndexTestSetMocks computes the 24-byte
// overlap shape keys on disk-backed mocks inside those alone windows too.
// Returns nil when no two test windows overlap (zero overhead for
// non-overlapping test sets) and returns the base ranges unchanged when all
// overlapping components involve a single route.
func overlapRangesWithAloneRoutes(testCases []*models.TestCase) []models.OverlapTimeRange {
	base := models.OverlapRangesOf(testCases)
	if len(base) == 0 {
		return nil
	}
	type winRec struct {
		start int64
		end   int64
		route string
	}
	wins := make([]winRec, 0, len(testCases))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		baseRt, _ := overlapInboundRouteKeys(tc)
		wins = append(wins, winRec{
			start: w.Start.UnixNano(),
			end:   w.End.UnixNano(),
			route: normalizeOverlapPathIDs(baseRt),
		})
	}
	if len(wins) < 2 {
		return base
	}
	sort.Slice(wins, func(i, j int) bool {
		if wins[i].start != wins[j].start {
			return wins[i].start < wins[j].start
		}
		return wins[i].end < wins[j].end
	})

	var multiRoutes map[string]bool
	flushComp := func(cs, ce int) {
		if ce-cs < 2 {
			return
		}
		firstRt := ""
		diff := false
		for i := cs; i < ce; i++ {
			rt := wins[i].route
			if rt == "" {
				continue
			}
			if firstRt == "" {
				firstRt = rt
			} else if rt != firstRt {
				diff = true
				break
			}
		}
		if !diff {
			return
		}
		if multiRoutes == nil {
			multiRoutes = make(map[string]bool)
		}
		for i := cs; i < ce; i++ {
			if wins[i].route != "" {
				multiRoutes[wins[i].route] = true
			}
		}
	}
	compStart := 0
	compEnd := wins[0].end
	for i := 1; i < len(wins); i++ {
		if wins[i].start < compEnd {
			if wins[i].end > compEnd {
				compEnd = wins[i].end
			}
		} else {
			flushComp(compStart, i)
			compStart = i
			compEnd = wins[i].end
		}
	}
	flushComp(compStart, len(wins))
	if len(multiRoutes) == 0 {
		return base
	}

	merged := make([]models.OverlapTimeRange, 0, len(base)+len(wins))
	merged = append(merged, base...)
	for _, w := range wins {
		if multiRoutes[w.route] {
			merged = append(merged, models.OverlapTimeRange{Start: w.start, End: w.end})
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Start != merged[j].Start {
			return merged[i].Start < merged[j].Start
		}
		return merged[i].End < merged[j].End
	})
	out := merged[:1]
	for _, r := range merged[1:] {
		last := &out[len(out)-1]
		if r.Start <= last.End {
			if r.End > last.End {
				last.End = r.End
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}

// computeAloneRouteShapes implements the alone-window route evidence rule:
// a window of route R is "alone" when no window of any route != R overlaps it.
// For routes participating in a multi-route overlap component, this returns
// which routes have at least one alone window and which fine/coarse call shapes
// were observed inside those alone windows, in O((W + M) log W) time.
func (op *overlapPlan) computeAloneRouteShapes(
	mockObjs []*models.Mock,
	compWinStart, compWinEnd, compSize []int32,
) (routeHasAlone map[string]bool, routeAloneFine map[overlapRouteHashKey]bool, routeAloneCoarse map[overlapRouteHashKey]bool) {
	nW := len(op.wins)
	if nW == 0 || len(mockObjs) != len(op.mocks) {
		return nil, nil, nil
	}

	winNormRt := op.winNormRoute
	if len(winNormRt) != nW {
		winNormRt = make([]string, nW)
		for i := 0; i < nW; i++ {
			winNormRt[i] = normalizeOverlapPathIDs(op.winRoute(int32(i), false))
		}
	}

	// Collect routes that appear inside a multi-route overlap component.
	var multiRouteOverlap map[string]bool
	for c := range compSize {
		if compSize[c] < 2 {
			continue
		}
		ws, we := int(compWinStart[c]), int(compWinEnd[c])
		firstRt := ""
		diff := false
		for i := ws; i < we; i++ {
			rt := winNormRt[i]
			if rt == "" {
				continue
			}
			if firstRt == "" {
				firstRt = rt
			} else if rt != firstRt {
				diff = true
				break
			}
		}
		if !diff {
			continue
		}
		if multiRouteOverlap == nil {
			multiRouteOverlap = make(map[string]bool)
		}
		for i := ws; i < we; i++ {
			if rt := winNormRt[i]; rt != "" {
				multiRouteOverlap[rt] = true
			}
		}
	}
	if len(multiRouteOverlap) == 0 {
		return nil, nil, nil
	}

	// Identify every window overlapped by any window of a different route in
	// two O(W) sweeps over op.wins (sorted by start).
	hasOtherRouteOverlap := make([]bool, nW)
	var maxEnd1, maxEnd2 int64
	var maxEnd1Route string
	hasMax1, hasMax2 := false, false
	for i := 0; i < nW; i++ {
		w := op.wins[i]
		rt := winNormRt[i]
		if hasMax1 {
			if maxEnd1Route != rt {
				if w.start <= maxEnd1 {
					hasOtherRouteOverlap[i] = true
				}
			} else if hasMax2 && w.start <= maxEnd2 {
				hasOtherRouteOverlap[i] = true
			}
		}
		if !hasMax1 || w.end > maxEnd1 {
			if hasMax1 && maxEnd1Route != rt {
				if !hasMax2 || maxEnd1 > maxEnd2 {
					maxEnd2 = maxEnd1
					hasMax2 = true
				}
			}
			maxEnd1 = w.end
			maxEnd1Route = rt
			hasMax1 = true
		} else if rt != maxEnd1Route && (!hasMax2 || w.end > maxEnd2) {
			maxEnd2 = w.end
			hasMax2 = true
		}
	}

	var minStart1, minStart2 int64
	var minStart1Route string
	hasMin1, hasMin2 := false, false
	for i := nW - 1; i >= 0; i-- {
		w := op.wins[i]
		rt := winNormRt[i]
		if hasMin1 {
			if minStart1Route != rt {
				if minStart1 <= w.end {
					hasOtherRouteOverlap[i] = true
				}
			} else if hasMin2 && minStart2 <= w.end {
				hasOtherRouteOverlap[i] = true
			}
		}
		if !hasMin1 || w.start < minStart1 {
			if hasMin1 && minStart1Route != rt {
				if !hasMin2 || minStart1 < minStart2 {
					minStart2 = minStart1
					hasMin2 = true
				}
			}
			minStart1 = w.start
			minStart1Route = rt
			hasMin1 = true
		} else if rt != minStart1Route && (!hasMin2 || w.start < minStart2) {
			minStart2 = w.start
			hasMin2 = true
		}
	}

	type aloneSpan struct {
		start int64
		end   int64
		route string
	}
	var aloneWins []aloneSpan
	for i := 0; i < nW; i++ {
		if hasOtherRouteOverlap[i] {
			continue
		}
		rt := winNormRt[i]
		if !multiRouteOverlap[rt] {
			continue
		}
		if routeHasAlone == nil {
			routeHasAlone = make(map[string]bool)
		}
		routeHasAlone[rt] = true
		aloneWins = append(aloneWins, aloneSpan{
			start: op.wins[i].start,
			end:   op.wins[i].end,
			route: rt,
		})
	}
	if len(aloneWins) == 0 {
		return nil, nil, nil
	}

	// Single forward sweep over sorted op.mocks: record every fine/coarse shape
	// observed inside an alone window of a multi-route-overlapping route.
	// Active alone windows at any timestamp all belong to the same route.
	// Fail closed: if any mock in an alone window is still on disk without
	// precomputed overlap keys, drop that route from routeHasAlone so missing
	// keys can never be mistaken for "0 calls of this shape".
	nextAlone := 0
	var active []aloneSpan
	var poisonedRoutes map[string]bool
	for mIdx, m := range op.mocks {
		for nextAlone < len(aloneWins) && aloneWins[nextAlone].start <= m.at {
			active = append(active, aloneWins[nextAlone])
			nextAlone++
		}
		if len(active) == 0 {
			continue
		}
		kept := active[:0]
		matchedRoute := ""
		for _, a := range active {
			if a.end < m.at {
				continue
			}
			kept = append(kept, a)
			if matchedRoute == "" {
				matchedRoute = a.route
			}
		}
		active = kept
		if matchedRoute == "" || poisonedRoutes[matchedRoute] {
			continue
		}
		fineH, _, coarseH, _, ok := mockObjs[mIdx].OverlapKeysWithCoarse()
		if !ok {
			if mockObjs[mIdx] != nil && mockObjs[mIdx].PayloadOnDisk() {
				if poisonedRoutes == nil {
					poisonedRoutes = make(map[string]bool)
				}
				poisonedRoutes[matchedRoute] = true
				delete(routeHasAlone, matchedRoute)
			}
			continue
		}
		if routeAloneFine == nil {
			routeAloneFine = make(map[overlapRouteHashKey]bool)
			routeAloneCoarse = make(map[overlapRouteHashKey]bool)
		}
		routeAloneFine[overlapRouteHashKey{route: matchedRoute, hash: fineH}] = true
		routeAloneCoarse[overlapRouteHashKey{route: matchedRoute, hash: coarseH}] = true
	}
	return routeHasAlone, routeAloneFine, routeAloneCoarse
}

// winNormRouteOf returns the normalized base route for window wIdx using the
// precomputed table when available.
func (op *overlapPlan) winNormRouteOf(wIdx int32) string {
	if wIdx < 0 || int(wIdx) >= len(op.wins) {
		return ""
	}
	if int(wIdx) < len(op.winNormRoute) {
		return op.winNormRoute[wIdx]
	}
	return normalizeOverlapPathIDs(op.winRoute(wIdx, false))
}

// innerRouteHasGroupSignLocked reports whether relOwner's route has a positive
// sign of making calls in shape group gID:
//   - same normalized route as wIdx, OR
//   - a standalone alone window of relOwner's route showed this group's shape, OR
//   - at least one call in gID is already proven (forced or planned) for a test
//     on relOwner's route.
//
// Caller must hold op.mu.
func (op *overlapPlan) innerRouteHasGroupSignLocked(gID, wIdx, relOwner int32) bool {
	relRt := op.winNormRouteOf(relOwner)
	if relRt == "" {
		return false
	}
	if relRt == op.winNormRouteOf(wIdx) {
		return true
	}
	g := &op.groups[gID]
	if g.aloneProvenRoutes[relRt] {
		return true
	}
	for _, mIdx := range g.mockIdxs {
		if f := op.forcedOwnerOf(int(mIdx)); f >= 0 && op.winNormRouteOf(f) == relRt {
			return true
		}
		if op.exactPlanned != nil && int(mIdx) < len(op.exactPlanned) {
			if w := op.exactPlanned[mIdx]; w >= 0 && op.winNormRouteOf(w) == relRt {
				return true
			}
		}
		if op.shapePlanned != nil && int(mIdx) < len(op.shapePlanned) {
			if w := op.shapePlanned[mIdx]; w >= 0 && op.winNormRouteOf(w) == relRt {
				return true
			}
		}
	}
	return false
}

// winHasForcedInGroupLocked reports whether window w already has at least one
// recording in shape group gID forced to w (by Step 1 or Step 2).
// Caller must hold op.mu.
func (op *overlapPlan) winHasForcedInGroupLocked(gID, w int32) bool {
	if !op.hasForced || w < 0 || int(w) >= len(op.wins) || gID < 0 || int(gID) >= len(op.groups) {
		return false
	}
	rw := op.wins[w]
	idxs := op.groups[gID].mockIdxs
	pos := sort.Search(len(idxs), func(p int) bool { return op.mocks[idxs[p]].at >= rw.start })
	for ; pos < len(idxs); pos++ {
		mIdx := idxs[pos]
		if op.mocks[mIdx].at > rw.end {
			break
		}
		if op.forcedOwnerOf(int(mIdx)) == w {
			return true
		}
	}
	return false
}

// hasUnfinishedSameRouteCoverLocked reports whether another unfinished window
// in wIdx's component on the same route covers op.mocks[mIdx].at.
// Caller must hold op.mu.
func (op *overlapPlan) hasUnfinishedSameRouteCoverLocked(mIdx int, wIdx int32) bool {
	c := op.compID[wIdx]
	if c < 0 || int(c) >= len(op.compWinStart) {
		return false
	}
	at := op.mocks[mIdx].at
	wRoute := normalizeOverlapPathIDs(op.winRoute(wIdx, false))
	ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
	for other := ws; other < we; other++ {
		if int32(other) == wIdx || op.finished[other] {
			continue
		}
		ow := op.wins[other]
		if ow.start > at {
			break
		}
		if ow.end >= at && normalizeOverlapPathIDs(op.winRoute(int32(other), false)) == wRoute {
			return true
		}
	}
	return false
}
