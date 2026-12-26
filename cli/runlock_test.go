package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/cli/provider"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// folderConfigurator is the real configurator with the flags and the validation left
// out. Its Validate fills the config main hands the configurator, which is not the one
// Root hands the commands.
type folderConfigurator struct {
	*provider.CmdConfigurator
	conf   *config.Config
	folder string
}

func (folderConfigurator) AddFlags(*cobra.Command) error { return nil }

func (c folderConfigurator) Validate(context.Context, *cobra.Command) error {
	c.conf.Path = c.folder
	return nil
}

// startedFactory records that a run got past the lock, then stops it.
type startedFactory struct{ started *bool }

func (f startedFactory) GetService(context.Context, string) (interface{}, error) {
	*f.started = true
	return nil, errors.New("stop here")
}

// runFromRoot runs command on folder through Root, as main does, and reports whether
// the run got past the lock.
func runFromRoot(t *testing.T, command, folder string) bool {
	t.Helper()
	saved := utils.ErrCode
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = saved })

	conf := config.New()
	var started bool
	root := Root(context.Background(), zap.NewNop(), startedFactory{&started}, folderConfigurator{
		CmdConfigurator: provider.NewCmdConfigurator(zap.NewNop(), conf),
		conf:            conf,
		folder:          folder,
	})
	root.SetArgs([]string{command})
	if err := root.Execute(); err != nil {
		t.Fatalf("keploy %s: %v", command, err)
	}
	if utils.ErrCode != utils.ExitKeployError {
		t.Fatalf("keploy %s: exit code %d, want %d", command, utils.ErrCode, utils.ExitKeployError)
	}
	return started
}

func TestSecondRunOnTheSameKeployFolderIsRefused(t *testing.T) {
	for _, command := range []string{"record", "test"} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("BINARY_TO_DOCKER", "")
			folder := filepath.Join(t.TempDir(), "keploy")
			if err := os.Mkdir(folder, 0o755); err != nil {
				t.Fatal(err)
			}

			release, err := utils.AcquireRunLock(folder)
			if err != nil {
				t.Fatal(err)
			}
			if runFromRoot(t, command, folder) {
				t.Fatalf("keploy %s started while another run held the folder", command)
			}

			release()
			if !runFromRoot(t, command, folder) {
				t.Fatalf("keploy %s was refused after the other run ended", command)
			}

			ignored, err := os.ReadFile(filepath.Join(folder, ".gitignore"))
			if err != nil || !strings.Contains(string(ignored), "/"+utils.RunLockFileName) {
				t.Fatalf(".gitignore = %q, %v; want it to list the lock file", ignored, err)
			}
		})
	}
}

// The container's keploy shares the bind-mounted folder with the host process that
// started it and holds the lock.
func TestRunInsideTheKeployContainerSkipsTheLock(t *testing.T) {
	t.Setenv("BINARY_TO_DOCKER", "true")
	folder := filepath.Join(t.TempDir(), "keploy")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	release, err := utils.AcquireRunLock(folder)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !runFromRoot(t, "record", folder) {
		t.Fatal("keploy record was refused by the lock its own host process holds")
	}
}

func TestRunWithoutAKeployFolderLeavesNoneBehind(t *testing.T) {
	t.Setenv("BINARY_TO_DOCKER", "")
	folder := filepath.Join(t.TempDir(), "keploy")
	if !runFromRoot(t, "record", folder) {
		t.Fatal("keploy record did not start")
	}
	if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: got %v, want it not to exist", folder, err)
	}
}
