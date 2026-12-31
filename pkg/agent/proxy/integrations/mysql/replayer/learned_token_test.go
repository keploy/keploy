package replayer_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_LearnWord_1423_GuardStampAndPause verifies:
//   - Open test: plain words recorded in other tests (eu/us/ap) are learned under
//     --mock-noise-detection, exempt UUID sibling is stripped (not stamped),
//     per-field keployAutoLearnedNoise stamp persists through YAML and replays
//     green with detection OFF (while Step 1 inbound origin still refuses).
//   - Present pause: unseen plain word learns; word recorded in another pause
//     with same rest (new ID aside) answers without learning; app start
//     (ScopeBeforeFirstTest) learns nothing.
//   - Hard guards: WHO/customer/tenant/partner columns, stranger ID (cust-66666),
//     symmetric Step 1 origin, concurrent sibling mock, and legacy unstamped
//     the released version marks stay refused.
func TestMySQL_LearnWord_1423_GuardStampAndPause(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	detectEng := replayer.NoiseEngineForTest(true, false)

	strParam := func(s string) mysql.Parameter {
		return mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: s}
	}

	t.Run("open_test_eu_us_ap_learns_stamps_and_replays_clean", func(t *testing.T) {
		for _, mode := range []string{"COM_STMT_EXECUTE", "COM_QUERY"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				isExec := mode == "COM_STMT_EXECUTE"
				const prepSQL = "INSERT INTO lw_shipments (req_id, region) VALUES (?, ?)"
				mkRow := func(name, reqID, region string, rows uint64, at time.Time) *models.Mock {
					if isExec {
						return mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{
							strParam(reqID), strParam(region),
						}, rows, at, "shop", "root")
					}
					q := "INSERT INTO lw_shipments (req_id, region) VALUES ('" + reqID + "', '" + region + "')"
					return mkAutoLearnQueryMock(name, q, rows, at)
				}
				mkLive := func(reqID, region string) (mysql.Request, *wire.DecodeContext) {
					if isExec {
						return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
							strParam(reqID), strParam(region),
						}, "shop", "root")
					}
					return mkAutoLearnQueryLive("INSERT INTO lw_shipments (req_id, region) VALUES ('" + reqID + "', '" + region + "')")
				}
				wantField := "body.query.literals.1"
				exemptField := "body.query.literals.0"
				if isExec {
					wantField = "body.parameters.1.value"
					exemptField = "body.parameters.0.value"
				}

				w1Start, w1End := t0, t0.Add(10*time.Second)
				w2Start, w2End := t0.Add(20*time.Second), t0.Add(30*time.Second)
				w3Start, w3End := t0.Add(40*time.Second), t0.Add(50*time.Second)
				wins := []models.TestWindow{
					{TestCase: "T1", Start: w1Start, End: w1End},
					{TestCase: "T2", Start: w2Start, End: w2End},
					{TestCase: "T3", Start: w3Start, End: w3End},
				}

				m1 := mkRow("lw-t1-1", "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c01", "eu", 11, w1Start.Add(1*time.Second))
				m2 := mkRow("lw-t1-2", "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d02", "eu", 12, w1Start.Add(2*time.Second))
				m3 := mkRow("lw-t2-1", "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e03", "us", 21, w2Start.Add(1*time.Second))
				m4 := mkRow("lw-t3-1", "d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f04", "ap", 31, w3Start.Add(1*time.Second))
				all := []*models.Mock{m1, m2, m3, m4}

				setupMM := func(t *testing.T, set []*models.Mock, own []*models.Mock, inboundVals []string) *proxy.MockManager {
					t.Helper()
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.ServeExactPool(models.PoolKeyNone, nil)
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, mk := range set {
							mc := mk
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
						for _, mk := range set {
							mc := mk
							if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
								return nil
							}
						}
						return nil
					})
					mm.SeedRecordedWindows(wins)
					mm.SetMocksWithWindow(set, nil, models.BaseTime, liveNow)
					mm.SetMocksWithWindow(own, nil, w1Start, w1End)
					mm.ServeExactTest("T1", own)
					ks := dynamicval.NewKnownSet()
					for _, v := range inboundVals {
						ks.AddInbound(v)
						ks.AddInboundFieldValue("region", v)
					}
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					return mm
				}

				// Replay 1 (detection ON): T1 receives new UUID + "us" and new UUID + "ap"
				// (both recorded in T2/T3). Must serve & stamp ONLY region (not exempt UUID).
				mm1 := setupMM(t, all, []*models.Mock{m1, m2}, nil)
				r1, d1 := mkLive("e5f6a7b8-c9d0-4e1f-a2b3-4c5d6e7f8a11", "us")
				resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), r1, mm1, d1, detectEng)
				if err1 != nil || !ok1 || okRowsOf(resp1) != 11 {
					t.Fatalf("%s Replay1 call1 (eu->us): want served 11, got ok=%v rows=%d err=%v miss=%s", mode, ok1, okRowsOf(resp1), err1, miss1)
				}
				r2, d2 := mkLive("f6a7b8c9-d0e1-4f2a-b3c4-5d6e7f8a9b12", "ap")
				resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), r2, mm1, d2, detectEng)
				if err2 != nil || !ok2 || okRowsOf(resp2) != 12 {
					t.Fatalf("%s Replay1 call2 (eu->ap): want served 12, got ok=%v rows=%d err=%v miss=%s", mode, ok2, okRowsOf(resp2), err2, miss2)
				}

				consumed := mm1.GetConsumedMocks()
				for _, name := range []string{"lw-t1-1", "lw-t1-2"} {
					gotNoise := consumedNoiseByName(consumed, name)
					if _, hasWant := gotNoise[wantField]; !hasWant {
						t.Fatalf("%s Replay1 %s: expected learned field %q, got %v", mode, name, wantField, gotNoise)
					}
					if _, hasExempt := gotNoise[exemptField]; hasExempt {
						t.Fatalf("%s Replay1 %s: exempt UUID field %q must NOT be stamped, got %v", mode, name, exemptField, gotNoise)
					}
					var gotStamp string
					for _, st := range consumed {
						if st.Name == name {
							gotStamp = st.AutoLearnedNoise
						}
					}
					if !strings.Contains(gotStamp, wantField) {
						t.Fatalf("%s Replay1 %s: expected AutoLearnedNoise stamp containing %q, got %q", mode, name, wantField, gotStamp)
					}
				}

				// Persist to YAML via mockdb and reload.
				reloaded := persistAndReloadMySQLMocks(t, all, consumed)
				if !mocknoise.HasStampedAutoLearnedNoise(reloaded[0], wantField) {
					t.Fatalf("%s reloaded mock %s lost per-field AutoLearnedNoise stamp: meta=%v reqNoise=%v", mode, reloaded[0].Name, reloaded[0].Spec.Metadata, reloaded[0].Spec.ReqBodyNoise)
				}

				// Replay 2 (detection OFF): stamped fields serve eu/us/ap cleanly.
				mm2 := setupMM(t, reloaded, []*models.Mock{reloaded[0], reloaded[1]}, nil)
				r3, d3 := mkLive("1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c21", "ap")
				if resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), r3, mm2, d3); err3 != nil || !ok3 || okRowsOf(resp3) != 11 {
					t.Fatalf("%s Replay2 call1 (stamped region->ap): want served 11, got ok=%v rows=%d err=%v miss=%s", mode, ok3, okRowsOf(resp3), err3, miss3)
				}
				r4, d4 := mkLive("2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d22", "us")
				if resp4, ok4, miss4, err4 := replayer.MatchForTest(ctx, zap.NewNop(), r4, mm2, d4); err4 != nil || !ok4 || okRowsOf(resp4) != 12 {
					t.Fatalf("%s Replay2 call2 (stamped region->us): want served 12, got ok=%v rows=%d err=%v miss=%s", mode, ok4, okRowsOf(resp4), err4, miss4)
				}

				// Step 1 origin STILL refuses on stamped mark when live value came from inbound request.
				mmInb := setupMM(t, reloaded, []*models.Mock{reloaded[0], reloaded[1]}, []string{"ap"})
				rInb, dInb := mkLive("3c4d5e6f-7a8b-4c9d-8e0f-2a3b4c5d6e23", "ap")
				if respInb, okInb, _, errInb := replayer.MatchForTest(ctx, zap.NewNop(), rInb, mmInb, dInb); errInb != nil || okInb || respInb != nil {
					t.Fatalf("%s Replay2 inbound origin 'ap' MUST stay refused even on stamped field, got ok=%v err=%v", mode, okInb, errInb)
				}
			})
		}
	})

	t.Run("present_pause_unseen_learns_shifted_pause_answers_without_learning_and_app_start_refuses", func(t *testing.T) {
		const prepSQL = "INSERT INTO lw_pause_jobs (job_id, region) VALUES (?, ?)"
		wins := []models.TestWindow{
			{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
		}
		p0At := t0.Add(2 * time.Second)
		p1At := t0.Add(25 * time.Second)
		p2At := t0.Add(55 * time.Second)

		mkP := func(name, jobID, region string, rows uint64, at time.Time, sortOrd int64) *models.Mock {
			m := mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{
				strParam(jobID), strParam(region),
			}, rows, at, "shop", "root")
			m.TestModeInfo.SortOrder = sortOrd
			m.TestModeInfo.IsFiltered = false
			return m
		}

		setupPauseMM := func(t *testing.T, mocks []*models.Mock, inPause1 bool) *proxy.MockManager {
			t.Helper()
			names := make([]string, len(mocks))
			for i, m := range mocks {
				names[i] = m.Name
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(wins)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range mocks {
					mc := mk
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
				for _, mk := range mocks {
					mc := mk
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, liveNow)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			if inPause1 {
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", wins[0].End)
				mm.ServeExactPool("gap1", names)
			} else {
				mm.ServeExactPool(models.PoolKeyNone, names)
			}
			return mm
		}

		// Subcase A: unseen plain word in present pause 1 -> learns & stamps region.
		t.Run("present_pause_unseen_word_learns", func(t *testing.T) {
			mp1 := mkP("p1-eu", "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c51", "eu", 41, p1At, 1)
			mp2 := mkP("p2-us", "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d52", "us", 42, p2At, 2)
			mm := setupPauseMM(t, []*models.Mock{mp1, mp2}, true)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
				strParam("c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e61"), strParam("latam"),
			}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
			if err != nil || !ok || okRowsOf(resp) != 41 {
				t.Fatalf("present pause unseen word 'latam': want served p1 (41), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
			}
			gotNoise := consumedNoiseByName(mm.GetConsumedMocks(), "p1-eu")
			if _, hasRegion := gotNoise["body.parameters.1.value"]; !hasRegion {
				t.Fatalf("present pause unseen word must mark body.parameters.1.value, got %v", gotNoise)
			}
			if _, hasUUID := gotNoise["body.parameters.0.value"]; hasUUID {
				t.Fatalf("present pause unseen word must NOT mark exempt UUID param 0, got %v", gotNoise)
			}
		})

		// Subcase B: word recorded in pause 2 ("us") arrives in pause 1 ->
		// answered without learning.
		// pause 1 with new ID -> answered from pause 2 WITHOUT learning (0 marks).
		t.Run("shifted_pause_word_answered_without_learning", func(t *testing.T) {
			mp1 := mkP("p1-eu", "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c51", "eu", 41, p1At, 1)
			mp2 := mkP("p2-us", "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d52", "us", 42, p2At, 2)
			mm := setupPauseMM(t, []*models.Mock{mp1, mp2}, true)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
				strParam("d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f62"), strParam("us"),
			}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng)
			if err != nil || !ok || okRowsOf(resp) != 42 {
				t.Fatalf("shifted pause word 'us': want answered by p2 (42) without learning, got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
			}
			for _, st := range mm.GetConsumedMocks() {
				if len(st.ReqBodyNoise) > 0 || st.AutoLearnedNoise != "" {
					t.Fatalf("shifted pause answer must write 0 marks, got mock=%s noise=%v stamp=%q", st.Name, st.ReqBodyNoise, st.AutoLearnedNoise)
				}
			}
		})

		// Subcase C: app start (ScopeBeforeFirstTest) learns NOTHING.
		t.Run("before_first_test_learns_nothing", func(t *testing.T) {
			mp0 := mkP("p0-eu", "55555555-5555-4555-8555-555555555500", "eu", 40, p0At, 1)
			mm := setupPauseMM(t, []*models.Mock{mp0}, false)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
				strParam("66666666-6666-4666-8666-666666666603"), strParam("latam"),
			}, "shop", "root")
			if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok || resp != nil {
				t.Fatalf("before_first_test must refuse & learn nothing, got ok=%v err=%v", ok, err)
			}
		})
	})

	t.Run("guards_who_stranger_id_symmetric_step1_and_legacy_unstamped", func(t *testing.T) {
		w1Start, w1End := t0, t0.Add(10*time.Second)
		w2Start, w2End := t0.Add(20*time.Second), t0.Add(30*time.Second)
		wins := []models.TestWindow{
			{TestCase: "T1", Start: w1Start, End: w1End},
			{TestCase: "T2", Start: w2Start, End: w2End},
		}
		mkGuardMM := func(t *testing.T, set, own []*models.Mock, inboundVals []string) *proxy.MockManager {
			t.Helper()
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range set {
					mc := mk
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
				for _, mk := range set {
					mc := mk
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SeedRecordedWindows(wins)
			mm.SetMocksWithWindow(set, nil, models.BaseTime, liveNow)
			mm.SetMocksWithWindow(own, nil, w2Start, w2End)
			mm.ServeExactTest("T2", own)
			ks := dynamicval.NewKnownSet()
			for _, v := range inboundVals {
				ks.AddInbound(v)
			}
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			return mm
		}

		// 1. Forbidden WHO/entity column (customer/partner/brand) -> refused.
		for _, col := range []string{"customer", "partner", "brand"} {
			t.Run("forbidden_col_"+col, func(t *testing.T) {
				sqlText := "INSERT INTO lw_who_" + col + " (note, " + col + ") VALUES (?, ?)"
				m := mkAutoLearnExecMockWithAuth("m-who-"+col, sqlText, []mysql.Parameter{
					strParam("ok"), strParam("acme"),
				}, 1, w2Start.Add(time.Second), "shop", "root")
				mm := mkGuardMM(t, []*models.Mock{m}, []*models.Mock{m}, nil)
				req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
					strParam("ok"), strParam("globex"),
				}, "shop", "root")
				if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok || resp != nil {
					t.Fatalf("forbidden column %q (acme->globex) MUST refuse, got ok=%v err=%v", col, ok, err)
				}
			})
		}

		// 2. Stranger ID (cust-24567, cust-24567, cust-99999 in T1 and T2 -> live cust-66666 in T2) -> refused.
		t.Run("stranger_id_refused_by_step2", func(t *testing.T) {
			const sqlText = "INSERT INTO lw_tags (note, tag) VALUES (?, ?)"
			t1a := mkAutoLearnExecMockWithAuth("m-id-t1-1", sqlText, []mysql.Parameter{strParam("a"), strParam("cust-24567")}, 1, w1Start.Add(time.Second), "shop", "root")
			t1b := mkAutoLearnExecMockWithAuth("m-id-t1-2", sqlText, []mysql.Parameter{strParam("b"), strParam("cust-24567")}, 2, w1Start.Add(2*time.Second), "shop", "root")
			t1c := mkAutoLearnExecMockWithAuth("m-id-t1-3", sqlText, []mysql.Parameter{strParam("c"), strParam("cust-99999")}, 3, w1Start.Add(3*time.Second), "shop", "root")
			m1 := mkAutoLearnExecMockWithAuth("m-id-t2-1", sqlText, []mysql.Parameter{strParam("a"), strParam("cust-24567")}, 11, w2Start.Add(time.Second), "shop", "root")
			m2 := mkAutoLearnExecMockWithAuth("m-id-t2-2", sqlText, []mysql.Parameter{strParam("b"), strParam("cust-24567")}, 12, w2Start.Add(2*time.Second), "shop", "root")
			m3 := mkAutoLearnExecMockWithAuth("m-id-t2-3", sqlText, []mysql.Parameter{strParam("c"), strParam("cust-99999")}, 13, w2Start.Add(3*time.Second), "shop", "root")
			mm := mkGuardMM(t, []*models.Mock{t1a, t1b, t1c, m1, m2, m3}, []*models.Mock{m1, m2, m3}, nil)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{strParam("a"), strParam("cust-66666")}, "shop", "root")
			if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok || resp != nil {
				t.Fatalf("stranger ID cust-24567->cust-66666 MUST refuse under Step 2 ID guard, got ok=%v err=%v", ok, err)
			}
		})

		// 3. Symmetric Step 1 origin: recorded value came from inbound -> refused.
		t.Run("symmetric_step1_recorded_val_in_inbound_refused", func(t *testing.T) {
			const sqlText = "INSERT INTO lw_sym (note, region) VALUES (?, ?)"
			m := mkAutoLearnExecMockWithAuth("m-sym-1", sqlText, []mysql.Parameter{strParam("a"), strParam("eu")}, 1, w2Start.Add(time.Second), "shop", "root")
			mm := mkGuardMM(t, []*models.Mock{m}, []*models.Mock{m}, []string{"eu"})
			req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{strParam("a"), strParam("latam")}, "shop", "root")
			if resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok || resp != nil {
				t.Fatalf("recorded value 'eu' in inbound MUST refuse symmetric Step 1, got ok=%v err=%v", ok, err)
			}
		})

		// 4. Legacy unstamped the released version mark (ReqBodyNoise without keployAutoLearnedNoise)
		//    still runs Step 2 and refuses new plain word when eu repeats in T1 & T2.
		t.Run("legacy_unstamped_mark_keeps_step2_refusal", func(t *testing.T) {
			const sqlText = "INSERT INTO lw_legacy (note, region) VALUES (?, ?)"
			t1a := mkAutoLearnExecMockWithAuth("m-leg-t1-1", sqlText, []mysql.Parameter{strParam("a"), strParam("eu")}, 1, w1Start.Add(time.Second), "shop", "root")
			t1b := mkAutoLearnExecMockWithAuth("m-leg-t1-2", sqlText, []mysql.Parameter{strParam("b"), strParam("eu")}, 2, w1Start.Add(2*time.Second), "shop", "root")
			t1c := mkAutoLearnExecMockWithAuth("m-leg-t1-3", sqlText, []mysql.Parameter{strParam("c"), strParam("us")}, 3, w1Start.Add(3*time.Second), "shop", "root")
			m1 := mkAutoLearnExecMockWithAuth("m-leg-t2-1", sqlText, []mysql.Parameter{strParam("a"), strParam("eu")}, 11, w2Start.Add(time.Second), "shop", "root")
			m2 := mkAutoLearnExecMockWithAuth("m-leg-t2-2", sqlText, []mysql.Parameter{strParam("b"), strParam("eu")}, 12, w2Start.Add(2*time.Second), "shop", "root")
			m3 := mkAutoLearnExecMockWithAuth("m-leg-t2-3", sqlText, []mysql.Parameter{strParam("c"), strParam("us")}, 13, w2Start.Add(3*time.Second), "shop", "root")
			m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
			// Deliberately NO keployAutoLearnedNoise metadata.
			mm := mkGuardMM(t, []*models.Mock{t1a, t1b, t1c, m1, m2, m3}, []*models.Mock{m1, m2, m3}, nil)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{strParam("a"), strParam("ap")}, "shop", "root")
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err != nil || ok || resp != nil {
				t.Fatalf("legacy unstamped the released version mark on repeating eu,eu,us MUST still refuse 'ap', got ok=%v err=%v", ok, err)
			}
		})

		// 5. Refused mark == refused answer during the learning pass:
		//    - Read filter on sole unused own recording with inbound-origin
		//      status ('paid' vs 'shipped') refuses and names the changed field
		//      and values, with zero marks.
		//    - WHO column carrying a VerdictUnclear value ('code-12345' vs
		//      'code-67890') refuses with zero marks instead of being served
		//      unmarked.
		//    - When an equal recording exists alongside another status, the
		//      equal recording answers first with zero marks.
		t.Run("refused_mark_is_refused_answer", func(t *testing.T) {
			const readSQL = "SELECT id FROM lw_orders WHERE status = ?"
			mShip := mkAutoLearnExecMockWithAuth("m-ref-ship", readSQL, []mysql.Parameter{strParam("shipped")}, 21, w2Start.Add(time.Second), "shop", "root")
			mmRead := mkGuardMM(t, []*models.Mock{mShip}, []*models.Mock{mShip}, []string{"paid"})
			reqPaid, dctxPaid := mkAutoLearnExecLiveWithAuth(1, readSQL, []mysql.Parameter{strParam("paid")}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqPaid, mmRead, dctxPaid, detectEng)
			if err != nil || ok || resp != nil {
				t.Fatalf("refused read filter mark (shipped->paid) MUST refuse answer too, got ok=%v err=%v", ok, err)
			}
			if !strings.Contains(miss, "body.parameters.0.value") || !strings.Contains(miss, "shipped") || !strings.Contains(miss, "paid") {
				t.Fatalf("refused read filter miss must name field and both values, got miss=%s", miss)
			}
			if got := consumedNoiseByName(mmRead.GetConsumedMocks(), mShip.Name); len(got) > 0 {
				t.Fatalf("refused read filter must write zero marks, got %v", got)
			}

			// WHO column with VerdictUnclear value must also refuse in learning pass.
			const whoSQL = "INSERT INTO lw_who_unclear (partner, region) VALUES (?, ?)"
			mWho := mkAutoLearnExecMockWithAuth("m-ref-who", whoSQL, []mysql.Parameter{strParam("code-12345"), strParam("eu")}, 31, w2Start.Add(time.Second), "shop", "root")
			mmWho := mkGuardMM(t, []*models.Mock{mWho}, []*models.Mock{mWho}, nil)
			reqWho, dctxWho := mkAutoLearnExecLiveWithAuth(1, whoSQL, []mysql.Parameter{strParam("code-67890"), strParam("eu")}, "shop", "root")
			if respW, okW, _, errW := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqWho, mmWho, dctxWho, detectEng); errW != nil || okW || respW != nil {
				t.Fatalf("WHO column VerdictUnclear value (code-12345->code-67890) MUST refuse answer too, got ok=%v err=%v", okW, errW)
			}
			if got := consumedNoiseByName(mmWho.GetConsumedMocks(), mWho.Name); len(got) > 0 {
				t.Fatalf("WHO column refusal must write zero marks, got %v", got)
			}

			// Equal recording always answers first with zero marks.
			mPaid := mkAutoLearnExecMockWithAuth("m-ref-paid", readSQL, []mysql.Parameter{strParam("paid")}, 22, w2Start.Add(2*time.Second), "shop", "root")
			mmEq := mkGuardMM(t, []*models.Mock{mShip, mPaid}, []*models.Mock{mShip, mPaid}, nil)
			reqEq, dctxEq := mkAutoLearnExecLiveWithAuth(1, readSQL, []mysql.Parameter{strParam("paid")}, "shop", "root")
			respEq, okEq, missEq, errEq := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), reqEq, mmEq, dctxEq, detectEng)
			if errEq != nil || !okEq || okRowsOf(respEq) != 22 {
				t.Fatalf("equal recording must answer first (22), got ok=%v rows=%d err=%v miss=%s", okEq, okRowsOf(respEq), errEq, missEq)
			}
			if got := consumedNoiseByName(mmEq.GetConsumedMocks(), mPaid.Name); len(got) > 0 {
				t.Fatalf("equal recording serve must write zero marks, got %v", got)
			}
		})
	})
}

var _ = integrations.MayServe
