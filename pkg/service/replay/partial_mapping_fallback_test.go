package replay

import (
	"context"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.uber.org/zap"
)

// writeMappingDoc inserts doc into a real mapdb wired onto h so tests exercise
// the full YAML decode path including Coverage and Startup.
func writeMappingDoc(t *testing.T, h *prRun, doc *models.Mapping) *mapdb.MappingDb {
	t.Helper()
	db := mapdb.New(zap.NewNop(), h.replayer.config.Path, "")
	h.replayer.mappingDB = db
	if doc != nil {
		if err := db.Insert(context.Background(), doc); err != nil {
			t.Fatalf("insert mapping doc: %v", err)
		}
	}
	return db
}

// pruningMockDB wraps prMockDB and enforces real mockdb pruning
// (`isMappedToSpecificTest && !isNeededForCurrentRun`) while recording the
// filter maps passed to GetFilteredMocks.
type pruningMockDB struct {
	*prMockDB
	lastMapped map[string]bool
	lastNeeded map[string]bool
}

func (m *pruningMockDB) GetFilteredMocks(ctx context.Context, testSetID string, after, before time.Time, mocksThatHaveMappings, mocksWeNeed map[string]bool) ([]*models.Mock, error) {
	m.lastMapped = make(map[string]bool, len(mocksThatHaveMappings))
	for k, v := range mocksThatHaveMappings {
		m.lastMapped[k] = v
	}
	m.lastNeeded = make(map[string]bool, len(mocksWeNeed))
	for k, v := range mocksWeNeed {
		m.lastNeeded[k] = v
	}
	all, err := m.prMockDB.GetFilteredMocks(ctx, testSetID, after, before, mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		return nil, err
	}
	var kept []*models.Mock
	for _, mk := range all {
		if mocksThatHaveMappings[mk.Name] && !mocksWeNeed[mk.Name] {
			continue
		}
		kept = append(kept, mk)
	}
	return kept, nil
}

// When mappings.yaml is marked coverage=partial and a recorded test case has NO
// entry in tests:, mapping-based replay serves that unmapped test from its
// recorded time window (never empty / startup-only) while preserving mapped
// tests' exact entries in both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1.
func TestPartialMappingServesUnmappedTestFromTimeWindow(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(switchName(on), func(t *testing.T) {
			setSwitch(t, on)
			h := newPartialRunHarness(t, 2, 0)
			pinWindows(h)
			// test-1 window is [1s, 1.1s] (unmapped, owns mock-1 from its window);
			// test-2 window is [2s, 2.1s] (mapped to mock-2);
			// mock-boot was recorded at 500ms before test-1.
			h.mocks.filtered = []*models.Mock{
				httpAt("mock-boot", 500),
				httpAt("mock-1", 1010),
				httpAt("mock-2", 2010),
			}
			writeMappingDoc(t, h, &models.Mapping{
				TestSetID: "test-set-0",
				Source:    "record",
				Coverage:  models.MappingCoveragePartial,
				Startup:   []models.MockEntry{{Name: "mock-boot", Kind: string(models.HTTP)}},
				TestCases: []models.MappedTestCase{
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}}},
				},
			})
			h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("mock-1", 1010)},
				"test-2": {mongoAt("mock-2", 2010)},
			})}

			if status := h.run(t); status != models.TestSetStatusPassed {
				t.Fatalf("status %q, want PASSED", status)
			}

			if on {
				// Exact serving: test-1 derives mock-1 from its recorded window,
				// test-2 keeps its recorded mock-2, and mock-boot stays in the pool.
				if got, want := exactOpened(h), []string{"test-1:mock-1", "test-2:mock-2"}; !reflect.DeepEqual(got, want) {
					t.Fatalf("opened %v, want %v", got, want)
				}
				pool, _ := stagedPoolAndWorker(h)
				if want := []string{"mock-boot"}; !reflect.DeepEqual(pool, want) {
					t.Fatalf("pool %v, want %v", pool, want)
				}
				return
			}

			// Default mode: per-test filter params for unmapped test-1 must fall
			// back to its time window (UseMappingBased=false, MockMapping empty),
			// never startup-only, while mapped test-2 stays mapping-based with
			// its own mock plus startup.
			h.instr.mu.Lock()
			params := append([]models.MockFilterParams(nil), h.instr.allParams...)
			h.instr.mu.Unlock()

			var perTest []models.MockFilterParams
			for _, p := range params {
				if !p.AfterTime.Equal(models.BaseTime) {
					perTest = append(perTest, p)
				}
			}
			if len(perTest) != 2 {
				t.Fatalf("expected 2 per-test UpdateMockParams calls, got %d: %+v", len(perTest), perTest)
			}
			p1, p2 := perTest[0], perTest[1]
			if p1.UseMappingBased {
				t.Fatalf("unmapped test-1 sent UseMappingBased=true; want false (time-window fallback): %+v", p1)
			}
			if len(p1.MockMapping) != 0 {
				t.Fatalf("unmapped test-1 sent MockMapping=%v; want empty (never startup-only)", p1.MockMapping)
			}
			if !p1.AfterTime.Equal(attrAt(1000)) || !p1.BeforeTime.Equal(attrAt(1100)) {
				t.Fatalf("unmapped test-1 window [%v, %v], want [%v, %v]", p1.AfterTime, p1.BeforeTime, attrAt(1000), attrAt(1100))
			}
			if !p2.UseMappingBased {
				t.Fatalf("mapped test-2 sent UseMappingBased=false; want true: %+v", p2)
			}
			if want := []string{"mock-2", "mock-boot"}; !reflect.DeepEqual(p2.MockMapping, want) {
				t.Fatalf("mapped test-2 MockMapping=%v, want %v", p2.MockMapping, want)
			}
		})
	}
}

// Under KEPLOY_PROVEN=1 with coverage=partial, an explicit empty entry
// (`test-1: []`) remains empty while a genuinely omitted test (`test-3`) gets
// its time-window mocks.
func TestPartialMappingPreservesExplicitEmptyEntry(t *testing.T) {
	setSwitch(t, true)
	h := newPartialRunHarness(t, 3, 0)
	pinWindows(h)
	h.mocks.filtered = []*models.Mock{
		httpAt("mock-1", 1010),
		httpAt("mock-2", 2010),
		httpAt("mock-3", 3010),
	}
	writeMappingDoc(t, h, &models.Mapping{
		TestSetID: "test-set-0",
		Source:    "record",
		Coverage:  models.MappingCoveragePartial,
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: nil},
			{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}}},
		},
	})
	h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{
		"test-2": {mongoAt("mock-2", 2010)},
		"test-3": {mongoAt("mock-3", 3010)},
	})}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %q, want PASSED", status)
	}
	if got, want := exactOpened(h), []string{"test-1:", "test-2:mock-2", "test-3:mock-3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("opened %v, want %v", got, want)
	}
}

// Running a selected subset containing an unmapped test against a partial
// mapping must NOT prune mocks listed under other mapped tests from the loaded
// corpus before StoreMocks.
func TestPartialMappingSubsetRunDoesNotPruneUnmappedWindowMocks(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(switchName(on), func(t *testing.T) {
			setSwitch(t, on)
			h := newPartialRunHarness(t, 2, 0)
			pinWindows(h)
			h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-1"}}
			h.mocks.filtered = []*models.Mock{
				httpAt("mock-1", 1010),
				httpAt("mock-2", 2010),
			}
			pruner := &pruningMockDB{prMockDB: h.mocks}
			h.replayer.mockDB = pruner
			writeMappingDoc(t, h, &models.Mapping{
				TestSetID: "test-set-0",
				Source:    "record",
				Coverage:  models.MappingCoveragePartial,
				TestCases: []models.MappedTestCase{
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}}},
				},
			})
			h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("mock-1", 1010)},
			})}

			if status := h.run(t); status != models.TestSetStatusPassed {
				t.Fatalf("status %q, want PASSED", status)
			}
			if !pruner.lastNeeded["mock-2"] {
				t.Fatalf("subset run with unmapped selected test pruned mock-2: mapped=%v needed=%v", pruner.lastMapped, pruner.lastNeeded)
			}
			if on {
				if got, want := exactOpened(h), []string{"test-1:mock-1"}; !reflect.DeepEqual(got, want) {
					t.Fatalf("opened %v, want %v", got, want)
				}
			}
		})
	}
}

// Without coverage=partial, a complete recorded mapping under KEPLOY_PROVEN=1
// keeps the existing contract: an omitted test owns nothing.
func TestCompleteMappingOmittedTestUnchangedUnderSwitch(t *testing.T) {
	setSwitch(t, true)
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	h.mocks.filtered = []*models.Mock{
		httpAt("mock-1", 1010),
		httpAt("mock-2", 2010),
	}
	writeMappingDoc(t, h, &models.Mapping{
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}}},
		},
	})
	h.replayer.hookImpl = prHooks{consumedFor: consumedByWindow(h, map[string][]models.MockState{
		"test-2": {mongoAt("mock-2", 2010)},
	})}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %q, want PASSED", status)
	}
	if got, want := exactOpened(h), []string{"test-1:", "test-2:mock-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("opened %v, want %v", got, want)
	}
}
