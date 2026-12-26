package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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

		recCH := mkClickHouseHello("clickhouse-go-darwin", "analytics", "default", "rec-pass")
		liveCH := mkClickHouseHello("clickhouse-go-linux", "analytics_ci", "jenkins", "ci-pass")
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
		mWrite := mkSessionText("outside-clicks-ins",
			"INSERT INTO clicks_2026_12_26 (event_id, page) VALUES ('ev-1', '/home')",
			"INS_OK", false, recAt)
		mRead := mkSessionText("outside-clicks-sel",
			"SELECT count() FROM clicks_2026_12_26 WHERE page = '/home'",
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
		m := mkSessionText("outside-audit-1", rec, "AUDIT_OK", false, recAt)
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
		test1Start := recAt.Add(10 * time.Minute)
		test1End := recAt.Add(11 * time.Minute)
		recX := `INSERT INTO background_scheduled_jobs (service_name, region_name, worker_pool, status_code, payload_note) VALUES ('orders-syncer', 'us-east-1', 'pool-primary', 'PENDING', 'scheduled job payload v1')`
		mX := mkSessionText("test1-job-x", recX, "JOB_X_OK", true, test1Start.Add(time.Second))
		mX.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: test1Start, End: test1End}})
		mm.SetMocksWithWindow([]*models.Mock{mX}, nil, models.BaseTime, test1End.Add(time.Minute))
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
		// Exact call consumes m; second identical write inside test MUST still refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(rec)}, mm); err != nil || !ok {
			t.Fatalf("inside open test exact write must serve once: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(rec)}, mm); err == nil && ok {
			t.Fatalf("inside open test extra repeat write MUST still refuse, got resp=%+v", resp)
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
			"SELECT val FROM settings WHERE env = 'prod'")
		chStaging := mkClickHouseQuery("qid-oo-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT val FROM settings WHERE env = 'staging'")
		chCI := mkClickHouseQuery("qid-oo-3", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT val FROM settings WHERE env = 'ci'")
		chQA := mkClickHouseQuery("qid-oo-4", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			"SELECT val FROM settings WHERE env = 'qa'")
		chOtherKnown := mkClickHouseQuery("qid-oo-5", "default", "127.0.0.1:52003", "jenkins", "ci-node", "clickhouse-go",
			"SELECT val FROM settings WHERE env = 'other_env'")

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
			"SELECT value FROM settings WHERE env = 'dev' AND name = 'timeout'")
		chDevRegion := mkClickHouseQuery("qid-2k-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT value FROM settings WHERE env = 'dev' AND name = 'region'")
		chStagTimeout := mkClickHouseQuery("qid-2k-3", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT value FROM settings WHERE env = 'staging' AND name = 'timeout'")
		chCITimeout := mkClickHouseQuery("qid-2k-4", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT value FROM settings WHERE env = 'ci' AND name = 'timeout'")
		chCIRegion := mkClickHouseQuery("qid-2k-5", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			"SELECT value FROM settings WHERE env = 'ci' AND name = 'region'")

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
		mJSON1 := mkSessionText("json-read-1", `{"op":"read","table":"config","requestId":"V1StGXR8_Z5jdHi6B-myT","scope":"global"}`, "CFG_1", false, recAt)
		mJSON2 := mkSessionText("json-read-2", `{"op":"read","table":"config","requestId":"K8MnPqR4_W2xcVb9N-qzA","scope":"global"}`, "CFG_2", false, recAt.Add(time.Second))
		mmJSON := setupOutside(t, nil, []*models.Mock{mJSON1, mJSON2}, []*models.Mock{mJSON1, mJSON2})
		liveJSON := `{"op":"read","table":"config","requestId":"X9KpM2nQ7_L3vcRw8-abZ","scope":"global"}`
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveJSON)}, mmJSON); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CFG_1" {
			t.Fatalf("JSON read with changing nanoid requestId must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// (h) Worker reading WHERE owner='<pod>' AND queue='emails' + 'reports'
		//     with a new pod name -> SERVED (only one recorded owner value at place 0).
		mPod1 := mkSessionText("worker-pod-emails", "SELECT id FROM jobs WHERE owner = 'worker-pod-7d8f9a' AND queue = 'emails'", "EMAIL_JOBS", false, recAt)
		mPod2 := mkSessionText("worker-pod-reports", "SELECT id FROM jobs WHERE owner = 'worker-pod-7d8f9a' AND queue = 'reports'", "REPORT_JOBS", false, recAt.Add(time.Second))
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
		mMonth := mkSessionText("outside-events-month",
			"SELECT count() FROM events_2026_12 WHERE kind = 'click'", "CNT_DEC", false, decAt)
		mmMonth := setupOutside(t, nil, []*models.Mock{mMonth}, []*models.Mock{mMonth})
		mmMonth.SetAppClock(func(time.Time) (time.Time, bool) { return janNow, true })
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT count() FROM events_2027_01 WHERE kind = 'click'")}, mmMonth); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "CNT_DEC" {
			t.Fatalf("monthly table events_2026_12 -> events_2027_01 must serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		hourLiveNow := time.Date(2026, 12, 26, 14, 15, 0, 0, time.UTC)
		mHour := mkSessionText("outside-logs-hour",
			"SELECT count() FROM logs_2026_12_26_10 WHERE level = 'error'", "CNT_HR", false, decAt)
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
			"SELECT val FROM alpha WHERE env = 'prod'")
		chBetaRec := mkClickHouseQuery("qid-n-2", "default", "127.0.0.1:41001", "john", "laptop", "clickhouse-go",
			"SELECT val FROM beta WHERE env = 'prod'")
		chAlphaLive := mkClickHouseQuery("qid-n-3", "default", "127.0.0.1:52001", "jenkins", "ci-node", "clickhouse-go",
			"SELECT val FROM alpha WHERE env = 'ci'")
		chBetaLive := mkClickHouseQuery("qid-n-4", "default", "127.0.0.1:52002", "jenkins", "ci-node", "clickhouse-go",
			"SELECT val FROM beta WHERE env = 'ci'")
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
	recPod := mkAMQPQueueDeclareFrameForTest("cache-invalidation.app-deploy-7d9f8c6b54-xkwlp")
	mmPod := setup(mkAMQPMock("k8s-pod-q", recPod, "QDECL_POD_OK"))
	edgePods := []string{
		"cache-invalidation.app-deploy-7d9f8c6b54-bcdfg",
		"cache-invalidation.app-deploy-9b2c4d7f81-bcdfg",
		"cache-invalidation.app-deploy-bcdfghjklm-mnpqr",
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
		live := mkAMQPQueueDeclareFrameForTest("cache-invalidation.app-deploy-" + string(rsBuf[:rsLen]) + "-" + string(pBuf[:]))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmPod); err != nil || !ok {
			podRefused++
		}
	}
	if podRefused != 0 {
		t.Fatalf("expected 0 refusals across 20,000 K8s pod queues, got %d", podRefused)
	}

	// 3. Plain distinct queue names remain REFUSED.
	recPlain := mkAMQPQueueDeclareFrameForTest("orders-events-queue")
	mmPlain := setup(mkAMQPMock("plain-orders-q", recPlain, "QDECL_ORDERS"))
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAMQPQueueDeclareFrameForTest("billing-events-queue")}, mmPlain); err == nil && ok {
		t.Fatalf("distinct plain queues orders-events-queue vs billing-events-queue MUST refuse, got resp=%+v", resp)
	}
}

func mkTDSLogin7PacketForTest(pid uint32, host, user, pass, app, server, db string) []byte {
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
	addField(60, encUTF16LE("go-mssqldb"), false)
	addField(68, encUTF16LE(db), false)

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

	boltT1 := mkBoltRunWithBookmarkForTest("MATCH (p:Plan) RETURN p.id", "FB:kcwQ111111")
	boltT2Live := mkBoltRunWithBookmarkForTest("MATCH (p:Plan) RETURN p.id", "FB:kcwQ999999")

	mCH := mkBin("t1-ch-plans", chT1, "CH_PLANS_ROWS", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt)
	mTDS := mkBin("t1-tds-login7", tdsT1, "TDS_LOGIN_OK", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(time.Second))
	mBolt := mkBin("t1-bolt-plans", boltT1, "BOLT_PLANS_ROWS", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(2*time.Second))
	mT2Own := mkBin("t2-own-ping", []byte("PING\r\n"), "PONG\r\n", models.LifetimePerTest, models.MetadataLifetimePerTest, recAt.Add(10*time.Second))

	allCold := []*models.Mock{mCH, mTDS, mBolt, mT2Own}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SetColdCacheOwners(map[string]string{
		mCH.Name:    "T1",
		mTDS.Name:   "T1",
		mBolt.Name:  "T1",
		mT2Own.Name: "T2",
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
		mProd := mkSessionText("stomp-sub-prod", mkSTOMPSub("/queue/settings.prod.read", "sub-1", "rcpt-r1"), "RECEIPT\nreceipt-id:rcpt-r1\n\n\x00", recAt)
		mStage := mkSessionText("stomp-sub-stage", mkSTOMPSub("/queue/settings.stage.read", "sub-1", "rcpt-r2"), "RECEIPT\nreceipt-id:rcpt-r2\n\n\x00", recAt.Add(time.Second))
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
		mSelEU := mkSessionText("stomp-sel-eu", mkSTOMPSubSel("region='eu'", "r1"), "RECEIPT\nreceipt-id:r1\n\n\x00", recAt)
		mSelAP := mkSessionText("stomp-sel-ap", mkSTOMPSubSel("region='ap'", "r2"), "RECEIPT\nreceipt-id:r2\n\n\x00", recAt.Add(time.Second))
		mmSelTwo := setupOutside(t, []*models.Mock{mSelEU, mSelAP})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSubSel("region='us'", "r3")}, mmSelTwo); err == nil && ok {
			t.Fatalf("STOMP SUBSCRIBE twovals selector region='us' MUST refuse, got resp=%+v", resp)
		}
		mmSelOne := setupOutside(t, []*models.Mock{mSelEU})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSTOMPSubSel("region='us'", "r4")}, mmSelOne); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("STOMP SUBSCRIBE onlyone selector region='us' MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		// Walk B2: WHO key inside STOMP SUBSCRIBE selector MUST refuse even with only 1 recorded value.
		mSelTenant := mkSessionText("stomp-sel-ten", mkSTOMPSubSel("tenant = 'acme_corp'", "r1"), "RECEIPT\nreceipt-id:r1\n\n\x00", recAt)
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
