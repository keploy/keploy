package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/hooks/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func zstdFrameWithWindow(t *testing.T, window int, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(window))
	require.NoError(t, err)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// TestZstdEndToEndRecordReplayAndCompare exercises the full record -> replay ->
// compare loop against a live HTTP server returning Content-Encoding: zstd,
// plus an undecodable >8 MiB window zstd response preserved byte-exact.
func TestZstdEndToEndRecordReplayAndCompare(t *testing.T) {
	t.Run("ZstdJSONRecordReplayMatchAndDiff", func(t *testing.T) {
		var variant atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			body := `{"ok":true,"items":["a","b"]}`
			if variant.Load() == 1 {
				body = `{"ok":true,"items":["a","CHANGED"]}`
			}
			enc, err := pkg.Compress(zap.NewNop(), "zstd", []byte(body))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(enc)
		}))
		defer srv.Close()

		// Record via conn.Capture from a real HTTP round-trip with auto-decompression disabled.
		client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/page", nil)
		require.NoError(t, err)
		req.Header.Set("Accept-Encoding", "zstd")
		liveResp, err := client.Do(req)
		require.NoError(t, err)
		defer liveResp.Body.Close()
		rawWire, err := io.ReadAll(liveResp.Body)
		require.NoError(t, err)

		tcChan := make(chan *models.TestCase, 1)
		recReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/page", nil)
		recReq.Header.Set("Accept-Encoding", "zstd")
		recResp := &http.Response{
			StatusCode: liveResp.StatusCode,
			Header:     liveResp.Header.Clone(),
			Body:       io.NopCloser(bytes.NewReader(rawWire)),
		}
		conn.Capture(context.Background(), zap.NewNop(), tcChan, recReq, recResp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 0)
		tc := <-tcChan
		require.False(t, tc.HTTPResp.BodyUndecoded)
		require.Equal(t, `{"ok":true,"items":["a","b"]}`, tc.HTTPResp.Body)

		// Replay & compare: matching response passes.
		actual, err := pkg.SimulateHTTP(context.Background(), tc, "ts-zstd", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		pass, res := Match(tc, actual, nil, false, false, zap.NewNop(), false)
		assert.True(t, pass, "matching zstd JSON replay must pass: %+v", res)
		assert.Equal(t, models.JSON, res.BodyResult[0].Type)

		// Replay & compare: mutated response fails cleanly with JSON diff (no U+FFFD).
		variant.Store(1)
		actualDiff, err := pkg.SimulateHTTP(context.Background(), tc, "ts-zstd", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		passDiff, resDiff := Match(tc, actualDiff, nil, false, false, zap.NewNop(), false)
		assert.False(t, passDiff, "mutated zstd JSON response must fail")
		assert.NotContains(t, resDiff.BodyResult[0].Expected, "\ufffd")
		assert.NotContains(t, resDiff.BodyResult[0].Actual, "\ufffd")
	})

	t.Run("UndecodableOverWindowZstdMatchesByteExact", func(t *testing.T) {
		wideA := zstdFrameWithWindow(t, 2*pkg.ZstdHTTPMaxWindow, bytes.Repeat([]byte("A"), 256*1024))
		wideB := zstdFrameWithWindow(t, 2*pkg.ZstdHTTPMaxWindow, bytes.Repeat([]byte("B"), 256*1024))
		var flip atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "zstd")
			if flip.Load() == 1 {
				_, _ = w.Write(wideB)
				return
			}
			_, _ = w.Write(wideA)
		}))
		defer srv.Close()

		client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
		liveReq, err := http.NewRequest(http.MethodGet, srv.URL+"/wide", nil)
		require.NoError(t, err)
		liveReq.Header.Set("Accept-Encoding", "zstd")
		liveResp, err := client.Do(liveReq)
		require.NoError(t, err)
		defer liveResp.Body.Close()
		rawWire, err := io.ReadAll(liveResp.Body)
		require.NoError(t, err)

		tcChan := make(chan *models.TestCase, 1)
		recReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/wide", nil)
		recReq.Header.Set("Accept-Encoding", "zstd")
		recResp := &http.Response{
			StatusCode: liveResp.StatusCode,
			Header:     liveResp.Header.Clone(),
			Body:       io.NopCloser(bytes.NewReader(rawWire)),
		}
		conn.Capture(context.Background(), zap.NewNop(), tcChan, recReq, recResp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 0)
		tc := <-tcChan
		require.True(t, tc.HTTPResp.BodyUndecoded)
		require.Empty(t, tc.HTTPResp.Body)
		require.Equal(t, models.BinaryBytes(wideA), tc.HTTPResp.BodyRaw)

		// Matching raw bytes pass; report JSON has zero U+FFFD.
		actSame, err := pkg.SimulateHTTP(context.Background(), tc, "ts-wide", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		pass, res := Match(tc, actSame, nil, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
		assert.True(t, pass)
		assert.Equal(t, models.Binary, res.BodyResult[0].Type)
		jb, err := json.Marshal(res)
		require.NoError(t, err)
		assert.NotContains(t, string(jb), "\ufffd")

		// Different raw bytes fail with High risk, SchemaBroken, and non-empty diff.
		flip.Store(1)
		actDiff, err := pkg.SimulateHTTP(context.Background(), tc, "ts-wide", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		var diffConsole bytes.Buffer
		passDiff, resDiff := Match(tc, actDiff, nil, false, false, zap.NewNop(), true, WithAutoHeaderNoise(true), WithConsole(&diffConsole))
		assert.False(t, passDiff)
		assert.Equal(t, models.High, resDiff.FailureInfo.Risk)
		assert.NotEmpty(t, diffConsole.String(), "failed undecoded comparison must emit console diff")
		assert.NotContains(t, diffConsole.String(), "\ufffd")

		// Decoded vs undecoded must never falsely pass even if bytes happen to match.
		decodedResp := &models.HTTPResp{
			StatusCode: tc.HTTPResp.StatusCode,
			Header:     tc.HTTPResp.Header,
			Body:       string(wideA),
		}
		passMixed, _ := Match(tc, decodedResp, nil, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
		assert.False(t, passMixed, "BodyUndecoded true vs false must fail")
	})
}
