//go:build !linux

package proxy

import "net"

// holdsListener is Linux's alone: elsewhere a replayed app's calls to its own
// server stay on their mocks (serveOwnServer).
func holdsListener(int, net.IP, uint32) bool { return false }
