package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type boundPortsStubSvc struct {
	agent.Service
	proxyPort uint32
	dnsPort   uint32
}

func (s boundPortsStubSvc) BoundProxyPorts() (uint32, uint32) {
	return s.proxyPort, s.dnsPort
}

func TestHealthReportsBoundProxyAndDNSPorts(t *testing.T) {
	t.Run("reports non-zero bound ports", func(t *testing.T) {
		rec := httptest.NewRecorder()
		a := &Agent{
			logger: zap.NewNop(),
			svc:    boundPortsStubSvc{proxyPort: 61234, dnsPort: 61235},
		}
		a.Health(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get(models.AgentProxyPortHeader); got != "61234" {
			t.Fatalf("%s = %q, want %q", models.AgentProxyPortHeader, got, "61234")
		}
		if got := rec.Header().Get(models.AgentDNSPortHeader); got != "61235" {
			t.Fatalf("%s = %q, want %q", models.AgentDNSPortHeader, got, "61235")
		}
	})

	t.Run("omits headers when zero or unsupported", func(t *testing.T) {
		for _, svc := range []agent.Service{nil, boundPortsStubSvc{}} {
			rec := httptest.NewRecorder()
			a := &Agent{logger: zap.NewNop(), svc: svc}
			a.Health(rec, httptest.NewRequest(http.MethodGet, "/agent/health", nil))
			if got := rec.Header().Get(models.AgentProxyPortHeader); got != "" {
				t.Fatalf("%s = %q, want empty", models.AgentProxyPortHeader, got)
			}
			if got := rec.Header().Get(models.AgentDNSPortHeader); got != "" {
				t.Fatalf("%s = %q, want empty", models.AgentDNSPortHeader, got)
			}
		}
	})
}
