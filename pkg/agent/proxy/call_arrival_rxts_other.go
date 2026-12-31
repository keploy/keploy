//go:build !linux

package proxy

import (
	"net"
	"syscall"
	"time"
)

const rxTimestampsSupported = false

func enableListenerRxTimestamps(net.Listener) {}

func disableListenerRxTimestamps(net.Listener) {}

func enableConnRxTimestamp(net.Conn) {}

func readConnWithRxTimestamp(c net.Conn, b []byte) (int, time.Time, error) {
	n, err := c.Read(b)
	return n, time.Time{}, err
}

func readRawConnWithRxTimestamp(syscall.RawConn, []byte) (int, time.Time, error) {
	return 0, time.Time{}, nil
}
