package proxy

import (
	"fmt"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeStreamFallbackWriteMock(name, key, login, dbName, payload, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "Generic",
				"sf_key":   key,
				"sf_login": login,
				"sf_db":    dbName,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: models.String, Data: payload},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: respBody},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: false},
	}
}

func streamFallbackRespBody(m *models.Mock) []byte {
	if m == nil || len(m.Spec.GenericResponses) == 0 || len(m.Spec.GenericResponses[0].Message) == 0 {
		return nil
	}
	return []byte(m.Spec.GenericResponses[0].Message[0].Data)
}

// releasedFallbackBetter implements a realistic parser released v3.13.23
// chooser: unused recordings always beat used ones; among unused recordings
// earlier PlaceOf (tie-break Name) wins; once all are used, latest PlaceOf
// (tie-break Name) repeats as the released fallback.
func releasedFallbackBetter(isUsed func(*models.Mock) bool) func(cand, best *models.Mock) bool {
	return func(cand, best *models.Mock) bool {
		cu := isUsed(cand)
		bu := isUsed(best)
		if cu != bu {
			return !cu
		}
		ct := models.PlaceOf(cand)
		bt := models.PlaceOf(best)
		if !cu {
			// Oldest unused first.
			if !ct.Equal(bt) {
				return ct.Before(bt)
			}
			return cand.Name < best.Name
		}
		// Repeat latest used once all are exhausted.
		if !ct.Equal(bt) {
			return ct.After(bt)
		}
		return cand.Name > best.Name
	}
}

// runMemoryChangedWriteDecision mirrors the parser's in-memory path: evaluates
// DecideOutsideChangedCall / DecideInOpenTestOutsideChangedCall over the whole
// non-refused in-memory slice, then runs the exact same released chooser on
// OutsidePauseAsToday / OutsidePauseFallbackReleased (using a fits-only choice
// on FallbackReleased whenever any recording in the shape fits, matching the
// wired generic/MySQL/HTTP parsers) and marks only unused claims.
func runMemoryChangedWriteDecision(
	mm *MockManager,
	inOpenTest bool,
	all []*models.Mock,
	req integrations.OutsideChangedCallRequest[*models.Mock],
	fb integrations.OutsideReleasedFallback[*models.Mock],
) integrations.OutsidePauseDecision[*models.Mock] {
	filtered := make([]*models.Mock, 0, len(all))
	for _, m := range all {
		if m == nil || integrations.RefusesAnswer(mm, m) {
			continue
		}
		filtered = append(filtered, m)
	}
	var dec integrations.OutsidePauseDecision[*models.Mock]
	if inOpenTest {
		dec = integrations.DecideInOpenTestOutsideChangedCall(mm, req, filtered)
	} else {
		dec = integrations.DecideOutsideChangedCall(mm, req, filtered)
	}
	pickedOtherPauseFit := false
	switch dec.Action {
	case integrations.OutsidePauseRefuse:
		return dec
	case integrations.OutsidePauseAsToday:
		var best *models.Mock
		hasBest := false
		for _, m := range filtered {
			if fb.Eligible != nil && !fb.Eligible(m) {
				continue
			}
			if !hasBest || fb.Better(m, best) {
				best = m
				hasBest = true
			}
		}
		if hasBest {
			dec.Candidate = best
			dec.Mock = best
		}
	case integrations.OutsidePauseFallbackReleased:
		curPause, sched, hasSched := integrations.CurrentPauseIndex(mm)
		var (
			best           *models.Mock
			hasBest        bool
			bestFit        *models.Mock
			hasBestFit     bool
			bestPresFit    *models.Mock
			hasBestPresFit bool
			anyFittingSeen bool
		)
		for _, m := range filtered {
			if fb.Eligible != nil && !fb.Eligible(m) {
				continue
			}
			if !hasBest || fb.Better(m, best) {
				best = m
				hasBest = true
			}
			if req.Fits != nil && req.Fits(m) {
				anyFittingSeen = true
				if !hasBestFit || fb.Better(m, bestFit) {
					bestFit = m
					hasBestFit = true
				}
				if hasSched && sched != nil && curPause >= 0 {
					if recPause, okP := integrations.RecordingPauseIndex(sched, m); okP && recPause == curPause {
						if !hasBestPresFit || fb.Better(m, bestPresFit) {
							bestPresFit = m
							hasBestPresFit = true
						}
					}
				}
			}
		}
		if anyFittingSeen {
			if hasBestPresFit {
				dec.Candidate = bestPresFit
				dec.Mock = bestPresFit
			} else if hasBestFit {
				dec.Candidate = bestFit
				dec.Mock = bestFit
				if len(filtered) >= 2 && hasSched {
					pickedOtherPauseFit = true
				}
			}
		} else if hasBest {
			dec.Candidate = best
			dec.Mock = best
		}
	}
	if dec.Mock != nil && fb.AdmitAndMark != nil {
		alreadyUsed := req.IsUsed != nil && req.IsUsed(dec.Candidate)
		skipMark := (dec.Action == integrations.OutsidePauseAsToday || dec.Action == integrations.OutsidePauseFallbackReleased) &&
			(alreadyUsed || pickedOtherPauseFit)
		if !skipMark {
			fb.AdmitAndMark(dec)
		}
	}
	return dec
}

// TestStreamWindowOutsideChangedCall_6000Differing_GapAndOpenTest_MemoryEqualsDisk
// proves INBOX 11:34 #1 + 11:50 #2(ii):
//   - 6,000 differing writes under one key (NOT equal -> deferred off-heap).
//   - Changed write fitting none of them (plain-number offset jump) in BOTH the
//     gap and inside an open test, for BOTH plain-OK (AsToday) and counter-data
//     (pause rules) answers.
//   - Memory == Disk for decision action, served mock name, AND used marks.
//   - Streamed counter proves disk walk ran; resident pool stays O(1) (never
//     admitting all 6,000 mocks).
func TestStreamWindowOutsideChangedCall_6000Differing_GapAndOpenTest_MemoryEqualsDisk(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	const totalRecs = 6000
	base := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gap1Start := base.Add(3 * time.Minute)
	t2Start := base.Add(10 * time.Minute)
	t2End := base.Add(11 * time.Minute)

	for _, tc := range []struct {
		name     string
		withData bool
	}{
		{name: "plain_ok_receipt_AsToday", withData: false},
		{name: "counter_data_pause_rules", withData: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allMocks := make([]*models.Mock, 0, totalRecs)
			poolNames := make([]string, 0, totalRecs)
			for i := 0; i < totalRecs; i++ {
				nm := fmt.Sprintf("w-%05d", i)
				ts := gap1Start.Add(time.Duration(i) * time.Millisecond)
				if i < 5 {
					// 5 recordings in pause 0 (app start) to exercise pause-0 vs gap-1.
					ts = base.Add(time.Duration(i+1) * time.Second)
				}
				resp := "OK"
				if tc.withData {
					resp = fmt.Sprintf(`{"counter":%d}`, 1000+i)
				}
				mk := makeStreamFallbackWriteMock(
					nm, "k:put-6000", "login-a", "db-1",
					fmt.Sprintf(`{"worker":"alpha","offset":%d}`, 200000+i),
					resp, ts,
				)
				allMocks = append(allMocks, mk)
				poolNames = append(poolNames, nm)
			}

			// Setup full in-memory MockManager.
			memCopies := make([]*models.Mock, len(allMocks))
			for i, m := range allMocks {
				cp := *m
				memCopies[i] = &cp
			}
			mmMem := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmMem.Close)
			mmMem.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: t1Start, End: t1End},
				{TestCase: "test-2", Start: t2Start, End: t2End},
			})
			mmMem.SetMocksWithWindow(nil, memCopies, models.BaseTime, t2End.Add(time.Hour))
			mmMem.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
			// Open and close test-1 so Gap 1 is a genuine mid-set gap
			// (CurrentPauseIndex == 1, BeforeFirstTest() == false).
			mmMem.ServeExactTest("test-1", nil)
			mmMem.ServeExactPool("gap-1", poolNames)

			// Setup off-heap ExactPoolWindow MockManager.
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			for _, m := range allMocks {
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
			mmDisk := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmDisk.Close)
			mmDisk.SetExactPoolWindow(pw)
			mmDisk.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
			mmDisk.SetRecordedOfKind(disk.RangeKind)
			mmDisk.SetRecordingSource(disk.RangeKeys)
			mmDisk.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: t1Start, End: t1End},
				{TestCase: "test-2", Start: t2Start, End: t2End},
			})
			mmDisk.SetMocksWithWindow(nil, nil, models.BaseTime, t2End.Add(time.Hour))
			mmDisk.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
			mmDisk.ServeExactTest("test-1", nil)
			mmDisk.ServeExactPool("gap-1", poolNames)

			if curMem, _, okSched := integrations.CurrentPauseIndex(mmMem); !okSched || curMem != 1 || mmMem.BeforeFirstTest() {
				t.Fatalf("mem expected real Gap 1 (pause=1, BeforeFirstTest=false), got pause=%d ok=%v beforeFirst=%v",
					curMem, okSched, mmMem.BeforeFirstTest())
			}
			if curDisk, _, okSched := integrations.CurrentPauseIndex(mmDisk); !okSched || curDisk != 1 || mmDisk.BeforeFirstTest() {
				t.Fatalf("disk expected real Gap 1 (pause=1, BeforeFirstTest=false), got pause=%d ok=%v beforeFirst=%v",
					curDisk, okSched, mmDisk.BeforeFirstTest())
			}

			// Trigger EnsureWindowCohort so the 6,000 differing cohort is marked deferred giant.
			if err := integrations.EnsureWindowCohort(mmDisk, models.GENERIC, "k:put-6000"); err != nil {
				t.Fatal(err)
			}
			if !integrations.HasDeferredGiantCohort(mmDisk, models.GENERIC, "k:put-6000") {
				t.Fatalf("expected 6,000 differing writes to be deferred giant on disk")
			}

			memUsed := make(map[string]bool)
			diskUsed := make(map[string]bool)
			memState := integrations.NewOutsidePauseState()
			diskState := integrations.NewOutsidePauseState()
			memClaim := integrations.NewOutsidePauseClaimSet(&struct{}{})
			diskClaim := integrations.NewOutsidePauseClaimSet(&struct{}{})

			makeReqAndFB := func(mm *MockManager, used map[string]bool, st *integrations.OutsidePauseState, cl *integrations.OutsidePauseClaimSet, diffs []integrations.OutsideWriteDiff) (integrations.OutsideChangedCallRequest[*models.Mock], integrations.OutsideReleasedFallback[*models.Mock]) {
				isUsed := func(m *models.Mock) bool {
					return used[m.Name] || mm.IsOutsidePoolUsed(m.Name) || cl.IsClaimed(mm, m.Name)
				}
				req := integrations.OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:    "put-6000|login-a|db-1",
					Diffs:       diffs,
					State:       st,
					MockOf:      func(m *models.Mock) *models.Mock { return m },
					IsUsed:      isUsed,
					Fits:        func(*models.Mock) bool { return false }, // nothing fits
					AnswerBytes: streamFallbackRespBody,
				}
				fb := integrations.OutsideReleasedFallback[*models.Mock]{
					Eligible: func(m *models.Mock) bool {
						return m.Spec.Metadata["sf_login"] == "login-a" && m.Spec.Metadata["sf_db"] == "db-1"
					},
					Better: releasedFallbackBetter(isUsed),
					AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
						if dec.Mock == nil {
							return false
						}
						if !isUsed(dec.Mock) {
							if !cl.TryClaim(mm, dec.Mock.Name) {
								return false
							}
							used[dec.Mock.Name] = true
							mm.MarkMockAsUsed(*dec.Mock)
						}
						return true
					},
				}
				return req, fb
			}

			runtime.GC()
			var msBefore, msAfter runtime.MemStats
			runtime.ReadMemStats(&msBefore)
			walksBefore := integrations.OutsideChangedCallStreamWalks()
			tStart := time.Now()

			// Phase A: 8 changed writes in real Gap 1 (plain-number offset jump -> VerdictDifferent).
			gapDiffs := []integrations.OutsideWriteDiff{
				{Verdict: dynamicval.VerdictDifferent},
			}
			gapTickedOff := 0
			gapServed := 0
			for call := 0; call < 8; call++ {
				reqM, fbM := makeReqAndFB(mmMem, memUsed, memState, memClaim, gapDiffs)
				decM := runMemoryChangedWriteDecision(mmMem, false, memCopies, reqM, fbM)

				endCall := integrations.BeginWindowCall(mmDisk)
				resPool, _, _ := mmDisk.OutsideTestPool(models.GENERIC)
				reqD, fbD := makeReqAndFB(mmDisk, diskUsed, diskState, diskClaim, gapDiffs)
				decD, err := integrations.StreamWindowOutsideChangedCall(
					mmDisk, models.GENERIC, []string{"k:put-6000"}, 256, false, resPool, reqD, fbD,
					func(m *models.Mock) (*models.Mock, bool) { return m, true },
				)
				endCall()
				if err != nil {
					t.Fatalf("gap call %d StreamWindowOutsideChangedCall: %v", call, err)
				}
				gotM, gotD := "", ""
				if decM.Mock != nil {
					gotM = decM.Mock.Name
				}
				if decD.Mock != nil {
					gotD = decD.Mock.Name
				}
				if decM.Action != decD.Action || decM.Reason != decD.Reason || gotM != gotD || decM.TickedOff != decD.TickedOff {
					t.Fatalf("gap call %d mismatch: mem=(%v,%v,%q,tick=%q) disk=(%v,%v,%q,tick=%q)",
						call, decM.Action, decM.Reason, gotM, decM.TickedOff, decD.Action, decD.Reason, gotD, decD.TickedOff)
				}
				if decD.TickedOff != "" {
					gapTickedOff++
				}
				if decD.Action == integrations.OutsidePauseServe && decD.Mock != nil {
					gapServed++
				}
			}
			if tc.withData {
				// 5 pause-0 recordings must be ticked off first, followed by 3 pause-1 serves.
				if gapTickedOff != 5 || gapServed != 3 {
					t.Fatalf("counter_data real Gap 1 expected 5 tick-offs + 3 pause-1 serves, got tickOff=%d served=%d",
						gapTickedOff, gapServed)
				}
			}

			// Phase B: Open Test 2 and send 3 changed writes (time-only diff, still nothing fits).
			mmMem.ServeExactTest("test-2", nil)
			mmDisk.ServeExactTest("test-2", nil)
			openDiffs := []integrations.OutsideWriteDiff{
				{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp},
			}
			for call := 0; call < 3; call++ {
				reqM, fbM := makeReqAndFB(mmMem, memUsed, memState, memClaim, openDiffs)
				decM := runMemoryChangedWriteDecision(mmMem, true, memCopies, reqM, fbM)

				endCall := integrations.BeginWindowCall(mmDisk)
				resPool, _, _ := mmDisk.OutsideTestPool(models.GENERIC)
				reqD, fbD := makeReqAndFB(mmDisk, diskUsed, diskState, diskClaim, openDiffs)
				decD, err := integrations.StreamWindowOutsideChangedCall(
					mmDisk, models.GENERIC, []string{"k:put-6000"}, 256, true, resPool, reqD, fbD,
					func(m *models.Mock) (*models.Mock, bool) { return m, true },
				)
				endCall()
				if err != nil {
					t.Fatalf("open-test call %d StreamWindowOutsideChangedCall: %v", call, err)
				}
				gotM, gotD := "", ""
				if decM.Mock != nil {
					gotM = decM.Mock.Name
				}
				if decD.Mock != nil {
					gotD = decD.Mock.Name
				}
				if decM.Action != decD.Action || gotM != gotD {
					t.Fatalf("open-test call %d mismatch: mem=(%v,%q) disk=(%v,%q)",
						call, decM.Action, gotM, decD.Action, gotD)
				}
			}

			elapsed := time.Since(tStart)
			runtime.GC()
			runtime.ReadMemStats(&msAfter)
			walks := integrations.OutsideChangedCallStreamWalks() - walksBefore
			if walks < 11 {
				t.Fatalf("expected >=11 streamed fallback walks, got %d", walks)
			}
			// Compare exact used-mark sets between memory and disk.
			if len(memUsed) != len(diskUsed) {
				t.Fatalf("used mark count mismatch: mem=%d disk=%d", len(memUsed), len(diskUsed))
			}
			for nm := range memUsed {
				if !diskUsed[nm] {
					t.Fatalf("mock %q marked used in memory but NOT on disk", nm)
				}
			}
			pw.mu.Lock()
			resAfter := len(pw.resident)
			pw.mu.Unlock()
			if resAfter > 20 {
				t.Fatalf("resident mocks exploded to %d (want O(1) <= 20, never whole 6000 group)", resAfter)
			}
			t.Logf("STREAM_FALLBACK_6000_%s walks=%d usedMarks=%d resident=%d wall=%v heapAlloc=%d",
				tc.name, walks, len(diskUsed), resAfter, elapsed, msAfter.HeapAlloc)
		})
	}
}

// TestStreamWindowOutsideChangedCall_RandomParity_TwoLogins_TwoDatabases_MemoryEqualsDisk
// proves INBOX 11:50 #2(ii): seeded random parity over 60 calls across
// app-start, open-test, and gap phases with 2 logins x 2 databases, mixing
// >4,096 differing recordings, single-recording shapes, plain-OK (AsToday),
// data-bearing (pause rules), and FallbackReleased shapes. Asserts 100%
// identical decision, served mock name, ticked-off name, AND full used-mark
// set between memory and disk, plus streamed-walk counter proof.
func TestStreamWindowOutsideChangedCall_RandomParity_TwoLogins_TwoDatabases_MemoryEqualsDisk(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gap1Start := base.Add(3 * time.Minute)
	t2Start := base.Add(10 * time.Minute)
	t2End := base.Add(11 * time.Minute)
	gap2Start := base.Add(12 * time.Minute)

	logins := []string{"login-alpha", "login-beta"}
	dbs := []string{"db-orders", "db-billing"}
	workers := []string{"w-a", "w-b"}

	var allMocks []*models.Mock
	var poolNames []string

	// 1. Giant key "k:giant-ok" (>4,096 differing writes, plain OK answers) split
	// across 2 logins x 2 databases x 2 workers and pause 0 + gap 1 + gap 2.
	const nGiantOK = 4200
	for i := 0; i < nGiantOK; i++ {
		lg := logins[i%2]
		dbn := dbs[(i/2)%2]
		wk := workers[(i/4)%2]
		ts := gap1Start.Add(time.Duration(i) * time.Millisecond)
		if i < 24 {
			ts = base.Add(time.Duration(i+1) * time.Second)
		} else if i >= nGiantOK-64 {
			ts = gap2Start.Add(time.Duration(i-(nGiantOK-64)) * time.Millisecond)
		}
		nm := fmt.Sprintf("gok-%05d", i)
		mk := makeStreamFallbackWriteMock(
			nm, "k:giant-ok", lg, dbn, fmt.Sprintf("off=%d", i), "OK", ts,
		)
		mk.Spec.Metadata["sf_worker"] = wk
		allMocks = append(allMocks, mk)
		poolNames = append(poolNames, nm)
	}

	// 2. Giant key "k:giant-data" (>4,096 differing writes, data-carrying counter
	// answers) split across 2 logins x 2 databases x 2 workers and pause 0 + gap 1 + gap 2.
	const nGiantData = 4200
	for i := 0; i < nGiantData; i++ {
		lg := logins[i%2]
		dbn := dbs[(i/2)%2]
		wk := workers[(i/4)%2]
		ts := gap1Start.Add(10*time.Second + time.Duration(i)*time.Millisecond)
		if i < 16 {
			ts = base.Add(20*time.Second + time.Duration(i)*time.Second)
		} else if i >= nGiantData-64 {
			ts = gap2Start.Add(10*time.Second + time.Duration(i-(nGiantData-64))*time.Millisecond)
		}
		nm := fmt.Sprintf("gdata-%05d", i)
		mk := makeStreamFallbackWriteMock(
			nm, "k:giant-data", lg, dbn, fmt.Sprintf("seq=%d", i),
			fmt.Sprintf(`{"gen":%d,"login":"%s","db":"%s","worker":"%s"}`, i+1, lg, dbn, wk), ts,
		)
		mk.Spec.Metadata["sf_worker"] = wk
		allMocks = append(allMocks, mk)
		poolNames = append(poolNames, nm)
	}

	// 3. Single-recording key per (login, db) to exercise OutsidePauseFallbackReleased.
	for _, lg := range logins {
		for _, dbn := range dbs {
			nm := fmt.Sprintf("single-%s-%s", lg, dbn)
			mk := makeStreamFallbackWriteMock(
				nm, "k:single:"+lg+":"+dbn, lg, dbn, "only=1", `{"only":true}`, gap1Start.Add(30*time.Second),
			)
			mk.Spec.Metadata["sf_worker"] = "w-a"
			allMocks = append(allMocks, mk)
			poolNames = append(poolNames, nm)
		}
	}

	memCopies := make([]*models.Mock, len(allMocks))
	for i, m := range allMocks {
		cp := *m
		memCopies[i] = &cp
	}
	mmMem := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmMem.Close)
	mmMem.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	})
	mmMem.SetMocksWithWindow(nil, memCopies, models.BaseTime, t2End.Add(time.Hour))
	mmMem.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	for _, m := range allMocks {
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
	mmDisk := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmDisk.Close)
	mmDisk.SetExactPoolWindow(pw)
	mmDisk.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
	mmDisk.SetRecordedOfKind(disk.RangeKind)
	mmDisk.SetRecordingSource(disk.RangeKeys)
	mmDisk.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	})
	mmDisk.SetMocksWithWindow(nil, nil, models.BaseTime, t2End.Add(time.Hour))
	mmDisk.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)

	// Start at app-start (pause 0), open Test 1, close into real Gap 1 (pause 1),
	// open Test 2, then close into real Gap 2 (pause 2).
	mmMem.ServeExactPool("app-start", poolNames)
	mmDisk.ServeExactPool("app-start", poolNames)
	if curP, _, okS := integrations.CurrentPauseIndex(mmDisk); !okS || curP != 0 || !mmDisk.BeforeFirstTest() {
		t.Fatalf("expected app-start pause 0, got pause=%d ok=%v beforeFirst=%v", curP, okS, mmDisk.BeforeFirstTest())
	}
	for _, k := range []string{"k:giant-ok", "k:giant-data"} {
		if err := integrations.EnsureWindowCohort(mmDisk, models.GENERIC, k); err != nil {
			t.Fatal(err)
		}
		if !integrations.HasDeferredGiantCohort(mmDisk, models.GENERIC, k) {
			t.Fatalf("expected %s deferred giant on disk", k)
		}
	}

	memUsed := make(map[string]bool)
	diskUsed := make(map[string]bool)
	memState := integrations.NewOutsidePauseState()
	diskState := integrations.NewOutsidePauseState()
	memClaim := integrations.NewOutsidePauseClaimSet(&struct{}{})
	diskClaim := integrations.NewOutsidePauseClaimSet(&struct{}{})

	rng := rand.New(rand.NewSource(202612271150))
	diffKinds := [][]integrations.OutsideWriteDiff{
		{{Verdict: dynamicval.VerdictDifferent}},
		{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
	}

	walksBefore := integrations.OutsideChangedCallStreamWalks()
	const totalSteps = 60
	servedCount := 0
	refusedCount := 0
	fitsTrueSteps := 0
	fitsFalseSteps := 0
	gap1DataServed := 0

	for step := 0; step < totalSteps; step++ {
		inOpenTest := false
		switch step {
		case 12:
			mmMem.ServeExactTest("test-1", nil)
			mmDisk.ServeExactTest("test-1", nil)
		case 22:
			mmMem.ServeExactPool("gap-1", poolNames)
			mmDisk.ServeExactPool("gap-1", poolNames)
			if curP, _, okS := integrations.CurrentPauseIndex(mmDisk); !okS || curP != 1 || mmDisk.BeforeFirstTest() {
				t.Fatalf("step %d expected real Gap 1 (pause 1), got pause=%d ok=%v beforeFirst=%v",
					step, curP, okS, mmDisk.BeforeFirstTest())
			}
		case 42:
			mmMem.ServeExactTest("test-2", nil)
			mmDisk.ServeExactTest("test-2", nil)
		case 50:
			mmMem.ServeExactPool("gap-2", poolNames)
			mmDisk.ServeExactPool("gap-2", poolNames)
			if curP, _, okS := integrations.CurrentPauseIndex(mmDisk); !okS || curP != 2 || mmDisk.BeforeFirstTest() {
				t.Fatalf("step %d expected real Gap 2 (pause 2), got pause=%d ok=%v beforeFirst=%v",
					step, curP, okS, mmDisk.BeforeFirstTest())
			}
		}
		if (step >= 12 && step < 22) || (step >= 42 && step < 50) {
			inOpenTest = true
		}

		lg := logins[rng.Intn(len(logins))]
		dbn := dbs[rng.Intn(len(dbs))]
		diffs := diffKinds[rng.Intn(len(diffKinds))]
		keyChoice := rng.Intn(3)
		var key string
		switch keyChoice {
		case 0:
			key = "k:giant-ok"
		case 1:
			key = "k:giant-data"
		default:
			key = "k:single:" + lg + ":" + dbn
		}
		// Mix Fits=true (matching worker) and Fits=false across steps so both
		// fitting and non-fitting decision branches are exercised and compared.
		useFit := step%2 == 0
		wantWorker := workers[rng.Intn(len(workers))]
		if useFit {
			fitsTrueSteps++
		} else {
			fitsFalseSteps++
		}

		// Filter in-memory slice to the exact same shape (key + login + db),
		// matching how parsers scope candidates for ShapeKey.
		var memKeySlice []*models.Mock
		for _, m := range memCopies {
			if m.Spec.Metadata["sf_key"] == key &&
				m.Spec.Metadata["sf_login"] == lg &&
				m.Spec.Metadata["sf_db"] == dbn {
				memKeySlice = append(memKeySlice, m)
			}
		}

		buildReqFB := func(mm *MockManager, used map[string]bool, st *integrations.OutsidePauseState, cl *integrations.OutsidePauseClaimSet) (integrations.OutsideChangedCallRequest[*models.Mock], integrations.OutsideReleasedFallback[*models.Mock]) {
			isUsed := func(m *models.Mock) bool {
				return used[m.Name] || mm.IsOutsidePoolUsed(m.Name) || cl.IsClaimed(mm, m.Name)
			}
			fitsFn := func(*models.Mock) bool { return false }
			if useFit {
				fitsFn = func(m *models.Mock) bool {
					return m != nil && m.Spec.Metadata["sf_worker"] == wantWorker
				}
			}
			req := integrations.OutsideChangedCallRequest[*models.Mock]{
				ShapeKey:    key + "|" + lg + "|" + dbn,
				Diffs:       diffs,
				State:       st,
				MockOf:      func(m *models.Mock) *models.Mock { return m },
				IsUsed:      isUsed,
				Fits:        fitsFn,
				AnswerBytes: streamFallbackRespBody,
			}
			fb := integrations.OutsideReleasedFallback[*models.Mock]{
				Eligible: func(m *models.Mock) bool {
					return m.Spec.Metadata["sf_login"] == lg && m.Spec.Metadata["sf_db"] == dbn
				},
				Better: releasedFallbackBetter(isUsed),
				AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
					if dec.Mock == nil {
						return false
					}
					if !isUsed(dec.Mock) {
						if !cl.TryClaim(mm, dec.Mock.Name) {
							return false
						}
						used[dec.Mock.Name] = true
						mm.MarkMockAsUsed(*dec.Mock)
					}
					return true
				},
			}
			return req, fb
		}

		reqM, fbM := buildReqFB(mmMem, memUsed, memState, memClaim)
		decM := runMemoryChangedWriteDecision(mmMem, inOpenTest, memKeySlice, reqM, fbM)

		endCall := integrations.BeginWindowCall(mmDisk)
		if err := integrations.EnsureWindowCohort(mmDisk, models.GENERIC, key); err != nil {
			endCall()
			t.Fatalf("step %d EnsureWindowCohort(%s): %v", step, key, err)
		}
		resAll, _, _ := mmDisk.OutsideTestPool(models.GENERIC)
		var resKey []*models.Mock
		for _, m := range resAll {
			if m != nil && m.Spec.Metadata["sf_key"] == key &&
				m.Spec.Metadata["sf_login"] == lg &&
				m.Spec.Metadata["sf_db"] == dbn {
				resKey = append(resKey, m)
			}
		}
		reqD, fbD := buildReqFB(mmDisk, diskUsed, diskState, diskClaim)
		decD, err := integrations.StreamWindowOutsideChangedCall(
			mmDisk, models.GENERIC, []string{key}, 256, inOpenTest, resKey, reqD, fbD,
			func(m *models.Mock) (*models.Mock, bool) {
				if m.Spec.Metadata["sf_key"] != key ||
					m.Spec.Metadata["sf_login"] != lg ||
					m.Spec.Metadata["sf_db"] != dbn {
					return nil, false
				}
				return m, true
			},
		)
		endCall()
		if err != nil {
			t.Fatalf("step %d StreamWindowOutsideChangedCall(%s): %v", step, key, err)
		}

		gotM, gotD := "", ""
		if decM.Mock != nil {
			gotM = decM.Mock.Name
		}
		if decD.Mock != nil {
			gotD = decD.Mock.Name
		}
		if decM.Action != decD.Action || decM.Reason != decD.Reason || gotM != gotD || decM.TickedOff != decD.TickedOff {
			t.Fatalf("step %d (open=%v key=%s lg=%s db=%s fit=%v wk=%s) mismatch: mem=(%v,%v,%q,tick=%q) disk=(%v,%v,%q,tick=%q)",
				step, inOpenTest, key, lg, dbn, useFit, wantWorker,
				decM.Action, decM.Reason, gotM, decM.TickedOff, decD.Action, decD.Reason, gotD, decD.TickedOff)
		}
		if decD.Mock != nil {
			if decD.Mock.Spec.Metadata["sf_login"] != lg || decD.Mock.Spec.Metadata["sf_db"] != dbn {
				t.Fatalf("step %d leaked cross-login/db mock %q (got %s/%s want %s/%s)",
					step, decD.Mock.Name, decD.Mock.Spec.Metadata["sf_login"], decD.Mock.Spec.Metadata["sf_db"], lg, dbn)
			}
			servedCount++
			if step >= 22 && step < 42 && key == "k:giant-data" && decD.Action == integrations.OutsidePauseServe {
				gap1DataServed++
			}
		} else {
			refusedCount++
		}
		// Compare exact used-mark sets on EVERY step.
		if len(memUsed) != len(diskUsed) {
			t.Fatalf("step %d used-mark count mismatch: mem=%d disk=%d", step, len(memUsed), len(diskUsed))
		}
		for nm := range memUsed {
			if !diskUsed[nm] {
				t.Fatalf("step %d mock %q marked in mem but not disk", step, nm)
			}
		}
	}

	walks := integrations.OutsideChangedCallStreamWalks() - walksBefore
	if walks < totalSteps {
		t.Fatalf("expected >=%d streamed walks, got %d", totalSteps, walks)
	}
	if fitsTrueSteps == 0 || fitsFalseSteps == 0 {
		t.Fatalf("expected both Fits=true and Fits=false steps, got true=%d false=%d", fitsTrueSteps, fitsFalseSteps)
	}
	t.Logf("STREAM_FALLBACK_Q17_RANDOM steps=%d served=%d refused=%d fitsTrue=%d fitsFalse=%d gap1DataServed=%d walks=%d usedMarks=%d parity=EXACT",
		totalSteps, servedCount, refusedCount, fitsTrueSteps, fitsFalseSteps, gap1DataServed, walks, len(diskUsed))
}

// TestStreamWindowOutsideChangedCall_ConcurrentCallers_NoDoubleMark verifies
// that 32 concurrent callers on a giant differing off-heap cohort claim and
// mark 32 distinct recordings under -race with zero double-serve.
func TestStreamWindowOutsideChangedCall_ConcurrentCallers_NoDoubleMark(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	const nRecs = 4200
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gapStart := base.Add(3 * time.Minute)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)

	poolNames := make([]string, 0, nRecs)
	for i := 0; i < nRecs; i++ {
		nm := fmt.Sprintf("conc-%05d", i)
		poolNames = append(poolNames, nm)
		if err := disk.Add(makeStreamFallbackWriteMock(
			nm, "k:conc-ok", "login-a", "db-1", fmt.Sprintf("v=%d", i), "OK",
			gapStart.Add(time.Duration(i)*time.Millisecond),
		)); err != nil {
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
	mm.ServeExactPool("gap-conc", poolNames)

	if err := integrations.EnsureWindowCohort(mm, models.GENERIC, "k:conc-ok"); err != nil {
		t.Fatal(err)
	}

	cl := integrations.NewOutsidePauseClaimSet(&struct{}{})
	st := integrations.NewOutsidePauseState()
	const callers = 32
	picked := make([]string, callers)
	var errs atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			endCall := integrations.BeginWindowCall(mm)
			defer endCall()
			isUsed := func(m *models.Mock) bool {
				return mm.IsOutsidePoolUsed(m.Name) || cl.IsClaimed(mm, m.Name)
			}
			req := integrations.OutsideChangedCallRequest[*models.Mock]{
				ShapeKey:    "k:conc-ok|login-a|db-1",
				Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
				State:       st,
				MockOf:      func(m *models.Mock) *models.Mock { return m },
				IsUsed:      isUsed,
				Fits:        func(*models.Mock) bool { return false },
				AnswerBytes: streamFallbackRespBody,
			}
			fb := integrations.OutsideReleasedFallback[*models.Mock]{
				Better: releasedFallbackBetter(isUsed),
				AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
					if dec.Mock == nil || !cl.TryClaim(mm, dec.Mock.Name) {
						return false
					}
					mm.MarkMockAsUsed(*dec.Mock)
					return true
				},
			}
			res, _, _ := mm.OutsideTestPool(models.GENERIC)
			dec, err := integrations.StreamWindowOutsideChangedCall(
				mm, models.GENERIC, []string{"k:conc-ok"}, 128, false, res, req, fb,
				func(m *models.Mock) (*models.Mock, bool) { return m, true },
			)
			if err != nil || dec.Mock == nil {
				errs.Add(1)
				return
			}
			picked[id] = dec.Mock.Name
		}(i)
	}
	close(start)
	wg.Wait()
	if errs.Load() != 0 {
		t.Fatalf("concurrent fallback had %d errors", errs.Load())
	}
	seen := make(map[string]bool, callers)
	for i, nm := range picked {
		if nm == "" || seen[nm] {
			t.Fatalf("caller %d duplicate or empty pick %q", i, nm)
		}
		seen[nm] = true
		if !mm.IsOutsidePoolUsed(nm) {
			t.Fatalf("picked %q not marked used in MockManager", nm)
		}
	}
	t.Logf("STREAM_FALLBACK_CONCURRENT callers=%d unique=%d errs=0", callers, len(seen))
}

// TestStreamWindowOutsideChangedCall_NeverLeaksPerTestFilteredMocks proves
// R1-B1: per-test LifetimePerTest / IsFiltered recordings in m.filteredTree()
// are NEVER emitted by RangeResidentOutsideStaged or served by
// StreamWindowOutsideChangedCall in default unscoped mode (v == nil) OR in
// exact mode at app start (v.atAppStart), between tests (gap), or inside an
// open test.
func TestStreamWindowOutsideChangedCall_NeverLeaksPerTestFilteredMocks(t *testing.T) {
	base := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	t2Start := base.Add(5 * time.Minute)
	t2End := base.Add(6 * time.Minute)

	outsideMock := makeStreamFallbackWriteMock(
		"out-pool-1", "k:leak-check", "login-a", "db-1", "req=out", "OK", base.Add(5*time.Second),
	)
	perTest1 := makeStreamFallbackWriteMock(
		"test1-filtered-secret", "k:leak-check", "login-a", "db-1", "req=t1", `{"secret":"t1"}`, t1Start.Add(time.Second),
	)
	perTest1.TestModeInfo.IsFiltered = true
	perTest1.TestModeInfo.Lifetime = models.LifetimePerTest

	perTest2 := makeStreamFallbackWriteMock(
		"test2-filtered-secret", "k:leak-check", "login-a", "db-1", "req=t2", `{"secret":"t2"}`, t2Start.Add(time.Second),
	)
	perTest2.TestModeInfo.IsFiltered = true
	perTest2.TestModeInfo.Lifetime = models.LifetimePerTest

	collectNames := func(db integrations.MockMemDb) map[string]bool {
		got := make(map[string]bool)
		integrations.RangeResidentOutsideStaged(db, models.GENERIC, func(mk *models.Mock) bool {
			if mk != nil {
				got[mk.Name] = true
			}
			return true
		})
		return got
	}

	// 1. Default unscoped mode (v == nil): filteredTree mocks must NEVER leak.
	mmUnscoped := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmUnscoped.Close)
	mmUnscoped.SetMocksWithWindow([]*models.Mock{perTest1, perTest2}, []*models.Mock{outsideMock}, models.BaseTime, t2End.Add(time.Hour))
	gotUnscoped := collectNames(mmUnscoped)
	if gotUnscoped["test1-filtered-secret"] || gotUnscoped["test2-filtered-secret"] {
		t.Fatalf("v==nil leaked per-test filtered mocks: %v", gotUnscoped)
	}
	if !gotUnscoped["out-pool-1"] {
		t.Fatalf("v==nil missed outside pool mock: %v", gotUnscoped)
	}

	// 2. Exact serving: app-start (v.atAppStart), gap, and open test.
	mmExact := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmExact.Close)
	mmExact.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	})
	mmExact.SetMocksWithWindow([]*models.Mock{perTest1, perTest2}, []*models.Mock{outsideMock}, models.BaseTime, t2End.Add(time.Hour))
	mmExact.ServeExactBackground(models.RecordedWithS12Routing, []string{"out-pool-1"}, nil)
	mmExact.ServeExactPool("app-start", []string{"out-pool-1"})

	for _, phase := range []struct {
		name string
		prep func()
	}{
		{"atAppStart", func() {}},
		{"openTest", func() { mmExact.ServeExactTest("test-1", []*models.Mock{perTest1}) }},
		{"gap", func() { mmExact.ServeExactPool("gap-1", []string{"out-pool-1"}) }},
	} {
		phase.prep()
		got := collectNames(mmExact)
		if got["test1-filtered-secret"] || got["test2-filtered-secret"] {
			t.Fatalf("exact %s leaked per-test filtered mocks: %v", phase.name, got)
		}
		if !got["out-pool-1"] {
			t.Fatalf("exact %s missed outside pool mock: %v", phase.name, got)
		}
	}
	t.Logf("STREAM_FALLBACK_B1_NO_FILTERED_LEAK ok=true")
}

// TestStreamWindowOutsideChangedCall_ScopedMockDbAndLostClaimRetry proves:
//  1. R1-B2: scopedMockDb implements ResidentOutsideStagedRanger (honoring
//     passThrough/heldScope AND unscoped worker isolation without jumping
//     straight to root MockManager).
//  2. R1-FA1: a candidate that loses an atomic claim in AdmitAndMark is never
//     re-selected for bestReleased on retry attempts even when fb.Better does
//     not filter IsUsed, while staying visible to OutsidePauseCollector for
//     shape classification.
func TestStreamWindowOutsideChangedCall_ScopedMockDbAndLostClaimRetry(t *testing.T) {
	base := time.Date(2026, 12, 27, 11, 30, 0, 0, time.UTC)
	m1 := makeStreamFallbackWriteMock("rec-01", "k:fa1", "login-a", "db-1", "a=1", "OK", base.Add(1*time.Second))
	m2 := makeStreamFallbackWriteMock("rec-02", "k:fa1", "login-a", "db-1", "a=2", "OK", base.Add(2*time.Second))

	// Part 1 (B2): scopedMockDb isolation when a worker has an open test
	// (outside=false -> RangeResidentOutsideStaged yields 0 mocks) vs
	// passThrough exact-serving mode (preserves wrapped store).
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, base.Add(time.Hour))
	mm.SetExactMatching(true)
	scoped := workerScoped(t, mm, []string{"rec-01"}, []string{"rec-01", "rec-02"})
	var openWorkerSeen int
	integrations.RangeResidentOutsideStaged(scoped, models.GENERIC, func(*models.Mock) bool {
		openWorkerSeen++
		return true
	})
	if openWorkerSeen != 0 {
		t.Fatalf("scopedMockDb with open worker scope leaked %d outside mocks, want 0", openWorkerSeen)
	}
	mm.ServeExactPool("gap-0", []string{"rec-01", "rec-02"})
	var passThroughSeen int
	integrations.RangeResidentOutsideStaged(scoped, models.GENERIC, func(*models.Mock) bool {
		passThroughSeen++
		return true
	})
	if passThroughSeen != 2 {
		t.Fatalf("scopedMockDb passThrough saw %d mocks, want 2", passThroughSeen)
	}

	// Part 2 (FA1): naive fb.Better ignores IsUsed (always prefers lower name),
	// while AdmitAndMark refuses rec-01 as already claimed. Helper must skip
	// rec-01 from bestReleased on retry and serve rec-02 on attempt 2.
	attempts := 0
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    "k:fa1",
		Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		State:       integrations.NewOutsidePauseState(),
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		Fits:        func(*models.Mock) bool { return false },
		AnswerBytes: streamFallbackRespBody,
	}
	fb := integrations.OutsideReleasedFallback[*models.Mock]{
		Better: func(cand, best *models.Mock) bool {
			// Intentionally naive: ignores IsUsed and always prefers lower name.
			return cand.Name < best.Name
		},
		AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
			attempts++
			return dec.Mock != nil && dec.Mock.Name != "rec-01"
		},
	}
	dec, err := integrations.DecideOutsideChangedCallStreamWithFallback(
		mm, false, req, fb,
		func(add func(*models.Mock)) error {
			add(m1)
			add(m2)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("DecideOutsideChangedCallStreamWithFallback: %v", err)
	}
	if dec.Action != integrations.OutsidePauseAsToday || dec.Mock == nil || dec.Mock.Name != "rec-02" {
		t.Fatalf("FA1 retry picked action=%v mock=%v, want AsToday + rec-02", dec.Action, dec.Mock)
	}
	if attempts != 2 {
		t.Fatalf("FA1 expected 2 AdmitAndMark attempts (lose rec-01, win rec-02), got %d", attempts)
	}
	t.Logf("STREAM_FALLBACK_B2_FA1_OK passThrough=%d attempts=%d winner=%s", passThroughSeen, attempts, dec.Mock.Name)
}

// TestStreamWindowOutsideChangedCall_AAB_TwoWorkers_WriteAndRead_GapAndAppStart
// proves Strict F1 / Mem B2 / Q20:
//   - Two workers A and B share one giant (>4,096 differing) key with data-
//     carrying answers, same login and database, each with 1 recording in the
//     present pause (plus an extra unused recording for A in a later pause).
//   - Calls A, A, B across write AND read in BOTH real Gap 1 (pause 1) AND
//     app start (pause 0):
//     1. First A serves rec-A and marks rec-A used.
//     2. Second A repeats rec-A via fits-only FallbackReleased WITHOUT
//     claiming/marking B's recording (rec-B) or A's later-pause recording.
//     3. Third call B serves rec-B (NEVER refused with all_recorded_used).
//   - Asserts exact memory == disk parity on Action, Reason, Mock, and marks.
func TestStreamWindowOutsideChangedCall_AAB_TwoWorkers_WriteAndRead_GapAndAppStart(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gap1Start := base.Add(3 * time.Minute)
	t2Start := base.Add(10 * time.Minute)
	t2End := base.Add(11 * time.Minute)
	gap2Start := base.Add(12 * time.Minute)

	for _, tc := range []struct {
		name     string
		op       string
		appStart bool
	}{
		{name: "write_gap1", op: "put", appStart: false},
		{name: "write_app_start", op: "put", appStart: true},
		{name: "read_gap1", op: "get", appStart: false},
		{name: "read_app_start", op: "get", appStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "k:aab:" + tc.name
			curBase := gap1Start
			if tc.appStart {
				curBase = base.Add(5 * time.Second)
			}

			const nExtra = 4150
			allMocks := make([]*models.Mock, 0, nExtra+3)
			poolNames := make([]string, 0, nExtra+3)

			// Worker A and Worker B recordings in the present pause.
			recA := makeStreamFallbackWriteMock(
				"rec-A", key, "login-a", "db-1", tc.op+":worker=A:off=1", `{"worker":"A","gen":101}`, curBase.Add(1*time.Millisecond),
			)
			recA.Spec.Metadata["sf_worker"] = "A"
			recB := makeStreamFallbackWriteMock(
				"rec-B", key, "login-a", "db-1", tc.op+":worker=B:off=1", `{"worker":"B","gen":202}`, curBase.Add(2*time.Millisecond),
			)
			recB.Spec.Metadata["sf_worker"] = "B"
			// Extra recording for A in later Pause 2 to verify A's repeat in
			// Pause 0 / Gap 1 never steals Pause 2's unused recording.
			recAP2 := makeStreamFallbackWriteMock(
				"rec-A-p2", key, "login-a", "db-1", tc.op+":worker=A:off=2", `{"worker":"A","gen":303}`, gap2Start.Add(1*time.Millisecond),
			)
			recAP2.Spec.Metadata["sf_worker"] = "A"
			allMocks = append(allMocks, recA, recB, recAP2)
			poolNames = append(poolNames, recA.Name, recB.Name, recAP2.Name)

			// 4,150 other-worker differing recordings so the key is deferred giant (>4,096).
			for i := 0; i < nExtra; i++ {
				nm := fmt.Sprintf("other-%05d", i)
				mk := makeStreamFallbackWriteMock(
					nm, key, "login-a", "db-1",
					fmt.Sprintf("%s:worker=other-%d:off=%d", tc.op, i, 1000+i),
					fmt.Sprintf(`{"worker":"other-%d","gen":%d}`, i, 500+i),
					gap2Start.Add(time.Duration(i+10)*time.Millisecond),
				)
				mk.Spec.Metadata["sf_worker"] = fmt.Sprintf("other-%d", i)
				allMocks = append(allMocks, mk)
				poolNames = append(poolNames, nm)
			}

			memCopies := make([]*models.Mock, len(allMocks))
			for i, m := range allMocks {
				cp := *m
				memCopies[i] = &cp
			}
			mmMem := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmMem.Close)
			mmMem.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: t1Start, End: t1End},
				{TestCase: "test-2", Start: t2Start, End: t2End},
			})
			mmMem.SetMocksWithWindow(nil, memCopies, models.BaseTime, gap2Start.Add(time.Hour))
			mmMem.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			for _, m := range allMocks {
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
			mmDisk := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmDisk.Close)
			mmDisk.SetExactPoolWindow(pw)
			mmDisk.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
			mmDisk.SetRecordedOfKind(disk.RangeKind)
			mmDisk.SetRecordingSource(disk.RangeKeys)
			mmDisk.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: t1Start, End: t1End},
				{TestCase: "test-2", Start: t2Start, End: t2End},
			})
			mmDisk.SetMocksWithWindow(nil, nil, models.BaseTime, gap2Start.Add(time.Hour))
			mmDisk.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)

			if tc.appStart {
				mmMem.ServeExactPool("app-start", poolNames)
				mmDisk.ServeExactPool("app-start", poolNames)
			} else {
				mmMem.ServeExactTest("test-1", nil)
				mmMem.ServeExactPool("gap-1", poolNames)
				mmDisk.ServeExactTest("test-1", nil)
				mmDisk.ServeExactPool("gap-1", poolNames)
			}
			wantPause := 1
			if tc.appStart {
				wantPause = 0
			}
			if curP, _, okS := integrations.CurrentPauseIndex(mmDisk); !okS || curP != wantPause {
				t.Fatalf("expected pause=%d, got pause=%d ok=%v", wantPause, curP, okS)
			}

			if err := integrations.EnsureWindowCohort(mmDisk, models.GENERIC, key); err != nil {
				t.Fatal(err)
			}
			if !integrations.HasDeferredGiantCohort(mmDisk, models.GENERIC, key) {
				t.Fatalf("expected %s to be deferred giant on disk", key)
			}

			memUsed := make(map[string]bool)
			diskUsed := make(map[string]bool)
			memState := integrations.NewOutsidePauseState()
			diskState := integrations.NewOutsidePauseState()
			memClaim := integrations.NewOutsidePauseClaimSet(&struct{}{})
			diskClaim := integrations.NewOutsidePauseClaimSet(&struct{}{})

			sendCall := func(worker string) (integrations.OutsidePauseDecision[*models.Mock], integrations.OutsidePauseDecision[*models.Mock]) {
				build := func(mm *MockManager, used map[string]bool, st *integrations.OutsidePauseState, cl *integrations.OutsidePauseClaimSet) (integrations.OutsideChangedCallRequest[*models.Mock], integrations.OutsideReleasedFallback[*models.Mock]) {
					isUsed := func(m *models.Mock) bool {
						return used[m.Name] || mm.IsOutsidePoolUsed(m.Name) || cl.IsClaimed(mm, m.Name)
					}
					req := integrations.OutsideChangedCallRequest[*models.Mock]{
						ShapeKey:    key + "|login-a|db-1",
						Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
						State:       st,
						MockOf:      func(m *models.Mock) *models.Mock { return m },
						IsUsed:      isUsed,
						Fits:        func(m *models.Mock) bool { return m != nil && m.Spec.Metadata["sf_worker"] == worker },
						AnswerBytes: streamFallbackRespBody,
					}
					fb := integrations.OutsideReleasedFallback[*models.Mock]{
						Eligible: func(m *models.Mock) bool {
							return m.Spec.Metadata["sf_login"] == "login-a" && m.Spec.Metadata["sf_db"] == "db-1"
						},
						Better: releasedFallbackBetter(isUsed),
						AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
							if dec.Mock == nil || !cl.TryClaim(mm, dec.Mock.Name) {
								return false
							}
							used[dec.Mock.Name] = true
							mm.MarkMockAsUsed(*dec.Mock)
							return true
						},
					}
					return req, fb
				}
				reqM, fbM := build(mmMem, memUsed, memState, memClaim)
				decM := runMemoryChangedWriteDecision(mmMem, false, memCopies, reqM, fbM)

				endCall := integrations.BeginWindowCall(mmDisk)
				resPool, _, _ := mmDisk.OutsideTestPool(models.GENERIC)
				reqD, fbD := build(mmDisk, diskUsed, diskState, diskClaim)
				decD, err := integrations.StreamWindowOutsideChangedCall(
					mmDisk, models.GENERIC, []string{key}, 256, false, resPool, reqD, fbD,
					func(m *models.Mock) (*models.Mock, bool) {
						if m.Spec.Metadata["sf_key"] != key {
							return nil, false
						}
						return m, true
					},
				)
				endCall()
				if err != nil {
					t.Fatalf("worker %s StreamWindowOutsideChangedCall: %v", worker, err)
				}
				return decM, decD
			}

			// Call 1 (A): serves rec-A and marks it used.
			m1, d1 := sendCall("A")
			if d1.Action != integrations.OutsidePauseServe || d1.Mock == nil || d1.Mock.Name != "rec-A" {
				t.Fatalf("call 1 (A): got (%v, %v), want Serve rec-A", d1.Action, d1.Mock)
			}
			if m1.Action != d1.Action || m1.Mock == nil || m1.Mock.Name != d1.Mock.Name {
				t.Fatalf("call 1 (A) mem/disk mismatch: mem=(%v,%v) disk=(%v,%v)", m1.Action, m1.Mock, d1.Action, d1.Mock)
			}

			// Call 2 (A): repeats rec-A via fits-only FallbackReleased WITHOUT claiming rec-B or rec-A-p2.
			m2, d2 := sendCall("A")
			if d2.Action != integrations.OutsidePauseFallbackReleased || d2.Mock == nil || d2.Mock.Name != "rec-A" {
				t.Fatalf("call 2 (A): got (%v, %v), want FallbackReleased rec-A", d2.Action, d2.Mock)
			}
			if m2.Action != d2.Action || m2.Mock == nil || m2.Mock.Name != d2.Mock.Name {
				t.Fatalf("call 2 (A) mem/disk mismatch: mem=(%v,%v) disk=(%v,%v)", m2.Action, m2.Mock, d2.Action, d2.Mock)
			}
			if diskUsed["rec-B"] || mmDisk.IsOutsidePoolUsed("rec-B") {
				t.Fatalf("call 2 (A) stole/marked B's recording rec-B")
			}
			if diskUsed["rec-A-p2"] || mmDisk.IsOutsidePoolUsed("rec-A-p2") {
				t.Fatalf("call 2 (A) stole/marked A's later-pause recording rec-A-p2")
			}

			// Call 3 (B): serves rec-B (NEVER refused with all_recorded_used).
			m3, d3 := sendCall("B")
			if d3.Action != integrations.OutsidePauseServe || d3.Mock == nil || d3.Mock.Name != "rec-B" {
				t.Fatalf("call 3 (B): got (%v, reason=%v, %v), want Serve rec-B", d3.Action, d3.Reason, d3.Mock)
			}
			if m3.Action != d3.Action || m3.Mock == nil || m3.Mock.Name != d3.Mock.Name {
				t.Fatalf("call 3 (B) mem/disk mismatch: mem=(%v,%v) disk=(%v,%v)", m3.Action, m3.Mock, d3.Action, d3.Mock)
			}
			if len(memUsed) != len(diskUsed) || len(diskUsed) != 2 || !diskUsed["rec-A"] || !diskUsed["rec-B"] {
				t.Fatalf("final used marks mismatch: mem=%v disk=%v", memUsed, diskUsed)
			}
			t.Logf("STREAM_FALLBACK_AAB_%s ok=true calls=A->rec-A,A->rec-A,B->rec-B used=2", tc.name)
		})
	}
}

// TestStreamWindowOutsideChangedCall_HiddenBackground_NeverOfferedNo65xLoop
// proves Mem B3:
//   - When an open test's heldScope hides the background (HideBackgroundWhen
//     returns true), neither RangeResidentOutsideStaged nor
//     StreamWindowOutsideChangedCall offers hidden background recordings.
//   - Walk count stays == 1 (never 66 walks) and no hidden background mock is
//     served or marked used.
//   - Also verifies direct DecideOutsideChangedCallStreamWithFallback stops in
//     1 walk when AdmitAndMark refuses an unused recording (store refusal),
//     never fabricating OutsidePauseRefuseAllUsed.
func TestStreamWindowOutsideChangedCall_HiddenBackground_NeverOfferedNo65xLoop(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	const nRecs = 4150
	base := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)

	ownMock := makeStreamFallbackWriteMock(
		"own-t1-write", "k:hidden-bg", "login-a", "db-1", "own=1", "OK", t1Start.Add(time.Second),
	)
	ownMock.TestModeInfo.IsFiltered = true
	ownMock.TestModeInfo.Lifetime = models.LifetimePerTest

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)

	poolNames := make([]string, 0, nRecs)
	for i := 0; i < nRecs; i++ {
		nm := fmt.Sprintf("bg-hide-%05d", i)
		poolNames = append(poolNames, nm)
		if err := disk.Add(makeStreamFallbackWriteMock(
			nm, "k:hidden-bg", "login-a", "db-1", fmt.Sprintf("bg=%d", i), "OK",
			base.Add(time.Duration(i+1)*time.Millisecond),
		)); err != nil {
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
	mm.SetMocksWithWindow([]*models.Mock{ownMock}, nil, models.BaseTime, t1End.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactTest("test-1", []*models.Mock{ownMock})

	if err := integrations.EnsureWindowCohort(mm, models.GENERIC, "k:hidden-bg"); err != nil {
		t.Fatal(err)
	}
	if !integrations.HasDeferredGiantCohort(mm, models.GENERIC, "k:hidden-bg") {
		t.Fatalf("expected k:hidden-bg deferred giant on disk")
	}

	held, rel := mm.HoldToRound(mm.MarkCallRound())
	defer rel()
	hider := held.(integrations.BackgroundHider)
	held = hider.HideBackgroundWhen(func() bool { return true })

	walksBefore := integrations.OutsideChangedCallStreamWalks()
	endCall := integrations.BeginWindowCall(held)
	resPool, _, _ := integrations.OutsideTestPool(held, models.GENERIC)
	isUsed := func(m *models.Mock) bool { return mm.IsOutsidePoolUsed(m.Name) }
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    "k:hidden-bg|login-a|db-1",
		Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		State:       integrations.NewOutsidePauseState(),
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		IsUsed:      isUsed,
		Fits:        func(*models.Mock) bool { return true },
		AnswerBytes: streamFallbackRespBody,
	}
	markCalls := 0
	fb := integrations.OutsideReleasedFallback[*models.Mock]{
		Better: releasedFallbackBetter(isUsed),
		AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
			markCalls++
			if dec.Mock == nil || integrations.RefusesAnswer(held, dec.Mock) {
				return false
			}
			return mm.MarkMockAsUsed(*dec.Mock)
		},
	}
	dec, err := integrations.StreamWindowOutsideChangedCall(
		held, models.GENERIC, []string{"k:hidden-bg"}, 256, true, resPool, req, fb,
		func(m *models.Mock) (*models.Mock, bool) { return m, true },
	)
	endCall()
	if err != nil {
		t.Fatalf("StreamWindowOutsideChangedCall: %v", err)
	}
	walks := integrations.OutsideChangedCallStreamWalks() - walksBefore
	if dec.Mock != nil {
		t.Fatalf("hidden background leaked mock %q (action=%v)", dec.Mock.Name, dec.Action)
	}
	if dec.Action == integrations.OutsidePauseRefuse {
		t.Fatalf("hidden background fabricated refusal %v instead of empty miss", dec.Reason)
	}
	if walks != 1 {
		t.Fatalf("hidden background caused %d walks (want 1, never 66)", walks)
	}
	if markCalls != 0 {
		t.Fatalf("hidden background called AdmitAndMark %d times, want 0", markCalls)
	}

	// Verify heldScope.RangeResidentOutsideStaged also hides background once hideBg is set.
	bg0 := makeStreamFallbackWriteMock("bg-hide-00000", "k:hidden-bg", "login-a", "db-1", "bg=0", "OK", base.Add(time.Millisecond))
	stampPoolWindowMock(bg0, 0, mm.setGen.Load())
	if err := integrations.AdmitWindowMock(mm, bg0); err != nil {
		t.Fatal(err)
	}
	// Sanity check: root mm sees bg-hide-00000 via RangeResidentOutsideStaged,
	// while held (which hides background) must see 0.
	rootRanged := 0
	integrations.RangeResidentOutsideStaged(mm, models.GENERIC, func(mk *models.Mock) bool {
		if mk != nil && mk.Name == "bg-hide-00000" {
			rootRanged++
		}
		return true
	})
	if rootRanged != 1 {
		t.Fatalf("precondition failed: root mm expected 1 resident bg-hide-00000, got %d", rootRanged)
	}
	ranged := 0
	integrations.RangeResidentOutsideStaged(held, models.GENERIC, func(mk *models.Mock) bool {
		if mk != nil && mk.Name == "bg-hide-00000" {
			ranged++
		}
		return true
	})
	if ranged != 0 {
		t.Fatalf("heldScope.RangeResidentOutsideStaged leaked %d hidden background mocks, want 0", ranged)
	}

	// Direct check: store refuses an unused mock in AdmitAndMark -> 1 walk, no refusal.
	unusedMock := makeStreamFallbackWriteMock("refused-unused", "k:ref", "login-a", "db-1", "x=1", "OK", base.Add(time.Second))
	directWalksBefore := integrations.OutsideChangedCallStreamWalks()
	directDec, err := integrations.DecideOutsideChangedCallStreamWithFallback(
		mm, false,
		integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    "k:ref",
			Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			State:       integrations.NewOutsidePauseState(),
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			IsUsed:      func(*models.Mock) bool { return false }, // stays unused!
			Fits:        func(*models.Mock) bool { return false },
			AnswerBytes: streamFallbackRespBody,
		},
		integrations.OutsideReleasedFallback[*models.Mock]{
			Better:       func(a, b *models.Mock) bool { return a.Name < b.Name },
			AdmitAndMark: func(integrations.OutsidePauseDecision[*models.Mock]) bool { return false },
		},
		func(add func(*models.Mock)) error {
			add(unusedMock)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("direct DecideOutsideChangedCallStreamWithFallback: %v", err)
	}
	directWalks := integrations.OutsideChangedCallStreamWalks() - directWalksBefore
	if directWalks != 1 || directDec.Action == integrations.OutsidePauseRefuse || directDec.Mock != nil {
		t.Fatalf("refused unused mock: walks=%d action=%v mock=%v (want walks=1, non-Refuse, nil mock)",
			directWalks, directDec.Action, directDec.Mock)
	}
	t.Logf("STREAM_FALLBACK_B3_HIDDEN_BG_OK walks=%d markCalls=%d directWalks=%d", walks, markCalls, directWalks)
}

// TestStreamWindowOutsideChangedCall_UsedRepeatAndRetryExhaustion_NeverRefusesPlainOK
// proves Strict F3:
//   - Repeating an already-used plain-OK recording with a strict TryClaim
//     AdmitAndMark (which returns false for already-used recordings) answers
//     immediately in 1 walk without calling AdmitAndMark or refusing.
func TestStreamWindowOutsideChangedCall_UsedRepeatAndRetryExhaustion_NeverRefusesPlainOK(t *testing.T) {
	base := time.Date(2026, 12, 27, 13, 30, 0, 0, time.UTC)
	m1 := makeStreamFallbackWriteMock("ok-01", "k:f3", "login-a", "db-1", "x=1", "OK", base.Add(1*time.Second))
	m2 := makeStreamFallbackWriteMock("ok-02", "k:f3", "login-a", "db-1", "x=2", "OK", base.Add(2*time.Second))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	used := map[string]bool{}
	isUsed := func(m *models.Mock) bool { return used[m.Name] }
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    "k:f3",
		Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		State:       integrations.NewOutsidePauseState(),
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		IsUsed:      isUsed,
		Fits:        func(*models.Mock) bool { return false },
		AnswerBytes: streamFallbackRespBody,
	}
	strictClaimCalls := 0
	fb := integrations.OutsideReleasedFallback[*models.Mock]{
		Better: releasedFallbackBetter(isUsed),
		AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
			strictClaimCalls++
			if dec.Mock == nil || used[dec.Mock.Name] {
				return false
			}
			used[dec.Mock.Name] = true
			return true
		},
	}
	stream := func(add func(*models.Mock)) error {
		add(m1)
		add(m2)
		return nil
	}

	// Calls 1 & 2 claim ok-01 and ok-02.
	for i, want := range []string{"ok-01", "ok-02"} {
		dec, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, false, req, fb, stream)
		if err != nil || dec.Action != integrations.OutsidePauseAsToday || dec.Mock == nil || dec.Mock.Name != want {
			t.Fatalf("call %d: got (%v,%v,err=%v) want AsToday %s", i+1, dec.Action, dec.Mock, err, want)
		}
	}
	// Call 3: both ok-01 and ok-02 are already used; releasedFallbackBetter picks
	// latest used (ok-02). Helper must answer without calling AdmitAndMark and
	// without looping 65x or refusing.
	walksBefore := integrations.OutsideChangedCallStreamWalks()
	claimsBefore := strictClaimCalls
	dec3, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, false, req, fb, stream)
	walks := integrations.OutsideChangedCallStreamWalks() - walksBefore
	if err != nil {
		t.Fatalf("call 3 error: %v", err)
	}
	if dec3.Action != integrations.OutsidePauseAsToday || dec3.Mock == nil || dec3.Mock.Name != "ok-02" {
		t.Fatalf("call 3 repeat: got (%v, reason=%v, %v), want AsToday ok-02", dec3.Action, dec3.Reason, dec3.Mock)
	}
	if walks != 1 || strictClaimCalls != claimsBefore {
		t.Fatalf("call 3 repeat: walks=%d claimDelta=%d, want walks=1 claimDelta=0", walks, strictClaimCalls-claimsBefore)
	}

	// Sole-recording lost-claim race (memtwo pre-review edge case): when a single-
	// recording FallbackReleased / AsToday shape has Caller 2 lose AdmitAndMark
	// to Caller 1 (which marks the sole recording used), Caller 2's retry must
	// repeat that now-used sole recording via bestLostUsedReleased + skipMark
	// instead of returning dec.Mock == nil.
	sole := makeStreamFallbackWriteMock("sole-01", "k:sole-race", "login-a", "db-1", "s=1", "OK", base.Add(3*time.Second))
	soleUsed := false
	soleAttempts := 0
	soleReq := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    "k:sole-race",
		Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		State:       integrations.NewOutsidePauseState(),
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		IsUsed:      func(m *models.Mock) bool { return m != nil && m.Name == sole.Name && soleUsed },
		Fits:        func(*models.Mock) bool { return false },
		AnswerBytes: streamFallbackRespBody,
	}
	soleFB := integrations.OutsideReleasedFallback[*models.Mock]{
		Better: releasedFallbackBetter(soleReq.IsUsed),
		AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
			soleAttempts++
			// Simulate Caller 1 winning the claim right before Caller 2's TryClaim.
			soleUsed = true
			return false
		},
	}
	soleWalksBefore := integrations.OutsideChangedCallStreamWalks()
	soleDec, err := integrations.DecideOutsideChangedCallStreamWithFallback(
		mm, false, soleReq, soleFB,
		func(add func(*models.Mock)) error {
			add(sole)
			return nil
		},
	)
	soleWalks := integrations.OutsideChangedCallStreamWalks() - soleWalksBefore
	if err != nil {
		t.Fatalf("sole-recording race error: %v", err)
	}
	if soleDec.Action != integrations.OutsidePauseFallbackReleased || soleDec.Mock == nil || soleDec.Mock.Name != sole.Name {
		t.Fatalf("sole-recording lost-claim retry: got (%v,%v), want FallbackReleased %s", soleDec.Action, soleDec.Mock, sole.Name)
	}
	if soleAttempts != 1 || soleWalks != 2 {
		t.Fatalf("sole-recording lost-claim retry: attempts=%d walks=%d, want attempts=1 walks=2", soleAttempts, soleWalks)
	}
	t.Logf("STREAM_FALLBACK_F3_USED_REPEAT_OK walks=%d winner=%s soleRaceWalks=%d", walks, dec3.Mock.Name, soleWalks)
}

// TestStreamWindowOutsideChangedCall_ConcurrentMidStreamAdmit_AndOpenTestAsyncVisibility
// proves Strict F2 (a recording admitted into the resident pool by another
// goroutine mid-stream is still caught by the post-stream ranger pass) AND
// Strict F4 (off-heap IsAsync recordings in a deferred giant cohort are hidden
// inside an open test on disk identically to memory).
func TestStreamWindowOutsideChangedCall_ConcurrentMidStreamAdmit_AndOpenTestAsyncVisibility(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	base := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gap1Start := base.Add(3 * time.Minute)

	t.Run("mid_stream_admit_F2", func(t *testing.T) {
		const nRecs = 4150
		const targetIdx = nRecs - 1
		targetName := fmt.Sprintf("f2-%05d", targetIdx)
		var targetMock *models.Mock

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)

		poolNames := make([]string, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			nm := fmt.Sprintf("f2-%05d", i)
			poolNames = append(poolNames, nm)
			login := "login-noise"
			if i == targetIdx {
				login = "login-target"
			}
			mk := makeStreamFallbackWriteMock(
				nm, "k:f2-admit", login, "db-1", fmt.Sprintf("v=%d", i), "OK",
				gap1Start.Add(time.Duration(i)*time.Millisecond),
			)
			if i == targetIdx {
				cp := *mk
				targetMock = &cp
			}
			if err := disk.Add(mk); err != nil {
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
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, gap1Start.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("gap-1", poolNames)

		if err := integrations.EnsureWindowCohort(mm, models.GENERIC, "k:f2-admit"); err != nil {
			t.Fatal(err)
		}
		if !integrations.HasDeferredGiantCohort(mm, models.GENERIC, "k:f2-admit") {
			t.Fatalf("expected k:f2-admit deferred giant")
		}

		// Stamp targetMock with its exact global index so AdmitWindowMock
		// admits it into m.startup mid-stream while chunk 0 is being wrapped.
		stampPoolWindowMock(targetMock, targetIdx, mm.setGen.Load())
		var admittedOnce atomic.Bool

		endCall := integrations.BeginWindowCall(mm)
		resPool, _, _ := mm.OutsideTestPool(models.GENERIC)
		req := integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    "k:f2-admit|login-target|db-1",
			Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			State:       integrations.NewOutsidePauseState(),
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			IsUsed:      func(m *models.Mock) bool { return mm.IsOutsidePoolUsed(m.Name) },
			Fits:        func(*models.Mock) bool { return true },
			AnswerBytes: streamFallbackRespBody,
		}
		fb := integrations.OutsideReleasedFallback[*models.Mock]{
			Better: releasedFallbackBetter(req.IsUsed),
			AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
				return dec.Mock != nil
			},
		}
		dec, err := integrations.StreamWindowOutsideChangedCall(
			mm, models.GENERIC, []string{"k:f2-admit"}, 128, false, resPool, req, fb,
			func(m *models.Mock) (*models.Mock, bool) {
				if admittedOnce.CompareAndSwap(false, true) {
					_ = integrations.AdmitWindowMock(mm, targetMock)
				}
				if m.Spec.Metadata["sf_login"] != "login-target" {
					return nil, false
				}
				return m, true
			},
		)
		endCall()
		if err != nil {
			t.Fatalf("StreamWindowOutsideChangedCall: %v", err)
		}
		if dec.Mock == nil || dec.Mock.Name != targetName {
			t.Fatalf("mid-stream admitted mock %q became invisible: got dec=(%v,%v)", targetName, dec.Action, dec.Mock)
		}
		t.Logf("STREAM_FALLBACK_F2_MIDSTREAM_ADMIT_OK winner=%s", dec.Mock.Name)
	})

	t.Run("open_test_async_hidden_F4", func(t *testing.T) {
		const nRecs = 4150
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)

		poolNames := make([]string, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			nm := fmt.Sprintf("f4-%05d", i)
			poolNames = append(poolNames, nm)
			mk := makeStreamFallbackWriteMock(
				nm, "k:f4-async", "login-a", "db-1", fmt.Sprintf("a=%d", i), "OK",
				base.Add(time.Duration(i+1)*time.Millisecond),
			)
			if i == nRecs-1 {
				mk.Spec.Metadata["sf_login"] = "login-async"
				mk.Spec.Async = &models.AsyncMeta{}
			}
			if err := disk.Add(mk); err != nil {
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
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, gap1Start.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactTest("test-1", nil)

		if err := integrations.EnsureWindowCohort(mm, models.GENERIC, "k:f4-async"); err != nil {
			t.Fatal(err)
		}
		endCall := integrations.BeginWindowCall(mm)
		resPool, _, _ := mm.OutsideTestPool(models.GENERIC)
		req := integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    "k:f4-async|login-async|db-1",
			Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			State:       integrations.NewOutsidePauseState(),
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			IsUsed:      func(m *models.Mock) bool { return mm.IsOutsidePoolUsed(m.Name) },
			Fits:        func(*models.Mock) bool { return true },
			AnswerBytes: streamFallbackRespBody,
		}
		fb := integrations.OutsideReleasedFallback[*models.Mock]{
			Better: releasedFallbackBetter(req.IsUsed),
		}
		dec, err := integrations.StreamWindowOutsideChangedCall(
			mm, models.GENERIC, []string{"k:f4-async"}, 256, true, resPool, req, fb,
			func(m *models.Mock) (*models.Mock, bool) {
				if m.Spec.Metadata["sf_login"] != "login-async" {
					return nil, false
				}
				return m, true
			},
		)
		endCall()
		if err != nil {
			t.Fatalf("StreamWindowOutsideChangedCall: %v", err)
		}
		if dec.Mock != nil {
			t.Fatalf("open test disk stream leaked IsAsync mock %q (memory hides it)", dec.Mock.Name)
		}
		t.Logf("STREAM_FALLBACK_F4_OPEN_TEST_ASYNC_HIDDEN_OK ok=true")
	})
}

// TestStreamWindowOutsideChangedCall_FA1_FA2_FA3_AndEqualGiant6000ResidentOpenTest
// proves INBOX 17:52 #1 (a)-(d):
//
//	(a) FA1: req.IsUsed(c) || IsRecordingUsed(db, mk) at all four sites so a
//	    lost race where another caller marked the mock in the store (unseen by
//	    a parser-local IsUsed) retries and serves the next unused mock instead
//	    of ending as a miss, and a repeat with nil IsUsed skips AdmitAndMark.
//	(b) FA3: only anyFittingSeen (eligible fits) gates FallbackReleased, so
//	    when the only fitting recording belongs to another login (ineligible),
//	    the caller still falls back to its own login's eligible recording.
//	(c) FA2: req.Fits is judged at most once per candidate (never twice), and
//	    0 times when col == nil (equal/bypass) or col.inTestRefuse.
//	(d) 3b72ff3d5e merge: equal giant group of 6,000 resident recordings with
//	    a test open, one held (v.holds) and one async (IsAsync) recording ->
//	    residentEqEntries (primary) AND resNames (deferred) match memory 100%.
func TestStreamWindowOutsideChangedCall_FA1_FA2_FA3_AndEqualGiant6000ResidentOpenTest(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil {
			return nil
		}
		if k := m.Spec.Metadata["sf_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GENERIC))

	base := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gap1Start := base.Add(3 * time.Minute)

	t.Run("fa1_store_marked_race_retries_and_nil_isused_repeats", func(t *testing.T) {
		m1 := makeStreamFallbackWriteMock("fa1-01", "k:fa1-race", "login-a", "db-1", "x=1", "OK", gap1Start.Add(1*time.Second))
		m2 := makeStreamFallbackWriteMock("fa1-02", "k:fa1-race", "login-a", "db-1", "x=2", "OK", gap1Start.Add(2*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, gap1Start.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{m1.Name, m2.Name}, nil)
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("gap-1", []string{m1.Name, m2.Name})

		// Parser-local map does NOT know about another caller's store mark on fa1-01.
		localUsed := map[string]bool{}
		racedOnce := false
		attempts := 0
		req := integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    "k:fa1-race|login-a|db-1",
			Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			State:       integrations.NewOutsidePauseState(),
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			IsUsed:      func(m *models.Mock) bool { return localUsed[m.Name] },
			Fits:        func(*models.Mock) bool { return false },
			AnswerBytes: streamFallbackRespBody,
		}
		fb := integrations.OutsideReleasedFallback[*models.Mock]{
			Better: func(cand, best *models.Mock) bool {
				cu := localUsed[cand.Name] || mm.IsOutsidePoolUsed(cand.Name)
				bu := localUsed[best.Name] || mm.IsOutsidePoolUsed(best.Name)
				if cu != bu {
					return !cu
				}
				return cand.Name < best.Name
			},
			AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
				attempts++
				if dec.Mock == nil {
					return false
				}
				if !racedOnce && dec.Mock.Name == m1.Name {
					racedOnce = true
					// Concurrent caller wins fa1-01 in the store ONLY (not in localUsed).
					mm.MarkMockAsUsed(*m1)
					return false
				}
				localUsed[dec.Mock.Name] = true
				mm.MarkMockAsUsed(*dec.Mock)
				return true
			},
		}
		stream := func(add func(*models.Mock)) error {
			add(m1)
			add(m2)
			return nil
		}
		dec, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, false, req, fb, stream)
		if err != nil {
			t.Fatalf("FA1 race error: %v", err)
		}
		if dec.Action != integrations.OutsidePauseAsToday || dec.Mock == nil || dec.Mock.Name != m2.Name {
			t.Fatalf("FA1 store-marked race ended as (%v, %v), want AsToday %s (retry instead of miss)", dec.Action, dec.Mock, m2.Name)
		}
		if attempts != 2 {
			t.Fatalf("FA1 store-marked race expected 2 attempts, got %d", attempts)
		}

		// With nil req.IsUsed and both recordings already marked in the store,
		// a repeat must skip AdmitAndMark (even if AdmitAndMark returns false
		// for used mocks) and answer immediately in 1 walk.
		reqNilUsed := req
		reqNilUsed.IsUsed = nil
		repeatMarkCalls := 0
		fbStrict := integrations.OutsideReleasedFallback[*models.Mock]{
			Better: func(cand, best *models.Mock) bool { return cand.Name > best.Name },
			AdmitAndMark: func(integrations.OutsidePauseDecision[*models.Mock]) bool {
				repeatMarkCalls++
				return false
			},
		}
		decRep, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, false, reqNilUsed, fbStrict, stream)
		if err != nil {
			t.Fatalf("FA1 nil IsUsed repeat error: %v", err)
		}
		if decRep.Action != integrations.OutsidePauseAsToday || decRep.Mock == nil || decRep.Mock.Name != m2.Name {
			t.Fatalf("FA1 nil IsUsed repeat got (%v, %v), want AsToday %s", decRep.Action, decRep.Mock, m2.Name)
		}
		if repeatMarkCalls != 0 {
			t.Fatalf("FA1 nil IsUsed repeat called AdmitAndMark %d times, want 0", repeatMarkCalls)
		}
		t.Logf("STREAM_FALLBACK_FA1_OK attempts=%d winner=%s nilIsUsedRepeat=%s", attempts, dec.Mock.Name, decRep.Mock.Name)
	})

	t.Run("fa3_only_fit_belongs_to_another_login_still_serves_own_login", func(t *testing.T) {
		otherLoginFit := makeStreamFallbackWriteMock("other-fit", "k:fa3", "login-other", "db-1", "payload=fit", `{"gen":1}`, gap1Start.Add(1*time.Second))
		ownLoginRec := makeStreamFallbackWriteMock("own-rec", "k:fa3", "login-a", "db-1", "payload=other", `{"gen":2}`, gap1Start.Add(2*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, []*models.Mock{otherLoginFit, ownLoginRec}, models.BaseTime, gap1Start.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{otherLoginFit.Name, ownLoginRec.Name}, nil)
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("gap-1", []string{otherLoginFit.Name, ownLoginRec.Name})

		// Mark other-fit used so OutsidePauseCollector sees hasAnyFitInShape=true
		// (since req.Fits checks payload without login) and own-rec unused ->
		// returns OutsidePauseFallbackReleased. Because other-fit is ineligible
		// for login-a (anyFittingSeen==false), helper must serve own-rec.
		used := map[string]bool{otherLoginFit.Name: true}
		isUsed := func(m *models.Mock) bool { return used[m.Name] }
		req := integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    "k:fa3",
			Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			State:       integrations.NewOutsidePauseState(),
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			IsUsed:      isUsed,
			Fits:        func(m *models.Mock) bool { return m != nil && m.Name == otherLoginFit.Name },
			AnswerBytes: streamFallbackRespBody,
		}
		fb := integrations.OutsideReleasedFallback[*models.Mock]{
			Eligible: func(m *models.Mock) bool { return m.Spec.Metadata["sf_login"] == "login-a" },
			Better:   releasedFallbackBetter(isUsed),
			AdmitAndMark: func(dec integrations.OutsidePauseDecision[*models.Mock]) bool {
				if dec.Mock == nil {
					return false
				}
				used[dec.Mock.Name] = true
				return true
			},
		}
		dec, err := integrations.DecideOutsideChangedCallStreamWithFallback(
			mm, false, req, fb,
			func(add func(*models.Mock)) error {
				add(otherLoginFit)
				add(ownLoginRec)
				return nil
			},
		)
		if err != nil {
			t.Fatalf("FA3 error: %v", err)
		}
		if dec.Action != integrations.OutsidePauseFallbackReleased || dec.Mock == nil || dec.Mock.Name != ownLoginRec.Name {
			t.Fatalf("FA3 ineligible fit blocked released choice: got (%v, %v), want FallbackReleased %s",
				dec.Action, dec.Mock, ownLoginRec.Name)
		}
		t.Logf("STREAM_FALLBACK_FA3_OK winner=%s", dec.Mock.Name)
	})

	t.Run("fa2_fits_judged_once_and_zero_when_nil_or_inTestRefuse", func(t *testing.T) {
		m1 := makeStreamFallbackWriteMock("fa2-01", "k:fa2", "login-a", "db-1", "a=1", `{"v":1}`, gap1Start.Add(1*time.Second))
		m2 := makeStreamFallbackWriteMock("fa2-02", "k:fa2", "login-a", "db-1", "a=2", `{"v":2}`, gap1Start.Add(2*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, gap1Start.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{m1.Name, m2.Name}, nil)
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("gap-1", []string{m1.Name, m2.Name})

		stream := func(add func(*models.Mock)) error {
			add(m1)
			add(m2)
			return nil
		}

		// 1. Normal gap call: Fits must run at most once per candidate (<= 2, never 4).
		fitsCalls := 0
		req := integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    "k:fa2",
			Diffs:       []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			State:       integrations.NewOutsidePauseState(),
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			IsUsed:      func(*models.Mock) bool { return false },
			Fits:        func(m *models.Mock) bool { fitsCalls++; return m.Name == m1.Name },
			AnswerBytes: streamFallbackRespBody,
		}
		fb := integrations.OutsideReleasedFallback[*models.Mock]{
			Better: releasedFallbackBetter(req.IsUsed),
		}
		if _, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, false, req, fb, stream); err != nil {
			t.Fatalf("FA2 normal call: %v", err)
		}
		if fitsCalls > 2 {
			t.Fatalf("FA2 normal gap call evaluated Fits %d times for 2 candidates (want <= 2, judged once)", fitsCalls)
		}

		// 2. Equal call (len(Diffs) == 0 -> col == nil): Fits must run 0 times.
		fitsEqual := 0
		reqEq := req
		reqEq.Diffs = nil
		reqEq.Fits = func(*models.Mock) bool { fitsEqual++; return true }
		if _, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, false, reqEq, fb, stream); err != nil {
			t.Fatalf("FA2 equal call: %v", err)
		}
		if fitsEqual != 0 {
			t.Fatalf("FA2 equal call (col==nil) evaluated Fits %d times, want 0", fitsEqual)
		}

		// 3. Open test with VerdictDifferent (col.inTestRefuse == true): Fits must run 0 times.
		fitsRefuse := 0
		reqRef := req
		reqRef.Fits = func(*models.Mock) bool { fitsRefuse++; return true }
		decRef, err := integrations.DecideOutsideChangedCallStreamWithFallback(mm, true, reqRef, fb, stream)
		if err != nil {
			t.Fatalf("FA2 open-test refuse call: %v", err)
		}
		if decRef.Action != integrations.OutsidePauseRefuse {
			t.Fatalf("FA2 open-test VerdictDifferent got action=%v, want Refuse", decRef.Action)
		}
		if fitsRefuse != 0 {
			t.Fatalf("FA2 open-test inTestRefuse evaluated Fits %d times, want 0", fitsRefuse)
		}
		t.Logf("STREAM_FALLBACK_FA2_OK normalFits=%d equalFits=%d refuseFits=%d", fitsCalls, fitsEqual, fitsRefuse)
	})

	t.Run("equal_giant_6000_resident_open_test_held_and_async_memory_equals_disk", func(t *testing.T) {
		const totalRecs = 6000
		const heldIdx = 0
		const asyncIdx = totalRecs - 1
		heldName := fmt.Sprintf("eq6k-%05d", heldIdx)
		asyncName := fmt.Sprintf("eq6k-%05d", asyncIdx)
		deferVisName := "eq6k-00001"

		allMocks := make([]*models.Mock, 0, totalRecs)
		poolNames := make([]string, 0, totalRecs)
		var heldMock *models.Mock
		for i := 0; i < totalRecs; i++ {
			nm := fmt.Sprintf("eq6k-%05d", i)
			poolNames = append(poolNames, nm)
			// Identical request payload across all 6,000 recordings so
			// ExactPoolWindow admits the whole cohort as equalGiantEntries.
			mk := makeStreamFallbackWriteMock(
				nm, "k:eq-6000-open", "login-a", "db-1", "same-equal-payload", "OK",
				base.Add(time.Duration(i+1)*time.Millisecond),
			)
			if i == asyncIdx {
				mk.Spec.Async = &models.AsyncMeta{}
			}
			if i == heldIdx {
				cp := *mk
				cp.TestModeInfo.IsFiltered = true
				cp.TestModeInfo.Lifetime = models.LifetimePerTest
				heldMock = &cp
			}
			allMocks = append(allMocks, mk)
		}

		// Memory MockManager.
		memCopies := make([]*models.Mock, len(allMocks))
		for i, m := range allMocks {
			cp := *m
			memCopies[i] = &cp
		}
		mmMem := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmMem.Close)
		mmMem.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mmMem.SetMocksWithWindow([]*models.Mock{heldMock}, memCopies, models.BaseTime, gap1Start.Add(time.Hour))
		mmMem.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mmMem.ServeExactPool("gap-0", poolNames)
		mmMem.ServeExactTest("test-1", []*models.Mock{heldMock})

		// Disk / ExactPoolWindow MockManager with all 6,000 equal recordings resident.
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		for _, m := range allMocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 64<<20, poolNames, false, t1Start, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mmDisk := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmDisk.Close)
		mmDisk.SetExactPoolWindow(pw)
		mmDisk.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mmDisk.SetRecordedOfKind(disk.RangeKind)
		mmDisk.SetRecordingSource(disk.RangeKeys)
		mmDisk.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mmDisk.SetMocksWithWindow(nil, nil, models.BaseTime, gap1Start.Add(time.Hour))
		mmDisk.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mmDisk.ServeExactPool("gap-0", poolNames)

		// Admit equal giant cohort into memory (equalGiantEntries) in gap-0, then open test-1.
		if err := integrations.EnsureWindowCohort(mmDisk, models.GENERIC, "k:eq-6000-open"); err != nil {
			t.Fatal(err)
		}
		pw.mu.Lock()
		eqKey := pw.equalGiantKey
		eqLen := len(pw.equalGiantEntries)
		pw.mu.Unlock()
		if eqKey == "" || eqLen != totalRecs {
			t.Fatalf("precondition failed: expected resident equalGiantEntries=%d, got key=%q len=%d", totalRecs, eqKey, eqLen)
		}
		mmDisk.ServeExactTest("test-1", []*models.Mock{heldMock})

		// Collect memory visible outside-staged set for test-1.
		memSeen := make(map[string]struct{}, totalRecs)
		integrations.RangeResidentOutsideStaged(mmMem, models.GENERIC, func(mk *models.Mock) bool {
			if mk != nil && mk.Spec.Metadata["sf_key"] == "k:eq-6000-open" {
				memSeen[mk.Name] = struct{}{}
			}
			return true
		})
		if _, ok := memSeen[heldName]; ok {
			t.Fatalf("memory precondition failed: held mock %q should be hidden in open test", heldName)
		}
		if _, ok := memSeen[asyncName]; ok {
			t.Fatalf("memory precondition failed: async mock %q should be hidden in open test", asyncName)
		}
		if len(memSeen) != totalRecs-2 {
			t.Fatalf("memory precondition failed: got %d visible mocks, want %d", len(memSeen), totalRecs-2)
		}

		// 1. Primary residentEqEntries walk (StreamWindowOffHeapCohortStaged).
		diskPrimary := make(map[string]struct{}, totalRecs)
		if err := integrations.StreamWindowOffHeapCohortStaged(mmDisk, models.GENERIC, []string{"k:eq-6000-open"}, 256, func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				if mk != nil {
					diskPrimary[mk.Name] = struct{}{}
				}
			}
			return true
		}); err != nil {
			t.Fatalf("StreamWindowOffHeapCohortStaged: %v", err)
		}
		if _, leaked := diskPrimary[heldName]; leaked {
			t.Fatalf("residentEqEntries leaked held mock %q inside open test (memory hides it)", heldName)
		}
		if _, leaked := diskPrimary[asyncName]; leaked {
			t.Fatalf("residentEqEntries leaked async mock %q inside open test (memory hides it)", asyncName)
		}
		if len(diskPrimary) != len(memSeen) {
			t.Fatalf("residentEqEntries count mismatch: disk=%d mem=%d", len(diskPrimary), len(memSeen))
		}

		// 2. Partitioned walk exercising streamOffHeapCohortIdxs resNames for
		//    deferred resident entries (deferring held, async, and 1 visible mock).
		deferredGot := make(map[string]struct{})
		if err := mmDisk.StreamWindowOffHeapCohortPartitioned(
			models.GENERIC, []string{"k:eq-6000-open"}, 256,
			func(name string) bool {
				return name == heldName || name == asyncName || name == deferVisName
			},
			func(chunk []*models.Mock) bool { return true },
			nil,
			func(chunk []*models.Mock) bool {
				for _, mk := range chunk {
					if mk != nil {
						deferredGot[mk.Name] = struct{}{}
					}
				}
				return true
			},
		); err != nil {
			t.Fatalf("StreamWindowOffHeapCohortPartitioned: %v", err)
		}
		if _, leaked := deferredGot[heldName]; leaked {
			t.Fatalf("streamOffHeapCohortIdxs resNames leaked held mock %q inside open test", heldName)
		}
		if _, leaked := deferredGot[asyncName]; leaked {
			t.Fatalf("streamOffHeapCohortIdxs resNames leaked async mock %q inside open test", asyncName)
		}
		if _, ok := deferredGot[deferVisName]; !ok {
			t.Fatalf("streamOffHeapCohortIdxs resNames missed visible mock %q", deferVisName)
		}
		t.Logf("STREAM_FALLBACK_EQ6000_OPEN_OK mem=%d diskPrimary=%d deferredVis=%d heldLeaked=0 asyncLeaked=0",
			len(memSeen), len(diskPrimary), len(deferredGot))
	})
}
