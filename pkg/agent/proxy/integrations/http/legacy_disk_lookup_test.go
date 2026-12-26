package http

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type ruleASingleFutureMockDB struct {
	integrations.MockMemDb
	rec       *models.Mock
	windowAt  time.Time
	windowEnd time.Time
}

func (d *ruleASingleFutureMockDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if d.rec != nil {
		visit(d.rec.Name, func() (*models.Mock, error) { return d.rec, nil })
	}
	return true, nil
}

func (d *ruleASingleFutureMockDB) InTestWindow(time.Time) bool { return false }

func (d *ruleASingleFutureMockDB) InRecordedTestWindow(t time.Time) (bool, bool) {
	return !t.Before(d.windowAt) && !t.After(d.windowEnd), true
}

func (d *ruleASingleFutureMockDB) SameRecordedTestWindow(a, b time.Time) (bool, bool) {
	ia, _ := d.InRecordedTestWindow(a)
	ib, _ := d.InRecordedTestWindow(b)
	return ia && ib, true
}

func TestSelectOutsideRuleASecondLook_SingleFutureStatedPerTestDoesNotSelfDuplicateReceiptPool(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	rec := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-future-7",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     models.HTTPClient,
				"operation":                "GET",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097/settings/flag",
				Header:     map[string]string{"Host": "127.0.0.1:8097"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       "flag-on",
			},
			ReqTimestampMock: base.Add(7050 * time.Millisecond),
			ResTimestampMock: base.Add(7060 * time.Millisecond),
		},
	}
	rec.DeriveLifetime()

	db := &ruleASingleFutureMockDB{
		rec:       rec,
		windowAt:  base.Add(7000 * time.Millisecond),
		windowEnd: base.Add(7200 * time.Millisecond),
	}
	u, _ := url.Parse("http://127.0.0.1:8097/settings/flag")
	in := &req{
		method: http.MethodGet,
		url:    u,
		header: http.Header{"Host": {"127.0.0.1:8097"}},
	}
	h := &HTTP{Logger: zap.NewNop()}
	got := h.selectOutsideRuleASecondLook(
		context.Background(),
		in,
		destination{host: "127.0.0.1:8097"},
		db,
		strictNoise{},
		[]*models.Mock{rec},
		nil,
	)
	if got != nil {
		t.Fatalf("single unbegun stated-perTest mock must not bypass refusal via self-duplicated receiptPool, got %s", got.Name)
	}
}

type legacyDiskTestDB struct {
	integrations.MockMemDb
	mocks      []*models.Mock
	owners     map[string]string
	openTest   string
	perTest    []*models.Mock
	outside    bool
	beforeBoot bool
	claimed    map[string]bool
	spent      map[string]bool
}

func (d *legacyDiskTestDB) ExactServing() bool { return true }

func (d *legacyDiskTestDB) StatesLifetimes(models.Kind) bool { return false }

func (d *legacyDiskTestDB) GetSessionMocks() ([]*models.Mock, error) { return d.mocks, nil }

func (d *legacyDiskTestDB) UpdateUnFilteredMock(_, _ *models.Mock) bool { return true }

func (d *legacyDiskTestDB) MarkMockAsUsed(models.Mock) bool { return true }

func (d *legacyDiskTestDB) OutsideTestView() (bool, bool) { return d.outside, true }

func (d *legacyDiskTestDB) MarkCallRound() integrations.CallRound {
	return integrations.NewCallRound(1, nil)
}

func (d *legacyDiskTestDB) BeforeFirstTest() bool { return d.beforeBoot }

func (d *legacyDiskTestDB) OwnerOf(name string) (string, bool) {
	o, ok := d.owners[name]
	return o, ok
}

func (d *legacyDiskTestDB) OwnedByOpenTest(m *models.Mock) bool {
	if m == nil || d.openTest == "" {
		return false
	}
	return d.owners[m.Name] == d.openTest
}

func (d *legacyDiskTestDB) Spent(m *models.Mock) bool {
	return m != nil && d.spent[m.Name]
}

func (d *legacyDiskTestDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return d.perTest, nil
}

func (d *legacyDiskTestDB) RangeRecordedSetByKeys(_ integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.HTTP || len(keys) == 0 {
		return true, nil
	}
	want := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		want[k] = struct{}{}
	}
	for _, m := range d.mocks {
		if m == nil || m.Kind != models.HTTP {
			continue
		}
		matched := false
		for _, mk := range models.RequestKeys(m) {
			if _, ok := want[mk]; ok {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func (d *legacyDiskTestDB) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	if mk == nil || mk.Name == "" {
		return false, false, true
	}
	if d.claimed == nil {
		d.claimed = map[string]bool{}
	}
	if unusedOnly {
		if d.claimed[mk.Name] {
			return false, false, false
		}
		d.claimed[mk.Name] = true
		return true, true, false
	}
	d.claimed[mk.Name] = true
	return true, false, false
}

func makeLegacyDiskHTTPMock(name, method, host, path, body, respBody string, hdr map[string]string, ts time.Time) *models.Mock {
	h := map[string]string{"Host": host}
	for k, v := range hdr {
		h[k] = v
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      models.HTTPClient,
				"operation": method,
				"destAddr":  host,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + path,
				Header:     h,
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
	}
	m.DeriveLifetime()
	return m
}

func TestTryFindLegacyOrAppStartDiskMock_TwoHostsAndTwoPortsAllPhases(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := &HTTP{Logger: zap.NewNop()}

	destPairs := []struct {
		name  string
		hostA string
		hostB string
		path  string
	}{
		{name: "two_hosts", hostA: "orders:8080", hostB: "payments:8080", path: "/v1/config"},
		{name: "two_ports_localhost", hostA: "localhost:8081", hostB: "localhost:8082", path: "/health"},
	}
	phases := []struct {
		name        string
		outside     bool
		beforeFirst bool
		openTest    string
		allowOpen   bool
	}{
		{name: "app_start", outside: true, beforeFirst: true, allowOpen: false},
		{name: "gap", outside: true, beforeFirst: false, allowOpen: false},
		{name: "open_test", outside: false, beforeFirst: false, openTest: "tc-3", allowOpen: true},
	}

	call := func(t *testing.T, db *legacyDiskTestDB, host, path string, allowOpen bool) *models.Mock {
		t.Helper()
		u, err := url.Parse("http://" + host + path)
		if err != nil {
			t.Fatalf("parse url: %v", err)
		}
		in := &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{"Host": {host}},
		}
		got, err := h.tryFindLegacyOrAppStartDiskMock(context.Background(), db, in, destination{host: host}, httpExactDiskLookupOpts{
			allowInOpenTestLegacy: allowOpen,
		})
		if err != nil {
			t.Fatalf("tryFindLegacyOrAppStartDiskMock(%s): %v", host, err)
		}
		return got
	}

	for _, dp := range destPairs {
		for _, ph := range phases {
			t.Run(dp.name+"/"+ph.name, func(t *testing.T) {
				mA := makeLegacyDiskHTTPMock("mock-a", http.MethodGet, dp.hostA, dp.path, "", "ans-A", nil, base.Add(time.Second))
				mB := makeLegacyDiskHTTPMock("mock-b", http.MethodGet, dp.hostB, dp.path, "", "ans-B", nil, base.Add(2*time.Second))

				// Sequence A, B, A: third call (A) must repeat A, never B.
				dbABA := &legacyDiskTestDB{
					mocks:      []*models.Mock{mA, mB},
					owners:     map[string]string{"mock-a": "tc-1", "mock-b": "tc-2"},
					openTest:   ph.openTest,
					outside:    ph.outside,
					beforeBoot: ph.beforeFirst,
				}
				for i, tc := range []struct {
					host string
					want string
				}{
					{dp.hostA, "ans-A"},
					{dp.hostB, "ans-B"},
					{dp.hostA, "ans-A"},
				} {
					got := call(t, dbABA, tc.host, dp.path, ph.allowOpen)
					if got == nil || got.Spec.HTTPResp.Body != tc.want {
						t.Fatalf("ABA call #%d host=%s got=%v want=%s", i+1, tc.host, got, tc.want)
					}
				}

				// Sequence B, A: first call (B) must get B straight away, never A.
				dbBA := &legacyDiskTestDB{
					mocks:      []*models.Mock{mA, mB},
					owners:     map[string]string{"mock-a": "tc-1", "mock-b": "tc-2"},
					openTest:   ph.openTest,
					outside:    ph.outside,
					beforeBoot: ph.beforeFirst,
				}
				for i, tc := range []struct {
					host string
					want string
				}{
					{dp.hostB, "ans-B"},
					{dp.hostA, "ans-A"},
				} {
					got := call(t, dbBA, tc.host, dp.path, ph.allowOpen)
					if got == nil || got.Spec.HTTPResp.Body != tc.want {
						t.Fatalf("BA call #%d host=%s got=%v want=%s", i+1, tc.host, got, tc.want)
					}
				}

				// Unknown third host/port must miss (return nil so second look decides).
				if got := call(t, dbBA, "other:9999", dp.path, ph.allowOpen); got != nil {
					t.Fatalf("unknown host must miss exact disk lookup, got %s", got.Name)
				}
			})
		}
	}
}

func TestTryFindLegacyOrAppStartDiskMock_NoiseHeadersLoginAndOpenTestGuards(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := &HTTP{Logger: zap.NewNop()}

	t.Run("noise_header_excused_and_live_login_absent_from_rec_refused", func(t *testing.T) {
		m := makeLegacyDiskHTTPMock("m-cfg", http.MethodGet, "svc:8080", "/cfg", "", "cfg-ok",
			map[string]string{"X-Trace-Token": "old-trace"}, base.Add(time.Second))
		db := &legacyDiskTestDB{
			mocks:      []*models.Mock{m},
			outside:    true,
			beforeBoot: true,
		}
		u, _ := url.Parse("http://svc:8080/cfg")

		// Differing noise-marked header still matches.
		inNoise := &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{"Host": {"svc:8080"}, "X-Trace-Token": {"new-trace"}},
		}
		got, err := h.tryFindLegacyOrAppStartDiskMock(context.Background(), db, inNoise, destination{host: "svc:8080"}, httpExactDiskLookupOpts{
			headerNoise: map[string][]string{"X-Trace-Token": {}},
		})
		if err != nil || got == nil || got.Name != "m-cfg" {
			t.Fatalf("noise-marked header diff must hit, got=%v err=%v", got, err)
		}

		// Live Authorization absent from recording must be refused.
		inAuth := &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{"Host": {"svc:8080"}, "X-Trace-Token": {"old-trace"}, "Authorization": {"Bearer secret-bob"}},
		}
		gotAuth, err := h.tryFindLegacyOrAppStartDiskMock(context.Background(), db, inAuth, destination{host: "svc:8080"}, httpExactDiskLookupOpts{
			headerNoise: map[string][]string{"X-Trace-Token": {}},
		})
		if err != nil || gotAuth != nil {
			t.Fatalf("live Authorization missing from recording must refuse, got=%v err=%v", gotAuth, err)
		}
	})

	t.Run("open_test_person_diff_and_unused_own_write_refused", func(t *testing.T) {
		mAlice := makeLegacyDiskHTTPMock("own-alice", http.MethodGet, "svc:8080", "/users/alice", "", "alice-data", nil, base.Add(time.Second))
		mBob := makeLegacyDiskHTTPMock("other-bob", http.MethodGet, "svc:8080", "/users/bob", "", "bob-data", nil, base.Add(2*time.Second))
		mOwnWrite := makeLegacyDiskHTTPMock("own-tx-100", http.MethodPost, "svc:8080", "/transfer", `{"amount":100}`, "tx-100", nil, base.Add(3*time.Second))
		mOtherWrite := makeLegacyDiskHTTPMock("other-tx-200", http.MethodPost, "svc:8080", "/transfer", `{"amount":200}`, "tx-200", nil, base.Add(4*time.Second))

		db := &legacyDiskTestDB{
			mocks:    []*models.Mock{mAlice, mBob, mOwnWrite, mOtherWrite},
			owners:   map[string]string{"own-alice": "tc-3", "other-bob": "tc-5", "own-tx-100": "tc-3", "other-tx-200": "tc-5"},
			openTest: "tc-3",
			perTest:  []*models.Mock{mAlice, mOwnWrite},
			outside:  false,
		}

		// Open test tc-3 owns /users/alice and asks /users/bob -> person diff must refuse.
		uBob, _ := url.Parse("http://svc:8080/users/bob")
		inBob := &req{method: http.MethodGet, url: uBob, header: http.Header{"Host": {"svc:8080"}}}
		if got, err := h.tryFindLegacyOrAppStartDiskMock(context.Background(), db, inBob, destination{host: "svc:8080"}, httpExactDiskLookupOpts{
			allowInOpenTestLegacy: true,
			diag:                  &matchDiag{closest: mAlice},
		}); err != nil || got != nil {
			t.Fatalf("open-test person diff must refuse another test's mock, got=%v err=%v", got, err)
		}

		// Open test tc-3 still holds unused own POST /transfer (100), live sends 200 -> must refuse tc-5's write.
		uTx, _ := url.Parse("http://svc:8080/transfer")
		inTx := &req{method: http.MethodPost, url: uTx, header: http.Header{"Host": {"svc:8080"}}, body: []byte(`{"amount":200}`)}
		if got, err := h.tryFindLegacyOrAppStartDiskMock(context.Background(), db, inTx, destination{host: "svc:8080"}, httpExactDiskLookupOpts{
			allowInOpenTestLegacy: true,
		}); err != nil || got != nil {
			t.Fatalf("open-test unused own write must refuse stealing another test's write, got=%v err=%v", got, err)
		}
	})

	t.Run("declared_variable_open_at_stop_and_expect_continue_excluded", func(t *testing.T) {
		mVar := makeLegacyDiskHTTPMock("m-var", http.MethodGet, "svc:8080", "/item", "", "v", nil, base.Add(time.Second))
		mVar.Spec.Variables = models.MockVariables{"id": {}}
		mOpen := makeLegacyDiskHTTPMock("m-open", http.MethodGet, "svc:8080", "/item", "", "o", nil, base.Add(2*time.Second))
		mOpen.Spec.Fault = &models.Fault{OpenAtStop: true}
		mExp := makeLegacyDiskHTTPMock("m-exp", http.MethodGet, "svc:8080", "/item", "", "e", nil, base.Add(3*time.Second))
		mExp.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"

		db := &legacyDiskTestDB{
			mocks:      []*models.Mock{mVar, mOpen, mExp},
			outside:    true,
			beforeBoot: true,
		}
		u, _ := url.Parse("http://svc:8080/item")
		in := &req{method: http.MethodGet, url: u, header: http.Header{"Host": {"svc:8080"}}}
		if got, err := h.tryFindLegacyOrAppStartDiskMock(context.Background(), db, in, destination{host: "svc:8080"}, httpExactDiskLookupOpts{}); err != nil || got != nil {
			t.Fatalf("variable/open-at-stop/expect-continue candidates must be skipped, got=%v err=%v", got, err)
		}
	})
}
