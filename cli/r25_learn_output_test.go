package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	replaySvc "go.keploy.io/server/v3/pkg/service/replay"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type fakeLearnServiceFactory struct {
	replayer replaySvc.Service
}

func (f fakeLearnServiceFactory) GetService(_ context.Context, _ string) (interface{}, error) {
	return f.replayer, nil
}

type fakeLearnReplayer struct {
	replaySvc.Service
	startFn func(ctx context.Context) error
}

func (r fakeLearnReplayer) Start(ctx context.Context) error {
	return r.startFn(ctx)
}

// TestR25_PostRecordLearnRoundSurfacesChildOutputOnFailure verifies that when
// the post-record learn round fails or produces a non-PASSED report (e.g. a
// crash-looping listmonk container), keploy surfaces the buffered child output
// via warning logs, while staying quiet on clean PASSED runs.
func TestR25_PostRecordLearnRoundSurfacesChildOutputOnFailure(t *testing.T) {
	makeSet := func(t *testing.T) (string, map[string]struct{}) {
		t.Helper()
		dir := t.TempDir()
		setDir := filepath.Join(dir, "test-set-0")
		if err := os.MkdirAll(filepath.Join(setDir, "tests"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(setDir, "tests", "test-1.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte("version: api.keploy.io/v1beta1\nkind: Http\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir, map[string]struct{}{}
	}

	t.Run("crash_loop_report_surfaces_captured_output", func(t *testing.T) {
		dir, before := makeSet(t)
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		cfg := config.New()
		cfg.Path = dir
		cfg.Command = "echo app"

		factory := fakeLearnServiceFactory{
			replayer: fakeLearnReplayer{
				startFn: func(ctx context.Context) error {
					if !utils.ChildOutputSuppressed(ctx) {
						t.Error("learn round must suppress child output on stdout")
					}
					capW := utils.ChildOutputCapture(ctx)
					if capW == nil {
						t.Error("learn round must attach ChildOutputCapture writer")
						return nil
					}
					_, _ = capW.Write([]byte("error connecting to DB: dial tcp: connection refused\n"))
					// Write an ephemeral non-PASSED learn report as Replay does.
					runDir := filepath.Join(dir, "reports", "test-run-0")
					if err := os.MkdirAll(runDir, 0o755); err != nil {
						return err
					}
					rep := "name: test-set-0-report\nstatus: INTERNAL_ERR\nnot_judged_reason: it restarted 4 time(s) without listening\n"
					return os.WriteFile(filepath.Join(runDir, "test-set-0-report.yaml"), []byte(rep), 0o644)
				},
			},
		}

		runPostRecordLearnRound(logger, cfg, factory, before)

		foundOutput := false
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "surfacing captured application output") {
				ctxMap := entry.ContextMap()
				appOut, _ := ctxMap["app_output"].(string)
				reason, _ := ctxMap["reason"].(string)
				if strings.Contains(appOut, "error connecting to DB: dial tcp: connection refused") &&
					strings.Contains(reason, "it restarted 4 time(s) without listening") {
					foundOutput = true
				}
			}
		}
		if !foundOutput {
			t.Fatalf("expected warning surfacing captured app output and failure reason, got logs: %+v", logs.All())
		}
	})

	t.Run("start_error_surfaces_captured_output", func(t *testing.T) {
		dir, before := makeSet(t)
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		cfg := config.New()
		cfg.Path = dir
		cfg.Command = "echo app"

		factory := fakeLearnServiceFactory{
			replayer: fakeLearnReplayer{
				startFn: func(ctx context.Context) error {
					if capW := utils.ChildOutputCapture(ctx); capW != nil {
						_, _ = capW.Write([]byte("panic: missing config.toml\n"))
					}
					return errors.New("app exited with status 1")
				},
			},
		}

		runPostRecordLearnRound(logger, cfg, factory, before)

		found := false
		for _, entry := range logs.All() {
			if appOut, _ := entry.ContextMap()["app_output"].(string); strings.Contains(appOut, "panic: missing config.toml") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected captured app output on Start error, got logs: %+v", logs.All())
		}
	})

	t.Run("passed_learn_round_stays_quiet", func(t *testing.T) {
		dir, before := makeSet(t)
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)
		cfg := config.New()
		cfg.Path = dir
		cfg.Command = "echo app"

		factory := fakeLearnServiceFactory{
			replayer: fakeLearnReplayer{
				startFn: func(ctx context.Context) error {
					if capW := utils.ChildOutputCapture(ctx); capW != nil {
						_, _ = capW.Write([]byte("normal noisy boot log\n"))
					}
					runDir := filepath.Join(dir, "reports", "test-run-0")
					if err := os.MkdirAll(runDir, 0o755); err != nil {
						return err
					}
					rep := "name: test-set-0-report\nstatus: " + string(models.TestSetStatusPassed) + "\n"
					return os.WriteFile(filepath.Join(runDir, "test-set-0-report.yaml"), []byte(rep), 0o644)
				},
			},
		}

		runPostRecordLearnRound(logger, cfg, factory, before)

		for _, entry := range logs.All() {
			if _, hasOut := entry.ContextMap()["app_output"]; hasOut {
				t.Fatalf("passed learn round must not dump app output, got: %+v", entry)
			}
		}
	})
}
