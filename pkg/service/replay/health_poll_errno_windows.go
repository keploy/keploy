//go:build windows

package replay

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

func classifyHealthPollErrno(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, windows.WSAECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, windows.WSAECONNRESET):
		return "connection reset by peer"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, windows.WSAEHOSTUNREACH):
		return "no route to host"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, windows.WSAENETUNREACH):
		return "network is unreachable"
	case errors.Is(err, syscall.ECONNABORTED), errors.Is(err, windows.WSAECONNABORTED):
		return "connection aborted"
	case errors.Is(err, syscall.EPIPE):
		return "broken pipe"
	default:
		return ""
	}
}
