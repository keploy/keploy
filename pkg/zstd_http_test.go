package pkg

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func zstdWithWindow(t *testing.T, window int, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(window))
	require.NoError(t, err)
	_, err = zw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestZstdDecompressAndCompressRoundTrip(t *testing.T) {
	logger := zap.NewNop()
	payload := []byte(`{"page":"home","items":[{"id":1,"name":"widget-a"},{"id":2,"name":"widget-b"}]}`)

	t.Run("RoundTripAndNormalization", func(t *testing.T) {
		for _, enc := range []string{"zstd", "ZSTD", " zstd ", "ZsTd"} {
			compressed, err := Compress(logger, enc, payload)
			require.NoError(t, err, "enc=%q", enc)
			assert.NotEqual(t, payload, compressed)
			// Verify standard zstd frame magic (0x28 0xB5 0x2F 0xFD).
			require.GreaterOrEqual(t, len(compressed), 4)
			assert.Equal(t, []byte{0x28, 0xb5, 0x2f, 0xfd}, compressed[:4])

			decoded, err := Decompress(logger, enc, compressed, MaxDecompressedSize)
			require.NoError(t, err, "enc=%q", enc)
			assert.Equal(t, payload, decoded)
			assert.True(t, utf8.Valid(decoded))
		}
	})

	t.Run("CompressWithoutEndIsDecodablePrefixWithoutEOF", func(t *testing.T) {
		part, err := CompressWithoutEnd(logger, "zstd", payload)
		require.NoError(t, err)
		zr, err := NewZstdHTTPReader(bytes.NewReader(part))
		require.NoError(t, err)
		defer zr.Close()
		out, readErr := io.ReadAll(zr)
		assert.Equal(t, payload, out)
		assert.ErrorIs(t, readErr, io.ErrUnexpectedEOF, "flushed non-final zstd stream must not terminate cleanly")
	})

	t.Run("DecompressReservingAccountingAndRefusal", func(t *testing.T) {
		compressed, err := Compress(logger, "zstd", payload)
		require.NoError(t, err)

		var held, peak int64
		reserve := func(n int64) bool {
			held += n
			if held > peak {
				peak = held
			}
			return true
		}
		decoded, err := DecompressReserving(logger, "zstd", compressed, MaxDecompressedSize, reserve)
		require.NoError(t, err)
		assert.Equal(t, payload, decoded)
		assert.Greater(t, peak, int64(cap(decoded)), "must reserve decoder state beyond output cap")
		assert.Equal(t, int64(cap(decoded)), held, "on success only returned slice capacity remains reserved")

		// Refusal leaves zero reserved.
		var refusedHeld int64
		_, err = DecompressReserving(logger, "zstd", compressed, MaxDecompressedSize, func(n int64) bool {
			if n > 0 {
				return false
			}
			refusedHeld += n
			return true
		})
		require.ErrorIs(t, err, ErrDecodeRefused)
		assert.Zero(t, refusedHeld)
	})

	t.Run("EmptyAndCorrupt", func(t *testing.T) {
		empty, err := Decompress(logger, "zstd", nil, MaxDecompressedSize)
		require.NoError(t, err)
		assert.Empty(t, empty)

		_, err = Decompress(logger, "zstd", []byte("not zstd"), MaxDecompressedSize)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrDecompressedTooLarge)
	})

	t.Run("BombAndLimitBoundary", func(t *testing.T) {
		const limit = 1024
		bomb := zstdWithWindow(t, 64<<10, make([]byte, 8*1024))
		_, err := Decompress(logger, "zstd", bomb, limit)
		require.ErrorIs(t, err, ErrDecompressedTooLarge)

		atLimit := zstdWithWindow(t, 64<<10, make([]byte, limit))
		out, err := Decompress(logger, "zstd", atLimit, limit)
		require.NoError(t, err)
		assert.Len(t, out, limit)

		overByOne := zstdWithWindow(t, 64<<10, make([]byte, limit+1))
		_, err = Decompress(logger, "zstd", overByOne, limit)
		require.ErrorIs(t, err, ErrDecompressedTooLarge)
	})

	t.Run("WindowCappedAt8MiB", func(t *testing.T) {
		// Multi-block payload (>128 KiB) so zstd writes a streaming frame header
		// with the encoder's configured WindowSize instead of a single-segment header.
		big := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB

		ok8MiB := zstdWithWindow(t, ZstdHTTPMaxWindow, big)
		out, err := Decompress(logger, "zstd", ok8MiB, MaxDecompressedSize)
		require.NoError(t, err)
		assert.Equal(t, big, out)

		tooWide16MiB := zstdWithWindow(t, 2*ZstdHTTPMaxWindow, big)
		_, err = Decompress(logger, "zstd", tooWide16MiB, MaxDecompressedSize)
		require.True(t, IsZstdWindowExceeded(err), "want window exceeded error, got %v", err)

		// Single-segment >8 MiB frame (EncodeAll) triggers ErrDecoderSizeExceeded,
		// which IsZstdWindowExceeded and DecodeHTTPBody must also classify as window_exceeded.
		zw, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(2*ZstdHTTPMaxWindow))
		require.NoError(t, err)
		singleSegWide := zw.EncodeAll(make([]byte, ZstdHTTPMaxWindow+1024), nil)
		require.NoError(t, zw.Close())
		_, err = Decompress(logger, "zstd", singleSegWide, MaxDecompressedSize)
		require.True(t, IsZstdWindowExceeded(err), "single-segment >8 MiB must trip IsZstdWindowExceeded, got %v", err)
		out, undecoded, reason, err := DecodeHTTPBody(logger, "zstd", singleSegWide, MaxDecompressedSize)
		require.NoError(t, err)
		require.True(t, undecoded)
		assert.Equal(t, "window_exceeded", reason)
		assert.Equal(t, singleSegWide, out)
	})
}

func TestDecodeHTTPBody_PreservesUndecodableAsBinaryWithWarn(t *testing.T) {
	big := bytes.Repeat([]byte("abcdefgh"), 32*1024) // 256 KiB
	tooWide := zstdWithWindow(t, 2*ZstdHTTPMaxWindow, big)
	corruptRaw := []byte{0x28, 0xb5, 0x2f, 0xfd, 0xff, 0xfe, 0x00, 0x80}
	deflateRaw := []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80}

	cases := []struct {
		name       string
		encoding   string
		raw        []byte
		wantReason string
	}{
		{"zstd window > 8 MiB", "zstd", tooWide, "window_exceeded"},
		{"corrupt zstd", "zstd", corruptRaw, "decode_failed"},
		{"corrupt gzip", "gzip", []byte{0x1f, 0x8b, 0xff, 0xfe}, "decode_failed"},
		{"unsupported deflate", "deflate", deflateRaw, "unsupported_encoding"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			logger := zap.New(core)

			out, undecoded, reason, err := DecodeHTTPBody(logger, tc.encoding, tc.raw, MaxDecompressedSize)
			require.NoError(t, err)
			require.True(t, undecoded)
			assert.Equal(t, tc.wantReason, reason)
			assert.Equal(t, tc.raw, out, "raw wire bytes must be preserved byte-exact")
			assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len(), "must log exactly one WARN")
		})
	}

	t.Run("UnsupportedEncodingValidUTF8StaysTextNoWarn", func(t *testing.T) {
		rawJSON := []byte(`{"ok":true,"id":"call-0"}`)
		for _, enc := range []string{"UTF-8", "none"} {
			t.Run(enc, func(t *testing.T) {
				core, logs := observer.New(zapcore.WarnLevel)
				logger := zap.New(core)

				out, undecoded, reason, err := DecodeHTTPBody(logger, enc, rawJSON, MaxDecompressedSize)
				require.NoError(t, err)
				assert.False(t, undecoded, "valid UTF-8 body under %q must stay text", enc)
				assert.Empty(t, reason)
				assert.Equal(t, rawJSON, out)
				assert.Zero(t, logs.FilterLevelExact(zapcore.WarnLevel).Len(), "valid UTF-8 body under %q must not log WARN", enc)
			})
		}
	})

	t.Run("BombStillErrors", func(t *testing.T) {
		bomb := zstdWithWindow(t, 64<<10, make([]byte, 8*1024))
		_, undecoded, _, err := DecodeHTTPBody(zap.NewNop(), "zstd", bomb, 1024)
		require.ErrorIs(t, err, ErrDecompressedTooLarge)
		assert.False(t, undecoded)
	})
}

func TestSimulateHTTP_ZstdBufferedStreamingAndUndecodable(t *testing.T) {
	wantJSON := `{"status":"ok","items":["alpha","beta"]}`
	wantReqJSON := `{"query":"zstd-req"}`
	widePayload := bytes.Repeat([]byte("w"), 256*1024)
	wideZstd := zstdWithWindow(t, 2*ZstdHTTPMaxWindow, widePayload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zstd":
			// Verify zstd request body was re-compressed symmetrically.
			if r.Header.Get("Content-Encoding") == "zstd" {
				zr, err := NewZstdHTTPReader(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				defer zr.Close()
				reqBytes, err := io.ReadAll(zr)
				if err != nil || string(reqBytes) != wantReqJSON {
					http.Error(w, "bad zstd req", http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			body, err := Compress(zap.NewNop(), "zstd", []byte(wantJSON))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(body)
		case "/zstd-stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "zstd")
			body, err := Compress(zap.NewNop(), "zstd", []byte("data: hello-zstd\n\n"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(body)
		case "/zstd-wide":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(wideZstd)
		}
	}))
	defer srv.Close()

	t.Run("BufferedZstdRoundTrip", func(t *testing.T) {
		tc := &models.TestCase{
			Name: "zstd-buffered",
			HTTPReq: models.HTTPReq{
				Method: models.Method("POST"),
				URL:    srv.URL + "/zstd",
				Header: map[string]string{
					"Accept-Encoding":  "zstd",
					"Content-Encoding": "zstd",
					"Content-Type":     "application/json",
				},
				Body: wantReqJSON,
			},
		}
		resp, err := SimulateHTTP(context.Background(), tc, "ts-1", zap.NewNop(), SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.False(t, resp.BodyUndecoded)
		assert.Equal(t, wantJSON, resp.Body)
		assert.NotContains(t, resp.Body, "\ufffd")
	})

	t.Run("StreamingZstdDecode", func(t *testing.T) {
		tc := &models.TestCase{
			Name: "zstd-stream",
			HTTPReq: models.HTTPReq{
				Method: models.Method("GET"),
				URL:    srv.URL + "/zstd-stream",
				Header: map[string]string{"Accept-Encoding": "zstd"},
			},
		}
		sresp, err := SimulateHTTPStreaming(context.Background(), tc, "ts-1", zap.NewNop(), SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		defer func() { _ = sresp.Reader.Close() }()
		got, err := io.ReadAll(sresp.Reader)
		require.NoError(t, err)
		assert.Equal(t, "data: hello-zstd\n\n", string(got))
	})

	t.Run("OverWindowZstdPreservedAsBinaryWithWarn", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		tc := &models.TestCase{
			Name: "zstd-wide",
			HTTPReq: models.HTTPReq{
				Method: models.Method("GET"),
				URL:    srv.URL + "/zstd-wide",
				Header: map[string]string{"Accept-Encoding": "zstd"},
			},
		}
		resp, err := SimulateHTTP(context.Background(), tc, "ts-1", zap.New(core), SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		assert.True(t, resp.BodyUndecoded)
		assert.Empty(t, resp.Body)
		assert.Equal(t, models.BinaryBytes(wideZstd), resp.BodyRaw)
		assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())

		// JSON marshaling must never substitute U+FFFD.
		jb, err := json.Marshal(resp)
		require.NoError(t, err)
		assert.False(t, strings.Contains(string(jb), "\ufffd"))
	})
}

func TestCompressParts_ZstdEncoderIsPooled(t *testing.T) {
	body := strings.Repeat(`{"k":"v"},`, 100)
	offsets := []int{len(body) / 2, len(body)}

	// Warm the shared zstdWriters pool once and verify output correctness.
	parts, wire, err := CompressParts("zstd", body, offsets)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	dec, err := Decompress(zap.NewNop(), "zstd", wire, MaxDecompressedSize)
	require.NoError(t, err)
	require.Equal(t, body, string(dec))

	if raceOn {
		t.Skip("under -race sync.Pool drops what it is given at random: allocated bytes per call are checked without -race")
	}

	// Re-warm immediately before measuring so Decompress above cannot have
	// triggered a GC that cleared the pool between warmup and the timed loop.
	if _, _, err := CompressParts("zstd", body, offsets); err != nil {
		t.Fatal(err)
	}

	// Warm calls must reuse the pooled encoder instead of allocating a fresh
	// 8 MiB zstd history (~17.7 MiB) on every call.
	const calls = 64
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range calls {
		if _, _, err := CompressParts("zstd", body, offsets); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	allocPerCall := (after.TotalAlloc - before.TotalAlloc) / calls
	t.Logf("warm CompressParts(zstd): %d bytes/call", allocPerCall)
	assert.Less(t, allocPerCall, uint64(1<<20), "warm CompressParts(zstd) should reuse pooled encoder (<1 MiB/call)")
}

func TestNormalizeLegacyZstdHTTPBody(t *testing.T) {
	wantJSON := `{"legacy":"raw-zstd"}`
	rawZstd, err := Compress(zap.NewNop(), "zstd", []byte(wantJSON))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(rawZstd), legacyZstdMagic))

	t.Run("decodes legacy raw zstd within window", func(t *testing.T) {
		resp := &models.HTTPResp{
			Header: map[string]string{"Content-Encoding": "zstd"},
			Body:   string(rawZstd),
		}
		NormalizeLegacyZstdResp(zap.NewNop(), resp)
		assert.False(t, resp.BodyUndecoded)
		assert.Empty(t, resp.BodyRaw)
		assert.Equal(t, wantJSON, resp.Body)
	})

	t.Run("moves legacy over-window raw zstd to BodyRaw as binary", func(t *testing.T) {
		wide := zstdWithWindow(t, 2*ZstdHTTPMaxWindow, bytes.Repeat([]byte("wide-legacy-"), 16*1024))
		core, logs := observer.New(zapcore.WarnLevel)
		resp := &models.HTTPResp{
			Header: map[string]string{"Content-Encoding": "zstd"},
			Body:   string(wide),
		}
		NormalizeLegacyZstdResp(zap.New(core), resp)
		assert.True(t, resp.BodyUndecoded)
		assert.Empty(t, resp.Body)
		assert.Equal(t, models.BinaryBytes(wide), resp.BodyRaw)
		assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())
	})

	t.Run("warns on legacy U+FFFD-corrupted JSON zstd body", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		resp := &models.HTTPResp{
			Header: map[string]string{"Content-Encoding": "zstd"},
			Body:   legacyZstdCorruptedText + "corrupt",
		}
		NormalizeLegacyZstdResp(zap.New(core), resp)
		assert.False(t, resp.BodyUndecoded)
		assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())
		assert.Contains(t, logs.All()[0].Message, "re-record")
	})

	t.Run("nil logger never panics", func(t *testing.T) {
		headers := map[string]string{"Content-Encoding": "zstd"}

		// Valid raw zstd body with nil logger.
		body := string(rawZstd)
		var bodyRaw models.BinaryBytes
		var undecoded bool
		require.NotPanics(t, func() {
			NormalizeLegacyZstdHTTPBody(nil, headers, &body, &bodyRaw, &undecoded)
		})
		assert.False(t, undecoded)
		assert.Empty(t, bodyRaw)
		assert.Equal(t, wantJSON, body)

		// Over-window raw zstd body with nil logger.
		wide := zstdWithWindow(t, 2*ZstdHTTPMaxWindow, bytes.Repeat([]byte("wide-nil-"), 16*1024))
		wideBody := string(wide)
		var wideRaw models.BinaryBytes
		var wideUndecoded bool
		require.NotPanics(t, func() {
			NormalizeLegacyZstdHTTPBody(nil, headers, &wideBody, &wideRaw, &wideUndecoded)
		})
		assert.True(t, wideUndecoded)
		assert.Empty(t, wideBody)
		assert.Equal(t, models.BinaryBytes(wide), wideRaw)

		// U+FFFD-corrupted legacy zstd body with nil logger.
		corruptBody := legacyZstdCorruptedText + "corrupt"
		var corruptRaw models.BinaryBytes
		var corruptUndecoded bool
		require.NotPanics(t, func() {
			NormalizeLegacyZstdHTTPBody(nil, headers, &corruptBody, &corruptRaw, &corruptUndecoded)
		})
		assert.False(t, corruptUndecoded)
		assert.Empty(t, corruptRaw)
	})
}
