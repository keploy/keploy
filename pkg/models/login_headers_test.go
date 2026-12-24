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
