package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_JobStart_LaterPauseRecordedID_AppStartConfirmsAndPausesRefuse
// reproduces jobstart- round 3 on MySQL: a heartbeat/job write recorded at
// app start (pause 0) with uuid0 and in later pauses (p1/p3/p5) with
// uuid1/uuid3/uuid5 is replayed with uuid5 (recorded in pause 5).
//
// Before the first test (curPause == 0), app start must confirm without
// stealing pause 5's recording; pauses 1 and 3 must still refuse.
func TestMySQL_JobStart_LaterPauseRecordedID_AppStartConfirmsAndPausesRefuse(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 21, 17, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 2, 47, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
		{TestCase: "T3", Start: t0.Add(50 * time.Second), End: t0.Add(55 * time.Second)},
		{TestCase: "T4", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T5", Start: t0.Add(90 * time.Second), End: t0.Add(95 * time.Second)},
	}

	const (
		beatSQL = "INSERT INTO beats (instance_id, at) VALUES (?, ?)"
		uuid0   = "aaaaaaaa-0000-4000-8000-000000000000"
		uuid1   = "aaaaaaaa-1111-4111-8111-111111111111"
		uuid3   = "aaaaaaaa-3333-4333-8333-333333333333"
		uuid5   = "aaaaaaaa-5555-4555-8555-555555555555"
	)

	for _, tc := range []struct {
		name               string
		lastInsertID       func(i int) uint64
		expectPause1Refuse bool
	}{
		{
			name:               "plain_ok_no_data_beats",
			lastInsertID:       func(int) uint64 { return 0 },
			expectPause1Refuse: false, // Rule 4: identical no-data OK answers stay allowed across pauses.
		},
		{
			name:               "data_bearing_autoinc_beats",
			lastInsertID:       func(i int) uint64 { return uint64(100 + i) },
			expectPause1Refuse: true,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			recs := []struct {
				name string
				id   string
				at   time.Time
			}{
				{name: "beat-start-0a", id: uuid0, at: t0.Add(1 * time.Second)},
				{name: "beat-start-0b", id: uuid0, at: t0.Add(2 * time.Second)},
				{name: "beat-p1-1a", id: uuid1, at: t0.Add(20 * time.Second)},
				{name: "beat-p1-1b", id: uuid1, at: t0.Add(21 * time.Second)},
				{name: "beat-p3-3a", id: uuid3, at: t0.Add(60 * time.Second)},
				{name: "beat-p3-3b", id: uuid3, at: t0.Add(61 * time.Second)},
				{name: "beat-p5-5a", id: uuid5, at: t0.Add(100 * time.Second)},
				{name: "beat-p5-5b", id: uuid5, at: t0.Add(101 * time.Second)},
			}

			var allMocks []*models.Mock
			var allNames []string
			for i, r := range recs {
				m := mkGapPreparedWriteMock(r.name, beatSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r.id},
					{Type: uint16(mysql.FieldTypeVarString), Value: r.at.Format("2006-01-02 15:04:05")},
				}, tc.lastInsertID(i), r.at)
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.Spec.Metadata["connID"] = "c1"
				allMocks = append(allMocks, m)
				allNames = append(allNames, r.name)
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range allMocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %s: %v", m.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, allNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.StageExactBackground("")
			mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, t0.Add(2*time.Hour))
			mm.ServeExactPool("startup", allNames)
			if !mm.BeforeFirstTest() {
				t.Fatalf("expected mm.BeforeFirstTest() == true before T1")
			}

			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)

			// 1. App start (before T1, curPause == 0): live sends uuid5 (recorded in pause 5).
			reqStart, dcStart := mkGapPreparedWriteLive(beatSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: uuid5},
				{Type: uint16(mysql.FieldTypeVarString), Value: liveNow.Format("2006-01-02 15:04:05")},
			})
			dcStart.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqStart, mm, dcStart)
			if err != nil || !ok || resp == nil {
				t.Fatalf("app start with later-pause recorded id %s MUST confirm, got ok=%v err=%v miss=%s", uuid5, ok, err, miss)
			}
			if mm.MockSpent("beat-p5-5a") || mm.MockSpent("beat-p5-5b") {
				t.Fatalf("app start must NOT steal later pause-5 recordings (spent: 5a=%v 5b=%v)", mm.MockSpent("beat-p5-5a"), mm.MockSpent("beat-p5-5b"))
			}

			// 2. Advance past T1 into pause 1 (curPause == 1): data-bearing uuid5 MUST refuse,
			// while plain no-data OK answers follow Rule 4 without stealing pause-5.
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			mm.ServeExactPool("p1", allNames)

			reqP1, dcP1 := mkGapPreparedWriteLive(beatSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: uuid5},
				{Type: uint16(mysql.FieldTypeVarString), Value: liveNow.Add(10 * time.Second).Format("2006-01-02 15:04:05")},
			})
			dcP1.Database = "shop"
			resp, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), reqP1, mm, dcP1)
			if err != nil {
				t.Fatalf("pause 1 unexpected err: %v", err)
			}
			if tc.expectPause1Refuse {
				if ok || resp != nil {
					t.Fatalf("pause 1 with later-pause recorded id %s MUST refuse, got ok=%v", uuid5, ok)
				}
				// 3. Advance past T3 into pause 3 (curPause == 3): same uuid5 MUST still refuse.
				mm.ServeExactTest("T2", nil)
				mm.ReleaseExactTest("T2", windows[1].End)
				mm.ServeExactTest("T3", nil)
				mm.ReleaseExactTest("T3", windows[2].End)
				mm.ServeExactPool("p3", allNames)
				reqP3, dcP3 := mkGapPreparedWriteLive(beatSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: uuid5},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveNow.Add(30 * time.Second).Format("2006-01-02 15:04:05")},
				})
				dcP3.Database = "shop"
				resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), reqP3, mm, dcP3)
				if err3 != nil {
					t.Fatalf("pause 3 unexpected err: %v", err3)
				}
				if ok3 || resp3 != nil {
					t.Fatalf("pause 3 with later-pause recorded id %s MUST refuse, got ok=%v", uuid5, ok3)
				}
			} else if !ok || resp == nil {
				t.Fatalf("pause 1 plain-OK no-data beat expected ok=true, got ok=%v", ok)
			}
		})
	}
}
