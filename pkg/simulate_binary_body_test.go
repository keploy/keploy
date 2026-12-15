package pkg

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSimulateHTTPSendsABinaryRequestBodyAsItsBytes is the replay side of
// keploy/enterprise-ui#2331: a test case whose request body was kept as its
// exact bytes (conn.Capture) is sent byte for byte, and a binary answer is
// kept as before, as text, so it still compares with answers recorded before.
func TestSimulateHTTPSendsABinaryRequestBodyAsItsBytes(t *testing.T) {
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
	if resp.BodyUndecoded || len(resp.BodyRaw) != 0 || resp.Body != string(file) {
		t.Fatalf("binary answer: undecoded=%v, %d raw bytes; want it as Body, as on main",
			resp.BodyUndecoded, len(resp.BodyRaw))
	}
}

// TestSimulateHTTPSendsAnOffloadedBodyKeptAsBytesAsItIs: a body kept as its
// bytes and offloaded beside the test case (over 1 MB, testdb's saveAssets) is
// read back from its asset and sent as it is, its wire bytes not compressed
// again under the request's Content-Encoding (keploy/enterprise-ui#2331).
func TestSimulateHTTPSendsAnOffloadedBodyKeptAsBytesAsItIs(t *testing.T) {
	wire, err := Compress(zap.NewNop(), "gzip", append([]byte{0x0a, 0x00, 0xff}, bytes.Repeat([]byte{0x81, 0x00}, 64)...))
	if err != nil {
		t.Fatal(err)
	}
	keploy := t.TempDir()
	asset := filepath.Join("set", "assets", "test-1", "body.txt")
	if err := os.MkdirAll(filepath.Join(keploy, filepath.Dir(asset)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keploy, asset), wire, 0o644); err != nil {
		t.Fatal(err)
	}
	var got []byte
	var gotEncoding string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		gotEncoding = r.Header.Get("Content-Encoding")
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(app.Close)

	tc := &models.TestCase{Name: "test-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{
		Method: "PUT", URL: app.URL + "/upload",
		Header:        map[string]string{"Content-Type": "application/x-protobuf", "Content-Encoding": "gzip"},
		BodyRef:       models.BodyRef{Path: asset, Size: int64(len(wire))},
		BodyUndecoded: true,
	}}
	if _, err := SimulateHTTP(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 5, KeployPath: keploy}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, wire) || gotEncoding != "gzip" {
		t.Fatalf("the app got %d bytes under %q, want the %d wire bytes of the asset under gzip", len(got), gotEncoding, len(wire))
	}
}

// TestMakeCurlCommandSendsABodyKeptAsBytes: the curl of a request whose body
// is kept as its bytes sends those bytes, NUL included, which no shell
// argument carries (keploy/enterprise-ui#2331). It used to have no --data at
// all, so it sent an empty body. The command is run against a server.
func TestMakeCurlCommandSendsABodyKeptAsBytes(t *testing.T) {
	body := append([]byte{0x1f, 0x8b, 0x08, 0x00, 0xff, 0x27}, bytes.Repeat([]byte{0x00, 0x81, '\''}, 16)...)
	req := models.HTTPReq{Method: "PUT", URL: "http://app/e2e/packs/abc",
		Header: map[string]string{"Content-Type": "application/gzip"}, BodyRaw: body, BodyUndecoded: true}

	curl := MakeCurlCommand(req)
	if !strings.HasPrefix(curl, "echo '"+base64.StdEncoding.EncodeToString(body)+"' | base64 -d | curl ") ||
		!strings.HasSuffix(curl, "--data-binary @-") || strings.Contains(curl, "--data \"") {
		t.Fatalf("curl does not send the body's bytes:\n%s", curl)
	}

	for _, tool := range []string{"sh", "curl", "base64"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s to run the command with", tool)
		}
	}
	var got []byte
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
	}))
	t.Cleanup(app.Close)
	req.URL = app.URL + "/e2e/packs/abc"
	if out, err := exec.Command("sh", "-c", MakeCurlCommand(req)+" --silent").CombinedOutput(); err != nil {
		t.Fatalf("running the curl: %v\n%s", err, out)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("the curl sent % x, want % x", got, body)
	}
}
