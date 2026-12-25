package replay

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestMarkedMappings_ReaderReordersOnlyAndRespectsGuards(t *testing.T) {
	base := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
	tc1.Name = "post-orders-1"
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(120)

	tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
	tc2.Name = "post-orders-2"
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(30), ms(250)

	cases := []*models.TestCase{tc1, tc2}
	m0 := recordedHTTPPostMock("mock-0", "svc.local", "/marks", `{"at":1}`, `{"value":"0"}`, ms(10))
	m1 := recordedHTTPPostMock("mock-1", "svc.local", "/marks", `{"at":1}`, `{"value":"1"}`, ms(60))
	m2 := recordedHTTPPostMock("mock-2", "svc.local", "/marks", `{"at":1}`, `{"value":"2"}`, ms(90))
	m3 := recordedHTTPPostMock("mock-3", "svc.local", "/marks", `{"at":1}`, `{"value":"3"}`, ms(200))
	mocks := []*models.Mock{m0, m1, m2, m3}

	mkEntry := func(mk *models.Mock) models.MockEntry {
		return models.MockEntry{
			Name:             mk.Name,
			Kind:             string(mk.Kind),
			ReqTimestampMock: mk.Spec.ReqTimestampMock.Format(time.RFC3339Nano),
		}
	}

	buildPlan := func(t *testing.T, mapping *models.Mapping, cfg *config.Config) *exactPlan {
		t.Helper()
		dir := t.TempDir()
		db := mapdb.New(zap.NewNop(), dir, "mappings")
		if mapping != nil {
			if err := db.Insert(context.Background(), mapping); err != nil {
				t.Fatalf("mapdb.Insert: %v", err)
			}
		}
		if cfg == nil {
			cfg = &config.Config{}
		}
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          cfg,
			instrument:      true,
			mappingDB:       db,
			instrumentation: servesConcurrent(true),
		}
		expected, worker, _, _, _, counts, marks, err := r.provenMappingsWithMarks(context.Background(), "test-set-0")
		if err != nil {
			t.Fatalf("provenMappingsWithMarks: %v", err)
		}
		fromWindows := len(expected) == 0
		if fromWindows {
			expected, worker, _ = r.windowOwnershipOf("test-set-0", cases, "from-windows", nil, mocks, nil)
		}
		p := newExactPlanWithExcluded(expected, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("test-set-0", cases, nil, fromWindows, counts, mocks, nil)
		p.setVerifiedOverlapMarks(marks, mocks, nil)
		return p
	}

	t.Run("unmarked_keploy_test_file_keeps_planner_order", func(t *testing.T) {
		p := buildPlan(t, &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-1", Mocks: []models.MockEntry{mkEntry(m0), mkEntry(m1)}},
				{ID: "post-orders-2", Mocks: []models.MockEntry{mkEntry(m3), mkEntry(m2)}},
			},
		}, nil)
		p.noteOverlapBegin("post-orders-2")
		cands := p.overlapCandidatesFor("post-orders-2")
		// Without ExactVerified, m1 (60ms) precedes m2 (90ms) and m3 (200ms).
		if len(cands) < 3 || cands[0] == "mock-3" {
			t.Fatalf("unmarked source: keploy test unexpectedly promoted mock-3: %v", cands)
		}
	})

	t.Run("marked_entries_promote_to_front_sorted_by_req_timestamp_asc", func(t *testing.T) {
		// List m3 (200ms) before m2 (90ms) in mappings.yaml to verify ASC sort.
		t2Entries := []models.MockEntry{mkEntry(m3), mkEntry(m2)}
		p := buildPlan(t, &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-1", Mocks: []models.MockEntry{mkEntry(m0), mkEntry(m1)}},
				{ID: "post-orders-2", Mocks: t2Entries, ExactVerified: models.ExactVerifiedDigest(t2Entries)},
			},
		}, nil)
		p.noteOverlapBegin("post-orders-2")
		cands := p.overlapCandidatesFor("post-orders-2")
		if len(cands) < 3 || cands[0] != "mock-2" || cands[1] != "mock-3" {
			t.Fatalf("marked post-orders-2 candidates = %v, want [mock-2 mock-3 ...] first", cands)
		}
		if !slices.Contains(cands, "mock-1") {
			t.Fatalf("marked post-orders-2 dropped unmarked in-window candidate mock-1: %v", cands)
		}
	})

	t.Run("stale_digest_or_mismatched_timestamp_ignored", func(t *testing.T) {
		t2Entries := []models.MockEntry{mkEntry(m3), mkEntry(m2)}
		// Digest computed for a different list simulates older keploy rewrite.
		staleDigest := models.ExactVerifiedDigest([]models.MockEntry{mkEntry(m1)})
		pStale := buildPlan(t, &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-2", Mocks: t2Entries, ExactVerified: staleDigest},
			},
		}, nil)
		pStale.noteOverlapBegin("post-orders-2")
		if cands := pStale.overlapCandidatesFor("post-orders-2"); len(cands) > 0 && cands[0] == "mock-2" {
			t.Fatalf("stale digest unexpectedly reordered post-orders-2: %v", cands)
		}

		// Valid digest over entries whose ReqTimestampMock disagrees with loaded m2.
		drifted := []models.MockEntry{
			mkEntry(m3),
			{Name: m2.Name, Kind: string(m2.Kind), ReqTimestampMock: ms(999).Format(time.RFC3339Nano)},
		}
		pDrift := buildPlan(t, &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-2", Mocks: drifted, ExactVerified: models.ExactVerifiedDigest(drifted)},
			},
		}, nil)
		pDrift.noteOverlapBegin("post-orders-2")
		if cands := pDrift.overlapCandidatesFor("post-orders-2"); len(cands) > 0 && cands[0] == "mock-2" {
			t.Fatalf("timestamp-mismatched mark unexpectedly reordered post-orders-2: %v", cands)
		}
	})

	t.Run("duplicate_mark_across_two_tests_ignored", func(t *testing.T) {
		t1Entries := []models.MockEntry{mkEntry(m0), mkEntry(m2)}
		t2Entries := []models.MockEntry{mkEntry(m2), mkEntry(m3)}
		p := buildPlan(t, &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-1", Mocks: t1Entries, ExactVerified: models.ExactVerifiedDigest(t1Entries)},
				{ID: "post-orders-2", Mocks: t2Entries, ExactVerified: models.ExactVerifiedDigest(t2Entries)},
			},
		}, nil)
		p.noteOverlapBegin("post-orders-2")
		cands := p.overlapCandidatesFor("post-orders-2")
		// m2 is claimed by both marked tests so its mark is ignored; m3 is
		// uniquely claimed by post-orders-2 so m3 moves to front ahead of m1/m2.
		if len(cands) < 3 || cands[0] != "mock-3" {
			t.Fatalf("duplicate mark handling: got %v, want mock-3 first (mock-2 mark ignored)", cands)
		}
		if cands[1] == "mock-2" {
			t.Fatalf("duplicate-marked mock-2 stayed promoted ahead of mock-1: %v", cands)
		}
	})

	t.Run("never_adds_outside_window_mock_not_offered_by_planner", func(t *testing.T) {
		// post-orders-2's mark names outside-window mock-0 (recorded at 10ms,
		// inside unselected post-orders-1). Reader must NOT add mock-0.
		t2Entries := []models.MockEntry{mkEntry(m0), mkEntry(m3)}
		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"test-set-0": {"post-orders-2"}}
		p := buildPlan(t, &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-2", Mocks: t2Entries, ExactVerified: models.ExactVerifiedDigest(t2Entries)},
			},
		}, cfg)
		p.noteOverlapBegin("post-orders-2")
		cands := p.overlapCandidatesFor("post-orders-2")
		if slices.Contains(cands, "mock-0") {
			t.Fatalf("marked entry bypassed planner and added outside-window mock-0: %v", cands)
		}
		if len(cands) == 0 || cands[0] != "mock-3" {
			t.Fatalf("expected in-window marked mock-3 promoted to front without adding mock-0, got %v", cands)
		}
	})

	t.Run("unplanned_overlap_path_reorders_without_adding_and_leaves_owned_intact", func(t *testing.T) {
		// Distinct endpoints -> hasGroups=false, hasForced=false (unplanned path).
		u1 := recordedHTTPPostMock("u-1", "svc.local", "/a", `{"x":1}`, `{"v":"a"}`, ms(40))
		u2 := recordedHTTPPostMock("u-2", "svc.local", "/b", `{"x":2}`, `{"v":"b"}`, ms(50))
		u3 := recordedHTTPPostMock("u-3", "svc.local", "/c", `{"x":3}`, `{"v":"c"}`, ms(60))
		uOut := recordedHTTPPostMock("u-out", "svc.local", "/z", `{"x":9}`, `{"v":"z"}`, ms(10))
		uMocks := []*models.Mock{uOut, u1, u2, u3}

		explicit := map[string][]models.MockEntry{
			"post-orders-1": {mkEntry(uOut), mkEntry(u1), mkEntry(u2)},
			"post-orders-2": {mkEntry(u3)},
		}
		p := newExactPlanWithExcluded(explicit, nil, nil, uMocks, nil)
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, false, uMocks, nil)
		// Mark u2 (50ms) and outside-window uOut (10ms) for post-orders-2.
		p.setVerifiedOverlapMarks(map[string][]models.MockEntry{
			"post-orders-2": {mkEntry(uOut), mkEntry(u2)},
		}, uMocks, nil)

		cands := p.overlapCandidatesFor("post-orders-2")
		if slices.Contains(cands, "u-out") {
			t.Fatalf("unplanned path added outside-window u-out: %v", cands)
		}
		if !slices.Equal(cands, []string{"u-2", "u-1"}) {
			t.Fatalf("unplanned path cands = %v, want [u-2 u-1]", cands)
		}
		// Owned for post-orders-1 must stay untouched in recorded order.
		if owned := p.ownedServing("post-orders-1"); !slices.Equal(owned, []string{"u-out", "u-1", "u-2"}) {
			t.Fatalf("ownedServing altered by marks: got %v", owned)
		}
	})
}

func TestMarkedMappings_NeverOverrulesDifferentInStrictHTTP(t *testing.T) {
	t.Setenv(provenswitch.Env, "0")
	base := time.Date(2026, 12, 25, 13, 10, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	host := "marked-diff.local"
	tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/item/1", nil, "", recorded(200, nil, `{"item":"one"}`, nil))
	tc1.Name = "test-1"
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(120)

	tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/item/2", nil, "", recorded(200, nil, `{"item":"two"}`, nil))
	tc2.Name = "test-2"
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(30), ms(200)

	cases := []*models.TestCase{tc1, tc2}
	m1 := recordedHTTPPostMock("mock-one", host, "/lookup", `{"sku":"SKU-1"}`, `{"item":"one"}`, ms(50))
	m2 := recordedHTTPPostMock("mock-two", host, "/lookup", `{"sku":"SKU-2"}`, `{"item":"two"}`, ms(80))
	mocks := []*models.Mock{m1, m2}

	dir := t.TempDir()
	db := mapdb.New(zap.NewNop(), dir, "mappings")
	// Deliberately point test-2's verified mark at mock-one (SKU-1), which is
	// Different from test-2's live SKU-2 request.
	wrongForT2 := []models.MockEntry{{Name: m1.Name, Kind: string(m1.Kind), ReqTimestampMock: m1.Spec.ReqTimestampMock.Format(time.RFC3339Nano)}}
	if err := db.Insert(context.Background(), &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		Source:    models.MappingSourceKeployTest,
		TestCases: []models.MappedTestCase{
			{ID: "test-2", Mocks: wrongForT2, ExactVerified: models.ExactVerifiedDigest(wrongForT2)},
		},
	}); err != nil {
		t.Fatalf("mapdb.Insert: %v", err)
	}

	var instr *realExactHTTPInstr
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/item/1", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			st, body, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/lookup", `{"sku":"SKU-1"}`)
			if err != nil || st != http.StatusOK {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
		mux.HandleFunc("/item/2", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			st, body, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/lookup", `{"sku":"SKU-2"}`)
			if err != nil || st != http.StatusOK {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
	})
	for _, tc := range cases {
		tc.HTTPReq.URL = strings.Replace(tc.HTTPReq.URL, "http://127.0.0.1:8080", app.srv.URL, 1)
	}

	h := newTmplHarness(t, &tmplConf{}, cases, nil)
	h.r.mappingDB = db
	h.r.mockDB = &prMockDB{filtered: mocks}
	instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
	t.Cleanup(func() { instr.mm.Close() })
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)
	h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-2"}}

	h.run(t)
	res := h.result(t, "test-2")
	if res.Status != models.TestStatusPassed {
		t.Fatalf("test-2 failed when marked mock was Different: status=%s body=%q", res.Status, res.Res.Body)
	}
}

type markTestHooks struct {
	TestHooks
	rescueFailed bool
}

func (h *markTestHooks) BeforeTestResult(_ context.Context, _, _ string, results []models.TestResult) error {
	if h.rescueFailed {
		for i := range results {
			if results[i].Status == models.TestStatusFailed {
				results[i].Status = models.TestStatusPassed
			}
		}
	}
	return nil
}

type markTestInstr struct {
	*prInstr
	mu           sync.Mutex
	consumedByTC map[string][]models.MockState
	missByTC     map[string][]models.UnmatchedCall
	activeTC     string
	emitted      map[string]bool
	missEmitted  map[string]bool
	supported    bool
}

func (m *markTestInstr) setActive(tc string) {
	m.mu.Lock()
	m.activeTC = tc
	m.mu.Unlock()
}

func (m *markTestInstr) SupportsExactServing(_ context.Context) (bool, error) {
	return m.supported, nil
}

func (m *markTestInstr) GetConsumedMocks(_ context.Context) ([]models.MockState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeTC == "" || m.emitted[m.activeTC] {
		return nil, nil
	}
	m.emitted[m.activeTC] = true
	return append([]models.MockState(nil), m.consumedByTC[m.activeTC]...), nil
}

func (m *markTestInstr) GetMockErrors(_ context.Context) ([]models.UnmatchedCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeTC == "" || m.missEmitted[m.activeTC] {
		return nil, nil
	}
	m.missEmitted[m.activeTC] = true
	return append([]models.UnmatchedCall(nil), m.missByTC[m.activeTC]...), nil
}

func TestMarkedMappings_WriterGatesThroughRunTestSet(t *testing.T) {
	t.Setenv(provenswitch.Env, "0")
	base := time.Date(2026, 12, 25, 13, 20, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	runScenario := func(
		t *testing.T,
		existing *models.Mapping,
		selected []string,
		updateMapping bool,
		exactAgent bool,
		failTC2 bool,
		rescueFailed bool,
		missTC1 bool,
	) *models.Mapping {
		t.Helper()
		dir := t.TempDir()
		db := mapdb.New(zap.NewNop(), dir, "mappings")
		if existing != nil {
			if err := db.Insert(context.Background(), existing); err != nil {
				t.Fatalf("seed Insert: %v", err)
			}
		}

		tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/t1", nil, "", recorded(200, nil, `{"ok":1}`, nil))
		tc1.Name = "test-1"
		tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(100)

		tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/t2", nil, "", recorded(200, nil, `{"ok":2}`, nil))
		tc2.Name = "test-2"
		tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(30), ms(200)

		tc3 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/t3", nil, "", recorded(200, nil, `{"ok":3}`, nil))
		tc3.Name = "test-3"
		tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = ms(250), ms(350)

		cases := []*models.TestCase{tc1, tc2, tc3}
		m1 := recordedHTTPPostMock("mock-1", "svc.local", "/a", `{"n":1}`, `{"ok":1}`, ms(10))
		m2 := recordedHTTPPostMock("mock-2", "svc.local", "/b", `{"n":2}`, `{"ok":2}`, ms(120))
		m3 := recordedHTTPPostMock("mock-3", "svc.local", "/c", `{"n":3}`, `{"ok":3}`, ms(280))
		mocks := []*models.Mock{m1, m2, m3}

		var instr *markTestInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/t1", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				if instr != nil {
					instr.setActive("test-1")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":1}`)
			})
			mux.HandleFunc("/t2", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				if instr != nil {
					instr.setActive("test-2")
				}
				w.Header().Set("Content-Type", "application/json")
				if failTC2 {
					_, _ = io.WriteString(w, `{"ok":999}`)
					return
				}
				_, _ = io.WriteString(w, `{"ok":2}`)
			})
			mux.HandleFunc("/t3", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				if instr != nil {
					instr.setActive("test-3")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":3}`)
			})
		})
		for _, tc := range cases {
			tc.HTTPReq.URL = strings.Replace(tc.HTTPReq.URL, "http://127.0.0.1:8080", app.srv.URL, 1)
		}

		consumed := map[string][]models.MockState{
			"test-1": {{Name: m1.Name, Kind: m1.Kind, ReqTimestampMock: m1.Spec.ReqTimestampMock.Format(time.RFC3339Nano)}},
			"test-2": {{Name: m2.Name, Kind: m2.Kind, ReqTimestampMock: m2.Spec.ReqTimestampMock.Format(time.RFC3339Nano)}},
			"test-3": {{Name: m3.Name, Kind: m3.Kind, ReqTimestampMock: m3.Spec.ReqTimestampMock.Format(time.RFC3339Nano)}},
		}
		misses := map[string][]models.UnmatchedCall{}
		if missTC1 {
			misses["test-1"] = []models.UnmatchedCall{{Protocol: string(models.HTTP), ActualSummary: "GET /missed"}}
		}

		h := newTmplHarness(t, &tmplConf{}, cases, func(cfg *config.Config) {
			cfg.Test.Mocking = true
		})
		h.r.mappingDB = db
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.config.Agent.AgentURI = "http://127.0.0.1:36789/agent"
		h.r.config.Test.UpdateTestMapping = updateMapping
		if len(selected) > 0 {
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": selected}
		}
		instr = &markTestInstr{
			prInstr:      h.r.instrumentation.(*prInstr),
			consumedByTC: consumed,
			missByTC:     misses,
			emitted:      map[string]bool{},
			missEmitted:  map[string]bool{},
			supported:    exactAgent,
		}
		h.r.instrumentation = instr
		baseHooks := newHooks(prLogger(), h.r.config, instr, false)
		h.r.hookImpl = &markTestHooks{
			TestHooks:    baseHooks,
			rescueFailed: rescueFailed,
		}
		h.run(t)

		exists, err := db.Exists(context.Background(), "test-set-0")
		if err != nil {
			t.Fatalf("db.Exists: %v", err)
		}
		if !exists {
			return nil
		}
		got, err := db.GetMapping(context.Background(), "test-set-0")
		if err != nil {
			t.Fatalf("db.GetMapping: %v", err)
		}
		return got
	}

	byID := func(m *models.Mapping) map[string]models.MappedTestCase {
		res := make(map[string]models.MappedTestCase)
		if m == nil {
			return res
		}
		for _, tc := range m.TestCases {
			res[tc.ID] = tc
		}
		return res
	}

	t.Run("create_marks_clean_pass_only_never_hook_rescued_or_swallowed_miss", func(t *testing.T) {
		got := runScenario(t, nil, nil, false, true, true, true, true)
		if got == nil {
			t.Fatal("expected mappings.yaml to be created")
		}
		m := byID(got)
		// test-1 passed with a swallowed data-plane miss -> written, NOT marked.
		if tc1, ok := m["test-1"]; !ok || tc1.ExactVerified != "" {
			t.Fatalf("swallowed-miss test-1 should be unmarked, got %+v", tc1)
		}
		// test-2 failed pre-hook and was rescued by BeforeTestResult -> written, NOT marked.
		if tc2, ok := m["test-2"]; !ok || tc2.ExactVerified != "" {
			t.Fatalf("hook-rescued test-2 should be unmarked, got %+v", tc2)
		}
		// test-3 passed cleanly pre-hook with zero misses -> marked with digest.
		tc3, ok := m["test-3"]
		if !ok || tc3.ExactVerified == "" || tc3.ExactVerified != models.ExactVerifiedDigest(tc3.Mocks) {
			t.Fatalf("clean-pass test-3 should have valid ExactVerified digest, got %+v", tc3)
		}
	})

	t.Run("legacy_agent_never_marks_and_clears_stale_mark_on_update", func(t *testing.T) {
		m1Entry := []models.MockEntry{{Name: "mock-1", Kind: "Http", ReqTimestampMock: ms(10).Format(time.RFC3339Nano)}}
		existing := &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: m1Entry, ExactVerified: models.ExactVerifiedDigest(m1Entry)},
			},
		}
		got := runScenario(t, existing, nil, true, false, false, false, false)
		m := byID(got)
		for _, id := range []string{"test-1", "test-2", "test-3"} {
			if tc := m[id]; tc.ExactVerified != "" {
				t.Fatalf("legacy agent run must never leave %s marked, got %+v", id, tc)
			}
		}
	})

	t.Run("selected_subset_with_update_test_mapping_updates_and_marks_only_selected", func(t *testing.T) {
		m1Entry := []models.MockEntry{{Name: "mock-1", Kind: "Http", ReqTimestampMock: ms(10).Format(time.RFC3339Nano)}}
		m3Entry := []models.MockEntry{{Name: "mock-3", Kind: "Http", ReqTimestampMock: ms(280).Format(time.RFC3339Nano)}}
		d1 := models.ExactVerifiedDigest(m1Entry)
		existing := &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: m1Entry, ExactVerified: d1},
				{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-old", Kind: "Http"}}},
				{ID: "test-3", Mocks: m3Entry},
			},
		}
		got := runScenario(t, existing, []string{"test-2"}, true, true, false, false, false)
		m := byID(got)
		if m["test-1"].ExactVerified != d1 {
			t.Fatalf("unselected test-1 lost existing ExactVerified mark: %+v", m["test-1"])
		}
		tc2 := m["test-2"]
		if len(tc2.Mocks) != 1 || tc2.Mocks[0].Name != "mock-2" {
			t.Fatalf("selected test-2 mocks were not updated: %+v", tc2)
		}
		if tc2.ExactVerified == "" || tc2.ExactVerified != models.ExactVerifiedDigest(tc2.Mocks) {
			t.Fatalf("selected test-2 did not receive valid ExactVerified digest: %+v", tc2)
		}
		if m["test-3"].ExactVerified != "" {
			t.Fatalf("unselected unmarked test-3 unexpectedly changed: %+v", m["test-3"])
		}
	})

	t.Run("default_run_does_not_rewrite_existing_unmarked_file_and_failing_test_keeps_mark", func(t *testing.T) {
		m2Entry := []models.MockEntry{{Name: "mock-2", Kind: "Http", ReqTimestampMock: ms(120).Format(time.RFC3339Nano)}}
		d2 := models.ExactVerifiedDigest(m2Entry)
		existing := &models.Mapping{
			Version:   string(models.V1Beta1),
			Kind:      models.MappingKind,
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
				{ID: "test-2", Mocks: m2Entry, ExactVerified: d2},
				{ID: "test-3", Mocks: []models.MockEntry{{Name: "mock-3", Kind: "Http"}}},
			},
		}
		// Default run (updateMapping=false) leaves existing file untouched.
		gotDefault := runScenario(t, existing, nil, false, true, false, false, false)
		mDef := byID(gotDefault)
		if mDef["test-1"].ExactVerified != "" || mDef["test-3"].ExactVerified != "" {
			t.Fatalf("default run rewrote existing unmarked entries: t1=%+v t3=%+v", mDef["test-1"], mDef["test-3"])
		}

		// Update run where test-2 fails keeps test-2's on-disk entry and mark.
		gotFail := runScenario(t, existing, nil, true, true, true, false, false)
		mFail := byID(gotFail)
		if mFail["test-2"].ExactVerified != d2 {
			t.Fatalf("failing test-2 lost on-disk mark: %+v", mFail["test-2"])
		}
		if mFail["test-1"].ExactVerified == "" || mFail["test-3"].ExactVerified == "" {
			t.Fatalf("passing tests in update run were not marked: t1=%+v t3=%+v", mFail["test-1"], mFail["test-3"])
		}
	})
}
