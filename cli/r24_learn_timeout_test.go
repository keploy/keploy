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

type r24TimeoutLearnReplayer struct {
	replaySvc.Service
	cfg              *config.Config
	started          bool
	sawAPITimeout    uint64
	sawAPITimeoutSet bool
}

func (r *r24TimeoutLearnReplayer) Start(_ context.Context) error {
	r.started = true
	r.sawAPITimeout = r.cfg.Test.APITimeout
	r.sawAPITimeoutSet = r.cfg.Test.APITimeoutSet
	return nil
}

func (r *r24TimeoutLearnReplayer) RunTestSet(_ context.Context, _, _ string, _ bool) (models.TestSetStatus, error) {
	return models.TestSetStatusPassed, nil
}

// TestR24_PostRecordLearnRoundSetsAndRestoresAPITimeoutSet verifies that
// runPostRecordLearnRound sets cfg.Test.APITimeoutSet = true alongside
// cfg.Test.APITimeout (so hooks honor the computed timeout instead of leaving
// the HTTP client unbounded) and restores the previous flag on return.
func TestR24_PostRecordLearnRoundSetsAndRestoresAPITimeoutSet(t *testing.T) {
	keployDir := t.TempDir()
	live := config.New()
	live.Path = keployDir
	live.Command = "./app"
	live.Test.APITimeoutSet = false

	before := snapshotRecordedTestSets(live)

	testsDir := filepath.Join(keployDir, "test-set-0", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testsDir, "test-1.yaml"), []byte("kind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	replayer := &r24TimeoutLearnReplayer{cfg: live}
	sf := &stubConfigServiceFactory{liveCfg: live, replayer: replayer}

	runPostRecordLearnRound(zap.NewNop(), live, sf, before)

	if !replayer.started {
		t.Fatal("expected post-record learn round to invoke replayer.Start")
	}
	if !replayer.sawAPITimeoutSet {
		t.Fatalf("cfg.Test.APITimeoutSet during post-record learn round = false, want true (APITimeout=%d)", replayer.sawAPITimeout)
	}
	if live.Test.APITimeoutSet {
		t.Fatal("cfg.Test.APITimeoutSet leaked true after post-record learn round returned")
	}
}
