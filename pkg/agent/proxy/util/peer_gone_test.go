//go:build linux || darwin || windows

package util

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// loopbackPair is a loopback TCP connection: the dialer's end and the
// accepted one.
func loopbackPair(t *testing.T) (client, server *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, s := tcpPair(t, ln)
	t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

// eventuallyGone waits, bounded, for PeerGone to say conn's peer has gone:
// the peer's FIN or reset reaches the socket a moment after the peer sends it.
func eventuallyGone(t *testing.T, conn net.Conn) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if gone, known := PeerGone(conn); !known {
			t.Fatal("PeerGone could not ask the socket")
		} else if gone {
			return
		}
	}
	t.Fatal("PeerGone never said the peer had gone")
}

// socketlessConn is a wrapper that is a syscall.Conn with no socket of its
// own (its SyscallConn fails, as the proxy's tracked conn's does over a conn
// with none), and gives the conn beneath (NetConn).
type socketlessConn struct{ net.Conn }

func (c socketlessConn) SyscallConn() (syscall.RawConn, error) {
	return nil, errors.New("no socket under this connection")
}
func (c socketlessConn) NetConn() net.Conn { return c.Conn }

// A peer that is there is not gone; one that closed is, with bytes it sent
// still unread before its FIN, as is one that reset; a wrapper that gives
// its conn is seen through, one whose SyscallConn fails included; and a
// closed socket cannot be asked.
func TestPeerGone(t *testing.T) {
	c, s := loopbackPair(t)
	if gone, known := PeerGone(s); gone || !known {
		t.Fatalf("a peer that is there: gone %v, known %v", gone, known)
	}
	if gone, known := PeerGone(socketlessConn{s}); gone || !known {
		t.Fatalf("a peer that is there, under a wrapper whose SyscallConn fails: gone %v, known %v; "+
			"want its socket asked", gone, known)
	}
	if _, err := c.Write([]byte("a request the server has not read")); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	eventuallyGone(t, s)
	eventuallyGone(t, &Conn{Conn: s})
	eventuallyGone(t, socketlessConn{&Conn{Conn: s}})

	c, s = loopbackPair(t)
	_ = c.SetLinger(0)
	_ = c.Close() // a reset
	eventuallyGone(t, s)

	_ = s.Close()
	if _, known := PeerGone(s); known {
		t.Fatal("PeerGone asked a closed socket")
	}
}

func TestPeerClosedStateDistinguishesHalfCloseFromReset(t *testing.T) {
	c, s := loopbackPair(t)
	if gone, half, known := PeerClosedState(s); gone || half || !known {
		t.Fatalf("open socket: gone=%v half=%v known=%v, want false false true", gone, half, known)
	}

	// Peer writes payload and half-closes (CloseWrite): socket enters CLOSE_WAIT.
	payload := []byte("complete request payload")
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		gone, half, known := PeerClosedState(s)
		if !known {
			t.Fatal("PeerClosedState could not query half-closed socket")
		}
		if gone {
			if !half {
				t.Fatal("CloseWrite reported halfClosed=false, want true (CLOSE_WAIT)")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for CLOSE_WAIT after CloseWrite")
		}
		time.Sleep(time.Millisecond)
	}
	if unread := UnreadBytes(s); unread < int64(len(payload)) {
		t.Fatalf("UnreadBytes after CloseWrite = %d, want >= %d", unread, len(payload))
	}

	// Resetting the peer moves out of CLOSE_WAIT (halfClosed=false).
	c2, s2 := loopbackPair(t)
	_ = c2.SetLinger(0)
	_ = c2.Close()
	deadline = time.Now().Add(5 * time.Second)
	for {
		gone, half, known := PeerClosedState(s2)
		if !known {
			t.Fatal("PeerClosedState could not query reset socket")
		}
		if gone {
			if half {
				t.Fatal("peer reset reported halfClosed=true, want false")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for peer reset state")
		}
		time.Sleep(time.Millisecond)
	}
}
