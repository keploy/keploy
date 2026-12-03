package learn

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func claimClockJWT(iat, exp time.Time, sid, jti, sig string) string {
	enc := base64.RawURLEncoding
	payload := `{"sub":"user-1","kind":"session","iat":` + strconv.FormatInt(iat.Unix(), 10) +
		`,"exp":` + strconv.FormatInt(exp.Unix(), 10) +
		`,"sid":"` + sid + `","jti":"` + jti + `"}`
	return enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString([]byte(payload)) + "." +
		enc.EncodeToString([]byte(sig))
}

func TestDeclaredClockRuleOnJWTClaim(t *testing.T) {
	rAt, fAt := oAt, oAt.Add(61*time.Second)
	rRead, fRead := rAt.Add(-300*time.Millisecond), fAt.Add(-200*time.Millisecond)
	const (
		ttl        = 720 * time.Hour
		rSid, fSid = "a28e16aa-953f-4f5c-8328-99cf6f3cf6dc", "b38e16aa-953f-4f5c-8328-99cf6f3cf6dd"
		rJti, fJti = "791c6d6c-6ecb-4c86-af82-935d73e5717a", "891c6d6c-6ecb-4c86-af82-935d73e5717b"
	)
	secs := func(tm time.Time) string { return strconv.FormatInt(tm.Unix(), 10) }
	rExp, fExp := rRead.Add(ttl), fRead.Add(ttl)

	expRule := models.DeclaredSource{
		Rule:  "tok-exp@12345678",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.exp",
		Clock: &models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second},
	}
	iatRule := models.DeclaredSource{
		Rule:  "tok-iat@87654321",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.iat",
		Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second},
	}
	placeOf := func(path string) (string, bool) { return path, true }

	rec := claimClockJWT(rRead, rExp, rSid, rJti, "recorded-signature-bytes-32char!")
	live := claimClockJWT(fRead, fExp, fSid, fJti, "this-run-signature-bytes-32char!")

	for _, timeForm := range []bool{false, true} {
		mode := "strict"
		if timeForm {
			mode = "default"
		}

		t.Run(mode+"/settles pick and another-scope on declared claim while leaving other claims normal", func(t *testing.T) {
			earlier := append(
				oServed("mock-ans", false, false, Response,
					oText("body.expires", secs(rExp)), secs(fExp), 2*time.Second),
				oServed("mock-other", true, false, Request,
					oText("body.other_tok", claimClockJWT(rRead, rExp, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "other-sig-bytes-for-test-32char!")),
					claimClockJWT(fRead, fExp, "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444", "other-sig-live-for-test-32char!"),
					3*time.Second)...,
			)
			client := Earlier{
				Mock:     "test case c1",
				Given:    true,
				Gave:     true,
				Own:      true,
				incoming: true,
				Seen:     []Seen{{Side: Request, Leaf: oText("body.exp", secs(rExp)), Live: secs(fExp), Place: "body.exp"}},
			}
			earlier = append(earlier, client)

			in := iCall("body.token", String, rec, live, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), earlier, nil)
			in.TimeForm = timeForm
			in.Caps.ClaimByForm = true
			in.Source = DeclaredSources([]models.DeclaredSource{expRule, iatRule}, placeOf)

			ds := Decide(in)
			dExp := oWord(t, ds, secs(rExp), secs(fExp))
			if dExp.Outcome != OutcomeClock || dExp.Clock == nil || dExp.Clock.Claim != "exp" || !dExp.Clock.Declared || dExp.Clock.Res != time.Second || dExp.Clock.Min != ttl {
				t.Fatalf("exp claim (%s): got %s; want OutcomeClock with Claim=exp Declared=true Min=%v Res=1s", mode, oDescribe(ds), ttl)
			}
			if timeForm && dExp.Clock.Form == "" {
				t.Fatalf("exp claim (default): got Form==''; want non-empty Form")
			}
			if !timeForm && dExp.Clock.Form != "" {
				t.Fatalf("exp claim (strict): got Form=%q; want ''", dExp.Clock.Form)
			}
			dIat := oWord(t, ds, secs(rRead), secs(fRead))
			if dIat.Outcome != OutcomeClock || dIat.Clock == nil || dIat.Clock.Claim != "iat" || !dIat.Clock.Declared || dIat.Clock.Res != time.Second {
				t.Fatalf("iat claim (%s): got %s; want OutcomeClock with Claim=iat Declared=true Res=1s", mode, oDescribe(ds))
			}
			if timeForm && dIat.Clock.Form == "" {
				t.Fatalf("iat claim (default): got Form==''; want non-empty Form")
			}
			if !timeForm && dIat.Clock.Form != "" {
				t.Fatalf("iat claim (strict): got Form=%q; want ''", dIat.Clock.Form)
			}
			// Non-clock claims (jti, sid) must NOT be refused by clockOnly; they remain fresh.
			for _, w := range [][2]string{{"791c6d6c", "891c6d6c"}, {"a28e16aa", "b38e16aa"}} {
				if d := oWord(t, ds, w[0], w[1]); d.Outcome != OutcomeFresh {
					t.Fatalf("non-clock claim word %s (%s): got %s; want OutcomeFresh (clockOnly must stay off)", w[0], mode, oDescribe(ds))
				}
			}
		})

		t.Run(mode+"/out of declared range in R or F settles by form in default and refuses in strict", func(t *testing.T) {
			badRec := claimClockJWT(rRead, rRead.Add(24*time.Hour), rSid, rJti, "recorded-signature-bytes-32char!")
			in := iCall("body.token", String, badRec, live, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), nil, nil)
			in.TimeForm = timeForm
			in.Caps.ClaimByForm = true
			in.Source = DeclaredSources([]models.DeclaredSource{expRule, iatRule}, placeOf)

			ds := Decide(in)
			dExp := oWord(t, ds, secs(rRead.Add(24*time.Hour)), secs(fExp))
			if timeForm {
				if dExp.Outcome != OutcomeClock || dExp.Clock == nil || dExp.Clock.Form == "" || dExp.Clock.Claim != "exp" || !dExp.Clock.Declared {
					t.Fatalf("out-of-range exp in R (default): got %s; want form-checked OutcomeClock", oDescribe([]Decision{dExp}))
				}
			} else if dExp.Outcome != OutcomeRefused || dExp.Refusal == nil || dExp.Refusal.Kind != RefusalNoClockRead {
				t.Fatalf("out-of-range exp in R (strict): got %s; want RefusalNoClockRead", oDescribe([]Decision{dExp}))
			}

			badLive := claimClockJWT(fRead, fRead.Add(24*time.Hour), fSid, fJti, "this-run-signature-bytes-32char!")
			inF := iCall("body.token", String, rec, badLive, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), nil, nil)
			inF.TimeForm = timeForm
			inF.Caps.ClaimByForm = true
			inF.Source = DeclaredSources([]models.DeclaredSource{expRule, iatRule}, placeOf)

			dsF := Decide(inF)
			dExpF := oWord(t, dsF, secs(rExp), secs(fRead.Add(24*time.Hour)))
			if timeForm {
				if dExpF.Outcome != OutcomeClock || dExpF.Clock == nil || dExpF.Clock.Form == "" || dExpF.Clock.Claim != "exp" || !dExpF.Clock.Declared {
					t.Fatalf("out-of-range exp in F (default): got %s; want form-checked OutcomeClock", oDescribe([]Decision{dExpF}))
				}
			} else if dExpF.Outcome != OutcomeRefused || dExpF.Refusal == nil || dExpF.Refusal.Kind != RefusalNoClockRead {
				t.Fatalf("out-of-range exp in F (strict): got %s; want RefusalNoClockRead", oDescribe([]Decision{dExpF}))
			}

			// Under strict, a plain-now claim (iat) outside its declared range is refused;
			// under default, an in-form instant settles by form with Declared=true.
			wrongIatRule := models.DeclaredSource{
				Rule:  "tok-iat-wrong@99999999",
				Kind:  models.DeclaredSourceClock,
				Field: "body.token|jwt.iat",
				Clock: &models.ClockOffset{Min: 2 * time.Hour, Max: 2*time.Hour + time.Second, Res: time.Second},
			}
			inWrong := iCall("body.token", String, rec, live, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), nil, nil)
			inWrong.TimeForm = timeForm
			inWrong.Caps.ClaimByForm = true
			inWrong.Source = DeclaredSources([]models.DeclaredSource{expRule, wrongIatRule}, placeOf)

			dsWrong := Decide(inWrong)
			dIatWrong := oWord(t, dsWrong, secs(rRead), secs(fRead))
			if timeForm {
				if dIatWrong.Outcome != OutcomeClock || dIatWrong.Clock == nil || dIatWrong.Clock.Form == "" || !dIatWrong.Clock.Declared {
					t.Fatalf("plain-now iat outside declared range (default): got %s; want form-checked OutcomeClock", oDescribe([]Decision{dIatWrong}))
				}
			} else if dIatWrong.Outcome != OutcomeRefused || dIatWrong.Refusal == nil || dIatWrong.Refusal.Kind != RefusalNoClockRead {
				t.Fatalf("plain-now iat outside declared range (strict): got %s; want RefusalNoClockRead", oDescribe([]Decision{dIatWrong}))
			}
		})
	}

	t.Run("adapter without ClaimByForm cap refuses declared claim clock fail-closed", func(t *testing.T) {
		in := iCall("body.token", String, rec, live, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), nil, nil)
		in.TimeForm = false
		in.Caps.ClaimByForm = false
		in.Source = DeclaredSources([]models.DeclaredSource{expRule, iatRule}, placeOf)

		ds := Decide(in)
		dExp := oWord(t, ds, secs(rExp), secs(fExp))
		if dExp.Outcome != OutcomeRefused || dExp.Refusal == nil || dExp.Refusal.Kind != RefusalCannotCheck {
			t.Fatalf("without ClaimByForm cap: got %s; want RefusalCannotCheck", oDescribe([]Decision{dExp}))
		}
	})

	t.Run("ReplayClocks and CheckClockReadForm enforce form in default and range in strict", func(t *testing.T) {
		for _, timeForm := range []bool{false, true} {
			clocks := ReplayClocks(
				[]models.DeclaredSource{expRule},
				nil, true, timeForm,
				func(leaf string) (Leaf, bool) {
					if leaf == "body.token" {
						return Leaf{Path: "body.token", Type: String, Value: rec}, true
					}
					return Leaf{}, false
				},
				Span{From: rAt.Add(-time.Second), To: rAt},
			)
			k := ClaimClockKey("body.token", "exp")
			off, ok := clocks[k]
			if !ok || off.Claim != "exp" || !off.Declared {
				t.Fatalf("ReplayClocks(timeForm=%v) = %+v; want key %q with Claim=exp Declared=true", timeForm, clocks, k)
			}
			if timeForm {
				if off.Form == "" {
					t.Fatalf("ReplayClocks(timeForm=true) = %+v; want non-empty Form", clocks)
				}
			} else if off.Min != ttl || off.Res != time.Second || off.Form != "" {
				t.Fatalf("ReplayClocks(timeForm=false) = %+v; want range-checked Min=%v Res=1s Form=''", clocks, ttl)
			}
			liveSpan := Span{From: fAt.Add(-900 * time.Millisecond), To: fAt}
			if held, why := CheckClockReadForm(k, off, Leaf{Path: "body.token", Type: String, Value: live}, liveSpan, true, timeForm); !held {
				t.Fatalf("in-range live JWT refused (timeForm=%v): %s", timeForm, why)
			}
			badLive := claimClockJWT(fRead, fRead.Add(24*time.Hour), fSid, fJti, "this-run-signature-bytes-32char!")
			if held, why := CheckClockReadForm(k, off, Leaf{Path: "body.token", Type: String, Value: badLive}, liveSpan, true, timeForm); held != timeForm {
				t.Fatalf("CheckClockReadForm(timeForm=%v, out-of-range in-form) = (%v, %q); want %v", timeForm, held, why, timeForm)
			}
			if held, _ := CheckClockReadForm(k, off, Leaf{Path: "body.token", Type: String, Value: "not-a-jwt"}, liveSpan, true, timeForm); held {
				t.Fatalf("FALSE PASS (timeForm=%v): non-JWT accepted", timeForm)
			}
			if held, _ := CheckClockReadForm(k, off, Leaf{Path: "body.token", Type: Number, Value: live}, liveSpan, true, timeForm); held {
				t.Fatalf("FALSE PASS (timeForm=%v): non-string leaf accepted", timeForm)
			}
		}

		// Non-JWT recorded leaf keeps a fail-closed Empty() entry so verbatim stale comparison cannot pass.
		clocksNonJWT := ReplayClocks(
			[]models.DeclaredSource{expRule},
			nil, true, false,
			func(leaf string) (Leaf, bool) {
				return Leaf{Path: leaf, Type: String, Value: "not-a-jwt"}, true
			},
			Span{From: rAt.Add(-time.Second), To: rAt},
		)
		k := ClaimClockKey("body.token", "exp")
		if off, ok := clocksNonJWT[k]; !ok || !off.Empty() {
			t.Fatalf("ReplayClocks on non-JWT = %+v; want fail-closed Empty() entry", clocksNonJWT)
		}

		// Signed JWT whose recorded target claim is not an instant keeps a
		// fail-closed Empty() entry in both time modes.
		enc := base64.RawURLEncoding
		nonInstantTok := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
			enc.EncodeToString([]byte(`{"sub":"user-1","exp":"not-a-timestamp"}`)) + "." +
			enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
		for _, timeForm := range []bool{false, true} {
			clocksNonInstant := ReplayClocks(
				[]models.DeclaredSource{expRule},
				nil, true, timeForm,
				func(leaf string) (Leaf, bool) {
					return Leaf{Path: leaf, Type: String, Value: nonInstantTok}, true
				},
				Span{From: rAt.Add(-time.Second), To: rAt},
			)
			if off, ok := clocksNonInstant[k]; !ok || !off.Empty() {
				t.Fatalf("ReplayClocks(timeForm=%v) on non-instant claim = %+v; want fail-closed Empty() entry", timeForm, clocksNonInstant)
			}
		}
	})

	t.Run("one-sided declared claim clock on non-offset window keeps RefusalCannotCheck", func(t *testing.T) {
		in := iCall("body.token", String, rec, live, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond), nil, nil)
		in.TimeForm = false
		in.Caps.ClaimByForm = true
		in.Source = DeclaredSources([]models.DeclaredSource{expRule}, placeOf)

		ds := Decide(in)
		dExp := oWord(t, ds, secs(rExp), secs(fExp))
		if dExp.Outcome != OutcomeRefused || dExp.Refusal == nil || dExp.Refusal.Kind != RefusalCannotCheck {
			t.Fatalf("one-sided claim rule on non-offset window: got %s; want RefusalCannotCheck", oDescribe([]Decision{dExp}))
		}
	})

	t.Run("declared claim clock with mismatched layouts across runs refuses with RefusalCannotCheck", func(t *testing.T) {
		enc := base64.RawURLEncoding
		hdr := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		recEpoch := hdr + "." +
			enc.EncodeToString([]byte(`{"sub":"user-1","exp":`+secs(rExp)+`}`)) + "." +
			enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
		liveRFC3339 := hdr + "." +
			enc.EncodeToString([]byte(`{"sub":"user-1","exp":"`+fExp.UTC().Format(time.RFC3339)+`"}`)) + "." +
			enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))

		in := iCall("body.token", String, recEpoch, liveRFC3339, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), nil, nil)
		in.TimeForm = false
		in.Caps.ClaimByForm = true
		in.Source = DeclaredSources([]models.DeclaredSource{expRule}, placeOf)

		ds := Decide(in)
		var dExp *Decision
		for i := range ds {
			if ds[i].Recorded == secs(rExp) || ds[i].Full == fExp.UTC().Format(time.RFC3339) {
				dExp = &ds[i]
				break
			}
		}
		if dExp == nil || dExp.Outcome != OutcomeRefused || dExp.Refusal == nil || dExp.Refusal.Kind != RefusalCannotCheck {
			t.Fatalf("mismatched claim layouts across runs: got %s; want RefusalCannotCheck", oDescribe(ds))
		}
	})

	t.Run("DeclaredSources drops entire table if any claim field fails parse", func(t *testing.T) {
		goodSibling := models.DeclaredSource{
			Rule:  "created@11111111",
			Kind:  models.DeclaredSourceClock,
			Field: "body.created_at",
			Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second},
		}
		malformedClaim := models.DeclaredSource{
			Rule:  "bad-claim@22222222",
			Kind:  models.DeclaredSourceClock,
			Field: "body..token|jwt.exp",
			Clock: &models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second},
		}
		if got := DeclaredSources([]models.DeclaredSource{goodSibling, malformedClaim}, placeOf); got != nil {
			t.Fatal("DeclaredSources(valid sibling + malformed claim) != nil; want nil")
		}
	})

	t.Run("Decide rejects unsigned and malformed JOSE headers on declared claim clock", func(t *testing.T) {
		enc := base64.RawURLEncoding
		recPay := enc.EncodeToString([]byte(`{"sub":"user-1","exp":` + secs(rExp) + `}`))
		livePay := enc.EncodeToString([]byte(`{"sub":"user-1","exp":` + secs(fExp) + `}`))
		rSig := enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
		fSig := enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))
		hdrHS := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		hdrNone := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		hdrNONE := enc.EncodeToString([]byte(`{"alg":"NONE"}`))
		hdrNoAlg := enc.EncodeToString([]byte(`{"typ":"JWT"}`))
		hdrEnc := enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`))

		for _, tc := range []struct {
			name string
			r    string
			l    string
		}{
			{"alg none empty sig", hdrNone + "." + recPay + ".", hdrNone + "." + livePay + "."},
			{"alg none non-empty sig", hdrNone + "." + recPay + "." + rSig, hdrNone + "." + livePay + "." + fSig},
			{"alg NONE uppercase", hdrNONE + "." + recPay + "." + rSig, hdrNONE + "." + livePay + "." + fSig},
			{"non-JSON header", "not~a~header." + recPay + "." + rSig, "not~a~header." + livePay + "." + fSig},
			{"missing alg header", hdrNoAlg + "." + recPay + "." + rSig, hdrNoAlg + "." + livePay + "." + fSig},
			{"JWE enc header", hdrEnc + "." + recPay + "." + rSig, hdrEnc + "." + livePay + "." + fSig},
			{"HS256 empty sig", hdrHS + "." + recPay + ".", hdrHS + "." + livePay + "."},
		} {
			for _, timeForm := range []bool{false, true} {
				in := iCall("body.token", String, tc.r, tc.l, rAt, fAt, iWin(rAt, fAt, 900*time.Millisecond).ComparesOffsets(), nil, nil)
				in.TimeForm = timeForm
				in.Caps.ClaimByForm = true
				in.Source = DeclaredSources([]models.DeclaredSource{expRule}, placeOf)

				for _, d := range Decide(in) {
					if d.Outcome == OutcomeClock {
						t.Fatalf("FALSE PASS (%s, timeForm=%v): Decide learned OutcomeClock %+v for invalid JWT", tc.name, timeForm, d)
					}
				}
			}
		}
	})
}

func TestParseClockClaimFieldAndHasJWTClaimScalar(t *testing.T) {
	for _, tc := range []struct {
		field     string
		wantLeaf  string
		wantClaim string
		wantOK    bool
	}{
		{"body.token|jwt.exp", "body.token", "exp", true},
		{"body.docs.msgs.0.token|jwt.exp", "body.docs.msgs.0.token", "exp", true},
		{"body.token", "", "", false},
		{"body.token|jwt.", "", "", false},
		{"body.token|jwt.exp#0", "", "", false},
		{"body.token|jwt.exp|jwt.iat", "", "", false},
		{"body.token|json.exp", "", "", false},
		{"header.authorization|jwt.exp", "", "", false},
		{"url.query.token|jwt.exp", "", "", false},
		{"|jwt.exp", "", "", false},
	} {
		leaf, claim, ok := ParseClockClaimField(tc.field)
		if ok != tc.wantOK || leaf != tc.wantLeaf || claim != tc.wantClaim {
			t.Errorf("ParseClockClaimField(%q) = (%q, %q, %v); want (%q, %q, %v)",
				tc.field, leaf, claim, ok, tc.wantLeaf, tc.wantClaim, tc.wantOK)
		}
	}

	enc := base64.RawURLEncoding
	hdr := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	sig := enc.EncodeToString([]byte("signature-bytes-for-test-32char!"))
	tok := func(payload string) string {
		return hdr + "." + enc.EncodeToString([]byte(payload)) + "." + sig
	}

	for _, tc := range []struct {
		name  string
		tok   string
		claim string
		want  bool
	}{
		{"numeric claim", tok(`{"exp":1794406599}`), "exp", true},
		{"string claim", tok(`{"exp":"2026-11-11T14:06:39Z"}`), "exp", true},
		{"missing claim", tok(`{"iat":1794406599}`), "exp", false},
		{"duplicate claim", tok(`{"exp":1794406599,"exp":1794406600}`), "exp", false},
		{"object claim", tok(`{"exp":{"v":1}}`), "exp", false},
		{"array claim", tok(`{"exp":[1]}`), "exp", false},
		{"bool claim", tok(`{"exp":true}`), "exp", false},
		{"null claim", tok(`{"exp":null}`), "exp", false},
		{"not a jwt", "plain-string", "exp", false},
		{"empty claim", tok(`{"exp":1794406599}`), "", false},
		{"alg none empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + ".", "exp", false},
		{"alg none non-empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig, "exp", false},
		{"alg NONE uppercase", enc.EncodeToString([]byte(`{"alg":"NONE"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig, "exp", false},
		{"non-JSON header", "not~a~header." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig, "exp", false},
		{"header without alg", enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig, "exp", false},
		{"JWE header with enc", enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig, "exp", false},
		{"HS256 empty sig", hdr + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + ".", "exp", false},
		{"Bearer prefixed token rejected for bare body claim", "Bearer " + tok(`{"exp":1794406599}`), "exp", false},
	} {
		if got := HasJWTClaimScalar(tc.tok, tc.claim); got != tc.want {
			t.Errorf("HasJWTClaimScalar(%s) = %v; want %v", tc.name, got, tc.want)
		}
	}

	// signedJWTClaims accepts bare signed tokens and rejects unsigned / malformed JOSE headers
	// and scheme prefixes, while undeclared jwtClaims keeps existing three-part decoding.
	if _, _, ok := jwtClaims("Bearer " + tok(`{"exp":1794406599}`)); !ok {
		t.Error("jwtClaims(Bearer signed HS256) = false; want true")
	}
	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"alg none non-empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig},
		{"Bearer prefixed token", "Bearer " + tok(`{"exp":1794406599}`)},
		{"non-JSON header", "not~a~header." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig},
		{"missing alg", enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig},
		{"JWE enc header", enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig},
		{"HS256 empty sig", hdr + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "."},
		{"duplicate alg none then HS256", enc.EncodeToString([]byte(`{"alg":"none","alg":"HS256"}`)) + "." + enc.EncodeToString([]byte(`{"exp":1794406599}`)) + "." + sig},
	} {
		if _, ok := signedJWTClaims(tc.tok); ok {
			t.Errorf("signedJWTClaims(%s) = true; want false", tc.name)
		}
	}

	for _, tc := range []struct {
		name string
		hdr  string
		want bool
	}{
		{"valid HS256", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)), true},
		{"padded RS256 rejected per RFC 7515", base64.URLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k1"}`)), false},
		{"empty header", "", false},
		{"non-base64 header", "not~a~header", false},
		{"non-JSON base64", enc.EncodeToString([]byte("not-json")), false},
		{"JSON array header", enc.EncodeToString([]byte(`["HS256"]`)), false},
		{"trailing JSON", enc.EncodeToString([]byte(`{"alg":"HS256"}{}`)), false},
		{"missing alg", enc.EncodeToString([]byte(`{"typ":"JWT"}`)), false},
		{"empty alg", enc.EncodeToString([]byte(`{"alg":""}`)), false},
		{"numeric alg", enc.EncodeToString([]byte(`{"alg":256}`)), false},
		{"duplicate alg HS256 then none", enc.EncodeToString([]byte(`{"alg":"HS256","alg":"none"}`)), false},
		{"duplicate alg none then HS256", enc.EncodeToString([]byte(`{"alg":"none","alg":"HS256"}`)), false},
		{"duplicate alg HS256 then HS256", enc.EncodeToString([]byte(`{"alg":"HS256","alg":"HS256"}`)), false},
		{"alg none", enc.EncodeToString([]byte(`{"alg":"none"}`)), false},
		{"alg NONE", enc.EncodeToString([]byte(`{"alg":"NONE"}`)), false},
		{"alg None mixed case", enc.EncodeToString([]byte(`{"alg":"None","typ":"JWT"}`)), false},
		{"JWE enc present", enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)), false},
	} {
		if got := ValidJWTHeader(tc.hdr); got != tc.want {
			t.Errorf("ValidJWTHeader(%s) = %v; want %v", tc.name, got, tc.want)
		}
	}
}

func TestDeclaredClaimClockLearnedAndCheckClaimsClock(t *testing.T) {
	// Use a date away from any zone's DST fall-back transition.
	base := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	rAt, fAt := base, base.Add(61*time.Second)
	rRead, fRead := rAt.Add(-300*time.Millisecond), fAt.Add(-200*time.Millisecond)
	const ttl = 24 * time.Hour
	w := &Window{
		Rec:     Span{From: rAt.Add(-900 * time.Millisecond), To: rAt},
		F:       Span{From: fAt.Add(-900 * time.Millisecond), To: fAt},
		offsets: true,
	}
	enc := base64.RawURLEncoding
	hdr := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	makeTok := func(sub string, iat, exp time.Time, sig string) string {
		p := `{"sub":"` + sub + `","iat":` + strconv.FormatInt(iat.Unix(), 10) + `,"exp":` + strconv.FormatInt(exp.Unix(), 10) + `}`
		return hdr + "." + enc.EncodeToString([]byte(p)) + "." + enc.EncodeToString([]byte(sig))
	}
	rTok := makeTok("u-1", rRead, rRead.Add(ttl), "recorded-signature-bytes-32char!")
	fTokOnlyExp := makeTok("u-1", rRead, fRead.Add(ttl), "this-run-signature-bytes-32char!")
	fTokBoth := makeTok("u-1", fRead, fRead.Add(ttl), "this-run-signature-bytes-32char!")
	fTokOutOfRange := makeTok("u-1", rRead, fRead.Add(2*time.Hour), "this-run-signature-bytes-32char!")
	fTokOtherSub := makeTok("u-2", rRead, fRead.Add(ttl), "this-run-signature-bytes-32char!")

	expRule := models.DeclaredSource{
		Rule:  "tok-exp@12345678",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.exp",
		Clock: &models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second},
	}
	sources := []models.DeclaredSource{expRule}

	// Valid in-range exp (only exp changed) succeeds in strict (Form=="") and default (Form!="") modes.
	for _, tf := range []bool{false, true} {
		ln := Learned{Kind: KindNoise, Recorded: oText("body.token", rTok), Live: oText("body.token", fTokOnlyExp)}
		got, handled := DeclaredClaimClockLearned(ln, sources, w, tf)
		if !handled || len(got) != 1 || got[0].Kind != KindClockRead || got[0].Read == nil || got[0].Read.Claim != "exp" || !got[0].Read.Declared {
			t.Fatalf("DeclaredClaimClockLearned(timeForm=%v) = (%+v, %v); want 1 declared KindClockRead", tf, got, handled)
		}
		if tf && got[0].Read.Form == "" {
			t.Fatalf("DeclaredClaimClockLearned(timeForm=true) = %+v; want non-empty Form", got[0].Read)
		}
		if !tf && got[0].Read.Form != "" {
			t.Fatalf("DeclaredClaimClockLearned(timeForm=false) = %+v; want empty Form", got[0].Read)
		}
	}

	// Out-of-range exp in live (F) OR recorded (R): fails closed as KindUnaccounted under strict,
	// settles by form as KindClockRead (Declared=true, Form!="") under default.
	rTokOutOfRange := makeTok("u-1", rRead, rRead.Add(2*time.Hour), "recorded-signature-bytes-32char!")
	for _, tf := range []bool{false, true} {
		ln := Learned{Kind: KindNoise, Recorded: oText("body.token", rTok), Live: oText("body.token", fTokOutOfRange)}
		got, handled := DeclaredClaimClockLearned(ln, sources, w, tf)
		if tf {
			if !handled || len(got) != 1 || got[0].Kind != KindClockRead || got[0].Read == nil || got[0].Read.Form == "" || !got[0].Read.Declared {
				t.Fatalf("live out-of-range(timeForm=true) = (%+v, %v); want form-checked KindClockRead", got, handled)
			}
		} else if !handled || len(got) != 1 || got[0].Kind != KindUnaccounted {
			t.Fatalf("live out-of-range(timeForm=false) = (%+v, %v); want KindUnaccounted", got, handled)
		}
		lnRecBad := Learned{Kind: KindNoise, Recorded: oText("body.token", rTokOutOfRange), Live: oText("body.token", fTokOnlyExp)}
		gotRecBad, handledRecBad := DeclaredClaimClockLearned(lnRecBad, sources, w, tf)
		if tf {
			if !handledRecBad || len(gotRecBad) != 1 || gotRecBad[0].Kind != KindClockRead || gotRecBad[0].Read == nil || gotRecBad[0].Read.Form == "" || !gotRecBad[0].Read.Declared {
				t.Fatalf("recorded out-of-range(timeForm=true) = (%+v, %v); want form-checked KindClockRead", gotRecBad, handledRecBad)
			}
		} else if !handledRecBad || len(gotRecBad) != 1 || gotRecBad[0].Kind != KindUnaccounted {
			t.Fatalf("recorded out-of-range(timeForm=false) = (%+v, %v); want KindUnaccounted", gotRecBad, handledRecBad)
		}
	}

	// Non-echo variable bind must NOT be overridden by DeclaredClaimClockLearned.
	lnVar := Learned{
		Kind:     KindVariable,
		Recorded: oText("body.token", rTok),
		Live:     oText("body.token", fTokOnlyExp),
		From:     Place{Mock: "mock-1", Path: "body.token", Echo: false},
	}
	if got, handled := DeclaredClaimClockLearned(lnVar, sources, w, false); handled || len(got) != 0 {
		t.Fatalf("non-echo KindVariable = (%+v, %v); want (nil, false)", got, handled)
	}

	// Unread clock refusal on a !ComparesOffsets window with a one-sided rule
	// keeps its unread refusal (matching whole-leaf DeclaredClockLearned),
	// whereas a ComparesOffsets window or a plain 0-offset rule settles it.
	wNoOffsets := &Window{Rec: w.Rec, F: w.F}
	lnUnread := Learned{
		Kind:      KindUnaccounted,
		Recorded:  oText("body.token", rTok),
		Live:      oText("body.token", fTokOnlyExp),
		Why:       "value changed as an unread clock instant",
		unreadWhy: "value changed as an unread clock instant",
	}
	if got, handled := DeclaredClaimClockLearned(lnUnread, sources, wNoOffsets, false); handled || len(got) != 0 {
		t.Fatalf("unread refusal on !ComparesOffsets with one-sided rule = (%+v, %v); want (nil, false)", got, handled)
	}
	if got, handled := DeclaredClaimClockLearned(lnUnread, sources, w, false); !handled || len(got) != 1 || got[0].Kind != KindClockRead {
		t.Fatalf("unread refusal on ComparesOffsets with one-sided rule = (%+v, %v); want 1 KindClockRead", got, handled)
	}
	plainIatRule := models.DeclaredSource{
		Rule:  "tok-iat@55555555",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.iat",
		Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second},
	}
	fTokOnlyIat := makeTok("u-1", fRead, rRead.Add(ttl), "this-run-signature-bytes-32char!")
	lnUnreadPlain := Learned{
		Kind:      KindUnaccounted,
		Recorded:  oText("body.token", rTok),
		Live:      oText("body.token", fTokOnlyIat),
		Why:       "value changed as an unread clock instant",
		unreadWhy: "value changed as an unread clock instant",
	}
	if got, handled := DeclaredClaimClockLearned(lnUnreadPlain, []models.DeclaredSource{plainIatRule}, wNoOffsets, false); !handled || len(got) != 1 || got[0].Kind != KindClockRead {
		t.Fatalf("unread refusal on !ComparesOffsets with plain rule = (%+v, %v); want 1 KindClockRead", got, handled)
	}

	// Unsigned / malformed JOSE headers are refused fail-closed in DeclaredClaimClockLearned
	// and CheckClaimsClock across both strict and default modes.
	recPay := enc.EncodeToString([]byte(`{"sub":"u-1","exp":` + strconv.FormatInt(rRead.Add(ttl).Unix(), 10) + `}`))
	livePay := enc.EncodeToString([]byte(`{"sub":"u-1","exp":` + strconv.FormatInt(fRead.Add(ttl).Unix(), 10) + `}`))
	rSig := enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
	fSig := enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))
	badJOSE := []struct {
		name string
		r, l string
	}{
		{"alg none empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + recPay + ".", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + livePay + "."},
		{"alg none non-empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + livePay + "." + fSig},
		{"alg NONE uppercase", enc.EncodeToString([]byte(`{"alg":"NONE"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"NONE"}`)) + "." + livePay + "." + fSig},
		{"non-JSON header", "not~a~header." + recPay + "." + rSig, "not~a~header." + livePay + "." + fSig},
		{"missing alg header", enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + livePay + "." + fSig},
		{"JWE enc header", enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + livePay + "." + fSig},
		{"HS256 empty sig", hdr + "." + recPay + ".", hdr + "." + livePay + "."},
	}
	for _, tc := range badJOSE {
		for _, tf := range []bool{false, true} {
			ln := Learned{Kind: KindNoise, Recorded: oText("body.token", tc.r), Live: oText("body.token", tc.l)}
			got, handled := DeclaredClaimClockLearned(ln, sources, w, tf)
			if !handled || len(got) != 1 || got[0].Kind != KindUnaccounted {
				t.Fatalf("DeclaredClaimClockLearned(%s, timeForm=%v) = (%+v, %v); want KindUnaccounted", tc.name, tf, got, handled)
			}
		}
	}

	// Undeclared non-time claim changed (sub) fails closed in BOTH modes.
	for _, tf := range []bool{false, true} {
		ln := Learned{Kind: KindNoise, Recorded: oText("body.token", rTok), Live: oText("body.token", fTokOtherSub)}
		got, handled := DeclaredClaimClockLearned(ln, sources, w, tf)
		if !handled || len(got) != 1 || got[0].Kind != KindUnaccounted {
			t.Fatalf("other claim changed(timeForm=%v) = (%+v, %v); want KindUnaccounted", tf, got, handled)
		}
	}

	// Undeclared iat changed alongside declared exp: refused in strict, allowed via claimTime in default.
	lnBoth := Learned{Kind: KindNoise, Recorded: oText("body.token", rTok), Live: oText("body.token", fTokBoth)}
	if got, handled := DeclaredClaimClockLearned(lnBoth, sources, w, false); !handled || len(got) != 1 || got[0].Kind != KindUnaccounted {
		t.Fatalf("undeclared iat in strict = (%+v, %v); want KindUnaccounted", got, handled)
	}
	if got, handled := DeclaredClaimClockLearned(lnBoth, sources, w, true); !handled || len(got) != 2 || got[0].Kind != KindClockRead || got[1].Kind != KindClockRead {
		t.Fatalf("undeclared iat in default = (%+v, %v); want 2 KindClockRead (exp range + iat form)", got, handled)
	}

	// Undeclared changed time claim whose name holds '|' is refused even in default mode.
	pipeTok := func(at, exp time.Time, sig string) string {
		p := `{"sub":"u-1","t|1":` + strconv.FormatInt(at.Unix(), 10) + `,"exp":` + strconv.FormatInt(exp.Unix(), 10) + `}`
		return hdr + "." + enc.EncodeToString([]byte(p)) + "." + enc.EncodeToString([]byte(sig))
	}
	lnPipe := Learned{
		Kind:     KindNoise,
		Recorded: oText("body.token", pipeTok(rRead, rRead.Add(ttl), "recorded-signature-bytes-32char!")),
		Live:     oText("body.token", pipeTok(fRead, fRead.Add(ttl), "this-run-signature-bytes-32char!")),
	}
	if got, handled := DeclaredClaimClockLearned(lnPipe, sources, w, true); !handled || len(got) != 1 || got[0].Kind != KindUnaccounted {
		t.Fatalf("pipe-named undeclared time claim in default = (%+v, %v); want KindUnaccounted", got, handled)
	}

	// Non-JWT leaf fails closed as KindUnaccounted.
	lnNotJWT := Learned{Kind: KindNoise, Recorded: oText("body.token", "plain"), Live: oText("body.token", "other")}
	if got, handled := DeclaredClaimClockLearned(lnNotJWT, sources, w, false); !handled || len(got) != 1 || got[0].Kind != KindUnaccounted {
		t.Fatalf("non-JWT = (%+v, %v); want KindUnaccounted", got, handled)
	}

	// CheckClaimsClock tests.
	off := models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second, Layout: "epoch-s", Claim: "exp"}
	checkF := func(shape string, o models.ClockOffset, live Leaf) (bool, string) {
		return CheckClockReadForm(shape, o, live, w.F, true, false)
	}
	if ok, why := CheckClaimsClock("body.token", []models.ClockOffset{off}, rTok, fTokOnlyExp, checkF, false); !ok {
		t.Fatalf("CheckClaimsClock(valid) refused: %s", why)
	}
	if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, rTok, fTokOnlyExp, nil, false); ok {
		t.Fatal("FALSE PASS: CheckClaimsClock accepted nil checkClock for range-checked claim")
	}
	if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, rTok, fTokOutOfRange, checkF, false); ok {
		t.Fatal("FALSE PASS: CheckClaimsClock accepted out-of-range exp")
	}
	if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, rTok, fTokOtherSub, checkF, false); ok {
		t.Fatal("FALSE PASS: CheckClaimsClock accepted changed sub claim")
	}
	badHeader := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + fTokOnlyExp[strings.IndexByte(fTokOnlyExp, '.'):]
	if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, rTok, badHeader, checkF, false); ok {
		t.Fatal("FALSE PASS: CheckClaimsClock accepted changed header")
	}
	badSig := fTokOnlyExp[:strings.LastIndexByte(fTokOnlyExp, '.')+1] + "short"
	if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, rTok, badSig, checkF, false); ok {
		t.Fatal("FALSE PASS: CheckClaimsClock accepted wrong-length signature")
	}
	// A declared claim clock learned under default times (Form!="" alongside range Res>0, Declared=true)
	// accepts in-form out-of-range under default (timeForm=true) and enforces [min,max] range under strict (timeForm=false).
	offDeclForm := models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second, Layout: "epoch-s", Form: "number 9999999999", Claim: "exp", Declared: true}
	if ok, why := CheckClaimsClock("body.token", []models.ClockOffset{offDeclForm}, rTok, fTokOutOfRange, checkF, true); !ok {
		t.Fatalf("CheckClaimsClock(declared Form+range, timeForm=true, call+2h) refused: %s", why)
	}
	if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{offDeclForm}, rTok, fTokOutOfRange, checkF, false); ok {
		t.Fatal("FALSE PASS: CheckClaimsClock(declared Form+range, timeForm=false) accepted out-of-range exp")
	}
	if ok, why := CheckClaimsClock("body.token", []models.ClockOffset{offDeclForm}, rTok, fTokOnlyExp, checkF, false); !ok {
		t.Fatalf("CheckClaimsClock(declared Form+range, timeForm=false, in-range) refused: %s", why)
	}
	for _, tc := range badJOSE {
		if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, tc.r, tc.l, checkF, false); ok {
			t.Fatalf("FALSE PASS: CheckClaimsClock accepted invalid JOSE JWT (%s)", tc.name)
		}
		if ok, _ := CheckClaimsClock("body.token", []models.ClockOffset{off}, tc.r, tc.r, checkF, false); ok {
			t.Fatalf("FALSE PASS: CheckClaimsClock accepted verbatim invalid JOSE JWT (%s)", tc.name)
		}
	}
}

func TestDeclaredClaimClockDefaultTimeFormVsStrict(t *testing.T) {
	base := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	rAt, fAt := base, base.Add(61*time.Second)
	rRead, fRead := rAt.Add(-300*time.Millisecond), fAt.Add(-200*time.Millisecond)
	const ttl = 720 * time.Hour
	secs := func(tm time.Time) string { return strconv.FormatInt(tm.Unix(), 10) }
	enc := base64.RawURLEncoding
	hdr := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	makeTok := func(expJSON, sig string) string {
		return hdr + "." + enc.EncodeToString([]byte(`{"sub":"user-1","exp":`+expJSON+`}`)) + "." + enc.EncodeToString([]byte(sig))
	}
	rSig := "recorded-signature-bytes-32char!"
	fSig := "this-run-signature-bytes-32char!"
	recTok := makeTok(secs(rRead.Add(ttl)), rSig)
	inRangeTok := makeTok(secs(fRead.Add(ttl)), fSig)
	outOfRangeTok := makeTok(secs(fRead.Add(2*time.Hour)), fSig)
	wrongFormTok := makeTok(`"not-a-timestamp"`, fSig)
	earlyRecTok := makeTok(secs(rAt.Add(-5*time.Second).Add(ttl)), rSig)
	earlyLiveTok := makeTok(secs(fAt.Add(-5*time.Second).Add(ttl)), fSig)

	expRule := models.DeclaredSource{
		Rule:  "tok-exp@12345678",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.exp",
		Clock: &models.ClockOffset{Min: 719*time.Hour + 59*time.Minute + 59*time.Second, Max: 720*time.Hour + time.Second, Res: time.Second},
	}
	placeOf := func(path string) (string, bool) { return path, true }
	w := &Window{
		Rec:     Span{From: rAt.Add(-300 * time.Millisecond), To: rAt},
		F:       Span{From: fAt.Add(-300 * time.Millisecond), To: fAt},
		offsets: true,
	}

	t.Run("Decide settles out-of-span declared claim by form under default and refuses under strict", func(t *testing.T) {
		inDef := iCall("body.token", String, earlyRecTok, earlyLiveTok, rAt, fAt, iWin(rAt, fAt, 300*time.Millisecond).ComparesOffsets(), nil, nil)
		inDef.TimeForm = true
		inDef.Caps.ClaimByForm = true
		inDef.Source = DeclaredSources([]models.DeclaredSource{expRule}, placeOf)
		dsDef := Decide(inDef)
		dDef := oWord(t, dsDef, secs(rAt.Add(-5*time.Second).Add(ttl)), secs(fAt.Add(-5*time.Second).Add(ttl)))
		if dDef.Outcome != OutcomeClock || dDef.Clock == nil || dDef.Clock.Form == "" || dDef.Clock.Claim != "exp" {
			t.Fatalf("Decide(timeForm=true, read 5s early) = %s; want OutcomeClock with Form!='' Claim=exp", oDescribe([]Decision{dDef}))
		}

		inStrict := iCall("body.token", String, earlyRecTok, earlyLiveTok, rAt, fAt, iWin(rAt, fAt, 300*time.Millisecond).ComparesOffsets(), nil, nil)
		inStrict.TimeForm = false
		inStrict.Caps.ClaimByForm = true
		inStrict.Source = DeclaredSources([]models.DeclaredSource{expRule}, placeOf)
		dsStrict := Decide(inStrict)
		dStrict := oWord(t, dsStrict, secs(rAt.Add(-5*time.Second).Add(ttl)), secs(fAt.Add(-5*time.Second).Add(ttl)))
		if dStrict.Outcome != OutcomeRefused || dStrict.Refusal == nil || dStrict.Refusal.Kind != RefusalNoClockRead {
			t.Fatalf("Decide(timeForm=false, read 5s early) = %s; want RefusalNoClockRead", oDescribe([]Decision{dStrict}))
		}
	})

	t.Run("DeclaredClaimClockLearned settles in-form under default and enforces range under strict", func(t *testing.T) {
		lnOut := Learned{Kind: KindNoise, Recorded: oText("body.token", recTok), Live: oText("body.token", outOfRangeTok)}
		gotDef, okDef := DeclaredClaimClockLearned(lnOut, []models.DeclaredSource{expRule}, w, true)
		if !okDef || len(gotDef) != 1 || gotDef[0].Kind != KindClockRead || gotDef[0].Read == nil || gotDef[0].Read.Form == "" || gotDef[0].Read.Claim != "exp" {
			t.Fatalf("DeclaredClaimClockLearned(timeForm=true, call+2h) = (%+v, %v); want form-checked KindClockRead", gotDef, okDef)
		}
		gotStrict, okStrict := DeclaredClaimClockLearned(lnOut, []models.DeclaredSource{expRule}, w, false)
		if !okStrict || len(gotStrict) != 1 || gotStrict[0].Kind != KindUnaccounted {
			t.Fatalf("DeclaredClaimClockLearned(timeForm=false, call+2h) = (%+v, %v); want KindUnaccounted", gotStrict, okStrict)
		}
		lnBadForm := Learned{Kind: KindNoise, Recorded: oText("body.token", recTok), Live: oText("body.token", wrongFormTok)}
		gotBadForm, okBadForm := DeclaredClaimClockLearned(lnBadForm, []models.DeclaredSource{expRule}, w, true)
		if !okBadForm || len(gotBadForm) != 1 || gotBadForm[0].Kind != KindUnaccounted {
			t.Fatalf("DeclaredClaimClockLearned(timeForm=true, wrong form) = (%+v, %v); want KindUnaccounted", gotBadForm, okBadForm)
		}
	})

	t.Run("ReplayClocks checks form under default and range under strict", func(t *testing.T) {
		recFn := func(leaf string) (Leaf, bool) {
			if leaf == "body.token" {
				return Leaf{Path: "body.token", Type: String, Value: recTok}, true
			}
			return Leaf{}, false
		}
		k := ClaimClockKey("body.token", "exp")
		liveSpan := Span{From: fAt.Add(-300 * time.Millisecond), To: fAt}

		clocksDef := ReplayClocks([]models.DeclaredSource{expRule}, nil, true, true, recFn, w.Rec)
		offDef, ok := clocksDef[k]
		if !ok || offDef.Form == "" || offDef.Claim != "exp" {
			t.Fatalf("ReplayClocks(timeForm=true) = %+v; want Form!='' Claim=exp", clocksDef)
		}
		if held, why := CheckClockReadForm(k, offDef, Leaf{Path: "body.token", Type: String, Value: outOfRangeTok}, liveSpan, true, true); !held {
			t.Fatalf("CheckClockReadForm(timeForm=true, in-form call+2h) refused: %s", why)
		}
		if held, _ := CheckClockReadForm(k, offDef, Leaf{Path: "body.token", Type: String, Value: wrongFormTok}, liveSpan, true, true); held {
			t.Fatal("FALSE PASS: CheckClockReadForm(timeForm=true) accepted non-timestamp claim")
		}
		if held, _ := CheckClockReadForm(k, offDef, Leaf{Path: "body.token", Type: String, Value: "not-a-jwt"}, liveSpan, true, true); held {
			t.Fatal("FALSE PASS: CheckClockReadForm(timeForm=true) accepted non-JWT")
		}

		clocksStrict := ReplayClocks([]models.DeclaredSource{expRule}, nil, true, false, recFn, w.Rec)
		offStrict, ok := clocksStrict[k]
		if !ok || offStrict.Form != "" || offStrict.Claim != "exp" {
			t.Fatalf("ReplayClocks(timeForm=false) = %+v; want range-checked Form=='' Claim=exp", clocksStrict)
		}
		if held, why := CheckClockReadForm(k, offStrict, Leaf{Path: "body.token", Type: String, Value: inRangeTok}, liveSpan, true, false); !held {
			t.Fatalf("CheckClockReadForm(timeForm=false, in-range) refused: %s", why)
		}
		if held, _ := CheckClockReadForm(k, offStrict, Leaf{Path: "body.token", Type: String, Value: outOfRangeTok}, liveSpan, true, false); held {
			t.Fatal("FALSE PASS: CheckClockReadForm(timeForm=false) accepted out-of-range call+2h")
		}
		if held, _ := CheckClockReadForm(k, offStrict, Leaf{Path: "body.token", Type: String, Value: recTok}, liveSpan, true, false); held {
			t.Fatal("FALSE PASS: CheckClockReadForm(timeForm=false) accepted stale recorded exp")
		}

		// RangeNeverChecked declared claim clock (one-sided with Unit <= 1s):
		// dropped under strict (timeForm=false), checked by form under default (timeForm=true).
		neverRule := models.DeclaredSource{
			Rule:  "tok-never@12345678",
			Kind:  models.DeclaredSourceClock,
			Field: "body.token|jwt.exp",
			Clock: &models.ClockOffset{Min: 719*time.Hour + 59*time.Minute + 59*time.Second, Max: 720 * time.Hour, Res: time.Second},
		}
		if clocksNeverStrict := ReplayClocks([]models.DeclaredSource{neverRule}, nil, true, false, recFn, w.Rec); len(clocksNeverStrict) != 0 {
			t.Fatalf("ReplayClocks(never-checked, strict) = %+v; want empty", clocksNeverStrict)
		}
		if clocksNeverDef := ReplayClocks([]models.DeclaredSource{neverRule}, nil, true, true, recFn, w.Rec); clocksNeverDef[k].Form == "" {
			t.Fatalf("ReplayClocks(never-checked, default) = %+v; want form-checked entry", clocksNeverDef)
		}
	})
}

func TestParseClockClaimFieldAgreesWithCheckSources(t *testing.T) {
	for _, tc := range []struct {
		field string
		want  bool
	}{
		{"body.token|jwt.exp", true},
		{"body.docs.msgs.0.token|jwt.exp", true},
		{"body.list[0].token|jwt.exp", true},
		{"body[0].token|jwt.exp", false},
		{`body["a.b"].token|jwt.exp`, false},
		{`body["a#b"].token|jwt.exp`, false},
		{`body.a["#"]|jwt.exp`, false},
		{"body.token#0|jwt.exp", false},
		{"body.|jwt.exp", false},
		{"header.authorization|jwt.exp", false},
	} {
		src := models.DeclaredSource{
			Rule:  "r@12345678",
			Kind:  models.DeclaredSourceClock,
			Field: tc.field,
			Clock: &models.ClockOffset{Min: -time.Second, Max: 0, Res: time.Second},
		}
		checkOK := models.CheckSources([]models.DeclaredSource{src}) == nil
		_, _, parseOK := ParseClockClaimField(tc.field)
		if checkOK != tc.want || parseOK != tc.want || checkOK != parseOK {
			t.Errorf("field %q: CheckSources ok=%v, ParseClockClaimField ok=%v; want both %v", tc.field, checkOK, parseOK, tc.want)
		}
	}
}

func TestUndeclaredJWTClaimPathsKeepExistingBehaviorWhileDeclaredRequiresSignedJOSE(t *testing.T) {
	base := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	rAt, fAt := base, base.Add(61*time.Second)
	enc := base64.RawURLEncoding
	rPay := enc.EncodeToString([]byte(`{"sub":"u1","exp":` + strconv.FormatInt(rAt.Add(time.Hour).Unix(), 10) + `}`))
	fPay := enc.EncodeToString([]byte(`{"sub":"u1","exp":` + strconv.FormatInt(fAt.Add(time.Hour).Unix(), 10) + `}`))
	rSig := enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
	fSig := enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))
	w := &Window{Rec: Span{From: rAt.Add(-time.Second), To: rAt}, F: Span{From: fAt.Add(-time.Second), To: fAt}, offsets: true}

	paddedHdr := base64.URLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k1"}`))
	if !strings.HasSuffix(paddedHdr, "=") {
		t.Fatalf("test setup: paddedHdr %q has no '=' padding", paddedHdr)
	}
	// ValidJWTHeader pins RFC 7515 unpadded base64url and duplicate alg even when the second alg is valid.
	for _, tc := range []struct {
		name string
		hdr  string
		want bool
	}{
		{"padded header rejected", paddedHdr, false},
		{"duplicate alg none then HS256 rejected", enc.EncodeToString([]byte(`{"alg":"none","alg":"HS256"}`)), false},
		{"duplicate alg HS256 then HS256 rejected", enc.EncodeToString([]byte(`{"alg":"HS256","alg":"HS256"}`)), false},
	} {
		if got := ValidJWTHeader(tc.hdr); got != tc.want {
			t.Errorf("ValidJWTHeader(%s) = %v; want %v", tc.name, got, tc.want)
		}
	}

	// Undeclared paths preserve existing form-only behavior for odd/unsigned headers.
	for _, tc := range []struct {
		name string
		hdr  string
		sigR string
		sigF string
	}{
		{"mixed-case alg nOnE", enc.EncodeToString([]byte(`{"alg":"nOnE","typ":"JWT"}`)), rSig, fSig},
		{"duplicate alg", enc.EncodeToString([]byte(`{"alg":"HS256","alg":"HS256"}`)), rSig, fSig},
		{"padded header", paddedHdr, rSig, fSig},
	} {
		rTok := tc.hdr + "." + rPay + "." + tc.sigR
		fTok := tc.hdr + "." + fPay + "." + tc.sigF
		if got := ClaimTimeForm(rTok, "exp"); got == "" {
			t.Errorf("undeclared ClaimTimeForm(%s) = ''; want non-empty form", tc.name)
		}
		ln := Learned{Kind: KindNoise, Recorded: oText("body.token", rTok), Live: oText("body.token", fTok)}
		got, ok := ClaimTimesLearned(ln, w, true)
		if !ok || len(got) != 1 || got[0].Kind != KindClockRead || got[0].Read == nil {
			t.Fatalf("undeclared ClaimTimesLearned(%s) = (%+v, %v); want 1 KindClockRead", tc.name, got, ok)
		}
		if held, why := HoldsClaimsByForm([]models.ClockOffset{*got[0].Read}, rTok, fTok, true); !held {
			t.Errorf("undeclared HoldsClaimsByForm(%s) refused: %s", tc.name, why)
		}
		// Meanwhile a declared claim clock on the same header MUST refuse in both time modes.
		expRule := models.DeclaredSource{
			Rule:  "tok-exp@12345678",
			Kind:  models.DeclaredSourceClock,
			Field: "body.token|jwt.exp",
			Clock: &models.ClockOffset{Min: time.Hour - time.Second, Max: time.Hour + time.Second, Res: time.Second},
		}
		for _, tf := range []bool{false, true} {
			gotDecl, handled := DeclaredClaimClockLearned(ln, []models.DeclaredSource{expRule}, w, tf)
			if !handled || len(gotDecl) != 1 || gotDecl[0].Kind != KindUnaccounted {
				t.Fatalf("declared DeclaredClaimClockLearned(%s, timeForm=%v) = (%+v, %v); want KindUnaccounted", tc.name, tf, gotDecl, handled)
			}
		}
	}
}

func TestDeclaredClaimClockUnreadableRecordedFailsClosed(t *testing.T) {
	base := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	rAt, fAt := base, base.Add(61*time.Second)
	enc := base64.RawURLEncoding
	rPay := enc.EncodeToString([]byte(`{"sub":"u1","exp":` + strconv.FormatInt(rAt.Add(time.Hour).Unix(), 10) + `}`))
	rSig := enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
	expRule := models.DeclaredSource{
		Rule:  "tok-exp@12345678",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.exp",
		Clock: &models.ClockOffset{Min: time.Hour - time.Second, Max: time.Hour + time.Second, Res: time.Second},
	}
	k := ClaimClockKey("body.token", "exp")
	liveSpan := Span{From: fAt.Add(-time.Second), To: fAt}

	for _, tc := range []struct {
		name string
		rec  string
	}{
		{"alg none", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + rPay + "." + rSig},
		{"empty sig", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + rPay + "."},
		{"non-JWT", "plain-text"},
		{"non-instant claim", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"exp":"never"}`)) + "." + rSig},
	} {
		for _, bg := range []bool{false, true} {
			for _, tf := range []bool{false, true} {
				clocks := ReplayClocks(
					[]models.DeclaredSource{expRule}, nil, bg, tf,
					func(leaf string) (Leaf, bool) {
						if leaf == "body.token" {
							return Leaf{Path: "body.token", Type: String, Value: tc.rec}, true
						}
						return Leaf{}, false
					},
					Span{From: rAt.Add(-time.Second), To: rAt},
				)
				off, ok := clocks[k]
				if !ok || !off.Empty() {
					t.Fatalf("ReplayClocks(%s, bg=%v, timeForm=%v) = %+v; want fail-closed Empty() entry at %q", tc.name, bg, tf, clocks, k)
				}
				held, why := CheckClockReadForm(k, off, Leaf{Path: "body.token", Type: String, Value: tc.rec}, liveSpan, true, tf)
				if held || !strings.Contains(why, "tok-exp@12345678") {
					t.Fatalf("CheckClockReadForm(%s, bg=%v, timeForm=%v) = (%v, %q); want refused naming rule", tc.name, bg, tf, held, why)
				}
			}
		}
	}
}
