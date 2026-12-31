package replay

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestLearnCleanTracker_RefusedAndBackgroundCalls proves:
//  1. When a read is refused and the app writes status=failed for paid (even
//     returning HTTP 200), 0 marks are persisted anywhere (not even onto that
//     single recording).
//  2. All three background-poll modes (never recorded, recorded outside tests
//     only, recorded both outside and inside tests) keep 100% of learned marks
//     even when setCalls.takeOfSplitAt splits BeforeSet out of read.calls and
//     even when per-call HTTP path tags differ.
//  3. A shape observed ONLY between tests (not before test 1) or carrying a
//     background hint is NEVER excused if owned by the open test.
//  4. Clean pause-learned mocks (even with LearnShape == nil) are preserved by
//     FilterCleanForPersist, while dirty pause mocks are stripped.
//  5. Dirty tests strip auto-learned fields while preserving manual ReqBodyNoise.
//  6. Unreadable misses / capture losses (extraMissed > 0), verb-only refusals,
//     and failed tests fail closed and persist 0 auto-learned marks.
func TestLearnCleanTracker_RefusedAndBackgroundCalls(t *testing.T) {
	firstTestStart := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	mkState := func(name, field string) models.MockState {
		return models.MockState{
			Name:             name,
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{field: {}},
			AutoLearnedNoise: field,
		}
	}

	t.Run("refused_read_then_error_path_write_persists_zero_marks", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mWrite := mkState("m-t5-write", "body.status")
		tr.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /customers/99 [path tag #111122223333]",
		}}, 0, nil, []models.MockState{mWrite})

		all := map[string]models.MockState{"m-t5-write": mWrite}
		persist := tr.FilterCleanForPersist(all)
		if len(persist) != 0 {
			t.Fatalf("dirty test with refused business read must persist 0 marks; got %+v", persist)
		}
		stripped := tr.StripDirtyLearnedNoise(all)
		if len(stripped["m-t5-write"].ReqBodyNoise) != 0 || stripped["m-t5-write"].AutoLearnedNoise != "" {
			t.Fatalf("StripDirtyLearnedNoise must clear dirty learned marks while keeping mock entry; got %+v", stripped["m-t5-write"])
		}
	})

	t.Run("three_background_rows_through_setCalls_split_preserve_all_marks", func(t *testing.T) {
		// Row 1: never recorded, refused before test 1 (split into takenOutside by
		// setCalls.takeOfSplitAt) and refused inside test 1 with different path tag.
		t.Run("never_recorded_before_set_split", func(t *testing.T) {
			var sc setCalls
			sc.reset()
			sc.noteRequestSent("test-1", firstTestStart)
			raw := []models.UnmatchedCall{
				{
					Protocol:      "HTTP",
					ActualSummary: "GET /customers/99 [path tag #aaaa11112222]",
					BeforeSet:     true,
				},
				{
					Protocol:      "HTTP",
					ActualSummary: "GET /customers/99 [path tag #bbbb33334444]",
				},
			}
			inTest, takenOutside := sc.takeOfSplitAt(raw, "test-1", firstTestStart.Add(time.Second))
			_, pureOutside := splitKeptOutside(takenOutside)
			if len(pureOutside) == 0 {
				t.Fatalf("expected setCalls.takeOfSplitAt to split BeforeSet into pureOutside")
			}

			tr := NewLearnCleanTracker()
			owned := map[string]struct{}{
				models.BackgroundShapeKey("http", "", "", "GET /customers/1?field=gate"): {},
			}
			m1 := mkState("m-t1-write", "body.region")
			tr.NoteBetweenCalls(pureOutside)
			tr.ObserveTest(true, inTest, 0, owned, []models.MockState{m1})

			persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-t1-write": m1})
			if len(persist) != 1 || persist["m-t1-write"].AutoLearnedNoise != "body.region" {
				t.Fatalf("never-recorded background poll refused before test 1 must keep all learned marks; got %+v", persist)
			}
		})

		// Row 2: recorded outside tests only (before firstTestStart), answered
		// before test 1 (so 0 BeforeSet refusals), refused inside test 1.
		t.Run("outside_only_recorded_before_first_test", func(t *testing.T) {
			tr := NewLearnCleanTracker()
			tr.NoteKnownBackgroundFromLookup(map[string]mockDisplayInfo{
				"bg-98": {
					protocol:   "Http",
					summary:    "GET /customers/98?field=gate",
					recordedAt: firstTestStart.Add(-2 * time.Second),
					lifetime:   models.LifetimeSession,
				},
			}, firstTestStart)
			owned := map[string]struct{}{
				models.BackgroundShapeKey("http", "", "", "GET /customers/1?field=gate"): {},
			}
			m1 := mkState("m-t1-outside", "body.region")
			tr.ObserveTest(true, []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "GET /customers/99 [path tag #cccc55556666]",
			}}, 0, owned, []models.MockState{m1})

			persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-t1-outside": m1})
			if len(persist) != 1 || persist["m-t1-outside"].AutoLearnedNoise != "body.region" {
				t.Fatalf("outside-recorded background poll must keep all learned marks; got %+v", persist)
			}
		})

		// Row 3: recorded both outside tests (before firstTestStart) and inside tests,
		// refused inside test 1.
		t.Run("both_outside_and_in_test_recorded", func(t *testing.T) {
			tr := NewLearnCleanTracker()
			tr.NoteKnownBackgroundFromLookup(map[string]mockDisplayInfo{
				"bg-98-start": {
					protocol:   "Http",
					summary:    "GET /customers/98?field=gate",
					recordedAt: firstTestStart.Add(-3 * time.Second),
					lifetime:   models.LifetimeSession,
				},
				"bg-98-t1": {
					protocol:   "Http",
					summary:    "GET /customers/98?field=gate",
					recordedAt: firstTestStart.Add(time.Second),
					lifetime:   models.LifetimePerTest,
				},
			}, firstTestStart)
			owned := map[string]struct{}{
				models.BackgroundShapeKey("http", "", "", "GET /customers/1?field=gate"):  {},
				models.BackgroundShapeKey("http", "", "", "GET /customers/98?field=gate"): {},
			}
			m1 := mkState("m-t1-both", "body.region")
			tr.ObserveTest(true, []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "GET /customers/99 [path tag #dddd77778888]",
			}}, 0, owned, []models.MockState{m1})

			persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-t1-both": m1})
			if len(persist) != 1 || persist["m-t1-both"].AutoLearnedNoise != "body.region" {
				t.Fatalf("continuous background poll recorded before test 1 and inside tests must keep all learned marks; got %+v", persist)
			}
		})
	})

	t.Run("between_test_or_hinted_shape_owned_by_open_test_is_never_excused", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		// Refused ONLY between tests (after test 1, NOT BeforeSet and NOT recorded before firstTestStart).
		tr.NoteBetweenCalls([]models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /orders/1",
			Between:       true,
		}})
		owned := map[string]struct{}{
			models.BackgroundShapeKey("http", "", "", "GET /orders/2"): {},
		}
		mWrite := mkState("m-t5-shared", "body.status")
		tr.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /orders/9",
			Background:    true,
		}}, 0, owned, []models.MockState{mWrite})

		persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-t5-shared": mWrite})
		if len(persist) != 0 {
			t.Fatalf("between-test / background-hinted shape owned by open test must NEVER be excused; got %+v", persist)
		}
	})

	t.Run("clean_pause_mock_with_nil_learnshape_is_preserved_in_filter_clean_for_persist", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mTest := mkState("m-t1-clean", "body.region")
		tr.ObserveTest(true, nil, 0, nil, []models.MockState{mTest})

		mPauseNilShape := models.MockState{
			Name:             "m-pause-nil-shape",
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{"body.region": {}},
			AutoLearnedNoise: "body.region",
		}
		all := map[string]models.MockState{
			"m-t1-clean":        mTest,
			"m-pause-nil-shape": mPauseNilShape,
		}
		persist := tr.FilterCleanForPersist(all)
		if len(persist) != 2 || len(persist["m-pause-nil-shape"].ReqBodyNoise) != 1 {
			t.Fatalf("clean pause mock must NOT be dropped; got %+v", persist)
		}
	})

	t.Run("dirty_test_preserves_manual_noise_while_stripping_auto_learned_fields", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mMixed := models.MockState{
			Name:             "m-t6-mixed",
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{"body.ts": {}, "body.status": {}},
			AutoLearnedNoise: "body.status",
		}
		tr.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /payments/999",
		}}, 0, nil, []models.MockState{mMixed})

		stripped := tr.StripDirtyLearnedNoise(map[string]models.MockState{"m-t6-mixed": mMixed})
		got := stripped["m-t6-mixed"]
		if _, ok := got.ReqBodyNoise["body.status"]; ok {
			t.Fatalf("dirty test must strip auto-learned body.status; got %+v", got)
		}
		if _, ok := got.ReqBodyNoise["body.ts"]; !ok {
			t.Fatalf("dirty test must preserve pre-existing manual body.ts; got %+v", got)
		}
		if got.AutoLearnedNoise != "" {
			t.Fatalf("dirty test must clear AutoLearnedNoise; got %+v", got)
		}
	})

	t.Run("unreadable_misses_verb_only_refusal_and_failed_test_fail_closed", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mUnread := mkState("m-unread", "body.region")
		mVerbOnly := mkState("m-verbonly", "body.region")
		mFail := mkState("m-fail", "body.region")

		tr.ObserveTest(true, nil, 1, nil, []models.MockState{mUnread})
		tr.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "redis",
			Command:       "GET",
			ActualSummary: "GET",
		}}, 0, nil, []models.MockState{mVerbOnly})
		tr.ObserveTest(false, nil, 0, nil, []models.MockState{mFail})

		persist := tr.FilterCleanForPersist(map[string]models.MockState{
			"m-unread":   mUnread,
			"m-verbonly": mVerbOnly,
			"m-fail":     mFail,
		})
		if len(persist) != 0 {
			t.Fatalf("unreadable misses, verb-only refusal, and failed tests must persist 0 marks; got %+v", persist)
		}
	})

	t.Run("late_in_test_refusal_retroactively_dirties_originating_test", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mT1 := mkState("m-t1-write", "body.status")
		mT2 := mkState("m-t2-write", "body.region")

		// test-1 returns HTTP 200 before its refused GET /payments/999 finishes
		// parser dispatch, so read.calls is initially empty.
		tr.ObserveTestNamed("test-1", true, nil, 0, nil, []models.MockState{mT1})

		// During test-2's drain, the late refusal arrives with Late=true, MadeIn="test-1".
		tr.NoteLateInTestCalls([]models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /payments/999",
			Late:          true,
			MadeIn:        "test-1",
		}})
		tr.ObserveTestNamed("test-2", true, nil, 0, nil, []models.MockState{mT2})

		persist := tr.FilterCleanForPersist(map[string]models.MockState{
			"m-t1-write": mT1,
			"m-t2-write": mT2,
		})
		if _, leaked := persist["m-t1-write"]; leaked {
			t.Fatalf("late pre-response refusal attributed to test-1 must retroactively strip m-t1-write; got %+v", persist)
		}
		if _, ok := persist["m-t2-write"]; !ok {
			t.Fatalf("clean test-2 must still keep m-t2-write; got %+v", persist)
		}
	})

	t.Run("post_last_test_late_refusal_reattributed_claimed_proven_and_trails_of", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mLast := mkState("m-last-write", "body.status")
		mTrail := mkState("m-trail-write", "body.status")
		mClean := mkState("m-clean-write", "body.region")

		tr.ObserveTestNamed("test-clean", true, nil, 0, nil, []models.MockState{mClean})
		tr.ObserveTestNamed("test-trail", true, nil, 0, nil, []models.MockState{mTrail})
		tr.ObserveTestNamed("test-last", true, nil, 0, nil, []models.MockState{mLast})

		var sc setCalls
		// Simulate readAfterLastTest / unclaimedCalls collecting late refusals after
		// the final test finished, including calls later marked claimed/reattributed
		// (which sc.outside(...) intentionally skips) and a call attributed via TrailsOf.
		sc.takeOfSplit([]models.UnmatchedCall{
			{
				Protocol:      "http",
				ActualSummary: "GET /payments/final-late",
				Late:          true,
				MadeIn:        "test-last",
			},
		}, "")
		// Mark index 0 as both claimed and reattributed so sc.outside(false/true) omits it.
		sc.mu.Lock()
		if sc.claimedIdx == nil {
			sc.claimedIdx = map[int]bool{}
		}
		if sc.reattributedIdx == nil {
			sc.reattributedIdx = map[int]bool{}
		}
		sc.claimedIdx[0] = true
		sc.reattributedIdx[0] = true
		sc.mu.Unlock()

		// Also simulate a late refusal kept in sc.after attributed via TrailsOf.
		sc.keepAfter([]models.UnmatchedCall{
			{
				Protocol:      "http",
				ActualSummary: "GET /payments/trailing",
				Late:          true,
				TrailsOf:      "test-trail",
			},
		})

		if len(sc.outside(false)) != 1 || len(sc.outside(true)) != 0 {
			t.Fatalf("expected outside(false) to omit reattributed/claimed call and outside(true) to omit proven late calls; got false=%d true=%d",
				len(sc.outside(false)), len(sc.outside(true)))
		}
		lateAll := sc.lateInTestCalls()
		if len(lateAll) != 2 {
			t.Fatalf("expected lateInTestCalls() to return both post-last-test late calls, got %d", len(lateAll))
		}

		// Calling NoteBetweenCalls + NoteLateInTestCalls (matching replay.go persistence paths)
		// must never let Late calls pollute knownBgShapes and must dirty both test-last and test-trail.
		tr.NoteBetweenCalls(sc.outside(false))
		tr.NoteLateInTestCalls(lateAll)

		persist := tr.FilterCleanForPersist(map[string]models.MockState{
			"m-last-write":  mLast,
			"m-trail-write": mTrail,
			"m-clean-write": mClean,
		})
		if _, leaked := persist["m-last-write"]; leaked {
			t.Fatalf("post-last-test late refusal (claimed/reattributed) must strip m-last-write; got %+v", persist)
		}
		if _, leaked := persist["m-trail-write"]; leaked {
			t.Fatalf("late refusal attributed via TrailsOf must strip m-trail-write; got %+v", persist)
		}
		if _, ok := persist["m-clean-write"]; !ok {
			t.Fatalf("clean test-clean must keep m-clean-write; got %+v", persist)
		}
	})

	t.Run("repeated_test_name_across_retry_cycles_merges_consumed_for_late_refusal", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		mCycle1 := mkState("m-t1-cycle1", "body.status")
		mCycle2 := mkState("m-t1-cycle2", "body.region")

		// Cycle 1 observes test-1 consuming m-t1-cycle1; late refusal arrives afterward.
		tr.ObserveTestNamed("test-1", true, nil, 0, nil, []models.MockState{mCycle1})
		tr.NoteLateInTestCalls([]models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /payments/999",
			Late:          true,
			MadeIn:        "test-1",
		}})
		// Cycle 2 retries test-1 with empty/different consumed slice; must NOT overwrite cycle 1's consumedNames.
		tr.ObserveTestNamed("test-1", true, nil, 0, nil, []models.MockState{mCycle2})

		persist := tr.FilterCleanForPersist(map[string]models.MockState{
			"m-t1-cycle1": mCycle1,
			"m-t1-cycle2": mCycle2,
		})
		if _, leaked := persist["m-t1-cycle1"]; leaked {
			t.Fatalf("R4 B3b: repeated ObserveTestNamed must merge consumedNames so m-t1-cycle1 is stripped; got %+v", persist)
		}
	})
}

func TestLearnCleanTracker_R2_BetweenLateAndHostIsolation(t *testing.T) {
	mkState := func(name, field string) models.MockState {
		return models.MockState{
			Name:             name,
			Kind:             models.HTTP,
			ReqBodyNoise:     map[string][]string{field: {}},
			AutoLearnedNoise: field,
		}
	}

	t.Run("between_refusal_never_excuses_next_test_unowned_call", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		tr.NoteBetweenCalls([]models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /payments/999",
			Between:       true,
		}})
		mT2 := mkState("m-t2-write", "body.status")
		tr.ObserveTestNamed("test-2", true, []models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET /payments/999",
		}}, 0, nil, []models.MockState{mT2})
		if persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-t2-write": mT2}); len(persist) != 0 {
			t.Fatalf("Between refusal must NOT excuse Test 2's unowned business refusal; got %+v", persist)
		}
	})

	t.Run("late_refusal_marked_test_and_trailsof_precedence", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		m1 := mkState("m-t1-marked", "body.status")
		m2 := mkState("m-t2-clean", "body.region")
		m3 := mkState("m-t3-trailed", "body.status")
		tr.ObserveTestNamed("test-1", true, nil, 0, nil, []models.MockState{m1})
		tr.ObserveTestNamed("test-2", true, nil, 0, nil, []models.MockState{m2})
		tr.ObserveTestNamed("test-3", true, nil, 0, nil, []models.MockState{m3})

		tr.NoteLateInTestCalls([]models.UnmatchedCall{
			{
				Protocol:      "http",
				ActualSummary: "GET /payments/1",
				Late:          true,
				Marked:        models.MissMark{Test: "test-1"},
			},
			{
				Protocol:      "http",
				ActualSummary: "GET /payments/3",
				Late:          true,
				MadeIn:        "test-2",
				TrailsOf:      "test-3",
			},
		})
		persist := tr.FilterCleanForPersist(map[string]models.MockState{
			"m-t1-marked":  m1,
			"m-t2-clean":   m2,
			"m-t3-trailed": m3,
		})
		if _, leaked := persist["m-t1-marked"]; leaked {
			t.Fatalf("late refusal with Marked.Test=test-1 must strip m-t1-marked; got %+v", persist)
		}
		if _, leaked := persist["m-t3-trailed"]; leaked {
			t.Fatalf("late refusal with TrailsOf=test-3 (MadeIn=test-2) must strip m-t3-trailed; got %+v", persist)
		}
		if _, ok := persist["m-t2-clean"]; !ok {
			t.Fatalf("TrailsOf=test-3 must NOT falsely dirty clean test-2; got %+v", persist)
		}
	})

	t.Run("http2_and_grpc_owned_mocks_block_background_hint", func(t *testing.T) {
		h2Mock := &models.Mock{
			Name: "m-h2-own",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				HTTP2Req: &models.HTTP2Req{Method: "POST", URL: "http://svc/orders"},
			},
		}
		grpcMock := &models.Mock{
			Name: "m-grpc-own",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders: map[string]string{":path": "/orders.Svc/Create"},
					},
				},
			},
		}
		lookup := make(map[string]mockDisplayInfo)
		addMockDisplayInfo(lookup, []*models.Mock{h2Mock, grpcMock})
		owned := ownedBackgroundShapes([]string{"m-h2-own", "m-grpc-own"}, lookup)

		trH2 := NewLearnCleanTracker()
		mH2Write := mkState("m-h2-write", "body.status")
		trH2.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "HTTP2",
			ActualSummary: "POST /orders",
			Background:    true,
		}}, 0, owned, []models.MockState{mH2Write})
		if persist := trH2.FilterCleanForPersist(map[string]models.MockState{"m-h2-write": mH2Write}); len(persist) != 0 {
			t.Fatalf("owned HTTP2 mock must block Background:true refusal of POST /orders; got %+v", persist)
		}

		trGRPC := NewLearnCleanTracker()
		mGRPCWrite := mkState("m-grpc-write", "body.status")
		trGRPC.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "gRPC",
			ActualSummary: "/orders.Svc/Create",
			Background:    true,
		}}, 0, owned, []models.MockState{mGRPCWrite})
		if persist := trGRPC.FilterCleanForPersist(map[string]models.MockState{"m-grpc-write": mGRPCWrite}); len(persist) != 0 {
			t.Fatalf("owned gRPC mock must block Background:true refusal of /orders.Svc/Create; got %+v", persist)
		}
	})

	t.Run("root_rpc_and_cross_host_never_excused", func(t *testing.T) {
		tr := NewLearnCleanTracker()
		tr.NoteBetweenCalls([]models.UnmatchedCall{
			{Protocol: "http", ActualSummary: "POST http://ddb:8000/", BeforeSet: true},
			{Protocol: "http", ActualSummary: "GET http://metrics.internal/status", BeforeSet: true},
		})
		mDDB := mkState("m-ddb", "body.status")
		mBill := mkState("m-bill", "body.status")
		tr.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "POST http://ddb:8000/",
		}}, 0, nil, []models.MockState{mDDB})
		tr.ObserveTest(true, []models.UnmatchedCall{{
			Protocol:      "http",
			ActualSummary: "GET http://billing.internal/status",
		}}, 0, nil, []models.MockState{mBill})
		if persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-ddb": mDDB, "m-bill": mBill}); len(persist) != 0 {
			t.Fatalf("startup POST http://ddb:8000/ and metrics.internal/status must NEVER excuse Test 1 calls; got %+v", persist)
		}
	})

	t.Run("grpc_operation_metadata_never_shadows_path_and_on_disk_mocks_preserve_bg_shapes", func(t *testing.T) {
		firstTestStart := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

		// S3: gRPC mock with Metadata["operation"]="Create" must still key on :path "/orders.Svc/Create".
		grpcOpMock := &models.Mock{
			Name: "m-grpc-op",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata: map[string]string{"operation": "Create"},
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders: map[string]string{":path": "/orders.Svc/Create"},
					},
				},
			},
		}
		if got := models.MockBackgroundShapeKey(grpcOpMock); got != "grpc|/orders.svc/create" {
			t.Fatalf("gRPC MockBackgroundShapeKey must use :path over Metadata[operation]; got %q", got)
		}

		// S4: On-disk mocks (LeavePayloadOnDisk) for HTTP, HTTP2, and gRPC must preserve bgShapeKey,
		// ownedBgShapeKeys (including HTTP hostless fallback), and startup RecordedAt/Lifetime.
		httpDisk := &models.Mock{
			Name: "m-http-disk",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: firstTestStart.Add(time.Second),
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		h2Disk := &models.Mock{
			Name: "m-h2-disk",
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				ReqTimestampMock: firstTestStart.Add(time.Second),
				HTTP2Req:         &models.HTTP2Req{Method: models.Method("POST"), URL: "http://svc/h2orders"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		grpcDisk := &models.Mock{
			Name: "m-grpc-disk",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				ReqTimestampMock: firstTestStart.Add(time.Second),
				Metadata:         map[string]string{"operation": "Create"},
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders: map[string]string{":path": "/orders.Svc/Create"},
					},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		httpDisk.LeavePayloadOnDisk(nil, models.PayloadAt{Name: httpDisk.Name})
		h2Disk.LeavePayloadOnDisk(nil, models.PayloadAt{Name: h2Disk.Name})
		grpcDisk.LeavePayloadOnDisk(nil, models.PayloadAt{Name: grpcDisk.Name})

		lookup := make(map[string]mockDisplayInfo)
		addMockDisplayInfo(lookup, []*models.Mock{httpDisk, h2Disk, grpcDisk})
		owned := ownedBackgroundShapes([]string{"m-http-disk", "m-h2-disk", "m-grpc-disk"}, lookup)

		for _, tc := range []struct {
			name    string
			proto   string
			summary string
		}{
			{"http_disk_hostless", "HTTP", "POST /orders"},
			{"h2_disk_hostless", "HTTP2", "POST /h2orders"},
			{"grpc_disk_path", "gRPC", "/orders.Svc/Create"},
		} {
			tr := NewLearnCleanTracker()
			mW := mkState("m-"+tc.name, "body.status")
			tr.ObserveTest(true, []models.UnmatchedCall{{
				Protocol:      tc.proto,
				ActualSummary: tc.summary,
				Background:    true,
			}}, 0, owned, []models.MockState{mW})
			if persist := tr.FilterCleanForPersist(map[string]models.MockState{"m-" + tc.name: mW}); len(persist) != 0 {
				t.Fatalf("%s: on-disk owned mock must block Background:true refusal of %s; got %+v", tc.name, tc.summary, persist)
			}
		}
	})
}
