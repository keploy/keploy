package integrations

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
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

type loginWallBuild struct {
	done    chan struct{}
	idx     *models.LoginWallIndex
	noCache bool
}

type loginWallCache struct {
	mu       sync.Mutex
	entries  map[loginWallCacheKey]*models.LoginWallIndex
	inflight map[loginWallCacheKey]*loginWallBuild
	hooked   bool
}

func (c *loginWallCache) reset() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

func (c *loginWallCache) resetIfGenMoved(root MockMemDb) {
	if root != nil {
		if curGen, ok := RecordedSetGenOf(root); ok && curGen != 0 && KeptGeneration(curGen) {
			c.mu.Lock()
			for k := range c.entries {
				if k.gen != curGen {
					delete(c.entries, k)
				}
			}
			c.mu.Unlock()
			return
		}
	}
	c.reset()
}

func (c *loginWallCache) getOrStartBuild(k loginWallCacheKey) (cached *models.LoginWallIndex, wait *loginWallBuild, owned *loginWallBuild) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries != nil {
		if idx, ok := c.entries[k]; ok {
			return idx, nil, nil
		}
	}
	if c.inflight != nil {
		if b, ok := c.inflight[k]; ok {
			return nil, b, nil
		}
	} else {
		c.inflight = make(map[loginWallCacheKey]*loginWallBuild, 2)
	}
	b := &loginWallBuild{done: make(chan struct{})}
	c.inflight[k] = b
	return nil, nil, b
}

func (c *loginWallCache) finishBuild(k loginWallCacheKey, b *loginWallBuild, idx *models.LoginWallIndex, store, noCache bool) (needHook bool) {
	c.mu.Lock()
	if store && idx != nil {
		if c.entries == nil {
			c.entries = make(map[loginWallCacheKey]*models.LoginWallIndex, 4)
		}
		if len(c.entries) >= 8 {
			clear(c.entries)
		}
		c.entries[k] = idx
		if !c.hooked {
			c.hooked = true
			needHook = true
		}
	}
	if c.inflight != nil && c.inflight[k] == b {
		delete(c.inflight, k)
	}
	b.idx = idx
	b.noCache = noCache
	close(b.done)
	c.mu.Unlock()
	return needHook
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
		return &loginWallCache{}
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
	if !isGRPC && upperMethod == "POST" {
		switch lowLast {
		case "login_check", "j_security_check", "j_spring_security_check", "_session":
			return true, false
		}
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

func isNonLoginResourcePath(lowLast string) bool {
	switch lowLast {
	case "user", "users", "account", "accounts", "customer", "customers", "password", "passwords":
		return true
	}
	return false
}

func isExplicitVerifyPath(last, parent string) bool {
	for _, seg := range []string{strings.ToLower(last), strings.ToLower(parent)} {
		switch seg {
		case "verify", "otp", "mfa", "totp", "2fa", "pin", "passcode":
			return true
		}
	}
	return false
}

func isGraphQLBody(low string) bool {
	if hasJSONKey(low, "query") {
		return true
	}
	trimmed := strings.TrimSpace(low)
	return strings.HasPrefix(trimmed, "mutation ") || strings.HasPrefix(trimmed, "mutation{") || strings.HasPrefix(trimmed, "mutation(")
}

func hasJSONKey(low, key string) bool {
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
	return false
}

func hasStructuredBodyField(low string, key string, allowGraphQL bool) bool {
	if hasJSONKey(low, key) {
		return true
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
	if !allowGraphQL {
		return false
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
			prevOK = (pc < 'a' || pc > 'z') && (pc < '0' || pc > '9') && pc != '_' && pc != '-'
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

func hasGrantTypeClientCredentials(low string) bool {
	const needle = "grant_type=client_credentials"
	for off := 0; off < len(low); {
		idx := strings.Index(low[off:], needle)
		if idx < 0 {
			break
		}
		abs := off + idx
		after := abs + len(needle)
		beforeOK := abs == 0 || low[abs-1] == '&' || low[abs-1] == '?' || low[abs-1] == ';' || low[abs-1] == '\n'
		afterOK := after == len(low) || low[after] == '&' || low[after] == ';' || low[after] == '\r' || low[after] == '\n'
		if beforeOK && afterOK {
			return true
		}
		off = abs + len(needle)
	}
	if idx := strings.Index(low, `"grant_type"`); idx >= 0 {
		rest := strings.TrimSpace(low[idx+len(`"grant_type"`):])
		if strings.HasPrefix(rest, ":") {
			rest = strings.TrimSpace(rest[1:])
			if strings.HasPrefix(rest, `"client_credentials"`) {
				return true
			}
		}
	}
	return false
}

func hasCredentialSwitchBody(method, last, parent, body string, pathSwitch bool) bool {
	if body == "" || strings.ToUpper(strings.TrimSpace(method)) != "POST" {
		return false
	}
	if isRefreshOrKeepaliveWords(splitIdentWords(last)) {
		return false
	}
	const maxScanBytes = 64 * 1024
	if len(body) > maxScanBytes {
		body = body[:maxScanBytes]
	}
	low := strings.ToLower(body)
	allowGQL := isGraphQLBody(low)
	if hasStructuredBodyField(low, "samlresponse", allowGQL) {
		return true
	}
	if !pathSwitch && isNonLoginResourcePath(strings.ToLower(last)) {
		return false
	}
	if !pathSwitch && hasGrantTypeClientCredentials(low) {
		return false
	}
	if hasStructuredBodyField(low, "client_secret", allowGQL) || hasStructuredBodyField(low, "clientsecret", allowGQL) {
		return true
	}
	hasUser := false
	for _, uk := range []string{
		"user", "username", "login", "log", "email", "phone", "account",
		"_username", "j_username",
		"user[email]", "user[username]", "user[login]",
		"user%5bemail%5d", "user%5busername%5d", "user%5blogin%5d",
	} {
		if hasStructuredBodyField(low, uk, allowGQL) {
			hasUser = true
			break
		}
	}
	for _, pk := range []string{
		"password", "passwd", "pwd", "_password", "j_password",
		"user[password]", "user%5bpassword%5d",
	} {
		if hasStructuredBodyField(low, pk, allowGQL) {
			if pathSwitch || hasUser {
				return true
			}
		}
	}
	if pathSwitch || isExplicitVerifyPath(last, parent) {
		for _, wk := range []string{"pass", "passcode", "otp", "otp_code", "otpcode", "totp", "twofactorcode", "mfacode", "pin"} {
			if hasStructuredBodyField(low, wk, allowGQL) {
				return true
			}
		}
	} else {
		hasLoginUser := false
		for _, uk := range []string{"user", "username", "login", "log"} {
			if hasStructuredBodyField(low, uk, allowGQL) {
				hasLoginUser = true
				break
			}
		}
		if hasLoginUser && hasJSONStringOrFormField(low, "pass") {
			return true
		}
	}
	return false
}

func hasJSONStringOrFormField(low, key string) bool {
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
			pos++
			for pos < len(low) && (low[pos] == ' ' || low[pos] == '\t' || low[pos] == '\r' || low[pos] == '\n') {
				pos++
			}
			if pos < len(low) && low[pos] == '"' {
				return true
			}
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
	return false
}

func unwrapLoginFieldLeaf(lowKey string) string {
	if br := strings.LastIndexByte(lowKey, '['); br >= 0 && strings.HasSuffix(lowKey, "]") {
		if inner := lowKey[br+1 : len(lowKey)-1]; inner != "" {
			lowKey = inner
		}
	}
	if dot := strings.LastIndexByte(lowKey, '.'); dot >= 0 && dot+1 < len(lowKey) {
		lowKey = lowKey[dot+1:]
	}
	return lowKey
}

func isPasswordLoginField(lowKey string) bool {
	switch unwrapLoginFieldLeaf(lowKey) {
	case "password", "passwd", "pwd", "pass", "_password", "j_password":
		return true
	}
	return false
}

func isStaticSecretLoginField(lowKey string) bool {
	if isPasswordLoginField(lowKey) {
		return true
	}
	switch unwrapLoginFieldLeaf(lowKey) {
	case "secret", "client_secret", "clientsecret", "apikey", "api_key":
		return true
	}
	return false
}

func isOneTimeSecretField(lowKey string) bool {
	switch unwrapLoginFieldLeaf(lowKey) {
	case "otp", "otp_code", "otpcode", "totp", "twofactorcode", "mfacode", "samlresponse":
		return true
	}
	return false
}

func isVolatileOrSecretLoginKey(lowKey string, isJSONRPC bool, depth int) bool {
	leaf := unwrapLoginFieldLeaf(lowKey)
	if leaf == "id" {
		return isJSONRPC && depth == 0
	}
	if isStaticSecretLoginField(lowKey) || isOneTimeSecretField(lowKey) {
		return true
	}
	switch leaf {
	case "_token", "authenticity_token", "logintoken", "requesttoken",
		"nonce", "state", "timestamp", "ts",
		"iat", "exp", "jti", "jsonrpc", "form_build_id", "form_token",
		"execution", "lt", "crumb", "sign", "signature", "captcha":
		return true
	}
	if strings.Contains(leaf, "csrf") ||
		strings.Contains(leaf, "xsrf") ||
		strings.Contains(leaf, "verificationtoken") ||
		strings.Contains(leaf, "captcha") ||
		strings.Contains(leaf, "deviceid") ||
		strings.Contains(leaf, "device_id") ||
		strings.Contains(leaf, "requestid") ||
		strings.Contains(leaf, "request_id") ||
		strings.Contains(leaf, "logintime") ||
		strings.Contains(leaf, "login_time") {
		return true
	}
	return false
}

func isHashedSecretIdentityField(lowKey string) bool {
	leaf := unwrapLoginFieldLeaf(lowKey)
	return leaf == "pin" || leaf == "passcode"
}

func isSharedAccountLoginField(fullPath string) bool {
	leaf := unwrapLoginFieldLeaf(fullPath)
	switch leaf {
	case "account", "account_id", "accountid", "client_id", "clientid":
		return true
	case "id":
		var parent string
		if br := strings.LastIndexByte(fullPath, '['); br > 0 && strings.HasSuffix(fullPath, "]") {
			parent = fullPath[:br]
		} else if dot := strings.LastIndexByte(fullPath, '.'); dot > 0 {
			parent = fullPath[:dot]
		}
		if parent != "" {
			switch unwrapLoginFieldLeaf(parent) {
			case "account", "client", "tenant", "org", "organization", "store", "workspace", "project", "company":
				return true
			}
		}
	}
	return false
}

func isAllowedLoginIDParent(parent string) bool {
	switch unwrapLoginFieldLeaf(parent) {
	case "user", "member", "principal", "subject", "person", "employee",
		"staff", "operator", "cashier", "agent", "customer",
		"data", "input", "payload", "credentials", "auth", "login",
		"params", "variables", "body", "req", "request":
		return true
	}
	return false
}

func hashLoginSecretValue(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func isRecognizedLoginUserField(fullPath string, isJSONRPC bool) bool {
	leaf := unwrapLoginFieldLeaf(fullPath)
	if leaf == "id" {
		if br := strings.LastIndexByte(fullPath, '['); br > 0 && strings.HasSuffix(fullPath, "]") {
			return isAllowedLoginIDParent(fullPath[:br])
		}
		if dot := strings.LastIndexByte(fullPath, '.'); dot > 0 {
			return isAllowedLoginIDParent(fullPath[:dot])
		}
		return !isJSONRPC
	}
	switch leaf {
	case "username", "user", "usr", "userid", "user_id", "user_name",
		"email", "mail", "email_address", "emailaddress",
		"login", "login_id", "loginid", "loginname", "login_name", "log",
		"identifier", "os_username",
		"client_id", "clientid",
		"account", "account_id", "accountid", "principal",
		"subject", "sub", "uid", "handle", "member",
		"member_id", "memberid", "name", "j_username", "_username",
		"phone", "mobile":
		return true
	}
	return false
}

func isTenantLoginBodyField(lowKey string) bool {
	leaf := unwrapLoginFieldLeaf(lowKey)
	return strings.Contains(leaf, "tenant") ||
		strings.Contains(leaf, "org") ||
		strings.Contains(leaf, "workspace") ||
		strings.Contains(leaf, "project") ||
		leaf == "domain" || leaf == "realm" || leaf == "company" || leaf == "db" || leaf == "database"
}

type loginKeyParseState struct {
	fields               map[string]string
	secretHashes         map[string]string
	passcodeKeys         []string
	hasBodyUser          bool
	hasNonSharedBodyUser bool
	hasPasswordField     bool
	hasOneTimeSecret     bool
	maskedIdentity       bool
	maskedSecret         bool
}

func scalarStringValue(v any) (string, bool) {
	switch tv := v.(type) {
	case string:
		s := strings.TrimSpace(tv)
		return s, s != ""
	case json.Number:
		s := strings.TrimSpace(tv.String())
		return s, s != ""
	case float64:
		return fmt.Sprintf("%g", tv), true
	}
	return "", false
}

func collectJSONLoginIdentityScalars(prefix string, v any, isJSONRPC bool, st *loginKeyParseState, depth int) {
	if depth > 6 || st.maskedIdentity {
		return
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return
	}
	for k, child := range obj {
		low := strings.ToLower(strings.TrimSpace(k))
		if low == "" {
			continue
		}
		path := low
		if prefix != "" {
			path = prefix + "." + low
		}
		if isOneTimeSecretField(low) {
			if _, nonEmpty := scalarStringValue(child); nonEmpty {
				st.hasOneTimeSecret = true
			}
			continue
		}
		if isStaticSecretLoginField(low) {
			if s, nonEmpty := scalarStringValue(child); nonEmpty {
				if isPasswordLoginField(low) {
					st.hasPasswordField = true
				}
				if models.LooksMaskedLoginValue(s) {
					st.maskedSecret = true
				} else {
					st.secretHashes[path] = hashLoginSecretValue(s)
				}
			}
			continue
		}
		if isVolatileOrSecretLoginKey(low, isJSONRPC, depth) {
			continue
		}
		if low == "query" {
			if s, nonEmpty := scalarStringValue(child); nonEmpty {
				if models.LooksMaskedLoginValue(s) {
					st.maskedSecret = true
				} else {
					st.secretHashes[path] = hashLoginSecretValue(s)
				}
			}
			continue
		}
		hashedPin := isHashedSecretIdentityField(low)
		switch tv := child.(type) {
		case string:
			s := strings.TrimSpace(tv)
			if s == "" {
				continue
			}
			if models.LooksMaskedLoginValue(s) {
				if hashedPin || isRecognizedLoginUserField(path, isJSONRPC) || isTenantLoginBodyField(low) {
					st.maskedIdentity = true
					return
				}
				continue
			}
			if hashedPin {
				st.fields[path] = hashLoginSecretValue(s)
				if unwrapLoginFieldLeaf(low) == "passcode" {
					st.passcodeKeys = append(st.passcodeKeys, path)
				}
				continue
			}
			st.fields[path] = s
			if isRecognizedLoginUserField(path, isJSONRPC) {
				st.hasBodyUser = true
				if !isSharedAccountLoginField(path) {
					st.hasNonSharedBodyUser = true
				}
			}
		case json.Number:
			s := strings.TrimSpace(tv.String())
			if s == "" {
				continue
			}
			if hashedPin {
				st.fields[path] = hashLoginSecretValue(s)
				if unwrapLoginFieldLeaf(low) == "passcode" {
					st.passcodeKeys = append(st.passcodeKeys, path)
				}
				continue
			}
			st.fields[path] = s
			if isRecognizedLoginUserField(path, isJSONRPC) {
				st.hasBodyUser = true
				if !isSharedAccountLoginField(path) {
					st.hasNonSharedBodyUser = true
				}
			}
		case float64:
			s := fmt.Sprintf("%g", tv)
			if hashedPin {
				st.fields[path] = hashLoginSecretValue(s)
				if unwrapLoginFieldLeaf(low) == "passcode" {
					st.passcodeKeys = append(st.passcodeKeys, path)
				}
				continue
			}
			st.fields[path] = s
			if isRecognizedLoginUserField(path, isJSONRPC) {
				st.hasBodyUser = true
				if !isSharedAccountLoginField(path) {
					st.hasNonSharedBodyUser = true
				}
			}
		case bool:
			if tv {
				st.fields[path] = "true"
			} else {
				st.fields[path] = "false"
			}
		case map[string]any:
			collectJSONLoginIdentityScalars(path, tv, isJSONRPC, st, depth+1)
		}
	}
}

func extractLoginIdentityKey(host, body string, hdrs map[string]string) string {
	normHost := models.NormalizeLoginWallHost(host)
	st := loginKeyParseState{
		fields:       make(map[string]string, 4),
		secretHashes: make(map[string]string, 2),
	}
	hasAuthUser := false
	for k, v := range hdrs {
		if strings.EqualFold(strings.TrimSpace(k), "authorization") {
			if u := models.ReadableLoginUser("authorization", v); u != "" {
				st.fields["\x01auth"] = u
				hasAuthUser = true
			}
		}
	}
	trimmed := strings.TrimSpace(body)
	if len(trimmed) > 0 {
		const maxScan = 64 * 1024
		if len(trimmed) > maxScan {
			trimmed = trimmed[:maxScan]
		}
		if trimmed[0] == '{' {
			var obj map[string]any
			dec := json.NewDecoder(strings.NewReader(trimmed))
			dec.UseNumber()
			if err := dec.Decode(&obj); err == nil && obj != nil {
				_, hasJRPC := obj["jsonrpc"]
				_, hasMethod := obj["method"]
				_, hasParams := obj["params"]
				isJSONRPC := hasJRPC || (hasMethod && hasParams)
				collectJSONLoginIdentityScalars("", obj, isJSONRPC, &st, 0)
			}
		} else if trimmed[0] == '<' {
			if models.LooksMaskedLoginValue(trimmed) {
				st.maskedSecret = true
			} else {
				st.secretHashes["\x01xml"] = hashLoginSecretValue(trimmed)
			}
		} else if vals, err := url.ParseQuery(trimmed); err == nil {
			for k, vs := range vals {
				low := strings.ToLower(strings.TrimSpace(k))
				if low == "" || len(vs) == 0 {
					continue
				}
				v := strings.TrimSpace(vs[0])
				if isOneTimeSecretField(low) {
					if v != "" {
						st.hasOneTimeSecret = true
					}
					continue
				}
				if isStaticSecretLoginField(low) {
					if v != "" {
						if isPasswordLoginField(low) {
							st.hasPasswordField = true
						}
						if models.LooksMaskedLoginValue(v) {
							st.maskedSecret = true
						} else {
							st.secretHashes[low] = hashLoginSecretValue(v)
						}
					}
					continue
				}
				if isVolatileOrSecretLoginKey(low, false, 0) {
					continue
				}
				if v == "" {
					continue
				}
				hashedPin := isHashedSecretIdentityField(low)
				if models.LooksMaskedLoginValue(v) {
					if hashedPin || isRecognizedLoginUserField(low, false) || isTenantLoginBodyField(low) {
						st.maskedIdentity = true
						break
					}
					continue
				}
				if hashedPin {
					st.fields[low] = hashLoginSecretValue(v)
					if unwrapLoginFieldLeaf(low) == "passcode" {
						st.passcodeKeys = append(st.passcodeKeys, low)
					}
					continue
				}
				st.fields[low] = v
				if isRecognizedLoginUserField(low, false) {
					st.hasBodyUser = true
					if !isSharedAccountLoginField(low) {
						st.hasNonSharedBodyUser = true
					}
				}
			}
		}
	}
	if st.hasPasswordField {
		for _, pk := range st.passcodeKeys {
			delete(st.fields, pk)
		}
	}
	if st.maskedIdentity {
		return ""
	}
	if st.hasOneTimeSecret && (!st.hasBodyUser || (!st.hasNonSharedBodyUser && !st.hasPasswordField)) {
		return ""
	}
	if !st.hasBodyUser {
		if st.maskedSecret {
			return ""
		}
		if len(st.secretHashes) > 0 {
			for k, v := range st.secretHashes {
				st.fields[k] = v
			}
		} else if !hasAuthUser {
			return ""
		}
	}
	if len(st.fields) == 0 {
		return ""
	}
	keys := make([]string, 0, len(st.fields))
	for k := range st.fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+st.fields[k])
	}
	return normHost + "\x00" + strings.Join(parts, "\x00")
}

func classifyAuthCookieSwitchMock(m *models.Mock, kind models.Kind, host string, hdrs map[string]string) (isSwitch bool, isLogout bool, loginKey string) {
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
	bodySwitch := !isGRPC && hasCredentialSwitchBody(method, last, parent, body, pathSwitch)
	if !pathSwitch && !bodySwitch {
		return false, false, ""
	}
	if pathLogout {
		return true, true, ""
	}
	return true, false, extractLoginIdentityKey(host, body, hdrs)
}

func extractRespSetCookiePairs(hdrs map[string]string) map[string]string {
	var out map[string]string
	for k, raw := range hdrs {
		if !strings.EqualFold(strings.TrimSpace(k), "set-cookie") || strings.TrimSpace(raw) == "" {
			continue
		}
		for name, val := range models.ParseSetCookiePairs(raw) {
			if out == nil {
				out = make(map[string]string, 2)
			}
			out[name] = val
		}
	}
	return out
}

func hasHeaderCI(hdrs map[string]string, wantLower string) bool {
	for k, v := range hdrs {
		if strings.EqualFold(strings.TrimSpace(k), wantLower) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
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
	if len(respHdrs) == 0 || !hasHeaderCI(respHdrs, "set-cookie") {
		return
	}
	isSwitch, isLogout, loginKey := classifyAuthCookieSwitchMock(m, kind, host, hdrs)
	if !isSwitch {
		if hasHeaderCI(hdrs, "cookie") {
			idx.AddCookieRenewalResponse(host, hdrs, respHdrs, isRedacted)
		}
		return
	}
	if isLogout {
		return
	}
	respC := extractRespSetCookiePairs(respHdrs)
	if len(respC) == 0 {
		return
	}
	for name := range respC {
		idx.NoteLoginIssuedCookie(host, name)
	}
	if loginKey == "" {
		return
	}
	normHost := models.NormalizeLoginWallHost(host)
	if issuers != nil {
		if *issuers == nil {
			*issuers = make(map[string]string, 4)
		}
		for name, outVal := range respC {
			if isRedacted != nil && isRedacted("set-cookie", outVal) {
				continue
			}
			k := normHost + "\x00" + name + "\x00" + loginKey
			if prev, exists := (*issuers)[k]; exists && prev != outVal {
				idx.LinkCookieValues(host, name, prev, outVal)
			} else if !exists {
				(*issuers)[k] = outVal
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
	var ownedBuild *loginWallBuild
	if cache != nil && hasGen && KeptGeneration(gen) {
		for {
			cached, wait, owned := cache.getOrStartBuild(cacheKey)
			if cached != nil {
				return cached
			}
			if wait != nil {
				<-wait.done
				if wait.idx != nil {
					return wait.idx
				}
				if wait.noCache {
					break
				}
				continue
			}
			ownedBuild = owned
			break
		}
	}

	buildFinished := false
	if ownedBuild != nil {
		defer func() {
			if !buildFinished {
				cache.finishBuild(cacheKey, ownedBuild, nil, false, true)
			}
		}()
	}

	idx := models.NewLoginWallIndex(sched)
	var issuers map[string]string
	whole := false

	// Prefer RangeRecordedSet(kind) first so non-matching protocol recordings
	// are never decoded from disk; at app start (BeforeFirstTest) prefer
	// RangeAllRecordedSetRequestsOnly so set-wide login-wall indexes see logins
	// from later tests and never poison the per-set cache.
	tryKind := func(target MockMemDb) bool {
		if target == nil {
			return false
		}
		if c, ok := target.(BeforeFirstTestChecker); ok && c.BeforeFirstTest() {
			return false
		}
		ok, err := RangeRecordedSetRequestsOnly(target, kind, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil || mk == nil {
				return true
			}
			addMockToLoginWallIndex(idx, &issuers, mk, kind)
			return true
		})
		return err == nil && ok
	}
	tryAll := func(target MockMemDb) bool {
		if target == nil {
			return false
		}
		ok, err := RangeAllRecordedSetRequestsOnly(target, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil || mk == nil || mk.Kind != kind {
				return true
			}
			addMockToLoginWallIndex(idx, &issuers, mk, kind)
			return true
		})
		return err == nil && ok
	}

	if tryKind(db) || (root != db && tryKind(root)) {
		whole = true
	} else if tryAll(db) || (root != db && tryAll(root)) {
		whole = true
	}

	if !whole {
		if ownedBuild != nil {
			buildFinished = true
			cache.finishBuild(cacheKey, ownedBuild, nil, false, true)
		}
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
	storeInCache := false
	if cache != nil && hasGen && KeptGeneration(gen) {
		curGen, curOK := RecordedSetGenOf(db)
		if (!curOK || curGen == 0) && root != nil && root != db {
			curGen, curOK = RecordedSetGenOf(root)
		}
		if !curOK || curGen == 0 || curGen == gen {
			storeInCache = true
		}
	}
	needHook := false
	if ownedBuild != nil {
		buildFinished = true
		needHook = cache.finishBuild(cacheKey, ownedBuild, idx, storeInCache, false)
	}
	if needHook {
		WhenRestaged(root, loginWallSlot{}, func() {
			cache.resetIfGenMoved(root)
		})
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
