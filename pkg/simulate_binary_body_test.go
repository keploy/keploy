package pkg

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSimulateHTTPSendsAndKeepsBinaryBodiesAsBytes is the replay side of
// keploy/enterprise-ui#2331: a test case whose request body was kept as its
// exact bytes is sent byte for byte, and a binary answer is kept as bytes, as
// the capture keeps the recorded one, so the two compare byte for byte.
func TestSimulateHTTPSendsAndKeepsBinaryBodiesAsBytes(t *testing.T) {
	var gz bytes.Buffer
	{
		w, err := Compress(zap.NewNop(), "gzip", []byte(`{"pack":"e2e"}`))
		if err != nil {
			t.Fatal(err)
		}
		gz.Write(w)
	}
	file := append([]byte("PK\x03\x04\x00\x00"), bytes.Repeat([]byte{0xff, 0x00, 0x81}, 32)...)

	var got []byte
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(file)
	}))
	t.Cleanup(app.Close)

	tc := &models.TestCase{Name: "put-e2e-packs-by-id-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{
		Method: "PUT", URL: app.URL + "/e2e/packs/abc",
		Header:        map[string]string{"Content-Type": "application/gzip"},
		BodyRaw:       models.BinaryBytes(gz.Bytes()),
		BodyUndecoded: true,
	}}
	resp, err := SimulateHTTP(context.Background(), tc, "s", zap.NewNop(), SimulationConfig{APITimeout: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, gz.Bytes()) {
		t.Fatalf("the app got % x, want the recorded upload % x", got[:min(4, len(got))], gz.Bytes()[:4])
	}
	if !resp.BodyUndecoded || !bytes.Equal(resp.BodyRaw, file) || resp.Body != "" {
		t.Fatalf("binary answer: undecoded=%v, %d raw bytes, body %q; want its exact bytes in BodyRaw",
			resp.BodyUndecoded, len(resp.BodyRaw), resp.Body)
	}
}
