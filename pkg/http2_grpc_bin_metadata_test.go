package pkg

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestSimulateGRPC_DecodesWireBinaryMetadata(t *testing.T) {
	gotMD := make(chan metadata.MD, 1)
	srv := &streamingServer{respond: [][]byte{pbMsg("ok")}}
	origHandle := srv.handle
	captureHandle := func(s interface{}, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		gotMD <- md.Copy()
		return origHandle(s, stream)
	}

	ln, err := startCustomGRPCServer(t, captureHandle)
	if err != nil {
		t.Fatalf("start server: %v", err)
	}

	rawTrace := []byte{0xde, 0xad, 0xbe, 0xef}
	rawSpan := []byte{0xff, 0x00}
	rawCCore := []byte{0x01, 0x02, 0xab, 0xcd}

	t.Run("lowercase_wire_bin_metadata_decoded_once", func(t *testing.T) {
		tc := grpcTestCase(ln, []models.GrpcLengthPrefixedMessage{{}})
		tc.GrpcReq.Headers.OrdinaryHeaders = map[string]string{
			"content-type":           "application/grpc",
			"grpc-accept-encoding":   "deflate, gzip",
			"x-req-id":               "req-42",
			"x-plain-b64":            base64.RawStdEncoding.EncodeToString(rawTrace),
			"x-trace-bin":            base64.RawStdEncoding.EncodeToString(rawTrace),
			"x-pad-bin":              base64.StdEncoding.EncodeToString(rawTrace),
			"x-multi-bin":            base64.RawStdEncoding.EncodeToString(rawTrace) + ", " + base64.StdEncoding.EncodeToString(rawSpan),
			"x-empty-bin":            "",
			"x-legacy-raw-bin":       string(rawTrace),
			"x-legacy-comma-raw-bin": "AQKrzQ, !bad!",
			"x-ccore-bin":            "\x00" + string(rawCCore),
			"x-ccore-ascii-bin":      "\x00abcd",
			"x-ccore-comma-bin":      "\x00foo, bar",
			"x-ccore-multi-bin":      "\x00" + string(rawCCore) + ", \x00" + string(rawSpan),
			"x-ccore-empty-bin":      "\x00",
		}

		if _, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10}); err != nil {
			t.Fatalf("SimulateGRPC: %v", err)
		}

		var md metadata.MD
		select {
		case md = <-gotMD:
		case <-time.After(5 * time.Second):
			t.Fatal("server never received request")
		}

		if vals := md.Get("x-req-id"); len(vals) != 1 || vals[0] != "req-42" {
			t.Fatalf("x-req-id = %q, want [req-42]", vals)
		}
		wantPlainB64 := base64.RawStdEncoding.EncodeToString(rawTrace)
		if vals := md.Get("x-plain-b64"); len(vals) != 1 || vals[0] != wantPlainB64 {
			t.Fatalf("x-plain-b64 = %q, want verbatim %q (non-bin header must never be base64-decoded)", vals, wantPlainB64)
		}
		if strings.Contains(strings.Join(md.Get("grpc-accept-encoding"), ","), "deflate") {
			t.Fatalf("grpc-accept-encoding forwarded recorded deflate codec: %q", md.Get("grpc-accept-encoding"))
		}
		if vals := md.Get("x-trace-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawTrace) {
			t.Fatalf("x-trace-bin = %x (%q), want %x (double-base64 bug if ASCII base64 bytes arrived)", vals, vals, rawTrace)
		}
		if vals := md.Get("x-pad-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawTrace) {
			t.Fatalf("x-pad-bin = %x (%q), want %x", vals, vals, rawTrace)
		}
		if vals := md.Get("x-multi-bin"); len(vals) != 2 || !bytes.Equal([]byte(vals[0]), rawTrace) || !bytes.Equal([]byte(vals[1]), rawSpan) {
			t.Fatalf("x-multi-bin = %x, want [%x %x]", vals, rawTrace, rawSpan)
		}
		if vals := md.Get("x-empty-bin"); len(vals) != 1 || len(vals[0]) != 0 {
			t.Fatalf("x-empty-bin = %x, want [empty]", vals)
		}
		if vals := md.Get("x-legacy-raw-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawTrace) {
			t.Fatalf("x-legacy-raw-bin = %x, want %x", vals, rawTrace)
		}
		if vals := md.Get("x-legacy-comma-raw-bin"); len(vals) != 1 || vals[0] != "AQKrzQ, !bad!" {
			t.Fatalf("x-legacy-comma-raw-bin = %q, want single whole-value fallback [\"AQKrzQ, !bad!\"]", vals)
		}
		if vals := md.Get("x-ccore-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawCCore) {
			t.Fatalf("x-ccore-bin = %x, want %x", vals, rawCCore)
		}
		if vals := md.Get("x-ccore-ascii-bin"); len(vals) != 1 || vals[0] != "abcd" {
			t.Fatalf("x-ccore-ascii-bin = %x (%q), want \"abcd\" (must not base64-decode true-binary ASCII)", vals, vals)
		}
		if vals := md.Get("x-ccore-comma-bin"); len(vals) != 1 || vals[0] != "foo, bar" {
			t.Fatalf("x-ccore-comma-bin = %q, want [\"foo, bar\"]", vals)
		}
		if vals := md.Get("x-ccore-multi-bin"); len(vals) != 2 || !bytes.Equal([]byte(vals[0]), rawCCore) || !bytes.Equal([]byte(vals[1]), rawSpan) {
			t.Fatalf("x-ccore-multi-bin = %x, want [%x %x]", vals, rawCCore, rawSpan)
		}
		if vals := md.Get("x-ccore-empty-bin"); len(vals) != 1 || len(vals[0]) != 0 {
			t.Fatalf("x-ccore-empty-bin = %x, want [empty]", vals)
		}
	})

	t.Run("uppercase_bin_and_plain_keys_normalized", func(t *testing.T) {
		tc := grpcTestCase(ln, []models.GrpcLengthPrefixedMessage{{}})
		tc.GrpcReq.Headers.OrdinaryHeaders = map[string]string{
			"content-type":  "application/grpc",
			"X-Upper-Bin":   base64.RawStdEncoding.EncodeToString(rawSpan),
			"X-Mixed-Plain": "val",
		}
		if _, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10}); err != nil {
			t.Fatalf("SimulateGRPC: %v", err)
		}
		var md metadata.MD
		select {
		case md = <-gotMD:
		case <-time.After(5 * time.Second):
			t.Fatal("server never received request")
		}
		if vals := md.Get("x-upper-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawSpan) {
			t.Fatalf("x-upper-bin = %x, want %x", vals, rawSpan)
		}
		if vals := md.Get("x-mixed-plain"); len(vals) != 1 || vals[0] != "val" {
			t.Fatalf("x-mixed-plain = %q, want [val]", vals)
		}
	})
}

func TestProcessHeaders_NormalizesCCoreTrueBinaryMetadata(t *testing.T) {
	rawA := []byte{0x01, 0x02, 0xab, 0xcd}
	rawB := []byte{0xff, 0x00}
	rawComma := []byte("bad a, b")
	rawASCII := []byte("abcd")

	h := ProcessHeaders([]hpack.HeaderField{
		{Name: ":method", Value: "POST"},
		{Name: "content-type", Value: "application/grpc"},
		{Name: "x-trace-bin", Value: "\x00" + string(rawA)},
		{Name: "x-trace-bin", Value: "\x00" + string(rawB)},
		{Name: "x-ascii-bin", Value: "\x00" + string(rawASCII)},
		{Name: "x-comma-bin", Value: "\x00" + string(rawComma)},
		{Name: "x-empty-bin", Value: "\x00"},
		{Name: "X-Upper-Bin", Value: "\x00" + string(rawA)},
		{Name: "x-b64-bin", Value: base64.RawStdEncoding.EncodeToString(rawA)},
		{Name: "x-plain-nul", Value: "\x00keep-raw"},
	})

	wantTrace := base64.RawStdEncoding.EncodeToString(rawA) + ", " + base64.RawStdEncoding.EncodeToString(rawB)
	if got := h.OrdinaryHeaders["x-trace-bin"]; got != wantTrace {
		t.Fatalf("x-trace-bin = %q, want %q", got, wantTrace)
	}
	if got := h.OrdinaryHeaders["x-ascii-bin"]; got != base64.RawStdEncoding.EncodeToString(rawASCII) {
		t.Fatalf("x-ascii-bin = %q, want %q", got, base64.RawStdEncoding.EncodeToString(rawASCII))
	}
	if got := h.OrdinaryHeaders["x-comma-bin"]; got != base64.RawStdEncoding.EncodeToString(rawComma) {
		t.Fatalf("x-comma-bin = %q, want %q", got, base64.RawStdEncoding.EncodeToString(rawComma))
	}
	if got := h.OrdinaryHeaders["x-empty-bin"]; got != "" {
		t.Fatalf("x-empty-bin = %q, want empty string", got)
	}
	if got := h.OrdinaryHeaders["X-Upper-Bin"]; got != base64.RawStdEncoding.EncodeToString(rawA) {
		t.Fatalf("X-Upper-Bin = %q, want %q", got, base64.RawStdEncoding.EncodeToString(rawA))
	}
	if got := h.OrdinaryHeaders["x-b64-bin"]; got != base64.RawStdEncoding.EncodeToString(rawA) {
		t.Fatalf("x-b64-bin = %q, want %q", got, base64.RawStdEncoding.EncodeToString(rawA))
	}
	if got := h.OrdinaryHeaders["x-plain-nul"]; got != "\x00keep-raw" {
		t.Fatalf("x-plain-nul = %q, want verbatim \\x00keep-raw (non-bin header must not be base64-encoded)", got)
	}

	// JSON transport must preserve every normalized -bin header without U+FFFD
	// replacement corruption, and SimulateGRPC must deliver the exact original bytes.
	for _, k := range []string{"x-trace-bin", "x-ascii-bin", "x-comma-bin", "x-empty-bin", "X-Upper-Bin"} {
		v := h.OrdinaryHeaders[k]
		if !utf8.ValidString(v) {
			t.Fatalf("%s is not valid UTF-8: %q", k, v)
		}
	}
	wire, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(wire), "\ufffd") {
		t.Fatalf("json encoding introduced U+FFFD replacement characters: %s", wire)
	}
	var roundTripped models.GrpcHeaders
	if err := json.Unmarshal(wire, &roundTripped); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	md := outgoingGRPCMetadata(roundTripped.OrdinaryHeaders)
	if vals := md.Get("x-trace-bin"); len(vals) != 2 || !bytes.Equal([]byte(vals[0]), rawA) || !bytes.Equal([]byte(vals[1]), rawB) {
		t.Fatalf("round-tripped x-trace-bin = %x, want [%x %x]", vals, rawA, rawB)
	}
	if vals := md.Get("x-ascii-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawASCII) {
		t.Fatalf("round-tripped x-ascii-bin = %x, want %x", vals, rawASCII)
	}
	if vals := md.Get("x-comma-bin"); len(vals) != 1 || !bytes.Equal([]byte(vals[0]), rawComma) {
		t.Fatalf("round-tripped x-comma-bin = %x, want %x", vals, rawComma)
	}
	// Pseudo-headers must stay out of OrdinaryHeaders.
	if _, leaked := h.OrdinaryHeaders[":method"]; leaked {
		t.Fatal(":method leaked into OrdinaryHeaders")
	}
}

func TestProcessHeaders_JoinsSplitCookiesWithSemicolon(t *testing.T) {
	h := ProcessHeaders([]hpack.HeaderField{
		{Name: ":method", Value: "POST"},
		{Name: ":path", Value: "/svc.Echo/Cookie"},
		{Name: "content-type", Value: "application/grpc"},
		{Name: "cookie", Value: "session=abc"},
		{Name: "cookie", Value: "theme=dark"},
		{Name: "cookie", Value: "lang=en"},
		{Name: "set-cookie", Value: "s1=1; Path=/"},
		{Name: "set-cookie", Value: "s2=2; Path=/"},
		{Name: "x-tag", Value: "a"},
		{Name: "x-tag", Value: "b"},
	})
	if got := h.OrdinaryHeaders["cookie"]; got != "session=abc; theme=dark; lang=en" {
		t.Fatalf("request cookie = %q, want %q (RFC 9113 §8.2.3)", got, "session=abc; theme=dark; lang=en")
	}
	if got := h.OrdinaryHeaders["set-cookie"]; got != "s1=1; Path=/, s2=2; Path=/" {
		t.Fatalf("request set-cookie = %q, want %q (must not join with \"; \")", got, "s1=1; Path=/, s2=2; Path=/")
	}
	if got := h.OrdinaryHeaders["x-tag"]; got != "a, b" {
		t.Fatalf("x-tag = %q, want %q", got, "a, b")
	}

	// Response header blocks (:status, no :method) and trailer blocks (no :method)
	// must join both "cookie" and "set-cookie" with ", ", not "; ".
	resp := ProcessHeaders([]hpack.HeaderField{
		{Name: ":status", Value: "200"},
		{Name: "content-type", Value: "application/grpc"},
		{Name: "cookie", Value: "a=1"},
		{Name: "cookie", Value: "b=2"},
		{Name: "set-cookie", Value: "s1=1; Path=/"},
		{Name: "set-cookie", Value: "s2=2; Path=/"},
	})
	if got := resp.OrdinaryHeaders["cookie"]; got != "a=1, b=2" {
		t.Fatalf("response cookie = %q, want %q", got, "a=1, b=2")
	}
	if got := resp.OrdinaryHeaders["set-cookie"]; got != "s1=1; Path=/, s2=2; Path=/" {
		t.Fatalf("response set-cookie = %q, want %q", got, "s1=1; Path=/, s2=2; Path=/")
	}

	trl := ProcessHeaders([]hpack.HeaderField{
		{Name: "grpc-status", Value: "0"},
		{Name: "cookie", Value: "c=3"},
		{Name: "cookie", Value: "d=4"},
		{Name: "set-cookie", Value: "t1=1"},
		{Name: "set-cookie", Value: "t2=2"},
	})
	if got := trl.OrdinaryHeaders["cookie"]; got != "c=3, d=4" {
		t.Fatalf("trailer cookie = %q, want %q", got, "c=3, d=4")
	}
	if got := trl.OrdinaryHeaders["set-cookie"]; got != "t1=1, t2=2" {
		t.Fatalf("trailer set-cookie = %q, want %q", got, "t1=1, t2=2")
	}

	// End-to-end replay via SimulateGRPC must deliver the "; "-joined cookie
	// header so HTTP/2 cookie parsers read every cookie intact.
	gotMD := make(chan metadata.MD, 1)
	srv := &streamingServer{respond: [][]byte{pbMsg("ok")}}
	origHandle := srv.handle
	ln, err := startCustomGRPCServer(t, func(s interface{}, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		gotMD <- md.Copy()
		return origHandle(s, stream)
	})
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	tc := grpcTestCase(ln, []models.GrpcLengthPrefixedMessage{{}})
	tc.GrpcReq.Headers.OrdinaryHeaders = h.OrdinaryHeaders
	if _, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10}); err != nil {
		t.Fatalf("SimulateGRPC: %v", err)
	}
	var md metadata.MD
	select {
	case md = <-gotMD:
	case <-time.After(5 * time.Second):
		t.Fatal("server never received request")
	}
	if vals := md.Get("cookie"); len(vals) != 1 || vals[0] != "session=abc; theme=dark; lang=en" {
		t.Fatalf("replayed cookie = %q, want [\"session=abc; theme=dark; lang=en\"]", vals)
	}
}

func TestProcessHeaders_LinearJoinAtLargeRepeatCounts(t *testing.T) {
	val := strings.Repeat("a", 4000)
	const maxAllocs = 200
	for _, n := range []int{3900, 16000} {
		fields := make([]hpack.HeaderField, n)
		for i := range fields {
			fields[i] = hpack.HeaderField{Name: "x-rep", Value: val}
		}
		wantLen := n*len(val) + (n-1)*2
		var gotLen int
		allocs := testing.AllocsPerRun(2, func() {
			h := ProcessHeaders(fields)
			gotLen = len(h.OrdinaryHeaders["x-rep"])
		})
		if gotLen != wantLen {
			t.Fatalf("n=%d: len = %d, want %d", n, gotLen, wantLen)
		}
		if allocs > maxAllocs {
			t.Fatalf("n=%d: ProcessHeaders averaged %.0f allocs/run, want <= %d (quadratic concatenation regression?)", n, allocs, maxAllocs)
		}
	}
}

func BenchmarkProcessHeaders_Repeated(b *testing.B) {
	val := strings.Repeat("a", 4000)
	for _, n := range []int{3900, 16000} {
		fields := make([]hpack.HeaderField, n)
		for i := range fields {
			fields[i] = hpack.HeaderField{Name: "x-rep", Value: val}
		}
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				h := ProcessHeaders(fields)
				if len(h.OrdinaryHeaders["x-rep"]) == 0 {
					b.Fatal("empty")
				}
			}
		})
	}
}

func startCustomGRPCServer(t *testing.T, handler grpc.StreamHandler) (string, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	g := grpc.NewServer(
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(handler),
	)
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(func() { g.Stop(); _ = ln.Close() })
	return ln.Addr().String(), nil
}
