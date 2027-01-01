package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
)

// keploy test -t test-set-1 reports on test-set-1 only. A keploy normalize
// with no --tests after it normalizes what that run has, and does not stop at
// the sets it left out.
func TestNormalizeAfterARunOfSomeTestSets(t *testing.T) {
	const recorded, answered = `{"v":"old"}`, `{"v":"new"}`
	for _, tc := range []struct {
		name     string
		reported []string
		selected []config.SelectedTests
		want     map[string]string
		wantErr  bool
	}{
		{
			name:     "first set not in the run",
			reported: []string{"test-set-1"},
			want:     map[string]string{"test-set-0": recorded, "test-set-1": answered},
		},
		{
			name:     "last set not in the run",
			reported: []string{"test-set-0"},
			want:     map[string]string{"test-set-0": answered, "test-set-1": recorded},
		},
		{
			name:     "every set in the run",
			reported: []string{"test-set-0", "test-set-1"},
			want:     map[string]string{"test-set-0": answered, "test-set-1": answered},
		},
		{
			name:     "selected set not in the run",
			reported: []string{"test-set-1"},
			selected: []config.SelectedTests{{TestSet: "test-set-0"}},
			want:     map[string]string{"test-set-0": recorded, "test-set-1": recorded},
			wantErr:  true,
		},
		{
			name:    "no set in the run",
			want:    map[string]string{"test-set-0": recorded, "test-set-1": recorded},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			tests := testdb.New(zap.NewNop(), root)
			reports := reportdb.New(zap.NewNop(), root+"/reports")
			for _, testSetID := range []string{"test-set-0", "test-set-1"} {
				require.NoError(t, tests.InsertTestCase(ctx, tcase("test-1", "GET", "http://h/v", nil, "", 200, nil, recorded), testSetID, false))
			}
			for _, testSetID := range tc.reported {
				require.NoError(t, reports.InsertReport(ctx, "test-run-0", testSetID, &models.TestReport{
					Name: testSetID + "-report",
					Tests: []models.TestResult{{
						Kind: models.HTTP, TestCaseID: "test-1", Status: models.TestStatusFailed,
						Res: models.HTTPResp{StatusCode: 200, Body: answered},
					}},
				}))
			}

			cfg := config.New()
			cfg.Path = root
			cfg.Normalize.TestRun = "test-run-0"
			cfg.Normalize.SelectedTests = tc.selected
			svc := &Tools{logger: zap.NewNop(), config: cfg, testDB: tests, reportDB: reports}
			err := svc.Normalize(ctx)
			if tc.wantErr {
				require.ErrorContains(t, err, "failed to get test report")
			} else {
				require.NoError(t, err)
			}

			for testSetID, body := range tc.want {
				cases, err := tests.GetTestCases(ctx, testSetID)
				require.NoError(t, err)
				require.Len(t, cases, 1)
				require.Equal(t, body, cases[0].HTTPResp.Body, testSetID)
			}
		})
	}
}
