package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkRow139ExecAuditMock(name string, idVal int64, lastInsertID uint64, at time.Time, marked bool) *models.Mock {
	const sqlText = "INSERT INTO audit (id, actor, action) VALUES (?, ?, ?)"
	m := mkAutoLearnExecMockWithAuth(name, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: idVal},
		{Type: uint16(mysql.FieldTypeString), Value: "alice"},
		{Type: uint16(mysql.FieldTypeString), Value: "order.paid"},
	}, 1, at, "shop", "root")
	if len(m.Spec.MySQLResponses) > 0 {
		if okPkt, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okPkt != nil {
			okPkt.LastInsertID = lastInsertID
		}
	}
	if marked {
		m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
	}
	return m
}

func okLastInsertIDOf(resp *mysql.Response) uint64 {
	if resp == nil {
		return 0
	}
	if okPkt, ok := resp.Message.(*mysql.OKPacket); ok && okPkt != nil {
		return okPkt.LastInsertID
	}
	return 0
}

type row139OutsideDb struct {
	*proxy.MockManager
	pool []*models.Mock
}

func (d *row139OutsideDb) HoldToRound(integrations.CallRound) (integrations.MockMemDb, func() bool) {
	return d, func() bool { return false }
}

func (d *row139OutsideDb) IsOutsideTest() bool { return true }

func (d *row139OutsideDb) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	var out []*models.Mock
	for _, m := range d.pool {
		if m != nil && (kind == "" || m.Kind == kind) {
			out = append(out, m)
		}
	}
	return out, nil, true
}

func (d *row139OutsideDb) OutsidePoolRevision(models.Kind) uint64 { return 0 }

func TestMySQLRow139_ExactFirstAndKnownCallBlocksMarkTheft(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)
	defaultEng := replayer.NoiseEngineForTest(false, false)

	t.Run("exact_unowned_beats_own_marked_exec", func(t *testing.T) {
		const sqlText = "INSERT INTO audit (id, actor, action) VALUES (?, ?, ?)"
		mOwnMarked := mkRow139ExecAuditMock("m-own-id7", 7, 7, t0, true)
		mUnownedExact := mkRow139ExecAuditMock("m-unowned-id9", 9, 9, t0.Add(-5*time.Second), false)
		mUnownedExact.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{Start: winStart, End: winEnd}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnMarked, mUnownedExact} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnMarked}, []*models.Mock{mUnownedExact}, winStart, winEnd)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "order.paid"},
		}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
		if err != nil || !ok {
			t.Fatalf("exact unowned exec must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		if got := okLastInsertIDOf(resp); got != 9 {
			t.Fatalf("got last_insert_id=%d, want 9 (exact unowned mock, not own marked mock 7)", got)
		}
	})

	t.Run("known_no_test_call_blocks_own_mark_and_shape_noise_theft", func(t *testing.T) {
		const sqlText = "INSERT INTO audit (id, actor, action) VALUES (?, ?, ?)"
		mOwnMarked := mkRow139ExecAuditMock("m-own-id7", 7, 7, t0, true)
		mNoTestExact := mkRow139ExecAuditMock("m-notest-id81", 81, 81, t0.Add(2*time.Minute), false)
		mUnownedOther := mkRow139ExecAuditMock("m-unowned-id70", 70, 70, t0.Add(-5*time.Second), false)
		mUnownedOther.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{Start: winStart, End: winEnd}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnMarked, mUnownedOther, mNoTestExact} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.ServeExactPool(models.PoolKeyNone, []string{mUnownedOther.Name})
		mm.SetMocksWithWindow([]*models.Mock{mOwnMarked}, []*models.Mock{mUnownedOther}, winStart, winEnd)
		mm.ServeExactTest("tc-r139-known-no-theft", []*models.Mock{mOwnMarked})

		// Live asks for id=81 (which exists in the recorded set belonging to NO test).
		// Must NEVER steal mOwnMarked (7) or mUnownedOther (70) via noise marks / sole-own / shapeNoise:
		// 1st call may either refuse or serve the exact no-test mock (81) once; once spent, 2nd call MUST refuse.
		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(81)},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "order.paid"},
		}, "shop", "root")
		resp, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ok && okLastInsertIDOf(resp) != 81 {
			t.Fatalf("known no-test call id=81 must not steal wrong id=%d via noise mark / sole-own / shapeNoise", okLastInsertIDOf(resp))
		}
		resp2, ok2, _, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
		if err2 != nil {
			t.Fatalf("unexpected error on 2nd call: %v", err2)
		}
		if ok2 {
			t.Fatalf("after no-test id=81 is spent/unavailable, must refuse instead of stealing wrong id=%d", okLastInsertIDOf(resp2))
		}
	})

	t.Run("outside_second_look_blocks_known_id_theft_and_keeps_ledger_across_test_boundary", func(t *testing.T) {
		const sqlText = "INSERT INTO audit (id, actor, action) VALUES (?, ?, ?)"
		mOwnMarked := mkRow139ExecAuditMock("m-own-id1", 1, 1, t0, true)
		mUnowned70 := mkRow139ExecAuditMock("m-unowned-id70", 70, 70, t0.Add(-5*time.Second), false)
		mUnowned70.TestModeInfo.Lifetime = models.LifetimeSession
		mNoTest81 := mkRow139ExecAuditMock("m-notest-id81", 81, 81, t0.Add(2*time.Minute), false)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{Start: winStart, End: winEnd}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnMarked, mUnowned70, mNoTest81} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetUnFilteredMocks([]*models.Mock{mUnowned70})
		db := &row139OutsideDb{MockManager: mm, pool: []*models.Mock{mUnowned70}}

		// Live outside call asks for id=81 (known in SetRecordedAll): must be
		// refused, never served mUnowned70 (id=70) via outsideSecondLook scorePick.
		req81, dctx81 := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(81)},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "order.paid"},
		}, "shop", "root")
		if resp, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req81, db, dctx81, defaultEng); err != nil || ok {
			t.Fatalf("outside call id=81 must not steal id=%d (ok=%v err=%v)", okLastInsertIDOf(resp), ok, err)
		}

		// Exact call id=70 succeeds once, then survives a mid-set SetFilteredMocks
		// (test boundary advancing RecordedSetGen without bumping StagingEpoch) and
		// stays refused on a second call.
		req70, dctx70 := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(70)},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "order.paid"},
		}, "shop", "root")
		if resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req70, db, dctx70, defaultEng); err != nil || !ok || okLastInsertIDOf(resp) != 70 {
			t.Fatalf("first exact id=70 outside: want 70, got ok=%v id=%d err=%v miss=%s", ok, okLastInsertIDOf(resp), err, miss)
		}
		mm.SetFilteredMocks([]*models.Mock{mOwnMarked})
		if resp, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req70, db, dctx70, defaultEng); err != nil || ok {
			t.Fatalf("repeat id=70 after SetFilteredMocks must stay refused, got ok=%v id=%d err=%v", ok, okLastInsertIDOf(resp), err)
		}
	})

	t.Run("exact_unowned_beats_own_marked_query", func(t *testing.T) {
		mOwnMarked := mkAutoLearnQueryMock("m-q-own-7", "INSERT INTO audit (id, actor) VALUES (7, 'alice')", 7, t0)
		mOwnMarked.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mUnownedExact := mkAutoLearnQueryMock("m-q-unowned-9", "INSERT INTO audit (id, actor) VALUES (9, 'alice')", 9, t0.Add(-5*time.Second))
		mUnownedExact.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{Start: winStart, End: winEnd}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mOwnMarked, mUnownedExact} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnMarked}, []*models.Mock{mUnownedExact}, winStart, winEnd)

		req, dctx := mkAutoLearnQueryLive("INSERT INTO audit (id, actor) VALUES (9, 'alice')")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
		if err != nil || !ok {
			t.Fatalf("exact unowned query must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		if got := okRowsOf(resp); got != 9 {
			t.Fatalf("got okRows=%d, want 9 (exact unowned query, not own marked 7)", got)
		}
	})
}

func TestMySQLRow146_UsedOutsideNonPureWriteRefusedPureOKRepeats(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	defaultEng := replayer.NoiseEngineForTest(false, false)

	t.Run("non_pure_write_with_insert_id_refused_on_repeat_outside", func(t *testing.T) {
		const sqlText = "INSERT INTO audit (id, actor, action) VALUES (?, ?, ?)"
		m := mkRow139ExecAuditMock("m-out-id70", 70, 70, t0, false)
		m.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetUnFilteredMocks([]*models.Mock{m})
		db := &row139OutsideDb{MockManager: mm, pool: []*models.Mock{m}}

		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(70)},
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeString), Value: "order.paid"},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, db, dctx, defaultEng)
		if err1 != nil || !ok1 || okLastInsertIDOf(resp1) != 70 {
			t.Fatalf("first outside write must return 70 (ok=%v id=%d err=%v miss=%s)", ok1, okLastInsertIDOf(resp1), err1, miss1)
		}
		resp2, ok2, _, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, db, dctx, defaultEng)
		if err2 != nil {
			t.Fatalf("unexpected err on repeat: %v", err2)
		}
		if ok2 {
			t.Fatalf("used-up outside write with LastInsertID=70 must be refused on repeat, got id=%d", okLastInsertIDOf(resp2))
		}
	})

	t.Run("pure_ok_write_without_insert_id_repeats_outside", func(t *testing.T) {
		const sqlText = "UPDATE heartbeats SET beat = ? WHERE svc = ?"
		m := mkAutoLearnExecMockWithAuth("m-out-pureok", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
		}, 1, t0, "shop", "root")
		if len(m.Spec.MySQLResponses) > 0 {
			if okPkt, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okPkt != nil {
				okPkt.LastInsertID = 0
			}
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetUnFilteredMocks([]*models.Mock{m})
		db := &row139OutsideDb{MockManager: mm, pool: []*models.Mock{m}}

		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
		}, "shop", "root")
		for attempt := 1; attempt <= 2; attempt++ {
			_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, db, dctx, defaultEng)
			if err != nil || !ok {
				t.Fatalf("pure-OK write attempt %d must repeat outside (ok=%v err=%v miss=%s)", attempt, ok, err, miss)
			}
		}
	})
}

func TestMySQLHuntF2_EqualMeasuredLeafDoesNotReorderMarkedInserts(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)
	defaultEng := replayer.NoiseEngineForTest(false, false)

	const sqlText = "INSERT INTO signup_events (nickname, duration_ms) VALUES (?, ?)"
	m1 := mkAutoLearnExecMockWithAuth("m-f2-1", sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "alice"},
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5)},
	}, 101, t0, "shop", "root")
	m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
	m2 := mkAutoLearnExecMockWithAuth("m-f2-2", sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "bob"},
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(3)},
	}, 102, t0.Add(time.Second), "shop", "root")
	m2.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}

	mm := makeFilledExactMySQLManager(t, "tc-hunt-f2-duration-ms", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)

	for i, call := range []struct {
		nick   string
		dur    int64
		wantID uint64
	}{{"carol", 3, 101}, {"dave", 5, 102}} {
		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: call.nick},
			{Type: uint16(mysql.FieldTypeLongLong), Value: call.dur},
		}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
		if err != nil || !ok {
			t.Fatalf("call %d (%s,%d): must be served (ok=%v err=%v miss=%s)", i+1, call.nick, call.dur, ok, err, miss)
		}
		if got := okRowsOf(resp); got != call.wantID {
			t.Fatalf("call %d (%s,%d): got id=%d, want %d (equal duration_ms must not reorder marked inserts)", i+1, call.nick, call.dur, got, call.wantID)
		}
	}
}
