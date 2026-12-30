//go:build !linux && !darwin && !windows

package proxy

import (
	"fmt"
	"net"
	"syscall"

	"go.keploy.io/server/v3/pkg/models"
)

// listenerDrops cannot be read here: only Linux counts a listener's drops
// where a process can read them.
func listenerDrops(syscall.RawConn) (uint64, error) {
	return 0, fmt.Errorf("%w: this platform cannot read a listener's drops", models.ErrProxyConnsUnsupported)
}

// netstatReader is a no-op on unsupported platforms.
type netstatReader struct{}

func (*netstatReader) read(net.Listener, syscall.RawConn) (uint64, error) {
	return 0, fmt.Errorf("this platform cannot read a network namespace's listen drops")
}
func (*netstatReader) reset() {}
func (*netstatReader) close() {}

// noFastOpen has nothing to do here: the kernel count is Linux's.
func noFastOpen(net.Listener) error { return nil }
