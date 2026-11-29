package proxy

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"sync"

	hooksUtils "go.keploy.io/server/v3/pkg/agent/hooks/conn"
)

const (
	// multipartSpoolThresholdBytes is the in-memory cutoff above which a
	// multipart/form-data request body spills to a temp file on disk during
	// ingress capture so multi-hundred-MiB uploads never balloon agent RSS.
	multipartSpoolThresholdBytes = 512 << 10
	// maxConcurrentMultipartSpools bounds how many disk-spooled multipart
	// request bodies may be in flight simultaneously (ingress tee + capture
	// extraction), preventing 16 concurrent huge uploads from exhausting disk.
	maxConcurrentMultipartSpools = 4
)

var (
	errMultipartSpoolBusy = errors.New("concurrent multipart disk spool limit reached")
	multipartSpoolSem     = make(chan struct{}, maxConcurrentMultipartSpools)
)

const maxHTTPCombinedCaptureBytes = hooksUtils.MaxTestCaseSize

// Per-body capture limit is half the combined 5MB testcase budget so that
// request + response together stay within the budget enforced downstream
// (hooksUtils.MaxTestCaseBodySize). An exchange whose body passes it is
// counted and told as over it (hooksUtils.NoteOverSizeLimit, BodyLimit).
const maxHTTPBodyCaptureBytes = hooksUtils.MaxTestCaseBodySize

// multipartCaptureLimit returns the byte limit for disk-spooled multipart
// request bodies in the ingress proxy. Returns -1 for unlimited when
// hooksUtils.MultipartSpoolCapBytes() returns 0 (KEPLOY_MAX_TESTCASE_ASSET_BYTES=0
// without a positive server-advertised cap).
func multipartCaptureLimit() int64 {
	capBytes := hooksUtils.MultipartSpoolCapBytes()
	if capBytes <= 0 {
		return -1
	}
	if capBytes > math.MaxInt64-hooksUtils.MultipartCaptureFramingHeadroom {
		return math.MaxInt64
	}
	return capBytes + hooksUtils.MultipartCaptureFramingHeadroom
}

func isStreamingMultipartRequest(req *http.Request) bool {
	if req == nil || req.Header.Get("Content-Encoding") != "" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type"))), "multipart/form-data")
}

type captureBuffer struct {
	buf       bytes.Buffer
	limit     int
	total     int64
	truncated bool
	// lostToPause: a pause of the memory guard cut this body's capture
	// (truncated is set too). The exchange's checks of the pause may all
	// come after the pause has ended, so this is what says the exchange was
	// lost to it rather than to the size budget.
	lostToPause bool

	// Disk-backed spool mode for multipart/form-data request bodies:
	// spoolEnabled lets bodies larger than multipartSpoolThresholdBytes spill
	// to a temp file up to spoolLimit bytes (< 0 means unlimited).
	spoolEnabled       bool
	spoolLimit         int64
	spoolFile          *os.File
	spoolPath          string
	spooledBytes       int64
	spoolSlotHeld      bool
	overMultipartLimit bool
	spoolIOErr         error
}

func newCaptureBuffer(limit int) *captureBuffer {
	return &captureBuffer{limit: limit}
}

func newMultipartCaptureBuffer(spoolLimit int64) *captureBuffer {
	return &captureBuffer{
		limit:        maxHTTPBodyCaptureBytes,
		spoolEnabled: true,
		spoolLimit:   spoolLimit,
	}
}

func (b *captureBuffer) dropSpoolLocked() {
	if b.spoolFile != nil {
		_ = b.spoolFile.Close()
		b.spoolFile = nil
	}
	if b.spoolPath != "" {
		_ = os.Remove(b.spoolPath)
		b.spoolPath = ""
	}
	if b.spoolSlotHeld {
		<-multipartSpoolSem
		b.spoolSlotHeld = false
	}
	b.spooledBytes = 0
}

// OverMultipartLimit reports whether this captureBuffer was truncated because
// a disk-spooled multipart request exceeded its configured asset spool cap.
func (b *captureBuffer) OverMultipartLimit() bool {
	return b != nil && b.overMultipartLimit
}

// SpoolErr returns the disk or concurrency-budget error that aborted spooling
// a multipart request body, or nil if spooling did not fail.
func (b *captureBuffer) SpoolErr() error {
	if b == nil {
		return nil
	}
	return b.spoolIOErr
}

// Cleanup closes and deletes any spooled temp file that was not handed off via
// TakeSpooledReader. Safe to call on a nil receiver or multiple times.
func (b *captureBuffer) Cleanup() {
	if b == nil {
		return
	}
	b.dropSpoolLocked()
}

// IsSpooled reports whether this captureBuffer spilled its body to a temp file.
func (b *captureBuffer) IsSpooled() bool {
	return b != nil && b.spoolFile != nil
}

type tempFileReadCloser struct {
	f         *os.File
	path      string
	release   func()
	closeOnce sync.Once
	closeErr  error
}

func (t *tempFileReadCloser) Read(p []byte) (int, error) {
	return t.f.Read(p)
}

func (t *tempFileReadCloser) Close() error {
	t.closeOnce.Do(func() {
		t.closeErr = t.f.Close()
		_ = os.Remove(t.path)
		if t.release != nil {
			t.release()
		}
	})
	return t.closeErr
}

// TakeSpooledReader transfers ownership of the spooled temp file (rewound to
// offset 0) and its concurrency slot as an io.ReadCloser that removes the temp
// file and releases the slot on Close. Returns nil if the body stayed in memory.
func (b *captureBuffer) TakeSpooledReader() (io.ReadCloser, error) {
	if b == nil || b.spoolFile == nil {
		return nil, nil
	}
	f := b.spoolFile
	path := b.spoolPath
	held := b.spoolSlotHeld
	b.spoolFile = nil
	b.spoolPath = ""
	b.spoolSlotHeld = false
	b.spooledBytes = 0
	var release func()
	if held {
		release = func() { <-multipartSpoolSem }
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		if release != nil {
			release()
		}
		return nil, err
	}
	return &tempFileReadCloser{f: f, path: path, release: release}, nil
}

func (b *captureBuffer) Write(p []byte) (int, error) {
	b.total += int64(len(p))

	// Once the buffer has been marked truncated (size limit hit OR
	// memoryguard pause), keep accepting writes (so the tee'd reader
	// keeps draining for forwarding) but don't grow the captured
	// region further.
	if b.truncated {
		return len(p), nil
	}

	// Memory-pressure pause: if recording is paused, abort capture
	// IMMEDIATELY and release the captured prefix for GC. Without
	// this the tee keeps buffering up to maxHTTPBodyCaptureBytes
	// after the agent has nominally stopped capturing — keeps memory
	// pressure high during the very window memoryguard is trying to
	// drain. The caller's Truncated() check then naturally drops the
	// in-flight test case.
	if isIngressRecordingPaused() {
		b.truncated = true
		b.lostToPause = true
		b.buf = bytes.Buffer{}
		b.dropSpoolLocked()
		return len(p), nil
	}

	if b.spoolEnabled {
		if b.spoolLimit >= 0 && b.total > b.spoolLimit {
			b.truncated = true
			b.overMultipartLimit = true
			b.buf = bytes.Buffer{}
			b.dropSpoolLocked()
			return len(p), nil
		}
		if b.spoolFile == nil && b.buf.Len()+len(p) <= multipartSpoolThresholdBytes {
			_, _ = b.buf.Write(p)
			return len(p), nil
		}
		if b.spoolFile == nil {
			select {
			case multipartSpoolSem <- struct{}{}:
				b.spoolSlotHeld = true
			default:
				b.truncated = true
				b.spoolIOErr = errMultipartSpoolBusy
				b.buf = bytes.Buffer{}
				return len(p), nil
			}
			f, err := os.CreateTemp(hooksUtils.SpoolTempDir(), "keploy-ingress-mp-*")
			if err != nil {
				b.truncated = true
				b.spoolIOErr = err
				b.buf = bytes.Buffer{}
				b.dropSpoolLocked()
				return len(p), nil
			}
			b.spoolFile = f
			b.spoolPath = f.Name()
			if b.buf.Len() > 0 {
				n, werr := f.Write(b.buf.Bytes())
				if werr != nil {
					b.truncated = true
					b.spoolIOErr = werr
					b.buf = bytes.Buffer{}
					b.dropSpoolLocked()
					return len(p), nil
				}
				b.spooledBytes += int64(n)
				b.buf = bytes.Buffer{}
			}
		}
		n, werr := b.spoolFile.Write(p)
		if werr != nil {
			b.truncated = true
			b.spoolIOErr = werr
			b.dropSpoolLocked()
			return len(p), nil
		}
		b.spooledBytes += int64(n)
		return len(p), nil
	}

	if b.limit <= 0 {
		b.truncated = true
		return len(p), nil
	}

	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}

	if len(p) > remaining {
		b.truncated = true
		_, _ = b.buf.Write(p[:remaining])
		return len(p), nil
	}

	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *captureBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

// Total is how many bytes of the body went through the buffer, captured or
// not. A nil buffer (no body, or one buffered whole instead) saw none.
func (b *captureBuffer) Total() int64 {
	if b == nil {
		return 0
	}
	return b.total
}

func (b *captureBuffer) Truncated() bool {
	return b.truncated
}

// LostToPause reports whether a pause of the memory guard cut this capture.
// A nil buffer (no body, or capture off) was cut by nothing.
func (b *captureBuffer) LostToPause() bool {
	return b != nil && b.lostToPause
}

type teeReadCloser struct {
	reader io.Reader
	closer io.Closer
}

func newTeeReadCloser(body io.ReadCloser, dst io.Writer) io.ReadCloser {
	return &teeReadCloser{
		reader: io.TeeReader(body, dst),
		closer: body,
	}
}

func (t *teeReadCloser) Read(p []byte) (int, error) {
	return t.reader.Read(p)
}

func (t *teeReadCloser) Close() error {
	return t.closer.Close()
}

func cloneRequestForCapture(req *http.Request) *http.Request {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Trailer = req.Trailer.Clone()
	clone.TransferEncoding = append([]string(nil), req.TransferEncoding...)
	clone.Body = http.NoBody
	clone.GetBody = nil
	return clone
}

func cloneResponseForCapture(resp *http.Response) *http.Response {
	clone := new(http.Response)
	*clone = *resp
	clone.Header = resp.Header.Clone()
	clone.Trailer = resp.Trailer.Clone()
	clone.TransferEncoding = append([]string(nil), resp.TransferEncoding...)
	clone.Body = http.NoBody
	// Close is Go's verdict on reusing the connection, not a header the app
	// sent: serialized, it writes "Connection: close" into every HTTP/1.0
	// response, and the recording, read back, keeps it there, while the
	// app's answer at replay never has it. The header the app sent is in
	// Header, as Go's client reads it at replay.
	clone.Close = false
	return clone
}

// closeAfter marks resp to close the client's connection after it, which sync
// and sampled recording do to free their slot, and returns resp as the app
// sent it, for the recording: the app's answer at replay will not say so.
func closeAfter(resp *http.Response) *http.Response {
	sent := new(http.Response)
	*sent = *resp
	sent.Header = resp.Header.Clone()
	resp.Close = true
	resp.Header.Set("Connection", "close")
	return sent
}

func dumpCapturedRequest(req *http.Request, body []byte) ([]byte, error) {
	reqCopy := cloneRequestForCapture(req)
	if len(body) > 0 {
		reqCopy.Body = io.NopCloser(bytes.NewReader(body))
	}
	return httputil.DumpRequest(reqCopy, true)
}

func dumpCapturedRequestHeaders(req *http.Request) ([]byte, error) {
	reqCopy := cloneRequestForCapture(req)
	return httputil.DumpRequest(reqCopy, false)
}

func dumpCapturedResponse(resp *http.Response, req *http.Request, body []byte) ([]byte, error) {
	respCopy := cloneResponseForCapture(resp)
	respCopy.Request = req
	if len(body) > 0 {
		respCopy.Body = io.NopCloser(bytes.NewReader(body))
	}
	return httputil.DumpResponse(respCopy, true)
}

func capturedExchangeSize(req *http.Request, resp *http.Response, reqBody, respBody []byte) (int, error) {
	reqCopy := cloneRequestForCapture(req)
	reqHeaderDump, err := httputil.DumpRequest(reqCopy, false)
	if err != nil {
		return 0, err
	}

	respCopy := cloneResponseForCapture(resp)
	respCopy.Request = req
	respHeaderDump, err := httputil.DumpResponse(respCopy, false)
	if err != nil {
		return 0, err
	}

	return len(reqHeaderDump) + len(reqBody) + len(respHeaderDump) + len(respBody), nil
}
