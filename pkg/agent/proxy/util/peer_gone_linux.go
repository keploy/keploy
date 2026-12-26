//go:build linux

package util

import (
	"net"

	"golang.org/x/sys/unix"
)

// PeerGone reports whether the TCP socket under conn has received its peer's
// FIN or a reset (its state CLOSE_WAIT, LAST_ACK or CLOSING, reached only by
// a FIN, or CLOSE, which a socket still open reaches by a reset), whatever it
// holds unread before it: the kernel's own state, taken at once. known is
// false where it cannot be asked: no socket under conn (conn, then each
// NetConn, as WatchPeerEnd looks), or one already closed.
func PeerGone(conn net.Conn) (gone, known bool) {
	gone, _, known = PeerClosedState(conn)
	return gone, known
}

// PeerClosedState reports the peer's close state for the TCP socket under conn
// in a single TCP_INFO query:
//   - gone is true when the socket has received the peer's FIN (CLOSE_WAIT,
//     LAST_ACK, CLOSING) or reset (CLOSE);
//   - halfClosed is true specifically when the socket is in CLOSE_WAIT (the
//     peer sent FIN on its write half, e.g. CloseWrite, while our side remains
//     open to write a response);
//   - known is false when there is no queryable TCP socket under conn.
func PeerClosedState(conn net.Conn) (gone, halfClosed, known bool) {
	_, rc, ok := socketOf(conn)
	if !ok {
		return false, false, false
	}
	var info *unix.TCPInfo
	var err error
	if cerr := rc.Control(func(fd uintptr) { info, err = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO) }); cerr != nil || err != nil {
		return false, false, false
	}
	switch info.State {
	case unix.BPF_TCP_CLOSE_WAIT:
		return true, true, true
	case unix.BPF_TCP_LAST_ACK, unix.BPF_TCP_CLOSING, unix.BPF_TCP_CLOSE:
		return true, false, true
	}
	return false, false, true
}

// finOnly reports whether the TCP socket fd has received its peer's FIN and
// nothing after it: CLOSE_WAIT, which a socket reaches by its peer's FIN
// while its own side is open. A reset moves it on (CLOSE), as a failure to
// ask it reads.
func finOnly(fd uintptr) bool {
	info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	return err == nil && info.State == unix.BPF_TCP_CLOSE_WAIT
}
