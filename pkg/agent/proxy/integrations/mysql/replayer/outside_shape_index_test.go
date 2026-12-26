package replayer_test

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkShapeWriteOKTextMock(name, query, db, user string, lastInsertID uint64, ts time.Time, lifetime models.Lifetime) *models.Mock {
	meta := map[string]string{
		"type":     "mocks",
		"database": db,
	}
	if user != "" {
		meta["user"] = user
	}
	return &models.Mock{
		Name: name,
		Kind: models.MySQL,
		TestModeInfo: models.TestModeInfo{
			Lifetime: lifetime,
		},
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: query},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
					Message: &mysql.OKPacket{
						Header:       0x00,
						AffectedRows: 1,
						LastInsertID: lastInsertID,
						StatusFlags:  2,
					},
				},
			}},
		},
	}
}

func mkShapeSelectTextMock(name, query, rowVal, db, user string, ts time.Time, lifetime models.Lifetime) *models.Mock {
	m := mkRowSelectTextMock(name, query, rowVal, ts, lifetime)
	if m.Spec.Metadata == nil {
		m.Spec.Metadata = map[string]string{"type": "mocks"}
	}
	if db != "" {
		m.Spec.Metadata["database"] = db
	}
	if user != "" {
		m.Spec.Metadata["user"] = user
	}
	return m
}

// TestMySQL_Outside10kTwentyNeverRecordedStartQueriesSpeed proves that 20
// different never-recorded COM_QUERY start-up calls (10 with unknown IDs on
// the recorded table + 10 on other tables) against 10,000 between-tests
// recordings are all refused and complete well within the 100 ms total bar.
func TestMySQL_Outside10kTwentyNeverRecordedStartQueriesSpeed(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const total = 10000
	mocks := make([]*models.Mock, 0, total+1)
	poolNames := make([]string, 0, total+1)

	boot := mkShapeSelectTextMock(
		"boot-0",
		"SELECT val FROM items WHERE id = 1900001",
		"own-1900001",
		"shop", "app",
		base.Add(500*time.Millisecond),
		models.LifetimeSession,
	)
	mocks = append(mocks, boot)
	poolNames = append(poolNames, boot.Name)

	for i := 0; i < total; i++ {
		id := 1500000 + i
		name := fmt.Sprintf("gap-%05d", i)
		sql := fmt.Sprintf("SELECT val FROM items WHERE id = %d", id)
		m := mkShapeSelectTextMock(name, sql, fmt.Sprintf("val-%d", id), "shop", "app", base.Add(15*time.Second+time.Duration(i)*time.Microsecond), models.LifetimeSession)
		mocks = append(mocks, m)
		poolNames = append(poolNames, name)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range mocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: base.Add(1 * time.Second), End: base.Add(10 * time.Second)},
		{TestCase: "T2", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
	})
	mm.SeedStartupCutoff(base.Add(1 * time.Second))
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(time.Minute))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	bootReq, bootDC := mkAutoLearnQueryLive("SELECT val FROM items WHERE id = 1900001")
	bootDC.Database = "shop"
	bootDC.Username = "app"
	resp0, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), bootReq, mm, bootDC)
	if err0 != nil || !ok0 || extractMySQLOwnerRow(resp0) != "own-1900001" {
		t.Fatalf("recorded startup call: want own-1900001, got ok=%v row=%q miss=%s err=%v", ok0, extractMySQLOwnerRow(resp0), miss0, err0)
	}

	queries := make([]string, 0, 20)
	for i := 0; i < 10; i++ {
		queries = append(queries, fmt.Sprintf("SELECT val FROM items WHERE id = %d", 8900001+i))
	}
	for i := 0; i < 10; i++ {
		queries = append(queries, fmt.Sprintf("SELECT val FROM other_tbl_%d WHERE id = %d", i, 100+i))
	}

	// Prime once (mirrors the first never-recorded call that builds lazy
	// snapshot indexes), then time all 20 new never-recorded queries.
	primeStart := time.Now()
	primeReq, primeDC := mkAutoLearnQueryLive("SELECT val FROM items WHERE id = 8800001")
	primeDC.Database = "shop"
	primeDC.Username = "app"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), primeReq, mm, primeDC); err != nil || ok {
		t.Fatalf("prime never-recorded query: got ok=%v err=%v, want refused", ok, err)
	}
	primeElapsed := time.Since(primeStart)

	start := time.Now()
	for i, q := range queries {
		req, dc := mkAutoLearnQueryLive(q)
		dc.Database = "shop"
		dc.Username = "app"
		_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("query %d (%s): unexpected err: %v", i, q, err)
		}
		if ok {
			t.Fatalf("query %d (%s): expected refusal for never-recorded query, got hit", i, q)
		}
	}
	elapsed := time.Since(start)
	t.Logf("MYSQL_OUTSIDE_10K_20_NEVER elapsed=%v (per_query=%v prime=%v)", elapsed, elapsed/20, primeElapsed)
	if elapsed > 100*time.Millisecond {
		t.Fatalf("20 never-recorded queries against 10,000 outside recordings took %v, want <= 100ms", elapsed)
	}
}

// TestMySQL_OutsideRenamedTableAndMovedValuesMatchWithShapeIndex verifies that
// renamed tables (UUID-suffixed table names) and moved values (fresh UUID,
// moved date, noise-marked token) inside outside statements keep matching
// identically with shape indexing active.
func TestMySQL_OutsideRenamedTableAndMovedValuesMatchWithShapeIndex(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	recTime := now.Add(-24 * time.Hour)

	recDateCompact := recTime.Format("20060102")
	liveDateCompact := now.Format("20060102")
	recDynTbl := mkShapeWriteOKTextMock(
		"dyn-tbl-1",
		"INSERT INTO events_"+recDateCompact+" (id, payload) VALUES (1, 'boot')",
		"shop", "app", 0, recTime, models.LifetimeSession,
	)
	recMovedUUID := mkShapeWriteOKTextMock(
		"moved-uuid-1",
		"INSERT INTO audit_log (run_id, kind) VALUES ('11111111-2222-4333-8444-555555555555', 'boot')",
		"shop", "app", 0, recTime.Add(10*time.Millisecond), models.LifetimeSession,
	)
	recDate := mkShapeSelectTextMock(
		"moved-date-1",
		fmt.Sprintf("SELECT val FROM daily_cfg WHERE day = '%s'", recTime.Format("2006-01-02")),
		"cfg-today",
		"shop", "app", recTime.Add(20*time.Millisecond), models.LifetimeSession,
	)
	recNoise := mkShapeSelectTextMock(
		"noise-tok-1",
		"SELECT val FROM tokens WHERE tok = 'tok-old-value'",
		"tok-row",
		"shop", "app", recTime.Add(30*time.Millisecond), models.LifetimeSession,
	)
	recNoise.Spec.ReqBodyNoise = map[string][]string{
		"body.query.literals.0": {"tok-old-value"},
	}

	allMocks := []*models.Mock{recDynTbl, recMovedUUID, recDate, recNoise}
	poolNames := []string{recDynTbl.Name, recMovedUUID.Name, recDate.Name, recNoise.Name}
	for i := 0; i < 64; i++ {
		name := fmt.Sprintf("bg-item-%03d", i)
		m := mkShapeSelectTextMock(name, fmt.Sprintf("SELECT val FROM items WHERE id = %d", 1000+i), fmt.Sprintf("v-%d", i), "shop", "app", recTime.Add(time.Duration(100+i)*time.Millisecond), models.LifetimeSession)
		allMocks = append(allMocks, m)
		poolNames = append(poolNames, name)
	}

	setup := func() *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range allMocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recTime.Add(10 * time.Second), End: recTime.Add(20 * time.Second)},
		})
		mm.SeedStartupCutoff(recTime.Add(10 * time.Second))
		mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, recTime.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	mm := setup()
	cases := []struct {
		name    string
		liveSQL string
		wantRow string
		wantOK  bool
	}{
		{
			name:    "renamed_date_table",
			liveSQL: "INSERT INTO events_" + liveDateCompact + " (id, payload) VALUES (1, 'boot')",
			wantOK:  true,
		},
		{
			name:    "moved_uuid_literal",
			liveSQL: "INSERT INTO audit_log (run_id, kind) VALUES ('aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee', 'boot')",
			wantOK:  true,
		},
		{
			name:    "moved_date_literal",
			liveSQL: fmt.Sprintf("SELECT val FROM daily_cfg WHERE day = '%s'", now.Format("2006-01-02")),
			wantRow: "cfg-today",
		},
		{
			name:    "noise_marked_literal",
			liveSQL: "SELECT val FROM tokens WHERE tok = 'tok-fresh-value'",
			wantRow: "tok-row",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, dc := mkAutoLearnQueryLive(tc.liveSQL)
			dc.Database = "shop"
			dc.Username = "app"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("%s: want hit, got ok=%v miss=%s err=%v", tc.name, ok, miss, err)
			}
			if tc.wantOK {
				if _, isOK := resp.Message.(*mysql.OKPacket); !isOK {
					t.Fatalf("%s: want OKPacket, got %T", tc.name, resp.Message)
				}
			} else if got := extractMySQLOwnerRow(resp); got != tc.wantRow {
				t.Fatalf("%s: want row %q, got %q", tc.name, tc.wantRow, got)
			}
		})
	}
	_ = wire.DecodeContext{}
}

func mysqlRespFingerprint(resp *mysql.Response, ok bool) string {
	if !ok || resp == nil {
		return "REFUSED"
	}
	if okPkt, isOK := resp.Message.(*mysql.OKPacket); isOK && okPkt != nil {
		return fmt.Sprintf("OK:aff=%d:id=%d", okPkt.AffectedRows, okPkt.LastInsertID)
	}
	return "ROW:" + extractMySQLOwnerRow(resp)
}

// TestMySQL_OutsideShapeIndex_OldVsNewSameAnswerProperty compares the old
// full-scan path (shape index disabled) against the new shape-indexed path
// side by side over 240 randomized requests spanning app-start, open tests,
// gaps, own/other/outside/never-recorded/used-up recordings, two logins,
// moved dates/UUIDs/noise-marked values, renamed tables, and reordered clauses
// at both 50 and 2,000 recordings, asserting identical answers on every call.
func TestMySQL_OutsideShapeIndex_OldVsNewSameAnswerProperty(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	base := now.Add(-24 * time.Hour)

	for _, poolSize := range []int{50, 2000} {
		t.Run(fmt.Sprintf("recordings_%d", poolSize), func(t *testing.T) {
			type envPack struct {
				mm           *proxy.MockManager
				t1Own        []*models.Mock
				t2Own        []*models.Mock
				outsideNames []string
			}
			buildEnv := func() envPack {
				mocks := make([]*models.Mock, 0, poolSize+20)
				outsideNames := make([]string, 0, poolSize+16)

				// Start-up recordings (before T1 at +10s):
				startMocks := []*models.Mock{
					mkShapeSelectTextMock("start-cfg-1", "SELECT val FROM cfg WHERE k = 'ver'", "v1", "shop", "user_a", base.Add(100*time.Millisecond), models.LifetimeSession),
					mkShapeSelectTextMock("start-cfg-2", "SELECT val FROM cfg WHERE k = 'ver'", "v2", "shop", "user_a", base.Add(200*time.Millisecond), models.LifetimeSession),
					mkShapeSelectTextMock("start-login-b", "SELECT val FROM cfg WHERE k = 'ver'", "vb", "shop_b", "user_b", base.Add(250*time.Millisecond), models.LifetimeSession),
					mkShapeWriteOKTextMock("start-w-ok", "INSERT INTO boot_log (msg) VALUES ('init')", "shop", "user_a", 0, base.Add(300*time.Millisecond), models.LifetimeSession),
					mkShapeWriteOKTextMock("start-w-id", "INSERT INTO boot_seq (tag) VALUES ('s1')", "shop", "user_a", 42, base.Add(350*time.Millisecond), models.LifetimeSession),
					mkShapeWriteOKTextMock("start-dyn-tbl", "INSERT INTO events_"+base.Format("20060102")+" (id, payload) VALUES (1, 'boot')", "shop", "user_a", 0, base.Add(400*time.Millisecond), models.LifetimeSession),
					mkShapeWriteOKTextMock("start-uuid", "INSERT INTO audit_log (run_id, kind) VALUES ('11111111-2222-4333-8444-555555555555', 'boot')", "shop", "user_a", 0, base.Add(450*time.Millisecond), models.LifetimeSession),
					mkShapeSelectTextMock("start-date", fmt.Sprintf("SELECT val FROM daily_cfg WHERE day = '%s'", base.Format("2006-01-02")), "day-row", "shop", "user_a", base.Add(500*time.Millisecond), models.LifetimeSession),
					mkShapeSelectTextMock("start-reord", "SELECT val FROM pairs WHERE a = 1 AND b = 2", "pair-12", "shop", "user_a", base.Add(550*time.Millisecond), models.LifetimeSession),
				}
				noiseMock := mkShapeSelectTextMock("start-noise", "SELECT val FROM tokens WHERE tok = 'old-tok'", "tok-ok", "shop", "user_a", base.Add(600*time.Millisecond), models.LifetimeSession)
				noiseMock.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {"old-tok"}}
				startMocks = append(startMocks, noiseMock)

				for _, m := range startMocks {
					mocks = append(mocks, m)
					outsideNames = append(outsideNames, m.Name)
				}

				// Test 1 own recordings (+10s..+20s) and Test 2 own recordings (+30s..+40s):
				t1Own := []*models.Mock{
					mkShapeSelectTextMock("t1-own-1", "SELECT val FROM orders WHERE id = 101", "t1-order-101", "shop", "user_a", base.Add(11*time.Second), models.LifetimePerTest),
					mkShapeSelectTextMock("t1-own-2", "SELECT val FROM cfg WHERE k = 'ver'", "t1-ver", "shop", "user_a", base.Add(12*time.Second), models.LifetimePerTest),
				}
				t2Own := []*models.Mock{
					mkShapeSelectTextMock("t2-own-1", "SELECT val FROM orders WHERE id = 202", "t2-order-202", "shop", "user_a", base.Add(31*time.Second), models.LifetimePerTest),
					mkShapeSelectTextMock("t2-own-2", "SELECT val FROM cfg WHERE k = 'ver'", "t2-ver", "shop", "user_a", base.Add(32*time.Second), models.LifetimePerTest),
				}
				mocks = append(mocks, t1Own...)
				mocks = append(mocks, t2Own...)

				// Gap recordings (+21s..+29s): poolSize distinct IDs across items.
				for i := 0; i < poolSize; i++ {
					id := 1500000 + i
					name := fmt.Sprintf("gap-item-%05d", i)
					db, user := "shop", "user_a"
					if i%25 == 0 {
						db, user = "shop_b", "user_b"
					}
					m := mkShapeSelectTextMock(
						name,
						fmt.Sprintf("SELECT val FROM items WHERE id = %d", id),
						fmt.Sprintf("item-%d-%s", id, db),
						db, user,
						base.Add(21*time.Second+time.Duration(i)*time.Microsecond),
						models.LifetimeSession,
					)
					mocks = append(mocks, m)
					outsideNames = append(outsideNames, name)
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, mk := range mocks {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
					{TestCase: "T2", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
				})
				mm.SeedStartupCutoff(base.Add(10 * time.Second))
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(time.Minute))
				mm.ServeExactPool(models.PoolKeyNone, outsideNames)
				return envPack{mm: mm, t1Own: t1Own, t2Own: t2Own, outsideNames: outsideNames}
			}

			envOld := buildEnv()
			envNew := buildEnv()

			type step struct {
				phase string // "start", "T1", "gap1", "T2", "gap2"
				sql   string
				db    string
				user  string
			}

			rng := rand.New(rand.NewSource(20261227 + int64(poolSize)))
			phases := []string{"start", "T1", "gap1", "T2", "gap2"}
			queryPool := func(r *rand.Rand) (string, string, string) {
				switch r.Intn(14) {
				case 0: // recorded gap item (user_a)
					id := 1500000 + r.Intn(poolSize)
					return fmt.Sprintf("SELECT val FROM items WHERE id = %d", id), "shop", "user_a"
				case 1: // recorded gap item (user_b)
					idx := (r.Intn(poolSize/25+1) * 25) % poolSize
					return fmt.Sprintf("SELECT val FROM items WHERE id = %d", 1500000+idx), "shop_b", "user_b"
				case 2: // never-recorded item ID (same shape)
					return fmt.Sprintf("SELECT val FROM items WHERE id = %d", 8900000+r.Intn(500)), "shop", "user_a"
				case 3: // never-recorded table
					return fmt.Sprintf("SELECT val FROM unknown_tbl_%d WHERE id = %d", r.Intn(20), r.Intn(999)), "shop", "user_a"
				case 4: // repeated outside config read (tests used-up advance + repeat)
					if r.Intn(3) == 0 {
						return "SELECT val FROM cfg WHERE k = 'ver'", "shop_b", "user_b"
					}
					return "SELECT val FROM cfg WHERE k = 'ver'", "shop", "user_a"
				case 5: // T1 own order read
					return "SELECT val FROM orders WHERE id = 101", "shop", "user_a"
				case 6: // T2 own order read
					return "SELECT val FROM orders WHERE id = 202", "shop", "user_a"
				case 7: // pure-OK write
					return "INSERT INTO boot_log (msg) VALUES ('init')", "shop", "user_a"
				case 8: // write with LastInsertID != 0 (used-up refusal after first)
					return "INSERT INTO boot_seq (tag) VALUES ('s1')", "shop", "user_a"
				case 9: // renamed date-partitioned table
					return "INSERT INTO events_" + now.Format("20060102") + " (id, payload) VALUES (1, 'boot')", "shop", "user_a"
				case 10: // moved UUID literal
					return fmt.Sprintf("INSERT INTO audit_log (run_id, kind) VALUES ('%08x-bbbb-4ccc-8ddd-eeeeeeeeeeee', 'boot')", r.Uint32()), "shop", "user_a"
				case 11: // moved calendar date
					return fmt.Sprintf("SELECT val FROM daily_cfg WHERE day = '%s'", now.Format("2006-01-02")), "shop", "user_a"
				case 12: // noise-marked literal
					return fmt.Sprintf("SELECT val FROM tokens WHERE tok = 'live-tok-%d'", r.Intn(100)), "shop", "user_a"
				default: // reordered WHERE AND
					return "SELECT val FROM pairs WHERE b = 2 AND a = 1", "shop", "user_a"
				}
			}

			// 240 randomized calls across 5 lifecycle phases (48 per phase).
			steps := make([]step, 0, 240)
			for _, ph := range phases {
				for i := 0; i < 48; i++ {
					q, db, u := queryPool(rng)
					steps = append(steps, step{phase: ph, sql: q, db: db, user: u})
				}
			}

			setPhase := func(ep envPack, ph string) {
				switch ph {
				case "start":
					// already at app-start outside pool
				case "T1":
					ep.mm.ServeExactTest("T1", ep.t1Own)
				case "gap1":
					ep.mm.ServeExactPool(models.PoolKeyNone, ep.outsideNames)
				case "T2":
					ep.mm.ServeExactTest("T2", ep.t2Own)
				case "gap2":
					ep.mm.ServeExactPool(models.PoolKeyNone, ep.outsideNames)
				}
			}

			t.Cleanup(func() { replayer.SetDisableOutsideShapeIndexForTest(false) })

			curPhase := "start"
			hits, refusals := 0, 0
			for i, st := range steps {
				if st.phase != curPhase {
					setPhase(envOld, st.phase)
					setPhase(envNew, st.phase)
					curPhase = st.phase
				}
				reqOld, dcOld := mkAutoLearnQueryLive(st.sql)
				dcOld.Database, dcOld.Username = st.db, st.user
				replayer.SetDisableOutsideShapeIndexForTest(true)
				respOld, okOld, _, errOld := replayer.MatchForTest(ctx, zap.NewNop(), reqOld, envOld.mm, dcOld)

				reqNew, dcNew := mkAutoLearnQueryLive(st.sql)
				dcNew.Database, dcNew.Username = st.db, st.user
				replayer.SetDisableOutsideShapeIndexForTest(false)
				respNew, okNew, _, errNew := replayer.MatchForTest(ctx, zap.NewNop(), reqNew, envNew.mm, dcNew)

				if (errOld != nil) != (errNew != nil) {
					t.Fatalf("step %d (%s db=%s user=%s sql=%q): err mismatch old=%v new=%v", i, st.phase, st.db, st.user, st.sql, errOld, errNew)
				}
				fpOld := mysqlRespFingerprint(respOld, okOld)
				fpNew := mysqlRespFingerprint(respNew, okNew)
				if fpOld != fpNew {
					t.Fatalf("step %d (%s db=%s user=%s sql=%q): answer mismatch old=%s new=%s", i, st.phase, st.db, st.user, st.sql, fpOld, fpNew)
				}
				if okNew {
					hits++
				} else {
					refusals++
				}
			}
			t.Logf("pool=%d steps=%d hits=%d refusals=%d (100%% identical old vs new)", poolSize, len(steps), hits, refusals)
		})
	}
}
