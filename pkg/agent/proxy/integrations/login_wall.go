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
		WhenRestaged(root, loginWallSlot{}, c.reset)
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

func isAuthCookieSwitchSegment(seg string) bool {
	s := strings.ToLower(strings.TrimSpace(seg))
	if s == "" {
		return false
	}
	switch s {
	case "login", "signin", "sign-in", "sign_in", "log-in", "log_in",
		"logout", "signout", "sign-out", "sign_out", "log-out", "log_out",
		"auth", "authenticate", "oauth", "oauth2", "token",
		"session", "sessions", "switch", "switchuser", "switch-user", "switch_user",
		"impersonate", "register", "signup", "sign-up", "sign_up":
		return true
	}
	for _, kw := range []string{
		"login", "logout", "signin", "signout",
		"sign-in", "sign_in", "sign-out", "sign_out",
		"log-in", "log_in", "log-out", "log_out",
		"authenticate", "impersonate", "switchuser", "switch-user", "switch_user",
	} {
		if strings.HasPrefix(s, kw) || strings.HasSuffix(s, kw) {
			return true
		}
	}
	return false
}

func hasCredentialSwitchBody(method, body string) bool {
	if body == "" {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "POST", "PUT", "PATCH":
	default:
		return false
	}
	if len(body) > 4096 {
		body = body[:4096]
	}
	low := strings.ToLower(body)
	return strings.Contains(low, "password=") ||
		strings.Contains(low, `"password"`) ||
		strings.Contains(low, "passwd=") ||
		strings.Contains(low, `"passwd"`) ||
		strings.Contains(low, "client_secret=") ||
		strings.Contains(low, `"client_secret"`)
}

// isAuthCookieSwitchMock reports whether m is an authentication, sign-in,
// sign-out, or user-switch call whose Set-Cookie header starts a new login
// session rather than sliding an existing user's cookie. Such calls must never
// link the incoming Cookie (e.g. a previous user in a shared cookie jar) with
// the newly issued Set-Cookie.
func isAuthCookieSwitchMock(m *models.Mock, kind models.Kind) bool {
	if m == nil {
		return false
	}
	switch kind {
	case models.GRPC_EXPORT:
		if m.Spec.GRPCReq == nil {
			return false
		}
		path := m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		if path == "" {
			return false
		}
		// Inspect only the gRPC method segment (after the last '/') so a
		// service name like /shop.Login/me still chains sliding cookies on
		// /me and /status while /shop.Login/login and /shop.Login/logout do
		// not.
		if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
			path = path[slash+1:]
		}
		return isAuthCookieSwitchSegment(path)
	case models.HTTP:
		if m.Spec.HTTPReq == nil {
			return false
		}
		if hasCredentialSwitchBody(string(m.Spec.HTTPReq.Method), m.Spec.HTTPReq.Body) {
			return true
		}
		rawURL := m.Spec.HTTPReq.URL
		if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
			rawURL = u.Path
		} else if q := strings.IndexByte(rawURL, '?'); q >= 0 {
			rawURL = rawURL[:q]
		}
		for _, seg := range strings.Split(rawURL, "/") {
			if isAuthCookieSwitchSegment(seg) {
				return true
			}
		}
		return false
	case models.HTTP2:
		if m.Spec.HTTP2Req == nil {
			return false
		}
		if hasCredentialSwitchBody(string(m.Spec.HTTP2Req.Method), m.Spec.HTTP2Req.Body) {
			return true
		}
		rawURL := m.Spec.HTTP2Req.URL
		if q := strings.IndexByte(rawURL, '?'); q >= 0 {
			rawURL = rawURL[:q]
		}
		for _, seg := range strings.Split(rawURL, "/") {
			if isAuthCookieSwitchSegment(seg) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func addMockToLoginWallIndex(idx *models.LoginWallIndex, m *models.Mock, kind models.Kind) {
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
	if len(respHdrs) > 0 && !isAuthCookieSwitchMock(m, kind) {
		idx.AddCookieRenewalResponse(host, hdrs, respHdrs, isRedacted)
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
			addMockToLoginWallIndex(idx, mk, kind)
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
			addMockToLoginWallIndex(idx, mk, kind)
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
				addMockToLoginWallIndex(idx, mk, kind)
			}
		}
		if db != nil {
			if consumed, ok := ConsumedInCallView(db); ok {
				for _, mk := range consumed {
					addMockToLoginWallIndex(idx, mk, kind)
				}
			}
		}
		if root != nil && root != db {
			if consumed, ok := ConsumedInCallView(root); ok {
				for _, mk := range consumed {
					addMockToLoginWallIndex(idx, mk, kind)
				}
			}
		}
		idx.Finalize()
		return idx
	}

	idx.Finalize()
	if cache != nil && hasGen && KeptGeneration(gen) {
		cache.set(cacheKey, idx)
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
