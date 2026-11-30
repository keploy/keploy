package models

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestResponsePayloadDigest(t *testing.T) {
	wantHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	t.Run("http body", func(t *testing.T) {
		body := `{"items":[1,2,3],"ok":true}`
		m := &Mock{
			Name: "mock-http",
			Kind: HTTP,
			Spec: MockSpec{HTTPResp: &HTTPResp{StatusCode: 200, Body: body}},
		}
		n, sum := ResponsePayloadDigest(m)
		if n != int64(len(body)) {
			t.Fatalf("served bytes = %d, want %d", n, len(body))
		}
		if got := hex.EncodeToString(sum[:]); got != wantHex([]byte(body)) {
			t.Fatalf("digest = %s, want %s", got, wantHex([]byte(body)))
		}
	})

	t.Run("http2 body", func(t *testing.T) {
		body := `{"config":"loaded"}`
		m := &Mock{
			Name: "mock-http2",
			Kind: HTTP2,
			Spec: MockSpec{HTTP2Resp: &HTTP2Resp{StatusCode: 200, Body: body}},
		}
		n, sum := ResponsePayloadDigest(m)
		if n != int64(len(body)) {
			t.Fatalf("served bytes = %d, want %d", n, len(body))
		}
		if got := hex.EncodeToString(sum[:]); got != wantHex([]byte(body)) {
			t.Fatalf("digest = %s, want %s", got, wantHex([]byte(body)))
		}
	})

	t.Run("generic utf8 and binary payloads", func(t *testing.T) {
		bin := []byte{0x00, 0x01, 0xfe, 0xff}
		txt := "OK\r\n"
		m := &Mock{
			Name: "mock-generic",
			Kind: GENERIC,
			Spec: MockSpec{
				GenericResponses: []Payload{
					{Origin: FromServer, Message: []OutputBinary{{Type: String, Data: txt}}},
					{Origin: FromServer, Message: []OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(bin)}}},
				},
			},
		}
		combined := append([]byte(txt), bin...)
		n, sum := ResponsePayloadDigest(m)
		if n != int64(len(combined)) {
			t.Fatalf("served bytes = %d, want %d", n, len(combined))
		}
		if got := hex.EncodeToString(sum[:]); got != wantHex(combined) {
			t.Fatalf("digest = %s, want %s", got, wantHex(combined))
		}
	})

	t.Run("grpc messages", func(t *testing.T) {
		msg1 := "alpha"
		msg2 := "beta"
		m := &Mock{
			Name: "mock-grpc",
			Kind: GRPC_EXPORT,
			Spec: MockSpec{
				GRPCResp: &GrpcResp{
					Body:               GrpcLengthPrefixedMessage{DecodedData: msg1},
					AdditionalMessages: []GrpcLengthPrefixedMessage{{DecodedData: msg2}},
				},
			},
		}
		combined := []byte(msg1 + msg2)
		n, sum := ResponsePayloadDigest(m)
		if n != int64(len(combined)) {
			t.Fatalf("served bytes = %d, want %d", n, len(combined))
		}
		if got := hex.EncodeToString(sum[:]); got != wantHex(combined) {
			t.Fatalf("digest = %s, want %s", got, wantHex(combined))
		}
	})

	t.Run("spilled response uses precomputed digest without hydrating", func(t *testing.T) {
		raw := []byte("large-spilled-payload-bytes")
		wantSum := sha256.Sum256(raw)
		hydrated := false
		m := &Mock{Name: "mock-spilled", Kind: HTTP}
		m.SetResponseHydrator(func() (*HTTPResp, []MongoResponse, error) {
			hydrated = true
			return &HTTPResp{StatusCode: 200, Body: string(raw)}, nil, nil
		})
		m.SetResponseDigest(int64(len(raw)), wantSum)

		for label, target := range map[string]*Mock{
			"original":    m,
			"shallowCopy": m.ShallowCopy(),
			"deepCopy":    m.DeepCopy(),
		} {
			n, sum := ResponsePayloadDigest(target)
			if hydrated {
				t.Fatalf("%s: ResponsePayloadDigest invoked hydrator", label)
			}
			if n != int64(len(raw)) || sum != wantSum {
				t.Fatalf("%s: got (%d, %x), want (%d, %x)", label, n, sum, len(raw), wantSum)
			}
		}
	})
}
