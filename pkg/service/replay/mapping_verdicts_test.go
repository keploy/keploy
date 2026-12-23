package replay

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.uber.org/zap"
)

// mongoAt is a per-test Mongo mock as the agent reports it consumed, recorded
// ms milliseconds after attr0 (see pinWindows: test-i's window is
// [i s, i s + 100 ms]).
func mongoAt(name string, ms int) models.MockState {
	return models.MockState{
		Name: name, Kind: models.Mongo, Usage: models.Deleted,
		Lifetime:         models.LifetimePerTest,
		ReqTimestampMock: models.FormatMockTimestamp(attrAt(ms)),
		ResTimestampMock: models.FormatMockTimestamp(attrAt(ms + 1)),
	}
}

// newMappingRunHarness is newPartialRunHarness for a run that answers the
// application's dependency calls from the recording, as keploy test does by
// default (--mocking): only such a run has served mocks for a test to consume,
// and reads what each consumed as its mapping. (The harness's config leaves
// Mocking off, a run that sends every call to the real dependency.)
func newMappingRunHarness(t *testing.T, n int) *prRun {
	t.Helper()
	h := newPartialRunHarness(t, n, 0)
	h.replayer.config.Test.Mocking = true
	return h
}

func mongoEntries(names ...string) []models.MockEntry {
	out := make([]models.MockEntry, 0, len(names))
	for _, n := range names {
		out = append(out, models.MockEntry{Name: n, Kind: string(models.Mongo)})
	}
	return out
}

// mappingFile is the harness's set with a real mappings.yaml. recorded, when
// not nil, is written first, as `keploy record` writes it (UpsertBatch).
func mappingFile(t *testing.T, h *prRun, recorded map[string][]models.MockEntry) *mapdb.MappingDb {
	t.Helper()
	db := mapdb.New(zap.NewNop(), h.replayer.config.Path, "")
	if recorded != nil {
		if err := db.UpsertBatch(context.Background(), "test-set-0", recorded); err != nil {
			t.Fatalf("writing the recorded mappings.yaml: %v", err)
		}
	}
	h.replayer.mappingDB = db
	return db
}

// mappedOnDisk is each test's mapping as mappings.yaml holds it after the run,
// by mock name in file order; nil when there is no file.
func mappedOnDisk(t *testing.T, db *mapdb.MappingDb) map[string][]string {
	t.Helper()
	exists, err := db.Exists(context.Background(), "test-set-0")
	if err != nil {
		t.Fatalf("checking for mappings.yaml: %v", err)
	}
	if !exists {
		return nil
	}
	byTest, _, err := db.Get(context.Background(), "test-set-0")
	if err != nil {
		t.Fatalf("reading mappings.yaml back: %v", err)
	}
	out := make(map[string][]string, len(byTest))
	for id, entries := range byTest {
		for _, e := range entries {
			out[id] = append(out[id], e.Name)
		}
	}
	return out
}

// consumedByWindow answers each GetConsumedMocks call with what the test whose
// window the agent was last told consumed (none for the set's setup drain).
func consumedByWindow(h *prRun, byTest map[string][]models.MockState) func() []models.MockState {
	byStart := map[string]string{}
	for _, tc := range h.cases {
		byStart[tc.HTTPReq.Timestamp.String()] = tc.Name
	}
	return func() []models.MockState {
		h.instr.mu.Lock()
		after := h.instr.windowAfter
		h.instr.mu.Unlock()
		return byTest[byStart[after.String()]]
	}
}

func statusOf(t *testing.T, h *prRun, test string) models.TestStatus {
	t.Helper()
	for _, r := range h.report.results {
		if r.TestCaseID == test {
			return r.Status
		}
	}
	t.Fatalf("no result for %s", test)
	return ""
}

// In proven mode the replay writes no mapping at all, --update-test-mapping
// or not: an unread miss leaves the set unjudged and every test keeps its
// recorded entry.
func TestRunTestSetUnderTheProvenSwitchAnUnreadMissKeepsTheRecordedMapping(t *testing.T) {
	h := newMappingRunHarness(t, 2)
	pinWindows(h)
	h.replayer.config.Test.UpdateTestMapping = true
	db := mappingFile(t, h, map[string][]models.MockEntry{
		"test-1": mongoEntries("mock-a", "mock-b"),
		"test-2": mongoEntries("mock-c"),
	})
	h.replayer.hookImpl = prHooks{
		consumedFor: consumedByWindow(h, map[string][]models.MockState{
			"test-1": {mongoAt("mock-a", 1010), mongoAt("mock-b", 1020), mongoAt("mock-e", 1030)},
			"test-2": {mongoAt("mock-c", 2010), mongoAt("mock-d", 2020)},
		}),
	}
	h.instr.mockErrorsFor = func() ([]models.UnmatchedCall, error) {
		h.instr.mu.Lock()
		after := h.instr.windowAfter
		h.instr.mu.Unlock()
		if after.Equal(h.cases[0].HTTPReq.Timestamp) {
			return nil, errors.New("the agent's miss channel overflowed")
		}
		return nil, nil
	}
	if status := h.run(t); status != models.TestSetStatusInternalErr {
		t.Fatalf("precondition: an unread miss leaves the set unjudged (INTERNAL_ERR), got %q", status)
	}
	for _, r := range h.report.results {
		if r.TestCaseID == "test-1" && (r.Status != models.TestStatusPassed || !r.FailureInfo.UnmatchedCallsUnread) {
			t.Fatalf("precondition: test-1's row should say PASSED with its misses unread, got %s unread=%v", r.Status, r.FailureInfo.UnmatchedCallsUnread)
		}
	}

	onDisk := mappedOnDisk(t, db)
	if want := []string{"mock-a", "mock-b"}; !reflect.DeepEqual(onDisk["test-1"], want) {
		t.Fatalf("test-1's misses could not be read and mappings.yaml maps it to %v; want its recorded %v", onDisk["test-1"], want)
	}
	if want := []string{"mock-c"}; !reflect.DeepEqual(onDisk["test-2"], want) {
		t.Fatalf("test-2 passed and mappings.yaml maps it to %v; want its recorded %v", onDisk["test-2"], want)
	}
}

type consumedFailsFor struct {
	prHooks
	h    *prRun
	test string
}

func (f consumedFailsFor) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	f.h.instr.mu.Lock()
	after := f.h.instr.windowAfter
	f.h.instr.mu.Unlock()
	for _, tc := range f.h.cases {
		if tc.Name == f.test && after.Equal(tc.HTTPReq.Timestamp) {
			return nil, errors.New("the agent did not answer the consumed-mocks read")
		}
	}
	return f.prHooks.GetConsumedMocks(ctx)
}

func TestRunTestSetKeepsTheMappingOfATestWhoseConsumptionWasNotRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		unread, other string
		streamed      bool
		consumed      map[string][]models.MockState
	}{
		{
			name: "test-1, its send consumed by test-2", unread: "test-1", other: "test-2",
			consumed: map[string][]models.MockState{
				"test-2": {mongoAt("mock-c", 2010), consumedAt("send-1", 1050, models.Deleted, true)},
			},
		},
		{
			name: "the streamed test-2, its send consumed by test-1", unread: "test-2", other: "test-1", streamed: true,
			consumed: map[string][]models.MockState{
				"test-1": {mongoAt("mock-c", 1010), consumedAt("send-2", 2050, models.Deleted, true)},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMappingRunHarness(t, 2)
			pinWindows(h)
			if tc.streamed {
				h.streaming(tc.unread)
			}
			h.replayer.config.Test.UpdateTestMapping = true
			db := mappingFile(t, h, map[string][]models.MockEntry{
				tc.unread: mongoEntries("mock-a", "mock-b"),
				tc.other:  mongoEntries("mock-c"),
			})
			h.replayer.hookImpl = consumedFailsFor{
				prHooks: prHooks{consumedFor: consumedByWindow(h, tc.consumed)},
				h:       h,
				test:    tc.unread,
			}
			_ = h.run(t)

			onDisk := mappedOnDisk(t, db)
			if want := []string{"mock-a", "mock-b"}; !reflect.DeepEqual(onDisk[tc.unread], want) {
				t.Fatalf("what %s consumed could not be read and mappings.yaml maps it to %v; want its recorded %v", tc.unread, onDisk[tc.unread], want)
			}
			if want := []string{"mock-c"}; !reflect.DeepEqual(onDisk[tc.other], want) {
				t.Fatalf("%s passed and mappings.yaml maps it to %v; want what it consumed in its own window, %v", tc.other, onDisk[tc.other], want)
			}
		})
	}
}
