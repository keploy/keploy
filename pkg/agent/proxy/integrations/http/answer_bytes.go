package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	// answerSingleWriteMax is the response size threshold below which answers
	// are coalesced into a single conn.Write (one packet, same latency). At or
	// above this size, head and body are written via net.Buffers (writev) so
	// the body is never copied into a second buffer.
	answerSingleWriteMax = 64 << 10

	// answerKeepMaxEntry caps the encoded wire size of a single answer cached
	// in keptAnswers so repeated serves of large responses never pin megabytes
	// of duplicate wire bytes in RAM, while allowing compressible configs/JSON
	// documents whose encoded size fits to avoid re-compressing on every serve.
	answerKeepMaxEntry int64 = 512 << 10
)

// answerCompressSpillThreshold is the decoded body size at or above which
// compressed answers (gzip/br/zstd) stream their compressed output through a
// BodySpill to compute exact Content-Length and wire digests in O(1) RAM
// without switching framing to chunked. Internal var, settable in tests only.
var answerCompressSpillThreshold int64 = 4 << 20

var answerCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

// readOnlyStringBytes returns a read-only []byte view of s with zero copy.
// Callers must never mutate the returned slice.
func readOnlyStringBytes(s string) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

func isCompressibleEncoding(enc string) bool {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "gzip", "br", "zstd":
		return true
	}
	return false
}

// localAnswerSpill is an unlinked temp-file supervisor.BodySpill used when no
// caller-supplied BodySpillOpener is attached to ctx (plain OSS replay). On
// Unix the file is unlinked right after creation; on platforms that forbid
// removing an open file (Windows), Close removes it after closing.
type localAnswerSpill struct {
	f    *os.File
	path string
	size int64
}

func newLocalAnswerSpill() (supervisor.BodySpill, error) {
	f, err := os.CreateTemp("", "keploy-http-answer-*.spill")
	if err != nil {
		return nil, fmt.Errorf("http answer spill: create temp file: %w", err)
	}
	path := f.Name()
	if os.Remove(path) == nil {
		path = ""
	}
	return &localAnswerSpill{f: f, path: path}, nil
}

func (s *localAnswerSpill) Write(p []byte) (int, error) {
	n, err := s.f.Write(p)
	s.size += int64(n)
	return n, err
}

func (s *localAnswerSpill) ReadAt(p []byte, off int64) (int, error) {
	return s.f.ReadAt(p, off)
}

func (s *localAnswerSpill) Size() int64 { return s.size }

func (s *localAnswerSpill) Close() error {
	var err error
	if s.f != nil {
		err = s.f.Close()
		s.f = nil
	}
	if s.path != "" {
		_ = os.Remove(s.path)
		s.path = ""
	}
	return err
}

// openAnswerSpill returns the caller's BodySpill from ctx (e.g. enterprise's
// encryptedBodySpill) when an opener is attached:
//   - (sp, nil) with sp != nil -> stream through sp;
//   - (nil, nil) -> spill intentionally disabled by caller; stay in memory with
//     no warning and NEVER write a plaintext temporary file;
//   - (nil, err) -> opener failed (e.g. FD quota or spill budget); log one
//     warning and fall back to in-memory compression (never plaintext on disk).
//
// When no opener is attached to ctx (plain OSS replay), it opens an unlinked
// local temp spill, falling back gracefully to in-memory compression with one
// warning if TMPDIR is unwritable or unavailable.
func (h *HTTP) openAnswerSpill(ctx context.Context) supervisor.BodySpill {
	if supervisor.HasBodySpillOpener(ctx) {
		sp, err := supervisor.OpenBodySpill(ctx)
		if err != nil {
			if h.Logger != nil {
				h.Logger.Warn("failed to open body spill for large compressed HTTP answer; falling back to in-memory compression", zap.Error(err))
			}
			return nil
		}
		return sp
	}
	sp, err := newLocalAnswerSpill()
	if err != nil {
		if h.Logger != nil {
			h.Logger.Warn("failed to open local temp spill for large compressed HTTP answer; falling back to in-memory compression", zap.Error(err))
		}
		return nil
	}
	return sp
}

// answerRewrite changes an answer's wire headers and body for one serve
// (buildAnswer), before its Content-Length, compression and digests are
// worked out over the body sent. header is the serve's own map.
type answerRewrite func(header http.Header, body string) (http.Header, string)

// encodeRecordedAnswer is stub's answer as recorded: the only encoder
// keptAnswers is given.
func (h *HTTP) encodeRecordedAnswer(stub *models.Mock) ([]byte, error) {
	return h.encodeAnswer(stub, nil, nil)
}

// reasonPhrase is the reason phrase resp's status line is served with: the one
// recorded (HTTPResp.StatusMessage, set when the upstream's was not the
// standard one, "402 Card Declined"), else the standard one for its code. A
// message written with its code in front ("402 Card Declined", as net/http's
// Response.Status spells it) is served without it; one that would break the
// status line (a CR or LF in it) is not served.
func reasonPhrase(resp *models.HTTPResp) string {
	if resp.StatusMessage == "" {
		return http.StatusText(resp.StatusCode) // as recorded almost always: no allocation
	}
	reason := strings.TrimPrefix(resp.StatusMessage, strconv.Itoa(resp.StatusCode)+" ")
	if reason == "" || strings.ContainsAny(reason, "\r\n") {
		return http.StatusText(resp.StatusCode)
	}
	return reason
}

// prepareAnswerFraming computes the Content-Length digits (into lengthBuf on
// the caller's stack) and optional chunked framing header for a held
// (FaultStoppedReading) response of wireLen bytes.
func prepareAnswerFraming(lengthBuf *[20]byte, header http.Header, protoMajor, protoMinor int, held *models.Fault, wireLen int64) (length []byte, chunkHead []byte) {
	length = strconv.AppendInt(lengthBuf[:0], wireLen, 10)
	if held != nil {
		header.Del("Content-Length")
		header.Del("Transfer-Encoding")
		noChunks := protoMajor < 1 || protoMajor == 1 && protoMinor < 1
		switch {
		case held.ContentLength > wireLen:
			length = strconv.AppendInt(lengthBuf[:0], held.ContentLength, 10)
			header.Set("Content-Length", string(length))
		case noChunks || held.ContentLength == 0 && !held.Chunked:
			// Framed by the close.
		default:
			header.Set("Transfer-Encoding", "chunked")
			if wireLen > 0 {
				chunkHead = strconv.AppendInt(make([]byte, 0, 18), wireLen, 16)
				chunkHead = append(chunkHead, "\r\n"...)
			}
		}
	}
	return length, chunkHead
}

// formatAnswerHead serializes the status line, deterministically sorted header
// lines, blank separator line, and optional held chunkHead into a buffer with
// extraCap bytes of spare capacity (so small responses can append body in place).
// nameBuf is caller-owned stack scratch to keep common <=32-header answers at
// zero extra allocations.
func formatAnswerHead(nameBuf *[32]string, protoMajor, protoMinor, statusCode int, status string, header http.Header, noBody bool, length, chunkHead []byte, extraCap int) []byte {
	size := len("HTTP/. \r\n ") + 3*20 + len(status) + len("\r\n") + len(chunkHead) + extraCap
	names := nameBuf[:0]
	for key, values := range header {
		names = append(names, key)
		if key == "Content-Length" && !noBody {
			size += len(key) + len(": \r\n") + len(length)
			continue
		}
		for _, value := range values {
			size += len(key) + len(": \r\n") + len(value)
		}
	}
	out := make([]byte, 0, size)
	out = append(out, "HTTP/"...)
	out = strconv.AppendInt(out, int64(protoMajor), 10)
	out = append(out, '.')
	out = strconv.AppendInt(out, int64(protoMinor), 10)
	out = append(out, ' ')
	out = strconv.AppendInt(out, int64(statusCode), 10)
	out = append(out, ' ')
	out = append(out, status...)
	out = append(out, "\r\n"...)
	slices.Sort(names)
	for _, key := range names {
		values := header[key]
		if key == "Content-Length" && !noBody {
			out = append(out, key...)
			out = append(out, ": "...)
			out = append(out, length...)
			out = append(out, "\r\n"...)
			continue
		}
		for _, value := range values {
			out = appendHeaderLine(out, key, value)
		}
	}
	out = append(out, "\r\n"...)
	if chunkHead != nil {
		out = append(out, chunkHead...)
	}
	return out
}

// encodeAnswer is a recorded answer's wire bytes: the status line, the header
// lines (a Content-Length recomputed over the body sent, unless the answer has
// no body by rule) and the body, compressed per its Content-Encoding, after
// rewrite, if any. stub's response is in its Spec (withResponse). The bytes are
// written into one buffer of their size: each header line was a fmt.Sprintf
// and a new string holding every line before it.
//
// The header lines are written with their names sorted, as net/http's
// Header.Write writes them, a name's lines in their recorded order: the same
// answer built twice is the same bytes. Built in the header map's order, an
// answer built again (its kept bytes gone with a collected entry, or a table
// with no room) could be other bytes than its serves before.
//
// held, when not nil, frames the answer without its end, for an answer the
// app stopped reading at record (a models.FaultStoppedReading, served by
// serveFault, which then holds the connection until the app closes it). Its
// recorded head is a whole answer's (buildHTTPMock), so a reader of the mock
// that drops the fault serves it whole; held, the head frames the body as the
// upstream did (held.ContentLength, held.Chunked) and the body goes without
// its end: under the upstream's Content-Length, which it does not reach; as
// one chunk with no last chunk after it; or, framed by the connection's
// close, as it is, the close never coming. A compressed body's stream is
// flushed, not ended. An app reads at replay the bytes it read at record and
// waits on the rest as it did. Two framings are not the upstream's: an
// answer older than HTTP/1.1, which has no chunks (HTTP/1.0, or a mock with
// no proto_major, served as HTTP/0.0), goes framed by the close; and a body
// keploy's compressor makes as long as the upstream's Content-Length or
// longer, which that length would end, goes chunked (by the close below
// HTTP/1.1).
func (h *HTTP) encodeAnswer(stub *models.Mock, rewrite answerRewrite, held *models.Fault) ([]byte, error) {
	resp := stub.Spec.HTTPResp
	protoMajor, protoMinor := 1, 1
	method := ""
	if stub.Spec.HTTPReq != nil {
		protoMajor, protoMinor = stub.Spec.HTTPReq.ProtoMajor, stub.Spec.HTTPReq.ProtoMinor
		method = string(stub.Spec.HTTPReq.Method)
	}
	header := pkg.ToWireHTTPHeader(resp.Header, resp.HeaderLineLengths)
	var bodyBytes, respBytes []byte
	if resp.BodyUndecoded {
		// Stored as exact raw wire bytes when decoding failed or was
		// unsupported: serve verbatim without rewriting or double-compressing.
		raw := []byte(resp.BodyRaw)
		if held != nil && held.BodyBytes >= 0 && held.BodyBytes < int64(len(raw)) {
			raw = raw[:held.BodyBytes]
		}
		bodyBytes = raw
		respBytes = raw
	} else {
		body := resp.Body
		if rewrite != nil {
			header, body = rewrite(header, body)
		}
		bodyBytes = readOnlyStringBytes(body)
		respBytes = bodyBytes
		if encoding, ok := header["Content-Encoding"]; ok && len(encoding) > 0 && isCompressibleEncoding(encoding[0]) {
			var compBuf bytes.Buffer
			if _, err := pkg.CompressTo(h.Logger, encoding[0], &compBuf, bodyBytes, held == nil); err != nil {
				return nil, err
			}
			respBytes = compBuf.Bytes()
		}
	}
	// The digests the recorded body matched as its server sent it, over the
	// bytes sent now (models.MetadataBodyDigestsKey): obfuscation, encryption
	// and a variable rewrite a body, and keploy's compressor is not the
	// server's. Those it did not match are sent as recorded.
	bodydigest.ApplyBytes(stub.Spec.Metadata[models.MetadataBodyDigestsKey], header, bodyBytes, respBytes)
	noBody := responseHasNoBody(method, resp.StatusCode)
	var lengthBuf [20]byte
	var nameBuf [32]string
	length, chunkHead := prepareAnswerFraming(&lengthBuf, header, protoMajor, protoMinor, held, int64(len(respBytes)))
	extra := len(respBytes)
	if chunkHead != nil {
		extra += len("\r\n")
	}
	out := formatAnswerHead(&nameBuf, protoMajor, protoMinor, resp.StatusCode, reasonPhrase(resp), header, noBody, length, chunkHead, extra)
	out = append(out, respBytes...)
	if chunkHead != nil {
		out = append(out, "\r\n"...)
	}
	return out, nil
}

func rawRespBodyLen(stub *models.Mock) int {
	if stub == nil || stub.Spec.HTTPResp == nil {
		return 0
	}
	if stub.Spec.HTTPResp.BodyUndecoded {
		return len(stub.Spec.HTTPResp.BodyRaw)
	}
	return len(stub.Spec.HTTPResp.Body)
}

func respIsCompressible(stub *models.Mock) bool {
	if stub == nil || stub.Spec.HTTPResp == nil || stub.Spec.HTTPResp.BodyUndecoded {
		return false
	}
	if v, ok := stub.Spec.HTTPResp.Header["Content-Encoding"]; ok {
		return isCompressibleEncoding(v)
	}
	return false
}

func respSpillsOnCompress(stub *models.Mock) bool {
	if !respIsCompressible(stub) {
		return false
	}
	return int64(len(stub.Spec.HTTPResp.Body)) >= answerCompressSpillThreshold
}

// writeMockResponse streams stub's recorded HTTP/1 response to w without
// copying large bodies into RAM, producing wire bytes identical to
// buildMockResponseBytes:
//   - responses under answerSingleWriteMax (64 KiB) keep a single w.Write
//     (and reuse keptAnswers for pooled mocks);
//   - compressed pooled mocks whose encoded wire size fits answerKeepMaxEntry
//     reuse keptAnswers so repeated serves do not re-compress on every call;
//   - uncompressed responses at or above 64 KiB write [head, body] via
//     net.Buffers (writev) directly from the stored body;
//   - compressed responses at or above answerCompressSpillThreshold (4 MiB)
//     stream through BodySpill + bodydigest.WireDigester to preserve exact
//     Content-Length and wire digests in O(1) RAM (when TMPDIR is disk-backed),
//     falling back cleanly to in-memory compression on any pre-write spill error.
func (h *HTTP) writeMockResponse(ctx context.Context, w io.Writer, stub *models.Mock) (int64, error) {
	n, _, err := h.writeAnswer(ctx, w, stub, nil, nil, nil)
	return n, err
}

func (h *HTTP) writeMockResponseBefore(ctx context.Context, w io.Writer, stub *models.Mock, beforeWrite func(statusCode int, answerBytes int64)) (int64, bool, error) {
	return h.writeAnswer(ctx, w, stub, nil, nil, beforeWrite)
}

// writeAnswer serializes and writes stub's answer to w. writeErr is true only
// when the error came from writing to w (e.g. client closed socket) and false
// for pre-write serialization, hydration, compression, or spill read failures.
func (h *HTTP) writeAnswer(ctx context.Context, w io.Writer, stub *models.Mock, rewrite answerRewrite, held *models.Fault, beforeWrite func(statusCode int, answerBytes int64)) (int64, bool, error) {
	if rewrite == nil && held == nil && keepsAnswer(stub) {
		if wire, ok := keptAnswers.lookup(stub); ok {
			if beforeWrite != nil {
				beforeWrite(stub.Spec.HTTPResp.StatusCode, int64(len(wire)))
			}
			n, err := w.Write(wire)
			return int64(n), err != nil, err
		}
		if !respSpillsOnCompress(stub) && (rawRespBodyLen(stub) < answerSingleWriteMax || respIsCompressible(stub)) {
			wire, err := keptAnswers.serve(stub, h.encodeRecordedAnswer)
			if err != nil {
				return 0, false, err
			}
			if beforeWrite != nil {
				beforeWrite(stub.Spec.HTTPResp.StatusCode, int64(len(wire)))
			}
			n, err := w.Write(wire)
			return int64(n), err != nil, err
		}
	}
	if rewrite == nil && held == nil && keepsSpilledAnswer(stub) {
		if wire, statusCode, ok := keptAnswers.lookupSpilled(stub); ok {
			if beforeWrite != nil {
				beforeWrite(statusCode, int64(len(wire)))
			}
			n, err := w.Write(wire)
			return int64(n), err != nil, err
		}
		wire, statusCode, err := keptAnswers.serveSpilled(stub, h.encodeSpilledRecordedAnswer)
		if err != nil {
			return 0, false, err
		}
		if beforeWrite != nil {
			beforeWrite(statusCode, int64(len(wire)))
		}
		n, err := w.Write(wire)
		return int64(n), err != nil, err
	}
	name := ""
	if stub != nil {
		name = stub.Name
	}
	stub, err := withResponse(stub)
	if err != nil {
		return 0, false, err
	}
	if stub == nil || stub.Spec.HTTPResp == nil {
		return 0, false, fmt.Errorf("http: mock %q has no response to serialize", name)
	}
	resp := stub.Spec.HTTPResp
	protoMajor, protoMinor := 1, 1
	method := ""
	if stub.Spec.HTTPReq != nil {
		protoMajor, protoMinor = stub.Spec.HTTPReq.ProtoMajor, stub.Spec.HTTPReq.ProtoMinor
		method = string(stub.Spec.HTTPReq.Method)
	}
	header := pkg.ToWireHTTPHeader(resp.Header, resp.HeaderLineLengths)
	note := stub.Spec.Metadata[models.MetadataBodyDigestsKey]
	noBody := responseHasNoBody(method, resp.StatusCode)
	status := reasonPhrase(resp)

	var bodyBytes []byte
	var enc string
	if resp.BodyUndecoded {
		raw := []byte(resp.BodyRaw)
		if held != nil && held.BodyBytes >= 0 && held.BodyBytes < int64(len(raw)) {
			raw = raw[:held.BodyBytes]
		}
		bodyBytes = raw
	} else {
		body := resp.Body
		if rewrite != nil {
			header, body = rewrite(header, body)
		}
		bodyBytes = readOnlyStringBytes(body)
		if encoding, ok := header["Content-Encoding"]; ok && len(encoding) > 0 && isCompressibleEncoding(encoding[0]) {
			enc = encoding[0]
		}
	}

	// Compressed path at or above spill threshold: stream through BodySpill
	// so exact Content-Length and wire digests are preserved with O(1) RAM.
	// Any pre-write spill error (opener error, ENOSPC/EDQUOT/EIO write error,
	// or short write) closes the spill, logs one warning, and falls through to
	// in-memory compression with a fresh header/digest pass since zero bytes
	// have gone out on w.
	if enc != "" && int64(len(bodyBytes)) >= answerCompressSpillThreshold {
		if spill := h.openAnswerSpill(ctx); spill != nil {
			sw := &spillErrWriter{w: spill}
			wd := bodydigest.NewWireDigester(note)
			var dst io.Writer = sw
			if wd != nil {
				dst = io.MultiWriter(sw, wd)
			}
			_, cerr := pkg.CompressTo(zap.NewNop(), enc, dst, bodyBytes, held == nil)
			if cerr != nil || sw.err != nil {
				_ = spill.Close()
				if sw.err != nil {
					if h.Logger != nil {
						h.Logger.Warn("failed to write compressed HTTP answer to spill; falling back to in-memory compression",
							zap.String("mock", name), zap.Error(sw.err))
					}
					// Fall through to in-memory compression below; header is
					// still untouched and wd is discarded.
				} else {
					return 0, false, cerr
				}
			} else {
				wireLen := spill.Size()
				bodydigest.ApplyStreamed(note, header, bodyBytes, int(wireLen), wd)
				var lengthBuf [20]byte
				var nameBuf [32]string
				length, chunkHead := prepareAnswerFraming(&lengthBuf, header, protoMajor, protoMinor, held, wireLen)
				head := formatAnswerHead(&nameBuf, protoMajor, protoMinor, resp.StatusCode, status, header, noBody, length, chunkHead, 0)
				var tail []byte
				if chunkHead != nil {
					tail = []byte("\r\n")
				}
				tailLen := int64(len(tail))

				// If a pooled compressed mock's encoded wire size fits
				// keptAnswers, observe/cache it so repeated serves skip
				// re-compression and spill I/O. If reading from spill fails
				// here, zero bytes have gone out on w so close spill, warn,
				// rebuild fresh headers, and fall back to in-memory compression.
				fallbackToMem := false
				if rewrite == nil && held == nil && keepsAnswer(stub) {
					if wire, cached, kerr := keptAnswers.observeStreamed(stub, head, spill, wireLen, tail); kerr != nil {
						_ = spill.Close()
						if h.Logger != nil {
							h.Logger.Warn("failed to read compressed HTTP answer from spill before write; falling back to in-memory compression",
								zap.String("mock", name), zap.Error(kerr))
						}
						header = pkg.ToWireHTTPHeader(resp.Header, resp.HeaderLineLengths)
						fallbackToMem = true
					} else if cached {
						_ = spill.Close()
						if beforeWrite != nil {
							beforeWrite(resp.StatusCode, int64(len(wire)))
						}
						n, werr := w.Write(wire)
						return int64(n), werr != nil, werr
					}
				}
				if !fallbackToMem {
					defer func() { _ = spill.Close() }()

					if beforeWrite != nil {
						beforeWrite(resp.StatusCode, int64(len(head))+wireLen+tailLen)
					}

					var total int64
					hn, werr := w.Write(head)
					total += int64(hn)
					if werr != nil {
						return total, true, werr
					}
					if wireLen > 0 {
						sr := newSpillReader(spill)
						bufPtr := answerCopyBufPool.Get().(*[]byte)
						cn, rerr := io.CopyBuffer(w, sr, *bufPtr)
						answerCopyBufPool.Put(bufPtr)
						total += cn
						if rerr != nil {
							if sr.err != nil {
								return total, false, fmt.Errorf("http: mock %q: read answer spill: %w", name, sr.err)
							}
							return total, true, rerr
						}
					}
					if len(tail) > 0 {
						tn, terr := w.Write(tail)
						total += int64(tn)
						if terr != nil {
							return total, true, terr
						}
					}
					return total, false, nil
				}
			}
		}
	}

	// Below spill threshold (compressed), spill disabled/unavailable, or uncompressed (any size):
	respBytes := bodyBytes
	if enc != "" {
		var compBuf bytes.Buffer
		if _, cerr := pkg.CompressTo(h.Logger, enc, &compBuf, bodyBytes, held == nil); cerr != nil {
			return 0, false, cerr
		}
		respBytes = compBuf.Bytes()
	}

	bodydigest.ApplyBytes(note, header, bodyBytes, respBytes)
	var lengthBuf [20]byte
	var nameBuf [32]string
	length, chunkHead := prepareAnswerFraming(&lengthBuf, header, protoMajor, protoMinor, held, int64(len(respBytes)))

	// Single write for small answers (< 64 KiB) to preserve 1-packet latency.
	tailLen := 0
	if chunkHead != nil {
		tailLen = len("\r\n")
	}
	if len(respBytes) < answerSingleWriteMax {
		out := formatAnswerHead(&nameBuf, protoMajor, protoMinor, resp.StatusCode, status, header, noBody, length, chunkHead, len(respBytes)+tailLen)
		out = append(out, respBytes...)
		if chunkHead != nil {
			out = append(out, "\r\n"...)
		}
		if beforeWrite != nil {
			beforeWrite(resp.StatusCode, int64(len(out)))
		}
		n, werr := w.Write(out)
		return int64(n), werr != nil, werr
	}

	// At or above 64 KiB: scatter-gather writev via net.Buffers (zero body copy).
	head := formatAnswerHead(&nameBuf, protoMajor, protoMinor, resp.StatusCode, status, header, noBody, length, chunkHead, 0)
	if beforeWrite != nil {
		beforeWrite(resp.StatusCode, int64(len(head)+len(respBytes)+tailLen))
	}
	bufs := net.Buffers{head, respBytes}
	if chunkHead != nil {
		bufs = append(bufs, []byte("\r\n"))
	}
	wn, werr := bufs.WriteTo(w)
	return wn, werr != nil, werr
}

func appendHeaderLine(out []byte, key, value string) []byte {
	out = append(out, key...)
	out = append(out, ": "...)
	out = append(out, value...)
	return append(out, "\r\n"...)
}

// keepsAnswer reports whether stub's answer bytes may be kept for its later
// serves (keptAnswers): stub is a pooled recording (Mock.Pooled), its response
// is in the mock itself, and nothing serves it rewritten. A response kept apart
// from the mock (Mock.HasSpilledResponse) is read back into a copy with a new
// response on every serve (withResponse), and the variable pass
// (renderAnswers) and the correlation pass (renderCorrelations) answer with a
// copy holding a new, rewritten response on every serve: none of them is
// pooled, and each is built per serve, as are a mock with variables and one
// with correlations.
func keepsAnswer(stub *models.Mock) bool {
	return stub != nil && stub.Pooled() && stub.Spec.HTTPResp != nil && !stub.HasSpilledResponse() &&
		!hasVariables(stub) && len(stub.Spec.Correlations) == 0
}

// spilledAnswerKeepMaxEntry caps the encoded wire size of a small parked
// (spilled-to-disk) answer eligible to be kept in keptAnswers from its second
// serve on, avoiding repeated disk reads and re-compression for small config
// or health responses while keeping large parked bodies out of RAM.
const spilledAnswerKeepMaxEntry = 256 << 10

// keepsSpilledAnswer reports whether stub originated from a small parked
// (spilled-to-disk) response that may keep its encoded wire bytes in
// keptAnswers from its second serve on. Rewritten, variable, or correlated
// mocks and answers larger than spilledAnswerKeepMaxEntry are never kept.
func keepsSpilledAnswer(stub *models.Mock) bool {
	if stub == nil || stub.SpilledResponseKey() == nil || hasVariables(stub) || len(stub.Spec.Learned()) > 0 || len(stub.Spec.Correlations) > 0 {
		return false
	}
	if sz, ok := models.RecordedResponseBytes(stub); ok && sz > spilledAnswerKeepMaxEntry {
		return false
	}
	return true
}

func (h *HTTP) encodeSpilledRecordedAnswer(stub *models.Mock) ([]byte, int, error) {
	loaded, err := withResponse(stub)
	if err != nil {
		return nil, 0, err
	}
	if loaded == nil || loaded.Spec.HTTPResp == nil {
		name := ""
		if stub != nil {
			name = stub.Name
		}
		return nil, 0, fmt.Errorf("http: mock %q has no response to serialize", name)
	}
	wire, err := h.encodeRecordedAnswer(loaded)
	if err != nil {
		return nil, 0, err
	}
	return wire, loaded.Spec.HTTPResp.StatusCode, nil
}

// answerKeepLimit is how many bytes of answers keptAnswers holds at most; an
// answer served again once it is full is built on every serve, as before.
const answerKeepLimit = 64 << 20

// keptAnswers holds the wire bytes of the recorded answers served more than
// once (an answer a reusable recording gives every test, a config mock, a
// health check), so a serve after the second writes the bytes built before.
var keptAnswers = newAnswerTable(answerKeepLimit)

// answerTable keeps a recorded answer's wire bytes, by the identity of its
// recorded response (Mock.Spec.HTTPResp for resident mocks, or
// Mock.SpilledResponseKey for small parked mocks <= 256 KiB). Pooled mocks are
// never changed: a copy that serves a different answer has a response of its
// own (renderAnswers, renderCorrelations), and the mock manager's copies of a
// pooled mock (a consumed mock's update, a staging's own copy) share their
// response / SpilledResp key with it. Entries are held via weak pointers and
// reclaimed automatically when the owning response or spilled key is collected,
// and keep bytes only once a second serve shows that the answer is served again.
type answerTable struct {
	entries        sync.Map // weak.Pointer[models.HTTPResp] -> *keptAnswer
	spilledEntries sync.Map // weak.Pointer[models.SpilledResp] -> *keptAnswer
	held           atomic.Int64
	limit          int64
	maxEntry       int64
	spilledMax     int64
	// builds counts the answers encoded through the table (rows, diagnostics).
	builds atomic.Int64
}

// keptAnswer is one recorded answer's entry: what of its mock outside the
// response the bytes were built from, the response status code, and the bytes,
// once kept.
type keptAnswer struct {
	from       answerInputs
	statusCode atomic.Int32
	wire       atomic.Pointer[[]byte]
}

// answerInputs is what of a mock outside its response its answer bytes read.
type answerInputs struct {
	major, minor int
	method       string
	digests      string
}

func inputsOf(stub *models.Mock) answerInputs {
	in := answerInputs{major: 1, minor: 1, digests: stub.Spec.Metadata[models.MetadataBodyDigestsKey]}
	if r := stub.Spec.HTTPReq; r != nil {
		in.major, in.minor, in.method = r.ProtoMajor, r.ProtoMinor, string(r.Method)
	}
	return in
}

func newAnswerTable(limit int64) *answerTable {
	return &answerTable{limit: limit, maxEntry: answerKeepMaxEntry, spilledMax: spilledAnswerKeepMaxEntry}
}

func (t *answerTable) lookupSpilled(stub *models.Mock) ([]byte, int, bool) {
	spilledKey := stub.SpilledResponseKey()
	if spilledKey == nil {
		return nil, 0, false
	}
	v, seen := t.spilledEntries.Load(weak.Make(spilledKey))
	if !seen {
		return nil, 0, false
	}
	k := v.(*keptAnswer)
	if k.from != inputsOf(stub) {
		return nil, 0, false
	}
	if w := k.wire.Load(); w != nil {
		return *w, int(k.statusCode.Load()), true
	}
	return nil, 0, false
}

func (t *answerTable) serveSpilled(stub *models.Mock, encode func(*models.Mock) ([]byte, int, error)) ([]byte, int, error) {
	spilledKey := stub.SpilledResponseKey()
	if spilledKey == nil {
		return encode(stub)
	}
	key := weak.Make(spilledKey)
	in := inputsOf(stub)
	v, seen := t.spilledEntries.Load(key)
	if seen {
		k := v.(*keptAnswer)
		if k.from == in {
			if w := k.wire.Load(); w != nil {
				return *w, int(k.statusCode.Load()), nil
			}
		}
	}
	t.builds.Add(1)
	wire, statusCode, err := encode(stub)
	if err != nil {
		return nil, 0, err
	}
	n := int64(len(wire))
	if t.spilledMax > 0 && n > t.spilledMax {
		return wire, statusCode, nil
	}
	if !seen {
		if _, loaded := t.spilledEntries.LoadOrStore(key, &keptAnswer{from: in}); !loaded {
			runtime.AddCleanup(spilledKey, t.forgetSpilled, key)
		}
		return wire, statusCode, nil
	}
	k := v.(*keptAnswer)
	if k.from != in {
		return wire, statusCode, nil
	}
	if t.held.Add(n) > t.limit {
		t.held.Add(-n)
		return wire, statusCode, nil
	}
	k.statusCode.Store(int32(statusCode))
	if !k.wire.CompareAndSwap(nil, &wire) {
		t.held.Add(-n)
	}
	runtime.KeepAlive(spilledKey)
	return wire, statusCode, nil
}

func (t *answerTable) forgetSpilled(key weak.Pointer[models.SpilledResp]) {
	v, ok := t.spilledEntries.LoadAndDelete(key)
	if !ok {
		return
	}
	if w := v.(*keptAnswer).wire.Load(); w != nil {
		t.held.Add(-int64(len(*w)))
	}
}

// lookup returns previously kept wire bytes for stub if present and matching
// its non-response inputs. Zero allocation on hit or miss.
func (t *answerTable) lookup(stub *models.Mock) ([]byte, bool) {
	resp := stub.Spec.HTTPResp
	v, seen := t.entries.Load(weak.Make(resp))
	if !seen {
		return nil, false
	}
	k := v.(*keptAnswer)
	if k.from != inputsOf(stub) {
		return nil, false
	}
	if w := k.wire.Load(); w != nil {
		return *w, true
	}
	return nil, false
}

// observeStreamed tracks a pooled answer compressed through BodySpill when its
// encoded wire length fits maxEntry. On the first serve it only records that
// stub was seen (zero copy); on the second serve it reads the small encoded
// body from spill into a single kept wire slice so later serves hit lookup().
func (t *answerTable) observeStreamed(stub *models.Mock, head []byte, spill supervisor.BodySpill, wireLen int64, tail []byte) ([]byte, bool, error) {
	totalLen := int64(len(head)) + wireLen + int64(len(tail))
	if t.maxEntry > 0 && totalLen > t.maxEntry {
		return nil, false, nil
	}
	resp := stub.Spec.HTTPResp
	key := weak.Make(resp)
	in := inputsOf(stub)
	v, seen := t.entries.Load(key)
	if !seen {
		if _, loaded := t.entries.LoadOrStore(key, &keptAnswer{from: in}); !loaded {
			runtime.AddCleanup(resp, t.forget, key)
		}
		return nil, false, nil
	}
	k := v.(*keptAnswer)
	if k.from != in {
		return nil, false, nil
	}
	if w := k.wire.Load(); w != nil {
		return *w, true, nil
	}
	wire := make([]byte, totalLen)
	off := copy(wire, head)
	if wireLen > 0 {
		sr := newSpillReader(spill)
		if _, err := io.ReadFull(sr, wire[off:off+int(wireLen)]); err != nil {
			if sr.err != nil {
				return nil, false, sr.err
			}
			return nil, false, err
		}
		off += int(wireLen)
	}
	copy(wire[off:], tail)
	if t.held.Add(totalLen) > t.limit {
		t.held.Add(-totalLen)
		return wire, true, nil
	}
	if !k.wire.CompareAndSwap(nil, &wire) {
		t.held.Add(-totalLen)
	}
	return wire, true, nil
}

// serve returns stub's answer bytes: the ones kept for its response, else
// encode's, kept once the answer is served a second time and the table has
// room. The bytes are shared by every later serve and are never written to.
// stub must keep its answer (keepsAnswer).
func (t *answerTable) serve(stub *models.Mock, encode func(*models.Mock) ([]byte, error)) ([]byte, error) {
	resp := stub.Spec.HTTPResp
	key := weak.Make(resp)
	in := inputsOf(stub)
	v, seen := t.entries.Load(key)
	if seen {
		k := v.(*keptAnswer)
		if k.from == in {
			if w := k.wire.Load(); w != nil {
				return *w, nil
			}
		}
	}
	t.builds.Add(1)
	wire, err := encode(stub)
	if err != nil {
		return nil, err
	}
	n := int64(len(wire))
	if t.maxEntry > 0 && n > t.maxEntry {
		return wire, nil
	}
	if !seen {
		if _, loaded := t.entries.LoadOrStore(key, &keptAnswer{from: in}); !loaded {
			runtime.AddCleanup(resp, t.forget, key)
		}
		return wire, nil
	}
	k := v.(*keptAnswer)
	if k.from != in {
		// The response is served from a mock that reads it otherwise (a
		// different request line or digest note): built for this serve only.
		return wire, nil
	}
	if t.held.Add(n) > t.limit {
		t.held.Add(-n)
		return wire, nil
	}
	if !k.wire.CompareAndSwap(nil, &wire) {
		t.held.Add(-n)
	}
	return wire, nil
}

// forget drops a collected response's entry.
func (t *answerTable) forget(key weak.Pointer[models.HTTPResp]) {
	v, ok := t.entries.LoadAndDelete(key)
	if !ok {
		return
	}
	if w := v.(*keptAnswer).wire.Load(); w != nil {
		t.held.Add(-int64(len(*w)))
	}
}
