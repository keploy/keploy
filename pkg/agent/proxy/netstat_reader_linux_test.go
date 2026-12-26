//go:build linux

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.uber.org/zap"
)

// referenceParseListenDrops is the original split+fields parser kept in tests
// to prove exact equivalence of netstatColCache.parse on every input.
func referenceParseListenDrops(b []byte) (uint64, error) {
	var names [][]byte
	for _, line := range bytes.Split(b, []byte("\n")) {
		f := bytes.Fields(line)
		if len(f) == 0 || string(f[0]) != "TcpExt:" {
			continue
		}
		if names == nil {
			names = f
			continue
		}
		if len(f) != len(names) {
			return 0, fmt.Errorf("the network namespace's TcpExt counters have %d values for %d names", len(f)-1, len(names)-1)
		}
		for i, n := range names {
			if string(n) == "ListenDrops" {
				v, err := strconv.ParseUint(string(f[i]), 10, 64)
				if err != nil {
					return 0, fmt.Errorf("the network namespace's ListenDrops %q: %v", f[i], err)
				}
				return v, nil
			}
		}
		return 0, errors.New("the network namespace's TCP counters have no ListenDrops")
	}
	return 0, errors.New("the network namespace's TCP counters have no TcpExt values")
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestNetstatColCacheEquivalenceAndColumnShift(t *testing.T) {
	liveBytes, err := os.ReadFile("/proc/self/net/netstat")
	if err != nil {
		t.Fatalf("read /proc/self/net/netstat: %v", err)
	}

	cases := []struct {
		name string
		data []byte
	}{
		{"live /proc/self/net/netstat", liveBytes},
		{"standard", []byte("TcpExt: SyncookiesSent EmbryonicRsts ListenOverflows ListenDrops TCPBacklogDrop\nTcpExt: 0 5 2 3 0\nIpExt: InNoRoutes\nIpExt: 0\n")},
		{"column shifted right", []byte("TcpExt: SyncookiesSent ExtraCol1 ExtraCol2 ListenOverflows ListenDrops\nTcpExt: 1 2 3 4 42\n")},
		{"column shifted to first", []byte("TcpExt: ListenDrops SyncookiesSent\nTcpExt: 77 9\n")},
		{"tabs and crlf and leading space", []byte("  \tTcpExt:\tA\tListenDrops\tB\r\n\t TcpExt:  10\t 999\t 20 \r\n")},
		{"IpExt before TcpExt", []byte("IpExt: ListenDrops\nIpExt: 888\nTcpExt: A ListenDrops\nTcpExt: 1 12\n")},
		{"uint64 max", []byte(fmt.Sprintf("TcpExt: ListenDrops\nTcpExt: %d\n", uint64(math.MaxUint64)))},
		{"uint64 overflow", []byte("TcpExt: ListenDrops\nTcpExt: 18446744073709551616\n")},
		{"negative value", []byte("TcpExt: ListenDrops\nTcpExt: -1\n")},
		{"non-numeric value", []byte("TcpExt: ListenDrops\nTcpExt: abc\n")},
		{"missing ListenDrops", []byte("TcpExt: SyncookiesSent EmbryonicRsts\nTcpExt: 0 5\n")},
		{"missing ListenDrops and count mismatch", []byte("TcpExt: SyncookiesSent EmbryonicRsts\nTcpExt: 0\n")},
		{"too few values", []byte("TcpExt: SyncookiesSent ListenDrops\nTcpExt: 0\n")},
		{"too many values", []byte("TcpExt: SyncookiesSent ListenDrops\nTcpExt: 0 1 2\n")},
		{"no values line", []byte("TcpExt: SyncookiesSent ListenDrops\n")},
		{"no TcpExt", []byte("IpExt: InNoRoutes ListenDrops\nIpExt: 0 99\n")},
		{"empty TcpExt lines", []byte("TcpExt:\nTcpExt:\n")},
		{"empty input", []byte("")},
	}

	// Reuse a single cache across all cases in sequence so header changes,
	// column shifts, and errors exercise cache invalidation and recaching.
	var reused netstatColCache
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantV, wantErr := referenceParseListenDrops(tc.data)

			gotFresh, gotFreshErr := parseListenDrops(tc.data)
			if (gotFreshErr == nil) != (wantErr == nil) || gotFresh != wantV {
				t.Fatalf("fresh parseListenDrops = (%d, %v), want (%d, %v)", gotFresh, gotFreshErr, wantV, wantErr)
			}
			if wantErr != nil && gotFreshErr.Error() != wantErr.Error() {
				t.Fatalf("fresh error = %q, want %q", gotFreshErr.Error(), wantErr.Error())
			}

			gotCached, gotCachedErr := reused.parse(tc.data)
			if (gotCachedErr == nil) != (wantErr == nil) || gotCached != wantV {
				t.Fatalf("reused cache.parse = (%d, %v), want (%d, %v)", gotCached, gotCachedErr, wantV, wantErr)
			}
			if wantErr != nil && gotCachedErr.Error() != wantErr.Error() {
				t.Fatalf("reused error = %q, want %q", gotCachedErr.Error(), wantErr.Error())
			}

			// Second consecutive call hits the cached header fast path on valid inputs.
			gotSecond, gotSecondErr := reused.parse(tc.data)
			if (gotSecondErr == nil) != (wantErr == nil) || gotSecond != wantV {
				t.Fatalf("second cache.parse = (%d, %v), want (%d, %v)", gotSecond, gotSecondErr, wantV, wantErr)
			}
		})
	}
}

func makeLargeNetstatFixture(totalTargetBytes int, listenDrops uint64) []byte {
	var hdr, vals strings.Builder
	hdr.WriteString("TcpExt:")
	vals.WriteString("TcpExt:")
	for i := 0; hdr.Len()+vals.Len() < totalTargetBytes; i++ {
		fmt.Fprintf(&hdr, " MetricCol%05d", i)
		fmt.Fprintf(&vals, " %d", i)
	}
	hdr.WriteString(" ListenDrops\n")
	fmt.Fprintf(&vals, " %d\n", listenDrops)
	return []byte(hdr.String() + vals.String())
}

func TestNetstatReaderLargeFileFallbackAndBoundary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "netstat")

	var r netstatReader
	defer r.close()

	// 1) >16 KB fixture (~28 KB) where ListenDrops sits well past byte 16384.
	large := makeLargeNetstatFixture(28*1024, 12345)
	if len(large) <= netstatBufSize {
		t.Fatalf("fixture too small: %d bytes", len(large))
	}
	if err := os.WriteFile(path, large, 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := r.readPath(path, 1, 1)
	if err != nil || v != 12345 {
		t.Fatalf("large (>16KB) read = (%d, %v), want (12345, nil)", v, err)
	}

	// 2) Exact 16,384-byte boundary file.
	base := "TcpExt: A ListenDrops\nTcpExt: 1 6789\nIpExt: Pad\nIpExt: "
	padLen := netstatBufSize - len(base) - 1
	exact16K := []byte(base + strings.Repeat("0", padLen) + "\n")
	if len(exact16K) != netstatBufSize {
		t.Fatalf("exact16K len = %d, want %d", len(exact16K), netstatBufSize)
	}
	if err := os.WriteFile(path, exact16K, 0o600); err != nil {
		t.Fatal(err)
	}
	v, err = r.readPath(path, 1, 1)
	if err != nil || v != 6789 {
		t.Fatalf("exact 16KB read = (%d, %v), want (6789, nil)", v, err)
	}

	// 3) Back to small file (<16 KB) on the same reader: single pread fast path.
	small := []byte("TcpExt: A ListenDrops\nTcpExt: 1 99\n")
	if err := os.WriteFile(path, small, 0o600); err != nil {
		t.Fatal(err)
	}
	v, err = r.readPath(path, 1, 1)
	if err != nil || v != 99 {
		t.Fatalf("small after large read = (%d, %v), want (99, nil)", v, err)
	}
}

func TestNetstatReaderReopenOnErrorEOFAndNamespaceSwitch(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "netstat-a")
	pathB := filepath.Join(dir, "netstat-b")

	if err := os.WriteFile(pathA, []byte("TcpExt: A ListenDrops\nTcpExt: 0 11\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte("TcpExt: B C ListenDrops\nTcpExt: 1 2 22\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var r netstatReader
	defer r.close()

	// Initial open + read.
	v, err := r.readPath(pathA, 10, 100)
	if err != nil || v != 11 {
		t.Fatalf("initial read = (%d, %v), want (11, nil)", v, err)
	}

	// Simulate an underlying pread error on the cached fd (e.g. EBADF) without
	// closing any unrelated fd: save real fd, inject -1, expect automatic reopen.
	r.mu.Lock()
	savedFD := r.fd
	r.fd = -1
	r.mu.Unlock()
	t.Cleanup(func() {
		if savedFD >= 0 {
			_ = os.NewFile(uintptr(savedFD), "saved").Close()
		}
	})
	v, err = r.readPath(pathA, 10, 100)
	if err != nil || v != 11 {
		t.Fatalf("read after cached fd error = (%d, %v), want (11, nil)", v, err)
	}
	_ = os.NewFile(uintptr(savedFD), "saved").Close()
	savedFD = -1

	// Simulate EOF on stale unlinked inode: truncate old file to 0, then atomically
	// replace pathA with a new inode containing updated content.
	if err := os.Truncate(pathA, 0); err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(dir, "netstat-a.new")
	if err := os.WriteFile(tmpPath, []byte("TcpExt: A ListenDrops\nTcpExt: 0 33\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, pathA); err != nil {
		t.Fatal(err)
	}
	v, err = r.readPath(pathA, 10, 100)
	if err != nil || v != 33 {
		t.Fatalf("read after EOF + atomic replace = (%d, %v), want (33, nil)", v, err)
	}

	// Simulate namespace switch (new nsIno): forces close + reopen.
	if err := os.WriteFile(pathA, []byte("TcpExt: A ListenDrops\nTcpExt: 0 44\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err = r.readPath(pathA, 10, 200)
	if err != nil || v != 44 {
		t.Fatalf("read after namespace switch = (%d, %v), want (44, nil)", v, err)
	}

	// Simulate path swap: closes old fd, resets cache, opens pathB.
	v, err = r.readPath(pathB, 10, 200)
	if err != nil || v != 22 {
		t.Fatalf("read after path swap = (%d, %v), want (22, nil)", v, err)
	}
}

func TestNetstatReaderLiveProcNetstatFreshnessAndZeroFDLeaks(t *testing.T) {
	before := countOpenFDs(t)

	// Prove the kept-open descriptor actually observes live counter changes
	// between two reads on the SAME descriptor: open a loopback listener with
	// backlog 0, overfill its accept queue without accepting, and assert the
	// second read on the same netstatReader reports a strictly higher value.
	{
		var r netstatReader
		v1, err := r.readPath("/proc/self/net/netstat", 1, 1)
		if err != nil {
			r.close()
			t.Fatalf("initial live netstat read: %v", err)
		}
		lfd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			r.close()
			t.Fatalf("socket: %v", err)
		}
		sa := &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}
		if err := syscall.Bind(lfd, sa); err != nil {
			_ = syscall.Close(lfd)
			r.close()
			t.Fatalf("bind: %v", err)
		}
		if err := syscall.Listen(lfd, 0); err != nil {
			_ = syscall.Close(lfd)
			r.close()
			t.Fatalf("listen(backlog=0): %v", err)
		}
		boundSA, err := syscall.Getsockname(lfd)
		if err != nil {
			_ = syscall.Close(lfd)
			r.close()
			t.Fatalf("getsockname: %v", err)
		}
		addr := fmt.Sprintf("127.0.0.1:%d", boundSA.(*syscall.SockaddrInet4).Port)

		// Dial enough concurrent loopback connections to overflow backlog=0
		// without calling Accept, forcing kernel TcpExt ListenDrops to increment.
		var conns []net.Conn
		var dialMu sync.Mutex
		var dialWG sync.WaitGroup
		for i := 0; i < 16; i++ {
			dialWG.Add(1)
			go func() {
				defer dialWG.Done()
				c, dialErr := net.DialTimeout("tcp", addr, 150*time.Millisecond)
				if dialErr == nil {
					dialMu.Lock()
					conns = append(conns, c)
					dialMu.Unlock()
				}
			}()
		}
		dialWG.Wait()

		var v2 uint64
		deadline := time.Now().Add(500 * time.Millisecond)
		for {
			v2, err = r.readPath("/proc/self/net/netstat", 1, 1)
			if err != nil {
				for _, c := range conns {
					_ = c.Close()
				}
				_ = syscall.Close(lfd)
				r.close()
				t.Fatalf("second live netstat read on same descriptor: %v", err)
			}
			if v2 > v1 || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		for _, c := range conns {
			_ = c.Close()
		}
		_ = syscall.Close(lfd)
		r.close()
		if v2 <= v1 {
			t.Fatalf("kept-open netstatReader did not observe live ListenDrops increment on same descriptor: v1=%d v2=%d", v1, v2)
		}
	}

	for cycle := 0; cycle < 50; cycle++ {
		var r netstatReader
		for i := 0; i < 5; i++ {
			v, err := r.readPath("/proc/self/net/netstat", 1, 1)
			if err != nil {
				r.close()
				t.Fatalf("cycle %d read %d: %v", cycle, i, err)
			}
			if i == 0 && cycle == 0 {
				raw, err := os.ReadFile("/proc/self/net/netstat")
				if err != nil {
					r.close()
					t.Fatal(err)
				}
				want, err := referenceParseListenDrops(raw)
				if err != nil {
					r.close()
					t.Fatal(err)
				}
				// ListenDrops is monotonically non-decreasing; allow >= if host dropped concurrently.
				if want < v && v-want > 1000 {
					r.close()
					t.Fatalf("live netstat mismatch: reader=%d ref=%d", v, want)
				}
			}
		}
		r.close()
	}

	// Also test full Proxy listen -> ListenDrops -> closeAccepts lifecycle.
	for cycle := 0; cycle < 20; cycle++ {
		p := New(zap.NewNop(), plainDestInfo{}, config.New())
		p.SetListenerCounter(&fakeCounter{})
		ln, err := p.listen(context.Background(), "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.ListenDrops(); err != nil {
			_ = ln.Close()
			p.closeAccepts()
			t.Fatalf("cycle %d ListenDrops: %v", cycle, err)
		}
		if _, err := p.ListenerOwnDrops(); err != nil {
			_ = ln.Close()
			p.closeAccepts()
			t.Fatalf("cycle %d ListenerOwnDrops: %v", cycle, err)
		}
		_ = ln.Close()
		p.closeAccepts()
	}

	after := countOpenFDs(t)
	if after > before {
		t.Fatalf("fd leak detected: before=%d after=%d (leaked %d fds)", before, after, after-before)
	}
}

func TestNetstatReaderConcurrentReadAndCloseRace(t *testing.T) {
	before := countOpenFDs(t)
	for round := 0; round < 50; round++ {
		p := New(zap.NewNop(), plainDestInfo{}, config.New())
		p.SetListenerCounter(&fakeCounter{})
		ln, err := p.listen(context.Background(), "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := 0; i < 20; i++ {
					if id%2 == 0 {
						_, _ = p.ListenDrops()
					} else {
						_, _ = p.ListenerOwnDrops()
					}
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = ln.Close()
			p.closeAccepts()
		}()
		close(start)
		wg.Wait()
		// Idempotent close after race.
		p.netstat.close()
	}
	after := countOpenFDs(t)
	if after > before {
		t.Fatalf("fd leak after concurrent read/close race: before=%d after=%d", before, after)
	}
}

func BenchmarkParseListenDropsReference(b *testing.B) {
	data, err := os.ReadFile("/proc/self/net/netstat")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := referenceParseListenDrops(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseListenDropsCached(b *testing.B) {
	data, err := os.ReadFile("/proc/self/net/netstat")
	if err != nil {
		b.Fatal(err)
	}
	var c netstatColCache
	if _, err := c.parse(data); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.parse(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadNetstatReference(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		data, err := os.ReadFile("/proc/self/net/netstat")
		if err != nil {
			b.Fatal(err)
		}
		if _, err := referenceParseListenDrops(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadNetstatCached(b *testing.B) {
	var r netstatReader
	defer r.close()
	if _, err := r.readPath("/proc/self/net/netstat", 1, 1); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.readPath("/proc/self/net/netstat", 1, 1); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProxyListenerOwnDrops(b *testing.B) {
	p := New(zap.NewNop(), plainDestInfo{}, config.New())
	p.SetListenerCounter(&fakeCounter{})
	ln, err := p.listen(context.Background(), "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = ln.Close()
		p.closeAccepts()
	}()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.ListenerOwnDrops(); err != nil {
			b.Fatal(err)
		}
	}
}
