package proxy

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"testing"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

func gzipOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A client test's live request with a binary body is read as a recording
// keeps it: its bytes as sent, still encoded under a Content-Encoding, in
// BodyRaw (keploy/enterprise-ui#2331). Read decoded, two encoded uploads to
// one URL shared no word with their recordings, which hold the wire bytes, and
// paired by recording order. Text is read as before.
func TestReadTakenBodyKeepsABinaryBodyAsARecordingDoes(t *testing.T) {
	traceA := gzipOf(t, append([]byte("\x0a\x00\x12\xfftrace-a-7f3e "), bytes.Repeat([]byte{0x00, 0x81}, 8)...))
	traceB := gzipOf(t, append([]byte("\x0a\x00\x12\xfftrace-b-91c4 "), bytes.Repeat([]byte{0x00, 0x82}, 8)...))
	h := http.Header{"Content-Type": {"application/x-protobuf"}, "Content-Encoding": {"gzip"}}
	recorded := func(wire []byte) *models.HTTPReq {
		return &models.HTTPReq{Method: "POST", URL: "http://app/v1/traces",
			Header:  map[string]string{"Content-Type": "application/x-protobuf", "Content-Encoding": "gzip"},
			BodyRaw: wire, BodyUndecoded: true}
	}
	cases := []learn.ClientCase{{Name: "trace-a", Req: recorded(traceA)}, {Name: "trace-b", Req: recorded(traceB)}}

	live := &models.HTTPReq{Method: "POST", URL: "http://app/v1/traces", Header: map[string]string{}}
	if why := readTakenBody(live, h, traceB); why != "" {
		t.Fatalf("not read: %s", why)
	}
	if !live.BodyUndecoded || !bytes.Equal(live.BodyRaw, traceB) || live.Body != "" {
		t.Fatalf("live body: undecoded=%v, %d raw bytes, body %q; want the bytes as sent in BodyRaw", live.BodyUndecoded, len(live.BodyRaw), live.Body)
	}
	if i, ok := learn.PairCase(cases, make([]bool, len(cases)), live, true); !ok || cases[i].Name != "trace-b" {
		t.Fatalf("trace B paired with %q (ok=%v), want trace-b", cases[max(i, 0)].Name, ok)
	}

	text := &models.HTTPReq{Header: map[string]string{}}
	if why := readTakenBody(text, http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, gzipOf(t, []byte(`{"id":"o-1"}`))); why != "" || text.BodyUndecoded || text.Body != `{"id":"o-1"}` {
		t.Fatalf("a gzip JSON body: why=%q undecoded=%v body=%q, want its decoded text", why, text.BodyUndecoded, text.Body)
	}
}
