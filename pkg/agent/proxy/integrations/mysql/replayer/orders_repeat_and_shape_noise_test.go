package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_OrdersSecondInSameSecondNeverStealsOutOfWindowFallback verifies
// that when a test makes two timestamped inserts whose recorded seconds tick
// across a second boundary (in-window mock-11 at :56 and mock-12 at :57) while
// an unselected peer's earlier recording (out-of-window mock-10 at :56) is in
// the concurrent overlap pool, replaying both live inserts within the same live
// second serves mock-11 then mock-12 and never steals out-of-window mock-10.
func TestMySQL_OrdersSecondInSameSecondNeverStealsOutOfWindowFallback(t *testing.T) {
	ctx := context.Background()
	t1Start := time.Date(2026, 12, 25, 14, 8, 56, 878_000_000, time.UTC)
	t1End := time.Date(2026, 12, 25, 14, 8, 56, 980_000_000, time.UTC)
	t2Start := time.Date(2026, 12, 25, 14, 8, 56, 918_000_000, time.UTC)
	t2End := time.Date(2026, 12, 25, 14, 8, 57, 150_000_000, time.UTC)
	replayNow := time.Date(2026, 12, 25, 14, 51, 32, 430_000_000, time.UTC)

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
	}
	liveExec := func(params ...mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: len(params),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	stageConcurrent := func(t *testing.T, testName string, cands []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "post-orders-1", Start: t1Start, End: t1End},
			{TestCase: testName, Start: t2Start, End: t2End},
		})
		mm.SetMocksWithWindow(cands, nil, t2Start, t2End)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTestConcurrent(testName, nil, cands)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("com_query_in_window_pair_beats_out_of_window_same_second", func(t *testing.T) {
		m11 := mkTestMySQLQueryMock(t, "mock-11", "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:08:56')", "id-2", t2Start.Add(21*time.Millisecond), nil, nil)
		m12 := mkTestMySQLQueryMock(t, "mock-12", "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:08:57')", "id-3", t2Start.Add(162*time.Millisecond), nil, nil)
		m10 := mkTestMySQLQueryMock(t, "mock-10", "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:08:56')", "id-1", t1Start.Add(10*time.Millisecond), nil, nil)
		for _, m := range []*models.Mock{m11, m12, m10} {
			m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.1": {}}
		}
		mm := stageConcurrent(t, "post-orders-2", []*models.Mock{m11, m12, m10})

		liveSQL := "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:51:32')"
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveSQL), mm, nil)
		if err1 != nil || !ok1 || okInfo(r1) != "id-2" {
			t.Fatalf("call 1: want id-2, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveSQL), mm, nil)
		if err2 != nil || !ok2 || okInfo(r2) != "id-3" {
			t.Fatalf("call 2: want id-3 (in-window), got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
		}
	})

	t.Run("com_stmt_execute_in_window_pair_beats_out_of_window_same_second", func(t *testing.T) {
		const prepSQL = "INSERT INTO order_items (sku, created_at) VALUES (?, ?)"
		m11 := mkTestMySQLExecMock(t, "mock-11", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 14:08:56"},
		}, "id-2", t2Start.Add(21*time.Millisecond), nil)
		m12 := mkTestMySQLExecMock(t, "mock-12", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 14:08:57"},
		}, "id-3", t2Start.Add(162*time.Millisecond), nil)
		m10 := mkTestMySQLExecMock(t, "mock-10", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 14:08:56"},
		}, "id-1", t1Start.Add(10*time.Millisecond), nil)
		for _, m := range []*models.Mock{m11, m12, m10} {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
		}
		mm := stageConcurrent(t, "post-orders-2", []*models.Mock{m11, m12, m10})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		req := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 14:51:32"},
		)
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err1 != nil || !ok1 || okInfo(r1) != "id-2" {
			t.Fatalf("prepared call 1: want id-2, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err2 != nil || !ok2 || okInfo(r2) != "id-3" {
			t.Fatalf("prepared call 2: want id-3 (in-window), got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
		}
	})

	t.Run("com_stmt_execute_unmarked_in_window_pair_beats_out_of_window_same_second", func(t *testing.T) {
		const prepSQL = "INSERT INTO order_items (sku, trace_id) VALUES (?, ?)"
		m11 := mkTestMySQLExecMock(t, "mock-11", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
		}, "id-2", t2Start.Add(21*time.Millisecond), nil)
		m12 := mkTestMySQLExecMock(t, "mock-12", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111102"},
		}, "id-3", t2Start.Add(162*time.Millisecond), nil)
		m10 := mkTestMySQLExecMock(t, "mock-10", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
		}, "id-1", t1Start.Add(10*time.Millisecond), nil)
		mm := stageConcurrent(t, "post-orders-2", []*models.Mock{m11, m12, m10})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		req := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "99999999-9999-4999-8999-999999999999"},
		)
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err1 != nil || !ok1 || okInfo(r1) != "id-2" {
			t.Fatalf("prepared unmarked call 1: want id-2, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
		}
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err2 != nil || ok2 {
			t.Fatalf("prepared unmarked repeat call 2 must not steal out-of-window id-1, got ok=%v info=%q err=%v", ok2, okInfo(r2), err2)
		}
		req3 := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "sku-1"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "88888888-8888-4888-8888-888888888888"},
		)
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc)
		if err3 != nil || !ok3 || okInfo(r3) != "id-3" {
			t.Fatalf("prepared unmarked call 3: want id-3 (in-window), got ok=%v info=%q err=%v miss=%s", ok3, okInfo(r3), err3, miss3)
		}
	})

	t.Run("legitimate_in_window_identical_pair_still_pairs", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "m-in-1", "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:08:56')", "id-a", t2Start.Add(20*time.Millisecond), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "m-in-2", "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:08:56')", "id-b", t2Start.Add(80*time.Millisecond), nil, nil)
		m3 := mkTestMySQLQueryMock(t, "m-in-3", "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:08:57')", "id-c", t2Start.Add(140*time.Millisecond), nil, nil)
		mm := stageConcurrent(t, "post-orders-2", []*models.Mock{m1, m2, m3})

		liveSQL := "INSERT INTO order_items (sku, created_at) VALUES ('sku-1', '2026-12-25 14:51:32')"
		r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveSQL), mm, nil)
		if err1 != nil || !ok1 || okInfo(r1) != "id-a" {
			t.Fatalf("in-window repeat call 1: want id-a, got ok=%v info=%q err=%v", ok1, okInfo(r1), err1)
		}
		r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(liveSQL), mm, nil)
		if err2 != nil || !ok2 || okInfo(r2) != "id-b" {
			t.Fatalf("in-window repeat call 2: want id-b, got ok=%v info=%q err=%v", ok2, okInfo(r2), err2)
		}
	})
}

// TestMySQL_ShapeNoiseUnionMixedMarkedAndUnmarked verifies that when a
// statement shape has a mix of noise-marked and unmarked recordings (e.g. 17
// marked and 3 unmarked on a non-dynamicval changing field), all 20 recordings
// enter the same ranking pool without skipping or refusing the unmarked
// recordings, while any field marked on zero recordings of that shape remains
// strictly refused and learned-mark NULL/type checks remain enforced.
func TestMySQL_ShapeNoiseUnionMixedMarkedAndUnmarked(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := recBase.Add(time.Hour)

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	liveQ := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
	}
	liveExec := func(params ...mysql.Parameter) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: len(params),
				NullBitmap: []byte{0}, NewParamsBindFlag: 1, Parameters: params,
			},
		}}
	}
	isUnmarkedIdx := func(i int) bool {
		return i == 0 || i == 5 || i == 19
	}

	t.Run("com_query_20_calls_17_marked_3_unmarked_same_test", func(t *testing.T) {
		const n = 20
		own := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			q := fmt.Sprintf("SELECT val FROM jobs WHERE tag = 'rec-%02d' AND state = 'queued'", i+1)
			m := mkTestMySQLQueryMock(t, fmt.Sprintf("job-q-%02d", i+1), q, fmt.Sprintf("ans-%02d", i+1), recBase.Add(time.Duration(i)*time.Millisecond), nil, nil)
			if !isUnmarkedIdx(i) {
				m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			}
			own = append(own, m)
		}
		mm := makeExactTestMySQLManager(t, "jobs-20-q", own, nil, own, recBase.Add(-time.Minute), recBase.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		for i := 0; i < n; i++ {
			q := fmt.Sprintf("SELECT val FROM jobs WHERE tag = 'live-%02d' AND state = 'queued'", i+1)
			want := fmt.Sprintf("ans-%02d", i+1)
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(q), mm, nil)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("call %d (unmarked=%v): want %s, got ok=%v info=%q err=%v miss=%s", i, isUnmarkedIdx(i), want, ok, okInfo(r), err, miss)
			}
		}
	})

	t.Run("com_stmt_execute_20_calls_17_marked_3_unmarked_same_test", func(t *testing.T) {
		const n = 20
		const prepSQL = "SELECT val FROM jobs WHERE tag = ? AND state = ?"
		own := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			m := mkTestMySQLExecMock(t, fmt.Sprintf("job-p-%02d", i+1), prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("rec-%02d", i+1)},
				{Type: uint16(mysql.FieldTypeString), Value: "queued"},
			}, fmt.Sprintf("ans-%02d", i+1), recBase.Add(time.Duration(i)*time.Millisecond), nil)
			if !isUnmarkedIdx(i) {
				m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			}
			own = append(own, m)
		}
		mm := makeExactTestMySQLManager(t, "jobs-20-p", own, nil, own, recBase.Add(-time.Minute), recBase.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		for i := 0; i < n; i++ {
			req := liveExec(
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("live-%02d", i+1)},
				mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "queued"},
			)
			want := fmt.Sprintf("ans-%02d", i+1)
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("prepared call %d (unmarked=%v): want %s, got ok=%v info=%q err=%v miss=%s", i, isUnmarkedIdx(i), want, ok, okInfo(r), err, miss)
			}
		}
	})

	t.Run("cross_test_unmarked_inherits_shape_mark_and_unmarked_field_still_refused", func(t *testing.T) {
		const prepSQL = "INSERT INTO jobs_ct (tag, state) VALUES (?, ?)"
		mMarked := mkTestMySQLExecMock(t, "ct-marked", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "rec-a"},
			{Type: uint16(mysql.FieldTypeString), Value: "queued"},
		}, "ans-a", recBase, nil)
		mMarked.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mUnmarked := mkTestMySQLExecMock(t, "ct-unmarked", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "rec-b"},
			{Type: uint16(mysql.FieldTypeString), Value: "queued"},
		}, "ans-b", recBase.Add(10*time.Millisecond), nil)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetMocksWithWindow([]*models.Mock{mMarked, mUnmarked}, nil, recBase.Add(-time.Minute), recBase.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("test-unmarked-only", []*models.Mock{mUnmarked})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		// Negative 1: field marked on ZERO recordings of the shape (state) must still be REFUSED.
		reqBadField := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "live-b"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "failed"},
		)
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBadField, mm, dc); err != nil || ok {
			t.Fatalf("unmarked field 'state' must be refused, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}

		// Negative 2: learned-mark NULL/type change on an unmarked sibling must still be REFUSED.
		reqNull := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "queued"},
		)
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqNull, mm, dc); err != nil || ok {
			t.Fatalf("learned-mark NULL type change must be refused, got ok=%v info=%q err=%v", ok, okInfo(r), err)
		}

		// Positive: changing only the shape-marked field (tag) with same type matches ans-b.
		reqGood := liveExec(
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "live-b"},
			mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "queued"},
		)
		if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqGood, mm, dc); err != nil || !ok || okInfo(r) != "ans-b" {
			t.Fatalf("unmarked sibling with shape-marked tag: want ans-b, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
		}
	})
}
