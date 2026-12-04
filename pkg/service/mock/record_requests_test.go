package mock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/provenswitch"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	rec "go.keploy.io/server/v3/pkg/service/record"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// memTestDB is an in-memory test-case store that remembers what was inserted and deleted.
type memTestDB struct {
	mu       sync.Mutex
	existing []*models.TestCase
	inserted []string
	deleted  []string
	// presentAtInsert is how many old cases were still stored when the last new one was inserted.
	presentAtInsert int
}

func (db *memTestDB) InsertTestCase(_ context.Context, tc *models.TestCase, _ string, _ bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.inserted = append(db.inserted, tc.Name)
	db.presentAtInsert = len(db.existing) - len(db.deleted)
	return nil
}

func (db *memTestDB) GetTestCases(context.Context, string) ([]*models.TestCase, error) {
	return db.existing, nil
}

func (db *memTestDB) DeleteTests(_ context.Context, _ string, ids []string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.deleted = append(db.deleted, ids...)
	return nil
}

func caseAt(name string, at time.Time) *models.TestCase {
	return &models.TestCase{Name: name, Kind: models.HTTP, HTTPReq: models.HTTPReq{Method: "GET", URL: "/orders", Timestamp: at}}
}

func withRequests(cfg *config.Config) {
	cfg.Mock.RecordRequests = true
	config.SetByPassPorts(cfg, []uint{8080})
}

// mappedCases reads the mapping file back as test name -> case names.
func mappedCases(t *testing.T, dir string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "set", "mappings.yaml"))
	require.NoError(t, err)
	mapping, err := mapdb.DecodeMapping(data, zap.NewNop())
	require.NoError(t, err)
	out := map[string][]string{}
	for _, tc := range mapping.TestCases {
		if len(tc.Cases) > 0 {
			out[tc.ID] = tc.Cases
		}
	}
	return out
}

func TestRecordRequestsFlagReachesTheAgentSetup(t *testing.T) {
	for _, on := range []bool{true, false} {
		instr := newRunnerInstr(t)
		db := &memTestDB{}
		require.NoError(t, recordSetWith(t, zap.NewNop(), instr, nil, db, func(cfg *config.Config) {
			if on {
				withRequests(cfg)
			}
		}))
		opts, read := instr.setup()
		require.Equal(t, on, opts.RecordRequests)
		require.Equal(t, on, read, "the incoming stream is opened exactly when the flag is on")
	}
}

// Each stored case is listed under the flow whose window held its request; one outside every window stays on disk but unlisted.
func TestRecordRequestsStoresCasesAndListsThemPerFlow(t *testing.T) {
	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.incoming = []*models.TestCase{
		caseAt("test-1", runnerT0.Add(5*time.Millisecond)),
		caseAt("test-2", runnerT0.Add(15*time.Millisecond)),
		caseAt("test-3", runnerT0.Add(50*time.Millisecond)),
	}
	db := &memTestDB{existing: []*models.TestCase{caseAt("test-9", runnerT0)}}
	dir := t.TempDir()
	require.NoError(t, recordSetWith(t, zap.NewNop(), instr, mapdb.New(zap.NewNop(), dir, ""), db, withRequests))

	require.Equal(t, []string{"test-1", "test-2", "test-3"}, db.inserted)
	require.Equal(t, []string{"test-9"}, db.deleted, "a re-record ends with the old cases gone")
	require.Equal(t, 1, db.presentAtInsert, "the old cases are still there while the new ones are named, so numbering continues past them")
	require.Equal(t, map[string][]string{
		"orders/e2e.TestA": {"test-1"},
		"orders/e2e.TestC": {"test-2"},
	}, mappedCases(t, dir))
}

func TestRecordRequestsTurnOffWhenTheyCannotBeRecorded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		db    TestDB
		tweak func(*config.Config)
		warn  string
	}{
		{"no test-case store", nil, withRequests, "no test-case store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			instr := newRunnerInstr(t, sequentialMarks()...)
			instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
			require.NoError(t, recordSetWith(t, zap.New(core), instr, mapdb.New(zap.NewNop(), t.TempDir(), ""), tc.db, tc.tweak))
			opts, read := instr.setup()
			require.False(t, opts.RecordRequests, "the ingress hooks stay off")
			require.False(t, read)
			require.Equal(t, 1, logs.FilterMessageSnippet(tc.warn).Len())
		})
	}
}

func TestCorrelateCases(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	windows := []models.ScopeWindow{
		{Name: "orders/e2e.TestA", Start: at(0), End: at(100)},
		{Name: "orders/e2e.TestA/create", Start: at(10), End: at(40)},
		{Name: "orders/e2e.TestA/delete", Start: at(50), End: at(90)},
		{Name: "orders/e2e.TestB", Start: at(100), End: at(200)},
	}
	steps := []models.ScopeWindow{
		{Name: "create", Start: at(10), End: at(40)},
		{Name: "delete", Start: at(50), End: at(90)},
	}
	cases := []capturedMock{
		{name: "test-1", ts: at(15), end: at(25)},
		{name: "test-2", ts: at(55), end: at(70)},
		{name: "test-3", ts: at(95), end: at(110)},
		{name: "test-4", ts: at(120), end: at(130)},
		{name: "test-5", ts: at(300), end: at(310)},
	}
	for _, tc := range []struct {
		name  string
		mocks []capturedMock
		cases []capturedMock
		want  map[string]models.MappedTestCase
	}{
		{
			name: "each mock goes to the case of its test whose request and response hold it",
			mocks: []capturedMock{
				{name: "mock-1", ts: at(20)},
				{name: "mock-2", ts: at(30)},
				{name: "mock-3", ts: at(60)},
				{name: "mock-6", ts: at(96)},
				{name: "mock-9", ts: at(105)},
				{name: "mock-5", ts: at(125)},
				{name: "mock-7", ts: at(150)},
			},
			cases: cases,
			want: map[string]models.MappedTestCase{
				"orders/e2e.TestA/create": {Cases: []string{"test-1"}, CaseMocks: map[string][]string{"test-1": {"mock-1"}}, CaseSteps: map[string]string{"test-1": "create"}},
				"orders/e2e.TestA/delete": {Cases: []string{"test-2"}, CaseMocks: map[string][]string{"test-2": {"mock-3"}}, CaseSteps: map[string]string{"test-2": "delete"}},
				"orders/e2e.TestA":        {Cases: []string{"test-3"}, CaseMocks: map[string][]string{"test-3": {"mock-6"}}, CaseSteps: map[string]string{"test-3": ""}},
				"orders/e2e.TestB":        {Cases: []string{"test-4"}, CaseMocks: map[string][]string{"test-4": {"mock-5"}}, CaseSteps: map[string]string{"test-4": ""}},
			},
		},
		{
			name:  "a config or connection mock is never a case's",
			mocks: []capturedMock{{name: "mock-4", ts: at(60), boot: true}},
			cases: cases[1:2],
			want: map[string]models.MappedTestCase{
				"orders/e2e.TestA/delete": {Cases: []string{"test-2"}, CaseSteps: map[string]string{"test-2": "delete"}},
			},
		},
		{
			name:  "no cases, nothing to list",
			mocks: []capturedMock{{name: "mock-1", ts: at(20)}},
			want:  map[string]models.MappedTestCase{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, correlateCases(windows, tc.mocks, tc.cases, steps))
		})
	}
	require.Empty(t, correlateCases(nil, nil, cases, steps))
}

func TestStartupMocks(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	windows := []models.ScopeWindow{
		{Name: "orders/e2e.TestA", Start: at(0), End: at(100)},
		{Name: "orders/e2e.TestB", Start: at(100), End: at(200)},
	}
	mocks := []capturedMock{
		{name: "mock-0", ts: at(-5)},
		{name: "mock-1", ts: at(20)},
		{name: "mock-2", ts: at(60), boot: true},
		{name: "mock-3", ts: at(150)},
		{name: "mock-4", ts: at(250)},
	}
	require.Equal(t, []models.MockEntry{{Name: "mock-0"}, {Name: "mock-2"}, {Name: "mock-4"}}, startupMocks(windows, mocks, nil))
	require.Len(t, startupMocks(nil, mocks, nil), 5)

	// Under the proven wire each pool mock carries the key of the claim it
	// was made under (design v14 §5.2); one made before any claim has none.
	claims := []models.ScopeWindow{{Claim: "orders", Start: at(-1)}, {Claim: "users", Start: at(200)}}
	require.Equal(t, []models.MockEntry{{Name: "mock-0"}, {Name: "mock-2", Key: "orders"}, {Name: "mock-4", Key: "users"}}, startupMocks(windows, mocks, claims))
}

// keploy decides no call's owner: a call a test's window holds is that
// test's, and every other one is the set's. Under the proven switch the set
// scope is split as mappings.yaml lists it: startup: before the first test
// began (and the protocol-phase and app-start calls, wherever they fell),
// worker: between or after the tests, in recorded order, each with its
// claim's key. Without a window every call is startup:'s.
func TestSetScopeMocks(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	windows := []models.ScopeWindow{
		{Name: "orders/e2e.TestB", Start: at(150), End: at(200)},
		{Name: "orders/e2e.TestA", Start: at(0), End: at(100)},
	}
	mocks := []capturedMock{
		{name: "mock-0", kind: string(models.Postgres), ts: at(-5)},
		{name: "mock-1", ts: at(20)},
		{name: "mock-2", ts: at(60), boot: true},
		{name: "mock-3", kind: string(models.HTTP), ts: at(120)},
		{name: "mock-4", ts: at(130), protocol: true},
		{name: "mock-5", ts: at(170)},
		{name: "mock-6", kind: string(models.Mongo), ts: at(250)},
	}
	startup, worker := setScopeMocks(windows, mocks, nil)
	require.Equal(t, []models.MockEntry{{Name: "mock-0", Kind: string(models.Postgres)}, {Name: "mock-2"}, {Name: "mock-4"}}, startup)
	require.Equal(t, []models.MockEntry{{Name: "mock-3", Kind: string(models.HTTP)}, {Name: "mock-6", Kind: string(models.Mongo)}}, worker)

	startup, worker = setScopeMocks(nil, mocks, nil)
	require.Len(t, startup, len(mocks))
	require.Empty(t, worker)

	// Under claims each call keeps its claim's key. users claimed the run
	// after the last test and began none: its call never reached a test of
	// its own, so it is start-up's.
	claims := []models.ScopeWindow{{Claim: "orders", Start: at(-1)}, {Claim: "users", Start: at(200)}}
	startup, worker = setScopeMocks(windows, mocks, claims)
	require.Equal(t, []models.MockEntry{{Name: "mock-0", Kind: string(models.Postgres)}, {Name: "mock-2", Key: "orders"}, {Name: "mock-4", Key: "orders"}, {Name: "mock-6", Kind: string(models.Mongo), Key: "users"}}, startup)
	require.Equal(t, []models.MockEntry{{Name: "mock-3", Kind: string(models.HTTP), Key: "orders"}}, worker)
}

// A run of two test binaries (go test ./... runs one per package, each
// claiming the run under its own key): each binary's start-up is what it did
// before its own first test, so second's init and TestMain calls, made after
// first's tests ended, are start-up's, under second's key, and only what a
// binary did between or after its own tests is worker:'s. A call made under
// no claim keeps the run's first test. Mutation: split by the run's first
// test for every key (the split before), and users' init call is worker:'s.
func TestSetScopeMocksTwoKeys(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	claims := []models.ScopeWindow{{Claim: "orders", Start: at(-1)}, {Claim: "users", Start: at(110)}, {Claim: "audit", Start: at(300)}}
	windows := []models.ScopeWindow{
		{Name: "orders/e2e.TestA", Start: at(0), End: at(100)},
		{Name: "users/e2e.TestB", Start: at(150), End: at(200)},
		{Name: "users/e2e.TestC", Start: at(210), End: at(240)},
	}
	mocks := []capturedMock{
		{name: "mock-0", ts: at(-5)},                  // before every claim
		{name: "mock-1", ts: at(20)},                  // TestA's
		{name: "mock-2", ts: at(105)},                 // orders, after its test
		{name: "mock-3", ts: at(120)},                 // users' init, after orders' test
		{name: "mock-4", ts: at(130), protocol: true}, // users' handshake
		{name: "mock-5", ts: at(170)},                 // TestB's
		{name: "mock-6", ts: at(205)},                 // users, between its tests
		{name: "mock-7", ts: at(250)},                 // users' TestMain, after its last test
		{name: "mock-8", ts: at(310)},                 // audit, which began no test
	}
	startup, worker := setScopeMocks(windows, mocks, claims)
	require.Equal(t, []models.MockEntry{{Name: "mock-0"}, {Name: "mock-3", Key: "users"}, {Name: "mock-4", Key: "users"}, {Name: "mock-8", Key: "audit"}}, startup)
	require.Equal(t, []models.MockEntry{{Name: "mock-2", Key: "orders"}, {Name: "mock-6", Key: "users"}, {Name: "mock-7", Key: "users"}}, worker)

	// Recorded without claims, every call keeps the run's first test.
	startup, worker = setScopeMocks(windows, mocks, nil)
	require.Equal(t, []models.MockEntry{{Name: "mock-0"}, {Name: "mock-4"}}, startup)
	require.Equal(t, []models.MockEntry{{Name: "mock-2"}, {Name: "mock-3"}, {Name: "mock-6"}, {Name: "mock-7"}, {Name: "mock-8"}}, worker)
}

// idleRowKind is a kind whose recorded answer is idle when its metadata says
// so (models.RegisterIdleAnswer), as enterprise Redis declares a blocking pop
// the server never answered.
const idleRowKind models.Kind = "IdleRowKind"

// idleRowMock is a recording of idleRowKind made at req, idle or not.
func idleRowMock(name string, req time.Time, idle bool) *models.Mock {
	md := map[string]string{"type": "mocks"}
	if idle {
		md["answer"] = "none"
	}
	return &models.Mock{Name: name, Kind: idleRowKind, Spec: models.MockSpec{Metadata: md, ReqTimestampMock: req}}
}

// A queue worker sends its next blocking pop as it finishes a job, and the
// server holds it until the recording ends: the recording has no answer, which
// its parser declares idle. The test that pushed the job posts its end at the
// same moment, so the pop is recorded just inside that test's window or just
// after it by chance, and a replay can fall either way again. Under the proven
// switch the mapping is the same on every side of the edge: worker:, required
// of no test. Before, a pop recorded inside test_job was test_job's, and a
// replay whose worker sent it after test_job's end failed test_job on an
// unconsumed mock. A recording that is not idle stays the test's, and an idle
// one recorded before every test is startup:'s.
//
// Each row runs on two shapes of the same run: calls and windows with no
// process or worker stamp, and the shape a claimed run records (the
// redis-worker fixture's): the runner claims a keploy instance, its worker
// thread's pop comes from the runner's own process, so the capture carries
// that process's pid (Mock.SourcePID) and the claimed instance
// (Mock.Instance), as do the runner's windows, and each set entry carries the
// claim's key.
func TestIdleAnswerIsTheSetsOnEitherSideOfAWindowEdge(t *testing.T) {
	t.Cleanup(models.RegisterIdleAnswer(idleRowKind, func(m *models.Mock) bool { return m.Spec.Metadata["answer"] == "none" }))
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	kind := string(idleRowKind)
	for _, sh := range []struct {
		name          string
		pid, instance uint32
		key           string
	}{
		{"unstamped", 0, 0, ""},
		{"stamped with the claimed worker's pid and instance", 4242, 3, "."},
	} {
		t.Run(sh.name, func(t *testing.T) {
			windows := []models.ScopeWindow{
				{Name: "test_ping", Start: at(0), End: at(100), PID: sh.pid, Instance: sh.instance},
				{Name: "test_job", Start: at(150), End: at(300), PID: sh.pid, Instance: sh.instance},
				{Name: "test_after", Start: at(350), End: at(400), PID: sh.pid, Instance: sh.instance},
			}
			var claims []models.ScopeWindow
			if sh.instance != 0 {
				claims = []models.ScopeWindow{{Claim: sh.key, Start: at(-50), Worker: sh.instance}}
			}
			// mock is captured under the switch its sub-row sets.
			mock := func(name string, ms int, idle bool) capturedMock {
				m := idleRowMock(name, at(ms), idle)
				m.SourcePID, m.Instance = sh.pid, sh.instance
				return capturedOf(m)
			}
			for _, tc := range []struct {
				name  string
				popAt int
			}{
				{"inside test_job, at its end", 300},
				{"in the gap after test_job", 301},
				{"inside test_after", 360},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv(provenswitch.Env, "1")
					mocks := []capturedMock{mock("mock-push", 200, false), mock("mock-pop", tc.popAt, true)}
					require.Equal(t, map[string][]models.MockEntry{"test_job": {{Name: "mock-push", Kind: kind}}}, correlateScopes(windows, mocks))
					startup, worker := setScopeMocks(windows, mocks, claims)
					require.Empty(t, startup)
					require.Equal(t, []models.MockEntry{{Name: "mock-pop", Kind: kind, Key: sh.key}}, worker)
				})
			}
			t.Run("an idle answer before every test is startup's", func(t *testing.T) {
				t.Setenv(provenswitch.Env, "1")
				mocks := []capturedMock{mock("mock-pop", -5, true)}
				require.Empty(t, correlateScopes(windows, mocks))
				startup, worker := setScopeMocks(windows, mocks, claims)
				require.Equal(t, []models.MockEntry{{Name: "mock-pop", Kind: kind, Key: sh.key}}, startup)
				require.Empty(t, worker)
			})
			// Off the switch an idle answer is placed as any call, as keploy
			// record's derivation also maps one to worker: only under the switch.
			t.Run("switch off: the test's whose window holds it", func(t *testing.T) {
				t.Setenv(provenswitch.Env, "")
				mocks := []capturedMock{mock("mock-push", 200, false), mock("mock-pop", 300, true)}
				require.Equal(t, map[string][]models.MockEntry{"test_job": {{Name: "mock-push", Kind: kind}, {Name: "mock-pop", Kind: kind}}}, correlateScopes(windows, mocks))
				require.Empty(t, startupMocks(windows, mocks, claims))
			})
		})
	}
}

// In a run of more than one test worker, a call from a process in no
// worker's keploy instance made while workers' tests were open is in none of
// their recordings, so each of those tests is charged with it and not judged
// (chargeUnattributed), and a build that does not judge keeps no recording.
// Under the proven switch an idle answer is in no test's recording on
// purpose: it is worker:'s wherever it was recorded, so it charges no test,
// and the record is kept, from no worker or from an ended one (whose claim
// key its entry keeps). A call from no worker that is not idle is still
// charged, and off the switch an idle answer is charged as any call.
func TestAnIdleAnswerFromNoWorkerChargesNoOpenTest(t *testing.T) {
	t.Cleanup(models.RegisterIdleAnswer(idleRowKind, func(m *models.Mock) bool { return m.Spec.Metadata["answer"] == "none" }))
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	kind := string(idleRowKind)
	windows := func() []models.ScopeWindow {
		return []models.ScopeWindow{
			{Name: "a/TestA", Start: at(0), End: at(100), Instance: 1},
			{Name: "b/TestB", Start: at(10), End: at(110), Instance: 2},
		}
	}
	// mock is a call from process 99, in no worker's instance, made while
	// both workers' tests were open, captured under the switch its sub-row
	// sets.
	mock := func(name string, idle bool) capturedMock {
		m := idleRowMock(name, at(50), idle)
		m.SourcePID = 99
		return capturedOf(m)
	}
	t.Run("an idle answer charges no test and is worker:'s", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		ws, mocks := windows(), []capturedMock{mock("mock-pop", true)}
		require.Empty(t, chargeUnattributed(ws, mocks))
		for _, w := range ws {
			require.Nil(t, w.Evidence, "%s was charged with an idle answer", w.Name)
		}
		require.Empty(t, correlateScopes(ws, mocks))
		startup, worker := setScopeMocks(ws, mocks, nil)
		require.Empty(t, startup)
		require.Equal(t, []models.MockEntry{{Name: "mock-pop", Kind: kind}}, worker)
	})
	t.Run("an idle answer from an ended worker charges no test and is worker:'s", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		// Worker 3 ran its test first and ended. A process of its that
		// outlived it, its connection stamped with that worker
		// (Mock.EndedInstance), polls on while workers 1 and 2's tests are
		// open: the call is in no live worker's instance.
		ws := append([]models.ScopeWindow{{Name: "e/TestE", Start: at(-40), End: at(-30), Instance: 3}}, windows()...)
		claims := []models.ScopeWindow{{Claim: "e", Start: at(-50), Worker: 3}, {Claim: "a", Start: at(-5), Worker: 1}, {Claim: "b", Start: at(5), Worker: 2}}
		ended := func(name string, idle bool) capturedMock {
			m := idleRowMock(name, at(50), idle)
			m.SourcePID, m.EndedInstance = 99, 3
			return capturedOf(m)
		}
		mocks := []capturedMock{ended("mock-pop", true)}
		require.Empty(t, chargeUnattributed(ws, mocks))
		for _, w := range ws {
			require.Nil(t, w.Evidence, "%s was charged with an ended worker's idle answer", w.Name)
		}
		require.Empty(t, correlateScopes(ws, mocks))
		startup, worker := setScopeMocks(ws, mocks, claims)
		require.Empty(t, startup)
		require.Equal(t, []models.MockEntry{{Name: "mock-pop", Kind: kind, Key: "e"}}, worker, "worker:'s, under the ended worker's key")
		// The same call, not idle, is charged to the two tests open at it.
		require.Equal(t, []unattributedCall{{mock: "mock-get", pid: 99, tests: []string{"a/TestA", "b/TestB"}}},
			chargeUnattributed(ws, []capturedMock{ended("mock-get", false)}))
	})
	t.Run("a call that is not idle is charged", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		ws := windows()
		require.Equal(t, []unattributedCall{{mock: "mock-get", pid: 99, tests: []string{"a/TestA", "b/TestB"}}},
			chargeUnattributed(ws, []capturedMock{mock("mock-get", false), mock("mock-pop", true)}))
		for _, w := range ws {
			require.NotNil(t, w.Evidence, "%s was not charged", w.Name)
		}
	})
	t.Run("switch off: an idle answer is charged as any call", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		require.Equal(t, []unattributedCall{{mock: "mock-pop", pid: 99, tests: []string{"a/TestA", "b/TestB"}}},
			chargeUnattributed(windows(), []capturedMock{mock("mock-pop", true)}))
	})
}

// Under the proven switch keploy mock record writes the whole contract into
// mappings.yaml: each test's own calls in its list, what came before the
// first test in startup:, and what came between or after the tests in
// worker:, so a reader who finds a test's call is the app's own work moves
// it to worker: by hand. Without the switch every call outside every window
// stays in startup:, as before. Each test's entry keeps the key of the claim
// it ran under (its test process's), which a moved entry needs to be served
// in a set of two test processes. Mutation: drop the worker write
// (upsertWorker), the split (setScopeMocks) or the keys (stampKeys), and
// the proven row fails.
func TestMockRecordListsCallsOutsideEveryWindowAsTheSets(t *testing.T) {
	for _, proven := range []bool{true, false} {
		t.Run(fmt.Sprintf("proven=%v", proven), func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
				judgedBuild(t)
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			dir := t.TempDir()
			a, b := mark("orders::TestA", 0, 10*time.Millisecond), mark("users::TestB", 20*time.Millisecond, 30*time.Millisecond)
			a.Outcome, b.Outcome = models.ScopeOutcomePassed, models.ScopeOutcomePassed
			claims := []models.ScopeWindow{{Claim: "orders", Start: runnerT0.Add(-time.Millisecond)}, {Claim: "users", Start: runnerT0.Add(18 * time.Millisecond)}}
			instr := &runnerInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{}), windows: []models.ScopeWindow{claims[0], a, claims[1], b}}
			instr.mocks = []*models.Mock{
				mockAt("mock-0", runnerT0.Add(-5*time.Millisecond)),
				mockAt("mock-1", runnerT0.Add(5*time.Millisecond)),
				mockAt("mock-2", runnerT0.Add(15*time.Millisecond)),
				mockAt("mock-3", runnerT0.Add(25*time.Millisecond)),
				mockAt("mock-4", runnerT0.Add(40*time.Millisecond)),
			}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
			cfg.Path = dir
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })
			svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
			require.NoError(t, svc.Record(context.Background()))
			set := (&mockService{config: cfg}).setName()
			mapping, err := mapdb.New(zap.NewNop(), dir, "").GetMapping(context.Background(), set)
			require.NoError(t, err)
			require.NotNil(t, mapping)
			own, keys := map[string][]string{}, map[string]string{}
			for _, tc := range mapping.TestCases {
				own[tc.ID], keys[tc.ID] = tc.MockNames(), tc.Key
			}
			require.Equal(t, map[string][]string{"orders::TestA": {"mock-1"}, "users::TestB": {"mock-3"}}, own)
			var worker []string
			for _, e := range mapping.Worker {
				worker = append(worker, e.Name)
			}
			if !proven {
				require.Equal(t, []string{"mock-0", "mock-2", "mock-4"}, mapping.StartupMockNames())
				require.Empty(t, worker)
				require.Equal(t, map[string]string{"orders::TestA": "", "users::TestB": ""}, keys, "without the switch no test's key is written")
				return
			}
			require.Equal(t, map[string]string{"orders::TestA": "orders", "users::TestB": "users"}, keys, "each test keeps its process's claim key")
			require.Equal(t, []string{"mock-0"}, mapping.StartupMockNames(), "only what came before the first test is startup:")
			require.Equal(t, []string{"mock-2", "mock-4"}, worker, "what came between and after the tests is worker:")
		})
	}
}

func TestClaimKeyOf(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	claims := []models.ScopeWindow{{Claim: "a", Start: at(0)}, {Claim: "b", Start: at(10)}}
	require.Equal(t, "", claimKeyOf(claims, 0, at(-1)))
	require.Equal(t, "a", claimKeyOf(claims, 0, at(0)), "a call at the claim's own instant is its")
	require.Equal(t, "a", claimKeyOf(claims, 0, at(9)))
	require.Equal(t, "b", claimKeyOf(claims, 0, at(10)))
	require.Equal(t, "b", claimKeyOf(claims, 0, at(1000)), "until the next claim")
	require.Equal(t, "", claimKeyOf(nil, 0, at(5)))
}

func stepsMarks() []models.ScopeWindow {
	return []models.ScopeWindow{
		mark("orders/e2e.TestA/create", 10*time.Millisecond, 40*time.Millisecond),
		mark("orders/e2e.TestA", 0, 100*time.Millisecond),
		mark("orders/e2e.TestB", 100*time.Millisecond, 200*time.Millisecond),
	}
}

func TestRecordWritesCaseMocksStepsAndStartup(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	instr := newRunnerInstr(t, stepsMarks()...)
	instr.incoming = []*models.TestCase{
		httpCase("test-1", "POST", "/orders", 201, "{}", at(15)),
		httpCase("test-2", "GET", "/orders", 200, "[]", at(60)),
		httpCase("test-3", "DELETE", "/orders/1", 204, "", at(120)),
	}
	config := mockAt("mock-3", at(120))
	config.Spec.Metadata = map[string]string{"type": "config"}
	instr.mocks = []*models.Mock{
		mockAt("mock-0", at(-5)),
		mockAt("mock-1", at(15)),
		mockAt("mock-2", at(30)),
		config,
		mockAt("mock-4", at(120)),
		mockAt("mock-5", at(150)),
	}
	dir := t.TempDir()
	require.NoError(t, recordSetWith(t, zap.NewNop(), instr, mapdb.New(zap.NewNop(), dir, ""), &memTestDB{}, withRequests))

	data, err := os.ReadFile(filepath.Join(dir, "set", "mappings.yaml"))
	require.NoError(t, err)
	mapping, err := mapdb.DecodeMapping(data, zap.NewNop())
	require.NoError(t, err)
	byID := map[string]models.MappedTestCase{}
	for _, tc := range mapping.TestCases {
		byID[tc.ID] = tc
	}
	create := byID["orders/e2e.TestA/create"]
	require.Equal(t, []string{"test-1"}, create.Cases)
	require.Equal(t, map[string][]string{"test-1": {"mock-1"}}, create.CaseMocks)
	require.Equal(t, map[string]string{"test-1": "create"}, create.CaseSteps)
	require.Equal(t, []string{"mock-1", "mock-2"}, create.MockNames(), "mock-2 is the step's but no case's: loose")
	top := byID["orders/e2e.TestA"]
	require.Equal(t, map[string]string{"test-2": ""}, top.CaseSteps)
	require.Empty(t, top.CaseMocks)
	b := byID["orders/e2e.TestB"]
	require.Equal(t, map[string][]string{"test-3": {"mock-4"}}, b.CaseMocks)
	require.Equal(t, []string{"mock-3", "mock-4", "mock-5"}, b.MockNames())
	require.Equal(t, []string{"mock-0", "mock-3"}, mapping.StartupMockNames())
}

func TestRecordRefusesATestThatRanTwice(t *testing.T) {
	instr := newRunnerInstr(t, append(sequentialMarks(), mark("orders/e2e.TestA", 30*time.Millisecond, 40*time.Millisecond))...)
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = t.TempDir()
	dir := t.TempDir()
	store := &countingStore{}
	core, logs := observer.New(zap.DebugLevel)
	err := New(zap.New(core), instr, stubMockDB{}, mapdb.New(zap.NewNop(), dir, ""), store, nil, cfg).Record(context.Background())
	want := "Recording stopped: TestA ran 2 times in orders/e2e.\nEach test in a folder needs its own name. Rename one of them (or drop -count=2), then run keploy mock record again.\nNothing was saved."
	require.EqualError(t, err, want)
	require.ErrorIs(t, err, ErrRecordRefused)
	all := logs.All()
	require.Equal(t, want, all[len(all)-1].Message, "the refusal is the last thing printed")
	require.Equal(t, zap.ErrorLevel, all[len(all)-1].Level)
	require.Zero(t, store.pushes)
	_, statErr := os.Stat(filepath.Join(dir, "set", "mappings.yaml"))
	require.True(t, os.IsNotExist(statErr), "no mapping is written")
}

type hookSpy struct {
	rec.BaseRecordHooks
	mu       sync.Mutex
	calls    []string
	complete []rec.RecordingCompleteContext
	// stoppable says, for each AfterRecordingComplete, whether its context
	// can end (a second interrupt stops the pass through it) and carries a
	// bounded deadline.
	stoppable []bool
}

func (h *hookSpy) add(s string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, s)
}

func (h *hookSpy) BeforeTestCaseInsert(_ context.Context, info *rec.TestCaseContext) error {
	h.add("before-case " + info.TestSetID + " " + info.TestCase.Name)
	return nil
}

func (h *hookSpy) AfterTestCaseInsert(_ context.Context, info *rec.TestCaseContext) error {
	h.add("after-case " + info.TestSetID + " " + info.TestCase.Name)
	return nil
}

func (h *hookSpy) BeforeMockInsert(_ context.Context, info *rec.MockContext) error {
	h.add("before-mock " + info.TestSetID + " " + info.Mock.Name)
	return nil
}

func (h *hookSpy) AfterMockInsert(_ context.Context, info *rec.MockContext) error {
	h.add("after-mock " + info.TestSetID + " " + info.Mock.Name)
	return nil
}

func (h *hookSpy) AfterRecordingComplete(ctx context.Context, info *rec.RecordingCompleteContext) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.complete = append(h.complete, *info)
	_, hasDeadline := ctx.Deadline()
	h.stoppable = append(h.stoppable, ctx.Done() != nil && hasDeadline && ctx.Err() == nil)
	return nil
}

func TestRecordPassesCasesAndMocksThroughTheHooks(t *testing.T) {
	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.incoming = []*models.TestCase{caseAt("test-1", runnerT0.Add(5*time.Millisecond))}
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(6*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = t.TempDir()
	withRequests(cfg)
	dir := t.TempDir()
	hooks := &hookSpy{}
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	svc := New(zap.NewNop(), instr, stubMockDB{}, mapdb.New(zap.NewNop(), dir, ""), nil, hooks, cfg)
	svc.(TestDBSetter).SetTestDB(&memTestDB{})
	require.NoError(t, svc.Record(context.Background()))

	require.ElementsMatch(t, []string{"before-case set test-1", "after-case set test-1", "before-mock set.keploy-staging mock-0", "after-mock set.keploy-staging mock-0"}, hooks.calls)
	require.Less(t, slices.Index(hooks.calls, "before-case set test-1"), slices.Index(hooks.calls, "after-case set test-1"))
	require.Equal(t, []rec.RecordingCompleteContext{{TestSetID: "set", Path: cfg.Path}}, hooks.complete)
	// The post-record pass runs as keploy record's does
	// (rec.RunAfterRecordingHook): live, bounded by DefaultAfterRecordingHookTimeout,
	// and under a context a second interrupt can end, so a long pass can be stopped.
	require.Equal(t, []bool{true}, hooks.stoppable, "the hook's context is live, has a bounded deadline, and can be ended")
	_, err := os.Stat(filepath.Join(dir, "set", "mappings.yaml"))
	require.NoError(t, err, "the hook ran after the mappings were written")
}

// stopAtOfferHook is a post-record pass the user stops: it waits for the
// stop's offer to end it (rec.RunAfterRecordingHook), presses Ctrl+C again,
// and returns once its context has ended, with the cause it ended with.
type stopAtOfferHook struct {
	rec.BaseRecordHooks
	logs    *observer.ObservedLogs
	pressed bool
	cause   error
	failure string
}

func (h *stopAtOfferHook) AfterRecordingComplete(ctx context.Context, _ *rec.RecordingCompleteContext) error {
	deadline := time.Now().Add(30 * time.Second) // bounds only a stop that never offers
	for h.logs.FilterMessageSnippet("press Ctrl+C again to stop it now").Len() == 0 {
		if time.Now().After(deadline) {
			h.failure = "the stop never offered to end the post-record pass"
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil {
		h.failure = fmt.Sprintf("the pass's context ended before the user's second interrupt: %v", context.Cause(ctx))
		return nil
	}
	h.pressed = utils.MarkInterruptedAgain()
	select {
	case <-ctx.Done():
		h.cause = context.Cause(ctx)
	case <-time.After(30 * time.Second): // bounds only a press that never ends the pass
		h.failure = "the user's press after the offer never ended the pass's context"
	}
	return nil
}

// keploy mock record runs the post-record pass as keploy record does: with
// no deadline, so a long pass is waited for, and, once the run was
// interrupted, the stop offers that another Ctrl+C stops the pass now. That
// press ends the pass's context with rec.ErrHookStoppedNow as its cause.
// Before, the pass ran under the record's persistCtx, which nothing ends:
// only SIGKILL stopped a long one.
func TestRecordAPressAtTheOfferStopsThePostRecordPass(t *testing.T) {
	defer func(d time.Duration) { mockDrainNotice = d }(mockDrainNotice)
	mockDrainNotice = 20 * time.Millisecond
	utils.ResetInterruptedAgain()
	utils.ClearInterrupted()
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ResetInterruptedAgain(); utils.ClearInterrupted(); utils.ErrCode = 0 })
	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.incoming = []*models.TestCase{caseAt("test-1", runnerT0.Add(5*time.Millisecond))}
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(6*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = t.TempDir()
	withRequests(cfg)
	core, logs := observer.New(zapcore.InfoLevel)
	hook := &stopAtOfferHook{logs: logs}
	svc := New(zap.New(core), instr, stubMockDB{}, mapdb.New(zap.NewNop(), t.TempDir(), ""), nil, hook, cfg)
	svc.(TestDBSetter).SetTestDB(&memTestDB{})
	utils.MarkInterrupted() // the stop

	require.NoError(t, svc.Record(context.Background()))

	require.Empty(t, hook.failure, "%s: %v", hook.failure, logs.All())
	require.True(t, hook.pressed, "the user's press after the offer did not stop the post-record pass")
	require.ErrorIs(t, hook.cause, rec.ErrHookStoppedNow, "the pass's context ended with the cause of the user's stop")
	require.Equal(t, 1, logs.FilterMessageSnippet("Stopping the post-record pass now").FilterField(zap.String("testSetID", "set")).Len(),
		"the stop says once that the second interrupt stopped the pass: %v", logs.All())
	require.False(t, utils.MarkInterruptedAgain(), "the offer to stop the pass still stands after the pass ended")
}

type spyPublishStore struct {
	FileStore
	pushed []string
}

func (s *spyPublishStore) Push(_ context.Context, name string) error {
	s.pushed = append(s.pushed, name)
	return nil
}

type failingAfterHook struct {
	rec.BaseRecordHooks
	err error
}

func (h *failingAfterHook) AfterRecordingComplete(_ context.Context, _ *rec.RecordingCompleteContext) error {
	return h.err
}

func TestRecordRefusesToPublishWhenRedactionIncomplete(t *testing.T) {
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	for name, tc := range map[string]struct {
		hookErr   error
		wantErr   bool
		wantPush  bool
		wantFiles []string
	}{
		"clean hook publishes": {
			hookErr:  nil,
			wantErr:  false,
			wantPush: true,
		},
		"incomplete redaction refuses push and returns error": {
			hookErr: &rec.RedactionIncompleteError{
				Err:   errors.New("yaml decode error"),
				Files: []string{"set/mocks.yaml"},
			},
			wantErr:   true,
			wantPush:  false,
			wantFiles: []string{"set/mocks.yaml"},
		},
		"sentinel incomplete redaction refuses push and returns error": {
			hookErr:  rec.ErrRedactionIncomplete,
			wantErr:  true,
			wantPush: false,
		},
		"generic hook failure skips publish": {
			hookErr:  errors.New("transient hook failure"),
			wantErr:  false,
			wantPush: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			instr := newRunnerInstr(t, sequentialMarks()...)
			instr.incoming = []*models.TestCase{caseAt("test-1", runnerT0.Add(5*time.Millisecond))}
			instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(6*time.Millisecond))}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
			cfg.Path = t.TempDir()
			withRequests(cfg)
			core, logs := observer.New(zapcore.WarnLevel)
			store := &spyPublishStore{}
			hook := &failingAfterHook{err: tc.hookErr}
			svc := New(zap.New(core), instr, stubMockDB{}, mapdb.New(zap.NewNop(), t.TempDir(), ""), store, hook, cfg)
			svc.(TestDBSetter).SetTestDB(&memTestDB{})

			err := svc.Record(context.Background())
			if tc.wantErr {
				require.ErrorIs(t, err, rec.ErrRedactionIncomplete)
				entries := logs.FilterMessageSnippet("sensitive values may remain in the clear").All()
				require.Len(t, entries, 1)
				require.Equal(t, zapcore.ErrorLevel, entries[0].Level)
				if len(tc.wantFiles) > 0 {
					require.Equal(t, []interface{}{tc.wantFiles[0]}, entries[0].ContextMap()["files"])
				}
			} else {
				require.NoError(t, err)
			}
			if tc.wantPush {
				require.Equal(t, []string{"set"}, store.pushed)
			} else {
				require.Empty(t, store.pushed, "must not call store.Push when post-record hook fails")
			}
		})
	}
}

func TestCorrelateCasesPairsAMockWithACaseOfTheSameFlowAcrossEntries(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		require.NoError(t, err)
		return v
	}
	windows := []models.ScopeWindow{
		{Name: "orders/stats.TestOrderLifecycle", Start: at("2026-09-29T22:35:22.100Z"), End: at("2026-09-29T22:35:22.300Z")},
		{Name: "orders/stats.TestOrderLifecycle/get", Start: at("2026-09-29T22:35:22.158Z"), End: at("2026-09-29T22:35:22.200Z")},
		{Name: "orders/stats.TestOther", Start: at("2026-09-29T22:35:22.300Z"), End: at("2026-09-29T22:35:22.400Z")},
	}
	cases := []capturedMock{{name: "get-orders-by-id-2", ts: at("2026-09-29T22:35:22.157977Z"), end: at("2026-09-29T22:35:22.15832Z")}}
	mocks := []capturedMock{
		{name: "mock-27", ts: at("2026-09-29T22:35:22.158056Z")},
		{name: "mock-28", ts: at("2026-09-29T22:35:22.35Z")},
	}
	got := correlateCases(windows, mocks, cases, nil)
	require.Equal(t, map[string]models.MappedTestCase{
		"orders/stats.TestOrderLifecycle": {
			Cases:     []string{"get-orders-by-id-2"},
			CaseMocks: map[string][]string{"get-orders-by-id-2": {"mock-27"}},
			CaseSteps: map[string]string{"get-orders-by-id-2": ""},
		},
	}, got)
	require.Equal(t, map[string][]string{"orders/stats.TestOrderLifecycle/get": {"mock-27"}, "orders/stats.TestOther": {"mock-28"}},
		func() map[string][]string {
			out := map[string][]string{}
			for k, v := range correlateScopes(windows, mocks) {
				for _, e := range v {
					out[k] = append(out[k], e.Name)
				}
			}
			return out
		}(), "mock-27 stays in the subtest's mock_entries")
}

func TestRecordAndReplayPutASetupCallInTheParentTest(t *testing.T) {
	setup := runnerT0.Add(flowSetupAt)
	instr := newRunnerInstr(t, flowMarks()...)
	instr.incoming = []*models.TestCase{httpCase("test-1", "POST", "/apps", 201, "{}", setup)}
	instr.mocks = []*models.Mock{
		mockAt("mock-0", runnerT0.Add(1500*time.Millisecond)),
		mockAt("mock-1", setup.Add(100*time.Microsecond)),
	}
	dir := t.TempDir()
	require.NoError(t, recordSetWith(t, zap.NewNop(), instr, mapdb.New(zap.NewNop(), dir, ""), &memTestDB{}, withRequests))

	data, err := os.ReadFile(filepath.Join(dir, "set", "mappings.yaml"))
	require.NoError(t, err)
	mapping, err := mapdb.DecodeMapping(data, zap.NewNop())
	require.NoError(t, err)
	require.Len(t, mapping.TestCases, 4)
	var flow models.MappedTestCase
	for _, tc := range mapping.TestCases {
		if tc.ID == "e2e/orders.TestFlow" {
			flow = tc
		}
	}
	require.Equal(t, []string{"test-1"}, flow.Cases)
	require.Equal(t, map[string]string{"test-1": ""}, flow.CaseSteps, "the call before the first subtest is the parent's")
	require.Equal(t, map[string][]string{"test-1": {"mock-1"}}, flow.CaseMocks)
	require.Equal(t, []string{"mock-1"}, flow.MockNames())
	require.Equal(t, []string{"mock-0"}, mapping.StartupMockNames(), "a call between two tests' marks belongs to no test")

	recorded := map[string][]*models.TestCase{"e2e/orders.TestFlow": {httpCase("test-1", "POST", "/apps", 201, "{}", setup)}}
	actual := []*models.TestCase{httpCase("", "POST", "/apps", 201, "{}", setup.Add(time.Millisecond))}
	out := pairCases(flowMarks(), recorded, actual, func(*models.TestCase, *models.HTTPResp) (bool, *models.Result) { return true, nil }, nil)
	require.Len(t, out, 1)
	require.NotNil(t, out[0].Actual, "replay sees the request where record put it")
	require.True(t, out[0].Passed)
}

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		out[rel] = string(data)
		return err
	}))
	return out
}

func TestARefusedRecordLeavesTheSetExactlyAsItWas(t *testing.T) {
	for _, tc := range []struct {
		name  string
		marks []models.ScopeWindow
		err   string
	}{
		{"a test ran twice", append(sequentialMarks(), mark("orders/e2e.TestA", 30*time.Millisecond, 40*time.Millisecond)), "TestA ran 2 times"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			set := filepath.Join(dir, "set")
			require.NoError(t, os.MkdirAll(filepath.Join(set, "tests"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(set, "mocks.yaml"), []byte("# old mocks\nversion: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(set, "mappings.yaml"), []byte("# old mappings\ntests: []\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(set, "tests", "test-1.yaml"), []byte("# old case\nname: test-1\n"), 0o644))
			before := snapshotTree(t, dir)

			instr := newRunnerInstr(t, tc.marks...)
			instr.incoming = []*models.TestCase{caseAt("", runnerT0.Add(5*time.Millisecond))}
			instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
			cfg.Path = dir
			withRequests(cfg)
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })
			svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
			svc.(TestDBSetter).SetTestDB(testdb.New(zap.NewNop(), dir))
			require.ErrorContains(t, svc.Record(context.Background()), tc.err)
			require.Equal(t, before, snapshotTree(t, dir))
		})
	}
}

// refusingTestDB is the real test-case store, whose disk refuses the second
// test case it is handed (a full disk).
type refusingTestDB struct {
	*testdb.TestYaml
	mu    sync.Mutex
	calls int
}

func (d *refusingTestDB) InsertTestCase(ctx context.Context, tc *models.TestCase, set string, enableLog bool) error {
	d.mu.Lock()
	d.calls++
	refuse := d.calls == 2
	d.mu.Unlock()
	if refuse {
		return errors.New("write the test case: no space left on device")
	}
	return d.TestYaml.InsertTestCase(ctx, tc, set, enableLog)
}

// refusesMocksDB is the real mock store, whose disk refuses every mock.
type refusesMocksDB struct{ *mockdb.MockYaml }

func (refusesMocksDB) InsertMock(context.Context, *models.Mock, string) error {
	return errors.New("write the mock: no space left on device")
}

// keploy mock record --record-requests whose test-case store refused a test
// case (a full disk): the run ends as a recording that is NOT saved, said at
// ERROR with how many of the test cases handed to the store it did not write
// and the store's first error; the set is left exactly as it was. The exit
// code is the test command's own when it failed, else keploy's 1. Before,
// the case was said at ERROR and left out, and the set was saved without
// it, exit 0: a recording short of a test case looked complete. When the
// mock store refused mocks too, the run says both.
func TestRecordRequests_ATestCaseTheStoreRefusedEndsAsARecordingNotSaved(t *testing.T) {
	for _, tc := range []struct {
		name        string
		run         models.AppError
		code        int
		refuseMocks bool
	}{
		{"the test command passed", models.AppError{}, utils.ExitKeployError, false},
		{"the test command failed with 3", models.AppError{AppErrorType: models.ErrCommandError, ExitCode: 3, Err: errors.New("exit status 3")}, 3, false},
		{"the mock store refused its mock too", models.AppError{}, utils.ExitKeployError, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			set := filepath.Join(dir, "set")
			require.NoError(t, os.MkdirAll(filepath.Join(set, "tests"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(set, "mocks.yaml"), []byte("# old mocks\nversion: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(set, "tests", "test-1.yaml"), []byte("# old case\nname: test-1\n"), 0o644))
			before := snapshotTree(t, dir)

			instr := newRunnerInstr(t, sequentialMarks()...)
			instr.runResult = tc.run
			instr.incoming = []*models.TestCase{
				caseAt("", runnerT0.Add(5*time.Millisecond)),
				caseAt("", runnerT0.Add(15*time.Millisecond)),
				caseAt("", runnerT0.Add(50*time.Millisecond)),
			}
			instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
			cfg.Path = dir
			withRequests(cfg)
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })
			core, logs := observer.New(zapcore.InfoLevel)
			var db MockDB = mockdb.New(zap.NewNop(), dir, "")
			said := recordDrainWords.casesNotWritten
			if tc.refuseMocks {
				db, said = refusesMocksDB{mockdb.New(zap.NewNop(), dir, "")}, recordDrainWords.storeNotWritten
			}
			svc := New(zap.New(core), instr, db, mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
			svc.(TestDBSetter).SetTestDB(&refusingTestDB{TestYaml: testdb.New(zap.NewNop(), dir)})
			err := svc.Record(context.Background())
			require.ErrorContains(t, err, "1 of the 3 test cases handed to the test-case store were not written")
			require.ErrorContains(t, err, "write the test case: no space left on device", "the store's own error was not said")
			if tc.refuseMocks {
				require.ErrorIs(t, err, models.ErrMocksNotWritten)
				require.ErrorContains(t, err, "1 of the 1 mocks handed to the mock store were not written")
			} else {
				require.ErrorContains(t, err, "the recording was not saved: 1 of the 3 test cases")
			}
			require.Equal(t, tc.code, utils.ErrCode)
			require.Equal(t, before, snapshotTree(t, dir), "the set was not left exactly as it was")
			require.Equal(t, 1, logs.FilterLevelExact(zapcore.ErrorLevel).FilterMessage(said).Len(), "the recording not saved was not said at ERROR")
		})
	}
}

// binaryCaseAt is a test case with a response body the json format cannot hold.
func binaryCaseAt(at time.Time) *models.TestCase {
	tc := caseAt("", at)
	tc.HTTPResp.Body = "\x08\x96\x01\xff\xfeproto"
	return tc
}

// recordJSONCases records cases through keploy mock record --record-requests
// into db, returning its logs, the folder it wrote and Record's error.
func recordJSONCases(t *testing.T, db func(dir string) TestDB, cases ...*models.TestCase) (*observer.ObservedLogs, string, error) {
	t.Helper()
	return recordJSONCasesWith(t, nil, db, cases...)
}

// recordJSONCasesWith is recordJSONCases with the run's record hooks.
func recordJSONCasesWith(t *testing.T, hooks rec.RecordHooks, db func(dir string) TestDB, cases ...*models.TestCase) (*observer.ObservedLogs, string, error) {
	t.Helper()
	dir := t.TempDir()
	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.incoming = cases
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = dir
	withRequests(cfg)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	core, logs := observer.New(zapcore.InfoLevel)
	svc := New(zap.New(core), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, hooks, cfg)
	svc.(TestDBSetter).SetTestDB(db(dir))
	return logs, dir, svc.Record(context.Background())
}

func jsonStore(dir string) TestDB { return testdb.NewWithFormat(zap.NewNop(), dir, yaml.FormatJSON) }

// One test case whose body the storage format cannot hold is left out and
// counted; the run is saved, with the others. It says nothing about the disk,
// so the run is not ended as one the store failed: the rule for an unencodable
// mock in the same run.
func TestRecordRequests_ATestCaseItsFormatCannotHoldIsLeftOutAndCounted(t *testing.T) {
	logs, dir, err := recordJSONCases(t, jsonStore,
		caseAt("", runnerT0.Add(5*time.Millisecond)),
		binaryCaseAt(runnerT0.Add(15*time.Millisecond)),
		binaryCaseAt(runnerT0.Add(25*time.Millisecond)),
		caseAt("", runnerT0.Add(50*time.Millisecond)))
	require.NoError(t, err)
	require.Zero(t, utils.ErrCode)
	files, err := filepath.Glob(filepath.Join(dir, "set", "tests", "*.json"))
	require.NoError(t, err)
	require.Len(t, files, 2, "the text test cases are kept, the binary ones left out")
	said := logs.FilterMessageSnippet("test cases left out of the recording").All()
	require.Len(t, said, 1)
	require.Equal(t, zapcore.WarnLevel, said[0].Level, "a run that lost test cases says so above Info")
	require.EqualValues(t, 2, said[0].ContextMap()["testCasesLeftOut"])
	recorded := logs.FilterMessage("recorded test cases").All()
	require.Len(t, recorded, 1)
	require.EqualValues(t, 2, recorded[0].ContextMap()["cases"], "a case left out is no case of the recording")
}

// The line is for a run that left test cases out.
func TestRecordRequests_NothingLeftOutSaysNothingOfIt(t *testing.T) {
	logs, _, err := recordJSONCases(t, jsonStore, caseAt("", runnerT0.Add(5*time.Millisecond)))
	require.NoError(t, err)
	require.Zero(t, logs.FilterMessageSnippet("test cases left out of the recording").Len())
}

// failsThirdTestDB is the real JSON store, whose disk fails the third test case
// it is handed.
type failsThirdTestDB struct {
	*testdb.TestYaml
	calls int
}

func (d *failsThirdTestDB) InsertTestCase(ctx context.Context, tc *models.TestCase, set string, enableLog bool) error {
	if d.calls++; d.calls == 3 {
		return errors.New("write the test case: no space left on device")
	}
	return d.TestYaml.InsertTestCase(ctx, tc, set, enableLog)
}

// A test case left out was not written, so the count a real store failure beside
// it ends the run with has both, of the three the store was handed. It does not
// hide that failure: the run still ends as not saved, on the failure's error.
func TestRecordRequests_ACaseLeftOutCountsAsNotWritten(t *testing.T) {
	logs, _, err := recordJSONCases(t, func(dir string) TestDB {
		return &failsThirdTestDB{TestYaml: testdb.NewWithFormat(zap.NewNop(), dir, yaml.FormatJSON)}
	},
		caseAt("", runnerT0.Add(5*time.Millisecond)),
		binaryCaseAt(runnerT0.Add(15*time.Millisecond)),
		caseAt("", runnerT0.Add(50*time.Millisecond)))
	require.ErrorContains(t, err, "2 of the 3 test cases handed to the test-case store were not written")
	require.ErrorContains(t, err, "no space left on device")
	require.NotZero(t, utils.ErrCode, "a run with a case left out and one the store failed exits as one that failed")
	said := logs.FilterMessageSnippet("test cases left out of the recording").All()
	require.Len(t, said, 1, "one left out is said as two are")
	require.EqualValues(t, 1, said[0].ContextMap()["testCasesLeftOut"])
}

// A left-out test case is in no recording, so what runs after an insert (an
// embedder's post-insert work) does not run for it.
func TestRecordRequests_ACaseLeftOutRunsNoAfterInsertHook(t *testing.T) {
	hooks := &hookSpy{}
	_, _, err := recordJSONCasesWith(t, hooks, jsonStore,
		caseAt("", runnerT0.Add(5*time.Millisecond)),
		binaryCaseAt(runnerT0.Add(15*time.Millisecond)),
		caseAt("", runnerT0.Add(50*time.Millisecond)))
	require.NoError(t, err)
	var before, after int
	for _, call := range hooks.calls {
		switch {
		case strings.HasPrefix(call, "before-case "):
			before++
		case strings.HasPrefix(call, "after-case "):
			after++
		}
	}
	require.Equal(t, 3, before, "every case goes to the store: %v", hooks.calls)
	require.Equal(t, 2, after, "the left-out case ran the after-insert hook: %v", hooks.calls)
}

// refusesTwoTestDB is the real test-case store, whose disk refuses the first
// and the third test case it is handed, each with its own error.
type refusesTwoTestDB struct {
	*testdb.TestYaml
	mu    sync.Mutex
	calls int
}

func (d *refusesTwoTestDB) InsertTestCase(ctx context.Context, tc *models.TestCase, set string, enableLog bool) error {
	d.mu.Lock()
	d.calls++
	n := d.calls
	d.mu.Unlock()
	switch n {
	case 1:
		return errors.New("write the test case: no space left on device (the first refusal)")
	case 3:
		return errors.New("write the test case: disk quota exceeded (the second refusal)")
	}
	return d.TestYaml.InsertTestCase(ctx, tc, set, enableLog)
}

// keploy mock record --record-requests whose test-case store refused two of
// four test cases: the run counts every refusal ("2 of the 4"), and the error
// it says is the first refusal's, not a later one's. The exit code is
// keploy's 1 and the set is left exactly as it was.
func TestRecordRequests_EveryTestCaseTheStoreRefusedIsCountedAndTheFirstErrorSaid(t *testing.T) {
	dir := t.TempDir()
	set := filepath.Join(dir, "set")
	require.NoError(t, os.MkdirAll(filepath.Join(set, "tests"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(set, "mocks.yaml"), []byte("# old mocks\nversion: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(set, "tests", "test-1.yaml"), []byte("# old case\nname: test-1\n"), 0o644))
	before := snapshotTree(t, dir)

	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.incoming = []*models.TestCase{
		caseAt("", runnerT0.Add(5*time.Millisecond)),
		caseAt("", runnerT0.Add(15*time.Millisecond)),
		caseAt("", runnerT0.Add(30*time.Millisecond)),
		caseAt("", runnerT0.Add(50*time.Millisecond)),
	}
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = dir
	withRequests(cfg)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
	svc.(TestDBSetter).SetTestDB(&refusesTwoTestDB{TestYaml: testdb.New(zap.NewNop(), dir)})
	err := svc.Record(context.Background())
	require.ErrorContains(t, err, "2 of the 4 test cases handed to the test-case store were not written")
	require.ErrorContains(t, err, "(the first refusal)", "the first error was not the one said")
	require.NotContains(t, err.Error(), "(the second refusal)", "a later error was said as the first")
	require.Equal(t, utils.ExitKeployError, utils.ErrCode)
	require.Equal(t, before, snapshotTree(t, dir), "the set was not left exactly as it was")
}

func TestAnAcceptedRecordReplacesTheSetAndLeavesNoCopy(t *testing.T) {
	dir := t.TempDir()
	set := filepath.Join(dir, "set")
	require.NoError(t, os.MkdirAll(set, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(set, "mocks.yaml"), []byte("# old mocks\n"), 0o644))
	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = dir
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	require.NoError(t, New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg).Record(context.Background()))
	data, err := os.ReadFile(filepath.Join(set, "mocks.yaml"))
	require.NoError(t, err)
	require.NotContains(t, string(data), "# old mocks")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the set itself remains")
}

func TestRecordRequestsNeedNoAppPort(t *testing.T) {
	instr := newRunnerInstr(t, sequentialMarks()...)
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
	require.NoError(t, recordSetWith(t, zap.NewNop(), instr, mapdb.New(zap.NewNop(), t.TempDir(), ""), &memTestDB{}, func(cfg *config.Config) { cfg.Mock.RecordRequests = true }))
	opts, read := instr.setup()
	require.True(t, opts.RecordRequests, "the tests' calls to the app are found at connect time, so no port is needed")
	require.True(t, read)
}

// Under the proven switch a record leaves what each test did against real
// infra, kept or not: a runner that failed makes the record restore the set
// (here, remove a fresh one), and the per-test results are written after
// that restore, so they survive it. With the switch off nothing is written.
// A record whose command failed leaves its per-test results, and under the
// switch keeps its recording: judging commits it test by test, keeping the
// previous recording of the test that failed. With the switch off nothing is
// kept, as before.
func TestAFailedRecordLeavesItsPerTestResults(t *testing.T) {
	for _, proven := range []bool{true, false} {
		t.Run(fmt.Sprintf("proven=%v", proven), func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
				judgedBuild(t)
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			dir := t.TempDir()
			passed, failed := mark("orders::TestA", 0, 10*time.Millisecond), mark("orders::TestB", 10*time.Millisecond, 20*time.Millisecond)
			passed.Outcome, failed.Outcome = models.ScopeOutcomePassed, models.ScopeOutcomeFailed
			live := models.LiveRow{Test: "orders::TestA", Exe: "/usr/bin/node", Port: 3000}
			instr := &runnerInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrUnExpected, Err: errors.New("exit status 1")}),
				windows: []models.ScopeWindow{passed, {Live: &live}, failed}}
			instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
			cfg.Path = dir
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })
			svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
			_ = svc.Record(context.Background())
			set := (&mockService{config: cfg}).setName()
			got, err := ReadRecordTestsReceipt(dir, set)
			require.NoError(t, err)
			if !proven {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got, "the per-test results were not left for judging")
			require.Equal(t, []TestReceipt{
				{Name: "orders::TestA", Outcome: models.ScopeOutcomePassed},
				{Name: "orders::TestB", Outcome: models.ScopeOutcomeFailed},
			}, got.Tests)
			require.Equal(t, []models.LiveRow{live}, got.Live, "the record's rows are left with its per-test results")
			_, err = os.Stat(filepath.Join(dir, set, "mocks.yaml"))
			require.NoError(t, err, "under the switch the recording is kept for judging to commit test by test")
		})
	}
}

// Under the switch a record that cannot read what each test did keeps
// nothing, and fails saying so; with it off the record keeps its mocks with
// no per-test windows, as before the switch existed.
func TestARecordThatCannotReadItsTestsKeepsNothing(t *testing.T) {
	for _, proven := range []bool{true, false} {
		t.Run(fmt.Sprintf("proven=%v", proven), func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			dir := t.TempDir()
			instr := &runnerInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})}
			instr.windowsErr = errors.New("connection reset by peer")
			instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -p 1 -json ./...")
			cfg.Path = dir
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })
			svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
			err := svc.Record(context.Background())
			set := (&mockService{config: cfg}).setName()
			_, statErr := os.Stat(filepath.Join(dir, set, "mocks.yaml"))
			if !proven {
				require.NoError(t, err)
				require.NoError(t, statErr, "the switch off: the mocks are kept")
				return
			}
			require.ErrorContains(t, err, "keploy could not read what each test did from its agent, so nothing was kept")
			require.True(t, os.IsNotExist(statErr), "a record that could not read its tests kept a recording")
		})
	}
}

// Under the switch a record whose tests made no call keeps them, as tests
// with no mocks: judging needs their (empty) recordings. With the switch off
// the existing set is left unchanged, as before.
func TestARecordOfTestsWithoutCallsKeepsThemUnderTheSwitch(t *testing.T) {
	for _, proven := range []bool{true, false} {
		t.Run(fmt.Sprintf("proven=%v", proven), func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
				judgedBuild(t)
			} else {
				t.Setenv(provenswitch.Env, "")
			}
			dir := t.TempDir()
			w := mark("orders::TestPure", 0, 10*time.Millisecond)
			w.Outcome, w.Dir = models.ScopeOutcomePassed, "orders"
			instr := &runnerInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped}),
				windows: []models.ScopeWindow{w}}
			cfg := instrConfig(instr.composeInstr, utils.Native, "go test -p 1 -json ./...")
			cfg.Path = dir
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })
			svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
			require.NoError(t, svc.Record(context.Background()))
			set := (&mockService{config: cfg}).setName()
			raw, err := os.ReadFile(filepath.Join(dir, set, "mappings.yaml"))
			if !proven {
				require.True(t, os.IsNotExist(err), "the switch off: a record without calls keeps nothing")
				return
			}
			require.NoError(t, err)
			require.Contains(t, string(raw), "orders::TestPure")
		})
	}
}

// judgedBuild stands for a build that judges what the record keeps.
func judgedBuild(t *testing.T) {
	t.Helper()
	JudgeRecords()
	t.Cleanup(func() { recordsJudged.Store(false) })
}

// Under the switch, in a build no judge runs in, a failed record keeps
// nothing, as before the switch: no one would commit it test by test, and
// the previous recording must not be lost.
func TestAFailedRecordNoOneJudgesKeepsNothing(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	dir := t.TempDir()
	failed := mark("orders::TestB", 0, 10*time.Millisecond)
	failed.Outcome = models.ScopeOutcomeFailed
	instr := &runnerInstr{composeInstr: newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrUnExpected, Err: errors.New("exit status 1")}),
		windows: []models.ScopeWindow{failed}}
	instr.mocks = []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}
	cfg := instrConfig(instr.composeInstr, utils.Native, "go test -json ./...")
	cfg.Path = dir
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
	_ = svc.Record(context.Background())
	set := (&mockService{config: cfg}).setName()
	_, err := os.Stat(filepath.Join(dir, set, "mocks.yaml"))
	require.True(t, os.IsNotExist(err), "a record no one judges kept a failed run's recording")
	require.NoDirExists(t, filepath.Join(dir, set), "the fresh set's folder came back")
}

// Under the proven switch a test ID that ran more than once is retried: its
// last attempt is its recording, failed if any attempt failed, and the calls
// of its earlier attempts are no test's and no pool's.
func TestFoldRetries(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	windows := []models.ScopeWindow{
		{Name: "o::TestA", Start: at(0), End: at(10), Outcome: models.ScopeOutcomeFailed},
		{Name: "o::TestB", Start: at(10), End: at(20), Outcome: models.ScopeOutcomePassed},
		{Name: "o::TestA", Start: at(20), End: at(30), Outcome: models.ScopeOutcomePassed},
	}
	kept, earlier, retried := foldRetries(windows)
	require.Equal(t, map[string]int{"o::TestA": 2}, retried)
	require.Len(t, kept, 2)
	require.Equal(t, "o::TestB", kept[0].Name)
	require.Equal(t, at(20), kept[1].Start, "the last attempt is the recording")
	require.Equal(t, models.ScopeOutcomeFailed, kept[1].Outcome, "failed if any attempt failed")
	require.Equal(t, []models.ScopeWindow{windows[0]}, earlier)

	mocks := []capturedMock{{name: "mock-0", ts: at(5)}, {name: "mock-1", ts: at(25)}, {name: "mock-2", ts: at(35)}}
	require.Equal(t, []models.MockEntry{{Name: "mock-2"}}, startupMocks(kept, withoutRetries(mocks, earlier), nil),
		"an earlier attempt's call is in no pool")

	_, _, none := foldRetries(windows[:2])
	require.Empty(t, none)

	// An earlier attempt's subtests go with it.
	withSubs := append([]models.ScopeWindow{}, windows...)
	withSubs = append(withSubs,
		models.ScopeWindow{Name: "o::TestA/sub", Start: at(2), End: at(8)},
		models.ScopeWindow{Name: "o::TestA/sub", Start: at(22), End: at(28)})
	kept, earlier, _ = foldRetries(withSubs)
	require.Len(t, earlier, 2)
	require.Equal(t, at(2), earlier[1].Start)
	var subs []time.Time
	for _, w := range kept {
		if w.Name == "o::TestA/sub" {
			subs = append(subs, w.Start)
		}
	}
	require.Equal(t, []time.Time{at(22)}, subs)
}

// Under the proven switch a test's mapping lists data-plane mocks only: a
// protocol-phase mock made inside a test (a token fetch, a DNS lookup, a
// MySQL ping) goes to the pool, which serves it to every test (design v14
// §5.2). Without the switch nothing is marked protocol-phase, and mappings
// are as they were.
func TestAMappingListsDataPlaneMocksOnly(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	windows := []models.ScopeWindow{{Name: "o::TestA", Start: at(0), End: at(100)}}
	mocks := []capturedMock{
		{name: "mock-0", ts: at(10)},
		{name: "mock-1", ts: at(20), protocol: true},
		{name: "mock-2", ts: at(30)},
	}
	require.Equal(t, map[string][]models.MockEntry{"o::TestA": {{Name: "mock-0"}, {Name: "mock-2"}}}, correlateScopes(windows, dataPlane(mocks)))
	require.Equal(t, []models.MockEntry{{Name: "mock-1"}}, startupMocks(windows, mocks, nil))
	for i := range mocks {
		mocks[i].protocol = false
	}
	require.Equal(t, map[string][]models.MockEntry{"o::TestA": {{Name: "mock-0"}, {Name: "mock-1"}, {Name: "mock-2"}}}, correlateScopes(windows, dataPlane(mocks)))
	require.Empty(t, startupMocks(windows, mocks, nil))
}

// An answer the client never read (models.Mock.IsUndelivered), made inside a
// test, is in no test's mapping under either switch: no replay serves it, so
// no test makes the call it recorded. It goes to the pool (startup:), which
// requires none, while the answer the client read beside it is the test's.
func TestAMappingListsNoAnswerTheClientNeverRead(t *testing.T) {
	at := func(ms int) time.Time { return runnerT0.Add(time.Duration(ms) * time.Millisecond) }
	windows := []models.ScopeWindow{{Name: "o::TestA", Start: at(0), End: at(100)}}
	mock := func(name string, ms int, unread bool) *models.Mock {
		m := &models.Mock{Name: name, Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"type": "HTTP_CLIENT"}, ReqTimestampMock: at(ms)}}
		if unread {
			m.MarkUndelivered()
		}
		return m
	}
	for _, on := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+on, func(t *testing.T) {
			t.Setenv(provenswitch.Env, on)
			mocks := []capturedMock{capturedOf(mock("mock-0", 10, false)), capturedOf(mock("mock-1", 20, true))}
			require.Equal(t, map[string][]models.MockEntry{"o::TestA": {{Name: "mock-0", Kind: "Http"}}}, correlateScopes(windows, dataPlane(mocks)))
			require.Equal(t, []models.MockEntry{{Name: "mock-1", Kind: "Http"}}, startupMocks(windows, mocks, nil))
			// With a runner's starts (classify), filed by its start's worker
			// and by its own pid alike.
			tests := []models.ScopeWindow{{Name: "o::TestA", Start: at(0), End: at(100), PID: 10}}
			starts := []models.ScopeWindow{{App: true, Ref: "s1", Name: "app#1", Dir: "/r", Program: "app", N: 1, Ready: at(5), Worker: 10}}
			var withStarts []capturedMock
			for _, c := range mocks {
				byStart, byPID := c, c
				byStart.name, byStart.ref = c.name+"@s1", "s1"
				byPID.pid = 10
				withStarts = append(withStarts, byStart, byPID)
			}
			plan := classify(tests, starts, []models.SuiteSpan{{Dir: "/r", Start: at(0), End: at(200)}}, withStarts)
			require.Equal(t, map[string][]models.MockEntry{"o::TestA": {{Name: "mock-0@s1", Kind: "Http", Start: "app#1"}, {Name: "mock-0", Kind: "Http"}}}, plan.tests)
			// A case's mocks list it on neither path either: correlateCases
			// reads every mock in the case's span, with starts (perTest) and
			// without (every mock recorded).
			cases := []capturedMock{{name: "case-1", ts: at(5), end: at(30)}}
			for path, owned := range map[string][]capturedMock{"with starts": plan.perTest, "without starts": mocks} {
				var listed []string
				for _, tc := range correlateCases(windows, owned, cases, nil) {
					listed = append(listed, tc.CaseMocks["case-1"]...)
				}
				require.NotEmpty(t, listed, "%s: the case's mocks", path)
				for _, n := range listed {
					require.NotContains(t, n, "mock-1", "%s: a case's mocks list an answer the client never read", path)
				}
			}
		})
	}
}

// interruptRunnerInstr embeds *runnerInstr (which implements GetIncoming so
// --record-requests stays enabled) and invokes onRun as Run begins.
type interruptRunnerInstr struct {
	*runnerInstr
	onRun func()
}

func (r *interruptRunnerInstr) Run(ctx context.Context, opts models.RunOptions) models.AppError {
	if r.onRun != nil {
		r.onRun()
	}
	return r.runnerInstr.Run(ctx, opts)
}

// An unkept re-record (interrupted with nothing captured, zero calls captured,
// or a failing runner) must never delete the existing mock set's old test
// cases. Previously, Record deferred deleteCases unconditionally, so even an
// interrupt that logged "existing mock set was left unchanged" wiped the set's
// old test cases (and in judged-record mode or with a non-disk TestDB, saveSet
// did not restore them).
func TestUnkeptReRecordKeepsOldTestCases(t *testing.T) {
	t.Run("interrupted-nothing-captured", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		r := newRunnerInstr(t)
		instr := &interruptRunnerInstr{runnerInstr: r, onRun: cancel}
		cfg := instrConfig(r.composeInstr, utils.Native, "./shop.test -test.v")
		cfg.Path = t.TempDir()
		withRequests(cfg)
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		core, logs := observer.New(zapcore.InfoLevel)
		db := &memTestDB{existing: []*models.TestCase{caseAt("test-1", runnerT0), caseAt("test-2", runnerT0)}}
		svc := New(zap.New(core), instr, stubMockDB{}, nil, nil, nil, cfg)
		svc.(TestDBSetter).SetTestDB(db)

		require.NoError(t, svc.Record(ctx))
		require.Empty(t, db.deleted, "interrupted re-record with nothing captured must not delete old test cases")
		require.NotEmpty(t, logs.FilterMessageSnippet("existing mock set was left unchanged").All())
	})

	t.Run("interrupted-nothing-captured-real-disk-judged", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		judgedBuild(t)

		dir := t.TempDir()
		set := filepath.Join(dir, "set")
		require.NoError(t, os.MkdirAll(filepath.Join(set, "tests"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(set, "assets", "test-1"), 0o755))
		caseFile := filepath.Join(set, "tests", "test-1.yaml")
		assetFile := filepath.Join(set, "assets", "test-1", "body.txt")
		require.NoError(t, os.WriteFile(caseFile, []byte("version: api.keploy.io/v1beta1\nkind: Http\nname: test-1\n"), 0o600))
		require.NoError(t, os.WriteFile(assetFile, []byte("keep-body"), 0o600))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		r := newRunnerInstr(t)
		instr := &interruptRunnerInstr{runnerInstr: r, onRun: cancel}
		cfg := instrConfig(r.composeInstr, utils.Native, "./shop.test -test.v")
		cfg.Path = dir
		withRequests(cfg)
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		svc := New(zap.NewNop(), instr, mockdb.New(zap.NewNop(), dir, ""), mapdb.New(zap.NewNop(), dir, ""), nil, nil, cfg)
		svc.(TestDBSetter).SetTestDB(testdb.New(zap.NewNop(), dir))

		require.NoError(t, svc.Record(ctx))
		_, err := os.Stat(caseFile)
		require.NoError(t, err, "interrupted judged re-record deleted old test-1.yaml from disk")
		_, err = os.Stat(assetFile)
		require.NoError(t, err, "interrupted judged re-record deleted old test-1 assets from disk")
	})

	t.Run("zero-captured-calls", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		instr := newRunnerInstr(t)
		db := &memTestDB{existing: []*models.TestCase{caseAt("test-9", runnerT0)}}
		require.NoError(t, recordSetWith(t, zap.NewNop(), instr, nil, db, withRequests))
		require.Empty(t, db.deleted, "zero-capture re-record must not delete old test cases")
	})

	t.Run("runner-failed", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		base := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrUnExpected, Err: errors.New("exit status 1")})
		instr := &runnerInstr{composeInstr: base, mocks: []*models.Mock{mockAt("mock-0", runnerT0.Add(5*time.Millisecond))}}
		db := &memTestDB{existing: []*models.TestCase{caseAt("test-9", runnerT0)}}
		_ = recordSetWith(t, zap.NewNop(), instr, nil, db, withRequests)
		require.Empty(t, db.deleted, "failed re-record must not delete old test cases")
	})
}
