package integrations

import (
	"net/url"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

type loginWallSlot struct{}

type loginWallCacheKey struct {
	kind  models.Kind
	gen   uint64
	sched *models.WindowSchedule
}

type loginWallCache struct {
	mu      sync.Mutex
	entries map[loginWallCacheKey]*models.LoginWallIndex
}

func (c *loginWallCache) reset() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

func (c *loginWallCache) get(k loginWallCacheKey) (*models.LoginWallIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false
	}
	idx, ok := c.entries[k]
	return idx, ok
}

func (c *loginWallCache) set(k loginWallCacheKey, idx *models.LoginWallIndex) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[loginWallCacheKey]*models.LoginWallIndex, 4)
	}
	// Keep cache bounded per set (drop older generations/schedules).
	if len(c.entries) >= 8 {
		clear(c.entries)
	}
	c.entries[k] = idx
	c.mu.Unlock()
}

type rootMockMemDbReader interface {
	RootMockMemDb() MockMemDb
}

func rootMockDB(db MockMemDb) MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		r, ok := cur.(rootMockMemDbReader)
		if !ok {
			break
		}
		next := r.RootMockMemDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

func loginWallCacheFor(db MockMemDb) *loginWallCache {
	if db == nil {
		return nil
	}
	root := rootMockDB(db)
	v, ok := Keep(root, loginWallSlot{}, func() any {
		c := &loginWallCache{}
		var rearm func()
		rearm = func() {
			c.reset()
			WhenRestaged(root, loginWallSlot{}, rearm)
		}
		WhenRestaged(root, loginWallSlot{}, rearm)
		return c
	})
	if !ok {
		return nil
	}
	c, _ := v.(*loginWallCache)
	return c
}

func extractMockLoginWallFields(m *models.Mock, kind models.Kind) (host string, hdrs, respHdrs map[string]string, ok bool) {
	if m == nil || m.Kind != kind {
		return "", nil, nil, false
	}
	switch kind {
	case models.HTTP:
		if m.Spec.HTTPReq == nil || len(m.Spec.HTTPReq.Header) == 0 {
			return "", nil, nil, false
		}
		if m.Spec.HTTPReq.URL != "" {
			if u, err := url.Parse(m.Spec.HTTPReq.URL); err == nil && u.Host != "" {
				host = u.Host
			}
		}
		if host == "" {
			for k, v := range m.Spec.HTTPReq.Header {
				if strings.EqualFold(strings.TrimSpace(k), "host") && strings.TrimSpace(v) != "" {
					host = v
					break
				}
			}
		}
		if m.Spec.HTTPResp != nil {
			respHdrs = m.Spec.HTTPResp.Header
		}
		return host, m.Spec.HTTPReq.Header, respHdrs, true
	case models.HTTP2:
		if m.Spec.HTTP2Req == nil || len(m.Spec.HTTP2Req.Headers) == 0 {
			return "", nil, nil, false
		}
		host = m.Spec.HTTP2Req.Authority
		if host == "" {
			for k, v := range m.Spec.HTTP2Req.Headers {
				if strings.EqualFold(strings.TrimSpace(k), "host") && strings.TrimSpace(v) != "" {
					host = v
					break
				}
			}
		}
		if m.Spec.HTTP2Resp != nil {
			respHdrs = m.Spec.HTTP2Resp.Headers
		}
		return host, m.Spec.HTTP2Req.Headers, respHdrs, true
	case models.GRPC_EXPORT:
		if m.Spec.GRPCReq == nil || len(m.Spec.GRPCReq.Headers.OrdinaryHeaders) == 0 {
			return "", nil, nil, false
		}
		host = m.Spec.GRPCReq.Headers.PseudoHeaders[":authority"]
		if m.Spec.GRPCResp != nil {
			respHdrs = m.Spec.GRPCResp.Headers.OrdinaryHeaders
		}
		return host, m.Spec.GRPCReq.Headers.OrdinaryHeaders, respHdrs, true
	default:
		return "", nil, nil, false
	}
}

func extractPathSegmentsForSwitch(rawURL string, isGRPC bool) (last, parent string) {
	p := strings.TrimSpace(rawURL)
	if p == "" {
		return "", ""
	}
	if !isGRPC {
		if strings.Contains(p, "://") {
			u, err := url.Parse(p)
			if err != nil {
				return "", ""
			}
			p = u.Path
		} else {
			if q := strings.IndexAny(p, "?#"); q >= 0 {
				p = p[:q]
			}
		}
	} else {
		if q := strings.IndexAny(p, "?#"); q >= 0 {
			p = p[:q]
		}
	}
	var segs []string
	for _, s := range strings.Split(p, "/") {
		s = strings.TrimSpace(s)
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return "", ""
	}
	last = segs[len(segs)-1]
	if len(segs) >= 2 {
		parent = segs[len(segs)-2]
	}
	return last, parent
}

// splitIdentWords splits seg into lowercase whole words along '-', '_', '.',
// and ASCII camelCase boundaries (e.g. "CreateSession" -> ["create", "session"],
// "wp-login.php" -> ["wp", "login", "php"], "signing" -> ["signing"]).
func splitIdentWords(seg string) []string {
	var words []string
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			words = append(words, strings.ToLower(seg[start:end]))
		}
		start = -1
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		prev := seg[i-1]
		isUpper := c >= 'A' && c <= 'Z'
		prevLower := prev >= 'a' && prev <= 'z'
		prevUpper := prev >= 'A' && prev <= 'Z'
		nextLower := i+1 < len(seg) && seg[i+1] >= 'a' && seg[i+1] <= 'z'
		if isUpper && (prevLower || (prevUpper && nextLower)) {
			flush(i)
			start = i
		}
	}
	flush(len(seg))
	return words
}

func isRefreshOrKeepaliveWords(words []string) bool {
	for i, w := range words {
		switch w {
		case "refresh", "renew", "extend", "keepalive", "heartbeat", "ping":
			return true
		case "keep":
			if i+1 < len(words) && words[i+1] == "alive" {
				return true
			}
		}
	}
	return false
}

func hasReadOnlyHistoryWord(words []string) bool {
	for _, w := range words {
		switch w {
		case "get", "list", "read", "show", "view", "check", "status", "info", "me", "history", "audit", "last", "logs":
			return true
		}
	}
	return false
}

func isAuthCookieSwitchPath(method, last, parent string, isGRPC bool) (isSwitch bool, isLogout bool) {
	if last == "" {
		return false, false
	}
	words := splitIdentWords(last)
	if len(words) == 0 {
		return false, false
	}
	if isRefreshOrKeepaliveWords(words) {
		return false, false
	}
	upperMethod := strings.ToUpper(strings.TrimSpace(method))
	lowLast := strings.ToLower(last)
	lowParent := strings.ToLower(parent)

	for i, w := range words {
		switch w {
		case "logout", "signout", "logoff":
			return true, true
		case "sign", "log":
			if i+1 < len(words) && (words[i+1] == "out" || words[i+1] == "off") {
				return true, true
			}
		}
	}
	if !isGRPC && upperMethod == "DELETE" && (lowLast == "session" || lowLast == "sessions") {
		return true, true
	}
	if hasReadOnlyHistoryWord(words) {
		return false, false
	}
	for i, w := range words {
		switch w {
		case "login", "signin", "logon", "authenticate", "impersonate", "switchuser":
			return true, false
		case "sign", "log":
			if i+1 < len(words) && (words[i+1] == "in" || words[i+1] == "on") {
				return true, false
			}
		case "switch":
			if i+1 < len(words) && (words[i+1] == "user" || words[i+1] == "account") {
				return true, false
			}
		case "create", "start", "new":
			if i+1 < len(words) && (words[i+1] == "session" || words[i+1] == "sessions") {
				return true, false
			}
		}
	}
	if !isGRPC {
		if lowLast == "acs" && (lowParent == "saml" || lowParent == "sso") {
			return true, false
		}
		if lowLast == "verify" && (lowParent == "otp" || lowParent == "mfa" || lowParent == "totp") {
			return true, false
		}
		if upperMethod == "POST" && (lowLast == "session" || lowLast == "sessions" || lowLast == "auth") {
			if lowParent == "" || lowParent == "api" || (len(lowParent) == 2 && lowParent[0] == 'v' && lowParent[1] >= '0' && lowParent[1] <= '9') {
				return true, false
			}
		}
	}
	return false, false
}

func hasStructuredBodyField(low string, key string) bool {
	jsonNeedle := `"` + key + `"`
	for off := 0; off < len(low); {
		idx := strings.Index(low[off:], jsonNeedle)
		if idx < 0 {
			break
		}
		pos := off + idx + len(jsonNeedle)
		for pos < len(low) && (low[pos] == ' ' || low[pos] == '\t' || low[pos] == '\r' || low[pos] == '\n') {
			pos++
		}
		if pos < len(low) && low[pos] == ':' {
			return true
		}
		off += idx + len(jsonNeedle)
	}
	formNeedle := key + "="
	for off := 0; off < len(low); {
		idx := strings.Index(low[off:], formNeedle)
		if idx < 0 {
			break
		}
		abs := off + idx
		if abs == 0 || low[abs-1] == '&' || low[abs-1] == '?' || low[abs-1] == ';' || low[abs-1] == '\n' {
			return true
		}
		off = abs + len(formNeedle)
	}
	for off := 0; off < len(low); {
		idx := strings.Index(low[off:], key)
		if idx < 0 {
			break
		}
		abs := off + idx
		prevOK := abs == 0
		if !prevOK {
			pc := low[abs-1]
			prevOK = !((pc >= 'a' && pc <= 'z') || (pc >= '0' && pc <= '9') || pc == '_' || pc == '-')
		}
		if prevOK {
			pos := abs + len(key)
			for pos < len(low) && (low[pos] == ' ' || low[pos] == '\t') {
				pos++
			}
			if pos < len(low) && low[pos] == ':' {
				return true
			}
		}
		off = abs + len(key)
	}
	return false
}

func hasCredentialSwitchBody(method, body string) bool {
	if body == "" || strings.ToUpper(strings.TrimSpace(method)) != "POST" {
		return false
	}
	const maxScanBytes = 64 * 1024
	if len(body) > maxScanBytes {
		body = body[:maxScanBytes]
	}
	low := strings.ToLower(body)
	for _, key := range []string{
		"password", "passwd", "pwd", "pass", "passcode",
		"client_secret", "otp", "pin", "samlresponse",
	} {
		if hasStructuredBodyField(low, key) {
			return true
		}
	}
	return false
}

func classifyAuthCookieSwitchMock(m *models.Mock, kind models.Kind, host string) (isSwitch bool, isLogout bool, loginKey string) {
	if m == nil {
		return false, false, ""
	}
	var method, rawURL, body string
	isGRPC := false
	switch kind {
	case models.GRPC_EXPORT:
		if m.Spec.GRPCReq == nil {
			return false, false, ""
		}
		isGRPC = true
		method = "POST"
		rawURL = m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		body = m.Spec.GRPCReq.Body.DecodedData
	case models.HTTP:
		if m.Spec.HTTPReq == nil {
			return false, false, ""
		}
		method = string(m.Spec.HTTPReq.Method)
		rawURL = m.Spec.HTTPReq.URL
		body = m.Spec.HTTPReq.Body
	case models.HTTP2:
		if m.Spec.HTTP2Req == nil {
			return false, false, ""
		}
		method = string(m.Spec.HTTP2Req.Method)
		rawURL = m.Spec.HTTP2Req.URL
		body = m.Spec.HTTP2Req.Body
	default:
		return false, false, ""
	}
	last, parent := extractPathSegmentsForSwitch(rawURL, isGRPC)
	pathSwitch, pathLogout := isAuthCookieSwitchPath(method, last, parent, isGRPC)
	bodySwitch := !isGRPC && hasCredentialSwitchBody(method, body)
	if !pathSwitch && !bodySwitch {
		return false, false, ""
	}
	if pathLogout {
		return true, true, ""
	}
	trimmedBody := strings.TrimSpace(body)
	if trimmedBody != "" {
		loginKey = models.NormalizeLoginWallHost(host) + "\x00" + strings.ToLower(last) + "\x00" + trimmedBody
	}
	return true, false, loginKey
}

func extractCookiePairsForIssuer(hdrs map[string]string, isResp bool) map[string]string {
	var out map[string]string
	for k, raw := range hdrs {
		lk := strings.ToLower(strings.TrimSpace(k))
		if (!isResp && lk != "cookie") || (isResp && lk != "set-cookie") {
			continue
		}
		if isResp {
			for _, line := range strings.Split(raw, "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				first := line
				cleared := false
				if sc := strings.IndexByte(first, ';'); sc >= 0 {
					for _, attr := range strings.Split(first[sc+1:], ";") {
						a := strings.ToLower(strings.TrimSpace(attr))
						if strings.HasPrefix(a, "max-age=") {
							v := strings.TrimSpace(a[len("max-age="):])
							if v == "0" || strings.HasPrefix(v, "-") {
								cleared = true
								break
							}
						}
					}
					first = first[:sc]
				}
				if cleared {
					continue
				}
				if eq := strings.IndexByte(first, '='); eq > 0 {
					name := strings.ToLower(strings.TrimSpace(first[:eq]))
					val := strings.TrimSpace(first[eq+1:])
					if name != "" && val != "" && !models.IsLoadBalancerCookieName(name) && !models.IsAnalyticsCookieName(name) {
						if out == nil {
							out = make(map[string]string, 2)
						}
						out[name] = val
					}
				}
			}
		} else {
			for _, part := range strings.Split(raw, ";") {
				part = strings.TrimSpace(part)
				if eq := strings.IndexByte(part, '='); eq > 0 {
					name := strings.ToLower(strings.TrimSpace(part[:eq]))
					val := strings.TrimSpace(part[eq+1:])
					if name != "" && val != "" && !models.IsLoadBalancerCookieName(name) && !models.IsAnalyticsCookieName(name) {
						if out == nil {
							out = make(map[string]string, 2)
						}
						out[name] = val
					}
				}
			}
		}
	}
	return out
}

func addMockToLoginWallIndex(idx *models.LoginWallIndex, issuers *map[string]string, m *models.Mock, kind models.Kind) {
	host, hdrs, respHdrs, ok := extractMockLoginWallFields(m, kind)
	if !ok {
		return
	}
	var isRedacted func(lowerHeader, rawVal string) bool
	if len(m.Noise) > 0 {
		nc := util.NewNoiseChecker(m.Noise)
		isRedacted = func(_, rawVal string) bool {
			return nc.IsNoisy(rawVal)
		}
	}
	idx.AddRecording(host, m.Spec.ReqTimestampMock, hdrs, isRedacted)
	if len(respHdrs) == 0 {
		return
	}
	normHost := models.NormalizeLoginWallHost(host)
	isSwitch, isLogout, loginKey := classifyAuthCookieSwitchMock(m, kind, host)
	if !isSwitch {
		idx.AddCookieRenewalResponse(host, hdrs, respHdrs, isRedacted)
		if issuers != nil && len(*issuers) > 0 {
			reqC := extractCookiePairsForIssuer(hdrs, false)
			respC := extractCookiePairsForIssuer(respHdrs, true)
			for name, outVal := range respC {
				if inVal, ok := reqC[name]; ok {
					if iss, found := (*issuers)[normHost+"\x00"+name+"\x00"+inVal]; found {
						(*issuers)[normHost+"\x00"+name+"\x00"+outVal] = iss
					}
				}
			}
		}
		return
	}
	if isLogout {
		return
	}
	respC := extractCookiePairsForIssuer(respHdrs, true)
	if loginKey != "" && len(respC) > 0 {
		sameUser := false
		if issuers != nil && len(*issuers) > 0 {
			reqC := extractCookiePairsForIssuer(hdrs, false)
			for name := range respC {
				if inVal, ok := reqC[name]; ok {
					if iss, found := (*issuers)[normHost+"\x00"+name+"\x00"+inVal]; found && iss == loginKey {
						sameUser = true
						break
					}
				}
			}
		}
		if sameUser {
			idx.AddCookieRenewalResponse(host, hdrs, respHdrs, isRedacted)
		}
		if issuers != nil {
			if *issuers == nil {
				*issuers = make(map[string]string, 4)
			}
			for name, outVal := range respC {
				(*issuers)[normHost+"\x00"+name+"\x00"+outVal] = loginKey
			}
		}
	}
}

// LoginWallIndexFor returns the shared per-set LoginWallIndex for kind
// (HTTP/1.1, HTTP/2, or gRPC), computed once per staged set using
// RangeAllRecordedSet (resident and spilled mocks) or RangeRecordedSet plus
// RecordedWindowScheduleOf.
//
// When db implements neither full-set ranger (e.g. an in-memory unit-test
// stub), LoginWallIndexFor builds an uncached index over fallbackPools so no
// stale per-test subset is ever cached across tests.
func LoginWallIndexFor(db MockMemDb, kind models.Kind, fallbackPools ...[]*models.Mock) *models.LoginWallIndex {
	sched := RecordedWindowScheduleOf(db)
	root := rootMockDB(db)
	if sched == nil && root != nil && root != db {
		sched = RecordedWindowScheduleOf(root)
	}

	gen, hasGen := RecordedSetGenOf(db)
	if (!hasGen || gen == 0) && root != nil && root != db {
		gen, hasGen = RecordedSetGenOf(root)
	}
	if !hasGen || gen == 0 {
		if ep, ok := StagingEpochOf(db); ok && KeptGeneration(ep) {
			gen = ep
			hasGen = true
		}
	}
	cache := loginWallCacheFor(db)
	cacheKey := loginWallCacheKey{kind: kind, gen: gen, sched: sched}
	if cache != nil && hasGen && KeptGeneration(gen) {
		if cached, ok := cache.get(cacheKey); ok {
			return cached
		}
	}

	idx := models.NewLoginWallIndex(sched)
	var issuers map[string]string
	whole := false

	// Prefer RangeAllRecordedSet (covers both resident and disk-spilled sets).
	tryAll := func(target MockMemDb) bool {
		if target == nil {
			return false
		}
		ok, err := RangeAllRecordedSet(target, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil || mk == nil || mk.Kind != kind {
				return true
			}
			addMockToLoginWallIndex(idx, &issuers, mk, kind)
			return true
		})
		return err == nil && ok
	}
	tryKind := func(target MockMemDb) bool {
		if target == nil {
			return false
		}
		ok, err := RangeRecordedSet(target, kind, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil || mk == nil {
				return true
			}
			addMockToLoginWallIndex(idx, &issuers, mk, kind)
			return true
		})
		return err == nil && ok
	}

	if tryAll(db) || (root != db && tryAll(root)) {
		whole = true
	} else if tryKind(db) || (root != db && tryKind(root)) {
		whole = true
	}

	if !whole {
		for _, pool := range fallbackPools {
			for _, mk := range pool {
				addMockToLoginWallIndex(idx, &issuers, mk, kind)
			}
		}
		if db != nil {
			if consumed, ok := ConsumedInCallView(db); ok {
				for _, mk := range consumed {
					addMockToLoginWallIndex(idx, &issuers, mk, kind)
				}
			}
		}
		if root != nil && root != db {
			if consumed, ok := ConsumedInCallView(root); ok {
				for _, mk := range consumed {
					addMockToLoginWallIndex(idx, &issuers, mk, kind)
				}
			}
		}
		idx.Finalize()
		return idx
	}

	idx.Finalize()
	if cache != nil && hasGen && KeptGeneration(gen) {
		curGen, curOK := RecordedSetGenOf(db)
		if (!curOK || curGen == 0) && root != nil && root != db {
			curGen, curOK = RecordedSetGenOf(root)
		}
		if !curOK || curGen == 0 || curGen == gen {
			cache.set(cacheKey, idx)
		}
	}
	return idx
}

// LiveValueInInboundOrigin reports whether rawVal or normVal (or its bare
// token after an auth scheme such as "Bearer ") stands in the open test's own
// inbound request origin set.
func LiveValueInInboundOrigin(db MockMemDb, rawVal, normVal string) bool {
	if db == nil {
		return false
	}
	ks, unread := InboundOriginOf(db)
	if ks == nil || unread {
		return false
	}
	check := func(s string) bool {
		s = strings.TrimSpace(s)
		if s == "" {
			return false
		}
		if ks.Contains(s) {
			return true
		}
		if sp := strings.IndexByte(s, ' '); sp > 0 && sp+1 < len(s) {
			tok := strings.TrimSpace(s[sp+1:])
			if tok != "" && ks.Contains(tok) {
				return true
			}
		}
		return false
	}
	return check(rawVal) || (normVal != rawVal && check(normVal))
}
