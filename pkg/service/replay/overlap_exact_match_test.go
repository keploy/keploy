package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestOverlapExactMatch_ForcedOwnershipAndFallbacks(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	us := func(micros int64) time.Time { return base.Add(time.Duration(micros) * time.Microsecond) }
	ms := func(millis float64) time.Time {
		return base.Add(time.Duration(millis * float64(time.Millisecond)))
	}

	mkSQL := func(sql string, reqT, resT time.Time, lifetime string) *models.Mock {
		if lifetime == "" {
			lifetime = "perTest"
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": lifetime},
				ReqTimestampMock: reqT,
				ResTimestampMock: resT,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sql},
					},
				}},
			},
		}
	}

	type mockSpec struct {
		logical  string
		sql      string
		reqT     time.Time
		resT     time.Time
		lifetime string
	}

	loadAndPlan := func(
		t *testing.T,
		tsName string,
		cases []*models.TestCase,
		specs []mockSpec,
		mapByLogical map[string][]string,
		resolver OverlapAnswerEvidenceResolver,
		bounds *overlapExactMatchBounds,
	) (*exactPlan, map[string]string, *observer.ObservedLogs) {
		t.Helper()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkSQL(s.sql, s.reqT, s.resT, s.lifetime), tsName); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Round-trip mappings.yaml through real mapdb when mapByLogical != nil.
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), tsName, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == s.reqT.UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}

		var mappingCounts map[string][]models.MockEntry
		if mapByLogical != nil {
			mdb := mapdb.New(zap.NewNop(), dir, "mappings")
			m := &models.Mapping{
				Version:   string(models.V1Beta1),
				Kind:      models.MappingKind,
				TestSetID: tsName,
				Source:    models.MappingSourceKeployTest,
			}
			for testID, logicals := range mapByLogical {
				entries := make([]models.MockEntry, 0, len(logicals))
				for _, lg := range logicals {
					name := byLogical[lg]
					if name == "" {
						name = lg
					}
					entries = append(entries, models.MockEntry{Name: name, Kind: string(models.MySQL)})
				}
				m.TestCases = append(m.TestCases, models.MappedTestCase{ID: testID, Mocks: entries})
			}
			if err := mdb.Insert(ctx, m); err != nil {
				t.Fatalf("mapdb.Insert: %v", err)
			}
			got, _, err := mdb.Get(ctx, tsName)
			if err != nil {
				t.Fatalf("mapdb.Get: %v", err)
			}
			mappingCounts = got
		}

		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)

		r := &Replayer{logger: logger, config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsName, cases, "keploy-test-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		p.overlapAnswerEvidence = resolver
		p.overlapExactBounds = bounds
		r.exact = p
		r.planOverlapCandidatesWithCounts(tsName, cases, nil, true, mappingCounts, set.Filtered, set.Unfiltered)
		return p, byLogical, logs
	}

	offered := func(p *exactPlan, tc *models.TestCase) []string {
		p.noteOverlapBegin(tc.Name)
		return append(append([]string(nil), p.ownedServing(tc.Name)...), p.concurrentServing(tc.Name)...)
	}

	consumeFirst := func(p *exactPlan, tc *models.TestCase, count int) []string {
		cands := offered(p, tc)
		var taken []string
		var states []models.MockState
		for i := 0; i < count && i < len(cands); i++ {
			taken = append(taken, cands[i])
			states = append(states, models.MockState{Name: cands[i]})
		}
		p.noteShares(tc.Name, states, nil)
		return taken
	}

	const insertMark = "INSERT INTO marks (kind, at) VALUES ('m', 0)"

	// 1. Red-first core scenario: mixed (17.9, 58.6, 91.7, 158.3 ms).
	// R1 [0, 100.7] cap=2, R2 [23.2, 84.0] cap=1, R3 [63.8, 204.2] cap=1.
	// Every call is uniquely forced across all allowed assignments:
	//   17.9 -> R1, 58.6 -> R2, 91.7 -> R1, 158.3 -> R3.
	// Step (3) must NOT reorder because nothing is left open.
	t.Run("mixed_four_calls_forced", func(t *testing.T) {
		r1 := tmplCase(1, "shop.test", http.MethodPost, "/mixed", nil, `{"id":1}`, recorded(200, nil, "1,3", nil))
		r2 := tmplCase(2, "shop.test", http.MethodPost, "/mixed", nil, `{"id":2}`, recorded(200, nil, "2", nil))
		r3 := tmplCase(3, "shop.test", http.MethodPost, "/mixed", nil, `{"id":3}`, recorded(200, nil, "4", nil))
		r1.HTTPReq.Timestamp, r1.HTTPResp.Timestamp = ms(0), ms(100.7)
		r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(23.2), ms(84.0)
		r3.HTTPReq.Timestamp, r3.HTTPResp.Timestamp = ms(63.8), ms(204.2)
		cases := []*models.TestCase{r1, r2, r3}
		specs := []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(17.9), resT: ms(18.5)},
			{logical: "m2", sql: insertMark, reqT: ms(58.6), resT: ms(59.2)},
			{logical: "m3", sql: insertMark, reqT: ms(91.7), resT: ms(92.3)},
			{logical: "m4", sql: insertMark, reqT: ms(158.3), resT: ms(158.9)},
		}
		// Even with swapped mock names in source: keploy test mappings.yaml,
		// only the counts (2, 1, 1) matter.
		mappings := map[string][]string{
			r1.Name: {"m1", "m2"},
			r2.Name: {"m3"},
			r3.Name: {"m4"},
		}
		p, byLogical, _ := loadAndPlan(t, "ts-mixed", cases, specs, mappings, nil, nil)

		// Step (3) must NOT reorder when all calls are forced by Step (1).
		ordered := p.orderOverlapTests(cases)
		if ordered[0].Name != r1.Name || ordered[1].Name != r2.Name || ordered[2].Name != r3.Name {
			t.Fatalf("mixed order = [%s %s %s]; want recorded [%s %s %s]",
				ordered[0].Name, ordered[1].Name, ordered[2].Name, r1.Name, r2.Name, r3.Name)
		}

		// Running in recorded order: R1 gets [m1, m3], R2 gets [m2], R3 gets [m4].
		gotR1 := consumeFirst(p, r1, 2)
		if len(gotR1) != 2 || gotR1[0] != byLogical["m1"] || gotR1[1] != byLogical["m3"] {
			t.Fatalf("R1 got %v; want [%s %s]", gotR1, byLogical["m1"], byLogical["m3"])
		}
		gotR2 := consumeFirst(p, r2, 1)
		if len(gotR2) != 1 || gotR2[0] != byLogical["m2"] {
			t.Fatalf("R2 got %v; want [%s]", gotR2, byLogical["m2"])
		}
		gotR3 := consumeFirst(p, r3, 1)
		if len(gotR3) != 1 || gotR3[0] != byLogical["m4"] {
			t.Fatalf("R3 got %v; want [%s]", gotR3, byLogical["m4"])
		}

		// Selected-test subset check: running R1 alone (R2/R3 unselected) still
		// gets [m1, m3] without stealing R2's m2; running R2 alone gets [m2].
		pSel, byLogicalSel, _ := loadAndPlan(t, "ts-mixed-sel", cases, specs, mappings, nil, nil)
		gotR1Alone := consumeFirst(pSel, r1, 2)
		if len(gotR1Alone) != 2 || gotR1Alone[0] != byLogicalSel["m1"] || gotR1Alone[1] != byLogicalSel["m3"] {
			t.Fatalf("selected R1 alone got %v; want [%s %s]", gotR1Alone, byLogicalSel["m1"], byLogicalSel["m3"])
		}
		pSel2, byLogicalSel2, _ := loadAndPlan(t, "ts-mixed-sel2", cases, specs, mappings, nil, nil)
		gotR2Alone := consumeFirst(pSel2, r2, 1)
		if len(gotR2Alone) != 1 || gotR2Alone[0] != byLogicalSel2["m2"] {
			t.Fatalf("selected R2 alone got %v; want [%s]", gotR2Alone, byLogicalSel2["m2"])
		}
	})

	// 2. Red-first: call outlives its request (background work).
	// mA starts at 20 ms (< B.Start=50 ms) and finishes at 120 ms (> A.End=100 ms),
	// so mA fits NO test window -> no allowed assignment -> component falls back
	// to today (nothing forced), logged ONCE at debug level.
	t.Run("outlive_background_work_falls_back_debug_once", func(t *testing.T) {
		a := tmplCase(1, "shop.test", http.MethodPost, "/bg", nil, `{"id":1}`, recorded(200, nil, "a", nil))
		b := tmplCase(2, "shop.test", http.MethodPost, "/fg", nil, `{"id":2}`, recorded(200, nil, "b", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(50), ms(150)
		cases := []*models.TestCase{a, b}
		specs := []mockSpec{
			{logical: "mA", sql: insertMark, reqT: ms(20), resT: ms(120)},
			{logical: "mB", sql: insertMark, reqT: ms(70), resT: ms(80)},
		}
		mappings := map[string][]string{
			a.Name: {"mA"},
			b.Name: {"mB"},
		}
		p, _, logs := loadAndPlan(t, "ts-outlive", cases, specs, mappings, nil, nil)
		if p.overlap.hasForced {
			t.Fatalf("outlive component forced ownership; want fallback to today (hasForced=false)")
		}
		debugLogs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(debugLogs) != 1 {
			t.Fatalf("expected exactly 1 debug log for outlive fallback, got %d: %+v", len(debugLogs), debugLogs)
		}
		// Must never refuse: candidates are still served as today.
		if cands := offered(p, a); len(cands) == 0 {
			t.Fatalf("outlive fallback returned no candidates for test A")
		}
	})

	// 2b. Background work where mappings.yaml omits the outliving call from A's count
	// (sum of counts != calls in component) -> falls back cleanly, logged once.
	t.Run("outlive_count_mismatch_falls_back_debug_once", func(t *testing.T) {
		a := tmplCase(1, "shop.test", http.MethodPost, "/bg", nil, `{"id":1}`, recorded(200, nil, "a", nil))
		b := tmplCase(2, "shop.test", http.MethodPost, "/fg", nil, `{"id":2}`, recorded(200, nil, "b", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(50), ms(150)
		cases := []*models.TestCase{a, b}
		specs := []mockSpec{
			{logical: "mA", sql: insertMark, reqT: ms(60), resT: ms(120)},
			{logical: "mB", sql: insertMark, reqT: ms(70), resT: ms(80)},
		}
		mappings := map[string][]string{
			a.Name: {},
			b.Name: {"mB"},
		}
		p, _, logs := loadAndPlan(t, "ts-outlive-sum", cases, specs, mappings, nil, nil)
		if p.overlap.hasForced {
			t.Fatalf("count-mismatch component forced ownership; want fallback (hasForced=false)")
		}
		debugLogs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(debugLogs) != 1 {
			t.Fatalf("expected exactly 1 debug log for count mismatch, got %d: %+v", len(debugLogs), debugLogs)
		}
	})

	// 3. Red-first: missing mappings.yaml -> falls back cleanly to Step (3)
	// (nothing forced, probe2 still reorders inner-first as today, logged once).
	t.Run("missing_mappings_yaml_falls_back_to_step3", func(t *testing.T) {
		probe := tmplCase(1, "shop.test", http.MethodPost, "/probe2", nil, `{"id":1}`, recorded(200, nil, "1,2", nil))
		health := tmplCase(2, "10.0.0.7:8096", http.MethodGet, "/healthz", nil, "", recorded(200, nil, "ok", nil))
		probe.HTTPReq.Timestamp, probe.HTTPResp.Timestamp = ms(0), ms(100)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(5), ms(25)
		cases := []*models.TestCase{probe, health}
		specs := []mockSpec{
			{logical: "p1", sql: insertMark, reqT: ms(15), resT: ms(16)},
			{logical: "p2", sql: insertMark, reqT: ms(80), resT: ms(81)},
		}
		p, byLogical, logs := loadAndPlan(t, "ts-nomap", cases, specs, nil, nil, nil)
		if p.overlap.hasForced {
			t.Fatalf("missing mappings.yaml forced ownership; want hasForced=false")
		}
		ordered := p.orderOverlapTests(cases)
		if ordered[0].Name != health.Name || ordered[1].Name != probe.Name {
			t.Fatalf("nomap Step 3 order = [%s %s]; want [%s %s]",
				ordered[0].Name, ordered[1].Name, health.Name, probe.Name)
		}
		// Inner runs first (0 calls), then outer gets both calls in recorded order.
		_ = consumeFirst(p, health, 0)
		gotProbe := consumeFirst(p, probe, 2)
		if len(gotProbe) != 2 || gotProbe[0] != byLogical["p1"] || gotProbe[1] != byLogical["p2"] {
			t.Fatalf("nomap probe got %v; want [%s %s]", gotProbe, byLogical["p1"], byLogical["p2"])
		}
		debugLogs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(debugLogs) != 1 {
			t.Fatalf("expected exactly 1 debug log for missing mappings.yaml, got %d: %+v", len(debugLogs), debugLogs)
		}
	})

	// 4. Partial mappings.yaml: Component 1 is missing R2 -> MUST NOT treat R2
	// as 0; Component 1 falls back to today (0 forced in Comp 1) while
	// Component 2 (complete) STILL solves (both calls forced to probe2).
	t.Run("partial_mappings_missing_test_never_zero_other_component_solves", func(t *testing.T) {
		// Component 1: [0, 204.2 ms], R2 omitted from mappings.yaml.
		r1 := tmplCase(1, "shop.test", http.MethodPost, "/mixed", nil, `{"id":1}`, recorded(200, nil, "1,3", nil))
		r2 := tmplCase(2, "shop.test", http.MethodPost, "/mixed", nil, `{"id":2}`, recorded(200, nil, "2", nil))
		r3 := tmplCase(3, "shop.test", http.MethodPost, "/mixed", nil, `{"id":3}`, recorded(200, nil, "4", nil))
		r1.HTTPReq.Timestamp, r1.HTTPResp.Timestamp = ms(0), ms(100.7)
		r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(23.2), ms(84.0)
		r3.HTTPReq.Timestamp, r3.HTTPResp.Timestamp = ms(63.8), ms(204.2)

		// Component 2: [1000, 1100 ms], probe2 (2 calls) + healthz (explicit 0 calls).
		probe := tmplCase(4, "shop.test", http.MethodPost, "/probe2", nil, `{"id":4}`, recorded(200, nil, "p1,p2", nil))
		health := tmplCase(5, "10.0.0.7:8096", http.MethodGet, "/healthz", nil, "", recorded(200, nil, "ok", nil))
		probe.HTTPReq.Timestamp, probe.HTTPResp.Timestamp = ms(1000), ms(1100)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(1005), ms(1025)

		cases := []*models.TestCase{r1, r2, r3, probe, health}
		specs := []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(17.9), resT: ms(18.5)},
			{logical: "m2", sql: insertMark, reqT: ms(58.6), resT: ms(59.2)},
			{logical: "m3", sql: insertMark, reqT: ms(91.7), resT: ms(92.3)},
			{logical: "m4", sql: insertMark, reqT: ms(158.3), resT: ms(158.9)},
			{logical: "p1", sql: insertMark, reqT: ms(1015), resT: ms(1016)},
			{logical: "p2", sql: insertMark, reqT: ms(1080), resT: ms(1081)},
		}
		// R2 deliberately omitted! Even if R1 listed 3 mocks so sum would match 4,
		// missing R2 must NEVER be treated as 0.
		mappings := map[string][]string{
			r1.Name:     {"m1", "m2", "m3"},
			r3.Name:     {"m4"},
			probe.Name:  {"p1", "p2"},
			health.Name: {},
		}
		p, byLogical, logs := loadAndPlan(t, "ts-partial", cases, specs, mappings, nil, nil)
		// Component 1 must have 0 forced mocks (missing R2 != 0).
		p.overlap.ensureMockIndex()
		for _, lg := range []string{"m1", "m2", "m3", "m4"} {
			mIdx := p.overlap.mockIdxByName[byLogical[lg]]
			if got := p.overlap.forcedOwnerOf(int(mIdx)); got >= 0 {
				t.Fatalf("comp1 %s was forced to %d despite missing test R2; want -1", lg, got)
			}
		}
		// Component 2 solved -> probe stays before health (no Step 3 reordering).
		ordered := p.orderOverlapTests(cases)
		if ordered[3].Name != probe.Name || ordered[4].Name != health.Name {
			t.Fatalf("comp2 solved order = [%s %s]; want recorded [%s %s]",
				ordered[3].Name, ordered[4].Name, probe.Name, health.Name)
		}
		gotProbe := consumeFirst(p, probe, 2)
		if len(gotProbe) != 2 || gotProbe[0] != byLogical["p1"] || gotProbe[1] != byLogical["p2"] {
			t.Fatalf("probe got %v; want [%s %s]", gotProbe, byLogical["p1"], byLogical["p2"])
		}
		debugLogs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(debugLogs) != 1 {
			t.Fatalf("expected exactly 1 debug log for missing test in comp1, got %d: %+v", len(debugLogs), debugLogs)
		}
	})

	// 5. Session mocks listed in mappings.yaml (like mysql/pair mock-0) are
	// excluded from per-test call counts so exact matching still succeeds.
	t.Run("session_mocks_excluded_from_counts", func(t *testing.T) {
		probe := tmplCase(1, "shop.test", http.MethodPost, "/probe2", nil, `{"id":1}`, recorded(200, nil, "1,2", nil))
		health := tmplCase(2, "10.0.0.7:8096", http.MethodGet, "/healthz", nil, "", recorded(200, nil, "ok", nil))
		probe.HTTPReq.Timestamp, probe.HTTPResp.Timestamp = ms(0), ms(100)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(5), ms(25)
		cases := []*models.TestCase{probe, health}
		specs := []mockSpec{
			{logical: "sess", sql: "SELECT 1", reqT: us(1), resT: us(2), lifetime: "session"},
			{logical: "p1", sql: insertMark, reqT: ms(15), resT: ms(16)},
			{logical: "p2", sql: insertMark, reqT: ms(80), resT: ms(81)},
		}
		mappings := map[string][]string{
			probe.Name:  {"sess", "p1", "p2"},
			health.Name: {},
		}
		p, byLogical, _ := loadAndPlan(t, "ts-session", cases, specs, mappings, nil, nil)
		if !p.overlap.hasForced {
			t.Fatalf("expected forced ownership after ignoring session mock")
		}
		got := consumeFirst(p, probe, 2)
		if len(got) != 2 || got[0] != byLogical["p1"] || got[1] != byLogical["p2"] {
			t.Fatalf("probe got %v; want [%s %s]", got, byLogical["p1"], byLogical["p2"])
		}
	})

	// 6. Selected test counts unselected tests' windows & counts too (orders):
	// T1 [0,100] cap=2 (unselected), T2 [40,140] cap=1 (selected).
	// m1 (10) -> T1, m3 (120) -> T2 (saturates T2!), forcing m2 (50) -> T1.
	// When ONLY T2 runs, T2 gets m3 in Pass 1 and never steals T1's m2.
	t.Run("selected_test_counts_unselected_orders", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, `{"id":1}`, recorded(200, nil, "1,2", nil))
		t2 := tmplCase(2, "shop.test", http.MethodPost, "/orders", nil, `{"id":2}`, recorded(200, nil, "3", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(40), ms(140)
		cases := []*models.TestCase{t1, t2}
		specs := []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(10), resT: ms(12)},
			{logical: "m2", sql: insertMark, reqT: ms(50), resT: ms(52)},
			{logical: "m3", sql: insertMark, reqT: ms(120), resT: ms(122)},
		}
		mappings := map[string][]string{
			t1.Name: {"m1", "m2"},
			t2.Name: {"m3"},
		}
		pFull, byLogical, _ := loadAndPlan(t, "ts-orders-sel", cases, specs, mappings, nil, nil)
		// When ONLY t2 is selected (t1 unselected), t2 gets m3 in Pass 1 AND
		// t1's forced recording m2 must NOT be exposed in offered(p, t2) at all.
		rSel := &Replayer{
			logger:          zap.NewNop(),
			config:          &config.Config{Test: config.Test{SelectedTests: map[string][]string{"ts-orders-sel": {t2.Name}}}},
			instrumentation: servesConcurrent(true),
		}
		selMocks := make([]*models.Mock, 0, len(specs))
		for _, sp := range specs {
			m := mkSQL(sp.sql, sp.reqT, sp.resT, "perTest")
			m.Name = byLogical[sp.logical]
			selMocks = append(selMocks, m)
		}
		selMap := map[string][]models.MockEntry{
			t1.Name: {{Name: byLogical["m1"]}, {Name: byLogical["m2"]}},
			t2.Name: {{Name: byLogical["m3"]}},
		}
		wmSel, workerSel, _ := rSel.windowOwnershipOf("ts-orders-sel", cases, "keploy-test-mappings", nil, selMocks, nil)
		pSel := newExactPlanWithExcluded(wmSel, workerSel, nil, selMocks, nil)
		rSel.exact = pSel
		rSel.planOverlapCandidatesWithCounts("ts-orders-sel", cases, nil, true, selMap, selMocks, nil)

		candsT2Sel := offered(pSel, t2)
		for _, c := range candsT2Sel {
			if c == byLogical["m2"] {
				t.Fatalf("unselected T1's forced recording %s was exposed in T2's candidates %v", byLogical["m2"], candsT2Sel)
			}
		}
		gotT2Sel := consumeFirst(pSel, t2, 1)
		if len(gotT2Sel) != 1 || gotT2Sel[0] != byLogical["m3"] {
			t.Fatalf("selected T2 alone got %v; want [%s] (must not steal T1's %s)", gotT2Sel, byLogical["m3"], byLogical["m2"])
		}
		// When BOTH t1 and t2 ARE selected, t2 still gets its own m3 first, and
		// selected-unfinished t1's in-window forced m2 is offered dead last
		// (strictly after outside-window component fallback).
		candsT2Full := offered(pFull, t2)
		if len(candsT2Full) < 2 || candsT2Full[0] != byLogical["m3"] || candsT2Full[len(candsT2Full)-1] != byLogical["m2"] {
			t.Fatalf("full-selection T2 candidates = %v; want %s first and %s last", candsT2Full, byLogical["m3"], byLogical["m2"])
		}
	})

	// 6b. Partial Step (1) forcing + Step (3) must NOT reverse outer test's
	// calls. Outer O [0,100ms] cap=2, nested inner I [10,90ms] cap=1, 3 same-shape
	// calls: m2 (30..31ms) fits O,I (open), m3 (40..41ms) fits O,I (open),
	// m4 (95..96ms) fits ONLY O (forced to O).
	t.Run("partial_forced_outer_preserves_inner_first_and_call_order", func(t *testing.T) {
		outer := tmplCase(1, "shop.test", http.MethodPost, "/outer", nil, `{"id":1}`, recorded(200, nil, "o", nil))
		inner := tmplCase(2, "shop.test", http.MethodPost, "/inner", nil, `{"id":2}`, recorded(200, nil, "i", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(100)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(10), ms(90)
		cases := []*models.TestCase{outer, inner}
		specs := []mockSpec{
			{logical: "m2", sql: insertMark, reqT: ms(30), resT: ms(31)},
			{logical: "m3", sql: insertMark, reqT: ms(40), resT: ms(41)},
			{logical: "m4", sql: insertMark, reqT: ms(95), resT: ms(96)},
		}
		mappings := map[string][]string{
			outer.Name: {"m2", "m4"},
			inner.Name: {"m3"},
		}
		// Full run: inner I MUST run before outer O so O never steals I's call
		// or reverses its own calls.
		p, byLogical, _ := loadAndPlan(t, "ts-partial-full", cases, specs, mappings, nil, nil)
		ordered := p.orderOverlapTests(cases)
		if ordered[0].Name != inner.Name || ordered[1].Name != outer.Name {
			t.Fatalf("full run order = [%s %s]; want inner-first [%s %s]",
				ordered[0].Name, ordered[1].Name, inner.Name, outer.Name)
		}
		gotI := consumeFirst(p, inner, 1)
		gotO := consumeFirst(p, outer, 2)
		if len(gotI) != 1 || len(gotO) != 2 || gotO[1] != byLogical["m4"] {
			t.Fatalf("full run: inner=%v outer=%v; want outer[1]=%s (later forced call second)", gotI, gotO, byLogical["m4"])
		}

		// Selected outer O alone: earlier open calls (30ms, 40ms) MUST come
		// before late forced call m4 (95ms).
		pAlone, byLogicalAlone, _ := loadAndPlan(t, "ts-partial-alone", cases, specs, mappings, nil, nil)
		gotOAlone := offered(pAlone, outer)
		if len(gotOAlone) < 3 || gotOAlone[0] == byLogicalAlone["m4"] {
			t.Fatalf("selected outer alone offered %v; late forced %s must NOT jump ahead of earlier open calls",
				gotOAlone, byLogicalAlone["m4"])
		}
	})

	// 7. Ambiguous component (bothin): both calls fit both windows (1 SCC) ->
	// Step (1) forces 0 calls -> Step (3) still runs inner before outer.
	t.Run("ambiguous_bothin_falls_through_to_step3", func(t *testing.T) {
		outer := tmplCase(1, "shop.test", http.MethodPost, "/bothin", nil, `{"id":1}`, recorded(200, nil, "o", nil))
		inner := tmplCase(2, "shop.test", http.MethodPost, "/bothin", nil, `{"id":2}`, recorded(200, nil, "i", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(100)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(10), ms(90)
		cases := []*models.TestCase{outer, inner}
		specs := []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(40), resT: ms(45)},
			{logical: "m2", sql: insertMark, reqT: ms(65), resT: ms(70)},
		}
		mappings := map[string][]string{
			outer.Name: {"m1"},
			inner.Name: {"m2"},
		}
		p, _, _ := loadAndPlan(t, "ts-bothin", cases, specs, mappings, nil, nil)
		if p.overlap.hasForced {
			t.Fatalf("ambiguous bothin forced ownership; want 0 forced by Step (1)")
		}
		ordered := p.orderOverlapTests(cases)
		if ordered[0].Name != inner.Name || ordered[1].Name != outer.Name {
			t.Fatalf("bothin Step 3 order = [%s %s]; want [%s %s]",
				ordered[0].Name, ordered[1].Name, inner.Name, outer.Name)
		}
	})

	// 8. Step (2) plug-in iterative re-run: in bothin, resolver fixes ONLY m2 -> inner;
	// Step (1) MUST re-run immediately over the group and force m1 -> outer too!
	// Also verifies Step (2) cannot override a Step (1) forced call or pick an
	// out-of-window test.
	t.Run("step2_plugin_triggers_step1_rerun_and_never_overrides", func(t *testing.T) {
		outer := tmplCase(1, "shop.test", http.MethodPost, "/bothin", nil, `{"id":1}`, recorded(200, nil, "o", nil))
		inner := tmplCase(2, "shop.test", http.MethodPost, "/bothin", nil, `{"id":2}`, recorded(200, nil, "i", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(100)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(10), ms(90)
		cases := []*models.TestCase{outer, inner}
		specs := []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(40), resT: ms(45)},
			{logical: "m2", sql: insertMark, reqT: ms(65), resT: ms(70)},
		}
		mappings := map[string][]string{
			outer.Name: {"m1"},
			inner.Name: {"m2"},
		}
		resolverCalls := 0
		resolver := func(openCalls []OverlapOpenCall, fixedCalls []OverlapFixedCall, compTests []*models.TestCase) map[int32]int {
			resolverCalls++
			if len(openCalls) != 2 {
				return nil
			}
			// Fix ONLY the second call (m2) to inner (index 1).
			return map[int32]int{openCalls[1].MockIdx: 1}
		}
		p, byLogical, _ := loadAndPlan(t, "ts-step2-rerun", cases, specs, mappings, resolver, nil)
		if resolverCalls != 1 {
			t.Fatalf("resolver called %d times; want 1 (Step 1 re-run should close the remaining call)", resolverCalls)
		}
		// Both calls are now forced -> Step (3) does NOT reorder!
		ordered := p.orderOverlapTests(cases)
		if ordered[0].Name != outer.Name || ordered[1].Name != inner.Name {
			t.Fatalf("after Step 2 + Step 1 re-run, order = [%s %s]; want recorded [%s %s]",
				ordered[0].Name, ordered[1].Name, outer.Name, inner.Name)
		}
		gotOuter := consumeFirst(p, outer, 1)
		gotInner := consumeFirst(p, inner, 1)
		if len(gotOuter) != 1 || gotOuter[0] != byLogical["m1"] || len(gotInner) != 1 || gotInner[0] != byLogical["m2"] {
			t.Fatalf("outer=%v inner=%v; want [%s] [%s]", gotOuter, gotInner, byLogical["m1"], byLogical["m2"])
		}

		// Verify a malicious/bad Step (2) resolver cannot override Step (1) or
		// pick an out-of-window test.
		badResolver := func(openCalls []OverlapOpenCall, fixedCalls []OverlapFixedCall, compTests []*models.TestCase) map[int32]int {
			out := map[int32]int{}
			for _, fc := range fixedCalls {
				// Attempt to flip already-forced call to a different test.
				out[fc.MockIdx] = (fc.TestIdx + 1) % len(compTests)
			}
			for _, oc := range openCalls {
				// Attempt out-of-range test index.
				out[oc.MockIdx] = len(compTests) + 5
			}
			return out
		}
		pSafe, byLogicalSafe, _ := loadAndPlan(t, "ts-step2-guard",
			[]*models.TestCase{outer, inner},
			[]mockSpec{
				{logical: "m1", sql: insertMark, reqT: ms(2), resT: ms(4)},   // only fits outer
				{logical: "m2", sql: insertMark, reqT: ms(50), resT: ms(52)}, // forced to inner after m1->outer
			},
			map[string][]string{outer.Name: {"m1"}, inner.Name: {"m2"}},
			badResolver,
			nil,
		)
		if gotO := consumeFirst(pSafe, outer, 1); len(gotO) != 1 || gotO[0] != byLogicalSafe["m1"] {
			t.Fatalf("bad resolver overrode Step 1 for outer: got %v want [%s]", gotO, byLogicalSafe["m1"])
		}
		if gotI := consumeFirst(pSafe, inner, 1); len(gotI) != 1 || gotI[0] != byLogicalSafe["m2"] {
			t.Fatalf("bad resolver overrode Step 1 for inner: got %v want [%s]", gotI, byLogicalSafe["m2"])
		}
	})

	// 8b. Forced ownership without repeated shape groups (hasGroups=false,
	// hasForced=true): distinct calls in an overlapping pair still get Pass 1
	// forced priority and cleanly track consumption in noteOverlapDone.
	t.Run("ungrouped_distinct_calls_forced", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodPost, "/a", nil, `{"id":1}`, recorded(200, nil, "a", nil))
		t2 := tmplCase(2, "shop.test", http.MethodPost, "/b", nil, `{"id":2}`, recorded(200, nil, "b", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(40), ms(140)
		cases := []*models.TestCase{t1, t2}
		specs := []mockSpec{
			{logical: "m1", sql: "SELECT alpha FROM tbl_a WHERE id = 1", reqT: ms(10), resT: ms(12)},
			{logical: "m2", sql: "SELECT beta FROM tbl_b WHERE id = 2", reqT: ms(50), resT: ms(52)},
			{logical: "m3", sql: "SELECT gamma FROM tbl_c WHERE id = 3", reqT: ms(120), resT: ms(122)},
		}
		mappings := map[string][]string{
			t1.Name: {"m1", "m2"},
			t2.Name: {"m3"},
		}
		p, byLogical, _ := loadAndPlan(t, "ts-ungrouped", cases, specs, mappings, nil, nil)
		if p.overlap.hasGroups || !p.overlap.hasForced {
			t.Fatalf("expected hasGroups=false, hasForced=true; got hasGroups=%v hasForced=%v",
				p.overlap.hasGroups, p.overlap.hasForced)
		}
		gotT2 := consumeFirst(p, t2, 1)
		if len(gotT2) != 1 || gotT2[0] != byLogical["m3"] {
			t.Fatalf("ungrouped selected T2 got %v; want [%s]", gotT2, byLogical["m3"])
		}
		gotT1 := consumeFirst(p, t1, 2)
		if len(gotT1) != 2 || gotT1[0] != byLogical["m1"] || gotT1[1] != byLogical["m2"] {
			t.Fatalf("ungrouped T1 got %v; want [%s %s]", gotT1, byLogical["m1"], byLogical["m2"])
		}
		// RetryPassing: running T2 and T1 a second cycle on the same plan
		// MUST reset consumed state in noteOverlapBegin and return identical lists.
		gotT2Retry := consumeFirst(p, t2, 1)
		if len(gotT2Retry) != 1 || gotT2Retry[0] != byLogical["m3"] {
			t.Fatalf("ungrouped T2 retry cycle got %v; want [%s]", gotT2Retry, byLogical["m3"])
		}
		gotT1Retry := consumeFirst(p, t1, 2)
		if len(gotT1Retry) != 2 || gotT1Retry[0] != byLogical["m1"] || gotT1Retry[1] != byLogical["m2"] {
			t.Fatalf("ungrouped T1 retry cycle got %v; want [%s %s]", gotT1Retry, byLogical["m1"], byLogical["m2"])
		}
	})

	// 8c. Answer-placed mock whose ReqTimestampMock precedes a window's start
	// must NOT fit that window (start <= reqAt && resAt <= end).
	t.Run("answer_placed_mock_uses_req_timestamp_for_fit", func(t *testing.T) {
		unregister := models.RegisterAnswerPlaced(models.GENERIC, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["operation"] == "FetchAnswerPlacedTest"
		})
		t.Cleanup(unregister)

		t1 := tmplCase(1, "shop.test", http.MethodPost, "/a", nil, `{"id":1}`, recorded(200, nil, "1", nil))
		t2 := tmplCase(2, "shop.test", http.MethodPost, "/b", nil, `{"id":2}`, recorded(200, nil, "2", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(120)
		cases := []*models.TestCase{t1, t2}
		// m1 is answer-placed (Req=5ms < T2.Start=20ms, Res=50ms).
		// Using PlaceOf (=50ms) would falsely say m1 fits T2; using reqAt (=5ms)
		// proves m1 fits ONLY T1, forcing m1->T1 and m2->T2.
		m1 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "mock-1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": "FetchAnswerPlacedTest"},
				ReqTimestampMock: ms(5),
				ResTimestampMock: ms(50),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
		if !models.IsAnswerPlaced(m1) {
			t.Fatalf("test setup error: expected m1 to be IsAnswerPlaced")
		}
		m2 := recordedHTTPPostMock("mock-2", "shop.local", "/mark", `{"k":"m"}`, `{"ok":2}`, ms(60))
		m2.Spec.ResTimestampMock = ms(65)
		mocks := []*models.Mock{m1, m2}
		mappings := map[string][]models.MockEntry{
			t1.Name: {{Name: "mock-1"}},
			t2.Name: {{Name: "mock-2"}},
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-answer-placed", cases, "test", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-answer-placed", cases, nil, true, mappings, mocks, nil)
		p.overlap.ensureMockIndex()
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got != 0 {
			t.Fatalf("answer-placed mock-1 (reqAt=5ms < T2.Start=20ms) forcedOwner = %d; want 0 (T1)", got)
		}
	})

	// 8d. Large connected chains (300 and 2,000 overlapping tests in one chain,
	// 10 concurrent at a time): both Step (1) and Step (2) must run cleanly.
	t.Run("large_chain_300_and_2000_tests_both_steps_run", func(t *testing.T) {
		for _, nTests := range []int{300, 2000} {
			t.Run(fmt.Sprintf("chain_%d", nTests), func(t *testing.T) {
				cases := make([]*models.TestCase, 0, nTests)
				mocks := make([]*models.Mock, 0, nTests)
				mappings := make(map[string][]models.MockEntry, nTests)
				// Sliding 10-wide overlap chain: test i is [i*10ms, i*10ms + 95ms],
				// with 1 call at [i*10ms + 2ms, i*10ms + 4ms].
				// Test 0's call at [2,4ms] fits ONLY test 0 -> cascades across
				// all nTests! Leave last pair ambiguous if needed; here test 0..n-1
				// each uniquely peel off, AND verify Step (2) hook runs when an
				// ambiguous pair sits at the end.
				for i := 0; i < nTests; i++ {
					tc := tmplCase(i+1, "shop.test", http.MethodPost, "/load", nil, `{"id":`+strconv.Itoa(i+1)+`}`, recorded(200, nil, "ok", nil))
					start := ms(float64(i * 10))
					end := ms(float64(i*10 + 95))
					tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = start, end
					cases = append(cases, tc)
					mName := fmt.Sprintf("mock-%d", i+1)
					at := ms(float64(i*10 + 2))
					res := ms(float64(i*10 + 4))
					if i == nTests-2 {
						// Make last two tests share an ambiguous pair so Step (2) runs too!
						at = ms(float64((nTests-1)*10 + 1))
						res = ms(float64((nTests-1)*10 + 2))
					}
					mk := recordedHTTPPostMock(mName, "shop.local", "/mark", `{"k":"m"}`, `{"ok":1}`, at)
					mk.Spec.ResTimestampMock = res
					mocks = append(mocks, mk)
					mappings[tc.Name] = []models.MockEntry{{Name: mName}}
				}
				step2Calls := 0
				step2 := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
					step2Calls++
					if len(openCalls) > 0 && len(openCalls[0].FitTestIdxs) > 0 {
						return map[int32]int{openCalls[0].MockIdx: openCalls[0].FitTestIdxs[0]}
					}
					return nil
				}
				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts-large", cases, "test", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				p.overlapAnswerEvidence = step2
				r.exact = p
				t0 := time.Now()
				r.planOverlapCandidatesWithCounts("ts-large", cases, nil, true, mappings, mocks, nil)
				elapsed := time.Since(t0)
				t.Logf("chain_%d: forced=%v step2Calls=%d elapsed=%v", nTests, p.overlap.hasForced, step2Calls, elapsed)
				if !p.overlap.hasForced {
					t.Fatalf("chain_%d: Step (1) did not force ownership on %d-test chain", nTests, nTests)
				}
				if step2Calls == 0 {
					t.Fatalf("chain_%d: Step (2) was not invoked on remaining open calls", nTests)
				}
			})
		}
	})

	// 8e. Set-level OverlapAnswerEvidenceFactory is invoked ONCE per set
	// and can hydrate slim on-disk mocks (IndexTestSetMocks) via models.WithPayloads.
	t.Run("set_level_factory_and_slim_mock_hydration", func(t *testing.T) {
		dir := t.TempDir()
		ctx := context.Background()
		outer := tmplCase(1, "shop.test", http.MethodPost, "/bothin", nil, `{"id":1}`, recorded(200, nil, "o", nil))
		inner := tmplCase(2, "shop.test", http.MethodPost, "/bothin", nil, `{"id":2}`, recorded(200, nil, "i", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(100)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(10), ms(90)
		cases := []*models.TestCase{outer, inner}

		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, spec := range []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(40), resT: ms(45)},
			{logical: "m2", sql: insertMark, reqT: ms(65), resT: ms(70)},
		} {
			if err := ys.InsertMock(ctx, mkSQL(spec.sql, spec.reqT, spec.resT, "perTest"), "ts-factory"); err != nil {
				t.Fatalf("InsertMock: %v", err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-factory", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		if len(loaded) != 2 || !loaded[0].PayloadOnDisk() || !loaded[1].PayloadOnDisk() {
			t.Fatalf("expected 2 slim on-disk mocks from IndexTestSetMocks")
		}
		factoryCalls := 0
		hydratedSQL := 0
		factory := func(allTests []*models.TestCase, allMocks []*models.Mock) OverlapAnswerEvidenceResolver {
			factoryCalls++
			if len(allTests) != 2 || len(allMocks) != 2 {
				t.Errorf("factory received tests=%d mocks=%d; want 2, 2", len(allTests), len(allMocks))
			}
			return func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
				raw := make([]*models.Mock, len(openCalls))
				for i, oc := range openCalls {
					raw[i] = oc.Mock
				}
				full, _, herr := models.WithPayloads(context.Background(), raw)
				if herr != nil {
					t.Errorf("WithPayloads: %v", herr)
					return nil
				}
				for _, fm := range full {
					if len(fm.Spec.MySQLRequests) > 0 {
						hydratedSQL++
					}
				}
				if len(openCalls) == 2 {
					return map[int32]int{openCalls[1].MockIdx: 1}
				}
				return nil
			}
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-factory", cases, "test", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		p.overlapAnswerEvidenceFactory = factory
		r.exact = p
		mappings := map[string][]models.MockEntry{
			outer.Name: {{Name: loaded[0].Name}},
			inner.Name: {{Name: loaded[1].Name}},
		}
		r.planOverlapCandidatesWithCounts("ts-factory", cases, nil, true, mappings, set.Filtered, set.Unfiltered)
		if factoryCalls != 1 {
			t.Fatalf("factory called %d times; want 1", factoryCalls)
		}
		if hydratedSQL != 2 {
			t.Fatalf("hydrated %d slim mocks via WithPayloads; want 2", hydratedSQL)
		}
		if !p.overlap.hasForced {
			t.Fatalf("expected factory resolver + Step 1 cascade to force ownership")
		}
	})

	// 8f. Step (2a) answer evidence re-enters after Step (2b) token-chain fixes
	// an open call, allowing higher-priority answer evidence to finish the rest.
	t.Run("step2a_reenters_after_step2b_fix", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodPost, "/a", nil, `{"id":1}`, recorded(200, nil, "1", nil))
		t2 := tmplCase(2, "shop.test", http.MethodPost, "/b", nil, `{"id":2}`, recorded(200, nil, "2", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
		cases := []*models.TestCase{t1, t2}
		m1 := recordedHTTPPostMock("mock-1", "svc.local", "/op", `{"k":1}`, `{"r":1}`, ms(10))
		m1.Spec.ResTimestampMock = ms(12)
		m2 := recordedHTTPPostMock("mock-2", "svc.local", "/op", `{"k":2}`, `{"r":2}`, ms(20))
		m2.Spec.ResTimestampMock = ms(22)
		m3 := recordedHTTPPostMock("mock-3", "svc.local", "/op", `{"k":3}`, `{"r":3}`, ms(30))
		m3.Spec.ResTimestampMock = ms(32)
		mocks := []*models.Mock{m1, m2, m3}

		ansCalls := 0
		tokCalls := 0
		ans := func(openCalls []OverlapOpenCall, fixedCalls []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
			ansCalls++
			// First call fixes mock-3 -> T1; second call (after Step 2b fixes mock-2)
			// sees mock-2 fixed and resolves remaining mock-1 -> T2.
			if ansCalls == 1 {
				for _, oc := range openCalls {
					if oc.Mock.Name == "mock-3" {
						return map[int32]int{oc.MockIdx: 0}
					}
				}
			}
			if len(fixedCalls) >= 2 {
				for _, oc := range openCalls {
					if oc.Mock.Name == "mock-1" {
						return map[int32]int{oc.MockIdx: 1}
					}
				}
			}
			return nil
		}
		tok := func(openCalls []OverlapOpenCall, fixedCalls []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
			tokCalls++
			if len(fixedCalls) == 1 {
				for _, oc := range openCalls {
					if oc.Mock.Name == "mock-2" {
						return map[int32]int{oc.MockIdx: 0}
					}
				}
			}
			return nil
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-reenter", cases, "test", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		p.overlapAnswerEvidence = ans
		p.overlapTokenChain = tok
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-reenter", cases, nil, true, nil, mocks, nil)

		p.overlap.ensureMockIndex()
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got != 1 {
			t.Fatalf("mock-1 forcedOwner = %d; want 1 (Step 2a re-entered after Step 2b)", got)
		}
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-2"])); got != 0 {
			t.Fatalf("mock-2 forcedOwner = %d; want 0 (fixed by Step 2b)", got)
		}
		if ansCalls < 2 || tokCalls < 1 {
			t.Fatalf("expected Step 2a re-entry after Step 2b; got ansCalls=%d tokCalls=%d", ansCalls, tokCalls)
		}
	})

	// 9. Bounds guard (deterministic maxTests and maxWorkSteps — never wall
	// clock): exceeding any bound falls back cleanly to today, never refuses,
	// logged once at debug level + one Info summary line per set.
	t.Run("bounds_guard_falls_back_never_refuses", func(t *testing.T) {
		r1 := tmplCase(1, "shop.test", http.MethodPost, "/mixed", nil, `{"id":1}`, recorded(200, nil, "1,3", nil))
		r2 := tmplCase(2, "shop.test", http.MethodPost, "/mixed", nil, `{"id":2}`, recorded(200, nil, "2", nil))
		r3 := tmplCase(3, "shop.test", http.MethodPost, "/mixed", nil, `{"id":3}`, recorded(200, nil, "4", nil))
		r1.HTTPReq.Timestamp, r1.HTTPResp.Timestamp = ms(0), ms(100.7)
		r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(23.2), ms(84.0)
		r3.HTTPReq.Timestamp, r3.HTTPResp.Timestamp = ms(63.8), ms(204.2)
		cases := []*models.TestCase{r1, r2, r3}
		specs := []mockSpec{
			{logical: "m1", sql: insertMark, reqT: ms(17.9), resT: ms(18.5)},
			{logical: "m2", sql: insertMark, reqT: ms(58.6), resT: ms(59.2)},
			{logical: "m3", sql: insertMark, reqT: ms(91.7), resT: ms(92.3)},
			{logical: "m4", sql: insertMark, reqT: ms(158.3), resT: ms(158.9)},
		}
		mappings := map[string][]string{
			r1.Name: {"m1", "m2"},
			r2.Name: {"m3"},
			r3.Name: {"m4"},
		}
		tightTests := &overlapExactMatchBounds{maxTests: 2, maxCalls: 8192, maxEdges: 65536, maxWorkSteps: 2_000_000}
		p, _, logs := loadAndPlan(t, "ts-bounds", cases, specs, mappings, nil, tightTests)
		if p.overlap.hasForced {
			t.Fatalf("exceeded maxTests bound still forced ownership; want fallback")
		}
		debugLogs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(debugLogs) != 1 {
			t.Fatalf("expected exactly 1 debug log for bound fallback, got %d: %+v", len(debugLogs), debugLogs)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(infoLogs) != 1 {
			t.Fatalf("expected exactly 1 info summary log for fallback set, got %d: %+v", len(infoLogs), infoLogs)
		}

		// Deterministic work-step bound: exhausts work steps cleanly without
		// wall-clock dependence.
		tightWork := &overlapExactMatchBounds{maxTests: 2048, maxCalls: 8192, maxEdges: 65536, maxWorkSteps: 2}
		pWork, _, logsWork := loadAndPlan(t, "ts-work-bound", cases, specs, mappings, nil, tightWork)
		if pWork.overlap.hasForced {
			t.Fatalf("exceeded maxWorkSteps bound still forced ownership; want deterministic fallback")
		}
		if n := len(logsWork.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()); n != 1 {
			t.Fatalf("expected 1 debug log for work_step_bound fallback, got %d", n)
		}
	})
}

// TestOverlapExactMatch_RunTestSet_Mixed_EndToEnd verifies the full
// Replayer.RunTestSet path with a real source: keploy test mappings.yaml,
// real MockManager, and real strict HTTP parser on the exact 4-call mixed
// scenario (17.9, 58.6, 91.7, 158.3 ms) under both KEPLOY_PROVEN=0 and 1.
func TestOverlapExactMatch_RunTestSet_Mixed_EndToEnd(t *testing.T) {
	const host = "overlap-mixed.local"
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 25, 14, 10, 0, 0, time.UTC)
			ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

			var instr *realExactHTTPInstr
			var execOrder []string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mixed", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					id := r.URL.Query().Get("id")
					execOrder = append(execOrder, id)
					calls := 1
					if id == "1" {
						calls = 2
					}
					var parts []string
					for c := 0; c < calls; c++ {
						status, body, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/mark", `{"k":"m"}`)
						if err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, "refused:"+err.Error())
							return
						}
						if status != http.StatusOK {
							w.WriteHeader(status)
							return
						}
						parts = append(parts, body)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, strings.Join(parts, "|"))
				})
			})

			r1 := tmplCase(1, app.addr, http.MethodPost, "/mixed?id=1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"seq":1}|{"seq":3}`, nil))
			r2 := tmplCase(2, app.addr, http.MethodPost, "/mixed?id=2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"seq":2}`, nil))
			r3 := tmplCase(3, app.addr, http.MethodPost, "/mixed?id=3", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"seq":4}`, nil))
			r1.HTTPReq.Timestamp, r1.HTTPResp.Timestamp = ms(0), ms(100.7)
			r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(23.2), ms(84.0)
			r3.HTTPReq.Timestamp, r3.HTTPResp.Timestamp = ms(63.8), ms(204.2)
			cases := []*models.TestCase{r1, r2, r3}

			mk := func(name, resp string, at, res time.Time) *models.Mock {
				m := recordedHTTPPostMock(name, host, "/mark", `{"k":"m"}`, resp, at)
				m.Spec.ResTimestampMock = res
				return m
			}
			mocks := []*models.Mock{
				mk("mock-1", `{"seq":1}`, ms(17.9), ms(18.5)),
				mk("mock-2", `{"seq":2}`, ms(58.6), ms(59.2)),
				mk("mock-3", `{"seq":3}`, ms(91.7), ms(92.3)),
				mk("mock-4", `{"seq":4}`, ms(158.3), ms(158.9)),
			}

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: r1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-2"}}},
						{ID: r2.Name, Mocks: []models.MockEntry{{Name: "mock-3"}}},
						{ID: r3.Name, Mocks: []models.MockEntry{{Name: "mock-4"}}},
					},
				},
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("%s failed: status=%s body=%q unconsumed=%+v",
						tc.Name, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
				}
			}
			if got := strings.Join(execOrder, ","); got != "1,2,3" {
				t.Fatalf("execution order = %q; want recorded \"1,2,3\" (no Step 3 reorder when Step 1 forces all)", got)
			}
		})
	}
}

// TestOverlapExactMatch_RunTestSet_RetryPassing_UngroupedForced exercises
// two overlapping tests making distinct (ungrouped, hasGroups=false) calls with
// exact mappings.yaml counts (hasForced=true) under --retry-passing-test.
// Both cycles must pass without losing forced recordings on cycle 2.
func TestOverlapExactMatch_RunTestSet_RetryPassing_UngroupedForced(t *testing.T) {
	const host = "overlap-retry-ungrouped.local"
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 25, 14, 15, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	var instr *realExactHTTPInstr
	callHits := map[string]int{}
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/profile", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			callHits["profile"]++
			status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/svc/profile")
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "refused:"+err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
		mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			callHits["orders"]++
			status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/svc/orders")
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "refused:"+err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
		mux.HandleFunc("/fail-trigger", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"trigger":"mismatch"}`)
		})
	})

	t1 := tmplCase(1, app.addr, http.MethodGet, "/profile", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"profile":"ok"}`, nil))
	t2 := tmplCase(2, app.addr, http.MethodGet, "/orders", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"orders":"ok"}`, nil))
	// t3 fails cycle 1 on purpose, causing RetryPassing to re-run passing t1 and t2.
	t3 := tmplCase(3, app.addr, http.MethodGet, "/fail-trigger", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"trigger":"expected"}`, nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(120)
	t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(500), ms(550)
	cases := []*models.TestCase{t1, t2, t3}

	m1 := recordedHTTPMock("mock-1", host, "/svc/profile", `{"profile":"ok"}`, ms(10))
	m1.Spec.ResTimestampMock = ms(12)
	m2 := recordedHTTPMock("mock-2", host, "/svc/orders", `{"orders":"ok"}`, ms(60))
	m2.Spec.ResTimestampMock = ms(62)
	mocks := []*models.Mock{m1, m2}

	h := newTmplHarness(t, &tmplConf{}, cases, nil)
	h.r.config.RetryPassing = true
	h.r.mockDB = &prMockDB{filtered: mocks}
	h.r.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}}},
				{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}}},
				{ID: t3.Name, Mocks: []models.MockEntry{}},
			},
		},
	}
	instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
	t.Cleanup(func() { instr.mm.Close() })
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

	h.run(t)

	for _, tc := range []*models.TestCase{t1, t2} {
		res := h.result(t, tc.Name)
		if res.Status != models.TestStatusPassed {
			t.Fatalf("%s failed under RetryPassing: status=%s body=%q unconsumed=%+v",
				tc.Name, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
		}
	}
	if h.r.exact.overlap.hasGroups || !h.r.exact.overlap.hasForced {
		t.Fatalf("expected hasGroups=false hasForced=true; got hasGroups=%v hasForced=%v",
			h.r.exact.overlap.hasGroups, h.r.exact.overlap.hasForced)
	}
	if callHits["profile"] < 2 || callHits["orders"] < 2 {
		t.Fatalf("expected RetryPassing to run multiple cycles; got hits=%+v", callHits)
	}
}

// TestOverlapExactMatch_RunTestSet_LazyOAuthTokenPostReordered reproduces the
// once-per-process lazy OAuth token POST scenario where partial forcing moves
// the forced owner A behind B and C: because A IS selected and still to run,
// A's forced in-window token POST must still be offered dead last to B so B
// populates the process cache and all three tests pass (3/3 green).
func TestOverlapExactMatch_RunTestSet_LazyOAuthTokenPostReordered(t *testing.T) {
	const host = "oauth-lazy.local"
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
			ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

			var (
				instr       *realExactHTTPInstr
				cachedToken string
			)
			ensureToken := func(ctx context.Context) (string, error) {
				if cachedToken != "" {
					return cachedToken, nil
				}
				status, body, err := instr.callUpstreamPostThroughStrictHTTP(ctx, host, "/oauth/token", `grant_type=client_credentials`)
				if err != nil || status != http.StatusOK {
					return "", fmt.Errorf("token status=%d err=%v", status, err)
				}
				cachedToken = body
				return cachedToken, nil
			}

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					if _, err := ensureToken(r.Context()); err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, err.Error())
						return
					}
					s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					if e1 != nil || s1 != http.StatusOK || e2 != nil || s2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v %d/%v", s1, e1, s2, e2))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, b1+"|"+b2)
				})
				mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					if _, err := ensureToken(r.Context()); err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, err.Error())
						return
					}
					s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/other", `{"op":"other"}`)
					if err != nil || s != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("other err %d/%v", s, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, b)
				})
				mux.HandleFunc("/c", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					if _, err := ensureToken(r.Context()); err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, err.Error())
						return
					}
					s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					if err != nil || s != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, b)
				})
			})

			tA := tmplCase(1, app.addr, http.MethodPost, "/a", nil, `{"id":"A"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}|{"ok":true}`, nil))
			tB := tmplCase(2, app.addr, http.MethodPost, "/b", nil, `{"id":"B"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"done":true}`, nil))
			tC := tmplCase(3, app.addr, http.MethodPost, "/c", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
			tA.HTTPReq.Timestamp, tA.HTTPResp.Timestamp = ms(0), ms(200)
			tB.HTTPReq.Timestamp, tB.HTTPResp.Timestamp = ms(20), ms(230)
			tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(50), ms(150)
			cases := []*models.TestCase{tA, tB, tC}

			mkPost := func(name, path, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
				m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqT)
				m.Spec.ResTimestampMock = resT
				return m
			}
			mocks := []*models.Mock{
				mkPost("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-1"}`, ms(25), ms(30)),
				mkPost("mock-2", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(60), ms(65)),
				mkPost("mock-3", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(70), ms(75)),
				mkPost("mock-4", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(170), ms(175)),
				mkPost("mock-5", "/other", `{"op":"other"}`, `{"done":true}`, ms(210), ms(215)),
			}

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: tA.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-2"}, {Name: "mock-4"}}},
						{ID: tB.Name, Mocks: []models.MockEntry{{Name: "mock-5"}}},
						{ID: tC.Name, Mocks: []models.MockEntry{{Name: "mock-3"}}},
					},
				},
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("%s (proven=%s) failed: status=%s body=%q unconsumed=%+v",
						tc.Name, proven, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
				}
			}
		})
	}
}

// TestOverlapExactMatch_RunTestSet_InnerBeforeOuterLazyTokenPreWindow verifies
// that when inner-first runs inner C [25,90] before earlier-started outer O
// [0,100], O's ungrouped lazy token POST made at 5-8ms (before C's window) is
// still offered dead last to C so C warms the cache and both tests pass, both
// with and without mappings.yaml.
func TestOverlapExactMatch_RunTestSet_InnerBeforeOuterLazyTokenPreWindow(t *testing.T) {
	const host = "oauth-prewin.local"
	for _, withMap := range []bool{false, true} {
		name := "nomap"
		if withMap {
			name = "withmap"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			base := time.Date(2026, 12, 25, 18, 5, 0, 0, time.UTC)
			ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

			var (
				instr       *realExactHTTPInstr
				cachedToken string
			)
			ensureToken := func(ctx context.Context) error {
				if cachedToken != "" {
					return nil
				}
				st, body, err := instr.callUpstreamPostThroughStrictHTTP(ctx, host, "/oauth/token", `grant_type=client_credentials`)
				if err != nil || st != http.StatusOK {
					return fmt.Errorf("token status=%d err=%v", st, err)
				}
				cachedToken = body
				return nil
			}
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					if err := ensureToken(r.Context()); err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, err.Error())
						return
					}
					s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					if e1 != nil || s1 != http.StatusOK || e2 != nil || s2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v %d/%v", s1, e1, s2, e2))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, b1+"|"+b2)
				})
				mux.HandleFunc("/inner", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					if err := ensureToken(r.Context()); err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, err.Error())
						return
					}
					s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					if err != nil || s != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, b)
				})
			})

			tO := tmplCase(1, app.addr, http.MethodPost, "/outer", nil, `{"id":"O"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}|{"ok":true}`, nil))
			tC := tmplCase(2, app.addr, http.MethodPost, "/inner", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
			tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
			tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
			cases := []*models.TestCase{tO, tC}

			mkPost := func(name, path, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
				m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqT)
				m.Spec.ResTimestampMock = resT
				return m
			}
			mocks := []*models.Mock{
				mkPost("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-prewin"}`, ms(5), ms(8)),
				mkPost("mock-2", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(30), ms(32)),
				mkPost("mock-3", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(40), ms(42)),
				mkPost("mock-4", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(95), ms(97)),
			}

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			if withMap {
				h.r.mappingDB = &shMappingDB{
					prMappingDB: &prMappingDB{},
					mapping: &models.Mapping{
						TestSetID: "test-set-0",
						Source:    models.MappingSourceKeployTest,
						TestCases: []models.MappedTestCase{
							{ID: tO.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-2"}, {Name: "mock-4"}}},
							{ID: tC.Name, Mocks: []models.MockEntry{{Name: "mock-3"}}},
						},
					},
				}
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
						tc.Name, name, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
				}
			}
		})
	}
}

// TestOverlapExactMatch_RunTestSet_SingleflightUngroupedGetTakenByInner verifies
// that when inner C runs first and consumes an ungrouped GET recording owned by
// outer O (e.g. Go singleflight with no cache), O still retains that recording
// in its Concurrent view so ColdCacheReadPool serves O's GET via AllowNames.
func TestOverlapExactMatch_RunTestSet_SingleflightUngroupedGetTakenByInner(t *testing.T) {
	const host = "singleflight.local"
	for _, withMap := range []bool{false, true} {
		name := "nomap"
		if withMap {
			name = "withmap"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			base := time.Date(2026, 12, 25, 18, 10, 0, 0, time.UTC)
			ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					sg, bg, eg := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
					if eg != nil || sg != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("cfg err %d/%v", sg, eg))
						return
					}
					s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					if e1 != nil || s1 != http.StatusOK || e2 != nil || s2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v %d/%v", s1, e1, s2, e2))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, bg+"|"+b1+"|"+b2)
				})
				mux.HandleFunc("/inner", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					sg, bg, eg := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
					if eg != nil || sg != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("cfg err %d/%v", sg, eg))
						return
					}
					s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
					if err != nil || s != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, bg+"|"+b)
				})
			})

			tO := tmplCase(1, app.addr, http.MethodPost, "/outer", nil, `{"id":"O"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"cfg":"v1"}|{"ok":true}|{"ok":true}`, nil))
			tC := tmplCase(2, app.addr, http.MethodPost, "/inner", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"cfg":"v1"}|{"ok":true}`, nil))
			tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
			tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
			cases := []*models.TestCase{tO, tC}

			mCfg := recordedHTTPMock("mock-1", host, "/config", `{"cfg":"v1"}`, ms(30))
			mCfg.Spec.ResTimestampMock = ms(32)
			mkPost := func(name, path, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
				m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqT)
				m.Spec.ResTimestampMock = resT
				return m
			}
			mocks := []*models.Mock{
				mCfg,
				mkPost("mock-2", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(50), ms(52)),
				mkPost("mock-3", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(60), ms(62)),
				mkPost("mock-4", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(95), ms(97)),
			}

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			if withMap {
				h.r.mappingDB = &shMappingDB{
					prMappingDB: &prMappingDB{},
					mapping: &models.Mapping{
						TestSetID: "test-set-0",
						Source:    models.MappingSourceKeployTest,
						TestCases: []models.MappedTestCase{
							{ID: tO.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-2"}, {Name: "mock-4"}}},
							{ID: tC.Name, Mocks: []models.MockEntry{{Name: "mock-3"}}},
						},
					},
				}
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			// Wire ColdCacheReadPool source & ownership just like production
			// pkg/service/agent/exact_proven.go so ColdCacheSet.AllowNames is
			// exercised end-to-end when O asks for its taken GET /config.
			instr.mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
				wantKey := make(map[string]struct{}, len(keys))
				for _, k := range keys {
					wantKey[k] = struct{}{}
				}
				for _, mk := range mocks {
					if mk.Kind != kind {
						continue
					}
					for _, k := range models.RequestKeys(mk) {
						if _, ok := wantKey[k]; ok {
							mCopy := mk
							if !visit(agent.ColdCacheEntry{
								Name:       mCopy.Name,
								RecordedAt: mCopy.Spec.ReqTimestampMock,
								Key:        k,
								Load:       func() (*models.Mock, error) { return mCopy, nil },
							}) {
								return nil
							}
							break
						}
					}
				}
				return nil
			})
			instr.mm.SetColdCacheOwners(
				map[string]string{
					"mock-1": tO.Name,
					"mock-2": tO.Name,
					"mock-3": tC.Name,
					"mock-4": tO.Name,
				},
				[]string{tO.Name, tC.Name},
				nil,
				false,
			)
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
						tc.Name, name, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
				}
			}
		})
	}
}

// BenchmarkOverlapPlan_49Tests_ExactMatch measures set preparation time on a
// 49-test overlapping set (16 mixed-style 3-test components + 1 standalone)
// without vs with Step (1) exact-count matching to enforce the <= 1.05x bar.
func BenchmarkOverlapPlan_49Tests_ExactMatch(b *testing.B) {
	base := time.Date(2026, 12, 25, 14, 20, 0, 0, time.UTC)
	cases := make([]*models.TestCase, 0, 49)
	mocks := make([]*models.Mock, 0, 65)
	mappingCounts := make(map[string][]models.MockEntry, 49)

	mockSeq := 1
	for g := 0; g < 16; g++ {
		off := time.Duration(g) * time.Second
		ms := func(v float64) time.Time { return base.Add(off + time.Duration(v*float64(time.Millisecond))) }
		r1 := tmplCase(g*3+1, "shop.test", http.MethodPost, "/mixed", nil, `{"id":`+strconv.Itoa(g*3+1)+`}`, recorded(200, nil, "1,3", nil))
		r2 := tmplCase(g*3+2, "shop.test", http.MethodPost, "/mixed", nil, `{"id":`+strconv.Itoa(g*3+2)+`}`, recorded(200, nil, "2", nil))
		r3 := tmplCase(g*3+3, "shop.test", http.MethodPost, "/mixed", nil, `{"id":`+strconv.Itoa(g*3+3)+`}`, recorded(200, nil, "4", nil))
		r1.HTTPReq.Timestamp, r1.HTTPResp.Timestamp = ms(0), ms(100.7)
		r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(23.2), ms(84.0)
		r3.HTTPReq.Timestamp, r3.HTTPResp.Timestamp = ms(63.8), ms(204.2)
		cases = append(cases, r1, r2, r3)

		var names [4]string
		times := [][2]float64{{17.9, 18.5}, {58.6, 59.2}, {91.7, 92.3}, {158.3, 158.9}}
		for k, tm := range times {
			name := fmt.Sprintf("mock-%d", mockSeq)
			mockSeq++
			names[k] = name
			m := recordedHTTPPostMock(name, "shop.local", "/mark", `{"k":"m"}`, `{"seq":`+strconv.Itoa(k+1)+`}`, ms(tm[0]))
			m.Spec.ResTimestampMock = ms(tm[1])
			mocks = append(mocks, m)
		}
		mappingCounts[r1.Name] = []models.MockEntry{{Name: names[0]}, {Name: names[1]}}
		mappingCounts[r2.Name] = []models.MockEntry{{Name: names[2]}}
		mappingCounts[r3.Name] = []models.MockEntry{{Name: names[3]}}
	}
	// 49th standalone test
	t49 := tmplCase(49, "shop.test", http.MethodPost, "/mixed", nil, `{"id":49}`, recorded(200, nil, "ok", nil))
	t49.HTTPReq.Timestamp, t49.HTTPResp.Timestamp = base.Add(17*time.Second), base.Add(17*time.Second+50*time.Millisecond)
	cases = append(cases, t49)
	m49 := recordedHTTPPostMock(fmt.Sprintf("mock-%d", mockSeq), "shop.local", "/mark", `{"k":"m"}`, `{"seq":49}`, base.Add(17*time.Second+10*time.Millisecond))
	m49.Spec.ResTimestampMock = base.Add(17*time.Second + 12*time.Millisecond)
	mocks = append(mocks, m49)
	mappingCounts[t49.Name] = []models.MockEntry{{Name: m49.Name}}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts-bench-49", cases, "bench", nil, mocks, nil)

	b.Run("without_exact_match", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			wm2, worker2, _ := r.windowOwnershipOf("ts-bench-49", cases, "bench", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm2, worker2, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidatesWithCounts("ts-bench-49", cases, nil, true, nil, mocks, nil)
			_ = p.orderOverlapTests(cases)
		}
	})
	b.Run("with_exact_match", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			wm2, worker2, _ := r.windowOwnershipOf("ts-bench-49", cases, "bench", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm2, worker2, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidatesWithCounts("ts-bench-49", cases, nil, true, mappingCounts, mocks, nil)
			_ = p.orderOverlapTests(cases)
		}
	})
	_ = wm
	_ = worker
}

// TestOverlapExactMatch_QueueDeliveryNotLentToReorderedInner verifies that an
// outer test's message delivery / answer-placed pop recording (e.g. Redis BRPOP,
// Kafka Fetch, SQS ReceiveMessage) is NEVER lent to a reordered inner test via
// the pre-window or selected-forced fallback lists (both with and without mappings).
func TestOverlapExactMatch_QueueDeliveryNotLentToReorderedInner(t *testing.T) {
	unregister := models.RegisterAnswerPlaced(models.GENERIC, func(m *models.Mock) bool {
		return m != nil && m.Spec.Metadata["operation"] == "BRPOPTest"
	})
	t.Cleanup(unregister)

	base := time.Date(2026, 12, 25, 18, 20, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	for _, withMap := range []bool{false, true} {
		name := "nomap"
		if withMap {
			name = "withmap"
		}
		t.Run(name, func(t *testing.T) {
			tO := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, `{"id":1}`, recorded(200, nil, "ok", nil))
			tC := tmplCase(2, "shop.test", http.MethodGet, "/report", nil, "", recorded(200, nil, "ok", nil))
			tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
			tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
			cases := []*models.TestCase{tO, tC}

			// Pre-window answer-placed BRPOP at 8ms + in-window forced message delivery at 35ms.
			mPrePop := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    "mock-pre-brpop",
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": "BRPOPTest"},
					ReqTimestampMock: ms(4),
					ResTimestampMock: ms(8),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			}
			mInPop := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    "mock-in-brpop",
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": "BRPOPTest"},
					ReqTimestampMock: ms(5),
					ResTimestampMock: ms(35),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			}
			mAfterPop := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    "mock-after-brpop",
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": "BRPOPTest"},
					ReqTimestampMock: ms(70),
					ResTimestampMock: ms(95),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			}
			mkAudit := func(mName string, at, res time.Time) *models.Mock {
				m := recordedHTTPPostMock(mName, "audit.local", "/audit", `{"op":"audit"}`, `{"ok":true}`, at)
				m.Spec.ResTimestampMock = res
				return m
			}
			mocks := []*models.Mock{
				mPrePop,
				mkAudit("mock-audit-1", ms(30), ms(32)),
				mInPop,
				mkAudit("mock-audit-2", ms(40), ms(42)),
				mAfterPop,
				mkAudit("mock-audit-3", ms(95), ms(97)),
			}

			var mappings map[string][]models.MockEntry
			if withMap {
				mappings = map[string][]models.MockEntry{
					tO.Name: {{Name: "mock-pre-brpop"}, {Name: "mock-audit-1"}, {Name: "mock-in-brpop"}, {Name: "mock-after-brpop"}, {Name: "mock-audit-3"}},
					tC.Name: {{Name: "mock-audit-2"}},
				}
			}
			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("ts-queue-nolend", cases, "test", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidatesWithCounts("ts-queue-nolend", cases, nil, true, mappings, mocks, nil)

			p.noteOverlapBegin(tC.Name)
			candsC := append(append([]string(nil), p.ownedServing(tC.Name)...), p.concurrentServing(tC.Name)...)
			hasInPop := false
			for _, c := range candsC {
				if c == "mock-pre-brpop" || c == "mock-after-brpop" {
					t.Fatalf("%s: out-of-window delivery %s was lent to reordered inner C; cands=%v", name, c, candsC)
				}
				if c == "mock-in-brpop" {
					hasInPop = true
				}
			}
			if withMap && hasInPop {
				t.Fatalf("%s: explicitly mapped forced delivery mock-in-brpop was lent to inner C; cands=%v", name, candsC)
			}
			if !withMap && !hasInPop {
				t.Fatalf("%s: unmapped delivery answered inside C (35ms in [25,90]) should be visible to C; cands=%v", name, candsC)
			}
		})
	}
}

// TestOverlapExactMatch_RunTestSet_PreWindowGroupedAndOver16Triggers exercises
// the three grouped/cap pre-window lazy-cache triggers through RunTestSet in
// both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1, with and without mappings.yaml:
//   - Trigger A: two parallel initial tests both fetch POST /oauth/token (grouped).
//   - Trigger B: DynamoDB-style POST config row beside 8 same-path POST calls in C.
//   - Trigger C: 17 distinct SELECTs before POST /oauth/token in O (past cap 16).
func TestOverlapExactMatch_RunTestSet_PreWindowGroupedAndOver16Triggers(t *testing.T) {
	base := time.Date(2026, 12, 25, 18, 25, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkPost := func(name, host, path, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqT)
		m.Spec.ResTimestampMock = resT
		return m
	}

	// Trigger A: O1 [0,110] + O2 [2,100] each fetch POST /oauth/token (grouped),
	// C [25,90] runs first on cold cache and needs POST /oauth/token.
	t.Run("trigger_a_two_parallel_token_fetches_grouped", func(t *testing.T) {
		const host = "trigger-a.local"
		for _, proven := range []string{"0", "1"} {
			for _, withMap := range []bool{false, true} {
				label := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
				t.Run(label, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					var (
						instr       *realExactHTTPInstr
						cachedToken string
					)
					ensureToken := func(ctx context.Context) error {
						if cachedToken != "" {
							return nil
						}
						st, body, err := instr.callUpstreamPostThroughStrictHTTP(ctx, host, "/oauth/token", `grant_type=client_credentials`)
						if err != nil || st != http.StatusOK {
							return fmt.Errorf("token status=%d err=%v", st, err)
						}
						cachedToken = body
						return nil
					}
					app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
						handle := func(tag string) http.HandlerFunc {
							return func(w http.ResponseWriter, r *http.Request) {
								a.record(r)
								if err := ensureToken(r.Context()); err != nil {
									w.WriteHeader(http.StatusBadGateway)
									_, _ = io.WriteString(w, err.Error())
									return
								}
								s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"who":"`+tag+`"}`)
								if err != nil || s != http.StatusOK {
									w.WriteHeader(http.StatusBadGateway)
									_, _ = io.WriteString(w, fmt.Sprintf("audit %s err %d/%v", tag, s, err))
									return
								}
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusOK)
								_, _ = io.WriteString(w, b)
							}
						}
						mux.HandleFunc("/report", handle("o1"))
						mux.HandleFunc("/orders", handle("o2"))
						mux.HandleFunc("/me", handle("c"))
					})

					tO1 := tmplCase(1, app.addr, http.MethodPost, "/report", nil, `{"id":"O1"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":"o1"}`, nil))
					tO2 := tmplCase(2, app.addr, http.MethodPost, "/orders", nil, `{"id":"O2"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":"o2"}`, nil))
					tC := tmplCase(3, app.addr, http.MethodPost, "/me", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":"c"}`, nil))
					tO1.HTTPReq.Timestamp, tO1.HTTPResp.Timestamp = ms(0), ms(110)
					tO2.HTTPReq.Timestamp, tO2.HTTPResp.Timestamp = ms(2), ms(100)
					tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
					cases := []*models.TestCase{tO1, tO2, tC}

					mocks := []*models.Mock{
						mkPost("mock-1", host, "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-a"}`, ms(5), ms(8)),
						mkPost("mock-2", host, "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-a"}`, ms(6), ms(9)),
						mkPost("mock-3", host, "/audit", `{"who":"c"}`, `{"a":"c"}`, ms(80), ms(82)),
						mkPost("mock-4", host, "/audit", `{"who":"o2"}`, `{"a":"o2"}`, ms(95), ms(97)),
						mkPost("mock-5", host, "/audit", `{"who":"o1"}`, `{"a":"o1"}`, ms(105), ms(107)),
					}
					h := newTmplHarness(t, &tmplConf{}, cases, nil)
					h.r.mockDB = &prMockDB{filtered: mocks}
					if withMap {
						h.r.mappingDB = &shMappingDB{
							prMappingDB: &prMappingDB{},
							mapping: &models.Mapping{
								TestSetID: "test-set-0",
								Source:    models.MappingSourceKeployTest,
								TestCases: []models.MappedTestCase{
									{ID: tO1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-5"}}},
									{ID: tO2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}, {Name: "mock-4"}}},
									{ID: tC.Name, Mocks: []models.MockEntry{{Name: "mock-3"}}},
								},
							},
						}
					}
					instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
					t.Cleanup(func() { instr.mm.Close() })
					instr.cases = cases
					h.r.instrumentation = instr
					h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

					h.run(t)

					for _, tc := range cases {
						res := h.result(t, tc.Name)
						if res.Res.StatusCode != http.StatusOK {
							t.Fatalf("%s (%s) refused/wrong status: status=%s code=%d body=%q",
								tc.Name, label, res.Status, res.Res.StatusCode, res.Res.Body)
						}
						if proven == "0" && res.Status != models.TestStatusPassed {
							t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
								tc.Name, label, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
						}
						if proven == "1" && res.Status != models.TestStatusPassed {
							// Under KEPLOY_PROVEN=1 (--assert-dependencies), the
							// second raced token recording (mock-2) is legitimately
							// never made during sequential replay once C caches mock-1.
							if len(res.FailureInfo.UnconsumedMocks) != 1 || res.FailureInfo.UnconsumedMocks[0].Name != "mock-2" {
								t.Fatalf("%s (%s) failed for unexpected reason: status=%s body=%q unconsumed=%+v",
									tc.Name, label, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
							}
						}
					}
				})
			}
		}
	})

	// Trigger B: O [0,100] calls POST /ddb (config row) at 5ms and /put at 95ms;
	// C [25,90] calls 8 POST /ddb (order lines, >=8 free in-window so fallback
	// stays off!) + /put at 80ms. C runs first and needs the config POST /ddb.
	t.Run("trigger_b_grouped_config_row_with_8_same_shape_in_window", func(t *testing.T) {
		const host = "trigger-b.local"
		for _, proven := range []string{"0", "1"} {
			for _, withMap := range []bool{false, true} {
				label := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
				t.Run(label, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					var (
						instr  *realExactHTTPInstr
						cfgVal string
					)
					ensureCfg := func(ctx context.Context) error {
						if cfgVal != "" {
							return nil
						}
						st, body, err := instr.callUpstreamPostThroughStrictHTTP(ctx, host, "/ddb", `{"table":"cfg"}`)
						if err != nil || st != http.StatusOK {
							return fmt.Errorf("cfg status=%d err=%v", st, err)
						}
						cfgVal = body
						return nil
					}
					app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
						mux.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
							a.record(r)
							if err := ensureCfg(r.Context()); err != nil {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, err.Error())
								return
							}
							s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/put", `{"op":"put"}`)
							if err != nil || s != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("put err %d/%v", s, err))
								return
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, b)
						})
						mux.HandleFunc("/inner", func(w http.ResponseWriter, r *http.Request) {
							a.record(r)
							if err := ensureCfg(r.Context()); err != nil {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, err.Error())
								return
							}
							for i := 1; i <= 8; i++ {
								s, _, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/ddb", fmt.Sprintf(`{"line":%d}`, i))
								if err != nil || s != http.StatusOK {
									w.WriteHeader(http.StatusBadGateway)
									_, _ = io.WriteString(w, fmt.Sprintf("line %d err %d/%v", i, s, err))
									return
								}
							}
							s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/put", `{"op":"put"}`)
							if err != nil || s != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("put err %d/%v", s, err))
								return
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, b)
						})
					})

					tO := tmplCase(1, app.addr, http.MethodPost, "/outer", nil, `{"id":"O"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
					tC := tmplCase(2, app.addr, http.MethodPost, "/inner", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
					tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
					tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
					cases := []*models.TestCase{tO, tC}

					mocks := []*models.Mock{
						mkPost("mock-cfg", host, "/ddb", `{"table":"cfg"}`, `{"cfg":1}`, ms(5), ms(7)),
					}
					cEntries := make([]models.MockEntry, 0, 9)
					for i := 1; i <= 8; i++ {
						mName := fmt.Sprintf("mock-line-%d", i)
						tAt := ms(float64(30 + i*4))
						mocks = append(mocks, mkPost(mName, host, "/ddb", fmt.Sprintf(`{"line":%d}`, i), `{"row":1}`, tAt, tAt.Add(time.Millisecond)))
						cEntries = append(cEntries, models.MockEntry{Name: mName})
					}
					mocks = append(mocks,
						mkPost("mock-put-c", host, "/put", `{"op":"put"}`, `{"ok":true}`, ms(80), ms(82)),
						mkPost("mock-put-o", host, "/put", `{"op":"put"}`, `{"ok":true}`, ms(95), ms(97)),
					)
					cEntries = append(cEntries, models.MockEntry{Name: "mock-put-c"})

					h := newTmplHarness(t, &tmplConf{}, cases, nil)
					h.r.mockDB = &prMockDB{filtered: mocks}
					if withMap {
						h.r.mappingDB = &shMappingDB{
							prMappingDB: &prMappingDB{},
							mapping: &models.Mapping{
								TestSetID: "test-set-0",
								Source:    models.MappingSourceKeployTest,
								TestCases: []models.MappedTestCase{
									{ID: tO.Name, Mocks: []models.MockEntry{{Name: "mock-cfg"}, {Name: "mock-put-o"}}},
									{ID: tC.Name, Mocks: cEntries},
								},
							},
						}
					}
					instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
					t.Cleanup(func() { instr.mm.Close() })
					instr.cases = cases
					h.r.instrumentation = instr
					h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

					h.run(t)

					for _, tc := range cases {
						res := h.result(t, tc.Name)
						if res.Status != models.TestStatusPassed {
							t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
								tc.Name, label, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
						}
					}
				})
			}
		}
	})

	// Trigger C: O [0,100] makes 17 distinct GET calls before POST /oauth/token
	// at 22ms (past the old 16-item cap); C [25,90] runs first and needs token.
	t.Run("trigger_c_token_after_17_earlier_calls", func(t *testing.T) {
		const host = "trigger-c.local"
		for _, proven := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				var (
					instr       *realExactHTTPInstr
					cachedToken string
				)
				ensureToken := func(ctx context.Context) error {
					if cachedToken != "" {
						return nil
					}
					st, body, err := instr.callUpstreamPostThroughStrictHTTP(ctx, host, "/oauth/token", `grant_type=client_credentials`)
					if err != nil || st != http.StatusOK {
						return fmt.Errorf("token status=%d err=%v", st, err)
					}
					cachedToken = body
					return nil
				}
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						for i := 1; i <= 17; i++ {
							s, _, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, fmt.Sprintf("/pre/%d", i))
							if err != nil || s != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("pre %d err %d/%v", i, s, err))
								return
							}
						}
						if err := ensureToken(r.Context()); err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, err.Error())
							return
						}
						s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
						s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
						if e1 != nil || s1 != http.StatusOK || e2 != nil || s2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v %d/%v", s1, e1, s2, e2))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b1+"|"+b2)
					})
					mux.HandleFunc("/inner", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						if err := ensureToken(r.Context()); err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, err.Error())
							return
						}
						s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
						if err != nil || s != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b)
					})
				})

				tO := tmplCase(1, app.addr, http.MethodPost, "/outer", nil, `{"id":"O"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}|{"ok":true}`, nil))
				tC := tmplCase(2, app.addr, http.MethodPost, "/inner", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
				tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
				tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
				cases := []*models.TestCase{tO, tC}

				mocks := make([]*models.Mock, 0, 21)
				for i := 1; i <= 17; i++ {
					m := recordedHTTPMock(fmt.Sprintf("mock-pre-%d", i), host, fmt.Sprintf("/pre/%d", i), `{"ok":1}`, ms(float64(i)))
					m.Spec.ResTimestampMock = ms(float64(i) + 0.5)
					mocks = append(mocks, m)
				}
				mocks = append(mocks,
					mkPost("mock-tok", host, "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-18"}`, ms(20), ms(22)),
					mkPost("mock-audit-1", host, "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(30), ms(32)),
					mkPost("mock-audit-2", host, "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(40), ms(42)),
					mkPost("mock-audit-3", host, "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(95), ms(97)),
				)

				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.mockDB = &prMockDB{filtered: mocks}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				for _, tc := range cases {
					res := h.result(t, tc.Name)
					if res.Status != models.TestStatusPassed {
						t.Fatalf("%s (proven=%s) failed: status=%s body=%q unconsumed=%+v",
							tc.Name, proven, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
					}
				}
			})
		}
	})

	// Trigger A (gRPC): two parallel initial gRPC config calls in O1/O2 form one
	// exact group; reordered inner C is offered one unused pre-window gRPC mock.
	t.Run("trigger_a_grpc_config_grouped_offered_last", func(t *testing.T) {
		tO1 := tmplCase(1, "shop.test", http.MethodPost, "/report", nil, `{"id":"O1"}`, recorded(200, nil, "o1", nil))
		tO2 := tmplCase(2, "shop.test", http.MethodPost, "/orders", nil, `{"id":"O2"}`, recorded(200, nil, "o2", nil))
		tC := tmplCase(3, "shop.test", http.MethodPost, "/me", nil, `{"id":"C"}`, recorded(200, nil, "c", nil))
		tO1.HTTPReq.Timestamp, tO1.HTTPResp.Timestamp = ms(0), ms(110)
		tO2.HTTPReq.Timestamp, tO2.HTTPResp.Timestamp = ms(2), ms(100)
		tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
		cases := []*models.TestCase{tO1, tO2, tC}

		mkGRPC := func(name string, reqT, resT time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GRPC_EXPORT,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"},
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/cfg.Service/GetConfig", ":authority": "cfg.local"}},
						Body:    models.GrpcLengthPrefixedMessage{DecodedData: `{"env":"prod"}`},
					},
					GRPCResp: &models.GrpcResp{
						Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"flag":true}`},
					},
					ReqTimestampMock: reqT,
					ResTimestampMock: resT,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			}
		}
		mocks := []*models.Mock{
			mkGRPC("mock-grpc-1", ms(5), ms(8)),
			mkGRPC("mock-grpc-2", ms(6), ms(9)),
			mkPost("mock-audit-c", "audit.local", "/audit", `{"who":"c"}`, `{"a":"c"}`, ms(80), ms(82)),
			mkPost("mock-audit-o2", "audit.local", "/audit", `{"who":"o2"}`, `{"a":"o2"}`, ms(95), ms(97)),
			mkPost("mock-audit-o1", "audit.local", "/audit", `{"who":"o1"}`, `{"a":"o1"}`, ms(105), ms(107)),
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-grpc-trigger-a", cases, "test", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-grpc-trigger-a", cases, nil, true, nil, mocks, nil)

		p.noteOverlapBegin(tC.Name)
		candsC := append(append([]string(nil), p.ownedServing(tC.Name)...), p.concurrentServing(tC.Name)...)
		found := 0
		for _, c := range candsC {
			if c == "mock-grpc-1" || c == "mock-grpc-2" {
				found++
			}
		}
		if found != 2 {
			t.Fatalf("expected both unused pre-window gRPC config mocks offered last to C; got found=%d cands=%v", found, candsC)
		}
	})
}

// TestOverlapExactMatch_Scale5000_PreWindowSpanningOuter verifies that one long
// unfinished outer test spanning 5,000 short tests (20,000 recordings) stays
// fast with the uncapped bitset-backed pre-window exactGroup lookup.
func TestOverlapExactMatch_Scale5000_PreWindowSpanningOuter(t *testing.T) {
	const (
		nShort = 5000
		perT   = 4
	)
	base := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)
	cases := make([]*models.TestCase, 0, nShort+1)
	mocks := make([]*models.Mock, 0, nShort*perT+1)

	span := tmplCase(1, "shop.test", http.MethodGet, "/stream", nil, "", recorded(200, nil, "ok", nil))
	span.HTTPReq.Timestamp = base
	span.HTTPResp.Timestamp = base.Add(time.Duration(nShort+10) * time.Millisecond)
	cases = append(cases, span)

	mTok := recordedHTTPPostMock("mock-tok", "auth.local", "/oauth/token", `grant=cc`, `{"tok":"1"}`, base.Add(100*time.Microsecond))
	mTok.Spec.ResTimestampMock = base.Add(200 * time.Microsecond)
	mocks = append(mocks, mTok)

	for i := 0; i < nShort; i++ {
		st := base.Add(time.Duration(i+1) * time.Millisecond)
		tc := tmplCase(i+2, "shop.test", http.MethodPost, "/op", nil, `{"i":1}`, recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = st
		tc.HTTPResp.Timestamp = st.Add(900 * time.Microsecond)
		cases = append(cases, tc)
		for j := 0; j < perT; j++ {
			at := st.Add(time.Duration(j*100+100) * time.Microsecond)
			m := recordedHTTPPostMock(fmt.Sprintf("mock-%d-%d", i, j), "svc.local", "/audit", `{"op":"a"}`, `{"ok":1}`, at)
			m.Spec.ResTimestampMock = at.Add(50 * time.Microsecond)
			mocks = append(mocks, m)
		}
	}

	t0 := time.Now()
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts-scale-5000-prewin", cases, "test", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidatesWithCounts("ts-scale-5000-prewin", cases, nil, true, nil, mocks, nil)

	for i := 0; i < nShort; i++ {
		tc := cases[i+1]
		p.noteOverlapBegin(tc.Name)
		cands := p.concurrentServing(tc.Name)
		if len(cands) == 0 {
			t.Fatalf("short test %d got 0 candidates", i)
		}
		consumed := make([]models.MockState, 0, perT)
		for j := 0; j < perT && j < len(cands); j++ {
			consumed = append(consumed, models.MockState{Name: cands[j]})
		}
		p.noteShares(tc.Name, consumed, nil)
	}
	elapsed := time.Since(t0)
	t.Logf("scale_5000_20000_prewin_spanning_unfinished elapsed=%v", elapsed)
}

// TestOverlapExactMatch_RunTestSet_SQSAndReplyPopInOwnWindow reproduces the
// INBOX 00:45 #1 / cc strict+walk blocker: when an inner test C [20,80] takes a
// queue message (SQS ReceiveMessage POST or answer-placed Redis BLPOP reply)
// started and answered inside C's own window while an older outer test O [0,100]
// is open, window ownership guesses O — C MUST still see and receive its own
// message (both with and without mappings, KEPLOY_PROVEN=0 and 1), while an
// outer pre-window delivery remains hidden from C.
func TestOverlapExactMatch_RunTestSet_SQSAndReplyPopInOwnWindow(t *testing.T) {
	const host = "sqs.us-east-1.local"
	base := time.Date(2026, 12, 25, 18, 40, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkPost := func(name, path, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqT)
		m.Spec.ResTimestampMock = resT
		return m
	}

	for _, proven := range []string{"0", "1"} {
		for _, withMap := range []bool{false, true} {
			label := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
			t.Run("sqs_receive_in_c_window/"+label, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				var instr *realExactHTTPInstr
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/report", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
						if err != nil || s != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b)
					})
					mux.HandleFunc("/jobs/next", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/sqs/queue?Action=ReceiveMessage", `Action=ReceiveMessage&MaxNumberOfMessages=1`)
						if e1 != nil || s1 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("sqs err %d/%v", s1, e1))
							return
						}
						s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
						if e2 != nil || s2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s2, e2))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b1+"|"+b2)
					})
				})

				tO := tmplCase(1, app.addr, http.MethodGet, "/report", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
				tC := tmplCase(2, app.addr, http.MethodPost, "/jobs/next", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>m-1</MessageId></Message></ReceiveMessageResult></ReceiveMessageResponse>|{"ok":true}`, nil))
				tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
				tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(20), ms(80)
				cases := []*models.TestCase{tO, tC}

				mSQS := mkPost("mock-sqs", "/sqs/queue?Action=ReceiveMessage", `Action=ReceiveMessage&MaxNumberOfMessages=1`, `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>m-1</MessageId></Message></ReceiveMessageResult></ReceiveMessageResponse>`, ms(40), ms(42))
				mSQS.TestModeInfo.Lifetime = models.LifetimePerTest
				if !models.IsMessageDelivery(mSQS) {
					t.Fatalf("test setup: expected mSQS to satisfy models.IsMessageDelivery")
				}
				mocks := []*models.Mock{
					mSQS,
					mkPost("mock-audit-c", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(60), ms(62)),
					mkPost("mock-audit-o", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(95), ms(97)),
				}

				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.mockDB = &prMockDB{filtered: mocks}
				if withMap {
					h.r.mappingDB = &shMappingDB{
						prMappingDB: &prMappingDB{},
						mapping: &models.Mapping{
							TestSetID: "test-set-0",
							Source:    models.MappingSourceKeployTest,
							TestCases: []models.MappedTestCase{
								{ID: tO.Name, Mocks: []models.MockEntry{{Name: "mock-audit-o"}}},
								{ID: tC.Name, Mocks: []models.MockEntry{{Name: "mock-sqs"}, {Name: "mock-audit-c"}}},
							},
						},
					}
				}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				for _, tc := range cases {
					res := h.result(t, tc.Name)
					if res.Status != models.TestStatusPassed {
						t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
							tc.Name, label, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
					}
				}
			})
		}
	}

	// Answer-placed Redis reply BRPOP inside C's own window [25,90] (req=36ms,
	// res=60ms) while O [0,100] is open (without mappings, windowOwnershipOf
	// assigns it to O): C MUST still be offered mock-reply-pop!
	t.Run("redis_reply_pop_in_c_window_visible_to_c", func(t *testing.T) {
		unregister := models.RegisterAnswerPlaced(models.GENERIC, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["operation"] == "ReplyBRPOPTest"
		})
		t.Cleanup(unregister)

		tO := tmplCase(1, "shop.test", http.MethodGet, "/report", nil, "", recorded(200, nil, "o", nil))
		tC := tmplCase(2, "shop.test", http.MethodPost, "/orders", nil, `{"id":1}`, recorded(200, nil, "c", nil))
		tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
		tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
		cases := []*models.TestCase{tO, tC}

		mReplyPop := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "mock-reply-pop",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": "ReplyBRPOPTest"},
				ReqTimestampMock: ms(36),
				ResTimestampMock: ms(60),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
		mocks := []*models.Mock{
			recordedHTTPMock("mock-flags-1", "flags.local", "/flags", `{"on":true}`, ms(28)),
			recordedHTTPMock("mock-flags-2", "flags.local", "/flags", `{"on":true}`, ms(32)),
			mReplyPop,
		}
		mocks[0].Spec.ResTimestampMock = ms(29)
		mocks[1].Spec.ResTimestampMock = ms(33)

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-reply-pop", cases, "test", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-reply-pop", cases, nil, true, nil, mocks, nil)

		p.noteOverlapBegin(tC.Name)
		candsC := append(append([]string(nil), p.ownedServing(tC.Name)...), p.concurrentServing(tC.Name)...)
		found := false
		for _, c := range candsC {
			if c == "mock-reply-pop" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("reply BRPOP inside C's window [25,90] (36..60ms) was hidden from C; cands=%v", candsC)
		}
	})
}

// TestOverlapExactMatch_PreWindowOffersAllUnusedInExactGroup reproduces cc
// strict Blocker 2: when two outer tests O1/O2 make equal-key pre-window calls
// (two separate service token caches needing both recordings, or two OAuth
// clients differing only in Authorization header), reordered inner C MUST be
// offered BOTH unused pre-window recordings (not stopped by a break after 1).
func TestOverlapExactMatch_PreWindowOffersAllUnusedInExactGroup(t *testing.T) {
	const host = "oauth-two.local"
	base := time.Date(2026, 12, 25, 18, 45, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkPost := func(name, path, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqT)
		m.Spec.ResTimestampMock = resT
		return m
	}

	// Shape 1 (RunTestSet): C uses two downstream services X and Y, each with
	// its own token cache issuing POST /oauth/token (same body). Both must pass.
	t.Run("two_equal_token_posts_needed_by_c", func(t *testing.T) {
		for _, proven := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				var (
					instr *realExactHTTPInstr
					tokX  string
					tokY  string
				)
				ensure := func(ctx context.Context, dst *string) error {
					if *dst != "" {
						return nil
					}
					st, body, err := instr.callUpstreamPostThroughStrictHTTP(ctx, host, "/oauth/token", `grant_type=client_credentials`)
					if err != nil || st != http.StatusOK {
						return fmt.Errorf("token status=%d err=%v", st, err)
					}
					*dst = body
					return nil
				}
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/report", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						if err := ensure(r.Context(), &tokX); err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, err.Error())
							return
						}
						s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"who":"o1"}`)
						if err != nil || s != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit o1 err %d/%v", s, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b)
					})
					mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						if err := ensure(r.Context(), &tokY); err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, err.Error())
							return
						}
						s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"who":"o2"}`)
						if err != nil || s != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit o2 err %d/%v", s, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b)
					})
					mux.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						if err := ensure(r.Context(), &tokX); err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, "x:"+err.Error())
							return
						}
						if err := ensure(r.Context(), &tokY); err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, "y:"+err.Error())
							return
						}
						s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"who":"c"}`)
						if err != nil || s != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("audit c err %d/%v", s, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, b)
					})
				})

				tO1 := tmplCase(1, app.addr, http.MethodPost, "/report", nil, `{"id":"O1"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":"o1"}`, nil))
				tO2 := tmplCase(2, app.addr, http.MethodPost, "/orders", nil, `{"id":"O2"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":"o2"}`, nil))
				tC := tmplCase(3, app.addr, http.MethodPost, "/me", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":"c"}`, nil))
				tO1.HTTPReq.Timestamp, tO1.HTTPResp.Timestamp = ms(0), ms(110)
				tO2.HTTPReq.Timestamp, tO2.HTTPResp.Timestamp = ms(2), ms(100)
				tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
				cases := []*models.TestCase{tO1, tO2, tC}

				mocks := []*models.Mock{
					mkPost("mock-tok-1", "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-x"}`, ms(5), ms(8)),
					mkPost("mock-tok-2", "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-y"}`, ms(6), ms(9)),
					mkPost("mock-audit-c", "/audit", `{"who":"c"}`, `{"a":"c"}`, ms(80), ms(82)),
					mkPost("mock-audit-o2", "/audit", `{"who":"o2"}`, `{"a":"o2"}`, ms(95), ms(97)),
					mkPost("mock-audit-o1", "/audit", `{"who":"o1"}`, `{"a":"o1"}`, ms(105), ms(107)),
				}

				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.mockDB = &prMockDB{filtered: mocks}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				for _, tc := range cases {
					res := h.result(t, tc.Name)
					if res.Status != models.TestStatusPassed {
						t.Fatalf("%s (proven=%s) failed: status=%s body=%q unconsumed=%+v",
							tc.Name, proven, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
					}
				}
			})
		}
	})

	// Shape 2: Two OAuth clients at the same provider differing ONLY in their
	// Authorization header share one exactGroup; C must receive BOTH in its
	// pre-window candidates so the HTTP parser can match by Authorization header.
	t.Run("two_auth_headers_same_exact_group_both_offered", func(t *testing.T) {
		tO1 := tmplCase(1, "shop.test", http.MethodPost, "/report", nil, `{"id":"O1"}`, recorded(200, nil, "o1", nil))
		tO2 := tmplCase(2, "shop.test", http.MethodPost, "/orders", nil, `{"id":"O2"}`, recorded(200, nil, "o2", nil))
		tC := tmplCase(3, "shop.test", http.MethodPost, "/me", nil, `{"id":"C"}`, recorded(200, nil, "c", nil))
		tO1.HTTPReq.Timestamp, tO1.HTTPResp.Timestamp = ms(0), ms(110)
		tO2.HTTPReq.Timestamp, tO2.HTTPResp.Timestamp = ms(2), ms(100)
		tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(25), ms(90)
		cases := []*models.TestCase{tO1, tO2, tC}

		m1 := mkPost("mock-client-1", "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-c1"}`, ms(5), ms(8))
		m1.Spec.HTTPReq.Header["Authorization"] = "Basic Y2xpZW50MTpzZWNyZXQ="
		m2 := mkPost("mock-client-2", "/oauth/token", `grant_type=client_credentials`, `{"token":"tok-c2"}`, ms(6), ms(9))
		m2.Spec.HTTPReq.Header["Authorization"] = "Basic Y2xpZW50MjpzZWNyZXQ="
		mocks := []*models.Mock{
			m1, m2,
			mkPost("mock-audit-c", "/audit", `{"who":"c"}`, `{"a":"c"}`, ms(80), ms(82)),
			mkPost("mock-audit-o2", "/audit", `{"who":"o2"}`, `{"a":"o2"}`, ms(95), ms(97)),
			mkPost("mock-audit-o1", "/audit", `{"who":"o1"}`, `{"a":"o1"}`, ms(105), ms(107)),
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-two-auth", cases, "test", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-two-auth", cases, nil, true, nil, mocks, nil)

		p.noteOverlapBegin(tC.Name)
		candsC := append(append([]string(nil), p.ownedServing(tC.Name)...), p.concurrentServing(tC.Name)...)
		has1, has2 := false, false
		for _, c := range candsC {
			if c == "mock-client-1" {
				has1 = true
			}
			if c == "mock-client-2" {
				has2 = true
			}
		}
		if !has1 || !has2 {
			t.Fatalf("expected BOTH mock-client-1 and mock-client-2 offered to C; got has1=%v has2=%v cands=%v", has1, has2, candsC)
		}
	})
}

// TestOverlapExactMatch_DeliveryAnswerTimeDecides verifies that for every
// delivered message (IsMessageDelivery / IsAnswerPlaced), the ANSWER timestamp
// (resAt) decides visibility: visible to every open test in whose window the
// answer lies until consumed, and hidden from all others — covering background
// Kafka Fetch, Redis BRPOP / XREAD BLOCK, and SQS ReceiveMessage long polls.
func TestOverlapExactMatch_DeliveryAnswerTimeDecides(t *testing.T) {
	const host = "delivery-answer.local"
	base := time.Date(2026, 12, 26, 1, 30, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }
	mkPost := func(name, path, reqBody, respBody string, reqTS, resTS time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, reqTS)
		m.Spec.ResTimestampMock = resTS
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		return m
	}

	// Row 1 (RunTestSet E2E): Kafka listener Fetch asked before O and C (-300ms)
	// and answered at 45ms inside C (PUT /prices/7, [20,80]) while O (GET /report,
	// [0,100]) is open, followed by G (GET /prices/7, [85,95]) reading the updated
	// in-memory price map. Must pass in both KEPLOY_PROVEN=0/1 and nomap/withmap.
	t.Run("kafka_listener_put_get_prices", func(t *testing.T) {
		unregister := models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["operation"] == "KafkaFetchAnswerPlaced"
		})
		t.Cleanup(unregister)

		for _, proven := range []string{"0", "1"} {
			for _, withMap := range []bool{false, true} {
				label := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
				t.Run(label, func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					var (
						instr    *realExactHTTPInstr
						priceMu  sync.Mutex
						priceVal = "old"
					)
					app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
						mux.HandleFunc("/report", func(w http.ResponseWriter, r *http.Request) {
							a.record(r)
							s, b, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
							if err != nil || s != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
								return
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, b)
						})
						mux.HandleFunc("/prices/7", func(w http.ResponseWriter, r *http.Request) {
							a.record(r)
							if r.Method == http.MethodPut {
								// Produce event + background Kafka listener receives its Fetch answer.
								s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/kafka/fetch", `{"topic":"price.updated"}`)
								if e1 != nil || s1 != http.StatusOK {
									w.WriteHeader(http.StatusBadGateway)
									_, _ = io.WriteString(w, fmt.Sprintf("fetch err %d/%v", s1, e1))
									return
								}
								priceMu.Lock()
								priceVal = b1
								priceMu.Unlock()
								s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
								if e2 != nil || s2 != http.StatusOK {
									w.WriteHeader(http.StatusBadGateway)
									_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s2, e2))
									return
								}
								w.Header().Set("Content-Type", "application/json")
								w.WriteHeader(http.StatusOK)
								_, _ = io.WriteString(w, b2)
								return
							}
							// GET /prices/7 reads map updated by listener + writes audit.
							s, _, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
							if err != nil || s != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("audit err %d/%v", s, err))
								return
							}
							priceMu.Lock()
							v := priceVal
							priceMu.Unlock()
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, v)
						})
					})

					tO := tmplCase(1, app.addr, http.MethodGet, "/report", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
					tC := tmplCase(2, app.addr, http.MethodPut, "/prices/7", nil, `{"price":42}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
					tG := tmplCase(3, app.addr, http.MethodGet, "/prices/7", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"price":42}`, nil))
					tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
					tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(20), ms(80)
					tG.HTTPReq.Timestamp, tG.HTTPResp.Timestamp = ms(85), ms(95)
					cases := []*models.TestCase{tO, tC, tG}

					mFetch := mkPost("mock-kafka-fetch", "/kafka/fetch", `{"topic":"price.updated"}`, `{"price":42}`, ms(-300), ms(45))
					mFetch.Spec.Metadata["operation"] = "KafkaFetchAnswerPlaced"
					if !models.IsAnswerPlaced(mFetch) {
						t.Fatalf("test setup: expected mFetch to satisfy models.IsAnswerPlaced")
					}
					mocks := []*models.Mock{
						mFetch,
						mkPost("mock-audit-c", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(60), ms(62)),
						mkPost("mock-audit-g", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(90), ms(92)),
						mkPost("mock-audit-o", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(98), ms(99)),
					}

					h := newTmplHarness(t, &tmplConf{}, cases, nil)
					h.r.mockDB = &prMockDB{filtered: mocks}
					if withMap {
						h.r.mappingDB = &shMappingDB{
							prMappingDB: &prMappingDB{},
							mapping: &models.Mapping{
								TestSetID: "test-set-0",
								Source:    models.MappingSourceKeployTest,
								TestCases: []models.MappedTestCase{
									{ID: tO.Name, Mocks: []models.MockEntry{{Name: "mock-kafka-fetch"}, {Name: "mock-audit-o"}}},
									{ID: tC.Name, Mocks: []models.MockEntry{{Name: "mock-audit-c"}}},
									{ID: tG.Name, Mocks: []models.MockEntry{{Name: "mock-audit-g"}}},
								},
							},
						}
					}
					instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
					t.Cleanup(func() { instr.mm.Close() })
					instr.cases = cases
					h.r.instrumentation = instr
					h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

					h.run(t)

					for _, tc := range cases {
						res := h.result(t, tc.Name)
						if res.Status != models.TestStatusPassed {
							t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
								tc.Name, label, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
						}
					}
				})
			}
		}
	})

	// Row 2: Redis BRPOP and XREAD BLOCK background workers asked before O/C
	// (-300ms) and answered at 45ms inside both O [0,100] and C [20,80]:
	// visible to C until consumed, never visible to G [85,95], never lent
	// after consumption, and a BRPOP answered at 15ms (before C opened) stays
	// hidden from C.
	for _, opName := range []string{"RedisBRPOPWorker", "RedisXReadBlockWorker"} {
		t.Run(opName, func(t *testing.T) {
			unregister := models.RegisterAnswerPlaced(models.GENERIC, func(m *models.Mock) bool {
				return m != nil && m.Spec.Metadata["operation"] == opName
			})
			t.Cleanup(unregister)

			for _, withMap := range []bool{false, true} {
				t.Run(fmt.Sprintf("withmap=%v", withMap), func(t *testing.T) {
					tO := tmplCase(1, "shop.test", http.MethodGet, "/report", nil, "", recorded(200, nil, "o", nil))
					tC := tmplCase(2, "shop.test", http.MethodPost, "/orders", nil, `{"id":1}`, recorded(200, nil, "c", nil))
					tG := tmplCase(3, "shop.test", http.MethodGet, "/orders/1", nil, "", recorded(200, nil, "g", nil))
					tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
					tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(20), ms(80)
					tG.HTTPReq.Timestamp, tG.HTTPResp.Timestamp = ms(85), ms(95)
					cases := []*models.TestCase{tO, tC, tG}

					mInC := &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.GENERIC,
						Name:    "mock-pop-in-c",
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": opName},
							ReqTimestampMock: ms(-300),
							ResTimestampMock: ms(45),
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
					}
					mBeforeC := &models.Mock{
						Version: models.GetVersion(),
						Kind:    models.GENERIC,
						Name:    "mock-pop-before-c",
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": opName},
							ReqTimestampMock: ms(-300),
							ResTimestampMock: ms(15),
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
					}
					mocks := []*models.Mock{
						mBeforeC,
						mInC,
						mkPost("mock-audit-c", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(60), ms(62)),
						mkPost("mock-audit-g", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(90), ms(92)),
						mkPost("mock-audit-o", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(98), ms(99)),
					}

					r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
					var (
						wm          map[string][]models.MockEntry
						worker      []models.MockEntry
						fromWindows bool
					)
					if withMap {
						wm = map[string][]models.MockEntry{
							tO.Name: {{Name: "mock-pop-before-c"}, {Name: "mock-pop-in-c"}, {Name: "mock-audit-o"}},
							tC.Name: {{Name: "mock-audit-c"}},
							tG.Name: {{Name: "mock-audit-g"}},
						}
					} else {
						wm, worker, _ = r.windowOwnershipOf("ts-redis-worker", cases, "test", nil, mocks, nil)
						fromWindows = true
					}
					p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
					r.exact = p
					var mappingCounts map[string][]models.MockEntry
					if withMap {
						mappingCounts = wm
					}
					r.planOverlapCandidatesWithCounts("ts-redis-worker", cases, nil, fromWindows, mappingCounts, mocks, nil)

					p.noteOverlapBegin(tC.Name)
					candsC := append(append([]string(nil), p.ownedServing(tC.Name)...), p.concurrentServing(tC.Name)...)
					hasInC, hasBeforeC := false, false
					for _, c := range candsC {
						if c == "mock-pop-in-c" {
							hasInC = true
						}
						if c == "mock-pop-before-c" {
							hasBeforeC = true
						}
					}
					if !hasInC {
						t.Fatalf("%s (withmap=%v): answer-in-window pop (-300..45ms) hidden from C [20,80]; cands=%v", opName, withMap, candsC)
					}
					if hasBeforeC {
						t.Fatalf("%s (withmap=%v): pop answered before C (-300..15ms) must stay hidden from C [20,80]; cands=%v", opName, withMap, candsC)
					}

					// Mark consumed by C; neither G nor O should receive it via overlap candidates.
					p.noteOverlapDone(tC.Name, []models.MockState{
						{Name: "mock-pop-in-c"},
						{Name: "mock-audit-c"},
					})
					p.noteOverlapBegin(tG.Name)
					for _, c := range p.concurrentServing(tG.Name) {
						if c == "mock-pop-in-c" || c == "mock-pop-before-c" {
							t.Fatalf("%s (withmap=%v): G [85,95] must not see earlier delivery %s", opName, withMap, c)
						}
					}
					p.noteOverlapDone(tG.Name, []models.MockState{{Name: "mock-audit-g"}})
					p.noteOverlapBegin(tO.Name)
					for _, c := range p.concurrentServing(tO.Name) {
						if c == "mock-pop-in-c" {
							t.Fatalf("%s (withmap=%v): consumed delivery mock-pop-in-c must not be re-offered to O", opName, withMap)
						}
					}
				})
			}
		})
	}

	// Row 3 (RunTestSet E2E): SQS ReceiveMessage long-poll asked BEFORE C
	// and answered INSIDE C (45ms, C=[20,80], O=[0,100]), plus an SQS
	// ReceiveMessage asked INSIDE C (70ms) and answered AFTER C (85ms, inside O)
	// which MUST stay hidden from C and be answered for O. Tested both with
	// production-like AnswerPlaced registration (poll asked before O at -300ms)
	// and with plain IsMessageDelivery only (poll asked inside O at 10ms).
	t.Run("sqs_long_poll_answer_time_decides", func(t *testing.T) {
		for _, answerPlaced := range []bool{true, false} {
			for _, proven := range []string{"0", "1"} {
				label := fmt.Sprintf("answerPlaced=%v/KEPLOY_PROVEN=%s", answerPlaced, proven)
				t.Run(label, func(t *testing.T) {
					if answerPlaced {
						unregister := models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
							return models.IsMessageDelivery(m)
						})
						t.Cleanup(unregister)
					}
					t.Setenv(provenswitch.Env, proven)
					var instr *realExactHTTPInstr
					app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
						mux.HandleFunc("/outer-worker", func(w http.ResponseWriter, r *http.Request) {
							a.record(r)
							s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/sqs/queue?Action=ReceiveMessage", `Action=ReceiveMessage&WaitTimeSeconds=20`)
							if e1 != nil || s1 != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("outer sqs err %d/%v", s1, e1))
								return
							}
							s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
							if e2 != nil || s2 != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("outer audit err %d/%v", s2, e2))
								return
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, b1+"|"+b2)
						})
						mux.HandleFunc("/inner-worker", func(w http.ResponseWriter, r *http.Request) {
							a.record(r)
							s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/sqs/queue?Action=ReceiveMessage", `Action=ReceiveMessage&WaitTimeSeconds=20`)
							if e1 != nil || s1 != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("inner sqs err %d/%v", s1, e1))
								return
							}
							s2, b2, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/audit", `{"op":"audit"}`)
							if e2 != nil || s2 != http.StatusOK {
								w.WriteHeader(http.StatusBadGateway)
								_, _ = io.WriteString(w, fmt.Sprintf("inner audit err %d/%v", s2, e2))
								return
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, b1+"|"+b2)
						})
					})

					const (
						msgC = `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>msg-c</MessageId></Message></ReceiveMessageResult></ReceiveMessageResponse>`
						msgO = `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>msg-o</MessageId></Message></ReceiveMessageResult></ReceiveMessageResponse>`
					)
					tO := tmplCase(1, app.addr, http.MethodPost, "/outer-worker", nil, `{"id":"O"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, msgO+`|{"ok":true}`, nil))
					tC := tmplCase(2, app.addr, http.MethodPost, "/inner-worker", nil, `{"id":"C"}`, recorded(200, map[string]string{"Content-Type": "application/json"}, msgC+`|{"ok":true}`, nil))
					tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
					tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(20), ms(80)
					cases := []*models.TestCase{tO, tC}

					reqC := ms(10)
					if answerPlaced {
						reqC = ms(-300)
					}
					mSQSC := mkPost("mock-sqs-c", "/sqs/queue?Action=ReceiveMessage", `Action=ReceiveMessage&WaitTimeSeconds=20`, msgC, reqC, ms(45))
					mSQSO := mkPost("mock-sqs-o", "/sqs/queue?Action=ReceiveMessage", `Action=ReceiveMessage&WaitTimeSeconds=20`, msgO, ms(70), ms(85))
					if !models.IsMessageDelivery(mSQSC) || !models.IsMessageDelivery(mSQSO) {
						t.Fatalf("test setup: expected SQS mocks to satisfy models.IsMessageDelivery")
					}
					mocks := []*models.Mock{
						mSQSC,
						mkPost("mock-audit-c", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(60), ms(62)),
						mSQSO,
						mkPost("mock-audit-o", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(95), ms(97)),
					}

					h := newTmplHarness(t, &tmplConf{}, cases, nil)
					h.r.mockDB = &prMockDB{filtered: mocks}
					instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
					t.Cleanup(func() { instr.mm.Close() })
					instr.cases = cases
					h.r.instrumentation = instr
					h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

					h.run(t)

					for _, tc := range cases {
						res := h.result(t, tc.Name)
						if res.Status != models.TestStatusPassed {
							t.Fatalf("%s (%s) failed: status=%s body=%q unconsumed=%+v",
								tc.Name, label, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
						}
					}
				})
			}
		}
	})

	// Row 4 (worker.late): a delivered message owned by O in mappings.yaml whose
	// answer arrives 5ms AFTER O's HTTP 202 response (80..105ms vs O=[0,100])
	// MUST stay with its owner O via ownedServing(O) and stay hidden from C [20,80].
	t.Run("worker_late_owned_by_mapping_after_window", func(t *testing.T) {
		unregister := models.RegisterAnswerPlaced(models.GENERIC, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["operation"] == "WorkerLatePop"
		})
		t.Cleanup(unregister)

		tO := tmplCase(1, "shop.test", http.MethodPost, "/jobs", nil, `{"id":"O"}`, recorded(202, nil, "accepted", nil))
		tC := tmplCase(2, "shop.test", http.MethodGet, "/report", nil, "", recorded(200, nil, "c", nil))
		tO.HTTPReq.Timestamp, tO.HTTPResp.Timestamp = ms(0), ms(100)
		tC.HTTPReq.Timestamp, tC.HTTPResp.Timestamp = ms(20), ms(80)
		cases := []*models.TestCase{tO, tC}

		mLate := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "mock-late-pop",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "operation": "WorkerLatePop"},
				ReqTimestampMock: ms(80),
				ResTimestampMock: ms(105),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
		mocks := []*models.Mock{
			mkPost("mock-audit-c", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(50), ms(52)),
			mkPost("mock-audit-o", "/audit", `{"op":"audit"}`, `{"ok":true}`, ms(95), ms(97)),
			mLate,
		}
		wm := map[string][]models.MockEntry{
			tO.Name: {{Name: "mock-audit-o"}, {Name: "mock-late-pop"}},
			tC.Name: {{Name: "mock-audit-c"}},
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		p := newExactPlanWithExcluded(wm, nil, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-worker-late", cases, nil, false, wm, mocks, nil)

		p.noteOverlapBegin(tC.Name)
		for _, c := range append(append([]string(nil), p.ownedServing(tC.Name)...), p.concurrentServing(tC.Name)...) {
			if c == "mock-late-pop" {
				t.Fatalf("worker.late: C [20,80] must not receive O's late delivery mock-late-pop")
			}
		}
		p.noteOverlapDone(tC.Name, []models.MockState{{Name: "mock-audit-c"}})

		p.noteOverlapBegin(tO.Name)
		ownedO := p.ownedServing(tO.Name)
		hasLate := false
		for _, c := range ownedO {
			if c == "mock-late-pop" {
				hasLate = true
				break
			}
		}
		if !hasLate {
			t.Fatalf("worker.late: owner O must keep its mapped late delivery mock-late-pop in ownedServing; got %v", ownedO)
		}
	})
}
