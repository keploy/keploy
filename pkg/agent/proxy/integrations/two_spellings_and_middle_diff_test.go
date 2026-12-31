package integrations

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestTwoSpellings_DroppedTrivialFieldDoesNotInheritAliasSummary proves that
// dropping trivial summaries in finalizeWholeShapeSummaryIndex never causes a
// trivial field to inherit a distinct repeating field's summary through
// normalizedLearnedFieldNames (gRPC body.1 vs 1, mirror direction, prefixed
// raw IDs, HTTP body.body.id vs body.id, and random compact-vs-full parity).
func TestTwoSpellings_DroppedTrivialFieldDoesNotInheritAliasSummary(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		{TestCase: "test-3", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	})
	pause1TS := t0.Add(2 * time.Minute)
	pause2TS := t0.Add(7 * time.Minute)
	pause3TS := t0.Add(12 * time.Minute)

	mkPairMock := func(name string, kind models.Kind, ts time.Time, f1, v1, f2, v2 string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: kind,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata: map[string]string{
					"f1": f1, "v1": v1,
					"f2": f2, "v2": v2,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}
	extractPair := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		return []ClearIDEntry{
			{Field: m.Spec.Metadata["f1"], Value: m.Spec.Metadata["v1"]},
			{Field: m.Spec.Metadata["f2"], Value: m.Spec.Metadata["v2"]},
		}
	}
	shapeKeyConst := func(*models.Mock) string { return "Reserve" }

	t.Run("grpc_reserve_body1_uuid_and_nested1_customer_three_pauses", func(t *testing.T) {
		// Reserve{request_id = 1 (body.1), customer = 2 { id = 1 (1) }} across
		// three pauses: body.1 holds unique app-made UUIDs (trivial), nested 1
		// holds repeating customer IDs (pauseShouldRefuse=true).
		m1 := mkPairMock("p1-a", models.GRPC_EXPORT, pause1TS,
			"body.1", "11111111-1111-4111-8111-111111111111", "1", "C-100234")
		m2 := mkPairMock("p2-a", models.GRPC_EXPORT, pause2TS,
			"body.1", "22222222-2222-4222-8222-222222222222", "1", "C-100234")
		m3 := mkPairMock("p2-b", models.GRPC_EXPORT, pause2TS.Add(time.Second),
			"body.1", "33333333-3333-4333-8333-333333333333", "1", "C-100777")
		m4 := mkPairMock("p3-a", models.GRPC_EXPORT, pause3TS,
			"body.1", "44444444-4444-4444-8444-444444444444", "1", "C-100777")
		all := []*models.Mock{m1, m2, m3, m4}

		db := newWholeSetMemTestStore(1, true, time.Time{})
		db.setAll(all, nil, nil, all, true, time.Time{}, sched)

		// Live between tests: brand-new UUID in body.1, same customer C-100234 in 1.
		liveSameCust := []ClearIDEntry{
			{Field: "body.1", Value: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
			{Field: "1", Value: "C-100234"},
		}
		if !MayServe(MayServeConfig{
			DB: db, Kind: models.GRPC_EXPORT, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveSameCust) {
			t.Fatalf("new app-made UUID in body.1 with unchanged nested customer 1=C-100234 MUST be served, got refused")
		}

		// Stranger customer in nested field 1 MUST still be refused.
		liveOtherCust := []ClearIDEntry{
			{Field: "body.1", Value: "11111111-1111-4111-8111-111111111111"},
			{Field: "1", Value: "C-999999"},
		}
		if MayServe(MayServeConfig{
			DB: db, Kind: models.GRPC_EXPORT, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveOtherCust) {
			t.Fatalf("different customer in repeating nested field 1 MUST be refused, got served")
		}
	})

	t.Run("grpc_mirror_body1_customer_and_nested1_uuid_three_pauses", func(t *testing.T) {
		m1 := mkPairMock("p1-a", models.GRPC_EXPORT, pause1TS,
			"body.1", "C-100234", "1", "11111111-1111-4111-8111-111111111111")
		m2 := mkPairMock("p2-a", models.GRPC_EXPORT, pause2TS,
			"body.1", "C-100234", "1", "22222222-2222-4222-8222-222222222222")
		m3 := mkPairMock("p2-b", models.GRPC_EXPORT, pause2TS.Add(time.Second),
			"body.1", "C-100777", "1", "33333333-3333-4333-8333-333333333333")
		m4 := mkPairMock("p3-a", models.GRPC_EXPORT, pause3TS,
			"body.1", "C-100777", "1", "44444444-4444-4444-8444-444444444444")
		all := []*models.Mock{m1, m2, m3, m4}

		db := newWholeSetMemTestStore(2, true, time.Time{})
		db.setAll(all, nil, nil, all, true, time.Time{}, sched)

		liveSameCust := []ClearIDEntry{
			{Field: "body.1", Value: "C-100234"},
			{Field: "1", Value: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"},
		}
		if !MayServe(MayServeConfig{
			DB: db, Kind: models.GRPC_EXPORT, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveSameCust) {
			t.Fatalf("mirror: new app-made UUID in nested 1 with unchanged body.1=C-100234 MUST be served, got refused")
		}
		liveOtherCust := []ClearIDEntry{
			{Field: "body.1", Value: "C-999999"},
			{Field: "1", Value: "11111111-1111-4111-8111-111111111111"},
		}
		if MayServe(MayServeConfig{
			DB: db, Kind: models.GRPC_EXPORT, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveOtherCust) {
			t.Fatalf("mirror: different customer in repeating body.1 MUST be refused, got served")
		}
	})

	t.Run("grpc_prefixed_raw_body1_and_nested1", func(t *testing.T) {
		m1 := mkPairMock("p1-a", models.GRPC_EXPORT, pause1TS,
			"body.1", "req-11111111-1111-4111-8111-111111111111", "1", "cust-100234")
		m2 := mkPairMock("p2-a", models.GRPC_EXPORT, pause2TS,
			"body.1", "req-22222222-2222-4222-8222-222222222222", "1", "cust-100234")
		m3 := mkPairMock("p2-b", models.GRPC_EXPORT, pause2TS.Add(time.Second),
			"body.1", "req-33333333-3333-4333-8333-333333333333", "1", "cust-100777")
		all := []*models.Mock{m1, m2, m3}

		db := newWholeSetMemTestStore(3, true, time.Time{})
		db.setAll(all, nil, nil, all, true, time.Time{}, sched)

		liveSameCust := []ClearIDEntry{
			{Field: "body.1", Value: "req-cccccccc-cccc-4ccc-8ccc-cccccccccccc"},
			{Field: "1", Value: "cust-100234"},
		}
		if !MayServe(MayServeConfig{
			DB: db, Kind: models.GRPC_EXPORT, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveSameCust) {
			t.Fatalf("prefixed req-<uuid> in body.1 with unchanged nested 1=cust-100234 MUST be served, got refused")
		}
		liveOtherCust := []ClearIDEntry{
			{Field: "body.1", Value: "req-11111111-1111-4111-8111-111111111111"},
			{Field: "1", Value: "cust-999999"},
		}
		if MayServe(MayServeConfig{
			DB: db, Kind: models.GRPC_EXPORT, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveOtherCust) {
			t.Fatalf("prefixed customer change in repeating nested 1 MUST be refused, got served")
		}
	})

	t.Run("http_body_body_id_vs_body_id", func(t *testing.T) {
		m1 := mkPairMock("p1-a", models.HTTP, pause1TS,
			"body.body.id", "11111111-1111-4111-8111-111111111111", "body.id", "C-100234")
		m2 := mkPairMock("p2-a", models.HTTP, pause2TS,
			"body.body.id", "22222222-2222-4222-8222-222222222222", "body.id", "C-100234")
		m3 := mkPairMock("p2-b", models.HTTP, pause2TS.Add(time.Second),
			"body.body.id", "33333333-3333-4333-8333-333333333333", "body.id", "C-100777")
		all := []*models.Mock{m1, m2, m3}

		db := newWholeSetMemTestStore(4, true, time.Time{})
		db.setAll(all, nil, nil, all, true, time.Time{}, sched)

		liveSameCust := []ClearIDEntry{
			{Field: "body.body.id", Value: "dddddddd-dddd-4ddd-8ddd-dddddddddddd"},
			{Field: "body.id", Value: "C-100234"},
		}
		if !MayServe(MayServeConfig{
			DB: db, Kind: models.HTTP, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveSameCust) {
			t.Fatalf("HTTP body.body.id new UUID with unchanged body.id=C-100234 MUST be served, got refused")
		}
		liveOtherCust := []ClearIDEntry{
			{Field: "body.body.id", Value: "11111111-1111-4111-8111-111111111111"},
			{Field: "body.id", Value: "C-999999"},
		}
		if MayServe(MayServeConfig{
			DB: db, Kind: models.HTTP, ShapeKey: shapeKeyConst, Extract: extractPair,
		}, m1, liveOtherCust) {
			t.Fatalf("HTTP different customer in repeating body.id MUST be refused, got served")
		}
	})

	t.Run("random_compact_vs_drop_nothing_parity_with_both_spellings", func(t *testing.T) {
		rng := rand.New(rand.NewSource(2026123001))
		fieldPairs := [][2]string{
			{"body.1", "1"},
			{"1", "body.1"},
			{"body.body.id", "body.id"},
			{"body.items[].id", "items.id"},
		}
		custVals := []string{"C-1001", "C-1002", "C-1003"}

		for round := 0; round < 30; round++ {
			pair := fieldPairs[round%len(fieldPairs)]
			fA, fB := pair[0], pair[1]
			builders := map[maskedValueHash]map[string]*maskedFieldRepeatTracker{}
			sh := hashMaskedFieldValue("Reserve")
			builders[sh] = map[string]*maskedFieldRepeatTracker{}

			for i := 0; i < 6; i++ {
				ts := pause1TS.Add(time.Duration(i) * time.Second)
				if i >= 2 && i < 4 {
					ts = pause2TS.Add(time.Duration(i) * time.Second)
				} else if i >= 4 {
					ts = pause3TS.Add(time.Duration(i) * time.Second)
				}
				// Make fA unique UUIDs and fB repeating customer IDs (or vice versa).
				vA := fmt.Sprintf("10000000-0000-4000-8000-%012d", round*100+i)
				vB := custVals[rng.Intn(len(custVals))]
				if round%2 == 1 {
					vA, vB = vB, vA
				}
				m := mkPairMock(fmt.Sprintf("r%d-m%d", round, i), models.GRPC_EXPORT, ts, fA, vA, fB, vB)
				for _, e := range extractPair(m) {
					tr := builders[sh][e.Field]
					if tr == nil {
						tr = &maskedFieldRepeatTracker{}
						builders[sh][e.Field] = tr
					}
					k := hashMaskedFieldValue(e.Value)
					tr.observeWithOwnerAndDedup(k, false, "", false)
					tr.observeEarliestTime(k, ts, false, false)
					if pauseIdx, okP := RecordingPauseIndex(sched, m); okP {
						tr.observeBucket(int64(pauseIdx), k, false, false, false, maskedValueHash{}, false)
					}
				}
			}

			// Build compact index vs reference drop-nothing index.
			compactIdx := finalizeWholeShapeSummaryIndex(builders, nil)
			var fullEntries []compactFieldSummaryEntry
			for field, tr := range builders[sh] {
				fullEntries = append(fullEntries, compactFieldSummaryEntry{
					shapeHash: sh,
					fieldHash: hashMaskedFieldValue(field),
					sum:       tr.summary(),
				})
			}
			fullIdx := finalizeWholeShapeSummaryIndex(map[maskedValueHash]map[string]*maskedFieldRepeatTracker{}, nil)
			fullIdx.knownShapes = []maskedValueHash{sh}
			fullIdx.nonTrivial = fullEntries
			for i := 1; i < len(fullIdx.nonTrivial); i++ {
				for j := i; j > 0 && maskedValueHashLess(fullIdx.nonTrivial[j].fieldHash, fullIdx.nonTrivial[j-1].fieldHash); j-- {
					fullIdx.nonTrivial[j], fullIdx.nonTrivial[j-1] = fullIdx.nonTrivial[j-1], fullIdx.nonTrivial[j]
				}
			}

			compactView, okC := compactIdx.lookup("Reserve")
			fullView, okF := fullIdx.lookup("Reserve")
			if !okC || !okF {
				t.Fatalf("round %d missing shape view", round)
			}
			for _, qField := range []string{fA, fB} {
				sC, _ := lookupFieldSummaryNormalized(compactView, qField)
				sF, _ := lookupFieldSummaryNormalized(fullView, qField)
				if sC.pauseShouldRefuse != sF.pauseShouldRefuse || sC.shouldRefuse() != sF.shouldRefuse() {
					t.Fatalf("round %d field %q (%s vs %s): compact(pauseRefuse=%v refuse=%v) != full(pauseRefuse=%v refuse=%v)",
						round, qField, fA, fB, sC.pauseShouldRefuse, sC.shouldRefuse(), sF.pauseShouldRefuse, sF.shouldRefuse())
				}
			}
		}
	})
}

// TestInMemShapesCache_MiddleDiffParity_LargePools proves exact cache-key
// parity for pools above 64 (65, 300, and 5,000) when two equal-length pools
// share the same generation and endpoints and differ at a single unsampled
// middle index.
func TestInMemShapesCache_MiddleDiffParity_LargePools(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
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
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		return []ClearIDEntry{
			{Field: "key", Value: m.Spec.Metadata["key"]},
			{Field: "val", Value: m.Spec.Metadata["val"]},
		}
	}

	for _, poolLen := range []int{65, 300, 5000} {
		t.Run(fmt.Sprintf("pool_%d_single_middle_diff", poolLen), func(t *testing.T) {
			// Pick an index NOT in the old 15-point strided sample
			// {0,1,2,3, n/8, n/4, 3n/8, n/2, 5n/8, 3n/4, 7n/8, n-4,n-3,n-2,n-1}.
			diffIdx := poolLen/2 + 1
			if diffIdx >= poolLen-4 {
				diffIdx = 5
			}

			// pool1: all distinct values in pause 1 except diffIdx repeats "cust-rep"
			// across pause 2 -> pauseShouldRefuse=true on "val" -> stranger refused.
			pool1 := make([]*models.Mock, poolLen)
			for i := 0; i < poolLen; i++ {
				ts := t0.Add(2*time.Minute + time.Duration(i)*time.Microsecond)
				val := fmt.Sprintf("cust-uniq-%05d", i)
				if i == 0 {
					val = "cust-rep"
				}
				if i == diffIdx {
					ts = t0.Add(7*time.Minute + time.Duration(i)*time.Microsecond)
					val = "cust-rep"
				}
				pool1[i] = makeMemcachedLikeWriteMock(fmt.Sprintf("m-%d-%05d", poolLen, i), "k-mid", val, ts)
			}

			// pool2: identical to pool1 at every index EXCEPT diffIdx (different
			// mock pointer with a unique value -> no cross-pause repeat -> served).
			pool2 := make([]*models.Mock, poolLen)
			copy(pool2, pool1)
			pool2[diffIdx] = makeMemcachedLikeWriteMock(
				fmt.Sprintf("m-%d-alt-%05d", poolLen, diffIdx),
				"k-mid",
				fmt.Sprintf("cust-unique-alt-%d", poolLen),
				t0.Add(7*time.Minute+time.Second),
			)

			// 0. Exact same-generation middle-diff row same-generation parity:
			// one generation, same length, same endpoints, different middle element
			// (copied slice + in-place mutation + restore).
			cachedDB := newRAMOnlyEmptyRangerStore(uint64(poolLen), true, time.Time{})
			uncachedSameGenDB := &noKeepRAMOnlyEmptyRangerStore{
				ramOnlyEmptyRangerStore: newRAMOnlyEmptyRangerStore(uint64(poolLen), true, time.Time{}),
			}
			cachedDB.restage(nil, nil, pool1, true, time.Time{}, sched)
			uncachedSameGenDB.restage(nil, nil, pool1, true, time.Time{}, sched)

			live := []ClearIDEntry{{Field: "key", Value: "k-mid"}, {Field: "val", Value: "cust-stranger-new"}}

			got1SameC := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			got1SameU := MayServe(MayServeConfig{DB: uncachedSameGenDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			if got1SameU {
				t.Fatalf("pool1 uncached expected false (cross-pause repeat at diffIdx=%d), got true", diffIdx)
			}
			if got1SameC != got1SameU {
				t.Fatalf("pool1 cached=%v != uncached=%v", got1SameC, got1SameU)
			}

			// Now query pool2 (same gen, same len, same endpoints, differs ONLY at diffIdx).
			got2SameC := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, pool2[0], live)
			got2SameU := MayServe(MayServeConfig{DB: uncachedSameGenDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, pool2[0], live)
			if !got2SameU {
				t.Fatalf("pool2 uncached expected true (no cross-pause repeat), got false")
			}
			if got2SameC != got2SameU {
				t.Fatalf("pool2 (len=%d, diffIdx=%d) middle-diff cache collision! cached=%v != uncached=%v", poolLen, diffIdx, got2SameC, got2SameU)
			}

			// Also verify in-place middle-element mutation on the SAME backing
			// slice WITHOUT restaging or bumping gen.
			origMidSame := pool1[diffIdx]
			pool1[diffIdx] = pool2[diffIdx]
			gotInPlaceSameC := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			gotInPlaceSameU := MayServe(MayServeConfig{DB: uncachedSameGenDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			if !gotInPlaceSameU {
				t.Fatalf("pool1 in-place mutation uncached expected true, got false")
			}
			if gotInPlaceSameC != gotInPlaceSameU {
				t.Fatalf("pool1 in-place same-slice middle mutation (len=%d, diffIdx=%d) cache collision! cached=%v != uncached=%v", poolLen, diffIdx, gotInPlaceSameC, gotInPlaceSameU)
			}

			// Mutate back in-place and verify refusal returns immediately.
			pool1[diffIdx] = origMidSame
			gotBackSameC := MayServe(MayServeConfig{DB: cachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			gotBackSameU := MayServe(MayServeConfig{DB: uncachedSameGenDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			if gotBackSameU {
				t.Fatalf("pool1 restored uncached expected false, got true")
			}
			if gotBackSameC != gotBackSameU {
				t.Fatalf("pool1 restored in-place (len=%d, diffIdx=%d) cache mismatch! cached=%v != uncached=%v", poolLen, diffIdx, gotBackSameC, gotBackSameU)
			}

			// 1. Untracked caller-owned slice (curGen == 0): must never serve
			// a stale cached entry on either copied-slice or in-place same-slice
			// middle differences at pools of 65, 300, and 5,000.
			untrackedDB := newRAMOnlyEmptyRangerStore(0, true, time.Time{})
			untrackedDB.restage(nil, nil, pool1, true, time.Time{}, sched)
			untrackedDB.mu.Lock()
			untrackedDB.gen = 0
			untrackedDB.mu.Unlock()
			uncachedDB := &noKeepRAMOnlyEmptyRangerStore{
				ramOnlyEmptyRangerStore: newRAMOnlyEmptyRangerStore(0, true, time.Time{}),
			}
			uncachedDB.restage(nil, nil, pool1, true, time.Time{}, sched)

			got1C := MayServe(MayServeConfig{DB: untrackedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			got1U := MayServe(MayServeConfig{DB: uncachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			if got1U {
				t.Fatalf("pool1 uncached expected false (cross-pause repeat at diffIdx=%d), got true", diffIdx)
			}
			if got1C != got1U {
				t.Fatalf("pool1 untracked=%v != uncached=%v", got1C, got1U)
			}

			// Copied-slice middle diff (same len, same endpoints, differs ONLY at diffIdx).
			got2C := MayServe(MayServeConfig{DB: untrackedDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, pool2[0], live)
			got2U := MayServe(MayServeConfig{DB: uncachedDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, pool2[0], live)
			if !got2U {
				t.Fatalf("pool2 uncached expected true (no cross-pause repeat), got false")
			}
			if got2C != got2U {
				t.Fatalf("pool2 (len=%d, diffIdx=%d) middle-diff cache collision! untracked=%v != uncached=%v", poolLen, diffIdx, got2C, got2U)
			}

			// In-place middle-element mutation on the SAME backing slice without restaging.
			origMid := pool1[diffIdx]
			pool1[diffIdx] = pool2[diffIdx]
			gotInPlaceC := MayServe(MayServeConfig{DB: untrackedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			gotInPlaceU := MayServe(MayServeConfig{DB: uncachedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			if !gotInPlaceU {
				t.Fatalf("pool1 in-place mutation uncached expected true, got false")
			}
			if gotInPlaceC != gotInPlaceU {
				t.Fatalf("pool1 in-place same-slice middle mutation (len=%d, diffIdx=%d) collision! untracked=%v != uncached=%v", poolLen, diffIdx, gotInPlaceC, gotInPlaceU)
			}
			pool1[diffIdx] = origMid

			// 2. Generation-tracked store (curGen > 0): restaging pool1 -> pool2
			// bumps curGen and invalidates immediately at pools of 65, 300, 5,000.
			trackedDB := newRAMOnlyEmptyRangerStore(uint64(poolLen), true, time.Time{})
			trackedDB.restage(nil, nil, pool1, true, time.Time{}, sched)
			gotTracked1 := MayServe(MayServeConfig{DB: trackedDB, Kind: kind, ShapeMocks: pool1, ShapeKey: shapeKeyFn, Extract: extract}, pool1[0], live)
			if gotTracked1 {
				t.Fatalf("trackedDB pool1 expected false, got true")
			}
			trackedDB.restage(nil, nil, pool2, true, time.Time{}, sched)
			gotTracked2 := MayServe(MayServeConfig{DB: trackedDB, Kind: kind, ShapeMocks: pool2, ShapeKey: shapeKeyFn, Extract: extract}, pool2[0], live)
			if !gotTracked2 {
				t.Fatalf("trackedDB restaged pool2 (len=%d, diffIdx=%d) expected true, got false", poolLen, diffIdx)
			}
		})
	}
}
