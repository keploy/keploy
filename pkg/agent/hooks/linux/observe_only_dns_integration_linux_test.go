//go:build linux && pidmap_integration

package linux

import (
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
)

const obsDNSHelperEnv = "KEPLOY_OBS_DNS_HELPER"

func TestObserveOnlyDNSHelper(t *testing.T) {
	mode := os.Getenv(obsDNSHelperEnv)
	if mode == "" {
		t.Skip("subprocess helper only")
	}
	tv := unix.Timeval{Sec: 2}
	buf := make([]byte, 512)

	switch mode {
	case "v4_unconnected":
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatalf("socket AF_INET: %v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)

		q := makeDNSQuery(0x4242)
		dst := &unix.SockaddrInet4{Port: 53, Addr: [4]byte{127, 199, 53, 1}}
		if err := unix.Sendto(fd, q, 0, dst); err != nil {
			t.Fatalf("sendto v4: %v", err)
		}
		n, from, err := recvfromRetry(fd, buf)
		if err != nil {
			t.Fatalf("recvfrom v4: %v", err)
		}
		sa4, ok := from.(*unix.SockaddrInet4)
		if !ok {
			t.Fatalf("unexpected v4 peer type %T", from)
		}
		if n < 4 || binary.BigEndian.Uint16(buf[:2]) != 0x4242 || buf[2]&0x80 == 0 {
			t.Fatalf("unexpected v4 DNS reply: n=%d head=%x", n, buf[:min(n, 4)])
		}
		if sa4.Addr != [4]byte{127, 199, 53, 1} || sa4.Port != 53 {
			t.Fatalf("v4 reply came from %v:%d, want 127.199.53.1:53", net.IP(sa4.Addr[:]), sa4.Port)
		}

	case "v6_mapped_unconnected":
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatalf("socket AF_INET6: %v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)

		q := makeDNSQuery(0x4343)
		var mapped [16]byte
		mapped[10] = 0xff
		mapped[11] = 0xff
		copy(mapped[12:], []byte{127, 199, 53, 1})
		dst := &unix.SockaddrInet6{Port: 53, Addr: mapped}
		if err := unix.Sendto(fd, q, 0, dst); err != nil {
			t.Fatalf("sendto v6-mapped: %v", err)
		}
		n, from, err := recvfromRetry(fd, buf)
		if err != nil {
			t.Fatalf("recvfrom v6-mapped: %v", err)
		}
		sa6, ok := from.(*unix.SockaddrInet6)
		if !ok {
			t.Fatalf("unexpected v6-mapped peer type %T", from)
		}
		if n < 4 || binary.BigEndian.Uint16(buf[:2]) != 0x4343 || buf[2]&0x80 == 0 {
			t.Fatalf("unexpected v6-mapped DNS reply: n=%d head=%x", n, buf[:min(n, 4)])
		}
		if sa6.Addr != mapped || sa6.Port != 53 {
			t.Fatalf("v6-mapped reply came from [%v]:%d, want [::ffff:127.199.53.1]:53", net.IP(sa6.Addr[:]), sa6.Port)
		}

	case "v6_native_unconnected":
		fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatalf("socket AF_INET6 native: %v", err)
		}
		defer func() { _ = unix.Close(fd) }()
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)

		q := makeDNSQuery(0x4444)
		var lo6 [16]byte
		lo6[15] = 1
		dst := &unix.SockaddrInet6{Port: 53, Addr: lo6}
		if err := unix.Sendto(fd, q, 0, dst); err != nil {
			t.Fatalf("sendto v6-native: %v", err)
		}
		n, from, err := recvfromRetry(fd, buf)
		if err != nil {
			t.Fatalf("recvfrom v6-native: %v", err)
		}
		sa6, ok := from.(*unix.SockaddrInet6)
		if !ok {
			t.Fatalf("unexpected v6-native peer type %T", from)
		}
		if n < 4 || binary.BigEndian.Uint16(buf[:2]) != 0x4444 || buf[2]&0x80 == 0 {
			t.Fatalf("unexpected v6-native DNS reply: n=%d head=%x", n, buf[:min(n, 4)])
		}
		if sa6.Addr != lo6 || sa6.Port != 53 {
			t.Fatalf("v6-native reply came from [%v]:%d, want [::1]:53", net.IP(sa6.Addr[:]), sa6.Port)
		}

	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

// TestObserveOnly_UnconnectedUDPDNSNotHijacked proves against the real Linux
// kernel and Keploy's real embedded BPF object that in observe-only mode
// (FlagObserveOnly), unconnected UDP:53 queries (AF_INET, dual-stack AF_INET6
// v4-mapped like Java/Netty, and native AF_INET6) reach their original upstream
// destination untouched without being hijacked to Keploy's DNS port.
func TestObserveOnly_UnconnectedUDPDNSNotHijacked(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for cgroup v2 eBPF attach")
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		t.Skip("cgroup v2 root not mounted at /sys/fs/cgroup")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatal(err)
	}

	// Bind a real upstream DNS echo listener on 127.199.53.1:53.
	up4, err := net.ListenPacket("udp4", "127.199.53.1:53")
	if err != nil {
		t.Fatalf("listen upstream udp4 127.199.53.1:53: %v", err)
	}
	t.Cleanup(func() { _ = up4.Close() })
	var upstreamV4Hits atomic.Int64
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, rerr := up4.ReadFrom(buf)
			if rerr != nil {
				return
			}
			upstreamV4Hits.Add(1)
			reply := append([]byte(nil), buf[:n]...)
			if len(reply) >= 4 {
				reply[2] |= 0x80
				reply[3] |= 0x80
			}
			_, _ = up4.WriteTo(reply, from)
		}
	}()

	// Native IPv6 upstream listener on [::1]:53 (explicitly log bound vs skipped).
	var upstreamV6Hits atomic.Int64
	hasNativeV6Upstream := false
	if up6, err := net.ListenPacket("udp6", "[::1]:53"); err != nil {
		t.Logf("native IPv6 upstream [::1]:53 unavailable (will skip native v6 check): %v", err)
	} else {
		hasNativeV6Upstream = true
		t.Logf("native IPv6 upstream [::1]:53 bound for k_udp6_sendmsg observe-only verification")
		t.Cleanup(func() { _ = up6.Close() })
		go func() {
			buf := make([]byte, 512)
			for {
				n, from, rerr := up6.ReadFrom(buf)
				if rerr != nil {
					return
				}
				upstreamV6Hits.Add(1)
				reply := append([]byte(nil), buf[:n]...)
				if len(reply) >= 4 {
					reply[2] |= 0x80
					reply[3] |= 0x80
				}
				_, _ = up6.WriteTo(reply, from)
			}
		}()
	}

	// Bind canary "Keploy DNS" listeners (v4 + optional v6) that count hijacked
	// datagrams and do NOT reply (reproducing the Flipkart timeout when UDP:53
	// is hijacked).
	keployPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen canary keploy udp4: %v", err)
	}
	t.Cleanup(func() { _ = keployPC.Close() })
	keployDNSPort := uint32(keployPC.LocalAddr().(*net.UDPAddr).Port)
	var keployHits atomic.Int64
	go func() {
		buf := make([]byte, 512)
		for {
			_, _, rerr := keployPC.ReadFrom(buf)
			if rerr != nil {
				return
			}
			keployHits.Add(1)
		}
	}()
	keployDNS6Port := keployDNSPort
	if keployPC6, err := net.ListenPacket("udp6", "[::1]:0"); err == nil {
		t.Cleanup(func() { _ = keployPC6.Close() })
		keployDNS6Port = uint32(keployPC6.LocalAddr().(*net.UDPAddr).Port)
		go func() {
			buf := make([]byte, 512)
			for {
				_, _, rerr := keployPC6.ReadFrom(buf)
				if rerr != nil {
					return
				}
				keployHits.Add(1)
			}
		}()
	}

	spec, err := hookSpec()
	if err != nil {
		t.Fatalf("hookSpec: %v", err)
	}
	h := NewHooks(zap.NewNop(), &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("LoadAndAssign: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })
	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap
	h.clientRegistrationMap = h.objects.KeployClientRegistrationMap

	tp, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = tp.Close() })

	cg, err := os.MkdirTemp("/sys/fs/cgroup", "keploy-obs-dns-")
	if err != nil {
		t.Fatalf("create cgroup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(cg) })

	for _, p := range []struct {
		name   string
		prog   *ebpf.Program
		attach ebpf.AttachType
	}{
		{"sock_create", h.objects.K_sockCreate, ebpf.AttachCGroupInetSockCreate},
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
			// recvmsg4/6 (available since kernel 5.2) are attached non-fatally;
			// sendmsg4/6 and dns_egress are required.
			if strings.Contains(p.name, "recvmsg") {
				t.Logf("skipping %s attach on this kernel: %v", p.name, err)
				continue
			}
			t.Fatalf("attach %s: %v", p.name, err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}

	client := structs.ClientInfo{Mode: 1, ClientNSPID: 0x7ffffff0}
	for i := range client.PassThroughPorts {
		client.PassThroughPorts[i] = -1
	}
	if err := h.SendClientInfo(client); err != nil {
		t.Fatalf("SendClientInfo: %v", err)
	}

	ip4, err := IPv4ToUint32("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ip6, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	inode, dev, err := GetSelfInodeNumber()
	if err != nil {
		t.Fatal(err)
	}
	baseInfo := structs.AgentInfo{
		KeployAgentNsPid: uint32(os.Getpid()),
		KeployAgentInode: inode,
		KeployAgentDev:   dev,
		IsDocker:         1,
		DNSPort:          int32(keployDNSPort),
		Proxy:            structs.ProxyInfo{IP4: ip4, IP6: ip6, Port: 16789},
	}

	runHelperRaw := func(t *testing.T, mode string) (string, error) {
		t.Helper()
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()
		cmd := exec.Command(appExe(), "-test.run=^TestObserveOnlyDNSHelper$", "-test.v")
		cmd.Env = append(os.Environ(), obsDNSHelperEnv+"="+mode)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgf.Fd())}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	runHelper := func(t *testing.T, mode string) {
		t.Helper()
		if out, err := runHelperRaw(t, mode); err != nil {
			t.Fatalf("helper %s failed (%v): %s", mode, err, out)
		}
	}

	// Register this test process in keploy_agent_kernel_pid_map by writing
	// initial AgentInfo and triggering sys_enter_socket once.
	ctrlInfo := baseInfo
	ctrlInfo.Flags = structs.FlagClassifies
	ctrlInfo.DNSPort = int32(keployDNSPort)
	if err := h.SendAgentInfo(ctrlInfo); err != nil {
		t.Fatalf("SendAgentInfo (control): %v", err)
	}
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0); err == nil {
		_ = unix.Close(fd)
	}

	countRedirectedCookies := func(t *testing.T) int {
		t.Helper()
		var k uint64
		var v uint8
		n := 0
		it := h.objects.DnsRedirectedCookies.Iterate()
		for it.Next(&k, &v) {
			n++
		}
		return n
	}

	clearRedirectedCookies := func(t *testing.T) {
		t.Helper()
		clearHashMap[uint64, uint8](h.objects.DnsRedirectedCookies)
		clearHashMap[uint64, structs.DestInfo](h.objects.OrigDstByCookie)
	}

	// Positive control: WITHOUT FlagObserveOnly, the child in this cgroup IS
	// intercepted and its unconnected UDP:53 query IS redirected to Keploy's
	// canary DNS listener (and never reaches upstream). This rules out any
	// false-pass where pid_filter simply failed to match the child.
	t.Run("control_without_FlagObserveOnly_redirects", func(t *testing.T) {
		clearRedirectedCookies(t)
		beforeUp4 := upstreamV4Hits.Load()
		beforeKeploy := keployHits.Load()
		_, _ = runHelperRaw(t, "v4_unconnected") // canary does not reply, so recvfrom times out
		if gotK := keployHits.Load() - beforeKeploy; gotK < 1 {
			t.Fatalf("control failed: keploy canary DNS listener got %d hits, want >= 1 (child was not intercepted!)", gotK)
		}
		if gotUp := upstreamV4Hits.Load() - beforeUp4; gotUp != 0 {
			t.Fatalf("control failed: upstream got %d hits without FlagObserveOnly, want 0", gotUp)
		}
		clearRedirectedCookies(t)
	})

	t.Run("via_sendFinalAgentInfo", func(t *testing.T) {
		clearRedirectedCookies(t)
		prev := agent.AgentInfoCustomizer
		t.Cleanup(func() { agent.AgentInfoCustomizer = prev })
		agent.AgentInfoCustomizer = func(info *structs.AgentInfo) {
			info.Flags |= structs.FlagObserveOnly
		}

		// Mark h.socket non-nil so classifyFlag sets FlagClassifies like a live run.
		h.socket = tp
		t.Cleanup(func() { h.socket = nil })

		if err := h.sendFinalAgentInfo(baseInfo, func(*structs.AgentInfo) error { return nil }, h.SendAgentInfo); err != nil {
			t.Fatalf("sendFinalAgentInfo: %v", err)
		}
		var got structs.AgentInfo
		if err := h.objects.KeployAgentRegistrationMap.Lookup(uint32(0), &got); err != nil {
			t.Fatalf("lookup agent_info: %v", err)
		}
		if got.DNSPort != -1 {
			t.Errorf("agent_info.DNSPort in BPF map = %d, want -1", got.DNSPort)
		}
		if got.Flags&structs.FlagObserveOnly == 0 {
			t.Errorf("agent_info.Flags = %#x, missing FlagObserveOnly", got.Flags)
		}

		beforeUp4 := upstreamV4Hits.Load()
		beforeKeploy := keployHits.Load()
		runHelper(t, "v4_unconnected")
		runHelper(t, "v6_mapped_unconnected")
		time.Sleep(50 * time.Millisecond)

		if gotUp := upstreamV4Hits.Load() - beforeUp4; gotUp != 2 {
			t.Errorf("upstream v4 DNS hits = %d, want 2", gotUp)
		}
		if gotK := keployHits.Load() - beforeKeploy; gotK != 0 {
			t.Errorf("keploy canary DNS listener received %d hijacked packets, want 0", gotK)
		}
		if c := countRedirectedCookies(t); c != 0 {
			t.Errorf("dns_redirected_cookies has %d entries, want 0", c)
		}
	})

	t.Run("bpf_honours_FlagObserveOnly_even_with_live_DNSPort", func(t *testing.T) {
		// Write FlagObserveOnly WITH a positive DNSPort and populated DNS slot
		// table directly into the BPF maps — proving the BPF programs themselves
		// honour FlagObserveOnly like k_connect4/k_connect6 do.
		directInfo := baseInfo
		directInfo.Flags = structs.FlagObserveOnly | structs.FlagClassifies
		directInfo.DNSPort = int32(keployDNSPort)
		if err := h.SendAgentInfo(directInfo); err != nil {
			t.Fatalf("SendAgentInfo: %v", err)
		}
		v4Slots := make([]uint32, agent.DNSMaxSlots)
		v6Slots := make([]uint32, agent.DNSMaxSlots)
		for i := range v4Slots {
			v4Slots[i] = keployDNSPort
			v6Slots[i] = keployDNS6Port
		}
		if err := h.SetDNSSlotPorts(v4Slots, v6Slots); err != nil {
			t.Fatalf("SetDNSSlotPorts: %v", err)
		}
		t.Cleanup(h.ClearDNSSlotPorts)

		beforeUp4 := upstreamV4Hits.Load()
		beforeKeploy := keployHits.Load()
		runHelper(t, "v4_unconnected")
		runHelper(t, "v6_mapped_unconnected")
		if hasNativeV6Upstream {
			beforeUp6 := upstreamV6Hits.Load()
			runHelper(t, "v6_native_unconnected")
			if gotUp6 := upstreamV6Hits.Load() - beforeUp6; gotUp6 != 1 {
				t.Errorf("upstream native v6 DNS hits = %d, want 1", gotUp6)
			} else {
				t.Logf("native IPv6 observe-only check passed ([::1]:53 received %d direct hit)", gotUp6)
			}
		} else {
			t.Logf("native IPv6 observe-only check skipped ([::1]:53 not bound)")
		}
		time.Sleep(50 * time.Millisecond)

		if gotUp := upstreamV4Hits.Load() - beforeUp4; gotUp != 2 {
			t.Errorf("upstream v4 DNS hits = %d, want 2 (BPF must not redirect under FlagObserveOnly)", gotUp)
		}
		if gotK := keployHits.Load() - beforeKeploy; gotK != 0 {
			t.Errorf("keploy canary DNS listener received %d hijacked packets despite FlagObserveOnly, want 0", gotK)
		}
		if c := countRedirectedCookies(t); c != 0 {
			t.Errorf("dns_redirected_cookies has %d entries despite FlagObserveOnly, want 0", c)
		}
		var alloc4, alloc6 dnsSlotAlloc
		if err := h.objects.DnsSlotAlloc4.LookupWithFlags(uint32(0), &alloc4, ebpf.LookupLock); err != nil {
			t.Fatalf("lookup dns_slot_alloc4: %v", err)
		}
		if alloc4.NextSlot != 0 || alloc4.Overflow != 0 {
			t.Errorf("dns_slot_alloc4 = %+v, want {NextSlot:0 Overflow:0}", alloc4)
		}
		if err := h.objects.DnsSlotAlloc6.LookupWithFlags(uint32(0), &alloc6, ebpf.LookupLock); err != nil {
			t.Fatalf("lookup dns_slot_alloc6: %v", err)
		}
		if alloc6.NextSlot != 0 || alloc6.Overflow != 0 {
			t.Errorf("dns_slot_alloc6 = %+v, want {NextSlot:0 Overflow:0}", alloc6)
		}
	})
}
