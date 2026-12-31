package mocknoise

import (
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type testJSONAdapter struct{ JSONDiffer }

func (testJSONAdapter) RecordedBody(m *models.Mock) ([]byte, bool) {
	if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPReq.Body == "" {
		return nil, false
	}
	return []byte(m.Spec.HTTPReq.Body), true
}

func (testJSONAdapter) StoredNoise(m *models.Mock) map[string][]string {
	if m == nil {
		return nil
	}
	return m.Spec.ReqBodyNoise
}

func (testJSONAdapter) SetLearnedNoise(m *models.Mock, merged map[string][]string) {
	if m != nil {
		m.Spec.ReqBodyNoise = merged
	}
}

func (testJSONAdapter) RecordedValueIsNoise(_ *models.Mock) func(string) bool { return nil }

func newTestMock(name, body string, ts time.Time) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			HTTPReq:          &models.HTTPReq{Body: body},
			Metadata:         map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func baseGuardReq(eng *Engine, scope LearnScope, live string, cands ...LearnCandidate) LearnGuardRequest {
	return LearnGuardRequest{
		Engine:   eng,
		Kind:     models.HTTP,
		ShapeKey: "POST:/orders",
		SetGen:   1,
		Scope:    scope,
		LiveBody: []byte(live),
		Origin: dynamicval.Options{
			IsKnownValueAt:       func(string, time.Time) bool { return false },
			IsKnownRecordedValue: func(string) bool { return false },
		},
		Candidates: cands,
	}
}

func TestLearnGuard_PlainWordTenantsAcmeGlobexAndRandomRegion(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	eng := New(testJSONAdapter{}, true, false)

	// 1. Plain-word tenant acme/globex on entity/who fields must be refused.
	for _, field := range []string{"tenant", "customer", "org", "company", "workspace", "account", "merchant", "brand", "partner", "slug", "tenantName", "customer_name", "x-tenant-id"} {
		m := newTestMock("m-acme", `{"`+field+`":"acme","region":"eu"}`, t0)
		req := baseGuardReq(eng, ScopeOpenTest, `{"`+field+`":"globex","region":"eu"}`, LearnCandidate{Mock: m})
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyForbiddenField {
			t.Fatalf("field %q: want denied=%s, got allowed=%v reason=%s", field, DenyForbiddenField, dec.Allowed, dec.Reason)
		}
	}

	// 2. Plain-word tenant acme/globex on an innocuous field name coming from Step 1
	// (inbound or earlier answer) must be refused symmetrically on recorded or live value.
	t.Run("step1_symmetric_rec_or_live_refused", func(t *testing.T) {
		m := newTestMock("m-label", `{"label":"acme","status":"ok"}`, t0)
		// recVal came in (Step 1), liveVal did not.
		reqRec := baseGuardReq(eng, ScopeOpenTest, `{"label":"globex","status":"ok"}`, LearnCandidate{Mock: m})
		reqRec.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "acme" }
		dec := EvaluateLearnGuard(reqRec)
		if dec.Allowed || dec.Reason != DenyKnownStep1Origin {
			t.Fatalf("recVal Step 1: want %s, got allowed=%v reason=%s", DenyKnownStep1Origin, dec.Allowed, dec.Reason)
		}
		// liveVal came in (Step 1), recVal did not.
		reqLive := baseGuardReq(eng, ScopeOpenTest, `{"label":"globex","status":"ok"}`, LearnCandidate{Mock: m})
		reqLive.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "globex" }
		dec = EvaluateLearnGuard(reqLive)
		if dec.Allowed || dec.Reason != DenyKnownStep1Origin {
			t.Fatalf("liveVal Step 1: want %s, got allowed=%v reason=%s", DenyKnownStep1Origin, dec.Allowed, dec.Reason)
		}
	})

	// 3. Open test random plain word (region eu -> us) recorded in another test
	// must be learned and per-field stamped.
	t.Run("open_test_random_word_cross_test_learns_and_stamps", func(t *testing.T) {
		m := newTestMock("m-t1", `{"item":"book","region":"eu"}`, t0)
		req := baseGuardReq(eng, ScopeOpenTest, `{"item":"book","region":"us"}`, LearnCandidate{Mock: m})
		// Another test recorded "us", so IsKnownRecordedValue("us") == true; NOT an ID, NOT Step 1, NOT forbidden field.
		req.Origin.IsKnownRecordedValue = func(v string) bool { return v == "us" }
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed || dec.Chosen != m {
			t.Fatalf("want allowed on m-t1, got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}
		if len(dec.SortedPaths) != 1 || dec.SortedPaths[0] != "body.region" {
			t.Fatalf("want [body.region], got %v", dec.SortedPaths)
		}
		cloned := CloneWithLearnedNoise(dec.Chosen, dec.Drift)
		if len(m.Spec.ReqBodyNoise) != 0 || m.Spec.Metadata[AutoLearnedNoiseMetaKey] != "" {
			t.Fatalf("original pooled mock was mutated in place")
		}
		if !HasStampedAutoLearnedNoise(cloned, "body.region") || !HasStampedAutoLearnedNoise(cloned, "region") {
			t.Fatalf("expected stamped body.region on cloned mock, meta=%v rbn=%v", cloned.Spec.Metadata, cloned.Spec.ReqBodyNoise)
		}
		if HasStampedAutoLearnedNoise(cloned, "body.item") {
			t.Fatalf("unstamped sibling body.item must NOT be reported stamped")
		}
	})

	// 4. Pause shifted plain-word tenant:
	// P1 has acme, P2 has globex; live sends globex during P1 -> veto stays ON (no learning),
	// and when OtherPauseMatch is provided (P2's globex recording), returns AnswerWithoutLearning=P2.
	t.Run("pause_shifted_plain_word_answers_without_learning", func(t *testing.T) {
		p1 := newTestMock("p1-acme", `{"label":"acme","status":"ok"}`, t0)
		p2 := newTestMock("p2-globex", `{"label":"globex","status":"ok"}`, t0.Add(time.Minute))
		req := baseGuardReq(eng, ScopePresentPause, `{"label":"globex","status":"ok"}`, LearnCandidate{Mock: p1})
		req.Origin.IsKnownRecordedValue = func(v string) bool { return v == "globex" }
		req.OtherPauseMatch = p2
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyKnownPausePlainWord {
			t.Fatalf("pause shifted plain word must NOT learn; got allowed=%v reason=%s", dec.Allowed, dec.Reason)
		}
		if dec.AnswerWithoutLearning != p2 {
			t.Fatalf("want AnswerWithoutLearning=p2-globex, got %v", dec.AnswerWithoutLearning)
		}

		// Without OtherPauseMatch, still denied (no learning, no cross-tenant serve).
		req.OtherPauseMatch = nil
		dec2 := EvaluateLearnGuard(req)
		if dec2.Allowed || dec2.Reason != DenyKnownPausePlainWord || dec2.AnswerWithoutLearning != nil {
			t.Fatalf("want denied without answer, got %+v", dec2)
		}

		// Brand-new word recorded nowhere in a pause IS learned.
		reqFresh := baseGuardReq(eng, ScopePresentPause, `{"region":"ap","status":"ok"}`, LearnCandidate{Mock: newTestMock("p1-eu", `{"region":"eu","status":"ok"}`, t0)})
		dec3 := EvaluateLearnGuard(reqFresh)
		if !dec3.Allowed {
			t.Fatalf("unrecorded plain word in pause should learn; got reason=%s", dec3.Reason)
		}
	})
}

func TestLearnGuard_MinimalSubsetAndIsolationGuards(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	eng := New(testJSONAdapter{}, true, false)

	// Strict minimal diff-set {body.region} on m2 beats {body.brand, body.region} on m1.
	t.Run("strict_minimal_subset_picks_m2", func(t *testing.T) {
		m1 := newTestMock("m1", `{"brand":"acme","region":"eu","req_id":"req-1"}`, t0)
		m2 := newTestMock("m2", `{"brand":"globex","region":"us","req_id":"req-2"}`, t0.Add(time.Second))
		req := baseGuardReq(eng, ScopeOpenTest, `{"brand":"globex","region":"ap","req_id":"req-99"}`,
			LearnCandidate{Mock: m1},
			LearnCandidate{Mock: m2},
		)
		// Strip already-exempt req_id diff before ranking & persisting.
		req.IsExemptDiff = func(_ *models.Mock, path, _, _ string) bool { return path == "body.req_id" }
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed || dec.Chosen != m2 {
			t.Fatalf("want m2 allowed, got allowed=%v chosen=%v reason=%s", dec.Allowed, dec.Chosen, dec.Reason)
		}
		if len(dec.SortedPaths) != 1 || dec.SortedPaths[0] != "body.region" {
			t.Fatalf("want ONLY [body.region] persisted (req_id stripped), got %v", dec.SortedPaths)
		}
	})

	// Incomparable 1-vs-2 sets ({region} vs {label, status}) must be refused as ambiguous_candidates.
	t.Run("incomparable_1_vs_2_sets_refused", func(t *testing.T) {
		r1 := newTestMock("r1", `{"label":"x","status":"s1","region":"eu"}`, t0)
		r2 := newTestMock("r2", `{"label":"y","status":"s2","region":"ap"}`, t0.Add(time.Second))
		// live differs from r1 in {region} (len 1) and from r2 in {label, status} (len 2, NOT a superset of {region}!).
		req := baseGuardReq(eng, ScopeOpenTest, `{"label":"x","status":"s1","region":"ap"}`,
			LearnCandidate{Mock: r1},
			LearnCandidate{Mock: r2},
		)
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyAmbiguousCandidates {
			t.Fatalf("incomparable 1-vs-2 diff sets must refuse with %s, got allowed=%v reason=%s", DenyAmbiguousCandidates, dec.Allowed, dec.Reason)
		}
	})

	// Tie between 1-diff {label} and 1-diff {region} must be refused as ambiguous_candidates.
	t.Run("diff_set_tie_refused", func(t *testing.T) {
		r1 := newTestMock("r1", `{"label":"acme","region":"eu"}`, t0)
		r2 := newTestMock("r2", `{"label":"globex","region":"ap"}`, t0.Add(time.Second))
		req := baseGuardReq(eng, ScopeOpenTest, `{"label":"globex","region":"eu"}`,
			LearnCandidate{Mock: r1},
			LearnCandidate{Mock: r2},
		)
		dec := EvaluateLearnGuard(req)
		if dec.Allowed || dec.Reason != DenyAmbiguousCandidates {
			t.Fatalf("diff-set tie must refuse with %s, got allowed=%v reason=%s", DenyAmbiguousCandidates, dec.Allowed, dec.Reason)
		}
	})

	// Multi-candidate same diff-set picks first in recorded order.
	t.Run("same_diff_set_picks_recorded_order", func(t *testing.T) {
		r1 := newTestMock("r1", `{"item":"book","region":"eu"}`, t0)
		r2 := newTestMock("r2", `{"item":"book","region":"us"}`, t0.Add(time.Second))
		req := baseGuardReq(eng, ScopeOpenTest, `{"item":"book","region":"ap"}`,
			LearnCandidate{Mock: r1},
			LearnCandidate{Mock: r2},
		)
		dec := EvaluateLearnGuard(req)
		if !dec.Allowed || dec.Chosen != r1 {
			t.Fatalf("want r1 in recorded order, got allowed=%v chosen=%v reason=%s", dec.Allowed, dec.Chosen, dec.Reason)
		}
	})

	// Per-field stamp never leaks onto an unstamped mark on the same mock.
	t.Run("per_field_stamp_isolated_from_unstamped_mark", func(t *testing.T) {
		m := newTestMock("m-legacy", `{"customer":"acme","region":"eu"}`, t0)
		m.Spec.ReqBodyNoise = map[string][]string{"body.customer": {}}
		cloned := CloneWithLearnedNoise(m, map[string][]string{"body.region": {}})
		if !HasStampedAutoLearnedNoise(cloned, "body.region") {
			t.Fatalf("new body.region mark must be stamped")
		}
		if HasStampedAutoLearnedNoise(cloned, "body.customer") {
			t.Fatalf("unstamped body.customer mark must remain unstamped")
		}
	})

	// Brand-new stranger ID cust-24567 -> cust-66666 must be refused via both-sides ID shape + Step-2 veto.
	t.Run("stranger_id_refused", func(t *testing.T) {
		m := newTestMock("m-id", `{"tag":"cust-24567","status":"ok"}`, t0)
		// (a) Fail closed if Step2RefusesIDField is nil.
		reqNil := baseGuardReq(eng, ScopeOpenTest, `{"tag":"cust-66666","status":"ok"}`, LearnCandidate{Mock: m})
		if dec := EvaluateLearnGuard(reqNil); dec.Allowed || dec.Reason != DenyKnownIDOrStep2 {
			t.Fatalf("nil Step2RefusesIDField on ID must fail closed: got %+v", dec)
		}
		// (b) Step2RefusesIDField returns true (repeating customer ID cohort A, A, B -> stranger C).
		reqRefuse := baseGuardReq(eng, ScopeOpenTest, `{"tag":"cust-66666","status":"ok"}`, LearnCandidate{Mock: m})
		reqRefuse.Step2RefusesIDField = func(_ *models.Mock, _, _, _ string) bool { return true }
		if dec := EvaluateLearnGuard(reqRefuse); dec.Allowed || dec.Reason != DenyKnownIDOrStep2 {
			t.Fatalf("Step 2 refused ID must be denied: got %+v", dec)
		}
		// (c) recVal is ID and liveVal is plain word (both-sides check!): still triggers ID gate.
		reqRecID := baseGuardReq(eng, ScopeOpenTest, `{"tag":"plain","status":"ok"}`, LearnCandidate{Mock: m})
		reqRecID.Step2RefusesIDField = func(_ *models.Mock, _, _, _ string) bool { return true }
		if dec := EvaluateLearnGuard(reqRecID); dec.Allowed || dec.Reason != DenyKnownIDOrStep2 {
			t.Fatalf("recVal ID must trigger both-sides ID check: got %+v", dec)
		}
		// (d) Single non-repeating app-minted ID where Step2RefusesIDField == false and not known elsewhere -> allowed.
		reqOK := baseGuardReq(eng, ScopeOpenTest, `{"tag":"run-99999","status":"ok"}`, LearnCandidate{Mock: m})
		reqOK.Step2RefusesIDField = func(_ *models.Mock, _, _, _ string) bool { return false }
		if dec := EvaluateLearnGuard(reqOK); !dec.Allowed {
			t.Fatalf("non-repeating app-minted ID with Step2=false should learn: got %+v", dec)
		}
	})
}

func TestLearnGuard_ScopePrecedenceAndNoticeConcurrency(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	eng := New(testJSONAdapter{}, true, false)

	// ScopeBeforeFirstTest (app start) never learns.
	m := newTestMock("m-start", `{"region":"eu"}`, t0)
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeBeforeFirstTest, `{"region":"us"}`, LearnCandidate{Mock: m})); dec.Allowed || dec.Reason != DenyBeforeFirstTest {
		t.Fatalf("before first test must deny: got %+v", dec)
	}

	// Option off / strict on / LearnEnded / MockReplay deny.
	if dec := EvaluateLearnGuard(baseGuardReq(New(testJSONAdapter{}, false, false), ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m})); dec.Allowed || dec.Reason != DenyOptionOff {
		t.Fatalf("option off must deny: got %+v", dec)
	}
	if dec := EvaluateLearnGuard(baseGuardReq(New(testJSONAdapter{}, true, true), ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m})); dec.Allowed || dec.Reason != DenyOptionOff {
		t.Fatalf("strict mode must deny: got %+v", dec)
	}
	reqEnded := baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m})
	reqEnded.LearnEnded = true
	if dec := EvaluateLearnGuard(reqEnded); dec.Allowed || dec.Reason != DenyLearnEnded {
		t.Fatalf("learn ended must deny: got %+v", dec)
	}

	// Incomplete origin index denies.
	reqInc := baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m})
	reqInc.Origin.IndexIncomplete = true
	if dec := EvaluateLearnGuard(reqInc); dec.Allowed || dec.Reason != DenyOriginIncomplete {
		t.Fatalf("incomplete origin must deny: got %+v", dec)
	}

	// Concurrent sibling present denies.
	reqConc := baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m})
	reqConc.HasConcurrent = true
	if dec := EvaluateLearnGuard(reqConc); dec.Allowed || dec.Reason != DenyConcurrentPresent {
		t.Fatalf("concurrent must deny: got %+v", dec)
	}

	// Exact match OR NewIDOnlyMatch OR already-noisy candidate denies learning.
	mExact := newTestMock("m-exact", `{"region":"us"}`, t0.Add(time.Second))
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m}, LearnCandidate{Mock: mExact})); dec.Allowed || dec.Reason != DenyExactOrNewIDExists {
		t.Fatalf("exact match exists must deny learning: got %+v", dec)
	}
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m}, LearnCandidate{Mock: mExact, NewIDOnlyMatch: true})); dec.Allowed || dec.Reason != DenyExactOrNewIDExists {
		t.Fatalf("new-ID-only match exists must deny learning: got %+v", dec)
	}
	mAlreadyNoisy := newTestMock("m-noisy", `{"region":"eu"}`, t0)
	mAlreadyNoisy.Spec.ReqBodyNoise = map[string][]string{"body.region": {}}
	mOther := newTestMock("m-other", `{"region":"ap"}`, t0.Add(time.Second))
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: mAlreadyNoisy}, LearnCandidate{Mock: mOther})); dec.Allowed || dec.Reason != DenyExactOrNewIDExists {
		t.Fatalf("already-noisy first candidate must stop learning instead of jumping to second candidate: got %+v", dec)
	}

	// Missing leaf value from custom extractor fails closed (unsafe_path_or_value).
	reqMissLeaf := baseGuardReq(eng, ScopeOpenTest, `{"region":"us"}`, LearnCandidate{Mock: m})
	reqMissLeaf.ExtractLeafVals = func(_ []byte, _ []string, _ func(string, string)) bool { return true }
	if dec := EvaluateLearnGuard(reqMissLeaf); dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
		t.Fatalf("missing extracted leaf value must fail closed: got %+v", dec)
	}

	// Array elements under wildcard items[] must ALL be checked (second element Step-1 origin refused).
	mArr := newTestMock("m-arr", `{"items":[{"label":"ok"},{"label":"acme"}]}`, t0)
	reqArr := baseGuardReq(eng, ScopeOpenTest, `{"items":[{"label":"ok"},{"label":"globex"}]}`, LearnCandidate{Mock: mArr})
	reqArr.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "globex" }
	if dec := EvaluateLearnGuard(reqArr); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("second array element Step-1 value must be caught and refused: got %+v", dec)
	}

	// Deterministic precedence: in a pause with OtherPauseMatch set, a Step-1
	// origin hit on another drifting field must hard-refuse (never return AnswerWithoutLearning).
	p1Multi := newTestMock("p1-multi", `{"alpha":"eu","zebra":"acme"}`, t0)
	p2Other := newTestMock("p2-other", `{"alpha":"us","zebra":"globex"}`, t0.Add(time.Minute))
	for i := 0; i < 32; i++ {
		reqDet := baseGuardReq(eng, ScopePresentPause, `{"alpha":"us","zebra":"globex"}`, LearnCandidate{Mock: p1Multi})
		reqDet.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "globex" }
		reqDet.Origin.IsKnownRecordedValue = func(v string) bool { return v == "us" }
		reqDet.OtherPauseMatch = p2Other
		dec := EvaluateLearnGuard(reqDet)
		if dec.Allowed || dec.Reason != DenyKnownStep1Origin || dec.AnswerWithoutLearning != nil {
			t.Fatalf("iter %d: Step-1 veto must always beat AnswerWithoutLearning: got %+v", i, dec)
		}
	}

	// EmitLearnNoticeOnce emits exactly 1 Warn under concurrent calls.
	ResetLearnNoticesForTest()
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			EmitLearnNoticeOnce(logger, 7, models.HTTP, "POST:/orders", "m1", []string{"body.region"})
		}()
	}
	wg.Wait()
	if logs.Len() != 1 {
		t.Fatalf("expected exactly 1 Warn notice across 16 goroutines, got %d", logs.Len())
	}

	// IsWHOField vs IsForbiddenLearnField split: WHO fields (including camelCase,
	// snake_case, hyphenated, alias, and plural/list forms) match both;
	// structural routing fields stay learn-only; short abbreviations match exact segments only.
	for _, who := range []string{
		"body.customer", "body.tenant_id", "body.partner", "header.authorization",
		"body.tenantName", "body.customer_name", "header.x-tenant-id", "body.merchantCode",
		"header.x-tenant-name", "body.cust_name", "body.client_name", "body.subscriber_name",
		"body.billing_customer", "body.cust", "body.customers[]", "body.tenants[]",
		"body.users[]", "body.items[].client_name", "body.companies[]", "body.entities[]",
		"body.ns", "body.sub", "body.uid", "body.sid", "header.sig", "body.pin",
	} {
		if !IsWHOField(who) || !IsForbiddenLearnField(who) {
			t.Fatalf("WHO field %q must match both IsWHOField and IsForbiddenLearnField", who)
		}
	}
	for _, nonWHOCompound := range []string{"body.timestamp_ns", "body.elapsed_ns", "body.sub_region", "body.pin_count", "body.status", "body.items[].label"} {
		if IsWHOField(nonWHOCompound) || IsForbiddenLearnField(nonWHOCompound) {
			t.Fatalf("non-WHO compound field %q must NOT match IsWHOField or IsForbiddenLearnField", nonWHOCompound)
		}
	}
	for _, structural := range []string{"key.seg.1", "url.path.1", "path.1", "body.table"} {
		if IsWHOField(structural) {
			t.Fatalf("structural path %q must NOT match IsWHOField", structural)
		}
		if !IsForbiddenLearnField(structural) {
			t.Fatalf("structural path %q must still match IsForbiddenLearnField", structural)
		}
	}

	// Masked places (keployPIIFields and Mock.Noise) must NEVER be learned into ReqBodyNoise.
	mPII := newTestMock("m-pii", `{"secret_note":"alpha","status":"ok"}`, t0)
	mPII.Spec.Metadata["keployPIIFields"] = "secret_note"
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"secret_note":"beta","status":"ok"}`, LearnCandidate{Mock: mPII})); dec.Allowed {
		t.Fatalf("keployPIIFields masked field must NEVER be learned into ReqBodyNoise: got %+v", dec)
	}
	// When a sibling plain word learns alongside a keployPIIFields masked field,
	// ONLY the unmasked sibling is learned and the masked field stays out of Drift.
	mPIISib := newTestMock("m-pii-sib", `{"secret_note":"alpha","region":"eu"}`, t0)
	mPIISib.Spec.Metadata["keployPIIFields"] = "secret_note"
	decSib := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"secret_note":"beta","region":"us"}`, LearnCandidate{Mock: mPIISib}))
	if !decSib.Allowed || len(decSib.SortedPaths) != 1 || decSib.SortedPaths[0] != "body.region" {
		t.Fatalf("want ONLY [body.region] learned while masked secret_note is excluded, got %+v", decSib)
	}
	// Anchored Mock.Noise sibling stays untouched while unmasked sibling learns.
	mNoiseSib := newTestMock("m-noise-sib", `{"note":"tok-111","region":"eu"}`, t0)
	mNoiseSib.Noise = []string{"^tok-[0-9]+$"}
	decNoiseSib := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"note":"tok-222","region":"us"}`, LearnCandidate{Mock: mNoiseSib}))
	if !decNoiseSib.Allowed || len(decNoiseSib.SortedPaths) != 1 || decNoiseSib.SortedPaths[0] != "body.region" {
		t.Fatalf("want ONLY [body.region] learned while Mock.Noise sibling is excluded, got %+v", decNoiseSib)
	}

	// Mongo OP_MSG leading cmd wrapper (body.cmd.<rest>, body.frames.<N>.cmd.<rest>)
	// is allowed for models.Mongo while leaf body.cmd, nested *.cmd, WHO inside cmd,
	// and non-Mongo body.cmd.<rest> remain blocked.
	for _, allowed := range []string{"body.cmd.filter.region", "body.frames.0.cmd.filter.region", "cmd.filter.region"} {
		if IsForbiddenLearnFieldForKind(models.Mongo, allowed) {
			t.Fatalf("Mongo OP_MSG wrapper path %q must be allowed", allowed)
		}
	}
	for _, blocked := range []string{"body.cmd", "body.frames.0.cmd", "body.cmd.filter.cmd", "body.cmd.filter.customer"} {
		if !IsForbiddenLearnFieldForKind(models.Mongo, blocked) {
			t.Fatalf("Mongo path %q must remain blocked", blocked)
		}
	}
	if !IsForbiddenLearnFieldForKind(models.HTTP, "body.cmd.region") {
		t.Fatalf("non-Mongo body.cmd.region must remain blocked")
	}

	// WHO list elements (customers[], tenants[], users[], items[].client_name) must be refused end-to-end.
	for _, tc := range []struct{ rec, live string }{
		{`{"customers":["acme"],"region":"eu"}`, `{"customers":["globex"],"region":"eu"}`},
		{`{"tenants":["acme"],"region":"eu"}`, `{"tenants":["globex"],"region":"eu"}`},
		{`{"users":["alice"],"region":"eu"}`, `{"users":["bob"],"region":"eu"}`},
		{`{"items":[{"client_name":"acme"}],"region":"eu"}`, `{"items":[{"client_name":"globex"}],"region":"eu"}`},
	} {
		mList := newTestMock("m-who-list", tc.rec, t0)
		if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, tc.live, LearnCandidate{Mock: mList})); dec.Allowed || dec.Reason != DenyForbiddenField {
			t.Fatalf("WHO list %s -> %s must deny with %s: got %+v", tc.rec, tc.live, DenyForbiddenField, dec)
		}
	}

	// Non-last array element drift ([alice,bob] vs [mallory,bob] alongside region
	// drift) must NEVER be masked by equal later element "bob" and must refuse.
	mMultiElem := newTestMock("m-multi-elem", `{"items":[{"customer_id":"alice"},{"customer_id":"bob"}],"region":"eu"}`, t0)
	decMultiElem := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"items":[{"customer_id":"mallory"},{"customer_id":"bob"}],"region":"us"}`, LearnCandidate{Mock: mMultiElem}))
	if decMultiElem.Allowed || decMultiElem.Reason != DenyForbiddenField {
		t.Fatalf("elem-0 customer_id drift alongside equal elem-1 and region drift must refuse with %s: got %+v", DenyForbiddenField, decMultiElem)
	}
	mMultiElemStep1 := newTestMock("m-multi-elem-s1", `{"items":[{"tag":"alpha"},{"tag":"same"}],"region":"eu"}`, t0)
	reqMultiStep1 := baseGuardReq(eng, ScopeOpenTest, `{"items":[{"tag":"beta"},{"tag":"same"}],"region":"us"}`, LearnCandidate{Mock: mMultiElemStep1})
	reqMultiStep1.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "beta" }
	if dec := EvaluateLearnGuard(reqMultiStep1); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("elem-0 Step-1 origin drift alongside equal elem-1 must refuse with %s: got %+v", DenyKnownStep1Origin, dec)
	}

	// Step-1 WasAnsweredBefore vetoes recorded-call answer values.
	mAns := newTestMock("m-ans", `{"label":"eu","status":"ok"}`, t0)
	reqAns := baseGuardReq(eng, ScopeOpenTest, `{"label":"us","status":"ok"}`, LearnCandidate{Mock: mAns})
	reqAns.Origin.WasAnsweredBefore = func(v string, _ time.Time) bool { return v == "eu" }
	if dec := EvaluateLearnGuard(reqAns); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("WasAnsweredBefore must deny with %s: got %+v", DenyKnownStep1Origin, dec)
	}

	// Short (<6B) earlier answer or inbound words ("acme", "CLU") must be
	// refused via IsKnownWordOrPhrase, WasAnsweredWordBefore (present pause
	// without inbound index), and inbound.HasOutsideWordOrPhrase.
	mShortOpen := newTestMock("m-short-open", `{"label":"acme","status":"ok"}`, t0)
	reqShortOpen := baseGuardReq(eng, ScopeOpenTest, `{"label":"glob","status":"ok"}`, LearnCandidate{Mock: mShortOpen})
	reqShortOpen.Origin.IsKnownWordOrPhrase = func(v string) bool { return v == "acme" }
	if dec := EvaluateLearnGuard(reqShortOpen); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("IsKnownWordOrPhrase must deny short answered word with %s: got %+v", DenyKnownStep1Origin, dec)
	}

	mShortPause := newTestMock("m-short-pause", `{"label":"acme","status":"ok"}`, t0)
	reqShortPause := baseGuardReq(eng, ScopePresentPause, `{"label":"glob","status":"ok"}`, LearnCandidate{Mock: mShortPause})
	reqShortPause.Origin.IsKnownWordOrPhrase = nil
	reqShortPause.Origin.WasAnsweredWordBefore = func(v string, _ time.Time) bool { return v == "acme" }
	if dec := EvaluateLearnGuard(reqShortPause); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("WasAnsweredWordBefore must deny short pause answer with %s: got %+v", DenyKnownStep1Origin, dec)
	}

	ksShort := dynamicval.NewKnownSet()
	ksShort.AddInbound(`{"ref":"acme"}`)
	mShortInbound := newTestMock("m-short-inb", `{"label":"acme","status":"ok"}`, t0)
	reqShortInb := baseGuardReq(eng, ScopeOpenTest, `{"label":"glob","status":"ok"}`, LearnCandidate{Mock: mShortInbound})
	reqShortInb.Inbound = ksShort
	if dec := EvaluateLearnGuard(reqShortInb); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("inbound.HasOutsideWordOrPhrase must deny short inbound word with %s: got %+v", DenyKnownStep1Origin, dec)
	}

	// Fail closed with DenyOriginIncomplete when cross-recording hooks are both nil on ID fields and in ScopePresentPause.
	mID := newTestMock("m-id-nil", `{"tag":"run-100","status":"ok"}`, t0)
	reqIDNil := baseGuardReq(eng, ScopeOpenTest, `{"tag":"run-200","status":"ok"}`, LearnCandidate{Mock: mID})
	reqIDNil.Origin.IsKnownRecordedValue = nil
	reqIDNil.KnownInOther = nil
	reqIDNil.Step2RefusesIDField = func(_ *models.Mock, _, _, _ string) bool { return false }
	if dec := EvaluateLearnGuard(reqIDNil); dec.Allowed || dec.Reason != DenyOriginIncomplete {
		t.Fatalf("nil cross-recording hooks on ID field must fail closed with %s: got %+v", DenyOriginIncomplete, dec)
	}

	reqPauseNil := baseGuardReq(eng, ScopePresentPause, `{"region":"ap"}`, LearnCandidate{Mock: m})
	reqPauseNil.Origin.IsKnownRecordedValue = nil
	reqPauseNil.KnownInOther = nil
	if dec := EvaluateLearnGuard(reqPauseNil); dec.Allowed || dec.Reason != DenyOriginIncomplete {
		t.Fatalf("nil cross-recording hooks in ScopePresentPause must fail closed with %s: got %+v", DenyOriginIncomplete, dec)
	}

	// Masked sibling in an array must NOT hide a differing clear sibling element:
	// [masked, "gold"] -> [real, "silver"] alongside region eu -> us must still
	// judge "silver" (here blocked by Step-1 origin) instead of skipping the path.
	mMaskedSib := newTestMock("m-masked-sib", `{"items":[{"v":"keploy_masked_tok"},{"v":"gold"}],"region":"eu"}`, t0)
	mMaskedSib.Noise = []string{"^keploy_masked_tok$"}
	mMaskedSib.Spec.Metadata = map[string]string{
		"keployPIINoise": "1",
	}
	reqMaskedSib := baseGuardReq(eng, ScopeOpenTest, `{"items":[{"v":"real-secret"},{"v":"silver"}],"region":"us"}`, LearnCandidate{Mock: mMaskedSib})
	reqMaskedSib.Origin.IsKnownValueAt = func(v string, _ time.Time) bool { return v == "silver" }
	if dec := EvaluateLearnGuard(reqMaskedSib); dec.Allowed || dec.Reason != DenyKnownStep1Origin {
		t.Fatalf("masked sibling must not hide clear differing sibling; expected %s, got %+v", DenyKnownStep1Origin, dec)
	}

	// Masked sibling with equal clear sibling ([masked, "gold"] -> [real, "gold"])
	// must NOT be learned into ReqBodyNoise when only region changes.
	reqMaskedEqual := baseGuardReq(eng, ScopeOpenTest, `{"items":[{"v":"real-secret"},{"v":"gold"}],"region":"us"}`, LearnCandidate{Mock: mMaskedSib})
	decMaskedEqual := EvaluateLearnGuard(reqMaskedEqual)
	if !decMaskedEqual.Allowed {
		t.Fatalf("expected region to learn cleanly when array differs only on masked element; got %+v", decMaskedEqual)
	}
	if _, leaked := decMaskedEqual.Drift["body.items[].v"]; leaked {
		t.Fatalf("masked array path must not be learned into Drift; got %+v", decMaskedEqual.Drift)
	}

	// Scalar JSON type changes ("5" -> 5 and null -> "") alongside another drift
	// must never be treated as equal and must deny with DenyIdentityOrStructure.
	mTypeNum := newTestMock("m-type-num", `{"code":"5","region":"eu"}`, t0)
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"code":5,"region":"us"}`, LearnCandidate{Mock: mTypeNum})); dec.Allowed || dec.Reason != DenyIdentityOrStructure {
		t.Fatalf("string->number type change must deny with %s; got %+v", DenyIdentityOrStructure, dec)
	}
	mTypeNull := newTestMock("m-type-null", `{"note":null,"region":"eu"}`, t0)
	if dec := EvaluateLearnGuard(baseGuardReq(eng, ScopeOpenTest, `{"note":"","region":"us"}`, LearnCandidate{Mock: mTypeNull})); dec.Allowed || dec.Reason != DenyIdentityOrStructure {
		t.Fatalf("null->empty-string type change must deny with %s; got %+v", DenyIdentityOrStructure, dec)
	}
}

// TestLearnGuard_IndexedVerbContainerAndLiveMultiFixture proves that an indexed
// list container whose name is a verb plural (e.g. HBase Multi canonical path
// "body.actions.1.cells.2.value" or JSON "body.operations[0].region") is NOT
// rejected as a forbidden field when it has a substantive child field, while
// terminal wrappers, 2D-digit tails, invalid brackets, direct verb leaves, and
// WHO/routing containers remain strictly denied at every level.
func TestLearnGuard_IndexedVerbContainerAndLiveMultiFixture(t *testing.T) {
	eng := New(testJSONAdapter{}, true, false)
	t0 := time.Now().Add(-time.Minute)

	// Canonical Multi Put body matching the real HBase Multi cellBlock fixture
	// (actions.1.cells.2.value holds the region cell; cells.1.value is customer).
	recMulti := `{"actions":{"1":{"cells":{"0":{"family":"cf","qualifier":"channel","row":"sms:1","timestamp":9223372036854775807,"type":"PUT","value":"card"},"1":{"family":"cf","qualifier":"customer","row":"sms:1","timestamp":9223372036854775807,"type":"PUT","value":"session::1001"},"2":{"family":"cf","qualifier":"region","row":"sms:1","timestamp":9223372036854775807,"type":"PUT","value":"vufi"}},"durability":"USE_DEFAULT","mutateType":"PUT","row":"sms:1","table":"sms"}},"regionScope":"region=sms,"}`
	liveMultiRegion := `{"actions":{"1":{"cells":{"0":{"family":"cf","qualifier":"channel","row":"sms:1","timestamp":9223372036854775807,"type":"PUT","value":"card"},"1":{"family":"cf","qualifier":"customer","row":"sms:1","timestamp":9223372036854775807,"type":"PUT","value":"session::1001"},"2":{"family":"cf","qualifier":"region","row":"sms:1","timestamp":9223372036854775807,"type":"PUT","value":"dagu"}},"durability":"USE_DEFAULT","mutateType":"PUT","row":"sms:1","table":"sms"}},"regionScope":"region=sms,"}`

	mMulti := newTestMock("m-hbase-multi-1", recMulti, t0)
	mMulti.Kind = models.Kind("HBase")
	req := baseGuardReq(eng, ScopeOpenTest, liveMultiRegion, LearnCandidate{Mock: mMulti})
	req.Kind = models.Kind("HBase")
	dec := EvaluateLearnGuard(req)
	if !dec.Allowed {
		t.Fatalf("expected HBase Multi body.actions.1.cells.2.value (region) to learn; got %+v", dec)
	}
	if _, ok := dec.Drift["body.actions.1.cells.2.value"]; !ok {
		t.Fatalf("expected drift on body.actions.1.cells.2.value; got %+v", dec.Drift)
	}

	// Positive indexed verb containers with substantive child fields.
	allowedPaths := []string{
		"body.actions.1.cells.2.value",
		"body.actions.0.columnValue.cf.0.value",
		"body.actions[0].region",
		"body.actions[].region",
		"body.operations[0].region",
		"body.operations[].payload.region",
		"body.ops.0.region",
		"body.commands[].status_label",
		"body.methods[1].region",
	}
	for _, p := range allowedPaths {
		if IsForbiddenLearnField(p) {
			t.Fatalf("indexed verb container path %q with substantive child must be allowed", p)
		}
	}

	// Negative cases: leaves, terminal bare wrappers, 2D-digit tails, non-digit
	// brackets, nested verb fields, and WHO/routing names at ANY level must stay
	// strictly forbidden.
	deniedPaths := []string{
		"body.action",
		"body.actions",
		"body.actions.1",
		"body.actions[0]",
		"body.actions.0.value",
		"body.actions[0].data",
		"body.actions[0].payload",
		"body.ops[0].value",
		"body.actions.0.1",
		"body.actions[x].region",
		"body.actions.1.action",
		"body.ops.0.op",
		"body.commands.0.command",
		"body.customer_actions.0.note",
		"body.user_actions.0.region",
		"body.table_actions.0.note",
		"body.key_ops.0.region",
		"body.customers.0.region",
		"body.tables[0].region",
		"body.keys.0.val",
		"body.queues[].msg",
		"body.topics.0.region",
		"body.Action",
	}
	for _, p := range deniedPaths {
		if !IsForbiddenLearnField(p) {
			t.Fatalf("forbidden path %q must stay denied", p)
		}
	}
}

func TestLearnGuard_R4Followups_WrapperAndCommaStamp(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	for _, p := range []string{"body.actions.0.request", "body.actions.0.req"} {
		if !IsForbiddenLearnField(p) {
			t.Fatalf("bare wrapper %q under indexed verb container must be forbidden", p)
		}
	}

	mComma := newTestMock("comma-key", `{"customer,note":"a","customer":"alice"}`, ts)
	mComma.Spec.ReqBodyNoise = map[string][]string{"body.customer": {}}
	cloned := CloneWithLearnedNoise(mComma, map[string][]string{"body.customer,note": {}})
	if HasStampedAutoLearnedNoise(cloned, "body.customer") {
		t.Fatalf("comma in learned key body.customer,note must NOT stamp legacy body.customer")
	}
	if !HasStampedAutoLearnedNoise(cloned, "body.customer,note") {
		t.Fatalf("comma in learned key body.customer,note must still match itself")
	}
	// Percent-and-comma roundtrip must be bijective.
	rt := models.SplitAutoLearnedNoiseStamp(models.EncodeAutoLearnedNoiseStamp([]string{"body.a%25,b", "body.c,d"}))
	if len(rt) != 2 || rt[0] != "body.a%25,b" || rt[1] != "body.c,d" {
		t.Fatalf("stamp encode/split roundtrip mismatch: %v", rt)
	}
}
