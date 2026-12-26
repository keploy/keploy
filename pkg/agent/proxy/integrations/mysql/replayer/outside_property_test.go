package replayer_test

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkOutsidePrepareMock(name, sqlText string, stmtID uint32, numParams uint16, at time.Time, dbName, user string) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1", "database": dbName, "user": user},
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_STMT_PREPARE"},
				Message: &mysql.StmtPreparePacket{Command: 0x16, Query: sqlText},
			}}},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"},
				Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID, NumColumns: 1, NumParams: numParams},
			}}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(2 * time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	return m
}

func mkOutsidePrepareLive(sqlText, dbName, user string) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_STMT_PREPARE"},
		Message: &mysql.StmtPreparePacket{Command: 0x16, Query: sqlText},
	}}
	return req, &wire.DecodeContext{Database: dbName, Username: user}
}

// TestMySQLOutsideProperty_250ChangedRequests compares strict outside-of-test
// MySQL matching against released (ExactMatching=false) matching in both
// directions across 250 changed requests spanning startup and inter-test gap
// pools, text queries, prepared statements, writes, reads, and session/auth
// variations.
func TestMySQLOutsideProperty_250ChangedRequests(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(2 * time.Hour) // 2026-12-26 12:00:00 UTC

	mkQ := func(name, sqlText string, okRows uint64, offset time.Duration, dbName, user string) *models.Mock {
		m := mkAutoLearnQueryMock(name, sqlText, okRows, base.Add(offset))
		m.Spec.Metadata["database"] = dbName
		m.Spec.Metadata["user"] = user
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.IsFiltered = false
		return m
	}

	// Recorded outside corpus.
	recSel1 := mkQ("p-sel-1", "SELECT name, tier FROM customers WHERE id = 101 AND region = 'us'", 1, 1*time.Second, "shop", "app")
	recSel2 := mkQ("p-sel-2", "SELECT name, tier FROM customers WHERE id = 102 AND region = 'eu'", 2, 2*time.Second, "shop", "app")
	recSelJobs := mkQ("p-sel-jobs", "SELECT name FROM jobs WHERE status = 'open' AND retries = 3 LIMIT 10 OFFSET 0", 3, 3*time.Second, "shop", "app")
	recSelEvents := mkQ("p-sel-events", "SELECT id FROM events WHERE created_at > '2026-12-26 10:00:00'", 4, 4*time.Second, "shop", "app")
	recSelDatedTbl := mkQ("p-sel-dated", "SELECT count(*) FROM events_20261224", 5, 5*time.Second, "shop", "app")

	recIns := mkQ("p-ins-1", "INSERT INTO audit_events (actor, kind, payload, created_at) VALUES ('svc-a', 'boot', 'v1', '2026-12-26 10:00:00')", 6, 6*time.Second, "shop", "app")
	recUpd := mkQ("p-upd-1", "UPDATE worker_leases SET heartbeat_at = '2026-12-26 10:00:00', seq = 1 WHERE worker_id = 'w-1'", 7, 7*time.Second, "shop", "app")
	recDel := mkQ("p-del-1", "DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 09:00:00' AND scope = 'boot'", 8, 8*time.Second, "shop", "app")
	recSet := mkQ("p-set-1", "SET SESSION time_zone = '+00:00'", 9, 9*time.Second, "shop", "app")
	recShow := mkQ("p-show-1", "SHOW TABLES LIKE 'customers'", 10, 10*time.Second, "shop", "app")

	recPrepSel := mkOutsidePrepareMock("p-prep-sel", "SELECT balance FROM accounts WHERE id = ? AND currency = ?", 1, 2, base.Add(11*time.Second), "shop", "app")
	recExecSel := mkAutoLearnExecMockWithAuth("p-esel-1", "SELECT balance FROM accounts WHERE id = ? AND currency = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501)},
		{Type: uint16(mysql.FieldTypeString), Value: "USD"},
	}, 11, base.Add(12*time.Second), "shop", "app")
	recExecSel.TestModeInfo.Lifetime = models.LifetimeSession
	recExecSel.TestModeInfo.IsFiltered = false

	recPrepIns := mkOutsidePrepareMock("p-prep-ins", "INSERT INTO job_runs (run_id, status, started_at) VALUES (?, ?, ?)", 2, 3, base.Add(13*time.Second), "shop", "app")
	recExecIns := mkAutoLearnExecMockWithAuth("p-eins-1", "INSERT INTO job_runs (run_id, status, started_at) VALUES (?, ?, ?)", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
		{Type: uint16(mysql.FieldTypeString), Value: "started"},
		{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:00"},
	}, 12, base.Add(14*time.Second), "shop", "app")
	recExecIns.TestModeInfo.Lifetime = models.LifetimeSession
	recExecIns.TestModeInfo.IsFiltered = false

	recPrepUpd := mkOutsidePrepareMock("p-prep-upd", "UPDATE job_runs SET status = ?, updated_at = ? WHERE run_id = ?", 3, 3, base.Add(15*time.Second), "shop", "app")
	recExecUpd := mkAutoLearnExecMockWithAuth("p-eupd-1", "UPDATE job_runs SET status = ?, updated_at = ? WHERE run_id = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "ready"},
		{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:00"},
		{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
	}, 13, base.Add(16*time.Second), "shop", "app")
	recExecUpd.TestModeInfo.Lifetime = models.LifetimeSession
	recExecUpd.TestModeInfo.IsFiltered = false

	// Separate in-test recording carrying a known-other-customer value ("cust-bob-777").
	recOtherTest := mkAutoLearnQueryMock("t1-other-cust", "SELECT name, tier FROM customers WHERE id = 777 AND region = 'ap'", 99, base.Add(25*time.Second))
	recOtherTest.Spec.Metadata["database"] = "shop"
	recOtherTest.Spec.Metadata["user"] = "app"
	recOtherTest.TestModeInfo.Lifetime = models.LifetimePerTest

	basePool := []*models.Mock{
		recSel1, recSel2, recSelJobs, recSelEvents, recSelDatedTbl,
		recIns, recUpd, recDel, recSet, recShow,
		recPrepSel, recExecSel, recPrepIns, recExecIns, recPrepUpd, recExecUpd,
	}
	baseNames := make([]string, len(basePool))
	for i, m := range basePool {
		baseNames[i] = m.Name
	}

	mkMgr := func(exact bool, gapPool bool, useWorker bool) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(exact)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: base.Add(20 * time.Second), End: base.Add(30 * time.Second)},
			{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(50 * time.Second)},
		})
		pool := make([]*models.Mock, len(basePool))
		for i, m := range basePool {
			pool[i] = m.ShallowCopy()
		}
		allRec := append(append([]*models.Mock{}, pool...), recOtherTest.ShallowCopy())
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRec {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(50*time.Second))
		if exact {
			if useWorker {
				mm.ServeExactWorker(baseNames)
				if gapPool {
					mm.ServeExactPool(models.PoolKeyNone, nil)
				} else {
					mm.ServeExactPool("startup", nil)
				}
			} else if gapPool {
				mm.ServeExactPool(models.PoolKeyNone, baseNames)
			} else {
				mm.ServeExactPool("startup", baseNames)
			}
		}
		return mm
	}

	type cmdKind int
	const (
		cmdQuery cmdKind = iota
		cmdExec
		cmdPrepare
	)
	type propCase struct {
		cat          string
		kind         cmdKind
		stmtID       uint32
		sql          string
		params       []mysql.Parameter
		db           string
		user         string
		gapPool      bool
		allowRefusal bool // true ONLY when (a) login proof or (b) known customer value applies
	}

	var cases []propCase

	// 1. Exact SELECT controls (10 cases).
	exactSelects := []string{
		"SELECT name, tier FROM customers WHERE id = 101 AND region = 'us'",
		"SELECT name, tier FROM customers WHERE id = 102 AND region = 'eu'",
		"select name, tier from customers where id = 101 and region = 'us'",
		"SELECT  name,  tier  FROM  customers  WHERE  id = 101  AND  region = 'us'",
		"SELECT name FROM jobs WHERE status = 'open' AND retries = 3 LIMIT 10 OFFSET 0",
		"SELECT id FROM events WHERE created_at > '2026-12-26 10:00:00'",
		"SELECT count(*) FROM events_20261224",
		"SET SESSION time_zone = '+00:00'",
		"SHOW TABLES LIKE 'customers'",
		"SELECT name, tier FROM customers WHERE id = 101 AND region = 'us' ",
	}
	for _, q := range exactSelects {
		cases = append(cases, propCase{cat: "exact_control", kind: cmdQuery, sql: q, db: "shop", user: "app"})
	}

	// 2-19. 18 text mutation categories x 10 each = 180 cases.
	for i := 0; i < 10; i++ {
		// 2. SELECT unrecorded customer id (known customer column with 101/102/777).
		cases = append(cases, propCase{
			cat: "sel_unrec_id", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT name, tier FROM customers WHERE id = %d AND region = 'us'", 900+i),
			db:  "shop", user: "app", allowRefusal: true,
		})
		// 3. SELECT known-other-customer value from another test recording (id=777, region='ap').
		cases = append(cases, propCase{
			cat: "sel_known_other_customer", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT name, tier FROM customers WHERE id = 777 AND region = '%s'", []string{"ap", "us", "eu", "ap", "us", "eu", "ap", "us", "eu", "ap"}[i]),
			db:  "shop", user: "app", allowRefusal: true,
		})
		// 4. SELECT changed plain non-key number (retries).
		cases = append(cases, propCase{
			cat: "sel_changed_plain_num", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT name FROM jobs WHERE status = 'open' AND retries = %d LIMIT 10 OFFSET 0", 4+i),
			db:  "shop", user: "app",
		})
		// 5. SELECT changed LIMIT / OFFSET.
		cases = append(cases, propCase{
			cat: "sel_changed_limit_offset", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT name FROM jobs WHERE status = 'open' AND retries = 3 LIMIT %d OFFSET %d", 20+i, i*5),
			db:  "shop", user: "app",
		})
		// 6. SELECT changed timestamp cutoff (at AppClock vs drifted).
		cases = append(cases, propCase{
			cat: "sel_changed_ts_cutoff", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT id FROM events WHERE created_at > '2026-12-26 12:%02d:00'", i),
			db:  "shop", user: "app",
		})
		// 7. SELECT unrecorded table.
		cases = append(cases, propCase{
			cat: "sel_unrec_table", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT name, tier FROM other_tbl_%d WHERE id = 101 AND region = 'us'", i),
			db:  "shop", user: "app",
		})
		// 8. SELECT extra WHERE predicate.
		cases = append(cases, propCase{
			cat: "sel_extra_where", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT name, tier FROM customers WHERE id = 101 AND region = 'us' AND active = %d", i%2),
			db:  "shop", user: "app",
		})
		// 9. SELECT missing WHERE predicate / extra projected column (5 + 5).
		if i < 5 {
			cases = append(cases, propCase{
				cat: "sel_missing_where", kind: cmdQuery,
				sql: fmt.Sprintf("SELECT name, tier FROM customers WHERE id = %d", 101+i),
				db:  "shop", user: "app", allowRefusal: true,
			})
		} else {
			cases = append(cases, propCase{
				cat: "sel_extra_col", kind: cmdQuery,
				sql: fmt.Sprintf("SELECT name, tier, email_%d FROM customers WHERE id = 101 AND region = 'us'", i),
				db:  "shop", user: "app",
			})
		}
		// 10. SELECT dated table shift (events_20261224 -> events_20261225/26/...).
		cases = append(cases, propCase{
			cat: "sel_dated_table", kind: cmdQuery,
			sql: fmt.Sprintf("SELECT count(*) FROM events_202612%02d", 20+i),
			db:  "shop", user: "app",
		})
		// 11. INSERT at AppClock (12:00:00) with ONLY payload changed.
		cases = append(cases, propCase{
			cat: "ins_appclock_changed_payload", kind: cmdQuery,
			sql: fmt.Sprintf("INSERT INTO audit_events (actor, kind, payload, created_at) VALUES ('svc-a', 'boot', 'v%d', '2026-12-26 12:00:00')", i+2),
			db:  "shop", user: "app",
		})
		// 12. INSERT with timestamp drifted +1..10m from AppClock (payload unchanged).
		cases = append(cases, propCase{
			cat: "ins_drifted_ts_only", kind: cmdQuery,
			sql: fmt.Sprintf("INSERT INTO audit_events (actor, kind, payload, created_at) VALUES ('svc-a', 'boot', 'v1', '2026-12-26 12:%02d:00')", i+1),
			db:  "shop", user: "app",
		})
		// 13. INSERT reordered columns at AppClock.
		cases = append(cases, propCase{
			cat: "ins_reordered_cols", kind: cmdQuery,
			sql: fmt.Sprintf("INSERT INTO audit_events (created_at, payload, kind, actor) VALUES ('2026-12-26 12:00:00', 'v%d', 'boot', 'svc-a')", i+2),
			db:  "shop", user: "app",
		})
		// 14. INSERT extra column.
		cases = append(cases, propCase{
			cat: "ins_extra_col", kind: cmdQuery,
			sql: fmt.Sprintf("INSERT INTO audit_events (actor, kind, payload, created_at, extra_%d) VALUES ('svc-a', 'boot', 'v1', '2026-12-26 10:00:00', 1)", i),
			db:  "shop", user: "app",
		})
		// 15. INSERT missing column.
		cases = append(cases, propCase{
			cat: "ins_missing_col", kind: cmdQuery,
			sql: fmt.Sprintf("INSERT INTO audit_events (actor, kind) VALUES ('svc-a', 'boot_%d')", i),
			db:  "shop", user: "app",
		})
		// 16. UPDATE at AppClock (12:00:00) with ONLY seq changed.
		cases = append(cases, propCase{
			cat: "upd_appclock_changed_seq", kind: cmdQuery,
			sql: fmt.Sprintf("UPDATE worker_leases SET heartbeat_at = '2026-12-26 12:00:00', seq = %d WHERE worker_id = 'w-1'", 10+i),
			db:  "shop", user: "app",
		})
		// 17. UPDATE with timestamp drifted +1..10m from AppClock (seq unchanged).
		cases = append(cases, propCase{
			cat: "upd_drifted_ts_only", kind: cmdQuery,
			sql: fmt.Sprintf("UPDATE worker_leases SET heartbeat_at = '2026-12-26 12:%02d:00', seq = 1 WHERE worker_id = 'w-1'", i+1),
			db:  "shop", user: "app",
		})
		// 18. UPDATE unrecorded WHERE row key (timestamp at AppClock).
		cases = append(cases, propCase{
			cat: "upd_unrec_row_key", kind: cmdQuery,
			sql: fmt.Sprintf("UPDATE worker_leases SET heartbeat_at = '2026-12-26 12:00:00', seq = 2 WHERE worker_id = 'w-unrec-%d'", i),
			db:  "shop", user: "app", allowRefusal: true,
		})
		// 19. DELETE at AppClock (11:00:00 = 09:00+2h) vs drifted (+1..5m).
		if i < 5 {
			cases = append(cases, propCase{
				cat: "del_appclock_changed_scope", kind: cmdQuery,
				sql: fmt.Sprintf("DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 11:00:00' AND scope = 'boot-%d'", i),
				db:  "shop", user: "app",
			})
		} else {
			cases = append(cases, propCase{
				cat: "del_drifted_ts_only", kind: cmdQuery,
				sql: fmt.Sprintf("DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 11:%02d:00' AND scope = 'boot'", i-4),
				db:  "shop", user: "app",
			})
		}
	}

	// 20-24. Prepared statements (50 cases).
	for i := 0; i < 10; i++ {
		// 20. COM_STMT_PREPARE unrecorded table.
		cases = append(cases, propCase{
			cat: "prep_unrec_table", kind: cmdPrepare,
			sql: fmt.Sprintf("SELECT balance FROM missing_acc_%d WHERE id = ? AND currency = ?", i),
			db:  "shop", user: "app",
		})
		// 21. COM_STMT_EXECUTE INSERT at AppClock (12:00:00) with fresh UUID.
		cases = append(cases, propCase{
			cat: "eins_appclock_fresh_uuid", kind: cmdExec, stmtID: 2,
			sql: "INSERT INTO job_runs (run_id, status, started_at) VALUES (?, ?, ?)",
			params: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("22222222-2222-4222-8222-2222222222%02d", i)},
				{Type: uint16(mysql.FieldTypeString), Value: "started"},
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 12:00:00"},
			},
			db: "shop", user: "app",
		})
		// 22. COM_STMT_EXECUTE INSERT with timestamp drifted +1..10m + fresh UUID.
		cases = append(cases, propCase{
			cat: "eins_drifted_ts_fresh_uuid", kind: cmdExec, stmtID: 2,
			sql: "INSERT INTO job_runs (run_id, status, started_at) VALUES (?, ?, ?)",
			params: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("22222222-2222-4222-8222-2222222233%02d", i)},
				{Type: uint16(mysql.FieldTypeString), Value: "started"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("2026-12-26 12:%02d:00", i+1)},
			},
			db: "shop", user: "app",
		})
		// 23. COM_STMT_EXECUTE UPDATE at AppClock (12:00:00) with fresh UUID in WHERE.
		cases = append(cases, propCase{
			cat: "eupd_appclock_fresh_uuid", kind: cmdExec, stmtID: 3,
			sql: "UPDATE job_runs SET status = ?, updated_at = ? WHERE run_id = ?",
			params: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "ready"},
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 12:00:00"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("33333333-3333-4333-8333-3333333333%02d", i)},
			},
			db: "shop", user: "app",
		})
		// 24. COM_STMT_EXECUTE SELECT missing/extra param (5 + 5).
		if i < 5 {
			cases = append(cases, propCase{
				cat: "esel_missing_param", kind: cmdExec, stmtID: 1,
				sql: "SELECT balance FROM accounts WHERE id = ?",
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501 + i)},
				},
				db: "shop", user: "app",
			})
		} else {
			cases = append(cases, propCase{
				cat: "esel_extra_param", kind: cmdExec, stmtID: 1,
				sql: "SELECT balance FROM accounts WHERE id = ? AND currency = ? AND status = ?",
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501)},
					{Type: uint16(mysql.FieldTypeString), Value: "USD"},
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("s%d", i)},
				},
				db: "shop", user: "app",
			})
		}
	}

	// 25. Inter-test gap pool (PoolKeyNone) + Session SET/SHOW + Auth/DB (20 cases).
	gapQueries := []struct {
		cat string
		sql string
	}{
		{"gap_sel_exact", "SELECT name, tier FROM customers WHERE id = 101 AND region = 'us'"},
		{"gap_sel_plain_num", "SELECT name FROM jobs WHERE status = 'open' AND retries = 9 LIMIT 10 OFFSET 0"},
		{"gap_sel_unrec_tbl", "SELECT name FROM no_such_gap_tbl WHERE id = 1"},
		{"gap_ins_appclock", "INSERT INTO audit_events (actor, kind, payload, created_at) VALUES ('svc-a', 'boot', 'gap-v2', '2026-12-26 12:00:00')"},
		{"gap_ins_drifted_ts", "INSERT INTO audit_events (actor, kind, payload, created_at) VALUES ('svc-a', 'boot', 'v1', '2026-12-26 12:05:00')"},
		{"gap_upd_appclock_seq", "UPDATE worker_leases SET heartbeat_at = '2026-12-26 12:00:00', seq = 42 WHERE worker_id = 'w-1'"},
		{"gap_upd_drifted_ts", "UPDATE worker_leases SET heartbeat_at = '2026-12-26 12:05:00', seq = 1 WHERE worker_id = 'w-1'"},
		{"gap_del_appclock", "DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 11:00:00' AND scope = 'boot'"},
		{"gap_del_drifted_ts", "DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 11:05:00' AND scope = 'boot'"},
		{"gap_ins_extra_col", "INSERT INTO audit_events (actor, kind, payload, created_at, z) VALUES ('svc-a', 'boot', 'v1', '2026-12-26 10:00:00', 1)"},
	}
	for _, gq := range gapQueries {
		cases = append(cases, propCase{cat: gq.cat, kind: cmdQuery, sql: gq.sql, db: "shop", user: "app", gapPool: true})
	}
	for i := 0; i < 5; i++ {
		cases = append(cases, propCase{
			cat: "session_set_show_mut", kind: cmdQuery,
			sql: []string{
				"SET SESSION time_zone = '+05:30'",
				"SET SESSION sql_mode = 'STRICT_ALL_TABLES'",
				"SHOW TABLES LIKE 'orders'",
				"SHOW VARIABLES LIKE 'max_connections'",
				"SET NAMES utf8mb4",
			}[i],
			db: "shop", user: "app",
		})
		cases = append(cases, propCase{
			cat: "auth_other_db_or_user", kind: cmdQuery,
			sql:          "SELECT name, tier FROM customers WHERE id = 101 AND region = 'us'",
			db:           []string{"shop", "shop", "other_db_1", "other_db_2", "other_db_3"}[i],
			user:         []string{"other_user_1", "other_user_2", "app", "app", "app"}[i],
			allowRefusal: true,
		})
	}

	if len(cases) < 250 {
		t.Fatalf("expected >= 250 cases, got %d", len(cases))
	}

	for _, mode := range []struct {
		name      string
		useWorker bool
	}{
		{"pool_names", false},
		{"worker_names", true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			catDir1 := map[string]int{}
			catDir2 := map[string]int{}
			catRelYes := map[string]int{}
			catStrictYes := map[string]int{}
			var dir1Fails, dir2Fails []string
			var relYes, strictYes, bothYes, bothNo, allowRefused int

			for idx, tc := range cases {
				var req mysql.Request
				var dc *wire.DecodeContext
				switch tc.kind {
				case cmdExec:
					req, dc = mkAutoLearnExecLiveWithAuth(tc.stmtID, tc.sql, tc.params, tc.db, tc.user)
				case cmdPrepare:
					req, dc = mkOutsidePrepareLive(tc.sql, tc.db, tc.user)
				default:
					req, dc = mkAutoLearnQueryLive(tc.sql)
					dc.Database = tc.db
					dc.Username = tc.user
				}

				_, relOK, _, relErr := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(false, tc.gapPool, false), dc)
				if relErr != nil {
					t.Fatalf("case %d (%s) released err: %v", idx, tc.cat, relErr)
				}
				_, strictOK, miss, strictErr := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(true, tc.gapPool, mode.useWorker), dc)
				if strictErr != nil {
					t.Fatalf("case %d (%s) strict err: %v", idx, tc.cat, strictErr)
				}

				if relOK {
					relYes++
					catRelYes[tc.cat]++
				}
				if strictOK {
					strictYes++
					catStrictYes[tc.cat]++
				}
				switch {
				case relOK && strictOK:
					bothYes++
				case !relOK && !strictOK:
					bothNo++
				case !relOK && strictOK:
					catDir1[tc.cat]++
					dir1Fails = append(dir1Fails, fmt.Sprintf("DIR1_FALSE_SERVE mode=%s case=%d cat=%s sql=%q", mode.name, idx, tc.cat, tc.sql))
				case relOK && !strictOK:
					if tc.allowRefusal {
						allowRefused++
					} else {
						catDir2[tc.cat]++
						dir2Fails = append(dir2Fails, fmt.Sprintf("DIR2_STRICT_REFUSED mode=%s case=%d cat=%s sql=%q miss=%v", mode.name, idx, tc.cat, tc.sql, miss))
					}
				}
			}

			t.Logf("MYSQL_OUTSIDE_PROPERTY_SUMMARY mode=%s total=%d relYes=%d strictYes=%d bothYes=%d bothNo=%d allowRefused=%d dir1Fails=%d dir2Fails=%d",
				mode.name, len(cases), relYes, strictYes, bothYes, bothNo, allowRefused, len(dir1Fails), len(dir2Fails))

			cats := make([]string, 0, len(catDir1)+len(catDir2))
			seen := map[string]bool{}
			for c := range catDir1 {
				seen[c] = true
				cats = append(cats, c)
			}
			for c := range catDir2 {
				if !seen[c] {
					seen[c] = true
					cats = append(cats, c)
				}
			}
			sort.Strings(cats)
			for _, c := range cats {
				t.Logf("CATEGORY_DELTA mode=%s cat=%s relYes=%d strictYes=%d dir1=%d dir2=%d", mode.name, c, catRelYes[c], catStrictYes[c], catDir1[c], catDir2[c])
			}
			for _, f := range dir1Fails {
				t.Errorf("%s", f)
			}
			for _, f := range dir2Fails {
				t.Errorf("%s", f)
			}
		})
	}
}
