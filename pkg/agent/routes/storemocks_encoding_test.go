package routes

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
)

// streamSvc decodes a /storemocks stream mock by mock, as the agent service
// does, and keeps the names so a test can check what arrived.
type streamSvc struct {
	agent.Service // nil: any call other than StoreMocksStream panics loudly
	calls         int
	names         []string
}

func (s *streamSvc) StoreMocksStream(_ context.Context, h models.MockStreamHeader, dec *gob.Decoder) error {
	s.calls++
	for i := 0; i < h.FilteredCount+h.UnfilteredCount; i++ {
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			return err
		}
		s.names = append(s.names, m.Name)
	}
	return nil
}

func newStreamAgent(t *testing.T) (*Agent, *streamSvc) {
	svc := &streamSvc{}
	return &Agent{logger: zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel)), svc: svc}, svc
}

// mockNames is n mock names. With mockStream's bodies they make a stream larger
// than one zstd block, so the encoder writes its frame header before it knows
// the size and declares its whole window.
func mockNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("mock-%d", i)
	}
	return names
}

func mockStream(t *testing.T, w io.Writer, names []string) {
	t.Helper()
	enc := gob.NewEncoder(w)
	require.NoError(t, enc.Encode(models.MockStreamHeader{FilteredCount: len(names)}))
	for _, n := range names {
		require.NoError(t, enc.Encode(&models.Mock{
			Name: n,
			Kind: models.HTTP,
			Spec: models.MockSpec{HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat(`{"id":1,"ok":true}`, 64)}},
		}))
	}
}

func zstdStream(t *testing.T, window int, names []string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithWindowSize(window))
	require.NoError(t, err)
	mockStream(t, zw, names)
	require.NoError(t, zw.Close())
	return &buf
}

func postStoreMocks(a *Agent, body io.Reader, encoding string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/agent/storemocks", body)
	req.Header.Set("Content-Type", models.StoreMocksStreamContentType)
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	a.StoreMocks(rec, req)
	return rec
}

// The client compresses only for an agent whose /health says it can decompress,
// so without this header every upload stays uncompressed.
func TestHealthSaysStoreMocksTakesZstd(t *testing.T) {
	a, _ := newStreamAgent(t)
	rec := httptest.NewRecorder()
	a.Health(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, models.MockStreamEncodingZstd, rec.Header().Get("Accept-Encoding"))
}

func TestStoreMocksReadsAZstdStream(t *testing.T) {
	a, svc := newStreamAgent(t)
	names := mockNames(300)
	rec := postStoreMocks(a, zstdStream(t, models.MockStreamZstdWindow, names), models.MockStreamEncodingZstd)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, names, svc.names)
}

// An older client never compresses, and must keep working against this agent.
func TestStoreMocksStillReadsAnUncompressedStream(t *testing.T) {
	a, svc := newStreamAgent(t)
	names := mockNames(3)
	var body bytes.Buffer
	mockStream(t, &body, names)
	rec := postStoreMocks(a, &body, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, names, svc.names)
}

func TestStoreMocksRefusesAnEncodingItCannotRead(t *testing.T) {
	a, svc := newStreamAgent(t)
	rec := postStoreMocks(a, strings.NewReader("not gob"), "br")
	require.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	require.Equal(t, models.MockStreamEncodingZstd, rec.Header().Get("Accept-Encoding"),
		"a 415 names the encoding the agent does take (RFC 7694)")
	require.Zero(t, svc.calls)
}

// The window is what a zstd stream makes its reader allocate, so the agent
// refuses one larger than the client ever uses rather than allocate it.
func TestStoreMocksRefusesAZstdWindowAboveTheLimit(t *testing.T) {
	a, svc := newStreamAgent(t)
	rec := postStoreMocks(a, zstdStream(t, 4*models.MockStreamZstdWindow, mockNames(300)), models.MockStreamEncodingZstd)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "window")
	require.Zero(t, svc.calls)
}

// minAllocated is the fewest bytes one of eight calls of f allocated: the
// pool a call reuses may be emptied by a GC (or, under -race, drop what it is
// given), but not before every one of eight calls.
func minAllocated(f func()) uint64 {
	least := uint64(math.MaxUint64)
	for range 8 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

// TestStoreMocksReusesItsZstdDecoder: a zstd decoder allocates its window
// (models.MockStreamZstdWindow plus a block, 9 MiB) on a stream's first block,
// so one made per request cost that for every batch of a set; the agent keeps
// its decoders between requests.
func TestStoreMocksReusesItsZstdDecoder(t *testing.T) {
	names := mockNames(300)
	body := zstdStream(t, models.MockStreamZstdWindow, names).Bytes()
	var raw bytes.Buffer
	mockStream(t, &raw, names)
	read := func() {
		req := httptest.NewRequest(http.MethodPost, "/agent/storemocks", bytes.NewReader(body))
		req.Header.Set("Content-Encoding", models.MockStreamEncodingZstd)
		rc, err := storeMocksBody(req)
		require.NoError(t, err)
		got, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		require.Equal(t, raw.Bytes(), got)
	}
	read()
	least := minAllocated(read)
	require.Less(t, least, uint64(models.MockStreamZstdWindow/2),
		"a request allocated %d bytes: its decoder's window was made again", least)
}

// zstdRequestBody is the body storeMocksBody reads off a zstd request of r.
func zstdRequestBody(t *testing.T, r io.Reader) io.ReadCloser {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/agent/storemocks", r)
	req.Header.Set("Content-Encoding", models.MockStreamEncodingZstd)
	b, err := storeMocksBody(req)
	require.NoError(t, err)
	return b
}

// TestAZstdDecoderReadsTheNextStreamAfterOneItRefused: a decoder goes back to
// the pool whatever its request read, so after a request whose stream it
// refused (a window above the limit) and one it left part read, the next
// request's stream reads whole.
func TestAZstdDecoderReadsTheNextStreamAfterOneItRefused(t *testing.T) {
	refused := zstdRequestBody(t, zstdStream(t, 4*models.MockStreamZstdWindow, mockNames(300)))
	_, err := io.ReadAll(refused)
	require.Error(t, err)
	require.NoError(t, refused.Close())
	partRead := zstdRequestBody(t, zstdStream(t, models.MockStreamZstdWindow, mockNames(300)))
	_, err = io.ReadFull(partRead, make([]byte, 100))
	require.NoError(t, err)
	require.NoError(t, partRead.Close())

	names := mockNames(300)
	var raw bytes.Buffer
	mockStream(t, &raw, names)
	next := zstdRequestBody(t, zstdStream(t, models.MockStreamZstdWindow, names))
	got, err := io.ReadAll(next)
	require.NoError(t, err)
	require.NoError(t, next.Close())
	require.Equal(t, raw.Bytes(), got)
}

// TestAPooledZstdDecoderHoldsNoRequest: closing a zstd body puts its decoder
// back holding no part of the request it read, and only once.
func TestAPooledZstdDecoderHoldsNoRequest(t *testing.T) {
	type requestBody struct{ io.Reader }
	collected := make(chan struct{})
	b := func() *zstdBody {
		rb := &requestBody{zstdStream(t, models.MockStreamZstdWindow, mockNames(3))}
		runtime.SetFinalizer(rb, func(*requestBody) { close(collected) })
		return zstdRequestBody(t, rb).(*zstdBody)
	}()
	d := b.d // the pool's decoder, built as storeMocksBody builds one
	_, err := io.Copy(io.Discard, b)
	require.NoError(t, err)
	require.NoError(t, b.Close())
	require.NoError(t, b.Close(), "a second Close puts nothing back")
	require.Nil(t, b.d)
	// The decoder is the next request's now: a read is an error, not that
	// request's bytes or a nil dereference.
	_, err = b.Read(make([]byte, 8))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	deadline := time.After(10 * time.Second)
	for done := false; !done; {
		runtime.GC()
		select {
		case <-collected:
			done = true
		case <-deadline:
			t.Fatal("the pooled decoder still holds the request it read")
		case <-time.After(10 * time.Millisecond):
		}
	}
	runtime.KeepAlive(d)
}
