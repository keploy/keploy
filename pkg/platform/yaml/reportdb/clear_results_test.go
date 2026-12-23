package reportdb_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.keploy.io/server/v3/pkg/service/replay"
	"go.uber.org/zap"
)

func TestClearTestCaseResults_PreservesSiblingSets(t *testing.T) {
	for _, name := range []string{"retry", "first_attempt", "missing_run_and_set"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := reportdb.New(zap.NewNop(), filepath.Join(t.TempDir(), "reports"))
			insert := func(run, set string, result models.TestResult) {
				t.Helper()
				require.NoError(t, db.InsertTestCaseResult(ctx, run, set, &result))
			}
			check := func(run, set string, want []models.TestResult) {
				t.Helper()
				got, err := db.GetTestCaseResults(ctx, run, set)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			sibling := []models.TestResult{
				{TestCaseID: "completed-1", Status: models.TestStatusPassed},
				{TestCaseID: "completed-2", Status: models.TestStatusFailed},
			}
			otherRun := models.TestResult{TestCaseID: "other-run", Status: models.TestStatusPassed}
			previous := models.TestResult{TestCaseID: "previous-attempt", Status: models.TestStatusFailed}
			for _, result := range sibling {
				insert("test-run-0", "test-set-0", result)
			}
			insert("test-run-1", "test-set-0", otherRun)
			if name != "first_attempt" {
				insert("test-run-0", "test-set-1", previous)
			}

			if name == "missing_run_and_set" {
				require.NotPanics(t, func() {
					db.ClearTestCaseResults(ctx, "missing-run", "test-set-0")
				})
				require.NotPanics(t, func() {
					db.ClearTestCaseResults(ctx, "test-run-0", "missing-set")
				})
				check("test-run-0", "test-set-1", []models.TestResult{previous})
			} else {
				db.ClearTestCaseResults(ctx, "test-run-0", "test-set-1")
				cleared, err := db.GetTestCaseResults(ctx, "test-run-0", "test-set-1")
				require.Error(t, err, "a cleared set has no result entry")
				require.Empty(t, cleared)

				fresh := models.TestResult{TestCaseID: "new-attempt", Status: models.TestStatusPassed}
				insert("test-run-0", "test-set-1", fresh)
				check("test-run-0", "test-set-1", []models.TestResult{fresh})
			}

			check("test-run-0", "test-set-0", sibling)
			check("test-run-1", "test-set-0", []models.TestResult{otherRun})
		})
	}
}

func TestPersistedTestSetStatusRoundTrip(t *testing.T) {
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(format.FileExtension(), func(t *testing.T) {
			for _, want := range []models.TestSetStatus{
				models.TestSetStatusPassed,
				models.TestSetStatusIgnored,
				models.TestSetStatusFaultScript,
			} {
				t.Run(string(want), func(t *testing.T) {
					ctx := t.Context()
					path := filepath.Join(t.TempDir(), "reports")
					writer := reportdb.NewWithFormat(zap.NewNop(), path, format)
					require.NoError(t, writer.InsertReport(ctx, "test-run-0", "test-set-0", &models.TestReport{
						TestSet: "test-set-0", Status: string(want),
					}))

					reader := reportdb.NewWithFormat(zap.NewNop(), path, format)
					service := replay.NewReplayer(zap.NewNop(), nil, nil, reader, nil, nil, nil, nil, nil, &config.Config{})
					got, err := service.GetTestSetStatus(ctx, "test-run-0", "test-set-0")
					require.NoError(t, err)
					require.Equal(t, want, got)
				})
			}
		})
	}
}
