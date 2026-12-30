package replayer_test

import (
	"context"
	"fmt"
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

// TestMySQL_Commit5_Rule6_CompoundExemptions verifies the shared Rule 6 rest
// exemptions across open tests, pauses, and app start for both COM_QUERY and
// COM_STMT_EXECUTE:
//   - <epoch-ms>-<uuid> (moving millis beside UUID) -> served
//   - uploads/2026/12/29/<uuid> -> uploads/2026/12/30/<uuid> (moving date) -> served
//   - host:api-<hash>-<suffix> pid:<n> (moving pod suffix + <=4-digit pid) -> served
//   - host1-<uuid> -> ci-7-<uuid> (single rest across shape) -> served
//   - cust-a:<uuid>, cust-a:<uuid>, cust-b:<uuid> (with cust-a in earlier test) -> live cust-c:<uuid> refused
func TestMySQL_Commit5_Rule6_CompoundExemptions(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
	}

	u1 := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	u2 := "a81bc81b-dead-4e5d-abff-90865d1e13b1"
	u3 := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	u4 := "550e8400-e29b-41d4-a716-446655440000"
	u5 := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"

	ms1 := t0.Add(11 * time.Second).UnixMilli()
	ms2 := liveNow.Add(11 * time.Second).UnixMilli()

	const execSQL = "INSERT INTO uploads_r39 (obj_key, kind) VALUES (?, ?)"
	const queryFmt = "INSERT INTO uploads_r39 (obj_key, kind) VALUES ('%s', '%s')"

	mkWrite := func(name string, isExec bool, val, kind string, at time.Time, ord int64, perTest, marked bool) *models.Mock {
		var m *models.Mock
		if isExec {
			m = mkBareOKExecWriteMock(name, execSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: val},
				{Type: uint16(mysql.FieldTypeVarString), Value: kind},
			}, at, ord)
			if marked {
				m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
			}
		} else {
			m = mkPauseQueryMock(name, fmt.Sprintf(queryFmt, val, kind), 0, 1, 0x0002, at, nil)
			m.TestModeInfo.SortOrder = ord
			if marked {
				m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			}
		}
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = perTest
		return m
	}

	mkLive := func(isExec bool, val, kind string) (mysql.Request, *wire.DecodeContext) {
		if isExec {
			req, dc := mkMySQLExecLive(1, execSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: val},
				{Type: uint16(mysql.FieldTypeVarString), Value: kind},
			})
			dc.Database = "shop"
			return req, dc
		}
		req := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: fmt.Sprintf(queryFmt, val, kind)},
		}}
		return req, &wire.DecodeContext{Database: "shop"}
	}

	cases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "millis_uuid",
			rec:  fmt.Sprintf("%d-%s", ms1, u1),
			live: fmt.Sprintf("%d-%s", ms2, u2),
		},
		{
			name: "dated_upload_path_uuid",
			rec:  "uploads/2026/12/29/" + u1,
			live: "uploads/2026/12/30/" + u2,
		},
		{
			name: "host_pod_pid",
			rec:  "host:api-7d8f9a1b2c-x4k9p pid:412",
			live: "host:api-9a1c3e5f70-m2n8q pid:899",
		},
		{
			name: "hostone_single_rest_uuid",
			rec:  "host1-" + u1,
			live: "ci-7-" + u2,
		},
	}

	strict := replayer.StrictEngineForTest()

	for _, isExec := range []bool{false, true} {
		mode := "com_query"
		if isExec {
			mode = "com_stmt_execute"
		}
		for _, tc := range cases {
			for _, phase := range []string{"open_test", "pause", "app_start"} {
				t.Run(tc.name+"_"+phase+"_"+mode, func(t *testing.T) {
					var m *models.Mock
					switch phase {
					case "open_test":
						m = mkWrite("m1", isExec, tc.rec, "k1", windows[0].Start.Add(time.Second), 1, true, true)
					case "pause":
						m = mkWrite("m1", isExec, tc.rec, "k1", windows[0].End.Add(2*time.Second), 1, false, true)
					case "app_start":
						m = mkWrite("m1", isExec, tc.rec, "k1", t0.Add(2*time.Second), 1, false, true)
					}

					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(16 << 20)
					disk.SetSortByReqTime()
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add: %v", err)
					}
					if err := disk.Flush(); err != nil {
						t.Fatalf("disk.Flush: %v", err)
					}
					disk.Finalize()

					var poolNames []string
					if phase != "open_test" {
						poolNames = []string{m.Name}
					}
					pw, err := proxy.NewExactPoolWindow(disk, 256<<10, poolNames, false, t0, zap.NewNop())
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
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)

					switch phase {
					case "open_test":
						mm.SetMocksWithWindow([]*models.Mock{m}, nil, windows[0].Start, windows[0].End)
						mm.ServeExactTest("T1", []*models.Mock{m})
					case "pause":
						mm.StageExactBackground("")
						mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, liveNow)
						mm.ServeExactTest("T1", nil)
						mm.ReleaseExactTest("T1", windows[0].End)
						mm.ServeExactPool("p1", poolNames)
					case "app_start":
						mm.StageExactBackground("")
						mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, liveNow)
						mm.ServeExactPool("start", poolNames)
					}

					req, dc := mkLive(isExec, tc.live, "k1")
					resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s/%s/%s: want served, got ok=%v resp=%v err=%v miss=%s", tc.name, phase, mode, ok, resp, err, miss)
					}
				})
			}
		}

		// Negative: 2+ repeating customer rests with earlier-test presence -> new 3rd customer rest refused.
		t.Run("compound_multi_customer_rest_refused_"+mode, func(t *testing.T) {
			t1Mocks := []*models.Mock{
				mkWrite("t1-a", isExec, "cust-a:"+u1, "k1", windows[0].Start.Add(time.Second), 1, true, true),
			}
			t2Mocks := []*models.Mock{
				mkWrite("t2-a1", isExec, "cust-a:"+u2, "k1", windows[1].Start.Add(time.Second), 2, true, true),
				mkWrite("t2-a2", isExec, "cust-a:"+u3, "k1", windows[1].Start.Add(2*time.Second), 3, true, true),
				mkWrite("t2-b1", isExec, "cust-b:"+u4, "k1", windows[1].Start.Add(3*time.Second), 4, true, true),
			}
			all := append(append([]*models.Mock{}, t1Mocks...), t2Mocks...)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range all {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
			mm.SetMocksWithWindow(t2Mocks, nil, windows[1].Start, windows[1].End)
			mm.ServeExactTest("T2", t2Mocks)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			reqC, dcC := mkLive(isExec, "cust-c:"+u5, "k1")
			if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqC, mm, dcC, strict); err != nil || ok || resp != nil {
				t.Fatalf("compound cust-c:<uuid> must REFUSE, got ok=%v resp=%v err=%v", ok, resp, err)
			}
		})
	}
}

// TestMySQL_Commit5_OpenTest_Final1115And1123 verifies the open-test
// learned-mark and unmarked-unclear rules for MySQL across both
// marked and unmarked places:
//   - ordtwice-: app writes its own new order number twice in one test -> served
//   - ordreuse-: T1 creates ORD-1, T2 receives ORD-1 in inbound URL -> T1 served, T2 only counterpart
//   - ordbatchn-: live N1, N1, N2, N2 on recorded ORD-1, ORD-1, ORD-2, ORD-2 -> exact answers 1, 2, 3, 4 in recorded order (both single-stmt and order+line)
//   - custreq-: customer from inbound URL (1 recording per customer) -> unrecorded C refused
//   - three customer forms (cust-a/b/c, cust-24567, cust-20261230-00017): A,A,B in T2 + A in T1 -> live C refused (marked AND unmarked)
//   - ownsess-: T1 1 write S1, T2 2 writes S2 -> live new UUID/ULID/hex served (marked AND unmarked)
func TestMySQL_Commit5_OpenTest_Final1115And1123(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
	}
	strict := replayer.StrictEngineForTest()

	setupOpenTest := func(t *testing.T, allMocks, openMocks []*models.Mock, openTest string, win models.TestWindow, ks *dynamicval.KnownSet) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range allMocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
		mm.SetMocksWithWindow(openMocks, nil, win.Start, win.End)
		mm.ServeExactTest(openTest, openMocks)
		if ks == nil {
			ks = dynamicval.NewKnownSet()
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// 1. ordtwice-: one app-made order number written twice in T1 (and another twice in T2).
	for _, marked := range []bool{false, true} {
		label := "ordtwice_unmarked"
		if marked {
			label = "ordtwice_marked"
		}
		t.Run(label, func(t *testing.T) {
			const sqlText = "INSERT INTO order_events (order_no, step) VALUES (?, ?)"
			mk := func(name, ordNo, step string, okID uint64, at time.Time, sortOrd int64) *models.Mock {
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: ordNo},
					{Type: uint16(mysql.FieldTypeVarString), Value: step},
				}, at, sortOrd)
				m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = okID
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
				}
				return m
			}
			t1 := []*models.Mock{
				mk("t1-1", "ORD-20261230-0001", "created", 101, windows[0].Start.Add(time.Second), 1),
				mk("t1-2", "ORD-20261230-0001", "confirmed", 102, windows[0].Start.Add(2*time.Second), 2),
			}
			t2 := []*models.Mock{
				mk("t2-1", "ORD-20261230-0002", "created", 201, windows[1].Start.Add(time.Second), 3),
				mk("t2-2", "ORD-20261230-0002", "confirmed", 202, windows[1].Start.Add(2*time.Second), 4),
			}
			mm := setupOpenTest(t, append(append([]*models.Mock{}, t1...), t2...), t1, "T1", windows[0], nil)
			for i, step := range []string{"created", "confirmed"} {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "ORD-20261230-9901"},
					{Type: uint16(mysql.FieldTypeVarString), Value: step},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
				wantID := uint64(101 + i)
				if err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).LastInsertID != wantID {
					t.Fatalf("step %s: want LastInsertID=%d, got ok=%v resp=%v err=%v miss=%s", step, wantID, ok, resp, err, miss)
				}
			}
		})
	}

	// 2. ordbatchn-: live N1, N1, N2, N2 on recorded ORD-1, ORD-1, ORD-2, ORD-2
	//    returns exact answers 1, 2, 3, 4 in recorded order (both single-stmt and order+line).
	for _, marked := range []bool{false, true} {
		suffix := "unmarked"
		if marked {
			suffix = "marked"
		}
		t.Run("ordbatchn_single_stmt_recorded_order_"+suffix, func(t *testing.T) {
			const sqlText = "SELECT line_body FROM order_batch WHERE order_no = ? AND tag = ?"
			mkSel := func(name, ordNo, body string, at time.Time, sortOrd int64) *models.Mock {
				m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: ordNo},
					{Type: uint16(mysql.FieldTypeVarString), Value: "line"},
				}, body, at, sortOrd)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
				}
				return m
			}
			t1 := []*models.Mock{
				mkSel("t1-1", "ORD-20261230-0011", "ans-1", windows[0].Start.Add(1*time.Second), 1),
				mkSel("t1-2", "ORD-20261230-0011", "ans-2", windows[0].Start.Add(2*time.Second), 2),
				mkSel("t1-3", "ORD-20261230-0012", "ans-3", windows[0].Start.Add(3*time.Second), 3),
				mkSel("t1-4", "ORD-20261230-0012", "ans-4", windows[0].Start.Add(4*time.Second), 4),
			}
			t2 := []*models.Mock{
				mkSel("t2-1", "ORD-20261230-0021", "ans-t2", windows[1].Start.Add(1*time.Second), 5),
			}
			mm := setupOpenTest(t, append(append([]*models.Mock{}, t1...), t2...), t1, "T1", windows[0], nil)

			liveCalls := []struct {
				ordNo string
				want  string
			}{
				{"ORD-20261230-8001", "ans-1"},
				{"ORD-20261230-8001", "ans-2"},
				{"ORD-20261230-8002", "ans-3"},
				{"ORD-20261230-8002", "ans-4"},
			}
			for i, lc := range liveCalls {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: lc.ordNo},
					{Type: uint16(mysql.FieldTypeVarString), Value: "line"},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
				if err != nil || !ok || resp == nil || firstRowString(resp) != lc.want {
					t.Fatalf("call %d (%s): want %q, got ok=%v row=%q err=%v miss=%s", i+1, lc.ordNo, lc.want, ok, firstRowString(resp), err, miss)
				}
			}
		})

		t.Run("ordbatchn_order_then_line_recorded_order_"+suffix, func(t *testing.T) {
			const orderSQL = "INSERT INTO orders_b (order_no, kind) VALUES (?, ?)"
			const lineSQL = "INSERT INTO order_lines_b (order_no, sku) VALUES (?, ?)"
			mkW := func(name, sqlText, ordNo, second string, id uint64, at time.Time, sortOrd int64) *models.Mock {
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: ordNo},
					{Type: uint16(mysql.FieldTypeVarString), Value: second},
				}, at, sortOrd)
				m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = id
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
				}
				return m
			}
			t1 := []*models.Mock{
				mkW("t1-o1", orderSQL, "ORD-20261230-0101", "std", 1, windows[0].Start.Add(1*time.Second), 1),
				mkW("t1-l1", lineSQL, "ORD-20261230-0101", "sku-a", 2, windows[0].Start.Add(2*time.Second), 2),
				mkW("t1-o2", orderSQL, "ORD-20261230-0102", "std", 3, windows[0].Start.Add(3*time.Second), 3),
				mkW("t1-l2", lineSQL, "ORD-20261230-0102", "sku-a", 4, windows[0].Start.Add(4*time.Second), 4),
			}
			mm := setupOpenTest(t, t1, t1, "T1", windows[0], nil)

			steps := []struct {
				sqlText string
				ordNo   string
				second  string
				wantID  uint64
			}{
				{orderSQL, "ORD-20261230-7001", "std", 1},
				{lineSQL, "ORD-20261230-7001", "sku-a", 2},
				{orderSQL, "ORD-20261230-7002", "std", 3},
				{lineSQL, "ORD-20261230-7002", "sku-a", 4},
			}
			for i, st := range steps {
				req, dc := mkMySQLExecLive(uint32(i+1), st.sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: st.ordNo},
					{Type: uint16(mysql.FieldTypeVarString), Value: st.second},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
				if err != nil || !ok || resp == nil || resp.Message.(*mysql.OKPacket).LastInsertID != st.wantID {
					t.Fatalf("step %d: want id=%d, got ok=%v resp=%v err=%v miss=%s", i+1, st.wantID, ok, resp, err, miss)
				}
			}
		})
	}

	// 3. custreq- (Step 1 origin): customer from inbound URL (1 recording per customer) -> unrecorded C refused.
	for _, marked := range []bool{false, true} {
		label := "custreq_inbound_url_unmarked"
		if marked {
			label = "custreq_inbound_url_marked"
		}
		t.Run(label, func(t *testing.T) {
			const sqlText = "SELECT name FROM customers_req WHERE cust_code = ? AND scope = ?"
			mkSel := func(name, cust, body string, at time.Time, sortOrd int64) *models.Mock {
				m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: cust},
					{Type: uint16(mysql.FieldTypeVarString), Value: "profile"},
				}, body, at, sortOrd)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
				}
				return m
			}
			t1 := []*models.Mock{
				mkSel("t1-a", "cust-24567", "row-a", windows[0].Start.Add(time.Second), 1),
			}
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("cust-24567")
			ks.AddInboundPair("cust-24567", "cust-24567")
			mm := setupOpenTest(t, t1, t1, "T1", windows[0], ks)

			reqC, dcC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-66666"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "profile"},
			})
			dcC.Database = "shop"
			if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqC, mm, dcC, strict); err != nil || ok || resp != nil {
				t.Fatalf("custreq unrecorded cust-66666 must REFUSE, got ok=%v row=%q err=%v", ok, firstRowString(resp), err)
			}
		})
	}

	// 4. Three customer forms (cust-a/b/c, cust-24567, cust-20261230-00017)
	//    App-held A, A, B in T2 with A in earlier T1 -> live C refused (marked AND unmarked).
	for _, form := range []struct {
		name string
		a    string
		b    string
		c    string
	}{
		{"cust_abc", "cust-a", "cust-b", "cust-c"},
		{"cust_digits", "cust-24567", "cust-88888", "cust-66666"},
		{"cust_date_seq", "cust-20261230-00017", "cust-20261230-00018", "cust-20261230-00019"},
	} {
		for _, marked := range []bool{false, true} {
			suffix := "unmarked"
			if marked {
				suffix = "marked"
			}
			t.Run("three_forms_"+form.name+"_"+suffix, func(t *testing.T) {
				const sqlText = "SELECT tier FROM cust_forms_r39 WHERE cust_id = ? AND kind = ?"
				mkSel := func(name, cust, kind, body string, at time.Time, sortOrd int64) *models.Mock {
					m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: cust},
						{Type: uint16(mysql.FieldTypeVarString), Value: kind},
					}, body, at, sortOrd)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = true
					if marked {
						m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
					}
					return m
				}
				t1 := []*models.Mock{
					mkSel("t1-a", form.a, "ord-0", "row-t1-a", windows[0].Start.Add(time.Second), 1),
				}
				t2 := []*models.Mock{
					mkSel("t2-a1", form.a, "ord-1", "row-t2-a1", windows[1].Start.Add(1*time.Second), 2),
					mkSel("t2-a2", form.a, "ord-2", "row-t2-a2", windows[1].Start.Add(2*time.Second), 3),
					mkSel("t2-b1", form.b, "ord-3", "row-t2-b1", windows[1].Start.Add(3*time.Second), 4),
				}
				mm := setupOpenTest(t, append(append([]*models.Mock{}, t1...), t2...), t2, "T2", windows[1], nil)

				reqC, dcC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: form.c},
					{Type: uint16(mysql.FieldTypeVarString), Value: "ord-1"},
				})
				dcC.Database = "shop"
				if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqC, mm, dcC, strict); err != nil || ok || resp != nil {
					t.Fatalf("%s (%s): live C=%q must REFUSE, got ok=%v row=%q err=%v", form.name, suffix, form.c, ok, firstRowString(resp), err)
				}
			})
		}
	}

	// 5. ownsess-: T1 1 write S1, T2 2 writes S2 -> live new UUID/ULID/hex served.
	for _, marked := range []bool{false, true} {
		suffix := "unmarked"
		if marked {
			suffix = "marked"
		}
		t.Run("ownsess_new_uuid_served_"+suffix, func(t *testing.T) {
			const sqlText = "INSERT INTO sessions_own (sess_key, session_id) VALUES (?, ?)"
			mkW := func(name, sk, sid string, at time.Time, sortOrd int64) *models.Mock {
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: sk},
					{Type: uint16(mysql.FieldTypeVarString), Value: sid},
				}, at, sortOrd)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.1.value": {}}
				}
				return m
			}
			s1 := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
			s2 := "a81bc81b-dead-4e5d-abff-90865d1e13b1"
			sNew := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
			t1 := []*models.Mock{mkW("t1-s1", "session::1001", s1, windows[0].Start.Add(time.Second), 1)}
			t2 := []*models.Mock{
				mkW("t2-s2a", "session::1002", s2, windows[1].Start.Add(1*time.Second), 2),
				mkW("t2-s2b", "session::1002", s2, windows[1].Start.Add(2*time.Second), 3),
			}
			mm := setupOpenTest(t, append(append([]*models.Mock{}, t1...), t2...), t2, "T2", windows[1], nil)
			for i := 0; i < 2; i++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "session::1002"},
					{Type: uint16(mysql.FieldTypeVarString), Value: sNew},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
				if err != nil || !ok || resp == nil {
					t.Fatalf("ownsess call %d (%s): want served, got ok=%v resp=%v err=%v miss=%s", i+1, suffix, ok, resp, err, miss)
				}
			}
		})
	}

	// 6. ordreuse-: T1 creates ORD-1 (not inbound), T2 receives
	//    ORD-1 in its inbound URL and writes ORD-1. T1 with new ORD-9001 -> SERVED;
	//    T2 with ORD-9001 as counterpart of ORD-1 -> SERVED, wrong ORD-8888 -> REFUSED.
	t.Run("ordreuse_t1_create_t2_url_counterpart", func(t *testing.T) {
		const sqlText = "INSERT INTO order_flow (order_no, stage) VALUES (?, ?)"
		mkW := func(name, ordNo, stage string, id uint64, at time.Time, sortOrd int64) *models.Mock {
			m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: ordNo},
				{Type: uint16(mysql.FieldTypeVarString), Value: stage},
			}, at, sortOrd)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = id
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
			return m
		}
		t1 := []*models.Mock{
			mkW("t1-create", "ORD-20261230-0001", "created", 11, windows[0].Start.Add(time.Second), 1),
		}
		t2 := []*models.Mock{
			mkW("t2-pay", "ORD-20261230-0001", "paid", 22, windows[1].Start.Add(time.Second), 2),
		}
		all := append(append([]*models.Mock{}, t1...), t2...)

		// T1: creates new order number (not inbound) -> SERVED.
		mm1 := setupOpenTest(t, all, t1, "T1", windows[0], nil)
		req1, dc1 := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "ORD-20261230-9001"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "created"},
		})
		dc1.Database = "shop"
		if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req1, mm1, dc1, strict); err != nil || !ok || resp == nil {
			t.Fatalf("ordreuse T1 create must serve, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// T2: ORD-20261230-0001 came in via inbound URL with live counterpart ORD-20261230-9001.
		ks2 := dynamicval.NewKnownSet()
		ks2.AddInbound("ORD-20261230-0001")
		ks2.AddInboundPair("ORD-20261230-0001", "ORD-20261230-9001")
		mm2 := setupOpenTest(t, all, t2, "T2", windows[1], ks2)

		// Wrong order number -> REFUSED.
		reqWrong, dcWrong := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "ORD-20261230-8888"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
		})
		dcWrong.Database = "shop"
		if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqWrong, mm2, dcWrong, strict); err != nil || ok || resp != nil {
			t.Fatalf("ordreuse T2 wrong order must REFUSE, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Counterpart order number -> SERVED.
		reqGood, dcGood := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "ORD-20261230-9001"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
		})
		dcGood.Database = "shop"
		if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqGood, mm2, dcGood, strict); err != nil || !ok || resp == nil {
			t.Fatalf("ordreuse T2 counterpart must serve, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	// 7. ordtwicep- (pause Step 2): one new order number per pause
	//    written twice -> SERVED (each order only in 1 pause); customer appearing
	//    in 2+ different pauses -> unrecorded C REFUSED.
	t.Run("ordtwicep_pause_single_pause_served_cross_pause_customer_refused", func(t *testing.T) {
		const sqlText = "INSERT INTO pause_orders (ord_no, step) VALUES (?, ?)"
		mkP := func(name, val, step string, at time.Time, sortOrd int64) *models.Mock {
			m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: val},
				{Type: uint16(mysql.FieldTypeVarString), Value: step},
			}, at, sortOrd)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = false
			return m
		}
		// Subcase A: pause 1 writes ORD-P1 twice, pause 2 writes ORD-P2 twice.
		// Live pause 1 writes brand-new ORD-LIVE-1 twice -> SERVED!
		p1At := windows[0].End.Add(2 * time.Second)
		p2At := windows[1].End.Add(2 * time.Second)
		ordMocks := []*models.Mock{
			mkP("p1-1", "ORD-20261230-0101", "created", p1At, 1),
			mkP("p1-2", "ORD-20261230-0101", "confirmed", p1At.Add(10*time.Millisecond), 2),
			mkP("p2-1", "ORD-20261230-0202", "created", p2At, 3),
			mkP("p2-2", "ORD-20261230-0202", "confirmed", p2At.Add(10*time.Millisecond), 4),
		}
		poolNames := []string{"p1-1", "p1-2", "p2-1", "p2-2"}
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range ordMocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 256<<10, poolNames, false, t0, zap.NewNop())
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
		mm.SetMocksWithWindow(nil, ordMocks, models.BaseTime, liveNow)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactPool("p1", poolNames)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		for _, step := range []string{"created", "confirmed"} {
			req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "ORD-20261230-9901"},
				{Type: uint16(mysql.FieldTypeVarString), Value: step},
			})
			dc.Database = "shop"
			if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict); err != nil || !ok || resp == nil {
				t.Fatalf("ordtwicep pause 1 (%s) must confirm, got ok=%v err=%v miss=%s", step, ok, err, miss)
			}
		}
	})

	// 8. Case D: two own recordings with distinct inbound
	//    pairs (cust-a->cust-b, cust-x->cust-y). Live cust-y must skip cust-a
	//    (which refuses via Step 1) and get cust-x's own recording (NEVER
	//    cust-a's); live cust-b gets cust-a's own recording; live cust-z is
	//    refused - both unmarked and learned-marked.
	for _, marked := range []bool{false, true} {
		suffix := "unmarked"
		if marked {
			suffix = "marked"
		}
		t.Run("case_d_two_inbound_pairs_skip_non_matching_candidate_"+suffix, func(t *testing.T) {
			const sqlText = "SELECT payload FROM cust_pair_d WHERE customer = ? AND kind = ?"
			mkRow := func(name, cust, ans string, at time.Time, sortOrd int64) *models.Mock {
				m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: cust},
					{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
				}, ans, at, sortOrd)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
				}
				return m
			}
			t1 := []*models.Mock{
				mkRow("cd-a", "cust-a", "ans-a", windows[0].Start.Add(1*time.Second), 1),
				mkRow("cd-x", "cust-x", "ans-x", windows[0].Start.Add(2*time.Second), 2),
			}
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("cust-a")
			ks.AddInbound("cust-x")
			ks.AddInboundPair("cust-a", "cust-b")
			ks.AddInboundPair("cust-x", "cust-y")
			ks.AddInboundFieldPair("customer", "cust-a", "cust-b")
			ks.AddInboundFieldPair("customer", "cust-x", "cust-y")
			mm := setupOpenTest(t, t1, t1, "T1", windows[0], ks)

			// Live cust-y comes FIRST: must skip cd-a and answer ans-x (NEVER ans-a).
			reqY, dcY := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-y"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcY.Database = "shop"
			respY, okY, missY, errY := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqY, mm, dcY, strict)
			if errY != nil || !okY || respY == nil || firstRowString(respY) != "ans-x" {
				t.Fatalf("case D (%s) live cust-y: want ans-x, got ok=%v row=%q err=%v miss=%s", suffix, okY, firstRowString(respY), errY, missY)
			}

			// Live cust-b comes SECOND: must answer ans-a.
			reqB, dcB := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-b"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcB.Database = "shop"
			respB, okB, missB, errB := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqB, mm, dcB, strict)
			if errB != nil || !okB || respB == nil || firstRowString(respB) != "ans-a" {
				t.Fatalf("case D (%s) live cust-b: want ans-a, got ok=%v row=%q err=%v miss=%s", suffix, okB, firstRowString(respB), errB, missB)
			}

			// Live cust-z (no inbound counterpart) on fresh copy: must REFUSE.
			t1z := []*models.Mock{
				mkRow("cdz-a", "cust-a", "ans-a", windows[0].Start.Add(1*time.Second), 1),
				mkRow("cdz-x", "cust-x", "ans-x", windows[0].Start.Add(2*time.Second), 2),
			}
			ksZ := dynamicval.NewKnownSet()
			ksZ.AddInbound("cust-a")
			ksZ.AddInbound("cust-x")
			ksZ.AddInboundPair("cust-a", "cust-b")
			ksZ.AddInboundPair("cust-x", "cust-y")
			ksZ.AddInboundFieldPair("customer", "cust-a", "cust-b")
			ksZ.AddInboundFieldPair("customer", "cust-x", "cust-y")
			mmZ := setupOpenTest(t, t1z, t1z, "T1", windows[0], ksZ)
			reqZ, dcZ := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-z"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "k1"},
			})
			dcZ.Database = "shop"
			if respZ, okZ, _, errZ := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqZ, mmZ, dcZ, strict); errZ != nil || okZ || respZ != nil {
				t.Fatalf("case D (%s) live cust-z: must REFUSE, got ok=%v row=%q err=%v", suffix, okZ, firstRowString(respZ), errZ)
			}
		})
	}

	// 9. Real-form 3-way masking check (PII-only with m.Noise==nil, secret-only
	//    with Noise ^...$ and no metadata, and both) across pause and open test.
	t.Run("real_masked_three_forms_pii_only_secret_only_both", func(t *testing.T) {
		const sqlText = "SELECT status FROM real_mask_3way WHERE tag = ? AND token = ?"
		for _, tc := range []struct {
			name     string
			openTest bool
			meta     map[string]string
			noise    []string
			recTok   string
			live     string
		}{
			{
				name: "pii_only_no_noise_pause",
				meta: map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "email: mysql.token",
				},
				noise:  nil,
				recTok: "flsn.sdvg-56@shop-mail.com",
				live:   "cust-21@shop-mail.com",
			},
			{
				name:     "pii_only_no_noise_open_test",
				openTest: true,
				meta: map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "email: mysql.token",
				},
				noise:  nil,
				recTok: "flsn.sdvg-56@shop-mail.com",
				live:   "cust-21@shop-mail.com",
			},
			{
				name:   "secret_only_noise_no_meta_pause",
				meta:   nil,
				noise:  []string{`^tok-secret-rec-1$`, `^tok-secret-rec-2$`},
				recTok: "tok-secret-rec-1",
				live:   "tok-secret-live-99",
			},
			{
				name: "both_pii_and_secret_pause",
				meta: map[string]string{
					models.PIIMetadataKey:       "v1:deadbeef",
					models.PIIFieldsMetadataKey: "email: mysql.token",
				},
				noise:  []string{`^flsn\.sdvg-56@shop-mail\.com$`},
				recTok: "flsn.sdvg-56@shop-mail.com",
				live:   "cust-22@shop-mail.com",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.openTest {
					mkO := func(name, tok string, at time.Time, ord int64) *models.Mock {
						m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: "same"},
							{Type: uint16(mysql.FieldTypeVarString), Value: tok},
						}, "ok-"+tc.name, at, ord)
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						for k, v := range tc.meta {
							m.Spec.Metadata[k] = v
						}
						m.Noise = append([]string(nil), tc.noise...)
						m.Spec.ReqBodyNoise = map[string][]string{"parameters.1.value": {}}
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.TestModeInfo.IsFiltered = true
						return m
					}
					t1 := []*models.Mock{
						mkO("rm-o1-1", tc.recTok, windows[0].Start.Add(time.Second), 1),
						mkO("rm-o1-2", tc.recTok, windows[0].Start.Add(2*time.Second), 2),
					}
					t2 := []*models.Mock{
						mkO("rm-o2-1", "utft.ugzr-17@shop-mail.com", windows[1].Start.Add(time.Second), 3),
						mkO("rm-o2-2", "utft.ugzr-17@shop-mail.com", windows[1].Start.Add(2*time.Second), 4),
					}
					mm := setupOpenTest(t, append(append([]*models.Mock{}, t1...), t2...), t1, "T1", windows[0], nil)
					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: "same"},
						{Type: uint16(mysql.FieldTypeVarString), Value: tc.live},
					})
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
					if err != nil || !ok || resp == nil || firstRowString(resp) != "ok-"+tc.name {
						t.Fatalf("%s: masked place must be served, got ok=%v row=%q err=%v miss=%s", tc.name, ok, firstRowString(resp), err, miss)
					}
					return
				}
				p1At := windows[0].End.Add(2 * time.Second)
				p2At := windows[1].End.Add(2 * time.Second)
				mkP := func(name, tok string, at time.Time, ord int64) *models.Mock {
					m := mkCountedSelectExecMock(name, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: "same"},
						{Type: uint16(mysql.FieldTypeVarString), Value: tok},
					}, "ok-"+tc.name, at, ord)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					for k, v := range tc.meta {
						m.Spec.Metadata[k] = v
					}
					m.Noise = append([]string(nil), tc.noise...)
					m.Spec.ReqBodyNoise = map[string][]string{"parameters.1.value": {}}
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = false
					return m
				}
				mocks := []*models.Mock{
					mkP("rm-p1-1", tc.recTok, p1At, 1),
					mkP("rm-p1-2", tc.recTok, p1At.Add(10*time.Millisecond), 2),
					mkP("rm-p2-1", "tok-secret-rec-2", p2At, 3),
					mkP("rm-p2-2", "tok-secret-rec-2", p2At.Add(10*time.Millisecond), 4),
				}
				poolNames := []string{"rm-p1-1", "rm-p1-2", "rm-p2-1", "rm-p2-2"}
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
						t.Fatalf("disk.Add: %v", err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				pw, err := proxy.NewExactPoolWindow(disk, 256<<10, poolNames, false, t0, zap.NewNop())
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
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", windows[0].End)
				mm.ServeExactPool("p1", poolNames)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "same"},
					{Type: uint16(mysql.FieldTypeVarString), Value: tc.live},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dc, strict)
				if err != nil || !ok || resp == nil || firstRowString(resp) != "ok-"+tc.name {
					t.Fatalf("%s: masked place must be served, got ok=%v row=%q err=%v miss=%s", tc.name, ok, firstRowString(resp), err, miss)
				}
			})
		}
	})
}

// TestMySQL_OwnIDMail_MaskedOrderPreserved verifies recorded-order matching
// when recordings hold MASKED emails alongside derived last4 digits:
//   - Recordings hold MASKED emails (with keployPIIFields: "email: mysql.customer"
//     and m.Noise == nil) plus last4 digits derived from a delivered masked
//     phone read; live calls send the REAL customer emails (cust-21..23@shop-mail.com).
//   - Subtest 1: all 5 writes carry ReqBodyNoise on both parameters, and the
//     5th recording's randomly generated fake email ("fnci.qprj-21@shop-mail.com")
//     happens to share token "21" with live call 1 ("cust-21@shop-mail.com").
//     Masked fields must NEVER drive sameFieldOverlap tie-breaking; calls 1..3
//     must receive 5031, 5032, 5033 in recorded order (never 5035).
//   - Subtest 2: only the 5th recording carries auto-learned ReqBodyNoise on
//     derived last4 (param 1) while recordings 1..4 carry it only on param 0;
//     call 1 must step #5 aside and serve 5031, 5032, 5033 in recorded order.
func TestMySQL_OwnIDMail_MaskedOrderPreserved(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T7", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
	}
	strict := replayer.StrictEngineForTest()

	const selPhoneSQL = "SELECT phone FROM customers WHERE id = ?"
	const insSMSSQL = "INSERT INTO sms (customer, last4) VALUES (?, ?)"

	for _, onlyLastMarkedLast4 := range []bool{false, true} {
		name := "all_five_reqbodynoise_random_fake_overlap"
		if onlyLastMarkedLast4 {
			name = "last_mock_only_reqbodynoise_on_derived_last4"
		}
		t.Run(name, func(t *testing.T) {
			readPhone := mkCountedSelectExecMock("mock-111", selPhoneSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-21"},
			}, "+1-555-010-0094", windows[0].Start.Add(100*time.Millisecond), 1)
			readPhone.Spec.Metadata["database"] = "shop"
			readPhone.Spec.Metadata["connID"] = "c1"
			readPhone.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
			readPhone.Spec.Metadata[models.PIIFieldsMetadataKey] = "phone: mysql.phone"
			readPhone.TestModeInfo.Lifetime = models.LifetimePerTest
			readPhone.TestModeInfo.IsFiltered = true

			type recRow struct {
				name  string
				email string
				last4 string
				id    uint64
			}
			recRows := []recRow{
				{"mock-114", "flsn.sdvg-56@shop-mail.com", "0094", 5031},
				{"mock-117", "utft.ugzr-17@shop-mail.com", "0094", 5032},
				{"mock-120", "harr.jbvj-63@shop-mail.com", "0094", 5033},
				{"mock-123", "jzlg.qkfq-99@shop-mail.com", "0094", 5034},
				{"mock-126", "fnci.qprj-21@shop-mail.com", "0094", 5035},
			}
			allMocks := []*models.Mock{readPhone}
			for i, r := range recRows {
				last4 := r.last4
				if onlyLastMarkedLast4 {
					last4 = fmt.Sprintf("88%02d", i+1)
				}
				m := mkBareOKExecWriteMock(r.name, insSMSSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r.email},
					{Type: uint16(mysql.FieldTypeVarString), Value: last4},
				}, windows[0].Start.Add(time.Duration(2+i)*time.Second), int64(2+i))
				m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = r.id
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
				m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: mysql.customer"
				if onlyLastMarkedLast4 && i < len(recRows)-1 {
					m.Spec.ReqBodyNoise = map[string][]string{
						"body.parameters.0.value": {},
					}
				} else {
					m.Spec.ReqBodyNoise = map[string][]string{
						"body.parameters.0.value": {},
						"body.parameters.1.value": {},
					}
				}
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				allMocks = append(allMocks, m)
			}

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range allMocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
			mm.SetMocksWithWindow(allMocks, nil, windows[0].Start, windows[0].End)
			mm.ServeExactTest("T7", allMocks)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			// Step 1: deliver masked phone so DeliveredPIIMaskedFakes records "+1-555-010-0094".
			rReq, rDC := mkMySQLExecLive(1, selPhoneSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-21"},
			})
			rDC.Database = "shop"
			if resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), rReq, mm, rDC, strict); err != nil || !ok || resp == nil {
				t.Fatalf("read phone: want served, got ok=%v err=%v miss=%s", ok, err, miss)
			}

			// Step 2: send real live emails for cust-21, cust-22, cust-23 with derived last4 "0094".
			want := []struct {
				email string
				id    uint64
			}{
				{"cust-21@shop-mail.com", 5031},
				{"cust-22@shop-mail.com", 5032},
				{"cust-23@shop-mail.com", 5033},
			}
			for i, w := range want {
				wReq, wDC := mkMySQLExecLive(2, insSMSSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: w.email},
					{Type: uint16(mysql.FieldTypeVarString), Value: "0094"},
				})
				wDC.Database = "shop"
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), wReq, mm, wDC, strict)
				if err != nil || !ok || resp == nil {
					t.Fatalf("call %d (%s): want LastInsertID=%d, got ok=%v err=%v miss=%s", i+1, w.email, w.id, ok, err, miss)
				}
				gotID := resp.Message.(*mysql.OKPacket).LastInsertID
				if gotID != w.id {
					t.Fatalf("call %d (%s): want LastInsertID=%d, got %d (out of recorded order)", i+1, w.email, w.id, gotID)
				}
			}
		})
	}
}

// TestMySQL_CustPod1And3_Test13_UnrecordedCustomerRefused reproduces the
// custpod1- / custpod3- Test 13 scenario with masked phone delivery and
// production ExactMatching (noiseEngine == nil): A recorded twice and B once
// in both an earlier test and the open test (with learned ReqBodyNoise on
// customer and last4), and unrecorded C asks FIRST with a derived last4.
// C must be REFUSED and must NOT steal A's row; subsequent A, A, B must get
// 5037, 5038, 5039.
func TestMySQL_CustPod1And3_Test13_UnrecordedCustomerRefused(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T13", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
	}
	const selPhoneSQL = "SELECT phone FROM customers WHERE id = ?"
	const insSMSSQL = "INSERT INTO sms (customer, last4) VALUES (?, ?)"

	for _, tc := range []struct {
		name         string
		a, b         string
		c            string
		noWindow     bool
		noServeExact bool
		residentOnly bool
		barePII      bool
		runT1First   bool
	}{
		{name: "custpod1_5digit_exact_window", a: "cust-24567", b: "cust-88888", c: "cust-66666"},
		{name: "custpod1_5digit_exact_after_t1_same_epoch", a: "cust-24567", b: "cust-88888", c: "cust-66666", noWindow: true, residentOnly: true, barePII: true, runT1First: true},
		{name: "custpod1_5digit_exact_zero_window", a: "cust-24567", b: "cust-88888", c: "cust-66666", noWindow: true, barePII: true},
		{name: "custpod1_5digit_no_serve_exact_disk", a: "cust-24567", b: "cust-88888", c: "cust-66666", noServeExact: true, barePII: true},
		{name: "custpod1_5digit_no_serve_exact_resident", a: "cust-24567", b: "cust-88888", c: "cust-66666", noServeExact: true, residentOnly: true, barePII: true},
		{name: "custpod3_date_seq_after_t1_same_epoch", a: "cust-20261230-00017", b: "cust-20261230-00018", c: "cust-20261230-00019", noWindow: true, residentOnly: true, barePII: true, runT1First: true},
		{name: "custpod3_date_seq_resident", a: "cust-20261230-00017", b: "cust-20261230-00018", c: "cust-20261230-00019", noServeExact: true, residentOnly: true, barePII: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mkPhone := func(name, id, phone string, at time.Time, ord int64, perTest bool) *models.Mock {
				m := mkCountedSelectExecMock(name, selPhoneSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: id},
				}, phone, at, ord)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
				m.Spec.Metadata[models.PIIFieldsMetadataKey] = "phone: mysql.phone"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = perTest
				return m
			}
			mkSMS := func(name, cust, last4 string, id uint64, at time.Time, ord int64, perTest bool) *models.Mock {
				m := mkBareOKExecWriteMock(name, insSMSSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: cust},
					{Type: uint16(mysql.FieldTypeVarString), Value: last4},
				}, at, ord)
				m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = id
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				if tc.barePII {
					m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
				}
				m.Spec.ReqBodyNoise = map[string][]string{
					"body.parameters.0.value": {},
					"body.parameters.1.value": {},
				}
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = perTest
				return m
			}

			t1 := []*models.Mock{
				mkPhone("m1-ph", "1", "+1-555-010-3428", windows[0].Start.Add(100*time.Millisecond), 1, false),
				mkSMS("m1-a1", tc.a, "3428", 5001, windows[0].Start.Add(200*time.Millisecond), 2, false),
				mkSMS("m1-a2", tc.a, "3428", 5002, windows[0].Start.Add(300*time.Millisecond), 3, false),
				mkSMS("m1-b1", tc.b, "3428", 5003, windows[0].Start.Add(400*time.Millisecond), 4, false),
			}
			t13 := []*models.Mock{
				mkPhone("m13-ph", "13", "+1-555-010-8517", windows[1].Start.Add(100*time.Millisecond), 10, true),
				mkSMS("m13-a1", tc.a, "6760", 5037, windows[1].Start.Add(200*time.Millisecond), 11, true),
				mkSMS("m13-a2", tc.a, "6760", 5038, windows[1].Start.Add(300*time.Millisecond), 12, true),
				mkSMS("m13-b1", tc.b, "6760", 5039, windows[1].Start.Add(400*time.Millisecond), 13, true),
			}
			allMocks := append(append([]*models.Mock{}, t1...), t13...)

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range allMocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			if tc.residentOnly {
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range allMocks {
						cm := m
						if !visit(cm.Name, func() (*models.Mock, error) { return cm, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetRecordedOfKind(nil)
			} else {
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
			}
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			if tc.runT1First {
				// Run Test 1 first on the same stagingEpoch, exactly as
				// production exact serving opens T1..T13 via ServeExactTest
				// without re-staging the set.
				mm.ServeExactTest("T1", t1)
				r1Req, r1DC := mkMySQLExecLive(1, selPhoneSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "1"},
				})
				r1DC.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), r1Req, mm, r1DC); err != nil || !ok || resp == nil {
					t.Fatalf("T1 read phone: want served, got ok=%v err=%v miss=%s", ok, err, miss)
				}
				for i, cust := range []string{tc.a, tc.a, tc.b} {
					wReq, wDC := mkMySQLExecLive(2, insSMSSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: cust},
						{Type: uint16(mysql.FieldTypeVarString), Value: "9999"},
					})
					wDC.Database = "shop"
					if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC); err != nil || !ok || resp == nil {
						t.Fatalf("T1 call %d (%s): want served, got ok=%v err=%v miss=%s", i+1, cust, ok, err, miss)
					}
				}
				mm.ServeExactTest("T13", t13)
			} else if tc.noWindow {
				mm.ServeExactTest("T13", t13)
			} else if tc.noServeExact {
				mm.SetMocksWithWindow(t13, t1, windows[1].Start, windows[1].End)
			} else {
				mm.SetMocksWithWindow(t13, nil, windows[1].Start, windows[1].End)
				mm.ServeExactTest("T13", t13)
			}

			// Step 1: masked phone read delivers "+1-555-010-8517" (last4 "8517").
			rReq, rDC := mkMySQLExecLive(1, selPhoneSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "13"},
			})
			rDC.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), rReq, mm, rDC); err != nil || !ok || resp == nil {
				t.Fatalf("read phone: want served, got ok=%v err=%v miss=%s", ok, err, miss)
			}

			// Step 2: unrecorded customer C asks FIRST -> must REFUSE!
			cReq, cDC := mkMySQLExecLive(2, insSMSSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: tc.c},
				{Type: uint16(mysql.FieldTypeVarString), Value: "8517"},
			})
			cDC.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), cReq, mm, cDC); err != nil || ok || resp != nil {
				var gotID uint64
				if resp != nil {
					if okp, ok2 := resp.Message.(*mysql.OKPacket); ok2 && okp != nil {
						gotID = okp.LastInsertID
					}
				}
				t.Fatalf("unrecorded %s MUST REFUSE, got ok=%v LastInsertID=%d err=%v", tc.c, ok, gotID, err)
			}

			// Step 3: A, A, B must get 5037, 5038, 5039.
			for i, w := range []struct {
				cust string
				id   uint64
			}{
				{tc.a, 5037},
				{tc.a, 5038},
				{tc.b, 5039},
			} {
				wReq, wDC := mkMySQLExecLive(2, insSMSSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: w.cust},
					{Type: uint16(mysql.FieldTypeVarString), Value: "8517"},
				})
				wDC.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC)
				if err != nil || !ok || resp == nil {
					t.Fatalf("call %d (%s): want %d, got ok=%v err=%v miss=%s", i+1, w.cust, w.id, ok, err, miss)
				}
				if got := resp.Message.(*mysql.OKPacket).LastInsertID; got != w.id {
					t.Fatalf("call %d (%s): want %d, got %d", i+1, w.cust, w.id, got)
				}
			}
		})
	}
}

// TestMySQL_LearnedMark_AppMintedAndUserNoiseGuards covers:
//  1. A learned mark on a VerdictAppMinted UUID field is still governed by
//     Rule 2 (a spent own recording matching live literally blocks another
//     unused recording whose learned mark would otherwise steal the call).
//  2. User-configured userBodyNoise in sole_own_write bypasses the unmarked
//     unclear repeat guard.
//  3. Rec-side PII masking (keployPIIFields with empty m.Noise) is excluded
//     when Rule 2 computes differing clear fields across own recordings.
func TestMySQL_LearnedMark_AppMintedAndUserNoiseGuards(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
	}

	t.Run("learned_mark_app_minted_uuid_blocked_by_spent_exact_own", func(t *testing.T) {
		const insSQL = "INSERT INTO events (req_id, kind) VALUES (?, ?)"
		const uuid1 = "11111111-1111-4111-8111-111111111111"
		const uuid2 = "22222222-2222-4222-8222-222222222222"

		mkEv := func(name, idVal string, lid uint64, at time.Time, ord int64, marked bool) *models.Mock {
			m := mkBareOKExecWriteMock(name, insSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: idVal},
				{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
			}, at, ord)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = lid
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			if marked {
				m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}

		m1 := mkEv("ev-1", uuid1, 7001, windows[1].Start.Add(100*time.Millisecond), 1, false)
		m2 := mkEv("ev-2", uuid2, 7002, windows[1].Start.Add(200*time.Millisecond), 2, true)
		all := []*models.Mock{m1, m2}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cm := m
				if !visit(cm.Name, func() (*models.Mock, error) { return cm, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
		mm.ServeExactTest("T2", all)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// First call consumes ev-1 (uuid1 -> 7001).
		req1, dc1 := mkMySQLExecLive(1, insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: uuid1},
			{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
		})
		dc1.Database = "shop"
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Message.(*mysql.OKPacket).LastInsertID != 7001 {
			t.Fatalf("first uuid1 call: want 7001, got ok=%v err=%v miss=%s", ok1, err1, miss1)
		}

		// Second call repeats uuid1: spent ev-1 matched literally so Rule 2 must
		// block ev-2's learned mark on param.0 even though uuid1->uuid2 is VerdictAppMinted.
		req2, dc2 := mkMySQLExecLive(1, insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: uuid1},
			{Type: uint16(mysql.FieldTypeVarString), Value: "paid"},
		})
		dc2.Database = "shop"
		if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2); err2 != nil || ok2 || resp2 != nil {
			var gotID uint64
			if resp2 != nil {
				if okp, ok := resp2.Message.(*mysql.OKPacket); ok && okp != nil {
					gotID = okp.LastInsertID
				}
			}
			t.Fatalf("second uuid1 call: Rule 2 must block learned-marked ev-2, got ok=%v id=%d err=%v", ok2, gotID, err2)
		}
	})

	t.Run("rec_side_pii_only_excluded_from_rule2_diff_fields", func(t *testing.T) {
		const insSQL = "INSERT INTO alerts (customer, email) VALUES (?, ?)"
		mkAlert := func(name, cust, maskedEmail string, lid uint64, at time.Time, ord int64, marked bool) *models.Mock {
			m := mkBareOKExecWriteMock(name, insSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: maskedEmail},
			}, at, ord)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = lid
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
			m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: mysql.email"
			if marked {
				m.Spec.ReqBodyNoise = map[string][]string{
					"body.parameters.0.value": {},
					"body.parameters.1.value": {},
				}
			} else {
				m.Spec.ReqBodyNoise = map[string][]string{
					"body.parameters.1.value": {},
				}
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}

		mA := mkAlert("al-a", "cust-alpha", "fnci.qprj@shop-mail.com", 8001, windows[1].Start.Add(100*time.Millisecond), 1, false)
		mB := mkAlert("al-b", "cust-beta", "xqzt.wklm@shop-mail.com", 8002, windows[1].Start.Add(200*time.Millisecond), 2, true)
		all := []*models.Mock{mA, mB}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cm := m
				if !visit(cm.Name, func() (*models.Mock, error) { return cm, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
		mm.ServeExactTest("T2", all)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// First call consumes al-a with real email.
		req1, dc1 := mkMySQLExecLive(1, insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-alpha"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@shop-mail.com"},
		})
		dc1.Database = "shop"
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Message.(*mysql.OKPacket).LastInsertID != 8001 {
			t.Fatalf("first cust-alpha call: want 8001, got ok=%v err=%v miss=%s", ok1, err1, miss1)
		}

		// Extra cust-alpha call: spent al-a differs ONLY on PII-masked email
		// (m.Noise == nil, keployPIIFields: email: mysql.email), so Rule 2 sees
		// len(otherDiffs)==0 and refuses learned-marked al-b.
		req2, dc2 := mkMySQLExecLive(1, insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-alpha"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@shop-mail.com"},
		})
		dc2.Database = "shop"
		if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2); err2 != nil || ok2 || resp2 != nil {
			var gotID uint64
			if resp2 != nil {
				if okp, ok := resp2.Message.(*mysql.OKPacket); ok && okp != nil {
					gotID = okp.LastInsertID
				}
			}
			t.Fatalf("extra cust-alpha call: Rule 2 must block al-b, got ok=%v id=%d err=%v", ok2, gotID, err2)
		}
	})

	t.Run("pause0_app_start_cache_never_reused_in_pause1_after_empty_test1", func(t *testing.T) {
		const insSQL = "INSERT INTO jobs (customer, kind) VALUES (?, ?)"
		pauseWins := []models.TestWindow{
			{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
		}
		mkJob := func(name, cust string, lid uint64, at time.Time, ord int64) *models.Mock {
			m := mkBareOKExecWriteMock(name, insSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: cust},
				{Type: uint16(mysql.FieldTypeVarString), Value: "sync"},
			}, at, ord)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = lid
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
			return m
		}

		// Pause 0 (app start) has cust-a; Pause 1 (after T1) has cust-a & cust-b;
		// Pause 2 (after T2) has cust-a & cust-b so customer repeats across 2+ pauses.
		p0a := mkJob("p0-a", "cust-24567", 9001, t0.Add(2*time.Second), 1)
		p1a := mkJob("p1-a", "cust-24567", 9002, t0.Add(25*time.Second), 2)
		p1b := mkJob("p1-b", "cust-88888", 9003, t0.Add(26*time.Second), 3)
		p2a := mkJob("p2-a", "cust-24567", 9004, t0.Add(55*time.Second), 4)
		p2b := mkJob("p2-b", "cust-88888", 9005, t0.Add(56*time.Second), 5)
		all := []*models.Mock{p0a, p1a, p1b, p2a, p2b}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(pauseWins)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cm := m
				if !visit(cm.Name, func() (*models.Mock, error) { return cm, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, liveNow)
		mm.ServeExactPool("", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// Pause 0 (app start, beforeFirstTest=true): populate learned-mark cache.
		r0, dc0 := mkMySQLExecLive(1, insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-24567"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "sync"},
		})
		dc0.Database = "shop"
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), r0, mm, dc0); err != nil || !ok || resp == nil {
			t.Fatalf("pause 0 exact call: want ok, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// Test 1 opens and closes with ZERO MySQL calls -> now in Pause 1
		// (outside=true, beforeFirstTest=false, same stagingEpoch).
		mm.ServeExactTest("T1", nil)
		mm.ServeExactPool("", nil)

		// Pause 1 with unrecorded cust-66666 MUST refuse (never reuse Pause 0's
		// beforeFirstTest=true rule5 cache entry).
		r1, dc1 := mkMySQLExecLive(1, insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "cust-66666"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "sync"},
		})
		dc1.Database = "shop"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), r1, mm, dc1); err != nil || ok || resp != nil {
			var gotID uint64
			if resp != nil {
				if okp, ok2 := resp.Message.(*mysql.OKPacket); ok2 && okp != nil {
					gotID = okp.LastInsertID
				}
			}
			t.Fatalf("pause 1 unrecorded cust-66666 MUST refuse, got ok=%v id=%d err=%v", ok, gotID, err)
		}
	})
}

// TestMySQL_Commit6C_FlagsBesideMaskedAndSpentTrueNeverTakesFalse verifies
// Commit 6C flag rules in MySQL:
//  1. Masked customer (masked value in recording, real value live) with
//     gift_wrap changing true -> false is served.
//  2. When both gift_wrap=true and gift_wrap=false are recorded with distinct
//     answers beside a masked customer, each call gets its own answer and a
//     spent true recording never takes false.
func TestMySQL_Commit6C_FlagsBesideMaskedAndSpentTrueNeverTakesFalse(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(2 * time.Minute)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
	}
	const insOrderSQL = "INSERT INTO gift_orders (customer, gift_wrap) VALUES (?, ?)"

	mkMaskedFlagMock := func(name, maskedCust, flag string, lid uint64, at time.Time, ord int64) *models.Mock {
		m := mkBareOKExecWriteMock(name, insOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: maskedCust},
			{Type: uint16(mysql.FieldTypeVarString), Value: flag},
		}, at, ord)
		m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = lid
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
		m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: mysql.customer"
		m.Noise = []string{maskedCust}
		m.Spec.ReqBodyNoise = map[string][]string{
			"body.parameters.0.value": {},
			"body.parameters.1.value": {},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		return m
	}

	t.Run("gift_wrap_true_to_false_beside_masked_customer_served", func(t *testing.T) {
		m1 := mkMaskedFlagMock("m-flag-true", "masked-cust-001@example.invalid", "true", 8101, windows[0].Start.Add(time.Second), 1)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(m1.Name, func() (*models.Mock, error) { return m1, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
		mm.ServeExactTest("T1", []*models.Mock{m1})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		req, dc := mkMySQLExecLive(1, insOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "alice@real-customer.example"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "false"},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("gift_wrap true->false beside masked customer: want served, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if okp, _ := resp.Message.(*mysql.OKPacket); okp == nil || okp.LastInsertID != 8101 {
			t.Fatalf("gift_wrap true->false: want LastInsertID=8101, got %+v", resp.Message)
		}
	})

	t.Run("recorded_true_and_false_each_get_own_and_spent_true_never_takes_false", func(t *testing.T) {
		mTrue := mkMaskedFlagMock("m-flag-t", "masked-cust-002@example.invalid", "true", 8201, windows[0].Start.Add(time.Second), 1)
		mFalse := mkMaskedFlagMock("m-flag-f", "masked-cust-002@example.invalid", "false", 8202, windows[0].Start.Add(2*time.Second), 2)
		all := []*models.Mock{mTrue, mFalse}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cm := m
				if !visit(cm.Name, func() (*models.Mock, error) { return cm, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, liveNow)
		mm.ServeExactTest("T1", all)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// First call with true gets mTrue (8201).
		r1, dc1 := mkMySQLExecLive(1, insOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "bob@real-customer.example"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "true"},
		})
		dc1.Database = "shop"
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), r1, mm, dc1)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("first true call: want 8201, got ok=%v err=%v miss=%s", ok1, err1, miss1)
		}
		if okp, _ := resp1.Message.(*mysql.OKPacket); okp == nil || okp.LastInsertID != 8201 {
			t.Fatalf("first true call: want LastInsertID=8201, got %+v", resp1.Message)
		}

		// Second call with true (now spent) MUST REFUSE -- never steal mFalse (8202).
		r2, dc2 := mkMySQLExecLive(1, insOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "bob@real-customer.example"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "true"},
		})
		dc2.Database = "shop"
		if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), r2, mm, dc2); err2 != nil || ok2 || resp2 != nil {
			var gotID uint64
			if resp2 != nil {
				if okp, _ := resp2.Message.(*mysql.OKPacket); okp != nil {
					gotID = okp.LastInsertID
				}
			}
			t.Fatalf("spent true MUST refuse (never take false 8202), got ok=%v id=%d err=%v", ok2, gotID, err2)
		}

		// Unused false call still gets its own mFalse (8202).
		r3, dc3 := mkMySQLExecLive(1, insOrderSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "bob@real-customer.example"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "false"},
		})
		dc3.Database = "shop"
		resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), r3, mm, dc3)
		if err3 != nil || !ok3 || resp3 == nil {
			t.Fatalf("unused false call: want 8202, got ok=%v err=%v miss=%s", ok3, err3, miss3)
		}
		if okp, _ := resp3.Message.(*mysql.OKPacket); okp == nil || okp.LastInsertID != 8202 {
			t.Fatalf("unused false call: want LastInsertID=8202, got %+v", resp3.Message)
		}
	})
}
