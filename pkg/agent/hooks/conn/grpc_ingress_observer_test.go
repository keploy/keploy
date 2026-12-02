package conn

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeGRPCStream(path string, reqTime, respTime time.Time, reqBodyLen int, pausedAtReq bool) *pkg.HTTP2Stream {
	return &pkg.HTTP2Stream{
		RequestPaused: pausedAtReq,
		GRPCReq: &models.GrpcReq{
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":path": path},
			},
			Body: models.GrpcLengthPrefixedMessage{
				DecodedData: strings.Repeat("a", reqBodyLen),
			},
			Timestamp: reqTime,
		},
		GRPCResp: &models.GrpcResp{
			Headers: models.GrpcHeaders{
				PseudoHeaders: map[string]string{":status": "200"},
			},
			Timestamp: respTime,
		},
	}
}

// TestCaptureGRPC_IngressStatsObserverCountsPauseInvertedAndOversizeDrops
// verifies that non-filtered gRPC calls dropped before GRPCCaptureHook (memory
// guard pause, RequestPaused, or inverted capture windows) and post-hook
// over-size drops are counted via IngressStatsObserver without double-counting
// normal calls or counting filtered probes / ended recordings.
func TestCaptureGRPC_IngressStatsObserverCountsPauseInvertedAndOversizeDrops(t *testing.T) {
	origHook := GRPCCaptureHook
	origObs := IngressStatsObserver
	t.Cleanup(func() {
		GRPCCaptureHook = origHook
		IngressStatsObserver = origObs
	})

	var seen, dropped, hookCalls int
	IngressStatsObserver = func(s, d bool) {
		if s {
			seen++
		}
		if d {
			dropped++
		}
	}
	GRPCCaptureHook = func(*models.GrpcReq, *models.GrpcResp) (bool, string) {
		hookCalls++
		seen++
		return false, ""
	}

	mgr := syncMock.New(zap.NewNop())
	ctx := syncMock.NewContext(context.Background(), mgr)
	tcCh := make(chan *models.TestCase, 8)
	now := time.Now()
	opts := models.IncomingOptions{
		Filters: []models.Filter{{
			BypassRule: models.BypassRule{Path: "/grpc.health.v1.Health/Check"},
		}},
	}

	// 1. Active memory-guard pause drops a non-filtered gRPC call before
	// GRPCCaptureHook and counts both seen and dropped.
	restore := memoryguard.SetRecordingPausedForTest(true)
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/Create", now, now.Add(time.Millisecond), 16, false), 50051, false, false, opts)
	restore()
	if seen != 1 || dropped != 1 || hookCalls != 0 {
		t.Fatalf("active pause drop: got seen=%d dropped=%d hookCalls=%d, want 1/1/0", seen, dropped, hookCalls)
	}

	// 2. RequestPaused=true (pause active when request was read, ended before
	// response) also counts both seen and dropped.
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/Get", now, now.Add(time.Millisecond), 16, true), 50051, false, false, opts)
	if seen != 2 || dropped != 2 || hookCalls != 0 {
		t.Fatalf("RequestPaused drop: got seen=%d dropped=%d hookCalls=%d, want 2/2/0", seen, dropped, hookCalls)
	}

	// 3. Filtered gRPC health probe during memory pause must NOT increment
	// seen or dropped.
	restore = memoryguard.SetRecordingPausedForTest(true)
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/grpc.health.v1.Health/Check", now, now.Add(time.Millisecond), 8, false), 50051, false, false, opts)
	restore()
	if seen != 2 || dropped != 2 || hookCalls != 0 {
		t.Fatalf("filtered probe during pause: got seen=%d dropped=%d hookCalls=%d, want 2/2/0", seen, dropped, hookCalls)
	}

	// 4. Inverted capture window (resp < req) drops before GRPCCaptureHook and
	// counts both seen and dropped.
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/Inverted", now.Add(time.Second), now, 16, false), 50051, false, false, opts)
	if seen != 3 || dropped != 3 || hookCalls != 0 {
		t.Fatalf("inverted window drop: got seen=%d dropped=%d hookCalls=%d, want 3/3/0", seen, dropped, hookCalls)
	}

	// 5. Normal non-filtered gRPC call with GRPCCaptureHook wired counts seen
	// once (via hook, no double count) and dropped=0.
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/List", now, now.Add(time.Millisecond), 16, false), 50051, false, false, opts)
	if seen != 4 || dropped != 3 || hookCalls != 1 {
		t.Fatalf("normal call with hook: got seen=%d dropped=%d hookCalls=%d, want 4/3/1", seen, dropped, hookCalls)
	}

	// 6. Over-size gRPC call counts seen once (hook) and dropped once (observer).
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/Huge", now, now.Add(time.Millisecond), MaxTestCaseSize+1, false), 50051, false, false, opts)
	if seen != 5 || dropped != 4 || hookCalls != 2 {
		t.Fatalf("over-size call: got seen=%d dropped=%d hookCalls=%d, want 5/4/2", seen, dropped, hookCalls)
	}

	// 7. Normal non-filtered gRPC call with GRPCCaptureHook == nil still counts
	// seen via IngressStatsObserver.
	GRPCCaptureHook = nil
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/NoHook", now, now.Add(time.Millisecond), 16, false), 50051, false, false, opts)
	if seen != 6 || dropped != 4 {
		t.Fatalf("normal call without hook: got seen=%d dropped=%d, want 6/4", seen, dropped)
	}

	// 8. Ended recording during memory pause must NOT count seen or dropped.
	mgr.EndRecording()
	restore = memoryguard.SetRecordingPausedForTest(true)
	CaptureGRPC(ctx, zap.NewNop(), tcCh, makeGRPCStream("/orders.Service/AfterStop", now, now.Add(time.Millisecond), 16, false), 50051, false, false, opts)
	restore()
	if seen != 6 || dropped != 4 {
		t.Fatalf("ended recording during pause: got seen=%d dropped=%d, want 6/4", seen, dropped)
	}
}
