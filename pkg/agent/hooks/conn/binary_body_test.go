package conn

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// capturedCase runs Capture on one exchange and returns the test case it sent.
func capturedCase(t *testing.T, req *http.Request, resp *http.Response) *models.TestCase {
	t.Helper()
	tcs := make(chan *models.TestCase, 1)
	Capture(context.Background(), zap.NewNop(), tcs, req, resp, time.Now(), time.Now(), models.IncomingOptions{}, false, false, 8080)
	select {
	case tc := <-tcs:
		return tc
	default:
		t.Fatal("Capture sent no test case")
		return nil
	}
}

// TestCaptureKeepsABinaryBodyAsItsBytes reproduces keploy/enterprise-ui#2331:
// the enterprise CLI uploads an e2e pack as a gzip file (application/gzip, no
// Content-Encoding). Captured as text, its 1F 8B header became 1F EF BF BD on
// disk and the replay sent that broken body, which the app refused with 400
// "not valid gzip". A request body that is not UTF-8 is kept as its exact
// bytes; UTF-8 text, and every response, are kept as before.
func TestCaptureKeepsABinaryBodyAsItsBytes(t *testing.T) {
	pack := encodeBody(t, "gzip", []byte(`{"pack":"e2e","steps":[1,2,3]}`))
	if pack[0] != 0x1f || pack[1] != 0x8b {
		t.Fatalf("precondition: not a gzip file: % x", pack[:2])
	}

	t.Run("a gzip upload sent as application/gzip", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPut, "http://localhost:8080/e2e/packs/abc", bytes.NewReader(pack))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/gzip")
		resp := &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}},
			Body: &trackCloser{Reader: bytes.NewReader([]byte(`{"existed":false}`))}}
		tc := capturedCase(t, req, resp)
		if !tc.HTTPReq.BodyUndecoded || !bytes.Equal(tc.HTTPReq.BodyRaw, pack) || tc.HTTPReq.Body != "" {
			t.Fatalf("request body: undecoded=%v raw=% x body=%q, want the upload's exact bytes in BodyRaw",
				tc.HTTPReq.BodyUndecoded, []byte(tc.HTTPReq.BodyRaw), tc.HTTPReq.Body)
		}
		if !bytes.Equal(tc.HTTPReq.EffectiveBodyBytes(), pack) {
			t.Fatal("the replay would not send the recorded bytes")
		}
		if tc.HTTPResp.BodyUndecoded || tc.HTTPResp.Body != `{"existed":false}` {
			t.Fatalf("a JSON response must stay text: undecoded=%v body=%q", tc.HTTPResp.BodyUndecoded, tc.HTTPResp.Body)
		}
	})

	// BodyUndecoded means wire bytes: a binary body that came with a
	// Content-Encoding is kept still encoded, so the replay can send it as it
	// came, under that header.
	t.Run("a gzip-encoded binary upload keeps its wire bytes", func(t *testing.T) {
		payload := append([]byte{0x0a, 0x00, 0x12, 0xff, 0x80}, bytes.Repeat([]byte{0x00, 0xfe}, 40)...)
		wire := encodeBody(t, "gzip", payload)
		req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/v1/traces", bytes.NewReader(wire))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", "gzip")
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: &trackCloser{Reader: bytes.NewReader([]byte(`{}`))}}
		tc := capturedCase(t, req, resp)
		if !tc.HTTPReq.BodyUndecoded || !bytes.Equal(tc.HTTPReq.BodyRaw, wire) || tc.HTTPReq.Header["Content-Encoding"] != "gzip" {
			t.Fatalf("request body: undecoded=%v raw=% x encoding=%q; want the gzip bytes as they came",
				tc.HTTPReq.BodyUndecoded, []byte(tc.HTTPReq.BodyRaw)[:min(4, len(tc.HTTPReq.BodyRaw))], tc.HTTPReq.Header["Content-Encoding"])
		}
	})

	// Responses are left as main keeps them: a test case recorded before
	// this change holds its answer as text, and the matcher compares a body
	// kept as bytes only with another kept so.
	t.Run("a binary response stays as main keeps it", func(t *testing.T) {
		file := append([]byte("PK\x03\x04\x00\x00"), bytes.Repeat([]byte{0xff, 0x00, 0x81}, 64)...)
		req, err := http.NewRequest(http.MethodGet, "http://localhost:8080/mock/download", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp := &http.Response{StatusCode: http.StatusOK,
			Header: http.Header{"Content-Type": {"application/octet-stream"}, "Content-Encoding": {"gzip"}},
			Body:   &trackCloser{Reader: bytes.NewReader(encodeBody(t, "gzip", file))}}
		tc := capturedCase(t, req, resp)
		if tc.HTTPResp.BodyUndecoded || len(tc.HTTPResp.BodyRaw) != 0 || tc.HTTPResp.Body != string(file) {
			t.Fatalf("response body: undecoded=%v, %d raw bytes; want the decoded file as Body, as on main",
				tc.HTTPResp.BodyUndecoded, len(tc.HTTPResp.BodyRaw))
		}
	})

	// A Latin-1 post lost its bytes on the JSON hop just as a gzip upload
	// did, so its request body is kept as bytes too; its response stays as
	// main keeps it.
	t.Run("a Latin-1 request body is kept as its bytes", func(t *testing.T) {
		page := []byte("<p>caf\xe9</p>")
		req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/notes", bytes.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "text/html; charset=ISO-8859-1")
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html; charset=ISO-8859-1"}},
			Body: &trackCloser{Reader: bytes.NewReader(page)}}
		tc := capturedCase(t, req, resp)
		if !tc.HTTPReq.BodyUndecoded || !bytes.Equal(tc.HTTPReq.BodyRaw, page) || tc.HTTPReq.Body != "" {
			t.Fatalf("request body: undecoded=%v raw=%q body=%q, want the post's exact bytes in BodyRaw",
				tc.HTTPReq.BodyUndecoded, []byte(tc.HTTPReq.BodyRaw), tc.HTTPReq.Body)
		}
		if tc.HTTPResp.BodyUndecoded || tc.HTTPResp.Body != string(page) {
			t.Fatalf("the response must stay as main keeps it: undecoded=%v", tc.HTTPResp.BodyUndecoded)
		}
	})
}

// TestCaptureThenReplaySendsABinaryUploadAsItCame follows a binary upload from
// capture, through the test case's JSON form, to the replay: the app gets the
// payload it was sent while recording, with or without a Content-Encoding
// (keploy/enterprise-ui#2331). On main the payload arrived corrupted.
func TestCaptureThenReplaySendsABinaryUploadAsItCame(t *testing.T) {
	payload := append([]byte{0x0a, 0x00, 0x12, 0xff, 0x80}, bytes.Repeat([]byte{0x00, 0xfe}, 40)...)
	for _, enc := range []string{"", "gzip"} {
		t.Run("Content-Encoding "+enc, func(t *testing.T) {
			wire := payload
			if enc != "" {
				wire = encodeBody(t, enc, payload)
			}
			req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/v1/traces", bytes.NewReader(wire))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-protobuf")
			if enc != "" {
				req.Header.Set("Content-Encoding", enc)
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: &trackCloser{Reader: bytes.NewReader([]byte(`{}`))}}
			stored, err := json.Marshal(capturedCase(t, req, resp))
			if err != nil {
				t.Fatal(err)
			}
			var tc models.TestCase
			if err := json.Unmarshal(stored, &tc); err != nil {
				t.Fatal(err)
			}

			var got []byte
			app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := io.Reader(r.Body)
				if r.Header.Get("Content-Encoding") == "gzip" {
					zr, err := gzip.NewReader(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					body = zr
				}
				got, _ = io.ReadAll(body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(app.Close)
			tc.HTTPReq.URL = app.URL + "/v1/traces"

			answer, err := pkg.SimulateHTTP(context.Background(), &tc, "s", zap.NewNop(), pkg.SimulationConfig{APITimeout: 5, TargetFromURL: true})
			if err != nil {
				t.Fatal(err)
			}
			if answer.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
				t.Fatalf("the app answered %d and got % x, want the recorded payload % x", answer.StatusCode, got[:min(6, len(got))], payload[:6])
			}
		})
	}
}
