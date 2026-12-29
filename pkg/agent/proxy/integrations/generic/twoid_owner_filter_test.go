package generic_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// mkTDSExecSQLThreeParams builds a real MS-TDS RPC (0x03) sp_executesql packet
// with 3 parameters (@p1 int or nvarchar, @p2 nvarchar timestamp, @p3 int seq),
// matching the go-mssqldb wire layout used by twoid.
func mkTDSExecSQLThreeParams(sqlText string, p1IsInt bool, p1Int int64, p1Str, p2TS string, p3Seq int64) []byte {
	encodeU16 := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	appendNVar := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeU16(name)...)
		dst = append(dst, 0x00, 0xe7)
		u := encodeU16(val)
		var ml [2]byte
		binary.LittleEndian.PutUint16(ml[:], 4000)
		dst = append(dst, ml[:]...)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
		var vl [2]byte
		binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
		dst = append(dst, vl[:]...)
		return append(dst, u...)
	}
	appendInt64 := func(dst []byte, name string, val int64) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeU16(name)...)
		dst = append(dst, 0x00, 0x26, 0x08, 0x08) // INTNTYPE max=8 len=8
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(val))
		return append(dst, buf[:]...)
	}

	body := make([]byte, 22)
	binary.LittleEndian.PutUint32(body[0:4], 22)
	binary.LittleEndian.PutUint32(body[4:8], 18)
	binary.LittleEndian.PutUint16(body[8:10], 2)
	body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00) // sp_executesql (10)
	body = appendNVar(body, "", sqlText)
	decl := "@p1 nvarchar(4000),@p2 nvarchar(4000),@p3 bigint"
	if p1IsInt {
		decl = "@p1 bigint,@p2 nvarchar(4000),@p3 bigint"
	}
	body = appendNVar(body, "", decl)
	if p1IsInt {
		body = appendInt64(body, "@p1", p1Int)
	} else {
		body = appendNVar(body, "@p1", p1Str)
	}
	body = appendNVar(body, "@p2", p2TS)
	body = appendInt64(body, "@p3", p3Seq)

	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x03
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 0x01
	copy(pkt[8:], body)
	return pkt
}

func mkTwoIDRowResp(tag string) []byte {
	return append([]byte{0x04, 0x01, 0x00, 0x18, 0x00, 0x33, 0x01, 0x00, 0x81, 0x01, 0x00, 0xD1}, []byte(tag)...)
}

// TestGeneric_TwoID_StartWrite_PartAndUUID_NoSwaps reproduces the exact twoid
// SQL Server start.{part,uuid}.write swap (recorded A,A,B,B; replayed B,A,A,B
// with moved timestamp and fresh seq) and verifies 0 swaps once wired to
// integrations.FilterOutsideFieldOwners.
func TestGeneric_TwoID_StartWrite_PartAndUUID_NoSwaps(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	const (
		uuidA = "4a7e1c2b-9f3d-4b8a-81e5-2c6d9a0f4b11"
		uuidB = "8d3f5a9c-2e7b-4c1f-9a4e-7b2c5d8e1a22"
	)

	for _, mode := range []struct {
		name  string
		sql   string
		isInt bool
		aInt  int64
		bInt  int64
		aStr  string
		bStr  string
	}{
		{
			name:  "start_part_write_BAAB",
			sql:   "INSERT INTO twoid_part_log(partition_id, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)",
			isInt: true,
			aInt:  1,
			bInt:  2,
		},
		{
			name:  "start_uuid_write_BAAB",
			sql:   "INSERT INTO twoid_uuid_log(tenant, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)",
			isInt: false,
			aStr:  uuidA,
			bStr:  uuidB,
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			mkReq := func(worker string, ts time.Time, seq int64) []byte {
				pInt, pStr := mode.aInt, mode.aStr
				if worker == "B" {
					pInt, pStr = mode.bInt, mode.bStr
				}
				return mkTDSExecSQLThreeParams(mode.sql, mode.isInt, pInt, pStr, ts.Format(time.RFC3339), seq)
			}
			// Recorded in Pause 0 in order A, A, B, B with seq 105..108.
			a1 := mkFinalReviewBinMock("p0-a1", mkReq("A", base.Add(1*time.Second), 105), mkTwoIDRowResp("worker-A-1"), base.Add(1*time.Second), models.LifetimeSession)
			a2 := mkFinalReviewBinMock("p0-a2", mkReq("A", base.Add(2*time.Second), 106), mkTwoIDRowResp("worker-A-2"), base.Add(2*time.Second), models.LifetimeSession)
			b1 := mkFinalReviewBinMock("p0-b1", mkReq("B", base.Add(3*time.Second), 107), mkTwoIDRowResp("worker-B-1"), base.Add(3*time.Second), models.LifetimeSession)
			b2 := mkFinalReviewBinMock("p0-b2", mkReq("B", base.Add(4*time.Second), 108), mkTwoIDRowResp("worker-B-2"), base.Add(4*time.Second), models.LifetimeSession)
			t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true

			pool := []*models.Mock{a1, a2, b1, b2}
			names := []string{a1.Name, a2.Name, b1.Name, b2.Name}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(3*time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			// Replayed in order B, A, A, B with moved ts and fresh seq 5005..5008.
			steps := []struct {
				worker string
				want   string
				seq    int64
			}{
				{worker: "B", want: "worker-B-1", seq: 5005},
				{worker: "A", want: "worker-A-1", seq: 5006},
				{worker: "A", want: "worker-A-2", seq: 5007},
				{worker: "B", want: "worker-B-2", seq: 5008},
			}
			for i, st := range steps {
				live := mkReq(st.worker, liveBase.Add(time.Duration(i+1)*time.Second), st.seq)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
				if err != nil || !ok {
					t.Fatalf("step %d (%s): expected serve, got ok=%v err=%v", i, st.worker, ok, err)
				}
				got := decodeGenericRespData(t, resp)
				if !strings.Contains(got, st.want) {
					t.Fatalf("step %d (%s): SWAP! got %q, want substring %q", i, st.worker, got, st.want)
				}
			}
		})
	}
}

// TestGeneric_TwoID_StrongUUIDExhausted_And_WeakPartitionFallback verifies:
//   - Two tenants with constant UUIDs (STRONG): once tenant A's recordings are
//     used up, an extra call for tenant A does NOT steal tenant B's unused
//     recording.
//   - Two workers with numbers (WEAK): once worker A's recordings are used up,
//     weak filtering abstains and does NOT manufacture a refusal when worker B
//     has an unused recording (known limit B).
func TestGeneric_TwoID_StrongUUIDExhausted_And_WeakPartitionFallback(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	const (
		uuidA = "4a7e1c2b-9f3d-4b8a-81e5-2c6d9a0f4b11"
		uuidB = "8d3f5a9c-2e7b-4c1f-9a4e-7b2c5d8e1a22"
	)

	t.Run("strong_uuid_own_used_up_does_not_steal_other_tenant", func(t *testing.T) {
		sql := "INSERT INTO twoid_uuid_log(tenant, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)"
		mkReq := func(u string, ts time.Time, seq int64) []byte {
			return mkTDSExecSQLThreeParams(sql, false, 0, u, ts.Format(time.RFC3339), seq)
		}
		a1 := mkFinalReviewBinMock("p0-u-a1", mkReq(uuidA, base.Add(1*time.Second), 101), mkTwoIDRowResp("tenant-A-1"), base.Add(1*time.Second), models.LifetimeSession)
		b1 := mkFinalReviewBinMock("p0-u-b1", mkReq(uuidB, base.Add(2*time.Second), 102), mkTwoIDRowResp("tenant-B-1"), base.Add(2*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{a1, b1}
		names := []string{a1.Name, b1.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		// First A gets tenant-A-1.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(uuidA, liveBase.Add(1*time.Second), 5001)}, mm)
		if err != nil || !ok || !strings.Contains(decodeGenericRespData(t, resp), "tenant-A-1") {
			t.Fatalf("first A failed: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		// Second A (own used up, B still unused): MUST NOT get tenant-B-1!
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(uuidA, liveBase.Add(2*time.Second), 5002)}, mm)
		if err2 != nil {
			t.Fatalf("second A error: %v", err2)
		}
		if ok2 && strings.Contains(decodeGenericRespData(t, resp2), "tenant-B-1") {
			t.Fatalf("exhausted strong UUID tenant A MUST NOT steal tenant B's recording, got %q", decodeGenericRespData(t, resp2))
		}
		// B still gets tenant-B-1.
		ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(uuidB, liveBase.Add(3*time.Second), 5003)}, mm)
		if err3 != nil || !ok3 || !strings.Contains(decodeGenericRespData(t, resp3), "tenant-B-1") {
			t.Fatalf("B after exhausted A MUST still get tenant-B-1: ok=%v resp=%q err=%v", ok3, decodeGenericRespData(t, resp3), err3)
		}
	})

	t.Run("weak_partition_own_used_up_never_refuses_while_unused_exists", func(t *testing.T) {
		sql := "INSERT INTO twoid_part_log(partition_id, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)"
		mkReq := func(part int64, ts time.Time, seq int64) []byte {
			return mkTDSExecSQLThreeParams(sql, true, part, "", ts.Format(time.RFC3339), seq)
		}
		a1 := mkFinalReviewBinMock("p0-p-a1", mkReq(1, base.Add(1*time.Second), 101), mkTwoIDRowResp("part-1-row"), base.Add(1*time.Second), models.LifetimeSession)
		b1 := mkFinalReviewBinMock("p0-p-b1", mkReq(2, base.Add(2*time.Second), 102), mkTwoIDRowResp("part-2-row-1"), base.Add(2*time.Second), models.LifetimeSession)
		b2 := mkFinalReviewBinMock("p0-p-b2", mkReq(2, base.Add(3*time.Second), 103), mkTwoIDRowResp("part-2-row-2"), base.Add(3*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{a1, b1, b2}
		names := []string{a1.Name, b1.Name, b2.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		// First A gets part-1-row.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(1, liveBase.Add(1*time.Second), 5001)}, mm)
		if err != nil || !ok || !strings.Contains(decodeGenericRespData(t, resp), "part-1-row") {
			t.Fatalf("first part-1 failed: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		// Extra A when own recordings are used up: WEAK filter abstains so it
		// never manufactures a refusal while an unused recording remains.
		ok2, _, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(1, liveBase.Add(2*time.Second), 5002)}, mm)
		if err2 != nil || !ok2 {
			t.Fatalf("extra weak partition call MUST NOT be refused by weak owner filter: ok=%v err=%v", ok2, err2)
		}
		// Third call for worker B (d2) after d1, d1 still receives an answer.
		ok3, _, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(2, liveBase.Add(3*time.Second), 5003)}, mm)
		if err3 != nil || !ok3 {
			t.Fatalf("worker B call after d1, d1 must still be answered: ok=%v err=%v", ok3, err3)
		}
	})

	t.Run("not_held_in_open_test_weak_partition_ignores_other_pauses", func(t *testing.T) {
		sql := "INSERT INTO twoid_notheld(partition_id, ts) OUTPUT INSERTED.n VALUES (@p1, @p2)"
		mkReq := func(part string, ts time.Time) []byte {
			return mkTDSExecSQLTwoNVarParams(sql, part, ts.Format(time.RFC3339))
		}
		// Pause 0 (before test-1) and Pause 2 (after test-2) hold unused partition_id=1;
		// Pause 1 (curPause during open test-2) holds spent partition_id=1 + unused partition_id=2.
		p0A := mkFinalReviewBinMock("nh-p0-a", mkReq("1", base.Add(1*time.Second)), mkTwoIDRowResp("P0-A"), base.Add(1*time.Second), models.LifetimeSession)
		p1A := mkFinalReviewBinMock("nh-p1-a", mkReq("1", base.Add(16*time.Second)), mkTwoIDRowResp("P1-A"), base.Add(16*time.Second), models.LifetimeSession)
		p1B := mkFinalReviewBinMock("nh-p1-b", mkReq("2", base.Add(17*time.Second)), mkTwoIDRowResp("P1-B"), base.Add(17*time.Second), models.LifetimeSession)
		p1B.Noise = []string{"2"}
		p2A := mkFinalReviewBinMock("nh-p2-a", mkReq("1", base.Add(36*time.Second)), mkTwoIDRowResp("P2-A"), base.Add(36*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("nh-t1", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true
		t2Own := mkFinalReviewBinMock("nh-t2", []byte("SELECT 2\n"), []byte("2"), base.Add(22*time.Second), models.LifetimePerTest)
		t2Own.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		// test-1: [10s, 15s], pause 1: (15s, 20s), test-2: [20s, 25s], pause 2: (25s, ...)
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second, 20 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{p0A, p1A, p1B, p2A}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactWorker([]string{p0A.Name, p1A.Name, p1B.Name, p2A.Name})
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		// First call for partition_id=1 during open test-2 consumes curPause's P1-A.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("1", liveBase.Add(time.Second))}, mm)
		if err1 != nil || !ok1 || !strings.Contains(decodeGenericRespData(t, resp1), "P1-A") {
			t.Fatalf("first not-held partition_id=1 call want P1-A, got ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, resp1), err1)
		}
		// Second partition_id=1 call during open test-2 (not held): curPause's P1-A
		// is now spent while Pause 0 & Pause 2 still hold unused partition_id=1.
		// Must see 0 servable partition_id=1 in curPause, abstain, and serve
		// curPause's unused P1-B instead of falsely refusing.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("1", liveBase.Add(2*time.Second))}, mm)
		if err != nil || !ok {
			t.Fatalf("not-held open-test weak partition call must not falsely refuse: ok=%v err=%v", ok, err)
		}
		if got := decodeGenericRespData(t, resp); !strings.Contains(got, "P1-B") {
			t.Fatalf("not-held open-test weak partition call got %q, want curPause P1-B", got)
		}
	})
}

// TestGeneric_TwoID_ConcurrentTwoCallers_Race exercises two concurrent callers
// at the exact same moment under -race (both A+B concurrently and two A callers
// racing for A1/A2 with lost-claim fresh-list retry).
func TestGeneric_TwoID_ConcurrentTwoCallers_Race(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	sql := "INSERT INTO twoid_part_log(partition_id, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)"
	mkReq := func(part int64, ts time.Time, seq int64) []byte {
		return mkTDSExecSQLThreeParams(sql, true, part, "", ts.Format(time.RFC3339), seq)
	}

	a1 := mkFinalReviewBinMock("c-a1", mkReq(1, base.Add(1*time.Second), 101), mkTwoIDRowResp("worker-A-1"), base.Add(1*time.Second), models.LifetimeSession)
	a2 := mkFinalReviewBinMock("c-a2", mkReq(1, base.Add(2*time.Second), 102), mkTwoIDRowResp("worker-A-2"), base.Add(2*time.Second), models.LifetimeSession)
	b1 := mkFinalReviewBinMock("c-b1", mkReq(2, base.Add(3*time.Second), 103), mkTwoIDRowResp("worker-B-1"), base.Add(3*time.Second), models.LifetimeSession)
	b2 := mkFinalReviewBinMock("c-b2", mkReq(2, base.Add(4*time.Second), 104), mkTwoIDRowResp("worker-B-2"), base.Add(4*time.Second), models.LifetimeSession)
	t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true

	pool := []*models.Mock{a1, a2, b1, b2}
	names := []string{a1.Name, a2.Name, b1.Name, b2.Name}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
	seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
	mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, base.Add(3*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	type callSpec struct {
		part int64
		seq  int64
		want string
	}
	specs := []callSpec{
		{part: 2, seq: 5001, want: "worker-B-"},
		{part: 1, seq: 5002, want: "worker-A-"},
		{part: 1, seq: 5003, want: "worker-A-"},
		{part: 2, seq: 5004, want: "worker-B-"},
	}

	start := make(chan struct{})
	results := make([]string, len(specs))
	errs := make([]error, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, s callSpec) {
			defer wg.Done()
			<-start
			live := mkReq(s.part, liveBase.Add(time.Duration(idx+1)*time.Second), s.seq)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
			if err != nil {
				errs[idx] = err
				return
			}
			if !ok {
				errs[idx] = fmt.Errorf("caller %d (part=%d) refused", idx, s.part)
				return
			}
			results[idx] = decodeGenericRespData(t, resp)
		}(i, sp)
	}
	close(start)
	wg.Wait()

	seen := make(map[string]int, len(specs))
	for i, sp := range specs {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if !strings.Contains(results[i], sp.want) {
			t.Fatalf("caller %d (part=%d): SWAP! got %q, want %q", i, sp.part, results[i], sp.want)
		}
		seen[results[i]]++
		if seen[results[i]] > 1 {
			t.Fatalf("caller %d: duplicate recording served: %q", i, results[i])
		}
	}
}

// TestGeneric_TwoID_SpentUUID_And_ExactMatchingSuppressed_NoEndlessLoop
// proves with a strict 2-second deadline that when every recording belonging
// to UUID A is already spent in the store (both data-carrying and status-only
// shapes, and also after a PII-masked answer activates ExactMatchingSuppressed),
// the outside write matching loop terminates immediately without spinning.
func TestGeneric_TwoID_SpentUUID_And_ExactMatchingSuppressed_NoEndlessLoop(t *testing.T) {
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	const (
		uuidA = "11111111-1111-4111-8111-111111111111"
		uuidB = "22222222-2222-4222-8222-222222222222"
	)
	sql := "INSERT INTO twoid_spent_log(worker_id, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)"
	mkReq := func(uid string, ts time.Time, seq int64) []byte {
		return mkTDSExecSQLThreeParams(sql, false, 0, uid, ts.Format(time.RFC3339), seq)
	}
	runWithDeadline := func(t *testing.T, label string, req []byte, mm *proxy.MockManager) (bool, []models.Payload, error) {
		t.Helper()
		type res struct {
			ok   bool
			resp []models.Payload
			err  error
		}
		done := make(chan res, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		go func() {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			done <- res{ok: ok, resp: resp, err: err}
		}()
		select {
		case r := <-done:
			if ctx.Err() != nil {
				t.Fatalf("%s: hit 2s deadline (possible endless loop): %v", label, ctx.Err())
			}
			return r.ok, r.resp, r.err
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: exceeded 2s deadline (endless loop on spent UUID)", label)
			return false, nil, nil
		}
	}

	t.Run("all_uuid_a_spent_in_store_data_and_status_within_2s", func(t *testing.T) {
		a1 := mkFinalReviewBinMock("spent-a1", mkReq(uuidA, base.Add(1*time.Second), 101), mkTwoIDRowResp("A-1"), base.Add(1*time.Second), models.LifetimeSession)
		a2 := mkFinalReviewBinMock("spent-a2", mkReq(uuidA, base.Add(2*time.Second), 102), mkTwoIDRowResp("A-2"), base.Add(2*time.Second), models.LifetimeSession)
		b1 := mkFinalReviewBinMock("spent-b1", mkReq(uuidB, base.Add(3*time.Second), 103), mkTwoIDRowResp("B-1"), base.Add(3*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{a1, a2, b1}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{a1.Name, a2.Name, b1.Name})
		// Spend both UUID A recordings directly in the store.
		if !mm.MarkMockAsUsed(*a1) || !mm.MarkMockAsUsed(*a2) {
			t.Fatal("failed to pre-spend a1/a2 in store")
		}

		// Pause-0 repeat-last for spent UUID A must terminate within 2s and never steal B.
		ok0, resp0, err0 := runWithDeadline(t, "startup_spent_uuid_a", mkReq(uuidA, liveBase.Add(time.Second), 5001), mm)
		if err0 != nil {
			t.Fatalf("startup spent UUID A err: %v", err0)
		}
		if ok0 && strings.Contains(decodeGenericRespData(t, resp0), "B-1") {
			t.Fatalf("spent UUID A stole UUID B recording: %q", decodeGenericRespData(t, resp0))
		}

		// Pause-1 (between tests) with data-carrying spent UUID A must refuse within 2s.
		p1A1 := mkFinalReviewBinMock("p1-spent-a1", mkReq(uuidA, base.Add(20*time.Second), 201), mkTwoIDRowResp("P1-A-1"), base.Add(20*time.Second), models.LifetimeSession)
		p1B1 := mkFinalReviewBinMock("p1-spent-b1", mkReq(uuidB, base.Add(21*time.Second), 202), mkTwoIDRowResp("P1-B-1"), base.Add(21*time.Second), models.LifetimeSession)
		mmGap := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmGap.Close)
		mmGap.SetExactMatching(true)
		mmGap.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mmGap, base, []time.Duration{10 * time.Second, 30 * time.Second}, 5*time.Second)
		mmGap.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{p1A1, p1B1}, models.BaseTime, base.Add(3*time.Hour))
		mmGap.ServeExactTest("test-1", []*models.Mock{t1Own})
		mmGap.ServeExactPool(models.PoolKeyNone, []string{p1A1.Name, p1B1.Name})
		if !mmGap.MarkMockAsUsed(*p1A1) {
			t.Fatal("failed to pre-spend p1A1 in store")
		}
		ok1, resp1, err1 := runWithDeadline(t, "gap_spent_uuid_a", mkReq(uuidA, liveBase.Add(2*time.Second), 5002), mmGap)
		if err1 != nil {
			t.Fatalf("gap spent UUID A err: %v", err1)
		}
		if ok1 {
			t.Fatalf("gap spent UUID A must refuse without stealing B, got %q", decodeGenericRespData(t, resp1))
		}
		// UUID B still gets its own P1-B-1 recording after exhausted UUID A is refused.
		okB, respB, errB := runWithDeadline(t, "gap_uuid_b_after_spent_a", mkReq(uuidB, liveBase.Add(3*time.Second), 5003), mmGap)
		if errB != nil || !okB || !strings.Contains(decodeGenericRespData(t, respB), "P1-B-1") {
			t.Fatalf("gap UUID B after spent A want P1-B-1: ok=%v resp=%q err=%v", okB, decodeGenericRespData(t, respB), errB)
		}
	})

	t.Run("after_masked_answer_exact_matching_suppressed_within_2s", func(t *testing.T) {
		piiMock := mkFinalReviewBinMock("pii-masked-1", []byte("GET pii:user\n"), []byte("MASKED-VAL"), base.Add(12*time.Second), models.LifetimePerTest)
		piiMock.TestModeInfo.IsFiltered = true
		piiMock.Spec.Metadata[models.PIIFieldsMetadataKey] = "email"

		a1 := mkFinalReviewBinMock("sup-a1", mkReq(uuidA, base.Add(20*time.Second), 301), mkTwoIDRowResp("SUP-A-1"), base.Add(20*time.Second), models.LifetimeSession)
		b1 := mkFinalReviewBinMock("sup-b1", mkReq(uuidB, base.Add(21*time.Second), 302), mkTwoIDRowResp("SUP-B-1"), base.Add(21*time.Second), models.LifetimeSession)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second, 30 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{piiMock}, []*models.Mock{a1, b1}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{piiMock})

		// Serve the PII-masked recording inside test-1: exact matching must stay armed.
		okPII, _, errPII := runWithDeadline(t, "serve_pii_masked", []byte("GET pii:user\n"), mm)
		if errPII != nil || !okPII {
			t.Fatalf("serve PII-masked recording failed: ok=%v err=%v", okPII, errPII)
		}
		if mm.ExactMatchingSuppressed() || !mm.ExactMatchingArmed() {
			t.Fatalf("serving masked answer must never disable exact matching (suppressed=%v armed=%v)",
				mm.ExactMatchingSuppressed(), mm.ExactMatchingArmed())
		}

		// Enter pause 1 with a1 already spent in the store; call must finish well within 2s.
		mm.ServeExactPool(models.PoolKeyNone, []string{a1.Name, b1.Name})
		if !mm.MarkMockAsUsed(*a1) {
			t.Fatal("failed to pre-spend a1 after PII-masked answer")
		}
		_, _, errSup := runWithDeadline(t, "suppressed_spent_uuid_a", mkReq(uuidA, liveBase.Add(3*time.Second), 5003), mm)
		if errSup != nil {
			t.Fatalf("spent UUID A after ExactMatchingSuppressed err: %v", errSup)
		}
	})
}

// TestGeneric_TwoID_ZeroFalseEmptyOmitted_Vs_One verifies that zero, false,
// empty-string, and omitted owner fields distinguish worker 0 from worker 1
// without swapping recordings.
func TestGeneric_TwoID_ZeroFalseEmptyOmitted_Vs_One(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	t.Run("tds_partition_0_vs_1", func(t *testing.T) {
		sql := "INSERT INTO twoid_zero(partition_id, ts, seq) OUTPUT INSERTED.n VALUES (@p1, @p2, @p3)"
		mkReq := func(part int64, ts time.Time, seq int64) []byte {
			return mkTDSExecSQLThreeParams(sql, true, part, "", ts.Format(time.RFC3339), seq)
		}
		p0 := mkFinalReviewBinMock("z-p0", mkReq(0, base.Add(1*time.Second), 101), mkTwoIDRowResp("PART-0"), base.Add(1*time.Second), models.LifetimeSession)
		p1 := mkFinalReviewBinMock("z-p1", mkReq(1, base.Add(2*time.Second), 102), mkTwoIDRowResp("PART-1"), base.Add(2*time.Second), models.LifetimeSession)
		t1 := mkFinalReviewBinMock("z-t1", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{p0, p1}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name, p1.Name})

		// Ask partition 1 first, then partition 0: neither may swap.
		ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(1, liveBase.Add(time.Second), 5001)}, mm)
		if err1 != nil || !ok1 || !strings.Contains(decodeGenericRespData(t, r1), "PART-1") {
			t.Fatalf("partition 1 want PART-1, got ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, r1), err1)
		}
		ok0, r0, err0 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(0, liveBase.Add(2*time.Second), 5002)}, mm)
		if err0 != nil || !ok0 || !strings.Contains(decodeGenericRespData(t, r0), "PART-0") {
			t.Fatalf("partition 0 want PART-0, got ok=%v resp=%q err=%v", ok0, decodeGenericRespData(t, r0), err0)
		}
	})

	t.Run("json_false_vs_true_and_omitted_vs_1", func(t *testing.T) {
		mkJSON := func(body string) []byte { return []byte("POST /sync\n" + body) }
		fFalse := mkFinalReviewBinMock("j-false", mkJSON(`{"op":"sync","flag":false,"ts":"2026-12-27T10:00:01Z"}`), []byte(`{"row":"FLAG-FALSE"}`), base.Add(1*time.Second), models.LifetimeSession)
		fTrue := mkFinalReviewBinMock("j-true", mkJSON(`{"op":"sync","flag":true,"ts":"2026-12-27T10:00:02Z"}`), []byte(`{"row":"FLAG-TRUE"}`), base.Add(2*time.Second), models.LifetimeSession)
		t1 := mkFinalReviewBinMock("j-t1", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{fFalse, fTrue}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{fFalse.Name, fTrue.Name})

		okT, rT, errT := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkJSON(`{"op":"sync","flag":true,"ts":"2026-12-27T12:30:01Z"}`)}, mm)
		if errT != nil || !okT || !strings.Contains(decodeGenericRespData(t, rT), "FLAG-TRUE") {
			t.Fatalf("flag=true want FLAG-TRUE, got ok=%v resp=%q err=%v", okT, decodeGenericRespData(t, rT), errT)
		}
		okF, rF, errF := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkJSON(`{"op":"sync","flag":false,"ts":"2026-12-27T12:30:02Z"}`)}, mm)
		if errF != nil || !okF || !strings.Contains(decodeGenericRespData(t, rF), "FLAG-FALSE") {
			t.Fatalf("flag=false want FLAG-FALSE, got ok=%v resp=%q err=%v", okF, decodeGenericRespData(t, rF), errF)
		}

		// Omitted partition field on live vs partition=1 in candidate.
		omZero := mkFinalReviewBinMock("j-om0", mkJSON(`{"op":"emit","ts":"2026-12-27T10:00:01Z"}`), []byte(`{"row":"OMIT-0"}`), base.Add(1*time.Second), models.LifetimeSession)
		omOne := mkFinalReviewBinMock("j-om1", mkJSON(`{"op":"emit","partition":1,"ts":"2026-12-27T10:00:02Z"}`), []byte(`{"row":"PART-1"}`), base.Add(2*time.Second), models.LifetimeSession)
		mm2 := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm2.Close)
		mm2.SetExactMatching(true)
		mm2.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm2, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm2.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{omOne, omZero}, models.BaseTime, base.Add(3*time.Hour))
		mm2.ServeExactPool(models.PoolKeyNone, []string{omOne.Name, omZero.Name})

		// Ask omitted-partition first (even though omOne was recorded before omZero in pool order).
		okOm, rOm, errOm := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkJSON(`{"op":"emit","ts":"2026-12-27T12:30:01Z"}`)}, mm2)
		if errOm != nil || !okOm || !strings.Contains(decodeGenericRespData(t, rOm), "OMIT-0") {
			t.Fatalf("omitted partition want OMIT-0, got ok=%v resp=%q err=%v", okOm, decodeGenericRespData(t, rOm), errOm)
		}
		okP1, rP1, errP1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkJSON(`{"op":"emit","partition":1,"ts":"2026-12-27T12:30:02Z"}`)}, mm2)
		if errP1 != nil || !okP1 || !strings.Contains(decodeGenericRespData(t, rP1), "PART-1") {
			t.Fatalf("partition=1 want PART-1, got ok=%v resp=%q err=%v", okP1, decodeGenericRespData(t, rP1), errP1)
		}
	})

	t.Run("tds_empty_string_vs_1", func(t *testing.T) {
		sql := "INSERT INTO twoid_empty(worker, ts) OUTPUT INSERTED.n VALUES (@p1, @p2)"
		mkReq := func(w string, ts time.Time) []byte {
			return mkTDSExecSQLTwoNVarParams(sql, w, ts.Format(time.RFC3339))
		}
		m1 := mkFinalReviewBinMock("e-one", mkReq("1", base.Add(1*time.Second)), mkTwoIDRowResp("W-ONE"), base.Add(1*time.Second), models.LifetimeSession)
		mEmpty := mkFinalReviewBinMock("e-empty", mkReq("", base.Add(2*time.Second)), mkTwoIDRowResp("W-EMPTY"), base.Add(2*time.Second), models.LifetimeSession)
		t1 := mkFinalReviewBinMock("e-t1", []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
		t1.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{m1, mEmpty}, models.BaseTime, base.Add(3*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, mEmpty.Name})

		// Ask empty string first even though m1 precedes mEmpty in pool order.
		okE, rE, errE := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("", liveBase.Add(time.Second))}, mm)
		if errE != nil || !okE || !strings.Contains(decodeGenericRespData(t, rE), "W-EMPTY") {
			t.Fatalf("empty worker want W-EMPTY, got ok=%v resp=%q err=%v", okE, decodeGenericRespData(t, rE), errE)
		}
		ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq("1", liveBase.Add(2*time.Second))}, mm)
		if err1 != nil || !ok1 || !strings.Contains(decodeGenericRespData(t, r1), "W-ONE") {
			t.Fatalf("worker 1 want W-ONE, got ok=%v resp=%q err=%v", ok1, decodeGenericRespData(t, r1), err1)
		}
	})
}

// TestGeneric_TwoID_NumericAndDateShapedAccountIDs_AAB verifies that account
// IDs formatted as 10-digit numbers, 13-digit numbers (starting with 1 or 2),
// or YYYYMMDD strings far from the call clock are NOT misclassified as clocks
// and dropped by the owner filter: under A, A, B ordering, victim B always
// receives its own recording.
func TestGeneric_TwoID_NumericAndDateShapedAccountIDs_AAB(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := base.Add(2*time.Hour + 30*time.Minute)

	cases := []struct {
		name  string
		acctA string
		acctB string
	}{
		{name: "10_digit_text_1_and_2", acctA: "1987654321", acctB: "2123456789"},
		{name: "13_digit_text_1_and_2", acctA: "1700000000123", acctB: "2700000000456"},
		{name: "yyyymmdd_account_id", acctA: "20260114", acctB: "20260219"},
	}

	sql := "INSERT INTO twoid_acct_events(account_id, ts) OUTPUT INSERTED.n VALUES (@p1, @p2)"
	mkReq := func(acct string, ts time.Time) []byte {
		return mkTDSExecSQLTwoNVarParams(sql, acct, ts.Format(time.RFC3339))
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a1 := mkFinalReviewBinMock("acct-a1-"+tc.name, mkReq(tc.acctA, base.Add(1*time.Second)), mkTwoIDRowResp("ACCT-A-1"), base.Add(1*time.Second), models.LifetimeSession)
			a2 := mkFinalReviewBinMock("acct-a2-"+tc.name, mkReq(tc.acctA, base.Add(2*time.Second)), mkTwoIDRowResp("ACCT-A-2"), base.Add(2*time.Second), models.LifetimeSession)
			b1 := mkFinalReviewBinMock("acct-b1-"+tc.name, mkReq(tc.acctB, base.Add(3*time.Second)), mkTwoIDRowResp("ACCT-B-1"), base.Add(3*time.Second), models.LifetimeSession)
			t1 := mkFinalReviewBinMock("acct-t1-"+tc.name, []byte("SELECT 1\n"), []byte("1"), base.Add(12*time.Second), models.LifetimePerTest)
			t1.TestModeInfo.IsFiltered = true

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			seedGenericPauseSchedule(mm, base, []time.Duration{10 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{b1, a1, a2}, models.BaseTime, base.Add(3*time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{b1.Name, a1.Name, a2.Name})

			// Send A, A, B (even though b1 is first in pool order): A takes A1 & A2, victim B gets ACCT-B-1.
			okA1, rA1, errA1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(tc.acctA, liveBase.Add(1*time.Second))}, mm)
			if errA1 != nil || !okA1 || !strings.Contains(decodeGenericRespData(t, rA1), "ACCT-A-1") {
				t.Fatalf("call 1 (A=%s) want ACCT-A-1, got ok=%v resp=%q err=%v", tc.acctA, okA1, decodeGenericRespData(t, rA1), errA1)
			}
			okA2, rA2, errA2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(tc.acctA, liveBase.Add(2*time.Second))}, mm)
			if errA2 != nil || !okA2 || !strings.Contains(decodeGenericRespData(t, rA2), "ACCT-A-2") {
				t.Fatalf("call 2 (A=%s) want ACCT-A-2, got ok=%v resp=%q err=%v", tc.acctA, okA2, decodeGenericRespData(t, rA2), errA2)
			}
			okB, rB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(tc.acctB, liveBase.Add(3*time.Second))}, mm)
			if errB != nil || !okB || !strings.Contains(decodeGenericRespData(t, rB), "ACCT-B-1") {
				t.Fatalf("call 3 (victim B=%s) want ACCT-B-1, got ok=%v resp=%q err=%v", tc.acctB, okB, decodeGenericRespData(t, rB), errB)
			}
		})
	}
}
