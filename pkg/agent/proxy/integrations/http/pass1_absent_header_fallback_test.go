package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type stubPass1ToleratorDb struct {
	stubAbsentNamesMemDb
	perTest        []*models.Mock
	session        []*models.Mock
	tolerate       bool
	disarmExact    bool
	workerStartup  map[string]bool
	deletedPerTest map[string]bool
	used           map[string]bool
}

func (s *stubPass1ToleratorDb) ExactMatchingArmed() bool { return !s.disarmExact }

func (s *stubPass1ToleratorDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	var out []*models.Mock
	for _, m := range s.perTest {
		if !s.deletedPerTest[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *stubPass1ToleratorDb) GetSessionMocks() ([]*models.Mock, error) {
	return s.session, nil
}

func (s *stubPass1ToleratorDb) DeleteFilteredMock(m models.Mock) bool {
	if s.deletedPerTest == nil {
		s.deletedPerTest = map[string]bool{}
	}
	if s.deletedPerTest[m.Name] {
		return false
	}
	s.deletedPerTest[m.Name] = true
	return true
}

func (s *stubPass1ToleratorDb) MarkMockAsUsed(m models.Mock) bool {
	if s.used == nil {
		s.used = map[string]bool{}
	}
	s.used[m.Name] = true
	return true
}

func (s *stubPass1ToleratorDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }
func (s *stubPass1ToleratorDb) TolerateAbsentHeaderKeys() bool              { return s.tolerate }
func (s *stubPass1ToleratorDb) IsExplicitWorkerOrStartup(name string) bool {
	return s.workerStartup[name]
}

// bareCorpusDb does NOT implement Pass1AbsentTolerator (baseline default
// matcher behavior for corpus byte-identical proof).
type bareCorpusDb struct {
	integrations.MockMemDb
	perTest []*models.Mock
	session []*models.Mock
}

func (b *bareCorpusDb) GetPerTestMocksInWindow() ([]*models.Mock, error) { return b.perTest, nil }
func (b *bareCorpusDb) GetSessionMocks() ([]*models.Mock, error)         { return b.session, nil }
func (b *bareCorpusDb) DeleteFilteredMock(models.Mock) bool              { return true }
func (b *bareCorpusDb) MarkMockAsUsed(models.Mock) bool                  { return true }
func (b *bareCorpusDb) UpdateUnFilteredMock(_, _ *models.Mock) bool      { return true }

func makeHTTPUnitMock(name, method, rawURL string, hdrs map[string]string, body string, lt models.Lifetime, ts time.Time) *models.Mock {
	mk := &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: hdrs,
				Body:   body,
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
	mk.TestModeInfo.Lifetime = lt
	mk.TestModeInfo.LifetimeDerived = true
	return mk
}

// TestPass1AbsentHeaderFallback_DefaultFlagOff_CorpusByteIdentical proves that
// with TolerateAbsentHeaderKeys=false (the default), lax matching over a
// diverse corpus (strict matches, autoURLDynamic matches, fuzzy body matches,
// missing-header misses, per-test and session mocks) produces 100% identical
// match outcomes, selected mock names, and servedAs answers as a bare store
// without Pass1AbsentTolerator.
func TestPass1AbsentHeaderFallback_DefaultFlagOff_CorpusByteIdentical(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

	perTest := []*models.Mock{
		makeHTTPUnitMock("pt-strict", "GET", "http://api.local/v1/items", map[string]string{"Host": "api.local", "X-Keep": "1"}, "", models.LifetimePerTest, t0),
		makeHTTPUnitMock("pt-missing-hdr", "GET", "http://api.local/v1/only-missing", map[string]string{"Host": "api.local", "X-Apm-Span": "1"}, "", models.LifetimePerTest, t0.Add(time.Millisecond)),
		makeHTTPUnitMock("pt-dyn", "GET", "http://api.local/v1/users/1001", map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0.Add(2*time.Millisecond)),
		makeHTTPUnitMock("pt-fuzzy-1", "POST", "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"id":1,"kind":"alpha"}`, models.LifetimePerTest, t0.Add(3*time.Millisecond)),
		makeHTTPUnitMock("pt-fuzzy-2", "POST", "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"id":2,"kind":"bravo"}`, models.LifetimePerTest, t0.Add(4*time.Millisecond)),
	}
	session := []*models.Mock{
		makeHTTPUnitMock("sess-strict", "GET", "http://api.local/v1/health", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0),
	}

	calls := []struct {
		name   string
		method string
		rawURL string
		hdr    nethttp.Header
		body   []byte
	}{
		{"strict_per_test", "GET", "http://api.local/v1/items", nethttp.Header{"Host": {"api.local"}, "X-Keep": {"1"}}, nil},
		{"strict_session", "GET", "http://api.local/v1/health", nethttp.Header{"Host": {"api.local"}}, nil},
		{"missing_header_misses_when_off", "GET", "http://api.local/v1/only-missing", nethttp.Header{"Host": {"api.local"}}, nil},
		{"auto_url_dynamic", "GET", "http://api.local/v1/users/9999", nethttp.Header{"Host": {"api.local"}}, nil},
		{"fuzzy_json_body", "POST", "http://api.local/v1/orders", nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, []byte(`{"id":99,"kind":"bravo"}`)},
		{"unmatched_path", "GET", "http://api.local/v1/unknown", nethttp.Header{"Host": {"api.local"}}, nil},
	}

	h := &HTTP{Logger: zap.NewNop()}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatal(err)
			}
			in := &req{method: tc.method, url: u, header: tc.hdr, body: tc.body}

			bare := &bareCorpusDb{perTest: perTest, session: session}
			off := &stubPass1ToleratorDb{perTest: perTest, session: session, tolerate: false}

			var howBare, howOff servedAs
			okBare, stubBare, _, errBare := h.matchServing(context.Background(), &howBare, in, bare, bare, nil, nil, nil, true, false, false, true, false)
			okOff, stubOff, _, errOff := h.matchServing(context.Background(), &howOff, in, off, off, nil, nil, nil, true, false, false, true, false)

			if errBare != nil || errOff != nil {
				t.Fatalf("unexpected errs: bare=%v off=%v", errBare, errOff)
			}
			if okBare != okOff {
				t.Fatalf("matched mismatch: bare=%v off=%v", okBare, okOff)
			}
			nameBare, nameOff := "", ""
			if stubBare != nil {
				nameBare = stubBare.Name
			}
			if stubOff != nil {
				nameOff = stubOff.Name
			}
			if nameBare != nameOff {
				t.Fatalf("selected mock mismatch: bare=%q off=%q", nameBare, nameOff)
			}
			if howBare.answer != howOff.answer || !slices.Equal(howBare.fields, howOff.fields) || len(howOff.toleratedAbsentKeys) != 0 {
				t.Fatalf("servedAs mismatch: bare=%+v off=%+v", howBare, howOff)
			}
		})
	}
}

func TestPass1AbsentHeaderFallback_AnsweredOnly_FailClosed(t *testing.T) {
	base := &stubPass1ToleratorDb{
		tolerate:      true,
		workerStartup: map[string]bool{"w1": true},
	}
	ao := answeredOnly{MockMemDb: base}
	if ao.TolerateAbsentHeaderKeys() {
		t.Fatal("answeredOnly.TolerateAbsentHeaderKeys() = true, want false")
	}
	if ao.IsExplicitWorkerOrStartup("w1") {
		t.Fatal("answeredOnly.IsExplicitWorkerOrStartup() = true, want false")
	}
}

func installPass1TestPolicy(t *testing.T) {
	t.Helper()
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		norm := strings.ReplaceAll(name, "_", "-")
		if models.IsProtectedHeader(name) || models.IsProtectedHeader(norm) {
			return false
		}
		for _, bad := range []string{"-key", "-sig", "-sign", "-mac", "-otp", "passphrase", "client-cert", "checksum", "verify"} {
			if norm == strings.TrimPrefix(bad, "-") || strings.HasSuffix(norm, bad) || strings.Contains(norm, bad) {
				return false
			}
		}
		return true
	})
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
}

func TestPass1AbsentHeaderFallback_DirectMatch_EmitsAnswerAndTrail(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mk := makeHTTPUnitMock("pt-1", "GET", "http://api.local/v1/items", map[string]string{"Host": "api.local", "X-Apm-Span": "s1"}, "", models.LifetimePerTest, t0)
	db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}

	var reports []*models.MockMismatchReport
	ctx := models.WithMockMismatchReporter(context.Background(), func(err error) {
		if r, ok := err.(interface {
			MismatchReport() *models.MockMismatchReport
		}); ok && r.MismatchReport() != nil {
			reports = append(reports, r.MismatchReport())
		}
	})
	u, _ := url.Parse("http://api.local/v1/items")
	in := &req{method: "GET", url: u, header: nethttp.Header{"Host": {"api.local"}}}

	h := &HTTP{Logger: zap.NewNop()}
	ok, stub, diag, err := h.match(ctx, in, db, nil, nil, nil, true, false, false, true, false)
	if err != nil {
		t.Fatalf("strict match err = %v", err)
	}
	if ok {
		t.Fatalf("strict match unexpectedly succeeded: %v", stub)
	}
	if !canRunAbsentHeaderFallback(diag, db) {
		t.Fatalf("canRunAbsentHeaderFallback = false for schema miss diag=%+v", diag)
	}
	fbCtx := context.WithValue(ctx, absentHeaderFallbackOnlyKey{}, true)
	ok, stub, _, err = h.match(fbCtx, in, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "pt-1" {
		t.Fatalf("fallback match = (%v, %v, %v), want (true, pt-1, nil)", ok, stub, err)
	}
	if len(reports) != 1 || reports[0].Answer != models.AnswerHeaderAbsentTolerated || !slices.Equal(reports[0].Differs, []string{"header.x-apm-span"}) {
		t.Fatalf("reports = %+v, want 1 AnswerHeaderAbsentTolerated with [header.x-apm-span]", reports)
	}
	wantTrail := []models.ExcusedAbsentHeader{{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourcePass1Tolerated, Host: "api.local"}}
	if !slices.Equal(db.recorded, wantTrail) {
		t.Fatalf("recorded trail = %+v, want %+v", db.recorded, wantTrail)
	}
}

func TestPass1AbsentHeaderFallback_NeverCombinesWithAutoURLDynamic(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mk := makeHTTPUnitMock("pt-dyn", "GET", "http://api.local/v1/users/12345", map[string]string{"Host": "api.local", "X-Apm-Span": "s1"}, "", models.LifetimePerTest, t0)
	db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}

	u, _ := url.Parse("http://api.local/v1/users/99999")
	in := &req{method: "GET", url: u, header: nethttp.Header{"Host": {"api.local"}}}

	h := &HTTP{Logger: zap.NewNop()}
	ok, stub, diag, err := h.match(context.Background(), in, db, nil, nil, nil, true, false, false, true, false)
	if err != nil {
		t.Fatalf("match err = %v", err)
	}
	if !ok && canRunAbsentHeaderFallback(diag, db) {
		fbCtx := context.WithValue(context.Background(), absentHeaderFallbackOnlyKey{}, true)
		ok, stub, _, err = h.match(fbCtx, in, db, nil, nil, nil, false, false, false, true, false)
		if err != nil {
			t.Fatalf("fallback match err = %v", err)
		}
	}
	if ok || stub != nil {
		t.Fatalf("Pass-1 absent-header fallback combined with autoURLDynamic: got ok=%v stub=%v, want miss", ok, stub)
	}
}

func pass1FallbackUnitCall(t *testing.T, db integrations.MockMemDb, method, raw string, hdr nethttp.Header, body []byte, strict, stateful bool) (bool, string, servedAs) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	in := &req{method: method, url: u, header: hdr, body: body}
	h := &HTTP{Logger: zap.NewNop()}
	var how servedAs
	ok, stub, diag, err := h.matchServing(context.Background(), &how, in, db, db, nil, nil, nil, true, false, strict, stateful, false)
	if err != nil {
		t.Fatalf("matchServing err: %v", err)
	}
	if !ok && canRunAbsentHeaderFallback(diag, db) {
		fbCtx := context.WithValue(context.Background(), absentHeaderFallbackOnlyKey{}, true)
		ok, stub, _, err = h.matchServing(fbCtx, &how, in, db, db, nil, nil, nil, false, false, strict, stateful, false)
		if err != nil {
			t.Fatalf("fallback matchServing err: %v", err)
		}
	}
	name := ""
	if stub != nil {
		name = stub.Name
	}
	return ok, name, how
}

// TestPass1AbsentHeaderFallback_DenyListRefusesCredentialNames proves that
// protected headers, credential names (API keys, HMAC, signatures, *-key,
// *-sig), and presence-discriminator names are never tolerated by the Pass-1
// absent-header-key fallback, while ordinary telemetry headers are tolerated.
func TestPass1AbsentHeaderFallback_DenyListRefusesCredentialNames(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

	// Fail-closed default: when no AbsentHeaderNamePolicy is registered,
	// even an ordinary telemetry header (X-Apm-Span) is refused.
	t.Run("unregistered_policy_refuses_control", func(t *testing.T) {
		models.RegisterAbsentHeaderNamePolicy(nil)
		t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
		mk := makeHTTPUnitMock("pt-unreg", "GET", "http://api.local/v1/items", map[string]string{"Host": "api.local", "X-Apm-Span": "v"}, "", models.LifetimePerTest, t0)
		db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}
		if ok, _, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/items", nethttp.Header{"Host": {"api.local"}}, nil, false, true); ok {
			t.Fatal("unregistered policy must refuse Pass-1 fallback even for X-Apm-Span")
		}
	})

	installPass1TestPolicy(t)
	rows := []struct {
		group, name string
		wantRefused bool
	}{
		{"protected", "Authorization", true},
		{"protected", "Cookie", true},
		{"protected", "X-Api-Key", true},
		{"protected", "Proxy-Authorization", true},
		{"protected", "Grpc-Trace-Bin", true},
		{"protected", "X-Amz-Date", true},
		{"protected", "X-Hub-Signature-256", true},
		{"credential", "X-Hmac-Sha256", true},
		{"credential", "X-Shopify-Hmac-Sha256", true},
		{"credential", "Hmac", true},
		{"credential", "Ocp-Apim-Subscription-Key", true},
		{"credential", "X-Functions-Key", true},
		{"credential", "X-Webhook-Sig", true},
		{"credential", "Sig", true},
		{"discriminator", "X-Tenant-Id", true},
		{"discriminator", "X-E2e-Tenant-Id", true},
		{"discriminator", "Tenant-Id", true},
		{"discriminator", "Tenantid", true},
		{"discriminator", "Tenant", true},
		{"discriminator", "Prefer", true},
		{"discriminator", "Api-Version", true},
		{"discriminator", "X-Ms-Continuation", true},
		{"discriminator", "Continuation", true},
		{"discriminator", "X-Continuation-Key", true},
		{"discriminator", "X-Http-Method-Override", true},
		{"control", "X-Apm-Span", false},
	}
	for _, r := range rows {
		t.Run(r.group+"/"+r.name, func(t *testing.T) {
			mk := makeHTTPUnitMock("pt-"+r.name, "GET", "http://api.local/v1/items", map[string]string{"Host": "api.local", r.name: "v"}, "", models.LifetimePerTest, t0)
			db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}
			ok, name, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/items", nethttp.Header{"Host": {"api.local"}}, nil, false, true)
			if r.wantRefused && ok {
				t.Errorf("absent %s was tolerated by Pass-1 fallback (served %s): protected/credential/discriminator header must never be excused", r.name, name)
			}
			if !r.wantRefused && !ok {
				t.Errorf("control header %s was refused", r.name)
			}
		})
	}
}

// TestPass1AbsentHeaderFallback_FlagOnStrictlyMatchedCallsByteIdentical proves
// that with TolerateAbsentHeaderKeys enabled, every call the strict cascade
// already serves (per-test, session, autoURLDynamic, fuzzy JSON body) receives
// the exact same mock, answer kind, and zero tolerated absent header keys.
func TestPass1AbsentHeaderFallback_FlagOnStrictlyMatchedCallsByteIdentical(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mkCorpus := func() ([]*models.Mock, []*models.Mock) {
		perTest := []*models.Mock{
			makeHTTPUnitMock("pt-strict", "GET", "http://api.local/v1/items", map[string]string{"Host": "api.local", "X-Keep": "1"}, "", models.LifetimePerTest, t0),
			makeHTTPUnitMock("pt-missing-hdr", "GET", "http://api.local/v1/only-missing", map[string]string{"Host": "api.local", "X-Apm-Span": "1"}, "", models.LifetimePerTest, t0.Add(time.Millisecond)),
			makeHTTPUnitMock("pt-dyn", "GET", "http://api.local/v1/users/1001", map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0.Add(2*time.Millisecond)),
			makeHTTPUnitMock("pt-dyn-hdr", "GET", "http://api.local/v1/users/9999", map[string]string{"Host": "api.local", "X-Apm-Span": "1"}, "", models.LifetimePerTest, t0.Add(2*time.Millisecond)),
			makeHTTPUnitMock("pt-fuzzy-1", "POST", "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"id":1,"kind":"alpha"}`, models.LifetimePerTest, t0.Add(3*time.Millisecond)),
			makeHTTPUnitMock("pt-fuzzy-2", "POST", "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"id":2,"kind":"bravo"}`, models.LifetimePerTest, t0.Add(4*time.Millisecond)),
			makeHTTPUnitMock("pt-fuzzy-hdr", "POST", "http://api.local/v1/orders", map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "1"}, `{"id":99,"kind":"bravo"}`, models.LifetimePerTest, t0.Add(5*time.Millisecond)),
		}
		session := []*models.Mock{
			makeHTTPUnitMock("sess-strict", "GET", "http://api.local/v1/health", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0),
		}
		return perTest, session
	}
	calls := []struct {
		name, method, raw string
		hdr               nethttp.Header
		body              []byte
	}{
		{"strict_per_test", "GET", "http://api.local/v1/items", nethttp.Header{"Host": {"api.local"}, "X-Keep": {"1"}}, nil},
		{"strict_session", "GET", "http://api.local/v1/health", nethttp.Header{"Host": {"api.local"}}, nil},
		{"auto_url_dynamic_beats_fallback", "GET", "http://api.local/v1/users/9999", nethttp.Header{"Host": {"api.local"}}, nil},
		{"fuzzy_json_body", "POST", "http://api.local/v1/orders", nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, []byte(`{"id":99,"kind":"bravo"}`)},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			pt1, s1 := mkCorpus()
			pt2, s2 := mkCorpus()
			off := &stubPass1ToleratorDb{perTest: pt1, session: s1, tolerate: false, disarmExact: true}
			on := &stubPass1ToleratorDb{perTest: pt2, session: s2, tolerate: true, disarmExact: true}
			okOff, nOff, hOff := pass1FallbackUnitCall(t, off, tc.method, tc.raw, tc.hdr.Clone(), tc.body, false, true)
			okOn, nOn, hOn := pass1FallbackUnitCall(t, on, tc.method, tc.raw, tc.hdr.Clone(), tc.body, false, true)
			if !okOff {
				t.Fatalf("corpus row %s did not match strictly with flag off", tc.name)
			}
			if okOn != okOff || nOn != nOff || hOn.answer != hOff.answer || len(hOn.toleratedAbsentKeys) != 0 {
				t.Errorf("flag ON changed strictly matched call: off=(%v,%q,%q) on=(%v,%q,%q,%v)", okOff, nOff, hOff.answer, okOn, nOn, hOn.answer, hOn.toleratedAbsentKeys)
			}
		})
	}
}

// TestPass1AbsentHeaderFallback_DeterministicRecordOrder proves that lenient
// survivors are served earliest-recorded first, each once, preserving pool
// order on equal timestamps deterministically across repeated runs.
func TestPass1AbsentHeaderFallback_DeterministicRecordOrder(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for run := 0; run < 30; run++ {
		h := map[string]string{"Host": "api.local", "X-Apm-Span": "1"}
		m3 := makeHTTPUnitMock("r3", "GET", "http://api.local/v1/x", h, "", models.LifetimePerTest, t0.Add(3*time.Millisecond))
		m1 := makeHTTPUnitMock("r1", "GET", "http://api.local/v1/x", h, "", models.LifetimePerTest, t0.Add(time.Millisecond))
		m2 := makeHTTPUnitMock("r2", "GET", "http://api.local/v1/x", h, "", models.LifetimePerTest, t0.Add(2*time.Millisecond))
		eA := makeHTTPUnitMock("eqA", "GET", "http://api.local/v1/y", h, "", models.LifetimePerTest, t0)
		eB := makeHTTPUnitMock("eqB", "GET", "http://api.local/v1/y", h, "", models.LifetimePerTest, t0)
		db := &stubPass1ToleratorDb{perTest: []*models.Mock{m3, m1, m2, eB, eA}, tolerate: true}
		var got []string
		for i := 0; i < 3; i++ {
			ok, n, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/x", nethttp.Header{"Host": {"api.local"}}, nil, false, true)
			if !ok {
				n = "<miss>"
			}
			got = append(got, n)
		}
		for i := 0; i < 2; i++ {
			ok, n, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/y", nethttp.Header{"Host": {"api.local"}}, nil, false, true)
			if !ok {
				n = "<miss>"
			}
			got = append(got, n)
		}
		want := []string{"r1", "r2", "r3", "eqB", "eqA"}
		if !slices.Equal(got, want) {
			t.Fatalf("run %d: served %v, want %v", run, got, want)
		}
	}
}

// TestPass1AbsentHeaderFallback_StrictCandidateBlocksFallback proves that when
// strict SchemaMatch finds a candidate that a later strict-noise body check
// refuses, the fallback does not run and the call misses as today.
func TestPass1AbsentHeaderFallback_StrictCandidateBlocksFallback(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mk := func() []*models.Mock {
		return []*models.Mock{
			makeHTTPUnitMock("strict-hdrs-other-body", "POST", "http://api.local/v1/s", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"id":"rec","kind":"ok"}`, models.LifetimePerTest, t0),
			makeHTTPUnitMock("lenient-exact-body", "POST", "http://api.local/v1/s", map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "1"}, `{"id":"live","kind":"ok"}`, models.LifetimePerTest, t0.Add(time.Millisecond)),
		}
	}
	hdr := nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}
	body := []byte(`{"id":"live","kind":"ok"}`)
	off := &stubPass1ToleratorDb{perTest: mk(), tolerate: false}
	on := &stubPass1ToleratorDb{perTest: mk(), tolerate: true}
	okOff, nOff, _ := pass1FallbackUnitCall(t, off, "POST", "http://api.local/v1/s", hdr.Clone(), body, true, true)
	okOn, nOn, _ := pass1FallbackUnitCall(t, on, "POST", "http://api.local/v1/s", hdr.Clone(), body, true, true)
	if okOn != okOff || nOn != nOff {
		t.Errorf("fallback ran although strict had a candidate: off=(%v,%q) on=(%v,%q)", okOff, nOff, okOn, nOn)
	}
}

// TestPass1AbsentHeaderFallback_StatedLifetimeConsumeOnServe proves that
// per-test recordings with a stated per-test lifetime and ConsumeCursorSaturate
// are strictly consumed on serve in record order under the fallback and never
// kept for byte-identical repeats.
func TestPass1AbsentHeaderFallback_StatedLifetimeConsumeOnServe(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mk := func(name string, off time.Duration) *models.Mock {
		m := makeHTTPUnitMock(name, "GET", "http://api.local/v1/seq", map[string]string{"Host": "api.local", "X-Apm-Span": "1"}, "", models.LifetimePerTest, t0.Add(off))
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		m.TestModeInfo.LifetimeDerived = false
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		return m
	}
	db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk("s3", 3*time.Millisecond), mk("s1", time.Millisecond), mk("s2", 2*time.Millisecond)}, tolerate: true}
	var got []string
	for i := 0; i < 4; i++ {
		ok, n, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/seq", nethttp.Header{"Host": {"api.local"}}, nil, false, true)
		if !ok {
			n = "<miss>"
		}
		got = append(got, n)
	}
	want := []string{"s1", "s2", "s3", "<miss>"}
	if !slices.Equal(got, want) {
		t.Fatalf("served %v, want %v", got, want)
	}
}

// TestSortMocksByRecordOrder_ZeroTimestampsLastAndTransitive verifies that
// sortMocksByRecordOrder defines a transitive strict weak ordering with zero
// timestamps sorted strictly after all non-zero timestamps while preserving
// relative order among ties.
func TestSortMocksByRecordOrder_ZeroTimestampsLastAndTransitive(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mk := func(name string, ts time.Time) *models.Mock {
		return &models.Mock{Name: name, Spec: models.MockSpec{ReqTimestampMock: ts}}
	}
	input := []*models.Mock{
		mk("z1", time.Time{}),
		mk("t3", t0.Add(3*time.Millisecond)),
		mk("z2", time.Time{}),
		mk("t1", t0.Add(time.Millisecond)),
		mk("t2", t0.Add(2*time.Millisecond)),
	}
	sortMocksByRecordOrder(input)
	got := make([]string, len(input))
	for i, m := range input {
		got[i] = m.Name
	}
	want := []string{"t1", "t2", "t3", "z1", "z2"}
	if !slices.Equal(got, want) {
		t.Fatalf("sortMocksByRecordOrder = %v, want %v", got, want)
	}
}

type cursorPass1ToleratorDb struct {
	stubPass1ToleratorDb
	cursors map[string]int
}

func (c *cursorPass1ToleratorDb) MockCursorIndex(key string, n int) int {
	if n <= 0 {
		return -1
	}
	idx := c.cursors[key]
	if idx >= n {
		return n - 1
	}
	return idx
}

func (c *cursorPass1ToleratorDb) AdvanceMockCursor(key string, servedIdx, n int) {
	if c.cursors == nil {
		c.cursors = map[string]int{}
	}
	next := servedIdx + 1
	if next >= n {
		next = n - 1
	}
	c.cursors[key] = next
}

// TestPass1AbsentHeaderFallback_StatefulWorkerAdvancesCursor proves that
// explicit Mapping.Worker/Startup session survivors with ConsumeCursorSaturate
// advance through their own cursor group instead of sticking on the first mock.
func TestPass1AbsentHeaderFallback_StatefulWorkerAdvancesCursor(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	mk := func(name string, off time.Duration) *models.Mock {
		m := makeHTTPUnitMock(name, "GET", "http://api.local/v1/worker-poll", map[string]string{"Host": "api.local", "X-Apm-Span": "1"}, "", models.LifetimeSession, t0.Add(off))
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		return m
	}
	db := &cursorPass1ToleratorDb{
		stubPass1ToleratorDb: stubPass1ToleratorDb{
			session:       []*models.Mock{mk("w2", 2*time.Millisecond), mk("w1", time.Millisecond)},
			tolerate:      true,
			workerStartup: map[string]bool{"w1": true, "w2": true},
		},
	}
	var got []string
	for i := 0; i < 3; i++ {
		ok, n, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/worker-poll", nethttp.Header{"Host": {"api.local"}}, nil, false, true)
		if !ok {
			n = "<miss>"
		}
		got = append(got, n)
	}
	want := []string{"w1", "w2", "w2"}
	if !slices.Equal(got, want) {
		t.Fatalf("stateful worker sequence = %v, want %v", got, want)
	}
}

// TestPass1AbsentHeaderFallback_UnderscoreCredentialAndDiscriminatorSpellings
// proves that underscore spellings of credentials, API keys, signatures,
// protected headers, and presence discriminators are denied fail-closed by the
// Pass-1 fallback tier.
func TestPass1AbsentHeaderFallback_UnderscoreCredentialAndDiscriminatorSpellings(t *testing.T) {
	installPass1TestPolicy(t)
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	denied := []string{
		"api-key", "X-Api-Key", "X-Functions-Key", "X-Webhook-Sig",
		"api_key", "Api_key", "x_api_key", "x_functions_key", "app_key", "x_webhook_sig",
		"tenant_id", "api_version", "content_type",
		"X-Sign", "CB-ACCESS-SIGN", "X-Checksum", "X-Verify",
		"X-Mac", "X-Otp", "X-Access-Key-Id", "OK-ACCESS-PASSPHRASE", "X-Client-Cert-Chain",
	}
	for _, name := range denied {
		t.Run(name, func(t *testing.T) {
			mk := makeHTTPUnitMock("pt-"+name, "GET", "http://api.local/v1/items", map[string]string{"Host": "api.local", name: "v"}, "", models.LifetimePerTest, t0)
			db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}
			ok, _, _ := pass1FallbackUnitCall(t, db, "GET", "http://api.local/v1/items", nethttp.Header{"Host": {"api.local"}}, nil, false, false)
			if ok {
				t.Errorf("absent denied header %q was excused by the Pass-1 fallback", name)
			}
		})
	}
}
