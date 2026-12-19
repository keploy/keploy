package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	replaySvc "go.keploy.io/server/v3/pkg/service/replay"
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
	cfg          *config.Config
	started      bool
	sawLearn     bool
	sawLearnPool bool
	sawSkipCov   bool
	sawSelected  map[string][]string
}

func (r *stubLearnReplayer) Start(_ context.Context) error {
	r.started = true
	r.sawLearn = r.cfg.Test.Learn
	r.sawLearnPool = r.cfg.Test.LearnPool
	r.sawSkipCov = r.cfg.Test.SkipCoverage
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

	runPostRecordLearnRound(context.Background(), zap.NewNop(), live, sf, before)

	if !replayer.started {
		t.Fatal("expected post-record learn round to invoke replayer.Start")
	}
	if !replayer.sawLearn || !replayer.sawLearnPool || !replayer.sawSkipCov {
		t.Fatalf("learn flags during round = (learn=%v, pool=%v, skipCov=%v), want all true",
			replayer.sawLearn, replayer.sawLearnPool, replayer.sawSkipCov)
	}
	if _, ok := replayer.sawSelected["test-set-0"]; !ok {
		t.Fatalf("selected test sets = %v, want test-set-0", replayer.sawSelected)
	}
	if live.Test.Learn || live.Test.LearnPool || live.Test.LearnsNoise || live.Test.SkipCoverage {
		t.Fatalf("post-record learn round leaked config flags: %+v", live.Test)
	}
}
