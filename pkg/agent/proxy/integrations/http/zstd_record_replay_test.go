package http

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	yamlLib "gopkg.in/yaml.v3"
)

func zstdCompressTest(t *testing.T, window int, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(window))
	require.NoError(t, err)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestRecordV2_And_Replay_Zstd(t *testing.T) {
	t.Parallel()

	t.Run("WholeZstdResponseRecordedAndReEncodedSymmetrically", func(t *testing.T) {
		wantJSON := `{"catalog":"widgets","count":42}`
		wireZstd := zstdCompressTest(t, pkg.ZstdHTTPMaxWindow, []byte(wantJSON))
		reqRaw := []byte("GET /catalog HTTP/1.1\r\nHost: api.example\r\nAccept-Encoding: zstd\r\n\r\n")
		respRaw := append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Encoding: zstd\r\nContent-Length: %d\r\n\r\n", len(wireZstd))), wireZstd...)

		h := &HTTP{Logger: zap.NewNop()}
		mock, err := h.buildHTTPMock(context.Background(), &FinalHTTP{Req: reqRaw, Resp: respRaw}, 80, "conn-1", models.OutgoingOptions{})
		require.NoError(t, err)
		require.NotNil(t, mock)
		assert.False(t, mock.Spec.HTTPResp.BodyUndecoded)
		assert.Equal(t, wantJSON, mock.Spec.HTTPResp.Body)
		assert.NotContains(t, mock.Spec.Metadata, models.MetadataBodyUndecoded)

		// Replay via encodeAnswer must re-compress symmetrically with updated Content-Length.
		replayed, err := h.encodeRecordedAnswer(mock)
		require.NoError(t, err)
		parsed, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(replayed)), nil)
		require.NoError(t, err)
		defer parsed.Body.Close()
		assert.Equal(t, "zstd", parsed.Header.Get("Content-Encoding"))
		replayedWire, err := io.ReadAll(parsed.Body)
		require.NoError(t, err)
		assert.Equal(t, strconv.Itoa(len(replayedWire)), parsed.Header.Get("Content-Length"))
		decoded, err := pkg.Decompress(zap.NewNop(), "zstd", replayedWire, pkg.MaxDecompressedSize)
		require.NoError(t, err)
		assert.Equal(t, wantJSON, string(decoded))
	})

	t.Run("PartialReadZstdCuts", func(t *testing.T) {
		text := strings.Repeat("keploy records zstd partial reads cleanly. ", 600)
		z := zstdCompressTest(t, 64<<10, []byte(text))
		head := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Encoding: zstd\r\nContent-Length: %d\r\n\r\n", len(z))

		// Mid-body cut decodes a valid leading prefix.
		m, err := recordOne(t, clientClosed, append([]byte(head), z[:len(z)/2]...))
		require.NoError(t, err)
		require.NotNil(t, m)
		assert.False(t, m.Spec.HTTPResp.BodyUndecoded)
		assert.True(t, strings.HasPrefix(text, m.Spec.HTTPResp.Body), "decoded prefix must match start of original body")

		// Header / magic cuts (0, 2, 4 bytes) decode to empty without error or corruption.
		for _, cut := range []int{0, 2, 4} {
			m, err := recordOne(t, clientClosed, append([]byte(head), z[:cut]...))
			require.NoError(t, err, "cut=%d", cut)
			require.NotNil(t, m, "cut=%d", cut)
			assert.False(t, m.Spec.HTTPResp.BodyUndecoded, "cut=%d", cut)
			assert.Empty(t, m.Spec.HTTPResp.Body, "cut=%d", cut)
		}
	})

	t.Run("ChunkedZstdEncodeParts", func(t *testing.T) {
		body := `{"event":1}` + "\n" + `{"event":2}` + "\n"
		writes := []models.HTTPAnswerWrite{
			{Offset: 12, TS: time.Unix(1, 0)},
			{Offset: len(body), TS: time.Unix(2, 0)},
		}
		parts, wire, err := encodeParts("zstd", body, writes)
		require.NoError(t, err)
		require.Len(t, parts, 2)
		decoded, err := pkg.Decompress(zap.NewNop(), "zstd", wire, pkg.MaxDecompressedSize)
		require.NoError(t, err)
		assert.Equal(t, body, string(decoded))
	})
}

func TestRecordV2_And_Replay_UndecodableBodyPreservedByteExact(t *testing.T) {
	t.Parallel()

	wideZstd := zstdCompressTest(t, 2*pkg.ZstdHTTPMaxWindow, bytes.Repeat([]byte("zstd-wide-frame-"), 16*1024))
	corruptZstd := []byte{0x28, 0xb5, 0x2f, 0xfd, 0xff, 0xfe, 0x00, 0x80, 0xc3, 0x28}
	corruptGzip := []byte{0x1f, 0x8b, 0x08, 0xff, 0xfe, 0x00, 0x80}
	deflateRaw := []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80, 0xaa, 0xbb}

	cases := []struct {
		name       string
		encoding   string
		wire       []byte
		wantReason string
	}{
		{"zstd window > 8 MiB", "zstd", wideZstd, "window_exceeded"},
		{"corrupt zstd", "zstd", corruptZstd, "decode_failed"},
		{"corrupt gzip", "gzip", corruptGzip, "decode_failed"},
		{"unsupported deflate", "deflate", deflateRaw, "unsupported_encoding"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			h := &HTTP{Logger: zap.New(core)}

			reqRaw := []byte("GET /raw HTTP/1.1\r\nHost: api.example\r\n\r\n")
			respRaw := append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n", tc.encoding, len(tc.wire))), tc.wire...)

			mock, err := h.buildHTTPMock(context.Background(), &FinalHTTP{Req: reqRaw, Resp: respRaw}, 80, "conn-u", models.OutgoingOptions{})
			require.NoError(t, err)
			require.NotNil(t, mock)

			// 1. Never stored as text; exact raw bytes in BodyRaw + mock flagged + WARN logged.
			assert.Empty(t, mock.Spec.HTTPResp.Body)
			assert.True(t, mock.Spec.HTTPResp.BodyUndecoded)
			assert.Equal(t, models.BinaryBytes(tc.wire), mock.Spec.HTTPResp.BodyRaw)
			assert.Equal(t, "true", mock.Spec.Metadata[models.MetadataBodyUndecoded])
			assert.Equal(t, tc.wantReason, mock.Spec.Metadata[models.MetadataBodyDecodeError])
			assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())

			// 2. YAML storage preserves byte-exact losslessly with zero U+FFFD.
			yamlDoc, err := mockdb.EncodeMock(mock, zap.NewNop())
			require.NoError(t, err)
			yamlBytes, err := yamlLib.Marshal(yamlDoc)
			require.NoError(t, err)
			assert.NotContains(t, string(yamlBytes), "\ufffd")
			assert.Contains(t, string(yamlBytes), "body_raw:")
			var rtYAMLDoc yamlLib.Node
			require.NoError(t, yamlLib.Unmarshal(yamlBytes, &rtYAMLDoc))
			var httpSpec models.HTTPSchema
			require.NoError(t, yamlDoc.Spec.Decode(&httpSpec))
			assert.Empty(t, httpSpec.Response.Body)
			assert.True(t, httpSpec.Response.BodyUndecoded)
			assert.Equal(t, models.BinaryBytes(tc.wire), httpSpec.Response.BodyRaw)

			// 3. JSON storage preserves byte-exact with zero U+FFFD (does NOT refuse!).
			jsonDoc, handled, err := mockdb.EncodeMockJSON(mock, zap.NewNop())
			require.NoError(t, err)
			require.True(t, handled)
			jb, err := json.Marshal(jsonDoc)
			require.NoError(t, err)
			assert.NotContains(t, string(jb), "\ufffd")
			var jsonSpec models.HTTPSchema
			require.NoError(t, json.Unmarshal(jsonDoc.Spec, &jsonSpec))
			assert.Empty(t, jsonSpec.Response.Body)
			assert.True(t, jsonSpec.Response.BodyUndecoded)
			assert.Equal(t, models.BinaryBytes(tc.wire), jsonSpec.Response.BodyRaw)

			// 4. Replay via encodeAnswer serves the exact wire bytes verbatim (no double-compression).
			replayed, err := h.encodeRecordedAnswer(mock)
			require.NoError(t, err)
			parsed, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(replayed)), nil)
			require.NoError(t, err)
			defer parsed.Body.Close()
			gotWire, err := io.ReadAll(parsed.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.wire, gotWire, "replayed bytes must match recorded wire bytes verbatim")
			assert.Equal(t, strconv.Itoa(len(tc.wire)), parsed.Header.Get("Content-Length"))

			// 5. FaultStoppedReading on an undecodable mock slices BodyRaw cleanly without failing.
			if len(tc.wire) >= 4 {
				held := &models.Fault{Kind: models.FaultStoppedReading, AfterHead: true, BodyBytes: 4, ContentLength: int64(len(tc.wire))}
				heldWire, err := h.encodeAnswer(mock, nil, held)
				require.NoError(t, err)
				assert.True(t, bytes.HasSuffix(heldWire, tc.wire[:4]), "held undecodable answer must end with first 4 raw bytes")
			}
		})
	}
}
