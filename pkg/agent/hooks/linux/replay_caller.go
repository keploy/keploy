//go:build linux

package linux

import (
	"net/netip"
	"syscall"

	"github.com/cilium/ebpf"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// NamesReplayedCallers reports whether NameReplayedCaller may name callers:
// not with KEPLOY_INGRESS_CLIENT_ADDR off (callersOff), read as the agent
// starts. The agent then offers no route for replayed calls at all
// (agent.Agent.ReplayCallerNamer), and the replayer sends its test cases
// straight to the application, as before.
func (h *Hooks) NamesReplayedCallers() bool { return !h.callersOff }

// NameReplayedCaller names caller as the real caller of the connection the
// socket of c, on network (tcp4 or tcp6), is about to make to the
// application, for a test case keploy test replays (TestCase.ClientAddr),
// and reports whether it did. Called in the Control of the agent's dialer,
// before the connect, as NameCaller is at record. The application's accept()
// and getpeername() then name caller, as they named it when the test case was
// recorded, not the agent's loopback address.
//
// It writes the main object's own maps, which load attaches the programs
// that read and clear them for in every mode, test mode included:
// ingress_own_socks (the socket's cookie, with a zero key, so that the main
// object's k_sockops notes the connection's four-tuple in ingress_own as the
// kernel begins it) and ingress_callers (the caller, by the same cookie). The
// getpeername hooks find the application's end of the connection in
// ingress_own and hand it the caller; k_app_conn_release takes all three
// entries out as the agent's socket goes. NameCaller writes the same maps
// through the record-mode ingress hold, which test mode never loads; this
// needs no hold. The record path is unchanged: it goes on through
// OwnDialControl and NameCaller.
//
// Best effort, as NameCaller is: a socket with no entry (the hooks not
// loaded, a map full, KEPLOY_INGRESS_CLIENT_ADDR off) reaches the
// application from the agent's address, as without it, so it never fails the
// dial; false then says the application was not shown caller. An IPv6 caller
// is not named on an IPv4 socket, which the application's end of the
// connection may be too and which cannot name it (ingress_real_caller4).
//
// The socket is put in ingress_own_socks before its caller is written, and
// the caller only once it is: k_app_conn_release clears a socket's entries
// only when it finds the socket there, so a caller written without it would
// outlive the socket.
func (h *Hooks) NameReplayedCaller(c syscall.RawConn, network string, caller netip.AddrPort) bool {
	if h.callersOff || !caller.IsValid() {
		return false
	}
	if network == "tcp4" && !caller.Addr().Unmap().Is4() {
		return false
	}
	h.objectsMutex.RLock()
	defer h.objectsMutex.RUnlock()
	socks, callers := h.objects.IngressOwnSocks, h.objects.IngressCallers
	if socks == nil || callers == nil {
		return false
	}
	named := false
	_ = c.Control(func(fd uintptr) {
		ck, err := unix.GetsockoptUint64(int(fd), unix.SOL_SOCKET, unix.SO_COOKIE)
		if err != nil {
			h.logger.Debug("could not read the cookie of keploy's connection to the application for a replayed test case; the application sees keploy's address as the caller", zap.Error(err))
			return
		}
		if err := socks.Update(ck, ownConnKey{}, ebpf.UpdateNoExist); err != nil {
			h.logger.Debug("could not note keploy's connection to the application for a replayed test case as its own (ingress_own_socks); the application sees keploy's address as the caller",
				zap.Stringer("caller", caller), zap.Error(err))
			return
		}
		if err := callers.Update(ck, ingressCallerOf(caller), ebpf.UpdateAny); err != nil {
			h.logger.Debug("could not name the recorded caller of a replayed test case to the application (ingress_callers); the application sees keploy's address as the caller",
				zap.Stringer("caller", caller), zap.Error(err))
			return
		}
		named = true
	})
	return named
}
