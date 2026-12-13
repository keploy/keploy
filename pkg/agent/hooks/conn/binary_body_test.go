package conn

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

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
// "not valid gzip". A binary request body is kept as its exact bytes; text,
// and every response, are kept as before.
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

	t.Run("Latin-1 text stays text", func(t *testing.T) {
		page := []byte("<p>caf\xe9</p>")
		req, err := http.NewRequest(http.MethodPost, "http://localhost:8080/notes", bytes.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "text/html; charset=ISO-8859-1")
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html; charset=ISO-8859-1"}},
			Body: &trackCloser{Reader: bytes.NewReader(page)}}
		tc := capturedCase(t, req, resp)
		if tc.HTTPReq.BodyUndecoded || tc.HTTPReq.Body != string(page) || tc.HTTPResp.BodyUndecoded || tc.HTTPResp.Body != string(page) {
			t.Fatalf("text in another charset must stay text: req undecoded=%v, resp undecoded=%v", tc.HTTPReq.BodyUndecoded, tc.HTTPResp.BodyUndecoded)
		}
	})
}
