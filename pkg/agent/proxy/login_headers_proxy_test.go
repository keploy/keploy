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

	// A heldScope created before ResetForReplaySession must immediately fail
	// closed (return nil) after ResetForReplaySession, even before Set 2's
	// SetMocksWithWindow increments stagingEpoch.
	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	if integrations.LoginHeaderPairsFor(held) != p1 {
		t.Fatal("heldScope must expose session 1 LoginHeaderPairs before ResetForReplaySession")
	}

	// ResetForReplaySession must install a fresh LoginHeaderPairs so Set 1
	// bindings and noticeEmitted never leak into Set 2.
	mm.ResetForReplaySession()
	if got := integrations.LoginHeaderPairsFor(held); got != nil {
		t.Fatalf("heldScope from session 1 must return nil after ResetForReplaySession, got %p", got)
	}
	p2 := integrations.LoginHeaderPairsFor(scoped)
	if p2 == nil || p2 == p1 {
		t.Fatal("ResetForReplaySession must replace LoginHeaderPairs with a fresh instance")
	}
	if p2.IsRecordedTakenByOther("api.local:443", "x-vault-token", "rec-a", "live-b") {
		t.Fatal("session 2 must start with clean LoginHeaderPairs (no leakage from session 1)")
	}

	// TrackerAhead call held while MockManager's live view is still the pool
	// view (Test=="") must NOT be classified as OutsideTestView.
	mm.ServeExactPool("", nil)
	aheadCall := mm.MarkCallRound().WithTrackerAhead(true)
	heldAhead, _ := mm.HoldToRound(aheadCall)
	if integrations.OutsideTestView(heldAhead) {
		t.Fatal("heldScope with TrackerAhead=true must NOT report OutsideTestView=true")
	}
	scopedAhead := &scopedMockDb{MockMemDb: heldAhead}
	if integrations.OutsideTestView(scopedAhead) {
		t.Fatal("scopedMockDb wrapping TrackerAhead heldScope must NOT report OutsideTestView=true")
	}
}

// TestHeldScope_OutsideTestViewFrozenAcrossTestBoundary pins SITUATIONS-1224 S8:
// once a call starts on a heldScope, a mid-call test open or close that causes
// settled(false) to clear h.g.readIn NEVER flips integrations.OutsideTestView(held)
// or scopedMockDb wrapping it.
func TestHeldScope_OutsideTestViewFrozenAcrossTestBoundary(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())

	// Direction 1: call starts outside every test (pool view), then test-1
	// opens mid-call and settled(false) clears h.g.readIn.
	mm.ServeExactPool("", nil)
	outCall := mm.MarkCallRound()
	heldOut, _ := mm.HoldToRound(outCall)
	scopedOut := &scopedMockDb{MockMemDb: heldOut}
	if !integrations.OutsideTestView(heldOut) || !integrations.OutsideTestView(scopedOut) {
		t.Fatal("call starting on pool view must report OutsideTestView=true")
	}
	mm.ServeExactTest("test-1", nil)
	heldOut.(*heldScope).settled(false)
	if !integrations.OutsideTestView(heldOut) || !integrations.OutsideTestView(scopedOut) {
		t.Fatal("outside-test heldScope must stay OutsideTestView=true after test opens mid-call and settled(false)")
	}

	// Direction 2: call starts inside test-1, then test-1 closes (pool view)
	// mid-call and settled(false) clears h.g.readIn.
	inCall := mm.MarkCallRound()
	heldIn, _ := mm.HoldToRound(inCall)
	scopedIn := &scopedMockDb{MockMemDb: heldIn}
	if integrations.OutsideTestView(heldIn) || integrations.OutsideTestView(scopedIn) {
		t.Fatal("call starting inside test-1 must report OutsideTestView=false")
	}
	mm.ServeExactPool("", nil)
	heldIn.(*heldScope).settled(false)
	if integrations.OutsideTestView(heldIn) || integrations.OutsideTestView(scopedIn) {
		t.Fatal("in-test heldScope must stay OutsideTestView=false after test closes mid-call and settled(false)")
	}
}
