//go:build linux

package agent

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type runMemberCaptureProxy struct {
	startedProxy
	check func(ctx context.Context, pid int) bool
	ready func() bool
}

func (p *runMemberCaptureProxy) SetRunMemberChecker(fn func(ctx context.Context, pid int) bool) {
	p.check = fn
}

func (p *runMemberCaptureProxy) SetRunMemberReporterReady(fn func() bool) {
	p.ready = fn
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
	require.NotNil(t, p.ready, "agent.New must install SetRunMemberReporterReady on proxy")

	orig := ActiveHooks
	t.Cleanup(func() { ActiveHooks = orig })

	// No G1 reporter registered: fails closed and reports not ready.
	ActiveHooks = &AgentHook{}
	require.False(t, p.ready())
	require.False(t, p.check(context.Background(), appPID))

	// G1 context reporter on ActiveHooks holds only the app container's PID,
	// not a compose sidecar sharing netns+pid.
	ActiveHooks = &dockerCtxRunMemberHooks{
		held: map[int]uint64{appPID: appStart},
	}
	require.True(t, p.ready())
	require.True(t, p.check(context.Background(), appPID), "app container process in G1 cgroup must pass")
	require.False(t, p.check(context.Background(), sidecarPID), "sidecar outside app cgroup must fail closed")
	require.False(t, p.check(context.Background(), 0), "pid 0 must fail closed")
}

// The platform hooks (a.Hooks) are asked as well as ActiveHooks, and hooks
// that implement only the plain RunMemberReporter (HoldsInRun) are asked
// through it: the row above puts a context-aware reporter on ActiveHooks
// alone, so dropping the a.Hooks lookup or the HoldsInRun fallback passed it.
func TestDockerRunMemberCheckerAsksThePlatformHooksPlainReporter(t *testing.T) {
	appPID := os.Getpid()
	appStart, ok := procStart(appPID)
	require.True(t, ok)
	orig := ActiveHooks
	t.Cleanup(func() { ActiveHooks = orig })
	ActiveHooks = &AgentHook{}

	h := &runMemberHooks{held: map[int]uint64{appPID: appStart}}
	p := &runMemberCaptureProxy{}
	_ = New(zap.NewNop(), h, p, nil, nil, nil)
	require.NotNil(t, p.check, "agent.New must install SetRunMemberChecker on proxy")

	require.True(t, p.check(context.Background(), appPID), "a process the platform hooks hold in the run passes")
	sidecarPID := os.Getppid()
	require.False(t, p.check(context.Background(), sidecarPID), "one they do not hold fails closed")
	require.Equal(t, []int{appPID, sidecarPID}, h.asked, "each pid is asked of the platform hooks")
}

// holdsEveryPID is a reporter that holds every process: what the agent itself
// must still refuse is a pid no live process has.
type holdsEveryPID struct{ AgentHook }

func (*holdsEveryPID) HoldsInRunContext(context.Context, int, uint64) bool { return true }

// A listener owner that has exited is no member, whatever a reporter would say
// of its number: the agent reads its start time first and fails closed when
// there is none, so a dead pid is never relayed to.
func TestDockerRunMemberCheckerRefusesAnExitedOwner(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	dead := cmd.Process.Pid
	if _, alive := procStart(dead); alive {
		t.Skipf("pid %d of the exited helper was taken again", dead)
	}
	orig := ActiveHooks
	t.Cleanup(func() { ActiveHooks = orig })
	ActiveHooks = &holdsEveryPID{}

	p := &runMemberCaptureProxy{}
	_ = New(zap.NewNop(), nil, p, nil, nil, nil)
	require.NotNil(t, p.check)
	require.True(t, p.check(context.Background(), os.Getpid()), "a live process the reporter holds passes")
	require.False(t, p.check(context.Background(), dead), "an exited owner fails closed")
}
