//go:build linux

// Linux only, as the wire rows it builds on (wireAgent, scope_proven_test.go).

package agent

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

// runMemberHooks hold the run's processes themselves
// (coreAgent.RunMemberReporter, Windows's job object): held is each process
// they hold, by pid, with its creation time; asked is each pid the agent
// asked about, in order.
type runMemberHooks struct {
	countHooks
	held  map[int]uint64
	asked []int
}

func (h *runMemberHooks) HoldsInRun(pid int, start uint64) bool {
	h.asked = append(h.asked, pid)
	s, ok := h.held[pid]
	return ok && s == start
}

// A claim from a process that does not descend from keploy's client (on
// Windows, one whose parent exited cuts its chain) is taken when the hooks
// hold that process in the run, by its creation time. One they hold under
// another creation time (a later process on its number) is refused, and so is
// one they do not hold. A process that descends from the client is the run's
// without asking.
func TestAClaimTheHooksHoldInTheRunIsTakenWhereverItsChainWasCut(t *testing.T) {
	stranger := os.Getppid() // descends from no process of the run
	start, ok := procStart(stranger)
	require.True(t, ok)
	claim := func(h *runMemberHooks, pid int) *models.ScopeError {
		a, _ := wireAgent(t, models.MODE_TEST)
		a.config.Agent.ClientNSPID = uint32(os.Getpid()) // the run is this process's own children
		a.Hooks = h
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, pid)
		return serr
	}

	h := &runMemberHooks{held: map[int]uint64{stranger: start + 1}}
	serr := claim(h, stranger)
	require.NotNil(t, serr, "held under another creation time")
	require.Equal(t, models.ScopeErrNotInRun, serr.Code)
	require.Equal(t, []int{stranger}, h.asked)

	h = &runMemberHooks{held: map[int]uint64{}}
	serr = claim(h, stranger)
	require.NotNil(t, serr, "not held")
	require.Equal(t, models.ScopeErrNotInRun, serr.Code)

	h = &runMemberHooks{held: map[int]uint64{stranger: start}}
	require.Nil(t, claim(h, stranger), "a process the hooks hold in the run is the run's")
	require.Equal(t, []int{stranger}, h.asked)

	h = &runMemberHooks{held: map[int]uint64{}}
	require.Nil(t, claim(h, child(t).Process.Pid), "a child of the run's root is the run's")
	require.Empty(t, h.asked, "a process that descends from the client is not asked about")
}

type activeRunMemberHooks struct {
	AgentHook
	held  map[int]uint64
	asked []int
}

func (h *activeRunMemberHooks) HoldsInRun(pid int, start uint64) bool {
	h.asked = append(h.asked, pid)
	s, ok := h.held[pid]
	return ok && s == start
}

type activeRunMemberCtxHooks struct {
	AgentHook
	fn    func(ctx context.Context, pid int, start uint64) bool
	asked []int
}

func (h *activeRunMemberCtxHooks) HoldsInRunContext(ctx context.Context, pid int, start uint64) bool {
	h.asked = append(h.asked, pid)
	if h.fn == nil {
		return false
	}
	return h.fn(ctx, pid, start)
}

func useActiveHooks(t *testing.T, h AgentHooks) {
	t.Helper()
	prev := ActiveHooks
	ActiveHooks = h
	t.Cleanup(func() { ActiveHooks = prev })
}

func TestDockerRunMemberReporterAskedWhenClientRootZero(t *testing.T) {
	stranger := os.Getppid()
	start, ok := procStart(stranger)
	require.True(t, ok)

	newDockerAgent := func() *Agent {
		a, _ := wireAgent(t, models.MODE_TEST)
		a.config.Agent.IsDocker = true
		a.config.Agent.ClientNSPID = 0
		a.config.Agent.ClientPIDNS = ""
		return a
	}

	t.Run("no reporter fails closed with root-zero error", func(t *testing.T) {
		useActiveHooks(t, &AgentHook{})
		a := newDockerAgent()
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, stranger)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrNotInRun, serr.Code)
		require.Contains(t, serr.Message, "docker compose")
	})

	t.Run("native mode with root zero still refuses before asking reporter", func(t *testing.T) {
		h := &activeRunMemberHooks{held: map[int]uint64{stranger: start}}
		useActiveHooks(t, h)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.config.Agent.IsDocker = false
		a.config.Agent.ClientNSPID = 0
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, stranger)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrNotInRun, serr.Code)
		require.Empty(t, h.asked)
	})

	t.Run("ActiveHooks RunMemberReporter accepts held caller and refuses unheld or wrong start", func(t *testing.T) {
		h := &activeRunMemberHooks{held: map[int]uint64{stranger: start}}
		useActiveHooks(t, h)
		a := newDockerAgent()
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, stranger)
		require.Nil(t, serr)
		require.Equal(t, []int{stranger}, h.asked)

		// Wrong start time (PID reuse): refused.
		h2 := &activeRunMemberHooks{held: map[int]uint64{stranger: start + 1}}
		useActiveHooks(t, h2)
		a2 := newDockerAgent()
		_, serr = a2.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, stranger)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrNotInRun, serr.Code)
		require.Equal(t, []int{stranger}, h2.asked)

		// Empty / unwired container: refused.
		h3 := &activeRunMemberHooks{held: map[int]uint64{}}
		useActiveHooks(t, h3)
		a3 := newDockerAgent()
		_, serr = a3.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, stranger)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrNotInRun, serr.Code)
	})

	t.Run("agent own PID is always refused even if reporter would hold it", func(t *testing.T) {
		prevAgentPID := agentPID
		agentPID = os.Getpid()
		t.Cleanup(func() { agentPID = prevAgentPID })
		selfStart, ok := procStart(agentPID)
		require.True(t, ok)
		h := &activeRunMemberHooks{held: map[int]uint64{agentPID: selfStart}}
		useActiveHooks(t, h)
		a := newDockerAgent()
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, agentPID)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrNoCaller, serr.Code)
		require.Empty(t, h.asked)
	})

	t.Run("RunMemberContextReporter receives context and returns abandoned on cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		h := &activeRunMemberCtxHooks{
			fn: func(c context.Context, pid int, s uint64) bool {
				require.Equal(t, stranger, pid)
				require.Equal(t, start, s)
				cancel()
				return c.Err() == nil
			},
		}
		useActiveHooks(t, h)
		a := newDockerAgent()
		_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, stranger)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrInternal, serr.Code)
		require.Equal(t, []int{stranger}, h.asked)
	})

	t.Run("req.Child is checked against reporter too", func(t *testing.T) {
		ch := child(t)
		cStart, ok := procStart(ch.Process.Pid)
		require.True(t, ok)
		// Allow caller (this process, overriding agentPID so caller != agentPID)
		// but refuse child.
		prevAgentPID := agentPID
		agentPID = -1
		t.Cleanup(func() { agentPID = prevAgentPID })

		self := os.Getpid()
		selfStart, ok := procStart(self)
		require.True(t, ok)

		// Caller held, child NOT held -> refused.
		h := &activeRunMemberHooks{held: map[int]uint64{self: selfStart}}
		useActiveHooks(t, h)
		a := newDockerAgent()
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a", Child: ch.Process.Pid}, self)
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrNotInRun, serr.Code)
		require.Equal(t, []int{self, ch.Process.Pid}, h.asked)

		// Both caller and child held -> accepted.
		h2 := &activeRunMemberHooks{held: map[int]uint64{self: selfStart, ch.Process.Pid: cStart}}
		useActiveHooks(t, h2)
		a2 := newDockerAgent()
		_, serr = a2.ClaimInstance(context.Background(), models.InstanceReq{Key: "a", Child: ch.Process.Pid}, self)
		require.Nil(t, serr)
		require.Equal(t, []int{self, ch.Process.Pid}, h2.asked)
	})
}
