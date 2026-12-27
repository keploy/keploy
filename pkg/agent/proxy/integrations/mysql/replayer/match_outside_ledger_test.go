package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type outsidePoolExactOffDb struct {
	*proxy.MockManager
}

func (d *outsidePoolExactOffDb) HoldToRound(integrations.CallRound) (integrations.MockMemDb, func() bool) {
	return d, func() bool { return false }
}

func (d *outsidePoolExactOffDb) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	filt, err := d.GetFilteredMocks()
	if err != nil {
		return nil, nil, true
	}
	var out []*models.Mock
	for _, m := range filt {
		if m != nil && (kind == "" || m.Kind == kind) {
			out = append(out, m)
		}
	}
	return out, nil, true
}

func (d *outsidePoolExactOffDb) OutsidePoolRevision(models.Kind) uint64 { return 0 }

// TestMySQLOutsideLedger_ReleasedModeConsumesMocksNormally verifies that when
// exact matching is off (released mode), neither the outside changed-call
// ledger nor the foreign-user shadow ledger bypasses normal mock consumption.
func TestMySQLOutsideLedger_ReleasedModeConsumesMocksNormally(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("foreign_user_in_window_consumes_when_exact_matching_off", func(t *testing.T) {
		const q = "SELECT val FROM cfg WHERE k = 'a'"
		mAliceSeed := nbMock("rel-alice-seed", 1, models.LifetimeSession,
			map[string]string{"connID": "c-a", "database": "shop", "user": "alice"},
			t0.Add(-2*time.Second), nbQueryReq("SELECT 1"), nbRowResp("seed", "1"))
		mBob1 := nbMock("rel-bob-1", 2, models.LifetimePerTest,
			map[string]string{"connID": "c-b", "database": "shop", "user": "bob"},
			t0.Add(1*time.Second), nbQueryReq(q), nbRowResp("bob-1", "1"))
		mBob1.TestModeInfo.IsFiltered = true
		mBob2 := nbMock("rel-bob-2", 3, models.LifetimePerTest,
			map[string]string{"connID": "c-b", "database": "shop", "user": "bob"},
			t0.Add(2*time.Second), nbQueryReq(q), nbRowResp("bob-2", "2"))
		mBob2.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mAliceSeed, mBob1, mBob2} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mBob1, mBob2}, []*models.Mock{mAliceSeed}, t0, t0.Add(5*time.Second))

		aliceDC := &wire.DecodeContext{Database: "shop", Username: "alice"}
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, aliceDC)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "bob-1" {
			t.Fatalf("call 1: want bob-1, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, aliceDC)
		if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "bob-2" {
			t.Fatalf("call 2: want bob-2 (bob-1 must be consumed in released mode), got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
		}
		if rem, err := mm.GetFilteredMocks(); err != nil || len(rem) != 0 {
			t.Fatalf("remaining filtered mocks after 2 calls = %d (err=%v), want 0", len(rem), err)
		}
	})

	t.Run("outside_wrapper_consumes_when_exact_matching_off", func(t *testing.T) {
		const q = "SELECT val FROM cfg WHERE k = 'a'"
		m1 := nbMock("rel-out-1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop_prod"},
			t0.Add(1*time.Second), nbQueryReq(q), nbRowResp("out-1", "1"))
		m1.TestModeInfo.IsFiltered = true
		m2 := nbMock("rel-out-2", 2, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop_prod"},
			t0.Add(2*time.Second), nbQueryReq(q), nbRowResp("out-2", "2"))
		m2.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, t0, t0.Add(5*time.Second))
		db := &outsidePoolExactOffDb{MockManager: mm}

		renamedDC := &wire.DecodeContext{Database: "shop_ci"}
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), db, renamedDC)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "out-1" {
			t.Fatalf("call 1: want out-1, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), db, renamedDC)
		if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "out-2" {
			t.Fatalf("call 2: want out-2 (out-1 must be consumed in released mode), got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
		}
		if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), db, renamedDC); err3 != nil || ok3 || resp3 != nil {
			t.Fatalf("call 3 after both mocks consumed: want miss, got ok=%v resp=%v err=%v", ok3, resp3, err3)
		}
	})
}

// TestMySQLOutsideLedger_RenamedAuthAdvancesInRecordedOrder verifies that under
// exact matching outside a test with a renamed database or login user, repeated
// calls advance through recorded order (1 -> 2 -> 3 -> 3 -> 3) on the second
// ledger while leaving the recordings free for the original recorded identity.
func TestMySQLOutsideLedger_RenamedAuthAdvancesInRecordedOrder(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("renamed_database_query_advances_and_repeats_last", func(t *testing.T) {
		const q = "SELECT status FROM boot_poll WHERE env = 'prod'"
		m1 := nbMock("ren-db-1", 1, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop_prod", "user": "svc_orders"},
			t0.Add(1*time.Second), nbQueryReq(q), nbRowResp("val-1", "1"))
		m2 := nbMock("ren-db-2", 2, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop_prod", "user": "svc_orders"},
			t0.Add(2*time.Second), nbQueryReq(q), nbRowResp("val-2", "2"))
		m3 := nbMock("ren-db-3", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop_prod", "user": "svc_orders"},
			t0.Add(3*time.Second), nbQueryReq(q), nbRowResp("val-3", "3"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, t0.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name, m3.Name})

		renamedDC := &wire.DecodeContext{Database: "shop_ci", Username: "svc_orders"}
		want := []string{"val-1", "val-2", "val-3", "val-3", "val-3"}
		for i, w := range want {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, renamedDC)
			if err != nil || !ok || r == nil || r.Payload != w {
				t.Fatalf("renamed db call %d: want %s, got ok=%v resp=%v err=%v miss=%s", i+1, w, ok, r, err, miss)
			}
		}

		origDC := &wire.DecodeContext{Database: "shop_prod", Username: "svc_orders"}
		rOrig, okOrig, missOrig, errOrig := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, origDC)
		if errOrig != nil || !okOrig || rOrig == nil || rOrig.Payload != "val-1" {
			t.Fatalf("original db call after renamed calls: want val-1, got ok=%v resp=%v err=%v miss=%s", okOrig, rOrig, errOrig, missOrig)
		}
	})

	t.Run("renamed_user_prepared_exec_advances_and_repeats_last", func(t *testing.T) {
		const prepSQL = "SELECT status FROM boot_poll WHERE env = ?"
		e1 := nbMock("ren-usr-1", 1, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop", "user": "app_prod"},
			t0.Add(1*time.Second), nbExecReq(prepSQL, "prod"), nbRowResp("exec-1", "1"))
		e2 := nbMock("ren-usr-2", 2, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop", "user": "app_prod"},
			t0.Add(2*time.Second), nbExecReq(prepSQL, "prod"), nbRowResp("exec-2", "2"))
		e3 := nbMock("ren-usr-3", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop", "user": "app_prod"},
			t0.Add(3*time.Second), nbExecReq(prepSQL, "prod"), nbRowResp("exec-3", "3"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{e1, e2, e3}, models.BaseTime, t0.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{e1.Name, e2.Name, e3.Name})

		renamedDC := &wire.DecodeContext{
			Database:      "shop",
			Username:      "app_ci",
			StmtIDToQuery: map[uint32]string{1: prepSQL},
		}
		want := []string{"exec-1", "exec-2", "exec-3", "exec-3", "exec-3"}
		for i, w := range want {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "prod"), mm, renamedDC)
			if err != nil || !ok || r == nil || r.Payload != w {
				t.Fatalf("renamed user exec call %d: want %s, got ok=%v resp=%v err=%v miss=%s", i+1, w, ok, r, err, miss)
			}
		}

		origDC := &wire.DecodeContext{
			Database:      "shop",
			Username:      "app_prod",
			StmtIDToQuery: map[uint32]string{1: prepSQL},
		}
		rOrig, okOrig, missOrig, errOrig := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "prod"), mm, origDC)
		if errOrig != nil || !okOrig || rOrig == nil || rOrig.Payload != "exec-1" {
			t.Fatalf("original user exec after renamed calls: want exec-1, got ok=%v resp=%v err=%v miss=%s", okOrig, rOrig, errOrig, missOrig)
		}
	})
}

// TestMySQLOutsideRepeatLast_RefusesDeleteDoorAndMockReplay verifies that
// outside-of-test repeat-last does not re-serve exhausted delete-door sequence
// mocks, scoped mock-replay delete-door pools, or MockReplaySession pools.
func TestMySQLOutsideRepeatLast_RefusesDeleteDoorAndMockReplay(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)

	t.Run("delete_door_sequence_nextval_refused_after_exhaustion", func(t *testing.T) {
		const seqSQL = "SELECT NEXTVAL('orders_seq')"
		seq1 := nbMock("seq-dd-1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "lifetime": "per-test"},
			t0, nbQueryReq(seqSQL), nbRowResp("seq-1", "1"))
		seq1.TestModeInfo.IsFiltered = true
		seq2 := nbMock("seq-dd-2", 2, models.LifetimePerTest,
			map[string]string{"connID": "c1", "lifetime": "per-test"},
			t0.Add(time.Millisecond), nbQueryReq(seqSQL), nbRowResp("seq-2", "2"))
		seq2.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetMocksWithWindow(nil, []*models.Mock{seq1, seq2}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{seq1.Name, seq2.Name})

		dc := &wire.DecodeContext{}
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(seqSQL), mm, dc)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "seq-1" {
			t.Fatalf("call 1: want seq-1, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(seqSQL), mm, dc)
		if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "seq-2" {
			t.Fatalf("call 2: want seq-2, got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
		}
		if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(seqSQL), mm, dc); err3 != nil || ok3 || resp3 != nil {
			t.Fatalf("call 3 after delete-door exhaustion: want refused, got ok=%v resp=%v err=%v", ok3, resp3, err3)
		}
	})

	t.Run("delete_door_sequence_nextval_renamed_db_refused_after_exhaustion", func(t *testing.T) {
		const seqSQL = "SELECT NEXTVAL('orders_seq')"
		seq1 := nbMock("seq-ren-1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop_prod", "lifetime": "per-test"},
			t0, nbQueryReq(seqSQL), nbRowResp("seq-1", "1"))
		seq1.TestModeInfo.IsFiltered = true
		seq2 := nbMock("seq-ren-2", 2, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop_prod", "lifetime": "per-test"},
			t0.Add(time.Millisecond), nbQueryReq(seqSQL), nbRowResp("seq-2", "2"))
		seq2.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetMocksWithWindow(nil, []*models.Mock{seq1, seq2}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{seq1.Name, seq2.Name})

		renamedDC := &wire.DecodeContext{Database: "shop_ci"}
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(seqSQL), mm, renamedDC)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "seq-1" {
			t.Fatalf("call 1: want seq-1, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(seqSQL), mm, renamedDC)
		if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "seq-2" {
			t.Fatalf("call 2: want seq-2, got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
		}
		if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(seqSQL), mm, renamedDC); err3 != nil || ok3 || resp3 != nil {
			t.Fatalf("call 3 after renamed delete-door exhaustion: want refused, got ok=%v resp=%v err=%v", ok3, resp3, err3)
		}
	})

	t.Run("scoped_mock_replay_delete_door_read_and_mock_replay_session_refuse_repeat", func(t *testing.T) {
		const pollSQL = "SELECT status FROM boot_poll WHERE env = 'prod'"
		mSingle := nbMock("scoped-dd-1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			t0, nbQueryReq(pollSQL), nbRowResp("r-1", "1"))
		mSingle.TestModeInfo.IsFiltered = true

		mmScoped := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mmScoped.Close() })
		mmScoped.SetMocksWithWindow([]*models.Mock{mSingle}, nil, models.BaseTime, t0.Add(time.Hour))
		mmScoped.SetExactMatching(true)
		mmScoped.SetScopedSuite(true)

		dc := &wire.DecodeContext{Database: "shop"}
		resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pollSQL), mmScoped, dc)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "r-1" {
			t.Fatalf("scoped delete-door call 1: want r-1, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pollSQL), mmScoped, dc); err2 != nil || ok2 || resp2 != nil {
			t.Fatalf("scoped delete-door call 2 after exhaustion: want refused, got ok=%v resp=%v err=%v", ok2, resp2, err2)
		}

		s1 := nbMock("mr-sess-1", 1, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop_prod"},
			t0, nbQueryReq(pollSQL), nbRowResp("s-1", "1"))
		s2 := nbMock("mr-sess-2", 2, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop_prod"},
			t0.Add(time.Millisecond), nbQueryReq(pollSQL), nbRowResp("s-2", "2"))

		mmMR := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mmMR.Close() })
		mmMR.SetExactMatching(true)
		mmMR.SetMockReplaySession(true)
		mmMR.SetMocksWithWindow(nil, []*models.Mock{s1, s2}, models.BaseTime, t0.Add(time.Hour))
		mmMR.ServeExactPool(models.PoolKeyNone, []string{s1.Name, s2.Name})

		renamedDC := &wire.DecodeContext{Database: "shop_ci"}
		for idx, want := range []string{"s-1", "s-2"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pollSQL), mmMR, renamedDC)
			if err != nil || !ok || r == nil || r.Payload != want {
				t.Fatalf("mock replay session call %d: want %s, got ok=%v resp=%v err=%v miss=%s", idx+1, want, ok, r, err, miss)
			}
		}
		if r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pollSQL), mmMR, renamedDC); err3 != nil || ok3 || r3 != nil {
			t.Fatalf("mock replay session call 3: repeat-last must stay refused, got ok=%v resp=%v err=%v", ok3, r3, err3)
		}
	})
}

// TestMySQLOutsideAppMintedRead_ServesUUIDAndRefusesUnknownKey verifies that
// outside-of-test reads before the first test allow a first unused recording
// on a changed UUID, refuse a second different UUID once that recording is
// used, keep the recorded UUID served, and refuse unclear unrecorded keys.
func TestMySQLOutsideAppMintedRead_ServesUUIDAndRefusesUnknownKey(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("prepared_and_text_outside_read_allows_first_unused_start_uuid_and_refuses_second", func(t *testing.T) {
		const execSQL = "SELECT id FROM events WHERE req_id = ? AND kind = ?"
		const recUUID = "550e8400-e29b-41d4-a716-446655440000"
		sessExec := nbMock("out-uuid-exec", 1, models.LifetimeSession,
			map[string]string{"connID": "c1"},
			t0, nbExecReq(execSQL, recUUID, "click"), nbRowResp("exec-hit", "1"))
		sessQuery := nbMock("out-uuid-query", 2, models.LifetimeSession,
			map[string]string{"connID": "c1"},
			t0.Add(time.Millisecond),
			nbQueryReq("SELECT id FROM events WHERE req_id = '"+recUUID+"' AND kind = 'click'"),
			nbRowResp("query-hit", "1"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(sessExec.Name, func() (*models.Mock, error) { return sessExec, nil })
			visit(sessQuery.Name, func() (*models.Mock, error) { return sessQuery, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{sessExec, sessQuery}, models.BaseTime, t0.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{sessExec.Name, sessQuery.Name})

		execDC := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: execSQL}}
		liveID1 := "6ba7b810-9dad-41d1-80b4-300000000000"
		liveID2 := "6ba7b810-9dad-41d1-80b4-300000000001"

		// Before first test, unused recording serves the first changed UUID.
		if re, oke, misse, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, liveID1, "click"), mm, execDC, nil, false); erre != nil || !oke || re == nil || re.Payload != "exec-hit" {
			t.Fatalf("outside prepared uuid call 1 (unused at start): want exec-hit, got ok=%v resp=%v err=%v miss=%s", oke, re, erre, misse)
		}
		qLive1 := fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", liveID1)
		if rq, okq, missq, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(qLive1), mm, &wire.DecodeContext{}, nil, false); errq != nil || !okq || rq == nil || rq.Payload != "query-hit" {
			t.Fatalf("outside query uuid call 1 (unused at start): want query-hit, got ok=%v resp=%v err=%v miss=%s", okq, rq, errq, missq)
		}

		// Once used, a second different never-recorded UUID must be refused.
		if re, oke, _, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, liveID2, "click"), mm, execDC, nil, false); erre != nil || oke || re != nil {
			t.Fatalf("outside prepared uuid call 2 (already used): want refused, got ok=%v resp=%v err=%v", oke, re, erre)
		}
		qLive2 := fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", liveID2)
		if rq, okq, _, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(qLive2), mm, &wire.DecodeContext{}, nil, false); errq != nil || okq || rq != nil {
			t.Fatalf("outside query uuid call 2 (already used): want refused, got ok=%v resp=%v err=%v", okq, rq, errq)
		}

		// The recorded UUID itself remains served on exact match.
		if re, oke, misse, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, recUUID, "click"), mm, execDC, nil, false); erre != nil || !oke || re == nil || re.Payload != "exec-hit" {
			t.Fatalf("outside prepared recorded uuid: want exec-hit, got ok=%v resp=%v err=%v miss=%s", oke, re, erre, misse)
		}
		qRec := fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", recUUID)
		if rq, okq, missq, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(qRec), mm, &wire.DecodeContext{}, nil, false); errq != nil || !okq || rq == nil || rq.Payload != "query-hit" {
			t.Fatalf("outside query recorded uuid: want query-hit, got ok=%v resp=%v err=%v miss=%s", okq, rq, errq, missq)
		}
	})

	t.Run("outside_read_does_not_excuse_unclear_unknown_key_in_pass1", func(t *testing.T) {
		mKv1 := nbMock("kv-1", 1, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			t0, nbQueryReq("SELECT val FROM kv WHERE k = 'ol:motd'"), nbRowResp("motd", "hi"))
		mKv2 := nbMock("kv-2", 2, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			t0.Add(time.Millisecond), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:theme'"), nbRowResp("theme", "dark"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(mKv1.Name, func() (*models.Mock, error) { return mKv1, nil })
			visit(mKv2.Name, func() (*models.Mock, error) { return mKv2, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mKv1, mKv2}, models.BaseTime, t0.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{mKv1.Name, mKv2.Name})

		dc := &wire.DecodeContext{Database: "shop"}
		if r, ok, _, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:never'"), mm, dc, nil, false); err != nil || ok || r != nil {
			t.Fatalf("unknown key ol:never in direct pass1: want refused, got ok=%v resp=%v err=%v", ok, r, err)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:never'"), mm, dc); err != nil || ok || r != nil {
			t.Fatalf("unknown key ol:never in matchCommand: want refused, got ok=%v resp=%v err=%v", ok, r, err)
		}
	})
}

// TestMySQLOutsideExecNoiseWrite_UsesChangedLedgerWithoutConsumingExact verifies
// that noise-admitted outside-of-test COM_STMT_EXECUTE writes claim on the
// changed-call ledger (single-use per changed write) without marking the exact
// ledger used so the original exact recorded call still matches.
func TestMySQLOutsideExecNoiseWrite_UsesChangedLedgerWithoutConsumingExact(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	const insertSQL = "INSERT INTO audit_log (req_id, kind) VALUES (?, ?)"

	w1 := nbMock("exec-noise-w1", 1, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop"},
		t0, nbExecReq(insertSQL, "rec-id-1", "login"), nbOKResp("w-1", 101))
	w1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
	w2 := nbMock("exec-noise-w2", 2, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop"},
		t0.Add(time.Millisecond), nbExecReq(insertSQL, "rec-id-2", "login"), nbOKResp("w-2", 102))
	w2.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetMocksWithWindow(nil, []*models.Mock{w1, w2}, models.BaseTime, t0.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)
	mm.SetMockReplaySession(true)

	dc := &wire.DecodeContext{
		Database:      "shop",
		StmtIDToQuery: map[uint32]string{1: insertSQL},
	}

	resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insertSQL, "live-a", "login"), mm, dc)
	if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "w-1" {
		t.Fatalf("changed exec noise write 1: want w-1, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
	}
	resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insertSQL, "live-b", "login"), mm, dc)
	if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "w-2" {
		t.Fatalf("changed exec noise write 2: want w-2, got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
	}
	if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insertSQL, "live-c", "login"), mm, dc); err3 != nil || ok3 || resp3 != nil {
		t.Fatalf("changed exec noise write 3 after both claimed: want refused, got ok=%v resp=%v err=%v", ok3, resp3, err3)
	}

	// Because changed writes claimed Ledger 2 (not Ledger 1), the exact recorded
	// write with LastInsertID=101 must still be visible and answerable.
	rExact, okExact, missExact, errExact := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insertSQL, "rec-id-1", "login"), mm, dc)
	if errExact != nil || !okExact || rExact == nil || rExact.Payload != "w-1" {
		t.Fatalf("exact write after changed noise claims: want w-1, got ok=%v resp=%v err=%v miss=%s", okExact, rExact, errExact, missExact)
	}
}

func TestMySQL_InTestExactGapWriteClaimAfterOwnWriteStolen(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	sqlText := "INSERT INTO login_gap (id, name) VALUES (311, 'W-311') ON DUPLICATE KEY UPDATE id=LAST_INSERT_ID(id)"

	mGap := nbMock("m-gap-311", 1, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "user": "root"},
		t0.Add(-50*time.Millisecond), nbQueryReq(sqlText), nbOKResp("ok-m-gap-311", 311))
	mOwn := nbMock("m-own-311", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "user": "root"},
		t0, nbQueryReq(sqlText), nbOKResp("ok-m-own-311", 311))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{{Start: t0.Add(-5 * time.Millisecond), End: t0.Add(5 * time.Millisecond)}})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{mGap, mOwn} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	// First, a changed gap write with a different login runs outside any test
	// and claims m-gap-311 on Ledger 2 (leaving Ledger 1 free for exact).
	mm.SetMocksWithWindow(nil, []*models.Mock{mGap}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{mGap.Name})
	dcOther := &wire.DecodeContext{Database: "shop", Username: "other_user"}
	if rC, okC, missC, errC := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dcOther); errC != nil || !okC || rC == nil || rC.Payload != "ok-m-gap-311" {
		t.Fatalf("changed gap write before test: want ok-m-gap-311, got ok=%v resp=%v err=%v miss=%s", okC, rC, errC, missC)
	}

	// Now open the next test owning m-own-311; a late gap control call arrives
	// inside the open test and consumes m-own-311 first.
	mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, t0.Add(-5*time.Millisecond), t0.Add(5*time.Millisecond))
	mm.ServeExactTest("T-next-gap", []*models.Mock{mOwn})
	dc := &wire.DecodeContext{Database: "shop", Username: "root"}

	r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc)
	if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-m-own-311" {
		t.Fatalf("1st exact write in open test: want ok-m-own-311, got ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
	}
	// Open test's own identical write claims the unused exact gap twin once.
	r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc)
	if err2 != nil || !ok2 || r2 == nil || r2.Payload != "ok-m-gap-311" {
		t.Fatalf("2nd exact write with unused gap twin: want ok-m-gap-311, got ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
	}
	// A 3rd identical write after both own and gap are spent must stay refused.
	if _, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc); err3 != nil || ok3 {
		t.Fatalf("3rd identical write after both own and gap spent must be refused: ok=%v err=%v", ok3, err3)
	}
}

func TestMySQL_InTestExactGapWriteRefusesSessionStartupWrite(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	sqlText := "INSERT INTO audit_log(action) VALUES ('ping')"

	mStartup := nbMock("m-startup-ping", 1, models.LifetimeSession,
		map[string]string{"connID": "c1", "database": "shop", "user": "root"},
		t0.Add(-5*time.Minute), nbQueryReq(sqlText), nbOKResp("ok-startup", 11))
	mOwn := nbMock("m-own-ping", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop", "user": "root"},
		t0, nbQueryReq(sqlText), nbOKResp("ok-own", 21))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{{Start: t0.Add(-5 * time.Millisecond), End: t0.Add(5 * time.Millisecond)}})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{mStartup, mOwn} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mStartup}, t0.Add(-5*time.Millisecond), t0.Add(5*time.Millisecond))
	mm.ServeExactTest("T-startup-refuse", []*models.Mock{mOwn})
	dc := &wire.DecodeContext{Database: "shop", Username: "root"}

	r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc)
	if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-own" {
		t.Fatalf("1st write must serve own mock: ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
	}
	if _, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(sqlText), mm, dc); err2 != nil || ok2 {
		t.Fatalf("2nd write must refuse session startup write: ok=%v err=%v", ok2, err2)
	}
}

func TestMySQL_OutsideRefusedWriteLatencyAndSecondLookReuse(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const insSQL = "INSERT INTO audit (id, actor, action) VALUES (?, ?, ?)"
	const selSQL = "SELECT name FROM users WHERE id=?"

	var all []*models.Mock
	var bgNames []string
	var windows []models.TestWindow
	for i := 0; i < 60; i++ {
		ws := t0.Add(time.Duration(i*100) * time.Millisecond)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("tc-%d", i),
			Start:    ws,
			End:      ws.Add(20 * time.Millisecond),
		})
	}
	for i := 1; i <= 300; i++ {
		at := t0.Add(time.Duration(((i%59)+1)*100+50) * time.Millisecond)
		m := nbMock(fmt.Sprintf("mock-ins-%d", i), i, models.LifetimePerTest,
			map[string]string{"connID": fmt.Sprintf("%d", i%8), "database": "shop", "user": "root", "statementQuery": insSQL, "type": "mocks"},
			at, nbExecReq(insSQL, int64(i), "alice", "order.paid"), nbOKResp(fmt.Sprintf("ok-%d", i), uint64(i)))
		all = append(all, m)
		bgNames = append(bgNames, m.Name)
	}
	for i := 1; i <= 342; i++ {
		at := t0.Add(time.Duration((i%60)*100+5) * time.Millisecond)
		m := nbMock(fmt.Sprintf("mock-sel-%d", i), 300+i, models.LifetimePerTest,
			map[string]string{"connID": fmt.Sprintf("%d", i%8), "database": "shop", "user": "root", "statementQuery": selSQL, "type": "mocks"},
			at, nbExecReq(selSQL, int64(900+i%100)), nbOKResp(fmt.Sprintf("sel-%d", i), 0))
		all = append(all, m)
		bgNames = append(bgNames, m.Name)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows(windows)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
	// Advance past tc-0 so the replay is in a between-tests gap (Pause 1+)
	// where mock-ins-1..300 live rather than at app start.
	mm.ServeExactTest("tc-0", nil)
	mm.ReleaseExactTest("tc-0", t0.Add(25*time.Millisecond))
	mm.ServeExactPool(models.PoolKeyNone, bgNames)

	dc := &wire.DecodeContext{Database: "shop", Username: "root", StmtIDToQuery: map[uint32]string{1: insSQL}}

	// Warm caches once.
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insSQL, int64(9999), "alice", "order.paid"), mm, dc); err != nil || ok {
		t.Fatalf("warmup refused write: want miss, got ok=%v err=%v", ok, err)
	}

	// Verify 20 refused writes stay refused and stay fast even under -race.
	start := time.Now()
	for i := 0; i < 20; i++ {
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insSQL, int64(10000+i), "alice", "order.paid"), mm, dc); err != nil || ok {
			t.Fatalf("refused write %d: want miss, got ok=%v err=%v", i, ok, err)
		}
	}
	if avg := time.Since(start) / 20; avg > 50*time.Millisecond {
		t.Fatalf("outside refused write avg=%v exceeds 50ms regression ceiling (expected <2ms non-race)", avg)
	}

	// Verify exact outside writes still match promptly and accurately.
	for i := 1; i <= 10; i++ {
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(insSQL, int64(i), "alice", "order.paid"), mm, dc)
		if err != nil || !ok || resp == nil || resp.Payload != fmt.Sprintf("ok-%d", i) {
			t.Fatalf("exact write %d: want ok-%d, got ok=%v resp=%v err=%v miss=%s", i, i, ok, resp, err, miss)
		}
	}
}
