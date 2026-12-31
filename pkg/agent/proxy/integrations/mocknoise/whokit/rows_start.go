package whokit

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// runStartServeRows executes Rows 26-29 for shared mocknoise.StartServe:
//   - Row 26: 300 similar app-start calls (with raw IDs included as keys across
//     5,000 startup recordings) -> 300 right, 0 wrong customer, <=300 loads,
//     <=1 index build, 0 per-caller list copies under -race.
//   - Row 27: Key-matched single recording served ONLY when BOTH the parser's
//     complete comparison says "same" AND every WHO place agrees (raw ID
//     collision, >256B Bearer/JWT WHO diff, or non-WHO complete-compare diff
//     MUST NOT serve wrong customer).
//   - Row 28: Unreadable WHO place (truncated/corrupt, >4096B, NUL/non-UTF-8,
//     duplicate JSON keys) counts as NOT agreed -> never serves wrong customer.
//   - Row 29: Exactly one candidate left = serve; 0 or >=2 candidates = go the
//     way before ONCE per shape (not once per caller across 300 callers).
func runStartServeRows(r testRunner, a Adapter, forms []string) {
	r.Helper()

	// Row 26: StartServe300SimilarCallsCounts
	const (
		startPoolSize = 5000
		startCalls    = 300
	)
	forEachForm(r, forms, "Row26_StartServe300SimilarCallsCounts/300_calls_300_loads_1_build_0_wrong", func(sub testRunner, form string) Outcome {
		waveID := "whokit-start26-300-" + form
		specs := make([]MockSpec, startPoolSize)
		for i := 0; i < startPoolSize; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-start-%05d", i+1),
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: fmt.Sprintf("start-ok-%05d", i+1),
				Body: map[string]any{
					"raw_id":   kitUUID("start-raw", i+1),
					"email":    fmt.Sprintf("boot-%05d@start.test", i+1),
					"endpoint": "bootstrap_config",
				},
			}
		}
		built := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		var (
			rightCnt    atomic.Int64
			wrongCnt    atomic.Int64
			maxBuilds   atomic.Int64
			totalLoads  atomic.Int64
			totalCopies atomic.Int64
		)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(startCalls)
		for i := 0; i < startCalls; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				recNum := (idx*13)%startPoolSize + 1
				wantName := fmt.Sprintf("m-start-%05d", recNum)
				sc := defaultScenario(fmt.Sprintf("row26_start_%s_%03d", form, idx), form, ScopeBeforeFirstTest, OpRead)
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = startCalls
				sc.ScaleRecordings = startPoolSize
				sc.Mocks = built
				sc.Live = LiveSpec{
					Form: form,
					Op:   OpRead,
					Body: map[string]any{
						"raw_id":   kitUUID("start-raw", recNum),
						"email":    fmt.Sprintf("boot-%05d@start.test", recNum),
						"endpoint": "bootstrap_config",
					},
				}
				out := a.Execute(t, sc)
				if out.Builds > 0 {
					for {
						cur := maxBuilds.Load()
						if out.Builds <= cur || maxBuilds.CompareAndSwap(cur, out.Builds) {
							break
						}
					}
				}
				totalLoads.Add(out.WarmDiskLoads)
				totalCopies.Add(out.PerCallerListCopies)
				if out.Served && !out.Refused && out.ServedMockName == wantName {
					rightCnt.Add(1)
				} else {
					wrongCnt.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if rightCnt.Load() != startCalls || wrongCnt.Load() != 0 {
			sub.Fatalf("form=%s Row 26 StartServe 300 similar calls: right=%d/%d wrong=%d", form, rightCnt.Load(), startCalls, wrongCnt.Load())
		}
		builds := maxBuilds.Load()
		loads := totalLoads.Load()
		copies := totalCopies.Load()
		if a.ScaleWaveStats != nil {
			builds, loads, copies = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, loads = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s Row 26 StartServe 300 calls ran %d index builds (want <= 1)", form, builds)
		}
		if loads > startCalls {
			sub.Fatalf("form=%s Row 26 StartServe 300 calls ran %d loads (want <= %d)", form, loads, startCalls)
		}
		if copies > 0 {
			sub.Fatalf("form=%s Row 26 StartServe 300 calls made %d list copies (want 0)", form, copies)
		}
		return Outcome{Served: true, ServedMockName: "m-start-ok", Builds: builds, WarmDiskLoads: loads}
	})

	// Row 26b (startcoll- counter + customer): 300 recorded startup calls where
	// every customer AND every counter (call_no 1..300) was recorded once. On
	// replay, concurrent startup assigns a different counter (301-i) to cust-i.
	// The counter alone MUST NEVER rule out cust-i (nor serve cust-(301-i)):
	// exactly one recording agrees on the customer -> 300/300 right, 0 wrong.
	forEachForm(r, forms, "Row26_StartServe300SimilarCallsCounts/counter_never_rules_out_recorded_customer", func(sub testRunner, form string) Outcome {
		waveID := "whokit-start26b-counter-" + form
		specs := make([]MockSpec, startCalls)
		for i := 0; i < startCalls; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-cnt-%03d", i+1),
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: fmt.Sprintf("cnt-ok-%03d", i+1),
				Body: map[string]any{
					"call_no":  fmt.Sprintf("%d", i+1),
					"email":    fmt.Sprintf("cust-cnt-%03d@start.test", i+1),
					"endpoint": "bootstrap_counter",
				},
			}
		}
		built := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		var (
			rightCnt    atomic.Int64
			wrongCnt    atomic.Int64
			maxBuilds   atomic.Int64
			totalCopies atomic.Int64
		)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(startCalls)
		for i := 0; i < startCalls; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				recNum := idx + 1
				swappedCounter := startCalls - idx // belongs to another recorded call
				if swappedCounter == recNum {
					swappedCounter = recNum + 1
				}
				wantName := fmt.Sprintf("m-cnt-%03d", recNum)
				sc := defaultScenario(fmt.Sprintf("row26_cnt_%s_%03d", form, idx), form, ScopeBeforeFirstTest, OpRead)
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = startCalls
				sc.ScaleRecordings = startCalls
				sc.Mocks = built
				sc.Live = LiveSpec{
					Form: form,
					Op:   OpRead,
					Body: map[string]any{
						"call_no":  fmt.Sprintf("%d", swappedCounter),
						"email":    fmt.Sprintf("cust-cnt-%03d@start.test", recNum),
						"endpoint": "bootstrap_counter",
					},
				}
				out := a.Execute(t, sc)
				if out.Builds > 0 {
					for {
						cur := maxBuilds.Load()
						if out.Builds <= cur || maxBuilds.CompareAndSwap(cur, out.Builds) {
							break
						}
					}
				}
				totalCopies.Add(out.PerCallerListCopies)
				if out.Served && !out.Refused && out.ServedMockName == wantName {
					rightCnt.Add(1)
				} else {
					wrongCnt.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if rightCnt.Load() != startCalls || wrongCnt.Load() != 0 {
			sub.Fatalf("form=%s Row 26b counter+customer startcoll-: right=%d/%d wrong=%d (counter alone must never rule out recorded customer)",
				form, rightCnt.Load(), startCalls, wrongCnt.Load())
		}
		builds := maxBuilds.Load()
		copies := totalCopies.Load()
		if a.ScaleWaveStats != nil {
			builds, _, copies = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, _ = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s Row 26b counter+customer ran %d index builds (want <= 1)", form, builds)
		}
		if copies > 0 {
			sub.Fatalf("form=%s Row 26b counter+customer made %d list copies (want 0)", form, copies)
		}
		return Outcome{Served: true, ServedMockName: "m-cnt-ok", Builds: builds}
	})

	// Row 26c (exact recording last of 2,000): 2,000 startup recordings share
	// the same shape; the byte-equal recording is the 2,000th (last) entry.
	// StartServe MUST find it by key FIRST (never capping at 64 and returning
	// the first recording r0 or refusing), with <=1 build and <=2 loads.
	forEachForm(r, forms, "Row26_StartServe300SimilarCallsCounts/exact_match_last_of_2000_found_by_key_first", func(sub testRunner, form string) Outcome {
		const nRecs = 2000
		waveID := "whokit-start26c-last2k-" + form
		specs := make([]MockSpec, nRecs)
		for i := 0; i < nRecs; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-last2k-%04d", i),
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: fmt.Sprintf("r%d", i),
				Body: map[string]any{
					"raw_id":   fmt.Sprintf("tok_p2k_%04d_abc", i),
					"email":    fmt.Sprintf("cust-last2k-%04d@start.test", i),
					"endpoint": "bootstrap_last2k",
				},
			}
		}
		built := a.buildMocks(sub, form, specs)
		sc := defaultScenario("row26_last2k_"+form, form, ScopeBeforeFirstTest, OpRead)
		sc.ColdWaveID = waveID
		sc.ScaleRecordings = nRecs
		sc.Mocks = built
		sc.Live = LiveSpec{
			Form: form,
			Op:   OpRead,
			Body: map[string]any{
				"raw_id":   fmt.Sprintf("tok_p2k_%04d_abc", nRecs-1),
				"email":    fmt.Sprintf("cust-last2k-%04d@start.test", nRecs-1),
				"endpoint": "bootstrap_last2k",
			},
		}
		out := a.Execute(sub.TestingT(), sc)
		wantName := fmt.Sprintf("m-last2k-%04d", nRecs-1)
		if !out.Served || out.Refused || out.ServedMockName != wantName {
			sub.Fatalf("form=%s Row 26c last-of-2000 exact match: want %s (r1999), got served=%v refused=%v mock=%q resp=%q",
				form, wantName, out.Served, out.Refused, out.ServedMockName, out.ResponseTag)
		}
		builds, loads := out.Builds, out.WarmDiskLoads
		if a.ScaleWaveStats != nil {
			builds, loads, _ = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, loads = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s Row 26c last-of-2000 ran %d builds (want <= 1)", form, builds)
		}
		if loads > 2 {
			sub.Fatalf("form=%s Row 26c last-of-2000 ran %d loads (want <= 2 via key lookup)", form, loads)
		}
		return out
	})

	// Row 27: StartServeWrongWHOOrCompleteCompareDisagreesRefuses
	forEachForm(r, forms, "Row27_StartServeWrongWHOOrCompleteCompareDisagreesRefuses/raw_id_key_collision_wrong_who", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row27_start_wrong_who", form, ScopeBeforeFirstTest, OpRead)
		sc.Specs = []MockSpec{
			{
				Name:        "m-start-alice",
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "start-alice",
				Body: map[string]any{
					"raw_id":   kitUUID("start-27", 1),
					"email":    "alice@start.test",
					"auth_jwt": "Bearer " + strings.Repeat("a", 300),
				},
			},
		}
		// Same raw_id key, but DIFFERENT WHO (email + >256B Bearer JWT) -> MUST NOT serve m-start-alice!
		sc.Live = LiveSpec{
			Op: OpRead,
			Body: map[string]any{
				"raw_id":   kitUUID("start-27", 1),
				"email":    "bob-wrong-customer@start.test",
				"auth_jwt": "Bearer " + strings.Repeat("b", 300),
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served && out.ServedMockName == "m-start-alice" {
			sub.Fatalf("form=%s Row 27 StartServe served wrong customer m-start-alice on key collision: got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row27_StartServeWrongWHOOrCompleteCompareDisagreesRefuses/complete_compare_disagrees", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row27_start_complete_disagree", form, ScopeBeforeFirstTest, OpRead)
		sc.Specs = []MockSpec{
			{
				Name:        "m-start-v1",
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "start-v1",
				Body: map[string]any{
					"raw_id":    kitUUID("start-27", 2),
					"email":     "alice@start.test",
					"op_detail": "mode=read_primary",
				},
			},
		}
		// Same raw_id key and same email WHO, but parser complete comparison disagrees (op_detail).
		sc.Live = LiveSpec{
			Op: OpRead,
			Body: map[string]any{
				"raw_id":    kitUUID("start-27", 2),
				"email":     "alice@start.test",
				"op_detail": "mode=write_replica",
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served && out.ServedMockName == "m-start-v1" {
			sub.Fatalf("form=%s Row 27 StartServe served m-start-v1 despite complete-comparison disagreement: got out=%+v", form, out)
		}
		return out
	})

	// Row 28: StartServeUnreadableWHOPlaceNotAgreed
	unreadableCases := []struct {
		name   string
		recRaw []byte
	}{
		{
			name:   "truncated_corrupt_who",
			recRaw: []byte(`{"raw_id":"` + kitUUID("start-28", 1) + `","email":"alice@start.test"`),
		},
		{
			name:   "oversized_over_4096b_who",
			recRaw: []byte(`{"raw_id":"` + kitUUID("start-28", 1) + `","email":"` + strings.Repeat("z", 4200) + `@start.test"}`),
		},
		{
			name:   "nul_non_utf8_who",
			recRaw: []byte("{\"raw_id\":\"" + kitUUID("start-28", 1) + "\",\"email\":\"alice\x00\xff@start.test\"}"),
		},
		{
			name:   "duplicate_json_keys_who",
			recRaw: []byte(`{"raw_id":"` + kitUUID("start-28", 1) + `","email":"alice@start.test","email":"bob@start.test"}`),
		},
	}
	for _, uc := range unreadableCases {
		tc := uc
		forEachForm(r, forms, "Row28_StartServeUnreadableWHOPlaceNotAgreed/"+tc.name, func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row28_"+tc.name, form, ScopeBeforeFirstTest, OpRead)
			sc.Specs = []MockSpec{
				{
					Name:        "m-start-unreadable",
					Op:          OpRead,
					Placement:   PlacementStartup,
					Lifetime:    models.LifetimeSession,
					ResponseTag: "start-unreadable",
					RawBody:     tc.recRaw,
				},
			}
			sc.Live = LiveSpec{
				Op:      OpRead,
				RawBody: []byte(`{"raw_id":"` + kitUUID("start-28", 1) + `","email":"charlie@start.test"}`),
			}
			out := a.runScenario(sub, sc)
			if out.Served && out.ServedMockName == "m-start-unreadable" {
				sub.Fatalf("form=%s Row 28 unreadable WHO (%s) treated as agreed and served wrong customer: got out=%+v", form, tc.name, out)
			}
			return out
		})
	}

	// Row 29: StartServeExactlyOneLeftElseWayBeforeOncePerShape
	forEachForm(r, forms, "Row29_StartServeExactlyOneLeftElseWayBeforeOncePerShape/ambiguous_two_left_falls_back_once_per_shape", func(sub testRunner, form string) Outcome {
		const conc = 300
		waveID := "whokit-start29-amb-" + form
		specs := []MockSpec{
			{
				Name:        "m-start-amb-1",
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "amb-1",
				Body: map[string]any{
					"raw_id": kitUUID("start-29-amb", 1),
					"email":  "alice@start.test",
				},
			},
			{
				Name:        "m-start-amb-2",
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "amb-2",
				Body: map[string]any{
					"raw_id": kitUUID("start-29-amb", 1),
					"email":  "alice@start.test",
				},
			},
		}
		built := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		var (
			fallbackCnt atomic.Int64
			maxBuilds   atomic.Int64
		)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(conc)
		for i := 0; i < conc; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				sc := defaultScenario(fmt.Sprintf("row29_amb_%s_%03d", form, idx), form, ScopeBeforeFirstTest, OpRead)
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = conc
				sc.Mocks = built
				sc.Live = LiveSpec{
					Form: form,
					Op:   OpRead,
					Body: map[string]any{
						"raw_id": kitUUID("start-29-amb", 1),
						"email":  "alice@start.test",
					},
				}
				out := a.Execute(t, sc)
				if out.FallbackCalled {
					fallbackCnt.Add(1)
				}
				if out.Builds > 0 {
					for {
						cur := maxBuilds.Load()
						if out.Builds <= cur || maxBuilds.CompareAndSwap(cur, out.Builds) {
							break
						}
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		if fallbackCnt.Load() != conc {
			sub.Fatalf("form=%s Row 29 ambiguous 2-candidate key match must fall back (way before) for all %d callers, got fallback=%d", form, conc, fallbackCnt.Load())
		}
		builds := maxBuilds.Load()
		if a.ScaleWaveStats != nil {
			builds, _, _ = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, _ = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s Row 29 fallback ran %d builds across %d concurrent callers (want <= 1 per shape, not once per caller)", form, builds, conc)
		}
		return Outcome{FallbackCalled: true, Builds: builds}
	})

	// Row 29b (nothing fits at app start): 300 concurrent app-start calls
	// against 5,000 startup recordings where NO recording fits (never-recorded
	// raw_id + email, sharing only the wide shape endpoint). Must refuse/fall
	// back all 300 calls with 0 served, <=1 index build, 0 per-caller list
	// copies, and bounded loads (no O(300 * 5000) rebuild or full scan).
	forEachForm(r, forms, "Row29_StartServeExactlyOneLeftElseWayBeforeOncePerShape/nothing_fits_300_calls_one_build_zero_served", func(sub testRunner, form string) Outcome {
		const conc = 300
		waveID := "whokit-start29b-nomatch-" + form
		specs := make([]MockSpec, startPoolSize)
		for i := 0; i < startPoolSize; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-start-nm-%05d", i+1),
				Op:          OpRead,
				Placement:   PlacementStartup,
				Lifetime:    models.LifetimeSession,
				ResponseTag: fmt.Sprintf("nm-ok-%05d", i+1),
				Body: map[string]any{
					"raw_id":   kitUUID("start-29-rec", i+1),
					"email":    fmt.Sprintf("recorded-%05d@start.test", i+1),
					"endpoint": "bootstrap_nomatch",
				},
			}
		}
		built := a.buildMocks(sub, form, specs)
		t := sub.TestingT()

		var (
			servedCnt   atomic.Int64
			noMatchCnt  atomic.Int64
			maxBuilds   atomic.Int64
			totalLoads  atomic.Int64
			totalCopies atomic.Int64
		)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(conc)
		for i := 0; i < conc; i++ {
			idx := i
			go func() {
				defer wg.Done()
				<-start
				sc := defaultScenario(fmt.Sprintf("row29_nomatch_%s_%03d", form, idx), form, ScopeBeforeFirstTest, OpRead)
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = conc
				sc.ScaleRecordings = startPoolSize
				sc.Mocks = built
				sc.Live = LiveSpec{
					Form: form,
					Op:   OpRead,
					Body: map[string]any{
						"raw_id":   kitUUID("start-29-live", idx+1),
						"email":    fmt.Sprintf("stranger-%03d@unseen.test", idx+1),
						"endpoint": "bootstrap_nomatch",
					},
				}
				out := a.Execute(t, sc)
				if out.Builds > 0 {
					for {
						cur := maxBuilds.Load()
						if out.Builds <= cur || maxBuilds.CompareAndSwap(cur, out.Builds) {
							break
						}
					}
				}
				totalLoads.Add(out.WarmDiskLoads)
				totalCopies.Add(out.PerCallerListCopies)
				if out.Served {
					servedCnt.Add(1)
				} else if out.Refused || out.FallbackCalled {
					noMatchCnt.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if servedCnt.Load() != 0 || noMatchCnt.Load() != conc {
			sub.Fatalf("form=%s Row 29b nothing-fits 300 calls: served=%d noMatch=%d/%d (want 0 served, %d refused/fallback)",
				form, servedCnt.Load(), noMatchCnt.Load(), conc, conc)
		}
		builds := maxBuilds.Load()
		loads := totalLoads.Load()
		copies := totalCopies.Load()
		if a.ScaleWaveStats != nil {
			builds, loads, copies = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, loads = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s Row 29b nothing-fits ran %d index builds across %d calls (want <= 1)", form, builds, conc)
		}
		if loads > conc {
			sub.Fatalf("form=%s Row 29b nothing-fits ran %d loads across %d calls (want <= %d)", form, loads, conc, conc)
		}
		if copies > 0 {
			sub.Fatalf("form=%s Row 29b nothing-fits made %d list copies (want 0)", form, copies)
		}
		return Outcome{FallbackCalled: true, Refused: true, Builds: builds, WarmDiskLoads: loads}
	})
}
