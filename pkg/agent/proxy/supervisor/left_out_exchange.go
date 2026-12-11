package supervisor

import (
	"context"
	"net/url"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

type leftOutHookKey struct{}

type resyncedHookKey struct{}

// maxExchangeNameBytes caps a sanitized lost-exchange name ("METHOD host/path")
// so noisy or long URL paths stay bounded in logs and capture warnings.
const maxExchangeNameBytes = 160

// WithLeftOutHook attaches an optional observer invoked whenever
// Session.ReportLeftOut or Session.ReportStoppedOn reports an unrecorded
// exchange. Attaching via ctx keeps Session within its 640 B size class.
// The exchange argument is already sanitized to "METHOD host/path" (never
// query parameters, credentials, headers, or body payload), or empty when the
// protocol or failure site had no request identity.
func WithLeftOutHook(ctx context.Context, fn func(kind models.Kind, exchange, reason string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, leftOutHookKey{}, fn)
}

// LeftOutHook returns the observer attached to ctx by WithLeftOutHook, or nil.
func LeftOutHook(ctx context.Context) func(kind models.Kind, exchange, reason string) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(leftOutHookKey{}).(func(kind models.Kind, exchange, reason string))
	return fn
}

// WithResyncedHook attaches an optional callback invoked when a GapResyncCapable
// parser has confirmed re-alignment on a clean post-hole exchange. DaemonSet
// capture uses this to close the hole's open-ended UnrecordedConn span once
// capture has provably resumed, while keeping the damaged exchange's own span
// recorded via ReportLeftOut. Attaching via ctx adds zero bytes to Session.
func WithResyncedHook(ctx context.Context, fn func()) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, resyncedHookKey{}, fn)
}

// NotifyResynced invokes any WithResyncedHook attached to Session.Ctx. Nil-safe.
func (s *Session) NotifyResynced() {
	if s == nil || s.Ctx == nil {
		return
	}
	if fn, _ := s.Ctx.Value(resyncedHookKey{}).(func()); fn != nil {
		fn()
	}
}

// SanitizeHTTPExchangeName formats an HTTP exchange identity as
// "METHOD host/path" (or "METHOD /path" when host is empty), stripping query
// parameters, fragments, userinfo/credentials, and control characters, and
// bounding the result length. Only standard RFC HTTP methods are accepted so
// arbitrary header/body words (such as "Bearer <token>") can never be emitted.
func SanitizeHTTPExchangeName(method, host, rawTarget string) string {
	m := sanitizeHTTPMethod(method)
	if m == "" {
		return ""
	}
	h := sanitizeHost(host)
	p := strings.TrimSpace(rawTarget)

	// Absolute-form request target (e.g. "http://user:pass@host:80/a/b?k=v")
	// or scheme-relative target ("//host/a/b"): extract host and path only,
	// discarding userinfo, query, and fragment. Check before cutAtLineBreak so
	// a raw CR/LF/NEL inside userinfo never truncates ahead of '@'.
	pNoCtl := stripControlAndSpaceNoCut(p)
	if (!strings.HasPrefix(pNoCtl, "/") && strings.Contains(pNoCtl, "://")) || strings.HasPrefix(pNoCtl, "//") {
		if u, err := url.Parse(stripControlAndSpace(p)); err == nil && !strings.ContainsAny(p, "\r\n") && !strings.Contains(p, "\u0085") {
			if h == "" && u.Host != "" {
				h = sanitizeHost(u.Host)
			}
			p = u.EscapedPath()
			if p == "" {
				p = u.Path
			}
		} else {
			if idx := strings.Index(p, "://"); idx >= 0 {
				p = p[idx+3:]
			} else if idx := strings.Index(p, "//"); idx >= 0 {
				p = p[idx+2:]
			}
			// Strip malformed userinfo ('@') BEFORE cutAtLineBreak and '/' so a
			// raw CR/LF/NEL or '/' inside credentials can never truncate ahead of '@'.
			if at := strings.LastIndexByte(p, '@'); at >= 0 {
				p = p[at+1:]
			}
			p = stripControlAndSpace(p)
			if slash := strings.IndexByte(p, '/'); slash >= 0 {
				if h == "" {
					h = sanitizeHost(p[:slash])
				}
				p = p[slash:]
			} else {
				if h == "" {
					h = sanitizeHost(p)
				}
				p = ""
			}
		}
	} else if m == "CONNECT" {
		// Pass raw authority directly to sanitizeHost so userinfo ('@') is
		// stripped before line breaks and query/fragment/path-param delimiters.
		if h == "" {
			h = sanitizeHost(p)
		}
		p = ""
	}

	p = sanitizePath(p)

	var b strings.Builder
	b.WriteString(m)
	switch {
	case h != "" && p != "":
		b.WriteByte(' ')
		b.WriteString(h)
		if p == "*" {
			b.WriteByte(' ')
		} else if !strings.HasPrefix(p, "/") {
			b.WriteByte('/')
		}
		b.WriteString(p)
	case h != "":
		b.WriteByte(' ')
		b.WriteString(h)
		if m != "CONNECT" {
			b.WriteByte('/')
		}
	case p != "":
		b.WriteByte(' ')
		b.WriteString(p)
	default:
		return ""
	}
	return boundExchangeName(b.String())
}

// SanitizeExchangeName defensively validates and sanitizes a pre-formatted
// "METHOD host/path" exchange identity string, stripping query parameters,
// fragments, userinfo, and control characters, and rejecting any string that
// does not start with a standard RFC HTTP method.
func SanitizeExchangeName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	sp := strings.IndexByte(raw, ' ')
	if sp <= 0 {
		return ""
	}
	method := raw[:sp]
	rest := strings.TrimSpace(raw[sp+1:])
	restNoCtl := stripControlAndSpaceNoCut(rest)
	schemeIdx := strings.Index(restNoCtl, "://")
	slashIdx := strings.IndexByte(restNoCtl, '/')
	if (schemeIdx > 0 && (slashIdx < 0 || schemeIdx < slashIdx)) || strings.HasPrefix(restNoCtl, "//") {
		return SanitizeHTTPExchangeName(method, "", rest)
	}
	if strings.EqualFold(strings.TrimSpace(method), "CONNECT") {
		return SanitizeHTTPExchangeName(method, "", rest)
	}
	var host, path string
	if strings.HasPrefix(rest, "/") || rest == "*" {
		path = rest
	} else if strings.HasSuffix(rest, " *") {
		host = strings.TrimSpace(rest[:len(rest)-2])
		path = "*"
	} else {
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			host = rest[:slash]
			path = rest[slash:]
		} else {
			host = rest
		}
	}
	return SanitizeHTTPExchangeName(method, host, path)
}

func exchangeNameFromMock(m *models.Mock) string {
	if m == nil || m.Spec.HTTPReq == nil {
		return ""
	}
	var host string
	for k, v := range m.Spec.HTTPReq.Header {
		if strings.EqualFold(k, "Host") {
			host = v
			break
		}
	}
	return SanitizeHTTPExchangeName(string(m.Spec.HTTPReq.Method), host, m.Spec.HTTPReq.URL)
}

func sanitizeHTTPMethod(method string) string {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "GET":
		return "GET"
	case "POST":
		return "POST"
	case "PUT":
		return "PUT"
	case "PATCH":
		return "PATCH"
	case "DELETE":
		return "DELETE"
	case "HEAD":
		return "HEAD"
	case "OPTIONS":
		return "OPTIONS"
	case "TRACE":
		return "TRACE"
	case "CONNECT":
		return "CONNECT"
	default:
		return ""
	}
}

func cutAtLineBreak(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "\u0085"); i >= 0 {
		s = s[:i]
	}
	return s
}

func stripNonLineBreakControlAndSpace(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			b.WriteByte(c)
			continue
		}
		if c <= 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func stripControlAndSpaceNoCut(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func stripControlAndSpace(s string) string {
	return stripControlAndSpaceNoCut(cutAtLineBreak(s))
}

func sanitizeHost(host string) string {
	// Strip userinfo ('@') BEFORE cutAtLineBreak and control/delimiter cuts so
	// a raw CR/LF/NEL, '/', ';', '?', '#', or '%3B'/'%3F' inside credentials
	// can never truncate ahead of '@' and leak into the host.
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	}
	// Strip line breaks, control characters, and spaces next so split
	// percent-escapes (e.g. "% 3F", "%\x013B") cannot re-assemble after
	// delimiter stripping.
	host = stripControlAndSpace(host)
	if host == "" {
		return ""
	}
	if slash := strings.IndexByte(host, '/'); slash >= 0 {
		host = host[:slash]
	}
	host = stripQueryAndFragment(host)
	host = stripPathParams(host)
	if len(host) > 128 {
		host = host[:128]
	}
	return host
}

func sanitizePath(p string) string {
	// Collapse spaces and non-linebreak controls before stripNestedUserinfo so
	// split scheme delimiters ("http: //", "%3A %2F%2F") with CR/LF/NEL inside
	// nested userinfo are still stripped before cutAtLineBreak.
	p = stripNonLineBreakControlAndSpace(p)
	p = stripNestedUserinfo(p)
	p = stripControlAndSpace(p)
	if p == "" {
		return ""
	}
	p = stripNestedUserinfo(p)
	p = stripQueryAndFragment(p)
	p = stripPathParams(p)
	if !strings.HasPrefix(p, "/") && p != "*" {
		if at := strings.LastIndexByte(p, '@'); at >= 0 {
			p = p[at+1:]
		}
	}
	return p
}

// indexASCIIFold returns the byte index of the first ASCII case-insensitive
// match of lowercase ASCII needle in s, or -1. Byte indices into s are always
// exact even when s contains multi-byte UTF-8 runes whose Unicode lowercase
// form has a different byte length.
func indexASCIIFold(s, needleLower string) int {
	n := len(needleLower)
	if n == 0 || n > len(s) {
		return -1
	}
	for i := 0; i <= len(s)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// lastIndexASCIIFold returns the byte index of the last ASCII case-insensitive
// match of lowercase ASCII needle in s, or -1.
func lastIndexASCIIFold(s, needleLower string) int {
	n := len(needleLower)
	if n == 0 || n > len(s) {
		return -1
	}
	for i := len(s) - n; i >= 0; i-- {
		match := true
		for j := 0; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// stripNestedUserinfo removes credentials embedded inside nested URLs within a
// path (both raw "scheme://userinfo@host" and percent-encoded
// "scheme%3A%2F%2Fuserinfo%40host"). Uses ASCII-only byte-offset matching so
// multi-byte UTF-8 runes can never skew slice indices.
func stripNestedUserinfo(s string) string {
	for start := 0; start < len(s); {
		idx := strings.Index(s[start:], "://")
		if idx < 0 {
			break
		}
		after := start + idx + 3
		end := len(s)
		if slash := strings.IndexAny(s[after:], "/?#"); slash >= 0 {
			end = after + slash
		}
		if at := strings.LastIndexByte(s[after:end], '@'); at >= 0 {
			s = s[:after] + s[after+at+1:]
		}
		start = after
	}
	for start := 0; start < len(s); {
		idx := indexASCIIFold(s[start:], "%3a%2f%2f")
		if idx < 0 {
			break
		}
		after := start + idx + 9
		rest := s[after:]
		end := len(rest)
		if i := indexASCIIFold(rest, "%2f"); i >= 0 && i < end {
			end = i
		}
		if i := strings.IndexAny(rest, "/?#"); i >= 0 && i < end {
			end = i
		}
		if at := lastIndexASCIIFold(rest[:end], "%40"); at >= 0 {
			s = s[:after] + s[after+at+3:]
		}
		start = after
	}
	return s
}

// stripQueryAndFragment cuts s at the first query ('?', '%3F', '%253F'),
// fragment ('#', '%23', '%2523'), or encoded CR/LF ('%0D', '%0A') delimiter so
// tokens carried in query strings, fragments, or encoded suffixes never leak.
func stripQueryAndFragment(s string) string {
	cut := len(s)
	if i := strings.IndexAny(s, "?#"); i >= 0 && i < cut {
		cut = i
	}
	for i := 0; i+2 < cut; i++ {
		if s[i] != '%' {
			continue
		}
		b1, b2 := s[i+1], s[i+2]
		if (b1 == '3' && (b2 == 'F' || b2 == 'f')) ||
			(b1 == '2' && b2 == '3') ||
			(b1 == '0' && (b2 == 'D' || b2 == 'd' || b2 == 'A' || b2 == 'a')) {
			cut = i
			break
		}
		if i+4 < cut && b1 == '2' && b2 == '5' {
			b3, b4 := s[i+3], s[i+4]
			if (b3 == '3' && (b4 == 'F' || b4 == 'f')) || (b3 == '2' && b4 == '3') {
				cut = i
				break
			}
		}
	}
	return s[:cut]
}

// stripPathParams strips RFC 3986 / servlet matrix parameters (';...',
// percent-encoded '%3B...', or double-encoded '%253B...') from every
// '/'-delimited path segment so session identifiers such as ';jsessionid=...'
// never survive into exchange names.
func stripPathParams(p string) string {
	if !strings.ContainsAny(p, ";%") {
		return p
	}
	segs := strings.Split(p, "/")
	changed := false
	for i, seg := range segs {
		cut := len(seg)
		if semi := strings.IndexByte(seg, ';'); semi >= 0 && semi < cut {
			cut = semi
		}
		for j := 0; j+2 < cut; j++ {
			if seg[j] != '%' {
				continue
			}
			if seg[j+1] == '3' && (seg[j+2] == 'B' || seg[j+2] == 'b') {
				cut = j
				break
			}
			if j+4 < cut && seg[j+1] == '2' && seg[j+2] == '5' && seg[j+3] == '3' && (seg[j+4] == 'B' || seg[j+4] == 'b') {
				cut = j
				break
			}
		}
		if cut < len(seg) {
			segs[i] = seg[:cut]
			changed = true
		}
	}
	if !changed {
		return p
	}
	return strings.Join(segs, "/")
}

func boundExchangeName(s string) string {
	if len(s) <= maxExchangeNameBytes {
		return s
	}
	cut := maxExchangeNameBytes
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}
