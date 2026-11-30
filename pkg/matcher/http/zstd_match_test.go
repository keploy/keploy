package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	yamlPkg "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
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
		defer func() { _ = liveResp.Body.Close() }()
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
		defer func() { _ = liveResp.Body.Close() }()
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

// TestLegacyRawZstdYAMLTestCasePassesAgainstSameApp verifies B2 for test cases:
// an existing YAML test case recorded by an older Keploy with raw zstd bytes
// stored in HTTPReq.Body / HTTPResp.Body (via !!binary) loads cleanly via
// testdb.Decode and passes replay against the same zstd-speaking app.
func TestLegacyRawZstdYAMLTestCasePassesAgainstSameApp(t *testing.T) {
	wantReq := `{"query":"legacy-zstd"}`
	wantResp := `{"ok":true,"ts":"2026-11-30T18:00:00Z"}`
	reqWire := zstdFrameWithWindow(t, pkg.ZstdHTTPMaxWindow, []byte(wantReq))
	respWire := zstdFrameWithWindow(t, pkg.ZstdHTTPMaxWindow, []byte(wantResp))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "zstd", r.Header.Get("Content-Encoding"))
		rawReq, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		decReq, err := pkg.Decompress(zap.NewNop(), "zstd", rawReq, pkg.MaxDecompressedSize)
		require.NoError(t, err)
		require.Equal(t, wantReq, string(decReq), "legacy raw-zstd test request must be sent once-encoded")

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "zstd")
		liveResp, err := pkg.Compress(zap.NewNop(), "zstd", []byte(`{"ok":true,"ts":"2026-11-30T19:00:00Z"}`))
		require.NoError(t, err)
		_, _ = w.Write(liveResp)
	}))
	defer srv.Close()

	// Construct a YAML test case as an older Keploy wrote it (raw zstd bytes in Body).
	legacyTC := models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "test-legacy-zstd",
		HTTPReq: models.HTTPReq{
			Method: models.Method("POST"),
			URL:    srv.URL + "/legacy",
			Header: map[string]string{
				"Content-Type":     "application/json",
				"Content-Encoding": "zstd",
				"Accept-Encoding":  "zstd",
			},
			Body: string(reqWire),
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type":     "application/json",
				"Content-Encoding": "zstd",
			},
			Body: string(respWire),
		},
	}
	doc, err := testdb.EncodeTestcase(legacyTC, zap.NewNop())
	require.NoError(t, err)
	yamlBytes, err := yamlLib.Marshal(doc)
	require.NoError(t, err)
	require.Contains(t, string(yamlBytes), "!!binary")

	var loadedDoc yamlPkg.NetworkTrafficDoc
	require.NoError(t, yamlLib.Unmarshal(yamlBytes, &loadedDoc))
	tc, err := testdb.Decode(&loadedDoc, zap.NewNop())
	require.NoError(t, err)
	assert.Equal(t, wantReq, tc.HTTPReq.Body)
	assert.Equal(t, wantResp, tc.HTTPResp.Body)
	assert.False(t, tc.HTTPReq.BodyUndecoded)
	assert.False(t, tc.HTTPResp.BodyUndecoded)

	actual, err := pkg.SimulateHTTP(context.Background(), tc, "ts-legacy-zstd", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
	require.NoError(t, err)
	pass, res := Match(tc, actual, map[string]map[string][]string{
		"body":   {"ts": {}},
		"header": {"Content-Length": {}, "Date": {}},
	}, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
	assert.True(t, pass, "legacy raw-zstd YAML test case must pass replay with JSON noise: %+v", res)
}

// TestLegacyUnsupportedEncodingTestCasesStillPass verifies B3: existing test
// cases recorded before this change under encodings Keploy does not decode
// (deflate binary, or misused Content-Encoding: UTF-8 on JSON with noise) kept
// BodyUndecoded=false in Body and must continue to pass against the same app.
func TestLegacyUnsupportedEncodingTestCasesStillPass(t *testing.T) {
	cases := []struct {
		name, enc, ctype string
		recBody          []byte
		liveBody         []byte
		noise            map[string]map[string][]string
	}{
		{
			name:     "deflate binary",
			enc:      "deflate",
			ctype:    "application/octet-stream",
			recBody:  []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80, 0xaa, 0xbb},
			liveBody: []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80, 0xaa, 0xbb},
			noise:    map[string]map[string][]string{"header": {"Content-Length": {}, "Date": {}}},
		},
		{
			name:     "misused Content-Encoding UTF-8 on JSON with noise",
			enc:      "UTF-8",
			ctype:    "application/json",
			recBody:  []byte(`{"ok":true,"req_id":"rec-1"}`),
			liveBody: []byte(`{"ok":true,"req_id":"live-2"}`),
			noise: map[string]map[string][]string{
				"body":   {"req_id": {}},
				"header": {"Content-Length": {}, "Date": {}},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.ctype)
				w.Header().Set("Content-Encoding", c.enc)
				_, _ = w.Write(c.liveBody)
			}))
			defer srv.Close()

			tc := &models.TestCase{
				Name: "legacy-" + c.enc,
				HTTPReq: models.HTTPReq{
					Method: models.Method("GET"),
					URL:    srv.URL + "/x",
					Header: map[string]string{},
				},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Content-Type":     c.ctype,
						"Content-Encoding": c.enc,
					},
					Body: string(c.recBody),
				},
			}
			actual, err := pkg.SimulateHTTP(context.Background(), tc, "ts-legacy-unsup", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
			require.NoError(t, err)
			assert.False(t, actual.BodyUndecoded, "legacy non-undecoded recording must keep Body text on unsupported encoding")
			pass, res := Match(tc, actual, c.noise, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
			assert.True(t, pass, "legacy %s recording must still pass: %+v", c.enc, res.BodyResult)
		})
	}
}

// TestNewRecordingMisusedEncodingHeaderKeepsNoise verifies B5: a brand-new
// recording via conn.Capture of JSON sent under a misused Content-Encoding
// (UTF-8 / none) stays valid text (BodyUndecoded=false) so JSON comparison and
// body noise still apply against the same app, while non-UTF-8 unsupported
// encodings (deflate) are preserved byte-exact as binary (BodyUndecoded=true).
func TestNewRecordingMisusedEncodingHeaderKeepsNoise(t *testing.T) {
	for _, enc := range []string{"UTF-8", "none"} {
		t.Run(enc, func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := n.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", enc)
				_, _ = fmt.Fprintf(w, `{"ok":true,"id":"call-%d"}`, call)
			}))
			defer srv.Close()

			tcChan := make(chan *models.TestCase, 1)
			recReq, err := http.NewRequest(http.MethodGet, srv.URL+"/x", nil)
			require.NoError(t, err)
			h := http.Header{}
			h.Set("Content-Type", "application/json")
			h.Set("Content-Encoding", enc)
			recResp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     h,
				Body:       io.NopCloser(bytes.NewReader([]byte(`{"ok":true,"id":"call-0"}`))),
			}
			conn.Capture(context.Background(), zap.NewNop(), tcChan, recReq, recResp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 0)
			tc := <-tcChan
			require.False(t, tc.HTTPResp.BodyUndecoded, "valid UTF-8 JSON under %q must stay text", enc)
			require.Empty(t, tc.HTTPResp.BodyRaw)
			require.Equal(t, `{"ok":true,"id":"call-0"}`, tc.HTTPResp.Body)

			actual, err := pkg.SimulateHTTP(context.Background(), tc, "ts-newrec", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
			require.NoError(t, err)
			assert.False(t, actual.BodyUndecoded)

			noise := map[string]map[string][]string{
				"body":   {"id": {}},
				"header": {"Content-Length": {}, "Date": {}},
			}
			pass, res := Match(tc, actual, noise, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
			assert.True(t, pass, "new %q recording with body noise on id must pass: %+v", enc, res.BodyResult)
			require.NotEmpty(t, res.BodyResult)
			assert.True(t, res.BodyResult[0].Normal)
			assert.Equal(t, models.JSON, res.BodyResult[0].Type)
		})
	}

	t.Run("deflate non-UTF-8 binary stays undecoded", func(t *testing.T) {
		deflateRaw := []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80, 0xaa, 0xbb}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(deflateRaw)
		}))
		defer srv.Close()

		tcChan := make(chan *models.TestCase, 1)
		recReq, err := http.NewRequest(http.MethodGet, srv.URL+"/deflate", nil)
		require.NoError(t, err)
		h := http.Header{}
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Encoding", "deflate")
		recResp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(bytes.NewReader(deflateRaw)),
		}
		conn.Capture(context.Background(), zap.NewNop(), tcChan, recReq, recResp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 0)
		tc := <-tcChan
		require.True(t, tc.HTTPResp.BodyUndecoded)
		require.Empty(t, tc.HTTPResp.Body)
		require.Equal(t, models.BinaryBytes(deflateRaw), tc.HTTPResp.BodyRaw)

		actual, err := pkg.SimulateHTTP(context.Background(), tc, "ts-newrec-deflate", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
		require.NoError(t, err)
		assert.True(t, actual.BodyUndecoded)
		assert.Equal(t, models.BinaryBytes(deflateRaw), actual.BodyRaw)

		pass, res := Match(tc, actual, map[string]map[string][]string{"header": {"Content-Length": {}, "Date": {}}}, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
		assert.True(t, pass, "new deflate binary recording must match byte-exact: %+v", res.BodyResult)
		require.NotEmpty(t, res.BodyResult)
		assert.True(t, res.BodyResult[0].Normal)
		assert.Equal(t, models.Binary, res.BodyResult[0].Type)
	})
}
