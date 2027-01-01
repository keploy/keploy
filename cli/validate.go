package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/service/validate"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func init() {
	Register("validate", ValidateCmd)
}

// ValidateCmd is `keploy validate`: a read-only inspection of a
// recorded tree (tests, mocks, mappings) that reports malformed
// files and inconsistent references without starting the app, Docker,
// or the agent, and changes nothing on disk. It exits non-zero when
// any error-severity finding exists. --path may point at the project
// root (containing keploy/) or at the keploy folder itself.
func ValidateCmd(ctx context.Context, logger *zap.Logger, _ *config.Config, _ ServiceFactory, cmdConfigurator CmdConfigurator) *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check recorded tests, mocks and mappings for problems before replay",
		Long: "Read-only validation of the local recording under <path>/keploy " +
			"(or <path> itself when it already is the keploy folder): every test " +
			"case file is decoded the way replay decodes it, mock files " +
			"(yaml/json/gob) are decoded and checked for truncation and " +
			"duplicate names, and mappings are checked for duplicate test " +
			"entries and references to mocks that no longer exist. Findings " +
			"carry a suggested next step; the command exits non-zero when " +
			"any error-severity finding exists. It never modifies, downloads, " +
			"or repairs recordings. Use --json for a machine-readable result.",
		Example:      "keploy validate\nkeploy validate --path ./myapp\nkeploy validate --json | jq .findings",
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			return cmdConfigurator.Validate(ctx, cmd)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			result := validate.Validate(resolveKeployDir(path))
			jsonOut, _ := cmd.Flags().GetBool("json")
			if jsonOut {
				if err := utils.NewJSONWriterOut(out, true).Write(result); err != nil {
					return err
				}
			} else if _, err := fmt.Fprint(out, validate.RenderText(result)); err != nil {
				return err
			}
			if result.Failed() {
				return fmt.Errorf("validate: %d error finding(s) (see above)", countErrors(result))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&path, "path", "p", ".", "Project root containing the keploy folder, or the keploy folder itself")

	if err := cmdConfigurator.AddFlags(cmd); err != nil {
		utils.LogError(logger, err, "failed to add validate flags")
		return nil
	}
	return cmd
}

// resolveKeployDir accepts either the project root (keploy/ inside it)
// or the keploy folder itself, preferring the nested folder when both
// look like recordings.
func resolveKeployDir(path string) string {
	nested := filepath.Join(path, "keploy")
	if isKeployDir(nested) {
		return nested
	}
	return path
}

// isKeployDir recognizes a keploy folder by the layout the recorder
// always writes: test-set-* subdirectories (the same discovery
// validate.Validate and replay use). Custom-named sets are not a
// layout keploy produces, so a folder without them is not mistaken
// for a recording root here — and if neither candidate matches,
// Validate reports "no test-set-* folders found" as an error
// finding (exit non-zero) rather than silently passing.
func isKeployDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && len(e.Name()) > 9 && e.Name()[:9] == "test-set-" {
			return true
		}
	}
	return false
}

func countErrors(r validate.Result) int {
	n := 0
	for _, f := range r.Findings {
		if f.Severity == validate.SeverityError {
			n++
		}
	}
	return n
}
