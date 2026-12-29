package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func makeDateOrderMock(name, respBody string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://api.local/report"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: respBody},
		},
	}
}

func TestOutsideDateZoneOrder_SharedPause(t *testing.T) {
	origLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = origLocal })

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(-40 * time.Second), End: base.Add(-20 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(40 * time.Second), End: base.Add(60 * time.Second)},
	})

	type cand struct {
		mk     *models.Mock
		worker string
		dates  []string
	}

	t.Run("yest_then_today_and_today_then_yest_with_and_without_straddle", func(t *testing.T) {
		clocks := []struct {
			name     string
			recAt    time.Time
			liveNow  time.Time
			recYest  string
			recToday string
			liveYest string
			liveTod  string
		}{
			{
				name:     "with_straddle_utc1345",
				recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
				liveNow:  time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC),
				recYest:  "2026-12-23",
				recToday: "2026-12-24",
				liveYest: "2026-12-25",
				liveTod:  "2026-12-26",
			},
			{
				name:     "with_straddle_utc0100",
				recAt:    time.Date(2026, 12, 25, 22, 51, 52, 0, time.UTC),
				liveNow:  time.Date(2026, 12, 27, 23, 21, 52, 0, time.UTC),
				recYest:  "2026-12-24",
				recToday: "2026-12-25",
				liveYest: "2026-12-26",
				liveTod:  "2026-12-27",
			},
			{
				name:     "without_straddle",
				recAt:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
				liveNow:  time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
				recYest:  "2026-12-23",
				recToday: "2026-12-24",
				liveYest: "2026-12-25",
				liveTod:  "2026-12-26",
			},
		}

		for _, clk := range clocks {
			for _, order := range []string{"yest_then_today", "today_then_yest"} {
				t.Run(clk.name+"/"+order, func(t *testing.T) {
					s := models.NewWindowSchedule([]models.TestWindow{
						{TestCase: "tc-1", Start: clk.recAt.Add(-40 * time.Second), End: clk.recAt.Add(-20 * time.Second)},
						{TestCase: "tc-2", Start: clk.recAt.Add(40 * time.Second), End: clk.recAt.Add(60 * time.Second)},
					})
					db := newStubOutsideWriteDB(s, 2, true, true)
					cands := []cand{
						{mk: makeDateOrderMock("rec-yest", `{"ans":"YEST"}`, clk.recAt.Add(time.Second)), dates: []string{clk.recYest}},
						{mk: makeDateOrderMock("rec-today", `{"ans":"TODAY"}`, clk.recAt.Add(2*time.Second)), dates: []string{clk.recToday}},
					}
					calls := []struct{ day, want string }{
						{clk.liveYest, "rec-yest"},
						{clk.liveTod, "rec-today"},
					}
					if order == "today_then_yest" {
						calls[0], calls[1] = calls[1], calls[0]
					}
					for i, call := range calls {
						req := OutsideChangedCallRequest[cand]{
							ShapeKey: "post:/report",
							Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
							MockOf:   func(c cand) *models.Mock { return c.mk },
							Fits: func(c cand) bool {
								opts := dynamicval.Options{RecordedAt: c.mk.Spec.ReqTimestampMock, Now: clk.liveNow}
								return dynamicval.SameClockDistance(c.dates[0], call.day, opts)
							},
							CandidateDiffs: func(c cand) []OutsideWriteDiff {
								opts := dynamicval.Options{RecordedAt: c.mk.Spec.ReqTimestampMock, Now: clk.liveNow, AppZone: time.UTC}
								return []OutsideWriteDiff{{
									Verdict:      dynamicval.VerdictAppMinted,
									Kind:         dynamicval.KindTimestamp,
									DateZoneRank: dynamicval.ClockDateZoneRank(c.dates[0], call.day, opts),
								}}
							},
						}
						dec := DecideOutsideChangedCall(db, req, cands)
						if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != call.want {
							t.Fatalf("call %d (%s): got action=%v mock=%v, want Serve %s", i+1, call.day, dec.Action, dec.Mock, call.want)
						}
						db.markUsed(dec.Mock.Name)
					}
				})
			}
		}
	})

	t.Run("two_dates_in_one_call_uses_worst_rank", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		liveNow := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)
		db := newStubOutsideWriteDB(sched, 2, true, true)
		// rec-mismatch (t+1s): date1 known(0), date2 mismatch(2) -> rank 2
		// rec-phantom  (t+2s): date1 known(0), date2 phantom(1)  -> rank 1
		// rec-known    (t+3s): date1 known(0), date2 known(0)    -> rank 0
		cands := []cand{
			{mk: makeDateOrderMock("rec-mismatch", `{"ans":"M"}`, recAt.Add(1*time.Second)), dates: []string{"2026-12-24", "2026-12-20"}},
			{mk: makeDateOrderMock("rec-phantom", `{"ans":"P"}`, recAt.Add(2*time.Second)), dates: []string{"2026-12-24", "2026-12-23"}},
			{mk: makeDateOrderMock("rec-known", `{"ans":"K"}`, recAt.Add(3*time.Second)), dates: []string{"2026-12-24", "2026-12-24"}},
		}
		liveDates := []string{"2026-12-26", "2026-12-26"}
		req := OutsideChangedCallRequest[cand]{
			ShapeKey: "post:/range",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(c cand) *models.Mock { return c.mk },
			Fits:     func(c cand) bool { return true },
			CandidateDiffs: func(c cand) []OutsideWriteDiff {
				opts := dynamicval.Options{RecordedAt: c.mk.Spec.ReqTimestampMock, Now: liveNow, AppZone: time.UTC}
				return []OutsideWriteDiff{
					{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp, DateZoneRank: dynamicval.ClockDateZoneRank(c.dates[0], liveDates[0], opts)},
					{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp, DateZoneRank: dynamicval.ClockDateZoneRank(c.dates[1], liveDates[1], opts)},
				}
			},
		}
		for _, want := range []string{"rec-known", "rec-phantom", "rec-mismatch"} {
			dec := DecideOutsideChangedCall(db, req, cands)
			if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != want {
				t.Fatalf("got action=%v mock=%v, want Serve %s", dec.Action, dec.Mock, want)
			}
			db.markUsed(dec.Mock.Name)
		}
	})

	t.Run("A_A_B_with_one_date_orders_within_A_and_never_crosses_to_B", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		liveNow := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)
		db := newStubOutsideWriteDB(sched, 2, true, true)
		cands := []cand{
			{mk: makeDateOrderMock("B-today", `{"w":"B","d":"TODAY"}`, recAt.Add(1*time.Second)), worker: "B", dates: []string{"2026-12-24"}},
			{mk: makeDateOrderMock("A-yest", `{"w":"A","d":"YEST"}`, recAt.Add(2*time.Second)), worker: "A", dates: []string{"2026-12-23"}},
			{mk: makeDateOrderMock("A-today", `{"w":"A","d":"TODAY"}`, recAt.Add(3*time.Second)), worker: "A", dates: []string{"2026-12-24"}},
		}
		makeReq := func(liveDay string) OutsideChangedCallRequest[cand] {
			return OutsideChangedCallRequest[cand]{
				ShapeKey: "post:/worker",
				Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
				MockOf:   func(c cand) *models.Mock { return c.mk },
				Fits:     func(c cand) bool { return c.worker == "A" },
				CandidateDiffs: func(c cand) []OutsideWriteDiff {
					opts := dynamicval.Options{RecordedAt: c.mk.Spec.ReqTimestampMock, Now: liveNow, AppZone: time.UTC}
					return []OutsideWriteDiff{{
						Verdict:      dynamicval.VerdictAppMinted,
						Kind:         dynamicval.KindTimestamp,
						DateZoneRank: dynamicval.ClockDateZoneRank(c.dates[0], liveDay, opts),
					}}
				},
			}
		}
		// Call 1: worker A asks TODAY -> A-today (rank 0) beats A-yest (rank 1) and never takes B-today (Fits=false).
		dec1 := DecideOutsideChangedCall(db, makeReq("2026-12-26"), cands)
		if dec1.Action != OutsidePauseServe || dec1.Mock == nil || dec1.Mock.Name != "A-today" {
			t.Fatalf("call 1: got %v/%v, want Serve A-today", dec1.Action, dec1.Mock)
		}
		db.markUsed(dec1.Mock.Name)

		// Call 2: worker A asks TODAY again -> A-yest (Fits=true, rank 1) beats B-today (Fits=false, rank 0).
		dec2 := DecideOutsideChangedCall(db, makeReq("2026-12-26"), cands)
		if dec2.Action != OutsidePauseServe || dec2.Mock == nil || dec2.Mock.Name != "A-yest" {
			t.Fatalf("call 2: got %v/%v, want Serve A-yest", dec2.Action, dec2.Mock)
		}
		db.markUsed(dec2.Mock.Name)

		// Call 3: both A mocks used -> FallbackReleased, never steals B-today.
		dec3 := DecideOutsideChangedCall(db, makeReq("2026-12-26"), cands)
		if dec3.Action != OutsidePauseFallbackReleased {
			t.Fatalf("call 3: got %v/%v, want FallbackReleased", dec3.Action, dec3.Mock)
		}
	})

	t.Run("never_refuses_unlearned_plus0530_and_never_moves_pause_groups_and_unset_as_today", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 18, 45, 0, 0, time.UTC)   // 2026-12-25 00:15 +05:30
		liveNow := time.Date(2026, 12, 26, 18, 15, 0, 0, time.UTC) // 2026-12-26 23:45 +05:30
		s := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(-40 * time.Second), End: recAt.Add(-20 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(40 * time.Second), End: recAt.Add(60 * time.Second)},
		})
		db := newStubOutsideWriteDB(s, 2, true, true)
		// Present pause has only rank-1 unlearned +05:30; later pause has rank-0.
		// Must serve present pause (never refuse and never steal later pause).
		cands := []cand{
			{mk: makeDateOrderMock("present-ist", `{"ans":"P_IST"}`, recAt.Add(1*time.Second)), dates: []string{"2026-12-25"}},
			{mk: makeDateOrderMock("later-utc", `{"ans":"L_UTC"}`, recAt.Add(70*time.Second)), dates: []string{"2026-12-24"}},
		}
		req := OutsideChangedCallRequest[cand]{
			ShapeKey: "post:/ist",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(c cand) *models.Mock { return c.mk },
			Fits:     func(c cand) bool { return true },
			CandidateDiffs: func(c cand) []OutsideWriteDiff {
				opts := dynamicval.Options{RecordedAt: c.mk.Spec.ReqTimestampMock, Now: liveNow, AppZone: time.UTC}
				return []OutsideWriteDiff{{
					Verdict:      dynamicval.VerdictAppMinted,
					Kind:         dynamicval.KindTimestamp,
					DateZoneRank: dynamicval.ClockDateZoneRank(c.dates[0], "2026-12-26", opts),
				}}
			},
		}
		dec := DecideOutsideChangedCall(db, req, cands)
		if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != "present-ist" {
			t.Fatalf("unlearned +05:30 across midnight: got %v/%v, want Serve present-ist", dec.Action, dec.Mock)
		}

		// Field unset (CandidateDiffs == nil): preserves recorded order bit-for-bit.
		dbUnset := newStubOutsideWriteDB(sched, 2, true, true)
		unsetCands := []cand{
			{mk: makeDateOrderMock("first", `{"ans":"1"}`, base.Add(1*time.Second))},
			{mk: makeDateOrderMock("second", `{"ans":"2"}`, base.Add(2*time.Second))},
		}
		decUnset := DecideOutsideChangedCall(dbUnset, OutsideChangedCallRequest[cand]{
			ShapeKey: "post:/unset",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(c cand) *models.Mock { return c.mk },
			Fits:     func(c cand) bool { return true },
		}, unsetCands)
		if decUnset.Action != OutsidePauseServe || decUnset.Mock == nil || decUnset.Mock.Name != "first" {
			t.Fatalf("unset CandidateDiffs: got %v/%v, want Serve first", decUnset.Action, decUnset.Mock)
		}
	})

	t.Run("stream_and_open_test_order_known_zone_first", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		liveNow := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)
		db := newStubOutsideWriteDB(sched, 2, true, true)
		cands := []cand{
			{mk: makeDateOrderMock("rec-yest", `{"ans":"YEST"}`, recAt.Add(1*time.Second)), dates: []string{"2026-12-23"}},
			{mk: makeDateOrderMock("rec-today", `{"ans":"TODAY"}`, recAt.Add(2*time.Second)), dates: []string{"2026-12-24"}},
		}
		req := OutsideChangedCallRequest[cand]{
			ShapeKey: "post:/stream",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(c cand) *models.Mock { return c.mk },
			Fits:     func(c cand) bool { return true },
			CandidateDiffs: func(c cand) []OutsideWriteDiff {
				opts := dynamicval.Options{RecordedAt: c.mk.Spec.ReqTimestampMock, Now: liveNow, AppZone: time.UTC}
				return []OutsideWriteDiff{{
					Verdict:      dynamicval.VerdictAppMinted,
					Kind:         dynamicval.KindTimestamp,
					DateZoneRank: dynamicval.ClockDateZoneRank(c.dates[0], "2026-12-26", opts),
				}}
			},
		}
		decStream, err := DecideOutsideChangedCallStream(db, req, func(add func(cand)) error {
			for _, c := range cands {
				add(c)
			}
			return nil
		})
		if err != nil || decStream.Action != OutsidePauseServe || decStream.Mock == nil || decStream.Mock.Name != "rec-today" {
			t.Fatalf("stream: got %v/%v err=%v, want Serve rec-today", decStream.Action, decStream.Mock, err)
		}

		// Open-test path: time-only changed write inside open test picks known-zone rec-today first.
		dbOpen := newStubOutsideWriteDB(sched, 3, false, true)
		decOpen := DecideInOpenTestOutsideChangedCall(dbOpen, req, cands)
		if decOpen.Action != OutsidePauseServe || decOpen.Mock == nil || decOpen.Mock.Name != "rec-today" {
			t.Fatalf("open-test: got %v/%v, want Serve rec-today", decOpen.Action, decOpen.Mock)
		}
	})
}
