package generic

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// BuildGenericMismatchReportForTest exposes buildGenericMismatchReport to
// package generic_test so tests can exercise real proxy.MockManager without
// creating an import cycle.
func BuildGenericMismatchReportForTest(ctx context.Context, reqBuffs [][]byte, mockDb integrations.MockMemDb, answered []*models.Mock) *models.MockMismatchReport {
	return buildGenericMismatchReport(ctx, reqBuffs, mockDb, answered)
}
