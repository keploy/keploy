package mock

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

func TestSetWholeRunMode_LiftsPerTestOnlyRefusalsAndRestores(t *testing.T) {
	judgeReplaysForTest(t)
	require.False(t, wholeRunMode.Load(), "default must keep per-test refusals active")

	// Per-test mode keeps both docker and --on-miss != fail refusals intact.
	instr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	err := replayErrOnMiss(t, instr, utils.DockerCompose, "passthrough")
	require.Error(t, err)
	require.Contains(t, err.Error(), "runs the test command natively")

	// With SetWholeRunMode(true), the per-test-only docker, --strict, and
	// --on-miss!=fail refusals are lifted so whole-run unit mode works while
	// strict matching in the agent stays unconditionally on.
	restore := SetWholeRunMode(true)
	t.Cleanup(restore)
	require.True(t, IsWholeRunMode())

	for _, policy := range []string{"passthrough", "record"} {
		instr2 := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
		err2 := replayErrOnMiss(t, instr2, utils.DockerCompose, policy)
		if err2 != nil {
			require.NotContains(t, err2.Error(), "runs the test command natively")
			require.NotContains(t, err2.Error(), "--on-miss "+policy+" is not supported")
		}
	}

	// --strict is accepted in whole-run mode (already strict by default).
	strictInstr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	strictErr := replayThrough(t, strictInstr, strictInstr, utils.Native, "", func(c *config.Config) { c.Mock.Strict = true })
	if strictErr != nil {
		require.NotContains(t, strictErr.Error(), "--strict is not used")
	}

	rec := &runnerInstr{composeInstr: newInstr(t, agentUpAfterRun, false, models.AppError{AppErrorType: models.ErrAppStopped})}
	recErr := recordSet(t, rec, nil, func(c *config.Config) { c.CommandType = string(utils.DockerCompose) })
	if recErr != nil {
		require.NotContains(t, recErr.Error(), "runs the test command natively")
	}

	restore()
	require.False(t, IsWholeRunMode(), "restore must reset wholeRunMode")
	// Per-test mode also accepts --strict for backwards compatibility (Case 26).
	strictPerTest := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	errPerTest := replayThrough(t, strictPerTest, strictPerTest, utils.Native, "", func(c *config.Config) { c.Mock.Strict = true })
	if errPerTest != nil {
		require.NotContains(t, errPerTest.Error(), "--strict is not used")
	}
}
