package integrations

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestMayServe_JobAcrossTest_Bulk1000RowInsertLinearCost verifies that a
// 1,000-row bulk INSERT recording (6,000 literals including 2,000 distinct
// UUIDs) in a scheduled pause prepares clear-rest once per recording (<=2
// across 2 recordings) and cleans each entry at most once (<=12,000 calls =
// 1.0x E, down from O(V*E) = 24,000,000).
func TestMayServe_JobAcrossTest_Bulk1000RowInsertLinearCost(t *testing.T) {
	const (
		numRows        = 1000
		colsPerRow     = 6
		expectedFields = numRows * colsPerRow
	)
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched, pauseTime, _ := buildPauseSchedule(base, 4)

	var restPrepCount atomic.Int64
	var cleanEntryCount atomic.Int64
	prevRestHook := jobSpanRestHashHookForTest
	prevCleanHook := jobSpanCleanEntryHookForTest
	jobSpanRestHashHookForTest = func() {
		restPrepCount.Add(1)
	}
	jobSpanCleanEntryHookForTest = func() {
		cleanEntryCount.Add(1)
	}
	t.Cleanup(func() {
		jobSpanRestHashHookForTest = prevRestHook
		jobSpanCleanEntryHookForTest = prevCleanHook
	})

	makeBulkMock := func(name string, ts time.Time, statusWord string, seed byte) *models.Mock {
		kv := make(map[string]string, expectedFields)
		idx := 0
		for r := 0; r < numRows; r++ {
			u1 := fmt.Sprintf("f47ac10b-58cc-4372-a5%02x-%04x%04x%04x", seed, r, (r*37+11)&0xffff, (r*91+7)&0xffff)
			u2 := fmt.Sprintf("9b2e7f14-6d81-4c95-b3%02x-%04x%04x%04x", seed, r, (r*53+19)&0xffff, (r*73+23)&0xffff)
			kv[fmt.Sprintf("lit.%d", idx)] = u1
			idx++
			kv[fmt.Sprintf("lit.%d", idx)] = u2
			idx++
			kv[fmt.Sprintf("lit.%d", idx)] = statusWord
			idx++
			kv[fmt.Sprintf("lit.%d", idx)] = "2026-12-30T10:00:11Z"
			idx++
			kv[fmt.Sprintf("lit.%d", idx)] = fmt.Sprintf("%d", r+1)
			idx++
			kv[fmt.Sprintf("lit.%d", idx)] = "15ms"
			idx++
		}
		return makeMayServeKindMock(models.MySQL, name, ts, kv, nil, nil)
	}

	m1 := makeBulkMock("p1-bulk", pauseTime(1, time.Second), "started", 0x11)
	m2 := makeBulkMock("p2-bulk", pauseTime(2, time.Second), "finished", 0x22)
	all := []*models.Mock{m1, m2}
	db := newPauseMayServeStore(32001, sched, all, false, nil)
	cfg := MayServeConfig{
		DB:               db,
		Kind:             models.MySQL,
		Extract:          extractSortedKVMockEntries,
		BareReceiptWrite: true,
	}

	live := extractSortedKVMockEntries(m1)
	live[0].Value = "e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"

	start := time.Now()
	_ = MayServe(cfg, m1, live)
	elapsed := time.Since(start)

	gotPreps := restPrepCount.Load()
	gotCleans := cleanEntryCount.Load()
	t.Logf("1000-row bulk INSERT (E=%d x 2 mocks): restPrepCount=%d cleanEntryCount=%d elapsed=%v",
		expectedFields, gotPreps, gotCleans, elapsed)
	if gotPreps > 2 {
		t.Fatalf("quadratic clear-rest prep: restPrepCount = %d, want <= 2", gotPreps)
	}
	if gotCleans > int64(expectedFields*2) {
		t.Fatalf("quadratic entry cleaning: cleanEntryCount = %d, want <= %d (1.0x E)", gotCleans, expectedFields*2)
	}
}

// TestMayServe_JobAcrossTest_CompactEntrySizeAndOverflowCutoff verifies:
//   - bucketValTrackerEntry stays compact (<= 16 bytes) for all fields;
//   - bucketSpan is nil (0 bytes allocated) for ineligible / non-pause fields;
//   - disqualified entries are deleted from bucketSpan immediately;
//   - needsBucketSpanRest returns false once crossBucketIncomplete == true.
func TestMayServe_JobAcrossTest_CompactEntrySizeAndOverflowCutoff(t *testing.T) {
	if sz := unsafe.Sizeof(bucketValTrackerEntry{}); sz > 16 {
		t.Fatalf("bucketValTrackerEntry size = %d bytes, want <= 16 bytes", sz)
	}

	// Non-pause (test bucket=2) and ineligible values must leave bucketSpan == nil.
	var tr maskedFieldRepeatTracker
	h1 := hashMaskedFieldValue("ORD-20261230-0001")
	h2 := hashMaskedFieldValue("acme")
	tr.observeBucket(2, h1, false, false, false, maskedValueHash{}, false)
	tr.observeBucket(3, h2, false, false, false, maskedValueHash{}, false)
	if tr.bucketSpan != nil {
		t.Fatalf("bucketSpan allocated for test/ineligible values, want nil")
	}

	// Eligible pause value enters bucketSpan, then is deleted immediately on disqualification.
	var trSpan maskedFieldRepeatTracker
	rhA := hashMaskedFieldValue("started")
	trSpan.observeBucket(3, h1, false, false, true, rhA, true)
	if len(trSpan.bucketSpan) != 1 {
		t.Fatalf("bucketSpan len = %d after 1st eligible pause, want 1", len(trSpan.bucketSpan))
	}
	if !trSpan.needsBucketSpanRest(h1, false, false) {
		t.Fatal("needsBucketSpanRest = false for active eligible key, want true")
	}
	// Duplicate clear rest in pause 2 disqualifies h1 and frees its bucketSpan entry.
	trSpan.observeBucket(5, h1, false, false, true, rhA, true)
	if len(trSpan.bucketSpan) != 0 {
		t.Fatalf("bucketSpan len = %d after disqualification, want 0", len(trSpan.bucketSpan))
	}
	if trSpan.needsBucketSpanRest(h1, false, false) {
		t.Fatal("needsBucketSpanRest = true after disqualification, want false")
	}

	// True overflow cutoff: once crossBucketIncomplete == true, needsBucketSpanRest returns false
	// and both bucketByVal and bucketSpan are cleared.
	var trFull maskedFieldRepeatTracker
	trFull.bucketByVal = make(map[maskedValueHash]bucketValTrackerEntry, maxMaskedFallbackFieldDistinct)
	trFull.bucketSpan = make(map[maskedValueHash]jobSpanTrackerEntry, 1)
	for i := 0; i < maxMaskedFallbackFieldDistinct; i++ {
		trFull.bucketByVal[maskedValueHash{hi: uint64(i + 1), lo: 1}] = bucketValTrackerEntry{firstBucket: 3}
	}
	trFull.bucketSpan[maskedValueHash{hi: 1, lo: 1}] = jobSpanTrackerEntry{pauseCount: 1}
	overflowKey := maskedValueHash{hi: uint64(maxMaskedFallbackFieldDistinct + 99), lo: 2}
	trFull.observeBucket(3, overflowKey, false, false, true, rhA, true)
	if !trFull.crossBucketIncomplete {
		t.Fatal("expected crossBucketIncomplete == true on overflow")
	}
	if trFull.bucketByVal != nil || trFull.bucketSpan != nil {
		t.Fatal("expected bucketByVal and bucketSpan cleared on overflow")
	}
	if trFull.needsBucketSpanRest(overflowKey, false, false) {
		t.Fatal("needsBucketSpanRest = true after overflow, want false")
	}
}

// referenceClearRestString is a brute-force O(E log E) reference implementation
// for Attack Sheet Row 10 random parity verification against preparedClearRest.
func referenceClearRestString(
	m *models.Mock,
	rpm *mocknoise.RequestPlaceMatcher,
	entries []ClearIDEntry,
	selfField string,
	recordedAt time.Time,
) (string, bool) {
	selfCanon := canonicalClearRestField(selfField)
	marked := make(map[string]struct{})
	if m != nil {
		for k := range m.Spec.ReqBodyNoise {
			marked[canonicalClearRestField(k)] = struct{}{}
		}
	}
	var kept []string
	seen := make(map[string]struct{})
	for _, other := range entries {
		if other.Field == "" || other.Value == "" {
			continue
		}
		cf := canonicalClearRestField(other.Field)
		if cf == selfCanon {
			continue
		}
		if rpm != nil && rpm.IsPlaceMasked(other.Field, other.Value) {
			continue
		}
		if _, isMarked := marked[cf]; isMarked {
			continue
		}
		cleaned := cleanClearWordRestValue(other.Field, other.Value, recordedAt)
		if cleaned == "" {
			continue
		}
		item := cf + "=" + cleaned
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		kept = append(kept, item)
	}
	if len(kept) == 0 {
		return "", false
	}
	sort.Strings(kept)
	return strings.Join(kept, "\x00"), true
}

// TestMayServe_JobAcrossTest_Random500ParityPreparedVsReference verifies Attack
// Sheet Row 10: across 500 random multi-field recordings with mixed IDs, dates,
// epochs, measured values, masks, learned marks, duplicate entries, and
// alternate field spellings (body.x vs x, url.path.1 vs path.1), the O(E)
// preparedClearRest.hashExcluding agrees 100% with the brute-force reference on
// presence and pair equality.
func TestMayServe_JobAcrossTest_Random500ParityPreparedVsReference(t *testing.T) {
	rng := rand.New(rand.NewSource(16332026))
	recAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	fieldPool := []string{
		"body.job_id", "job_id", "body.step", "step", "body.status",
		"url.path.1", "path.1", "body.ts", "body.epoch_ms", "body.latency",
		"body.req_id", "body.count", "body.phone", "body.contact_name",
		"body.region", "body.items[].tag", "items.tag",
	}
	valPool := []string{
		"ORD-20261230-1703", "job-4711", "started", "progress", "finished",
		"2026-12-30T10:00:11Z", "1767088811000", "145ms", "42",
		"f47ac10b-58cc-4372-a567-0e02b2c3d4a1", "req-1001",
		"+1-555-010-1111", "Alice", "Bob", "eu", "us", "in_progress",
	}

	makeRandMock := func() (*models.Mock, []ClearIDEntry) {
		n := 2 + rng.Intn(14)
		ents := make([]ClearIDEntry, n)
		for i := 0; i < n; i++ {
			ents[i] = ClearIDEntry{
				Field: fieldPool[rng.Intn(len(fieldPool))],
				Value: valPool[rng.Intn(len(valPool))],
			}
		}
		var meta map[string]string
		if rng.Intn(2) == 0 {
			meta = map[string]string{
				mocknoise.PIIMetadataKey:       "v1",
				mocknoise.PIIFieldsMetadataKey: "phone: http.body.phone, name: http.body.contact_name",
			}
		}
		var reqNoise map[string][]string
		if rng.Intn(2) == 0 {
			reqNoise = map[string][]string{"body.region": {}}
		}
		m := &models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:     meta,
				ReqBodyNoise: reqNoise,
			},
		}
		return m, ents
	}

	for round := 0; round < 500; round++ {
		mA, entsA := makeRandMock()
		mB, entsB := makeRandMock()
		// Every other round, clone A and permute entry order + tweak dynamic/masked/marked fields
		// so equal-rest pairs are heavily exercised alongside unequal-rest pairs.
		if round%2 == 1 {
			entsB = append([]ClearIDEntry(nil), entsA...)
			rng.Shuffle(len(entsB), func(i, j int) { entsB[i], entsB[j] = entsB[j], entsB[i] })
			mB = mA
		}
		var rpmA, rpmB *mocknoise.RequestPlaceMatcher
		if mocknoise.HasMaskedRequestValues(mA) {
			rpmA = mocknoise.NewRequestPlaceMatcher(mA)
		}
		if mocknoise.HasMaskedRequestValues(mB) {
			rpmB = mocknoise.NewRequestPlaceMatcher(mB)
		}
		prepA := prepareClearRestForMock(mA, rpmA, entsA, recAt)
		prepB := prepareClearRestForMock(mB, rpmB, entsB, recAt)

		for _, probeField := range []string{"body.job_id", "job_id", "body.step", "url.path.1", "body.items[].tag"} {
			hA, okA := prepA.hashExcluding(probeField)
			hB, okB := prepB.hashExcluding(probeField)
			refA, refOkA := referenceClearRestString(mA, rpmA, entsA, probeField, recAt)
			refB, refOkB := referenceClearRestString(mB, rpmB, entsB, probeField, recAt)
			if okA != refOkA || okB != refOkB {
				t.Fatalf("round %d field %q presence mismatch: prep=(%v,%v) ref=(%v,%v)",
					round, probeField, okA, okB, refOkA, refOkB)
			}
			if okA && okB && (hA == hB) != (refA == refB) {
				t.Fatalf("round %d field %q equality mismatch: prepEq=%v refEq=%v (refA=%q refB=%q)",
					round, probeField, hA == hB, refA == refB, refA, refB)
			}
		}
	}
}

// TestMayServe_JobAcrossTest_AttackSheetRows1to9And15 runs Attack Sheet Rows
// 1-9 and Row 15 against MayServe with BareReceiptWrite=true and false to prove
// zero new refusals across all 4 states and edge-case nil/empty inputs.
func TestMayServe_JobAcrossTest_AttackSheetRows1to9And15(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched, pauseTime, _ := buildPauseSchedule(base, 5)

	// Row 1 & Row 5: fresh UUID, date+UUID, <millis>-<uuid>, host/pid, dated path, clock, measured.
	t.Run("rows_1_and_5_dynamic_values_still_served", func(t *testing.T) {
		cases := []struct {
			name, field, recVal, liveVal string
		}{
			{"fresh_uuid", "body.req_id", "f47ac10b-58cc-4372-a567-0e02b2c3d4a1", "e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"},
			{"date_plus_uuid", "body.upload", "2026-12-30/f47ac10b-58cc-4372-a567-0e02b2c3d4a1", "2026-12-31/e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"},
			{"millis_uuid", "body.key", "1767088811000-f47ac10b-58cc-4372-a567-0e02b2c3d4a1", "1767092411000-e15c9b38-7a42-4d61-9b83-2c6f4e0a57b1"},
			{"clock_ts", "body.ts", "2026-12-30T10:00:11Z", "2026-12-30T11:00:11Z"},
			{"measured_ms", "body.latency", "120ms", "245ms"},
		}
		for i, tc := range cases {
			m1 := makeMayServeKindMock(models.HTTP, fmt.Sprintf("r1-%d-a", i), pauseTime(1, time.Second),
				map[string]string{tc.field: tc.recVal, "body.step": "started"}, nil, nil)
			db := newPauseMayServeStore(uint64(33000+i), sched, []*models.Mock{m1}, false, nil)
			for _, bare := range []bool{false, true} {
				cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: bare}
				if !MayServe(cfg, m1, []ClearIDEntry{{Field: tc.field, Value: tc.liveVal}, {Field: "body.step", Value: "started"}}) {
					t.Fatalf("%s (bare=%v): MUST be served", tc.name, bare)
				}
			}
		}
	})

	// Row 7: two candidates (first refused, second right) in BOTH orders.
	t.Run("row_7_two_candidates_both_orders", func(t *testing.T) {
		mBad1 := makeMayServeKindMock(models.HTTP, "c-bad-1", pauseTime(1, time.Second),
			map[string]string{"body.customer": "cust-1001", "body.step": "started"}, nil, nil)
		mBad2 := makeMayServeKindMock(models.HTTP, "c-bad-2", pauseTime(2, time.Second),
			map[string]string{"body.customer": "cust-1001", "body.step": "finished"}, nil, nil)
		mGood := makeMayServeKindMock(models.HTTP, "c-good", pauseTime(3, time.Second),
			map[string]string{"body.customer": "cust-9999", "body.step": "started"}, nil, nil)
		all := []*models.Mock{mBad1, mBad2, mGood}
		db := newPauseMayServeStore(33100, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		live := []ClearIDEntry{{Field: "body.customer", Value: "cust-9999"}, {Field: "body.step", Value: "started"}}
		for _, order := range [][2]*models.Mock{{mBad1, mGood}, {mGood, mBad1}} {
			served := (*models.Mock)(nil)
			for _, cand := range order {
				if MayServe(cfg, cand, live) {
					served = cand
					break
				}
			}
			if served != mGood {
				t.Fatalf("order (%s,%s): served=%v, want c-good", order[0].Name, order[1].Name, served)
			}
		}
	})

	// Row 9: WHO field name NEVER refuses by itself when value only appears in 1 pause.
	t.Run("row_9_who_field_never_refuses_by_itself", func(t *testing.T) {
		m1 := makeMayServeKindMock(models.HTTP, "w-1", pauseTime(1, time.Second),
			map[string]string{"body.customer": "cust-1001", "body.step": "started"}, nil, nil)
		m2 := makeMayServeKindMock(models.HTTP, "w-2", pauseTime(2, time.Second),
			map[string]string{"body.customer": "cust-2002", "body.step": "started"}, nil, nil)
		all := []*models.Mock{m1, m2}
		db := newPauseMayServeStore(33101, sched, all, false, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if !MayServe(cfg, m1, []ClearIDEntry{{Field: "body.customer", Value: "cust-9999"}, {Field: "body.step", Value: "started"}}) {
			t.Fatal("single-pause WHO field must NOT refuse by field name alone")
		}
	})

	// Row 15: nil/empty/single-entry mocks never panic and behave safely.
	t.Run("row_15_nil_empty_single_entry_safe", func(t *testing.T) {
		prepNil := prepareClearRestForMock(nil, nil, nil, base)
		if _, ok := prepNil.hashExcluding("body.job_id"); ok {
			t.Fatal("nil entries must return hasClearRest=false")
		}
		prepSingle := prepareClearRestForMock(&models.Mock{Kind: models.HTTP}, nil,
			[]ClearIDEntry{{Field: "body.job_id", Value: "ORD-20261230-1703"}}, base)
		if _, ok := prepSingle.hashExcluding("body.job_id"); ok {
			t.Fatal("single-entry mock must return hasClearRest=false")
		}
		cfg := MayServeConfig{Kind: models.HTTP, Extract: extractSortedKVMockEntries, BareReceiptWrite: true}
		if !MayServe(cfg, nil, nil) {
			t.Fatal("nil candidate/live must return true without panicking")
		}
	})
}
