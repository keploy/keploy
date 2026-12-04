package pkg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestAgentHealthTicker_UsesSessionTokenForLaunchedURI(t *testing.T) {
	t.Run("sends token.Session() automatically when URI was recorded via token.RecordLaunch", func(t *testing.T) {
		wantAuth := "Bearer " + token.Session()
		var sawAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			sawAuth.Store(auth)
			if auth != wantAuth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		uri := srv.URL + "/agent"
		seq := token.RecordLaunch(uri)
		t.Cleanup(func() { token.ForgetLaunch(uri, seq) })

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		readyCh := make(chan bool, 1)
		go AgentHealthTicker(ctx, zap.NewNop(), func() string { return uri }, readyCh)

		select {
		case ready := <-readyCh:
			require.True(t, ready)
		case <-ctx.Done():
			t.Fatalf("AgentHealthTicker did not succeed with session token (last Authorization=%v)", sawAuth.Load())
		}
		require.Equal(t, wantAuth, sawAuth.Load())
	})

	t.Run("foreign 401 invokes onUnauthorized and logs warning only once per URI", func(t *testing.T) {
		var probes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			probes.Add(1)
			if r.Header.Get("Authorization") != "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		uri := srv.URL + "/agent"
		core, logs := observer.New(zap.WarnLevel)
		logger := zap.New(core)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		answers := make(chan http.Header, 1)
		var cbCalls atomic.Int32
		go AgentHealthTickerWithAuth(ctx, logger, func() string { return uri }, "session-token-b", answers, func(gotURI string) bool {
			require.Equal(t, uri, gotURI)
			// Keep polling on first 2 unauthorized answers, stop on 3rd.
			return cbCalls.Add(1) >= 3
		}, nil)

		select {
		case ans := <-answers:
			require.Nil(t, ans, "401 must never deliver a healthy answer")
		case <-ctx.Done():
			t.Fatal("ticker did not stop after onUnauthorized returned true")
		}
		require.GreaterOrEqual(t, cbCalls.Load(), int32(3))
		require.Equal(t, 1, logs.Len(), "401 warning must be logged once per URI, not spammed every tick")
	})

	t.Run("accept predicate returning false ignores 200 and keeps polling until accepted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Health-Ok", "yes")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		uri := srv.URL + "/agent"
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		answers := make(chan http.Header, 1)
		var acceptCalls atomic.Int32
		go AgentHealthTickerWithAuth(ctx, zap.NewNop(), func() string { return uri }, "", answers, nil, func(gotURI string, h http.Header) bool {
			require.Equal(t, uri, gotURI)
			require.Equal(t, "yes", h.Get("X-Health-Ok"))
			return acceptCalls.Add(1) >= 3
		})

		select {
		case ans := <-answers:
			require.NotNil(t, ans)
			require.Equal(t, "yes", ans.Get("X-Health-Ok"))
		case <-ctx.Done():
			t.Fatal("ticker did not deliver answer once accept returned true")
		}
		require.Equal(t, int32(3), acceptCalls.Load())
	})
}
