package generic_test

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_OutsideRuleA_SQLServer_Same6000_FastVsFullCompare proves
// bit-for-bit differential equivalence between the cached pool-meta + single-pass
// releasedHit + identical-payload-deduped outside Rule A fast path and the
// un-shortcutted full scan across exact hits, reused-connection TDS
// RESETCONNECTION (Status=0x09) second-look calls, differing filter IDs,
// rejected per-test copies ahead of accepted session copies, misses, and both
// outside (with lifetime) and outsideold (no lifetime) pools.
func TestGeneric_OutsideRuleA_SQLServer_Same6000_FastVsFullCompare(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(time.Hour)

	recSelect := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "1500001", "")
	liveSelectReset := append([]byte(nil), recSelect...)
	liveSelectReset[1] = 0x09 // EOM | RESETCONNECTION on reused go-mssqldb conn

	recOtherID := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "1000007", "")
	liveOtherReset := append([]byte(nil), recOtherID...)
	liveOtherReset[1] = 0x09

	liveUnknownID := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "9999999", "")
	liveUnknownID[1] = 0x09

	recInsert := mkTDSExecSQLTwoNVarParams("INSERT INTO log_tbl(id) VALUES (@p1)", "2000001", "")
	liveInsertReset := append([]byte(nil), recInsert...)
	liveInsertReset[1] = 0x09

	liveUnmatched := mkTDSExecSQLTwoNVarParams("SELECT other_col FROM nonexistent_table WHERE x = @p1", "42", "")

	steps := []struct {
		name string
		req  []byte
	}{
		{"exact_select", recSelect},
		{"reset_select_1", liveSelectReset},
		{"reset_select_2", liveSelectReset},
		{"reset_other_id", liveOtherReset},
		{"reset_unknown_id_refused_by_filter_guard", liveUnknownID},
		{"reset_select_3", liveSelectReset},
		{"reset_insert", liveInsertReset},
		{"unmatched_select", liveUnmatched},
		{"reset_select_4", liveSelectReset},
	}

	runArm := func(t *testing.T, stripLifetime bool, bypass bool) ([]string, map[string]bool) {
		t.Helper()
		prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
		defer generic.SetOutsideRuleABypassFastPathForTest(prev)

		lt := models.LifetimeSession
		if stripLifetime {
			lt = models.Lifetime(0)
		}
		mocks := make([]*models.Mock, 0, 120)
		names := make([]string, 0, 120)

		// Put a spent per-test insert copy ahead of an unspent session insert
		// copy with identical request bytes to exercise accept==false -> retry
		// on duplicate payload signatures.
		mInsSpent := mkFinalReviewBinMock("ins-pertest-0", recInsert, []byte("wrote-pt"), baseTS.Add(time.Millisecond), models.LifetimePerTest)
		mInsSess := mkFinalReviewBinMock("ins-session-1", recInsert, []byte("wrote-sess"), baseTS.Add(2*time.Millisecond), lt)
		mocks = append(mocks, mInsSpent, mInsSess)
		names = append(names, mInsSpent.Name, mInsSess.Name)

		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("%d", 1000000+i)
			rb := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", id, "")
			m := mkFinalReviewBinMock(fmt.Sprintf("other-%02d", i), rb, []byte("own-"+id), baseTS.Add(time.Duration(10+i)*time.Millisecond), lt)
			mocks = append(mocks, m)
			names = append(names, m.Name)
		}
		for i := 0; i < 90; i++ {
			m := mkFinalReviewBinMock(fmt.Sprintf("sel-copy-%03d", i), recSelect, []byte(fmt.Sprintf("own-1500001-%03d", i)), baseTS.Add(time.Second+time.Duration(i)*time.Millisecond), lt)
			mocks = append(mocks, m)
			names = append(names, m.Name)
		}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)
		_ = mm.DeleteUnFilteredMock(*mInsSpent)

		out := make([]string, len(steps))
		for i, st := range steps {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{st.req}, mm)
			ans := ""
			if ok && len(resp) > 0 {
				ans = decodeGenericRespData(t, resp)
			}
			out[i] = fmt.Sprintf("ok=%v err=%v ans=%s", ok, err, ans)
		}
		spent := make(map[string]bool, len(mocks))
		for _, m := range mocks {
			spent[m.Name] = mm.MockSpent(m.Name)
		}
		return out, spent
	}

	for _, tc := range []struct {
		name          string
		stripLifetime bool
	}{
		{"outside", false},
		{"outsideold", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastOut, fastSpent := runArm(t, tc.stripLifetime, false)
			fullOut, fullSpent := runArm(t, tc.stripLifetime, true)
			mismatches := 0
			for i := range fastOut {
				if fastOut[i] != fullOut[i] {
					mismatches++
					t.Errorf("%s step %d (%s) mismatch:\n  FAST: %s\n  FULL: %s", tc.name, i, steps[i].name, fastOut[i], fullOut[i])
				}
			}
			spentMismatches := 0
			for k, v := range fastSpent {
				if fullSpent[k] != v {
					spentMismatches++
					t.Errorf("%s spent mismatch for %s: fast=%v full=%v", tc.name, k, v, fullSpent[k])
				}
			}
			t.Logf("GENERIC_RULEA_COMPARE mode=%s total_calls=%d mismatches=%d spent_mismatches=%d", tc.name, len(steps), mismatches, spentMismatches)
			if mismatches != 0 || spentMismatches != 0 {
				t.Fatalf("%s: fast vs full mismatch calls=%d spent=%d", tc.name, mismatches, spentMismatches)
			}
		})
	}
}

// TestGeneric_OutsideRuleA_SQLServer_Same6000_1ConnLatency measures the exact
// 6,003-copy SQL Server outside-of-test 1-connection reused-socket workload
// (Status=0x09 RESETCONNECTION), verifying low per-call latency on the fast
// path and comparing directly against the bypassed full scan.
func TestGeneric_OutsideRuleA_SQLServer_Same6000_1ConnLatency(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(time.Hour)

	recSelect := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", "1500001", "")
	liveSelectReset := append([]byte(nil), recSelect...)
	liveSelectReset[1] = 0x09

	const nCopies = 6003
	mocks := make([]*models.Mock, 0, nCopies+75)
	names := make([]string, 0, nCopies+75)
	for i := 0; i < 75; i++ {
		rb := mkTDSExecSQLTwoNVarParams("SELECT value FROM own WHERE id = @p1", fmt.Sprintf("%d", 1000000+i), "")
		m := mkFinalReviewBinMock(fmt.Sprintf("other-%03d", i), rb, []byte(fmt.Sprintf("own-%d", 1000000+i)), baseTS.Add(time.Duration(i)*time.Millisecond), models.LifetimeSession)
		mocks = append(mocks, m)
		names = append(names, m.Name)
	}
	for i := 0; i < nCopies; i++ {
		m := mkFinalReviewBinMock(fmt.Sprintf("mock-%04d", 3000+i), recSelect, []byte("own-1500001"), baseTS.Add(time.Second+time.Duration(i)*time.Millisecond), models.LifetimeSession)
		mocks = append(mocks, m)
		names = append(names, m.Name)
	}

	measure := func(t *testing.T, label string, bypass bool, nCalls int) (medMS, wallMS float64) {
		t.Helper()
		prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
		defer generic.SetOutsideRuleABypassFastPathForTest(prev)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, baseTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		lats := make([]int64, 0, nCalls)
		wall0 := time.Now()
		for i := 0; i < nCalls; i++ {
			t0 := time.Now()
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveSelectReset}, mm)
			dt := time.Since(t0).Microseconds()
			if err != nil || !ok || decodeGenericRespData(t, resp) != "own-1500001" {
				t.Fatalf("%s call %d failed: ok=%v err=%v", label, i, ok, err)
			}
			lats = append(lats, dt)
		}
		wall := time.Since(wall0)
		sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
		medMS = float64(lats[len(lats)/2]) / 1000.0
		p95MS := float64(lats[(len(lats)*95)/100]) / 1000.0
		wallMS = float64(wall.Microseconds()) / 1000.0
		t.Logf("SQLS_OUT1C_%s calls=%d med_ms=%.2f p95_ms=%.2f wall_ms=%.2f", label, nCalls, medMS, p95MS, wallMS)
		return medMS, wallMS
	}

	fastMed, fastWall := measure(t, "FAST", false, 20)
	fullMed, fullWall := measure(t, "FULL_BYPASSED", true, 5)
	t.Logf("SQLS_OUT1C_SPEEDUP med=%.1fx wall=%.1fx (fast_med=%.2fms vs full_med=%.2fms)", fullMed/max(fastMed, 0.01), fullWall/max(fastWall, 0.01), fastMed, fullMed)
	if fastMed >= fullMed/5 {
		t.Fatalf("expected >=5x median speedup on 6003-copy SQL Server outside 1-conn workload, got fast=%.2fms full=%.2fms", fastMed, fullMed)
	}
}
