package cli

import (
	"context"
	"runtime"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	ptls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.uber.org/zap"
)

func init() {
	Register("ca", CA)
}

// CA groups commands that manage Keploy's MITM certificate authority on this
// host. Today it carries one subcommand, `clean`, which removes the retired
// static CA and any previously persisted Windows Keploy MITM CAs left behind
// by older keploy versions.
func CA(ctx context.Context, logger *zap.Logger, _ *config.Config, _ ServiceFactory, _ CmdConfigurator) *cobra.Command {
	caCmd := &cobra.Command{
		Use:   "ca",
		Short: "Manage Keploy's MITM certificate authority on this host",
	}
	caCmd.AddCommand(caCleanCmd(ctx, logger))
	return caCmd
}

// caCleanCmd removes every trace of the retired static MITM CA (CN="My Custom
// CA", whose private key was public) and any previously persisted Windows
// Keploy MITM CAs (in %LOCALAPPDATA%\Keploy\ca, CurrentUser\Root,
// LocalMachine\Root, and JDK cacerts) plus leftover temp trust files.
// Current keploy versions on Windows generate a fresh ephemeral in-memory CA
// per run and never write to any Windows certificate store or JDK cacerts; this
// command cleans up hosts that still carry older entries.
func caCleanCmd(ctx context.Context, logger *zap.Logger) *cobra.Command {
	var fresh bool
	example := "sudo keploy ca clean --fresh"
	done := "done. If anything could not be removed, re-run with sudo so the system trust store is writable."
	longDesc := "Remove the retired static Keploy MITM CA (CN=\"My Custom CA\") and any previously persisted Windows Keploy MITM CAs from this host's trust stores, JDK cacerts, and leftover temp/config directories.\n\n" +
		"On Windows, older versions persisted a 10-year CA key under %LOCALAPPDATA%\\Keploy\\ca and installed its certificate into CurrentUser\\Root, LocalMachine\\Root (when run elevated), and JDK cacerts. " +
		"If you previously accepted Windows' trust prompt for Keploy's CA, treat that key as compromised and run 'keploy ca clean' (from an administrator's prompt if Keploy ever ran elevated or modified a system JDK)."
	if runtime.GOOS == "windows" {
		// No sudo: the machine's ROOT store and system JDK cacerts are written from an administrator's prompt.
		example = "keploy ca clean   # from an administrator's prompt, to clean LocalMachine\\Root and system JDK cacerts too"
		done = "done. If any LocalMachine\\Root or system JDK cacerts entries could not be removed, re-run 'keploy ca clean' from an administrator's prompt."
	}
	cleanCmd := &cobra.Command{
		Use:     "clean",
		Short:   "Remove retired and legacy persisted Keploy MITM CAs from this host",
		Long:    longDesc,
		Example: example,
		RunE: func(_ *cobra.Command, _ []string) error {
			logger.Info("removing retired and legacy persisted Keploy MITM CAs from this host")
			ptls.SweepLegacyCAAggressive(ctx, logger, fresh)
			logger.Info(done)
			return nil
		},
	}
	cleanCmd.Flags().BoolVar(&fresh, "fresh", false, "rebuild the system trust bundle from scratch after removal (update-ca-certificates --fresh on Debian/Ubuntu)")
	return cleanCmd
}
