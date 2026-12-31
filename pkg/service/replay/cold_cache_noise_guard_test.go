package replay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type stubMockDBForGuard struct {
	MockDB
	filtered   []*models.Mock
	unfiltered []*models.Mock
}

func (s *stubMockDBForGuard) GetFilteredMocks(_ context.Context, _ string, _, _ time.Time, _ map[string]bool, _ map[string]bool) ([]*models.Mock, error) {
	return s.filtered, nil
}

func (s *stubMockDBForGuard) GetUnFilteredMocks(_ context.Context, _ string, _, _ time.Time, _ map[string]bool, _ map[string]bool) ([]*models.Mock, error) {
	return s.unfiltered, nil
}

type stubSinglePassMockDBForGuard struct {
	stubMockDBForGuard
	singlePassCalls int
}

func (s *stubSinglePassMockDBForGuard) GetTestSetMocks(_ context.Context, _ string, _, _ time.Time, _ map[string]bool, _ map[string]bool) (models.TestSetMocks, error) {
	s.singlePassCalls++
	return models.TestSetMocks{Filtered: s.filtered, Unfiltered: s.unfiltered}, nil
}

type stubReportDBForGuard struct {
	ReportDB
	clears   int
	inserted []models.TestResult
}

func (s *stubReportDBForGuard) ClearTestCaseResults(_ context.Context, _, _ string) {
	s.clears++
	s.inserted = nil
}

func (s *stubReportDBForGuard) InsertTestCaseResult(_ context.Context, _, _ string, res *models.TestResult) error {
	if res != nil {
		s.inserted = append(s.inserted, *res)
	}
	return nil
}

func TestApplyColdCacheNoiseGuard(t *testing.T) {
	ownMock := &models.Mock{
		Name: "mock-slot-1",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Query: &models.PostgresV3QuerySpec{
					SQLAstHash:    "slot-q",
					SQLNormalized: "SELECT answer FROM slots WHERE team = $1 AND slot = $2",
					BindValues: models.PostgresV3Cells{
						{Value: "alice"},
						{Value: "db"},
					},
				},
			},
		},
	}
	otherMock := &models.Mock{
		Name: "mock-slot-2",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Query: &models.PostgresV3QuerySpec{
					SQLAstHash:    "slot-q",
					SQLNormalized: "SELECT answer FROM slots WHERE team = $1 AND slot = $2",
					BindValues: models.PostgresV3Cells{
						{Value: "alice"},
						{Value: "cache"},
					},
				},
			},
		},
	}
	callKey := models.MockCallKey(ownMock)
	lookup := map[string]mockDisplayInfo{
		"mock-slot-1": {protocol: string(models.PostgresV3), callKey: callKey, summary: "SELECT slots"},
		"mock-slot-2": {protocol: string(models.PostgresV3), callKey: callKey, summary: "SELECT slots"},
	}

	t.Run("promotes_obsolete_to_failed_and_attaches_reason_naming_both_values", func(t *testing.T) {
		db := &stubSinglePassMockDBForGuard{stubMockDBForGuard: stubMockDBForGuard{filtered: []*models.Mock{ownMock, otherMock}}}
		rdb := &stubReportDBForGuard{}
		r := &Replayer{
			logger: zap.NewNop(),
			exact: &exactPlan{
				owned: map[string][]string{
					"get-ask-slot-read-1": {"mock-slot-1"},
					"get-ask-slot-read-2": {"mock-slot-2"},
				},
			},
			mockDB:   db,
			reportDB: rdb,
		}
		results := []models.TestResult{
			{
				TestCaseID:  "get-ask-slot-read-1",
				Status:      models.TestStatusObsolete,
				FailureInfo: models.FailureInfo{MappingStale: "stale mapping"},
			},
			{
				TestCaseID: "get-ask-slot-read-2",
				Status:     models.TestStatusPassed,
			},
		}
		status := models.TestSetStatus("OBSOLETE")
		stats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{
					Kind:        models.PostgresV3,
					CallShape:   "SELECT answer FROM slots WHERE team = $1 AND slot = $2",
					OwnerTest:   "get-ask-slot-read-2",
					ServingTest: "get-ask-slot-read-1",
					MockName:    "mock-slot-2",
				},
			},
		}
		changed := r.applyColdCacheNoiseGuard(
			context.Background(), "run-1", "ts-1", stats,
			results, map[string][]string{"mock-slot-2": {"get-ask-slot-read-2"}}, nil,
			lookup, nil, nil, &status,
		)
		if !changed {
			t.Fatalf("expected applyColdCacheNoiseGuard to record finding")
		}
		if db.singlePassCalls != 1 {
			t.Fatalf("expected single-pass TestSetMocksReader to be used once, got %d", db.singlePassCalls)
		}
		if rdb.clears != 1 || len(rdb.inserted) != 2 || rdb.inserted[0].Status != models.TestStatusFailed {
			t.Fatalf("expected reportDB sync (clears=1, inserted=2 with [0] FAILED), got clears=%d inserted=%+v", rdb.clears, rdb.inserted)
		}
		if results[0].Status != models.TestStatusFailed || results[0].FailureInfo.MappingStale != "" {
			t.Fatalf("got status=%s mappingStale=%q, want FAILED with empty MappingStale", results[0].Status, results[0].FailureInfo.MappingStale)
		}
		if status != models.TestSetStatusFailed {
			t.Fatalf("got set status=%s, want FAILED", status)
		}
		blocked := models.ColdCacheNoiseBlocked(results[0])
		if len(blocked) != 1 {
			t.Fatalf("got %d blocked answers, want 1", len(blocked))
		}
		if !strings.Contains(blocked[0].Diff, "asked for alice/cache, recorded was alice/db") {
			t.Fatalf("diff = %q, want asked/recorded reason", blocked[0].Diff)
		}
		lines := testSetSummaryConsoleLines(results)
		if len(lines) == 0 || !strings.Contains(lines[0], "asked for alice/cache, recorded was alice/db") {
			t.Fatalf("console summary lines = %v, want reason line", lines)
		}
	})

	t.Run("nil_exact_uses_expected_mappings_without_panic_and_preserves_terminal_status", func(t *testing.T) {
		r := &Replayer{
			logger: zap.NewNop(),
			exact:  nil,
			mockDB: &stubMockDBForGuard{filtered: []*models.Mock{ownMock, otherMock}},
		}
		results := []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusObsolete},
		}
		status := models.TestSetStatusAppHalted
		stats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{Kind: models.PostgresV3, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-slot-2"},
			},
		}
		changed := r.applyColdCacheNoiseGuard(
			context.Background(), "run-1", "ts-1", stats,
			results, nil, nil, lookup,
			map[string][]models.MockEntry{"test-1": {{Name: "mock-slot-1"}}},
			nil, &status,
		)
		if !changed {
			t.Fatalf("expected finding with nil r.exact using expectedTestMockMappings")
		}
		if results[0].Status != models.TestStatusFailed {
			t.Fatalf("got test status=%s, want FAILED", results[0].Status)
		}
		if status != models.TestSetStatusAppHalted {
			t.Fatalf("terminal status APP_HALTED was overwritten to %s", status)
		}
	})

	t.Run("cold_cache_own_consumed_in_totalConsumed_with_other_test_consumers_stays_green", func(t *testing.T) {
		r := &Replayer{
			logger: zap.NewNop(),
			exact: &exactPlan{
				owned: map[string][]string{
					"test-1": {"mock-slot-1"},
					"test-2": {"mock-slot-2"},
				},
			},
			mockDB: &stubMockDBForGuard{filtered: []*models.Mock{ownMock, otherMock}},
		}
		results := []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusPassed},
			{TestCaseID: "test-2", Status: models.TestStatusPassed},
		}
		status := models.TestSetStatusPassed
		stats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{
					Kind:        models.PostgresV3,
					OwnerTest:   "test-2",
					ServingTest: "test-1",
					MockName:    "mock-slot-2",
				},
			},
		}
		// test-2's mock is in consumers (so consumers is non-empty), while
		// test-1's own mock landed in totalConsumed via a late/gap drain.
		changed := r.applyColdCacheNoiseGuard(
			context.Background(), "run-1", "ts-1", stats,
			results,
			map[string][]string{"mock-slot-2": {"test-2"}},
			map[string]models.MockState{"mock-slot-1": {Name: "mock-slot-1"}, "mock-slot-2": {Name: "mock-slot-2"}},
			lookup, nil, nil, &status,
		)
		if changed || len(models.ColdCacheNoiseBlocked(results[0])) != 0 || status != models.TestSetStatusPassed {
			t.Fatalf("expected no block when own mock consumed in totalConsumed: changed=%v status=%s answers=%+v", changed, status, results[0].Answers)
		}
	})

	t.Run("retry_rows_only_last_row_mutated_and_overlapping_consumer_not_treated_as_unused", func(t *testing.T) {
		r := &Replayer{
			logger: zap.NewNop(),
			exact: &exactPlan{
				owned: map[string][]string{
					"test-1": {"mock-slot-1"},
				},
			},
			mockDB: &stubMockDBForGuard{filtered: []*models.Mock{ownMock, otherMock}},
		}
		stats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{Kind: models.PostgresV3, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-slot-2"},
			},
		}
		// Two rows for test-1 (retry): only the last row gets AnswerColdCacheOtherTest.
		results := []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusFailed},
			{TestCaseID: "test-1", Status: models.TestStatusObsolete},
		}
		status := models.TestSetStatus("OBSOLETE")
		if !r.applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", stats, results, nil, nil, lookup, nil, nil, &status) {
			t.Fatalf("expected guard hit on last retry row")
		}
		if len(models.ColdCacheNoiseBlocked(results[0])) != 0 {
			t.Fatalf("earlier retry row should not be mutated: %+v", results[0].Answers)
		}
		if len(models.ColdCacheNoiseBlocked(results[1])) != 1 || results[1].Status != models.TestStatusFailed {
			t.Fatalf("last retry row should be promoted FAILED with AnswerColdCacheOtherTest: %+v", results[1])
		}

		// When overlapping test-3 consumed mock-slot-1, mock-slot-1 did not stay unused.
		overlapRes := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusFailed}}
		if r.applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", stats, overlapRes, map[string][]string{"mock-slot-1": {"test-3"}}, nil, lookup, nil, nil, &status) {
			t.Fatalf("expected no block when overlapping test already consumed mock-slot-1")
		}
	})

	t.Run("run_a_subset_excused_while_parallel_group_where_all_siblings_ran_stays_guarded", func(t *testing.T) {
		r := &Replayer{
			logger: zap.NewNop(),
			mockDB: &stubMockDBForGuard{filtered: []*models.Mock{ownMock, otherMock}},
		}
		stats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{Kind: models.PostgresV3, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-slot-2"},
			},
		}
		// Case 1 (subset replay of Run A): mock-slot-1 is shared in group
		// "overlap-1" between test-1 and test-3, and test-3 did NOT run ->
		// excused even when consumers is empty.
		subsetResults := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusFailed}}
		status := models.TestSetStatusFailed
		expectedMappings := map[string][]models.MockEntry{
			"test-1": {{Name: "mock-slot-1", Group: "overlap-1"}},
			"test-3": {{Name: "mock-slot-1", Group: "overlap-1"}},
		}
		if r.applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", stats, subsetResults, nil, nil, lookup, expectedMappings, nil, &status) {
			t.Fatalf("expected no block for shared overlap entry when sibling test-3 did not run")
		}

		// Case 2 (parallel k6 recording, B2): BOTH test-1 and test-3 ran,
		// neither consumed nor cold-read mock-slot-1, and test-1 was answered
		// from outside test-2's mock-slot-2 -> MUST still block test-1!
		parallelResults := []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusFailed},
			{TestCaseID: "test-3", Status: models.TestStatusPassed},
		}
		status = models.TestSetStatusFailed
		if !r.applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", stats, parallelResults, nil, nil, lookup, expectedMappings, nil, &status) {
			t.Fatalf("expected guard hit on parallel group when all siblings ran and nobody used mock-slot-1")
		}
	})

	// Real DeriveWindowMappingsWith / concurrencyOf shape: MockEntry{Name, Group}
	// is attached ONLY to the owner ("test-1"), while sibling "test-3" has nil
	// entries and is listed only in Mapping.Groups (r.exact.share.conc.groups).
	t.Run("real_concurrency_groups_shape_subset_unkept_cold_served_and_full_parallel", func(t *testing.T) {
		baseStats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{Kind: models.PostgresV3, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-slot-2"},
			},
		}
		expectedSingleOwner := map[string][]models.MockEntry{
			"test-1": {{Name: "mock-slot-1", Group: "g1"}},
			"test-3": nil,
		}
		mkReplayer := func(unkept int) *Replayer {
			conc := concurrencyOf(
				[]models.ConcurrencyGroup{{ID: "g1", Tests: []string{"test-1", "test-3"}, Unkept: unkept}},
				expectedSingleOwner,
				nil,
			)
			return &Replayer{
				logger: zap.NewNop(),
				exact: &exactPlan{
					owned: map[string][]string{"test-1": {"mock-slot-1"}},
					share: &sharePlan{conc: conc},
				},
				mockDB: &stubMockDBForGuard{filtered: []*models.Mock{ownMock, otherMock}},
			}
		}

		// 1. Subset replay (test-3 did NOT run) -> excused.
		status := models.TestSetStatusFailed
		subsetRes := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusFailed}}
		if mkReplayer(0).applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", baseStats, subsetRes, nil, nil, lookup, expectedSingleOwner, nil, &status) {
			t.Fatalf("expected subset replay with absent concurrency-group sibling test-3 to be excused")
		}

		// 2. Unkept sibling in group (Unkept > 0) even when test-3 ran -> excused.
		fullRes := []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusFailed},
			{TestCaseID: "test-3", Status: models.TestStatusPassed},
		}
		status = models.TestSetStatusFailed
		if mkReplayer(1).applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", baseStats, fullRes, nil, nil, lookup, expectedSingleOwner, nil, &status) {
			t.Fatalf("expected concurrency group with Unkept > 0 to be excused")
		}

		// 3. Cold-served sibling (test-3 was served mock-slot-1 cold) -> excused.
		coldSibStats := models.MockStats{
			ColdCacheCounted: true,
			ColdCacheCrossTest: []models.ColdCacheNotice{
				{Kind: models.PostgresV3, OwnerTest: "test-1", ServingTest: "test-3", MockName: "mock-slot-1"},
				{Kind: models.PostgresV3, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-slot-2"},
			},
		}
		status = models.TestSetStatusFailed
		if mkReplayer(0).applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", coldSibStats, fullRes, nil, nil, lookup, expectedSingleOwner, nil, &status) {
			t.Fatalf("expected concurrency group where sibling test-3 cold-read mock-slot-1 to be excused")
		}

		// 4. Full parallel run (all siblings ran, Unkept==0, nobody used mock-slot-1) -> STILL CAUGHT!
		status = models.TestSetStatusFailed
		if !mkReplayer(0).applyColdCacheNoiseGuard(context.Background(), "run-1", "ts-1", baseStats, fullRes, nil, nil, lookup, expectedSingleOwner, nil, &status) {
			t.Fatalf("expected full parallel run where all siblings ran and nobody used mock-slot-1 to stay guarded")
		}
	})
}

type guardWalkCountingMockDB struct {
	*mockdb.MockYaml
	walkCalls     int
	fullReadCalls int
	walkSeen      int
	baseHeap      uint64
	peakHeapDelta uint64
}

func (g *guardWalkCountingMockDB) sampleHeap() {
	var st runtime.MemStats
	runtime.ReadMemStats(&st)
	if st.HeapAlloc > g.baseHeap && st.HeapAlloc-g.baseHeap > g.peakHeapDelta {
		g.peakHeapDelta = st.HeapAlloc - g.baseHeap
	}
}

func (g *guardWalkCountingMockDB) WalkTestSetMocks(ctx context.Context, testSetID string, visit func(m *models.Mock, perTest, session bool)) error {
	g.walkCalls++
	return g.MockYaml.WalkTestSetMocks(ctx, testSetID, func(m *models.Mock, perTest, session bool) {
		g.walkSeen++
		if g.walkSeen%32 == 0 {
			runtime.GC()
		}
		g.sampleHeap()
		visit(m, perTest, session)
	})
}

func (g *guardWalkCountingMockDB) GetTestSetMocks(ctx context.Context, testSetID string, after, before time.Time, have, need map[string]bool) (models.TestSetMocks, error) {
	g.fullReadCalls++
	out, err := g.MockYaml.GetTestSetMocks(ctx, testSetID, after, before, have, need)
	g.sampleHeap()
	return out, err
}

func (g *guardWalkCountingMockDB) GetFilteredMocks(ctx context.Context, testSetID string, after, before time.Time, have, need map[string]bool) ([]*models.Mock, error) {
	g.fullReadCalls++
	out, err := g.MockYaml.GetFilteredMocks(ctx, testSetID, after, before, have, need)
	g.sampleHeap()
	return out, err
}

func (g *guardWalkCountingMockDB) GetUnFilteredMocks(ctx context.Context, testSetID string, after, before time.Time, have, need map[string]bool) ([]*models.Mock, error) {
	g.fullReadCalls++
	out, err := g.MockYaml.GetUnFilteredMocks(ctx, testSetID, after, before, have, need)
	g.sampleHeap()
	return out, err
}

func readProcessVmHWMBytes() (uint64, bool) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "VmHWM:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}

// TestApplyColdCacheNoiseGuard_LargeSetStreamingMemoryBounded mirrors the
// client_mock_memory inflate shape (N x 1 MiB HTTP mocks, 1/4 config, 3/4
// per-test) plus one cross-test cold hit and verifies that the guard streams
// via WalkTestSetMocks without loading the whole mock file into memory.
// Set KEPLOY_TEST_COLD_CACHE_GUARD_MB=600 to run at the full 600 MiB scale
// with the 300 MiB VmHWM ceiling.
func TestApplyColdCacheNoiseGuard_LargeSetStreamingMemoryBounded(t *testing.T) {
	inflateMB := 64
	if raw := os.Getenv("KEPLOY_TEST_COLD_CACHE_GUARD_MB"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 16 {
			t.Fatalf("KEPLOY_TEST_COLD_CACHE_GUARD_MB=%q: want integer >= 16", raw)
		}
		inflateMB = n
	}

	dir := t.TempDir()
	setID := "test-set-0"
	setDir := filepath.Join(dir, setID)
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", setDir, err)
	}
	mocksPath := filepath.Join(setDir, "mocks.yaml")
	f, err := os.Create(mocksPath)
	if err != nil {
		t.Fatalf("create %s: %v", mocksPath, err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	// Write the 2 small mocks involved in the cross-test cold hit first.
	smallMocks := `---
version: api.keploy.io/v1beta1
kind: Http
name: mock-own-1
spec:
    metadata:
        name: Http
        type: mocks
    req:
        method: GET
        proto_major: 1
        proto_minor: 1
        url: http://api.local/items/alice
    resp:
        status_code: 200
        body: '{"owner":"alice"}'
    reqTimestampMock: 2026-12-26T10:00:10Z
    resTimestampMock: 2026-12-26T10:00:10.01Z
---
version: api.keploy.io/v1beta1
kind: Http
name: mock-other-2
spec:
    metadata:
        name: Http
        type: mocks
    req:
        method: GET
        proto_major: 1
        proto_minor: 1
        url: http://api.local/items/bob
    resp:
        status_code: 200
        body: '{"owner":"bob"}'
    reqTimestampMock: 2026-12-26T10:00:20Z
    resTimestampMock: 2026-12-26T10:00:20.01Z
`
	if _, err := bw.WriteString(smallMocks); err != nil {
		t.Fatalf("write small mocks: %v", err)
	}
	payload := strings.Repeat("x", 1<<20)
	for i := 0; i < inflateMB; i++ {
		kind := "mocks"
		if i%4 == 0 {
			kind = "config"
		}
		if _, err := fmt.Fprintf(bw, "---\nversion: api.keploy.io/v1beta1\nkind: Http\nname: inflate-%d\nspec:\n    metadata:\n        name: Http\n        type: %s\n    req:\n        method: GET\n        proto_major: 1\n        proto_minor: 1\n        url: http://inflate.keploy.invalid/blob/%d\n    resp:\n        status_code: 200\n        body: %s\n    reqTimestampMock: 2026-12-26T10:00:01Z\n    resTimestampMock: 2026-12-26T10:00:01.01Z\n", i, kind, i, payload); err != nil {
			t.Fatalf("write inflate-%d: %v", i, err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("flush mocks.yaml: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close mocks.yaml: %v", err)
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	db := &guardWalkCountingMockDB{
		MockYaml: mockdb.New(zap.NewNop(), dir, "mocks"),
		baseHeap: before.HeapAlloc,
	}
	reportDB := &stubReportDBForGuard{}
	r := &Replayer{
		logger:   zap.NewNop(),
		mockDB:   db,
		reportDB: reportDB,
		exact: &exactPlan{
			owned: map[string][]string{
				"test-1": {"mock-own-1", "missing-deleted-mock"},
				"test-2": {"mock-other-2"},
			},
		},
	}
	stats := models.MockStats{
		ColdCacheCounted: true,
		ColdCacheCrossTest: []models.ColdCacheNotice{
			{Kind: models.HTTP, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-other-2"},
		},
	}
	results := []models.TestResult{
		{TestCaseID: "test-1", Status: models.TestStatusFailed},
		{TestCaseID: "test-2", Status: models.TestStatusPassed},
	}
	status := models.TestSetStatusFailed
	changed := r.applyColdCacheNoiseGuard(context.Background(), "run-mem", setID, stats, results, nil, nil, nil, nil, nil, &status)
	if !changed {
		t.Fatalf("expected cross-test cold-cache finding to be detected during streaming walk")
	}
	if len(models.ColdCacheNoiseBlocked(results[0])) == 0 {
		t.Fatalf("expected test-1 to carry AnswerColdCacheOtherTest finding")
	}
	if db.walkCalls != 1 {
		t.Fatalf("WalkTestSetMocks calls = %d, want 1", db.walkCalls)
	}
	if db.fullReadCalls != 0 {
		t.Fatalf("full-file mockDB read calls = %d, want 0 (even when one wanted mock name is absent)", db.fullReadCalls)
	}
	// Bound heap growth well below the file size; at 600 MiB enforce the
	// client_mock_memory 300 MiB process VmHWM ceiling too.
	const heapBound = 64 << 20
	if db.peakHeapDelta > heapBound {
		t.Fatalf("streaming guard peak heap delta = %d MiB, want <= %d MiB (file=%d MiB)", db.peakHeapDelta>>20, heapBound>>20, inflateMB)
	}
	if vmhwm, ok := readProcessVmHWMBytes(); ok {
		const rssLimit = 300 << 20
		t.Logf("inflateMB=%d walkSeen=%d peakHeapDelta=%dMiB VmHWM=%dMiB", inflateMB, db.walkSeen, db.peakHeapDelta>>20, vmhwm>>20)
		if inflateMB >= 600 && vmhwm > rssLimit {
			t.Fatalf("process VmHWM = %d MiB > %d MiB limit for %d MiB set", vmhwm>>20, rssLimit>>20, inflateMB)
		}
	}

	// When all own recordings of hitTests were consumed, the guard must skip
	// disk reads altogether (0 walk calls, 0 full reads).
	db.walkCalls = 0
	db.fullReadCalls = 0
	consumedResults := []models.TestResult{
		{TestCaseID: "test-1", Status: models.TestStatusFailed},
		{TestCaseID: "test-2", Status: models.TestStatusPassed},
	}
	allUsed := map[string][]string{
		"mock-own-1":           {"test-1"},
		"missing-deleted-mock": {"test-1"},
	}
	if r.applyColdCacheNoiseGuard(context.Background(), "run-mem2", setID, stats, consumedResults, allUsed, nil, nil, nil, nil, &status) {
		t.Fatalf("expected no finding when all own mocks were consumed")
	}
	if db.walkCalls != 0 || db.fullReadCalls != 0 {
		t.Fatalf("expected 0 disk reads when no own mock is unused; got walk=%d full=%d", db.walkCalls, db.fullReadCalls)
	}
}

type guardStatsStubInstr struct {
	Instrumentation
	stats models.MockStats
	err   error
}

func (g *guardStatsStubInstr) GetMockStats(context.Context) (models.MockStats, error) {
	return g.stats, g.err
}

func TestRunPreHookColdCacheNoiseGuard_UnknownStatsAndConsumedErr(t *testing.T) {
	t.Run("failed_stats_request_warns_once_and_blocks_failed_not_passed", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		reportDB := &stubReportDBForGuard{}
		r := &Replayer{
			logger:           zap.New(core),
			instrument:       true,
			instrumentation:  &guardStatsStubInstr{err: errors.New("agent stats timeout")},
			reportDB:         reportDB,
			exactForSetState: 1,
		}
		results := []models.TestResult{
			{TestCaseID: "test-pass", Status: models.TestStatusPassed},
			{TestCaseID: "test-fail", Status: models.TestStatusFailed},
			{TestCaseID: "test-obs", Status: models.TestStatusObsolete},
		}
		status := models.TestSetStatus("OBSOLETE")
		changed := r.runPreHookColdCacheNoiseGuard(context.Background(), "run-f3", "ts-f3", false, results, nil, nil, nil, nil, nil, &status)
		if !changed {
			t.Fatalf("expected unknown guard fallback to mark failed/obsolete tests")
		}
		if logs.Len() != 1 {
			t.Fatalf("warn log count = %d, want 1", logs.Len())
		}
		if len(models.ColdCacheNoiseBlocked(results[0])) != 0 || results[0].Status != models.TestStatusPassed {
			t.Fatalf("passed test must stay untouched: status=%s answers=%+v", results[0].Status, results[0].Answers)
		}
		if len(models.ColdCacheNoiseBlocked(results[1])) == 0 || results[1].Status != models.TestStatusFailed {
			t.Fatalf("failed test must be blocked from learning: status=%s answers=%+v", results[1].Status, results[1].Answers)
		}
		if len(models.ColdCacheNoiseBlocked(results[2])) == 0 || results[2].Status != models.TestStatusFailed {
			t.Fatalf("obsolete test must be promoted to FAILED and blocked: status=%s answers=%+v", results[2].Status, results[2].Answers)
		}
		if status != models.TestSetStatusFailed {
			t.Fatalf("testSetStatus = %q, want FAILED", status)
		}
	})

	t.Run("consumed_fetch_err_with_cross_test_hit_uses_unknown_not_unused_fact", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		reportDB := &stubReportDBForGuard{}
		r := &Replayer{
			logger:     zap.New(core),
			instrument: true,
			instrumentation: &guardStatsStubInstr{
				stats: models.MockStats{
					ColdCacheCounted: true,
					ColdCacheCrossTest: []models.ColdCacheNotice{
						{Kind: models.HTTP, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-other-2"},
					},
				},
			},
			reportDB:         reportDB,
			exactForSetState: 1,
		}
		results := []models.TestResult{
			{TestCaseID: "test-1", Status: models.TestStatusFailed},
			{TestCaseID: "test-2", Status: models.TestStatusPassed},
		}
		status := models.TestSetStatusFailed
		changed := r.runPreHookColdCacheNoiseGuard(context.Background(), "run-f4", "ts-f4", true, results, nil, nil, nil, nil, nil, &status)
		if !changed {
			t.Fatalf("expected anyConsumedFetchErr + cross-test hit to block failed test learning")
		}
		if logs.Len() != 1 {
			t.Fatalf("warn log count = %d, want 1", logs.Len())
		}
		blocked := models.ColdCacheNoiseBlocked(results[0])
		if len(blocked) != 1 || blocked[0].ClosestMock != "" {
			t.Fatalf("expected unknown-reason block without fabricated ClosestMock, got %+v", blocked)
		}
		if len(models.ColdCacheNoiseBlocked(results[1])) != 0 || results[1].Status != models.TestStatusPassed {
			t.Fatalf("passed test must stay untouched: %+v", results[1])
		}
	})
}

func TestApplyColdCacheNoiseGuard_EqualAnswersAllowNoiseLearning(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 10, 0, time.UTC)
	t1 := t0.Add(10 * time.Second)
	pollNorm := "select id, payload from jobs where queue = $1"

	mkPoll := func(name, queue string, at time.Time, resp *models.PostgresV3Response) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: at.Add(-5 * time.Millisecond),
				ResTimestampMock: at,
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: pollNorm,
						BindValues:    models.PostgresV3Cells{{Value: queue}},
						Response:      resp,
					},
				},
			},
		}
	}

	t.Run("two_pollers_equal_empty_answers_allow_timestamp_learning", func(t *testing.T) {
		emptyResp := &models.PostgresV3Response{
			RowDescription: []models.PostgresV3ColumnDescriptor{
				{Name: "id", TypeOID: 23, Format: 0},
				{Name: "payload", TypeOID: 25, Format: 0},
			},
			CommandComplete: "SELECT 0",
		}
		mEmail := mkPoll("pg-poll-email", "email", t0, emptyResp)
		mReports := mkPoll("pg-poll-reports", "reports", t1, emptyResp)
		r := &Replayer{
			logger:   zap.NewNop(),
			mockDB:   &stubMockDBForGuard{filtered: []*models.Mock{mEmail, mReports}},
			reportDB: &stubReportDBForGuard{},
			exact: &exactPlan{
				owned: map[string][]string{
					"test-4": {"pg-poll-email"},
					"test-5": {"pg-poll-reports"},
				},
			},
		}
		// test-5 failed only on a timestamp field in its own response while
		// borrowing test-4's equal empty-poll recording; noise learning must
		// NOT be blocked (matches the released version behavior).
		results := []models.TestResult{
			{TestCaseID: "test-4", Status: models.TestStatusPassed},
			{
				TestCaseID: "test-5",
				Status:     models.TestStatusFailed,
				Result: models.Result{
					BodyResult: []models.BodyResult{{
						Normal:   false,
						Expected: `{"status":"idle","ts":"2026-12-26T10:00:20Z"}`,
						Actual:   `{"status":"idle","ts":"2026-12-26T10:05:20Z"}`,
					}},
				},
			},
		}
		status := models.TestSetStatusFailed
		changed := r.applyColdCacheNoiseGuard(
			context.Background(), "run-b1-poll", "ts-b1-poll",
			models.MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []models.ColdCacheNotice{
					{Kind: models.PostgresV3, CallShape: "postgres|" + pollNorm, OwnerTest: "test-4", ServingTest: "test-5", MockName: "pg-poll-email"},
				},
			},
			results,
			map[string][]string{"pg-poll-email": {"test-4", "test-5"}},
			nil, nil, nil, nil, &status,
		)
		if changed || len(models.ColdCacheNoiseBlocked(results[1])) != 0 {
			t.Fatalf("equal empty poll answers must allow noise learning, got changed=%v blocked=%+v", changed, models.ColdCacheNoiseBlocked(results[1]))
		}
	})

	t.Run("same_role_lookup_with_clock_moving_timestamp_allows_learning", func(t *testing.T) {
		cols := []models.PostgresV3ColumnDescriptor{
			{Name: "role", TypeOID: 25, Format: 0},
			{Name: "checked_at", TypeOID: 1184, Format: 0},
		}
		mT4 := mkPoll("pg-role-t4", "acct-a", t0, &models.PostgresV3Response{
			RowDescription:  cols,
			Rows:            []models.PostgresV3Cells{{{Value: "viewer"}, {Value: t0}}},
			CommandComplete: "SELECT 1",
		})
		mT5 := mkPoll("pg-role-t5", "acct-b", t1, &models.PostgresV3Response{
			RowDescription:  cols,
			Rows:            []models.PostgresV3Cells{{{Value: "viewer"}, {Value: t1}}},
			CommandComplete: "SELECT 1",
		})
		r := &Replayer{
			logger:   zap.NewNop(),
			mockDB:   &stubMockDBForGuard{filtered: []*models.Mock{mT4, mT5}},
			reportDB: &stubReportDBForGuard{},
			exact: &exactPlan{
				owned: map[string][]string{
					"test-4": {"pg-role-t4"},
					"test-5": {"pg-role-t5"},
				},
			},
		}
		results := []models.TestResult{
			{TestCaseID: "test-4", Status: models.TestStatusPassed},
			{TestCaseID: "test-5", Status: models.TestStatusFailed},
		}
		status := models.TestSetStatusFailed
		changed := r.applyColdCacheNoiseGuard(
			context.Background(), "run-b1-role", "ts-b1-role",
			models.MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []models.ColdCacheNotice{
					{Kind: models.PostgresV3, CallShape: "postgres|" + pollNorm, OwnerTest: "test-4", ServingTest: "test-5", MockName: "pg-role-t4"},
				},
			},
			results,
			map[string][]string{"pg-role-t4": {"test-4", "test-5"}},
			nil, nil, nil, nil, &status,
		)
		if changed || len(models.ColdCacheNoiseBlocked(results[1])) != 0 {
			t.Fatalf("same-role answer differing only by clock timestamp must allow noise learning, got changed=%v blocked=%+v", changed, models.ColdCacheNoiseBlocked(results[1]))
		}
	})

	t.Run("different_answers_stay_blocked", func(t *testing.T) {
		cols := []models.PostgresV3ColumnDescriptor{
			{Name: "role", TypeOID: 25, Format: 0},
			{Name: "checked_at", TypeOID: 1184, Format: 0},
		}
		mT4 := mkPoll("pg-role-admin", "acct-admin", t0, &models.PostgresV3Response{
			RowDescription:  cols,
			Rows:            []models.PostgresV3Cells{{{Value: "admin"}, {Value: t0}}},
			CommandComplete: "SELECT 1",
		})
		mT5 := mkPoll("pg-role-viewer", "acct-viewer", t1, &models.PostgresV3Response{
			RowDescription:  cols,
			Rows:            []models.PostgresV3Cells{{{Value: "viewer"}, {Value: t1}}},
			CommandComplete: "SELECT 1",
		})
		r := &Replayer{
			logger:   zap.NewNop(),
			mockDB:   &stubMockDBForGuard{filtered: []*models.Mock{mT4, mT5}},
			reportDB: &stubReportDBForGuard{},
			exact: &exactPlan{
				owned: map[string][]string{
					"test-4": {"pg-role-admin"},
					"test-5": {"pg-role-viewer"},
				},
			},
		}
		results := []models.TestResult{
			{TestCaseID: "test-4", Status: models.TestStatusPassed},
			{TestCaseID: "test-5", Status: models.TestStatusFailed},
		}
		status := models.TestSetStatusFailed
		changed := r.applyColdCacheNoiseGuard(
			context.Background(), "run-b1-diff", "ts-b1-diff",
			models.MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []models.ColdCacheNotice{
					{Kind: models.PostgresV3, CallShape: "postgres|" + pollNorm, OwnerTest: "test-4", ServingTest: "test-5", MockName: "pg-role-admin"},
				},
			},
			results,
			map[string][]string{"pg-role-admin": {"test-4", "test-5"}},
			nil, nil, nil, nil, &status,
		)
		if !changed || len(models.ColdCacheNoiseBlocked(results[1])) != 1 {
			t.Fatalf("different answers (admin vs viewer) must stay blocked, got changed=%v blocked=%+v", changed, models.ColdCacheNoiseBlocked(results[1]))
		}
	})
}
