package routes

import (
	"net/netip"

	"go.keploy.io/server/v3/pkg/agent/winproc"
)

// tcpTablesOwner is the one process owning the client end self -> peer in
// the AF_INET table v4 and the AF_INET6 table v6. Windows charges a socket to
// the process that created it, also once a child inherits its handle, so
// rows never name two processes for one connection; if they did, no one
// caller is named. (A child that inherited the caller's socket and sent on it
// is read as the caller: Go creates its sockets uninheritable, and a claim
// still has to come from a process of the run.)
func tcpTablesOwner(v4, v6 []byte, self, peer netip.AddrPort) (int, error) {
	return winproc.TCPConnOwner(v4, v6, self, peer)
}
