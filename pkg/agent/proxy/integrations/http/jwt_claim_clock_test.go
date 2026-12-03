package http

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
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
	t.Setenv("KEPLOY_PROVEN", "1")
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

	// 1. Background HTTP mock with declared body.token|jwt.exp enforced in BOTH strict and default modes.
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
			{"out-of-range exp refused", `{"token":"` + liveOutOfRange + `"}`, false},
			{"stale recorded JWT verbatim refused", `{"token":"` + recTok + `"}`, false},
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
				if ok != tc.want {
					t.Fatalf("match=%v (differs=%v); want %v", ok, differs(diag), tc.want)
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
		gotBad := declaredClocksOf(badIn, srcs, m, w, true, nil, nil)
		if len(gotBad) != 1 || gotBad[0].Kind != learn.KindUnaccounted {
			t.Fatalf("declaredClocksOf(out-of-range) = %+v; want KindUnaccounted (never KindNoise)", gotBad)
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
	})
}
