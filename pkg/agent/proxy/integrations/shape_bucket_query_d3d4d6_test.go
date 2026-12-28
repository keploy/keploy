package integrations

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestShapeBucketIndex_D3_StatusReasonsNeverConflatePauseOrVisibility(t *testing.T) {
	ctx := context.Background()
	baseTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	t.Run("single_recording_of_shape_returns_UseSlowPath_never_refuses", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("only-1", baseTS, map[string]string{
				"id":  "550e8400-e29b-41d4-a716-446655440001",
				"day": "2026-12-27",
			}),
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			Shape:   "single-rec-heartbeat",
			IsWrite: true,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotUUID},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build single-rec: err=%v complete=%v", err, idx.Complete)
		}
		q := idx.Query([]ShapeBucketSlot{
			{FieldName: "id", Value: "990e8400-e29b-41d4-a716-446655449999", Class: ShapeBucketSlotUUID},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{
			Now:              baseTS.Add(24 * time.Hour),
			CurPause:         1,
			HasCurPause:      true,
			PresentPauseOnly: true,
		})
		if q.Status != ShapeBucketQueryUseSlowPath || !q.UseSlowPath || q.NeverRecorded || q.TotalInShape != 1 {
			t.Fatalf("single recording must return UseSlowPath (never NeverRecorded), got %+v", q)
		}
	})

	t.Run("none_in_present_pause_small_and_giant_never_returns_NeverRecorded", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: baseTS.Add(5 * time.Minute), End: baseTS.Add(6 * time.Minute)},
		})
		for _, tc := range []struct {
			name  string
			count int
		}{
			{"small_4", 4},
			{"giant_64", 64},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks := make([]*models.Mock, tc.count)
				for i := range mocks {
					mocks[i] = makeTestRecMock(fmt.Sprintf("p0-%03d", i), baseTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
						"id":     fmt.Sprintf("110e8400-e29b-41d4-a716-%012d", i),
						"tenant": "acme",
						"day":    "2026-12-27",
					})
				}
				db := newShapeBucketTestDB(mocks)
				db.outsideView = true
				db.hasPause = true
				db.sched = sched
				db.curPause = 1
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
					Kind:    models.PostgresV3,
					Shape:   "pause-status-" + tc.name,
					IsWrite: true,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeBucketExtracted {
						return ShapeBucketExtracted{
							AnswerHasData: true,
							Slots: []ShapeBucketSlot{
								{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotUUID},
								{FieldName: "tenant", Value: m.Spec.Metadata["tenant"], Class: ShapeBucketSlotPlain},
								{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
							},
						}
					},
				})
				if err != nil || !idx.Complete {
					t.Fatalf("build: err=%v complete=%v", err, idx.Complete)
				}
				q := idx.Query([]ShapeBucketSlot{
					{FieldName: "id", Value: "990e8400-e29b-41d4-a716-000000000099", Class: ShapeBucketSlotUUID},
					{FieldName: "tenant", Value: "acme", Class: ShapeBucketSlotPlain},
					{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				}, ShapeBucketQueryOpts{
					Now:              baseTS.Add(24 * time.Hour),
					CurPause:         1,
					HasCurPause:      true,
					PresentPauseOnly: true,
				})
				if q.NeverRecorded || q.Status != ShapeBucketQueryNoneInPresentPause {
					t.Fatalf("want Status=NoneInPresentPause NeverRecorded=false, got %+v", q)
				}
				if !q.HasOtherPauseRecs || !q.HasEarlierPauseRecs || q.TotalInShape != tc.count || !q.AllAnswersHaveData {
					t.Fatalf("missing pause metadata on NoneInPresentPause: %+v", q)
				}
				if q.BucketSig == ([32]byte{}) {
					t.Fatalf("BucketSig must always be populated")
				}

				// ExcludeOutside with all recs marked Outside -> NoneVisible (NOT NeverRecorded).
				dbOut := newShapeBucketTestDB(mocks)
				dbOut.outsideView = true
				idxOut, _, err := GetOrBuildShapeBucketIndex(ctx, dbOut, ShapeBucketConfig{
					Kind:    models.PostgresV3,
					Shape:   "vis-status-" + tc.name,
					IsWrite: true,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeBucketExtracted {
						return ShapeBucketExtracted{
							AnswerHasData: true,
							Flags:         ShapeBucketRecOutside,
							Slots: []ShapeBucketSlot{
								{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotUUID},
								{FieldName: "tenant", Value: m.Spec.Metadata["tenant"], Class: ShapeBucketSlotPlain},
								{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
							},
						}
					},
				})
				if err != nil || !idxOut.Complete {
					t.Fatalf("build outside: err=%v", err)
				}
				qVis := idxOut.Query([]ShapeBucketSlot{
					{FieldName: "id", Value: "990e8400-e29b-41d4-a716-000000000099", Class: ShapeBucketSlotUUID},
					{FieldName: "tenant", Value: "acme", Class: ShapeBucketSlotPlain},
					{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				}, ShapeBucketQueryOpts{
					Now:            baseTS.Add(24 * time.Hour),
					ExcludeOutside: true,
				})
				if qVis.NeverRecorded || qVis.Status != ShapeBucketQueryNoneVisible {
					t.Fatalf("want Status=NoneVisible NeverRecorded=false, got %+v", qVis)
				}

				// Genuine miss on safe position across whole set -> NeverRecorded!
				qMiss := idx.Query([]ShapeBucketSlot{
					{FieldName: "id", Value: "990e8400-e29b-41d4-a716-000000000099", Class: ShapeBucketSlotUUID},
					{FieldName: "tenant", Value: "unknown-tenant", Class: ShapeBucketSlotPlain},
					{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
				}, ShapeBucketQueryOpts{
					Now:              baseTS.Add(24 * time.Hour),
					CurPause:         1,
					HasCurPause:      true,
					PresentPauseOnly: true,
				})
				if !qMiss.NeverRecorded || qMiss.Status != ShapeBucketQueryNeverRecorded {
					t.Fatalf("whole-set safe miss must return NeverRecorded=true, got %+v", qMiss)
				}
			})
		}
	})

	t.Run("probe_date_day_range_complete_reports_incomplete_on_undecided", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("d-1", baseTS, map[string]string{"day": "2026-12-27"}),
			makeTestRecMock("d-2", baseTS.Add(time.Second), map[string]string{"day": "2026-12-28"}),
		}
		db := newShapeBucketTestDB(mocks)
		idxClean, _, _ := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "probe-clean",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots:         []ShapeBucketSlot{{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate}},
				}
			},
		})
		got, complete := idxClean.ProbeDateDayRangeComplete(0, utcDayEpoch(baseTS), utcDayEpoch(baseTS))
		if !complete || len(got) != 1 || idxClean.RecName(got[0]) != "d-1" {
			t.Fatalf("clean probe: got=%v complete=%v", got, complete)
		}

		idxUndec, _, _ := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "probe-undec",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				if m.Name == "d-2" {
					return ShapeBucketExtracted{Undecided: true, AnswerHasData: true}
				}
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots:         []ShapeBucketSlot{{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate}},
				}
			},
		})
		_, completeUndec := idxUndec.ProbeDateDayRangeComplete(0, utcDayEpoch(baseTS), utcDayEpoch(baseTS))
		if completeUndec {
			t.Fatalf("probe with undecidedRecs must return complete=false")
		}
	})
}

func TestShapeBucketIndex_D4_EqualDateNeverDemotesRankAndSharedJudgeOnlyRefuses(t *testing.T) {
	ctx := context.Background()
	ist := time.FixedZone("IST", 5*3600+30*60)
	// Recorded 2026-12-25 10:00 UTC (15:30 IST); replayed 2026-12-27 19:30 UTC (2026-12-28 01:00 IST).
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)

	t.Run("fixed_birth_date_beside_today_in_known_and_unknown_zone_both_orders", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			first  string
			v1     string
			second string
			v2     string
		}{
			{"utc_first", "rec-utc", "2026-12-25", "rec-ist", "2026-12-24"},
			{"ist_first", "rec-ist", "2026-12-24", "rec-utc", "2026-12-25"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks := []*models.Mock{
					makeTestRecMock(tc.first, recTS, map[string]string{"id": "42", "dob": "1990-05-01", "visit_day": tc.v1}),
					makeTestRecMock(tc.second, recTS.Add(time.Second), map[string]string{"id": "42", "dob": "1990-05-01", "visit_day": tc.v2}),
				}
				db := newShapeBucketTestDB(mocks)
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
					Kind:  models.PostgresV3,
					Shape: "birth-plus-today-" + tc.name,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeBucketExtracted {
						return ShapeBucketExtracted{
							AnswerHasData: true,
							Slots: []ShapeBucketSlot{
								{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
								{FieldName: "dob", Value: m.Spec.Metadata["dob"], Class: ShapeBucketSlotDate},
								{FieldName: "visit_day", Value: m.Spec.Metadata["visit_day"], Class: ShapeBucketSlotDate},
							},
						}
					},
				})
				if err != nil || !idx.Complete {
					t.Fatalf("build: err=%v", err)
				}
				live := []ShapeBucketSlot{
					{FieldName: "id", Value: "42", Class: ShapeBucketSlotPlain},
					{FieldName: "dob", Value: "1990-05-01", Class: ShapeBucketSlotDate},
					{FieldName: "visit_day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
				}

				// Known IST AppZone: fixed dob MUST NOT demote rec-ist; rec-ist wins in BOTH orders!
				qIST := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist})
				if qIST.NeverRecorded || len(qIST.Candidates) != 2 || idx.RecName(qIST.Candidates[0]) != "rec-ist" {
					t.Fatalf("known IST with fixed dob (%s): want rec-ist first, got %+v (first=%q)",
						tc.name, qIST, idx.RecName(qIST.Candidates[0]))
				}

				// Unknown AppZone: both have dzRank=0 and 1 equal date (dob), so recorded order is preserved.
				qNil := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: nil})
				if qNil.NeverRecorded || len(qNil.Candidates) != 2 || idx.RecName(qNil.Candidates[0]) != tc.first {
					t.Fatalf("unknown zone with fixed dob (%s): want %s first, got %+v (first=%q)",
						tc.name, tc.first, qNil, idx.RecName(qNil.Candidates[0]))
				}
			})
		}
	})

	t.Run("equal_date_breaks_tie_only_after_rank_and_never_beats_better_rank", func(t *testing.T) {
		// rec-worse-rank: dob=equal, visit_day=2026-12-25 (UTC rank 1 under IST)
		// rec-better-rank: dob=1990-05-02 (Wait: use two dates where rec-exact has both equal -> dz=0, nonEq=0;
		// rec-ist-moved has dob=equal, visit_day=2026-12-24 -> dz=0, nonEq=1; rec-utc-moved has dz=1, nonEq=1).
		mocks := []*models.Mock{
			makeTestRecMock("rec-utc-moved", recTS, map[string]string{"id": "42", "dob": "1990-05-01", "visit_day": "2026-12-25"}),
			makeTestRecMock("rec-ist-moved", recTS.Add(time.Second), map[string]string{"id": "42", "dob": "1990-05-01", "visit_day": "2026-12-24"}),
			makeTestRecMock("rec-exact-day", recTS.Add(2*time.Second), map[string]string{"id": "42", "dob": "1990-05-01", "visit_day": "2026-12-27"}),
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "equal-tiebreak",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
						{FieldName: "dob", Value: m.Spec.Metadata["dob"], Class: ShapeBucketSlotDate},
						{FieldName: "visit_day", Value: m.Spec.Metadata["visit_day"], Class: ShapeBucketSlotDate},
					},
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build: err=%v", err)
		}
		live := []ShapeBucketSlot{
			{FieldName: "id", Value: "42", Class: ShapeBucketSlotPlain},
			{FieldName: "dob", Value: "1990-05-01", Class: ShapeBucketSlotDate},
			{FieldName: "visit_day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
		}
		q := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist})
		if q.NeverRecorded || len(q.Candidates) != 3 {
			t.Fatalf("want 3 candidates, got %+v", q)
		}
		got := []string{idx.RecName(q.Candidates[0]), idx.RecName(q.Candidates[1]), idx.RecName(q.Candidates[2])}
		want := []string{"rec-exact-day", "rec-ist-moved", "rec-utc-moved"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("order=%v, want %v (equal breaks dz=0 tie, dz=0 beats dz=1)", got, want)
			}
		}
	})

	t.Run("shared_judge_keeps_unclear_dates_and_refuses_only_VerdictDifferent", func(t *testing.T) {
		mocks := []*models.Mock{
			makeTestRecMock("exp-1", recTS, map[string]string{"id": "42", "exp": "2027-01-25"}),
			makeTestRecMock("exp-2", recTS.Add(time.Second), map[string]string{"id": "42", "exp": "2027-01-26"}),
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.PostgresV3,
			Shape: "judge-date-filter",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "id", Value: m.Spec.Metadata["id"], Class: ShapeBucketSlotPlain},
						{FieldName: "exp", Value: m.Spec.Metadata["exp"], Class: ShapeBucketSlotDate},
					},
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build: err=%v", err)
		}

		// Calendar month expiry shift (2027-01-25 -> 2027-02-22): judge returns
		// VerdictUnclear (NOT VerdictDifferent) -> MUST NOT be refused!
		qUnclear := idx.Query([]ShapeBucketSlot{
			{FieldName: "id", Value: "42", Class: ShapeBucketSlotPlain},
			{FieldName: "exp", Value: "2027-02-22", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: ist})
		if qUnclear.NeverRecorded || len(qUnclear.Candidates) != 2 {
			t.Fatalf("VerdictUnclear date shift must stay kept, got %+v", qUnclear)
		}

		// IsKnownValue marks 2019-01-01 as known -> MatchFieldValueVerdict returns
		// VerdictDifferent (asked once per distinct date) -> NeverRecorded=true!
		qDiff := idx.Query([]ShapeBucketSlot{
			{FieldName: "id", Value: "42", Class: ShapeBucketSlotPlain},
			{FieldName: "exp", Value: "2019-01-01", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{
			Now:             nowTS,
			AppZone:         ist,
			BaseDynamicOpts: dynamicval.Options{IsKnownValue: func(v string) bool { return v == "2019-01-01" }},
		})
		if !qDiff.NeverRecorded || qDiff.Status != ShapeBucketQueryNeverRecorded {
			t.Fatalf("shared-judge VerdictDifferent date must return NeverRecorded, got %+v", qDiff)
		}
	})
}

func TestShapeBucketIndex_D6_RecordedUUIDOwnsRecordingsOnWritesAndRankKeyIsolation(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	t.Run("B6_gap_write_40_customers_recorded_UUID_40_gets_own_row_not_customer_1", func(t *testing.T) {
		const n = 40
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			day := "2026-12-25" // rank 0 for customers 0..38
			if i == n-1 {
				day = "2026-12-20" // worse date for customer 40 to prove UUID beats date!
			}
			mocks[i] = makeTestRecMock(fmt.Sprintf("cust-%02d", i+1), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
				"customer_uuid": fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1),
				"day":           day,
			})
		}
		db := newShapeBucketTestDB(mocks)
		db.outsideView = true
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:    models.PostgresV3,
			Shape:   "INSERT INTO daily_balance(customer_uuid,day) RETURNING id",
			IsWrite: true,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{
					AnswerHasData: true,
					Slots: []ShapeBucketSlot{
						{FieldName: "customer_uuid", Value: m.Spec.Metadata["customer_uuid"], Class: ShapeBucketSlotUUID},
						{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
					},
				}
			},
		})
		if err != nil || !idx.Complete || idx.UUIDSafeInView {
			t.Fatalf("build gap write: err=%v complete=%v uuidSafe=%v", err, idx.Complete, idx.UUIDSafeInView)
		}

		// Customer 40's RECORDED UUID with today's date MUST narrow strictly to cust-40!
		q40 := idx.Query([]ShapeBucketSlot{
			{FieldName: "customer_uuid", Value: "550e8400-e29b-41d4-a716-000000000040", Class: ShapeBucketSlotUUID},
			{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC})
		if q40.NeverRecorded || !q40.OwnedByRecordedUUID || len(q40.Candidates) != 1 || idx.RecName(q40.Candidates[0]) != "cust-40" {
			t.Fatalf("B6 write: recorded customer 40 UUID must own cust-40 only, got %+v", q40)
		}

		// Brand-new unknown UUID opens the whole 40-rec giant bucket!
		qNew := idx.Query([]ShapeBucketSlot{
			{FieldName: "customer_uuid", Value: "990e8400-e29b-41d4-a716-999999999999", Class: ShapeBucketSlotUUID},
			{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC})
		if qNew.NeverRecorded || qNew.OwnedByRecordedUUID || !qNew.GiantBucket {
			t.Fatalf("B6 write: unknown UUID must open giant bucket, got %+v", qNew)
		}
		if q40.BucketSig == qNew.BucketSig {
			t.Fatalf("recorded UUID and unknown UUID must never share BucketSig")
		}
	})

	t.Run("B11_two_customers_40_recs_each_never_share_BucketSig_or_rank_entry_both_orders", func(t *testing.T) {
		uuidA := "550e8400-e29b-41d4-a716-aaaaaaaaaaaa"
		uuidB := "550e8400-e29b-41d4-a716-bbbbbbbbbbbb"
		uuidNew := "550e8400-e29b-41d4-a716-cccccccccccc"

		for _, mode := range []struct {
			name       string
			isWrite    bool
			uuidUnsafe bool
		}{
			{"http_read_unsafe_uuid", false, true},
			{"gap_write_unsafe_uuid", true, false},
		} {
			for _, order := range []string{"A_then_B", "B_then_A"} {
				t.Run(mode.name+"/"+order, func(t *testing.T) {
					mocks := make([]*models.Mock, 80)
					for i := 0; i < 40; i++ {
						mocks[i] = makeTestRecMock(fmt.Sprintf("cust-A-%02d", i), recTS.Add(time.Duration(i)*time.Millisecond), map[string]string{
							"customer": uuidA,
							"day":      "2026-12-25",
						})
					}
					for i := 0; i < 40; i++ {
						mocks[40+i] = makeTestRecMock(fmt.Sprintf("cust-B-%02d", i), recTS.Add(time.Duration(40+i)*time.Millisecond), map[string]string{
							"customer": uuidB,
							"day":      "2026-12-25",
						})
					}
					db := newShapeBucketTestDB(mocks)
					db.outsideView = true
					idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
						Kind:             models.HTTP,
						Shape:            fmt.Sprintf("b11-%s-%s", mode.name, order),
						IsWrite:          mode.isWrite,
						UUIDUnsafeInView: mode.uuidUnsafe,
						Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
							for _, m := range mocks {
								if !visit(m) {
									return nil
								}
							}
							return nil
						},
						Extract: func(m *models.Mock) ShapeBucketExtracted {
							return ShapeBucketExtracted{
								AnswerHasData: true,
								LoginHash:     1,
								Slots: []ShapeBucketSlot{
									{FieldName: "customer", Value: m.Spec.Metadata["customer"], Class: ShapeBucketSlotUUID},
									{FieldName: "day", Value: m.Spec.Metadata["day"], Class: ShapeBucketSlotDate},
								},
							}
						},
					})
					if err != nil || !idx.Complete {
						t.Fatalf("build: err=%v complete=%v", err, idx.Complete)
					}

					liveA := []ShapeBucketSlot{
						{FieldName: "customer", Value: uuidA, Class: ShapeBucketSlotUUID},
						{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
					}
					liveB := []ShapeBucketSlot{
						{FieldName: "customer", Value: uuidB, Class: ShapeBucketSlotUUID},
						{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
					}
					liveNew := []ShapeBucketSlot{
						{FieldName: "customer", Value: uuidNew, Class: ShapeBucketSlotUUID},
						{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
					}
					opts := ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, LoginHash: 1}

					qA := idx.Query(liveA, opts)
					qB := idx.Query(liveB, opts)
					qNew := idx.Query(liveNew, opts)
					if !qA.GiantBucket || !qB.GiantBucket || !qNew.GiantBucket {
						t.Fatalf("all 3 must be giant buckets: A=%+v B=%+v New=%+v", qA, qB, qNew)
					}
					if !qA.OwnedByRecordedUUID || !qB.OwnedByRecordedUUID || qNew.OwnedByRecordedUUID {
						t.Fatalf("wrong OwnedByRecordedUUID: A=%v B=%v New=%v",
							qA.OwnedByRecordedUUID, qB.OwnedByRecordedUUID, qNew.OwnedByRecordedUUID)
					}
					if qA.BucketSig == qB.BucketSig || qA.BucketSig == qNew.BucketSig || qB.BucketSig == qNew.BucketSig {
						t.Fatalf("B11: A, B, and unknown UUID MUST have 3 distinct BucketSigs!")
					}

					claimFirst := func(q ShapeBucketQueryResult, live []ShapeBucketSlot) string {
						var gotName string
						won, _, cErr := idx.ClaimNextOrdered(ctx, q.BucketSig, live, opts, nil,
							func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
								gotName = name
								return ShapeBucketClaimWonKeepUnspent, nil
							})
						if cErr != nil || !won {
							t.Fatalf("ClaimNextOrdered failed: won=%v err=%v", won, cErr)
						}
						return gotName
					}

					var gotA, gotB string
					if order == "A_then_B" {
						gotA = claimFirst(qA, liveA)
						gotB = claimFirst(qB, liveB)
					} else {
						gotB = claimFirst(qB, liveB)
						gotA = claimFirst(qA, liveA)
					}
					if !strings.HasPrefix(gotA, "cust-A-") {
						t.Fatalf("Customer A got wrong customer's recording: %q", gotA)
					}
					if !strings.HasPrefix(gotB, "cust-B-") {
						t.Fatalf("Customer B got wrong customer's recording: %q", gotB)
					}
				})
			}
		}
	})
}

func TestShapeBucketIndex_1043_RefuseUnclearOnlyWithChangedDate(t *testing.T) {
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	hRec0, ok0 := CanonicalShapeBucketHash(ShapeBucketSlot{FieldName: "order_no", Value: "order-1001"})
	hRec1, ok1 := CanonicalShapeBucketHash(ShapeBucketSlot{FieldName: "order_no", Value: "order-1002"})
	if !ok0 || !ok1 {
		t.Fatalf("canonical hash failed")
	}
	day25 := utcDayEpoch(recTS)
	// Synthetic index mirroring a D1 build where slot 0 ("order_no") is
	// VerdictUnclear (posUnsafe=true, posUnclearRefusable=true) and slot 1 is
	// a calendar date ("2026-12-25").
	hashes := []uint64{hRec0, hRec1}
	recIdxs := []uint32{0, 1}
	sortParallelHashRecs(hashes, recIdxs)
	idx := &ShapeBucketIndex{
		Complete:            true,
		AllAnswersHaveData:  true,
		NumSlots:            2,
		NumRecs:             2,
		baseUnixSec:         recTS.Unix(),
		nameSlab:            "m-0m-1",
		recs:                []ShapeBucketRecMeta{{NameOff: 0, NameLen: 3, PauseIdx: 0}, {NameOff: 3, NameLen: 3, PauseIdx: 0}},
		posUnsafe:           []bool{true, true},
		posUnclearRefusable: []bool{true, false},
		posIsDate:           []bool{false, true},
		posIndexes:          []shapeBucketPosIndex{{hashes: hashes, recIdxs: recIdxs}, {}},
		datePosOrdinals:     []int{-1, 0},
		dateSlots: [][]ShapeBucketParsedDate{{
			{Kind: shapeDateKindDay, DayEpoch: day25},
			{Kind: shapeDateKindDay, DayEpoch: day25},
		}},
		dateDayIndexes: []shapeBucketDateDayIndex{{
			dayEpochs: []int32{day25, day25},
			recIdxs:   []uint32{0, 1},
		}},
		dateHasRaw: []bool{false},
	}

	liveSameDate := []ShapeBucketSlot{
		{FieldName: "order_no", Value: "order-9999"},
		{FieldName: "day", Value: "2026-12-25", Class: ShapeBucketSlotDate},
	}
	liveChangedDate := []ShapeBucketSlot{
		{FieldName: "order_no", Value: "order-9999"},
		{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
	}

	// 1. Default (RefuseUnclearOff): NEVER refuses unclear value, with or without date change.
	if q := idx.Query(liveChangedDate, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC}); q.NeverRecorded || len(q.Candidates) != 2 {
		t.Fatalf("Off mode must never refuse unclear value: got %+v", q)
	}

	// 2. RefuseUnclearOnlyWithChangedDate:
	//    - Equal date -> does NOT refuse (serves/narrows as today).
	//    - Changed date -> NeverRecorded=true in O(1) (0 loads).
	qSame := idx.Query(liveSameDate, ShapeBucketQueryOpts{
		Now:           nowTS,
		AppZone:       time.UTC,
		RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate,
	})
	if qSame.NeverRecorded || len(qSame.Candidates) != 2 {
		t.Fatalf("OnlyWithChangedDate with EQUAL date must not refuse: got %+v", qSame)
	}
	qChg := idx.Query(liveChangedDate, ShapeBucketQueryOpts{
		Now:           nowTS,
		AppZone:       time.UTC,
		RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate,
	})
	if !qChg.NeverRecorded || qChg.Status != ShapeBucketQueryNeverRecorded {
		t.Fatalf("OnlyWithChangedDate with CHANGED date must return NeverRecorded: got %+v", qChg)
	}

	// 3. RefuseUnclearAlways: refuses even when date is equal.
	qAlways := idx.Query(liveSameDate, ShapeBucketQueryOpts{
		Now:           nowTS,
		AppZone:       time.UTC,
		RefuseUnclear: ShapeBucketRefuseUnclearAlways,
	})
	if !qAlways.NeverRecorded || qAlways.Status != ShapeBucketQueryNeverRecorded {
		t.Fatalf("Always mode with equal date must return NeverRecorded: got %+v", qAlways)
	}
}

func TestShapeBucketIndex_R1a_B1_PauseTierBeatsEqualDateTieBreak(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	type recSpec struct {
		name  string
		pause int
		day   string
	}
	orders := []struct {
		label string
		recs  []recSpec
	}{
		{
			label: "earlier_equal_first",
			recs: []recSpec{
				{name: "earlier-equal", pause: 0, day: "2026-12-28"},
				{name: "present-shifted", pause: 1, day: "2026-12-27"},
			},
		},
		{
			label: "present_shifted_first",
			recs: []recSpec{
				{name: "present-shifted", pause: 1, day: "2026-12-27"},
				{name: "earlier-equal", pause: 0, day: "2026-12-28"},
			},
		},
	}

	for _, tc := range orders {
		t.Run(tc.label, func(t *testing.T) {
			sched := models.NewWindowSchedule([]models.TestWindow{
				{TestCase: "tc-1", Start: recTS.Add(5 * time.Minute), End: recTS.Add(6 * time.Minute)},
			})
			mocks := make([]*models.Mock, len(tc.recs))
			dayByName := make(map[string]string, len(tc.recs))
			for i, r := range tc.recs {
				ts := recTS
				if r.pause == 1 {
					ts = recTS.Add(7 * time.Minute)
				}
				mocks[i] = &models.Mock{
					Name: r.name,
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: ts},
				}
				dayByName[r.name] = r.day
			}
			db := newShapeBucketTestDB(mocks)
			db.hasPause = true
			db.sched = sched
			db.curPause = 1
			cfg := ShapeBucketConfig{
				Kind:    models.HTTP,
				Shape:   "b1-pause-beats-equal-" + tc.label,
				ViewTag: "open-read",
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						if !visit(m) {
							return nil
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) ShapeBucketExtracted {
					return ShapeBucketExtracted{
						AnswerHasData: true,
						Slots: []ShapeBucketSlot{
							{FieldName: "acct", Value: "acct-1"},
							{FieldName: "day", Value: dayByName[m.Name], Class: ShapeBucketSlotDate},
						},
					}
				},
			}
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx.Complete)
			}
			q := idx.Query([]ShapeBucketSlot{
				{FieldName: "acct", Value: "acct-1"},
				{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
			}, ShapeBucketQueryOpts{
				Now:         nowTS,
				AppZone:     time.UTC,
				CurPause:    1,
				HasCurPause: true,
			})
			if q.Status != ShapeBucketQueryMatched || len(q.Candidates) != 2 {
				t.Fatalf("want 2 matched candidates, got %+v", q)
			}
			if got := idx.RecName(q.Candidates[0]); got != "present-shifted" {
				t.Fatalf("present-pause clock-shifted rec must beat earlier-pause equal-date rec: got first=%q (second=%q)",
					got, idx.RecName(q.Candidates[1]))
			}
		})
	}
}

func TestShapeBucketIndex_R1a_B2_RefuseUnclearNeverRefusesAppMintedAndEmptyPosIndex(t *testing.T) {
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	day25 := utcDayEpoch(recTS)

	h0, _ := CanonicalShapeBucketHash(ShapeBucketSlot{FieldName: "ref", Value: "order-1001"})
	h1, _ := CanonicalShapeBucketHash(ShapeBucketSlot{FieldName: "ref", Value: "order-1002"})
	hashes := []uint64{h0, h1}
	recIdxs := []uint32{0, 1}
	if hashes[0] > hashes[1] {
		hashes[0], hashes[1] = hashes[1], hashes[0]
		recIdxs[0], recIdxs[1] = recIdxs[1], recIdxs[0]
	}

	idx := &ShapeBucketIndex{
		Complete:            true,
		NumRecs:             2,
		NumSlots:            2,
		baseUnixSec:         recTS.Unix(),
		recs:                []ShapeBucketRecMeta{{NameOff: 0, NameLen: 2, PauseIdx: -1}, {NameOff: 2, NameLen: 2, PauseIdx: -1}},
		nameSlab:            "r0r1",
		posUnsafe:           []bool{true, false},
		posIsDate:           []bool{false, true},
		posUnclearRefusable: []bool{true, false},
		posIndexes:          []shapeBucketPosIndex{{hashes: hashes, recIdxs: recIdxs}, {}},
		datePosOrdinals:     []int{-1, 0},
		dateSlots: [][]ShapeBucketParsedDate{{
			{Kind: shapeDateKindDay, FormatTag: shapeDateFmtISODash, TZOffsetM: shapeDateTZNaive, DayEpoch: day25},
			{Kind: shapeDateKindDay, FormatTag: shapeDateFmtISODash, TZOffsetM: shapeDateTZNaive, DayEpoch: day25},
		}},
		dateDayIndexes: []shapeBucketDateDayIndex{{
			dayEpochs: []int32{day25, day25},
			recIdxs:   []uint32{0, 1},
		}},
		dateHasRaw: []bool{false},
	}

	appMintedVals := []struct {
		name string
		val  string
	}{
		{"uuid", "f47ac10b-58cc-4372-a567-0e02b2c3d479"},
		{"prefixed_uuid", "sess:f47ac10b-58cc-4372-a567-0e02b2c3d479"},
		{"ulid", "01JFA3K4M5N6P7Q8R9S0T1V2W3"},
		{"hex32", "9f86d081884c7d659a2feaa0c55ad015"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NSJ9.signaturepart"},
		{"rfc3339_ts", "2026-12-27T10:00:00Z"},
		{"epoch_ms", "1798365600000"},
	}

	for _, mode := range []ShapeBucketRefuseUnclearMode{
		ShapeBucketRefuseUnclearAlways,
		ShapeBucketRefuseUnclearOnlyWithChangedDate,
	} {
		for _, tc := range appMintedVals {
			live := []ShapeBucketSlot{
				{FieldName: "ref", Value: tc.val},
				{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
			}
			q := idx.Query(live, ShapeBucketQueryOpts{
				Now:           nowTS,
				AppZone:       time.UTC,
				RefuseUnclear: mode,
			})
			if q.NeverRecorded {
				t.Fatalf("mode=%d live %s (%q) is AppMinted and must NEVER be refused: got %+v", mode, tc.name, tc.val, q)
			}
		}
	}

	// R1b B2: if posIndexes[p] is empty/dropped on a posUnclearRefusable slot,
	// Query MUST NOT return a false NeverRecorded even on a changed unclear value.
	idxEmpty := &ShapeBucketIndex{
		Complete:            true,
		NumRecs:             2,
		NumSlots:            2,
		baseUnixSec:         recTS.Unix(),
		recs:                idx.recs,
		nameSlab:            idx.nameSlab,
		posUnsafe:           idx.posUnsafe,
		posIsDate:           idx.posIsDate,
		posUnclearRefusable: idx.posUnclearRefusable,
		posIndexes:          []shapeBucketPosIndex{{}, {}},
		datePosOrdinals:     idx.datePosOrdinals,
		dateSlots:           idx.dateSlots,
		dateDayIndexes:      idx.dateDayIndexes,
		dateHasRaw:          idx.dateHasRaw,
	}
	qEmpty := idxEmpty.Query([]ShapeBucketSlot{
		{FieldName: "ref", Value: "order-9999"},
		{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
	}, ShapeBucketQueryOpts{
		Now:           nowTS,
		AppZone:       time.UTC,
		RefuseUnclear: ShapeBucketRefuseUnclearAlways,
	})
	if qEmpty.NeverRecorded || len(qEmpty.Candidates) != 2 {
		t.Fatalf("empty posIndexes on posUnclearRefusable must never refuse: got %+v", qEmpty)
	}
}

func TestShapeBucketIndex_R1a_B3_PreferUUIDPreservesUndecidedAndIgnoresNullOrPlain(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	uuidA := "11111111-1111-4111-8111-111111111111"
	uuidB := "22222222-2222-4222-8222-222222222222"

	// B3a: undecidedRecs must NEVER be dropped on posPreferUUID hit (both with
	// and without a safe non-UUID range).
	for _, withSafeCol := range []bool{false, true} {
		label := "no_safe_col"
		if withSafeCol {
			label = "with_safe_col"
		}
		t.Run("B3a_preserves_undecided_"+label, func(t *testing.T) {
			mocks := []*models.Mock{
				{Name: "rec-a", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: recTS}},
				{Name: "rec-b", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: recTS}},
				{Name: "rec-undecided", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: recTS}},
			}
			db := newShapeBucketTestDB(mocks)
			cfg := ShapeBucketConfig{
				Kind:    models.PostgresV3,
				Shape:   "b3a-undecided-" + label,
				ViewTag: "gap-write",
				IsWrite: true,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						if !visit(m) {
							return nil
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) ShapeBucketExtracted {
					if m.Name == "rec-undecided" {
						return ShapeBucketExtracted{Undecided: true}
					}
					u := uuidA
					if m.Name == "rec-b" {
						u = uuidB
					}
					slots := []ShapeBucketSlot{{FieldName: "id", Value: u, Class: ShapeBucketSlotUUID}}
					if withSafeCol {
						slots = append(slots, ShapeBucketSlot{FieldName: "env", Value: "prod"})
					}
					return ShapeBucketExtracted{Slots: slots}
				},
			}
			idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
			if err != nil || !idx.Complete {
				t.Fatalf("build err=%v complete=%v", err, idx.Complete)
			}
			live := []ShapeBucketSlot{{FieldName: "id", Value: uuidA, Class: ShapeBucketSlotUUID}}
			if withSafeCol {
				live = append(live, ShapeBucketSlot{FieldName: "env", Value: "prod"})
			}
			q := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC})
			if !q.OwnedByRecordedUUID || q.Status != ShapeBucketQueryMatched {
				t.Fatalf("want OwnedByRecordedUUID matched, got %+v", q)
			}
			seenA, seenUndecided := false, false
			for _, ri := range q.Candidates {
				switch idx.RecName(ri) {
				case "rec-a":
					seenA = true
				case "rec-undecided":
					seenUndecided = true
				case "rec-b":
					t.Fatalf("rec-b (other customer UUID) must not appear when uuidA matched")
				}
			}
			if !seenA || !seenUndecided {
				t.Fatalf("must include both rec-a (%v) and rec-undecided (%v), got %+v", seenA, seenUndecided, q.Candidates)
			}
		})
	}

	// B3b: NULL / empty / plain-text live values on a posPreferUUID column must
	// NEVER set OwnedByRecordedUUID=true or lock out other recordings.
	t.Run("B3b_null_empty_plain_do_not_trigger_prefer_uuid", func(t *testing.T) {
		mocks := []*models.Mock{
			{Name: "rec-uuid", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: recTS}},
			{Name: "rec-null", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: recTS}},
			{Name: "rec-plain", Kind: models.PostgresV3, Spec: models.MockSpec{ReqTimestampMock: recTS}},
		}
		db := newShapeBucketTestDB(mocks)
		cfg := ShapeBucketConfig{
			Kind:    models.PostgresV3,
			Shape:   "b3b-mixed-uuid-null",
			ViewTag: "gap-write",
			IsWrite: true,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				switch m.Name {
				case "rec-uuid":
					return ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "id", Value: uuidA, Class: ShapeBucketSlotUUID}}}
				case "rec-null":
					return ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "id", IsNullOrAbsent: true}}}
				default:
					return ShapeBucketExtracted{Slots: []ShapeBucketSlot{{FieldName: "id", Value: "alice"}}}
				}
			},
		}
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
		if err != nil || !idx.Complete {
			t.Fatalf("build err=%v complete=%v", err, idx.Complete)
		}
		for _, probe := range []struct {
			label string
			slot  ShapeBucketSlot
		}{
			{"null", ShapeBucketSlot{FieldName: "id", IsNullOrAbsent: true}},
			{"empty", ShapeBucketSlot{FieldName: "id", Value: ""}},
			{"plain", ShapeBucketSlot{FieldName: "id", Value: "alice"}},
		} {
			q := idx.Query([]ShapeBucketSlot{probe.slot}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC})
			if q.OwnedByRecordedUUID {
				t.Fatalf("%s live value must NOT set OwnedByRecordedUUID=true: %+v", probe.label, q)
			}
			if len(q.Candidates) != 3 {
				t.Fatalf("%s live value must not lock out other rows, got %d cands", probe.label, len(q.Candidates))
			}
		}
	})
}

func TestShapeBucketIndex_R1a_B4_AllRecsConsistentWithSafeColOnSharedJudgeDates(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	for _, n := range []int{5, 64} {
		for _, withSafeCol := range []bool{false, true} {
			label := fmt.Sprintf("n=%d_safeCol=%v", n, withSafeCol)
			t.Run(label, func(t *testing.T) {
				mocks := make([]*models.Mock, n)
				for i := 0; i < n; i++ {
					mocks[i] = &models.Mock{
						Name: fmt.Sprintf("ev-%03d", i),
						Kind: models.PostgresV3,
						Spec: models.MockSpec{ReqTimestampMock: recTS},
					}
				}
				db := newShapeBucketTestDB(mocks)
				cfg := ShapeBucketConfig{
					Kind:    models.PostgresV3,
					Shape:   "b4-allrecs-" + label,
					ViewTag: "gap-write",
					IsWrite: true,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeBucketExtracted {
						var idxNum int
						_, _ = fmt.Sscanf(m.Name, "ev-%03d", &idxNum)
						slots := []ShapeBucketSlot{
							{FieldName: "id", Value: fmt.Sprintf("11111111-1111-4111-8111-%012d", idxNum+1), Class: ShapeBucketSlotUUID},
							{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
						}
						if withSafeCol {
							slots = append(slots, ShapeBucketSlot{FieldName: "env", Value: "prod"})
						}
						return ShapeBucketExtracted{Slots: slots}
					},
				}
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, cfg)
				if err != nil || !idx.Complete {
					t.Fatalf("build err=%v complete=%v", err, idx.Complete)
				}
				live := []ShapeBucketSlot{
					{FieldName: "id", Value: "99999999-9999-4999-8999-999999999999", Class: ShapeBucketSlotUUID},
					{FieldName: "day", Value: "2019-03-04", Class: ShapeBucketSlotDate},
				}
				if withSafeCol {
					live = append(live, ShapeBucketSlot{FieldName: "env", Value: "prod"})
				}
				// Known-different date via shared judge -> MUST return NeverRecorded
				// regardless of whether an unrelated safe column exists.
				qKnown := idx.Query(live, ShapeBucketQueryOpts{
					Now:     nowTS,
					AppZone: time.UTC,
					BaseDynamicOpts: dynamicval.Options{
						IsKnownValue: func(v string) bool { return v == "2019-03-04" },
					},
				})
				if !qKnown.NeverRecorded || qKnown.Status != ShapeBucketQueryNeverRecorded {
					t.Fatalf("%s: known-different 2019-03-04 must return NeverRecorded, got %+v", label, qKnown)
				}
				// Without IsKnownValue -> VerdictUnclear, NEVER refused in either shape.
				qUnclear := idx.Query(live, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC})
				if qUnclear.NeverRecorded || qUnclear.Status != ShapeBucketQueryMatched {
					t.Fatalf("%s: VerdictUnclear date must stay Matched (never refused), got %+v", label, qUnclear)
				}
			})
		}
	}
}

func TestShapeBucketIndex_Push3Join_CrossClassAndBuildUnclearAndAllAnswersEqual(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("D1_cross_class_pairs_never_falsely_refuse", func(t *testing.T) {
		cases := []struct {
			name    string
			field   string
			recVal  string
			liveVal string
		}{
			{"number_vs_word", "code", "1234", "cafe"},
			{"word_vs_email", "user", "alice", "bob@example.com"},
			{"number_vs_order", "order_id", "1001", "order-1002"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mocks := []*models.Mock{
					{Name: "r0", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: recTS}},
					{Name: "r1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: recTS}},
				}
				db := newShapeBucketTestDB(mocks)
				idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
					Kind:  models.HTTP,
					Shape: "join-cross-class-" + tc.name,
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								return nil
							}
						}
						return nil
					},
					Extract: func(_ *models.Mock) ShapeBucketExtracted {
						return ShapeBucketExtracted{
							AnswerHasData: true,
							Slots: []ShapeBucketSlot{
								{FieldName: tc.field, Value: tc.recVal},
							},
						}
					},
				})
				if err != nil || !idx.Complete {
					t.Fatalf("build err=%v complete=%v", err, idx.Complete)
				}
				q := idx.Query([]ShapeBucketSlot{{FieldName: tc.field, Value: tc.liveVal}}, ShapeBucketQueryOpts{Now: nowTS})
				if q.NeverRecorded {
					t.Fatalf("%s (%q vs %q) must NEVER return NeverRecorded on cross-class pair: %+v", tc.name, tc.recVal, tc.liveVal, q)
				}
			})
		}
	})

	t.Run("build_populates_posUnclearRefusable_and_AllAnswersEqual", func(t *testing.T) {
		mocks := []*models.Mock{
			{Name: "u0", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: recTS}},
			{Name: "u1", Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: recTS}},
		}
		db := newShapeBucketTestDB(mocks)
		idx, _, err := GetOrBuildShapeBucketIndex(ctx, db, ShapeBucketConfig{
			Kind:  models.HTTP,
			Shape: "join-unclear-and-equal-answers",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				val := "order-1001"
				if m.Name == "u1" {
					val = "order-1002"
				}
				return ShapeBucketExtracted{
					AnswerHasData: true,
					AnswerHash:    0xdeadbeef0001,
					Slots: []ShapeBucketSlot{
						{FieldName: "order_no", Value: val},
						{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
					},
				}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build err=%v complete=%v", err, idx.Complete)
		}
		if !idx.AllAnswersEqual {
			t.Fatalf("expected AllAnswersEqual=true when all AnswerHash values match")
		}
		// Default Off: does not refuse unclear order-9999.
		qOff := idx.Query([]ShapeBucketSlot{
			{FieldName: "order_no", Value: "order-9999"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC})
		if qOff.NeverRecorded || !qOff.AllAnswersEqual {
			t.Fatalf("Off mode must not refuse unclear and must report AllAnswersEqual=true: %+v", qOff)
		}
		// Opt-in OnlyWithChangedDate: same day stays matched, changed day refuses!
		qSame := idx.Query([]ShapeBucketSlot{
			{FieldName: "order_no", Value: "order-9999"},
			{FieldName: "day", Value: "2026-12-27", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate})
		if qSame.NeverRecorded {
			t.Fatalf("OnlyWithChangedDate on same day must not refuse: %+v", qSame)
		}
		qChg := idx.Query([]ShapeBucketSlot{
			{FieldName: "order_no", Value: "order-9999"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate})
		if !qChg.NeverRecorded || qChg.Status != ShapeBucketQueryNeverRecorded {
			t.Fatalf("OnlyWithChangedDate on changed day must refuse built posUnclearRefusable slot: %+v", qChg)
		}
		// Live AppMinted UUID on that unclear slot must STILL never refuse.
		qUUID := idx.Query([]ShapeBucketSlot{
			{FieldName: "order_no", Value: "f47ac10b-58cc-4372-a567-0e02b2c3d479"},
			{FieldName: "day", Value: "2026-12-28", Class: ShapeBucketSlotDate},
		}, ShapeBucketQueryOpts{Now: nowTS, AppZone: time.UTC, RefuseUnclear: ShapeBucketRefuseUnclearOnlyWithChangedDate})
		if qUUID.NeverRecorded {
			t.Fatalf("live AppMinted UUID must never be refused under RefuseUnclear: %+v", qUUID)
		}
	})
}
