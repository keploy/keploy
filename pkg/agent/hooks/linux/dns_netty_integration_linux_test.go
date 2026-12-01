//go:build linux && proxyconns_integration

package linux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"github.com/miekg/dns"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
)

func findCgroupV2Root(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err == nil {
		return "/sys/fs/cgroup"
	}
	t.Skip("cgroup v2 root not mounted at /sys/fs/cgroup")
	return ""
}

func makeDNSMock(name string, qtype uint16, answers ...string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    "mocks",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":  "DNS",
				"qtype": dns.TypeToString[qtype],
				"type":  "config",
			},
			DNSReq: &models.DNSReq{
				Name:   dns.Fqdn(name),
				Qtype:  qtype,
				Qclass: dns.ClassINET,
			},
			DNSResp: &models.DNSResp{
				Rcode:              dns.RcodeSuccess,
				Authoritative:      true,
				RecursionAvailable: true,
				Answers:            answers,
			},
		},
	}
}

// delayedRotationalDNSHandler adds a small delay on rotational concurrent A
// queries so Netty's queries to NS1 and NS2 genuinely overlap in flight, and
// counts exact UDP queries received so any retry from a mis-SNATed reply is
// immediately detected.
type delayedRotationalDNSHandler struct {
	inner           dns.Handler
	delay           time.Duration
	rotationalCount atomic.Int64
}

func (d *delayedRotationalDNSHandler) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	if len(r.Question) > 0 && w.RemoteAddr() != nil && w.RemoteAddr().Network() == "udp" {
		q := r.Question[0].Name
		if q == "svc-a.example.internal." || q == "svc-b.example.internal." {
			d.rotationalCount.Add(1)
			time.Sleep(d.delay)
		}
	}
	d.inner.ServeDNS(w, r)
}

func skipOrFatalNetty(t *testing.T, msg string) {
	t.Helper()
	if os.Getenv("KEPLOY_NETTY_REQUIRED") == "1" {
		t.Fatalf("KEPLOY_NETTY_REQUIRED=1: %s", msg)
	}
	t.Skip(msg)
}

// TestNettyDnsNameResolver_DualStackAndMultiNS runs a real Java/Netty
// DnsNameResolver (NioDatagramChannel, default java.net.preferIPv4Stack=false,
// 2 rotating IPv4 nameservers on one shared UDP socket, ndots:5 search
// domains, A/AAAA/SRV/EDNS0 + UDP truncation -> TCP 53 fallback) inside a
// cgroup with Keploy's real eBPF hooks, bounded exact-target DNS slots, and real
// Proxy.ServeDNS.
func TestNettyDnsNameResolver_DualStackAndMultiNS(t *testing.T) {
	if os.Geteuid() != 0 {
		skipOrFatalNetty(t, "requires root")
	}
	cp := os.Getenv("KEPLOY_NETTY_CP")
	if cp == "" {
		skipOrFatalNetty(t, "KEPLOY_NETTY_CP not set (requires Netty resolver-dns jars)")
	}
	javac, err := exec.LookPath("javac")
	if err != nil {
		skipOrFatalNetty(t, "javac not found")
	}
	javaBin, err := exec.LookPath("java")
	if err != nil {
		skipOrFatalNetty(t, "java not found")
	}

	// Write and compile NettyDnsProbe.java into a temp dir.
	classesDir := t.TempDir()
	probeSrc := filepath.Join(classesDir, "NettyDnsProbe.java")
	if err := os.WriteFile(probeSrc, []byte(nettyDnsProbeJava), 0o600); err != nil {
		t.Fatalf("write NettyDnsProbe.java: %v", err)
	}
	if out, err := exec.Command(javac, "-cp", cp, "-d", classesDir, probeSrc).CombinedOutput(); err != nil {
		t.Fatalf("javac NettyDnsProbe.java failed (%v): %s", err, string(out))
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
	h := NewHooks(zap.NewNop(), &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("load keploy BPF object: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })
	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap

	sock, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = sock.Close() })

	root := findCgroupV2Root(t)
	cg, err := os.MkdirTemp(root, "keploy-netty-dns-")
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

	// Start real Keploy Proxy.ServeDNS in MODE_TEST with recorded DNS mocks.
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0
	cfg.DNSPort = 0
	if err := models.SetMode(models.MODE_TEST); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	px := proxy.New(zap.NewNop(), h, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := px.Mock(ctx, models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatalf("Proxy.Mock: %v", err)
	}

	bigChunk := strings.Repeat("a", 200)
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

	handler := &delayedRotationalDNSHandler{inner: px, delay: 40 * time.Millisecond}

	// Main UDP slot 0 (exact target 127.0.0.1 with SO_ATTACH_BPF before bind())
	// + TCP DNS server + 15 auxiliary IPv4 & 16 IPv6 exact-target slot listeners.
	slot0LC := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			return h.AttachDNSSlotFilter(c)
		},
	}
	udpPC, err := slot0LC.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udpPC.Close() })
	dnsPort := udpPC.LocalAddr().(*net.UDPAddr).Port

	tcpLn, err := net.Listen("tcp", fmt.Sprintf(":%d", dnsPort))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcpLn.Close() })

	udpSrv := &dns.Server{PacketConn: udpPC, Handler: handler}
	tcpSrv := &dns.Server{Listener: tcpLn, Handler: handler}
	go func() { _ = udpSrv.ActivateAndServe() }()
	go func() { _ = tcpSrv.ActivateAndServe() }()
	t.Cleanup(func() {
		_ = udpSrv.Shutdown()
		_ = tcpSrv.Shutdown()
	})

	v4Ports := make([]uint32, 0, agent.DNSMaxSlots)
	v4Ports = append(v4Ports, uint32(dnsPort))
	v6Ports := make([]uint32, 0, agent.DNSMaxSlots)
	for i := 1; i < agent.DNSMaxSlots; i++ {
		lc := net.ListenConfig{
			Control: func(_, _ string, c syscall.RawConn) error {
				return h.AttachDNSSlotFilter(c)
			},
		}
		pc, err := lc.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		srv := &dns.Server{PacketConn: pc, Handler: handler}
		go func(s *dns.Server) { _ = s.ActivateAndServe() }(srv)
		t.Cleanup(func() { _ = srv.Shutdown() })
		v4Ports = append(v4Ports, uint32(pc.LocalAddr().(*net.UDPAddr).Port))
	}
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
			break
		}
		t.Cleanup(func() { _ = pc.Close() })
		srv := &dns.Server{PacketConn: pc, Handler: handler}
		go func(s *dns.Server) { _ = s.ActivateAndServe() }(srv)
		t.Cleanup(func() { _ = srv.Shutdown() })
		v6Ports = append(v6Ports, uint32(pc.LocalAddr().(*net.UDPAddr).Port))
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
	if err := h.SetDNSSlotPorts(v4Ports, v6Ports); err != nil {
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

	runJava := func(t *testing.T, ns2 string, extraArgs ...string) {
		t.Helper()
		handler.rotationalCount.Store(0)
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()
		args := append(extraArgs, "-cp", classesDir+":"+cp, "NettyDnsProbe", "10.96.0.10", ns2, "600")
		cmd := exec.Command(javaBin, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		out, err := cmd.CombinedOutput()
		t.Logf("NettyDnsProbe output:\n%s", string(out))
		if err != nil {
			t.Fatalf("NettyDnsProbe failed (%v)", err)
		}
		for _, want := range []string{"OK_CONCURRENT_A=20", "OK_AAAA_COUNT=1", "OK_SRV_COUNT=1", "OK_SEARCH=10.20.30.42", "OK_TCP_FALLBACK_COUNT=4"} {
			if !strings.Contains(string(out), want) {
				t.Fatalf("missing %q in NettyDnsProbe output", want)
			}
		}
		if gotCount := handler.rotationalCount.Load(); gotCount != 20 {
			t.Fatalf("rotational UDP A query count = %d, want exactly 20 (zero retries)", gotCount)
		}
	}

	t.Run("single_ns_dualstack_only_main_dns_port_reachable", func(t *testing.T) {
		// Standard Kubernetes single-nameserver pod: publish ONLY slot 0
		// (main DNSPort) as a live port; point slots 1..15 at closed/unbound
		// ports so any query spilling off DNSPort fails immediately.
		closedPorts := make([]uint32, agent.DNSMaxSlots)
		closedPorts[0] = uint32(dnsPort)
		for i := 1; i < agent.DNSMaxSlots; i++ {
			tmp, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			closedPorts[i] = uint32(tmp.LocalAddr().(*net.UDPAddr).Port)
			_ = tmp.Close()
		}
		if err := h.SetDNSSlotPorts(closedPorts, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.SetDNSSlotPorts(v4Ports, v6Ports) })

		runJava(t, "-")

		var alloc dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc4.LookupWithFlags(uint32(0), &alloc, ebpf.LookupLock); err != nil {
			t.Fatal(err)
		}
		if alloc.NextSlot != 1 || alloc.Overflow != 0 {
			t.Fatalf("single-NS Netty alloc = (next=%d overflow=%d), want (1, 0) on main DNSPort only", alloc.NextSlot, alloc.Overflow)
		}
	})

	t.Run("default_dualstack_AF_INET6", func(t *testing.T) {
		if err := h.SetDNSSlotPorts(v4Ports, v6Ports); err != nil {
			t.Fatal(err)
		}
		runJava(t, "10.96.0.11")
	})

	t.Run("explicit_preferIPv4Stack_multiNS", func(t *testing.T) {
		runJava(t, "10.96.0.11", "-Djava.net.preferIPv4Stack=true")
	})
}

// TestProxyStartStop_WiresDNSSlotPortsToBPF exercises the real production
// wiring path: proxy.StartProxy -> startDNSServers -> startAuxDNSServers ->
// Hooks.AttachDNSSlotFilter + Hooks.SetDNSSlotPorts (populating BPF
// dns_slot_ports4 over a fixed contiguous port range on the exact redirect
// target), verifies unsolicited peers are silently dropped (both locally and
// from a separate network namespace over a veth), verifies redirected clients
// are answered, and verifies ctx-cancel teardown clears BPF dns_slot_ports4.
func TestProxyStartStop_WiresDNSSlotPortsToBPF(t *testing.T) {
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
	h := NewHooks(zap.NewNop(), &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("load keploy BPF object: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })

	prevSkipCA := proxy.SkipCAForTest
	proxy.SkipCAForTest = true
	t.Cleanup(func() { proxy.SkipCAForTest = prevSkipCA })

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0
	cfg.DNSPort = 0
	px := proxy.New(zap.NewNop(), h, cfg)

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)

	if err := px.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.1"}); err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("StartProxy: %v", err)
	}

	// Verify ZERO wildcard UDP or TCP DNS sockets (0.0.0.0:* or [::]:*) are held
	// by this PID after StartProxy (both main DNSPort and all auxiliary slots
	// must bind exact target addresses).
	assertSelfHasNoWildcardUDPSockets(t)
	assertSelfHasNoWildcardTCPDNSSockets(t, px.DNSPort)

	// Verify all 16 BPF dns_slot_ports4 entries are populated with live ports
	// and slot 0 is the main DNSPort.
	var firstPort uint32
	for i := uint32(0); i < agent.DNSMaxSlots; i++ {
		var p uint32
		if err := h.objects.DnsSlotPorts4.Lookup(i, &p); err != nil {
			cancel()
			_ = g.Wait()
			t.Fatalf("lookup dns_slot_ports4[%d]: %v", i, err)
		}
		if p == 0 || p > 65535 {
			cancel()
			_ = g.Wait()
			t.Fatalf("dns_slot_ports4[%d] = %d, want valid non-zero port", i, p)
		}
		if i == 0 {
			firstPort = p
			if p != px.DNSPort {
				cancel()
				_ = g.Wait()
				t.Fatalf("dns_slot_ports4[0] = %d, want main DNSPort %d", p, px.DNSPort)
			}
		}
	}

	// 1. An unsolicited direct query (zero credits in dns_slot_credits) MUST be
	// silently dropped by k_dns_slot_filter (timeout, zero NOERROR, zero REFUSED).
	unsolicited := &dns.Client{Net: "udp", Timeout: 400 * time.Millisecond}
	m := new(dns.Msg)
	m.SetQuestion("localhost.", dns.TypeA)
	if resp, _, err := unsolicited.Exchange(m, fmt.Sprintf("127.0.0.1:%d", firstPort)); err == nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("unsolicited query to slot 0 port %d was answered (rcode=%s); want silent drop", firstPort, dns.RcodeToString[resp.Rcode])
	}

	// 2. Grant exactly 1 per-datagram credit in dns_slot_credits (as
	// k_dns_egress does on 1 redirected datagram): the 1st query from cliConn
	// MUST be answered, and a 2nd query from the EXACT SAME source port MUST be
	// silently dropped once that credit is consumed.
	cliConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("listen client udp4: %v", err)
	}
	defer func() { _ = cliConn.Close() }()
	cliPort := uint16(cliConn.LocalAddr().(*net.UDPAddr).Port)
	htons16 := func(p uint16) uint16 { return (p << 8) | (p >> 8) }
	var ck dnsSlotCreditKey
	copy(ck.SAddr[:4], []byte{127, 0, 0, 1})
	ck.SlotPort = htons16(uint16(firstPort))
	ck.AppSrcPort = htons16(cliPort)
	ck.TxID = htons16(m.Id)
	ck.Family = 4
	var nowTS unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &nowTS); err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("clock_gettime: %v", err)
	}
	if err := h.objects.DnsSlotCredits.Update(ck, uint64(nowTS.Nano()), ebpf.UpdateAny); err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("seed dns_slot_credits: %v", err)
	}
	qBytes, err := m.Pack()
	if err != nil {
		cancel()
		_ = g.Wait()
		t.Fatal(err)
	}
	_ = cliConn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := cliConn.WriteTo(qBytes, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(firstPort)}); err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("write authorized query: %v", err)
	}
	rbuf := make([]byte, 1500)
	n, _, err := cliConn.ReadFrom(rbuf)
	if err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("read authorized DNS reply from wired slot 0 port %d: %v", firstPort, err)
	}
	resp := new(dns.Msg)
	if err := resp.Unpack(rbuf[:n]); err != nil || resp.Rcode != dns.RcodeSuccess || len(resp.Answer) == 0 {
		cancel()
		_ = g.Wait()
		t.Fatalf("invalid DNS reply from wired slot 0 port %d: resp=%v err=%v", firstPort, resp, err)
	}
	// 2nd datagram from the exact same source port with no new credit MUST be
	// silently dropped (timeout).
	_ = cliConn.SetDeadline(time.Now().Add(350 * time.Millisecond))
	if _, err := cliConn.WriteTo(qBytes, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(firstPort)}); err != nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("write uncredited 2nd query: %v", err)
	}
	if gotBytes, _, readErr := cliConn.ReadFrom(rbuf); readErr == nil {
		cancel()
		_ = g.Wait()
		t.Fatalf("uncredited 2nd query from same source port %d got %d-byte reply; want SILENT_DROP", cliPort, gotBytes)
	}

	// Shut down and verify teardown -> ClearDNSSlotPorts zeros all 16 entries.
	cancel()
	if err := g.Wait(); err != nil {
		t.Fatalf("errgroup Wait on proxy stop: %v", err)
	}
	for i := uint32(0); i < agent.DNSMaxSlots; i++ {
		var p uint32
		if err := h.objects.DnsSlotPorts4.Lookup(i, &p); err != nil {
			t.Fatalf("lookup dns_slot_ports4[%d] after stop: %v", i, err)
		}
		if p != 0 {
			t.Fatalf("dns_slot_ports4[%d] after stop = %d, want 0 (ClearDNSSlotPorts did not run)", i, p)
		}
	}

	// 3. Cross-netns DaemonSet exposure check: start a real Proxy bound to a
	// non-loopback agent IP (10.201.0.1) over a pure-Go RTNETLINK veth pair
	// and prove a peer in a separate netns (10.201.0.2) querying
	// 10.201.0.1:<slot0> gets SILENT_DROP with zero wildcard UDP listeners.
	t.Run("CrossNetnsPeerSilentlyDropped", func(t *testing.T) {
		vH := fmt.Sprintf("kpleh%d", os.Getpid()%100000)
		vP := fmt.Sprintf("kplep%d", os.Getpid()%100000)
		nsFD, err := createIsolatedNetns()
		if err != nil {
			if os.Getenv("KEPLOY_DNS_CROSSNETNS_REQUIRED") == "1" {
				t.Fatal(err)
			}
			t.Skip(err)
		}
		t.Cleanup(func() {
			_ = nlDelLink(vH)
			_ = unix.Close(nsFD)
		})
		if err := nlCreateVeth(vH, vP, nsFD); err != nil {
			if os.Getenv("KEPLOY_DNS_CROSSNETNS_REQUIRED") == "1" {
				t.Fatal(err)
			}
			t.Skip(err)
		}
		if err := nlAddOrDelAddr(true, vH, net.IPv4(10, 201, 0, 1), 30, 0); err != nil {
			t.Fatal(err)
		}
		if err := nlSetLinkUp(vH); err != nil {
			t.Fatal(err)
		}
		if err := runInNetnsFD(nsFD, func() error {
			if err := nlAddOrDelAddr(true, vP, net.IPv4(10, 201, 0, 2), 30, 0); err != nil {
				return err
			}
			return nlSetLinkUp(vP)
		}); err != nil {
			t.Fatal(err)
		}

		h.proxyIP4 = "10.201.0.1"
		t.Cleanup(func() { h.proxyIP4 = "127.0.0.1" })

		cfg2 := config.New()
		cfg2.Agent.Mode = models.MODE_TEST
		cfg2.ProxyPort = 0
		cfg2.DNSPort = 0
		px2 := proxy.New(zap.NewNop(), h, cfg2)
		g2, gctx2 := errgroup.WithContext(context.Background())
		ctx2, cancel2 := context.WithCancel(gctx2)
		ctx2 = context.WithValue(ctx2, models.ErrGroupKey, g2)
		t.Cleanup(func() {
			cancel2()
			_ = g2.Wait()
		})
		if err := px2.StartProxy(ctx2, agent.ProxyOptions{DNSIPv4Addr: "10.201.0.1"}); err != nil {
			t.Fatalf("StartProxy on 10.201.0.1: %v", err)
		}
		assertSelfHasNoWildcardUDPSockets(t)
		assertSelfHasNoWildcardTCPDNSSockets(t, px2.DNSPort)

		var slot0 uint32
		if err := h.objects.DnsSlotPorts4.Lookup(uint32(0), &slot0); err != nil || slot0 == 0 || slot0 != px2.DNSPort {
			t.Fatalf("lookup dns_slot_ports4[0]: port=%d want px2.DNSPort=%d err=%v", slot0, px2.DNSPort, err)
		}

		var got string
		if err := runInNetnsFD(nsFD, func() error {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(fd) }()
			tv := unix.Timeval{Usec: 500000}
			_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
			qm := new(dns.Msg)
			qm.SetQuestion("localhost.", dns.TypeA)
			qb, _ := qm.Pack()
			if err := unix.Sendto(fd, qb, 0, &unix.SockaddrInet4{Port: int(slot0), Addr: [4]byte{10, 201, 0, 1}}); err != nil {
				return err
			}
			buf := make([]byte, 1500)
			n, from, err := unix.Recvfrom(fd, buf, 0)
			if err == nil {
				r := new(dns.Msg)
				_ = r.Unpack(buf[:n])
				sa := from.(*unix.SockaddrInet4)
				got = fmt.Sprintf("ANSWERED from=%s:%d rcode=%s", net.IP(sa.Addr[:]), sa.Port, dns.RcodeToString[r.Rcode])
				return nil
			}
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				got = "SILENT_DROP"
				return nil
			}
			return err
		}); err != nil {
			t.Fatalf("cross-netns peer probe error: %v", err)
		}
		if got != "SILENT_DROP" {
			t.Fatalf("peer netns 10.201.0.2 -> agent 10.201.0.1:%d: got %q, want SILENT_DROP", slot0, got)
		}
	})
}

// assertSelfHasNoWildcardUDPSockets inspects /proc/self/fd and /proc/net/udp{,6}
// to verify that zero UDP sockets owned by this process bind a wildcard
// address (0.0.0.0:* or [::]:*).
func assertSelfHasNoWildcardUDPSockets(t *testing.T) {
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
			ino := target[len("socket:[") : len(target)-1]
			inodes[ino] = true
		}
	}
	for _, proc := range []struct {
		path     string
		wildcard string
	}{
		{"/proc/net/udp", "00000000:"},
		{"/proc/net/udp6", "00000000000000000000000000000000:"},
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
			if inodes[fields[9]] && strings.HasPrefix(fields[1], proc.wildcard) {
				_ = f.Close()
				t.Fatalf("wildcard UDP socket owned by test PID in %s: %s", proc.path, sc.Text())
			}
		}
		_ = f.Close()
	}
}

const nettyDnsProbeJava = `import io.netty.channel.AddressedEnvelope;
import io.netty.channel.EventLoopGroup;
import io.netty.channel.nio.NioEventLoopGroup;
import io.netty.channel.socket.nio.NioDatagramChannel;
import io.netty.channel.socket.nio.NioSocketChannel;
import io.netty.handler.codec.dns.DefaultDnsQuestion;
import io.netty.handler.codec.dns.DnsRecordType;
import io.netty.handler.codec.dns.DnsResponse;
import io.netty.handler.codec.dns.DnsSection;
import io.netty.resolver.dns.DnsNameResolver;
import io.netty.resolver.dns.DnsNameResolverBuilder;
import io.netty.resolver.dns.DnsServerAddresses;
import io.netty.resolver.dns.NoopDnsCache;
import io.netty.util.concurrent.Future;

import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.TimeUnit;

public class NettyDnsProbe {
    public static void main(String[] args) throws Exception {
        String ns1 = args.length > 0 ? args[0] : "10.96.0.10";
        String ns2 = args.length > 1 ? args[1] : "10.96.0.11";
        long timeoutMs = args.length > 2 ? Long.parseLong(args[2]) : 600L;

        EventLoopGroup group = new NioEventLoopGroup(2);
        DnsNameResolver strictResolver = null;
        DnsNameResolver resolver = null;
        try {
            DnsServerAddresses servers = "-".equals(ns2)
                    ? DnsServerAddresses.singleton(new InetSocketAddress(ns1, 53))
                    : DnsServerAddresses.rotational(
                            new InetSocketAddress(ns1, 53),
                            new InetSocketAddress(ns2, 53)
                    );
            // 1. Strict zero-retry resolver (maxQueriesPerResolve=1, direct query()
            // calls rotating across NS1 and NS2 on ONE shared NioDatagramChannel):
            // any dropped/mis-SNATed reply fails immediately with timeout rather
            // than being masked by a retry.
            strictResolver = new DnsNameResolverBuilder(group.next())
                    .channelType(NioDatagramChannel.class)
                    .socketChannelType(NioSocketChannel.class)
                    .nameServerProvider(hostname -> servers.stream())
                    .maxQueriesPerResolve(1)
                    .queryTimeoutMillis(timeoutMs)
                    .optResourceEnabled(true)
                    .maxPayloadSize(512)
                    .resolveCache(NoopDnsCache.INSTANCE)
                    .build();

            List<Future<AddressedEnvelope<DnsResponse, InetSocketAddress>>> futs = new ArrayList<>();
            for (int i = 0; i < 20; i++) {
                String host = (i % 2 == 0) ? "svc-a.example.internal." : "svc-b.example.internal.";
                futs.add(strictResolver.query(new DefaultDnsQuestion(host, DnsRecordType.A)));
            }
            for (int i = 0; i < futs.size(); i++) {
                AddressedEnvelope<DnsResponse, InetSocketAddress> env = futs.get(i).get(5, TimeUnit.SECONDS);
                try {
                    if (env.content().count(DnsSection.ANSWER) < 1) {
                        throw new RuntimeException("empty A answer for query " + i);
                    }
                } finally {
                    env.release();
                }
            }
            System.out.println("OK_CONCURRENT_A=" + futs.size());

            resolver = new DnsNameResolverBuilder(group.next())
                    .channelType(NioDatagramChannel.class)
                    .socketChannelType(NioSocketChannel.class)
                    .nameServerProvider(hostname -> servers.stream())
                    .searchDomains(Arrays.asList("app.svc.cluster.local", "svc.cluster.local", "cluster.local"))
                    .ndots(5)
                    .queryTimeoutMillis(1500L)
                    .optResourceEnabled(true)
                    .maxPayloadSize(512)
                    .resolveCache(NoopDnsCache.INSTANCE)
                    .build();

            // 2. AAAA query.
            AddressedEnvelope<DnsResponse, InetSocketAddress> aaaa = resolver
                    .query(new DefaultDnsQuestion("svc-v6.example.internal.", DnsRecordType.AAAA))
                    .get(10, TimeUnit.SECONDS);
            try {
                System.out.println("OK_AAAA_COUNT=" + aaaa.content().count(DnsSection.ANSWER));
            } finally {
                aaaa.release();
            }

            // 3. SRV query.
            AddressedEnvelope<DnsResponse, InetSocketAddress> srv = resolver
                    .query(new DefaultDnsQuestion("_grpc._tcp.example.internal.", DnsRecordType.SRV))
                    .get(10, TimeUnit.SECONDS);
            try {
                int cnt = srv.content().count(DnsSection.ANSWER);
                if (cnt < 1) {
                    throw new RuntimeException("expected >=1 SRV answer, got " + cnt);
                }
                System.out.println("OK_SRV_COUNT=" + cnt);
            } finally {
                srv.release();
            }

            // 4. ndots:5 search-domain resolution (bare name).
            InetAddress searchAddr = resolver.resolve("short-api").get(10, TimeUnit.SECONDS);
            if (searchAddr == null) {
                throw new RuntimeException("null search-domain result");
            }
            System.out.println("OK_SEARCH=" + searchAddr.getHostAddress());

            // 5. Large TXT answer forcing UDP TC=1 -> TCP port 53 fallback.
            AddressedEnvelope<DnsResponse, InetSocketAddress> big = resolver
                    .query(new DefaultDnsQuestion("big-tcp.example.internal.", DnsRecordType.TXT))
                    .get(10, TimeUnit.SECONDS);
            try {
                int cnt = big.content().count(DnsSection.ANSWER);
                if (cnt < 1) {
                    throw new RuntimeException("expected >=1 TXT answer over TCP fallback, got " + cnt);
                }
                System.out.println("OK_TCP_FALLBACK_COUNT=" + cnt);
            } finally {
                big.release();
            }
        } finally {
            if (strictResolver != null) {
                strictResolver.close();
            }
            if (resolver != null) {
                resolver.close();
            }
            group.shutdownGracefully(0, 1, TimeUnit.SECONDS).syncUninterruptibly();
        }
    }
}
`
