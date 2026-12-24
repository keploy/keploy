package proxy

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMockManagerAndScopedMockDb_LoginHeaderPairsResetPerSession(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()

	scoped := &scopedMockDb{MockMemDb: mm}
	if !integrations.HasLoginHeaderPairStore(scoped) {
		t.Fatal("scopedMockDb must implement integrations.LoginHeaderPairStore")
	}
	p1 := integrations.LoginHeaderPairsFor(scoped)
	if p1 == nil {
		t.Fatal("scopedMockDb.LoginHeaderPairs() returned nil")
	}
	if p1 != integrations.LoginHeaderPairsFor(mm) {
		t.Fatal("scopedMockDb must forward MockManager's LoginHeaderPairs instance")
	}

	idx, tier := p1.Select("api.local:443", [][]models.LoginHeaderDiff{
		{{Header: "x-vault-token", Recorded: "rec-a", Live: "live-a"}},
		{{Header: "x-vault-token", Recorded: "rec-b", Live: "live-a"}},
	})
	if tier != models.LoginHeaderTierFree || len(idx) != 1 || idx[0] != 0 {
		t.Fatalf("session 1 bind = (%v, %v), want ([0], Free)", idx, tier)
	}
	if !p1.IsRecordedTakenByOther("api.local:443", "x-vault-token", "rec-a", "live-b") {
		t.Fatal("expected rec-a to be taken by live-a in session 1")
	}

	// ResetForReplaySession must install a fresh LoginHeaderPairs so Set 1
	// bindings and noticeEmitted never leak into Set 2.
	mm.ResetForReplaySession()
	p2 := integrations.LoginHeaderPairsFor(scoped)
	if p2 == nil || p2 == p1 {
		t.Fatal("ResetForReplaySession must replace LoginHeaderPairs with a fresh instance")
	}
	if p2.IsRecordedTakenByOther("api.local:443", "x-vault-token", "rec-a", "live-b") {
		t.Fatal("session 2 must start with clean LoginHeaderPairs (no leakage from session 1)")
	}
}
