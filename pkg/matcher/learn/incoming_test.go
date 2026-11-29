package learn

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// signInCase is the request api-server's e2e client sends to park a login
// code (post-auth-temp-code-4): its session cookie a token it signed at
// authTime, sent at at.
func signInCase(authTime int64, at time.Time) *models.HTTPReq {
	return &models.HTTPReq{Method: "POST", URL: "http://localhost:8083/auth/temp-code", Timestamp: at,
		Header: map[string]string{"Content-Type": "application/json", "Cookie": "jwt_token_staging=" + signInJWT(authTime), "Host": "localhost:8083"},
		Body:   `{"code":"E2EHANDOFF1"}`}
}

// authTimeCall is the login-code insert's authTime leaf, recorded holding
// rec at rAt and holding live in record's full round, the call reaching
// keploy at fAt, with the places earlier.
func authTimeCall(rec, live int64, rAt, fAt time.Time, earlier []Earlier) Input {
	const p = "body.docs.msgs.0.authTime.$numberLong"
	in := iCall(p, Number, strconv.FormatInt(rec, 10), strconv.FormatInt(live, 10), rAt, fAt, nil, earlier, nil)
	in.Drifts = clockedDrifts()
	return in
}

// TestAClientTestsRequestIsAPlaceOfTheCallsItLedTo: a client test (keploy
// mock's) has no keploy test case to give its request; the requests its
// harness sends the application are its own. The login code's authTime is
// the auth_time of the session token the client signed and sent in its
// cookie. Each request of the test that reaches the application, paired
// with the one the test sent in its recording, is a place of the calls made
// after it in both runs: authTime is a variable of that request's Cookie,
// never a read of the call's clock. A request that reached the application
// after the call in either run is no place of it.
func TestAClientTestsRequestIsAPlaceOfTheCallsItLedTo(t *testing.T) {
	signed := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	gap := 69 * time.Second
	recReq, liveReq := signed.Add(497*time.Millisecond), signed.Add(gap+497*time.Millisecond)
	rCall, fCall := recReq.Add(time.Millisecond), liveReq.Add(time.Millisecond)
	rec, live := signed.Unix(), signed.Add(gap).Unix()
	const signIn = "test case post-auth-temp-code-4"
	placed := func(at time.Time) []Earlier {
		tr := NewTracker()
		tr.Begin()
		tr.SetCases([]ClientCase{
			{Name: "get-client-v1-apps-1", Req: &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/client/v1/apps", Timestamp: signed}},
			{Name: "post-auth-temp-code-4", Req: signInCase(rec, recReq)},
		})
		if !tr.Incoming(signInCase(live, liveReq), "", at) {
			t.Fatal("the run's login-code request paired with no recorded request of the test; want post-auth-temp-code-4")
		}
		return tr.Placed().Earlier
	}

	d := Decide(authTimeCall(rec, live, rCall, fCall, placed(liveReq)))
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case post-auth-temp-code-4" || d[0].From.Path != "header.Cookie" || d[0].Clock != nil || !d[0].From.Client {
		t.Fatalf("authTime %d -> %d, the auth_time of the token the client sent before the call: %s (client test's request: %v); want a Value of test case post-auth-temp-code-4's header.Cookie, a client test's, no clock", rec, live, oDescribe(d), len(d) == 1 && d[0].From.Client)
	}

	// The same request, reaching the application after the call in
	// record's full round, held nothing the call could have taken.
	d = Decide(authTimeCall(rec, live, rCall, fCall, placed(fCall.Add(time.Microsecond))))
	if len(d) == 1 && d[0].From.Mock == signIn {
		t.Fatalf("a request that reached the application after the call is a place of it: %s", oDescribe(d))
	}
	// And after the call in its recording.
	late := authTimeCall(rec, live, recReq.Add(-time.Microsecond), fCall, placed(liveReq))
	if d = Decide(late); len(d) == 1 && d[0].From.Mock == signIn {
		t.Fatalf("a request recorded after the call is a place of it: %s", oDescribe(d))
	}
	// A request whose recorded instant keploy does not hold.
	untimed := func() []Earlier {
		tr := NewTracker()
		tr.Begin()
		tr.SetCases([]ClientCase{{Name: "post-auth-temp-code-4", Req: signInCase(rec, time.Time{})}})
		tr.Incoming(signInCase(live, liveReq), "", liveReq)
		return tr.Placed().Earlier
	}
	if d = Decide(authTimeCall(rec, live, rCall, fCall, untimed())); len(d) == 1 && d[0].From.Mock == signIn {
		t.Fatalf("a request whose recorded instant is not known is a place: %s", oDescribe(d))
	}
	// A reading that is not told the call's arrival in record's full round
	// (ClassifyIn) reads no client test's request.
	for _, ln := range ClassifyIn(clockedDrifts(), []string{"body.docs.msgs.0.authTime.$numberLong"}, authTimeCall(rec, live, rCall, fCall, nil).Live, authTimeCall(rec, live, rCall, fCall, nil).Rec, rCall, placed(liveReq), nil, nil, nil) {
		if ln.From.Mock == signIn {
			t.Fatalf("ClassifyIn, told no arrival, read the client's request as a place: %s from %+v", ln.Kind, ln.From)
		}
	}
	// Where the call's arrival in record's full round is not told, keploy
	// cannot show the client sent it before.
	unknown := authTimeCall(rec, live, rCall, time.Time{}, placed(liveReq))
	if d = Decide(unknown); len(d) == 1 && d[0].From.Mock == signIn {
		t.Fatalf("a request is a place of a call whose arrival is not told: %s", oDescribe(d))
	}
}

// A client test's request left out of a call's places, as one that reached
// the application after the call, leaves the call's other places in: the
// value an exchange answered the application before the call binds there.
func TestALateClientRequestLeavesTheCallsOtherPlaces(t *testing.T) {
	signed := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	gap := 69 * time.Second
	recReq, liveReq := signed.Add(497*time.Millisecond), signed.Add(gap+497*time.Millisecond)
	rCall, fCall := recReq.Add(time.Millisecond), liveReq.Add(time.Millisecond)
	rec, live := signed.Unix(), signed.Add(gap).Unix()
	tr := NewTracker()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-auth-temp-code-4", Req: signInCase(rec, recReq)}})
	if !tr.Incoming(signInCase(live, liveReq), "", fCall.Add(time.Microsecond)) {
		t.Fatal("the run's login-code request paired with no recorded request of the test")
	}
	earlier := tr.Placed().Earlier
	if len(earlier) != 1 {
		t.Fatalf("placed %d; want the client test's request", len(earlier))
	}
	at := recReq.Add(-100 * time.Millisecond)
	payload := RawOf(&models.Mock{Name: "mock-7", Spec: models.MockSpec{ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond)}}, true)
	served := Earlier{Mock: "mock-7", At: at, Own: true, Payload: payload.ServedAs(1), Seen: []Seen{{Side: Response,
		Leaf: Leaf{Path: "body.session.auth_time", Type: Number, Value: strconv.FormatInt(rec, 10)}, Live: strconv.FormatInt(live, 10)}}}
	d := Decide(authTimeCall(rec, live, rCall, fCall, append(earlier, served)))
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "mock-7" || d[0].From.Client {
		t.Fatalf("authTime %d -> %d, served by mock-7 before the call, the client's request late: %s; want a Value of mock-7", rec, live, oDescribe(d))
	}
}

// TestAClientTestsRequestPairsByOrderMethodAndPath: the n-th request of the
// run with a method and a path (its record ids blanked) pairs with the n-th
// one of the test's recording with them, whatever the test's other requests
// did between; its query is not read. One left over, one of a call the
// recording never made, and one sent while no test is open give nothing.
func TestAClientTestsRequestPairsByOrderMethodAndPath(t *testing.T) {
	at := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	req := func(method models.Method, url, body string) *models.HTTPReq {
		return &models.HTTPReq{Method: method, URL: url, Body: body, Timestamp: at, Header: map[string]string{"Content-Type": "application/json"}}
	}
	cases := []ClientCase{
		{Name: "post-client-v1-apps-1", Req: req("POST", "http://localhost:8083/client/v1/apps", `{"name":"findme-1"}`)},
		{Name: "get-client-v1-apps-1", Req: req("GET", "http://localhost:8083/client/v1/apps?search=findme-1", "")},
		{Name: "post-client-v1-apps-2", Req: req("POST", "http://localhost:8083/client/v1/apps", `{"name":"findme-2"}`)},
		{Name: "delete-client-v1-apps-by-id-1", Req: req("DELETE", "http://localhost:8083/client/v1/apps/68d4148edcd121253694486c", "")},
	}
	cases = append([]ClientCase{{Name: "post-client-v1-apps-0"}}, cases...)
	if i, ok := PairCase(cases, nil, nil, true); ok {
		t.Fatalf("no request paired with %d", i)
	}
	tr := NewTracker()
	tr.Begin()
	tr.SetCases(cases)
	if tr.Incoming(cases[1].Req, "", time.Time{}) {
		t.Fatal("a request whose arrival is not told paired")
	}
	for _, c := range []struct {
		live *models.HTTPReq
		want string
	}{
		{req("GET", "http://localhost:8083/client/v1/apps?search=findme-7", ""), "get-client-v1-apps-1"},
		{req("POST", "http://localhost:8083/client/v1/apps", `{"name":"findme-7"}`), "post-client-v1-apps-1"},
		{req("POST", "http://localhost:8083/client/v1/apps", `{"name":"findme-8"}`), "post-client-v1-apps-2"},
		{req("POST", "http://localhost:8083/client/v1/apps", `{"name":"findme-9"}`), ""},
		{req("PUT", "http://localhost:8083/client/v1/apps", `{}`), ""},
		{req("DELETE", "http://localhost:8083/client/v1/apps/69a0000000000000000000ff", ""), "delete-client-v1-apps-by-id-1"},
	} {
		before := len(tr.Placed().Earlier)
		got := tr.Incoming(c.live, "", at)
		after := tr.Placed().Earlier
		switch {
		case got != (c.want != ""):
			t.Fatalf("%s %s paired %v; want %q", c.live.Method, c.live.URL, got, c.want)
		case c.want == "" && len(after) != before:
			t.Fatalf("%s %s paired with none, and gave a place", c.live.Method, c.live.URL)
		case c.want != "" && (len(after) != before+1 || after[len(after)-1].Mock != "test case "+c.want):
			t.Fatalf("%s %s gave %+v; want test case %s", c.live.Method, c.live.URL, after, c.want)
		}
	}
	tr.Begin()
	if tr.Incoming(cases[1].Req, "", at) || len(tr.Placed().Earlier) != 0 {
		t.Fatal("the next test pairs with the previous test's recorded requests, or keeps its places")
	}
	tr.SetCases(cases)
	tr.Incoming(cases[1].Req, "", at)
	tr.End()
	if tr.Incoming(cases[3].Req, "", at) {
		t.Fatal("a request sent while no test is open paired")
	}
	tr.NewSet()
	if n := len(tr.Placed().Earlier); n != 0 {
		t.Fatalf("a new set keeps %d of the last test's requests as places", n)
	}
	for url, want := range map[string]string{"http://h:1/a/12/b?q=1": "GET /a/{id}/b", "http://h": "GET http://h"} {
		if got := CaseKey("get", url); got != want {
			t.Errorf("CaseKey(get, %s) = %q; want %q", url, got, want)
		}
	}
}

// TestAClientTestsRequestKeployCannotReadIsSaid: a request whose body is
// kept apart from its test case, or that sends a file in a form (recorded
// so, or sent so), is a place keploy could not read, which says why.
func TestAClientTestsRequestKeployCannotReadIsSaid(t *testing.T) {
	rec := &models.HTTPReq{Method: "POST", URL: "http://h/upload", Form: []models.FormData{{Key: "f", FileNames: []string{"a.txt"}, Paths: []string{"/tmp/a"}}}}
	if got := IncomingRequest("post-upload-1", rec, rec); got.Unread == "" || len(got.Parts) != 0 {
		t.Fatalf("a form request sending a file: %+v; want one keploy could not read, with no parts", got)
	}
	kept := &models.HTTPReq{Method: "POST", URL: "http://h/upload", BodyRef: models.BodyRef{Path: "assets/b"}}
	if got := IncomingRequest("post-upload-1", kept, &models.HTTPReq{Method: "POST", URL: "http://h/upload"}); got.Unread == "" {
		t.Fatalf("a body kept apart: %+v; want one keploy could not read", got)
	}
	plain := &models.HTTPReq{Method: "POST", URL: "http://h/upload"}
	for name, c := range map[string][2]*models.HTTPReq{
		"a file sent in record's full round alone": {plain, rec}, "a body kept apart in record's full round alone": {plain, kept},
		"no recorded request": {nil, plain}, "no request of the run": {plain, nil},
		// The ingress gives a form as its raw body: the recording's form says
		// what it is.
		"a form recorded, sent as the ingress reads it": {rec, {Method: "POST", URL: "http://h/upload", Body: "--b\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\na\r\n--b--\r\n"}},
	} {
		if got := IncomingRequest("post-upload-1", c[0], c[1]); got.Unread == "" || len(got.Parts) != 0 {
			t.Errorf("%s: %+v; want one keploy could not read, with no parts", name, got)
		}
	}
	// Its parts: the URL, each header either run sent once, the body, and
	// a body kept as its bytes' base64 where either run sent one.
	got := IncomingRequest("post-apps-1",
		&models.HTTPReq{Method: "POST", URL: "http://h/a?x=1", Header: map[string]string{"A": "1", "B": "2"}, Body: "r"},
		&models.HTTPReq{Method: "POST", URL: "http://h/a?x=2", Header: map[string]string{"B": "3", "C": "4"}, Body: "l", Binary: "Ymlu"})
	want := []models.TestRequestPart{{Name: "url", Recorded: "http://h/a?x=1", Sent: "http://h/a?x=2"}, {Name: "header.A", Recorded: "1"}, {Name: "header.B", Recorded: "2", Sent: "3"},
		{Name: "header.C", Sent: "4"}, {Name: "body", Recorded: "r", Sent: "l"}, {Name: "binary", Sent: "Ymlu"}}
	if got.Unread != "" || len(got.Parts) != len(want) {
		t.Fatalf("parts %+v; want %+v", got, want)
	}
	for i := range want {
		if got.Parts[i] != want[i] {
			t.Fatalf("part %d %+v; want %+v", i, got.Parts[i], want[i])
		}
	}
}

// TestAClientTestIsAskedForItsRequestsWhileItsRecordingSentOneNotYetPaired:
// the ingress reads a request's body before the application is given it only
// while a test is open whose recording sent a request no request of the run
// paired with yet; a test with none, a test whose requests all paired, and
// no test open ask for none.
func TestAClientTestIsAskedForItsRequestsWhileItsRecordingSentOneNotYetPaired(t *testing.T) {
	at := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	post := &models.HTTPReq{Method: "POST", URL: "http://api/apps", Body: `{"name":"app-1"}`, Timestamp: at}
	var nilTracker *Tracker
	tr := NewTracker()
	switch {
	case nilTracker.WantsIncoming():
		t.Fatal("no tracker asks for requests")
	case tr.WantsIncoming():
		t.Fatal("a tracker with no test open asks for requests")
	}
	tr.SetCases([]ClientCase{{Name: "post-apps-1", Req: post}})
	if tr.WantsIncoming() {
		t.Fatal("cases given while no test is open ask for requests")
	}
	tr.Begin()
	if tr.WantsIncoming() {
		t.Fatal("a test with no recorded request asks for requests")
	}
	tr.SetCases([]ClientCase{{Name: "post-apps-1", Req: post}})
	if !tr.WantsIncoming() {
		t.Fatal("a test whose recorded request is not paired yet asks for none")
	}
	if !tr.Incoming(post, "", at) || tr.WantsIncoming() {
		t.Fatal("a test whose requests all paired still asks for requests")
	}
	tr.SetCases([]ClientCase{{Name: "post-apps-1", Req: post}})
	tr.End()
	if tr.WantsIncoming() {
		t.Fatal("an ended test asks for requests")
	}
}

// TestAClientTestsRequestKeployCouldNotReadRefusesWhatChangedAfterIt: a
// request whose body the ingress did not read before the application was
// given it pairs as any request does, but its place is one keploy could not
// read, saying why: every value that changed in a call after it is refused,
// never bound to a part of it nor learned as noise.
func TestAClientTestsRequestKeployCouldNotReadRefusesWhatChangedAfterIt(t *testing.T) {
	at := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	rec := &models.HTTPReq{Method: "POST", URL: "http://api/upload", Body: "a", Timestamp: at.Add(-time.Hour)}
	tr := NewTracker()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-upload-1", Req: rec}})
	const why = "its body declares no length"
	if !tr.Incoming(&models.HTTPReq{Method: "POST", URL: "http://api/upload"}, why, at) {
		t.Fatal("an unread request did not pair")
	}
	got := tr.Placed().Earlier
	if len(got) != 1 || got[0].Unread != why || len(got[0].Seen) != 0 || !got[0].incoming ||
		!got[0].arrivedRec.Equal(rec.Timestamp) || !got[0].arrivedLive.Equal(at) || got[0].Mock != "test case post-upload-1" {
		t.Fatalf("placed %+v", got)
	}
	if r := requestUnread(got); !strings.Contains(r, why) {
		t.Fatalf("what changed after it is refused with %q, want it to say %q", r, why)
	}
}

// appNameCase is the request a client test sends to create an app it names
// "[E2E] app-crud-<nanos>", nanos read from its own clock (api-server's e2e
// client: time.Now().UnixNano()), sent at at.
func appNameCase(nanos int64, at time.Time) *models.HTTPReq {
	return &models.HTTPReq{Method: "POST", URL: "http://localhost:8083/client/v1/apps", Timestamp: at,
		Header: map[string]string{"Content-Type": "application/json", "Host": "localhost:8083"},
		Body:   `{"endpoint":"https://example.com","name":"[E2E] app-crud-` + strconv.FormatInt(nanos, 10) + `"}`}
}

// clientPlaced is the earlier places of a client test's call, the test's
// recording holding the one request rec sent at rAt, which pairs with live,
// sent at fAt in record's full round.
func clientPlaced(t *testing.T, name string, rec, live *models.HTTPReq, fAt time.Time) []Earlier {
	t.Helper()
	tr := NewTracker()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: name, Req: rec}})
	if !tr.Incoming(live, "", fAt) {
		t.Fatalf("the run's request paired with no recorded request of the test; want %s", name)
	}
	return tr.Placed().Earlier
}

// TestAClientTestsUnixNanoNameIsBoundAtItsRequest: a client test names the
// app it creates by its own clock (UnixNano) and sends the name in its
// request; the application writes it whole (the app_name_reservations
// insert). The name is a Value bound at that request's body.name, a client
// test's request: never a read of the call's clock, nor a value the
// application made. A value the call took from a recording keploy served
// stays that recording's, whatever client requests came before it.
func TestAClientTestsUnixNanoNameIsBoundAtItsRequest(t *testing.T) {
	rNanos := int64(1794207702156240454)
	rReq := time.Unix(0, rNanos).Add(131 * time.Microsecond)
	gap := 69*time.Second + 3*time.Millisecond
	fNanos, fReq := rNanos+gap.Nanoseconds(), rReq.Add(gap)
	rCall, fCall := rReq.Add(2*time.Millisecond), fReq.Add(2*time.Millisecond)
	name := func(n int64) string { return "[E2E] app-crud-" + strconv.FormatInt(n, 10) }
	const p = "body.docs.msgs.0.name"
	in := iCall(p, String, name(rNanos), name(fNanos), rCall, fCall, nil, clientPlaced(t, "post-client-v1-apps-1", appNameCase(rNanos, rReq), appNameCase(fNanos, fReq), fReq), nil)
	in.Drifts = oClientDrifts()
	d := Decide(in)
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case post-client-v1-apps-1" || d[0].From.Path != "body.name" || !d[0].From.Client || d[0].Clock != nil {
		t.Fatalf("the app name %q -> %q the client sent: %s (client test's request: %v); want a Value of test case post-client-v1-apps-1's body.name, a client test's, no clock", name(rNanos), name(fNanos), oDescribe(d), len(d) == 1 && d[0].From.Client)
	}

	// The body read whole holds it only through its JSON's name: one slot.
	// Two leaves of the body, or two requests, that hold it are two slots:
	// where each holds the one name whole in both runs, the client sent it
	// again, and it is bound at the first (oneSource); where they hold it in
	// two different texts, neither the name whole, two separate places the
	// application could have read it from.
	twoSlots := func(rec, live []*models.HTTPReq) []Decision {
		tr := NewTracker()
		tr.Begin()
		cases := make([]ClientCase, len(rec))
		for i, r := range rec {
			cases[i] = ClientCase{Name: "case-" + strconv.Itoa(i), Req: r}
		}
		tr.SetCases(cases)
		for _, l := range live {
			if !tr.Incoming(l, "", fReq) {
				t.Fatalf("the run's %s %s paired with none of the test's recorded requests", l.Method, l.URL)
			}
		}
		in := iCall(p, String, name(rNanos), name(fNanos), rCall, fCall, nil, tr.Placed().Earlier, nil)
		in.Drifts = oClientDrifts()
		return Decide(in)
	}
	withSlug := func(n int64, at time.Time) *models.HTTPReq {
		r := appNameCase(n, at)
		r.Body = `{"name":"` + name(n) + `","slug":"` + name(n) + `"}`
		return r
	}
	// Two leaves, one's name the start of the other's: two slots still.
	withNames := func(n int64, at time.Time) *models.HTTPReq {
		r := appNameCase(n, at)
		r.Body = `{"name":"` + name(n) + `","names":"` + name(n) + `"}`
		return r
	}
	plain := func(n int64, at time.Time) *models.HTTPReq {
		return &models.HTTPReq{Method: "PUT", URL: "http://localhost:8083/client/v1/apps/917ded3b-8816-4ebe-84f9-16d652f87600/title", Timestamp: at,
			Header: map[string]string{"Content-Type": "text/plain"}, Body: name(n)}
	}
	for what, tc := range map[string]struct {
		ds        []Decision
		mock, at  string
		sentAgain string
	}{
		"two leaves of the body": {twoSlots([]*models.HTTPReq{withSlug(rNanos, rReq)}, []*models.HTTPReq{withSlug(fNanos, fReq)}),
			"test case case-0", "body.name", "test case case-0 body.slug"},
		"two leaves, one name the other's start": {twoSlots([]*models.HTTPReq{withNames(rNanos, rReq)}, []*models.HTTPReq{withNames(fNanos, fReq)}),
			"test case case-0", "body.name", "test case case-0 body.names"},
		"a plain body and another request's JSON leaf": {twoSlots([]*models.HTTPReq{plain(rNanos, rReq), appNameCase(rNanos, rReq.Add(time.Millisecond))}, []*models.HTTPReq{plain(fNanos, fReq), appNameCase(fNanos, fReq)}),
			"test case case-0", "body", "test case case-1 body.name"},
	} {
		ds := tc.ds
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != tc.mock || ds[0].From.Path != tc.at || !strings.Contains(ds[0].Line, "; sent again: "+tc.sentAgain+", first sent at "+tc.mock+" "+tc.at) {
			t.Errorf("the app name sent again at %s: %s; want a Value of %s's %s, sent again at %s", what, oDescribe(ds), tc.mock, tc.at, tc.sentAgain)
		}
	}
	// The name and a slug the client made of it: two different texts.
	withShortSlug := func(n int64, at time.Time) *models.HTTPReq {
		r := appNameCase(n, at)
		r.Body = `{"name":"` + name(n) + `","slug":"app-crud-` + strconv.FormatInt(n, 10) + `"}`
		return r
	}
	tr := NewTracker()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "case-0", Req: withShortSlug(rNanos, rReq)}})
	tr.Incoming(withShortSlug(fNanos, fReq), "", fReq)
	slugIn := iCall(p, String, "copy of "+name(rNanos), "copy of "+name(fNanos), rCall, fCall, nil, tr.Placed().Earlier, nil)
	slugIn.Drifts = oClientDrifts()
	if ds := Decide(slugIn); len(ds) != 1 || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalTwoSources {
		t.Errorf("the app name held at two leaves in two different texts, neither the field's: %s; want refused, two sources", oDescribe(ds))
	}

	// An id the call took from a recording's answer, beside a client
	// request the test sent before it.
	before := oAt.Add(-3 * time.Second)
	placed := clientPlaced(t, "post-client-v1-apps-1", appNameCase(rNanos, before), appNameCase(fNanos, before), before)
	served := oServed("mock-20", false, false, Response, oText("body.id", "17"), "18", time.Millisecond)
	w := oWord(t, Decide(oInput("body.key", "uploads/17/a.png", "uploads/18/a.png", append(placed, served...), nil)), "17", "18")
	if w.Outcome != OutcomeValue || w.From.Mock != "mock-20" || w.From.Client {
		t.Fatalf("uploads/17 beside mock-20's id 17 to 18, after a client request: %s (client test's request: %v); want a Value from mock-20, no client test's", oDescribe([]Decision{w}), w.From.Client)
	}
}

// TestAClientTestsUnixNanoNameBesideAServedDateHeaderIsBoundAtItsRequest:
// a client test names its app by its own clock (UnixNano), and in both
// runs the name's nanoseconds fall inside the hour of a Date header whole
// at the hour that an answer keploy served before the call carries,
// unchanged (an OpenBao lookup's). The header holds the moment only as its
// hour, none of the digits below it where the change lies: no pick, and
// the name is bound at the test case's body.name, whether the header was a
// read keploy stamped or not, served as recorded or not, and where the
// header was recorded at another hour. A header that holds round F's
// nanoseconds whole is still a pick, and so is one that holds round F's
// moment at its own unit only in a form of its text (percent-encoded, a
// base64 page cursor).
func TestAClientTestsUnixNanoNameBesideAServedDateHeaderIsBoundAtItsRequest(t *testing.T) {
	sec := time.Date(2026, 11, 18, 21, 0, 0, 0, time.UTC)
	rNanos := sec.Add(541*time.Millisecond + 123456*time.Nanosecond).UnixNano()
	fNanos := sec.Add(612*time.Millisecond + 987654*time.Nanosecond).UnixNano()
	rReq, fReq := time.Unix(0, rNanos).Add(131*time.Microsecond), time.Unix(0, fNanos).Add(131*time.Microsecond)
	rCall, fCall := rReq.Add(9*time.Millisecond), fReq.Add(9*time.Millisecond)
	name := func(n int64) string { return "[E2E] app-crud-" + strconv.FormatInt(n, 10) }
	const p, date = "body.cmd.query.app.name", "Wed, 18 Nov 2026 21:00:00 GMT"
	decide := func(stamp, asRecorded bool, more ...Seen) Decision {
		t.Helper()
		earlier := clientPlaced(t, "post-client-v1-apps-1", appNameCase(rNanos, rReq), appNameCase(fNanos, fReq), fReq)
		served := &models.Mock{Name: "mock-13270", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: rCall.Add(-4 * time.Millisecond), ResTimestampMock: rCall.Add(-3 * time.Millisecond)}}
		seen := append([]Seen{{Side: Response, Leaf: Leaf{Path: "header.date", Noise: "header.date", Type: String, Value: date}, Live: date, Stamp: stamp}}, more...)
		earlier = append(earlier, Earlier{Mock: "mock-13270", At: rCall.Add(-3 * time.Millisecond), Payload: RawOf(served, true), AsRecorded: asRecorded, Own: true, Seen: seen})
		in := iCall(p, String, name(rNanos), name(fNanos), rCall, fCall, nil, earlier, nil)
		in.Drifts = oClientDrifts()
		d := Decide(in)
		if len(d) != 1 {
			t.Fatalf("stamp=%v asRecorded=%v: %s; want one decision", stamp, asRecorded, oDescribe(d))
		}
		return d[0]
	}
	for _, stamp := range []bool{true, false} {
		for _, asRecorded := range []bool{true, false} {
			d := decide(stamp, asRecorded)
			if d.Outcome != OutcomeValue || d.From.Mock != "test case post-client-v1-apps-1" || d.From.Path != "body.name" || !d.From.Client || d.Clock != nil {
				t.Errorf("stamp=%v asRecorded=%v: the app name %q -> %q beside mock-13270's Date %q: %s; want a Value of test case post-client-v1-apps-1's body.name, a client test's, no clock",
					stamp, asRecorded, name(rNanos), name(fNanos), date, oDescribe([]Decision{d}))
			}
		}
	}
	// The same answer carries round F's nanoseconds whole in another header
	// (the moment at its own unit): round F's application could take the
	// name's number from it, a pick.
	whole := Seen{Side: Response, Leaf: Leaf{Path: "header.x-start", Noise: "header.x-start", Type: String, Value: "0"}, Live: strconv.FormatInt(fNanos, 10)}
	oRefused(t, "the app name beside mock-13270's header holding round F's nanoseconds whole", decide(false, false, whole), RefusalPick, "mock-13270")
	// The same moment at its own unit, held only in a form of the text: a
	// link whose query holds it percent-encoded, a page cursor holding it in
	// base64. Neither text holds the name's number, and neither, as
	// written, holds an instant at the moment's unit: opened, each does, a
	// pick.
	fRFC := time.Unix(0, fNanos).UTC().Format(time.RFC3339Nano)
	pct := Seen{Side: Response, Leaf: Leaf{Path: "header.link", Noise: "header.link", Type: String, Value: "0"},
		Live: "</v1/apps?since=" + strings.ReplaceAll(fRFC, ":", "%3A") + `>; rel="next"`}
	oRefused(t, "the app name beside mock-13270's link holding round F's moment percent-encoded", decide(false, false, pct), RefusalPick, "mock-13270")
	cursor := Seen{Side: Response, Leaf: Leaf{Path: "header.x-next-page", Noise: "header.x-next-page", Type: String, Value: "0"},
		Live: base64.StdEncoding.EncodeToString([]byte(`{"since":"` + fRFC + `"}`))}
	oRefused(t, "the app name beside mock-13270's page cursor holding round F's moment in base64", decide(false, false, cursor), RefusalPick, "mock-13270")
	// A header recorded at another hour holds round F's moment, as its hour,
	// in round F alone: still none of its digits below the hour, no pick.
	otherHour := Seen{Side: Response, Leaf: Leaf{Path: "header.last-modified", Noise: "header.last-modified", Type: String, Value: "Wed, 18 Nov 2026 19:00:00 GMT"}, Live: date}
	d := decide(false, false, otherHour)
	if d.Outcome != OutcomeValue || d.From.Mock != "test case post-client-v1-apps-1" || d.From.Path != "body.name" {
		t.Errorf("the app name beside a header recorded at another hour that holds round F's hour: %s; want a Value of test case post-client-v1-apps-1's body.name", oDescribe([]Decision{d}))
	}
}

// TestClassifyNamesAClientTestsRequestAndTheVariableItBinds: the learn
// step's classify (ClassifyArrived) reads the app name a client test sent as
// a variable of the request that sent it, a client test's (Place.Client),
// bound at the place a replay reads in the paired request (Place.Var,
// body.name of a JSON body). A body that declares no media type is read by
// its bytes: its leaf is the name's place still, and binds no variable.
func TestClassifyNamesAClientTestsRequestAndTheVariableItBinds(t *testing.T) {
	rNanos := int64(1794207702156240454)
	rReq := time.Unix(0, rNanos).Add(131 * time.Microsecond)
	gap := 69*time.Second + 3*time.Millisecond
	fNanos, fReq := rNanos+gap.Nanoseconds(), rReq.Add(gap)
	rCall, fCall := rReq.Add(2*time.Millisecond), fReq.Add(2*time.Millisecond)
	name := func(n int64) string { return "[E2E] app-crud-" + strconv.FormatInt(n, 10) }
	const p = "body.docs.msgs.0.name"
	sh := func(v string) Shape {
		return Shape{Leaves: map[string]Leaf{p: {Path: p, Noise: p, Type: String, Value: v}}}
	}
	undeclared := func(n int64, at time.Time) *models.HTTPReq {
		r := appNameCase(n, at)
		delete(r.Header, "Content-Type")
		return r
	}
	for _, c := range []struct {
		what    string
		req     func(int64, time.Time) *models.HTTPReq
		wantVar string
	}{
		{"a JSON body", appNameCase, "body.name"},
		{"a body that declares no media type", undeclared, ""},
	} {
		earlier := clientPlaced(t, "post-client-v1-apps-1", c.req(rNanos, rReq), c.req(fNanos, fReq), fReq)
		ln := ClassifyArrived(oClientDrifts(), []string{p}, sh(name(fNanos)), sh(name(rNanos)), rCall, fCall, earlier, nil, nil, nil, nil)[0]
		if ln.Kind != KindVariable || ln.From.Mock != "test case post-client-v1-apps-1" || ln.From.Path != "body.name" || !ln.From.Client || ln.From.Var != c.wantVar {
			t.Errorf("the app name sent in %s: %s (%s) from %s %s, a client test's request: %v, variable place %q; want a variable of test case post-client-v1-apps-1's body.name, a client test's, variable place %q",
				c.what, ln.Kind, ln.Why, ln.From.Mock, ln.From.Path, ln.From.Client, ln.From.Var, c.wantVar)
		}
	}
}

// TestARequestKeployTestSentIsNoClientTestsRequest: the auth_time a keploy
// test case's request carries in its token binds there as it does in a
// client test's, but the place is a request keploy test sent, no client
// test's (Place.Client), which the adapter refuses as one it cannot follow.
func TestARequestKeployTestSentIsNoClientTestsRequest(t *testing.T) {
	at := time.Date(2026, 11, 9, 7, 1, 42, 498_000_000, time.UTC)
	rec, live := at.Unix(), at.Add(69*time.Second).Unix()
	req := &models.TestRequest{Test: "post-auth-temp-code-4", Parts: []models.TestRequestPart{
		jsonType,
		{Name: "header.Cookie", Recorded: "jwt_token_staging=" + signInJWT(rec), Sent: "jwt_token_staging=" + signInJWT(live)},
		{Name: "body", Recorded: `{"code":"E2EHANDOFF1"}`, Sent: `{"code":"E2EHANDOFF1"}`},
	}}
	d := Decide(authTimeCall(rec, live, at, at.Add(69*time.Second), []Earlier{GivenRequest(req)}))
	if len(d) != 1 || d[0].Outcome != OutcomeValue || d[0].From.Mock != "test case post-auth-temp-code-4" || !d[0].From.Given || d[0].From.Client {
		t.Fatalf("authTime %d -> %d in the request keploy test sent: %s (given %v, client test's %v); want a Value of that request, given, no client test's", rec, live, oDescribe(d), len(d) == 1 && d[0].From.Given, len(d) == 1 && d[0].From.Client)
	}
}

// A place GivenPlaceCase names a test case of is a test case's request
// (givenPlace): a recording's is not, nor one with no test case's name
// after "test case ", nor the request of a test case keploy cannot name
// (givenPlace("")).
func TestGivenPlaceCaseNamesOnlyATestCase(t *testing.T) {
	for place, want := range map[string]string{"test case post-client-v1-apps-1": "post-client-v1-apps-1", "test case ": "", givenPlace(""): "", "mock-20": "", "test-2": ""} {
		if got, ok := GivenPlaceCase(place); ok != (want != "") || ok && got != want {
			t.Errorf("GivenPlaceCase(%q) = %q, %v; want %q, %v", place, got, ok, want, want != "")
		}
	}
}

// TestAClientRequestStillComingIsUnreadUntilItsBodyEnds: a request whose
// body is still coming pairs as it arrives, as one keploy could not read,
// so what changed in a call before its body ended is refused; once done
// gives it whole it is a place as any request is, and a done after the next
// test began, or a second done, changes nothing.
func TestAClientRequestStillComingIsUnreadUntilItsBodyEnds(t *testing.T) {
	at := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	rec := &models.HTTPReq{Method: "POST", URL: "http://api/apps", Header: map[string]string{"Content-Type": "application/json"}, Body: `{"name":"app-1"}`, Timestamp: at.Add(-time.Hour)}
	live := &models.HTTPReq{Method: "POST", URL: "http://api/apps", Header: map[string]string{"Content-Type": "application/json"}}
	tr := NewTracker()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-apps-1", Req: rec}})
	if done := tr.IncomingComing(&models.HTTPReq{Method: "GET", URL: "http://api/other"}, at, nil); done != nil {
		t.Fatal("a request that pairs with none is taken as coming")
	}
	done := tr.IncomingComing(live, at, nil)
	if done == nil || tr.WantsIncoming() {
		t.Fatal("a coming request did not pair")
	}
	got := tr.Placed().Earlier
	if len(got) != 1 || got[0].Unread != ComingUnread || !got[0].incoming || !got[0].arrivedRec.Equal(rec.Timestamp) || !got[0].arrivedLive.Equal(at) {
		t.Fatalf("placed while coming %+v", got)
	}
	if r := requestUnread(got); !strings.Contains(r, ComingUnread) {
		t.Fatalf("what changed while its body came is refused with %q", r)
	}
	whole := *live
	whole.Body = `{"name":"app-2"}`
	done(&whole, "", nil)
	got = tr.Placed().Earlier
	if len(got) != 1 || got[0].Unread != "" || got[0].Mock != "test case post-apps-1" || !got[0].arrivedLive.Equal(at) || !holdsSeen(got[0], "body.name", "app-1", "app-2") {
		t.Fatalf("placed once whole %+v", got)
	}
	if r := requestUnread(got); r != "" {
		t.Fatalf("once whole, what changed is refused with %q", r)
	}
	done(live, "its body did not come whole", nil)
	if got := tr.Placed().Earlier; got[0].Unread != "" {
		t.Fatalf("a second done changed the place: %+v", got)
	}

	// Its body ends once the next test began: that test's places stay,
	// though its first place stands where the coming request's stood.
	done = tr.IncomingComing(live, at, nil)
	if done != nil {
		t.Fatal("a request with no recorded request left paired")
	}
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-apps-1", Req: rec}})
	done = tr.IncomingComing(live, at, nil)
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-apps-2", Req: rec}})
	if !tr.Incoming(&whole, "", at) {
		t.Fatal("the next test's request did not pair")
	}
	done(live, "its body did not come whole", nil)
	if got := tr.Placed().Earlier; len(got) != 1 || got[0].Unread != "" || got[0].Mock != "test case post-apps-2" {
		t.Fatalf("a done after the next test began changed its places: %+v", got)
	}
	// Or once a new set began.
	tr.NewSet()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-apps-3", Req: rec}, {Name: "post-apps-4", Req: rec}})
	done = tr.IncomingComing(live, at, nil)
	tr.NewSet()
	tr.Begin()
	tr.SetCases([]ClientCase{{Name: "post-apps-5", Req: rec}})
	tr.Incoming(&whole, "", at)
	done(live, "its body did not come whole", nil)
	if got := tr.Placed().Earlier; len(got) != 1 || got[0].Unread != "" || got[0].Mock != "test case post-apps-5" {
		t.Fatalf("a done after a new set began changed its places: %+v", got)
	}
}

// holdsSeen reports whether e holds the leaf path, recorded rec and sent live.
func holdsSeen(e Earlier, path, rec, live string) bool {
	for _, s := range e.Seen {
		if s.Leaf.Path == path && s.Leaf.Value == rec && s.Live == live {
			return true
		}
	}
	return false
}

// TestAClientRequestsFormTextPartsArePlacesOfItsCalls: a client test's
// multipart form is read part by part, as a keploy test case's is: the n-th
// part of a name at form.<name>, then form.<name>#<n+1>, a part one side
// alone sent "" on the other. A part that sends a file, or a value kept
// apart, keploy does not read: the request says why.
func TestAClientRequestsFormTextPartsArePlacesOfItsCalls(t *testing.T) {
	rec := &models.HTTPReq{Method: "POST", URL: "http://api/apps", Form: []models.FormData{{Key: "name", Values: []string{"app-1"}}, {Key: "name", Values: []string{"x"}}}}
	live := &models.HTTPReq{Method: "POST", URL: "http://api/apps", Form: []models.FormData{{Key: "name", Values: []string{"app-2"}}, {Key: "suite", Values: []string{"s-2"}}}}
	req := IncomingRequest("post-apps-1", rec, live)
	want := map[string][2]string{"form.name": {"app-1", "app-2"}, "form.name#2": {"x", ""}, "form.suite": {"", "s-2"}}
	n := 0
	for _, p := range req.Parts {
		if w, ok := want[p.Name]; ok {
			n++
			if p.Recorded != w[0] || p.Sent != w[1] {
				t.Fatalf("part %s recorded %q sent %q, want %q %q", p.Name, p.Recorded, p.Sent, w[0], w[1])
			}
		}
	}
	if req.Unread != "" || n != len(want) {
		t.Fatalf("parts %+v (unread %q), want %v", req.Parts, req.Unread, want)
	}
	if e := GivenRequest(req); e.Unread != "" || !holdsSeen(e, "form.name", "app-1", "app-2") || requestUnread([]Earlier{e}) != "" {
		t.Fatalf("placed %+v", e)
	}
	for _, f := range []models.FormData{{Key: "f", FileNames: []string{"a.txt"}}, {Key: "v", Paths: []string{"/tmp/v"}}, {Key: "c", FileContents: [][]byte{[]byte("x")}}} {
		live := &models.HTTPReq{Method: "POST", URL: "http://api/apps", Form: []models.FormData{f}}
		if req := IncomingRequest("post-apps-1", rec, live); !strings.Contains(req.Unread, "form part "+f.Key+" sends a file or a value kept apart") || len(req.Parts) != 0 {
			t.Fatalf("a form part %+v gave %+v", f, req)
		}
	}
}

// TestRequestsOfOneCallPairByTheirWordsThenByOrder: where a test sent a
// call more than once, a request of the run pairs with the recorded one
// that holds the most of its words, so two workers' requests that
// reach the application in the other order than in the recording each pair
// with their own; requests keploy cannot tell apart pair by order.
func TestRequestsOfOneCallPairByTheirWordsThenByOrder(t *testing.T) {
	req := func(url, body string, form ...string) *models.HTTPReq {
		r := &models.HTTPReq{Method: "POST", URL: url, Body: body, Header: map[string]string{"Content-Type": "application/json", "X-Trace": "beta"}}
		if len(form) > 0 {
			r.Form = []models.FormData{{Key: "kind", Values: form}}
		}
		return r
	}
	hdr := func(r *models.HTTPReq, trace string) *models.HTTPReq {
		r.Header["X-Trace"] = trace
		return r
	}
	far := strings.Repeat("x ", pairWordsBytes/2)
	for _, c := range []struct {
		name string
		recs []*models.HTTPReq
		used []bool
		live *models.HTTPReq
		body bool
		want int
	}{
		{name: "a fixed word of the body tells the second from the first, arriving first",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"alpha","name":"n-111"}`), req("http://api/apps", `{"kind":"beta","name":"n-222"}`)},
			live: req("http://api/apps", `{"kind":"beta","name":"n-999"}`), body: true, want: 1},
		{name: "and the first, arriving second",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"alpha","name":"n-111"}`), req("http://api/apps", `{"kind":"beta","name":"n-222"}`)},
			live: req("http://api/apps", `{"kind":"alpha","name":"n-999"}`), body: true, want: 0},
		{name: "only the values the run made differ: by order",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"alpha","name":"n-111"}`), req("http://api/apps", `{"kind":"alpha","name":"n-222"}`)},
			live: req("http://api/apps", `{"kind":"alpha","name":"n-999"}`), body: true, want: 0},
		{name: "a word of the query tells",
			recs: []*models.HTTPReq{req("http://api/apps?page=1", ""), req("http://api/apps?page=2", "")},
			live: req("http://api/apps?page=2", ""), body: true, want: 1},
		{name: "a piece of an instant the run made tells nothing: by order",
			recs: []*models.HTTPReq{req("http://api/apps?since=2026-11-09T10:00:01Z", `{"at":"10:00:01","id":"0c1d-fade"}`), req("http://api/apps?since=2026-11-09T10:00:03Z", `{"at":"10:00:03","id":"77aa-beef"}`)},
			live: req("http://api/apps?since=2026-11-10T04:30:03Z", `{"at":"04:30:03","id":"1234-beef"}`), body: true, want: 0},
		{name: "a record's id in the path tells",
			recs: []*models.HTTPReq{req("http://api/apps/12", ""), req("http://api/apps/13", "")},
			live: req("http://api/apps/13", ""), body: true, want: 1},
		{name: "a body keploy has not read tells nothing: by order",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"alpha"}`), req("http://api/apps", `{"kind":"beta"}`)},
			live: req("http://api/apps", `{"kind":"beta"}`), body: false, want: 0},
		{name: "its URL still tells",
			recs: []*models.HTTPReq{req("http://api/apps?page=1", `{"kind":"beta"}`), req("http://api/apps?page=2", `{"kind":"alpha"}`), req("http://api/apps?page=3", `{"kind":"beta"}`)},
			live: req("http://api/apps?page=2", `{"kind":"beta"}`), body: false, want: 1},
		{name: "a value of a form part tells",
			recs: []*models.HTTPReq{req("http://api/apps", "", "alpha"), req("http://api/apps", "", "beta")},
			live: req("http://api/apps", "", "beta"), body: true, want: 1},
		{name: "a form keploy has not read tells nothing",
			recs: []*models.HTTPReq{req("http://api/apps", "", "alpha"), req("http://api/apps", "", "beta")},
			live: req("http://api/apps", "", "beta"), body: false, want: 0},
		{name: "a header's word tells nothing",
			recs: []*models.HTTPReq{hdr(req("http://api/apps", ""), "alpha"), hdr(req("http://api/apps", ""), "gamma")},
			live: hdr(req("http://api/apps", ""), "gamma"), body: true, want: 0},
		{name: "the most words win over the first that holds one",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"alpha","size":"big"}`), req("http://api/apps", `{"kind":"beta","size":"big"}`), req("http://api/apps", `{"kind":"beta","size":"small"}`)},
			live: req("http://api/apps", `{"kind":"beta","size":"small"}`), body: true, want: 2},
		{name: "a word counts once however often its recording holds it",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"alpha alpha alpha","size":"big"}`), req("http://api/apps", `{"kind":"beta","size":"small"}`), req("http://api/apps", `{"kind":"gamma","size":"big"}`)},
			live: req("http://api/apps", `{"kind":"alpha beta","size":"small"}`), body: true, want: 1},
		{name: "a paired request is not among those left",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"beta","size":"small"}`), req("http://api/apps", `{"kind":"alpha","size":"big"}`), req("http://api/apps", `{"kind":"gamma","size":"big"}`)},
			used: []bool{true, false, false},
			live: req("http://api/apps", `{"kind":"beta","size":"small"}`), body: true, want: 1},
		{name: "one left pairs whatever it holds",
			recs: []*models.HTTPReq{req("http://api/apps", `{"kind":"beta"}`), req("http://api/apps", `{"kind":"alpha"}`)},
			used: []bool{true, false},
			live: req("http://api/apps", `{"kind":"beta"}`), body: true, want: 1},
		{name: "a word within the first 64 KiB of a body tells",
			recs: []*models.HTTPReq{req("http://api/apps", far[:len(far)-6]+" alpha"), req("http://api/apps", far[:len(far)-6]+"  beta")},
			live: req("http://api/apps", far[:len(far)-6]+"  beta"), body: true, want: 1},
		{name: "one past them does not: by order",
			recs: []*models.HTTPReq{req("http://api/apps", far+"alpha"), req("http://api/apps", far+"beta")},
			live: req("http://api/apps", far+"beta"), body: true, want: 0},
		{name: "none left of the call",
			recs: []*models.HTTPReq{req("http://api/apps", ""), req("http://api/apps", "")},
			used: []bool{true, true},
			live: req("http://api/apps", ""), body: true, want: -1},
	} {
		var cases []ClientCase
		for i, r := range c.recs {
			cases = append(cases, ClientCase{Name: strconv.Itoa(i), Req: r})
		}
		if got, ok := PairCase(cases, c.used, c.live, c.body); got != c.want || ok != (c.want >= 0) {
			t.Errorf("%s: paired with %d (%v); want %d", c.name, got, ok, c.want)
		}
	}
}

// TestAPairingWordIsAWholeValue: a word requests pair by ends at a space, a
// control byte and each mark that parts values, and at nothing else, so a
// value a run made stays one word.
func TestAPairingWordIsAWholeValue(t *testing.T) {
	var got []string
	pairWords(&models.HTTPReq{URL: "u:1", Body: "a\tb\nc\"d'e`f,g;h&i=j?k/l{m}n[o]p(q)r<s>t\x00v 2026-11-09T10:00:01.5Z n_1+x%20y@z:w|!~*#$^"}, true, func(w string) { got = append(got, w) })
	if want := "u:1 a b c d e f g h i j k l m n o p q r s t v 2026-11-09T10:00:01.5Z n_1+x%20y@z:w|!~*#$^"; strings.Join(got, "\n") != strings.ReplaceAll(want, " ", "\n") {
		t.Fatalf("words %q; want those of %q", got, want)
	}
}

// TestTwoWorkersRequestsArrivingSwappedAreEachPlacedAtTheirOwn: the learn
// step is given each of two requests of one call, sent by two workers of
// the test in the other order than in its recording, as a place of the
// recorded request that holds its fixed word; a body still coming pairs by
// order, as the replay's bind does.
func TestTwoWorkersRequestsArrivingSwappedAreEachPlacedAtTheirOwn(t *testing.T) {
	at := time.Date(2026, 11, 9, 7, 1, 42, 0, time.UTC)
	req := func(body string) *models.HTTPReq {
		return &models.HTTPReq{Method: "POST", URL: "http://api/apps", Body: body, Timestamp: at}
	}
	cases := []ClientCase{{Name: "post-apps-1", Req: req(`{"kind":"alpha","name":"n-111"}`)}, {Name: "post-apps-2", Req: req(`{"kind":"beta","name":"n-222"}`)}}
	tr := NewTracker()
	tr.Begin()
	tr.SetCases(cases)
	if !tr.Incoming(req(`{"kind":"beta","name":"n-888"}`), "", at) || !tr.Incoming(req(`{"kind":"alpha","name":"n-999"}`), "", at.Add(time.Millisecond)) {
		t.Fatal("a request of the run paired with none")
	}
	placed := tr.Placed().Earlier
	if len(placed) != 2 || placed[0].Mock != "test case post-apps-2" || placed[1].Mock != "test case post-apps-1" {
		t.Fatalf("placed %+v; want the first at post-apps-2 and the second at post-apps-1", placed)
	}
	tr.Begin()
	tr.SetCases(cases)
	if tr.IncomingComing(req(""), at, nil) == nil {
		t.Fatal("a request whose body is coming paired with none")
	}
	if placed := tr.Placed().Earlier; len(placed) != 1 || placed[0].Mock != "test case post-apps-1" {
		t.Fatalf("a request whose body is coming placed %+v; want post-apps-1, the first in order", placed)
	}
	tr.Begin()
	tr.SetCases(cases)
	if !tr.Incoming(req(`{"kind":"beta","name":"n-888"}`), "its body is larger than keploy reads", at) {
		t.Fatal("a request keploy could not read paired with none")
	}
	if placed := tr.Placed().Earlier; len(placed) != 1 || placed[0].Mock != "test case post-apps-1" {
		t.Fatalf("a request keploy could not read placed %+v; want post-apps-1, the first in order", placed)
	}
}

// TestAppMintedValueBindsBeforeLaterClientRequest: when the application mints
// a value during an earlier dependency call (mock-1, e.g. CreateApp writing an
// app_id) and a later client request of the same test echoes it (test-218,
// GET /cluster/replay-verdict?appId=<id>), a subsequent or background app call
// carrying that value must bind to mock-1, not to test-218. Binding to the
// later client request made a background write flake whenever replay ran the
// write before test-218 reached the application. A value the client itself
// sent before any app call still binds to the client request; TestGiven,
// start-up, and (in ModeElsewhere) earlier-test places recorded earlier win
// over a later client echo.
func TestAppMintedValueBindsBeforeLaterClientRequest(t *testing.T) {
	base := time.Date(2026, 11, 24, 6, 45, 0, 0, time.UTC)
	gap := 65 * time.Second
	const (
		recID   = "1a2b3c4d-5e6f-7a8b-9c0d-1e2f3a4b5c6d"
		liveID  = "9f8e7d6c-5b4a-3210-fedc-ba9876543210"
		bgField = "body.docs.msgs.0.appId"
		m1Field = "body.docs.msgs.0._id"
	)

	verdictReq := func(id string, at time.Time) *models.HTTPReq {
		return &models.HTTPReq{
			Method:    "GET",
			URL:       "http://localhost:8083/cluster/replay-verdict?appId=" + id,
			Timestamp: at,
			Header:    map[string]string{"Host": "localhost:8083"},
		}
	}
	mockAt := func(name string, at time.Time, own, run, startUp bool) Earlier {
		payload := RawOf(&models.Mock{
			Name: name,
			Spec: models.MockSpec{ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond)},
		}, true)
		return Earlier{
			Mock:    name,
			At:      at,
			Own:     own,
			Run:     run,
			StartUp: startUp,
			Payload: payload.ServedAs(1),
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: m1Field, Type: String, Value: recID},
				Live:  liveID,
				Place: m1Field,
			}},
		}
	}
	incomingOf := func(t *testing.T, name string, reqRec, reqLive time.Time, coming bool) []Earlier {
		t.Helper()
		tr := NewTracker()
		tr.Begin()
		tr.SetCases([]ClientCase{{Name: name, Req: verdictReq(recID, reqRec)}})
		if coming {
			if tr.IncomingComing(verdictReq(liveID, reqLive), reqLive, func() *RequestWords { return NewRequestWords() }) == nil {
				t.Fatalf("coming request %s paired with none", name)
			}
		} else if !tr.Incoming(verdictReq(liveID, reqLive), "", reqLive) {
			t.Fatalf("incoming request %s paired with none", name)
		}
		return tr.Placed().Earlier
	}

	cases := []struct {
		name            string
		build           func(t *testing.T) Input
		wantMock        string
		wantClient      bool
		wantRun         bool
		wantStartUp     bool
		wantRefusal     RefusalKind
		wantLineHas     string
		wantLineNotHave string
	}{
		{
			name: "app_minted_before_later_client_echo",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-218", base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), false),
					mockAt("mock-1", base.Add(10*time.Millisecond), true, false, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock: "mock-1",
		},
		{
			name: "bg_before_client_echo_arrivedBefore",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-218", base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), false),
					mockAt("mock-1", base.Add(10*time.Millisecond), true, false, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(20*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock: "mock-1",
		},
		{
			name: "client_made_value_before_app_call",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-1", base.Add(5*time.Millisecond), base.Add(gap+5*time.Millisecond), false),
					mockAt("mock-1", base.Add(10*time.Millisecond), true, false, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock:   "test case test-1",
			wantClient: true,
		},
		{
			name: "coming_request_after_app_minted",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-218", base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), true),
					mockAt("mock-1", base.Add(10*time.Millisecond), true, false, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock: "mock-1",
		},
		{
			name: "test_given_beats_client_request",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-218", base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), false),
					TestGiven("test o::TestApp", "given:app", recID, liveID),
					mockAt("mock-1", base.Add(10*time.Millisecond), true, false, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock: "test o::TestApp",
		},
		{
			name: "startup_before_client_request",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-218", base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), false),
					mockAt("mock-startup", base.Add(-30*time.Second), false, true, true),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock:    "mock-startup",
			wantRun:     true,
			wantStartUp: true,
		},
		{
			name: "earlier_test_allscope_before_client_request",
			build: func(t *testing.T) Input {
				earlier := append(
					incomingOf(t, "test-218", base.Add(50*time.Millisecond), base.Add(gap+50*time.Millisecond), false),
					mockAt("mock-prev", base.Add(-10*time.Second), false, true, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Mode = ModeElsewhere
				in.Drifts = clockedDrifts()
				return in
			},
			wantRefusal:     RefusalLandedElsewhere,
			wantLineHas:     "mock-prev",
			wantLineNotHave: "test-218",
		},
		{
			name: "same_instant_tie_client_wins",
			build: func(t *testing.T) Input {
				same := base.Add(10 * time.Millisecond)
				earlier := append(
					incomingOf(t, "test-1", same, base.Add(gap+10*time.Millisecond), false),
					mockAt("mock-1", same, true, false, false),
				)
				in := iCall(bgField, String, recID, liveID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
				in.Drifts = clockedDrifts()
				return in
			},
			wantMock:   "test case test-1",
			wantClient: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ds := Decide(tc.build(t))
			if len(ds) != 5 {
				t.Fatalf("got %d decisions (%s); want 5 UUID word decisions", len(ds), oDescribe(ds))
			}
			for i, d := range ds {
				if tc.wantRefusal != "" {
					if d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != tc.wantRefusal || !strings.Contains(d.Line, tc.wantLineHas) || strings.Contains(d.Line, tc.wantLineNotHave) {
						t.Errorf("decision[%d]: outcome=%v refusal=%v line=%q; want Refused(%s) naming %q and not %q",
							i, d.Outcome, d.Refusal, d.Line, tc.wantRefusal, tc.wantLineHas, tc.wantLineNotHave)
					}
					continue
				}
				if d.Outcome != OutcomeValue || d.From.Mock != tc.wantMock || d.From.Client != tc.wantClient || d.From.Run != tc.wantRun || d.From.InStartUp != tc.wantStartUp {
					t.Errorf("decision[%d]: outcome=%v from={Mock:%q Client:%v Run:%v InStartUp:%v} (%s); want Value from {Mock:%q Client:%v Run:%v InStartUp:%v}",
						i, d.Outcome, d.From.Mock, d.From.Client, d.From.Run, d.From.InStartUp, d.Line,
						tc.wantMock, tc.wantClient, tc.wantRun, tc.wantStartUp)
				}
			}
		})
	}
}

// Under a rewound replay clock, clock-derived words near the request's own
// Timestamp (such as "17:19:13" inside an embedded HTTP Date header, an RFC
// 3339 timestamp, a minute timestamp, or a 10-digit epoch second) can match a
// later recorded step's clock word; PairCase skips those words so steps stay
// paired in order while real distinguishing words, 10-digit path IDs, fixed
// historical RFC 3339 query dates, and far-off fixed times of day still pair
// by content.
func TestPairCaseIgnoresRewoundClockWords(t *testing.T) {
	recAt0 := time.Date(2026, 11, 23, 17, 19, 11, 0, time.UTC)
	recAt1 := time.Date(2026, 11, 23, 17, 19, 13, 0, time.UTC)
	liveAt := time.Date(2026, 11, 23, 17, 19, 13, 59_000_000, time.UTC)
	url := "http://localhost:8083/atg/response/job-1/req-1"
	req := func(method models.Method, u, body string, ts time.Time) *models.HTTPReq {
		return &models.HTTPReq{Method: method, URL: u, Body: body, Timestamp: ts}
	}
	for _, tc := range []struct {
		name string
		rec0 *models.HTTPReq
		rec1 *models.HTTPReq
		live *models.HTTPReq
		want int
	}{
		{
			name: "HTTP Date time-of-day near request timestamp does not swap steps",
			rec0: req("POST", url, `{"req_id":"r0","headers":{"Date":"Mon, 23 Nov 2026 17:19:11 GMT"},"body":"[]"}`, recAt0),
			rec1: req("POST", url, `{"req_id":"r1","headers":{"Date":"Mon, 23 Nov 2026 17:19:13 GMT"},"body":"[]"}`, recAt1),
			live: req("POST", url, `{"req_id":"live0","headers":{"Date":"Mon, 23 Nov 2026 17:19:13 GMT"},"body":"[]"}`, liveAt),
			want: 0,
		},
		{
			name: "RFC 3339 instant near request timestamp does not swap steps",
			rec0: req("POST", url, `{"req_id":"r0","at":"2026-11-23T17:19:11Z","body":"[]"}`, recAt0),
			rec1: req("POST", url, `{"req_id":"r1","at":"2026-11-23T17:19:13Z","body":"[]"}`, recAt1),
			live: req("POST", url, `{"req_id":"live0","at":"2026-11-23T17:19:13Z","body":"[]"}`, liveAt),
			want: 0,
		},
		{
			name: "epoch second near request timestamp does not swap steps",
			rec0: req("POST", url, `{"req_id":"r0","ts":1795454351,"body":"[]"}`, recAt0),
			rec1: req("POST", url, `{"req_id":"r1","ts":1795454353,"body":"[]"}`, recAt1),
			live: req("POST", url, `{"req_id":"live0","ts":1795454353,"body":"[]"}`, liveAt),
			want: 0,
		},
		{
			name: "non-time distinguishing word still pairs out-of-order",
			rec0: req("POST", url, `{"req_id":"r0","step":"alpha","headers":{"Date":"Mon, 23 Nov 2026 17:19:11 GMT"}}`, recAt0),
			rec1: req("POST", url, `{"req_id":"r1","step":"beta","headers":{"Date":"Mon, 23 Nov 2026 17:19:13 GMT"}}`, recAt1),
			live: req("POST", url, `{"req_id":"live1","step":"beta","headers":{"Date":"Mon, 23 Nov 2026 17:19:11 GMT"}}`, liveAt),
			want: 1,
		},
		{
			name: "10-digit numeric path ID far from request timestamp still pairs by ID",
			rec0: req("GET", "http://api/apps/1000000012", "", recAt0),
			rec1: req("GET", "http://api/apps/1000000013", "", recAt1),
			live: req("GET", "http://api/apps/1000000013", "", liveAt),
			want: 1,
		},
		{
			name: "fixed historical RFC 3339 query date still pairs by date",
			rec0: req("GET", "http://api/events?since=2024-01-01T00:00:00Z", "", recAt0),
			rec1: req("GET", "http://api/events?since=2024-02-01T00:00:00Z", "", recAt1),
			live: req("GET", "http://api/events?since=2024-02-01T00:00:00Z", "", liveAt),
			want: 1,
		},
		{
			name: "UUIDv7 path ID minted seconds before request still pairs by ID",
			// 2026-11-23T17:19:10.000Z = 1795454350000 ms = 0x01a2096b32b0
			rec0: req("GET", "http://api/orders/01a2096b-32b0-7000-8000-000000000001", "", recAt0),
			rec1: req("GET", "http://api/orders/01a2096b-32b0-7000-8000-000000000002", "", recAt1),
			live: req("GET", "http://api/orders/01a2096b-32b0-7000-8000-000000000002", "", liveAt),
			want: 1,
		},
		{
			name: "13-digit millisecond ID minted seconds before request still pairs by ID",
			rec0: req("GET", "http://api/orders/1795454350001", "", recAt0),
			rec1: req("GET", "http://api/orders/1795454350002", "", recAt1),
			live: req("GET", "http://api/orders/1795454350002", "", liveAt),
			want: 1,
		},
		{
			name: "fixed time-of-day slot does not depend on replay wall-clock time",
			rec0: req("POST", "http://api/bookings", `{"slot":"09:30"}`, time.Date(2026, 11, 23, 14, 0, 0, 0, time.UTC)),
			rec1: req("POST", "http://api/bookings", `{"slot":"09:45"}`, time.Date(2026, 11, 23, 14, 0, 1, 0, time.UTC)),
			live: req("POST", "http://api/bookings", `{"slot":"09:45"}`, time.Date(2026, 11, 24, 9, 38, 0, 0, time.UTC)),
			want: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cases := []ClientCase{
				{Name: "post-atg-response-1", Req: tc.rec0},
				{Name: "post-atg-response-2", Req: tc.rec1},
			}
			got, ok := PairCase(cases, nil, tc.live, true)
			if !ok || got != tc.want {
				t.Fatalf("PairCase = (%d, %v); want (%d, true)", got, ok, tc.want)
			}
		})
	}
}

// TestUnbindableNonClientJWTFallsBackToEarliestBindable verifies that dc.bound's
// fallback triggers ONLY when the earliest place is an unbindable non-client
// JWT claim (Bearer or Cookie), and that it then chooses the earliest bindable
// place across ALL of src (non-client plain leaf, non-client raw recording, or
// client request) rather than skipping non-client places or overriding
// non-JWT unbindable places such as a oneToken URL-split.
func TestUnbindableNonClientJWTFallsBackToEarliestBindable(t *testing.T) {
	base := time.Date(2026, 11, 24, 6, 45, 0, 0, time.UTC)
	gap := 65 * time.Second

	t.Run("non_client_plain_leaf_beats_later_client_after_jwt", func(t *testing.T) {
		const (
			rID = "6af47add8a9351dfdb7c457a"
			fID = "6af47b1e0c22d4e8a91b03f6"
		)
		rTok := claimToken(t, map[string]any{"cid": "e2e", "cluster_id": rID}, "sig-r-1")
		fTok := claimToken(t, map[string]any{"cid": "e2e", "cluster_id": fID}, "sig-f-1")
		m0At := base.Add(10 * time.Millisecond)
		m1At := base.Add(20 * time.Millisecond)
		cAt := base.Add(50 * time.Millisecond)
		mock0 := Earlier{
			Mock: "mock-0", At: m0At, Own: true, Payload: oPayload("mock-0", m0At),
			Seen: []Seen{{Side: Request, Leaf: oText("header.Authorization", "Bearer "+rTok), Live: "Bearer " + fTok, Place: "header.Authorization"}},
		}
		mock1 := Earlier{
			Mock: "mock-1", At: m1At, Own: true, Payload: oPayload("mock-1", m1At),
			Seen: []Seen{{Side: Request, Leaf: oText("body.id", rID), Live: fID, Place: "body.id"}},
		}
		clientReq := func(id string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/cluster?appId=" + id, Timestamp: at, Header: map[string]string{"Host": "localhost:8083"}}
		}
		earlier := append([]Earlier{mock0, mock1}, clientPlaced(t, "test-218", clientReq(rID, cAt), clientReq(fID, cAt.Add(gap)), cAt.Add(gap))...)
		in := iCall("body.cmd.filter._id", String, rID, fID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
		in.Drifts = oClientDrifts()
		d := oWord(t, Decide(in), rID, fID)
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-1" || d.From.Client {
			t.Fatalf("got %s (from %+v); want Value bound to mock-1 (not test-218)", oDescribe([]Decision{d}), d.From)
		}
	})

	t.Run("non_client_cookie_jwt_falls_back_to_plain_leaf", func(t *testing.T) {
		const (
			rID = "6af47add8a9351dfdb7c457a"
			fID = "6af47b1e0c22d4e8a91b03f6"
		)
		rTok := claimToken(t, map[string]any{"cid": "e2e", "cluster_id": rID}, "sig-r-2")
		fTok := claimToken(t, map[string]any{"cid": "e2e", "cluster_id": fID}, "sig-f-2")
		m0At := base.Add(10 * time.Millisecond)
		m1At := base.Add(20 * time.Millisecond)
		cAt := base.Add(50 * time.Millisecond)
		mock0 := Earlier{
			Mock: "mock-0", At: m0At, Own: true, Payload: oPayload("mock-0", m0At),
			Seen: []Seen{{Side: Request, Leaf: oText("header.Cookie", "refresh_token="+rTok+"; jwt_token_staging="+rTok), Live: "refresh_token=" + fTok + "; jwt_token_staging=" + fTok, Place: "header.Cookie"}},
		}
		mock1 := Earlier{
			Mock: "mock-1", At: m1At, Own: true, Payload: oPayload("mock-1", m1At),
			Seen: []Seen{{Side: Request, Leaf: oText("body.id", rID), Live: fID, Place: "body.id"}},
		}
		clientReq := func(id string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/cluster?appId=" + id, Timestamp: at, Header: map[string]string{"Host": "localhost:8083"}}
		}
		earlier := append([]Earlier{mock0, mock1}, clientPlaced(t, "test-218", clientReq(rID, cAt), clientReq(fID, cAt.Add(gap)), cAt.Add(gap))...)
		in := iCall("body.cmd.filter._id", String, rID, fID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
		in.Drifts = oClientDrifts()
		d := oWord(t, Decide(in), rID, fID)
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-1" || d.From.Client {
			t.Fatalf("got %s (from %+v); want Value bound to mock-1 (not mock-0 cookie JWT or test-218)", oDescribe([]Decision{d}), d.From)
		}
	})

	t.Run("non_client_raw_place_beats_later_client_after_jwt", func(t *testing.T) {
		const (
			rID = "6af47add8a9351dfdb7c457a"
			fID = "6af47b1e0c22d4e8a91b03f6"
		)
		rTok := claimToken(t, map[string]any{"cid": "e2e", "cluster_id": rID}, "sig-r-3")
		fTok := claimToken(t, map[string]any{"cid": "e2e", "cluster_id": fID}, "sig-f-3")
		m0At := base.Add(10 * time.Millisecond)
		m1At := base.Add(20 * time.Millisecond)
		cAt := base.Add(50 * time.Millisecond)
		mock0 := Earlier{
			Mock: "mock-0", At: m0At, Own: true, Payload: oPayload("mock-0", m0At),
			Seen: []Seen{{Side: Request, Leaf: oText("header.Authorization", "Bearer "+rTok), Live: "Bearer " + fTok, Place: "header.Authorization"}},
		}
		rawMock := func(id string) *models.Mock {
			return &models.Mock{
				Name: "mock-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: m1At,
					ResTimestampMock: m1At.Add(time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://dep/items", Body: `{"id":"` + id + `"}`},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			}
		}
		dc := oClientDrifts()
		raw1 := dc.RawOf(rawMock(rID), true).ServedAs(2).ServedLive(dc.RawOf(rawMock(fID), true))
		clientReq := func(id string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/cluster?appId=" + id, Timestamp: at, Header: map[string]string{"Host": "localhost:8083"}}
		}
		earlier := append([]Earlier{mock0}, clientPlaced(t, "test-218", clientReq(rID, cAt), clientReq(fID, cAt.Add(gap)), cAt.Add(gap))...)
		in := iCall("body.cmd.filter._id", String, rID, fID, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, []Raw{raw1})
		in.Drifts = dc
		d := oWord(t, Decide(in), rID, fID)
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-1" || d.From.Client {
			t.Fatalf("got %s (from %+v); want Value bound to raw mock-1 (not test-218)", oDescribe([]Decision{d}), d.From)
		}
	})

	t.Run("one_token_url_split_does_not_skip_to_later_client", func(t *testing.T) {
		const (
			rw    = "PnlPWeHYp6SxRRGMfFi0kUxyEdiumEmDVfOVZBrF68E"
			lw    = "q4XtRm8LwZ2vNc7KbJ0sYh5GdP3fEa9TnU1oVi6WxQk"
			rec   = "kepreq_" + rw
			live  = "kepreq_" + lw
			url   = "https://app.keploy.io/oauth/consent?request="
			split = "x."
		)
		m0At := base.Add(10 * time.Millisecond)
		cAt := base.Add(50 * time.Millisecond)
		mock0 := Earlier{
			Mock: "mock-0", At: m0At, Own: true, Payload: oPayload("mock-0", m0At),
			Seen: []Seen{{Side: Request, Leaf: oText("body.user", url+rec), Live: url + split + live, Place: "body.user"}},
		}
		clientReq := func(tok string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/echo?token=" + tok, Timestamp: at, Header: map[string]string{"Host": "localhost:8083"}}
		}
		earlier := append([]Earlier{mock0}, clientPlaced(t, "test-218", clientReq(rec, cAt), clientReq(live, cAt.Add(gap)), cAt.Add(gap))...)
		in := iCall("body.cmd.query._id", String, rec, live, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
		in.Drifts = oClientDrifts()
		ds := Decide(in)
		if len(ds) != 1 {
			t.Fatalf("got %d decisions (%s); want 1 word-by-word decision bound to mock-0", len(ds), oDescribe(ds))
		}
		d := ds[0]
		if d.At.Word == -1 {
			t.Fatalf("URL-split mock-0 silently bound whole at %s %s (client=%v); want word-by-word binding to mock-0", d.From.Mock, d.FromAt.String(), d.From.Client)
		}
		if d.Outcome != OutcomeValue || d.From.Mock != "mock-0" || d.From.Client {
			t.Fatalf("got %s (from %+v); want Value bound to mock-0 (word-by-word), not test-218", oDescribe(ds), d.From)
		}
	})
}

// TestClassifyArrivedOrdersIncomingRequestsByArrivalTime verifies that
// classifyRead sorts incoming client requests by e.arrivedRec rather than
// e.At (which GivenRequest leaves zero):
//   - two incoming requests handed in reverse slice order bind to the earlier arrival;
//   - a non-incoming app answer recorded earlier precedes a later incoming request
//     of equal placeRank (e.g. a partial match).
func TestClassifyArrivedOrdersIncomingRequestsByArrivalTime(t *testing.T) {
	base := time.Date(2026, 11, 24, 6, 45, 0, 0, time.UTC)
	gap := 65 * time.Second
	const (
		recID  = "1a2b3c4d-5e6f-7a8b-9c0d-1e2f3a4b5c6d"
		liveID = "9f8e7d6c-5b4a-3210-fedc-ba9876543210"
		field  = "body.appId"
	)
	reqWithQuery := func(path, q string, at time.Time) *models.HTTPReq {
		return &models.HTTPReq{
			Method:    "GET",
			URL:       "http://localhost:8083" + path + "?" + q,
			Timestamp: at,
			Header:    map[string]string{"Host": "localhost:8083"},
		}
	}

	t.Run("reverse_slice_order_incoming_requests", func(t *testing.T) {
		later := clientPlaced(t, "test-2",
			reqWithQuery("/v1/items", "appId="+recID, base.Add(20*time.Millisecond)),
			reqWithQuery("/v1/items", "appId="+liveID, base.Add(gap+20*time.Millisecond)),
			base.Add(gap+20*time.Millisecond),
		)
		earlier := clientPlaced(t, "test-1",
			reqWithQuery("/v1/apps", "appId="+recID, base.Add(5*time.Millisecond)),
			reqWithQuery("/v1/apps", "appId="+liveID, base.Add(gap+5*time.Millisecond)),
			base.Add(gap+5*time.Millisecond),
		)
		placed := append(append([]Earlier(nil), later...), earlier...)
		rec := Shape{Leaves: map[string]Leaf{field: {Path: field, Type: String, Value: recID}}}
		live := Shape{Leaves: map[string]Leaf{field: {Path: field, Type: String, Value: liveID}}}
		got := ClassifyArrived(clockedDrifts(), []string{field}, live, rec,
			base.Add(30*time.Millisecond), base.Add(gap+30*time.Millisecond),
			placed, nil, nil, nil, nil)
		if len(got) != 1 || got[0].Kind != KindVariable || got[0].From.Mock != "test case test-1" || !got[0].From.Client {
			t.Fatalf("got %+v; want KindVariable bound to earlier incoming test case test-1", got)
		}
	})

	t.Run("earlier_non_incoming_answer_before_later_incoming_part", func(t *testing.T) {
		later := clientPlaced(t, "test-2",
			reqWithQuery("/v1/items", "note=ref-"+recID, base.Add(20*time.Millisecond)),
			reqWithQuery("/v1/items", "note=ref-"+liveID, base.Add(gap+20*time.Millisecond)),
			base.Add(gap+20*time.Millisecond),
		)
		mAt := base.Add(10 * time.Millisecond)
		ans := Earlier{
			Mock:    "mock-1",
			At:      mAt,
			Own:     true,
			Payload: oPayload("mock-1", mAt),
			Seen: []Seen{{
				Side:  Response,
				Leaf:  Leaf{Path: "body.appId", Type: String, Value: recID},
				Live:  liveID,
				Place: "body.appId",
			}},
		}
		placed := append(append([]Earlier(nil), later...), ans)
		rec := Shape{Leaves: map[string]Leaf{field: {Path: field, Type: String, Value: recID}}}
		live := Shape{Leaves: map[string]Leaf{field: {Path: field, Type: String, Value: liveID}}}
		got := ClassifyArrived(clockedDrifts(), []string{field}, live, rec,
			base.Add(30*time.Millisecond), base.Add(gap+30*time.Millisecond),
			placed, nil, nil, nil, nil)
		if len(got) != 1 || got[0].Kind != KindVariable || got[0].From.Mock != "mock-1" || got[0].From.Client {
			t.Fatalf("got %+v; want KindVariable bound to earlier non-incoming mock-1 (not test-2)", got)
		}
	})
}

// TestInstantLearnedPrefersEarlierAppWriteOverLaterClientEcho verifies that
// instantLearned does not let a later incoming client request echoing an
// app-minted fine-cut instant preempt an earlier in-scope fine-cut app send,
// while still binding to a client request that arrived before any app write
// (or at the same instant).
func TestInstantLearnedPrefersEarlierAppWriteOverLaterClientEcho(t *testing.T) {
	base := time.Date(2026, 11, 24, 6, 45, 0, 0, time.UTC)
	gap := 65 * time.Second
	recStamp := base.Add(10*time.Millisecond + 123456*time.Nanosecond).Format(time.RFC3339Nano)
	liveStamp := base.Add(gap + 10*time.Millisecond + 654321*time.Nanosecond).Format(time.RFC3339Nano)
	const (
		bgField = "body.docs.msgs.0.createdAt"
		m1Field = "body.docs.msgs.0.mintedAt"
	)

	echoReq := func(stamp string, at time.Time) *models.HTTPReq {
		return &models.HTTPReq{
			Method:    "POST",
			URL:       "http://localhost:8083/v1/echo",
			Timestamp: at,
			Header:    map[string]string{"Content-Type": "application/json", "Host": "localhost:8083"},
			Body:      `{"createdAt":"` + stamp + `"}`,
		}
	}
	appWrite := func(name string, at time.Time) Earlier {
		return Earlier{
			Mock:    name,
			At:      at,
			Own:     true,
			Payload: oPayload(name, at),
			Seen: []Seen{{
				Side:  Request,
				Leaf:  Leaf{Path: m1Field, Type: String, Value: recStamp},
				Live:  liveStamp,
				Place: m1Field,
			}},
		}
	}

	t.Run("app_write_before_later_client_echo", func(t *testing.T) {
		earlier := append(
			clientPlaced(t, "test-5",
				echoReq(recStamp, base.Add(50*time.Millisecond)),
				echoReq(liveStamp, base.Add(gap+50*time.Millisecond)),
				base.Add(gap+50*time.Millisecond),
			),
			appWrite("mock-1", base.Add(10*time.Millisecond)),
		)
		in := iCall(bgField, String, recStamp, liveStamp, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
		in.Drifts = clockedDrifts()
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "mock-1" || ds[0].From.Client {
			t.Fatalf("got %s (from %+v); want Value bound to earlier app write mock-1 (Client=false), not test-5", oDescribe(ds), func() any {
				if len(ds) > 0 {
					return ds[0].From
				}
				return nil
			}())
		}
	})

	t.Run("client_request_first_before_app_write", func(t *testing.T) {
		earlier := append(
			clientPlaced(t, "test-1",
				echoReq(recStamp, base.Add(5*time.Millisecond)),
				echoReq(liveStamp, base.Add(gap+5*time.Millisecond)),
				base.Add(gap+5*time.Millisecond),
			),
			appWrite("mock-1", base.Add(10*time.Millisecond)),
		)
		in := iCall(bgField, String, recStamp, liveStamp, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
		in.Drifts = clockedDrifts()
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "test case test-1" || !ds[0].From.Client {
			t.Fatalf("got %s (from %+v); want Value bound to earlier client request test case test-1 (Client=true)", oDescribe(ds), func() any {
				if len(ds) > 0 {
					return ds[0].From
				}
				return nil
			}())
		}
	})

	t.Run("same_instant_tie_client_wins", func(t *testing.T) {
		same := base.Add(10 * time.Millisecond)
		earlier := append(
			clientPlaced(t, "test-1",
				echoReq(recStamp, same),
				echoReq(liveStamp, same.Add(gap)),
				same.Add(gap),
			),
			appWrite("mock-1", same),
		)
		in := iCall(bgField, String, recStamp, liveStamp, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, earlier, nil)
		in.Drifts = clockedDrifts()
		ds := Decide(in)
		if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "test case test-1" || !ds[0].From.Client {
			t.Fatalf("got %s; want client request test case test-1 to win same-instant tie", oDescribe(ds))
		}
	})
}
