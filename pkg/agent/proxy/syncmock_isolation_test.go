package proxy

import (
	"testing"
	"time"

	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// findBufferedMockLeak binds a probe channel, flushes owned/startup/async
// buffered mocks out of mgr, detaches the probe, and returns the first
// stranded mock if any leaked into mgr's buffer.
func findBufferedMockLeak(mgr *syncMock.SyncMockManager) (*models.Mock, bool) {
	probe := make(chan *models.Mock, 64)
	mgr.SetOutputChannel(probe)
	mgr.FlushOwnedWindows()
	mgr.SetOutputChannel(nil)
	select {
	case leaked := <-probe:
		return leaked, true
	default:
		return nil, false
	}
}

// isolateGlobalSyncMock installs a fresh SyncMockManager as the process-global
// singleton returned by syncMock.Get() for the lifetime of t. Its t.Cleanup
// runs LIFO (after cleanups registered later by t): it probes the isolated
// manager for any stranded buffered mocks that would have leaked into a later
// test had the singleton been shared, detaches the output channel, and always
// restores the previous global manager.
//
// Callers must not invoke this from t.Parallel() tests that share syncMock.Get()
// concurrently.
func isolateGlobalSyncMock(t *testing.T) *syncMock.SyncMockManager {
	t.Helper()
	mgr := syncMock.New(zap.NewNop())
	restore := syncMock.ReplaceForTest(mgr)
	t.Cleanup(func() {
		defer restore()
		if leaked, ok := findBufferedMockLeak(mgr); ok {
			t.Fatalf("test left buffered mock in its syncMock manager: name=%q kind=%s", leaked.Name, leaked.Kind)
		}
	})
	return mgr
}

func TestIsolateGlobalSyncMockIsolatesAndRestores(t *testing.T) {
	outer := isolateGlobalSyncMock(t)
	var inner *syncMock.SyncMockManager
	t.Run("isolated subtest", func(t *testing.T) {
		inner = isolateGlobalSyncMock(t)
		if inner == outer {
			t.Fatal("isolateGlobalSyncMock returned the outer global manager")
		}
		if syncMock.Get() != inner {
			t.Fatal("syncMock.Get() did not return the isolated manager")
		}
		inner.SetFirstRequestSignaled()
		now := time.Now()
		inner.ResolveRange(now.Add(-time.Second), now, "isolated-window", true, false)
	})
	if syncMock.Get() != outer {
		t.Fatal("isolateGlobalSyncMock did not restore the outer global manager")
	}
	if outer.GetFirstReqSeen() {
		t.Fatal("isolated subtest mutation leaked firstReqSeen into the outer global manager")
	}
}

func TestFindBufferedMockLeakDetectsUnboundMock(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	mgr.StartRecordSession()
	want := &models.Mock{
		Kind: models.HTTP,
		Name: "leaked-unbound",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: time.Now(),
		},
	}
	mgr.AddMock(want)
	leaked, ok := findBufferedMockLeak(mgr)
	if !ok || leaked == nil {
		t.Fatal("findBufferedMockLeak missed an unbound buffered mock")
	}
	if leaked != want {
		t.Fatalf("findBufferedMockLeak returned %p (%q), want %p", leaked, leaked.Name, want)
	}
}
