// Package util provides utility functions for the proxy package.
package util

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getsentry/sentry-go"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/models"
	"golang.org/x/net/http2"
	"golang.org/x/sync/errgroup"

	"go.keploy.io/server/v3/utils"

	"go.uber.org/zap"

	// "math/rand"
	"net"
	"strconv"
	"strings"
)

var Emoji = "\U0001F430" + " Keploy:"

// NextStepDialDestination is the shared remediation hint attached
// to every "failed to dial the conn to destination server" error.
//
// It is attached regardless of WHY the dial failed — a timeout, ENETUNREACH,
// EACCES and a cancelled context all get it — so it must not assert a cause.
// The previous wording sent readers to --delay and readiness probes, which
// cost a real investigation when the actual cause was an IPv4-only dependency
// behind a dual-stack name: that looks exactly like a dependency that has not
// started yet. So name the address family as a possibility, conditionally, and
// leave the timing advice as the other possibility rather than the answer.
// The counterpart retry is SUPPRESSED for a Fabricated target, so the wording
// must not promise a retry: a caller that dials a fabricated address never gets
// one.
// Kept as a const so all sites update together.
const NextStepDialDestination = "check which address FAMILY the dependency binds — a container published port is IPv4-only by default, and a loopback destination may be retried on the other family (not when the capture layer had to fabricate the address), so check both — and confirm the dependency is up before traffic starts (sequence its start, raise --delay, or add a readiness probe)"

// ErrRecordingPausedDueToMemoryPressure tells record-mode parsers to stop
// decoding and fall back to transparent passthrough while the agent is under
// memory pressure.
var ErrRecordingPausedDueToMemoryPressure = errors.New("recording paused due to memory pressure")

var isRecordingPaused = memoryguard.IsRecordingPaused

// idCounter is used to generate random ID for each request
var idCounter int64 = -1

func GetNextID() int64 {
	return atomic.AddInt64(&idCounter, 1)
}

// Conn is helpful for multiple reads from the same connection
type Conn struct {
	net.Conn
	Reader io.Reader
	Logger *zap.Logger
	mu     sync.Mutex
}

// ErrCannotHalfClose is what a half-close of a conn that has no way to
// end only what it sends reports: nothing was sent, and its peer was
// told nothing. It is errors.ErrUnsupported.
var ErrCannotHalfClose = fmt.Errorf("the connection cannot half-close: %w", errors.ErrUnsupported)

// CloseWriteIfPossible forwards a FIN on c when the conn supports
// half-close, and does nothing when it does not, but says so: it
// returns ErrCannotHalfClose. Doing nothing is the right fallback for a
// caller that only passes the signal on (losing a half-close costs a
// protocol signal, whereas closing the connection to compensate would
// cost the connection), and it ignores the error. A caller that keeps
// the other direction open for the peer's answer to the FIN must know
// the peer got one: a wrapper that answered nil for a FIN it never sent
// held a pass-through open for an end its peer never knew to send.
//
// It lives here because this package defines the wrappers that sit
// between the proxy and every real socket, and is the only one able to
// see through them. A conn with a CloseWrite of its own is asked, and
// each wrapper's CloseWrite returns what this returns for the conn it
// wraps. A conn with none is looked through to the conn it wraps (its
// NetConn, the convention *tls.Conn set, or its Unwrap), so a wrapper
// that only filters what is read, such as the HTTP/2 preface's
// ackFilter, does not hide a leaf that can half-close. So the answer is
// the leaf's, however they nest: ErrCannotHalfClose only when no conn
// down the chain has a CloseWrite, or the chain is deeper than
// maxHalfCloseDepth (a wrapper that returns itself must not hang this).
func CloseWriteIfPossible(c net.Conn) error {
	if c == nil {
		return nil
	}
	type closeWriter interface{ CloseWrite() error }
	for i := 0; i < maxHalfCloseDepth && c != nil; i++ {
		if cw, ok := c.(closeWriter); ok {
			return cw.CloseWrite()
		}
		switch u := c.(type) {
		case interface{ NetConn() net.Conn }:
			c = u.NetConn()
		case interface{ Unwrap() net.Conn }:
			c = u.Unwrap()
		default:
			return ErrCannotHalfClose
		}
	}
	return ErrCannotHalfClose
}

// maxHalfCloseDepth bounds CloseWriteIfPossible's walk down a conn's
// wrappers. The proxy nests a handful at most.
const maxHalfCloseDepth = 16

// CloseWrite forwards a half-close to the conn underneath.
//
// Conn embeds net.Conn as an INTERFACE, so Go promotes only net.Conn's
// method set and CloseWrite is not in it. This type is what
// handleConnection hands to the V2 relay as the client-side conn, so
// without this method the relay's half-close support is silently dead
// in the client direction — the relay's own tests, which drive raw TCP
// sockets, cannot see that.
//
// Same delegation as SafeConn.CloseWrite, for the same reason. Half-close
// is protocol content, not termination: an EOF-delimited peer only
// learns the request ended when the FIN arrives.
func (c *Conn) CloseWrite() error {
	return CloseWriteIfPossible(c.Conn)
}

// NetConn is the conn c reads and writes through, the convention *tls.Conn
// set for what looks beneath a wrapper: the relay finds the connection's
// connseq.Upstream under it (a probe's replay of what it read, a CONNECT
// tunnel's buffer).
func (c *Conn) NetConn() net.Conn { return c.Conn }

func (c *Conn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(p) == 0 && c.Logger != nil {
		c.Logger.Debug("the length is 0 for the reading from customConn")
	}
	if c.Reader != nil {
		return c.Reader.Read(p)
	}
	if c.Conn != nil {
		return c.Conn.Read(p)
	}
	return 0, net.ErrClosed
}

type Peer string

// Peer constants
const (
	Client      Peer = "client"
	Destination Peer = "destination"
)

// DefaultMaxHTTPHeaderBytes is the default cap on an HTTP/1 header section
// (1 MiB, matching Go's net/http.DefaultMaxHeaderBytes). Overridable via
// KEPLOY_HTTP_MAX_HEADER_BYTES.
const DefaultMaxHTTPHeaderBytes = 1 << 20

// ErrHTTPHeaderTooLarge is returned when an HTTP/1 header section exceeds
// MaxHTTPHeaderBytes().
var ErrHTTPHeaderTooLarge = errors.New("HTTP header section exceeds limit")

// MaxHTTPHeaderBytes returns the configured maximum HTTP/1 header section size
// in bytes from KEPLOY_HTTP_MAX_HEADER_BYTES, falling back to
// DefaultMaxHTTPHeaderBytes when unset, non-positive, or unparseable.
func MaxHTTPHeaderBytes() int {
	raw := strings.TrimSpace(os.Getenv("KEPLOY_HTTP_MAX_HEADER_BYTES"))
	if raw == "" {
		return DefaultMaxHTTPHeaderBytes
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return DefaultMaxHTTPHeaderBytes
	}
	return v
}

func HasCompleteHTTPHeaders(buf []byte) bool {

	// Check for the presence of the end of headers sequence "\r\n\r\n"
	endOfHeaders := []byte("\r\n\r\n")
	if len(buf) < len(endOfHeaders) {
		return false
	}

	// Check if the buffer contains the end of headers sequence
	return bytes.Contains(buf, endOfHeaders)
}

// findHeaderEndFrom searches buf starting at scanFrom (backing up by at most
// 3 bytes to catch "\r\n\r\n" split across chunks) and returns the offset
// immediately past "\r\n\r\n", or -1 if not yet present.
func findHeaderEndFrom(buf []byte, scanFrom int) int {
	if len(buf) < 4 {
		return -1
	}
	start := scanFrom - 3
	if start < 0 {
		start = 0
	}
	idx := bytes.Index(buf[start:], []byte("\r\n\r\n"))
	if idx < 0 {
		return -1
	}
	return start + idx + 4
}

// Pre-computed byte slices for IsHTTPReq to avoid per-call allocations.
var (
	httpGET           = []byte("GET ")
	httpPOST          = []byte("POST ")
	httpPUT           = []byte("PUT ")
	httpPATCH         = []byte("PATCH ")
	httpDELETE        = []byte("DELETE ")
	httpOPTIONS       = []byte("OPTIONS ")
	httpHEAD          = []byte("HEAD ")
	httpCONNECT       = []byte("CONNECT ")
	httpVersionMarker = []byte(" HTTP/")
)

// IsHTTPReq checks if buf looks like an HTTP request by verifying
// a method prefix and " HTTP/" version marker in the first line.
// It does NOT match HTTP responses (use bytes.HasPrefix for "HTTP/").
func IsHTTPReq(buf []byte) bool {
	isRequest := bytes.HasPrefix(buf, httpGET) ||
		bytes.HasPrefix(buf, httpPOST) ||
		bytes.HasPrefix(buf, httpPUT) ||
		bytes.HasPrefix(buf, httpPATCH) ||
		bytes.HasPrefix(buf, httpDELETE) ||
		bytes.HasPrefix(buf, httpOPTIONS) ||
		bytes.HasPrefix(buf, httpHEAD) ||
		bytes.HasPrefix(buf, httpCONNECT)

	if !isRequest {
		return false
	}
	{
		// Cap the search range first to avoid scanning large non-HTTP payloads.
		maxScan := 8192 + len(httpVersionMarker)
		scanBuf := buf
		if len(scanBuf) > maxScan {
			scanBuf = scanBuf[:maxScan]
		}
		end := bytes.IndexByte(scanBuf, '\n')
		if end == -1 {
			end = len(scanBuf)
		}
		if !bytes.Contains(scanBuf[:end], httpVersionMarker) {
			return false
		}
	}
	return true
}

// IsHTTP2Preface checks if the buffer starts with the HTTP/2 client connection preface.
func IsHTTP2Preface(buf []byte) bool {
	return len(buf) >= len(http2.ClientPreface) && bytes.HasPrefix(buf, []byte(http2.ClientPreface))
}

// HasHTTP2HeadersFrame checks whether the buffer (after the HTTP/2 client preface)
// contains at least one HEADERS frame. This is needed so that protocol matchers
// (e.g. gRPC vs plain h2c) can inspect content-type to make an informed decision.
func HasHTTP2HeadersFrame(buf []byte) bool {
	if len(buf) <= len(http2.ClientPreface) {
		return false
	}
	framer := http2.NewFramer(nil, bytes.NewReader(buf[len(http2.ClientPreface):]))
	for {
		f, err := framer.ReadFrame()
		if err != nil {
			return false
		}
		if _, ok := f.(*http2.HeadersFrame); ok {
			return true
		}
	}
}

// DirectChunkReader is implemented by capture-layer net.Conns whose
// wire bytes already arrive pre-framed on an internal channel (e.g. an
// eBPF ringbuf feeder). When a conn passed to ReadBuffConn satisfies
// this interface, the ReadBytes+goroutine hop is bypassed — chunks
// forward from DirectChunks() into bufferChannel (with a defensive
// copy so reusable backing arrays in the producer are safe).
//
// HasPending reports whether Read() carry-over bytes exist (typically
// a Prepend'd handshake peek). The fast path drains those via a loop
// of Read calls before switching to the chunk channel so the parser
// sees bytes in original order.
//
// Slice-ownership contract: implementations MAY recycle the backing
// array of a []byte they push onto DirectChunks() as soon as the
// next chunk is produced. ReadBuffConn therefore copies each chunk
// before handing it to the parser side. New implementations do not
// need to pre-allocate fresh slices per chunk; they can reuse a
// scratch buffer.
//
// Real net.Conns (TCP/TLS/ingress) do not implement this
// interface and continue through the ReadBytes loop unchanged.
type DirectChunkReader interface {
	DirectChunks() <-chan []byte
	HasPending() bool
}

// ReadBuffConn is used to read the buffer from the connection.
// When stopOnRecordingPause is true, it exits as soon as the shared
// self-aware memory guard pauses recording, allowing record-mode parsers to
// fall back to passthrough without reading more data for decoding.
// errChannel should be buffered to hold one terminal error per reader goroutine.
//
// Every hand-off, of a read and of the error that ends the reader, waits for
// its taker only while ctx lasts: a relay that stops taking (it ended on the
// other side's close, or on its own write's error) cancels ctx, and the reader
// holding a read then returns instead of waiting for a taker forever. One that
// did wait kept its caller, which waits for its readers, from ever returning.
func ReadBuffConn(ctx context.Context, logger *zap.Logger, conn net.Conn, bufferChannel chan []byte, errChannel chan error, stopOnRecordingPause bool) {
	if dcr, ok := conn.(DirectChunkReader); ok {
		// Drain ALL pending carry-over in a loop before switching to
		// the chunk channel. A single 64 KiB Read would lose in-order
		// delivery if the parser has prepended more than one buffer
		// (e.g., peek + rewind + a protocol upgrade's extra prefix).
		// Exit when HasPending is false or Read returns (0, err).
		drain := make([]byte, 64*1024)
		for dcr.HasPending() {
			n, err := conn.Read(drain)
			if n > 0 {
				out := make([]byte, n)
				copy(out, drain[:n])
				select {
				case bufferChannel <- out:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					utils.LogError(logger, err, "direct-chunk carry-over drain failed; the Prepend/peek buffer on the SimulatedConn could not be read. Restart the agent and re-run the session; if it recurs, enable --debug and capture the parser that last called Prepend to see which carry-over was lost")
				}
				select {
				case errChannel <- err:
				default:
				}
				return
			}
			if n == 0 {
				// Should not happen while HasPending is true, but
				// break defensively to avoid a busy loop on drivers
				// that mis-report readiness.
				break
			}
		}
		src := dcr.DirectChunks()
		for {
			if stopOnRecordingPause && isRecordingPaused() {
				select {
				case errChannel <- ErrRecordingPausedDueToMemoryPressure:
				default:
				}
				return
			}
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-src:
				if !ok {
					select {
					case errChannel <- io.EOF:
					default:
					}
					return
				}
				// Defensive copy. The DirectChunkReader interface
				// does not mandate chunk-slice ownership semantics,
				// and some implementations (ring-buffer backed
				// carry-over readers, reusable scratch buffers) may
				// recycle the backing array as soon as the next
				// chunk is produced. The normal ReadBytes path above
				// allocates a fresh buffer per read; mirror that so
				// downstream parsers cannot observe bytes mutating
				// under them.
				out := make([]byte, len(chunk))
				copy(out, chunk)
				select {
				case bufferChannel <- out:
				case <-ctx.Done():
					return
				}
			}
		}
	}
	//TODO: where to close the errChannel
	for {
		select {
		case <-ctx.Done():
			// errChannel <- ctx.Err()
			return
		default:
			if stopOnRecordingPause && isRecordingPaused() {
				select {
				case errChannel <- ErrRecordingPausedDueToMemoryPressure:
				default:
				}
				return
			}

			if conn == nil {
				logger.Debug("the conn is nil")
			}
			// A relay's side can wait for hours: a small read (WaitReadSize).
			buffer, err := ReadBytesWaiting(ctx, logger, conn)
			if err != nil {
				if ctx.Err() != nil { // to avoid sending buffer to closed channel if the context is cancelled
					return
				}
				if err != io.EOF {
					utils.LogError(logger, err, "failed to read the packet message in proxy")
					// Its size, never its bytes: they are the application's
					// traffic, of any protocol, credentials included.
					logger.Debug("Failed to read buffer", zap.Int("bytes", len(buffer)))
				}
				// The bytes that came with the error are the peer's last
				// ones (a TLS peer's last record read together with its
				// close_notify comes back with io.EOF): handed on before
				// the error, or a relay ends without them.
				if len(buffer) > 0 {
					select {
					case bufferChannel <- buffer:
					case <-ctx.Done():
						return
					}
				}
				select {
				case errChannel <- err:
				case <-ctx.Done():
				}
				return
			}
			if ctx.Err() != nil { // to avoid sending buffer to closed channel if the context is cancelled
				return
			}

			select {
			case bufferChannel <- buffer:
			case <-ctx.Done():
				return
			}
		}
	}
}

func ReadHTTPHeadersUntilEnd(ctx context.Context, logger *zap.Logger, conn net.Conn) ([]byte, error) {
	return ReadHTTPHeadersUntilEndWithPrefix(ctx, logger, conn, nil)
}

// ReadHTTPHeadersUntilEndWithPrefix reads from conn onto prefix until the
// HTTP/1 header terminator ("\r\n\r\n") is seen, scanning strictly in O(N)
// time and capping the header section at MaxHTTPHeaderBytes().
//
// When the header section exceeds MaxHTTPHeaderBytes(), it returns the bytes
// buffered so far alongside an error wrapping ErrHTTPHeaderTooLarge so record
// callers can still forward the live connection unchanged without losing bytes.
func ReadHTTPHeadersUntilEndWithPrefix(ctx context.Context, logger *zap.Logger, conn net.Conn, prefix []byte) ([]byte, error) {
	readErr := errors.New("failed to read HTTP headers")
	limit := MaxHTTPHeaderBytes()

	checkHeader := func(buf []byte, scanFrom int) (done bool, err error) {
		if end := findHeaderEndFrom(buf, scanFrom); end >= 0 {
			if end > limit {
				return false, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", ErrHTTPHeaderTooLarge, limit)
			}
			return true, nil
		}
		if len(buf) > limit {
			return false, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", ErrHTTPHeaderTooLarge, limit)
		}
		return false, nil
	}

	var buffer []byte
	scanFrom := 0
	if len(prefix) > 0 {
		done, herr := checkHeader(prefix, 0)
		if herr != nil {
			return prefix, herr
		}
		if done {
			logger.Debug("received complete HTTP headers in initial buffer", zap.Int("size", len(prefix)))
			return prefix, nil
		}
		buffer = append(buffer, prefix...)
		scanFrom = len(buffer)
	} else {
		// Read the initial incoming data (headers)
		initialBuf, err := ReadBytes(ctx, logger, conn)

		// Early return if we receive EOF with no data
		if errors.Is(err, io.EOF) && len(initialBuf) == 0 {
			logger.Debug("received EOF, closing conn", zap.Error(err))
			return nil, io.EOF
		}

		// Handle errors other than EOF
		if err != nil && !errors.Is(err, io.EOF) {
			utils.LogError(logger, err, "failed to read HTTP headers")
			// Wrap, do not replace: utils.LogError swallows context.Canceled so the
			// agent does not shout about connections it tore down itself, and that
			// guard only works while the cancellation is still visible. Returning a
			// bare readErr here erased it, so the next LogError up the stack
			// reported a routine shutdown at ERROR — which the node lanes fail a
			// recording on, turning a clean stop into a red run.
			return nil, fmt.Errorf("%w: %w", readErr, err)
		}

		done, herr := checkHeader(initialBuf, 0)
		if herr != nil {
			return initialBuf, herr
		}
		if done {
			// Its size, never the headers: they carry the request's credentials
			// (Authorization, Cookie, API keys).
			logger.Debug("received complete HTTP headers in initial buffer", zap.Int("size", len(initialBuf)))
			return initialBuf, nil
		}

		// Peer closed right after sending partial headers on the first read.
		if errors.Is(err, io.EOF) {
			logger.Debug("received EOF before complete HTTP headers", zap.Int("size", len(initialBuf)), zap.Error(err))
			return initialBuf, io.EOF
		}

		buffer = append(buffer, initialBuf...)
		scanFrom = len(buffer)
	}

	for {
		select {
		case <-ctx.Done():
			return buffer, ctx.Err()
		default:
			// Check if the connection is nil
			if conn == nil {
				logger.Debug("the conn is nil")
				return nil, readErr
			}
			// Read more data until we find the header end sequence
			part, err := ReadBytes(ctx, logger, conn)
			if len(part) > 0 {
				buffer = append(buffer, part...)

				// Incrementally scan only the newly appended bytes (plus 3-byte overlap),
				// even when the peer half-closed/closed immediately after the final header bytes.
				done, herr := checkHeader(buffer, scanFrom)
				if herr != nil {
					return buffer, herr
				}
				if done {
					logger.Debug("received complete HTTP headers", zap.Int("size", len(buffer)))
					return buffer, nil
				}
				scanFrom = len(buffer)
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					logger.Debug("received EOF before complete HTTP headers", zap.Int("size", len(buffer)), zap.Error(err))
					return buffer, io.EOF
				}
				utils.LogError(logger, err, "error while reading HTTP headers")
				// Wrap, not replace — see the note on the first read above.
				return nil, fmt.Errorf("%w: %w", readErr, err)
			}
		}
	}
}

func ReadInitialBuf(ctx context.Context, logger *zap.Logger, conn net.Conn) ([]byte, error) {
	readErr := errors.New("failed to read the initial request buffer")

	initialBuf, err := ReadBytes(ctx, logger, conn)

	if err == io.EOF && len(initialBuf) == 0 {
		logger.Debug("received EOF, closing conn", zap.Error(err))
		return nil, io.EOF
	}

	if err != nil && err != io.EOF {
		utils.LogError(logger, err, "failed to read the request message in proxy")
		// Wrap, do not replace: utils.LogError swallows context.Canceled so the
		// agent does not shout about connections it tore down itself, and that
		// guard only works while the cancellation is still visible. Returning a
		// bare readErr here erased it, so the next LogError up the stack
		// reported a routine shutdown at ERROR — which the node lanes fail a
		// recording on, turning a clean stop into a red run.
		return nil, fmt.Errorf("%w: %w", readErr, err)
	}

	return initialBuf, nil
}

// ReadBytes returns the bytes of the reader's next Read that returns any: what
// has arrived, up to ReadChunkSize, sized to what was read. It never waits for
// more than that one Read: a caller that needs a whole message (a header, a
// declared length) reads again until it has it.
//
// It used to read 1 KiB at a time into a growing buffer and return only on a
// short read, which held bytes from their taker in two ways: a message whose
// length is a multiple of 1 KiB waited for the peer's next bytes, which a peer
// waiting for its answer never sends (a pass-through stalled on it), and a peer
// that streams faster than 1 KiB reads grew the buffer without bound (one relay
// held 69 MB). Each Read is now handed on as it comes, so neither can happen.
//
// An io.EOF is believed at the Read that returns it, with the bytes that Read
// gave or with none. Every reader handed to ReadBytes, ReadBytesWaiting,
// ReadInitialBuf and ReadHTTPHeadersUntilEnd returns io.EOF only at its end: a
// TCP connection (its EOF is the peer's FIN, and every later read returns it
// again), TLS over one (its EOF error is kept), the prefix, multi and SafeConn
// readers in front of one, a capture's fakeconn stream (its EOF is its
// producer closing the channel), and enterprise's proxyless SimulatedConn (its
// EOF is its Close or a capture hole, and a closed conn refuses every later
// push). An empty EOF used to be read again three times, 50 ms apart, in case
// bytes followed it. None can, so that only delayed every close on an empty
// read by 150 ms, and under a read deadline shorter than 50 ms the retry came
// back as the deadline's timeout and hid the close.
//
// It reads on the calling goroutine, as ReadRequiredBytes does. It used to start
// a goroutine per Read and wait for it over a channel, which could not return
// any earlier on a cancelled context (its deferred errgroup Wait still waited
// for the Read), and a Read that panicked was recovered on that goroutine and
// never answered, so the caller waited forever. ctx is checked before the
// Read, and a Read that returns after ctx ended is not taken; a panic in Read
// ends the read with an error.
func ReadBytes(ctx context.Context, logger *zap.Logger, reader io.Reader) ([]byte, error) {
	return readBytes(ctx, logger, reader, &readScratch)
}

// ReadBytesWaiting is ReadBytes for a read that may wait long for the
// connection's next bytes: a pass-through's reader (ReadBuffConn), an HTTP
// keep-alive connection's wait for its next request. It reads at most
// WaitReadSize, so a connection that waits holds that much while it waits,
// not ReadChunkSize.
func ReadBytesWaiting(ctx context.Context, logger *zap.Logger, reader io.Reader) ([]byte, error) {
	return readBytes(ctx, logger, reader, &waitScratch)
}

// ReadChunkSize is the most one ReadBytes returns. It is
// the size the relay that records a connection reads with
// (relay.DefaultForwardBuf), so a replay reads a request in the pieces its
// recording read: the generic parser's similarity compares a request with a
// recording piece by piece (its exact match compares the bytes wherever the
// pieces end).
const ReadChunkSize = 32 << 10

// WaitReadSize is the most one ReadBytesWaiting returns, and the most a relay
// reader (ReadBuffConn) holds of a connection's bytes while it waits for its
// taker: the size the old ReadBytes loop read with. A read holds its buffer
// for as long as it waits, and a pass-through or a keep-alive connection can
// wait for hours, so these reads take 1 KiB, not ReadChunkSize: 10k idle
// pass-throughs (two readers each) held about 600 MiB more at 32 KiB.
const WaitReadSize = 1 << 10

// readScratch and waitScratch hold the buffers ReadBytes and ReadBytesWaiting
// read into. What they return is copied out, sized to the read, so a scratch
// buffer is never held past the call.
var (
	readScratch = sync.Pool{New: func() any { b := make([]byte, ReadChunkSize); return &b }}
	waitScratch = sync.Pool{New: func() any { b := make([]byte, WaitReadSize); return &b }}
)

// readBytes is ReadBytes reading one Read into scratchPool's buffers. What the
// Read gave is returned with its error: an EOF after data is returned with the
// data (short-data-then-EOF, a peer's close on a message boundary), and a Read
// that gave nothing returns nil with its error, or with none, as an empty Read
// always was (appending no bytes to a nil slice gives nil).
func readBytes(ctx context.Context, logger *zap.Logger, reader io.Reader, scratchPool *sync.Pool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scratch := scratchPool.Get().(*[]byte)
	defer scratchPool.Put(scratch)
	n, err := readContained(logger, reader, *scratch)
	if ctx.Err() != nil {
		// As before: a read that returns after the context ended is not
		// taken.
		return nil, ctx.Err()
	}
	return append([]byte(nil), (*scratch)[:n]...), err
}

// ReadRequiredBytes reads exactly numBytes from reader, returning fewer only
// with the error that stopped it. ctx is checked before every read.
//
// An io.EOF is believed at the read that returns it. Every reader these reads
// are given returns it only at its end: a TCP connection, TLS over one, the
// bufio, prefix and multi readers that put bytes read ahead in front of one,
// a capture's fakeconn stream (its EOF is its producer closing the channel),
// and a proxyless capture's conn (its EOF is its Close or a capture hole, and
// a closed conn takes no more bytes). They used to read an EOF five times,
// 100 ms apart, before believing it, so every connection that ended short of
// numBytes waited 400 ms first: a port probe (one byte, then its close)
// reached the ingress's HTTP/1 handler, and its dial of the app, 400 ms after
// it had closed.
//
// It reads on the calling goroutine. It used to start a goroutine per Read
// (with a deferred Recover that flushed Sentry) and wait for it over a
// channel, which could not return any earlier: its deferred errgroup Wait
// still waited for the Read. A MySQL recorder frames every packet with two of
// these reads, so the goroutine, channel and flush were paid per packet on the
// capture hot path. A panic in Read now ends the read with an error; the
// helper goroutine used to swallow it and leave this function waiting.
func ReadRequiredBytes(ctx context.Context, logger *zap.Logger, reader io.Reader, numBytes int) ([]byte, error) {
	b, err := AppendRequiredBytes(ctx, logger, reader, nil, numBytes)
	if len(b) == 0 {
		return nil, err // nothing read: nil, as callers have always seen it
	}
	return b, err
}

// readGrowStep is the most AppendRequiredBytes allocates ahead of the bytes it
// has received while the buffer is small; past it the buffer at most doubles.
//
// A declared length is only a claim. A misframed MySQL header declares up to
// 16 MiB, and allocating that up front held 16 MiB (32 MiB once the packet
// was copied behind its header) outside every capture bound, until that much
// data arrived: minutes on a pooled connection.
const readGrowStep = 64 << 10

// AppendRequiredBytes is ReadRequiredBytes appending the numBytes to dst. The
// buffer grows only as bytes arrive, so what it allocates is bounded by what
// was read (at most twice that, or readGrowStep), never by numBytes. On an
// error it returns dst with whatever was read appended.
func AppendRequiredBytes(ctx context.Context, logger *zap.Logger, reader io.Reader, dst []byte, numBytes int) ([]byte, error) {
	if numBytes <= 0 {
		return dst, nil
	}
	want := len(dst) + numBytes
	for len(dst) < want {
		if err := ctx.Err(); err != nil {
			return dst, err
		}
		if len(dst) == cap(dst) {
			grown := make([]byte, len(dst), min(want, max(len(dst)+readGrowStep, 2*len(dst))))
			copy(grown, dst)
			dst = grown
		}
		n, err := readContained(logger, reader, dst[len(dst):min(cap(dst), want)])
		dst = dst[:len(dst)+n]
		if err != nil {
			if err == io.EOF && len(dst) == want {
				return dst, nil // the last bytes wanted came with the EOF
			}
			return dst, err
		}
	}
	return dst, nil
}

// AppendAvailableBytes is one read of reader into dst's free capacity: the
// bytes that have come, appended to dst, and the read's error. dst must
// have free capacity.
func AppendAvailableBytes(ctx context.Context, logger *zap.Logger, reader io.Reader, dst []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return dst, err
	}
	n, err := readContained(logger, reader, dst[len(dst):cap(dst)])
	return dst[:len(dst)+n], err
}

// readContained is reader.Read with a panic turned into an error, reported
// like any recovered parser panic (RecoverWithoutClose).
func readContained(logger *zap.Logger, reader io.Reader, p []byte) (n int, err error) {
	panicked := true
	defer func() {
		if panicked {
			n, err = 0, errors.New("read panicked")
		}
	}()
	defer RecoverWithoutClose(logger)
	n, err = reader.Read(p)
	panicked = false
	return n, err
}

// ReadFromPeer function is used to read the buffer from the peer connection. The peer can be either the client or the destination.
func ReadFromPeer(ctx context.Context, logger *zap.Logger, conn net.Conn, buffChan chan []byte, errChan chan error, peer Peer, stopOnRecordingPause bool) error {
	//get the error group from the context
	g, ok := ctx.Value(models.ErrGroupKey).(*errgroup.Group)
	if !ok {
		return errors.New("failed to get the error group from the context while reading from peer")
	}

	var client, dest net.Conn

	if peer == Client {
		client = conn
	} else {
		dest = conn
	}

	g.Go(func() error {
		defer Recover(logger, client, dest)
		defer close(buffChan)
		ReadBuffConn(ctx, logger, conn, buffChan, errChan, stopOnRecordingPause)
		return nil
	})

	return nil
}

// ToIP4AddressStr converts the integer IP4 Address to the octet format
func ToIP4AddressStr(ip uint32) string {
	// convert the IP address to a 32-bit binary number
	ipBinary := fmt.Sprintf("%032b", ip)

	// divide the binary number into four 8-bit segments
	firstByte, _ := strconv.ParseUint(ipBinary[0:8], 2, 64)
	secondByte, _ := strconv.ParseUint(ipBinary[8:16], 2, 64)
	thirdByte, _ := strconv.ParseUint(ipBinary[16:24], 2, 64)
	fourthByte, _ := strconv.ParseUint(ipBinary[24:32], 2, 64)

	// concatenate the four decimal segments with a dot separator to form the dot-decimal string
	return fmt.Sprintf("%d.%d.%d.%d", firstByte, secondByte, thirdByte, fourthByte)
}

func ToIPv6AddressStr(ip [4]uint32) string {
	// construct a byte slice
	ipBytes := make([]byte, 16) // IPv6 address is 128 bits or 16 bytes long
	for i := 0; i < 4; i++ {
		// for each uint32, extract its four bytes and put them into the byte slice
		ipBytes[i*4] = byte(ip[i] >> 24)
		ipBytes[i*4+1] = byte(ip[i] >> 16)
		ipBytes[i*4+2] = byte(ip[i] >> 8)
		ipBytes[i*4+3] = byte(ip[i])
	}
	// net.IP is a byte slice, so it can be directly used to construct an IPv6 address
	ipv6Addr := net.IP(ipBytes)
	return ipv6Addr.String()
}

func GetLocalIPv4() (net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}

		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
				return ipNet.IP, nil
			}
		}
	}

	return nil, fmt.Errorf("no valid IP address found")
}

func ToIPV4(ip net.IP) (uint32, bool) {
	ipv4 := ip.To4()
	if ipv4 == nil {
		return 0, false // Return 0 or handle the error accordingly
	}

	return uint32(ipv4[0])<<24 | uint32(ipv4[1])<<16 | uint32(ipv4[2])<<8 | uint32(ipv4[3]), true
}

func GetLocalIPv6() (net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}

		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() == nil && ipNet.IP.To16() != nil {
				return ipNet.IP, nil
			}
		}
	}

	return nil, fmt.Errorf("no valid IPv6 address found")
}

func IPv6ToUint32Array(ip net.IP) ([4]uint32, error) {
	ip = ip.To16()
	if ip == nil {
		return [4]uint32{}, errors.New("invalid IPv6 address")
	}

	return [4]uint32{
		binary.BigEndian.Uint32(ip[0:4]),
		binary.BigEndian.Uint32(ip[4:8]),
		binary.BigEndian.Uint32(ip[8:12]),
		binary.BigEndian.Uint32(ip[12:16]),
	}, nil
}

func IPToDotDecimal(ip net.IP) string {
	ipStr := ip.String()
	if ip.To4() != nil {
		ipStr = ip.To4().String()
	}
	return ipStr
}

func IsDirectoryExist(path string) bool {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false
	}
	return info.IsDir()
}

func IsJava(input string) bool {
	// Convert the input string and the search term "java" to lowercase for a case-insensitive comparison.
	inputLower := strings.ToLower(input)
	searchTerm := "java"
	searchTermLower := strings.ToLower(searchTerm)

	// Use strings.Contains to check if the lowercase input contains the lowercase search term.
	return strings.Contains(inputLower, searchTermLower)
}

// IsJavaInstalled reports whether the `java` on PATH runs a JVM. That is the
// java its callers run next (GetJavaHome, then that JDK's keytool), so with
// no java on PATH it says false, whatever JDK the machine holds elsewhere.
func IsJavaInstalled() bool {
	return pathJavaRuns(runtime.GOOS, "/usr/bin/java", "/usr/libexec/java_home")
}

// pathJavaRuns is IsJavaInstalled for an OS, with macOS's java stub and
// java_home passed in. On macOS, stub (/usr/bin/java) is a launcher shipped
// with the OS on every machine, JDK or not: it runs the JDK javaHome names
// and fails when there is none. So a PATH java that is that stub runs a JVM
// only when javaHome exits 0. javaHome is no answer for any other PATH java,
// though. It names a JDK on a machine whose PATH has no java at all, and it
// knows no JDK outside its JavaVirtualMachines folders, such as SDKMAN's or
// Homebrew's openjdk, whose bin/java on PATH is a JVM itself.
func pathJavaRuns(goos, stub, javaHome string) bool {
	exe, err := exec.LookPath("java")
	if err != nil {
		return false
	}
	if goos == "darwin" && sameFile(exe, stub) {
		return exec.Command(javaHome).Run() == nil
	}
	return true
}

// sameFile says whether paths a and b, symlinks followed, name one file.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// GetJavaHome returns the JAVA_HOME path
func GetJavaHome(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "java", "-XshowSettings:properties", "-version")
	var out bytes.Buffer
	cmd.Stderr = &out // The output we need is printed to STDERR

	err := cmd.Run()
	utils.BootStep("a JVM's run is over")
	if err != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
			return "", err
		}
	}

	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "java.home") {
			parts := strings.Split(line, "=")
			if len(parts) > 1 {
				return strings.TrimSpace(parts[1]), nil
			}
		}
	}

	return "", fmt.Errorf("java.home not found in command output")
}

// RecoverWithoutClose catches a panic in a parser goroutine, logs
// it, reports it to Sentry, and returns. Unlike [Recover] it does
// NOT close any connections — parsers in the new architecture do
// not hold real sockets and the relay is responsible for socket
// lifecycle. Call sites:
//
//	defer pUtil.RecoverWithoutClose(logger)
//
// The recovered panic value (if any) is swallowed; the enclosing
// function returns with whatever named return value it had (or
// zero value). If you need to transform the panic into a returned
// error, wrap this in a named-return-value defer that sets err.
func RecoverWithoutClose(logger *zap.Logger) {
	if logger == nil {
		// Mirror Recover's safe-fallback behaviour: the enclosing
		// function is already unwinding and the caller asked us to
		// swallow the panic, so the least-bad thing we can do
		// without a logger is announce ourselves on stderr (stdout
		// is reserved for CLI output and writing there from library
		// code can corrupt tool-parseable streams) and still
		// recover() so the goroutine doesn't crash the process.
		if r := recover(); r != nil {
			fmt.Fprintln(os.Stderr, Emoji+"Recovered from panic in parser (no logger available)")
		}
		return
	}

	if r := recover(); r != nil {
		logger.Error("Recovered from panic in parser",
			zap.Any("panic", r),
			zap.String("next_step", "the supervisor (if wrapping this call) will fall through to raw passthrough so user traffic continues; file the panic with the parser owner using the Sentry issue that was just captured, or set KEPLOY_DISABLE_PARSING=1 / SIGUSR1 to disable parser dispatch entirely until the root cause is fixed"),
		)
		utils.HandleRecovery(logger, r, "Recovered from panic")
		// Flush only on the panic path so the happy path (defer
		// running on clean return) doesn't pay the flush cost.
		sentry.Flush(time.Second * 2)
	}
}

// Recover recovers from a panic in any parser and logs the stack trace to Sentry.
// It also closes the client and destination connection.
func Recover(logger *zap.Logger, client, dest net.Conn) {
	if logger == nil {
		fmt.Println(Emoji + "Failed to recover from panic. Logger is nil.")
		return
	}

	// Flush only after a recovered panic (below), as RecoverWithoutClose does: this
	// is deferred once per parser read, and a flush on the clean path made every
	// read wait on the process's one Sentry transport worker.
	if r := recover(); r != nil {
		recovered(logger, r, client, dest)
	}
}

// ErrParserPanicked is the result a parser goroutine's caller reads when the
// goroutine panicked (RecoverInto): the call it was serving was neither
// answered from a mock nor recorded, so the connection did not end cleanly.
var ErrParserPanicked = errors.New("keploy's parser panicked while serving this connection, so its call was neither answered from a mock nor recorded")

// RecoverInto is Recover for a parser goroutine whose caller reads the
// goroutine's result from result: a recovered panic is that result,
// ErrParserPanicked, sent after the panic is logged and the connections are
// closed. A goroutine that panics sends no result of its own, and its caller
// read the channel's close as a clean end: a replay whose parser panicked
// returned nil, as if every call had been answered, and nothing failed. It is
// deferred after the goroutine's close of result, so it runs before it:
//
//	defer close(errCh)
//	defer pUtil.RecoverInto(logger, clientConn, destConn, errCh)
//
// The send never blocks: result holds one value, and a parser goroutine sends
// its result only as it returns, so a panic finds it empty. Should it not, the
// result already there is the goroutine's, and the panic is still logged.
func RecoverInto(logger *zap.Logger, client, dest net.Conn, result chan<- error) {
	if logger == nil {
		fmt.Println(Emoji + "Failed to recover from panic. Logger is nil.")
		return
	}
	if r := recover(); r != nil {
		recovered(logger, r, client, dest)
		select {
		case result <- ErrParserPanicked:
		default:
		}
	}
}

// RecoverWith is Recover for a goroutine whose panic must also be counted:
// then runs once the panic is recovered, before it is logged and client and
// dest are closed by it (closes the unwind made earlier, the function's own
// deferred ones, come first). The proxy's connection handler counts a panic
// in it, synchronous parser code among it, as a capture loss; its connection
// stays tracked until the accept loop forgets it, after this, so a test's end
// that waits for it waits for the count.
func RecoverWith(logger *zap.Logger, client, dest net.Conn, then func()) {
	if logger == nil {
		fmt.Println(Emoji + "Failed to recover from panic. Logger is nil.")
		return
	}
	if r := recover(); r != nil {
		if then != nil {
			then()
		}
		recovered(logger, r, client, dest)
	}
}

// Recovered is what Recover does with a panic r that a caller's own deferred
// function recovered (integrations.RecoverCtx: recover stops a panic only in
// the function the goroutine defers): it logs r, closes client and dest, and
// reports r to Sentry.
func Recovered(logger *zap.Logger, r any, client, dest net.Conn) {
	recovered(logger, r, client, dest)
}

// recovered is what Recover, RecoverInto and RecoverWith do with a recovered
// panic: log
// it, close the parser's connections, and report it to Sentry.
func recovered(logger *zap.Logger, r any, client, dest net.Conn) {
	logger.Error("Recovered from panic in parser, closing active connections")
	if client != nil {
		LogCloseErr(logger, client.Close(), "failed to close the client connection")
	}

	if dest != nil {
		LogCloseErr(logger, dest.Close(), "failed to close the destination connection")
	}
	utils.HandleRecovery(logger, r, "Recovered from panic")
	sentry.Flush(time.Second * 2)
}

// RelayDrainIdle is how long a surviving copy direction may go with NO
// progress before it is abandoned. It is an IDLE timeout, not a deadline
// on the transfer: a survivor that is still moving bytes keeps going for
// as long as it keeps moving them.
//
// That distinction is the whole point. A fixed wall clock is just a
// slower version of abandoning the survivor — measured at 33% of a
// 960 KiB response delivered before the cut — and this proxy sits in
// front of real upstreams, where a response taking longer than a fixed
// grace is entirely ordinary.
//
// The window is deliberately generous, and the asymmetry is why. A clean
// EOF, a reset, or a failed write all end io.Copy on their own and are
// noticed the instant they happen, so what this timer actually bounds is
// only two things: a source socket that is open and SILENT, and a write
// to the destination that has not returned yet. Both of those are
// ordinary traffic — an upstream still computing its first byte, a
// database mid-query, an event stream between heartbeats, a peer whose
// receive window is momentarily full. Cutting them off costs the user
// bytes that were about to arrive.
//
// Waiting costs two goroutines and two fds per held connection (~48 KiB,
// dominated by io.Copy's two 32 KiB buffers), bounded by this window.
// Measured at 300 concurrently draining connections that is ~14 MiB, and
// memoryguard's pause headroom is 128 MiB, so it does not meaningfully
// worsen the condition the fallback runs under. That trade is not close,
// which is why an earlier 500ms window is gone: it dropped entire
// responses to nothing more exotic than an upstream that thought for
// 800ms before its first byte.
//
// The tempting alternative — a long budget for the FIRST byte and a short
// idle tick afterwards — was considered and rejected. It fixes the
// upstream that has not answered yet and leaves a guillotine on every gap
// AFTER the first byte, so a response that streams with pauses longer
// than the short tick is still truncated: server-sent events between
// heartbeats, a long-poll, a cursor that pages a large result set. Those
// gaps are not a degraded state, they are how the protocols work.
//
// Be precise about what one window buys, though: it does not REMOVE the
// truncation case, it moves the edge from sub-second to 30s. A stream
// whose gaps exceed 30s is still cut. The claim is only that no ordinary
// gap is sub-second, so a single generous window has no edge anywhere
// real traffic lives, where two windows keep one.
const RelayDrainIdle = 30 * time.Second

// countingWriter records how many bytes have reached the destination, so
// the drain can tell "still delivering" from "stalled".
type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// WaitForSurvivor blocks until the surviving copy direction finishes or
// stalls, whichever comes first.
//
// Callers invoke it after the first copy direction has ended (whether by a
// clean EOF or by an error). Receiving anything on finished means the
// surviving direction's copy is over too, so there is nothing left to wait
// for. delivered reports how many bytes the survivor has handed on so far; it
// is polled once per window, and any change at all counts as progress and buys
// another full window. Only a window that passes with the count unmoved ends
// the wait.
func WaitForSurvivor[T any](finished <-chan T, delivered func() int64, idle time.Duration) {
	last := delivered()
	t := time.NewTimer(idle)
	defer t.Stop()
	for {
		select {
		case <-finished:
			return
		case <-t.C:
			n := delivered()
			if n == last {
				return // stalled
			}
			last = n
			t.Reset(idle)
		}
	}
}

// RelayRawPassthrough relays bytes both ways between two connections and
// returns once the exchange is over. Nothing is captured — it is the raw
// passthrough path used by declined parsers, kill switches, and memory-
// pressure fallbacks so the user's traffic keeps flowing.
//
// Two rules, and the second is the one that is easy to get wrong.
//
// FORWARD THE FIN ONLY ON A CLEAN EOF. A FIN means "I have sent
// everything I am going to send", so forwarding it after a truncated
// read, a reset, or a failed write tells the peer a partial message is
// complete — and an EOF-delimited protocol acts on it. io.Copy exits the
// same way for all of these, so err is the only thing that separates
// them.
//
// WHEN ONE DIRECTION ENDS (CLEANLY OR BY ERROR), LET THE OTHER KEEP GOING
// WHILE IT IS STILL MAKING PROGRESS, and abandon it only once it stalls.
//
// Waiting unconditionally after either a break or a clean EOF wedges the
// CALLER, and that is the cost worth naming. The survivor can be blocked
// reading a socket whose peer stays open and silent (including a reset the OS
// surfaces as EOF), and keploy cannot wake it before session teardown
// (SafeConn's Close and all three deadline setters are no-ops). Bounding the
// survivor with WaitForSurvivor keeps legitimate half-closed exchanges alive
// as long as the survivor delivers bytes within each idle window, while
// ensuring a silent survivor is abandoned after RelayDrainIdle (30 s) instead
// of holding goroutines and both fds indefinitely.
//
// Note what it is NOT: the goroutines do not linger past the return.
// handleConnection's defer closes the real srcConn/dstConn directly and
// connCloser fires on parserCtx cancellation, so the abandoned copier
// exits as soon as this function hands control back — measured at +0
// goroutines immediately after return and close.
//
// Abandoning it at once is worse, and was this function's first bug. The
// two directions do NOT necessarily fail together: these conns are
// SafeConns over *tls.Conn on every TLS-intercepted path, and Go's
// tls.Conn keeps its read and write halves' errors separate, so a
// read-side failure leaves a fully usable write half with
// already-decrypted bytes still to deliver. Returning at once lets the
// caller's deferred close land on that healthy direction and shred it.
func RelayRawPassthrough(clientConn, destConn net.Conn) {
	relayRawPassthrough(clientConn, destConn, RelayDrainIdle)
}

// relayRawPassthrough is RelayRawPassthrough with the idle window as a
// parameter, so tests can drive the drain without waiting out the
// production window. Production has exactly one caller, above, and it
// always passes RelayDrainIdle.
func relayRawPassthrough(clientConn, destConn net.Conn, idle time.Duration) {
	// Each copier sends its own direction index (0 or 1) when io.Copy exits.
	// The index is the correctness of the drain: the survivor to watch is
	// always the direction (1-idx) that did NOT report first.
	done := make(chan int, 2)
	// counters[i] counts what direction i has delivered to its destination.
	// Both are built before either goroutine starts.
	counters := [2]*countingWriter{{w: destConn}, {w: clientConn}}
	cp := func(idx int, dst, src net.Conn) {
		_, err := io.Copy(counters[idx], src)
		if err == nil {
			_ = CloseWriteIfPossible(dst)
		}
		done <- idx
	}
	go cp(0, destConn, clientConn)
	go cp(1, clientConn, destConn)

	// Whichever way the first direction ended (clean EOF or error), let the
	// survivor run while it is delivering and abandon it once it stalls for
	// idle; never wait on the second direction without a bound.
	firstIdx := <-done
	WaitForSurvivor(done, counters[1-firstIdx].n.Load, idle)
}
