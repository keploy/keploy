package generic_test

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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

type uncachedGenericOutsidePoolDB struct {
	*proxy.MockManager
}

func (u *uncachedGenericOutsidePoolDB) OutsidePoolRevision(models.Kind) uint64 { return 0 }
func (u *uncachedGenericOutsidePoolDB) BaseMockDb() integrations.MockMemDb     { return u.MockManager }

// TestGeneric_ClosedWindowSharedCure_Q17_RandomCacheOnVsOff_4096Calls proves
// Question 17 in default mode (SetExactMatching(true), seeded windows,
// CloseActiveTestWindow, NO ServeExact*): compares the default-mode cached
// outside pool (OutsidePoolRevision != 0) against cache-off
// (OutsidePoolRevision == 0) across >= 4,000 randomized calls spanning app
// start, open tests, and gaps, asserting identical matched recording name,
// refusal/answer outcome, and full used-mark set after every single call.
func TestGeneric_ClosedWindowSharedCure_Q17_RandomCacheOnVsOff_4096Calls(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	logger := zap.NewNop()
	baseTS := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	liveNow := baseTS.Add(24 * time.Hour)

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: baseTS.Add(10 * time.Second), End: baseTS.Add(15 * time.Second)},
		{TestCase: "test-2", Start: baseTS.Add(30 * time.Second), End: baseTS.Add(35 * time.Second)},
		{TestCase: "test-3", Start: baseTS.Add(50 * time.Second), End: baseTS.Add(55 * time.Second)},
	}

	buildSet := func(t *testing.T) (*proxy.MockManager, []*models.Mock, []string) {
		t.Helper()
		var pool []*models.Mock
		var names []string
		addPool := func(m *models.Mock) {
			pool = append(pool, m)
			names = append(names, m.Name)
		}

		// Pause 0 (app start): startup reads, session reads, data-bearing writes, plain-OK heartbeats.
		for i := 0; i < 2; i++ {
			nm := fmt.Sprintf("gen-p0-boot-%d", i)
			m := mkGenericPauseTextMock(nm, fmt.Sprintf("GET /boot/%d", i), fmt.Sprintf(`{"rec":"%s"}`, nm), baseTS.Add(time.Duration(i+1)*time.Second), nil)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = false
			addPool(m)
		}
		for i := 0; i < 2; i++ {
			nm := fmt.Sprintf("gen-p0-sess-%d", i)
			m := mkGenericPauseTextMock(nm, fmt.Sprintf("GET /sess/%d", i), fmt.Sprintf(`{"rec":"%s"}`, nm), baseTS.Add(time.Duration(i+3)*time.Second), nil)
			addPool(m)
		}
		for wi, w := range []string{"alpha", "beta"} {
			nm := fmt.Sprintf("gen-p0-write-%s", w)
			m := mkGenericPauseTextMock(
				nm,
				fmt.Sprintf(`POST /jobs {"worker":"%s","run_id":"11111111-1111-4111-8111-0000000000%02d"}`, w, wi+1),
				fmt.Sprintf(`{"rec":"%s","seq":%d}`, nm, 100+wi),
				baseTS.Add(time.Duration(5+wi)*time.Second), nil,
			)
			addPool(m)
		}
		hb0 := mkGenericPauseTextMock("gen-p0-hb", fmt.Sprintf(`POST /hb {"ts":"%s"}`, baseTS.Add(7*time.Second).Format(time.RFC3339)), "OK", baseTS.Add(7*time.Second), nil)
		addPool(hb0)

		// Pause 1 (gap 1) & Pause 2 (gap 2): worker writes, TDS binary inserts, plain-OK heartbeats.
		for pIdx, pOff := range []time.Duration{20 * time.Second, 40 * time.Second} {
			for wi, w := range []string{"alpha", "beta"} {
				for cIdx := 0; cIdx < 2; cIdx++ {
					seq := 200 + pIdx*50 + wi*10 + cIdx
					nm := fmt.Sprintf("gen-p%d-write-%s-%d", pIdx+1, w, cIdx)
					m := mkGenericPauseTextMock(
						nm,
						fmt.Sprintf(`POST /jobs {"worker":"%s","run_id":"22222222-2222-4222-8222-00000000%04d"}`, w, seq),
						fmt.Sprintf(`{"rec":"%s","seq":%d}`, nm, seq),
						baseTS.Add(pOff+time.Duration(wi*2+cIdx+1)*time.Second), nil,
					)
					addPool(m)
				}
			}
			g := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, byte(pIdx + 1), 0x01}
			nmTDS := fmt.Sprintf("gen-p%d-tds", pIdx+1)
			addPool(mkFinalReviewBinMock(nmTDS, mkTDSInsertPauseGUID(g), []byte(fmt.Sprintf(`{"rec":"%s"}`, nmTDS)), baseTS.Add(pOff+5*time.Second), models.LifetimeSession))

			nmHB := fmt.Sprintf("gen-p%d-hb", pIdx+1)
			addPool(mkGenericPauseTextMock(nmHB, fmt.Sprintf(`POST /hb {"ts":"%s"}`, baseTS.Add(pOff+6*time.Second).Format(time.RFC3339)), "OK", baseTS.Add(pOff+6*time.Second), nil))
		}

		testMocks := make([]*models.Mock, 3)
		for ti := 0; ti < 3; ti++ {
			nm := fmt.Sprintf("gen-t%d-own", ti+1)
			m := mkFinalReviewBinMock(nm, []byte(fmt.Sprintf("GET /own/%d", ti+1)), []byte(fmt.Sprintf(`{"rec":"%s"}`, nm)), windows[ti].Start.Add(time.Second), models.LifetimePerTest)
			testMocks[ti] = m
			names = append(names, nm)
		}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(testMocks, pool, models.BaseTime, baseTS.Add(time.Hour))
		return mm, testMocks, names
	}

	rng := rand.New(rand.NewSource(202612280116))
	const cycles = 32
	const callsPerCycle = 128 // 32 * 128 = 4,096 calls (>= 4,000)
	totalCalls := 0
	servedCalls := 0
	refusedCalls := 0
	startCalls := 0
	openCalls := 0
	gapCalls := 0

	for cycle := 0; cycle < cycles; cycle++ {
		mmOn, tMocksOn, allNames := buildSet(t)
		mmOff, tMocksOff, _ := buildSet(t)
		dbOff := &uncachedGenericOutsidePoolDB{MockManager: mmOff}

		if revOn, okOn := integrations.OutsidePoolRevision(mmOn, models.GENERIC); !okOn || revOn == 0 || !integrations.KeptGeneration(revOn) {
			t.Fatalf("cycle %d: expected cached store keepable non-zero revision, got rev=%d ok=%v", cycle, revOn, okOn)
		}
		if revOff, _ := integrations.OutsidePoolRevision(dbOff, models.GENERIC); revOff != 0 {
			t.Fatalf("cycle %d: expected uncached store revision 0, got %d", cycle, revOff)
		}

		phase := 0
		for step := 0; step < callsPerCycle; step++ {
			switch step {
			case 20:
				phase = 1
				mmOn.SetFilteredMocksWithWindow([]*models.Mock{tMocksOn[0]}, windows[0].Start, windows[0].End)
				mmOff.SetFilteredMocksWithWindow([]*models.Mock{tMocksOff[0]}, windows[0].Start, windows[0].End)
			case 34:
				phase = 2
				mmOn.CloseActiveTestWindow()
				mmOff.CloseActiveTestWindow()
			case 62:
				phase = 3
				mmOn.SetFilteredMocksWithWindow([]*models.Mock{tMocksOn[1]}, windows[1].Start, windows[1].End)
				mmOff.SetFilteredMocksWithWindow([]*models.Mock{tMocksOff[1]}, windows[1].Start, windows[1].End)
			case 76:
				phase = 4
				mmOn.CloseActiveTestWindow()
				mmOff.CloseActiveTestWindow()
			case 102:
				phase = 5
				mmOn.SetFilteredMocksWithWindow([]*models.Mock{tMocksOn[2]}, windows[2].Start, windows[2].End)
				mmOff.SetFilteredMocksWithWindow([]*models.Mock{tMocksOff[2]}, windows[2].Start, windows[2].End)
			case 114:
				phase = 6
				mmOn.CloseActiveTestWindow()
				mmOff.CloseActiveTestWindow()
			}
			switch phase {
			case 0:
				startCalls++
			case 1, 3, 5:
				openCalls++
			default:
				gapCalls++
			}

			var req []byte
			switch rng.Intn(7) {
			case 0:
				req = []byte(fmt.Sprintf("GET /boot/%d", rng.Intn(2)))
			case 1:
				req = []byte(fmt.Sprintf("GET /sess/%d", rng.Intn(2)))
			case 2, 3:
				w := "alpha"
				if rng.Intn(2) == 1 {
					w = "beta"
				}
				req = []byte(fmt.Sprintf(`POST /jobs {"worker":"%s","run_id":"aaaaaaaa-%04x-4aaa-8aaa-%012x"}`, w, cycle, step))
			case 4:
				req = []byte(fmt.Sprintf(`POST /hb {"ts":"%s"}`, liveNow.Add(time.Duration(cycle*callsPerCycle+step)*time.Second).Format(time.RFC3339)))
			case 5:
				g := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x48, 0x99, 0x88, 0x77, 0x66, byte(cycle), byte(step), 0x33, 0x11}
				req = mkTDSInsertPauseGUID(g)
			default:
				req = []byte(fmt.Sprintf("GET /own/%d", rng.Intn(3)+1))
			}

			okOn, respOn, errOn := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mmOn)
			okOff, respOff, errOff := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, dbOff)
			totalCalls++

			answeredOn := okOn && errOn == nil
			answeredOff := okOff && errOff == nil
			if answeredOn != answeredOff || (errOn != nil) != (errOff != nil) {
				t.Fatalf("cycle %d step %d phase %d outcome mismatch: cached=(ok=%v err=%v) uncached=(ok=%v err=%v)",
					cycle, step, phase, okOn, errOn, okOff, errOff)
			}
			if answeredOn {
				servedCalls++
				gotOn, gotOff := decodeGenericRespData(t, respOn), decodeGenericRespData(t, respOff)
				if gotOn != gotOff {
					t.Fatalf("cycle %d step %d phase %d recording mismatch: cached=%q uncached=%q",
						cycle, step, phase, gotOn, gotOff)
				}
			} else {
				refusedCalls++
			}
			for _, nm := range allNames {
				if mmOn.MockSpent(nm) != mmOff.MockSpent(nm) {
					t.Fatalf("cycle %d step %d phase %d used-mark mismatch on %q: cached=%v uncached=%v",
						cycle, step, phase, nm, mmOn.MockSpent(nm), mmOff.MockSpent(nm))
				}
			}
		}
	}

	if totalCalls < 4000 || servedCalls == 0 || refusedCalls == 0 || startCalls == 0 || openCalls == 0 || gapCalls == 0 {
		t.Fatalf("incomplete coverage: total=%d served=%d refused=%d start=%d open=%d gap=%d",
			totalCalls, servedCalls, refusedCalls, startCalls, openCalls, gapCalls)
	}
	t.Logf("GENERIC_Q17_CACHE_ON_VS_OFF calls=%d served=%d refused=%d start=%d open=%d gap=%d parity=EXACT",
		totalCalls, servedCalls, refusedCalls, startCalls, openCalls, gapCalls)
}
