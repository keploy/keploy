package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

// TestP2515_Fix3_SharedPoolOwnershipAndSnapshot verifies that under explicit
// disableMapping (SetExactSharedPool(true)), unspent shared-pool per-test
// mocks are recognized as owned by the open test in OwnedByOpenTest,
// ServeOwnerOf, and RoundSnapshot.OwnedByOpenTest (so learn can pair them
// uniquely), while SetExactSharedPool(false) preserves strict per-test
// isolation and worker/background mocks never become OwnerTest.
func TestP2515_Fix3_SharedPoolOwnershipAndSnapshot(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mk1 := &models.Mock{
		Name: "mock-shared-1",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	mkUnlisted := &models.Mock{
		Name: "mock-unlisted",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}

	mm := stagedManager(t, []*models.Mock{mk1, mkUnlisted}, nil)

	// Counter-test: with SetExactSharedPool(false), an open test with empty
	// Owned does NOT own pool mocks in OwnedByOpenTest, ServeOwnerOf, or
	// RoundSnapshot.
	mm.SetExactSharedPool(false)
	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-shared-1"})
	mm.ServeExactTest("test-1", nil)

	if mm.OwnedByOpenTest(mk1) {
		t.Fatalf("sharedPool=false: OwnedByOpenTest(mk1) = true, want false")
	}
	if got := mm.ServeOwnerOf(mk1); got != learn.OwnerOther {
		t.Fatalf("sharedPool=false: ServeOwnerOf(mk1) = %v, want OwnerOther", got)
	}
	snapOff, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.PostgresV3})
	if !ok {
		t.Fatalf("sharedPool=false: RoundSnapshot returned ok=false")
	}
	if snapOff.OwnedByOpenTest(mk1) {
		t.Fatalf("sharedPool=false: RoundSnapshot.OwnedByOpenTest(mk1) = true, want false")
	}

	// Positive: with SetExactSharedPool(true), mk1 (in shared pool) is owned
	// by the open test across all 3 ownership APIs, while mkUnlisted is not.
	mm.SetExactSharedPool(true)
	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-shared-1"})
	mm.ServeExactTest("test-1", nil)

	if !mm.OwnedByOpenTest(mk1) {
		t.Fatalf("sharedPool=true: OwnedByOpenTest(mk1) = false, want true")
	}
	if mm.OwnedByOpenTest(mkUnlisted) {
		t.Fatalf("sharedPool=true: OwnedByOpenTest(mkUnlisted) = true, want false")
	}
	if got := mm.ServeOwnerOf(mk1); got != learn.OwnerTest {
		t.Fatalf("sharedPool=true: ServeOwnerOf(mk1) = %v, want OwnerTest", got)
	}
	if got := mm.ServeOwnerOf(mkUnlisted); got != learn.OwnerOther {
		t.Fatalf("sharedPool=true: ServeOwnerOf(mkUnlisted) = %v, want OwnerOther", got)
	}
	snapOn, ok := mm.RoundSnapshot(integrations.RoundQuery{Kind: models.PostgresV3})
	if !ok {
		t.Fatalf("sharedPool=true: RoundSnapshot returned ok=false")
	}
	if !snapOn.OwnedByOpenTest(mk1) {
		t.Fatalf("sharedPool=true: RoundSnapshot.OwnedByOpenTest(mk1) = false, want true (owner=%v)", snapOn.Owner(mk1))
	}
	if snapOn.OwnedByOpenTest(mkUnlisted) {
		t.Fatalf("sharedPool=true: RoundSnapshot.OwnedByOpenTest(mkUnlisted) = true, want false")
	}

	// Counter-test: when no test is open (pool view), OwnedByOpenTest is false.
	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-shared-1"})
	if mm.OwnedByOpenTest(mk1) {
		t.Fatalf("no open test: OwnedByOpenTest(mk1) = true, want false")
	}
	if got := mm.ServeOwnerOf(mk1); got != learn.OwnerUnknown {
		t.Fatalf("no open test: ServeOwnerOf(mk1) = %v, want OwnerUnknown", got)
	}
}

// TestP2515_Fix4_ExplicitLifetimeSessionBeforeFirstTest verifies that explicit
// non-derived lifetime: session mocks are visible before test 1 (pool view) via
// both unkeyed (GetSessionMocks) and keyed (RangeSessionMocksWithKey) reads and
// pass exactViewVerify, while LifetimePerTest mocks are NEVER exposed before
// test 1 and explicit LifetimeSession mocks are NEVER leaked into an open test.
func TestP2515_Fix4_ExplicitLifetimeSessionBeforeFirstTest(t *testing.T) {
	prevVerify := exactViewVerify.Swap(true)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	explicitSess := &models.Mock{
		Name: "mock-explicit-session",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: false,
		},
	}
	derivedSess := &models.Mock{
		Name: "mock-derived-session",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
		},
	}
	perTest := &models.Mock{
		Name: "mock-per-test",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: base.Add(3 * time.Second),
			ResTimestampMock: base.Add(3*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: false,
		},
	}

	mm := stagedManager(t, []*models.Mock{perTest}, []*models.Mock{explicitSess, derivedSess})

	// Before test 1: empty pool slice (no startup pool names listed).
	mm.ServeExactPool(models.PoolKeyNone, nil)

	sessMocks, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks before test 1: %v", err)
	}
	hasName := func(ms []*models.Mock, name string) bool {
		for _, mk := range ms {
			if mk != nil && mk.Name == name {
				return true
			}
		}
		return false
	}
	if !hasName(sessMocks, "mock-explicit-session") {
		t.Fatalf("before test 1: expected explicit lifetime:session mock in GetSessionMocks, got %v", sessMocks)
	}
	if hasName(sessMocks, "mock-derived-session") {
		t.Fatalf("before test 1: derived lifetime:session mock must NOT be auto-exposed outside pool")
	}
	if hasName(sessMocks, "mock-per-test") {
		t.Fatalf("before test 1: per-test mock must NEVER be exposed before test 1")
	}

	ix := &integrations.MockIndex{
		Keys: func(mk *models.Mock) []string { return []string{string(mk.Kind)} },
	}
	var keyed []*models.Mock
	if err := mm.RangeSessionMocksWithKey(ix, string(models.PostgresV3), func(mk *models.Mock) bool {
		keyed = append(keyed, mk)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey before test 1: %v", err)
	}
	if !hasName(keyed, "mock-explicit-session") || hasName(keyed, "mock-derived-session") || hasName(keyed, "mock-per-test") {
		t.Fatalf("keyed read before test 1: got %v, want only [mock-explicit-session]", keyed)
	}

	// Counter-test: once a test opens, explicit lifetime:session mocks NOT in
	// its scope must NOT leak into the open test (preserves pass1/strict scoping).
	mm.ServeExactTest("test-1", []*models.Mock{perTest})
	inTestSess, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks inside open test: %v", err)
	}
	if hasName(inTestSess, "mock-explicit-session") {
		t.Fatalf("inside open test: unnamed explicit lifetime:session mock leaked into GetSessionMocks")
	}
	var inTestKeyed []*models.Mock
	if err := mm.RangeSessionMocksWithKey(ix, string(models.PostgresV3), func(mk *models.Mock) bool {
		inTestKeyed = append(inTestKeyed, mk)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey inside open test: %v", err)
	}
	if hasName(inTestKeyed, "mock-explicit-session") {
		t.Fatalf("inside open test: unnamed explicit lifetime:session mock leaked into keyed read")
	}
}
