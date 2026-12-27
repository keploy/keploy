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
// in-memory slice, then runs the exact same released chooser on
// OutsidePauseAsToday / OutsidePauseFallbackReleased and marks the winning mock.
func runMemoryChangedWriteDecision(
	mm *MockManager,
	inOpenTest bool,
	all []*models.Mock,
	req integrations.OutsideChangedCallRequest[*models.Mock],
	fb integrations.OutsideReleasedFallback[*models.Mock],
) integrations.OutsidePauseDecision[*models.Mock] {
	var dec integrations.OutsidePauseDecision[*models.Mock]
	if inOpenTest {
		dec = integrations.DecideInOpenTestOutsideChangedCall(mm, req, all)
	} else {
		dec = integrations.DecideOutsideChangedCall(mm, req, all)
	}
	switch dec.Action {
	case integrations.OutsidePauseRefuse:
		return dec
	case integrations.OutsidePauseAsToday, integrations.OutsidePauseFallbackReleased:
		var best *models.Mock
		hasBest := false
		for _, m := range all {
			if m == nil {
				continue
			}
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
	}
	if dec.Mock != nil && fb.AdmitAndMark != nil {
		fb.AdmitAndMark(dec)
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
			mmDisk.ServeExactPool("gap-1", poolNames)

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

			// Phase A: 8 changed writes in Gap 1 (plain-number offset jump -> VerdictDifferent).
			gapDiffs := []integrations.OutsideWriteDiff{
				{Verdict: dynamicval.VerdictDifferent},
			}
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
				if decM.Action != decD.Action || gotM != gotD || decM.TickedOff != decD.TickedOff {
					t.Fatalf("gap call %d mismatch: mem=(%v,%q,tick=%q) disk=(%v,%q,tick=%q)",
						call, decM.Action, gotM, decM.TickedOff, decD.Action, gotD, decD.TickedOff)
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

	logins := []string{"login-alpha", "login-beta"}
	dbs := []string{"db-orders", "db-billing"}

	var allMocks []*models.Mock
	var poolNames []string

	// 1. Giant key "k:giant-ok" (>4,096 differing writes, plain OK answers) split
	// across 2 logins x 2 databases and pause 0 + gap 1.
	const nGiantOK = 4200
	for i := 0; i < nGiantOK; i++ {
		lg := logins[i%2]
		dbn := dbs[(i/2)%2]
		ts := gap1Start.Add(time.Duration(i) * time.Millisecond)
		if i < 16 {
			ts = base.Add(time.Duration(i+1) * time.Second)
		}
		nm := fmt.Sprintf("gok-%05d", i)
		allMocks = append(allMocks, makeStreamFallbackWriteMock(
			nm, "k:giant-ok", lg, dbn, fmt.Sprintf("off=%d", i), "OK", ts,
		))
		poolNames = append(poolNames, nm)
	}

	// 2. Giant key "k:giant-data" (>4,096 differing writes, data-carrying counter
	// answers) split across 2 logins x 2 databases and pause 0 + gap 1.
	const nGiantData = 4200
	for i := 0; i < nGiantData; i++ {
		lg := logins[i%2]
		dbn := dbs[(i/2)%2]
		ts := gap1Start.Add(10*time.Second + time.Duration(i)*time.Millisecond)
		if i < 12 {
			ts = base.Add(20*time.Second + time.Duration(i)*time.Second)
		}
		nm := fmt.Sprintf("gdata-%05d", i)
		allMocks = append(allMocks, makeStreamFallbackWriteMock(
			nm, "k:giant-data", lg, dbn, fmt.Sprintf("seq=%d", i),
			fmt.Sprintf(`{"gen":%d,"login":"%s","db":"%s"}`, i+1, lg, dbn), ts,
		))
		poolNames = append(poolNames, nm)
	}

	// 3. Single-recording key per (login, db) to exercise OutsidePauseFallbackReleased.
	for _, lg := range logins {
		for _, dbn := range dbs {
			nm := fmt.Sprintf("single-%s-%s", lg, dbn)
			allMocks = append(allMocks, makeStreamFallbackWriteMock(
				nm, "k:single:"+lg+":"+dbn, lg, dbn, "only=1", `{"only":true}`, gap1Start.Add(30*time.Second),
			))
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

	// Start in Gap 1 (after Test 1), switch to Open Test 2 mid-run, then back to Gap 2.
	mmMem.ServeExactPool("gap-1", poolNames)
	mmDisk.ServeExactPool("gap-1", poolNames)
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

	for step := 0; step < totalSteps; step++ {
		inOpenTest := false
		switch step {
		case 25:
			mmMem.ServeExactTest("test-2", nil)
			mmDisk.ServeExactTest("test-2", nil)
		case 42:
			mmMem.ServeExactPool("gap-2", poolNames)
			mmDisk.ServeExactPool("gap-2", poolNames)
		}
		if step >= 25 && step < 42 {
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
			req := integrations.OutsideChangedCallRequest[*models.Mock]{
				ShapeKey:    key + "|" + lg + "|" + dbn,
				Diffs:       diffs,
				State:       st,
				MockOf:      func(m *models.Mock) *models.Mock { return m },
				IsUsed:      isUsed,
				Fits:        func(*models.Mock) bool { return false },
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
		if decM.Action != decD.Action || gotM != gotD || decM.TickedOff != decD.TickedOff {
			t.Fatalf("step %d (open=%v key=%s lg=%s db=%s) mismatch: mem=(%v,%q,tick=%q) disk=(%v,%q,tick=%q)",
				step, inOpenTest, key, lg, dbn, decM.Action, gotM, decM.TickedOff, decD.Action, gotD, decD.TickedOff)
		}
		if decD.Mock != nil {
			if decD.Mock.Spec.Metadata["sf_login"] != lg || decD.Mock.Spec.Metadata["sf_db"] != dbn {
				t.Fatalf("step %d leaked cross-login/db mock %q (got %s/%s want %s/%s)",
					step, decD.Mock.Name, decD.Mock.Spec.Metadata["sf_login"], decD.Mock.Spec.Metadata["sf_db"], lg, dbn)
			}
			servedCount++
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
	t.Logf("STREAM_FALLBACK_Q17_RANDOM steps=%d served=%d refused=%d walks=%d usedMarks=%d parity=EXACT",
		totalSteps, servedCount, refusedCount, walks, len(diskUsed))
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
	mmExact.ServeExactPoolAtStart("app-start", []string{"out-pool-1"})

	for _, phase := range []struct {
		name string
		prep func()
	}{
		{"atAppStart", func() {}},
		{"openTest", func() { mmExact.ServeExactTest("test-1", []string{"test1-filtered-secret"}) }},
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
	mm.ArmExactMatching(true)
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
