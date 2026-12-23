package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	yamlLib "gopkg.in/yaml.v3"
)

func zstdPayloadWithWindow(t *testing.T, window int, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(window))
	require.NoError(t, err)
	_, err = zw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestCapture_ZstdRequestAndResponse(t *testing.T) {
	reqJSON := `{"filter":"active"}`
	respJSON := `{"result":"ok","count":4}`

	reqCompressed, err := pkg.Compress(zap.NewNop(), "zstd", []byte(reqJSON))
	require.NoError(t, err)
	respCompressed, err := pkg.Compress(zap.NewNop(), "zstd", []byte(respJSON))
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/api/items", bytes.NewReader(reqCompressed))
	require.NoError(t, err)
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", "application/json")

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Encoding": {"zstd"},
			"Content-Type":     {"application/json"},
		},
		Body: &trackCloser{Reader: bytes.NewReader(respCompressed)},
	}

	tcChan := make(chan *models.TestCase, 1)
	Capture(context.Background(), zap.NewNop(), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 8080)

	var tc *models.TestCase
	select {
	case tc = <-tcChan:
	default:
		t.Fatal("expected captured test case")
	}
	assert.False(t, tc.HTTPReq.BodyUndecoded)
	assert.Equal(t, reqJSON, tc.HTTPReq.Body)
	assert.False(t, tc.HTTPResp.BodyUndecoded)
	assert.Equal(t, respJSON, tc.HTTPResp.Body)
	assert.True(t, utf8.ValidString(tc.HTTPResp.Body))
	assert.NotContains(t, tc.HTTPResp.Body, "\ufffd")
}

func TestCapture_ZstdBombDropped(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	bomb := zstdPayloadWithWindow(t, 64<<10, make([]byte, MaxTestCaseSize+1))

	req, err := http.NewRequest(http.MethodGet, "http://localhost:8080/bomb", nil)
	require.NoError(t, err)
	body := &trackCloser{Reader: bytes.NewReader(bomb)}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Encoding": {"zstd"}},
		Body:       body,
	}

	tcChan := make(chan *models.TestCase, 1)
	Capture(context.Background(), zap.New(core), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 8080)

	select {
	case tc := <-tcChan:
		t.Fatalf("expected zstd bomb to be dropped, got %q", tc.Name)
	default:
	}
	assert.True(t, body.closed)
	assert.Equal(t, 1, logs.FilterMessageSnippet("exceeds 5MB limit").Len())
}

func TestCapture_UndecodableBodyPreservedByteExact(t *testing.T) {
	wideZstd := zstdPayloadWithWindow(t, 2*pkg.ZstdHTTPMaxWindow, bytes.Repeat([]byte("x"), 256*1024))
	corruptGzip := []byte{0x1f, 0x8b, 0x08, 0xff, 0xfe, 0x00, 0x80}
	deflateRaw := []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80, 0xc3, 0x28}

	for _, c := range []struct {
		name     string
		encoding string
		raw      []byte
	}{
		{"zstd window > 8 MiB", "zstd", wideZstd},
		{"corrupt gzip", "gzip", corruptGzip},
		{"unsupported deflate", "deflate", deflateRaw},
	} {
		t.Run(c.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			req, err := http.NewRequest(http.MethodGet, "http://localhost:8080/raw", nil)
			require.NoError(t, err)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Encoding": {c.encoding}},
				Body:       &trackCloser{Reader: bytes.NewReader(c.raw)},
			}

			tcChan := make(chan *models.TestCase, 1)
			Capture(context.Background(), zap.New(core), tcChan, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, true, false, 8080)

			var tc *models.TestCase
			select {
			case tc = <-tcChan:
			default:
				t.Fatal("expected undecodable response to be preserved as binary, not dropped")
			}

			require.True(t, tc.HTTPResp.BodyUndecoded)
			assert.Empty(t, tc.HTTPResp.Body, "undecodable body must never be stored as text")
			assert.Equal(t, models.BinaryBytes(c.raw), tc.HTTPResp.BodyRaw)
			assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())

			// JSON storage round-trip must preserve raw bytes with zero U+FFFD.
			jsonDoc, err := testdb.EncodeTestcaseJSON(*tc, zap.NewNop())
			require.NoError(t, err)
			rawJSON, err := json.Marshal(jsonDoc)
			require.NoError(t, err)
			assert.False(t, strings.Contains(string(rawJSON), "\ufffd"), "JSON must not contain U+FFFD")
			var spec models.HTTPSchema
			require.NoError(t, json.Unmarshal(jsonDoc.Spec, &spec))
			assert.True(t, spec.Response.BodyUndecoded)
			assert.Empty(t, spec.Response.Body)
			assert.Equal(t, models.BinaryBytes(c.raw), spec.Response.BodyRaw)

			// YAML storage round-trip must preserve raw bytes losslessly with zero U+FFFD.
			yamlDoc, err := testdb.EncodeTestcase(*tc, zap.NewNop())
			require.NoError(t, err)
			yamlBytes, err := yamlLib.Marshal(yamlDoc)
			require.NoError(t, err)
			assert.NotContains(t, string(yamlBytes), "\ufffd")
			assert.Contains(t, string(yamlBytes), "body_raw:")
			var decodedSpec models.HTTPSchema
			require.NoError(t, yamlDoc.Spec.Decode(&decodedSpec))
			assert.True(t, decodedSpec.Response.BodyUndecoded)
			assert.Empty(t, decodedSpec.Response.Body)
			assert.Equal(t, models.BinaryBytes(c.raw), decodedSpec.Response.BodyRaw)
		})
	}
}
