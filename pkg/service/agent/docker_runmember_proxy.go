package agent

import (
	"context"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
)

// runMemberCheckerSetter is implemented by a proxy that verifies, in Docker
// mock mode, whether a local listener's owning PID belongs to the app
// container's run membership (G1 cgroup check).
type runMemberCheckerSetter interface {
	SetRunMemberChecker(func(ctx context.Context, pid int) bool)
}

// runMemberContextReporter matches coreAgent.RunMemberContextReporter
// structurally so the Docker self-call membership gate works against G1's
// context-aware hook (HoldsInRunContext) as well as RunMemberReporter.
type runMemberContextReporter interface {
	HoldsInRunContext(ctx context.Context, pid int, start uint64) bool
}

// holdsProcessInRun reports whether live process pid belongs to the run's
// membership via the registered run-membership hooks (a.Hooks or ActiveHooks,
// such as Docker G1 cgroup membership). Fails closed when no reporter is
// registered or pid is not alive.
func (a *Agent) holdsProcessInRun(ctx context.Context, pid int) bool {
	if pid <= 0 {
		return false
	}
	start, alive := procStart(pid)
	if !alive {
		return false
	}
	for _, h := range []any{a.Hooks, ActiveHooks} {
		if h == nil {
			continue
		}
		if r, ok := h.(runMemberContextReporter); ok {
			if r.HoldsInRunContext(ctx, pid, start) {
				return true
			}
			continue
		}
		if r, ok := h.(coreAgent.RunMemberReporter); ok {
			if r.HoldsInRun(pid, start) {
				return true
			}
		}
	}
	return false
}
