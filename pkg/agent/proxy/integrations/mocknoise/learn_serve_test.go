package mocknoise

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type stubLearnServeAdapter struct {
	extractor       LearnLeafExtractor
	isOtherCall     func(*models.Mock) bool
	finalGate       func(*models.Mock, bool, bool) bool
	knownInOther    func(string, string) (bool, bool)
	step2Refuses    func(*models.Mock, string, string, string) bool
	isExempt        func(*models.Mock, string, string, string) bool
	normalizePath   func(string) (string, bool)
	extraForbidden  func(string) bool
	matchOtherPause func(*models.Mock, bool, bool) bool
	consume         func(original, finished *models.Mock, learned bool) bool
}

func newDefaultLearnServeAdapter() *stubLearnServeAdapter {
	return &stubLearnServeAdapter{
		extractor: JSONBodyLeafExtractor(),
	}
}

func (a *stubLearnServeAdapter) LeafExtractor() LearnLeafExtractor { return a.extractor }

func (a *stubLearnServeAdapter) IsOtherCall(cand *models.Mock) bool {
	if a.isOtherCall != nil {
		return a.isOtherCall(cand)
	}
	return false
}

func (a *stubLearnServeAdapter) FinalGate(cand *models.Mock, learning bool, fromOtherScope bool) bool {
	if a.finalGate != nil {
		return a.finalGate(cand, learning, fromOtherScope)
	}
	return true
}

func (a *stubLearnServeAdapter) KnownInOther(chosenMock, val string) (bool, bool) {
	if a.knownInOther != nil {
		return a.knownInOther(chosenMock, val)
	}
	return false, true
}

func (a *stubLearnServeAdapter) Step2RefusesIDField(cand *models.Mock, path, recVal, liveVal string) bool {
	if a.step2Refuses != nil {
		return a.step2Refuses(cand, path, recVal, liveVal)
	}
	return true
}

func (a *stubLearnServeAdapter) IsExemptDiff(cand *models.Mock, path, recVal, liveVal string) bool {
	if a.isExempt != nil {
		return a.isExempt(cand, path, recVal, liveVal)
	}
	return false
}

func (a *stubLearnServeAdapter) NormalizePath(path string) (string, bool) {
	if a.normalizePath != nil {
		return a.normalizePath(path)
	}
	return path, true
}

func (a *stubLearnServeAdapter) ExtraForbidden(path string) bool {
	if a.extraForbidden != nil {
		return a.extraForbidden(path)
	}
	return false
}

func (a *stubLearnServeAdapter) MatchOtherPause(cand *models.Mock, exactMatch, newIDOnlyMatch bool) bool {
	if a.matchOtherPause != nil {
		return a.matchOtherPause(cand, exactMatch, newIDOnlyMatch)
	}
	return exactMatch || newIDOnlyMatch
}

func (a *stubLearnServeAdapter) Consume(original, finished *models.Mock, learned bool) bool {
	if a.consume != nil {
		return a.consume(original, finished, learned)
	}
	return true
}

func TestLearnServe_Order_1840(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	eng := New(testJSONAdapter{}, true, false)
	engOff := New(testJSONAdapter{}, false, false)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// 1. listComplete=false -> LearnServeNotMine (no learning, today's way).
	t.Run("incomplete_list_returns_not_mine_no_learning", func(t *testing.T) {
		m := newTestMock("m-own", `{"region":"eu"}`, ts)
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, false, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeNotMine || res.DenyReason != DenyIncompleteList || res.Learned {
			t.Fatalf("incomplete list must return LearnServeNotMine(incomplete_list), got %+v", res)
		}
	})

	// 2. learning OFF / learnEnded still serves own exact & step-b reads.
	t.Run("learning_off_still_serves_own_exact_and_step_b", func(t *testing.T) {
		mOwn := newTestMock("m-own-exact", `{"region":"eu"}`, ts)
		recs := []LearnServeRecording{
			NewLearnServeRecording(mOwn, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, true, false, true, false, nil),
		}
		res := LearnServe(engOff, models.HTTP, ScopeOpenTest, "GET:/orders", 1, true, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeServe || res.Chosen != mOwn || res.Learned {
			t.Fatalf("learning OFF must still serve own exact recording, got %+v", res)
		}
	})

	// 3. FinalGate runs on BOTH non-learning Tier 3 NewIDOnlyMatch AND Tier 5 learned StampedClone.
	t.Run("final_gate_blocks_tier3_newid_and_tier5_learned", func(t *testing.T) {
		m := newTestMock("m-newid", `{"region":"eu"}`, ts)
		adp := newDefaultLearnServeAdapter()
		adp.finalGate = func(_ *models.Mock, _ bool, _ bool) bool { return false }

		recsNewID := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, true, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recsNewID, true, adp)
		if res.Outcome != LearnServeRefuse || res.Chosen != nil {
			t.Fatalf("FinalGate=false on Tier 3 NewIDOnly must refuse (never bypass), got %+v", res)
		}

		recsLearn := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resL := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recsLearn, true, adp)
		if resL.Outcome != LearnServeRefuse || resL.DenyReason != DenyFinalGateRefused || resL.Chosen != nil {
			t.Fatalf("FinalGate=false on Tier 5 StampedClone must refuse with DenyFinalGateRefused, got %+v", resL)
		}
	})

	// 4. Kafka S2: pause with only used non-reusable recordings returns LearnServeNotMine (never blocks pause fallbacks).
	t.Run("pause_with_only_used_recordings_returns_not_mine", func(t *testing.T) {
		mUsed := newTestMock("m-used-receipt", `{"status":"ok"}`, ts)
		recs := []LearnServeRecording{
			NewLearnServeRecording(mUsed, []byte(`{"status":"ok"}`), nil, PlacementOwnScope, true, false, false, true, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/hb", 1, false, false, []byte(`{"status":"ok"}`), nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeNotMine || res.DenyReason != DenyNoCandidate {
			t.Fatalf("pause with no unused own candidates must return LearnServeNotMine, got %+v", res)
		}
	})

	// 5. Kafka S3 + Couchbase S2: KnownInOther returning complete=false fails closed with LearnServeRefuse(DenyOriginIncomplete).
	t.Run("known_in_other_incomplete_fails_closed", func(t *testing.T) {
		m := newTestMock("m-pause-learn", `{"region":"eu"}`, ts)
		adp := newDefaultLearnServeAdapter()
		adp.knownInOther = func(_, _ string) (bool, bool) { return false, false }
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/orders", 1, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeRefuse || res.DenyReason != DenyOriginIncomplete {
			t.Fatalf("incomplete KnownInOther must return LearnServeRefuse(origin_incomplete), got %+v", res)
		}
	})

	// 6. Kafka S5 + Couchbase S4: used or other-call concurrent sibling still vetoes learning and cross-scope borrow.
	t.Run("used_or_other_call_concurrent_sibling_vetoes_learning", func(t *testing.T) {
		mOwn := newTestMock("m-own", `{"region":"eu"}`, ts)
		mConcUsed := newTestMock("m-conc-used", `{"region":"ap"}`, ts.Add(time.Second))
		adp := newDefaultLearnServeAdapter()
		adp.isOtherCall = func(c *models.Mock) bool { return c == mConcUsed }
		recs := []LearnServeRecording{
			NewLearnServeRecording(mOwn, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(mConcUsed, []byte(`{"region":"ap"}`), nil, PlacementOtherTest, true, false, true, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeNotMine || res.DenyReason != DenyConcurrentPresent || res.Learned || res.Chosen != nil {
			t.Fatalf("used/other-call concurrent sibling must veto learning with LearnServeNotMine(DenyConcurrentPresent), got %+v", res)
		}
	})

	// 7. Kafka S4: IsOtherCall=true excludes candidate from exact, step b, and learning.
	t.Run("is_other_call_excludes_from_all_tiers", func(t *testing.T) {
		mOther := newTestMock("m-diff-acks", `{"region":"eu"}`, ts)
		adp := newDefaultLearnServeAdapter()
		adp.isOtherCall = func(c *models.Mock) bool { return c == mOther }
		recs := []LearnServeRecording{
			NewLearnServeRecording(mOther, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, true, false, true, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeNotMine || res.Chosen != nil {
			t.Fatalf("IsOtherCall=true candidate must never be served, got %+v", res)
		}
	})

	// 8. Step (b) equal read of another test wins before own NewIDOnly look-alike & sets UsedOtherTest=true.
	t.Run("step_b_other_test_read_wins_before_newid_and_marks_non_consuming", func(t *testing.T) {
		mNewID := newTestMock("m-own-newid", `{"id":"11111111-1111-4111-8111-111111111111"}`, ts)
		mOtherRead := newTestMock("m-other-read", `{"id":"22222222-2222-4222-8222-222222222222"}`, ts.Add(time.Second))
		recs := []LearnServeRecording{
			NewLearnServeRecording(mNewID, []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`), nil, PlacementOwnScope, false, true, false, false, true, nil),
			NewLearnServeRecording(mOtherRead, []byte(`{"id":"22222222-2222-4222-8222-222222222222"}`), nil, PlacementOtherTest, false, true, false, true, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/orders", 1, false, false, []byte(`{"id":"22222222-2222-4222-8222-222222222222"}`), nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeServe || res.Chosen != mOtherRead || !res.UsedOtherTest || res.Learned {
			t.Fatalf("Step (b) other-test reusable read must win before NewIDOnly with UsedOtherTest=true, got %+v", res)
		}
	})

	// 9. Exclusive write of another test or another pause (reusable=false) is NEVER borrowed by an open test.
	t.Run("other_test_and_other_pause_exclusive_write_never_borrowed_by_open_test", func(t *testing.T) {
		mOtherWrite := newTestMock("m-other-write", `{"region":"eu"}`, ts)
		recsOtherTest := []LearnServeRecording{
			NewLearnServeRecording(mOtherWrite, []byte(`{"region":"eu"}`), nil, PlacementOtherTest, false, false, false, true, false, nil),
		}
		if res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recsOtherTest, true, newDefaultLearnServeAdapter()); res.Outcome == LearnServeServe {
			t.Fatalf("other-test exclusive write must never be borrowed, got %+v", res)
		}

		mPauseWrite := newTestMock("m-pause-write", `{"region":"eu"}`, ts.Add(time.Second))
		recsOtherPause := []LearnServeRecording{
			NewLearnServeRecording(mPauseWrite, []byte(`{"region":"eu"}`), nil, PlacementOtherPause, false, false, false, true, false, nil),
		}
		if res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recsOtherPause, true, newDefaultLearnServeAdapter()); res.Outcome == LearnServeServe {
			t.Fatalf("open test must never steal an exclusive write (reusable=false) from another pause, got %+v", res)
		}
	})

	// 10. PlacementUnset and zero LearnLeafExtractor fail closed with LearnServeRefuse.
	t.Run("unset_placement_and_zero_extractor_fail_closed", func(t *testing.T) {
		m := newTestMock("m-bad", `{"region":"eu"}`, ts)
		recsUnset := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementUnset, false, false, false, true, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recsUnset, true, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeRefuse || res.DenyReason != DenyUnsafePathOrValue {
			t.Fatalf("PlacementUnset must fail closed, got %+v", res)
		}

		adpZero := &stubLearnServeAdapter{} // zero LearnLeafExtractor
		recsOK := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resZ := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 1, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recsOK, true, adpZero)
		if resZ.Outcome != LearnServeRefuse || resZ.DenyReason != DenyUnsafePathOrValue {
			t.Fatalf("zero LearnLeafExtractor must fail closed, got %+v", resZ)
		}
	})

	// 11. CustomLeafExtractor add(path, value) through LearnServe: ambiguous/NUL-joined inputs refused, safe learn stamps StampedClone and emits notice post-claim.
	t.Run("custom_extractor_add_and_safe_learn_stamped_clone", func(t *testing.T) {
		m := newTestMock("m-safe", `{"region":"eu"}`, ts)
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}

		// S2: duplicate path with different value -> LearnServeRefuse.
		adpDup := newDefaultLearnServeAdapter()
		adpDup.extractor = CustomLeafExtractor(func(body []byte, _ []string, add func(string, string)) bool {
			if strings.Contains(string(body), `"us"`) {
				add("body.region", "acme")
				add("body.region", "eu")
			} else {
				add("body.region", "eu")
				add("body.region", "eu")
			}
			return true
		})
		resDup := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 42, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adpDup)
		if resDup.Outcome != LearnServeRefuse || resDup.DenyReason != DenyUnsafePathOrValue {
			t.Fatalf("LearnServe custom extractor dup-path diff-value must refuse, got %+v", resDup)
		}

		// Safe learn -> LearnServeServe with StampedClone, pooled mock untouched, EmitNotice works.
		var gateSawClone bool
		adpOK := newDefaultLearnServeAdapter()
		adpOK.finalGate = func(cand *models.Mock, learning bool, _ bool) bool {
			if learning {
				gateSawClone = cand != m && cand.Spec.Metadata[AutoLearnedNoiseMetaKey] == "body.region"
			}
			return true
		}
		resOK := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 777, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adpOK)
		if resOK.Outcome != LearnServeServe || !resOK.Learned || resOK.Chosen != m || resOK.StampedClone == nil || resOK.StampedClone == m {
			t.Fatalf("safe learn must return LearnServeServe with StampedClone, got %+v", resOK)
		}
		if !gateSawClone {
			t.Fatalf("FinalGate must receive StampedClone (not pooled mock) with AutoLearnedNoiseMetaKey stamped")
		}
		if len(m.Spec.ReqBodyNoise) != 0 || m.Spec.Metadata[AutoLearnedNoiseMetaKey] != "" {
			t.Fatalf("pooled mock must never be mutated in place")
		}
		core, logs := observer.New(zap.DebugLevel)
		resOK.EmitNotice(zap.New(core))
		if logs.Len() != 1 {
			t.Fatalf("expected 1 notice log after EmitNotice, got %d", logs.Len())
		}
	})

	// 12. testDirty=true (test had a refused/unanswered call)
	// learns nothing (LearnServeNotMine(DenyTestDirty)) while still serving exact matches.
	t.Run("test_dirty_learns_nothing_but_still_serves_exact", func(t *testing.T) {
		mDrift := newTestMock("m-dirty-drift", `{"region":"eu"}`, ts)
		recsDrift := []LearnServeRecording{
			NewLearnServeRecording(mDrift, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resDirty := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 88, false, true, []byte(`{"region":"us"}`), nil, nil, origin, nil, recsDrift, true, newDefaultLearnServeAdapter())
		if resDirty.Outcome != LearnServeNotMine || resDirty.DenyReason != DenyTestDirty || resDirty.Learned || resDirty.Chosen != nil {
			t.Fatalf("testDirty=true must learn nothing and return LearnServeNotMine(test_dirty), got %+v", resDirty)
		}

		// Exact match still served even when testDirty=true (0 marks learned).
		mExact := newTestMock("m-dirty-exact", `{"region":"eu"}`, ts)
		recsExact := []LearnServeRecording{
			NewLearnServeRecording(mExact, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, true, false, true, false, nil),
		}
		resExact := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/orders", 88, false, true, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recsExact, true, newDefaultLearnServeAdapter())
		if resExact.Outcome != LearnServeServe || resExact.Chosen != mExact || resExact.Learned {
			t.Fatalf("testDirty=true must still serve exact match with 0 marks learned, got %+v", resExact)
		}
	})
}

func TestLearnServe_R2_NotMineAndRace200(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt: func(string, time.Time) bool { return false },
	}

	t.Run("all_pii_masked_diff_returns_not_mine", func(t *testing.T) {
		m := newTestMock("m-pii", `{"token":"REDACTED"}`, ts)
		m.Spec.Metadata = map[string]string{"keployPIIFields": "body.token"}
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"token":"REDACTED"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/auth", 10, false, false, []byte(`{"token":"REDACTED2"}`), nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeNotMine || res.DenyReason != DenyExactOrNewIDExists || res.Learned {
			t.Fatalf("all-PII-masked diff must return LearnServeNotMine(exact_or_new_id_exists), got %+v", res)
		}
	})

	t.Run("all_exempt_diff_returns_not_mine", func(t *testing.T) {
		m := newTestMock("m-exempt", `{"ts":"2026-01-01T00:00:00Z"}`, ts)
		adp := newDefaultLearnServeAdapter()
		adp.isExempt = func(_ *models.Mock, path, _, _ string) bool { return path == "body.ts" }
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"ts":"2026-01-01T00:00:00Z"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/events", 11, false, false, []byte(`{"ts":"2026-01-02T00:00:00Z"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeNotMine || res.DenyReason != DenyExactOrNewIDExists || res.Learned {
			t.Fatalf("all-exempt diff must return LearnServeNotMine(exact_or_new_id_exists), got %+v", res)
		}
	})

	t.Run("concurrent_sibling_returns_not_mine_without_learning", func(t *testing.T) {
		mOwn := newTestMock("m-own-conc", `{"region":"eu"}`, ts)
		mConc := newTestMock("m-conc-sib", `{"region":"ap"}`, ts.Add(time.Second))
		recs := []LearnServeRecording{
			NewLearnServeRecording(mOwn, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(mConc, []byte(`{"region":"ap"}`), nil, PlacementOtherTest, false, false, true, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 12, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
		if res.Outcome != LearnServeNotMine || res.DenyReason != DenyConcurrentPresent || res.Learned || res.Chosen != nil {
			t.Fatalf("concurrent sibling must return LearnServeNotMine(concurrent_present) with 0 learning, got %+v", res)
		}
	})

	t.Run("final_gate_rejected_own_newid_still_refuses", func(t *testing.T) {
		mNewID := newTestMock("m-newid-fg", `{"id":"11111111-1111-4111-8111-111111111111"}`, ts)
		adp := newDefaultLearnServeAdapter()
		adp.finalGate = func(_ *models.Mock, _ bool, _ bool) bool { return false }
		recs := []LearnServeRecording{
			NewLearnServeRecording(mNewID, []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`), nil, PlacementOwnScope, false, false, false, false, true, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 13, false, false, []byte(`{"id":"22222222-2222-4222-8222-222222222222"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeRefuse || res.DenyReason != DenyFinalGateRefused {
			t.Fatalf("own NewIDOnly explicitly rejected by FinalGate must return LearnServeRefuse(final_gate_refused), got %+v", res)
		}
	})

	t.Run("concurrent_200_callers_race_safe", func(t *testing.T) {
		m := newTestMock("m-race-200", `{"region":"eu"}`, ts)
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		var wg sync.WaitGroup
		const workers = 200
		errCh := make(chan string, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/race", uint64(100+id%4), false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
				if res.Outcome != LearnServeServe || !res.Learned || res.StampedClone == nil || res.StampedClone == m {
					errCh <- "unexpected outcome"
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatalf("200-caller LearnServe race failure: %s", msg)
		}
		if len(m.Spec.ReqBodyNoise) != 0 {
			t.Fatalf("pooled mock mutated under 200 concurrent LearnServe callers")
		}
	})

	t.Run("final_gate_rejected_own_exact_reuse_and_newid_never_bypassed_by_later_tiers", func(t *testing.T) {
		// Run A: ScopePresentPause, inScopeExactUnused rejected by FinalGate must NOT fall through to Tier 4 otherPauseNonEx or Tier 2.
		mOwnExact := newTestMock("m-own-exact-fg", `{"region":"eu"}`, ts)
		mOtherPause := newTestMock("m-other-pause-nonex", `{"region":"ap"}`, ts.Add(time.Second))
		adpA := newDefaultLearnServeAdapter()
		adpA.finalGate = func(cand *models.Mock, _ bool, _ bool) bool { return cand != mOwnExact }
		recsA := []LearnServeRecording{
			NewLearnServeRecording(mOwnExact, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, true, false, nil),
			NewLearnServeRecording(mOtherPause, []byte(`{"region":"ap"}`), nil, PlacementOtherPause, false, true, false, false, true, nil),
		}
		if res := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/orders", 20, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, recsA, true, adpA); res.Outcome != LearnServeRefuse || res.DenyReason != DenyFinalGateRefused {
			t.Fatalf("own exact rejected by FinalGate must refuse immediately (never fall through to Tier 4); got %+v", res)
		}

		// Run B: ScopePresentPause, inScopeNewID rejected by FinalGate must NOT fall through to Tier 4 otherPauseNonEx.
		mOwnNewID := newTestMock("m-own-newid-fg2", `{"id":"11111111-1111-4111-8111-111111111111"}`, ts)
		adpB := newDefaultLearnServeAdapter()
		adpB.finalGate = func(cand *models.Mock, _ bool, _ bool) bool { return cand != mOwnNewID }
		recsB := []LearnServeRecording{
			NewLearnServeRecording(mOwnNewID, []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`), nil, PlacementOwnScope, false, false, false, false, true, nil),
			NewLearnServeRecording(mOtherPause, []byte(`{"id":"33333333-3333-4333-8333-333333333333"}`), nil, PlacementOtherPause, false, true, false, false, true, nil),
		}
		if res := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/orders", 21, false, false, []byte(`{"id":"22222222-2222-4222-8222-222222222222"}`), nil, nil, origin, nil, recsB, true, adpB); res.Outcome != LearnServeRefuse || res.DenyReason != DenyFinalGateRefused {
			t.Fatalf("own NewIDOnly rejected by FinalGate must refuse immediately (never fall through to Tier 4); got %+v", res)
		}

		// Run C: ScopeOpenTest, inScopeExactReuse rejected by FinalGate must refuse immediately and NEVER fall through to Tier 5 learning.
		mOwnReuse := newTestMock("m-own-reuse-fg", `{"region":"us"}`, ts)
		mOwnDrift := newTestMock("m-own-drift-fg", `{"region":"eu"}`, ts.Add(time.Second))
		adpC := newDefaultLearnServeAdapter()
		adpC.finalGate = func(cand *models.Mock, _ bool, _ bool) bool { return cand != mOwnReuse }
		recsC := []LearnServeRecording{
			NewLearnServeRecording(mOwnReuse, []byte(`{"region":"us"}`), nil, PlacementOwnScope, true, true, false, true, false, nil),
			NewLearnServeRecording(mOwnDrift, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		if res := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/orders", 22, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recsC, true, adpC); res.Outcome != LearnServeRefuse || res.DenyReason != DenyFinalGateRefused || res.Learned {
			t.Fatalf("own reusable exact rejected by FinalGate must refuse immediately without Tier 5 learning; got %+v", res)
		}
	})
}

func TestLearnServe_R9_FinishedCopyAndSelfConsume(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	t.Run("learned_serve_hands_back_finished_stamped_copy_and_consumes_once", func(t *testing.T) {
		m := newTestMock("m-r9-learn", `{"region":"eu"}`, ts)
		var consumeCalls int
		var gotOrig, gotFinished *models.Mock
		var gotLearned bool
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(orig, finished *models.Mock, learned bool) bool {
			consumeCalls++
			gotOrig = orig
			gotFinished = finished
			gotLearned = learned
			return true
		}
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/orders", 91, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeServe || !res.Learned || !res.Consumed {
			t.Fatalf("expected LearnServeServe with Learned=true Consumed=true, got %+v", res)
		}
		if res.Served == nil || res.Served != res.StampedClone || res.Served == m || res.Chosen != m {
			t.Fatalf("Served must be finished StampedClone distinct from pooled Chosen; got Served=%p StampedClone=%p Chosen=%p m=%p", res.Served, res.StampedClone, res.Chosen, m)
		}
		if res.Served.Spec.Metadata[AutoLearnedNoiseMetaKey] != "body.region" {
			t.Fatalf("Served copy must carry AutoLearnedNoiseMetaKey; got %+v", res.Served.Spec.Metadata)
		}
		if _, ok := res.Served.Spec.ReqBodyNoise["body.region"]; !ok {
			t.Fatalf("Served copy must carry merged Spec.ReqBodyNoise; got %+v", res.Served.Spec.ReqBodyNoise)
		}
		if len(m.Spec.ReqBodyNoise) != 0 || m.Spec.Metadata[AutoLearnedNoiseMetaKey] != "" {
			t.Fatalf("pooled original mock must never be mutated; got noise=%+v meta=%+v", m.Spec.ReqBodyNoise, m.Spec.Metadata)
		}
		if consumeCalls != 1 || gotOrig != m || gotFinished != res.Served || !gotLearned {
			t.Fatalf("Consume must be called once with (orig=m, finished=Served, learned=true); calls=%d origOK=%v finOK=%v learned=%v",
				consumeCalls, gotOrig == m, gotFinished == res.Served, gotLearned)
		}
	})

	t.Run("concurrent_200_callers_single_use_consume_exactly_one_wins", func(t *testing.T) {
		m := newTestMock("m-r9-once", `{"region":"eu"}`, ts)
		recs := []LearnServeRecording{
			NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		var mu sync.Mutex
		consumed := make(map[*models.Mock]int)
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(orig, finished *models.Mock, learned bool) bool {
			if orig != m || finished == nil || finished == orig || !learned {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			if consumed[orig] > 0 {
				return false
			}
			consumed[orig]++
			return true
		}

		const workers = 200
		var wg sync.WaitGroup
		var wins, notMines, other int
		var resMu sync.Mutex
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/once", 92, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
				resMu.Lock()
				defer resMu.Unlock()
				switch res.Outcome {
				case LearnServeServe:
					if !res.Consumed || !res.Learned || res.Served == nil || res.Served == m || res.Served.Spec.Metadata[AutoLearnedNoiseMetaKey] != "body.region" {
						other++
					} else {
						wins++
					}
				case LearnServeNotMine:
					if res.Consumed || res.Served != nil || res.DenyReason != DenyNoCandidate {
						other++
					} else {
						notMines++
					}
				default:
					other++
				}
			}()
		}
		wg.Wait()
		if wins != 1 || notMines != workers-1 || other != 0 || consumed[m] != 1 {
			t.Fatalf("expected exactly 1 winner and %d NotMine (0 double-consume); got wins=%d notMines=%d other=%d consumed=%d",
				workers-1, wins, notMines, other, consumed[m])
		}
	})

	t.Run("concurrent_20_callers_two_recordings_retry_on_claim_loss_no_drops", func(t *testing.T) {
		m1 := newTestMock("m-r9-pair-1", `{"region":"eu"}`, ts)
		m2 := newTestMock("m-r9-pair-2", `{"region":"eu"}`, ts.Add(time.Second))
		recs := []LearnServeRecording{
			NewLearnServeRecording(m1, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m2, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		var mu sync.Mutex
		consumed := make(map[*models.Mock]int)
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(orig, finished *models.Mock, learned bool) bool {
			if finished == nil || finished == orig || !learned {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			if consumed[orig] > 0 {
				return false
			}
			consumed[orig]++
			return true
		}

		const workers = 20
		var wg sync.WaitGroup
		var wins, notMines, bad int
		var resMu sync.Mutex
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/pair", 93, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
				resMu.Lock()
				defer resMu.Unlock()
				switch res.Outcome {
				case LearnServeServe:
					if !res.Consumed || !res.Learned || res.Served == nil || res.Served == res.Chosen {
						bad++
					} else {
						wins++
					}
				case LearnServeNotMine:
					if res.Consumed || res.Served != nil {
						bad++
					} else {
						notMines++
					}
				default:
					bad++
				}
			}()
		}
		wg.Wait()
		if wins != 2 || notMines != workers-2 || bad != 0 || consumed[m1] != 1 || consumed[m2] != 1 {
			t.Fatalf("expected both m1 and m2 consumed once; wins=%d notMines=%d bad=%d c1=%d c2=%d",
				wins, notMines, bad, consumed[m1], consumed[m2])
		}
	})

	t.Run("non_consuming_tiers_never_call_consume", func(t *testing.T) {
		var consumeCalls int
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(_, _ *models.Mock, _ bool) bool {
			consumeCalls++
			return true
		}

		// Tier 1b: own reused exact read.
		mReuse := newTestMock("m-r9-reuse", `{"region":"eu"}`, ts)
		res1b := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/r", 94, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mReuse, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, true, true, false, true, false, nil),
		}, true, adp)
		if res1b.Outcome != LearnServeServe || res1b.Served != mReuse || res1b.Consumed {
			t.Fatalf("Tier 1b reuse must serve without consuming; got %+v", res1b)
		}

		// Tier 2: open-test read borrow from OtherPause (unused & reuse) and OtherTest (unused & reuse).
		mOtherPause := newTestMock("m-r9-op-read", `{"region":"eu"}`, ts)
		resOP := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/r", 94, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mOtherPause, []byte(`{"region":"eu"}`), nil, PlacementOtherPause, false, true, false, true, false, nil),
		}, true, adp)
		if resOP.Outcome != LearnServeServe || resOP.Served != mOtherPause || resOP.Consumed || !resOP.UsedOtherPause {
			t.Fatalf("open-test OtherPause read borrow must NOT consume; got %+v", resOP)
		}

		mOtherTest := newTestMock("m-r9-ot-read", `{"region":"eu"}`, ts)
		resOT := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/r", 94, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mOtherTest, []byte(`{"region":"eu"}`), nil, PlacementOtherTest, false, true, false, true, false, nil),
		}, true, adp)
		if resOT.Outcome != LearnServeServe || resOT.Served != mOtherTest || resOT.Consumed || !resOT.UsedOtherTest {
			t.Fatalf("open-test OtherTest read borrow must NOT consume; got %+v", resOT)
		}

		if consumeCalls != 0 {
			t.Fatalf("non-consuming tiers must invoke Consume 0 times; got %d", consumeCalls)
		}
	})

	t.Run("pause_shift_and_tier3_consume_once_and_tier1a_reusable_claim_loss_promotes_to_reuse", func(t *testing.T) {
		// Pause shift (Tier 2 otherPauseExactUnused) consumes once.
		var calls int
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(_, _ *models.Mock, learned bool) bool {
			calls++
			return !learned
		}
		mShift := newTestMock("m-r9-shift", `{"region":"eu"}`, ts)
		resShift := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/hb", 95, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mShift, []byte(`{"region":"eu"}`), nil, PlacementOtherPause, false, false, false, true, false, nil),
		}, true, adp)
		if resShift.Outcome != LearnServeServe || resShift.Served != mShift || !resShift.Consumed || !resShift.UsedOtherPause || calls != 1 {
			t.Fatalf("pause shift must consume once; got %+v calls=%d", resShift, calls)
		}

		// Tier 1a reusable read claim loss promotes m to Tier 1b reuse (Consumed=false, never falls to Tier 5).
		adpLose := newDefaultLearnServeAdapter()
		adpLose.consume = func(_, _ *models.Mock, _ bool) bool { return false }
		mRead := newTestMock("m-r9-read-race", `{"region":"eu"}`, ts)
		resPromote := LearnServe(eng, models.HTTP, ScopeOpenTest, "GET:/r", 96, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mRead, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, true, false, true, false, nil),
		}, true, adpLose)
		if resPromote.Outcome != LearnServeServe || resPromote.Served != mRead || resPromote.Consumed || resPromote.Learned {
			t.Fatalf("Tier 1a reusable read claim loss must promote to Tier 1b reuse (Consumed=false); got %+v", resPromote)
		}

		// FinalGate refusal on Tier 1a / Tier 3 / Tier 5 MUST NEVER call Consume.
		var gateRejectConsumes int
		adpGate := newDefaultLearnServeAdapter()
		adpGate.finalGate = func(_ *models.Mock, _ bool, _ bool) bool { return false }
		adpGate.consume = func(_, _ *models.Mock, _ bool) bool {
			gateRejectConsumes++
			return true
		}
		mRef := newTestMock("m-r9-refuse", `{"region":"eu"}`, ts)
		for _, rec := range []LearnServeRecording{
			NewLearnServeRecording(mRef, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, true, false, nil),
			NewLearnServeRecording(mRef, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, true, nil),
			NewLearnServeRecording(mRef, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		} {
			res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/ref", 97, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, []LearnServeRecording{rec}, true, adpGate)
			if res.Outcome != LearnServeRefuse || res.DenyReason != DenyFinalGateRefused || res.Consumed || res.Served != nil {
				t.Fatalf("FinalGate refusal must return LearnServeRefuse without consuming; got %+v", res)
			}
		}
		if gateRejectConsumes != 0 {
			t.Fatalf("FinalGate refusal must call Consume 0 times; got %d", gateRejectConsumes)
		}
	})
}

func TestLearnServe_R10_LinearTier5ClaimLossAndFullTierCoverage(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// Tier 5 claim-loss retry across K=200 identical-body candidates must
	// evaluate candidates ONCE (O(K), NOT O(K^2)).
	t.Run("tier5_claim_loss_retry_is_linear_single_pass_over_candidates", func(t *testing.T) {
		const K = 200
		recs := make([]LearnServeRecording, 0, K)
		mocks := make([]*models.Mock, 0, K)
		for i := 0; i < K; i++ {
			m := newTestMock("m-r10-lin", `{"region":"eu"}`, ts.Add(time.Duration(i)*time.Millisecond))
			mocks = append(mocks, m)
			recs = append(recs, NewLearnServeRecording(m, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil))
		}
		var extractCalls int
		var consumeCalls int
		adp := newDefaultLearnServeAdapter()
		adp.extractor = CustomLeafExtractor(func(body []byte, _ []string, add func(string, string)) bool {
			extractCalls++
			if strings.Contains(string(body), `"us"`) {
				add("body.region", "us")
			} else {
				add("body.region", "eu")
			}
			return true
		})
		adp.consume = func(orig, finished *models.Mock, learned bool) bool {
			consumeCalls++
			if !learned || finished == nil || finished == orig {
				return false
			}
			// Simulate contention: first K-1 claims lost, last candidate wins.
			return orig == mocks[K-1]
		}
		res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/hot", 101, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeServe || !res.Learned || !res.Consumed || res.Chosen != mocks[K-1] || res.Served != res.StampedClone {
			t.Fatalf("expected last candidate to win after K-1 claim losses; got outcome=%v learned=%v consumed=%v chosenOK=%v",
				res.Outcome, res.Learned, res.Consumed, res.Chosen == mocks[K-1])
		}
		if consumeCalls != K {
			t.Fatalf("expected exactly %d Consume attempts, got %d", K, consumeCalls)
		}
		// Single evaluation pass calls extractor at most 2*K times (rec+live per cand);
		// quadratic re-evaluation calls it K*(K+1) = 40,200 times.
		if maxAllowed := 2*K + 10; extractCalls > maxAllowed {
			t.Fatalf("R10 S2: Tier 5 claim-loss retry must be O(K) single-pass (extractCalls=%d > %d)", extractCalls, maxAllowed)
		}
	})

	// Tier 4 (ScopePresentPause otherPauseNonEx): consume-once, claim-loss retry, FinalGate refusal.
	t.Run("tier4_pause_nonex_consume_retry_and_final_gate", func(t *testing.T) {
		m1 := newTestMock("m-t4-1", `{"region":"eu"}`, ts)
		m2 := newTestMock("m-t4-2", `{"region":"eu"}`, ts.Add(time.Second))
		recs := []LearnServeRecording{
			NewLearnServeRecording(m1, []byte(`{"region":"eu"}`), nil, PlacementOtherPause, false, false, false, false, true, nil),
			NewLearnServeRecording(m2, []byte(`{"region":"eu"}`), nil, PlacementOtherPause, false, false, false, false, true, nil),
		}
		var calls int
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(orig, _ *models.Mock, learned bool) bool {
			calls++
			return !learned && orig == m2
		}
		res := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/hb", 102, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adp)
		if res.Outcome != LearnServeServe || res.Served != m2 || !res.Consumed || !res.UsedOtherPause || calls != 2 {
			t.Fatalf("Tier 4 claim loss on m1 must advance to m2 and consume once; got %+v calls=%d", res, calls)
		}

		// FinalGate refusal on Tier 4 must call Consume 0 times.
		var gateConsumes int
		adpGate := newDefaultLearnServeAdapter()
		adpGate.finalGate = func(_ *models.Mock, _ bool, _ bool) bool { return false }
		adpGate.consume = func(_, _ *models.Mock, _ bool) bool {
			gateConsumes++
			return true
		}
		resG := LearnServe(eng, models.HTTP, ScopePresentPause, "POST:/hb", 102, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, recs, true, adpGate)
		if resG.Outcome == LearnServeServe || gateConsumes != 0 {
			t.Fatalf("Tier 4 FinalGate refusal must not serve or consume; got %+v consumes=%d", resG, gateConsumes)
		}
	})

	// Tier 3 claim-loss retry, Tier 1a->1b promotion in ScopePresentPause,
	// pre-existing noise/metadata non-aliasing, and Tier 5 FinalGate stop-on-first.
	t.Run("tier3_retry_pause_promote_non_aliasing_and_tier5_gate_stop", func(t *testing.T) {
		m1 := newTestMock("m-t3-1", `{"id":"11111111-1111-4111-8111-111111111111"}`, ts)
		m2 := newTestMock("m-t3-2", `{"id":"11111111-1111-4111-8111-111111111111"}`, ts.Add(time.Second))
		adp3 := newDefaultLearnServeAdapter()
		adp3.consume = func(orig, _ *models.Mock, _ bool) bool { return orig == m2 }
		res3 := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/t3", 103, false, false, []byte(`{"id":"22222222-2222-4222-8222-222222222222"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(m1, []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`), nil, PlacementOwnScope, false, false, false, false, true, nil),
			NewLearnServeRecording(m2, []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`), nil, PlacementOwnScope, false, false, false, false, true, nil),
		}, true, adp3)
		if res3.Outcome != LearnServeServe || res3.Served != m2 || !res3.Consumed {
			t.Fatalf("Tier 3 claim loss on m1 must advance to m2; got %+v", res3)
		}

		// Tier 1a->1b promotion in ScopePresentPause.
		mPauseRead := newTestMock("m-pause-promote", `{"region":"eu"}`, ts)
		adpLose := newDefaultLearnServeAdapter()
		adpLose.consume = func(_, _ *models.Mock, _ bool) bool { return false }
		resP := LearnServe(eng, models.HTTP, ScopePresentPause, "GET:/r", 104, false, false, []byte(`{"region":"eu"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mPauseRead, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, true, false, true, false, nil),
		}, true, adpLose)
		if resP.Outcome != LearnServeServe || resP.Served != mPauseRead || resP.Consumed {
			t.Fatalf("ScopePresentPause Tier 1a reusable claim loss must promote to Tier 2 reuse; got %+v", resP)
		}

		// Pre-existing Spec.ReqBodyNoise & Spec.Metadata must not alias pooled Chosen.
		mAlias := newTestMock("m-alias", `{"region":"eu"}`, ts)
		mAlias.Spec.ReqBodyNoise = map[string][]string{"body.existing": {"v1"}}
		mAlias.Spec.Metadata = map[string]string{"owner": "orig"}
		resA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/alias", 105, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mAlias, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}, true, newDefaultLearnServeAdapter())
		if resA.Outcome != LearnServeServe || !resA.Learned || resA.Served == mAlias {
			t.Fatalf("expected stamped copy; got %+v", resA)
		}
		resA.Served.Spec.Metadata["owner"] = "mutated"
		resA.Served.Spec.ReqBodyNoise["body.existing"][0] = "mutated"
		if mAlias.Spec.Metadata["owner"] != "orig" || mAlias.Spec.ReqBodyNoise["body.existing"][0] != "v1" {
			t.Fatalf("Served copy aliased pooled Chosen metadata or noise slice!")
		}
		core, logs := observer.New(zap.DebugLevel)
		resA.EmitNotice(zap.New(core))
		if logs.Len() != 1 {
			t.Fatalf("expected 1 notice log after LearnServeServe, got %d", logs.Len())
		}

		// Tier 5 FinalGate refusal on candidate 1 stops immediately (0 Consume, never tries cand 2).
		mG1 := newTestMock("m-g1", `{"region":"eu"}`, ts)
		mG2 := newTestMock("m-g2", `{"region":"eu"}`, ts.Add(time.Second))
		var gConsumes int
		adpG := newDefaultLearnServeAdapter()
		adpG.finalGate = func(cand *models.Mock, _ bool, _ bool) bool { return cand.Name != "m-g1" }
		adpG.consume = func(_, _ *models.Mock, _ bool) bool {
			gConsumes++
			return true
		}
		resG5 := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/g5", 106, false, false, []byte(`{"region":"us"}`), nil, nil, origin, nil, []LearnServeRecording{
			NewLearnServeRecording(mG1, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(mG2, []byte(`{"region":"eu"}`), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}, true, adpG)
		if resG5.Outcome != LearnServeRefuse || resG5.DenyReason != DenyFinalGateRefused || gConsumes != 0 {
			t.Fatalf("Tier 5 FinalGate refusal must stop immediately with 0 Consume; got %+v consumes=%d", resG5, gConsumes)
		}
	})
}

func TestLearnServe_SharedPhase1ResultAndBoundedHeap200Callers(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// 1. 200 concurrent callers on K=1000 recordings on ONE shape must share
	// ONE Phase-1 result (single scan, bounded heap) rather than evaluating
	// 200 * K = 200,000 candidates independently.
	t.Run("200_concurrent_callers_share_one_phase1_result_per_shape", func(t *testing.T) {
		var diffCalls atomic.Int64
		eng := New(countingJSONAdapter{calls: &diffCalls}, true, false)
		const K = 1000
		const workers = 200
		recs := make([]LearnServeRecording, 0, K)
		for i := 0; i < K; i++ {
			m := newTestMock(fmt.Sprintf("m-s4-shared-%04d", i), `{"region":"eu","tier":"gold","env":"prod","ver":"v1","tag":"a"}`, ts.Add(time.Duration(i)*time.Millisecond))
			recs = append(recs, NewLearnServeRecording(m, []byte(`{"region":"eu","tier":"gold","env":"prod","ver":"v1","tag":"a"}`), nil, PlacementOwnScope, false, false, false, false, false, nil))
		}
		var mu sync.Mutex
		consumed := make(map[*models.Mock]int, workers)
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(orig, finished *models.Mock, learned bool) bool {
			if !learned || finished == nil || finished == orig {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			if consumed[orig] > 0 {
				return false
			}
			consumed[orig]++
			return true
		}

		startGate := make(chan struct{})
		var wg sync.WaitGroup
		var wins atomic.Int64
		var bad atomic.Int64
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/s4-shared", 1101, false, false, []byte(`{"region":"us","tier":"gold","env":"prod","ver":"v1","tag":"a"}`), nil, nil, origin, nil, recs, true, adp)
				if res.Outcome == LearnServeServe && res.Learned && res.Consumed && res.Served != nil && res.Served != res.Chosen {
					wins.Add(1)
				} else {
					bad.Add(1)
				}
			}()
		}
		close(startGate)
		wg.Wait()

		if wins.Load() != workers || bad.Load() != 0 || len(consumed) != workers {
			t.Fatalf("expected %d distinct wins (0 bad); got wins=%d bad=%d unique=%d", workers, wins.Load(), bad.Load(), len(consumed))
		}
		// Without sharing, 200 callers * K=1000 = 200,000 Diff calls.
		// With one shared Phase-1 result per shape, Phase 1 runs once (1,000
		// calls) plus bounded Phase-2 materialization (<= 25,000 calls total).
		if got := diffCalls.Load(); got > 25000 {
			t.Fatalf("S4: 200 concurrent callers must share one Phase-1 result per shape (diffCalls=%d > 25000)", got)
		}
	})

	// 2. JSON 200-caller heap measurement on K=1000 5-field recordings:
	// retained live heap stays small (shared []int reference, zero retained
	// evaluatedLearnCand graphs per caller) and 200/200 win cleanly.
	t.Run("200_concurrent_callers_json_bounded_heap_and_distinct_claims", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		const K = 1000
		const workers = 200
		recBody := []byte(`{"region":"eu","tier":"gold","env":"prod","ver":"v1","tag":"alpha"}`)
		liveBody := []byte(`{"region":"us","tier":"gold","env":"prod","ver":"v1","tag":"alpha"}`)
		recs := make([]LearnServeRecording, 0, K)
		for i := 0; i < K; i++ {
			m := newTestMock(fmt.Sprintf("m-s4-json-%04d", i), string(recBody), ts.Add(time.Duration(i)*time.Millisecond))
			recs = append(recs, NewLearnServeRecording(m, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil))
		}
		var mu sync.Mutex
		consumed := make(map[*models.Mock]int, workers)
		adp := newDefaultLearnServeAdapter()
		adp.consume = func(orig, finished *models.Mock, learned bool) bool {
			if !learned || finished == nil || finished == orig {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			if consumed[orig] > 0 {
				return false
			}
			consumed[orig]++
			return true
		}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		startGate := make(chan struct{})
		var wg sync.WaitGroup
		var wins atomic.Int64
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/s4-json", 1102, false, false, liveBody, nil, nil, origin, nil, recs, true, adp)
				if res.Outcome == LearnServeServe && res.Learned && res.Consumed && res.Served != nil && res.Served != res.Chosen {
					wins.Add(1)
				}
			}()
		}
		close(startGate)
		wg.Wait()

		runtime.GC()
		runtime.ReadMemStats(&after)
		totalAllocMB := float64(after.TotalAlloc-before.TotalAlloc) / (1024 * 1024)
		var retainedMB float64
		if after.HeapAlloc > before.HeapAlloc {
			retainedMB = float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
		}
		t.Logf("S4 200c x K=%d JSON: wins=%d totalAlloc=%.2fMB retainedHeap=%.2fMB", K, wins.Load(), totalAllocMB, retainedMB)
		if wins.Load() != workers || len(consumed) != workers {
			t.Fatalf("expected %d distinct JSON wins; got wins=%d unique=%d", workers, wins.Load(), len(consumed))
		}
		// Without shared Phase-1 result, 200 * 1000 * ~5KB exceeds 2,000MB TotalAlloc
		// (4,000MB+ under -race). Shared Phase-1 + streaming Phase-2 stays < 500MB.
		if totalAllocMB > 500 {
			t.Fatalf("S4: 200-caller TotalAlloc too high (%.2fMB > 500MB)", totalAllocMB)
		}
		if retainedMB > 16 {
			t.Fatalf("S4: retained heap after GC too high (%.2fMB > 16MB)", retainedMB)
		}
	})

	// 3. Streaming commonPaths ambiguity/subset parity across all 6 shapes.
	t.Run("streaming_phase1_subset_and_tie_ambiguity_parity", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		live := []byte(`{"a":"newA","b":"newB","c":"newC"}`)
		cases := []struct {
			name        string
			bodies      []string
			wantOutcome LearnServeOutcome
			wantReason  LearnDenyReason
			wantIdx     int
		}{
			{"two_equal_min", []string{`{"a":"oldA","b":"newB","c":"newC"}`, `{"a":"oldA2","b":"newB","c":"newC"}`}, LearnServeServe, DenyNone, 0},
			{"two_disjoint_tie", []string{`{"a":"oldA","b":"newB","c":"newC"}`, `{"a":"newA","b":"oldB","c":"newC"}`}, LearnServeRefuse, DenyAmbiguousCandidates, -1},
			{"min_then_superset", []string{`{"a":"oldA","b":"newB","c":"newC"}`, `{"a":"oldA","b":"oldB","c":"newC"}`}, LearnServeServe, DenyNone, 0},
			{"superset_then_min", []string{`{"a":"oldA","b":"oldB","c":"newC"}`, `{"a":"oldA","b":"newB","c":"newC"}`}, LearnServeServe, DenyNone, 1},
			{"superset_and_disjoint_min", []string{`{"a":"oldA","b":"oldB","c":"newC"}`, `{"a":"newA","b":"newB","c":"oldC"}`}, LearnServeRefuse, DenyAmbiguousCandidates, -1},
			{"two_supersets_and_common_min", []string{`{"a":"oldA","b":"oldB","c":"newC"}`, `{"a":"oldA","b":"newB","c":"oldC"}`, `{"a":"oldA","b":"newB","c":"newC"}`}, LearnServeServe, DenyNone, 2},
		}
		for i, tc := range cases {
			recs := make([]LearnServeRecording, 0, len(tc.bodies))
			mocks := make([]*models.Mock, 0, len(tc.bodies))
			for j, b := range tc.bodies {
				m := newTestMock(fmt.Sprintf("m-stream-%d-%d", i, j), b, ts.Add(time.Duration(j)*time.Millisecond))
				mocks = append(mocks, m)
				recs = append(recs, NewLearnServeRecording(m, []byte(b), nil, PlacementOwnScope, false, false, false, false, false, nil))
			}
			res := LearnServe(eng, models.HTTP, ScopeOpenTest, fmt.Sprintf("POST:/stream-%d", i), uint64(1200+i), false, false, live, nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
			if res.Outcome != tc.wantOutcome || res.DenyReason != tc.wantReason {
				t.Fatalf("%s: got (%v, %v), want (%v, %v)", tc.name, res.Outcome, res.DenyReason, tc.wantOutcome, tc.wantReason)
			}
			if tc.wantIdx >= 0 && res.Chosen != mocks[tc.wantIdx] {
				t.Fatalf("%s: chose %v, want idx %d (%v)", tc.name, res.Chosen, tc.wantIdx, mocks[tc.wantIdx])
			}
		}
	})
}

func TestLearnServe_R12_Phase1CacheKeyAndBypassSoundness(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// S1a: bodies longer than 128 bytes sharing identical first/last 64+ bytes
	// but differing in the middle must never collide in Phase-1 cache.
	t.Run("S1_full_body_middle_diff_no_128b_truncation", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		padHead := strings.Repeat("a", 72)
		padTail := strings.Repeat("z", 72)
		makeBody := func(a, b string) string {
			return fmt.Sprintf(`{"head":%q,"midA":%q,"midB":%q,"tail":%q}`, padHead, a, b, padTail)
		}
		live := []byte(makeBody("liveA", "liveB"))

		// Call 1: m0 differs only on midA (minimal), m1 differs on midA+midB.
		// All values have identical byte length (5) so len(rec) matches too.
		m0a := newTestMock("m-mid-0", makeBody("oldAA", "liveB"), ts)
		m1a := newTestMock("m-mid-1", makeBody("oldAA", "oldBB"), ts.Add(time.Millisecond))
		recsA := []LearnServeRecording{
			NewLearnServeRecording(m0a, []byte(m0a.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1a, []byte(m1a.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/mid-diff", 1201, false, false, live, nil, nil, origin, nil, recsA, true, newDefaultLearnServeAdapter())
		if resA.Outcome != LearnServeServe || resA.Chosen != m0a || len(resA.SortedPaths) != 1 || resA.SortedPaths[0] != "body.midA" {
			t.Fatalf("call 1: got outcome=%v chosen=%v paths=%v, want m0a [body.midA]", resA.Outcome, resA.Chosen, resA.SortedPaths)
		}

		// Call 2 (same SetGen, same names/timestamps, same len, same head/tail 64B):
		// m0 differs on midA+midB, m1 differs ONLY on midB -> must choose m1 [body.midB].
		m0b := newTestMock("m-mid-0", makeBody("oldAA", "oldBB"), ts)
		m1b := newTestMock("m-mid-1", makeBody("liveA", "oldBB"), ts.Add(time.Millisecond))
		recsB := []LearnServeRecording{
			NewLearnServeRecording(m0b, []byte(m0b.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1b, []byte(m1b.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resB := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/mid-diff", 1201, false, false, live, nil, nil, origin, nil, recsB, true, newDefaultLearnServeAdapter())
		if resB.Outcome != LearnServeServe || resB.Chosen != m1b || len(resB.SortedPaths) != 1 || resB.SortedPaths[0] != "body.midB" {
			t.Fatalf("call 2 (middle diff >128B): got outcome=%v chosen=%v paths=%v, want m1b [body.midB]", resB.Outcome, resB.Chosen, resB.SortedPaths)
		}
	})

	// S1b: candidates with RecordedBody==nil rely on adapter.RecordedBody(m)
	// and must hash the adapter-supplied full body rather than empty bytes.
	t.Run("S1_adapter_recorded_body_fallback_distinct", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		live := []byte(`{"a":"liveA","b":"liveB"}`)

		m0a := newTestMock("m-adp-0", `{"a":"oldA","b":"liveB"}`, ts)
		m1a := newTestMock("m-adp-1", `{"a":"oldA","b":"oldB"}`, ts.Add(time.Millisecond))
		recsA := []LearnServeRecording{
			NewLearnServeRecording(m0a, nil, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1a, nil, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/adp-body", 1202, false, false, live, nil, nil, origin, nil, recsA, true, newDefaultLearnServeAdapter())
		if resA.Outcome != LearnServeServe || resA.Chosen != m0a || len(resA.SortedPaths) != 1 || resA.SortedPaths[0] != "body.a" {
			t.Fatalf("call 1: got outcome=%v chosen=%v paths=%v, want m0a [body.a]", resA.Outcome, resA.Chosen, resA.SortedPaths)
		}

		m0b := newTestMock("m-adp-0", `{"a":"oldA","b":"oldB"}`, ts)
		m1b := newTestMock("m-adp-1", `{"a":"liveA","b":"oldB"}`, ts.Add(time.Millisecond))
		recsB := []LearnServeRecording{
			NewLearnServeRecording(m0b, nil, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1b, nil, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resB := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/adp-body", 1202, false, false, live, nil, nil, origin, nil, recsB, true, newDefaultLearnServeAdapter())
		if resB.Outcome != LearnServeServe || resB.Chosen != m1b || len(resB.SortedPaths) != 1 || resB.SortedPaths[0] != "body.b" {
			t.Fatalf("call 2 (adapter.RecordedBody fallback): got outcome=%v chosen=%v paths=%v, want m1b [body.b]", resB.Outcome, resB.Chosen, resB.SortedPaths)
		}
	})

	// S2: Phase-1 key must include ReqBodyNoise/StoredNoise k/v (not just len),
	// Mock.Noise, Kind, HTTP headers, and tagged/delimited Metadata keys.
	t.Run("S2_req_body_noise_mock_noise_headers_and_metadata_distinct", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		live := []byte(`{"a":"liveA","b":"liveB"}`)
		recBody := []byte(`{"a":"oldA","b":"oldB"}`)

		// Subcase A: same len(ReqBodyNoise)==1 but different key names.
		m0a := newTestMock("m-rbn-0", string(recBody), ts)
		m0a.Spec.ReqBodyNoise = map[string][]string{"body.a": {}}
		m1a := newTestMock("m-rbn-1", string(recBody), ts.Add(time.Millisecond))
		m1a.Spec.ReqBodyNoise = map[string][]string{"body.unused": {}}
		recsA := []LearnServeRecording{
			NewLearnServeRecording(m0a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/rbn", 1203, false, false, live, nil, nil, origin, nil, recsA, true, newDefaultLearnServeAdapter())
		if resA.Outcome != LearnServeServe || resA.Chosen != m0a || len(resA.SortedPaths) != 1 || resA.SortedPaths[0] != "body.b" {
			t.Fatalf("ReqBodyNoise call 1: got outcome=%v chosen=%v paths=%v, want m0a [body.b]", resA.Outcome, resA.Chosen, resA.SortedPaths)
		}

		m0b := newTestMock("m-rbn-0", string(recBody), ts)
		m0b.Spec.ReqBodyNoise = map[string][]string{"body.unused": {}}
		m1b := newTestMock("m-rbn-1", string(recBody), ts.Add(time.Millisecond))
		m1b.Spec.ReqBodyNoise = map[string][]string{"body.a": {}}
		recsB := []LearnServeRecording{
			NewLearnServeRecording(m0b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		resB := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/rbn", 1203, false, false, live, nil, nil, origin, nil, recsB, true, newDefaultLearnServeAdapter())
		if resB.Outcome != LearnServeServe || resB.Chosen != m1b || len(resB.SortedPaths) != 1 || resB.SortedPaths[0] != "body.b" {
			t.Fatalf("ReqBodyNoise call 2 (same len=1 diff key): got outcome=%v chosen=%v paths=%v, want m1b [body.b]", resB.Outcome, resB.Chosen, resB.SortedPaths)
		}

		// Subcase B: Mock.Noise masks oldA on m0 vs m1.
		n0a := newTestMock("m-mn-0", string(recBody), ts)
		n0a.Noise = []string{"^oldA$"}
		n1a := newTestMock("m-mn-1", string(recBody), ts.Add(time.Millisecond))
		nRecsA := []LearnServeRecording{
			NewLearnServeRecording(n0a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(n1a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		nResA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/mnoise", 1204, false, false, live, nil, nil, origin, nil, nRecsA, true, newDefaultLearnServeAdapter())
		if nResA.Outcome != LearnServeServe || nResA.Chosen != n0a || len(nResA.SortedPaths) != 1 || nResA.SortedPaths[0] != "body.b" {
			t.Fatalf("Mock.Noise call 1: got outcome=%v chosen=%v paths=%v, want n0a [body.b]", nResA.Outcome, nResA.Chosen, nResA.SortedPaths)
		}

		n0b := newTestMock("m-mn-0", string(recBody), ts)
		n1b := newTestMock("m-mn-1", string(recBody), ts.Add(time.Millisecond))
		n1b.Noise = []string{"^oldA$"}
		nRecsB := []LearnServeRecording{
			NewLearnServeRecording(n0b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(n1b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		nResB := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/mnoise", 1204, false, false, live, nil, nil, origin, nil, nRecsB, true, newDefaultLearnServeAdapter())
		if nResB.Outcome != LearnServeServe || nResB.Chosen != n1b || len(nResB.SortedPaths) != 1 || nResB.SortedPaths[0] != "body.b" {
			t.Fatalf("Mock.Noise call 2: got outcome=%v chosen=%v paths=%v, want n1b [body.b]", nResB.Outcome, nResB.Chosen, nResB.SortedPaths)
		}

		// Subcase C: Metadata keployPII=blanked, Mock.Kind, and HTTPReq.Header
		// differences on the same SetGen must never collide in Phase-1 cache.
		k0a := newTestMock("m-pii-0", string(recBody), ts)
		k0a.Spec.Metadata = map[string]string{PIIMetadataKey: PIIBlankedStamp}
		kRecsA := []LearnServeRecording{
			NewLearnServeRecording(k0a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		kResA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/pii-blank", 1205, false, false, live, nil, nil, origin, nil, kRecsA, true, newDefaultLearnServeAdapter())
		if kResA.Outcome != LearnServeNotMine || kResA.DenyReason != DenyExactOrNewIDExists {
			t.Fatalf("keployPII=blanked call 1: got (%v, %v), want (LearnServeNotMine, DenyExactOrNewIDExists)", kResA.Outcome, kResA.DenyReason)
		}
		k0b := newTestMock("m-pii-0", string(recBody), ts)
		kRecsB := []LearnServeRecording{
			NewLearnServeRecording(k0b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		kResB := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/pii-blank", 1205, false, false, live, nil, nil, origin, nil, kRecsB, true, newDefaultLearnServeAdapter())
		if kResB.Outcome != LearnServeServe || kResB.Chosen != k0b {
			t.Fatalf("S2: cleared keployPII=blanked reused stale cache: got (%v, %v), want LearnServeServe", kResB.Outcome, kResB.DenyReason)
		}

		// Subcase D: HTTPReq.Header and Mock.Kind read by adapter.Diff must
		// distinguish Phase-1 cache keys on the same SetGen.
		hdrEng := New(headerAwareJSONAdapter{}, true, false)
		h0a := newTestMock("m-hdr-0", string(recBody), ts)
		h0a.Spec.HTTPReq.Header = map[string]string{"Content-Type": "application/octet-stream"}
		h1a := newTestMock("m-hdr-1", string(recBody), ts.Add(time.Millisecond))
		h1a.Spec.HTTPReq.Header = map[string]string{"Content-Type": "application/json"}
		hRecsA := []LearnServeRecording{
			NewLearnServeRecording(h0a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(h1a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		hResA := LearnServe(hdrEng, models.HTTP, ScopeOpenTest, "POST:/hdr", 1209, false, false, live, nil, nil, origin, nil, hRecsA, true, newDefaultLearnServeAdapter())
		if hResA.Outcome != LearnServeServe || hResA.Chosen != h1a {
			t.Fatalf("header-aware call 1: got (%v, %v, chosen=%v), want h1a", hResA.Outcome, hResA.DenyReason, hResA.Chosen)
		}
		h0b := newTestMock("m-hdr-0", string(recBody), ts)
		h0b.Spec.HTTPReq.Header = map[string]string{"Content-Type": "application/json"}
		h1b := newTestMock("m-hdr-1", string(recBody), ts.Add(time.Millisecond))
		h1b.Spec.HTTPReq.Header = map[string]string{"Content-Type": "application/octet-stream"}
		hRecsB := []LearnServeRecording{
			NewLearnServeRecording(h0b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(h1b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		hResB := LearnServe(hdrEng, models.HTTP, ScopeOpenTest, "POST:/hdr", 1209, false, false, live, nil, nil, origin, nil, hRecsB, true, newDefaultLearnServeAdapter())
		if hResB.Outcome != LearnServeServe || hResB.Chosen != h0b {
			t.Fatalf("S2: HTTPReq.Header swap reused stale cache: got (%v, %v, chosen=%v), want h0b", hResB.Outcome, hResB.DenyReason, hResB.Chosen)
		}

		// Mock.Kind difference (adapter marks GRPC_EXPORT non-comparable).
		mk0a := newTestMock("m-kind-0", string(recBody), ts)
		mk0a.Kind = models.GRPC_EXPORT
		mk1a := newTestMock("m-kind-1", string(recBody), ts.Add(time.Millisecond))
		mk1a.Kind = models.HTTP
		mkRecsA := []LearnServeRecording{
			NewLearnServeRecording(mk0a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(mk1a, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		mkResA := LearnServe(hdrEng, models.HTTP, ScopeOpenTest, "POST:/kind", 1210, false, false, live, nil, nil, origin, nil, mkRecsA, true, newDefaultLearnServeAdapter())
		if mkResA.Outcome != LearnServeServe || mkResA.Chosen != mk1a {
			t.Fatalf("Kind call 1: got (%v, %v, chosen=%v), want mk1a", mkResA.Outcome, mkResA.DenyReason, mkResA.Chosen)
		}
		mk0b := newTestMock("m-kind-0", string(recBody), ts)
		mk0b.Kind = models.HTTP
		mk1b := newTestMock("m-kind-1", string(recBody), ts.Add(time.Millisecond))
		mk1b.Kind = models.GRPC_EXPORT
		mkRecsB := []LearnServeRecording{
			NewLearnServeRecording(mk0b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(mk1b, recBody, nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		mkResB := LearnServe(hdrEng, models.HTTP, ScopeOpenTest, "POST:/kind", 1210, false, false, live, nil, nil, origin, nil, mkRecsB, true, newDefaultLearnServeAdapter())
		if mkResB.Outcome != LearnServeServe || mkResB.Chosen != mk0b {
			t.Fatalf("S2: Mock.Kind swap reused stale cache: got (%v, %v, chosen=%v), want mk0b", mkResB.Outcome, mkResB.DenyReason, mkResB.Chosen)
		}
	})

	// S3: callers supplying NormalizePath, IsExemptDiff, or CustomLeafExtractor
	// must bypass both learnPhase1Cache and learnPhase1InFlight.
	t.Run("S3_callbacks_bypass_cache_and_inflight", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		live := []byte(`{"a":"liveA","b":"liveB"}`)
		m0 := newTestMock("m-cb-0", `{"a":"oldA","b":"liveB"}`, ts)
		m1 := newTestMock("m-cb-1", `{"a":"liveA","b":"oldB"}`, ts.Add(time.Millisecond))
		recs := []LearnServeRecording{
			NewLearnServeRecording(m0, []byte(m0.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(m1, []byte(m1.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}

		// Subcase A: NormalizePath maps both body.a and body.b -> body.shared (serves m0),
		// then a nil-NormalizePath caller on the same SetGen must refuse as ambiguous.
		adpNorm := newDefaultLearnServeAdapter()
		adpNorm.normalizePath = func(p string) (string, bool) { return "body.shared", true }
		resNorm := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/cb-norm", 1206, false, false, live, nil, nil, origin, nil, recs, true, adpNorm)
		if resNorm.Outcome != LearnServeServe {
			t.Fatalf("NormalizePath call: got (%v, %v), want LearnServeServe", resNorm.Outcome, resNorm.DenyReason)
		}
		resPlain := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/cb-norm", 1206, false, false, live, nil, nil, origin, nil, recs, true, newDefaultLearnServeAdapter())
		if resPlain.Outcome != LearnServeRefuse || resPlain.DenyReason != DenyAmbiguousCandidates {
			t.Fatalf("S3: nil-NormalizePath caller reused NormalizePath cache: got (%v, %v), want DenyAmbiguousCandidates", resPlain.Outcome, resPlain.DenyReason)
		}

		// Subcase B: IsExemptDiff exempts body.c (picks mE1), then different IsExemptDiff
		// exempts body.b (must pick mE0, not cached mE1).
		mE0 := newTestMock("m-ex-0", `{"a":"oldA","b":"oldB","c":"liveC"}`, ts)
		mE1 := newTestMock("m-ex-1", `{"a":"oldA","b":"liveB","c":"oldC"}`, ts.Add(time.Millisecond))
		liveE := []byte(`{"a":"liveA","b":"liveB","c":"liveC"}`)
		recsE := []LearnServeRecording{
			NewLearnServeRecording(mE0, []byte(mE0.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(mE1, []byte(mE1.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		adpEx1 := newDefaultLearnServeAdapter()
		adpEx1.isExempt = func(_ *models.Mock, path, _, _ string) bool { return path == "body.c" }
		resEx1 := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/cb-exempt", 1207, false, false, liveE, nil, nil, origin, nil, recsE, true, adpEx1)
		if resEx1.Outcome != LearnServeServe || resEx1.Chosen != mE1 {
			t.Fatalf("IsExemptDiff call 1: got (%v, %v, chosen=%v), want mE1", resEx1.Outcome, resEx1.DenyReason, resEx1.Chosen)
		}
		adpEx2 := newDefaultLearnServeAdapter()
		adpEx2.isExempt = func(_ *models.Mock, path, _, _ string) bool { return path == "body.b" }
		resEx2 := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/cb-exempt", 1207, false, false, liveE, nil, nil, origin, nil, recsE, true, adpEx2)
		if resEx2.Outcome != LearnServeServe || resEx2.Chosen != mE0 {
			t.Fatalf("S3: IsExemptDiff call 2 reused call 1 cache: got (%v, %v, chosen=%v), want mE0", resEx2.Outcome, resEx2.DenyReason, resEx2.Chosen)
		}

		// Subcase C: two concurrent callers with different CustomLeafExtractor
		// closures on identical inputs must NOT coalesce in learnPhase1InFlight.
		inFlightEntered := make(chan struct{})
		releaseLeader := make(chan struct{})
		var enteredOnce sync.Once
		c0 := newTestMock("m-ext-0", `{"a":"oldA","b":"liveB"}`, ts)
		c1 := newTestMock("m-ext-1", `{"a":"liveA","b":"oldB"}`, ts.Add(time.Millisecond))
		recsC := []LearnServeRecording{
			NewLearnServeRecording(c0, []byte(c0.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
			NewLearnServeRecording(c1, []byte(c1.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
		}
		liveC := []byte(`{"a":"liveA","b":"liveB"}`)
		adpExt1 := newDefaultLearnServeAdapter()
		adpExt1.extractor = CustomLeafExtractor(func(body []byte, _ []string, add func(string, string)) bool {
			enteredOnce.Do(func() {
				close(inFlightEntered)
				<-releaseLeader
			})
			s := string(body)
			if strings.Contains(s, "oldB") {
				return false
			}
			if strings.Contains(s, "oldA") {
				add("body.a", "oldA")
				return true
			}
			add("body.a", "liveA")
			return true
		})
		adpExt2 := newDefaultLearnServeAdapter()
		adpExt2.extractor = CustomLeafExtractor(func(body []byte, _ []string, add func(string, string)) bool {
			s := string(body)
			if strings.Contains(s, "oldA") {
				return false
			}
			if strings.Contains(s, "oldB") {
				add("body.b", "oldB")
				return true
			}
			add("body.b", "liveB")
			return true
		})

		var res1, res2 LearnServeResult
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			res1 = LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/cb-ext", 1208, false, false, liveC, nil, nil, origin, nil, recsC, true, adpExt1)
		}()
		<-inFlightEntered
		// Release leader after 50ms even if caller 2 coalesced onto inFlight so
		// the RED test fails deterministically instead of deadlocking.
		go func() {
			time.Sleep(50 * time.Millisecond)
			close(releaseLeader)
		}()
		res2 = LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/cb-ext", 1208, false, false, liveC, nil, nil, origin, nil, recsC, true, adpExt2)
		wg.Wait()
		if res1.Outcome != LearnServeServe || res1.Chosen != c0 {
			t.Fatalf("CustomLeafExtractor caller 1: got (%v, %v, chosen=%v), want c0", res1.Outcome, res1.DenyReason, res1.Chosen)
		}
		if res2.Outcome != LearnServeServe || res2.Chosen != c1 {
			t.Fatalf("S3: CustomLeafExtractor caller 2 coalesced with caller 1 inFlight: got (%v, %v, chosen=%v), want c1", res2.Outcome, res2.DenyReason, res2.Chosen)
		}
	})
}

type countingJSONAdapter struct {
	testJSONAdapter
	calls *atomic.Int64
}

func (a countingJSONAdapter) Diff(m *models.Mock, recorded, live []byte, known map[string][]string, typeStrict map[string]struct{}, valueChangesOnly bool, valIsNoise func(string) bool) (map[string][]string, bool) {
	a.calls.Add(1)
	return a.testJSONAdapter.Diff(m, recorded, live, known, typeStrict, valueChangesOnly, valIsNoise)
}

type headerAwareJSONAdapter struct{ testJSONAdapter }

func (a headerAwareJSONAdapter) Diff(m *models.Mock, recorded, live []byte, known map[string][]string, typeStrict map[string]struct{}, valueChangesOnly bool, valIsNoise func(string) bool) (map[string][]string, bool) {
	if m != nil && (m.Kind == models.GRPC_EXPORT || (m.Spec.HTTPReq != nil && m.Spec.HTTPReq.Header["Content-Type"] == "application/octet-stream")) {
		return nil, false
	}
	return a.testJSONAdapter.Diff(m, recorded, live, known, typeStrict, valueChangesOnly, valIsNoise)
}

func TestLearnServe_R13_Phase1CacheBoundsAndDetectorGen(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// S1a: large rawPath keys (64 keys x 140 KiB = ~9 MiB > 8 MiB shape cap)
	// must be charged into approxBytes and trigger overflow=true instead of
	// entering learnPhase1Cache under a tiny approxBytes estimate.
	t.Run("S1_large_raw_path_keys_charged_and_overflow_cap", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		const numKeys = 64
		const keyLen = 140 << 10
		var recB, liveB strings.Builder
		recB.WriteByte('{')
		liveB.WriteByte('{')
		pad := strings.Repeat("k", keyLen)
		for i := 0; i < numKeys; i++ {
			if i > 0 {
				recB.WriteByte(',')
				liveB.WriteByte(',')
			}
			k := fmt.Sprintf("p%02d_%s", i, pad)
			fmt.Fprintf(&recB, "%q:\"a\"", k)
			fmt.Fprintf(&liveB, "%q:\"b\"", k)
		}
		recB.WriteByte('}')
		liveB.WriteByte('}')
		recBytes := []byte(recB.String())
		liveBytes := []byte(liveB.String())
		m := newTestMock("m-bigkeys", recB.String(), ts)
		raw := buildLearnPhase1Raw(LearnGuardRequest{
			Engine:   eng,
			Kind:     models.HTTP,
			ShapeKey: "POST:/bigkeys",
			SetGen:   1301,
			Scope:    ScopeOpenTest,
			LiveBody: liveBytes,
			Origin:   origin,
			Candidates: []LearnCandidate{{
				Mock:         m,
				RecordedBody: recBytes,
			}},
		})
		if !raw.overflow {
			t.Fatalf("S1a: expected overflow=true for ~9MiB rawPaths (> 8MiB cap); got overflow=false approxBytes=%d paths=%d", raw.approxBytes, len(raw.allRawPaths))
		}
	})

	// S1b: K=30,000 candidates breaking on candidate 0 (candEvalExactOrNoFresh)
	// must clip candsOut backing capacity instead of retaining 30,000*40B (~1.14MiB)
	// under a 32-byte approxBytes estimate.
	t.Run("S1_early_break_k30000_clips_cands_cap", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		const K = 30000
		body := []byte(`{"region":"eu"}`)
		m0 := newTestMock("m-k30k-0", string(body), ts)
		cands := make([]LearnCandidate, K)
		for i := 0; i < K; i++ {
			cands[i] = LearnCandidate{Mock: m0, RecordedBody: body}
		}
		raw := buildLearnPhase1Raw(LearnGuardRequest{
			Engine:     eng,
			Kind:       models.HTTP,
			ShapeKey:   "POST:/k30k-early",
			SetGen:     1302,
			Scope:      ScopeOpenTest,
			LiveBody:   body,
			Origin:     origin,
			Candidates: cands,
		})
		if raw.overflow {
			t.Fatalf("S1b: unexpected overflow on 1-entry early break")
		}
		if cap(raw.cands) > 16 {
			t.Fatalf("S1b: unclipped candsOut retains %d-slot backing array (~%dB); want cap <= 16", cap(raw.cands), cap(raw.cands)*40)
		}
		if raw.approxBytes < cap(raw.cands)*40 {
			t.Fatalf("S1b: approxBytes=%d undercounts cap(raw.cands)*40=%d", raw.approxBytes, cap(raw.cands)*40)
		}
	})

	// S2: swapping RegisterMaskedValueDetector on the same SetGen must
	// invalidate Phase-1 cache reuse so an unmasked field is never hidden by a
	// stale allMasked summary.
	t.Run("S2_registered_detector_swap_same_setgen", func(t *testing.T) {
		defer RegisterMaskedValueDetector(nil)
		eng := New(testJSONAdapter{}, true, false)
		live := []byte(`{"note":"secret-val-2","region":"us"}`)
		makeMocks := func() (*models.Mock, *models.Mock, []LearnServeRecording) {
			m0 := newTestMock("m-det-0", `{"note":"secret-val","region":"eu"}`, ts)
			m0.Spec.Metadata = map[string]string{
				PIIMetadataKey:       "v1:abc",
				PIIFieldsMetadataKey: "body.other",
			}
			m1 := newTestMock("m-det-1", `{"note":"secret-val-2","region":"eu"}`, ts.Add(time.Millisecond))
			m1.Spec.Metadata = map[string]string{
				PIIMetadataKey:       "v1:abc",
				PIIFieldsMetadataKey: "body.other",
			}
			recs := []LearnServeRecording{
				NewLearnServeRecording(m0, []byte(m0.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
				NewLearnServeRecording(m1, []byte(m1.Spec.HTTPReq.Body), nil, PlacementOwnScope, false, false, false, false, false, nil),
			}
			return m0, m1, recs
		}

		// Call 1 with detector marking body.note masked -> m0 and m1 tie on [body.region],
		// m0 wins in recorded order with only [body.region].
		RegisterMaskedValueDetector(func(_ *models.Mock, path, _, _ string) (string, bool) {
			return "secret", path == "body.note" || path == "note"
		})
		m0a, _, recsA := makeMocks()
		resA := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/det-swap", 1303, false, false, live, nil, nil, origin, nil, recsA, true, newDefaultLearnServeAdapter())
		if resA.Outcome != LearnServeServe || resA.Chosen != m0a || len(resA.SortedPaths) != 1 || resA.SortedPaths[0] != "body.region" {
			t.Fatalf("call 1 (detector ON): got (%v, %v, chosen=%v, paths=%v), want m0a [body.region]", resA.Outcome, resA.DenyReason, resA.Chosen, resA.SortedPaths)
		}

		// Clear detector on the SAME SetGen=1303 -> body.note is no longer masked,
		// so m1 ([body.region] only) is strictly minimal over m0 ([body.note, body.region]).
		RegisterMaskedValueDetector(nil)
		_, m1b, recsB := makeMocks()
		resB := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/det-swap", 1303, false, false, live, nil, nil, origin, nil, recsB, true, newDefaultLearnServeAdapter())
		if resB.Outcome != LearnServeServe || resB.Chosen != m1b || len(resB.SortedPaths) != 1 || resB.SortedPaths[0] != "body.region" {
			t.Fatalf("S2: detector cleared on same SetGen reused stale cache: got (%v, %v, chosen=%v, paths=%v), want m1b [body.region]", resB.Outcome, resB.DenyReason, resB.Chosen, resB.SortedPaths)
		}
	})
}

func TestLearnServe_R14_BackingArrayReleaseUnder63MaskedPaths(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// 63 masked paths + 1 unmasked path across K=5,000 candidates:
	// slices.Clip alone pins 64*72=4,608B+ backing arrays per candidate (~24MB
	// retained live heap under ~0.7MB approxBytes). Exact-length cloning releases
	// the oversized backing arrays so live retained heap matches approxBytes.
	eng := New(testJSONAdapter{}, true, false)
	var recB, liveB, piiB strings.Builder
	recB.WriteByte('{')
	liveB.WriteByte('{')
	for i := 0; i < 63; i++ {
		if i > 0 {
			recB.WriteByte(',')
			liveB.WriteByte(',')
			piiB.WriteByte(',')
		}
		fmt.Fprintf(&recB, `"m%02d":"b"`, i)
		fmt.Fprintf(&liveB, `"m%02d":"a"`, i)
		fmt.Fprintf(&piiB, "body.m%02d", i)
	}
	recB.WriteString(`,"u":"2"}`)
	liveB.WriteString(`,"u":"1"}`)

	recBytes := []byte(recB.String())
	liveBytes := []byte(liveB.String())
	m := newTestMock("m-63mask", recB.String(), ts)
	m.Spec.Metadata = map[string]string{
		PIIMetadataKey:       "v1:abc",
		PIIFieldsMetadataKey: piiB.String(),
	}
	const K = 5000
	cands := make([]LearnCandidate, K)
	for i := 0; i < K; i++ {
		cands[i] = LearnCandidate{Mock: m, RecordedBody: recBytes}
	}

	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	raw := buildLearnPhase1Raw(LearnGuardRequest{
		Engine:     eng,
		Kind:       models.HTTP,
		ShapeKey:   "POST:/63masked",
		SetGen:     1401,
		Scope:      ScopeOpenTest,
		LiveBody:   liveBytes,
		Origin:     origin,
		Candidates: cands,
	})

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(raw)

	if raw.overflow {
		t.Fatalf("unexpected overflow for K=%d with 1 unmasked path (approxBytes=%d)", K, raw.approxBytes)
	}
	var retainedMB float64
	if after.HeapAlloc > before.HeapAlloc {
		retainedMB = float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("R14 63-masked+1-unmasked K=%d: approxBytes=%d retainedHeap=%.2fMB", K, raw.approxBytes, retainedMB)
	// Without backing-array release, 5,000 * 4,608B pins ~24MB live heap.
	// With exact-length cloning, retained heap stays <= 4MB.
	if retainedMB > 4.0 {
		t.Fatalf("S1: *learnPhase1Raw pinned oversized backing arrays: retainedHeap=%.2fMB > 4.0MB (approxBytes=%d)", retainedMB, raw.approxBytes)
	}
}

func TestLearnServe_R15_RawPathCanonicalizationAfterInternCap(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	origin := dynamicval.Options{
		IsKnownValueAt:       func(string, time.Time) bool { return false },
		IsKnownRecordedValue: func(string) bool { return false },
	}

	// Candidate 0 fills intern to 4,096 distinct strings via 2,048 differing
	// array elements. Candidates 1..K-1 then differ on a single 50 KiB key P.
	// Without canonicalizing rp via rawPathSeen, each candidate retains its own
	// fresh 50 KiB "body."+P string (~25 MB for K=500 under ~210 KB approxBytes).
	eng := New(testJSONAdapter{}, true, false)
	const arrN = 2048
	const K = 500
	bigKey := strings.Repeat("k", 50000)

	buildArr := func(prefix string) string {
		var b strings.Builder
		b.WriteByte('[')
		for i := 0; i < arrN; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"%s%d"`, prefix, i)
		}
		b.WriteByte(']')
		return b.String()
	}
	wArr := buildArr("w")
	vArr := buildArr("v")

	liveBody := []byte(fmt.Sprintf(`{"a":%s,%q:"w0"}`, wArr, bigKey))
	rec0Body := []byte(fmt.Sprintf(`{"a":%s,%q:"w0"}`, vArr, bigKey))
	recOtherBody := []byte(fmt.Sprintf(`{"a":%s,%q:"v0"}`, wArr, bigKey))

	m0 := newTestMock("m-r15-0", string(rec0Body), ts)
	mOther := newTestMock("m-r15-other", string(recOtherBody), ts.Add(time.Millisecond))
	cands := make([]LearnCandidate, K)
	cands[0] = LearnCandidate{Mock: m0, RecordedBody: rec0Body}
	for i := 1; i < K; i++ {
		cands[i] = LearnCandidate{Mock: mOther, RecordedBody: recOtherBody}
	}

	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	raw := buildLearnPhase1Raw(LearnGuardRequest{
		Engine:     eng,
		Kind:       models.HTTP,
		ShapeKey:   "POST:/r15-rawpath-intern",
		SetGen:     1501,
		Scope:      ScopeOpenTest,
		LiveBody:   liveBody,
		Origin:     origin,
		Candidates: cands,
	})

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(cands)
	runtime.KeepAlive(raw)

	if raw.overflow {
		t.Fatalf("unexpected overflow for K=%d (approxBytes=%d)", K, raw.approxBytes)
	}
	var retainedMB float64
	if after.HeapAlloc > before.HeapAlloc {
		retainedMB = float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("R15 post-intern-cap rawPath K=%d: approxBytes=%d retainedHeap=%.2fMB", K, raw.approxBytes, retainedMB)
	// Without canonicalizing rp via rawPathSeen, 499 distinct 50 KiB strings
	// pin ~24.9 MB live heap under ~210 KB approxBytes. With canonicalization,
	// retained heap stays <= 2.0 MB.
	if retainedMB > 2.0 {
		t.Fatalf("S1: uncanonicalized rawPath after intern=4096 pinned duplicate strings: retainedHeap=%.2fMB > 2.0MB (approxBytes=%d)", retainedMB, raw.approxBytes)
	}
}
