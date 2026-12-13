package http_test

// GetPIDMapRefusals must tell an agent that ANSWERS "no insert was refused"
// from one that cannot answer at all.
//
// `keploy mock record|replay` and `keploy test` fail a session in which the
// count grew (the kernel refused a process a place in the agent's PID map, so
// its calls were not intercepted) and pass one in which it did not. An agent
// older than GET /agent/pidmaps (404), or one whose hooks do not count (501),
// must therefore not read as a count of zero, which would vouch for a capture
// nobody checked; nor as a failure, which would fail every run against it. It
// reads as models.ErrPIDMapRefusalsUnsupported: "unknown".

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/pkg/service/mock"
	"go.keploy.io/server/v3/pkg/service/record"
	"go.keploy.io/server/v3/pkg/service/replay"
	"go.uber.org/zap"
)

// pidMapSvc is an agent service that answers only PIDMapRefusals. The embedded
// nil interface satisfies the type; any other call would panic.
type pidMapSvc struct {
	agentsvc.Service
	refusals models.PIDMapRefusals
	err      error
}

func (s pidMapSvc) PIDMapRefusals(context.Context) (models.PIDMapRefusals, error) {
	return s.refusals, s.err
}

// agentWith serves the agent's real routes over svc.
func agentWith(t *testing.T, svc agentsvc.Service) string {
	t.Helper()
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, svc, zap.NewNop())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL + "/agent"
}

// The client and the agent's own route agree: what the hooks counted is what
// the CLI reads, field for field.
func TestGetPIDMapRefusalsReadsWhatTheAgentCounted(t *testing.T) {
	for _, want := range []models.PIDMapRefusals{
		{TargetCapacity: 10240, ExcludedCapacity: 10240}, // none refused
		{Target: 271, Excluded: 3, LastTargetTGID: 1481467, TargetCapacity: 10240, ExcludedCapacity: 10240},
	} {
		got, err := newClient(t, agentWith(t, pidMapSvc{refusals: want})).GetPIDMapRefusals(context.Background())
		if err != nil {
			t.Fatalf("an agent that counts must answer: %v", err)
		}
		if got != want {
			t.Fatalf("read %+v, want %+v", got, want)
		}
	}
}

func TestGetPIDMapRefusalsFromAnAgentThatCannotCountIsUnknown(t *testing.T) {
	older := httptest.NewServer(http.NotFoundHandler()) // an agent older than the route
	defer older.Close()
	for _, tc := range []struct {
		name     string
		agentURI string
	}{
		{"an agent older than the route (404)", older.URL + "/agent"},
		{"an agent whose service has no count (501)", agentWith(t, struct{ agentsvc.Service }{})},
		{"an agent whose hooks do not count (501)", agentWith(t, pidMapSvc{err: models.ErrPIDMapRefusalsUnsupported})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newClient(t, tc.agentURI).GetPIDMapRefusals(context.Background())
			if err == nil {
				t.Fatalf("read %+v from an agent that cannot count: a usable zero would vouch for a capture nobody checked", got)
			}
			if !errors.Is(err, models.ErrPIDMapRefusalsUnsupported) {
				t.Fatalf("want ErrPIDMapRefusalsUnsupported, so that the session is left as it was; got %v", err)
			}
		})
	}
}

// A read the agent could not make is a real failure, which the CLI warns
// about; were it "unsupported" too, a broken counter would go by at Debug.
func TestGetPIDMapRefusalsKeepsARealFailureAnError(t *testing.T) {
	uri := agentWith(t, pidMapSvc{err: errors.New("read pid_map_insert_failures[target_namespace_pids]: bad file descriptor")})
	got, err := newClient(t, uri).GetPIDMapRefusals(context.Background())
	if err == nil {
		t.Fatalf("read %+v from an agent whose read failed", got)
	}
	if errors.Is(err, models.ErrPIDMapRefusalsUnsupported) {
		t.Fatalf("a failed read is not \"this agent cannot count\": %v", err)
	}
}

// The CLI's agent client is what each command's PID-map check type-asserts
// for: were the method renamed, every check would quietly turn itself off.
func TestTheAgentClientServesEveryPIDMapCheck(t *testing.T) {
	c := newClient(t, agentWith(t, pidMapSvc{}))
	var _ mock.PIDMapReader = c
	var _ replay.PIDMapReader = c
	var _ record.CaptureLossReader = c
	var _ replay.CaptureLossReader = c
}

// lossAgentSvc counts capture losses, for the client's round trip.
type lossAgentSvc struct {
	pidMapSvc
	losses models.CaptureLosses
	err    error
}

func (s lossAgentSvc) CaptureLosses(context.Context) (models.CaptureLosses, error) {
	return s.losses, s.err
}

// Under the proven switch a read of the counts names the agent process that
// answered it, the counts being that process's from its start; with the
// switch off the agent names none, and the read says so ("").
func TestACaptureLossReadNamesTheAgentThatAnsweredIt(t *testing.T) {
	want := models.CaptureLosses{{Kind: models.CaptureLossPIDMap, Count: 1, What: "pid 41"}}
	t.Setenv(provenswitch.Env, "1")
	got, agent, err := newClient(t, agentWith(t, lossAgentSvc{losses: want})).GetCaptureLossesAndAgent(context.Background())
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], want[0]) || agent == "" {
		t.Fatalf("read %+v from agent %q, %v; want %+v from a named agent process", got, agent, err, want)
	}
	again, other, err := newClient(t, agentWith(t, lossAgentSvc{losses: want})).GetCaptureLossesAndAgent(context.Background())
	if err != nil || len(again) != 1 || other != agent {
		t.Fatalf("a second router of the same process: %+v from %q, %v; want the same process, %q", again, other, err, agent)
	}
	t.Setenv(provenswitch.Env, "")
	if _, agent, err := newClient(t, agentWith(t, lossAgentSvc{losses: want})).GetCaptureLossesAndAgent(context.Background()); err != nil || agent != "" {
		t.Fatalf("the switch off: agent %q, %v; want none named", agent, err)
	}
}

// The client reads what the agent counted, field for field; an agent older
// than the route (404) or one that cannot count (501) is "unknown"; a 500 is
// an error that is not.
func TestGetCaptureLossesReadsWhatTheAgentCounted(t *testing.T) {
	want := models.CaptureLosses{{Kind: models.CaptureLossSTARTTLS, Count: 1, What: "a TLS upgrade the parser asked for"}}
	got, err := newClient(t, agentWith(t, lossAgentSvc{losses: want})).GetCaptureLosses(context.Background())
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], want[0]) {
		t.Fatalf("read %+v, %v; want %+v", got, err, want)
	}
	if got, err := newClient(t, agentWith(t, lossAgentSvc{})).GetCaptureLosses(context.Background()); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nothing lost: %+v, %v; want an empty list", got, err)
	}
	if _, err := newClient(t, agentWith(t, lossAgentSvc{err: models.ErrCaptureLossesUnsupported})).GetCaptureLosses(context.Background()); !errors.Is(err, models.ErrCaptureLossesUnsupported) {
		t.Fatalf("an agent that cannot count: %v", err)
	}
	if _, err := newClient(t, agentWith(t, lossAgentSvc{err: errors.New("bad file descriptor")})).GetCaptureLosses(context.Background()); err == nil || errors.Is(err, models.ErrCaptureLossesUnsupported) {
		t.Fatalf("a failed read: %v, want an error that is not 'unsupported'", err)
	}
	older := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(older.Close)
	if _, err := newClient(t, older.URL+"/agent").GetCaptureLosses(context.Background()); !errors.Is(err, models.ErrCaptureLossesUnsupported) {
		t.Fatalf("an agent older than the route: %v", err)
	}
}

type finalDrainingHooks struct {
	coreAgent.Hooks
	mu    sync.Mutex
	flags []bool
}

func (h *finalDrainingHooks) DrainCaptureLosses(ctx context.Context) error {
	h.mu.Lock()
	h.flags = append(h.flags, coreAgent.IsFinalCaptureLossRead(ctx))
	h.mu.Unlock()
	return nil
}

func (h *finalDrainingHooks) CaptureLosses() models.CaptureLosses { return nil }

func (h *finalDrainingHooks) recorded() []bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]bool(nil), h.flags...)
}

type finalDrainingReporter struct {
	mu    sync.Mutex
	flags []bool
}

func (r *finalDrainingReporter) DrainCaptureLosses(ctx context.Context) error {
	r.mu.Lock()
	r.flags = append(r.flags, coreAgent.IsFinalCaptureLossRead(ctx))
	r.mu.Unlock()
	return nil
}

func (r *finalDrainingReporter) CaptureLosses() models.CaptureLosses { return nil }

func (r *finalDrainingReporter) recorded() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.flags...)
}

func TestGetCaptureLossesPropagatesFinalFlagToDrainer(t *testing.T) {
	hooks := &finalDrainingHooks{}
	extra := &finalDrainingReporter{}
	t.Cleanup(coreAgent.RegisterCaptureLossReporter(extra))

	svc := agentsvc.New(zap.NewNop(), hooks, nil, nil, nil, &config.Config{})
	client := newClient(t, agentWith(t, svc))

	if _, err := client.GetCaptureLosses(context.Background()); err != nil {
		t.Fatalf("mid-run GetCaptureLosses failed: %v", err)
	}
	if _, err := client.GetCaptureLosses(coreAgent.WithFinalCaptureLossRead(context.Background())); err != nil {
		t.Fatalf("final GetCaptureLosses failed: %v", err)
	}
	if _, _, err := client.GetCaptureLossesAndAgent(context.Background()); err != nil {
		t.Fatalf("second mid-run GetCaptureLossesAndAgent failed: %v", err)
	}
	if _, _, err := client.GetCaptureLossesAndAgent(coreAgent.WithFinalCaptureLossRead(context.Background())); err != nil {
		t.Fatalf("final GetCaptureLossesAndAgent failed: %v", err)
	}

	want := []bool{false, true, false, true}
	if got := hooks.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("hooks DrainCaptureLosses final flags = %v, want %v", got, want)
	}
	if got := extra.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registered reporter DrainCaptureLosses final flags = %v, want %v", got, want)
	}
}

type finalDrainStubProxy struct {
	coreAgent.Proxy
}

func (finalDrainStubProxy) Record(context.Context, chan<- *models.Mock, models.OutgoingOptions) error {
	return nil
}

func TestGetUnchargedCaptureLossesPropagatesFinalFlagToDrainer(t *testing.T) {
	hooks := &finalDrainingHooks{}
	extra := &finalDrainingReporter{}
	t.Cleanup(coreAgent.RegisterCaptureLossReporter(extra))

	svc := agentsvc.New(zap.NewNop(), hooks, finalDrainStubProxy{}, nil, nil, &config.Config{})
	if _, err := svc.GetOutgoing(context.Background(), models.OutgoingOptions{}); err != nil {
		t.Fatalf("GetOutgoing failed to start session: %v", err)
	}
	client := newClient(t, agentWith(t, svc))

	if _, err := client.GetUnchargedCaptureLosses(context.Background()); err != nil {
		t.Fatalf("mid-run GetUnchargedCaptureLosses failed: %v", err)
	}
	if _, err := client.GetUnchargedCaptureLosses(coreAgent.WithFinalCaptureLossRead(context.Background())); err != nil {
		t.Fatalf("final GetUnchargedCaptureLosses failed: %v", err)
	}

	// First drain is GetOutgoing's baseline mark (non-final), followed by the
	// non-final and final GetUnchargedCaptureLosses calls.
	want := []bool{false, false, true}
	if got := hooks.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("hooks DrainCaptureLosses final flags = %v, want %v", got, want)
	}
	if got := extra.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registered reporter DrainCaptureLosses final flags = %v, want %v", got, want)
	}
}
