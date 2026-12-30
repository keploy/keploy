package replayer_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_StartMem_12Conns300CallsBoundedDecodes reproduces the startmem-
// stress shape (12 concurrent connections x 25 calls = 300 app-start reads
// before test 1, each with a brand-new request ID and another day, over 1,000
// app-start recordings) and verifies:
//   - all 300/300 calls are answered accurately,
//   - recorded JSON body decodes stay tightly bounded (count <= numStartRecs + small constant,
//     never O(calls * numStartRecs)),
//   - no unbounded per-call map growth and zero races under -race.
func TestMySQL_StartMem_12Conns300CallsBoundedDecodes(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	}

	const numStartRecs = 1000
	const numConns = 12
	const callsPerConn = 25
	const totalCalls = numConns * callsPerConn

	const execSQL = "SELECT cfg_val FROM app_settings WHERE svc = ? AND created_before = ? AND req_id = ?"
	const queryFmt = "SELECT cfg_val FROM app_settings WHERE svc = '%s' AND created_before = '%s' AND req_id = '%s'"

	for _, isExec := range []bool{true, false} {
		mode := "com_query"
		if isExec {
			mode = "com_stmt_execute"
		}
		t.Run(mode, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, numStartRecs)
			poolNames := make([]string, 0, numStartRecs)
			for i := 0; i < numStartRecs; i++ {
				svc := fmt.Sprintf("svc-%02d", i%12)
				recUUID := r11UUID(9800000 + i)
				at := t0.Add(time.Duration(i) * time.Millisecond)
				var m *models.Mock
				if isExec {
					m = mkCountedSelectExecMock(fmt.Sprintf("start-%04d", i), execSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: svc},
						{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
						{Type: uint16(mysql.FieldTypeVarString), Value: recUUID},
					}, "cfg-"+svc, at, int64(i+1))
				} else {
					q := fmt.Sprintf(queryFmt, svc, "2026-12-29", recUUID)
					m = mkCountedSelectQueryMock(fmt.Sprintf("start-%04d", i), q, "cfg-"+svc, at, int64(i+1))
				}
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = false
				mocks = append(mocks, m)
				poolNames = append(poolNames, m.Name)
			}

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 16<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 16<<20, poolNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.StageExactBackground("")
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, liveNow)
			mm.ServeExactPool("startup", poolNames)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			beforeDecodes := replayer.MySQLRecBodyDecodeCountForTest()
			start := time.Now()
			var okCount atomic.Int64
			var wg sync.WaitGroup
			for c := 0; c < numConns; c++ {
				c := c
				wg.Add(1)
				go func() {
					defer wg.Done()
					svc := fmt.Sprintf("svc-%02d", c)
					wantRow := "cfg-" + svc
					for j := 0; j < callsPerConn; j++ {
						liveUUID := r11UUID(9900000 + c*100 + j)
						var (
							resp *mysql.Response
							ok   bool
							miss string
							err  error
						)
						if isExec {
							req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeVarString), Value: svc},
								{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-30"},
								{Type: uint16(mysql.FieldTypeVarString), Value: liveUUID},
							})
							dc.Database = "shop"
							resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						} else {
							q := fmt.Sprintf(queryFmt, svc, "2026-12-30", liveUUID)
							req := mysql.Request{PacketBundle: mysql.PacketBundle{
								Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
								Message: &mysql.QueryPacket{Query: q},
							}}
							resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, &wire.DecodeContext{Database: "shop"})
						}
						if err != nil || !ok || resp == nil || firstRowString(resp) != wantRow {
							t.Errorf("conn=%d call=%d: want %q, got ok=%v row=%q err=%v miss=%s", c, j, wantRow, ok, firstRowString(resp), err, miss)
							return
						}
						okCount.Add(1)
					}
				}()
			}
			wg.Wait()
			elapsed := time.Since(start)
			decodes := replayer.MySQLRecBodyDecodeCountForTest() - beforeDecodes
			t.Logf("startmem %s: %d/%d ok in %v, recBodyDecodes=%d (recs=%d)", mode, okCount.Load(), totalCalls, elapsed, decodes, numStartRecs)
			if okCount.Load() != totalCalls {
				t.Fatalf("want %d/%d ok, got %d", totalCalls, totalCalls, okCount.Load())
			}
			// Must stay well below recordings + small constant (never O(calls * recs)).
			if maxDecodes := int64(numStartRecs + 64); decodes > maxDecodes {
				t.Fatalf("recBodyDecodes=%d exceeded bound %d (unbounded per-call decode regression)", decodes, maxDecodes)
			}
		})
	}
}

// TestMySQL_StartID_12CallersReadAndBareWrite verifies app-start multi-caller
// replay with 12 concurrent callers before the first test, each with a brand-new
// UUID (as a SQL parameter/literal AND inside a leading/trailing SQL comment
// /* req=<uuid> */), across 12 distinct customers with exact response body
// compared, for BOTH reads (SELECT) and bare-receipt writes (INSERT), in both
// COM_QUERY and COM_STMT_EXECUTE.
func TestMySQL_StartID_12CallersReadAndBareWrite(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Minute) // same day
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	}

	const numCallers = 12
	const readExecSQL = "SELECT cfg_val FROM start_cfg WHERE svc = ? AND req_id = ?"
	const readQueryFmt = "/* req=%s */ SELECT cfg_val FROM start_cfg WHERE svc = '%s' AND req_id = '%s'"
	const writeExecSQL = "INSERT INTO start_boot (svc, req_id) VALUES (?, ?)"
	const writeQueryFmt = "/* req=%s */ INSERT INTO start_boot (svc, req_id) VALUES ('%s', '%s')"

	for _, isExec := range []bool{false, true} {
		mode := "com_query"
		if isExec {
			mode = "com_stmt_execute"
		}
		t.Run(mode, func(t *testing.T) {
			var mocks []*models.Mock
			var poolNames []string
			var ord int64 = 1
			for i := 0; i < numCallers; i++ {
				svc := fmt.Sprintf("cust-%02d", i)
				recU := r11UUID(9700000 + i)
				at := t0.Add(time.Duration(i*10) * time.Millisecond)

				var rm, wm *models.Mock
				if isExec {
					rm = mkCountedSelectExecMock(fmt.Sprintf("r-%02d", i), readExecSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: svc},
						{Type: uint16(mysql.FieldTypeVarString), Value: recU},
					}, "val-"+svc, at, ord)
					ord++
					wm = mkBareOKExecWriteMock(fmt.Sprintf("w-%02d", i), writeExecSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: svc},
						{Type: uint16(mysql.FieldTypeVarString), Value: recU},
					}, at.Add(time.Millisecond), ord)
					ord++
				} else {
					rm = mkCountedSelectQueryMock(fmt.Sprintf("r-%02d", i), fmt.Sprintf(readQueryFmt, recU, svc, recU), "val-"+svc, at, ord)
					ord++
					wm = mkPauseQueryMock(fmt.Sprintf("w-%02d", i), fmt.Sprintf(writeQueryFmt, recU, svc, recU), 0, 1, 0x0002, at.Add(time.Millisecond), nil)
					wm.TestModeInfo.SortOrder = ord
					ord++
				}
				for _, m := range []*models.Mock{rm, wm} {
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					mocks = append(mocks, m)
					poolNames = append(poolNames, m.Name)
				}
			}

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 1<<20, poolNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.StageExactBackground("")
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, liveNow)
			mm.ServeExactPool("startup", poolNames)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			var wg sync.WaitGroup
			for c := 0; c < numCallers; c++ {
				c := c
				wg.Add(1)
				go func() {
					defer wg.Done()
					svc := fmt.Sprintf("cust-%02d", c)
					wantBody := "val-" + svc
					liveU := r11UUID(9750000 + c)

					// 1. Read with new UUID + SQL comment: exact body must match own customer.
					var rResp *mysql.Response
					var rOK bool
					var rMiss string
					var rErr error
					if isExec {
						req, dc := mkMySQLExecLive(1, readExecSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: svc},
							{Type: uint16(mysql.FieldTypeVarString), Value: liveU},
						})
						dc.Database = "shop"
						rResp, rOK, rMiss, rErr = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					} else {
						req := mysql.Request{PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: fmt.Sprintf(readQueryFmt, liveU, svc, liveU)},
						}}
						rResp, rOK, rMiss, rErr = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, &wire.DecodeContext{Database: "shop"})
					}
					if rErr != nil || !rOK || rResp == nil || firstRowString(rResp) != wantBody {
						t.Errorf("startid read caller=%d (%s): want %q, got ok=%v row=%q err=%v miss=%s", c, svc, wantBody, rOK, firstRowString(rResp), rErr, rMiss)
						return
					}

					// 2. Bare-receipt write with new UUID + SQL comment: must confirm.
					var wResp *mysql.Response
					var wOK bool
					var wMiss string
					var wErr error
					if isExec {
						req, dc := mkMySQLExecLive(2, writeExecSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: svc},
							{Type: uint16(mysql.FieldTypeVarString), Value: liveU},
						})
						dc.Database = "shop"
						wResp, wOK, wMiss, wErr = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					} else {
						req := mysql.Request{PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: fmt.Sprintf(writeQueryFmt, liveU, svc, liveU)},
						}}
						wResp, wOK, wMiss, wErr = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, &wire.DecodeContext{Database: "shop"})
					}
					if wErr != nil || !wOK || wResp == nil {
						t.Errorf("startid bare-write caller=%d (%s): want confirmed, got ok=%v resp=%v err=%v miss=%s", c, svc, wOK, wResp, wErr, wMiss)
						return
					}
				}()
			}
			wg.Wait()
		})
	}
}

// TestMySQL_StartMem_MultiTenantJSONAndCompositeNeverDropped verifies that
// appStartProbeCap never truncates multi-tenant app-start reads whose changing
// slot holds a nested JSON payload or composite tenant+UUID string (50 tenants,
// querying tenant #45 beyond the 16-entry probe cap).
func TestMySQL_StartMem_MultiTenantJSONAndCompositeNeverDropped(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	}

	setupStartMemDiskEnv := func(t *testing.T, mocks []*models.Mock, wins []models.TestWindow, base, now time.Time) *proxy.MockManager {
		t.Helper()
		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			poolNames = append(poolNames, m.Name)
		}
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 16<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 16<<20, poolNames, false, base, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SeedRecordedWindows(wins)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.StageExactBackground("")
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, now)
		mm.ServeExactPool("p0", poolNames)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	const nTenants = 50
	t.Run("nested_json_50_tenants", func(t *testing.T) {
		const sqlText = "SELECT cfg FROM start_json_tenants WHERE payload = ? AND run_day = ?"
		mocks := make([]*models.Mock, 0, nTenants)
		for i := 0; i < nTenants; i++ {
			payload := fmt.Sprintf(`{"filter":{"tenant":"t-%03d"}}`, i)
			m := mkCountedSelectExecMock(fmt.Sprintf("sj-%03d", i), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: payload},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
			}, fmt.Sprintf("row-t-%03d", i), t0.Add(time.Duration(i)*time.Millisecond), int64(i+1))
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			mocks = append(mocks, m)
		}
		mm := setupStartMemDiskEnv(t, mocks, windows, t0, liveNow)
		livePayload := `{"filter":{"tenant":"t-045"}}`
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: livePayload},
			{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-30"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil || firstRowString(resp) != "row-t-045" {
			t.Fatalf("nested JSON tenant #45 at app start: want row-t-045, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
		}
	})

	t.Run("composite_tenant_uuid_50_tenants", func(t *testing.T) {
		const sqlText = "SELECT cfg FROM start_comp_tenants WHERE tag = ?"
		mocks := make([]*models.Mock, 0, nTenants)
		for i := 0; i < nTenants; i++ {
			tag := fmt.Sprintf("t-%03d:2026-12-29", i)
			m := mkCountedSelectExecMock(fmt.Sprintf("sc-%03d", i), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tag},
			}, fmt.Sprintf("row-t-%03d", i), t0.Add(time.Duration(i)*time.Millisecond), int64(i+1))
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			mocks = append(mocks, m)
		}
		mm := setupStartMemDiskEnv(t, mocks, windows, t0, liveNow)
		liveTag := "t-045:2026-12-30"
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: liveTag},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil || firstRowString(resp) != "row-t-045" {
			t.Fatalf("composite tenant #45 at app start: want row-t-045, got ok=%v row=%q err=%v miss=%s", ok, firstRowString(resp), err, miss)
		}
	})
}
