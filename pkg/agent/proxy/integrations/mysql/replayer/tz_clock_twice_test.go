package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestMySQL_TZClockTwiceAndOncePlainRead(t *testing.T) {
	ctx := context.Background()

	mustLoc := func(name string) *time.Location {
		t.Helper()
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("LoadLocation(%q): %v", name, err)
		}
		return loc
	}

	okInfo := func(r *mysql.Response) string {
		if r == nil {
			return ""
		}
		if okp, ok := r.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}

	liveQ := func(q string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}

	liveExec := func(day string) mysql.Request {
		params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: day}}
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    len(params),
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters:        params,
				},
			},
		}
	}

	type recSpec struct {
		day  string
		resp string
	}

	runSeq := func(t *testing.T, name string, prepared bool, recAt, replayNow time.Time, recs []recSpec, askDays []string, wantResps []string) {
		t.Helper()
		const prepSQL = "SELECT val FROM nights_tz WHERE night = ?"
		own := make([]*models.Mock, 0, len(recs))
		for i, rc := range recs {
			ts := recAt.Add(time.Duration(i+1) * time.Second)
			if prepared {
				own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("%s-p-%d", name, i), prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: rc.day},
				}, rc.resp, ts, nil))
			} else {
				q := fmt.Sprintf("SELECT val FROM nights_tz WHERE night = '%s'", rc.day)
				own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("%s-q-%d", name, i), q, rc.resp, ts, nil, nil))
			}
		}
		mm := makeExactTestMySQLManager(t, name, own, nil, own, recAt.Add(-time.Minute), recAt.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		var dc *wire.DecodeContext
		if prepared {
			dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		}

		for i, day := range askDays {
			var req mysql.Request
			if prepared {
				req = liveExec(day)
			} else {
				req = liveQ(fmt.Sprintf("SELECT val FROM nights_tz WHERE night = '%s'", day))
			}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			got := okInfo(r)
			if err != nil || !ok || got != wantResps[i] {
				t.Fatalf("%s call %d (day=%s): want %q, got ok=%v info=%q err=%v miss=%s",
					name, i+1, day, wantResps[i], ok, got, err, miss)
			}
		}
	}

	ist := mustLoc("Asia/Kolkata")
	est := mustLoc("America/New_York")
	istNow := time.Date(2026, 12, 26, 0, 26, 0, 0, ist)  // 2026-12-25 18:56 UTC (IST day Dec 26, UTC day Dec 25)
	estNow := time.Date(2026, 12, 25, 22, 30, 0, 0, est) // 2026-12-26 03:30 UTC (EST day Dec 25, UTC day Dec 26)

	type tzCase struct {
		name      string
		recAt     time.Time
		replayNow time.Time
		recs      []recSpec
		askDays   []string
		wantResps []string
	}

	cases := []tzCase{
		// Asia/Kolkata 00:26 IST (= 18:56 UTC prev day), recorded 1 day earlier at 18:56 UTC
		{
			name:      "ist_rec24_1856utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 24, 18, 56, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "ist_rec24_1856utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 24, 18, 56, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		// Asia/Kolkata 00:26 IST, recorded 2 days earlier in UTC at 18:56 UTC
		{
			name:      "ist_rec23_1856utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 23, 18, 56, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "ist_rec23_1856utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 23, 18, 56, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		// Asia/Kolkata 00:26 IST, recorded at 2026-12-24 12:00 UTC (same day in UTC & IST)
		{
			name:      "ist_rec24_1200utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "ist_rec24_1200utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "ist_rec24_1200utc_clocktwice_nextday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-25", resp: "N1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-27"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		{
			name:      "ist_rec24_1200utc_clockonce_nextday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-25", resp: "N1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-27"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		// Asia/Kolkata 00:26 IST, recorded at 2026-12-23 12:00 UTC (2 days earlier in UTC)
		{
			name:      "ist_rec23_1200utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "ist_rec23_1200utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "ist_rec23_1200utc_clocktwice_nextday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-24", resp: "N1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-27"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		{
			name:      "ist_rec23_1200utc_clockonce_nextday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-24", resp: "N1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-27"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		// America/New_York mirror: 2026-12-25 22:30 EST = 2026-12-26 03:30 UTC (UTC 1 day ahead of EST)
		{
			name:      "est_rec24_1200utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-24"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "est_rec24_1200utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-24"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "est_rec24_1200utc_clocktwice_nextday",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-25", resp: "N1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-26"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		{
			name:      "est_rec24_0330utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 24, 3, 30, 0, 0, time.UTC), // 2026-12-23 22:30 EST
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "est_rec24_0330utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 24, 3, 30, 0, 0, time.UTC), // 2026-12-23 22:30 EST
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		// Unused exact recording N1 beats spent N0 when Call 2 equals N1 directly.
		{
			name:      "est_rec24_1200utc_unused_exact_beats_spent",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-25", resp: "N1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25"},
			wantResps: []string{"N0", "N1"},
		},
		{
			name:      "est_rec23_1200utc_clocktwice_prevday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-24"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "est_rec23_1200utc_clockonce_prevday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-22", resp: "N-1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-24"},
			wantResps: []string{"N0", "N0", "N-1"},
		},
		{
			name:      "est_rec23_1200utc_clocktwice_nextday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-24", resp: "N1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-26"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		{
			name:      "est_rec23_1200utc_clockonce_nextday",
			recAt:     time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			replayNow: estNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "N0"},
				{day: "2026-12-24", resp: "N1"},
			},
			askDays:   []string{"2026-12-25", "2026-12-25", "2026-12-26"},
			wantResps: []string{"N0", "N0", "N1"},
		},
		// Zone tie: UTC fit and local-zone fit count equal, so recorded order decides.
		{
			name:      "zone_tie_utc_first_recorded_order_wins",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "utc-fit-first"},    // +1d in UTC -> matches 2026-12-25
				{day: "2026-12-23", resp: "local-fit-second"}, // +2d in IST -> matches 2026-12-25
			},
			askDays:   []string{"2026-12-25"},
			wantResps: []string{"utc-fit-first"},
		},
		{
			name:      "zone_tie_local_first_recorded_order_wins",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-23", resp: "local-fit-first"}, // +2d in IST -> matches 2026-12-25
				{day: "2026-12-24", resp: "utc-fit-second"},  // +1d in UTC -> matches 2026-12-25
			},
			askDays:   []string{"2026-12-25"},
			wantResps: []string{"local-fit-first"},
		},
		// Unused recording beats a spent recording even when the spent one fits in UTC.
		{
			name:      "unused_local_fit_beats_spent_utc_fit",
			recAt:     time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
			replayNow: istNow,
			recs: []recSpec{
				{day: "2026-12-24", resp: "N0"},
				{day: "2026-12-23", resp: "N-1"},
			},
			askDays:   []string{"2026-12-26", "2026-12-25"},
			wantResps: []string{"N0", "N-1"},
		},
	}

	for _, tc := range cases {
		for _, prepared := range []bool{false, true} {
			mode := "text"
			if prepared {
				mode = "prepared"
			}
			t.Run(tc.name+"_"+mode, func(t *testing.T) {
				runSeq(t, tc.name+"-"+mode, prepared, tc.recAt, tc.replayNow, tc.recs, tc.askDays, tc.wantResps)
			})
		}
	}
}
