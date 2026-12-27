package proxy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestExactPoolWindow_WayB_F3_F4_AndOpenTestHidden proves INBOX 12:14 #2 + #3:
//   - F3: bumping publishGen while caller #1 holds the equal-giant reservation
//     never lets 199 waiting callers decode the cohort side by side
//     (maxConcurrentDecoders == 1, totalDecoders == 1 after the stale leader
//     aborts and exactly one fresh-gen leader admits the cohort).
//   - F4: a key is NEVER present in both completeKeys and giantKeys across
//     admission, eviction, and concurrent re-admission.
//   - 12:14 #3: when the first calls for a 4,200+ equal cohort arrive INSIDE
//     an open test where pool entries are hidden by visibleInOpenTest, the key
//     is NEVER marked in giantKeys, so the first gap call after the test closes
//     admits the equal-giant group into resident memory cleanly.
func TestExactPoolWindow_WayB_F3_F4_AndOpenTestHidden(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.GRPC_EXPORT, func(m *models.Mock) []string {
		if m == nil || m.Spec.GRPCReq == nil {
			return nil
		}
		p := m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		return []string{"@call:" + p + ":" + m.Spec.GRPCReq.Body.DecodedData, "@m:" + p}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GRPC_EXPORT))

	const nEqual = 4200
	const eqKey = `@call:/svc.Job/Status:1: "same"`
	const eqCompKey = string(models.GRPC_EXPORT) + "\x00" + eqKey

	base := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gapStart := base.Add(3 * time.Minute)

	buildFixture := func(t *testing.T) (*DiskMocks, *ExactPoolWindow, *MockManager, []string) {
		t.Helper()
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)

		poolNames := make([]string, 0, nEqual)
		for i := 0; i < nEqual; i++ {
			nm := fmt.Sprintf("f3f4-eq-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBGrpcMock(nm, "/svc.Job/Status", `1: "same"`, gapStart.Add(time.Duration(i)*time.Millisecond))); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, t1Start, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, gapStart.Add(time.Hour))
		return disk, pw, mm, poolNames
	}

	assertDisjoint := func(t *testing.T, pw *ExactPoolWindow, stage string) {
		t.Helper()
		pw.mu.Lock()
		defer pw.mu.Unlock()
		for ck := range pw.completeKeys {
			if _, alsoGiant := pw.giantKeys[ck]; alsoGiant {
				t.Fatalf("%s: F4 violation: key %q present in BOTH completeKeys and giantKeys", stage, ck)
			}
		}
	}

	t.Run("F3_publishGen_moves_mid_decode_single_decoder_only", func(t *testing.T) {
		_, pw, mm, poolNames := buildFixture(t)
		mm.ServeExactPool("gap-f3", poolNames)

		var hookFired atomic.Bool
		leaderEntered := make(chan struct{})
		releaseLeader := make(chan struct{})

		pw.mu.Lock()
		pw.beforeEqualGiantDecodeHook = func() {
			if hookFired.CompareAndSwap(false, true) {
				close(leaderEntered)
				<-releaseLeader
			}
		}
		pw.mu.Unlock()

		const callers = 200
		var wg sync.WaitGroup
		var errs atomic.Int64
		start := make(chan struct{})

		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
					errs.Add(1)
				}
			}()
		}
		close(start)

		// Wait until caller #1 has reserved equalGiantKey and entered the hook,
		// give the 199 waiters time to queue on inflightKeys/equalGiantResDone,
		// then bump publishGen mid-decode and release caller #1.
		<-leaderEntered
		time.Sleep(15 * time.Millisecond)
		pw.publishGen.Add(1)
		close(releaseLeader)

		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("F3 concurrent burst had %d errors", errs.Load())
		}
		// One follow-up call guarantees admission settled after the mid-flight
		// publishGen bump (in case all 200 completed right as publishGen moved).
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
			t.Fatalf("post-bump EnsureCohortIn: %v", err)
		}

		maxConc := pw.equalGiantMaxConcurrentDecoders.Load()
		totalDec := pw.equalGiantDecodeCount.Load()
		if maxConc != 1 {
			t.Fatalf("F3 violation: maxConcurrentDecoders=%d, want 1", maxConc)
		}
		if totalDec != 1 {
			t.Fatalf("F3 violation: totalDecoders=%d, want 1", totalDec)
		}
		if got := pw.ResidentEqualGiantKey(); got != eqCompKey {
			t.Fatalf("F3: expected equalGiantKey=%q resident after recovery, got %q", eqCompKey, got)
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		pw.mu.Unlock()
		if resCount != nEqual {
			t.Fatalf("F3: resident=%d, want %d", resCount, nEqual)
		}
		assertDisjoint(t, pw, "after_F3")
		t.Logf("WAYB_F3_OK callers=%d maxConcurrentDecoders=%d totalDecoders=%d resident=%d", callers, maxConc, totalDec, resCount)
	})

	t.Run("F4_and_1214_3_open_test_hidden_never_marks_giant", func(t *testing.T) {
		_, pw, mm, poolNames := buildFixture(t)

		// 1. Open test with empty pool (100% hidden): 50 concurrent callers hit
		// EnsureCohortIn inside test-1 -> must NEVER mark giantKeys.
		mm.ServeExactTest("test-1", nil)
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey)
			}()
		}
		wg.Wait()
		pw.mu.Lock()
		_, markedGiantEmpty := pw.giantKeys[eqCompKey]
		pw.mu.Unlock()
		if markedGiantEmpty {
			t.Fatalf("12:14 #3 violation: open test (empty pool) marked %q in giantKeys", eqCompKey)
		}

		// 2. Open test with partial worker visibility (only 1 of 4,200 visible,
		// 4,199 hidden by visibleInOpenTest): must enter the THIRD STATE
		// ("on disk, ask by stream") scoped ONLY to this open test view
		// (HasDeferredGiantCohort==true, giantKeys==false, completeKeys==false),
		// and streaming MUST find the 1 visible recording while exposing 0 hidden.
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames[:1], nil)
		mm.ServeExactTest("test-1", nil)
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
			t.Fatalf("open test partial EnsureCohortIn: %v", err)
		}
		pw.mu.Lock()
		_, markedGiantPartial := pw.giantKeys[eqCompKey]
		_, markedCompletePartial := pw.completeKeys[eqCompKey]
		pw.mu.Unlock()
		if markedGiantPartial || markedCompletePartial {
			t.Fatalf("INBOX 15:22 violation: open test (partial pool) persisted giant=%v complete=%v", markedGiantPartial, markedCompletePartial)
		}
		if !integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, eqKey) {
			t.Fatalf("INBOX 15:22 violation: open test (partial pool) must answer HasDeferredGiantCohort=true")
		}
		var partialFound []string
		if err := integrations.StreamWindowOffHeapCohort(mm, models.GRPC_EXPORT, []string{eqKey}, 256, func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				if mk != nil {
					partialFound = append(partialFound, mk.Name)
				}
			}
			return true
		}); err != nil {
			t.Fatalf("open test partial stream: %v", err)
		}
		if len(partialFound) != 1 || partialFound[0] != poolNames[0] {
			t.Fatalf("open test partial stream found %v, want [%s] (visible recording FOUND, 0 hidden)", partialFound, poolNames[0])
		}

		// 3. Test closes -> Gap 1 opens: third state expires automatically
		// (HasDeferredGiantCohort resets to false), and first gap call MUST admit
		// all 4,200 into Way B resident memory with decoders == 1 and
		// completeKeys/giantKeys disjoint.
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool("gap-1", poolNames)
		if integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, eqKey) {
			t.Fatalf("INBOX 15:22 violation: third state leaked into gap after open test ended")
		}
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
			t.Fatalf("gap-1 EnsureCohortIn: %v", err)
		}
		if got := pw.ResidentEqualGiantKey(); got != eqCompKey {
			t.Fatalf("after open-test -> gap-1: ResidentEqualGiantKey=%q, want %q", got, eqCompKey)
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		_, inComplete := pw.completeKeys[eqCompKey]
		_, inGiant := pw.giantKeys[eqCompKey]
		pw.mu.Unlock()
		if resCount != nEqual || !inComplete || inGiant {
			t.Fatalf("F4/12:14 #3 post-gap state invalid: resident=%d inComplete=%v inGiant=%v", resCount, inComplete, inGiant)
		}
		assertDisjoint(t, pw, "after_open_test_to_gap")
		t.Logf("WAYB_F4_OPEN_TEST_OK resident=%d decoders=%d inComplete=%v inGiant=%v",
			resCount, pw.equalGiantDecodeCount.Load(), inComplete, inGiant)
	})
}

// TestExactPoolWindow_WayB_ThirdState_OpenTestPartlyHidden_AllQ1Kinds proves
// INBOX 15:22 #1/#2/#3 and wayb-f3f4-mem-56102677.md Blocker A + B across all
// four Question-1 parsers (Redis, Memcached, Couchbase, Aerospike):
//   - 5,000 recordings outside tests: 1,100 from before test 1 (visible in
//     test 1), 3,900 from after test 1 (hidden in test 1).
//   - First ask INSIDE test 1 (200 concurrent callers):
//       * enters the third state ("on disk, ask by stream") scoped strictly to
//         test 1's *exactView (never written into giantKeys or completeKeys,
//         never loaded in part: resident == 0),
//       * scans disk metadata exactly ONCE across 200 callers (scans == 1),
//       * HasDeferredGiantCohort answers true inside test 1,
//       * StreamWindowOffHeapCohort FINDS the visible start-up recordings and
//         NEVER exposes any of the 3,900 hidden post-test recordings,
//       * when test 1 closes and the gap opens, the third state expires
//         automatically and the gap looks afresh to admit all 5,000 via Way B.
//   - First ask BEFORE test 1 (app-start) and IN THE GAP: visible recording is
//     FOUND in both cases.
func TestExactPoolWindow_WayB_ThirdState_OpenTestPartlyHidden_AllQ1Kinds(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })

	const (
		totalOutside = 5000
		startVisible = 1100
		key          = "@q1:GET:feature:flags"
	)

	kinds := []struct {
		name string
		kind models.Kind
	}{
		{"Redis", models.Redis},
		{"Memcached", models.Kind("Memcached")},
		{"Couchbase", models.Kind("Couchbase")},
		{"Aerospike", models.Kind("Aerospike")},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			k := tc.kind
			t.Cleanup(models.RegisterRequestKeys(k, func(m *models.Mock) []string {
				if m == nil {
					return nil
				}
				if rk := m.Spec.Metadata["q1_key"]; rk != "" {
					return []string{rk}
				}
				return nil
			}))
			t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(k))

			base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			t1Start := base.Add(2 * time.Minute)
			t1End := base.Add(3 * time.Minute)
			gapStart := base.Add(4 * time.Minute)
			compKey := string(k) + "\x00" + key

			buildEnv := func(t *testing.T) (*ExactPoolWindow, *MockManager, []string, map[string]bool) {
				t.Helper()
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)

				poolNames := make([]string, 0, totalOutside)
				startSet := make(map[string]bool, startVisible)
				for i := 0; i < totalOutside; i++ {
					nm := fmt.Sprintf("q1-%s-%05d", tc.name, i)
					ts := gapStart.Add(time.Duration(i) * time.Millisecond)
					if i < startVisible {
						ts = base.Add(time.Duration(i+1) * time.Millisecond)
						startSet[nm] = true
					}
					m := &models.Mock{
						Version: models.GetVersion(),
						Name:    nm,
						Kind:    k,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								"q1_key": key,
							},
							GenericRequests: []models.Payload{
								{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "GET feature:flags"}}},
							},
							GenericResponses: []models.Payload{
								{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "enabled=true"}}},
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
					}
					poolNames = append(poolNames, nm)
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()
				pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, t1Start, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: t1Start, End: t1End},
				})
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, gapStart.Add(time.Hour))
				return pw, mm, poolNames, startSet
			}

			// Scenario 1: First ask INSIDE test 1 (1,100 start-up visible, 3,900 hidden).
			pw1, mm1, poolNames1, startSet1 := buildEnv(t)
			mm1.ServeExactBackground(models.RecordedWithS12Routing, poolNames1[:startVisible], nil)
			mm1.ServeExactTest("test-1", nil)

			k0 := pw1.keyLookupCount.Load()
			var wg sync.WaitGroup
			startCh := make(chan struct{})
			var errs atomic.Int64
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					if err := integrations.EnsureWindowCohort(mm1, k, key); err != nil {
						errs.Add(1)
					}
				}()
			}
			close(startCh)
			wg.Wait()
			if errs.Load() != 0 {
				t.Fatalf("%s test-1 burst had %d errors", tc.name, errs.Load())
			}
			scansInTest := pw1.keyLookupCount.Load() - k0
			if scansInTest != 1 {
				t.Fatalf("%s test-1 200 callers scans=%d, want 1 (third state remembered for open test)", tc.name, scansInTest)
			}
			pw1.mu.Lock()
			resInTest := len(pw1.resident)
			_, inGiantInTest := pw1.giantKeys[compKey]
			_, inCompleteInTest := pw1.completeKeys[compKey]
			pw1.mu.Unlock()
			if resInTest != 0 || inGiantInTest || inCompleteInTest {
				t.Fatalf("%s test-1 third state invalid: resident=%d inGiant=%v inComplete=%v", tc.name, resInTest, inGiantInTest, inCompleteInTest)
			}
			if !integrations.HasDeferredGiantCohort(mm1, k, key) {
				t.Fatalf("%s test-1 HasDeferredGiantCohort=false, want true (third state)", tc.name)
			}
			if !integrations.HasGiantCohort(mm1, k, key) {
				t.Fatalf("%s test-1 HasGiantCohort=false, want true (third state)", tc.name)
			}
			// Stream MUST find visible start-up recordings and expose ZERO hidden ones.
			visibleFound := 0
			hiddenExposed := 0
			firstFound := ""
			if err := integrations.StreamWindowOffHeapCohort(mm1, k, []string{key}, 256, func(chunk []*models.Mock) bool {
				for _, mk := range chunk {
					if mk == nil {
						continue
					}
					if startSet1[mk.Name] {
						visibleFound++
						if firstFound == "" {
							firstFound = mk.Name
						}
					} else {
						hiddenExposed++
					}
				}
				return true
			}); err != nil {
				t.Fatalf("%s test-1 stream: %v", tc.name, err)
			}
			if visibleFound != startVisible || hiddenExposed != 0 || firstFound == "" {
				t.Fatalf("%s test-1 stream: visibleFound=%d (want %d) hiddenExposed=%d (want 0)", tc.name, visibleFound, startVisible, hiddenExposed)
			}

			// Test 1 closes -> Gap opens: third state MUST expire automatically
			// and gap MUST look afresh to admit all 5,000 via Way B.
			mm1.ServeExactBackground(models.RecordedWithS12Routing, poolNames1, nil)
			mm1.ServeExactPool("gap-1", poolNames1)
			if integrations.HasDeferredGiantCohort(mm1, k, key) {
				t.Fatalf("%s gap after test-1: HasDeferredGiantCohort=true, want false (third state must expire)", tc.name)
			}
			if err := integrations.EnsureWindowCohort(mm1, k, key); err != nil {
				t.Fatalf("%s gap EnsureWindowCohort: %v", tc.name, err)
			}
			pw1.mu.Lock()
			resAfterGap := len(pw1.resident)
			_, inGiantAfterGap := pw1.giantKeys[compKey]
			_, inCompleteAfterGap := pw1.completeKeys[compKey]
			pw1.mu.Unlock()
			if resAfterGap != totalOutside || inGiantAfterGap || !inCompleteAfterGap {
				t.Fatalf("%s gap Way B invalid: resident=%d inGiant=%v inComplete=%v", tc.name, resAfterGap, inGiantAfterGap, inCompleteAfterGap)
			}
			if integrations.HasDeferredGiantCohort(mm1, k, key) || !integrations.HasGiantCohort(mm1, k, key) {
				t.Fatalf("%s gap signals invalid: Q1=%v Q2=%v (want false, true)", tc.name,
					integrations.HasDeferredGiantCohort(mm1, k, key), integrations.HasGiantCohort(mm1, k, key))
			}

			// Scenario 2: First ask BEFORE test 1 (app-start): visible start-up recording FOUND.
			pw2, mm2, poolNames2, startSet2 := buildEnv(t)
			mm2.ServeExactBackground(models.RecordedWithS12Routing, poolNames2, nil)
			mm2.ServeExactPool("app-start", poolNames2[:startVisible])
			if err := integrations.EnsureWindowCohort(mm2, k, key); err != nil {
				t.Fatalf("%s app-start EnsureWindowCohort: %v", tc.name, err)
			}
			resAppStart, _, _ := mm2.OutsideTestPool(k)
			foundAppStart := false
			for _, mk := range resAppStart {
				if mk != nil && startSet2[mk.Name] {
					foundAppStart = true
					break
				}
			}
			if !foundAppStart {
				t.Fatalf("%s app-start first ask missed visible start-up recording (resident=%d)", tc.name, len(resAppStart))
			}
			_ = pw2

			// Scenario 3: First ask IN THE GAP: visible recording FOUND via Way B resident pool.
			pw3, mm3, poolNames3, _ := buildEnv(t)
			mm3.ServeExactBackground(models.RecordedWithS12Routing, poolNames3, nil)
			mm3.ServeExactTest("test-1", nil)
			mm3.ServeExactPool("gap-1", poolNames3)
			if err := integrations.EnsureWindowCohort(mm3, k, key); err != nil {
				t.Fatalf("%s gap-first EnsureWindowCohort: %v", tc.name, err)
			}
			resGapFirst, _, _ := mm3.OutsideTestPool(k)
			if len(resGapFirst) != totalOutside {
				t.Fatalf("%s gap-first OutsideTestPool len=%d, want %d", tc.name, len(resGapFirst), totalOutside)
			}
			_ = pw3

			t.Logf("WAYB_THIRD_STATE_%s scansInTest=%d visibleFound=%d/%d hidden=%d gapResident=%d appStartFound=%v",
				tc.name, scansInTest, visibleFound, startVisible, hiddenExposed, resAfterGap, foundAppStart)
		})
	}
}

// TestExactPoolWindow_WayB_HasGiantCohort_ThroughScopedMockDb proves cc2 strict
// Finding 2: integrations.HasGiantCohort unwraps BaseMockDb (scopedMockDb ->
// heldScope -> MockManager) so resident Way B equal-giants answer Q2=true and
// Q1=false even through a scopedMockDb wrapper.
func TestExactPoolWindow_WayB_HasGiantCohort_ThroughScopedMockDb(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["scoped_q2_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))

	const nRecs = 4200
	const eqKey = "@call:/v1/scoped-q2"
	base := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	poolNames := make([]string, 0, nRecs)
	for i := 0; i < nRecs; i++ {
		nm := fmt.Sprintf("sq2-%05d", i)
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    nm,
			Kind:    models.HTTP2,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"scoped_q2_key": eqKey},
				HTTP2Req:         &models.HTTP2Req{Method: "GET", Path: "/v1/scoped-q2", Authority: "svc.internal"},
				HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		poolNames = append(poolNames, nm)
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()
	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, base.Add(time.Hour), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactPool("gap-0", poolNames)

	scoped := &scopedMockDb{MockMemDb: mm}
	if err := integrations.EnsureWindowCohort(scoped, models.HTTP2, eqKey); err != nil {
		t.Fatalf("EnsureWindowCohort through scopedMockDb: %v", err)
	}
	if integrations.HasDeferredGiantCohort(scoped, models.HTTP2, eqKey) {
		t.Fatalf("scopedMockDb Q1 HasDeferredGiantCohort=true for resident Way B equal-giant, want false")
	}
	if !integrations.HasGiantCohort(scoped, models.HTTP2, eqKey) {
		t.Fatalf("scopedMockDb Q2 HasGiantCohort=false for resident Way B equal-giant, want true (strict F2)")
	}
	t.Logf("WAYB_SCOPED_Q2_OK Q1=false Q2=true")
}
