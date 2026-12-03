package http

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func httpClaimClockJWT(sub string, iat, exp time.Time, sig string) string {
	enc := base64.RawURLEncoding
	payload := `{"sub":"` + sub + `","iat":` + strconv.FormatInt(iat.Unix(), 10) + `,"exp":` + strconv.FormatInt(exp.Unix(), 10) + `}`
	return enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString([]byte(payload)) + "." +
		enc.EncodeToString([]byte(sig))
}

func httpTokenMock(name, tok string, at time.Time) *models.Mock {
	m := httpMock(name, "POST", "/v1/sessions")
	m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock = at, at.Add(50*time.Millisecond)
	m.Spec.HTTPReq.Header = map[string]string{"Host": "auth.example.test", "Content-Type": "application/json"}
	m.Spec.HTTPReq.Body = `{"token":"` + tok + `"}`
	m.Spec.HTTPResp = &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"ok":true}`,
	}
	return m
}

func httpTokenCall(body string, arrived time.Time) *req {
	r := sent("/v1/sessions", map[string]string{"Content-Type": "application/json"}, body)
	r.method = "POST"
	r.header.Set("Host", "auth.example.test")
	r.arrived = arrived
	return r
}

func TestHTTPDeclaredClockRuleOnJWTClaim(t *testing.T) {
	for _, proven := range []bool{false, true} {
		sw := "switch_off"
		if proven {
			sw = "switch_on"
		}
		t.Run(sw, func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			testHTTPDeclaredClockRuleOnJWTClaim(t, proven)
		})
	}
}

func testHTTPDeclaredClockRuleOnJWTClaim(t *testing.T, proven bool) {
	const ttl = 24 * time.Hour
	recAt := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	liveBase := recAt.Add(2 * time.Hour)
	liveAt := liveBase.Add(500 * time.Millisecond)

	recTok := httpClaimClockJWT("user-1", recAt, recAt.Add(ttl), "recorded-signature-bytes-32char!")
	liveGood := httpClaimClockJWT("user-1", recAt, liveAt.Add(ttl), "this-run-signature-bytes-32char!")
	liveOutOfRange := httpClaimClockJWT("user-1", recAt, liveAt.Add(2*time.Hour), "this-run-signature-bytes-32char!")
	liveOtherSub := httpClaimClockJWT("user-2", recAt, liveAt.Add(ttl), "this-run-signature-bytes-32char!")
	liveBadSig := liveGood[:strings.LastIndexByte(liveGood, '.')+1] + "short"
	enc := base64.RawURLEncoding
	liveBadHeader := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + liveGood[strings.IndexByte(liveGood, '.'):]
	liveMissingExp := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString([]byte(`{"sub":"user-1","iat":`+strconv.FormatInt(recAt.Unix(), 10)+`}`)) + "." +
		enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))
	liveNonNumericExp := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString([]byte(`{"sub":"user-1","iat":`+strconv.FormatInt(recAt.Unix(), 10)+`,"exp":"never"}`)) + "." +
		enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))

	expRule := models.DeclaredSource{
		Rule:  "session-exp@12345678",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.exp",
		Clock: &models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second},
	}

	// 1. Background HTTP mock with declared body.token|jwt.exp: under default times
	// checks form + signed JOSE + other claims + SignatureForm; under strict times
	// enforces [min, max] range. Runs in the ambient KEPLOY_PROVEN mode.
	for _, timeForm := range []bool{false, true} {
		mode := "strict"
		if timeForm {
			mode = "default"
		}
		for _, tc := range []struct {
			name string
			body string
			want bool
		}{
			{"fresh in-range JWT accepted", `{"token":"` + liveGood + `"}`, true},
			{"out-of-range exp", `{"token":"` + liveOutOfRange + `"}`, timeForm},
			{"stale recorded JWT verbatim", `{"token":"` + recTok + `"}`, timeForm},
			{"changed other claim refused", `{"token":"` + liveOtherSub + `"}`, false},
			{"changed header refused", `{"token":"` + liveBadHeader + `"}`, false},
			{"wrong-length signature refused", `{"token":"` + liveBadSig + `"}`, false},
			{"missing exp claim refused", `{"token":"` + liveMissingExp + `"}`, false},
			{"non-numeric exp claim refused", `{"token":"` + liveNonNumericExp + `"}`, false},
			{"non-JWT string refused", `{"token":"not-a-jwt"}`, false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				m := httpTokenMock("mock-jwt-bg", recTok, recAt)
				in := httpTokenCall(tc.body, liveAt)
				db := sourcedDb{
					mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
					sources:    map[string][]models.DeclaredSource{"mock-jwt-bg": {expRule}},
					background: map[string]bool{"mock-jwt-bg": true},
					timeForm:   timeForm,
				}
				ok, _, diag, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
				if err != nil {
					t.Fatalf("match: %v", err)
				}
				want := tc.want
				if !proven {
					want = true
				}
				if ok != want {
					t.Fatalf("match=%v (proven=%v, differs=%v); want %v", ok, proven, differs(diag), want)
				}
			})
		}
	}

	// 2. Non-background mock with stale learned ReqBodyNoise on body.token is barred by the declared claim clock rule.
	t.Run("learned noise barred by declared claim clock rule names the rule", func(t *testing.T) {
		m := httpTokenMock("mock-jwt-barred", recTok, recAt)
		m.Spec.ReqBodyNoise = map[string][]string{"body.token": {}}
		in := httpTokenCall(`{"token":"`+liveGood+`"}`, liveAt)
		db := sourcedDb{
			mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
			sources:    map[string][]models.DeclaredSource{"mock-jwt-barred": {expRule}},
			background: map[string]bool{"mock-jwt-barred": false},
			timeForm:   true,
		}
		ok, _, diag, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("match: %v", err)
		}
		if !proven {
			if !ok {
				t.Fatal("switch-off legacy HTTP match unexpectedly refused")
			}
			return
		}
		if ok {
			t.Fatal("FALSE PASS: learned noise bypassed declared JWT claim clock rule")
		}
		if len(diag.differs) != 1 || !strings.Contains(diag.differs[0].why, "session-exp@12345678") {
			t.Fatalf("differs = %+v; want refusal naming session-exp@12345678", diag.differs)
		}
	})

	// 3. HTTP declaredClocksOf learns body.token|jwt.exp range-checked and fails closed on bad values.
	t.Run("declaredClocksOf learns declared JWT claim clock and fails closed", func(t *testing.T) {
		m := httpTokenMock("mock-jwt-learn", recTok, recAt)
		srcs := func(name string) []models.DeclaredSource {
			if name == m.Name {
				return []models.DeclaredSource{expRule}
			}
			return nil
		}
		w := &learn.Window{
			Rec: learn.Span{From: recAt.Add(-time.Second), To: recAt},
			F:   learn.Span{From: liveAt.Add(-time.Second), To: liveAt},
		}
		goodIn := []learn.Learned{{
			Kind:     learn.KindNoise,
			Recorded: learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: recTok},
			Live:     learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: liveGood},
		}}
		gotGood := declaredClocksOf(goodIn, srcs, m, w, false, nil, nil)
		if len(gotGood) != 1 || gotGood[0].Kind != learn.KindClockRead || gotGood[0].Read == nil || gotGood[0].Read.Claim != "exp" || gotGood[0].Read.Form != "" {
			t.Fatalf("declaredClocksOf(good) = %+v; want range-checked KindClockRead", gotGood)
		}

		badIn := []learn.Learned{{
			Kind:     learn.KindNoise,
			Recorded: learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: recTok},
			Live:     learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: liveOutOfRange},
		}}
		gotBadStrict := declaredClocksOf(badIn, srcs, m, w, false, nil, nil)
		if len(gotBadStrict) != 1 || gotBadStrict[0].Kind != learn.KindUnaccounted {
			t.Fatalf("declaredClocksOf(out-of-range, strict) = %+v; want KindUnaccounted", gotBadStrict)
		}
		gotBadDefault := declaredClocksOf(badIn, srcs, m, w, true, nil, nil)
		if len(gotBadDefault) != 1 || gotBadDefault[0].Kind != learn.KindClockRead || gotBadDefault[0].Read == nil || gotBadDefault[0].Read.Form == "" {
			t.Fatalf("declaredClocksOf(out-of-range in-form, default) = %+v; want form-checked KindClockRead", gotBadDefault)
		}

		// Under mock.times: strict (timeForm=false), if the call's own recorded answer
		// echoes the JWT leaf (or the declared claim value), declaredClocksOf must
		// refuse fail-closed with KindUnaccounted naming the rule.
		answeredWhole := []learn.Leaf{{Path: "body.token", Noise: "body.token", Type: learn.String, Value: recTok}}
		gotEchoWhole := declaredClocksOf(goodIn, srcs, m, w, false, nil, answeredWhole)
		if len(gotEchoWhole) != 1 || gotEchoWhole[0].Kind != learn.KindUnaccounted || !strings.Contains(gotEchoWhole[0].Why, "session-exp@12345678") {
			t.Fatalf("declaredClocksOf(strict whole-JWT echo) = %+v; want KindUnaccounted naming session-exp@12345678", gotEchoWhole)
		}
		answeredClaim := []learn.Leaf{{Path: "body.expires", Noise: "body.expires", Type: learn.Number, Value: strconv.FormatInt(recAt.Add(ttl).Unix(), 10)}}
		gotEchoClaim := declaredClocksOf(goodIn, srcs, m, w, false, nil, answeredClaim)
		if len(gotEchoClaim) != 1 || gotEchoClaim[0].Kind != learn.KindUnaccounted || !strings.Contains(gotEchoClaim[0].Why, "session-exp@12345678") {
			t.Fatalf("declaredClocksOf(strict claim-value echo) = %+v; want KindUnaccounted naming session-exp@12345678", gotEchoClaim)
		}
		// Under default times (timeForm=true), the same echoed answer still learns the declared claim clock.
		gotEchoDefault := declaredClocksOf(goodIn, srcs, m, w, true, nil, answeredWhole)
		if len(gotEchoDefault) != 1 || gotEchoDefault[0].Kind != learn.KindClockRead || gotEchoDefault[0].Read == nil || gotEchoDefault[0].Read.Claim != "exp" {
			t.Fatalf("declaredClocksOf(default whole-JWT echo) = %+v; want KindClockRead", gotEchoDefault)
		}

		// Unsigned / malformed JOSE headers are refused fail-closed in declaredClocksOf.
		recPay := enc.EncodeToString([]byte(`{"sub":"user-1","exp":` + strconv.FormatInt(recAt.Add(ttl).Unix(), 10) + `}`))
		livePay := enc.EncodeToString([]byte(`{"sub":"user-1","exp":` + strconv.FormatInt(liveAt.Add(ttl).Unix(), 10) + `}`))
		rSig := enc.EncodeToString([]byte("recorded-signature-bytes-32char!"))
		fSig := enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))
		for _, tc := range []struct {
			name string
			r, l string
		}{
			{"alg none empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + recPay + ".", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + livePay + "."},
			{"alg none non-empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + livePay + "." + fSig},
			{"alg NONE uppercase", enc.EncodeToString([]byte(`{"alg":"NONE"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"NONE"}`)) + "." + livePay + "." + fSig},
			{"non-JSON header", "not~a~header." + recPay + "." + rSig, "not~a~header." + livePay + "." + fSig},
			{"missing alg header", enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + livePay + "." + fSig},
			{"JWE enc header", enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + livePay + "." + fSig},
			{"HS256 empty sig", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + recPay + ".", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + livePay + "."},
		} {
			for _, timeForm := range []bool{false, true} {
				inBad := []learn.Learned{{
					Kind:     learn.KindNoise,
					Recorded: learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: tc.r},
					Live:     learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: tc.l},
				}}
				got := declaredClocksOf(inBad, srcs, m, w, timeForm, nil, nil)
				if len(got) != 1 || got[0].Kind != learn.KindUnaccounted {
					t.Fatalf("declaredClocksOf(%s, timeForm=%v) = %+v; want KindUnaccounted", tc.name, timeForm, got)
				}
			}
		}

		// Background HTTP match also refuses unsigned / malformed JOSE headers even when both runs carry them.
		for _, tc := range []struct {
			name string
			r, l string
		}{
			{"alg none empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + recPay + ".", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + livePay + "."},
			{"alg none non-empty sig", enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + livePay + "." + fSig},
			{"non-JSON header", "not~a~header." + recPay + "." + rSig, "not~a~header." + livePay + "." + fSig},
			{"missing alg header", enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"typ":"JWT"}`)) + "." + livePay + "." + fSig},
			{"JWE enc header", enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + recPay + "." + rSig, enc.EncodeToString([]byte(`{"alg":"dir","enc":"A256GCM"}`)) + "." + livePay + "." + fSig},
			{"HS256 empty sig", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + recPay + ".", enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + livePay + "."},
		} {
			for _, timeForm := range []bool{false, true} {
				bm := httpTokenMock("mock-jwt-bad-jose", tc.r, recAt)
				in := httpTokenCall(`{"token":"`+tc.l+`"}`, liveAt)
				db := sourcedDb{
					mockMemDb:  &mockMemDb{mocks: []*models.Mock{bm}, updateUnFilteredReturn: true},
					sources:    map[string][]models.DeclaredSource{"mock-jwt-bad-jose": {expRule}},
					background: map[string]bool{"mock-jwt-bad-jose": true},
					timeForm:   timeForm,
				}
				ok, _, _, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
				if err != nil {
					t.Fatalf("match(%s): %v", tc.name, err)
				}
				if proven && ok {
					t.Fatalf("FALSE PASS (%s, timeForm=%v): background HTTP match accepted invalid JOSE JWT", tc.name, timeForm)
				}
				if !proven && !ok {
					t.Fatalf("switch-off legacy HTTP match(%s) unexpectedly refused", tc.name)
				}
			}
		}
	})

	// 4. Container-level learned noise (depth-1 object and array container) must
	// NEVER bypass a JWT claim clock on a descendant leaf, whether carried via
	// background ReplayClocks or own-recording Spec.Clocks, under strict or default times.
	t.Run("container learned noise never bypasses descendant JWT claim clock", func(t *testing.T) {
		for _, container := range []struct {
			name       string
			noiseKey   string
			claimField string
			bodyOf     func(tok string) string
		}{
			{
				name:       "depth1_object",
				noiseKey:   "body.session",
				claimField: "body.session.token|jwt.exp",
				bodyOf:     func(tok string) string { return `{"session":{"token":"` + tok + `"}}` },
			},
			{
				name:       "array_container",
				noiseKey:   "body.items",
				claimField: "body.items[0].token|jwt.exp",
				bodyOf:     func(tok string) string { return `{"items":[{"token":"` + tok + `"}]}` },
			},
		} {
			rule := models.DeclaredSource{
				Rule:  "nested-exp@44444444",
				Kind:  models.DeclaredSourceClock,
				Field: container.claimField,
				Clock: &models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second},
			}
			clockOff := models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second, Layout: "epoch-s", Claim: "exp"}

			for _, bg := range []bool{true, false} {
				origin := "own_recording"
				if bg {
					origin = "background"
				}
				for _, timeForm := range []bool{false, true} {
					mode := "strict"
					if timeForm {
						mode = "default"
					}
					for _, tc := range []struct {
						name string
						tok  string
						want bool
					}{
						{"in-range fresh JWT accepted", liveGood, true},
						{"out-of-range exp", liveOutOfRange, bg && timeForm},
						{"stale recorded JWT verbatim", recTok, bg && timeForm},
						{"changed other claim refused", liveOtherSub, false},
						{"wrong-length signature refused", liveBadSig, false},
					} {
						t.Run(container.name+"/"+origin+"/"+mode+"/"+tc.name, func(t *testing.T) {
							m := httpTokenMock("mock-nested-jwt", recTok, recAt)
							m.Spec.HTTPReq.Body = container.bodyOf(recTok)
							m.Spec.ReqBodyNoise = map[string][]string{container.noiseKey: {}}
							if !bg {
								m.Spec.Clocks = map[string]models.ClockOffset{container.claimField: clockOff}
							}
							in := httpTokenCall(container.bodyOf(tc.tok), liveAt)
							db := sourcedDb{
								mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
								sources:    map[string][]models.DeclaredSource{"mock-nested-jwt": {rule}},
								background: map[string]bool{"mock-nested-jwt": bg},
								timeForm:   timeForm,
							}
							ok, _, diag, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
							if err != nil {
								t.Fatalf("match: %v", err)
							}
							want := tc.want
							if !proven {
								want = true
							}
							if ok != want {
								t.Fatalf("match=%v (proven=%v, differs=%v); want %v", ok, proven, differs(diag), want)
							}
						})
					}
				}
			}
		}

		// Form-only claim clock on a descendant leaf is also not bypassed by container noise.
		m := httpTokenMock("mock-nested-form-jwt", recTok, recAt)
		m.Spec.HTTPReq.Body = `{"session":{"token":"` + recTok + `"}}`
		m.Spec.ReqBodyNoise = map[string][]string{"body.session": {}}
		m.Spec.Clocks = map[string]models.ClockOffset{
			"body.session.token|jwt.exp": {Form: "number 9999999999", Claim: "exp"},
		}
		in := httpTokenCall(`{"session":{"token":"`+liveOtherSub+`"}}`, liveAt)
		db := sourcedDb{
			mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
			background: map[string]bool{"mock-nested-form-jwt": false},
			timeForm:   true,
		}
		ok, _, _, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("match: %v", err)
		}
		if proven && ok {
			t.Fatal("FALSE PASS: container noise bypassed form-only JWT claim clock")
		}
		if !proven && !ok {
			t.Fatal("switch-off legacy HTTP match unexpectedly refused")
		}
	})

	// 5. Header-level learned noise must not bypass a form-only JWT claim clock
	// (pins strictKnown.learnedAt's hasClaimClock guard in end-to-end HTTP match).
	t.Run("header learned noise does not bypass JWT claim clock", func(t *testing.T) {
		m := httpTokenMock("mock-hdr-jwt", recTok, recAt)
		m.Spec.HTTPReq.Body = `{"ok":true}`
		m.Spec.HTTPReq.Header["X-Api-Token"] = recTok
		m.Spec.ReqBodyNoise = map[string][]string{"header.x-api-token": {}}
		m.Spec.Clocks = map[string]models.ClockOffset{
			"header.x-api-token|jwt.exp": {Form: "number 9999999999", Claim: "exp"},
		}
		in := httpTokenCall(`{"ok":true}`, liveAt)
		in.header.Set("X-Api-Token", liveOtherSub)
		db := sourcedDb{
			mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
			background: map[string]bool{"mock-hdr-jwt": false},
			timeForm:   true,
		}
		ok, _, _, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("match: %v", err)
		}
		if proven && ok {
			t.Fatal("FALSE PASS: learned header noise bypassed header JWT claim clock")
		}
		if !proven && !ok {
			t.Fatal("switch-off legacy HTTP match unexpectedly refused")
		}
	})
}

// TestHTTPClaimClockLearnedAtAndExcusedPair runs in both KEPLOY_PROVEN modes
// and pins the claim-clock guards on strictKnown.learnedAt and httpKnown.ExcusedPair.
func TestHTTPClaimClockLearnedAtAndExcusedPair(t *testing.T) {
	const ttl = 24 * time.Hour
	rangeOff := models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second, Layout: "epoch-s", Claim: "exp"}
	formOff := models.ClockOffset{Form: "number 9999999999", Claim: "exp"}

	// strictKnown.learnedAt must return false when the leaf carries a JWT claim clock
	// even if learned noise covers the leaf and no declared rule bars it.
	sk := strictKnown{
		learned: map[string][]string{"body.token": {}},
		clocks:  map[string]models.ClockOffset{"body.token|jwt.exp": formOff},
	}
	if sk.learnedAt("body.token", "body.token") {
		t.Fatal("strictKnown.learnedAt returned true on leaf with JWT claim clock")
	}

	leafRec := learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: "a"}
	leafLive := learn.Leaf{Path: "body.token", Noise: "body.token", Type: learn.String, Value: "b"}

	// httpKnown.ExcusedPair must refuse learned noise when k.clocks holds a claim clock.
	hkClock := httpKnown{
		learned: map[string][]string{"body.token": {}},
		clocks:  map[string]models.ClockOffset{"body.token|jwt.exp": rangeOff},
	}
	if excused, _ := hkClock.ExcusedPair(leafRec, leafLive, true, true); excused {
		t.Fatal("httpKnown.ExcusedPair excused leaf carrying claim clock in k.clocks")
	}

	// httpKnown.ExcusedPair must refuse learned noise when k.declared holds a claim clock.
	hkDecl := httpKnown{
		learned:  map[string][]string{"body.token": {}},
		declared: map[string]models.ClockOffset{"body.token|jwt.exp": rangeOff},
	}
	if excused, _ := hkDecl.ExcusedPair(leafRec, leafLive, true, true); excused {
		t.Fatal("httpKnown.ExcusedPair excused leaf carrying claim clock in k.declared")
	}

	// Control: without clocks or declared claim clock, learned noise excuses the leaf.
	hkPlain := httpKnown{
		learned: map[string][]string{"body.token": {}},
	}
	if excused, _ := hkPlain.ExcusedPair(leafRec, leafLive, true, true); !excused {
		t.Fatal("httpKnown.ExcusedPair control failed to excuse plain learned leaf")
	}
}

func TestHTTPDeclaredClaimClockDefaultTimeFormVsStrictAndFailClosed(t *testing.T) {
	for _, proven := range []bool{false, true} {
		sw := "switch_off"
		if proven {
			sw = "switch_on"
		}
		t.Run(sw, func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			testHTTPDeclaredClaimClockDefaultTimeFormVsStrictAndFailClosed(t, proven)
		})
	}
}

func testHTTPDeclaredClaimClockDefaultTimeFormVsStrictAndFailClosed(t *testing.T, proven bool) {
	const ttl = 24 * time.Hour
	recAt := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	liveBase := recAt.Add(2 * time.Hour)
	liveAt := liveBase.Add(500 * time.Millisecond)

	recTok := httpClaimClockJWT("user-1", recAt, recAt.Add(ttl), "recorded-signature-bytes-32char!")
	liveOutOfRange := httpClaimClockJWT("user-1", recAt, liveAt.Add(2*time.Hour), "this-run-signature-bytes-32char!")
	enc := base64.RawURLEncoding
	liveWrongForm := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString([]byte(`{"sub":"user-1","iat":`+strconv.FormatInt(recAt.Unix(), 10)+`,"exp":"not-a-timestamp"}`)) + "." +
		enc.EncodeToString([]byte("this-run-signature-bytes-32char!"))
	badRecAlgNone := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + recTok[strings.IndexByte(recTok, '.'):]
	badRecEmptySig := recTok[:strings.LastIndexByte(recTok, '.')+1]

	expRule := models.DeclaredSource{
		Rule:  "session-exp@12345678",
		Kind:  models.DeclaredSourceClock,
		Field: "body.token|jwt.exp",
		Clock: &models.ClockOffset{Min: ttl, Max: ttl + time.Second, Res: time.Second},
	}

	t.Run("default timeForm accepts in-form out-of-range and refuses wrong form", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			timeForm bool
			body     string
			want     bool
		}{
			{"default accepts in-form call+2h", true, `{"token":"` + liveOutOfRange + `"}`, true},
			{"default refuses non-timestamp claim", true, `{"token":"` + liveWrongForm + `"}`, false},
			{"strict refuses out-of-range call+2h", false, `{"token":"` + liveOutOfRange + `"}`, false},
			{"strict refuses stale verbatim", false, `{"token":"` + recTok + `"}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := httpTokenMock("mock-jwt-tf", recTok, recAt)
				in := httpTokenCall(tc.body, liveAt)
				db := sourcedDb{
					mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
					sources:    map[string][]models.DeclaredSource{"mock-jwt-tf": {expRule}},
					background: map[string]bool{"mock-jwt-tf": true},
					timeForm:   tc.timeForm,
				}
				ok, _, diag, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
				if err != nil {
					t.Fatalf("match: %v", err)
				}
				want := tc.want
				if !proven {
					want = true
				}
				if ok != want {
					t.Fatalf("match=%v (proven=%v, differs=%v); want %v", ok, proven, differs(diag), want)
				}
			})
		}
	})

	t.Run("invalid recorded JWT fails closed even for verbatim stale token on background and own", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  string
		}{
			{"alg none verbatim", badRecAlgNone},
			{"empty sig verbatim", badRecEmptySig},
			{"non-JWT verbatim", "not-a-jwt"},
		} {
			for _, bg := range []bool{false, true} {
				for _, tf := range []bool{false, true} {
					m := httpTokenMock("mock-jwt-invalid-rec", tc.rec, recAt)
					in := httpTokenCall(`{"token":"`+tc.rec+`"}`, liveAt)
					db := sourcedDb{
						mockMemDb:  &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
						sources:    map[string][]models.DeclaredSource{"mock-jwt-invalid-rec": {expRule}},
						background: map[string]bool{"mock-jwt-invalid-rec": bg},
						timeForm:   tf,
					}
					ok, _, diag, err := newHTTP().match(clockConn(true, liveBase), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
					if err != nil {
						t.Fatalf("match(%s, bg=%v, tf=%v): %v", tc.name, bg, tf, err)
					}
					if !proven {
						if !ok {
							t.Fatalf("switch-off legacy HTTP match(%s, bg=%v, tf=%v) unexpectedly refused", tc.name, bg, tf)
						}
						continue
					}
					if ok {
						t.Fatalf("FALSE PASS (%s, bg=%v, tf=%v): verbatim invalid-header token was served", tc.name, bg, tf)
					}
					if len(diag.differs) == 0 || !strings.Contains(diag.differs[0].why, "session-exp@12345678") {
						t.Fatalf("differs(%s, bg=%v, tf=%v) = %+v; want clear miss reason naming rule", tc.name, bg, tf, diag.differs)
					}
				}
			}
		}
	})
}
