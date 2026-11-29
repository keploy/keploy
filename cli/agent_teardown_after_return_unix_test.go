//go:build unix

package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// The agent command leaves its teardown reporter running once it returns:
// main tears more down after it (bpfsafety.GracefulShutdown's link detach,
// enterprise's TLS uprobe removal), taking teardown steps, through to
// utils.MarkDetachDone, and the CLI that stops the agent judges that
// teardown's progress by the reports -- kills it only for want of progress,
// and waits on an agent whose reports stop as on a frozen one.
func TestTheAgentCommandKeepsReportingItsTeardownOnceItReturns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keploy-agent-stop-after")
	t.Cleanup(utils.StopTeardownReporting) // see TestTheAgentReportsItsTeardownWhereTheCLISaid
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, utils.TeardownProgressFileName)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory := agentSvcFactory{svc: agentSvc{setup: func(context.Context) error {
		cancel() // stopped while serving
		return context.Canceled
	}}}
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	t.Setenv(token.Env, testAgentToken)
	cmd := Agent(ctx, zap.NewNop(), &config.Config{}, factory, progressFlag{path: path})
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	// What main removes once the command has returned: a step of it.
	before := utils.TeardownSteps()
	utils.TeardownStep()
	deadline := time.After(10 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if p, err := utils.ParseTeardownProgress(b); err == nil && p.Seq > before {
				return
			}
		}
		select {
		case <-deadline:
			b, _ := os.ReadFile(path)
			t.Fatalf("no teardown report shows the step main took once the agent command returned (seq > %d), the last one is %q: the teardown reporter stopped with the command", before, b)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
