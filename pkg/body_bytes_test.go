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

// TestKeepBodyAsBytes holds which request bodies are kept as their exact
// bytes: every one that is not UTF-8, binary or text in another charset, and
// none that is (keploy/enterprise-ui#2331).
func TestKeepBodyAsBytes(t *testing.T) {
	gz := gzipped(t, `{"pack":"e2e"}`)
	latin1 := []byte("<p>caf\xe9</p>") // é in ISO-8859-1: not UTF-8, no NUL
	for _, tt := range []struct {
		name string
		body []byte
		want bool
	}{
		{"a gzip upload", gz, true},
		{"an octet-stream upload", []byte{0x89, 'P', 'N', 'G', 0xff, 0xfe}, true},
		{"binary holding NUL bytes", []byte{0xff, 0x00, 0x01}, true},
		{"Latin-1 text, which the JSON hop would also turn into U+FFFD", latin1, true},
		{"UTF-8 JSON stays text", []byte(`{"name":"café"}`), false},
		{"UTF-8 text holding a NUL stays text: JSON carries it as \\u0000", []byte("a\x00b"), false},
		{"an empty body", nil, false},
	} {
		if got := KeepBodyAsBytes(tt.body); got != tt.want {
			t.Errorf("%s: KeepBodyAsBytes = %v, want %v", tt.name, got, tt.want)
		}
	}
}
