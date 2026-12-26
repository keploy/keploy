//go:build linux

package proxy

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/utils/bindaddr"
)

const rxTimestampsSupported = true

func setListenerRxTimestamps(ln net.Listener, enabled int) {
	if ln == nil {
		return
	}
	listeners := []net.Listener{ln}
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		listeners = ml.Listeners()
	}
	for _, l := range listeners {
		tl, ok := l.(*net.TCPListener)
		if !ok {
			continue
		}
		rc, err := tl.SyscallConn()
		if err != nil {
			continue
		}
		_ = rc.Control(func(fd uintptr) {
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMPNS, enabled)
		})
	}
}

// enableListenerRxTimestamps enables SO_TIMESTAMPNS on every underlying TCP
// listening socket so the Linux kernel stamps skb->tstamp on incoming packets
// (inherited by accepted sockets even while still in the listen backlog).
func enableListenerRxTimestamps(ln net.Listener) {
	setListenerRxTimestamps(ln, 1)
}

// disableListenerRxTimestamps clears SO_TIMESTAMPNS on every underlying TCP
// listening socket when an agent switches back to MODE_RECORD.
func disableListenerRxTimestamps(ln net.Listener) {
	setListenerRxTimestamps(ln, 0)
}

// enableConnRxTimestamp enables SO_TIMESTAMPNS on c's underlying socket when
// available (idempotent belt-and-suspenders for connections not accepted via
// Proxy.Serve's listener).
func enableConnRxTimestamp(c net.Conn) {
	rc := rxRawConnOf(c)
	if rc == nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMPNS, 1)
	})
}

func rxRawConnOf(c net.Conn) syscall.RawConn {
	for cur := c; cur != nil; {
		if sc, ok := cur.(syscall.Conn); ok {
			rc, err := sc.SyscallConn()
			if err == nil {
				return rc
			}
			return nil
		}
		switch u := cur.(type) {
		case interface{ Unwrap() net.Conn }:
			cur = u.Unwrap()
		case interface{ NetConn() net.Conn }:
			cur = u.NetConn()
		default:
			return nil
		}
	}
	return nil
}

// readConnWithRxTimestamp reads from c directly via raw.Read + unix.Recvmsg
// when c is a bare syscall.Conn with no intermediate buffered/tracked wrapper,
// returning the kernel SO_TIMESTAMPNS receive time alongside the bytes read.
func readConnWithRxTimestamp(c net.Conn, b []byte) (int, time.Time, error) {
	if len(b) == 0 {
		n, err := c.Read(b)
		return n, time.Time{}, err
	}
	if sc, ok := c.(syscall.Conn); ok {
		if rc, err := sc.SyscallConn(); err == nil {
			return readRawConnWithRxTimestamp(rc, b)
		}
	}
	n, err := c.Read(b)
	return n, time.Time{}, err
}

// readRawConnWithRxTimestamp reads bytes from raw via Go's netpoller using
// unix.Recvmsg so Linux returns SCM_TIMESTAMPNS (the kernel CLOCK_REALTIME
// arrival timestamp of the TCP segment in sk_receive_queue, unaffected by
// userspace Accept() or goroutine scheduling lag).
func readRawConnWithRxTimestamp(raw syscall.RawConn, b []byte) (int, time.Time, error) {
	if len(b) == 0 {
		return 0, time.Time{}, nil
	}
	var (
		n       int
		oob     [64]byte
		oobn    int
		recvErr error
	)
	err := raw.Read(func(fd uintptr) bool {
		rn, roobn, _, _, rerr := unix.Recvmsg(int(fd), b, oob[:], 0)
		if rerr == unix.ENOSYS || rerr == unix.EOPNOTSUPP || rerr == unix.EPERM {
			rn, rerr = unix.Read(int(fd), b)
			roobn = 0
		}
		if rerr == unix.EINTR || rerr == unix.EAGAIN || rerr == unix.EWOULDBLOCK {
			return false
		}
		n = rn
		oobn = roobn
		recvErr = rerr
		return true
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	if recvErr != nil {
		return 0, time.Time{}, &net.OpError{
			Op:  "read",
			Net: "tcp",
			Err: os.NewSyscallError("recvmsg", recvErr),
		}
	}
	if n == 0 {
		return 0, time.Time{}, io.EOF
	}
	return n, parseSCMTimestampNS(oob[:oobn]), nil
}

func parseSCMTimestampNS(oob []byte) time.Time {
	if len(oob) == 0 {
		return time.Time{}
	}
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return time.Time{}
	}
	for _, m := range msgs {
		if m.Header.Level != unix.SOL_SOCKET || m.Header.Type != unix.SCM_TIMESTAMPNS {
			continue
		}
		var sec, nsec int64
		switch len(m.Data) {
		case 16:
			sec = int64(binary.NativeEndian.Uint64(m.Data[0:8]))
			nsec = int64(binary.NativeEndian.Uint64(m.Data[8:16]))
		case 8:
			sec = int64(int32(binary.NativeEndian.Uint32(m.Data[0:4])))
			nsec = int64(int32(binary.NativeEndian.Uint32(m.Data[4:8])))
		default:
			continue
		}
		if sec > 0 && nsec >= 0 && nsec < int64(time.Second) {
			return time.Unix(sec, nsec)
		}
	}
	return time.Time{}
}
