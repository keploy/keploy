//go:build linux && proxyconns_integration

package linux

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"github.com/miekg/dns"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
)

// assertSelfHasNoWildcardTCPDNSSockets verifies /proc/net/tcp and /proc/net/tcp6
// hold zero LISTEN sockets owned by this PID on 0.0.0.0:<dnsPort> or [::]:<dnsPort>.
func assertSelfHasNoWildcardTCPDNSSockets(t *testing.T, dnsPort uint32) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	inodes := map[string]bool{}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
			inodes[target[len("socket:["):len(target)-1]] = true
		}
	}
	portHex := fmt.Sprintf(":%04X", dnsPort)
	for _, proc := range []struct {
		path     string
		wildcard string
	}{
		{"/proc/net/tcp", "00000000" + portHex},
		{"/proc/net/tcp6", "00000000000000000000000000000000" + portHex},
	} {
		f, err := os.Open(proc.path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		_ = sc.Scan()
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 {
				continue
			}
			// fields[3] == "0A" is TCP_LISTEN.
			if inodes[fields[9]] && fields[3] == "0A" && fields[1] == proc.wildcard {
				_ = f.Close()
				t.Fatalf("wildcard TCP DNS LISTEN socket owned by test PID in %s: %s", proc.path, sc.Text())
			}
		}
		_ = f.Close()
	}
}

// TestTCPDNSAppHelper is a re-exec helper invoked inside an intercepted cgroup
// by TestStartProxy_TCPDNSExactBindAndRedirectGate.
func TestTCPDNSAppHelper(t *testing.T) {
	mode := os.Getenv("KEPLOY_TCPDNS_HELPER_MODE")
	if mode == "" {
		t.Skip("helper invoked directly")
	}
	nsAddr := os.Getenv("KEPLOY_TCPDNS_HELPER_NS")
	if nsAddr == "" {
		t.Fatal("missing KEPLOY_TCPDNS_HELPER_NS")
	}

	switch mode {
	case "tcp4":
		c := &dns.Client{Net: "tcp4", Timeout: 3 * time.Second}
		m := new(dns.Msg)
		m.SetQuestion("svc-a.example.internal.", dns.TypeA)
		co, err := c.Dial(nsAddr)
		if err != nil {
			t.Fatalf("tcp4 dial %s: %v", nsAddr, err)
		}
		defer func() { _ = co.Close() }()
		localAP := co.LocalAddr().(*net.TCPAddr).AddrPort()
		resp, _, err := c.ExchangeWithConn(m, co)
		if err != nil {
			t.Fatalf("tcp4 DNS exchange %s: %v", nsAddr, err)
		}
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) == 0 {
			t.Fatalf("tcp4 DNS reply = %v, want NOERROR with answer", resp)
		}
		// When KEPLOY_TCPDNS_HELPER_READY is set, publish local=<addr:port> and
		// hold the connection open until KEPLOY_TCPDNS_HELPER_DONE appears so
		// the parent can inspect dns_tcp_credits before k_app_conn_release runs
		// (verifying post-SYN PSH+ACK segments did not re-mint a credit).
		if readyPath := os.Getenv("KEPLOY_TCPDNS_HELPER_READY"); readyPath != "" {
			tmpPath := readyPath + ".tmp"
			if err := os.WriteFile(tmpPath, []byte(localAP.String()), 0o600); err != nil {
				t.Fatalf("write ready tmp file: %v", err)
			}
			if err := os.Rename(tmpPath, readyPath); err != nil {
				t.Fatalf("rename ready file: %v", err)
			}
			donePath := os.Getenv("KEPLOY_TCPDNS_HELPER_DONE")
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, serr := os.Stat(donePath); serr == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		fmt.Printf("HELPER_TCP4_OK local=%s answers=%d\n", localAP.String(), len(resp.Answer))

	case "tcp6_v4mapped":
		// Explicitly open a dual-stack AF_INET6 socket connecting to ::ffff:<nsIP>:53,
		// matching JVM / Netty default dual-stack TCP DNS fallback (Go's net.Dial("tcp6", ...)
		// rejects IPv4-mapped literals before calling connect(2)).
		ipStr, portStr, err := net.SplitHostPort(nsAddr)
		if err != nil {
			t.Fatalf("split %s: %v", nsAddr, err)
		}
		ip4 := net.ParseIP(ipStr).To4()
		if ip4 == nil {
			t.Fatalf("not ipv4: %s", ipStr)
		}
		var portNum int
		if _, err := fmt.Sscanf(portStr, "%d", &portNum); err != nil {
			t.Fatalf("port %s: %v", portStr, err)
		}
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM, 0)
		if err != nil {
			t.Fatalf("socket AF_INET6: %v", err)
		}
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
		sa := &unix.SockaddrInet6{Port: portNum}
		sa.Addr[10], sa.Addr[11] = 0xff, 0xff
		copy(sa.Addr[12:16], ip4)
		if err := unix.Connect(fd, sa); err != nil {
			_ = unix.Close(fd)
			t.Fatalf("connect AF_INET6 ::ffff:%s:%d: %v", ipStr, portNum, err)
		}
		f := os.NewFile(uintptr(fd), "tcp6-v4mapped")
		rawConn, err := net.FileConn(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("FileConn: %v", err)
		}
		defer func() { _ = rawConn.Close() }()
		_ = rawConn.SetDeadline(time.Now().Add(3 * time.Second))
		dc := &dns.Conn{Conn: rawConn}
		m := new(dns.Msg)
		m.SetQuestion("svc-a.example.internal.", dns.TypeA)
		if err := dc.WriteMsg(m); err != nil {
			t.Fatalf("write tcp6 v4-mapped DNS query: %v", err)
		}
		resp, err := dc.ReadMsg()
		if err != nil {
			t.Fatalf("read tcp6 v4-mapped DNS reply: %v", err)
		}
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) == 0 {
			t.Fatalf("tcp6 v4-mapped DNS reply = %v, want NOERROR with answer", resp)
		}
		fmt.Printf("HELPER_TCP6_OK answers=%d\n", len(resp.Answer))

	case "udp_truncated_tcp_fallback":
		// 1. Send UDP query for big-tcp.example.internal. TXT (4x 200B -> >512B -> TC=1).
		udpClient := &dns.Client{Net: "udp4", Timeout: 3 * time.Second}
		q := new(dns.Msg)
		q.SetQuestion("big-tcp.example.internal.", dns.TypeTXT)
		udpResp, _, err := udpClient.Exchange(q, nsAddr)
		if err != nil {
			t.Fatalf("udp4 query for big-tcp: %v", err)
		}
		if !udpResp.Truncated {
			t.Fatalf("expected truncated UDP reply (TC=1) for big-tcp.example.internal., got truncated=false answers=%d", len(udpResp.Answer))
		}
		// 2. Retry over TCP to port 53 and verify full 4-record TXT response.
		tcpClient := &dns.Client{Net: "tcp4", Timeout: 3 * time.Second}
		tcpResp, _, err := tcpClient.Exchange(q, nsAddr)
		if err != nil {
			t.Fatalf("tcp4 fallback query for big-tcp: %v", err)
		}
		if tcpResp.Truncated || tcpResp.Rcode != dns.RcodeSuccess || len(tcpResp.Answer) != 4 {
			t.Fatalf("tcp4 fallback reply = (rcode=%s truncated=%v answers=%d), want NOERROR truncated=false answers=4",
				dns.RcodeToString[tcpResp.Rcode], tcpResp.Truncated, len(tcpResp.Answer))
		}
		fmt.Printf("HELPER_FALLBACK_OK udp_tc=%v tcp_answers=%d\n", udpResp.Truncated, len(tcpResp.Answer))

	case "tcp4_direct_expect_rejected":
		c := &dns.Client{Net: "tcp4", Timeout: 2 * time.Second}
		m := new(dns.Msg)
		m.SetQuestion("svc-a.example.internal.", dns.TypeA)
		resp, _, err := c.Exchange(m, nsAddr)
		if err == nil {
			t.Fatalf("unredirected in-cgroup direct TCP query to %s was answered (rcode=%s answers=%d), want reset/close",
				nsAddr, dns.RcodeToString[resp.Rcode], len(resp.Answer))
		}
		fmt.Printf("HELPER_DIRECT_REJECTED err=%v\n", err)

	case "tcp4_aborted_syn":
		var sport int
		if _, err := fmt.Sscanf(os.Getenv("KEPLOY_TCPDNS_HELPER_SPORT"), "%d", &sport); err != nil || sport <= 0 {
			t.Fatalf("invalid KEPLOY_TCPDNS_HELPER_SPORT=%q", os.Getenv("KEPLOY_TCPDNS_HELPER_SPORT"))
		}
		d := net.Dialer{
			LocalAddr: &net.TCPAddr{IP: net.IPv4(10, 202, 0, 2), Port: sport},
			Timeout:   250 * time.Millisecond,
			Control: func(_, _ string, rc syscall.RawConn) error {
				var serr error
				if err := rc.Control(func(fd uintptr) {
					serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
				}); err != nil {
					return err
				}
				return serr
			},
		}
		conn, err := d.Dial("tcp4", nsAddr)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("expected aborted/timed-out SYN to %s while target IP removed, but dial succeeded", nsAddr)
		}
		fmt.Printf("HELPER_ABORTED_SYN_OK sport=%d err=%v\n", sport, err)

	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

// TestStartProxy_TCPDNSExactBindAndRedirectGate proves end-to-end with real
// StartProxy, real eBPF hooks (connect4, connect6, udp4/6, dns_egress),
// and cross-netns DaemonSet veths (works on both Linux 5.10 VMs and 6.12):
//  1. TCP DNS binds ONLY exact redirect targets (zero wildcard [::]/0.0.0.0).
//  2. An outsider TCP client in another netns (not in cgroup) hitting the bind
//     target gets closed with NO answer in both test and record modes (zero
//     mock injection, counted, and logged once per peer IP).
//  3. An outsider hitting another local address on DNSPort gets ECONNREFUSED.
//  4. A stale TCP SYN credit (> 2 s old) is rejected and deleted.
//  5. An in-cgroup app's TCP DNS queries (IPv4, dual-stack IPv6 v4-mapped,
//     truncated UDP -> TCP fallback, and Netty 4.1.118 TCP fallback when
//     KEPLOY_NETTY_CP is set) succeed and consume their dns_tcp_credits entry.
func TestStartProxy_TCPDNSExactBindAndRedirectGate(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatal(err)
	}

	// Set up two isolated veth pairs in DaemonSet shape:
	//  - Target pair: agent 10.202.0.1/30 <-> peer netns 10.202.0.2/30
	//  - Non-target local pair: host 10.202.1.1/30 <-> peer netns 10.202.1.2/30
	pidTag := os.Getpid() % 100000
	vH1, vP1 := fmt.Sprintf("kpt1h%d", pidTag), fmt.Sprintf("kpt1p%d", pidTag)
	vH2, vP2 := fmt.Sprintf("kpt2h%d", pidTag), fmt.Sprintf("kpt2p%d", pidTag)
	nsFD, err := createIsolatedNetns()
	if err != nil {
		if os.Getenv("KEPLOY_DNS_CROSSNETNS_REQUIRED") == "1" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	t.Cleanup(func() {
		_ = nlDelLink(vH1)
		_ = nlDelLink(vH2)
		_ = unix.Close(nsFD)
	})
	if err := nlCreateVeth(vH1, vP1, nsFD); err != nil {
		if os.Getenv("KEPLOY_DNS_CROSSNETNS_REQUIRED") == "1" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	if err := nlCreateVeth(vH2, vP2, nsFD); err != nil {
		t.Fatal(err)
	}
	for _, cfgLink := range []struct {
		name string
		ip   net.IP
	}{
		{vH1, net.IPv4(10, 202, 0, 1)},
		{vH2, net.IPv4(10, 202, 1, 1)},
	} {
		if err := nlAddOrDelAddr(true, cfgLink.name, cfgLink.ip, 30, 0); err != nil {
			t.Fatal(err)
		}
		if err := nlSetLinkUp(cfgLink.name); err != nil {
			t.Fatal(err)
		}
	}
	if err := runInNetnsFD(nsFD, func() error {
		for _, cfgLink := range []struct {
			name string
			ip   net.IP
		}{
			{vP1, net.IPv4(10, 202, 0, 2)},
			{vP2, net.IPv4(10, 202, 1, 2)},
		} {
			if err := nlAddOrDelAddr(true, cfgLink.name, cfgLink.ip, 30, 0); err != nil {
				return err
			}
			if err := nlSetLinkUp(cfgLink.name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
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
	h := NewHooks(zap.NewNop(), &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("load keploy BPF object: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })
	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap
	h.redirectProxyMap = h.objects.RedirectProxyMap
	h.proxyIP4 = "10.202.0.1"

	sockTP, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = sockTP.Close() })

	root := findCgroupV2Root(t)
	cg, err := os.MkdirTemp(root, "keploy-tcp-dns-gate-")
	if err != nil {
		t.Fatalf("create cgroup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(cg) })

	for _, prog := range []struct {
		name   string
		p      *ebpf.Program
		attach ebpf.AttachType
	}{
		{"connect4", h.objects.K_connect4, ebpf.AttachCGroupInet4Connect},
		{"connect6", h.objects.K_connect6, ebpf.AttachCGroupInet6Connect},
		{"sockops", h.objects.K_sockops, ebpf.AttachCGroupSockOps},
		{"udp4_sendmsg", h.objects.K_udp4Sendmsg, ebpf.AttachCGroupUDP4Sendmsg},
		{"udp4_recvmsg", h.objects.K_udp4Recvmsg, ebpf.AttachCGroupUDP4Recvmsg},
		{"getpeername4", h.objects.K_getpeername4, ebpf.AttachCgroupInet4GetPeername},
		{"udp6_sendmsg", h.objects.K_udp6Sendmsg, ebpf.AttachCGroupUDP6Sendmsg},
		{"udp6_recvmsg", h.objects.K_udp6Recvmsg, ebpf.AttachCGroupUDP6Recvmsg},
		{"getpeername6", h.objects.K_getpeername6, ebpf.AttachCgroupInet6GetPeername},
		{"dns_egress", h.objects.K_dnsEgress, ebpf.AttachCGroupInetEgress},
		{"app_conn_release", h.objects.K_appConnRelease, ebpf.AttachCgroupInetSockRelease},
	} {
		l, err := link.AttachCgroup(link.CgroupOptions{Path: cg, Attach: prog.attach, Program: prog.p})
		if err != nil {
			t.Fatalf("attach %s: %v", prog.name, err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}

	prevSkipCA := proxy.SkipCAForTest
	proxy.SkipCAForTest = true
	t.Cleanup(func() { proxy.SkipCAForTest = prevSkipCA })

	core, logs := observer.New(zapcore.WarnLevel)
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0
	cfg.DNSPort = 0
	if err := models.SetMode(models.MODE_TEST); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	px := proxy.New(zap.New(core), h, cfg)

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	t.Cleanup(func() {
		cancel()
		_ = g.Wait()
	})
	if err := px.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "10.202.0.1"}); err != nil {
		t.Fatalf("StartProxy: %v", err)
	}
	if err := px.Mock(ctx, models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatalf("Proxy.Mock: %v", err)
	}
	bigChunk := strings.Repeat("b", 200)
	dnsMocks := []*models.Mock{
		makeDNSMock("svc-a.example.internal.", dns.TypeA, "svc-a.example.internal. 60 IN A 10.20.30.40"),
		makeDNSMock("svc-b.example.internal.", dns.TypeA, "svc-b.example.internal. 60 IN A 10.20.30.41"),
		makeDNSMock("svc-v6.example.internal.", dns.TypeAAAA, "svc-v6.example.internal. 60 IN AAAA 2001:db8::42"),
		makeDNSMock("_grpc._tcp.example.internal.", dns.TypeSRV, "_grpc._tcp.example.internal. 60 IN SRV 10 20 50051 svc-a.example.internal."),
		makeDNSMock("short-api.app.svc.cluster.local.", dns.TypeA, "short-api.app.svc.cluster.local. 60 IN A 10.20.30.42"),
		makeDNSMock("big-tcp.example.internal.", dns.TypeTXT,
			fmt.Sprintf(`big-tcp.example.internal. 60 IN TXT "%s"`, bigChunk),
			fmt.Sprintf(`big-tcp.example.internal. 60 IN TXT "%s"`, bigChunk),
			fmt.Sprintf(`big-tcp.example.internal. 60 IN TXT "%s"`, bigChunk),
			fmt.Sprintf(`big-tcp.example.internal. 60 IN TXT "%s"`, bigChunk),
		),
	}
	if err := px.SetMocks(ctx, dnsMocks, nil); err != nil {
		t.Fatalf("SetMocks: %v", err)
	}

	// Verify ZERO wildcard UDP or TCP DNS listeners on this PID.
	assertSelfHasNoWildcardUDPSockets(t)
	assertSelfHasNoWildcardTCPDNSSockets(t, px.DNSPort)

	// Populate BPF agent_info & client_info so in-cgroup connects redirect to 10.202.0.1:<DNSPort>.
	var info structs.AgentInfo
	info.KeployAgentNsPid = uint32(os.Getpid())
	if info.KeployAgentInode, info.KeployAgentDev, err = GetSelfInodeNumber(); err != nil {
		t.Fatal(err)
	}
	info.IsDocker = 1
	info.DNSPort = int32(px.DNSPort)
	info.Flags = structs.FlagClassifies
	ip4, err := IPv4ToUint32("10.202.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ip6, err := ToIPv4MappedIPv6("10.202.0.1")
	if err != nil {
		t.Fatal(err)
	}
	info.Proxy = structs.ProxyInfo{IP4: ip4, IP6: ip6, Port: px.Port}
	if err := h.SendAgentInfo(info); err != nil {
		t.Fatal(err)
	}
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

	probeTCPFromPeerNetns := func(dstAddr string) (*dns.Msg, error) {
		var resp *dns.Msg
		var callErr error
		err := runInNetnsFD(nsFD, func() error {
			c := &dns.Client{Net: "tcp4", Timeout: 2 * time.Second}
			m := new(dns.Msg)
			m.SetQuestion("svc-a.example.internal.", dns.TypeA)
			resp, _, callErr = c.Exchange(m, dstAddr)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return resp, callErr
	}

	// 1. Outsider in peer netns -> non-target local address 10.202.1.1:<DNSPort>:
	//    must NOT be listening (ECONNREFUSED).
	if resp, err := probeTCPFromPeerNetns(fmt.Sprintf("10.202.1.1:%d", px.DNSPort)); err == nil {
		t.Fatalf("outsider TCP query to non-target 10.202.1.1:%d answered (rcode=%s), want ECONNREFUSED", px.DNSPort, dns.RcodeToString[resp.Rcode])
	}

	// 2. Outsider in peer netns (10.202.0.2, not in cgroup) -> bind target 10.202.0.1:<DNSPort>:
	//    3 attempts must ALL get closed with NO DNS answer, counted, logged once for 10.202.0.2.
	for i := 0; i < 3; i++ {
		if resp, err := probeTCPFromPeerNetns(fmt.Sprintf("10.202.0.1:%d", px.DNSPort)); err == nil {
			t.Fatalf("outsider TCP query #%d to target 10.202.0.1:%d answered (rcode=%s), want closed with no answer", i+1, px.DNSPort, dns.RcodeToString[resp.Rcode])
		}
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && px.RejectedTCPDNSConns() < 3 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := px.RejectedTCPDNSConns(); got != 3 {
		t.Fatalf("RejectedTCPDNSConns() = %d, want 3", got)
	}
	if got := logs.FilterMessage("rejected unredirected TCP DNS connection").Len(); got != 1 {
		t.Fatalf("rejected TCP DNS warn log count for single peer 10.202.0.2 = %d, want 1", got)
	}

	// 3. Stale TCP SYN credit (> 2 s old) in dns_tcp_credits MUST be rejected
	//    and deleted before serving any DNS bytes.
	t.Run("StaleTCPSYNCreditRejectedAndDeleted", func(t *testing.T) {
		var nowTS unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &nowTS); err != nil {
			t.Fatal(err)
		}
		nowNs := uint64(nowTS.Nano())
		staleNs := uint64(1)
		if nowNs > 5_000_000_000 {
			staleNs = nowNs - 5_000_000_000
		}
		var staleAP netip.AddrPort
		var staleResp *dns.Msg
		var staleErr error
		if err := runInNetnsFD(nsFD, func() error {
			res, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(10, 202, 0, 2), Port: 0})
			if err != nil {
				return err
			}
			staleAP = res.Addr().(*net.TCPAddr).AddrPort()
			_ = res.Close()
			var tk dnsTCPCreditKey
			a4 := staleAP.Addr().As4()
			copy(tk.SAddr[:4], a4[:])
			p := staleAP.Port()
			tk.Sport = (p << 8) | (p >> 8)
			tk.Family = 4
			if err := h.objects.DnsTcpCredits.Update(tk, staleNs, ebpf.UpdateAny); err != nil {
				return fmt.Errorf("seed stale dns_tcp_credits: %w", err)
			}
			d := net.Dialer{
				LocalAddr: &net.TCPAddr{IP: net.IPv4(10, 202, 0, 2), Port: int(staleAP.Port())},
				Timeout:   2 * time.Second,
			}
			rawConn, err := d.Dial("tcp4", fmt.Sprintf("10.202.0.1:%d", px.DNSPort))
			if err != nil {
				staleErr = err
				return nil
			}
			defer func() { _ = rawConn.Close() }()
			_ = rawConn.SetDeadline(time.Now().Add(2 * time.Second))
			dc := &dns.Conn{Conn: rawConn}
			m := new(dns.Msg)
			m.SetQuestion("svc-a.example.internal.", dns.TypeA)
			_ = dc.WriteMsg(m)
			staleResp, staleErr = dc.ReadMsg()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if staleErr == nil {
			t.Fatalf("stale TCP SYN credit was answered (rcode=%s), want closed with no answer", dns.RcodeToString[staleResp.Rcode])
		}
		var tk dnsTCPCreditKey
		a4 := staleAP.Addr().As4()
		copy(tk.SAddr[:4], a4[:])
		p := staleAP.Port()
		tk.Sport = (p << 8) | (p >> 8)
		tk.Family = 4
		var leftover uint64
		if err := h.objects.DnsTcpCredits.Lookup(tk, &leftover); err == nil {
			t.Fatalf("stale dns_tcp_credits entry for %s was not deleted after rejection (leftover=%d)", staleAP, leftover)
		}
	})

	// 4. In-cgroup app helper (copied to a distinct binary inode so
	//    keploy_agent_exe_map does not classify it as the agent itself): IPv4
	//    TCP DNS, dual-stack IPv6 v4-mapped TCP DNS, and truncated UDP -> TCP
	//    fallback MUST ALL SUCCEED through real StartProxy!
	srcExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exeBytes, err := os.ReadFile(srcExe)
	if err != nil {
		t.Fatalf("read test executable: %v", err)
	}
	exe := filepath.Join(t.TempDir(), "tcpdns-app-helper")
	if err := os.WriteFile(exe, exeBytes, 0o755); err != nil {
		t.Fatalf("write fresh-inode app helper: %v", err)
	}
	runHelper := func(mode string) string {
		t.Helper()
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestTCPDNSAppHelper$")
		cmd.Env = append(os.Environ(),
			"KEPLOY_TCPDNS_HELPER_MODE="+mode,
			"KEPLOY_TCPDNS_HELPER_NS=10.96.0.10:53",
		)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("in-cgroup helper %s failed (%v):\n%s\nproxy warn logs: %+v", mode, err, string(out), logs.All())
		}
		return string(out)
	}

	// Run tcp4 helper holding the socket open after the DNS exchange completes
	// so we inspect dns_tcp_credits BEFORE k_app_conn_release runs, proving
	// both that Accept() deleted the SYN credit and that subsequent PSH+ACK
	// segments did not re-mint one.
	{
		syncDir := t.TempDir()
		readyPath := filepath.Join(syncDir, "ready")
		donePath := filepath.Join(syncDir, "done")
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestTCPDNSAppHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"KEPLOY_TCPDNS_HELPER_MODE=tcp4",
			"KEPLOY_TCPDNS_HELPER_NS=10.96.0.10:53",
			"KEPLOY_TCPDNS_HELPER_READY="+readyPath,
			"KEPLOY_TCPDNS_HELPER_DONE="+donePath,
		)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		var outBuf strings.Builder
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		if err := cmd.Start(); err != nil {
			_ = cgf.Close()
			t.Fatalf("start tcp4 helper: %v", err)
		}
		_ = cgf.Close()

		var localStr string
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if b, rerr := os.ReadFile(readyPath); rerr == nil && len(b) > 0 {
				localStr = strings.TrimSpace(string(b))
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if localStr == "" {
			_ = os.WriteFile(donePath, []byte("1"), 0o600)
			_ = cmd.Wait()
			t.Fatalf("tcp4 helper did not publish ready file:\n%s", outBuf.String())
		}
		ap, perr := netip.ParseAddrPort(localStr)
		if perr != nil {
			_ = os.WriteFile(donePath, []byte("1"), 0o600)
			_ = cmd.Wait()
			t.Fatalf("parse local addr %q: %v", localStr, perr)
		}
		var tk dnsTCPCreditKey
		a4 := ap.Addr().Unmap().As4()
		copy(tk.SAddr[:4], a4[:])
		p := ap.Port()
		tk.Sport = (p << 8) | (p >> 8)
		tk.Family = 4
		var leftover uint64
		lookupErr := h.objects.DnsTcpCredits.Lookup(tk, &leftover)
		_ = os.WriteFile(donePath, []byte("1"), 0o600)
		waitErr := cmd.Wait()
		if waitErr != nil {
			t.Fatalf("in-cgroup helper tcp4 failed (%v):\n%s", waitErr, outBuf.String())
		}
		if !strings.Contains(outBuf.String(), "HELPER_TCP4_OK") {
			t.Fatalf("missing HELPER_TCP4_OK in output:\n%s", outBuf.String())
		}
		if lookupErr == nil {
			t.Fatalf("dns_tcp_credits entry for %s still present while TCP DNS connection open (ts=%d); want deleted on Accept and never re-minted on non-SYN segments", ap, leftover)
		}
	}

	outV6 := runHelper("tcp6_v4mapped")
	if !strings.Contains(outV6, "HELPER_TCP6_OK") {
		t.Fatalf("missing HELPER_TCP6_OK in output:\n%s", outV6)
	}

	outFB := runHelper("udp_truncated_tcp_fallback")
	if !strings.Contains(outFB, "HELPER_FALLBACK_OK") {
		t.Fatalf("missing HELPER_FALLBACK_OK in output:\n%s", outFB)
	}

	// 4. Record mode outsider check: start a Record session and confirm an outsider
	//    hitting 10.202.0.1:<DNSPort> gets NO answer and injects ZERO DNS mocks.
	t.Run("RecordModeOutsiderRejected", func(t *testing.T) {
		if err := models.SetMode(models.MODE_RECORD); err != nil {
			t.Fatalf("SetMode(RECORD): %v", err)
		}
		t.Cleanup(func() { _ = models.SetMode(models.MODE_TEST) })
		mockCh := make(chan *models.Mock, 16)
		if err := px.Record(ctx, mockCh, models.OutgoingOptions{}); err != nil {
			t.Fatalf("Proxy.Record: %v", err)
		}
		before := px.RejectedTCPDNSConns()
		if resp, err := probeTCPFromPeerNetns(fmt.Sprintf("10.202.0.1:%d", px.DNSPort)); err == nil {
			t.Fatalf("record-mode outsider TCP query answered (rcode=%s), want closed with no answer", dns.RcodeToString[resp.Rcode])
		}
		if px.RejectedTCPDNSConns() <= before {
			t.Fatalf("expected RejectedTCPDNSConns to increment in record mode (before=%d after=%d)", before, px.RejectedTCPDNSConns())
		}
		select {
		case m := <-mockCh:
			t.Fatalf("record-mode outsider TCP DNS query injected mock: %+v", m)
		default:
		}
	})

	// 5. In-cgroup unredirected TCP cookie gate guard (test and record modes):
	//    mark DNSPort as a pass-through port so k_connect4 leaves the connect
	//    alone (never marking dns_redirected_cookies), then connect straight to
	//    10.202.0.1:<DNSPort> from inside the cgroup. k_dns_egress runs on its
	//    SYN and must NOT mint a dns_tcp_credits entry, so the gate rejects it.
	t.Run("InCgroupUnredirectedPassThroughRejected", func(t *testing.T) {
		runDirectInCgroup := func(t *testing.T, target string) {
			t.Helper()
			cgf, err := os.Open(cg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cgf.Close() }()
			cmd := exec.Command(exe, "-test.run=^TestTCPDNSAppHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"KEPLOY_TCPDNS_HELPER_MODE=tcp4_direct_expect_rejected",
				"KEPLOY_TCPDNS_HELPER_NS="+target,
			)
			cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("unredirected in-cgroup direct helper failed (%v):\n%s", err, string(out))
			}
			if !strings.Contains(string(out), "HELPER_DIRECT_REJECTED") {
				t.Fatalf("missing HELPER_DIRECT_REJECTED in output:\n%s", string(out))
			}
		}

		pt := client
		pt.PassThroughPorts[0] = int32(px.DNSPort)
		if err := h.objects.KeployClientRegistrationMap.Update(uint64(0), pt, ebpf.UpdateAny); err != nil {
			t.Fatalf("set tcp pass-through port: %v", err)
		}
		t.Cleanup(func() {
			_ = h.objects.KeployClientRegistrationMap.Update(uint64(0), client, ebpf.UpdateAny)
		})
		target := fmt.Sprintf("10.202.0.1:%d", px.DNSPort)

		// Test mode:
		if err := models.SetMode(models.MODE_TEST); err != nil {
			t.Fatalf("SetMode(TEST): %v", err)
		}
		if err := px.Mock(ctx, models.OutgoingOptions{Mocking: true}); err != nil {
			t.Fatalf("Proxy.Mock: %v", err)
		}
		if err := px.SetMocks(ctx, dnsMocks, nil); err != nil {
			t.Fatalf("SetMocks: %v", err)
		}
		beforeTest := px.RejectedTCPDNSConns()
		runDirectInCgroup(t, target)
		if px.RejectedTCPDNSConns() <= beforeTest {
			t.Fatalf("expected RejectedTCPDNSConns to increment for unredirected in-cgroup TCP in test mode (before=%d after=%d)",
				beforeTest, px.RejectedTCPDNSConns())
		}

		// Record mode:
		if err := models.SetMode(models.MODE_RECORD); err != nil {
			t.Fatalf("SetMode(RECORD): %v", err)
		}
		t.Cleanup(func() { _ = models.SetMode(models.MODE_TEST) })
		mockCh := make(chan *models.Mock, 16)
		if err := px.Record(ctx, mockCh, models.OutgoingOptions{}); err != nil {
			t.Fatalf("Proxy.Record: %v", err)
		}
		beforeRec := px.RejectedTCPDNSConns()
		runDirectInCgroup(t, target)
		if px.RejectedTCPDNSConns() <= beforeRec {
			t.Fatalf("expected RejectedTCPDNSConns to increment for unredirected in-cgroup TCP in record mode (before=%d after=%d)",
				beforeRec, px.RejectedTCPDNSConns())
		}
		select {
		case m := <-mockCh:
			t.Fatalf("unredirected in-cgroup TCP DNS query injected mock in record mode: %+v", m)
		default:
		}
	})

	// 5b. Residual hardening: an aborted connect whose SYN never reached the
	//     agent clears its dns_tcp_credits entry on socket release
	//     (k_app_conn_release), so immediate same-address port reuse is rejected.
	t.Run("AbortedSYNCreditClearedOnSocketRelease", func(t *testing.T) {
		if err := models.SetMode(models.MODE_TEST); err != nil {
			t.Fatalf("SetMode(TEST): %v", err)
		}
		if err := px.Mock(ctx, models.OutgoingOptions{Mocking: true}); err != nil {
			t.Fatalf("Proxy.Mock: %v", err)
		}
		if err := px.SetMocks(ctx, dnsMocks, nil); err != nil {
			t.Fatalf("SetMocks: %v", err)
		}
		// Prime ARP on vP1 <-> vH1 before temporarily removing 10.202.0.1/30.
		_, _ = probeTCPFromPeerNetns(fmt.Sprintf("10.202.0.1:%d", px.DNSPort))

		const fixedPort = 43111
		if err := nlAddOrDelAddr(false, vH1, net.IPv4(10, 202, 0, 1), 30, 0); err != nil {
			t.Fatalf("remove target IP from %s: %v", vH1, err)
		}
		restored := false
		restoreIP := func() {
			if restored {
				return
			}
			restored = true
			_ = nlAddOrDelAddr(true, vH1, net.IPv4(10, 202, 0, 1), 30, 0)
		}
		t.Cleanup(restoreIP)

		err := runInNetnsFD(nsFD, func() error {
			cgf, err := os.Open(cg)
			if err != nil {
				return err
			}
			defer func() { _ = cgf.Close() }()
			cmd := exec.Command(exe, "-test.run=^TestTCPDNSAppHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"KEPLOY_TCPDNS_HELPER_MODE=tcp4_aborted_syn",
				"KEPLOY_TCPDNS_HELPER_NS=10.96.0.10:53",
				fmt.Sprintf("KEPLOY_TCPDNS_HELPER_SPORT=%d", fixedPort),
			)
			cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
			out, cerr := cmd.CombinedOutput()
			if cerr != nil {
				return fmt.Errorf("aborted-syn helper failed (%v):\n%s", cerr, string(out))
			}
			if !strings.Contains(string(out), "HELPER_ABORTED_SYN_OK") {
				return fmt.Errorf("missing HELPER_ABORTED_SYN_OK:\n%s", string(out))
			}
			return nil
		})
		restoreIP()
		if err != nil {
			t.Fatal(err)
		}

		// k_app_conn_release must have cleared the unused SYN credit immediately.
		var tk dnsTCPCreditKey
		copy(tk.SAddr[:4], []byte{10, 202, 0, 2})
		fp := uint16(fixedPort)
		tk.Sport = (fp << 8) | (fp >> 8)
		tk.Family = 4
		var leftover uint64
		if lerr := h.objects.DnsTcpCredits.Lookup(tk, &leftover); lerr == nil {
			t.Fatalf("expected k_app_conn_release to delete aborted SYN credit for 10.202.0.2:%d, still present (ts=%d)", fixedPort, leftover)
		}

		// Immediate same-address same-port reuse from outside the cgroup inside
		// the 2 s TTL must be rejected.
		if err := runInNetnsFD(nsFD, func() error {
			d := net.Dialer{
				LocalAddr: &net.TCPAddr{IP: net.IPv4(10, 202, 0, 2), Port: fixedPort},
				Timeout:   2 * time.Second,
				Control: func(_, _ string, rc syscall.RawConn) error {
					var serr error
					if cerr := rc.Control(func(fd uintptr) {
						serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
					}); cerr != nil {
						return cerr
					}
					return serr
				},
			}
			rawConn, derr := d.Dial("tcp4", fmt.Sprintf("10.202.0.1:%d", px.DNSPort))
			if derr != nil {
				return nil
			}
			defer func() { _ = rawConn.Close() }()
			_ = rawConn.SetDeadline(time.Now().Add(2 * time.Second))
			dc := &dns.Conn{Conn: rawConn}
			q := new(dns.Msg)
			q.SetQuestion("svc-a.example.internal.", dns.TypeA)
			_ = dc.WriteMsg(q)
			if resp, rerr := dc.ReadMsg(); rerr == nil {
				return fmt.Errorf("outsider reusing aborted SYN port %d was answered (rcode=%s)", fixedPort, dns.RcodeToString[resp.Rcode])
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 6. Real Java/Netty 4.1.118 UDP truncation -> TCP 53 fallback through REAL
	//    StartProxy + k_dns_egress + gated TCP DNS listener (when KEPLOY_NETTY_CP is set).
	t.Run("NettyTCPFallbackThroughRealStartProxy", func(t *testing.T) {
		cp := os.Getenv("KEPLOY_NETTY_CP")
		if cp == "" {
			skipOrFatalNetty(t, "KEPLOY_NETTY_CP not set")
		}
		javac, err := exec.LookPath("javac")
		if err != nil {
			skipOrFatalNetty(t, "javac not found")
		}
		javaBin, err := exec.LookPath("java")
		if err != nil {
			skipOrFatalNetty(t, "java not found")
		}
		classesDir := t.TempDir()
		probeSrc := filepath.Join(classesDir, "NettyDnsProbe.java")
		if err := os.WriteFile(probeSrc, []byte(nettyDnsProbeJava), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(javac, "-cp", cp, "-d", classesDir, probeSrc).CombinedOutput(); err != nil {
			t.Fatalf("javac failed (%v): %s", err, string(out))
		}
		if err := models.SetMode(models.MODE_TEST); err != nil {
			t.Fatalf("SetMode(TEST): %v", err)
		}
		if err := px.Mock(ctx, models.OutgoingOptions{Mocking: true}); err != nil {
			t.Fatalf("Proxy.Mock: %v", err)
		}
		if err := px.SetMocks(ctx, dnsMocks, nil); err != nil {
			t.Fatalf("SetMocks: %v", err)
		}
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()
		cmd := exec.Command(javaBin, "-cp", classesDir+":"+cp, "NettyDnsProbe", "10.96.0.10", "10.96.0.11", "600")
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		out, err := cmd.CombinedOutput()
		t.Logf("NettyDnsProbe via real StartProxy:\n%s", string(out))
		if err != nil {
			t.Fatalf("NettyDnsProbe via real StartProxy failed (%v)", err)
		}
		for _, want := range []string{"OK_CONCURRENT_A=20", "OK_TCP_FALLBACK_COUNT=4"} {
			if !strings.Contains(string(out), want) {
				t.Fatalf("missing %q in NettyDnsProbe output", want)
			}
		}
	})
}
