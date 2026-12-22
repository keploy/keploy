package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

func TestMockManager_ExactSharedPool(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mk1 := &models.Mock{
		Name: "mock-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	mk2 := &models.Mock{
		Name: "mock-2",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2*time.Second + 5*time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}

	mm := stagedManager(t, []*models.Mock{mk1, mk2}, nil)

	// Without sharedPool, an open test with empty Owned sees neither mock.
	mm.SetExactSharedPool(false)
	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2"})
	mm.ServeExactTest("test-1", nil)
	if got, err := mm.GetPerTestMocksInWindow(); err != nil || len(got) != 0 {
		t.Fatalf("without sharedPool: got %d mocks (err=%v), want 0", len(got), err)
	}

	// With sharedPool enabled, open tests see the staged pool mocks (including
	// via keyed reads), and each data-plane mock is consumed at most once
	// across the entire staging.
	mm.SetExactSharedPool(true)
	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2"})
	mm.ServeExactTest("test-1", nil)

	got, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("with sharedPool: got %d per-test mocks, want 2", len(got))
	}

	ix := &integrations.MockIndex{
		Keys: func(mk *models.Mock) []string { return []string{string(mk.Kind)} },
	}
	var keyedNames []string
	if err := mm.RangePerTestMocksWithKey(ix, string(models.HTTP), func(mk *models.Mock) bool {
		keyedNames = append(keyedNames, mk.Name)
		return true
	}); err != nil {
		t.Fatalf("RangePerTestMocksWithKey: %v", err)
	}
	if len(keyedNames) != 2 {
		t.Fatalf("keyed sharedPool read got %v, want 2 mocks", keyedNames)
	}

	// Consume mock-1 inside test-1; it must disappear immediately and stay spent
	// in test-2 (atomic one-shot consumption across open tests).
	if !mm.DeleteFilteredMock(*got[0]) {
		t.Fatalf("expected first consume of %s to succeed", got[0].Name)
	}
	if mm.DeleteFilteredMock(*got[0]) {
		t.Fatalf("expected second consume of %s to be refused (one-shot)", got[0].Name)
	}

	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2"})
	mm.ServeExactTest("test-2", nil)
	got2, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow in test-2: %v", err)
	}
	if len(got2) != 1 || got2[0].Name != "mock-2" {
		t.Fatalf("in test-2 after mock-1 spent: got %d mocks (%v), want [mock-2]", len(got2), got2)
	}

	// Disabling sharedPool restores strict per-test isolation.
	mm.SetExactSharedPool(false)
	mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2"})
	mm.ServeExactTest("test-3", nil)
	if got3, err := mm.GetPerTestMocksInWindow(); err != nil || len(got3) != 0 {
		t.Fatalf("after disabling sharedPool: got %d mocks (err=%v), want 0", len(got3), err)
	}
}
