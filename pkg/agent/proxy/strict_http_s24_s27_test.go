package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func sendRealStoreHTTPBytes(t *testing.T, parser integrations.Integrations, db integrations.MockMemDb, method, host, path string, hdrs map[string]string, body []byte) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "2")

	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		_ = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Port: 80}, db, models.OutgoingOptions{
			Mocking: true,
		})
	}()

	var raw bytes.Buffer
	fmt.Fprintf(&raw, "%s %s HTTP/1.1\r\nHost: %s\r\n", method, path, host)
	for k, v := range hdrs {
		fmt.Fprintf(&raw, "%s: %s\r\n", k, v)
	}
	if len(body) > 0 {
		fmt.Fprintf(&raw, "Content-Length: %d\r\n", len(body))
	}
	raw.WriteString("Connection: close\r\n\r\n")
	raw.Write(body)

	if _, err := clientConn.Write(raw.Bytes()); err != nil {
		_ = clientConn.Close()
		<-done
		t.Fatalf("write HTTP request failed: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		_ = clientConn.Close()
		<-done
		t.Fatalf("read HTTP response failed: %v", err)
	}
	respBytes, _ := io.ReadAll(resp.Body)
	status := resp.StatusCode
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return status, string(respBytes)
}

func makeRealStoreBinaryMock(name, method, host, path, ct string, rawBody []byte, undecoded bool, respBody string, at time.Time) *models.Mock {
	h := map[string]string{
		"Host":           host,
		"Connection":     "close",
		"Content-Type":   ct,
		"Content-Length": strconv.Itoa(len(rawBody)),
	}
	httpReq := &models.HTTPReq{
		Method:     models.Method(method),
		ProtoMajor: 1,
		ProtoMinor: 1,
		URL:        "http://" + host + path,
		Header:     h,
	}
	if undecoded {
		httpReq.BodyUndecoded = true
		httpReq.BodyRaw = append([]byte(nil), rawBody...)
	} else {
		httpReq.Body = string(rawBody)
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: httpReq,
			HTTPResp: &models.HTTPResp{
				StatusCode: http.StatusOK,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func buildMultipartBinaryBody(t *testing.T, subtype, boundary, jsonPart, filePartCT string, fileBytes []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.SetBoundary(boundary); err != nil {
		t.Fatalf("SetBoundary: %v", err)
	}
	if subtype == "related" {
		h1 := make(textproto.MIMEHeader)
		h1.Set("Content-Type", "application/json")
		p1, err := w.CreatePart(h1)
		if err != nil {
			t.Fatalf("CreatePart meta: %v", err)
		}
		_, _ = p1.Write([]byte(jsonPart))

		h2 := make(textproto.MIMEHeader)
		h2.Set("Content-Type", filePartCT)
		p2, err := w.CreatePart(h2)
		if err != nil {
			t.Fatalf("CreatePart bin: %v", err)
		}
		_, _ = p2.Write(fileBytes)
	} else {
		h1 := make(textproto.MIMEHeader)
		h1.Set("Content-Disposition", `form-data; name="meta"`)
		h1.Set("Content-Type", "application/json")
		p1, err := w.CreatePart(h1)
		if err != nil {
			t.Fatalf("CreatePart form meta: %v", err)
		}
		_, _ = p1.Write([]byte(jsonPart))

		h2 := make(textproto.MIMEHeader)
		h2.Set("Content-Disposition", `form-data; name="archive"; filename="report.zip"`)
		h2.Set("Content-Type", filePartCT)
		p2, err := w.CreatePart(h2)
		if err != nil {
			t.Fatalf("CreatePart form bin: %v", err)
		}
		_, _ = p2.Write(fileBytes)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close multipart writer: %v", err)
	}
	return fmt.Sprintf("multipart/%s; boundary=%s", subtype, boundary), buf.Bytes()
}

func TestStrictHTTP_S24_BinaryBodyRealMockManager(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	// Non-UTF-8 binary payloads (ZIP magic + invalid UTF-8 bytes 0xff/0xfe/0x80).
	zipA := []byte{'P', 'K', 0x03, 0x04, 0xff, 0xfe, 0x01, 0x80, 0x99}
	zipB := []byte{'P', 'K', 0x03, 0x04, 0xff, 0xfe, 0x02, 0x81, 0xaa}
	zipC := []byte{'P', 'K', 0x03, 0x04, 0xff, 0xfe, 0x03, 0x82, 0xbb}
	zipD := []byte{'P', 'K', 0x03, 0x04, 0xff, 0xfe, 0x04, 0x83, 0xcc}

	t.Run("equal_binary_wins_first_then_recorded_order_one_notice_per_set", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		rec1 := makeRealStoreBinaryMock("zip-1", http.MethodPut, "blob.local", "/reports/r.zip?v=1", "application/zip", zipA, true, `{"slot":1}`, t0)
		rec2 := makeRealStoreBinaryMock("zip-2", http.MethodPut, "blob.local", "/reports/r.zip?v=1", "application/zip", zipB, true, `{"slot":2}`, t0.Add(time.Second))
		rec3 := makeRealStoreBinaryMock("zip-3", http.MethodPut, "blob.local", "/reports/r.zip?v=1", "application/zip", zipA, false, `{"slot":3}`, t0.Add(2*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec1, rec2, rec3}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-s24-zip", []*models.Mock{rec1, rec2, rec3})

		core, logs := observer.New(zap.InfoLevel)
		parser := httpint.New(zap.New(core))

		// 1. Live sends zipB (exact match to rec2): equal body MUST win over rec1 with ZERO notices.
		s1, b1 := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip?v=1",
			map[string]string{"Content-Type": "application/zip"}, zipB)
		if s1 != http.StatusOK || b1 != `{"slot":2}` {
			t.Fatalf("equal binary body got (%d, %q), want (200, slot=2)", s1, b1)
		}
		if n := logs.FilterMessage("binary body differs, not compared").Len(); n != 0 {
			t.Fatalf("equal binary body must emit 0 notices, got %d", n)
		}

		// 2. Live sends zipC (differs from remaining rec1 & rec3): recorded order -> rec1, emits 1 Info notice.
		s2, b2 := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip?v=1",
			map[string]string{"Content-Type": "application/zip"}, zipC)
		if s2 != http.StatusOK || b2 != `{"slot":1}` {
			t.Fatalf("differing binary body #1 got (%d, %q), want (200, slot=1)", s2, b2)
		}
		if n := logs.FilterMessage("binary body differs, not compared").Len(); n != 1 {
			t.Fatalf("first differing binary body must emit 1 Info notice, got %d", n)
		}

		// 3. Live sends zipD (second differing binary in same set): recorded order -> rec3, STILL 1 Info notice.
		s3, b3 := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip?v=1",
			map[string]string{"Content-Type": "application/zip"}, zipD)
		if s3 != http.StatusOK || b3 != `{"slot":3}` {
			t.Fatalf("differing binary body #2 got (%d, %q), want (200, slot=3)", s3, b3)
		}
		if n := logs.FilterMessage("binary body differs, not compared").Len(); n != 1 {
			t.Fatalf("second differing binary body in same set must NOT add Info notice, got %d", n)
		}

		// 4. Staging a new test set resets the once-per-set notice via WhenRestaged.
		recNext := makeRealStoreBinaryMock("zip-next", http.MethodPut, "blob.local", "/reports/r.zip?v=1", "application/zip", zipA, true, `{"slot":4}`, t0.Add(3*time.Second))
		mm.SetMocksWithWindow([]*models.Mock{recNext}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-s24-nextset", []*models.Mock{recNext})
		s4, b4 := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip?v=1",
			map[string]string{"Content-Type": "application/zip"}, zipC)
		if s4 != http.StatusOK || b4 != `{"slot":4}` {
			t.Fatalf("next-set differing binary body got (%d, %q), want (200, slot=4)", s4, b4)
		}
		if n := logs.FilterMessage("binary body differs, not compared").Len(); n != 2 {
			t.Fatalf("new test set must reset once-per-set binary notice (want 2 total), got %d", n)
		}
	})

	t.Run("media_type_mismatch_and_text_vs_binary_stay_refused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		recZip := makeRealStoreBinaryMock("zip-rec", http.MethodPut, "blob.local", "/reports/r.zip", "application/zip", zipA, true, `{"ok":1}`, t0)
		recTxt := makeRealStoreBinaryMock("txt-rec", http.MethodPut, "blob.local", "/reports/r.txt", "text/plain", []byte("hello-utf8"), false, `{"ok":2}`, t0.Add(time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{recZip, recTxt}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-s24-refuse", []*models.Mock{recZip, recTxt})

		parser := httpint.New(zap.NewNop())

		// Different media type (application/pdf vs application/zip) -> 502.
		if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip",
			map[string]string{"Content-Type": "application/pdf"}, zipB); st != http.StatusBadGateway {
			t.Fatalf("different media type got %d, want 502", st)
		}
		// Recorded binary vs live valid UTF-8 text -> 502.
		if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip",
			map[string]string{"Content-Type": "application/zip"}, []byte("plain-utf8-text")); st != http.StatusBadGateway {
			t.Fatalf("live UTF-8 against recorded binary got %d, want 502", st)
		}
		// Recorded UTF-8 text vs live binary -> 502.
		if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.txt",
			map[string]string{"Content-Type": "text/plain"}, zipB); st != http.StatusBadGateway {
			t.Fatalf("live binary against recorded UTF-8 got %d, want 502", st)
		}
		// Different query -> 502.
		if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip?v=other",
			map[string]string{"Content-Type": "application/zip"}, zipB); st != http.StatusBadGateway {
			t.Fatalf("different query got %d, want 502", st)
		}
	})

	t.Run("multipart_binary_part_served_while_text_part_stays_strict", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		for _, subtype := range []string{"form-data", "related"} {
			t.Run(subtype, func(t *testing.T) {
				recCT, recBody := buildMultipartBinaryBody(t, subtype, "rec-bnd-1", `{"doc":"invoice"}`, "application/zip", zipA)
				rec := makeRealStoreBinaryMock("mp-"+subtype, http.MethodPost, "upload.local", "/v1/files", recCT, recBody, false, `{"uploaded":true}`, t0)

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
				mm.ServeExactTest("tc-s24-mp-"+subtype, []*models.Mock{rec})

				core, logs := observer.New(zap.InfoLevel)
				parser := httpint.New(zap.New(core))

				// Text part changed -> MUST be refused (502).
				badTxtCT, badTxtBody := buildMultipartBinaryBody(t, subtype, "live-bnd-badtxt", `{"doc":"receipt"}`, "application/zip", zipA)
				if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPost, "upload.local", "/v1/files",
					map[string]string{"Content-Type": badTxtCT}, badTxtBody); st != http.StatusBadGateway {
					t.Fatalf("multipart/%s changed text part got %d, want 502", subtype, st)
				}

				// Binary part media type changed -> MUST be refused (502).
				badMTCT, badMTBody := buildMultipartBinaryBody(t, subtype, "live-bnd-badmt", `{"doc":"invoice"}`, "application/pdf", zipB)
				if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPost, "upload.local", "/v1/files",
					map[string]string{"Content-Type": badMTCT}, badMTBody); st != http.StatusBadGateway {
					t.Fatalf("multipart/%s changed binary part media type got %d, want 502", subtype, st)
				}

				// Text part equal + binary part differs (both non-UTF-8, same media type) -> 200 + 1 notice.
				okCT, okBody := buildMultipartBinaryBody(t, subtype, "live-bnd-ok", `{"doc":"invoice"}`, "application/zip", zipB)
				st, body := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPost, "upload.local", "/v1/files",
					map[string]string{"Content-Type": okCT}, okBody)
				if st != http.StatusOK || body != `{"uploaded":true}` {
					t.Fatalf("multipart/%s differing binary part got (%d, %q), want (200, uploaded=true)", subtype, st, body)
				}
				if n := logs.FilterMessage("binary body differs, not compared").Len(); n != 1 {
					t.Fatalf("multipart/%s differing binary part must emit 1 notice, got %d", subtype, n)
				}
			})
		}
	})

	t.Run("proven_switch_on_keeps_binary_body_strict", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		rec := makeRealStoreBinaryMock("zip-proven", http.MethodPut, "blob.local", "/reports/r.zip", "application/zip", zipA, true, `{"ok":1}`, t0)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-s24-proven", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		if st, _ := sendRealStoreHTTPBytes(t, parser, mm, http.MethodPut, "blob.local", "/reports/r.zip",
			map[string]string{"Content-Type": "application/zip"}, zipB); st != http.StatusBadGateway {
			t.Fatalf("KEPLOY_PROVEN=1 differing binary body got %d, want 502", st)
		}
	})
}

// TestStrictHTTP_S27_ContentUnderEqualKeyAlwaysCompared proves that under an
// equal HTTP route/key (method + host + path + query + headers), body content
// is always compared — plain text, JSON, and form payloads with a 1-byte
// difference are refused (502), never served silently because the route matched.
func TestStrictHTTP_S27_ContentUnderEqualKeyAlwaysCompared(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 24, 11, 5, 0, 0, time.UTC)

	cases := []struct {
		name     string
		method   string
		path     string
		ct       string
		recBody  string
		diffBody string
	}{
		{"plain_text", http.MethodPut, "/kv/item-1", "text/plain", "value-alpha", "value-alphb"},
		{"json_value", http.MethodPost, "/kv/item-2", "application/json", `{"k":"alpha","n":1}`, `{"k":"alpha","n":2}`},
		{"form_value", http.MethodPost, "/kv/item-3", "application/x-www-form-urlencoded", "k=alpha&n=1", "k=alpha&n=2"},
		{"xml_value", http.MethodPut, "/kv/item-4", "application/xml", "<doc>alpha</doc>", "<doc>beta</doc>"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := makeRealStoreHTTPMock(
				"rec-"+tc.name,
				tc.method,
				"kv.local",
				tc.path,
				map[string]string{"Content-Type": tc.ct},
				tc.recBody,
				`{"stored":true}`,
				t0,
			)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactTest("tc-s27-"+tc.name, []*models.Mock{rec})

			parser := httpint.New(zap.NewNop())
			// Same key (method + path + headers), 1-byte different content -> MUST refuse (502).
			stDiff, _ := sendRealStoreHTTP(t, parser, mm, tc.method, "kv.local", tc.path,
				map[string]string{"Content-Type": tc.ct}, tc.diffBody)
			if stDiff != http.StatusBadGateway {
				t.Fatalf("%s different body under equal key got %d, want 502", tc.name, stDiff)
			}
			// Exact same content still succeeds (proving refusal did not consume the recording).
			stEq, bodyEq := sendRealStoreHTTP(t, parser, mm, tc.method, "kv.local", tc.path,
				map[string]string{"Content-Type": tc.ct}, tc.recBody)
			if stEq != http.StatusOK || !strings.Contains(bodyEq, "stored") {
				t.Fatalf("%s exact body after refusal got (%d, %q), want (200, stored)", tc.name, stEq, bodyEq)
			}
		})
	}
}
