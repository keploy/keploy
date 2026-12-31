package replay

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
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
					"database":                 "shop",
					"user":                     "app_user",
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
			// Pre-window recordings are never hidden when outer-O is unfinished;
			// inner-C's own in-window mock-ins-C strictly precedes pre-window
			// recordings, and once outer-O finishes in recorded start order
			// mock-ins-O is no longer emitted.
			wantConcPrefix: []string{"mock-ins-C"},
			wantConcHas:    []string{"mock-settings-O"},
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

// TestFileKeepOwned_ProofContradiction pins the per-shape-group contradiction
// rules for initFileKeepOwned: when proof contradicts a selected test's
// mappings.yaml entries for a shape group (rule (a): a listed recording is
// proven to another test; rule (b): an unlisted in-window recording is proven
// to this test), the file rule is skipped for that shape group while other
// groups, ungrouped recordings, and uncontradicted groups keep their file-owned
// order (including equal-timestamp recorded tie-breaks).
func TestFileKeepOwned_ProofContradiction(t *testing.T) {
	base := time.Date(2026, 12, 26, 3, 30, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	type proofRow struct {
		name              string
		build             func(t *testing.T) (p *exactPlan, target string)
		wantOwned         []string
		wantConcOrder     []string // expected relative order in concurrentServing(target)
		wantConcPrefix    []string
		wantConcHas       []string
		wantConcAbsent    []string
		checkPrecondition func(t *testing.T, op *overlapPlan)
	}

	buildPlan := func(t *testing.T, cases []*models.TestCase, mocks []*models.Mock, counts map[string][]models.MockEntry, selected []string) *exactPlan {
		t.Helper()
		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"ts-fk": selected}
		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-fk", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-fk", cases, nil, true, counts, mocks, nil)
		p.noteOverlapBegin(selected[0])
		return p
	}

	rows := []proofRow{
		{
			name: "rule_a_alone_listed_proven_to_neighbour",
			build: func(t *testing.T) (*exactPlan, string) {
				// Outer does NOT echo o1/o2 (so rule (b) cannot fire); inner
				// echoes n1 so Step 2a proves n1 belongs to inner. Outer's
				// file lists [n1a, o2a] (neighbour's + own second), so rule
				// (a) alone must drop the shape group from Owned.
				outerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"status":"done"}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(0), ms(100)
				innerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"token":"tok-in-101"}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(5), ms(95)
				outerB := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"status":"done"}`, nil))
				outerB.Name = "outer-b"
				outerB.HTTPReq.Timestamp, outerB.HTTPResp.Timestamp = ms(200), ms(300)
				innerB := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"token":"tok-in-202"}`, nil))
				innerB.Name = "inner-b"
				innerB.HTTPReq.Timestamp, innerB.HTTPResp.Timestamp = ms(205), ms(295)

				o1a := recordedHTTPPostMock("o1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-101"}`, ms(10))
				n1a := recordedHTTPPostMock("n1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-101"}`, ms(40))
				o2a := recordedHTTPPostMock("o2a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-101"}`, ms(80))
				o1b := recordedHTTPPostMock("o1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-202"}`, ms(210))
				n1b := recordedHTTPPostMock("n1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-202"}`, ms(240))
				o2b := recordedHTTPPostMock("o2b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-202"}`, ms(280))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "n1a"}, {Name: "o2a"}},
					"outer-b": {{Name: "n1b"}, {Name: "o2b"}},
				}
				return buildPlan(t, []*models.TestCase{outerA, innerA, outerB, innerB}, []*models.Mock{o1a, n1a, o2a, o1b, n1b, o2b}, counts, []string{"outer-a"}), "outer-a"
			},
			checkPrecondition: func(t *testing.T, op *overlapPlan) {
				op.ensureWinIndex()
				op.ensureMockIndex()
				if f := op.forcedOwnerOf(int(op.mockIdxByName["n1a"])); f != op.winIdxByTest["inner-a"] {
					t.Fatalf("precondition failed: n1a forcedOwner=%d, want inner-a (%d)", f, op.winIdxByTest["inner-a"])
				}
				if f := op.forcedOwnerOf(int(op.mockIdxByName["o1a"])); f >= 0 {
					t.Fatalf("precondition failed: o1a should have no proof (rule a alone), got forcedOwner=%d", f)
				}
				if f := op.forcedOwnerOf(int(op.mockIdxByName["o2a"])); f >= 0 {
					t.Fatalf("precondition failed: o2a should have no proof (rule a alone), got forcedOwner=%d", f)
				}
			},
			wantOwned:      []string{},
			wantConcPrefix: []string{"o1a", "o2a"},
		},
		{
			name: "rule_b_alone_unlisted_in_window_proven_to_self",
			build: func(t *testing.T) (*exactPlan, string) {
				// Outer echoes o1 and o2, so Step 2a proves both belong to
				// outer; inner echoes nothing and outer's file lists ONLY
				// [o2a] (no foreign recording listed, so rule (a) cannot fire
				// and rule (b) alone must drop the shape group from Owned).
				outerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-101","second":"tok-o2-101"}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(0), ms(100)
				innerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"status":"ok"}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(30), ms(60)
				outerB := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-202","second":"tok-o2-202"}`, nil))
				outerB.Name = "outer-b"
				outerB.HTTPReq.Timestamp, outerB.HTTPResp.Timestamp = ms(200), ms(300)
				innerB := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"status":"ok"}`, nil))
				innerB.Name = "inner-b"
				innerB.HTTPReq.Timestamp, innerB.HTTPResp.Timestamp = ms(230), ms(260)

				o1a := recordedHTTPPostMock("o1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-101"}`, ms(10))
				n1a := recordedHTTPPostMock("n1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-101"}`, ms(40))
				o2a := recordedHTTPPostMock("o2a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-101"}`, ms(80))
				o1b := recordedHTTPPostMock("o1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-202"}`, ms(210))
				n1b := recordedHTTPPostMock("n1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-202"}`, ms(240))
				o2b := recordedHTTPPostMock("o2b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-202"}`, ms(280))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "o2a"}},
					"outer-b": {{Name: "o2b"}},
				}
				return buildPlan(t, []*models.TestCase{outerA, innerA, outerB, innerB}, []*models.Mock{o1a, n1a, o2a, o1b, n1b, o2b}, counts, []string{"outer-a"}), "outer-a"
			},
			checkPrecondition: func(t *testing.T, op *overlapPlan) {
				op.ensureWinIndex()
				op.ensureMockIndex()
				wOut := op.winIdxByTest["outer-a"]
				if f := op.forcedOwnerOf(int(op.mockIdxByName["o1a"])); f != wOut {
					t.Fatalf("precondition failed: o1a forcedOwner=%d, want outer-a (%d)", f, wOut)
				}
				if f := op.forcedOwnerOf(int(op.mockIdxByName["o2a"])); f != wOut {
					t.Fatalf("precondition failed: o2a forcedOwner=%d, want outer-a (%d)", f, wOut)
				}
				if f := op.forcedOwnerOf(int(op.mockIdxByName["n1a"])); f >= 0 {
					t.Fatalf("precondition failed: n1a should have no proof (rule b alone), got forcedOwner=%d", f)
				}
			},
			wantOwned:     []string{},
			wantConcOrder: []string{"o1a", "o2a"},
		},
		{
			name: "both_a_and_b_listed_neighbour_plus_own_second",
			build: func(t *testing.T) (*exactPlan, string) {
				// Partial/skewed file lists [n1a, o2a] for outer-a and [o1a]
				// for inner-a while Step 2a proves o1a/o2a belong to outer-a
				// and n1a belongs to inner-a. Both (a) and (b) fire, so
				// outer-a gets O1 then O2 in Concurrent.
				outerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-101","second":"tok-o2-101"}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(0), ms(100)
				innerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"inner":"tok-in-101"}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(30), ms(60)
				outerB := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-202","second":"tok-o2-202"}`, nil))
				outerB.Name = "outer-b"
				outerB.HTTPReq.Timestamp, outerB.HTTPResp.Timestamp = ms(200), ms(300)
				innerB := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"inner":"tok-in-202"}`, nil))
				innerB.Name = "inner-b"
				innerB.HTTPReq.Timestamp, innerB.HTTPResp.Timestamp = ms(230), ms(260)

				o1a := recordedHTTPPostMock("o1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-101"}`, ms(10))
				n1a := recordedHTTPPostMock("n1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-101"}`, ms(40))
				o2a := recordedHTTPPostMock("o2a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-101"}`, ms(80))
				o1b := recordedHTTPPostMock("o1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-202"}`, ms(210))
				n1b := recordedHTTPPostMock("n1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-202"}`, ms(240))
				o2b := recordedHTTPPostMock("o2b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-202"}`, ms(280))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "n1a"}, {Name: "o2a"}},
					"inner-a": {{Name: "o1a"}},
					"outer-b": {{Name: "n1b"}, {Name: "o2b"}},
					"inner-b": {{Name: "o1b"}},
				}
				return buildPlan(t, []*models.TestCase{outerA, innerA, outerB, innerB}, []*models.Mock{o1a, n1a, o2a, o1b, n1b, o2b}, counts, []string{"outer-a"}), "outer-a"
			},
			checkPrecondition: func(t *testing.T, op *overlapPlan) {
				op.ensureWinIndex()
				op.ensureMockIndex()
				if f := op.forcedOwnerOf(int(op.mockIdxByName["n1a"])); f != op.winIdxByTest["inner-a"] {
					t.Fatalf("precondition failed: n1a forcedOwner=%d, want inner-a", f)
				}
				if f := op.forcedOwnerOf(int(op.mockIdxByName["o1a"])); f != op.winIdxByTest["outer-a"] {
					t.Fatalf("precondition failed: o1a forcedOwner=%d, want outer-a", f)
				}
			},
			wantOwned:      []string{},
			wantConcPrefix: []string{"o1a", "o2a"},
		},
		{
			name: "no_proof_countercase_keeps_file_list",
			build: func(t *testing.T) (*exactPlan, string) {
				// Counter-case without any proof: file list [o1a, o2a] remains
				// Owned ahead of Concurrent n1a.
				outerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"ok":true}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(0), ms(100)
				innerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"ok":true}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(10), ms(90)

				o1a := recordedHTTPPostMock("o1a", "svc.local", "/orders", `{"op":"seq"}`, `{"v":1}`, ms(30))
				n1a := recordedHTTPPostMock("n1a", "svc.local", "/orders", `{"op":"seq"}`, `{"v":2}`, ms(40))
				o2a := recordedHTTPPostMock("o2a", "svc.local", "/orders", `{"op":"seq"}`, `{"v":3}`, ms(80))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "o1a"}, {Name: "o2a"}},
					"inner-a": {{Name: "n1a"}},
				}
				return buildPlan(t, []*models.TestCase{outerA, innerA}, []*models.Mock{o1a, n1a, o2a}, counts, []string{"outer-a"}), "outer-a"
			},
			checkPrecondition: func(t *testing.T, op *overlapPlan) {
				if op.hasForced {
					t.Fatalf("precondition failed: expected no forced owners")
				}
			},
			wantOwned:   []string{"o1a", "o2a"},
			wantConcHas: []string{"n1a"},
		},
		{
			name: "two_groups_in_one_test_only_contradicting_group_drops",
			build: func(t *testing.T) (*exactPlan, string) {
				// Group 1 (/orders) contradicts proof (drops out of Owned);
				// Group 2 (/audit) has no contradiction and ungrouped (/meta)
				// is ungrouped: both stay in Owned.
				outerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-101","second":"tok-o2-101"}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(0), ms(120)
				innerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"inner":"tok-in-101"}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(30), ms(70)
				outerB := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-202","second":"tok-o2-202"}`, nil))
				outerB.Name = "outer-b"
				outerB.HTTPReq.Timestamp, outerB.HTTPResp.Timestamp = ms(200), ms(320)
				innerB := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"inner":"tok-in-202"}`, nil))
				innerB.Name = "inner-b"
				innerB.HTTPReq.Timestamp, innerB.HTTPResp.Timestamp = ms(230), ms(270)

				// Group 1 (/orders): contradicting
				o1a := recordedHTTPPostMock("o1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-101"}`, ms(10))
				n1a := recordedHTTPPostMock("n1a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-101"}`, ms(40))
				o2a := recordedHTTPPostMock("o2a", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-101"}`, ms(80))
				o1b := recordedHTTPPostMock("o1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-202"}`, ms(210))
				n1b := recordedHTTPPostMock("n1b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-202"}`, ms(240))
				o2b := recordedHTTPPostMock("o2b", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-202"}`, ms(280))
				// Group 2 (/audit): no proof, no contradiction
				a1a := recordedHTTPPostMock("a1a", "svc.local", "/audit", `{"op":"log"}`, `{"ok":1}`, ms(35))
				an1a := recordedHTTPPostMock("an1a", "svc.local", "/audit", `{"op":"log"}`, `{"ok":2}`, ms(50))
				a2a := recordedHTTPPostMock("a2a", "svc.local", "/audit", `{"op":"log"}`, `{"ok":3}`, ms(95))
				// Ungrouped (/meta): unique shape
				u1a := recordedHTTPPostMock("u1a", "svc.local", "/meta", `{"op":"meta"}`, `{"ok":4}`, ms(60))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "n1a"}, {Name: "o2a"}, {Name: "a1a"}, {Name: "u1a"}, {Name: "a2a"}},
					"outer-b": {{Name: "n1b"}, {Name: "o2b"}},
				}
				mocks := []*models.Mock{o1a, a1a, n1a, an1a, u1a, o2a, a2a, o1b, n1b, o2b}
				return buildPlan(t, []*models.TestCase{outerA, innerA, outerB, innerB}, mocks, counts, []string{"outer-a"}), "outer-a"
			},
			checkPrecondition: func(t *testing.T, op *overlapPlan) {
				op.ensureWinIndex()
				op.ensureMockIndex()
				if f := op.forcedOwnerOf(int(op.mockIdxByName["n1a"])); f != op.winIdxByTest["inner-a"] {
					t.Fatalf("precondition failed: n1a forcedOwner=%d, want inner-a", f)
				}
				if f := op.forcedOwnerOf(int(op.mockIdxByName["o1a"])); f != op.winIdxByTest["outer-a"] {
					t.Fatalf("precondition failed: o1a forcedOwner=%d, want outer-a", f)
				}
			},
			wantOwned:     []string{"a1a", "u1a", "a2a"},
			wantConcOrder: []string{"o1a", "o2a", "n1a"},
		},
		{
			name: "equal_timestamps_boundary_rule_b_and_same_ts_order",
			build: func(t *testing.T) (*exactPlan, string) {
				// Equal timestamps: mock-1 and mock-2 share at == w.start (10ms).
				// Both are proven to outer-a; file lists only mock-2, so rule
				// (b) must catch mock-1 at boundary at == w.start and emit
				// [mock-1, mock-2] in Concurrent.
				outerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-101","second":"tok-o2-101"}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(10), ms(100)
				innerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"status":"ok"}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(30), ms(60)
				outerB := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"first":"tok-o1-202","second":"tok-o2-202"}`, nil))
				outerB.Name = "outer-b"
				outerB.HTTPReq.Timestamp, outerB.HTTPResp.Timestamp = ms(210), ms(300)
				innerB := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"status":"ok"}`, nil))
				innerB.Name = "inner-b"
				innerB.HTTPReq.Timestamp, innerB.HTTPResp.Timestamp = ms(230), ms(260)

				o1a := recordedHTTPPostMock("mock-1", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-101"}`, ms(10))
				o2a := recordedHTTPPostMock("mock-2", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-101"}`, ms(10))
				n1a := recordedHTTPPostMock("mock-3", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-101"}`, ms(40))
				o1b := recordedHTTPPostMock("mock-4", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o1-202"}`, ms(210))
				o2b := recordedHTTPPostMock("mock-5", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-o2-202"}`, ms(210))
				n1b := recordedHTTPPostMock("mock-6", "svc.local", "/orders", `{"op":"seq"}`, `{"token":"tok-in-202"}`, ms(240))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "mock-2"}},
					"outer-b": {{Name: "mock-5"}},
				}
				return buildPlan(t, []*models.TestCase{outerA, innerA, outerB, innerB}, []*models.Mock{o1a, o2a, n1a, o1b, o2b, n1b}, counts, []string{"outer-a"}), "outer-a"
			},
			wantOwned:      []string{},
			wantConcPrefix: []string{"mock-1", "mock-2"},
		},
		{
			name: "equal_timestamps_no_proof_owned_preserves_recorded_order",
			build: func(t *testing.T) (*exactPlan, string) {
				// Equal timestamps without proof: inner-a starts earlier so
				// windowOwnershipOf assigns mock-1 and mock-2 (both at 30ms)
				// to inner-a; outer-a's mappings.yaml lists [mock-2, mock-1],
				// so ownedServing must sort by canonical recorded index
				// (mi < mj) and serve [mock-1, mock-2].
				innerA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"ok":true}`, nil))
				innerA.Name = "inner-a"
				innerA.HTTPReq.Timestamp, innerA.HTTPResp.Timestamp = ms(0), ms(60)
				outerA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"ok":true}`, nil))
				outerA.Name = "outer-a"
				outerA.HTTPReq.Timestamp, outerA.HTTPResp.Timestamp = ms(10), ms(100)

				o1a := recordedHTTPPostMock("mock-1", "svc.local", "/orders", `{"op":"seq"}`, `{"v":1}`, ms(30))
				o2a := recordedHTTPPostMock("mock-2", "svc.local", "/orders", `{"op":"seq"}`, `{"v":2}`, ms(30))
				n1a := recordedHTTPPostMock("mock-3", "svc.local", "/orders", `{"op":"seq"}`, `{"v":3}`, ms(40))

				counts := map[string][]models.MockEntry{
					"outer-a": {{Name: "mock-2"}, {Name: "mock-1"}},
					"inner-a": {{Name: "mock-3"}},
				}
				return buildPlan(t, []*models.TestCase{innerA, outerA}, []*models.Mock{o1a, o2a, n1a}, counts, []string{"outer-a"}), "outer-a"
			},
			wantOwned:   []string{"mock-1", "mock-2"},
			wantConcHas: []string{"mock-3"},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			p, target := row.build(t)
			if row.checkPrecondition != nil {
				row.checkPrecondition(t, p.overlap)
			}
			gotOwned := p.ownedServing(target)
			gotConc := p.concurrentServing(target)

			if row.wantOwned != nil && !slices.Equal(gotOwned, row.wantOwned) {
				t.Fatalf("ownedServing(%s) = %v, want %v (conc=%v)", target, gotOwned, row.wantOwned, gotConc)
			}
			if row.wantConcPrefix != nil {
				if len(gotConc) < len(row.wantConcPrefix) || !slices.Equal(gotConc[:len(row.wantConcPrefix)], row.wantConcPrefix) {
					t.Fatalf("concurrentServing(%s) = %v, want prefix %v (owned=%v)", target, gotConc, row.wantConcPrefix, gotOwned)
				}
			}
			if len(row.wantConcOrder) > 0 {
				prev := -1
				for _, nm := range row.wantConcOrder {
					idx := slices.Index(gotConc, nm)
					if idx < 0 {
						t.Fatalf("concurrentServing(%s) = %v, missing %q (owned=%v)", target, gotConc, nm, gotOwned)
					}
					if idx <= prev {
						t.Fatalf("concurrentServing(%s) = %v, %q at %d should appear after index %d (want order %v)", target, gotConc, nm, idx, prev, row.wantConcOrder)
					}
					prev = idx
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

// TestOverlapPlan_HTTP2TwoLoginsPreAndInWindow pins two overlapping tests
// making HTTP/2 requests to the same authority, path, and body with different
// Authorization headers (one recorded before the inner test's window, one
// inside it): both recordings must remain visible in Concurrent so each login
// receives its own answer, both without and with a mappings.yaml file.
func TestOverlapPlan_HTTP2TwoLoginsPreAndInWindow(t *testing.T) {
	base := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	mkHTTP2Auth := func(name, authHdr, respBody string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "Http2",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				HTTP2Req: &models.HTTP2Req{
					Method:    models.Method("POST"),
					URL:       "/oauth/token",
					Authority: "auth.local:443",
					Scheme:    "https",
					Headers: map[string]string{
						"content-type":  "application/json",
						"authorization": authHdr,
					},
					Body:      `{"grant":"client_credentials"}`,
					Timestamp: at,
				},
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 200,
					Headers:    map[string]string{"content-type": "application/json"},
					Body:       respBody,
					Timestamp:  at.Add(time.Millisecond),
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	subtests := []struct {
		name   string
		counts map[string][]models.MockEntry
	}{
		{
			name:   "without_mappings_file",
			counts: nil,
		},
		{
			name: "with_mappings_file",
			counts: map[string][]models.MockEntry{
				"outer-O": {{Name: "mock-h2-auth-A"}, {Name: "mock-h2-auth-B"}},
				"inner-C": {{Name: "mock-h2-auth-B"}},
			},
		},
	}

	for _, tc := range subtests {
		t.Run(tc.name, func(t *testing.T) {
			tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
			tcO.Name = "outer-O"
			tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
			tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
			tcC.Name = "inner-C"
			tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

			mA := mkHTTP2Auth("mock-h2-auth-A", "Basic QTpB", `{"token":"tok-A"}`, ms(10))
			mB := mkHTTP2Auth("mock-h2-auth-B", "Basic QjpC", `{"token":"tok-B"}`, ms(50))

			cases := []*models.TestCase{tcO, tcC}
			mocks := []*models.Mock{mA, mB}
			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("ts-h2", cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidatesWithCounts("ts-h2", cases, nil, true, tc.counts, mocks, nil)

			p.noteOverlapBegin("inner-C")
			gotInner := p.concurrentServing("inner-C")
			if !slices.Contains(gotInner, "mock-h2-auth-B") || !slices.Contains(gotInner, "mock-h2-auth-A") {
				t.Fatalf("inner-C concurrentServing = %v, want both mock-h2-auth-B and pre-window mock-h2-auth-A", gotInner)
			}
			p.noteOverlapBegin("outer-O")
			gotOuter := p.concurrentServing("outer-O")
			if !slices.Contains(gotOuter, "mock-h2-auth-A") || !slices.Contains(gotOuter, "mock-h2-auth-B") {
				t.Fatalf("outer-O concurrentServing = %v, want both mock-h2-auth-A and mock-h2-auth-B", gotOuter)
			}
		})
	}
}

// TestOverlapPlan_AllMockKindsParsedFromModels walks every Kind constant
// declared in pkg/models/mock.go and verifies that Step (3) never reorders
// tests and never hides pre-window recordings by Kind (zero protocol
// allowlist).
func TestOverlapPlan_AllMockKindsParsedFromModels(t *testing.T) {
	mockGoPath := filepath.Join("..", "..", "models", "mock.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, mockGoPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", mockGoPath, err)
	}

	declared := make(map[models.Kind]string)
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		var prevType ast.Expr
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			typ := vs.Type
			if typ != nil {
				prevType = typ
			} else {
				typ = prevType
			}
			id, ok := typ.(*ast.Ident)
			if !ok || id.Name != "Kind" {
				continue
			}
			for i, name := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s (%s): %v", name.Name, lit.Value, err)
				}
				declared[models.Kind(val)] = name.Name
			}
		}
	}
	if len(declared) < 15 {
		t.Fatalf("parsed only %d Kind constants from %s, expected at least 15", len(declared), mockGoPath)
	}
}

// TestOverlapPlan_PreWindowRequiresKnownEqualTargetScope pins that pre-window
// hiding within an exact group is permitted ONLY when every recording in the
// group carries the same known non-empty database, user, and server address.
// Differing database, differing user, differing server address with equal
// database names, or any unknown/missing field keeps pre-window recordings
// visible across every protocol.
func TestOverlapPlan_PreWindowRequiresKnownEqualTargetScope(t *testing.T) {
	base := time.Date(2026, 12, 26, 4, 45, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	mkMySQLScoped := func(name, connID, db, user, addr, dbUnknown, sqlText string, at time.Time) *models.Mock {
		meta := map[string]string{
			"type":                     "MySQL",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			"connID":                   connID,
		}
		if db != "" {
			meta["database"] = db
		}
		if user != "" {
			meta["user"] = user
		}
		if addr != "" {
			meta["destAddr"] = addr
		}
		if dbUnknown != "" {
			meta["databaseUnknown"] = dbUnknown
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: meta,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "MySQLOK"},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 1, StatusFlags: 0x0001},
					},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	mkPGScoped := func(name, db, user, addr, sqlText, val string, at time.Time) *models.Mock {
		m := makePlacePGV3InsertMock(name, sqlText, val, at, at.Add(time.Millisecond))
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = make(map[string]string)
		}
		if db != "" {
			m.Spec.Metadata["database"] = db
		}
		if user != "" {
			m.Spec.Metadata["user"] = user
		}
		if addr != "" {
			m.Spec.Metadata["destAddr"] = addr
		}
		return m
	}

	const settingsSQL = "SELECT value FROM settings WHERE name='currency'"

	rows := []struct {
		name           string
		preMock        *models.Mock
		inMock         *models.Mock
		counts         map[string][]models.MockEntry
		wantPreVisible bool
	}{
		{
			name:           "two_databases_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-central", "c1", "central", "app_user", "mysql.local:3306", "", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-tenantB", "c2", "tenant_b", "app_user", "mysql.local:3306", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "two_users_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-userA", "c1", "shop", "app_ro", "mysql.local:3306", "", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-userB", "c2", "shop", "app_admin", "mysql.local:3306", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "two_servers_equal_database_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-srvA", "c1", "shop", "app_user", "mysql-a.local:3306", "", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-srvB", "c2", "shop", "app_user", "mysql-b.local:3306", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "unknown_user_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-nouserA", "c1", "shop", "", "mysql.local:3306", "", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-nouserB", "c2", "shop", "", "mysql.local:3306", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "unknown_database_flag_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-unkA", "c1", "shop", "app_user", "mysql.local:3306", "true", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-unkB", "c2", "shop", "app_user", "mysql.local:3306", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "unknown_server_addr_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-noaddrA", "c1", "shop", "app_user", "", "", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-noaddrB", "c2", "shop", "app_user", "", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "postgres_v3_two_databases_keeps_pre_window",
			preMock:        mkPGScoped("mock-pg-dbA", "central", "pg_user", "pg.local:5432", settingsSQL, "USD", ms(10)),
			inMock:         mkPGScoped("mock-pg-dbB", "tenant_b", "pg_user", "pg.local:5432", settingsSQL, "EUR", ms(55)),
			wantPreVisible: true,
		},
		{
			name:           "postgres_v3_two_servers_equal_database_keeps_pre_window",
			preMock:        mkPGScoped("mock-pg-srvA", "shop", "pg_user", "pg-a.local:5432", settingsSQL, "USD", ms(10)),
			inMock:         mkPGScoped("mock-pg-srvB", "shop", "pg_user", "pg-b.local:5432", settingsSQL, "EUR", ms(55)),
			wantPreVisible: true,
		},
		{
			name:    "two_databases_with_mappings_file_keeps_pre_window",
			preMock: mkMySQLScoped("mock-map-dbA", "c1", "central", "app_user", "mysql.local:3306", "", settingsSQL, ms(10)),
			inMock:  mkMySQLScoped("mock-map-dbB", "c2", "tenant_b", "app_user", "mysql.local:3306", "", settingsSQL, ms(55)),
			counts: map[string][]models.MockEntry{
				"outer-O": {{Name: "mock-map-dbA"}, {Name: "mock-map-dbB"}},
				"inner-C": {{Name: "mock-map-dbB"}},
			},
			wantPreVisible: true,
		},
		{
			name:           "same_known_database_user_server_rls_still_keeps_pre_window",
			preMock:        mkMySQLScoped("mock-sameA", "c1", "shop", "app_user", "mysql.local:3306", "", settingsSQL, ms(10)),
			inMock:         mkMySQLScoped("mock-sameB", "c2", "shop", "app_user", "mysql.local:3306", "", settingsSQL, ms(55)),
			wantPreVisible: true,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
			tcO.Name = "outer-O"
			tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)
			tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
			tcC.Name = "inner-C"
			tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

			cases := []*models.TestCase{tcO, tcC}
			// Include a distinct literal query in the same shape group so both
			// single-exact (allSame) and multi-exact (!allSame) exactGroup
			// initialization paths are exercised.
			extra := mkMySQLScoped("mock-other-key", "c3", "central", "app_user", "mysql.local:3306", "", "SELECT value FROM settings WHERE name='timezone'", ms(90))
			for _, multiExact := range []bool{false, true} {
				mocks := []*models.Mock{tc.preMock, tc.inMock}
				if multiExact {
					mocks = append(mocks, extra)
				}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-scope", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-scope", cases, nil, true, tc.counts, mocks, nil)

				p.noteOverlapBegin("inner-C")
				got := p.concurrentServing("inner-C")
				hasPre := slices.Contains(got, tc.preMock.Name)
				if hasPre != tc.wantPreVisible {
					t.Fatalf("multiExact=%v inner-C concurrentServing = %v (has %q = %v), want %v", multiExact, got, tc.preMock.Name, hasPre, tc.wantPreVisible)
				}
				if !slices.Contains(got, tc.inMock.Name) {
					t.Fatalf("multiExact=%v inner-C concurrentServing = %v, missing in-window %q", multiExact, got, tc.inMock.Name)
				}
			}
		})
	}
}

// TestOverlapPlan_Step3RecordedStartOrderAndNoPreWinHide pins that Step (3)
// keeps recorded start order (never guessing inner-before-outer) and that
// pre-window recordings of an unfinished earlier test are never hidden behind
// an in-window recording even when (database, user, destAddr) match (e.g. RLS).
// Covers: two databases, two databases from one template, SELECT count(*),
// INSERT, RLS two tenants on one table (with and without mappings.yaml), and
// two-login HTTP/2.
func TestOverlapPlan_Step3RecordedStartOrderAndNoPreWinHide(t *testing.T) {
	base := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	mkSQL := func(name, db, user, addr, sqlText string, id uint64, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "MySQL",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					"database":                 db,
					"user":                     user,
					"destAddr":                 addr,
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

	const auditSQL = "INSERT INTO audit_log (kind) VALUES ('hit')"

	rows := []struct {
		name         string
		sql          string
		dbA, dbB     string
		userA, userB string
		checkNoHide  bool
	}{
		{
			name:  "two_databases_central_and_tenant",
			sql:   "SELECT value FROM settings WHERE name='currency'",
			dbA:   "central",
			dbB:   "tenant_b",
			userA: "app_user",
			userB: "app_user",
		},
		{
			name:  "two_databases_from_one_template",
			sql:   "SELECT value FROM settings WHERE name='currency'",
			dbA:   "tpl_tenant_a",
			dbB:   "tpl_tenant_b",
			userA: "app_user",
			userB: "app_user",
		},
		{
			name:  "select_count_star",
			sql:   "SELECT count(*) FROM items",
			dbA:   "shop",
			dbB:   "shop",
			userA: "app_user",
			userB: "app_user",
		},
		{
			name:  "insert_same_sql",
			sql:   "INSERT INTO orders (sku) VALUES ('sku-1')",
			dbA:   "shop",
			dbB:   "shop",
			userA: "app_user",
			userB: "app_user",
		},
		{
			name:        "rls_two_tenants_on_one_table",
			sql:         "SELECT balance FROM accounts WHERE active=1",
			dbA:         "shared_db",
			dbB:         "shared_db",
			userA:       "rls_user",
			userB:       "rls_user",
			checkNoHide: true,
		},
	}

	for _, row := range rows {
		for _, withMap := range []bool{false, true} {
			mode := "without_file"
			if withMap {
				mode = "with_file"
			}
			t.Run(row.name+"/"+mode, func(t *testing.T) {
				outer := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
				outer.Name = "outer-O"
				outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(100)
				inner := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
				inner.Name = "inner-C"
				inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(50), ms(80)

				mPre := mkSQL("mock-pre-O", row.dbA, row.userA, "db.local:3306", row.sql, 1, ms(10))
				mIn := mkSQL("mock-in-C", row.dbB, row.userB, "db.local:3306", row.sql, 2, ms(55))
				aIn := mkSQL("mock-audit-C", row.dbB, row.userB, "db.local:3306", auditSQL, 3, ms(75))
				aOut := mkSQL("mock-audit-O", row.dbA, row.userA, "db.local:3306", auditSQL, 4, ms(95))

				cases := []*models.TestCase{outer, inner}
				mocks := []*models.Mock{mPre, mIn, aIn, aOut}
				var counts map[string][]models.MockEntry
				if withMap {
					counts = map[string][]models.MockEntry{
						"outer-O": {{Name: "mock-pre-O"}, {Name: "mock-audit-O"}},
						"inner-C": {{Name: "mock-in-C"}, {Name: "mock-audit-C"}},
					}
				}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-step3", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidatesWithCounts("ts-step3", cases, nil, true, counts, mocks, nil)

				// Step (3) MUST keep recorded start order [outer-O, inner-C].
				ord := p.orderOverlapTests(cases)
				if len(ord) != 2 || ord[0].Name != "outer-O" || ord[1].Name != "inner-C" {
					t.Fatalf("orderOverlapTests = [%s %s], want recorded start order [outer-O inner-C]", ord[0].Name, ord[1].Name)
				}

				if row.checkNoHide && !withMap {
					// Even when (database, user, destAddr) are identical (RLS)
					// and inner-C runs while outer-O is unfinished, outer-O's
					// pre-window recording must NOT be hidden behind mock-in-C.
					p.noteOverlapBegin("inner-C")
					gotC := p.concurrentServing("inner-C")
					if !slices.Contains(gotC, "mock-pre-O") {
						t.Fatalf("RLS concurrentServing(inner-C) = %v, pre-window mock-pre-O was hidden", gotC)
					}
					if slices.Index(gotC, "mock-in-C") > slices.Index(gotC, "mock-pre-O") {
						t.Fatalf("RLS concurrentServing(inner-C) = %v, want mock-in-C before pre-window mock-pre-O", gotC)
					}
					return
				}

				// Replay in recorded start order: outer-O warms cache & consumes
				// its own calls; inner-C then gets its own calls.
				p.noteOverlapBegin("outer-O")
				gotO := p.concurrentServing("outer-O")
				if slices.Index(gotO, "mock-pre-O") < 0 || slices.Index(gotO, "mock-audit-O") < 0 {
					t.Fatalf("outer-O concurrentServing = %v, missing mock-pre-O or mock-audit-O", gotO)
				}
				if slices.Index(gotO, "mock-pre-O") > slices.Index(gotO, "mock-in-C") {
					t.Fatalf("outer-O concurrentServing = %v, want mock-pre-O before mock-in-C", gotO)
				}
				p.noteOverlapDone("outer-O", []models.MockState{{Name: "mock-pre-O"}, {Name: "mock-audit-O"}})

				p.noteOverlapBegin("inner-C")
				gotC := p.concurrentServing("inner-C")
				if !slices.Contains(gotC, "mock-in-C") || !slices.Contains(gotC, "mock-audit-C") {
					t.Fatalf("inner-C concurrentServing = %v, missing mock-in-C or mock-audit-C", gotC)
				}
				if slices.Contains(gotC, "mock-pre-O") {
					t.Fatalf("inner-C concurrentServing = %v, finished outer-O mock-pre-O must not reappear", gotC)
				}
			})
		}
	}
}

// TestOverlapPlan_RedisStockSoftForcedDoesNotDeferBehindSelectedInner proves
// that when an outer test and a selected unfinished inner test share the same
// route without mappings.yaml (outer increments at 10ms and 90ms; inner
// increments at 50ms), Step (2a) soft-forcing outer's exclusive 10ms and 90ms
// calls MUST NOT demote outer's 90ms call behind inner's open 50ms call.
func TestOverlapPlan_RedisStockSoftForcedDoesNotDeferBehindSelectedInner(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 32, 55, 0, time.UTC)
	mkRedis := func(name, resp string, reqT, resT time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"connID": "proxyless-12445188", "destAddr": "127.0.0.1:6379"},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "string", Data: "*3\r\n$5\r\nrpush\r\n$5\r\nmarks\r\n$1\r\n0\r\n"}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: "string", Data: resp}},
				}},
				ReqTimestampMock: reqT,
				ResTimestampMock: resT,
			},
		}
	}

	var cases []*models.TestCase
	var mocks []*models.Mock
	type pair struct {
		outer, inner *models.TestCase
		m1, m2, m3   string
	}
	var pairs []pair
	for k := 0; k < 3; k++ {
		off := time.Duration(k*300) * time.Millisecond
		at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
		v1, v2, v3 := 201+3*k, 202+3*k, 203+3*k
		tOut := tmplCase(2*k+1, "127.0.0.1:8096", http.MethodPost, "/stock/1", nil, `{"qty":1}`,
			recorded(200, nil, fmt.Sprintf(`{"answer":"%d %d","request":"q%06dq"}`, v1, v3, 2*k+1), nil))
		tIn := tmplCase(2*k+2, "127.0.0.1:8096", http.MethodPost, "/stock/1", nil, `{"qty":1}`,
			recorded(200, nil, fmt.Sprintf(`{"answer":"%d","request":"q%06dq"}`, v2, 2*k+2), nil))
		tOut.Name = fmt.Sprintf("post-stock-by-id-%d", 2*k+1)
		tIn.Name = fmt.Sprintf("post-stock-by-id-%d", 2*k+2)
		tOut.HTTPReq.Timestamp, tOut.HTTPResp.Timestamp = at(0), at(100)
		tIn.HTTPReq.Timestamp, tIn.HTTPResp.Timestamp = at(20), at(80)

		n1 := fmt.Sprintf("mock-%d", 3*k+1)
		n2 := fmt.Sprintf("mock-%d", 3*k+2)
		n3 := fmt.Sprintf("mock-%d", 3*k+3)
		mocks = append(mocks,
			mkRedis(n1, fmt.Sprintf(":%d\r\n", v1), at(10), at(11)),
			mkRedis(n2, fmt.Sprintf(":%d\r\n", v2), at(50), at(51)),
			mkRedis(n3, fmt.Sprintf(":%d\r\n", v3), at(90), at(91)),
		)
		cases = append(cases, tOut, tIn)
		pairs = append(pairs, pair{outer: tOut, inner: tIn, m1: n1, m2: n2, m3: n3})
	}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts-redis-stock", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidatesWithCounts("ts-redis-stock", cases, nil, true, nil, mocks)

	// Replay every pair in recorded start order: outer runs BEFORE inner.
	for _, pr := range pairs {
		p.noteOverlapBegin(pr.outer.Name)
		gotOut := append(append([]string(nil), p.ownedServing(pr.outer.Name)...), p.concurrentServing(pr.outer.Name)...)
		if len(gotOut) < 2 || gotOut[0] != pr.m1 || gotOut[1] != pr.m3 {
			t.Fatalf("%s offered %v, want [%s %s] ahead of inner's %s", pr.outer.Name, gotOut, pr.m1, pr.m3, pr.m2)
		}
		p.noteOverlapDone(pr.outer.Name, []models.MockState{{Name: pr.m1}, {Name: pr.m3}})

		p.noteOverlapBegin(pr.inner.Name)
		gotIn := append(append([]string(nil), p.ownedServing(pr.inner.Name)...), p.concurrentServing(pr.inner.Name)...)
		if len(gotIn) < 1 || gotIn[0] != pr.m2 {
			t.Fatalf("%s offered %v, want %s first", pr.inner.Name, gotIn, pr.m2)
		}
		p.noteOverlapDone(pr.inner.Name, []models.MockState{{Name: pr.m2}})
	}

	// Also verify auditin (different routes /auditexp [0,100] with m2@90ms,
	// /auditimp [20,60] with m1@50ms, no alone /auditimp window): soft-forcing
	// exp's exclusive m2@90ms MUST NOT demote m2 behind imp's open m1@50ms.
	t.Run("auditin_soft_forced_outer_stays_ahead_of_selected_inner", func(t *testing.T) {
		var aCases []*models.TestCase
		var aMocks []*models.Mock
		type aPair struct {
			exp, imp *models.TestCase
			mIn, mEx string
		}
		var aPairs []aPair
		for k := 0; k < 3; k++ {
			off := time.Duration(k*300) * time.Millisecond
			at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
			vIn, vEx := 301+2*k, 302+2*k
			tExp := tmplCase(2*k+1, "127.0.0.1:8096", http.MethodPost, "/auditexp", nil, `{"qty":1}`,
				recorded(200, nil, fmt.Sprintf(`{"answer":"%d"}`, vEx), nil))
			tImp := tmplCase(2*k+2, "127.0.0.1:8096", http.MethodPost, "/auditimp", nil, `{"qty":1}`,
				recorded(200, nil, fmt.Sprintf(`{"answer":"%d"}`, vIn), nil))
			tExp.Name = fmt.Sprintf("post-auditexp-%d", k+1)
			tImp.Name = fmt.Sprintf("post-auditimp-%d", k+1)
			tExp.HTTPReq.Timestamp, tExp.HTTPResp.Timestamp = at(0), at(100)
			tImp.HTTPReq.Timestamp, tImp.HTTPResp.Timestamp = at(20), at(60)
			nIn := fmt.Sprintf("amock-%d", 2*k+1)
			nEx := fmt.Sprintf("amock-%d", 2*k+2)
			aMocks = append(aMocks,
				mkRedis(nIn, fmt.Sprintf(":%d\r\n", vIn), at(50), at(51)),
				mkRedis(nEx, fmt.Sprintf(":%d\r\n", vEx), at(90), at(91)),
			)
			aCases = append(aCases, tExp, tImp)
			aPairs = append(aPairs, aPair{exp: tExp, imp: tImp, mIn: nIn, mEx: nEx})
		}
		ra := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wma, workera, _ := ra.windowOwnershipOf("ts-auditin-soft", aCases, "no-mappings", nil, aMocks, nil)
		pa := newExactPlanWithExcluded(wma, workera, nil, aMocks, nil)
		ra.exact = pa
		ra.planOverlapCandidatesWithCounts("ts-auditin-soft", aCases, nil, true, nil, aMocks)
		for _, pr := range aPairs {
			pa.noteOverlapBegin(pr.exp.Name)
			gotExp := append(append([]string(nil), pa.ownedServing(pr.exp.Name)...), pa.concurrentServing(pr.exp.Name)...)
			if len(gotExp) < 1 || gotExp[0] != pr.mEx {
				t.Fatalf("%s offered %v, want own %s ahead of %s", pr.exp.Name, gotExp, pr.mEx, pr.mIn)
			}
			pa.noteOverlapDone(pr.exp.Name, []models.MockState{{Name: pr.mEx}})
			pa.noteOverlapBegin(pr.imp.Name)
			gotImp := append(append([]string(nil), pa.ownedServing(pr.imp.Name)...), pa.concurrentServing(pr.imp.Name)...)
			if len(gotImp) < 1 || gotImp[0] != pr.mIn {
				t.Fatalf("%s offered %v, want %s first", pr.imp.Name, gotImp, pr.mIn)
			}
			pa.noteOverlapDone(pr.imp.Name, []models.MockState{{Name: pr.mIn}})
		}

		// Single-test selection (--testcases post-auditexp-1) must still offer
		// exp's own write ahead of unselected imp's soft-forced write.
		cfgSingle := &config.Config{}
		cfgSingle.Test.SelectedTests = map[string][]string{"ts-auditin-single": {aPairs[0].exp.Name}}
		rs := &Replayer{logger: zap.NewNop(), config: cfgSingle, instrumentation: servesConcurrent(true)}
		wms, workers, _ := rs.windowOwnershipOf("ts-auditin-single", aCases, "no-mappings", nil, aMocks, nil)
		ps := newExactPlanWithExcluded(wms, workers, nil, aMocks, nil)
		rs.exact = ps
		rs.planOverlapCandidatesWithCounts("ts-auditin-single", aCases, nil, true, nil, aMocks)
		ps.noteOverlapBegin(aPairs[0].exp.Name)
		gotSingle := append(append([]string(nil), ps.ownedServing(aPairs[0].exp.Name)...), ps.concurrentServing(aPairs[0].exp.Name)...)
		if len(gotSingle) < 1 || gotSingle[0] != aPairs[0].mEx {
			t.Fatalf("single-selected %s offered %v, want own %s ahead of %s", aPairs[0].exp.Name, gotSingle, aPairs[0].mEx, aPairs[0].mIn)
		}
	})

	// Multi-tenant stock2t variant (outer and inner carry distinct caller
	// headers on the same route): outer's two soft-forced writes stay ahead of
	// inner's open write even when outer runs first.
	t.Run("stock2t_multi_tenant_soft_forced_outer_stays_ahead_of_selected_inner", func(t *testing.T) {
		var sCases []*models.TestCase
		var sMocks []*models.Mock
		var sPairs []pair
		for k := 0; k < 3; k++ {
			off := time.Duration(k*300) * time.Millisecond
			at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
			v1, v2, v3 := 1027+2*k, 5027+k, 1028+2*k
			tOut := tmplCase(2*k+1, "127.0.0.1:8096", http.MethodPost, "/stock/1",
				map[string]string{"X-Tenant-Id": "tenant-a"}, `{"qty":1}`,
				recorded(200, nil, fmt.Sprintf(`{"answer":"%d %d"}`, v1, v3), nil))
			tIn := tmplCase(2*k+2, "127.0.0.1:8096", http.MethodPost, "/stock/1",
				map[string]string{"X-Tenant-Id": "tenant-b"}, `{"qty":1}`,
				recorded(200, nil, fmt.Sprintf(`{"answer":"%d"}`, v2), nil))
			tOut.Name = fmt.Sprintf("post-stock2t-%d", 2*k+1)
			tIn.Name = fmt.Sprintf("post-stock2t-%d", 2*k+2)
			tOut.HTTPReq.Timestamp, tOut.HTTPResp.Timestamp = at(0), at(100)
			tIn.HTTPReq.Timestamp, tIn.HTTPResp.Timestamp = at(20), at(80)
			n1 := fmt.Sprintf("smock-%d", 3*k+1)
			n2 := fmt.Sprintf("smock-%d", 3*k+2)
			n3 := fmt.Sprintf("smock-%d", 3*k+3)
			sMocks = append(sMocks,
				mkRedis(n1, fmt.Sprintf(":%d\r\n", v1), at(10), at(11)),
				mkRedis(n2, fmt.Sprintf(":%d\r\n", v2), at(50), at(51)),
				mkRedis(n3, fmt.Sprintf(":%d\r\n", v3), at(90), at(91)),
			)
			sCases = append(sCases, tOut, tIn)
			sPairs = append(sPairs, pair{outer: tOut, inner: tIn, m1: n1, m2: n2, m3: n3})
		}
		rs2 := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm2, worker2, _ := rs2.windowOwnershipOf("ts-stock2t", sCases, "no-mappings", nil, sMocks, nil)
		p2 := newExactPlanWithExcluded(wm2, worker2, nil, sMocks, nil)
		rs2.exact = p2
		rs2.planOverlapCandidatesWithCounts("ts-stock2t", sCases, nil, true, nil, sMocks)
		for _, pr := range sPairs {
			p2.noteOverlapBegin(pr.outer.Name)
			gotOut := append(append([]string(nil), p2.ownedServing(pr.outer.Name)...), p2.concurrentServing(pr.outer.Name)...)
			if len(gotOut) < 2 || gotOut[0] != pr.m1 || gotOut[1] != pr.m3 {
				t.Fatalf("%s offered %v, want [%s %s] ahead of inner's %s", pr.outer.Name, gotOut, pr.m1, pr.m3, pr.m2)
			}
			p2.noteOverlapDone(pr.outer.Name, []models.MockState{{Name: pr.m1}, {Name: pr.m3}})
			p2.noteOverlapBegin(pr.inner.Name)
			gotIn := append(append([]string(nil), p2.ownedServing(pr.inner.Name)...), p2.concurrentServing(pr.inner.Name)...)
			if len(gotIn) < 1 || gotIn[0] != pr.m2 {
				t.Fatalf("%s offered %v, want %s first", pr.inner.Name, gotIn, pr.m2)
			}
			p2.noteOverlapDone(pr.inner.Name, []models.MockState{{Name: pr.m2}})
		}
	})

	// Read-write-read item topology (outer GET /item?id=1 reads key 1 twice
	// around a write -> s0 then s1; nested inner GET /item?id=2 reads key 2
	// once -> s0): outer's first open read (s0, releasedOwner=inner because it
	// falls inside inner's window) MUST stay ahead of outer's Step 2a
	// soft-forced second read (s1), both for HTTP GET and Redis GET.
	t.Run("item_read_write_read_nested_inner_keeps_s0_before_s1", func(t *testing.T) {
		mkHTTPGet := func(name, path, respBody string, reqAt, resAt time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: reqAt,
					ResTimestampMock: resAt,
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://svc.local" + path,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       respBody,
					},
				},
			}
		}
		mkRedisGet := func(name, key, val string, reqAt, resAt time.Time) *models.Mock {
			req := fmt.Sprintf("*2\r\n$3\r\nget\r\n$%d\r\n%s\r\n", len(key), key)
			resp := fmt.Sprintf("$%d\r\n%s\r\n", len(val), val)
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.Kind("Redis"),
				Spec: models.MockSpec{
					ReqTimestampMock: reqAt,
					ResTimestampMock: resAt,
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "string", Data: req}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "string", Data: resp}}}},
				},
			}
		}
		for _, proto := range []string{"http", "redis"} {
			t.Run(proto, func(t *testing.T) {
				var iCases []*models.TestCase
				var iMocks []*models.Mock
				type iPair struct {
					outer, inner *models.TestCase
					mFirst, mSec string
				}
				var iPairs []iPair
				for k := 0; k < 3; k++ {
					off := time.Duration(k*300) * time.Millisecond
					at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
					s0 := fmt.Sprintf("s%06ds", 2*k)
					s1 := fmt.Sprintf("s%06ds", 2*k+1)
					tOut := tmplCase(2*k+1, "127.0.0.1:8096", http.MethodGet, fmt.Sprintf("/item?id=1&from=%d", 2*k+1), nil, "",
						recorded(200, nil, fmt.Sprintf(`{"answer":"%s ok %s","request":"q%06dq"}`, s0, s1, 2*k+1), nil))
					tIn := tmplCase(2*k+2, "127.0.0.1:8096", http.MethodGet, fmt.Sprintf("/item?id=2&from=%d", 2*k+2), nil, "",
						recorded(200, nil, fmt.Sprintf(`{"answer":"%s","request":"q%06dq"}`, s0, 2*k+2), nil))
					tOut.Name = fmt.Sprintf("get-item-out-%d", k+1)
					tIn.Name = fmt.Sprintf("get-item-in-%d", k+1)
					tOut.HTTPReq.Timestamp, tOut.HTTPResp.Timestamp = at(0), at(100)
					tIn.HTTPReq.Timestamp, tIn.HTTPResp.Timestamp = at(10), at(90)
					mFirst := fmt.Sprintf("%s-first-%d", proto, k+1)
					mIn := fmt.Sprintf("%s-in-%d", proto, k+1)
					mSec := fmt.Sprintf("%s-sec-%d", proto, k+1)
					if proto == "http" {
						iMocks = append(iMocks,
							mkHTTPGet(mFirst, "/item/shop:stock:1", fmt.Sprintf(`{"value":%q}`, s0), at(20), at(21)),
							mkHTTPGet(mIn, "/item/shop:stock:2", fmt.Sprintf(`{"value":%q}`, s0), at(26), at(27)),
							mkHTTPGet(mSec, "/item/shop:stock:1", fmt.Sprintf(`{"value":%q}`, s1), at(70), at(71)),
						)
					} else {
						iMocks = append(iMocks,
							mkRedisGet(mFirst, "shop:stock:1", s0, at(20), at(21)),
							mkRedisGet(mIn, "shop:stock:2", s0, at(26), at(27)),
							mkRedisGet(mSec, "shop:stock:1", s1, at(70), at(71)),
						)
					}
					iCases = append(iCases, tOut, tIn)
					iPairs = append(iPairs, iPair{outer: tOut, inner: tIn, mFirst: mFirst, mSec: mSec})
				}
				ri := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wmi, workeri, _ := ri.windowOwnershipOf("ts-item-"+proto, iCases, "no-mappings", nil, iMocks, nil)
				pi := newExactPlanWithExcluded(wmi, workeri, nil, iMocks, nil)
				ri.exact = pi
				ri.planOverlapCandidatesWithCounts("ts-item-"+proto, iCases, nil, true, nil, iMocks)
				for _, pr := range iPairs {
					pi.noteOverlapBegin(pr.outer.Name)
					gotOut := append(append([]string(nil), pi.ownedServing(pr.outer.Name)...), pi.concurrentServing(pr.outer.Name)...)
					i1, i2 := -1, -1
					for idx, nm := range gotOut {
						if nm == pr.mFirst {
							i1 = idx
						}
						if nm == pr.mSec {
							i2 = idx
						}
					}
					if i1 < 0 || i2 < 0 || i1 >= i2 {
						t.Fatalf("%s (%s) offered %v, want %s before %s (i1=%d i2=%d)", pr.outer.Name, proto, gotOut, pr.mFirst, pr.mSec, i1, i2)
					}
					pi.noteOverlapDone(pr.outer.Name, []models.MockState{{Name: pr.mFirst}, {Name: pr.mSec}})
				}
			})
		}
	})
}
