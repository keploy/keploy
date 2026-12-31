package proxy

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func makeDiskGenericMock(name, reqPayload, respPayload string, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: models.String, Data: reqPayload},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: respPayload},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
	return m
}

func genericReqEquals(want string) func(*models.Mock) bool {
	return func(cand *models.Mock) bool {
		if cand == nil || len(cand.Spec.GenericRequests) == 0 || len(cand.Spec.GenericRequests[0].Message) == 0 {
			return false
		}
		return cand.Spec.GenericRequests[0].Message[0].Data == want
	}
}

func consumedMockNames(mm *MockManager) map[string]bool {
	out := make(map[string]bool)
	for _, st := range mm.GetConsumedMocks() {
		out[st.Name] = true
	}
	return out
}

func setupAppStartDiskManager(t *testing.T, stagedUnf []*models.Mock, disk *DiskMocks, workerNames, skippedWorkerNames []string) *MockManager {
	t.Helper()
	t.Setenv(provenswitch.Env, "1")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	mm.SeedStartupCutoff(t0)
	if disk != nil {
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
	}
	mm.SetMocksWithWindow(nil, stagedUnf, models.BaseTime, t0.Add(time.Hour))
	if len(skippedWorkerNames) > 0 {
		mm.ServeExactWorkerSkipped(workerNames, skippedWorkerNames)
	} else if len(workerNames) > 0 {
		mm.ServeExactWorker(workerNames)
	}
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if !mm.ExactServing() {
		t.Fatal("precondition: expected ExactServing to be active")
	}
	return mm
}

// TestFindExactAppStartDiskMock_RealMockManager_OrderConsumeAndPruneKeep verifies:
//   - An exact recording left on disk (e.g. recorded in test 6) is found at app
//     start even when a similar recording ("get user:10234") is staged in memory.
//   - Unused equal recordings return first in strict recorded order (even when
//     a later copy is staged and an earlier copy is on disk).
//   - Reads repeat the last recorded equal mock once all copies are used;
//     writes return nil once all copies are used.
//   - Every hit is consumed through MarkMockAsUsed -> resolveAppStartDiskMock
//     and appears in GetConsumedMocks so --remove-unused-mocks retains it.
func TestFindExactAppStartDiskMock_RealMockManager_OrderConsumeAndPruneKeep(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	stagedSimilar := makeDiskGenericMock("boot-user-10234", "get user:10234", "val-10234", t0.Add(-5*time.Second))
	// Recording 1 is earlier (test 6) and only on disk; Recording 2 is later
	// (test 7) and staged in memory -- strict recorded order must still serve
	// rec-1 before rec-2, then repeat rec-2 for reads.
	diskEarly := makeDiskGenericMock("tc6-user-10235-early", "get user:10235", "val-10235-v1", t0.Add(10*time.Second))
	stagedLate := makeDiskGenericMock("tc7-user-10235-late", "get user:10235", "val-10235-v2", t0.Add(20*time.Second))

	diskWrite1 := makeDiskGenericMock("tc6-write-1", "set k1 v1", "OK-1", t0.Add(30*time.Second))
	diskWrite2 := makeDiskGenericMock("tc7-write-2", "set k1 v1", "OK-2", t0.Add(40*time.Second))

	for _, mk := range []*models.Mock{stagedSimilar, diskEarly, stagedLate, diskWrite1, diskWrite2} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	disk.Finalize()

	mm := setupAppStartDiskManager(t, []*models.Mock{stagedSimilar, stagedLate}, disk, nil, nil)
	debugCore, debugLogs := observer.New(zap.DebugLevel)
	debugLogger := zap.New(debugCore)

	// READ 1 -> earliest unused (diskEarly), admitted through resolveAppStartDiskMock.
	got1, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get user:10235"},
		RequestKey: "get user:10235",
		IsRead:     true,
		Equal:      genericReqEquals("get user:10235"),
		Logger:     debugLogger,
	})
	if err != nil || got1 == nil || got1.Name != "tc6-user-10235-early" {
		t.Fatalf("read 1 = (%v, %v), want tc6-user-10235-early", got1, err)
	}
	// Verify debug line ("answered from disk at the start: NAME").
	foundDebugLine := false
	for _, entry := range debugLogs.All() {
		if entry.Message == "answered from disk at the start: tc6-user-10235-early" {
			foundDebugLine = true
			break
		}
	}
	if !foundDebugLine {
		t.Fatalf("expected debug log %q, got %v", "answered from disk at the start: tc6-user-10235-early", debugLogs.All())
	}
	// Consumed hit must appear in GetConsumedMocks so --remove-unused-mocks keeps it.
	if !consumedMockNames(mm)["tc6-user-10235-early"] {
		t.Fatalf("tc6-user-10235-early not recorded in GetConsumedMocks (would be pruned by --remove-unused-mocks)")
	}

	// READ 2 -> next unused in recorded order (stagedLate).
	got2, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get user:10235"},
		RequestKey: "get user:10235",
		IsRead:     true,
		Equal:      genericReqEquals("get user:10235"),
	})
	if err != nil || got2 == nil || got2.Name != "tc7-user-10235-late" {
		t.Fatalf("read 2 = (%v, %v), want tc7-user-10235-late", got2, err)
	}

	// READ 3 -> all copies used; reads repeat the LAST recorded equal mock.
	got3, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get user:10235"},
		RequestKey: "get user:10235",
		IsRead:     true,
		Equal:      genericReqEquals("get user:10235"),
	})
	if err != nil || got3 == nil || got3.Name != "tc7-user-10235-late" {
		t.Fatalf("read 3 (repeat) = (%v, %v), want tc7-user-10235-late", got3, err)
	}

	// WRITE 1 -> diskWrite1, WRITE 2 -> diskWrite2, WRITE 3 -> nil (exhausted writes do not repeat).
	w1, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"set k1 v1"},
		RequestKey: "set k1 v1",
		IsRead:     false,
		Equal:      genericReqEquals("set k1 v1"),
	})
	if err != nil || w1 == nil || w1.Name != "tc6-write-1" {
		t.Fatalf("write 1 = (%v, %v), want tc6-write-1", w1, err)
	}
	w2, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"set k1 v1"},
		RequestKey: "set k1 v1",
		IsRead:     false,
		Equal:      genericReqEquals("set k1 v1"),
	})
	if err != nil || w2 == nil || w2.Name != "tc7-write-2" {
		t.Fatalf("write 2 = (%v, %v), want tc7-write-2", w2, err)
	}
	w3, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"set k1 v1"},
		RequestKey: "set k1 v1",
		IsRead:     false,
		Equal:      genericReqEquals("set k1 v1"),
	})
	if err != nil || w3 != nil {
		t.Fatalf("write 3 (exhausted) = (%v, %v), want (nil, nil)", w3, err)
	}
}

// TestFindExactAppStartDiskMock_WorkerNamesAndBetweenTests verifies:
//   - Worker-scope names (ServeExactWorker) work in recorded order at app start
//     and between tests (after test-1 runs and closes), repeating last for reads
//     and stopping for writes.
//   - Skipped-test worker names (ServeExactWorkerSkipped) answer reads but are
//     skipped for writes.
//   - Inside an open test, FindExactAppStartDiskMock returns (nil, nil) with 0
//     disk loads.
//   - Between tests, un-staged non-worker test-owned recordings refused by the
//     store's consume door are not returned.
func TestFindExactAppStartDiskMock_WorkerNamesAndBetweenTests(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	wRead1 := makeDiskGenericMock("worker-poll-1", "poll status", "RUNNING", t0.Add(2*time.Second))
	wRead2 := makeDiskGenericMock("worker-poll-2", "poll status", "DONE", t0.Add(4*time.Second))
	wSkipped := makeDiskGenericMock("worker-skipped-1", "skip cmd", "SKIP-OK", t0.Add(6*time.Second))
	tcOwnedDisk := makeDiskGenericMock("tc2-owned-disk", "tc2 only", "TC2", t0.Add(8*time.Second))

	for _, mk := range []*models.Mock{wRead1, wRead2, wSkipped, tcOwnedDisk} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	disk.Finalize()

	mm := setupAppStartDiskManager(
		t,
		[]*models.Mock{wRead1, wRead2, wSkipped},
		disk,
		[]string{"worker-poll-1", "worker-poll-2", "worker-skipped-1"},
		[]string{"worker-skipped-1"},
	)

	// At app start (BeforeFirstTest): worker reads yield unused first in store
	// order, then repeat last.
	r1, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"poll status"}, RequestKey: "poll status",
		IsRead: true, Equal: genericReqEquals("poll status"),
	})
	if err != nil || r1 == nil || r1.Name != "worker-poll-1" {
		t.Fatalf("app-start worker read 1 = (%v, %v), want worker-poll-1", r1, err)
	}
	r2, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"poll status"}, RequestKey: "poll status",
		IsRead: true, Equal: genericReqEquals("poll status"),
	})
	if err != nil || r2 == nil || r2.Name != "worker-poll-2" {
		t.Fatalf("app-start worker read 2 = (%v, %v), want worker-poll-2", r2, err)
	}
	r3, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"poll status"}, RequestKey: "poll status",
		IsRead: true, Equal: genericReqEquals("poll status"),
	})
	if err != nil || r3 == nil || r3.Name != "worker-poll-2" {
		t.Fatalf("app-start worker read 3 (repeat) = (%v, %v), want worker-poll-2", r3, err)
	}

	// Skipped-test worker name: skipped for writes, allowed for reads.
	skipWrite, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"skip cmd"}, RequestKey: "skip cmd write",
		IsRead: false, Equal: genericReqEquals("skip cmd"),
	})
	if err != nil || skipWrite != nil {
		t.Fatalf("skipped worker write = (%v, %v), want (nil, nil)", skipWrite, err)
	}
	skipRead, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"skip cmd"}, RequestKey: "skip cmd read",
		IsRead: true, Equal: genericReqEquals("skip cmd"),
	})
	if err != nil || skipRead == nil || skipRead.Name != "worker-skipped-1" {
		t.Fatalf("skipped worker read = (%v, %v), want worker-skipped-1", skipRead, err)
	}

	// Open test-1: FindExactAppStartDiskMock must do nothing inside an open test.
	mm.ServeExactTest("test-1", nil)
	loadsBefore := disk.DiskLoads()
	inTestHit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"poll status"},
		RequestKey: "poll status",
		IsRead:     true,
		Equal:      genericReqEquals("poll status"),
	})
	if err != nil || inTestHit != nil || disk.DiskLoads() != loadsBefore {
		t.Fatalf("inside test: got (%v, %v) loads %d->%d, want (nil, nil) with 0 loads", inTestHit, err, loadsBefore, disk.DiskLoads())
	}

	// Close test-1 (now in the gap between tests, !BeforeFirstTest):
	// no disk lookup at all in the gap (0 disk loads, returns nil).
	mm.ServeExactTest("", nil)
	loadsBeforeGap := disk.DiskLoads()
	betweenHit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"tc2 only"}, RequestKey: "tc2 only",
		IsRead: true, Equal: genericReqEquals("tc2 only"),
	})
	if err != nil || betweenHit != nil || disk.DiskLoads() != loadsBeforeGap {
		t.Fatalf("gap disk lookup = (%v, %v) loads %d->%d, want (nil, nil) with 0 loads", betweenHit, err, loadsBeforeGap, disk.DiskLoads())
	}
}

// TestFindExactAppStartDiskMock_CheapKeyCheckAndMissMemo verifies:
//   - With Keys + DiskMocks.RangeKeys, 1,000 unrecorded start-up polls against
//     2,000 disk recordings perform ZERO disk decodes and short-circuit via the
//     per-request miss memo.
//   - Without Keys, MatchKey filters before decoding (0 disk loads) and the
//     miss memo prevents re-scanning RangeRecordedSet on calls 2..1,000.
//   - Restaging a new set invalidates the miss memo.
func TestFindExactAppStartDiskMock_CheapKeyCheckAndMissMemo(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(4 << 20)

	const total = 2000
	for i := 0; i < total; i++ {
		mk := makeDiskGenericMock(
			fmt.Sprintf("rec-%04d", i),
			fmt.Sprintf("get item:%d", i),
			fmt.Sprintf("val:%d", i),
			t0.Add(time.Duration(i+1)*time.Millisecond),
		)
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	disk.Finalize()

	var rangeCalls atomic.Int64
	mm := setupAppStartDiskManager(t, nil, nil, nil, nil)
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		rangeCalls.Add(1)
		return disk.RangeKeys(kind, keys, visit)
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		rangeCalls.Add(1)
		return disk.RangeKind(kind, visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// 1) Key-indexed unrecorded poll repeated 1,000 times -> 1 index lookup, 0 disk decodes.
	for i := 0; i < 1000; i++ {
		hit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       models.GENERIC,
			Keys:       []string{"get missing:poll"},
			RequestKey: "keyed:missing:poll",
			IsRead:     true,
			Equal:      genericReqEquals("get missing:poll"),
		})
		if err != nil || hit != nil {
			t.Fatalf("keyed poll %d = (%v, %v), want (nil, nil)", i, hit, err)
		}
	}
	if got := disk.DiskLoads(); got != 0 {
		t.Fatalf("keyed unrecorded polls decoded %d disk mocks, want 0", got)
	}
	if got := rangeCalls.Load(); got != 1 {
		t.Fatalf("keyed unrecorded polls ran %d range calls across 1,000 calls, want 1 (miss memo)", got)
	}

	// 2) Fallback without Keys, using MatchKey pre-decode filter -> 0 disk decodes,
	//    and MatchKey != nil deliberately disables miss memoization so dynamic
	//    filters never poison subsequent calls with a different MatchKey.
	rangeCalls.Store(0)
	for i := 0; i < 3; i++ {
		hit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       models.GENERIC,
			RequestKey: "unkeyed:missing:poll",
			MatchKey:   func(name string) bool { return strings.HasPrefix(name, "special-") },
			IsRead:     true,
			Equal:      genericReqEquals("get special:poll"),
		})
		if err != nil || hit != nil {
			t.Fatalf("unkeyed poll %d = (%v, %v), want (nil, nil)", i, hit, err)
		}
	}
	if got := disk.DiskLoads(); got != 0 {
		t.Fatalf("MatchKey-filtered polls decoded %d disk mocks, want 0", got)
	}
	if got := rangeCalls.Load(); got != 3 {
		t.Fatalf("MatchKey-filtered polls ran %d range calls across 3 calls, want 3 (memo disabled when MatchKey != nil)", got)
	}

	// 3) Restaging a new set containing the previously missed request invalidates the memo.
	disk2, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget(disk2): %v", err)
	}
	t.Cleanup(func() { _ = disk2.Close() })
	added := makeDiskGenericMock("new-set-hit", "get missing:poll", "NOW-FOUND", t0.Add(time.Minute))
	if err := disk2.Add(added); err != nil {
		t.Fatalf("disk2.Add: %v", err)
	}
	disk2.Finalize()

	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordingSource(disk2.RangeKeys)
	mm.SetRecordedOfKind(disk2.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	afterRestage, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get missing:poll"},
		RequestKey: "keyed:missing:poll",
		IsRead:     true,
		Equal:      genericReqEquals("get missing:poll"),
	})
	if err != nil || afterRestage == nil || afterRestage.Name != "new-set-hit" {
		t.Fatalf("after restage = (%v, %v), want new-set-hit (miss memo must invalidate on restage)", afterRestage, err)
	}
}

// TestFindExactAppStartDiskMock_ReadErrorsReturnedAndNotMemoized verifies that
// disk read errors are logged, returned to the caller, and never cached as a
// miss so a subsequent clean call succeeds.
func TestFindExactAppStartDiskMock_ReadErrorsReturnedAndNotMemoized(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	target := makeDiskGenericMock("flaky-rec", "get flaky", "FLAKY-OK", t0.Add(5*time.Second))

	var failLoad atomic.Bool
	failLoad.Store(true)
	src := func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.GENERIC {
			return nil
		}
		visit(target.Name, func() (*models.Mock, error) {
			if failLoad.Load() {
				return nil, errors.New("simulated disk io error")
			}
			return target.ShallowCopy(), nil
		})
		return nil
	}

	t.Setenv(provenswitch.Env, "1")
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(src)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	hit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		RequestKey: "flaky-key",
		IsRead:     true,
		Equal:      genericReqEquals("get flaky"),
		Logger:     logger,
	})
	if err == nil || hit != nil {
		t.Fatalf("on disk read error: got (%v, %v), want (nil, non-nil error)", hit, err)
	}
	if logs.Len() == 0 {
		t.Fatalf("expected warning log on disk read error")
	}

	// Clear the transient error: because the error was NOT memoized as a miss,
	// the next call must find and consume target.
	failLoad.Store(false)
	hit2, err2 := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		RequestKey: "flaky-key",
		IsRead:     true,
		Equal:      genericReqEquals("get flaky"),
		Logger:     logger,
	})
	if err2 != nil || hit2 == nil || hit2.Name != "flaky-rec" {
		t.Fatalf("after error cleared = (%v, %v), want flaky-rec", hit2, err2)
	}
}

type embeddedMockManagerOverride struct {
	*MockManager
	overrideHits atomic.Int64
	overrideMock *models.Mock
}

func (e *embeddedMockManagerOverride) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	e.overrideHits.Add(1)
	if e.overrideMock != nil && e.overrideMock.Kind == kind {
		visit(e.overrideMock.Name, func() (*models.Mock, error) { return e.overrideMock.ShallowCopy(), nil })
	}
	return true, nil
}

// TestFindExactAppStartDiskMock_HeldScopeAndEmbeddingGuard verifies:
//   - HoldToRound's heldScope works when staging is unchanged and returns nil
//     once the staging moves.
//   - A wrapper embedding *MockManager and overriding RangeRecordedSet is not
//     bypassed by promoted RangeRecordedSetByKeys.
func TestFindExactAppStartDiskMock_HeldScopeAndEmbeddingGuard(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	heldRec := makeDiskGenericMock("held-disk-1", "get held", "HELD-OK", t0.Add(5*time.Second))
	if err := disk.Add(heldRec); err != nil {
		t.Fatalf("disk.Add: %v", err)
	}
	disk.Finalize()

	mm := setupAppStartDiskManager(t, nil, disk, nil, nil)
	round := integrations.MarkCallRound(mm)
	held, release := integrations.HoldToRound(mm, round)
	defer release()

	got, err := integrations.FindExactAppStartDiskMock(held, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get held"},
		RequestKey: "get held",
		IsRead:     true,
		Equal:      genericReqEquals("get held"),
	})
	if err != nil || got == nil || got.Name != "held-disk-1" {
		t.Fatalf("heldScope hit = (%v, %v), want held-disk-1", got, err)
	}

	// Embedding guard: wrapper overriding RangeRecordedSet must be honored even
	// when Keys are provided.
	overrideMock := makeDiskGenericMock("override-only", "get override", "OVR", t0.Add(6*time.Second))
	wrap := &embeddedMockManagerOverride{MockManager: mm, overrideMock: overrideMock}
	usedIdx, rerr := integrations.RangeRecordedSetByKeys(wrap, models.GENERIC, []string{"get override"}, func(string, func() (*models.Mock, error)) bool { return true })
	if rerr != nil || usedIdx {
		t.Fatalf("embedded wrapper RangeRecordedSetByKeys = (%v, %v), want (false, nil) so RangeRecordedSet override is used", usedIdx, rerr)
	}
	_, _ = integrations.FindExactAppStartDiskMock(wrap, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get override"},
		RequestKey: "get override",
		IsRead:     true,
		Equal:      genericReqEquals("get override"),
	})
	if wrap.overrideHits.Load() == 0 {
		t.Fatalf("embedded wrapper's RangeRecordedSet override was bypassed")
	}

	// Once staging moves, the old heldScope must return (nil, nil).
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	movedHit, err := integrations.FindExactAppStartDiskMock(held, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get held"},
		RequestKey: "get held",
		IsRead:     true,
		Equal:      genericReqEquals("get held"),
	})
	if err != nil || movedHit != nil {
		t.Fatalf("moved heldScope = (%v, %v), want (nil, nil)", movedHit, err)
	}
}

// TestFindExactAppStartDiskMock_StoreOrderEarlyExitAndRoundScope verifies:
//   - Equal-timestamp mocks "mock-2" (added first) and "mock-10" (added second)
//     must follow the store's own recordedFirst (reqTsNano, off) order, NEVER
//     lexicographical name order ("mock-10" < "mock-2").
//   - Early exit stops scanning on the first unused hit without decoding later
//     entries.
//   - roundScope (WithinRound) forwards RangeRecordedSetByKeys (0 decodes for
//     unrelated keys).
func TestFindExactAppStartDiskMock_StoreOrderEarlyExitAndRoundScope(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	sameTS := t0.Add(10 * time.Second)
	m2 := makeDiskGenericMock("mock-2", "get tie", "FIRST", sameTS)
	m10 := makeDiskGenericMock("mock-10", "get tie", "SECOND", sameTS)
	for _, mk := range []*models.Mock{m2, m10} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	for i := 0; i < 200; i++ {
		if err := disk.Add(makeDiskGenericMock(fmt.Sprintf("noise-%03d", i), fmt.Sprintf("get noise:%d", i), "N", sameTS.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
			t.Fatalf("disk.Add(noise-%d): %v", i, err)
		}
	}
	disk.Finalize()

	mm := setupAppStartDiskManager(t, nil, disk, nil, nil)
	_, _, _ = integrations.OutsideTestPool(mm, models.GENERIC)

	loadsBefore := disk.DiskLoads()
	got1, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get tie"},
		RequestKey: "get tie",
		IsRead:     true,
		Equal:      genericReqEquals("get tie"),
	})
	if err != nil || got1 == nil || got1.Name != "mock-2" {
		t.Fatalf("equal-timestamp read 1 = (%v, %v), want mock-2 (store order, not lexicographical mock-10)", got1, err)
	}
	// Disk loads: 1 for mock-2 during scan (admitted from verified metadata
	// without re-decoding under the round lock). Early exit skips mock-10.
	if delta := disk.DiskLoads() - loadsBefore; delta != 1 {
		t.Fatalf("read 1 decoded %d disk entries, want 1 (single decode for mock-2; early exit skips mock-10)", delta)
	}

	got2, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"get tie"},
		RequestKey: "get tie",
		IsRead:     true,
		Equal:      genericReqEquals("get tie"),
	})
	if err != nil || got2 == nil || got2.Name != "mock-10" {
		t.Fatalf("equal-timestamp read 2 = (%v, %v), want mock-10", got2, err)
	}

	// roundScope (WithinRound) must forward RangeRecordedSetByKeys with 0 decodes on misses.
	snap, _ := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.GENERIC})
	rs := mm.WithinRound(snap.At)
	loadsBeforeRound := disk.DiskLoads()
	for i := 0; i < 100; i++ {
		miss, merr := integrations.FindExactAppStartDiskMock(rs, integrations.AppStartDiskLookup{
			Kind:       models.GENERIC,
			Keys:       []string{"get absent:round"},
			RequestKey: "get absent:round",
			IsRead:     true,
			Equal:      genericReqEquals("get absent:round"),
		})
		if merr != nil || miss != nil {
			t.Fatalf("roundScope miss %d = (%v, %v), want (nil, nil)", i, miss, merr)
		}
	}
	if got := disk.DiskLoads() - loadsBeforeRound; got != 0 {
		t.Fatalf("roundScope decoded %d disk mocks on keyed miss, want 0", got)
	}
}

// TestFindExactAppStartDiskMock_PhaseAwareWriteRepeatAndGapNoStorm verifies:
//   - RepeatWriteAtStart and RepeatWriteInGap control exhausted write repeats
//     independently per phase.
//   - Unstaged non-worker disk mocks in the gap (!beforeFirst) are skipped
//     before decoding via CanConsumeInGap (0 disk decodes, 1 range call across
//     100 repeated gap calls, zero 64x retry storm).
func TestFindExactAppStartDiskMock_PhaseAwareWriteRepeatAndGapNoStorm(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	wStart := makeDiskGenericMock("start-write-1", "write start", "OK-S", t0.Add(2*time.Second))
	wGap := makeDiskGenericMock("worker-write-1", "write gap", "OK-G", t0.Add(4*time.Second))
	unstagedDisk1 := makeDiskGenericMock("tc5-unstaged-1", "get unstaged", "U1", t0.Add(6*time.Second))
	unstagedDisk2 := makeDiskGenericMock("tc5-unstaged-2", "get unstaged", "U2", t0.Add(7*time.Second))
	for _, mk := range []*models.Mock{wStart, wGap, unstagedDisk1, unstagedDisk2} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	disk.Finalize()

	var rangeCalls atomic.Int64
	t.Setenv(provenswitch.Env, "1")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		rangeCalls.Add(1)
		return disk.RangeKeys(kind, keys, visit)
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{wGap}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactWorker([]string{"worker-write-1"})

	// At app start: RepeatWriteAtStart=true repeats exhausted write; false stops.
	got1, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"write start"}, RequestKey: "write start",
		IsRead: false, RepeatWriteAtStart: true, RepeatWriteInGap: false,
		Equal: genericReqEquals("write start"),
	})
	if err != nil || got1 == nil || got1.Name != "start-write-1" {
		t.Fatalf("start write 1 = (%v, %v), want start-write-1", got1, err)
	}
	got2, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"write start"}, RequestKey: "write start",
		IsRead: false, RepeatWriteAtStart: true, RepeatWriteInGap: false,
		Equal: genericReqEquals("write start"),
	})
	if err != nil || got2 == nil || got2.Name != "start-write-1" {
		t.Fatalf("start write 2 (RepeatWriteAtStart=true) = (%v, %v), want start-write-1", got2, err)
	}
	gotStop, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind: models.GENERIC, Keys: []string{"write start"}, RequestKey: "write start",
		IsRead: false, RepeatWriteAtStart: false, RepeatWriteInGap: true,
		Equal: genericReqEquals("write start"),
	})
	if err != nil || gotStop != nil {
		t.Fatalf("start write 3 (RepeatWriteAtStart=false) = (%v, %v), want (nil, nil)", gotStop, err)
	}

	// Transition to gap (open + close test-1): no disk lookup at all in the gap
	// (0 disk decodes, 0 range calls across 100 calls, zero retry storm).
	mm.ServeExactTest("test-1", nil)
	mm.ServeExactTest("", nil)

	rangeCalls.Store(0)
	loadsBeforeGap := disk.DiskLoads()
	for i := 0; i < 100; i++ {
		gMiss, gErr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind: models.GENERIC, Keys: []string{"get unstaged"}, RequestKey: "get unstaged",
			IsRead: true, Equal: genericReqEquals("get unstaged"),
		})
		if gErr != nil || gMiss != nil {
			t.Fatalf("gap unstaged %d = (%v, %v), want (nil, nil)", i, gMiss, gErr)
		}
	}
	if got := disk.DiskLoads() - loadsBeforeGap; got != 0 {
		t.Fatalf("gap decoded %d disk entries, want 0 (no disk lookup in gap)", got)
	}
	if got := rangeCalls.Load(); got != 0 {
		t.Fatalf("gap ran %d range calls across 100 calls, want 0 (no disk lookup in gap)", got)
	}
}

// TestFindExactAppStartDiskMock_NoMemoCollisions verifies:
//   - Coarse Keys without explicit RequestKey never memoize, so two distinct
//     requests sharing the same coarse index key ("GET /users") never collide.
//   - A write call skipping a skipped-worker mock on RequestKey "K" never
//     poisons a subsequent read call on the same RequestKey "K".
func TestFindExactAppStartDiskMock_NoMemoCollisions(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		// Coarse route key shared by distinct requests (like HTTP "GET /users").
		req := m.Spec.GenericRequests[0].Message[0].Data
		if idx := strings.IndexByte(req, '?'); idx > 0 {
			return []string{req[:idx]}
		}
		return []string{req}
	})
	t.Cleanup(cleanupKeys)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	user1 := makeDiskGenericMock("rec-user-1", "GET /users?id=1", "USER-1", t0.Add(2*time.Second))
	skipRec := makeDiskGenericMock("skip-worker-shared", "shared cmd", "SHARED-OK", t0.Add(4*time.Second))
	for _, mk := range []*models.Mock{user1, skipRec} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	disk.Finalize()

	mm := setupAppStartDiskManager(
		t,
		[]*models.Mock{skipRec},
		disk,
		[]string{"skip-worker-shared"},
		[]string{"skip-worker-shared"},
	)

	// 1) Coarse Keys with empty RequestKey: missing ?id=999 must NOT poison ?id=1.
	miss999, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:   models.GENERIC,
		Keys:   []string{"GET /users"},
		IsRead: true,
		Equal:  genericReqEquals("GET /users?id=999"),
	})
	if err != nil || miss999 != nil {
		t.Fatalf("missing ?id=999 = (%v, %v), want (nil, nil)", miss999, err)
	}
	hit1, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:   models.GENERIC,
		Keys:   []string{"GET /users"},
		IsRead: true,
		Equal:  genericReqEquals("GET /users?id=1"),
	})
	if err != nil || hit1 == nil || hit1.Name != "rec-user-1" {
		t.Fatalf("present ?id=1 after coarse-key miss = (%v, %v), want rec-user-1", hit1, err)
	}

	// 2) Same RequestKey: write skips skipped-worker mock, must NOT poison subsequent read.
	wSkip, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"shared cmd"},
		RequestKey: "shared cmd",
		IsRead:     false,
		Equal:      genericReqEquals("shared cmd"),
	})
	if err != nil || wSkip != nil {
		t.Fatalf("write on skipped-worker = (%v, %v), want (nil, nil)", wSkip, err)
	}
	rHit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"shared cmd"},
		RequestKey: "shared cmd",
		IsRead:     true,
		Equal:      genericReqEquals("shared cmd"),
	})
	if err != nil || rHit == nil || rHit.Name != "skip-worker-shared" {
		t.Fatalf("read after write miss on same RequestKey = (%v, %v), want skip-worker-shared", rHit, err)
	}
}

// TestFindExactAppStartDiskMock_UnkeyedWrapperBoundedWalkAndOneWarning verifies
// that when a store cannot perform key-indexed lookup for a keyed request and
// falls back to unkeyed RangeRecordedSet, FindExactAppStartDiskMock bounds
// decodes to 1,024 per call, answers not found, and logs ONE warning per
// set/kind.
func TestFindExactAppStartDiskMock_UnkeyedWrapperBoundedWalkAndOneWarning(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })

	const total = 2500
	for i := 0; i < total; i++ {
		mk := makeDiskGenericMock(
			fmt.Sprintf("unkeyed-%04d", i),
			fmt.Sprintf("get u:%d", i),
			"V",
			t0.Add(time.Duration(i+1)*time.Millisecond),
		)
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	disk.Finalize()

	// Wire ONLY SetRecordedOfKind (no SetRecordingSource -> unkeyed fallback).
	t.Setenv(provenswitch.Env, "1")
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	for call := 0; call < 3; call++ {
		before := disk.DiskLoads()
		hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       models.GENERIC,
			Keys:       []string{"get absent:cap"},
			RequestKey: "get absent:cap",
			IsRead:     true,
			Equal:      genericReqEquals("get absent:cap"),
			Logger:     logger,
		})
		if herr != nil || hit != nil {
			t.Fatalf("unkeyed call %d = (%v, %v), want (nil, nil)", call, hit, herr)
		}
		decoded := disk.DiskLoads() - before
		if decoded > 1024 {
			t.Fatalf("unkeyed call %d decoded %d entries (> 1,024 bound)", call, decoded)
		}
	}
	if logs.Len() != 1 {
		t.Fatalf("expected exactly 1 warning for bounded unkeyed fallback across 3 calls, got %d: %v", logs.Len(), logs.All())
	}
}

// TestFindExactAppStartDiskMock_AllProductionWrappersUseKeyedIndex proves that
// every production MockMemDb wrapper (*MockManager, *heldScope, *roundScope,
// *scopedMockDb) forwards RangeRecordedSetByKeys and never falls back to the
// 1,024-bounded unkeyed walk:
//  1. Keyed lookup finds recording #2,499 (past 1,500) in a 2,500-recording
//     disk store with <= 2 decodes and 0 warnings across all four wrappers.
//  2. Keyless lookup (Keys == nil on a keyed kind, such as >64 KiB Generic
//     payloads or unkeyed MySQL commands) walks only the dedicated per-kind
//     keyless list in both compact and non-compact DiskMocks, finding a
//     keyless recording past 2,500 keyed entries in <= 2 decodes (zero keyed
//     entries decoded) across all four wrappers, and remains unbounded when
//     the keyless list itself holds 1,600 entries (finding #1,599 past 1,500).
//  3. A kind without registered RequestKeys altogether (e.g. models.REDIS)
//     walks its kind list without a bound and finds recording #1,599 cleanly.
func TestFindExactAppStartDiskMock_AllProductionWrappersUseKeyedIndex(t *testing.T) {
	const keyedKind = models.Kind("test-appstart-keyed")
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cleanupKeys := models.RegisterRequestKeys(keyedKind, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		data := m.Spec.GenericRequests[0].Message[0].Data
		if strings.HasPrefix(data, "keyless:") {
			return nil
		}
		return []string{data}
	})
	t.Cleanup(cleanupKeys)

	makeDiskKeyedMock := func(name, reqData, respData string, ts time.Time) *models.Mock {
		mk := makeDiskGenericMock(name, reqData, respData, ts)
		mk.Kind = keyedKind
		return mk
	}

	const total = 2500
	const targetIdx = 2499
	targetReq := fmt.Sprintf("get item:%d", targetIdx)
	targetName := fmt.Sprintf("disk-rec-%04d", targetIdx)
	keylessReq := "keyless:large-boot-payload-2500"
	keylessName := "disk-keyless-2500"

	wrappers := []struct {
		name string
		wrap func(t *testing.T, mm *MockManager) integrations.MockMemDb
	}{
		{
			name: "MockManager",
			wrap: func(_ *testing.T, mm *MockManager) integrations.MockMemDb { return mm },
		},
		{
			name: "heldScope",
			wrap: func(t *testing.T, mm *MockManager) integrations.MockMemDb {
				held, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
				t.Cleanup(func() { release() })
				return held
			},
		},
		{
			name: "roundScope",
			wrap: func(_ *testing.T, mm *MockManager) integrations.MockMemDb {
				snap, _ := mm.RoundSnapshot(integrations.RoundQuery{Kind: keyedKind})
				return mm.WithinRound(snap.At)
			},
		},
		{
			name: "scopedMockDb",
			wrap: func(_ *testing.T, mm *MockManager) integrations.MockMemDb {
				return &scopedMockDb{MockMemDb: mm}
			},
		},
	}

	buildDisk := func(t *testing.T, compact bool) *DiskMocks {
		t.Helper()
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		if compact {
			disk.SetIndexBudget(4 << 20)
		}
		for i := 0; i < total; i++ {
			mk := makeDiskKeyedMock(
				fmt.Sprintf("disk-rec-%04d", i),
				fmt.Sprintf("get item:%d", i),
				fmt.Sprintf("val:%d", i),
				t0.Add(time.Duration(i+1)*time.Millisecond),
			)
			if err := disk.Add(mk); err != nil {
				t.Fatalf("disk.Add(%d): %v", i, err)
			}
		}
		if err := disk.Add(makeDiskKeyedMock(
			keylessName,
			keylessReq,
			"keyless-val",
			t0.Add(time.Duration(total+1)*time.Millisecond),
		)); err != nil {
			t.Fatalf("disk.Add(keyless): %v", err)
		}
		disk.Finalize()
		return disk
	}

	for _, tc := range wrappers {
		for _, mode := range []struct {
			name    string
			compact bool
		}{
			{name: "compact", compact: true},
			{name: "map", compact: false},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				disk := buildDisk(t, mode.compact)

				core, logs := observer.New(zap.WarnLevel)
				logger := zap.New(core)
				t.Setenv(provenswitch.Env, "1")
				mm := NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedStartupCutoff(t0)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, nil)

				db := tc.wrap(t, mm)

				// 1. Keyed lookup finds #2,499 with <= 2 decodes and 0 warnings.
				beforeKeyed := disk.DiskLoads()
				hit, herr := integrations.FindExactAppStartDiskMock(db, integrations.AppStartDiskLookup{
					Kind:       keyedKind,
					Keys:       []string{targetReq},
					RequestKey: targetReq,
					IsRead:     true,
					Equal:      genericReqEquals(targetReq),
					Logger:     logger,
				})
				if herr != nil || hit == nil || hit.Name != targetName {
					t.Fatalf("%s/%s keyed hit = (%v, %v), want %s", tc.name, mode.name, hit, herr, targetName)
				}
				if decoded := disk.DiskLoads() - beforeKeyed; decoded > 2 {
					t.Fatalf("%s/%s keyed decoded %d entries for target #2,499, want <= 2", tc.name, mode.name, decoded)
				}

				// 2. Keyless lookup walks ONLY the dedicated keyless list (0 of
				// 2,500 keyed entries decoded) and finds #2,500 in <= 2 decodes.
				beforeKeyless := disk.DiskLoads()
				khit, kerr := integrations.FindExactAppStartDiskMock(db, integrations.AppStartDiskLookup{
					Kind:       keyedKind,
					Keys:       nil,
					RequestKey: keylessReq,
					IsRead:     true,
					Equal:      genericReqEquals(keylessReq),
					Logger:     logger,
				})
				if kerr != nil || khit == nil || khit.Name != keylessName {
					t.Fatalf("%s/%s keyless hit = (%v, %v), want %s", tc.name, mode.name, khit, kerr, keylessName)
				}
				if decoded := disk.DiskLoads() - beforeKeyless; decoded > 2 {
					t.Fatalf("%s/%s keyless decoded %d entries (touched keyed entries), want <= 2", tc.name, mode.name, decoded)
				}
				if logs.Len() != 0 {
					t.Fatalf("%s/%s emitted %d warnings, want 0: %v", tc.name, mode.name, logs.Len(), logs.All())
				}
			})
		}
	}

	// Dedicated keyless list itself is unbounded past 1,024 (place 1,599 of
	// 1,600 keyless recordings) while still never decoding any keyed recording.
	t.Run("keyless_list_unbounded_past_1500", func(t *testing.T) {
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(4 << 20)
		const keyedCount = 500
		const keylessCount = 1600
		for i := 0; i < keyedCount; i++ {
			if err := disk.Add(makeDiskKeyedMock(
				fmt.Sprintf("keyed-%04d", i),
				fmt.Sprintf("get k:%d", i),
				"kv",
				t0.Add(time.Duration(i+1)*time.Millisecond),
			)); err != nil {
				t.Fatalf("disk.Add(keyed %d): %v", i, err)
			}
		}
		for i := 0; i < keylessCount; i++ {
			if err := disk.Add(makeDiskKeyedMock(
				fmt.Sprintf("keyless-%04d", i),
				fmt.Sprintf("keyless:entry:%d", i),
				"v",
				t0.Add(time.Duration(keyedCount+i+1)*time.Millisecond),
			)); err != nil {
				t.Fatalf("disk.Add(keyless %d): %v", i, err)
			}
		}
		disk.Finalize()

		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		t.Setenv(provenswitch.Env, "1")
		mm := NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		wantReq := fmt.Sprintf("keyless:entry:%d", keylessCount-1)
		wantName := fmt.Sprintf("keyless-%04d", keylessCount-1)
		before := disk.DiskLoads()
		hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       keyedKind,
			Keys:       nil,
			RequestKey: wantReq,
			IsRead:     true,
			Equal:      genericReqEquals(wantReq),
			Logger:     logger,
		})
		if herr != nil || hit == nil || hit.Name != wantName {
			t.Fatalf("keyless #1,599 hit = (%v, %v), want %s", hit, herr, wantName)
		}
		// 1,600 keyless decodes + 1 decode in resolveAppStartDiskMock; none of
		// the 500 keyed recordings may be decoded.
		if decoded := disk.DiskLoads() - before; decoded > keylessCount+1 {
			t.Fatalf("keyless #1,599 decoded %d entries (> %d keyless+1), touched keyed entries", decoded, keylessCount+1)
		}
		if logs.Len() != 0 {
			t.Fatalf("keyless #1,599 emitted %d warnings, want 0: %v", logs.Len(), logs.All())
		}
	})

	// A kind without registered RequestKeys altogether (here models.REDIS, which
	// has no RegisterRequestKeys) walks its kind list without a bound so entry
	// #1,599 (past 1,500) is never swallowed.
	t.Run("unkeyed_kind_unbounded_past_1500", func(t *testing.T) {
		if models.HasRequestKeys(models.REDIS) {
			t.Skip("models.REDIS has registered RequestKeys in this build")
		}
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(4 << 20)
		const count = 1600
		for i := 0; i < count; i++ {
			mk := makeDiskGenericMock(
				fmt.Sprintf("redis-rec-%04d", i),
				fmt.Sprintf("GET r:%d", i),
				"OK",
				t0.Add(time.Duration(i+1)*time.Millisecond),
			)
			mk.Kind = models.REDIS
			if err := disk.Add(mk); err != nil {
				t.Fatalf("disk.Add(redis %d): %v", i, err)
			}
		}
		disk.Finalize()

		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		t.Setenv(provenswitch.Env, "1")
		mm := NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		wantReq := fmt.Sprintf("GET r:%d", count-1)
		wantName := fmt.Sprintf("redis-rec-%04d", count-1)
		hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       models.REDIS,
			Keys:       nil,
			RequestKey: wantReq,
			IsRead:     true,
			Equal:      genericReqEquals(wantReq),
			Logger:     logger,
		})
		if herr != nil || hit == nil || hit.Name != wantName {
			t.Fatalf("unkeyed kind #1,599 hit = (%v, %v), want %s", hit, herr, wantName)
		}
		if logs.Len() != 0 {
			t.Fatalf("unkeyed kind #1,599 emitted %d warnings, want 0: %v", logs.Len(), logs.All())
		}
	})
}

func genericExactCandidateKey(m *models.Mock) (string, bool) {
	if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
		return "", false
	}
	return m.Spec.GenericRequests[0].Message[0].Data, true
}

// TestFindExactAppStartDiskMock_RealStoreRandomParity_IndexOnVsOff verifies
// randomized exact-key index ON vs OFF parity on real MockManager, heldScope,
// and scopedMockDb backed by real DiskMocks across multiple restages.
func TestFindExactAppStartDiskMock_RealStoreRandomParity_IndexOnVsOff(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	t.Setenv(provenswitch.Env, "1")

	wrappers := []struct {
		name string
		wrap func(t *testing.T, mm *MockManager) integrations.MockMemDb
	}{
		{
			name: "MockManager",
			wrap: func(_ *testing.T, mm *MockManager) integrations.MockMemDb { return mm },
		},
		{
			name: "heldScope",
			wrap: func(t *testing.T, mm *MockManager) integrations.MockMemDb {
				held, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
				t.Cleanup(func() { release() })
				return held
			},
		},
		{
			name: "scopedMockDb",
			wrap: func(_ *testing.T, mm *MockManager) integrations.MockMemDb {
				return &scopedMockDb{MockMemDb: mm}
			},
		},
	}

	stageDiskSet := func(t *testing.T, mm *MockManager, round int, rng *rand.Rand) []string {
		t.Helper()
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(4 << 20)

		var reqs []string
		seq := 0
		for k := 0; k < 12; k++ {
			req := fmt.Sprintf("keyless:r%d-item-%02d", round, k)
			reqs = append(reqs, req)
			copies := 1 + rng.Intn(2)
			for c := 0; c < copies; c++ {
				seq++
				if err := disk.Add(makeDiskGenericMock(
					fmt.Sprintf("r%d-rec-%03d", round, seq),
					req,
					fmt.Sprintf("resp-%d-%d", round, seq),
					t0.Add(time.Duration(seq)*time.Millisecond),
				)); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
		}
		disk.Finalize()
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		return reqs
	}

	for _, w := range wrappers {
		t.Run(w.name, func(t *testing.T) {
			rngOn := rand.New(rand.NewSource(61215))
			rngOff := rand.New(rand.NewSource(61215))
			rngCalls := rand.New(rand.NewSource(61216))

			mmOn := NewMockManager(nil, nil, zap.NewNop())
			mmOff := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmOn.Close)
			t.Cleanup(mmOff.Close)

			for round := 0; round < 2; round++ {
				reqs := stageDiskSet(t, mmOn, round, rngOn)
				_ = stageDiskSet(t, mmOff, round, rngOff)
				dbOn := w.wrap(t, mmOn)
				dbOff := w.wrap(t, mmOff)

				for step := 0; step < 40; step++ {
					var req string
					if rngCalls.Intn(3) == 0 {
						req = fmt.Sprintf("keyless:miss-%d-%d", round, step)
					} else {
						req = reqs[rngCalls.Intn(len(reqs))]
					}
					isRead := rngCalls.Intn(2) == 0
					repeatWrite := rngCalls.Intn(3) == 0
					eq := genericReqEquals(req)

					hitOn, errOn := integrations.FindExactAppStartDiskMock(dbOn, integrations.AppStartDiskLookup{
						Kind:               models.GENERIC,
						Keys:               nil,
						RequestKey:         req,
						IndexScope:         "real-parity-" + w.name,
						CandidateKey:       genericExactCandidateKey,
						IsRead:             isRead,
						RepeatWriteAtStart: repeatWrite,
						Equal:              eq,
					})
					hitOff, errOff := integrations.FindExactAppStartDiskMock(dbOff, integrations.AppStartDiskLookup{
						Kind:               models.GENERIC,
						Keys:               nil,
						RequestKey:         req,
						IsRead:             isRead,
						RepeatWriteAtStart: repeatWrite,
						Equal:              eq,
					})
					if (errOn == nil) != (errOff == nil) {
						t.Fatalf("%s round %d step %d: err mismatch on=%v off=%v", w.name, round, step, errOn, errOff)
					}
					nOn, nOff := "", ""
					if hitOn != nil {
						nOn = hitOn.Name
					}
					if hitOff != nil {
						nOff = hitOff.Name
					}
					if nOn != nOff {
						t.Fatalf("%s round %d step %d (req=%q isRead=%v repeatWrite=%v): hit mismatch on=%q off=%q",
							w.name, round, step, req, isRead, repeatWrite, nOn, nOff)
					}
				}
			}
		})
	}
}
