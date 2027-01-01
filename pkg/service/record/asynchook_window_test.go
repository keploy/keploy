package record

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
)

var windowT0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func sec(n int) time.Time { return windowT0.Add(time.Duration(n) * time.Second) }

// windowTest is a test case of kind named name, sent at start and answered a
// second later.
func windowTest(kind models.Kind, name string, start time.Time) *models.TestCase {
	tc := &models.TestCase{Version: models.GetVersion(), Name: name, Kind: kind}
	if kind == models.GRPC_EXPORT {
		tc.GrpcReq = models.GrpcReq{Timestamp: start}
		tc.GrpcResp = models.GrpcResp{Timestamp: start.Add(time.Second)}
		return tc
	}
	tc.HTTPReq = models.HTTPReq{Method: "GET", URL: "http://app.local/" + name, Timestamp: start}
	tc.HTTPResp = models.HTTPResp{StatusCode: 200, Body: "ok", Timestamp: start.Add(time.Second)}
	return tc
}

func TestAsyncAnchorCountsTheTestsTheSetHolds(t *testing.T) {
	const g, h = models.GRPC_EXPORT, models.HTTP
	tests := []struct {
		name      string
		saved     []*models.TestCase
		completed time.Time
		wantAfter string
		wantPos   int
	}{
		{
			name:      "grpc: completes during the first test",
			saved:     []*models.TestCase{windowTest(g, "G1", sec(0)), windowTest(g, "G2", sec(5))},
			completed: sec(3), wantAfter: "G1", wantPos: 1,
		},
		{
			name:      "grpc: completes before the first test",
			saved:     []*models.TestCase{windowTest(g, "G1", sec(0))},
			completed: sec(-1), wantAfter: models.AnchorStartup, wantPos: 0,
		},
		{
			name:      "mixed: a later grpc test is not counted",
			saved:     []*models.TestCase{windowTest(h, "H1", sec(0)), windowTest(g, "G1", sec(5))},
			completed: sec(3), wantAfter: "H1", wantPos: 1,
		},
		{
			name:      "mixed: completes during the grpc test",
			saved:     []*models.TestCase{windowTest(h, "H1", sec(0)), windowTest(g, "G1", sec(2)), windowTest(h, "H2", sec(5))},
			completed: sec(3), wantAfter: "G1", wantPos: 2,
		},
		{
			name:      "http: a test saved again under its name counts once",
			saved:     []*models.TestCase{windowTest(h, "H1", sec(0)), windowTest(h, "H1", sec(2)), windowTest(h, "H2", sec(5))},
			completed: sec(6), wantAfter: "H2", wantPos: 2,
		},
		{
			name:      "grpc: a test saved again under its name counts once",
			saved:     []*models.TestCase{windowTest(g, "G1", sec(0)), windowTest(g, "G1", sec(2)), windowTest(g, "G2", sec(5))},
			completed: sec(6), wantAfter: "G2", wantPos: 2,
		},
		{
			name:      "a test saved again starts when its last capture did",
			saved:     []*models.TestCase{windowTest(h, "H1", sec(0)), windowTest(h, "H2", sec(2)), windowTest(h, "H1", sec(5))},
			completed: sec(3), wantAfter: "H2", wantPos: 1,
		},
		{
			name:      "tests without a name are each counted",
			saved:     []*models.TestCase{windowTest(h, "", sec(0)), windowTest(h, "", sec(2))},
			completed: sec(3), wantAfter: "", wantPos: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newAsyncRec()
			for _, tc := range tt.saved {
				require.NoError(t, r.AfterTestCaseInsert(context.Background(), &TestCaseContext{TestCase: tc, TestSetID: "test-set-0"}))
			}
			m := egress("lane", tt.completed)
			require.NoError(t, r.BeforeMockInsert(context.Background(), &MockContext{Mock: m, TestSetID: "test-set-0"}))
			require.NotNil(t, m.Spec.Async)
			assert.Equal(t, tt.wantAfter, m.Spec.Async.AnchorAfter)
			assert.Equal(t, tt.wantPos, m.Spec.Async.AnchorPos)
		})
	}
}

// The same name in two test sets is two test cases: neither replaces the other.
func TestAsyncAnchorKeepsSameNamedTestsOfDifferentSets(t *testing.T) {
	r := newAsyncRec()
	for i, set := range []string{"test-set-0", "test-set-1"} {
		require.NoError(t, r.AfterTestCaseInsert(context.Background(),
			&TestCaseContext{TestCase: windowTest(models.HTTP, "T", sec(i)), TestSetID: set}))
	}
	require.Len(t, r.tests, 2)
}

// asyncDoneHooks is an AsyncRecorder that says when each test case and mock is
// through, so a test can order the recorder's two streams.
type asyncDoneHooks struct {
	*AsyncRecorder
	done chan struct{}
}

func (h asyncDoneHooks) AfterTestCaseInsert(ctx context.Context, info *TestCaseContext) error {
	defer func() { h.done <- struct{}{} }()
	return h.AsyncRecorder.AfterTestCaseInsert(ctx, info)
}

func (h asyncDoneHooks) AfterMockInsert(context.Context, *MockContext) error {
	h.done <- struct{}{}
	return nil
}

// A recording on disk anchors an async mock to the test its position names in
// the order replay runs the set's tests: replay counts AnchorPos tests in that
// order (async.Engine), so the two must agree.
func TestRecordedAsyncAnchorMatchesReplayOrder(t *testing.T) {
	for _, kind := range []models.Kind{models.HTTP, models.GRPC_EXPORT} {
		t.Run(string(kind), func(t *testing.T) {
			dir, logger := t.TempDir(), zap.NewNop()
			tests, mocks := testdb.New(logger, dir), mockdb.New(logger, dir, "mocks")
			hooks := asyncDoneHooks{AsyncRecorder: newAsyncRec(), done: make(chan struct{}, 16)}
			f := &fakeInstr{
				mappings: make(chan models.TestMockMapping),
				incoming: make(chan *models.TestCase),
				outgoing: make(chan *models.Mock),
			}
			r := New(logger, tests, mocks, mapdb.New(logger, dir, "mappings"),
				&recTelemetry{}, &blockingInstr{f}, recTestSetConf{}, hooks, &config.Config{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ended := make(chan error, 1)
			go func() { ended <- r.Start(ctx) }()
			wait := func(what string) {
				t.Helper()
				select {
				case <-hooks.done:
				case <-time.After(10 * time.Second):
					t.Fatalf("the recorder never saved %s", what)
				}
			}

			// "login" is sent twice under one Keploy-Test-Name: the store
			// keeps the second.
			for _, tc := range []*models.TestCase{
				windowTest(kind, "login", sec(0)), windowTest(kind, "login", sec(2)),
				windowTest(kind, "list", sec(5)), windowTest(kind, "logout", sec(10)),
			} {
				f.incoming <- tc
				wait(tc.Name)
			}
			m := rollMock("poll", sec(6), 10)
			m.Spec.Metadata["kind"] = "lane"
			f.outgoing <- m
			wait("the mock")

			cancel()
			close(f.outgoing)
			close(f.incoming)
			close(f.mappings)
			select {
			case err := <-ended:
				require.NoError(t, err)
			case <-time.After(60 * time.Second):
				t.Fatal("Start did not return")
			}

			sets, err := tests.GetAllTestSetIDs(context.Background())
			require.NoError(t, err)
			require.Len(t, sets, 1)
			order, err := tests.GetTestCases(context.Background(), sets[0])
			require.NoError(t, err)
			require.Len(t, order, 3)

			require.NotNil(t, m.Spec.Async)
			assert.Equal(t, "list", m.Spec.Async.AnchorAfter)
			require.Equal(t, 2, m.Spec.Async.AnchorPos)
			assert.Equal(t, m.Spec.Async.AnchorAfter, order[m.Spec.Async.AnchorPos-1].Name)
		})
	}
}
