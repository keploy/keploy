//go:build linux && pidmap_integration

package linux

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
)

func recvfromRetry(fd int, buf []byte) (int, unix.Sockaddr, error) {
	for {
		n, from, err := unix.Recvfrom(fd, buf, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return n, from, err
	}
}

const dnsDualStackHelperEnv = "KEPLOY_DNS_DUALSTACK_HELPER"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Sync() error { return nil }

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func makeDNSQuery(txid uint16) []byte {
	return []byte{
		byte(txid >> 8), byte(txid), 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0,
		0x00, 0x01, 0x00, 0x01,
	}
}

// runDNSDualStackHelper exercises UDP DNS sockets across AF_INET, dual-stack
// AF_INET6 (IPV6_V6ONLY=0, IPv4-mapped ::ffff:<ns>:53 — exact Java/Netty
// NioDatagramChannel path), native IPv6 multi-NS, concurrent first-send
// slot claim, slot exhaustion fail-closed, and per-packet latency measurement.
func runDNSDualStackHelper(mode string) int {
	buf := make([]byte, 512)
	tv := unix.Timeval{Sec: 2}

	switch mode {
	case "af_inet_unconnected":
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		dst := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 0, 10}}
		if err := unix.Sendto(fd, makeDNSQuery(0x1234), 0, dst); err != nil {
			fmt.Println("err sendto:", err)
			return 2
		}
		_, from, err := recvfromRetry(fd, buf)
		if err != nil {
			fmt.Println("err recvfrom:", err)
			return 2
		}
		sa := from.(*unix.SockaddrInet4)
		fmt.Printf("from=%s:%d\n", net.IP(sa.Addr[:]).String(), sa.Port)
		return 0

	case "af_inet_loopback_stub":
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		dst := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{127, 0, 0, 53}}
		if err := unix.Sendto(fd, makeDNSQuery(0x1235), 0, dst); err != nil {
			fmt.Println("err sendto:", err)
			return 2
		}
		_, from, err := recvfromRetry(fd, buf)
		if err != nil {
			fmt.Println("err recvfrom:", err)
			return 2
		}
		sa := from.(*unix.SockaddrInet4)
		fmt.Printf("from=%s:%d\n", net.IP(sa.Addr[:]).String(), sa.Port)
		return 0

	case "af_inet_multi_ns":
		// One shared AF_INET socket sending to NS1 and NS2 BEFORE reading either reply.
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		ns1 := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 0, 10}}
		ns2 := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 0, 11}}
		if err := unix.Sendto(fd, makeDNSQuery(0x1001), 0, ns1); err != nil {
			fmt.Println("err sendto1:", err)
			return 2
		}
		if err := unix.Sendto(fd, makeDNSQuery(0x1002), 0, ns2); err != nil {
			fmt.Println("err sendto2:", err)
			return 2
		}
		seen := map[uint16]string{}
		for i := 0; i < 2; i++ {
			n, from, err := recvfromRetry(fd, buf)
			if err != nil || n < 2 {
				fmt.Println("err recvfrom:", err)
				return 2
			}
			txid := uint16(buf[0])<<8 | uint16(buf[1])
			sa := from.(*unix.SockaddrInet4)
			seen[txid] = fmt.Sprintf("%s:%d", net.IP(sa.Addr[:]).String(), sa.Port)
		}
		fmt.Printf("q1=%s q2=%s\n", seen[0x1001], seen[0x1002])
		return 0

	case "af_inet6_dualstack_v4mapped_unconnected":
		// Exact equivalent of Java NioDatagramChannel (java.net.preferIPv4Stack=false):
		// AF_INET6 socket with IPV6_V6ONLY=0, bound to [::]:0, sendto ::ffff:10.96.0.10:53.
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); err != nil {
			fmt.Println("err setsockopt:", err)
			return 2
		}
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		if err := unix.Bind(fd, &unix.SockaddrInet6{Port: 0}); err != nil {
			fmt.Println("err bind:", err)
			return 2
		}
		dst := &unix.SockaddrInet6{
			Port: 53,
			Addr: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 96, 0, 10},
		}
		if err := unix.Sendto(fd, makeDNSQuery(0x2001), 0, dst); err != nil {
			fmt.Println("err sendto:", err)
			return 2
		}
		_, from, err := recvfromRetry(fd, buf)
		if err != nil {
			fmt.Println("err recvfrom:", err)
			return 2
		}
		sa := from.(*unix.SockaddrInet6)
		fmt.Printf("from=%s:%d\n", net.IP(sa.Addr[:]).String(), sa.Port)
		return 0

	case "af_inet6_dualstack_v4mapped_multi_ns":
		// Exact Netty shared dual-stack socket with interleaved sends to NS1 & NS2.
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); err != nil {
			fmt.Println("err setsockopt:", err)
			return 2
		}
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		if err := unix.Bind(fd, &unix.SockaddrInet6{Port: 0}); err != nil {
			fmt.Println("err bind:", err)
			return 2
		}
		ns1 := &unix.SockaddrInet6{Port: 53, Addr: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 96, 0, 10}}
		ns2 := &unix.SockaddrInet6{Port: 53, Addr: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 96, 0, 11}}
		if err := unix.Sendto(fd, makeDNSQuery(0x2101), 0, ns1); err != nil {
			fmt.Println("err sendto1:", err)
			return 2
		}
		if err := unix.Sendto(fd, makeDNSQuery(0x2102), 0, ns2); err != nil {
			fmt.Println("err sendto2:", err)
			return 2
		}
		seen := map[uint16]string{}
		for i := 0; i < 2; i++ {
			n, from, err := recvfromRetry(fd, buf)
			if err != nil || n < 2 {
				fmt.Println("err recvfrom:", err)
				return 2
			}
			txid := uint16(buf[0])<<8 | uint16(buf[1])
			sa := from.(*unix.SockaddrInet6)
			seen[txid] = fmt.Sprintf("%s:%d", net.IP(sa.Addr[:]).String(), sa.Port)
		}
		fmt.Printf("q1=%s q2=%s\n", seen[0x2101], seen[0x2102])
		return 0

	case "af_inet6_native_v6_multi_ns":
		// Native IPv6 multi-NS ([fd00::53]:53 and [fd00::54]:53) on one shared AF_INET6 socket.
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		ns1 := &unix.SockaddrInet6{Port: 53, Addr: [16]byte{0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x53}}
		ns2 := &unix.SockaddrInet6{Port: 53, Addr: [16]byte{0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x54}}
		if err := unix.Sendto(fd, makeDNSQuery(0x3101), 0, ns1); err != nil {
			fmt.Println("err sendto1:", err)
			return 2
		}
		if err := unix.Sendto(fd, makeDNSQuery(0x3102), 0, ns2); err != nil {
			fmt.Println("err sendto2:", err)
			return 2
		}
		seen := map[uint16]string{}
		for i := 0; i < 2; i++ {
			n, from, err := recvfromRetry(fd, buf)
			if err != nil || n < 2 {
				fmt.Println("err recvfrom:", err)
				return 2
			}
			txid := uint16(buf[0])<<8 | uint16(buf[1])
			sa := from.(*unix.SockaddrInet6)
			seen[txid] = fmt.Sprintf("[%s]:%d", net.IP(sa.Addr[:]).String(), sa.Port)
		}
		fmt.Printf("q1=%s q2=%s\n", seen[0x3101], seen[0x3102])
		return 0

	case "af_inet6_dualstack_v4mapped_connected":
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); err != nil {
			fmt.Println("err setsockopt:", err)
			return 2
		}
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		dst := &unix.SockaddrInet6{
			Port: 53,
			Addr: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 96, 0, 10},
		}
		if err := unix.Connect(fd, dst); err != nil {
			fmt.Println("err connect:", err)
			return 2
		}
		for i := 0; i < 6; i++ {
			if _, err := unix.Write(fd, makeDNSQuery(uint16(0x4001+i))); err != nil {
				fmt.Println("err write:", err)
				return 2
			}
			_, from, err := recvfromRetry(fd, buf)
			if err != nil {
				fmt.Println("err recvfrom:", err)
				return 2
			}
			sa := from.(*unix.SockaddrInet6)
			if net.IP(sa.Addr[:]).String() != "10.96.0.10" || sa.Port != 53 {
				fmt.Printf("err wrong from=%s:%d\n", net.IP(sa.Addr[:]).String(), sa.Port)
				return 2
			}
		}
		peer, err := unix.Getpeername(fd)
		if err != nil {
			fmt.Println("err getpeername:", err)
			return 2
		}
		psa := peer.(*unix.SockaddrInet6)
		fmt.Printf("from=10.96.0.10:53 peer=%s:%d\n", net.IP(psa.Addr[:]).String(), psa.Port)
		return 0

	case "af_inet_connected_multi_ns_multi_write":
		// Connected UDP sockets to NS1 (slot 0) and NS2 (slot 1), each sending
		// 6 consecutive write() calls on one socket to prove k_dns_egress
		// grants a credit for every connected datagram.
		runConn := func(ns [4]byte, baseTx uint16) error {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(fd) }()
			_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
			if err := unix.Connect(fd, &unix.SockaddrInet4{Port: 53, Addr: ns}); err != nil {
				return fmt.Errorf("connect %v: %w", ns, err)
			}
			peer, err := unix.Getpeername(fd)
			if err != nil {
				return fmt.Errorf("getpeername %v: %w", ns, err)
			}
			psa := peer.(*unix.SockaddrInet4)
			if psa.Addr != ns || psa.Port != 53 {
				return fmt.Errorf("peer=%v:%d want %v:53", psa.Addr, psa.Port, ns)
			}
			for i := 0; i < 6; i++ {
				tx := baseTx + uint16(i)
				if _, err := unix.Write(fd, makeDNSQuery(tx)); err != nil {
					return fmt.Errorf("write[%d]: %w", i, err)
				}
				n, from, err := recvfromRetry(fd, buf)
				if err != nil || n < 2 {
					return fmt.Errorf("recv[%d]: %w", i, err)
				}
				if gotTx := uint16(buf[0])<<8 | uint16(buf[1]); gotTx != tx {
					return fmt.Errorf("tx[%d]=%#x want %#x", i, gotTx, tx)
				}
				sa := from.(*unix.SockaddrInet4)
				if sa.Addr != ns || sa.Port != 53 {
					return fmt.Errorf("from[%d]=%v:%d want %v:53", i, sa.Addr, sa.Port, ns)
				}
			}
			return nil
		}
		if err := runConn([4]byte{10, 96, 0, 10}, 0x4100); err != nil {
			fmt.Println("err:", err)
			return 2
		}
		if err := runConn([4]byte{10, 96, 0, 11}, 0x4200); err != nil {
			fmt.Println("err:", err)
			return 2
		}
		fmt.Println("connected_multi_ns_ok=true")
		return 0

	case "concurrent_first_send_3ns":
		// 32 goroutines hammering 3 distinct nameservers concurrently on first send.
		// Proves sentinel claim never burns extra slots.
		const workers = 32
		nss := [3][4]byte{
			{10, 96, 8, 1},
			{10, 96, 8, 2},
			{10, 96, 8, 3},
		}
		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
				if err != nil {
					errCh <- err
					return
				}
				defer func() { _ = unix.Close(fd) }()
				_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
				lbuf := make([]byte, 512)
				<-start
				for r := 0; r < 6; r++ {
					ns := nss[(id+r)%len(nss)]
					dst := &unix.SockaddrInet4{Port: 53, Addr: ns}
					if err := unix.Sendto(fd, makeDNSQuery(uint16(0x7000+id*16+r)), 0, dst); err != nil {
						errCh <- fmt.Errorf("worker %d sendto %v: %w", id, ns, err)
						return
					}
					_, from, err := recvfromRetry(fd, lbuf)
					if err != nil {
						errCh <- fmt.Errorf("worker %d recvfrom %v: %w", id, ns, err)
						return
					}
					sa := from.(*unix.SockaddrInet4)
					if sa.Addr != ns || sa.Port != 53 {
						errCh <- fmt.Errorf("worker %d wrong src %v:%d want %v:53", id, sa.Addr, sa.Port, ns)
						return
					}
				}
			}(w)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			fmt.Println("err:", err)
			return 2
		}
		fmt.Println("concurrent_ok=true")
		return 0

	case "slot_exhaustion_17":
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		for i := 1; i <= agent.DNSMaxSlots; i++ {
			dst := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 1, byte(i)}}
			if err := unix.Sendto(fd, makeDNSQuery(uint16(0x5000+i)), 0, dst); err != nil {
				fmt.Printf("err slot %d sendto: %v\n", i, err)
				return 2
			}
			_, from, err := recvfromRetry(fd, buf)
			if err != nil {
				fmt.Printf("err slot %d recvfrom: %v\n", i, err)
				return 2
			}
			sa := from.(*unix.SockaddrInet4)
			want := fmt.Sprintf("10.96.1.%d", i)
			if got := net.IP(sa.Addr[:]).String(); got != want || sa.Port != 53 {
				fmt.Printf("err slot %d mismatch: got %s:%d want %s:53\n", i, got, sa.Port, want)
				return 2
			}
		}
		// 17th distinct nameserver MUST fail closed (EPERM), never SNAT to a wrong nameserver.
		dst17 := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 1, 17}}
		err17 := unix.Sendto(fd, makeDNSQuery(0x5011), 0, dst17)
		if err17 == nil {
			fmt.Println("err: 17th nameserver unexpectedly succeeded instead of failing closed")
			return 2
		}
		fmt.Printf("slot16_ok=true slot17_err=%v\n", err17)
		return 0

	case "bench_1000":
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		dst := &unix.SockaddrInet6{Port: 53, Addr: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 96, 0, 10}}
		q := makeDNSQuery(0x6001)
		// Warm up slot allocation.
		if err := unix.Sendto(fd, q, 0, dst); err != nil {
			fmt.Println("err warmup:", err)
			return 2
		}
		if _, _, err := recvfromRetry(fd, buf); err != nil {
			fmt.Println("err warmup recv:", err)
			return 2
		}
		const iters = 1000
		start := time.Now()
		for i := 0; i < iters; i++ {
			if err := unix.Sendto(fd, q, 0, dst); err != nil {
				fmt.Println("err bench sendto:", err)
				return 2
			}
			if _, _, err := recvfromRetry(fd, buf); err != nil {
				fmt.Println("err bench recvfrom:", err)
				return 2
			}
		}
		elapsed := time.Since(start)
		fmt.Printf("iters=%d ns_per_op=%d\n", iters, elapsed.Nanoseconds()/iters)
		return 0

	case "xns_loopback_non_dns_collision":
		// Local peer in the app netns bound to 127.0.0.1:<slot_port> sends a
		// non-DNS datagram to another local socket in the app netns. When the
		// agent redirect target is a non-loopback IP (10.200.53.1), recvmsg4
		// must leave the source unmodified (127.0.0.1:<slot_port>).
		zport, _ := strconv.Atoi(os.Getenv("KEPLOY_TEST_SLOT_PORT"))
		a, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(a) }()
		if err := unix.Bind(a, &unix.SockaddrInet4{Port: zport, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fmt.Println("err bind peer:", err)
			return 2
		}
		b, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(b) }()
		_ = unix.SetsockoptTimeval(b, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		if err := unix.Bind(b, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fmt.Println("err bind app:", err)
			return 2
		}
		bsa, _ := unix.Getsockname(b)
		if err := unix.Sendto(a, []byte("not-dns-hello"), 0, bsa); err != nil {
			fmt.Println("err sendto:", err)
			return 2
		}
		n, from, err := recvfromRetry(b, buf)
		if err != nil {
			fmt.Println("err recvfrom:", err)
			return 2
		}
		sa := from.(*unix.SockaddrInet4)
		fmt.Printf("peer=127.0.0.1:%d app_saw_from=%s:%d payload=%q\n", zport, net.IP(sa.Addr[:]).String(), sa.Port, string(buf[:n]))
		return 0

	case "xns_app_fixed_port":
		// Intercepted app binds a fixed source port, sends 1 query to NS1,
		// receives 1 answer, and closes its socket so the test can probe the
		// exact same source port from an unsolicited peer afterwards.
		sport, _ := strconv.Atoi(os.Getenv("KEPLOY_TEST_APP_SRC_PORT"))
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
		if err := unix.Bind(fd, &unix.SockaddrInet4{Port: sport}); err != nil {
			_ = unix.Close(fd)
			fmt.Println("err bind:", err)
			return 2
		}
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		if err := unix.Sendto(fd, makeDNSQuery(0x7701), 0, &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 0, 10}}); err != nil {
			_ = unix.Close(fd)
			fmt.Println("err sendto:", err)
			return 2
		}
		_, from, err := recvfromRetry(fd, buf)
		_ = unix.Close(fd)
		if err != nil {
			fmt.Println("err recvfrom:", err)
			return 2
		}
		sa := from.(*unix.SockaddrInet4)
		fmt.Printf("from=%s:%d\n", net.IP(sa.Addr[:]).String(), sa.Port)
		return 0

	case "burst_app_fixed_port":
		// 16 goroutines share 1 redirected UDP socket on a fixed source port
		// and emit 512 concurrent DNS queries to slot 0 (10.96.0.10:53) to
		// stress lockless multi-CPU k_dns_slot_filter credit accounting.
		sport, _ := strconv.Atoi(os.Getenv("KEPLOY_TEST_APP_SRC_PORT"))
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
		if err := unix.Bind(fd, &unix.SockaddrInet4{Port: sport}); err != nil {
			_ = unix.Close(fd)
			fmt.Println("err bind:", err)
			return 2
		}
		const workers = 16
		const perWorker = 32
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		var sentOK atomic.Int64
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				<-startCh
				for j := 0; j < perWorker; j++ {
					txid := uint16(0x8000 + w*perWorker + j)
					if err := unix.Sendto(fd, makeDNSQuery(txid), 0, &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 0, 10}}); err == nil {
						sentOK.Add(1)
					}
				}
			}(w)
		}
		close(startCh)
		wg.Wait()
		_ = unix.Close(fd)
		fmt.Printf("burst_sent=%d\n", sentOK.Load())
		return 0

	case "connected_survives_clear_slot_ports":
		// Connects a UDP DNS socket to 10.96.0.10:53, verifies query 1 works,
		// signals the parent via READY file, waits for GO file (written after
		// ClearDNSSlotPorts()), then sends query 2 via write() on the same
		// already-connected socket.
		readyPath := os.Getenv("KEPLOY_TEST_READY_FILE")
		goPath := os.Getenv("KEPLOY_TEST_GO_FILE")
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		if err := unix.Connect(fd, &unix.SockaddrInet4{Port: 53, Addr: [4]byte{10, 96, 0, 10}}); err != nil {
			fmt.Println("err connect:", err)
			return 2
		}
		if _, err := unix.Write(fd, makeDNSQuery(0x9101)); err != nil {
			fmt.Println("err write1:", err)
			return 2
		}
		if _, _, err := recvfromRetry(fd, buf); err != nil {
			fmt.Println("err recv1:", err)
			return 2
		}
		if err := os.WriteFile(readyPath, []byte("ok"), 0644); err != nil {
			fmt.Println("err ready:", err)
			return 2
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(goPath); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := unix.Write(fd, makeDNSQuery(0x9102)); err != nil {
			fmt.Println("err write2:", err)
			return 2
		}
		if _, _, err := recvfromRetry(fd, buf); err != nil {
			fmt.Println("err recv2:", err)
			return 2
		}
		fmt.Println("connected_after_clear=ok")
		return 0

	case "xns_unsolicited_peer_query":
		// Unsolicited peer in a separate netns (outside the intercepted cgroup)
		// queries the agent's non-loopback slot listener directly (optionally
		// binding a fixed source port previously used by a redirected app). The
		// kernel socket filter must silently drop the datagram (read timeout).
		zport, _ := strconv.Atoi(os.Getenv("KEPLOY_TEST_SLOT_PORT"))
		zhost := os.Getenv("KEPLOY_TEST_AGENT_IP")
		parsed := net.ParseIP(zhost).To4()
		if parsed == nil || zport <= 0 {
			fmt.Printf("err invalid target %q:%d\n", zhost, zport)
			return 2
		}
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		if sp, _ := strconv.Atoi(os.Getenv("KEPLOY_TEST_PEER_SRC_PORT")); sp > 0 {
			_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			if err := unix.Bind(fd, &unix.SockaddrInet4{Port: sp}); err != nil {
				fmt.Println("err bind peer src:", err)
				return 2
			}
		}
		shortTV := unix.Timeval{Usec: 400000}
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &shortTV)
		var dstAddr [4]byte
		copy(dstAddr[:], parsed)
		if err := unix.Sendto(fd, makeDNSQuery(0x8801), 0, &unix.SockaddrInet4{Port: zport, Addr: dstAddr}); err != nil {
			fmt.Println("err sendto:", err)
			return 2
		}
		n, from, err := recvfromRetry(fd, buf)
		if err == nil {
			sa := from.(*unix.SockaddrInet4)
			fmt.Printf("ANSWERED bytes=%d from=%s:%d\n", n, net.IP(sa.Addr[:]).String(), sa.Port)
			return 0
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			fmt.Println("SILENT_DROP")
			return 0
		}
		fmt.Println("err recvfrom:", err)
		return 2

	case "v4_unredirected_direct_to_slot":
		// An in-cgroup socket that sends directly to the agent's UDP DNS slot
		// listener (never redirected via port 53) has no entry in
		// dns_redirected_cookies; k_dns_egress must NOT mint a credit and
		// k_dns_slot_filter must silently drop the datagram.
		slotPort, _ := strconv.Atoi(os.Getenv("KEPLOY_TEST_SLOT_PORT"))
		if slotPort <= 0 {
			fmt.Println("err: missing KEPLOY_TEST_SLOT_PORT")
			return 2
		}
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Bind(fd, &unix.SockaddrInet4{Port: 0}); err != nil {
			fmt.Println("err bind:", err)
			return 2
		}
		shortTV := unix.Timeval{Usec: 300000}
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &shortTV)
		if err := unix.Sendto(fd, makeDNSQuery(0x3131), 0, &unix.SockaddrInet4{Port: slotPort, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			fmt.Println("err sendto:", err)
			return 2
		}
		n, _, err := recvfromRetry(fd, buf)
		if err == nil {
			fmt.Printf("ANSWERED bytes=%d\n", n)
			return 0
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			fmt.Println("SILENT_DROP")
			return 0
		}
		fmt.Println("err recvfrom:", err)
		return 2

	default:
		fmt.Println("err: unknown mode", mode)
		return 2
	}
}

func skipOrFatalCrossNetns(t *testing.T, msg string) {
	t.Helper()
	if os.Getenv("KEPLOY_DNS_CROSSNETNS_REQUIRED") == "1" {
		t.Fatalf("KEPLOY_DNS_CROSSNETNS_REQUIRED=1: %s", msg)
	}
	t.Skip(msg)
}

func startEchoDNS(t *testing.T, network, addr string, filter agent.DNSSlotFilterAttacher) (net.PacketConn, uint32) {
	t.Helper()
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if network == "udp6" {
				if cerr := c.Control(func(fd uintptr) {
					sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
				}); cerr != nil {
					return cerr
				}
				if sockErr != nil {
					return sockErr
				}
			}
			if filter != nil {
				return filter.AttachDNSSlotFilter(c)
			}
			return nil
		},
	}
	pc, err := lc.ListenPacket(context.Background(), network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			reply := append([]byte(nil), buf[:n]...)
			if len(reply) >= 4 {
				reply[2] |= 0x80
				reply[3] |= 0x80
			}
			_, _ = pc.WriteTo(reply, from)
		}
	}()
	return pc, uint32(pc.LocalAddr().(*net.UDPAddr).Port)
}

func TestUDPDNS_DualStackAFInet6_IPv4MappedSNAT(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatal(err)
	}
	spec, err := loadBpf()
	if err != nil {
		t.Fatal(err)
	}
	if p := spec.Programs["k_sockops"]; p != nil {
		p.Type = ebpf.SockOps
		p.AttachType = ebpf.AttachCGroupSockOps
	}

	logBuf := &syncBuffer{}
	enc := zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig())
	logger := zap.New(zapcore.NewCore(enc, logBuf, zapcore.WarnLevel))

	h := NewHooks(logger, &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("load keploy's BPF object: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })
	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap

	sock, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = sock.Close() })

	root := cgroupV2Root(t)
	cg, err := os.MkdirTemp(root, "keploy-dns-dualstack-")
	if err != nil {
		t.Fatalf("create cgroup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(cg) })

	for _, p := range []struct {
		name   string
		prog   *ebpf.Program
		attach ebpf.AttachType
	}{
		{"connect4", h.objects.K_connect4, ebpf.AttachCGroupInet4Connect},
		{"udp4_sendmsg", h.objects.K_udp4Sendmsg, ebpf.AttachCGroupUDP4Sendmsg},
		{"udp4_recvmsg", h.objects.K_udp4Recvmsg, ebpf.AttachCGroupUDP4Recvmsg},
		{"getpeername4", h.objects.K_getpeername4, ebpf.AttachCgroupInet4GetPeername},
		{"connect6", h.objects.K_connect6, ebpf.AttachCGroupInet6Connect},
		{"udp6_sendmsg", h.objects.K_udp6Sendmsg, ebpf.AttachCGroupUDP6Sendmsg},
		{"udp6_recvmsg", h.objects.K_udp6Recvmsg, ebpf.AttachCGroupUDP6Recvmsg},
		{"getpeername6", h.objects.K_getpeername6, ebpf.AttachCgroupInet6GetPeername},
		{"dns_egress", h.objects.K_dnsEgress, ebpf.AttachCGroupInetEgress},
	} {
		l, err := link.AttachCgroup(link.CgroupOptions{Path: cg, Attach: p.attach, Program: p.prog})
		if err != nil {
			t.Fatalf("attach %s: %v", p.name, err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}

	// Slot 0 is the main DNSPort bound on exact target 127.0.0.1 with
	// SO_ATTACH_BPF attached before bind(); slots 1..15 are auxiliary ports.
	_, dnsPort := startEchoDNS(t, "udp4", "127.0.0.1:0", h)
	v4Slots := make([]uint32, 0, agent.DNSMaxSlots)
	v4Slots = append(v4Slots, dnsPort)
	v6Slots := make([]uint32, 0, agent.DNSMaxSlots)
	for i := 1; i < agent.DNSMaxSlots; i++ {
		_, p4 := startEchoDNS(t, "udp4", "127.0.0.1:0", h)
		v4Slots = append(v4Slots, p4)
	}
	hasIPv6 := true
	for i := 0; i < agent.DNSMaxSlots; i++ {
		bindAddr := "[::1]:0"
		if i == 0 {
			bindAddr = fmt.Sprintf("[::1]:%d", dnsPort)
		}
		lc := net.ListenConfig{
			Control: func(_, _ string, c syscall.RawConn) error {
				var sockErr error
				if cerr := c.Control(func(fd uintptr) {
					sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
				}); cerr != nil {
					return cerr
				}
				if sockErr != nil {
					return sockErr
				}
				return h.AttachDNSSlotFilter(c)
			},
		}
		pc, err := lc.ListenPacket(context.Background(), "udp6", bindAddr)
		if err != nil && i == 0 {
			pc, err = lc.ListenPacket(context.Background(), "udp6", "[::1]:0")
		}
		if err != nil {
			hasIPv6 = false
			break
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func(c net.PacketConn) {
			buf := make([]byte, 512)
			for {
				n, from, err := c.ReadFrom(buf)
				if err != nil {
					return
				}
				reply := append([]byte(nil), buf[:n]...)
				if len(reply) >= 4 {
					reply[2] |= 0x80
					reply[3] |= 0x80
				}
				_, _ = c.WriteTo(reply, from)
			}
		}(pc)
		v6Slots = append(v6Slots, uint32(pc.LocalAddr().(*net.UDPAddr).Port))
	}

	var info structs.AgentInfo
	info.KeployAgentNsPid = uint32(os.Getpid())
	if info.KeployAgentInode, info.KeployAgentDev, err = GetSelfInodeNumber(); err != nil {
		t.Fatal(err)
	}
	info.IsDocker = 1
	info.DNSPort = int32(dnsPort)
	info.Flags = structs.FlagClassifies
	ip4, err := IPv4ToUint32("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ip6, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	info.Proxy = structs.ProxyInfo{IP4: ip4, IP6: ip6, Port: 16789}
	if err := h.SendAgentInfo(info); err != nil {
		t.Fatal(err)
	}
	if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
		t.Fatalf("SetDNSSlotPorts: %v", err)
	}
	t.Cleanup(h.ClearDNSSlotPorts)

	client := structs.ClientInfo{Mode: 2, ClientNSPID: 0x7ffffff0}
	for i := range client.PassThroughPorts {
		client.PassThroughPorts[i] = -1
	}
	if err := h.objects.KeployClientRegistrationMap.Update(uint64(0), client, ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0); err == nil {
		_ = unix.Close(fd)
	}

	runHelper := func(mode string, extraEnv ...string) string {
		t.Helper()
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()
		cmd := exec.Command(appExe(), "-test.run=^$")
		cmd.Env = append(append(os.Environ(), dnsDualStackHelperEnv+"="+mode), extraEnv...)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helper %s failed (%v): %s", mode, err, strings.TrimSpace(string(out)))
		}
		line := strings.TrimSpace(string(out))
		s := bufio.NewScanner(strings.NewReader(line))
		if s.Scan() {
			return s.Text()
		}
		return line
	}

	t.Run("AF_INET_unconnected", func(t *testing.T) {
		if got := runHelper("af_inet_unconnected"); got != "from=10.96.0.10:53" {
			t.Fatalf("got %q, want %q", got, "from=10.96.0.10:53")
		}
	})

	t.Run("AF_INET_loopback_stub_127_0_0_53", func(t *testing.T) {
		if got := runHelper("af_inet_loopback_stub"); got != "from=127.0.0.53:53" {
			t.Fatalf("got %q, want %q", got, "from=127.0.0.53:53")
		}
	})

	t.Run("AF_INET_multiNS_interleaved", func(t *testing.T) {
		want := "q1=10.96.0.10:53 q2=10.96.0.11:53"
		if got := runHelper("af_inet_multi_ns"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("AF_INET6_dualstack_v4mapped_unconnected", func(t *testing.T) {
		if got := runHelper("af_inet6_dualstack_v4mapped_unconnected"); got != "from=10.96.0.10:53" {
			t.Fatalf("got %q, want %q", got, "from=10.96.0.10:53")
		}
	})

	t.Run("AF_INET6_dualstack_v4mapped_multiNS_interleaved", func(t *testing.T) {
		want := "q1=10.96.0.10:53 q2=10.96.0.11:53"
		if got := runHelper("af_inet6_dualstack_v4mapped_multi_ns"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("AF_INET6_dualstack_v4mapped_connected", func(t *testing.T) {
		want := "from=10.96.0.10:53 peer=10.96.0.10:53"
		if got := runHelper("af_inet6_dualstack_v4mapped_connected"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("AF_INET_Connected_MultiNS_MultiWrite_SharedSlots", func(t *testing.T) {
		if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
			t.Fatal(err)
		}
		if got := runHelper("af_inet_connected_multi_ns_multi_write"); got != "connected_multi_ns_ok=true" {
			t.Fatalf("got %q, want connected_multi_ns_ok=true", got)
		}
		var alloc dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc4.LookupWithFlags(uint32(0), &alloc, ebpf.LookupLock); err != nil {
			t.Fatal(err)
		}
		if alloc.NextSlot != 2 || alloc.Overflow != 0 {
			t.Fatalf("connected multi-NS alloc = (next=%d overflow=%d), want (2, 0)", alloc.NextSlot, alloc.Overflow)
		}
	})

	t.Run("SameSourcePortAfterAnswer_SilentlyDropped", func(t *testing.T) {
		if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
			t.Fatal(err)
		}
		probe, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		fixedPort := probe.LocalAddr().(*net.UDPAddr).Port
		_ = probe.Close()

		got := runHelper("xns_app_fixed_port", fmt.Sprintf("KEPLOY_TEST_APP_SRC_PORT=%d", fixedPort))
		if got != "from=10.96.0.10:53" {
			t.Fatalf("fixed-port intercepted app query: got %q, want from=10.96.0.10:53", got)
		}
		for i := 0; i < 2; i++ {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			if err := unix.Bind(fd, &unix.SockaddrInet4{Port: fixedPort}); err != nil {
				_ = unix.Close(fd)
				t.Fatalf("bind reused source port %d: %v", fixedPort, err)
			}
			shortTV := unix.Timeval{Usec: 300000}
			_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &shortTV)
			if err := unix.Sendto(fd, makeDNSQuery(0x7702), 0, &unix.SockaddrInet4{Port: int(v4Slots[i]), Addr: [4]byte{127, 0, 0, 1}}); err != nil {
				_ = unix.Close(fd)
				t.Fatalf("sendto reused-port slot %d: %v", i, err)
			}
			rbuf := make([]byte, 512)
			n, from, err := recvfromRetry(fd, rbuf)
			_ = unix.Close(fd)
			if err == nil {
				t.Fatalf("same-source-port (%d) unsolicited peer on slot %d got %d-byte reply from %v; want SILENT_DROP", fixedPort, i, n, from)
			}
			if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EWOULDBLOCK) {
				t.Fatalf("unexpected recvfrom error on slot %d: %v", i, err)
			}
		}
	})

	t.Run("SameSourcePortAfterConcurrentBurst_SilentlyDropped", func(t *testing.T) {
		if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
			t.Fatal(err)
		}
		probe, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		fixedPort := probe.LocalAddr().(*net.UDPAddr).Port
		_ = probe.Close()

		got := runHelper("burst_app_fixed_port", fmt.Sprintf("KEPLOY_TEST_APP_SRC_PORT=%d", fixedPort))
		if got != "burst_sent=512" {
			t.Fatalf("concurrent burst app: got %q, want burst_sent=512", got)
		}
		// Give the kernel softirq path a brief moment to process all loopback
		// datagrams through k_dns_slot_filter.
		time.Sleep(100 * time.Millisecond)

		htons16 := func(p uint16) uint16 { return (p << 8) | (p >> 8) }
		leaked := 0
		for j := 0; j < 512; j++ {
			var ck dnsSlotCreditKey
			copy(ck.SAddr[:4], []byte{127, 0, 0, 1})
			ck.SlotPort = htons16(uint16(v4Slots[0]))
			ck.AppSrcPort = htons16(uint16(fixedPort))
			ck.TxID = htons16(uint16(0x8000 + j))
			ck.Family = 4
			var val uint64
			if err := h.objects.DnsSlotCredits.Lookup(ck, &val); err == nil {
				leaked++
			}
		}
		if leaked != 0 {
			t.Fatalf("credit table leaked %d unconsumed entries after 512-query burst; want 0", leaked)
		}

		// Uncredited peer outside the cgroup reusing the exact same source port
		// (both a burst TXID and a fresh TXID) MUST be silently dropped.
		for _, txid := range []uint16{0x8000, 0x7709} {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			if err := unix.Bind(fd, &unix.SockaddrInet4{Port: fixedPort}); err != nil {
				_ = unix.Close(fd)
				t.Fatalf("bind reused source port %d: %v", fixedPort, err)
			}
			shortTV := unix.Timeval{Usec: 300000}
			_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &shortTV)
			if err := unix.Sendto(fd, makeDNSQuery(txid), 0, &unix.SockaddrInet4{Port: int(v4Slots[0]), Addr: [4]byte{127, 0, 0, 1}}); err != nil {
				_ = unix.Close(fd)
				t.Fatalf("sendto reused-port slot 0 txid=0x%x: %v", txid, err)
			}
			rbuf := make([]byte, 512)
			n, from, err := recvfromRetry(fd, rbuf)
			_ = unix.Close(fd)
			if err == nil {
				t.Fatalf("post-burst reused source port (%d, txid=0x%x) got %d-byte reply from %v; want SILENT_DROP", fixedPort, txid, n, from)
			}
			if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EWOULDBLOCK) {
				t.Fatalf("unexpected recvfrom error after burst: %v", err)
			}
		}
	})

	t.Run("UnredirectedInCgroup_SilentlyDropped", func(t *testing.T) {
		// k_dns_egress is attached at the cgroup2 root (every pod on the node
		// in DaemonSet mode). An in-cgroup socket that sends directly to slot 0
		// without being redirected through port 53 has no entry in
		// dns_redirected_cookies, so k_dns_egress must NOT mint a credit and
		// k_dns_slot_filter must silently drop the datagram.
		got := runHelper("v4_unredirected_direct_to_slot", fmt.Sprintf("KEPLOY_TEST_SLOT_PORT=%d", v4Slots[0]))
		if got != "SILENT_DROP" {
			t.Fatalf("unredirected in-cgroup socket sending directly to slot 0 got %q, want SILENT_DROP", got)
		}
	})

	t.Run("ConcurrentSingleCreditRace_AtMostOneAccepted", func(t *testing.T) {
		// Proves atomic one-shot consumption (bpf_map_delete_elem in
		// k_dns_slot_filter) under lockless multi-CPU UDP receive: 4 senders
		// bound to 127.0.0.1 sharing one source port (SO_REUSEADDR) spin on a
		// per-round barrier across 4000 rounds while ONE credit is seeded per
		// round. Every round must accept AT MOST ONE datagram.
		const rounds = 4000
		const senders = 4
		htons16 := func(p uint16) uint16 { return (p << 8) | (p >> 8) }

		lc := net.ListenConfig{
			Control: func(_, _ string, c syscall.RawConn) error {
				return h.AttachDNSSlotFilter(c)
			},
		}
		srv, err := lc.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen filtered race socket: %v", err)
		}
		defer func() { _ = srv.Close() }()
		if uc, ok := srv.(*net.UDPConn); ok {
			if rc, rcErr := uc.SyscallConn(); rcErr == nil {
				_ = rc.Control(func(fd uintptr) {
					_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 32<<20)
				})
			}
		}
		srvPort := uint16(srv.LocalAddr().(*net.UDPAddr).Port)

		var counts [rounds]int32
		var total atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			b := make([]byte, 512)
			idle := 0
			for {
				_ = srv.SetReadDeadline(time.Now().Add(time.Second))
				n, _, rerr := srv.ReadFrom(b)
				if rerr != nil {
					if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
						idle++
						if idle >= 2 {
							return
						}
						continue
					}
					return
				}
				idle = 0
				if n >= 2 {
					tx := uint16(b[0])<<8 | uint16(b[1])
					if int(tx) < rounds {
						atomic.AddInt32(&counts[tx], 1)
					}
					total.Add(1)
				}
			}
		}()

		var fds []int
		sport := 0
		for s := 0; s < senders; s++ {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
			if err := unix.Bind(fd, &unix.SockaddrInet4{Port: sport, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
				_ = unix.Close(fd)
				t.Fatalf("bind race sender %d: %v", s, err)
			}
			if sport == 0 {
				sa, _ := unix.Getsockname(fd)
				sport = sa.(*unix.SockaddrInet4).Port
			}
			fds = append(fds, fd)
		}
		defer func() {
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}()

		dst := &unix.SockaddrInet4{Port: int(srvPort), Addr: [4]byte{127, 0, 0, 1}}
		var round atomic.Int64
		round.Store(-1)
		var acks atomic.Int64
		// Use GOMAXPROCS(0) (cgroup CPU-quota aware since Go 1.25) rather than
		// runtime.NumCPU() so spinning sender threads do not get CFS-throttled
		// inside CPU-limited CI containers.
		spin := runtime.GOMAXPROCS(0) > senders
		var wg sync.WaitGroup
		for s := 0; s < senders; s++ {
			wg.Add(1)
			go func(fd int) {
				defer wg.Done()
				runtime.LockOSThread()
				for r := 0; r < rounds; r++ {
					for round.Load() < int64(r) {
						if !spin {
							runtime.Gosched()
						}
					}
					_ = unix.Sendto(fd, makeDNSQuery(uint16(r)), 0, dst)
					acks.Add(1)
				}
			}(fds[s])
		}

		for r := 0; r < rounds; r++ {
			var ck dnsSlotCreditKey
			copy(ck.SAddr[:4], []byte{127, 0, 0, 1})
			ck.SlotPort = htons16(srvPort)
			ck.AppSrcPort = htons16(uint16(sport))
			ck.TxID = htons16(uint16(r))
			ck.Family = 4
			var nowTS unix.Timespec
			if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &nowTS); err != nil {
				t.Fatalf("clock_gettime round %d: %v", r, err)
			}
			if err := h.objects.DnsSlotCredits.Update(ck, uint64(nowTS.Nano()), ebpf.UpdateAny); err != nil {
				t.Fatalf("seed single credit round %d: %v", r, err)
			}
			round.Store(int64(r))
			for acks.Load() < int64((r+1)*senders) {
				if !spin {
					runtime.Gosched()
				}
			}
		}
		wg.Wait()
		<-done

		doubles, zeros := 0, 0
		for r := 0; r < rounds; r++ {
			if counts[r] > 1 {
				doubles++
			} else if counts[r] == 0 {
				zeros++
			}
		}
		t.Logf("single-credit race: rounds=%d senders=%d spin=%v accepted=%d doubles=%d zeros=%d",
			rounds, senders, spin, total.Load(), doubles, zeros)
		if doubles > 0 {
			t.Fatalf("%d of %d single-credit rounds accepted more than one datagram", doubles, rounds)
		}
		if total.Load() == 0 {
			t.Fatalf("accepted 0 datagrams across %d seeded rounds", rounds)
		}
	})

	t.Run("ClearDNSSlotPorts_PreservesConnectedSocketCredits", func(t *testing.T) {
		if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.SetDNSSlotPorts(v4Slots, v6Slots) })
		tmpDir := t.TempDir()
		readyPath := filepath.Join(tmpDir, "ready")
		goPath := filepath.Join(tmpDir, "go")

		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()

		cmd := exec.Command(appExe(), "-test.run=^$")
		cmd.Env = append(os.Environ(),
			dnsDualStackHelperEnv+"=connected_survives_clear_slot_ports",
			"KEPLOY_TEST_READY_FILE="+readyPath,
			"KEPLOY_TEST_GO_FILE="+goPath,
		)
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start helper: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyPath); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(readyPath); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("helper never completed query 1 before ClearDNSSlotPorts: %s", outBuf.String())
		}
		// Simulate mid-run auxiliary listener teardown while slot 0 remains live.
		h.ClearDNSSlotPorts()
		if err := os.WriteFile(goPath, []byte("go"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("connected socket broke after ClearDNSSlotPorts(): %v (out=%q)", err, strings.TrimSpace(outBuf.String()))
		}
		if got := strings.TrimSpace(outBuf.String()); got != "connected_after_clear=ok" {
			t.Fatalf("got %q, want connected_after_clear=ok", got)
		}
	})

	t.Run("AF_INET6_native_v6_multiNS_interleaved", func(t *testing.T) {
		if !hasIPv6 {
			t.Skip("IPv6 unavailable in this container")
		}
		want := "q1=[fd00::53]:53 q2=[fd00::54]:53"
		if got := runHelper("af_inet6_native_v6_multi_ns"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("AF_INET6_native_v6_AgentIP_multiNS_interleaved", func(t *testing.T) {
		// Exercises the native IPv6 non-loopback target address arm (single-stack
		// IPv6 pod topology where proxy_info.ip6 is a native IPv6 address such as fd00::1)
		// using pure-Go RTNETLINK (no external `ip` binary required).
		if !hasIPv6 {
			t.Skip("IPv6 unavailable in this container")
		}
		fd00 := net.ParseIP("fd00::1")
		if err := nlAddOrDelAddr(true, "lo", fd00, 128, unix.IFA_F_NODAD); err != nil && !errors.Is(err, unix.EEXIST) {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot add fd00::1/128 to lo via netlink: %v", err))
		} else if err == nil {
			t.Cleanup(func() {
				_ = nlAddOrDelAddr(false, "lo", fd00, 128, 0)
			})
		}

		agV6Slots := make([]uint32, 0, agent.DNSMaxSlots)
		for i := 0; i < agent.DNSMaxSlots; i++ {
			_, p6 := startEchoDNS(t, "udp6", "[fd00::1]:0", h)
			agV6Slots = append(agV6Slots, p6)
		}
		if err := h.SetDNSSlotPorts(v4Slots, agV6Slots); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.SetDNSSlotPorts(v4Slots, v6Slots) })

		agIP6 := fd00.To16()
		var agIP6Words [4]uint32
		for i := 0; i < 4; i++ {
			agIP6Words[i] = binary.BigEndian.Uint32(agIP6[i*4 : (i+1)*4])
		}
		agInfo := info
		agInfo.Proxy.IP6 = agIP6Words
		if err := h.SendAgentInfo(agInfo); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.SendAgentInfo(info) })

		want := "q1=[fd00::53]:53 q2=[fd00::54]:53"
		if got := runHelper("af_inet6_native_v6_multi_ns"); got != want {
			t.Fatalf("native v6 agent-IP multi-NS: got %q, want %q", got, want)
		}
		var alloc6 dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc6.LookupWithFlags(uint32(0), &alloc6, ebpf.LookupLock); err != nil {
			t.Fatal(err)
		}
		if alloc6.NextSlot != 2 {
			t.Fatalf("native v6 agent-IP expected 2 allocated v6 slots, got %d", alloc6.NextSlot)
		}
	})

	t.Run("CrossNetns_DaemonSet_MultiNS_Interleaved_ExactSNAT", func(t *testing.T) {
		// App in a separate network namespace talking across a veth pair to
		// exact-target slot listeners bound on 10.200.53.1 with SO_ATTACH_BPF
		// (set up via pure-Go RTNETLINK, no external `ip` binary required):
		//   1. Concurrent interleaved NS1/NS2 queries get exact per-NS SNAT.
		//   2. A local peer in the app netns on 127.0.0.1:<slot> sending non-DNS
		//      traffic is NOT falsely SNATed (exact target match).
		//   3. An unsolicited peer in the separate netns (outside the cgroup)
		//      querying 10.200.53.1:<slot> directly is SILENTLY DROPPED.
		//   4. After an intercepted app sends 1 query from fixed source port
		//      41234 and closes, an unsolicited peer reusing the EXACT same
		//      source port 41234 is SILENTLY DROPPED (per-datagram credit).
		pid := os.Getpid()
		vHost := fmt.Sprintf("kpldh%d", pid%100000)
		vApp := fmt.Sprintf("kplda%d", pid%100000)

		nsFD, err := createIsolatedNetns()
		if err != nil {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create netns: %v", err))
		}
		t.Cleanup(func() {
			_ = nlDelLink(vHost)
			_ = unix.Close(nsFD)
		})
		if err := nlCreateVeth(vHost, vApp, nsFD); err != nil {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create veth pair via netlink: %v", err))
		}
		if err := nlAddOrDelAddr(true, vHost, net.IPv4(10, 200, 53, 1), 30, 0); err != nil {
			t.Fatalf("add addr %s: %v", vHost, err)
		}
		if err := nlSetLinkUp(vHost); err != nil {
			t.Fatalf("link up %s: %v", vHost, err)
		}
		if err := runInNetnsFD(nsFD, func() error {
			if err := nlSetLinkUp("lo"); err != nil {
				return fmt.Errorf("lo up: %w", err)
			}
			if err := nlAddOrDelAddr(true, vApp, net.IPv4(10, 200, 53, 2), 30, 0); err != nil {
				return fmt.Errorf("add addr %s: %w", vApp, err)
			}
			if err := nlSetLinkUp(vApp); err != nil {
				return fmt.Errorf("link up %s: %w", vApp, err)
			}
			if err := nlAddDefaultRouteV4(net.IPv4(10, 200, 53, 1)); err != nil {
				return fmt.Errorf("default route: %w", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("configure app netns: %v", err)
		}

		// Bind cross-netns slot listeners explicitly on 10.200.53.1 (never 0.0.0.0)
		// with SO_ATTACH_BPF socket filter attached before bind(); slot 0 = DNSPort.
		xnsV4Slots := make([]uint32, 0, agent.DNSMaxSlots)
		for i := 0; i < agent.DNSMaxSlots; i++ {
			_, p4 := startEchoDNS(t, "udp4", "10.200.53.1:0", h)
			xnsV4Slots = append(xnsV4Slots, p4)
		}
		if err := h.SetDNSSlotPorts(xnsV4Slots, v6Slots); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.SetDNSSlotPorts(v4Slots, v6Slots) })

		xnsIP4, err := IPv4ToUint32("10.200.53.1")
		if err != nil {
			t.Fatal(err)
		}
		xnsIP6, err := ToIPv4MappedIPv6("10.200.53.1")
		if err != nil {
			t.Fatal(err)
		}
		xnsInfo := info
		xnsInfo.DNSPort = int32(xnsV4Slots[0])
		xnsInfo.Proxy = structs.ProxyInfo{IP4: xnsIP4, IP6: xnsIP6, Port: 16789}
		if err := h.SendAgentInfo(xnsInfo); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.SendAgentInfo(info) })

		runInNetns := func(inCgroup bool, mode string, extraEnv ...string) string {
			t.Helper()
			var out []byte
			runErr := runInNetnsFD(nsFD, func() error {
				cmd := exec.Command(appExe(), "-test.run=^$")
				cmd.Env = append(append(os.Environ(), dnsDualStackHelperEnv+"="+mode), extraEnv...)
				if inCgroup {
					cgf, err := os.Open(cg)
					if err != nil {
						return err
					}
					defer func() { _ = cgf.Close() }()
					cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
				}
				var err error
				out, err = cmd.CombinedOutput()
				return err
			})
			if runErr != nil {
				t.Fatalf("cross-netns helper %s failed (%v): %s", mode, runErr, strings.TrimSpace(string(out)))
			}
			line := strings.TrimSpace(string(out))
			s := bufio.NewScanner(strings.NewReader(line))
			if s.Scan() {
				return s.Text()
			}
			return line
		}

		want := "q1=10.96.0.10:53 q2=10.96.0.11:53"
		if got := runInNetns(true, "af_inet6_dualstack_v4mapped_multi_ns"); got != want {
			t.Fatalf("cross-netns dual-stack multi-NS: got %q, want %q", got, want)
		}
		if got := runInNetns(true, "af_inet_multi_ns"); got != want {
			t.Fatalf("cross-netns AF_INET multi-NS: got %q, want %q", got, want)
		}
		var alloc dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc4.LookupWithFlags(uint32(0), &alloc, ebpf.LookupLock); err != nil {
			t.Fatal(err)
		}
		if alloc.NextSlot != 2 {
			t.Fatalf("cross-netns expected 2 allocated slots for NS1+NS2, got %d", alloc.NextSlot)
		}

		// Permanent loopback non-DNS collision guard: a local peer in the app netns
		// bound to 127.0.0.1:<slot_port> must NOT have its source rewritten.
		for i := 0; i < 2; i++ {
			wantCol := fmt.Sprintf("peer=127.0.0.1:%d app_saw_from=127.0.0.1:%d payload=%q", xnsV4Slots[i], xnsV4Slots[i], "not-dns-hello")
			gotCol := runInNetns(true, "xns_loopback_non_dns_collision", fmt.Sprintf("KEPLOY_TEST_SLOT_PORT=%d", xnsV4Slots[i]))
			if gotCol != wantCol {
				t.Fatalf("cross-netns loopback collision (slot %d): got %q, want %q", i, gotCol, wantCol)
			}
		}

		// Permanent unsolicited-peer exposure guard: a peer in the separate netns
		// (outside the intercepted cgroup) querying 10.200.53.1:<slot> directly
		// must be silently dropped (timeout, zero NOERROR, zero REFUSED).
		gotPeer := runInNetns(false, "xns_unsolicited_peer_query",
			fmt.Sprintf("KEPLOY_TEST_SLOT_PORT=%d", xnsV4Slots[0]),
			"KEPLOY_TEST_AGENT_IP=10.200.53.1",
		)
		if gotPeer != "SILENT_DROP" {
			t.Fatalf("unsolicited peer in separate netns was not silently dropped: got %q, want SILENT_DROP", gotPeer)
		}

		// Same-source-port reuse regression probe: an intercepted app sends 1
		// query from fixed source port 41234, gets its answer, and closes its
		// socket; an unsolicited peer outside the cgroup reusing the EXACT same
		// source port 41234 must be silently dropped on both slot 0 and slot 1.
		gotAppFixed := runInNetns(true, "xns_app_fixed_port", "KEPLOY_TEST_APP_SRC_PORT=41234")
		if gotAppFixed != "from=10.96.0.10:53" {
			t.Fatalf("fixed-port app query in separate netns: got %q, want from=10.96.0.10:53", gotAppFixed)
		}
		for i := 0; i < 2; i++ {
			gotReuse := runInNetns(false, "xns_unsolicited_peer_query",
				fmt.Sprintf("KEPLOY_TEST_SLOT_PORT=%d", xnsV4Slots[i]),
				"KEPLOY_TEST_AGENT_IP=10.200.53.1",
				"KEPLOY_TEST_PEER_SRC_PORT=41234",
			)
			if gotReuse != "SILENT_DROP" {
				t.Fatalf("same-source-port (41234) unsolicited peer to 10.200.53.1:%d (slot %d) got %q, want SILENT_DROP", xnsV4Slots[i], i, gotReuse)
			}
		}
	})

	t.Run("ConcurrentFirstSend_NoSlotBurn", func(t *testing.T) {
		// Repeat 20x (reset + 32-worker concurrent burst across 3 nameservers)
		// so a non-exclusive claim regression is caught deterministically.
		for round := 0; round < 20; round++ {
			if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
				t.Fatal(err)
			}
			if got := runHelper("concurrent_first_send_3ns"); got != "concurrent_ok=true" {
				t.Fatalf("round %d: got %q, want concurrent_ok=true", round, got)
			}
			var alloc dnsSlotAlloc
			if err := h.objects.DnsSlotAlloc4.LookupWithFlags(uint32(0), &alloc, ebpf.LookupLock); err != nil {
				t.Fatal(err)
			}
			if alloc.NextSlot != 3 || alloc.Overflow != 0 {
				t.Fatalf("round %d slot burn race detected: next_slot=%d overflow=%d, want next_slot=3 overflow=0", round, alloc.NextSlot, alloc.Overflow)
			}
		}
	})

	t.Run("NoSlotsFallback_DualStackAFInet6_StillSNATs", func(t *testing.T) {
		// Disable slots via ClearDNSSlotPorts: proves legacy cookie fallback
		// still SNATs dual-stack AF_INET6 IPv4-mapped replies cleanly.
		h.ClearDNSSlotPorts()
		t.Cleanup(func() { _ = h.SetDNSSlotPorts(v4Slots, v6Slots) })
		if got := runHelper("af_inet6_dualstack_v4mapped_unconnected"); got != "from=10.96.0.10:53" {
			t.Fatalf("no-slots fallback failed: got %q, want %q", got, "from=10.96.0.10:53")
		}
	})

	t.Run("SlotExhaustion_FailClosed_LiveWarnBeforeShutdown_And_ClearFreesSlots", func(t *testing.T) {
		// Drive the live overflow watcher through the REAL Hooks.Load path
		// (using an isolated BPF collection on its own cgroup via hooksLoadFn)
		// so watcher wiring in Hooks.Load is directly exercised.
		prevPoll := dnsSlotOverflowPollInterval
		prevLoadFn := hooksLoadFn
		dnsSlotOverflowPollInterval = 15 * time.Millisecond
		t.Cleanup(func() {
			dnsSlotOverflowPollInterval = prevPoll
			hooksLoadFn = prevLoadFn
		})

		cg2, err := os.MkdirTemp(root, "keploy-dns-overflow-load-")
		if err != nil {
			t.Fatalf("create cgroup2: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(cg2) })

		logBuf2 := &syncBuffer{}
		logger2 := zap.New(zapcore.NewCore(enc, logBuf2, zapcore.WarnLevel))
		h2 := NewHooks(logger2, &config.Config{})

		var attachedLinks []link.Link
		hooksLoadFn = func(hk *Hooks, _ context.Context, _ agent.HookCfg, _ config.Agent) error {
			sp, err := loadBpf()
			if err != nil {
				return err
			}
			if p := sp.Programs["k_sockops"]; p != nil {
				p.Type = ebpf.SockOps
				p.AttachType = ebpf.AttachCGroupSockOps
			}
			if err := sp.LoadAndAssign(&hk.objects, nil); err != nil {
				return err
			}
			hk.agentRegistrationMap = hk.objects.KeployAgentRegistrationMap
			sl, err := link.Tracepoint("syscalls", "sys_enter_socket", hk.objects.SyscallProbeEntrySocket, nil)
			if err != nil {
				return err
			}
			attachedLinks = append(attachedLinks, sl)
			for _, p := range []struct {
				prog   *ebpf.Program
				attach ebpf.AttachType
			}{
				{hk.objects.K_udp4Sendmsg, ebpf.AttachCGroupUDP4Sendmsg},
				{hk.objects.K_udp4Recvmsg, ebpf.AttachCGroupUDP4Recvmsg},
				{hk.objects.K_dnsEgress, ebpf.AttachCGroupInetEgress},
			} {
				l, err := link.AttachCgroup(link.CgroupOptions{Path: cg2, Attach: p.attach, Program: p.prog})
				if err != nil {
					return err
				}
				attachedLinks = append(attachedLinks, l)
			}
			return nil
		}
		t.Cleanup(func() {
			for _, l := range attachedLinks {
				_ = l.Close()
			}
		})

		g2, gctx2 := errgroup.WithContext(context.Background())
		loadCtx, loadCancel := context.WithCancel(gctx2)
		loadCtx = context.WithValue(loadCtx, models.ErrGroupKey, g2)
		if err := h2.Load(loadCtx, agent.HookCfg{Mode: models.MODE_TEST}, config.Agent{}); err != nil {
			loadCancel()
			_ = g2.Wait()
			t.Fatalf("Hooks.Load: %v", err)
		}
		stopped := false
		t.Cleanup(func() {
			if !stopped {
				loadCancel()
				_ = g2.Wait()
			}
		})

		ovV4Slots := make([]uint32, 0, agent.DNSMaxSlots)
		for i := 0; i < agent.DNSMaxSlots; i++ {
			_, p4 := startEchoDNS(t, "udp4", "127.0.0.1:0", h2)
			ovV4Slots = append(ovV4Slots, p4)
		}
		if err := h2.SendAgentInfo(info); err != nil {
			t.Fatal(err)
		}
		if err := h2.objects.KeployClientRegistrationMap.Update(uint64(0), client, ebpf.UpdateAny); err != nil {
			t.Fatal(err)
		}
		if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0); err == nil {
			_ = unix.Close(fd)
		}
		if err := h2.SetDNSSlotPorts(ovV4Slots, nil); err != nil {
			t.Fatal(err)
		}

		runInCG2 := func(mode string) string {
			t.Helper()
			cgf, err := os.Open(cg2)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cgf.Close() }()
			cmd := exec.Command(appExe(), "-test.run=^$")
			cmd.Env = append(os.Environ(), dnsDualStackHelperEnv+"="+mode)
			cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helper %s failed (%v): %s", mode, err, strings.TrimSpace(string(out)))
			}
			line := strings.TrimSpace(string(out))
			s := bufio.NewScanner(strings.NewReader(line))
			if s.Scan() {
				return s.Text()
			}
			return line
		}

		got := runInCG2("slot_exhaustion_17")
		t.Logf("slot exhaustion result: %s", got)
		if !strings.HasPrefix(got, "slot16_ok=true slot17_err=") {
			t.Fatalf("unexpected slot exhaustion output: %q", got)
		}
		v4Ov, v6Ov := h2.DNSSlotOverflowCounts()
		if v4Ov < 1 || v6Ov != 0 {
			t.Fatalf("DNSSlotOverflowCounts = (%d, %d), want (>=1, 0)", v4Ov, v6Ov)
		}

		// Assert live WARN from Hooks.Load's own watcher arrives BEFORE shutdown!
		deadline := time.Now().Add(2 * time.Second)
		for !strings.Contains(logBuf2.String(), "DNS queries refused: exceeded 16 distinct nameserver slots") && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if !strings.Contains(logBuf2.String(), "DNS queries refused: exceeded 16 distinct nameserver slots") {
			t.Fatalf("expected live WARN from Hooks.Load watcher BEFORE shutdown, got %q", logBuf2.String())
		}

		// Assert CaptureLosses reports the refused DNS queries BEFORE shutdown.
		losses := h2.CaptureLosses()
		foundLoss := false
		for _, l := range losses {
			if l.Kind == models.CaptureLossDNSSlotOverflow && l.Count >= 1 {
				foundLoss = true
			}
		}
		if !foundLoss || !strings.Contains(losses.Text(), "DNS queries refused: more than 16 distinct nameservers") {
			t.Fatalf("CaptureLosses before shutdown = %+v (%q), want CaptureLossDNSSlotOverflow notice", losses, losses.Text())
		}

		// Call ClearDNSSlotPorts mid-run and verify:
		//  1. WARN is not duplicated (once-per-run).
		//  2. CaptureLosses().What matches the carried total Count after clear!
		//  3. BPF counters reset and re-registering ports frees slots cleanly.
		h2.ClearDNSSlotPorts()
		if cnt := strings.Count(logBuf2.String(), "DNS queries refused: exceeded 16 distinct nameserver slots"); cnt != 1 {
			t.Fatalf("expected once-per-run WARN count=1, got %d in %q", cnt, logBuf2.String())
		}
		if v4After, v6After := h2.DNSSlotOverflowCounts(); v4After != 0 || v6After != 0 {
			t.Fatalf("after ClearDNSSlotPorts, overflow = (%d, %d), want (0, 0)", v4After, v6After)
		}
		lossesAfterClear := h2.CaptureLosses()
		wantWhat := fmt.Sprintf("ipv4=%d ipv6=0 (limit %d)", v4Ov, agent.DNSMaxSlots)
		if len(lossesAfterClear) == 0 || lossesAfterClear[0].Count != v4Ov || lossesAfterClear[0].What != wantWhat {
			t.Fatalf("CaptureLosses after clear = %+v, want Count=%d What=%q", lossesAfterClear, v4Ov, wantWhat)
		}
		if err := h2.SetDNSSlotPorts(ovV4Slots, nil); err != nil {
			t.Fatal(err)
		}
		if got := runInCG2("af_inet_unconnected"); got != "from=10.96.0.10:53" {
			t.Fatalf("after freeing slots: got %q, want %q", got, "from=10.96.0.10:53")
		}
		loadCancel()
		stopped = true
		if err := g2.Wait(); err != nil {
			t.Fatalf("Hooks.Load errgroup wait: %v", err)
		}
	})

	t.Run("Perf_PerPacketOverhead", func(t *testing.T) {
		if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
			t.Fatal(err)
		}
		slotLine := runHelper("bench_1000")
		// Also measure legacy cookie-fallback path for direct comparison.
		h.ClearDNSSlotPorts()
		fallbackLine := runHelper("bench_1000")
		_ = h.SetDNSSlotPorts(v4Slots, v6Slots)
		t.Logf("1000x dual-stack UDP DNS round-trip: slot=(%s) fallback=(%s)", slotLine, fallbackLine)
		for _, line := range []string{slotLine, fallbackLine} {
			parts := strings.Fields(line)
			if len(parts) < 2 || !strings.HasPrefix(parts[1], "ns_per_op=") {
				t.Fatalf("unexpected bench output %q", line)
			}
			ns, err := strconv.ParseInt(strings.TrimPrefix(parts[1], "ns_per_op="), 10, 64)
			if err != nil || ns <= 0 {
				t.Fatalf("invalid ns_per_op in %q", line)
			}
		}
	})
}
