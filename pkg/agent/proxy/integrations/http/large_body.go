package http

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/andybalholm/brotli"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/models"
)

// largeRespSpillThreshold is the response body size at or above which recordV2
// streams the body into a seekable spill file instead of growing finalResp in
// RAM. Exposed as a var so tests can exercise spilled chunked/gzip/fault paths
// without allocating tens of MiB.
var largeRespSpillThreshold int64 = 4 << 20

// largeBodyCopyBufBytes is the streaming copy buffer size when moving spilled
// bodies between readers and spill stores.
const largeBodyCopyBufBytes = 64 << 10

// respSpillWriteError wraps a BodySpill.Write failure during mock assembly
// (for example when unchunking into a scratch spill exhausts the spill budget)
// so recordV2 and recordFault report the exchange left out under
// supervisor.LeftOutBodySpillFailed instead of treating it as an HTTP decode
// error that stops the connection.
type respSpillWriteError struct {
	err error
}

func (e *respSpillWriteError) Error() string { return e.err.Error() }
func (e *respSpillWriteError) Unwrap() error { return e.err }

// spillErrWriter distinguishes BodySpill.Write failures from upstream reader
// errors during io.CopyBuffer.
type spillErrWriter struct {
	w   io.Writer
	err error
}

func (s *spillErrWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil && s.err == nil {
		s.err = err
	}
	return n, err
}

// spillReader implements io.Reader over a supervisor.BodySpill starting at
// offset 0.
type spillReader struct {
	s   supervisor.BodySpill
	off int64
}

func newSpillReader(s supervisor.BodySpill) *spillReader {
	return &spillReader{s: s}
}

func (r *spillReader) Read(p []byte) (int, error) {
	n, err := r.s.ReadAt(p, r.off)
	r.off += int64(n)
	return n, err
}

// chunkedStreamState is the incremental RFC 9112 §7.1 framing state for
// streaming chunked bodies without buffering the whole response in RAM.
type chunkedStreamState uint8

const (
	csChunkLine chunkedStreamState = iota
	csChunkData
	csChunkCR
	csChunkLF
	csTrailerLine
	csDone
)

// chunkedStreamFramer frames a chunked HTTP/1.1 body incrementally from
// arriving slices without retaining previously seen body bytes. It enforces
// the same RFC 9112 §7.1 rules as chunkedBody.feed (strict CRLF, max line len,
// maxChunkSize, optional trailers).
type chunkedStreamFramer struct {
	state chunkedStreamState
	rem   int64
	line  []byte
}

func (f *chunkedStreamFramer) inTrailer() bool {
	return f.state == csTrailerLine || f.state == csDone
}

// feed consumes up to len(p) bytes of the chunked body, returning the exact
// number of bytes belonging to this body, whether the body is complete, and any
// framing error. Bytes at p[consumed:] belong to whatever follows on the
// connection.
func (f *chunkedStreamFramer) feed(p []byte) (consumed int, done bool, err error) {
	i := 0
	for i < len(p) && f.state != csDone {
		switch f.state {
		case csChunkLine, csTrailerLine:
			nl := bytes.IndexByte(p[i:], '\n')
			if nl < 0 {
				if len(f.line)+len(p)-i > maxChunkedLineLen {
					return i, false, fmt.Errorf("%w: a line longer than %d bytes has no line ending", errMalformedChunkedBody, maxChunkedLineLen)
				}
				f.line = append(f.line, p[i:]...)
				return len(p), false, nil
			}
			piece := p[i : i+nl+1]
			if len(f.line)+len(piece) > maxChunkedLineLen+1 {
				return i, false, fmt.Errorf("%w: a line longer than %d bytes has no line ending", errMalformedChunkedBody, maxChunkedLineLen)
			}
			f.line = append(f.line, piece...)
			i += nl + 1
			if len(f.line) < 2 || f.line[len(f.line)-2] != '\r' {
				return i, false, fmt.Errorf("%w: a line ends with a bare LF", errMalformedChunkedBody)
			}
			content := f.line[:len(f.line)-2]
			if f.state == csTrailerLine {
				f.line = f.line[:0]
				if len(content) == 0 {
					f.state = csDone
				}
				continue
			}
			size, serr := parseChunkSize(content)
			f.line = f.line[:0]
			if serr != nil {
				return i, false, serr
			}
			if size == 0 {
				f.state = csTrailerLine
				continue
			}
			if size > math.MaxInt-2 {
				return i, false, fmt.Errorf("%w: a chunk size larger than any body this reader can hold", errMalformedChunkedBody)
			}
			f.rem = int64(size)
			f.state = csChunkData

		case csChunkData:
			avail := int64(len(p) - i)
			take := min(avail, f.rem)
			i += int(take)
			f.rem -= take
			if f.rem == 0 {
				f.state = csChunkCR
			}

		case csChunkCR:
			if p[i] != '\r' {
				return i, false, fmt.Errorf("%w: chunk data is not followed by CRLF", errMalformedChunkedBody)
			}
			i++
			f.state = csChunkLF

		case csChunkLF:
			if p[i] != '\n' {
				return i, false, fmt.Errorf("%w: chunk data is not followed by CRLF", errMalformedChunkedBody)
			}
			i++
			f.state = csChunkLine
		}
	}
	return i, f.state == csDone, nil
}

// respSpillState tracks a large HTTP/1 response whose body is streamed to disk
// (or discarded when draining after OpenAtStop or after a spill write failure)
// instead of being grown in RAM.
type respSpillState struct {
	active        bool
	discard       bool
	spillErr      error // first spill write error; once set, spill is closed and discard drains framing
	spill         supervisor.BodySpill
	headLen       int   // byte length of raw header block preceding the spilled body
	contentLength int64 // >=0 when Content-Length framed; -1 otherwise
	chunked       bool
	bodyRead      int64
	chunkFramer   chunkedStreamFramer
	done          bool
}

func (rs *respSpillState) close() {
	if rs != nil && rs.spill != nil {
		_ = rs.spill.Close()
		rs.spill = nil
	}
}

func (rs *respSpillState) writeBody(p []byte) {
	if len(p) == 0 || rs.discard {
		return
	}
	if _, err := rs.spill.Write(p); err != nil {
		if rs.spillErr == nil {
			rs.spillErr = err
		}
		rs.close()
		rs.discard = true
	}
}

// readResponseV2OrStop is readMessageV2OrStop for HTTP/1 responses, adding:
//  1. one-shot pre-allocation for medium known Content-Length bodies (avoiding
//     slice-doubling garbage), and
//  2. streaming disk spill once a response body reaches largeRespSpillThreshold
//     so multi-tens-of-MiB responses keep <1 MiB in RAM while draining from
//     DestStream.
func readResponseV2OrStop(
	ctx context.Context,
	stream *fakeconn.FakeConn,
	msg *[]byte,
	rs *respSpillState,
	frame *messageFrame,
	writes *[]respWrite,
	stop <-chan struct{},
	lastRead *time.Time,
	discardBody bool,
) (time.Time, error) {
	return readResponseV2OrStopWithHook(ctx, stream, msg, rs, frame, writes, stop, lastRead, discardBody, nil)
}

func readResponseV2OrStopWithHook(
	ctx context.Context,
	stream *fakeconn.FakeConn,
	msg *[]byte,
	rs *respSpillState,
	frame *messageFrame,
	writes *[]respWrite,
	stop <-chan struct{},
	lastRead *time.Time,
	discardBody bool,
	onChunk func(fakeconn.Chunk) error,
) (time.Time, error) {
	return readResponseV2OrStopWithOpenTracker(ctx, stream, msg, rs, frame, writes, stop, lastRead, discardBody, onChunk, nil)
}

func readResponseV2OrStopWithOpenTracker(
	ctx context.Context,
	stream *fakeconn.FakeConn,
	msg *[]byte,
	rs *respSpillState,
	frame *messageFrame,
	writes *[]respWrite,
	stop <-chan struct{},
	lastRead *time.Time,
	discardBody bool,
	onChunk func(fakeconn.Chunk) error,
	openTrack *openCallTracker,
) (time.Time, error) {
	if rs == nil {
		return readMessageV2OrStopWithOpenTracker(stream, msg, frame, writes, stop, lastRead, onChunk, openTrack)
	}
	var lastWr time.Time

	if rs.active {
		if rs.done {
			return lastWr, nil
		}
		return streamSpilledResponseV2(stream, rs, writes, stop, lastRead, onChunk, openTrack)
	}

	// Check whether *msg already completes or should transition to spill.
	var initReadAt time.Time
	if lastRead != nil {
		initReadAt = *lastRead
	}
	if transitioned, done, err := maybeStartRespSpillWithOpenTracker(ctx, msg, rs, frame, discardBody, openTrack, initReadAt); err != nil {
		return lastWr, err
	} else if done {
		return lastWr, nil
	} else if transitioned {
		return streamSpilledResponseV2(stream, rs, writes, stop, lastRead, onChunk, openTrack)
	}

	_, done, err := frame.end(*msg)
	for !done && err == nil {
		c, perr := stream.PeekOrStop(stop)
		if perr != nil {
			return lastWr, perr
		}
		if onChunk != nil {
			if herr := onChunk(c); herr != nil {
				return lastWr, herr
			}
		}
		from := len(*msg)
		*msg = append(*msg, c.Bytes...)

		// If the header just completed, either pre-size the buffer once (medium
		// Content-Length) or transition into streaming spill (large body).
		var end int
		if transitioned, sdone, serr := maybeStartRespSpillAfterAppend(ctx, stream, msg, from, len(c.Bytes), rs, frame, discardBody, openTrack, c.ReadAt); serr != nil {
			return lastWr, serr
		} else if transitioned {
			if !c.WrittenAt.IsZero() {
				lastWr = c.WrittenAt
			}
			if lastRead != nil && !c.ReadAt.IsZero() {
				*lastRead = c.ReadAt
			}
			if writes != nil {
				noteWrite(writes, rs.headLen+int(rs.bodyRead), c.WrittenAt)
			}
			if sdone {
				return lastWr, nil
			}
			lw, serr := streamSpilledResponseV2(stream, rs, writes, stop, lastRead, onChunk, openTrack)
			if !lw.IsZero() {
				lastWr = lw
			}
			return lastWr, serr
		}

		if end, done, err = frame.end(*msg); done {
			*msg = (*msg)[:end]
		}
		if len(*msg)-from < len(c.Bytes) {
			_, _ = stream.Read((*msg)[from:])
		} else {
			_, _ = stream.ReadChunk()
		}
		if !c.WrittenAt.IsZero() {
			lastWr = c.WrittenAt
		}
		if lastRead != nil && !c.ReadAt.IsZero() {
			*lastRead = c.ReadAt
		}
		if writes != nil {
			noteWrite(writes, len(*msg), c.WrittenAt)
		}
		if openTrack != nil && !done && err == nil {
			openTrack.onInMemoryProgress(*msg, from, c.ReadAt)
		}
	}
	return lastWr, err
}

// maybeStartRespSpill checks an already-accumulated *msg (for example from a
// prefetched 100-continue response or post-OpenAtStop retry) and transitions to
// streaming spill when the body exceeds largeRespSpillThreshold.
func maybeStartRespSpill(ctx context.Context, msg *[]byte, rs *respSpillState, frame *messageFrame, discardBody bool) (transitioned, done bool, err error) {
	return maybeStartRespSpillWithOpenTracker(ctx, msg, rs, frame, discardBody, nil, time.Time{})
}

func maybeStartRespSpillWithOpenTracker(ctx context.Context, msg *[]byte, rs *respSpillState, frame *messageFrame, discardBody bool, openTrack *openCallTracker, readAt time.Time) (transitioned, done bool, err error) {
	head, bodyStart, status, ok := messageHead(*msg, true)
	if !ok {
		return false, false, nil
	}
	contentLength, chunked, perr := parseHeaders(head, true)
	if perr != nil {
		// Defer header parse errors to frame.end(*msg) in the caller loop so
		// the peeked chunk is still consumed from stream before returning err,
		// matching readMessageV2OrStopWithHook on zero-loss malformed responses.
		return false, false, nil
	}
	if framedHeadOnly(frame.reqMethod, status) || tunnelFollows(frame.reqMethod, status) {
		return false, false, nil
	}
	thresh := largeRespSpillThreshold
	if thresh <= 0 {
		return false, false, nil
	}
	bodyLen := int64(len(*msg) - bodyStart)
	shouldSpill := discardBody ||
		(contentLength >= 0 && int64(contentLength) >= thresh) ||
		(contentLength < 0 && bodyLen >= thresh)
	if !shouldSpill {
		preallocateMsg(msg, bodyStart, contentLength)
		return false, false, nil
	}
	var sp supervisor.BodySpill
	if !discardBody {
		sp, err = supervisor.OpenBodySpill(ctx)
		if err != nil || sp == nil {
			// Spill disabled or unavailable: stay in memory, pre-sized if known.
			preallocateMsg(msg, bodyStart, contentLength)
			return false, false, nil
		}
	}
	prefix := (*msg)[bodyStart:]
	rs.active = true
	rs.discard = discardBody
	rs.spill = sp
	rs.headLen = bodyStart
	rs.contentLength = int64(contentLength)
	rs.chunked = chunked
	if err := rs.consumePrefix(prefix); err != nil {
		rs.close()
		return true, false, err
	}
	// Release the large backing array immediately; keep only the small header block.
	headCopy := make([]byte, bodyStart)
	copy(headCopy, (*msg)[:bodyStart])
	if openTrack != nil && !openTrack.registered && !rs.done {
		openTrack.onSpillTransition(headCopy, prefix, readAt)
	}
	*msg = headCopy
	return true, rs.done, nil
}

// maybeStartRespSpillAfterAppend runs right after appending a peeked chunk of
// chunkLen bytes at offset `from` in *msg, BEFORE consuming that chunk from
// stream. If it transitions to streaming spill, it also consumes the exact
// bytes belonging to this response from stream so keep-alive framing stays
// exact even when the terminating chunk carries the start of the next response.
func maybeStartRespSpillAfterAppend(
	ctx context.Context,
	stream *fakeconn.FakeConn,
	msg *[]byte,
	from, chunkLen int,
	rs *respSpillState,
	frame *messageFrame,
	discardBody bool,
	openTrack *openCallTracker,
	readAt time.Time,
) (transitioned, done bool, err error) {
	head, bodyStart, status, ok := messageHead(*msg, true)
	if !ok {
		return false, false, nil
	}
	contentLength, chunked, perr := parseHeaders(head, true)
	if perr != nil {
		// Defer header parse errors to frame.end(*msg) in the caller loop so
		// the peeked chunk is still consumed from stream before returning err,
		// matching readMessageV2OrStopWithHook on zero-loss malformed responses.
		return false, false, nil
	}
	if framedHeadOnly(frame.reqMethod, status) || tunnelFollows(frame.reqMethod, status) {
		return false, false, nil
	}
	thresh := largeRespSpillThreshold
	if thresh <= 0 {
		return false, false, nil
	}
	bodyLen := int64(len(*msg) - bodyStart)
	shouldSpill := discardBody ||
		(contentLength >= 0 && int64(contentLength) >= thresh) ||
		(contentLength < 0 && bodyLen >= thresh)
	if !shouldSpill {
		preallocateMsg(msg, bodyStart, contentLength)
		return false, false, nil
	}
	var sp supervisor.BodySpill
	if !discardBody {
		sp, err = supervisor.OpenBodySpill(ctx)
		if err != nil || sp == nil {
			preallocateMsg(msg, bodyStart, contentLength)
			return false, false, nil
		}
	}
	rs.active = true
	rs.discard = discardBody
	rs.spill = sp
	rs.headLen = bodyStart
	rs.contentLength = int64(contentLength)
	rs.chunked = chunked

	prefix := (*msg)[bodyStart:]
	consumedPrefix, ferr := rs.consumePrefixBounded(prefix)
	if ferr != nil {
		rs.close()
		return true, false, ferr
	}
	// Total bytes of *msg belonging to this response = bodyStart + consumedPrefix.
	usedTotal := bodyStart + consumedPrefix
	usedFromChunk := usedTotal - from
	if usedFromChunk < 0 {
		usedFromChunk = 0
	}
	if usedFromChunk < chunkLen {
		var tmp [largeBodyCopyBufBytes]byte
		rem := usedFromChunk
		for rem > 0 {
			n := min(rem, len(tmp))
			_, _ = stream.Read(tmp[:n])
			rem -= n
		}
	} else {
		_, _ = stream.ReadChunk()
	}

	headCopy := make([]byte, bodyStart)
	copy(headCopy, (*msg)[:bodyStart])
	if openTrack != nil && !rs.done {
		if !openTrack.registered {
			openTrack.onSpillTransition(headCopy, prefix[:consumedPrefix], readAt)
		} else {
			start := max(from, bodyStart)
			if start < usedTotal {
				openTrack.onSpilledChunk((*msg)[start:usedTotal], readAt)
			} else {
				openTrack.onSpilledChunk(nil, readAt)
			}
		}
	}
	*msg = headCopy
	return true, rs.done, nil
}

func (rs *respSpillState) consumePrefix(prefix []byte) error {
	_, err := rs.consumePrefixBounded(prefix)
	return err
}

func (rs *respSpillState) consumePrefixBounded(prefix []byte) (int, error) {
	if rs.contentLength >= 0 {
		take := int(min(int64(len(prefix)), rs.contentLength-rs.bodyRead))
		rs.writeBody(prefix[:take])
		rs.bodyRead += int64(take)
		if rs.bodyRead >= rs.contentLength {
			rs.done = true
		}
		return take, nil
	}
	if rs.chunked {
		consumed, done, err := rs.chunkFramer.feed(prefix)
		if err != nil {
			return 0, err
		}
		rs.writeBody(prefix[:consumed])
		rs.bodyRead += int64(consumed)
		rs.done = done
		return consumed, nil
	}
	// Close-delimited response body.
	rs.writeBody(prefix)
	rs.bodyRead += int64(len(prefix))
	return len(prefix), nil
}

func streamSpilledResponseV2(stream *fakeconn.FakeConn, rs *respSpillState, writes *[]respWrite, stop <-chan struct{}, lastRead *time.Time, onChunk func(fakeconn.Chunk) error, openTrack *openCallTracker) (time.Time, error) {
	var lastWr time.Time
	var discardScratch [largeBodyCopyBufBytes]byte
	for !rs.done {
		c, perr := stream.PeekOrStop(stop)
		if perr != nil {
			return lastWr, perr
		}
		if onChunk != nil {
			if herr := onChunk(c); herr != nil {
				return lastWr, herr
			}
		}
		var take int
		switch {
		case rs.contentLength >= 0:
			need := rs.contentLength - rs.bodyRead
			take = int(min(int64(len(c.Bytes)), need))
			rs.writeBody(c.Bytes[:take])
			rs.bodyRead += int64(take)
			if rs.bodyRead >= rs.contentLength {
				rs.done = true
			}
		case rs.chunked:
			var err error
			take, rs.done, err = rs.chunkFramer.feed(c.Bytes)
			if err != nil {
				return lastWr, err
			}
			rs.writeBody(c.Bytes[:take])
			rs.bodyRead += int64(take)
		default:
			take = len(c.Bytes)
			rs.writeBody(c.Bytes)
			rs.bodyRead += int64(take)
		}

		if take < len(c.Bytes) {
			rem := take
			for rem > 0 {
				n := min(rem, len(discardScratch))
				_, _ = stream.Read(discardScratch[:n])
				rem -= n
			}
		} else {
			_, _ = stream.ReadChunk()
		}
		if !c.WrittenAt.IsZero() {
			lastWr = c.WrittenAt
		}
		if lastRead != nil && !c.ReadAt.IsZero() {
			*lastRead = c.ReadAt
		}
		if writes != nil && !rs.discard {
			noteWrite(writes, rs.headLen+int(rs.bodyRead), c.WrittenAt)
		}
		if openTrack != nil && !rs.done {
			openTrack.onSpilledChunk(c.Bytes[:take], c.ReadAt)
		}
	}
	return lastWr, nil
}

// preallocateMsg grows *msg once to bodyStart+contentLength when Content-Length
// is known and below largeRespSpillThreshold, preventing repeated slice
// doubling without letting an untrusted Content-Length header allocate tens of
// MiB upfront when disk spill is disabled.
func preallocateMsg(msg *[]byte, bodyStart, contentLength int) {
	if contentLength <= 0 || int64(contentLength) >= largeRespSpillThreshold {
		return
	}
	want := bodyStart + contentLength
	if want <= cap(*msg) || want > int(pkg.MaxDecompressedSize) {
		return
	}
	grown := make([]byte, len(*msg), want)
	copy(grown, *msg)
	*msg = grown
}

// parseSpilledResponse parses the response headers from m.Resp paired with the
// spilled wire body in m.RespBodySpill (skipping interim 1xx blocks identically
// to parseFinalResponse).
func parseSpilledResponse(m *FinalHTTP, req *http.Request) (resp *http.Response, cut bool, err error) {
	defer func() {
		if err == nil && tunnelFollows(req.Method, resp.StatusCode) {
			resp.Body, resp.ContentLength = http.NoBody, 0
		}
	}()
	mr := io.MultiReader(bytes.NewReader(m.Resp), newSpillReader(m.RespBodySpill))
	br := bufio.NewReaderSize(mr, largeBodyCopyBufBytes)
	interim := 0
	for {
		resp, err = http.ReadResponse(br, req)
		if err != nil || !pUtil.IsInterimStatus(resp.StatusCode) {
			break
		}
		interim = resp.StatusCode
	}
	if err == nil {
		return resp, false, nil
	}
	// Mirror parseFinalResponse: retry on finalResponse(m.Resp) if a malformed
	// 1xx interim preceded the final status block.
	if tail := finalResponse(m.Resp); len(tail) < len(m.Resp) {
		mr2 := io.MultiReader(bytes.NewReader(tail), newSpillReader(m.RespBodySpill))
		if resp2, err2 := http.ReadResponse(bufio.NewReaderSize(mr2, largeBodyCopyBufBytes), req); err2 == nil {
			return resp2, false, nil
		}
	}
	if interim != 0 && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		return nil, false, fmt.Errorf("parse response: the final response after a %d never arrived whole: %w",
			interim, io.ErrUnexpectedEOF)
	}
	return nil, false, fmt.Errorf("parse response: %w", err)
}

// readResponseBodyExact reads respParsed.Body with minimal memory amplification:
//   - known Content-Length backed by >= ContentLength buffered/spilled bytes:
//     allocates exact ContentLength once (avoids untrusted-header OOM/pinning).
//   - spilled chunked/close-delimited: unchunks through a scratch BodySpill then
//     allocates exact decoded length once.
//   - otherwise: falls back to io.ReadAll.
func readResponseBodyExact(ctx context.Context, respParsed *http.Response, reqMethod string, spilled bool, availBodyBytes int64) ([]byte, error) {
	if respParsed.Body == nil || respParsed.Body == http.NoBody || responseHasNoBody(reqMethod, respParsed.StatusCode) {
		return nil, nil
	}
	if respParsed.ContentLength >= 0 && respParsed.ContentLength <= pkg.MaxDecompressedSize && availBodyBytes >= respParsed.ContentLength {
		if respParsed.ContentLength == 0 {
			return nil, nil
		}
		buf := make([]byte, respParsed.ContentLength)
		n, err := io.ReadFull(respParsed.Body, buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			// Shrink truncated buffers so a short body never pins a huge backing array.
			if n < len(buf)/2 {
				return append([]byte(nil), buf[:n]...), err
			}
			return buf[:n], err
		}
		return buf, nil
	}
	if !spilled {
		return io.ReadAll(respParsed.Body)
	}
	// Chunked or close-delimited spilled body: stream into a scratch spill to
	// learn exact decoded length without slice doubling, then allocate once.
	decodedSpill, oerr := supervisor.OpenBodySpill(ctx)
	if oerr != nil || decodedSpill == nil {
		return io.ReadAll(respParsed.Body)
	}
	defer func() { _ = decodedSpill.Close() }()

	copyBuf := make([]byte, largeBodyCopyBufBytes)
	sw := &spillErrWriter{w: decodedSpill}
	_, cerr := io.CopyBuffer(sw, respParsed.Body, copyBuf)
	if sw.err != nil {
		return nil, &respSpillWriteError{err: sw.err}
	}
	size := decodedSpill.Size()
	if size == 0 {
		return nil, cerr
	}
	out := make([]byte, size)
	_, rerr := io.ReadFull(newSpillReader(decodedSpill), out)
	if cerr != nil {
		return out, cerr
	}
	return out, rerr
}

// decodeSpilledHTTPBody decompresses a complete spilled response body (gzip,
// br, or zstd) via streaming into a scratch spill file so compressed and
// decompressed copies are never held in RAM simultaneously. Falls back to
// pkg.DecodeHTTPBody for unsupported/corrupt/partial encodings or when digest
// headers require raw wire bytes.
func decodeSpilledHTTPBody(ctx context.Context, respParsed *http.Response, enc string, limit int64) (decoded []byte, handled bool, err error) {
	norm := strings.ToLower(strings.TrimSpace(enc))
	if norm != "gzip" && norm != "br" && norm != "zstd" {
		return nil, false, nil
	}
	if hasDigestHeader(respParsed.Header) {
		// Rare case: a digest header (ETag/Content-MD5/Digest/x-amz-checksum-*)
		// needs both decoded and wire bytes for bodydigest.Note.
		return nil, false, nil
	}
	outSpill, oerr := supervisor.OpenBodySpill(ctx)
	if oerr != nil || outSpill == nil {
		return nil, false, nil
	}
	defer func() { _ = outSpill.Close() }()

	var decReader io.Reader
	var closer io.Closer
	switch norm {
	case "gzip":
		gr, gerr := gzip.NewReader(respParsed.Body)
		if gerr != nil {
			return nil, false, nil
		}
		decReader, closer = gr, gr
	case "br":
		decReader = brotli.NewReader(respParsed.Body)
	case "zstd":
		zr, zerr := pkg.NewZstdHTTPReader(respParsed.Body)
		if zerr != nil {
			return nil, false, nil
		}
		decReader = zr
		defer zr.Close()
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	// Copy up to limit+1 bytes to enforce pkg.MaxDecompressedSize identically
	// to pkg.Decompress.
	copyBuf := make([]byte, largeBodyCopyBufBytes)
	lr := io.LimitReader(decReader, limit+1)
	n, cerr := io.CopyBuffer(outSpill, lr, copyBuf)
	if n > limit {
		return nil, true, pkg.ErrDecompressedTooLarge
	}
	if cerr != nil {
		return nil, false, nil
	}
	size := outSpill.Size()
	if size == 0 {
		return nil, true, nil
	}
	out := make([]byte, size)
	if _, rerr := io.ReadFull(newSpillReader(outSpill), out); rerr != nil {
		return nil, false, nil
	}
	return out, true, nil
}

func hasDigestHeader(h http.Header) bool {
	for k := range h {
		if bodydigest.IsHeader(strings.ToLower(k)) {
			return true
		}
	}
	return false
}

// bytesToStringOwned converts an exclusively-owned, freshly allocated []byte
// that will never be mutated again into a string without allocating an extra
// copy. For an 80 MiB HTTP response body this saves an entire 80 MiB allocation.
func bytesToStringOwned(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// answerMarksSpilled is answerMarks for a response whose wire body was
// streamed into a seekable supervisor.BodySpill rather than kept in m.Resp.
// It produces the exact same models.HTTPAnswerMarks as answerMarks without
// loading the whole wire body into RAM.
func answerMarksSpilled(head []byte, spill supervisor.BodySpill, writes []respWrite, encoding string, bodyLen int) *models.HTTPAnswerMarks {
	if spill == nil || len(writes) == 0 {
		return nil
	}
	for _, w := range writes {
		if w.at.IsZero() {
			return nil
		}
	}
	if len(writes) == 1 {
		at := writes[0].at
		return &models.HTTPAnswerMarks{Head: at, Writes: []models.HTTPAnswerWrite{{Offset: bodyLen, TS: at}}}
	}
	hdrBytes, bodyStart, _, ok := messageHead(head, true)
	if !ok {
		return nil
	}
	first := len(writes) - 1
	for i, w := range writes {
		if w.end >= bodyStart {
			first = i
			break
		}
	}
	marks := &models.HTTPAnswerMarks{Head: writes[first].at}
	bodyWrites := writes[first:]
	ends := make([]int, len(bodyWrites))
	for i, w := range bodyWrites {
		ends[i] = w.end - bodyStart
	}
	contentLength, chunked, err := parseHeaders(hdrBytes, true)
	if err != nil {
		return nil
	}
	spillSize := spill.Size()
	var decoded []int
	var wireReader io.Reader
	switch {
	case chunked:
		if decoded, ok = dechunkedAtSpill(spill, ends); !ok {
			return nil
		}
		wireReader = httputil.NewChunkedReader(newSpillReader(spill))
	case contentLength >= 0:
		n := int(min(int64(contentLength), spillSize))
		decoded = make([]int, len(ends))
		for i, e := range ends {
			decoded[i] = min(e, n)
		}
		wireReader = io.LimitReader(newSpillReader(spill), int64(n))
	default:
		decoded = ends
		wireReader = newSpillReader(spill)
	}
	normEnc := strings.ToLower(strings.TrimSpace(encoding))
	switch normEnc {
	case "gzip", "br", "zstd":
		if decoded, ok = decodedAtReader(normEnc, wireReader, decoded); !ok {
			return nil
		}
	}
	if decoded[len(decoded)-1] != bodyLen {
		return nil
	}
	last, prev := len(bodyWrites)-1, 0
	for i, w := range bodyWrites {
		if i < last && decoded[i] <= prev {
			continue
		}
		marks.Writes = append(marks.Writes, models.HTTPAnswerWrite{Offset: decoded[i], TS: w.at})
		prev = decoded[i]
	}
	return marks
}

// dechunkedAtSpill computes dechunked body offsets for each wire end in ends
// by scanning chunk headers directly via spill.ReadAt without copying chunk
// payloads into RAM. It probes a small 256-byte window first and only falls
// back to maxChunkedLineLen+2 for oversized chunk-extension lines.
func dechunkedAtSpill(spill supervisor.BodySpill, ends []int) ([]int, bool) {
	const chunkLineProbeBytes = 256
	decoded := make([]int, len(ends))
	total := spill.Size()
	var pos, dataLen int64
	ei := 0
	var probeBuf [chunkLineProbeBytes]byte
	var wideBuf []byte
	for pos < total {
		want := min(int64(len(probeBuf)), total-pos)
		n, err := spill.ReadAt(probeBuf[:want], pos)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false
		}
		chunk := probeBuf[:n]
		line := bytes.Index(chunk, []byte("\r\n"))
		if line < 0 && int64(n) < total-pos {
			maxWant := min(int64(maxChunkedLineLen+2), total-pos)
			if int64(n) < maxWant {
				if wideBuf == nil {
					wideBuf = make([]byte, maxChunkedLineLen+2)
				}
				wn, werr := spill.ReadAt(wideBuf[:maxWant], pos)
				if werr != nil && !errors.Is(werr, io.EOF) {
					return nil, false
				}
				chunk = wideBuf[:wn]
				line = bytes.Index(chunk, []byte("\r\n"))
			}
		}
		if line < 0 {
			break
		}
		sizeField, _, _ := strings.Cut(string(chunk[:line]), ";")
		size, perr := strconv.ParseInt(strings.TrimSpace(sizeField), 16, 0)
		start := pos + int64(line) + 2
		if perr != nil || size < 0 || size > total-start {
			return nil, false
		}
		for ei < len(ends) && int64(ends[ei]) <= start {
			decoded[ei] = int(dataLen)
			ei++
		}
		if size == 0 {
			break
		}
		end := start + size
		for ei < len(ends) && int64(ends[ei]) < end {
			decoded[ei] = int(dataLen + max(int64(ends[ei])-start, 0))
			ei++
		}
		dataLen += size
		pos = end + 2
	}
	for ; ei < len(ends); ei++ {
		decoded[ei] = int(dataLen)
	}
	return decoded, true
}

// decodedAtReader is decodedAt streaming compressed wire bytes from src in
// bounded 32 KiB chunks instead of holding the entire compressed body in RAM.
func decodedAtReader(encoding string, src io.Reader, ends []int) ([]int, bool) {
	feed := &feedReader{in: make(chan []byte), need: make(chan struct{})}
	done := make(chan struct{})
	produced := 0
	var failed bool
	go func() {
		defer close(done)
		var r io.Reader
		switch encoding {
		case "gzip":
			zr, err := gzip.NewReader(feed)
			if err != nil {
				failed = true
				return
			}
			defer func() { _ = zr.Close() }()
			r = zr
		case "zstd":
			zr, err := pkg.NewZstdHTTPReader(feed)
			if err != nil {
				failed = true
				return
			}
			defer zr.Close()
			r = zr
		default:
			r = brotli.NewReader(feed)
		}
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			produced += n
			if err == io.EOF {
				return
			}
			if err != nil {
				failed = !feed.closed
				return
			}
		}
	}()
	out := make([]int, len(ends))
	prev := 0
	chunkBuf := make([]byte, 32<<10)
	for i, end := range ends {
		rem := end - prev
		if rem < 0 {
			rem = 0
		}
		select {
		case <-feed.need:
		case <-done:
			for j := max(i-1, 0); j < len(out); j++ {
				out[j] = produced
			}
			return out, !failed
		}
		if i > 0 {
			out[i-1] = produced
		}
		if rem == 0 {
			feed.in <- nil
			prev = end
			continue
		}
		first := true
		for rem > 0 {
			if !first {
				select {
				case <-feed.need:
				case <-done:
					for j := i; j < len(out); j++ {
						out[j] = produced
					}
					return out, !failed
				}
			}
			first = false
			want := min(rem, len(chunkBuf))
			n, rerr := io.ReadFull(src, chunkBuf[:want])
			if n > 0 {
				feed.in <- chunkBuf[:n]
				rem -= n
			}
			if rerr != nil {
				if n == 0 {
					feed.in <- nil
				}
				break
			}
		}
		prev = end
	}
	select {
	case <-feed.need:
		close(feed.in)
		<-done
	case <-done:
	}
	out[len(out)-1] = produced
	return out, !failed
}
