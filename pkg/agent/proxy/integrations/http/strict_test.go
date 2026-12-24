package http

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// onHost is a recorded GET of path on host, recorded as the recorder writes
// it: a path-only URL, the authority in the Host header.
func onHost(name, path, host string) *models.Mock {
	m := httpMock(name, "GET", path)
	m.Spec.HTTPReq.Header = map[string]string{"Host": host, "Accept": "application/json"}
	return m
}

// getTo is a live GET of path to host.
func getTo(path, host string) *req {
	h := http.Header{}
	h.Set("Host", host)
	h.Set("Accept", "application/json")
	return &req{method: "GET", url: &url.URL{Path: path}, header: h}
}

func matchOnce(t *testing.T, ctx context.Context, input *req, mocks ...*models.Mock) (*models.Mock, *matchDiag) {
	t.Helper()
	db := &mockMemDb{mocks: mocks, updateUnFilteredReturn: true}
	ok, stub, diag, err := newHTTP().match(ctx, input, db, nil, nil, nil, true, false, false, true, true)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	if !ok {
		return nil, diag
	}
	return stub, nil
}

// Under the host-first rule, same host always wins first (case-insensitively),
// and when no recording exists for the live host in HTTP/1, another host's
// recording serves with a notice.
func TestStrictMatchesOnlyARequestToTheRecordedHost(t *testing.T) {
	a := onHost("on-a", "/v1/items", "a.example")
	b := onHost("on-b", "/v1/items", "B.example") // the authority is compared case-insensitively

	for _, mode := range []string{"", "1"} {
		t.Setenv("KEPLOY_PROVEN", mode)
		if got, _ := matchOnce(t, context.Background(), getTo("/v1/items", "b.example"), a, b); got == nil || got.Name != "on-b" {
			t.Fatalf("mode=%q: served %v, want on-b", mode, got)
		}
		if got, _ := matchOnce(t, context.Background(), getTo("/v1/items", "c.example"), a, b); got == nil || got.Name != "on-a" {
			t.Fatalf("mode=%q: fallback when c.example absent served %v, want on-a", mode, got)
		}
	}
}

// A recording that names no container instance (made without the switch, or
// with the first key format, whose number could swap) is ranked by its
// authority, whatever key it carries: under the host-first rule, same authority
// wins first and another port serves when no same-authority recording exists.
func TestStrictComparesALegacyKeyedRecordingByAuthority(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	keyed := func(m *models.Mock, key string) *models.Mock {
		m.Spec.Metadata = map[string]string{"containerKey": key}
		return m
	}
	rec := keyed(onHost("ls", "/queue", "localhost:49153"), "container:localstack/localstack:3.8:4566#1")
	sameAuth := keyed(onHost("ls-same", "/queue", "localhost:50001"), "container:localstack/localstack:3.8:4566#1")
	if got, _ := matchOnce(t, context.Background(), getTo("/queue", "localhost:50001"), rec, sameAuth); got == nil || got.Name != "ls-same" {
		t.Fatalf("same-authority ranking: served %v, want ls-same", got)
	}
	if got, _ := matchOnce(t, context.Background(), getTo("/queue", "localhost:50001"), rec); got == nil || got.Name != "ls" {
		t.Fatalf("fallback to another port when same-authority absent: served %v, want ls", got)
	}
	other := keyed(onHost("other", "/queue", "localhost:49153"), "container:postgres:16:5432#2")
	if got, _ := matchOnce(t, context.Background(), getTo("/queue", "localhost:49153"), other); got == nil {
		t.Fatal("a recording at the live authority was not served")
	}
}

// Under the host-first rule a call to another host serves when no same-host
// recording exists; when a miss report is built against a recording on another
// host it still names the differing host, and prefers a recording to the live
// destination when one exists.
func TestStrictMissReportNamesTheHost(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	other := onHost("elsewhere", "/v1/items", "a.example")
	if got, _ := matchOnce(t, context.Background(), getTo("/v1/items", "c.example"), other); got == nil || got.Name != "elsewhere" {
		t.Fatalf("fallback when same-host absent: served %v, want elsewhere", got)
	}
	diag := &matchDiag{phase: models.MatchPhaseSchema, candidates: 1, live: &destination{host: "c.example"}}
	r := newHTTP().buildHTTPMismatchReport(context.Background(), makeReq("GET", "/v1/items"), nil, &mockMemDb{mocks: []*models.Mock{other}}, nil, nil, nil, diag)
	found := false
	for _, d := range r.FieldDiffs {
		if d.Path == "host" && d.Expected == "a.example" && d.Actual == "c.example" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the report's field diffs %+v do not name the host", r.FieldDiffs)
	}

	near := onHost("same-host", "/v1/itemz", "c.example")
	r = newHTTP().buildHTTPMismatchReport(context.Background(), makeReq("GET", "/v1/items"), nil, &mockMemDb{mocks: []*models.Mock{other, near}}, nil, nil, nil,
		&matchDiag{phase: models.MatchPhaseSchema, candidates: 2, live: &destination{host: "c.example"}})
	if r.ClosestMock != "same-host" {
		t.Fatalf("closest = %q, want the recording to the live destination", r.ClosestMock)
	}
}

// Under strict matching (both KEPLOY_PROVEN="" and KEPLOY_PROVEN=1) no path
// segment or query value is relaxed by the legacy auto-dynamic pass; in
// released lax mode (exact=false) the auto-detected dynamic pass answers it.
func TestStrictDropsTheAutoDynamicPass(t *testing.T) {
	path := onHost("user-123", "/users/123?since=1700000000000", "api.example")
	path.Spec.HTTPReq.URLParams = map[string]string{"since": "1700000000000"}
	live := getTo("/users/456", "api.example")
	live.url.RawQuery = "since=1700000099999"

	if got, _ := matchOnce(t, withExactMatching(context.Background(), false), live, path); got == nil {
		t.Fatal("in released lax mode the auto-dynamic pass did not answer")
	}
	for _, mode := range []string{"", "1"} {
		t.Setenv("KEPLOY_PROVEN", mode)
		if got, _ := matchOnce(t, context.Background(), live, path); got != nil {
			t.Fatalf("mode=%q: under strict matching an id-shaped segment was relaxed: served %s", mode, got.Name)
		}
	}
}

// Under the switch each destination's repeated recordings take their own
// turns: a call to one host never takes another host's recording, in the
// strict pass (its pick: each recording's served mark).
func TestStrictEachHostTakesItsOwnRecordingsInTurn(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	base := time.Unix(1_700_000_000, 0)
	cm := func(name, host string, ts time.Time) *models.Mock {
		m := onHost(name, "/counter", host)
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		m.Spec.ReqTimestampMock = ts
		return m
	}
	a1, a2 := cm("a1", "a.example", base), cm("a2", "a.example", base.Add(time.Second))
	b1, b2 := cm("b1", "b.example", base.Add(2*time.Second)), cm("b2", "b.example", base.Add(3*time.Second))
	db := &mockMemDb{mocks: []*models.Mock{a1, a2, b1, b2}, updateUnFilteredReturn: true}
	h := newHTTP()
	call := func(host string) string {
		ok, stub, _, err := h.match(context.Background(), getTo("/counter", host), db, nil, nil, nil, true, false, false, true, true)
		if err != nil || !ok {
			t.Fatalf("call to %s: ok=%v err=%v", host, ok, err)
		}
		return stub.Name
	}
	// Out of record order: b's first, though a's were recorded before.
	for i, want := range []struct{ host, name string }{{"b.example", "b1"}, {"a.example", "a1"}, {"a.example", "a2"}, {"b.example", "b2"}} {
		if got := call(want.host); got != want.name {
			t.Fatalf("call %d to %s served %s, want %s", i+1, want.host, got, want.name)
		}
	}
}
