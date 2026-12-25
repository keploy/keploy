package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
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
		p, byLogical, _ := loadAndPlan(t, "ts-orders-sel", cases, specs, mappings, nil, nil)
		// Run ONLY t2 (t1 is unselected and never finishes).
		gotT2 := consumeFirst(p, t2, 1)
		if len(gotT2) != 1 || gotT2[0] != byLogical["m3"] {
			t.Fatalf("selected T2 alone got %v; want [%s] (must not steal T1's %s)", gotT2, byLogical["m3"], byLogical["m2"])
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
	})

	// 9. Bounds guard: component exceeding maxTests falls back cleanly to today,
	// never refuses, logged once at debug level.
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
		tight := &overlapExactMatchBounds{maxTests: 2, maxCalls: 2048, maxEdges: 32768, timeBudget: 25 * time.Millisecond}
		p, _, logs := loadAndPlan(t, "ts-bounds", cases, specs, mappings, nil, tight)
		if p.overlap.hasForced {
			t.Fatalf("exceeded maxTests bound still forced ownership; want fallback")
		}
		debugLogs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessageSnippet("overlap exact-count matching").All()
		if len(debugLogs) != 1 {
			t.Fatalf("expected exactly 1 debug log for bound fallback, got %d: %+v", len(debugLogs), debugLogs)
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
