package models

import (
	"slices"
	"sync"
	"testing"
)

func TestIsLoginHeaderExplicitClosedList(t *testing.T) {
	wantAllowed := []string{
		"authorization",
		"Authorization",
		"proxy-authorization",
		"Proxy-Authorization",
		"x-api-key",
		"X-Api-Key",
		"api-key",
		"x-auth-token",
		"x-vault-token",
		"X-Vault-Token",
		"x-consul-token",
		"private-token",
		"x-gitlab-token",
		"x-goog-api-key",
		"x-amz-security-token",
	}
	for _, h := range wantAllowed {
		if !IsLoginHeader(h) {
			t.Errorf("IsLoginHeader(%q) = false, want true", h)
		}
	}

	// Continuation, page, next, sync, and arbitrary *-token headers decide the
	// response and must NEVER be matched by substring ("contains token").
	wantRefused := []string{
		"",
		"x-ms-continuation",
		"continuation-token",
		"x-continuation-token",
		"x-page-token",
		"page-token",
		"x-next-token",
		"next-token",
		"x-sync-token",
		"sync-token",
		"x-csrf-token",
		"x-custom-token",
		"cookie",
		"x-tenant-id",
	}
	for _, h := range wantRefused {
		if IsLoginHeader(h) {
			t.Errorf("IsLoginHeader(%q) = true, want false", h)
		}
	}
}

func TestLoginHeaderPairs_ExactFixedPairBijectivityAndRollback(t *testing.T) {
	p := NewLoginHeaderPairs()

	// (a) Exact value wins even when another candidate appears earlier.
	idx, tier := p.Select("api.local:443", [][]LoginHeaderDiff{
		{{Header: "x-vault-token", Recorded: "rec-a", Live: "rec-b"}},
		nil,
	})
	if tier != LoginHeaderTierExact || !slices.Equal(idx, []int{1}) {
		t.Fatalf("exact tier = (%v, %v), want ([1], Exact)", idx, tier)
	}
	// Recording exact match reserves rec-b <-> rec-b so a renewed second user
	// cannot steal rec-b while rec-a is free.
	p.RecordExact("api.local:443", []LoginHeaderDiff{{Header: "x-vault-token", Recorded: "rec-b", Live: "rec-b"}})
	idx, tier = p.Select("api.local:443", [][]LoginHeaderDiff{
		{{Header: "x-vault-token", Recorded: "rec-b", Live: "live-renewed"}},
		{{Header: "x-vault-token", Recorded: "rec-a", Live: "live-renewed"}},
	})
	if tier != LoginHeaderTierFree || !slices.Equal(idx, []int{1}) {
		t.Fatalf("renewed user after exact rec-b = (%v, %v), want ([1], Free)", idx, tier)
	}

	// (b) Strict bijectivity: Alice bound to rec-alice never steals unbound
	// rec-bob on another call, leaving rec-bob free for Bob.
	p2 := NewLoginHeaderPairs()
	candsFor := func(live string) [][]LoginHeaderDiff {
		return [][]LoginHeaderDiff{
			{{Header: "authorization", Recorded: "Bearer rec-alice", Live: live}},
			{{Header: "authorization", Recorded: "Bearer rec-bob", Live: live}},
		}
	}
	idx, tier, rb := p2.Reserve("api.local:443", candsFor("Bearer live-alice"))
	if tier != LoginHeaderTierFree || !slices.Equal(idx, []int{0}) || rb == nil {
		t.Fatalf("alice reserve = (%v, %v, rb=%v), want ([0], Free, non-nil)", idx, tier, rb != nil)
	}
	// Rollback frees rec-alice again.
	rb()
	if p2.IsRecordedTakenByOther("api.local:443", "authorization", "Bearer rec-alice", "Bearer live-bob") {
		t.Fatalf("rec-alice must be free after rollback")
	}
	// Bind Alice for real.
	idx, tier = p2.Select("api.local:443", candsFor("Bearer live-alice"))
	if tier != LoginHeaderTierFree || !slices.Equal(idx, []int{0}) {
		t.Fatalf("alice first = (%v, %v), want ([0], Free)", idx, tier)
	}
	// Alice calls an endpoint where only rec-bob is left: must NOT bind
	// rec-bob to live-alice (falls back to (c) without stealing rec-bob).
	_, tier = p2.Select("api.local:443", [][]LoginHeaderDiff{
		{{Header: "authorization", Recorded: "Bearer rec-bob", Live: "Bearer live-alice"}},
	})
	if tier != LoginHeaderTierFallback {
		t.Fatalf("already-bound alice on rec-bob-only = %v, want Fallback", tier)
	}
	// Bob arrives: rec-bob is STILL free for Bob!
	idx, tier = p2.Select("api.local:443", candsFor("Bearer live-bob"))
	if tier != LoginHeaderTierFree || !slices.Equal(idx, []int{1}) {
		t.Fatalf("bob first = (%v, %v), want ([1], Free)", idx, tier)
	}
	idx, tier = p2.Select("api.local:443", candsFor("Bearer live-alice"))
	if tier != LoginHeaderTierPaired || !slices.Equal(idx, []int{0}) {
		t.Fatalf("alice second = (%v, %v), want ([0], Paired)", idx, tier)
	}
	idx, tier = p2.Select("api.local:443", candsFor("Bearer live-bob"))
	if tier != LoginHeaderTierPaired || !slices.Equal(idx, []int{1}) {
		t.Fatalf("bob second = (%v, %v), want ([1], Paired)", idx, tier)
	}

	// (c) Third renewed token with no free recorded value left: recorded order
	// + exactly one notice per set.
	idx, tier = p2.Select("api.local:443", candsFor("Bearer live-carol"))
	if tier != LoginHeaderTierFallback || !slices.Equal(idx, []int{0, 1}) {
		t.Fatalf("carol fallback = (%v, %v), want ([0 1], Fallback)", idx, tier)
	}
	if !p2.EmitFallbackNoticeOnce() {
		t.Fatalf("first EmitFallbackNoticeOnce() = false, want true")
	}
	if p2.EmitFallbackNoticeOnce() {
		t.Fatalf("second EmitFallbackNoticeOnce() = true, want false (one notice per set)")
	}
}

func TestLoginHeaderPairs_ConcurrentTwoUsersStayDistinct(t *testing.T) {
	p := NewLoginHeaderPairs()
	var wg sync.WaitGroup
	got := make([]int, 2)
	tokens := []string{"Bearer live-u1", "Bearer live-u2"}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			idx, _ := p.Select("svc.local:80", [][]LoginHeaderDiff{
				{{Header: "authorization", Recorded: "Bearer rec-1", Live: tokens[slot]}},
				{{Header: "authorization", Recorded: "Bearer rec-2", Live: tokens[slot]}},
			})
			got[slot] = idx[0]
		}(i)
	}
	wg.Wait()
	if got[0] == got[1] {
		t.Fatalf("concurrent users collided on same recorded candidate: got=%v", got)
	}
}

func TestLoginHeaderPairs_NormalizesHeaderCaseInReserveAndRecordExact(t *testing.T) {
	p := NewLoginHeaderPairs()
	// RecordExact with mixed-case "Authorization" must reserve against
	// lowercase "authorization" in Reserve.
	_ = p.RecordExact("API.LOCAL:443", []LoginHeaderDiff{
		{Header: "Authorization", Recorded: "Bearer exact-alice", Live: "Bearer exact-alice"},
	})
	idx, tier, _ := p.Reserve("api.local:443", [][]LoginHeaderDiff{
		{{Header: "authorization", Recorded: "Bearer exact-alice", Live: "Bearer live-bob"}},
		{{Header: "authorization", Recorded: "Bearer rec-bob", Live: "Bearer live-bob"}},
	})
	if tier != LoginHeaderTierFree || len(idx) != 1 || idx[0] != 1 {
		t.Fatalf("mixed-case RecordExact failed to reserve against lowercase Reserve: idx=%v tier=%v", idx, tier)
	}
	// Existing pair looked up with mixed-case "X-API-Key" must match "x-api-key".
	idx2, tier2, _ := p.Reserve("api.local:443", [][]LoginHeaderDiff{
		{{Header: "X-API-Key", Recorded: "k-rec-1", Live: "k-live-1"}},
		{{Header: "X-API-Key", Recorded: "k-rec-2", Live: "k-live-1"}},
	})
	if tier2 != LoginHeaderTierFree || len(idx2) != 1 || idx2[0] != 0 {
		t.Fatalf("initial X-API-Key reserve: idx=%v tier=%v", idx2, tier2)
	}
	idx3, tier3, _ := p.Reserve("api.local:443", [][]LoginHeaderDiff{
		{{Header: "x-api-key", Recorded: "k-rec-2", Live: "k-live-1"}},
		{{Header: "x-api-key", Recorded: "k-rec-1", Live: "k-live-1"}},
	})
	if tier3 != LoginHeaderTierPaired || len(idx3) != 1 || idx3[0] != 1 {
		t.Fatalf("lowercase lookup of mixed-case X-API-Key binding: idx=%v tier=%v, want [1] Paired", idx3, tier3)
	}

	// Bidirectional conflict check: live-1 is paired to k-rec-1, so pairing
	// live-1 against an UNBOUND k-rec-99 must report conflict=true.
	if !p.IsRecordedTakenByOther("api.local:443", "x-api-key", "k-rec-99", "k-live-1") {
		t.Fatalf("expected liveToRec conflict when k-live-1 is already bound to k-rec-1")
	}
	// Outside-of-test notice emits once per LoginHeaderPairs instance.
	if !p.EmitOutsideTestNoticeOnce() || p.EmitOutsideTestNoticeOnce() {
		t.Fatalf("EmitOutsideTestNoticeOnce must return true once then false")
	}
	// Nil-receiver safety.
	var nilPairs *LoginHeaderPairs
	if nilPairs.EmitFallbackNoticeOnce() || nilPairs.EmitOutsideTestNoticeOnce() {
		t.Fatalf("nil LoginHeaderPairs must return false for notice emitters")
	}
	if nilPairs.RecordExact("api.local", []LoginHeaderDiff{{Header: "authorization", Recorded: "a", Live: "a"}}) != nil {
		t.Fatalf("nil RecordExact must return nil")
	}
}

func TestLoginHeaderPairs_ReservePreferenceAdvancesWhenPairedExhausted(t *testing.T) {
	p := NewLoginHeaderPairs()
	diffs := [][]LoginHeaderDiff{
		{{Header: "authorization", Recorded: "Bearer rec-A1", Live: "Bearer live-L"}},
		{{Header: "authorization", Recorded: "Bearer rec-A2", Live: "Bearer live-L"}},
	}

	// Call 1: both unserved -> live-L binds rec-A1.
	idx1, tier1, _, walk1 := p.ReservePreference("api.local", diffs, []bool{true, true})
	if tier1 != LoginHeaderTierFree || walk1 || len(idx1) != 1 || idx1[0] != 0 {
		t.Fatalf("call 1 = (%v, %v, walk=%v), want ([0], Free, false)", idx1, tier1, walk1)
	}

	// Call 2: rec-A1 already served, rec-A2 unserved and free of any other live
	// token -> live-L advances to rec-A2 with rollback restoring rec-A1 on fail.
	idx2, tier2, rb2, walk2 := p.ReservePreference("api.local", diffs, []bool{false, true})
	if tier2 != LoginHeaderTierFree || walk2 || len(idx2) != 1 || idx2[0] != 1 {
		t.Fatalf("call 2 = (%v, %v, walk=%v), want ([1], Free, false)", idx2, tier2, walk2)
	}
	// Rollback undoes rec-A2 claim cleanly so another user could claim it.
	if rb2 == nil {
		t.Fatal("call 2 rollback must be non-nil")
	}
	rb2()
	// Re-acquire rec-A2 for live-L.
	idx2b, tier2b, _, walk2b := p.ReservePreference("api.local", diffs, []bool{false, true})
	if tier2b != LoginHeaderTierFree || walk2b || len(idx2b) != 1 || idx2b[0] != 1 {
		t.Fatalf("call 2b = (%v, %v, walk=%v), want ([1], Free, false)", idx2b, tier2b, walk2b)
	}

	// Call 3: all served -> walkAll=true in recorded order so cursor saturates on last.
	idx3, _, _, walk3 := p.ReservePreference("api.local", diffs, []bool{false, false})
	if !walk3 || len(idx3) != 2 || idx3[0] != 0 || idx3[1] != 1 {
		t.Fatalf("call 3 = (%v, walk=%v), want ([0 1], true)", idx3, walk3)
	}

	// Separate user live-M cannot steal rec-A1 or rec-A2 while rec-B is free.
	diffsM := [][]LoginHeaderDiff{
		{{Header: "authorization", Recorded: "Bearer rec-A1", Live: "Bearer live-M"}},
		{{Header: "authorization", Recorded: "Bearer rec-A2", Live: "Bearer live-M"}},
		{{Header: "authorization", Recorded: "Bearer rec-B", Live: "Bearer live-M"}},
	}
	idxM, tierM, _, walkM := p.ReservePreference("api.local", diffsM, []bool{true, true, true})
	if tierM != LoginHeaderTierFree || walkM || len(idxM) != 1 || idxM[0] != 2 {
		t.Fatalf("user M = (%v, %v, walk=%v), want ([2], Free, false)", idxM, tierM, walkM)
	}
}
