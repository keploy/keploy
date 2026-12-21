//go:build linux && pidmap_integration

package linux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	"go.keploy.io/server/v3/utils/bindaddr"
)

const v6OnlyRedirectHelperEnv = "KEPLOY_TEST_V6ONLY_REDIRECT_DST"

// TestV6OnlyRedirectHelperProcess is the re-exec'd child process used by
// TestV6OnlyAppDialRedirectsToLoopbackV6AndResolvesViaGetForConn. It stays
// inactive during normal test runs unless KEPLOY_TEST_V6ONLY_REDIRECT_DST is
// set.
func TestV6OnlyRedirectHelperProcess(t *testing.T) {
	dst := os.Getenv(v6OnlyRedirectHelperEnv)
	if dst == "" {
		return
	}
	// Wait until parent has placed this PID into the test cgroup and
	// target_namespace_pids, then closed stdin.
	_, _ = io.ReadAll(os.Stdin)

	var v6onlyVal int
	var optErr error
	dialer := net.Dialer{
		Timeout: 3 * time.Second,
		Control: func(_, _ string, rc syscall.RawConn) error {
			return rc.Control(func(fd uintptr) {
				if err := unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1); err != nil {
					optErr = err
					return
				}
				v6onlyVal, optErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
			})
		},
	}
	conn, err := dialer.Dial("tcp6", dst)
	if err != nil {
		fmt.Printf("HELPER_ERR:dial:%v\n", err)
		os.Exit(1)
	}
	defer func() { _ = conn.Close() }()
	if optErr != nil || v6onlyVal != 1 {
		fmt.Printf("HELPER_ERR:v6only:val=%d err=%v\n", v6onlyVal, optErr)
		os.Exit(1)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		fmt.Printf("HELPER_ERR:read:%v\n", err)
		os.Exit(1)
	}
	fmt.Printf("HELPER_GOT:%s\n", strings.TrimSpace(line))
	os.Exit(0)
}

func findCgroupV2Mount(t *testing.T) string {
	t.Helper()
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		t.Fatalf("open /proc/self/mountinfo: %v", err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), " - ", 2)
		if len(parts) != 2 {
			continue
		}
		rhs := strings.Fields(parts[1])
		if len(rhs) == 0 || rhs[0] != "cgroup2" {
			continue
		}
		lhs := strings.Fields(parts[0])
		if len(lhs) >= 5 {
			return lhs[4]
		}
	}
	t.Skip("cgroup v2 mount not found")
	return ""
}

// TestV6OnlyAppDialRedirectsToLoopbackV6AndResolvesViaGetForConn proves the
// real kernel path on a non-Docker Linux host end-to-end:
//  1. Real embedded BPF objects are loaded and k_setsockopt, k_connect6,
//     k_sockops, and k_app_conn_release are attached to an isolated cgroup v2.
//  2. resolveProxyInfo starts on the safe ::ffff:127.0.0.1 fallback while
//     RedirectTargets requests [127.0.0.1, ::1] (OptionalV6=true).
//  3. Once the real [::1] proxy listener binds, SetProxyLoopbackV6(true)
//     writes native ::1 into keploy_agent_registration_map.
//  4. A real child process dials an unreachable external IPv6 destination
//     ([2001:db8::99]:44321) over a tcp6 socket with IPV6_V6ONLY=1.
//  5. k_connect6 redirects the connection to [::1]:proxyPort, k_sockops
//     records the redirect entry keyed by [::1]:srcPort, and Hooks.GetForConn
//     returns the original destination (2001:db8::99, port 44321).
func TestV6OnlyAppDialRedirectsToLoopbackV6AndResolvesViaGetForConn(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to load and attach real eBPF cgroup hooks")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ln, err := bindaddr.ListenTCP(ctx, bindaddr.Loopback6(), 0)
	if err != nil {
		t.Skipf("IPv6 loopback [::1] unavailable in this environment: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	proxyPort := uint32(ln.Addr().(*net.TCPAddr).Port)

	if err := rlimit.RemoveMemlock(); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("root without the capabilities eBPF needs: %v", err)
		}
		t.Fatalf("remove memlock rlimit: %v", err)
	}

	cgRoot := findCgroupV2Mount(t)
	cg, err := os.MkdirTemp(cgRoot, "keploy-v6only-redir-")
	if err != nil {
		if errors.Is(err, os.ErrPermission) || errors.Is(err, unix.EROFS) {
			t.Skipf("cannot create test cgroup under %s: %v", cgRoot, err)
		}
		t.Fatalf("create test cgroup under %s: %v", cgRoot, err)
	}
	t.Cleanup(func() { _ = os.Remove(cg) })

	h := NewHooks(zap.NewNop(), &config.Config{})
	spec, err := hookSpec()
	if err != nil {
		t.Fatalf("load keploy BPF spec: %v", err)
	}
	if err := spec.LoadAndAssign(&h.objects, hookLoadOptions()); err != nil {
		var ve *ebpf.VerifierError
		if !errors.As(err, &ve) && errors.Is(err, os.ErrPermission) {
			t.Skipf("root without the capabilities eBPF needs: %v", err)
		}
		t.Fatalf("load embedded keploy BPF objects: %v", err)
	}
	t.Cleanup(func() { _ = h.objects.Close() })

	h.agentRegistrationMap = h.objects.KeployAgentRegistrationMap
	h.clientRegistrationMap = h.objects.KeployClientRegistrationMap
	h.redirectProxyMap = h.objects.RedirectProxyMap

	sockTP, err := link.Tracepoint("syscalls", "sys_enter_socket", h.objects.SyscallProbeEntrySocket, nil)
	if err != nil {
		t.Fatalf("attach sys_enter_socket: %v", err)
	}
	t.Cleanup(func() { _ = sockTP.Close() })

	// Resolve proxy info as a non-Docker host with IPv6 redirect enabled:
	// initial target must be safe ::ffff:127.0.0.1 until SetProxyLoopbackV6(true).
	setupOpts := config.Agent{
		IsDocker:           false,
		EnableIPv6Redirect: true,
		ProxyPort:          proxyPort,
	}
	proxyInfo, err := h.resolveProxyInfo(ctx, setupOpts, agent.HookCfg{})
	if err != nil {
		t.Fatalf("resolveProxyInfo: %v", err)
	}
	mappedLoop4, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if proxyInfo.IP6 != mappedLoop4 {
		t.Fatalf("initial proxyInfo.IP6 = %#x, want safe fallback %#x", proxyInfo.IP6, mappedLoop4)
	}
	rt := h.RedirectTargets()
	if !rt.OptionalV6 || len(rt.Proxy) != 2 || rt.Proxy[1] != bindaddr.Loopback6() {
		t.Fatalf("RedirectTargets() = %+v, want [127.0.0.1, ::1] OptionalV6=true", rt)
	}

	selfPid := uint32(os.Getpid())
	agentInode, agentDev, err := GetSelfInodeNumber()
	if err != nil {
		t.Fatalf("GetSelfInodeNumber: %v", err)
	}
	agentInfo := structs.AgentInfo{
		KeployAgentNsPid: selfPid,
		KeployAgentInode: agentInode,
		KeployAgentDev:   agentDev,
		DNSPort:          -1,
		IsDocker:         1,
		Proxy:            proxyInfo,
	}
	if err := h.SendAgentInfo(agentInfo); err != nil {
		t.Fatalf("SendAgentInfo: %v", err)
	}
	var ci structs.ClientInfo
	ci.Mode = 1
	ci.ClientNSPID = 0x7ffffff0
	for i := range ci.PassThroughPorts {
		ci.PassThroughPorts[i] = -1
	}
	if err := h.SendClientInfo(ci); err != nil {
		t.Fatalf("SendClientInfo: %v", err)
	}
	// Trigger sys_enter_socket from this process so the kernel registers our
	// real host TGID (and agent exe inode) even inside a nested PID namespace.
	if fd, serr := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0); serr != nil {
		t.Fatalf("register agent via socket(): %v", serr)
	} else {
		_ = unix.Close(fd)
	}

	if err := h.attachSetsockopt(cg, h.objects, link.AttachCgroup); err != nil {
		t.Fatalf("attachSetsockopt: %v", err)
	}
	t.Cleanup(func() {
		if h.setsockopt != nil {
			_ = h.setsockopt.Close()
		}
	})

	for _, att := range []struct {
		name string
		typ  ebpf.AttachType
		prog *ebpf.Program
	}{
		{"k_sockops", ebpf.AttachCGroupSockOps, h.objects.K_sockops},
		{"k_connect6", ebpf.AttachCGroupInet6Connect, h.objects.K_connect6},
		{"k_app_conn_release", ebpf.AttachCgroupInetSockRelease, h.objects.K_appConnRelease},
	} {
		l, aerr := link.AttachCgroup(link.CgroupOptions{
			Path:    cg,
			Attach:  att.typ,
			Program: att.prog,
		})
		if aerr != nil {
			t.Fatalf("attach %s: %v", att.name, aerr)
		}
		t.Cleanup(func() { _ = l.Close() })
	}

	// [::1] bound -> publish native ::1 to kernel keploy_agent_registration_map.
	if err := h.SetProxyLoopbackV6(true); err != nil {
		t.Fatalf("SetProxyLoopbackV6(true): %v", err)
	}
	if got := h.ProxyIPv6(); got != "::1" {
		t.Fatalf("ProxyIPv6() after SetProxyLoopbackV6(true) = %q, want \"::1\"", got)
	}

	const (
		origIPStr = "2001:db8::99"
		origPort  = uint32(44321)
	)
	wantIP6 := nativeIPv6Words(net.ParseIP(origIPStr))

	type acceptResult struct {
		remote netip.AddrPort
		dest   *agent.NetworkAddress
		err    error
	}
	accepted := make(chan acceptResult, 1)
	var acceptWG sync.WaitGroup
	// Registered AFTER BPF link and h.objects.Close() cleanups so LIFO
	// cleanup closes ln and joins the accept goroutine before closing any
	// kernel maps (preventing concurrent redirectProxyMap use-after-close).
	t.Cleanup(func() {
		_ = ln.Close()
		acceptWG.Wait()
	})
	acceptWG.Add(1)
	go func() {
		defer acceptWG.Done()
		conn, aerr := ln.Accept()
		if aerr != nil {
			accepted <- acceptResult{err: fmt.Errorf("accept on [::1]:%d: %w", proxyPort, aerr)}
			return
		}
		defer func() { _ = conn.Close() }()

		remote := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
		var dest *agent.NetworkAddress
		var gerr error
		deadline := time.Now().Add(2 * time.Second)
		for {
			dest, gerr = h.GetForConn(ctx, remote)
			if gerr == nil || !errors.Is(gerr, ebpf.ErrKeyNotExist) || ctx.Err() != nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if gerr != nil {
			accepted <- acceptResult{remote: remote, err: fmt.Errorf("GetForConn(%s): %w", remote, gerr)}
			return
		}
		if derr := h.DeleteForConn(ctx, remote); derr != nil {
			accepted <- acceptResult{remote: remote, dest: dest, err: fmt.Errorf("DeleteForConn(%s): %w", remote, derr)}
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintln(conn, "V6ONLY_REAL_HOOKS_OK")
		accepted <- acceptResult{remote: remote, dest: dest}
	}()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// Copy the test binary to a fresh temp file so the helper runs under a
	// distinct executable inode from the agent (runs_agent_binary() returns
	// false and sys_enter_socket classifies the helper's real host TGID via
	// client_ns_pid even inside a nested PID namespace).
	helperBin := filepath.Join(t.TempDir(), "v6only-helper")
	srcF, err := os.Open(exe)
	if err != nil {
		t.Fatalf("open test executable: %v", err)
	}
	dstF, err := os.OpenFile(helperBin, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		_ = srcF.Close()
		t.Fatalf("create helper binary: %v", err)
	}
	if _, err := io.Copy(dstF, srcF); err != nil {
		_ = dstF.Close()
		_ = srcF.Close()
		t.Fatalf("copy helper binary: %v", err)
	}
	_ = srcF.Close()
	if err := dstF.Close(); err != nil {
		t.Fatalf("close helper binary: %v", err)
	}

	cgf, err := os.Open(cg)
	if err != nil {
		t.Fatalf("open cgroup %s: %v", cg, err)
	}
	defer func() { _ = cgf.Close() }()

	cmd := exec.CommandContext(ctx, helperBin, "-test.run=^TestV6OnlyRedirectHelperProcess$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=[%s]:%d", v6OnlyRedirectHelperEnv, origIPStr, origPort))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		UseCgroupFD: true,
		CgroupFD:    int(cgf.Fd()),
		Pdeathsig:   syscall.SIGKILL,
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	var outBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	_ = stdin.Close()

	waitErr := cmd.Wait()
	if waitErr != nil {
		t.Fatalf("helper failed (%v): %s", waitErr, outBuf.String())
	}
	if !strings.Contains(outBuf.String(), "HELPER_GOT:V6ONLY_REAL_HOOKS_OK") {
		t.Fatalf("helper output = %q, want HELPER_GOT:V6ONLY_REAL_HOOKS_OK", outBuf.String())
	}

	select {
	case res := <-accepted:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.remote.Addr() != netip.MustParseAddr("::1") {
			t.Fatalf("accepted remote addr = %s, want ::1", res.remote.Addr())
		}
		if res.dest.Version != 6 || res.dest.IPv6Addr != wantIP6 || res.dest.Port != origPort {
			t.Fatalf("GetForConn(%s) = {Version:%d IPv6:%#x Port:%d}, want {Version:6 IPv6:%#x Port:%d}",
				res.remote, res.dest.Version, res.dest.IPv6Addr, res.dest.Port, wantIP6, origPort)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for [::1] proxy listener accept")
	}
}
