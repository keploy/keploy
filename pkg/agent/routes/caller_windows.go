//go:build windows

package routes

import (
	"net/netip"

	"go.keploy.io/server/v3/pkg/agent/winproc"
	"golang.org/x/sys/windows"
)

const tcpTableFirstSize = 64 << 10

// tcpOwner finds the process owning the TCP socket bound to self and
// connected to peer, from the system's TCP connection tables with each
// connection's owning process (GetExtendedTcpTable, as netstat -ano reads
// them). A standard user reads every process's rows: no elevation is needed.
func tcpOwner(self, peer netip.AddrPort) (int, error) {
	v4, err := tcpConnTable(windows.AF_INET, tcpTableFirstSize)
	if err != nil {
		return 0, err
	}
	v6, err := tcpConnTable(windows.AF_INET6, tcpTableFirstSize)
	if err != nil {
		return 0, err
	}
	return tcpTablesOwner(v4, v6, self, peer)
}

// tcpConnTable is family af's TCP_TABLE_OWNER_PID_CONNECTIONS table, read
// first into a buffer of first bytes (at least 1). It is read again into a
// larger buffer while the table, with the connections opened since the last
// read, does not fit.
func tcpConnTable(af, first uint32) ([]byte, error) {
	return winproc.TCPTable(af, winproc.TCPTableOwnerPIDConnections, first)
}
