package conn

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// grpcCall is a complete call on stream 1, its request at start and its
// answer at end.
func grpcCall(start, end time.Time) *pkg.HTTP2Stream {
	return &pkg.HTTP2Stream{ID: 1,
		GRPCReq:  &models.GrpcReq{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Echo/Ping"}}, Timestamp: start},
		GRPCResp: &models.GrpcResp{Timestamp: end}}
}

// perTestMock is a per-test egress mock requested at at.
func perTestMock(at time.Time) *models.Mock {
	return &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond)},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true}}
}

// heldGRPCManager is a manager past its start-up test cases that buffers (a
// synchronous recording after its first request), with an output and a
// mapping stream, a window opened a second ago, and a per-test mock of it
// held.
func heldGRPCManager(t *testing.T) (*syncMock.SyncMockManager, *syncMock.Window, chan *models.Mock, chan models.TestMockMapping, time.Time, *models.Mock) {
	t.Helper()
	mgr := syncMock.New(zap.NewNop())
	out := make(chan *models.Mock, 64)
	mgr.SetOutputChannel(out)
	maps := make(chan models.TestMockMapping, 16)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mgr.SetMappingChannel(ctx, maps)
	mgr.SetFirstRequestSignaled()
	start := time.Now().Add(-time.Second)
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		mgr.ResolveRange(start.Add(-time.Minute), start.Add(-time.Minute), "", true, false)
	}
	w := mgr.OpenWindow(start, nil)
	t.Cleanup(w.Close)
	mock := perTestMock(start.Add(time.Millisecond))
	mgr.AddMock(mock)
	return mgr, w, out, maps, start, mock
}

// mappedTo reports the mock ids mapped to name on maps, and whether mock
// went out on out.
func mappedTo(maps chan models.TestMockMapping, out chan *models.Mock, name string, mock *models.Mock) (ids []string, emitted bool) {
	for len(maps) > 0 {
		if mp := <-maps; mp.TestName == name {
			ids = append(ids, mp.MockIDs...)
		}
	}
	for len(out) > 0 {
		if <-out == mock {
			emitted = true
		}
	}
	return ids, emitted
}

// A kept call with --sync is handed on under a name of the manager's, and
// then its window's resolve takes what was held for it, maps it to that name
// and ends the window: no reaper can drop a mock of a call in flight, and none
// is lost while its test case waits for the queue.
func TestCaptureGRPCSynchronousRecordsAKeptCallAndEndsItsWindow(t *testing.T) {
	mgr, w, out, maps, start, mock := heldGRPCManager(t)
	tcChan := make(chan *models.TestCase, 1)
	ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w)
	CaptureGRPC(ctx, zap.NewNop(), tcChan, grpcCall(start, time.Now()), 50051, true, true, models.IncomingOptions{})
	var tc *models.TestCase
	select {
	case tc = <-tcChan:
	default:
		t.Fatal("the kept call was not handed on")
	}
	if !strings.HasPrefix(tc.Name, "test-") {
		t.Fatalf("the test case is named %q, not by the manager", tc.Name)
	}
	if n := mgr.OpenWindows(); n != 0 {
		t.Fatalf("%d windows open after the kept resolve: it did not end the call's", n)
	}
	ids, emitted := mappedTo(maps, out, tc.Name, mock)
	if !emitted || len(ids) != 1 {
		t.Fatalf("the call's held mock: emitted %v, mapped %v to %s; want it handed on as the call's", emitted, ids, tc.Name)
	}
}

// Without --sync a call that names its test case is handed on under that
// name, which the recorder saves it with (it maps none of the call's mocks: a
// classic capture without --sync resolves none). The name comes as a real gRPC
// client sends it, lowercase (keploy-test-name): grpc-go lowercases every
// metadata key, and HTTP/2 forbids an uppercase header name. Read as
// "Keploy-Test-Name" only, it was never found, and the call went on with no
// name.
func TestCaptureGRPCWithoutSyncNamesACallByItsLowercaseKeployTestName(t *testing.T) {
	mgr, w, _, _, start, _ := heldGRPCManager(t)
	tcChan := make(chan *models.TestCase, 1)
	call := grpcCall(start, time.Now())
	call.GRPCReq.Headers.OrdinaryHeaders = map[string]string{"content-type": "application/grpc", "keploy-test-name": "named-call"}
	ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w)
	CaptureGRPC(ctx, zap.NewNop(), tcChan, call, 50051, false, true, models.IncomingOptions{})
	var tc *models.TestCase
	select {
	case tc = <-tcChan:
	default:
		t.Fatal("the kept call was not handed on")
	}
	if tc.Name != "named-call" {
		t.Fatalf("the test case is named %q: want the name its call gave (keploy-test-name)", tc.Name)
	}
}

// A call with --sync whose window the manager gave up while it was in flight
// is left out, counted, and nothing is resolved to it.
func TestCaptureGRPCSynchronousLeavesOutAGivenUpCall(t *testing.T) {
	mgr, w := givenUpWindow(t)
	defer w.Close()
	tcChan := make(chan *models.TestCase, 1)
	ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w)
	CaptureGRPC(ctx, zap.NewNop(), tcChan, grpcCall(w.Start(), time.Now()), 50051, true, false, models.IncomingOptions{})
	select {
	case tc := <-tcChan:
		t.Fatalf("%s was recorded though its call's window was given up", tc.Name)
	default:
	}
	if got := mgr.KeptRequestsLeftOut(); got != 1 {
		t.Fatalf("left out %d calls, want the given-up one counted", got)
	}
}

// A call with --sync whose window is given up while its test case waits for
// the recording's queue went out without mocks it may own: it is revoked.
func TestCaptureGRPCSynchronousRevokesATestCaseWhoseWindowWasGivenUpWhileItWaitedForTheQueue(t *testing.T) {
	mgr := syncMock.New(zap.NewNop())
	out := make(chan *models.Mock, 64)
	mgr.SetOutputChannel(out)
	mgr.SetRevokeCapable(true)
	mgr.SetFirstRequestSignaled()
	start := time.Now().Add(-time.Minute)
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		mgr.ResolveRange(start.Add(-time.Second), start.Add(-time.Second), "", true, false)
	}
	w := mgr.OpenWindow(start, nil)
	defer w.Close()
	body := strings.Repeat("b", int(syncMock.MaxHeldBytes/16))
	for i := 0; i <= 16; i++ {
		mgr.AddMock(&models.Mock{Kind: models.HTTP,
			Spec:         models.MockSpec{ReqTimestampMock: start.Add(time.Duration(i) * time.Microsecond), HTTPResp: &models.HTTPResp{Body: body}},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true}})
	}
	tcChan := make(chan *models.TestCase, 1)
	tcChan <- &models.TestCase{Name: "earlier"}
	ctx := &handOnSeen{Context: syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), seen: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		CaptureGRPC(ctx, zap.NewNop(), tcChan, grpcCall(start, time.Now()), 50051, true, false, models.IncomingOptions{})
	}()
	<-ctx.seen
	n := time.Now()
	mgr.ResolveRange(n, n, "", true, false) // past the stale horizon: held, over the budget
	<-tcChan
	tc := <-tcChan
	<-done
	if !mgr.WasMockDroppedForTC(tc.Name) {
		t.Fatalf("%s went out after its window was given up and is not left out", tc.Name)
	}
	mgr.FlushOwnedWindows()
	revoked := false
	for len(out) > 0 {
		if m := <-out; m.Kind == models.RevokedTests {
			revoked = revoked || strings.Contains(m.Spec.Metadata["revoked_tests"], tc.Name)
		}
	}
	if !revoked {
		t.Fatalf("no revoke of %s reached the mock stream", tc.Name)
	}
}

// A call with --sync whose test case its ingress's stop beats to the queue
// resolves nothing: its mocks are no test case's the recording gets.
func TestCaptureGRPCSynchronousResolvesNothingToATestCaseItCouldNotHandOn(t *testing.T) {
	mgr, w, out, maps, start, mock := heldGRPCManager(t)
	ingress, stop := context.WithCancel(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w))
	stop()
	CaptureGRPC(ingress, zap.NewNop(), make(chan *models.TestCase), grpcCall(start, time.Now()), 50051, true, true, models.IncomingOptions{})
	if ids, emitted := mappedTo(maps, out, "test-1", mock); emitted || len(ids) > 0 {
		t.Fatalf("a call never handed on had its mock emitted (%v) or mapped (%v)", emitted, ids)
	}
}

// A duplicate ends its own window before its prune, and is not handed on.
func TestCaptureGRPCSynchronousDuplicateEndsItsWindowBeforeItsPrune(t *testing.T) {
	mgr, w, out, maps, start, mock := heldGRPCManager(t)
	prev := GRPCCaptureHook
	GRPCCaptureHook = func(*models.GrpcReq, *models.GrpcResp) (bool, string) { return true, "" }
	defer func() { GRPCCaptureHook = prev }()
	tcChan := make(chan *models.TestCase, 1)
	ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w)
	CaptureGRPC(ctx, zap.NewNop(), tcChan, grpcCall(start, time.Now()), 50051, true, true, models.IncomingOptions{})
	if len(tcChan) > 0 {
		t.Fatal("a duplicate was handed on")
	}
	if n := mgr.OpenWindows(); n != 0 {
		t.Fatalf("%d windows open after a duplicate's capture: it did not end its own", n)
	}
	if ids, emitted := mappedTo(maps, out, "test-1", mock); emitted || len(ids) > 0 {
		t.Fatalf("a duplicate's mock was handed on (%v) or mapped (%v)", emitted, ids)
	}
}

// Without --sync a duplicate prunes nothing: a mock it made stays buffered
// for whichever resolve takes it.
func TestCaptureGRPCWithoutSyncDuplicatePrunesNothing(t *testing.T) {
	mgr, w, out, maps, start, mock := heldGRPCManager(t)
	prev := GRPCCaptureHook
	GRPCCaptureHook = func(*models.GrpcReq, *models.GrpcResp) (bool, string) { return true, "" }
	defer func() { GRPCCaptureHook = prev }()
	end := time.Now()
	CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), zap.NewNop(), make(chan *models.TestCase, 1), grpcCall(start, end), 50051, false, true, models.IncomingOptions{})
	mgr.ResolveRange(start, end, "test-next", true, true)
	if ids, emitted := mappedTo(maps, out, "test-next", mock); !emitted || len(ids) != 1 {
		t.Fatalf("after a duplicate without --sync, the mock in its span: emitted %v, mapped %v; want it left for the next resolve", emitted, ids)
	}
}

// A call over the size cap is not recorded, and nothing is resolved to it.
func TestCaptureGRPCSynchronousResolvesNothingToACallOverTheSizeCap(t *testing.T) {
	mgr, w, out, maps, start, mock := heldGRPCManager(t)
	call := grpcCall(start, time.Now())
	call.GRPCReq.Body.DecodedData = strings.Repeat("x", MaxTestCaseSize+1)
	tcChan := make(chan *models.TestCase, 1)
	CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), zap.NewNop(), tcChan, call, 50051, true, true, models.IncomingOptions{})
	if len(tcChan) > 0 {
		t.Fatal("a call over the size cap was handed on")
	}
	if ids, emitted := mappedTo(maps, out, "test-1", mock); emitted || len(ids) > 0 {
		t.Fatalf("a call never recorded had its mock emitted (%v) or mapped (%v)", emitted, ids)
	}
}

// A gRPC call whose request headers, response headers, or response trailers
// exceed MaxTestCaseSize (for example a hostile repeated-header burst) is
// dropped before recording, just like an oversized body.
func TestCaptureGRPC_DropsOversizedHeaders(t *testing.T) {
	cases := []struct {
		name  string
		apply func(call *pkg.HTTP2Stream)
	}{
		{
			name: "request_headers",
			apply: func(call *pkg.HTTP2Stream) {
				call.GRPCReq.Headers.OrdinaryHeaders = map[string]string{
					"x-repeat-bin": strings.Repeat("A", MaxTestCaseSize+1),
				}
			},
		},
		{
			name: "response_headers",
			apply: func(call *pkg.HTTP2Stream) {
				call.GRPCResp.Headers.OrdinaryHeaders = map[string]string{
					"x-resp-header": strings.Repeat("B", MaxTestCaseSize+1),
				}
			},
		},
		{
			name: "response_trailers",
			apply: func(call *pkg.HTTP2Stream) {
				call.GRPCResp.Trailers.OrdinaryHeaders = map[string]string{
					"x-resp-trailer": strings.Repeat("C", MaxTestCaseSize+1),
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr, w, out, maps, start, mock := heldGRPCManager(t)
			call := grpcCall(start, time.Now())
			tc.apply(call)
			tcChan := make(chan *models.TestCase, 1)
			CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), zap.NewNop(), tcChan, call, 50051, true, true, models.IncomingOptions{})
			if len(tcChan) > 0 {
				t.Fatalf("a gRPC call with oversized %s was recorded", tc.name)
			}
			if mgr.OverSizeLimitCount() != 1 {
				t.Fatalf("OverSizeLimitCount() = %d, want 1", mgr.OverSizeLimitCount())
			}
			if ids, emitted := mappedTo(maps, out, "test-1", mock); emitted || len(ids) > 0 {
				t.Fatalf("a call dropped for oversized %s had its mock emitted (%v) or mapped (%v)", tc.name, emitted, ids)
			}
		})
	}
}

// A Trailers-Only gRPC response duplicates its single header block into both
// GRPCResp.Headers and GRPCResp.Trailers; CaptureGRPC counts that block once so
// a 3 MB Trailers-Only response is recorded while a >5 MB one is dropped.
func TestCaptureGRPC_TrailersOnlyCountedOnce(t *testing.T) {
	t.Run("under_limit_recorded", func(t *testing.T) {
		mgr, w, _, _, start, _ := heldGRPCManager(t)
		call := grpcCall(start, time.Now())
		big := strings.Repeat("t", 3*1024*1024)
		pseudo := map[string]string{":status": "200"}
		ordinary := map[string]string{"grpc-status": "3", "x-detail": big}
		call.GRPCResp.Headers = models.GrpcHeaders{
			PseudoHeaders:   map[string]string{":status": pseudo[":status"]},
			OrdinaryHeaders: map[string]string{"grpc-status": ordinary["grpc-status"], "x-detail": big},
		}
		call.GRPCResp.Trailers = models.GrpcHeaders{
			PseudoHeaders:   map[string]string{":status": pseudo[":status"]},
			OrdinaryHeaders: map[string]string{"grpc-status": ordinary["grpc-status"], "x-detail": big},
		}
		tcChan := make(chan *models.TestCase, 1)
		CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), zap.NewNop(), tcChan, call, 50051, false, false, models.IncomingOptions{})
		if len(tcChan) != 1 {
			t.Fatalf("3 MB Trailers-Only response recorded %d test cases, want 1", len(tcChan))
		}
		if mgr.OverSizeLimitCount() != 0 {
			t.Fatalf("OverSizeLimitCount() = %d, want 0", mgr.OverSizeLimitCount())
		}
	})

	t.Run("over_limit_dropped", func(t *testing.T) {
		mgr, w, _, _, start, _ := heldGRPCManager(t)
		call := grpcCall(start, time.Now())
		huge := strings.Repeat("t", MaxTestCaseSize+1)
		call.GRPCResp.Headers = models.GrpcHeaders{
			PseudoHeaders:   map[string]string{":status": "200"},
			OrdinaryHeaders: map[string]string{"grpc-status": "3", "x-detail": huge},
		}
		call.GRPCResp.Trailers = models.GrpcHeaders{
			PseudoHeaders:   map[string]string{":status": "200"},
			OrdinaryHeaders: map[string]string{"grpc-status": "3", "x-detail": huge},
		}
		tcChan := make(chan *models.TestCase, 1)
		CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), zap.NewNop(), tcChan, call, 50051, false, false, models.IncomingOptions{})
		if len(tcChan) != 0 {
			t.Fatalf(">5 MB Trailers-Only response recorded %d test cases, want 0", len(tcChan))
		}
		if mgr.OverSizeLimitCount() != 1 {
			t.Fatalf("OverSizeLimitCount() = %d, want 1", mgr.OverSizeLimitCount())
		}
	})
}

// A gRPC call dropped for exceeding MaxTestCaseSize (in either headers or
// message body) must be rejected before GRPCCaptureHook (static dedup) runs,
// so a subsequent normal call of the same method and shape is still recorded.
func TestCaptureGRPC_OversizedCallIsNotLearnedByDedup(t *testing.T) {
	prev := GRPCCaptureHook
	defer func() { GRPCCaptureHook = prev }()

	for _, over := range []string{"headers", "body"} {
		for _, synchronous := range []bool{false, true} {
			mode := "async"
			if synchronous {
				mode = "sync"
			}
			t.Run(over+"/"+mode, func(t *testing.T) {
				seen := map[string]bool{}
				asked := 0
				GRPCCaptureHook = func(req *models.GrpcReq, _ *models.GrpcResp) (bool, string) {
					asked++
					k := req.Headers.PseudoHeaders[":path"]
					dup := seen[k]
					seen[k] = true
					return dup, k
				}

				mgr := syncMock.New(zap.NewNop())
				ch := make(chan *models.TestCase, 4)
				ctx := syncMock.NewContext(context.Background(), mgr)

				big := grpcCall(time.Now().Add(-time.Second), time.Now())
				if over == "headers" {
					big.GRPCReq.Headers.OrdinaryHeaders = map[string]string{
						"x-oversized": strings.Repeat("v", MaxTestCaseSize+1),
					}
				} else {
					big.GRPCResp.Body.DecodedData = strings.Repeat("v", MaxTestCaseSize+1)
				}

				CaptureGRPC(ctx, zap.NewNop(), ch, big, 50051, synchronous, false, models.IncomingOptions{})
				if len(ch) != 0 {
					t.Fatal("oversized call was recorded, want dropped")
				}
				if asked != 0 {
					t.Fatalf("GRPCCaptureHook called %d time(s) for oversized call, want 0", asked)
				}
				if mgr.OverSizeLimitCount() != 1 {
					t.Fatalf("OverSizeLimitCount() = %d, want 1", mgr.OverSizeLimitCount())
				}

				// The next normal call of the same shape must be recorded.
				CaptureGRPC(ctx, zap.NewNop(), ch, grpcCall(time.Now().Add(-time.Millisecond), time.Now()), 50051, synchronous, false, models.IncomingOptions{})
				if len(ch) != 1 {
					t.Fatalf("normal call after oversized drop recorded %d test cases, want 1", len(ch))
				}
				if asked != 1 {
					t.Fatalf("GRPCCaptureHook called %d time(s) after first normal call, want 1", asked)
				}

				// A second identical normal call must be deduplicated, proving the hook is active.
				CaptureGRPC(ctx, zap.NewNop(), ch, grpcCall(time.Now().Add(-time.Millisecond), time.Now()), 50051, synchronous, false, models.IncomingOptions{})
				if len(ch) != 1 {
					t.Fatalf("duplicate normal call recorded %d total test cases, want 1", len(ch))
				}
			})
		}
	}
}

// Without --sync a call in flight across its recording's stop is left out;
// one whose window the hold's budget gave up is still recorded (nothing was
// to be resolved to it), and a handed-on call's span is noted under the
// proven switch, but only once it is handed on.
func TestCaptureGRPCWithoutSyncDecidesItsWindow(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mgr := syncMock.New(zap.NewNop())
	mgr.SetOutputChannel(make(chan *models.Mock, 16))
	reqAt := time.Now().Add(-time.Minute)
	w := mgr.OpenWindow(reqAt, nil)
	defer w.Close()
	mgr.NoteStop(time.Now())
	mgr.EndStoppedRecording()
	tcChan := make(chan *models.TestCase, 1)
	CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w), zap.NewNop(), tcChan, grpcCall(reqAt, time.Now()), 50051, false, false, models.IncomingOptions{})
	if len(tcChan) > 0 {
		t.Fatal("a call in flight across its recording's stop was recorded")
	}

	_, budget := givenUpWindow(t)
	defer budget.Close()
	CaptureGRPC(syncMock.WithWindow(context.Background(), budget), zap.NewNop(), tcChan, grpcCall(reqAt, time.Now()), 50051, false, false, models.IncomingOptions{})
	if len(tcChan) != 1 {
		t.Fatal("without --sync a call the hold's budget gave up is no longer recorded")
	}
	if tc := <-tcChan; tc.Name != "" {
		t.Fatalf("without --sync the call's test case is named %q by the manager; the recorder names it", tc.Name)
	}

	fresh := syncMock.New(zap.NewNop())
	start := time.Now().Add(-time.Second)
	end := start.Add(10 * time.Millisecond)
	notOn := fresh.OpenWindow(start, nil)
	ingress, stop := context.WithCancel(syncMock.WithWindow(syncMock.NewContext(context.Background(), fresh), notOn))
	stop()
	CaptureGRPC(ingress, zap.NewNop(), make(chan *models.TestCase), grpcCall(start, end), 50051, false, false, models.IncomingOptions{})
	notOn.Close()
	if span, ok := fresh.TestSpanAt(start.Add(time.Millisecond)); ok {
		t.Fatalf("a call never handed on noted a test span %v", span)
	}
	on := fresh.OpenWindow(start, nil)
	CaptureGRPC(syncMock.WithWindow(syncMock.NewContext(context.Background(), fresh), on), zap.NewNop(), tcChan, grpcCall(start, end), 50051, false, false, models.IncomingOptions{})
	on.Close()
	if span, ok := fresh.TestSpanAt(start.Add(time.Millisecond)); !ok || !span.End.Equal(end) {
		t.Fatalf("a handed-on call's span: %v %v, want it noted to %v", span, ok, end)
	}
}

// With --sync a call the recording's ingress filters exclude takes no name of
// the manager's (test-N), as a filtered HTTP request takes none: the next
// kept call is named as it would be with no filtered call before it.
func TestCaptureGRPCSynchronousFilteredCallTakesNoName(t *testing.T) {
	opts := models.IncomingOptions{Filters: []models.Filter{
		{Headers: map[string]string{"User-Agent": `^kube-probe/`}, FilterPolicy: "exclude"},
	}}
	keptName := func(filteredFirst bool) string {
		t.Helper()
		mgr, w, _, _, start, _ := heldGRPCManager(t)
		ctx := syncMock.WithWindow(syncMock.NewContext(context.Background(), mgr), w)
		if filteredFirst {
			probe := grpcCall(start, time.Now())
			probe.GRPCReq.Headers.PseudoHeaders[":path"] = "/grpc.health.v1.Health/Check"
			probe.GRPCReq.Headers.OrdinaryHeaders = map[string]string{"user-agent": "kube-probe/1.31 grpc-go/1.65.0"}
			none := make(chan *models.TestCase, 1)
			CaptureGRPC(ctx, zap.NewNop(), none, probe, 50051, true, true, opts)
			if len(none) != 0 {
				t.Fatal("the filtered probe was handed on")
			}
		}
		tcChan := make(chan *models.TestCase, 1)
		CaptureGRPC(ctx, zap.NewNop(), tcChan, grpcCall(start, time.Now()), 50051, true, true, opts)
		select {
		case tc := <-tcChan:
			return tc.Name
		default:
			t.Fatal("the kept call was not handed on")
			return ""
		}
	}
	if alone, after := keptName(false), keptName(true); alone != after {
		t.Fatalf("the kept call is named %q after a filtered call, %q without one: the filtered call took a name", after, alone)
	}
}
