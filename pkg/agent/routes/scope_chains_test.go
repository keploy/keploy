package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type chainsSvc struct {
	workerSvc
	chains *[]string
	err    error
}

func (s chainsSvc) SetScopeChains(_ context.Context, chains []string) error {
	if s.err != nil {
		return s.err
	}
	*s.chains = chains
	s.order = append(s.order, "chains")
	return nil
}

func TestScopeTableCarriesChainedSeries(t *testing.T) {
	post := func(svc agent.Service, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		(&Agent{logger: zap.NewNop(), svc: svc}).HandleScopeTable(rec, httptest.NewRequest(http.MethodPost, "/agent/scope/table", strings.NewReader(body)))
		return rec
	}
	served := func(rec *httptest.ResponseRecorder) []string {
		t.Helper()
		var ack models.ScopeTableResp
		if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
			t.Fatalf("decode ack: %v", err)
		}
		return ack.Served
	}

	t.Setenv(provenswitch.Env, "1")
	ps := &poolSvc{}
	var got []string
	svc := chainsSvc{workerSvc: workerSvc{ps}, chains: &got}

	rec := post(svc, `{"mappings":{"o::TestA":[]},"pool":{"o":["m1","m2"]},"worker":{"o":["m1","m2"]},"chains":["touch/-/1"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if !slices.Equal(got, []string{"touch/-/1"}) {
		t.Fatalf("installed chains = %v, want [touch/-/1]", got)
	}
	if !slices.Contains(served(rec), models.ScopeTableServedChains) {
		t.Fatalf("served = %v, want %q included", served(rec), models.ScopeTableServedChains)
	}
	if !slices.Equal(ps.order, []string{"windows", "worker", "chains", "pool"}) {
		t.Fatalf("install order = %v, want chains before pool", ps.order)
	}

	// Empty chains clears previous set's chains.
	ps = &poolSvc{}
	svc = chainsSvc{workerSvc: workerSvc{ps}, chains: &got}
	rec = post(svc, `{"mappings":{"o::TestA":[]},"pool":{"o":[]}}`)
	if rec.Code != http.StatusOK || len(got) != 0 {
		t.Fatalf("empty chains: code=%d got=%v, want 200 and empty", rec.Code, got)
	}

	// Error from SetScopeChains returns 500 before installing pool.
	ps = &poolSvc{}
	svc = chainsSvc{workerSvc: workerSvc{ps}, chains: &got, err: errors.New("proxy cannot serve chains")}
	rec = post(svc, `{"mappings":{"o::TestA":[]},"pool":{"o":[]},"chains":["touch/-/1"]}`)
	if rec.Code != http.StatusInternalServerError || slices.Contains(ps.order, "pool") {
		t.Fatalf("SetScopeChains error status=%d order=%v, want 500 before pool", rec.Code, ps.order)
	}

	// Service without scopeChainsSetter refuses non-empty chains (501) and accepts empty (200).
	rec = post(workerSvc{&poolSvc{}}, `{"mappings":{"o::TestA":[]},"pool":{"o":[]},"chains":["touch/-/1"]}`)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported chains status = %d, want 501", rec.Code)
	}
	rec = post(workerSvc{&poolSvc{}}, `{"mappings":{"o::TestA":[]},"pool":{"o":[]}}`)
	if rec.Code != http.StatusOK || slices.Contains(served(rec), models.ScopeTableServedChains) {
		t.Fatalf("unsupported empty chains: code=%d served=%v", rec.Code, served(rec))
	}

	// With KEPLOY_PROVEN off, non-empty chains must be refused fail-closed
	// rather than silently degrading to plain series (both with and without
	// background mocks), while an empty chains table clears stale chains.
	t.Setenv(provenswitch.Env, "")
	got = []string{"stale/-/1:chain"}
	ps = &poolSvc{}
	svc = chainsSvc{workerSvc: workerSvc{ps}, chains: &got}
	rec = post(svc, `{"mappings":{"o::TestA":[]},"pool":{"o":["m1","m2"]},"worker":{"o":["m1","m2"]},"background":["m1","m2"],"chains":["touch/-/1:chain"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("proven-off non-empty chains with background: status = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	rec = post(svc, `{"mappings":{"o::TestA":[]},"chains":["touch/-/1:chain"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("proven-off non-empty chains without background: status = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	rec = post(svc, `{"mappings":{"o::TestA":[]},"pool":{"o":["m1"]},"worker":{"o":["m1"]},"background":["m1"]}`)
	if rec.Code != http.StatusOK || len(got) != 0 {
		t.Fatalf("proven-off empty chains with background: status=%d got=%v, want 200 and cleared", rec.Code, got)
	}
}
