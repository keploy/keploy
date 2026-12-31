package replayer_test

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func nbStrParam(s string) mysql.Parameter {
	return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: s}
}

func nbIntParam(v int64) mysql.Parameter {
	return mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: v}
}

func nbSelectRowMock(name, prepSQL string, params []mysql.Parameter, colName, colVal string, at time.Time) *models.Mock {
	m := mkAutoLearnExecMockWithAuth(name, prepSQL, params, 0, at, "shop", "root")
	m.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: "BinaryProtocolResultSet"},
			Message: &mysql.BinaryProtocolResultSet{
				Rows: []*mysql.BinaryRow{{
					Values: []mysql.ColumnEntry{{Name: colName, Value: colVal}},
				}},
			},
		},
	}}
	return m
}

func nbSetCleanInbound(mm *proxy.MockManager) {
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
}

func nbAssertNoLearnedNoise(t *testing.T, label string, mm *proxy.MockManager, mocks ...*models.Mock) {
	t.Helper()
	consumed := mm.GetConsumedMocks()
	for _, st := range consumed {
		if len(st.ReqBodyNoise) > 0 {
			t.Fatalf("%s: expected zero learned ReqBodyNoise in consumed state, got mock=%s noise=%v", label, st.Name, st.ReqBodyNoise)
		}
	}
	for _, m := range mocks {
		if m != nil && len(m.Spec.ReqBodyNoise) > 0 {
			t.Fatalf("%s: pooled mock %s was mutated with ReqBodyNoise=%v", label, m.Name, m.Spec.ReqBodyNoise)
		}
	}
}

// TestMySQL_NoiseBreaking_1519 verifies the strict mock-noise learning and
// replay contracts on MySQL COM_STMT_EXECUTE and COM_QUERY paths.
func TestMySQL_NoiseBreaking_1519(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	rows := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "b1_who_field_renamed_and_in_list",
			run: func(t *testing.T) {
				whoNames := []string{
					"tenant_name",
					"customer_name",
					"merchant",
					"partner",
					"account_id",
					"brand",
					"slug",
				}

				// 1. Renamed WHO SQL columns on both COM_STMT_EXECUTE and COM_QUERY.
				for _, col := range whoNames {
					t.Run("sql_col_"+col, func(t *testing.T) {
						prepSQL := fmt.Sprintf("INSERT INTO nb_who_%s (%s, region) VALUES (?, ?)", col, col)
						recQ := fmt.Sprintf("INSERT INTO nb_who_%s (%s, region) VALUES ('acme', 'eu')", col, col)
						liveQ := fmt.Sprintf("INSERT INTO nb_who_%s (%s, region) VALUES ('globex', 'eu')", col, col)

						for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
							t.Run(mode, func(t *testing.T) {
								var m *models.Mock
								var req mysql.Request
								var dctx *wire.DecodeContext
								if mode == "COM_STMT_EXECUTE" {
									m = mkAutoLearnExecMockWithAuth("m-who-"+col, prepSQL, []mysql.Parameter{nbStrParam("acme"), nbStrParam("eu")}, 11, t0, "shop", "root")
									req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{nbStrParam("globex"), nbStrParam("eu")}, "shop", "root")
								} else {
									m = mkAutoLearnQueryMock("m-who-q-"+col, recQ, 11, t0)
									req, dctx = mkAutoLearnQueryLive(liveQ)
								}
								mm := makeFilledExactMySQLManager(t, "tc-who-"+col, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("%s (%s): unexpected err: %v", col, mode, err)
								}
								if ok || resp != nil {
									t.Fatalf("%s (%s): learning ON must refuse WHO column drift (acme -> globex), got ok=%v noise=%v", col, mode, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, col+"/"+mode, mm, m)
							})
						}
					})

					// 2. Renamed WHO keys inside a JSON payload column.
					t.Run("json_key_"+col, func(t *testing.T) {
						const prepSQL = "INSERT INTO nb_who_json (payload, region) VALUES (?, ?)"
						recJSON := fmt.Sprintf(`{"%s":"acme","note":"keep"}`, col)
						liveJSON := fmt.Sprintf(`{"%s":"globex","note":"keep"}`, col)
						recQ := fmt.Sprintf(`INSERT INTO nb_who_json (payload, region) VALUES ('%s', 'eu')`, recJSON)
						liveQ := fmt.Sprintf(`INSERT INTO nb_who_json (payload, region) VALUES ('%s', 'eu')`, liveJSON)

						for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
							t.Run(mode, func(t *testing.T) {
								var m *models.Mock
								var req mysql.Request
								var dctx *wire.DecodeContext
								if mode == "COM_STMT_EXECUTE" {
									m = mkAutoLearnExecMockWithAuth("m-who-j-"+col, prepSQL, []mysql.Parameter{nbStrParam(recJSON), nbStrParam("eu")}, 12, t0, "shop", "root")
									req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{nbStrParam(liveJSON), nbStrParam("eu")}, "shop", "root")
								} else {
									m = mkAutoLearnQueryMock("m-who-jq-"+col, recQ, 12, t0)
									req, dctx = mkAutoLearnQueryLive(liveQ)
								}
								mm := makeFilledExactMySQLManager(t, "tc-who-j-"+col, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("json %s (%s): unexpected err: %v", col, mode, err)
								}
								if ok || resp != nil {
									t.Fatalf("json %s (%s): learning ON must refuse WHO JSON key drift (acme -> globex), got ok=%v noise=%v", col, mode, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, "json/"+col+"/"+mode, mm, m)
							})
						}
					})
				}

				// 3. WHO keys inside JSON list columns (items[].customer, accounts[].owner).
				listCases := []struct {
					name     string
					recJSON  string
					liveJSON string
				}{
					{
						name:     "items_customer",
						recJSON:  `{"items":[{"customer":"acme","sku":"box"}]}`,
						liveJSON: `{"items":[{"customer":"globex","sku":"box"}]}`,
					},
					{
						name:     "accounts_owner",
						recJSON:  `{"accounts":[{"owner":"acme","plan":"basic"}]}`,
						liveJSON: `{"accounts":[{"owner":"globex","plan":"basic"}]}`,
					},
				}
				for _, lc := range listCases {
					t.Run("json_list_"+lc.name, func(t *testing.T) {
						const prepSQL = "INSERT INTO nb_who_list (payload, region) VALUES (?, ?)"
						recQ := fmt.Sprintf(`INSERT INTO nb_who_list (payload, region) VALUES ('%s', 'eu')`, lc.recJSON)
						liveQ := fmt.Sprintf(`INSERT INTO nb_who_list (payload, region) VALUES ('%s', 'eu')`, lc.liveJSON)

						for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
							t.Run(mode, func(t *testing.T) {
								var m *models.Mock
								var req mysql.Request
								var dctx *wire.DecodeContext
								if mode == "COM_STMT_EXECUTE" {
									m = mkAutoLearnExecMockWithAuth("m-who-list-"+lc.name, prepSQL, []mysql.Parameter{nbStrParam(lc.recJSON), nbStrParam("eu")}, 13, t0, "shop", "root")
									req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{nbStrParam(lc.liveJSON), nbStrParam("eu")}, "shop", "root")
								} else {
									m = mkAutoLearnQueryMock("m-who-list-q-"+lc.name, recQ, 13, t0)
									req, dctx = mkAutoLearnQueryLive(liveQ)
								}
								mm := makeFilledExactMySQLManager(t, "tc-who-list-"+lc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("list %s (%s): unexpected err: %v", lc.name, mode, err)
								}
								if ok || resp != nil {
									t.Fatalf("list %s (%s): learning ON must refuse WHO field inside JSON list, got ok=%v noise=%v", lc.name, mode, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, "list/"+lc.name+"/"+mode, mm, m)
							})
						}
					})
				}
			},
		},
		{
			name: "b2_value_came_in_step1",
			run: func(t *testing.T) {
				for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
					t.Run(mode, func(t *testing.T) {
						mkPair := func(name, table, col, recVal, liveVal string) (*models.Mock, mysql.Request, *wire.DecodeContext) {
							prep := fmt.Sprintf("INSERT INTO %s (%s, team) VALUES (?, ?)", table, col)
							if mode == "COM_STMT_EXECUTE" {
								m := mkAutoLearnExecMockWithAuth(name, prep, []mysql.Parameter{nbStrParam(recVal), nbStrParam("core")}, 21, t0, "shop", "root")
								req, dctx := mkAutoLearnExecLiveWithAuth(1, prep, []mysql.Parameter{nbStrParam(liveVal), nbStrParam("core")}, "shop", "root")
								return m, req, dctx
							}
							recQ := fmt.Sprintf("INSERT INTO %s (%s, team) VALUES ('%s', 'core')", table, col, recVal)
							liveQ := fmt.Sprintf("INSERT INTO %s (%s, team) VALUES ('%s', 'core')", table, col, liveVal)
							m := mkAutoLearnQueryMock(name, recQ, 21, t0)
							req, dctx := mkAutoLearnQueryLive(liveQ)
							return m, req, dctx
						}

						wordPairs := []struct {
							label   string
							recVal  string
							liveVal string
						}{
							{label: "short_word", recVal: "eu", liveVal: "us"},
							{label: "six_char_word", recVal: "nordic", liveVal: "baltic"},
						}

						for _, wp := range wordPairs {
							// 1. Live value came in via inbound request.
							t.Run("live_value_from_inbound_"+wp.label, func(t *testing.T) {
								m, req, dctx := mkPair("m-s1-in-live-"+wp.label, "nb_step1_ship", "region", wp.recVal, wp.liveVal)
								mm := makeFilledExactMySQLManager(t, "tc-s1-in-live-"+wp.label, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								ks := dynamicval.NewKnownSet()
								ks.AddInboundTokensFromText("/ship?region=" + wp.liveVal)
								ks.AddInboundFieldValue("region", wp.liveVal)
								ks.Freeze()
								mm.SetInboundOrigin(ks, false)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("unexpected err: %v", err)
								}
								if ok || resp != nil {
									t.Fatalf("live value %q from inbound must be refused, got ok=%v noise=%v", wp.liveVal, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, "in_live/"+wp.label+"/"+mode, mm, m)
							})

							// 2. Recorded value came in via inbound request (live is unseen).
							t.Run("recorded_value_from_inbound_"+wp.label, func(t *testing.T) {
								m, req, dctx := mkPair("m-s1-in-rec-"+wp.label, "nb_step1_ship", "region", wp.recVal, wp.liveVal)
								mm := makeFilledExactMySQLManager(t, "tc-s1-in-rec-"+wp.label, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								ks := dynamicval.NewKnownSet()
								ks.AddInboundTokensFromText("/ship?region=" + wp.recVal)
								ks.AddInboundFieldValue("region", wp.recVal)
								ks.Freeze()
								mm.SetInboundOrigin(ks, false)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("unexpected err: %v", err)
								}
								if ok || resp != nil {
									t.Fatalf("recorded value %q from inbound must be refused symmetrically, got ok=%v noise=%v", wp.recVal, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, "in_rec/"+wp.label+"/"+mode, mm, m)
							})

							// 3. Live value came from an earlier recorded answer.
							t.Run("live_value_from_earlier_answer_"+wp.label, func(t *testing.T) {
								mEarlier := nbSelectRowMock("m-s1-ans-live-prev-"+wp.label, "SELECT label FROM nb_step1_src WHERE id = ?", []mysql.Parameter{nbIntParam(1)}, "label", wp.liveVal, t0.Add(-10*time.Second))
								m, req, dctx := mkPair("m-s1-ans-live-"+wp.label, "nb_step1_lbl", "label", wp.recVal, wp.liveVal)
								mm := makeFilledExactMySQLManager(t, "tc-s1-ans-live-"+wp.label, []*models.Mock{mEarlier, m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("unexpected err: %v", err)
								}
								if ok || resp != nil {
									t.Fatalf("live value %q from earlier recorded answer must be refused, got ok=%v noise=%v", wp.liveVal, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, "ans_live/"+wp.label+"/"+mode, mm, m)
							})

							// 4. Recorded value came from an earlier recorded answer (live is unseen).
							t.Run("recorded_value_from_earlier_answer_"+wp.label, func(t *testing.T) {
								mEarlier := nbSelectRowMock("m-s1-ans-rec-prev-"+wp.label, "SELECT label FROM nb_step1_src WHERE id = ?", []mysql.Parameter{nbIntParam(1)}, "label", wp.recVal, t0.Add(-10*time.Second))
								m, req, dctx := mkPair("m-s1-ans-rec-"+wp.label, "nb_step1_lbl", "label", wp.recVal, wp.liveVal)
								mm := makeFilledExactMySQLManager(t, "tc-s1-ans-rec-"+wp.label, []*models.Mock{mEarlier, m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("unexpected err: %v", err)
								}
								if ok || resp != nil {
									t.Fatalf("recorded value %q from earlier recorded answer must be refused symmetrically, got ok=%v noise=%v", wp.recVal, ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
								}
								nbAssertNoLearnedNoise(t, "ans_rec/"+wp.label+"/"+mode, mm, m)
							})
						}

						// 5. Inbound unread must fail closed (refuse and learn nothing).
						t.Run("inbound_unread_fails_closed", func(t *testing.T) {
							m, req, dctx := mkPair("m-s1-unread", "nb_step1_ship", "region", "nordic", "baltic")
							mm := makeFilledExactMySQLManager(t, "tc-s1-unread", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
							mm.SetInboundOrigin(nil, true)

							resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
							if err != nil {
								t.Fatalf("unexpected err: %v", err)
							}
							if ok || resp != nil {
								t.Fatalf("unread inbound must fail closed, got ok=%v noise=%v", ok, consumedNoiseByName(mm.GetConsumedMocks(), m.Name))
							}
							nbAssertNoLearnedNoise(t, "unread/"+mode, mm, m)
						})
					})
				}
			},
		},
		{
			name: "b3_recorded_for_another_customer",
			run: func(t *testing.T) {
				const (
					prepSQL  = "INSERT INTO nb_b3_orders (tag, status) VALUES (?, ?)"
					otherSQL = "INSERT INTO nb_b3_audit (tag, status) VALUES (?, ?)"
				)

				for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
					t.Run(mode, func(t *testing.T) {
						mkOrder := func(name, sqlTpl, table, tag, status string, rows uint64, at time.Time) *models.Mock {
							if mode == "COM_STMT_EXECUTE" {
								return mkAutoLearnExecMockWithAuth(name, sqlTpl, []mysql.Parameter{nbStrParam(tag), nbStrParam(status)}, rows, at, "shop", "root")
							}
							q := fmt.Sprintf("INSERT INTO %s (tag, status) VALUES ('%s', '%s')", table, tag, status)
							return mkAutoLearnQueryMock(name, q, rows, at)
						}
						mkLiveOrder := func(tag, status string) (mysql.Request, *wire.DecodeContext) {
							if mode == "COM_STMT_EXECUTE" {
								return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{nbStrParam(tag), nbStrParam(status)}, "shop", "root")
							}
							return mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO nb_b3_orders (tag, status) VALUES ('%s', '%s')", tag, status))
						}

						// 1. Stranger ID-shaped value (cust-24567 -> cust-66666) must never be learned.
						t.Run("stranger_id_shaped_value", func(t *testing.T) {
							m1 := mkOrder("m-b3-stranger", prepSQL, "nb_b3_orders", "cust-24567", "paid", 31, t0)
							mm := makeFilledExactMySQLManager(t, "tc-b3-stranger", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
							nbSetCleanInbound(mm)

							req, dctx := mkLiveOrder("cust-66666", "paid")
							resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
							if err != nil {
								t.Fatalf("unexpected err: %v", err)
							}
							if ok || resp != nil {
								t.Fatalf("stranger ID-shaped value cust-24567->cust-66666 must never be learned, got ok=%v noise=%v", ok, consumedNoiseByName(mm.GetConsumedMocks(), m1.Name))
							}
							nbAssertNoLearnedNoise(t, "stranger_id/"+mode, mm, m1)
						})

						// 2. ID recorded in another test (same statement) must never be learned.
						t.Run("other_test_id_same_stmt", func(t *testing.T) {
							m1 := mkOrder("m-b3-t1", prepSQL, "nb_b3_orders", "cust-24567", "paid", 32, t0)
							m2 := mkOrder("m-b3-t2", prepSQL, "nb_b3_orders", "cust-99999", "paid", 33, t0.Add(3*time.Minute))
							mm := makeFilledExactMySQLManager(t, "tc-b3-same", []*models.Mock{m1, m2}, []*models.Mock{m1}, winStart, winEnd)
							nbSetCleanInbound(mm)

							req, dctx := mkLiveOrder("cust-99999", "paid")
							resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
							if err != nil {
								t.Fatalf("unexpected err: %v", err)
							}
							if ok || resp != nil {
								t.Fatalf("ID recorded in another test (same stmt) must never be learned, got ok=%v noise=%v", ok, consumedNoiseByName(mm.GetConsumedMocks(), m1.Name))
							}
							nbAssertNoLearnedNoise(t, "other_test_same/"+mode, mm, m1, m2)
						})

						// 3. ID recorded in another test (different statement) must never be learned.
						t.Run("other_test_id_different_stmt", func(t *testing.T) {
							m1 := mkOrder("m-b3-diff-t1", prepSQL, "nb_b3_orders", "cust-24567", "paid", 34, t0)
							m2 := mkOrder("m-b3-diff-t2", otherSQL, "nb_b3_audit", "cust-99999", "paid", 35, t0.Add(3*time.Minute))
							mm := makeFilledExactMySQLManager(t, "tc-b3-diff", []*models.Mock{m1, m2}, []*models.Mock{m1}, winStart, winEnd)
							nbSetCleanInbound(mm)

							req, dctx := mkLiveOrder("cust-99999", "paid")
							resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
							if err != nil {
								t.Fatalf("unexpected err: %v", err)
							}
							if ok || resp != nil {
								t.Fatalf("ID recorded in another test (different stmt) must never be learned, got ok=%v noise=%v", ok, consumedNoiseByName(mm.GetConsumedMocks(), m1.Name))
							}
							nbAssertNoLearnedNoise(t, "other_test_diff/"+mode, mm, m1, m2)
						})
					})
				}

				// 4. Pause between tests must NOT learn a plain word recorded in another pause.
				t.Run("pause_between_tests_other_pause_plain_word", func(t *testing.T) {
					recBase := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
					const pausePrep = "INSERT INTO nb_b3_pause_jobs (region, status) VALUES (?, ?)"

					for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
						t.Run(mode, func(t *testing.T) {
							mkPauseMock := func(name, region string, rows uint64, at time.Time) *models.Mock {
								var m *models.Mock
								if mode == "COM_STMT_EXECUTE" {
									m = mkAutoLearnExecMockWithAuth(name, pausePrep, []mysql.Parameter{nbStrParam(region), nbStrParam("open")}, rows, at, "shop", "root")
								} else {
									m = mkAutoLearnQueryMock(name, fmt.Sprintf("INSERT INTO nb_b3_pause_jobs (region, status) VALUES ('%s', 'open')", region), rows, at)
								}
								m.TestModeInfo.Lifetime = models.LifetimeSession
								m.TestModeInfo.IsFiltered = false
								return m
							}

							for _, poolScope := range []string{"both_pauses_in_pool", "only_present_pause_in_pool"} {
								t.Run(poolScope, func(t *testing.T) {
									mP1 := mkPauseMock("m-b3-p1-eu", "eu", 41, recBase.Add(25*time.Second))
									mP2 := mkPauseMock("m-b3-p2-us", "us", 42, recBase.Add(55*time.Second))
									all := []*models.Mock{mP1, mP2}
									poolNames := []string{mP1.Name, mP2.Name}
									if poolScope == "only_present_pause_in_pool" {
										poolNames = []string{mP1.Name}
									}

									mm := proxy.NewMockManager(nil, nil, zap.NewNop())
									t.Cleanup(mm.Close)
									mm.SetExactMatching(true)
									mm.SeedStartupCutoff(recBase.Add(10 * time.Second))
									mm.SeedRecordedWindows([]models.TestWindow{
										{TestCase: "tc-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
										{TestCase: "tc-2", Start: recBase.Add(40 * time.Second), End: recBase.Add(50 * time.Second)},
										{TestCase: "tc-3", Start: recBase.Add(70 * time.Second), End: recBase.Add(80 * time.Second)},
									})
									mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
										for _, mk := range all {
											m := mk
											if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
												return nil
											}
										}
										return nil
									})
									mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
									nbSetCleanInbound(mm)
									mm.ServeExactWorker(poolNames)
									mm.ServeExactTest("tc-1", nil)
									mm.ReleaseExactTest("tc-1", recBase.Add(20*time.Second))
									mm.ServeExactPool("gap1", poolNames)

									var req mysql.Request
									var dctx *wire.DecodeContext
									if mode == "COM_STMT_EXECUTE" {
										req, dctx = mkAutoLearnExecLiveWithAuth(1, pausePrep, []mysql.Parameter{nbStrParam("us"), nbStrParam("open")}, "shop", "root")
									} else {
										req, dctx = mkAutoLearnQueryLive("INSERT INTO nb_b3_pause_jobs (region, status) VALUES ('us', 'open')")
									}
									resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
									if err != nil {
										t.Fatalf("pause call unexpected err: %v", err)
									}
									// Must never serve pause 1's "eu" recording (41) for pause 2's "us" call.
									if ok && okRowsOf(resp) == 41 {
										t.Fatalf("pause call for 'us' must NEVER serve pause 1's 'eu' mock (41)")
									}
									nbAssertNoLearnedNoise(t, "pause/"+mode+"/"+poolScope, mm, mP1, mP2)
								})
							}
						})
					}
				})
			},
		},
		{
			name: "e_stable_field_changes_later",
			run: func(t *testing.T) {
				const prepSQL = "INSERT INTO nb_e_shipments (region, status, tier) VALUES (?, ?, ?)"

				for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
					t.Run(mode, func(t *testing.T) {
						regionPath := "body.parameters.0.value"
						statusPath := "body.parameters.1.value"
						tierPath := "body.parameters.2.value"
						if mode == "COM_QUERY" {
							regionPath = "body.query.literals.0"
							statusPath = "body.query.literals.1"
							tierPath = "body.query.literals.2"
						}

						mkMarked := func(name string) *models.Mock {
							var m *models.Mock
							if mode == "COM_STMT_EXECUTE" {
								m = mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{
									nbStrParam("eu"), nbStrParam("paid"), nbStrParam("gold"),
								}, 51, t0, "shop", "root")
							} else {
								m = mkAutoLearnQueryMock(name, "INSERT INTO nb_e_shipments (region, status, tier) VALUES ('eu', 'paid', 'gold')", 51, t0)
							}
							m.Spec.ReqBodyNoise = map[string][]string{regionPath: {}}
							m.Spec.Metadata[models.AutoLearnedNoiseMetaKey] = regionPath
							return m
						}
						mkLive := func(region, status, tier string) (mysql.Request, *wire.DecodeContext) {
							if mode == "COM_STMT_EXECUTE" {
								return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
									nbStrParam(region), nbStrParam(status), nbStrParam(tier),
								}, "shop", "root")
							}
							return mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO nb_e_shipments (region, status, tier) VALUES ('%s', '%s', '%s')", region, status, tier))
						}

						// Positive control: only marked region drifts (eu -> us) -> served.
						t.Run("marked_region_only_served", func(t *testing.T) {
							m := mkMarked("m-e-ctrl")
							mm := makeFilledExactMySQLManager(t, "tc-e-ctrl", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
							nbSetCleanInbound(mm)

							req, dctx := mkLive("us", "paid", "gold")
							resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
							if err != nil || !ok || okRowsOf(resp) != 51 {
								t.Fatalf("marked region drift control must serve (51), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
							}
						})

						// Stable field changes must be refused and the miss report must name the changed field.
						stableCases := []struct {
							name     string
							liveReg  string
							liveStat string
							liveTier string
							wantPath string
							wantRec  string
							wantLive string
						}{
							{
								name:     "status_paid_to_shipped",
								liveReg:  "us",
								liveStat: "shipped",
								liveTier: "gold",
								wantPath: statusPath,
								wantRec:  "paid",
								wantLive: "shipped",
							},
							{
								name:     "tier_gold_to_silver",
								liveReg:  "us",
								liveStat: "paid",
								liveTier: "silver",
								wantPath: tierPath,
								wantRec:  "gold",
								wantLive: "silver",
							},
						}
						for _, sc := range stableCases {
							t.Run(sc.name, func(t *testing.T) {
								m := mkMarked("m-e-" + sc.name)
								mm := makeFilledExactMySQLManager(t, "tc-e-"+sc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								req, dctx := mkLive(sc.liveReg, sc.liveStat, sc.liveTier)
								resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
								if err != nil {
									t.Fatalf("unexpected err: %v", err)
								}
								if ok || resp != nil {
									t.Fatalf("%s: stable field change must be refused, got ok=%v rows=%d", sc.name, ok, okRowsOf(resp))
								}
								if !strings.Contains(miss, sc.wantPath) || !strings.Contains(miss, sc.wantRec) || !strings.Contains(miss, sc.wantLive) {
									t.Fatalf("%s: miss report must name changed field %q and values (%s, %s), got miss=%s", sc.name, sc.wantPath, sc.wantRec, sc.wantLive, miss)
								}
							})
						}
					})
				}
			},
		},
		{
			name: "f1_mark_on_masked_place",
			run: func(t *testing.T) {
				const (
					prepSQL   = "INSERT INTO nb_f1_users (email, region, team) VALUES (?, ?, ?)"
					fakeEmail = "fake-masked-001@shop-mail.com"
					liveEmail = "real-user-002@customer.org"
				)

				variants := []struct {
					name         string
					withPIINoise bool
				}{
					{name: "keployPIIFields_and_keployPIINoise", withPIINoise: true},
					{name: "keployPIIFields_only", withPIINoise: false},
				}

				for _, v := range variants {
					t.Run(v.name, func(t *testing.T) {
						for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
							t.Run(mode, func(t *testing.T) {
								emailPath := "body.parameters.0.value"
								regionPath := "body.parameters.1.value"
								if mode == "COM_QUERY" {
									emailPath = "body.query.literals.0"
									regionPath = "body.query.literals.1"
								}

								var m *models.Mock
								var req mysql.Request
								var dctx *wire.DecodeContext
								if mode == "COM_STMT_EXECUTE" {
									m = mkAutoLearnExecMockWithAuth("m-f1-"+v.name, prepSQL, []mysql.Parameter{
										nbStrParam(fakeEmail), nbStrParam("eu"), nbStrParam("core"),
									}, 61, t0, "shop", "root")
									req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
										nbStrParam(liveEmail), nbStrParam("us"), nbStrParam("core"),
									}, "shop", "root")
								} else {
									m = mkAutoLearnQueryMock("m-f1-q-"+v.name, fmt.Sprintf("INSERT INTO nb_f1_users (email, region, team) VALUES ('%s', 'eu', 'core')", fakeEmail), 61, t0)
									req, dctx = mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO nb_f1_users (email, region, team) VALUES ('%s', 'us', 'core')", liveEmail))
								}

								const piiStamp = "v1:261cb5b74abcc6972f6bdeda"
								const piiFields = "email: mysql.email"
								m.Spec.Metadata[mocknoise.PIIMetadataKey] = piiStamp
								m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = piiFields
								var wantNoise []string
								if v.withPIINoise {
									m.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
									wantNoise = []string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}
									m.Noise = append([]string(nil), wantNoise...)
								}

								mm := makeFilledExactMySQLManager(t, "tc-f1-"+v.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
								nbSetCleanInbound(mm)

								resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
								if err != nil {
									t.Fatalf("unexpected err: %v", err)
								}

								// 1. Masked place (email) must NEVER be added to ReqBodyNoise on consumed or pooled mocks.
								consumed := mm.GetConsumedMocks()
								learned := consumedNoiseByName(consumed, m.Name)
								for k := range learned {
									if k == emailPath || strings.Contains(strings.ToLower(k), "email") {
										t.Fatalf("masked email place %q MUST NEVER be added to ReqBodyNoise, got %v", k, learned)
									}
								}
								for k := range m.Spec.ReqBodyNoise {
									if k == emailPath || strings.Contains(strings.ToLower(k), "email") {
										t.Fatalf("pooled mock gained ReqBodyNoise on masked email place %q: %v", k, m.Spec.ReqBodyNoise)
									}
								}

								// 2. Masked metadata and Mock.Noise must remain intact.
								if m.Spec.Metadata[mocknoise.PIIMetadataKey] != piiStamp {
									t.Fatalf("keployPII metadata altered: got %q, want %q", m.Spec.Metadata[mocknoise.PIIMetadataKey], piiStamp)
								}
								if m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] != piiFields {
									t.Fatalf("keployPIIFields metadata altered: got %q, want %q", m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey], piiFields)
								}
								if v.withPIINoise && m.Spec.Metadata[mocknoise.PIINoiseMetadataKey] != "1" {
									t.Fatalf("keployPIINoise metadata altered: got %q, want %q", m.Spec.Metadata[mocknoise.PIINoiseMetadataKey], "1")
								}
								if !slices.Equal(m.Noise, wantNoise) {
									t.Fatalf("Mock.Noise altered: got %v, want %v", m.Noise, wantNoise)
								}

								// 3. When keployPIINoise covers the masked email, learning the volatile region
								//    must succeed and record ONLY the region path.
								if v.withPIINoise {
									if !ok || okRowsOf(resp) != 61 {
										t.Fatalf("masked email + volatile region (eu -> us) should serve and learn region only, got ok=%v rows=%d miss=%s", ok, okRowsOf(resp), miss)
									}
									if _, hasReg := learned[regionPath]; !hasReg || len(learned) != 1 {
										t.Fatalf("expected ONLY %q learned in ReqBodyNoise, got %v", regionPath, learned)
									}
								}
							})
						}
					})
				}
			},
		},
		{
			name: "f2_two_marked_recordings_two_customers",
			run: func(t *testing.T) {
				const prepSQL = "INSERT INTO nb_f2_orders (customer, region) VALUES (?, ?)"

				for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
					t.Run(mode, func(t *testing.T) {
						custPath := "body.parameters.0.value"
						regionPath := "body.parameters.1.value"
						if mode == "COM_QUERY" {
							custPath = "body.query.literals.0"
							regionPath = "body.query.literals.1"
						}

						mkRec := func(name, cust, region string, rows uint64, at time.Time, noise map[string][]string, stamp string) *models.Mock {
							var m *models.Mock
							if mode == "COM_STMT_EXECUTE" {
								m = mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{nbStrParam(cust), nbStrParam(region)}, rows, at, "shop", "root")
							} else {
								m = mkAutoLearnQueryMock(name, fmt.Sprintf("INSERT INTO nb_f2_orders (customer, region) VALUES ('%s', '%s')", cust, region), rows, at)
							}
							if len(noise) > 0 {
								m.Spec.ReqBodyNoise = noise
							}
							if stamp != "" {
								m.Spec.Metadata[models.AutoLearnedNoiseMetaKey] = stamp
							}
							return m
						}
						mkLive := func(cust, region string) (mysql.Request, *wire.DecodeContext) {
							if mode == "COM_STMT_EXECUTE" {
								return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{nbStrParam(cust), nbStrParam(region)}, "shop", "root")
							}
							return mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO nb_f2_orders (customer, region) VALUES ('%s', '%s')", cust, region))
						}

						// Setup helper: builds the manager under either Step 1 (inbound origin)
						// or Step 2 (earlier test + repeating customer cohort).
						for _, evidence := range []string{"step1_inbound", "step2_repeat_cohort"} {
							t.Run(evidence, func(t *testing.T) {
								setupF2 := func(t *testing.T, mA, mB *models.Mock) *proxy.MockManager {
									t.Helper()
									if evidence == "step1_inbound" {
										mm := makeFilledExactMySQLManager(t, "tc-f2-s1", []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, winStart, winEnd)
										ks := dynamicval.NewKnownSet()
										ks.AddInbound("cust-24567")
										ks.AddInbound("cust-99999")
										ks.AddInboundFieldValue("customer", "cust-24567")
										ks.AddInboundFieldValue("customer", "cust-99999")
										ks.Freeze()
										mm.SetInboundOrigin(ks, false)
										return mm
									}
									// Step 2: cust-24567 appeared in earlier test tc-1 and repeats in open test tc-2.
									mPrev := mkRec("m-f2-t1-a", "cust-24567", "eu", 100, t0.Add(-5*time.Minute), map[string][]string{custPath: {}}, "")
									mA2 := mkRec("m-f2-a2", "cust-24567", "eu", 103, t0.Add(5*time.Millisecond), map[string][]string{custPath: {}}, "")
									all := []*models.Mock{mPrev, mA, mA2, mB}
									own := []*models.Mock{mA, mA2, mB}
									mm := makeFilledExactMySQLManager(t, "tc-f2-s2", all, own, winStart, winEnd)
									mm.SeedRecordedWindows([]models.TestWindow{
										{TestCase: "tc-f2-t1", Start: t0.Add(-6 * time.Minute), End: t0.Add(-4 * time.Minute)},
										{TestCase: "tc-f2-s2", Start: winStart, End: winEnd},
									})
									nbSetCleanInbound(mm)
									return mm
								}

								// (i) Unrecorded stranger cust-66666 must be refused.
								t.Run("i_stranger_refused", func(t *testing.T) {
									mA := mkRec("m-f2-a", "cust-24567", "eu", 101, t0, map[string][]string{custPath: {}}, "")
									mB := mkRec("m-f2-b", "cust-99999", "eu", 202, t0.Add(10*time.Millisecond), map[string][]string{custPath: {}}, "")
									mm := setupF2(t, mA, mB)

									req, dctx := mkLive("cust-66666", "eu")
									resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
									if err != nil {
										t.Fatalf("unexpected err: %v", err)
									}
									if ok || resp != nil {
										t.Fatalf("stranger cust-66666 must be refused, got ok=%v rows=%d", ok, okRowsOf(resp))
									}
								})

								// (ii) Live cust-99999 must get mB (202) and NEVER mA (101).
								t.Run("ii_cust_99999_gets_mB_not_mA", func(t *testing.T) {
									mA := mkRec("m-f2-a", "cust-24567", "eu", 101, t0, map[string][]string{custPath: {}}, "")
									mB := mkRec("m-f2-b", "cust-99999", "eu", 202, t0.Add(10*time.Millisecond), map[string][]string{custPath: {}}, "")
									mm := setupF2(t, mA, mB)

									req, dctx := mkLive("cust-99999", "eu")
									resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
									if err != nil || !ok {
										t.Fatalf("live cust-99999 must match mB (202), got ok=%v err=%v miss=%s", ok, err, miss)
									}
									if got := okRowsOf(resp); got != 202 {
										t.Fatalf("live cust-99999 must get mB (202) and NEVER mA (101), got rows=%d", got)
									}
								})

								// (iii) Mock carrying ReqBodyNoise on both customer (legacy unstamped)
								// and region (stamped) must allow region drift for cust-24567 yet still
								// refuse stranger customer cust-66666.
								t.Run("iii_legacy_customer_and_stamped_region_refuses_stranger", func(t *testing.T) {
									bothNoise := map[string][]string{custPath: {}, regionPath: {}}
									mA := mkRec("m-f2-both-a", "cust-24567", "eu", 101, t0, bothNoise, regionPath)
									mB := mkRec("m-f2-both-b", "cust-99999", "eu", 202, t0.Add(10*time.Millisecond), map[string][]string{custPath: {}, regionPath: {}}, regionPath)
									mm := setupF2(t, mA, mB)

									// Stranger customer cust-66666 with drifted region="us" must STILL refuse.
									reqStranger, dctxStranger := mkLive("cust-66666", "us")
									respS, okS, _, errS := replayer.MatchForTest(ctx, zap.NewNop(), reqStranger, mm, dctxStranger)
									if errS != nil {
										t.Fatalf("unexpected err: %v", errS)
									}
									if okS || respS != nil {
										t.Fatalf("mock marked on legacy customer + stamped region must still refuse stranger cust-66666, got ok=%v rows=%d", okS, okRowsOf(respS))
									}

									// Same customer cust-24567 with drifted region="us" must serve mA (101).
									reqSame, dctxSame := mkLive("cust-24567", "us")
									respA, okA, missA, errA := replayer.MatchForTest(ctx, zap.NewNop(), reqSame, mm, dctxSame)
									if errA != nil || !okA || okRowsOf(respA) != 101 {
										t.Fatalf("cust-24567 with drifted stamped region must serve mA (101), got ok=%v rows=%d err=%v miss=%s", okA, okRowsOf(respA), errA, missA)
									}
								})
							})
						}
					})
				}
			},
		},
	}

	for _, row := range rows {
		t.Run(row.name, row.run)
	}
}
