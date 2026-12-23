package pkg

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
		OnGotConn: func(_ context.Context) error {
			gotConnCalls.Add(1)
			return nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(1), gotConnCalls.Load(), "OnGotConn must fire once on the request's connection")
	require.True(t, gotConnRanBeforeHandler.Load(), "OnGotConn must run before the server handler receives the request")
}

func TestSimulateHTTPStreaming_OnGotConnRunsBeforeServerSeesRequest(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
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
				Unbounded:     proven == "1",
				TargetFromURL: true,
				OnGotConn: func(_ context.Context) error {
					gotConnCalls.Add(1)
					return nil
				},
			})
			require.NoError(t, err)
			body, readErr := io.ReadAll(resp.Reader)
			require.NoError(t, readErr)
			require.Equal(t, "data: hi\n\n", string(body))
			require.NoError(t, resp.Reader.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, int32(1), gotConnCalls.Load())
			require.True(t, gotConnRanBeforeHandler.Load(), "OnGotConn must run before the streaming handler receives the request")
		})
	}
}

func TestSimulateHTTP_OnGotConnFiresOnSuccessfulConnAfterConnRefused(t *testing.T) {
	// Hold a dedicated loopback port that starts refused, then bind a listener
	// beside the hold during the retry window so no parallel test can steal it.
	port := testnet.SharedPort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	var gotConnCalls atomic.Int32
	var gotConnRanBeforeHandler atomic.Bool

	started := make(chan struct{})
	srvErr := make(chan error, 1)
	var srv *http.Server
	go func() {
		// Wait briefly so attempt 0 observes ECONNREFUSED before bind.
		time.Sleep(80 * time.Millisecond)
		l, lerr := testnet.OpenShared("tcp", addr)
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
		OnGotConn: func(_ context.Context) error {
			gotConnCalls.Add(1)
			return nil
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
		OnGotConn: func(_ context.Context) error {
			gotConnCalls.Add(1)
			return nil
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
	var gotConnCtxErr error
	tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
	resp, err := SimulateGRPC(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		Unbounded:  true,
		StallGrace: grace,
		StallClock: clk,
		OnGotConn: func(ctx context.Context) error {
			gotConnCalls.Add(1)
			advanceAnswerStallClock(t, ctx, clk, grace)
			gotConnCtxErr = ctx.Err()
			return nil
		},
	})
	require.NoError(t, gotConnCtxErr, "OnGotConn wait must not cancel request context via answer stall cut")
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
	var gotConnCtxErr error
	resp, err := SimulateHTTP(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
		Unbounded:     true,
		StallGrace:    grace,
		StallClock:    clk,
		TargetFromURL: true,
		OnGotConn: func(ctx context.Context) error {
			calls.Add(1)
			advanceAnswerStallClock(t, ctx, clk, grace)
			gotConnCtxErr = ctx.Err()
			return nil
		},
	})
	require.NoError(t, gotConnCtxErr, "OnGotConn wait must not cancel request context via answer stall cut")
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
		OnGotConn: func(_ context.Context) error {
			time.Sleep(50 * time.Millisecond)
			calls.Add(1)
			return nil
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
		OnGotConn: func(_ context.Context) error {
			time.Sleep(50 * time.Millisecond)
			calls.Add(1)
			return nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.True(t, before.Load(), "OnGotConn must finish before the gRPC handler runs")
}

// gotConnReadCountingListener wraps every accepted connection to record how
// many bytes the server read off the wire before the peer closed it.
type gotConnReadCountingListener struct {
	net.Listener
	bytesRead atomic.Int64
	mu        sync.Mutex
	seen      []byte
}

func (l *gotConnReadCountingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &gotConnReadCountingConn{Conn: c, parent: l}, nil
}

func (l *gotConnReadCountingListener) snapshot() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.seen...)
}

type gotConnReadCountingConn struct {
	net.Conn
	parent *gotConnReadCountingListener
}

func (c *gotConnReadCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.parent.bytesRead.Add(int64(n))
		c.parent.mu.Lock()
		if len(c.parent.seen) < 64<<10 {
			c.parent.seen = append(c.parent.seen, p[:n]...)
		}
		c.parent.mu.Unlock()
	}
	return n, err
}

func TestSimulateHTTP_OnGotConnErrorAbortsBeforeRequestBytesReachApp(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			cl := &gotConnReadCountingListener{Listener: ln}
			var handlerHits atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handlerHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			srv.Listener = cl
			srv.Start()
			defer srv.Close()

			wantErr := errors.New("agent clock reanchor disarm failed")
			tc := &models.TestCase{
				Name: "http-gotconn-abort",
				Kind: models.HTTP,
				HTTPReq: models.HTTPReq{
					Method:     models.Method("POST"),
					URL:        srv.URL + "/never-sent-http1",
					Body:       `{"secret":"must-not-reach-app"}`,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Timestamp:  time.Now(),
				},
			}
			var calls atomic.Int32
			var outerGotConnCalls atomic.Int32
			var connClosedBeforeReturn atomic.Bool
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					outerGotConnCalls.Add(1)
					if info.Conn != nil && errors.Is(info.Conn.SetReadDeadline(time.Now()), net.ErrClosed) {
						connClosedBeforeReturn.Store(true)
					}
				},
			})
			_, simErr := SimulateHTTP(ctx, tc, "test-set-0", zap.NewNop(), SimulationConfig{
				APITimeout:    5,
				TargetFromURL: true,
				OnGotConn: func(_ context.Context) error {
					calls.Add(1)
					return wantErr
				},
			})
			require.ErrorIs(t, simErr, wantErr)
			sae, ok := simErr.(*SendAbortedError)
			require.True(t, ok, "SimulateHTTP abort must return *SendAbortedError directly, got %T", simErr)
			require.Equal(t, wantErr, sae.Err)
			srv.Close()
			require.Equal(t, int32(1), calls.Load(), "OnGotConn must fire once and never retry after abort")
			require.Equal(t, int32(1), outerGotConnCalls.Load(), "outer GotConn trace must observe the aborted connection")
			require.True(t, connClosedBeforeReturn.Load(), "withOnGotConn must close info.Conn synchronously before GotConn returns")
			require.Equal(t, int32(0), handlerHits.Load(), "HTTP/1.1 handler must never receive an aborted request")
			require.Equal(t, int64(0), cl.bytesRead.Load(), "zero request bytes must reach the HTTP/1.1 server socket")
		})
	}
}

func TestSimulateHTTPStreaming_OnGotConnErrorAbortsBeforeRequestBytesReachApp(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			cl := &gotConnReadCountingListener{Listener: ln}
			var handlerHits atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handlerHits.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
			}))
			srv.Listener = cl
			srv.Start()
			defer srv.Close()

			wantErr := errors.New("agent clock reanchor disarm failed")
			tc := &models.TestCase{
				Name: "http-stream-gotconn-abort",
				Kind: models.HTTP,
				HTTPReq: models.HTTPReq{
					Method:     models.Method("GET"),
					URL:        srv.URL + "/never-sent-stream",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Timestamp:  time.Now(),
				},
				HTTPResp: models.HTTPResp{
					Header: map[string]string{"Content-Type": "text/event-stream"},
				},
			}
			var outerGotConnCalls atomic.Int32
			var connClosedBeforeReturn atomic.Bool
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					outerGotConnCalls.Add(1)
					if info.Conn != nil && errors.Is(info.Conn.SetReadDeadline(time.Now()), net.ErrClosed) {
						connClosedBeforeReturn.Store(true)
					}
				},
			})
			_, simErr := SimulateHTTPStreaming(ctx, tc, "test-set-0", zap.NewNop(), SimulationConfig{
				APITimeout:    5,
				TargetFromURL: true,
				OnGotConn: func(_ context.Context) error {
					return wantErr
				},
			})
			require.ErrorIs(t, simErr, wantErr)
			sae, ok := simErr.(*SendAbortedError)
			require.True(t, ok, "SimulateHTTPStreaming abort must return *SendAbortedError directly, got %T", simErr)
			require.Equal(t, wantErr, sae.Err)
			srv.Close()
			require.Equal(t, int32(1), outerGotConnCalls.Load(), "outer GotConn trace must observe the aborted streaming connection")
			require.True(t, connClosedBeforeReturn.Load(), "withOnGotConn must close streaming info.Conn synchronously before GotConn returns")
			require.Equal(t, int32(0), handlerHits.Load(), "streaming handler must never receive an aborted request")
			require.Equal(t, int64(0), cl.bytesRead.Load(), "zero request bytes must reach the streaming server socket")
		})
	}
}

func TestSimulateHTTP_H2COnGotConnErrorAbortsBeforeHandler(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			cl := &gotConnReadCountingListener{Listener: ln}
			var handlerHits atomic.Int32
			var protocols http.Protocols
			protocols.SetUnencryptedHTTP2(true)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handlerHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			srv.Listener = cl
			srv.Config.Protocols = &protocols
			srv.Start()
			defer srv.Close()

			wantErr := errors.New("agent clock reanchor disarm failed")
			const sentinel = "never-sent-h2c-body-sentinel"
			tc := &models.TestCase{
				Name: "h2c-gotconn-abort",
				Kind: models.HTTP,
				HTTPReq: models.HTTPReq{
					Method:     models.Method("POST"),
					URL:        srv.URL + "/never-sent-h2c",
					Body:       sentinel,
					ProtoMajor: 2,
					ProtoMinor: 0,
					Timestamp:  time.Now(),
				},
			}
			var calls atomic.Int32
			var outerGotConnCalls atomic.Int32
			var connClosedBeforeReturn atomic.Bool
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
				GotConn: func(info httptrace.GotConnInfo) {
					outerGotConnCalls.Add(1)
					if info.Conn != nil && errors.Is(info.Conn.SetReadDeadline(time.Now()), net.ErrClosed) {
						connClosedBeforeReturn.Store(true)
					}
				},
			})
			_, simErr := SimulateHTTP(ctx, tc, "test-set-0", zap.NewNop(), SimulationConfig{
				APITimeout:    5,
				TargetFromURL: true,
				OnGotConn: func(_ context.Context) error {
					calls.Add(1)
					return wantErr
				},
			})
			require.ErrorIs(t, simErr, wantErr)
			sae, ok := simErr.(*SendAbortedError)
			require.True(t, ok, "h2c SimulateHTTP abort must return *SendAbortedError directly, got %T", simErr)
			require.Equal(t, wantErr, sae.Err)
			srv.Close()
			require.Equal(t, int32(1), calls.Load(), "h2c OnGotConn must fire once and never retry")
			require.Equal(t, int32(1), outerGotConnCalls.Load(), "outer GotConn trace must observe the aborted h2c connection")
			require.True(t, connClosedBeforeReturn.Load(), "withOnGotConn must close h2c info.Conn synchronously before GotConn returns")
			require.Equal(t, int32(0), handlerHits.Load(), "h2c handler must never receive an aborted request")
			require.False(t, bytes.Contains(cl.snapshot(), []byte(sentinel)), "aborted h2c request body must never reach the wire")
			assertNoHTTP2RequestFrames(t, cl.snapshot())
		})
	}
}

func TestSimulateGRPC_OnGotConnErrorAbortsBeforeNewStream(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			var handlerHits atomic.Int32
			g := grpc.NewServer(
				grpc.ForceServerCodec(rawSrvCodec{}),
				grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
					handlerHits.Add(1)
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

			wantErr := errors.New("agent clock reanchor disarm failed")
			tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
			_, simErr := SimulateGRPC(context.Background(), tc, "test-set-0", zap.NewNop(), SimulationConfig{
				APITimeout: 5,
				OnGotConn: func(_ context.Context) error {
					return wantErr
				},
			})
			require.ErrorIs(t, simErr, wantErr)
			sae, ok := simErr.(*SendAbortedError)
			require.True(t, ok, "SimulateGRPC abort must return *SendAbortedError directly, got %T", simErr)
			require.Equal(t, wantErr, sae.Err)
			require.Equal(t, int32(0), handlerHits.Load(), "gRPC handler must never receive an aborted RPC")
		})
	}
}

type gotConnCloseSpyConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *gotConnCloseSpyConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestWithOnGotConn_ErrorClosesConnAndCancelsContextBeforeReturn(t *testing.T) {
	wantErr := errors.New("agent clock reanchor disarm failed")

	t.Run("closes_conn_and_cancels_ctx_synchronously", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close(); _ = c2.Close() }()
		spy := &gotConnCloseSpyConn{Conn: c1}

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1/check", nil)
		require.NoError(t, err)
		traced, cancel, getAbortErr := withOnGotConn(req, func(context.Context) error {
			return wantErr
		})
		defer cancel()

		trace := httptrace.ContextClientTrace(traced.Context())
		require.NotNil(t, trace)
		require.NotNil(t, trace.GotConn)
		trace.GotConn(httptrace.GotConnInfo{Conn: spy})

		require.True(t, spy.closed.Load(), "withOnGotConn must close info.Conn before GotConn returns")
		require.ErrorIs(t, traced.Context().Err(), context.Canceled, "withOnGotConn must cancel request context before GotConn returns")
		require.ErrorIs(t, context.Cause(traced.Context()), wantErr)
		require.ErrorIs(t, getAbortErr(), wantErr)
	})

	t.Run("nil_conn_still_cancels_ctx", func(t *testing.T) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1/check", nil)
		require.NoError(t, err)
		traced, cancel, getAbortErr := withOnGotConn(req, func(context.Context) error {
			return wantErr
		})
		defer cancel()

		trace := httptrace.ContextClientTrace(traced.Context())
		require.NotNil(t, trace)
		require.NotNil(t, trace.GotConn)
		trace.GotConn(httptrace.GotConnInfo{Conn: nil})

		require.ErrorIs(t, traced.Context().Err(), context.Canceled, "nil info.Conn must still cancel request context")
		require.ErrorIs(t, context.Cause(traced.Context()), wantErr)
		require.ErrorIs(t, getAbortErr(), wantErr)
	})

	t.Run("reused_keepalive_conn_does_not_retry_after_abort", func(t *testing.T) {
		var handlerHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			handlerHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		tr := &http.Transport{MaxIdleConnsPerHost: 1}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr}

		// Warm up a keep-alive connection so the next request reuses it
		// (pc.isReused() == true, where net/http retries GET on a closed conn
		// unless req.Context() is already canceled).
		warmReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/warmup", nil)
		require.NoError(t, err)
		warmResp, err := client.Do(warmReq)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, warmResp.Body)
		require.NoError(t, warmResp.Body.Close())
		require.Equal(t, int32(1), handlerHits.Load())

		var sawReused atomic.Bool
		outerCtx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				if info.Reused {
					sawReused.Store(true)
				}
			},
		})
		req, err := http.NewRequestWithContext(outerCtx, http.MethodGet, srv.URL+"/aborted", nil)
		require.NoError(t, err)

		var hookCalls atomic.Int32
		traced, cancel, getAbortErr := withOnGotConn(req, func(context.Context) error {
			if hookCalls.Add(1) == 1 {
				return wantErr
			}
			return nil
		})
		defer cancel()

		abortedResp, doErr := client.Do(traced)
		if abortedResp != nil && abortedResp.Body != nil {
			_, _ = io.Copy(io.Discard, abortedResp.Body)
			_ = abortedResp.Body.Close()
		}
		require.Error(t, doErr, "aborted GET on reused keep-alive conn must fail without retrying")
		require.ErrorIs(t, getAbortErr(), wantErr)
		require.True(t, sawReused.Load(), "second request must reuse the warmed keep-alive connection")
		require.Equal(t, int32(1), hookCalls.Load(), "net/http must not retry an aborted GET onto a second connection")
		require.Equal(t, int32(1), handlerHits.Load(), "aborted GET must never reach the server on a retry")
	})
}

func assertNoHTTP2RequestFrames(t *testing.T, raw []byte) {
	t.Helper()
	if len(raw) == 0 {
		return
	}
	preface := []byte(http2.ClientPreface)
	if len(raw) < len(preface) {
		require.True(t, bytes.HasPrefix(preface, raw), "unexpected non-preface h2c bytes: %q", raw)
		return
	}
	require.Equal(t, preface, raw[:len(preface)], "h2c wire bytes must start with HTTP/2 client preface")
	fr := http2.NewFramer(io.Discard, bytes.NewReader(raw[len(preface):]))
	for {
		f, err := fr.ReadFrame()
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return
		}
		require.NoError(t, err)
		_, isHeaders := f.(*http2.HeadersFrame)
		_, isData := f.(*http2.DataFrame)
		require.False(t, isHeaders, "aborted h2c request must never write an HTTP/2 HEADERS frame")
		require.False(t, isData, "aborted h2c request must never write an HTTP/2 DATA frame")
	}
}

// buildAgentRefusedHookErr builds, from real dials to a closed port, the same
// wrapped error shape returned when both the agent time-freeze re-anchor and
// disarm fence hit connection refused.
func buildAgentRefusedHookErr(t *testing.T) error {
	t.Helper()
	addr := testnet.RefusedAddr(t, "tcp")
	c := &http.Client{Timeout: 2 * time.Second}
	_, err1 := c.Post("http://"+addr+"/agent/hooks/before-simulate", "application/json", strings.NewReader("{}"))
	require.Error(t, err1)
	_, err2 := c.Post("http://"+addr+"/agent/clock/reanchor-disarm", "application/json", strings.NewReader("{}"))
	require.Error(t, err2)
	reanchor := fmt.Errorf("keploy's agent did not answer %s: %w", "/hooks/before-simulate", err1)
	disarm := fmt.Errorf("disarm clock reanchor with agent: %w", err2)
	hookErr := fmt.Errorf("agent time-freeze re-anchor failed (%w) and disarm fence failed: %w", reanchor, disarm)
	require.True(t, neterr.IsConnRefused(hookErr), "precondition: agent refusal must be in hook error chain")
	return hookErr
}

type acceptCountingListener struct {
	net.Listener
	n atomic.Int32
}

func (l *acceptCountingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

func TestSimulateHTTP_OnGotConnAbortWithAgentRefusalFailsPromptly(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "unset"
		if proven == "1" {
			mode = "1"
		}
		for _, kind := range []string{"http1", "stream", "h2c", "h2c-stream"} {
			for _, errShape := range []string{"plain", "agent-refused"} {
				for _, ends := range []bool{false, true} {
					name := fmt.Sprintf("proven=%s/%s/%s/endsWithApp=%v", mode, kind, errShape, ends)
					t.Run(name, func(t *testing.T) {
						t.Setenv(provenswitch.Env, proven)
						var hookErr error
						if errShape == "plain" {
							hookErr = errors.New("agent clock reanchor disarm failed")
						} else {
							hookErr = buildAgentRefusedHookErr(t)
						}

						ln, err := net.Listen("tcp", "127.0.0.1:0")
						require.NoError(t, err)
						acc := &acceptCountingListener{Listener: ln}
						cl := &gotConnReadCountingListener{Listener: acc}
						var handlerHits atomic.Int32
						srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							handlerHits.Add(1)
							w.WriteHeader(http.StatusOK)
						}))
						srv.Listener = cl
						isH2C := kind == "h2c" || kind == "h2c-stream"
						isStream := kind == "stream" || kind == "h2c-stream"
						if isH2C {
							var protocols http.Protocols
							protocols.SetUnencryptedHTTP2(true)
							srv.Config.Protocols = &protocols
						}
						srv.Start()
						defer srv.Close()

						const sentinel = "never-sent-abort-body-sentinel"
						tc := &models.TestCase{
							Name: "abort-agent-refusal",
							Kind: models.HTTP,
							HTTPReq: models.HTTPReq{
								Method:     models.Method("POST"),
								URL:        srv.URL + "/abort-check",
								Body:       sentinel,
								ProtoMajor: 1,
								ProtoMinor: 1,
								Timestamp:  time.Now(),
							},
						}
						if isH2C {
							tc.HTTPReq.ProtoMajor, tc.HTTPReq.ProtoMinor = 2, 0
						}
						if isStream {
							tc.HTTPResp.Header = map[string]string{"Content-Type": "text/event-stream"}
						}

						core, logs := observer.New(zapcore.DebugLevel)
						logger := zap.New(core)
						base := context.Background()
						if ends {
							base = EndsWithApp(base)
						}
						ctx, cancel := context.WithTimeout(base, 6*time.Second)
						defer cancel()

						var calls atomic.Int32
						cfg := SimulationConfig{
							APITimeout:    5,
							TargetFromURL: true,
							OnGotConn: func(context.Context) error {
								calls.Add(1)
								return hookErr
							},
						}
						start := time.Now()
						if isStream {
							_, err = SimulateHTTPStreaming(ctx, tc, "test-set-0", logger, cfg)
						} else {
							_, err = SimulateHTTP(ctx, tc, "test-set-0", logger, cfg)
						}
						elapsed := time.Since(start)
						require.Eventually(t, func() bool { return acc.n.Load() >= 1 }, 2*time.Second, time.Millisecond,
							"server accept loop must count the aborted connection before srv.Close")
						srv.Close()

						var refusedLines []string
						for _, e := range logs.All() {
							if strings.Contains(e.Message, "refused") {
								refusedLines = append(refusedLines, e.Level.String()+": "+e.Message)
							}
						}

						require.ErrorIs(t, err, hookErr)
						sae, ok := err.(*SendAbortedError)
						require.True(t, ok, "abort must return *SendAbortedError directly, got %T", err)
						require.Equal(t, hookErr, sae.Err)
						require.True(t, IsSendAborted(err))
						require.True(t, IsAppNoAnswer(err), "SendAbortedError must count as IsAppNoAnswer so replay keeps prune/mapping holds")
						require.False(t, isPreResponseConnRefused(err), "SendAbortedError must never read as app connection refused")
						require.False(t, IsAppConnectionError(err), "SendAbortedError must never read as APP_CONNECTION_ERROR")
						require.False(t, IsTransportConnReset(err), "SendAbortedError must never trigger reset retry")
						require.False(t, IsAppTimeout(err), "SendAbortedError must never read as APP_TIMEOUT")
						require.Equal(t, int32(1), calls.Load())
						require.Equal(t, int32(1), acc.n.Load(), "aborted request must not probe or re-dial the app")
						require.Equal(t, int32(0), handlerHits.Load(), "aborted request must never reach the app")
						require.False(t, bytes.Contains(cl.snapshot(), []byte(sentinel)), "aborted request body must never reach the wire")
						if isH2C {
							assertNoHTTP2RequestFrames(t, cl.snapshot())
						} else {
							require.Equal(t, int64(0), cl.bytesRead.Load(), "zero request bytes at the app socket")
						}
						require.Empty(t, refusedLines, "agent error must not be logged as the app refusing the request")
						require.Less(t, elapsed, 500*time.Millisecond, "aborted request must fail immediately")
					})
				}
			}
		}
	}
}

func TestSimulateHTTPStreaming_OnGotConnHandsOffCancelToReaderClose(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			sendSecond := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				flusher, ok := w.(http.Flusher)
				if !ok {
					http.Error(w, "no flusher", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: first\n\n"))
				flusher.Flush()
				select {
				case <-sendSecond:
				case <-r.Context().Done():
					return
				}
				_, _ = w.Write([]byte("data: second\n\n"))
				flusher.Flush()
			}))
			defer srv.Close()

			tc := &models.TestCase{
				Name: "tc-gotconn-stream-handoff",
				Kind: models.HTTP,
				HTTPReq: models.HTTPReq{
					Method:     models.Method("GET"),
					URL:        srv.URL + "/events-delayed",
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
				Unbounded:     proven == "1",
				TargetFromURL: true,
				OnGotConn: func(_ context.Context) error {
					return nil
				},
			})
			require.NoError(t, err)
			defer func() { _ = resp.Reader.Close() }()

			br := bufio.NewReader(resp.Reader)
			line1, err := br.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "data: first\n", line1)
			blank1, err := br.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "\n", blank1)

			// Wait briefly after SimulateHTTPStreaming has returned so a broken
			// cancel hand-off cancels the request context before the second
			// frame is written.
			time.Sleep(50 * time.Millisecond)
			close(sendSecond)

			rest, err := io.ReadAll(br)
			require.NoError(t, err, "live stream must remain open until resp.Reader.Close() cancels it")
			require.Equal(t, "data: second\n\n", string(rest))
			require.NoError(t, resp.Reader.Close())
		})
	}
}

func TestSendAbortedError_NotClassifiedAsAppTransportFailure(t *testing.T) {
	refusedErr := buildAgentRefusedHookErr(t)
	cases := []struct {
		name  string
		cause error
	}{
		{"agent_plain", errors.New("agent clock reanchor disarm failed")},
		{"agent_conn_refused", refusedErr},
		{"agent_conn_reset", fmt.Errorf("agent disarm reset: %w", syscall.ECONNRESET)},
		{"agent_eof", fmt.Errorf("agent disarm eof: %w", io.EOF)},
		{"agent_unexpected_eof", fmt.Errorf("agent disarm short read: %w", io.ErrUnexpectedEOF)},
		{"agent_timeout", &AppTimeoutError{Err: context.DeadlineExceeded}},
		{"agent_grpc_unavailable", status.Error(codes.Unavailable, `connection error: desc = "error reading server preface: EOF"`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := &SendAbortedError{Err: tc.cause}
			outer := fmt.Errorf("outer wrap: %w", wrapped)
			for _, err := range []error{wrapped, outer} {
				require.True(t, IsSendAborted(err))
				require.True(t, IsAppNoAnswer(err))
				require.ErrorIs(t, err, tc.cause)
				require.False(t, isPreResponseConnRefused(err))
				require.False(t, IsAppConnectionError(err))
				require.False(t, IsTransportConnReset(err))
				require.False(t, IsAppTimeout(err))
			}
		})
	}
}

func TestDoRequestWithConnRefusedRetry_StopsWhenReqContextCanceledWithRefusalCause(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "unset"
		if proven == "1" {
			mode = "1"
		}
		t.Run("proven="+mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			acc := &acceptCountingListener{Listener: ln}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			srv.Listener = acc
			srv.Start()
			defer srv.Close()

			cause := buildAgentRefusedHookErr(t)
			outerCtx, outerCancel := context.WithTimeout(EndsWithApp(context.Background()), 3*time.Second)
			defer outerCancel()
			reqCtx, reqCancel := context.WithCancelCause(outerCtx)
			reqCancel(cause)

			req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, srv.URL+"/check", strings.NewReader("payload"))
			require.NoError(t, err)

			start := time.Now()
			resp, doErr := doRequestWithConnRefusedRetry(outerCtx, zap.NewNop(), srv.Client(), req, nil, 0)
			elapsed := time.Since(start)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			require.ErrorIs(t, doErr, cause)
			require.Equal(t, int32(0), acc.n.Load(), "request with canceled context must never dial or probe the app")
			require.Less(t, elapsed, 300*time.Millisecond, "request with canceled context must fail immediately without re-sending")
		})
	}
}
