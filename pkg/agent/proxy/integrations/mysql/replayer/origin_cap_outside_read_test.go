package replayer_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func makeBudgetExceededOriginSnapshot(t *testing.T, base time.Time) *integrations.OriginIndexSnapshot {
	t.Helper()
	b := integrations.NewOriginIndexBuilderWithLimit(1024)
	var sb strings.Builder
	sb.WriteString(`{"ids":[`)
	for j := 0; j < 200; j++ {
		if j > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"capid%06d"`, j)
	}
	sb.WriteString(`]}`)
	// Seed one known customer UUID plus in-test duration/token values in mock 0
	// before the 1 KiB cap trips so we prove:
	//  - outside tests, partial-prefix known values stay refused;
	//  - inside a test, measured durations and rotated tokens in the partial
	//    prefix are NOT refused while IndexIncomplete is true.
	b.AddMock(&models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "cap-prefix-known",
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1/known"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"known_id":"77777777-7777-4777-8777-777777777777","access_token":"tok_live_rotated_prefix_999999999999"}`},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Microsecond),
		},
	}, "")
	b.AddMock(nbMock("cap-prefix-mysql-dur-tok", 1, models.LifetimePerTest,
		map[string]string{"connID": "c0", "database": "shop"}, base.Add(500*time.Nanosecond),
		nbExecReq("INSERT INTO api_log (request_id, message) VALUES (?, ?)", "11111111-1111-4111-8111-111111111111", "request took 10 ms"),
		nbRowResp("prefix-dur", "1")), "")
	b.AddMock(nbMock("cap-prefix-mysql-tok", 2, models.LifetimePerTest,
		map[string]string{"connID": "c0", "database": "shop"}, base.Add(750*time.Nanosecond),
		nbExecReq("INSERT INTO auth_audit (req_id, access_token) VALUES (?, ?)", "22222222-2222-4222-8222-222222222222", "tok_live_rotated_prefix_999999999999"),
		nbRowResp("prefix-tok", "1")), "")
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		b.AddMock(&models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("cap-trip-%d", i),
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://127.0.0.1/c/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: sb.String()},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Microsecond),
			},
		}, "")
	}
	snap := b.Freeze()
	if !snap.Incomplete() || !snap.BudgetExceeded() {
		t.Fatalf("expected budget-exceeded incomplete snapshot, got incomplete=%v exceeded=%v", snap.Incomplete(), snap.BudgetExceeded())
	}
	return snap
}

// TestMySQL_OriginIndexBudgetCap_OutsideClockPollsAndUUIDReads verifies that
// once the set-wide origin index stops at its 64 MiB build-table limit
// (IndexIncomplete=true):
//  1. Between-tests MySQL timer polls with different recorded timestamps
//     (prepared AND text) still advance r1 -> r2 -> r3 -> r3 instead of failing.
//  2. Outside MySQL reads keyed by a fresh UUID (prepared AND text) stay served
//     in both pass 1 (MatchCommandForTest) and full matching (MatchForTest).
//  3. Outside MySQL reads for an unrecorded lookup key stay refused.
//  4. Inside an open test, recorded reads and fresh-UUID writes keep answering.
func TestMySQL_OriginIndexBudgetCap_OutsideClockPollsAndUUIDReads(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)
	w1Start, w1End := recBase.Add(20*time.Second), recBase.Add(30*time.Second)
	cappedSnap := makeBudgetExceededOriginSnapshot(t, recBase)

	t.Run("outbox_timer_polls_different_timestamps_advance_under_capped_index", func(t *testing.T) {
		const prepSQL = "SELECT id, payload FROM outbox WHERE sent_at IS NULL AND next_attempt_at <= ? ORDER BY id LIMIT 100"
		recTimes := []string{
			"2026-12-25 10:00:31",
			"2026-12-25 10:00:32",
			"2026-12-25 10:00:33",
		}
		liveTimes := []string{
			"2026-12-26 10:00:31",
			"2026-12-26 10:00:32",
			"2026-12-26 10:00:33",
			"2026-12-26 10:00:34",
		}
		wantPayloads := []string{"poll-1", "poll-2", "poll-3", "poll-3"}

		for _, isText := range []bool{false, true} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				var mocks []*models.Mock
				var names []string
				for i, rt := range recTimes {
					ts := w1End.Add(time.Duration(i+1) * time.Second)
					name := fmt.Sprintf("outbox-%s-%d", proto, i+1)
					var req mysql.Request
					if isText {
						req = nbQueryReq(fmt.Sprintf("SELECT id, payload FROM outbox WHERE sent_at IS NULL AND next_attempt_at <= '%s' ORDER BY id LIMIT 100", rt))
					} else {
						req = nbExecReq(prepSQL, rt)
					}
					m := nbMock(name, i+1, models.LifetimeSession,
						map[string]string{"connID": "c1", "database": "shop"},
						ts, req, nbRowResp(wantPayloads[i], strconv.Itoa(i+1)))
					mocks = append(mocks, m)
					names = append(names, name)
				}

				var curLiveNow atomic.Int64
				curLiveNow.Store(liveNow.Add(31 * time.Second).UnixNano())
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Unix(0, curLiveNow.Load()).UTC(), true })
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
				mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
					return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
				})
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)

				if integrations.OriginIndexComplete(mm) {
					t.Fatal("expected OriginIndexComplete(mm)=false with capped snapshot")
				}
				if opts := integrations.DynamicValOptions(mm, recBase); opts.OriginIndexComplete() || opts.IndexIncomplete || !opts.IndexBudgetCapped {
					t.Fatalf("outside capped snapshot: want OriginIndexComplete=false IndexIncomplete=false IndexBudgetCapped=true, got complete=%v incomplete=%v capped=%v",
						opts.OriginIndexComplete(), opts.IndexIncomplete, opts.IndexBudgetCapped)
				}

				dc := &wire.DecodeContext{Database: "shop"}
				if !isText {
					dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
				}
				for i, lt := range liveTimes {
					curLiveNow.Store(liveNow.Add(time.Duration(31+i) * time.Second).UnixNano())
					var req mysql.Request
					if isText {
						req = nbQueryReq(fmt.Sprintf("SELECT id, payload FROM outbox WHERE sent_at IS NULL AND next_attempt_at <= '%s' ORDER BY id LIMIT 100", lt))
					} else {
						req = nbExecReq(prepSQL, lt)
					}
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil || resp.Payload != wantPayloads[i] {
						t.Fatalf("%s poll %d (%s): want %s, got ok=%v resp=%v err=%v miss=%s",
							proto, i+1, lt, wantPayloads[i], ok, resp, err, miss)
					}
				}
			})
		}
	})

	t.Run("outside_uuid_read_served_and_unknown_key_refused_under_capped_index", func(t *testing.T) {
		const execSQL = "SELECT id FROM events WHERE req_id = ? AND kind = ?"
		sessExec := nbMock("cap-uuid-exec", 1, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase, nbExecReq(execSQL, "550e8400-e29b-41d4-a716-446655440000", "click"), nbRowResp("exec-hit", "1"))
		sessQuery := nbMock("cap-uuid-query", 2, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(time.Millisecond),
			nbQueryReq("SELECT id FROM events WHERE req_id = '550e8400-e29b-41d4-a716-446655440000' AND kind = 'click'"),
			nbRowResp("query-hit", "1"))
		mKv1 := nbMock("cap-kv-1", 3, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(2*time.Millisecond), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:motd'"), nbRowResp("motd", "hi"))
		mKv2 := nbMock("cap-kv-2", 4, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(3*time.Millisecond), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:theme'"), nbRowResp("theme", "dark"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		all := []*models.Mock{sessExec, sessQuery, mKv1, mKv2}
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{sessExec.Name, sessQuery.Name, mKv1.Name, mKv2.Name})

		execDC := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: execSQL}}
		queryDC := &wire.DecodeContext{Database: "shop"}
		const recUUID = "550e8400-e29b-41d4-a716-446655440000"
		const liveID1 = "6ba7b810-9dad-41d1-80b4-400000000000"
		const liveID2 = "6ba7b810-9dad-41d1-80b4-400000000001"
		// Before the first test, an unused recording serves the first changed UUID.
		if re, oke, misse, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, liveID1, "click"), mm, execDC, nil, false); erre != nil || !oke || re == nil || re.Payload != "exec-hit" {
			t.Fatalf("capped outside prepared uuid 1 (unused at start): want exec-hit, got ok=%v resp=%v err=%v miss=%s", oke, re, erre, misse)
		}
		if rq, okq, missq, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", liveID1)), mm, queryDC, nil, false); errq != nil || !okq || rq == nil || rq.Payload != "query-hit" {
			t.Fatalf("capped outside query uuid 1 (unused at start): want query-hit, got ok=%v resp=%v err=%v miss=%s", okq, rq, errq, missq)
		}
		// Once used, a second different changed UUID is refused, while the recorded UUID still matches exactly.
		if re, oke, _, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, liveID2, "click"), mm, execDC, nil, false); erre != nil || oke || re != nil {
			t.Fatalf("capped outside prepared uuid 2 (already used): want refused, got ok=%v resp=%v err=%v", oke, re, erre)
		}
		if rq, okq, _, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", liveID2)), mm, queryDC, nil, false); errq != nil || okq || rq != nil {
			t.Fatalf("capped outside query uuid 2 (already used): want refused, got ok=%v resp=%v err=%v", okq, rq, errq)
		}
		if re, oke, misse, erre := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, recUUID, "click"), mm, execDC, nil, false); erre != nil || !oke || re == nil || re.Payload != "exec-hit" {
			t.Fatalf("capped outside prepared recorded uuid: want exec-hit, got ok=%v resp=%v err=%v miss=%s", oke, re, erre, misse)
		}
		if rq, okq, missq, errq := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq(fmt.Sprintf("SELECT id FROM events WHERE req_id = '%s' AND kind = 'click'", recUUID)), mm, queryDC, nil, false); errq != nil || !okq || rq == nil || rq.Payload != "query-hit" {
			t.Fatalf("capped outside query recorded uuid: want query-hit, got ok=%v resp=%v err=%v miss=%s", okq, rq, errq, missq)
		}

		// Known customer UUID found in the frozen partial prefix must STILL be refused.
		if r, ok, _, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbExecReq(execSQL, "77777777-7777-4777-8777-777777777777", "click"), mm, execDC, nil, false); err != nil || ok || r != nil {
			t.Fatalf("capped partial-prefix known UUID in pass1: want refused, got ok=%v resp=%v err=%v", ok, r, err)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(execSQL, "77777777-7777-4777-8777-777777777777", "click"), mm, execDC); err != nil || ok || r != nil {
			t.Fatalf("capped partial-prefix known UUID in full match: want refused, got ok=%v resp=%v err=%v", ok, r, err)
		}

		// Unknown opaque key must STILL be refused under capped index.
		if r, ok, _, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:never'"), mm, queryDC, nil, false); err != nil || ok || r != nil {
			t.Fatalf("capped unknown key ol:never in pass1: want refused, got ok=%v resp=%v err=%v", ok, r, err)
		}
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT val FROM kv WHERE k = 'ol:never'"), mm, queryDC); err != nil || ok || r != nil {
			t.Fatalf("capped unknown key ol:never in full match: want refused, got ok=%v resp=%v err=%v", ok, r, err)
		}
	})

	t.Run("prbatch_four_rows_under_capped_index", func(t *testing.T) {
		// Row (3): write with a new app-made UUID between tests -> served.
		betweenWrite := nbMock("cap-between-write", 1, models.LifetimeSession,
			map[string]string{"connID": "c1", "database": "shop"},
			w1End.Add(5*time.Second),
			nbQueryReq("INSERT INTO outbox_log (req_id, kind) VALUES ('550e8400-e29b-41d4-a716-446655440010', 'tick')"),
			nbRowResp("between-write-ok", "1"))
		mmOut := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOut.Close)
		mmOut.SetExactMatching(true)
		mmOut.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mmOut.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		mmOut.SetMocksWithWindow(nil, []*models.Mock{betweenWrite}, models.BaseTime, recBase.Add(time.Hour))
		mmOut.ServeExactPool(models.PoolKeyNone, []string{betweenWrite.Name})
		dc := &wire.DecodeContext{Database: "shop"}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(),
			nbQueryReq("INSERT INTO outbox_log (req_id, kind) VALUES ('6ba7b810-9dad-41d1-80b4-500000000010', 'tick')"),
			mmOut, dc); err != nil || !ok || r == nil || r.Payload != "between-write-ok" {
			t.Fatalf("row 3 (between-tests fresh UUID write): want between-write-ok, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}

		// Rows (1), (2), (4) inside an open test:
		//  - (4) own equal read
		//  - (1) new app-made UUID with 1 recording of that shape
		//  - (2) new app-made UUID with 2 recordings of that shape
		ownRead := nbMock("cap-own-read", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(time.Second),
			nbQueryReq("SELECT value FROM own WHERE id = 1000001"),
			nbRowResp("own-1000001", "1000001"))
		ownOne := nbMock("cap-own-one", 2, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(2*time.Second),
			nbQueryReq("INSERT INTO audit (req_id, kind) VALUES ('550e8400-e29b-41d4-a716-446655440001', 'order')"),
			nbRowResp("one-ok", "1"))
		ownTwoA := nbMock("cap-own-two-a", 3, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(3*time.Second),
			nbQueryReq("INSERT INTO ledger (req_id, kind) VALUES ('550e8400-e29b-41d4-a716-446655440002', 'debit')"),
			nbRowResp("two-a-ok", "1"))
		ownTwoB := nbMock("cap-own-two-b", 4, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(4*time.Second),
			nbQueryReq("INSERT INTO ledger (req_id, kind) VALUES ('550e8400-e29b-41d4-a716-446655440003', 'debit')"),
			nbRowResp("two-b-ok", "2"))
		durSQL := "INSERT INTO api_log (request_id, message) VALUES (?, ?)"
		ownDur := nbMock("cap-own-dur", 5, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(5*time.Second),
			nbExecReq(durSQL, "550e8400-e29b-41d4-a716-446655440004", "request took 12 ms"),
			nbRowResp("dur-ok", "1"))
		tokSQL := "INSERT INTO auth_audit (req_id, access_token) VALUES (?, ?)"
		ownTok := nbMock("cap-own-tok", 6, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			w1Start.Add(6*time.Second),
			nbExecReq(tokSQL, "550e8400-e29b-41d4-a716-446655440005", "tok_rec_old_999999999999"),
			nbRowResp("tok-ok", "1"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return cappedSnap, integrations.PrebuiltOriginIndexIncomplete
		})
		ownMocks := []*models.Mock{ownRead, ownOne, ownTwoA, ownTwoB, ownDur, ownTok}
		mm.SetMocksWithWindow(ownMocks, nil, models.BaseTime, recBase.Add(time.Hour))
		mm.ServeExactTest("t1", ownMocks)

		if opts := integrations.DynamicValOptions(mm, w1Start); opts.OriginIndexComplete() || !opts.IndexIncomplete || !opts.IndexBudgetCapped {
			t.Fatalf("inside test capped snapshot: want OriginIndexComplete=false IndexIncomplete=true IndexBudgetCapped=true, got complete=%v incomplete=%v capped=%v",
				opts.OriginIndexComplete(), opts.IndexIncomplete, opts.IndexBudgetCapped)
		}

		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("SELECT value FROM own WHERE id = 1000001"), mm, dc); err != nil || !ok || r == nil || r.Payload != "own-1000001" {
			t.Fatalf("row 4 (own equal read): want own-1000001, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO audit (req_id, kind) VALUES ('6ba7b810-9dad-41d1-80b4-500000000001', 'order')"), mm, dc); err != nil || !ok || r == nil || r.Payload != "one-ok" {
			t.Fatalf("row 1 (own 1-rec fresh UUID): want one-ok, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO ledger (req_id, kind) VALUES ('6ba7b810-9dad-41d1-80b4-500000000002', 'debit')"), mm, dc); err != nil || !ok || r == nil || r.Payload != "two-a-ok" {
			t.Fatalf("row 2a (own 2-rec fresh UUID #1): want two-a-ok, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq("INSERT INTO ledger (req_id, kind) VALUES ('6ba7b810-9dad-41d1-80b4-500000000003', 'debit')"), mm, dc); err != nil || !ok || r == nil || r.Payload != "two-b-ok" {
			t.Fatalf("row 2b (own 2-rec fresh UUID #2): want two-b-ok, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
		// Run A: prepared INSERT with new UUID + measured duration text already in partial prefix must stay served.
		durDC := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: durSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(durSQL, "6ba7b810-9dad-41d1-80b4-500000000004", "request took 10 ms"), mm, durDC); err != nil || !ok || r == nil || r.Payload != "dur-ok" {
			t.Fatalf("run A (in-test prepared duration in partial prefix): want dur-ok, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
		// Run B: prepared INSERT with new UUID + rotated token already in partial prefix must stay served.
		tokDC := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: tokSQL}}
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(tokSQL, "6ba7b810-9dad-41d1-80b4-500000000005", "tok_live_rotated_prefix_999999999999"), mm, tokDC); err != nil || !ok || r == nil || r.Payload != "tok-ok" {
			t.Fatalf("run B (in-test prepared rotated token in partial prefix): want tok-ok, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
	})
}
