package cli

import (
	"net/netip"
	"syscall"
	"testing"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/service/agent"
)

type replayNamer struct{}

func (replayNamer) NameReplayedCaller(syscall.RawConn, string, netip.AddrPort) bool { return true }

// namingService is an agent service that names replayed callers with n.
type namingService struct {
	agent.Service
	n coreAgent.ReplayCallerNamer
}

func (s namingService) ReplayCallerNamer() coreAgent.ReplayCallerNamer { return s.n }

// The agent command hands its server the service's namer, the one in test
// mode that can name a replayed call's caller, and none for a service that
// has none (an embedder's) or says none (not in test mode).
func TestTheAgentServerIsHandedTheServicesReplayCallerNamer(t *testing.T) {
	if n := replayCallerNamer(namingService{n: replayNamer{}}); n == nil {
		t.Fatal("the service's namer was not handed on")
	}
	if n := replayCallerNamer(namingService{}); n != nil {
		t.Fatalf("a service that says no namer handed on %v", n)
	}
	type plain struct{ agent.Service }
	if n := replayCallerNamer(plain{}); n != nil {
		t.Fatalf("a service with no namer handed on %v", n)
	}
}
