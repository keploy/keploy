package learn

import (
	"encoding/base64"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestWholeSignedJWTEchoedFromEarlierCallBindsWhole verifies that when an
// earlier in-scope non-client call holds an exact whole signed JWT in both
// runs, a subsequent call echoing that exact whole signed JWT binds the leaf
// whole to the earlier leaf instead of splitting into per-claim bindings that
// cannot be addressed on non-client requests. Fail-closed guards ensure client
// requests, differing payloads, wrapped tokens, declared source rules,
// conflicts, another-scope calls, unread exchanges, and malformed signatures
// all fall through to normal claim-splitting or refusal.
func TestWholeSignedJWTEchoedFromEarlierCallBindsWhole(t *testing.T) {
	base := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	rCall1, fCall1 := base, base.Add(45*time.Second)
	rCall2, fCall2 := rCall1.Add(20*time.Millisecond), fCall1.Add(20*time.Millisecond)

	const (
		rJTI = "9f11a2b3-4c5d-4e6f-8a9b-0c1d2e3f4a5b"
		fJTI = "1a22b3c4-5d6e-4f7a-9b0c-1d2e3f4a5b6c"
		rSig = "recorded-signature-bytes-111111"
		fSig = "round-f--signature-bytes-222222"
	)
	rTok := claimToken(t, map[string]any{"jti": rJTI, "sub": "user-1", "exp": rCall1.Add(time.Hour).Unix()}, rSig)
	fTok := claimToken(t, map[string]any{"jti": fJTI, "sub": "user-1", "exp": fCall1.Add(time.Hour).Unix()}, fSig)

	const (
		srcPath = "body.docs.msgs.0.token"
		dstPath = "body.cmd.pipeline.0.$match.token.$ne"
	)
	placeOf := func(l Leaf, _ bool) (string, bool) {
		return l.Path, l.Path != ""
	}

	makeCall := func(recTok, liveTok string, earlier []Earlier) Input {
		in := iCall(dstPath, String, recTok, liveTok, rCall2, fCall2, iWin(rCall2, fCall2, 2*time.Second), earlier, nil)
		in.PlaceOf = placeOf
		return in
	}

	t.Run("non-client earlier whole signed JWT binds whole", func(t *testing.T) {
		earlier := []Earlier{iSent("mock-100", rCall1, srcPath, String, rTok, fTok)}
		ds := Decide(makeCall(rTok, fTok, earlier))
		if len(ds) != 1 {
			t.Fatalf("Decide returned %d decisions (%s); want 1 whole-JWT decision", len(ds), oDescribe(ds))
		}
		d := ds[0]
		if d.Outcome != OutcomeValue {
			t.Fatalf("outcome = %v (%s); want OutcomeValue", d.Outcome, oDescribe(ds))
		}
		if d.At.String() != dstPath || d.At.Word != -1 || len(d.At.Steps) != 0 {
			t.Fatalf("At = %q (word=%d, steps=%v); want bare %q", d.At.String(), d.At.Word, d.At.Steps, dstPath)
		}
		if d.Recorded != rTok || d.Full != fTok {
			t.Fatalf("Recorded/Full mismatch: got (%q, %q)", d.Recorded, d.Full)
		}
		if d.From.Mock != "mock-100" || d.From.Path != srcPath || d.From.Side != Request || !d.From.Whole || d.From.Client {
			t.Fatalf("From = %+v; want non-client whole Request place mock-100 %s", d.From, srcPath)
		}
		if d.FromAt.String() != srcPath || d.FromAt.Word != -1 || len(d.FromAt.Steps) != 0 {
			t.Fatalf("FromAt = %q (word=%d, steps=%v); want whole %q", d.FromAt.String(), d.FromAt.Word, d.FromAt.Steps, srcPath)
		}
	})

	isWholeBind := func(ds []Decision, rec string) bool {
		return len(ds) == 1 && ds[0].Outcome == OutcomeValue && ds[0].At.Word == -1 && len(ds[0].At.Steps) == 0 && ds[0].Recorded == rec
	}

	t.Run("earlier client request holding raw JWT still claim-splits", func(t *testing.T) {
		recReq := &models.HTTPReq{
			Method: "POST", URL: "http://localhost:8080/session", Timestamp: rCall1,
			Header: map[string]string{"Content-Type": "application/json"},
			Body:   `{"token":"` + rTok + `"}`,
		}
		liveReq := &models.HTTPReq{
			Method: "POST", URL: "http://localhost:8080/session", Timestamp: fCall1,
			Header: map[string]string{"Content-Type": "application/json"},
			Body:   `{"token":"` + fTok + `"}`,
		}
		in := makeCall(rTok, fTok, clientPlaced(t, "post-session-1", recReq, liveReq, fCall1))
		in.Drifts = oClientDrifts()
		ds := Decide(in)
		if isWholeBind(ds, rTok) {
			t.Fatalf("client request must NOT trigger whole-JWT non-client echo bind: %s", oDescribe(ds))
		}
		// Must still bind per-claim from the client request.
		foundClaim := false
		for _, d := range ds {
			if d.Outcome == OutcomeValue && d.From.Client && len(d.At.Steps) > 0 {
				foundClaim = true
			}
		}
		if !foundClaim {
			t.Fatalf("expected normal per-claim binding from client request, got: %s", oDescribe(ds))
		}
	})

	t.Run("earlier non-client JWT with different payload and same signature does not bind whole", func(t *testing.T) {
		otherRec := claimToken(t, map[string]any{"jti": rJTI, "sub": "other-user", "exp": rCall1.Add(time.Hour).Unix()}, rSig)
		otherLive := claimToken(t, map[string]any{"jti": fJTI, "sub": "other-user", "exp": fCall1.Add(time.Hour).Unix()}, fSig)
		earlier := []Earlier{iSent("mock-100", rCall1, srcPath, String, otherRec, otherLive)}
		ds := Decide(makeCall(rTok, fTok, earlier))
		if isWholeBind(ds, rTok) {
			t.Fatalf("different-payload JWT with same signature must NOT bind whole: %s", oDescribe(ds))
		}
		// Even when a later non-client call holds the exact whole JWT, if the
		// signature's earliest source held a different payload, do NOT bind whole.
		earlierMixed := []Earlier{
			iSent("mock-090", rCall1.Add(-5*time.Millisecond), srcPath, String, otherRec, otherLive),
			iSent("mock-100", rCall1, srcPath, String, rTok, fTok),
		}
		dsMixed := Decide(makeCall(rTok, fTok, earlierMixed))
		if isWholeBind(dsMixed, rTok) {
			t.Fatalf("signature bound to earlier different-payload JWT must NOT bind whole: %s", oDescribe(dsMixed))
		}
	})

	t.Run("earlier non-client wrapped Bearer token does not bind whole", func(t *testing.T) {
		earlier := []Earlier{iSent("mock-100", rCall1, "header.Authorization", String, "Bearer "+rTok, "Bearer "+fTok)}
		ds := Decide(makeCall(rTok, fTok, earlier))
		if isWholeBind(ds, rTok) {
			t.Fatalf("wrapped Bearer token must NOT bind whole: %s", oDescribe(ds))
		}
	})

	t.Run("declared clock rule on claim falls through to claim-splitting", func(t *testing.T) {
		earlier := []Earlier{iSent("mock-100", rCall1, srcPath, String, rTok, fTok)}
		in := makeCall(rTok, fTok, earlier)
		in.Source = func(field string) (Source, bool) {
			if field == dstPath+"|jwt.exp" {
				return Source{
					Rule:  "tok-exp@11111111",
					Kind:  SourceClock,
					Clock: models.ClockOffset{Min: time.Hour, Max: time.Hour + time.Second, Res: time.Second},
				}, true
			}
			return Source{}, false
		}
		ds := Decide(in)
		if isWholeBind(ds, rTok) {
			t.Fatalf("declared clock rule on |jwt.exp must fall through to claim-splitting: %s", oDescribe(ds))
		}
	})

	t.Run("declared source rule on whole path falls through", func(t *testing.T) {
		earlier := []Earlier{iSent("mock-100", rCall1, srcPath, String, rTok, fTok)}
		in := makeCall(rTok, fTok, earlier)
		in.Source = func(field string) (Source, bool) {
			if field == dstPath {
				return Source{
					Rule:   "tok-minted@22222222",
					Kind:   SourceMinted,
					Minted: models.MintedForm{MinLen: len(rTok), MaxLen: len(rTok)},
				}, true
			}
			return Source{}, false
		}
		ds := Decide(in)
		if isWholeBind(ds, rTok) {
			t.Fatalf("declared source rule on whole path must fall through: %s", oDescribe(ds))
		}
	})

	t.Run("conflicting earlier signature does not bind whole", func(t *testing.T) {
		altSig := "different-signature-bytes-33333"
		conflictLive := claimToken(t, map[string]any{"jti": fJTI, "sub": "user-1", "exp": fCall1.Add(time.Hour).Unix()}, altSig)
		// mock-090 held the recorded token before the call with a different live
		// signature (conflict); mock-100 holds the exact whole JWT only AFTER
		// the call (recAfter), so dc.word refuses the signature as RefusalConflict.
		earlier := []Earlier{
			iSent("mock-090", rCall1.Add(-10*time.Millisecond), srcPath, String, rTok, conflictLive),
			iSent("mock-100", rCall2.Add(5*time.Millisecond), srcPath, String, rTok, fTok),
		}
		ds := Decide(makeCall(rTok, fTok, earlier))
		if isWholeBind(ds, rTok) {
			t.Fatalf("conflicting earlier signature must NOT bind whole: %s", oDescribe(ds))
		}
	})

	t.Run("another-scope earlier JWT under ModeOwn does not bind whole", func(t *testing.T) {
		e := iSent("mock-100", rCall1, srcPath, String, rTok, fTok)
		e.Own = false
		e.Run = true
		in := makeCall(rTok, fTok, []Earlier{e})
		in.Mode = ModeOwn
		ds := Decide(in)
		if isWholeBind(ds, rTok) {
			t.Fatalf("another-scope earlier JWT under ModeOwn must NOT bind whole: %s", oDescribe(ds))
		}
	})

	t.Run("unread earlier exchange does not bind whole", func(t *testing.T) {
		e := iSent("mock-100", rCall1, srcPath, String, rTok, fTok)
		unread := Earlier{Mock: "mock-095", At: rCall1.Add(-5 * time.Millisecond), Own: true, Unread: "compressed"}
		ds := Decide(makeCall(rTok, fTok, []Earlier{unread, e}))
		if isWholeBind(ds, rTok) {
			t.Fatalf("unread earlier exchange must NOT bind whole: %s", oDescribe(ds))
		}
	})

	t.Run("non-signature suffix or differing signature length does not bind whole", func(t *testing.T) {
		shortSig := base64.RawURLEncoding.EncodeToString([]byte("short"))
		shortTok := fTok[:len(fTok)-len(base64.RawURLEncoding.EncodeToString([]byte(fSig)))] + shortSig
		earlier := []Earlier{iSent("mock-100", rCall1, srcPath, String, rTok, shortTok)}
		ds := Decide(makeCall(rTok, shortTok, earlier))
		if isWholeBind(ds, rTok) {
			t.Fatalf("differing-length JWT signature must NOT bind whole: %s", oDescribe(ds))
		}
	})
}
