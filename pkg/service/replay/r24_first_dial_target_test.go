package replay

import (
	"context"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type r24ReachableInstrumentation struct {
	*publishingInstrumentation
	unreachablePort uint16
}

func (r *r24ReachableInstrumentation) UnreachableAppPort(_ context.Context, _ string, port, appPort uint16) string {
	if port == r.unreachablePort || appPort == r.unreachablePort {
		return "port is not published by the app container"
	}
	return ""
}

// TestR24_AppReadySkipsUnreachableUnpublishedPort verifies that proven
// readiness's firstDialTarget skips a test case targeting an unreachable
// unpublished container port (just like probeTargetForSet does) and waits on
// the next test's reachable published port instead of timing out.
func TestR24_AppReadySkipsUnreachableUnpublishedPort(t *testing.T) {
	app := newPublishedApp(t)
	unpublishedPort := portOfAddr(t, testnet.RefusedAddr(t, "tcp"))
	unpublishedTC := &models.TestCase{
		Name:    "test-0-unpublished",
		Kind:    models.HTTP,
		AppPort: unpublishedPort,
		HTTPReq: models.HTTPReq{
			Method: "GET",
			URL:    "http://localhost:" + strconv.Itoa(int(unpublishedPort)) + "/health",
		},
	}

	inst := &r24ReachableInstrumentation{
		publishingInstrumentation: app.instrumentation(),
		unreachablePort:           unpublishedPort,
	}
	r := &Replayer{logger: zap.NewNop(), config: replayConfig(), instrumentation: inst}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ready, why := r.appReady(ctx, []*models.TestCase{unpublishedTC, app.httpTest()}, "test-set-0", true, false)
	if !ready {
		t.Fatalf("appReady did not skip unreachable unpublished port %d to dial published port %d (why=%q)", unpublishedPort, app.hostPort, why)
	}
	app.reachedSince(t, 0, "proven readiness gate")
}
