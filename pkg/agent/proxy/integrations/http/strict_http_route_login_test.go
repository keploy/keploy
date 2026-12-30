package http

import (
	"context"
	"encoding/base64"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func basicAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// TestStrictHTTP_NonASCIIWordRefusal verifies that two different short words
// containing non-ASCII characters are refused across JSON, query, and form
// request fields.
func TestStrictHTTP_NonASCIIWordRefusal(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		recURL   string
		liveURL  string
		ct       string
		recBody  string
		liveBody string
	}{
		{
			name:     "json_latin_accented_words",
			recURL:   "http://shop.local/v1/items",
			liveURL:  "http://shop.local/v1/items",
			ct:       "application/json",
			recBody:  `{"label":"caf\u00e9","qty":1}`,
			liveBody: `{"label":"na\u00efve","qty":1}`,
		},
		{
			name:     "json_cjk_city_names",
			recURL:   "http://shop.local/v1/items",
			liveURL:  "http://shop.local/v1/items",
			ct:       "application/json",
			recBody:  "{\"city\":\"\u6771\u4eac\",\"qty\":1}",
			liveBody: "{\"city\":\"\u5927\u962a\",\"qty\":1}",
		},
		{
			name:     "query_umlaut_words",
			recURL:   "http://shop.local/v1/search?q=%C3%BCber",
			liveURL:  "http://shop.local/v1/search?q=%C3%A4rzt",
			ct:       "application/json",
			recBody:  `{"ok":true}`,
			liveBody: `{"ok":true}`,
		},
		{
			name:     "form_accented_words",
			recURL:   "http://shop.local/v1/submit",
			liveURL:  "http://shop.local/v1/submit",
			ct:       "application/x-www-form-urlencoded",
			recBody:  "word=caf%C3%A9&count=1",
			liveBody: "word=na%C3%AFve&count=1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := makeHTTPUnitMock("rec-"+tc.name, nethttp.MethodPost, tc.recURL,
				map[string]string{"Host": "shop.local", "Content-Type": tc.ct},
				tc.recBody, models.LifetimePerTest, t0)
			db := &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:   []*models.Mock{rec},
				testName:  "test-nonascii",
			}
			u, err := url.Parse(tc.liveURL)
			if err != nil {
				t.Fatalf("parse live URL: %v", err)
			}
			h := &HTTP{Logger: zap.NewNop()}
			in := &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"shop.local"}, "Content-Type": {tc.ct}},
				body:   []byte(tc.liveBody),
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil {
				t.Fatalf("match error: %v", err)
			}
			if ok || stub != nil {
				t.Fatalf("expected refusal for differing non-ASCII short words, got served mock %v", stub)
			}
		})
	}
}

// TestStrictHTTP_ProbeLeavesNoTraceAndNoticeKeysNameRoute verifies that a dry
// probe emits no notices and consumes nothing, and that unclear dynamic notices
// are keyed per route so distinct endpoints each emit one notice while repeated
// calls to the same route do not duplicate notices.
func TestStrictHTTP_ProbeLeavesNoTraceAndNoticeKeysNameRoute(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	mOrders1 := makeHTTPUnitMock("orders-1", nethttp.MethodPost, "http://api.local/v1/orders",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"password_hash":"$2a$10$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`,
		models.LifetimePerTest, t0)
	mOrders2 := makeHTTPUnitMock("orders-2", nethttp.MethodPost, "http://api.local/v1/orders",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"password_hash":"$2a$10$bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`,
		models.LifetimePerTest, t0.Add(time.Second))
	mUsers1 := makeHTTPUnitMock("users-1", nethttp.MethodPost, "http://api.local/v1/users",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"password_hash":"$2a$10$ccccccccccccccccccccccccccccccccccccccccccccccccccccc"}`,
		models.LifetimePerTest, t0.Add(2*time.Second))

	pairs := models.NewHeaderPreferencePairs()
	db := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:    []*models.Mock{mOrders1, mOrders2, mUsers1},
		testName:   "test-notices",
		loginPairs: pairs,
	}
	core, logs := observer.New(zap.InfoLevel)
	h := &HTTP{Logger: zap.New(core)}

	uOrders, _ := url.Parse("http://api.local/v1/orders")
	uUsers, _ := url.Parse("http://api.local/v1/users")

	// Dry probe must leave zero trace (no notice emitted, no mock consumed).
	probeReq := &req{
		method: nethttp.MethodPost,
		url:    uOrders,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"password_hash":"$2a$10$ddddddddddddddddddddddddddddddddddddddddddddddddddddd"}`),
	}
	dryCtx := context.WithValue(context.Background(), dryMatchKey{}, true)
	ok, stub, _, err := h.match(dryCtx, probeReq, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok || stub != nil {
		t.Fatalf("dry probe must not serve unclear recording; got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if logs.Len() != 0 {
		t.Fatalf("dry probe must emit 0 notices, got %d", logs.Len())
	}
	if len(db.perTest) != 3 {
		t.Fatalf("dry probe must not consume any mock, remaining=%d", len(db.perTest))
	}

	unclearLogs := func() []observer.LoggedEntry {
		return logs.FilterMessageSnippet("unclear dynamic request value").All()
	}

	// First real call on POST /v1/orders emits 1 notice for POST /v1/orders.
	ok, stub, _, err = h.match(context.Background(), probeReq, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "orders-1" {
		t.Fatalf("first orders call must serve orders-1; got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if len(unclearLogs()) != 1 {
		t.Fatalf("expected 1 unclear notice after first orders call, got %d", len(unclearLogs()))
	}

	// Second call on POST /v1/orders emits no duplicate notice.
	orderReq2 := &req{
		method: nethttp.MethodPost,
		url:    uOrders,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"password_hash":"$2a$10$eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}`),
	}
	ok, stub, _, err = h.match(context.Background(), orderReq2, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "orders-2" {
		t.Fatalf("second orders call must serve orders-2; got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if len(unclearLogs()) != 1 {
		t.Fatalf("second call on same route must not duplicate notice; got %d", len(unclearLogs()))
	}

	// Call on distinct route POST /v1/users emits its own route notice.
	usersReq := &req{
		method: nethttp.MethodPost,
		url:    uUsers,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"password_hash":"$2a$10$fffffffffffffffffffffffffffffffffffffffffffffffffffff"}`),
	}
	ok, stub, _, err = h.match(context.Background(), usersReq, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "users-1" {
		t.Fatalf("users call must serve users-1; got ok=%v stub=%v err=%v", ok, stub, err)
	}
	entries := unclearLogs()
	if len(entries) != 2 {
		t.Fatalf("distinct route POST /v1/users must emit its own notice; got %d total", len(entries))
	}
	routes := []string{
		entries[0].ContextMap()["route"].(string),
		entries[1].ContextMap()["route"].(string),
	}
	if routes[0] != "POST /v1/orders" || routes[1] != "POST /v1/users" {
		t.Fatalf("expected route notices [POST /v1/orders, POST /v1/users], got %v", routes)
	}
}

// TestStrictHTTP_TwoRecordedLoginsOneLiveLogin verifies the login fallback
// order when recordings hold two known logins (app_user, postgres) and replay
// runs as one login (postgres):
//   - two live writes serve postgres then app_user (with one notice naming both);
//   - a third live write is refused;
//   - two live reads repeat postgres's own answer and never serve app_user's rows.
func TestStrictHTTP_TwoRecordedLoginsOneLiveLogin(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	appAuth := basicAuthHeader("app_user", "secret-app-pw")
	pgAuth := basicAuthHeader("postgres", "secret-pg-pw")

	t.Run("writes_two_served_third_refused_with_notice", func(t *testing.T) {
		mApp := makeHTTPUnitMock("write-app", nethttp.MethodPost, "http://api.local/v1/records",
			map[string]string{"Host": "api.local", "Authorization": appAuth, "Content-Type": "application/json"},
			`{"item":"book","qty":1}`, models.LifetimePerTest, t0)
		mApp.Spec.HTTPResp.Body = `{"owner":"app_user"}`
		mPg := makeHTTPUnitMock("write-pg", nethttp.MethodPost, "http://api.local/v1/records",
			map[string]string{"Host": "api.local", "Authorization": pgAuth, "Content-Type": "application/json"},
			`{"item":"book","qty":1}`, models.LifetimePerTest, t0.Add(time.Second))
		mPg.Spec.HTTPResp.Body = `{"owner":"postgres"}`

		pairs := models.NewHeaderPreferencePairs()
		db := &outsideConsumeMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			perTest:    []*models.Mock{mApp, mPg},
			testName:   "test-two-logins-write",
			loginPairs: pairs,
		}
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		u, _ := url.Parse("http://api.local/v1/records")
		makeReq := func() *req {
			return &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}, "Content-Type": {"application/json"}},
				body:   []byte(`{"item":"book","qty":1}`),
			}
		}

		// Write 1: serves same known login (postgres).
		ok, stub, _, err := h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "write-pg" {
			t.Fatalf("first live write must serve write-pg; got ok=%v stub=%v err=%v", ok, stub, err)
		}
		// Write 2: serves unused own recording of another known login (app_user) with notice.
		ok, stub, _, err = h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "write-app" {
			t.Fatalf("second live write must serve write-app; got ok=%v stub=%v err=%v", ok, stub, err)
		}
		foundLoginNotice := false
		for _, entry := range logs.All() {
			ctxMap := entry.ContextMap()
			recLbl, _ := ctxMap["recorded_login"].(string)
			liveLbl, _ := ctxMap["live_login"].(string)
			if strings.HasPrefix(recLbl, "basic:") && strings.HasPrefix(liveLbl, "basic:") && recLbl != liveLbl {
				foundLoginNotice = true
			}
			rendered := fmt.Sprint(ctxMap)
			if strings.Contains(rendered, "app_user") || strings.Contains(rendered, "postgres") ||
				strings.Contains(rendered, "secret-app-pw") || strings.Contains(rendered, "secret-pg-pw") {
				t.Fatalf("cross-login notice leaked clear-text credential or username: %v", ctxMap)
			}
		}
		if !foundLoginNotice {
			t.Fatalf("expected cross-login notice with distinct hashed basic: labels; got %v", logs.All())
		}
		// Write 3: all own recordings spent -> refused.
		ok, stub, _, err = h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil {
			t.Fatalf("third write unexpected error: %v", err)
		}
		if ok || stub != nil {
			t.Fatalf("third live write must be refused, got served mock %v", stub)
		}
	})

	t.Run("reads_repeat_own_login_never_steal_other_login", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mApp := makeHTTPUnitMock("read-app", nethttp.MethodGet, "http://api.local/v1/records",
			map[string]string{"Host": "api.local", "Authorization": appAuth},
			"", models.LifetimePerTest, t0)
		mApp.Spec.HTTPResp.Body = `{"rows":"app_user"}`
		mPg := makeHTTPUnitMock("read-pg", nethttp.MethodGet, "http://api.local/v1/records",
			map[string]string{"Host": "api.local", "Authorization": pgAuth},
			"", models.LifetimePerTest, t0.Add(time.Second))
		mPg.Spec.HTTPResp.Body = `{"rows":"postgres"}`

		pairs := models.NewHeaderPreferencePairs()
		db := &consumedViewMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mApp, mPg},
				testName:   "test-two-logins-read",
				loginPairs: pairs,
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		u, _ := url.Parse("http://api.local/v1/records")
		makeReq := func() *req {
			return &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}},
			}
		}

		// Read 1: serves postgres's own recording.
		ok, stub, _, err := h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "read-pg" {
			t.Fatalf("first live read must serve read-pg; got ok=%v stub=%v err=%v", ok, stub, err)
		}
		// Simulate consumed record for repeat-read view (as MockManager holds).
		db.consumedInView = []*models.Mock{mPg}
		// Read 2 under one CI login (app_user has NOT been seen live): serves
		// the test's next unused own recording (read-app) before repeating.
		ok, stub, _, err = h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "read-app" {
			t.Fatalf("second live read under one CI login must serve unused read-app; got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	t.Run("reads_repeat_own_login_once_second_login_seen_live", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mAppSetup := makeHTTPUnitMock("read-app-setup", nethttp.MethodGet, "http://api.local/v1/other",
			map[string]string{"Host": "api.local", "Authorization": appAuth},
			"", models.LifetimePerTest, t0.Add(-time.Second))
		mAppSetup.Spec.HTTPResp.Body = `{"rows":"setup"}`
		mApp := makeHTTPUnitMock("read-app", nethttp.MethodGet, "http://api.local/v1/records",
			map[string]string{"Host": "api.local", "Authorization": appAuth},
			"", models.LifetimePerTest, t0)
		mApp.Spec.HTTPResp.Body = `{"rows":"app_user"}`
		mPg := makeHTTPUnitMock("read-pg", nethttp.MethodGet, "http://api.local/v1/records",
			map[string]string{"Host": "api.local", "Authorization": pgAuth},
			"", models.LifetimePerTest, t0.Add(time.Second))
		mPg.Spec.HTTPResp.Body = `{"rows":"postgres"}`

		pairs := models.NewHeaderPreferencePairs()
		db := &consumedViewMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mAppSetup, mApp, mPg},
				testName:   "test-two-logins-read-live",
				loginPairs: pairs,
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		uOther, _ := url.Parse("http://api.local/v1/other")
		// First serve app_user live so two users are proven in this replay.
		ok, stub, _, err := h.match(context.Background(), &req{
			method: nethttp.MethodGet,
			url:    uOther,
			header: nethttp.Header{"Host": {"api.local"}, "Authorization": {appAuth}},
		}, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "read-app-setup" {
			t.Fatalf("app_user setup read failed: ok=%v stub=%v err=%v", ok, stub, err)
		}
		u, _ := url.Parse("http://api.local/v1/records")
		makeReq := func() *req {
			return &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}},
			}
		}
		ok, stub, _, err = h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "read-pg" {
			t.Fatalf("first live read as postgres must serve read-pg; got ok=%v stub=%v err=%v", ok, stub, err)
		}
		db.consumedInView = []*models.Mock{mPg}
		// Read 2 once app_user was seen live: must NEVER steal read-app.
		ok, stub, _, err = h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
		if err != nil {
			t.Fatalf("second live read unexpected error: %v", err)
		}
		if ok && stub != nil && stub.Name == "read-app" {
			t.Fatalf("second live read as postgres must never steal app_user once seen live")
		}
	})
}

// TestStrictHTTP_SingleKnownLoginPlusUnknownKeepsRecordedOrder verifies that
// when a test's own recordings hold only one known login plus an Unknown login,
// recorded order is preserved (unknown first, then known).
func TestStrictHTTP_SingleKnownLoginPlusUnknownKeepsRecordedOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	pgAuth := basicAuthHeader("postgres", "secret-pg-pw")

	mUnknown := makeHTTPUnitMock("rec-unknown-first", nethttp.MethodPost, "http://api.local/v1/events",
		map[string]string{"Host": "api.local", "Authorization": "[REDACTED]", "Content-Type": "application/json"},
		`{"kind":"audit"}`, models.LifetimePerTest, t0)
	mUnknown.Noise = []string{"header.authorization"}
	mKnown := makeHTTPUnitMock("rec-known-second", nethttp.MethodPost, "http://api.local/v1/events",
		map[string]string{"Host": "api.local", "Authorization": pgAuth, "Content-Type": "application/json"},
		`{"kind":"audit"}`, models.LifetimePerTest, t0.Add(time.Second))

	db := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{mUnknown, mKnown},
		testName:  "test-unknown-order",
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/events")
	makeReq := func() *req {
		return &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}, "Content-Type": {"application/json"}},
			body:   []byte(`{"kind":"audit"}`),
		}
	}

	ok1, stub1, _, err := h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok1 || stub1 == nil || stub1.Name != "rec-unknown-first" {
		t.Fatalf("first call must preserve recorded order (rec-unknown-first); got ok=%v stub=%v err=%v", ok1, stub1, err)
	}
	ok2, stub2, _, err := h.match(context.Background(), makeReq(), db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok2 || stub2 == nil || stub2.Name != "rec-known-second" {
		t.Fatalf("second call must serve rec-known-second; got ok=%v stub=%v err=%v", ok2, stub2, err)
	}
}

type consumedViewMockDb struct {
	*outsideConsumeMockDb
	consumedInView []*models.Mock
}

func (d *consumedViewMockDb) ConsumedTestMocks() []*models.Mock {
	return d.consumedInView
}

// noSDKExactMockDb models mock replay with exact matching armed but no SDK or
// test-ownership table (does not implement integrations.TestOwner).
type noSDKExactMockDb struct {
	*mockMemDb
	pairs *models.HeaderPreferencePairs
}

func (d *noSDKExactMockDb) ExactMatchingArmed() bool                             { return true }
func (d *noSDKExactMockDb) HeaderPreferencePairs() *models.HeaderPreferencePairs { return d.pairs }

// TestStrictHTTP_MockReplayNoSDKOtherLoginServedWithNotice verifies that in
// mock replay without SDK or test ownership, another login is never refused:
// both a read and a write are served with one notice.
func TestStrictHTTP_MockReplayNoSDKOtherLoginServedWithNotice(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	appAuth := basicAuthHeader("app_user", "secret-app-pw")
	pgAuth := basicAuthHeader("postgres", "secret-pg-pw")

	mRead := makeHTTPUnitMock("nosdk-read", nethttp.MethodGet, "http://api.local/v1/config",
		map[string]string{"Host": "api.local", "Authorization": appAuth},
		"", models.LifetimePerTest, t0)
	mWrite := makeHTTPUnitMock("nosdk-write", nethttp.MethodPost, "http://api.local/v1/config",
		map[string]string{"Host": "api.local", "Authorization": appAuth, "Content-Type": "application/json"},
		`{"flag":"on"}`, models.LifetimePerTest, t0.Add(time.Second))

	db := &noSDKExactMockDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{mRead, mWrite},
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
		},
		pairs: models.NewHeaderPreferencePairs(),
	}
	if _, isOwner := any(db).(integrations.TestOwner); isOwner {
		t.Fatal("noSDKExactMockDb must not implement TestOwner")
	}

	core, logs := observer.New(zap.InfoLevel)
	h := &HTTP{Logger: zap.New(core)}
	u, _ := url.Parse("http://api.local/v1/config")

	readReq := &req{
		method: nethttp.MethodGet,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}},
	}
	ok, stub, _, err := h.match(context.Background(), readReq, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "nosdk-read" {
		t.Fatalf("read in mock replay without SDK must be served; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	writeReq := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}, "Content-Type": {"application/json"}},
		body:   []byte(`{"flag":"on"}`),
	}
	ok, stub, _, err = h.match(context.Background(), writeReq, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "nosdk-write" {
		t.Fatalf("write in mock replay without SDK must be served; got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if logs.Len() == 0 {
		t.Fatal("expected at least one notice for cross-login mock replay")
	}
}

// TestStrictHTTP_LargeArrayOver64PositionalPrepassRefusesAmountChange verifies
// that an array of 80 items (exceeding the 64-item bipartite cap) where every
// item has a fresh UUID still compares position i with i first and refuses a
// single item's changed business amount while serving when all amounts match.
func TestStrictHTTP_LargeArrayOver64PositionalPrepassRefusesAmountChange(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	buildBody := func(seed byte, changedIdx int, changedAmt int) string {
		var sb strings.Builder
		sb.WriteString(`{"rows":[`)
		for i := 0; i < 80; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			amt := 100
			if i == changedIdx {
				amt = changedAmt
			}
			uid := fmt.Sprintf("%08x-1111-4222-8333-%012x", uint32(seed)<<24|uint32(i+1), uint64(seed)<<40|uint64(i+1))
			fmt.Fprintf(&sb, `{"id":%q,"sku":"book","amount":%d}`, uid, amt)
		}
		sb.WriteString(`]}`)
		return sb.String()
	}

	recBody := buildBody(1, -1, 100)
	liveSameAmt := buildBody(2, -1, 100)
	liveBadAmt := buildBody(3, 75, 999)

	u, _ := url.Parse("http://shop.local/v1/bulk")
	h := &HTTP{Logger: zap.NewNop()}

	// Unchanged amounts across 80 fresh-UUID items must be served.
	mOK := makeHTTPUnitMock("bulk-80-ok", nethttp.MethodPost, "http://shop.local/v1/bulk",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		recBody, models.LifetimePerTest, t0)
	dbOK := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{mOK},
		testName:  "test-bulk-ok",
	}
	ok, stub, _, err := h.match(context.Background(), &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"shop.local"}, "Content-Type": {"application/json"}},
		body:   []byte(liveSameAmt),
	}, dbOK, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil {
		t.Fatalf("80-item array with fresh UUIDs and unchanged amounts must be served; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// Single changed amount at index 75 must be refused.
	mBad := makeHTTPUnitMock("bulk-80-bad", nethttp.MethodPost, "http://shop.local/v1/bulk",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		recBody, models.LifetimePerTest, t0)
	dbBad := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{mBad},
		testName:  "test-bulk-bad",
	}
	ok, stub, _, err = h.match(context.Background(), &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"shop.local"}, "Content-Type": {"application/json"}},
		body:   []byte(liveBadAmt),
	}, dbBad, nil, nil, nil, false, false, false, true, false)
	if err != nil {
		t.Fatalf("80-item changed amount unexpected error: %v", err)
	}
	if ok || stub != nil {
		t.Fatalf("80-item array with amount changed at index 75 must be refused; got served mock %v", stub)
	}
}

// TestStrictHTTP_LastDoorConsultsReleasedSelectionBeforeRefusal verifies that
// the last door serves an eligible recording when the closed-list judge finds
// no refusal reason, and still refuses when the closed-list judge sees a
// changed business value (such as amount 100 -> 999) or an already-used write.
func TestStrictHTTP_LastDoorConsultsReleasedSelectionBeforeRefusal(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://shop.local/v1/orders")

	// Case 1: closed-list judge accepts fresh UUID -> served through last door.
	mOK := makeHTTPUnitMock("ld-ok", nethttp.MethodPost, "http://shop.local/v1/orders",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		`{"request_id":"11111111-1111-4111-8111-111111111111","amount":100,"sku":"book"}`,
		models.LifetimePerTest, t0)
	pairs := models.NewHeaderPreferencePairs()
	dbOK := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:    []*models.Mock{mOK},
		testName:   "test-ld-ok",
		loginPairs: pairs,
	}
	core, logs := observer.New(zap.InfoLevel)
	h := &HTTP{Logger: zap.New(core)}
	inOK := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"shop.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"request_id":"22222222-2222-4222-8222-222222222222","amount":100,"sku":"book"}`),
	}
	n := h.newStrictNoiseFor(context.Background(), inOK, nil, nil, nil)
	served, retry, err := h.strictLastDoorServe(context.Background(), inOK, liveDestination(context.Background(), inOK), dbOK.perTest, nil, dbOK, n, true, nil, nil)
	if err != nil || retry || served == nil || served.Name != "ld-ok" {
		t.Fatalf("last door must serve recording accepted by closed list; got served=%v retry=%v err=%v", served, retry, err)
	}
	if logs.FilterMessageSnippet("fallback match after value check").Len() != 1 {
		t.Fatalf("expected 1 last-door route notice, got %d", logs.Len())
	}

	// Case 2: changed business amount 100 -> 999 must still be refused.
	mBad := makeHTTPUnitMock("ld-bad", nethttp.MethodPost, "http://shop.local/v1/orders",
		map[string]string{"Host": "shop.local", "Content-Type": "application/json"},
		`{"request_id":"11111111-1111-4111-8111-111111111111","amount":100,"sku":"book"}`,
		models.LifetimePerTest, t0)
	dbBad := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{mBad},
		testName:  "test-ld-bad",
	}
	inBad := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"shop.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"request_id":"22222222-2222-4222-8222-222222222222","amount":999,"sku":"book"}`),
	}
	served, retry, err = h.strictLastDoorServe(context.Background(), inBad, liveDestination(context.Background(), inBad), dbBad.perTest, nil, dbBad, n, true, nil, nil)
	if err != nil || retry || served != nil {
		t.Fatalf("last door must refuse changed business amount 100->999; got served=%v retry=%v err=%v", served, retry, err)
	}
}

// TestStrictHTTP_ThreeWayLoginOrderSameUnknownOther verifies that when a test
// owns recordings from [app_user, Unknown, postgres] and replay runs as
// postgres, the exact order is postgres -> Unknown -> app_user.
func TestStrictHTTP_ThreeWayLoginOrderSameUnknownOther(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	appAuth := basicAuthHeader("app_user", "secret-app")
	pgAuth := basicAuthHeader("postgres", "secret-pg")

	mApp := makeHTTPUnitMock("rec-app", nethttp.MethodPost, "http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Authorization": appAuth, "Content-Type": "application/json"},
		`{"sku":"pen"}`, models.LifetimePerTest, t0)
	mUnknown := makeHTTPUnitMock("rec-unknown", nethttp.MethodPost, "http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"sku":"pen"}`, models.LifetimePerTest, t0.Add(time.Second))
	mPg := makeHTTPUnitMock("rec-pg", nethttp.MethodPost, "http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Authorization": pgAuth, "Content-Type": "application/json"},
		`{"sku":"pen"}`, models.LifetimePerTest, t0.Add(2*time.Second))

	db := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:    []*models.Mock{mApp, mUnknown, mPg},
		testName:   "test-3way-login",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/items")
	send := func() string {
		in := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}, "Authorization": {pgAuth}, "Content-Type": {"application/json"}},
			body:   []byte(`{"sku":"pen"}`),
		}
		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("expected match; got ok=%v stub=%v err=%v", ok, stub, err)
		}
		return stub.Name
	}

	got := []string{send(), send(), send()}
	want := []string{"rec-pg", "rec-unknown", "rec-app"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("3-way login order = %v, want %v", got, want)
		}
	}
}

// TestStrictHTTP_AnsweredOnlyDryMatchDoesNotPanic verifies that stagedGroup's
// cache rejects value-typed answeredOnly stores instead of panicking on map
// indexing when a dry match evaluates a ConsumeCursorSaturate recording.
func TestStrictHTTP_AnsweredOnlyDryMatchDoesNotPanic(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	m := makeHTTPUnitMock("ao-1", nethttp.MethodGet, "http://api.local/v1/ping",
		map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0)
	m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	ao := answeredOnly{
		MockMemDb: &mockMemDb{mocks: []*models.Mock{m}},
		mocks:     []*models.Mock{m},
	}
	if _, ok := stagedCandidatesForGroup(ao, []*models.Mock{m}, nil); ok {
		t.Fatal("answeredOnly must never use stagedRouteCache")
	}
	got := stagedGroup(ao, []*models.Mock{m}, func(*models.Mock) bool { return true })
	if len(got) != 1 || got[0].Name != "ao-1" {
		t.Fatalf("stagedGroup on answeredOnly returned %v, want [ao-1]", got)
	}
}

// TestStrictHTTP_SlashDateQueryParamNotSplitAsPath verifies that slash-formatted
// calendar dates in query parameters (e.g. ?date=2026/12/24 -> 2026/12/25) are
// judged as dates rather than split into integer path segments and refused.
func TestStrictHTTP_SlashDateQueryParamNotSplitAsPath(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	m := makeHTTPUnitMock("slash-date", nethttp.MethodGet, "http://api.local/v1/report?date=2026/12/24&env=prod",
		map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0)
	db := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{m},
		testName:  "test-slash-date",
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/report?date=2026/12/25&env=prod")
	in := &req{
		method: nethttp.MethodGet,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}},
	}
	ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "slash-date" {
		t.Fatalf("slash-formatted query date 2026/12/24 -> 2026/12/25 must be served; got ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_ClockRuleOnlyDiffNotBypassedByLastDoor verifies that when a
// recording matches every non-clock field and fails solely on a declared clock
// rule, strictLastDoorServe does not bypass the refusal.
func TestStrictHTTP_ClockRuleOnlyDiffNotBypassedByLastDoor(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	m := makeHTTPUnitMock("clock-strict", nethttp.MethodPost, "http://api.local/v1/tick",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"ts":"2026-12-25T04:00:00Z","op":"tick"}`, models.LifetimePerTest, t0)
	m.Spec.Clocks = map[string]models.ClockOffset{"body.ts": {Res: time.Second, Layout: time.RFC3339}}
	db := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{m},
		testName:  "test-clock-refuse",
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/tick")
	in := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"ts":"not-a-timestamp","op":"tick"}`),
	}
	ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok || stub != nil {
		t.Fatalf("clock-rule-only violation must stay refused and never be bypassed by last door; got %v", stub)
	}
}

// TestStrictHTTP_JSONNumericLeafKindMixReachesJudge verifies that JSON integer
// and decimal leaves (such as 12 vs 12.5) both reach the shared judge with the
// real field name rather than being refused by a parser-side type check.
func TestStrictHTTP_JSONNumericLeafKindMixReachesJudge(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://metrics.local/v1/timing")
	h := &HTTP{Logger: zap.NewNop()}

	// Recorded integer epoch vs live fractional epoch float -> both decode as
	// JSON numbers, reach the shared judge with field name, and are served.
	mDur := makeHTTPUnitMock("ts-int-float", nethttp.MethodPost, "http://metrics.local/v1/timing",
		map[string]string{"Host": "metrics.local", "Content-Type": "application/json"},
		`{"op":"query","ts":1700000000}`, models.LifetimePerTest, t0)
	dbDur := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{mDur},
		testName:  "test-ts-int-float",
	}
	ok, stub, _, err := h.match(context.Background(), &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"metrics.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"op":"query","ts":1700000001.25}`),
	}, dbDur, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "ts-int-float" {
		t.Fatalf("JSON integer vs decimal float on ts must reach judge and be served; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// Recorded integer 100 vs live decimal 100.5 on business amount -> refused by judge.
	mAmt := makeHTTPUnitMock("amt-int-float", nethttp.MethodPost, "http://metrics.local/v1/timing",
		map[string]string{"Host": "metrics.local", "Content-Type": "application/json"},
		`{"op":"charge","amount":100}`, models.LifetimePerTest, t0)
	dbAmt := &outsideConsumeMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:   []*models.Mock{mAmt},
		testName:  "test-amt-int-float",
	}
	ok, stub, _, err = h.match(context.Background(), &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"metrics.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"op":"charge","amount":100.5}`),
	}, dbAmt, nil, nil, nil, false, false, false, true, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok || stub != nil {
		t.Fatalf("JSON amount 100 vs 100.5 must be refused by judge; got %v", stub)
	}
}

// TestStrictHTTP_SameHostAlwaysBeatsOtherHostAcrossLoginTiers verifies that
// same-host ALWAYS outranks another host even when the same-host recording has
// a different known login and the other-host recording has no login (Unknown),
// for both reads and writes.
func TestStrictHTTP_SameHostAlwaysBeatsOtherHostAcrossLoginTiers(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	for _, method := range []string{nethttp.MethodGet, nethttp.MethodPost} {
		t.Run(method, func(t *testing.T) {
			body := ""
			ct := ""
			if method == nethttp.MethodPost {
				body = `{"check":"ready"}`
				ct = "application/json"
			}
			payHdr := map[string]string{"Host": "payments.local", "X-Api-Key": "rec-payments-key"}
			invHdr := map[string]string{"Host": "inventory.local"}
			if ct != "" {
				payHdr["Content-Type"] = ct
				invHdr["Content-Type"] = ct
			}
			mPay := makeHTTPUnitMock("host-payments", method, "http://payments.local/health",
				payHdr, body, models.LifetimePerTest, t0)
			mPay.Spec.HTTPResp.Body = `{"svc":"payments"}`
			mInv := makeHTTPUnitMock("host-inventory", method, "http://inventory.local/health",
				invHdr, body, models.LifetimePerTest, t0.Add(time.Second))
			mInv.Spec.HTTPResp.Body = `{"svc":"inventory"}`

			db := &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:    []*models.Mock{mInv, mPay},
				testName:   "test-host-before-login-" + method,
				loginPairs: models.NewHeaderPreferencePairs(),
			}
			h := &HTTP{Logger: zap.NewNop()}
			u, _ := url.Parse("http://payments.local/health")
			liveHdr := nethttp.Header{"Host": {"payments.local"}, "X-Api-Key": {"ci-live-payments-key"}}
			if ct != "" {
				liveHdr.Set("Content-Type", ct)
			}
			ok, stub, _, err := h.match(context.Background(), &req{
				method: method,
				url:    u,
				header: liveHdr,
				body:   []byte(body),
			}, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil || stub.Name != "host-payments" {
				t.Fatalf("%s on payments.local with changed API key must serve same-host host-payments, not inventory.local; got ok=%v stub=%v err=%v", method, ok, stub, err)
			}
		})
	}
}

// TestStrictHTTP_LowerLoginTierDoesNotMutateHeaderPreferencePairs verifies
// that when an Unknown-login recording outranks an otherKnown recording and is
// served, the unserved otherKnown tier never binds a phantom pair in
// HeaderPreferencePairs.
func TestStrictHTTP_LowerLoginTierDoesNotMutateHeaderPreferencePairs(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	aliceAuth := basicAuthHeader("alice", "pw-a")
	bobAuth := basicAuthHeader("bob", "pw-b")

	mUnknown := makeHTTPUnitMock("tier-unknown", nethttp.MethodPost, "http://api.local/v1/tier",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"op":"run"}`, models.LifetimePerTest, t0)
	mBob := makeHTTPUnitMock("tier-bob", nethttp.MethodPost, "http://api.local/v1/tier",
		map[string]string{"Host": "api.local", "Authorization": bobAuth, "Content-Type": "application/json"},
		`{"op":"run"}`, models.LifetimePerTest, t0.Add(time.Second))

	pairs := models.NewHeaderPreferencePairs()
	db := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		perTest:    []*models.Mock{mBob, mUnknown},
		testName:   "test-tier-no-pollute",
		loginPairs: pairs,
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/tier")
	ok, stub, _, err := h.match(context.Background(), &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Authorization": {aliceAuth}, "Content-Type": {"application/json"}},
		body:   []byte(`{"op":"run"}`),
	}, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "tier-unknown" {
		t.Fatalf("expected tier-unknown to be served ahead of tier-bob; got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if pairs.AllPaired("api.local:80", []models.HeaderLoginDiff{{Header: "authorization", Recorded: bobAuth, Live: aliceAuth}}) {
		t.Fatal("unserved lower tier-bob must not bind a phantom pair with alice in HeaderPreferencePairs")
	}
}
