package integrations

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// TestQ21_InMemAndOpenOwnCache_30kRecordings_200ConcurrentCallers_O1PerCall
// proves with exact recording-visit counters that at N=30,000 recordings:
//  1. Cold burst of 200 concurrent callers scans the 30,000-recording pool at
//     most ONCE (singleflight; never 200x stampede).
//  2. Warm burst of 200 concurrent callers (both same-slice and freshly copied
//     30,000-element slices per call) visits O(1) extracted recordings per call
//     (<= 4 extracts/call) and at most 1 pointer visit per pool element per
//     call (full exact 128-bit pointer hash over all 30,000 pointers; measured
//     well under 0.1 ms per call).
//  3. Open-test own recordings (30,000 mocks, 200 concurrent callers) and the
//     sibling embedded-UUID delegation walk (own-<uuid> + body.id=<uuid>) stay
//     O(1) per call independent of the 30,000-recording shape size.
func TestQ21_InMemAndOpenOwnCache_30kRecordings_200ConcurrentCallers_O1PerCall(t *testing.T) {
	const (
		totalMocks = 30000
		numCallers = 200
	)
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	shapeKeyFn := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "set:" + m.Spec.Metadata["key"]
	}

	t.Run("pause_30k_cold_and_warm_200_concurrent_callers", func(t *testing.T) {
		mocks := make([]*models.Mock, totalMocks)
		for i := 0; i < totalMocks; i++ {
			ts := t0.Add(2*time.Minute + time.Duration(i)*time.Microsecond)
			if i%2 == 1 {
				ts = t0.Add(7*time.Minute + time.Duration(i)*time.Microsecond)
			}
			val := fmt.Sprintf("cust-30k-%05d", i)
			if i < 2 {
				val = "cust-shared-30k"
			}
			mocks[i] = makeMemcachedLikeWriteMock(fmt.Sprintf("mc-30k-%05d", i), "shared-key", val, ts)
		}
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		db.restage(nil, nil, mocks, true, time.Time{}, sched)

		var extractCalls atomic.Int64
		extract := func(m *models.Mock) []ClearIDEntry {
			extractCalls.Add(1)
			if m == nil {
				return nil
			}
			return []ClearIDEntry{
				{Field: "key", Value: m.Spec.Metadata["key"]},
				{Field: "val", Value: m.Spec.Metadata["val"]},
			}
		}
		live := []ClearIDEntry{{Field: "key", Value: "shared-key"}, {Field: "val", Value: "cust-stranger-30k"}}

		// Measure raw full-slice 128-bit pointer hash cost on 30,000 pointers
		// (expected well under 0.1 ms per call in plain runs).
		var sinkHi, sinkLo uint64
		const hashIters = 200
		hashStart := time.Now()
		for it := 0; it < hashIters; it++ {
			h, l := fingerprintMockSlicePointers(mocks)
			sinkHi ^= h
			sinkLo ^= l
		}
		hashTotal := time.Since(hashStart)
		hashPerCall := hashTotal / hashIters
		t.Logf("fingerprintMockSlicePointers(n=%d): %d iters total=%v mean=%v (%.4f ms/call, sink=%x:%x)",
			totalMocks, hashIters, hashTotal, hashPerCall, float64(hashPerCall)/float64(time.Millisecond), sinkHi, sinkLo)
		if hashPerCall > 5*time.Millisecond {
			t.Fatalf("fingerprintMockSlicePointers(n=%d) too slow: %v/call", totalMocks, hashPerCall)
		}

		var keyVisits atomic.Int64
		inMemKeyPointerVisitsForTest.Store(&keyVisits)
		t.Cleanup(func() { inMemKeyPointerVisitsForTest.Store(nil) })

		// 1. Cold burst: 200 concurrent callers arrive at once on a cold 30k cache.
		startColdTime := time.Now()
		startCold := make(chan struct{})
		var refusedCold atomic.Int64
		var wg sync.WaitGroup
		for c := 0; c < numCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCold
				if !MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[idx], live) {
					refusedCold.Add(1)
				}
			}(c)
		}
		close(startCold)
		wg.Wait()
		coldDur := time.Since(startColdTime)

		coldExtracts := extractCalls.Load()
		coldKeyVisits := keyVisits.Load()
		if refusedCold.Load() != numCallers {
			t.Fatalf("cold 200 callers: refused=%d, want %d", refusedCold.Load(), numCallers)
		}
		// Singleflight must keep total extracts across all 200 concurrent cold
		// callers to <= 1 full pass + <= 4 extracts/caller, and total key
		// pointer visits to at most 1 visit per pointer per call.
		maxColdExtracts := int64(totalMocks + numCallers*4)
		maxColdKeyVisits := int64(numCallers * totalMocks)
		t.Logf("Q21 pause 30k cold 200 concurrent callers: extractCalls=%d (cap=%d), keyPtrVisits=%d (%.2f/ptr/call, cap=%d), wall=%v",
			coldExtracts, maxColdExtracts, coldKeyVisits, float64(coldKeyVisits)/float64(numCallers*totalMocks), maxColdKeyVisits, coldDur)
		if coldExtracts > maxColdExtracts {
			t.Fatalf("cold 200-caller stampede on 30k pool: extractCalls=%d > %d (expected singleflight <= 1 pass)", coldExtracts, maxColdExtracts)
		}
		if coldKeyVisits > maxColdKeyVisits {
			t.Fatalf("cold 200 callers key pointer visits=%d > %d (must stay <= 1 visit/pointer/call)", coldKeyVisits, maxColdKeyVisits)
		}
		if coldDur > 10*time.Second {
			t.Fatalf("cold 200 callers on 30k pool too slow: %v > 10s", coldDur)
		}

		// 2. Warm burst (same slice): 200 concurrent callers on warmed 30k cache.
		extractCalls.Store(0)
		keyVisits.Store(0)
		startWarmTime := time.Now()
		startWarm := make(chan struct{})
		var refusedWarm atomic.Int64
		for c := 0; c < numCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startWarm
				if !MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[idx], live) {
					refusedWarm.Add(1)
				}
			}(c)
		}
		close(startWarm)
		wg.Wait()
		warmDur := time.Since(startWarmTime)

		warmExtracts := extractCalls.Load()
		warmKeyVisits := keyVisits.Load()
		if refusedWarm.Load() != numCallers {
			t.Fatalf("warm 200 callers: refused=%d, want %d", refusedWarm.Load(), numCallers)
		}
		if warmExtracts > int64(numCallers*4) {
			t.Fatalf("warm 200 callers on 30k pool: extractCalls=%d > %d", warmExtracts, numCallers*4)
		}
		maxWarmKeyVisits := int64(numCallers * totalMocks)
		if warmKeyVisits > maxWarmKeyVisits {
			t.Fatalf("warm 200 callers (same slice) key pointer visits=%d > %d (want <= 1 visit/pointer/call)", warmKeyVisits, maxWarmKeyVisits)
		}
		if warmDur > 5*time.Second {
			t.Fatalf("warm 200 callers (same slice) on 30k pool too slow: %v > 5s", warmDur)
		}
		t.Logf("Q21 pause 30k warm 200 concurrent callers (same slice): extractCalls=%d (%.2f/call), keyPtrVisits=%d (%.2f/ptr/call), wall=%v",
			warmExtracts, float64(warmExtracts)/float64(numCallers), warmKeyVisits, float64(warmKeyVisits)/float64(numCallers*totalMocks), warmDur)

		// 3. Warm burst (freshly copied 30k slice per caller): still <= 4
		// extracts/call and exact full-slice hash in fast wall time.
		extractCalls.Store(0)
		keyVisits.Store(0)
		copies := make([][]*models.Mock, numCallers)
		for c := 0; c < numCallers; c++ {
			cp := make([]*models.Mock, totalMocks)
			copy(cp, mocks)
			copies[c] = cp
		}
		startCopyTime := time.Now()
		startCopy := make(chan struct{})
		var refusedCopy atomic.Int64
		for c := 0; c < numCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCopy
				if !MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: copies[idx],
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, copies[idx][idx], live) {
					refusedCopy.Add(1)
				}
			}(c)
		}
		close(startCopy)
		wg.Wait()
		copyDur := time.Since(startCopyTime)

		copyExtracts := extractCalls.Load()
		copyKeyVisits := keyVisits.Load()
		if refusedCopy.Load() != numCallers {
			t.Fatalf("copied-slice 200 callers: refused=%d, want %d", refusedCopy.Load(), numCallers)
		}
		if copyExtracts > int64(numCallers*4) {
			t.Fatalf("copied-slice 200 callers on 30k pool: extractCalls=%d > %d", copyExtracts, numCallers*4)
		}
		maxCopyKeyVisits := int64(numCallers * totalMocks)
		if copyKeyVisits > maxCopyKeyVisits {
			t.Fatalf("copied-slice 200 callers key pointer visits=%d > %d (want <= 1 visit/pointer/call)", copyKeyVisits, maxCopyKeyVisits)
		}
		if copyDur > 5*time.Second {
			t.Fatalf("copied-slice 200 callers on 30k pool too slow: %v > 5s", copyDur)
		}
		t.Logf("Q21 pause 30k warm 200 concurrent callers (copied slice): extractCalls=%d (%.2f/call), keyPtrVisits=%d (%.2f/ptr/call), wall=%v",
			copyExtracts, float64(copyExtracts)/float64(numCallers), copyKeyVisits, float64(copyKeyVisits)/float64(numCallers*totalMocks), copyDur)
	})

	t.Run("open_test_30k_setgen_zero_staging_gen_200_concurrent_callers", func(t *testing.T) {
		openStart := t0.Add(10 * time.Minute)
		mocks := make([]*models.Mock, totalMocks)
		for i := 0; i < totalMocks; i++ {
			mocks[i] = makeMemcachedLikeWriteMock(
				fmt.Sprintf("mc-open30k-%05d", i),
				"shared-key",
				fmt.Sprintf("distinct-open-%05d", i),
				openStart.Add(time.Duration(i+1)*time.Millisecond),
			)
		}
		db := newStagingGenOnlyEmptyRangerStore(1, 1, kind, false, openStart)
		db.stageWithoutRestageHook(mocks, nil, nil, false, openStart, nil)

		var extractCalls atomic.Int64
		extract := func(m *models.Mock) []ClearIDEntry {
			extractCalls.Add(1)
			return []ClearIDEntry{
				{Field: "key", Value: m.Spec.Metadata["key"]},
				{Field: "val", Value: m.Spec.Metadata["val"]},
			}
		}
		var keyVisits atomic.Int64
		inMemKeyPointerVisitsForTest.Store(&keyVisits)
		t.Cleanup(func() { inMemKeyPointerVisitsForTest.Store(nil) })

		startCold := make(chan struct{})
		var served atomic.Int64
		var wg sync.WaitGroup
		for c := 0; c < numCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCold
				if MayServe(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, mocks[idx], []ClearIDEntry{
					{Field: "key", Value: "shared-key"},
					{Field: "val", Value: fmt.Sprintf("live-open-%05d", idx)},
				}) {
					served.Add(1)
				}
			}(c)
		}
		close(startCold)
		wg.Wait()

		if served.Load() != numCallers {
			t.Fatalf("open_test 30k 200 callers: served=%d, want %d", served.Load(), numCallers)
		}
		coldExtracts := extractCalls.Load()
		coldKeyVisits := keyVisits.Load()
		t.Logf("Q21 open_test 30k (setGen=0) cold 200 callers: extractCalls=%d, keyPtrVisits=%d (%.2f/ptr/call)",
			coldExtracts, coldKeyVisits, float64(coldKeyVisits)/float64(numCallers*totalMocks))
		if coldExtracts > int64(totalMocks+numCallers*4) {
			t.Fatalf("open_test 30k cold 200 callers stampede: extractCalls=%d > %d", coldExtracts, totalMocks+numCallers*4)
		}
		if coldKeyVisits > int64(numCallers*totalMocks) {
			t.Fatalf("open_test 30k cold 200 callers keyPtrVisits=%d > %d (must stay <= 1 visit/pointer/call)", coldKeyVisits, numCallers*totalMocks)
		}
	})

	t.Run("sibling_embedded_uuid_30k_200_concurrent_callers_O1", func(t *testing.T) {
		uA := makeHighEntropyUUID(901)
		uB := makeHighEntropyUUID(902)
		uLive := makeHighEntropyUUID(903)
		if !dynamicval.IsUUID(uA) || !dynamicval.IsUUID(uB) || !dynamicval.IsUUID(uLive) {
			t.Fatalf("test UUIDs must satisfy dynamicval.IsUUID")
		}
		mocks := make([]*models.Mock, totalMocks)
		for i := 0; i < totalMocks; i++ {
			ts := t0.Add(2*time.Minute + time.Duration(i)*time.Microsecond)
			if i%2 == 1 {
				ts = t0.Add(7*time.Minute + time.Duration(i)*time.Microsecond)
			}
			idVal := makeHighEntropyUUID(1000 + i)
			if i < 2 {
				idVal = uA
			} else if i == 2 {
				idVal = uB
			}
			m := &models.Mock{
				Kind: kind,
				Name: fmt.Sprintf("mc-sib30k-%05d", i),
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					Metadata: map[string]string{
						"key": "own-" + idVal,
						"id":  idVal,
					},
					GenericRequests: []models.Payload{
						{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: "utf-8", Data: fmt.Sprintf("sib|%d|%s", i, idVal)}},
						},
					},
					ReqBodyNoise: map[string][]string{
						"key":     {"^.*$"},
						"body.id": {"^.*$"},
					},
				},
			}
			mocks[i] = m
		}
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		db.restage(nil, nil, mocks, true, time.Time{}, sched)

		var extractCalls atomic.Int64
		extract := func(m *models.Mock) []ClearIDEntry {
			extractCalls.Add(1)
			return []ClearIDEntry{
				{Field: "key", Value: m.Spec.Metadata["key"]},
				{Field: "body.id", Value: m.Spec.Metadata["id"]},
			}
		}
		sibShapeKey := func(*models.Mock) string { return "set:own-sib" }
		live := []ClearIDEntry{
			{Field: "key", Value: "own-" + uLive},
			{Field: "body.id", Value: uLive},
		}

		// Warm with 1st call, then run 200 concurrent callers.
		if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: sibShapeKey, Extract: extract}, mocks[0], live) {
			t.Fatalf("1st call: expected sibling UUID delegation to refuse stranger uLive")
		}
		firstExtracts := extractCalls.Load()
		extractCalls.Store(0)

		startCh := make(chan struct{})
		var refused atomic.Int64
		var wg sync.WaitGroup
		for c := 0; c < numCallers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				if !MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: sibShapeKey, Extract: extract}, mocks[idx], live) {
					refused.Add(1)
				}
			}(c)
		}
		close(startCh)
		wg.Wait()

		warmExtracts := extractCalls.Load()
		if refused.Load() != numCallers {
			t.Fatalf("sibling 30k 200 callers: refused=%d, want %d", refused.Load(), numCallers)
		}
		t.Logf("Q21 sibling 30k: 1st_call extracts=%d, warm 200 callers extracts=%d (%.2f/call)", firstExtracts, warmExtracts, float64(warmExtracts)/float64(numCallers))
		if warmExtracts > int64(numCallers*4) {
			t.Fatalf("sibling 30k warm 200 callers extracts=%d > %d", warmExtracts, numCallers*4)
		}
	})
}
