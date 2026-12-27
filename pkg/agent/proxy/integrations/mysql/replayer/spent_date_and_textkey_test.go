package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestMySQL_SpentReadCrossDayRefusal(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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
	stageOwn := func(t *testing.T, testName string, own []*models.Mock, recNow, replayNow time.Time, inbound []string) *proxy.MockManager {
		t.Helper()
		mm := makeExactTestMySQLManager(t, testName, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		for _, v := range inbound {
			ks.AddInbound(v)
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// 1. nightsfix2_read: 7 fixed days with fresh UUIDs. Round 1 serves night-0..night-6;
	// Round 2 (all 7 own mocks spent, new fresh UUIDs) must match each night to its own
	// spent recording (night-0..night-6), and an unrecorded 8th day must be refused.
	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run("nightsfix2_read_"+mode, func(t *testing.T) {
			recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
			replayNow := recNow.AddDate(0, 0, 1)
			const prepSQL = "SELECT stay_day FROM nightsfix2 WHERE req_id = ? AND stay_day = ?"

			own := make([]*models.Mock, 0, 7)
			for i := 0; i < 7; i++ {
				uid := fmt.Sprintf("4c7a9e12-8b3d-4f61-a508-%012d", i+1)
				day := recNow.AddDate(0, 0, i).Format("2006-01-02")
				info := fmt.Sprintf("night-%d", i)
				ts := recNow.Add(time.Duration(i+1) * time.Second)
				if prepared {
					mk := mkTestMySQLExecMock(t, fmt.Sprintf("nf2-p-%d", i), prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: day},
					}, info, ts, nil)
					mk.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
					own = append(own, mk)
				} else {
					q := fmt.Sprintf("SELECT stay_day FROM nightsfix2 WHERE req_id = '%s' AND stay_day = '%s'", uid, day)
					mk := mkTestMySQLQueryMock(t, fmt.Sprintf("nf2-q-%d", i), q, info, ts, nil, nil)
					mk.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
					own = append(own, mk)
				}
			}
			mm := stageOwn(t, "nightsfix2-"+mode, own, recNow, replayNow, nil)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}

			makeReq := func(uid, day string) mysql.Request {
				if prepared {
					return liveExec(
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
					)
				}
				return liveQ(fmt.Sprintf("SELECT stay_day FROM nightsfix2 WHERE req_id = '%s' AND stay_day = '%s'", uid, day))
			}

			// Round 1: must serve night-0..night-6 in order.
			for i := 0; i < 7; i++ {
				uid := fmt.Sprintf("9e1d4b82-6f3a-4c75-b209-%012d", i+100)
				day := recNow.AddDate(0, 0, i).Format("2006-01-02")
				want := fmt.Sprintf("night-%d", i)
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), makeReq(uid, day), mm, dc)
				if err != nil || !ok || okInfo(r) != want {
					t.Fatalf("round 1 day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, day, want, ok, okInfo(r), err, miss)
				}
			}

			// Round 2: all 7 mocks are spent; each day must receive its own night-i answer.
			for i := 0; i < 7; i++ {
				uid := fmt.Sprintf("7a2c5f91-3e8b-4d14-9c62-%012d", i+200)
				day := recNow.AddDate(0, 0, i).Format("2006-01-02")
				want := fmt.Sprintf("night-%d", i)
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), makeReq(uid, day), mm, dc)
				if err != nil || !ok || okInfo(r) != want {
					t.Fatalf("round 2 day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, day, want, ok, okInfo(r), err, miss)
				}
			}

			// Extra unrecorded day 7 after all 7 mocks are spent must be refused.
			extraDay := recNow.AddDate(0, 0, 7).Format("2006-01-02")
			rExtra, okExtra, _, errExtra := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("7a2c5f91-3e8b-4d14-9c62-000000000999", extraDay), mm, dc)
			if errExtra == nil && okExtra {
				t.Fatalf("round 2 unrecorded day (%s): want refused, got info=%q", extraDay, okInfo(rExtra))
			}
		})
	}

	// 2. codeonce_id_read: recorded today & yesterday (fixed code dates) with fresh UUIDs;
	// replayed asking today, today, yesterday with fresh UUIDs -> Call 3 must be refused.
	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run("codeonce_id_read_"+mode, func(t *testing.T) {
			recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
			replayNow := recNow.AddDate(0, 0, 1)
			dToday := recNow.Format("2006-01-02")
			dYest := recNow.AddDate(0, 0, -1).Format("2006-01-02")
			const prepSQL = "SELECT val FROM codeonce_items WHERE req_id = ? AND report_day = ?"

			var own []*models.Mock
			if prepared {
				own = []*models.Mock{
					mkTestMySQLExecMock(t, "co-p-0", prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
						{Type: uint16(mysql.FieldTypeString), Value: dToday},
					}, "own", recNow.Add(1*time.Second), nil),
					mkTestMySQLExecMock(t, "co-p-1", prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111102"},
						{Type: uint16(mysql.FieldTypeString), Value: dYest},
					}, "other", recNow.Add(2*time.Second), nil),
				}
			} else {
				own = []*models.Mock{
					mkTestMySQLQueryMock(t, "co-q-0", fmt.Sprintf("SELECT val FROM codeonce_items WHERE req_id = '11111111-1111-4111-8111-111111111101' AND report_day = '%s'", dToday), "own", recNow.Add(1*time.Second), nil, nil),
					mkTestMySQLQueryMock(t, "co-q-1", fmt.Sprintf("SELECT val FROM codeonce_items WHERE req_id = '11111111-1111-4111-8111-111111111102' AND report_day = '%s'", dYest), "other", recNow.Add(2*time.Second), nil, nil),
				}
			}
			mm := stageOwn(t, "codeonce-"+mode, own, recNow, replayNow, nil)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			makeReq := func(uid, day string) mysql.Request {
				if prepared {
					return liveExec(
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
					)
				}
				return liveQ(fmt.Sprintf("SELECT val FROM codeonce_items WHERE req_id = '%s' AND report_day = '%s'", uid, day))
			}

			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("22222222-2222-4222-8222-222222222201", dToday), mm, dc)
			if err1 != nil || !ok1 || okInfo(r1) != "own" {
				t.Fatalf("call 1 (today): want own, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("22222222-2222-4222-8222-222222222202", dToday), mm, dc)
			if err2 != nil || !ok2 || okInfo(r2) != "other" {
				t.Fatalf("call 2 (today): want other, got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
			}
			r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("22222222-2222-4222-8222-222222222203", dYest), mm, dc)
			if err3 == nil && ok3 {
				t.Fatalf("call 3 (yesterday): want refused, got info=%q", okInfo(r3))
			}
		})
	}

	// 3. clockonce_id_read: recorded today & yesterday with fresh UUIDs;
	// replayed 1 day later asking live today, live today, live yesterday -> own, other, refused.
	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run("clockonce_id_read_"+mode, func(t *testing.T) {
			recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
			replayNow := recNow.AddDate(0, 0, 1)
			recToday := recNow.Format("2006-01-02")
			recYest := recNow.AddDate(0, 0, -1).Format("2006-01-02")
			liveToday := replayNow.Format("2006-01-02")
			liveYest := replayNow.AddDate(0, 0, -1).Format("2006-01-02")
			const prepSQL = "SELECT val FROM clockonce_items WHERE req_id = ? AND report_day = ?"

			var own []*models.Mock
			if prepared {
				own = []*models.Mock{
					mkTestMySQLExecMock(t, "clk-p-0", prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "33333333-3333-4333-8333-333333333301"},
						{Type: uint16(mysql.FieldTypeString), Value: recToday},
					}, "own", recNow.Add(1*time.Second), nil),
					mkTestMySQLExecMock(t, "clk-p-1", prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "33333333-3333-4333-8333-333333333302"},
						{Type: uint16(mysql.FieldTypeString), Value: recYest},
					}, "other", recNow.Add(2*time.Second), nil),
				}
			} else {
				own = []*models.Mock{
					mkTestMySQLQueryMock(t, "clk-q-0", fmt.Sprintf("SELECT val FROM clockonce_items WHERE req_id = '33333333-3333-4333-8333-333333333301' AND report_day = '%s'", recToday), "own", recNow.Add(1*time.Second), nil, nil),
					mkTestMySQLQueryMock(t, "clk-q-1", fmt.Sprintf("SELECT val FROM clockonce_items WHERE req_id = '33333333-3333-4333-8333-333333333302' AND report_day = '%s'", recYest), "other", recNow.Add(2*time.Second), nil, nil),
				}
			}
			mm := stageOwn(t, "clockonce-"+mode, own, recNow, replayNow, nil)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			makeReq := func(uid, day string) mysql.Request {
				if prepared {
					return liveExec(
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
					)
				}
				return liveQ(fmt.Sprintf("SELECT val FROM clockonce_items WHERE req_id = '%s' AND report_day = '%s'", uid, day))
			}

			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("44444444-4444-4444-8444-444444444401", liveToday), mm, dc)
			if err1 != nil || !ok1 || okInfo(r1) != "own" {
				t.Fatalf("call 1 (live today): want own, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("44444444-4444-4444-8444-444444444402", liveToday), mm, dc)
			if err2 != nil || !ok2 || okInfo(r2) != "other" {
				t.Fatalf("call 2 (live today): want other, got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
			}
			r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("44444444-4444-4444-8444-444444444403", liveYest), mm, dc)
			if err3 == nil && ok3 {
				t.Fatalf("call 3 (live yesterday): want refused, got info=%q", okInfo(r3))
			}
		})
	}

	// 4. reqonce_id_read guard: recorded two dates with fresh UUIDs, inbound request
	// carries day 0 -> ownRepeats matches only the day 0 mock (len==1), so 3 calls
	// with fresh UUIDs still return own, own, own.
	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run("reqonce_id_read_"+mode, func(t *testing.T) {
			recNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			replayNow := recNow.AddDate(0, 0, 1)
			reqDay := "2026-11-10"
			otherDay := "2026-11-11"
			const prepSQL = "SELECT val FROM reqonce_items WHERE req_id = ? AND report_day = ?"

			var own []*models.Mock
			if prepared {
				m0 := mkTestMySQLExecMock(t, "rq-p-0", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "55555555-5555-4555-8555-555555555501"},
					{Type: uint16(mysql.FieldTypeString), Value: reqDay},
				}, "own", recNow.Add(1*time.Second), nil)
				m0.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				m1 := mkTestMySQLExecMock(t, "rq-p-1", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "55555555-5555-4555-8555-555555555502"},
					{Type: uint16(mysql.FieldTypeString), Value: otherDay},
				}, "other", recNow.Add(2*time.Second), nil)
				m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				own = []*models.Mock{m0, m1}
			} else {
				m0 := mkTestMySQLQueryMock(t, "rq-q-0", fmt.Sprintf("SELECT val FROM reqonce_items WHERE req_id = '55555555-5555-4555-8555-555555555501' AND report_day = '%s'", reqDay), "own", recNow.Add(1*time.Second), nil, nil)
				m0.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
				m1 := mkTestMySQLQueryMock(t, "rq-q-1", fmt.Sprintf("SELECT val FROM reqonce_items WHERE req_id = '55555555-5555-4555-8555-555555555502' AND report_day = '%s'", otherDay), "other", recNow.Add(2*time.Second), nil, nil)
				m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
				own = []*models.Mock{m0, m1}
			}
			mm := stageOwn(t, "reqonce-"+mode, own, recNow, replayNow, []string{reqDay})
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			makeReq := func(uid, day string) mysql.Request {
				if prepared {
					return liveExec(
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
					)
				}
				return liveQ(fmt.Sprintf("SELECT val FROM reqonce_items WHERE req_id = '%s' AND report_day = '%s'", uid, day))
			}

			for i := 0; i < 3; i++ {
				uid := fmt.Sprintf("66666666-6666-4666-8666-6666666666%02d", i+1)
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), makeReq(uid, reqDay), mm, dc)
				if err != nil || !ok || okInfo(r) != "own" {
					t.Fatalf("reqonce call %d: want own, got ok=%v info=%q err=%v miss=%s", i+1, ok, okInfo(r), err, miss)
				}
			}
		})
	}

	// 5. Same-day polling read with fresh UUIDs: two recorded timestamps on the same
	// calendar day must still repeat cleanly on an extra 3rd call.
	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run("same_day_polling_read_"+mode, func(t *testing.T) {
			recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			replayNow := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
			const prepSQL = "SELECT status FROM poll_jobs WHERE req_id = ? AND seen_at <= ?"

			var own []*models.Mock
			if prepared {
				m0 := mkTestMySQLExecMock(t, "poll-p-0", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "77777777-7777-4777-8777-777777777701"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:00:00"},
				}, "poll-0", recNow, nil)
				m0.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				m1 := mkTestMySQLExecMock(t, "poll-p-1", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "77777777-7777-4777-8777-777777777702"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 10:00:05"},
				}, "poll-1", recNow.Add(5*time.Second), nil)
				m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				own = []*models.Mock{m0, m1}
			} else {
				m0 := mkTestMySQLQueryMock(t, "poll-q-0", "SELECT status FROM poll_jobs WHERE req_id = '77777777-7777-4777-8777-777777777701' AND seen_at <= '2026-12-24 10:00:00'", "poll-0", recNow, nil, nil)
				m0.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
				m1 := mkTestMySQLQueryMock(t, "poll-q-1", "SELECT status FROM poll_jobs WHERE req_id = '77777777-7777-4777-8777-777777777702' AND seen_at <= '2026-12-24 10:00:05'", "poll-1", recNow.Add(5*time.Second), nil, nil)
				m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
				own = []*models.Mock{m0, m1}
			}
			mm := stageOwn(t, "sameday-poll-"+mode, own, recNow, replayNow, nil)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			makeReq := func(uid, ts string) mysql.Request {
				if prepared {
					return liveExec(
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
						mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: ts},
					)
				}
				return liveQ(fmt.Sprintf("SELECT status FROM poll_jobs WHERE req_id = '%s' AND seen_at <= '%s'", uid, ts))
			}

			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("88888888-8888-4888-8888-888888888801", "2026-12-25 11:00:00"), mm, dc)
			if err1 != nil || !ok1 || okInfo(r1) != "poll-0" {
				t.Fatalf("poll call 1: want poll-0, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("88888888-8888-4888-8888-888888888802", "2026-12-25 11:00:05"), mm, dc)
			if err2 != nil || !ok2 || okInfo(r2) != "poll-1" {
				t.Fatalf("poll call 2: want poll-1, got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
			}
			r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("88888888-8888-4888-8888-888888888803", "2026-12-25 11:00:10"), mm, dc)
			if err3 != nil || !ok3 || okInfo(r3) != "poll-1" {
				t.Fatalf("poll call 3 (same-day repeat): want poll-1, got ok=%v info=%q err=%v miss=%s", ok3, okInfo(r3), err3, miss3)
			}
		})
	}
}

func TestMySQL_SpentFixedDateRefusal(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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
	stageOwn := func(t *testing.T, testName string, own []*models.Mock, recNow, replayNow time.Time, inbound []string) *proxy.MockManager {
		t.Helper()
		mm := makeExactTestMySQLManager(t, testName, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		for _, v := range inbound {
			ks.AddInbound(v)
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	type fixmCase struct {
		name      string
		recDay    string
		nextDay   string
		shiftDays int
		withID    bool
		inbound   []string
	}
	cases := []fixmCase{
		{name: "fixm1d_table_birth_plain", recDay: "1990-04-12", nextDay: "1990-05-12", shiftDays: 1, withID: false},
		{name: "fixm1d_table_birth_id", recDay: "1990-04-12", nextDay: "1990-05-12", shiftDays: 1, withID: true},
		{name: "fixm1d_table_near_plain", recDay: "2026-11-15", nextDay: "2026-12-15", shiftDays: 1, withID: false},
		{name: "fixm1d_table_near_id", recDay: "2026-11-15", nextDay: "2026-12-15", shiftDays: 1, withID: true},
		{name: "fixm1d_table_future_plain", recDay: "2027-01-15", nextDay: "2027-02-15", shiftDays: 1, withID: false},
		{name: "fixm1d_table_future_id", recDay: "2027-01-15", nextDay: "2027-02-15", shiftDays: 1, withID: true},
		// 31 days later: 2027-02-15 - 2027-01-15 == 31 days == replayNow - recNow.
		// Call 1 consumes the single recording for its fixed date 2027-01-15; Call 2
		// asking 2027-02-15 must STILL be refused even though the gap equals 31 days.
		{name: "fixm31d_req_future_plain", recDay: "2027-01-15", nextDay: "2027-02-15", shiftDays: 31, withID: false, inbound: []string{"2027-01-15"}},
		{name: "fixm31d_table_future_plain", recDay: "2027-01-15", nextDay: "2027-02-15", shiftDays: 31, withID: false},
		{name: "fixm31d_table_near_id", recDay: "2026-11-15", nextDay: "2026-12-15", shiftDays: 31, withID: true},
	}

	for _, tc := range cases {
		for _, prepared := range []bool{false, true} {
			mode := "text"
			if prepared {
				mode = "prepared"
			}
			t.Run(tc.name+"_"+mode, func(t *testing.T) {
				recNow := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
				replayNow := recNow.AddDate(0, 0, tc.shiftDays)

				var prepSQL string
				if tc.withID {
					prepSQL = "SELECT val FROM fixed_dates WHERE req_id = ? AND due_day = ?"
				} else {
					prepSQL = "SELECT val FROM fixed_dates WHERE due_day = ?"
				}

				makeReq := func(uid, day string) mysql.Request {
					if prepared {
						if tc.withID {
							return liveExec(
								mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
								mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
							)
						}
						return liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day})
					}
					if tc.withID {
						return liveQ(fmt.Sprintf("SELECT val FROM fixed_dates WHERE req_id = '%s' AND due_day = '%s'", uid, day))
					}
					return liveQ(fmt.Sprintf("SELECT val FROM fixed_dates WHERE due_day = '%s'", day))
				}

				var own []*models.Mock
				recUID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa01"
				if prepared {
					if tc.withID {
						own = []*models.Mock{mkTestMySQLExecMock(t, "fm-p-0", prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: recUID},
							{Type: uint16(mysql.FieldTypeString), Value: tc.recDay},
						}, "fixed-ok", recNow.Add(1*time.Second), nil)}
					} else {
						own = []*models.Mock{mkTestMySQLExecMock(t, "fm-p-0", prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tc.recDay},
						}, "fixed-ok", recNow.Add(1*time.Second), nil)}
					}
				} else {
					if tc.withID {
						own = []*models.Mock{mkTestMySQLQueryMock(t, "fm-q-0", fmt.Sprintf("SELECT val FROM fixed_dates WHERE req_id = '%s' AND due_day = '%s'", recUID, tc.recDay), "fixed-ok", recNow.Add(1*time.Second), nil, nil)}
					} else {
						own = []*models.Mock{mkTestMySQLQueryMock(t, "fm-q-0", fmt.Sprintf("SELECT val FROM fixed_dates WHERE due_day = '%s'", tc.recDay), "fixed-ok", recNow.Add(1*time.Second), nil, nil)}
					}
				}

				mm := stageOwn(t, tc.name+"-"+mode, own, recNow, replayNow, tc.inbound)
				var dc *wire.DecodeContext
				if prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				}

				// Call 1 asks the recorded fixed date -> must answer and consume the recording.
				r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbb01", tc.recDay), mm, dc)
				if err1 != nil || !ok1 || okInfo(r1) != "fixed-ok" {
					t.Fatalf("call 1 (%s): want fixed-ok, got ok=%v info=%q err=%v miss=%s", tc.recDay, ok1, okInfo(r1), err1, miss1)
				}

				// Call 2 asks another month after the single recording is spent -> must be refused.
				r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbb02", tc.nextDay), mm, dc)
				if err2 == nil && ok2 {
					t.Fatalf("call 2 (%s after spent %s): want refused, got info=%q", tc.nextDay, tc.recDay, okInfo(r2))
				}
			})
		}
	}
}

func TestMySQL_DelimitedEmbeddedDateTextKeys(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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
	stageOutside := func(t *testing.T, mocks []*models.Mock, recNow, replayNow time.Time) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetFilteredMocks(mocks)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recNow.Add(time.Hour))
		mm.SetMocksWithWindow(nil, mocks, time.Time{}, time.Time{})
		mm.SetExactMatching(true)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	type keySpec struct {
		name   string
		format func(time.Time) string
	}
	keySpecs := []keySpec{
		{
			name:   "visits_iso",
			format: func(d time.Time) string { return "visits:" + d.Format("2006-01-02") },
		},
		{
			name:   "stats_compact",
			format: func(d time.Time) string { return "stats:" + d.Format("20060102") },
		},
		{
			name:   "visits_user7_iso",
			format: func(d time.Time) string { return "visits:user-7:" + d.Format("2006-01-02") },
		},
	}

	recNow := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	replayNow := recNow.AddDate(0, 0, 1)
	const prepSQL = "SELECT val FROM daily_kv WHERE k = ?"

	// 12 combinations: 3 key formats x 2 orders (ty_out, yt_out) x 2 protocols (COM_QUERY, COM_STMT_EXECUTE).
	for _, ks := range keySpecs {
		for _, order := range []string{"ty_out", "yt_out"} {
			for _, prepared := range []bool{false, true} {
				proto := "text"
				if prepared {
					proto = "prepared"
				}
				name := fmt.Sprintf("%s_%s_%s", ks.name, order, proto)
				t.Run(name, func(t *testing.T) {
					recTodayKey := ks.format(recNow)
					recYestKey := ks.format(recNow.AddDate(0, 0, -1))
					liveTodayKey := ks.format(replayNow)
					liveYestKey := ks.format(replayNow.AddDate(0, 0, -1))

					mkMock := func(mName, key, info string, ts time.Time) *models.Mock {
						var m *models.Mock
						if prepared {
							m = mkTestMySQLExecMock(t, mName, prepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: key},
							}, info, ts, nil)
						} else {
							m = mkTestMySQLQueryMock(t, mName, fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", key), info, ts, nil, nil)
						}
						m.TestModeInfo.Lifetime = models.LifetimeSession
						return m
					}
					makeReq := func(key string) mysql.Request {
						if prepared {
							return liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: key})
						}
						return liveQ(fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", key))
					}

					var mocks []*models.Mock
					var callKeys, wantInfos []string
					if order == "ty_out" {
						mocks = []*models.Mock{
							mkMock("tk-t0", recTodayKey, "D0", recNow.Add(1*time.Second)),
							mkMock("tk-tm1", recYestKey, "D-1", recNow.Add(2*time.Second)),
						}
						callKeys = []string{liveTodayKey, liveYestKey}
						wantInfos = []string{"D0", "D-1"}
					} else {
						mocks = []*models.Mock{
							mkMock("tk-tm1", recYestKey, "D-1", recNow.Add(1*time.Second)),
							mkMock("tk-t0", recTodayKey, "D0", recNow.Add(2*time.Second)),
						}
						callKeys = []string{liveYestKey, liveTodayKey}
						wantInfos = []string{"D-1", "D0"}
					}

					mm := stageOutside(t, mocks, recNow, replayNow)
					var dc *wire.DecodeContext
					if prepared {
						dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
					}
					for i := range callKeys {
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), makeReq(callKeys[i]), mm, dc)
						if err != nil || !ok || okInfo(r) != wantInfos[i] {
							t.Fatalf("%s call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", name, i, callKeys[i], wantInfos[i], ok, okInfo(r), err, miss)
						}
					}
				})
			}
		}
	}

	// Same-day replay keeps exact match without shifting to another day.
	for _, prepared := range []bool{false, true} {
		proto := "text"
		if prepared {
			proto = "prepared"
		}
		t.Run("same_day_exact_"+proto, func(t *testing.T) {
			sameDayNow := recNow.Add(3 * time.Hour)
			recTodayKey := "visits:" + recNow.Format("2006-01-02")
			recYestKey := "visits:" + recNow.AddDate(0, 0, -1).Format("2006-01-02")

			var mocks []*models.Mock
			if prepared {
				m0 := mkTestMySQLExecMock(t, "sd-tm1", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recYestKey}}, "D-1", recNow.Add(1*time.Second), nil)
				m1 := mkTestMySQLExecMock(t, "sd-t0", prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recTodayKey}}, "D0", recNow.Add(2*time.Second), nil)
				m0.TestModeInfo.Lifetime = models.LifetimeSession
				m1.TestModeInfo.Lifetime = models.LifetimeSession
				mocks = []*models.Mock{m0, m1}
			} else {
				m0 := mkTestMySQLQueryMock(t, "sd-tm1", fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", recYestKey), "D-1", recNow.Add(1*time.Second), nil, nil)
				m1 := mkTestMySQLQueryMock(t, "sd-t0", fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", recTodayKey), "D0", recNow.Add(2*time.Second), nil, nil)
				m0.TestModeInfo.Lifetime = models.LifetimeSession
				m1.TestModeInfo.Lifetime = models.LifetimeSession
				mocks = []*models.Mock{m0, m1}
			}
			mm := stageOutside(t, mocks, recNow, sameDayNow)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			req := liveQ(fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", recTodayKey))
			if prepared {
				req = liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: recTodayKey})
			}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okInfo(r) != "D0" {
				t.Fatalf("same-day exact %s: want D0, got ok=%v info=%q err=%v miss=%s", proto, ok, okInfo(r), err, miss)
			}
		})
	}

	// Negative guards: differing prefix or suffix around embedded calendar dates must
	// never satisfy strict clock-distance override ahead of an exact match.
	for _, tc := range []struct {
		name         string
		otherPrefixK string
		exactK       string
	}{
		{"different_prefix", "visits:user-8:2026-12-23", "visits:user-7:2026-12-24"},
		{"different_suffix", "visits:2026-12-23:us", "visits:2026-12-24:eu"},
	} {
		for _, prepared := range []bool{false, true} {
			proto := "text"
			if prepared {
				proto = "prepared"
			}
			t.Run("negative_"+tc.name+"_"+proto, func(t *testing.T) {
				var mOther, mExact *models.Mock
				var req mysql.Request
				var dc *wire.DecodeContext
				if prepared {
					mOther = mkTestMySQLExecMock(t, "neg-other-"+tc.name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tc.otherPrefixK},
					}, "wrong", recNow.Add(1*time.Second), nil)
					mExact = mkTestMySQLExecMock(t, "neg-exact-"+tc.name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tc.exactK},
					}, "exact-ok", recNow.Add(2*time.Second), nil)
					req = liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: tc.exactK})
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				} else {
					mOther = mkTestMySQLQueryMock(t, "neg-other-"+tc.name, fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", tc.otherPrefixK), "wrong", recNow.Add(1*time.Second), nil, nil)
					mExact = mkTestMySQLQueryMock(t, "neg-exact-"+tc.name, fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", tc.exactK), "exact-ok", recNow.Add(2*time.Second), nil, nil)
					req = liveQ(fmt.Sprintf("SELECT val FROM daily_kv WHERE k = '%s'", tc.exactK))
				}
				mOther.TestModeInfo.Lifetime = models.LifetimeSession
				mExact.TestModeInfo.Lifetime = models.LifetimeSession
				mm := stageOutside(t, []*models.Mock{mOther, mExact}, recNow, replayNow)
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || okInfo(r) != "exact-ok" {
					t.Fatalf("%s (%s): want exact-ok (must not override with mismatched prefix/suffix), got ok=%v info=%q err=%v miss=%s", tc.name, proto, ok, okInfo(r), err, miss)
				}
			})
		}
	}
}

func TestMySQL_NightsFixParReverseOrder(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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
	stageOwn := func(t *testing.T, testName string, own []*models.Mock, recNow, replayNow time.Time) *proxy.MockManager {
		t.Helper()
		mm := makeExactTestMySQLManager(t, testName, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	recNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := recNow.AddDate(0, 0, 1)
	fixDays := []string{"2027-02-23", "2027-02-24", "2027-02-25", "2027-02-26", "2027-02-27", "2027-02-28", "2027-03-01"}

	// nightsfixpar: 7 far fixed dates (>31 days from clock) asked in reverse order
	// one day after recording. Exact-equal unspent recording must win over the
	// neighboring day at +1d for both reads and writes, plain and with fresh UUIDs,
	// text and prepared.
	for _, isWrite := range []bool{false, true} {
		for _, withID := range []bool{false, true} {
			for _, prepared := range []bool{false, true} {
				op := "read"
				if isWrite {
					op = "write"
				}
				shape := "plain"
				if withID {
					shape = "id"
				}
				proto := "text"
				if prepared {
					proto = "prepared"
				}
				name := fmt.Sprintf("nightsfixpar_%s_%s_%s", op, shape, proto)
				t.Run(name, func(t *testing.T) {
					var prepSQL string
					switch {
					case isWrite && withID:
						prepSQL = "UPDATE stay_nights SET booking = ? WHERE stay_day = ?"
					case isWrite && !withID:
						prepSQL = "UPDATE stay_nights SET hits = hits + 1 WHERE stay_day = ?"
					case !isWrite && withID:
						prepSQL = "SELECT val FROM stay_nights WHERE req_id = ? AND stay_day = ?"
					default:
						prepSQL = "SELECT val FROM stay_nights WHERE stay_day = ?"
					}
					mkSQL := func(uid, day string) string {
						switch {
						case isWrite && withID:
							return fmt.Sprintf("UPDATE stay_nights SET booking = '%s' WHERE stay_day = '%s'", uid, day)
						case isWrite && !withID:
							return fmt.Sprintf("UPDATE stay_nights SET hits = hits + 1 WHERE stay_day = '%s'", day)
						case !isWrite && withID:
							return fmt.Sprintf("SELECT val FROM stay_nights WHERE req_id = '%s' AND stay_day = '%s'", uid, day)
						default:
							return fmt.Sprintf("SELECT val FROM stay_nights WHERE stay_day = '%s'", day)
						}
					}
					mkReq := func(uid, day string) mysql.Request {
						if prepared {
							if withID {
								return liveExec(
									mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
									mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
								)
							}
							return liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day})
						}
						return liveQ(mkSQL(uid, day))
					}

					own := make([]*models.Mock, 0, len(fixDays))
					for i, day := range fixDays {
						uid := fmt.Sprintf("33333333-3333-4333-8333-3333333333%02d", i)
						info := fmt.Sprintf("N%d", i)
						ts := recNow.Add(time.Duration(i+1) * time.Second)
						if prepared {
							if withID {
								own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("nfp-%d", i), prepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: uid},
									{Type: uint16(mysql.FieldTypeString), Value: day},
								}, info, ts, nil))
							} else {
								own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("nfp-%d", i), prepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: day},
								}, info, ts, nil))
							}
						} else {
							own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("nfp-%d", i), mkSQL(uid, day), info, ts, nil, nil))
						}
					}
					mm := stageOwn(t, name, own, recNow, replayNow)
					var dc *wire.DecodeContext
					if prepared {
						dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
					}
					for i := len(fixDays) - 1; i >= 0; i-- {
						uid := fmt.Sprintf("44444444-4444-4444-8444-4444444444%02d", i)
						want := fmt.Sprintf("N%d", i)
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(uid, fixDays[i]), mm, dc)
						if err != nil || !ok || okInfo(r) != want {
							t.Fatalf("%s day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", name, i, fixDays[i], want, ok, okInfo(r), err, miss)
						}
					}
				})
			}
		}
	}

	// Positive guard: nightspar (7 near-clock dates today+0..today+6) asked in
	// reverse order at +1d must still shift to each same-clock-distance recording.
	for _, isWrite := range []bool{false, true} {
		for _, prepared := range []bool{false, true} {
			op := "read"
			if isWrite {
				op = "write"
			}
			proto := "text"
			if prepared {
				proto = "prepared"
			}
			name := fmt.Sprintf("nightspar_near_clock_%s_%s", op, proto)
			t.Run(name, func(t *testing.T) {
				prepSQL := "SELECT val FROM mov_nights WHERE req_id = ? AND stay_day = ?"
				if isWrite {
					prepSQL = "UPDATE mov_nights SET booking = ? WHERE stay_day = ?"
				}
				mkSQL := func(uid, day string) string {
					if isWrite {
						return fmt.Sprintf("UPDATE mov_nights SET booking = '%s' WHERE stay_day = '%s'", uid, day)
					}
					return fmt.Sprintf("SELECT val FROM mov_nights WHERE req_id = '%s' AND stay_day = '%s'", uid, day)
				}
				mkReq := func(uid, day string) mysql.Request {
					if prepared {
						return liveExec(
							mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
							mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
						)
					}
					return liveQ(mkSQL(uid, day))
				}
				own := make([]*models.Mock, 0, 7)
				for i := 0; i < 7; i++ {
					day := recNow.AddDate(0, 0, i).Format("2006-01-02")
					uid := fmt.Sprintf("55555555-5555-4555-8555-5555555555%02d", i)
					info := fmt.Sprintf("N%d", i)
					ts := recNow.Add(time.Duration(i+1) * time.Second)
					if prepared {
						own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("np-%d", i), prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: uid},
							{Type: uint16(mysql.FieldTypeString), Value: day},
						}, info, ts, nil))
					} else {
						own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("np-%d", i), mkSQL(uid, day), info, ts, nil, nil))
					}
				}
				mm := stageOwn(t, name, own, recNow, replayNow)
				var dc *wire.DecodeContext
				if prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				}
				for i := 6; i >= 0; i-- {
					liveDay := replayNow.AddDate(0, 0, i).Format("2006-01-02")
					uid := fmt.Sprintf("66666666-6666-4666-8666-6666666666%02d", i)
					want := fmt.Sprintf("N%d", i)
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(uid, liveDay), mm, dc)
					if err != nil || !ok || okInfo(r) != want {
						t.Fatalf("%s live day %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", name, i, liveDay, want, ok, okInfo(r), err, miss)
					}
				}
			})
		}
	}
}

func TestMySQL_MonthOldFirstAndPeriodBoundaries(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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
	stageOwn := func(t *testing.T, testName string, own []*models.Mock, recNow, replayNow time.Time) *proxy.MockManager {
		t.Helper()
		mm := makeExactTestMySQLManager(t, testName, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	type monthCase struct {
		name      string
		recNow    time.Time
		replayNow time.Time
		recDays   []string
		liveDays  []string
		wantInfos []string
	}
	// Real January 53-day calendar month boundary cases + 3-day billing month cases.
	cases := []monthCase{
		{
			name:      "cal31d_jan_old_first_two_months",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC),
			recDays:   []string{"2026-11-01", "2026-12-01"},
			liveDays:  []string{"2026-12-01", "2027-01-01"},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "cal31d_jan_only_previous_month",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC),
			recDays:   []string{"2026-12-01", "2026-11-01"},
			liveDays:  []string{"2026-12-01"},
			wantInfos: []string{"M0"},
		},
		{
			name:      "cal31d_jan_three_months_old_first",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC),
			recDays:   []string{"2026-10-01", "2026-11-01", "2026-12-01"},
			liveDays:  []string{"2026-11-01", "2026-12-01", "2027-01-01"},
			wantInfos: []string{"M0", "M1", "M2"},
		},
		{
			name:      "billing3d_old_first_two_months",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC),
			recDays:   []string{"2026-10-26", "2026-11-26"},
			liveDays:  []string{"2026-11-26", "2026-12-26"},
			wantInfos: []string{"M0", "M1"},
		},
	}

	for _, tc := range cases {
		for _, isDelete := range []bool{false, true} {
			for _, withID := range []bool{false, true} {
				for _, prepared := range []bool{false, true} {
					op := "read"
					if isDelete {
						op = "delete"
					}
					shape := "plain"
					if withID {
						shape = "id"
					}
					proto := "text"
					if prepared {
						proto = "prepared"
					}
					name := fmt.Sprintf("%s_%s_%s_%s", tc.name, op, shape, proto)
					t.Run(name, func(t *testing.T) {
						var prepSQL string
						switch {
						case isDelete && withID:
							prepSQL = "DELETE FROM billing_periods WHERE req_id = ? AND period_start = ?"
						case isDelete && !withID:
							prepSQL = "DELETE FROM billing_periods WHERE period_start = ?"
						case !isDelete && withID:
							prepSQL = "SELECT val FROM billing_periods WHERE req_id = ? AND period_start = ?"
						default:
							prepSQL = "SELECT val FROM billing_periods WHERE period_start = ?"
						}
						mkSQL := func(uid, day string) string {
							switch {
							case isDelete && withID:
								return fmt.Sprintf("DELETE FROM billing_periods WHERE req_id = '%s' AND period_start = '%s'", uid, day)
							case isDelete && !withID:
								return fmt.Sprintf("DELETE FROM billing_periods WHERE period_start = '%s'", day)
							case !isDelete && withID:
								return fmt.Sprintf("SELECT val FROM billing_periods WHERE req_id = '%s' AND period_start = '%s'", uid, day)
							default:
								return fmt.Sprintf("SELECT val FROM billing_periods WHERE period_start = '%s'", day)
							}
						}
						mkReq := func(uid, day string) mysql.Request {
							if prepared {
								if withID {
									return liveExec(
										mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid},
										mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day},
									)
								}
								return liveExec(mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day})
							}
							return liveQ(mkSQL(uid, day))
						}
						own := make([]*models.Mock, 0, len(tc.recDays))
						for i, d := range tc.recDays {
							uid := fmt.Sprintf("77777777-7777-4777-8777-7777777777%02d", i)
							info := fmt.Sprintf("M%d", i)
							ts := tc.recNow.Add(time.Duration(i+1) * time.Second)
							if prepared {
								if withID {
									own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("mo-%d", i), prepSQL, []mysql.Parameter{
										{Type: uint16(mysql.FieldTypeString), Value: uid},
										{Type: uint16(mysql.FieldTypeString), Value: d},
									}, info, ts, nil))
								} else {
									own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("mo-%d", i), prepSQL, []mysql.Parameter{
										{Type: uint16(mysql.FieldTypeString), Value: d},
									}, info, ts, nil))
								}
							} else {
								own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("mo-%d", i), mkSQL(uid, d), info, ts, nil, nil))
							}
						}
						mm := stageOwn(t, name, own, tc.recNow, tc.replayNow)
						var dc *wire.DecodeContext
						if prepared {
							dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
						}
						for i, d := range tc.liveDays {
							uid := fmt.Sprintf("88888888-8888-4888-8888-8888888888%02d", i)
							r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(uid, d), mm, dc)
							if err != nil || !ok || okInfo(r) != tc.wantInfos[i] {
								t.Fatalf("%s call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", name, i, d, tc.wantInfos[i], ok, okInfo(r), err, miss)
							}
						}
					})
				}
			}
		}
	}
}

func TestMySQL_NoiseAdmittedNonDynamicValRanksByDiffCount(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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
	recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Two noise-admitted non-dynamicval recordings where the second has fewer
	// differing values (1 diff, 2 equal) than the first (2 diffs, 1 equal).
	// Ranking must choose the closer second recording instead of FIFO first.
	for _, prepared := range []bool{false, true} {
		proto := "text"
		if prepared {
			proto = "prepared"
		}
		t.Run("closer_noise_admitted_beats_fifo_"+proto, func(t *testing.T) {
			const prepSQL = "SELECT val FROM accounts WHERE status = ? AND region = ? AND tier = ?"
			var own []*models.Mock
			if prepared {
				m0 := mkTestMySQLExecMock(t, "na-p-0", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "draft"},
					{Type: uint16(mysql.FieldTypeString), Value: "us"},
					{Type: uint16(mysql.FieldTypeString), Value: "pro"},
				}, "farther-fifo", recNow.Add(1*time.Second), nil)
				m1 := mkTestMySQLExecMock(t, "na-p-1", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "draft"},
					{Type: uint16(mysql.FieldTypeString), Value: "eu"},
					{Type: uint16(mysql.FieldTypeString), Value: "pro"},
				}, "closer-second", recNow.Add(2*time.Second), nil)
				m0.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil, "body.parameters.1.value": nil}
				m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil, "body.parameters.1.value": nil}
				own = []*models.Mock{m0, m1}
			} else {
				m0 := mkTestMySQLQueryMock(t, "na-q-0", "SELECT val FROM accounts WHERE status = 'draft' AND region = 'us' AND tier = 'pro'", "farther-fifo", recNow.Add(1*time.Second), nil, nil)
				m1 := mkTestMySQLQueryMock(t, "na-q-1", "SELECT val FROM accounts WHERE status = 'draft' AND region = 'eu' AND tier = 'pro'", "closer-second", recNow.Add(2*time.Second), nil, nil)
				m0.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": nil, "body.query.literals.1": nil}
				m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": nil, "body.query.literals.1": nil}
				own = []*models.Mock{m0, m1}
			}
			mm := makeExactTestMySQLManager(t, "noise-rank-"+proto, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), recNow)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			var dc *wire.DecodeContext
			var req mysql.Request
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
				req = liveExec(
					mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "published"},
					mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "eu"},
					mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "pro"},
				)
			} else {
				req = liveQ("SELECT val FROM accounts WHERE status = 'published' AND region = 'eu' AND tier = 'pro'")
			}
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okInfo(r) != "closer-second" {
				t.Fatalf("closer noise-admitted (%s): want closer-second, got ok=%v info=%q err=%v miss=%s", proto, ok, okInfo(r), err, miss)
			}
		})
	}
}

// TestMySQL_WeekOldFirstAndNights7Coexistence verifies that restoring week
// boundary matching serves last-week-first then this-week (both plain and with
// fresh UUIDs, start and range, read and delete, text and prepared) across
// non-whole-week clock shifts (+3d and +5d) while exact clock distance (+3d)
// still strictly outranks a coincident weekday boundary (+7d Saturday) on
// 7-night shifted sweeps.
func TestMySQL_WeekOldFirstAndNights7Coexistence(t *testing.T) {
	ctx := context.Background()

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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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

	type weekCase struct {
		name      string
		recNow    time.Time
		replayNow time.Time
		recPairs  [][2]string
		livePairs [][2]string
	}
	weekCases := []weekCase{
		{
			// Recorded Fri Dec 25, replayed Mon Dec 28 (+3d); Monday weeks.
			name:      "weeks_3d_fri_to_mon",
			recNow:    time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
			recPairs:  [][2]string{{"2026-12-14", "2026-12-21"}, {"2026-12-21", "2026-12-28"}},
			livePairs: [][2]string{{"2026-12-21", "2026-12-28"}, {"2026-12-28", "2027-01-04"}},
		},
		{
			// Recorded Tue Dec 22, replayed Fri Dec 25 (+3d); Friday billing weeks.
			name:      "weeks_3d_tue_to_fri_billing",
			recNow:    time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
			recPairs:  [][2]string{{"2026-12-11", "2026-12-18"}, {"2026-12-18", "2026-12-25"}},
			livePairs: [][2]string{{"2026-12-18", "2026-12-25"}, {"2026-12-25", "2027-01-01"}},
		},
		{
			// Recorded Sun Dec 27, replayed Fri Jan 01 (+5d); Monday weeks.
			name:      "weeks_cal5d_sun_to_fri",
			recNow:    time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
			recPairs:  [][2]string{{"2026-12-14", "2026-12-21"}, {"2026-12-21", "2026-12-28"}},
			livePairs: [][2]string{{"2026-12-21", "2026-12-28"}, {"2026-12-28", "2027-01-04"}},
		},
	}

	for _, wc := range weekCases {
		for _, withID := range []bool{false, true} {
			for _, isRange := range []bool{false, true} {
				for _, isDelete := range []bool{false, true} {
					for _, prepared := range []bool{false, true} {
						idTag := "plain"
						if withID {
							idTag = "id"
						}
						formTag := "start"
						if isRange {
							formTag = "range"
						}
						opTag := "read"
						if isDelete {
							opTag = "delete"
						}
						protoTag := "text"
						if prepared {
							protoTag = "prep"
						}
						t.Run(fmt.Sprintf("%s_%s_%s_%s_%s", wc.name, formTag, idTag, opTag, protoTag), func(t *testing.T) {
							var prepSQL string
							verb := "SELECT val FROM w_events"
							if isDelete {
								verb = "DELETE FROM w_events"
							}
							switch {
							case withID && isRange:
								prepSQL = verb + " WHERE req_id = ? AND wk_from = ? AND wk_to = ?"
							case withID && !isRange:
								prepSQL = verb + " WHERE req_id = ? AND wk_from = ?"
							case !withID && isRange:
								prepSQL = verb + " WHERE wk_from = ? AND wk_to = ?"
							default:
								prepSQL = verb + " WHERE wk_from = ?"
							}
							buildQ := func(uid string, pair [2]string) string {
								switch {
								case withID && isRange:
									return fmt.Sprintf("%s WHERE req_id = '%s' AND wk_from = '%s' AND wk_to = '%s'", verb, uid, pair[0], pair[1])
								case withID && !isRange:
									return fmt.Sprintf("%s WHERE req_id = '%s' AND wk_from = '%s'", verb, uid, pair[0])
								case !withID && isRange:
									return fmt.Sprintf("%s WHERE wk_from = '%s' AND wk_to = '%s'", verb, pair[0], pair[1])
								default:
									return fmt.Sprintf("%s WHERE wk_from = '%s'", verb, pair[0])
								}
							}
							buildParams := func(uid string, pair [2]string) []mysql.Parameter {
								var ps []mysql.Parameter
								if withID {
									ps = append(ps, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: uid})
								}
								ps = append(ps, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: pair[0]})
								if isRange {
									ps = append(ps, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: pair[1]})
								}
								return ps
							}

							own := make([]*models.Mock, 0, 2)
							for i, pair := range wc.recPairs {
								uid := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
								info := fmt.Sprintf("W%d", i)
								ts := wc.recNow.Add(time.Duration(i+1) * time.Second)
								if prepared {
									own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("wk-%d", i), prepSQL, buildParams(uid, pair), info, ts, nil))
								} else {
									own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("wk-%d", i), buildQ(uid, pair), info, ts, nil, nil))
								}
							}
							mm := makeExactTestMySQLManager(t, "wk-"+t.Name(), own, nil, own, wc.recNow.Add(-time.Minute), wc.recNow.Add(time.Hour), wc.replayNow)
							ks := dynamicval.NewKnownSet()
							ks.Freeze()
							mm.SetInboundOrigin(ks, false)
							var dc *wire.DecodeContext
							if prepared {
								dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
							}
							for i, pair := range wc.livePairs {
								uid := fmt.Sprintf("99999999-8888-4777-8666-%012d", i+1)
								var req mysql.Request
								if prepared {
									req = liveExec(buildParams(uid, pair)...)
								} else {
									req = liveQ(buildQ(uid, pair))
								}
								want := fmt.Sprintf("W%d", i)
								r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
								if err != nil || !ok || okInfo(r) != want {
									t.Fatalf("call %d (%v): want %s, got ok=%v info=%q err=%v miss=%s", i, pair, want, ok, okInfo(r), err, miss)
								}
							}
						})
					}
				}
			}
		}
	}

	// Coexistence guard: 7 nights recorded Dec 24..Dec 30 at 2026-12-30 12:00Z,
	// replayed +3d at 2027-01-02 12:00Z. Asking 2027-01-02 (Saturday) must hit
	// night-row-6 (Dec 30, exact +3d), NEVER night-row-2 (Dec 26, Saturday +7d).
	for _, outside := range []bool{false, true} {
		for _, withID := range []bool{false, true} {
			for _, prepared := range []bool{false, true} {
				locTag := "in"
				if outside {
					locTag = "out"
				}
				idTag := "plain"
				if withID {
					idTag = "id"
				}
				protoTag := "text"
				if prepared {
					protoTag = "prep"
				}
				t.Run(fmt.Sprintf("nights7_3d_exact_beats_sat_%s_%s_%s", locTag, idTag, protoTag), func(t *testing.T) {
					recNow := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
					replayNow := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
					prepSQL := "SELECT stay_day FROM nights WHERE stay_day = ?"
					if withID {
						prepSQL = "SELECT stay_day FROM nights WHERE req_id = ? AND stay_day = ?"
					}
					mocks := make([]*models.Mock, 0, 7)
					for i := 0; i < 7; i++ {
						uid := fmt.Sprintf("aaaa1111-2222-4333-8444-%012d", i+1)
						day := time.Date(2026, 12, 24+i, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
						info := fmt.Sprintf("night-row-%d", i)
						ts := recNow.Add(time.Duration(i+1) * time.Second)
						var m *models.Mock
						if prepared {
							ps := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: day}}
							if withID {
								ps = []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: uid},
									{Type: uint16(mysql.FieldTypeString), Value: day},
								}
							}
							m = mkTestMySQLExecMock(t, fmt.Sprintf("n7-%d", i), prepSQL, ps, info, ts, nil)
						} else {
							q := fmt.Sprintf("SELECT stay_day FROM nights WHERE stay_day = '%s'", day)
							if withID {
								q = fmt.Sprintf("SELECT stay_day FROM nights WHERE req_id = '%s' AND stay_day = '%s'", uid, day)
							}
							m = mkTestMySQLQueryMock(t, fmt.Sprintf("n7-%d", i), q, info, ts, nil, nil)
						}
						if outside {
							m.TestModeInfo.Lifetime = models.LifetimeSession
						}
						mocks = append(mocks, m)
					}
					var mm *proxy.MockManager
					if outside {
						mm = makeExactTestMySQLManager(t, "n7-out-"+t.Name(), nil, mocks, mocks, time.Time{}, time.Time{}, replayNow)
					} else {
						mm = makeExactTestMySQLManager(t, "n7-in-"+t.Name(), mocks, nil, mocks, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
					}
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					var dc *wire.DecodeContext
					if prepared {
						dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
					}
					liveDay := "2027-01-02"
					liveUID := "bbbb9999-8888-4777-8666-000000000099"
					var req mysql.Request
					if prepared {
						ps := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveDay}}
						if withID {
							ps = []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: liveUID},
								{Type: uint16(mysql.FieldTypeString), Value: liveDay},
							}
						}
						req = liveExec(ps...)
					} else {
						q := fmt.Sprintf("SELECT stay_day FROM nights WHERE stay_day = '%s'", liveDay)
						if withID {
							q = fmt.Sprintf("SELECT stay_day FROM nights WHERE req_id = '%s' AND stay_day = '%s'", liveUID, liveDay)
						}
						req = liveQ(q)
					}
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || okInfo(r) != "night-row-6" {
						t.Fatalf("live %s: want night-row-6, got ok=%v info=%q err=%v miss=%s", liveDay, ok, okInfo(r), err, miss)
					}
				})
			}
		}
	}
}

// TestMySQL_SamePeriodNoPhantomTZSwap verifies that recording and replaying
// inside the same UTC month or week (e.g. Dec 1 10:00Z -> Dec 2 10:00Z, or
// Mon 10:00Z -> Tue 10:00Z) never invents a period crossing via a distant
// UTC-12 / UTC+14 timezone offset: an equal unused [this, last] recording
// stays served first for both plain and ID-bearing text and prepared calls.
func TestMySQL_SamePeriodNoPhantomTZSwap(t *testing.T) {
	ctx := context.Background()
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
	liveExec := func(params ...mysql.Parameter) mysql.Request {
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

	cases := []struct {
		name      string
		recNow    time.Time
		replayNow time.Time
		thisDay   string
		lastDay   string
	}{
		{
			name:      "month_start_dec1_10z_to_dec2_10z",
			recNow:    time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
			thisDay:   "2026-12-01",
			lastDay:   "2026-11-01",
		},
		{
			name:      "month_end_dec24_to_dec31_11z",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC),
			thisDay:   "2026-12-31",
			lastDay:   "2026-11-30",
		},
		{
			name:      "week_start_mon_10z_to_tue_10z",
			recNow:    time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
			thisDay:   "2026-12-21",
			lastDay:   "2026-12-14",
		},
		{
			name:      "week_end_wed_to_sun_11z",
			recNow:    time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC),
			thisDay:   "2026-12-27",
			lastDay:   "2026-12-20",
		},
	}

	for _, tc := range cases {
		for _, withID := range []bool{false, true} {
			for _, prepared := range []bool{false, true} {
				idTag := "plain"
				if withID {
					idTag = "id"
				}
				protoTag := "text"
				if prepared {
					protoTag = "prep"
				}
				t.Run(fmt.Sprintf("%s_%s_%s", tc.name, idTag, protoTag), func(t *testing.T) {
					prepSQL := "SELECT val FROM dash_periods WHERE period_start = ?"
					if withID {
						prepSQL = "SELECT val FROM dash_periods WHERE req_id = ? AND period_start = ?"
					}
					mkQ := func(uid, day string) string {
						if withID {
							return fmt.Sprintf("SELECT val FROM dash_periods WHERE req_id = '%s' AND period_start = '%s'", uid, day)
						}
						return fmt.Sprintf("SELECT val FROM dash_periods WHERE period_start = '%s'", day)
					}
					mkP := func(uid, day string) []mysql.Parameter {
						if withID {
							return []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: uid},
								{Type: uint16(mysql.FieldTypeString), Value: day},
							}
						}
						return []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: day}}
					}
					var own []*models.Mock
					days := []string{tc.thisDay, tc.lastDay}
					infos := []string{"this-period", "last-period"}
					for i := range days {
						uid := fmt.Sprintf("10101010-2020-4030-8040-%012d", i+1)
						ts := tc.recNow.Add(time.Duration(i+1) * time.Second)
						if prepared {
							own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("sp-%d", i), prepSQL, mkP(uid, days[i]), infos[i], ts, nil))
						} else {
							own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("sp-%d", i), mkQ(uid, days[i]), infos[i], ts, nil, nil))
						}
					}
					mm := makeExactTestMySQLManager(t, "sp-"+t.Name(), own, nil, own, tc.recNow.Add(-time.Minute), tc.recNow.Add(time.Hour), tc.replayNow)
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					var dc *wire.DecodeContext
					if prepared {
						dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
					}
					for i := range days {
						uid := fmt.Sprintf("90909090-8080-4070-8060-%012d", i+1)
						var req mysql.Request
						if prepared {
							req = liveExec(mkP(uid, days[i])...)
						} else {
							req = liveQ(mkQ(uid, days[i]))
						}
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil || !ok || okInfo(r) != infos[i] {
							t.Fatalf("call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, days[i], infos[i], ok, okInfo(r), err, miss)
						}
					}
				})
			}
		}
	}
}

// TestMySQL_RankExecNoiseTierSkipsUnadmittedMock verifies that when a prepared
// statement falls back to noise-admitted ranking, an unadmitted candidate whose
// unmarked tenant column drifted is never ranked ahead of an admitted mock
// whose only drift is in a noise-marked column.
func TestMySQL_RankExecNoiseTierSkipsUnadmittedMock(t *testing.T) {
	ctx := context.Background()
	okInfo := func(r *mysql.Response) string {
		if r == nil {
			return ""
		}
		if okp, ok := r.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}
	const prepSQL = "SELECT val FROM tenant_orders WHERE tenant = ? AND note1 = ? AND note2 = ?"
	recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Mock B (recorded FIRST): unmarked tenant differs ('other_tenant'), but
	// note1 and note2 match live -> must be REJECTED by gate.allowsDrift.
	mUnadmitted := mkTestMySQLExecMock(t, "unadmitted-other-tenant", prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "other_tenant"},
		{Type: uint16(mysql.FieldTypeString), Value: "published"},
		{Type: uint16(mysql.FieldTypeString), Value: "europe"},
	}, "OTHER_TENANT_WRONG", recNow.Add(1*time.Second), nil)
	mUnadmitted.Spec.ReqBodyNoise = map[string][]string{
		"body.parameters.1.value": nil,
		"body.parameters.2.value": nil,
	}
	mUnadmitted.TestModeInfo.Lifetime = models.LifetimeSession

	// Mock A (recorded SECOND): unmarked tenant matches ('acme'), only marked
	// plain business words note1 and note2 differ -> ADMITTED by gate.allowsDrift.
	mAdmitted := mkTestMySQLExecMock(t, "admitted-acme", prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		{Type: uint16(mysql.FieldTypeString), Value: "draft"},
		{Type: uint16(mysql.FieldTypeString), Value: "america"},
	}, "ACME_RIGHT", recNow.Add(2*time.Second), nil)
	mAdmitted.Spec.ReqBodyNoise = map[string][]string{
		"body.parameters.1.value": nil,
		"body.parameters.2.value": nil,
	}
	mAdmitted.TestModeInfo.Lifetime = models.LifetimeSession

	pool := []*models.Mock{mUnadmitted, mAdmitted}
	mm := makeExactTestMySQLManager(t, "rank-exec-noise-unadmitted", nil, pool, pool, time.Time{}, time.Time{}, recNow.Add(time.Minute))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				ParameterCount:    3,
				NullBitmap:        []byte{0},
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "acme"},
					{Type: uint16(mysql.FieldTypeString), Value: "published"},
					{Type: uint16(mysql.FieldTypeString), Value: "europe"},
				},
			},
		},
	}
	r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil || !ok || okInfo(r) != "ACME_RIGHT" {
		t.Fatalf("rankExecNoiseTier must skip unadmitted other_tenant mock: want ACME_RIGHT, got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
	}
}

// TestMySQL_EqualDateDifferentClockDistanceHostTZ verifies that crossing
// either UTC midnight (e.g. 23:00Z -> 01:00Z while host is Asia/Kolkata or
// America/New_York) OR local midnight (23:00 -> 01:00 local while UTC day is
// unchanged) triggers preferMySQLClockDistanceOverEqual so [yesterday, today]
// never swaps.
func TestMySQL_EqualDateDifferentClockDistanceHostTZ(t *testing.T) {
	ctx := context.Background()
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
	ist := time.FixedZone("IST", 5*3600+30*60)
	est := time.FixedZone("EST", -5*3600)

	cases := []struct {
		name      string
		recNow    time.Time
		replayNow time.Time
		recDays   [2]string
		liveDays  [2]string
	}{
		{
			// UTC midnight crossed (23:00Z -> 01:00Z) while IST stays Dec 25.
			name:      "utc_midnight_on_ist_host",
			recNow:    time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC).In(ist),
			replayNow: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC).In(ist),
			recDays:   [2]string{"2026-12-23", "2026-12-24"},
			liveDays:  [2]string{"2026-12-24", "2026-12-25"},
		},
		{
			// Local IST midnight crossed (23:30 IST -> 00:30 IST) while UTC stays Dec 24.
			name:      "ist_midnight_same_utc_day",
			recNow:    time.Date(2026, 12, 24, 23, 30, 0, 0, ist),
			replayNow: time.Date(2026, 12, 25, 0, 30, 0, 0, ist),
			recDays:   [2]string{"2026-12-23", "2026-12-24"},
			liveDays:  [2]string{"2026-12-24", "2026-12-25"},
		},
		{
			// UTC midnight crossed (23:00Z -> 01:00Z) while EST stays Dec 24.
			name:      "utc_midnight_on_est_host",
			recNow:    time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC).In(est),
			replayNow: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC).In(est),
			recDays:   [2]string{"2026-12-23", "2026-12-24"},
			liveDays:  [2]string{"2026-12-24", "2026-12-25"},
		},
		{
			// Local EST midnight crossed (23:30 EST -> 00:30 EST) while UTC stays Dec 25.
			name:      "est_midnight_same_utc_day",
			recNow:    time.Date(2026, 12, 24, 23, 30, 0, 0, est),
			replayNow: time.Date(2026, 12, 25, 0, 30, 0, 0, est),
			recDays:   [2]string{"2026-12-23", "2026-12-24"},
			liveDays:  [2]string{"2026-12-24", "2026-12-25"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			own := []*models.Mock{
				mkTestMySQLQueryMock(t, "tz-0", fmt.Sprintf("SELECT val FROM tz_days WHERE day = '%s'", tc.recDays[0]), "YESTERDAY", tc.recNow.UTC().Add(1*time.Second), nil, nil),
				mkTestMySQLQueryMock(t, "tz-1", fmt.Sprintf("SELECT val FROM tz_days WHERE day = '%s'", tc.recDays[1]), "TODAY", tc.recNow.UTC().Add(2*time.Second), nil, nil),
			}
			mm := makeExactTestMySQLManager(t, "tz-"+tc.name, own, nil, own, tc.recNow.UTC().Add(-time.Minute), tc.recNow.UTC().Add(time.Hour), tc.replayNow)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			wants := []string{"YESTERDAY", "TODAY"}
			for i, d := range tc.liveDays {
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQ(fmt.Sprintf("SELECT val FROM tz_days WHERE day = '%s'", d)), mm, nil)
				if err != nil || !ok || okInfo(r) != wants[i] {
					t.Fatalf("call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, d, wants[i], ok, okInfo(r), err, miss)
				}
			}
		})
	}
}

// TestMySQL_ClockTwiceAndOnceIndiaMidnight verifies that when a recording made
// in UTC (2026-12-24 18:56Z) is replayed at 00:26 IST (2026-12-25 18:56Z, IST
// day Dec 26) for an app querying its local day [today, today, yesterday]
// (Dec 26, Dec 26, Dec 25), checkSpentOwnClockRead never reuses a spent mock
// that answered Dec 26 for Dec 25:
//   - clocktwice_plain_read (plain & prepared): Call 3 serves unused N-1 (3/3).
//   - clockonce_plain_read (plain & prepared): Call 3 refuses instead of
//     returning Dec 26's N0 answer.
func TestMySQL_ClockTwiceAndOnceIndiaMidnight(t *testing.T) {
	ctx := context.Background()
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
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    1,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: day}},
				},
			},
		}
	}

	ist := time.FixedZone("IST", 5*3600+30*60)
	recNow := time.Date(2026, 12, 24, 18, 56, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 25, 18, 56, 0, 0, time.UTC).In(ist) // 2026-12-26 00:26 IST

	for _, prepared := range []bool{false, true} {
		proto := "plain"
		if prepared {
			proto = "prep"
		}
		t.Run("clocktwice_india_0026_"+proto, func(t *testing.T) {
			const prepSQL = "SELECT val FROM clock_twice_ist WHERE night = ?"
			recDays := []string{"2026-12-24", "2026-12-24", "2026-12-23"}
			recInfos := []string{"N0", "N0", "N-1"}
			var own []*models.Mock
			for i, d := range recDays {
				ts := recNow.Add(time.Duration(i+1) * time.Second)
				if prepared {
					own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("cti-%d", i), prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d}}, recInfos[i], ts, nil))
				} else {
					own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("cti-%d", i), fmt.Sprintf("SELECT val FROM clock_twice_ist WHERE night = '%s'", d), recInfos[i], ts, nil, nil))
				}
			}
			mm := makeExactTestMySQLManager(t, "cti-"+proto, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			liveDays := []string{"2026-12-26", "2026-12-26", "2026-12-25"}
			wants := []string{"N0", "N0", "N-1"}
			for i, d := range liveDays {
				var req mysql.Request
				if prepared {
					req = liveExec(d)
				} else {
					req = liveQ(fmt.Sprintf("SELECT val FROM clock_twice_ist WHERE night = '%s'", d))
				}
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || okInfo(r) != wants[i] {
					t.Fatalf("call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i, d, wants[i], ok, okInfo(r), err, miss)
				}
			}
		})

		t.Run("clockonce_india_0026_"+proto, func(t *testing.T) {
			const prepSQL = "SELECT val FROM clock_once_ist WHERE night = ?"
			recDays := []string{"2026-12-24", "2026-12-23"}
			recInfos := []string{"N0", "N-1"}
			var own []*models.Mock
			for i, d := range recDays {
				ts := recNow.Add(time.Duration(i+1) * time.Second)
				if prepared {
					own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("coi-%d", i), prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d}}, recInfos[i], ts, nil))
				} else {
					own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("coi-%d", i), fmt.Sprintf("SELECT val FROM clock_once_ist WHERE night = '%s'", d), recInfos[i], ts, nil, nil))
				}
			}
			mm := makeExactTestMySQLManager(t, "coi-"+proto, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), replayNow)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			makeReq := func(d string) mysql.Request {
				if prepared {
					return liveExec(d)
				}
				return liveQ(fmt.Sprintf("SELECT val FROM clock_once_ist WHERE night = '%s'", d))
			}
			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("2026-12-26"), mm, dc)
			if err1 != nil || !ok1 || okInfo(r1) != "N0" {
				t.Fatalf("call 1 (2026-12-26): want N0, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}
			_, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("2026-12-26"), mm, dc)
			if err2 != nil || !ok2 {
				t.Fatalf("call 2 (2026-12-26): want served, got ok=%v err=%v", ok2, err2)
			}
			r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), makeReq("2026-12-25"), mm, dc)
			if err3 == nil && ok3 && okInfo(r3) == "N0" {
				t.Fatalf("call 3 (2026-12-25): must not answer with N0 (already spent for 2026-12-26), got ok=%v info=%q", ok3, okInfo(r3))
			}
		})
	}
}

// TestMySQL_UnusedEqualMonthNeverReplacedByLastMonth verifies that an unused
// recording whose date equals the live query is never replaced by a later
// previous-month recording across billing-history newest-first sequences,
// renewal dates, and cross-midnight local-zone replays (IST, Tokyo, New York),
// for text and prepared statements, SELECT and DELETE, single dates and ranges,
// with and without a fresh per-call ID.
func TestMySQL_UnusedEqualMonthNeverReplacedByLastMonth(t *testing.T) {
	ctx := context.Background()
	mustLoc := func(name string) *time.Location {
		t.Helper()
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("LoadLocation(%q): %v", name, err)
		}
		return loc
	}
	ist := mustLoc("Asia/Kolkata")
	jst := mustLoc("Asia/Tokyo")
	est := mustLoc("America/New_York")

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
	liveExec := func(vals ...string) mysql.Request {
		params := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			params[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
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

	type periodCase struct {
		name      string
		recNow    time.Time
		replayNow time.Time
		isDelete  bool
		isRange   bool
		recDates  [][]string
		liveDates [][]string
		wantInfos []string
	}

	cases := []periodCase{
		{
			name:      "billing_3_months_newest_first_start",
			recNow:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
			recDates:  [][]string{{"2026-12-01"}, {"2026-11-01"}, {"2026-10-01"}},
			liveDates: [][]string{{"2026-12-01"}, {"2026-11-01"}, {"2026-10-01"}},
			wantInfos: []string{"M0", "M1", "M2"},
		},
		{
			name:      "billing_3_months_newest_first_range",
			recNow:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
			isRange:   true,
			recDates:  [][]string{{"2026-12-01", "2026-12-31"}, {"2026-11-01", "2026-11-30"}, {"2026-10-01", "2026-10-31"}},
			liveDates: [][]string{{"2026-12-01", "2026-12-31"}, {"2026-11-01", "2026-11-30"}, {"2026-10-01", "2026-10-31"}},
			wantInfos: []string{"M0", "M1", "M2"},
		},
		{
			name:      "billing_2_months_newest_first_delete",
			recNow:    time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC),
			isDelete:  true,
			recDates:  [][]string{{"2026-12-01"}, {"2026-11-01"}},
			liveDates: [][]string{{"2026-12-01"}, {"2026-11-01"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "renewal_days_across_renewal_date",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC),
			recDates:  [][]string{{"2026-11-26"}, {"2026-10-26"}},
			liveDates: [][]string{{"2026-11-26"}, {"2026-10-26"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "ist_same_day_0200_to_1100",
			recNow:    time.Date(2026, 12, 26, 2, 0, 0, 0, ist),
			replayNow: time.Date(2026, 12, 26, 11, 0, 0, 0, ist),
			recDates:  [][]string{{"2026-12-26"}, {"2026-11-26"}},
			liveDates: [][]string{{"2026-12-26"}, {"2026-11-26"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "tokyo_same_day_0200_to_1100",
			recNow:    time.Date(2026, 12, 26, 2, 0, 0, 0, jst),
			replayNow: time.Date(2026, 12, 26, 11, 0, 0, 0, jst),
			recDates:  [][]string{{"2026-12-26"}, {"2026-11-26"}},
			liveDates: [][]string{{"2026-12-26"}, {"2026-11-26"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "ny_month_end_1800_to_2000",
			recNow:    time.Date(2026, 12, 31, 18, 0, 0, 0, est),
			replayNow: time.Date(2026, 12, 31, 20, 0, 0, 0, est),
			recDates:  [][]string{{"2026-12-01"}, {"2026-11-01"}},
			liveDates: [][]string{{"2026-12-01"}, {"2026-11-01"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "ist_dec1_0200_to_dec15_1100",
			recNow:    time.Date(2026, 12, 1, 2, 0, 0, 0, ist),
			replayNow: time.Date(2026, 12, 15, 11, 0, 0, 0, ist),
			recDates:  [][]string{{"2026-12-01"}, {"2026-11-01"}},
			liveDates: [][]string{{"2026-12-01"}, {"2026-11-01"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "moving_2_months_newest_first",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC),
			recDates:  [][]string{{"2026-12-01"}, {"2026-11-01"}},
			liveDates: [][]string{{"2027-01-01"}, {"2026-12-01"}},
			wantInfos: []string{"M0", "M1"},
		},
		{
			name:      "moving_3_months_newest_first",
			recNow:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			replayNow: time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC),
			recDates:  [][]string{{"2026-12-01"}, {"2026-11-01"}, {"2026-10-01"}},
			liveDates: [][]string{{"2027-01-01"}, {"2026-12-01"}, {"2026-11-01"}},
			wantInfos: []string{"M0", "M1", "M2"},
		},
	}

	for _, tc := range cases {
		for _, withID := range []bool{false, true} {
			for _, prepared := range []bool{false, true} {
				shape := "plain"
				if withID {
					shape = "with_id"
				}
				proto := "text"
				if prepared {
					proto = "prep"
				}
				t.Run(tc.name+"_"+shape+"_"+proto, func(t *testing.T) {
					verb := "SELECT SUM(amount) FROM usage_lines WHERE"
					if tc.isDelete {
						verb = "DELETE FROM usage_lines WHERE"
					}
					var prepSQL string
					buildText := func(id string, ds []string) string {
						if tc.isRange {
							if withID {
								return fmt.Sprintf("%s req_id = '%s' AND period_start = '%s' AND period_end = '%s'", verb, id, ds[0], ds[1])
							}
							return fmt.Sprintf("%s customer_id = 7 AND period_start = '%s' AND period_end = '%s'", verb, ds[0], ds[1])
						}
						if withID {
							return fmt.Sprintf("%s req_id = '%s' AND period_start = '%s'", verb, id, ds[0])
						}
						return fmt.Sprintf("%s customer_id = 7 AND period_start = '%s'", verb, ds[0])
					}
					if tc.isRange {
						if withID {
							prepSQL = verb + " req_id = ? AND period_start = ? AND period_end = ?"
						} else {
							prepSQL = verb + " customer_id = 7 AND period_start = ? AND period_end = ?"
						}
					} else {
						if withID {
							prepSQL = verb + " req_id = ? AND period_start = ?"
						} else {
							prepSQL = verb + " customer_id = 7 AND period_start = ?"
						}
					}

					var own []*models.Mock
					for i, ds := range tc.recDates {
						ts := tc.recNow.Add(time.Duration(i+1) * time.Second)
						id := fmt.Sprintf("11111111-2222-4333-8444-55555555550%d", i)
						info := fmt.Sprintf("M%d", i)
						if prepared {
							var params []mysql.Parameter
							if withID {
								params = append(params, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: id})
							}
							for _, d := range ds {
								params = append(params, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: d})
							}
							own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("eqm-%d", i), prepSQL, params, info, ts, nil))
						} else {
							own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("eqm-%d", i), buildText(id, ds), info, ts, nil, nil))
						}
					}

					mm := makeExactTestMySQLManager(t, tc.name+"-"+shape+"-"+proto, own, nil, own, tc.recNow.Add(-time.Minute), tc.recNow.Add(time.Hour), tc.replayNow)
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					var dc *wire.DecodeContext
					if prepared {
						dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
					}

					for i, ds := range tc.liveDates {
						liveID := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeee0%d", i)
						var req mysql.Request
						if prepared {
							var vals []string
							if withID {
								vals = append(vals, liveID)
							}
							vals = append(vals, ds...)
							req = liveExec(vals...)
						} else {
							req = liveQ(buildText(liveID, ds))
						}
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil || !ok || okInfo(r) != tc.wantInfos[i] {
							t.Fatalf("call %d (%v): want %s, got ok=%v info=%q err=%v miss=%s", i, ds, tc.wantInfos[i], ok, okInfo(r), err, miss)
						}
					}
				})
			}
		}
	}
}

// TestMySQL_DashboardTodayWeekMonthSameLiveDate verifies that distinct
// recorded period queries (today, this week, this month) that collapse to the
// same live date on a Monday or the 1st of a month each serve their own unused
// recording in recorded order instead of short-circuiting as a repeat read or
// repeat write, across both orders, text and prepared statements, plain dates
// and midnight timestamps, SELECT and DELETE, and small/large (>32) own pools.
func TestMySQL_DashboardTodayWeekMonthSameLiveDate(t *testing.T) {
	ctx := context.Background()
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
	liveExec := func(val string) mysql.Request {
		params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: val}}
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    1,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters:        params,
				},
			},
		}
	}

	recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) // Thu 24 Dec
	type dashCase struct {
		name      string
		replayNow time.Time
		recDates  []string
		recInfos  []string
		liveDates []string
		wantInfos []string
	}
	cases := []dashCase{
		{
			name:      "today_week_month_mon_dec28",
			replayNow: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
			recDates:  []string{"2026-12-24", "2026-12-21", "2026-12-01"},
			recInfos:  []string{"5", "40", "180"},
			liveDates: []string{"2026-12-28", "2026-12-28", "2026-12-01"},
			wantInfos: []string{"5", "40", "180"},
		},
		{
			name:      "today_week_month_fri_jan01",
			replayNow: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
			recDates:  []string{"2026-12-24", "2026-12-21", "2026-12-01"},
			recInfos:  []string{"5", "40", "180"},
			liveDates: []string{"2027-01-01", "2026-12-28", "2027-01-01"},
			wantInfos: []string{"5", "40", "180"},
		},
		{
			name:      "today_week_month_mon_jan04",
			replayNow: time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC),
			recDates:  []string{"2026-12-24", "2026-12-21", "2026-12-01"},
			recInfos:  []string{"5", "40", "180"},
			liveDates: []string{"2027-01-04", "2027-01-04", "2027-01-01"},
			wantInfos: []string{"5", "40", "180"},
		},
		{
			name:      "week_today_month_mon_dec28",
			replayNow: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
			recDates:  []string{"2026-12-21", "2026-12-24", "2026-12-01"},
			recInfos:  []string{"40", "5", "180"},
			liveDates: []string{"2026-12-28", "2026-12-28", "2026-12-01"},
			wantInfos: []string{"40", "5", "180"},
		},
		{
			name:      "week_today_month_mon_jan04",
			replayNow: time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC),
			recDates:  []string{"2026-12-21", "2026-12-24", "2026-12-01"},
			recInfos:  []string{"40", "5", "180"},
			liveDates: []string{"2027-01-04", "2027-01-04", "2027-01-01"},
			wantInfos: []string{"40", "5", "180"},
		},
		{
			name:      "month_today_week_fri_jan01",
			replayNow: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
			recDates:  []string{"2026-12-01", "2026-12-24", "2026-12-21"},
			recInfos:  []string{"180", "5", "40"},
			liveDates: []string{"2027-01-01", "2027-01-01", "2026-12-28"},
			wantInfos: []string{"180", "5", "40"},
		},
	}

	for _, tc := range cases {
		for _, suffix := range []string{"", " 00:00:00"} {
			fmtTag := "plain"
			if suffix != "" {
				fmtTag = "midnight"
			}
			for _, isDelete := range []bool{false, true} {
				opTag := "select"
				if isDelete {
					opTag = "delete"
				}
				for _, largePool := range []bool{false, true} {
					poolTag := "small"
					if largePool {
						poolTag = "large36"
					}
					for _, prepared := range []bool{false, true} {
						protoTag := "text"
						if prepared {
							protoTag = "prep"
						}
						t.Run(fmt.Sprintf("%s_%s_%s_%s_%s", tc.name, fmtTag, opTag, poolTag, protoTag), func(t *testing.T) {
							prepSQL := "SELECT COUNT(*) FROM orders WHERE created_at >= ?"
							textFmt := "SELECT COUNT(*) FROM orders WHERE created_at >= '%s'"
							if isDelete {
								prepSQL = "DELETE FROM orders WHERE period_start = ?"
								textFmt = "DELETE FROM orders WHERE period_start = '%s'"
							}
							var own []*models.Mock
							for i, d := range tc.recDates {
								val := d + suffix
								ts := recNow.Add(time.Duration(i+1) * time.Second)
								if prepared {
									own = append(own, mkTestMySQLExecMock(t, fmt.Sprintf("dash-%d", i), prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: val}}, tc.recInfos[i], ts, nil))
								} else {
									own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("dash-%d", i), fmt.Sprintf(textFmt, val), tc.recInfos[i], ts, nil, nil))
								}
							}
							if largePool {
								for p := 0; p < 36; p++ {
									ts := recNow.Add(time.Duration(100+p) * time.Second)
									own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("pad-%d", p), fmt.Sprintf("SELECT id FROM pad_tbl WHERE id = %d", p+1), fmt.Sprintf("pad-%d", p), ts, nil, nil))
								}
							}
							mm := makeExactTestMySQLManager(t, tc.name+"-"+protoTag, own, nil, own, recNow.Add(-time.Minute), recNow.Add(time.Hour), tc.replayNow)
							ks := dynamicval.NewKnownSet()
							ks.Freeze()
							mm.SetInboundOrigin(ks, false)
							var dc *wire.DecodeContext
							if prepared {
								dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
							}
							makeReq := func(d string) mysql.Request {
								val := d + suffix
								if prepared {
									return liveExec(val)
								}
								return liveQ(fmt.Sprintf(textFmt, val))
							}
							for i, d := range tc.liveDates {
								r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), makeReq(d), mm, dc)
								if err != nil || !ok || okInfo(r) != tc.wantInfos[i] {
									t.Fatalf("call %d (%s): want %s, got ok=%v info=%q err=%v miss=%s", i+1, d+suffix, tc.wantInfos[i], ok, okInfo(r), err, miss)
								}
							}
							if isDelete {
								// A 4th DELETE repeating the first live date when no unused period recording fits must stay refused.
								if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), makeReq(tc.liveDates[0]), mm, dc); err == nil && ok {
									t.Fatalf("extra repeat DELETE (%s) must be refused, got info=%q", tc.liveDates[0]+suffix, okInfo(r))
								}
							}
						})
					}
				}
			}
		}
	}
}

func TestMySQL_OutsideTestChangedWriteUnusedUnownedFewest(t *testing.T) {
	ctx := context.Background()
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
	liveExec := func(vals ...string) mysql.Request {
		params := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			params[i] = mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: v}
		}
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					StatementID: 1,
					Parameters:  params,
				},
			},
		}
	}

	recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recBase.Add(24 * time.Hour)

	const prepSQL2 = "INSERT INTO outbox_msgs (msg_uuid, body) VALUES (?, ?)"
	const prepSQL3 = "INSERT INTO outbox_events (req_id, kind, ts) VALUES (?, ?, ?)"

	mkWrite2 := func(t *testing.T, prepared bool, name, u, body, info string, ts time.Time) *models.Mock {
		t.Helper()
		var m *models.Mock
		if prepared {
			m = mkTestMySQLExecMock(t, name, prepSQL2, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: u},
				{Type: uint16(mysql.FieldTypeString), Value: body},
			}, info, ts, nil)
		} else {
			m = mkTestMySQLQueryMock(t, name, fmt.Sprintf("INSERT INTO outbox_msgs (msg_uuid, body) VALUES ('%s', '%s')", u, body), info, ts, nil, nil)
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}
	mkReq2 := func(prepared bool, u, body string) mysql.Request {
		if prepared {
			return liveExec(u, body)
		}
		return liveQ(fmt.Sprintf("INSERT INTO outbox_msgs (msg_uuid, body) VALUES ('%s', '%s')", u, body))
	}
	mkWrite3 := func(t *testing.T, prepared bool, name, u, kind, tsVal, info string, ts time.Time) *models.Mock {
		t.Helper()
		var m *models.Mock
		if prepared {
			m = mkTestMySQLExecMock(t, name, prepSQL3, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: u},
				{Type: uint16(mysql.FieldTypeString), Value: kind},
				{Type: uint16(mysql.FieldTypeString), Value: tsVal},
			}, info, ts, nil)
		} else {
			m = mkTestMySQLQueryMock(t, name, fmt.Sprintf("INSERT INTO outbox_events (req_id, kind, ts) VALUES ('%s', '%s', '%s')", u, kind, tsVal), info, ts, nil, nil)
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}
	mkReq3 := func(prepared bool, u, kind, tsVal string) mysql.Request {
		if prepared {
			return liveExec(u, kind, tsVal)
		}
		return liveQ(fmt.Sprintf("INSERT INTO outbox_events (req_id, kind, ts) VALUES ('%s', '%s', '%s')", u, kind, tsVal))
	}

	setRecorded := func(mm *proxy.MockManager, list []*models.Mock) {
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range list {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
	}
	setupOutsideMM := func(t *testing.T, all []*models.Mock, windows []models.TestWindow) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		if len(windows) > 0 {
			mm.SeedRecordedWindows(windows)
		}
		setRecorded(mm, all)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	for _, prepared := range []bool{false, true} {
		proto := "text"
		if prepared {
			proto = "prep"
		}
		var dc2, dc3 *wire.DecodeContext
		if prepared {
			dc2 = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL2}}
			dc3 = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL3}}
		}

		// Case 1: Worker write already used in gap 1, then a test opens and closes,
		// then gap 2 sends a changed write while its own recording is missing -> MUST REFUSE.
		t.Run("used_gap_write_own_missing_refused_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111101"
			u2 := "22222222-2222-4222-8222-222222222202"
			gap1 := mkWrite2(t, prepared, "gap-write-44", u1, "sync", "id-4", recBase.Add(1*time.Second))
			testRead := mkTestMySQLQueryMock(t, "t1-read", "SELECT 1", "t1-ok", recBase.Add(10*time.Second), nil, nil)
			all := []*models.Mock{gap1, testRead}
			mm := setupOutsideMM(t, all, []models.TestWindow{{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)}})
			mm.SetMocksWithWindow([]*models.Mock{testRead}, []*models.Mock{gap1}, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactWorker([]string{gap1.Name})
			mm.ServeExactPool("gap-1", []string{gap1.Name})

			// Gap 1 consumes gap-write-44.
			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, u1, "sync"), mm, dc2)
			if err1 != nil || !ok1 || okInfo(r1) != "id-4" {
				t.Fatalf("gap 1 write: want id-4, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}

			// Test 1 opens and closes, shifting scope view between gap 1 and gap 2.
			mm.ServeExactTest("T1", []*models.Mock{testRead})
			mm.ServeExactPool("gap-2", []string{gap1.Name})

			// Gap 2 sends a changed write with its own recording missing: must REFUSE, never reuse id-4.
			if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, u2, "sync"), mm, dc2); err2 == nil && ok2 {
				t.Fatalf("gap 2 changed write with only used gap-write-44: want REFUSED, got info=%q", okInfo(r2))
			}
		})

		// Case 2: Used gap write AND own unused gap write both present after test boundary -> MUST serve own unused.
		t.Run("used_gap_write_and_unused_own_picks_unused_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111111"
			u2 := "22222222-2222-4222-8222-222222222212"
			uLive := "33333333-3333-4333-8333-333333333313"
			gap1 := mkWrite2(t, prepared, "gap-write-44", u1, "sync", "id-4", recBase.Add(1*time.Second))
			testRead := mkTestMySQLQueryMock(t, "t1-read", "SELECT 1", "t1-ok", recBase.Add(10*time.Second), nil, nil)
			gap2 := mkWrite2(t, prepared, "gap-write-168", u2, "sync", "id-39", recBase.Add(20*time.Second))
			all := []*models.Mock{gap1, testRead, gap2}
			mm := setupOutsideMM(t, all, []models.TestWindow{{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)}})
			mm.SetMocksWithWindow([]*models.Mock{testRead}, []*models.Mock{gap1, gap2}, models.BaseTime, recBase.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)}})
			mm.ServeExactWorker([]string{gap1.Name, gap2.Name})
			mm.ServeExactPool("gap-1", []string{gap1.Name, gap2.Name})

			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, u1, "sync"), mm, dc2)
			if err1 != nil || !ok1 || okInfo(r1) != "id-4" {
				t.Fatalf("gap 1 write: want id-4, got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}

			mm.ServeExactTest("T1", []*models.Mock{testRead})
			mm.ReleaseExactTest("T1", recBase.Add(15*time.Second))
			mm.ServeExactPool("gap-2", []string{gap1.Name, gap2.Name})

			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, uLive, "sync"), mm, dc2)
			if err2 != nil || !ok2 || okInfo(r2) != "id-39" {
				t.Fatalf("gap 2 changed write: want id-39 (unused own), got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
			}
		})

		// Case 3: Candidate recorded inside a test's window must NOT answer an outside changed write.
		t.Run("window_owned_write_refused_outside_test_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111121"
			uLive := "33333333-3333-4333-8333-333333333323"
			inWin := mkWrite2(t, prepared, "in-t1-write-147", u1, "sync", "id-33", recBase.Add(10*time.Second))
			all := []*models.Mock{inWin}
			mm := setupOutsideMM(t, all, []models.TestWindow{{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)}})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool("gap-after-t1", []string{inWin.Name})

			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, uLive, "sync"), mm, dc2); err == nil && ok {
				t.Fatalf("outside changed write matched test-window mock: want REFUSED, got info=%q", okInfo(r))
			}
		})

		// Case 4: Among multiple unused unowned gap writes, strictly fewest differing values wins.
		t.Run("fewest_differing_values_wins_outside_write_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111131"
			u2 := "22222222-2222-4222-8222-222222222232"
			uLive := "33333333-3333-4333-8333-333333333333"
			recTS1 := recBase.Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
			recTS2 := replayNow.Format("2006-01-02 15:04:05")
			// Earlier mock differs in 2 values (req_id + ts); later mock differs in 1 value (req_id only).
			m2Diff := mkWrite3(t, prepared, "gap-2diff", u1, "sync", recTS1, "id-10", recBase.Add(1*time.Second))
			m1Diff := mkWrite3(t, prepared, "gap-1diff", u2, "sync", recTS2, "id-20", recBase.Add(2*time.Second))
			all := []*models.Mock{m2Diff, m1Diff}
			mm := setupOutsideMM(t, all, []models.TestWindow{{Start: recBase.Add(30 * time.Second), End: recBase.Add(40 * time.Second)}})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool("gap-fewest", []string{m2Diff.Name, m1Diff.Name})

			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq3(prepared, uLive, "sync", recTS2), mm, dc3)
			if err != nil || !ok || okInfo(r) != "id-20" {
				t.Fatalf("fewest differing values outside write: want id-20 (1 diff < 2 diffs), got ok=%v info=%q err=%v miss=%s", ok, okInfo(r), err, miss)
			}
		})

		// Case 5: Two unused unowned gap writes tied on differing values -> earliest
		// unused recording wins in recorded order (then second unused, then 3rd refused).
		t.Run("tied_outside_write_picks_earliest_unused_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111141"
			u2 := "22222222-2222-4222-8222-222222222242"
			mTie1 := mkWrite2(t, prepared, "gap-tie-1", u1, "worker-alpha-host-east-01", "id-4", recBase.Add(1*time.Second))
			mTie2 := mkWrite2(t, prepared, "gap-tie-2", u2, "worker-beta-host-west-02", "id-39", recBase.Add(2*time.Second))
			all := []*models.Mock{mTie1, mTie2}
			mm := setupOutsideMM(t, all, []models.TestWindow{{Start: recBase.Add(30 * time.Second), End: recBase.Add(40 * time.Second)}})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool("gap-tie", []string{mTie1.Name, mTie2.Name})

			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, "33333333-3333-4333-8333-333333333343", "worker-gamma-host-north-03"), mm, dc2)
			if err1 != nil || !ok1 || okInfo(r1) != "id-4" {
				t.Fatalf("tied outside write call 1: want id-4 (earliest unused), got ok=%v info=%q err=%v miss=%s", ok1, okInfo(r1), err1, miss1)
			}
			r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, "33333333-3333-4333-8333-333333333344", "worker-delta-host-south-04"), mm, dc2)
			if err2 != nil || !ok2 || okInfo(r2) != "id-39" {
				t.Fatalf("tied outside write call 2: want id-39 (second unused), got ok=%v info=%q err=%v miss=%s", ok2, okInfo(r2), err2, miss2)
			}
			if r3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, "33333333-3333-4333-8333-333333333345", "worker-eps-host-center-05"), mm, dc2); err3 == nil && ok3 {
				t.Fatalf("tied outside write call 3 (none unused left): want REFUSED, got info=%q", okInfo(r3))
			}
		})

		// Case 5b: Two unused unowned gap writes tied on diffs with EQUAL OK receipts
		// (LastInsertID == 0, differing only in Warnings/StatusFlags) -> earliest unused wins,
		// then second unused, then 3rd call refused.
		t.Run("tied_equal_receipt_outside_write_picks_earliest_unused_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111161"
			u2 := "22222222-2222-4222-8222-222222222262"
			mEq1 := mkWrite2(t, prepared, "gap-eq-1", u1, "sync", "", recBase.Add(1*time.Second))
			mEq2 := mkWrite2(t, prepared, "gap-eq-2", u2, "sync", "", recBase.Add(2*time.Second))
			if okp, ok := mEq1.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
				okp.AffectedRows = 1
				okp.LastInsertID = 0
				okp.Warnings = 0
				okp.StatusFlags = 0x0002
			}
			if okp, ok := mEq2.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
				okp.AffectedRows = 1
				okp.LastInsertID = 0
				okp.Warnings = 1
				okp.StatusFlags = 0x000a
			}
			all := []*models.Mock{mEq1, mEq2}
			mm := setupOutsideMM(t, all, []models.TestWindow{{Start: recBase.Add(30 * time.Second), End: recBase.Add(40 * time.Second)}})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactPool("gap-eq", []string{mEq1.Name, mEq2.Name})

			for i, uLive := range []string{"33333333-3333-4333-8333-333333333361", "33333333-3333-4333-8333-333333333362"} {
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, uLive, "sync"), mm, dc2)
				if err != nil || !ok {
					t.Fatalf("call %d tied equal receipt: want served, got ok=%v err=%v miss=%s", i+1, ok, err, miss)
				}
				okp, _ := r.Message.(*mysql.OKPacket)
				if okp == nil || okp.AffectedRows != 1 || okp.LastInsertID != 0 {
					t.Fatalf("call %d tied equal receipt: unexpected OK %+v", i+1, okp)
				}
			}
			// Plain-OK writes (LastInsertID==0, empty Info) carry no data, so
			// between tests a 3rd call repeats the worker's own latest OK
			// rather than refusing.
			r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, "33333333-3333-4333-8333-333333333363", "sync"), mm, dc2)
			if err3 != nil || !ok3 || r3 == nil {
				t.Fatalf("call 3 after plain-OK outside writes exhausted: want repeated plain OK, got ok=%v err=%v miss=%s", ok3, err3, miss3)
			}
			if okp3, _ := r3.Message.(*mysql.OKPacket); okp3 == nil || okp3.AffectedRows != 1 || okp3.LastInsertID != 0 {
				t.Fatalf("call 3 after plain-OK outside writes exhausted: unexpected OK %+v", okp3)
			}
		})

		// Case 6: Used gap write with non-zero LastInsertID must never be reused outside a test.
		t.Run("used_auto_id_gap_write_refused_"+proto, func(t *testing.T) {
			u1 := "11111111-1111-4111-8111-111111111151"
			uLive := "33333333-3333-4333-8333-333333333353"
			mAuto := mkWrite2(t, prepared, "gap-autoid-4", u1, "sync", "", recBase.Add(1*time.Second))
			if okp, ok := mAuto.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
				okp.AffectedRows = 1
				okp.LastInsertID = 4
			}
			all := []*models.Mock{mAuto}
			mm := setupOutsideMM(t, all, []models.TestWindow{{Start: recBase.Add(30 * time.Second), End: recBase.Add(40 * time.Second)}})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.ServeExactWorker([]string{mAuto.Name})
			mm.ServeExactPool("gap-autoid", []string{mAuto.Name})

			r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, u1, "sync"), mm, dc2)
			if err1 != nil || !ok1 {
				t.Fatalf("gap 1 auto-id write: want ok, got ok=%v err=%v miss=%s", ok1, err1, miss1)
			}
			if okp, _ := r1.Message.(*mysql.OKPacket); okp == nil || okp.LastInsertID != 4 {
				t.Fatalf("gap 1 auto-id write: want LastInsertID=4, got %+v", okp)
			}
			if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq2(prepared, uLive, "sync"), mm, dc2); err2 == nil && ok2 {
				t.Fatalf("gap 2 changed write with only used auto-id mock: want REFUSED, got resp=%+v", r2.Message)
			}
		})
	}
}

func TestMySQL_BackgroundWriteDuringTestEqualReceiptAndGuard(t *testing.T) {
	ctx := context.Background()
	liveQ := func(q string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}
	liveExecInt := func(n int64) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 24}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					StatementID: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "pulse-worker"},
						{Type: uint16(mysql.FieldTypeLongLong), Value: n},
					},
				},
			},
		}
	}

	recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recBase.Add(24 * time.Hour)
	const prepPulse = "INSERT INTO pulse_events (worker_id, seq_no) VALUES (?, ?)"

	mkPulseMock := func(t *testing.T, prepared bool, name string, seq int64, affected, lastID uint64, warnings, status uint16, info string, ts time.Time) *models.Mock {
		t.Helper()
		var m *models.Mock
		if prepared {
			m = mkTestMySQLExecMock(t, name, prepPulse, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "pulse-worker"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
			}, info, ts, nil)
		} else {
			m = mkTestMySQLQueryMock(t, name, fmt.Sprintf("INSERT INTO pulse_events (worker_id, seq_no) VALUES ('pulse-worker', %d)", seq), info, ts, nil, nil)
		}
		if okp, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
			okp.AffectedRows = affected
			okp.LastInsertID = lastID
			okp.Warnings = warnings
			okp.StatusFlags = status
			okp.Info = info
		}
		return m
	}
	mkPulseReq := func(prepared bool, seq int64) mysql.Request {
		if prepared {
			return liveExecInt(seq)
		}
		return liveQ(fmt.Sprintf("INSERT INTO pulse_events (worker_id, seq_no) VALUES ('pulse-worker', %d)", seq))
	}

	setupTestMM := func(t *testing.T, all, own, worker []*models.Mock, windows []models.TestWindow) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.MySQL {
				return nil
			}
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		var bgRecs []models.BackgroundRecording
		var workerNames []string
		for _, w := range worker {
			bgRecs = append(bgRecs, models.BackgroundRecording{Mock: w})
			workerNames = append(workerNames, w.Name)
		}
		if len(bgRecs) > 0 {
			mm.SeedBackgroundRecordings(bgRecs)
		}
		mm.SetMocksWithWindow(all, worker, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		if len(workerNames) > 0 {
			mm.ServeExactWorker(workerNames)
		}
		mm.ServeExactTest("T1-pulse", own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	for _, prepared := range []bool{false, true} {
		proto := "text"
		if prepared {
			proto = "prep"
		}
		var dc *wire.DecodeContext
		if prepared {
			dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepPulse}}
		}

		// Case 1: >=2 outside-test recordings with equal OK answers (differing only in
		// receipt fields warnings/statusFlags), plus 1 own unused recording and 1 other-test
		// recording. Order must be: own unused -> unused outside -> LRU used outside;
		// never another test's recording; exactly 1 Info notice per shape.
		t.Run("pulse_10_outside_30_calls_lru_and_one_notice_"+proto, func(t *testing.T) {
			var outside []*models.Mock
			for i := 0; i < 4; i++ {
				m := mkPulseMock(t, prepared, fmt.Sprintf("bg-pulse-%d", i+1), int64(i+1), 1, 0, uint16(i%2), uint16(0x0002|((i%2)<<3)), "", recBase.Add(time.Duration(i+1)*time.Second))
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.Spec.Metadata["scope"] = "worker"
				outside = append(outside, m)
			}
			ownMock := mkPulseMock(t, prepared, "own-pulse-1", 11, 1, 0, 0, 0x0002, "", recBase.Add(12*time.Second))
			otherTest := mkPulseMock(t, prepared, "t2-pulse-other", 999, 1, 0, 0, 0x0002, "other-test-forbidden", recBase.Add(35*time.Second))

			all := append(append([]*models.Mock(nil), outside...), ownMock, otherTest)
			windows := []models.TestWindow{
				{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
				{Start: recBase.Add(30 * time.Second), End: recBase.Add(40 * time.Second)},
			}
			mm := setupTestMM(t, all, []*models.Mock{ownMock}, outside, windows)

			core, logs := observer.New(zapcore.InfoLevel)
			logger := zap.New(core)
			// Send 15 changed writes (own unused + 4 unused outside + 10 LRU wraps).
			for i := 0; i < 15; i++ {
				r, ok, miss, err := replayer.MatchForTest(ctx, logger, mkPulseReq(prepared, int64(100+i)), mm, dc)
				if err != nil || !ok {
					t.Fatalf("call %d (seq=%d): want served, got ok=%v err=%v miss=%s", i+1, 100+i, ok, err, miss)
				}
				okp, _ := r.Message.(*mysql.OKPacket)
				if okp == nil || okp.AffectedRows != 1 || okp.LastInsertID != 0 {
					t.Fatalf("call %d: unexpected OK packet %+v", i+1, okp)
				}
				if okp.Info == "other-test-forbidden" {
					t.Fatalf("call %d stole another test's recording", i+1)
				}
			}
			notices := 0
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, "background write shape") {
					notices++
				}
			}
			if notices != 1 {
				t.Fatalf("expected exactly 1 per-shape Info notice, got %d", notices)
			}
		})

		// Case 2 (Guard row): ONLY 1 outside recording + 1 own recording -> test sends changed
		// value (40 -> 45): MUST REFUSE (fewer than 2 outside recordings = test's own write).
		t.Run("guard_single_outside_recording_refused_"+proto, func(t *testing.T) {
			singleOut := mkPulseMock(t, prepared, "bg-single-1", 10, 1, 0, 0, 0x0002, "", recBase.Add(1*time.Second))
			singleOut.TestModeInfo.Lifetime = models.LifetimeSession
			singleOut.Spec.Metadata["scope"] = "startup"
			ownMock := mkPulseMock(t, prepared, "own-amount-40", 40, 1, 0, 0, 0x0002, "", recBase.Add(12*time.Second))
			all := []*models.Mock{singleOut, ownMock}
			windows := []models.TestWindow{
				{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
			}
			mm := setupTestMM(t, all, []*models.Mock{ownMock}, []*models.Mock{singleOut}, windows)

			// First call matches own recording 40 exactly.
			if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkPulseReq(prepared, 40), mm, dc); err != nil || !ok {
				t.Fatalf("exact own write 40 failed: ok=%v err=%v miss=%s", ok, err, miss)
			}
			// Second call sends changed 45 -> MUST REFUSE (only 1 outside recording).
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkPulseReq(prepared, 45), mm, dc); err == nil && ok {
				t.Fatalf("changed write 45 with only 1 outside recording: want REFUSED, got %+v", r.Message)
			}
		})

		// Case 3: >=2 outside recordings with non-zero LastInsertID -> MUST REFUSE.
		t.Run("auto_id_nonzero_refused_"+proto, func(t *testing.T) {
			out1 := mkPulseMock(t, prepared, "bg-auto-1", 1, 1, 10, 0, 0x0002, "", recBase.Add(1*time.Second))
			out2 := mkPulseMock(t, prepared, "bg-auto-2", 2, 1, 11, 0, 0x0002, "", recBase.Add(2*time.Second))
			out1.TestModeInfo.Lifetime = models.LifetimeSession
			out2.TestModeInfo.Lifetime = models.LifetimeSession
			all := []*models.Mock{out1, out2}
			windows := []models.TestWindow{
				{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
			}
			mm := setupTestMM(t, all, nil, all, windows)

			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkPulseReq(prepared, 100), mm, dc); err == nil && ok {
				t.Fatalf("non-zero LastInsertID background write: want REFUSED, got %+v", r.Message)
			}
		})

		// Case 4: >=2 outside recordings with differing AffectedRows -> MUST REFUSE.
		t.Run("differing_answers_refused_"+proto, func(t *testing.T) {
			out1 := mkPulseMock(t, prepared, "bg-diff-1", 1, 1, 0, 0, 0x0002, "", recBase.Add(1*time.Second))
			out2 := mkPulseMock(t, prepared, "bg-diff-2", 2, 2, 0, 0, 0x0002, "", recBase.Add(2*time.Second))
			out1.TestModeInfo.Lifetime = models.LifetimeSession
			out2.TestModeInfo.Lifetime = models.LifetimeSession
			all := []*models.Mock{out1, out2}
			windows := []models.TestWindow{
				{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
			}
			mm := setupTestMM(t, all, nil, all, windows)

			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkPulseReq(prepared, 100), mm, dc); err == nil && ok {
				t.Fatalf("differing answers background write: want REFUSED, got %+v", r.Message)
			}
		})
	}
}

// TestMySQL_OutsideWritesTenInOrderNoLengthBias verifies that ten unused
// outside-test writes with varying SQL payload lengths are served in strict
// recorded order (ids 1..10) for ten live changed writes (plain and prepared)
// without wire-length tie-breaking, and that the 11th call is refused.
func TestMySQL_OutsideWritesTenInOrderNoLengthBias(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO metricsid(name, value) VALUES (?, ?)"

	mkMock := func(prepared bool, name string, recVal string, lastID uint64, ts time.Time) *models.Mock {
		var req mysql.Request
		if prepared {
			req = mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						ParameterCount:    2,
						NullBitmap:        []byte{0},
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
							{Type: uint16(mysql.FieldTypeString), Value: recVal},
						},
					},
				},
			}
			req.SetStoredQuery(prepSQL)
		} else {
			q := fmt.Sprintf("INSERT INTO metricsid(name, value) VALUES ('cpu', '%s')", recVal)
			req = mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
				},
			}
		}
		meta := map[string]string{"scope": "startup", "connID": "c-bg"}
		if prepared {
			meta["statementQuery"] = prepSQL
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			TestModeInfo: models.TestModeInfo{
				ID:        int(lastID),
				SortOrder: int64(lastID),
				Lifetime:  models.LifetimeSession,
			},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{req},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastID, StatusFlags: 0x0002},
					},
				}},
			},
		}
	}

	mkLiveReq := func(prepared bool, val string) mysql.Request {
		if prepared {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						ParameterCount:    2,
						NullBitmap:        []byte{0},
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "cpu"},
							{Type: uint16(mysql.FieldTypeString), Value: val},
						},
					},
				},
			}
		}
		q := fmt.Sprintf("INSERT INTO metricsid(name, value) VALUES ('cpu', '%s')", val)
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}

	// Varying lengths so equalPayloadLength would have jumped to mock 10 first.
	recVals := []string{"1.1", "22.2", "333.3", "4444.4", "55555.5", "66.6", "7.7", "888.8", "9999.9", "101010.10"}
	liveVals := []string{"999999.99", "888888.88", "777777.77", "666666.66", "555555.55", "444444.44", "333333.33", "222222.22", "111111.11", "123456.78"}

	for _, prepared := range []bool{false, true} {
		proto := "plain"
		if prepared {
			proto = "prepared"
		}
		t.Run(proto, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, 10)
			for i, rv := range recVals {
				mocks = append(mocks, mkMock(prepared, fmt.Sprintf("out-%s-%d", proto, i+1), rv, uint64(i+1), recBase.Add(time.Duration(i+1)*time.Second)))
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(time.Hour), true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{Start: recBase.Add(20 * time.Second), End: recBase.Add(30 * time.Second)},
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
			names := make([]string, 0, len(mocks))
			for _, m := range mocks {
				names = append(names, m.Name)
			}
			mm.ServeExactWorker(names)
			mm.ServeExactPool("ten-pool-"+proto, names)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			var dc *wire.DecodeContext
			if prepared {
				dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
			}
			for i, lv := range liveVals {
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkLiveReq(prepared, lv), mm, dc)
				if err != nil || !ok {
					t.Fatalf("call %d (%s): want served, got ok=%v err=%v miss=%s", i+1, lv, ok, err, miss)
				}
				okp, _ := r.Message.(*mysql.OKPacket)
				if okp == nil || okp.LastInsertID != uint64(i+1) {
					t.Fatalf("call %d (%s): want LastInsertID=%d, got %+v", i+1, lv, i+1, okp)
				}
			}
			// 11th call must be refused once all 10 unused recordings are spent.
			if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), mkLiveReq(prepared, "987654.32"), mm, dc); err == nil && ok {
				t.Fatalf("call 11: want REFUSED after 10 recordings spent, got %+v", r.Message)
			}
		})
	}
}

// TestMySQL_OutsideAndBgWriteConcurrentBurstNoDrop verifies that under a
// 10-goroutine concurrent burst:
//  1. Outside-test changed writes claim unused recordings atomically so every
//     loser advances to the next unused recording (all 10 served with 10
//     distinct IDs, 0 errors/drops).
//  2. In-test background writes serve all 10 concurrent calls without error
//     or connection drop.
func TestMySQL_OutsideAndBgWriteConcurrentBurstNoDrop(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	mkQueryMock := func(name string, val int, lastID uint64, ts time.Time) *models.Mock {
		q := fmt.Sprintf("INSERT INTO burst_metrics(name, value) VALUES ('cpu', %d)", val)
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			TestModeInfo: models.TestModeInfo{
				ID:        val,
				SortOrder: int64(val),
				Lifetime:  models.LifetimeSession,
			},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"scope": "startup", "connID": "c-burst"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastID, StatusFlags: 0x0002},
					},
				}},
			},
		}
	}
	mkQueryReq := func(val int) mysql.Request {
		q := fmt.Sprintf("INSERT INTO burst_metrics(name, value) VALUES ('cpu', %d)", val)
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
			},
		}
	}

	t.Run("outside_10_concurrent_distinct_ids", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, 10)
		for i := 1; i <= 10; i++ {
			mocks = append(mocks, mkQueryMock(fmt.Sprintf("burst-out-%d", i), i, uint64(i), recBase.Add(time.Duration(i)*time.Second)))
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(time.Hour), true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase.Add(20 * time.Second), End: recBase.Add(30 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recBase.Add(time.Hour))
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			names = append(names, m.Name)
		}
		mm.ServeExactWorker(names)
		mm.ServeExactPool("burst-out-pool", names)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		start := make(chan struct{})
		var wg sync.WaitGroup
		ids := make([]uint64, 10)
		errs := make([]string, 10)
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkQueryReq(1000+idx), mm, nil)
				if err != nil || !ok {
					errs[idx] = fmt.Sprintf("ok=%v err=%v miss=%s", ok, err, miss)
					return
				}
				if okp, _ := r.Message.(*mysql.OKPacket); okp != nil {
					ids[idx] = okp.LastInsertID
				}
			}(i)
		}
		close(start)
		wg.Wait()

		seen := make(map[uint64]bool, 10)
		for i := 0; i < 10; i++ {
			if errs[i] != "" {
				t.Fatalf("goroutine %d failed: %s", i, errs[i])
			}
			if ids[i] < 1 || ids[i] > 10 || seen[ids[i]] {
				t.Fatalf("goroutine %d got invalid or duplicate id %d (all=%v)", i, ids[i], ids)
			}
			seen[ids[i]] = true
		}
	})

	t.Run("in_test_bg_10_concurrent_no_drop", func(t *testing.T) {
		outside := []*models.Mock{
			mkQueryMock("burst-bg-1", 1, 0, recBase.Add(1*time.Second)),
			mkQueryMock("burst-bg-2", 2, 0, recBase.Add(2*time.Second)),
			mkQueryMock("burst-bg-3", 3, 0, recBase.Add(3*time.Second)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(time.Hour), true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase.Add(20 * time.Second), End: recBase.Add(30 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range outside {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, outside, recBase.Add(20*time.Second), recBase.Add(30*time.Second))
		outNames := make([]string, 0, len(outside))
		for _, m := range outside {
			outNames = append(outNames, m.Name)
		}
		mm.ServeExactWorker(outNames)
		mm.ServeExactTest("burst-bg-test", nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]string, 10)
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkQueryReq(2000+idx), mm, nil)
				if err != nil || !ok || r == nil {
					errs[idx] = fmt.Sprintf("ok=%v err=%v miss=%s", ok, err, miss)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		for i, e := range errs {
			if e != "" {
				t.Fatalf("in-test bg goroutine %d failed: %s", i, e)
			}
		}
	})
}

// TestMySQL_OutsideLockingReadNullParamAndTwoDBPeriod verifies:
//  1. Background locking reads (SELECT ... FOR UPDATE SKIP LOCKED, text and
//     prepared, empty and 1-row result sets) and row-returning CALL procs used
//     at startup and between tests are still answered twice inside an open test.
//  2. Outside-test prepared writes with NULL <-> non-NULL parameter transitions
//     are answered by an unused unowned recording instead of refused on kind.
//  3. A repeated moved-period read on db_a inside a test never steals db_b's
//     unused recording via the own-test index fast path.
//  4. Outside-test changed writes on db_a never cross-match db_b's recording.
func TestMySQL_OutsideLockingReadNullParamAndTwoDBPeriod(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	replayNow := recBase.Add(2 * time.Hour)

	mkRowResp := func(payload string, withRow bool) mysql.Response {
		rs := &mysql.TextResultSet{
			ColumnCount: 1,
			Columns:     []*mysql.ColumnDefinition41{{Name: "id"}},
		}
		if withRow {
			rs.Rows = []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}}
		}
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "TextResultSet"},
				Message: rs,
			},
			Payload: payload,
		}
	}

	t.Run("locking_read_and_call_used_outside_then_twice_in_test", func(t *testing.T) {
		const lockTextSQL = "SELECT id FROM solid_queue_ready_executions ORDER BY id LIMIT 3 FOR UPDATE SKIP LOCKED"
		const lockPrepSQL = "SELECT id FROM solid_queue_ready_executions WHERE queue_name = ? LIMIT 3 FOR UPDATE SKIP LOCKED"
		const callSQL = "CALL poll_ready_jobs('default')"

		type tc struct {
			name     string
			prepared bool
			sql      string
			withRow  bool
		}
		cases := []tc{
			{name: "text_skip_locked_empty", prepared: false, sql: lockTextSQL, withRow: false},
			{name: "text_skip_locked_one_row", prepared: false, sql: lockTextSQL, withRow: true},
			{name: "prep_skip_locked_empty", prepared: true, sql: lockPrepSQL, withRow: false},
			{name: "prep_skip_locked_one_row", prepared: true, sql: lockPrepSQL, withRow: true},
			{name: "call_returning_rows", prepared: false, sql: callSQL, withRow: true},
		}

		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				mkReq := func() mysql.Request {
					if c.prepared {
						req := mysql.Request{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 40}, Type: "COM_STMT_EXECUTE"},
								Message: &mysql.StmtExecutePacket{
									Status:            0x17,
									StatementID:       1,
									IterationCount:    1,
									ParameterCount:    1,
									NullBitmap:        []byte{0},
									NewParamsBindFlag: 1,
									Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "default"}},
								},
							},
						}
						req.SetStoredQuery(c.sql)
						return req
					}
					return mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(c.sql) + 1)}, Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: c.sql},
						},
					}
				}
				var dc *wire.DecodeContext
				if c.prepared {
					dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: c.sql}}
				}
				meta := map[string]string{"connID": "c-poll", "scope": "startup"}
				if c.prepared {
					meta["statementQuery"] = c.sql
				}
				m := &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.MySQL,
					Name:    "out-poll-" + c.name,
					TestModeInfo: models.TestModeInfo{
						ID:        1,
						SortOrder: 1,
						Lifetime:  models.LifetimeSession,
					},
					Spec: models.MockSpec{
						Metadata:         meta,
						ReqTimestampMock: recBase,
						ResTimestampMock: recBase.Add(time.Millisecond),
						MySQLRequests:    []mysql.Request{mkReq()},
						MySQLResponses:   []mysql.Response{mkRowResp("poll-ok-"+c.name, c.withRow)},
					},
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SetMocksWithWindow(nil, []*models.Mock{m}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
				mm.ServeExactWorker([]string{m.Name})

				// 1. Startup use (outside test).
				mm.ServeExactPool("startup", []string{m.Name})
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(), mm, dc); err != nil || !ok || r == nil {
					t.Fatalf("startup poll: ok=%v err=%v miss=%s", ok, err, miss)
				}
				// 2. Between-tests use (outside test).
				mm.ServeExactPool("gap-1", []string{m.Name})
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(), mm, dc); err != nil || !ok || r == nil {
					t.Fatalf("between-tests poll: ok=%v err=%v miss=%s", ok, err, miss)
				}
				// 3. Polled TWICE during an open test with no own recording -> BOTH answered!
				mm.ServeExactTest("T1", nil)
				for call := 1; call <= 2; call++ {
					r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(), mm, dc)
					if err != nil || !ok || r == nil {
						t.Fatalf("in-test poll %d: want answered, got ok=%v err=%v miss=%s", call, ok, err, miss)
					}
					if r.Payload != "poll-ok-"+c.name {
						t.Fatalf("in-test poll %d: got payload %q, want %q", call, r.Payload, "poll-ok-"+c.name)
					}
				}
			})
		}
	})

	t.Run("outside_prepared_write_null_to_text_and_text_to_null", func(t *testing.T) {
		const updSQL = "UPDATE scheduler_state SET last_error = ?, last_run = ? WHERE name = ?"
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: updSQL}}

		mkUpdReq := func(lastErr any, lastRun, jobName string) mysql.Request {
			p0 := mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: lastErr}
			nb := []byte{0}
			if lastErr == nil {
				p0.Type = uint16(mysql.FieldTypeNULL)
				nb = []byte{1}
			}
			req := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 80}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						ParameterCount:    3,
						NullBitmap:        nb,
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							p0,
							{Type: uint16(mysql.FieldTypeString), Value: lastRun},
							{Type: uint16(mysql.FieldTypeString), Value: jobName},
						},
					},
				},
			}
			req.SetStoredQuery(updSQL)
			return req
		}
		mkUpdMock := func(name string, id uint64, lastErr any, lastRun, jobName string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				TestModeInfo: models.TestModeInfo{
					ID:        int(id),
					SortOrder: int64(id),
					Lifetime:  models.LifetimeSession,
				},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"connID": "c-sched", "scope": "startup", "statementQuery": updSQL},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests:    []mysql.Request{mkUpdReq(lastErr, lastRun, jobName)},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: id, StatusFlags: 0x0002},
						},
						Payload: "ok-" + name,
					}},
				},
			}
		}

		mNull := mkUpdMock("upd-null-rec", 1, nil, "2026-12-25 12:00:00", "job-a", recBase)
		mText := mkUpdMock("upd-text-rec", 2, "previous timeout", "2026-12-25 12:00:01", "job-b", recBase.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mNull, mText}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactPool("startup", []string{mNull.Name, mText.Name})

		// NULL -> text on job-a
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkUpdReq("dial tcp timeout", "2026-12-25 14:00:00", "job-a"), mm, dc)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "ok-upd-null-rec" {
			t.Fatalf("NULL->text outside prepared write: ok=%v payload=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		// text -> NULL on job-b
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkUpdReq(nil, "2026-12-25 14:00:01", "job-b"), mm, dc)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "ok-upd-text-rec" {
			t.Fatalf("text->NULL outside prepared write: ok=%v payload=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
	})

	t.Run("repeated_moved_month_read_two_dbs_never_steals_other_db", func(t *testing.T) {
		recNov := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
		nowDec := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		mkQ := func(d string) mysql.Request {
			q := fmt.Sprintf("SELECT total FROM monthly_sales WHERE period_start = '%s'", d)
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
				},
			}
		}
		mkM := func(name, db, d, payload string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				TestModeInfo: models.TestModeInfo{
					ID:        1,
					SortOrder: 1,
					Lifetime:  models.LifetimePerTest,
				},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"connID": "c-" + db, "database": db},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests:    []mysql.Request{mkQ(d)},
					MySQLResponses:   []mysql.Response{mkRowResp(payload, true)},
				},
			}
		}
		mA := mkM("m-db-a", "tenant_a", "2026-11-01", "row-tenant-a", recNov)
		mB := mkM("m-db-b", "tenant_b", "2026-11-01", "row-tenant-b", recNov.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowDec, true })
		mm.SetMocksWithWindow([]*models.Mock{mA, mB}, nil, recNov.Add(-time.Minute), recNov.Add(time.Minute))
		mm.ServeExactTest("T-two-db-month", []*models.Mock{mA, mB})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dcA := &wire.DecodeContext{Database: "tenant_a"}
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-01"), mm, dcA)
		if err1 != nil || !ok1 || r1 == nil || r1.Payload != "row-tenant-a" {
			t.Fatalf("call 1 on tenant_a: ok=%v resp=%v err=%v miss=%s", ok1, r1, err1, miss1)
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkQ("2026-12-01"), mm, dcA)
		if err2 != nil || !ok2 || r2 == nil || r2.Payload != "row-tenant-a" {
			t.Fatalf("repeat call 2 on tenant_a stole other tenant! ok=%v resp=%v err=%v miss=%s", ok2, r2, err2, miss2)
		}
	})

	t.Run("outside_write_two_dbs_never_cross_matches", func(t *testing.T) {
		mkW := func(k, v string) mysql.Request {
			q := fmt.Sprintf("INSERT INTO boot_meta (k, v) VALUES ('%s', '%s')", k, v)
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
				},
			}
		}
		mkM := func(name, db, k, v string, id uint64, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				TestModeInfo: models.TestModeInfo{
					ID:        int(id),
					SortOrder: int64(id),
					Lifetime:  models.LifetimeSession,
				},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"connID": "c-" + db, "database": db, "scope": "startup"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests:    []mysql.Request{mkW(k, v)},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: id, StatusFlags: 0x0002},
						},
						Payload: "ok-" + db,
					}},
				},
			}
		}
		// db_b has 1 diff (matching k), db_a has 2 diffs -> live write on db_a MUST NOT pick db_b!
		mB := mkM("boot-b", "db_b", "version", "old-b", 1, recBase)
		mA := mkM("boot-a", "db_a", "other", "old-a", 2, recBase.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{mB, mA}, recBase.Add(10*time.Second), recBase.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)}})
		mm.ServeExactPool("startup", []string{mB.Name, mA.Name})

		dcA := &wire.DecodeContext{Database: "db_a"}
		r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkW("version", "new-a"), mm, dcA)
		if err != nil || !ok || r == nil || r.Payload != "ok-db_a" {
			t.Fatalf("outside write on db_a: want ok-db_a, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
		}
	})
}
