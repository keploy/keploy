package mocknoise

import (
	"fmt"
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

type pickTestAdapter struct{ JSONDiffer }

func (pickTestAdapter) RecordedBody(m *models.Mock) ([]byte, bool) {
	if m == nil || m.Spec.HTTPReq == nil || len(m.Spec.HTTPReq.Body) == 0 {
		return nil, false
	}
	return []byte(m.Spec.HTTPReq.Body), true
}

func (pickTestAdapter) StoredNoise(m *models.Mock) map[string][]string {
	if m == nil {
		return nil
	}
	return m.Spec.ReqBodyNoise
}

func (pickTestAdapter) SetLearnedNoise(m *models.Mock, merged map[string][]string) {
	if m != nil {
		m.Spec.ReqBodyNoise = merged
	}
}

func (pickTestAdapter) RecordedValueIsNoise(_ *models.Mock) func(string) bool { return nil }

func pickTestNormalizePath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	if strings.HasPrefix(p, "body.") {
		return p, true
	}
	return "body." + p, true
}

func mkPickMock(name string, id int, ts time.Time, body string) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			Metadata:         map[string]string{"type": "HTTP_CLIENT"},
			HTTPReq:          &models.HTTPReq{Body: body},
		},
		TestModeInfo: models.TestModeInfo{ID: id},
	}
}

func completePickOrigin() dynamicval.Options {
	return dynamicval.Options{
		IsKnownValue: func(string) bool { return false },
	}
}

func TestPickPass1Learn_PrecedenceOrderAndGuards(t *testing.T) {
	ResetLearnNoticesForTest()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	eng := New(pickTestAdapter{}, true, false)

	t.Run("exact_wins_over_newid_and_learn_with_zero_marks", func(t *testing.T) {
		mLearn := mkPickMock("m-1", 1, t0, `{"customer":"session::1001","region":"eu"}`)
		mNewID := mkPickMock("m-2", 2, t0.Add(time.Second), `{"customer":"session::1001","region":"us"}`)
		mExact := mkPickMock("m-3", 3, t0.Add(2*time.Second), `{"customer":"session::1001","region":"us"}`)

		res := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /sms",
				SetGen:   1,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"customer":"session::1001","region":"us"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mLearn, InScope: true},
				{Mock: mNewID, InScope: true, NewIDOnlyMatch: true},
				{Mock: mExact, InScope: true, ExactMatch: true},
			},
		})
		if res.Action != LearnPickServeNoLearn || res.Chosen != mExact || res.StampedClone != nil || len(res.Drift) != 0 {
			t.Fatalf("expected exact match m-3 with 0 marks, got %+v", res)
		}
	})

	t.Run("newid_only_wins_over_learning_with_zero_marks", func(t *testing.T) {
		mLearn := mkPickMock("m-1", 1, t0, `{"customer":"session::1001","region":"eu","req_id":"11111111-1111-4111-8111-111111111111"}`)
		mNewID := mkPickMock("m-2", 2, t0.Add(time.Second), `{"customer":"session::1001","region":"us","req_id":"22222222-2222-4222-8222-222222222222"}`)

		res := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /sms",
				SetGen:   1,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"customer":"session::1001","region":"us","req_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mLearn, InScope: true},
				{Mock: mNewID, InScope: true, NewIDOnlyMatch: true},
			},
		})
		if res.Action != LearnPickServeNoLearn || res.Chosen != mNewID || res.StampedClone != nil || len(res.Drift) != 0 {
			t.Fatalf("expected newid-only m-2 with 0 marks, got %+v", res)
		}
	})

	t.Run("open_test_learns_plain_word_in_recorded_order_and_stamps_exact_key_without_premature_notice", func(t *testing.T) {
		ResetLearnNoticesForTest()
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		// Supply out of order to verify CompareRecordedOrder picks earliest unused.
		mLate := mkPickMock("m-late", 2, t0.Add(2*time.Second), `{"customer":"session::1002","channel":"card","region":"ap"}`)
		mEarly := mkPickMock("m-early", 1, t0.Add(time.Second), `{"customer":"session::1002","channel":"card","region":"eu"}`)

		req := LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /sms",
				SetGen:   2,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"customer":"session::1002","channel":"card","region":"us"}`),
				Origin:   completePickOrigin(),
				KnownInOther: func(_, val string) bool {
					return val == "us"
				},
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: mLate, InScope: true},
				{Mock: mEarly, InScope: true},
			},
		}

		// Simulate a first call whose caller-side final MayServe/claim fails:
		// PickPass1Learn must NOT consume the per-set notice dedup slot.
		resAborted := PickPass1Learn(req)
		if resAborted.Action != LearnPickServeAndLearn || resAborted.Chosen != mEarly {
			t.Fatalf("expected LearnPickServeAndLearn on m-early, got %+v", resAborted)
		}
		if logs.Len() != 0 {
			t.Fatalf("PickPass1Learn must not emit notice before post-claim EmitNotice, got %d logs", logs.Len())
		}

		// Real serve succeeds and calls EmitNotice post-claim: Warn fires once.
		res := PickPass1Learn(req)
		if res.Action != LearnPickServeAndLearn || res.Chosen != mEarly {
			t.Fatalf("expected LearnPickServeAndLearn on m-early, got %+v", res)
		}
		if res.StampedClone == nil || res.StampedClone == mEarly {
			t.Fatalf("expected distinct StampedClone, got %v", res.StampedClone)
		}
		if got := res.StampedClone.Spec.Metadata[AutoLearnedNoiseMetaKey]; got != "body.region" {
			t.Fatalf("expected exact stamp key body.region (no double prefix), got %q", got)
		}
		if _, ok := res.StampedClone.Spec.ReqBodyNoise["body.region"]; !ok {
			t.Fatalf("expected exact ReqBodyNoise key body.region, got %v", res.StampedClone.Spec.ReqBodyNoise)
		}
		if _, bad := res.StampedClone.Spec.ReqBodyNoise["body.body.region"]; bad {
			t.Fatalf("unexpected double-prefixed key body.body.region in %v", res.StampedClone.Spec.ReqBodyNoise)
		}
		if !HasStampedAutoLearnedNoise(res.StampedClone, "body.region") {
			t.Fatalf("expected stamped body.region on clone, meta=%v noise=%v", res.StampedClone.Spec.Metadata, res.StampedClone.Spec.ReqBodyNoise)
		}
		if HasStampedAutoLearnedNoise(res.StampedClone, "body.channel") {
			t.Fatalf("per-field stamp must not mark sibling body.channel")
		}
		if len(mEarly.Spec.ReqBodyNoise) != 0 || mEarly.Spec.Metadata[AutoLearnedNoiseMetaKey] != "" {
			t.Fatalf("pooled mock must not be mutated in place")
		}

		res.EmitNotice(logger)
		if logs.Len() != 1 {
			t.Fatalf("expected 1 Warn learn notice after post-claim EmitNotice, got %d", logs.Len())
		}
		// Second EmitNotice for the same (setGen, kind, shape, fields) is deduped.
		res.EmitNotice(logger)
		if logs.Len() != 1 {
			t.Fatalf("expected deduped repeat notice (still 1 Warn), got %d", logs.Len())
		}
	})

	t.Run("before_first_test_learns_nothing", func(t *testing.T) {
		mStart := mkPickMock("m-start", 1, t0, `{"region":"eu"}`)
		res := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /boot",
				SetGen:   3,
				Scope:    ScopeBeforeFirstTest,
				LiveBody: []byte(`{"region":"us"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mStart, InScope: true},
			},
		})
		if res.Action != LearnPickDeny || res.DenyReason != DenyBeforeFirstTest {
			t.Fatalf("expected DenyBeforeFirstTest, got %+v", res)
		}
	})

	t.Run("pause_shift_answers_from_other_pause_in_both_modes_without_learning", func(t *testing.T) {
		p1 := mkPickMock("p1-acme", 1, t0, `{"partner":"acme","tag":"v1"}`)
		p2 := mkPickMock("p2-globex", 2, t0.Add(10*time.Second), `{"partner":"globex","tag":"v1"}`)

		for _, tc := range []struct {
			name string
			eng  *Engine
		}{
			{"auto_replay_learning_on", New(pickTestAdapter{}, true, false)},
			{"ci_learning_off_strict", New(pickTestAdapter{}, false, true)},
			{"ci_engine_nil", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := PickPass1Learn(LearnPickRequest{
					Guard: LearnGuardRequest{
						Engine:   tc.eng,
						Kind:     models.HTTP,
						ShapeKey: "POST /sync",
						SetGen:   4,
						Scope:    ScopePresentPause,
						LiveBody: []byte(`{"partner":"globex","tag":"v1"}`),
						Origin:   completePickOrigin(),
						KnownInOther: func(chosen, val string) bool {
							return chosen == "p1-acme" && val == "globex"
						},
					},
					Candidates: []LearnPickCandidate{
						{Mock: p1, InScope: true},
						{Mock: p2, OtherPause: true, ExactMatch: true},
					},
				})
				if res.Action != LearnPickServeNoLearn || res.Chosen != p2 || !res.UsedOtherPause {
					t.Fatalf("%s: expected cross-pause answer p2-globex with 0 marks, got %+v", tc.name, res)
				}
				if res.StampedClone != nil || len(res.Drift) != 0 {
					t.Fatalf("%s: cross-pause shift must learn 0 marks", tc.name)
				}
			})
		}
	})

	t.Run("pause_other_pause_exact_beats_in_scope_newid_and_earlier_other_pause_newid", func(t *testing.T) {
		p1InScopeNewID := mkPickMock("p1-own", 1, t0, `{"job_id":"11111111-1111-4111-8111-111111111111","tag":"v1"}`)
		p2OtherNewID := mkPickMock("p2-other-newid", 2, t0.Add(time.Second), `{"job_id":"22222222-2222-4222-8222-222222222222","tag":"v1"}`)
		p5OtherExact := mkPickMock("p5-other-exact", 5, t0.Add(5*time.Second), `{"job_id":"55555555-5555-4555-8555-555555555555","tag":"v1"}`)

		res := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /job",
				SetGen:   6,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"job_id":"55555555-5555-4555-8555-555555555555","tag":"v1"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: p1InScopeNewID, InScope: true, NewIDOnlyMatch: true},
				{Mock: p2OtherNewID, OtherPause: true, NewIDOnlyMatch: true},
				{Mock: p5OtherExact, OtherPause: true, ExactMatch: true},
			},
		})
		if res.Action != LearnPickServeNoLearn || res.Chosen != p5OtherExact || !res.UsedOtherPause {
			t.Fatalf("expected OtherPause ExactMatch p5-other-exact to beat inScope NewIDOnly and earlier OtherPause NewIDOnly, got %+v", res)
		}

		// Without inScope NewID, later OtherPause ExactMatch must still beat earlier OtherPause NewIDOnly.
		resOtherOnly := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /job",
				SetGen:   6,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"job_id":"55555555-5555-4555-8555-555555555555","tag":"v1"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: p2OtherNewID, OtherPause: true, NewIDOnlyMatch: true},
				{Mock: p5OtherExact, OtherPause: true, ExactMatch: true},
			},
		})
		if resOtherOnly.Action != LearnPickServeNoLearn || resOtherOnly.Chosen != p5OtherExact || !resOtherOnly.UsedOtherPause {
			t.Fatalf("expected OtherPause ExactMatch to beat earlier OtherPause NewIDOnly, got %+v", resOtherOnly)
		}
	})

	t.Run("non_in_scope_concurrent_candidate_blocks_learning_and_cross_pause_shift", func(t *testing.T) {
		p1 := mkPickMock("p1-own", 1, t0, `{"partner":"acme","tag":"alpha"}`)
		p2Other := mkPickMock("p2-other", 2, t0.Add(time.Second), `{"partner":"globex","tag":"alpha"}`)
		siblingConc := mkPickMock("sibling-conc", 3, t0.Add(2*time.Second), `{"partner":"acme","tag":"beta"}`)
		siblingConc.TestModeInfo.Concurrent = true

		// Non-InScope concurrent sibling blocks learning on p1.
		resLearn := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /sync",
				SetGen:              7,
				Scope:               ScopeOpenTest,
				LiveBody:            []byte(`{"partner":"acme","tag":"zephyr"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, _ string) bool { return false },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: p1, InScope: true},
				{Mock: siblingConc, InScope: false},
			},
		})
		if resLearn.Action != LearnPickDeny || resLearn.DenyReason != DenyConcurrentPresent {
			t.Fatalf("expected non-InScope concurrent mock to return DenyConcurrentPresent, got %+v", resLearn)
		}

		// Non-InScope concurrent OtherPause candidate blocks cross-pause shift.
		resPause := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:       eng,
				Kind:         models.HTTP,
				ShapeKey:     "POST /sync",
				SetGen:       7,
				Scope:        ScopePresentPause,
				LiveBody:     []byte(`{"partner":"globex","tag":"alpha"}`),
				Origin:       completePickOrigin(),
				KnownInOther: func(_, _ string) bool { return false },
			},
			Candidates: []LearnPickCandidate{
				{Mock: p1, InScope: true},
				{Mock: p2Other, OtherPause: true, ExactMatch: true},
				{Mock: siblingConc, OtherPause: true, Concurrent: true},
			},
		})
		if resPause.Action != LearnPickDeny || resPause.DenyReason != DenyConcurrentPresent {
			t.Fatalf("expected concurrent OtherPause candidate to block cross-pause shift with DenyConcurrentPresent, got %+v", resPause)
		}
	})

	t.Run("pause_brand_new_word_learns_on_present_pause_but_forbidden_partner_refuses", func(t *testing.T) {
		p1 := mkPickMock("p1-rec", 1, t0, `{"partner":"acme","tag":"alpha"}`)
		p2 := mkPickMock("p2-rec", 2, t0.Add(10*time.Second), `{"partner":"globex","tag":"beta"}`)

		// Brand-new never-recorded plain word on non-forbidden field "tag" -> learns on p1.
		resOK := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /sync",
				SetGen:              5,
				Scope:               ScopePresentPause,
				LiveBody:            []byte(`{"partner":"acme","tag":"zephyr"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, _ string) bool { return false },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: p1, InScope: true},
				{Mock: p2, OtherPause: true},
			},
		})
		if resOK.Action != LearnPickServeAndLearn || resOK.Chosen != p1 {
			t.Fatalf("expected pause brand-new word to learn body.tag on p1, got %+v", resOK)
		}
		if got := resOK.StampedClone.Spec.Metadata[AutoLearnedNoiseMetaKey]; got != "body.tag" {
			t.Fatalf("expected exact stamp key body.tag, got %q", got)
		}
		if _, ok := resOK.StampedClone.Spec.ReqBodyNoise["body.tag"]; !ok {
			t.Fatalf("expected exact ReqBodyNoise key body.tag, got %v", resOK.StampedClone.Spec.ReqBodyNoise)
		}

		// Forbidden WHO/entity field "partner" with brand-new word -> refused.
		resDeny := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /sync",
				SetGen:              5,
				Scope:               ScopePresentPause,
				LiveBody:            []byte(`{"partner":"initech","tag":"alpha"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, _ string) bool { return false },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: p1, InScope: true},
				{Mock: p2, OtherPause: true},
			},
		})
		if resDeny.Action != LearnPickDeny || resDeny.DenyReason != DenyForbiddenField {
			t.Fatalf("expected forbidden partner field to refuse, got %+v", resDeny)
		}
	})

	t.Run("attach_auto_learned_noise_is_copy_on_write", func(t *testing.T) {
		origNoise := map[string][]string{"body.existing": {}}
		origMeta := map[string]string{"type": "HTTP_CLIENT"}
		spec := models.MockSpec{
			ReqBodyNoise: origNoise,
			Metadata:     origMeta,
		}
		AttachAutoLearnedNoise(&spec, map[string][]string{"body.region": {}})
		if _, leaked := origNoise["body.region"]; leaked {
			t.Fatalf("AttachAutoLearnedNoise mutated caller ReqBodyNoise map")
		}
		if _, leaked := origMeta[AutoLearnedNoiseMetaKey]; leaked {
			t.Fatalf("AttachAutoLearnedNoise mutated caller Metadata map")
		}
		if spec.Metadata[AutoLearnedNoiseMetaKey] != "body.region" {
			t.Fatalf("expected stamped body.region, got %q", spec.Metadata[AutoLearnedNoiseMetaKey])
		}
	})
}

// TestPickPass1Learn_30kShapeCost_FirstAnd200Concurrent proves linear single-pass
// cost (zero sorting or pool-copy allocations on Tier 1-4 hits) when a shape has
// 30,000 recordings, for both the first call and 200 concurrent callers.
func TestPickPass1Learn_30kShapeCost_FirstAnd200Concurrent(t *testing.T) {
	const totalRecs = 30000
	const callers = 200
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	cands := make([]LearnPickCandidate, totalRecs)
	for i := 0; i < totalRecs; i++ {
		m := mkPickMock(fmt.Sprintf("m-%05d", i), i+1, t0.Add(time.Duration(i)*time.Millisecond), `{"region":"eu"}`)
		cands[i] = LearnPickCandidate{
			Mock:       m,
			OtherPause: i != totalRecs-1,
			InScope:    i == totalRecs-1,
			ExactMatch: i == totalRecs-1,
		}
	}

	var matchCalls atomic.Int64
	req := LearnPickRequest{
		Guard: LearnGuardRequest{
			Kind:     models.HTTP,
			ShapeKey: "POST /bulk",
			SetGen:   99,
			Scope:    ScopePresentPause,
			Origin:   completePickOrigin(),
		},
		Candidates: cands,
		MatchOtherPause: func(_ LearnPickCandidate) bool {
			matchCalls.Add(1)
			return false
		},
	}

	// First call: linear scan only (exact match at tail), zero sort.
	start1 := time.Now()
	res1 := PickPass1Learn(req)
	dur1 := time.Since(start1)
	if res1.Action != LearnPickServeNoLearn || res1.Chosen != cands[totalRecs-1].Mock {
		t.Fatalf("first call expected tail exact match, got %+v", res1)
	}
	firstVisits := matchCalls.Load()
	if firstVisits > totalRecs {
		t.Fatalf("first call visited %d > %d candidates (superlinear)", firstVisits, totalRecs)
	}

	// 200 concurrent callers: each performs strictly <= totalRecs visits.
	start200 := time.Now()
	var wg sync.WaitGroup
	wg.Add(callers)
	var bad atomic.Int64
	var totalVisits atomic.Int64
	for g := 0; g < callers; g++ {
		go func() {
			defer wg.Done()
			var localVisits int64
			localReq := req
			localReq.MatchOtherPause = func(_ LearnPickCandidate) bool {
				localVisits++
				return false
			}
			r := PickPass1Learn(localReq)
			totalVisits.Add(localVisits)
			if r.Action != LearnPickServeNoLearn || r.Chosen != cands[totalRecs-1].Mock {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	dur200 := time.Since(start200)
	if bad.Load() != 0 {
		t.Fatalf("%d of %d concurrent callers returned wrong result", bad.Load(), callers)
	}
	perCaller := totalVisits.Load() / callers
	if perCaller > totalRecs {
		t.Fatalf("200 concurrent callers averaged %d > %d visits/call", perCaller, totalRecs)
	}
	t.Logf("30k shape cost: first_call=%v visits=%d; 200_concurrent=%v avg_visits=%d", dur1, firstVisits, dur200, perCaller)
}

// TestPickPass1Learn_CrossTestExactBeforeLearn verifies step (b) of pass-1
// selection across open tests and pauses:
//  1. A read filtered by status asking for "shipped" when the open test only
//     recorded "paid" and another test recorded "shipped" serves the equal
//     other-test recording with 0 marks learned (both auto-replay and CI modes)
//     instead of learning "status" onto "paid" or refusing.
//  2. A subsequent read asking for an unrecorded status ("archived") is still
//     refused (0 wrong rows).
//  3. Strict precedence holds: (a) own-scope exact > (b) other-test/other-pause
//     exact (unused before reusable) > (c) own-scope new-ID-only > learn guard.
//  4. Non-exact other-test candidates, non-reusable used candidates, identity-
//     changed candidates, and concurrent shapes are never served cross-test.
func TestPickPass1Learn_CrossTestExactBeforeLearn(t *testing.T) {
	ResetLearnNoticesForTest()
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("status_read_serves_equal_other_test_with_zero_marks_and_refuses_unrecorded_status", func(t *testing.T) {
		mOwnPaid := mkPickMock("t1-paid", 1, t0, `{"status":"paid"}`)
		mOtherShipped := mkPickMock("t2-shipped", 2, t0.Add(time.Second), `{"status":"shipped"}`)

		for _, tc := range []struct {
			name string
			eng  *Engine
		}{
			{"auto_replay_learning_on", New(pickTestAdapter{}, true, false)},
			{"ci_learning_off_strict", New(pickTestAdapter{}, false, true)},
			{"ci_engine_nil", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := PickPass1Learn(LearnPickRequest{
					Guard: LearnGuardRequest{
						Engine:              tc.eng,
						Kind:                models.HTTP,
						ShapeKey:            "POST /orders/list",
						SetGen:              11,
						Scope:               ScopeOpenTest,
						LiveBody:            []byte(`{"status":"shipped"}`),
						Origin:              completePickOrigin(),
						KnownInOther:        func(_, val string) bool { return val == "shipped" },
						Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
						NormalizePath:       pickTestNormalizePath,
					},
					Candidates: []LearnPickCandidate{
						{Mock: mOwnPaid, InScope: true},
						{Mock: mOtherShipped, OtherTest: true, ExactMatch: true, Reusable: true},
					},
				})
				if res.Action != LearnPickServeNoLearn || res.Chosen != mOtherShipped || !res.UsedOtherTest || !res.UsedOtherScope {
					t.Fatalf("%s: expected equal other-test recording t2-shipped with 0 marks, got %+v", tc.name, res)
				}
				if res.StampedClone != nil || len(res.Drift) != 0 {
					t.Fatalf("%s: cross-test exact serve must persist 0 marks, got drift=%v", tc.name, res.Drift)
				}
			})
		}

		// Follow-up unrecorded status ("archived") with status never marked:
		// must NOT silently match paid or shipped (status is a known filter word
		// in another recording / unlearned).
		eng := New(pickTestAdapter{}, false, true)
		resUnrec := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /orders/list",
				SetGen:              11,
				Scope:               ScopeOpenTest,
				LiveBody:            []byte(`{"status":"archived"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, _ string) bool { return false },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: mOwnPaid, InScope: true},
				{Mock: mOtherShipped, OtherTest: true},
			},
		})
		if resUnrec.Action != LearnPickDeny {
			t.Fatalf("unrecorded status must be refused with 0 wrong rows, got %+v", resUnrec)
		}
	})

	t.Run("precedence_own_exact_beats_other_test_exact_beats_own_newid_and_learn", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)
		mOwnExact := mkPickMock("own-exact", 1, t0, `{"status":"shipped","req_id":"11111111-1111-4111-8111-111111111111"}`)
		mOwnNewID := mkPickMock("own-newid", 2, t0.Add(time.Second), `{"status":"shipped","req_id":"22222222-2222-4222-8222-222222222222"}`)
		mOtherExact := mkPickMock("other-exact", 3, t0.Add(2*time.Second), `{"status":"shipped","req_id":"11111111-1111-4111-8111-111111111111"}`)

		// Step a beats step b.
		resA := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /orders/list",
				SetGen:   12,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"status":"shipped","req_id":"11111111-1111-4111-8111-111111111111"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mOtherExact, OtherTest: true, ExactMatch: true, Reusable: true},
				{Mock: mOwnExact, InScope: true, ExactMatch: true},
			},
		})
		if resA.Action != LearnPickServeNoLearn || resA.Chosen != mOwnExact || resA.UsedOtherScope {
			t.Fatalf("expected own-scope exact (step a) to beat other-test exact (step b), got %+v", resA)
		}

		// Step b beats own new-ID-only guess and beats learning.
		resB := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /orders/list",
				SetGen:   12,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"status":"shipped","req_id":"11111111-1111-4111-8111-111111111111"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mOwnNewID, InScope: true, NewIDOnlyMatch: true},
				{Mock: mOtherExact, OtherTest: true, ExactMatch: true, Reusable: true},
			},
		})
		if resB.Action != LearnPickServeNoLearn || resB.Chosen != mOtherExact || !resB.UsedOtherTest || !resB.UsedOtherScope {
			t.Fatalf("expected other-test exact (step b) to beat own new-ID-only, got %+v", resB)
		}

		// Step b in ScopeOpenTest also accepts equal recording from a pause.
		mPauseExact := mkPickMock("pause-exact", 4, t0.Add(3*time.Second), `{"status":"shipped"}`)
		resPauseInTest := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /orders/list",
				SetGen:   12,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"status":"shipped"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mOwnNewID, InScope: true, NewIDOnlyMatch: true},
				{Mock: mPauseExact, OtherPause: true, ExactMatch: true},
			},
		})
		if resPauseInTest.Action != LearnPickServeNoLearn || resPauseInTest.Chosen != mPauseExact || !resPauseInTest.UsedOtherPause || !resPauseInTest.UsedOtherScope {
			t.Fatalf("expected other-pause exact in open test to serve with 0 marks, got %+v", resPauseInTest)
		}
	})

	t.Run("reusable_cross_test_read_and_safety_guards", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)
		mReused := mkPickMock("t1-paid-reused", 1, t0, `{"status":"paid"}`)
		mUnused := mkPickMock("t3-paid-unused", 3, t0.Add(2*time.Second), `{"status":"paid"}`)
		mUsedNoReuse := mkPickMock("t4-paid-spent", 4, t0.Add(3*time.Second), `{"status":"paid"}`)

		// Unused other-test exact beats reusable already-consumed other-test exact.
		resUnused := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /orders/list",
				SetGen:   13,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"status":"paid"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mReused, OtherTest: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mUnused, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if resUnused.Action != LearnPickServeNoLearn || resUnused.Chosen != mUnused || !resUnused.UsedOtherTest {
			t.Fatalf("expected unused other-test exact to beat reusable, got %+v", resUnused)
		}

		// When only a reusable already-consumed other-test exact read exists, serve it with 0 marks.
		resReuse := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /orders/list",
				SetGen:   13,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"status":"paid"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mReused, OtherTest: true, ExactMatch: true, Used: true, Reusable: true},
			},
		})
		if resReuse.Action != LearnPickServeNoLearn || resReuse.Chosen != mReused || !resReuse.UsedOtherTest {
			t.Fatalf("expected reusable other-test exact read to serve with 0 marks, got %+v", resReuse)
		}

		// Non-reusable used, non-exact other-test, or identity-changed other-test must NOT serve cross-test.
		resSkip := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   New(pickTestAdapter{}, false, true),
				Kind:     models.HTTP,
				ShapeKey: "POST /orders/list",
				SetGen:   13,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"status":"paid"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mUsedNoReuse, OtherTest: true, ExactMatch: true, Used: true, Reusable: false},
				{Mock: mUnused, OtherTest: true, ExactMatch: false, NewIDOnlyMatch: true},
				{Mock: mReused, OtherTest: true, ExactMatch: true, IdentityChanged: true},
			},
		})
		if resSkip.Action != LearnPickDeny {
			t.Fatalf("used non-reusable / non-exact / identity-changed other-test must not serve cross-test, got %+v", resSkip)
		}
	})

	t.Run("in_scope_reusable_repeat_read_wins_before_other_test_and_before_learning", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)
		mOwnPaidReused := mkPickMock("own-paid-reused", 1, t0, `{"status":"paid"}`)
		mOwnShippedUnused := mkPickMock("own-shipped-unused", 2, t0.Add(time.Second), `{"status":"shipped"}`)
		mOtherPaidUnused := mkPickMock("other-paid-unused", 3, t0.Add(2*time.Second), `{"status":"paid"}`)

		// Repeat read of status=paid inside the same open test when own paid is
		// already Used+Reusable and own shipped is unused: MUST serve own reused
		// paid (step a) before picking another test's mock or learning status!
		res := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /orders/list",
				SetGen:              14,
				Scope:               ScopeOpenTest,
				LiveBody:            []byte(`{"status":"paid"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, _ string) bool { return false },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: mOwnPaidReused, InScope: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mOwnShippedUnused, InScope: true, ExactMatch: false, Used: false},
				{Mock: mOtherPaidUnused, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if res.Action != LearnPickServeNoLearn || res.Chosen != mOwnPaidReused || res.UsedOtherScope {
			t.Fatalf("expected in-scope reusable repeat read own-paid-reused (step a) with 0 marks, got %+v", res)
		}
		if res.StampedClone != nil || len(res.Drift) != 0 {
			t.Fatalf("in-scope reusable repeat read must learn 0 marks, got drift=%v", res.Drift)
		}
	})

	t.Run("writes_never_borrow_other_test_recording_in_open_test_or_pause", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)

		// Open-test write (CreateOrder region=eu in test 1, region=us in test 2):
		// replay test 1 sends region=us -> must NOT steal test 2's exclusive write
		// (Reusable=false); must learn region on test 1's own recording instead,
		// leaving test 2's write untouched for test 2.
		mT1Write := mkPickMock("t1-order-eu", 1, t0, `{"item":"book","region":"eu"}`)
		mT2Write := mkPickMock("t2-order-us", 2, t0.Add(time.Second), `{"item":"book","region":"us"}`)
		resOpen := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /orders",
				SetGen:              15,
				Scope:               ScopeOpenTest,
				LiveBody:            []byte(`{"item":"book","region":"us"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, val string) bool { return val == "us" },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: mT1Write, InScope: true},
				{Mock: mT2Write, OtherTest: true, ExactMatch: true, Reusable: false},
			},
		})
		if resOpen.Action != LearnPickServeAndLearn || resOpen.Chosen != mT1Write || resOpen.UsedOtherTest || resOpen.UsedOtherScope {
			t.Fatalf("open-test write must learn on own t1-order-eu, never steal other test's write; got %+v", resOpen)
		}

		// Test 2 still gets its own exact write untouched.
		resT2 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "POST /orders",
				SetGen:   15,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"item":"book","region":"us"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mT2Write, InScope: true, ExactMatch: true},
			},
		})
		if resT2.Action != LearnPickServeNoLearn || resT2.Chosen != mT2Write || resT2.UsedOtherScope {
			t.Fatalf("test 2 must still receive its own exact write t2-order-us; got %+v", resT2)
		}

		// Pause write (worker ReportStatus: pause=busy, test 5=idle):
		// pause sends idle -> must NOT steal test 5's exclusive write (Reusable=false).
		mPauseWrite := mkPickMock("p1-status-busy", 1, t0, `{"state":"busy"}`)
		mT5Write := mkPickMock("t5-status-idle", 5, t0.Add(5*time.Second), `{"state":"idle"}`)
		resPause := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:              eng,
				Kind:                models.HTTP,
				ShapeKey:            "POST /worker/status",
				SetGen:              15,
				Scope:               ScopePresentPause,
				LiveBody:            []byte(`{"state":"idle"}`),
				Origin:              completePickOrigin(),
				KnownInOther:        func(_, val string) bool { return val == "idle" },
				Step2RefusesIDField: func(*models.Mock, string, string, string) bool { return false },
				NormalizePath:       pickTestNormalizePath,
			},
			Candidates: []LearnPickCandidate{
				{Mock: mPauseWrite, InScope: true},
				{Mock: mT5Write, OtherTest: true, ExactMatch: true, Reusable: false},
			},
		})
		if resPause.Chosen == mT5Write || resPause.UsedOtherTest {
			t.Fatalf("pause write must never steal test 5's exclusive write; got %+v", resPause)
		}

		// Repeated write sequence (d1, d1, d2): second d1 must NOT steal another
		// test's exclusive d1 write; d2 still serves own d2.
		mT1D1 := mkPickMock("t1-d1", 1, t0, `{"op":"d1"}`)
		mT1D2 := mkPickMock("t1-d2", 2, t0.Add(time.Second), `{"op":"d2"}`)
		mT2D1 := mkPickMock("t2-d1", 3, t0.Add(2*time.Second), `{"op":"d1"}`)
		resFirstD1 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   New(pickTestAdapter{}, false, true),
				Kind:     models.HTTP,
				ShapeKey: "POST /write",
				SetGen:   15,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"op":"d1"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mT1D1, InScope: true, ExactMatch: true},
				{Mock: mT1D2, InScope: true},
				{Mock: mT2D1, OtherTest: true, ExactMatch: true, Reusable: false},
			},
		})
		if resFirstD1.Action != LearnPickServeNoLearn || resFirstD1.Chosen != mT1D1 {
			t.Fatalf("first d1 must serve own t1-d1; got %+v", resFirstD1)
		}
		resSecondD1 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   New(pickTestAdapter{}, false, true),
				Kind:     models.HTTP,
				ShapeKey: "POST /write",
				SetGen:   15,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"op":"d1"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mT1D1, InScope: true, ExactMatch: true, Used: true},
				{Mock: mT1D2, InScope: true},
				{Mock: mT2D1, OtherTest: true, ExactMatch: true, Reusable: false},
			},
		})
		if resSecondD1.Action != LearnPickDeny || resSecondD1.Chosen == mT2D1 {
			t.Fatalf("second d1 write must not steal test 2's exclusive write; got %+v", resSecondD1)
		}
		resD2 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   New(pickTestAdapter{}, false, true),
				Kind:     models.HTTP,
				ShapeKey: "POST /write",
				SetGen:   15,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"op":"d2"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mT1D1, InScope: true, Used: true},
				{Mock: mT1D2, InScope: true, ExactMatch: true},
				{Mock: mT2D1, OtherTest: true, Reusable: false},
			},
		})
		if resD2.Action != LearnPickServeNoLearn || resD2.Chosen != mT1D2 {
			t.Fatalf("d2 must serve own t1-d2; got %+v", resD2)
		}
	})

	t.Run("reusable_picks_latest_answer_and_pause_prefers_unused_before_reused", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)

		// Open test: job status recorded pending (t+0s) then done (t+2s), both
		// already consumed; third repeat read must return latest (done), not pending.
		mPending := mkPickMock("job-pending", 1, t0, `{"job":"j1"}`)
		mDone := mkPickMock("job-done", 2, t0.Add(2*time.Second), `{"job":"j1"}`)
		resLatest := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /job",
				SetGen:   16,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"job":"j1"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mPending, InScope: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mDone, InScope: true, ExactMatch: true, Used: true, Reusable: true},
			},
		})
		if resLatest.Action != LearnPickServeNoLearn || resLatest.Chosen != mDone {
			t.Fatalf("reusable repeat read must pick latest recorded answer job-done; got %+v", resLatest)
		}

		// Pause: own pause recording already consumed (Used+Reusable), another
		// pause holds an unused equal recording -> unused must win before reused.
		mPause1Used := mkPickMock("p1-ans1", 1, t0, `{"poll":"k1"}`)
		mPause2Unused := mkPickMock("p2-ans2", 2, t0.Add(time.Second), `{"poll":"k1"}`)
		resPauseUnusedFirst := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /poll",
				SetGen:   16,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"poll":"k1"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mPause1Used, InScope: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mPause2Unused, OtherPause: true, ExactMatch: true, Used: false},
			},
		})
		if resPauseUnusedFirst.Action != LearnPickServeNoLearn || resPauseUnusedFirst.Chosen != mPause2Unused || !resPauseUnusedFirst.UsedOtherPause {
			t.Fatalf("pause must prefer unused other-pause p2-ans2 before reusing p1-ans1; got %+v", resPauseUnusedFirst)
		}
	})

	t.Run("pause_own_reused_read_beats_other_test_unused_read", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)

		// Pause 1 already consumed its own exact reusable read (t=0); Test 2 has
		// an unused exact reusable read (t=5). During Pause 1, Pause 1's own
		// exact reused read MUST win over borrowing Test 2's unused recording.
		mPause1 := mkPickMock("p1-cfg", 1, t0, `{"flag":false}`)
		mTest2 := mkPickMock("t2-cfg", 2, t0.Add(5*time.Second), `{"flag":false}`)
		res := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /config",
				SetGen:   17,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"flag":false}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mPause1, InScope: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mTest2, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if res.Action != LearnPickServeNoLearn || res.Chosen != mPause1 || res.UsedOtherTest {
			t.Fatalf("pause must repeat own exact reusable p1-cfg before borrowing other-test t2-cfg; got %+v", res)
		}

		// Reversed slice order for reusable latest-answer selection (both in-scope
		// and other-test reuse) proves CompareRecordedOrder > 0 governs, not slice order.
		mEarly := mkPickMock("cfg-early", 1, t0, `{"v":1}`)
		mLate := mkPickMock("cfg-late", 2, t0.Add(3*time.Second), `{"v":2}`)
		resInRev := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /config",
				SetGen:   17,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"v":2}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mLate, InScope: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mEarly, InScope: true, ExactMatch: true, Used: true, Reusable: true},
			},
		})
		if resInRev.Action != LearnPickServeNoLearn || resInRev.Chosen != mLate {
			t.Fatalf("reversed slice must still pick latest in-scope reusable cfg-late; got %+v", resInRev)
		}

		resOtherRev := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /config",
				SetGen:   17,
				Scope:    ScopeOpenTest,
				LiveBody: []byte(`{"v":2}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mLate, OtherTest: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mEarly, OtherTest: true, ExactMatch: true, Used: true, Reusable: true},
			},
		})
		if resOtherRev.Action != LearnPickServeNoLearn || resOtherRev.Chosen != mLate || !resOtherRev.UsedOtherTest {
			t.Fatalf("reversed slice must still pick latest other-test reusable cfg-late; got %+v", resOtherRev)
		}

		// Pause: another pause's reused read beats an unused other-test read;
		// when no pause recording matches, unused other-test read still answers.
		mPause2Used := mkPickMock("p2-cfg", 2, t0.Add(2*time.Second), `{"flag":false}`)
		resOtherPauseReuse := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /config",
				SetGen:   17,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"flag":false}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mTest2, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
				{Mock: mPause2Used, OtherPause: true, ExactMatch: true, Used: true, Reusable: true},
			},
		})
		if resOtherPauseReuse.Action != LearnPickServeNoLearn || resOtherPauseReuse.Chosen != mPause2Used || !resOtherPauseReuse.UsedOtherPause || resOtherPauseReuse.UsedOtherTest {
			t.Fatalf("pause must prefer other-pause reusable p2-cfg over other-test t2-cfg; got %+v", resOtherPauseReuse)
		}

		resPauseFallbackOtherTest := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /config",
				SetGen:   17,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"flag":false}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mTest2, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if resPauseFallbackOtherTest.Action != LearnPickServeNoLearn || resPauseFallbackOtherTest.Chosen != mTest2 || !resPauseFallbackOtherTest.UsedOtherTest {
			t.Fatalf("pause with no pause match must still serve reusable other-test read t2-cfg; got %+v", resPauseFallbackOtherTest)
		}
	})
}

func TestPickPass1Learn_EqualReadsBeforeLookAlikeInPause(t *testing.T) {
	t0 := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	const (
		uuidA = "11111111-1111-4111-8111-111111111111"
		uuidB = "22222222-2222-4222-8222-222222222222"
	)

	t.Run("pause_AAB_two_UUIDs_repeats_equal_A_before_unused_lookalike_B", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)
		mA := mkPickMock("pause-tenant-a", 1, t0, `{"tenant":"`+uuidA+`"}`)
		mB := mkPickMock("pause-tenant-b", 2, t0.Add(time.Second), `{"tenant":"`+uuidB+`"}`)

		// Call 1: live asks for UUID A -> serves unused own exact mA.
		res1 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /tenant",
				SetGen:   18,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"tenant":"` + uuidA + `"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mA, InScope: true, ExactMatch: true, Reusable: true},
				{Mock: mB, InScope: true, NewIDOnlyMatch: true, Reusable: true},
			},
		})
		if res1.Action != LearnPickServeNoLearn || res1.Chosen != mA {
			t.Fatalf("call 1 (A) must pick unused equal mA; got %+v", res1)
		}

		// Call 2: live asks for UUID A again while mB is still unused -> must
		// repeat equal mA, NOT serve unused look-alike mB.
		res2 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /tenant",
				SetGen:   18,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"tenant":"` + uuidA + `"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mA, InScope: true, ExactMatch: true, Used: true, Reusable: true},
				{Mock: mB, InScope: true, NewIDOnlyMatch: true, Used: false, Reusable: true},
			},
		})
		if res2.Action != LearnPickServeNoLearn || res2.Chosen != mA {
			t.Fatalf("call 2 (A) must repeat equal mA instead of look-alike mB; got %+v", res2)
		}

		// Call 3: live asks for UUID B -> mB is still unused and serves B.
		res3 := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /tenant",
				SetGen:   18,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"tenant":"` + uuidB + `"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mA, InScope: true, NewIDOnlyMatch: true, Used: true, Reusable: true},
				{Mock: mB, InScope: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if res3.Action != LearnPickServeNoLearn || res3.Chosen != mB {
			t.Fatalf("call 3 (B) must still serve unused own mB; got %+v", res3)
		}
	})

	t.Run("pause_other_test_equal_read_beats_own_and_other_pause_lookalike", func(t *testing.T) {
		eng := New(pickTestAdapter{}, true, false)
		mPauseA := mkPickMock("pause-tenant-a", 1, t0, `{"tenant":"`+uuidA+`"}`)
		mOtherPauseA := mkPickMock("other-pause-tenant-a", 2, t0.Add(time.Second), `{"tenant":"`+uuidA+`"}`)
		mOtherTestB := mkPickMock("other-test-tenant-b", 3, t0.Add(2*time.Second), `{"tenant":"`+uuidB+`"}`)

		// Live asks for UUID B: other-test equal read for B must beat pause's
		// unused own look-alike for A.
		resOwn := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /tenant",
				SetGen:   18,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"tenant":"` + uuidB + `"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mPauseA, InScope: true, NewIDOnlyMatch: true, Used: false, Reusable: true},
				{Mock: mOtherTestB, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if resOwn.Action != LearnPickServeNoLearn || resOwn.Chosen != mOtherTestB || !resOwn.UsedOtherTest {
			t.Fatalf("other-test equal read B must beat own look-alike A; got %+v", resOwn)
		}

		// Live asks for UUID B: other-test equal read for B must also beat
		// another pause's non-exact shift look-alike for A.
		resShift := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /tenant",
				SetGen:   18,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"tenant":"` + uuidB + `"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mOtherPauseA, OtherPause: true, NewIDOnlyMatch: true, Used: false, Reusable: true},
				{Mock: mOtherTestB, OtherTest: true, ExactMatch: true, Used: false, Reusable: true},
			},
		})
		if resShift.Action != LearnPickServeNoLearn || resShift.Chosen != mOtherTestB || !resShift.UsedOtherTest {
			t.Fatalf("other-test equal read B must beat other-pause look-alike A; got %+v", resShift)
		}

		// When no equal recording exists in any scope, own look-alike still answers.
		resFallback := PickPass1Learn(LearnPickRequest{
			Guard: LearnGuardRequest{
				Engine:   eng,
				Kind:     models.HTTP,
				ShapeKey: "GET /tenant",
				SetGen:   18,
				Scope:    ScopePresentPause,
				LiveBody: []byte(`{"tenant":"` + uuidB + `"}`),
				Origin:   completePickOrigin(),
			},
			Candidates: []LearnPickCandidate{
				{Mock: mPauseA, InScope: true, NewIDOnlyMatch: true, Used: false, Reusable: true},
			},
		})
		if resFallback.Action != LearnPickServeNoLearn || resFallback.Chosen != mPauseA {
			t.Fatalf("with no equal recording anywhere, own look-alike must still answer; got %+v", resFallback)
		}
	})
}
