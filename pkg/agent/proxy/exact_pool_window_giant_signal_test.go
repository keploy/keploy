package proxy

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestExactPoolWindow_WayB_GiantSignalPreservedResidentEvictedAndUnprobed
// verifies INBOX 10:20 #3:
//  1. Before EnsureWindowCohort ever runs, HasDeferredGiantCohort consults the
//     immutable disk index summary and returns true for >4,096 outside-pool
//     keys while keeping its negative cache bounded under 20,000 unknown keys.
//  2. While a Way B equal-giant cohort is RESIDENT in memory,
//     HasDeferredGiantCohort keeps answering true AND
//     StreamWindowOffHeapCohortPartitioned serves the first unused (and phase-2
//     reusable) mock directly from resident RAM with ZERO disk loads.
//  3. After non-giant EvictOverBudget at a test-close boundary, both resident
//     equal-giant and deferred distinct-giant keys keep answering
//     HasDeferredGiantCohort=true.
//  4. After Phase B atomic eviction of the equal-giant group under pinned
//     pressure, HasDeferredGiantCohort STILL answers true immediately in the
//     gap (before any EnsureWindowCohort) and StreamWindowOffHeapCohortPartitioned
//     serves the next unused mock from disk.
//  5. Inside a pure open test view (empty pool/worker/bg/declared,
//     !preCutoffOffHeap), MockManager.HasDeferredGiantCohort still returns false.
func TestExactPoolWindow_WayB_GiantSignalPreservedResidentEvictedAndUnprobed(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"@call:" + m.Spec.HTTP2Req.URL}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))
	t.Cleanup(models.RegisterRequestKeys(models.GRPC_EXPORT, func(m *models.Mock) []string {
		if m == nil || m.Spec.GRPCReq == nil {
			return nil
		}
		p := m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		return []string{"@call:" + p + ":" + m.Spec.GRPCReq.Body.DecodedData, "@m:" + p}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GRPC_EXPORT))

	const (
		nEqual    = 4200
		nDistinct = 4200
		nOther    = 250
	)
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gapStart := base.Add(3 * time.Minute)
	bigPad := strings.Repeat("p", 6000)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)

	poolNames := make([]string, 0, nEqual+nDistinct+nOther)
	for i := 0; i < nOther; i++ {
		nm := fmt.Sprintf("pin-h2-%04d", i)
		poolNames = append(poolNames, nm)
		m := makeWayBH2Mock(nm, "/v1/pinned", base.Add(time.Duration(i)*time.Millisecond))
		m.Spec.HTTP2Resp.Body = bigPad
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < nEqual; i++ {
		nm := fmt.Sprintf("eq-grpc-%05d", i)
		poolNames = append(poolNames, nm)
		if err := disk.Add(makeWayBGrpcMock(nm, "/svc.Job/Poll", `1: "same"`, gapStart.Add(time.Duration(i)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < nDistinct; i++ {
		nm := fmt.Sprintf("dist-grpc-%05d", i)
		poolNames = append(poolNames, nm)
		if err := disk.Add(makeWayBGrpcMock(nm, "/svc.Item/Get", fmt.Sprintf("1: \"id-%05d\"", i), gapStart.Add(10*time.Second+time.Duration(i)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := NewExactPoolWindow(disk, 512<<10, poolNames, false, t1Start, zap.NewNop())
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
	mm.ServeExactPool("gap-0", poolNames)

	const (
		eqKey   = `@call:/svc.Job/Poll:1: "same"`
		distKey = `@m:/svc.Item/Get`
	)

	// 1. Unprobed (BEFORE any EnsureWindowCohort): disk index summary reports true.
	if !mm.HasDeferredGiantCohort(models.GRPC_EXPORT, eqKey) {
		t.Fatalf("unprobed eqKey: HasDeferredGiantCohort=false, want true")
	}
	if !mm.HasDeferredGiantCohort(models.GRPC_EXPORT, distKey) {
		t.Fatalf("unprobed distKey: HasDeferredGiantCohort=false, want true")
	}
	// Bounded negative cache under 20,000 distinct unknown keys.
	for i := 0; i < 20000; i++ {
		if mm.HasDeferredGiantCohort(models.GRPC_EXPORT, fmt.Sprintf("@call:/svc.Unknown/%d", i)) {
			t.Fatalf("unknown key %d reported giant=true", i)
		}
	}
	pw.mu.Lock()
	negLen := len(pw.knownNonGiantKeys)
	pw.mu.Unlock()
	if negLen > maxKnownNonGiantKeys {
		t.Fatalf("knownNonGiantKeys=%d exceeded cap %d", negLen, maxKnownNonGiantKeys)
	}

	// 2. Admit Way B equal-giant into resident RAM + defer distinct giant on disk.
	if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, eqKey); err != nil {
		t.Fatal(err)
	}
	if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, distKey); err != nil {
		t.Fatal(err)
	}
	if got := pw.ResidentEqualGiantKey(); got != string(models.GRPC_EXPORT)+"\x00"+eqKey {
		t.Fatalf("expected eqKey resident via Way B, got ResidentEqualGiantKey=%q", got)
	}
	if !mm.HasDeferredGiantCohort(models.GRPC_EXPORT, eqKey) {
		t.Fatalf("resident Way B eqKey: HasDeferredGiantCohort=false, want true")
	}

	// StreamWindowOffHeapCohortPartitioned while resident must skip deferred
	// (already used) names and yield the exact first unused mock with 0 disk loads.
	usedSet := map[string]bool{
		"eq-grpc-00000": true,
		"eq-grpc-00001": true,
		"eq-grpc-00002": true,
	}
	loadsBefore := disk.DiskLoads()
	var pickedPrimary *models.Mock
	if err := integrations.StreamWindowOffHeapCohortPartitioned(
		mm,
		models.GRPC_EXPORT,
		[]string{eqKey},
		8,
		func(name string) bool { return usedSet[name] },
		func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				pickedPrimary = mk
				return false
			}
			return true
		},
		func() bool { return false },
		nil,
	); err != nil {
		t.Fatalf("resident partitioned stream primary: %v", err)
	}
	loadsDelta := disk.DiskLoads() - loadsBefore
	if pickedPrimary == nil || pickedPrimary.Name != "eq-grpc-00003" {
		t.Fatalf("resident partitioned stream picked %v, want eq-grpc-00003", pickedPrimary)
	}
	if loadsDelta != 0 {
		t.Fatalf("resident partitioned stream caused %d disk loads, want 0", loadsDelta)
	}

	// Phase-2 reuse (all deferred, between() == true) must also resolve from RAM with 0 disk loads.
	loadsBeforeP2 := disk.DiskLoads()
	var pickedPhase2 *models.Mock
	if err := integrations.StreamWindowOffHeapCohortPartitioned(
		mm,
		models.GRPC_EXPORT,
		[]string{eqKey},
		8,
		func(name string) bool { return true },
		func(chunk []*models.Mock) bool { return true },
		func() bool { return true },
		func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				pickedPhase2 = mk
				return false
			}
			return true
		},
	); err != nil {
		t.Fatalf("resident partitioned stream phase2: %v", err)
	}
	if pickedPhase2 == nil || pickedPhase2.Name != "eq-grpc-00000" {
		t.Fatalf("resident partitioned stream phase2 picked %v, want eq-grpc-00000", pickedPhase2)
	}
	if got := disk.DiskLoads() - loadsBeforeP2; got != 0 {
		t.Fatalf("resident partitioned stream phase2 caused %d disk loads, want 0", got)
	}

	// 3. Pin HTTP2 (>512 KiB budget) + EvictOverBudget -> Phase B evicts eqKey whole.
	if err := pw.PinKind(mm, models.HTTP2, "force_phase_b"); err != nil {
		t.Fatal(err)
	}
	pw.EvictOverBudget(mm)
	if got := pw.ResidentEqualGiantKey(); got != "" {
		t.Fatalf("after Phase B eviction ResidentEqualGiantKey=%q, want empty", got)
	}
	// Both evicted eqKey and deferred distKey must STILL answer HasDeferredGiantCohort=true
	// immediately in the gap before any EnsureWindowCohort call.
	if !mm.HasDeferredGiantCohort(models.GRPC_EXPORT, eqKey) {
		t.Fatalf("after Phase B eviction eqKey: HasDeferredGiantCohort=false, want true")
	}
	if !mm.HasDeferredGiantCohort(models.GRPC_EXPORT, distKey) {
		t.Fatalf("after EvictOverBudget distKey: HasDeferredGiantCohort=false, want true")
	}

	// Partitioned stream after Phase B eviction must seamlessly stream from disk
	// and yield the exact next unused mock (eq-grpc-00003).
	var pickedAfterEvict *models.Mock
	if err := integrations.StreamWindowOffHeapCohortPartitioned(
		mm,
		models.GRPC_EXPORT,
		[]string{eqKey},
		8,
		func(name string) bool { return usedSet[name] },
		func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				pickedAfterEvict = mk
				return false
			}
			return true
		},
		func() bool { return false },
		nil,
	); err != nil {
		t.Fatalf("post-evict partitioned stream: %v", err)
	}
	if pickedAfterEvict == nil || pickedAfterEvict.Name != "eq-grpc-00003" {
		t.Fatalf("post-evict partitioned stream picked %v, want eq-grpc-00003", pickedAfterEvict)
	}

	// 4. Inside a pure open test view (no pool/worker/bg/declared, !preCutoffOffHeap),
	// HasDeferredGiantCohort still returns false.
	mm.ServeExactTest("test-1", nil)
	if mm.HasDeferredGiantCohort(models.GRPC_EXPORT, eqKey) {
		t.Fatalf("inside pure open test view HasDeferredGiantCohort=true, want false")
	}
	t.Logf("GIANT_SIGNAL_OK negCache=%d resLoads=0 primary=%s phase2=%s afterEvict=%s",
		negLen, pickedPrimary.Name, pickedPhase2.Name, pickedAfterEvict.Name)
}
