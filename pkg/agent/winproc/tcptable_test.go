package winproc

import (
	"encoding/binary"
	"net"
	"net/netip"
	"syscall"
	"testing"
)

type fakeTCP4Row struct {
	state uint32
	laddr [4]byte
	lport uint16
	raddr [4]byte
	rport uint16
	pid   uint32
}

type fakeTCP6Row struct {
	state uint32
	laddr [16]byte
	lport uint16
	raddr [16]byte
	rport uint16
	pid   uint32
}

func buildTCP4Table(rows ...fakeTCP4Row) []byte {
	buf := make([]byte, 4+len(rows)*TCP4Rows.Size)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(rows)))
	for i, r := range rows {
		row := buf[4+i*TCP4Rows.Size : 4+(i+1)*TCP4Rows.Size]
		binary.LittleEndian.PutUint32(row[TCP4Rows.State:], r.state)
		copy(row[TCP4Rows.LocalAddr:TCP4Rows.LocalAddr+4], r.laddr[:])
		// Windows stores the TCP port in network byte order in the low 16 bits of the DWORD.
		binary.BigEndian.PutUint16(row[TCP4Rows.LocalPort:], r.lport)
		copy(row[TCP4Rows.RemoteAddr:TCP4Rows.RemoteAddr+4], r.raddr[:])
		binary.BigEndian.PutUint16(row[TCP4Rows.RemotePort:], r.rport)
		binary.LittleEndian.PutUint32(row[TCP4Rows.Owner:], r.pid)
	}
	return buf
}

func buildTCP6Table(rows ...fakeTCP6Row) []byte {
	buf := make([]byte, 4+len(rows)*TCP6Rows.Size)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(rows)))
	for i, r := range rows {
		row := buf[4+i*TCP6Rows.Size : 4+(i+1)*TCP6Rows.Size]
		copy(row[TCP6Rows.LocalAddr:TCP6Rows.LocalAddr+16], r.laddr[:])
		binary.BigEndian.PutUint16(row[TCP6Rows.LocalPort:], r.lport)
		copy(row[TCP6Rows.RemoteAddr:TCP6Rows.RemoteAddr+16], r.raddr[:])
		binary.BigEndian.PutUint16(row[TCP6Rows.RemotePort:], r.rport)
		binary.LittleEndian.PutUint32(row[TCP6Rows.State:], r.state)
		binary.LittleEndian.PutUint32(row[TCP6Rows.Owner:], r.pid)
	}
	return buf
}

func TestTCPListenerOwnerMatchingAndPrecedence(t *testing.T) {
	v4Loop := [4]byte{127, 0, 0, 1}
	v4Any := [4]byte{0, 0, 0, 0}
	v4LAN := [4]byte{192, 168, 1, 10}
	v6Loop := netip.MustParseAddr("::1").As16()
	v6Any := netip.MustParseAddr("::").As16()
	v6MappedLoop := netip.MustParseAddr("::ffff:127.0.0.1").As16()

	tests := []struct {
		name      string
		v4        []byte
		v6        []byte
		ip        net.IP
		port      uint32
		wantPID   int
		wantFound bool
		wantErr   bool
	}{
		{
			name:      "exact IPv4 loopback match with network byte order port",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 8080, pid: 4242}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      8080,
			wantPID:   4242,
			wantFound: true,
		},
		{
			name:      "non-listen state is ignored",
			v4:        buildTCP4Table(fakeTCP4Row{state: 5, laddr: v4Loop, lport: 8080, pid: 4242}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      8080,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "IPv4 wildcard matches IPv4 loopback",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Any, lport: 8080, pid: 1001}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      8080,
			wantPID:   1001,
			wantFound: true,
		},
		{
			name:      "IPv4 wildcard does not match IPv6 loopback",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Any, lport: 8080, pid: 1001}),
			ip:        net.ParseIP("::1"),
			port:      8080,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "IPv4 loopback does not match IPv6 loopback",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 8080, pid: 1001}),
			ip:        net.ParseIP("::1"),
			port:      8080,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "exact IPv6 loopback match",
			v6:        buildTCP6Table(fakeTCP6Row{state: TCPStateListen, laddr: v6Loop, lport: 9090, pid: 5555}),
			ip:        net.ParseIP("::1"),
			port:      9090,
			wantPID:   5555,
			wantFound: true,
		},
		{
			name:      "IPv6 loopback does not match IPv4 loopback",
			v6:        buildTCP6Table(fakeTCP6Row{state: TCPStateListen, laddr: v6Loop, lport: 9090, pid: 5555}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      9090,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "IPv6-only wildcard does not match IPv4 loopback",
			v6:        buildTCP6Table(fakeTCP6Row{state: TCPStateListen, laddr: v6Any, lport: 3000, pid: 7777}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      3000,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "IPv6 wildcard matches IPv6 loopback",
			v6:        buildTCP6Table(fakeTCP6Row{state: TCPStateListen, laddr: v6Any, lport: 3000, pid: 7777}),
			ip:        net.ParseIP("::1"),
			port:      3000,
			wantPID:   7777,
			wantFound: true,
		},
		{
			name:      "exact IPv4 match beats IPv4 wildcard",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Any, lport: 3000, pid: 2000}, fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 3000, pid: 3000}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      3000,
			wantPID:   3000,
			wantFound: true,
		},
		{
			name:      "exact IPv6 match beats IPv6 wildcard",
			v6:        buildTCP6Table(fakeTCP6Row{state: TCPStateListen, laddr: v6Any, lport: 3000, pid: 1000}, fakeTCP6Row{state: TCPStateListen, laddr: v6Loop, lport: 3000, pid: 2000}),
			ip:        net.ParseIP("::1"),
			port:      3000,
			wantPID:   2000,
			wantFound: true,
		},
		{
			name:      "IPv4-mapped IPv6 destination matches IPv4 listener",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 8080, pid: 8888}),
			ip:        net.ParseIP("::ffff:127.0.0.1"),
			port:      8080,
			wantPID:   8888,
			wantFound: true,
		},
		{
			name:      "IPv4-mapped IPv6 listener in v6 table matches IPv4 destination",
			v6:        buildTCP6Table(fakeTCP6Row{state: TCPStateListen, laddr: v6MappedLoop, lport: 8080, pid: 8889}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      8080,
			wantPID:   8889,
			wantFound: true,
		},
		{
			name:      "non-zero PID preferred over PID 0 at equal rank",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 8080, pid: 0}, fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 8080, pid: 4444}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      8080,
			wantPID:   4444,
			wantFound: true,
		},
		{
			name:      "different LAN IP does not match loopback",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4LAN, lport: 8080, pid: 9001}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      8080,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "exact LAN IP matches LAN IP",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4LAN, lport: 8080, pid: 9001}),
			ip:        net.ParseIP("192.168.1.10"),
			port:      8080,
			wantPID:   9001,
			wantFound: true,
		},
		{
			name:      "port 0 or > 65535 returns not listening",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 80, pid: 1234}),
			ip:        net.ParseIP("127.0.0.1"),
			port:      70000,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:      "nil IP returns not listening",
			v4:        buildTCP4Table(fakeTCP4Row{state: TCPStateListen, laddr: v4Loop, lport: 80, pid: 1234}),
			ip:        nil,
			port:      80,
			wantPID:   0,
			wantFound: false,
		},
		{
			name:    "truncated header errors",
			v4:      []byte{1, 2},
			ip:      net.ParseIP("127.0.0.1"),
			port:    80,
			wantErr: true,
		},
		{
			name: "truncated row payload errors",
			v4: func() []byte {
				b := make([]byte, 12)
				binary.LittleEndian.PutUint32(b[0:4], 2)
				return b
			}(),
			ip:      net.ParseIP("127.0.0.1"),
			port:    80,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pid, found, err := TCPListenerOwner(tc.v4, tc.v6, tc.ip, tc.port)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got pid=%d found=%v err=nil", pid, found)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if pid != tc.wantPID || found != tc.wantFound {
				t.Fatalf("TCPListenerOwner = (%d, %v), want (%d, %v)", pid, found, tc.wantPID, tc.wantFound)
			}
		})
	}
}

func TestReadTCPTableResizesOnInsufficientBuffer(t *testing.T) {
	const errInsufficient = syscall.Errno(122)

	// Headroom absorbs table growth between the size probe and the retry:
	// try 1 reports 100 bytes needed; by try 2 the table grew to 120 bytes,
	// which fits in 100+32=132 bytes in a single retry (tries=2) only because
	// ReadTCPTable adds headroom.
	t.Run("headroom_absorbs_growth_between_probe_and_read", func(t *testing.T) {
		calls := 0
		buf, err := ReadTCPTable(64, 32, 2, errInsufficient, func(buf []byte, size *uint32) syscall.Errno {
			calls++
			if calls == 1 {
				*size = 100
				return errInsufficient
			}
			// Table grew from 100 to 120 bytes between try 1 and try 2.
			if uint32(len(buf)) < 120 {
				*size = 120
				return errInsufficient
			}
			binary.LittleEndian.PutUint32(buf[0:4], 11)
			return 0
		})
		if err != nil {
			t.Fatalf("ReadTCPTable failed despite headroom: %v", err)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
		if got := binary.LittleEndian.Uint32(buf[0:4]); got != 11 {
			t.Fatalf("buffer header = %d, want 11", got)
		}
	})

	// Multi-step resize when the table grows faster than headroom on the first retry.
	t.Run("multi_step_growth", func(t *testing.T) {
		var seenSizes []uint32
		calls := 0
		buf, err := ReadTCPTable(64, 32, 4, errInsufficient, func(buf []byte, size *uint32) syscall.Errno {
			calls++
			seenSizes = append(seenSizes, uint32(len(buf)))
			if calls < 3 {
				*size = uint32(len(buf)) + 100
				return errInsufficient
			}
			binary.LittleEndian.PutUint32(buf[0:4], 7)
			return 0
		})
		if err != nil {
			t.Fatalf("ReadTCPTable failed: %v", err)
		}
		if calls != 3 {
			t.Fatalf("calls = %d, want 3 (sizes=%v)", calls, seenSizes)
		}
		if got := binary.LittleEndian.Uint32(buf[0:4]); got != 7 {
			t.Fatalf("buffer header = %d, want 7", got)
		}
	})

	// Exhausting retries fails cleanly.
	if _, err := ReadTCPTable(32, 16, 2, errInsufficient, func(_ []byte, size *uint32) syscall.Errno {
		*size += 64
		return errInsufficient
	}); err == nil {
		t.Fatal("expected error when table keeps growing past tries")
	}

	// Non-resize error propagates immediately.
	otherCalls := 0
	if _, err := ReadTCPTable(32, 16, 4, errInsufficient, func(_ []byte, _ *uint32) syscall.Errno {
		otherCalls++
		return syscall.Errno(5)
	}); err == nil || otherCalls != 1 {
		t.Fatalf("expected immediate error on non-resize errno, got err=%v calls=%d", err, otherCalls)
	}
}

func TestDescendsByCreation(t *testing.T) {
	type proc struct {
		ppid    int
		created uint64
		alive   bool
	}
	run := func(table map[int]proc, pid, ancestor int) bool {
		return DescendsByCreation(pid, ancestor,
			func(p int) (int, bool) {
				info, ok := table[p]
				return info.ppid, ok
			},
			func(p int) (uint64, bool) {
				info, ok := table[p]
				return info.created, ok && info.alive
			},
		)
	}

	base := map[int]proc{
		100: {ppid: 4, created: 10, alive: true},
		200: {ppid: 100, created: 20, alive: true},
		300: {ppid: 200, created: 20, alive: true}, // same clock tick as parent
		400: {ppid: 4, created: 30, alive: true},
	}
	if !run(base, 100, 100) {
		t.Fatal("process must descend from itself")
	}
	if !run(base, 200, 100) {
		t.Fatal("direct child must descend from parent")
	}
	if !run(base, 300, 100) {
		t.Fatal("grandchild (including equal creation tick) must descend from grandparent")
	}
	if run(base, 100, 300) {
		t.Fatal("ancestor must not descend from grandchild")
	}
	if run(base, 400, 100) {
		t.Fatal("unrelated process must not descend from ancestor")
	}
	for _, pair := range [][2]int{{0, 0}, {100, 0}, {0, 100}, {-1, 100}, {100, -1}} {
		if run(base, pair[0], pair[1]) {
			t.Fatalf("non-positive pid/ancestor (%d, %d) must never descend", pair[0], pair[1])
		}
	}

	// Recycled parent PID: parent created after child must be rejected.
	recycled := map[int]proc{
		100: {ppid: 4, created: 10, alive: true},
		200: {ppid: 100, created: 50, alive: true}, // newer than child 300
		300: {ppid: 200, created: 30, alive: true},
	}
	if run(recycled, 300, 200) || run(recycled, 300, 100) {
		t.Fatal("recycled parent PID created after child must not match")
	}

	// Exited intermediate parent breaks lineage.
	exitedParent := map[int]proc{
		100: {ppid: 4, created: 10, alive: true},
		200: {ppid: 100, created: 20, alive: false},
		300: {ppid: 200, created: 30, alive: true},
	}
	if run(exitedParent, 300, 100) {
		t.Fatal("exited intermediate parent must break lineage")
	}

	// Self-loop and two-node cycle terminate cleanly and return false.
	cycles := map[int]proc{
		10: {ppid: 10, created: 1, alive: true},
		20: {ppid: 21, created: 1, alive: true},
		21: {ppid: 20, created: 1, alive: true},
	}
	if run(cycles, 10, 100) || run(cycles, 20, 100) {
		t.Fatal("cycle in parent map must return false")
	}

	// Depth guard: chain deeper than DescendsMaxDepth returns false.
	deep := map[int]proc{1: {ppid: 0, created: 1, alive: true}}
	for p := 2; p <= DescendsMaxDepth+5; p++ {
		deep[p] = proc{ppid: p - 1, created: uint64(p), alive: true}
	}
	if !run(deep, DescendsMaxDepth+1, 1) {
		t.Fatal("chain exactly at max depth should succeed")
	}
	if run(deep, DescendsMaxDepth+2, 1) {
		t.Fatal("chain exceeding max depth must stop and return false")
	}
}

func TestTCPConnOwner(t *testing.T) {
	client := netip.MustParseAddrPort("127.0.0.1:50123")
	server := netip.MustParseAddrPort("127.0.0.1:16789")
	v4 := buildTCP4Table(fakeTCP4Row{
		state: 5,
		laddr: [4]byte{127, 0, 0, 1},
		lport: 50123,
		raddr: [4]byte{127, 0, 0, 1},
		rport: 16789,
		pid:   4321,
	})
	v6 := buildTCP6Table()
	pid, err := TCPConnOwner(v4, v6, client, server)
	if err != nil || pid != 4321 {
		t.Fatalf("TCPConnOwner = (%d, %v), want (4321, nil)", pid, err)
	}
}
