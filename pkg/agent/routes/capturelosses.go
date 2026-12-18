package routes

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/render"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
)

// captureLossReader is the agent service's count of every kind of capture
// loss it can see (models.CaptureLosses).
type captureLossReader interface {
	CaptureLosses(ctx context.Context) (models.CaptureLosses, error)
}

// unchargedLossReader is the agent service's count of what it could not
// capture since the run began that no test was charged with.
type unchargedLossReader interface {
	UnchargedCaptureLosses(ctx context.Context) (models.CaptureLosses, error)
}

// ownedLossTaker is the agent service's take of the losses a test whose end
// was cut short owned, by test.
type ownedLossTaker interface {
	TakeOwnedCaptureLosses(ctx context.Context) ([]models.OwnedCaptureLoss, error)
}

// HandleOwnedCaptureLosses answers POST /agent/capturelosses/owned: the
// losses a test whose end was cut short owned, each taken once
// (models.OwnedCaptureLoss). 501 from an agent that has none to tell apart:
// its counts hold every loss.
func (a *Agent) HandleOwnedCaptureLosses(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s, ok := a.svc.(ownedLossTaker)
	if !ok {
		render.Status(r, http.StatusNotImplemented)
		render.JSON(w, r, map[string]string{"error": models.ErrCaptureLossesUnsupported.Error()})
		return
	}
	owned, err := s.TakeOwnedCaptureLosses(r.Context())
	if err != nil {
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	}
	if owned == nil {
		owned = []models.OwnedCaptureLoss{}
	}
	render.Status(r, http.StatusOK)
	render.JSON(w, r, owned)
}

// captureLossDrainer is the agent service's wait until the proxy has counted
// the close of every connection whose application end has ended.
type captureLossDrainer interface {
	DrainCaptureLosses(ctx context.Context) error
}

// HandleDrainCaptureLosses answers POST /agent/capturelosses/drain once the
// proxy has counted the close of every connection whose application end has
// ended (204), or with why it could not (500): keploy test's set end asks,
// once the set's application has stopped, before it reads the set's losses.
// 501 from an agent that does not drain.
func (a *Agent) HandleDrainCaptureLosses(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s, ok := a.svc.(captureLossDrainer)
	if !ok {
		render.Status(r, http.StatusNotImplemented)
		render.JSON(w, r, map[string]string{"error": models.ErrCaptureLossesUnsupported.Error()})
		return
	}
	if err := s.DrainCaptureLosses(r.Context()); err != nil {
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleUnchargedCaptureLosses answers GET /agent/capturelosses/uncharged:
// what the agent could not capture since the run began that no test's end
// charged, by kind (what was lost after the last test ended). When the query
// sets final=1 (coreAgent.FinalCaptureLossReadQuery), the request context is
// marked with coreAgent.WithFinalCaptureLossRead so a drainer may run a
// bounded barrier and add named losses to the returned counts; drainers must
// tolerate a repeated GET because net/http can replay an idempotent GET on a
// reused connection. 501 from an agent that cannot count, as
// HandleCaptureLosses.
func (a *Agent) HandleUnchargedCaptureLosses(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s, ok := a.svc.(unchargedLossReader)
	if !ok {
		render.Status(r, http.StatusNotImplemented)
		render.JSON(w, r, map[string]string{"error": models.ErrCaptureLossesUnsupported.Error()})
		return
	}
	ctx := r.Context()
	if r.URL.Query().Get(coreAgent.FinalCaptureLossReadQuery) == "1" {
		ctx = coreAgent.WithFinalCaptureLossRead(ctx)
	}
	losses, err := s.UnchargedCaptureLosses(ctx)
	switch {
	case errors.Is(err, models.ErrCaptureLossesUnsupported):
		render.Status(r, http.StatusNotImplemented)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	case err != nil:
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	}
	if losses == nil {
		losses = models.CaptureLosses{}
	}
	render.Status(r, http.StatusOK)
	render.JSON(w, r, losses)
}

// HandleCaptureLosses answers GET /agent/capturelosses: the calls the agent
// intercepted and could not record or mock, and the processes it could not
// track, by kind, each counted since it started. Mid-run reads take nothing
// away and are safe to poll. When the query sets final=1
// (coreAgent.FinalCaptureLossReadQuery), a drainer may run a bounded barrier
// and add named losses to its counts; drainers must tolerate a repeated GET
// because net/http can replay an idempotent GET on a reused connection. An
// agent that cannot count answers 501, never 200 with nothing: a caller fails
// a test on a loss, and must tell "none" from "cannot say".
func (a *Agent) HandleCaptureLosses(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s, ok := a.svc.(captureLossReader)
	if !ok {
		render.Status(r, http.StatusNotImplemented)
		render.JSON(w, r, map[string]string{"error": models.ErrCaptureLossesUnsupported.Error()})
		return
	}
	ctx := r.Context()
	if r.URL.Query().Get(coreAgent.FinalCaptureLossReadQuery) == "1" {
		ctx = coreAgent.WithFinalCaptureLossRead(ctx)
	}
	losses, err := s.CaptureLosses(ctx)
	switch {
	case errors.Is(err, models.ErrCaptureLossesUnsupported):
		render.Status(r, http.StatusNotImplemented)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	case err != nil:
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	}
	if losses == nil {
		losses = models.CaptureLosses{}
	}
	render.Status(r, http.StatusOK)
	render.JSON(w, r, losses)
}
