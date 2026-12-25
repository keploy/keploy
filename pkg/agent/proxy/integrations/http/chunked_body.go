package http

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"

	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"golang.org/x/net/http/httpguts"
)

// errMalformedChunkedBody is returned when a chunked message body does not
// follow RFC 9112 §7.1 framing, so its end cannot be located.
var errMalformedChunkedBody = errors.New("malformed chunked message body")

// maxChunkedLineLen bounds a chunk-size line or trailer field line that has not
// yet seen its line ending. A peer that streams an unterminated line would
// otherwise make every later framing pass rescan an ever-growing buffer.
const maxChunkedLineLen = 64 << 10

// maxChunkSize caps the size of one chunk. HTTP peers send chunks of kilobytes
// to megabytes, so a larger chunk-size is taken as malformed. It fits an int on
// every platform, so a chunk size is exact as an int on a 32-bit build too.
const maxChunkSize = math.MaxInt32

// legacyChunkedTerminator is what the chunked readers used to take for the end
// of a body when it ended the bytes read so far. It is only a fallback now, for
// a RELAY whose peer does not frame its chunked body by the RFC (see
// chunkedBody.completeOrLegacy).
var legacyChunkedTerminator = []byte("0\r\n\r\n")

// chunkedBody locates the end of a chunked message body (RFC 9112 §7.1) as its
// bytes arrive in arbitrary pieces.
//
// A chunked body ends with the last-chunk (a chunk-size of zero), an optional
// trailer section and an empty line. Where that falls cannot be read off the
// bytes that happen to arrive last: the final "0\r\n" and "\r\n" can come in
// separate reads (Java's HttpURLConnection writes them separately, so a
// chunked-streaming upload's terminator arrives split), a trailer puts fields
// between them, and chunk data can itself end in "0\r\n\r\n" (a multipart part
// header "Content-Length: 10\r\n\r\n"). Every chunked reader here used to test
// for that suffix instead, on the last read or on the whole buffer, and so
// either waited forever on a message that had ended or cut one short. Framing
// by the chunk sizes has neither failure.
//
// Framing is incremental: each call resumes at the element after the last one
// it framed, so the cost of a body is proportional to its number of chunks, not
// to the number of reads times its size.
type chunkedBody struct {
	// response frames a response: interim 1xx header blocks before the final
	// response are skipped (they carry no body).
	response bool
	started  bool // the header section has been found; start is set
	start    int  // offset of the body in the message
	off      int  // offset in the body of the next element to frame

	inTrailer bool // the last-chunk has been framed; off is in the trailer section
	done      bool
	end       int // the body's length, once done

	// legacy is set once framing failed on a relay: from then on the end is
	// judged by the legacy terminator suffix (completeOrLegacy).
	legacy bool
}

// complete frames the chunked body of msg — a whole HTTP/1.x message received
// so far: start line, header section, body — and reports whether it has all
// arrived. msg must only grow between calls.
func (c *chunkedBody) complete(msg []byte) (bool, error) {
	if !c.started {
		_, start, _, ok := messageHead(msg, c.response)
		if !ok {
			return false, nil
		}
		c.start, c.started = start, true
	}
	return c.feed(msg[c.start:])
}

// completeOrLegacy is complete for a proxy that RELAYS the message while it
// reads it (record mode): the app's live traffic must keep flowing even when
// the peer does not frame its chunked body by the RFC. The first framing error
// is returned once, for the caller to log, and from then on the end is judged
// as before this framing existed — the bytes read so far ending in
// "0\r\n\r\n" — or the peer closing.
func (c *chunkedBody) completeOrLegacy(msg []byte) (done bool, framingErr error) {
	if c.legacy {
		return bytes.HasSuffix(msg, legacyChunkedTerminator), nil
	}
	done, err := c.complete(msg)
	if err != nil {
		c.legacy = true
		return bytes.HasSuffix(msg, legacyChunkedTerminator), err
	}
	return done, nil
}

// feed reports whether body — every body byte received so far, body[0] being
// the first byte after the header section — holds the complete chunked body.
// Once it does, the body's length is c.end; bytes past it belong to whatever
// follows on the connection. body must only grow between calls.
func (c *chunkedBody) feed(body []byte) (bool, error) {
	for !c.done {
		line, next, ok, err := chunkedLine(body, c.off)
		if err != nil {
			return false, err
		}
		if !ok {
			if len(body)-c.off > maxChunkedLineLen {
				return false, fmt.Errorf("%w: a line longer than %d bytes has no line ending", errMalformedChunkedBody, maxChunkedLineLen)
			}
			return false, nil
		}
		if c.inTrailer {
			// Trailer section: field lines until the empty line that ends the
			// message.
			c.off = next
			if len(line) == 0 {
				c.done, c.end = true, next
			}
			continue
		}
		size, err := parseChunkSize(line)
		if err != nil {
			return false, err
		}
		if size == 0 {
			c.off, c.inTrailer = next, true
			continue
		}
		if size > math.MaxInt-2-next {
			// Reachable only on a 32-bit build, where the chunk's data and
			// its CRLF could take the offset past the largest int. The size
			// is not named: it is the app's bytes (parseChunkSize).
			return false, fmt.Errorf("%w: a chunk size larger than any body this reader can hold", errMalformedChunkedBody)
		}
		dataEnd := next + size
		if len(body) < dataEnd+2 {
			return false, nil
		}
		if body[dataEnd] != '\r' || body[dataEnd+1] != '\n' {
			return false, fmt.Errorf("%w: chunk data is not followed by CRLF", errMalformedChunkedBody)
		}
		c.off = dataEnd + 2
	}
	return true, nil
}

// lastChunkRead reports whether resp, a chunked response its stream ended in
// the middle of, holds its body's last chunk: the stream ended in the trailer
// section, so it holds every byte of content but trailer fields. A response
// not chunked, or not framed by the RFC, holds none.
func lastChunkRead(resp []byte) bool {
	// Chunked framing is readResponseV2's test: parseHeaders drops a
	// Content-Length beside it.
	head, _, _, _ := messageHead(resp, true)
	if _, chunked, _ := parseHeaders(head, true); !chunked { // nor is a refused framing
		return false
	}
	body := chunkedBody{response: true}
	_, err := body.complete(resp)
	return err == nil && body.inTrailer
}

// chunkedLine returns the CRLF-terminated line starting at off without its
// line ending, and the offset just past it; ok is false while the line is
// incomplete. A bare LF is malformed, as net/http has treated it since Go
// 1.23.8 and 1.24.2: accepting what a strict peer rejects would let the two
// disagree on where the message ends.
func chunkedLine(body []byte, off int) (line []byte, next int, ok bool, err error) {
	i := bytes.IndexByte(body[off:], '\n')
	if i < 0 {
		return nil, 0, false, nil
	}
	if i == 0 || body[off+i-1] != '\r' {
		return nil, 0, false, fmt.Errorf("%w: a line ends with a bare LF", errMalformedChunkedBody)
	}
	return body[off : off+i-1], off + i + 1, true, nil
}

// parseChunkSize parses a chunk-size line: hex digits, then optional
// whitespace and chunk extensions (";name=value"), which are ignored. A size
// above maxChunkSize is malformed.
//
// Its errors name the line by its length, never by its bytes or the number
// they spell: the line is the app's bytes, up to maxChunkedLineLen of them. A
// mis-framed chunk — a client sends a sized chunk, then the next chunk's data
// with no size line — makes that data the chunk-size line, and a size too
// large spells up to 16 of the app's hex digits back as a decimal. The error
// reaches the agent's log at Warn and Error (chunkedRequest, chunkedResponse)
// and, through readRequestV2 and readResponseV2, a recording's stopped-on
// reason (recordV2).
func parseChunkSize(line []byte) (int, error) {
	if i := bytes.IndexByte(line, ';'); i >= 0 {
		line = line[:i]
	}
	line = bytes.TrimRight(line, " \t")
	if len(line) == 0 {
		return 0, fmt.Errorf("%w: empty chunk-size line", errMalformedChunkedBody)
	}
	size, err := strconv.ParseUint(string(line), 16, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: a %d-byte chunk-size line that is not a hex size", errMalformedChunkedBody, len(line))
	}
	if size > maxChunkSize {
		return 0, fmt.Errorf("%w: a %d-digit chunk size larger than %d", errMalformedChunkedBody, len(line), maxChunkSize)
	}
	return int(size), nil
}

// errBadContentLength is returned for a Content-Length field value that does
// not parse as a length: not decimal digits alone (a sign, a list, nothing),
// or one too large for an int.
var errBadContentLength = errors.New("the Content-Length field value does not parse as a decimal length")

// contentLengthValue parses a Content-Length field value as net/http does
// (RFC 9110 §8.6: 1*DIGIT): "+5" and "-5", which strconv.Atoi takes, are no
// length, and net/http refuses a message that carries one. Its error names the
// value by its length only, as parseChunkSize's do: strconv's error quotes the
// value, which is the app's bytes (a client can send anything there), and it
// reached the agent's log at Error (HandleChunkedRequests,
// handleChunkedResponses) and the stopped-on reason of a recording
// (readRequestV2, readResponseV2). A value past math.MaxInt is no length
// either: the compare before the conversion is the bound, one CodeQL's
// integer-conversion check reads as such (a bitSize below 64 given to strconv
// is not).
func contentLengthValue(v string) (int, error) {
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n > math.MaxInt {
		return 0, fmt.Errorf("%w (a %d-byte value)", errBadContentLength, len(v))
	}
	return int(n), nil
}

// headScanner incrementally locates the governing HTTP/1 header section in a
// growing byte buffer in strictly O(N) total work across all reads, while
// enforcing a maximum header section size (maxBytes). Leading empty lines
// before requests (skipLeadingEmpty) and interim 1xx responses
// (skipInterim1xx) are controlled independently so single-section response
// readers (such as Expect: 100-continue inspection) never skip leading blank
// lines or collapse 1xx interims.
type headScanner struct {
	skipLeadingEmpty bool // true for requests (RFC 9112 §2.2 leading CRLF)
	skipInterim1xx   bool // true for final-response framing (skip 1xx interims)
	pos              int  // start of the current header section within msg
	leadingDone      bool // leading empty lines before a request have been skipped
	scanFrom         int  // next byte index in msg not yet scanned for '\n'
	startLineSeen    bool
	bytesScanned     int // total bytes examined across advance calls
}

func newRequestHeadScanner() headScanner {
	return headScanner{skipLeadingEmpty: true}
}

func newResponseHeadScanner() headScanner {
	return headScanner{skipInterim1xx: true}
}

func newSingleSectionHeadScanner() headScanner {
	return headScanner{}
}

func (s *headScanner) advance(msg []byte, maxBytes int) (head []byte, bodyStart int, status int, ok bool, err error) {
	if s.skipLeadingEmpty && !s.leadingDone {
		skipped := emptyLinesBefore(msg[s.pos:])
		s.bytesScanned += skipped
		s.pos += skipped
		if s.pos < len(msg) {
			// emptyLinesBefore strips all leading '\r' and '\n', so msg[s.pos]
			// is guaranteed to be the first byte of the request line.
			s.leadingDone = true
			s.scanFrom = s.pos
		} else {
			if maxBytes > 0 && len(msg) > maxBytes {
				return nil, 0, 0, false, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", pUtil.ErrHTTPHeaderTooLarge, maxBytes)
			}
			return nil, 0, 0, false, nil
		}
	}

	for {
		if s.scanFrom < s.pos {
			s.scanFrom = s.pos
		}
		// Back up by at most 2 bytes (the '\n' at the end of the previous line
		// plus an optional '\r') so a blank line split across reads ("\n" + "\r\n",
		// "\n\r" + "\n", or "\n" + "\n") is never missed.
		searchStart := s.scanFrom
		if s.startLineSeen && searchStart > s.pos {
			if searchStart >= s.pos+2 {
				searchStart -= 2
			} else {
				searchStart = s.pos
			}
		}

		end := -1
		scanAt := searchStart
		i := bytes.IndexByte(msg[scanAt:], '\n')
		for i >= 0 {
			nl := scanAt + i
			s.startLineSeen = true
			rest := msg[nl+1:]
			if len(rest) > 0 && rest[0] == '\n' {
				end = nl + 2
				break
			}
			if len(rest) > 1 && rest[0] == '\r' && rest[1] == '\n' {
				end = nl + 3
				break
			}
			j := bytes.IndexByte(rest, '\n')
			if j < 0 {
				break
			}
			scanAt = nl + 1
			i = j
		}

		if end < 0 {
			s.bytesScanned += len(msg) - searchStart
			s.scanFrom = len(msg)
			// Bound total header bytes (including leading empty lines on requests
			// and interim 1xx sections on responses).
			if maxBytes > 0 && len(msg) > maxBytes {
				return nil, 0, 0, false, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", pUtil.ErrHTTPHeaderTooLarge, maxBytes)
			}
			return nil, 0, 0, false, nil
		}

		s.bytesScanned += end - searchStart
		if maxBytes > 0 && end > maxBytes {
			return nil, 0, 0, false, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", pUtil.ErrHTTPHeaderTooLarge, maxBytes)
		}

		head, bodyStart = msg[s.pos:end], end
		if !s.skipInterim1xx {
			return head, bodyStart, 0, true, nil
		}
		status = responseStatus(head)
		if pUtil.IsInterimStatus(status) {
			s.pos = bodyStart
			s.scanFrom = bodyStart
			s.startLineSeen = false
			continue
		}
		return head, bodyStart, status, true, nil
	}
}

// messageHead finds the header section that governs msg's body: the request's
// own, or for a response the first one that is not an interim 1xx response (a
// 103 Early Hints or an unsolicited 100 Continue can precede the final response
// in the same read, and has no body). It returns that section (start line and
// header fields), the offset of the body after it, the response status (0 for
// a request), and ok=false while that section has not fully arrived. A
// section ends where net/http's reader ends it (headerSectionEnd), at a bare
// LF line end too. The empty lines before a request line (emptyLinesBefore)
// are skipped: two of them in front of the next request are no empty header
// section.
func messageHead(msg []byte, response bool) (head []byte, bodyStart int, status int, ok bool) {
	pos := 0
	if !response {
		pos = emptyLinesBefore(msg)
	}
	for {
		end := headerSectionEnd(msg[pos:])
		if end < 0 {
			return nil, 0, 0, false
		}
		head, bodyStart = msg[pos:pos+end], pos+end
		if !response {
			return head, bodyStart, 0, true
		}
		status = responseStatus(head)
		if pUtil.IsInterimStatus(status) {
			pos = bodyStart // an interim response: the final one follows
			continue
		}
		return head, bodyStart, status, true
	}
}

// headerSectionEnd is the offset just past the empty line that ends the header
// section msg starts with, or -1 while that line has not arrived. Lines end at
// an LF, the one CR before it dropped, as net/textproto's reader ends them, so
// the section is its first line (the start line) and the lines after it up to
// the first empty one: "\r\n" or a bare "\n". A server that ends its lines
// with a bare LF sends a section net/http's client reads: looking for
// "\r\n\r\n", keploy read on past it, into the body and the responses after
// it, to the connection's close.
func headerSectionEnd(msg []byte) int {
	i := bytes.IndexByte(msg, '\n') // the start line's end
	for i >= 0 {
		rest := msg[i+1:]
		if len(rest) > 0 && rest[0] == '\n' {
			return i + 2
		}
		if len(rest) > 1 && rest[0] == '\r' && rest[1] == '\n' {
			return i + 3
		}
		j := bytes.IndexByte(rest, '\n')
		if j < 0 {
			return -1
		}
		i += 1 + j
	}
	return -1
}

// finalResponse is resp from its final response on, framed by blank lines: the
// interim 1xx responses in front of it (a 100 Continue to an "Expect:
// 100-continue" request, a 103 Early Hints) are dropped. resp is returned as is
// when its final header section has not arrived. parseFinalResponse falls back
// to it for an interim net/http will not read.
func finalResponse(resp []byte) []byte {
	head, bodyStart, _, ok := messageHead(resp, true)
	if !ok {
		return resp
	}
	return resp[bodyStart-len(head):]
}

// responseAsRead is resp, a response its client read only in part
// (FinalHTTP.RespReadInPart), as a message net/http parses into what the
// client had: from its final response on, past any interim 1xx, with a header
// section cut short closed after its last whole line. The header line the
// client was cut in, and those after it, it never had. The status line must be
// whole: without it there is no response to record, and resp comes back
// unclosed, for the parse to fail on. A body cut short is left as it is; the
// caller reads it as far as it goes.
func responseAsRead(resp []byte) []byte {
	for {
		end := headerSectionEnd(resp)
		if end < 0 {
			break
		}
		if pUtil.IsInterimStatus(responseStatus(resp[:end])) {
			resp = resp[end:] // an interim response: the final one follows
			continue
		}
		return resp // its whole header section
	}
	end := bytes.LastIndexByte(resp, '\n')
	if end < 0 {
		return resp
	}
	return append(resp[:end+1:end+1], '\r', '\n')
}

// responseStatus is the status code of an HTTP/1.x response head, or 0 when
// its status line does not parse.
func responseStatus(head []byte) int {
	line := head
	if i := bytes.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	fields := bytes.Fields(line)
	if len(fields) < 2 || !bytes.HasPrefix(fields[0], []byte("HTTP/")) {
		return 0
	}
	code, err := strconv.Atoi(string(fields[1]))
	if err != nil {
		return 0
	}
	return code
}

// responseHasNoBody reports whether a response carries no body whatever its
// headers say (models.HTTPResponseHasNoBody): the answer to a HEAD, an
// interim 1xx, 204 or 304.
func responseHasNoBody(reqMethod string, status int) bool {
	return models.HTTPResponseHasNoBody(reqMethod, status)
}

// framedHeadOnly reports whether net/http's reader frames a final response as
// its head alone, whatever its fields say: one with no body by rule
// (responseHasNoBody), and a 101 (Switching Protocols), after whose head the
// connection carries the protocol it switched to, both ways, which net/http's
// client hands the connection over to. Their framing fields are read all the
// same (parseHeaders), and refused as net/http refuses them. keploy read a
// 101's Content-Length or chunked body off the switched-to protocol's bytes,
// and with neither field read them as its body to the connection's close.
func framedHeadOnly(reqMethod string, status int) bool {
	return responseHasNoBody(reqMethod, status) || status == http.StatusSwitchingProtocols
}

// startsWithInterimResponse reports whether resp begins with an interim 1xx
// response (a 100 Continue, a 103 Early Hints) rather than its final one.
func startsWithInterimResponse(resp []byte) bool {
	return pUtil.IsInterimStatus(responseStatus(resp))
}

// emptyLinesBefore is how many bytes of b are empty lines in front of a request
// line: its leading CR and LF bytes. They are no part of the request (RFC 9112
// §2.2: a server ignores at least one; a client may send them between
// requests, and an old one sends a CRLF after a POST body). It is the one rule
// for them: messageHead, requestMethod and dropEmptyLinesBeforeRequest skip
// them by it, nextRequestV2 takes a chunk that is nothing else, and replay's
// nextRequest drops them and reads on past bytes that are nothing else.
func emptyLinesBefore(b []byte) int {
	return len(b) - len(bytes.TrimLeft(b, "\r\n"))
}

// requestMethod is the method token of an HTTP/1.x request, or "". The empty
// lines before the request line (emptyLinesBefore) are skipped.
func requestMethod(req []byte) string {
	req = req[emptyLinesBefore(req):]
	if i := bytes.IndexByte(req, ' '); i > 0 {
		return string(req[:i])
	}
	return ""
}

// dropEmptyLinesBeforeRequest removes the empty lines in front of req's request
// line (emptyLinesBefore) and returns how many bytes that was.
// net/http.ReadRequest, which replay and both record paths parse a framed
// request with, does not skip them: it fails on them with `malformed HTTP
// request ""`. The bytes have already been relayed where the proxy relays;
// this only keeps them out of the request the proxy parses and records.
func dropEmptyLinesBeforeRequest(req *[]byte) int {
	n := emptyLinesBefore(*req)
	*req = (*req)[n:]
	return n
}

// awaitsContinue reports whether the client that sent req is waiting for a 100
// (Continue) before it sends the request's body (RFC 9110 §10.1.1): req holds
// the request's whole header section, which a server answers with a 100
// (expectsContinue) and which frames a body, and none of that body has
// arrived. A client that sends its body without waiting for the 100 — many do,
// and the RFC lets them — is not waiting for one, and a proxy that answers it
// anyway and then blocks for more bytes waits for bytes that are already in
// req.
func awaitsContinue(req []byte) bool {
	head, bodyStart, _, ok := messageHead(req, false)
	if !ok || bodyStart < len(req) || !expectsContinue(head) {
		return false
	}
	contentLength, chunked, _ := parseHeaders(head, false) // expectsContinue refused a refused framing
	return chunked || contentLength > 0
}

// expectsContinue reports whether head, a request's header section, is one
// net/http's server answers with a 100 (Continue) once its body is read, as
// its server decides (server.go): a request it reads (parseHeaders frames it,
// and it has a Host field, but for CONNECT, a valid one, and no field name
// with a space), of HTTP/1.1 or a later HTTP/1.x (it sends no 1xx to an
// HTTP/1.0 client, RFC 9110 §15.2), whose first Expect field holds the token
// 100-continue (hasToken: one element of a list, in any case). A later Expect
// field is not read. Its fields are read as headerFields reads them: an
// "Expect: 100-continue" on a folded line is part of the field before it.
func expectsContinue(head []byte) bool {
	major, minor, method, ok := startLine(head, false)
	if !ok || major != 1 || minor < 1 {
		return false
	}
	if _, _, err := parseHeaders(head, false); err != nil {
		return false
	}
	var expect, host []byte
	expects, hosts, spaced := 0, 0, false
	_ = headerFields(head, func(name, value []byte) { // parseHeaders read it whole
		switch {
		case bytes.IndexByte(name, ' ') >= 0:
			spaced = true // net/http's server refuses the request
		case asciiEqualFold(name, "expect"):
			if expects == 0 {
				expect = value
			}
			expects++
		case asciiEqualFold(name, "host"):
			host = value
			hosts++
		}
	})
	if spaced || hosts == 0 && method != http.MethodConnect || hosts == 1 && !httpguts.ValidHostHeader(string(host)) {
		return false
	}
	return hasToken(expect, "100-continue")
}

// hasToken reports whether token, in lower case, is an element of v, a list
// whose elements a space, a tab or a comma bound, compared without regard to
// ASCII case: net/http's test of an Expect value (header.go's hasToken).
func hasToken(v []byte, token string) bool {
	boundary := func(c byte) bool { return c == ' ' || c == ',' || c == '\t' }
	for sp := 0; sp+len(token) <= len(v); sp++ {
		end := sp + len(token)
		if (sp == 0 || boundary(v[sp-1])) && (end == len(v) || boundary(v[end])) && asciiEqualFold(v[sp:end], token) {
			return true
		}
	}
	return false
}
