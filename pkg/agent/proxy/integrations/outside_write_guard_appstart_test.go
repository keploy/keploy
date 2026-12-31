package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestOutsideChangedCall_AppStartVsPauseVsOpen_Table(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})

	const (
		startID = "11111111-1111-4111-8111-111111111111"
		p1ID    = "22222222-2222-4222-8222-222222222222"
		laterID = "55555555-5555-4555-8555-555555555555"
		newID   = "99999999-9999-4999-8999-999999999999"
	)

	idDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}}

	type cand struct {
		mk *models.Mock
		id string
	}

	makeCohort := func() []cand {
		return []cand{
			{mk: makeKindDataMock("start-0", base.Add(2*time.Second), `{"row":"r0"}`), id: startID},
			{mk: makeKindDataMock("pause-1", base.Add(18*time.Second), `{"row":"r1"}`), id: p1ID},
			{mk: makeKindDataMock("pause-2", base.Add(33*time.Second), `{"row":"r2"}`), id: laterID},
		}
	}

	rows := []struct {
		name           string
		phase          string // "start", "pause", "open"
		liveID         string
		usedNames      []string
		wantAction     OutsidePauseAction
		wantServedName string
	}{
		// App start (curPause == 0, before first test): later-pause-only ID
		// never refuses or returns FallbackReleased; exhausted start-owned ID
		// still refuses so later pauses are never stolen.
		{
			name:           "start_id_at_start_unused",
			phase:          "start",
			liveID:         startID,
			wantAction:     OutsidePauseServe,
			wantServedName: "start-0",
		},
		{
			name:       "start_id_at_start_used",
			phase:      "start",
			liveID:     startID,
			usedNames:  []string{"start-0"},
			wantAction: OutsidePauseRefuse,
		},
		{
			name:       "start_id_recorded_later_start_unused",
			phase:      "start",
			liveID:     laterID,
			wantAction: OutsidePauseAsToday,
		},
		{
			name:       "start_id_recorded_later_start_used",
			phase:      "start",
			liveID:     laterID,
			usedNames:  []string{"start-0"},
			wantAction: OutsidePauseAsToday,
		},
		{
			name:           "start_id_recorded_nowhere_start_unused",
			phase:          "start",
			liveID:         newID,
			wantAction:     OutsidePauseServe,
			wantServedName: "start-0",
		},
		{
			name:       "start_id_recorded_nowhere_start_used",
			phase:      "start",
			liveID:     newID,
			usedNames:  []string{"start-0"},
			wantAction: OutsidePauseRefuse,
		},

		// Pause 1 (curPause == 1, after test 0): strict pause rules stay intact.
		{
			name:       "pause1_id_at_start_ticks_earlier",
			phase:      "pause",
			liveID:     startID,
			wantAction: OutsidePauseRefuse,
		},
		{
			name:       "pause1_id_recorded_later_refuses_when_p1_used",
			phase:      "pause",
			liveID:     laterID,
			usedNames:  []string{"start-0", "pause-1"},
			wantAction: OutsidePauseRefuse,
		},
		{
			name:       "pause1_id_recorded_later_p1_unused_fallback_released",
			phase:      "pause",
			liveID:     laterID,
			usedNames:  []string{"start-0"},
			wantAction: OutsidePauseFallbackReleased,
		},
		{
			name:           "pause1_id_recorded_nowhere_serves_p1_when_start_used",
			phase:          "pause",
			liveID:         newID,
			usedNames:      []string{"start-0"},
			wantAction:     OutsidePauseServe,
			wantServedName: "pause-1",
		},
		{
			name:       "pause1_id_recorded_nowhere_refuses_when_p1_used",
			phase:      "pause",
			liveID:     newID,
			usedNames:  []string{"start-0", "pause-1"},
			wantAction: OutsidePauseRefuse,
		},

		// Open test (inOpenTest == true): data-bearing app-minted ID stays refused.
		{
			name:       "open_id_at_start_refused",
			phase:      "open",
			liveID:     startID,
			wantAction: OutsidePauseRefuse,
		},
		{
			name:       "open_id_recorded_later_refused",
			phase:      "open",
			liveID:     laterID,
			wantAction: OutsidePauseRefuse,
		},
		{
			name:       "open_id_recorded_nowhere_refused",
			phase:      "open",
			liveID:     newID,
			wantAction: OutsidePauseRefuse,
		},
	}

	for _, tc := range rows {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cohort := makeCohort()
			var db *stubOutsideWriteDB
			switch tc.phase {
			case "start":
				db = newStubOutsideWriteDB(sched, 0, true, true)
			case "pause":
				db = newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
			case "open":
				db = newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
			}
			for _, u := range tc.usedNames {
				db.markUsed(u)
			}

			// Simulate cross-pause strong owner narrowing: if liveID matches a
			// recorded mock's ID, only that mock fits; otherwise all fit.
			hasStrongMatch := false
			for _, c := range cohort {
				if c.id == tc.liveID {
					hasStrongMatch = true
					break
				}
			}

			req := OutsideChangedCallRequest[cand]{
				ShapeKey:   "jobstart:" + tc.name,
				AnswerKind: OutsideAnswerKindMongo,
				Diffs:      idDiff,
				MockOf:     func(c cand) *models.Mock { return c.mk },
				Fits: func(c cand) bool {
					if !hasStrongMatch {
						return true
					}
					return c.id == tc.liveID
				},
			}

			var dec OutsidePauseDecision[cand]
			if tc.phase == "open" {
				dec = DecideInOpenTestOutsideChangedCall(db, req, cohort)
			} else {
				dec = DecideOutsideChangedCall(db, req, cohort)
			}
			if dec.Action != tc.wantAction {
				t.Fatalf("phase=%s liveID=%s: got action=%v reason=%v mock=%v, want action=%v",
					tc.phase, tc.liveID, dec.Action, dec.Reason, dec.Mock, tc.wantAction)
			}
			if tc.wantServedName != "" {
				if dec.Mock == nil || dec.Mock.Name != tc.wantServedName {
					t.Fatalf("phase=%s liveID=%s: got served=%v, want %s", tc.phase, tc.liveID, dec.Mock, tc.wantServedName)
				}
			}
		})
	}

	// Negative control (lock rule): at app start (curPause == 0, BeforeFirstTest),
	// another lock NAME that was never recorded MUST still be refused.
	t.Run("start_unrecorded_lock_name_stays_refused", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 0, true, true)
		lockMock := &models.Mock{
			Name: "mysql-qrtz-start",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.StmtPreparePacket{
							Query: "SELECT * FROM qrtz_locks WHERE lock_name = ? FOR UPDATE",
						},
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
		if AllowOutsideRecordingChangedValueWithKind(
			db, lockMock, dynamicval.VerdictDifferent, dynamicval.KindNone,
			false, true, LockNameRefusalPolicy(true, "qrtz_locks.lock_name"),
		) {
			t.Fatal("app start must still refuse a never-recorded lock name under OutsideRecordingWriteRefuseLockName")
		}
	})
}

func TestOutsideChangedCall_MongoJobStart_StreamWithFallback_AppStartDoesNotRefuse(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	mStart := makeKindDataMock("mongo-beat-start", base.Add(2*time.Second), `{"n":1,"row":"r0"}`)
	mLater := makeKindDataMock("mongo-beat-p2", base.Add(33*time.Second), `{"n":1,"row":"r2"}`)
	cohort := []*models.Mock{mStart, mLater}

	db := newStubOutsideWriteDB(sched, 0, true, true)
	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:   "mongo:update:beats",
		AnswerKind: OutsideAnswerKindMongo,
		Diffs:      []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:     func(m *models.Mock) *models.Mock { return m },
		// Simulates MongoDB foreignKnownExcl / owner narrowing where mLater owns
		// the live later-pause ID and mStart has fits=false.
		Fits: func(m *models.Mock) bool { return m == mLater },
	}
	fb := OutsideReleasedFallback[*models.Mock]{
		Better: func(a, b *models.Mock) bool {
			return models.PlaceOf(a).Before(models.PlaceOf(b))
		},
	}
	dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
		for _, m := range cohort {
			add(m)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("DecideOutsideChangedCallStreamWithFallback: %v", err)
	}
	if dec.Action != OutsidePauseAsToday {
		t.Fatalf("MongoDB jobstart at app start: got action=%v reason=%v, want OutsidePauseAsToday", dec.Action, dec.Reason)
	}
	if dec.Mock == nil || dec.Mock.Name != mStart.Name {
		t.Fatalf("MongoDB jobstart at app start: got released mock=%v, want %s", dec.Mock, mStart.Name)
	}

	// Even when the protocol's Better comparator scores mLater higher (because
	// mLater matched the live later-pause ID), app start must still prefer the
	// start-phase recording mStart and never steal mLater from pause 2.
	fbLaterScoresHigher := OutsideReleasedFallback[*models.Mock]{
		Better: func(a, b *models.Mock) bool {
			return a == mLater && b != mLater
		},
	}
	dec2, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fbLaterScoresHigher, func(add func(*models.Mock)) error {
		for _, m := range cohort {
			add(m)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("DecideOutsideChangedCallStreamWithFallback (later scores higher): %v", err)
	}
	if dec2.Action != OutsidePauseAsToday {
		t.Fatalf("MongoDB jobstart (later scores higher): got action=%v reason=%v, want OutsidePauseAsToday", dec2.Action, dec2.Reason)
	}
	if dec2.Mock == nil || dec2.Mock.Name != mStart.Name {
		t.Fatalf("MongoDB jobstart (later scores higher): got released mock=%v, want %s (must never steal mLater)", dec2.Mock, mStart.Name)
	}
}

func TestFilterOutsideFieldOwnersForDB_AppStartLaterPauseNeverExcludesStart(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})

	const (
		startID = "11111111-1111-4111-8111-111111111111"
		p1ID    = "22222222-2222-4222-8222-222222222222"
		laterID = "55555555-5555-4555-8555-555555555555"
	)

	type cand struct {
		mk *models.Mock
		id string
	}
	cands := []cand{
		{mk: makeKindDataMock("start-0", base.Add(2*time.Second), `{"row":"r0"}`), id: startID},
		{mk: makeKindDataMock("pause-1", base.Add(18*time.Second), `{"row":"r1"}`), id: p1ID},
		{mk: makeKindDataMock("pause-2", base.Add(33*time.Second), `{"row":"r2"}`), id: laterID},
	}
	mockOf := func(c cand) *models.Mock { return c.mk }
	valueAt := func(c cand, path string) (string, bool) {
		if path == "instance_id" {
			return c.id, true
		}
		return "", false
	}

	// 1. App start (curPause == 0) with live ID recorded only in pause 2:
	// later-pause recording must NOT exclude start-0 (even if start-0 is used).
	for _, startUsed := range []bool{false, true} {
		db := newStubOutsideWriteDB(sched, 0, true, true)
		if startUsed {
			db.markUsed("start-0")
		}
		servable := func(c cand) bool {
			if IsRecordingUsed(db, c.mk) {
				return false
			}
			rp, ok := RecordingPauseIndex(sched, c.mk)
			return ok && rp == 0
		}
		fits, decided := FilterOutsideFieldOwnersForDB(db, cands, mockOf, valueAt, servable, map[string]string{"instance_id": laterID}, nil)
		if decided || !fits[0] {
			t.Fatalf("startUsed=%v: later-pause owner must not exclude start recording, got decided=%v fits=%v", startUsed, decided, fits)
		}
	}

	// 2. App start (curPause == 0) with live ID matching start-0:
	// start-0 still narrows out pause-1 and pause-2 cleanly.
	{
		db := newStubOutsideWriteDB(sched, 0, true, true)
		servable := func(c cand) bool {
			rp, ok := RecordingPauseIndex(sched, c.mk)
			return ok && rp == 0
		}
		fits, decided := FilterOutsideFieldOwnersForDB(db, cands, mockOf, valueAt, servable, map[string]string{"instance_id": startID}, nil)
		if !decided || !fits[0] || fits[1] || fits[2] {
			t.Fatalf("app start with startID should narrow to start-0, got decided=%v fits=%v", decided, fits)
		}
	}

	// 3. Pause 1 (curPause == 1) with live ID recorded only in pause 2:
	// pause-2 MUST still exclude pause-1 so pause 1 refuses later-pause IDs.
	{
		db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		servable := func(c cand) bool {
			rp, ok := RecordingPauseIndex(sched, c.mk)
			return ok && rp == 1
		}
		fits, decided := FilterOutsideFieldOwnersForDB(db, cands, mockOf, valueAt, servable, map[string]string{"instance_id": laterID}, nil)
		if !decided || fits[0] || fits[1] || !fits[2] {
			t.Fatalf("pause 1 with laterID must narrow to pause-2, got decided=%v fits=%v", decided, fits)
		}
	}

	// 4. Open test (inOpenTest == true) with live ID recorded only in pause 2:
	// pause-2 MUST still narrow.
	{
		db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
		servable := func(c cand) bool { return false }
		fits, decided := FilterOutsideFieldOwnersForDB(db, cands, mockOf, valueAt, servable, map[string]string{"instance_id": laterID}, nil)
		if !decided || fits[0] || fits[1] || !fits[2] {
			t.Fatalf("open test with laterID must narrow to pause-2, got decided=%v fits=%v", decided, fits)
		}
	}
}
