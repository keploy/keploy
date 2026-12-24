package generic

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// FuzzyMatchForTest exposes fuzzyMatch to package generic_test so tests can
// exercise real proxy.MockManager (avoiding an import cycle in package generic).
func FuzzyMatchForTest(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb) (bool, []models.Payload, error) {
	return fuzzyMatch(ctx, logger, reqBuff, mockDb)
}

// OutsideCacheBuildsForTest returns the number of outside-pool index builds
// performed for db so tests can assert revision-keyed caching.
func OutsideCacheBuildsForTest(db integrations.MockMemDb) int64 {
	return genericOutsideCacheBuilds(db)
}

// OutsideCacheRetainedForTest returns the number of retained cache entries
// (snapshots + used/deleted/promoted markers) held in the per-set outside
// cache so tests can verify WhenRestaged drops the cache on restage and Close.
func OutsideCacheRetainedForTest(db integrations.MockMemDb) int {
	return genericOutsideCacheRetained(db)
}
