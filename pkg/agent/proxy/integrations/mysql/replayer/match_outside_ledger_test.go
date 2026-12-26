package replayer_test

import (
	"context"
	"fmt"
	"strconv"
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
	filt, err := d.MockManager.GetFilteredMocks()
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
// outside-of-test reads excuse app-minted UUIDs directly in matchCommandWith
// (for both COM_STMT_EXECUTE and COM_QUERY) while still refusing unclear
// unrecorded lookup keys.
func TestMySQLOutsideAppMintedRead_ServesUUIDAndRefusesUnknownKey(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("prepared_and_text_outside_read_excuses_app_minted_uuid_in_direct_match", func(t *testing.T) {
		const execSQL = "SELECT id FROM events WHERE req_id = ? AND kind = ?"
		sessExec := nbMock("out-uuid-exec", 1, models.LifetimeSession,
			map[string]string{"connID": "c1"},
			t0, nbExecReq(execSQL, "550e8400-e29b-41d4-a716-446655440000", "click"), nbRowResp("exec-hit", "1"))
		sessQuery := nbMock("out-uuid-query", 2, models.LifetimeSession,
			map[string]string{"connID": "c1"},
			t0.Add(time.Millisecond),
			nbQueryReq("SELECT id FROM events WHERE req_id = '550e8400-e29b-41d4-a716-446655440000' AND kind = 'click'"),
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
		for i := 0; i < 5; i++ {
			liveID := "6ba7b810-9dad-41d1-80b4-" + strconv.FormatInt(300000000000+int64(i), 10)
			re, oke, misse, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, liveID, "click"), mm, execDC, nil, false)
			if erre != nil || !oke || re == nil || re.Payload != "exec-hit" {
				t.Fatalf("outside prepared uuid call %d: want exec-hit, got ok=%v resp=%v err=%v miss=%s", i+1, oke, re, erre, misse)
			}
			qLive := fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", liveID)
			rq, okq, missq, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(qLive), mm, &wire.DecodeContext{}, nil, false)
			if errq != nil || !okq || rq == nil || rq.Payload != "query-hit" {
				t.Fatalf("outside query uuid call %d: want query-hit, got ok=%v resp=%v err=%v miss=%s", i+1, okq, rq, errq, missq)
			}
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
