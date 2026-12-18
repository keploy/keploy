//go:build !linux

package routes

import "net"

func tcpBytesAcked(net.Conn) (uint64, bool) { return 0, false }
