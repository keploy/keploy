package models

import (
	"reflect"
	"sync"
	"testing"
)

func TestRequestMeaningHeaders_ExactListAndCompare(t *testing.T) {
	want := []string{
		"x-amz-target",
		"soapaction",
		"x-http-method-override",
		"range",
		"content-range",
		"x-amz-copy-source",
		"content-type",
	}
	if !reflect.DeepEqual(RequestMeaningHeaders, want) {
		t.Fatalf("RequestMeaningHeaders = %v, want %v", RequestMeaningHeaders, want)
	}
	for _, h := range want {
		if !IsRequestMeaningHeader(h) {
			t.Fatalf("IsRequestMeaningHeader(%q) = false, want true", h)
		}
		if !IsRequestMeaningHeader("  " + h + " ") {
			t.Fatalf("IsRequestMeaningHeader trimmed(%q) = false, want true", h)
		}
	}
	for _, nonMeaning := range []string{
		"authorization",
		"x-vault-token",
		"x-tenant-id",
		"newrelic",
		"sw8",
		"x-stripe-client-telemetry",
		"x-stainless-arch",
		"host",
		":authority",
		"x-ms-continuation",
	} {
		if IsRequestMeaningHeader(nonMeaning) {
			t.Fatalf("IsRequestMeaningHeader(%q) = true, want false", nonMeaning)
		}
		if !RequestMeaningHeaderEqual(nonMeaning, "old-val", "new-val") {
			t.Fatalf("non-meaning header %q must never refuse on value change", nonMeaning)
		}
	}

	// Content-Type compares media type only (ignores charset, boundary, etc.).
	if !RequestMeaningHeaderEqual("Content-Type", "application/json; charset=utf-8", "APPLICATION/JSON") {
		t.Fatal("Content-Type with same media type must be equal")
	}
	if !RequestMeaningHeaderEqual("content-type", "multipart/form-data; boundary=AAA", "multipart/form-data; boundary=BBB") {
		t.Fatal("multipart Content-Type with different boundary must be equal")
	}
	if RequestMeaningHeaderEqual("Content-Type", "application/json", "application/xml") {
		t.Fatal("Content-Type with different media type must differ")
	}

	// Other 6 semantic headers compare exact trimmed value.
	if !RequestMeaningHeaderEqual("X-Amz-Target", "DynamoDB_20120810.GetItem", " DynamoDB_20120810.GetItem ") {
		t.Fatal("equal X-Amz-Target must match")
	}
	if RequestMeaningHeaderEqual("X-Amz-Target", "DynamoDB_20120810.GetItem", "DynamoDB_20120810.PutItem") {
		t.Fatal("different X-Amz-Target must differ")
	}
	if RequestMeaningHeaderEqual("Range", "bytes=0-99", "bytes=100-199") {
		t.Fatal("different Range must differ")
	}
	if RequestMeaningHeaderEqual("SOAPAction", `"GetPrice"`, `"SetPrice"`) {
		t.Fatal("different SOAPAction must differ")
	}
	if RequestMeaningHeaderEqual("X-HTTP-Method-Override", "PATCH", "DELETE") {
		t.Fatal("different X-HTTP-Method-Override must differ")
	}
	if RequestMeaningHeaderEqual("Content-Range", "bytes 0-9/100", "bytes 10-19/100") {
		t.Fatal("different Content-Range must differ")
	}
	if RequestMeaningHeaderEqual("X-Amz-Copy-Source", "/bucket/a", "/bucket/b") {
		t.Fatal("different X-Amz-Copy-Source must differ")
	}
}

func TestHeaderChangedNoticeTracker_OncePerSetAndReset(t *testing.T) {
	tr := NewHeaderChangedNoticeTracker()
	if !tr.Claim("X-Vault-Token") {
		t.Fatal("first Claim(X-Vault-Token) = false, want true")
	}
	if tr.Claim("x-vault-token") {
		t.Fatal("second Claim(x-vault-token) = true, want false")
	}
	claimed := tr.ClaimAll([]string{"x-vault-token", "NewRelic", "Host", "newrelic"})
	want := []string{"host", "newrelic"}
	if !reflect.DeepEqual(claimed, want) {
		t.Fatalf("ClaimAll = %v, want %v", claimed, want)
	}
	tr.Reset()
	if !tr.Claim("x-vault-token") {
		t.Fatal("after Reset, Claim(x-vault-token) = false, want true")
	}
}

func TestHeaderPreferencePairs_RankingRulesAndNoWall(t *testing.T) {
	t.Run("open_test_always_beats_worker_even_with_equal_token", func(t *testing.T) {
		pairs := NewHeaderPreferencePairs()
		cands := []HeaderRankCandidate{
			{
				OwnedByOpenTest: false,
				LoginExact:      []HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer T1", Live: "Bearer T1"}},
			},
			{
				OwnedByOpenTest: true,
				LoginDiffs:      []HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer T2", Live: "Bearer T1"}},
			},
		}
		order, _ := pairs.RankHeaderCandidates("scope", cands)
		want := []int{1, 0}
		if !reflect.DeepEqual(order, want) {
			t.Fatalf("order = %v, want %v (open test must beat worker)", order, want)
		}
	})

	t.Run("two_users_keep_own_answers_and_preference_is_never_a_wall", func(t *testing.T) {
		pairs := NewHeaderPreferencePairs()
		// Call 1: Alice (liveA) sees [recA(tokA), recB(tokB)] -> binds liveA<->tokA, picks 0.
		c1 := []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "tokA", Live: "liveA"}}},
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "tokB", Live: "liveA"}}},
		}
		order, _ := pairs.RankHeaderCandidates("s", c1)
		if !reflect.DeepEqual(order, []int{0, 1}) {
			t.Fatalf("call 1 order = %v, want [0 1]", order)
		}

		// Call 2: Bob (liveB) sees [recA(tokA), recB(tokB)] -> tokA taken, binds liveB<->tokB, picks 1.
		c2 := []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "tokA", Live: "liveB"}}},
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "tokB", Live: "liveB"}}},
		}
		order, _ = pairs.RankHeaderCandidates("s", c2)
		if !reflect.DeepEqual(order, []int{1, 0}) {
			t.Fatalf("call 2 order = %v, want [1 0]", order)
		}

		// Call 3: Alice (liveA) again, but tokA recording is used up; only [recB(tokB), recC(tokC)] remain.
		// Preference is never a wall: must return all remaining candidates in recorded order.
		c3 := []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "tokB", Live: "liveA"}}},
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "tokC", Live: "liveA"}}},
		}
		order, _ = pairs.RankHeaderCandidates("s", c3)
		if !reflect.DeepEqual(order, []int{0, 1}) {
			t.Fatalf("call 3 (exhausted pair) order = %v, want [0 1]", order)
		}
	})

	t.Run("equal_values_and_same_host_rank_first_and_rollback_frees_binding", func(t *testing.T) {
		pairs := NewHeaderPreferencePairs()
		cands := []HeaderRankCandidate{
			{OwnedByOpenTest: true, HostChanged: true, ChangedValueCount: 0},
			{OwnedByOpenTest: true, HostChanged: false, ChangedValueCount: 1},
			{OwnedByOpenTest: true, HostChanged: false, ChangedValueCount: 0},
		}
		order, _ := pairs.RankHeaderCandidates("s", cands)
		if !reflect.DeepEqual(order, []int{2, 1, 0}) {
			t.Fatalf("order = %v, want [2 1 0]", order)
		}

		// Binding rollback restores free state.
		bindCands := []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "x-vault-token", Recorded: "v1", Live: "lv1"}}},
		}
		_, rb := pairs.RankHeaderCandidates("s", bindCands)
		if rb == nil {
			t.Fatal("expected rollback function on new binding")
		}
		rb()
		// After rollback, live2 can bind v1 cleanly.
		bindCands2 := []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "x-vault-token", Recorded: "v1", Live: "lv2"}}},
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "x-vault-token", Recorded: "v2", Live: "lv2"}}},
		}
		order, _ = pairs.RankHeaderCandidates("s", bindCands2)
		if !reflect.DeepEqual(order, []int{0, 1}) {
			t.Fatalf("after rollback order = %v, want [0 1]", order)
		}
	})

	t.Run("equal_login_beats_different_login_when_other_header_changed_both_orders_and_third_call", func(t *testing.T) {
		// Regression: two fixed API keys (key1, key2) where another non-meaning
		// header changed on every call (so Tier 0 is empty).
		for _, tc := range []struct {
			name      string
			cands     []HeaderRankCandidate
			wantOrder []int
		}{
			{
				name: "order_A_B_live_key1",
				cands: []HeaderRankCandidate{
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginExact: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key1", Live: "key1"}}},
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginDiffs: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key2", Live: "key1"}}},
				},
				wantOrder: []int{0, 1},
			},
			{
				name: "order_B_A_live_key1",
				cands: []HeaderRankCandidate{
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginDiffs: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key2", Live: "key1"}}},
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginExact: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key1", Live: "key1"}}},
				},
				wantOrder: []int{1, 0},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pairs := NewHeaderPreferencePairs()
				order, _ := pairs.RankHeaderCandidates("s", tc.cands)
				if !reflect.DeepEqual(order, tc.wantOrder) {
					t.Fatalf("call 1 order = %v, want %v", order, tc.wantOrder)
				}
				// Second call with key2 must match key2 (not stolen by key1).
				c2 := []HeaderRankCandidate{
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginDiffs: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key1", Live: "key2"}}},
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginExact: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key2", Live: "key2"}}},
				}
				order2, _ := pairs.RankHeaderCandidates("s", c2)
				if !reflect.DeepEqual(order2, []int{1, 0}) {
					t.Fatalf("call 2 (key2) order = %v, want [1 0]", order2)
				}
				// Third call with renewed key3 sees key1 and key2 already reserved
				// by exact matches; falls through in recorded order (no wall).
				c3 := []HeaderRankCandidate{
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginDiffs: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key1", Live: "key3"}}},
					{OwnedByOpenTest: true, ChangedValueCount: 1, LoginDiffs: []HeaderLoginDiff{{Header: "x-api-key", Recorded: "key2", Live: "key3"}}},
				}
				order3, _ := pairs.RankHeaderCandidates("s", c3)
				if !reflect.DeepEqual(order3, []int{0, 1}) {
					t.Fatalf("call 3 (key3) order = %v, want [0 1]", order3)
				}
			})
		}
	})

	t.Run("candidate_without_login_header_stays_behind_paired_tier", func(t *testing.T) {
		pairs := NewHeaderPreferencePairs()
		// Establish pair liveA <-> recA.
		_, _ = pairs.RankHeaderCandidates("s", []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "recA", Live: "liveA"}}},
		})
		// Candidate 0 has NO login header; candidate 1 has paired recA.
		// Candidate 1 (paired) MUST rank ahead of candidate 0 (missing login header).
		cands := []HeaderRankCandidate{
			{OwnedByOpenTest: true, ChangedValueCount: 0},
			{OwnedByOpenTest: true, ChangedValueCount: 0, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "recA", Live: "liveA"}}},
		}
		order, _ := pairs.RankHeaderCandidates("s", cands)
		if !reflect.DeepEqual(order, []int{1, 0}) {
			t.Fatalf("candidate without login header beat paired candidate: order = %v, want [1 0]", order)
		}
	})

	t.Run("sameHeaderLoginDiffs_independent_of_map_order", func(t *testing.T) {
		a := []HeaderLoginDiff{
			{Header: "x-api-key", Recorded: "r1", Live: "l1"},
			{Header: "authorization", Recorded: "r2", Live: "l2"},
		}
		b := []HeaderLoginDiff{
			{Header: "Authorization", Recorded: "r2", Live: "l2"},
			{Header: "x-api-key", Recorded: "r1", Live: "l1"},
		}
		if !sameHeaderLoginDiffs(a, b) {
			t.Fatal("sameHeaderLoginDiffs must be independent of slice/map order and header case")
		}
	})

	t.Run("explicit_login_header_closed_list", func(t *testing.T) {
		for _, h := range []string{
			"authorization", "Authorization", "proxy-authorization",
			"x-api-key", "api-key", "x-auth-token", "x-vault-token",
			"x-consul-token", "private-token", "x-gitlab-token",
			"x-goog-api-key", "x-amz-security-token",
		} {
			if !IsRequestLoginHeader(h) {
				t.Errorf("IsRequestLoginHeader(%q) = false, want true", h)
			}
		}
		for _, h := range []string{
			"", "x-ms-continuation", "continuation-token", "x-page-token",
			"x-next-token", "x-sync-token", "x-csrf-token", "cookie", "x-tenant-id",
		} {
			if IsRequestLoginHeader(h) {
				t.Errorf("IsRequestLoginHeader(%q) = true, want false", h)
			}
		}
	})

	t.Run("unserved_saturation_advances_when_paired_exhausted_and_rollback", func(t *testing.T) {
		p := NewHeaderPreferencePairs()
		cands := []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer rec-A1", Live: "Bearer live-L"}}},
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer rec-A2", Live: "Bearer live-L"}}},
		}
		order1, _, walk1 := p.RankHeaderCandidatesWithUnserved("api.local", cands, []bool{true, true})
		if walk1 || !reflect.DeepEqual(order1, []int{0, 1}) {
			t.Fatalf("call 1 order = %v walk=%v, want [0 1] false", order1, walk1)
		}
		order2, rb2, walk2 := p.RankHeaderCandidatesWithUnserved("api.local", cands, []bool{false, true})
		if walk2 || !reflect.DeepEqual(order2, []int{1, 0}) || rb2 == nil {
			t.Fatalf("call 2 order = %v rb=%v walk=%v, want [1 0] non-nil false", order2, rb2 != nil, walk2)
		}
		rb2()
		order2b, _, walk2b := p.RankHeaderCandidatesWithUnserved("api.local", cands, []bool{false, true})
		if walk2b || !reflect.DeepEqual(order2b, []int{1, 0}) {
			t.Fatalf("call 2b after rollback = %v walk=%v, want [1 0] false", order2b, walk2b)
		}
		order3, _, walk3 := p.RankHeaderCandidatesWithUnserved("api.local", cands, []bool{false, false})
		if !walk3 || !reflect.DeepEqual(order3, []int{0, 1}) {
			t.Fatalf("call 3 all served = %v walk=%v, want [0 1] true", order3, walk3)
		}
	})

	t.Run("case_normalization_conflict_outside_notice_and_concurrent_users", func(t *testing.T) {
		p := NewHeaderPreferencePairs()
		_ = p.RecordExact("API.LOCAL:443", []HeaderLoginDiff{
			{Header: "Authorization", Recorded: "Bearer exact-alice", Live: "Bearer exact-alice"},
		})
		if !p.IsRecordedTakenByOther("api.local:443", "authorization", "Bearer exact-alice", "Bearer live-bob") {
			t.Fatal("mixed-case RecordExact must reserve against lowercase lookup")
		}
		order, _ := p.RankHeaderCandidates("api.local:443", []HeaderRankCandidate{
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "X-API-Key", Recorded: "k-rec-1", Live: "k-live-1"}}},
			{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "X-API-Key", Recorded: "k-rec-2", Live: "k-live-1"}}},
		})
		if !reflect.DeepEqual(order, []int{0, 1}) {
			t.Fatalf("initial X-API-Key rank = %v, want [0 1]", order)
		}
		if !p.AllPaired("api.local:443", []HeaderLoginDiff{{Header: "x-api-key", Recorded: "k-rec-1", Live: "k-live-1"}}) {
			t.Fatal("AllPaired must match case-insensitively")
		}
		if !p.IsRecordedTakenByOther("api.local:443", "x-api-key", "k-rec-99", "k-live-1") {
			t.Fatal("liveToRec conflict must report true when k-live-1 is already bound")
		}
		if !p.EmitOutsideTestNoticeOnce() || p.EmitOutsideTestNoticeOnce() {
			t.Fatal("EmitOutsideTestNoticeOnce must return true once then false")
		}
		var nilPairs *HeaderPreferencePairs
		if nilPairs.EmitOutsideTestNoticeOnce() {
			t.Fatal("nil EmitOutsideTestNoticeOnce must return false")
		}
		if nilPairs.RecordExact("api.local", []HeaderLoginDiff{{Header: "authorization", Recorded: "a", Live: "a"}}) != nil {
			t.Fatal("nil RecordExact must return nil")
		}

		// Concurrent two users stay distinct.
		pConc := NewHeaderPreferencePairs()
		var wg sync.WaitGroup
		got := make([]int, 2)
		tokens := []string{"Bearer live-u1", "Bearer live-u2"}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(slot int) {
				defer wg.Done()
				ord, _ := pConc.RankHeaderCandidates("svc.local:80", []HeaderRankCandidate{
					{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer rec-1", Live: tokens[slot]}}},
					{OwnedByOpenTest: true, LoginDiffs: []HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer rec-2", Live: tokens[slot]}}},
				})
				got[slot] = ord[0]
			}(i)
		}
		wg.Wait()
		if got[0] == got[1] {
			t.Fatalf("concurrent users collided on same recorded candidate: got=%v", got)
		}
	})
}

func BenchmarkRankHeaderCandidates_2000NewTokenPerCall(b *testing.B) {
	cands := make([]HeaderRankCandidate, 2000)
	for i := range cands {
		cands[i] = HeaderRankCandidate{
			OwnedByOpenTest: true,
			LoginDiffs: []HeaderLoginDiff{
				{Header: "authorization", Recorded: "rec-tok", Live: "live-tok"},
			},
		}
	}
	pairs := NewHeaderPreferencePairs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pairs.Reset()
		order, _ := pairs.RankHeaderCandidates("s", cands)
		if len(order) != 2000 {
			b.Fatalf("len=%d", len(order))
		}
	}
}
