package http

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

func strictPickMaskedIncomingPathToken(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	restN strictNoise,
) (*models.Mock, bool, bool, error) {
	return nil, false, false, nil
}

func isSingleUseOwnClaim(ctx context.Context) bool {
	return false
}

func (h *HTTP) strictClaimMaskedIncomingPathToken(
	ctx context.Context,
	input *req,
	live destination,
	picked *models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) (served *models.Mock, retry bool, err error) {
	return nil, false, nil
}
