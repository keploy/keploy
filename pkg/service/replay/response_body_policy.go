package replay

import (
	"context"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
)

// ResponseBodyPolicy aliases pkg.ResponseBodyPolicy so optional TestHooks
// wrappers and HTTP simulation share one concrete type.
type ResponseBodyPolicy = pkg.ResponseBodyPolicy

// ResponseBodyPolicyHook is an optional extension to TestHooks that lets a
// hook wrapper declare full-body or >1 MiB streaming response-reader
// requirements for a test case.
type ResponseBodyPolicyHook interface {
	ResponseBodyPolicy(ctx context.Context, tc *models.TestCase) ResponseBodyPolicy
}
