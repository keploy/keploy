package dynamicval

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestKnownSet_TimeOrder_PostThenGetVsGetThenPost(t *testing.T) {
	u1 := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	u2 := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	uInb := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"

	// Out-of-order visitation: t=200 merged BEFORE t=100; chronological timestamps
	// still decide FromOutside.
	ks := NewKnownSet()
	ks.AddInbound(uInb)

	// Mock B (t=200): GET /orders returns list containing U1 (minted earlier at t=100),
	// and sends U2 (brought earlier at t=100).
	reqB := NewKnownSet()
	reqB.AddRequest(u2)
	respB := NewKnownSet()
	respB.AddAnswer(u1)
	ks.MergeMockOriginAt(reqB, respB, 200, 200)

	// Mock A (t=100): POST /orders sends U1 (and echoes U1), GET /seed returns U2.
	reqA := NewKnownSet()
	reqA.AddRequest(u1)
	respA := NewKnownSet()
	respA.AddAnswer(u1) // same-mock echo -> excluded
	respA.AddAnswer(u2) // brought by answer at t=100 < req at t=200
	ks.MergeMockOriginAt(reqA, respA, 100, 100)

	// Check both before Freeze() and after Freeze().
	for _, phase := range []string{"mutable", "frozen"} {
		if phase == "frozen" {
			ks.Freeze()
		}
		if ks.FromOutside(u1) {
			t.Fatalf("%s: U1 minted in POST at t=100 then listed in GET at t=200 must have FromOutside=false", phase)
		}
		if !ks.InRecordedSet(u1) {
			t.Fatalf("%s: U1 must have InRecordedSet=true", phase)
		}
		if !ks.FromOutside(u2) {
			t.Fatalf("%s: U2 returned at t=100 before POST at t=200 must have FromOutside=true", phase)
		}
		if !ks.InRecordedSet(u2) {
			t.Fatalf("%s: U2 must have InRecordedSet=true", phase)
		}
		if !ks.FromOutside(uInb) {
			t.Fatalf("%s: explicitly added inbound UUID must always have FromOutside=true", phase)
		}
	}

	// Untimed wrapper MergeMockOrigin preserves recorded call order.
	ksUntimed := NewKnownSet()
	r1, p1 := NewKnownSet(), NewKnownSet()
	r1.AddRequest(u1)
	ksUntimed.MergeMockOrigin(r1, p1) // seq=1: POST sends U1
	r2, p2 := NewKnownSet(), NewKnownSet()
	p2.AddAnswer(u1)
	p2.AddAnswer(u2)
	ksUntimed.MergeMockOrigin(r2, p2) // seq=2: GET lists U1 and U2
	r3, p3 := NewKnownSet(), NewKnownSet()
	r3.AddRequest(u2)
	ksUntimed.MergeMockOrigin(r3, p3) // seq=3: POST sends U2
	ksUntimed.Freeze()

	if ksUntimed.FromOutside(u1) {
		t.Fatal("untimed MergeMockOrigin: U1 sent at seq=1 then listed at seq=2 must have FromOutside=false")
	}
	if !ksUntimed.FromOutside(u2) {
		t.Fatal("untimed MergeMockOrigin: U2 listed at seq=2 then sent at seq=3 must have FromOutside=true")
	}
}

func TestKnownSet_JWTAndBase64JSONOneLevelDecode(t *testing.T) {
	uuidA := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	uuidB := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	uuidC := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"
	uuidDepth2 := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f44"

	// 1. Inbound JWT carrying sub=UUID-A and tenant_id=UUID-B.
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + uuidA + `","tenant_id":"` + uuidB + `"}`))
	jwtTok := hdr + "." + pay + ".signaturebytes123456"

	inb := NewKnownSet()
	inb.AddInboundTokensFromText("Authorization: Bearer " + jwtTok)
	inb.Freeze()

	if !inb.FromOutside(uuidA) || !inb.FromOutside(uuidB) {
		t.Fatalf("inbound JWT claims missed: sub=%v tenant_id=%v", inb.FromOutside(uuidA), inb.FromOutside(uuidB))
	}
	// Swapping tenant_id for sub must be refused by MatchValue.
	if _, ok := MatchValue(uuidB, uuidA, Options{IsKnownValue: inb.FromOutside}); ok {
		t.Fatal("swapping tenant_id for sub from inbound JWT must be refused")
	}

	// 2. Pub/Sub push message.data base64 JSON carrying order_id=UUID-C,
	// plus a depth-2 nested base64 JSON carrying uuidDepth2 (must NOT recurse to depth 2).
	innerB64 := base64.StdEncoding.EncodeToString([]byte(`{"deep":"` + uuidDepth2 + `"}`))
	pubsubData := base64.StdEncoding.EncodeToString([]byte(`{"order_id":"` + uuidC + `","nested":"` + innerB64 + `"}`))
	pushBody := `{"message":{"data":"` + pubsubData + `","messageId":"msg-123456"}}`

	ps := NewKnownSet()
	ps.AddInboundTokensFromText(pushBody)
	ps.Freeze()

	if !ps.FromOutside(uuidC) {
		t.Fatalf("Pub/Sub base64 JSON order_id %s missed in FromOutside", uuidC)
	}
	if ps.FromOutside(uuidDepth2) {
		t.Fatalf("depth-2 nested base64 JSON %s must NOT be decoded past 1 level", uuidDepth2)
	}

	// 3. Base64 JSON > 64 KiB cap is bounded and ignored safely.
	oversizeJSON := `{"pad":"` + strings.Repeat("a", 70*1024) + `","id":"` + uuidDepth2 + `"}`
	oversizeB64 := base64.StdEncoding.EncodeToString([]byte(oversizeJSON))
	bounded := NewKnownSet()
	bounded.AddAnswerTokensFromText(`{"blob":"` + oversizeB64 + `"}`)
	bounded.Freeze()
	if bounded.FromOutside(uuidDepth2) {
		t.Fatal("base64 JSON > 64 KiB should not be decoded")
	}
}

func TestKnownSet_EmbeddedLengthPrefixedUUIDs(t *testing.T) {
	uuidProto := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c51"
	uuidAvro := "7d2b4e91-3c8a-4f12-9a6e-5b0d8c3f1a24"
	uuidHex := "e8b3d1495a7c4f208e941c6a3b7d9e02"

	ks := NewKnownSet()
	// Protobuf / JDK length-prefixed string: 0x24 == '$' immediately before 36-char UUID.
	// Avro zigzag(36) == 0x48 == 'H' immediately before 36-char UUID.
	// MySQL 0x<32-hex> binary UUID literal.
	ks.AddAnswerTokensFromText("\x0a$" + uuidProto + "\x12H" + uuidAvro + " 0x" + uuidHex)
	ks.Freeze()

	if !ks.FromOutside(uuidProto) {
		t.Fatalf("length-prefixed $<uuid> (%s) missed in FromOutside", uuidProto)
	}
	if !ks.FromOutside(strings.ReplaceAll(uuidProto, "-", "")) {
		t.Fatal("dashless canonical form of $<uuid> missed")
	}
	if !ks.FromOutside(uuidAvro) {
		t.Fatalf("Avro H<uuid> (%s) missed in FromOutside", uuidAvro)
	}
	if !ks.FromOutside("e8b3d149-5a7c-4f20-8e94-1c6a3b7d9e02") {
		t.Fatalf("MySQL 0x<32-hex> literal (%s) missed in FromOutside", uuidHex)
	}
}

func TestKnownSet_SameTokenAnswerOrigin_ZeroAmbiguousEndpointRefused(t *testing.T) {
	tokA := "kX9fQ2LmB7tRw3Zp8aBcDeFg11"
	tokB := "dBjftJeZ4CVPmB92mNpQrStU22"
	fresh := "zM4vN8cX2bL9qW7eR5tY1uIo33"

	ks := NewKnownSet()
	// Same token returned by two different endpoints -> ambiguous endpoint hash 0.
	r1, p1 := NewKnownSet(), NewKnownSet()
	p1.AddTokenAnswer("http:POST:auth1.example.com:/token", tokA)
	ks.MergeMockOriginAt(r1, p1, 1, 1)

	r2, p2 := NewKnownSet(), NewKnownSet()
	p2.AddTokenAnswer("http:POST:auth2.example.com:/token", tokA)
	ks.MergeMockOriginAt(r2, p2, 2, 2)

	// Another token also seen at two different endpoints -> also gets endpoint hash 0.
	r3, p3 := NewKnownSet(), NewKnownSet()
	p3.AddTokenAnswer("http:POST:auth1.example.com:/token", tokB)
	ks.MergeMockOriginAt(r3, p3, 3, 3)

	r4, p4 := NewKnownSet(), NewKnownSet()
	p4.AddTokenAnswer("http:POST:auth2.example.com:/token", tokB)
	ks.MergeMockOriginAt(r4, p4, 4, 4)

	ks.Freeze()

	if ks.SameTokenAnswerOrigin(tokA, tokB) {
		t.Fatal("two tokens with ambiguous endpoint hash 0 must NOT match SameTokenAnswerOrigin")
	}
	if ks.SameTokenAnswerOrigin(tokA, fresh) {
		t.Fatal("token with ambiguous endpoint hash 0 must NOT allow rotation")
	}
}

func TestKnownSet_InboundFieldValueHashAndExtraction(t *testing.T) {
	// 1. Direct AddInboundFieldValue / HasInboundFieldValue (mutable + frozen),
	//    field-name normalization (camelCase vs snake_case), UUID canonical form,
	//    and MergeOutsideFrom preservation.
	direct := NewKnownSet()
	uDashed := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	uDashless := "a3f8c21e9b4d4e7a8c1f2d6e9a0b4c11"
	direct.AddInboundFieldValue("seats_taken", "3")
	direct.AddInboundFieldValue("threadId", "1")
	direct.AddInboundFieldValue("retention_ms", "500")
	direct.AddInboundFieldValue("request_id", uDashed)

	checkDirect := func(phase string, s *KnownSet) {
		if !s.HasInboundFieldValues() {
			t.Fatalf("%s: expected HasInboundFieldValues=true", phase)
		}
		if !s.HasInboundFieldValue("seats_taken", "3") || !s.HasInboundFieldValue("seatsTaken", "3") || !s.HasInboundFieldValue("body.seats-taken", "3") {
			t.Fatalf("%s: expected normalized seats_taken/seatsTaken=3 match", phase)
		}
		if s.HasInboundFieldValue("seats_taken", "4") || s.HasInboundFieldValue("other_field", "3") {
			t.Fatalf("%s: unexpected match for different value or different field", phase)
		}
		if !s.HasInboundFieldValue("thread_id", "1") || !s.HasInboundFieldValue("threadId", "1") {
			t.Fatalf("%s: expected thread_id/threadId=1 match", phase)
		}
		if !s.HasInboundFieldValue("retentionMs", "500") || !s.HasInboundFieldValue("retention_ms", "500") {
			t.Fatalf("%s: expected retentionMs/retention_ms=500 match", phase)
		}
		if !s.HasInboundFieldValue("requestId", uDashless) {
			t.Fatalf("%s: expected canonical dashless UUID match for requestId", phase)
		}
		if s.FromOutside("3") || s.FromOutside("1") || s.FromOutside("500") {
			t.Fatalf("%s: short values from AddInboundFieldValue must NOT pollute global FromOutside", phase)
		}
	}

	// Short JSON scalars (< 6 chars) must NOT pollute global FromOutside while
	// still matching under their own field name.
	shortKS := NewKnownSet()
	shortKS.AddInboundTokensFromText(`{"page":1,"limit":10,"active":true,"country":"US"}`)
	shortKS.Freeze()
	for _, tok := range []string{"1", "10", "true", "US"} {
		if shortKS.FromOutside(tok) {
			t.Fatalf("short request token %q must not be marked FromOutside", tok)
		}
	}
	if !shortKS.HasInboundFieldValue("limit", "10") || !shortKS.HasInboundFieldValue("country", "US") {
		t.Fatal("short request scalars must still match under their own field name")
	}

	// Document-order determinism: >4096 JSON fields must keep the exact first
	// 4096 fields in document order across 20 consecutive builds.
	var big strings.Builder
	big.WriteByte('{')
	for i := 0; i < 5000; i++ {
		if i > 0 {
			big.WriteByte(',')
		}
		fmt.Fprintf(&big, `"k%d_taken":"%d"`, i, i)
	}
	big.WriteByte('}')
	bigBody := big.String()
	for build := 0; build < 20; build++ {
		ksBig := NewKnownSet()
		ksBig.AddInboundTokensFromText(bigBody)
		ksBig.Freeze()
		if !ksBig.HasInboundFieldValue("k0_taken", "0") ||
			!ksBig.HasInboundFieldValue("k17_taken", "17") ||
			!ksBig.HasInboundFieldValue("k4095_taken", "4095") {
			t.Fatalf("build %d: first 4096 fields must always be retained deterministically", build)
		}
		if ksBig.HasInboundFieldValue("k4096_taken", "4096") || ksBig.HasInboundFieldValue("k4999_taken", "4999") {
			t.Fatalf("build %d: fields past 4096 must always be excluded deterministically", build)
		}
	}

	checkDirect("mutable", direct)
	direct.Freeze()
	checkDirect("frozen", direct)

	// Writes after Freeze must be ignored.
	direct.AddInboundFieldValue("after_freeze", "999")
	if direct.HasInboundFieldValue("after_freeze", "999") {
		t.Fatal("writes after Freeze must be ignored")
	}

	// MergeOutsideFrom preserves inbound field values across mutable/frozen merges.
	merged := NewKnownSet()
	merged.MergeOutsideFrom(direct)
	merged.Freeze()
	checkDirect("merged-frozen", merged)

	// Concurrent lock-free reads after Freeze must be race-free.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if !direct.HasInboundFieldValue("seatsTaken", "3") || direct.HasInboundFieldValue("other", "3") {
					t.Errorf("concurrent read mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()

	// 2. Automatic extraction via AddInboundTokensFromText: JSON (nested + scalars).
	js := NewKnownSet()
	js.AddInboundTokensFromText(`{"seats_taken":3,"start_time":100,"delivery_time":"12:30","size_us":9,"retention_ms":500,"thread_id":1,"code":"4711","nested":{"active":true}}`)
	js.Freeze()
	for _, tc := range [][2]string{
		{"seats_taken", "3"},
		{"seatsTaken", "3"},
		{"start_time", "100"},
		{"delivery_time", "12:30"},
		{"size_us", "9"},
		{"retention_ms", "500"},
		{"retentionMs", "500"},
		{"thread_id", "1"},
		{"threadId", "1"},
		{"code", "4711"},
		{"active", "true"},
	} {
		if !js.HasInboundFieldValue(tc[0], tc[1]) {
			t.Fatalf("JSON extraction missed (%q, %q)", tc[0], tc[1])
		}
	}
	if js.HasInboundFieldValue("code", "4712") || js.HasInboundFieldValue("duration_ms", "500") {
		t.Fatal("JSON extraction matched wrong value or wrong field name")
	}

	// 3. Automatic extraction via AddInboundTokensFromText: URL query string.
	qs := NewKnownSet()
	qs.AddInboundTokensFromText("http://app/book?seats_taken=3&code=4711&thread_id=1&delivery_time=12%3A30")
	qs.Freeze()
	for _, tc := range [][2]string{
		{"seats_taken", "3"},
		{"code", "4711"},
		{"thread_id", "1"},
		{"delivery_time", "12:30"},
	} {
		if !qs.HasInboundFieldValue(tc[0], tc[1]) {
			t.Fatalf("URL query extraction missed (%q, %q)", tc[0], tc[1])
		}
	}
	if qs.HasInboundFieldValue("thread_id", "2") || qs.HasInboundFieldValue("seats_taken", "1") {
		t.Fatal("URL query extraction matched wrong value")
	}

	// 4. Automatic extraction via AddInboundTokensFromText: key=value / logfmt text.
	kv := NewKnownSet()
	kv.AddInboundTokensFromText(`delivery_time=100 retention_ms=500 note="hello world" code='4711'`)
	kv.Freeze()
	for _, tc := range [][2]string{
		{"delivery_time", "100"},
		{"retention_ms", "500"},
		{"note", "hello world"},
		{"code", "4711"},
	} {
		if !kv.HasInboundFieldValue(tc[0], tc[1]) {
			t.Fatalf("key=value extraction missed (%q, %q)", tc[0], tc[1])
		}
	}
	if kv.HasInboundFieldValue("retention_ms", "501") || kv.HasInboundFieldValue("size_us", "100") {
		t.Fatal("key=value extraction matched wrong value or wrong field name")
	}
}
