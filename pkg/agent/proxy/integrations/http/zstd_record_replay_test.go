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
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	yamlPkg "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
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
		defer func() { _ = parsed.Body.Close() }()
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
			var rtYAMLDoc yamlPkg.NetworkTrafficDoc
			require.NoError(t, yamlLib.Unmarshal(yamlBytes, &rtYAMLDoc))
			var httpSpec models.HTTPSchema
			require.NoError(t, rtYAMLDoc.Spec.Decode(&httpSpec))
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
			defer func() { _ = parsed.Body.Close() }()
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

// TestLegacyRawZstdYAMLMockReplayedOnceEncoded verifies that an existing YAML
// mock recorded by an older Keploy (raw zstd bytes stored in Body via !!binary
// under Content-Encoding: zstd) is normalized on load and replayed once-encoded,
// never double-compressed as zstd(zstd(json)).
func TestLegacyRawZstdYAMLMockReplayedOnceEncoded(t *testing.T) {
	t.Parallel()

	wantJSON := `{"legacy":"zstd mock recorded by an older agent"}`
	wire := zstdCompressTest(t, pkg.ZstdHTTPMaxWindow, []byte(wantJSON))
	reqRaw := []byte("GET /legacy HTTP/1.1\r\nHost: api.example\r\n\r\n")
	respRaw := append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(wire))), wire...)

	h := &HTTP{Logger: zap.NewNop()}
	mock, err := h.buildHTTPMock(context.Background(), &FinalHTTP{Req: reqRaw, Resp: respRaw}, 80, "conn-l", models.OutgoingOptions{})
	require.NoError(t, err)
	mock.Spec.HTTPResp.Header["Content-Encoding"] = "zstd"
	require.Equal(t, string(wire), mock.Spec.HTTPResp.Body)
	require.False(t, mock.Spec.HTTPResp.BodyUndecoded)

	doc, err := mockdb.EncodeMock(mock, zap.NewNop())
	require.NoError(t, err)
	b, err := yamlLib.Marshal(doc)
	require.NoError(t, err)
	require.Contains(t, string(b), "!!binary")

	var back yamlPkg.NetworkTrafficDoc
	require.NoError(t, yamlLib.Unmarshal(b, &back))
	mocks, err := mockdb.DecodeMocks([]*yamlPkg.NetworkTrafficDoc{&back}, zap.NewNop())
	require.NoError(t, err)
	require.Len(t, mocks, 1)
	assert.Equal(t, wantJSON, mocks[0].Spec.HTTPResp.Body)
	assert.False(t, mocks[0].Spec.HTTPResp.BodyUndecoded)

	replayed, err := h.encodeRecordedAnswer(mocks[0])
	require.NoError(t, err)
	parsed, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(replayed)), nil)
	require.NoError(t, err)
	defer func() { _ = parsed.Body.Close() }()
	got, err := io.ReadAll(parsed.Body)
	require.NoError(t, err)
	dec, err := pkg.Decompress(zap.NewNop(), "zstd", got, pkg.MaxDecompressedSize)
	require.NoError(t, err)
	assert.Equal(t, wantJSON, string(dec), "legacy raw-zstd mock must be served once-encoded, not double-compressed")
}

// TestCorruptGzipRequestBodyRecordedAsBinaryIsServedAtReplay verifies that
// record stores a mock whose request body failed to decode (corrupt gzip) as
// binary (BodyRaw + BodyUndecoded), and replay's decodeHTTP keeps the same
// live request's raw bytes for matching so the recorded mock is served in both
// default and exact-serving modes.
func TestCorruptGzipRequestBodyRecordedAsBinaryIsServedAtReplay(t *testing.T) {
	corruptGzip := []byte{0x1f, 0x8b, 0x08, 0xff, 0xfe, 0x00, 0x80, 0xaa}
	reqRaw := append([]byte(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/octet-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(corruptGzip))), corruptGzip...)
	respRaw := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"ok\":true}")

	recH := &HTTP{Logger: zap.NewNop()}
	mock, err := recH.buildHTTPMock(context.Background(), &FinalHTTP{Req: reqRaw, Resp: respRaw}, 80, "conn-corrupt-req", models.OutgoingOptions{})
	require.NoError(t, err)
	require.NotNil(t, mock)
	require.True(t, mock.Spec.HTTPReq.BodyUndecoded)
	require.Equal(t, models.BinaryBytes(corruptGzip), mock.Spec.HTTPReq.BodyRaw)

	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			app, proxy := tcpPair(t)
			t.Cleanup(func() { _ = app.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			db := &mockMemDb{mocks: []*models.Mock{mock.DeepCopy()}, updateUnFilteredReturn: true}
			done := make(chan error, 1)
			go func() {
				done <- (&HTTP{Logger: zap.NewNop()}).decodeHTTP(ctx, reqRaw, proxy, nil, db, models.OutgoingOptions{})
				_ = proxy.Close()
			}()

			parsed, err := http.ReadResponse(bufio.NewReader(app), nil)
			require.NoError(t, err)
			defer func() { _ = parsed.Body.Close() }()
			body, err := io.ReadAll(parsed.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, parsed.StatusCode)
			assert.Equal(t, `{"ok":true}`, string(body))

			_ = app.Close()
			cancel()
			<-done
		})
	}

	// Under binary-body fallback, different non-UTF-8 binary raw bytes
	// serve with a notice when no exact binary match exists.
	t.Run("KEPLOY_PROVEN=1_different_raw_bytes_miss", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		otherCorrupt := []byte{0x1f, 0x8b, 0x08, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
		otherReqRaw := append([]byte(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/octet-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(otherCorrupt))), otherCorrupt...)
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		db := &mockMemDb{mocks: []*models.Mock{mock.DeepCopy()}, updateUnFilteredReturn: true}
		done := make(chan error, 1)
		go func() {
			done <- (&HTTP{Logger: zap.NewNop()}).decodeHTTP(ctx, otherReqRaw, proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
		}()

		parsed, err := http.ReadResponse(bufio.NewReader(app), nil)
		require.NoError(t, err)
		defer func() { _ = parsed.Body.Close() }()
		_, _ = io.ReadAll(parsed.Body)
		assert.Equal(t, http.StatusOK, parsed.StatusCode)

		_ = app.Close()
		cancel()
		<-done
	})
}

// TestMisusedContentEncodingUTF8JSONMockMatchesWithRequestBodyNoise verifies
// that valid UTF-8 JSON sent under a misused Content-Encoding (UTF-8 / none)
// stays text in both buildHTTPMock and decompressReadInPart (no WARN), so
// request-body noise (globalNoise and learned ReqBodyNoise) continues to apply
// in both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1, while non-UTF-8 deflate bytes
// remain binary (undecoded=true).
func TestMisusedContentEncodingUTF8JSONMockMatchesWithRequestBodyNoise(t *testing.T) {
	sendReq := func(t *testing.T, h *HTTP, db integrations.MockMemDb, opts models.OutgoingOptions, reqRaw []byte) (int, string) {
		t.Helper()
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- h.decodeHTTP(ctx, reqRaw, proxy, nil, db, opts)
			_ = proxy.Close()
		}()

		parsed, err := http.ReadResponse(bufio.NewReader(app), nil)
		require.NoError(t, err)
		defer func() { _ = parsed.Body.Close() }()
		body, err := io.ReadAll(parsed.Body)
		require.NoError(t, err)

		_ = app.Close()
		cancel()
		<-done
		return parsed.StatusCode, string(body)
	}

	deflateRaw := []byte{0x78, 0x9c, 0xff, 0xfe, 0x00, 0x80, 0xaa, 0xbb}
	outDeflate, undecDeflate, reasonDeflate, err := decompressReadInPart("deflate", deflateRaw, pkg.MaxDecompressedSize)
	require.NoError(t, err)
	assert.True(t, undecDeflate, "non-UTF-8 deflate partial read must stay binary")
	assert.Equal(t, "unsupported_encoding", reasonDeflate)
	assert.Equal(t, deflateRaw, outDeflate)

	for _, enc := range []string{"UTF-8", "none"} {
		t.Run(enc, func(t *testing.T) {
			recBodyA := `{"ok":true,"id":"req-1"}`
			recBodyB := `{"ok":false,"id":"req-2"}`
			liveBody := `{"ok":true,"id":"req-2"}`

			// Verify decompressReadInPart keeps valid UTF-8 JSON as text.
			partOut, partUndec, partReason, err := decompressReadInPart(enc, []byte(recBodyA), pkg.MaxDecompressedSize)
			require.NoError(t, err)
			assert.False(t, partUndec, "decompressReadInPart(%q) on valid UTF-8 must stay text", enc)
			assert.Empty(t, partReason)
			assert.Equal(t, []byte(recBodyA), partOut)

			// Verify buildHTTPMock keeps valid UTF-8 JSON as text with zero WARNs.
			core, logs := observer.New(zapcore.WarnLevel)
			recH := &HTTP{Logger: zap.New(core)}
			buildMock := func(name, reqJSON, respJSON string) *models.Mock {
				reqRaw := []byte(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/json\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n%s", enc, len(reqJSON), reqJSON))
				respRaw := []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(respJSON), respJSON))
				m, err := recH.buildHTTPMock(context.Background(), &FinalHTTP{Req: reqRaw, Resp: respRaw}, 80, "conn-"+name, models.OutgoingOptions{})
				require.NoError(t, err)
				require.NotNil(t, m)
				m.Name = name
				return m
			}

			mockA := buildMock("mock-a", recBodyA, `{"matched":"A"}`)
			mockB := buildMock("mock-b", recBodyB, `{"matched":"B"}`)
			require.False(t, mockA.Spec.HTTPReq.BodyUndecoded)
			require.Empty(t, mockA.Spec.HTTPReq.BodyRaw)
			require.Equal(t, recBodyA, mockA.Spec.HTTPReq.Body)
			assert.Zero(t, logs.FilterLevelExact(zapcore.WarnLevel).Len(), "recording valid UTF-8 under %q must not log WARN", enc)

			liveReqRaw := []byte(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/json\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n%s", enc, len(liveBody), liveBody))

			// Replay with declared global request-body noise in both KEPLOY_PROVEN=0 and =1.
			for _, proven := range []string{"0", "1"} {
				t.Run("globalNoise/KEPLOY_PROVEN="+proven, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					opts := models.OutgoingOptions{
						NoiseConfig: map[string]map[string][]string{
							"requestbody": {"id": {}},
						},
					}
					db := &mockMemDb{
						mocks:                  []*models.Mock{mockB.DeepCopy(), mockA.DeepCopy()},
						updateUnFilteredReturn: true,
					}
					status, body := sendReq(t, &HTTP{Logger: zap.NewNop()}, db, opts, liveReqRaw)
					assert.Equal(t, http.StatusOK, status)
					assert.Equal(t, `{"matched":"A"}`, body)
				})
			}

			// Replay with learned ReqBodyNoise on mockA under KEPLOY_PROVEN=1.
			t.Run("ReqBodyNoise/KEPLOY_PROVEN=1", func(t *testing.T) {
				t.Setenv(provenswitch.Env, "1")
				mA := mockA.DeepCopy()
				mA.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
				mB := mockB.DeepCopy()
				db := &mockMemDb{
					mocks:                  []*models.Mock{mB, mA},
					updateUnFilteredReturn: true,
				}
				status, body := sendReq(t, &HTTP{Logger: zap.NewNop()}, db, models.OutgoingOptions{}, liveReqRaw)
				assert.Equal(t, http.StatusOK, status)
				assert.Equal(t, `{"matched":"A"}`, body)
			})
		})
	}
}

// TestUndecodedBodyRaw_RecordedBodyPlainPrintAndStrictOwnedIndex verifies that
// recordedBody/recordedParts and plainPrint read BodyRaw for undecoded mocks,
// and that a multi-mock strict/owned body index under KEPLOY_PROVEN=1 files and
// serves the exact matching corrupt-gzip mock while rejecting mismatched raw
// bytes.
func TestUndecodedBodyRaw_RecordedBodyPlainPrintAndStrictOwnedIndex(t *testing.T) {
	makeCorruptGzip := func(slot byte) []byte {
		return []byte{0x1f, 0x8b, 0x08, 0xff, 0xfe, 0x00, 0x80, slot}
	}
	makeReqRaw := func(payload []byte) []byte {
		return append([]byte(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/octet-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(payload))), payload...)
	}

	const numMocks = 12
	recH := &HTTP{Logger: zap.NewNop()}
	baseMocks := make([]*models.Mock, numMocks)
	for i := range numMocks {
		payload := makeCorruptGzip(byte(i + 1))
		respJSON := fmt.Sprintf(`{"slot":%d}`, i)
		respRaw := []byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(respJSON), respJSON))
		m, err := recH.buildHTTPMock(context.Background(), &FinalHTTP{Req: makeReqRaw(payload), Resp: respRaw}, 80, fmt.Sprintf("conn-slot-%d", i), models.OutgoingOptions{})
		require.NoError(t, err)
		require.NotNil(t, m)
		require.True(t, m.Spec.HTTPReq.BodyUndecoded)
		require.Empty(t, m.Spec.HTTPReq.Body)
		require.Equal(t, models.BinaryBytes(payload), m.Spec.HTTPReq.BodyRaw)
		m.Name = fmt.Sprintf("corrupt-gzip-%d", i)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		baseMocks[i] = m
	}

	// Direct unit assertions that recordedBody, recordedParts, and plainPrint read BodyRaw.
	t.Run("RecordedBodyAndPlainPrintUseBodyRaw", func(t *testing.T) {
		targetPayload := makeCorruptGzip(8)
		m := baseMocks[7]

		assert.Equal(t, targetPayload, recordedBody(m.Spec.HTTPReq), "recordedBody must return BodyRaw when BodyUndecoded is true")
		assert.Equal(t, targetPayload, recordedParts(m).body, "recordedParts.body must return BodyRaw when BodyUndecoded is true")

		gotPrint, ok := plainPrint(m)
		require.True(t, ok, "plainPrint must return ok=true for an undecoded binary mock")
		wantPrint, wantOK := bodyPrint(targetPayload, nil)
		require.True(t, wantOK)
		emptyPrint, emptyOK := bodyPrint(nil, nil)
		require.True(t, emptyOK)
		assert.Equal(t, wantPrint, gotPrint, "plainPrint must hash BodyRaw, not empty Body")
		assert.NotEqual(t, emptyPrint, gotPrint, "plainPrint of non-empty BodyRaw must differ from empty body print")
	})

	// Multi-mock replay through strictIndex (newOwnGenDb) and ownedIndex (newViewDb)
	// under KEPLOY_PROVEN=1 verifying body-print filing and exact serving.
	sendReq := func(t *testing.T, h *HTTP, db integrations.MockMemDb, payload []byte) (int, string) {
		t.Helper()
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- h.decodeHTTP(ctx, makeReqRaw(payload), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
		}()

		parsed, err := http.ReadResponse(bufio.NewReader(app), nil)
		require.NoError(t, err)
		defer func() { _ = parsed.Body.Close() }()
		body, err := io.ReadAll(parsed.Body)
		require.NoError(t, err)

		_ = app.Close()
		cancel()
		<-done
		return parsed.StatusCode, string(body)
	}

	for _, mode := range []struct {
		name string
		view bool
	}{
		{"strictIndex", false},
		{"ownedIndex", true},
	} {
		t.Run("KEPLOY_PROVEN=1/"+mode.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			mocks := make([]*models.Mock, len(baseMocks))
			for i, m := range baseMocks {
				mocks[i] = m.DeepCopy()
			}
			var db integrations.MockMemDb
			if mode.view {
				db = newViewDb(mocks, nil)
			} else {
				db = newOwnGenDb(mocks, nil)
			}

			// Reuse one HTTP parser so the strict/owned index and its body
			// filings are built and consulted on subsequent calls.
			h := &HTTP{Logger: zap.NewNop()}
			beforeFilings := strictBodyFilings.Load()

			for _, slot := range []int{0, 1, 7} {
				status, body := sendReq(t, h, db, makeCorruptGzip(byte(slot+1)))
				assert.Equal(t, http.StatusOK, status, "slot=%d", slot)
				assert.Equal(t, fmt.Sprintf(`{"slot":%d}`, slot), body, "slot=%d", slot)
			}
			assert.Greater(t, strictBodyFilings.Load(), beforeFilings, "multi-mock %s replay must build and consult body filings via plainPrint", mode.name)

			// Under binary-body fallback, unrecorded non-UTF-8 corrupt-gzip
			// raw bytes serve the next unused binary recording (200 OK) after
			// exact body-print matching finds zero fits.
			status, _ := sendReq(t, h, db, makeCorruptGzip(0xfe))
			assert.Equal(t, http.StatusOK, status, "unrecorded binary corrupt-gzip raw bytes serve via binary-body fallback under %s", mode.name)
		})
	}
}
