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

// TestMySQL_JobStart_LaterRecordedIDConfirmed reproduces kit-jobstart round 3:
// 10 recorded jobs (start + pauses 1..8 + inside test 8), each writing
// ("started", "finished") with its own UUID, where pause 5 holds bootID.
// When replay sends bootID at app start (before Test 1) and in earlier pauses
// (p1, p3) as well as p5/p7/p9/open8, app start (and pauses matching baseline)
// must confirm instead of refusing because bootID sits in later pause 5.
func TestMySQL_JobStart_LaterRecordedIDConfirmed(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	const sqlText = "INSERT INTO jobs (job_id, event) VALUES (?, ?)"

	windows := make([]models.TestWindow, 10)
	for i := 0; i < 10; i++ {
		st := t0.Add(time.Duration(20+i*20) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("T%d", i+1),
			Start:    st,
			End:      st.Add(5 * time.Second),
		}
	}

	bootID := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	var allMocks []*models.Mock
	var outsideNames []string
	var startNames []string
	var ord int64 = 1
	addJob := func(prefix, jid string, at time.Time, perTest, isStart bool) {
		for s, ev := range []string{"started", "finished"} {
			m := mkBareOKExecWriteMock(fmt.Sprintf("%s-%s", prefix, ev), sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: jid},
				{Type: uint16(mysql.FieldTypeVarString), Value: ev},
			}, at.Add(time.Duration(s)*10*time.Millisecond), ord)
			ord++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			if perTest {
				m.TestModeInfo.IsFiltered = true
			} else {
				outsideNames = append(outsideNames, m.Name)
				if isStart {
					startNames = append(startNames, m.Name)
				}
			}
			allMocks = append(allMocks, m)
		}
	}

	// Job 0 at app start (before T1).
	addJob("start", r11UUID(9510000), t0.Add(5*time.Second), false, true)
	// Jobs 1..8 in pauses 1..8 (pause 5 holds bootID).
	for p := 1; p <= 8; p++ {
		jid := r11UUID(9510000 + p)
		if p == 5 {
			jid = bootID
		}
		addJob(fmt.Sprintf("p%d", p), jid, windows[p-1].End.Add(5*time.Second), false, false)
	}
	// Job 9 inside T8.
	addJob("t8", r11UUID(9510099), windows[7].Start.Add(2*time.Second), true, false)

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

	pw, err := proxy.NewExactPoolWindow(disk, 256<<10, startNames, false, t0, zap.NewNop())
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
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	// Stage app start (before T1): only startNames visible in the pool,
	// while bootID sits in later pause 5.
	mm.ServeExactPool("start", startNames)
	_ = outsideNames

	for _, ev := range []string{"started", "finished"} {
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: bootID},
			{Type: uint16(mysql.FieldTypeVarString), Value: ev},
		})
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("app start write with later-recorded bootID (%s) must confirm, got ok=%v resp=%v err=%v miss=%s", ev, ok, resp, err, miss)
		}
	}

	// Full live shape from kit-jobstart round 3: all 18 outside mocks visible in
	// the exact pool, 2 of the 20 recordings (p7) carry a learned mark on
	// body.parameters.0.value, NO time column so pause 5's (bootID, started/finished)
	// is byte-equal to the live call; test both plain and strict noise engine
	// across start, p1, p3, and p5.
	for _, strictEng := range []bool{false, true} {
		label := "full_pool_plain"
		if strictEng {
			label = "full_pool_strict"
		}
		t.Run(label, func(t *testing.T) {
			var fMocks []*models.Mock
			var fOutside []string
			var fOrd int64 = 1
			addFullJob := func(prefix, jid string, at time.Time, perTest, marked bool) {
				for s, ev := range []string{"started", "finished"} {
					m := mkBareOKExecWriteMock(fmt.Sprintf("%s-%s", prefix, ev), sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: jid},
						{Type: uint16(mysql.FieldTypeVarString), Value: ev},
					}, at.Add(time.Duration(s)*10*time.Millisecond), fOrd)
					fOrd++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					if marked {
						m.Spec.ReqBodyNoise = map[string][]string{"parameters.0.value": {}}
					}
					if perTest {
						m.TestModeInfo.IsFiltered = true
					} else {
						fOutside = append(fOutside, m.Name)
					}
					fMocks = append(fMocks, m)
				}
			}
			addFullJob("start", r11UUID(9520000), t0.Add(5*time.Second), false, false)
			for p := 1; p <= 8; p++ {
				jid := r11UUID(9520000 + p)
				if p == 5 {
					jid = bootID
				}
				addFullJob(fmt.Sprintf("p%d", p), jid, windows[p-1].End.Add(5*time.Second), false, p == 7)
			}
			addFullJob("t8", r11UUID(9520099), windows[7].Start.Add(2*time.Second), true, false)

			fDisk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = fDisk.Close() })
			fDisk.SetIndexBudget(16 << 20)
			fDisk.SetSortByReqTime()
			fDisk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range fMocks {
				if err := fDisk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := fDisk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			fDisk.Finalize()

			fPW, err := proxy.NewExactPoolWindow(fDisk, 256<<10, fOutside, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			fMM := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { fMM.Close() })
			fMM.SetExactMatching(true)
			fMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			fMM.SeedRecordedWindows(windows)
			fMM.SetExactPoolWindow(fPW)
			fMM.SetRecordedAll(fDisk.RangeAll)
			fMM.SetRecordingSource(fDisk.RangeKeys)
			fMM.SetAppStartRecordingSource(fDisk.RangeKeys)
			fMM.SetRecordedOfKind(fDisk.RangeKind)
			fMM.StageExactBackground("")
			fMM.SetMocksWithWindow(nil, fMocks, models.BaseTime, t0.Add(time.Hour))
			fMM.ServeExactPool("startup", fOutside)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			fMM.SetInboundOrigin(ks, false)

			match := func(req mysql.Request, dc *wire.DecodeContext) (*mysql.Response, bool, string, error) {
				if strictEng {
					return replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, fMM, dc, replayer.StrictEngineForTest())
				}
				return replayer.MatchForTest(ctx, zap.NewNop(), req, fMM, dc)
			}

			checkPhase := func(phase string) {
				for _, ev := range []string{"started", "finished"} {
					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: bootID},
						{Type: uint16(mysql.FieldTypeVarString), Value: ev},
					})
					dc.Database = "shop"
					resp, ok, miss, err := match(req, dc)
					if err != nil || !ok || resp == nil {
						t.Errorf("%s (%s): want confirmed, got ok=%v resp=%v err=%v miss=%s", phase, ev, ok, resp, err, miss)
					}
				}
			}

			checkPhase("start")
			if fMM.MockSpent("p5-started") || fMM.MockSpent("p5-finished") {
				t.Fatalf("start must NOT consume pause-5 recordings (spent: started=%v finished=%v)", fMM.MockSpent("p5-started"), fMM.MockSpent("p5-finished"))
			}
			// Advance to pause 1 (after T1).
			fMM.ServeExactTest("T1", nil)
			fMM.ReleaseExactTest("T1", windows[0].End)
			fMM.ServeExactPool("p1", fOutside)
			checkPhase("p1")
			if fMM.MockSpent("p5-started") || fMM.MockSpent("p5-finished") {
				t.Fatalf("p1 must NOT consume pause-5 recordings (spent: started=%v finished=%v)", fMM.MockSpent("p5-started"), fMM.MockSpent("p5-finished"))
			}
			// Advance to pause 3 (after T3).
			fMM.ServeExactTest("T2", nil)
			fMM.ReleaseExactTest("T2", windows[1].End)
			fMM.ServeExactTest("T3", nil)
			fMM.ReleaseExactTest("T3", windows[2].End)
			fMM.ServeExactPool("p3", fOutside)
			checkPhase("p3")
			if fMM.MockSpent("p5-started") || fMM.MockSpent("p5-finished") {
				t.Fatalf("p3 must NOT consume pause-5 recordings (spent: started=%v finished=%v)", fMM.MockSpent("p5-started"), fMM.MockSpent("p5-finished"))
			}
			// Advance to pause 5 (after T5): pause 5 still receives its own recordings.
			fMM.ServeExactTest("T4", nil)
			fMM.ReleaseExactTest("T4", windows[3].End)
			fMM.ServeExactTest("T5", nil)
			fMM.ReleaseExactTest("T5", windows[4].End)
			fMM.ServeExactPool("p5", fOutside)
			checkPhase("p5")
		})
	}
}

// TestMySQL_BareOKWrite_DifferingAffectedRows verifies the differing-receipt
// count rule for byte-equal bare-OK writes (e.g. cleanup loops returning
// 3, 2, 0 or 1000, 1000, 0):
//   - Present pause / open test consumes its own recordings first in recorded
//     order (exact 3 calls for 3, 2, 0); once used up, the last recorded
//     receipt (0) repeats.
//   - When borrowed from another pause (present pause has none), returns that
//     pause's last recorded receipt (0) without consuming any of its recordings,
//     so the owning pause still receives 1000, 1000, 0 in recorded order.
//   - Tested for both COM_QUERY text and COM_STMT_EXECUTE prepared statements.
func TestMySQL_BareOKWrite_DifferingAffectedRows(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
	}

	const queryDel3 = "DELETE FROM sessions WHERE expires_at < NOW() LIMIT 3"
	const execDel3 = "DELETE FROM sessions WHERE kind = ? AND expires_at < NOW() LIMIT 3"
	const queryDel1000 = "DELETE FROM sessions WHERE expires_at < NOW() LIMIT 1000"
	const execDel1000 = "DELETE FROM sessions WHERE kind = ? AND expires_at < NOW() LIMIT 1000"

	affectedOf := func(t *testing.T, resp *mysql.Response) uint64 {
		t.Helper()
		if resp == nil {
			t.Fatalf("nil response")
		}
		okp, ok := resp.Message.(*mysql.OKPacket)
		if !ok || okp == nil {
			t.Fatalf("expected OKPacket, got %T", resp.Message)
		}
		return okp.AffectedRows
	}

	mkDelMock := func(name string, isExec bool, sqlText string, aff uint64, at time.Time, ord int64, perTest bool) *models.Mock {
		var m *models.Mock
		if isExec {
			m = mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "expired"},
			}, at, ord)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).AffectedRows = aff
		} else {
			m = mkPauseQueryMock(name, sqlText, 0, 1, 0x0002, at, nil)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).AffectedRows = aff
			m.TestModeInfo.SortOrder = ord
		}
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = perTest
		return m
	}

	mkLiveDel := func(isExec bool, sqlText string) (mysql.Request, *wire.DecodeContext) {
		if isExec {
			req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "expired"},
			})
			dc.Database = "shop"
			return req, dc
		}
		req := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sqlText},
		}}
		dc := &wire.DecodeContext{Database: "shop"}
		return req, dc
	}

	setupDiskMM := func(t *testing.T, allMocks []*models.Mock, poolNames []string) *proxy.MockManager {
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
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, t0.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	for _, isExec := range []bool{false, true} {
		mode := "com_query"
		sql3, sql1000 := queryDel3, queryDel1000
		if isExec {
			mode = "com_stmt_execute"
			sql3, sql1000 = execDel3, execDel1000
		}

		// 1. 3, 2, 0 in one pause: loop makes exactly 3 calls (3, 2, 0), and
		//    any extra 4th call repeats the last receipt (0).
		t.Run("pause_loop_3_2_0_"+mode, func(t *testing.T) {
			p1At := windows[0].End.Add(2 * time.Second)
			mocks := []*models.Mock{
				mkDelMock("p1-1", isExec, sql3, 3, p1At, 1, false),
				mkDelMock("p1-2", isExec, sql3, 2, p1At.Add(10*time.Millisecond), 2, false),
				mkDelMock("p1-3", isExec, sql3, 0, p1At.Add(20*time.Millisecond), 3, false),
			}
			poolNames := []string{"p1-1", "p1-2", "p1-3"}
			mm := setupDiskMM(t, mocks, poolNames)
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactPool("p1", poolNames)

			var got []uint64
			for iter := 0; iter < 10; iter++ {
				req, dc := mkLiveDel(isExec, sql3)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("pause iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				got = append(got, aff)
				if aff == 0 {
					break
				}
			}
			if len(got) != 3 || got[0] != 3 || got[1] != 2 || got[2] != 0 {
				t.Fatalf("pause loop want [3 2 0] (3 calls), got %v", got)
			}
			// Extra call after all spent repeats the last receipt (0).
			req4, dc4 := mkLiveDel(isExec, sql3)
			resp4, ok4, miss4, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req4, mm, dc4)
			if err4 != nil || !ok4 || affectedOf(t, resp4) != 0 {
				t.Fatalf("pause spent repeat want 0, got ok=%v aff=%v err=%v miss=%s", ok4, resp4, err4, miss4)
			}
		})

		// 2. 3, 2, 0 in an open test: loop makes exactly 3 calls (3, 2, 0),
		//    and any extra 4th call repeats the last receipt (0).
		t.Run("open_test_loop_3_2_0_"+mode, func(t *testing.T) {
			t1At := windows[0].Start.Add(time.Second)
			mocks := []*models.Mock{
				mkDelMock("t1-1", isExec, sql3, 3, t1At, 1, true),
				mkDelMock("t1-2", isExec, sql3, 2, t1At.Add(10*time.Millisecond), 2, true),
				mkDelMock("t1-3", isExec, sql3, 0, t1At.Add(20*time.Millisecond), 3, true),
			}
			mm := setupDiskMM(t, mocks, nil)
			mm.SetMocksWithWindow(mocks, nil, windows[0].Start, windows[0].End)
			mm.ServeExactTest("T1", mocks)

			var got []uint64
			for iter := 0; iter < 10; iter++ {
				req, dc := mkLiveDel(isExec, sql3)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("open test iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				got = append(got, aff)
				if aff == 0 {
					break
				}
			}
			if len(got) != 3 || got[0] != 3 || got[1] != 2 || got[2] != 0 {
				t.Fatalf("open test loop want [3 2 0] (3 calls), got %v", got)
			}
			// Extra call after all spent repeats the last receipt (0).
			req4, dc4 := mkLiveDel(isExec, sql3)
			resp4, ok4, miss4, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req4, mm, dc4)
			if err4 != nil || !ok4 || affectedOf(t, resp4) != 0 {
				t.Fatalf("open test spent repeat want 0, got ok=%v err=%v miss=%s", ok4, err4, miss4)
			}
		})

		// 3. Cross-pause borrow: pause 2 recorded 1000, 1000, 0; pause 1 has
		//    none. Pause 1 borrows pause 2's LAST receipt (0) without spending
		//    pause 2's recordings, so pause 1 exits in 1 call and pause 2 still
		//    receives 1000, 1000, 0 in recorded order.
		t.Run("cross_pause_borrow_1000_1000_0_"+mode, func(t *testing.T) {
			p2At := windows[1].End.Add(2 * time.Second)
			mocks := []*models.Mock{
				mkDelMock("p2-1", isExec, sql1000, 1000, p2At, 1, false),
				mkDelMock("p2-2", isExec, sql1000, 1000, p2At.Add(10*time.Millisecond), 2, false),
				mkDelMock("p2-3", isExec, sql1000, 0, p2At.Add(20*time.Millisecond), 3, false),
			}
			poolNames := []string{"p2-1", "p2-2", "p2-3"}
			mm := setupDiskMM(t, mocks, poolNames)

			// Pause 1 (after T1): owns none, borrows pause 2's last receipt (0).
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactPool("p1", poolNames)

			reqP1, dcP1 := mkLiveDel(isExec, sql1000)
			respP1, okP1, missP1, errP1 := replayer.MatchForTest(ctx, zap.NewNop(), reqP1, mm, dcP1)
			if errP1 != nil || !okP1 || affectedOf(t, respP1) != 0 {
				t.Fatalf("pause 1 borrow want AffectedRows=0, got ok=%v resp=%v err=%v miss=%s", okP1, respP1, errP1, missP1)
			}
			for _, name := range poolNames {
				if mm.MockSpent(name) {
					t.Fatalf("pause 1 borrow must NOT consume pause-2 recording %s", name)
				}
			}

			// Pause 2 (after T2): consumes its own 1000, 1000, 0 in recorded order.
			mm.ServeExactTest("T2", nil)
			mm.ReleaseExactTest("T2", windows[1].End)
			mm.ServeExactPool("p2", poolNames)

			var gotP2 []uint64
			for iter := 0; iter < 10; iter++ {
				req, dc := mkLiveDel(isExec, sql1000)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("pause 2 iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				gotP2 = append(gotP2, aff)
				if aff == 0 {
					break
				}
			}
			if len(gotP2) != 3 || gotP2[0] != 1000 || gotP2[1] != 1000 || gotP2[2] != 0 {
				t.Fatalf("pause 2 loop want [1000 1000 0], got %v", gotP2)
			}
			// Extra call in pause 2 repeats 0.
			reqExtra, dcExtra := mkLiveDel(isExec, sql1000)
			respExtra, okExtra, missExtra, errExtra := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra, mm, dcExtra)
			if errExtra != nil || !okExtra || affectedOf(t, respExtra) != 0 {
				t.Fatalf("pause 2 extra want 0, got ok=%v err=%v miss=%s", okExtra, errExtra, missExtra)
			}
		})

		// 4. Present pause wins over earlier pause's unspent recordings.
		t.Run("present_pause_first_"+mode, func(t *testing.T) {
			p1At := windows[0].End.Add(2 * time.Second)
			p2At := windows[1].End.Add(2 * time.Second)
			mocks := []*models.Mock{
				mkDelMock("p1-1", isExec, sql3, 3, p1At, 1, false),
				mkDelMock("p1-2", isExec, sql3, 2, p1At.Add(10*time.Millisecond), 2, false),
				mkDelMock("p1-3", isExec, sql3, 0, p1At.Add(20*time.Millisecond), 3, false),
				mkDelMock("p2-1", isExec, sql3, 5, p2At, 4, false),
				mkDelMock("p2-2", isExec, sql3, 0, p2At.Add(10*time.Millisecond), 5, false),
			}
			poolNames := []string{"p1-1", "p1-2", "p1-3", "p2-1", "p2-2"}
			mm := setupDiskMM(t, mocks, poolNames)

			// Jump straight to pause 2 while pause 1's recordings are still unspent.
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactTest("T2", nil)
			mm.ReleaseExactTest("T2", windows[1].End)
			mm.ServeExactPool("p2", poolNames)

			var gotP2 []uint64
			for iter := 0; iter < 10; iter++ {
				req, dc := mkLiveDel(isExec, sql3)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("pause 2 iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				gotP2 = append(gotP2, aff)
				if aff == 0 {
					break
				}
			}
			if len(gotP2) != 2 || gotP2[0] != 5 || gotP2[1] != 0 {
				t.Fatalf("pause 2 must consume its own [5 0] before pause 1's [3 2 0], got %v", gotP2)
			}
			for _, name := range []string{"p1-1", "p1-2", "p1-3"} {
				if mm.MockSpent(name) {
					t.Fatalf("pause 2 must NOT consume pause-1 recording %s", name)
				}
			}
		})

		// 5. loopskip-: pause 1 recorded [3, 2, 0] and its loop is skipped at
		//    replay; pause 2 recorded [0]. Pause 2 MUST get its own 0 in 1 call
		//    (never getting stuck on pause 1's 3), leave pause 1 untouched, and
		//    repeat 0 on a 2nd call.
		t.Run("loopskip_skipped_earlier_pause_"+mode, func(t *testing.T) {
			p1At := windows[0].End.Add(2 * time.Second)
			p2At := windows[1].End.Add(2 * time.Second)
			mocks := []*models.Mock{
				mkDelMock("p1-1", isExec, sql3, 3, p1At, 1, false),
				mkDelMock("p1-2", isExec, sql3, 2, p1At.Add(10*time.Millisecond), 2, false),
				mkDelMock("p1-3", isExec, sql3, 0, p1At.Add(20*time.Millisecond), 3, false),
				mkDelMock("p2-1", isExec, sql3, 0, p2At, 4, false),
			}
			poolNames := []string{"p1-1", "p1-2", "p1-3", "p2-1"}
			mm := setupDiskMM(t, mocks, poolNames)

			// Skip pause 1 completely; advance to pause 2.
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactTest("T2", nil)
			mm.ReleaseExactTest("T2", windows[1].End)
			mm.ServeExactPool("p2", poolNames)

			var gotP2 []uint64
			for iter := 0; iter < 5; iter++ {
				req, dc := mkLiveDel(isExec, sql3)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("loopskip pause 2 iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				gotP2 = append(gotP2, aff)
				if aff == 0 {
					break
				}
			}
			if len(gotP2) != 1 || gotP2[0] != 0 {
				t.Fatalf("loopskip pause 2 want [0] (1 call), got %v", gotP2)
			}
			for _, name := range []string{"p1-1", "p1-2", "p1-3"} {
				if mm.MockSpent(name) {
					t.Fatalf("loopskip pause 2 must NOT consume skipped pause-1 recording %s", name)
				}
			}
			// Extra call in pause 2 after its own 0 is spent still repeats 0.
			reqExtra, dcExtra := mkLiveDel(isExec, sql3)
			respExtra, okExtra, missExtra, errExtra := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra, mm, dcExtra)
			if errExtra != nil || !okExtra || affectedOf(t, respExtra) != 0 {
				t.Fatalf("loopskip pause 2 extra want 0, got ok=%v err=%v miss=%s", okExtra, errExtra, missExtra)
			}
		})

		// 6. Exact live loopskip- sequence (pause 2=[0] left out at replay,
		//    pause 3=[3,2,0], pause 4=[0]): pause 3 must get its own [3,2,0]
		//    (NOT pause 2's 0) and pause 4 must get its own [0] (NOT looping on
		//    pause 3's 3).
		t.Run("loopskip_p2_skipped_p3_320_p4_0_"+mode, func(t *testing.T) {
			w4 := []models.TestWindow{
				{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
				{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
				{TestCase: "T3", Start: t0.Add(50 * time.Second), End: t0.Add(55 * time.Second)},
				{TestCase: "T4", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
			}
			mocks := []*models.Mock{
				mkDelMock("p2-0", isExec, sql3, 0, w4[1].End.Add(2*time.Second), 1, false),
				mkDelMock("p3-1", isExec, sql3, 3, w4[2].End.Add(2*time.Second), 2, false),
				mkDelMock("p3-2", isExec, sql3, 2, w4[2].End.Add(2*time.Second+10*time.Millisecond), 3, false),
				mkDelMock("p3-3", isExec, sql3, 0, w4[2].End.Add(2*time.Second+20*time.Millisecond), 4, false),
				mkDelMock("p4-0", isExec, sql3, 0, w4[3].End.Add(2*time.Second), 5, false),
			}
			poolNames := []string{"p2-0", "p3-1", "p3-2", "p3-3", "p4-0"}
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
			pw, err := proxy.NewExactPoolWindow(disk, 256<<10, poolNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(w4)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.StageExactBackground("")
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			// Advance through T1, T2 (skip pause 2!), T3 -> pause 3.
			for i := 0; i < 3; i++ {
				mm.ServeExactTest(w4[i].TestCase, nil)
				mm.ReleaseExactTest(w4[i].TestCase, w4[i].End)
			}
			mm.ServeExactPool("p3", poolNames)

			var gotP3 []uint64
			for iter := 0; iter < 10; iter++ {
				req, dc := mkLiveDel(isExec, sql3)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("p3 iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				gotP3 = append(gotP3, aff)
				if aff == 0 {
					break
				}
			}
			if len(gotP3) != 3 || gotP3[0] != 3 || gotP3[1] != 2 || gotP3[2] != 0 {
				t.Fatalf("pause 3 want [3 2 0], got %v", gotP3)
			}
			if mm.MockSpent("p2-0") {
				t.Fatalf("pause 3 must NOT consume skipped pause-2 recording p2-0")
			}

			// Advance through T4 -> pause 4: must get [0] in 1 call (never looping on 3).
			mm.ServeExactTest(w4[3].TestCase, nil)
			mm.ReleaseExactTest(w4[3].TestCase, w4[3].End)
			mm.ServeExactPool("p4", poolNames)

			var gotP4 []uint64
			for iter := 0; iter < 10; iter++ {
				req, dc := mkLiveDel(isExec, sql3)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("p4 iter %d: ok=%v err=%v miss=%s", iter+1, ok, err, miss)
				}
				aff := affectedOf(t, resp)
				gotP4 = append(gotP4, aff)
				if aff == 0 {
					break
				}
			}
			if len(gotP4) != 1 || gotP4[0] != 0 {
				t.Fatalf("pause 4 want [0] (1 call), got %v", gotP4)
			}
		})

		// Subtest 7: Resident RAM own-pause recordings (3, 2, 0) stay in the
		// RAM snapshot with isMySQLOutsideMockUsed==true after being consumed;
		// calls 4 & 5 must keep repeating the own pause's LAST receipt (0),
		// never regressing to the first used receipt (3).
		t.Run("own_pause_resident_used_repeats_last_zero_"+mode, func(t *testing.T) {
			const sqlRes = "DELETE FROM resident_batch_q WHERE status = 'old' LIMIT 100"
			p1 := windows[0].End.Add(2 * time.Second)
			mocks := []*models.Mock{
				mkDelMock("res-p1-1", isExec, sqlRes, 3, p1, 1, false),
				mkDelMock("res-p1-2", isExec, sqlRes, 2, p1.Add(10*time.Millisecond), 2, false),
				mkDelMock("res-p1-3", isExec, sqlRes, 0, p1.Add(20*time.Millisecond), 3, false),
			}
			poolNames := []string{"res-p1-1", "res-p1-2", "res-p1-3"}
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
			pw, err := proxy.NewExactPoolWindow(disk, 4<<20, poolNames, false, t0, zap.NewNop())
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
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactPool("p1", poolNames)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			want := []uint64{3, 2, 0, 0, 0}
			for i, w := range want {
				req, dc := mkLiveDel(isExec, sqlRes)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("call %d: want aff=%d, got ok=%v err=%v miss=%s", i+1, w, ok, err, miss)
				}
				if got := affectedOf(t, resp); got != w {
					t.Fatalf("call %d: want aff=%d, got %d", i+1, w, got)
				}
			}
		})
	}
}
