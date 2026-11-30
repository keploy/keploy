package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type stripHeaderResponseWriter struct {
	http.ResponseWriter
	strip string
}

func (w *stripHeaderResponseWriter) WriteHeader(code int) {
	w.Header().Del(w.strip)
	w.ResponseWriter.WriteHeader(code)
}

func (w *stripHeaderResponseWriter) Write(b []byte) (int, error) {
	w.Header().Del(w.strip)
	return w.ResponseWriter.Write(b)
}

func TestStoreMocks_Admission422MapsToMockPayloadRefusal(t *testing.T) {
	t.Cleanup(func() { coreAgent.RegisterMockAdmission(nil) })

	for _, batched := range []bool{false, true} {
		proto := "stream"
		if batched {
			proto = "batched"
		}
		t.Run(proto, func(t *testing.T) {
			var abortCalls atomic.Int32
			ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, config.New())
			r := chi.NewRouter()
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path == "/agent/storemocks/abort" {
						abortCalls.Add(1)
					}
					if !batched && req.URL.Path == "/agent/health" {
						rw := &stripHeaderResponseWriter{ResponseWriter: w, strip: models.StoreMocksProtocolHeader}
						next.ServeHTTP(rw, req)
						return
					}
					next.ServeHTTP(w, req)
				})
			})
			routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
			srv := httptest.NewServer(r)
			t.Cleanup(srv.Close)

			conf := config.New()
			conf.Agent.AgentURI = srv.URL + "/agent"
			storeSession(t, conf.Agent.AgentURI, true)
			client := New(zap.NewNop(), nil, conf)

			// Seed initial corpus so we verify 422 leaves it intact.
			coreAgent.RegisterMockAdmission(nil)
			require.NoError(t, client.StoreMocks(context.Background(), []*models.Mock{
				{Name: "seed-mock", Kind: models.HTTP},
			}, nil))

			coreAgent.RegisterMockAdmission(func(m *models.Mock) error {
				if m.Name == "keyed-pg-mock" {
					return &coreAgent.MockAdmissionError{
						Mock: m.Name,
						Code: "redaction_key_absent",
						Err:  errors.New("agent does not hold key k-42"),
					}
				}
				return nil
			})

			err := client.StoreMocks(context.Background(), []*models.Mock{
				{Name: "ok-mock", Kind: models.HTTP},
				{Name: "keyed-pg-mock", Kind: models.PostgresV2},
			}, nil)
			require.Error(t, err)

			var refusal *models.MockPayloadRefusal
			require.True(t, errors.As(err, &refusal), "got %T: %v", err, err)
			require.Equal(t, "keyed-pg-mock", refusal.Mock)
			require.Equal(t, "redaction_key_absent", refusal.Code)
			require.EqualError(t, refusal.Err, "agent does not hold key k-42")

			stats, err := ag.MockStats(context.Background())
			require.NoError(t, err)
			require.Equal(t, 1, stats.Loaded, "agent must keep prior corpus on 422 refusal")
			if batched {
				require.Equal(t, int32(1), abortCalls.Load(), "batched client must abort staging session on 422")
			}
		})
	}
}

func TestStoreMocks_PreludeRunsBeforeUploadAndOnSessionReapply(t *testing.T) {
	for _, batched := range []bool{false, true} {
		proto := "stream"
		if batched {
			proto = "batched"
		}
		t.Run(proto, func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			var gotAuth []string
			var gotPostBody []byte

			ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, config.New())
			r := chi.NewRouter()
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					mu.Lock()
					switch {
					case req.URL.Path == "/agent/health":
						events = append(events, "health")
					case strings.HasPrefix(req.URL.Path, "/agent/storemocks"):
						events = append(events, "storemocks:"+req.URL.Path)
					}
					mu.Unlock()
					if !batched && req.URL.Path == "/agent/health" {
						rw := &stripHeaderResponseWriter{ResponseWriter: w, strip: models.StoreMocksProtocolHeader}
						next.ServeHTTP(rw, req)
						return
					}
					next.ServeHTTP(w, req)
				})
			})
			routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
			r.Get("/agent/redaction/needs", func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				events = append(events, "prelude:get")
				gotAuth = append(gotAuth, req.Header.Get("Authorization"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"kinds":["postgres"]}`))
			})
			r.Post("/agent/redaction/keys", func(w http.ResponseWriter, req *http.Request) {
				b, _ := io.ReadAll(req.Body)
				mu.Lock()
				events = append(events, "prelude:post")
				gotAuth = append(gotAuth, req.Header.Get("Authorization"))
				gotPostBody = b
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			})

			srv := httptest.NewServer(r)
			t.Cleanup(srv.Close)

			conf := config.New()
			conf.Agent.AgentURI = srv.URL + "/agent"
			storeSession(t, conf.Agent.AgentURI, true)
			client := New(zap.NewNop(), nil, conf)

			var preludeCalls atomic.Int32
			var seenFiltered, seenUnfiltered int
			var failPrelude atomic.Bool
			preludeErr := errors.New("prelude key push failed")

			client.SetStoreMocksPrelude(func(ctx context.Context, caller models.AgentCaller, filtered, unfiltered []*models.Mock) error {
				preludeCalls.Add(1)
				seenFiltered = len(filtered)
				seenUnfiltered = len(unfiltered)
				if failPrelude.Load() {
					return preludeErr
				}
				status, resp, err := caller.Call(ctx, http.MethodGet, "/redaction/needs", nil)
				if err != nil {
					return err
				}
				if status != http.StatusOK || !strings.Contains(string(resp), "postgres") {
					return errors.New("unexpected needs response")
				}
				status, _, err = caller.Call(ctx, http.MethodPost, "/redaction/keys", []byte(`{"kid":"k-1"}`))
				if err != nil {
					return err
				}
				if status != http.StatusOK {
					return errors.New("unexpected keys status")
				}
				return nil
			})

			// Pass one ConnectionFailure mock alongside real mocks to verify the
			// prelude runs AFTER models.AgentBound filtering.
			filtered := []*models.Mock{
				{Name: "m-http", Kind: models.HTTP},
				{Name: "m-cf", Kind: models.ConnectionFailure},
			}
			unfiltered := []*models.Mock{
				{Name: "m-pg", Kind: models.PostgresV2},
			}

			require.NoError(t, client.StoreMocks(context.Background(), filtered, unfiltered))
			require.Equal(t, int32(1), preludeCalls.Load())
			require.Equal(t, 1, seenFiltered, "prelude must see AgentBound-filtered mocks")
			require.Equal(t, 1, seenUnfiltered)

			mu.Lock()
			require.GreaterOrEqual(t, len(events), 3)
			require.Equal(t, "prelude:get", events[0], "prelude must run before probeStoreMocksCaps (/health)")
			require.Equal(t, "prelude:post", events[1])
			require.Equal(t, "health", events[2])
			wantAuth := "Bearer " + token.Session()
			for _, a := range gotAuth {
				require.Equal(t, wantAuth, a, "AgentCaller.Call must carry the client's bearer token")
			}
			require.Equal(t, `{"kid":"k-1"}`, string(gotPostBody))
			mu.Unlock()

			// Session reapply (compose agent restart) must invoke the prelude again.
			require.NoError(t, client.session().reapply(context.Background(), zap.NewNop()))
			require.Equal(t, int32(2), preludeCalls.Load(), "session reapply must run prelude again")

			// A failing prelude on reapply must fail the reapply loudly.
			failPrelude.Store(true)
			reapplyErr := client.session().reapply(context.Background(), zap.NewNop())
			require.Error(t, reapplyErr)
			require.True(t, errors.Is(reapplyErr, preludeErr))

			// A failing prelude on direct StoreMocks becomes StoreMocks's error and uploads nothing.
			mu.Lock()
			beforeLen := len(events)
			mu.Unlock()
			err := client.StoreMocks(context.Background(), filtered, unfiltered)
			require.ErrorIs(t, err, preludeErr)
			mu.Lock()
			require.Equal(t, beforeLen, len(events), "failing prelude must not probe or upload mocks")
			mu.Unlock()
		})
	}
}

func TestStoreMocksBatched_RestartReRunsPrelude(t *testing.T) {
	oldBase := storeMocksRetryBaseDelay
	storeMocksRetryBaseDelay = 0
	t.Cleanup(func() { storeMocksRetryBaseDelay = oldBase })

	var batchAttempts atomic.Int32
	var preludeCalls atomic.Int32

	ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, config.New())
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/agent/storemocks/batch" && batchAttempts.Add(1) == 1 {
				// Simulate agent restart losing the staging session on first batch.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(models.StoreMocksBatchResp{ErrorMsg: "staging session not found"})
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	conf := config.New()
	conf.Agent.AgentURI = srv.URL + "/agent"
	client := New(zap.NewNop(), nil, conf)
	client.SetStoreMocksPrelude(func(_ context.Context, _ models.AgentCaller, _, _ []*models.Mock) error {
		preludeCalls.Add(1)
		return nil
	})

	require.NoError(t, client.StoreMocks(context.Background(), []*models.Mock{{Name: "m-1", Kind: models.HTTP}}, nil))
	require.Equal(t, int32(2), preludeCalls.Load(), "batched upload restart must re-run prelude for the replacement agent")
}

func TestStoreMocks_NonJSON422DoesNotDecodeAsRefusalAndCallEdgeCases(t *testing.T) {
	if _, ok := decodeMockRefusal([]byte("not json")); ok {
		t.Fatal("non-JSON 422 must not decode as MockPayloadRefusal")
	}
	if _, ok := decodeMockRefusal([]byte("{}")); ok {
		t.Fatal("empty JSON 422 must not decode as MockPayloadRefusal")
	}

	// Nil config returns a clean error without panicking.
	nilClient := &AgentClient{}
	_, _, err := nilClient.Call(context.Background(), http.MethodGet, "/redaction/needs", nil)
	require.Error(t, err)

	// Path without leading slash and non-2xx status are handled cleanly.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/agent/redaction/needs", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	t.Cleanup(srv.Close)

	conf := config.New()
	conf.Agent.AgentURI = srv.URL + "/agent/"
	client := New(zap.NewNop(), nil, conf)
	status, body, err := client.Call(context.Background(), http.MethodGet, "redaction/needs", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, `{"error":"not found"}`, string(body))

	// A response exceeding maxAgentCallRespBody returns an error instead of silently truncating.
	oversizedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, maxAgentCallRespBody+1))
	}))
	t.Cleanup(oversizedSrv.Close)

	oversizedConf := config.New()
	oversizedConf.Agent.AgentURI = oversizedSrv.URL + "/agent"
	oversizedClient := New(zap.NewNop(), nil, oversizedConf)
	status, body, err = oversizedClient.Call(context.Background(), http.MethodGet, "/redaction/needs", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
	require.Equal(t, http.StatusOK, status)
	require.Nil(t, body)
}
