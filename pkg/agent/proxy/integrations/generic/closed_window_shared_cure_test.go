package generic_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestGeneric_ClosedWindowSharedCure_SQLServerTDSAndGapVsOpenParity reproduces
// the default-mode (KEPLOY_PROVEN unset, exactView == nil) closed-window gap
// on SQL Server TDS INSERTs with new GUIDs after CloseActiveTestWindow, and
// proves that a call arriving in the gap and one arriving after the next
// test's window has opened get the exact same answer.
func TestGeneric_ClosedWindowSharedCure_SQLServerTDSAndGapVsOpenParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(24 * time.Hour)

	g1 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
	g2 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x02}
	gLive1 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x11}
	gLive2 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22}
	gLive3 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x33}
	gLive4 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x44}

	mkFixture := func(t *testing.T) (*proxy.MockManager, *models.Mock, *models.Mock) {
		t.Helper()
		m1 := mkFinalReviewBinMock("cw-tds-p1", mkTDSInsertPauseGUID(g1), []byte("TDS-REC-101"), baseTS.Add(22*time.Second), models.LifetimeSession)
		m2 := mkFinalReviewBinMock("cw-tds-p2", mkTDSInsertPauseGUID(g2), []byte("TDS-REC-102"), baseTS.Add(42*time.Second), models.LifetimeSession)
		t1Own := mkFinalReviewBinMock("cw-tds-t1", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("cw-tds-t2", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{m1, m2}, models.BaseTime, baseTS.Add(time.Hour))
		return mm, t1Own, t2Own
	}

	t.Run("closed_window_gap_enforces_pause_and_preserves_usage_across_test_2", func(t *testing.T) {
		mm, t1Own, t2Own := mkFixture(t)

		// Default-mode Test 1 open -> close (NO ServeExactPool, NO SetExactMatching).
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1Own}, baseTS.Add(10*time.Second), baseTS.Add(20*time.Second))
		mm.CloseActiveTestWindow()

		// Pause 1 gap call 1: serves TDS-REC-101.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(gLive1)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-REC-101" {
			t.Fatalf("pause 1 gap call 1: want TDS-REC-101, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}

		// Pause 1 gap extra call: MUST refuse (no Pause 2 steal, no reuse).
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(gLive2)}, mm); err == nil && ok {
			t.Fatalf("pause 1 gap extra call MUST refuse, got %q", decodeGenericRespData(t, resp))
		}

		// Test 2 open -> close: Pause 1's m1 MUST stay used so Pause 2 serves TDS-REC-102.
		mm.SetFilteredMocksWithWindow([]*models.Mock{t2Own}, baseTS.Add(30*time.Second), baseTS.Add(40*time.Second))
		mm.CloseActiveTestWindow()

		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(gLive3)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-REC-102" {
			t.Fatalf("pause 2 gap call 1: want TDS-REC-102, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSInsertPauseGUID(gLive4)}, mm); err == nil && ok {
			t.Fatalf("pause 2 gap extra call MUST refuse, got %q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("gap_and_open_next_window_give_same_answer", func(t *testing.T) {
		mkTSFixture := func(t *testing.T) (*proxy.MockManager, *models.Mock, *models.Mock) {
			t.Helper()
			p1 := mkGenericPauseTextMock("cw-gen-ts-p1", `PUT {"at":"`+baseTS.Add(22*time.Second).Format(time.RFC3339)+`","op":"stamp"}`, `{"row":"row-101"}`, baseTS.Add(22*time.Second), nil)
			p2 := mkGenericPauseTextMock("cw-gen-ts-p2", `PUT {"at":"`+baseTS.Add(42*time.Second).Format(time.RFC3339)+`","op":"stamp"}`, `{"row":"row-102"}`, baseTS.Add(42*time.Second), nil)
			t1Own := mkFinalReviewBinMock("cw-gen-ts-t1", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)
			t2Own := mkFinalReviewBinMock("cw-gen-ts-t2", []byte("GET /t2"), []byte("t2"), baseTS.Add(35*time.Second), models.LifetimePerTest)

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{p1, p2}, models.BaseTime, baseTS.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{p1.Name, p2.Name}, []string{p1.Name, p2.Name})
			return mm, t1Own, t2Own
		}

		mmGap, t1Gap, _ := mkTSFixture(t)
		mmGap.SetFilteredMocksWithWindow([]*models.Mock{t1Gap}, baseTS.Add(10*time.Second), baseTS.Add(20*time.Second))
		mmGap.CloseActiveTestWindow()

		mmOpen, t1Open, t2Open := mkTSFixture(t)
		mmOpen.SetFilteredMocksWithWindow([]*models.Mock{t1Open}, baseTS.Add(10*time.Second), baseTS.Add(20*time.Second))
		mmOpen.CloseActiveTestWindow()
		mmOpen.SetFilteredMocksWithWindow([]*models.Mock{t2Open}, baseTS.Add(30*time.Second), baseTS.Add(40*time.Second))

		req1 := []byte(`PUT {"at":"` + liveNow.Format(time.RFC3339) + `","op":"stamp"}`)
		req2 := []byte(`PUT {"at":"` + liveNow.Add(time.Second).Format(time.RFC3339) + `","op":"stamp"}`)

		okGap1, respGap1, errGap1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req1}, mmGap)
		okOpen1, respOpen1, errOpen1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req1}, mmOpen)
		if errGap1 != nil || !okGap1 || errOpen1 != nil || !okOpen1 ||
			decodeGenericRespData(t, respGap1) != `{"row":"row-101"}` ||
			decodeGenericRespData(t, respGap1) != decodeGenericRespData(t, respOpen1) {
			t.Fatalf("call 1 parity mismatch: gap=(ok=%v resp=%q err=%v) open=(ok=%v resp=%q err=%v)",
				okGap1, decodeGenericRespData(t, respGap1), errGap1,
				okOpen1, decodeGenericRespData(t, respOpen1), errOpen1)
		}

		okGap2, respGap2, errGap2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req2}, mmGap)
		okOpen2, respOpen2, errOpen2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req2}, mmOpen)
		if (errGap2 == nil && okGap2) || (errOpen2 == nil && okOpen2) {
			t.Fatalf("call 2 parity mismatch: gap=(ok=%v resp=%q err=%v) open=(ok=%v resp=%q err=%v), want both refused",
				okGap2, decodeGenericRespData(t, respGap2), errGap2,
				okOpen2, decodeGenericRespData(t, respOpen2), errOpen2)
		}
	})

	t.Run("b2_outside_cache_6000_recordings_1_and_200_callers_in_gap", func(t *testing.T) {
		const nRecs = 6000
		pool := make([]*models.Mock, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			m := mkGenericPauseTextMock(
				fmt.Sprintf("cw-gen-6k-%05d", i),
				fmt.Sprintf("GET /gen-item/%d", i),
				fmt.Sprintf("VAL-%d", i),
				baseTS.Add(22*time.Second+time.Duration(i)*time.Microsecond),
				nil,
			)
			pool = append(pool, m)
		}
		t1Own := mkFinalReviewBinMock("cw-gen-6k-t1", []byte("GET /t1"), []byte("t1"), baseTS.Add(15*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		seedGenericPauseSchedule(mm, baseTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, baseTS.Add(time.Hour))
		mm.SetFilteredMocksWithWindow([]*models.Mock{t1Own}, baseTS.Add(10*time.Second), baseTS.Add(20*time.Second))
		mm.CloseActiveTestWindow()

		// 1-caller warm-up builds the cached outside snapshot once.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("GET /gen-item/0")}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "VAL-0" {
			t.Fatalf("1-caller warm-up failed: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}

		// 200 concurrent callers in the gap MUST hit the cached snapshot.
		start := time.Now()
		var wg sync.WaitGroup
		errCh := make(chan error, 200)
		for i := 0; i < 200; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf("GET /gen-item/%d", idx))}, mm)
				want := fmt.Sprintf("VAL-%d", idx)
				if err != nil || !ok || decodeGenericRespData(t, resp) != want {
					errCh <- fmt.Errorf("caller %d: ok=%v resp=%q err=%v want %q", idx, ok, decodeGenericRespData(t, resp), err, want)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("200 concurrent generic gap callers at 6,000 recordings took %v (cache regression?)", elapsed)
		}
	})
}
