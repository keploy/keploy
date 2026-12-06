package learn

import (
	"testing"
	"time"
)

// TestWholeCopy_DottedSignedBase64URLToken verifies that two-part signed
// base64url tokens ("<payload>.<hmac>") bind whole to an earlier in-scope
// whole-value source even when the two runs happen to have the same word count
// (ChangedShape == false), and fail closed when malformed, hex/low-entropy, or
// without an earlier in-scope whole source.
func TestWholeCopy_DottedSignedBase64URLToken(t *testing.T) {
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	gap := 60 * time.Second

	// Both tokens have 2 words before '.' and 1 word after '.' (same word
	// count -> ChangedShape == false), while payload lengths differ and the
	// signature half is a high-entropy 43-char base64url HMAC.
	const (
		recTok  = "kepclient_eyJpZCI6IjY5ZjNhYjEyMzQ1NiJ9.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W"
		liveTok = "kepclient_eyJpZCI6IjY5ZjNhYjEyMzQ1Njc4OTAifQ.Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F"
		// Differing word count ('-' and '_' inside the base64url payload/MAC).
		recTokDiffWords  = "kepclient_eyJp-ZCI6_IjEifQ.Qx7K-p2Lm_9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv"
		liveTokDiffWords = "kepclient_eyJpZCI6IjIifQ.Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F"
	)

	t.Run("same_word_count_binds_whole_to_earlier_source", func(t *testing.T) {
		m0At := base.Add(10 * time.Millisecond)
		earlier := []Earlier{{
			Mock: "mock-0", At: m0At, Own: true, Payload: oPayload("mock-0", m0At),
			Seen: []Seen{{Side: Response, Leaf: oText("body.client_id", recTok), Live: liveTok, Place: "body.client_id"}},
		}}
		in := iCall("body.docs.msgs.0.client_id", String, recTok, liveTok, base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), nil, earlier, nil)
		ds := Decide(in)
		if len(ds) != 1 {
			t.Fatalf("got %d decisions (%s), want 1 whole-value decision", len(ds), oDescribe(ds))
		}
		d := ds[0]
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-0" || d.At.Word >= 0 {
			t.Fatalf("got %+v (%s); want whole OutcomeValue bound to mock-0", d, oDescribe(ds))
		}
	})

	t.Run("differing_word_count_binds_whole_to_earlier_source", func(t *testing.T) {
		m0At := base.Add(10 * time.Millisecond)
		earlier := []Earlier{{
			Mock: "mock-0", At: m0At, Own: true, Payload: oPayload("mock-0", m0At),
			Seen: []Seen{{Side: Response, Leaf: oText("body.client_id", recTokDiffWords), Live: liveTokDiffWords, Place: "body.client_id"}},
		}}
		in := iCall("body.docs.msgs.0.client_id", String, recTokDiffWords, liveTokDiffWords, base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), nil, earlier, nil)
		ds := Decide(in)
		if len(ds) != 1 {
			t.Fatalf("got %d decisions (%s), want 1 whole-value decision", len(ds), oDescribe(ds))
		}
		d := ds[0]
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-0" || d.At.Word >= 0 {
			t.Fatalf("got %+v (%s); want whole OutcomeValue bound to mock-0", d, oDescribe(ds))
		}
	})

	t.Run("no_earlier_whole_source_does_not_bind_via_wholeCopy", func(t *testing.T) {
		in := iCall("body.docs.msgs.0.client_id", String, recTok, liveTok, base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), nil, nil, nil)
		ds := Decide(in)
		for _, d := range ds {
			if d.Outcome == OutcomeValue {
				t.Fatalf("unexpected OutcomeValue without earlier source: %s", oDescribe(ds))
			}
		}
	})

	t.Run("dottedSignedToken_guards", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			rec, live string
			want      bool
		}{
			{"valid signed base64url token", recTok, liveTok, true},
			{"valid with differing word counts", recTokDiffWords, liveTokDiffWords, true},
			{"3-part JWT rejected", "aaa.bbb.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", "ccc.ddd.Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F", false},
			{"no dot rejected", "Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", "Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F", false},
			{"unchanged payload rejected", "samepayload.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", "samepayload.Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F", false},
			{"unchanged signature rejected", "payloadA.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", "payloadB.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", false},
			{"mismatched signature length rejected", "payloadA.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", "payloadB.Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6", false},
			{"pure hex signature rejected", "payloadA.0123456789abcdef0123456789abcdef01234567", "payloadB.fedcba9876543210fedcba9876543210fedcba98", false},
			{"short low-entropy signature rejected", "payloadA.Ab12", "payloadB.Cd34", false},
			{"base64 English text signature rejected", "payloadA.dGhpcyBpcyBwbGFpbiBlbmdsaXNoIHRleHQgdGhhdCBkZWNvZGVz", "payloadB.YW5vdGhlciBwbGFpbiBlbmdsaXNoIHRleHQgdGhhdCBkZWNvZGVz", false},
			{"shared prefix counter rejected", "tenant1.us-east-1-cluster-primary-01", "tenant2.us-east-1-cluster-primary-02", false},
			{"shared suffix counter rejected", "tenant1.01-us-east-1-cluster-primary", "tenant2.02-us-east-1-cluster-primary", false},
			{"non-base64url char rejected", "payload A.Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", "payload B.Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F", false},
			{"empty half rejected", ".Qx7Kp2Lm9Nv4Rz8Tw1Yb6Cd3Fg5Hj0Mn2Pq8St4Uv6W", ".Zm4Xn8Bc2Df6Gh0Jk4Lp8Qr2St6Vw0Xy4Za8Cb2Ed6F", false},
		} {
			if got := dottedSignedToken(tc.rec, tc.live); got != tc.want {
				t.Errorf("%s: dottedSignedToken = %v, want %v", tc.name, got, tc.want)
			}
		}
	})
}
