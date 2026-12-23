package cli

import (
	"context"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/platform/docker"
	recordSvc "go.keploy.io/server/v3/pkg/service/record"
	replaySvc "go.keploy.io/server/v3/pkg/service/replay"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func init() {
	Register("record", Record)
}

func Record(ctx context.Context, logger *zap.Logger, cfg *config.Config, serviceFactory ServiceFactory, cmdConfigurator CmdConfigurator) *cobra.Command {
	var cmd = &cobra.Command{
		Use:     "record",
		Short:   "record the keploy testcases from the API calls",
		Example: `keploy record -c "/path/to/user/app"`,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			return cmdConfigurator.Validate(ctx, cmd)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			replaySvc.EnsureS12ServingDefault()
			liveCfg := liveRecordConfig(cfg, serviceFactory)
			beforeSets := snapshotRecordedTestSets(liveCfg)
			// Every failure below arms a non-zero exit and returns nil: the
			// failure is already logged, and a returned error would have cobra
			// print usage on top of it. `return nil` alone exited 0, so a
			// recording that never started read as a clean one to CI (#4772).
			svc, err := serviceFactory.GetService(ctx, cmd.Name())
			if err != nil {
				utils.LogError(logger, err, "failed to get service", zap.String("command", cmd.Name()))
				// A Ctrl+C while the service was being built is a stop, not
				// a failure.
				if ctx.Err() == nil {
					utils.SetExitCodeOnce(utils.ExitCodeFor(err))
				}
				return nil
			}
			var record recordSvc.Service
			var ok bool
			if record, ok = svc.(recordSvc.Service); !ok {
				utils.LogError(logger, nil, "service doesn't satisfy record service interface")
				utils.SetExitCodeOnce(utils.ExitKeployError)
				return nil
			}

			// Start arms the exit code of a recording that failed itself:
			// only it can tell a failure from a stop (a Ctrl+C, the record
			// timer), because it ends ctx as it returns.
			err = record.Start(ctx)

			if err != nil {
				utils.LogError(logger, err, "failed to record")
				return nil
			}

			// OSS post-record learn round (decision (a)): run one learn replay
			// pass over newly recorded test sets so dynamic fields (timestamps,
			// UUIDs, request IDs) are learned onto the recorded mocks and OSS
			// runs the same single exact+learn path everywhere. Skip when the
			// recording itself armed a non-zero exit code (e.g. capture loss).
			if utils.ErrCode == 0 {
				runPostRecordLearnRound(logger, liveCfg, serviceFactory, beforeSets)
			}

			return nil
		},
	}

	err := cmdConfigurator.AddFlags(cmd)
	if err != nil {
		utils.LogError(logger, err, "failed to add record flags")
		return nil
	}

	return cmd
}

func liveRecordConfig(cfg *config.Config, serviceFactory ServiceFactory) *config.Config {
	// Root allocates a dummy config.Config and hands it to every registered
	// command constructor, while ValidateFlags writes into the live
	// config.Config held by provider.ServiceProvider. Prefer the live config
	// so post-record learning sees the validated Path and Command.
	if cp, ok := serviceFactory.(interface{ Config() *config.Config }); ok && cp.Config() != nil {
		return cp.Config()
	}
	return cfg
}

func snapshotRecordedTestSets(cfg *config.Config) map[string]struct{} {
	seen := make(map[string]struct{})
	if cfg == nil || cfg.Path == "" {
		return seen
	}
	entries, err := os.ReadDir(cfg.Path)
	if err != nil {
		return seen
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "test-set-") {
			seen[e.Name()] = struct{}{}
		}
	}
	return seen
}

type learnContainerWaiter interface {
	docker.ContainerWaiter
	Close() error
}

var newLearnDockerWaiter = func(logger *zap.Logger, cfg *config.Config) (learnContainerWaiter, error) {
	return docker.New(logger, cfg)
}

// waitForContainerTeardown blocks on Docker engine events until the recorded
// container has exited (and been removed when created with --rm) before the
// post-record learn replay starts. Native runs return immediately because
// record.Start waits for app process teardown before returning.
func waitForContainerTeardown(ctx context.Context, logger *zap.Logger, cfg *config.Config) {
	if cfg == nil || cfg.ContainerName == "" {
		return
	}
	cli, err := newLearnDockerWaiter(logger, cfg)
	if err != nil || cli == nil {
		return
	}
	defer func() { _ = cli.Close() }()

	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	info, err := cli.ContainerInspect(waitCtx, cfg.ContainerName)
	if err != nil || info.ContainerJSONBase == nil {
		return
	}
	if info.State != nil && info.State.Running {
		notRunCh, errCh := cli.ContainerWait(waitCtx, cfg.ContainerName, container.WaitConditionNotRunning)
		select {
		case <-notRunCh:
		case <-errCh:
			return
		case <-waitCtx.Done():
			return
		}
	}
	if info.HostConfig != nil && info.HostConfig.AutoRemove {
		rmCh, errCh := cli.ContainerWait(waitCtx, cfg.ContainerName, container.WaitConditionRemoved)
		select {
		case <-rmCh:
		case <-errCh:
		case <-waitCtx.Done():
		}
	}
}

func runPostRecordLearnRound(logger *zap.Logger, cfg *config.Config, serviceFactory ServiceFactory, before map[string]struct{}) {
	if cfg == nil || cfg.Path == "" || cfg.Command == "" || cfg.Record.BasePath != "" || cfg.Test.Learn {
		return
	}
	entries, err := os.ReadDir(cfg.Path)
	if err != nil {
		return
	}
	selected := make(map[string][]string)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "test-set-") {
			continue
		}
		if _, existed := before[e.Name()]; existed {
			continue
		}
		testsDir := filepath.Join(cfg.Path, e.Name(), "tests")
		tEntries, err := os.ReadDir(testsDir)
		if err != nil || len(tEntries) == 0 {
			continue
		}
		selected[e.Name()] = []string{}
	}
	if len(selected) == 0 {
		return
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	learnCtx, cancelLearn := context.WithTimeout(sigCtx, 12*time.Minute)
	defer cancelLearn()

	// Preserve keploy record's own exit code: a failure or signal during the
	// optional post-record learn pass must not overwrite utils.ErrCode.
	prevErrCode := utils.ErrCode
	defer func() { utils.ErrCode = prevErrCode }()

	// Snapshot existing report runs so we can remove any ephemeral test-run-N
	// directory created by the learn pass and avoid shifting the user's first
	// `keploy test` away from reports/test-run-0.
	reportsDir := filepath.Join(cfg.Path, "reports")
	_, reportsExistedErr := os.Stat(reportsDir)
	reportsExisted := reportsExistedErr == nil
	beforeReports := make(map[string]struct{})
	if rEntries, rErr := os.ReadDir(reportsDir); rErr == nil {
		for _, re := range rEntries {
			beforeReports[re.Name()] = struct{}{}
		}
	}
	defer func() {
		afterEntries, aErr := os.ReadDir(reportsDir)
		if aErr != nil {
			return
		}
		for _, ae := range afterEntries {
			if !ae.IsDir() || !strings.HasPrefix(ae.Name(), "test-run-") {
				continue
			}
			if _, existed := beforeReports[ae.Name()]; existed {
				continue
			}
			_ = os.RemoveAll(filepath.Join(reportsDir, ae.Name()))
		}
		if !reportsExisted {
			if rem, rErr := os.ReadDir(reportsDir); rErr == nil && len(rem) == 0 {
				_ = os.Remove(reportsDir)
			}
		}
	}()

	prevLearn, prevPool, prevLearnsNoise, prevShareConcurrent := cfg.Test.Learn, cfg.Test.LearnPool, cfg.Test.LearnsNoise, cfg.Test.ShareConcurrent
	prevSelected := cfg.Test.SelectedTests
	prevSkipCov, prevDisableLineCov := cfg.Test.SkipCoverage, cfg.Test.DisableLineCoverage
	prevMocking, prevAPITimeout, prevAPITimeoutSet := cfg.Test.Mocking, cfg.Test.APITimeout, cfg.Test.APITimeoutSet
	cfg.Test.Learn = true
	cfg.Test.LearnPool = true
	cfg.Test.LearnsNoise = true
	cfg.Test.ShareConcurrent = true
	cfg.Test.SelectedTests = selected
	cfg.Test.SkipCoverage = true
	cfg.Test.DisableLineCoverage = true
	cfg.Test.Mocking = true
	cfg.Test.APITimeout = learnRoundAPITimeout(cfg.Path, selected, cfg.Test.APITimeout)
	cfg.Test.APITimeoutSet = true
	defer func() {
		cfg.Test.Learn = prevLearn
		cfg.Test.LearnPool = prevPool
		cfg.Test.LearnsNoise = prevLearnsNoise
		cfg.Test.ShareConcurrent = prevShareConcurrent
		cfg.Test.SelectedTests = prevSelected
		cfg.Test.SkipCoverage = prevSkipCov
		cfg.Test.DisableLineCoverage = prevDisableLineCov
		cfg.Test.Mocking = prevMocking
		cfg.Test.APITimeout = prevAPITimeout
		cfg.Test.APITimeoutSet = prevAPITimeoutSet
	}()

	svc, err := serviceFactory.GetService(learnCtx, "test")
	if err != nil {
		logger.Warn("post-record learn round could not initialize replay service", zap.Error(err))
		return
	}
	replayer, ok := svc.(replaySvc.Service)
	if !ok {
		return
	}

	waitForContainerTeardown(learnCtx, logger, cfg)
	if learnCtx.Err() != nil {
		return
	}

	logger.Info("running post-record learn round to learn dynamic fields for exact replay")
	// Suppress child application stdout/stderr during the post-record learn
	// round so keploy record's stdout contains only the recording session's
	// application output, while buffering the last 16 KiB so a crash-looping
	// or failing learn round surfaces WHY the application failed.
	learnOut := utils.NewChildOutputTail(16 << 10)
	learnRunCtx := utils.WithChildOutputCapture(utils.WithSuppressChildOutput(learnCtx), learnOut)
	learnErr := replayer.Start(learnRunCtx)
	if learnErr != nil && learnCtx.Err() == nil {
		logger.Warn("post-record learn round finished with error", zap.Error(learnErr))
	}

	failSummary := learnRoundFailureSummary(reportsDir, beforeReports)
	if (learnErr != nil || failSummary != "") && learnCtx.Err() == nil {
		if tail := learnOut.String(); tail != "" {
			logger.Warn("post-record learn round did not pass; surfacing captured application output",
				zap.String("reason", failSummary),
				zap.String("app_output", tail))
		} else if failSummary != "" {
			logger.Warn("post-record learn round did not pass",
				zap.String("reason", failSummary))
		}
	}

	// Persist learned response body and header noise from the ephemeral learn
	// report before the deferred cleanup removes the temporary test-run dir.
	if learner, ok := svc.(interface {
		LearnResponseNoise(context.Context, string, []string) error
	}); ok {
		setIDs := make([]string, 0, len(selected))
		for id := range selected {
			setIDs = append(setIDs, id)
		}
		if afterEntries, aErr := os.ReadDir(reportsDir); aErr == nil {
			for _, ae := range afterEntries {
				if !ae.IsDir() || !strings.HasPrefix(ae.Name(), "test-run-") {
					continue
				}
				if _, existed := beforeReports[ae.Name()]; existed {
					continue
				}
				if lErr := learner.LearnResponseNoise(learnCtx, ae.Name(), setIDs); lErr != nil && learnCtx.Err() == nil {
					logger.Warn("failed to persist learned response noise", zap.Error(lErr))
				}
			}
		}
	}
}

// learnRoundFailureSummary inspects ephemeral test-run reports created by the
// post-record learn round and returns a concise summary when any test-set
// finished with a non-PASSED status (e.g. APP_HALTED, FAULT_USER_APP,
// INTERNAL_ERR, FAILED), or "" when all new reports passed (or none exist).
func learnRoundFailureSummary(reportsDir string, beforeReports map[string]struct{}) string {
	entries, err := os.ReadDir(reportsDir)
	if err != nil {
		return ""
	}
	type learnReportDoc struct {
		Name            string `yaml:"name"`
		Status          string `yaml:"status"`
		NotJudgedReason string `yaml:"not_judged_reason"`
	}
	var failures []string
	for _, ae := range entries {
		if !ae.IsDir() || !strings.HasPrefix(ae.Name(), "test-run-") {
			continue
		}
		if _, existed := beforeReports[ae.Name()]; existed {
			continue
		}
		runDir := filepath.Join(reportsDir, ae.Name())
		files, fErr := os.ReadDir(runDir)
		if fErr != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), "-report.yaml") {
				continue
			}
			data, rErr := os.ReadFile(filepath.Join(runDir, f.Name()))
			if rErr != nil {
				continue
			}
			var doc learnReportDoc
			if yErr := yaml.Unmarshal(data, &doc); yErr != nil {
				continue
			}
			status := strings.TrimSpace(doc.Status)
			if status == "" || status == "PASSED" {
				continue
			}
			label := strings.TrimSpace(doc.Name)
			if label == "" {
				label = strings.TrimSuffix(f.Name(), "-report.yaml")
			}
			part := label + ": " + status
			if reason := strings.TrimSpace(doc.NotJudgedReason); reason != "" {
				part += " (" + reason + ")"
			}
			failures = append(failures, part)
		}
	}
	return strings.Join(failures, "; ")
}

// learnRoundAPITimeout computes a safe per-test API timeout for the
// post-record learn round so slow/overlapping recorded requests (e.g. a 5s
// overlap hold) never time out prematurely at a 5s floor and skip learning.
func learnRoundAPITimeout(basePath string, selected map[string][]string, configured uint64) uint64 {
	const (
		minLearnTimeoutSec       = 30
		headroomSec              = 15
		largeMocksFloorBytes     = 4 << 20 // 4 MiB: only scale up for large mock sets
		extraSecPerMiB           = 1
		maxMockSizeExtraTimeoutS = 300
	)
	type testTimestampDoc struct {
		Spec struct {
			Req struct {
				Timestamp time.Time `yaml:"timestamp"`
			} `yaml:"req"`
			Resp struct {
				Timestamp time.Time `yaml:"timestamp"`
			} `yaml:"resp"`
		} `yaml:"spec"`
	}
	var maxRecordedSec uint64
	var maxMocksBytes int64
	for setID := range selected {
		for _, mockFile := range []string{"mocks.yaml", "mocks.gob", "mocks.json"} {
			if st, err := os.Stat(filepath.Join(basePath, setID, mockFile)); err == nil && !st.IsDir() && st.Size() > maxMocksBytes {
				maxMocksBytes = st.Size()
			}
		}
		testsDir := filepath.Join(basePath, setID, "tests")
		entries, err := os.ReadDir(testsDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml")) {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(testsDir, e.Name()))
			if err != nil {
				continue
			}
			var doc testTimestampDoc
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				continue
			}
			if !doc.Spec.Req.Timestamp.IsZero() && doc.Spec.Resp.Timestamp.After(doc.Spec.Req.Timestamp) {
				secs := uint64(math.Ceil(doc.Spec.Resp.Timestamp.Sub(doc.Spec.Req.Timestamp).Seconds()))
				if secs > maxRecordedSec {
					maxRecordedSec = secs
				}
			}
		}
	}
	target := uint64(minLearnTimeoutSec)
	if needed := maxRecordedSec + headroomSec; needed > target {
		target = needed
	}
	if maxMocksBytes > largeMocksFloorBytes {
		extra := uint64((maxMocksBytes-largeMocksFloorBytes)/(1<<20)+1) * extraSecPerMiB
		if extra > maxMockSizeExtraTimeoutS {
			extra = maxMockSizeExtraTimeoutS
		}
		target += extra
	}
	if configured > target {
		target = configured
	}
	return target
}
