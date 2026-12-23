package conn

import (
	"context"
	"fmt"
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

	// Verify duplicate did not burn captureSeq: next kept call gets seq 2, not 3.
	t3 := t0.Add(200 * time.Millisecond)
	win3 := mgr.OpenWindow(t3, nil)
	origHook2 := GRPCCaptureHook
	GRPCCaptureHook = func(_ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
		return false, "grpc|/svc.Items/Create|0"
	}
	stream3 := &pkg.HTTP2Stream{
		GRPCReq: &models.GrpcReq{
			Timestamp: t3,
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":path": "/svc.Items/Create"},
			},
		},
		GRPCResp: &models.GrpcResp{
			Timestamp: t3.Add(20 * time.Millisecond),
			Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}},
			Trailers:  models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		},
	}
	CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), win3), zap.NewNop(), tcCh, stream3, 50051, false, true, models.IncomingOptions{})
	GRPCCaptureHook = origHook2
	select {
	case tc3 := <-tcCh:
		if tc3.CaptureID == "" || tc3.CaptureID == tc1.CaptureID {
			t.Fatalf("unexpected tc3 CaptureID=%q (tc1=%q)", tc3.CaptureID, tc1.CaptureID)
		}
		if tc3.CaptureID[len(tc3.CaptureID)-2:] != "-2" {
			t.Fatalf("duplicate burned captureSeq: tc3.CaptureID = %q, want suffix -2", tc3.CaptureID)
		}
	case <-time.After(time.Second):
		t.Fatal("expected Test #3 gRPC test case on channel")
	}
}

func TestCaptureGRPC_SetCaptureIDsFalseDoesNotEmitEmptyMappingAndUsesCtxHook(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	mgr.StartRecordSession()
	mgr.SetBufferOnFirstRequest(true)
	mgr.SetCaptureIDs(false)

	outCh := make(chan *models.Mock, 32)
	mapCh := make(chan models.TestMockMapping, 32)
	mgr.SetOutputChannel(outCh)
	mgr.SetMappingChannel(context.Background(), mapCh)

	origCtxHook := GRPCCaptureHookWithContext
	t.Cleanup(func() { GRPCCaptureHookWithContext = origCtxHook })
	var sawCtxHook bool
	GRPCCaptureHookWithContext = func(_ context.Context, _ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
		sawCtxHook = true
		return false, "grpc|/svc.Items/Ctx|0"
	}

	t0 := time.Now()
	win1 := mgr.OpenWindow(t0, nil)
	mgr.SetFirstRequestSignaled()
	grpcMock := &models.Mock{
		Name: "grpc-no-capid-egress",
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
			Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Items/Ctx"}},
		},
		GRPCResp: &models.GrpcResp{
			Timestamp: t0.Add(20 * time.Millisecond),
			Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}},
			Trailers:  models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
		},
	}
	tcCh := make(chan *models.TestCase, 4)
	ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), win1)
	CaptureGRPC(ctx, zap.NewNop(), tcCh, stream1, 50051, false, true, models.IncomingOptions{})

	if !sawCtxHook {
		t.Fatal("expected GRPCCaptureHookWithContext to be called")
	}
	select {
	case tc := <-tcCh:
		if tc.CaptureID != "" {
			t.Fatalf("expected empty CaptureID when SetCaptureIDs(false), got %q", tc.CaptureID)
		}
	case <-time.After(time.Second):
		t.Fatal("expected test case on tcCh")
	}
	select {
	case got := <-outCh:
		if got.Name != grpcMock.Name {
			t.Fatalf("outCh mock = %q, want %q", got.Name, grpcMock.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("expected egress mock on outCh")
	}
	select {
	case m := <-mapCh:
		t.Fatalf("SetCaptureIDs(false) must not emit empty-TestName mapping, got %+v", m)
	case <-time.After(50 * time.Millisecond):
	}

	// B2 revoke fallback when SetCaptureIDs(false) and window is given up
	// while HandOn waits on the recording queue: CaptureGRPC must revoke by
	// models.RevokeNameByRequest(reqTime), never no-op RevokeTestCase("").
	t.Run("window_giveup_revokes_by_request_time_when_capture_ids_false", func(t *testing.T) {
		mgr2 := syncMock.New(zap.NewNop())
		mgr2.StartRecordSession()
		mgr2.SetBufferOnFirstRequest(true)
		mgr2.SetCaptureIDs(false)
		mgr2.SetRevokeByRequest(true)
		outCh2 := make(chan *models.Mock, 8)
		mgr2.SetOutputChannel(outCh2)

		// Use a timestamp past StaleHorizon and advance past the startup mock
		// window so the per-test mock is moved into m.held under winGivenUp;
		// SetMemoryPressure(true) then gives up open windows at or before it.
		t1 := time.Now().Add(-20 * time.Second)
		mgr2.SetFirstRequestSignaled()
		for j := 0; j < models.StartupMockTestCaseWindow+1; j++ {
			ts := t1.Add(-5*time.Second + time.Duration(j)*time.Millisecond)
			mgr2.ResolveRange(ts, ts.Add(time.Millisecond), fmt.Sprintf("boot-%d", j), true, false)
		}
		winGivenUp := mgr2.OpenWindow(t1, nil)
		mgr2.AddMock(&models.Mock{
			Name: "grpc-held-before-giveup",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: t1.Add(5 * time.Millisecond),
				ResTimestampMock: t1.Add(10 * time.Millisecond),
			},
		})
		mgr2.ResolveRange(t1.Add(-time.Second), t1.Add(-999*time.Millisecond), "", false, false)

		stream2 := &pkg.HTTP2Stream{
			GRPCReq: &models.GrpcReq{
				Timestamp: t1,
				Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Items/GivenUp"}},
			},
			GRPCResp: &models.GrpcResp{
				Timestamp: t1.Add(15 * time.Millisecond),
				Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":status": "200"}},
				Trailers:  models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
			},
		}
		hookEntered := make(chan struct{})
		prevHook := GRPCCaptureHookWithContext
		t.Cleanup(func() { GRPCCaptureHookWithContext = prevHook })
		GRPCCaptureHookWithContext = func(_ context.Context, _ *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
			close(hookEntered)
			return false, "grpc|/svc.Items/GivenUp|0"
		}
		// Unbuffered channel pauses CaptureGRPC inside HandOn after win.LeftOut()
		// returned false, so SetMemoryPressure(true) gives up the open window
		// before ResolveKeptIfOpen runs.
		tcCh2 := make(chan *models.TestCase)
		done := make(chan struct{})
		ctx2 := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr2), winGivenUp)
		go func() {
			defer close(done)
			CaptureGRPC(ctx2, zap.NewNop(), tcCh2, stream2, 50051, false, true, models.IncomingOptions{})
		}()

		select {
		case <-hookEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CaptureGRPC hook")
		}
		// Allow CaptureGRPC to cross win.LeftOut() and park on tcCh2 send, then
		// trigger window give-up via memory pressure before unblocking HandOn.
		time.Sleep(25 * time.Millisecond)
		mgr2.SetMemoryPressure(true)
		select {
		case <-tcCh2:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CaptureGRPC HandOn")
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CaptureGRPC to finish")
		}

		wantRevokeKey := models.RevokeNameByRequest(t1)
		if !mgr2.WasMockDroppedForTC(wantRevokeKey) {
			t.Fatalf("expected WasMockDroppedForTC(%q)=true after window give-up with SetCaptureIDs(false)", wantRevokeKey)
		}
	})
}
