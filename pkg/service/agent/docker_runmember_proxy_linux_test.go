//go:build linux

package agent

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type runMemberCaptureProxy struct {
	startedProxy
	check func(ctx context.Context, pid int) bool
}

func (p *runMemberCaptureProxy) SetRunMemberChecker(fn func(ctx context.Context, pid int) bool) {
	p.check = fn
}

type dockerCtxRunMemberHooks struct {
	AgentHook
	held map[int]uint64
}

func (h *dockerCtxRunMemberHooks) HoldsInRunContext(_ context.Context, pid int, start uint64) bool {
	s, ok := h.held[pid]
	return ok && s == start
}

func TestDockerAgentWiresRunMemberCheckerToProxy(t *testing.T) {
	appPID := os.Getpid()
	appStart, ok := procStart(appPID)
	require.True(t, ok)

	sidecarPID := os.Getppid()
	_, sidecarAlive := procStart(sidecarPID)
	require.True(t, sidecarAlive)

	p := &runMemberCaptureProxy{}
	_ = New(zap.NewNop(), nil, p, nil, nil, nil)
	require.NotNil(t, p.check, "agent.New must install SetRunMemberChecker on proxy")

	orig := ActiveHooks
	t.Cleanup(func() { ActiveHooks = orig })

	// No G1 reporter registered: fails closed.
	ActiveHooks = &AgentHook{}
	require.False(t, p.check(context.Background(), appPID))

	// G1 context reporter on ActiveHooks holds only the app container's PID,
	// not a compose sidecar sharing netns+pid.
	ActiveHooks = &dockerCtxRunMemberHooks{
		held: map[int]uint64{appPID: appStart},
	}
	require.True(t, p.check(context.Background(), appPID), "app container process in G1 cgroup must pass")
	require.False(t, p.check(context.Background(), sidecarPID), "sidecar outside app cgroup must fail closed")
	require.False(t, p.check(context.Background(), 0), "pid 0 must fail closed")
}
