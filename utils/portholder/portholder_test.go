package portholder

import (
	"context"
	"net"
	"runtime"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/utils/bindaddr"
)

func TestHeldDetectsLoopbackAndWildcardTCPAndUDP(t *testing.T) {
	ctx := context.Background()

	// 1. TCP loopback listener detected when ExcludeOwnPID=false, ignored when ExcludeOwnPID=true.
	ln, err := bindaddr.ListenTCP(ctx, bindaddr.Loopback4(), 0)
	if err != nil {
		t.Fatalf("ListenTCP: %v", err)
	}
	defer func() { _ = ln.Close() }()
	tcpPort := uint16(ln.Addr().(*net.TCPAddr).Port)

	held, err := Held(ProtoTCP, tcpPort, Options{})
	if err != nil {
		t.Fatalf("Held(TCP, %d): %v", tcpPort, err)
	}
	if !held {
		t.Fatalf("Held(TCP, %d) = false, want true for active 127.0.0.1 listener", tcpPort)
	}
	heldOther, err := HeldByOther(ProtoTCP, tcpPort)
	if err != nil {
		t.Fatalf("HeldByOther(TCP, %d): %v", tcpPort, err)
	}
	if heldOther {
		t.Fatalf("HeldByOther(TCP, %d) = true, want false when only own PID holds it", tcpPort)
	}

	// ExcludeFDs on Unix should exclude this specific listener's fd even with ExcludeOwnPID=false.
	// Windows GetExtendedTcpTable exposes only OwningPid (not socket HANDLEs), so per-FD exclusion
	// within the same process is Unix-only; Windows relies on ExcludeOwnPID (HeldByOther above).
	if runtime.GOOS != "windows" {
		if sc, ok := ln.(syscall.Conn); ok {
			if rc, err := sc.SyscallConn(); err == nil {
				var fdVal uintptr
				if err := rc.Control(func(fd uintptr) { fdVal = fd }); err == nil && fdVal != 0 {
					heldExcl, err := Held(ProtoTCP, tcpPort, Options{ExcludeFDs: []uintptr{fdVal}})
					if err != nil {
						t.Fatalf("Held(TCP, ExcludeFDs): %v", err)
					}
					if heldExcl {
						t.Fatalf("Held(TCP, %d, ExcludeFDs=[%d]) = true, want false", tcpPort, fdVal)
					}
				}
			}
		}
	}

	// 2. Wildcard 0.0.0.0 TCP listener detected with WildcardOnly=true.
	wln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("net.Listen(0.0.0.0:0): %v", err)
	}
	defer func() { _ = wln.Close() }()
	wPort := uint16(wln.Addr().(*net.TCPAddr).Port)
	heldWild, err := Held(ProtoTCP, wPort, Options{WildcardOnly: true})
	if err != nil {
		t.Fatalf("Held(TCP wildcard, %d): %v", wPort, err)
	}
	if !heldWild {
		t.Fatalf("Held(TCP wildcard, %d) = false, want true for 0.0.0.0 listener", wPort)
	}

	// 3. UDP loopback socket detected when ExcludeOwnPID=false.
	pc, err := bindaddr.ListenPacket(ctx, bindaddr.Loopback4(), 0)
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer func() { _ = pc.Close() }()
	udpPort := uint16(pc.LocalAddr().(*net.UDPAddr).Port)
	heldUDP, err := Held(ProtoUDP, udpPort, Options{})
	if err != nil {
		t.Fatalf("Held(UDP, %d): %v", udpPort, err)
	}
	if !heldUDP {
		t.Fatalf("Held(UDP, %d) = false, want true for active 127.0.0.1 UDP socket", udpPort)
	}
}
