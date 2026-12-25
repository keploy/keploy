package replay

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestOverlapPlan_OrderMatrix is the single consolidated table test pinning
// every overlap-plan ordering and ownership invariant in one place (B1-B3, N1,
// Row 33b narrowed unselected-neighbour + mixed component + all-selected
// control, Row 36 twoauth / consumed / unselected-forced, MySQL cold-cache,
// answer-time deliveries, and unselected-earlier-partner isolation). Any change
// to overlap candidate ordering validates all rows here in under 2 seconds.
func TestOverlapPlan_OrderMatrix(t *testing.T) {
	base := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	mkMySQL := func(name, connID, sqlText string, id uint64, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "MySQL",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					"connID":                   connID,
					"destAddr":                 "mysql.local:3306",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "MySQLOK"},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: id, StatusFlags: 0x0001},
					},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	type matrixRow struct {
		name           string
		build          func(t *testing.T) (p *exactPlan, target string)
		wantOwned      []string // nil => don't check exact Owned slice; non-nil empty slice => must be empty
		wantConcExact  []string // non-nil => exact concurrentServing(target)
		wantConcPrefix []string // non-nil => concurrentServing(target) must start with this prefix
		wantConcHas    []string
		wantConcAbsent []string
	}

	rows := []matrixRow{
		{
			name: "B1_single_read_partial_mappings_no_promote",
			build: func(t *testing.T) (*exactPlan, string) {
				u1 := makePlaceTestCase("u1", "GET", "http://app/me", "", `{"balance":"120.00"}`, nil, ms(0), ms(40))
				s1 := makePlaceTestCase("s1", "POST", "http://app/wallet/spend", "", `{"balance":"80.00"}`, nil, ms(10), ms(100))
				t3 := makePlaceTestCase("t3", "GET", "http://app/other", "", `{"ok":true}`, nil, ms(50), ms(90))
				r1a := makePlacePGV3InsertMock("r1a", "SELECT balance FROM wallet WHERE pk=$1", "120.00", ms(20), ms(25))
				r2a := makePlacePGV3InsertMock("r2a", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(80), ms(85))
				u2 := makePlaceTestCase("u2", "GET", "http://app/me", "", `{"balance":"80.00"}`, nil, ms(300), ms(340))
				s2 := makePlaceTestCase("s2", "POST", "http://app/wallet/spend", "", `{"balance":"55.50"}`, nil, ms(310), ms(400))
				r1b := makePlacePGV3InsertMock("r1b", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(320), ms(325))
				r2b := makePlacePGV3InsertMock("r2b", "SELECT balance FROM wallet WHERE pk=$1", "55.50", ms(380), ms(385))

				cases := []*models.TestCase{u1, s1, t3, u2, s2}
				mocks := []*models.Mock{r1a, r2a, r1b, r2b}
				counts := map[string][]models.MockEntry{
					"u1": {{Name: "r1a"}},
					"s1": {{Name: "r2a"}},
					"u2": {{Name: "r1b"}},
					"s2": {{Name: "r2b"}},
				}
				cfg := &config.Config{}
				cfg.Test.SelectedTests = map[string][]string{"ts-m": {"s1"}}
				r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-m", cases, nil, true, counts, mocks, nil)
				p.noteOverlapBegin("s1")
				return p, "s1"
			},
			wantOwned:     []string{"r2a"},
			wantConcExact: []string{"r1a"},
		},
		{
			name: "B2_delivery_guarded_by_answer_timestamp",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
				tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

				mDeliv := recordedHTTPPostMock("mock-deliv-pre", "sqs.local", "/queue", `{"QueueUrl":"http://sqs.local/queue"}`, `{"Messages":[{"Body":"job-1"}]}`, ms(10))
				mDeliv.Spec.HTTPReq.Header["X-Amz-Target"] = "AmazonSQS.ReceiveMessage"
				mDeliv.Spec.ResTimestampMock = ms(15)
				mDeliv.TestModeInfo.Lifetime = models.LifetimePerTest
				if !models.IsMessageDelivery(mDeliv) {
					t.Fatalf("expected mock-deliv-pre to be classified as message delivery")
				}
				mCall := recordedHTTPPostMock("mock-call-c", "api.local", "/items", `{"id":1}`, `{"ok":true}`, ms(50))

				cases := []*models.TestCase{tcO, tcC}
				mocks := []*models.Mock{mDeliv, mCall}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts-m", cases, nil, true, mocks, nil)
				p.noteOverlapBegin("inner-C")
				return p, "inner-C"
			},
			wantConcAbsent: []string{"mock-deliv-pre"},
		},
		{
			name: "B3_only_outer_selected_unrelated_inner_keeps_recorded_order",
			build: func(t *testing.T) (*exactPlan, string) {
				tcT := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/wallet/spend", nil, "", recorded(200, nil, "ok", nil))
				tcT.Name = "outer-T"
				tcT.HTTPReq.Timestamp, tcT.HTTPResp.Timestamp = ms(0), ms(100)
				tcU := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/report", nil, "", recorded(200, nil, "ok", nil))
				tcU.Name = "inner-U"
				tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(10), ms(40)

				r1 := recordedHTTPPostMock("r1", "db.local", "/query", `{"sql":"select 1"}`, `{"v":120}`, ms(20))
				r2 := recordedHTTPPostMock("r2", "db.local", "/query", `{"sql":"select 1"}`, `{"v":80}`, ms(80))

				cases := []*models.TestCase{tcT, tcU}
				mocks := []*models.Mock{r1, r2}
				cfg := &config.Config{}
				cfg.Test.SelectedTests = map[string][]string{"ts-m": {"outer-T"}}
				r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts-m", cases, nil, true, mocks, nil)
				p.noteOverlapBegin("outer-T")
				return p, "outer-T"
			},
			wantOwned:     []string{},
			wantConcExact: []string{"r1", "r2"},
		},
		{
			name: "B3_trap_file_listed_proven_to_unselected_keeps_own_unlisted_reachable",
			build: func(t *testing.T) (*exactPlan, string) {
				// File erroneously lists u1's r1a under t1 and omits t1's own
				// r2a; Step 2a proves r1a belongs to u1, so r1a must NOT stay
				// Owned for t1 and t1's unlisted r2a must lead Concurrent.
				u1 := makePlaceTestCase("u1", "GET", "http://app/me", "", `{"balance":"120.00"}`, nil, ms(0), ms(40))
				t1 := makePlaceTestCase("t1", "POST", "http://app/spend", "", `{"balance":"80.00"}`, nil, ms(10), ms(100))
				r1a := makePlacePGV3InsertMock("r1a", "SELECT balance FROM wallet WHERE pk=$1", "120.00", ms(20), ms(25))
				r2a := makePlacePGV3InsertMock("r2a", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(80), ms(85))
				u2 := makePlaceTestCase("u2", "GET", "http://app/me", "", `{"balance":"80.00"}`, nil, ms(300), ms(340))
				t2 := makePlaceTestCase("t2", "POST", "http://app/spend", "", `{"balance":"55.50"}`, nil, ms(310), ms(400))
				r1b := makePlacePGV3InsertMock("r1b", "SELECT balance FROM wallet WHERE pk=$1", "80.00", ms(320), ms(325))
				r2b := makePlacePGV3InsertMock("r2b", "SELECT balance FROM wallet WHERE pk=$1", "55.50", ms(380), ms(385))

				cases := []*models.TestCase{u1, t1, u2, t2}
				mocks := []*models.Mock{r1a, r2a, r1b, r2b}
				counts := map[string][]models.MockEntry{
					"t1": {{Name: "r1a"}}, // wrong entry: r1a is proven u1's, r2a omitted!
					"u2": {{Name: "r1b"}},
					"t2": {{Name: "r2b"}},
				}
				cfg := &config.Config{}
				cfg.Test.SelectedTests = map[string][]string{"ts-m": {"t1"}}
				r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-m", cases, nil, true, counts, mocks, nil)
				p.noteOverlapBegin("t1")
				return p, "t1"
			},
			wantOwned:     []string{},
			wantConcExact: []string{"r2a", "r1a"},
		},
		{
			name: "N1_in_window_soft_forced_precedes_pre_window",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/wallet/events", nil, "", recorded(200, nil, `{"balance":"80.00"}`, nil))
				tcO1.Name = "outer-O1"
				tcO1.HTTPReq.Timestamp, tcO1.HTTPResp.Timestamp = ms(0), ms(100)
				tcC1 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/wallet/spend", nil, `{"amt":40}`, recorded(200, nil, `{"ok":true}`, nil))
				tcC1.Name = "inner-C1"
				tcC1.HTTPReq.Timestamp, tcC1.HTTPResp.Timestamp = ms(40), ms(80)
				tcO2 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/wallet/events", nil, "", recorded(200, nil, `{"balance":"55.50"}`, nil))
				tcO2.Name = "outer-O2"
				tcO2.HTTPReq.Timestamp, tcO2.HTTPResp.Timestamp = ms(200), ms(300)
				tcC2 := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/wallet/spend", nil, `{"amt":24.5}`, recorded(200, nil, `{"ok":true}`, nil))
				tcC2.Name = "inner-C2"
				tcC2.HTTPReq.Timestamp, tcC2.HTTPResp.Timestamp = ms(240), ms(280)

				r0a := recordedHTTPPostMock("r0-a", "wallet.local", "/balance", `{"id":7}`, `{"balance":"120.00"}`, ms(5))
				r1a := recordedHTTPPostMock("r1-a", "wallet.local", "/balance", `{"id":7}`, `{"balance":"120.00"}`, ms(45))
				r2a := recordedHTTPPostMock("r2-a", "wallet.local", "/balance", `{"id":7}`, `{"balance":"80.00"}`, ms(60))
				r0b := recordedHTTPPostMock("r0-b", "wallet.local", "/balance", `{"id":7}`, `{"balance":"80.00"}`, ms(205))
				r1b := recordedHTTPPostMock("r1-b", "wallet.local", "/balance", `{"id":7}`, `{"balance":"80.00"}`, ms(245))
				r2b := recordedHTTPPostMock("r2-b", "wallet.local", "/balance", `{"id":7}`, `{"balance":"55.50"}`, ms(260))

				cases := []*models.TestCase{tcO1, tcC1, tcO2, tcC2}
				mocks := []*models.Mock{r0a, r1a, r2a, r0b, r1b, r2b}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts-m", cases, nil, true, mocks, nil)
				p.noteOverlapBegin("inner-C1")
				return p, "inner-C1"
			},
			wantConcExact: []string{"r1-a", "r2-a", "r0-a"},
		},
		{
			name: "Row36_two_auth_headers_pre_and_in_window",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
				tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

				mA := recordedHTTPPostMock("mock-auth-A", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-A"}`, ms(10))
				mA.Spec.HTTPReq.Header["Authorization"] = "Basic QTpB"
				mB := recordedHTTPPostMock("mock-auth-B", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-B"}`, ms(50))
				mB.Spec.HTTPReq.Header["Authorization"] = "Basic QjpC"

				cases := []*models.TestCase{tcO, tcC}
				mocks := []*models.Mock{mA, mB}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts-m", cases, nil, true, mocks, nil)
				p.noteOverlapBegin("inner-C")
				return p, "inner-C"
			},
			wantConcExact: []string{"mock-auth-B", "mock-auth-A"},
		},
		{
			name: "Row33b_only_outer_selected_keploy_test_file_keeps_owned",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
				tcU := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
				tcU.Name = "neigh-U"
				tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(10), ms(40)

				mU := recordedHTTPPostMock("m-neigh", "db.local", "/find", `{"q":1}`, `{"v":99}`, ms(20))
				m1 := recordedHTTPPostMock("m-outer-1", "db.local", "/find", `{"q":1}`, `{"v":1}`, ms(30))
				m2 := recordedHTTPPostMock("m-outer-2", "db.local", "/find", `{"q":1}`, `{"v":2}`, ms(80))

				cases := []*models.TestCase{tcO, tcU}
				mocks := []*models.Mock{mU, m1, m2}
				counts := map[string][]models.MockEntry{
					"outer-O": {{Name: "m-outer-1"}, {Name: "m-outer-2"}},
					"neigh-U": {{Name: "m-neigh"}},
				}
				cfg := &config.Config{}
				cfg.Test.SelectedTests = map[string][]string{"ts-m": {"outer-O"}}
				r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-m", cases, nil, true, counts, mocks, nil)
				p.noteOverlapBegin("outer-O")
				return p, "outer-O"
			},
			wantOwned:     []string{"m-outer-1", "m-outer-2"},
			wantConcExact: []string{"m-neigh"},
		},
		{
			name: "Row33b_all_selected_stays_window_planned_concurrent",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
				tcU := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
				tcU.Name = "neigh-U"
				tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(10), ms(40)

				mU := recordedHTTPPostMock("m-neigh", "db.local", "/find", `{"q":1}`, `{"v":99}`, ms(20))
				m1 := recordedHTTPPostMock("m-outer-1", "db.local", "/find", `{"q":1}`, `{"v":1}`, ms(30))
				m2 := recordedHTTPPostMock("m-outer-2", "db.local", "/find", `{"q":1}`, `{"v":2}`, ms(80))

				cases := []*models.TestCase{tcO, tcU}
				mocks := []*models.Mock{mU, m1, m2}
				counts := map[string][]models.MockEntry{
					"outer-O": {{Name: "m-outer-1"}, {Name: "m-outer-2"}},
					"neigh-U": {{Name: "m-neigh"}},
				}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-m", cases, nil, true, counts, mocks, nil)
				p.noteOverlapBegin("outer-O")
				return p, "outer-O"
			},
			wantOwned:   []string{},
			wantConcHas: []string{"m-outer-1", "m-outer-2", "m-neigh"},
		},
		{
			name: "Row33b_mixed_component_keeps_owned_only_for_unselected_neighbour_shape",
			build: func(t *testing.T) (*exactPlan, string) {
				// T [0, 100] (SELECTED) overlaps unselected U [10, 40] on /items
				// and selected S [60, 120] on /billing. T's file-listed /items
				// stays Owned; /billing (competing with running S) stays Concurrent.
				tcT := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/checkout", nil, "", recorded(200, nil, "ok", nil))
				tcT.Name = "test-T"
				tcT.HTTPReq.Timestamp, tcT.HTTPResp.Timestamp = ms(0), ms(100)
				tcU := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/items", nil, "", recorded(200, nil, "ok", nil))
				tcU.Name = "unsel-U"
				tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(10), ms(40)
				tcS := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/billing", nil, "", recorded(200, nil, "ok", nil))
				tcS.Name = "sel-S"
				tcS.HTTPReq.Timestamp, tcS.HTTPResp.Timestamp = ms(60), ms(120)

				mItemU := recordedHTTPPostMock("m-item-U", "db.local", "/items", `{"k":1}`, `{"v":"u"}`, ms(20))
				mItemT := recordedHTTPPostMock("m-item-T", "db.local", "/items", `{"k":1}`, `{"v":"t"}`, ms(30))
				mBillT := recordedHTTPPostMock("m-bill-T", "db.local", "/billing", `{"k":2}`, `{"v":"t"}`, ms(70))
				mBillS := recordedHTTPPostMock("m-bill-S", "db.local", "/billing", `{"k":2}`, `{"v":"s"}`, ms(90))

				cases := []*models.TestCase{tcT, tcU, tcS}
				mocks := []*models.Mock{mItemU, mItemT, mBillT, mBillS}
				counts := map[string][]models.MockEntry{
					"test-T":  {{Name: "m-item-T"}, {Name: "m-bill-T"}},
					"unsel-U": {{Name: "m-item-U"}},
					"sel-S":   {{Name: "m-bill-S"}},
				}
				cfg := &config.Config{}
				cfg.Test.SelectedTests = map[string][]string{"ts-m": {"test-T", "sel-S"}}
				r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-m", cases, nil, true, counts, mocks, nil)
				p.noteOverlapBegin("test-T")
				return p, "test-T"
			},
			wantOwned:      []string{"m-item-T"},
			wantConcHas:    []string{"m-item-U", "m-bill-T", "m-bill-S"},
			wantConcAbsent: []string{"m-item-T"},
		},
		{
			name: "ColdCache_mysql_pre_window_settings_without_conn1_insert",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"id":101}`, nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
				tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"id":102}`, nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

				mSet := mkMySQL("mock-settings-O", "c1", "SELECT k, v FROM settings", 0, ms(10))
				mInsO := mkMySQL("mock-ins-O", "c1", "INSERT INTO orders (product_id, qty) VALUES (7, 1)", 101, ms(15))
				mInsC := mkMySQL("mock-ins-C", "c2", "INSERT INTO orders (product_id, qty) VALUES (7, 1)", 102, ms(50))

				cases := []*models.TestCase{tcO, tcC}
				mocks := []*models.Mock{mSet, mInsO, mInsC}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts-m", cases, nil, true, mocks, nil)
				p.noteOverlapBegin("inner-C")
				return p, "inner-C"
			},
			wantConcExact:  []string{"mock-ins-C", "mock-settings-O"},
			wantConcAbsent: []string{"mock-ins-O"},
		},
		{
			name: "HalfSelected_unselected_earlier_partner_never_leaks",
			build: func(t *testing.T) (*exactPlan, string) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(1000)
				tcU := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/unsel", nil, "", recorded(200, nil, "ok", nil))
				tcU.Name = "unsel-A"
				tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(10), ms(50)
				tcC := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(500), ms(600)

				mU := recordedHTTPPostMock("mock-A", "svc.local", "/marks", `{"at":1}`, `{"value":"A"}`, ms(20))
				mC := recordedHTTPPostMock("mock-C", "svc.local", "/marks", `{"at":1}`, `{"value":"C"}`, ms(550))

				cases := []*models.TestCase{tcO, tcU, tcC}
				mocks := []*models.Mock{mU, mC}
				cfg := &config.Config{}
				cfg.Test.SelectedTests = map[string][]string{"ts-m": {"outer-O", "inner-C"}}
				r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-m", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts-m", cases, nil, true, mocks, nil)
				p.noteOverlapBegin("inner-C")
				return p, "inner-C"
			},
			wantConcExact:  []string{"mock-C"},
			wantConcAbsent: []string{"mock-A"},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			p, target := row.build(t)
			gotOwned := p.ownedServing(target)
			gotConc := p.concurrentServing(target)

			if row.wantOwned != nil && !slices.Equal(gotOwned, row.wantOwned) {
				t.Fatalf("ownedServing(%s) = %v, want %v (conc=%v)", target, gotOwned, row.wantOwned, gotConc)
			}
			if row.wantConcExact != nil && !slices.Equal(gotConc, row.wantConcExact) {
				t.Fatalf("concurrentServing(%s) = %v, want exact %v (owned=%v)", target, gotConc, row.wantConcExact, gotOwned)
			}
			if row.wantConcPrefix != nil {
				if len(gotConc) < len(row.wantConcPrefix) || !slices.Equal(gotConc[:len(row.wantConcPrefix)], row.wantConcPrefix) {
					t.Fatalf("concurrentServing(%s) = %v, want prefix %v", target, gotConc, row.wantConcPrefix)
				}
			}
			for _, nm := range row.wantConcHas {
				if !slices.Contains(gotConc, nm) {
					t.Fatalf("concurrentServing(%s) = %v, missing %q", target, gotConc, nm)
				}
			}
			for _, nm := range row.wantConcAbsent {
				if slices.Contains(gotConc, nm) {
					t.Fatalf("concurrentServing(%s) = %v, must NOT contain %q", target, gotConc, nm)
				}
			}
		})
	}
}
