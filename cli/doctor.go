package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/service/doctor"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func init() {
	Register("doctor", Doctor)
}

// Doctor is the read-only environment preflight: it probes platform,
// kernel/eBPF prerequisites, privileges, the Docker daemon and the
// file-descriptor limit, and prints one line per check. It mutates
// nothing. With the global --json flag the result is a single JSON
// document on stdout (which the machine-output handling in
// cli/provider keeps free of the logo and log lines); a failing
// required check (today: missing privileges on Linux) makes the
// command exit non-zero.
func Doctor(ctx context.Context, _ *zap.Logger, _ *config.Config, _ ServiceFactory, cmdConfigurator CmdConfigurator) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check that this host can run keploy record",
		// ValidateFlags only (not the full Validate): doctor skips
		// config loading entirely, like update/export/import — its
		// probes never read the app config, a malformed keploy.yml
		// must not stop the diagnosis, the recording startup gate
		// (isCompatible) must not reject the command that explains
		// incompatibility, and nothing may be created on disk.
		// ValidateFlags still resolves --json into cfg.JSONOutput
		// and redirects logs/logo off stdout for machine output,
		// which the JSON branch below depends on.
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			return cmdConfigurator.ValidateFlags(ctx, cmd)
		},
		Long: "Run read-only probes (OS, kernel/BTF/cgroup on Linux, privileges, " +
			"Docker daemon, file-descriptor limit, tool versions) and report what " +
			"would block or degrade a recording, with a remediation for each " +
			"non-pass check. Changes nothing on the host. Exits non-zero only " +
			"when a required check fails (missing privileges on Linux). " +
			"Use --json for a machine-readable result.\n\n" +
			"JSON output is a single document: {\"checks\": [...], \"summary\": {...}}. " +
			"Each check has name (string), status (\"pass\", \"warn\", \"fail\" or \"skip\"), " +
			"detail (what was found), remediation (advice for non-pass checks; omitted " +
			"when empty) and required (true only for checks that gate the exit status). " +
			"summary counts checks by status: {\"pass\": N, \"warn\": N, \"fail\": N, " +
			"\"skip\": N}. Only a required check with status \"fail\" makes the command " +
			"exit non-zero.",
		Example:      "keploy doctor\nkeploy doctor --json | jq .summary",
		SilenceUsage: true,
		// Validate resolves --json (above); AddFlags below registers the
		// common flags Validate reads (config-path and friends).
		RunE: func(cmd *cobra.Command, _ []string) error {
			result := doctor.Run(ctx, doctor.DefaultProbes(), utils.VersionWithEdition())
			out := cmd.OutOrStdout()
			// Read the flag here rather than cfg.JSONOutput: Validate
			// resolves it into the configurator's config, whose instance
			// need not be the one Root handed this command.
			jsonOut, _ := cmd.Flags().GetBool("json")
			if jsonOut {
				if err := utils.NewJSONWriterOut(out, true).Write(result); err != nil {
					return err
				}
			} else if _, err := fmt.Fprint(out, doctor.RenderText(result)); err != nil {
				return err
			}
			if result.Failed(ctx) {
				return fmt.Errorf("doctor: %d required check(s) failed (see remediation)", result.FailedRequired(ctx))
			}
			return nil
		},
	}

	if err := cmdConfigurator.AddFlags(cmd); err != nil {
		return nil
	}
	return cmd
}
