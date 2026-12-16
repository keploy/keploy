package replay

import (
	"fmt"
	"strings"

	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	"go.keploy.io/server/v3/pkg/models"
)

// learnGrpcNoise is the noise an auto-replay learns from a failed gRPC
// result (k8s-proxy's learner: grpc.NoiseFieldPaths, in the ordering the
// result was compared with), as the keys it stores, or why it learns none.
func learnGrpcNoise(res models.Result, _ *models.TestCase, ignoreOrdering bool) (keys []string, refused string) {
	paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(res, ignoreOrdering)
	if why != "" {
		return nil, why
	}
	if len(skipped) > 0 {
		parts := make([]string, 0, len(skipped))
		for _, k := range skipped {
			part := string(k.Reason) + " " + k.Path
			if k.Entry != "" {
				part += fmt.Sprintf(" (held by %s; replayed %q)", k.Entry, k.Replayed)
			}
			parts = append(parts, part)
		}
		return nil, strings.Join(parts, ", ")
	}
	for _, p := range paths {
		keys = append(keys, "body."+p)
	}
	return keys, ""
}
