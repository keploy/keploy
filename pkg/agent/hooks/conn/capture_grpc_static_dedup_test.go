package conn

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestCaptureGRPC_BufferOnFirstRequestMapsTest1AndPrunesDuplicate(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	mgr.StartRecordSession()
	mgr.SetBufferOnFirstRequest(true)
	mgr.SetCaptureIDs(true)

	outCh := make(chan *models.Mock, 32)
	mapCh := make(chan models.TestMockMapping, 32)
	mgr.SetOutputChannel(outCh)
	mgr.SetMappingChannel(context.Background(), mapCh)

	origHook := GRPCCaptureHook
	t.Cleanup(func() { GRPCCaptureHook = origHook })
	callCount := 0
	GRPCCaptureHook = func(_ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
		callCount++
		return callCount > 1, "grpc|/svc.Items/Get|0"
	}

	// Simulate callWindows.started having opened Test #1's window and signaled
	// first-request BEFORE Test #1's egress mock arrived.
	t0 := time.Now()
	win1 := mgr.OpenWindow(t0, nil)
	mgr.SetFirstRequestSignaled()
	grpcMock := &models.Mock{
		Name: "grpc-test1-egress",
		Kind: models.GRPC_EXPORT,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(5 * time.Millisecond),
			ResTimestampMock: t0.Add(10 * time.Millisecond),
		},
	}
	mgr.AddMock(grpcMock)

	stream1 := &pkg.HTTP2Stream{
		GRPCReq: &models.GrpcReq{
			Timestamp: t0,
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":path": "/svc.Items/Get"},
			},
		},
		GRPCResp: &models.GrpcResp{
			Timestamp: t0.Add(20 * time.Millisecond),
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":status": "200"},
			},
			Trailers: models.GrpcHeaders{
				OrdinaryHeaders: map[string]string{"grpc-status": "0"},
			},
		},
	}

	tcCh := make(chan *models.TestCase, 4)
	ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), win1)
	CaptureGRPC(ctx, zap.NewNop(), tcCh, stream1, 50051, false, true, models.IncomingOptions{})

	var tc1 *models.TestCase
	select {
	case tc1 = <-tcCh:
	case <-time.After(time.Second):
		t.Fatal("expected Test #1 gRPC test case on channel")
	}
	if tc1.CaptureID == "" {
		t.Fatal("expected non-empty CaptureID for non-sync buffering gRPC Test #1")
	}
	select {
	case m := <-mapCh:
		if m.TestName != tc1.CaptureID {
			t.Fatalf("mapping TestName = %q, want %q", m.TestName, tc1.CaptureID)
		}
		if len(m.MockIDs) != 1 || m.MockIDs[0] != grpcMock.Name {
			t.Fatalf("gRPC Test #1 mapping MockIDs = %v, want [%s]", m.MockIDs, grpcMock.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for gRPC Test #1 mapping")
	}

	// Duplicate gRPC Test #2 must NOT emit a test case and must resolve keep=false.
	t2 := t0.Add(100 * time.Millisecond)
	win2 := mgr.OpenWindow(t2, nil)
	stream2 := &pkg.HTTP2Stream{
		GRPCReq: &models.GrpcReq{
			Timestamp: t2,
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":path": "/svc.Items/Get"},
			},
		},
		GRPCResp: &models.GrpcResp{
			Timestamp: t2.Add(20 * time.Millisecond),
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":status": "200"},
			},
			Trailers: models.GrpcHeaders{
				OrdinaryHeaders: map[string]string{"grpc-status": "0"},
			},
		},
	}
	ctx2 := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), win2)
	CaptureGRPC(ctx2, zap.NewNop(), tcCh, stream2, 50051, false, true, models.IncomingOptions{})
	select {
	case dup := <-tcCh:
		t.Fatalf("duplicate gRPC call should not emit test case, got %+v", dup)
	default:
	}
}
