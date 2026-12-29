package replay

import (
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestOverlapPlan_FinishedForcedLeftoverPreservesOrderBeforeOpenForced(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	const readSQL = "SELECT seat FROM seats WHERE room = $1"

	// Three overlapping tests on the same endpoint with identical requests so
	// Step (1) leaves the component open (winHasOpen=true). Distinct response
	// values tied to each test's HTTP response soft-force mock-1 to test-1 and
	// mock-2 to test-3, while mock-3 has no response tie and stays open.
	buildPlan := func(t *testing.T) *exactPlan {
		t.Helper()
		t1 := tmplCase(1, "seats.test", http.MethodGet, "/seats", nil, "", recorded(200, nil, `{"seat":"S-101"}`, nil))
		t2 := tmplCase(2, "seats.test", http.MethodGet, "/seats", nil, "", recorded(200, nil, `{"seat":"S-999"}`, nil))
		t3 := tmplCase(3, "seats.test", http.MethodGet, "/seats", nil, "", recorded(200, nil, `{"seat":"S-303"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(180)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(50), ms(250)
		t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(100), ms(300)

		mocks := []*models.Mock{
			makePGQueryWithBind("mock-0", "read", readSQL, "room-a", "seat", "S-000", "SELECT 1", ms(10), ms(20)),
			makePGQueryWithBind("mock-1", "read", readSQL, "room-a", "seat", "S-101", "SELECT 1", ms(150), ms(160)),
			makePGQueryWithBind("mock-2", "read", readSQL, "room-a", "seat", "S-303", "SELECT 1", ms(212), ms(220)),
			makePGQueryWithBind("mock-3", "read", readSQL, "room-a", "seat", "S-404", "SELECT 1", ms(230), ms(240)),
		}
		cases := []*models.TestCase{t1, t2, t3}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("seats-set", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("seats-set", cases, nil, true, nil, mocks)
		return p
	}

	t.Run("unconsumed_finished_forced_leftover_stays_before_open_forced", func(t *testing.T) {
		p := buildPlan(t)
		// test-1 consumes mock-0 and ends, leaving its forced mock-1 unconsumed.
		p.noteOverlapBegin("test-1")
		p.noteOverlapDone("test-1", []models.MockState{{Name: "mock-0"}})

		p.noteOverlapBegin("test-3")
		cands := p.concurrentServing("test-3")
		i1 := indexOfMock(cands, "mock-1")
		i2 := indexOfMock(cands, "mock-2")
		if i1 < 0 || i2 < 0 {
			t.Fatalf("expected both mock-1 and mock-2 in test-3 candidates, got %v", cands)
		}
		if i1 >= i2 {
			t.Fatalf("finished test unconsumed leftover mock-1 (idx=%d) jumped by later open forced mock-2 (idx=%d): %v", i1, i2, cands)
		}
	})

	t.Run("consumed_earlier_forced_keeps_open_forced_first", func(t *testing.T) {
		p := buildPlan(t)
		// test-1 consumes mock-1 before ending, so mock-2 stays Tier 1 for test-3.
		p.noteOverlapBegin("test-1")
		p.noteOverlapDone("test-1", []models.MockState{{Name: "mock-1"}})

		p.noteOverlapBegin("test-3")
		cands := p.concurrentServing("test-3")
		if len(cands) == 0 || cands[0] != "mock-2" {
			t.Fatalf("expected mock-2 first when mock-1 was already consumed, got %v", cands)
		}
	})
}

func TestOverlapPlan_UnprovenFileComponentPreservesUniqueMappingOrder(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	const readSQL = "SELECT val FROM ticks WHERE k = $1"

	// test-1 [0..100] and test-2 [20..40] overlap; test-3 [90..150] overlaps
	// test-1 and is omitted from mappings.yaml so Step (1) skips with
	// missing_test_count and no Step (2a)/(2b) forced evidence exists.
	// mock-1 [25..35] sits inside inner window test-2 (so OwnerOfSpan would pick
	// test-2), while mappings.yaml uniquely lists mock-1 under test-1 and mock-2
	// [36..39] under test-2 (mock-2 is outside test-3's window [90..150]).
	t1 := tmplCase(1, "ticks.test", http.MethodGet, "/tick", nil, "", recorded(200, nil, `{"ok":true}`, nil))
	t2 := tmplCase(2, "ticks.test", http.MethodGet, "/tick", nil, "", recorded(200, nil, `{"ok":true}`, nil))
	t3 := tmplCase(3, "ticks.test", http.MethodGet, "/tick", nil, "", recorded(200, nil, `{"ok":true}`, nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(40)
	t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(90), ms(150)

	mocks := []*models.Mock{
		makePGQueryWithBind("mock-1", "read", readSQL, "k1", "val", "v1", "SELECT 1", ms(25), ms(35)),
		makePGQueryWithBind("mock-2", "read", readSQL, "k1", "val", "v2", "SELECT 1", ms(36), ms(39)),
	}
	cases := []*models.TestCase{t1, t2, t3}

	mappingEntries := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-1"}},
		"test-2": {{Name: "mock-2"}},
	}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ticks-set", cases, "keploy-test-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidatesWithCounts("ticks-set", cases, nil, true, mappingEntries, mocks)

	if p.overlap == nil || !p.overlap.isFileUnprovenComp(0) {
		t.Fatalf("expected unproven file component fallback to activate")
	}

	// test-1 must see its mappings.yaml mock-1 first despite OwnerOfSpan favoring test-2.
	p.noteOverlapBegin("test-1")
	cands1 := p.concurrentServing("test-1")
	if len(cands1) == 0 || cands1[0] != "mock-1" {
		t.Fatalf("test-1 candidates: got %v, want mock-1 first", cands1)
	}
	p.noteOverlapDone("test-1", []models.MockState{{Name: "mock-1"}})

	// Omitted test-3 opens before test-2: Tier 2 out-of-window fallback must NOT
	// steal mock-2 while unfinished test-2 uniquely owns it in mappings.yaml.
	p.noteOverlapBegin("test-3")
	cands3 := p.concurrentServing("test-3")
	if indexOfMock(cands3, "mock-2") >= 0 {
		t.Fatalf("omitted test-3 stole unfinished test-2 listed mock-2 in Tier 2 fallback: %v", cands3)
	}
	p.noteOverlapDone("test-3", nil)

	// test-2 opens and gets its uniquely listed mock-2 first.
	p.noteOverlapBegin("test-2")
	cands2 := p.concurrentServing("test-2")
	if len(cands2) == 0 || cands2[0] != "mock-2" {
		t.Fatalf("test-2 candidates: got %v, want mock-2 first", cands2)
	}
}

func TestOverlapPlan_ProvenOrRouteFilteredComponentIgnoresFileFallback(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	const readSQL = "SELECT val FROM items WHERE id = $1"

	t.Run("step1_solved_component_keeps_proven_plan", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodGet, "/a", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		t2 := tmplCase(2, "shop.test", http.MethodGet, "/b", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(80)

		mocks := []*models.Mock{
			makePGQueryWithBind("mock-1", "read", readSQL, "1", "val", "v1", "SELECT 1", ms(10), ms(15)),
			makePGQueryWithBind("mock-2", "read", readSQL, "1", "val", "v2", "SELECT 1", ms(30), ms(35)),
		}
		cases := []*models.TestCase{t1, t2}
		mappingEntries := map[string][]models.MockEntry{
			"test-1": {{Name: "mock-1"}},
			"test-2": {{Name: "mock-2"}},
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("solved-set", cases, "keploy-test-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("solved-set", cases, nil, true, mappingEntries, mocks)

		if p.overlap != nil && p.overlap.isFileUnprovenComp(0) {
			t.Fatalf("expected Step (1) solved component not to activate unproven file fallback")
		}
	})

	t.Run("route_filtered_component_keeps_route_plan", func(t *testing.T) {
		// /orders overlaps /healthz, and standalone /healthz alone windows prove
		// /healthz never runs readSQL (routeFiltered=true), while an omitted
		// third overlapping test suppresses Step (1) count solving.
		orders := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		healthIn := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		omitted := tmplCase(3, "shop.test", http.MethodPost, "/orders", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		ordersAlone := tmplCase(4, "shop.test", http.MethodPost, "/orders", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		healthAlone := tmplCase(5, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		orders.HTTPReq.Timestamp, orders.HTTPResp.Timestamp = ms(0), ms(100)
		healthIn.HTTPReq.Timestamp, healthIn.HTTPResp.Timestamp = ms(20), ms(40)
		omitted.HTTPReq.Timestamp, omitted.HTTPResp.Timestamp = ms(80), ms(140)
		ordersAlone.HTTPReq.Timestamp, ordersAlone.HTTPResp.Timestamp = ms(300), ms(350)
		healthAlone.HTTPReq.Timestamp, healthAlone.HTTPResp.Timestamp = ms(400), ms(450)

		mocks := []*models.Mock{
			makePGQueryWithBind("mock-1", "read", readSQL, "1", "val", "v1", "SELECT 1", ms(25), ms(35)),
			makePGQueryWithBind("mock-2", "read", readSQL, "1", "val", "v2", "SELECT 1", ms(310), ms(320)),
		}
		cases := []*models.TestCase{orders, healthIn, omitted, ordersAlone, healthAlone}
		mappingEntries := map[string][]models.MockEntry{
			"test-1": {},
			"test-2": {{Name: "mock-1"}},
			"test-4": {{Name: "mock-2"}},
			"test-5": {},
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("route-set", cases, "keploy-test-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("route-set", cases, nil, true, mappingEntries, mocks)

		if p.overlap != nil && p.overlap.isFileUnprovenComp(0) {
			t.Fatalf("expected route-filtered component not to activate unproven file fallback")
		}
	})
}

func TestOverlapPlan_FinishedForcedLeftoverDefersLaterOpenForced_Direct(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	const readSQL = "SELECT seat FROM seats WHERE room = $1"
	t1 := tmplCase(1, "seats.test", http.MethodGet, "/seats", nil, "", recorded(200, nil, `{"seat":"S-101"}`, nil))
	t2 := tmplCase(2, "seats.test", http.MethodGet, "/seats", nil, "", recorded(200, nil, `{"seat":"S-999"}`, nil))
	t3 := tmplCase(3, "seats.test", http.MethodGet, "/seats", nil, "", recorded(200, nil, `{"seat":"S-303"}`, nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(180)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(50), ms(250)
	t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(100), ms(300)

	mocks := []*models.Mock{
		makePGQueryWithBind("mock-0", "read", readSQL, "room-a", "seat", "S-000", "SELECT 1", ms(10), ms(20)),
		makePGQueryWithBind("mock-1", "read", readSQL, "room-a", "seat", "S-101", "SELECT 1", ms(150), ms(160)),
		makePGQueryWithBind("mock-2", "read", readSQL, "room-a", "seat", "S-303", "SELECT 1", ms(212), ms(220)),
		makePGQueryWithBind("mock-3", "read", readSQL, "room-a", "seat", "S-404", "SELECT 1", ms(230), ms(240)),
	}
	cases := []*models.TestCase{t1, t2, t3}
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("seats-set", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidatesWithCounts("seats-set", cases, nil, true, nil, mocks)

	// Explicitly arm forced ownership (mock-1 -> test-1, mock-2 -> test-3) with
	// open calls in the component (winHasOpen=true), exercising the exact
	// case op.finished[forced] -> defer later open-test forced mock path.
	p.overlap.hasForced = true
	p.overlap.forcedOwner = []int32{-1, 0, 2, -1}
	p.overlap.forcedSoft = []bool{false, true, true, false}
	p.overlap.winHasOpen = []bool{true, true, true}

	p.noteOverlapBegin("test-1")
	p.noteOverlapDone("test-1", []models.MockState{{Name: "mock-0"}})

	p.noteOverlapBegin("test-3")
	cands := p.concurrentServing("test-3")
	i1 := indexOfMock(cands, "mock-1")
	i2 := indexOfMock(cands, "mock-2")
	if i1 < 0 || i2 < 0 {
		t.Fatalf("expected both mock-1 and mock-2 in test-3 candidates, got %v", cands)
	}
	if i1 >= i2 {
		t.Fatalf("finished test unconsumed leftover mock-1 (idx=%d) jumped by later open forced mock-2 (idx=%d): %v", i1, i2, cands)
	}
}

func TestOverlapPlan_UnprovenFileOrderBeatsSpanAndBlocksTier2Steal(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	const readSQL = "SELECT val FROM ticks WHERE k = $1"
	t1 := tmplCase(1, "ticks.test", http.MethodGet, "/tick", nil, "", recorded(200, nil, `{"ok":true}`, nil))
	t2 := tmplCase(2, "ticks.test", http.MethodGet, "/tick", nil, "", recorded(200, nil, `{"ok":true}`, nil))
	t3 := tmplCase(3, "ticks.test", http.MethodGet, "/tick", nil, "", recorded(200, nil, `{"ok":true}`, nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(40)
	t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(90), ms(150)

	mocks := []*models.Mock{
		makePGQueryWithBind("mock-a", "read", readSQL, "k1", "val", "va", "SELECT 1", ms(5), ms(15)),
		makePGQueryWithBind("mock-b", "read", readSQL, "k1", "val", "vb", "SELECT 1", ms(25), ms(35)),
	}
	cases := []*models.TestCase{t1, t2, t3}
	mappingEntries := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-b"}},
		"test-2": {{Name: "mock-a"}},
	}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ticks-set", cases, "keploy-test-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidatesWithCounts("ticks-set", cases, nil, true, mappingEntries, mocks)

	p.noteOverlapBegin("test-1")
	cands1 := p.concurrentServing("test-1")
	if len(cands1) == 0 || cands1[0] != "mock-b" {
		t.Fatalf("test-1 candidates: got %v, want mock-b first (mappings.yaml order)", cands1)
	}
	p.noteOverlapDone("test-1", []models.MockState{{Name: "mock-b"}})

	p.noteOverlapBegin("test-3")
	cands3 := p.concurrentServing("test-3")
	if indexOfMock(cands3, "mock-a") >= 0 {
		t.Fatalf("omitted test-3 stole unfinished test-2 listed mock-a in Tier 2 fallback: %v", cands3)
	}
	p.noteOverlapDone("test-3", nil)

	p.noteOverlapBegin("test-2")
	cands2 := p.concurrentServing("test-2")
	if len(cands2) == 0 || cands2[0] != "mock-a" {
		t.Fatalf("test-2 candidates: got %v, want mock-a first", cands2)
	}
}
