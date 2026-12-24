package mock

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type mockExactProberStub struct {
	Instrumentation
	supported     bool
	probeErr      error
	failFirstN    int
	version       string
	startupHealth http.Header
	probes        int
}

func (s *mockExactProberStub) SupportsExactServing(_ context.Context) (bool, error) {
	s.probes++
	if s.failFirstN > 0 && s.probes <= s.failFirstN {
		return false, s.probeErr
	}
	if s.failFirstN == 0 && s.probeErr != nil {
		return false, s.probeErr
	}
	return s.supported, nil
}

func (s *mockExactProberStub) AgentVersion() string { return s.version }

func (s *mockExactProberStub) TakeStartupHealth() http.Header {
	h := s.startupHealth
	s.startupHealth = nil
	return h
}

type mockNoProberStub struct{ Instrumentation }

func TestResolveMockReplayExactMatching(t *testing.T) {
	origDelay := mockReplayExactProbeRetryDelay
	mockReplayExactProbeRetryDelay = time.Millisecond
	t.Cleanup(func() { mockReplayExactProbeRetryDelay = origDelay })

	t.Run("old agent without header logs WARN and returns false", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		p := &mockExactProberStub{supported: false}
		m := &mockService{logger: zap.New(core), instrumentation: p}
		got, err := m.resolveMockReplayExactMatching(context.Background(), "set-0")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got {
			t.Fatal("exactMatching = true for old agent, want false")
		}
		entries := logs.FilterMessage("The keploy agent is older than this keploy, so calls were matched as in the earlier release. Update the agent to get strict matching.").All()
		if len(entries) != 1 || entries[0].Level != zap.WarnLevel {
			t.Fatalf("got %d WARN entries, want 1: %+v", len(entries), entries)
		}
	})

	t.Run("strict agent advertising header returns true with no warning", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		p := &mockExactProberStub{supported: true, version: "v3.13.24"}
		m := &mockService{logger: zap.New(core), instrumentation: p}
		got, err := m.resolveMockReplayExactMatching(context.Background(), "set-0")
		if err != nil || !got {
			t.Fatalf("got = (%v, %v), want (true, nil)", got, err)
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected logs for strict agent: %+v", logs.All())
		}
	})

	t.Run("persistent probe error retries and returns error", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		p := &mockExactProberStub{probeErr: context.DeadlineExceeded}
		m := &mockService{logger: zap.New(core), instrumentation: p}
		got, err := m.resolveMockReplayExactMatching(context.Background(), "set-0")
		if !errors.Is(err, context.DeadlineExceeded) || got {
			t.Fatalf("got = (%v, %v), want (false, DeadlineExceeded)", got, err)
		}
		if !strings.Contains(err.Error(), "stopping the run") {
			t.Fatalf("err = %q, want \"stopping the run\"", err.Error())
		}
		if p.probes != mockReplayExactProbeMaxAttempts {
			t.Fatalf("probes = %d, want %d", p.probes, mockReplayExactProbeMaxAttempts)
		}
	})

	t.Run("transient probe error recovers on retry", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		p := &mockExactProberStub{supported: true, probeErr: errors.New("503"), failFirstN: 2}
		m := &mockService{logger: zap.New(core), instrumentation: p}
		got, err := m.resolveMockReplayExactMatching(context.Background(), "set-0")
		if err != nil || !got {
			t.Fatalf("got = (%v, %v), want (true, nil)", got, err)
		}
		if p.probes != 3 {
			t.Fatalf("probes = %d, want 3", p.probes)
		}
	})

	t.Run("startupHealth avoids extra probe", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		p := &mockExactProberStub{
			supported:     false,
			startupHealth: http.Header{models.ExactServingAckHeader: []string{models.ExactServingAckV1}},
		}
		m := &mockService{logger: zap.New(core), instrumentation: p}
		got, err := m.resolveMockReplayExactMatching(context.Background(), "set-0")
		if err != nil || !got || p.probes != 0 || logs.Len() != 0 {
			t.Fatalf("got=(%v,%v) probes=%d logs=%d", got, err, p.probes, logs.Len())
		}
	})

	t.Run("missing prober logs INFO and assumes exact", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		m := &mockService{logger: zap.New(core), instrumentation: &mockNoProberStub{}}
		got, err := m.resolveMockReplayExactMatching(context.Background(), "set-0")
		if err != nil || !got {
			t.Fatalf("got = (%v, %v), want (true, nil)", got, err)
		}
		entries := logs.FilterMessage("instrumentation does not expose exact-serving health probe; assuming exact serving for mock replay").All()
		if len(entries) != 1 || entries[0].Level != zap.InfoLevel {
			t.Fatalf("got %d INFO entries, want 1: %+v", len(entries), entries)
		}
	})
}
