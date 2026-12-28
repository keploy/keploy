package http

import (
	"bytes"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
)

// sanitizedExchangeNameFromRawReq extracts a sanitized "METHOD host/path"
// identity from raw HTTP/1 request bytes (request line + Host header only).
// It requires a valid HTTP/1.0 or HTTP/1.1 request line with an RFC HTTP
// method so arbitrary mid-header or mid-body fragments (e.g. "Bearer <jwt>")
// can never be misread as an exchange identity. Query parameters, fragments,
// userinfo, headers other than Host, cookies, auth tokens, and body bytes are
// never read or returned.
func sanitizedExchangeNameFromRawReq(rawReq []byte, fallbackDest string) string {
	if len(rawReq) == 0 {
		return ""
	}
	head := rawReq
	if idx := bytes.Index(head, []byte("\r\n\r\n")); idx >= 0 {
		head = head[:idx]
	} else if idx := bytes.Index(head, []byte("\n\n")); idx >= 0 {
		head = head[:idx]
	}
	if skip := emptyLinesBefore(head); skip > 0 && skip < len(head) {
		head = head[skip:]
	}
	if len(head) == 0 {
		return ""
	}
	lineEnd := bytes.IndexByte(head, '\n')
	var reqLine []byte
	var rest []byte
	if lineEnd >= 0 {
		reqLine = bytes.TrimRight(head[:lineEnd], "\r")
		rest = head[lineEnd+1:]
	} else {
		reqLine = bytes.TrimRight(head, "\r")
	}
	if len(reqLine) > maxRequestLineScan {
		reqLine = reqLine[:maxRequestLineScan]
	}
	// Require full "METHOD SP request-target SP HTTP/1.[01]" syntax.
	sp1 := bytes.IndexByte(reqLine, ' ')
	if sp1 <= 0 {
		return ""
	}
	method := string(reqLine[:sp1])
	afterMethod := reqLine[sp1+1:]
	sp2 := bytes.IndexByte(afterMethod, ' ')
	if sp2 <= 0 {
		return ""
	}
	target := string(afterMethod[:sp2])
	version := string(afterMethod[sp2+1:])
	if version != "HTTP/1.1" && version != "HTTP/1.0" {
		return ""
	}

	var host string
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		var line []byte
		if nl >= 0 {
			line = bytes.TrimRight(rest[:nl], "\r")
			rest = rest[nl+1:]
		} else {
			line = bytes.TrimRight(rest, "\r")
			rest = nil
		}
		if len(line) == 0 {
			break
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(string(line[:colon])), "Host") {
			host = strings.TrimSpace(string(line[colon+1:]))
			break
		}
	}
	if host == "" {
		host = fallbackDest
	}
	return supervisor.SanitizeHTTPExchangeName(method, host, target)
}

// oversizedRequestSummary returns "METHOD path" (with query and fragment
// stripped) when rawReq contains a complete HTTP/1.0 or HTTP/1.1 request line,
// falling back to a generic description otherwise. Headers, query parameters,
// and body bytes are never included.
func oversizedRequestSummary(rawReq []byte) string {
	const fallback = "HTTP/1 request with oversized header section"
	if len(rawReq) == 0 {
		return fallback
	}
	head := rawReq
	if skip := emptyLinesBefore(head); skip > 0 && skip < len(head) {
		head = head[skip:]
	}
	lineEnd := bytes.IndexByte(head, '\n')
	if lineEnd < 0 {
		return fallback
	}
	reqLine := bytes.TrimRight(head[:lineEnd], "\r")
	if len(reqLine) > maxRequestLineScan {
		reqLine = reqLine[:maxRequestLineScan]
	}
	sp1 := bytes.IndexByte(reqLine, ' ')
	if sp1 <= 0 {
		return fallback
	}
	method := string(reqLine[:sp1])
	afterMethod := reqLine[sp1+1:]
	sp2 := bytes.IndexByte(afterMethod, ' ')
	if sp2 <= 0 {
		return fallback
	}
	target := string(afterMethod[:sp2])
	version := string(afterMethod[sp2+1:])
	if version != "HTTP/1.1" && version != "HTTP/1.0" {
		return fallback
	}
	for i := 0; i < len(method); i++ {
		c := method[i]
		if c < 'A' || c > 'Z' {
			return fallback
		}
	}
	path := target
	if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		if restIdx := strings.Index(path, "://"); restIdx >= 0 {
			rest := path[restIdx+3:]
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				path = rest[slash:]
			} else {
				path = "/"
			}
		}
	}
	if path == "" {
		path = "/"
	}
	return method + " " + path
}

func fallbackDestForSession(sess *supervisor.Session) string {
	if sess == nil {
		return ""
	}
	if sess.Opts.DstCfg != nil && sess.Opts.DstCfg.Addr != "" {
		return sess.Opts.DstCfg.Addr
	}
	if sess.DestStream != nil && sess.DestStream.RemoteAddr() != nil {
		return sess.DestStream.RemoteAddr().String()
	}
	return ""
}
