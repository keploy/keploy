package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func sysVarProbeResponse() mysql.Response {
	col := func(name string) *mysql.ColumnDefinition41 {
		return &mysql.ColumnDefinition41{
			Header:       mysql.Header{SequenceID: 2},
			Catalog:      "def",
			Name:         name,
			OrgName:      name,
			FixedLength:  0x0c,
			CharacterSet: 0x21,
			ColumnLength: 256,
			Type:         0xfd,
			Filler:       []byte{0x00, 0x00},
		}
	}
	trs := &mysql.TextResultSet{
		ColumnCount: 2,
		Columns:     []*mysql.ColumnDefinition41{col("transaction_isolation"), col("@@sql_mode")},
		Rows: []*mysql.TextRow{{
			Header: mysql.Header{SequenceID: 3},
			Values: []mysql.ColumnEntry{
				{Type: mysql.FieldTypeVarString, Value: "REPEATABLE-READ"},
				{Type: mysql.FieldTypeVarString, Value: "STRICT_TRANS_TABLES"},
			},
		}},
		FinalResponse: &mysql.GenericResponse{
			Type: "OK",
			Data: []byte{0x07, 0x00, 0x00, 0x05, 0xfe, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00},
		},
	}
	return mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "TextResultSet"},
			Message: trs,
		},
	}
}

func textRowResp(colName, val string) mysql.Response {
	trs := &mysql.TextResultSet{
		ColumnCount: 1,
		Columns: []*mysql.ColumnDefinition41{{
			Header:       mysql.Header{SequenceID: 2},
			Catalog:      "def",
			Name:         colName,
			OrgName:      colName,
			FixedLength:  0x0c,
			CharacterSet: 0x21,
			ColumnLength: 256,
			Type:         0xfd,
			Filler:       []byte{0x00, 0x00},
		}},
		Rows: []*mysql.TextRow{{
			Header: mysql.Header{SequenceID: 3},
			Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeVarString, Value: val}},
		}},
	}
	return mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "TextResultSet"},
			Message: trs,
		},
	}
}

func firstTextRowVal(resp *mysql.Response) string {
	if resp == nil {
		return ""
	}
	trs, ok := resp.Message.(*mysql.TextResultSet)
	if !ok || trs == nil || len(trs.Rows) == 0 || len(trs.Rows[0].Values) == 0 {
		return ""
	}
	s, _ := trs.Rows[0].Values[0].Value.(string)
	return s
}

// TestMySQL_OutsidePlainOKWriteMatchesReleasedBehavior verifies equal plain-OK
// writes outside tests match the released version:
//   - per-test startup recordings: answered up to the startup count per pause
//     (restored at each test), refused once all startup copies in that pause
//     are spent;
//   - legacy session-lifetime recordings without a stated per-test lifetime:
//     never exhausted at startup or in gaps;
//   - writes with a non-zero LastInsertID still refuse once spent.
func TestMySQL_OutsidePlainOKWriteMatchesReleasedBehavior(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("two_startup_pertest_plain_ok_copies_restored_per_test", func(t *testing.T) {
		const q = "UPDATE leader SET seen = NOW() WHERE id = 1"
		meta := map[string]string{"connID": "c1", "scope": "startup", models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		m1 := nbMock("boot-upd-1", 1, models.LifetimePerTest, meta, recBase, nbQueryReq(q), nbOKResp("ok-1", 0))
		m2 := nbMock("boot-upd-2", 2, models.LifetimePerTest, meta, recBase.Add(time.Millisecond), nbQueryReq(q), nbOKResp("ok-2", 0))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		windows := []models.TestWindow{
			{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
			{Start: recBase.Add(30 * time.Second), End: recBase.Add(40 * time.Second)},
			{Start: recBase.Add(50 * time.Second), End: recBase.Add(60 * time.Second)},
			{Start: recBase.Add(70 * time.Second), End: recBase.Add(80 * time.Second)},
		}
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, windows[0].Start, windows[0].End)
		mm.SeedRecordedWindows(windows)
		mm.ServeExactPool("startup", []string{m1.Name, m2.Name})

		// Startup: both recorded copies answer in order; a 3rd startup call is refused.
		for i, want := range []string{"ok-1", "ok-2"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
			if err != nil || !ok || r == nil || r.Payload != want {
				t.Fatalf("startup call %d: want %s, got ok=%v resp=%v err=%v miss=%s", i+1, want, ok, r, err, miss)
			}
		}
		if r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil); err3 != nil || ok3 || r3 != nil {
			t.Fatalf("startup call 3: want refused after 2 startup copies spent, got ok=%v resp=%v err=%v", ok3, r3, err3)
		}

		// Run tests T1..T3; startup copies are restored on test open.
		for i := 0; i < 3; i++ {
			tn := fmt.Sprintf("T%d", i+1)
			mm.ServeExactTest(tn, nil)
			mm.ReleaseExactTest(tn, windows[i].Start.Add(time.Second))
		}
		mm.ServeExactPool("gap-3", []string{m1.Name, m2.Name})

		// Pause after T3: BOTH workers tick in the same pause -> both answered in order; 3rd refused.
		for i, want := range []string{"ok-1", "ok-2"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
			if err != nil || !ok || r == nil || r.Payload != want {
				t.Fatalf("pause-3 call %d: want %s (2 copies restored), got ok=%v resp=%v err=%v miss=%s", i+1, want, ok, r, err, miss)
			}
		}
		if r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil); err3 != nil || ok3 || r3 != nil {
			t.Fatalf("pause-3 call 3: want refused after both restored copies spent, got ok=%v resp=%v err=%v", ok3, r3, err3)
		}

		// Test T4 restores both copies again for pause 4.
		mm.ServeExactTest("T4", nil)
		mm.ReleaseExactTest("T4", windows[3].Start.Add(time.Second))
		mm.ServeExactPool("gap-4", []string{m1.Name, m2.Name})
		for i, want := range []string{"ok-1", "ok-2"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
			if err != nil || !ok || r == nil || r.Payload != want {
				t.Fatalf("pause-4 call %d: want %s after T4 restore, got ok=%v resp=%v err=%v miss=%s", i+1, want, ok, r, err, miss)
			}
		}
	})

	t.Run("two_startup_worker_scope_plain_ok_refuses_third_at_startup_repeats_in_gap", func(t *testing.T) {
		const q = "INSERT INTO job_log (k, payload) VALUES ('boot', 'init')"
		for _, tc := range []struct {
			name     string
			lifetime models.Lifetime
			metaLife string
			derive   bool
		}{
			{name: "per_test", lifetime: models.LifetimePerTest, metaLife: models.MetadataLifetimePerTest},
			{name: "no_lifetime", lifetime: models.LifetimePerTest, metaLife: "", derive: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				meta := map[string]string{"connID": "c1", "type": "mocks"}
				if tc.metaLife != "" {
					meta[models.MetadataLifetimeKey] = tc.metaLife
				}
				w1 := nbMock("w-boot-1", 1, tc.lifetime, meta, recBase, nbQueryReq(q), nbOKResp("W1", 0))
				w2 := nbMock("w-boot-2", 2, tc.lifetime, meta, recBase.Add(time.Millisecond), nbQueryReq(q), nbOKResp("W2", 0))
				if tc.derive {
					w1.TestModeInfo.Lifetime = 0
					w1.TestModeInfo.LifetimeDerived = false
					w1.DeriveLifetime()
					w2.TestModeInfo.Lifetime = 0
					w2.TestModeInfo.LifetimeDerived = false
					w2.DeriveLifetime()
				}
				t1m := nbMock("t1-read", 3, models.LifetimePerTest, map[string]string{"connID": "c1", "type": "mocks"}, recBase.Add(15*time.Second), nbQueryReq("SELECT 1"), nbOKResp("T1", 0))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetMocksWithWindow(nil, []*models.Mock{w1, w2, t1m}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
				mm.ServeExactWorker([]string{w1.Name, w2.Name})
				mm.ServeExactPool("startup", nil)

				// Startup: W1, then W2, then 3rd equal write MUST be refused.
				for i, want := range []string{"W1", "W2"} {
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
					if err != nil || !ok || r == nil || r.Payload != want {
						t.Fatalf("startup call %d: want %s, got ok=%v resp=%v err=%v miss=%s", i+1, want, ok, r, err, miss)
					}
				}
				if r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil); err3 != nil || ok3 || r3 != nil {
					t.Fatalf("startup call 3: worker-scope non-session write must refuse 3rd startup call, got ok=%v resp=%v err=%v", ok3, r3, err3)
				}

				// Gap after test-1: equal write repeats W2 once in the gap.
				mm.ServeExactTest("T1", []*models.Mock{t1m})
				mm.ReleaseExactTest("T1", recBase.Add(20*time.Second))
				mm.ServeExactPool("", nil)
				rg, okg, missg, errg := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
				if errg != nil || !okg || rg == nil || rg.Payload != "W2" {
					t.Fatalf("gap call: want W2 repeat, got ok=%v resp=%v err=%v miss=%s", okg, rg, errg, missg)
				}
			})
		}
	})

	t.Run("session_lifetime_plain_ok_never_exhausted_at_startup_or_gap", func(t *testing.T) {
		const q = "UPDATE leader SET seen = NOW() WHERE id = 1"
		m := nbMock("legacy-upd", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "startup"}, recBase, nbQueryReq(q), nbOKResp("ok-legacy", 0))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactPool("startup", []string{m.Name})

		// Startup: 3 equal calls all answered (session lifetime is never exhausted).
		for i := 1; i <= 3; i++ {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
			if err != nil || !ok || r == nil || r.Payload != "ok-legacy" {
				t.Fatalf("startup call %d: want ok-legacy, got ok=%v resp=%v err=%v miss=%s", i, ok, r, err, miss)
			}
		}

		// Gap after T1: 3 equal calls all answered.
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(11*time.Second))
		mm.ServeExactPool("gap-1", []string{m.Name})
		for i := 1; i <= 3; i++ {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
			if err != nil || !ok || r == nil || r.Payload != "ok-legacy" {
				t.Fatalf("gap call %d: want ok-legacy, got ok=%v resp=%v err=%v miss=%s", i, ok, r, err, miss)
			}
		}
	})

	t.Run("nonzero_last_insert_id_still_refused_once_spent", func(t *testing.T) {
		const q = "INSERT INTO job_runs (name) VALUES ('cleanup')"
		m := nbMock("boot-ins", 1, models.LifetimeSession, map[string]string{"connID": "c1", "scope": "startup"}, recBase, nbQueryReq(q), nbOKResp("ok-id-42", 42))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactPool("startup", []string{m.Name})

		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-id-42" {
			t.Fatalf("call 1: want ok-id-42, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, nil); err2 != nil || ok2 || r2 != nil {
			t.Fatalf("call 2: non-zero LastInsertID write must not repeat, got ok=%v resp=%v err=%v", ok2, r2, err2)
		}
	})
}

// TestMySQL_UnrecordedSingleSysVarReadFromProbe verifies that an unrecorded
// single system-variable read (e.g. SELECT @@session.transaction_isolation) is
// answered from the recorded connection-setup probe through matchCommand under
// exact serving at startup, between tests, inside a test with >=16 session
// recordings (in-test shape snapshot path), and via second look.
func TestMySQL_UnrecordedSingleSysVarReadFromProbe(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const probeSQL = "SELECT @@session.auto_increment_increment AS auto_increment_increment, @@transaction_isolation AS transaction_isolation, @@sql_mode AS sql_mode"
	const liveIsoSQL = "SELECT @@session.transaction_isolation"
	const liveModeSQL = "SELECT @@sql_mode"

	buildPool := func(extraCount int) ([]*models.Mock, []string) {
		mocks := make([]*models.Mock, 0, extraCount+1)
		names := make([]string, 0, extraCount+1)
		probe := nbMock("conn-probe", 1, models.LifetimeSession, map[string]string{
			"connID":                   "c1",
			"scope":                    "startup",
			models.MetadataLifetimeKey: models.MetadataLifetimeSession,
		}, recBase, nbQueryReq(probeSQL), sysVarProbeResponse())
		mocks = append(mocks, probe)
		names = append(names, probe.Name)
		for i := 0; i < extraCount; i++ {
			nm := fmt.Sprintf("sess-filler-%02d", i)
			q := fmt.Sprintf("SELECT val_%02d FROM sess_cfg_%02d WHERE id = %d", i, i, i+1)
			m := nbMock(nm, i+2, models.LifetimeSession, map[string]string{
				"connID":                   "c1",
				"scope":                    "startup",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			}, recBase.Add(time.Duration(i+1)*time.Millisecond), nbQueryReq(q), textRowResp("val", fmt.Sprintf("v-%02d", i)))
			mocks = append(mocks, m)
			names = append(names, nm)
		}
		return mocks, names
	}

	newDC := func() *wire.DecodeContext {
		return &wire.DecodeContext{
			ServerCaps: wire.CLIENT_DEPRECATE_EOF,
			ClientCaps: wire.CLIENT_DEPRECATE_EOF,
		}
	}

	t.Run("at_app_start_and_between_tests", func(t *testing.T) {
		mocks, names := buildPool(10)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, mocks, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactPool("startup", names)

		// At app start: unrecorded single var read resolved from probe.
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(liveIsoSQL), mm, newDC())
		if err != nil || !ok || firstTextRowVal(r) != "REPEATABLE-READ" {
			t.Fatalf("at_app_start: want REPEATABLE-READ, got ok=%v val=%q err=%v miss=%s", ok, firstTextRowVal(r), err, miss)
		}

		// Between tests: unrecorded single var read resolved from probe.
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(11*time.Second))
		mm.ServeExactPool("gap-1", names)

		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(liveModeSQL), mm, newDC())
		if err2 != nil || !ok2 || firstTextRowVal(r2) != "STRICT_TRANS_TABLES" {
			t.Fatalf("between_tests: want STRICT_TRANS_TABLES, got ok=%v val=%q err=%v miss=%s", ok2, firstTextRowVal(r2), err2, miss2)
		}
	})

	t.Run("inside_test_with_20_session_recordings", func(t *testing.T) {
		mocks, _ := buildPool(20)
		ownMock := nbMock("t1-own", 100, models.LifetimePerTest, map[string]string{"connID": "c1", models.MetadataLifetimeKey: models.MetadataLifetimePerTest}, recBase.Add(12*time.Second), nbQueryReq("SELECT id FROM orders WHERE id = 7"), textRowResp("id", "7"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{ownMock}, mocks, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactTest("T1", []*models.Mock{ownMock})

		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(liveIsoSQL), mm, newDC())
		if err != nil || !ok || firstTextRowVal(r) != "REPEATABLE-READ" {
			t.Fatalf("inside_test: want REPEATABLE-READ, got ok=%v val=%q err=%v miss=%s", ok, firstTextRowVal(r), err, miss)
		}
	})
}

// TestMySQL_HiddenBackgroundRetryDoesNotPoisonSessionShapeSnapshot verifies
// that when a test's repeated own data read triggers background hiding and
// retries through the in-test session-shape snapshot, the cached snapshot is
// never built from the reduced hidden view, so a subsequent worker text poll
// with a moved timestamp in the same test still matches its background mock.
func TestMySQL_HiddenBackgroundRetryDoesNotPoisonSessionShapeSnapshot(t *testing.T) {
	ctx := context.Background()
	nowUTC := time.Now().UTC().Truncate(time.Second)
	recBase := nowUTC.Add(-2 * time.Minute)
	t1Start := recBase.Add(10 * time.Second)
	t1End := recBase.Add(20 * time.Second)
	t2Start := recBase.Add(30 * time.Second)
	t2End := recBase.Add(40 * time.Second)

	const sharedDataReadSQL = "SELECT cfg_val FROM app_flags WHERE k = 'feature_x'"
	pollRecSQL := fmt.Sprintf("SELECT id FROM jobs WHERE run_at <= '%s'", t2Start.Add(3*time.Second).Format("2006-01-02 15:04:05"))
	pollLiveSQL := fmt.Sprintf("SELECT id FROM jobs WHERE run_at <= '%s'", nowUTC.Format("2006-01-02 15:04:05"))

	ownRead := nbMock("t2-flag", 1, models.LifetimePerTest,
		map[string]string{"connID": "c1", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
		t2Start.Add(time.Second), nbQueryReq(sharedDataReadSQL), textRowResp("cfg_val", "own-on"))

	// Worker mocks recorded during T2 (after windowStart so in the session
	// tier rather than startup, and before T2.End so not ahead during T2).
	bgRead := nbMock("bg-flag", 2, models.LifetimeSession,
		map[string]string{"connID": "c2", "scope": "worker"},
		t2Start.Add(2*time.Second), nbQueryReq(sharedDataReadSQL), textRowResp("cfg_val", "bg-off"))

	bgPoll := nbMock("bg-poll", 3, models.LifetimeSession,
		map[string]string{"connID": "c2", "scope": "worker"},
		t2Start.Add(3*time.Second), nbQueryReq(pollRecSQL), textRowResp("id", "job-99"))

	unfiltered := make([]*models.Mock, 0, 22)
	unfiltered = append(unfiltered, bgRead, bgPoll)
	for i := 0; i < 20; i++ {
		nm := fmt.Sprintf("sess-ping-%02d", i)
		q := fmt.Sprintf("SELECT %d", i+10)
		unfiltered = append(unfiltered, nbMock(nm, i+10, models.LifetimeSession,
			map[string]string{"connID": "c1", "scope": "startup"},
			recBase.Add(time.Duration(i+3)*time.Millisecond), nbQueryReq(q), textRowResp("n", fmt.Sprintf("%d", i+10))))
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow([]*models.Mock{ownRead}, unfiltered, t2Start, t2End)
	mm.SeedRecordedWindows([]models.TestWindow{
		{Start: t1Start, End: t1End},
		{Start: t2Start, End: t2End},
	})
	mm.ServeExactWorker([]string{bgRead.Name, bgPoll.Name})
	mm.ServeExactTest("T2", []*models.Mock{ownRead})

	// 1. T2 consumes its own data read.
	r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sharedDataReadSQL), mm, nil)
	if err1 != nil || !ok1 || firstTextRowVal(r1) != "own-on" {
		t.Fatalf("own read 1: want own-on, got ok=%v val=%q err=%v miss=%s", ok1, firstTextRowVal(r1), err1, miss1)
	}

	// 2. Repeated equal data read inside T2: keyed pass finds bgRead, consume
	// door refuses and hides background, retry builds/reads session snapshot,
	// and call answers from T2's own last answer without moving SharedGen.
	r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sharedDataReadSQL), mm, nil)
	if err2 != nil || !ok2 || firstTextRowVal(r2) != "own-on" {
		t.Fatalf("own read 2 (hidden-bg retry): want own-on, got ok=%v val=%q err=%v miss=%s", ok2, firstTextRowVal(r2), err2, miss2)
	}

	// 3. Background worker poll with moved timestamp in the same test must
	// still see bgPoll and be answered (never poisoned by reduced snapshot).
	r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pollLiveSQL), mm, nil)
	if err3 != nil || !ok3 || firstTextRowVal(r3) != "job-99" {
		t.Fatalf("worker poll after hidden-bg retry: want job-99, got ok=%v val=%q err=%v miss=%s", ok3, firstTextRowVal(r3), err3, miss3)
	}
}
