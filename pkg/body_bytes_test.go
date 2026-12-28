package pkg

import (
	"bytes"
	"compress/gzip"
	"testing"
)

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestKeepBodyAsBytes holds which bodies are kept as their exact bytes:
// binary ones, never text, whatever its charset (keploy/enterprise-ui#2331).
// Text stays where the secret passes, templatize, the variable binder and
// the contract read it (Body).
func TestKeepBodyAsBytes(t *testing.T) {
	gz := gzipped(t, `{"pack":"e2e"}`)
	latin1 := []byte("<p>caf\xe9</p>") // é in ISO-8859-1: not UTF-8, no NUL
	for _, tt := range []struct {
		name        string
		contentType string
		body        []byte
		want        bool
	}{
		{"a gzip upload sent as application/gzip", "application/gzip", gz, true},
		{"a gzip file with no content type (it holds NUL bytes)", "", gz, true},
		{"an octet-stream upload", "application/octet-stream", []byte{0x89, 'P', 'N', 'G', 0xff, 0xfe}, true},
		{"binary sent as text/plain but holding NUL bytes", "text/plain", []byte{0xff, 0x00, 0x01}, true},
		{"Latin-1 HTML stays text", "text/html; charset=ISO-8859-1", latin1, false},
		{"Latin-1 with no content type stays text", "", latin1, false},
		{"Latin-1 JSON-ish stays text", "application/problem+json", latin1, false},
		{"UTF-8 JSON stays text", "application/json", []byte(`{"name":"café"}`), false},
		{"an empty body", "application/gzip", nil, false},
		{"an unparseable content type is taken as text", "application/gzip; =", latin1, false},
	} {
		if got := KeepBodyAsBytes(tt.contentType, tt.body); got != tt.want {
			t.Errorf("%s: KeepBodyAsBytes = %v, want %v", tt.name, got, tt.want)
		}
	}
}
