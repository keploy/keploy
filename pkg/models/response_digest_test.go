package models

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"runtime"
	"strings"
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
}

// TestMongoAnswerDigestIsOverEachMessageAsMarshaled: a Mongo answer's digest
// and size are over json.Marshal of each message, in turn, a message Marshal
// refuses left out, as when the digest hashed what Marshal returned.
func TestMongoAnswerDigestIsOverEachMessageAsMarshaled(t *testing.T) {
	msgs := []interface{}{
		&MongoOpMessage{FlagBits: 2, Sections: []string{`{ "SectionSingle msg": {"cursor":{"firstBatch":[{"a":"<b>&</b>\n\t"}]}} }`, "ünï \x00"}, Checksum: 7},
		&MongoOpReply{CursorID: -1, NumberReturned: 1, Documents: []string{`{"ok":1.0}`}},
		nil,
		map[string]interface{}{"raw": json.RawMessage("{\n  \"x\": [1,\n 2]\n}"), "f": 1.5},
		func() {},
		&MongoOpMessage{Sections: []string{strings.Repeat("d", 64<<10)}},
	}
	var want []byte
	m := &Mock{Name: "mongo", Kind: Mongo}
	for _, msg := range msgs {
		m.Spec.MongoResponses = append(m.Spec.MongoResponses, MongoResponse{Header: &MongoHeader{Opcode: 2013}, Message: msg})
		if b, err := json.Marshal(msg); err == nil {
			want = append(want, b...)
		}
	}
	n, sum := ResponsePayloadDigest(m)
	if n != int64(len(want)) || sum != sha256.Sum256(want) {
		t.Fatalf("digest = (%d, %x), want (%d, %x)", n, sum, len(want), sha256.Sum256(want))
	}
}

// TestMongoAnswerDigestMakesNoCopyOfTheAnswer: hashing a 1 MiB Mongo answer
// does not allocate its JSON: Marshal's copy is never made.
func TestMongoAnswerDigestMakesNoCopyOfTheAnswer(t *testing.T) {
	const size = 1 << 20
	m := &Mock{Name: "mongo", Kind: Mongo, Spec: MockSpec{MongoResponses: []MongoResponse{{
		Header: &MongoHeader{Opcode: 2013}, Message: &MongoOpMessage{Sections: []string{strings.Repeat("d", size)}},
	}}}}
	least := uint64(math.MaxUint64)
	for range 8 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		ResponsePayloadDigest(m)
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	if least >= size/2 {
		t.Fatalf("hashing a %d-byte answer allocated %d bytes at least: its JSON was copied", size, least)
	}
}

// TestJSONHashWriterLeavesOutNewlines: however Encode splits what it writes,
// the writer hands it on less its newlines, and takes all of it.
func TestJSONHashWriterLeavesOutNewlines(t *testing.T) {
	var got []byte
	w := jsonHashWriter(func(b []byte) { got = append(got, b...) })
	for _, p := range []string{`{"a":"b"}`, "\n{", `"c":1}` + "\n"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", p, n, err, len(p))
		}
	}
	if want := `{"a":"b"}{"c":1}`; string(got) != want {
		t.Fatalf("handed on %q, want %q", got, want)
	}
}
