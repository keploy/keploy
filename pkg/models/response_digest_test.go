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

	t.Run("SetSpilled attaches hydrator and meta in one call and survives HydrateResponse", func(t *testing.T) {
		raw := []byte("large-spilled-payload-bytes")
		wantSum := sha256.Sum256(raw)
		hydrateCalls := 0
		m := &Mock{Name: "mock-spilled", Kind: HTTP}
		m.SetSpilled(func() (*HTTPResp, []MongoResponse, error) {
			hydrateCalls++
			return &HTTPResp{StatusCode: 200, Body: string(raw)}, nil, nil
		}, int64(len(raw)), wantSum)

		for label, target := range map[string]*Mock{
			"original":    m,
			"shallowCopy": m.ShallowCopy(),
			"deepCopy":    m.DeepCopy(),
		} {
			if !target.HasSpilledResponse() {
				t.Fatalf("%s: expected HasSpilledResponse=true", label)
			}
			n, sum, ok := target.ResponseDigest()
			if !ok || n != int64(len(raw)) || sum != wantSum {
				t.Fatalf("%s: ResponseDigest() = (%d, %x, %v), want (%d, %x, true)", label, n, sum, ok, len(raw), wantSum)
			}
			n2, sum2 := ResponsePayloadDigest(target)
			if hydrateCalls != 0 {
				t.Fatalf("%s: ResponsePayloadDigest invoked hydrator", label)
			}
			if n2 != int64(len(raw)) || sum2 != wantSum {
				t.Fatalf("%s: ResponsePayloadDigest() = (%d, %x), want (%d, %x)", label, n2, sum2, len(raw), wantSum)
			}
		}

		// Hydrating a ShallowCopy must clear its hydrator while preserving
		// precomputed metadata (S2) and leaving the original sibling untouched.
		cp := m.ShallowCopy()
		if err := cp.HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse: %v", err)
		}
		if hydrateCalls != 1 {
			t.Fatalf("hydrateCalls = %d, want 1", hydrateCalls)
		}
		if cp.HasSpilledResponse() {
			t.Fatal("hydrated copy still reports HasSpilledResponse=true")
		}
		if !m.HasSpilledResponse() {
			t.Fatal("hydrating a ShallowCopy mutated the original mock's spilled state")
		}
		if n, sum, ok := cp.ResponseDigest(); !ok || n != int64(len(raw)) || sum != wantSum {
			t.Fatalf("hydrated copy lost precomputed ResponseDigest: got (%d, %x, %v), want (%d, %x, true)",
				n, sum, ok, len(raw), wantSum)
		}
		if n, sum := ResponsePayloadDigest(cp); n != int64(len(raw)) || sum != wantSum {
			t.Fatalf("ResponsePayloadDigest on hydrated copy = (%d, %x), want (%d, %x)", n, sum, len(raw), wantSum)
		}
	})

	t.Run("http BodyRaw follows BodyUndecoded like EffectiveBody", func(t *testing.T) {
		// When BodyUndecoded=false, EffectiveBody() uses Body (ignoring stray BodyRaw).
		decoded := &Mock{
			Name: "decoded-empty",
			Kind: HTTP,
			Spec: MockSpec{HTTPResp: &HTTPResp{StatusCode: 200, BodyUndecoded: false, Body: "", BodyRaw: BinaryBytes("stray")}},
		}
		if n, sum := ResponsePayloadDigest(decoded); n != 0 || sum != sha256.Sum256(nil) {
			t.Fatalf("decoded empty body with stray BodyRaw: got (%d, %x), want (0, empty)", n, sum)
		}
		if n, ok := RecordedResponseBytes(decoded); !ok || n != 0 {
			t.Fatalf("RecordedResponseBytes(decoded) = (%d, %v), want (0, true)", n, ok)
		}

		// When BodyUndecoded=true, EffectiveBody() uses BodyRaw (ignoring stray Body).
		undecodedEmpty := &Mock{
			Name: "undecoded-empty",
			Kind: HTTP,
			Spec: MockSpec{HTTPResp: &HTTPResp{StatusCode: 200, BodyUndecoded: true, Body: "stray", BodyRaw: nil}},
		}
		if n, sum := ResponsePayloadDigest(undecodedEmpty); n != 0 || sum != sha256.Sum256(nil) {
			t.Fatalf("undecoded empty BodyRaw with stray Body: got (%d, %x), want (0, empty)", n, sum)
		}
		if n, ok := RecordedResponseBytes(undecodedEmpty); !ok || n != 0 {
			t.Fatalf("RecordedResponseBytes(undecodedEmpty) = (%d, %v), want (0, true)", n, ok)
		}

		undecodedBin := &Mock{
			Name: "undecoded-bin",
			Kind: HTTP,
			Spec: MockSpec{HTTPResp: &HTTPResp{StatusCode: 200, BodyUndecoded: true, Body: "ignored", BodyRaw: BinaryBytes([]byte{0x00, 0xff})}},
		}
		if n, sum := ResponsePayloadDigest(undecodedBin); n != 2 || sum != sha256.Sum256([]byte{0x00, 0xff}) {
			t.Fatalf("undecoded binary BodyRaw: got (%d, %x), want (2, %x)", n, sum, sha256.Sum256([]byte{0x00, 0xff}))
		}
	})
}

func TestRecordedResponseBytes(t *testing.T) {
	t.Run("http and http2", func(t *testing.T) {
		m1 := &Mock{Kind: HTTP, Spec: MockSpec{HTTPResp: &HTTPResp{Body: "abcdef"}}}
		if n, ok := RecordedResponseBytes(m1); !ok || n != 6 {
			t.Fatalf("HTTP RecordedResponseBytes = (%d, %v), want (6, true)", n, ok)
		}
		m2 := &Mock{Kind: HTTP2, Spec: MockSpec{HTTP2Resp: &HTTP2Resp{Body: "123456789"}}}
		if n, ok := RecordedResponseBytes(m2); !ok || n != 9 {
			t.Fatalf("HTTP2 RecordedResponseBytes = (%d, %v), want (9, true)", n, ok)
		}
	})

	t.Run("generic utf8 and binary padding variants", func(t *testing.T) {
		for _, bin := range [][]byte{{1}, {1, 2}, {1, 2, 3}, {1, 2, 3, 4}} {
			m := &Mock{
				Kind: GENERIC,
				Spec: MockSpec{
					GenericResponses: []Payload{
						{Origin: FromServer, Message: []OutputBinary{
							{Type: String, Data: "OK"},
							{Type: "binary", Data: base64.StdEncoding.EncodeToString(bin)},
						}},
					},
				},
			}
			want := int64(2 + len(bin))
			if n, ok := RecordedResponseBytes(m); !ok || n != want {
				t.Fatalf("bin len %d: RecordedResponseBytes = (%d, %v), want (%d, true)", len(bin), n, ok, want)
			}
		}
	})

	t.Run("resident mongo returns unknown without marshaling; spilled returns precomputed", func(t *testing.T) {
		resident := &Mock{
			Kind: Mongo,
			Spec: MockSpec{MongoResponses: []MongoResponse{{}}},
		}
		if _, ok := RecordedResponseBytes(resident); ok {
			t.Fatal("resident Mongo should return known=false without json.Marshal")
		}
		spilled := &Mock{Kind: Mongo}
		spilled.SetResponseDigest(4096, sha256.Sum256([]byte("mongo")))
		if n, ok := RecordedResponseBytes(spilled); !ok || n != 4096 {
			t.Fatalf("spilled Mongo RecordedResponseBytes = (%d, %v), want (4096, true)", n, ok)
		}
	})

	t.Run("SetSpilledSize records O(1) size with hasDigest=false and unknown size for negative", func(t *testing.T) {
		m := &Mock{Kind: HTTP}
		m.SetSpilledSize(func() (*HTTPResp, []MongoResponse, error) {
			return &HTTPResp{StatusCode: 200, Body: "hello world"}, nil, nil
		}, 11)
		if !m.HasSpilledResponse() {
			t.Fatal("expected HasSpilledResponse=true")
		}
		if n, ok := RecordedResponseBytes(m); !ok || n != 11 {
			t.Fatalf("RecordedResponseBytes = (%d, %v), want (11, true)", n, ok)
		}
		if _, _, ok := m.ResponseDigest(); ok {
			t.Fatal("SetSpilledSize must leave ResponseDigest ok=false")
		}
		cp := m.ShallowCopy()
		if err := cp.HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse: %v", err)
		}
		if n, ok := RecordedResponseBytes(cp); !ok || n != 11 {
			t.Fatalf("post-hydrate RecordedResponseBytes = (%d, %v), want (11, true)", n, ok)
		}

		mongoSpilled := &Mock{Kind: Mongo}
		mongoSpilled.SetSpilledSize(func() (*HTTPResp, []MongoResponse, error) {
			return nil, []MongoResponse{{}}, nil
		}, -1)
		if _, ok := RecordedResponseBytes(mongoSpilled); ok {
			t.Fatal("SetSpilledSize with size < 0 must report RecordedResponseBytes known=false")
		}
		if _, _, ok := mongoSpilled.ResponseDigest(); ok {
			t.Fatal("SetSpilledSize with size < 0 must report ResponseDigest ok=false")
		}
	})
}
