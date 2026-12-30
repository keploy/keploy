package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_SoleOwnWrite_1435_RefusesUnmarkedPlainWord verifies INBOX 14:35 #1
// and 14:48: "the test has only this one write" (pickMySQLSoleUnusedOwnCall)
// MUST refuse an unmarked plain word (VerdictDifferent) in both normal mode
// (KEPLOY_PROVEN unset) and KEPLOY_PROVEN=1, naming the field and both values
// in the miss report, while preserving app-made IDs, calendar dates,
// user-configured noise, and VerdictUnclear values.
func TestMySQL_SoleOwnWrite_1435_RefusesUnmarkedPlainWord(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	otherAt := winEnd.Add(90 * time.Second)

	strParam := func(s string) mysql.Parameter {
		return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: s}
	}

	for _, proven := range []string{"", "1"} {
		provenLabel := "normal_unset"
		if proven == "1" {
			provenLabel = "KEPLOY_PROVEN=1"
		}
		t.Run(provenLabel, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)

			for _, mode := range []string{"COM_QUERY", "COM_STMT_EXECUTE"} {
				t.Run(mode, func(t *testing.T) {
					isExec := mode == "COM_STMT_EXECUTE"
					mkWrite := func(name, q, prepSQL string, params []mysql.Parameter, rows uint64, at time.Time) *models.Mock {
						if isExec {
							return mkAutoLearnExecMockWithAuth(name, prepSQL, params, rows, at, "shop", "root")
						}
						return mkAutoLearnQueryMock(name, q, rows, at)
					}
					mkLive := func(q, prepSQL string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
						if isExec {
							return mkAutoLearnExecLiveWithAuth(1, prepSQL, params, "shop", "root")
						}
						return mkAutoLearnQueryLive(q)
					}
					wantField := "body.query.literals.1"
					if isExec {
						wantField = "body.parameters.1.value"
					}

					// 1. Plain word changed on sole own write (seen in T2 and unseen) MUST refuse
					//    and name the differing field and both values.
					t.Run("plain_word_unmarked_refused", func(t *testing.T) {
						const (
							prep = "INSERT INTO sole_1435_notes (team, note) VALUES (?, ?)"
							q1   = "INSERT INTO sole_1435_notes (team, note) VALUES ('core', 'weekly')"
							q2   = "INSERT INTO sole_1435_notes (team, note) VALUES ('core', 'monthly')"
							q3   = "INSERT INTO sole_1435_notes (team, note) VALUES ('core', 'quarterly')"
						)
						for _, tc := range []struct {
							name    string
							liveQ   string
							liveVal string
						}{
							{"seen_other_test", q2, "monthly"},
							{"unseen_plain_word", q3, "quarterly"},
						} {
							t.Run(tc.name, func(t *testing.T) {
								m1 := mkWrite("m-1435-1", q1, prep, []mysql.Parameter{strParam("core"), strParam("weekly")}, 11, t0)
								m2 := mkWrite("m-1435-2", q2, prep, []mysql.Parameter{strParam("core"), strParam("monthly")}, 12, otherAt)
								mm := setupSoleOwnWriteManager(t, "tc-1435-"+tc.name, []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
								req, dctx := mkLive(tc.liveQ, prep, []mysql.Parameter{strParam("core"), strParam(tc.liveVal)})
								resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
								if err != nil || ok || resp != nil {
									t.Fatalf("%s (%s): unmarked plain word weekly->%s MUST be refused, got ok=%v err=%v", provenLabel, mode, tc.liveVal, ok, err)
								}
								if !strings.Contains(miss, wantField) || !strings.Contains(miss, "weekly") || !strings.Contains(miss, tc.liveVal) {
									t.Fatalf("%s (%s): refusal miss must name field %q and both values (weekly, %s), got miss=%s", provenLabel, mode, wantField, tc.liveVal, miss)
								}
							})
						}
					})

					// 2. learn4- rows 3 (channel) and 4 (stable non-enum plain word): 19/19 refused.
					t.Run("learn4_rows_3_and_4_19_of_19_refused", func(t *testing.T) {
						for _, row := range []struct {
							name    string
							col     string
							recVal  string
							peerVal string
							liveVal string
						}{
							{"row3_channel", "channel", "card", "wire", "bank"},
							{"row4_stable_plain_word", "region", "eu", "us", "shipped"},
						} {
							t.Run(row.name, func(t *testing.T) {
								prep := fmt.Sprintf("INSERT INTO learn4_%s (team, %s) VALUES (?, ?)", row.name, row.col)
								for i := 0; i < 19; i++ {
									team := fmt.Sprintf("t%02d", i+1)
									qRec := fmt.Sprintf("INSERT INTO learn4_%s (team, %s) VALUES ('%s', '%s')", row.name, row.col, team, row.recVal)
									qPeer := fmt.Sprintf("INSERT INTO learn4_%s (team, %s) VALUES ('%s', '%s')", row.name, row.col, team, row.peerVal)
									qLive := fmt.Sprintf("INSERT INTO learn4_%s (team, %s) VALUES ('%s', '%s')", row.name, row.col, team, row.liveVal)
									m1 := mkWrite(fmt.Sprintf("l4-%s-%d-1", row.name, i), qRec, prep, []mysql.Parameter{strParam(team), strParam(row.recVal)}, uint64(100+i), t0)
									m2 := mkWrite(fmt.Sprintf("l4-%s-%d-2", row.name, i), qPeer, prep, []mysql.Parameter{strParam(team), strParam(row.peerVal)}, uint64(200+i), otherAt)
									mm := setupSoleOwnWriteManager(t, fmt.Sprintf("tc-l4-%s-%d", row.name, i), []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
									req, dctx := mkLive(qLive, prep, []mysql.Parameter{strParam(team), strParam(row.liveVal)})
									resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
									if err != nil || ok || resp != nil {
										t.Fatalf("%s[%d]: %s->%s MUST refuse, got ok=%v err=%v", row.name, i, row.recVal, row.liveVal, ok, err)
									}
									if !strings.Contains(miss, row.recVal) || !strings.Contains(miss, row.liveVal) {
										t.Fatalf("%s[%d]: miss must name both values (%s, %s), got miss=%s", row.name, i, row.recVal, row.liveVal, miss)
									}
								}
							})
						}
					})

					// 3. Controls: app-made UUID, calendar date, user-configured noise, and VerdictUnclear stay served.
					t.Run("controls_preserved", func(t *testing.T) {
						// 3a. App-made UUID.
						const uuidPrep = "INSERT INTO sole_1435_uuid (team, req_id) VALUES (?, ?)"
						const recU = "11111111-1111-4111-8111-111111111111"
						const liveU = "22222222-2222-4222-8222-222222222222"
						mu := mkWrite("m-ctrl-uuid", "INSERT INTO sole_1435_uuid (team, req_id) VALUES ('core', '"+recU+"')", uuidPrep, []mysql.Parameter{strParam("core"), strParam(recU)}, 31, t0)
						mmU := setupSoleOwnWriteManager(t, "tc-ctrl-uuid", []*models.Mock{mu}, []*models.Mock{mu}, nil, winStart, winEnd, nil)
						reqU, dctxU := mkLive("INSERT INTO sole_1435_uuid (team, req_id) VALUES ('core', '"+liveU+"')", uuidPrep, []mysql.Parameter{strParam("core"), strParam(liveU)})
						if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqU, mmU, dctxU); err != nil || !ok || okRowsOf(resp) != 31 {
							t.Fatalf("app-made UUID control must serve (31), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
						}

						// 3b. Calendar date.
						const datePrep = "INSERT INTO sole_1435_date (team, made_on) VALUES (?, ?)"
						md := mkWrite("m-ctrl-date", "INSERT INTO sole_1435_date (team, made_on) VALUES ('core', '2026-12-27')", datePrep, []mysql.Parameter{strParam("core"), strParam("2026-12-27")}, 32, t0)
						mmD := setupSoleOwnWriteManager(t, "tc-ctrl-date", []*models.Mock{md}, []*models.Mock{md}, nil, winStart, winEnd, nil)
						mmD.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						reqD, dctxD := mkLive("INSERT INTO sole_1435_date (team, made_on) VALUES ('core', '2026-12-28')", datePrep, []mysql.Parameter{strParam("core"), strParam("2026-12-28")})
						if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqD, mmD, dctxD); err != nil || !ok || okRowsOf(resp) != 32 {
							t.Fatalf("calendar date control must serve (32), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
						}

						// 3c. User-configured noise on plain word.
						const noisePrep = "INSERT INTO sole_1435_unoise (team, note) VALUES (?, ?)"
						mn := mkWrite("m-ctrl-unoise", "INSERT INTO sole_1435_unoise (team, note) VALUES ('core', 'weekly')", noisePrep, []mysql.Parameter{strParam("core"), strParam("weekly")}, 33, t0)
						mmN := setupSoleOwnWriteManager(t, "tc-ctrl-unoise", []*models.Mock{mn}, []*models.Mock{mn}, nil, winStart, winEnd, nil)
						noiseCfg := map[string]map[string][]string{
							"requestbody": {
								"body.parameters.1.value": {},
								"body.query.literals.1":   {},
							},
						}
						reqN, dctxN := mkLive("INSERT INTO sole_1435_unoise (team, note) VALUES ('core', 'quarterly')", noisePrep, []mysql.Parameter{strParam("core"), strParam("quarterly")})
						if resp, ok, miss, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), reqN, mmN, dctxN, noiseCfg); err != nil || !ok || okRowsOf(resp) != 33 {
							t.Fatalf("user-noise plain word control must serve (33), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
						}

						// 3d. VerdictUnclear (opaque alnum x7f3 -> k9d2).
						const uncPrep = "INSERT INTO sole_1435_unclear (team, tok) VALUES (?, ?)"
						mc1 := mkWrite("m-ctrl-unc-1", "INSERT INTO sole_1435_unclear (team, tok) VALUES ('core', 'x7f3')", uncPrep, []mysql.Parameter{strParam("core"), strParam("x7f3")}, 34, t0)
						mc2 := mkWrite("m-ctrl-unc-2", "INSERT INTO sole_1435_unclear (team, tok) VALUES ('core', 'k9d2')", uncPrep, []mysql.Parameter{strParam("core"), strParam("k9d2")}, 35, otherAt)
						mmC := setupSoleOwnWriteManager(t, "tc-ctrl-unc", []*models.Mock{mc1, mc2}, []*models.Mock{mc1}, nil, winStart, winEnd, nil)
						reqC, dctxC := mkLive("INSERT INTO sole_1435_unclear (team, tok) VALUES ('core', 'k9d2')", uncPrep, []mysql.Parameter{strParam("core"), strParam("k9d2")})
						if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqC, mmC, dctxC); err != nil || !ok || okRowsOf(resp) != 34 {
							t.Fatalf("VerdictUnclear opaque alnum control must serve (34), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
						}
					})
				})
			}
		})
	}
}
