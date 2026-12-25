package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeBypassTestMock(name string, kind models.Kind, at time.Time, lifetime models.Lifetime) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: lifetime,
		},
	}
}

func containsMockName(mocks []*models.Mock, name string) bool {
	for _, m := range mocks {
		if m != nil && m.Name == name {
			return true
		}
	}
	return false
}

// TestLegacyExactBypass_NonStrictKindsBehaveLikeReleased proves that in default
// mode (KEPLOY_PROVEN unset), Couchbase, Memcached, HBase, and unknown custom
// kinds keep v3.13.23 store behavior even when exact serving is active in a
// mixed set with HTTP:
//  1. MarkMockAsUsed is idempotent (repeated in-test calls succeed, ConsumeRefused
//     never blocks) and does NOT bump RevisionByKind (no O(N^2) index rebuilds).
//  2. Run A (default strictMockWindow=true): test-2 sees ONLY test-2's own mock
//     in per-test reads plus startup/session mocks in reusable/startup reads,
//     never another test's per-test mock; HTTP stays strictly single-use & isolated.
//  3. Run B (lax staging / pointer-dedupe safety): even when owned mocks also
//     exist in staged trees, v.holds(name) prevents duplicate copies from
//     reappearing in GetUnFilteredMocksByKind / GetStartupMocksByKind while
//     other unheld staged mocks remain visible.
//  4. Evicting DeleteFilteredMock on an owned bypass mock still consumes once
//     (so a retrying delete-door parser cannot spin).
//  5. With exactViewVerify enabled, shownOf invariants hold without panic.
//  6. With KEPLOY_PROVEN=1, strict single-use refusal & isolation remain active.
func TestLegacyExactBypass_NonStrictKindsBehaveLikeReleased(t *testing.T) {
	kinds := []models.Kind{
		models.Kind("Couchbase"),
		models.Kind("Memcached"),
		models.Kind("HBase"),
		models.Kind("CustomUnknownProto"),
	}

	for _, kind := range kinds {
		t.Run(string(kind)+"_runA_default_strict_window", func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", "")
			prevVerify := exactViewVerify.Swap(true)
			t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

			t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
			startupBypass := makeBypassTestMock("mock-startup-"+string(kind), kind, t0.Add(-5*time.Second), models.LifetimePerTest)
			sessionBypass := makeBypassTestMock("mock-session-"+string(kind), kind, t0.Add(-4*time.Second), models.LifetimeSession)
			t1Bypass := makeBypassTestMock("mock-t1-"+string(kind), kind, t0.Add(1*time.Second), models.LifetimePerTest)
			t2Bypass := makeBypassTestMock("mock-t2-"+string(kind), kind, t0.Add(2*time.Second), models.LifetimePerTest)
			t1HTTP := makeBypassTestMock("mock-t1-http", models.HTTP, t0.Add(1*time.Second), models.LifetimePerTest)
			t2HTTP := makeBypassTestMock("mock-t2-http", models.HTTP, t0.Add(2*time.Second), models.LifetimePerTest)

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			mm.SetExactMatching(true)
			// Real StoreMocks stages ALL filtered mocks into the startup tree at
			// BaseTime (including test-1's and test-2's per-test mocks), while under
			// default strictMockWindow=true only unowned startup/session mocks are in p.pool.
			mm.SetMocksWithWindow(
				[]*models.Mock{startupBypass, t1Bypass, t2Bypass, t1HTTP, t2HTTP},
				[]*models.Mock{sessionBypass},
				models.BaseTime,
				time.Time{},
			)
			mm.ServeExactPool(models.PoolKeyNone, []string{startupBypass.Name, sessionBypass.Name})

			// Open test-1 owning t1HTTP + t1Bypass.
			mm.ServeExactTest("test-1", []*models.Mock{t1HTTP, t1Bypass})

			// Repeated MarkMockAsUsed inside test-1 succeeds twice with 0 RevisionByKind bumps.
			revBefore := mm.RevisionByKind(kind)
			if !mm.MarkMockAsUsed(*t1Bypass) {
				t.Fatalf("first MarkMockAsUsed(%s) = false, want true", t1Bypass.Name)
			}
			if revAfter1 := mm.RevisionByKind(kind); revAfter1 != revBefore {
				t.Fatalf("RevisionByKind(%s) bumped on MarkMockAsUsed: before=%d after=%d", kind, revBefore, revAfter1)
			}
			if !mm.MarkMockAsUsed(*t1Bypass) {
				t.Fatalf("second MarkMockAsUsed(%s) = false, want true (repeated call must not be refused)", t1Bypass.Name)
			}
			if revAfter2 := mm.RevisionByKind(kind); revAfter2 != revBefore {
				t.Fatalf("RevisionByKind(%s) bumped on 2nd MarkMockAsUsed: before=%d after=%d", kind, revBefore, revAfter2)
			}
			// Control: HTTP mock in the same test still enforces single-use refusal.
			if !mm.MarkMockAsUsed(*t1HTTP) {
				t.Fatalf("first MarkMockAsUsed(HTTP) = false, want true")
			}
			if mm.MarkMockAsUsed(*t1HTTP) || !integrations.ConsumeRefused(mm, t1HTTP.Name) {
				t.Fatalf("second MarkMockAsUsed(HTTP) should be refused under exact serving")
			}

			// Open test-2 owning t2HTTP + t2Bypass (Run A: repeated GET in test-2 must saturate on t2Bypass, never t1Bypass).
			mm.ServeExactTest("test-2", []*models.Mock{t2HTTP, t2Bypass})

			fltByKind, err := mm.GetFilteredMocksByKind(kind)
			if err != nil {
				t.Fatalf("GetFilteredMocksByKind: %v", err)
			}
			if !containsMockName(fltByKind, t2Bypass.Name) || containsMockName(fltByKind, t1Bypass.Name) {
				t.Fatalf("GetFilteredMocksByKind(%s) = %d mocks; want only %s, not %s", kind, len(fltByKind), t2Bypass.Name, t1Bypass.Name)
			}
			perTestUntyped, err := mm.GetPerTestMocksInWindow()
			if err != nil {
				t.Fatalf("GetPerTestMocksInWindow: %v", err)
			}
			if !containsMockName(perTestUntyped, t2Bypass.Name) || containsMockName(perTestUntyped, t1Bypass.Name) {
				t.Fatalf("GetPerTestMocksInWindow missing %s or leaked %s", t2Bypass.Name, t1Bypass.Name)
			}

			// Startup & session bypass mocks remain visible during test-2, while test-1's per-test mock is NOT leaked.
			unfByKind, err := mm.GetUnFilteredMocksByKind(kind)
			if err != nil {
				t.Fatalf("GetUnFilteredMocksByKind: %v", err)
			}
			if !containsMockName(unfByKind, startupBypass.Name) || !containsMockName(unfByKind, sessionBypass.Name) {
				t.Fatalf("GetUnFilteredMocksByKind(%s) missing startup/session bypass mocks", kind)
			}
			if containsMockName(unfByKind, t1Bypass.Name) || containsMockName(unfByKind, t2Bypass.Name) {
				t.Fatalf("Run A violation: GetUnFilteredMocksByKind(%s) leaked per-test mock (%s/%s) under strictMockWindow=true", kind, t1Bypass.Name, t2Bypass.Name)
			}

			sessUntyped, err := mm.GetSessionScopedMocks()
			if err != nil {
				t.Fatalf("GetSessionScopedMocks: %v", err)
			}
			if !containsMockName(sessUntyped, startupBypass.Name) || !containsMockName(sessUntyped, sessionBypass.Name) {
				t.Fatalf("GetSessionScopedMocks missing startup/session %s mocks", kind)
			}
			if containsMockName(sessUntyped, t1Bypass.Name) || containsMockName(sessUntyped, t2Bypass.Name) {
				t.Fatalf("Run A violation: GetSessionScopedMocks leaked per-test %s mock under strictMockWindow=true", kind)
			}
			if containsMockName(sessUntyped, t1HTTP.Name) {
				t.Fatalf("GetSessionScopedMocks leaked strict HTTP mock %s into test-2", t1HTTP.Name)
			}

			startupByKind, err := mm.GetStartupMocksByKind(kind)
			if err != nil {
				t.Fatalf("GetStartupMocksByKind: %v", err)
			}
			if !containsMockName(startupByKind, startupBypass.Name) {
				t.Fatalf("GetStartupMocksByKind(%s) hid startup mock %s during test-2", kind, startupBypass.Name)
			}
			if containsMockName(startupByKind, t1Bypass.Name) || containsMockName(startupByKind, t2Bypass.Name) {
				t.Fatalf("Run A violation: GetStartupMocksByKind(%s) leaked per-test mock (%s/%s) under strictMockWindow=true", kind, t1Bypass.Name, t2Bypass.Name)
			}
			startupUntyped, err := mm.GetStartupMocks()
			if err != nil {
				t.Fatalf("GetStartupMocks: %v", err)
			}
			if !containsMockName(startupUntyped, startupBypass.Name) {
				t.Fatalf("GetStartupMocks hid startup %s mock during test-2", kind)
			}
			if containsMockName(startupUntyped, t1Bypass.Name) || containsMockName(startupUntyped, t2Bypass.Name) {
				t.Fatalf("Run A violation: GetStartupMocks leaked per-test %s mock under strictMockWindow=true", kind)
			}

			// Repeated MarkMockAsUsed on test-2's mock saturates without refusal or rev bump.
			rev2 := mm.RevisionByKind(kind)
			if !mm.MarkMockAsUsed(*t2Bypass) {
				t.Fatalf("first MarkMockAsUsed(%s) in test-2 refused", t2Bypass.Name)
			}
			if !mm.MarkMockAsUsed(*t2Bypass) {
				t.Fatalf("second MarkMockAsUsed(%s) in test-2 refused", t2Bypass.Name)
			}
			if got := mm.RevisionByKind(kind); got != rev2 {
				t.Fatalf("RevisionByKind(%s) bumped in test-2: before=%d after=%d", kind, rev2, got)
			}
		})

		t.Run(string(kind)+"_runB_held_mocks_never_duplicated_in_staged_tiers", func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", "")
			prevVerify := exactViewVerify.Swap(true)
			t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

			t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
			mA := makeBypassTestMock("mock-a-"+string(kind), kind, t0.Add(1*time.Second), models.LifetimePerTest)
			mB := makeBypassTestMock("mock-b-"+string(kind), kind, t0.Add(2*time.Second), models.LifetimePerTest)
			mOther := makeBypassTestMock("mock-other-"+string(kind), kind, t0.Add(3*time.Second), models.LifetimePerTest)

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			mm.SetExactMatching(true)
			// Lax staging (strictMockWindow=false): all 3 mocks are staged in p.pool.
			mm.SetMocksWithWindow(
				[]*models.Mock{mA, mB, mOther},
				nil,
				models.BaseTime,
				time.Time{},
			)
			mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name, mB.Name, mOther.Name})

			// Open test-1 holding mA and mB (v.owned holds ShallowCopies of mA, mB).
			mm.ServeExactTest("test-1", []*models.Mock{mA, mB})

			// Run B: mA and mB MUST appear ONLY in per-test reads, NEVER duplicated in
			// GetUnFilteredMocksByKind or GetStartupMocksByKind (which would break pointer-dedupe
			// parsers like Couchbase into [A, B, A', B']). Meanwhile unheld mOther IS visible in lax mode.
			unf, err := mm.GetUnFilteredMocksByKind(kind)
			if err != nil {
				t.Fatalf("GetUnFilteredMocksByKind: %v", err)
			}
			if containsMockName(unf, mA.Name) || containsMockName(unf, mB.Name) {
				t.Fatalf("Run B violation: held mocks %s/%s duplicated in GetUnFilteredMocksByKind", mA.Name, mB.Name)
			}
			if !containsMockName(unf, mOther.Name) {
				t.Fatalf("lax staged unheld mock %s missing from GetUnFilteredMocksByKind", mOther.Name)
			}
			st, err := mm.GetStartupMocksByKind(kind)
			if err != nil {
				t.Fatalf("GetStartupMocksByKind: %v", err)
			}
			if containsMockName(st, mA.Name) || containsMockName(st, mB.Name) {
				t.Fatalf("Run B violation: held mocks %s/%s duplicated in GetStartupMocksByKind", mA.Name, mB.Name)
			}

			// Evicting DeleteFilteredMock on an owned bypass mock still consumes once
			// and removes it from subsequent per-test reads so a retrying delete-door
			// parser cannot re-pick the same mock and spin.
			if !mm.DeleteFilteredMock(*mA) {
				t.Fatalf("first DeleteFilteredMock(%s) = false, want true", mA.Name)
			}
			fltAfterDel, err := mm.GetFilteredMocksByKind(kind)
			if err != nil {
				t.Fatalf("GetFilteredMocksByKind after delete: %v", err)
			}
			if containsMockName(fltAfterDel, mA.Name) {
				t.Fatalf("evicting DeleteFilteredMock(%s) left mock visible in GetFilteredMocksByKind", mA.Name)
			}
			if mm.DeleteFilteredMock(*mA) {
				t.Fatalf("second DeleteFilteredMock(%s) = true, want false", mA.Name)
			}
		})

		t.Run(string(kind)+"_proven_on_stays_strict", func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", "1")
			t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
			t1Bypass := makeBypassTestMock("mock-proven-t1-"+string(kind), kind, t0.Add(1*time.Second), models.LifetimePerTest)

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			mm.SetExactMatching(true)
			mm.ServeExactTest("test-1", []*models.Mock{t1Bypass})

			if !mm.MarkMockAsUsed(*t1Bypass) {
				t.Fatalf("first MarkMockAsUsed under KEPLOY_PROVEN=1 = false, want true")
			}
			if mm.MarkMockAsUsed(*t1Bypass) {
				t.Fatalf("second MarkMockAsUsed under KEPLOY_PROVEN=1 = true, want false (strict single-use)")
			}
		})
	}
}

// TestLegacyExactBypass_UnscopedDeleteDoesNotHideUnknownKindInMockReplay verifies
// that in default mode (KEPLOY_PROVEN unset), an unscoped DeleteFilteredMock on
// an unknown kind during scoped mock replay (SetExactMatching(true), exactView == nil)
// does not hide its unfiltered copy across tiers.
func TestLegacyExactBypass_UnscopedDeleteDoesNotHideUnknownKindInMockReplay(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	kind := models.Kind("CustomUnknownProto")
	mkFlt := makeBypassTestMock("mock-unknown-1", kind, t0, models.LifetimePerTest)
	mkUnf := makeBypassTestMock("mock-unknown-1", kind, t0, models.LifetimePerTest)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetExactMatching(true)
	mm.exact.scopedSuite.Store(true)
	mm.SetFilteredMocks([]*models.Mock{mkFlt})
	mm.SetUnFilteredMocks([]*models.Mock{mkUnf})

	if !mm.DeleteFilteredMock(*mkFlt) {
		t.Fatalf("DeleteFilteredMock returned false, want true")
	}
	unf, err := mm.GetUnFilteredMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetUnFilteredMocksByKind: %v", err)
	}
	if !containsMockName(unf, mkUnf.Name) {
		t.Fatalf("unscoped DeleteFilteredMock hid unfiltered copy of unknown kind %s", kind)
	}
}
