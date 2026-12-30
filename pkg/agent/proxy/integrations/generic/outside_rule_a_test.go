package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestGeneric_OutsideRuleASecondLook(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)

	mkSessionText := func(name, req, resp string, filtered bool, at time.Time) *models.Mock {
		lt := models.LifetimeSession
		if filtered {
			lt = models.LifetimePerTest
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lt,
			},
		}
	}
	mkSessionBin := func(name string, req []byte, resp string, filtered bool, at time.Time) *models.Mock {
		lt := models.LifetimeSession
		if filtered {
			lt = models.LifetimePerTest
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lt,
			},
		}
	}
	setupOutside := func(t *testing.T, filt, unf, recordedAll []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		if len(recordedAll) > 0 {
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range recordedAll {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
		}
		mm.SetMocksWithWindow(filt, unf, models.BaseTime, recAt.Add(time.Hour))
		names := make([]string, 0, len(filt)+len(unf))
		for _, m := range filt {
			names = append(names, m.Name)
		}
		for _, m := range unf {
			names = append(names, m.Name)
		}
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	// 1. Renamed login outside a test -> served with notice.
	t.Run("renamed_login_outside_test_served_with_notice", func(t *testing.T) {
		recSTOMP := []byte("CONNECT\naccept-version:1.2\nhost:localhost\nlogin:admin\npasscode:admin\n\n\x00")
		liveSTOMP := []byte("CONNECT\naccept-version:1.2\nhost:localhost\nlogin:artemis\npasscode:secret\n\n\x00")
		mLogin := mkSessionBin("outside-stomp-login", recSTOMP, "CONNECTED", false, recAt)
		mm := setupOutside(t, nil, []*models.Mock{mLogin}, []*models.Mock{mLogin})

		core, logs := observer.New(zapcore.InfoLevel)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveSTOMP}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CONNECTED" {
			t.Fatalf("renamed STOMP login outside test must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected Info notice for renamed login outside test")
		}

		recCH := mkClickHouseHello("clickhouse-go-v2-native-client-driver-x86_64-platform-standard-v2.24.0", "analytics", "default", "rec-pass")
		liveCH := mkClickHouseHello("clickhouse-go-v2-native-client-driver-x86_64-platform-standard-v2.24.0", "analytics_ci", "jenkins", "ci-pass")
		mCH := mkSessionBin("outside-ch-hello", recCH, "HELLO_OK", false, recAt)
		mmCH := setupOutside(t, nil, []*models.Mock{mCH}, []*models.Mock{mCH})
		coreCH, logsCH := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreCH), [][]byte{liveCH}, mmCH); err != nil || !ok || resp[0].Message[0].Data != "HELLO_OK" {
			t.Fatalf("renamed ClickHouse Hello outside test must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsCH.Len() == 0 {
			t.Fatalf("expected Info notice for renamed ClickHouse Hello outside test")
		}
	})

	// 2. Table/topic by day (clicks_2026_12_26 -> clicks_2026_12_27) outside a test -> served with notice.
	t.Run("table_and_topic_by_day_outside_test_served_with_notice", func(t *testing.T) {
		mWrite := mkSessionBin("outside-clicks-ins",
			[]byte("INSERT INTO clicks_2026_12_26 (event_id, page) VALUES ('ev-1', '/home')"),
			"INS_OK", false, recAt)
		mRead := mkSessionBin("outside-clicks-sel",
			[]byte("SELECT count() FROM clicks_2026_12_26 WHERE page = '/home'"),
			"CNT_42", false, recAt.Add(time.Second))
		mm := setupOutside(t, nil, []*models.Mock{mWrite, mRead}, []*models.Mock{mWrite, mRead})

		core, logs := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte("INSERT INTO clicks_2026_12_27 (event_id, page) VALUES ('ev-1', '/home')")}, mm); err != nil || !ok || resp[0].Message[0].Data != "INS_OK" {
			t.Fatalf("day-sharded table INSERT outside test must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte("SELECT count() FROM clicks_2026_12_27 WHERE page = '/home'")}, mm); err != nil || !ok || resp[0].Message[0].Data != "CNT_42" {
			t.Fatalf("day-sharded table SELECT outside test must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected Info notice for day-sharded table outside test")
		}
	})

	// 3. Changed number / changed text / one hour later / extra repeat write (one POST more)
	//    outside a test -> served with one notice per shape.
	t.Run("changed_number_text_hour_and_extra_repeat_write_outside_test_served", func(t *testing.T) {
		rec := `INSERT INTO audit_log (kind, seq, note, at) VALUES ('heartbeat', 100, 'boot sequence alpha', '2026-12-25T10:00:00Z')`
		m := mkSessionBin("outside-audit-1", []byte(rec), "AUDIT_OK", false, recAt)
		mm := setupOutside(t, nil, []*models.Mock{m}, []*models.Mock{m})

		core, logs := observer.New(zapcore.InfoLevel)
		lgr := zap.New(core)
		variants := []string{
			// Changed number
			`INSERT INTO audit_log (kind, seq, note, at) VALUES ('heartbeat', 205, 'boot sequence alpha', '2026-12-25T10:00:00Z')`,
			// Changed text
			`INSERT INTO audit_log (kind, seq, note, at) VALUES ('heartbeat', 100, 'boot sequence beta', '2026-12-25T10:00:00Z')`,
			// One hour later
			`INSERT INTO audit_log (kind, seq, note, at) VALUES ('heartbeat', 100, 'boot sequence alpha', '2026-12-26T11:00:00Z')`,
			// Extra repeat write ("one POST more")
			`INSERT INTO audit_log (kind, seq, note, at) VALUES ('heartbeat', 999, 'extra flush gamma', '2026-12-26T12:00:00Z')`,
		}
		for i, req := range variants {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, lgr, [][]byte{[]byte(req)}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "AUDIT_OK" {
				t.Fatalf("outside write variant %d must serve: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
		// One Info notice per shape (not 4 spammy notices).
		if logs.Len() != 1 {
			t.Fatalf("expected exactly 1 deduplicated Info notice for same shape, got %d", logs.Len())
		}
	})

	// 4. Non-consuming proof: outside-test call answered by Rule A's second look
	//    leaves recording X UNCONSUMED so X's own exact call arrives next and succeeds.
	t.Run("second_look_is_non_consuming_so_recording_remains_available_for_own_test", func(t *testing.T) {
		test0Start := recAt.Add(5 * time.Minute)
		test0End := recAt.Add(6 * time.Minute)
		test1Start := recAt.Add(10 * time.Minute)
		test1End := recAt.Add(11 * time.Minute)
		recX := `INSERT INTO background_scheduled_jobs (service_name, region_name, worker_pool, status_code, payload_note) VALUES ('orders-syncer', 'us-east-1', 'pool-primary', 'PENDING', 'scheduled job payload v1')`
		mX := mkSessionBin("test1-job-x", []byte(recX), "JOB_X_OK", true, test1Start.Add(time.Second))
		mX.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-0", Start: test0Start, End: test0End},
			{TestCase: "test-1", Start: test1Start, End: test1End},
		})
		mm.SetMocksWithWindow([]*models.Mock{mX}, nil, models.BaseTime, test1End.Add(time.Minute))
		mm.ServeExactTest("test-0", nil)
		mm.ReleaseExactTest("test-0", test0End.Add(time.Second))
		mm.ServeExactPool(models.PoolKeyNone, []string{mX.Name})

		// Outside call drifts slightly (>0.9 similarity) -> strict outside write cannot
		// steal test-1's in-window mock, so Rule A's second look answers NON-CONSUMINGLY.
		outsideDrift := `INSERT INTO background_scheduled_jobs (service_name, region_name, worker_pool, status_code, payload_note) VALUES ('orders-syncer', 'us-east-1', 'pool-primary', 'PENDING', 'scheduled job payload v2')`
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(outsideDrift)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "JOB_X_OK" {
			t.Fatalf("Rule A outside second look must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Verify mX is STILL unconsumed in OutsideTestPool and answers test-1's exact call!
		if mm.IsOutsidePoolUsed(mX.Name) {
			t.Fatalf("Rule A second look MUST NOT consume %s in OutsideTestPool", mX.Name)
		}
		mm.SetMocksWithWindow([]*models.Mock{mX}, nil, test1Start, test1End)
		mm.ServeExactTest("test-1", []*models.Mock{mX})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(recX)}, mm); err != nil || !ok || resp[0].Message[0].Data != "JOB_X_OK" {
			t.Fatalf("test-1's own exact call for unconsumed mX must succeed: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	// 5. Guard (b) refusal: live call carries a customer/tenant value known from
	//    ANOTHER recording -> REFUSED even in Rule A.
	t.Run("guard_b_refuses_known_other_tenant_outside_test", func(t *testing.T) {
		mTenantA := mkSessionText("outside-tenant-a",
			`{"op":"sync","tenant":"tenant_alpha","payload":"metrics batch flush"}`,
			"ALPHA_OK", false, recAt)
		// tenant_beta exists in another recording (e.g. Test 2) in SetRecordedAll, NOT in outside pool.
		mTenantB := mkSessionText("test2-tenant-b",
			`{"op":"sync","tenant":"tenant_beta","payload":"metrics batch flush"}`,
			"BETA_OK", true, recAt.Add(time.Minute))

		mm := setupOutside(t, nil, []*models.Mock{mTenantA}, []*models.Mock{mTenantA, mTenantB})
		liveTenantB := `{"op":"sync","tenant":"tenant_beta","payload":"metrics batch flush"}`
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveTenantB)}, mm); err == nil && ok {
			t.Fatalf("Guard (b) MUST refuse outside call with tenant_beta known from another recording, got resp=%+v", resp)
		}
	})

	// 6. Guard (c) refusal: outside-test READ of table/statement/key "orders"
	//    when only "users" is recorded -> REFUSED even in Rule A.
	t.Run("guard_c_refuses_read_of_different_table_or_key_outside_test", func(t *testing.T) {
		mUsersSQL := mkSessionText("outside-sel-users",
			"SELECT id, email, created_at FROM users WHERE active = 1 LIMIT 50",
			"USERS_ROWS", false, recAt)
		mmSQL := setupOutside(t, nil, []*models.Mock{mUsersSQL}, []*models.Mock{mUsersSQL})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT id, email, created_at FROM orders WHERE active = 1 LIMIT 50")}, mmSQL); err == nil && ok {
			t.Fatalf("Guard (c) MUST refuse outside SQL SELECT on orders when only users is recorded, got resp=%+v", resp)
		}

		// Same check for ClickHouse Native Query read.
		chUsers := mkClickHouseQuery("qid-u", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", "SELECT id, email FROM users WHERE active = 1")
		chOrders := mkClickHouseQuery("qid-o", "default", "127.0.0.1:41002", "john", "laptop", "clickhouse-go", "SELECT id, email FROM orders WHERE active = 1")
		mCHUsers := mkSessionBin("outside-ch-users", chUsers, "CH_USERS", false, recAt)
		mmCH := setupOutside(t, nil, []*models.Mock{mCHUsers}, []*models.Mock{mCHUsers})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chOrders}, mmCH); err == nil && ok {
			t.Fatalf("Guard (c) MUST refuse outside ClickHouse SELECT on orders when only users is recorded, got resp=%+v", resp)
		}

		// Same check for key/path read (GET /v1/orders vs GET /v1/users).
		mKVUsers := mkSessionText("outside-kv-users", "GET /v1/users/summary\r\n", "USERS_SUM", false, recAt)
		mmKV := setupOutside(t, nil, []*models.Mock{mKVUsers}, []*models.Mock{mKVUsers})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET /v1/orders/summary\r\n")}, mmKV); err == nil && ok {
			t.Fatalf("Guard (c) MUST refuse outside GET /v1/orders/summary when only /v1/users/summary is recorded, got resp=%+v", resp)
		}
	})

	// 7. Inside an open test: Rule A NEVER runs (strict refusals stay 100% unchanged).
	t.Run("inside_open_test_rule_a_never_runs", func(t *testing.T) {
		rec := `INSERT INTO audit_log (kind, status) VALUES ('order', 'PAID')`
		liveDiff := `INSERT INTO audit_log (kind, status) VALUES ('order', 'REFUNDED')`
		m := mkSessionText("in-test-audit", rec, "OK", true, recAt)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-in-test-strict", []*models.Mock{m})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveDiff)}, mm); err == nil && ok {
			t.Fatalf("inside open test, changed status PAID->REFUNDED MUST still refuse (Rule A never runs inside tests), got resp=%+v", resp)
		}
		// Exact call consumes m; a byte-equal bare-receipt write confirms on
		// write with a bare receipt ("OK") is confirmed and repeatable (matching
		// 3.13.23), while a byte-equal write returning data ("ID=42") MUST still
		// refuse once its own recording is used up.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(rec)}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "OK" {
			t.Fatalf("inside open test exact bare-receipt write must serve once: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(rec)}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "OK" {
			t.Fatalf("inside open test extra repeat of bare-receipt write (OK) MUST confirm (10:08 / 10:23 #2): ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Data-bearing write ("ID=42"): exact call consumes once; extra repeat inside open test MUST refuse.
		mData := mkSessionText("in-test-audit-data", rec, "ID=42", true, recAt)
		mmData := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmData.Close)
		mmData.SetExactMatching(true)
		mmData.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmData.SetMocksWithWindow([]*models.Mock{mData}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmData.ServeExactTest("T-in-test-strict-data", []*models.Mock{mData})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(rec)}, mmData); err != nil || !ok || decodeGenericRespData(t, resp) != "ID=42" {
			t.Fatalf("inside open test exact data write must serve once: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(rec)}, mmData); err == nil && ok {
			t.Fatalf("inside open test extra repeat of data-bearing write (ID=42) MUST refuse, got resp=%+v", resp)
		}
	})

	// 8. "ONLY ONE VALUE" exception (row onlyone) + contrast rows:
	//    - Single recorded value env='prod' on settings -> live env='ci' SERVED with notice.
	//    - Two distinct values env='prod' & env='staging' on settings -> live env='qa' REFUSED.
	//    - Single recorded value env='prod' on settings, live env='other_env' where 'other_env'
	//      is KNOWN from another recording -> REFUSED.
	//    - Write to different table (INSERT INTO orders vs only INSERT INTO users recorded) -> REFUSED.
	t.Run("only_one_value_exception_and_contrast_rows", func(t *testing.T) {
		chProd := mkClickHouseQuery("qid-oo-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, val, updated_at FROM settings WHERE env = 'prod' AND service = 'billing-api' AND active = 1")
		chStaging := mkClickHouseQuery("qid-oo-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, val, updated_at FROM settings WHERE env = 'staging' AND service = 'billing-api' AND active = 1")
		chCI := mkClickHouseQuery("qid-oo-3", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, val, updated_at FROM settings WHERE env = 'ci' AND service = 'billing-api' AND active = 1")
		chQA := mkClickHouseQuery("qid-oo-4", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, val, updated_at FROM settings WHERE env = 'qa' AND service = 'billing-api' AND active = 1")
		chOtherKnown := mkClickHouseQuery("qid-oo-5", "default", "127.0.0.1:52003", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, val, updated_at FROM settings WHERE env = 'other_env' AND service = 'billing-api' AND active = 1")

		// (a) Only one distinct value ('prod') recorded -> env='ci' SERVED with notice.
		mProd := mkSessionBin("ch-settings-prod", chProd, "SETTINGS_PROD", false, recAt)
		mmOne := setupOutside(t, nil, []*models.Mock{mProd}, []*models.Mock{mProd})
		coreOne, logsOne := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreOne), [][]byte{chCI}, mmOne); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "SETTINGS_PROD" {
			t.Fatalf("onlyone startup read env='ci' with only env='prod' recorded must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsOne.Len() == 0 {
			t.Fatalf("expected Info notice for onlyone startup read")
		}

		// (b) Contrast: two distinct values ('prod' and 'staging') recorded -> env='qa' REFUSED.
		mProd2 := mkSessionBin("ch-settings-prod-2", chProd, "SETTINGS_PROD", false, recAt)
		mStag := mkSessionBin("ch-settings-staging", chStaging, "SETTINGS_STAGING", false, recAt.Add(time.Second))
		mmTwo := setupOutside(t, nil, []*models.Mock{mProd2, mStag}, []*models.Mock{mProd2, mStag})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chQA}, mmTwo); err == nil && ok {
			t.Fatalf("two distinct recorded values ('prod','staging') MUST refuse env='qa', got resp=%+v", resp)
		}

		// (c) Contrast: only 'prod' recorded on settings, but 'other_env' is KNOWN from another recording -> REFUSED.
		mProd3 := mkSessionBin("ch-settings-prod-3", chProd, "SETTINGS_PROD", false, recAt)
		mKnownOther := mkSessionText("other-rec-env", `{"env":"other_env","kind":"other"}`, "OK", true, recAt.Add(time.Minute))
		mmKnown := setupOutside(t, nil, []*models.Mock{mProd3}, []*models.Mock{mProd3, mKnownOther})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chOtherKnown}, mmKnown); err == nil && ok {
			t.Fatalf("onlyone MUST refuse when live value 'other_env' is known from another recording, got resp=%+v", resp)
		}

		// (d) Same-thing guard on writes: INSERT INTO orders vs only INSERT INTO users recorded -> REFUSED.
		mInsUsers := mkSessionText("outside-ins-users",
			"INSERT INTO users (id, email, status) VALUES (1, 'a@example.com', 'active')",
			"INS_USERS_OK", false, recAt)
		mmIns := setupOutside(t, nil, []*models.Mock{mInsUsers}, []*models.Mock{mInsUsers})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("INSERT INTO orders (id, email, status) VALUES (1, 'a@example.com', 'active')")}, mmIns); err == nil && ok {
			t.Fatalf("same-thing guard MUST refuse outside INSERT INTO orders when only INSERT INTO users is recorded, got resp=%+v", resp)
		}

		// (e) Two-key config loader (per-place "only one value"):
		//     pool has env='dev' AND name='timeout' + env='dev' AND name='region'.
		//     Live env='ci' AND name='timeout' -> SERVED (TIMEOUT_30S) with notice!
		//     Live env='ci' AND name='region'  -> SERVED (REGION_EU)!
		//     Contrast: env recorded with BOTH 'dev' and 'staging' -> REFUSED!
		chDevTimeout := mkClickHouseQuery("qid-2k-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, value, updated_at FROM settings WHERE env = 'dev' AND name = 'timeout' AND active = 1")
		chDevRegion := mkClickHouseQuery("qid-2k-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, value, updated_at FROM settings WHERE env = 'dev' AND name = 'region' AND active = 1")
		chStagTimeout := mkClickHouseQuery("qid-2k-3", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, value, updated_at FROM settings WHERE env = 'staging' AND name = 'timeout' AND active = 1")
		chCITimeout := mkClickHouseQuery("qid-2k-4", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, value, updated_at FROM settings WHERE env = 'ci' AND name = 'timeout' AND active = 1")
		chCIRegion := mkClickHouseQuery("qid-2k-5", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, value, updated_at FROM settings WHERE env = 'ci' AND name = 'region' AND active = 1")

		mDevTimeout := mkSessionBin("ch-cfg-dev-timeout", chDevTimeout, "TIMEOUT_30S", false, recAt)
		mDevRegion := mkSessionBin("ch-cfg-dev-region", chDevRegion, "REGION_EU", false, recAt.Add(time.Second))
		mmTwoKey := setupOutside(t, nil, []*models.Mock{mDevTimeout, mDevRegion}, []*models.Mock{mDevTimeout, mDevRegion})
		core2K, logs2K := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core2K), [][]byte{chCITimeout}, mmTwoKey); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TIMEOUT_30S" {
			t.Fatalf("two-key config env='ci' name='timeout' must serve TIMEOUT_30S: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logs2K.Len() == 0 {
			t.Fatalf("expected Info notice for two-key config env='ci'")
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core2K), [][]byte{chCIRegion}, mmTwoKey); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "REGION_EU" {
			t.Fatalf("two-key config env='ci' name='region' must serve REGION_EU: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: two distinct env values ('dev', 'staging') -> REFUSED.
		mDevT2 := mkSessionBin("ch-cfg-dev-t2", chDevTimeout, "TIMEOUT_30S", false, recAt)
		mStagT2 := mkSessionBin("ch-cfg-stag-t2", chStagTimeout, "TIMEOUT_60S", false, recAt.Add(time.Second))
		mmTwoEnv := setupOutside(t, nil, []*models.Mock{mDevT2, mStagT2}, []*models.Mock{mDevT2, mStagT2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chCITimeout}, mmTwoEnv); err == nil && ok {
			t.Fatalf("two distinct env values ('dev','staging') MUST refuse env='ci', got resp=%+v", resp)
		}

		// (f) ClickHouse poller with {from:UInt32} epoch parameter + log_comment + SQL comment:
		//     2 recorded polls with different epochs and log_comment request IDs -> live poll SERVED.
		chPoll1 := mkClickHouseQueryFull(false, "qid-ep-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "log_comment", value: "'req-aaa11111'"}},
			"SELECT id FROM events /* 'comment-quote' */ WHERE ts >= {from:UInt32}",
			[]chKV{{key: "from", value: "'1766738100'"}}, nil)
		chPoll2 := mkClickHouseQueryFull(false, "qid-ep-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "log_comment", value: "'req-bbb22222'"}},
			"SELECT id FROM events /* 'comment-quote' */ WHERE ts >= {from:UInt32}",
			[]chKV{{key: "from", value: "'1766738130'"}}, nil)
		chPollLive := mkClickHouseQueryFull(false, "qid-ep-3", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			[]chKV{{key: "log_comment", value: "'req-ccc33333'"}},
			"SELECT id FROM events /* 'comment-quote' */ WHERE ts >= {from:UInt32}",
			[]chKV{{key: "from", value: "'1766738190'"}}, nil)
		mPoll1 := mkSessionBin("ch-poll-ep-1", chPoll1, "POLL_1", false, recAt)
		mPoll2 := mkSessionBin("ch-poll-ep-2", chPoll2, "POLL_2", false, recAt.Add(time.Second))
		mmPoll := setupOutside(t, nil, []*models.Mock{mPoll1, mPoll2}, []*models.Mock{mPoll1, mPoll2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chPollLive}, mmPoll); err != nil || !ok || len(resp) == 0 || (resp[0].Message[0].Data != "POLL_1" && resp[0].Message[0].Data != "POLL_2") {
			t.Fatalf("ClickHouse epoch-param + log_comment poller must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (g) JSON protocol read with changing nanoid requestId (2 polls recorded) -> SERVED.
		mJSON1 := mkSessionBin("json-read-1", []byte(`{"op":"read","table":"config","requestId":"V1StGXR8_Z5jdHi6B-myT","scope":"global"}`), "CFG_1", false, recAt)
		mJSON2 := mkSessionBin("json-read-2", []byte(`{"op":"read","table":"config","requestId":"K8MnPqR4_W2xcVb9N-qzA","scope":"global"}`), "CFG_2", false, recAt.Add(time.Second))
		mmJSON := setupOutside(t, nil, []*models.Mock{mJSON1, mJSON2}, []*models.Mock{mJSON1, mJSON2})
		liveJSON := `{"op":"read","table":"config","requestId":"X9KpM2nQ7_L3vcRw8-abZ","scope":"global"}`
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveJSON)}, mmJSON); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CFG_1" {
			t.Fatalf("JSON read with changing nanoid requestId must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (h) Worker reading WHERE owner='<pod>' AND queue='emails' + 'reports'
		//     with a new pod name -> SERVED (only one recorded owner value at place 0).
		mPod1 := mkSessionBin("worker-pod-emails", []byte("SELECT id FROM jobs WHERE owner = 'worker-pod-7d8f9a' AND queue = 'emails'"), "EMAIL_JOBS", false, recAt)
		mPod2 := mkSessionBin("worker-pod-reports", []byte("SELECT id FROM jobs WHERE owner = 'worker-pod-7d8f9a' AND queue = 'reports'"), "REPORT_JOBS", false, recAt.Add(time.Second))
		mmPod := setupOutside(t, nil, []*models.Mock{mPod1, mPod2}, []*models.Mock{mPod1, mPod2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT id FROM jobs WHERE owner = 'worker-pod-9c2b1e' AND queue = 'emails'")}, mmPod); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "EMAIL_JOBS" {
			t.Fatalf("worker pod rename with two queues must serve EMAIL_JOBS: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	// 9. Repeated start-up read with changed host/port returns 1, 2, 3, 3, 3
	//    via the separate per-set second-look ledger WITHOUT consuming recordings.
	t.Run("repeated_startup_read_returns_1_2_3_3_3_without_consuming", func(t *testing.T) {
		sql := "SELECT status FROM system.dictionaries WHERE name = 'geo'"
		recPoll := mkClickHouseQuery("qid-poll-rec", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go", sql)
		m1 := mkSessionBin("startup-dict-1", recPoll, "LOADING", false, recAt)
		m2 := mkSessionBin("startup-dict-2", recPoll, "LOADING", false, recAt.Add(time.Second))
		m3 := mkSessionBin("startup-dict-3", recPoll, "LOADED", false, recAt.Add(2*time.Second))
		mm := setupOutside(t, nil, []*models.Mock{m1, m2, m3}, []*models.Mock{m1, m2, m3})

		want := []string{"LOADING", "LOADING", "LOADED", "LOADED", "LOADED"}
		for i, w := range want {
			livePoll := mkClickHouseQuery("qid-poll-live", "default", "127.0.0.1:59001", "app", "container-99a1", "clickhouse-go", sql)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePoll}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("poll %d/5: got ok=%v resp=%+v err=%v, want %q", i+1, ok, resp, err, w)
			}
		}
		// Recordings must remain unconsumed in OutsideTestPool and still serve an open test.
		for _, m := range []*models.Mock{m1, m2, m3} {
			if mm.IsOutsidePoolUsed(m.Name) {
				t.Fatalf("second look MUST NOT consume %s in OutsideTestPool", m.Name)
			}
		}
		mm.ServeExactTest("T-after-startup", []*models.Mock{m1})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{recPoll}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOADING" {
			t.Fatalf("exact in-test call for unconsumed m1 must succeed: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	// 9b. ClickHouse numeric query parameters ({id:UInt64}) with identical SQL
	//     and new client port/host: exact-matching parameter strictly beats the
	//     other id across repeated and reversed calls (1, 1, 2, 2, 1 and 2, 1).
	t.Run("clickhouse_numeric_query_param_each_id_gets_own_answer", func(t *testing.T) {
		sql := "SELECT plan FROM tenants WHERE id = {id:UInt64}"
		recID1 := mkClickHouseQueryFull(false, "qid-t1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			nil, sql, []chKV{{key: "id", value: "'1'"}}, nil)
		recID2 := mkClickHouseQueryFull(false, "qid-t2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			nil, sql, []chKV{{key: "id", value: "'2'"}}, nil)
		mT1 := mkSessionBin("ch-tenant-1", recID1, "plan-1", false, recAt)
		mT2 := mkSessionBin("ch-tenant-2", recID2, "plan-2", false, recAt.Add(time.Second))
		mm := setupOutside(t, nil, []*models.Mock{mT1, mT2}, []*models.Mock{mT1, mT2})

		ask := func(id, want string) {
			t.Helper()
			live := mkClickHouseQueryFull(false, "qid-live-"+id, "default", "127.0.0.1:59011", "jenkins", "ci-node", "clickhouse-go",
				nil, sql, []chKV{{key: "id", value: "'" + id + "'"}}, nil)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("tenant id=%s: got ok=%v resp=%+v err=%v, want %q", id, ok, resp, err, want)
			}
		}
		for _, pair := range [][2]string{
			{"1", "plan-1"},
			{"1", "plan-1"},
			{"2", "plan-2"},
			{"2", "plan-2"},
			{"1", "plan-1"},
		} {
			ask(pair[0], pair[1])
		}

		// Reversed / parallel order (2, 1) on fresh manager.
		mmRev := setupOutside(t, nil, []*models.Mock{mT1, mT2}, []*models.Mock{mT1, mT2})
		for _, pair := range [][2]string{{"2", "plan-2"}, {"1", "plan-1"}} {
			live := mkClickHouseQueryFull(false, "qid-rev-"+pair[0], "default", "127.0.0.1:59022", "jenkins", "ci-node", "clickhouse-go",
				nil, sql, []chKV{{key: "id", value: "'" + pair[0] + "'"}}, nil)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmRev)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != pair[1] {
				t.Fatalf("reversed tenant id=%s: got ok=%v resp=%+v err=%v, want %q", pair[0], ok, resp, err, pair[1])
			}
		}

		// Numeric ClickHouse custom setting (tenant_id=1 vs tenant_id=2):
		// reversed live calls 2, 1 each get their own answer.
		setSQL := "SELECT plan FROM tenants WHERE active = 1"
		recS1 := mkClickHouseQueryFull(false, "qid-s1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "tenant_id", value: "'1'"}}, setSQL, nil, nil)
		recS2 := mkClickHouseQueryFull(false, "qid-s2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			[]chKV{{key: "tenant_id", value: "'2'"}}, setSQL, nil, nil)
		mS1 := mkSessionBin("ch-set-tenant-1", recS1, "set-plan-1", false, recAt)
		mS2 := mkSessionBin("ch-set-tenant-2", recS2, "set-plan-2", false, recAt.Add(time.Second))
		mmSet := setupOutside(t, nil, []*models.Mock{mS1, mS2}, []*models.Mock{mS1, mS2})
		for _, pair := range [][2]string{{"2", "set-plan-2"}, {"1", "set-plan-1"}, {"2", "set-plan-2"}} {
			live := mkClickHouseQueryFull(false, "qid-sl-"+pair[0], "default", "127.0.0.1:59033", "jenkins", "ci-node", "clickhouse-go",
				[]chKV{{key: "tenant_id", value: "'" + pair[0] + "'"}}, setSQL, nil, nil)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmSet)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != pair[1] {
				t.Fatalf("custom setting tenant_id=%s: got ok=%v resp=%+v err=%v, want %q", pair[0], ok, resp, err, pair[1])
			}
		}
	})

	// 10. Quoted SQL table names, Cassandra CQL target guard, monthly & hourly
	//     tables (via MatchTableNameVerdict), numeric customer key non-masking,
	//     and per-statement+table Info notices.
	t.Run("quoted_tables_cassandra_monthly_hourly_numeric_key_and_distinct_notices", func(t *testing.T) {
		// (a) Backtick-quoted & double-quoted SQL tables: settings vs feature_flags -> REFUSED.
		chQuotedSet := mkClickHouseQuery("qid-q-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT id, val FROM `settings` WHERE active = 1")
		chQuotedFlags := mkClickHouseQuery("qid-q-2", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT id, val FROM `feature_flags` WHERE active = 1")
		mQSet := mkSessionBin("ch-quoted-settings", chQuotedSet, "SETTINGS_ROWS", false, recAt)
		mmQ := setupOutside(t, nil, []*models.Mock{mQSet}, []*models.Mock{mQSet})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chQuotedFlags}, mmQ); err == nil && ok {
			t.Fatalf("backtick-quoted `feature_flags` MUST refuse when only `settings` is recorded, got resp=%+v", resp)
		}

		mDQSet := mkSessionText("sql-dq-settings", `SELECT id, val FROM "settings" WHERE active = 1`, "SETTINGS_ROWS", false, recAt)
		mmDQ := setupOutside(t, nil, []*models.Mock{mDQSet}, []*models.Mock{mDQSet})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`SELECT id, val FROM "feature_flags" WHERE active = 1`)}, mmDQ); err == nil && ok {
			t.Fatalf(`double-quoted "feature_flags" MUST refuse when only "settings" is recorded, got resp=%+v`, resp)
		}

		// (b) Cassandra CQL QUERY frame (opcode 0x07): users vs feature_flags -> REFUSED.
		mkCQLQuery := func(q string) []byte {
			body := make([]byte, 4+len(q)+3)
			binary.BigEndian.PutUint32(body[0:4], uint32(len(q)))
			copy(body[4:], q)
			body[4+len(q)+1] = 0x01 // consistency ONE
			frame := make([]byte, 9+len(body))
			frame[0] = 0x04 // v4 request
			frame[4] = 0x07 // QUERY
			binary.BigEndian.PutUint32(frame[5:9], uint32(len(body)))
			copy(frame[9:], body)
			return frame
		}
		mCQLUsers := mkSessionBin("cql-sel-users", mkCQLQuery("SELECT id, email FROM ks.users WHERE active = true"), "CQL_USERS", false, recAt)
		mmCQL := setupOutside(t, nil, []*models.Mock{mCQLUsers}, []*models.Mock{mCQLUsers})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkCQLQuery("SELECT id, email FROM ks.flags WHERE active = true")}, mmCQL); err == nil && ok {
			t.Fatalf("Cassandra CQL SELECT on ks.flags MUST refuse when only ks.users is recorded, got resp=%+v", resp)
		}

		// (b2) LDAP SearchRequest base DN: dc=users vs dc=flags -> REFUSED.
		mkLDAPSearch := func(baseDN string) []byte {
			// SearchRequest body: baseObject OCTET STRING + minimal scope/deref/limits/filter tail.
			tail := []byte{0x0a, 0x01, 0x02, 0x0a, 0x01, 0x00, 0x02, 0x01, 0x00, 0x02, 0x01, 0x00, 0x01, 0x01, 0x00, 0x87, 0x0b}
			tail = append(tail, []byte("objectClass")...)
			tail = append(tail, 0x30, 0x00)
			opBody := make([]byte, 0, 2+len(baseDN)+len(tail))
			opBody = append(opBody, 0x04, byte(len(baseDN)))
			opBody = append(opBody, []byte(baseDN)...)
			opBody = append(opBody, tail...)
			msgBody := make([]byte, 0, 3+2+len(opBody))
			msgBody = append(msgBody, 0x02, 0x01, 0x02) // messageID = 2
			msgBody = append(msgBody, 0x63, byte(len(opBody)))
			msgBody = append(msgBody, opBody...)
			pkt := make([]byte, 0, 2+len(msgBody))
			pkt = append(pkt, 0x30, byte(len(msgBody)))
			pkt = append(pkt, msgBody...)
			return pkt
		}
		mLDAPUsers := mkSessionBin("ldap-search-users", mkLDAPSearch("ou=users,dc=example,dc=com"), "LDAP_USERS", false, recAt)
		mmLDAP := setupOutside(t, nil, []*models.Mock{mLDAPUsers}, []*models.Mock{mLDAPUsers})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkLDAPSearch("ou=flags,dc=example,dc=com")}, mmLDAP); err == nil && ok {
			t.Fatalf("LDAP SearchRequest on ou=flags MUST refuse when only ou=users is recorded, got resp=%+v", resp)
		}

		// (b3) AMQP queue.declare is NOT a login frame: different queue name -> REFUSED.
		mkAMQPQueueDeclare := func(queue string) []byte {
			payload := make([]byte, 0, 7+len(queue)+5)
			payload = append(payload, 0x00, 0x32, 0x00, 0x0a) // class 50 (queue), method 10 (declare)
			payload = append(payload, 0x00, 0x00)             // reserved1
			payload = append(payload, byte(len(queue)))
			payload = append(payload, []byte(queue)...)
			payload = append(payload, 0x02, 0x00, 0x00, 0x00, 0x00) // flags + empty args table
			frame := make([]byte, 0, 7+len(payload)+1)
			frame = append(frame, 0x01, 0x00, 0x01) // method frame, channel 1
			var lbuf [4]byte
			binary.BigEndian.PutUint32(lbuf[:], uint32(len(payload)))
			frame = append(frame, lbuf[:]...)
			frame = append(frame, payload...)
			frame = append(frame, 0xce) // frame-end
			return frame
		}
		mQDeclOrders := mkSessionBin("amqp-qdecl-orders", mkAMQPQueueDeclare("orders-events-queue"), "QDECL_ORDERS", false, recAt)
		mmQDecl := setupOutside(t, nil, []*models.Mock{mQDeclOrders}, []*models.Mock{mQDeclOrders})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPQueueDeclare("billing-events-queue")}, mmQDecl); err == nil && ok {
			t.Fatalf("AMQP queue.declare for billing-events-queue MUST refuse when only orders-events-queue is recorded, got resp=%+v", resp)
		}

		// (c) Monthly table (events_2026_12 -> events_2027_01) & hourly table
		//     (logs_2026_12_26_10 -> logs_2026_12_26_14) -> SERVED with notice.
		decAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		janNow := time.Date(2027, 1, 5, 14, 0, 0, 0, time.UTC)
		mMonth := mkSessionBin("outside-events-month",
			[]byte("SELECT count() FROM events_2026_12 WHERE kind = 'click'"), "CNT_DEC", false, decAt)
		mmMonth := setupOutside(t, nil, []*models.Mock{mMonth}, []*models.Mock{mMonth})
		mmMonth.SetAppClock(func(time.Time) (time.Time, bool) { return janNow, true })
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT count() FROM events_2027_01 WHERE kind = 'click'")}, mmMonth); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CNT_DEC" {
			t.Fatalf("monthly table events_2026_12 -> events_2027_01 must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		hourLiveNow := time.Date(2026, 12, 26, 14, 15, 0, 0, time.UTC)
		mHour := mkSessionBin("outside-logs-hour",
			[]byte("SELECT count() FROM logs_2026_12_26_10 WHERE level = 'error'"), "CNT_HR", false, decAt)
		mmHour := setupOutside(t, nil, []*models.Mock{mHour}, []*models.Mock{mHour})
		mmHour.SetAppClock(func(time.Time) (time.Time, bool) { return hourLiveNow, true })
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT count() FROM logs_2026_12_26_14 WHERE level = 'error'")}, mmHour); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CNT_HR" {
			t.Fatalf("hourly table logs_2026_12_26_10 -> logs_2026_12_26_14 must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (d) Plain numeric customer key IDs are NOT masked: cart:1001 vs cart:1002 -> REFUSED.
		mCart := mkSessionText("outside-cart-1001", "GET cart:1001\r\n", "CART_1001", false, recAt)
		mmCart := setupOutside(t, nil, []*models.Mock{mCart}, []*models.Mock{mCart})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET cart:1002\r\n")}, mmCart); err == nil && ok {
			t.Fatalf("numeric customer key cart:1002 MUST NOT match cart:1001, got resp=%+v", resp)
		}

		// (e) Distinct statement+table notice keys: ClickHouse SELECT on alpha and beta
		//     each emit their own Info notice (not collapsed into one generic_write notice).
		chAlphaRec := mkClickHouseQuery("qid-n-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, val, updated_at FROM alpha WHERE env = 'prod' AND service = 'billing-api' AND active = 1")
		chBetaRec := mkClickHouseQuery("qid-n-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT key, val, updated_at FROM beta WHERE env = 'prod' AND service = 'billing-api' AND active = 1")
		chAlphaLive := mkClickHouseQuery("qid-n-3", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, val, updated_at FROM alpha WHERE env = 'ci' AND service = 'billing-api' AND active = 1")
		chBetaLive := mkClickHouseQuery("qid-n-4", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			"SELECT key, val, updated_at FROM beta WHERE env = 'ci' AND service = 'billing-api' AND active = 1")
		mAlpha := mkSessionBin("ch-alpha", chAlphaRec, "ALPHA_VAL", false, recAt)
		mBeta := mkSessionBin("ch-beta", chBetaRec, "BETA_VAL", false, recAt.Add(time.Second))
		mmNot := setupOutside(t, nil, []*models.Mock{mAlpha, mBeta}, []*models.Mock{mAlpha, mBeta})
		coreNot, logsNot := observer.New(zapcore.InfoLevel)
		lgrNot := zap.New(coreNot)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, lgrNot, [][]byte{chAlphaLive}, mmNot); err != nil || !ok {
			t.Fatalf("alpha live read must serve: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, lgrNot, [][]byte{chBetaLive}, mmNot); err != nil || !ok {
			t.Fatalf("beta live read must serve: ok=%v err=%v", ok, err)
		}
		if logsNot.Len() != 2 {
			t.Fatalf("expected 2 distinct Info notices (one per statement+table alpha/beta), got %d", logsNot.Len())
		}
	})
}

type countingCrossPublishDB struct {
	*proxy.MockManager
	setGen            atomic.Uint64
	rangeGenericCalls atomic.Int32
	rangeAllCalls     atomic.Int32
	genericMocks      []*models.Mock
}

func (c *countingCrossPublishDB) RecordedSetGen() uint64 {
	return c.setGen.Load()
}

func (c *countingCrossPublishDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind == models.GENERIC {
		c.rangeGenericCalls.Add(1)
		for _, m := range c.genericMocks {
			mCopy := m
			if !visit(mCopy.Name, func() (*models.Mock, error) { return mCopy, nil }) {
				break
			}
		}
		return true, nil
	}
	return true, nil
}

func (c *countingCrossPublishDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	c.rangeAllCalls.Add(1)
	for _, m := range c.genericMocks {
		mCopy := m
		if !visit(mCopy.Name, func() (*models.Mock, error) { return mCopy, nil }) {
			break
		}
	}
	return true, nil
}

// TestGeneric_CrossTestNoReplyPublishCacheAvoidsRescan verifies the hunt-scale
// cache at protocol_helpers.go: repeated extra no-reply MQTT publishes scan
// RangeRecordedSet(models.GENERIC) ONCE per (root, RecordedSetGen), never call
// RangeAllRecordedSet when RangeRecordedSet succeeds, survive restages that
// keep RecordedSetGen unchanged, and rescan once RecordedSetGen advances.
func TestGeneric_CrossTestNoReplyPublishCacheAvoidsRescan(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkMQTTQoS0Local := func(topic, body string) []byte {
		rem := 2 + len(topic) + len(body)
		out := make([]byte, 0, 2+rem)
		out = append(out, 0x30)
		x := rem
		for {
			b := byte(x % 128)
			x /= 128
			if x > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if x == 0 {
				break
			}
		}
		out = append(out, byte(len(topic)>>8), byte(len(topic)))
		out = append(out, []byte(topic)...)
		out = append(out, []byte(body)...)
		return out
	}

	// Joined recording containing 4 QoS 0 publishes + PINGREQ -> PINGRESP.
	var joined []byte
	joined = append(joined, mkMQTTQoS0Local("events/audit", `{"id":"11111111-1111-4111-8111-111111111101","kind":"boot"}`)...)
	joined = append(joined, mkMQTTQoS0Local("events/audit", `{"id":"11111111-1111-4111-8111-111111111102","kind":"boot"}`)...)
	joined = append(joined, mkMQTTQoS0Local("events/audit", `{"id":"11111111-1111-4111-8111-111111111103","kind":"boot"}`)...)
	joined = append(joined, mkMQTTQoS0Local("events/audit", `{"id":"11111111-1111-4111-8111-111111111104","kind":"boot"}`)...)
	joined = append(joined, 0xc0, 0x00) // PINGREQ

	mJoined := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "test1-mqtt-joined-noreply",
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			ResTimestampMock: recAt.Add(time.Millisecond),
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(joined)}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte{0xd0, 0x00})}}}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	// Open test-2 with NO own publishes (so cross-test no-reply lookup runs).
	mm.SetMocksWithWindow(nil, nil, recAt.Add(time.Minute), recAt.Add(2*time.Minute))
	mm.ServeExactTest("test-2", nil)

	db := &countingCrossPublishDB{
		MockManager:  mm,
		genericMocks: []*models.Mock{mJoined},
	}
	db.setGen.Store(1)
	var _ integrations.RecordedSetRanger = db
	var _ integrations.RecordedSetGenReader = db

	// Warm KnownSet via DynamicValOptions first so rangeAllCalls below
	// measures ONLY cross-test publish lookups, never one-time KnownSet init.
	_ = integrations.DynamicValOptions(db, time.Time{})
	db.rangeAllCalls.Store(0)

	// Send 3 separate extra no-reply publishes in test-2 -> all 3 served,
	// RangeRecordedSet(GENERIC) scanned ONCE, RangeAllRecordedSet NEVER called.
	for i := 1; i <= 3; i++ {
		live := mkMQTTQoS0Local("events/audit", `{"id":"22222222-2222-4222-8222-22222222220`+string(rune('0'+i))+`","kind":"boot"}`)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, db); err != nil || !ok {
			t.Fatalf("extra no-reply publish %d/3 must serve from cached cross-test joined mock: ok=%v err=%v", i, ok, err)
		}
	}
	if got := db.rangeGenericCalls.Load(); got != 1 {
		t.Fatalf("expected RangeRecordedSet(GENERIC) to be called ONCE across 3 extra publishes, got %d", got)
	}
	if got := db.rangeAllCalls.Load(); got != 0 {
		t.Fatalf("expected RangeAllRecordedSet to be called 0 times when RangeRecordedSet succeeds, got %d", got)
	}

	// Restaging mocks WITHOUT advancing RecordedSetGen keeps the cache warm.
	mm.SetMocksWithWindow(nil, nil, recAt.Add(2*time.Minute), recAt.Add(3*time.Minute))
	mm.ServeExactTest("test-3", nil)
	live4 := mkMQTTQoS0Local("events/audit", `{"id":"22222222-2222-4222-8222-222222222204","kind":"boot"}`)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live4}, db); err != nil || !ok {
		t.Fatalf("4th publish after same-gen restage must serve from warm cache: ok=%v err=%v", ok, err)
	}
	if got := db.rangeGenericCalls.Load(); got != 1 {
		t.Fatalf("same-gen restage must keep cache warm (scan count=1), got %d", got)
	}

	// Advancing RecordedSetGen invalidates cache and triggers exactly one rescan.
	db.setGen.Store(2)
	live5 := mkMQTTQoS0Local("events/audit", `{"id":"22222222-2222-4222-8222-222222222205","kind":"boot"}`)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live5}, db); err != nil || !ok {
		t.Fatalf("publish after RecordedSetGen bump must rescan and serve: ok=%v err=%v", ok, err)
	}
	if got := db.rangeGenericCalls.Load(); got != 2 {
		t.Fatalf("RecordedSetGen bump must trigger exactly 1 rescan (total=2), got %d", got)
	}
}

func mkAMQPQueueDeclareFrameForTest(queue string) []byte {
	payload := make([]byte, 0, 7+len(queue)+5)
	payload = append(payload, 0x00, 0x32, 0x00, 0x0a) // class 50 (queue), method 10 (declare)
	payload = append(payload, 0x00, 0x00)             // reserved1
	payload = append(payload, byte(len(queue)))
	payload = append(payload, []byte(queue)...)
	payload = append(payload, 0x02, 0x00, 0x00, 0x00, 0x00) // flags + empty args table
	frame := make([]byte, 0, 7+len(payload)+1)
	frame = append(frame, 0x01, 0x00, 0x01) // method frame, channel 1
	var lbuf [4]byte
	binary.BigEndian.PutUint32(lbuf[:], uint32(len(payload)))
	frame = append(frame, lbuf[:]...)
	frame = append(frame, payload...)
	frame = append(frame, 0xce) // frame-end
	return frame
}

// TestGeneric_AMQPAppMadeQueueNames20K verifies that outside-test AMQP
// queue.declare accepts 20,000 generated Spring anonymous queues (including
// all-lowercase / zero-digit 22-char base64url suffixes) and 20,000 generated
// Kubernetes pod queues (including letters-only pod suffixes xkwlp vs bcdfg)
// with zero refusals, while keeping plain distinct queues refused.
func TestGeneric_AMQPAppMadeQueueNames20K(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkAMQPMock := func(name string, req []byte, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}
	setup := func(m *models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{m.Name})
		return mm
	}

	// 1. 20,000 Spring anonymous queues: recorded suffix has NO digit and is
	//    mixed-case; live suffixes include random base64url + explicit all-lower
	//    and zero-digit edge cases.
	recSpring := mkAMQPQueueDeclareFrameForTest("inventory-reservation-events.anonymous.AbCdEfGhIjKlMnOpQrStUv")
	mmSpring := setup(mkAMQPMock("spring-anon-q", recSpring, "QDECL_SPRING_OK"))
	const b64url = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	rng := rand.New(rand.NewSource(42))
	var suf [22]byte
	edgeSpring := []string{
		"inventory-reservation-events.anonymous.abcdefghijklmnopqrstuv",
		"inventory-reservation-events.anonymous.ZyXwVuTsRqPoNmLkJiHgFe",
		"inventory-reservation-events.anonymous.qwertyuiopasdfghjklzxc",
	}
	for _, q := range edgeSpring {
		live := mkAMQPQueueDeclareFrameForTest(q)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmSpring); err != nil || !ok {
			t.Fatalf("Spring anonymous edge queue %q refused: ok=%v err=%v", q, ok, err)
		}
	}
	springRefused := 0
	for i := 0; i < 20000; i++ {
		for j := range suf {
			suf[j] = b64url[rng.Intn(len(b64url))]
		}
		live := mkAMQPQueueDeclareFrameForTest("inventory-reservation-events.anonymous." + string(suf[:]))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmSpring); err != nil || !ok {
			springRefused++
		}
	}
	if springRefused != 0 {
		t.Fatalf("expected 0 refusals across 20,000 Spring anonymous queues, got %d", springRefused)
	}

	// 2. 20,000 Kubernetes pod queues including letters-only pod suffixes (xkwlp vs bcdfg).
	const podQueuePrefix = "com.example.platform.events.cache-invalidation.inventory.app-deploy-"
	recPod := mkAMQPQueueDeclareFrameForTest(podQueuePrefix + "7d9f8c6b54-xkwlp")
	mmPod := setup(mkAMQPMock("k8s-pod-q", recPod, "QDECL_POD_OK"))
	edgePods := []string{
		podQueuePrefix + "7d9f8c6b54-bcdfg",
		podQueuePrefix + "9b2c4d7f85-bcdfg",
		podQueuePrefix + "bcdfghjklm-mnpqr",
	}
	for _, q := range edgePods {
		live := mkAMQPQueueDeclareFrameForTest(q)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmPod); err != nil || !ok {
			t.Fatalf("K8s pod edge queue %q refused: ok=%v err=%v", q, ok, err)
		}
	}
	const k8sAlpha = "bcdfghjklmnpqrstvwxz2456789"
	podRefused := 0
	var rsBuf [10]byte
	var pBuf [5]byte
	for i := 0; i < 20000; i++ {
		rsLen := 8 + rng.Intn(3) // 8..10 chars
		for j := 0; j < rsLen; j++ {
			rsBuf[j] = k8sAlpha[rng.Intn(len(k8sAlpha))]
		}
		for j := 0; j < 5; j++ {
			pBuf[j] = k8sAlpha[rng.Intn(len(k8sAlpha))]
		}
		live := mkAMQPQueueDeclareFrameForTest(podQueuePrefix + string(rsBuf[:rsLen]) + "-" + string(pBuf[:]))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmPod); err != nil || !ok {
			podRefused++
		}
	}
	if podRefused != 0 {
		t.Fatalf("expected 0 refusals across 20,000 K8s pod queues, got %d", podRefused)
	}

	// 3. Plain distinct queue names (including word-shaped 7..10 + 5 segments)
	//    remain REFUSED; Spring AMQP spring.gen-<22> queues are SERVED.
	recPlain := mkAMQPQueueDeclareFrameForTest("orders-events-queue")
	mmPlain := setup(mkAMQPMock("plain-orders-q", recPlain, "QDECL_ORDERS"))
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPQueueDeclareFrameForTest("billing-events-queue")}, mmPlain); err == nil && ok {
		t.Fatalf("distinct plain queues orders-events-queue vs billing-events-queue MUST refuse, got resp=%+v", resp)
	}
	recWord1 := mkAMQPQueueDeclareFrameForTest("order-created-event")
	mmWord1 := setup(mkAMQPMock("word-created-q", recWord1, "QDECL_CREATED"))
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPQueueDeclareFrameForTest("order-refunded-event")}, mmWord1); err == nil && ok {
		t.Fatalf("word-shaped queues order-created-event vs order-refunded-event MUST refuse, got resp=%+v", resp)
	}
	recWord2 := mkAMQPQueueDeclareFrameForTest("app-payments-queue")
	mmWord2 := setup(mkAMQPMock("word-payments-q", recWord2, "QDECL_PAYMENTS"))
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPQueueDeclareFrameForTest("app-shipping-queue")}, mmWord2); err == nil && ok {
		t.Fatalf("word-shaped queues app-payments-queue vs app-shipping-queue MUST refuse, got resp=%+v", resp)
	}
	// Spring AMQP spring.gen-<22> queue with standard queue arguments table (x-expires + x-dead-letter-exchange).
	mkAMQPSpringGenWithArgs := func(qName string) []byte {
		var args []byte
		addStrArg := func(k, v string) {
			args = append(args, byte(len(k)))
			args = append(args, k...)
			args = append(args, 'S')
			var lb [4]byte
			binary.BigEndian.PutUint32(lb[:], uint32(len(v)))
			args = append(args, lb[:]...)
			args = append(args, v...)
		}
		addStrArg("x-dead-letter-exchange", "platform.dead-letter.exchange")
		addStrArg("x-queue-type", "classic")
		var payload []byte
		payload = append(payload, 0x00, 0x32, 0x00, 0x0a) // class=50 (queue), method=10 (declare)
		payload = append(payload, 0x00, 0x00)             // ticket
		payload = append(payload, byte(len(qName)))
		payload = append(payload, qName...)
		payload = append(payload, 0x00) // flags
		var ab [4]byte
		binary.BigEndian.PutUint32(ab[:], uint32(len(args)))
		payload = append(payload, ab[:]...)
		payload = append(payload, args...)
		var frame []byte
		frame = append(frame, 0x01, 0x00, 0x01)
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(payload)))
		frame = append(frame, lb[:]...)
		frame = append(frame, payload...)
		return append(frame, 0xce)
	}
	recGen := mkAMQPSpringGenWithArgs("spring.gen-AbCdEfGhIjKlMnOpQrStUv")
	mmGen := setup(mkAMQPMock("spring-gen-q", recGen, "QDECL_GEN_OK"))
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPSpringGenWithArgs("spring.gen-abcdefghijklmnopqrstuv")}, mmGen); err != nil || !ok {
		t.Fatalf("Spring AMQP spring.gen-<22> queue must serve: ok=%v err=%v", ok, err)
	}
}

func mkTDSLogin7PacketForTest(pid uint32, host, user, pass, app, server, db string) []byte {
	return mkTDSLogin7PacketFullForTest(pid, 0, false, host, user, pass, app, server, db)
}

func mkTDSLogin7PacketFullForTest(pid uint32, tzOffset int32, withExtension bool, host, user, pass, app, server, db string) []byte {
	encUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:], v)
		}
		return b
	}
	encTDSPass := func(s string) []byte {
		b := encUTF16LE(s)
		for i, v := range b {
			b[i] = ((v << 4) | (v >> 4)) ^ 0xa5
		}
		return b
	}
	// Fixed Login7 header: 94 bytes.
	hdr := make([]byte, 94)
	binary.LittleEndian.PutUint32(hdr[4:8], 0x74000004) // TDS 7.4
	binary.LittleEndian.PutUint32(hdr[8:12], 4096)      // PacketSize
	binary.LittleEndian.PutUint32(hdr[12:16], 0x07000000)
	binary.LittleEndian.PutUint32(hdr[16:20], pid) // ClientPID
	if withExtension {
		hdr[27] |= 0x10 // fExtension
	}
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(tzOffset)) // ClientTimeZone
	binary.LittleEndian.PutUint32(hdr[32:36], 0x00000409)

	var data []byte
	addField := func(offPos int, b []byte, isBytes bool) {
		off := uint16(94 + len(data))
		binary.LittleEndian.PutUint16(hdr[offPos:offPos+2], off)
		if isBytes {
			binary.LittleEndian.PutUint16(hdr[offPos+2:offPos+4], uint16(len(b)))
		} else {
			binary.LittleEndian.PutUint16(hdr[offPos+2:offPos+4], uint16(len(b)/2))
		}
		data = append(data, b...)
	}
	addField(36, encUTF16LE(host), false)
	addField(40, encUTF16LE(user), false)
	addField(44, encTDSPass(pass), false)
	addField(48, encUTF16LE(app), false)
	addField(52, encUTF16LE(server), false)
	extSlotDataPos := -1
	if withExtension {
		extSlotDataPos = len(data)
		addField(56, make([]byte, 4), true)
	}
	addField(60, encUTF16LE("go-mssqldb"), false)
	addField(68, encUTF16LE(db), false)
	if withExtension {
		featOff := uint32(94 + len(data))
		binary.LittleEndian.PutUint32(data[extSlotDataPos:extSlotDataPos+4], featOff)
		data = append(data, 0xff) // FeatureExt terminator
	}

	body := append(hdr, data...)
	binary.LittleEndian.PutUint32(body[0:4], uint32(len(body)))

	pktLen := 8 + len(body)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x10 // TDS7 Login
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
	pkt[6] = 0x01 // packet ID
	copy(pkt[8:], body)
	return pkt
}

func mkBoltRunWithBookmarkForTest(cypher, bookmark string) []byte {
	encStr := func(s string) []byte {
		if len(s) < 16 {
			return append([]byte{0x80 | byte(len(s))}, []byte(s)...)
		}
		return append([]byte{0xd0, byte(len(s))}, []byte(s)...)
	}
	// RUN (0x10) with 3 fields: query string, empty params map (0xa0), extra map {"bookmarks":[bookmark]}.
	var msg []byte
	msg = append(msg, 0xb3, 0x10)
	msg = append(msg, encStr(cypher)...)
	msg = append(msg, 0xa0)                   // params: {}
	msg = append(msg, 0xa1)                   // extra: 1 entry
	msg = append(msg, encStr("bookmarks")...) // key "bookmarks"
	msg = append(msg, 0x91)                   // list of 1
	msg = append(msg, encStr(bookmark)...)    // bookmark string
	frame := make([]byte, 2+len(msg)+2)
	binary.BigEndian.PutUint16(frame[0:2], uint16(len(msg)))
	copy(frame[2:2+len(msg)], msg)
	return frame
}

// TestGeneric_CrossTestColdCacheClickHouseTDSLogin7AndBolt verifies Walk B1 + F3:
//
//	(a) ClickHouse SELECT recorded in T1, replayed in T2 ("only T2 runs") with new port/host -> SERVED.
//	(b) ClickHouse start-up SELECT (MetadataLifetimePerTest) spent at startup, asked again in T2 -> SERVED.
//	(c) SQL Server TDS Login7 recorded in T1, replayed in T2 with new PID & hostname -> SERVED;
//	    different username -> REFUSED.
//	(d) Neo4j Bolt read recorded in T1, replayed in T2 with new bookmark -> SERVED.
//	(e) NATS PING\r\n repeated twice in a test when recorded once -> SERVED.
func TestGeneric_CrossTestColdCacheClickHouseTDSLogin7AndBolt(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkBin := func(name string, req []byte, resp string, lt models.Lifetime, metaLT string, at time.Time) *models.Mock {
		meta := map[string]string{}
		if metaLT != "" {
			meta[models.MetadataLifetimeKey] = metaLT
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	// (a)+(c)+(d): T1 owns ClickHouse SELECT, TDS Login7, and Bolt read with bookmark.
	// Only T2 runs (with its own dummy mock).
	chT1 := mkClickHouseQuery("qid-ch-t1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
		"SELECT id, name, price FROM plans")
	chT2Live := mkClickHouseQuery("qid-ch-t2", "default", "127.0.0.1:59123", "ci", "container-9a8b", "clickhouse-go",
		"SELECT id, name, price FROM plans")

	tdsT1 := mkTDSLogin7PacketForTest(1234, "laptop", "app_a", "s3cr3t", "orders-svc", "sql01", "appdb")
	tdsT2Live := mkTDSLogin7PacketForTest(56789, "ci-container-99a1", "app_a", "s3cr3t", "orders-svc", "sql01", "appdb")
	tdsDiffUser := mkTDSLogin7PacketForTest(56790, "ci-container-99a1", "app_b", "s3cr3t", "orders-svc", "sql01", "appdb")
	tdsTediousT1 := mkTDSLogin7PacketFullForTest(2222, -120, true, "short", "ted_a", "s3cr3t", "node-svc", "sql01", "appdb")
	tdsTediousLongHost := mkTDSLogin7PacketFullForTest(3333, -120, true, "very-long-container-hostname-123", "ted_a", "s3cr3t", "node-svc", "sql01", "appdb")
	tdsTediousDiffTZ := mkTDSLogin7PacketFullForTest(4444, -60, true, "short", "ted_a", "s3cr3t", "node-svc", "sql01", "appdb")
	tdsTediousDiffTZ0 := mkTDSLogin7PacketFullForTest(4445, 0, true, "very-long-container-hostname-123", "ted_a", "s3cr3t", "node-svc", "sql01", "appdb")
	tdsTediousDiffUser := mkTDSLogin7PacketFullForTest(4446, -60, true, "short", "app_b", "s3cr3t", "node-svc", "sql01", "appdb")

	boltT1 := mkBoltRunWithBookmarkForTest("MATCH (p:Plan) RETURN p.id", "FB:kcwQ111111")
	boltT2Live := mkBoltRunWithBookmarkForTest("MATCH (p:Plan) RETURN p.id", "FB:kcwQ999999")

	mCH := mkBin("t1-ch-plans", chT1, "CH_PLANS_ROWS", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
	mTDS := mkBin("t1-tds-login7", tdsT1, "TDS_LOGIN_OK", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(time.Second))
	mTDSTed := mkBin("t1-tds-tedious", tdsTediousT1, "TDS_TEDIOUS_OK", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(1500*time.Millisecond))
	mBolt := mkBin("t1-bolt-plans", boltT1, "BOLT_PLANS_ROWS", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(2*time.Second))
	mT2Own := mkBin("t2-own-ping", []byte("PING\r\n"), "PONG\r\n", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(10*time.Second))

	allCold := []*models.Mock{mCH, mTDS, mTDSTed, mBolt, mT2Own}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SetColdCacheOwners(map[string]string{
		mCH.Name:     "T1",
		mTDS.Name:    "T1",
		mTDSTed.Name: "T1",
		mBolt.Name:   "T1",
		mT2Own.Name:  "T2",
	}, []string{"T1", "T2"}, nil, false)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allCold {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, allCold, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("T2", []*models.Mock{mT2Own})

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chT2Live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CH_PLANS_ROWS" {
		t.Fatalf("(a) cross-test ClickHouse SELECT via ColdCacheReadPool MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsT2Live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TDS_LOGIN_OK" {
		t.Fatalf("(c) cross-test SQL Server Login7 with new PID/hostname MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsDiffUser}, mm); err == nil && ok {
		t.Fatalf("(c) contrast: SQL Server Login7 with different username MUST refuse, got resp=%+v", resp)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsTediousLongHost}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TDS_TEDIOUS_OK" {
		t.Fatalf("(c) tedious Login7 with Extension offset and different HostName length MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsTediousDiffTZ}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TDS_TEDIOUS_OK" {
		t.Fatalf("(c) tedious Login7 with different ClientTimeZone (-120 vs -60) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsTediousDiffTZ0}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TDS_TEDIOUS_OK" {
		t.Fatalf("(c) tedious Login7 with different ClientTimeZone (-120 vs 0) and long HostName MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsTediousDiffUser}, mm); err == nil && ok {
		t.Fatalf("(c) contrast: tedious Login7 with different username MUST refuse, got resp=%+v", resp)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltT2Live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "BOLT_PLANS_ROWS" {
		t.Fatalf("(d) cross-test Neo4j Bolt read with new bookmark MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	// (e) NATS PING\r\n recorded once, called twice in T2 -> both served.
	for i := 1; i <= 2; i++ {
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("PING\r\n")}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "PONG\r\n" {
			t.Fatalf("(e) NATS PING call %d/2 must serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
		}
	}

	// (b) ClickHouse start-up SELECT (exchange >= 2 on conn -> MetadataLifetimePerTest)
	//     spent once as background, then asked again inside T2 -> SERVED.
	mBootCH := mkBin("boot-ch-plans", chT1, "BOOT_CH_PLANS", models.LifetimeSession, models.MetadataLifetimePerTest, recAt)
	mmBoot := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmBoot.Close)
	mmBoot.SetExactMatching(true)
	mmBoot.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mmBoot.SetMocksWithWindow(nil, []*models.Mock{mBootCH}, models.BaseTime, recAt.Add(time.Hour))
	mmBoot.ServeExactBackground(models.RecordedWithS12Routing, []string{mBootCH.Name}, nil)
	mmBoot.ServeExactTest("T1", nil)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chT2Live}, mmBoot); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "BOOT_CH_PLANS" {
		t.Fatalf("(b) first spend of startup ClickHouse SELECT must serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	mmBoot.ServeExactTest("T2", nil)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chT2Live}, mmBoot); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "BOOT_CH_PLANS" {
		t.Fatalf("(b) spent startup ClickHouse SELECT (MetadataLifetimePerTest) repeated in T2 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}

	// (f) Binary memcached GET (0x80 opcode 0x00) with varying opaque counter (bytes 12..15).
	mkMCBinGet := func(key string, opaque uint32) []byte {
		pkt := make([]byte, 24+len(key))
		pkt[0] = 0x80
		pkt[1] = 0x00
		binary.BigEndian.PutUint16(pkt[2:4], uint16(len(key)))
		binary.BigEndian.PutUint32(pkt[8:12], uint32(len(key)))
		binary.BigEndian.PutUint32(pkt[12:16], opaque)
		copy(pkt[24:], key)
		return pkt
	}
	mMCT1 := mkBin("t1-mcbin-featured", mkMCBinGet("products:featured", 7), "MC_FEATURED_T1", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
	mMCT2Own := mkBin("t2-mcbin-own", mkMCBinGet("products:home", 1), "MC_HOME_T2", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(10*time.Second))
	allMC := []*models.Mock{mMCT1, mMCT2Own}
	mmMC := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmMC.Close)
	mmMC.SetExactMatching(true)
	mmMC.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mmMC.SetColdCacheOwners(map[string]string{
		mMCT1.Name:    "T1",
		mMCT2Own.Name: "T2",
	}, []string{"T1", "T2"}, nil, false)
	mmMC.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allMC {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mmMC.SetMocksWithWindow(nil, allMC, models.BaseTime, recAt.Add(time.Hour))
	mmMC.ServeExactTest("T2", []*models.Mock{mMCT2Own})

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMCBinGet("products:featured", 3)}, mmMC); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "MC_FEATURED_T1" {
		t.Fatalf("(f) Run a: cross-test binary memcached GET with new opaque MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
	}
	for _, opq := range []uint32{1, 2, 3} {
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMCBinGet("products:home", opq)}, mmMC); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "MC_HOME_T2" {
			t.Fatalf("(f) Run b: repeated binary memcached GET opaque=%d MUST serve: ok=%v resp=%+v err=%v", opq, ok, resp, err)
		}
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMCBinGet("products:other", 4)}, mmMC); err == nil && ok {
		t.Fatalf("(f) contrast: binary memcached GET for different key products:other MUST refuse, got resp=%+v", resp)
	}
}

// TestGeneric_RenamedDatabaseBoltAndOutsideQualifiers verifies hunt-generic2 F1 & F2:
//   - Neo4j Bolt RUN/BEGIN/ROUTE db rename ("orders" -> "orderstest") serves with notice,
//     while two recorded DBs ("sales" and "billing") each get their own exact answer.
//   - Outside-test qualified ClickHouse/Cassandra tables ("shop.products" -> "shop_ci.products",
//     "ks.users" -> "ks_ci.users") serve with notice while different table names stay refused.
//   - Outside-test LDAP base DN dc= domain rename ("ou=users,dc=prod,dc=local" ->
//     "ou=users,dc=ci,dc=local") serves while different OU ("ou=flags") stays refused.
func TestGeneric_RenamedDatabaseBoltAndOutsideQualifiers(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encBoltStr := func(s string) []byte {
		if len(s) < 16 {
			return append([]byte{0x80 | byte(len(s))}, []byte(s)...)
		}
		return append([]byte{0xd0, byte(len(s))}, []byte(s)...)
	}
	mkBoltRunDB := func(cypher, dbName string) []byte {
		var msg []byte
		msg = append(msg, 0xb3, 0x10)
		msg = append(msg, encBoltStr(cypher)...)
		msg = append(msg, 0xa0) // params: {}
		msg = append(msg, 0xa1) // extra: {"db": dbName}
		msg = append(msg, encBoltStr("db")...)
		msg = append(msg, encBoltStr(dbName)...)
		frame := make([]byte, 2+len(msg)+2)
		binary.BigEndian.PutUint16(frame[0:2], uint16(len(msg)))
		copy(frame[2:2+len(msg)], msg)
		return frame
	}
	mkBin := func(name string, req []byte, resp string, filt bool, at time.Time) *models.Mock {
		lt := models.LifetimeSession
		if filt {
			lt = models.LifetimePerTest
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: filt, Lifetime: lt},
		}
	}

	// 1. Neo4j Bolt RUN db="orders" -> "orderstest" inside a test -> SERVED with notice.
	t.Run("bolt_run_db_rename_and_two_db_ranking", func(t *testing.T) {
		mOrders := mkBin("bolt-db-orders", mkBoltRunDB("MATCH (u:User) RETURN u.id", "orders"), "ORDERS_ROW", true, recAt)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{mOrders}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("T-bolt-db", []*models.Mock{mOrders})

		core, logs := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{mkBoltRunDB("MATCH (u:User) RETURN u.id", "orderstest")}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ORDERS_ROW" {
			t.Fatalf("Bolt RUN db=orders->orderstest MUST serve with notice: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected Info notice for Bolt RUN db rename")
		}

		// Two-DB ranking: sales & billing both recorded -> each gets its own answer.
		mSales := mkBin("bolt-db-sales", mkBoltRunDB("MATCH (u:User) RETURN u.id", "sales"), "SALES_ROW", true, recAt)
		mBilling := mkBin("bolt-db-billing", mkBoltRunDB("MATCH (u:User) RETURN u.id", "billing"), "BILLING_ROW", true, recAt.Add(time.Second))
		mmTwo := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmTwo.Close)
		mmTwo.SetExactMatching(true)
		mmTwo.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmTwo.SetMocksWithWindow([]*models.Mock{mSales, mBilling}, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mmTwo.ServeExactTest("T-bolt-two-db", []*models.Mock{mSales, mBilling})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBoltRunDB("MATCH (u:User) RETURN u.id", "billing")}, mmTwo); err != nil || !ok || resp[0].Message[0].Data != "BILLING_ROW" {
			t.Fatalf("Bolt RUN db=billing must get BILLING_ROW: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBoltRunDB("MATCH (u:User) RETURN u.id", "sales")}, mmTwo); err != nil || !ok || resp[0].Message[0].Data != "SALES_ROW" {
			t.Fatalf("Bolt RUN db=sales must get SALES_ROW: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	// 2. Outside-test qualified ClickHouse/Cassandra tables & LDAP base DN dc= rename.
	t.Run("outside_qualified_db_keyspace_and_ldap_dc_rename", func(t *testing.T) {
		setupOut := func(mocks []*models.Mock) *proxy.MockManager {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
			names := make([]string, 0, len(mocks))
			for _, m := range mocks {
				names = append(names, m.Name)
			}
			mm.ServeExactPool(models.PoolKeyNone, names)
			return mm
		}

		// ClickHouse shop.products -> shop_ci.products SERVED with notice; shop.orders REFUSED.
		chRec := mkClickHouseQuery("qid-q-1", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT id, name, price FROM shop.products WHERE active = 1 ORDER BY id")
		chLiveCI := mkClickHouseQuery("qid-q-2", "default", "127.0.0.1:52001", "ci", "ci-node", "clickhouse-go",
			"SELECT id, name, price FROM shop_ci.products WHERE active = 1 ORDER BY id")
		chLiveOtherTbl := mkClickHouseQuery("qid-q-3", "default", "127.0.0.1:52002", "ci", "ci-node", "clickhouse-go",
			"SELECT id, name, price FROM shop.orders WHERE active = 1 ORDER BY id")
		mmCH := setupOut([]*models.Mock{mkBin("ch-shop-products", chRec, "PRODUCTS_ROWS", false, recAt)})
		coreCH, logsCH := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(coreCH), [][]byte{chLiveCI}, mmCH); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "PRODUCTS_ROWS" {
			t.Fatalf("ClickHouse shop.products -> shop_ci.products MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logsCH.Len() == 0 {
			t.Fatalf("expected Info notice for ClickHouse shop.products -> shop_ci.products")
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chLiveOtherTbl}, mmCH); err == nil && ok {
			t.Fatalf("ClickHouse shop.products -> shop.orders MUST refuse, got resp=%+v", resp)
		}

		// Renamed qualifier MUST still enforce "only one value":
		// shop.flags with env='prod' AND env='dev' recorded -> live shop_ci.flags env='ci' MUST refuse,
		// while single-value shop.flags env='prod' -> live shop_ci.flags env='ci' MUST serve.
		chFlagProd := mkClickHouseQuery("qid-fl-1", "default", "127.0.0.1:41010", "john", "laptop", "clickhouse-go",
			"SELECT key, val, updated_at FROM shop.flags WHERE env = 'prod' AND service = 'billing-api' AND active = 1")
		chFlagDev := mkClickHouseQuery("qid-fl-2", "default", "127.0.0.1:41011", "john", "laptop", "clickhouse-go",
			"SELECT key, val, updated_at FROM shop.flags WHERE env = 'dev' AND service = 'billing-api' AND active = 1")
		chFlagCI := mkClickHouseQuery("qid-fl-3", "default", "127.0.0.1:52010", "ci", "ci-node", "clickhouse-go",
			"SELECT key, val, updated_at FROM shop_ci.flags WHERE env = 'ci' AND service = 'billing-api' AND active = 1")
		mmFlagTwo := setupOut([]*models.Mock{
			mkBin("ch-flag-prod", chFlagProd, "FLAG_PROD", false, recAt),
			mkBin("ch-flag-dev", chFlagDev, "FLAG_DEV", false, recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chFlagCI}, mmFlagTwo); err == nil && ok {
			t.Fatalf("ClickHouse shop.flags (prod+dev) -> shop_ci.flags (ci) MUST refuse, got resp=%+v", resp)
		}
		mmFlagOne := setupOut([]*models.Mock{
			mkBin("ch-flag-only-prod", chFlagProd, "FLAG_PROD", false, recAt),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chFlagCI}, mmFlagOne); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "FLAG_PROD" {
			t.Fatalf("ClickHouse single-value shop.flags (prod) -> shop_ci.flags (ci) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Cassandra ks.users -> ks_ci.users SERVED; ks.flags REFUSED.
		mkCQL := func(q string) []byte {
			body := make([]byte, 4+len(q)+3)
			binary.BigEndian.PutUint32(body[0:4], uint32(len(q)))
			copy(body[4:], q)
			body[4+len(q)+1] = 0x01
			frame := make([]byte, 9+len(body))
			frame[0] = 0x04
			frame[4] = 0x07
			binary.BigEndian.PutUint32(frame[5:9], uint32(len(body)))
			copy(frame[9:], body)
			return frame
		}
		mmCQL := setupOut([]*models.Mock{mkBin("cql-ks-users", mkCQL("SELECT id, email FROM ks.users WHERE active = true"), "CQL_USERS_OK", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkCQL("SELECT id, email FROM ks_ci.users WHERE active = true")}, mmCQL); err != nil || !ok || resp[0].Message[0].Data != "CQL_USERS_OK" {
			t.Fatalf("Cassandra ks.users -> ks_ci.users MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkCQL("SELECT id, email FROM ks.flags WHERE active = true")}, mmCQL); err == nil && ok {
			t.Fatalf("Cassandra ks.users -> ks.flags MUST refuse, got resp=%+v", resp)
		}

		// LDAP ou=users,dc=prod,dc=local -> ou=users,dc=ci,dc=local SERVED; ou=flags REFUSED.
		mkLDAPSearch := func(baseDN string) []byte {
			tail := []byte{0x0a, 0x01, 0x02, 0x0a, 0x01, 0x00, 0x02, 0x01, 0x00, 0x02, 0x01, 0x00, 0x01, 0x01, 0x00, 0x87, 0x0b}
			tail = append(tail, []byte("objectClass")...)
			tail = append(tail, 0x30, 0x00)
			opBody := make([]byte, 0, 2+len(baseDN)+len(tail))
			opBody = append(opBody, 0x04, byte(len(baseDN)))
			opBody = append(opBody, []byte(baseDN)...)
			opBody = append(opBody, tail...)
			msgBody := make([]byte, 0, 3+2+len(opBody))
			msgBody = append(msgBody, 0x02, 0x01, 0x02)
			msgBody = append(msgBody, 0x63, byte(len(opBody)))
			msgBody = append(msgBody, opBody...)
			pkt := make([]byte, 0, 2+len(msgBody))
			pkt = append(pkt, 0x30, byte(len(msgBody)))
			pkt = append(pkt, msgBody...)
			return pkt
		}
		mmLDAP := setupOut([]*models.Mock{mkBin("ldap-dc-prod", mkLDAPSearch("ou=users,dc=prod,dc=local"), "LDAP_USERS_OK", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkLDAPSearch("ou=users,dc=ci,dc=local")}, mmLDAP); err != nil || !ok || resp[0].Message[0].Data != "LDAP_USERS_OK" {
			t.Fatalf("LDAP ou=users,dc=prod,dc=local -> dc=ci,dc=local MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkLDAPSearch("ou=flags,dc=prod,dc=local")}, mmLDAP); err == nil && ok {
			t.Fatalf("LDAP ou=users -> ou=flags MUST refuse, got resp=%+v", resp)
		}
	})
}

func TestGenericOutsideRuleA_STOMPChangedWHOAndSubscribeGuards(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkSTOMPSend := func(dest, hdrs, body string) []byte {
		return []byte(fmt.Sprintf("SEND\ndestination:%s\nreceipt:rcpt-1\n%scontent-length:%d\n\n%s\x00", dest, hdrs, len(body), body))
	}
	mkSTOMPSub := func(dest, id, rcpt string) []byte {
		return []byte(fmt.Sprintf("SUBSCRIBE\nid:%s\ndestination:%s\nreceipt:%s\n\n\x00", id, dest, rcpt))
	}
	mkSessionText := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type": "config",
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{
					{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: models.String, Data: string(req)}},
					},
				},
				GenericResponses: []models.Payload{
					{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: resp}},
					},
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
	}
	setupOutside := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			names = append(names, m.Name)
		}
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	t.Run("stomp_send_changed_who_refused_and_dyn_same_served", func(t *testing.T) {
		rec1 := mkSTOMPSend("/queue/metrics", "", `{"metric":"cpu","tenant":"acme_corp","event_id":"11111111-1111-4111-8111-111111111111","ts":"2026-12-26T10:00:01.000000Z"}`)
		rec2 := mkSTOMPSend("/queue/metrics", "", `{"metric":"cpu","tenant":"acme_corp","event_id":"22222222-2222-4222-8222-222222222222","ts":"2026-12-26T10:00:02.000000Z"}`)
		m1 := mkSessionText("stomp-m1", rec1, "RECEIPT\nreceipt-id:rcpt-1\n\n\x00", recAt)
		m2 := mkSessionText("stomp-m2", rec2, "RECEIPT\nreceipt-id:rcpt-1\n\n\x00", recAt.Add(time.Second))
		mm := setupOutside(t, []*models.Mock{m1, m2})

		// Changed WHO field (tenant=evil_corp, not known from any recording) MUST be refused.
		liveEvil := mkSTOMPSend("/queue/metrics", "", `{"metric":"cpu","tenant":"evil_corp","event_id":"33333333-3333-4333-8333-333333333333","ts":"2026-12-26T10:01:01.000000Z"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveEvil}, mm); err == nil && ok {
			t.Fatalf("STOMP SEND outside test with changed tenant (evil_corp) MUST refuse, got resp=%+v", resp)
		}

		// Control (dyn_same): same tenant=acme_corp with fresh UUID & timestamp MUST still serve.
		liveSame := mkSTOMPSend("/queue/metrics", "", `{"metric":"cpu","tenant":"acme_corp","event_id":"44444444-4444-4444-8444-444444444444","ts":"2026-12-26T10:01:02.000000Z"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSame}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("STOMP SEND dyn_same outside test MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("stomp_send_nested_who_and_header_who_refused", func(t *testing.T) {
		recNested := mkSTOMPSend("/queue/events", "x-tenant:acme_corp\n", `{"meta":{"customer_id":"cust_alpha","account_id":"acct_1"},"event_id":"11111111-1111-4111-8111-111111111111"}`)
		m := mkSessionText("stomp-nested", recNested, "RECEIPT\nreceipt-id:rcpt-1\n\n\x00", recAt)
		mm := setupOutside(t, []*models.Mock{m})

		liveCust := mkSTOMPSend("/queue/events", "x-tenant:acme_corp\n", `{"meta":{"customer_id":"cust_beta","account_id":"acct_1"},"event_id":"22222222-2222-4222-8222-222222222222"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCust}, mm); err == nil && ok {
			t.Fatalf("STOMP SEND with changed nested customer_id MUST refuse, got resp=%+v", resp)
		}

		liveHdr := mkSTOMPSend("/queue/events", "x-tenant:evil_corp\n", `{"meta":{"customer_id":"cust_alpha","account_id":"acct_1"},"event_id":"33333333-3333-4333-8333-333333333333"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveHdr}, mm); err == nil && ok {
			t.Fatalf("STOMP SEND with changed x-tenant header MUST refuse, got resp=%+v", resp)
		}

		// WHO object form {"tenant":{"id":"acme_corp"}} -> {"tenant":{"id":"evil_corp"}} (walk B3).
		recObj := mkSTOMPSend("/queue/digest", "", `{"event":"digest_queued","tenant":{"id":"acme_corp"},"event_id":"11111111-1111-4111-8111-111111111111"}`)
		liveObj := mkSTOMPSend("/queue/digest", "", `{"event":"digest_queued","tenant":{"id":"evil_corp"},"event_id":"22222222-2222-4222-8222-222222222222"}`)
		mmObj := setupOutside(t, []*models.Mock{mkSessionText("stomp-who-obj", recObj, "RECEIPT\nreceipt-id:rcpt-1\n\n\x00", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveObj}, mmObj); err == nil && ok {
			t.Fatalf("STOMP SEND with changed tenant.id object MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("raw_json_and_mqtt_changed_who_refused", func(t *testing.T) {
		recJSON := []byte(`{"op":"sync","table":"metrics","tenant":"acme_corp","event_id":"11111111-1111-4111-8111-111111111111"}`)
		liveJSON := []byte(`{"op":"sync","table":"metrics","tenant":"evil_corp","event_id":"22222222-2222-4222-8222-222222222222"}`)
		mm := setupOutside(t, []*models.Mock{mkSessionText("json-who", recJSON, "OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveJSON}, mm); err == nil && ok {
			t.Fatalf("raw JSON outside write with changed tenant MUST refuse, got resp=%+v", resp)
		}

		mkMQTTPub := func(topic, payload string) []byte {
			body := make([]byte, 0, 2+len(topic)+2+len(payload))
			body = append(body, byte(len(topic)>>8), byte(len(topic)))
			body = append(body, topic...)
			body = append(body, 0x00, 0x01) // QoS 1 pktID
			body = append(body, payload...)
			pkt := []byte{0x32}
			n := len(body)
			for {
				b := byte(n % 128)
				n /= 128
				if n > 0 {
					b |= 0x80
				}
				pkt = append(pkt, b)
				if n == 0 {
					break
				}
			}
			return append(pkt, body...)
		}
		mkSessionBinLocal := func(name string, req []byte, resp string, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		mMQTT := mkSessionBinLocal("mqtt-who", mkMQTTPub("metrics/cpu", `{"tenant":"acme_corp","event_id":"11111111-1111-4111-8111-111111111111"}`), "PUBACK", recAt)
		mmMQTT := setupOutside(t, []*models.Mock{mMQTT})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMQTTPub("metrics/cpu", `{"tenant":"evil_corp","event_id":"22222222-2222-4222-8222-222222222222"}`)}, mmMQTT); err == nil && ok {
			t.Fatalf("MQTT PUBLISH outside write with changed tenant MUST refuse, got resp=%+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMQTTPub("metrics/cpu", `{"tenant":"acme_corp","event_id":"33333333-3333-4333-8333-333333333333"}`)}, mmMQTT); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("MQTT PUBLISH dyn_same outside write MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("stomp_subscribe_changed_destination_refused_and_same_served", func(t *testing.T) {
		mkSTOMPBin := func(name string, req []byte, resp string, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		mProd := mkSTOMPBin("stomp-sub-prod", mkSTOMPSub("/queue/settings.prod.read", "sub-1", "rcpt-r1"), "RECEIPT\nreceipt-id:rcpt-r1\n\n\x00", recAt)
		mStage := mkSTOMPBin("stomp-sub-stage", mkSTOMPSub("/queue/settings.stage.read", "sub-1", "rcpt-r2"), "RECEIPT\nreceipt-id:rcpt-r2\n\n\x00", recAt.Add(time.Second))
		mmTwo := setupOutside(t, []*models.Mock{mProd, mStage})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSub("/queue/settings.ci.read", "sub-1", "rcpt-r3")}, mmTwo); err == nil && ok {
			t.Fatalf("STOMP SUBSCRIBE twovals with changed destination MUST refuse, got resp=%+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSub("/queue/settings.prod.read", "sub-1", "rcpt-r99")}, mmTwo); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("STOMP SUBSCRIBE same destination with new receipt MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		mmOne := setupOutside(t, []*models.Mock{mProd})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSub("/queue/settings.ci.read", "sub-1", "rcpt-r4")}, mmOne); err == nil && ok {
			t.Fatalf("STOMP SUBSCRIBE with changed destination MUST refuse, got resp=%+v", resp)
		}

		// Selector header guard (Fix-along 3): twovals (eu + ap -> us) MUST refuse;
		// onlyone (eu -> us) is served.
		mkSTOMPSubSel := func(sel, rcpt string) []byte {
			return []byte(fmt.Sprintf("SUBSCRIBE\nid:sub-1\ndestination:/queue/settings.read\nselector:%s\nreceipt:%s\n\n\x00", sel, rcpt))
		}
		mSelEU := mkSTOMPBin("stomp-sel-eu", mkSTOMPSubSel("region='eu'", "r1"), "RECEIPT\nreceipt-id:r1\n\n\x00", recAt)
		mSelAP := mkSTOMPBin("stomp-sel-ap", mkSTOMPSubSel("region='ap'", "r2"), "RECEIPT\nreceipt-id:r2\n\n\x00", recAt.Add(time.Second))
		mmSelTwo := setupOutside(t, []*models.Mock{mSelEU, mSelAP})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSubSel("region='us'", "r3")}, mmSelTwo); err == nil && ok {
			t.Fatalf("STOMP SUBSCRIBE twovals selector region='us' MUST refuse, got resp=%+v", resp)
		}
		mmSelOne := setupOutside(t, []*models.Mock{mSelEU})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSubSel("region='us'", "r4")}, mmSelOne); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("STOMP SUBSCRIBE onlyone selector region='us' MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// Walk B2: WHO key inside STOMP SUBSCRIBE selector MUST refuse even with only 1 recorded value.
		mSelTenant := mkSTOMPBin("stomp-sel-ten", mkSTOMPSubSel("tenant = 'acme_corp'", "r1"), "RECEIPT\nreceipt-id:r1\n\n\x00", recAt)
		mmSelTen := setupOutside(t, []*models.Mock{mSelTenant})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSubSel("tenant = 'evil_corp'", "r2")}, mmSelTen); err == nil && ok {
			t.Fatalf("STOMP SUBSCRIBE WHO selector tenant='evil_corp' MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("mqtt_128b_binary_app_made_who_reordered_list_and_over64_served_but_changed_tenant_refused", func(t *testing.T) {
		mkMQTTPub := func(topic, payload string) []byte {
			body := make([]byte, 0, 2+len(topic)+2+len(payload))
			body = append(body, byte(len(topic)>>8), byte(len(topic)))
			body = append(body, topic...)
			body = append(body, 0x00, 0x01)
			body = append(body, payload...)
			pkt := []byte{0x32}
			n := len(body)
			for {
				b := byte(n % 128)
				n /= 128
				if n > 0 {
					b |= 0x80
				}
				pkt = append(pkt, b)
				if n == 0 {
					break
				}
			}
			return append(pkt, body...)
		}
		mkBin := func(name string, req []byte, resp string) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
					ResTimestampMock: recAt.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		pad := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

		// 1. New pod name in owner (>=128B, called twice beyond 1 recording) -> SERVED.
		recPod := mkMQTTPub("cluster/heartbeat", fmt.Sprintf(`{"owner":"worker-pod-9c2b1e","pad":%q,"ts":"2026-12-26T10:00:01Z"}`, pad))
		livePod := mkMQTTPub("cluster/heartbeat", fmt.Sprintf(`{"owner":"worker-pod-7d8f9a","pad":%q,"ts":"2026-12-26T10:01:01Z"}`, pad))
		mmPod := setupOutside(t, []*models.Mock{mkBin("mqtt-pod", recPod, "PUBACK")})
		for i := 0; i < 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePod}, mmPod); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("call %d: MQTT >=128B new pod in owner MUST serve: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}

		// 2. New UUID in user_id (>=128B) -> SERVED.
		recUUID := mkMQTTPub("events/audit", fmt.Sprintf(`{"user_id":"11111111-1111-4111-8111-111111111111","pad":%q,"ts":"2026-12-26T10:00:01Z"}`, pad))
		liveUUID := mkMQTTPub("events/audit", fmt.Sprintf(`{"user_id":"22222222-2222-4222-8222-222222222222","pad":%q,"ts":"2026-12-26T10:01:01Z"}`, pad))
		mmUUID := setupOutside(t, []*models.Mock{mkBin("mqtt-uuid", recUUID, "PUBACK")})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveUUID}, mmUUID); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("MQTT >=128B new UUID in user_id MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// 3. Reordered list with WHO fields (>=128B) -> SERVED.
		recList := mkMQTTPub("events/batch", fmt.Sprintf(`{"items":[{"user_id":1},{"user_id":2}],"pad":%q,"ts":"2026-12-26T10:00:01Z"}`, pad))
		liveList := mkMQTTPub("events/batch", fmt.Sprintf(`{"items":[{"user_id":2},{"user_id":1}],"pad":%q,"ts":"2026-12-26T10:01:01Z"}`, pad))
		mmList := setupOutside(t, []*models.Mock{mkBin("mqtt-list", recList, "PUBACK")})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveList}, mmList); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("MQTT >=128B reordered list with WHO fields MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// 4. Over-64 WHO fields batch (>=14 customers x 5 fields = 70 WHO fields) -> SERVED (truncated = Unclear).
		var sbRec, sbLive []byte
		sbRec = append(sbRec, `{"ts":"2026-12-26T10:00:01Z","batch":[`...)
		sbLive = append(sbLive, `{"ts":"2026-12-26T10:01:01Z","batch":[`...)
		for i := 0; i < 14; i++ {
			if i > 0 {
				sbRec = append(sbRec, ',')
				sbLive = append(sbLive, ',')
			}
			item := fmt.Sprintf(`{"customer_id":"c%d","customer_name":"n%d","email":"u%d@e.com","account_id":"a%d","company":"co%d"}`, i, i, i, i, i)
			sbRec = append(sbRec, item...)
			sbLive = append(sbLive, item...)
		}
		sbRec = append(sbRec, `]}`...)
		sbLive = append(sbLive, `]}`...)
		mm64 := setupOutside(t, []*models.Mock{mkBin("mqtt-64", mkMQTTPub("events/big", string(sbRec)), "PUBACK")})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMQTTPub("events/big", string(sbLive))}, mm64); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("MQTT >64 WHO fields batch MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// 5. Changed tenant acme_corp -> evil_corp (>=128B, called beyond recorded count) -> REFUSED.
		recTen := mkMQTTPub("metrics/cpu", fmt.Sprintf(`{"tenant":"acme_corp","pad":%q,"ts":"2026-12-26T10:00:01Z"}`, pad))
		liveTen := mkMQTTPub("metrics/cpu", fmt.Sprintf(`{"tenant":"evil_corp","pad":%q,"ts":"2026-12-26T10:01:01Z"}`, pad))
		mmTen := setupOutside(t, []*models.Mock{mkBin("mqtt-ten", recTen, "PUBACK")})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveTen}, mmTen); err == nil && ok {
			t.Fatalf("MQTT >=128B changed tenant acme_corp->evil_corp MUST refuse, got resp=%+v", resp)
		}
	})
}

func TestGeneric_FinalFoldGuardsAndTDSSetup(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkBin := func(name string, req []byte, resp string, session bool, at time.Time) *models.Mock {
		lt := models.LifetimePerTest
		meta := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		if session {
			lt = models.LifetimeSession
			meta = map[string]string{}
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: !session,
				Lifetime:   lt,
			},
		}
	}
	setupOutside := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			names = append(names, m.Name)
		}
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}
	mkTDSSQLBatch := func(status byte, sql string) []byte {
		utf16 := make([]byte, 0, len(sql)*2)
		for i := 0; i < len(sql); i++ {
			utf16 = append(utf16, sql[i], 0)
		}
		// Include standard TDS 7.2 ALL_HEADERS (22 bytes: TotalLength=22,
		// HeaderLength=18, HeaderType=0x0002 TransactionDescriptor, 8-byte desc, 4-byte req count).
		allHdrs := make([]byte, 22)
		binary.LittleEndian.PutUint32(allHdrs[0:4], 22)
		binary.LittleEndian.PutUint32(allHdrs[4:8], 18)
		binary.LittleEndian.PutUint16(allHdrs[8:10], 0x0002)
		binary.LittleEndian.PutUint32(allHdrs[18:22], 1)
		pktLen := 8 + len(allHdrs) + len(utf16)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = 0x01 // SQL_BATCH
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		pkt = append(pkt, allHdrs...)
		pkt = append(pkt, utf16...)
		return pkt
	}
	mkTDSPreLogin := func() []byte {
		pkt := []byte{0x12, 0x01, 0x00, 0x10, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x06, 0x00, 0x01, 0xff, 0x00, 0x00}
		return pkt
	}

	t.Run("show_tables_from_renamed_db_outside_test", func(t *testing.T) {
		chRec := mkClickHouseQuery("qid-show-1", "default", "127.0.0.1:41020", "john", "laptop", "clickhouse-go",
			`SHOW TABLES FROM "shop" LIKE 'schema_migrations'`)
		chLive := mkClickHouseQuery("qid-show-2", "default", "127.0.0.1:52020", "ci", "ci-node", "clickhouse-go",
			`SHOW TABLES FROM "shop_ci" LIKE 'schema_migrations'`)
		mm := setupOutside(t, []*models.Mock{mkBin("ch-show-tables", chRec, "SHOW_OK", true, recAt)})
		core, logs := observer.New(zapcore.InfoLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{chLive}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "SHOW_OK" {
			t.Fatalf("SHOW TABLES FROM shop -> shop_ci MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected Info notice for SHOW TABLES FROM shop -> shop_ci")
		}
	})

	t.Run("mqtt_non_who_state_word_spared_by_guard_b", func(t *testing.T) {
		mkMQTTPub := func(topic, payload string) []byte {
			body := make([]byte, 0, 2+len(topic)+2+len(payload))
			body = append(body, byte(len(topic)>>8), byte(len(topic)))
			body = append(body, []byte(topic)...)
			body = append(body, 0x00, 0x01)
			body = append(body, []byte(payload)...)
			pkt := []byte{0x32}
			rem := len(body)
			for {
				b := byte(rem % 128)
				rem /= 128
				if rem > 0 {
					b |= 0x80
				}
				pkt = append(pkt, b)
				if rem == 0 {
					break
				}
			}
			return append(pkt, body...)
		}
		pad := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		rec1 := mkMQTTPub("factory/pumps", fmt.Sprintf(`{"device":"pump-1","state":"on","pad":%q,"ts":"2026-12-26T10:00:01Z"}`, pad))
		rec2 := mkMQTTPub("factory/pumps", fmt.Sprintf(`{"device":"pump-2","state":"off","pad":%q,"ts":"2026-12-26T10:00:02Z"}`, pad))
		live := mkMQTTPub("factory/pumps", fmt.Sprintf(`{"device":"pump-1","state":"off","pad":%q,"ts":"2026-12-26T10:01:01Z"}`, pad))
		mm := setupOutside(t, []*models.Mock{
			mkBin("mqtt-pump-1", rec1, "PUBACK", true, recAt),
			mkBin("mqtt-pump-2", rec2, "PUBACK", true, recAt.Add(time.Second)),
		})
		// Call 3 times so calls 1-2 spend both unused recordings and call 3
		// exercises Rule A's Guard (b) directly against IsKnownRecordedValue("off").
		for i := 0; i < 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "PUBACK" {
				t.Fatalf("call %d: MQTT pump-1 state=off MUST serve despite 'off' in pump-2 recording: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
	})

	t.Run("outside_sql_insert_mixing_words_from_two_identical_ok_recordings_served", func(t *testing.T) {
		ins1 := mkClickHouseQuery("qid-ins-1", "default", "127.0.0.1:41050", "john", "laptop", "clickhouse-go",
			"INSERT INTO job_log (job, state) VALUES ('cleanup', 'finished')")
		ins2 := mkClickHouseQuery("qid-ins-2", "default", "127.0.0.1:41051", "john", "laptop", "clickhouse-go",
			"INSERT INTO job_log (job, state) VALUES ('refresh', 'skipped')")
		insLive := mkClickHouseQuery("qid-ins-3", "default", "127.0.0.1:52050", "ci", "ci-node", "clickhouse-go",
			"INSERT INTO job_log (job, state) VALUES ('cleanup', 'skipped')")
		mm := setupOutside(t, []*models.Mock{
			mkBin("ch-ins-1", ins1, "INSERT_OK", true, recAt),
			mkBin("ch-ins-2", ins2, "INSERT_OK", true, recAt.Add(time.Second)),
		})
		// Call 3 times so Rule A's second look is exercised even after both recordings are spent.
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "INSERT_OK" {
				t.Fatalf("call %d/3: outside INSERT mixing words from two identical-OK recordings MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		// Non-error differing answers (e.g. differing timing/progress bytes) also serve.
		mmDiff := setupOutside(t, []*models.Mock{
			mkBin("ch-ins-d1", ins1, "INSERT_OK_1", true, recAt),
			mkBin("ch-ins-d2", ins2, "INSERT_OK_2", true, recAt.Add(time.Second)),
		})
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mmDiff); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("call %d/3: outside INSERT with two differing non-error answers MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		// Contrast: when a same-table INSERT recording holds an error answer, Guard (b) still refuses.
		mmErr := setupOutside(t, []*models.Mock{
			mkBin("ch-ins-e1", ins1, "INSERT_OK_1", true, recAt),
			mkBin("ch-ins-e2", ins2, "ERROR: duplicate key constraint", true, recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mmErr); err == nil && ok {
			t.Fatalf("contrast: outside INSERT with same-table error recording MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("tds_settings_batch_cross_test_and_parallel_connections", func(t *testing.T) {
		preLogin := mkTDSPreLogin()
		loginRec := mkTDSLogin7PacketForTest(1001, "dev-host", "app_a", "secret", "node-svc", "sql01", "appdb")
		loginLive := mkTDSLogin7PacketForTest(2002, "ci-runner-long-host", "app_a", "secret", "node-svc", "sql01", "appdb")
		setBatch := mkTDSSQLBatch(0x01, "set textsize 2147483647 set ansi_nulls on set ansi_warnings on set ansi_padding on set quoted_identifier on")
		selBatch := mkTDSSQLBatch(0x01, "SELECT id, name FROM users WHERE active = 1")
		writeBatch := mkTDSSQLBatch(0x01, "SET NOCOUNT ON; INSERT INTO items VALUES (1)")
		t2Dummy := mkBin("t2-dummy", []byte("PING\r\n"), "PONG\r\n", false, recAt.Add(15*time.Second))

		t1Mocks := []*models.Mock{
			mkBin("tds-pre", preLogin, "PRELOGIN_OK", false, recAt),
			mkBin("tds-login", loginRec, "LOGIN_OK", false, recAt.Add(time.Second)),
			mkBin("tds-set", setBatch, "SET_OK", false, recAt.Add(2*time.Second)),
			mkBin("tds-sel", selBatch, "SEL_OK", false, recAt.Add(3*time.Second)),
			mkBin("tds-ins", writeBatch, "INS_OK", false, recAt.Add(4*time.Second)),
			t2Dummy,
		}
		// Run a: recorded in test 1, ONLY test 2 runs (all T1 mocks in ColdCacheOwners + RecordedAll).
		mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmCross.Close)
		mmCross.SetExactMatching(true)
		mmCross.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmCross.SetColdCacheOwners(map[string]string{
			"tds-pre":   "T1",
			"tds-login": "T1",
			"tds-set":   "T1",
			"tds-sel":   "T1",
			"tds-ins":   "T1",
			"t2-dummy":  "T2",
		}, []string{"T1", "T2"}, nil, false)
		mmCross.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range t1Mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmCross.SetMocksWithWindow(nil, t1Mocks, models.BaseTime, recAt.Add(time.Hour))
		mmCross.ServeExactTest("T2", []*models.Mock{t2Dummy})

		for _, tc := range []struct {
			name string
			req  []byte
			want string
		}{
			{"prelogin", preLogin, "PRELOGIN_OK"},
			{"login7", loginLive, "LOGIN_OK"},
			{"set_batch", setBatch, "SET_OK"},
			{"select_batch", selBatch, "SEL_OK"},
		} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.req}, mmCross)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != tc.want {
				t.Fatalf("cross-test %s MUST serve %q: ok=%v resp=%+v err=%v", tc.name, tc.want, ok, resp, err)
			}
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{writeBatch}, mmCross); err == nil && ok {
			t.Fatalf("cross-test SET NOCOUNT ON; INSERT MUST refuse, got resp=%+v", resp)
		}

		// Run b: one settings batch & one write batch in test 1 -> settings batch
		// sent twice (parallel connections) SERVES both; write batch 2nd call REFUSES.
		mmOwn := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOwn.Close)
		mmOwn.SetExactMatching(true)
		mmOwn.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		ownMocks := []*models.Mock{
			mkBin("own-set", setBatch, "SET_OK", false, recAt),
			mkBin("own-ins", writeBatch, "INS_OK", false, recAt.Add(time.Second)),
		}
		mmOwn.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mmOwn.ServeExactTest("T1", ownMocks)

		for i := 0; i < 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{setBatch}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "SET_OK" {
				t.Fatalf("parallel conn %d TDS SET batch MUST serve: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{writeBatch}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "INS_OK" {
			t.Fatalf("first TDS INSERT MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{writeBatch}, mmOwn); err == nil && ok {
			t.Fatalf("second TDS SET NOCOUNT ON; INSERT MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("tds_go_mssqldb_reset_bits_cross_test", func(t *testing.T) {
		selReset := mkTDSSQLBatch(0x09, "SELECT val FROM settings WHERE id = 1")
		selFresh := mkTDSSQLBatch(0x01, "SELECT val FROM settings WHERE id = 1")
		selOther := mkTDSSQLBatch(0x01, "SELECT val FROM settings WHERE id = 2")
		t2Dummy := mkBin("t2-dummy-rb", []byte("PING\r\n"), "PONG\r\n", false, recAt.Add(15*time.Second))
		t1Mocks := []*models.Mock{
			mkBin("tds-sel-reset", selReset, "SETTINGS_1", false, recAt),
			t2Dummy,
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetColdCacheOwners(map[string]string{
			"tds-sel-reset": "T1",
			"t2-dummy-rb":   "T2",
		}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range t1Mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, t1Mocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T2", []*models.Mock{t2Dummy})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{selFresh}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "SETTINGS_1" {
			t.Fatalf("cross-test TDS SELECT 0x09->0x01 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{selOther}, mm); err == nil && ok {
			t.Fatalf("cross-test TDS different SELECT MUST refuse, got resp=%+v", resp)
		}
	})
}

func TestGeneric_TDSRPCResetBitsAndTxControlRepeats(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkBin := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}
	encodeUTF16LE := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for i := 0; i < len(s); i++ {
			out = append(out, s[i], 0)
		}
		return out
	}
	mkTDSAllHeaders := func() []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		return h
	}
	mkTDSPacket := func(pktType, status byte, body []byte) []byte {
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		return append(pkt, body...)
	}
	mkTDSSQLBatch := func(status byte, sql string) []byte {
		body := append(mkTDSAllHeaders(), encodeUTF16LE(sql)...)
		return mkTDSPacket(0x01, status, body)
	}
	// MS-TDS RPC Request (0x03) executing sp_executesql with UTF-16LE SQL and @p1 string parameter.
	mkTDSRPCExecSQL := func(status byte, sql, paramVal string) []byte {
		body := mkTDSAllHeaders()
		// ProcID switch 0xFFFF + ProcID 0x000A (sp_executesql) + OptionFlags 0x0000.
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		// Param 1 (statement): empty name, status 0, NVARCHARTYPE 0xe7, maxlen, collation(5), len, utf16.
		sqlBytes := encodeUTF16LE(sql)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(sqlBytes)), byte(len(sqlBytes)>>8))
		body = append(body, sqlBytes...)
		// Param 2 (@p1): name "@p1", value paramVal.
		pName := encodeUTF16LE("@p1")
		pBytes := encodeUTF16LE(paramVal)
		body = append(body, byte(len("@p1")))
		body = append(body, pName...)
		body = append(body, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(pBytes)), byte(len(pBytes)>>8))
		body = append(body, pBytes...)
		return mkTDSPacket(0x03, status, body)
	}
	// MS-TDS Transaction Manager Request (0x0E): RequestType 0x0005 (TM_BEGIN_XACT), isolation 0x00, name len 0.
	mkTDSTxMgr := func(status byte, reqType uint16) []byte {
		body := mkTDSAllHeaders()
		body = append(body, byte(reqType), byte(reqType>>8), 0x00, 0x00)
		return mkTDSPacket(0x0e, status, body)
	}

	t.Run("rpc_0x03_reset_bits_cross_test_and_in_test_repeat", func(t *testing.T) {
		rpcReset := mkTDSRPCExecSQL(0x09, "SELECT val FROM settings WHERE name = @p1", "timeout")
		rpcFresh := mkTDSRPCExecSQL(0x01, "SELECT val FROM settings WHERE name = @p1", "timeout")
		rpcOtherParam := mkTDSRPCExecSQL(0x01, "SELECT val FROM settings WHERE name = @p1", "region")
		t2Dummy := mkBin("t2-dummy-rpc", []byte("PING\r\n"), "PONG\r\n", recAt.Add(15*time.Second))

		// Run a: recorded in T1 with status 0x09 -> live T2 sends status 0x01 -> SERVED; different @p1 REFUSED.
		t1Mocks := []*models.Mock{
			mkBin("t1-rpc-reset", rpcReset, "RPC_TIMEOUT_VAL", recAt),
			t2Dummy,
		}
		mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmCross.Close)
		mmCross.SetExactMatching(true)
		mmCross.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmCross.SetColdCacheOwners(map[string]string{
			"t1-rpc-reset": "T1",
			"t2-dummy-rpc": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mmCross.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range t1Mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmCross.SetMocksWithWindow(nil, t1Mocks, models.BaseTime, recAt.Add(time.Hour))
		mmCross.ServeExactTest("T2", []*models.Mock{t2Dummy})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{rpcFresh}, mmCross); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "RPC_TIMEOUT_VAL" {
			t.Fatalf("Run a: cross-test TDS RPC 0x03 0x09->0x01 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{rpcOtherParam}, mmCross); err == nil && ok {
			t.Fatalf("Run a contrast: cross-test TDS RPC 0x03 different @p1 MUST refuse, got resp=%+v", resp)
		}

		// Run b: recorded once in T1 (0x01), sent twice in T1 (0x01, then 0x09) -> BOTH SERVED.
		ownRPC := []*models.Mock{mkBin("own-rpc", rpcFresh, "RPC_TIMEOUT_VAL", recAt)}
		mmOwn := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOwn.Close)
		mmOwn.SetExactMatching(true)
		mmOwn.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmOwn.SetMocksWithWindow(ownRPC, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mmOwn.ServeExactTest("T1", ownRPC)

		for i, req := range [][]byte{rpcFresh, rpcReset} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req}, mmOwn); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "RPC_TIMEOUT_VAL" {
				t.Fatalf("Run b call %d: in-test TDS RPC 0x03 repeat (0x01 then 0x09) MUST serve: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
	})

	t.Run("tds_tx_control_begin_commit_trancount_and_0x0e_repeatable_insert_still_refused", func(t *testing.T) {
		beginTran := mkTDSSQLBatch(0x01, "BEGIN TRAN")
		ifCommit := mkTDSSQLBatch(0x01, "IF @@TRANCOUNT > 0 COMMIT TRAN")
		commitTran := mkTDSSQLBatch(0x01, "COMMIT TRAN")
		insertBatch := mkTDSSQLBatch(0x01, "INSERT INTO items VALUES (1)")
		txMgrBegin := mkTDSTxMgr(0x01, 0x0005)
		t2Dummy := mkBin("t2-dummy-tx", []byte("PING\r\n"), "PONG\r\n", recAt.Add(15*time.Second))

		// Run a (pymssql cross-test): BEGIN TRAN recorded in T1 -> only T2 runs -> SERVED.
		t1Mocks := []*models.Mock{
			mkBin("t1-begin-tran", beginTran, "BEGIN_OK", recAt),
			t2Dummy,
		}
		mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmCross.Close)
		mmCross.SetExactMatching(true)
		mmCross.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmCross.SetColdCacheOwners(map[string]string{
			"t1-begin-tran": "T1",
			"t2-dummy-tx":   "T2",
		}, []string{"T1", "T2"}, nil, false)
		mmCross.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range t1Mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmCross.SetMocksWithWindow(nil, t1Mocks, models.BaseTime, recAt.Add(time.Hour))
		mmCross.ServeExactTest("T2", []*models.Mock{t2Dummy})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{beginTran}, mmCross); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "BEGIN_OK" {
			t.Fatalf("Run a: cross-test BEGIN TRAN MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Run b (pymssql parallel conns) + Run c (jTDS IF @@TRANCOUNT > 0 COMMIT TRAN 3x & Go 0x0E 2x)
		// + Contrast (BEGIN TRAN, INSERT, COMMIT TRAN sent twice -> 2nd INSERT MUST refuse).
		ownMocks := []*models.Mock{
			mkBin("own-begin", beginTran, "BEGIN_OK", recAt),
			mkBin("own-if-commit", ifCommit, "IF_COMMIT_OK", recAt.Add(time.Second)),
			mkBin("own-txmgr-0e", txMgrBegin, "TXMGR_OK", recAt.Add(2*time.Second)),
			mkBin("own-insert", insertBatch, "INS_OK", recAt.Add(3*time.Second)),
			mkBin("own-commit", commitTran, "COMMIT_OK", recAt.Add(4*time.Second)),
		}
		mmOwn := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOwn.Close)
		mmOwn.SetExactMatching(true)
		mmOwn.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmOwn.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mmOwn.ServeExactTest("T1", ownMocks)

		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{beginTran}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "BEGIN_OK" {
				t.Fatalf("Run b: BEGIN TRAN call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ifCommit}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "IF_COMMIT_OK" {
				t.Fatalf("Run c: IF @@TRANCOUNT > 0 COMMIT TRAN call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{txMgrBegin}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "TXMGR_OK" {
				t.Fatalf("Run c: TDS 0x0E BeginTx call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		// Contrast: BEGIN TRAN -> INSERT -> COMMIT TRAN once succeeds, 2nd INSERT MUST refuse.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insertBatch}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "INS_OK" {
			t.Fatalf("Contrast: first INSERT MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{commitTran}, mmOwn); err != nil || !ok || resp[0].Message[0].Data != "COMMIT_OK" {
			t.Fatalf("Contrast: COMMIT TRAN MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insertBatch}, mmOwn); err == nil && ok {
			t.Fatalf("Contrast: second INSERT inside repeated tx MUST refuse, got resp=%+v", resp)
		}
	})
}

func TestGeneric_TDSPreparedStatementsAndClickHouseInsertB1(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for i := 0; i < len(s); i++ {
			out = append(out, s[i], 0)
		}
		return out
	}
	mkTDSAllHeaders := func() []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		return h
	}
	mkTDSPacket := func(pktType, status byte, body []byte) []byte {
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		return append(pkt, body...)
	}
	mkTDSSQLBatch := func(status byte, sql string) []byte {
		body := append(mkTDSAllHeaders(), encodeUTF16LE(sql)...)
		return mkTDSPacket(0x01, status, body)
	}
	// MS-TDS RPC sp_prepare (ProcID 11 = 0x000B) or sp_prepexec (ProcID 13 = 0x000D).
	// Notice Param 1 (@handle INT OUTPUT) is 5 bytes (nameLen=0, status=1, INTN=0x26, maxLen=4, actLen=0),
	// shifting the following UTF-16LE @params and @stmt strings to an ODD byte offset!
	mkTDSSpPrepareOrPrepExec := func(procID uint16, status byte, paramDefs, sql, paramVal string) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, byte(procID), byte(procID>>8), 0x00, 0x00)
		// Param 1: @handle INT OUTPUT (5 bytes -> odd offset!).
		body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00)
		// Param 2: @params NVARCHAR
		pDefBytes := encodeUTF16LE(paramDefs)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(pDefBytes)), byte(len(pDefBytes)>>8))
		body = append(body, pDefBytes...)
		// Param 3: @stmt NVARCHAR (now at odd offset in body!)
		sqlBytes := encodeUTF16LE(sql)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(sqlBytes)), byte(len(sqlBytes)>>8))
		body = append(body, sqlBytes...)
		if paramVal != "" {
			pBytes := encodeUTF16LE(paramVal)
			body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
			body = append(body, byte(len(pBytes)), byte(len(pBytes)>>8))
			body = append(body, pBytes...)
		}
		return mkTDSPacket(0x03, status, body)
	}
	// MS-TDS RPC sp_execute (ProcID 12 = 0x000C): carries ONLY @handle (INT4) + parameter value, NO SQL text!
	mkTDSSpExecute := func(status byte, handle int32, paramVal string) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00)
		// Param 1: @handle INTN(4) = handle
		body = append(body, 0x00, 0x00, 0x26, 0x04, 0x04)
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		// Param 2: @P0 NVARCHAR
		pBytes := encodeUTF16LE(paramVal)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(pBytes)), byte(len(pBytes)>>8))
		body = append(body, pBytes...)
		return mkTDSPacket(0x03, status, body)
	}
	// MS-TDS Tabular Result (0x04) carrying a RETURNVALUE (0xAC) token with INTN(4) handle.
	mkTDSPrepareResp := func(handle int32, tag string) []byte {
		body := []byte{
			0xac,       // RETURNVALUE token
			0x00, 0x00, // ParamOrdinal = 0
			0x00,                   // ParamNameLen = 0
			0x01,                   // Status = OUTPUT
			0x00, 0x00, 0x00, 0x00, // UserType (TDS 7.2+ 4 bytes)
			0x00, 0x00, // Flags
			0x26, 0x04, 0x04, // INTNTYPE(4), actual len 4
		}
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		body = append(body, []byte(tag)...)
		return mkTDSPacket(0x04, 0x01, body)
	}
	mkBinResp := func(name, connID string, req, resp []byte, session bool, at time.Time) *models.Mock {
		lt := models.LifetimePerTest
		meta := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		if session {
			lt = models.LifetimeSession
			meta = map[string]string{}
		}
		if connID != "" {
			meta["connID"] = connID
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: !session,
				Lifetime:   lt,
			},
		}
	}

	t.Run("clickhouse_insert_timing_answers_and_single_recording", func(t *testing.T) {
		// Real ClickHouse Progress (0x03) + elapsed_ns + EndOfStream (0x05) answers that differ in timing.
		mkCHProgressOK := func(elapsedNS uint64) []byte {
			var b []byte
			b = append(b, 0x03) // ServerCodeProgress
			b = append(b, 0x01, 0x40, 0x00, 0x01, 0x00)
			var u [binary.MaxVarintLen64]byte
			n := binary.PutUvarint(u[:], elapsedNS)
			b = append(b, u[:n]...)
			b = append(b, 0x05) // ServerCodeEndOfStream
			return b
		}
		mkCHException := func(code uint32, msg string) []byte {
			b := make([]byte, 5, 6+len(msg))
			b[0] = 0x02 // ServerCodeException
			binary.LittleEndian.PutUint32(b[1:5], code)
			b = append(b, byte(len(msg)))
			b = append(b, []byte(msg)...)
			return b
		}
		ins1 := mkClickHouseQuery("qid-ch-t1", "default", "127.0.0.1:41060", "john", "laptop", "clickhouse-go",
			"INSERT INTO job_log (job, state) VALUES ('cleanup', 'finished')")
		ins2 := mkClickHouseQuery("qid-ch-t2", "default", "127.0.0.1:41061", "john", "laptop", "clickhouse-go",
			"INSERT INTO job_log (job, state) VALUES ('refresh', 'skipped')")
		insLive := mkClickHouseQuery("qid-ch-t3", "default", "127.0.0.1:52060", "ci", "ci-node", "clickhouse-go",
			"INSERT INTO job_log (job, state) VALUES ('cleanup', 'skipped')")
		// Extra mock on another table so "skipped" is in IsKnownRecordedValue even for the 1-recording INSERT test.
		otherTblMock := mkBinResp("other-skipped", "", mkClickHouseQuery("qid-other", "default", "127.0.0.1:41062", "john", "laptop", "clickhouse-go",
			"SELECT id FROM audit_log WHERE status = 'skipped'"), []byte("AUDIT_OK"), true, recAt.Add(2*time.Second))

		setupOut := func(mocks []*models.Mock) *proxy.MockManager {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
			names := make([]string, 0, len(mocks))
			for _, m := range mocks {
				names = append(names, m.Name)
			}
			mm.ServeExactPool(models.PoolKeyNone, names)
			return mm
		}

		// (a) Two ClickHouse INSERTs whose answers differ in elapsed nanoseconds -> SERVED.
		mmTiming := setupOut([]*models.Mock{
			mkBinResp("ch-t1", "", ins1, mkCHProgressOK(1250000), true, recAt),
			mkBinResp("ch-t2", "", ins2, mkCHProgressOK(3910000), true, recAt.Add(time.Second)),
		})
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mmTiming); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("(a) call %d/3: ClickHouse INSERT with differing elapsed_ns answers MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}

		// (b) Single-recording ClickHouse INSERT when 'skipped' is known from another recording -> SERVED.
		mmSingle := setupOut([]*models.Mock{
			mkBinResp("ch-s1", "", ins1, mkCHProgressOK(1250000), true, recAt),
			otherTblMock,
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mmSingle); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("(b) single-recording ClickHouse INSERT with known word 'skipped' MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (c) Contrast: same-table ClickHouse Exception (0x02) recording -> REFUSED.
		mmExc := setupOut([]*models.Mock{
			mkBinResp("ch-x1", "", ins1, mkCHProgressOK(1250000), true, recAt),
			mkBinResp("ch-x2", "", ins2, mkCHException(57, "DB::Exception: table error"), true, recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mmExc); err == nil && ok {
			t.Fatalf("(c) contrast: ClickHouse INSERT with same-table Exception recording MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("jtds_sp_prepare_and_sp_execute_findbyid_repeat_3x", func(t *testing.T) {
		prepReq := mkTDSSpPrepareOrPrepExec(0x000b, 0x01, "@P0 nvarchar(40)", "SELECT id, name FROM users WHERE id = @P0", "")
		prepResp := mkTDSPrepareResp(1, "PREP_H1")
		execReq := mkTDSSpExecute(0x01, 1, "7")
		ownMocks := []*models.Mock{
			mkBinResp("t1-prep", "conn-1", prepReq, prepResp, false, recAt),
			mkBinResp("t1-exec", "conn-1", execReq, []byte("USER_7_ROW"), false, recAt.Add(time.Second)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", ownMocks)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepReq}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("sp_prepare MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Run a: sp_execute findById(7) call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("jtds_sp_prepare_cross_test_fresh_conn", func(t *testing.T) {
		prepReq := mkTDSSpPrepareOrPrepExec(0x000b, 0x01, "@P0 nvarchar(40)", "SELECT id, name FROM users WHERE id = @P0", "")
		prepResp := mkTDSPrepareResp(1, "PREP_H1")
		execReq := mkTDSSpExecute(0x01, 1, "7")
		t2Dummy := mkBinResp("t2-dummy-prep", "conn-2", []byte("PING\r\n"), []byte("PONG\r\n"), false, recAt.Add(15*time.Second))
		allMocks := []*models.Mock{
			mkBinResp("t1-prep", "conn-1", prepReq, prepResp, false, recAt),
			mkBinResp("t1-exec", "conn-1", execReq, []byte("USER_7_ROW"), false, recAt.Add(time.Second)),
			t2Dummy,
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetColdCacheOwners(map[string]string{
			"t1-prep":       "T1",
			"t1-exec":       "T1",
			"t2-dummy-prep": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T2", []*models.Mock{t2Dummy})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepReq}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Run b: cross-test sp_prepare on fresh conn MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execReq}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Run b: cross-test sp_execute after sp_prepare MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		execDiffParam := mkTDSSpExecute(0x01, 1, "99")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execDiffParam}, mm); err == nil && ok {
			t.Fatalf("Run b contrast: cross-test sp_execute with different param MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("jtds_sp_prepexec_odd_offset_select_cross_test_and_diff_param_refused", func(t *testing.T) {
		prepExecRec := mkTDSSpPrepareOrPrepExec(0x000d, 0x09, "@P0 nvarchar(40)", "SELECT val FROM settings WHERE name = @P0", "timeout")
		prepExecLive := mkTDSSpPrepareOrPrepExec(0x000d, 0x01, "@P0 nvarchar(40)", "SELECT val FROM settings WHERE name = @P0", "timeout")
		prepExecOther := mkTDSSpPrepareOrPrepExec(0x000d, 0x01, "@P0 nvarchar(40)", "SELECT val FROM settings WHERE name = @P0", "region")
		t2Dummy := mkBinResp("t2-dummy-pe", "conn-2", []byte("PING\r\n"), []byte("PONG\r\n"), false, recAt.Add(15*time.Second))
		allMocks := []*models.Mock{
			mkBinResp("t1-prepexec", "conn-1", prepExecRec, mkTDSPrepareResp(1, "SETTINGS_TIMEOUT"), false, recAt),
			t2Dummy,
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetColdCacheOwners(map[string]string{
			"t1-prepexec": "T1",
			"t2-dummy-pe": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T2", []*models.Mock{t2Dummy})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepExecLive}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Run c: cross-test odd-offset sp_prepexec SELECT (0x09->0x01) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepExecOther}, mm); err == nil && ok {
			t.Fatalf("Run c contrast: cross-test sp_prepexec with different param MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("jtds_readonly_tx_sp_prepare_sp_execute_commit_3x", func(t *testing.T) {
		prepReq := mkTDSSpPrepareOrPrepExec(0x000b, 0x01, "@P0 nvarchar(40)", "SELECT id FROM users WHERE id = @P0", "")
		prepResp := mkTDSPrepareResp(1, "PREP_TX")
		execReq := mkTDSSpExecute(0x01, 1, "7")
		commitReq := mkTDSSQLBatch(0x01, "IF @@TRANCOUNT > 0 COMMIT TRAN")
		ownMocks := []*models.Mock{
			mkBinResp("tx-prep", "conn-tx", prepReq, prepResp, false, recAt),
			mkBinResp("tx-exec", "conn-tx", execReq, []byte("USER_7"), false, recAt.Add(time.Second)),
			mkBinResp("tx-commit", "conn-tx", commitReq, []byte("COMMIT_OK"), false, recAt.Add(2*time.Second)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", ownMocks)

		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Run d iter %d/3 sp_prepare MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Run d iter %d/3 sp_execute MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{commitReq}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Run d iter %d/3 COMMIT MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("jtds_prepared_insert_same_handle_other_conn_2nd_execute_refused", func(t *testing.T) {
		// conn-1 prepares handle 1 for SELECT; conn-2 prepares SAME handle 1 for INSERT!
		// Repeating conn-2's sp_execute(1, "item-a") MUST still be refused!
		prepSel := mkTDSSpPrepareOrPrepExec(0x000b, 0x01, "@P0 nvarchar(40)", "SELECT id FROM users WHERE id = @P0", "")
		execSel := mkTDSSpExecute(0x01, 1, "7")
		prepIns := mkTDSSpPrepareOrPrepExec(0x000b, 0x01, "@P0 nvarchar(40)", "INSERT INTO items (name) VALUES (@P0)", "")
		execIns := mkTDSSpExecute(0x01, 1, "item-a")
		ownMocks := []*models.Mock{
			mkBinResp("c1-prep-sel", "conn-1", prepSel, mkTDSPrepareResp(1, "PREP_SEL"), false, recAt),
			mkBinResp("c1-exec-sel", "conn-1", execSel, []byte("USER_7"), false, recAt.Add(time.Second)),
			mkBinResp("c2-prep-ins", "conn-2", prepIns, mkTDSPrepareResp(1, "PREP_INS"), false, recAt.Add(2*time.Second)),
			mkBinResp("c2-exec-ins", "conn-2", execIns, []byte("INS_OK"), false, recAt.Add(3*time.Second)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", ownMocks)

		// Serve conn-1 SELECT prepare + execute twice (both MUST serve).
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSel}, mm); err != nil || !ok {
			t.Fatalf("conn-1 sp_prepare SELECT MUST serve: ok=%v err=%v", ok, err)
		}
		for i := 1; i <= 2; i++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execSel}, mm); err != nil || !ok {
				t.Fatalf("conn-1 sp_execute SELECT call %d/2 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
		// Serve conn-2 INSERT prepare + first execute (MUST serve), then 2nd execute (MUST refuse!).
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepIns}, mm); err != nil || !ok {
			t.Fatalf("conn-2 sp_prepare INSERT MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execIns}, mm); err != nil || !ok {
			t.Fatalf("conn-2 first sp_execute INSERT MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execIns}, mm); err == nil && ok {
			t.Fatalf("contrast: conn-2 second sp_execute INSERT (same handle 1 as conn-1 SELECT!) MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("stomp_heartbeat_lf_crlf_repeat_3x", func(t *testing.T) {
		ownMocks := []*models.Mock{
			mkBinResp("stomp-hb-lf", "conn-hb", []byte("\n"), []byte("\n"), false, recAt),
			mkBinResp("stomp-hb-crlf", "conn-hb", []byte("\r\n"), []byte("\r\n"), false, recAt.Add(time.Second)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", ownMocks)

		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("\n")}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("STOMP LF heartbeat call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("\r\n")}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("STOMP CRLF heartbeat call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})
}

func TestGeneric_TDSPreparedRepeatEdgeCasesAndUnprepare(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for i := 0; i < len(s); i++ {
			out = append(out, s[i], 0)
		}
		return out
	}
	mkTDSAllHeaders := func() []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		return h
	}
	mkTDSPacket := func(pktType, status byte, body []byte) []byte {
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		return append(pkt, body...)
	}
	mkTDSSpPrepare := func(status byte, paramDefs, sql string) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0b, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00)
		pDefBytes := encodeUTF16LE(paramDefs)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(pDefBytes)), byte(len(pDefBytes)>>8))
		body = append(body, pDefBytes...)
		sqlBytes := encodeUTF16LE(sql)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(sqlBytes)), byte(len(sqlBytes)>>8))
		body = append(body, sqlBytes...)
		return mkTDSPacket(0x03, status, body)
	}
	mkTDSSpExecute := func(status byte, handle int32, paramVal string) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x00, 0x26, 0x04, 0x04)
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		pBytes := encodeUTF16LE(paramVal)
		body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34)
		body = append(body, byte(len(pBytes)), byte(len(pBytes)>>8))
		body = append(body, pBytes...)
		return mkTDSPacket(0x03, status, body)
	}
	mkTDSSpUnprepare := func(status byte, handle int32, byName bool) []byte {
		body := mkTDSAllHeaders()
		if byName {
			name := "sp_unprepare"
			body = append(body, byte(len(name)), 0x00)
			body = append(body, encodeUTF16LE(name)...)
			body = append(body, 0x00, 0x00)
		} else {
			body = append(body, 0xff, 0xff, 0x0f, 0x00, 0x00, 0x00)
		}
		body = append(body, 0x00, 0x00, 0x26, 0x04, 0x04)
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		return mkTDSPacket(0x03, status, body)
	}
	mkTDSPrepareResp := func(handle int32, tag string) []byte {
		body := []byte{
			0xac, 0x00, 0x00, 0x00, 0x01,
			0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x26, 0x04, 0x04,
		}
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		body = append(body, []byte(tag)...)
		return mkTDSPacket(0x04, 0x01, body)
	}
	mkBin := func(name, connID string, req, resp []byte, session bool, at time.Time) *models.Mock {
		lt := models.LifetimePerTest
		meta := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		if session {
			lt = models.LifetimeSession
			meta = map[string]string{}
		}
		if connID != "" {
			meta["connID"] = connID
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: !session,
				Lifetime:   lt,
			},
		}
	}

	prepSel := mkTDSSpPrepare(0x01, "@P0 nvarchar(40)", "SELECT id, name FROM users WHERE id = @P0")
	prepSelResp := mkTDSPrepareResp(1, "PREP_SEL_1")
	execH1Id7 := mkTDSSpExecute(0x01, 1, "7")

	t.Run("sp_prepare_at_startup_then_sp_execute_repeat_in_test2", func(t *testing.T) {
		mBootPrep := mkBin("boot-prep", "conn-pool-1", prepSel, prepSelResp, true, recAt)
		mT2Exec := mkBin("t2-exec", "conn-pool-1", execH1Id7, []byte("USER_7"), false, recAt.Add(10*time.Second))
		allMocks := []*models.Mock{mBootPrep, mT2Exec}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		// Answer sp_prepare outside any test (start-up), then open T2 and repeat sp_execute(1, 7) twice.
		mm.SetMocksWithWindow(nil, []*models.Mock{mBootPrep.DeepCopy()}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-prep"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSel}, mm); err != nil || !ok {
			t.Fatalf("startup sp_prepare MUST serve: ok=%v err=%v", ok, err)
		}
		mm.SetMocksWithWindow([]*models.Mock{mT2Exec.DeepCopy()}, []*models.Mock{mBootPrep.DeepCopy()}, recAt.Add(9*time.Second), recAt.Add(20*time.Second))
		mm.ServeExactTest("T2", []*models.Mock{mT2Exec.DeepCopy()})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("startup-prepared sp_execute call %d/2 in T2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("sp_prepare_only_in_test1_then_sp_execute_repeat_in_test2", func(t *testing.T) {
		mT1Prep := mkBin("t1-prep", "conn-pool-1", prepSel, prepSelResp, false, recAt)
		mT2Exec := mkBin("t2-exec", "conn-pool-1", execH1Id7, []byte("USER_7"), false, recAt.Add(10*time.Second))
		allMocks := []*models.Mock{mT1Prep, mT2Exec}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetColdCacheOwners(map[string]string{
			"t1-prep": "T1",
			"t2-exec": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		// Only T2 runs: T2 has only its own sp_execute(1, 7) recorded once; T1's sp_prepare was never answered.
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T2", []*models.Mock{mT2Exec.DeepCopy()})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("T1-prepared sp_execute call %d/2 in T2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("window_reopened_between_tests_then_sp_execute_repeat_in_test2", func(t *testing.T) {
		mT1Prep := mkBin("t1-prep-win", "conn-pool-1", prepSel, prepSelResp, false, recAt)
		mT2Exec := mkBin("t2-exec-win", "conn-pool-1", execH1Id7, []byte("USER_7"), false, recAt.Add(10*time.Second))
		allMocks := []*models.Mock{mT1Prep, mT2Exec}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		// Run T1 (answers sp_prepare), then reopen window via SetFilteredMocksWithWindow for T2 (which clears derived state).
		mm.SetMocksWithWindow([]*models.Mock{mT1Prep.DeepCopy()}, nil, recAt.Add(-time.Second), recAt.Add(5*time.Second))
		mm.ServeExactTest("T1", []*models.Mock{mT1Prep.DeepCopy()})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSel}, mm); err != nil || !ok {
			t.Fatalf("T1 sp_prepare MUST serve: ok=%v err=%v", ok, err)
		}
		if !mm.SetFilteredMocksWithWindow([]*models.Mock{mT2Exec.DeepCopy()}, recAt.Add(9*time.Second), recAt.Add(20*time.Second)) {
			t.Fatalf("SetFilteredMocksWithWindow MUST succeed when reopening window for T2")
		}
		mm.ServeExactTest("T2", []*models.Mock{mT2Exec.DeepCopy()})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("after reopened window, sp_execute call %d/2 in T2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("same_handle_and_id_select_on_conn1_update_on_conn2", func(t *testing.T) {
		prepUpd := mkTDSSpPrepare(0x01, "@P0 nvarchar(40)", "UPDATE users SET seen = 1 WHERE id = @P0")
		prepUpdResp := mkTDSPrepareResp(1, "PREP_UPD_1")
		// IDENTICAL sp_execute(handle=1, @P0="7") bytes on both conn-1 (SELECT) and conn-2 (UPDATE)!
		mC1Prep := mkBin("c1-prep-sel", "conn-1", prepSel, prepSelResp, false, recAt)
		mC1Exec := mkBin("c1-exec-sel", "conn-1", execH1Id7, []byte("USER_7_ROW"), false, recAt.Add(time.Second))
		mC2Prep := mkBin("c2-prep-upd", "conn-2", prepUpd, prepUpdResp, false, recAt.Add(10*time.Second))
		mC2Exec := mkBin("c2-exec-upd", "conn-2", execH1Id7, []byte("UPD_1_ROW"), false, recAt.Add(11*time.Second))
		allMocks := []*models.Mock{mC1Prep, mC1Exec, mC2Prep, mC2Exec}

		// T1 owns conn-1 SELECT: repeating sp_execute(1, 7) MUST serve even though conn-2 UPDATE shares identical bytes!
		mmSel := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmSel.Close)
		mmSel.SetExactMatching(true)
		mmSel.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmSel.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmSel.SetMocksWithWindow([]*models.Mock{mC1Exec.DeepCopy()}, nil, recAt.Add(-time.Second), recAt.Add(5*time.Second))
		mmSel.ServeExactTest("T1", []*models.Mock{mC1Exec.DeepCopy()})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mmSel); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("conn-1 SELECT sp_execute(1,7) call %d/2 MUST serve despite conn-2 UPDATE: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}

		// T2 owns conn-2 UPDATE: 1st sp_execute(1, 7) serves, 2nd repeat MUST refuse!
		mmUpd := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmUpd.Close)
		mmUpd.SetExactMatching(true)
		mmUpd.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmUpd.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmUpd.SetMocksWithWindow([]*models.Mock{mC2Exec.DeepCopy()}, nil, recAt.Add(9*time.Second), recAt.Add(15*time.Second))
		mmUpd.ServeExactTest("T2", []*models.Mock{mC2Exec.DeepCopy()})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mmUpd); err != nil || !ok {
			t.Fatalf("conn-2 UPDATE sp_execute(1,7) call 1/2 MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mmUpd); err == nil && ok {
			t.Fatalf("conn-2 UPDATE sp_execute(1,7) call 2/2 MUST refuse despite conn-1 SELECT, got resp=%+v", resp)
		}
	})

	t.Run("sp_unprepare_3_full_rounds_in_one_test", func(t *testing.T) {
		unprepProcID := mkTDSSpUnprepare(0x01, 1, false)
		unprepByName := mkTDSSpUnprepare(0x01, 1, true)
		ownMocks := []*models.Mock{
			mkBin("u-prep", "conn-u", prepSel, prepSelResp, false, recAt),
			mkBin("u-exec", "conn-u", execH1Id7, []byte("USER_7"), false, recAt.Add(time.Second)),
			mkBin("u-unprep-id", "conn-u", unprepProcID, []byte("UNPREP_OK"), false, recAt.Add(2*time.Second)),
			mkBin("u-unprep-name", "conn-u", unprepByName, []byte("UNPREP_NAME_OK"), false, recAt.Add(3*time.Second)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(ownMocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", ownMocks)

		for i := 1; i <= 3; i++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSel}, mm); err != nil || !ok {
				t.Fatalf("round %d/3 sp_prepare MUST serve: ok=%v err=%v", i, ok, err)
			}
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execH1Id7}, mm); err != nil || !ok {
				t.Fatalf("round %d/3 sp_execute MUST serve: ok=%v err=%v", i, ok, err)
			}
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{unprepProcID}, mm); err != nil || !ok {
				t.Fatalf("round %d/3 sp_unprepare (ProcID 15) MUST serve: ok=%v err=%v", i, ok, err)
			}
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{unprepByName}, mm); err != nil || !ok {
				t.Fatalf("round %d/3 sp_unprepare (by name) MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("sp_unprepare_cross_test_from_test1", func(t *testing.T) {
		unprepRec := mkTDSSpUnprepare(0x09, 1, false)
		unprepLive := mkTDSSpUnprepare(0x01, 1, false)
		t2Dummy := mkBin("t2-dummy-unp", "conn-2", []byte("PING\r\n"), []byte("PONG\r\n"), false, recAt.Add(15*time.Second))
		allMocks := []*models.Mock{
			mkBin("t1-u-prep", "conn-1", prepSel, prepSelResp, false, recAt),
			mkBin("t1-u-exec", "conn-1", execH1Id7, []byte("USER_7"), false, recAt.Add(time.Second)),
			mkBin("t1-u-unprep", "conn-1", unprepRec, []byte("UNPREP_OK"), false, recAt.Add(2*time.Second)),
			t2Dummy,
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetColdCacheOwners(map[string]string{
			"t1-u-prep":    "T1",
			"t1-u-exec":    "T1",
			"t1-u-unprep":  "T1",
			"t2-dummy-unp": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T2", []*models.Mock{t2Dummy})

		for _, tc := range []struct {
			name string
			req  []byte
		}{
			{"sp_prepare", prepSel},
			{"sp_execute", execH1Id7},
			{"sp_unprepare", unprepLive},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.req}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("cross-test %s MUST serve: ok=%v resp=%+v err=%v", tc.name, ok, resp, err)
			}
		}
	})
}

func TestGeneric_OpenSourceRESPAndBareNumberWalkBlockers(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkRESP := func(args ...string) []byte {
		var b []byte
		b = append(b, fmt.Sprintf("*%d\r\n", len(args))...)
		for _, a := range args {
			b = append(b, fmt.Sprintf("$%d\r\n%s\r\n", len(a), a)...)
		}
		return b
	}
	mkTextMock := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: string(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}
	mkBinMock := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}
	setupOwn := func(mocks []*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}
	mkAMQPPublish := func(exch, rk, body string) []byte {
		// Method frame: class 60 (basic), method 40 (publish)
		var mp []byte
		mp = append(mp, 0x00, 0x3c, 0x00, 0x28, 0x00, 0x00)
		mp = append(mp, byte(len(exch)))
		mp = append(mp, []byte(exch)...)
		mp = append(mp, byte(len(rk)))
		mp = append(mp, []byte(rk)...)
		mp = append(mp, 0x00)
		wrap := func(ftype byte, payload []byte) []byte {
			f := make([]byte, 7+len(payload)+1)
			f[0] = ftype
			binary.BigEndian.PutUint16(f[1:3], 1)
			binary.BigEndian.PutUint32(f[3:7], uint32(len(payload)))
			copy(f[7:], payload)
			f[len(f)-1] = 0xce
			return f
		}
		// Header frame: class 60, weight 0, body size uint64, prop flags 0
		hp := make([]byte, 14)
		binary.BigEndian.PutUint16(hp[0:2], 60)
		binary.BigEndian.PutUint64(hp[4:12], uint64(len(body)))
		var out []byte
		out = append(out, wrap(1, mp)...)
		out = append(out, wrap(2, hp)...)
		out = append(out, wrap(3, []byte(body))...)
		return out
	}

	t.Run("walk_b1_bare_number_on_own_line_and_amqp_body", func(t *testing.T) {
		// 1. Redis SET otp:user:42 483920 EX 300 -> live 120394 (SERVED w/ notice)
		mmOTP := setupOwn([]*models.Mock{mkTextMock("redis-otp", mkRESP("SET", "otp:user:42", "483920", "EX", "300"), "+OK\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "otp:user:42", "120394", "EX", "300")}, mmOTP); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Redis SET otp bare number MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// 2. Redis SETEX blacklist:<jti> 3599 1 -> live 3598 (SERVED)
		mmSetex := setupOwn([]*models.Mock{mkTextMock("redis-setex", mkRESP("SETEX", "blacklist:tok-1", "3599", "1"), "+OK\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SETEX", "blacklist:tok-1", "3598", "1")}, mmSetex); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Redis SETEX TTL bare number MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// 3. Django memcached set :1:otp:42 0 300 6\r\n483920\r\n -> live 120394 (SERVED)
		mmMC := setupOwn([]*models.Mock{mkTextMock("mc-otp", []byte("set :1:otp:42 0 300 6\r\n483920\r\n"), "STORED\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("set :1:otp:42 0 300 6\r\n120394\r\n")}, mmMC); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("memcached set bare number body MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// 4. beanstalkd put 0 0 60 4\r\n1042\r\n -> live 1043 (SERVED)
		mmBS := setupOwn([]*models.Mock{mkTextMock("bs-put", []byte("put 0 0 60 4\r\n1042\r\n"), "INSERTED 1\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("put 0 0 60 4\r\n1043\r\n")}, mmBS); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("beanstalkd put bare number body MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// 5. AMQP publish with bare numeric body "483920" -> live "120394" (SERVED)
		mmAMQP := setupOwn([]*models.Mock{mkBinMock("amqp-num", mkAMQPPublish("events", "otp.sent", "483920"), "ACK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPPublish("events", "otp.sent", "120394")}, mmAMQP); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("AMQP publish bare number body MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// Contrast A: non-numeric status word PENDING -> SHIPPED MUST refuse!
		mmStatus := setupOwn([]*models.Mock{mkTextMock("redis-status", mkRESP("SET", "order:42:status", "PENDING"), "+OK\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "order:42:status", "SHIPPED")}, mmStatus); err == nil && ok {
			t.Fatalf("contrast: Redis SET PENDING->SHIPPED MUST refuse, got resp=%+v", resp)
		}
		// Contrast B: known number (IsKnownValue or IsKnownRecordedValue) MUST refuse on both RESP word 0 and AMQP body!
		baseJudgeOpts := dynamicval.Options{
			RecordedAt: recAt,
			Now:        recAt.Add(time.Minute),
		}
		knownValOpts := baseJudgeOpts
		knownValOpts.IsKnownValue = func(v string) bool { return v == "999888" }
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, mkRESP("SET", "otp:user:42", "483920", "EX", "300"), mkRESP("SET", "otp:user:42", "999888", "EX", "300"), knownValOpts); k != "different" {
			t.Fatalf("contrast: Redis SET known IsKnownValue number 999888 MUST refuse, got %s", k)
		}
		knownRecOpts := baseJudgeOpts
		knownRecOpts.IsKnownRecordedValue = func(v string) bool { return v == "999888" }
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, mkRESP("SET", "otp:user:42", "483920", "EX", "300"), mkRESP("SET", "otp:user:42", "999888", "EX", "300"), knownRecOpts); k != "different" {
			t.Fatalf("contrast: Redis SET known IsKnownRecordedValue number 999888 MUST refuse, got %s", k)
		}
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, mkAMQPPublish("events", "otp.sent", "483920"), mkAMQPPublish("events", "otp.sent", "999888"), knownRecOpts); k != "different" {
			t.Fatalf("contrast: AMQP bare number known IsKnownRecordedValue 999888 MUST refuse, got %s", k)
		}
	})

	t.Run("walk_b2_resp_bulk_len_shift_json_timestamp_and_amount_contrast", func(t *testing.T) {
		recJSON := `{"user":"alice","amount":500,"ts":"2026-12-26T10:00:00.123456Z","duration_ms":120}`
		liveShortJSON := `{"user":"alice","amount":500,"ts":"2026-12-26T10:01:00.12345Z","duration_ms":9}`
		liveDiffAmtJSON := `{"user":"alice","amount":9999,"ts":"2026-12-26T10:01:00.12345Z","duration_ms":9}`

		mm := setupOwn([]*models.Mock{
			mkTextMock("redis-incr-distractor", mkRESP("INCR", "hits:total"), ":1\r\n", recAt),
			mkTextMock("redis-json-len", mkRESP("SET", "cache:alice", recJSON), "+OK\r\n", recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "cache:alice", liveShortJSON)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "+OK\r\n" {
			t.Fatalf("RESP SET JSON with shifted $<len> ($%d->$%d) MUST serve +OK (not INCR :1): ok=%v resp=%+v err=%v", len(recJSON), len(liveShortJSON), ok, resp, err)
		}
		// Contrast: changed JSON amount MUST still refuse (and NEVER receive INCR's :1)!
		mmAmt := setupOwn([]*models.Mock{
			mkTextMock("redis-incr-distractor-2", mkRESP("INCR", "hits:total"), ":1\r\n", recAt),
			mkTextMock("redis-json-amt", mkRESP("SET", "cache:alice", recJSON), "+OK\r\n", recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "cache:alice", liveDiffAmtJSON)}, mmAmt); err == nil && ok {
			t.Fatalf("contrast: RESP SET JSON with changed amount 500->9999 MUST refuse (never INCR :1), got resp=%+v", resp)
		}
	})

	t.Run("walk_b3_resp_read_repeat_cross_test_hello_and_incr_contrast", func(t *testing.T) {
		getFlags := mkRESP("GET", "flags")
		hello3 := mkRESP("HELLO", "3")
		incrCnt := mkRESP("INCR", "hits:total")
		pipeReads := append(mkRESP("GET", "flags"), mkRESP("HGET", "cfg", "region")...)

		// In-test repeats: GET 3x, HELLO 3 2x, read pipeline 2x -> ALL SERVED; INCR 2nd -> REFUSED.
		ownMocks := []*models.Mock{
			mkTextMock("r-get", getFlags, "$2\r\non\r\n", recAt),
			mkTextMock("r-hello", hello3, "%1\r\n+server\r\n+redis\r\n", recAt.Add(time.Second)),
			mkTextMock("r-pipe", pipeReads, "$2\r\non\r\n$2\r\nus\r\n", recAt.Add(2*time.Second)),
			mkTextMock("r-incr", incrCnt, ":1\r\n", recAt.Add(3*time.Second)),
		}
		mmOwn := setupOwn(ownMocks)
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{getFlags}, mmOwn); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Redis GET call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{hello3}, mmOwn); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Redis HELLO 3 call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pipeReads}, mmOwn); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Redis read pipeline call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{incrCnt}, mmOwn); err != nil || !ok {
			t.Fatalf("Redis INCR call 1/2 MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{incrCnt}, mmOwn); err == nil && ok {
			t.Fatalf("contrast: Redis INCR call 2/2 MUST refuse, got resp=%+v", resp)
		}

		// Cross-test Redis GET recorded in T1 -> only T2 runs -> SERVED!
		t2Dummy := mkTextMock("t2-dummy-resp", []byte("PING\r\n"), "PONG\r\n", recAt.Add(15*time.Second))
		allMocks := []*models.Mock{
			mkTextMock("t1-r-get", getFlags, "$2\r\non\r\n", recAt),
			t2Dummy,
		}
		mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmCross.Close)
		mmCross.SetExactMatching(true)
		mmCross.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmCross.SetColdCacheOwners(map[string]string{
			"t1-r-get":      "T1",
			"t2-dummy-resp": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mmCross.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmCross.SetMocksWithWindow(nil, allMocks, models.BaseTime, recAt.Add(time.Hour))
		mmCross.ServeExactTest("T2", []*models.Mock{t2Dummy})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{getFlags}, mmCross); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("cross-test Redis GET MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})
}

func TestGeneric_RedisAuthPriceMaskAndPreparedScanCache(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkRESP := func(args ...string) []byte {
		var b []byte
		b = append(b, fmt.Sprintf("*%d\r\n", len(args))...)
		for _, a := range args {
			b = append(b, fmt.Sprintf("$%d\r\n%s\r\n", len(a), a)...)
		}
		return b
	}
	mkTextMock := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: string(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}
	setupOwn := func(mocks []*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}

	t.Run("b1_redis_auth_repeat_in_test", func(t *testing.T) {
		authCmd := mkRESP("AUTH", "s3cr3tpass")
		mm := setupOwn([]*models.Mock{mkTextMock("r-auth", authCmd, "+OK\r\n", recAt)})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{authCmd}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Redis AUTH call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("b1_redis_auth_select_pipeline_repeat_in_test", func(t *testing.T) {
		pipeAuthSel := append(mkRESP("AUTH", "s3cr3tpass"), mkRESP("SELECT", "0")...)
		mm := setupOwn([]*models.Mock{mkTextMock("r-auth-sel", pipeAuthSel, "+OK\r\n+OK\r\n", recAt)})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pipeAuthSel}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("Redis AUTH+SELECT pipeline call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("b1_redis_auth_cross_test_and_otherpass_not_lent", func(t *testing.T) {
		authCmd := mkRESP("AUTH", "s3cr3tpass")
		authOther := mkRESP("AUTH", "otherpass")
		getFlags := mkRESP("GET", "flags")
		t2Dummy := mkTextMock("t2-dummy-auth", mkRESP("SET", "t2:own", "val"), "+T2_OWN\r\n", recAt.Add(15*time.Second))
		allMocks := []*models.Mock{
			mkTextMock("t1-auth", authCmd, "+AUTH_OK\r\n", recAt),
			mkTextMock("t1-get", getFlags, "$2\r\non\r\n", recAt.Add(time.Second)),
			t2Dummy,
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetColdCacheOwners(map[string]string{
			"t1-auth":       "T1",
			"t1-get":        "T1",
			"t2-dummy-auth": "T2",
		}, []string{"T1", "T2"}, nil, false)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T2", []*models.Mock{t2Dummy.DeepCopy()})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{authCmd}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "+AUTH_OK\r\n" {
			t.Fatalf("cross-test Redis AUTH MUST serve +AUTH_OK: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{getFlags}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "$2\r\non\r\n" {
			t.Fatalf("cross-test Redis GET after AUTH MUST serve on: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{authOther}, mm); err == nil && ok {
			t.Fatalf("contrast: cross-test Redis AUTH otherpass MUST NOT be lent, got resp=%+v", resp)
		}
	})

	t.Run("f1_redis_dollar_price_value_refused_while_length_line_serves", func(t *testing.T) {
		mmDec := setupOwn([]*models.Mock{mkTextMock("r-price-dec", mkRESP("SET", "price:42", "$19.99"), "+OK\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "price:42", "$24.99")}, mmDec); err == nil && ok {
			t.Fatalf("Redis SET price:42 $19.99->$24.99 MUST refuse, got resp=%+v", resp)
		}
		mmInt := setupOwn([]*models.Mock{mkTextMock("r-price-int", mkRESP("SET", "price:42", "$19"), "+OK\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "price:42", "$24")}, mmInt); err == nil && ok {
			t.Fatalf("Redis SET price:42 $19->$24 MUST refuse, got resp=%+v", resp)
		}
		// Contrast: actual $<len> line shift ($82 -> $79) on drifted JSON timestamp still serves.
		recJSON := `{"user":"alice","amount":500,"ts":"2026-12-26T10:00:00.123456Z","duration_ms":120}`
		liveJSON := `{"user":"alice","amount":500,"ts":"2026-12-26T10:01:00.12345Z","duration_ms":9}`
		mmLen := setupOwn([]*models.Mock{mkTextMock("r-json-len", mkRESP("SET", "cache:alice", recJSON), "+OK\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "cache:alice", liveJSON)}, mmLen); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Redis SET JSON length-line shift MUST still serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("f2_prepared_select_scan_cached_across_windows_same_gen", func(t *testing.T) {
		encodeUTF16LE := func(s string) []byte {
			out := make([]byte, 0, len(s)*2)
			for i := 0; i < len(s); i++ {
				out = append(out, s[i], 0)
			}
			return out
		}
		mkTDSAllHeaders := func() []byte {
			h := make([]byte, 22)
			binary.LittleEndian.PutUint32(h[0:4], 22)
			binary.LittleEndian.PutUint32(h[4:8], 18)
			binary.LittleEndian.PutUint16(h[8:10], 0x0002)
			binary.LittleEndian.PutUint32(h[18:22], 1)
			return h
		}
		mkTDSPacket := func(pktType, status byte, body []byte) []byte {
			pktLen := 8 + len(body)
			pkt := make([]byte, 8, pktLen)
			pkt[0] = pktType
			pkt[1] = status
			binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
			pkt[6] = 1
			return append(pkt, body...)
		}
		mkTDSSpPrepare := func(paramDefs, sql string) []byte {
			body := mkTDSAllHeaders()
			body = append(body, 0xff, 0xff, 0x0b, 0x00, 0x00, 0x00, 0x00, 0x01, 0x26, 0x04, 0x00)
			pDefBytes := encodeUTF16LE(paramDefs)
			body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34, byte(len(pDefBytes)), byte(len(pDefBytes)>>8))
			body = append(body, pDefBytes...)
			sqlBytes := encodeUTF16LE(sql)
			body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34, byte(len(sqlBytes)), byte(len(sqlBytes)>>8))
			body = append(body, sqlBytes...)
			return mkTDSPacket(0x03, 0x01, body)
		}
		mkTDSSpExecute := func(handle int32, paramVal string) []byte {
			body := mkTDSAllHeaders()
			body = append(body, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00, 0x00, 0x00, 0x26, 0x04, 0x04)
			var hbuf [4]byte
			binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
			body = append(body, hbuf[:]...)
			pBytes := encodeUTF16LE(paramVal)
			body = append(body, 0x00, 0x00, 0xe7, 0x40, 0x00, 0x09, 0x04, 0xd0, 0x00, 0x34, byte(len(pBytes)), byte(len(pBytes)>>8))
			body = append(body, pBytes...)
			return mkTDSPacket(0x03, 0x01, body)
		}
		mkTDSPrepareResp := func(handle int32) []byte {
			body := []byte{0xac, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x26, 0x04, 0x04}
			var hbuf [4]byte
			binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
			body = append(body, hbuf[:]...)
			return mkTDSPacket(0x04, 0x01, body)
		}
		mkBin := func(name, connID string, req, resp []byte, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest, "connID": connID},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
				},
				TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
			}
		}

		prepReq := mkTDSSpPrepare("@P0 nvarchar(40)", "SELECT id FROM users WHERE id = @P0")
		execReq := mkTDSSpExecute(1, "7")
		mPrep := mkBin("f2-prep", "conn-f2", prepReq, mkTDSPrepareResp(1), recAt)
		mExec1 := mkBin("f2-exec-1", "conn-f2", execReq, []byte("U7"), recAt.Add(10*time.Second))
		mExec2 := mkBin("f2-exec-2", "conn-f2", execReq, []byte("U7"), recAt.Add(30*time.Second))
		allMocks := []*models.Mock{mPrep, mExec1, mExec2}

		var scanCalls atomic.Int64
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			scanCalls.Add(1)
			for _, m := range allMocks {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		// Initialize the set at BaseTime (just like real replay) so RecordedSetGen
		// stays stable across test windows T1 and T2.
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		genBefore := mm.RecordedSetGen()
		// Window 1 (T1): repeat sp_execute twice -> triggers at most 1 scan of RecordedAll.
		if !mm.SetFilteredMocksWithWindow([]*models.Mock{mExec1.DeepCopy()}, recAt.Add(9*time.Second), recAt.Add(20*time.Second)) {
			t.Fatalf("SetFilteredMocksWithWindow for T1 failed")
		}
		mm.ServeExactTest("T1", []*models.Mock{mExec1.DeepCopy()})
		for i := 1; i <= 2; i++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execReq}, mm); err != nil || !ok {
				t.Fatalf("Window 1 sp_execute call %d/2 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
		afterWin1 := scanCalls.Load()
		// Window 2 (T2): reopen window with SAME RecordedSetGen, repeat sp_execute twice -> MUST NOT rescan!
		if !mm.SetFilteredMocksWithWindow([]*models.Mock{mExec2.DeepCopy()}, recAt.Add(29*time.Second), recAt.Add(40*time.Second)) {
			t.Fatalf("SetFilteredMocksWithWindow for T2 failed")
		}
		if mm.RecordedSetGen() != genBefore {
			t.Fatalf("expected RecordedSetGen unchanged across windows: before=%d after=%d", genBefore, mm.RecordedSetGen())
		}
		mm.ServeExactTest("T2", []*models.Mock{mExec2.DeepCopy()})
		for i := 1; i <= 2; i++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execReq}, mm); err != nil || !ok {
				t.Fatalf("Window 2 sp_execute call %d/2 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
		afterWin2 := scanCalls.Load()
		if afterWin2 > afterWin1 {
			t.Fatalf("prepared-select scan MUST be cached across windows on same RecordedSetGen: afterWin1=%d afterWin2=%d", afterWin1, afterWin2)
		}
	})

	t.Run("walk_b1_resp_set_never_gets_incr_reply_on_diff_line_count", func(t *testing.T) {
		recJSON := `{"user":"alice","amount":500,"ts":"2026-12-26T10:00:00.123456Z","duration_ms":120}`
		liveShortJSON := `{"user":"alice","amount":500,"ts":"2026-12-26T10:01:00.12345Z","duration_ms":9}`
		liveDiffAmtJSON := `{"user":"alice","amount":9999,"ts":"2026-12-26T10:01:00.12345Z","duration_ms":9}`

		mm1 := setupOwn([]*models.Mock{
			mkTextMock("w1-incr", mkRESP("INCR", "hits:total"), ":1\r\n", recAt),
			mkTextMock("w1-set", mkRESP("SET", "cache:alice", recJSON), "+OK\r\n", recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "cache:alice", liveShortJSON)}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "+OK\r\n" {
			t.Fatalf("SET with drifted duration_ms MUST get +OK (not INCR :1): ok=%v resp=%+v err=%v", ok, resp, err)
		}
		mm2 := setupOwn([]*models.Mock{
			mkTextMock("w2-incr", mkRESP("INCR", "hits:total"), ":1\r\n", recAt),
			mkTextMock("w2-set", mkRESP("SET", "cache:alice", recJSON), "+OK\r\n", recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("SET", "cache:alice", liveDiffAmtJSON)}, mm2); err == nil && ok {
			t.Fatalf("SET with changed amount 500->9999 MUST refuse (not get INCR :1), got resp=%+v", resp)
		}
	})

	t.Run("walk_b2_redis_extra_reads_and_cluster_subcommands", func(t *testing.T) {
		keysCmd := mkRESP("KEYS", "session:*")
		zrevCmd := mkRESP("ZREVRANGEBYSCORE", "scores", "+inf", "-inf")
		jsonGetCmd := mkRESP("JSON.GET", "doc:1", "$")
		clusterSlots := mkRESP("CLUSTER", "SLOTS")
		clusterFlush := mkRESP("CLUSTER", "FLUSHSLOTS")

		mm := setupOwn([]*models.Mock{
			mkTextMock("r-keys", keysCmd, "*0\r\n", recAt),
			mkTextMock("r-zrev", zrevCmd, "*0\r\n", recAt.Add(time.Second)),
			mkTextMock("r-jget", jsonGetCmd, "$2\r\n{}\r\n", recAt.Add(2*time.Second)),
			mkTextMock("r-cslots", clusterSlots, "*0\r\n", recAt.Add(3*time.Second)),
			mkTextMock("r-cflush", clusterFlush, "+OK\r\n", recAt.Add(4*time.Second)),
		})
		for _, tc := range []struct {
			name string
			req  []byte
		}{
			{"KEYS", keysCmd},
			{"ZREVRANGEBYSCORE", zrevCmd},
			{"JSON.GET", jsonGetCmd},
			{"CLUSTER SLOTS", clusterSlots},
		} {
			for i := 1; i <= 2; i++ {
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.req}, mm); err != nil || !ok || len(resp) == 0 {
					t.Fatalf("Redis %s call %d/2 MUST serve: ok=%v resp=%+v err=%v", tc.name, i, ok, resp, err)
				}
			}
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{clusterFlush}, mm); err != nil || !ok {
			t.Fatalf("Redis CLUSTER FLUSHSLOTS call 1/2 MUST serve: ok=%v err=%v", ok, err)
		}
		// A byte-equal bare receipt ("+OK\r\n") confirms on repeat, while a
		// spent data-bearing write ("ID=42") MUST refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{clusterFlush}, mm); err != nil || !ok {
			t.Fatalf("Redis CLUSTER FLUSHSLOTS bare +OK call 2/2 MUST confirm (10:08): ok=%v err=%v", ok, err)
		}
		mmFlushData := setupOwn([]*models.Mock{mkTextMock("r-cflush-data", clusterFlush, "$5\r\nID=42\r\n", recAt.Add(5*time.Second))})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{clusterFlush}, mmFlushData); err != nil || !ok {
			t.Fatalf("Redis CLUSTER FLUSHSLOTS data call 1/2 MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{clusterFlush}, mmFlushData); err == nil && ok {
			t.Fatalf("contrast: Redis CLUSTER FLUSHSLOTS spent data write (ID=42) call 2/2 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("walk_fixalong_resp_hset_amount_change_refused", func(t *testing.T) {
		mm := setupOwn([]*models.Mock{mkTextMock("r-hset-amt", mkRESP("HSET", "order:1", "amount", "4999"), ":1\r\n", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("HSET", "order:1", "amount", "9999")}, mm); err == nil && ok {
			t.Fatalf("Redis HSET order:1 amount 4999->9999 MUST refuse, got resp=%+v", resp)
		}
	})
}

func TestGeneric_Row155TDSMatcherAndHunt2Fixes(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for i := 0; i < len(s); i++ {
			out = append(out, s[i], 0)
		}
		return out
	}
	mkTDSAllHeaders := func(txDesc uint64) []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint64(h[10:18], txDesc)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		return h
	}
	mkTDSPacket := func(pktType, status byte, body []byte) []byte {
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		return append(pkt, body...)
	}
	appendNVarcharParam := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00) // StatusFlags
		valBytes := encodeUTF16LE(val)
		maxLen := len(valBytes)
		if maxLen == 0 {
			maxLen = 2
		}
		dst = append(dst, 0xe7, byte(maxLen), byte(maxLen>>8), 0x09, 0x04, 0xd0, 0x00, 0x34)
		dst = append(dst, byte(len(valBytes)), byte(len(valBytes)>>8))
		return append(dst, valBytes...)
	}
	appendGUIDParam := func(dst []byte, name string, guid [16]byte) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0x24, 0x10, 0x10)
		return append(dst, guid[:]...)
	}
	// MS-TDS DATETIME2 (0x2A, scale=7): 5-byte 100ns ticks since midnight + 3-byte days since 0001-01-01.
	appendDateTime2Param := func(dst []byte, name string, tm time.Time) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0x2a, 0x07, 0x08)
		u := tm.UTC()
		base := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
		days := uint32(u.Truncate(24*time.Hour).Sub(base) / (24 * time.Hour))
		sinceMidnight := u.Sub(time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC))
		ticks := uint64(sinceMidnight / 100)
		dst = append(dst,
			byte(ticks), byte(ticks>>8), byte(ticks>>16), byte(ticks>>24), byte(ticks>>32),
			byte(days), byte(days>>8), byte(days>>16),
		)
		return dst
	}
	appendInt64Param := func(dst []byte, name string, v int64) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0x26, 0x08, 0x08)
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		return append(dst, buf[:]...)
	}
	appendInt32Param := func(dst []byte, name string, v int32) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0x26, 0x04, 0x04)
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(v))
		return append(dst, buf[:]...)
	}
	mkSpExecuteSQLInsert := func(txDesc uint64, payer, isoStr string, dt time.Time, guid [16]byte, epochSec int64, amt int32) []byte {
		body := mkTDSAllHeaders(txDesc)
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		stmt := "INSERT INTO ledger (payer, created_at, req_id, note_ts, ts_sec, amount) VALUES (@p1, @p2, @p3, @p4, @p5, @p6)"
		paramDecl := fmt.Sprintf("@p1 nvarchar(%d),@p2 datetime2,@p3 uniqueidentifier,@p4 nvarchar(%d),@p5 bigint,@p6 int", len(payer), len(isoStr))
		body = appendNVarcharParam(body, "", stmt)
		body = appendNVarcharParam(body, "", paramDecl)
		body = appendNVarcharParam(body, "@p1", payer)
		body = appendDateTime2Param(body, "@p2", dt)
		body = appendGUIDParam(body, "@p3", guid)
		body = appendNVarcharParam(body, "@p4", isoStr)
		body = appendInt64Param(body, "@p5", epochSec)
		body = appendInt32Param(body, "@p6", amt)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpExecuteSQLUpdate := func(payer string, dt time.Time) []byte {
		body := mkTDSAllHeaders(1)
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		stmt := "UPDATE ledger SET updated_at = @p2 WHERE payer = @p1"
		paramDecl := fmt.Sprintf("@p1 nvarchar(%d),@p2 datetime2", len(payer))
		body = appendNVarcharParam(body, "", stmt)
		body = appendNVarcharParam(body, "", paramDecl)
		body = appendNVarcharParam(body, "@p1", payer)
		body = appendDateTime2Param(body, "@p2", dt)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkNamedProc := func(procName, payer string, dt time.Time) []byte {
		body := mkTDSAllHeaders(1)
		var nlen [2]byte
		binary.LittleEndian.PutUint16(nlen[:], uint16(len(procName)))
		body = append(body, nlen[:]...)
		body = append(body, encodeUTF16LE(procName)...)
		body = append(body, 0x00, 0x00) // OptionFlags
		body = appendNVarcharParam(body, "@payer", payer)
		body = appendDateTime2Param(body, "@at", dt)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpPrepExec := func(payer string, dt time.Time) []byte {
		body := mkTDSAllHeaders(1)
		body = append(body, 0xff, 0xff, 0x0d, 0x00, 0x00, 0x00)
		// Param 0: @handle OUT (NULL INTN)
		body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00)
		paramDecl := fmt.Sprintf("@P0 nvarchar(%d),@P1 datetime2", len(payer))
		stmt := "INSERT INTO ledger (payer, created_at) VALUES (@P0, @P1)"
		body = appendNVarcharParam(body, "", paramDecl)
		body = appendNVarcharParam(body, "", stmt)
		body = appendNVarcharParam(body, "@P0", payer)
		body = appendDateTime2Param(body, "@P1", dt)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpExecute := func(handle int32, payer string, dt time.Time) []byte {
		body := mkTDSAllHeaders(1)
		body = append(body, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x00, 0x26, 0x04, 0x04)
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		body = appendNVarcharParam(body, "@p1", payer)
		body = appendDateTime2Param(body, "@p2", dt)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSQLBatch := func(sql string) []byte {
		body := append(mkTDSAllHeaders(1), encodeUTF16LE(sql)...)
		return mkTDSPacket(0x01, 0x01, body)
	}
	mkUnknownTVPRPC := func(tag byte) []byte {
		body := mkTDSAllHeaders(1)
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		// Parameter with unknown/unsupported TDS TVP type 0xF3.
		body = append(body, 0x00, 0x00, 0xf3, 0x00, 0x00, 0x01, tag, 0x00)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkBinMock := func(name string, req []byte, resp string, session bool, at time.Time) *models.Mock {
		lt := models.LifetimePerTest
		meta := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		if session {
			lt = models.LifetimeSession
			meta = map[string]string{}
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: !session, Lifetime: lt},
		}
	}
	setupOwn := func(mocks []*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}

	t.Run("row155_tds_sp_executesql_insert_payer_change_refused_and_dyn_served", func(t *testing.T) {
		guidRec := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x48, 0x89, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
		guidLive := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x11, 0x42, 0x93, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x02}
		recEpoch := recAt.Unix()
		liveEpoch := recAt.Add(time.Minute).Unix()
		recReq := mkSpExecuteSQLInsert(1, "payer-01", "2026-12-26T10:00:00Z", recAt, guidRec, recEpoch, 500)
		liveDiffLenPayer := mkSpExecuteSQLInsert(2, "somebody-else-01", "2026-12-26T10:00:00Z", recAt, guidRec, recEpoch, 500)
		liveSameLenPayer := mkSpExecuteSQLInsert(2, "other-02", "2026-12-26T10:00:00Z", recAt, guidRec, recEpoch, 500)
		liveDiffAmt := mkSpExecuteSQLInsert(2, "payer-01", "2026-12-26T10:00:00Z", recAt, guidRec, recEpoch, 999)
		liveDynOnly := mkSpExecuteSQLInsert(3, "payer-01", "2026-12-26T10:01:00.123456Z", recAt.Add(time.Minute), guidLive, liveEpoch, 500)

		mm1 := setupOwn([]*models.Mock{mkBinMock("tds-ins-1", recReq, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffLenPayer}, mm1); err == nil && ok {
			t.Fatalf("ROW 155: sp_executesql INSERT payer-01 -> somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
		mm2 := setupOwn([]*models.Mock{mkBinMock("tds-ins-2", recReq, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSameLenPayer}, mm2); err == nil && ok {
			t.Fatalf("ROW 155: sp_executesql INSERT payer-01 -> other-02 MUST refuse, got resp=%+v", resp)
		}
		mmAmt := setupOwn([]*models.Mock{mkBinMock("tds-ins-amt", recReq, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDiffAmt}, mmAmt); err == nil && ok {
			t.Fatalf("ROW 155: sp_executesql INSERT amount 500 -> 999 MUST refuse, got resp=%+v", resp)
		}
		mm3 := setupOwn([]*models.Mock{mkBinMock("tds-ins-3", recReq, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDynOnly}, mm3); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "5001" {
			t.Fatalf("ROW 155: sp_executesql INSERT same payer + drifting epoch/datetime2/GUID/ISO MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("row155_tds_sp_execute_and_sql_batch_payer_refused_dyn_served", func(t *testing.T) {
		// jTDS sp_execute
		execRec := mkSpExecute(1, "payer-01", recAt)
		execDiffPayer := mkSpExecute(1, "somebody-else-01", recAt)
		execDyn := mkSpExecute(1, "payer-01", recAt.Add(time.Minute))
		mm1 := setupOwn([]*models.Mock{mkBinMock("tds-exec-1", execRec, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execDiffPayer}, mm1); err == nil && ok {
			t.Fatalf("ROW 155: sp_execute payer-01 -> somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
		mm2 := setupOwn([]*models.Mock{mkBinMock("tds-exec-2", execRec, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execDyn}, mm2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "5001" {
			t.Fatalf("ROW 155: sp_execute same payer + drifting datetime2 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// mssql-jdbc sp_prepexec
		peRec := mkSpPrepExec("payer-01", recAt)
		peDiff := mkSpPrepExec("somebody-else-01", recAt)
		peDyn := mkSpPrepExec("payer-01", recAt.Add(time.Minute))
		mmPE1 := setupOwn([]*models.Mock{mkBinMock("tds-pe-1", peRec, "5002", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{peDiff}, mmPE1); err == nil && ok {
			t.Fatalf("ROW 155: sp_prepexec payer-01 -> somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
		mmPE2 := setupOwn([]*models.Mock{mkBinMock("tds-pe-2", peRec, "5002", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{peDyn}, mmPE2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "5002" {
			t.Fatalf("ROW 155: sp_prepexec same payer + drifting datetime2 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// sp_executesql UPDATE
		updRec := mkSpExecuteSQLUpdate("payer-01", recAt)
		updDiff := mkSpExecuteSQLUpdate("other-02", recAt)
		updDyn := mkSpExecuteSQLUpdate("payer-01", recAt.Add(time.Minute))
		mmU1 := setupOwn([]*models.Mock{mkBinMock("tds-upd-1", updRec, "5003", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{updDiff}, mmU1); err == nil && ok {
			t.Fatalf("ROW 155: UPDATE payer-01 -> other-02 MUST refuse, got resp=%+v", resp)
		}
		mmU2 := setupOwn([]*models.Mock{mkBinMock("tds-upd-2", updRec, "5003", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{updDyn}, mmU2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "5003" {
			t.Fatalf("ROW 155: UPDATE same payer + drifting datetime2 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Named stored procedure
		spRec := mkNamedProc("dbo.RecordPayment", "payer-01", recAt)
		spDiff := mkNamedProc("dbo.RecordPayment", "other-02", recAt)
		spDyn := mkNamedProc("dbo.RecordPayment", "payer-01", recAt.Add(time.Minute))
		mmSP1 := setupOwn([]*models.Mock{mkBinMock("tds-sp-1", spRec, "5004", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{spDiff}, mmSP1); err == nil && ok {
			t.Fatalf("ROW 155: named stored proc payer-01 -> other-02 MUST refuse, got resp=%+v", resp)
		}
		mmSP2 := setupOwn([]*models.Mock{mkBinMock("tds-sp-2", spRec, "5004", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{spDyn}, mmSP2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "5004" {
			t.Fatalf("ROW 155: named stored proc same payer + drifting datetime2 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// SQL_BATCH (0x01)
		batchRec := mkSQLBatch("INSERT INTO ledger (payer, created_at) VALUES (N'payer-01', N'2026-12-26T10:00:00Z')")
		batchDiff := mkSQLBatch("INSERT INTO ledger (payer, created_at) VALUES (N'somebody-else-01', N'2026-12-26T10:00:00Z')")
		batchDyn := mkSQLBatch("INSERT INTO ledger (payer, created_at) VALUES (N'payer-01', N'2026-12-26T10:01:00Z')")
		mm3 := setupOwn([]*models.Mock{mkBinMock("tds-batch-1", batchRec, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{batchDiff}, mm3); err == nil && ok {
			t.Fatalf("ROW 155: SQL_BATCH INSERT payer-01 -> somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
		mm4 := setupOwn([]*models.Mock{mkBinMock("tds-batch-2", batchRec, "5001", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{batchDyn}, mm4); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "5001" {
			t.Fatalf("ROW 155: SQL_BATCH INSERT same payer + drifting timestamp MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Unknown TDS type (0xF3 TVP): falls back to existing binary behavior instead of false-refusing.
		tvpRec := mkUnknownTVPRPC(0x41)
		tvpLive := mkUnknownTVPRPC(0x42)
		mmTVP := setupOwn([]*models.Mock{mkBinMock("tds-tvp-1", tvpRec, "TVP_OK", false, recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tvpLive}, mmTVP); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TVP_OK" {
			t.Fatalf("ROW 155: unknown TDS type 0xF3 MUST fall back instead of false-refusing: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Every-prefix truncation & corrupted-header safety across all 0x01/0x03 TDS frames: ZERO panic, ZERO hang.
		guidSample := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x48, 0x89, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
		frames := [][]byte{
			mkSpExecuteSQLInsert(1, "payer-01", "2026-12-26T10:00:00Z", recAt, guidSample, recAt.Unix(), 500),
			execRec,
			peRec,
			updRec,
			spRec,
			batchRec,
			tvpRec,
			// Corrupted length / PLP / scale / days headers.
			{0x03, 0x01, 0xff, 0xff, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00, 0x00, 0x00, 0xe7, 0xff, 0xff, 0, 0, 0, 0, 0, 0x01, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff},
			{0x03, 0x01, 0x00, 0x20, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a, 0x00, 0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0, 0},
		}
		for fi, fr := range frames {
			mmCut := proxy.NewMockManager(nil, nil, zap.NewNop())
			mmCut.SetExactMatching(true)
			mmCut.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
			recMock := mkBinMock(fmt.Sprintf("tds-cut-%d", fi), fr, "OK", false, recAt)
			for cut := 0; cut <= len(fr); cut++ {
				prefix := append([]byte(nil), fr[:cut]...)
				mCopy := recMock.DeepCopy()
				mmCut.SetMocksWithWindow([]*models.Mock{mCopy}, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
				mmCut.ServeExactTest("T1", []*models.Mock{mCopy})
				_, _, _ = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prefix}, mmCut)
			}
			mmCut.Close()
		}
	})

	t.Run("hunt2_f2_clickhouse_native_data_block_outside_guard_b", func(t *testing.T) {
		// ClickHouse native Data packet (code 0x02 ClientData, empty temp table name,
		// BlockInfo + column names/types + path rows) has NO SQL target; mixing
		// /products and /checkout across batches outside a test MUST serve!
		mkCHDataBlock := func(paths ...string) []byte {
			var b []byte
			b = append(b, 0x02, 0x00) // ClientData + empty temp table name
			b = append(b, 0x01, 0x00, 0x02, 0xff, 0xff, 0xff, 0xff, 0x00)
			b = append(b, 0x02, byte(len(paths))) // 2 cols, N rows
			b = append(b, 0x04, 'p', 'a', 't', 'h', 0x06, 'S', 't', 'r', 'i', 'n', 'g')
			for _, p := range paths {
				b = append(b, byte(len(p)))
				b = append(b, []byte(p)...)
			}
			b = append(b, 0x06, 's', 't', 'a', 't', 'u', 's', 0x06, 'S', 't', 'r', 'i', 'n', 'g')
			for range paths {
				b = append(b, 0x02, 'o', 'k')
			}
			return b
		}
		blk1 := mkCHDataBlock("/products")
		blk2 := mkCHDataBlock("/checkout")
		blkCombined := mkCHDataBlock("/products", "/checkout")

		setupOut := func(mocks []*models.Mock) *proxy.MockManager {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
			names := make([]string, 0, len(mocks))
			for _, m := range mocks {
				names = append(names, m.Name)
			}
			mm.ServeExactPool(models.PoolKeyNone, names)
			return mm
		}

		mmOK := setupOut([]*models.Mock{
			mkBinMock("ch-blk-1", blk1, "EOS_1", true, recAt),
			mkBinMock("ch-blk-2", blk2, "EOS_2", true, recAt.Add(time.Second)),
		})
		for i := 1; i <= 3; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{blkCombined}, mmOK); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("hunt2 F2 call %d/3: combined ClickHouse Data block outside test MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
		mmErr := setupOut([]*models.Mock{
			mkBinMock("ch-blk-e1", blk1, "EOS_1", true, recAt),
			mkBinMock("ch-blk-e2", blk2, "ERROR: disk full", true, recAt.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{blkCombined}, mmErr); err == nil && ok {
			t.Fatalf("hunt2 F2 contrast: no-target Data block with error recording MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("hunt2_f4_neo4j_unwind_with_and_readonly_call_repeat", func(t *testing.T) {
		mkBoltRun := func(cypher string) []byte {
			return mkBoltRunWithBookmarkForTest(cypher, "FB:kcwQ111111")
		}
		unwindRead := mkBoltRun("UNWIND $ids AS id MATCH (n:User {id: id}) RETURN n")
		withRead := mkBoltRun("WITH $limit AS lim MATCH (n:User) RETURN n LIMIT lim")
		callRead := mkBoltRun("CALL db.index.fulltext.queryNodes('usersIdx', 'alice') YIELD node RETURN node")
		unwindWrite := mkBoltRun("UNWIND $ids AS id CREATE (n:Item {id: id})")

		mm := setupOwn([]*models.Mock{
			mkBinMock("bolt-unwind-r", unwindRead, "ROWS_U", false, recAt),
			mkBinMock("bolt-with-r", withRead, "ROWS_W", false, recAt.Add(time.Second)),
			mkBinMock("bolt-call-r", callRead, "ROWS_C", false, recAt.Add(2*time.Second)),
			mkBinMock("bolt-unwind-w", unwindWrite, "CREATED", false, recAt.Add(3*time.Second)),
		})
		for _, tc := range []struct {
			name string
			req  []byte
		}{
			{"UNWIND read", unwindRead},
			{"WITH read", withRead},
			{"CALL db.index.fulltext.queryNodes", callRead},
		} {
			for i := 1; i <= 2; i++ {
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.req}, mm); err != nil || !ok || len(resp) == 0 {
					t.Fatalf("hunt2 F4 %s call %d/2 MUST serve: ok=%v resp=%+v err=%v", tc.name, i, ok, resp, err)
				}
			}
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{unwindWrite}, mm); err != nil || !ok {
			t.Fatalf("hunt2 F4 UNWIND CREATE call 1/2 MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{unwindWrite}, mm); err == nil && ok {
			t.Fatalf("hunt2 F4 contrast: UNWIND CREATE call 2/2 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("hunt2_f5_tds_select_with_delete_string_literal_repeat", func(t *testing.T) {
		selLit := mkSQLBatch("SELECT id, actor FROM audit WHERE action = 'DELETE'")
		mm := setupOwn([]*models.Mock{mkBinMock("tds-sel-del-lit", selLit, "AUDIT_ROWS", false, recAt)})
		for i := 1; i <= 2; i++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{selLit}, mm); err != nil || !ok || len(resp) == 0 {
				t.Fatalf("hunt2 F5 TDS SELECT with 'DELETE' literal call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("hunt2_f1_concurrent_staging_and_cross_publish_scan_no_deadlock", func(t *testing.T) {
		mkMQTTQoS0 := func(topic, body string) []byte {
			rem := 2 + len(topic) + len(body)
			out := make([]byte, 0, 2+rem)
			out = append(out, 0x30, byte(rem), byte(len(topic)>>8), byte(len(topic)))
			out = append(out, []byte(topic)...)
			out = append(out, []byte(body)...)
			return out
		}
		var joined []byte
		joined = append(joined, mkMQTTQoS0("events/a", `{"id":"11111111-1111-4111-8111-111111111101"}`)...)
		joined = append(joined, mkMQTTQoS0("events/a", `{"id":"11111111-1111-4111-8111-111111111102"}`)...)
		joined = append(joined, 0xc0, 0x00)
		mJoined := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "t1-joined-mqtt",
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(joined)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte{0xd0, 0x00})}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			cp := mJoined.DeepCopy()
			visit(cp.Name, func() (*models.Mock, error) { return cp, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))

		livePub := mkMQTTQoS0("events/a", `{"id":"22222222-2222-4222-8222-222222222201"}`)
		done := make(chan struct{})
		go func() {
			defer close(done)
			stop := make(chan struct{})
			stagerDone := make(chan struct{})
			go func() {
				defer close(stagerDone)
				for i := 0; i < 40; i++ {
					select {
					case <-stop:
						return
					default:
					}
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
				}
			}()
			for i := 0; i < 40; i++ {
				_, _, _ = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePub}, mm)
			}
			close(stop)
			<-stagerDone
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("hunt2 F1 DEADLOCK: concurrent staging (swapMu) and crossPublish scan timed out")
		}
	})
}

func TestGeneric_TDSColumnMapMeasuredNumAndTableIdent(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	liveNextMonth := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:i*2+2], v)
		}
		return b
	}
	mkTDSAllHeaders := func() []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint64(h[10:18], 1)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		return h
	}
	mkTDSPacket := func(pktType, status byte, body []byte) []byte {
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		return append(pkt, body...)
	}
	appendNVarcharParam := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0xe7)
		vb := encodeUTF16LE(val)
		maxLen := uint16(len(vb))
		if maxLen == 0 {
			maxLen = 2
		}
		dst = append(dst, byte(maxLen), byte(maxLen>>8), 0x09, 0x04, 0xd0, 0x00, 0x34)
		dst = append(dst, byte(len(vb)), byte(len(vb)>>8))
		return append(dst, vb...)
	}
	appendInt32Param := func(dst []byte, name string, v int32) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0x26, 0x04, 0x04)
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(v))
		return append(dst, buf[:]...)
	}
	mkSpExecuteSQL := func(stmt, decl string, addParams func([]byte) []byte) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		body = appendNVarcharParam(body, "", stmt)
		body = appendNVarcharParam(body, "", decl)
		body = addParams(body)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpPrepExec := func(decl, stmt string, addParams func([]byte) []byte) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0d, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00) // @handle OUT
		body = appendNVarcharParam(body, "", decl)
		body = appendNVarcharParam(body, "", stmt)
		body = addParams(body)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpExecute := func(handle int32, addParams func([]byte) []byte) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x00, 0x26, 0x04, 0x04)
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		body = addParams(body)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSQLBatch := func(sql string) []byte {
		body := append(mkTDSAllHeaders(), encodeUTF16LE(sql)...)
		return mkTDSPacket(0x01, 0x01, body)
	}
	mkBinMock := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
	}
	setupOwnClock := func(mocks []*models.Mock, now time.Time) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}

	t.Run("b1_sp_executesql_duration_ms_served_and_amount_refused", func(t *testing.T) {
		stmt := "INSERT INTO request_log (method, path, status, duration_ms) VALUES (@p1, @p2, @p3, @p4)"
		decl := "@p1 nvarchar(3),@p2 nvarchar(7),@p3 int,@p4 int"
		recReq := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "GET")
			b = appendNVarcharParam(b, "@p2", "/health")
			b = appendInt32Param(b, "@p3", 200)
			return appendInt32Param(b, "@p4", 117)
		})
		liveReq := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "GET")
			b = appendNVarcharParam(b, "@p2", "/health")
			b = appendInt32Param(b, "@p3", 200)
			return appendInt32Param(b, "@p4", 142)
		})
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-dur-1", recReq, "LOG_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOG_OK" {
			t.Fatalf("B1: sp_executesql duration_ms 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: amount 500->999 MUST refuse.
		amtStmt := "INSERT INTO payments (payer, amount) VALUES (@p1, @p2)"
		amtDecl := "@p1 nvarchar(8),@p2 int"
		amtRec := mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			return appendInt32Param(b, "@p2", 500)
		})
		amtLive := mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			return appendInt32Param(b, "@p2", 999)
		})
		mmAmt := setupOwnClock([]*models.Mock{mkBinMock("tds-amt-1", amtRec, "PAY_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("B1 contrast: sp_executesql amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b1_sp_prepexec_duration_ms_served_and_amount_refused", func(t *testing.T) {
		stmt := "INSERT INTO request_log ([method], [duration_ms]) VALUES (@P0, @P1)"
		decl := "@P0 nvarchar(3),@P1 int"
		recReq := mkSpPrepExec(decl, stmt, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@P0", "GET")
			return appendInt32Param(b, "@P1", 117)
		})
		liveReq := mkSpPrepExec(decl, stmt, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@P0", "GET")
			return appendInt32Param(b, "@P1", 142)
		})
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-pe-dur", recReq, "PE_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "PE_OK" {
			t.Fatalf("B1: sp_prepexec duration_ms 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		amtStmt := "UPDATE payments SET amount = @P1 WHERE payer = @P0"
		amtDecl := "@P0 nvarchar(8),@P1 int"
		amtRec := mkSpPrepExec(amtDecl, amtStmt, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@P0", "payer-01")
			return appendInt32Param(b, "@P1", 500)
		})
		amtLive := mkSpPrepExec(amtDecl, amtStmt, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@P0", "payer-01")
			return appendInt32Param(b, "@P1", 999)
		})
		mmAmt := setupOwnClock([]*models.Mock{mkBinMock("tds-pe-amt", amtRec, "PE_AMT", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("B1 contrast: sp_prepexec UPDATE amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b1_sp_execute_orphan_plain_num_refused_and_named_duration_served", func(t *testing.T) {
		// Orphan sp_execute with NO sp_prepare recorded: unmapped positional
		// plain number MUST fail closed (refuse) rather than accepting an
		// arbitrary amount/ID change.
		recReq := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			return appendInt32Param(b, "@p2", 117)
		})
		liveReq := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			return appendInt32Param(b, "@p2", 142)
		})
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-exec-orphan", recReq, "EX_ORPHAN", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm); err == nil && ok {
			t.Fatalf("orphan sp_execute with unmapped positional plain number 117->142 MUST refuse, got resp=%+v", resp)
		}

		// Named @duration_ms 117->142 SERVED.
		durRec := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@payer", "payer-01")
			return appendInt32Param(b, "@duration_ms", 117)
		})
		durLive := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@payer", "payer-01")
			return appendInt32Param(b, "@duration_ms", 142)
		})
		mmDur := setupOwnClock([]*models.Mock{mkBinMock("tds-exec-dur", durRec, "EX_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{durLive}, mmDur); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "EX_OK" {
			t.Fatalf("sp_execute named @duration_ms 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast 1: named @amount 500->999 MUST refuse.
		amtRec := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@payer", "payer-01")
			return appendInt32Param(b, "@amount", 500)
		})
		amtLive := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@payer", "payer-01")
			return appendInt32Param(b, "@amount", 999)
		})
		mmAmt := setupOwnClock([]*models.Mock{mkBinMock("tds-exec-amt", amtRec, "EX_AMT", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("B1 contrast: sp_execute named @amount 500->999 MUST refuse, got resp=%+v", resp)
		}

		// Contrast 2: payer-01->somebody-else-01 still MUST refuse.
		diffPayer := mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "somebody-else-01")
			return appendInt32Param(b, "@p2", 117)
		})
		mmP := setupOwnClock([]*models.Mock{mkBinMock("tds-exec-p", recReq, "EX_P", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{diffPayer}, mmP); err == nil && ok {
			t.Fatalf("B1 contrast: sp_execute payer-01->somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b1_sql_batch_duration_ms_served_and_amount_refused", func(t *testing.T) {
		recBatch := mkSQLBatch("INSERT INTO request_log (method, duration_ms) VALUES (N'GET', 117)")
		liveBatch := mkSQLBatch("INSERT INTO request_log (method, duration_ms) VALUES (N'GET', 142)")
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-b-dur", recBatch, "B_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBatch}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "B_OK" {
			t.Fatalf("B1: SQL_BATCH duration_ms 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		amtRec := mkSQLBatch("INSERT INTO payments (payer, amount) VALUES (N'payer-01', 500)")
		amtLive := mkSQLBatch("INSERT INTO payments (payer, amount) VALUES (N'payer-01', 999)")
		mmAmt := setupOwnClock([]*models.Mock{mkBinMock("tds-b-amt", amtRec, "B_AMT", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("B1 contrast: SQL_BATCH amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b2_monthly_table_temp_table_savepoint_use_db_and_orders_refused", func(t *testing.T) {
		// (a) Monthly dated table: [Order_202611] -> [Order_202612] replayed next month -> SERVED.
		mRec := mkSQLBatch("INSERT INTO [Order_202611] (payer) VALUES (N'payer-01')")
		mLive := mkSQLBatch("INSERT INTO [Order_202612] (payer) VALUES (N'payer-01')")
		mmM := setupOwnClock([]*models.Mock{mkBinMock("tds-tbl-m", mRec, "M_OK", recAt)}, liveNextMonth)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mLive}, mmM); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "M_OK" {
			t.Fatalf("B2: monthly table [Order_202611]->[Order_202612] MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (b) Random temp table suffix: ItemTemp1a2b3c4d -> ItemTemp9e8f7a6b -> SERVED.
		tRec := mkSQLBatch("INSERT INTO ItemTemp1a2b3c4d (payer) VALUES (N'payer-01')")
		tLive := mkSQLBatch("INSERT INTO ItemTemp9e8f7a6b (payer) VALUES (N'payer-01')")
		mmT := setupOwnClock([]*models.Mock{mkBinMock("tds-tbl-tmp", tRec, "TMP_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tLive}, mmT); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TMP_OK" {
			t.Fatalf("B2: random temp table ItemTemp1a2b3c4d->ItemTemp9e8f7a6b MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (c) Django savepoint: SAVE TRANSACTION s101_x1 -> s202_x1 -> SERVED.
		sRec := mkSQLBatch("SAVE TRANSACTION s101_x1")
		sLive := mkSQLBatch("SAVE TRANSACTION s202_x1")
		mmS := setupOwnClock([]*models.Mock{mkBinMock("tds-sp", sRec, "SP_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{sLive}, mmS); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "SP_OK" {
			t.Fatalf("B2: SAVE TRANSACTION s101_x1->s202_x1 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (d) USE [shop_prod] -> USE [shop_ci] -> SERVED.
		uRec := mkSQLBatch("USE [shop_prod]")
		uLive := mkSQLBatch("USE [shop_ci]")
		mmU := setupOwnClock([]*models.Mock{mkBinMock("tds-use", uRec, "USE_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{uLive}, mmU); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "USE_OK" {
			t.Fatalf("B2: USE [shop_prod]->USE [shop_ci] MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (e) Contrast: Orders -> Customers MUST stay REFUSED.
		oRec := mkSQLBatch("INSERT INTO [Orders] (payer) VALUES (N'payer-01')")
		oLive := mkSQLBatch("INSERT INTO [Customers] (payer) VALUES (N'payer-01')")
		mmO := setupOwnClock([]*models.Mock{mkBinMock("tds-tbl-ord", oRec, "ORD_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{oLive}, mmO); err == nil && ok {
			t.Fatalf("B2 contrast: Orders->Customers MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b1_where_month_datepart_and_offset_top_refused", func(t *testing.T) {
		// WHERE MONTH(d) = @p1: 11 -> 12 replayed next month -> SERVED.
		mStmt := "SELECT id FROM orders WHERE MONTH(created_at) = @p1"
		mDecl := "@p1 int"
		mRec := mkSpExecuteSQL(mStmt, mDecl, func(b []byte) []byte { return appendInt32Param(b, "@p1", 11) })
		mLive := mkSpExecuteSQL(mStmt, mDecl, func(b []byte) []byte { return appendInt32Param(b, "@p1", 12) })
		mmM := setupOwnClock([]*models.Mock{mkBinMock("tds-month-1", mRec, "MON_OK", recAt)}, liveNextMonth)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mLive}, mmM); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "MON_OK" {
			t.Fatalf("B1: WHERE MONTH(created_at) = @p1 (11->12) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: OFFSET 40 -> 60 MUST stay REFUSED.
		offRec := mkSQLBatch("SELECT id FROM orders ORDER BY id OFFSET 40 ROWS FETCH NEXT 20 ROWS ONLY")
		offLive := mkSQLBatch("SELECT id FROM orders ORDER BY id OFFSET 60 ROWS FETCH NEXT 20 ROWS ONLY")
		mmOff := setupOwnClock([]*models.Mock{mkBinMock("tds-off-1", offRec, "OFF_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{offLive}, mmOff); err == nil && ok {
			t.Fatalf("B1 contrast: OFFSET 40->60 MUST refuse, got resp=%+v", resp)
		}

		// Contrast: TOP 10 -> 20 MUST stay REFUSED.
		topRec := mkSQLBatch("SELECT TOP 10 id FROM orders")
		topLive := mkSQLBatch("SELECT TOP 20 id FROM orders")
		mmTop := setupOwnClock([]*models.Mock{mkBinMock("tds-top-1", topRec, "TOP_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{topLive}, mmTop); err == nil && ok {
			t.Fatalf("B1 contrast: TOP 10->20 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b3_jtds_pooled_sp_execute_diff_handle_served_and_diff_payer_refused", func(t *testing.T) {
		recH1 := mkSpExecute(1, func(b []byte) []byte {
			return appendNVarcharParam(b, "@p1", "payer-01")
		})
		liveH2Same := mkSpExecute(2, func(b []byte) []byte {
			return appendNVarcharParam(b, "@p1", "payer-01")
		})
		liveH2DiffPayer := mkSpExecute(2, func(b []byte) []byte {
			return appendNVarcharParam(b, "@p1", "somebody-else-01")
		})
		mm1 := setupOwnClock([]*models.Mock{mkBinMock("tds-h1", recH1, "H1_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveH2Same}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "H1_OK" {
			t.Fatalf("B3: pooled sp_execute handle 1->2 with matching params MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		mm2 := setupOwnClock([]*models.Mock{mkBinMock("tds-h1-b", recH1, "H1_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveH2DiffPayer}, mm2); err == nil && ok {
			t.Fatalf("B3 contrast: pooled sp_execute handle 1->2 with differing payer MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b4_named_stored_proc_renamed_param_refused", func(t *testing.T) {
		mkProc := func(procName, paramName string, val int32) []byte {
			body := mkTDSAllHeaders()
			var nlen [2]byte
			binary.LittleEndian.PutUint16(nlen[:], uint16(len(procName)))
			body = append(body, nlen[:]...)
			body = append(body, encodeUTF16LE(procName)...)
			body = append(body, 0x00, 0x00)
			body = appendInt32Param(body, paramName, val)
			return mkTDSPacket(0x03, 0x01, body)
		}
		recP := mkProc("SearchOrders", "@CustomerId", 5)
		liveRenamed := mkProc("SearchOrders", "@SupplierId", 5)
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-sp-ren", recP, "PROC_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRenamed}, mm); err == nil && ok {
			t.Fatalf("B4: EXEC SearchOrders @CustomerId=5 -> @SupplierId=5 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("fixalong_nvarchar_max_and_decimal_precision_normalized", func(t *testing.T) {
		stmt := "INSERT INTO notes (payer, body, rate) VALUES (@p1, @p2, @p3)"
		recReq := mkSpExecuteSQL(stmt, "@p1 nvarchar(8),@p2 nvarchar(4000),@p3 decimal(5,2)", func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			b = appendNVarcharParam(b, "@p2", "hello")
			return appendInt32Param(b, "@p3", 10)
		})
		liveReq := mkSpExecuteSQL(stmt, "@p1 nvarchar(8),@p2 nvarchar(max),@p3 decimal(10,2)", func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			b = appendNVarcharParam(b, "@p2", "hello")
			return appendInt32Param(b, "@p3", 10)
		})
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-nvmax", recReq, "MAX_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "MAX_OK" {
			t.Fatalf("Fix-along: nvarchar(4000)->nvarchar(max) and decimal(5,2)->decimal(10,2) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("ef6_parenthesized_datepart_month_and_p_linq_param", func(t *testing.T) {
		stmt := "SELECT [Extent1].[Id] FROM [dbo].[Orders] AS [Extent1] WHERE (DATEPART(month, [Extent1].[CreatedAt])) = @p__linq__0"
		decl := "@p__linq__0 int"
		recReq := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@p__linq__0", 11) })
		liveReq := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@p__linq__0", 12) })
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-ef6-m", recReq, "EF6_OK", recAt)}, liveNextMonth)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "EF6_OK" {
			t.Fatalf("EF6 (DATEPART(month, ...)) = @p__linq__0 (11->12) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		amtStmt := "SELECT [Extent1].[Id] FROM [dbo].[Orders] AS [Extent1] WHERE [Extent1].[amount] = @p__linq__0"
		amtRec := mkSpExecuteSQL(amtStmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@p__linq__0", 500) })
		amtLive := mkSpExecuteSQL(amtStmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@p__linq__0", 999) })
		mmA := setupOwnClock([]*models.Mock{mkBinMock("tds-ef6-amt", amtRec, "EF6_AMT", recAt)}, liveNextMonth)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmA); err == nil && ok {
			t.Fatalf("EF6 contrast: amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("sequelize_long_output_inserted_16cols_and_digit_param", func(t *testing.T) {
		outCols := make([]string, 0, 18)
		for i := 1; i <= 18; i++ {
			outCols = append(outCols, fmt.Sprintf("INSERTED.[c%d]", i))
		}
		stmt := fmt.Sprintf("INSERT INTO [request_logs] ([c1],[c2],[c3],[c4],[c5],[amount],[durationMs]) OUTPUT %s VALUES (@0,@1,@2,@3,@4,@5,@6)", strings.Join(outCols, ", "))
		decl := "@0 nvarchar(3),@1 nvarchar(3),@2 nvarchar(3),@3 nvarchar(3),@4 nvarchar(3),@5 int,@6 int"
		mkSeq := func(amt, dur int32) []byte {
			return mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
				b = appendNVarcharParam(b, "@0", "GET")
				b = appendNVarcharParam(b, "@1", "/ok")
				b = appendNVarcharParam(b, "@2", "v1a")
				b = appendNVarcharParam(b, "@3", "web")
				b = appendNVarcharParam(b, "@4", "200")
				b = appendInt32Param(b, "@5", amt)
				return appendInt32Param(b, "@6", dur)
			})
		}
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-seq-dur", mkSeq(500, 117), "SEQ_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSeq(500, 142)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "SEQ_OK" {
			t.Fatalf("Sequelize 18-col OUTPUT INSERTED durationMs 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		mmA := setupOwnClock([]*models.Mock{mkBinMock("tds-seq-amt", mkSeq(500, 117), "SEQ_AMT", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSeq(999, 117)}, mmA); err == nil && ok {
			t.Fatalf("Sequelize contrast: amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("typeorm_datepart_hour_digit_param", func(t *testing.T) {
		stmt := "SELECT id FROM events WHERE DATEPART(hour, created_at) = @0"
		decl := "@0 int"
		recReq := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@0", 10) })
		liveReq := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@0", 11) })
		mm := setupOwnClock([]*models.Mock{mkBinMock("tds-hr-1", recReq, "HR_OK", recAt)}, recAt.Add(time.Hour))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReq}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "HR_OK" {
			t.Fatalf("TypeORM DATEPART(hour, created_at) = @0 (10->11) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		amtStmt := "SELECT id FROM events WHERE amount = @0"
		amtRec := mkSpExecuteSQL(amtStmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@0", 500) })
		amtLive := mkSpExecuteSQL(amtStmt, decl, func(b []byte) []byte { return appendInt32Param(b, "@0", 999) })
		mmA := setupOwnClock([]*models.Mock{mkBinMock("tds-hr-amt", amtRec, "HR_AMT", recAt)}, recAt.Add(time.Hour))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmA); err == nil && ok {
			t.Fatalf("TypeORM contrast: amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("leading_db_qualifier_rename_3part", func(t *testing.T) {
		// Bracketed 3-part: [shop].[dbo].[request_log] -> [shop_ci].[dbo].[request_log] -> SERVED.
		r1 := mkSQLBatch("INSERT INTO [shop].[dbo].[request_log] (payer) VALUES (N'payer-01')")
		l1 := mkSQLBatch("INSERT INTO [shop_ci].[dbo].[request_log] (payer) VALUES (N'payer-01')")
		mm1 := setupOwnClock([]*models.Mock{mkBinMock("tds-db3-1", r1, "DB3_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{l1}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "DB3_OK" {
			t.Fatalf("3-part bracketed DB rename [shop]->[shop_ci] MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// Unbracketed 3-part: shop.dbo.request_log -> shop_ci.dbo.request_log -> SERVED.
		r2 := mkSQLBatch("INSERT INTO shop.dbo.request_log (payer) VALUES (N'payer-01')")
		l2 := mkSQLBatch("INSERT INTO shop_ci.dbo.request_log (payer) VALUES (N'payer-01')")
		mm2 := setupOwnClock([]*models.Mock{mkBinMock("tds-db3-2", r2, "DB3_OK2", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{l2}, mm2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "DB3_OK2" {
			t.Fatalf("3-part unbracketed DB rename shop->shop_ci MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// Contrast: [shop].[dbo].[orders] -> [shop].[dbo].[customers] MUST refuse.
		r3 := mkSQLBatch("INSERT INTO [shop].[dbo].[orders] (payer) VALUES (N'payer-01')")
		l3 := mkSQLBatch("INSERT INTO [shop].[dbo].[customers] (payer) VALUES (N'payer-01')")
		mm3 := setupOwnClock([]*models.Mock{mkBinMock("tds-db3-3", r3, "DB3_BAD", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{l3}, mm3); err == nil && ok {
			t.Fatalf("3-part contrast orders->customers MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("rails_exec_batch_strict_write", func(t *testing.T) {
		rExec := mkSQLBatch("EXEC sp_executesql N'UPDATE accounts SET note = @0 WHERE id = 1', N'@0 nvarchar(8)', @0 = N'payer-01'")
		lExecDiff := mkSQLBatch("EXEC sp_executesql N'UPDATE accounts SET note = @0 WHERE id = 1', N'@0 nvarchar(16)', @0 = N'somebody-else-01'")
		// Even a named proc EXEC without inline INSERT/UPDATE keywords must treat payer change strictly.
		rProc := mkSQLBatch("EXEC dbo.RecordPayment @payer = N'payer-01'")
		lProcDiff := mkSQLBatch("EXEC dbo.RecordPayment @payer = N'somebody-else-01'")
		mm1 := setupOwnClock([]*models.Mock{mkBinMock("tds-exec-b1", rExec, "EXB_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lExecDiff}, mm1); err == nil && ok {
			t.Fatalf("Rails EXEC sp_executesql payer-01->somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
		mm2 := setupOwnClock([]*models.Mock{mkBinMock("tds-exec-b2", rProc, "EXB_OK2", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lProcDiff}, mm2); err == nil && ok {
			t.Fatalf("Rails EXEC dbo.RecordPayment payer-01->somebody-else-01 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("prefixed_5_6_digit_order_code_served_and_payer_01_02_refused", func(t *testing.T) {
		// ORD-482913 -> ORD-771204 (same prefix, 6-digit random code) MUST serve across all 4 TDS forms.
		stmt := "INSERT INTO orders (payer, order_code) VALUES (@p1, @p2)"
		decl := "@p1 nvarchar(8),@p2 nvarchar(10)"
		recSQL := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			return appendNVarcharParam(b, "@p2", "ORD-482913")
		})
		liveOrd := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-01")
			return appendNVarcharParam(b, "@p2", "ORD-771204")
		})
		livePayer02 := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p1", "payer-02")
			return appendNVarcharParam(b, "@p2", "ORD-482913")
		})
		mm1 := setupOwnClock([]*models.Mock{mkBinMock("tds-ord-1", recSQL, "ORD_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveOrd}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ORD_OK" {
			t.Fatalf("sp_executesql ORD-482913->ORD-771204 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		mm2 := setupOwnClock([]*models.Mock{mkBinMock("tds-ord-2", recSQL, "ORD_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePayer02}, mm2); err == nil && ok {
			t.Fatalf("sp_executesql payer-01->payer-02 (2 digits) MUST refuse, got resp=%+v", resp)
		}
		// SQL_BATCH form.
		bRec := mkSQLBatch("INSERT INTO orders (payer, order_code) VALUES (N'payer-01', N'ORD-482913')")
		bLive := mkSQLBatch("INSERT INTO orders (payer, order_code) VALUES (N'payer-01', N'ORD-771204')")
		mm3 := setupOwnClock([]*models.Mock{mkBinMock("tds-ord-3", bRec, "ORD_B_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bLive}, mm3); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ORD_B_OK" {
			t.Fatalf("SQL_BATCH ORD-482913->ORD-771204 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("unnamed_rpc_params_mapped_from_params_decl", func(t *testing.T) {
		// mssql-jdbc / pyodbc send empty wire param names for bound params while
		// naming them in the @params declaration string.
		amtStmt := "INSERT INTO payments (payer, amount, duration_ms) VALUES (@P0, @P1, @P2)"
		amtDecl := "@P0 nvarchar(8), @P1 int, @P2 int"
		mkUnnamed := func(amt, dur int32) []byte {
			return mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
				b = appendNVarcharParam(b, "", "payer-01")
				b = appendInt32Param(b, "", amt)
				return appendInt32Param(b, "", dur)
			})
		}
		// duration_ms 117->142 SERVED.
		mm1 := setupOwnClock([]*models.Mock{mkBinMock("tds-unm-1", mkUnnamed(500, 117), "UNM_OK", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkUnnamed(500, 142)}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "UNM_OK" {
			t.Fatalf("unnamed RPC param duration_ms 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// amount 500->999 MUST refuse (mapped to real column "amount" via @params decl, NOT unnamed-number fallback!).
		mm2 := setupOwnClock([]*models.Mock{mkBinMock("tds-unm-2", mkUnnamed(500, 117), "UNM_BAD", recAt)}, recAt.Add(time.Minute))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkUnnamed(999, 117)}, mm2); err == nil && ok {
			t.Fatalf("unnamed RPC param amount 500->999 MUST refuse via @params decl mapping, got resp=%+v", resp)
		}
	})
}

func TestGeneric_TDSDecoderPrefixTruncationAndMalformedFrames(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:i*2+2], v)
		}
		return b
	}
	mkTDSAllHeaders := func() []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		return h
	}
	mkTDSPacket := func(pktType, status byte, body []byte) []byte {
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		pkt[6] = 1
		return append(pkt, body...)
	}
	appendNVarchar := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0xe7)
		vb := encodeUTF16LE(val)
		dst = append(dst, byte(len(vb)), byte(len(vb)>>8), 0x09, 0x04, 0xd0, 0x00, 0x34)
		dst = append(dst, byte(len(vb)), byte(len(vb)>>8))
		return append(dst, vb...)
	}

	batchFrame := mkTDSPacket(0x01, 0x01, append(mkTDSAllHeaders(), encodeUTF16LE("INSERT INTO ledger (payer) VALUES (N'payer-01')")...))
	rpcBody := append(mkTDSAllHeaders(), 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	rpcBody = appendNVarchar(rpcBody, "", "INSERT INTO ledger (payer) VALUES (@p1)")
	rpcBody = appendNVarchar(rpcBody, "", "@p1 nvarchar(8)")
	rpcBody = appendNVarchar(rpcBody, "@p1", "payer-01")
	rpcFrame := mkTDSPacket(0x03, 0x01, rpcBody)

	// Malformed frames: oversized packet length, corrupted PLP chunk length,
	// invalid datetime2 ticks/days, corrupted ALL_HEADERS, and unknown 0xF3 TVP.
	frames := [][]byte{
		batchFrame,
		rpcFrame,
		{0x03, 0x01, 0xff, 0xff, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00, 0x00, 0x00, 0xe7, 0xff, 0xff, 0, 0, 0, 0, 0, 0x01, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff},
		{0x03, 0x01, 0x00, 0x20, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a, 0x00, 0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0, 0},
		{0x01, 0x01, 0x00, 0x16, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0xff, 0xff, 0x12, 0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00},
		mkTDSPacket(0x03, 0x01, append(mkTDSAllHeaders(), 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00, 0x00, 0x00, 0xf3, 0x00, 0x00, 0x01, 0x41, 0x00)),
	}
	opts := dynamicval.Options{RecordedAt: recAt, Now: recAt.Add(time.Minute)}
	for fi, fr := range frames {
		for n := 0; n <= len(fr); n++ {
			prefix := append([]byte(nil), fr[:n]...)
			_, _, _ = generic.JudgeGenericPairForTest(ctx, fr, prefix, opts)
			_, _, _ = generic.JudgeGenericPairForTest(ctx, prefix, fr, opts)
		}
		if fi == len(frames)-1 {
			// Unknown TVP (0xF3) frame differing in 1 byte MUST fall back (not refuse).
			otherTVP := append([]byte(nil), fr...)
			otherTVP[len(otherTVP)-2] = 0x42
			if kind, _, _ := generic.JudgeGenericPairForTest(ctx, fr, otherTVP, opts); kind == "different" {
				t.Fatalf("unknown TDS TVP 0xF3 frame MUST fall back instead of refusing, got %s", kind)
			}
		}
	}
}

func TestGeneric_MockReplayUnmappedWholePoolExactRefusesMutation(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkRec := func(name, req, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: false, Lifetime: models.LifetimeSession},
		}
	}

	t.Run("unmapped_whole_pool_exact_mock_replay_refuses_write_mutation", func(t *testing.T) {
		recLine := "SET item:1 hello world book\r\n"
		mutLine := "SET item:1 hello world booK\r\n"
		mBook := mkRec("mr-book", recLine, "BOOK_OK")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{mBook}, models.BaseTime, recAt.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetMockReplaySession(true)
		mm.SetScopedSuite(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })

		// Mutated 1-byte "book" -> "booK" MUST refuse (never fall into outsideRuleASecondLook).
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(mutLine)}, mm); err == nil && ok {
			t.Fatalf("mock replay unmapped whole-pool MUST refuse 1-byte mutation book->booK, got resp=%+v", resp)
		}
		// Exact request MUST still serve.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(recLine)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "BOOK_OK" {
			t.Fatalf("mock replay exact request MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})
}

func TestGeneric_OutsideSecondLookMatchesReleasedOracleProperty200(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkStrMock := func(name, req, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: false, Lifetime: models.LifetimeSession},
		}
	}
	mkBinMock := func(name string, req []byte, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: false, Lifetime: models.LifetimeSession},
		}
	}
	mkMQTTBin := func(topic, body string) []byte {
		var vh []byte
		vh = append(vh, byte(len(topic)>>8), byte(len(topic)))
		vh = append(vh, topic...)
		vh = append(vh, body...)
		pkt := []byte{0x30}
		rem := len(vh)
		for {
			b := byte(rem % 128)
			rem /= 128
			if rem > 0 {
				b |= 0x80
			}
			pkt = append(pkt, b)
			if rem == 0 {
				break
			}
		}
		return append(pkt, vh...)
	}
	mkCHQueryBin := func(qid, sql string) []byte {
		var b []byte
		b = append(b, 0x01)
		b = append(b, byte(len(qid)))
		b = append(b, qid...)
		b = append(b, 0x01, 0x00, 0x00, 0x09, '1', '2', '7', '.', '0', '.', '0', '.', '1', 0x00, 0x00, 0x00, 0x00)
		b = append(b, byte(len(sql)))
		b = append(b, sql...)
		return b
	}
	mkTDSBatchBin := func(sql string) []byte {
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[0:4], 22)
		binary.LittleEndian.PutUint32(h[4:8], 18)
		binary.LittleEndian.PutUint16(h[8:10], 0x0002)
		binary.LittleEndian.PutUint32(h[18:22], 1)
		u := utf16.Encode([]rune(sql))
		uBytes := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(uBytes[i*2:i*2+2], v)
		}
		body := append(h, uBytes...)
		pktLen := 8 + len(body)
		pkt := make([]byte, 8, pktLen)
		pkt[0], pkt[1], pkt[6] = 0x01, 0x01, 1
		binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
		return append(pkt, body...)
	}

	type propCase struct {
		label            string
		rec              *models.Mock
		live             []byte
		expectSafeAnswer bool // true when released answers and no guard (login/WHO/known/diff-target) blocks it
	}

	var cases []propCase

	// Group 1 (40 mutations): SQL Server text batch recorded as models.String (ROW 171 c1/c2).
	// Released v3.13.23 misses non-exact models.String recordings -> ours MUST MISS!
	recSQLStr := mkStrMock("mssql-text-c1", "SELECT balance FROM accounts WHERE cust = N'C10' AND region = N'us-east'", "BAL_C10")
	for i := 1; i <= 40; i++ {
		cases = append(cases, propCase{
			label: fmt.Sprintf("mssql_str_cust_mut_%d", i),
			rec:   recSQLStr,
			live:  []byte(fmt.Sprintf("SELECT balance FROM accounts WHERE cust = N'C%d' AND region = N'us-east'", 10+i)),
		})
	}

	// Group 2 (40 mutations): Memcached text recorded as models.String.
	// Released v3.13.23 misses non-exact models.String -> ours MUST MISS!
	recMCStr := mkStrMock("mc-text", "get myapp:session:customer::8f3a91bc\r\n", "VALUE myapp:session:customer::8f3a91bc 0 2\r\nok\r\nEND\r\n")
	for i := 1; i <= 40; i++ {
		cases = append(cases, propCase{
			label: fmt.Sprintf("memcached_str_mut_%d", i),
			rec:   recMCStr,
			live:  []byte(fmt.Sprintf("get myapp:session:customer::%08x\r\n", 0x90000000+i)),
		})
	}

	// Group 3 (40 mutations): OSS Redis RESP JSON.GET recorded as models.String.
	// Released v3.13.23 misses non-exact models.String -> ours MUST MISS!
	recRedisStr := mkStrMock("redis-str", "*3\r\n$8\r\nJSON.GET\r\n$12\r\ncustomer:U11\r\n$1\r\n$\r\n", "$12\r\n{\"id\":\"U11\"}\r\n")
	for i := 1; i <= 40; i++ {
		k := fmt.Sprintf("customer:U%02d", 20+i)
		cases = append(cases, propCase{
			label: fmt.Sprintf("redis_str_mut_%d", i),
			rec:   recRedisStr,
			live:  []byte(fmt.Sprintf("*3\r\n$8\r\nJSON.GET\r\n$%d\r\n%s\r\n$1\r\n$\r\n", len(k), k)),
		})
	}

	// Group 4 (40 mutations): Binary MQTT publishes (models.Base64) on SAME topic with
	// varying telemetry payload (no WHO/known/diff-target) -> released answers, ours MUST ANSWER!
	recMQTT := mkBinMock("mqtt-bin", mkMQTTBin("metrics/worker/heartbeat", `{"host":"node-prod-01","status":"healthy","seq":"aa000001","note":"worker-telemetry-heartbeat-ok"}`), "PUBACK")
	for i := 1; i <= 40; i++ {
		livePkt := mkMQTTBin("metrics/worker/heartbeat", fmt.Sprintf(`{"host":"node-prod-01","status":"healthy","seq":"bb%06d","note":"worker-telemetry-heartbeat-ok"}`, i))
		cases = append(cases, propCase{
			label:            fmt.Sprintf("mqtt_bin_same_topic_%d", i),
			rec:              recMQTT,
			live:             livePkt,
			expectSafeAnswer: true,
		})
	}

	// Group 5 (30 mutations): Binary ClickHouse startup query with differing query_id -> released answers, ours MUST ANSWER!
	recCH := mkBinMock("ch-bin", mkCHQueryBin("qid-0000-aaaa", "SELECT value FROM startup_settings WHERE env = 'prod' AND feature = 'flags'"), "CH_OK")
	for i := 1; i <= 30; i++ {
		cases = append(cases, propCase{
			label:            fmt.Sprintf("ch_bin_qid_%d", i),
			rec:              recCH,
			live:             mkCHQueryBin(fmt.Sprintf("qid-%04d-bbbb", i), "SELECT value FROM startup_settings WHERE env = 'prod' AND feature = 'flags'"),
			expectSafeAnswer: true,
		})
	}

	// Group 6 (30 mutations): Binary TDS SQL_BATCH with different table/cust -> released may score high,
	// different table MUST refuse; same table + single-value env rename SERVES!
	recTDS := mkBinMock("tds-bin", mkTDSBatchBin("SELECT value FROM app_config WHERE env = N'prod' AND region = N'us-east-1'"), "TDS_OK")
	for i := 1; i <= 15; i++ {
		cases = append(cases, propCase{
			label: fmt.Sprintf("tds_bin_diff_table_%d", i),
			rec:   recTDS,
			live:  mkTDSBatchBin(fmt.Sprintf("SELECT value FROM other_tbl_%d WHERE env = N'prod' AND region = N'us-east-1'", i)),
		})
	}
	for i := 1; i <= 15; i++ {
		cases = append(cases, propCase{
			label: fmt.Sprintf("tds_bin_extra_garbage_%d", i),
			rec:   recTDS,
			live:  []byte(fmt.Sprintf("UNRELATED_SHORT_%d", i)),
		})
	}

	if len(cases) < 200 {
		t.Fatalf("expected >= 200 property cases, got %d", len(cases))
	}

	releasedMissCount := 0
	releasedHitSafeCount := 0
	for _, tc := range cases {
		mCopy := tc.rec.DeepCopy()
		unfiltered := []*models.Mock{mCopy}
		releasedOK := generic.ReleasedOutsideMatchForTest(nil, unfiltered, [][]byte{tc.live})

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mCopy}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mCopy.Name})

		gotOK, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.live}, mm)
		mm.Close()

		if !releasedOK {
			releasedMissCount++
			if err == nil && gotOK {
				t.Fatalf("property violation (%s): released oracle MISSED, so ours MUST MISS, got resp=%+v", tc.label, resp)
			}
			continue
		}
		if tc.expectSafeAnswer {
			releasedHitSafeCount++
			if err != nil || !gotOK || len(resp) == 0 {
				t.Fatalf("property violation (%s): released oracle ANSWERED with no guard trigger, so ours MUST ANSWER: ok=%v resp=%+v err=%v", tc.label, gotOK, resp, err)
			}
		}
	}
	if releasedMissCount < 120 || releasedHitSafeCount < 60 {
		t.Fatalf("insufficient oracle split: releasedMiss=%d releasedHitSafe=%d", releasedMissCount, releasedHitSafeCount)
	}

	// Disk-backed RangeRecordedSet arm: run the same property invariant when
	// the staged pool is empty at app start and the candidate lives only on
	// disk via RangeRecordedSet.
	for i, tc := range cases {
		if i%4 != 0 {
			continue
		}
		mCopy := tc.rec.DeepCopy()
		releasedOK := generic.ReleasedOutsideMatchForTest(nil, []*models.Mock{mCopy}, [][]byte{tc.live})

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			diskMocks:   []*models.Mock{mCopy},
		}
		gotOK, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.live}, wrapped)
		mm.Close()
		if !releasedOK {
			if err == nil && gotOK {
				t.Fatalf("disk-fallback property violation (%s): released oracle MISSED, so disk fallback MUST MISS, got resp=%+v", tc.label, resp)
			}
			continue
		}
		if tc.expectSafeAnswer {
			if err != nil || !gotOK || len(resp) == 0 {
				t.Fatalf("disk-fallback property violation (%s): released oracle ANSWERED safely, so disk fallback MUST ANSWER: ok=%v resp=%+v err=%v", tc.label, gotOK, resp, err)
			}
		}
	}
}

type flippingInBackgroundDB struct {
	*proxy.MockManager
	startTrue bool
	calls     atomic.Int32
}

func (f *flippingInBackgroundDB) InBackground(_ string) bool {
	n := f.calls.Add(1)
	if n == 1 {
		return f.startTrue
	}
	return !f.startTrue
}

func TestGeneric_StagedSnapshotInBackgroundFlipNoPanic(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkSessionMock := func(name, req, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: false, Lifetime: models.LifetimeSession},
		}
	}

	for _, startTrue := range []bool{false, true} {
		dir := "false_to_true_nil_bgUnfSingle"
		if startTrue {
			dir = "true_to_false_nil_ownUnfSingle"
		}
		t.Run(dir, func(t *testing.T) {
			mOwn := mkSessionMock("flip-own", "OTHER\r\n", "OTHER_OK\r\n")
			mOwn.TestModeInfo.IsFiltered = true
			mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
			m := mkSessionMock("flip-m1", "PING\r\n", "PONG\r\n")
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{m.Name}, nil)
			mm.ServeExactTest("T1", []*models.Mock{mOwn})

			wrapped := &flippingInBackgroundDB{MockManager: mm, startTrue: startTrue}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("PING\r\n")}, wrapped)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "PONG\r\n" {
				t.Fatalf("%s: expected PONG without panic, got ok=%v resp=%+v err=%v", dir, ok, resp, err)
			}
			if wrapped.calls.Load() == 0 {
				t.Fatalf("%s: expected InBackground to be consulted during staged snapshot build", dir)
			}
		})
	}
}

type streamingDiskRecordedSetDB struct {
	*proxy.MockManager
	diskMocks   []*models.Mock
	rangeErr    error
	loadErrName string
	loadErr     error
	rangeHits   atomic.Int32
}

func (s *streamingDiskRecordedSetDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.rangeHits.Add(1)
	if s.rangeErr != nil {
		return false, s.rangeErr
	}
	if kind != models.GENERIC {
		return true, nil
	}
	for _, m := range s.diskMocks {
		mc := m.DeepCopy()
		name := mc.Name
		if s.loadErr != nil && name == s.loadErrName {
			if !visit(name, func() (*models.Mock, error) { return nil, s.loadErr }) {
				return false, nil
			}
			continue
		}
		if !visit(name, func() (*models.Mock, error) { return mc, nil }) {
			return false, nil
		}
	}
	return true, nil
}

func TestGeneric_OutsideSecondLookStreamingRangeRecordedSetFallback(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkAMQPStartOK := func(connName string) []byte {
		var tbl []byte
		addStr := func(k, v string) {
			tbl = append(tbl, byte(len(k)))
			tbl = append(tbl, k...)
			tbl = append(tbl, 'S')
			var lb [4]byte
			binary.BigEndian.PutUint32(lb[:], uint32(len(v)))
			tbl = append(tbl, lb[:]...)
			tbl = append(tbl, v...)
		}
		addStr("product", "RabbitMQ-Spring-AMQP-Client-Library-Standard-Distribution")
		addStr("version", "5.21.0.RELEASE-spring-amqp-client-protocol")
		addStr("platform", "Java-JVM-Standard-Runtime-Environment-OpenJDK-21")
		addStr("information", "Licensed under the Apache License Version 2.0 spring-amqp")
		addStr("connection_name", connName)
		var pay []byte
		pay = append(pay, 0x00, 0x0a, 0x00, 0x0b)
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(tbl)))
		pay = append(pay, lb[:]...)
		pay = append(pay, tbl...)
		mech := "PLAIN"
		pay = append(pay, byte(len(mech)))
		pay = append(pay, mech...)
		sasl := "\x00guest\x00guest"
		binary.BigEndian.PutUint32(lb[:], uint32(len(sasl)))
		pay = append(pay, lb[:]...)
		pay = append(pay, sasl...)
		loc := "en_US"
		pay = append(pay, byte(len(loc)))
		pay = append(pay, loc...)
		frame := []byte{0x01, 0x00, 0x00}
		binary.BigEndian.PutUint32(lb[:], uint32(len(pay)))
		frame = append(frame, lb[:]...)
		frame = append(frame, pay...)
		return append(frame, 0xce)
	}
	mkBin := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}

	for _, proven := range []string{"", "1"} {
		suffix := "proven_unset"
		if proven == "1" {
			suffix = "proven_1"
		}
		t.Run("app_start_miss_streams_disk_test1_start_ok_and_serves_"+suffix, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			// Staged pool has ONLY the initial protocol header exchange; start-ok
			// was recorded inside test 1 and exists only via RangeRecordedSet.
			bootFirst := mkBin("boot-amqp-hdr", []byte("AMQP\x00\x00\x09\x01"), "START_FRAME", recAt)
			diskStartOK := mkBin("test1-amqp-startok", mkAMQPStartOK("rabbitConnectionFactory#1111aaaa:0"), "TUNE_FRAME", recAt.Add(5*time.Second))
			diskStartOK.TestModeInfo.IsFiltered = true
			diskStartOK.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
			mm.SetMocksWithWindow(nil, []*models.Mock{bootFirst}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{bootFirst.Name})

			wrapped := &streamingDiskRecordedSetDB{
				MockManager: mm,
				diskMocks:   []*models.Mock{bootFirst, diskStartOK},
			}
			liveStartOK := mkAMQPStartOK("rabbitConnectionFactory#9999ffff:1")
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStartOK}, wrapped)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TUNE_FRAME" {
				t.Fatalf("(%s) streaming RangeRecordedSet miss-fallback MUST serve test-1 start-ok at app start: ok=%v resp=%+v err=%v", suffix, ok, resp, err)
			}
			if wrapped.rangeHits.Load() == 0 {
				t.Fatalf("(%s) expected RangeRecordedSet to be called on staged miss", suffix)
			}
		})

		t.Run("empty_staged_pool_at_app_start_streams_disk_and_serves_"+suffix, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			diskStartOK := mkBin("disk-only-startok", mkAMQPStartOK("rabbitConnectionFactory#1111aaaa:0"), "TUNE_EMPTY_STAGED", recAt.Add(5*time.Second))
			diskStartOK.TestModeInfo.IsFiltered = false
			diskStartOK.TestModeInfo.Lifetime = models.LifetimeSession

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, nil)

			wrapped := &streamingDiskRecordedSetDB{
				MockManager: mm,
				diskMocks:   []*models.Mock{diskStartOK},
			}
			liveStartOK := mkAMQPStartOK("rabbitConnectionFactory#9999ffff:1")
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStartOK}, wrapped)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "TUNE_EMPTY_STAGED" {
				t.Fatalf("(%s) empty staged pool at app start MUST stream RangeRecordedSet and serve: ok=%v resp=%+v err=%v", suffix, ok, resp, err)
			}
			if wrapped.rangeHits.Load() == 0 {
				t.Fatalf("(%s) expected RangeRecordedSet to be called when staged pool is empty", suffix)
			}
		})
	}

	t.Run("range_recorded_set_error_logs_warn_and_misses_cleanly", func(t *testing.T) {
		bootFirst := mkBin("boot-amqp-hdr-err", []byte("AMQP\x00\x00\x09\x01"), "START_FRAME", recAt)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{bootFirst}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{bootFirst.Name})

		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			rangeErr:    fmt.Errorf("simulated disk read error"),
		}
		core, logs := observer.New(zapcore.WarnLevel)
		liveStartOK := mkAMQPStartOK("rabbitConnectionFactory#9999ffff:1")
		ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveStartOK}, wrapped)
		if err != nil || ok {
			t.Fatalf("expected clean miss on RangeRecordedSet error, got ok=%v err=%v", ok, err)
		}
		if logs.FilterLevelExact(zapcore.WarnLevel).Len() == 0 {
			t.Fatalf("expected Warn log when RangeRecordedSet returns an error")
		}
	})

	t.Run("staged_released_hit_refused_by_rule_a_does_not_fall_back_to_disk", func(t *testing.T) {
		// Staged unfiltered recording has high binary similarity (> 0.4) to
		// live (releasedHit == true), but targets a different table so Rule A
		// refuses it. Must NOT bypass the refusal by calling RangeRecordedSet.
		stagedA := mkBin("staged-table-a", []byte("SELECT id, status, payload_json, created_at FROM orders_primary WHERE tenant = 'alpha' AND region = 'us-east-1' LIMIT 10\r\n"), "ORD_OK", recAt)
		diskB := mkBin("disk-table-b", []byte("SELECT id, status, payload_json, created_at FROM billing_primary WHERE tenant = 'alpha' AND region = 'us-east-1' LIMIT 10\r\n"), "BILL_OK", recAt.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{stagedA}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{stagedA.Name})

		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			diskMocks:   []*models.Mock{stagedA, diskB},
		}
		// Non-exact live query (LIMIT 20 vs diskB LIMIT 10): exact disk lookup
		// misses cleanly and staged releasedHit refusal MUST NOT fall back to
		// similarity streaming on disk.
		liveB := []byte("SELECT id, status, payload_json, created_at FROM billing_primary WHERE tenant = 'alpha' AND region = 'us-east-1' LIMIT 20\r\n")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, wrapped)
		if err == nil && ok {
			t.Fatalf("staged releasedHit refused by Rule A MUST NOT fall back to disk similarity, got resp=%+v", resp)
		}
		if wrapped.rangeHits.Load() > 1 {
			t.Fatalf("expected at most 1 exact-disk probe (and 0 similarity fallback scans) when staged releasedHit was refused, got %d hits", wrapped.rangeHits.Load())
		}
	})

	t.Run("filtered_disk_mock_below_0_9_threshold_is_not_served", func(t *testing.T) {
		// Construct a binary IsFiltered disk mock with ~0.55 similarity to live
		// (> 0.4 unfiltered threshold, but well below 0.9 filtered threshold).
		recPayload := []byte(strings.Repeat("SHARED_HEADER_PREFIX_BLOCK_", 4) + strings.Repeat("RECORDED_TAIL_AAAA_", 4))
		livePayload := []byte(strings.Repeat("SHARED_HEADER_PREFIX_BLOCK_", 4) + strings.Repeat("LIVE_DIFF_TAIL_ZZZZ_", 4))
		diskFilt := mkBin("disk-filt-mid-sim", recPayload, "SHOULD_NOT_SERVE", recAt.Add(5*time.Second))
		diskFilt.TestModeInfo.IsFiltered = true
		diskFilt.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			diskMocks:   []*models.Mock{diskFilt},
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePayload}, wrapped); err == nil && ok {
			t.Fatalf("IsFiltered disk mock below 0.9 threshold MUST NOT be served, got resp=%+v", resp)
		}
	})

	t.Run("per_mock_load_error_logs_warn_and_continues", func(t *testing.T) {
		badMock := mkBin("corrupt-disk-mock", []byte("CORRUPT"), "BAD", recAt)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			diskMocks:   []*models.Mock{badMock},
			loadErrName: badMock.Name,
			loadErr:     fmt.Errorf("corrupt yaml payload"),
		}
		core, logs := observer.New(zapcore.WarnLevel)
		liveStartOK := mkAMQPStartOK("rabbitConnectionFactory#9999ffff:1")
		ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveStartOK}, wrapped)
		if err != nil || ok {
			t.Fatalf("expected clean miss on per-mock load error, got ok=%v err=%v", ok, err)
		}
		if logs.FilterLevelExact(zapcore.WarnLevel).Len() == 0 {
			t.Fatalf("expected Warn log when per-mock load() returns lerr != nil")
		}
	})

	t.Run("gap_after_first_test_does_not_fall_back_to_disk", func(t *testing.T) {
		diskStartOK := mkBin("disk-after-t1-startok", mkAMQPStartOK("rabbitConnectionFactory#1111aaaa:0"), "TUNE_AFTER_T1", recAt.Add(5*time.Second))
		diskStartOK.TestModeInfo.IsFiltered = false
		diskStartOK.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		// Open T1 and return to pool (post-T1 gap): BeforeFirstTest() is now false.
		mm.ServeExactTest("T1", nil)
		mm.ServeExactPool(models.PoolKeyNone, nil)

		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			diskMocks:   []*models.Mock{diskStartOK},
		}
		liveStartOK := mkAMQPStartOK("rabbitConnectionFactory#9999ffff:1")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStartOK}, wrapped); err == nil && ok {
			t.Fatalf("gap after first test MUST NOT stream disk fallback, got resp=%+v", resp)
		}
		if wrapped.rangeHits.Load() != 0 {
			t.Fatalf("expected RangeRecordedSet NOT to be called in gap after test 1, got %d hits", wrapped.rangeHits.Load())
		}
	})

	t.Run("repeated_missing_background_call_cached_per_recorded_set_gen", func(t *testing.T) {
		diskStartOK := mkBin("disk-other-startok", mkAMQPStartOK("rabbitConnectionFactory#1111aaaa:0"), "TUNE_OK", recAt.Add(5*time.Second))
		setAll := func(mm *proxy.MockManager, ms []*models.Mock) {
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range ms {
					mc := m.DeepCopy()
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		setAll(mm, []*models.Mock{diskStartOK})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		wrapped := &streamingDiskRecordedSetDB{
			MockManager: mm,
			diskMocks:   []*models.Mock{diskStartOK},
		}
		missingCall := []byte("COMPLETELY_UNMATCHED_MISSING_BACKGROUND_CALL_FRAME_XYZ_12345\r\n")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{missingCall}, wrapped); err == nil && ok {
			t.Fatalf("call 0: expected miss for unmatched background call")
		}
		hitsAfterFirst := wrapped.rangeHits.Load()
		if hitsAfterFirst == 0 {
			t.Fatalf("expected initial miss to consult disk at least once")
		}
		for i := 1; i < 4; i++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{missingCall}, wrapped); err == nil && ok {
				t.Fatalf("call %d: expected miss for unmatched background call", i)
			}
		}
		if hits := wrapped.rangeHits.Load(); hits != hitsAfterFirst {
			t.Fatalf("expected repeated misses in same RecordedSetGen to hit miss cache with 0 extra scans, got %d -> %d", hitsAfterFirst, hits)
		}
		// Advancing RecordedSetGen (new set staging) clears the miss cache.
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{missingCall}, wrapped); err == nil && ok {
			t.Fatalf("post-gen-bump: expected miss")
		}
		if hits := wrapped.rangeHits.Load(); hits <= hitsAfterFirst {
			t.Fatalf("expected RangeRecordedSet to rescan after RecordedSetGen change, got %d (was %d)", hits, hitsAfterFirst)
		}
	})
}

func TestGeneric_TDSSQLTextUnnamedNumAndPooledHandleSwap(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		out := make([]byte, len(u)*2)
		for i, c := range u {
			binary.LittleEndian.PutUint16(out[i*2:], c)
		}
		return out
	}
	mkTDSPacket := func(pktType, status byte, payload []byte) []byte {
		total := 8 + len(payload)
		pkt := make([]byte, total)
		pkt[0] = pktType
		pkt[1] = status
		binary.BigEndian.PutUint16(pkt[2:4], uint16(total))
		pkt[6] = 1
		copy(pkt[8:], payload)
		return pkt
	}
	mkTDSAllHeaders := func() []byte {
		var hdr [22]byte
		binary.LittleEndian.PutUint32(hdr[0:4], 22)
		binary.LittleEndian.PutUint32(hdr[4:8], 18)
		binary.LittleEndian.PutUint16(hdr[8:10], 2)
		binary.LittleEndian.PutUint32(hdr[18:22], 1)
		return hdr[:]
	}
	appendNVarcharParam := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0xe7)
		vb := encodeUTF16LE(val)
		var lb [2]byte
		binary.LittleEndian.PutUint16(lb[:], uint16(len(vb)))
		dst = append(dst, lb[:]...)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
		dst = append(dst, lb[:]...)
		return append(dst, vb...)
	}
	appendInt32Param := func(dst []byte, name string, v int32) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeUTF16LE(name)...)
		dst = append(dst, 0x00, 0x26, 0x04, 0x04)
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(v))
		return append(dst, buf[:]...)
	}
	mkSpExecuteSQL := func(stmt, decl string, addParams func([]byte) []byte) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		body = appendNVarcharParam(body, "", stmt)
		body = appendNVarcharParam(body, "", decl)
		body = addParams(body)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpPrepare := func(decl, stmt string) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0b, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x01, 0x26, 0x04, 0x00) // @handle OUT
		body = appendNVarcharParam(body, "", decl)
		body = appendNVarcharParam(body, "", stmt)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSpPrepareResp := func(handle int32) []byte {
		body := []byte{
			0xac,       // RETURNVALUE
			0x00, 0x00, // ParamOrdinal = 0
			0x00,       // ParamNameLen = 0
			0x01,       // Status = OUTPUT
			0x00, 0x00, // UserType (TDS 7.1)
			0x00, 0x00, // Flags
			0x26, 0x04, 0x04, // INTN(4)
		}
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		return mkTDSPacket(0x04, 0x01, body)
	}
	mkSpExecute := func(handle int32, addParams func([]byte) []byte) []byte {
		body := mkTDSAllHeaders()
		body = append(body, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00)
		body = append(body, 0x00, 0x00, 0x26, 0x04, 0x04)
		var hbuf [4]byte
		binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
		body = append(body, hbuf[:]...)
		body = addParams(body)
		return mkTDSPacket(0x03, 0x01, body)
	}
	mkSQLBatch := func(sql string) []byte {
		body := append(mkTDSAllHeaders(), encodeUTF16LE(sql)...)
		return mkTDSPacket(0x01, 0x01, body)
	}
	mkBinMock := func(name string, req, resp []byte, connID string, at time.Time) *models.Mock {
		md := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		if connID != "" {
			md["connID"] = connID
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         md,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
	}
	setupOwn := func(mocks []*models.Mock, all []*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		if len(all) > 0 {
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					mc := m.DeepCopy()
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
		}
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}

	t.Run("rails_exec_sp_executesql_unnamed_number_served", func(t *testing.T) {
		rec := mkSQLBatch("EXEC sp_executesql N'INSERT INTO [request_logs] ([path], [duration_ms]) VALUES (@0, @1)', N'@0 nvarchar(7), @1 int', @0 = N'/health', @1 = 117")
		live := mkSQLBatch("EXEC sp_executesql N'INSERT INTO [request_logs] ([path], [duration_ms]) VALUES (@0, @1)', N'@0 nvarchar(7), @1 int', @0 = N'/health', @1 = 142")
		m := mkBinMock("rails-exec-1", rec, []byte("RAILS_OK"), "", recAt)
		mm := setupOwn([]*models.Mock{m}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Rails EXEC sp_executesql @1 = 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("ef_core_merge_using_values_duration_served_and_amount_refused", func(t *testing.T) {
		stmt := "MERGE [RequestLogs] USING (VALUES (@p0, @p1, 0)) AS i ([Path], [DurationMs], _Position) ON 1=0 WHEN NOT MATCHED THEN INSERT ([Path], [DurationMs]) VALUES (i.[Path], i.[DurationMs]);"
		decl := "@p0 nvarchar(7),@p1 int"
		rec := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p0", "/health")
			return appendInt32Param(b, "@p1", 117)
		})
		live := mkSpExecuteSQL(stmt, decl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p0", "/health")
			return appendInt32Param(b, "@p1", 142)
		})
		m := mkBinMock("ef-merge-1", rec, []byte("EF_OK"), "", recAt)
		mm := setupOwn([]*models.Mock{m}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("EF Core MERGE USING (VALUES (@p0, @p1, 0)) DurationMs 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: MERGE [Payments] with [Amount] 500->999 MUST refuse!
		amtStmt := "MERGE [Payments] USING (VALUES (@p0, @p1, 0)) AS i ([Payer], [Amount], _Position) ON 1=0 WHEN NOT MATCHED THEN INSERT ([Payer], [Amount]) VALUES (i.[Payer], i.[Amount]);"
		amtDecl := "@p0 nvarchar(8),@p1 int"
		amtRec := mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p0", "payer-01")
			return appendInt32Param(b, "@p1", 500)
		})
		amtLive := mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
			b = appendNVarcharParam(b, "@p0", "payer-01")
			return appendInt32Param(b, "@p1", 999)
		})
		mAmt := mkBinMock("ef-merge-amt", amtRec, []byte("EF_AMT"), "", recAt)
		mmAmt := setupOwn([]*models.Mock{mAmt}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("EF Core MERGE USING (VALUES (@p0, @p1, 0)) Amount 500->999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("exec_named_param_duration_ms_served_and_amount_refused", func(t *testing.T) {
		// pymssql SQL batch: EXEC dbo.LogRequest @path=N'/orders', @duration_ms=117 -> 142
		recDur := mkSQLBatch("EXEC dbo.LogRequest @path=N'/orders', @duration_ms=117")
		liveDur := mkSQLBatch("EXEC dbo.LogRequest @path=N'/orders', @duration_ms=142")
		mmDur := setupOwn([]*models.Mock{mkBinMock("exec-dur", recDur, []byte("OK"), "", recAt)}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDur}, mmDur); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("EXEC @duration_ms=117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: EXEC dbo.RecordPayment @payer=N'payer-01', @amount=500 -> 999 MUST refuse!
		recAmt := mkSQLBatch("EXEC dbo.RecordPayment @payer=N'payer-01', @amount=500")
		liveAmt := mkSQLBatch("EXEC dbo.RecordPayment @payer=N'payer-01', @amount=999")
		mmAmt := setupOwn([]*models.Mock{mkBinMock("exec-amt", recAmt, []byte("OK"), "", recAt)}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveAmt}, mmAmt); err == nil && ok {
			t.Fatalf("EXEC @amount=500->999 MUST refuse, got resp=%+v", resp)
		}

		// EF Core sp_executesql: EXEC dbo.LogRequest @duration_ms=@p1 (117->142) SERVED; @amount=@p1 (500->999) REFUSED!
		efDurRec := mkSpExecuteSQL("EXEC dbo.LogRequest @duration_ms=@p1", "@p1 int", func(b []byte) []byte { return appendInt32Param(b, "@p1", 117) })
		efDurLive := mkSpExecuteSQL("EXEC dbo.LogRequest @duration_ms=@p1", "@p1 int", func(b []byte) []byte { return appendInt32Param(b, "@p1", 142) })
		mmEfDur := setupOwn([]*models.Mock{mkBinMock("ef-exec-dur", efDurRec, []byte("OK"), "", recAt)}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{efDurLive}, mmEfDur); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("EXEC @duration_ms=@p1 (117->142) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		efAmtRec := mkSpExecuteSQL("EXEC dbo.RecordPayment @amount=@p1", "@p1 int", func(b []byte) []byte { return appendInt32Param(b, "@p1", 500) })
		efAmtLive := mkSpExecuteSQL("EXEC dbo.RecordPayment @amount=@p1", "@p1 int", func(b []byte) []byte { return appendInt32Param(b, "@p1", 999) })
		mmEfAmt := setupOwn([]*models.Mock{mkBinMock("ef-exec-amt", efAmtRec, []byte("OK"), "", recAt)}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{efAmtLive}, mmEfAmt); err == nil && ok {
			t.Fatalf("EXEC @amount=@p1 (500->999) MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("update_col_plus_param_total_ms_served_and_amount_refused", func(t *testing.T) {
		durStmt := "UPDATE job_stats SET total_ms = total_ms + @p1 WHERE job_id = @p2"
		durDecl := "@p1 int,@p2 nvarchar(8)"
		durRec := mkSpExecuteSQL(durStmt, durDecl, func(b []byte) []byte {
			b = appendInt32Param(b, "@p1", 37)
			return appendNVarcharParam(b, "@p2", "cleanup1")
		})
		durLive := mkSpExecuteSQL(durStmt, durDecl, func(b []byte) []byte {
			b = appendInt32Param(b, "@p1", 52)
			return appendNVarcharParam(b, "@p2", "cleanup1")
		})
		mDur := mkBinMock("upd-total-ms", durRec, []byte("DUR_OK"), "", recAt)
		mmDur := setupOwn([]*models.Mock{mDur}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{durLive}, mmDur); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("UPDATE SET total_ms = total_ms + @p1 (37->52) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		amtStmt := "UPDATE payments SET amount = amount + @p1 WHERE payer = @p2"
		amtDecl := "@p1 int,@p2 nvarchar(8)"
		amtRec := mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
			b = appendInt32Param(b, "@p1", 500)
			return appendNVarcharParam(b, "@p2", "payer-01")
		})
		amtLive := mkSpExecuteSQL(amtStmt, amtDecl, func(b []byte) []byte {
			b = appendInt32Param(b, "@p1", 999)
			return appendNVarcharParam(b, "@p2", "payer-01")
		})
		mAmt := mkBinMock("upd-amount", amtRec, []byte("AMT_OK"), "", recAt)
		mmAmt := setupOwn([]*models.Mock{mAmt}, nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("UPDATE SET amount = amount + @p1 (500->999) MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("jtds_two_conn_pooled_handle_swap_serves_and_wrong_stmt_refuses", func(t *testing.T) {
		stmtA := "INSERT INTO request_log (path, duration_ms) VALUES (@P0, @P1)"
		declA := "@P0 nvarchar(7),@P1 int"
		stmtB := "INSERT INTO payments (payer, amount) VALUES (@P0, @P1)"
		declB := "@P0 nvarchar(8),@P1 int"

		// Conn 1 prepared A (handle 1) and B (handle 2).
		prepC1A := mkBinMock("prep-c1-a", mkSpPrepare(declA, stmtA), mkSpPrepareResp(1), "conn-1", recAt)
		prepC1B := mkBinMock("prep-c1-b", mkSpPrepare(declB, stmtB), mkSpPrepareResp(2), "conn-1", recAt.Add(time.Millisecond))
		// Conn 2 prepared B (handle 1) and A (handle 2).
		prepC2B := mkBinMock("prep-c2-b", mkSpPrepare(declB, stmtB), mkSpPrepareResp(1), "conn-2", recAt.Add(2*time.Millisecond))
		prepC2A := mkBinMock("prep-c2-a", mkSpPrepare(declA, stmtA), mkSpPrepareResp(2), "conn-2", recAt.Add(3*time.Millisecond))

		// Recorded execution of A on Conn 1 with handle 1.
		recExecA := mkBinMock("exec-c1-a", mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "", "/health")
			return appendInt32Param(b, "", 117)
		}), []byte("EXEC_A_OK"), "conn-1", recAt.Add(4*time.Millisecond))

		// Live execution of A on Conn 2 with handle 2 (equal values) -> MUST serve with notice!
		liveExecAConn2 := mkSpExecute(2, func(b []byte) []byte {
			b = appendNVarcharParam(b, "", "/health")
			return appendInt32Param(b, "", 117)
		})
		mmSwap := setupOwn([]*models.Mock{recExecA}, []*models.Mock{prepC1A, prepC1B, prepC2B, prepC2A, recExecA})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExecAConn2}, mmSwap); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("pooled 2-conn jTDS handle swap (conn-1 h1 == conn-2 h2 == stmtA) MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: ONLY Conn 1 prepared A (h1) and B (h2) (no conn maps h2 to A).
		// Live sends handle 2 -> MUST stay refused!
		recExecAOnlyC1 := mkBinMock("exec-c1-only", mkSpExecute(1, func(b []byte) []byte {
			b = appendNVarcharParam(b, "", "/health")
			return appendInt32Param(b, "", 117)
		}), []byte("EXEC_A_ONLY"), "conn-1", recAt.Add(4*time.Millisecond))
		mmNoSwap := setupOwn([]*models.Mock{recExecAOnlyC1}, []*models.Mock{prepC1A, prepC1B, recExecAOnlyC1})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExecAConn2}, mmNoSwap); err == nil && ok {
			t.Fatalf("different statement on handle 2 (no conn maps h2->A) MUST refuse, got resp=%+v", resp)
		}
	})
}

func TestGeneric_RailsExecSpExecuteSQLReadsAndBoundColumns(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	encodeUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		out := make([]byte, len(u)*2)
		for i, c := range u {
			binary.LittleEndian.PutUint16(out[i*2:], c)
		}
		return out
	}
	mkTDSBatch := func(sql string) []byte {
		var hdr [22]byte
		binary.LittleEndian.PutUint32(hdr[0:4], 22)
		binary.LittleEndian.PutUint32(hdr[4:8], 18)
		binary.LittleEndian.PutUint16(hdr[8:10], 2)
		binary.LittleEndian.PutUint32(hdr[18:22], 1)
		body := append(hdr[:], encodeUTF16LE(sql)...)
		total := 8 + len(body)
		pkt := make([]byte, total)
		pkt[0] = 0x01
		pkt[1] = 0x01
		binary.BigEndian.PutUint16(pkt[2:4], uint16(total))
		pkt[6] = 1
		copy(pkt[8:], body)
		return pkt
	}
	mkBinMock := func(name string, req []byte, resp string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
	}
	setupOwn := func(mocks []*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}

	t.Run("b1_rails_exec_sp_executesql_select_repeated_3x_served", func(t *testing.T) {
		sel := mkTDSBatch("EXEC sp_executesql N'SELECT [customers].* FROM [customers] WHERE [customers].[id] = @0', N'@0 int', @0 = 5")
		mm := setupOwn([]*models.Mock{mkBinMock("rails-sel-1", sel, "CUST_5", recAt)})
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{sel}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CUST_5" {
				t.Fatalf("Rails EXEC sp_executesql SELECT call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}

		// Also schema-qualified EXECUTE [dbo].[sp_executesql] with @stmt = N'...' and escaped quotes.
		selQual := mkTDSBatch("EXECUTE [dbo].[sp_executesql] @stmt = N'SELECT [customers].* FROM [customers] WHERE [customers].[name] = ''O''''Brien'' AND [customers].[id] = @0', @params = N'@0 int', @0 = 5")
		mmQ := setupOwn([]*models.Mock{mkBinMock("rails-sel-q", selQual, "CUST_OB", recAt)})
		for i := 1; i <= 2; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{selQual}, mmQ)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CUST_OB" {
				t.Fatalf("qualified EXECUTE [dbo].[sp_executesql] @stmt SELECT call %d/2 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}
	})

	t.Run("b1_rails_exec_sp_executesql_insert_and_compound_write_2nd_refused", func(t *testing.T) {
		ins := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [payments] ([payer], [amount]) VALUES (@0, @1)', N'@0 nvarchar(8), @1 int', @0 = N'payer-01', @1 = 500")
		mm := setupOwn([]*models.Mock{mkBinMock("rails-ins-1", ins, "INS_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ins}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("1st Rails INSERT MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ins}, mm); err == nil && ok {
			t.Fatalf("2nd Rails INSERT MUST refuse, got resp=%+v", resp)
		}

		// Compound batch: SELECT followed by trailing INSERT MUST stay a write.
		comp := mkTDSBatch("EXEC sp_executesql N'SELECT [customers].* FROM [customers] WHERE [customers].[id] = @0', N'@0 int', @0 = 5; INSERT INTO [audit] ([msg]) VALUES (N'hit')")
		mmC := setupOwn([]*models.Mock{mkBinMock("rails-comp-1", comp, "COMP_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{comp}, mmC); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("1st compound batch MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{comp}, mmC); err == nil && ok {
			t.Fatalf("2nd compound SELECT+INSERT batch MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b2_rails_exec_sp_executesql_amount_customer_fetch_refused_duration_served", func(t *testing.T) {
		// 1. Amount 500 -> 999 MUST refuse.
		amtRec := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [payments] ([payer], [amount]) VALUES (@0, @1)', N'@0 nvarchar(8), @1 int', @0 = N'payer-01', @1 = 500")
		amtLive := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [payments] ([payer], [amount]) VALUES (@0, @1)', N'@0 nvarchar(8), @1 int', @0 = N'payer-01', @1 = 999")
		mmAmt := setupOwn([]*models.Mock{mkBinMock("rails-amt-1", amtRec, "PAY_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amtLive}, mmAmt); err == nil && ok {
			t.Fatalf("Rails EXEC sp_executesql INSERT amount 500->999 MUST refuse, got resp=%+v", resp)
		}

		// 2. WHERE [customer_id] = @0 (5 -> 7) MUST refuse.
		custRec := mkTDSBatch("EXEC sp_executesql N'SELECT [orders].* FROM [orders] WHERE [orders].[customer_id] = @0', N'@0 int', @0 = 5")
		custLive := mkTDSBatch("EXEC sp_executesql N'SELECT [orders].* FROM [orders] WHERE [orders].[customer_id] = @0', N'@0 int', @0 = 7")
		mmCust := setupOwn([]*models.Mock{mkBinMock("rails-cust-1", custRec, "ORD_5", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{custLive}, mmCust); err == nil && ok {
			t.Fatalf("Rails EXEC sp_executesql WHERE [customer_id] 5->7 MUST refuse, got resp=%+v", resp)
		}

		// 3. OFFSET @0 ROWS FETCH NEXT @1 ROWS ONLY (20 -> 50 and 0 -> 10) MUST refuse.
		pageRec := mkTDSBatch("EXEC sp_executesql N'SELECT [orders].* FROM [orders] ORDER BY [orders].[id] ASC OFFSET @0 ROWS FETCH NEXT @1 ROWS ONLY', N'@0 int, @1 int', @0 = 0, @1 = 20")
		pageLiveFetch := mkTDSBatch("EXEC sp_executesql N'SELECT [orders].* FROM [orders] ORDER BY [orders].[id] ASC OFFSET @0 ROWS FETCH NEXT @1 ROWS ONLY', N'@0 int, @1 int', @0 = 0, @1 = 50")
		pageLiveOffset := mkTDSBatch("EXEC sp_executesql N'SELECT [orders].* FROM [orders] ORDER BY [orders].[id] ASC OFFSET @0 ROWS FETCH NEXT @1 ROWS ONLY', N'@0 int, @1 int', @0 = 10, @1 = 20")
		mmPage1 := setupOwn([]*models.Mock{mkBinMock("rails-page-1", pageRec, "PAGE_20", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pageLiveFetch}, mmPage1); err == nil && ok {
			t.Fatalf("Rails EXEC sp_executesql FETCH NEXT 20->50 MUST refuse, got resp=%+v", resp)
		}
		mmPage2 := setupOwn([]*models.Mock{mkBinMock("rails-page-2", pageRec, "PAGE_20", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pageLiveOffset}, mmPage2); err == nil && ok {
			t.Fatalf("Rails EXEC sp_executesql OFFSET 0->10 MUST refuse, got resp=%+v", resp)
		}

		// 4. Measured duration_ms 117 -> 142 MUST still serve!
		durRec := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [request_logs] ([path], [duration_ms]) VALUES (@0, @1)', N'@0 nvarchar(7), @1 int', @0 = N'/health', @1 = 117")
		durLive := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [request_logs] ([path], [duration_ms]) VALUES (@0, @1)', N'@0 nvarchar(7), @1 int', @0 = N'/health', @1 = 142")
		mmDur := setupOwn([]*models.Mock{mkBinMock("rails-dur-1", durRec, "LOG_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{durLive}, mmDur); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LOG_OK" {
			t.Fatalf("Rails EXEC sp_executesql duration_ms 117->142 MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// 5. Negative Rails numbers: amount -500 -> -999 MUST refuse, and negative duration -12 -> -15 before [status] MUST still serve!
		negAmtRec := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [payments] ([payer], [amount]) VALUES (@0, @1)', N'@0 nvarchar(8), @1 int', @0 = N'payer-01', @1 = -500")
		negAmtLive := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [payments] ([payer], [amount]) VALUES (@0, @1)', N'@0 nvarchar(8), @1 int', @0 = N'payer-01', @1 = -999")
		mmNegAmt := setupOwn([]*models.Mock{mkBinMock("rails-neg-amt", negAmtRec, "PAY_NEG", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{negAmtLive}, mmNegAmt); err == nil && ok {
			t.Fatalf("Rails EXEC sp_executesql negative amount -500->-999 MUST refuse, got resp=%+v", resp)
		}
		negDurRec := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [request_logs] ([duration_ms], [status]) VALUES (@0, @1)', N'@0 int, @1 nvarchar(4)', @0 = -12, @1 = N'done'")
		negDurLive := mkTDSBatch("EXEC sp_executesql N'INSERT INTO [request_logs] ([duration_ms], [status]) VALUES (@0, @1)', N'@0 int, @1 nvarchar(4)', @0 = -15, @1 = N'done'")
		mmNegDur := setupOwn([]*models.Mock{mkBinMock("rails-neg-dur", negDurRec, "NEG_DUR_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{negDurLive}, mmNegDur); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "NEG_DUR_OK" {
			t.Fatalf("Rails EXEC sp_executesql negative duration_ms -12->-15 before [status] MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("b1_rails_exec_sp_executesql_multipacket_over_4kb_select_3x_served_writes_refused", func(t *testing.T) {
		mkTDSMultiPacketBatch := func(sqlText string, maxPktBytes int) []byte {
			allHdr := make([]byte, 22)
			binary.LittleEndian.PutUint32(allHdr[0:4], 22)
			binary.LittleEndian.PutUint32(allHdr[4:8], 18)
			binary.LittleEndian.PutUint16(allHdr[8:10], 2)
			binary.LittleEndian.PutUint32(allHdr[18:22], 1)
			payload := make([]byte, 0, len(allHdr)+len(sqlText)*2)
			payload = append(payload, allHdr...)
			for i := 0; i < len(sqlText); i++ {
				payload = append(payload, sqlText[i], 0x00)
			}
			chunkCap := maxPktBytes - 8
			var raw []byte
			pktID := byte(1)
			for off := 0; off < len(payload); off += chunkCap {
				end := off + chunkCap
				status := byte(0x00)
				if end >= len(payload) {
					end = len(payload)
					status = 0x01 // EOM
				}
				chunk := payload[off:end]
				hdr := make([]byte, 8)
				hdr[0] = 0x01
				hdr[1] = status
				binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(chunk)))
				hdr[6] = pktID
				pktID++
				raw = append(raw, hdr...)
				raw = append(raw, chunk...)
			}
			return raw
		}

		// Build a realistic 70-column Rails eager_load SELECT (>4,096 bytes in UTF-16LE -> 2 TDS packets).
		var cols []string
		for i := 0; i < 70; i++ {
			cols = append(cols, fmt.Sprintf("[orders].[col_%02d] AS t0_r%d", i, i))
		}
		longSelSQL := "EXEC sp_executesql N'SELECT " + strings.Join(cols, ", ") + " FROM [orders] WHERE [orders].[customer_id] = @0', N'@0 int', @0 = 5"
		longSel := mkTDSMultiPacketBatch(longSelSQL, 4096)
		if len(longSel) <= 4096 {
			t.Fatalf("test setup bug: expected multi-packet >4096B, got %d", len(longSel))
		}
		mmSel := setupOwn([]*models.Mock{mkBinMock("rails-long-sel", longSel, "LONG_SEL_OK", recAt)})
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{longSel}, mmSel)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "LONG_SEL_OK" {
				t.Fatalf("multi-packet Rails EXEC sp_executesql SELECT call %d/3 MUST serve: ok=%v resp=%+v err=%v", i, ok, resp, err)
			}
		}

		// Multi-packet Rails INSERT sent 2x -> 2nd MUST refuse.
		longInsSQL := "EXEC sp_executesql N'INSERT INTO [orders] (" + strings.Join(cols[:55], ", ") + ") SELECT " + strings.Join(cols[:55], ", ") + " FROM [staging] WHERE [id] = @0', N'@0 int', @0 = 5"
		longIns := mkTDSMultiPacketBatch(longInsSQL, 4096)
		if len(longIns) <= 4096 {
			t.Fatalf("test setup bug: expected multi-packet INSERT >4096B, got %d", len(longIns))
		}
		mmIns := setupOwn([]*models.Mock{mkBinMock("rails-long-ins", longIns, "LONG_INS_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{longIns}, mmIns); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("1st multi-packet Rails INSERT MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{longIns}, mmIns); err == nil && ok {
			t.Fatalf("2nd multi-packet Rails INSERT MUST refuse, got resp=%+v", resp)
		}

		// Multi-packet compound batch (SELECT in packet 1, trailing INSERT in packet 2) -> 2nd MUST refuse!
		longCompSQL := longSelSQL + "; INSERT INTO [audit] ([msg]) VALUES (N'hit')"
		longComp := mkTDSMultiPacketBatch(longCompSQL, 4096)
		mmComp := setupOwn([]*models.Mock{mkBinMock("rails-long-comp", longComp, "LONG_COMP_OK", recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{longComp}, mmComp); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("1st multi-packet compound batch MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{longComp}, mmComp); err == nil && ok {
			t.Fatalf("2nd multi-packet compound SELECT+INSERT MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("outside_startup_date_poll_advances_1_2_3_and_repeats_last", func(t *testing.T) {
		mkPoll := func(name, resp string, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "GET ready:2026-12-26\r\n"}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		m1 := mkPoll("poll-1", "NOT_READY_1\r\n", recAt)
		m2 := mkPoll("poll-2", "NOT_READY_2\r\n", recAt.Add(time.Second))
		m3 := mkPoll("poll-3", "READY_3\r\n", recAt.Add(2*time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(24 * time.Hour), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name, m3.Name})

		livePoll := []byte("GET ready:2026-12-27\r\n")
		want := []string{"NOT_READY_1\r\n", "NOT_READY_2\r\n", "READY_3\r\n", "READY_3\r\n"}
		for i, w := range want {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePoll}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("startup date poll %d: got ok=%v resp=%+v err=%v, want %q", i+1, ok, resp, err, w)
			}
		}
	})
}
