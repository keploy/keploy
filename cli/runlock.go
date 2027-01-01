package cli

import (
	"errors"
	"os"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// keployFolderProvider is the part of a CmdConfigurator that knows the keploy folder
// the command line and keploy.yml resolved to. Root hands every command a blank config,
// so conf.Path is always "" in them; the configurator holds the one Validate filled. It
// is not part of CmdConfigurator, so another binary's configurator still satisfies that
// interface: one without it runs unlocked, as before.
type keployFolderProvider interface {
	KeployFolder() string
}

// acquireRunLock takes the keploy folder's run lock for a record or test run and
// returns the func that releases it. ok is false when another run holds the lock;
// the failure is logged and the exit code armed, so the caller only has to return.
// A lock that cannot be taken for any other reason (a filesystem without locks) is
// warned about, and the run goes on without it.
//
// It must be called after Validate, which resolves the folder. The run that docker
// re-executes inside the keploy container (BINARY_TO_DOCKER) skips the lock: the host
// process that started it already holds the lock on the same bind-mounted file, so the
// container's attempt would be refused.
func acquireRunLock(logger *zap.Logger, cmdConfigurator CmdConfigurator) (release func(), ok bool) {
	provider, found := cmdConfigurator.(keployFolderProvider)
	if !found || provider.KeployFolder() == "" || os.Getenv("BINARY_TO_DOCKER") == "true" {
		return func() {}, true
	}
	dir := provider.KeployFolder()
	release, err := utils.AcquireRunLock(dir)
	if errors.Is(err, utils.ErrRunLocked) {
		utils.LogError(logger, err, "failed to start")
		utils.SetExitCodeOnce(utils.ExitKeployError)
		return nil, false
	}
	if err != nil {
		logger.Warn("could not lock the keploy folder, so a second record or test on it will not be refused", zap.Error(err))
		return func() {}, true
	}
	// People commit the keploy folder; the lock file in it is local to this machine.
	if _, err := os.Stat(dir); err == nil {
		if err := utils.AddToGitIgnore(logger, dir, "/"+utils.RunLockFileName); err != nil {
			logger.Debug("failed to git-ignore the run lock", zap.Error(err))
		}
	}
	return release, true
}
