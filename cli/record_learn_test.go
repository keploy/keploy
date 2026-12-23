package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/docker/docker/api/types/container"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	replaySvc "go.keploy.io/server/v3/pkg/service/replay"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type stubConfigServiceFactory struct {
	liveCfg  *config.Config
	replayer replaySvc.Service
	cmds     []string
}

func (s *stubConfigServiceFactory) Config() *config.Config { return s.liveCfg }

func (s *stubConfigServiceFactory) GetService(_ context.Context, cmd string) (interface{}, error) {
	s.cmds = append(s.cmds, cmd)
	if cmd == "test" {
		return s.replayer, nil
	}
	return nil, nil
}

type stubLearnReplayer struct {
	replaySvc.Service
	cfg               *config.Config
	started           bool
	sawLearn          bool
	sawLearnPool      bool
	sawSkipCov        bool
	sawSuppressOutput bool
	sawAPITimeout     uint64
	sawSelected       map[string][]string
}

func (r *stubLearnReplayer) Start(ctx context.Context) error {
	r.started = true
	r.sawLearn = r.cfg.Test.Learn
	r.sawLearnPool = r.cfg.Test.LearnPool
	r.sawSkipCov = r.cfg.Test.SkipCoverage
	r.sawSuppressOutput = utils.ChildOutputSuppressed(ctx)
	r.sawAPITimeout = r.cfg.Test.APITimeout
	r.sawSelected = r.cfg.Test.SelectedTests
	return nil
}

func (r *stubLearnReplayer) RunTestSet(_ context.Context, _, _ string, _ bool) (models.TestSetStatus, error) {
	return models.TestSetStatusPassed, nil
}

func TestLiveRecordConfigPrefersServiceFactoryConfig(t *testing.T) {
	dummy := config.New()
	live := config.New()
	live.Path = "/tmp/live/keploy"
	live.Command = "./app"

	sf := &stubConfigServiceFactory{liveCfg: live}
	got := liveRecordConfig(dummy, sf)
	if got != live {
		t.Fatalf("liveRecordConfig returned %p, want live config %p", got, live)
	}
	if got.Path != "/tmp/live/keploy" || got.Command != "./app" {
		t.Fatalf("liveRecordConfig returned Path=%q Command=%q", got.Path, got.Command)
	}
}

func TestRunPostRecordLearnRoundUsesNewTestSetAndRestoresConfig(t *testing.T) {
	keployDir := t.TempDir()
	live := config.New()
	live.Path = keployDir
	live.Command = "./app"

	before := snapshotRecordedTestSets(live)

	testsDir := filepath.Join(keployDir, "test-set-0", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte("kind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	replayer := &stubLearnReplayer{cfg: live}
	sf := &stubConfigServiceFactory{liveCfg: live, replayer: replayer}

	runPostRecordLearnRound(zap.NewNop(), live, sf, before)

	if !replayer.started {
		t.Fatal("expected post-record learn round to invoke replayer.Start")
	}
	if !replayer.sawLearn || !replayer.sawLearnPool || !replayer.sawSkipCov || !replayer.sawSuppressOutput {
		t.Fatalf("learn flags during round = (learn=%v, pool=%v, skipCov=%v, suppressOut=%v), want all true",
			replayer.sawLearn, replayer.sawLearnPool, replayer.sawSkipCov, replayer.sawSuppressOutput)
	}
	if _, ok := replayer.sawSelected["test-set-0"]; !ok {
		t.Fatalf("selected test sets = %v, want test-set-0", replayer.sawSelected)
	}
	if live.Test.Learn || live.Test.LearnPool || live.Test.LearnsNoise || live.Test.SkipCoverage {
		t.Fatalf("post-record learn round leaked config flags: %+v", live.Test)
	}
}

func TestRunPostRecordLearnRoundHasNoEnvEscapeHatch(t *testing.T) {
	t.Setenv("KEPLOY_DISABLE_AUTO_REPLAY", "1")
	keployDir := t.TempDir()
	live := config.New()
	live.Path = keployDir
	live.Command = "./app"

	before := snapshotRecordedTestSets(live)
	testsDir := filepath.Join(keployDir, "test-set-0", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte("kind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	replayer := &stubLearnReplayer{cfg: live}
	sf := &stubConfigServiceFactory{liveCfg: live, replayer: replayer}
	runPostRecordLearnRound(zap.NewNop(), live, sf, before)
	if !replayer.started {
		t.Fatal("KEPLOY_DISABLE_AUTO_REPLAY must not disable post-record learn round")
	}
}

type fakeLearnWaiter struct {
	info       container.InspectResponse
	inspectErr error
	conditions []container.WaitCondition
	closed     bool
}

func (f *fakeLearnWaiter) ContainerInspect(_ context.Context, _ string) (container.InspectResponse, error) {
	return f.info, f.inspectErr
}

func (f *fakeLearnWaiter) ContainerWait(_ context.Context, _ string, cond container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	f.conditions = append(f.conditions, cond)
	ok := make(chan container.WaitResponse, 1)
	ok <- container.WaitResponse{}
	return ok, make(chan error)
}

func (f *fakeLearnWaiter) Close() error {
	f.closed = true
	return nil
}

func TestWaitForContainerTeardownUsesEngineEvents(t *testing.T) {
	prev := newLearnDockerWaiter
	t.Cleanup(func() { newLearnDockerWaiter = prev })

	w := &fakeLearnWaiter{
		info: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				State:      &container.State{Running: true},
				HostConfig: &container.HostConfig{AutoRemove: true},
			},
		},
	}
	newLearnDockerWaiter = func(_ *zap.Logger, _ *config.Config) (learnContainerWaiter, error) {
		return w, nil
	}

	cfg := config.New()
	cfg.ContainerName = "demo-app"
	waitForContainerTeardown(context.Background(), zap.NewNop(), cfg)

	want := []container.WaitCondition{container.WaitConditionNotRunning, container.WaitConditionRemoved}
	if !slices.Equal(w.conditions, want) {
		t.Fatalf("ContainerWait conditions = %v, want %v", w.conditions, want)
	}
	if !w.closed {
		t.Fatal("expected docker client Close to be called")
	}

	t.Run("nil ContainerJSONBase and nil client do not panic", func(t *testing.T) {
		empty := &fakeLearnWaiter{info: container.InspectResponse{}}
		newLearnDockerWaiter = func(_ *zap.Logger, _ *config.Config) (learnContainerWaiter, error) {
			return empty, nil
		}
		waitForContainerTeardown(context.Background(), zap.NewNop(), cfg)
		if !empty.closed || len(empty.conditions) != 0 {
			t.Fatalf("empty inspect: closed=%v conditions=%v", empty.closed, empty.conditions)
		}

		newLearnDockerWaiter = func(_ *zap.Logger, _ *config.Config) (learnContainerWaiter, error) {
			return nil, nil
		}
		waitForContainerTeardown(context.Background(), zap.NewNop(), cfg)
	})
}

func TestRunPostRecordLearnRoundRaisesAPITimeoutForSlowRecordedTests(t *testing.T) {
	keployDir := t.TempDir()
	live := config.New()
	live.Path = keployDir
	live.Command = "./app"
	live.Test.APITimeout = 0

	before := snapshotRecordedTestSets(live)
	testsDir := filepath.Join(keployDir, "test-set-0", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A 22-second recorded test must raise the learn round timeout above 30s
	// (22 + 15 = 37s) instead of clamping at 5s, and restore 0 afterward.
	slowTest := `kind: Http
spec:
  req:
    timestamp: 2026-12-22T10:00:00Z
  resp:
    timestamp: 2026-12-22T10:00:22Z
`
	if err := os.WriteFile(filepath.Join(testsDir, "test-slow.yaml"), []byte(slowTest), 0o644); err != nil {
		t.Fatal(err)
	}

	replayer := &stubLearnReplayer{cfg: live}
	sf := &stubConfigServiceFactory{liveCfg: live, replayer: replayer}

	runPostRecordLearnRound(zap.NewNop(), live, sf, before)

	if !replayer.started {
		t.Fatal("expected post-record learn round to invoke replayer.Start")
	}
	if replayer.sawAPITimeout != 37 {
		t.Fatalf("learn round APITimeout = %d, want 37 (22s recorded + 15s headroom)", replayer.sawAPITimeout)
	}
	if live.Test.APITimeout != 0 {
		t.Fatalf("APITimeout was not restored after learn round: got %d, want 0", live.Test.APITimeout)
	}

	// Fast tests (e.g. 5.1s overlap hold) get at least the 30s floor.
	fastDir := filepath.Join(keployDir, "test-set-1", "tests")
	if err := os.MkdirAll(fastDir, 0o755); err != nil {
		t.Fatal(err)
	}
	overlapTest := `kind: Http
spec:
  req:
    timestamp: 2026-12-22T10:00:00Z
  resp:
    timestamp: 2026-12-22T10:00:05.1Z
`
	if err := os.WriteFile(filepath.Join(fastDir, "test-overlap.yaml"), []byte(overlapTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := learnRoundAPITimeout(keployDir, map[string][]string{"test-set-1": {}}, 0); got != 30 {
		t.Fatalf("learnRoundAPITimeout(5.1s) = %d, want 30", got)
	}
	if got := learnRoundAPITimeout(keployDir, map[string][]string{"test-set-1": {}}, 60); got != 60 {
		t.Fatalf("learnRoundAPITimeout(configured 60) = %d, want 60", got)
	}

	// Large mock sets (>4 MiB) scale timeout above the 30s floor so
	// post-record learn does not time out mid-replay on loaded runners.
	largeDir := filepath.Join(keployDir, "test-set-2", "tests")
	if err := os.MkdirAll(largeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(largeDir, "test-fast.yaml"), []byte(overlapTest), 0o644); err != nil {
		t.Fatal(err)
	}
	bigMocks, err := os.Create(filepath.Join(keployDir, "test-set-2", "mocks.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bigMocks.Truncate(14 << 20); err != nil { // 14 MiB -> +11s -> 41s
		_ = bigMocks.Close()
		t.Fatal(err)
	}
	_ = bigMocks.Close()
	if got := learnRoundAPITimeout(keployDir, map[string][]string{"test-set-2": {}}, 0); got != 41 {
		t.Fatalf("learnRoundAPITimeout(14 MiB mocks) = %d, want 41", got)
	}
}
