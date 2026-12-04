package routes

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func TestAuthenticate_HealthChecksTokenWhenPresented(t *testing.T) {
	const otherToken = "9999999999999999999999999999999999999999999999999999999999999999"

	t.Run("unauthenticated health stays 200", func(t *testing.T) {
		h, reached := guarded(t, testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.True(t, *reached)
	})

	t.Run("matching bearer token on health returns 200", func(t *testing.T) {
		h, reached := guarded(t, testToken)
		req := httptest.NewRequest(http.MethodGet, "/agent/health", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.True(t, *reached)
	})

	t.Run("mismatched bearer token on health returns 401 and does not reach handler", func(t *testing.T) {
		for _, auth := range []string{"Bearer " + otherToken, "Bearer ", "Basic abc"} {
			h, reached := guarded(t, testToken)
			req := httptest.NewRequest(http.MethodGet, "/agent/health", nil)
			req.Header.Set("Authorization", auth)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "auth=%q", auth)
			require.False(t, *reached, "auth=%q reached handler", auth)
		}
	})

	t.Run("agent with empty sessionToken rejects bearer token on health with 401", func(t *testing.T) {
		h, reached := guarded(t, "")
		req := httptest.NewRequest(http.MethodGet, "/agent/health", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.False(t, *reached)
	})

	t.Run("browser Origin with matching token on health is still refused with 403", func(t *testing.T) {
		h, reached := guarded(t, testToken)
		req := httptest.NewRequest(http.MethodGet, "/agent/health", nil)
		req.Header.Set("Origin", "https://attacker.example")
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.False(t, *reached)
	})
}

func TestStartAgentServer_UsesPreBoundListenerAndClosesUnused(t *testing.T) {
	t.Cleanup(utils.StopTeardownReporting)
	// 1. Unclaimed pre-bound listener is closed by closeUnused.
	unclaimed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	unclaimedAddr := unclaimed.Addr().String()
	_, closeUnused := WithPreBoundListener(context.Background(), unclaimed)
	closeUnused()
	// Port can be bound again immediately once closed.
	rebound, err := net.Listen("tcp", unclaimedAddr)
	require.NoError(t, err)
	_ = rebound.Close()

	// 2. StartAgentServer serves on the pre-bound listener (ignoring a bogus port argument).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	boundPort := ln.Addr().(*net.TCPAddr).Port

	r := chi.NewRouter()
	r.Use(Authenticate(zap.NewNop(), testToken))
	r.Get("/agent/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	ctx, cancel := context.WithCancel(context.Background())
	srvCtx, closePreBound := WithPreBoundListener(ctx, ln)
	defer closePreBound()

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Pass port=1 (unusable) to prove StartAgentServer uses the pre-bound listener.
		StartAgentServer(srvCtx, zap.NewNop(), 1, false, r)
	}()

	url := fmt.Sprintf("http://127.0.0.1:%d/agent/health", boundPort)
	client := &http.Client{Timeout: 2 * time.Second}
	var resp *http.Response
	require.Eventually(t, func() bool {
		req, rerr := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if rerr != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err = client.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 3*time.Second, 20*time.Millisecond)

	// StartAgentServer must report the actual bound port into BootProgress.
	require.Equal(t, uint32(boundPort), utils.BootAgentPort(),
		"StartAgentServer must record bound AgentPort via utils.SetBootAgentPort")

	// Foreign token is rejected with 401 on the same pre-bound listener.
	badReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	require.NoError(t, err)
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	badResp, err := client.Do(badReq)
	require.NoError(t, err)
	_ = badResp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, badResp.StatusCode)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAgentServer did not exit after cancel")
	}
}

func TestStartAgentServer_PreCancelledContextClosesPreBoundListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srvCtx, closePreBound := WithPreBoundListener(ctx, ln)
	defer closePreBound()

	done := make(chan struct{})
	go func() {
		defer close(done)
		StartAgentServer(srvCtx, zap.NewNop(), 1, false, chi.NewRouter())
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAgentServer did not return promptly on pre-cancelled context")
	}

	// Pre-bound listener must be closed (not leaked) when ctx was already cancelled.
	rebound, rerr := net.Listen("tcp", addr)
	require.NoError(t, rerr, "pre-bound listener must be closed on pre-cancelled StartAgentServer")
	_ = rebound.Close()
}
