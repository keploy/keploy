//go:build linux && pidmap_integration

package linux

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
)

const dnsCreditHelperEnv = "KEPLOY_DNS_CREDIT_HELPER"

func init() {
	if mode := os.Getenv(dnsCreditHelperEnv); mode != "" {
		os.Exit(runDNSCreditHelper(mode))
	}
}

func dnsCreditEnvInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

func dnsCreditDstV4(k, def string) *unix.SockaddrInet4 {
	s := os.Getenv(k)
	if s == "" {
		s = def
	}
	host, port, _ := net.SplitHostPort(s)
	p, _ := strconv.Atoi(port)
	sa := &unix.SockaddrInet4{Port: p}
	copy(sa.Addr[:], net.ParseIP(host).To4())
	return sa
}

func dnsCreditBoundUDP(sport int, rcvMs int) (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return -1, err
	}
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 8<<20)
	if sport > 0 {
		if err := unix.Bind(fd, &unix.SockaddrInet4{Port: sport}); err != nil {
			_ = unix.Close(fd)
			return -1, fmt.Errorf("bind %d: %w", sport, err)
		}
	}
	tv := unix.NsecToTimeval(int64(time.Duration(rcvMs) * time.Millisecond))
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
	return fd, nil
}

func dnsCreditCollect(fd int, stop func() bool, idleMax int) (n int64) {
	buf := make([]byte, 1500)
	idle := 0
	for {
		_, _, err := unix.Recvfrom(fd, buf, 0)
		if err == nil {
			n++
			idle = 0
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if stop() {
			idle++
			if idle >= idleMax {
				return n
			}
		}
	}
}

func runDNSCreditHelper(mode string) int {
	switch mode {
	case "burst":
		sport := dnsCreditEnvInt("KDC_SPORT", 0)
		threads := dnsCreditEnvInt("KDC_THREADS", 4)
		per := dnsCreditEnvInt("KDC_PER", 1000)
		dst := dnsCreditDstV4("KDC_DST", "10.96.0.10:53")
		fd, err := dnsCreditBoundUDP(sport, 250)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		var done atomic.Bool
		var answers int64
		rd := make(chan struct{})
		go func() { answers = dnsCreditCollect(fd, done.Load, 3); close(rd) }()
		var ok, bad int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < threads; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				runtime.LockOSThread()
				var set unix.CPUSet
				set.Set(i % runtime.NumCPU())
				_ = unix.SchedSetaffinity(0, &set)
				q := makeDNSQuery(uint16(0x1000 + i))
				<-start
				for j := 0; j < per; j++ {
					id := uint16(0x1000 + i*per + j)
					q[0], q[1] = byte(id>>8), byte(id)
					if err := unix.Sendto(fd, q, 0, dst); err != nil {
						atomic.AddInt64(&bad, 1)
					} else {
						atomic.AddInt64(&ok, 1)
					}
				}
			}(i)
		}
		close(start)
		wg.Wait()
		done.Store(true)
		<-rd
		_ = unix.Close(fd)
		fmt.Printf("BURST ok=%d err=%d answers=%d\n", ok, bad, answers)
		return 0

	case "sendn":
		sport := dnsCreditEnvInt("KDC_SPORT", 0)
		n := dnsCreditEnvInt("KDC_N", 1)
		dst := dnsCreditDstV4("KDC_DST", "10.96.0.10:53")
		txBase := dnsCreditEnvInt("KDC_TXBASE", 0x2000)
		fd, err := dnsCreditBoundUDP(sport, dnsCreditEnvInt("KDC_TMO_MS", 300))
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		buf := make([]byte, 1500)
		var ok, bad, ans int
		for i := 0; i < n; i++ {
			if err := unix.Sendto(fd, makeDNSQuery(uint16(txBase+i)), 0, dst); err != nil {
				bad++
				continue
			}
			ok++
			for {
				_, _, err := unix.Recvfrom(fd, buf, 0)
				if errors.Is(err, unix.EINTR) {
					continue
				}
				if err == nil {
					ans++
				}
				break
			}
		}
		_ = unix.Close(fd)
		fmt.Printf("SENDN ok=%d err=%d answered=%d\n", ok, bad, ans)
		return 0

	case "spray":
		sport := dnsCreditEnvInt("KDC_SPORT", 0)
		n := dnsCreditEnvInt("KDC_N", 1)
		txBase := dnsCreditEnvInt("KDC_TXBASE", 0x3000)
		txN := dnsCreditEnvInt("KDC_TXN", n)
		if txN <= 0 {
			txN = 1
		}
		dst := dnsCreditDstV4("KDC_DST", "127.0.0.1:26789")
		fd, err := dnsCreditBoundUDP(sport, 250)
		if err != nil {
			fmt.Println("err:", err)
			return 2
		}
		var done atomic.Bool
		var answers int64
		rd := make(chan struct{})
		go func() { answers = dnsCreditCollect(fd, done.Load, 4); close(rd) }()
		sent := 0
		for i := 0; i < n; i++ {
			if unix.Sendto(fd, makeDNSQuery(uint16(txBase+i%txN)), 0, dst) == nil {
				sent++
			}
			if i%64 == 63 {
				time.Sleep(time.Millisecond)
			}
		}
		done.Store(true)
		<-rd
		_ = unix.Close(fd)
		fmt.Printf("SPRAY sent=%d answered=%d\n", sent, answers)
		return 0

	case "raw_spoof":
		src := net.ParseIP(os.Getenv("KDC_SRC")).To4()
		sport := dnsCreditEnvInt("KDC_SPORT", 41999)
		dst := dnsCreditDstV4("KDC_DST", "127.0.0.1:26789")
		txid := uint16(dnsCreditEnvInt("KDC_TXID", 0xBEEF))
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_RAW)
		if err != nil {
			fmt.Println("err raw:", err)
			return 2
		}
		defer func() { _ = unix.Close(fd) }()
		payload := makeDNSQuery(txid)
		pkt := make([]byte, 28+len(payload))
		pkt[0] = 0x45
		binary.BigEndian.PutUint16(pkt[2:], uint16(len(pkt)))
		pkt[8] = 64
		pkt[9] = 17
		copy(pkt[12:16], src)
		copy(pkt[16:20], dst.Addr[:])
		binary.BigEndian.PutUint16(pkt[20:], uint16(sport))
		binary.BigEndian.PutUint16(pkt[22:], uint16(dst.Port))
		binary.BigEndian.PutUint16(pkt[24:], uint16(8+len(payload)))
		copy(pkt[28:], payload)
		to := &unix.SockaddrInet4{Addr: dst.Addr}
		sent := 0
		for i := 0; i < dnsCreditEnvInt("KDC_N", 1); i++ {
			if unix.Sendto(fd, pkt, 0, to) == nil {
				sent++
			}
		}
		fmt.Printf("RAW sent=%d\n", sent)
		return 0

	case "tcp_dial":
		dst := os.Getenv("KDC_DST")
		if dst == "" {
			dst = "10.96.0.10:53"
		}
		conn, err := net.DialTimeout("tcp4", dst, 2*time.Second)
		if err != nil {
			fmt.Println("err dial:", err)
			return 2
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16)
		n, rerr := conn.Read(buf)
		_ = conn.Close()
		fmt.Printf("TCP_DIAL ok=1 read=%d err=%v\n", n, rerr)
		return 0
	}
	fmt.Println("err: unknown dns credit helper mode", mode)
	return 2
}

func startCountedEchoDNS(t *testing.T, network, addr string, filter agent.DNSSlotFilterAttacher) (uint32, *atomic.Int64) {
	t.Helper()
	var cnt atomic.Int64
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			return filter.AttachDNSSlotFilter(c)
		},
	}
	pc, err := lc.ListenPacket(context.Background(), network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	_ = pc.(*net.UDPConn).SetReadBuffer(8 << 20)
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			cnt.Add(1)
			reply := append([]byte(nil), buf[:n]...)
			if len(reply) >= 4 {
				reply[2] |= 0x80
				reply[3] |= 0x80
			}
			_, _ = pc.WriteTo(reply, from)
		}
	}()
	return uint32(pc.LocalAddr().(*net.UDPAddr).Port), &cnt
}

func dnsCreditSetLinkState(ifName string, up bool) error {
	ifi, err := net.InterfaceByName(ifName)
	if err != nil {
		return err
	}
	var msg unix.IfInfomsg
	msg.Family = unix.AF_UNSPEC
	msg.Index = int32(ifi.Index)
	if up {
		msg.Flags = unix.IFF_UP
	}
	msg.Change = unix.IFF_UP
	body := make([]byte, unix.SizeofIfInfomsg)
	copy(body, unsafe.Slice((*byte)(unsafe.Pointer(&msg)), unix.SizeofIfInfomsg))
	return rtnetlinkDo(nlBuildMsg(unix.RTM_NEWLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, body))
}

func dnsCreditCountForPort(h *Hooks, slot uint32, sport int) int {
	sw := func(p uint16) uint16 { return (p << 8) | (p >> 8) }
	var k dnsSlotCreditKey
	var v uint64
	n := 0
	it := h.objects.DnsSlotCredits.Iterate()
	for it.Next(&k, &v) {
		if k.SlotPort == sw(uint16(slot)) && k.AppSrcPort == sw(uint16(sport)) && k.Family == 4 {
			n++
		}
	}
	return n
}

func dnsCreditParseField(s, key string) int64 {
	for _, f := range strings.Fields(s) {
		if strings.HasPrefix(f, key+"=") {
			v, _ := strconv.ParseInt(strings.TrimPrefix(f, key+"="), 10, 64)
			return v
		}
	}
	return -1
}

func setupDNSCreditHardeningHooks(t *testing.T) (*Hooks, string, structs.AgentInfo) {
	t.Helper()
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
	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap

	sock, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = sock.Close() })

	cg, err := os.MkdirTemp(cgroupV2Root(t), "keploy-dnscred-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(cg) })

	for _, p := range []struct {
		prog   *ebpf.Program
		attach ebpf.AttachType
	}{
		{h.objects.K_sockCreate, ebpf.AttachCGroupInetSockCreate},
		{h.objects.K_connect4, ebpf.AttachCGroupInet4Connect},
		{h.objects.K_udp4Sendmsg, ebpf.AttachCGroupUDP4Sendmsg},
		{h.objects.K_udp4Recvmsg, ebpf.AttachCGroupUDP4Recvmsg},
		{h.objects.K_getpeername4, ebpf.AttachCgroupInet4GetPeername},
		{h.objects.K_connect6, ebpf.AttachCGroupInet6Connect},
		{h.objects.K_udp6Sendmsg, ebpf.AttachCGroupUDP6Sendmsg},
		{h.objects.K_udp6Recvmsg, ebpf.AttachCGroupUDP6Recvmsg},
		{h.objects.K_getpeername6, ebpf.AttachCgroupInet6GetPeername},
		{h.objects.K_dnsEgress, ebpf.AttachCGroupInetEgress},
	} {
		l, err := link.AttachCgroup(link.CgroupOptions{Path: cg, Attach: p.attach, Program: p.prog})
		if err != nil {
			t.Fatalf("attach %v: %v", p.attach, err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}

	var info structs.AgentInfo
	info.KeployAgentNsPid = uint32(os.Getpid())
	if info.KeployAgentInode, info.KeployAgentDev, err = GetSelfInodeNumber(); err != nil {
		t.Fatal(err)
	}
	info.IsDocker = 1
	info.Flags = structs.FlagClassifies
	client := structs.ClientInfo{Mode: 2, ClientNSPID: 0x7ffffff0}
	for i := range client.PassThroughPorts {
		client.PassThroughPorts[i] = -1
	}
	if err := h.objects.KeployClientRegistrationMap.Update(uint64(0), client, ebpf.UpdateAny); err != nil {
		t.Fatal(err)
	}
	return h, cg, info
}

func setDNSCreditAgentTarget(t *testing.T, h *Hooks, info structs.AgentInfo, ip string, dnsPort uint32) {
	t.Helper()
	ip4, err := IPv4ToUint32(ip)
	if err != nil {
		t.Fatal(err)
	}
	ip6, err := ToIPv4MappedIPv6(ip)
	if err != nil {
		t.Fatal(err)
	}
	info.DNSPort = int32(dnsPort)
	info.Proxy = structs.ProxyInfo{IP4: ip4, IP6: ip6, Port: 16789}
	if err := h.SendAgentInfo(info); err != nil {
		t.Fatal(err)
	}
	// Trigger sys_enter_socket AFTER SendAgentInfo so register_agent populates
	// keploy_agent_kernel_pid_map / keploy_agent_exe_map cleanly.
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0); err == nil {
		_ = unix.Close(fd)
	}
}

func runDNSCreditHelperProc(t *testing.T, cg string, nsFD int, inCg bool, mode string, env ...string) string {
	t.Helper()
	var out []byte
	run := func() error {
		cmd := exec.Command(appExe(), "-test.run=^$")
		cmd.Env = append(append(os.Environ(), dnsCreditHelperEnv+"="+mode), env...)
		if inCg {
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
	}
	var err error
	if nsFD >= 0 {
		err = runInNetnsFD(nsFD, run)
	} else {
		err = run()
	}
	if err != nil {
		t.Fatalf("dns credit helper %s failed (%v): %s", mode, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// TestDNSCreditHardening_ConcurrentBurstNoLeak verifies atomic one-shot credit
// consumption under multi-CPU concurrency: after a high-volume burst on one
// fixed source port settles, zero credits remain and an outside-cgroup peer
// reusing that source port and spraying every burst txid receives 0 answers.
func TestDNSCreditHardening_ConcurrentBurstNoLeak(t *testing.T) {
	h, cg, info := setupDNSCreditHardeningHooks(t)
	ports := make([]uint32, agent.DNSMaxSlots)
	for i := range ports {
		p, _ := startCountedEchoDNS(t, "udp4", "127.0.0.1:0", h)
		ports[i] = p
	}
	setDNSCreditAgentTarget(t, h, info, "127.0.0.1", ports[0])
	if err := h.SetDNSSlotPorts(ports, nil); err != nil {
		t.Fatal(err)
	}

	threads := runtime.NumCPU()
	if threads > 8 {
		threads = 8
	}
	if threads < 2 {
		threads = 2
	}
	const total = 4000
	per := total / threads

	probe, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	sp := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()

	appOut := runDNSCreditHelperProc(t, cg, -1, true, "burst",
		fmt.Sprintf("KDC_SPORT=%d", sp),
		fmt.Sprintf("KDC_THREADS=%d", threads),
		fmt.Sprintf("KDC_PER=%d", per),
	)
	time.Sleep(250 * time.Millisecond)

	leftover := dnsCreditCountForPort(h, ports[0], sp)
	foreignOut := runDNSCreditHelperProc(t, cg, -1, false, "spray",
		fmt.Sprintf("KDC_SPORT=%d", sp),
		fmt.Sprintf("KDC_N=%d", total),
		"KDC_TXBASE=4096",
		fmt.Sprintf("KDC_TXN=%d", total),
		fmt.Sprintf("KDC_DST=127.0.0.1:%d", ports[0]),
	)
	t.Logf("burst threads=%d app=%q leftover=%d foreign=%q", threads, appOut, leftover, foreignOut)
	if leftover != 0 {
		t.Fatalf("leaked %d unconsumed credits after concurrent burst; want 0", leftover)
	}
	if got := dnsCreditParseField(foreignOut, "answered"); got != 0 {
		t.Fatalf("outside-cgroup peer reusing port %d got %d answers; want 0", sp, got)
	}
}

// TestDNSCreditHardening_ExpiredAndForgedSourceDropped verifies both:
//  1. Source-address binding: a forged source IP with a matching source port
//     and an outstanding credit's exact txid is dropped without consuming the
//     credit.
//  2. Credit TTL expiry (2 s): datagrams lost after egress leave orphaned
//     credits that expire past 2 s; after expiry, an outsider reusing the
//     app's exact source port and known txids (from either the pod netns or
//     the host netns) gets 0 answers and stale entries are deleted.
func TestDNSCreditHardening_ExpiredAndForgedSourceDropped(t *testing.T) {
	h, cg, info := setupDNSCreditHardeningHooks(t)
	pid := os.Getpid()
	vHost := fmt.Sprintf("kdch%d", pid%100000)
	vApp := fmt.Sprintf("kdca%d", pid%100000)
	nsFD, err := createIsolatedNetns()
	if err != nil {
		skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create netns: %v", err))
	}
	t.Cleanup(func() { _ = nlDelLink(vHost); _ = unix.Close(nsFD) })
	if err := nlCreateVeth(vHost, vApp, nsFD); err != nil {
		skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create veth: %v", err))
	}
	if err := nlAddOrDelAddr(true, vHost, net.IPv4(10, 200, 57, 1), 29, 0); err != nil {
		t.Fatal(err)
	}
	if err := dnsCreditSetLinkState(vHost, true); err != nil {
		t.Fatal(err)
	}
	if err := runInNetnsFD(nsFD, func() error {
		if err := nlSetLinkUp("lo"); err != nil {
			return err
		}
		if err := nlAddOrDelAddr(true, vApp, net.IPv4(10, 200, 57, 2), 29, 0); err != nil {
			return err
		}
		if err := nlSetLinkUp(vApp); err != nil {
			return err
		}
		return nlAddDefaultRouteV4(net.IPv4(10, 200, 57, 1))
	}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"all", "default", vHost} {
		_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+f+"/rp_filter", []byte("0"), 0o644)
	}

	ports := make([]uint32, agent.DNSMaxSlots)
	var c0 *atomic.Int64
	for i := range ports {
		p, c := startCountedEchoDNS(t, "udp4", "10.200.57.1:0", h)
		ports[i] = p
		if i == 0 {
			c0 = c
		}
	}
	setDNSCreditAgentTarget(t, h, info, "10.200.57.1", ports[0])
	if err := h.SetDNSSlotPorts(ports, nil); err != nil {
		t.Fatal(err)
	}
	slot0 := fmt.Sprintf("KDC_DST=10.200.57.1:%d", ports[0])
	const sp = 41999
	spE := fmt.Sprintf("KDC_SPORT=%d", sp)

	// Warm-up: legit in-cgroup app in pod netns works cleanly.
	warm := runDNSCreditHelperProc(t, cg, nsFD, true, "sendn", spE, "KDC_N=2", "KDC_TMO_MS=1000")
	if dnsCreditParseField(warm, "answered") != 2 {
		t.Fatalf("warm-up app failed: %q (listener_rcvd=%d credits=%d)", warm, c0.Load(), dnsCreditCountForPort(h, ports[0], sp))
	}

	// Drop agent-side veth so app datagrams earn egress credits that are never delivered.
	if err := dnsCreditSetLinkState(vHost, false); err != nil {
		t.Fatal(err)
	}
	_ = runDNSCreditHelperProc(t, cg, nsFD, true, "sendn", spE, "KDC_N=8", "KDC_TMO_MS=60", "KDC_TXBASE=8448")
	// Bounce vApp down+up while vHost is still down to flush any packets sitting
	// in vApp's neigh/arp_queue so they cannot be delivered late once vHost comes back up.
	if err := runInNetnsFD(nsFD, func() error {
		if err := dnsCreditSetLinkState(vApp, false); err != nil {
			return err
		}
		if err := dnsCreditSetLinkState(vApp, true); err != nil {
			return err
		}
		return nlAddDefaultRouteV4(net.IPv4(10, 200, 57, 1))
	}); err != nil {
		t.Fatalf("flush vApp neigh queue: %v", err)
	}
	if err := dnsCreditSetLinkState(vHost, true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	// Collect the exact live leftover txids currently in dns_slot_credits.
	sw16 := func(p uint16) uint16 { return (p << 8) | (p >> 8) }
	var liveTxIDs []uint16
	{
		var k dnsSlotCreditKey
		var v uint64
		it := h.objects.DnsSlotCredits.Iterate()
		for it.Next(&k, &v) {
			if k.SlotPort == sw16(uint16(ports[0])) && k.AppSrcPort == sw16(uint16(sp)) && k.Family == 4 {
				liveTxIDs = append(liveTxIDs, sw16(k.TxID))
			}
		}
	}
	minted := len(liveTxIDs)
	if minted == 0 {
		t.Fatalf("expected >= 1 orphaned credits after veth drop, got 0")
	}

	// 1. Source-address binding: forged source IP 10.200.57.5 with the app's
	//    exact source port and a live leftover credit's txid MUST be dropped
	//    immediately AND must not consume the credit.
	beforeEcho := c0.Load()
	_ = runDNSCreditHelperProc(t, cg, nsFD, false, "raw_spoof",
		"KDC_SRC=10.200.57.5", spE, slot0, "KDC_N=1", fmt.Sprintf("KDC_TXID=%d", liveTxIDs[0]),
	)
	time.Sleep(250 * time.Millisecond)
	if got := c0.Load() - beforeEcho; got != 0 {
		t.Fatalf("forged source IP 10.200.57.5 with matching port+txid 0x%x was accepted (%d packets); want 0", liveTxIDs[0], got)
	}
	if afterSpoof := dnsCreditCountForPort(h, ports[0], sp); afterSpoof != minted {
		t.Fatalf("forged source IP mutated credit count: %d -> %d", minted, afterSpoof)
	}

	// 2. Host-netns outsider (src 10.200.57.1 != pod IP 10.200.57.2) with the
	//    app's exact port and live leftover txids (0x2100..0x2107) MUST be
	//    dropped even BEFORE the 2 s TTL expires.
	beforeEcho = c0.Load()
	hostLive := runDNSCreditHelperProc(t, cg, -1, false, "spray",
		spE, "KDC_N=8", "KDC_TXBASE=8448", "KDC_TXN=8", slot0,
	)
	if got := dnsCreditParseField(hostLive, "answered"); got != 0 || c0.Load()-beforeEcho != 0 {
		t.Fatalf("different-source host outsider answered before TTL: %q listener=%d; want 0", hostLive, c0.Load()-beforeEcho)
	}

	// 3. Wait past the 2 s credit TTL so all 8 orphaned credits expire.
	time.Sleep(2400 * time.Millisecond)

	// Pod-netns outsider (SAME source IP 10.200.57.2, same port, exact known
	// leftover txids 0x2100..0x2107) MUST get 0 answers, and every touched
	// stale entry MUST be deleted on drop.
	beforeEcho = c0.Load()
	podExpired := runDNSCreditHelperProc(t, cg, nsFD, false, "spray",
		spE, "KDC_N=8", "KDC_TXBASE=8448", "KDC_TXN=8", slot0,
	)
	if got := dnsCreditParseField(podExpired, "answered"); got != 0 || c0.Load()-beforeEcho != 0 {
		t.Fatalf("same-source pod outsider redeemed expired credits (>2s): %q listener=%d; want 0", podExpired, c0.Load()-beforeEcho)
	}
	if remaining := dnsCreditCountForPort(h, ports[0], sp); remaining != 0 {
		t.Fatalf("expired credits were not deleted on drop: remaining=%d, want 0", remaining)
	}
}

// TestDNSCreditHardening_MasqueradingCNI tests how source-address-bound UDP
// and TCP DNS credits behave under CNI masquerading topologies:
//  1. Standard Kubernetes DaemonSet with host-netns POSTROUTING MASQUERADE
//     rules active (pod -> nodeIP enters INPUT, never POSTROUTING): BOTH UDP
//     and TCP DNS MUST succeed with source-address binding intact.
//  2. Explicit 3-netns routed SNAT hop (pod -> router with POSTROUTING
//     MASQUERADE -> agent) where the source IP is genuinely rewritten in
//     transit: verifies fail-closed behavior and logs the exact measurement.
func TestDNSCreditHardening_MasqueradingCNI(t *testing.T) {
	ipt, err := exec.LookPath("iptables")
	if err != nil {
		if os.Getenv("KEPLOY_DNS_MASQ_REQUIRED") == "1" {
			t.Fatalf("KEPLOY_DNS_MASQ_REQUIRED=1: iptables not found")
		}
		t.Skip("iptables not found")
	}

	h, cg, info := setupDNSCreditHardeningHooks(t)

	t.Run("DaemonSetWithHostMasqueradeRule", func(t *testing.T) {
		pid := os.Getpid()
		vHost := fmt.Sprintf("kdmh%d", pid%100000)
		vApp := fmt.Sprintf("kdma%d", pid%100000)
		nsFD, err := createIsolatedNetns()
		if err != nil {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create netns: %v", err))
		}
		t.Cleanup(func() { _ = nlDelLink(vHost); _ = unix.Close(nsFD) })
		if err := nlCreateVeth(vHost, vApp, nsFD); err != nil {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create veth: %v", err))
		}
		if err := nlAddOrDelAddr(true, vHost, net.IPv4(10, 200, 58, 1), 29, 0); err != nil {
			t.Fatal(err)
		}
		if err := nlSetLinkUp(vHost); err != nil {
			t.Fatal(err)
		}
		if err := runInNetnsFD(nsFD, func() error {
			if err := nlSetLinkUp("lo"); err != nil {
				return err
			}
			if err := nlAddOrDelAddr(true, vApp, net.IPv4(10, 200, 58, 2), 29, 0); err != nil {
				return err
			}
			if err := nlSetLinkUp(vApp); err != nil {
				return err
			}
			return nlAddDefaultRouteV4(net.IPv4(10, 200, 58, 1))
		}); err != nil {
			t.Fatal(err)
		}

		// Install a real kube-proxy/CNI-style POSTROUTING MASQUERADE rule on the host netns.
		if out, err := exec.Command(ipt, "-t", "nat", "-A", "POSTROUTING", "-s", "10.200.58.0/29", "-j", "MASQUERADE").CombinedOutput(); err != nil {
			if os.Getenv("KEPLOY_DNS_MASQ_REQUIRED") == "1" {
				t.Fatalf("iptables POSTROUTING MASQUERADE failed (%v): %s", err, string(out))
			}
			t.Skipf("iptables nat POSTROUTING unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		t.Cleanup(func() {
			_ = exec.Command(ipt, "-t", "nat", "-D", "POSTROUTING", "-s", "10.200.58.0/29", "-j", "MASQUERADE").Run()
		})

		ports := make([]uint32, agent.DNSMaxSlots)
		for i := range ports {
			p, _ := startCountedEchoDNS(t, "udp4", "10.200.58.1:0", h)
			ports[i] = p
		}
		setDNSCreditAgentTarget(t, h, info, "10.200.58.1", ports[0])
		if err := h.SetDNSSlotPorts(ports, nil); err != nil {
			t.Fatal(err)
		}

		// UDP DNS from pod netns -> host nodeIP must succeed 100%.
		udpOut := runDNSCreditHelperProc(t, cg, nsFD, true, "sendn", "KDC_N=4", "KDC_TMO_MS=1000")
		if got := dnsCreditParseField(udpOut, "answered"); got != 4 {
			t.Fatalf("DS UDP DNS with host MASQUERADE rule failed: %q (want answered=4)", udpOut)
		}

		// TCP DNS from pod netns -> host nodeIP must succeed and verify its SYN credit!
		tcpLn, err := net.Listen("tcp4", fmt.Sprintf("10.200.58.1:%d", ports[0]))
		if err != nil {
			t.Fatalf("listen tcp4: %v", err)
		}
		defer func() { _ = tcpLn.Close() }()
		creditOK := make(chan bool, 1)
		go func() {
			c, err := tcpLn.Accept()
			if err != nil {
				creditOK <- false
				return
			}
			defer func() { _ = c.Close() }()
			ap := c.RemoteAddr().(*net.TCPAddr).AddrPort()
			ok, _ := h.ConsumeTCPDNSCredit(ap)
			if ok {
				_, _ = c.Write([]byte("OK"))
			}
			creditOK <- ok
		}()
		tcpOut := runDNSCreditHelperProc(t, cg, nsFD, true, "tcp_dial", "KDC_DST=10.96.0.10:53")
		if !<-creditOK {
			t.Fatalf("DS TCP DNS SYN credit rejected under host MASQUERADE rule (helper=%q)", tcpOut)
		}
		t.Logf("DaemonSet with host POSTROUTING MASQUERADE: UDP=%q TCP=%q (saddr preserved on pod->nodeIP INPUT path)", udpOut, tcpOut)
	})

	t.Run("RoutedSNATHopFailsClosed", func(t *testing.T) {
		// 3-netns routed SNAT topology:
		//   pod netns (10.200.61.2/30) <-> router netns (10.200.61.1/30 & 10.200.62.2/30, ip_forward=1, POSTROUTING MASQUERADE) <-> agent/host netns (10.200.62.1/30)
		// Because SNAT genuinely rewrites the packet's source IP in transit
		// (10.200.61.2 -> 10.200.62.2), k_dns_egress records 10.200.61.2 while
		// k_dns_slot_filter and TCP Accept see 10.200.62.2 -> both fail closed
		// (the exact same (saddr, sport) invariant as redirect_proxy_map).
		pid := os.Getpid() % 10000
		vHost := fmt.Sprintf("ksnh%d", pid)
		vRtrOut := fmt.Sprintf("ksro%d", pid)
		vRtrIn := fmt.Sprintf("ksri%d", pid)
		vPod := fmt.Sprintf("ksnp%d", pid)

		rtrFD, err := createIsolatedNetns()
		if err != nil {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create router netns: %v", err))
		}
		podFD, err := createIsolatedNetns()
		if err != nil {
			_ = unix.Close(rtrFD)
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create pod netns: %v", err))
		}
		t.Cleanup(func() {
			_ = nlDelLink(vHost)
			_ = runInNetnsFD(rtrFD, func() error { _ = nlDelLink(vRtrIn); return nil })
			_ = unix.Close(podFD)
			_ = unix.Close(rtrFD)
		})

		if err := nlCreateVeth(vHost, vRtrOut, rtrFD); err != nil {
			skipOrFatalCrossNetns(t, fmt.Sprintf("cannot create host-router veth: %v", err))
		}
		if err := nlAddOrDelAddr(true, vHost, net.IPv4(10, 200, 62, 1), 30, 0); err != nil {
			t.Fatal(err)
		}
		if err := nlSetLinkUp(vHost); err != nil {
			t.Fatal(err)
		}

		if err := runInNetnsFD(rtrFD, func() error {
			if err := nlCreateVeth(vRtrIn, vPod, podFD); err != nil {
				return err
			}
			if err := nlSetLinkUp("lo"); err != nil {
				return err
			}
			if err := nlAddOrDelAddr(true, vRtrOut, net.IPv4(10, 200, 62, 2), 30, 0); err != nil {
				return err
			}
			if err := nlSetLinkUp(vRtrOut); err != nil {
				return err
			}
			if err := nlAddOrDelAddr(true, vRtrIn, net.IPv4(10, 200, 61, 1), 30, 0); err != nil {
				return err
			}
			if err := nlSetLinkUp(vRtrIn); err != nil {
				return err
			}
			if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
				return err
			}
			if out, err := exec.Command(ipt, "-t", "nat", "-A", "POSTROUTING", "-o", vRtrOut, "-j", "MASQUERADE").CombinedOutput(); err != nil {
				return fmt.Errorf("router MASQUERADE: %v (%s)", err, strings.TrimSpace(string(out)))
			}
			return nil
		}); err != nil {
			t.Fatalf("setup router netns: %v", err)
		}

		if err := runInNetnsFD(podFD, func() error {
			if err := nlSetLinkUp("lo"); err != nil {
				return err
			}
			if err := nlAddOrDelAddr(true, vPod, net.IPv4(10, 200, 61, 2), 30, 0); err != nil {
				return err
			}
			if err := nlSetLinkUp(vPod); err != nil {
				return err
			}
			return nlAddDefaultRouteV4(net.IPv4(10, 200, 61, 1))
		}); err != nil {
			t.Fatalf("setup pod netns: %v", err)
		}

		ports := make([]uint32, agent.DNSMaxSlots)
		var c0 *atomic.Int64
		for i := range ports {
			p, c := startCountedEchoDNS(t, "udp4", "10.200.62.1:0", h)
			ports[i] = p
			if i == 0 {
				c0 = c
			}
		}
		setDNSCreditAgentTarget(t, h, info, "10.200.62.1", ports[0])
		if err := h.SetDNSSlotPorts(ports, nil); err != nil {
			t.Fatal(err)
		}

		// UDP across actual source-rewriting SNAT: k_dns_egress sees 10.200.61.2,
		// k_dns_slot_filter sees 10.200.62.2 -> fails closed (0 accepted).
		udpOut := runDNSCreditHelperProc(t, cg, podFD, true, "sendn", "KDC_N=2", "KDC_TMO_MS=300")
		if got := dnsCreditParseField(udpOut, "answered"); got != 0 || c0.Load() != 0 {
			t.Fatalf("routed SNAT UDP unexpectedly passed: %q listener=%d; want fail-closed 0", udpOut, c0.Load())
		}

		// TCP across actual source-rewriting SNAT: Accept sees 10.200.62.2 !=
		// 10.200.61.2 recorded in dns_tcp_credits -> ConsumeTCPDNSCredit returns false.
		tcpLn, err := net.Listen("tcp4", fmt.Sprintf("10.200.62.1:%d", ports[0]))
		if err != nil {
			t.Fatalf("listen tcp4: %v", err)
		}
		defer func() { _ = tcpLn.Close() }()
		snatPeer := make(chan string, 1)
		creditOK := make(chan bool, 1)
		go func() {
			c, err := tcpLn.Accept()
			if err != nil {
				snatPeer <- ""
				creditOK <- false
				return
			}
			defer func() { _ = c.Close() }()
			ap := c.RemoteAddr().(*net.TCPAddr).AddrPort()
			ok, _ := h.ConsumeTCPDNSCredit(ap)
			snatPeer <- ap.Addr().String()
			creditOK <- ok
		}()
		tcpOut := runDNSCreditHelperProc(t, cg, podFD, true, "tcp_dial", "KDC_DST=10.96.0.10:53")
		gotPeer := <-snatPeer
		gotOK := <-creditOK
		if gotPeer != "10.200.62.2" {
			t.Fatalf("routed SNAT did not rewrite TCP peer IP: saw %q, want 10.200.62.2", gotPeer)
		}
		if gotOK {
			t.Fatalf("routed SNAT TCP SYN credit unexpectedly accepted for SNATed peer %s (helper=%q)", gotPeer, tcpOut)
		}
		t.Logf("Routed SNAT hop (10.200.61.2 -> %s): UDP=%q listener=%d TCP_credit_ok=%v (fails closed as expected when source IP is SNATed)", gotPeer, udpOut, c0.Load(), gotOK)
	})
}
