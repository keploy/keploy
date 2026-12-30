package replayer_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkDiskStoreQueryReq(sqlText string) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sqlText},
		},
	}
}

func mkDiskStoreAttrQueryReq(t *testing.T, tp, sqlText string) mysql.Request {
	t.Helper()
	data := []byte{mysql.COM_QUERY, 0x01, 0x01, 0x00, 0x01, byte(mysql.FieldTypeString), 0x00, byte(len("traceparent"))}
	data = append(data, "traceparent"...)
	data = append(data, byte(len(tp)))
	data = append(data, tp...)
	data = append(data, sqlText...)
	p, err := query.DecodeQuery(context.Background(), zap.NewNop(), data, mysql.CLIENT_QUERY_ATTRIBUTES, true)
	if err != nil {
		t.Fatalf("DecodeQuery(%q): %v", sqlText, err)
	}
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
			Message: p,
		},
	}
}

func mkDiskStoreQueryMock(name, dbName, sqlText, payload string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": dbName,
				"user":     "app",
				"connID":   "c1",
			},
			MySQLRequests: []mysql.Request{mkDiskStoreQueryReq(sqlText)},
			MySQLResponses: []mysql.Response{{
				Payload: payload,
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 0, LastInsertID: 0},
				},
			}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

func mkDiskStoreAttrQueryMock(name, dbName, tp, sqlText, payload string, at time.Time) *models.Mock {
	m := mkDiskStoreQueryMock(name, dbName, sqlText, payload, at)
	qp := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
	qp.ParameterCount = 1
	qp.NewParamsBindFlag = 1
	qp.NullBitmap = []byte{0}
	qp.Parameters = []mysql.Parameter{{
		Type:  uint16(mysql.FieldTypeString),
		Name:  "traceparent",
		Value: tp,
	}}
	return m
}

func mkDiskStoreExecReq(stmtID uint32, sqlText string, params ...mysql.Parameter) mysql.Request {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID:       stmtID,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(sqlText)
	return req
}

func mkDiskStoreExecMock(name, dbName string, stmtID uint32, sqlText, payload string, at time.Time, params ...mysql.Parameter) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": dbName,
				"user":     "app",
				"connID":   "c1",
			},
			MySQLRequests: []mysql.Request{mkDiskStoreExecReq(stmtID, sqlText, params...)},
			MySQLResponses: []mysql.Response{{
				Payload: payload,
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 0, LastInsertID: 0},
				},
			}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

func mkDiskStorePrepMock(name, dbName string, stmtID uint32, sqlText string, numParams uint16, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": dbName,
				"user":     "app",
				"connID":   "c1",
			},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: sqlText},
				},
			}},
			MySQLResponses: []mysql.Response{{
				Payload: name,
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"},
					Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID, NumParams: numParams},
				},
			}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

type diskVsMemoryPair struct {
	memMM     *proxy.MockManager
	diskMM    *proxy.MockManager
	pw        *proxy.ExactPoolWindow
	disk      *proxy.DiskMocks
	poolNames []string
}

// setupMySQLDiskVsMemoryBetweenTests stages the exact same poolMocks twice:
// once resident in memory and once off-heap via ExactPoolWindow, and enters
// gap1 (after test-1) so calls run between tests (no app-start fallback).
func setupMySQLDiskVsMemoryBetweenTests(t *testing.T, recBase, liveAt time.Time, poolMocks []*models.Mock) *diskVsMemoryPair {
	t.Helper()
	return setupMySQLDiskVsMemoryBetweenTestsWithBudget(t, recBase, liveAt, 32<<20, poolMocks)
}

func setupMySQLDiskVsMemoryBetweenTestsWithBudget(t *testing.T, recBase, liveAt time.Time, budgetBytes int64, poolMocks []*models.Mock) *diskVsMemoryPair {
	t.Helper()
	w1Start := recBase.Add(-30 * time.Second)
	w1End := recBase.Add(-20 * time.Second)
	w2Start := recBase.Add(2 * time.Hour)
	w2End := recBase.Add(2*time.Hour + 10*time.Second)

	poolNames := make([]string, 0, len(poolMocks))
	memCopies := make([]*models.Mock, 0, len(poolMocks))
	for _, m := range poolMocks {
		poolNames = append(poolNames, m.Name)
		memCopies = append(memCopies, m.DeepCopy())
	}

	ks := dynamicval.NewKnownSet()
	ks.Freeze()

	memMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(memMM.Close)
	memMM.SetExactMatching(true)
	memMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
	memMM.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
		{TestCase: "t2", Start: w2Start, End: w2End},
	})
	memMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range memCopies {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	memMM.SetMocksWithWindow(nil, memCopies, models.BaseTime, w2End.Add(time.Minute))
	memMM.SetInboundOrigin(ks, false)
	memMM.ServeExactTest("t1", nil)
	memMM.ServeExactPool("gap1", poolNames)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range poolMocks {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, budgetBytes, poolNames, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	diskMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(diskMM.Close)
	diskMM.SetExactMatching(true)
	diskMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
	diskMM.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
		{TestCase: "t2", Start: w2Start, End: w2End},
	})
	diskMM.SetExactPoolWindow(pw)
	diskMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range poolMocks {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, w2End.Add(time.Minute))
	diskMM.SetInboundOrigin(ks, false)
	diskMM.ServeExactTest("t1", nil)
	diskMM.ServeExactPool("gap1", poolNames)

	if !diskMM.WindowKindActive(models.MySQL) {
		t.Fatal("precondition: diskMM must have MySQL ExactPoolWindow active")
	}
	if startupRes, _ := diskMM.GetStartupMocks(); len(startupRes) >= len(poolMocks) {
		t.Fatalf("precondition: expected recordings to start off-heap, got resident=%d total=%d", len(startupRes), len(poolMocks))
	}
	return &diskVsMemoryPair{memMM: memMM, diskMM: diskMM, pw: pw, disk: disk, poolNames: poolNames}
}

// TestMySQLDiskStore_F1_NamedQueryAttributeBetweenTests verifies that a
// COM_QUERY carrying a named query attribute (e.g. Connector/J 8.1+
// traceparent) loads its off-heap recording from disk between tests for both
// reads and writes, matching the in-memory pool identically.
func TestMySQLDiskStore_F1_NamedQueryAttributeBetweenTests(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recBase.Add(24 * time.Hour)

	const (
		recTP  = "00-a5ff4ff820b14ad28693c1b155015340-0000000000000001-01"
		liveTP = "00-60de6a56e2b8444e8e403145868fca9f-0000000000000001-01"
		qRead  = "SELECT val FROM jobs WHERE state = 'new'"
		qWrite = "INSERT INTO job_log (job_id, status) VALUES (7, 'ok')"
	)

	pool := []*models.Mock{
		mkDiskStoreAttrQueryMock("attr-read-1", "shop", recTP, qRead, "attr-read-1", recBase.Add(time.Second)),
		mkDiskStoreAttrQueryMock("attr-write-1", "shop", recTP, qWrite, "attr-write-1", recBase.Add(2*time.Second)),
	}
	for i := 0; i < 40; i++ {
		pool = append(pool, mkDiskStoreQueryMock(
			fmt.Sprintf("filler-%02d", i), "shop",
			fmt.Sprintf("SELECT v FROM filler_tbl WHERE id = %d", i),
			fmt.Sprintf("filler-%02d", i),
			recBase.Add(time.Duration(i+10)*time.Second),
		))
	}

	pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}

	for _, tc := range []struct {
		name     string
		sql      string
		wantName string
	}{
		{name: "read_with_named_attr", sql: qRead, wantName: "attr-read-1"},
		{name: "write_with_named_attr", sql: qWrite, wantName: "attr-write-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mkDiskStoreAttrQueryReq(t, liveTP, tc.sql)
			mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, pair.memMM, dc)
			dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
			if mErr != nil || !mOK || mResp == nil || mResp.Payload != tc.wantName {
				t.Fatalf("memory baseline failed: ok=%v resp=%v miss=%s err=%v", mOK, mResp, mMiss, mErr)
			}
			if dErr != nil || !dOK || dResp == nil || dResp.Payload != mResp.Payload {
				t.Fatalf("disk mismatch vs memory: disk=(ok=%v resp=%v miss=%s err=%v) want=%q", dOK, dResp, dMiss, dErr, mResp.Payload)
			}
		})
	}
}

// TestMySQLDiskStore_F2_DynamicTableNameBetweenTests verifies that SELECT
// (text and prepared), CREATE TEMPORARY TABLE, DROP TABLE, and TRUNCATE TABLE
// on app-minted dated or UUID table names load from disk and match the
// in-memory pool identically, while old fixed dates stay refused.
func TestMySQLDiskStore_F2_DynamicTableNameBetweenTests(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	const (
		prepRecSQL  = "SELECT val FROM metrics_20261226 WHERE id = ?"
		prepLiveSQL = "SELECT val FROM metrics_20261227 WHERE id = ?"
	)

	// Verify coarse-key extraction equates recorded vs live dynamic table names
	// for text SELECT, prepared SELECT, CREATE TEMPORARY TABLE, DROP TABLE,
	// and TRUNCATE TABLE.
	t.Run("coarse_keys_match_dynamic_table_names", func(t *testing.T) {
		keySet := func(m *models.Mock) map[string]struct{} {
			ks, pinned, _ := integrations.ExtractWindowKeys(m)
			if pinned {
				t.Fatalf("expected %s to be unpinned for disk windowing", m.Name)
			}
			out := make(map[string]struct{}, len(ks))
			for _, k := range ks {
				out[k] = struct{}{}
			}
			return out
		}
		assertSharesKey := func(label string, rec, live *models.Mock) {
			t.Helper()
			rk := keySet(rec)
			lk := keySet(live)
			for k := range rk {
				if _, ok := lk[k]; ok {
					return
				}
			}
			t.Fatalf("%s: expected shared coarse window key between rec=%v and live=%v", label, rk, lk)
		}
		assertSharesKey("text_select_dated",
			mkDiskStoreQueryMock("r1", "shop", "SELECT val FROM events_20261226 WHERE id = 7", "r1", recBase),
			mkDiskStoreQueryMock("l1", "shop", "SELECT val FROM events_20261227 WHERE id = 7", "l1", liveAt),
		)
		assertSharesKey("prepared_select_dated",
			mkDiskStoreExecMock("r2", "shop", 11, prepRecSQL, "r2", recBase, mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}),
			mkDiskStoreExecMock("l2", "shop", 11, prepLiveSQL, "l2", liveAt, mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}),
		)
		assertSharesKey("create_temp_table_uuid",
			mkDiskStoreQueryMock("r3", "shop", "CREATE TEMPORARY TABLE tmp_work_550e8400e29b41d4a716446655440000 (id INT, val VARCHAR(32))", "r3", recBase),
			mkDiskStoreQueryMock("l3", "shop", "CREATE TEMPORARY TABLE tmp_work_11111111222243338444555566667777 (id INT, val VARCHAR(32))", "l3", liveAt),
		)
		assertSharesKey("drop_table_dated",
			mkDiskStoreQueryMock("r4", "shop", "DROP TABLE IF EXISTS staging_20261226", "r4", recBase),
			mkDiskStoreQueryMock("l4", "shop", "DROP TABLE IF EXISTS staging_20261227", "l4", liveAt),
		)
		assertSharesKey("truncate_table_dated",
			mkDiskStoreQueryMock("r5", "shop", "TRUNCATE TABLE scratch_20261226", "r5", recBase),
			mkDiskStoreQueryMock("l5", "shop", "TRUNCATE TABLE scratch_20261227", "l5", liveAt),
		)
	})

	pool := []*models.Mock{
		mkDiskStoreQueryMock("dyn-sel-text", "shop", "SELECT val FROM events_20261226 WHERE id = 7", "dyn-sel-text", recBase.Add(time.Second)),
		mkDiskStorePrepMock("dyn-sel-prep-stmt", "shop", 11, prepRecSQL, 1, recBase.Add(2*time.Second)),
		mkDiskStoreExecMock("dyn-sel-prep-exec", "shop", 11, prepRecSQL, "dyn-sel-prep-exec", recBase.Add(3*time.Second),
			mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}),
		mkDiskStoreQueryMock("dyn-ddl-create", "shop", "CREATE TEMPORARY TABLE tmp_work_550e8400e29b41d4a716446655440000 (id INT, val TEXT)", "dyn-ddl-create", recBase.Add(4*time.Second)),
		mkDiskStoreQueryMock("dyn-ddl-drop", "shop", "DROP TABLE IF EXISTS staging_20261226", "dyn-ddl-drop", recBase.Add(5*time.Second)),
		mkDiskStoreQueryMock("dyn-ddl-truncate", "shop", "TRUNCATE TABLE scratch_20261226", "dyn-ddl-truncate", recBase.Add(6*time.Second)),
		mkDiskStoreQueryMock("static-old-date", "shop", "SELECT val FROM archive_20200101 WHERE id = 7", "static-old-date", recBase.Add(7*time.Second)),
	}
	for i := 0; i < 30; i++ {
		pool = append(pool, mkDiskStoreQueryMock(
			fmt.Sprintf("f2-filler-%02d", i), "shop",
			fmt.Sprintf("SELECT v FROM f2_filler WHERE id = %d", i),
			fmt.Sprintf("f2-filler-%02d", i),
			recBase.Add(time.Duration(i+20)*time.Second),
		))
	}

	pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)

	betweenCases := []struct {
		name     string
		req      mysql.Request
		dc       *wire.DecodeContext
		wantOK   bool
		wantName string
	}{
		{
			name: "prepared_select_dated_table_between_tests",
			req:  mkDiskStoreExecReq(11, prepLiveSQL, mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}),
			dc: &wire.DecodeContext{
				Database:      "shop",
				Username:      "app",
				StmtIDToQuery: map[uint32]string{11: prepLiveSQL},
				PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
					11: {StatementID: 11, NumParams: 1},
				},
			},
			wantOK:   true,
			wantName: "dyn-sel-prep-exec",
		},
		{
			name:   "old_fixed_date_refused_in_both",
			req:    mkDiskStoreQueryReq("SELECT val FROM archive_20200102 WHERE id = 7"),
			dc:     &wire.DecodeContext{Database: "shop", Username: "app"},
			wantOK: false,
		},
	}

	for _, tc := range betweenCases {
		t.Run(tc.name, func(t *testing.T) {
			mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, tc.req, pair.memMM, tc.dc)
			dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, tc.req, pair.diskMM, tc.dc)
			if mErr != nil || dErr != nil {
				t.Fatalf("unexpected err: mem=%v disk=%v", mErr, dErr)
			}
			if mOK != tc.wantOK {
				t.Fatalf("memory baseline ok=%v want=%v (resp=%v miss=%s)", mOK, tc.wantOK, mResp, mMiss)
			}
			if dOK != mOK {
				t.Fatalf("disk ok=%v != memory ok=%v (disk resp=%v miss=%s)", dOK, mOK, dResp, dMiss)
			}
			if tc.wantOK && (dResp == nil || mResp == nil || dResp.Payload != tc.wantName || mResp.Payload != tc.wantName) {
				t.Fatalf("payload mismatch: mem=%v disk=%v want=%q", mResp, dResp, tc.wantName)
			}
		})
	}

	// Verify text SELECT, CREATE TEMPORARY TABLE, DROP TABLE, and TRUNCATE TABLE
	// with app-minted dated/UUID table names also load from disk and match
	// in-memory 1-for-1 when served from the disk-backed worker pool.
	t.Run("worker_pool_dated_text_select_and_ddl_disk_matches_memory", func(t *testing.T) {
		poolNames := make([]string, 0, len(pool))
		memCopies := make([]*models.Mock, 0, len(pool))
		for _, m := range pool {
			poolNames = append(poolNames, m.Name)
			memCopies = append(memCopies, m.DeepCopy())
		}
		ks := dynamicval.NewKnownSet()
		ks.Freeze()

		memMM := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(memMM.Close)
		memMM.SetExactMatching(true)
		memMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		memMM.ServeExactWorker(poolNames)
		memMM.SetMocksWithWindow(nil, memCopies, models.BaseTime, recBase.Add(time.Hour))
		memMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range memCopies {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		memMM.SetInboundOrigin(ks, false)
		memMM.ServeExactTest("t-f2", nil)

		disk, err := proxy.NewDiskMocksWithBudget(logger, 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range pool {
			if err := disk.Add(m.DeepCopy()); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, recBase, logger)
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		diskMM := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(diskMM.Close)
		diskMM.SetExactMatching(true)
		diskMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
		diskMM.ServeExactWorker(poolNames)
		diskMM.SetExactPoolWindow(pw)
		diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
		diskMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		diskMM.SetInboundOrigin(ks, false)
		diskMM.ServeExactTest("t-f2", nil)

		if res, _ := diskMM.GetStartupMocks(); len(res) >= len(pool) {
			t.Fatalf("precondition: expected off-heap worker pool, got resident=%d total=%d", len(res), len(pool))
		}
		dc := &wire.DecodeContext{Database: "shop", Username: "app"}
		for _, tc := range []struct {
			name        string
			sql         string
			wantName    string
			requireMock bool
		}{
			{name: "text_select_dated_table", sql: "SELECT val FROM events_20261227 WHERE id = 7", wantName: "dyn-sel-text", requireMock: true},
			{name: "create_temporary_table_uuid", sql: "CREATE TEMPORARY TABLE tmp_work_11111111222243338444555566667777 (id INT, val TEXT)", wantName: "dyn-ddl-create"},
			{name: "drop_table_dated", sql: "DROP TABLE IF EXISTS staging_20261227", wantName: "dyn-ddl-drop"},
			{name: "truncate_table_dated", sql: "TRUNCATE TABLE scratch_20261227", wantName: "dyn-ddl-truncate"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := mkDiskStoreQueryReq(tc.sql)
				mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, memMM, dc)
				dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, diskMM, dc)
				if mErr != nil || dErr != nil {
					t.Fatalf("unexpected err: mem=%v disk=%v", mErr, dErr)
				}
				if !mOK || mResp == nil {
					t.Fatalf("memory baseline failed: ok=%v resp=%v miss=%s", mOK, mResp, mMiss)
				}
				if tc.requireMock && mResp.Payload != tc.wantName {
					t.Fatalf("memory baseline payload=%q want=%q", mResp.Payload, tc.wantName)
				}
				if dOK != mOK || dResp == nil || dResp.Payload != mResp.Payload {
					t.Fatalf("disk mismatch vs memory: disk=(ok=%v resp=%v miss=%s) mem=(ok=%v payload=%q)", dOK, dResp, dMiss, mOK, mResp.Payload)
				}
				// Verify the off-heap recording was actually admitted from disk
				// via the coarse key so the matcher evaluated the same candidate
				// set on disk as in memory.
				startupRes, _ := diskMM.GetStartupMocks()
				admitted := false
				for _, rm := range startupRes {
					if rm != nil && rm.Name == tc.wantName {
						admitted = true
						break
					}
				}
				if !admitted {
					t.Fatalf("expected off-heap recording %q to be admitted from disk via coarse key (resident=%d)", tc.wantName, len(startupRes))
				}
			})
		}
	})
}

// TestMySQLDiskStore_F3_ReorderedConditionsAndColumns verifies that a SELECT
// with reordered WHERE AND conditions and an INSERT with reordered columns
// (whose value types change order) load from disk and match the in-memory pool
// identically when worker recordings are served inside an open test.
func TestMySQLDiskStore_F3_ReorderedConditionsAndColumns(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recBase.Add(time.Hour)

	selMock := mkDiskStoreQueryMock("reord-sel", "shop", "SELECT val FROM orders WHERE tenant_id = 10 AND status = 'open'", "reord-sel", recBase.Add(time.Second))
	selMock.TestModeInfo.Lifetime = models.LifetimeSession
	insMock := mkDiskStoreQueryMock("reord-ins", "shop", "INSERT INTO audit_events (id, tag) VALUES (42, NULL)", "reord-ins", recBase.Add(2*time.Second))
	insMock.TestModeInfo.Lifetime = models.LifetimeSession

	pool := []*models.Mock{selMock, insMock}
	for i := 0; i < 30; i++ {
		m := mkDiskStoreQueryMock(
			fmt.Sprintf("f3-filler-%02d", i), "shop",
			fmt.Sprintf("SELECT v FROM f3_filler WHERE id = %d", i),
			fmt.Sprintf("f3-filler-%02d", i),
			recBase.Add(time.Duration(i+10)*time.Second),
		)
		m.TestModeInfo.Lifetime = models.LifetimeSession
		pool = append(pool, m)
	}

	poolNames := make([]string, 0, len(pool))
	memCopies := make([]*models.Mock, 0, len(pool))
	for _, m := range pool {
		poolNames = append(poolNames, m.Name)
		memCopies = append(memCopies, m.DeepCopy())
	}

	ks := dynamicval.NewKnownSet()
	ks.Freeze()

	memMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(memMM.Close)
	memMM.SetExactMatching(true)
	memMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
	memMM.SetInboundOrigin(ks, false)
	memMM.ServeExactWorker(poolNames)
	memMM.SetMocksWithWindow(nil, memCopies, models.BaseTime, recBase.Add(time.Hour))
	memMM.ServeExactTest("t-reord", nil)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	diskMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(diskMM.Close)
	diskMM.SetExactMatching(true)
	diskMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
	diskMM.SetInboundOrigin(ks, false)
	diskMM.ServeExactWorker(poolNames)
	diskMM.SetExactPoolWindow(pw)
	diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
	diskMM.ServeExactTest("t-reord", nil)

	if startupRes, _ := diskMM.GetStartupMocks(); len(startupRes) >= len(pool) {
		t.Fatalf("precondition: expected off-heap worker mocks, got resident=%d total=%d", len(startupRes), len(pool))
	}

	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	for _, tc := range []struct {
		name     string
		sql      string
		wantName string
	}{
		{
			name:     "select_reordered_where_and",
			sql:      "SELECT val FROM orders WHERE status = 'open' AND tenant_id = 10",
			wantName: "reord-sel",
		},
		{
			name:     "insert_reordered_columns_swapped_value_types",
			sql:      "INSERT INTO audit_events (tag, id) VALUES (NULL, 42)",
			wantName: "reord-ins",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mkDiskStoreQueryReq(tc.sql)
			mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, memMM, dc)
			dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, diskMM, dc)
			if mErr != nil || !mOK || mResp == nil || mResp.Payload != tc.wantName {
				t.Fatalf("memory baseline failed: ok=%v resp=%v miss=%s err=%v", mOK, mResp, mMiss, mErr)
			}
			if dErr != nil || !dOK || dResp == nil || dResp.Payload != tc.wantName {
				t.Fatalf("disk mismatch vs memory: ok=%v resp=%v miss=%s err=%v want=%q", dOK, dResp, dMiss, dErr, tc.wantName)
			}
		})
	}
}

// TestMySQLDiskStore_F5_GiantCohortUnusedBeforeUsed verifies that in a giant
// outside-test cohort (>4,096 recordings of one masked shape), after 600 equal
// calls are admitted and marked used, a subsequent changed call sees unused
// off-heap recordings ahead of the 600 used residents -- both reads and writes
// match the in-memory pool identically.
func TestMySQLDiskStore_F5_GiantCohortUnusedBeforeUsed(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const (
		totalGiant = 4200
		usedPrefix = 600
	)
	uuidOf := func(tag string, i int) string {
		h := sha256.Sum256([]byte(fmt.Sprintf("f5-uuid-%s-%d", tag, i)))
		h[6] = (h[6] & 0x0f) | 0x40
		h[8] = (h[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	}

	for _, tc := range []struct {
		name         string
		sqlFmt       string
		recVal       func(tag string, i int) string
		liveVal      string
		wantFirst    string
		markLitNoise bool
		liveAtOffset time.Duration
		stepBySecond bool
	}{
		{
			// Unmarked clock-drifting read hits queryLiteralCands (512 cap):
			// without F5, 600 used residents saturate all 512 slots before any
			// unused off-heap recording is reached, repeating a used mock
			// instead of serving unused g-0600.
			name:   "read_unmarked_clock_after_600_equal",
			sqlFmt: "SELECT val FROM req_clock_audit WHERE run_at = '%s'",
			recVal: func(_ string, i int) string {
				return recBase.Add(time.Duration(i+1) * time.Second).Format(time.RFC3339)
			},
			liveVal:      recBase.Add(24*time.Hour + time.Duration(usedPrefix+1)*time.Second).Format(time.RFC3339),
			wantFirst:    fmt.Sprintf("g-%04d", usedPrefix),
			liveAtOffset: 24*time.Hour + time.Duration(usedPrefix+1)*time.Second,
			stepBySecond: true,
		},
		{
			name:         "read_marked_uuid_after_600_equal",
			sqlFmt:       "SELECT val FROM req_audit WHERE req_id = '%s'",
			recVal:       uuidOf,
			liveVal:      uuidOf("live-read", 999999),
			wantFirst:    fmt.Sprintf("g-%04d", usedPrefix),
			markLitNoise: true,
			liveAtOffset: time.Hour,
		},
		{
			name:         "write_changed_uuid_after_600_equal",
			sqlFmt:       "INSERT INTO req_writes (req_id) VALUES ('%s')",
			recVal:       uuidOf,
			liveVal:      uuidOf("live-write", 999999),
			wantFirst:    fmt.Sprintf("g-%04d", usedPrefix),
			liveAtOffset: time.Hour,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool := make([]*models.Mock, 0, totalGiant)
			for i := 0; i < totalGiant; i++ {
				nm := fmt.Sprintf("g-%04d", i)
				ts := recBase.Add(time.Duration(i+1) * time.Millisecond)
				if tc.stepBySecond {
					ts = recBase.Add(time.Duration(i+1) * time.Second)
				}
				m := mkDiskStoreQueryMock(
					nm, "shop",
					fmt.Sprintf(tc.sqlFmt, tc.recVal(tc.name, i)),
					nm,
					ts,
				)
				if tc.markLitNoise {
					m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": nil}
				}
				pool = append(pool, m)
			}

			pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, recBase.Add(tc.liveAtOffset), pool)
			dc := &wire.DecodeContext{Database: "shop", Username: "app"}

			// Serve 600 equal calls so those 600 recordings are admitted to
			// memory and marked used (> 512 candidate cap).
			for i := 0; i < usedPrefix; i++ {
				req := mkDiskStoreQueryReq(fmt.Sprintf(tc.sqlFmt, tc.recVal(tc.name, i)))
				want := fmt.Sprintf("g-%04d", i)
				mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, pair.memMM, dc)
				if mErr != nil || !mOK || mResp == nil || mResp.Payload != want {
					t.Fatalf("mem equal call %d: want %s got ok=%v resp=%v miss=%s err=%v", i, want, mOK, mResp, mMiss, mErr)
				}
				dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
				if dErr != nil || !dOK || dResp == nil || dResp.Payload != want {
					t.Fatalf("disk equal call %d: want %s got ok=%v resp=%v miss=%s err=%v", i, want, dOK, dResp, dMiss, dErr)
				}
			}

			// Call 601 has a new app-minted value; both memory and disk must
			// pick the first UNUSED recording (g-0600), never repeating one of
			// g-0000..g-0599 and never refusing the write.
			changedReq := mkDiskStoreQueryReq(fmt.Sprintf(tc.sqlFmt, tc.liveVal))
			mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, changedReq, pair.memMM, dc)
			dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, changedReq, pair.diskMM, dc)
			if mErr != nil || !mOK || mResp == nil || mResp.Payload != tc.wantFirst {
				t.Fatalf("memory changed call: want %s got ok=%v resp=%v miss=%s err=%v", tc.wantFirst, mOK, mResp, mMiss, mErr)
			}
			if dErr != nil || !dOK || dResp == nil || dResp.Payload != tc.wantFirst {
				t.Fatalf("disk changed call: want %s (matching memory) got ok=%v resp=%v miss=%s err=%v", tc.wantFirst, dOK, dResp, dMiss, dErr)
			}
		})
	}
}

// TestMySQLDiskStore_F5_EvictedUsedGiantCohortSingleDecode verifies that once
// served giant-cohort mocks have been evicted back off-heap across a test
// boundary, subsequent between-tests queries (1) still match memory on both a
// changed-value unused call and a repeat of an evicted used mock (proving the
// deferred off-heap pass actually executes), and (2) decode at most one full
// cohort pass (<= off-heap count), never decoding the giant cohort twice.
func TestMySQLDiskStore_F5_EvictedUsedGiantCohortSingleDecode(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)

	const totalGiant = 4200
	const usedPrefix = 20

	uuidOf := func(i int) string {
		h := sha256.Sum256([]byte(fmt.Sprintf("evict-queue-%d", i)))
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	}

	const sqlFmt = "SELECT val FROM job_queue_poll WHERE req_id = '%s'"
	pool := make([]*models.Mock, 0, totalGiant)
	for i := 0; i < totalGiant; i++ {
		nm := fmt.Sprintf("g-%04d", i)
		m := mkDiskStoreQueryMock(
			nm, "shop",
			fmt.Sprintf(sqlFmt, uuidOf(i)),
			nm,
			recBase.Add(time.Duration(i+1)*time.Millisecond),
		)
		m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": nil}
		pool = append(pool, m)
	}

	pair := setupMySQLDiskVsMemoryBetweenTestsWithBudget(t, recBase, recBase.Add(time.Hour), 1, pool)
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}

	// Serve 20 equal calls so those 20 recordings are admitted to memory and
	// marked used in the outside ledger.
	for i := 0; i < usedPrefix; i++ {
		req := mkDiskStoreQueryReq(fmt.Sprintf(sqlFmt, uuidOf(i)))
		want := fmt.Sprintf("g-%04d", i)
		mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, pair.memMM, dc)
		if mErr != nil || !mOK || mResp == nil || mResp.Payload != want {
			t.Fatalf("mem equal call %d: want %s got ok=%v resp=%v miss=%s err=%v", i, want, mOK, mResp, mMiss, mErr)
		}
		dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
		if dErr != nil || !dOK || dResp == nil || dResp.Payload != want {
			t.Fatalf("disk equal call %d: want %s got ok=%v resp=%v miss=%s err=%v", i, want, dOK, dResp, dMiss, dErr)
		}
	}

	// Cross a test boundary with budgetBytes=1 so EvictOverBudget evicts every
	// admitted used mock back off-heap while keeping outside-used tracking.
	pair.memMM.ServeExactTest("t2", nil)
	pair.memMM.ServeExactPool("gap2", pair.poolNames)
	pair.diskMM.ServeExactTest("t2", nil)
	pair.diskMM.ServeExactPool("gap2", pair.poolNames)

	if startupRes, _ := pair.diskMM.GetStartupMocks(); len(startupRes) != 0 {
		t.Fatalf("precondition: expected all %d used mocks evicted off-heap, got resident=%d", usedPrefix, len(startupRes))
	}

	// 1) Changed-value call: must pick first unused g-0020 matching memory,
	// with <= totalGiant disk decodes (never 2x).
	changedReq := mkDiskStoreQueryReq(fmt.Sprintf(sqlFmt, uuidOf(999999)))
	mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, changedReq, pair.memMM, dc)
	loadsBeforeChanged := pair.disk.DiskLoads()
	dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, changedReq, pair.diskMM, dc)
	decodesChanged := pair.disk.DiskLoads() - loadsBeforeChanged
	wantUnused := fmt.Sprintf("g-%04d", usedPrefix)
	if mErr != nil || !mOK || mResp == nil || mResp.Payload != wantUnused {
		t.Fatalf("mem changed after eviction: want %s got ok=%v resp=%v miss=%s err=%v", wantUnused, mOK, mResp, mMiss, mErr)
	}
	if dErr != nil || !dOK || dResp == nil || dResp.Payload != wantUnused {
		t.Fatalf("disk changed after eviction: want %s got ok=%v resp=%v miss=%s err=%v", wantUnused, dOK, dResp, dMiss, dErr)
	}
	if decodesChanged > int64(totalGiant) {
		t.Fatalf("changed call decoded %d off-heap mocks (> %d single-pass limit; double decode)", decodesChanged, totalGiant)
	}

	// 2) Repeat an evicted used recording (g-0005, strictly off-heap): must
	// still be reached via the deferred off-heap pass and win exact match
	// (matching memory), again decoding <= totalGiant mocks total.
	repeatReq := mkDiskStoreQueryReq(fmt.Sprintf(sqlFmt, uuidOf(5)))
	mResp, mOK, mMiss, mErr = replayer.MatchForTest(ctx, logger, repeatReq, pair.memMM, dc)
	loadsBeforeRepeat := pair.disk.DiskLoads()
	dResp, dOK, dMiss, dErr = replayer.MatchForTest(ctx, logger, repeatReq, pair.diskMM, dc)
	decodesRepeat := pair.disk.DiskLoads() - loadsBeforeRepeat
	if mErr != nil || !mOK || mResp == nil || mResp.Payload != "g-0005" {
		t.Fatalf("mem repeat evicted used g-0005: want g-0005 got ok=%v resp=%v miss=%s err=%v", mOK, mResp, mMiss, mErr)
	}
	if dErr != nil || !dOK || dResp == nil || dResp.Payload != "g-0005" {
		t.Fatalf("disk repeat evicted used g-0005: want g-0005 (via deferred off-heap pass) got ok=%v resp=%v miss=%s err=%v", dOK, dResp, dMiss, dErr)
	}
	if decodesRepeat > int64(totalGiant) {
		t.Fatalf("repeat call decoded %d off-heap mocks (> %d single-pass limit; double decode)", decodesRepeat, totalGiant)
	}
}
