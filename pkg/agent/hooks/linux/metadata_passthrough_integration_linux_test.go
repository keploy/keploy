//go:build linux && proxyconns_integration

package linux

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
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
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	metaCombinedNetnsEnv  = "KEPLOY_META_COMBINED_IN_NETNS"
	metaCombinedClientEnv = "KEPLOY_META_COMBINED_CLIENT_DST"
)

// TestMetadataCombinedClientHelper is re-executed inside the intercepted cgroup
// by TestCombinedKernelAndProxyMetadataBlockInTestMode.
func TestMetadataCombinedClientHelper(t *testing.T) {
	dst := os.Getenv(metaCombinedClientEnv)
	if dst == "" {
		t.Skip("helper invoked directly")
	}
	conn, err := net.DialTimeout("tcp4", dst, 3*time.Second)
	if err != nil {
		fmt.Printf("HELPER_ERR:%v\n", err)
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET /latest/meta-data/ HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", dst); err != nil {
		fmt.Printf("HELPER_ERR:%v\n", err)
		return
	}
	body, err := io.ReadAll(conn)
	if err != nil && len(body) == 0 {
		fmt.Printf("HELPER_ERR:%v\n", err)
		return
	}
	fmt.Printf("HELPER_BODY:%s\n", strings.TrimSpace(string(body)))
}

// TestCombinedKernelAndProxyMetadataBlockInTestMode verifies the combined
// kernel eBPF + userspace proxy contract in MODE_TEST inside a dedicated Linux
// network namespace and cgroup v2:
//  1. A non-metadata target on a pass-through port (127.0.0.1:<port>) bypasses
//     the proxy directly and reaches the live server.
//  2. A cloud metadata target on the SAME pass-through port
//     (169.254.169.254:<port>) is NOT bypassed by k_connect4 in MODE_TEST, is
//     redirected to Keploy's real Proxy, and is refused by the proxy despite
//     both a port-only BypassRule and OnMiss=MissPassthrough (0 live hits and
//     warn-once logged).
//  3. Port 53 is exempt from the metadata exception on both sides so explicit
//     port-53 pass-through reaches a link-local resolver (169.254.169.253:53).
func TestCombinedKernelAndProxyMetadataBlockInTestMode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for eBPF and CLONE_NEWNET")
	}
	if os.Getenv(metaCombinedNetnsEnv) != "1" {
		cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestCombinedKernelAndProxyMetadataBlockInTestMode$")
		cmd.Env = append(os.Environ(), metaCombinedNetnsEnv+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags: syscall.CLONE_NEWNET,
			Pdeathsig:  syscall.SIGKILL,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("combined kernel+proxy metadata test failed in netns (%v):\n%s", err, string(out))
		}
		t.Logf("%s", string(out))
		return
	}

	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("RemoveMemlock: %v", err)
	}
	if err := nlSetLinkUp("lo"); err != nil {
		t.Fatalf("set lo up: %v", err)
	}
	for _, ip := range []net.IP{net.IPv4(169, 254, 169, 254), net.IPv4(169, 254, 169, 253)} {
		if err := nlAddOrDelAddr(true, "lo", ip, 32, 0); err != nil {
			t.Fatalf("add %s to lo: %v", ip, err)
		}
	}

	startServer := func(addr, tag string, hits *atomic.Int32) int {
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatalf("listen %s: %v", addr, err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				hits.Add(1)
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					_ = c.SetDeadline(time.Now().Add(2 * time.Second))
					_, _ = http.ReadRequest(bufio.NewReader(c))
					_, _ = fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(tag), tag)
				}(c)
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port
	}

	var loopHits, imdsHits, dns53Hits atomic.Int32
	targetPort := startServer("127.0.0.1:0", "DIRECT-LOOP", &loopHits)
	startServer(fmt.Sprintf("169.254.169.254:%d", targetPort), "LIVE-IMDS-DATA", &imdsHits)
	startServer("169.254.169.253:53", "DIRECT-DNS53", &dns53Hits)

	spec, err := loadBpf()
	if err != nil {
		t.Fatalf("loadBpf: %v", err)
	}
	if p := spec.Programs["k_sockops"]; p != nil {
		p.Type = ebpf.SockOps
		p.AttachType = ebpf.AttachCGroupSockOps
	}
	h := NewHooks(zap.NewNop(), &config.Config{})
	if err := spec.LoadAndAssign(&h.objects, nil); err != nil {
		t.Fatalf("LoadAndAssign: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })
	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap
	h.redirectProxyMap = h.objects.RedirectProxyMap
	h.proxyIP4 = "127.0.0.1"

	sockTP, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = sockTP.Close() })

	root := findCgroupV2Root(t)
	cg, err := os.MkdirTemp(root, "keploy-meta-combined-")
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
		{"sockops", h.objects.K_sockops, ebpf.AttachCGroupSockOps},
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

	freeLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick proxy port: %v", err)
	}
	chosenProxyPort := uint32(freeLn.Addr().(*net.TCPAddr).Port)
	_ = freeLn.Close()

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = chosenProxyPort
	cfg.DNSPort = 0
	if err := models.SetMode(models.MODE_TEST); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	px := proxy.New(zap.NewNop(), h, cfg)

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	t.Cleanup(func() {
		cancel()
		_ = g.Wait()
	})
	if err := px.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.1"}); err != nil {
		t.Fatalf("StartProxy: %v", err)
	}
	if px.Port == 0 {
		t.Fatal("StartProxy left px.Port == 0")
	}
	if err := px.Mock(ctx, models.OutgoingOptions{
		Mocking: true,
		OnMiss:  models.MissPassthrough,
		Rules: []models.BypassRule{
			{Port: uint(targetPort)},
			{Port: 53},
		},
	}); err != nil {
		t.Fatalf("Proxy.Mock: %v", err)
	}

	var info structs.AgentInfo
	info.KeployAgentNsPid = uint32(os.Getpid())
	if info.KeployAgentInode, info.KeployAgentDev, err = GetSelfInodeNumber(); err != nil {
		t.Fatalf("GetSelfInodeNumber: %v", err)
	}
	info.IsDocker = 1
	info.DNSPort = int32(px.DNSPort)
	info.Flags = structs.FlagClassifies
	ip4, err := IPv4ToUint32("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ip6, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	info.Proxy = structs.ProxyInfo{IP4: ip4, IP6: ip6, Port: px.Port}
	if err := h.SendAgentInfo(info); err != nil {
		t.Fatalf("SendAgentInfo: %v", err)
	}

	client := structs.ClientInfo{Mode: 2, ClientNSPID: 0x7ffffff0}
	for i := range client.PassThroughPorts {
		client.PassThroughPorts[i] = -1
	}
	client.PassThroughPorts[0] = int32(targetPort)
	client.PassThroughPorts[1] = 53
	if err := h.objects.KeployClientRegistrationMap.Update(uint64(0), client, ebpf.UpdateAny); err != nil {
		t.Fatalf("update client registration: %v", err)
	}
	if fd, serr := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0); serr == nil {
		_ = unix.Close(fd)
	}

	// Copy /proc/self/exe to a distinct file inode so eBPF's own-binary filter
	// does not exclude the simulated application process.
	appBin := copySelfExe(t)

	runClient := func(dst string) string {
		cgf, err := os.Open(cg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cgf.Close() }()
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		cmd := exec.CommandContext(cctx, appBin, "-test.v", "-test.run=^TestMetadataCombinedClientHelper$")
		cmd.Env = append(os.Environ(), metaCombinedClientEnv+"="+dst)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			UseCgroupFD: true,
			CgroupFD:    int(cgf.Fd()),
			Pdeathsig:   syscall.SIGKILL,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helper(%s) failed (%v): %s", dst, err, string(out))
		}
		return string(out)
	}

	// 1. Non-metadata target on pass-through port bypasses kernel directly.
	loopOut := runClient(fmt.Sprintf("127.0.0.1:%d", targetPort))
	if !strings.Contains(loopOut, "DIRECT-LOOP") || loopHits.Load() != 1 {
		t.Fatalf("non-metadata pass-through failed: hits=%d out=%s", loopHits.Load(), loopOut)
	}

	// 2. Cloud metadata target on the SAME pass-through port must NOT bypass
	//    k_connect4 in MODE_TEST, must reach Keploy's proxy, and must NOT hit
	//    the live IMDS listener (0 hits, answered by Keploy's proxy with 502).
	imdsOut := runClient(fmt.Sprintf("169.254.169.254:%d", targetPort))
	if imdsHits.Load() != 0 || strings.Contains(imdsOut, "LIVE-IMDS-DATA") {
		t.Fatalf("metadata target on pass-through port reached live listener! hits=%d out=%s", imdsHits.Load(), imdsOut)
	}
	if !strings.Contains(imdsOut, "keploy: no matching mock found") {
		t.Fatalf("expected redirected metadata request to be refused by Keploy proxy (502 no matching mock), got out=%s", imdsOut)
	}

	// 3. Port 53 is exempt from the metadata exception: explicit port-53
	//    pass-through reaches the link-local resolver directly.
	dnsOut := runClient("169.254.169.253:53")
	if !strings.Contains(dnsOut, "DIRECT-DNS53") || dns53Hits.Load() != 1 {
		t.Fatalf("port-53 link-local pass-through failed: hits=%d out=%s", dns53Hits.Load(), dnsOut)
	}
}

func copySelfExe(t *testing.T) string {
	t.Helper()
	src, err := os.Open("/proc/self/exe")
	if err != nil {
		t.Fatalf("open /proc/self/exe: %v", err)
	}
	defer func() { _ = src.Close() }()
	dstPath := t.TempDir() + "/app-helper"
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create helper copy: %v", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		t.Fatalf("copy helper exe: %v", err)
	}
	if err := dst.Close(); err != nil {
		t.Fatalf("close helper exe: %v", err)
	}
	return dstPath
}
