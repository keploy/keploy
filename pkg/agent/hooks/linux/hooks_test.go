//go:build linux

package linux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/rlimit"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// newTestHooks constructs a Hooks value that is safe to call GetProxyInfo on
// without loading any BPF programs. GetProxyInfo's non-docker branch only
// touches opts/cfg and the IPv4/IPv6 helper routines — it does not dereference
// the BPF maps or eBPF object handles — so an otherwise-zero Hooks is fine.
func newTestHooks(t *testing.T) *Hooks {
	t.Helper()
	return &Hooks{
		logger:       zap.NewNop(),
		proxyIP4:     "127.0.0.1",
		proxyIP6:     [4]uint32{0, 0, 0, 1},
		objectsMutex: sync.RWMutex{},
		m:            sync.Mutex{},
	}
}

// The address the agent hands the proxy's DNS server is where the kernel is
// told to send the application's connections. A native agent shares the
// application's network namespace, so that is loopback, whatever the machine's
// network is — none at all, on a laptop with its network off. An agent started
// with --is-docker is reached at its container's own address.
func TestProxyIPv4IsWhereTheKernelSendsTheApplication(t *testing.T) {
	for _, tc := range []struct {
		name     string
		isDocker bool
	}{
		{"native", false},
		{"--is-docker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "127.0.0.1"
			if tc.isDocker {
				ip, err := utils.GetContainerIP()
				if err != nil {
					t.Skipf("no address here for a container's agent to be reached at: %v", err)
				}
				if ip.To4() != nil {
					want = ip.String()
				}
			}
			h := NewHooks(zap.NewNop(), &config.Config{})
			// Not the constructor's loopback: the native case has to show that
			// resolveProxyInfo wrote the address, not that nothing did.
			h.proxyIP4 = "192.0.2.99"

			info, err := h.resolveProxyInfo(context.Background(), config.Agent{IsDocker: tc.isDocker}, agent.HookCfg{IsDocker: tc.isDocker})
			if err != nil {
				t.Fatalf("the agent could not tell where its proxy is reached: %v", err)
			}
			if got := h.ProxyIPv4(); got != want {
				t.Fatalf("the proxy is reached at %q, want %q", got, want)
			}
			if redirect, _ := IPv4ToUint32(h.ProxyIPv4()); redirect != info.IP4 {
				t.Fatalf("ProxyIPv4 says %s, but the kernel is told to send connections to %08x", h.ProxyIPv4(), info.IP4)
			}
			if h.proxyIP6 != info.IP6 {
				t.Fatalf("the hooks log the IPv6 redirect target as %08x, but the kernel is told %08x", h.proxyIP6, info.IP6)
			}
		})
	}
}

// An agent started with --is-docker has the kernel send the applications'
// connections to its container's address. A container with an IPv4 address
// keeps what keploy always did: IPv4 there, IPv6 to its v4-mapped form. A
// container on a single-stack IPv6 network (an IPv6-only Pod) has none, and
// its agent used to exit at start; its IPv6 connections now go to its own
// IPv6 address, and its IPv4 ones (only loopback's exist there) to loopback,
// which the applications share with the agent.
func TestGetProxyInfoDockerSendsConnectionsToTheContainersAddress(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addr4     string
		addr6     string
		wantIP4   string
		wantIP6   string
		wantDNS4  string
		wantProxy string
	}{
		{"IPv4 only", "10.244.0.5", "", "10.244.0.5", "::ffff:10.244.0.5", "10.244.0.5", ""},
		// Dual-stack containers start on IPv4-mapped IPv6 until the proxy confirms
		// the optional native IPv6 listener bound via SetProxyOptionalV6(true).
		{"dual-stack", "10.244.0.5", "fd00:10:244::5", "10.244.0.5", "::ffff:10.244.0.5", "10.244.0.5", ""},
		{"IPv6 only, unique local", "", "fd00:10:244::5", "127.0.0.1", "fd00:10:244::5", "127.0.0.1", "fd00:10:244::5"},
		{"IPv6 only, global", "", "2001:db8:1:2:3:4:5:6", "127.0.0.1", "2001:db8:1:2:3:4:5:6", "127.0.0.1", "2001:db8:1:2:3:4:5:6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubContainerAddresses(t, func() (net.IP, net.IP, error) {
				return net.ParseIP(tc.addr4), net.ParseIP(tc.addr6), nil
			})
			h := NewHooks(zap.NewNop(), &config.Config{})
			opts := config.Agent{SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789, EnableIPv6Redirect: true}}

			info, err := h.resolveProxyInfo(context.Background(), opts, agent.HookCfg{IsDocker: true})
			if err != nil {
				t.Fatalf("the agent could not tell where its proxy is reached: %v", err)
			}
			var ip4 [4]byte
			binary.BigEndian.PutUint32(ip4[:], info.IP4)
			if got := net.IP(ip4[:]).String(); got != tc.wantIP4 {
				t.Fatalf("IPv4 connections go to %s, want %s", got, tc.wantIP4)
			}
			if got := ip6Text(info.IP6); got != tc.wantIP6 {
				t.Fatalf("IPv6 connections go to %s, want %s", got, tc.wantIP6)
			}
			if info.Port != 16789 {
				t.Fatalf("connections go to port %d, want the proxy's 16789", info.Port)
			}
			if got := h.ProxyIPv4(); got != tc.wantDNS4 {
				t.Fatalf("the DNS server answers with %s, want %s", got, tc.wantDNS4)
			}
			if got := h.ProxyIPv6(); got != tc.wantProxy {
				t.Fatalf("ProxyIPv6() = %q, want %q", got, tc.wantProxy)
			}
			if h.proxyIP6 != info.IP6 {
				t.Fatalf("the hooks log the IPv6 redirect target as %08x, but the kernel is told %08x", h.proxyIP6, info.IP6)
			}
			if tc.name == "dual-stack" {
				_, optV6, hasOptV6, err := h.getProxyInfoWithOptionalV6(context.Background(), opts, agent.HookCfg{IsDocker: true})
				if err != nil {
					t.Fatalf("getProxyInfoWithOptionalV6: %v", err)
				}
				if !hasOptV6 {
					t.Fatalf("dual-stack container should mark native IPv6 bind as optional")
				}
				if got := ip6Text(optV6); got != "fd00:10:244::5" {
					t.Fatalf("optional native IPv6 target = %s, want fd00:10:244::5", got)
				}
			}
		})
	}
}

// A container with no address to be reached at stops the agent with the
// lookup's own error, its tag kept for the exit status.
func TestGetProxyInfoDockerWithNoAddressFails(t *testing.T) {
	want := fmt.Errorf("%w: no address", utils.ErrEnvironmentUnsupported)
	stubContainerAddresses(t, func() (net.IP, net.IP, error) { return nil, nil, want })
	h := newTestHooks(t)
	_, err := h.GetProxyInfo(context.Background(), config.Agent{SetupOptions: models.SetupOptions{IsDocker: true}}, agent.HookCfg{IsDocker: true})
	if !errors.Is(err, utils.ErrEnvironmentUnsupported) {
		t.Fatalf("GetProxyInfo returned %v, want the lookup's tagged error", err)
	}
}

// stubContainerAddresses has GetProxyInfo read the container's addresses from
// lookup for the rest of the test.
func stubContainerAddresses(t *testing.T, lookup func() (net.IP, net.IP, error)) {
	t.Helper()
	old := containerAddresses
	containerAddresses = lookup
	t.Cleanup(func() { containerAddresses = old })
}

// ip6Text is the address ProxyInfo.IP6 holds, as the programs write it into a
// redirected connection: each word in network order.
func ip6Text(w [4]uint32) string {
	b := make(net.IP, net.IPv6len)
	for i, v := range w {
		binary.BigEndian.PutUint32(b[4*i:], v)
	}
	if b.To4() != nil {
		return "::ffff:" + b.To4().String()
	}
	return b.String()
}

func TestGetProxyInfo_NonDocker_ReturnsNonZeroIPv6(t *testing.T) {
	h := newTestHooks(t)

	// EnableIPv6Redirect is true by default on Config.New(); simulate that
	// here directly on a SetupOptions value.
	opts := config.Agent{
		SetupOptions: models.SetupOptions{
			IsDocker:           false,
			ProxyPort:          16789,
			EnableIPv6Redirect: true,
		},
	}
	cfg := agent.HookCfg{Pid: 0, IsDocker: false}

	info, err := h.GetProxyInfo(context.Background(), opts, cfg)
	if err != nil {
		t.Fatalf("GetProxyInfo returned error: %v", err)
	}

	zero := [4]uint32{}
	if info.IP6 == zero {
		t.Fatalf("expected non-zero IP6 when EnableIPv6Redirect=true, got %v", info.IP6)
	}

	// Initial non-Docker GetProxyInfo returns safe ::ffff:127.0.0.1 fallback
	// until Proxy confirms [::1] actually bound via SetProxyOptionalV6(true).
	want, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatalf("ToIPv4MappedIPv6 helper error: %v", err)
	}
	if info.IP6 != want {
		t.Fatalf("unexpected initial IP6 value: got %v, want %v", info.IP6, want)
	}

	if info.Port != opts.ProxyPort {
		t.Errorf("Port = %d, want %d", info.Port, opts.ProxyPort)
	}
}

func TestGetProxyInfo_NonDocker_ZeroWhenDisabled(t *testing.T) {
	h := newTestHooks(t)

	opts := config.Agent{
		SetupOptions: models.SetupOptions{
			IsDocker:           false,
			ProxyPort:          16789,
			EnableIPv6Redirect: false,
		},
	}
	// cfg.Port == 0 ensures the "explicit port override" branch does not
	// flip IP6 to non-zero on its own.
	cfg := agent.HookCfg{Pid: 0, IsDocker: false, Port: 0}

	info, err := h.GetProxyInfo(context.Background(), opts, cfg)
	if err != nil {
		t.Fatalf("GetProxyInfo returned error: %v", err)
	}

	zero := [4]uint32{}
	if info.IP6 != zero {
		t.Fatalf("expected zero IP6 when EnableIPv6Redirect=false and cfg.Port==0, got %v", info.IP6)
	}
}

func TestGetProxyInfo_NonDocker_CfgPortOverrideStillForcesV6(t *testing.T) {
	// Regression guard: even with the flag disabled, an explicit cfg.Port
	// override keeps the v4-mapped v6 address so the pre-existing behaviour
	// for per-app port overrides is preserved.
	h := newTestHooks(t)

	opts := config.Agent{
		SetupOptions: models.SetupOptions{
			IsDocker:           false,
			ProxyPort:          16789,
			EnableIPv6Redirect: false,
		},
	}
	cfg := agent.HookCfg{Pid: 0, IsDocker: false, Port: 17000}

	info, err := h.GetProxyInfo(context.Background(), opts, cfg)
	if err != nil {
		t.Fatalf("GetProxyInfo returned error: %v", err)
	}

	zero := [4]uint32{}
	if info.IP6 == zero {
		t.Fatalf("expected non-zero IP6 when cfg.Port override is set, got %v", info.IP6)
	}
	wantMapped, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatalf("ToIPv4MappedIPv6: %v", err)
	}
	if info.IP6 != wantMapped {
		t.Fatalf("expected safe initial v4-mapped fallback %v when cfg.Port override is set, got %v", wantMapped, info.IP6)
	}
	if info.Port != cfg.Port {
		t.Errorf("Port = %d, want %d", info.Port, cfg.Port)
	}
}

// Linux 7.1 added two fields to the BTF header, layout_off and layout_len, for
// a section that gives the size of each kind of type (include/uapi/linux/btf.h),
// and a kernel built with pahole 1.31 or later fills them in: Fedora 44's 7.2
// kernels do. cilium/ebpf before v0.22.0 refused such a header ("parsing .BTF
// header: header contains non-zero trailer"), and with it the kernel's whole
// BTF, so load() could not apply the objects' CO-RE relocations and the agent
// refused to start on those kernels. v0.22.0 accepts the two fields; it does
// not read the section they point to, so this pins the header, and the layout
// bytes are only there to lay the blob out as such a kernel's is: types, then
// the layout section, then the strings. load() reads /sys/kernel/btf/vmlinux
// with the parser this test calls.
func TestKernelBTFWithALayoutSectionLoads(t *testing.T) {
	le := binary.LittleEndian
	var types []byte
	// One type, BTF_KIND_INT (1) named "int": 32 bits, signed.
	for _, v := range []uint32{1, 1 << 24, 4, 1<<24 | 32} {
		types = le.AppendUint32(types, v)
	}
	// struct btf_layout {info_sz, elem_sz u8; flags u16} for kinds 0 to 19, as
	// libbpf writes it (tools/lib/bpf/btf.c, layouts[]) and 7.2.7's BTF has it.
	var layout []byte
	for _, sz := range [][2]uint8{
		{0, 0}, {4, 0}, {0, 0}, {12, 0}, {0, 12}, {0, 12}, {0, 8}, {0, 0}, {0, 0}, {0, 0},
		{0, 0}, {0, 0}, {0, 0}, {0, 8}, {4, 0}, {0, 12}, {0, 0}, {4, 0}, {0, 0}, {0, 12},
	} {
		layout = append(layout, sz[0], sz[1], 0, 0)
	}
	strs := []byte("\x00int\x00")
	blob := le.AppendUint16(nil, 0xeB9F)
	blob = append(blob, 1, 0) // version, flags
	for _, v := range []uint32{
		32,                    // hdr_len
		0, uint32(len(types)), // type_off, type_len
		uint32(len(types) + len(layout)), uint32(len(strs)), // str_off, str_len
		uint32(len(types)), uint32(len(layout)), // layout_off, layout_len
	} {
		blob = le.AppendUint32(blob, v)
	}
	blob = append(append(append(blob, types...), layout...), strs...)

	spec, err := btf.LoadSpecFromReader(bytes.NewReader(blob))
	if err != nil {
		t.Fatalf("the BTF of a kernel with a layout section does not load: %v", err)
	}
	var i *btf.Int
	if err := spec.TypeByName("int", &i); err != nil {
		t.Fatalf("the loaded BTF has no int: %v", err)
	}
	if i.Size != 4 || i.Encoding != btf.Signed {
		t.Fatalf("int is %d bytes, encoding %v, want 4 and signed", i.Size, i.Encoding)
	}
}

// This kernel's BTF loads, every type of it, with the parser load() uses,
// without root: a kernel whose BTF header or encoding cilium/ebpf refuses
// fails here, on whatever machine runs it. (A misread field that still
// decodes would not.) Skipped on a kernel without BTF in sysfs.
func TestThisKernelsBTFLoads(t *testing.T) {
	if _, err := os.Stat("/sys/kernel/btf/vmlinux"); err != nil {
		t.Skipf("this kernel has no /sys/kernel/btf/vmlinux: %v", err)
	}
	spec, err := btf.LoadKernelSpec()
	if err != nil {
		t.Fatalf("this kernel's BTF (%s) does not load: %v", kernelRelease(), err)
	}
	n := 0
	for _, err := range spec.All() {
		if err != nil {
			t.Fatalf("type %d of this kernel's BTF (%s) does not decode: %v", n+1, kernelRelease(), err)
		}
		n++
	}
	if n == 0 {
		t.Fatalf("this kernel's BTF (%s) has no types", kernelRelease())
	}
}

// The agent's objects load on this kernel as load() loads them (hookSpec,
// hookLoadOptions): the call that failed where cilium/ebpf could not read the
// kernel's BTF, since each object's CO-RE relocations are applied against it.
// Nothing is attached. Needs root.
func TestTheHooksLoadOnThisKernel(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("loading the agent's eBPF objects needs root")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("root without the capabilities eBPF needs, as in a default container: %v", err)
		}
		t.Fatalf("remove the memlock limit: %v", err)
	}
	spec, err := hookSpec()
	if err != nil {
		t.Fatal(err)
	}
	var objs bpfObjects
	if err := spec.LoadAndAssign(&objs, hookLoadOptions()); err != nil {
		var ve *ebpf.VerifierError
		if !errors.As(err, &ve) && errors.Is(err, os.ErrPermission) {
			t.Skipf("root without the capabilities eBPF needs, as in a default container: %v", err)
		}
		if errors.As(err, &ve) {
			t.Fatalf("the verifier refused the hooks on this kernel (%s): %v\n%s", kernelRelease(), err, strings.Join(ve.Log, "\n"))
		}
		t.Fatalf("the hooks do not load on this kernel (%s): %v", kernelRelease(), err)
	}
	if err := objs.Close(); err != nil {
		t.Fatalf("close the hooks: %v", err)
	}
}

func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "unknown kernel"
	}
	return unix.ByteSliceToString(u.Release[:])
}

// The hooks load without a verifier log: the kernel's formatting of it was
// nearly all of the load's time (hookLoadOptions). cilium/ebpf asks for a log
// only to explain a rejection.
func TestTheHooksLoadWithoutAVerifierLog(t *testing.T) {
	opts := hookLoadOptions()
	if opts.Programs.LogLevel != 0 {
		t.Errorf("the hooks load with verifier log level %v, want none", opts.Programs.LogLevel)
	}
	if opts.Programs.LogSizeStart != 0 {
		t.Errorf("the hooks load with a %d-byte verifier log buffer, want none", opts.Programs.LogSizeStart)
	}
	if opts.Programs.LogDisabled {
		t.Error("the hooks load with the verifier log disabled: a rejection would carry no log at all")
	}
}

func TestAttachSetsockoptAndUnLoad(t *testing.T) {
	t.Run("attaches AttachCGroupSetsockopt and closes on unLoad", func(t *testing.T) {
		orig := agent.AgentInfoCustomizer
		agent.AgentInfoCustomizer = nil
		t.Cleanup(func() { agent.AgentInfoCustomizer = orig })

		h := newTestHooks(t)
		attach, got, _ := refusingAttach()
		if err := h.attachSetsockopt("/sys/fs/cgroup", bpfObjects{}, attach); err != nil {
			t.Fatalf("attachSetsockopt: %v", err)
		}
		l, ok := got[ebpf.AttachCGroupSetsockopt]
		if !ok || l == nil {
			t.Fatalf("expected AttachCGroupSetsockopt to be attached, got %v", got)
		}
		if h.setsockopt != l {
			t.Fatalf("h.setsockopt = %v, want %v", h.setsockopt, l)
		}
		h.unLoad(context.Background(), agent.HookCfg{})
		if !l.closed {
			t.Fatal("expected unLoad to close h.setsockopt")
		}
	})

	t.Run("skips attach in observe-only mode", func(t *testing.T) {
		orig := agent.AgentInfoCustomizer
		agent.AgentInfoCustomizer = func(info *structs.AgentInfo) {
			info.Flags |= structs.FlagObserveOnly
		}
		t.Cleanup(func() { agent.AgentInfoCustomizer = orig })

		h := newTestHooks(t)
		attach, got, _ := refusingAttach(ebpf.AttachCGroupSetsockopt)
		if err := h.attachSetsockopt("/sys/fs/cgroup", bpfObjects{}, attach); err != nil {
			t.Fatalf("attachSetsockopt in observe-only mode returned error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("observe-only mode must not attach k_setsockopt, got %v", got)
		}
		if h.setsockopt != nil {
			t.Fatalf("h.setsockopt = %v, want nil in observe-only mode", h.setsockopt)
		}
	})

	t.Run("warns and continues when attach is refused with EPERM", func(t *testing.T) {
		orig := agent.AgentInfoCustomizer
		agent.AgentInfoCustomizer = nil
		t.Cleanup(func() { agent.AgentInfoCustomizer = orig })

		h := newTestHooks(t)
		attach, _, _ := refusingAttach(ebpf.AttachCGroupSetsockopt)
		if err := h.attachSetsockopt("/sys/fs/cgroup", bpfObjects{}, attach); err != nil {
			t.Fatalf("attachSetsockopt must warn and continue on EPERM, got error: %v", err)
		}
		if h.setsockopt != nil {
			t.Fatalf("h.setsockopt = %v, want nil on refused attach", h.setsockopt)
		}
	})
}

func TestV6OnlyBypassLossesNilSafe(t *testing.T) {
	h := newTestHooks(t)
	if got := h.v6onlyBypassLosses(); len(got) != 0 {
		t.Fatalf("v6onlyBypassLosses with nil map = %+v, want empty", got)
	}
}
