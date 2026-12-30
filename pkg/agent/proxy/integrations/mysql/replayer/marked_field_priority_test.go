package replayer_test

import (
	"context"
	"fmt"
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
)

// TestMySQL_OwnMarkedFieldPriorityOverOtherExact verifies that an explicit
// noise.req mark on the open test's own recording lets that recording answer
// even when the live value equals another test's recording of the same
// statement, for both reads and writes and both COM_QUERY and COM_STMT_EXECUTE.
func TestMySQL_OwnMarkedFieldPriorityOverOtherExact(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

	// stageMode controls how m2 (Test 2's recording) is exposed alongside Test 1's m1:
	//   - "exact_recorded_only": ServeExactTest with m1; m2 is in RecordedAll only.
	//   - "windowed_pool": SetExactMatching(true) with Test 1's window [0s,5s] and m2 (at 10s)
	//     in the session pool so m2 enters the scan as an unowned exact match (queryExactMock /
	//     defExecMockTest) without being labeled a background worker.
	//   - "exact_worker": ServeExactTest with m1 plus ServeExactWorker with m2 (for read tests
	//     hitting exactServing && !testsOwn(m2)).
	stagePair := func(t *testing.T, m1, m2 *models.Mock, stageMode string) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(5 * time.Second)},
			{Start: recBase.Add(8 * time.Second), End: recBase.Add(15 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{m1, m2} {
				visit(m.Name, func() (*models.Mock, error) { return m, nil })
			}
			return nil
		})
		switch stageMode {
		case "exact_recorded_only":
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetMocksWithWindow([]*models.Mock{m1}, nil, recBase, recBase.Add(5*time.Second))
			mm.ServeExactTest("T-slot-1", []*models.Mock{m1})
		case "exact_worker":
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.SetMocksWithWindow([]*models.Mock{m1}, []*models.Mock{m2}, recBase, recBase.Add(5*time.Second))
			mm.ServeExactWorker([]string{m2.Name})
			mm.ServeExactTest("T-slot-1", []*models.Mock{m1})
		case "windowed_pool":
			mm.SetMocksWithWindow([]*models.Mock{m1}, []*models.Mock{m2}, recBase, recBase.Add(5*time.Second))
		default:
			t.Fatalf("unknown stageMode %q", stageMode)
		}
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("read_own_marked_beats_other_exact", func(t *testing.T) {
		prepSQL := "SELECT val FROM slotmark_read_1 WHERE team = ? AND slot = ?"
		for _, mode := range []string{"text", "prepared"} {
			for _, stageMode := range []string{"exact_recorded_only", "windowed_pool", "exact_worker"} {
				name := fmt.Sprintf("%s/%s", mode, stageMode)
				t.Run(name, func(t *testing.T) {
					mkReq := func(team, slot string) mysql.Request {
						if mode == "text" {
							return nbQueryReq(fmt.Sprintf("SELECT val FROM slotmark_read_1 WHERE team = '%s' AND slot = '%s'", team, slot))
						}
						return nbExecReq(prepSQL, team, slot)
					}
					noiseMap := map[string][]string{"body.parameters.1.value": {}}
					if mode == "text" {
						noiseMap = map[string][]string{"body.query.literals.1": {}}
					}
					m1 := nbMock("slot-r-1", 1, models.LifetimePerTest,
						map[string]string{"connID": "c1", "database": "shop"},
						recBase.Add(1*time.Second), mkReq("core", "m-alice/db"), nbRowResp("t1-read-ans", "from-t1"))
					m1.Spec.ReqBodyNoise = noiseMap
					m2 := nbMock("slot-r-2", 2, models.LifetimePerTest,
						map[string]string{"connID": "c1", "database": "shop"},
						recBase.Add(10*time.Second), mkReq("core", "m-alice/cache"), nbRowResp("t2-read-ans", "from-t2"))
					m2.Spec.ReqBodyNoise = noiseMap

					mm := stagePair(t, m1, m2, stageMode)
					dc := &wire.DecodeContext{Database: "shop"}
					if mode == "prepared" {
						dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
					}

					// 1. Explicit user noise (keploy.yml / console) is never
					//    restricted by learned-mark Rule 2: own m1 beats m2.
					resp, ok, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), mkReq("core", "m-alice/cache"), mm, dc, nil, noiseMap)
					if err != nil || !ok || resp == nil {
						t.Fatalf("own user-marked recording must answer live call: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
					}
					if resp.Payload != "t1-read-ans" {
						t.Fatalf("want test 1 own answer t1-read-ans with user noise, got %q", resp.Payload)
					}

					// 2. Learned mark alone (no user noise): Rule 2 makes
					//    mark-only m1 step aside when equal m2 exists in the set.
					mmLearned := stagePair(t, m1, m2, stageMode)
					lResp, lOK, _, lErr := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("core", "m-alice/cache"), mmLearned, dc)
					if lErr != nil {
						t.Fatalf("learned-mark Rule 2 read error: %v", lErr)
					}
					if stageMode == "exact_recorded_only" {
						if lOK && lResp != nil && lResp.Payload == "t1-read-ans" {
							t.Fatalf("learned-marked m1 must step aside when equal m2 exists in set, got t1-read-ans")
						}
					} else {
						if !lOK || lResp == nil || lResp.Payload != "t2-read-ans" {
							t.Fatalf("learned-marked m1 must step aside for equal read m2 (t2-read-ans), got ok=%v resp=%v", lOK, lResp)
						}
					}
				})
			}
		}
	})

	t.Run("write_own_marked_beats_other_exact", func(t *testing.T) {
		prepSQL := "INSERT INTO slotmark_write_1 (team, slot) VALUES (?, ?)"
		for _, mode := range []string{"text", "prepared"} {
			for _, stageMode := range []string{"exact_recorded_only", "windowed_pool"} {
				name := fmt.Sprintf("%s/%s", mode, stageMode)
				t.Run(name, func(t *testing.T) {
					mkReq := func(team, slot string) mysql.Request {
						if mode == "text" {
							return nbQueryReq(fmt.Sprintf("INSERT INTO slotmark_write_1 (team, slot) VALUES ('%s', '%s')", team, slot))
						}
						return nbExecReq(prepSQL, team, slot)
					}
					noiseMap := map[string][]string{"body.parameters.1.value": {}}
					if mode == "text" {
						noiseMap = map[string][]string{"body.query.literals.1": {}}
					}
					m1 := nbMock("slot-w-1", 1, models.LifetimePerTest,
						map[string]string{"connID": "c1", "database": "shop"},
						recBase.Add(1*time.Second), mkReq("core", "m-alice/db"), nbOKResp("t1-write-ans", 11))
					m1.Spec.ReqBodyNoise = noiseMap
					m2 := nbMock("slot-w-2", 2, models.LifetimePerTest,
						map[string]string{"connID": "c1", "database": "shop"},
						recBase.Add(10*time.Second), mkReq("core", "m-alice/cache"), nbOKResp("t2-write-ans", 22))
					m2.Spec.ReqBodyNoise = noiseMap

					mm := stagePair(t, m1, m2, stageMode)
					dc := &wire.DecodeContext{Database: "shop"}
					if mode == "prepared" {
						dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
					}

					// 1. Explicit user noise (keploy.yml / console) is never
					//    restricted by learned-mark Rule 2: own m1 beats m2.
					resp, ok, miss, err := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), mkReq("core", "m-alice/cache"), mm, dc, nil, noiseMap)
					if err != nil || !ok || resp == nil {
						t.Fatalf("own user-marked write recording must answer live call: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
					}
					if resp.Payload != "t1-write-ans" {
						t.Fatalf("want test 1 own answer t1-write-ans with user noise, got %q", resp.Payload)
					}

					// 2. Learned mark alone (no user noise): Rule 2 makes
					//    mark-only m1 step aside when equal data write m2 exists
					//    in the set (exact_recorded_only refuses because m2 belongs
					//    to another test; windowed_pool serves unowned pool m2,
					//    never stealing t1-write-ans).
					mmLearned := stagePair(t, m1, m2, stageMode)
					lResp, lOK, _, lErr := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("core", "m-alice/cache"), mmLearned, dc)
					if lErr != nil {
						t.Fatalf("learned-mark Rule 2 write error: %v", lErr)
					}
					if stageMode == "exact_recorded_only" {
						if lOK || lResp != nil {
							t.Fatalf("learned-marked m1 must step aside and refuse equal data write m2 in other test, got ok=%v resp=%v", lOK, lResp)
						}
					} else {
						if !lOK || lResp == nil || lResp.Payload != "t2-write-ans" {
							t.Fatalf("learned-marked m1 must step aside for equal session-pool write m2 (t2-write-ans), got ok=%v resp=%v", lOK, lResp)
						}
					}
				})
			}
		}
	})

	t.Run("same_test_fewest_diffs_prefers_own_exact_first", func(t *testing.T) {
		prepSQL := "SELECT val FROM slotmark_same_1 WHERE team = ? AND slot = ?"
		for _, mode := range []string{"text", "prepared"} {
			t.Run(mode, func(t *testing.T) {
				mkReq := func(team, slot string) mysql.Request {
					if mode == "text" {
						return nbQueryReq(fmt.Sprintf("SELECT val FROM slotmark_same_1 WHERE team = '%s' AND slot = '%s'", team, slot))
					}
					return nbExecReq(prepSQL, team, slot)
				}
				noiseMap := map[string][]string{"body.parameters.1.value": {}}
				if mode == "text" {
					noiseMap = map[string][]string{"body.query.literals.1": {}}
				}
				m1a := nbMock("own-1a", 1, models.LifetimePerTest,
					map[string]string{"connID": "c1", "database": "shop"},
					recBase.Add(1*time.Second), mkReq("core", "m-alice/db"), nbRowResp("ans-db", "db"))
				m1a.Spec.ReqBodyNoise = noiseMap
				m1b := nbMock("own-1b", 2, models.LifetimePerTest,
					map[string]string{"connID": "c1", "database": "shop"},
					recBase.Add(2*time.Second), mkReq("core", "m-alice/cache"), nbRowResp("ans-cache", "cache"))
				m1b.Spec.ReqBodyNoise = noiseMap

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{Start: recBase, End: recBase.Add(5 * time.Second)},
				})
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{m1a, m1b} {
						visit(m.Name, func() (*models.Mock, error) { return m, nil })
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{m1a, m1b}, nil, recBase, recBase.Add(5*time.Second))
				mm.ServeExactTest("T-same-1", []*models.Mock{m1a, m1b})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				dc := &wire.DecodeContext{Database: "shop"}
				if mode == "prepared" {
					dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
				}

				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("core", "m-alice/cache"), mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("own exact marked recording must answer: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
				}
				if resp.Payload != "ans-cache" {
					t.Fatalf("want 0-diff own exact ans-cache, got %q", resp.Payload)
				}
			})
		}

		for _, mode := range []string{"text", "prepared"} {
			t.Run("one_diff_beats_two_diffs/"+mode, func(t *testing.T) {
				mkReq := func(team, slot string) mysql.Request {
					if mode == "text" {
						return nbQueryReq(fmt.Sprintf("SELECT val FROM slotmark_same_1 WHERE team = '%s' AND slot = '%s'", team, slot))
					}
					return nbExecReq(prepSQL, team, slot)
				}
				noiseMap := map[string][]string{
					"body.parameters.0.value": {},
					"body.parameters.1.value": {},
				}
				if mode == "text" {
					noiseMap = map[string][]string{
						"body.query.literals.0": {},
						"body.query.literals.1": {},
					}
				}
				// m1a differs on both team and slot (2 diffs); m1b differs only on slot (1 diff).
				m1a := nbMock("own-2diff", 1, models.LifetimePerTest,
					map[string]string{"connID": "c1", "database": "shop"},
					recBase.Add(1*time.Second), mkReq("other", "m-alice/db"), nbRowResp("ans-2diff", "2d"))
				m1a.Spec.ReqBodyNoise = noiseMap
				m1b := nbMock("own-1diff", 2, models.LifetimePerTest,
					map[string]string{"connID": "c1", "database": "shop"},
					recBase.Add(2*time.Second), mkReq("core", "m-alice/db"), nbRowResp("ans-1diff", "1d"))
				m1b.Spec.ReqBodyNoise = noiseMap

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{Start: recBase, End: recBase.Add(5 * time.Second)},
				})
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{m1a, m1b} {
						visit(m.Name, func() (*models.Mock, error) { return m, nil })
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{m1a, m1b}, nil, recBase, recBase.Add(5*time.Second))
				mm.ServeExactTest("T-same-diffs", []*models.Mock{m1a, m1b})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				dc := &wire.DecodeContext{Database: "shop"}
				if mode == "prepared" {
					dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
				}

				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("core", "m-alice/cache"), mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("own marked recording must answer: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
				}
				if resp.Payload != "ans-1diff" {
					t.Fatalf("want fewest-diffs own marked ans-1diff, got %q", resp.Payload)
				}
			})
		}
	})

	t.Run("unmarked_coldcache_control_returns_other_test_exact", func(t *testing.T) {
		prepSQL := "SELECT val FROM coldcache_ctrl_1 WHERE team = ? AND id = ?"
		for _, mode := range []string{"text", "prepared"} {
			for _, stageMode := range []string{"windowed_pool", "exact_worker"} {
				t.Run(mode+"/"+stageMode, func(t *testing.T) {
					mkReq := func(team, id string) mysql.Request {
						if mode == "text" {
							return nbQueryReq(fmt.Sprintf("SELECT val FROM coldcache_ctrl_1 WHERE team = '%s' AND id = '%s'", team, id))
						}
						return nbExecReq(prepSQL, team, id)
					}
					m1 := nbMock("cold-1", 1, models.LifetimePerTest,
						map[string]string{"connID": "c1", "database": "shop"},
						recBase.Add(1*time.Second), mkReq("core", "5"), nbRowResp("ans-5", "five"))
					m2 := nbMock("cold-2", 2, models.LifetimePerTest,
						map[string]string{"connID": "c1", "database": "shop"},
						recBase.Add(10*time.Second), mkReq("core", "7"), nbRowResp("ans-7", "seven"))

					mm := stagePair(t, m1, m2, stageMode)
					dc := &wire.DecodeContext{Database: "shop"}
					if mode == "prepared" {
						dc.StmtIDToQuery = map[uint32]string{1: prepSQL}
					}

					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq("core", "7"), mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("unmarked coldcache control must return other test exact: got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
					}
					if resp.Payload != "ans-7" {
						t.Fatalf("want other test exact ans-7, got %q", resp.Payload)
					}
				})
			}
		}
	})

	t.Run("refusal_report_names_differing_field_not_equal_field_zero", func(t *testing.T) {
		prepSQL := "SELECT val FROM drift_hint_1 WHERE team = ? AND slot = ?"
		m1 := nbMock("hint-1", 1, models.LifetimePerTest,
			map[string]string{"connID": "c1", "database": "shop"},
			recBase.Add(1*time.Second), nbExecReq(prepSQL, "core", "slot-a"), nbRowResp("ans-a", "a"))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: recBase, End: recBase.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(m1.Name, func() (*models.Mock, error) { return m1, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, recBase, recBase.Add(5*time.Second))
		mm.ServeExactTest("T-hint-1", []*models.Mock{m1})
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: prepSQL}}
		// Param 0 is equal ("core"), param 1 differs ("slot-b" vs "slot-a").
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "core", "slot-b"), mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("expected refusal when unmarked slot differs, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		if !strings.Contains(miss, "body.parameters.1.value") {
			t.Fatalf("expected refusal miss to name differing field body.parameters.1.value, got: %s", miss)
		}
		if strings.Contains(miss, "body.parameters.0.value") {
			t.Fatalf("refusal miss must NOT name equal field body.parameters.0.value, got: %s", miss)
		}

		// Type/NULL mismatch on param 1 while param 0 is equal: no unmarked
		// value-changed path, so refusal must NOT recommend field 0 or noise.req.
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(prepSQL, "core", nil), mm, dc)
		if err != nil || ok || resp != nil {
			t.Fatalf("expected refusal on NULL type mismatch, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		if strings.Contains(miss, "body.parameters.0.value") {
			t.Fatalf("type/NULL refusal miss must NOT recommend body.parameters.0.value, got: %s", miss)
		}
		if strings.Contains(miss, "noise.req") {
			t.Fatalf("type/NULL refusal miss must NOT ask to add a noise.req mark, got: %s", miss)
		}
	})
}
