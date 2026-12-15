package http

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// Compose stops keploy's agent in a retry of the bring-up and starts it again.
// The agent that goes ends each stream its client does not hold with the end
// marker (StartAgentServer), which the client had not asked for: the streams
// must go on with the agent compose starts, as they do when the agent is cut.
func TestAnAgentComposeStopsWithEndMarkersDoesNotEndTheStreams(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "without_token", token: ""},
		{name: "with_round_token", token: "round-compose-retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			conns := map[string]int{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				conns[req.URL.Path]++
				n := conns[req.URL.Path]
				mu.Unlock()
				switch req.URL.Path {
				case "/agent/outgoing":
					e := gob.NewEncoder(w)
					_ = e.Encode(models.Mock{Name: fmt.Sprintf("mock-%d", n), Kind: models.HTTP})
					_ = e.Encode(models.Mock{Kind: models.StreamEndKind})
				case "/agent/incoming":
					mw := multipart.NewWriter(w)
					w.Header().Set("Content-Type", "multipart/mixed; boundary="+mw.Boundary())
					part := func(name string, v any) {
						h := textproto.MIMEHeader{}
						h.Set("Content-Disposition", `form-data; name="`+name+`"`)
						h.Set("Content-Type", "application/json")
						p, _ := mw.CreatePart(h)
						_ = json.NewEncoder(p).Encode(v)
					}
					part("metadata", models.TestCase{Name: fmt.Sprintf("test-%d", n)})
					part("delimiter", struct{}{})
					part(models.StreamEndPart, models.StreamEndSummary{TestCasesSent: 1})
					_ = mw.Close()
				case "/agent/mappings":
					e := json.NewEncoder(w)
					_ = e.Encode(models.TestMockMapping{TestName: fmt.Sprintf("mapping-%d", n)})
					_ = e.Encode(models.TestMockMapping{StreamEnd: true})
				case "/agent/health":
					w.WriteHeader(http.StatusOK)
				default:
					_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				}
			}))
			t.Cleanup(srv.Close)

			cfg := &config.Config{}
			cfg.Agent.AgentURI = srv.URL + "/agent"
			client := New(zap.NewNop(), nil, cfg)
			storeSession(t, cfg.Agent.AgentURI, true)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			grp, gctx := errgroup.WithContext(ctx)
			gctx = context.WithValue(gctx, models.ErrGroupKey, grp)
			if tc.token != "" {
				gctx = models.WithStreamEndToken(gctx, tc.token)
			}

			outgoing, err := client.GetOutgoing(gctx, models.OutgoingOptions{})
			if err != nil {
				t.Fatal(err)
			}
			incoming, err := client.GetIncoming(gctx, models.IncomingOptions{})
			if err != nil {
				t.Fatal(err)
			}
			mappings, err := client.GetMappings(gctx, models.IncomingOptions{})
			if err != nil {
				t.Fatal(err)
			}

			if m, ok := <-outgoing; !ok || m.Name != "mock-1" {
				t.Fatalf("first mock %+v (ok=%v)", m, ok)
			}
			if got, ok := <-incoming; !ok || got.Name != "test-1" {
				t.Fatalf("first test case %+v (ok=%v)", got, ok)
			}
			if mp, ok := <-mappings; !ok || mp.TestName != "mapping-1" {
				t.Fatalf("first mapping %+v (ok=%v)", mp, ok)
			}

			time.Sleep(200 * time.Millisecond) // allow unasked markers to be read
			if err := client.session().reapply(gctx, zap.NewNop()); err != nil {
				t.Fatal(err)
			}

			if m, ok := <-outgoing; !ok || m.Name != "mock-2" {
				t.Errorf("no mock from restarted agent: stream ended early (open=%v)", ok)
			}
			if got, ok := <-incoming; !ok || got.Name != "test-2" {
				t.Errorf("no test case from restarted agent: stream ended early (open=%v)", ok)
			}
			if mp, ok := <-mappings; !ok || mp.TestName != "mapping-2" {
				t.Errorf("no mapping from restarted agent: stream ended early (open=%v)", ok)
			}

			if tc.token != "" {
				// Once this client asks the agent to end the round, the next
				// markers terminate the streams cleanly and ForgetRecordingEnd
				// deletes the token from endsAsked.
				if err := client.EndRecordingStreams(ctx, tc.token); err != nil {
					t.Fatalf("EndRecordingStreams: %v", err)
				}
				if !client.endAsked(gctx) {
					t.Fatal("endAsked = false after EndRecordingStreams")
				}
				if err := client.session().reapply(gctx, zap.NewNop()); err != nil {
					t.Fatal(err)
				}
				for range outgoing {
				}
				for range incoming {
				}
				for range mappings {
				}
				if !client.StreamEnded(models.MockStream) || !client.StreamEnded(models.TestCaseStream) || !client.StreamEnded(models.MappingStream) {
					t.Fatalf("StreamEnded after asked end: mock=%v tc=%v map=%v",
						client.StreamEnded(models.MockStream), client.StreamEnded(models.TestCaseStream), client.StreamEnded(models.MappingStream))
				}
				client.ForgetRecordingEnd(tc.token)
				if client.endAsked(gctx) {
					t.Fatal("endAsked = true after ForgetRecordingEnd; token leaked in endsAsked")
				}
			}

			client.session().end()
		})
	}
}
