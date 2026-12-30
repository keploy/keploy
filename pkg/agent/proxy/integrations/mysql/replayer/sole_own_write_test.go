package replayer_test

import (
	"context"
	"strings"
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

func setupSoleOwnWriteManager(
	t *testing.T,
	testID string,
	allMocks []*models.Mock,
	ownMocks []*models.Mock,
	poolMocks []*models.Mock,
	winStart, winEnd time.Time,
	inboundVals []string,
) *proxy.MockManager {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range allMocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.MySQL {
			return nil
		}
		for _, mk := range allMocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(allMocks, poolMocks, models.BaseTime, winEnd.Add(10*time.Minute))
	mm.SetMocksWithWindow(ownMocks, poolMocks, winStart, winEnd)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: testID, Start: winStart, End: winEnd},
		{TestCase: testID + "-other", Start: winEnd.Add(time.Minute), End: winEnd.Add(2 * time.Minute)},
	})
	if len(poolMocks) > 0 {
		poolNames := make([]string, len(poolMocks))
		for i, pm := range poolMocks {
			poolNames[i] = pm.Name
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	}
	mm.ServeExactTest(testID, ownMocks)
	ks := dynamicval.NewKnownSet()
	for _, v := range inboundVals {
		ks.AddInbound(v)
	}
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	return mm
}

func TestMySQL_SoleOwnWrite(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	otherAt := winEnd.Add(90 * time.Second)

	const (
		soleNoticeMsg = "mysql replay notice: served sole unused own write whose differing field matched another recording (reported once per test set)"
		slotPrepSQL   = "INSERT INTO slot_write_1 (team, slot) VALUES (?, ?)"
		slotQ1        = "INSERT INTO slot_write_1 (team, slot) VALUES ('core', 'alice/db')"
		slotQ2        = "INSERT INTO slot_write_1 (team, slot) VALUES ('core', 'alice/cache')"
	)

	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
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
					strParam := func(s string) mysql.Parameter {
						return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: s}
					}
					intParam := func(n int64) mysql.Parameter {
						return mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: n}
					}

					t.Run("slot_write_sole_unused_own_served_no_mark", func(t *testing.T) {
						for _, withDetect := range []bool{false, true} {
							sub := "default"
							if withDetect {
								sub = "noise_detection_on"
							}
							t.Run(sub, func(t *testing.T) {
								m1 := mkWrite("m-slot-t1", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
								m2 := mkWrite("m-slot-t2", slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
								mm := setupSoleOwnWriteManager(t, "tc-slot-1", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)

								core, logs := observer.New(zapcore.InfoLevel)
								obsLogger := zap.New(core)
								eng := replayer.NoiseEngineForTest(withDetect, false)
								req, dctx := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})

								resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, obsLogger, req, mm, dctx, eng)
								if err != nil || !ok || okRowsOf(resp) != 11 {
									t.Fatalf("sole unused own write must serve T1 answer (11), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
								}
								notices := logs.FilterMessage(soleNoticeMsg).All()
								if len(notices) != 1 {
									t.Fatalf("expected exactly 1 sole-own-write notice, got %d (all logs=%d)", len(notices), logs.Len())
								}
								entry := notices[0]
								ctxMap := entry.ContextMap()
								stmtField, _ := ctxMap["statement"].(string)
								pathField, _ := ctxMap["field"].(string)
								if stmtField == "" || pathField == "" {
									t.Fatalf("notice must include statement and field, got statement=%q field=%q", stmtField, pathField)
								}
								if strings.Contains(stmtField, "alice/cache") || strings.Contains(stmtField, "alice/db") ||
									strings.Contains(pathField, "alice/cache") || strings.Contains(pathField, "alice/db") {
									t.Fatalf("notice must never log raw values: statement=%q field=%q", stmtField, pathField)
								}
								if len(m1.Noise) != 0 || len(m1.Spec.ReqBodyNoise) != 0 {
									t.Fatalf("sole own write must write NO noise mark onto mock: noise=%v reqBodyNoise=%v", m1.Noise, m1.Spec.ReqBodyNoise)
								}
								if gotNoise := consumedNoiseByName(mm.GetConsumedMocks(), m1.Name); len(gotNoise) != 0 {
									t.Fatalf("sole own write must persist NO req_body_noise even with detection=%v: got=%v", withDetect, gotNoise)
								}

								// Repeating the same live write in the same test must be refused.
								req2, dctx2 := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
								if _, ok2, _, err2 := replayer.MatchWithEngineForTest(ctx, obsLogger, req2, mm, dctx2, eng); err2 != nil || ok2 {
									t.Fatalf("second identical live write in same test must be refused, got ok=%v err=%v", ok2, err2)
								}
							})
						}
					})

					t.Run("words_and_wordsnew_and_fresh_served_no_mark", func(t *testing.T) {
						tuples := []struct {
							name       string
							rec1       string
							rec2       string
							freshVal   string
							unclearNew bool
						}{
							{"weekly", "weekly", "monthly", "quarterly", false},
							{"import_dash", "import-a", "import-b", "import-c", false},
							{"daily", "daily", "yearly", "hourly", false},
							{"export_dash", "export-a", "export-b", "export-c", false},
							{"opaque_alnum", "x7f3", "k9d2", "m5t1", true},
							{"colon_non_who", "report:weekly", "report:monthly", "report:quarterly", false},
							{"slash_same_prefix", "alice/db", "alice/cache", "alice/new", true},
						}
						for _, tc := range tuples {
							t.Run(tc.name, func(t *testing.T) {
								wPrep := "INSERT INTO words_w_" + tc.name + " (team, slot) VALUES (?, ?)"
								wQ1 := "INSERT INTO words_w_" + tc.name + " (team, slot) VALUES ('core', '" + tc.rec1 + "')"
								wQ2 := "INSERT INTO words_w_" + tc.name + " (team, slot) VALUES ('core', '" + tc.rec2 + "')"
								wQ3 := "INSERT INTO words_w_" + tc.name + " (team, slot) VALUES ('core', '" + tc.freshVal + "')"

								// 1) words/slot WRITE (rec2 recorded in T2):
								//    - VerdictUnclear (opaque_alnum, slash_same_prefix): SERVED with 1 notice and 0 marks.
								//    - VerdictDifferent plain words (learning OFF): REFUSED naming field + both values
								//      (v3.13.23 has no sole_own_write and refuses unmarked plain words; INBOX 14:35 #1 / 14:48, [dedup] YES 11:13).
								mw1 := mkWrite("m-w-"+tc.name+"-1", wQ1, wPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec1)}, 41, t0)
								mw2 := mkWrite("m-w-"+tc.name+"-2", wQ2, wPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec2)}, 42, otherAt)
								mmW := setupSoleOwnWriteManager(t, "tc-w-"+tc.name, []*models.Mock{mw1, mw2}, []*models.Mock{mw1}, nil, winStart, winEnd, nil)
								coreW, logsW := observer.New(zapcore.InfoLevel)
								engDetect := replayer.NoiseEngineForTest(true, false)
								wantField := "body.query.literals.1"
								if isExec {
									wantField = "body.parameters.1.value"
								}
								reqW, dctxW := mkLive(wQ2, wPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec2)})
								if tc.unclearNew {
									respW, okW, missW, errW := replayer.MatchWithEngineForTest(ctx, zap.New(coreW), reqW, mmW, dctxW, engDetect)
									if errW != nil || !okW || okRowsOf(respW) != 41 {
										t.Fatalf("words write %s (%s->%s) must serve T1 (41), got ok=%v rows=%d err=%v miss=%s", tc.name, tc.rec1, tc.rec2, okW, okRowsOf(respW), errW, missW)
									}
									if got := logsW.FilterMessage(soleNoticeMsg).Len(); got != 1 {
										t.Fatalf("words write %s expected 1 notice, got %d", tc.name, got)
									}
									if len(mw1.Noise) != 0 || len(mw1.Spec.ReqBodyNoise) != 0 || len(consumedNoiseByName(mmW.GetConsumedMocks(), mw1.Name)) != 0 {
										t.Fatalf("words write %s must persist NO noise mark", tc.name)
									}
								} else {
									respW, okW, missW, errW := replayer.MatchWithEngineForTest(ctx, zap.New(coreW), reqW, mmW, dctxW, nil)
									if errW != nil || okW || respW != nil {
										t.Fatalf("plain-word write %s (%s->%s) must be refused (learning OFF), got ok=%v rows=%d err=%v", tc.name, tc.rec1, tc.rec2, okW, okRowsOf(respW), errW)
									}
									if !strings.Contains(missW, wantField) || !strings.Contains(missW, tc.rec1) || !strings.Contains(missW, tc.rec2) {
										t.Fatalf("plain-word write %s refusal miss must name field %q and both values (%s, %s), got miss=%s", tc.name, wantField, tc.rec1, tc.rec2, missW)
									}
								}

								// 2) wordsnew/fresh WRITE (freshVal recorded by nobody):
								//    - VerdictUnclear: SERVED.
								//    - VerdictDifferent plain words (learning OFF): REFUSED naming field + both values.
								mwn1 := mkWrite("m-wn-"+tc.name+"-1", wQ1, wPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec1)}, 51, t0)
								mwn2 := mkWrite("m-wn-"+tc.name+"-2", wQ2, wPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec2)}, 52, otherAt)
								mmWN := setupSoleOwnWriteManager(t, "tc-wn-"+tc.name, []*models.Mock{mwn1, mwn2}, []*models.Mock{mwn1}, nil, winStart, winEnd, nil)
								reqWN, dctxWN := mkLive(wQ3, wPrep, []mysql.Parameter{strParam("core"), strParam(tc.freshVal)})
								if tc.unclearNew {
									respWN, okWN, missWN, errWN := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqWN, mmWN, dctxWN, nil)
									if errWN != nil || !okWN || okRowsOf(respWN) != 51 {
										t.Fatalf("wordsnew/fresh write %s (%s->%s) must serve T1 (51), got ok=%v rows=%d err=%v miss=%s", tc.name, tc.rec1, tc.freshVal, okWN, okRowsOf(respWN), errWN, missWN)
									}
								} else {
									respWN, okWN, missWN, errWN := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqWN, mmWN, dctxWN, nil)
									if errWN != nil || okWN || respWN != nil {
										t.Fatalf("plain-word fresh write %s (%s->%s) must be refused (learning OFF), got ok=%v rows=%d err=%v", tc.name, tc.rec1, tc.freshVal, okWN, okRowsOf(respWN), errWN)
									}
									if !strings.Contains(missWN, wantField) || !strings.Contains(missWN, tc.rec1) || !strings.Contains(missWN, tc.freshVal) {
										t.Fatalf("plain-word fresh write %s refusal miss must name field %q and both values (%s, %s), got miss=%s", tc.name, wantField, tc.rec1, tc.freshVal, missWN)
									}
								}

								// 3) wordsnew/fresh READ (freshVal recorded by nobody):
								//    - VerdictUnclear: SERVED.
								//    - VerdictDifferent plain words (learning OFF): REFUSED naming field + both values.
								rPrep := "SELECT name FROM words_r_" + tc.name + " WHERE team = ? AND slot = ?"
								rQ1 := "SELECT name FROM words_r_" + tc.name + " WHERE team = 'core' AND slot = '" + tc.rec1 + "'"
								rQ2 := "SELECT name FROM words_r_" + tc.name + " WHERE team = 'core' AND slot = '" + tc.rec2 + "'"
								rQ3 := "SELECT name FROM words_r_" + tc.name + " WHERE team = 'core' AND slot = '" + tc.freshVal + "'"
								mrn1 := mkWrite("m-rn-"+tc.name+"-1", rQ1, rPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec1)}, 61, t0)
								mrn2 := mkWrite("m-rn-"+tc.name+"-2", rQ2, rPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec2)}, 62, otherAt)
								mmRN := setupSoleOwnWriteManager(t, "tc-rn-"+tc.name, []*models.Mock{mrn1, mrn2}, []*models.Mock{mrn1}, nil, winStart, winEnd, nil)
								reqRN, dctxRN := mkLive(rQ3, rPrep, []mysql.Parameter{strParam("core"), strParam(tc.freshVal)})
								if tc.unclearNew {
									respRN, okRN, missRN, errRN := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqRN, mmRN, dctxRN, nil)
									if errRN != nil || !okRN || okRowsOf(respRN) != 61 {
										t.Fatalf("wordsnew/fresh read %s (%s->%s) must serve T1 (61), got ok=%v rows=%d err=%v miss=%s", tc.name, tc.rec1, tc.freshVal, okRN, okRowsOf(respRN), errRN, missRN)
									}
								} else {
									respRN, okRN, missRN, errRN := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqRN, mmRN, dctxRN, nil)
									if errRN != nil || okRN || respRN != nil {
										t.Fatalf("plain-word fresh read %s (%s->%s) must be refused (learning OFF), got ok=%v rows=%d err=%v", tc.name, tc.rec1, tc.freshVal, okRN, okRowsOf(respRN), errRN)
									}
									if !strings.Contains(missRN, wantField) || !strings.Contains(missRN, tc.rec1) || !strings.Contains(missRN, tc.freshVal) {
										t.Fatalf("plain-word fresh read %s refusal miss must name field %q and both values (%s, %s), got miss=%s", tc.name, wantField, tc.rec1, tc.freshVal, missRN)
									}
								}

								// 4) words/slot READ (rec2 recorded in T2 -> isKnownRecordedRead==true): must stay S22 (never serve T1).
								mr1 := mkWrite("m-rk-"+tc.name+"-1", rQ1, rPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec1)}, 71, t0)
								mr2 := mkWrite("m-rk-"+tc.name+"-2", rQ2, rPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec2)}, 72, t0.Add(-5*time.Minute))
								mr2.Spec.Metadata["type"] = "config"
								mr2.TestModeInfo.Lifetime = models.LifetimeSession
								mr2.TestModeInfo.IsFiltered = false
								mmRK := setupSoleOwnWriteManager(t, "tc-rk-"+tc.name, []*models.Mock{mr1, mr2}, []*models.Mock{mr1}, []*models.Mock{mr2}, winStart, winEnd, nil)
								reqRK, dctxRK := mkLive(rQ2, rPrep, []mysql.Parameter{strParam("core"), strParam(tc.rec2)})
								respRK, okRK, missRK, errRK := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqRK, mmRK, dctxRK, nil)
								if errRK != nil || !okRK || okRowsOf(respRK) != 72 {
									t.Fatalf("known words/slot read %s must return T2 exact recording (72), got ok=%v rows=%d err=%v miss=%s", tc.name, okRK, okRowsOf(respRK), errRK, missRK)
								}
							})
						}
					})

					t.Run("person_and_personnew_refused_write_and_read", func(t *testing.T) {
						persons := []struct {
							name string
							rec1 string
							rec2 string
							new3 string
						}{
							{"slash_alice_bob_carol", "alice/db", "bob/db", "carol/db"},
							{"colon_user_alice_bob_carol", "user:alice", "user:bob", "user:carol"},
							{"slash_dave_erin_frank", "dave/db", "erin/db", "frank/db"},
							{"colon_user_grace_heidi_ivan", "user:grace", "user:heidi", "user:ivan"},
							{"slash_judy_mallory_oscar", "judy/cache", "mallory/cache", "oscar/cache"},
						}
						for _, pc := range persons {
							t.Run(pc.name, func(t *testing.T) {
								wPrep := "INSERT INTO person_w_" + pc.name + " (team, slot) VALUES (?, ?)"
								wQ1 := "INSERT INTO person_w_" + pc.name + " (team, slot) VALUES ('core', '" + pc.rec1 + "')"
								wQ2 := "INSERT INTO person_w_" + pc.name + " (team, slot) VALUES ('core', '" + pc.rec2 + "')"
								wQ3 := "INSERT INTO person_w_" + pc.name + " (team, slot) VALUES ('core', '" + pc.new3 + "')"

								// person WRITE (rec2 recorded in T2): MUST be refused.
								mw1 := mkWrite("m-pw-"+pc.name+"-1", wQ1, wPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec1)}, 1, t0)
								mw2 := mkWrite("m-pw-"+pc.name+"-2", wQ2, wPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec2)}, 2, otherAt)
								mmPW := setupSoleOwnWriteManager(t, "tc-pw-"+pc.name, []*models.Mock{mw1, mw2}, []*models.Mock{mw1}, nil, winStart, winEnd, nil)
								reqPW, dctxPW := mkLive(wQ2, wPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec2)})
								if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqPW, mmPW, dctxPW, nil); err != nil || ok {
									t.Fatalf("person write %s (%s->%s) must be refused, got ok=%v err=%v", pc.name, pc.rec1, pc.rec2, ok, err)
								}

								// personnew WRITE (new3 recorded by nobody): colon WHO prefixes
								// (user:alice -> user:carol) stay refused by the shared judge,
								// while slash prefixes (alice/db -> carol/db) are left to the
								// shared judge without a parser-local Unclear override so valid
								// slash values like timezones (Asia/Kolkata -> Europe/Berlin)
								// are never refused.
								if strings.Contains(pc.rec1, ":") {
									mwn1 := mkWrite("m-pwn-"+pc.name+"-1", wQ1, wPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec1)}, 1, t0)
									mwn2 := mkWrite("m-pwn-"+pc.name+"-2", wQ2, wPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec2)}, 2, otherAt)
									mmPWN := setupSoleOwnWriteManager(t, "tc-pwn-"+pc.name, []*models.Mock{mwn1, mwn2}, []*models.Mock{mwn1}, nil, winStart, winEnd, nil)
									reqPWN, dctxPWN := mkLive(wQ3, wPrep, []mysql.Parameter{strParam("core"), strParam(pc.new3)})
									if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqPWN, mmPWN, dctxPWN, nil); err != nil || ok {
										t.Fatalf("personnew write %s (%s->%s) must be refused, got ok=%v err=%v", pc.name, pc.rec1, pc.new3, ok, err)
									}
								}

								// person READ (rec2 recorded in T2, no shared pool): MUST be refused (never serve T1).
								rPrep := "SELECT name FROM person_r_" + pc.name + " WHERE team = ? AND slot = ?"
								rQ1 := "SELECT name FROM person_r_" + pc.name + " WHERE team = 'core' AND slot = '" + pc.rec1 + "'"
								rQ2 := "SELECT name FROM person_r_" + pc.name + " WHERE team = 'core' AND slot = '" + pc.rec2 + "'"
								rQ3 := "SELECT name FROM person_r_" + pc.name + " WHERE team = 'core' AND slot = '" + pc.new3 + "'"
								mr1 := mkWrite("m-pr-"+pc.name+"-1", rQ1, rPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec1)}, 1, t0)
								mr2 := mkWrite("m-pr-"+pc.name+"-2", rQ2, rPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec2)}, 2, otherAt)
								mmPR := setupSoleOwnWriteManager(t, "tc-pr-"+pc.name, []*models.Mock{mr1, mr2}, []*models.Mock{mr1}, nil, winStart, winEnd, nil)
								reqPR, dctxPR := mkLive(rQ2, rPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec2)})
								if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqPR, mmPR, dctxPR, nil); err != nil || ok {
									t.Fatalf("person read %s (%s->%s) must be refused, got ok=%v err=%v", pc.name, pc.rec1, pc.rec2, ok, err)
								}

								if strings.Contains(pc.rec1, ":") {
									mrn1 := mkWrite("m-prn-"+pc.name+"-1", rQ1, rPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec1)}, 1, t0)
									mrn2 := mkWrite("m-prn-"+pc.name+"-2", rQ2, rPrep, []mysql.Parameter{strParam("core"), strParam(pc.rec2)}, 2, otherAt)
									mmPRN := setupSoleOwnWriteManager(t, "tc-prn-"+pc.name, []*models.Mock{mrn1, mrn2}, []*models.Mock{mrn1}, nil, winStart, winEnd, nil)
									reqPRN, dctxPRN := mkLive(rQ3, rPrep, []mysql.Parameter{strParam("core"), strParam(pc.new3)})
									if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqPRN, mmPRN, dctxPRN, nil); err != nil || ok {
										t.Fatalf("personnew read %s (%s->%s) must be refused, got ok=%v err=%v", pc.name, pc.rec1, pc.new3, ok, err)
									}
								}
							})
						}
					})

					// v3.13.23 has no sole_own_write and refuses unmarked plain words;
					// per INBOX 14:35 #1 / 14:48 ([dedup] YES 11:13), weekly->monthly
					// at an unmarked slot (VerdictDifferent) MUST refuse (learning OFF)
					// and name the differing field and both values.
					t.Run("plain_word_slot_write_weekly_to_monthly_refused", func(t *testing.T) {
						const (
							planPrep = "INSERT INTO plans (team, slot) VALUES (?, ?)"
							planQ1   = "INSERT INTO plans (team, slot) VALUES ('core', 'weekly')"
							planQ2   = "INSERT INTO plans (team, slot) VALUES ('core', 'monthly')"
						)
						m1 := mkWrite("m-plan-t1", planQ1, planPrep, []mysql.Parameter{strParam("core"), strParam("weekly")}, 31, t0)
						m2 := mkWrite("m-plan-t2", planQ2, planPrep, []mysql.Parameter{strParam("core"), strParam("monthly")}, 32, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-plan-1", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)

						core, logs := observer.New(zapcore.InfoLevel)
						obsLogger := zap.New(core)
						wantField := "body.query.literals.1"
						if isExec {
							wantField = "body.parameters.1.value"
						}
						req, dctx := mkLive(planQ2, planPrep, []mysql.Parameter{strParam("core"), strParam("monthly")})

						resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, obsLogger, req, mm, dctx, nil)
						if err != nil || ok || resp != nil {
							t.Fatalf("plain-word sole unused own write weekly->monthly must be refused (learning OFF), got ok=%v rows=%d err=%v", ok, okRowsOf(resp), err)
						}
						if !strings.Contains(miss, wantField) || !strings.Contains(miss, "weekly") || !strings.Contains(miss, "monthly") {
							t.Fatalf("weekly->monthly refusal miss must name field %q and both values (weekly, monthly), got miss=%s", wantField, miss)
						}
						if got := logs.FilterMessage(soleNoticeMsg).Len(); got != 0 {
							t.Fatalf("expected 0 sole-own-write notices on refused weekly->monthly, got %d", got)
						}

						// Same weekly->monthly write MUST also stay refused when monthly came from inbound request.
						m1Inb := mkWrite("m-plan-inb-1", planQ1, planPrep, []mysql.Parameter{strParam("core"), strParam("weekly")}, 31, t0)
						m2Inb := mkWrite("m-plan-inb-2", planQ2, planPrep, []mysql.Parameter{strParam("core"), strParam("monthly")}, 32, otherAt)
						mmInb := setupSoleOwnWriteManager(t, "tc-plan-inb", []*models.Mock{m1Inb, m2Inb}, []*models.Mock{m1Inb}, nil, winStart, winEnd, []string{"monthly"})
						reqInb, dctxInb := mkLive(planQ2, planPrep, []mysql.Parameter{strParam("core"), strParam("monthly")})
						if _, okInb, _, errInb := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqInb, mmInb, dctxInb, nil); errInb != nil || okInb {
							t.Fatalf("inbound-origin monthly write must be refused, got ok=%v err=%v", okInb, errInb)
						}
					})

					t.Run("swapamt_write_refused", func(t *testing.T) {
						const prep = "INSERT INTO swapamt_w(amount, city) VALUES (?, ?)"
						m1 := mkWrite("m-swap-1", "INSERT INTO swapamt_w(amount, city) VALUES (5213, 'Pune')", prep, []mysql.Parameter{intParam(5213), strParam("Pune")}, 1, t0)
						m2 := mkWrite("m-swap-2", "INSERT INTO swapamt_w(amount, city) VALUES (5226, 'Pune')", prep, []mysql.Parameter{intParam(5226), strParam("Pune")}, 2, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-swap", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
						req, dctx := mkLive("INSERT INTO swapamt_w(amount, city) VALUES (5226, 'Pune')", prep, []mysql.Parameter{intParam(5226), strParam("Pune")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, replayer.NoiseEngineForTest(true, false)); err != nil || ok {
							t.Fatalf("swapamt write must be refused, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("bizamt_write_refused", func(t *testing.T) {
						const prep = "INSERT INTO bizamt_w(amount, city) VALUES (?, ?)"
						m1 := mkWrite("m-biz-1", "INSERT INTO bizamt_w(amount, city) VALUES (4101, 'Pune')", prep, []mysql.Parameter{intParam(4101), strParam("Pune")}, 1, t0)
						m2 := mkWrite("m-biz-2", "INSERT INTO bizamt_w(amount, city) VALUES (8307, 'Pune')", prep, []mysql.Parameter{intParam(8307), strParam("Pune")}, 2, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-biz", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
						req, dctx := mkLive("INSERT INTO bizamt_w(amount, city) VALUES (8307, 'Pune')", prep, []mysql.Parameter{intParam(8307), strParam("Pune")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
							t.Fatalf("bizamt write must be refused, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("neigh_write_refused", func(t *testing.T) {
						const prep = "INSERT INTO neigh_w(amount, city) VALUES (?, ?)"
						m1 := mkWrite("m-neigh-1", "INSERT INTO neigh_w(amount, city) VALUES (6101, 'Pune')", prep, []mysql.Parameter{intParam(6101), strParam("Pune")}, 1, t0)
						m2 := mkWrite("m-neigh-2", "INSERT INTO neigh_w(amount, city) VALUES (7303, 'Pune')", prep, []mysql.Parameter{intParam(7303), strParam("Pune")}, 2, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-neigh", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
						req, dctx := mkLive("INSERT INTO neigh_w(amount, city) VALUES (7303, 'Pune')", prep, []mysql.Parameter{intParam(7303), strParam("Pune")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
							t.Fatalf("neigh write must be refused, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("short_values_write_refused", func(t *testing.T) {
						cases := []struct {
							name string
							prep string
							q1   string
							q2   string
							p1   []mysql.Parameter
							p2   []mysql.Parameter
							inb  []string
						}{
							{
								name: "shortcity",
								prep: "INSERT INTO shortcity_w(place, city) VALUES (?, ?)",
								q1:   "INSERT INTO shortcity_w(place, city) VALUES ('Goa', 'Pune')",
								q2:   "INSERT INTO shortcity_w(place, city) VALUES ('Leh', 'Pune')",
								p1:   []mysql.Parameter{strParam("Goa"), strParam("Pune")},
								p2:   []mysql.Parameter{strParam("Leh"), strParam("Pune")},
							},
							{
								name: "shortcity_inbound_goa_kochi",
								prep: "INSERT INTO shortcity_w(place, city) VALUES (?, ?)",
								q1:   "INSERT INTO shortcity_w(place, city) VALUES ('Goa', 'Pune')",
								q2:   "INSERT INTO shortcity_w(place, city) VALUES ('Kochi', 'Pune')",
								p1:   []mysql.Parameter{strParam("Goa"), strParam("Pune")},
								p2:   []mysql.Parameter{strParam("Kochi"), strParam("Pune")},
								inb:  []string{"Kochi"},
							},
							{
								name: "shortword",
								prep: "INSERT INTO shortword_w(tier, city) VALUES (?, ?)",
								q1:   "INSERT INTO shortword_w(tier, city) VALUES ('vip', 'Pune')",
								q2:   "INSERT INTO shortword_w(tier, city) VALUES ('reg', 'Pune')",
								p1:   []mysql.Parameter{strParam("vip"), strParam("Pune")},
								p2:   []mysql.Parameter{strParam("reg"), strParam("Pune")},
							},
							{
								name: "short_code_mix",
								prep: "INSERT INTO mix_w(team, k) VALUES (?, ?)",
								q1:   "INSERT INTO mix_w(team, k) VALUES ('core', 'mix-1')",
								q2:   "INSERT INTO mix_w(team, k) VALUES ('core', 'mix-0')",
								p1:   []mysql.Parameter{strParam("core"), strParam("mix-1")},
								p2:   []mysql.Parameter{strParam("core"), strParam("mix-0")},
							},
							{
								name: "entity_cart_colon",
								prep: "INSERT INTO cart_w(team, k) VALUES (?, ?)",
								q1:   "INSERT INTO cart_w(team, k) VALUES ('core', 'cart:1001')",
								q2:   "INSERT INTO cart_w(team, k) VALUES ('core', 'cart:1002')",
								p1:   []mysql.Parameter{strParam("core"), strParam("cart:1001")},
								p2:   []mysql.Parameter{strParam("core"), strParam("cart:1002")},
							},
							{
								name: "entity_order_underscore",
								prep: "INSERT INTO ord_w(team, k) VALUES (?, ?)",
								q1:   "INSERT INTO ord_w(team, k) VALUES ('core', 'order_42')",
								q2:   "INSERT INTO ord_w(team, k) VALUES ('core', 'order_43')",
								p1:   []mysql.Parameter{strParam("core"), strParam("order_42")},
								p2:   []mysql.Parameter{strParam("core"), strParam("order_43")},
							},
							{
								name: "entity_c_dash",
								prep: "INSERT INTO cdash_w(team, k) VALUES (?, ?)",
								q1:   "INSERT INTO cdash_w(team, k) VALUES ('core', 'c-17')",
								q2:   "INSERT INTO cdash_w(team, k) VALUES ('core', 'c-18')",
								p1:   []mysql.Parameter{strParam("core"), strParam("c-17")},
								p2:   []mysql.Parameter{strParam("core"), strParam("c-18")},
							},
							{
								name: "shortword_vip_pro",
								prep: "INSERT INTO vip_w(tier, city) VALUES (?, ?)",
								q1:   "INSERT INTO vip_w(tier, city) VALUES ('vip', 'Pune')",
								q2:   "INSERT INTO vip_w(tier, city) VALUES ('pro', 'Pune')",
								p1:   []mysql.Parameter{strParam("vip"), strParam("Pune")},
								p2:   []mysql.Parameter{strParam("pro"), strParam("Pune")},
							},
						}
						for _, tc := range cases {
							t.Run(tc.name, func(t *testing.T) {
								m1 := mkWrite("m-"+tc.name+"-1", tc.q1, tc.prep, tc.p1, 1, t0)
								m2 := mkWrite("m-"+tc.name+"-2", tc.q2, tc.prep, tc.p2, 2, otherAt)
								mm := setupSoleOwnWriteManager(t, "tc-"+tc.name, []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, tc.inb)
								req, dctx := mkLive(tc.q2, tc.prep, tc.p2)
								if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
									t.Fatalf("%s write must be refused, got ok=%v err=%v", tc.name, ok, err)
								}
							})
						}
					})

					t.Run("who_column_write_refused", func(t *testing.T) {
						whoCases := []struct {
							name string
							col  string
							v1   string
							v2   string
						}{
							{"customer_slash", "customer", "alice/db", "alice/cache"},
							{"customer_plain", "customer", "alice", "bobby"},
							{"tenant_plain", "tenant", "weekly", "monthly"},
						}
						for _, wc := range whoCases {
							t.Run(wc.name, func(t *testing.T) {
								prep := "INSERT INTO orders (team, " + wc.col + ") VALUES (?, ?)"
								q1 := "INSERT INTO orders (team, " + wc.col + ") VALUES ('core', '" + wc.v1 + "')"
								q2 := "INSERT INTO orders (team, " + wc.col + ") VALUES ('core', '" + wc.v2 + "')"
								m1 := mkWrite("m-who-"+wc.name+"-1", q1, prep, []mysql.Parameter{strParam("core"), strParam(wc.v1)}, 1, t0)
								m2 := mkWrite("m-who-"+wc.name+"-2", q2, prep, []mysql.Parameter{strParam("core"), strParam(wc.v2)}, 2, otherAt)
								mm := setupSoleOwnWriteManager(t, "tc-who-"+wc.name, []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
								req, dctx := mkLive(q2, prep, []mysql.Parameter{strParam("core"), strParam(wc.v2)})
								if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
									t.Fatalf("identity column %q write must be refused, got ok=%v err=%v", wc.col, ok, err)
								}
							})
						}
					})

					t.Run("two_unused_own_writes_refused", func(t *testing.T) {
						q1b := "INSERT INTO slot_write_1 (team, slot) VALUES ('core', 'bob/db')"
						m1a := mkWrite("m-two-1a", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m1b := mkWrite("m-two-1b", q1b, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("bob/db")}, 12, t0.Add(10*time.Millisecond))
						m2 := mkWrite("m-two-2", slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-two", []*models.Mock{m1a, m1b, m2}, []*models.Mock{m1a, m1b}, nil, winStart, winEnd, nil)
						req, dctx := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
							t.Fatalf("two unused own writes must be refused, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("two_differing_slots_refused", func(t *testing.T) {
						qDiff2 := "INSERT INTO slot_write_1 (team, slot) VALUES ('edge', 'alice/cache')"
						m1 := mkWrite("m-diff2-1", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2 := mkWrite("m-diff2-2", qDiff2, slotPrepSQL, []mysql.Parameter{strParam("edge"), strParam("alice/cache")}, 22, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-diff2", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
						req, dctx := mkLive(qDiff2, slotPrepSQL, []mysql.Parameter{strParam("edge"), strParam("alice/cache")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
							t.Fatalf("write differing in two slots must be refused, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("mock_replay_session_refused", func(t *testing.T) {
						m1 := mkWrite("m-mrs-1", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2 := mkWrite("m-mrs-2", slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-mrs", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
						mm.SetMockReplaySession(true)
						req, dctx := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
							t.Fatalf("mock replay session must refuse sole own write fallback, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("noise_strict_refused", func(t *testing.T) {
						m1 := mkWrite("m-strict-1", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2 := mkWrite("m-strict-2", slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-strict", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
						strictEng := replayer.NoiseEngineForTest(false, true)
						req, dctx := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, strictEng); err != nil || ok {
							t.Fatalf("noise strict mode must refuse sole own write fallback, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("inbound_origin_value_refused", func(t *testing.T) {
						m1 := mkWrite("m-inb-1", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2 := mkWrite("m-inb-2", slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-inb", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, []string{"alice/cache"})
						req, dctx := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
							t.Fatalf("inbound-origin value must be refused, got ok=%v err=%v", ok, err)
						}
					})

					t.Run("phrase_index_cut_handshake_still_serves_slot_write", func(t *testing.T) {
						hs := &models.Mock{
							Version: models.GetVersion(),
							Kind:    models.MySQL,
							Name:    "m-hs-percent",
							Spec: models.MockSpec{
								Metadata: map[string]string{
									"type":             "config",
									"connID":           "0",
									"database":         "shop",
									"requestOperation": "HandshakeV10",
								},
								ReqTimestampMock: t0.Add(-10 * time.Second),
								ResTimestampMock: t0.Add(-10*time.Second + time.Millisecond),
								MySQLRequests: []mysql.Request{{
									PacketBundle: mysql.PacketBundle{
										Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 1}, Type: "HandshakeResponse41"},
										Message: &mysql.HandshakeResponse41Packet{
											Username:     "root",
											Database:     "shop",
											AuthResponse: []byte("ab%ZZcd=1&x=2"),
										},
									},
								}},
								MySQLResponses: []mysql.Response{{
									PacketBundle: mysql.PacketBundle{
										Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 2}, Type: "OK"},
										Message: &mysql.OKPacket{AffectedRows: 0, StatusFlags: 0x0002},
									},
								}},
							},
						}
						hs.TestModeInfo.Lifetime = models.LifetimeSession
						m1 := mkWrite("m-pcut-1", slotQ1, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2 := mkWrite("m-pcut-2", slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
						mm := setupSoleOwnWriteManager(t, "tc-pcut", []*models.Mock{hs, m1, m2}, []*models.Mock{m1}, []*models.Mock{hs}, winStart, winEnd, nil)
						req, dctx := mkLive(slotQ2, slotPrepSQL, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, replayer.NoiseEngineForTest(true, false))
						if err != nil || !ok || okRowsOf(resp) != 11 {
							t.Fatalf("slot write must still serve T1 (11) when handshake bytes cut phrase index, got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
						}
					})

					t.Run("slot_read_stays_shared_exact_not_sole_own", func(t *testing.T) {
						const (
							readPrep = "SELECT name FROM slot_read_1 WHERE team = ? AND slot = ?"
							readQ1   = "SELECT name FROM slot_read_1 WHERE team = 'core' AND slot = 'alice/db'"
							readQ2   = "SELECT name FROM slot_read_1 WHERE team = 'core' AND slot = 'alice/cache'"
						)
						m1 := mkWrite("m-sread-1", readQ1, readPrep, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2 := mkWrite("m-sread-2", readQ2, readPrep, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, t0.Add(-5*time.Minute))
						m2.Spec.Metadata["type"] = "config"
						m2.TestModeInfo.Lifetime = models.LifetimeSession
						m2.TestModeInfo.IsFiltered = false
						mm := setupSoleOwnWriteManager(t, "tc-sread", []*models.Mock{m1, m2}, []*models.Mock{m1}, []*models.Mock{m2}, winStart, winEnd, nil)
						req, dctx := mkLive(readQ2, readPrep, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil)
						if err != nil || !ok || okRowsOf(resp) != 22 {
							t.Fatalf("slot read must return T2 exact recording (22), never T1 (11): got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
						}

						// Even without a shared pool copy, a read whose exact recording lives
						// only in another test must stay refused (never served via sole-own-write).
						m1b := mkWrite("m-sread-b1", readQ1, readPrep, []mysql.Parameter{strParam("core"), strParam("alice/db")}, 11, t0)
						m2b := mkWrite("m-sread-b2", readQ2, readPrep, []mysql.Parameter{strParam("core"), strParam("alice/cache")}, 22, otherAt)
						mmB := setupSoleOwnWriteManager(t, "tc-sread-b", []*models.Mock{m1b, m2b}, []*models.Mock{m1b}, nil, winStart, winEnd, nil)
						reqB, dctxB := mkLive(readQ2, readPrep, []mysql.Parameter{strParam("core"), strParam("alice/cache")})
						if _, okB, _, errB := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqB, mmB, dctxB, nil); errB != nil || okB {
							t.Fatalf("cross-test read without shared pool must stay refused, got ok=%v err=%v", okB, errB)
						}
					})
				})
			}
		})
	}
}
