package integrations

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func allSixteenOutsideAnswerKinds() []OutsideAnswerKind {
	return []OutsideAnswerKind{
		OutsideAnswerKindHTTP,
		OutsideAnswerKindHTTP2,
		OutsideAnswerKindGRPC,
		OutsideAnswerKindMongo,
		OutsideAnswerKindMemcached,
		OutsideAnswerKindCouchbase,
		OutsideAnswerKindZooKeeper,
		OutsideAnswerKindAerospike,
		OutsideAnswerKindKafka,
		OutsideAnswerKindSQS,
		OutsideAnswerKindPulsar,
		OutsideAnswerKindRedis,
		OutsideAnswerKindMySQL,
		OutsideAnswerKindPostgres,
		OutsideAnswerKindSQLServer,
		OutsideAnswerKindGeneric,
	}
}

func makeKindDataMock(name string, at time.Time, payload string) *models.Mock {
	return makeGenericMock(name, at, payload)
}

func TestOutsideChangedCall_FitsAcrossAll16Kinds(t *testing.T) {
	kinds := allSixteenOutsideAnswerKinds()
	if len(kinds) != 16 {
		t.Fatalf("expected 16 OutsideAnswerKind values, got %d", len(kinds))
	}

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})

	streamAll := func(cands []*models.Mock) func(add func(*models.Mock)) error {
		return func(add func(*models.Mock)) error {
			for _, m := range cands {
				add(m)
			}
			return nil
		}
	}

	for _, kind := range kinds {
		kind := kind
		t.Run(string(kind), func(t *testing.T) {
			shape := string(kind) + ":write:/jobs"
			timeDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
			markedDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}}

			t.Run("open_test_never_serves_non_fitting_recording", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				mFitUsed := makeKindDataMock("p1-fit-used", base.Add(17*time.Second), `{"row":"row-1"}`)
				mNonFit := makeKindDataMock("p1-nonfit-unused", base.Add(18*time.Second), `{"row":"row-2"}`)
				mLaterFit := makeKindDataMock("p2-fit-later", base.Add(33*time.Second), `{"row":"row-3"}`)
				db.markUsed(mFitUsed.Name)
				cohort := []*models.Mock{mFitUsed, mNonFit, mLaterFit}

				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-refuse",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m != mNonFit },
				}
				dec := DecideInOpenTestOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseRefuse {
					t.Fatalf("open test slice: non-fitting recording must be refused, got %+v", dec)
				}
				decS, err := DecideInOpenTestOutsideChangedCallStream(db, req, streamAll(cohort))
				if err != nil || decS.Action != OutsidePauseRefuse {
					t.Fatalf("open test stream: non-fitting recording must be refused, got %+v err=%v", decS, err)
				}
			})

			t.Run("open_test_serves_fitting_past_earlier_non_fitting", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				mNonFitFirst := makeKindDataMock("p1-nonfit-first", base.Add(17*time.Second), `{"row":"other"}`)
				mFitSecond := makeKindDataMock("p1-fit-second", base.Add(18*time.Second), `{"row":"mine"}`)
				cohort := []*models.Mock{mNonFitFirst, mFitSecond}

				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-fit",
					AnswerKind: kind,
					Diffs:      markedDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mFitSecond },
				}
				dec := DecideInOpenTestOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseServe || dec.Mock != mFitSecond {
					t.Fatalf("open test slice: want Serve(p1-fit-second), got %+v", dec)
				}
				decS, err := DecideInOpenTestOutsideChangedCallStream(db, req, streamAll(cohort))
				if err != nil || decS.Action != OutsidePauseServe || decS.Mock != mFitSecond {
					t.Fatalf("open test stream: want Serve(p1-fit-second), got %+v err=%v", decS, err)
				}
			})

			t.Run("open_test_no_data_shape_fits_and_mixed_used_fit_vs_unused_nonfit", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				hb1 := makeKindDataMock("hb-1", base.Add(17*time.Second), `{"ok":true}`)
				hb2 := makeKindDataMock("hb-2", base.Add(18*time.Second), `{"ok":true}`)
				db.markUsed(hb1.Name)
				db.markUsed(hb2.Name)
				cohort := []*models.Mock{hb1, hb2}

				reqDiff := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-hb",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(*models.Mock) bool { return false },
				}
				if dec := DecideInOpenTestOutsideChangedCall(db, reqDiff, cohort); dec.Action != OutsidePauseRefuse {
					t.Fatalf("open test no-data with zero fits: want Refuse, got %+v", dec)
				}
				reqFit := reqDiff
				reqFit.Fits = func(*models.Mock) bool { return true }
				if dec := DecideInOpenTestOutsideChangedCall(db, reqFit, cohort); dec.Action != OutsidePauseAsToday {
					t.Fatalf("open test no-data with all fitting used hb: want AsToday, got %+v", dec)
				}

				// Mixed status-only shape inside an open test (e.g., two workers
				// sharing one URL with {"ok":true}): hbUsedFit is USED and fits,
				// while hbUnusedNonFit is UNUSED and does NOT fit -> returns
				// OutsidePauseAsToday with Mock explicitly pointing at hbUsedFit
				// so the heartbeat stays answered and hbUnusedNonFit is never served.
				dbMixed := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				hbUsedFit := makeKindDataMock("hb-used-fit", base.Add(17*time.Second), `{"ok":true}`)
				hbUnusedNonFit := makeKindDataMock("hb-unused-nonfit", base.Add(18*time.Second), `{"ok":true}`)
				dbMixed.markUsed(hbUsedFit.Name)
				reqMixed := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":open-hb-mixed",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == hbUsedFit },
				}
				if dec := DecideInOpenTestOutsideChangedCall(dbMixed, reqMixed, []*models.Mock{hbUsedFit, hbUnusedNonFit}); dec.Action != OutsidePauseAsToday || dec.Mock != hbUsedFit {
					t.Fatalf("open test mixed no-data (used fit + unused non-fit): want AsToday(hb-used-fit), got %+v", dec)
				}

				// Mixed status-only shape with fitting recording unused in an
				// earlier pause -> AsToday pointing at that earlier fitting mock.
				dbMixedEarlier := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				hbEarlierFit := makeKindDataMock("hb-earlier-fit", base.Add(2*time.Second), `{"ok":true}`)
				reqMixedEarlier := reqMixed
				reqMixedEarlier.ShapeKey = shape + ":open-hb-mixed-earlier"
				reqMixedEarlier.Fits = func(m *models.Mock) bool { return m == hbEarlierFit }
				if dec := DecideInOpenTestOutsideChangedCall(dbMixedEarlier, reqMixedEarlier, []*models.Mock{hbEarlierFit, hbUnusedNonFit}); dec.Action != OutsidePauseAsToday || dec.Mock != hbEarlierFit {
					t.Fatalf("open test mixed no-data (earlier fit + unused non-fit): want AsToday(hb-earlier-fit), got %+v", dec)
				}

				// Mixed status-only shape with fitting recording only in a later
				// pause -> AsToday pointing at that fitting mock (never non-fit).
				dbMixedLater := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				hbLaterFit := makeKindDataMock("hb-later-fit", base.Add(33*time.Second), `{"ok":true}`)
				reqMixedLater := reqMixed
				reqMixedLater.ShapeKey = shape + ":open-hb-mixed-later"
				reqMixedLater.Fits = func(m *models.Mock) bool { return m == hbLaterFit }
				if dec := DecideInOpenTestOutsideChangedCall(dbMixedLater, reqMixedLater, []*models.Mock{hbUnusedNonFit, hbLaterFit}); dec.Action != OutsidePauseAsToday || dec.Mock != hbLaterFit {
					t.Fatalf("open test mixed no-data (later fit + unused non-fit): want AsToday(hb-later-fit), got %+v", dec)
				}

				// Mixed status-only shape with an unused fitting recording in present
				// pause -> serves that fitting recording directly.
				dbMixedServe := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				hbUnusedFit := makeKindDataMock("hb-unused-fit", base.Add(17*time.Second), `{"ok":true}`)
				reqMixedServe := reqMixed
				reqMixedServe.ShapeKey = shape + ":open-hb-mixed-serve"
				reqMixedServe.Fits = func(m *models.Mock) bool { return m == hbUnusedFit }
				if dec := DecideInOpenTestOutsideChangedCall(dbMixedServe, reqMixedServe, []*models.Mock{hbUnusedNonFit, hbUnusedFit}); dec.Action != OutsidePauseServe || dec.Mock != hbUnusedFit {
					t.Fatalf("open test mixed no-data (unused fit + unused non-fit): want Serve(hb-unused-fit), got %+v", dec)
				}
			})

			t.Run("between_tests_marked_only_mixed_fits_orders_without_earlier_tickoff", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
				mP0 := makeKindDataMock("mk-p0", base.Add(2*time.Second), `{"row":"p0"}`)
				mP1NonFit := makeKindDataMock("mk-p1-nonfit", base.Add(17*time.Second), `{"row":"p1-other"}`)
				mP1Fit := makeKindDataMock("mk-p1-fit", base.Add(18*time.Second), `{"row":"p1-mine"}`)
				cohort := []*models.Mock{mP0, mP1NonFit, mP1Fit}
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":gap-marked-mixed",
					AnswerKind: kind,
					Diffs:      markedDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mP1Fit },
				}
				d1 := DecideOutsideChangedCall(db, req, cohort)
				if d1.Action != OutsidePauseServe || d1.Mock != mP1Fit {
					t.Fatalf("marked mixed call 1: want Serve(mk-p1-fit), got %+v", d1)
				}
				db.markUsed(mP1Fit.Name)
				// Present pause still has mk-p1-nonfit; marked-only call must serve
				// mk-p1-nonfit directly without ticking off earlier mk-p0.
				d2 := DecideOutsideChangedCall(db, req, cohort)
				if d2.Action != OutsidePauseServe || d2.Mock != mP1NonFit || d2.TickedOff != "" {
					t.Fatalf("marked mixed call 2: want Serve(mk-p1-nonfit) without tick-off, got %+v", d2)
				}
				if IsTickedOffForChangedOutsideCalls(db, nil, mP0.Name) {
					t.Fatalf("marked mixed call must not tick off earlier %s", mP0.Name)
				}
			})

			t.Run("between_tests_no_data_status_only_always_as_today", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
				s1 := makeKindDataMock("st-1", base.Add(2*time.Second), `{"ok":true}`)
				s2 := makeKindDataMock("st-2", base.Add(18*time.Second), `{"ok":true}`)
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":gap-status-only",
					AnswerKind: kind,
					Diffs:      []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(*models.Mock) bool { return false },
				}
				if dec := DecideOutsideChangedCall(db, req, []*models.Mock{s1, s2}); dec.Action != OutsidePauseAsToday {
					t.Fatalf("between tests status-only with Fits=false: want AsToday (Rule 4), got %+v", dec)
				}
			})

			t.Run("between_tests_present_pause_unused_fit_first_then_different_rule2", func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
				mP0NonFit := makeKindDataMock("p0-nonfit", base.Add(2*time.Second), `{"row":"p0"}`)
				mP1NonFit := makeKindDataMock("p1-nonfit", base.Add(17*time.Second), `{"row":"p1-other"}`)
				mP1Fit := makeKindDataMock("p1-fit", base.Add(18*time.Second), `{"row":"p1-mine"}`)
				mP2Fit := makeKindDataMock("p2-fit", base.Add(33*time.Second), `{"row":"p2-mine"}`)
				cohort := []*models.Mock{mP0NonFit, mP1NonFit, mP1Fit, mP2Fit}

				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":gap-fit",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(m *models.Mock) bool { return m == mP1Fit || m == mP2Fit },
				}
				// Call 1: unused fit stands in present pause (p1-fit); earlier
				// non-fitting p0-nonfit must not block p1-fit, and p1-fit wins
				// ahead of earlier-timestamp p1-nonfit.
				dec1 := DecideOutsideChangedCall(db, req, cohort)
				if dec1.Action != OutsidePauseServe || dec1.Mock != mP1Fit {
					t.Fatalf("gap call 1: want Serve(p1-fit), got %+v", dec1)
				}
				db.markUsed(mP1Fit.Name)

				// Call 2: no unused fit left in present pause -> treated as
				// Different over the full shape: Rule 3 ticks off earlier unused
				// p0-nonfit and refuses.
				dec2 := DecideOutsideChangedCall(db, req, cohort)
				if dec2.Action != OutsidePauseRefuse || dec2.Reason != OutsidePauseRefuseEarlierUnused || dec2.TickedOff != mP0NonFit.Name {
					t.Fatalf("gap call 2: want Refuse(EarlierUnused, p0-nonfit), got %+v", dec2)
				}

				// Call 3: earlier pause drained, p1-nonfit is unused in present
				// pause -> Rule 2 serves p1-nonfit (matching released behavior
				// for changed plain values / unmarked fields in present pause).
				dec3 := DecideOutsideChangedCall(db, req, cohort)
				if dec3.Action != OutsidePauseServe || dec3.Mock != mP1NonFit {
					t.Fatalf("gap call 3 slice: want Serve(p1-nonfit) via Rule 2, got %+v", dec3)
				}
				db.markUsed(mP1NonFit.Name)

				// Call 4 (slice & stream): present pause exhausted while p2-fit
				// remains in future Pause 2 -> MUST refuse, never steal p2-fit.
				dec4 := DecideOutsideChangedCall(db, req, cohort)
				if dec4.Action != OutsidePauseRefuse || dec4.Reason != OutsidePauseRefuseNoPresentPause {
					t.Fatalf("gap call 4 slice: want Refuse(NoPresentPause), got %+v", dec4)
				}
				dec4S, err := DecideOutsideChangedCallStream(db, req, streamAll(cohort))
				if err != nil || dec4S.Action != OutsidePauseRefuse || dec4S.Reason != OutsidePauseRefuseNoPresentPause {
					t.Fatalf("gap call 4 stream: want Refuse(NoPresentPause), got %+v err=%v", dec4S, err)
				}
			})

			t.Run("between_tests_no_schedule_serves_unused_then_refuses_all_used", func(t *testing.T) {
				db := newStubOutsideWriteDB(nil, 0, true, true)
				m1 := makeKindDataMock("ns-1", base.Add(2*time.Second), `{"row":"1"}`)
				m2 := makeKindDataMock("ns-2", base.Add(3*time.Second), `{"row":"2"}`)
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":nosched",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
					Fits:       func(*models.Mock) bool { return false },
				}
				dec1 := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2})
				if dec1.Action != OutsidePauseServe || dec1.Mock != m1 {
					t.Fatalf("no-schedule call 1: want Serve(ns-1), got %+v", dec1)
				}
				db.markUsed(m1.Name)
				dec2 := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2})
				if dec2.Action != OutsidePauseServe || dec2.Mock != m2 {
					t.Fatalf("no-schedule call 2: want Serve(ns-2), got %+v", dec2)
				}
				db.markUsed(m2.Name)
				dec3 := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2})
				if dec3.Action != OutsidePauseRefuse || dec3.Reason != OutsidePauseRefuseAllUsed {
					t.Fatalf("no-schedule all used: want Refuse(AllUsed), got %+v", dec3)
				}
			})

			t.Run("missing_fits_multi_recording_returns_fallback_released", func(t *testing.T) {
				m0 := makeKindDataMock("nil-p0", base.Add(2*time.Second), `{"row":"0"}`)
				m1 := makeKindDataMock("nil-p1", base.Add(18*time.Second), `{"row":"1"}`)
				cohort := []*models.Mock{m0, m1}

				dbGap := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
				reqNil := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:   shape + ":nil-fits",
					AnswerKind: kind,
					Diffs:      timeDiff,
					MockOf:     func(m *models.Mock) *models.Mock { return m },
				}
				decGap := DecideOutsideChangedCall(dbGap, reqNil, cohort)
				if decGap.Action != OutsidePauseFallbackReleased || decGap.TickedOff != "" {
					t.Fatalf("missing Fits gap slice: want FallbackReleased with no tick-off, got %+v", decGap)
				}
				decGapS, err := DecideOutsideChangedCallStream(dbGap, reqNil, streamAll(cohort))
				if err != nil || decGapS.Action != OutsidePauseFallbackReleased || decGapS.TickedOff != "" {
					t.Fatalf("missing Fits gap stream: want FallbackReleased, got %+v err=%v", decGapS, err)
				}
				if IsTickedOffForChangedOutsideCalls(dbGap, nil, m0.Name) {
					t.Fatalf("missing Fits must never tick off earlier recording %s", m0.Name)
				}

				dbOpen := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
				decOpen := DecideInOpenTestOutsideChangedCall(dbOpen, reqNil, cohort)
				if decOpen.Action != OutsidePauseFallbackReleased {
					t.Fatalf("missing Fits open slice: want FallbackReleased, got %+v", decOpen)
				}
				decOpenS, err := DecideInOpenTestOutsideChangedCallStream(dbOpen, reqNil, streamAll(cohort))
				if err != nil || decOpenS.Action != OutsidePauseFallbackReleased {
					t.Fatalf("missing Fits open stream: want FallbackReleased, got %+v err=%v", decOpenS, err)
				}
			})
		})
	}
}

func TestOutsideChangedCall_FitsConcurrentRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
	var cohort []*models.Mock
	for i := 0; i < 4; i++ {
		cohort = append(cohort, makeKindDataMock(fmt.Sprintf("fit-%d", i), base.Add(time.Duration(16+i)*time.Second), fmt.Sprintf(`{"id":"fit-%d"}`, i)))
		cohort = append(cohort, makeKindDataMock(fmt.Sprintf("nonfit-%d", i), base.Add(time.Duration(16+i)*time.Second+500*time.Millisecond), fmt.Sprintf(`{"id":"other-%d"}`, i)))
	}

	var claimSlot struct{}
	claims := NewOutsidePauseClaimSet(claimSlot)
	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:   "grpc:write:/race-fits",
		AnswerKind: OutsideAnswerKindGRPC,
		Diffs:      []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:     func(m *models.Mock) *models.Mock { return m },
		IsUsed:     func(m *models.Mock) bool { return claims.IsClaimed(db, m.Name) },
		Fits:       func(m *models.Mock) bool { return strings.HasPrefix(m.Name, "fit-") },
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	served := map[string]int{}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for attempt := 0; attempt <= len(cohort); attempt++ {
				dec := DecideInOpenTestOutsideChangedCall(db, req, cohort)
				if dec.Action != OutsidePauseServe || dec.Mock == nil {
					return
				}
				if claims.TryClaim(db, dec.Mock.Name) {
					mu.Lock()
					served[dec.Mock.Name]++
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()

	if len(served) != 4 {
		t.Fatalf("want exactly 4 fitting recordings served, got %d (%v)", len(served), served)
	}
	for name, cnt := range served {
		if !strings.HasPrefix(name, "fit-") {
			t.Fatalf("non-fitting recording %s was served concurrently", name)
		}
		if cnt != 1 {
			t.Fatalf("recording %s served %d times, want 1", name, cnt)
		}
	}
}

func TestOutsideChangedCall_FitsRandomSliceVsStreamParity(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})
	pauseOffsets := []time.Duration{2 * time.Second, 17 * time.Second, 32 * time.Second, 47 * time.Second}
	diffChoices := [][]OutsideWriteDiff{
		{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		{{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}},
		{{Verdict: dynamicval.VerdictUnclear, ListOrderOnly: true}},
		{{Verdict: dynamicval.VerdictDifferent}},
		{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
	}
	rng := rand.New(rand.NewSource(20261227))
	for iter := 0; iter < 500; iter++ {
		n := 1 + rng.Intn(8)
		hasData := rng.Intn(2) == 1
		inOpen := rng.Intn(2) == 1
		withSched := rng.Intn(4) != 0
		missingFits := rng.Intn(10) == 0

		var useSched *models.WindowSchedule
		if withSched {
			useSched = sched
		}
		seq := models.RunEnd(rng.Intn(3))
		if inOpen {
			seq = models.RunOpen(1 + rng.Intn(2))
		}
		dbSlice := newStubOutsideWriteDB(useSched, seq, !inOpen, true)
		dbStream := newStubOutsideWriteDB(useSched, seq, !inOpen, true)

		cohort := make([]*models.Mock, n)
		fitSet := make(map[*models.Mock]bool, n)
		for i := 0; i < n; i++ {
			off := pauseOffsets[rng.Intn(len(pauseOffsets))] + time.Duration(i)*time.Millisecond
			payload := `{"ok":true}`
			if hasData {
				payload = fmt.Sprintf(`{"row":"r-%d-%d"}`, iter, i)
			}
			m := makeKindDataMock(fmt.Sprintf("rnd-%d-%d", iter, i), base.Add(off), payload)
			cohort[i] = m
			fitSet[m] = rng.Intn(2) == 1
			if rng.Intn(3) == 0 {
				dbSlice.markUsed(m.Name)
				dbStream.markUsed(m.Name)
			}
		}
		var fitsFn func(*models.Mock) bool
		if !missingFits {
			fitsFn = func(m *models.Mock) bool { return fitSet[m] }
		}
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: fmt.Sprintf("rnd:shape:%d", iter),
			Diffs:    diffChoices[rng.Intn(len(diffChoices))],
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     fitsFn,
		}
		streamFn := func(add func(*models.Mock)) error {
			for _, m := range cohort {
				add(m)
			}
			return nil
		}
		var dSlice, dStream OutsidePauseDecision[*models.Mock]
		var err error
		if inOpen {
			dSlice = DecideInOpenTestOutsideChangedCall(dbSlice, req, cohort)
			dStream, err = DecideInOpenTestOutsideChangedCallStream(dbStream, req, streamFn)
		} else {
			dSlice = DecideOutsideChangedCall(dbSlice, req, cohort)
			dStream, err = DecideOutsideChangedCallStream(dbStream, req, streamFn)
		}
		if err != nil {
			t.Fatalf("iter %d: unexpected stream err=%v", iter, err)
		}
		if dSlice.Action != dStream.Action || dSlice.Mock != dStream.Mock || dSlice.Reason != dStream.Reason || dSlice.TickedOff != dStream.TickedOff || dSlice.AnswersHasData != dStream.AnswersHasData {
			t.Fatalf("iter %d (inOpen=%v hasData=%v sched=%v nilFits=%v): slice=%+v != stream=%+v",
				iter, inOpen, hasData, withSched, missingFits, dSlice, dStream)
		}
	}
}

// findMissingFitsCallers parses a Go file and returns positions of any
// OutsideChangedCallRequest composite literal that omits the Fits field.
func findMissingFitsCallers(fset *token.FileSet, filename string, src any) ([]string, error) {
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var missing []string
	isOutsideReqType := func(expr ast.Expr) bool {
		switch x := expr.(type) {
		case *ast.IndexExpr:
			expr = x.X
		case *ast.IndexListExpr:
			expr = x.X
		}
		switch t := expr.(type) {
		case *ast.Ident:
			return t.Name == "OutsideChangedCallRequest"
		case *ast.SelectorExpr:
			return t.Sel != nil && t.Sel.Name == "OutsideChangedCallRequest"
		}
		return false
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if !isOutsideReqType(node.Type) {
				return true
			}
			hasFits := false
			for _, elt := range node.Elts {
				kv, okKV := elt.(*ast.KeyValueExpr)
				if !okKV {
					continue
				}
				if id, okID := kv.Key.(*ast.Ident); okID && id.Name == "Fits" {
					if valID, okVal := kv.Value.(*ast.Ident); okVal && valID.Name == "nil" {
						break
					}
					hasFits = true
					break
				}
			}
			if !hasFits {
				pos := fset.Position(node.Pos())
				missing = append(missing, fmt.Sprintf("%s:%d", pos.Filename, pos.Line))
			}
		case *ast.FuncDecl:
			if node.Body == nil {
				return true
			}
			zeroVars := map[string]token.Pos{}
			assignedFits := map[string]bool{}
			ast.Inspect(node.Body, func(inner ast.Node) bool {
				switch in := inner.(type) {
				case *ast.ValueSpec:
					if isOutsideReqType(in.Type) && len(in.Values) == 0 {
						for _, name := range in.Names {
							zeroVars[name.Name] = name.Pos()
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range in.Lhs {
						sel, okSel := lhs.(*ast.SelectorExpr)
						if !okSel || sel.Sel == nil || sel.Sel.Name != "Fits" {
							continue
						}
						id, okID := sel.X.(*ast.Ident)
						if !okID {
							continue
						}
						if i < len(in.Rhs) {
							if valID, okVal := in.Rhs[i].(*ast.Ident); okVal && valID.Name == "nil" {
								continue
							}
						}
						assignedFits[id.Name] = true
					}
				}
				return true
			})
			for name, p := range zeroVars {
				if !assignedFits[name] {
					pos := fset.Position(p)
					missing = append(missing, fmt.Sprintf("%s:%d", pos.Filename, pos.Line))
				}
			}
		}
		return true
	})
	return missing, nil
}

func TestOutsideChangedCall_EveryCallerSetsFits(t *testing.T) {
	// 1. Negative self-tests: verify the AST scanner catches an omitted Fits
	// field, an explicit Fits: nil, and a zero-value var declaration that
	// never assigns Fits.
	badSrc := `package sample
func f() {
	_ = integrations.OutsideChangedCallRequest[*Mock]{
		ShapeKey: "http:POST:/x",
		MockOf:   func(m *Mock) *Mock { return m },
	}
	_ = integrations.OutsideChangedCallRequest[*Mock]{
		ShapeKey: "http:POST:/y",
		MockOf:   func(m *Mock) *Mock { return m },
		Fits:     nil,
	}
	var req integrations.OutsideChangedCallRequest[*Mock]
	req.ShapeKey = "http:POST:/z"
}
`
	fsetSelf := token.NewFileSet()
	badHits, err := findMissingFitsCallers(fsetSelf, "synthetic_missing_fits.go", badSrc)
	if err != nil {
		t.Fatalf("self-test parse error: %v", err)
	}
	if len(badHits) != 3 {
		t.Fatalf("AST guard self-test: want 3 missing-Fits violations, got %d (%v)", len(badHits), badHits)
	}

	// 2. Positive self-tests: composite literal with Fits and zero-value var
	// with non-nil req.Fits assignment both pass with 0 violations.
	goodSrc := `package sample
func f() {
	_ = integrations.OutsideChangedCallRequest[*Mock]{
		ShapeKey: "http:POST:/x",
		MockOf:   func(m *Mock) *Mock { return m },
		Fits:     func(m *Mock) bool { return true },
	}
	var req integrations.OutsideChangedCallRequest[*Mock]
	req.ShapeKey = "http:POST:/z"
	req.Fits = func(m *Mock) bool { return true }
}
`
	goodHits, err := findMissingFitsCallers(fsetSelf, "synthetic_good_fits.go", goodSrc)
	if err != nil {
		t.Fatalf("self-test good parse error: %v", err)
	}
	if len(goodHits) != 0 {
		t.Fatalf("AST guard self-test good caller: want 0 violations, got %v", goodHits)
	}

	// 3. Scan every non-test Go source file in the repository so no production
	// caller of OutsideChangedCallRequest can omit Fits.
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	fset := token.NewFileSet()
	var violations []string
	walkErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		hits, pErr := findMissingFitsCallers(fset, path, nil)
		if pErr != nil {
			return pErr
		}
		violations = append(violations, hits...)
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk repo: %v", walkErr)
	}
	if len(violations) > 0 {
		t.Fatalf("production OutsideChangedCallRequest callers missing Fits field: %v", violations)
	}
}
