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

// TestExactPoolWindow_WayB_TwoQuestionGiantSignalAndZeroDiskResidentStream
// verifies INBOX 12:46 #2 + cc2 strict/mem on f1721e9a:
//  1. Never-loaded keys (e.g. gRPC method key before EnsureWindowCohort) return
//     false on BOTH HasDeferredGiantCohort and HasGiantCohort (cc2 mem B1).
//  2. While a Way B equal-giant cohort is RESIDENT in memory:
//     - HasDeferredGiantCohort returns FALSE (MC/CB/Mongo/Aerospike stay on
//     their resident index path, cc2 strict B1/F2/F3/F4).
//     - HasGiantCohort returns TRUE (HTTP/2, gRPC, PostgreSQL use the
//     partitioned stream that stops at the first unused recording).
//     - StreamWindowOffHeapCohortPartitioned serves primary AND phase-2 reuse
//     directly from resident RAM with ZERO disk loads, and preserves deferred
//     indices even when a second key in keys has nothing on disk (F6).
//  3. After non-giant EvictOverBudget, deferred giant keys keep returning true
//     on both HasDeferredGiantCohort and HasGiantCohort.
//  4. After Phase B atomic eviction of the equal-giant group under pinned
//     pressure, BOTH HasDeferredGiantCohort and HasGiantCohort return true
//     immediately in the gap (before any EnsureWindowCohort) and partitioned
//     streaming seamlessly yields the next unused mock from disk.
//  5. Inside a pure open test view (empty pool/worker/bg/declared,
//     !preCutoffOffHeap), BOTH HasDeferredGiantCohort and HasGiantCohort return
//     false.
func TestExactPoolWindow_WayB_TwoQuestionGiantSignalAndZeroDiskResidentStream(t *testing.T) {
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
		eqKey        = `@call:/svc.Job/Poll:1: "same"`
		neverLoadedK = `@m:/svc.Job/Poll`
		distKey      = `@m:/svc.Item/Get`
	)

	// 1. Never-loaded keys (e.g. gRPC method key) must answer FALSE on BOTH
	// questions before EnsureCohortIn (cc2 mem B1).
	if integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, neverLoadedK) {
		t.Fatalf("never-loaded method key: HasDeferredGiantCohort=true, want false")
	}
	if integrations.HasGiantCohort(mm, models.GRPC_EXPORT, neverLoadedK) {
		t.Fatalf("never-loaded method key: HasGiantCohort=true, want false")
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
	// Two-question contract while eqKey is resident via Way B:
	if integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, eqKey) {
		t.Fatalf("resident Way B eqKey: HasDeferredGiantCohort=true, want false (cc2 strict B1)")
	}
	if !integrations.HasGiantCohort(mm, models.GRPC_EXPORT, eqKey) {
		t.Fatalf("resident Way B eqKey: HasGiantCohort=false, want true")
	}
	// Never-loaded method key still false after eqKey loaded:
	if integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, neverLoadedK) ||
		integrations.HasGiantCohort(mm, models.GRPC_EXPORT, neverLoadedK) {
		t.Fatalf("never-loaded method key unexpectedly flipped true")
	}
	// Deferred distinct key true on both questions:
	if !integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, distKey) ||
		!integrations.HasGiantCohort(mm, models.GRPC_EXPORT, distKey) {
		t.Fatalf("deferred distKey must return true on both HasDeferredGiantCohort and HasGiantCohort")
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
	if pickedPrimary == nil || pickedPrimary.Name != "eq-grpc-00003" {
		t.Fatalf("resident partitioned stream picked %v, want eq-grpc-00003", pickedPrimary)
	}
	if got := disk.DiskLoads() - loadsBefore; got != 0 {
		t.Fatalf("resident partitioned stream caused %d disk loads, want 0", got)
	}

	// F6: Phase-2 reuse with TWO keys (eqKey + missing empty key) must NOT lose
	// deferred entries from eqKey and must still resolve from RAM with 0 disk loads.
	loadsBeforeP2 := disk.DiskLoads()
	var pickedPhase2 *models.Mock
	if err := integrations.StreamWindowOffHeapCohortPartitioned(
		mm,
		models.GRPC_EXPORT,
		[]string{eqKey, "@call:/svc.Empty/NoMocks"},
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
		t.Fatalf("resident partitioned stream phase2 (F6): %v", err)
	}
	if pickedPhase2 == nil || pickedPhase2.Name != "eq-grpc-00000" {
		t.Fatalf("F6 phase2 with second empty key picked %v, want eq-grpc-00000", pickedPhase2)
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
	// Both evicted eqKey and deferred distKey now return true on BOTH questions
	// immediately in the gap before any EnsureWindowCohort call.
	if !integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, eqKey) ||
		!integrations.HasGiantCohort(mm, models.GRPC_EXPORT, eqKey) {
		t.Fatalf("after Phase B eviction eqKey must return true on both questions")
	}
	if !integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, distKey) ||
		!integrations.HasGiantCohort(mm, models.GRPC_EXPORT, distKey) {
		t.Fatalf("after EvictOverBudget distKey must return true on both questions")
	}

	// Partitioned stream after Phase B eviction seamlessly streams from disk.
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
	// both HasDeferredGiantCohort and HasGiantCohort return false.
	mm.ServeExactTest("test-1", nil)
	if integrations.HasDeferredGiantCohort(mm, models.GRPC_EXPORT, eqKey) ||
		integrations.HasGiantCohort(mm, models.GRPC_EXPORT, eqKey) {
		t.Fatalf("inside pure open test view giant signals must return false")
	}
	t.Logf("TWO_QUESTION_GIANT_SIGNAL_OK resLoads=0 primary=%s phase2F6=%s afterEvict=%s",
		pickedPrimary.Name, pickedPhase2.Name, pickedAfterEvict.Name)
}
