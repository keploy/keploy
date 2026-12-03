package learn

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// e2eQuery is a GraphQL request api-server's e2e client sends to /query, op
// its operation and vars its variables (JSON), sent at at.
func e2eQuery(op, vars string, at time.Time) *models.HTTPReq {
	return &models.HTTPReq{Method: "POST", URL: "http://localhost:8083/query", Timestamp: at,
		Header: map[string]string{"Content-Type": "application/json", "Host": "localhost:8083"},
		Body:   `{"query":"mutation ` + op + ` { ok }","variables":` + vars + `}`}
}

// clientSent is the earlier places of a client test's call: its recording's
// requests rec, named names, each paired in record's full round with the
// request of live in order, which reached the application at its Timestamp.
func clientSent(t *testing.T, names []string, rec, live []*models.HTTPReq) []Earlier {
	t.Helper()
	tr := NewTracker()
	tr.Begin()
	cases := make([]ClientCase, len(rec))
	for i, r := range rec {
		cases[i] = ClientCase{Name: names[i], Req: r}
	}
	tr.SetCases(cases)
	for _, l := range live {
		if !tr.Incoming(l, "", l.Timestamp) {
			t.Fatalf("the run's %s %s paired with none of the test's recorded requests", l.Method, l.URL)
		}
	}
	return tr.Placed().Earlier
}

// sentAgainRun is a client test's two runs, made of nanos read from its
// clock in each: requests sent 40 ms apart, and the call 40 ms after them.
type sentAgainRun struct {
	rNanos, fNanos     int64
	rReq, fReq         time.Time
	rCall, fCall       time.Time
	rSecond, fSecond   int64
	rMillis, fMillis   int64
	rSigned, fSigned   time.Time
	sendGap, callAfter time.Duration
}

func newSentAgainRun() sentAgainRun {
	r := sentAgainRun{rNanos: 1794313743296254249, sendGap: 40 * time.Millisecond}
	gap := 69*time.Second + 3*time.Millisecond
	r.rReq = time.Unix(0, r.rNanos).Add(131 * time.Microsecond)
	r.fNanos, r.fReq = r.rNanos+gap.Nanoseconds(), r.rReq.Add(gap)
	r.callAfter = 2 * r.sendGap
	r.rCall, r.fCall = r.rReq.Add(r.callAfter), r.fReq.Add(r.callAfter)
	r.rSigned, r.fSigned = time.Unix(0, r.rNanos).Truncate(time.Second), time.Unix(0, r.fNanos).Truncate(time.Second)
	r.rSecond, r.fSecond = r.rSigned.Unix(), r.fSigned.Unix()
	r.rMillis, r.fMillis = r.rNanos/1e6, r.fNanos/1e6
	return r
}

// nanos is n as the e2e client writes it in a name.
func nanos(n int64) string { return strconv.FormatInt(n, 10) }

// clientValue decides the call at path, recorded rec and live in record's full
// round, after a client test's requests (earlier).
func (r sentAgainRun) clientValue(path string, typ Type, rec, live string, earlier []Earlier) []Decision {
	in := iCall(path, typ, rec, live, r.rCall, r.fCall, nil, earlier, nil)
	in.Drifts = oClientDrifts()
	return Decide(in)
}

// TestASuiteRenamedIsBoundAtTheRequestThatSentItsWholeName: a client test
// creates a suite named "e2e-vh-<nanos>" (InsertTestSuite) and renames it
// "e2e-vh-<nanos>-renamed" (UpdateTestSuite); the application writes the new
// name whole (the testSuiteEvents insert's delta.name). The second request's
// name is the field's whole text in both runs: the value is bound there. The
// first holds only the nanos inside another text, and does not compete, and
// the line says so. Two different texts that each hold the nanos, neither the
// field's whole, stay two sources.
func TestASuiteRenamedIsBoundAtTheRequestThatSentItsWholeName(t *testing.T) {
	r := newSentAgainRun()
	name := func(n int64) string { return "e2e-vh-" + nanos(n) }
	input := func(n int64) string { return `{"testSuiteInput":{"name":"` + name(n) + `"}}` }
	renamed := func(n int64) string {
		return `{"testSuiteInput":{"id":"4fd24164-a1aa-40dd-b8f2-29b0c6c2855c","name":"` + name(n) + `-renamed"}}`
	}
	earlier := clientSent(t, []string{"post-query-36", "post-query-38"},
		[]*models.HTTPReq{e2eQuery("InsertTestSuite", input(r.rNanos), r.rReq), e2eQuery("UpdateTestSuite", renamed(r.rNanos), r.rReq.Add(r.sendGap))},
		[]*models.HTTPReq{e2eQuery("InsertTestSuite", input(r.fNanos), r.fReq), e2eQuery("UpdateTestSuite", renamed(r.fNanos), r.fReq.Add(r.sendGap))})
	const p = "body.docs.msgs.0.delta.name"
	d := r.clientValue(p, String, name(r.rNanos)+"-renamed", name(r.fNanos)+"-renamed", earlier)
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case post-query-38" || d[0].From.Path != "body.variables.testSuiteInput.name" || !d[0].From.Client || d[0].Clock != nil {
		t.Fatalf("the renamed suite's name: %s; want a Value of test case post-query-38's body.variables.testSuiteInput.name, a client test's, no clock", oDescribe(d))
	}
	if want := "; test case post-query-36 body.variables.testSuiteInput.name held only its word"; !strings.Contains(d[0].Line, want) {
		t.Errorf("the line %q does not say %q", d[0].Line, want)
	}

	// A name that is neither request's whole text: two sources still.
	d = r.clientValue(p, String, name(r.rNanos)+"-copy", name(r.fNanos)+"-copy", earlier)
	if len(d) != 1 || d[0].Refusal == nil || d[0].Refusal.Kind != RefusalTwoSources {
		t.Fatalf("a name each request holds only a word of, in two different texts: %s; want refused, two sources", oDescribe(d))
	}
}

// TestAValueTheClientSentAgainIsBoundAtItsFirstSend: a client test sends the
// one value it made in two requests, byte for byte the same text in each run:
// a suite name it created and then filtered by (InsertTestSuite, then
// getAPITestSuitesMetaCursorPaginated), and the session cookie it signed in
// with on two requests of a device login. It is one value sent again, never
// two reads: the variable is bound at the request that sent it first, and the
// line names where it was sent again. The same holds of a stamp of a
// millisecond. A bare stamp of a second sent twice may be two reads of the
// clock within one second, and stays two sources.
func TestAValueTheClientSentAgainIsBoundAtItsFirstSend(t *testing.T) {
	r := newSentAgainRun()
	name := func(n int64) string { return "e2e-del-" + nanos(n) }
	created := func(n int64) string {
		return `{"appID":"bda32527-92b2-4eeb-8ae8-f5a16805eace","testSuiteInput":{"description":"version-history e2e","name":"` + name(n) + `"}}`
	}
	filtered := func(n int64) string {
		return `{"appId":"bda32527-92b2-4eeb-8ae8-f5a16805eace","filters":{"deletedOnly":true,"name":"` + name(n) + `"},"pageSize":50}`
	}
	suite := clientSent(t, []string{"post-query-45", "post-query-49"},
		[]*models.HTTPReq{e2eQuery("InsertTestSuite", created(r.rNanos), r.rReq), e2eQuery("GetAPITestSuitesMetaCursorPaginated", filtered(r.rNanos), r.rReq.Add(r.sendGap))},
		[]*models.HTTPReq{e2eQuery("InsertTestSuite", created(r.fNanos), r.fReq), e2eQuery("GetAPITestSuitesMetaCursorPaginated", filtered(r.fNanos), r.fReq.Add(r.sendGap))})
	const again = "; sent again: test case post-query-49 body.variables.filters.name, first sent at test case post-query-45 body.variables.testSuiteInput.name"
	for _, form := range []string{"%s", "^%s$"} {
		rec, live := strings.Replace(form, "%s", name(r.rNanos), 1), strings.Replace(form, "%s", name(r.fNanos), 1)
		d := r.clientValue("body.cmd.pipeline.6.$match.name.$regex", String, rec, live, suite)
		if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case post-query-45" || d[0].From.Path != "body.variables.testSuiteInput.name" || !d[0].From.Client || d[0].Clock != nil {
			t.Fatalf("the suite name %q, sent twice: %s; want a Value of test case post-query-45's body.variables.testSuiteInput.name, the first send, no clock", rec, oDescribe(d))
		}
		if !strings.Contains(d[0].Line, again) {
			t.Errorf("the line %q does not say %q", d[0].Line, again)
		}
		if strings.Contains(d[0].Line, "held only its word") {
			t.Errorf("the line %q unexpectedly mentions word-only slots when every slot holds the value", d[0].Line)
		}
	}

	// The session cookie the client signed in with, sent on two requests of
	// its device login: the login code's authTime is its auth_time.
	cookied := func(authTime int64, req *models.HTTPReq) *models.HTTPReq {
		req.Header = map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(authTime), "Host": "localhost:8083"}
		return req
	}
	device := func(authTime int64, at time.Time) []*models.HTTPReq {
		return []*models.HTTPReq{
			cookied(authTime, &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/oauth/device?user_code=WDJB-MJHT", Timestamp: at}),
			cookied(authTime, &models.HTTPReq{Method: "POST", URL: "http://localhost:8083/oauth/device/decision", Timestamp: at.Add(r.sendGap), Body: "user_code=WDJB-MJHT&decision=approve"}),
		}
	}
	cookie := clientSent(t, []string{"get-oauth-device-1", "post-oauth-device-decision-1"}, device(r.rSecond, r.rReq), device(r.fSecond, r.fReq))
	d := Decide(authTimeCall(r.rSecond, r.fSecond, r.rCall, r.fCall, cookie))
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case get-oauth-device-1" || d[0].From.Path != "header.Cookie" || !d[0].From.Client || d[0].Clock != nil {
		t.Fatalf("authTime %d -> %d, the auth_time of the cookie sent twice: %s; want a Value of test case get-oauth-device-1's header.Cookie, the first send, no clock", r.rSecond, r.fSecond, oDescribe(d))
	}
	if want := "; sent again: test case post-oauth-device-decision-1 header.Cookie, first sent at test case get-oauth-device-1 header.Cookie"; !strings.Contains(d[0].Line, want) {
		t.Errorf("the line %q does not say %q", d[0].Line, want)
	}

	// A bare stamp, the header's whole text, sent on two requests.
	stamped := func(stamp string, at time.Time) []*models.HTTPReq {
		return []*models.HTTPReq{
			{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: at, Header: map[string]string{"X-Signed-At": stamp, "Host": "localhost:8083"}},
			{Method: "POST", URL: "http://localhost:8083/auth/temp-code/confirm", Timestamp: at.Add(r.sendGap), Header: map[string]string{"X-Signed-At": stamp, "Host": "localhost:8083"}},
		}
	}
	stamps := func(rec, live int64) []Earlier {
		return clientSent(t, []string{"post-auth-temp-code-1", "post-auth-temp-code-2"}, stamped(nanos(rec), r.rReq), stamped(nanos(live), r.fReq))
	}
	d = Decide(authTimeCall(r.rSecond, r.fSecond, r.rCall, r.fCall, stamps(r.rSecond, r.fSecond)))
	if len(d) != 1 || d[0].Refusal == nil || d[0].Refusal.Kind != RefusalTwoSources {
		t.Fatalf("authTime %d -> %d, a bare stamp of a second sent twice: %s; want refused, two sources", r.rSecond, r.fSecond, oDescribe(d))
	}
	d = Decide(authTimeCall(r.rMillis, r.fMillis, r.rCall, r.fCall, stamps(r.rMillis, r.fMillis)))
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case post-auth-temp-code-1" || d[0].From.Path != "header.X-Signed-At" {
		t.Fatalf("authTime %d -> %d, a stamp of a millisecond sent twice: %s; want a Value of test case post-auth-temp-code-1's header.X-Signed-At, the first send", r.rMillis, r.fMillis, oDescribe(d))
	}
}

// TestASlotIsTheValuesSourceOnlyByItsTextInBothRuns: the rules that pick one
// of a client test's requests as a value's source read each request's text
// in both runs. A request whose whole text is the field's in one run only is
// not its source; requests that hold one text in one run only were not sent
// one value again; a stamp of a second, bare in one run, may be two reads in
// one second. Each stays two sources. A stamp of a second inside a longer
// text sent again is one value.
func TestASlotIsTheValuesSourceOnlyByItsTextInBothRuns(t *testing.T) {
	r := newSentAgainRun()
	name := func(n int64) string { return "e2e-vh-" + nanos(n) }
	suite := func(rec, live [2]string, field [2]string) []Decision {
		vars := func(s string) string { return `{"testSuiteInput":{"name":"` + s + `"}}` }
		earlier := clientSent(t, []string{"post-query-36", "post-query-38"},
			[]*models.HTTPReq{e2eQuery("InsertTestSuite", vars(rec[0]), r.rReq), e2eQuery("UpdateTestSuite", vars(rec[1]), r.rReq.Add(r.sendGap))},
			[]*models.HTTPReq{e2eQuery("InsertTestSuite", vars(live[0]), r.fReq), e2eQuery("UpdateTestSuite", vars(live[1]), r.fReq.Add(r.sendGap))})
		return r.clientValue("body.docs.msgs.0.delta.name", String, field[0], field[1], earlier)
	}
	rn, fn := name(r.rNanos), name(r.fNanos)
	for what, ds := range map[string][]Decision{
		"the field's whole text at the second request in the recording only": suite([2]string{rn, rn + "-renamed"}, [2]string{fn, fn + "-renamed-2"}, [2]string{rn + "-renamed", fn + "-renamed"}),
		"the field's whole text at the second request in round F only":       suite([2]string{rn, rn + "-renamed-2"}, [2]string{fn, fn + "-renamed"}, [2]string{rn + "-renamed", fn + "-renamed"}),
		"one text at both requests in the recording only":                    suite([2]string{rn, rn}, [2]string{fn, fn + "-x"}, [2]string{"^" + rn + "$", "^" + fn + "$"}),
		"one text at both requests in round F only":                          suite([2]string{rn, rn + "-x"}, [2]string{fn, fn}, [2]string{"^" + rn + "$", "^" + fn + "$"}),
	} {
		if len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalTwoSources {
			t.Errorf("%s: %s; want refused, two sources", what, oDescribe(ds))
		}
	}

	// A stamp each request sends as its X-Signed-At header, and the field.
	stamped := func(rec, live string, field [2]string) []Decision {
		reqs := func(s string, at time.Time) []*models.HTTPReq {
			return []*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: at, Header: map[string]string{"X-Signed-At": s, "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code/confirm", Timestamp: at.Add(r.sendGap), Header: map[string]string{"X-Signed-At": s, "Host": "localhost:8083"}},
			}
		}
		earlier := clientSent(t, []string{"post-auth-temp-code-1", "post-auth-temp-code-2"}, reqs(rec, r.rReq), reqs(live, r.fReq))
		return r.clientValue("body.docs.msgs.0.signedAt", String, field[0], field[1], earlier)
	}
	// An encoder that leaves out a zero fraction writes one run's at a second.
	rs, fs := r.rSigned.Format(time.RFC3339Nano), r.fSigned.Add(123*time.Millisecond).Format(time.RFC3339Nano)
	for what, ds := range map[string][]Decision{
		"bare at a second in the recording": stamped(rs, fs, [2]string{rs, fs}),
		"bare at a second in round F":       stamped(fs, rs, [2]string{fs, rs}),
	} {
		if len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalTwoSources {
			t.Errorf("a stamp sent twice, %s: %s; want refused, two sources", what, oDescribe(ds))
		}
	}
	for _, form := range []string{"%s-e2e", "e2e-%s"} {
		rec, live := strings.Replace(form, "%s", nanos(r.rSecond), 1), strings.Replace(form, "%s", nanos(r.fSecond), 1)
		ds := Decide(authTimeCall(r.rSecond, r.fSecond, r.rCall, r.fCall, clientSent(t, []string{"post-auth-temp-code-1", "post-auth-temp-code-2"},
			[]*models.HTTPReq{{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.rReq, Header: map[string]string{"X-Signed": rec}}, {Method: "POST", URL: "http://localhost:8083/auth/temp-code/confirm", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"X-Signed": rec}}},
			[]*models.HTTPReq{{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.fReq, Header: map[string]string{"X-Signed": live}}, {Method: "POST", URL: "http://localhost:8083/auth/temp-code/confirm", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"X-Signed": live}}})))
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "test case post-auth-temp-code-1" || ds[0].From.Path != "header.X-Signed" {
			t.Errorf("authTime %d -> %d, a stamp of a second in the longer text %q sent twice: %s; want a Value of test case post-auth-temp-code-1's header.X-Signed, the first send", r.rSecond, r.fSecond, rec, oDescribe(ds))
		}
	}
}

// cliRefreshJWT is a refresh token the server minted for a CLI session that
// inherits the browser session's auth_time, with its own exp, jti and sig.
func cliRefreshJWT(authTime int64, jti, sig string) string {
	enc := base64.RawURLEncoding
	at := strconv.FormatInt(authTime, 10)
	head := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := enc.EncodeToString([]byte(`{"auth_time":` + at + `,"exp":` + strconv.FormatInt(authTime+86400, 10) + `,"jti":"` + jti + `","type":"refresh"}`))
	return head + "." + payload + "." + sig
}

// TestARefreshTokenSentBackInACookieIsBoundAtThatCookie: when earlier client
// requests carry only a moment's word (a browser session JWT's auth_time, or
// another host carrying the same UnixNano) and a request holds the field's
// whole text inside a larger value at non-identifier boundaries (a refresh
// token inside a Cookie pair, or a host inside a redirect URI), oneSource
// picks the slot(s) holding the field whole instead of refusing two-sources.
// Negative rows verify fail-closed boundaries (mismatch in round F, glued
// letters, subdomain prefix, and bare-second stamp inside a header).
func TestARefreshTokenSentBackInACookieIsBoundAtThatCookie(t *testing.T) {
	r := newSentAgainRun()

	t.Run("refresh token in logout Cookie outranks earlier session cookies", func(t *testing.T) {
		rTok := cliRefreshJWT(r.rSecond, "cli-jti-rec-1", "cmVmc2lnMQ")
		fTok := cliRefreshJWT(r.fSecond, "cli-jti-live-2", "cmVmc2lnMg")
		browserReq := func(authTime int64, path string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{
				Method: "POST", URL: "http://localhost:8083" + path, Timestamp: at,
				Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(authTime), "Host": "localhost:8083"},
			}
		}
		logoutReq := func(tok string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{
				Method: "POST", URL: "http://localhost:8083/auth/logout", Timestamp: at,
				Header: map[string]string{"Cookie": "refresh_token=" + tok + "; refresh_token_staging=" + tok, "Host": "localhost:8083"},
			}
		}
		earlier := clientSent(t,
			[]string{"post-auth-temp-code-1", "post-auth-temp-code-2", "post-auth-logout-1"},
			[]*models.HTTPReq{
				browserReq(r.rSecond, "/auth/temp-code", r.rReq),
				browserReq(r.rSecond, "/auth/temp-code/confirm", r.rReq.Add(r.sendGap)),
				logoutReq(rTok, r.rReq.Add(2*r.sendGap)),
			},
			[]*models.HTTPReq{
				browserReq(r.fSecond, "/auth/temp-code", r.fReq),
				browserReq(r.fSecond, "/auth/temp-code/confirm", r.fReq.Add(r.sendGap)),
				logoutReq(fTok, r.fReq.Add(2*r.sendGap)),
			},
		)
		in := iCall("body.cmd.filter.token", String, rTok, fTok, r.rReq.Add(3*r.sendGap), r.fReq.Add(3*r.sendGap), nil, earlier, nil)
		in.Drifts = clockedDrifts()
		ds := Decide(in)
		var authD *Decision
		for i := range ds {
			if ds[i].Outcome == OutcomeRefused {
				t.Fatalf("refresh token lookup refused: %s", oDescribe(ds))
			}
			if ds[i].Recorded == strconv.FormatInt(r.rSecond, 10) && ds[i].Full == strconv.FormatInt(r.fSecond, 10) {
				authD = &ds[i]
			}
		}
		if authD == nil {
			t.Fatalf("expected decision for auth_time %d -> %d; got %s", r.rSecond, r.fSecond, oDescribe(ds))
		}
		if authD.Outcome != OutcomeValue || authD.From.Mock != "test case post-auth-logout-1" || authD.From.Path != "header.Cookie" || !authD.From.Client {
			t.Fatalf("auth_time = %s; want OutcomeValue from test case post-auth-logout-1 header.Cookie (Client=true)", oDescribe([]Decision{*authD}))
		}
		if want := "held only its word"; !strings.Contains(authD.Line, want) {
			t.Errorf("line %q does not contain %q", authD.Line, want)
		}

		// Logout Cookie holds rTok when recorded, but a different token in
		// round F -> stays RefusalTwoSources.
		fOther := cliRefreshJWT(r.fSecond, "cli-jti-other-9", "b3RoZXJzaWc")
		earlierBad := clientSent(t,
			[]string{"post-auth-temp-code-1", "post-auth-temp-code-2", "post-auth-logout-1"},
			[]*models.HTTPReq{
				browserReq(r.rSecond, "/auth/temp-code", r.rReq),
				browserReq(r.rSecond, "/auth/temp-code/confirm", r.rReq.Add(r.sendGap)),
				logoutReq(rTok, r.rReq.Add(2*r.sendGap)),
			},
			[]*models.HTTPReq{
				browserReq(r.fSecond, "/auth/temp-code", r.fReq),
				browserReq(r.fSecond, "/auth/temp-code/confirm", r.fReq.Add(r.sendGap)),
				logoutReq(fOther, r.fReq.Add(2*r.sendGap)),
			},
		)
		inBad := iCall("body.cmd.filter.token", String, rTok, fTok, r.rReq.Add(3*r.sendGap), r.fReq.Add(3*r.sendGap), nil, earlierBad, nil)
		inBad.Drifts = clockedDrifts()
		dsBad := Decide(inBad)
		gotTwo := false
		for _, d := range dsBad {
			if d.Recorded == strconv.FormatInt(r.rSecond, 10) && d.Refusal != nil && d.Refusal.Kind == RefusalTwoSources {
				gotTwo = true
			}
		}
		if !gotTwo {
			t.Fatalf("logout cookie differing in round F = %s; want RefusalTwoSources on auth_time", oDescribe(dsBad))
		}
	})

	t.Run("redirect host in URI outranks sibling host and preserves sent-again", func(t *testing.T) {
		host := func(n int64) string { return "e2e-" + nanos(n) + ".blocked.example" }
		regReq := func(uri string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{
				Method: "POST", URL: "http://localhost:8083/oauth/register", Timestamp: at,
				Header: map[string]string{"Content-Type": "application/json", "Host": "localhost:8083"},
				Body:   `{"redirect_uris":["` + uri + `"]}`,
			}
		}
		authReq := func(uri string, at time.Time) *models.HTTPReq {
			q := url.Values{"redirect_uri": {uri}}
			return &models.HTTPReq{
				Method: "GET", URL: "http://localhost:8083/oauth/authorize?" + q.Encode(), Timestamp: at,
				Header: map[string]string{"Host": "localhost:8083"},
			}
		}
		rCB, fCB := "https://cb."+host(r.rNanos)+"/callback", "https://cb."+host(r.fNanos)+"/callback"
		rMedia, fMedia := "com.example.player://media."+host(r.rNanos)+"/callback", "com.example.player://media."+host(r.fNanos)+"/callback"
		earlier := clientSent(t,
			[]string{"post-oauth-register-1", "get-oauth-authorize-1", "post-oauth-register-2", "get-oauth-authorize-2"},
			[]*models.HTTPReq{
				regReq(rCB, r.rReq),
				authReq(rCB, r.rReq.Add(r.sendGap)),
				regReq(rMedia, r.rReq.Add(2*r.sendGap)),
				authReq(rMedia, r.rReq.Add(3*r.sendGap)),
			},
			[]*models.HTTPReq{
				regReq(fCB, r.fReq),
				authReq(fCB, r.fReq.Add(r.sendGap)),
				regReq(fMedia, r.fReq.Add(2*r.sendGap)),
				authReq(fMedia, r.fReq.Add(3*r.sendGap)),
			},
		)
		in := iCall("body.docs.msgs.0.client_domains.0", String, "media."+host(r.rNanos), "media."+host(r.fNanos),
			r.rReq.Add(4*r.sendGap), r.fReq.Add(4*r.sendGap), nil, earlier, nil)
		in.Drifts = oClientDrifts()
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "test case post-oauth-register-2" || ds[0].From.Path != "body.redirect_uris[0]" || !ds[0].From.Client {
			t.Fatalf("client_domains = %s; want OutcomeValue from test case post-oauth-register-2 body.redirect_uris[0]", oDescribe(ds))
		}
		if want := "; sent again: test case get-oauth-authorize-2 url.query.redirect_uri, first sent at test case post-oauth-register-2 body.redirect_uris[0]"; !strings.Contains(ds[0].Line, want) {
			t.Errorf("line %q does not contain %q", ds[0].Line, want)
		}
		if want := "held only its word"; !strings.Contains(ds[0].Line, want) {
			t.Errorf("line %q does not contain %q", ds[0].Line, want)
		}

		// Two different URIs each holding media.<host> whole must fail closed
		// in rule (b) -> RefusalTwoSources.
		rMediaAlt, fMediaAlt := "com.example.player://media."+host(r.rNanos)+"/other", "com.example.player://media."+host(r.fNanos)+"/other"
		earlierDiff := clientSent(t,
			[]string{"post-oauth-register-1", "post-oauth-register-2", "get-oauth-authorize-2"},
			[]*models.HTTPReq{regReq(rCB, r.rReq), regReq(rMedia, r.rReq.Add(r.sendGap)), authReq(rMediaAlt, r.rReq.Add(2*r.sendGap))},
			[]*models.HTTPReq{regReq(fCB, r.fReq), regReq(fMedia, r.fReq.Add(r.sendGap)), authReq(fMediaAlt, r.fReq.Add(2*r.sendGap))},
		)
		inDiff := iCall("body.docs.msgs.0.client_domains.0", String, "media."+host(r.rNanos), "media."+host(r.fNanos),
			r.rReq.Add(3*r.sendGap), r.fReq.Add(3*r.sendGap), nil, earlierDiff, nil)
		inDiff.Drifts = oClientDrifts()
		if dsD := Decide(inDiff); len(dsD) != 1 || dsD[0].Refusal == nil || dsD[0].Refusal.Kind != RefusalTwoSources {
			t.Fatalf("two different URIs holding media host = %s; want RefusalTwoSources", oDescribe(dsD))
		}

		// Field text glued inside a longer word ("x...z") must NOT match
		// slotHoldsWhole -> stays RefusalTwoSources.
		rGlued, fGlued := "com.example.player://xmedia."+host(r.rNanos)+"z/callback", "com.example.player://xmedia."+host(r.fNanos)+"z/callback"
		earlierGlued := clientSent(t,
			[]string{"post-oauth-register-1", "post-oauth-register-2"},
			[]*models.HTTPReq{regReq(rCB, r.rReq), regReq(rGlued, r.rReq.Add(r.sendGap))},
			[]*models.HTTPReq{regReq(fCB, r.fReq), regReq(fGlued, r.fReq.Add(r.sendGap))},
		)
		inGlued := iCall("body.docs.msgs.0.client_domains.0", String, "media."+host(r.rNanos), "media."+host(r.fNanos),
			r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlierGlued, nil)
		inGlued.Drifts = oClientDrifts()
		if dsG := Decide(inGlued); len(dsG) != 1 || dsG[0].Refusal == nil || dsG[0].Refusal.Kind != RefusalTwoSources {
			t.Fatalf("glued word = %s; want RefusalTwoSources", oDescribe(dsG))
		}

		// Field text preceded by a subdomain dot ("sub.media.<host>") must NOT
		// match slotHoldsWhole -> stays RefusalTwoSources.
		rSub, fSub := "com.example.player://sub.media."+host(r.rNanos)+"/callback", "com.example.player://sub.media."+host(r.fNanos)+"/callback"
		earlierSub := clientSent(t,
			[]string{"post-oauth-register-1", "post-oauth-register-2"},
			[]*models.HTTPReq{regReq(rCB, r.rReq), regReq(rSub, r.rReq.Add(r.sendGap))},
			[]*models.HTTPReq{regReq(fCB, r.fReq), regReq(fSub, r.fReq.Add(r.sendGap))},
		)
		inSub := iCall("body.docs.msgs.0.client_domains.0", String, "media."+host(r.rNanos), "media."+host(r.fNanos),
			r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlierSub, nil)
		inSub.Drifts = oClientDrifts()
		if dsS := Decide(inSub); len(dsS) != 1 || dsS[0].Refusal == nil || dsS[0].Refusal.Kind != RefusalTwoSources {
			t.Fatalf("subdomain prefix = %s; want RefusalTwoSources", oDescribe(dsS))
		}
		// Glued occurrence before a whole occurrence in the same URI still binds.
		rGluedThenWhole := "com.example.player://xmedia." + host(r.rNanos) + "/callback#media." + host(r.rNanos)
		fGluedThenWhole := "com.example.player://xmedia." + host(r.fNanos) + "/callback#media." + host(r.fNanos)
		earlierGluedThenWhole := clientSent(t,
			[]string{"post-oauth-register-1", "post-oauth-register-2"},
			[]*models.HTTPReq{regReq(rCB, r.rReq), regReq(rGluedThenWhole, r.rReq.Add(r.sendGap))},
			[]*models.HTTPReq{regReq(fCB, r.fReq), regReq(fGluedThenWhole, r.fReq.Add(r.sendGap))},
		)
		inGluedThenWhole := iCall("body.docs.msgs.0.client_domains.0", String, "media."+host(r.rNanos), "media."+host(r.fNanos),
			r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlierGluedThenWhole, nil)
		inGluedThenWhole.Drifts = oClientDrifts()
		if dsGW := Decide(inGluedThenWhole); len(dsGW) != 1 || dsGW[0].Outcome != OutcomeValue || dsGW[0].From.Mock != "test case post-oauth-register-2" || dsGW[0].From.Path != "body.redirect_uris[0]" || !dsGW[0].From.Client {
			t.Fatalf("glued occurrence before whole occurrence in same URI = %s; want OutcomeValue from test case post-oauth-register-2 body.redirect_uris[0]", oDescribe(dsGW))
		}
	})

	t.Run("bare second inside a header does not beat a session JWT", func(t *testing.T) {
		earlier := clientSent(t,
			[]string{"post-auth-temp-code-1", "post-auth-other-1"},
			[]*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.rReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.rSecond), "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/other", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"X-Meta": "ts=" + nanos(r.rSecond), "Host": "localhost:8083"}},
			},
			[]*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.fReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.fSecond), "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/other", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"X-Meta": "ts=" + nanos(r.fSecond), "Host": "localhost:8083"}},
			},
		)
		ds := Decide(authTimeCall(r.rSecond, r.fSecond, r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), earlier))
		if len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalTwoSources {
			t.Fatalf("bare second in X-Meta beside session JWT = %s; want RefusalTwoSources", oDescribe(ds))
		}
	})

	t.Run("second-derived and untrusted JWT fields in unrelated header stay two sources", func(t *testing.T) {
		enc := base64.RawURLEncoding
		b64 := func(s string) string { return enc.EncodeToString([]byte(s)) }
		iso := func(n int64) string { return time.Unix(n, 0).UTC().Format(time.RFC3339) }
		tsJSON := func(n int64) string { return b64(`{"ts":` + nanos(n) + `}`) }
		tsStrJSON := func(n int64) string { return b64(`{"ts":"` + nanos(n) + `"}`) }
		timeOnlyJSON := func(n int64) string {
			return b64(`{"sub":"u-1","iat":` + nanos(n) + `,"exp":` + nanos(n+3600) + `}`)
		}
		withJtiJSON := func(n int64, jti string) string {
			return b64(`{"auth_time":` + nanos(n) + `,"jti":"` + jti + `","exp":` + nanos(n+86400) + `}`)
		}
		withTagJSON := func(n int64, tag string) string {
			return b64(`{"auth_time":` + nanos(n) + `,"tag":"` + tag + `"}`)
		}
		noneHdr := b64(`{"alg":"none","typ":"JWT"}`)
		upperNoneHdr := b64(`{"alg":"NONE"}`)
		noAlgHdr := b64(`{"typ":"JWT"}`)
		hsHdr := b64(`{"alg":"HS256","typ":"JWT"}`)
		constPayload := b64(`{"v":1}`)
		signHS256 := func(hdr, payload string) string {
			mac := hmac.New(sha256.New, []byte("test-signing-key"))
			mac.Write([]byte(hdr + "." + payload))
			return hdr + "." + payload + "." + enc.EncodeToString(mac.Sum(nil))
		}
		rWithJti := withJtiJSON(r.rSecond, "jti-rec-1")
		fWithJti := withJtiJSON(r.fSecond, "jti-live-2")
		for _, tc := range []struct {
			name                  string
			wantRecorded          string
			recField, liveField   string
			recHeader, liveHeader string
		}{
			{
				name:         "constant affix around unix second",
				wantRecorded: nanos(r.rSecond),
				recField:     "ts=" + nanos(r.rSecond),
				liveField:    "ts=" + nanos(r.fSecond),
				recHeader:    "ts=" + nanos(r.rSecond) + "; trace=abc",
				liveHeader:   "ts=" + nanos(r.fSecond) + "; trace=abc",
			},
			{
				name:         "derived affix from the same second",
				wantRecorded: nanos(r.rSecond),
				recField:     "ts=" + nanos(r.rSecond) + ";until=" + nanos(r.rSecond+60),
				liveField:    "ts=" + nanos(r.fSecond) + ";until=" + nanos(r.fSecond+60),
				recHeader:    "ts=" + nanos(r.rSecond) + ";until=" + nanos(r.rSecond+60) + "; trace=abc",
				liveHeader:   "ts=" + nanos(r.fSecond) + ";until=" + nanos(r.fSecond+60) + "; trace=abc",
			},
			{
				name:         "same second repeated twice",
				wantRecorded: nanos(r.rSecond),
				recField:     "from=" + nanos(r.rSecond) + "&to=" + nanos(r.rSecond),
				liveField:    "from=" + nanos(r.fSecond) + "&to=" + nanos(r.fSecond),
				recHeader:    "from=" + nanos(r.rSecond) + "&to=" + nanos(r.rSecond) + "; trace=abc",
				liveHeader:   "from=" + nanos(r.fSecond) + "&to=" + nanos(r.fSecond) + "; trace=abc",
			},
			{
				name:         "constant affix around RFC3339 second",
				wantRecorded: iso(r.rSecond),
				recField:     "issued " + iso(r.rSecond),
				liveField:    "issued " + iso(r.fSecond),
				recHeader:    "issued " + iso(r.rSecond) + "; trace=abc",
				liveHeader:   "issued " + iso(r.fSecond) + "; trace=abc",
			},
			{
				name:         "unsigned base64url JSON around second",
				wantRecorded: nanos(r.rSecond),
				recField:     tsJSON(r.rSecond),
				liveField:    tsJSON(r.fSecond),
				recHeader:    "cursor=" + tsJSON(r.rSecond) + "; trace=abc",
				liveHeader:   "cursor=" + tsJSON(r.fSecond) + "; trace=abc",
			},
			{
				name:         "second written as milliseconds with trailing zeros",
				wantRecorded: nanos(r.rSecond) + "000",
				recField:     "ts=" + nanos(r.rSecond) + "000",
				liveField:    "ts=" + nanos(r.fSecond) + "000",
				recHeader:    "ts=" + nanos(r.rSecond) + "000; trace=abc",
				liveHeader:   "ts=" + nanos(r.fSecond) + "000; trace=abc",
			},
			{
				name:         "unsigned JWT with changing jti and empty signature",
				wantRecorded: nanos(r.rSecond),
				recField:     hsHdr + "." + rWithJti + ".",
				liveField:    hsHdr + "." + fWithJti + ".",
				recHeader:    "tok=" + hsHdr + "." + rWithJti + ".; trace=abc",
				liveHeader:   "tok=" + hsHdr + "." + fWithJti + ".; trace=abc",
			},
			{
				name:         "constant-signature JWT with changing jti",
				wantRecorded: nanos(r.rSecond),
				recField:     hsHdr + "." + rWithJti + ".c2lnbmF0dXJl",
				liveField:    hsHdr + "." + fWithJti + ".c2lnbmF0dXJl",
				recHeader:    "tok=" + hsHdr + "." + rWithJti + ".c2lnbmF0dXJl; trace=abc",
				liveHeader:   "tok=" + hsHdr + "." + fWithJti + ".c2lnbmF0dXJl; trace=abc",
			},
			{
				name:         "alg none JWT with changing third part and jti",
				wantRecorded: nanos(r.rSecond),
				recField:     noneHdr + "." + rWithJti + ".c2lnUg",
				liveField:    noneHdr + "." + fWithJti + ".c2lnRg",
				recHeader:    "tok=" + noneHdr + "." + rWithJti + ".c2lnUg; trace=abc",
				liveHeader:   "tok=" + noneHdr + "." + fWithJti + ".c2lnRg; trace=abc",
			},
			{
				name:         "uppercase alg NONE JWT with changing third part and jti",
				wantRecorded: nanos(r.rSecond),
				recField:     upperNoneHdr + "." + rWithJti + ".c2lnUg",
				liveField:    upperNoneHdr + "." + fWithJti + ".c2lnRg",
				recHeader:    "tok=" + upperNoneHdr + "." + rWithJti + ".c2lnUg; trace=abc",
				liveHeader:   "tok=" + upperNoneHdr + "." + fWithJti + ".c2lnRg; trace=abc",
			},
			{
				name:         "JWT header missing alg with changing third part and jti",
				wantRecorded: nanos(r.rSecond),
				recField:     noAlgHdr + "." + rWithJti + ".c2lnUg",
				liveField:    noAlgHdr + "." + fWithJti + ".c2lnRg",
				recHeader:    "tok=" + noAlgHdr + "." + rWithJti + ".c2lnUg; trace=abc",
				liveHeader:   "tok=" + noAlgHdr + "." + fWithJti + ".c2lnRg; trace=abc",
			},
			{
				name:         "non-JOSE first segment with changing third part and jti",
				wantRecorded: nanos(r.rSecond),
				recField:     "Zm9vYmFy." + rWithJti + ".bm9pc2Ux",
				liveField:    "Zm9vYmFy." + fWithJti + ".bm9pc2Uy",
				recHeader:    "tok=Zm9vYmFy." + rWithJti + ".bm9pc2Ux; trace=abc",
				liveHeader:   "tok=Zm9vYmFy." + fWithJti + ".bm9pc2Uy; trace=abc",
			},
			{
				name:         "alg none in recording only with changing jti",
				wantRecorded: nanos(r.rSecond),
				recField:     noneHdr + "." + rWithJti + ".c2lnUg",
				liveField:    hsHdr + "." + fWithJti + ".c2lnRg",
				recHeader:    "tok=" + noneHdr + "." + rWithJti + ".c2lnUg; trace=abc",
				liveHeader:   "tok=" + hsHdr + "." + fWithJti + ".c2lnRg; trace=abc",
			},
			{
				name:         "alg none in round F only with changing jti",
				wantRecorded: nanos(r.rSecond),
				recField:     hsHdr + "." + rWithJti + ".c2lnUg",
				liveField:    noneHdr + "." + fWithJti + ".c2lnRg",
				recHeader:    "tok=" + hsHdr + "." + rWithJti + ".c2lnUg; trace=abc",
				liveHeader:   "tok=" + noneHdr + "." + fWithJti + ".c2lnRg; trace=abc",
			},
			{
				name:         "HS256 deterministic HMAC over second-only payload",
				wantRecorded: nanos(r.rSecond),
				recField:     signHS256(hsHdr, tsJSON(r.rSecond)),
				liveField:    signHS256(hsHdr, tsJSON(r.fSecond)),
				recHeader:    "tok=" + signHS256(hsHdr, tsJSON(r.rSecond)) + "; trace=abc",
				liveHeader:   "tok=" + signHS256(hsHdr, tsJSON(r.fSecond)) + "; trace=abc",
			},
			{
				name:         "HS256 deterministic HMAC over sub, iat, and exp only",
				wantRecorded: nanos(r.rSecond),
				recField:     signHS256(hsHdr, timeOnlyJSON(r.rSecond)),
				liveField:    signHS256(hsHdr, timeOnlyJSON(r.fSecond)),
				recHeader:    "tok=" + signHS256(hsHdr, timeOnlyJSON(r.rSecond)) + "; trace=abc",
				liveHeader:   "tok=" + signHS256(hsHdr, timeOnlyJSON(r.fSecond)) + "; trace=abc",
			},
			{
				name:         "HS256 string second claim without other changed claim",
				wantRecorded: nanos(r.rSecond),
				recField:     hsHdr + "." + tsStrJSON(r.rSecond) + ".c2lnUg",
				liveField:    hsHdr + "." + tsStrJSON(r.fSecond) + ".c2lnRg",
				recHeader:    "tok=" + hsHdr + "." + tsStrJSON(r.rSecond) + ".c2lnUg; trace=abc",
				liveHeader:   "tok=" + hsHdr + "." + tsStrJSON(r.fSecond) + ".c2lnRg; trace=abc",
			},
			{
				name:         "HS256 JWT whose other changed claim is instant-shaped in recording only",
				wantRecorded: nanos(r.rSecond),
				recField:     signHS256(hsHdr, withTagJSON(r.rSecond, nanos(r.rSecond+120))),
				liveField:    signHS256(hsHdr, withTagJSON(r.fSecond, "fresh-nonce")),
				recHeader:    "tok=" + signHS256(hsHdr, withTagJSON(r.rSecond, nanos(r.rSecond+120))) + "; trace=abc",
				liveHeader:   "tok=" + signHS256(hsHdr, withTagJSON(r.fSecond, "fresh-nonce")) + "; trace=abc",
			},
			{
				name:         "HS256 JWT whose other changed claim is instant-shaped in round F only",
				wantRecorded: nanos(r.rSecond),
				recField:     signHS256(hsHdr, withTagJSON(r.rSecond, "fresh-nonce")),
				liveField:    signHS256(hsHdr, withTagJSON(r.fSecond, nanos(r.fSecond+120))),
				recHeader:    "tok=" + signHS256(hsHdr, withTagJSON(r.rSecond, "fresh-nonce")) + "; trace=abc",
				liveHeader:   "tok=" + signHS256(hsHdr, withTagJSON(r.fSecond, nanos(r.fSecond+120))) + "; trace=abc",
			},
			{
				name:         "HS256 JWT with second embedded inside string claim alongside changing jti",
				wantRecorded: nanos(r.rSecond),
				recField:     signHS256(hsHdr, b64(`{"note":"issued `+nanos(r.rSecond)+`","jti":"jti-rec-1"}`)),
				liveField:    signHS256(hsHdr, b64(`{"note":"issued `+nanos(r.fSecond)+`","jti":"jti-live-2"}`)),
				recHeader:    "tok=" + signHS256(hsHdr, b64(`{"note":"issued `+nanos(r.rSecond)+`","jti":"jti-rec-1"}`)) + "; trace=abc",
				liveHeader:   "tok=" + signHS256(hsHdr, b64(`{"note":"issued `+nanos(r.fSecond)+`","jti":"jti-live-2"}`)) + "; trace=abc",
			},
			{
				name:         "three-dot text with second outside JWT claim",
				wantRecorded: nanos(r.rSecond),
				recField:     "ts=" + nanos(r.rSecond) + "." + constPayload + ".c2lnMQ",
				liveField:    "ts=" + nanos(r.fSecond) + "." + constPayload + ".c2lnMg",
				recHeader:    "tok=ts=" + nanos(r.rSecond) + "." + constPayload + ".c2lnMQ; trace=abc",
				liveHeader:   "tok=ts=" + nanos(r.fSecond) + "." + constPayload + ".c2lnMg; trace=abc",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				earlier := clientSent(t,
					[]string{"post-auth-temp-code-1", "post-auth-other-1"},
					[]*models.HTTPReq{
						{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.rReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.rSecond), "Host": "localhost:8083"}},
						{Method: "POST", URL: "http://localhost:8083/auth/other", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"X-Meta": tc.recHeader, "Host": "localhost:8083"}},
					},
					[]*models.HTTPReq{
						{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.fReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.fSecond), "Host": "localhost:8083"}},
						{Method: "POST", URL: "http://localhost:8083/auth/other", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"X-Meta": tc.liveHeader, "Host": "localhost:8083"}},
					},
				)
				in := iCall("body.docs.msgs.0.stamp", String, tc.recField, tc.liveField,
					r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				ds := Decide(in)
				foundInstant := false
				for _, d := range ds {
					if d.Recorded == tc.wantRecorded {
						foundInstant = true
						if d.Refusal == nil || d.Refusal.Kind != RefusalTwoSources {
							t.Fatalf("%s: instant %q = %s; want RefusalTwoSources (all: %s)", tc.name, tc.wantRecorded, oDescribe([]Decision{d}), oDescribe(ds))
						}
					}
				}
				if !foundInstant {
					t.Fatalf("%s: no decision for instant %q in %s", tc.name, tc.wantRecorded, oDescribe(ds))
				}
			})
		}

		// Positive JWT row: real HS256 HMAC over auth_time + changing non-instant jti + exp binds.
		rSigned := signHS256(hsHdr, rWithJti)
		fSigned := signHS256(hsHdr, fWithJti)
		earlierSigned := clientSent(t,
			[]string{"post-auth-temp-code-1", "post-auth-other-1"},
			[]*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.rReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.rSecond), "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/other", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"X-Meta": "tok=" + rSigned + "; trace=abc", "Host": "localhost:8083"}},
			},
			[]*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.fReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.fSecond), "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/other", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"X-Meta": "tok=" + fSigned + "; trace=abc", "Host": "localhost:8083"}},
			},
		)
		inSigned := iCall("body.docs.msgs.0.stamp", String, rSigned, fSigned,
			r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlierSigned, nil)
		inSigned.Drifts = clockedDrifts()
		dsSigned := Decide(inSigned)
		var authD *Decision
		for i := range dsSigned {
			if dsSigned[i].Outcome == OutcomeRefused {
				t.Fatalf("signed HS256 JWT with changing jti refused: %s", oDescribe(dsSigned))
			}
			if dsSigned[i].Recorded == nanos(r.rSecond) && dsSigned[i].Full == nanos(r.fSecond) {
				authD = &dsSigned[i]
			}
		}
		if authD == nil || authD.Outcome != OutcomeValue || authD.From.Mock != "test case post-auth-other-1" || authD.From.Path != "header.X-Meta" {
			t.Fatalf("signed HS256 JWT with changing jti auth_time = %s; want OutcomeValue from test case post-auth-other-1 header.X-Meta", oDescribe(dsSigned))
		}
	})

	t.Run("bare, constant-fraction, single-run, unread, or non-ASCII-glued fields stay two sources", func(t *testing.T) {
		rFine := nanos(r.rSecond) + "123"
		fFine := nanos(r.fSecond) + "456"
		rZero := nanos(r.rSecond) + "000"
		fZero := nanos(r.fSecond) + "000"
		rEndSec := time.Unix(r.rSecond, 999_000_000).UTC().Format("2006-01-02T15:04:05.000Z")
		fEndSec := time.Unix(r.fSecond, 999_000_000).UTC().Format("2006-01-02T15:04:05.000Z")
		rHalfMs := strconv.FormatInt(r.rSecond*1000+500, 10)
		fHalfMs := strconv.FormatInt(r.fSecond*1000+500, 10)
		rConstNs := strconv.FormatInt(r.rSecond*1e9+123456789, 10)
		fConstNs := strconv.FormatInt(r.fSecond*1e9+123456789, 10)
		rFracHalf := nanos(r.rSecond) + ".5"
		fFracHalf := nanos(r.fSecond) + ".5"
		for _, tc := range []struct {
			name                  string
			recFirst, liveFirst   string
			recField, liveField   string
			recHeader, liveHeader string
		}{
			{
				name:       "bare millisecond instant embedded in header",
				recFirst:   "stamp-" + rFine,
				liveFirst:  "stamp-" + fFine,
				recField:   rFine,
				liveField:  fFine,
				recHeader:  "ts=" + rFine + "; trace=abc",
				liveHeader: "ts=" + fFine + "; trace=abc",
			},
			{
				name:       "sub-second in recording only, whole second in round F",
				recFirst:   "stamp-" + rFine,
				liveFirst:  "stamp-" + fZero,
				recField:   "ts=" + rFine,
				liveField:  "ts=" + fZero,
				recHeader:  "ts=" + rFine + "; trace=abc",
				liveHeader: "ts=" + fZero + "; trace=abc",
			},
			{
				name:       "whole second in recording, sub-second in round F only",
				recFirst:   "stamp-" + rZero,
				liveFirst:  "stamp-" + fFine,
				recField:   "ts=" + rZero,
				liveField:  "ts=" + fFine,
				recHeader:  "ts=" + rZero + "; trace=abc",
				liveHeader: "ts=" + fFine + "; trace=abc",
			},
			{
				name:       "constant end-of-second RFC3339 fraction (.999Z)",
				recFirst:   "stamp " + rEndSec,
				liveFirst:  "stamp " + fEndSec,
				recField:   "to " + rEndSec,
				liveField:  "to " + fEndSec,
				recHeader:  "to " + rEndSec + "; trace=abc",
				liveHeader: "to " + fEndSec + "; trace=abc",
			},
			{
				name:       "constant millisecond offset on clock second",
				recFirst:   "stamp-" + rHalfMs,
				liveFirst:  "stamp-" + fHalfMs,
				recField:   "ts=" + rHalfMs,
				liveField:  "ts=" + fHalfMs,
				recHeader:  "ts=" + rHalfMs + "; trace=abc",
				liveHeader: "ts=" + fHalfMs + "; trace=abc",
			},
			{
				name:       "constant nanosecond offset on clock second",
				recFirst:   "stamp-" + rConstNs,
				liveFirst:  "stamp-" + fConstNs,
				recField:   "e2e-" + rConstNs,
				liveField:  "e2e-" + fConstNs,
				recHeader:  "n=e2e-" + rConstNs,
				liveHeader: "n=e2e-" + fConstNs,
			},
			{
				name:       "constant decimal second fraction (.5)",
				recFirst:   "stamp-" + rFracHalf,
				liveFirst:  "stamp-" + fFracHalf,
				recField:   "ts=" + rFracHalf,
				liveField:  "ts=" + fFracHalf,
				recHeader:  "ts=" + rFracHalf + "; trace=abc",
				liveHeader: "ts=" + fFracHalf + "; trace=abc",
			},
			{
				name:       "ten-digit number with leading zero and no parsed moment",
				recFirst:   "stamp-0123456789",
				liveFirst:  "stamp-0123456852",
				recField:   "ts=0123456789",
				liveField:  "ts=0123456852",
				recHeader:  "ts=0123456789; trace=abc",
				liveHeader: "ts=0123456852; trace=abc",
			},
			{
				name:       "nineteen-digit number past clock range with no parsed moment",
				recFirst:   "stamp-9999999999999999123",
				liveFirst:  "stamp-9999999999999999456",
				recField:   "ts=9999999999999999123",
				liveField:  "ts=9999999999999999456",
				recHeader:  "ts=9999999999999999123; trace=abc",
				liveHeader: "ts=9999999999999999456; trace=abc",
			},
			{
				name:       "non-ASCII letter glued before embedded field",
				recFirst:   "stamp-" + nanos(r.rNanos),
				liveFirst:  "stamp-" + nanos(r.fNanos),
				recField:   "e2e-" + nanos(r.rNanos),
				liveField:  "e2e-" + nanos(r.fNanos),
				recHeader:  "n=\u00e9e2e-" + nanos(r.rNanos),
				liveHeader: "n=\u00e9e2e-" + nanos(r.fNanos),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				earlier := clientSent(t,
					[]string{"post-stamp-1", "post-stamp-2"},
					[]*models.HTTPReq{
						{Method: "POST", URL: "http://localhost:8083/stamp/first", Timestamp: r.rReq, Header: map[string]string{"X-First": tc.recFirst, "Host": "localhost:8083"}},
						{Method: "POST", URL: "http://localhost:8083/stamp/other", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"X-Meta": tc.recHeader, "Host": "localhost:8083"}},
					},
					[]*models.HTTPReq{
						{Method: "POST", URL: "http://localhost:8083/stamp/first", Timestamp: r.fReq, Header: map[string]string{"X-First": tc.liveFirst, "Host": "localhost:8083"}},
						{Method: "POST", URL: "http://localhost:8083/stamp/other", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"X-Meta": tc.liveHeader, "Host": "localhost:8083"}},
					},
				)
				in := iCall("body.docs.msgs.0.stamp", String, tc.recField, tc.liveField,
					r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				ds := Decide(in)
				if len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalTwoSources {
					t.Fatalf("%s = %s; want RefusalTwoSources", tc.name, oDescribe(ds))
				}
			})
		}
	})

	t.Run("millisecond-precision and overlapping periodic embedded fields bind", func(t *testing.T) {
		rMs := nanos(r.rMillis)
		fMs := nanos(r.fMillis)
		rRFCMs := time.Unix(0, r.rNanos).UTC().Format("2006-01-02T15:04:05.000Z")
		fRFCMs := time.Unix(0, r.fNanos).UTC().Format("2006-01-02T15:04:05.000Z")
		rRep := "e2e-" + nanos(r.rNanos) + ";e2e-" + nanos(r.rNanos)
		fRep := "e2e-" + nanos(r.fNanos) + ";e2e-" + nanos(r.fNanos)
		for _, tc := range []struct {
			name                  string
			recFirst, liveFirst   string
			recField, liveField   string
			recHeader, liveHeader string
		}{
			{
				name:       "unix millisecond timestamp with affix",
				recFirst:   "stamp-" + rMs,
				liveFirst:  "stamp-" + fMs,
				recField:   "ts=" + rMs,
				liveField:  "ts=" + fMs,
				recHeader:  "ts=" + rMs + "; trace=abc",
				liveHeader: "ts=" + fMs + "; trace=abc",
			},
			{
				name:       "RFC3339 millisecond timestamp with affix",
				recFirst:   "stamp " + rRFCMs,
				liveFirst:  "stamp " + fRFCMs,
				recField:   "at " + rRFCMs,
				liveField:  "at " + fRFCMs,
				recHeader:  "at " + rRFCMs + "; trace=abc",
				liveHeader: "at " + fRFCMs + "; trace=abc",
			},
			{
				name:       "periodic text where only overlapping later occurrence is whole",
				recFirst:   "stamp-" + nanos(r.rNanos),
				liveFirst:  "stamp-" + nanos(r.fNanos),
				recField:   rRep,
				liveField:  fRep,
				recHeader:  "x" + rRep + ";e2e-" + nanos(r.rNanos),
				liveHeader: "x" + fRep + ";e2e-" + nanos(r.fNanos),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				earlier := clientSent(t,
					[]string{"post-stamp-1", "post-stamp-2"},
					[]*models.HTTPReq{
						{Method: "POST", URL: "http://localhost:8083/stamp/first", Timestamp: r.rReq, Header: map[string]string{"X-First": tc.recFirst, "Host": "localhost:8083"}},
						{Method: "POST", URL: "http://localhost:8083/stamp/other", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"X-Meta": tc.recHeader, "Host": "localhost:8083"}},
					},
					[]*models.HTTPReq{
						{Method: "POST", URL: "http://localhost:8083/stamp/first", Timestamp: r.fReq, Header: map[string]string{"X-First": tc.liveFirst, "Host": "localhost:8083"}},
						{Method: "POST", URL: "http://localhost:8083/stamp/other", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"X-Meta": tc.liveHeader, "Host": "localhost:8083"}},
					},
				)
				in := iCall("body.docs.msgs.0.stamp", String, tc.recField, tc.liveField,
					r.rReq.Add(2*r.sendGap), r.fReq.Add(2*r.sendGap), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				ds := Decide(in)
				if len(ds) == 0 {
					t.Fatalf("%s: no decisions", tc.name)
				}
				for _, d := range ds {
					if d.Outcome != OutcomeValue || d.From.Mock != "test case post-stamp-2" || d.From.Path != "header.X-Meta" {
						t.Fatalf("%s = %s; want OutcomeValue from test case post-stamp-2 header.X-Meta", tc.name, oDescribe(ds))
					}
				}
			})
		}
	})

	t.Run("exact suite name takes priority over embedded note", func(t *testing.T) {
		rName, fName := "e2e-vh-"+nanos(r.rNanos)+"-renamed", "e2e-vh-"+nanos(r.fNanos)+"-renamed"
		earlierNote := clientSent(t,
			[]string{"post-query-36", "post-query-38"},
			[]*models.HTTPReq{
				e2eQuery("NoteTestSuite", `{"note":"renamed to `+rName+` today"}`, r.rReq),
				e2eQuery("UpdateTestSuite", `{"testSuiteInput":{"name":"`+rName+`"}}`, r.rReq.Add(r.sendGap)),
			},
			[]*models.HTTPReq{
				e2eQuery("NoteTestSuite", `{"note":"renamed to `+fName+` today"}`, r.fReq),
				e2eQuery("UpdateTestSuite", `{"testSuiteInput":{"name":"`+fName+`"}}`, r.fReq.Add(r.sendGap)),
			},
		)
		dsNote := r.clientValue("body.docs.msgs.0.delta.name", String, rName, fName, earlierNote)
		if len(dsNote) != 1 || dsNote[0].Outcome != OutcomeValue || dsNote[0].From.Mock != "test case post-query-38" || dsNote[0].From.Path != "body.variables.testSuiteInput.name" || !dsNote[0].From.Client {
			t.Fatalf("exact suite name beside embedded note = %s; want OutcomeValue at test case post-query-38", oDescribe(dsNote))
		}
	})

	t.Run("exact suite name sent twice takes priority over embedded mention", func(t *testing.T) {
		rDel, fDel := "e2e-del-"+nanos(r.rNanos), "e2e-del-"+nanos(r.fNanos)
		earlierDup := clientSent(t,
			[]string{"post-query-45", "post-query-46", "post-query-47"},
			[]*models.HTTPReq{
				e2eQuery("InsertTestSuite", `{"testSuiteInput":{"name":"`+rDel+`"}}`, r.rReq),
				e2eQuery("DeleteTestSuite", `{"testSuiteInput":{"name":"`+rDel+`"}}`, r.rReq.Add(r.sendGap)),
				e2eQuery("AuditTestSuite", `{"note":"name:`+rDel+`"}`, r.rReq.Add(2*r.sendGap)),
			},
			[]*models.HTTPReq{
				e2eQuery("InsertTestSuite", `{"testSuiteInput":{"name":"`+fDel+`"}}`, r.fReq),
				e2eQuery("DeleteTestSuite", `{"testSuiteInput":{"name":"`+fDel+`"}}`, r.fReq.Add(r.sendGap)),
				e2eQuery("AuditTestSuite", `{"note":"name:`+fDel+`"}`, r.fReq.Add(2*r.sendGap)),
			},
		)
		inDup := iCall("body.docs.msgs.0.delta.name", String, rDel, fDel,
			r.rReq.Add(3*r.sendGap), r.fReq.Add(3*r.sendGap), nil, earlierDup, nil)
		inDup.Drifts = oClientDrifts()
		dsDup := Decide(inDup)
		if len(dsDup) != 1 || dsDup[0].Outcome != OutcomeValue || dsDup[0].From.Mock != "test case post-query-45" || dsDup[0].From.Path != "body.variables.testSuiteInput.name" || !dsDup[0].From.Client {
			t.Fatalf("exact suite name sent twice beside embedded mention = %s; want OutcomeValue at test case post-query-45", oDescribe(dsDup))
		}
		if want := "; sent again: test case post-query-46 body.variables.testSuiteInput.name, first sent at test case post-query-45 body.variables.testSuiteInput.name"; !strings.Contains(dsDup[0].Line, want) {
			t.Errorf("line %q does not contain %q", dsDup[0].Line, want)
		}
	})

	t.Run("exact refresh token body field outranks embedded logout header and session cookie", func(t *testing.T) {
		rTok := cliRefreshJWT(r.rSecond, "cli-jti-exact-1", "cmVmc2lnMQ")
		fTok := cliRefreshJWT(r.fSecond, "cli-jti-exact-2", "cmVmc2lnMg")
		earlierTok := clientSent(t,
			[]string{"post-auth-temp-code-1", "post-auth-refresh-1", "post-auth-logout-1"},
			[]*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.rReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.rSecond), "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/refresh", Timestamp: r.rReq.Add(r.sendGap), Header: map[string]string{"Content-Type": "application/json", "Host": "localhost:8083"}, Body: `{"refresh_token":"` + rTok + `"}`},
				{Method: "POST", URL: "http://localhost:8083/auth/logout", Timestamp: r.rReq.Add(2 * r.sendGap), Header: map[string]string{"Authorization": "Bearer " + rTok, "Host": "localhost:8083"}},
			},
			[]*models.HTTPReq{
				{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: r.fReq, Header: map[string]string{"Cookie": "jwt_token_staging=" + signInJWT(r.fSecond), "Host": "localhost:8083"}},
				{Method: "POST", URL: "http://localhost:8083/auth/refresh", Timestamp: r.fReq.Add(r.sendGap), Header: map[string]string{"Content-Type": "application/json", "Host": "localhost:8083"}, Body: `{"refresh_token":"` + fTok + `"}`},
				{Method: "POST", URL: "http://localhost:8083/auth/logout", Timestamp: r.fReq.Add(2 * r.sendGap), Header: map[string]string{"Authorization": "Bearer " + fTok, "Host": "localhost:8083"}},
			},
		)
		inTok := iCall("body.cmd.filter.token", String, rTok, fTok, r.rReq.Add(3*r.sendGap), r.fReq.Add(3*r.sendGap), nil, earlierTok, nil)
		inTok.Drifts = clockedDrifts()
		dsTok := Decide(inTok)
		var authD *Decision
		for i := range dsTok {
			if dsTok[i].Outcome == OutcomeRefused {
				t.Fatalf("exact refresh token beside Bearer logout header refused: %s", oDescribe(dsTok))
			}
			if dsTok[i].Recorded == strconv.FormatInt(r.rSecond, 10) && dsTok[i].Full == strconv.FormatInt(r.fSecond, 10) {
				authD = &dsTok[i]
			}
		}
		if authD == nil || authD.Outcome != OutcomeValue || authD.From.Mock != "test case post-auth-refresh-1" || authD.From.Path != "body.refresh_token" || !authD.From.Client {
			t.Fatalf("exact refresh token auth_time = %s; want OutcomeValue at test case post-auth-refresh-1 body.refresh_token", oDescribe(dsTok))
		}
	})
}
