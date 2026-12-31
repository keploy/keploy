package replay

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

// TestOverlapInnerFirst_NestedAndFinishedOwnerPromotion verifies through real
// mocks.yaml round-trips that:
//   - probe2, probe2u, auditin, slowget, itemms, bothin, and the four nested
//     PostgreSQL pair shapes run their inner window before the enclosing outer
//     window and promote unconsumed leftovers of already-finished owners into
//     Pass 1 in recorded order;
//   - twoends, one3j, double, polling/mixed unrelated overlaps, and explicit
//     mappings.yaml keep their recorded order untouched;
//   - a selected-test subset never promotes an unselected test's recording
//     ahead of the running test's own recording;
//   - runOrder restores the user-visible report order to recorded order.
func TestOverlapInnerFirst_NestedAndFinishedOwnerPromotion(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	us := func(micros int64) time.Time { return base.Add(time.Duration(micros) * time.Microsecond) }
	ms := func(millis int64) time.Time { return base.Add(time.Duration(millis) * time.Millisecond) }

	mkSQL := func(sql string, reqT, resT time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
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
		logical string
		sql     string
		reqT    time.Time
		resT    time.Time
	}

	loadAndPlan := func(t *testing.T, tsName string, cases []*models.TestCase, specs []mockSpec, fromWindows bool) (*exactPlan, map[string]string) {
		t.Helper()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkSQL(s.sql, s.reqT, s.resT), tsName); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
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
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsName, cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates(tsName, cases, nil, fromWindows, set.Filtered, set.Unfiltered)
		return p, byLogical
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
	const readStock = "SELECT val FROM items WHERE code = 'shop:stock:1'"
	const readItem1 = "SELECT val FROM items WHERE code = '1798207860000'"
	const readItem2 = "SELECT val FROM items WHERE code = '1798207861333'"
	const updateItem1 = "UPDATE items SET val = 's000001s' WHERE code = '1798207860000'"

	// 1. probe2: /probe2 [0,100] makes two equal inserts at 15 and 80 ms;
	// /healthz [5,25] (different Host) makes 0 calls.
	t.Run("probe2", func(t *testing.T) {
		probe := tmplCase(1, "shop.test", http.MethodPost, "/probe2", map[string]string{"Authorization": "Bearer tenant-a"}, `{"sku":"sku-1"}`, recorded(200, nil, "1 2", nil))
		health := tmplCase(2, "10.0.0.7:8096", http.MethodGet, "/healthz", nil, "", recorded(200, nil, "ok", nil))
		probe.HTTPReq.Timestamp, probe.HTTPResp.Timestamp = ms(0), ms(100)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(5), ms(25)
		p, byL := loadAndPlan(t, "ts-probe2", []*models.TestCase{probe, health}, []mockSpec{
			{"m1", insertMark, ms(15), ms(17)},
			{"m2", insertMark, ms(80), ms(82)},
		}, true)
		ordered := p.orderOverlapTests([]*models.TestCase{probe, health})
		if ordered[0].Name != probe.Name || ordered[1].Name != health.Name {
			t.Fatalf("probe2 execution order = [%s %s], want recorded start order [%s %s]", ordered[0].Name, ordered[1].Name, probe.Name, health.Name)
		}
		// Finished-owner promotion still serves [m1, m2] once health finishes.
		consumeFirst(p, health, 0)
		gotProbe := consumeFirst(p, probe, 2)
		if len(gotProbe) != 2 || gotProbe[0] != byL["m1"] || gotProbe[1] != byL["m2"] {
			t.Fatalf("probe2 consumed %v, want [%s %s]", gotProbe, byL["m1"], byL["m2"])
		}
	})

	// 2. probe2u: /probe2 [0,100] tenant-a makes two equal inserts at 15 and 80 ms;
	// /profile [5,25] tenant-b (same Host, different bearer) makes 0 calls.
	t.Run("probe2u", func(t *testing.T) {
		probe := tmplCase(1, "shop.test", http.MethodPost, "/probe2", map[string]string{"Authorization": "Bearer tenant-a"}, `{"sku":"sku-1"}`, recorded(200, nil, "1 2", nil))
		profile := tmplCase(2, "shop.test", http.MethodGet, "/profile", map[string]string{"Authorization": "Bearer tenant-b"}, "", recorded(200, nil, "ok", nil))
		probe.HTTPReq.Timestamp, probe.HTTPResp.Timestamp = ms(0), ms(100)
		profile.HTTPReq.Timestamp, profile.HTTPResp.Timestamp = ms(5), ms(25)
		p, byL := loadAndPlan(t, "ts-probe2u", []*models.TestCase{probe, profile}, []mockSpec{
			{"m1", insertMark, ms(15), ms(17)},
			{"m2", insertMark, ms(80), ms(82)},
		}, true)
		ordered := p.orderOverlapTests([]*models.TestCase{probe, profile})
		if ordered[0].Name != probe.Name || ordered[1].Name != profile.Name {
			t.Fatalf("probe2u execution order = [%s %s], want recorded start order [%s %s]", ordered[0].Name, ordered[1].Name, probe.Name, profile.Name)
		}
		consumeFirst(p, profile, 0)
		gotProbe := consumeFirst(p, probe, 2)
		if len(gotProbe) != 2 || gotProbe[0] != byL["m1"] || gotProbe[1] != byL["m2"] {
			t.Fatalf("probe2u consumed %v, want [%s %s]", gotProbe, byL["m1"], byL["m2"])
		}
	})

	// 3. auditin: /auditexp [0,100] makes 1 insert at 90 ms; /auditimp [20,60] makes 1 insert at 50 ms.
	t.Run("auditin", func(t *testing.T) {
		exp := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/auditexp", nil, `{"qty":1}`, recorded(200, nil, "2", nil))
		imp := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/auditimp", nil, `{"qty":1}`, recorded(200, nil, "1", nil))
		exp.HTTPReq.Timestamp, exp.HTTPResp.Timestamp = ms(0), ms(100)
		imp.HTTPReq.Timestamp, imp.HTTPResp.Timestamp = ms(20), ms(60)
		p, byL := loadAndPlan(t, "ts-auditin", []*models.TestCase{exp, imp}, []mockSpec{
			{"m1", insertMark, ms(50), ms(52)},
			{"m2", insertMark, ms(90), ms(92)},
		}, true)
		ordered := p.orderOverlapTests([]*models.TestCase{exp, imp})
		if ordered[0].Name != exp.Name || ordered[1].Name != imp.Name {
			t.Fatalf("auditin execution order = [%s %s], want recorded start order [%s %s]", ordered[0].Name, ordered[1].Name, exp.Name, imp.Name)
		}
		gotExp := consumeFirst(p, exp, 1)
		gotImp := consumeFirst(p, imp, 1)
		if gotImp[0] != byL["m1"] || gotExp[0] != byL["m2"] {
			t.Fatalf("auditin got imp=%v exp=%v, want imp=%s exp=%s", gotImp, gotExp, byL["m1"], byL["m2"])
		}
	})

	// 4. slowget: /slowreport [0,210] read at 100 ms; /slowpost#1 [10,110] insert at 100 ms;
	// /slowpost#2 [30,70] insert at 60 ms.
	t.Run("slowget", func(t *testing.T) {
		rep := tmplCase(1, "127.0.0.1:8096", http.MethodGet, "/slowreport", nil, "", recorded(200, nil, "ok", nil))
		post1 := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/slowpost", nil, `{"qty":1}`, recorded(200, nil, "2", nil))
		post2 := tmplCase(3, "127.0.0.1:8096", http.MethodPost, "/slowpost", nil, `{"qty":1}`, recorded(200, nil, "1", nil))
		rep.HTTPReq.Timestamp, rep.HTTPResp.Timestamp = ms(0), ms(210)
		post1.HTTPReq.Timestamp, post1.HTTPResp.Timestamp = ms(10), ms(110)
		post2.HTTPReq.Timestamp, post2.HTTPResp.Timestamp = ms(30), ms(70)
		p, byL := loadAndPlan(t, "ts-slowget", []*models.TestCase{rep, post1, post2}, []mockSpec{
			{"m1", insertMark, ms(60), ms(62)},
			{"m2", insertMark, ms(100), ms(102)},
			{"r1", readStock, ms(105), ms(107)},
		}, true)
		ordered := p.orderOverlapTests([]*models.TestCase{rep, post1, post2})
		if ordered[0].Name != rep.Name || ordered[1].Name != post1.Name || ordered[2].Name != post2.Name {
			t.Fatalf("slowget must keep recorded start order, got %v", []string{ordered[0].Name, ordered[1].Name, ordered[2].Name})
		}
		// Simulate each test consuming its call type in ordered sequence.
		got := map[string]string{}
		for _, tc := range ordered {
			cands := offered(p, tc)
			want := ""
			if tc.Name == rep.Name {
				for _, c := range cands {
					if c == byL["r1"] {
						want = c
						break
					}
				}
			} else {
				for _, c := range cands {
					if c == byL["m1"] || c == byL["m2"] {
						want = c
						break
					}
				}
			}
			got[tc.Name] = want
			p.noteShares(tc.Name, []models.MockState{{Name: want}}, nil)
		}
		if got[post2.Name] != byL["m1"] || got[post1.Name] != byL["m2"] || got[rep.Name] != byL["r1"] {
			t.Fatalf("slowget got %v, want post2=%s post1=%s rep=%s", got, byL["m1"], byL["m2"], byL["r1"])
		}
	})

	// 5. itemms: GET /item?id=MS1 [0,100] reads at 20 and 80 (updates at 50);
	// GET /item?id=MS2 [10,90] reads at 25.
	t.Run("itemms", func(t *testing.T) {
		it1 := tmplCase(1, "127.0.0.1:8096", http.MethodGet, "/item?id=1798207860000", nil, "", recorded(200, nil, "a b", nil))
		it2 := tmplCase(2, "127.0.0.1:8096", http.MethodGet, "/item?id=1798207861333", nil, "", recorded(200, nil, "c", nil))
		it1.HTTPReq.Timestamp, it1.HTTPResp.Timestamp = ms(0), ms(100)
		it2.HTTPReq.Timestamp, it2.HTTPResp.Timestamp = ms(10), ms(90)
		p, byL := loadAndPlan(t, "ts-itemms", []*models.TestCase{it1, it2}, []mockSpec{
			{"r1a", readItem1, ms(20), ms(22)},
			{"r2", readItem2, ms(25), ms(27)},
			{"u1", updateItem1, ms(50), ms(52)},
			{"r1b", readItem1, ms(80), ms(82)},
		}, true)
		ordered := p.orderOverlapTests([]*models.TestCase{it1, it2})
		if ordered[0].Name != it1.Name || ordered[1].Name != it2.Name {
			t.Fatalf("itemms execution order = [%s %s], want recorded start order [%s %s]", ordered[0].Name, ordered[1].Name, it1.Name, it2.Name)
		}
		// Finished-owner promotion still yields [r1a, r1b] once inner finishes.
		cands2 := offered(p, it2)
		hasR2 := false
		for _, c := range cands2 {
			if c == byL["r2"] {
				hasR2 = true
				break
			}
		}
		if !hasR2 {
			t.Fatalf("itemms inner candidates %v missing own %s", cands2, byL["r2"])
		}
		p.noteShares(it2.Name, []models.MockState{{Name: byL["r2"]}}, nil)
		cands1 := offered(p, it1)
		r1aIdx, r1bIdx := -1, -1
		for idx, c := range cands1 {
			if c == byL["r1a"] && r1aIdx < 0 {
				r1aIdx = idx
			}
			if c == byL["r1b"] && r1bIdx < 0 {
				r1bIdx = idx
			}
		}
		if r1aIdx < 0 || r1bIdx < 0 || r1aIdx >= r1bIdx {
			t.Fatalf("itemms outer offered %v, want %s before %s", cands1, byL["r1a"], byL["r1b"])
		}
	})

	// 6. Four nested PostgreSQL pg-pair-defaults pairs (7/8, 17/18, 47/48, 93/94)
	// with exact recorded relative microsecond spans where own.res <= short.end.
	for _, row := range []struct {
		name                           string
		outerEnd, innerStart, innerEnd int64
		m1Req, m1Res, m2Req, m2Res     int64
	}{
		{"pg_pair_7_8", 118644, 21158, 107897, 66432, 76923, 91434, 100563},
		{"pg_pair_17_18", 109990, 21624, 102875, 63195, 71649, 91173, 99436},
		{"pg_pair_47_48", 106548, 26604, 95643, 57237, 65006, 92586, 95315},
		{"pg_pair_93_94", 106875, 21863, 105054, 52414, 72941, 91426, 95578},
	} {
		t.Run(row.name, func(t *testing.T) {
			outer := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/pair", nil, `{"n":7}`, recorded(200, nil, "8", nil))
			inner := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/pair", nil, `{"n":8}`, recorded(200, nil, "7", nil))
			outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = us(0), us(row.outerEnd)
			inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = us(row.innerStart), us(row.innerEnd)
			p, byL := loadAndPlan(t, "ts-"+row.name, []*models.TestCase{outer, inner}, []mockSpec{
				{"m1", insertMark, us(row.m1Req), us(row.m1Res)},
				{"m2", insertMark, us(row.m2Req), us(row.m2Res)},
			}, true)
			ordered := p.orderOverlapTests([]*models.TestCase{outer, inner})
			if ordered[0].Name != outer.Name || ordered[1].Name != inner.Name {
				t.Fatalf("%s execution order = [%s %s], want recorded start order [%s %s]", row.name, ordered[0].Name, ordered[1].Name, outer.Name, inner.Name)
			}
			gotInner := consumeFirst(p, inner, 1)
			gotOuter := consumeFirst(p, outer, 1)
			if gotInner[0] != byL["m1"] || gotOuter[0] != byL["m2"] {
				t.Fatalf("%s got inner=%v outer=%v, want inner=%s outer=%s", row.name, gotInner, gotOuter, byL["m1"], byL["m2"])
			}
		})
	}

	// 7. bothin: outer [0,130] write at 90 ms; inner [20,110] write at 50 ms.
	t.Run("bothin", func(t *testing.T) {
		outer := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/bothin", nil, `{"item":"a"}`, recorded(200, nil, "2", nil))
		inner := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/bothin", nil, `{"item":"b"}`, recorded(200, nil, "1", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(130)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(20), ms(110)
		p, byL := loadAndPlan(t, "ts-bothin", []*models.TestCase{outer, inner}, []mockSpec{
			{"m1", insertMark, ms(50), ms(52)},
			{"m2", insertMark, ms(90), ms(92)},
		}, true)
		ordered := p.orderOverlapTests([]*models.TestCase{outer, inner})
		if ordered[0].Name != outer.Name || ordered[1].Name != inner.Name {
			t.Fatalf("bothin execution order = [%s %s], want recorded start order [%s %s]", ordered[0].Name, ordered[1].Name, outer.Name, inner.Name)
		}
		gotInner := consumeFirst(p, inner, 1)
		gotOuter := consumeFirst(p, outer, 1)
		if gotInner[0] != byL["m1"] || gotOuter[0] != byL["m2"] {
			t.Fatalf("bothin got inner=%v outer=%v, want inner=%s outer=%s", gotInner, gotOuter, byL["m1"], byL["m2"])
		}
	})

	// 8. Non-regression: twoends and one3j must stay in recorded order [outer, inner]
	// because both writes happen early in the windows (dStart < dEnd).
	t.Run("twoends_and_one3j_keep_recorded_order", func(t *testing.T) {
		// twoends inner pair: R2 [20,400] write@60, R3 [50,200] write@100
		r2 := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/imports", nil, `{"n":2}`, recorded(200, nil, "2", nil))
		r3 := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/exports", nil, `{"n":3}`, recorded(200, nil, "3", nil))
		r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(20), ms(400)
		r3.HTTPReq.Timestamp, r3.HTTPResp.Timestamp = ms(50), ms(200)
		p2, byL2 := loadAndPlan(t, "ts-twoends", []*models.TestCase{r2, r3}, []mockSpec{
			{"m1", insertMark, ms(60), ms(62)},
			{"m2", insertMark, ms(100), ms(102)},
		}, true)
		ord2 := p2.orderOverlapTests([]*models.TestCase{r2, r3})
		if ord2[0].Name != r2.Name || ord2[1].Name != r3.Name {
			t.Fatalf("twoends must keep recorded order [%s %s], got [%s %s]", r2.Name, r3.Name, ord2[0].Name, ord2[1].Name)
		}
		if got := consumeFirst(p2, ord2[0], 1); got[0] != byL2["m1"] {
			t.Fatalf("twoends R2 got %v, want %s", got, byL2["m1"])
		}
		if got := consumeFirst(p2, ord2[1], 1); got[0] != byL2["m2"] {
			t.Fatalf("twoends R3 got %v, want %s", got, byL2["m2"])
		}

		// one3j: R1 [0,70]@20, R2 [5,60]@25, R3 [62,130]@82
		a := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/one3j", nil, `{"sku":"sku-1"}`, recorded(200, nil, "1", nil))
		b := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/one3j", nil, `{"sku":"sku-1"}`, recorded(200, nil, "2", nil))
		c := tmplCase(3, "127.0.0.1:8096", http.MethodPost, "/one3j", nil, `{"sku":"sku-1"}`, recorded(200, nil, "3", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(70)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(62), ms(130)
		p3, byL3 := loadAndPlan(t, "ts-one3j", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", insertMark, ms(20), ms(22)},
			{"m2", insertMark, ms(25), ms(27)},
			{"m3", insertMark, ms(82), ms(84)},
		}, true)
		ord3 := p3.orderOverlapTests([]*models.TestCase{a, b, c})
		if ord3[0].Name != a.Name || ord3[1].Name != b.Name || ord3[2].Name != c.Name {
			t.Fatalf("one3j must keep recorded order [%s %s %s], got [%s %s %s]", a.Name, b.Name, c.Name, ord3[0].Name, ord3[1].Name, ord3[2].Name)
		}
		if got := consumeFirst(p3, ord3[0], 1); got[0] != byL3["m1"] {
			t.Fatalf("one3j R1 got %v, want %s", got, byL3["m1"])
		}
		if got := consumeFirst(p3, ord3[1], 1); got[0] != byL3["m2"] {
			t.Fatalf("one3j R2 got %v, want %s", got, byL3["m2"])
		}
		if got := consumeFirst(p3, ord3[2], 1); got[0] != byL3["m3"] {
			t.Fatalf("one3j R3 got %v, want %s", got, byL3["m3"])
		}
	})

	// 9. Non-regression: polling / mixed unrelated overlaps and explicit mappings.yaml
	// stay in exact recorded order (no reordering).
	t.Run("polling_and_explicit_mappings_unchanged", func(t *testing.T) {
		outer := tmplCase(1, "127.0.0.1:8096", http.MethodGet, "/poll-wait", nil, "", recorded(200, nil, "ok", nil))
		inner := tmplCase(2, "127.0.0.1:8096", http.MethodGet, "/status", nil, "", recorded(200, nil, "ok", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(200)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(20), ms(60)
		p, _ := loadAndPlan(t, "ts-polling", []*models.TestCase{outer, inner}, []mockSpec{
			{"r1", readStock, ms(40), ms(42)},
			{"u1", updateItem1, ms(120), ms(122)},
		}, true)
		ord := p.orderOverlapTests([]*models.TestCase{outer, inner})
		if ord[0].Name != outer.Name || ord[1].Name != inner.Name {
			t.Fatalf("unrelated nested overlaps must keep recorded order [%s %s], got [%s %s]", outer.Name, inner.Name, ord[0].Name, ord[1].Name)
		}

		// Explicit mappings.yaml (fromWindows=false) never reorders.
		pMap, _ := loadAndPlan(t, "ts-explicit-map", []*models.TestCase{outer, inner}, []mockSpec{
			{"m1", insertMark, ms(30), ms(32)},
			{"m2", insertMark, ms(120), ms(122)},
		}, false)
		ordMap := pMap.orderOverlapTests([]*models.TestCase{outer, inner})
		if ordMap[0].Name != outer.Name || ordMap[1].Name != inner.Name {
			t.Fatalf("explicit mappings must keep recorded order [%s %s], got [%s %s]", outer.Name, inner.Name, ordMap[0].Name, ordMap[1].Name)
		}
	})

	// 10. Selected tests: when ONLY outer runs without inner (inner unselected)
	// and neither Step (1) counts nor Step (2a) answer evidence proved inner
	// owns m1, keep [m1, m2] in recorded order (matching the released version instead of
	// guessing against outer's own window; changed intentionally for B3).
	t.Run("selected_test_does_not_promote_unrun_owner", func(t *testing.T) {
		exp := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/auditexp", nil, `{"qty":1}`, recorded(200, nil, "2", nil))
		imp := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/auditimp", nil, `{"qty":1}`, recorded(200, nil, "1", nil))
		exp.HTTPReq.Timestamp, exp.HTTPResp.Timestamp = ms(0), ms(100)
		imp.HTTPReq.Timestamp, imp.HTTPResp.Timestamp = ms(20), ms(60)
		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"ts-selected": {exp.Name}}
		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
		specs := []mockSpec{
			{"m1", insertMark, ms(50), ms(52)},
			{"m2", insertMark, ms(90), ms(92)},
		}
		mocks := make([]*models.Mock, 0, len(specs))
		byL := make(map[string]string, len(specs))
		for _, sp := range specs {
			mk := mkSQL(sp.sql, sp.reqT, sp.resT)
			mk.Name = "mock-" + sp.logical
			mocks = append(mocks, mk)
			byL[sp.logical] = mk.Name
		}
		wm, worker, _ := r.windowOwnershipOf("ts-selected", []*models.TestCase{exp, imp}, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("ts-selected", []*models.TestCase{exp, imp}, nil, true, mocks, nil)
		// Only exp selected: orderOverlapTests receives [exp].
		ord := p.orderOverlapTests([]*models.TestCase{exp})
		if len(ord) != 1 || ord[0].Name != exp.Name {
			t.Fatalf("selected order = %v, want [%s]", ord, exp.Name)
		}
		got := offered(p, exp)
		if len(got) < 2 || got[0] != byL["m1"] || got[1] != byL["m2"] {
			t.Fatalf("selected outer offered %v, want recorded order [%s %s] when inner is unselected", got, byL["m1"], byL["m2"])
		}
	})

	// 11. User-visible report order: runOrder keeps recorded order even when
	// tests execute in inner-before-outer order.
	t.Run("report_preserves_recorded_order", func(t *testing.T) {
		ro := newRunOrder()
		ro.note("post-probe2-1")
		ro.note("get-healthz-1")
		ro.note("post-pair-8")
		ro.note("post-pair-7")

		// Simulated execution produced results in inner-first order.
		rows := []models.TestResult{
			{TestCaseID: "get-healthz-1"},
			{TestCaseID: "post-probe2-1"},
			{TestCaseID: "post-pair-7"},
			{TestCaseID: "post-pair-8"},
		}
		ro.sort(rows)
		want := []string{"post-probe2-1", "get-healthz-1", "post-pair-8", "post-pair-7"}
		for i, w := range want {
			if rows[i].TestCaseID != w {
				t.Fatalf("sorted report[%d]=%s, want %s", i, rows[i].TestCaseID, w)
			}
		}

		ptrs := []*models.TestResult{
			{TestCaseID: "get-healthz-1"},
			{TestCaseID: "post-probe2-1"},
			{TestCaseID: "post-pair-7"},
			{TestCaseID: "post-pair-8"},
		}
		ro.sortPtrs(ptrs)
		for i, w := range want {
			if ptrs[i].TestCaseID != w {
				t.Fatalf("sorted ptrs[%d]=%s, want %s", i, ptrs[i].TestCaseID, w)
			}
		}
	})

	// 12. 3-level nesting DAG stability, double, and RetryPassing cycle 2.
	t.Run("three_level_nesting_double_and_retry_cycle", func(t *testing.T) {
		outer := tmplCase(1, "shop.test", http.MethodPost, "/l1", nil, `{"lvl":1}`, recorded(200, nil, "3", nil))
		mid := tmplCase(2, "shop.test", http.MethodPost, "/l2", nil, `{"lvl":2}`, recorded(200, nil, "2", nil))
		inner := tmplCase(3, "shop.test", http.MethodPost, "/l3", nil, `{"lvl":3}`, recorded(200, nil, "1", nil))
		after := tmplCase(4, "shop.test", http.MethodPost, "/after", nil, `{"lvl":4}`, recorded(200, nil, "4", nil))
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = ms(0), ms(200)
		mid.HTTPReq.Timestamp, mid.HTTPResp.Timestamp = ms(10), ms(120)
		inner.HTTPReq.Timestamp, inner.HTTPResp.Timestamp = ms(20), ms(60)
		after.HTTPReq.Timestamp, after.HTTPResp.Timestamp = ms(300), ms(350)
		p, byL := loadAndPlan(t, "ts-3lvl", []*models.TestCase{outer, mid, inner, after}, []mockSpec{
			{"m1", insertMark, ms(30), ms(32)},
			{"m2", insertMark, ms(90), ms(92)},
			{"m3", insertMark, ms(160), ms(162)},
		}, true)
		ord := p.orderOverlapTests([]*models.TestCase{outer, mid, inner, after})
		if ord[0].Name != outer.Name || ord[1].Name != mid.Name || ord[2].Name != inner.Name || ord[3].Name != after.Name {
			t.Fatalf("3-level order = [%s %s %s %s], want recorded start order [%s %s %s %s]",
				ord[0].Name, ord[1].Name, ord[2].Name, ord[3].Name,
				outer.Name, mid.Name, inner.Name, after.Name)
		}
		// Inner makes 0 calls (finished), mid makes 0 calls (finished) ->
		// outer must see [m1, m2, m3] in exact recorded order, including on a retry cycle.
		consumeFirst(p, inner, 0)
		consumeFirst(p, mid, 0)
		got1 := consumeFirst(p, outer, 3)
		if len(got1) != 3 || got1[0] != byL["m1"] || got1[1] != byL["m2"] || got1[2] != byL["m3"] {
			t.Fatalf("3-level outer cycle 1 got %v, want [%s %s %s]", got1, byL["m1"], byL["m2"], byL["m3"])
		}
		// Retry outer alone (inner and mid remain finished from cycle 1).
		got2 := consumeFirst(p, outer, 3)
		if len(got2) != 3 || got2[0] != byL["m1"] || got2[1] != byL["m2"] || got2[2] != byL["m3"] {
			t.Fatalf("3-level outer retry cycle 2 got %v, want [%s %s %s]", got2, byL["m1"], byL["m2"], byL["m3"])
		}

		// double: outer [0,120] writes@40,60; inner [20,100] makes 0 calls -> outer gets [40,60].
		dOut := tmplCase(1, "127.0.0.1:8096", http.MethodPost, "/double", nil, `{"items":2}`, recorded(200, nil, "1 2", nil))
		dIn := tmplCase(2, "127.0.0.1:8096", http.MethodPost, "/double", nil, `{"items":0}`, recorded(200, nil, "", nil))
		dOut.HTTPReq.Timestamp, dOut.HTTPResp.Timestamp = ms(0), ms(120)
		dIn.HTTPReq.Timestamp, dIn.HTTPResp.Timestamp = ms(20), ms(100)
		pD, byLD := loadAndPlan(t, "ts-double", []*models.TestCase{dOut, dIn}, []mockSpec{
			{"m1", insertMark, ms(40), ms(42)},
			{"m2", insertMark, ms(60), ms(62)},
		}, true)
		ordD := pD.orderOverlapTests([]*models.TestCase{dOut, dIn})
		var gotD []string
		for _, tc := range ordD {
			if tc.Name == dIn.Name {
				consumeFirst(pD, tc, 0)
			} else {
				gotD = consumeFirst(pD, tc, 2)
			}
		}
		if len(gotD) != 2 || gotD[0] != byLD["m1"] || gotD[1] != byLD["m2"] {
			t.Fatalf("double got %v, want [%s %s]", gotD, byLD["m1"], byLD["m2"])
		}
	})
}

type prConcurrentInstr struct {
	*prInstr
}

func (*prConcurrentInstr) ServesConcurrent() bool { return true }

// TestOverlapInnerFirst_RunTestSet_ExecutesInnerFirstAndReportsRecordedOrder
// runs the real RunTestSet loop (with real non-nil templates.NewRun) on a
// probe2w-shaped overlapping set (outer /probe2, inner /healthz, plus an alone
// /healthz window) and verifies that:
//  1. RunTestSet executes tests in recorded start order [test-1, test-2, test-3];
//  2. while test-2 is still unfinished, alone-window route evidence keeps
//     test-1's ExactServing.Concurrent in recorded order [mock-1, mock-2];
//  3. the user-visible TestReport.Tests stays in recorded order.
func TestOverlapInnerFirst_RunTestSet_ExecutesInnerFirstAndReportsRecordedOrder(t *testing.T) {
	setSwitch(t, true)
	fastWorkerWait(t)

	h := newPartialRunHarness(t, 3, 0)
	ci := &prConcurrentInstr{prInstr: h.instr}
	h.replayer.instrumentation = ci

	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int64) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	// test-1: outer /probe2 [0, 100ms]; test-2: inner /healthz [5, 25ms];
	// test-3: standalone /healthz [200, 210ms] with 0 calls.
	h.cases[0].HTTPReq.Method = models.Method("POST")
	h.cases[0].HTTPReq.URL = "/probe2"
	h.cases[0].HTTPReq.Timestamp = ms(0)
	h.cases[0].HTTPResp.Timestamp = ms(100)
	h.cases[1].HTTPReq.Method = models.Method("GET")
	h.cases[1].HTTPReq.URL = "/healthz"
	h.cases[1].HTTPReq.Timestamp = ms(5)
	h.cases[1].HTTPResp.Timestamp = ms(25)
	h.cases[2].HTTPReq.Method = models.Method("GET")
	h.cases[2].HTTPReq.URL = "/healthz"
	h.cases[2].HTTPReq.Timestamp = ms(200)
	h.cases[2].HTTPResp.Timestamp = ms(210)

	const insertMark = "INSERT INTO marks (kind, at) VALUES ('m', 0)"
	mkSQL := func(name string, reqMS, resMS int64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
				ReqTimestampMock: ms(reqMS),
				ResTimestampMock: ms(resMS),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: insertMark},
					},
				}},
			},
		}
	}
	h.mocks.filtered = []*models.Mock{
		mkSQL("mock-1", 15, 17),
		mkSQL("mock-2", 80, 82),
	}

	h.run(t)

	var openedOrder []string
	var probeCands []string
	for _, p := range h.instr.allParams {
		if p.Exact == nil || p.Exact.Test == "" {
			continue
		}
		openedOrder = append(openedOrder, p.Exact.Test)
		if p.Exact.Test == "test-1" {
			probeCands = append(append([]string(nil), p.Exact.Owned...), p.Exact.Concurrent...)
		}
	}
	if len(openedOrder) != 3 || openedOrder[0] != "test-1" || openedOrder[1] != "test-2" || openedOrder[2] != "test-3" {
		t.Fatalf("RunTestSet execution order = %v, want recorded start order [test-1 test-2 test-3]", openedOrder)
	}
	if len(probeCands) < 2 || probeCands[0] != "mock-1" || probeCands[1] != "mock-2" {
		t.Fatalf("RunTestSet test-1 candidates = %v, want recorded order [mock-1 mock-2]", probeCands)
	}
	if h.report.report == nil || len(h.report.report.Tests) != 3 {
		t.Fatalf("expected 3 tests in TestReport, got %+v", h.report.report)
	}
	gotReport := []string{h.report.report.Tests[0].TestCaseID, h.report.report.Tests[1].TestCaseID, h.report.report.Tests[2].TestCaseID}
	if gotReport[0] != "test-1" || gotReport[1] != "test-2" || gotReport[2] != "test-3" {
		t.Fatalf("user-visible TestReport.Tests order = %v, want recorded order [test-1 test-2 test-3]", gotReport)
	}
}

// TestOverlapPlan_Probe2wAloneWindowRouteEvidence proves the alone-window
// route-evidence rule in real recorded start order (outer test runs BEFORE
// inner test finishes):
//   - probe2w: /healthz has a standalone alone window with 0 calls of the
//     shape -> /healthz does not own m1 -> /orders gets [m1, m2] first.
//   - probe2u_with_alone: /profile has a standalone alone window with 0 calls
//     of the shape -> /orders gets [m1, m2] first.
//   - auditw: /auditimp has a standalone alone window WITH a call of the same
//     shape -> /auditimp keeps ownership of m1 -> /auditexp gets m2, /auditimp gets m1.
//   - auditin: /auditimp has NO alone window -> counts as before -> /auditexp gets m2, /auditimp gets m1.
func TestOverlapPlan_Probe2wAloneWindowRouteEvidence(t *testing.T) {
	base := time.Date(2026, 12, 26, 7, 30, 0, 0, time.UTC)
	ms := func(n int64) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	const readStock = "SELECT stock FROM items WHERE code = 'shop:stock:1'"
	mkSQL := func(name string, reqMS, resMS int64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
				ReqTimestampMock: ms(reqMS),
				ResTimestampMock: ms(resMS),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: readStock},
					},
				}},
			},
		}
	}

	plan := func(t *testing.T, cases []*models.TestCase, mocks []*models.Mock) *exactPlan {
		t.Helper()
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-probe2w", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-probe2w", cases, nil, true, nil, mocks)
		return p
	}

	t.Run("probe2w_real_start_order", func(t *testing.T) {
		orders := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"1"}`, recorded(200, nil, `{"ok":true}`, nil))
		healthIn := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		healthAlone := tmplCase(3, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		orders.HTTPReq.Timestamp, orders.HTTPResp.Timestamp = ms(0), ms(100)
		healthIn.HTTPReq.Timestamp, healthIn.HTTPResp.Timestamp = ms(5), ms(25)
		healthAlone.HTTPReq.Timestamp, healthAlone.HTTPResp.Timestamp = ms(200), ms(210)

		mocks := []*models.Mock{mkSQL("mock-1", 15, 17), mkSQL("mock-2", 80, 82)}
		p := plan(t, []*models.TestCase{orders, healthIn, healthAlone}, mocks)

		// Real recorded start order: orders runs FIRST while healthIn is still unfinished.
		p.noteOverlapBegin(orders.Name)
		cands := append(append([]string(nil), p.ownedServing(orders.Name)...), p.concurrentServing(orders.Name)...)
		if len(cands) < 2 || cands[0] != "mock-1" || cands[1] != "mock-2" {
			t.Fatalf("probe2w in real start order offered %v, want [mock-1 mock-2]", cands)
		}
	})

	t.Run("probe2u_with_alone_real_start_order", func(t *testing.T) {
		orders := tmplCase(1, "shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": "Bearer tenant-a"}, `{"sku":"1"}`, recorded(200, nil, `{"ok":true}`, nil))
		profIn := tmplCase(2, "shop.test", http.MethodGet, "/profile", map[string]string{"Authorization": "Bearer tenant-b"}, "", recorded(200, nil, `{"ok":true}`, nil))
		profAlone := tmplCase(3, "shop.test", http.MethodGet, "/profile", map[string]string{"Authorization": "Bearer tenant-b"}, "", recorded(200, nil, `{"ok":true}`, nil))
		orders.HTTPReq.Timestamp, orders.HTTPResp.Timestamp = ms(0), ms(100)
		profIn.HTTPReq.Timestamp, profIn.HTTPResp.Timestamp = ms(5), ms(25)
		profAlone.HTTPReq.Timestamp, profAlone.HTTPResp.Timestamp = ms(200), ms(210)

		mocks := []*models.Mock{mkSQL("mock-1", 15, 17), mkSQL("mock-2", 80, 82)}
		p := plan(t, []*models.TestCase{orders, profIn, profAlone}, mocks)

		p.noteOverlapBegin(orders.Name)
		cands := append(append([]string(nil), p.ownedServing(orders.Name)...), p.concurrentServing(orders.Name)...)
		if len(cands) < 2 || cands[0] != "mock-1" || cands[1] != "mock-2" {
			t.Fatalf("probe2u_with_alone in real start order offered %v, want [mock-1 mock-2]", cands)
		}
	})

	t.Run("auditw_keeps_inner_ownership", func(t *testing.T) {
		exp := tmplCase(1, "shop.test", http.MethodPost, "/auditexp", nil, `{"qty":1}`, recorded(200, nil, `{"ok":true}`, nil))
		impIn := tmplCase(2, "shop.test", http.MethodPost, "/auditimp", nil, `{"qty":1}`, recorded(200, nil, `{"ok":true}`, nil))
		impAlone := tmplCase(3, "shop.test", http.MethodPost, "/auditimp", nil, `{"qty":1}`, recorded(200, nil, `{"ok":true}`, nil))
		exp.HTTPReq.Timestamp, exp.HTTPResp.Timestamp = ms(0), ms(100)
		impIn.HTTPReq.Timestamp, impIn.HTTPResp.Timestamp = ms(20), ms(60)
		impAlone.HTTPReq.Timestamp, impAlone.HTTPResp.Timestamp = ms(200), ms(220)

		mocks := []*models.Mock{mkSQL("mock-1", 50, 52), mkSQL("mock-2", 90, 92), mkSQL("mock-3", 210, 212)}
		p := plan(t, []*models.TestCase{exp, impIn, impAlone}, mocks)

		p.noteOverlapBegin(exp.Name)
		candsExp := append(append([]string(nil), p.ownedServing(exp.Name)...), p.concurrentServing(exp.Name)...)
		if len(candsExp) < 1 || candsExp[0] != "mock-2" {
			t.Fatalf("auditw exp offered %v, want mock-2 first (imp alone window proved imp makes this call)", candsExp)
		}
	})

	t.Run("auditin_no_alone_keeps_inner_ownership", func(t *testing.T) {
		exp := tmplCase(1, "shop.test", http.MethodPost, "/auditexp", nil, `{"qty":1}`, recorded(200, nil, `{"ok":true}`, nil))
		impIn := tmplCase(2, "shop.test", http.MethodPost, "/auditimp", nil, `{"qty":1}`, recorded(200, nil, `{"ok":true}`, nil))
		exp.HTTPReq.Timestamp, exp.HTTPResp.Timestamp = ms(0), ms(100)
		impIn.HTTPReq.Timestamp, impIn.HTTPResp.Timestamp = ms(20), ms(60)

		mocks := []*models.Mock{mkSQL("mock-1", 50, 52), mkSQL("mock-2", 90, 92)}
		p := plan(t, []*models.TestCase{exp, impIn}, mocks)

		p.noteOverlapBegin(exp.Name)
		candsExp := append(append([]string(nil), p.ownedServing(exp.Name)...), p.concurrentServing(exp.Name)...)
		if len(candsExp) < 1 || candsExp[0] != "mock-2" {
			t.Fatalf("auditin (no alone window) exp offered %v, want mock-2 first", candsExp)
		}
	})
}
