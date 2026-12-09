package pkg

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

func TestSimulateHTTP_OnGotConnRunsBeforeServerSeesRequest(t *testing.T) {
	var gotConnCalls atomic.Int32
	var gotConnRanBeforeHandler atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotConnCalls.Load() > 0 {
			gotConnRanBeforeHandler.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tc := &models.TestCase{
		Name: "tc-gotconn",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        srv.URL + "/check",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Timestamp:  time.Now(),
		},
	}

	resp, err := SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		OnGotConn: func(_ context.Context) {
			gotConnCalls.Add(1)
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), gotConnCalls.Load(), "OnGotConn must fire once on the request's connection")
	require.True(t, gotConnRanBeforeHandler.Load(), "OnGotConn must run before the server handler receives the request")
}

func TestSimulateHTTPStreaming_OnGotConnRunsBeforeServerSeesRequest(t *testing.T) {
	var gotConnCalls atomic.Int32
	var gotConnRanBeforeHandler atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotConnCalls.Load() > 0 {
			gotConnRanBeforeHandler.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: hi\n\n"))
	}))
	defer srv.Close()

	tc := &models.TestCase{
		Name: "tc-gotconn-stream",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        srv.URL + "/events",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Timestamp:  time.Now(),
		},
		HTTPResp: models.HTTPResp{
			Header: map[string]string{"Content-Type": "text/event-stream"},
		},
	}

	resp, err := SimulateHTTPStreaming(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		OnGotConn: func(_ context.Context) {
			gotConnCalls.Add(1)
		},
	})
	require.NoError(t, err)
	require.NoError(t, resp.Reader.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), gotConnCalls.Load())
	require.True(t, gotConnRanBeforeHandler.Load(), "OnGotConn must run before the streaming handler receives the request")
}

func TestSimulateHTTP_OnGotConnFiresOnSuccessfulConnAfterConnRefused(t *testing.T) {
	// Pick a free port, close it so the first dial gets ECONNREFUSED, then
	// start a listener on that port during the retry window.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	var gotConnCalls atomic.Int32
	var gotConnRanBeforeHandler atomic.Bool

	started := make(chan struct{})
	srvErr := make(chan error, 1)
	var srv *http.Server
	go func() {
		// Wait briefly so attempt 0 observes ECONNREFUSED before bind.
		time.Sleep(80 * time.Millisecond)
		l, lerr := net.Listen("tcp", addr)
		if lerr != nil {
			srvErr <- lerr
			close(started)
			return
		}
		srv = &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if gotConnCalls.Load() > 0 {
					gotConnRanBeforeHandler.Store(true)
				}
				w.WriteHeader(http.StatusOK)
			}),
		}
		close(started)
		srvErr <- srv.Serve(l)
	}()
	t.Cleanup(func() {
		<-started
		if srv != nil {
			_ = srv.Close()
		}
		<-srvErr
	})

	tc := &models.TestCase{
		Name: "tc-gotconn-retry",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        "http://" + addr + "/check",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Timestamp:  time.Now(),
		},
	}

	resp, err := SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		OnGotConn: func(_ context.Context) {
			gotConnCalls.Add(1)
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), gotConnCalls.Load(), "OnGotConn must fire only once the connection succeeds")
	require.True(t, gotConnRanBeforeHandler.Load())
}

func TestSimulateGRPC_OnGotConnRunsBeforeServerSeesRequest(t *testing.T) {
	var gotConnCalls atomic.Int32
	var gotConnRanBeforeHandler atomic.Bool

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := grpc.NewServer(
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			if gotConnCalls.Load() > 0 {
				gotConnRanBeforeHandler.Store(true)
			}
			var m rawMessage
			_ = stream.RecvMsg(&m)
			return stream.SendMsg(&rawMessage{data: pbMsg("ok")})
		}),
	)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = g.Serve(ln)
	}()
	t.Cleanup(func() { g.Stop(); _ = ln.Close(); <-serveDone })

	tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
	resp, err := SimulateGRPC(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		APITimeout: 5,
		OnGotConn: func(_ context.Context) {
			gotConnCalls.Add(1)
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, int32(1), gotConnCalls.Load(), "SimulateGRPC must invoke OnGotConn once before opening the stream")
	require.True(t, gotConnRanBeforeHandler.Load(), "OnGotConn must run before the gRPC server handler receives the RPC")
}

// advanceAnswerStallClock drives clk past grace while OnGotConn runs. With
// holdAnswerStall active the watch ignores every tick and re-arms; without it
// the watch cuts the exchange on the first advance and cancels ctx.
func advanceAnswerStallClock(t *testing.T, ctx context.Context, clk *stall.ManualClock, grace time.Duration) {
	t.Helper()
	waitArmedOrDone := func(limit time.Duration) bool {
		deadline := time.Now().Add(limit)
		for clk.Pending() == 0 && ctx.Err() == nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		return clk.Pending() > 0
	}
	require.True(t, waitArmedOrDone(10*time.Second), "answer stall watch never armed on ManualClock")
	for i := 0; i < 3; i++ {
		clk.Advance(2 * grace)
		if !waitArmedOrDone(2 * time.Second) {
			return
		}
	}
}

func TestSimulateGRPC_OnGotConnHoldsAnswerStall(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := grpc.NewServer(
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			var m rawMessage
			_ = stream.RecvMsg(&m)
			return stream.SendMsg(&rawMessage{data: pbMsg("ok")})
		}),
	)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = g.Serve(ln)
	}()
	t.Cleanup(func() { g.Stop(); _ = ln.Close(); <-serveDone })

	clk := &stall.ManualClock{}
	const grace = time.Second
	var gotConnCalls atomic.Int32
	tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
	resp, err := SimulateGRPC(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		Unbounded:  true,
		StallGrace: grace,
		StallClock: clk,
		OnGotConn: func(ctx context.Context) {
			gotConnCalls.Add(1)
			advanceAnswerStallClock(t, ctx, clk, grace)
		},
	})
	require.NoError(t, err, "OnGotConn wait must not accrue against answer stall grace")
	require.NotNil(t, resp)
	require.Equal(t, int32(1), gotConnCalls.Load())
}

func TestSimulateHTTP_OnGotConnHoldsAnswerStall(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tc := &models.TestCase{
		Name: "http-gotconn-stall-hold",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        srv.URL + "/x",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Timestamp:  time.Now(),
		},
	}

	clk := &stall.ManualClock{}
	const grace = time.Second
	var calls atomic.Int32
	resp, err := SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		Unbounded:     true,
		StallGrace:    grace,
		StallClock:    clk,
		TargetFromURL: true,
		OnGotConn: func(ctx context.Context) {
			calls.Add(1)
			advanceAnswerStallClock(t, ctx, clk, grace)
		},
	})
	require.NoError(t, err, "OnGotConn time must not accrue against answer stall grace")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), calls.Load())
}

func TestSimulateHTTP_H2COnGotConnFinishesBeforeHandler(t *testing.T) {
	var calls atomic.Int32
	var before atomic.Bool
	var proto atomic.Value

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto)
		before.Store(calls.Load() > 0)
		w.WriteHeader(http.StatusOK)
	})
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = &protocols
	srv.Start()
	defer srv.Close()

	tc := &models.TestCase{
		Name: "h2c-gotconn-before-handler",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        srv.URL + "/x",
			ProtoMajor: 2,
			ProtoMinor: 0,
			Timestamp:  time.Now(),
		},
	}

	resp, err := SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		OnGotConn: func(_ context.Context) {
			time.Sleep(50 * time.Millisecond)
			calls.Add(1)
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "HTTP/2.0", proto.Load())
	require.Equal(t, int32(1), calls.Load(), "h2c request must fire OnGotConn once")
	require.True(t, before.Load(), "OnGotConn must finish before the h2c handler runs")
}

func TestSimulateGRPC_OnGotConnFinishesBeforeHandler(t *testing.T) {
	var calls atomic.Int32
	var before atomic.Bool

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := grpc.NewServer(
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			before.Store(calls.Load() > 0)
			var m rawMessage
			_ = stream.RecvMsg(&m)
			return stream.SendMsg(&rawMessage{data: pbMsg("ok")})
		}),
	)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = g.Serve(ln)
	}()
	t.Cleanup(func() { g.Stop(); _ = ln.Close(); <-serveDone })

	tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
	_, err = SimulateGRPC(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		APITimeout: 5,
		OnGotConn: func(_ context.Context) {
			time.Sleep(50 * time.Millisecond)
			calls.Add(1)
		},
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.True(t, before.Load(), "OnGotConn must finish before the gRPC handler runs")
}
