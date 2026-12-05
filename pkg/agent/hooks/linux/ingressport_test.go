//go:build linux

package linux

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/plaintcp"
)

// Where the hold cannot start (here the main object is not loaded; on a
// kernel without sk_lookup, the ingress object does not load), keploy says
// once, at WARN, the window it leaves: a call between the app's listen and
// keploy's forwarder is refused and not recorded. It then holds nothing, and
// the ingress manager falls back to the forwarder alone.
func TestAHoldThatCannotStartSaysTheWindowItLeaves(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	h := NewHooks(zap.New(core), &config.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.startIngressHold(ctx, t.TempDir())
	if h.IngressHeld() || h.IngressParkListener() != nil || h.IngressLookupCounts() != nil {
		t.Fatal("a hold that could not start reports one")
	}
	if _, ok := h.MovedPort(8080); ok {
		t.Fatal("MovedPort answered with nothing held")
	}
	h.RegisterIngressForwarder(8080, nil) // no-ops with nothing held
	h.UnregisterIngressForwarder(8080)
	warns := logs.FilterMessageSnippet("keploy cannot hold the application's port from its bind").All()
	if len(warns) != 1 {
		t.Fatalf("%d warnings, want one: %v", len(warns), logs.All())
	}
	w := warns[0]
	if !strings.Contains(w.Message, "refused") || !strings.Contains(w.Message, "not recorded") || !strings.Contains(w.Message, "Started ingress forwarding") {
		t.Fatalf("the warning does not say the window: %q", w.Message)
	}
	// Without the hold keploy moves the app's binds: its agent's outage
	// refuses the app's calls, not only the start's window.
	if !strings.Contains(w.Message, "While keploy's agent is down") || !strings.Contains(w.Message, "is refused") {
		t.Fatalf("the warning does not say that the agent's outage refuses the app's calls: %q", w.Message)
	}
	fields := w.ContextMap()
	if fields["next_step"] == nil || fields["kernel"] == nil || fields["error"] == nil {
		t.Fatalf("the warning lacks its kernel, error or next_step: %v", fields)
	}
}

// The bind hooks note what the app binds (structs.FlagIngressHold) only for
// a hold that is on, and leave its bind where it asked
// (structs.FlagIngressSteer) only for a hold that is on and steers: each set
// when it is, cleared when it is not, even if a downstream build's customizer
// set it, and no other bit is touched.
func TestTheHoldFlagIsSetOnlyForAHoldThatIsOn(t *testing.T) {
	others := structs.FlagKernelPortAlloc | structs.FlagClassifies
	both := structs.FlagIngressHold | structs.FlagIngressSteer
	if got := ingressHoldFlag(others, true, true); got != others|both {
		t.Fatalf("held, steering: flags %#x, want %#x", got, others|both)
	}
	if got := ingressHoldFlag(others|structs.FlagIngressSteer, true, false); got != others|structs.FlagIngressHold {
		t.Fatalf("held, not steering: flags %#x, want %#x", got, others|structs.FlagIngressHold)
	}
	for _, set := range []uint32{structs.FlagIngressHold, structs.FlagIngressSteer, both} {
		for _, steer := range []bool{false, true} {
			if got := ingressHoldFlag(others|set, false, steer); got != others {
				t.Fatalf("not held, %#x set, steer %v: flags %#x, want %#x", set, steer, got, others)
			}
		}
	}
	if structs.FlagIngressHold != 1<<5 {
		t.Fatalf("FlagIngressHold is %#x; KEPLOY_FLAG_INGRESS_HOLD is bit 5", structs.FlagIngressHold)
	}
	if structs.FlagIngressSteer != 1<<6 {
		t.Fatalf("FlagIngressSteer is %#x; KEPLOY_FLAG_INGRESS_STEER is bit 6", structs.FlagIngressSteer)
	}
}

// The ingress object reads the notes the main object's bind hooks write, so
// every map the two objects both declare is the main object's, handed to the
// ingress object in place of its own (ingressShared). A map left out would
// load as the ingress object's own empty copy: the lookup would find no note
// and hold nothing, silently. Each shared map is declared alike in both, or
// the replacement is refused at load.
func TestTheIngressObjectSharesEveryMapItHasWithTheMainObject(t *testing.T) {
	ing, err := loadIngress()
	if err != nil {
		t.Fatal(err)
	}
	main, err := loadBpf()
	if err != nil {
		t.Fatal(err)
	}
	var both []string
	for name := range ing.Maps {
		if _, ok := main.Maps[name]; ok {
			both = append(both, name)
		}
	}
	sort.Strings(both)
	want := append([]string(nil), ingressShared...)
	sort.Strings(want)
	if strings.Join(both, ",") != strings.Join(want, ",") {
		t.Fatalf("maps in both objects %v, ingressShared %v", both, want)
	}
	for _, name := range ingressShared {
		a, b := ing.Maps[name], main.Maps[name]
		if a.Type != b.Type || a.KeySize != b.KeySize || a.ValueSize != b.ValueSize || a.MaxEntries != b.MaxEntries || a.Flags != b.Flags {
			t.Errorf("%s: ingress object %v %d/%d/%d flags %#x, main object %v %d/%d/%d flags %#x", name,
				a.Type, a.KeySize, a.ValueSize, a.MaxEntries, a.Flags, b.Type, b.KeySize, b.ValueSize, b.MaxEntries, b.Flags)
		}
	}
}

// A hold whose main object lacks one of the shared maps does not start, and
// says which map it lacks; nothing of the ingress object is loaded first.
func TestAHoldWithoutOneOfTheMainObjectsMapsNamesIt(t *testing.T) {
	for _, missing := range ingressShared {
		t.Run(missing, func(t *testing.T) {
			h := NewHooks(zap.NewNop(), &config.Config{})
			// Not loaded in the kernel: the guard only checks that each is there.
			h.objects.AppPortInfo, h.objects.AppPortBinds = &ebpf.Map{}, &ebpf.Map{}
			h.objects.AppBindSocks, h.objects.PendingHolds = &ebpf.Map{}, &ebpf.Map{}
			switch missing {
			case "app_port_info":
				h.objects.AppPortInfo = nil
			case "app_port_binds":
				h.objects.AppPortBinds = nil
			case "app_bind_socks":
				h.objects.AppBindSocks = nil
			case "pending_holds":
				h.objects.PendingHolds = nil
			default:
				t.Fatalf("ingressShared names %s, which this test does not know", missing)
			}
			hold, err := h.loadIngressHold(t.TempDir())
			if hold != nil || err == nil || !strings.Contains(err.Error(), "the main object's "+missing+" is not loaded") {
				t.Fatalf("hold %v, err %v; want none, and an error naming %s", hold, err, missing)
			}
		})
	}
}

// The park listener goes into the sockmap by its socket: a map that is not
// there, or a listener that is not a TCP one, is refused before the map is
// touched.
func TestTheParkListenerGoesInOnlyAsATCPListenerIntoALoadedMap(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp.Close() }()
	if err := putListener(nil, 0, tcp); err == nil || !strings.Contains(err.Error(), "the map is not loaded") {
		t.Fatalf("no map: %v", err)
	}
	unix, err := net.Listen("unix", filepath.Join(testnet.SocketDir(t), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close() }()
	if err := putListener(&ebpf.Map{}, 0, unix); err == nil || !strings.Contains(err.Error(), "*net.UnixListener, not a *net.TCPListener") {
		t.Fatalf("a unix listener: %v", err)
	}
}

// Each shape of the app's bind takes the IPv6 calls its note says, as the
// lookup matches them (ingress_bound_here), so the manager checks IPv6 only
// where the hold takes IPv6 calls: none for an IPv4 socket or an IPv6 one on
// a v4-mapped address (the bind hooks note both as IPv4), :: for an IPv6
// socket on ::, dual-stack or IPV6_V6ONLY, and the address for one on ::1.
func TestEachBindShapeTakesTheIPv6ItsNoteSays(t *testing.T) {
	for _, c := range []struct {
		name string
		key  appBindKey
		want string
	}{
		{"0.0.0.0", appBindKey{Kind: appBindV4}, ""},
		{"::ffff:127.0.0.1", appBindKey{Kind: appBindV4, Addr: [16]byte{127, 0, 0, 1}}, ""},
		{":: without IPV6_V6ONLY", appBindKey{Kind: appBindV6Dual}, "::"},
		{":: with IPV6_V6ONLY", appBindKey{Kind: appBindV6}, "::"},
		{"::1", appBindKey{Kind: appBindV6, Addr: netip.IPv6Loopback().As16()}, "::1"},
		{"an unknown kind", appBindKey{Kind: 7}, ""},
	} {
		a, ok := ipv6Taken(c.key)
		got := ""
		if ok {
			got = a.String()
		}
		if got != c.want || ok != (c.want != "") {
			t.Errorf("a bind of %s: takes IPv6 %q (%v), want %q", c.name, got, ok, c.want)
		}
	}
}

// A hold that cannot read the notes says so, so the manager checks all of
// IPv6 rather than none; with no hold there is nothing to check.
func TestAHoldWithoutItsNotesSaysSo(t *testing.T) {
	h := NewHooks(zap.NewNop(), &config.Config{})
	if a, err := h.AppIPv6Binds(8080); a != nil || err != nil {
		t.Fatalf("no hold: %v, %v; want nothing", a, err)
	}
	h.ingress = &ingressHold{}
	if _, err := h.AppIPv6Binds(8080); err == nil {
		t.Fatal("a hold without its notes map read them")
	}
}

type fakeParkAddr struct {
	network string
	raw     string
}

func (a fakeParkAddr) Network() string { return a.network }
func (a fakeParkAddr) String() string  { return a.raw }

type fakeParkListener struct {
	addr   net.Addr
	closed bool
}

func (l *fakeParkListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l *fakeParkListener) Addr() net.Addr            { return l.addr }
func (l *fakeParkListener) Close() error {
	l.closed = true
	return nil
}

// openIngressPark must never return a listener on a reserved port, must hold
// colliding listeners open while requesting another socket so the kernel
// cannot hand back the same port, and must close every colliding listener
// before returning on both success and failure.
func TestOpenIngressParkAvoidsReservedPorts(t *testing.T) {
	t.Run("skips reserved control-plane port and holds it during retry", func(t *testing.T) {
		first := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 45995}}
		second := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 45996}}
		calls := 0
		ln, err := openIngressPark(func(_ context.Context, network, address string) (net.Listener, error) {
			if network != "tcp" || address != "[::]:0" {
				t.Fatalf("unexpected listen args (%q, %q)", network, address)
			}
			calls++
			if calls == 1 {
				return first, nil
			}
			if first.closed {
				t.Fatal("colliding listener was closed before the next bind; the kernel could hand the same port back")
			}
			return second, nil
		}, []uint16{45995})
		if err != nil {
			t.Fatalf("openIngressPark: %v", err)
		}
		if calls != 2 {
			t.Fatalf("listen calls = %d, want 2", calls)
		}
		if ln != second {
			t.Fatalf("returned listener = %v, want port 45996", ln.Addr())
		}
		if !first.closed {
			t.Fatal("colliding listener on 45995 was leaked open")
		}
		if second.closed {
			t.Fatal("returned listener on 45996 was closed")
		}
	})

	t.Run("skips multiple reserved ports including string-parsed addr", func(t *testing.T) {
		l1 := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 45995}}
		l2 := &fakeParkListener{addr: fakeParkAddr{network: "tcp", raw: "[::]:16789"}}
		l3 := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 26789}}
		l4 := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 50123}}
		seq := []*fakeParkListener{l1, l2, l3, l4}
		idx := 0
		ln, err := openIngressPark(func(context.Context, string, string) (net.Listener, error) {
			cur := seq[idx]
			for prev := 0; prev < idx; prev++ {
				if seq[prev].closed {
					t.Fatalf("colliding listener %d was closed before attempt %d", prev, idx+1)
				}
			}
			idx++
			return cur, nil
		}, []uint16{45995, 16789, 26789})
		if err != nil {
			t.Fatalf("openIngressPark: %v", err)
		}
		if ln != l4 {
			t.Fatalf("returned %v, want 50123", ln.Addr())
		}
		for i, cl := range []*fakeParkListener{l1, l2, l3} {
			if !cl.closed {
				t.Fatalf("colliding listener %d was not closed", i)
			}
		}
		if l4.closed {
			t.Fatal("returned listener was closed")
		}
	})

	t.Run("fails closed and releases held listeners when listen errors after collision", func(t *testing.T) {
		first := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 45995}}
		wantErr := errors.New("cannot assign requested address")
		calls := 0
		ln, err := openIngressPark(func(context.Context, string, string) (net.Listener, error) {
			calls++
			if calls == 1 {
				return first, nil
			}
			return nil, wantErr
		}, []uint16{45995})
		if !errors.Is(err, wantErr) || ln != nil {
			t.Fatalf("got (%v, %v), want (nil, %v)", ln, err, wantErr)
		}
		if !first.closed {
			t.Fatal("colliding listener was leaked after listen error")
		}
	})

	t.Run("fails closed and releases held listeners when every attempt collides", func(t *testing.T) {
		var made []*fakeParkListener
		ln, err := openIngressPark(func(context.Context, string, string) (net.Listener, error) {
			fl := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 45995}}
			made = append(made, fl)
			return fl, nil
		}, []uint16{45995})
		if err == nil || ln != nil {
			t.Fatalf("got (%v, %v), want error", ln, err)
		}
		if len(made) != 2 {
			t.Fatalf("attempts = %d, want 2 (len(reserved)+1)", len(made))
		}
		for i, fl := range made {
			if !fl.closed {
				t.Fatalf("held listener %d was leaked on exhaustion", i)
			}
		}
	})

	t.Run("no collision and empty or zero reserved calls listen once", func(t *testing.T) {
		for _, reserved := range [][]uint16{nil, {}, {0}, {45995}} {
			okLn := &fakeParkListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 51000}}
			calls := 0
			ln, err := openIngressPark(func(context.Context, string, string) (net.Listener, error) {
				calls++
				return okLn, nil
			}, reserved)
			if err != nil || ln != okLn || calls != 1 || okLn.closed {
				t.Fatalf("reserved=%v: got (%v, %v, calls=%d, closed=%v)", reserved, ln, err, calls, okLn.closed)
			}
		}
	})
}

func TestIngressParkListenerPort(t *testing.T) {
	if p := ingressParkListenerPort(nil); p != 0 {
		t.Fatalf("nil listener = %d, want 0", p)
	}
	if p := ingressParkListenerPort(&fakeParkListener{}); p != 0 {
		t.Fatalf("nil addr = %d, want 0", p)
	}
	if p := ingressParkListenerPort(&fakeParkListener{addr: &net.TCPAddr{Port: 0}}); p != 0 {
		t.Fatalf("port 0 = %d, want 0", p)
	}
	if p := ingressParkListenerPort(&fakeParkListener{addr: &net.TCPAddr{Port: 70000}}); p != 0 {
		t.Fatalf("port 70000 = %d, want 0", p)
	}
	if p := ingressParkListenerPort(&fakeParkListener{addr: fakeParkAddr{raw: "not-host-port"}}); p != 0 {
		t.Fatalf("bad addr = %d, want 0", p)
	}
	if p := ingressParkListenerPort(&fakeParkListener{addr: fakeParkAddr{raw: "[::]:45995"}}); p != 45995 {
		t.Fatalf("string addr = %d, want 45995", p)
	}
}

func TestIngressParkReservedPorts(t *testing.T) {
	cfg := &config.Config{
		Port:              45995,
		ProxyPort:         16789,
		DNSPort:           26789,
		IncomingProxyPort: 36789,
	}
	cfg.Agent.AgentPort = 45995
	cfg.Agent.ProxyPort = 16790
	cfg.Agent.DnsPort = 26790
	cfg.Agent.IncomingProxyPort = 36790

	h := NewHooks(zap.NewNop(), cfg)
	opts := agent.HookCfg{
		Port: 17000,
		Rules: []models.BypassRule{
			{Port: 5432},
			{Port: 0},
			{Port: 70000},
		},
	}
	setupOpts := config.Agent{
		SetupOptions: models.SetupOptions{
			AgentPort:         45996,
			ProxyPort:         16791,
			DnsPort:           26791,
			IncomingProxyPort: 36791,
			PassThroughPorts:  []uint{6379, 5432},
			AppPorts:          []string{"8080", " 0.0.0.0:9090 ", "[::]:9443", "", "0", "99999", "notaport"},
		},
	}

	got := h.ingressParkReservedPorts(opts, setupOpts)
	want := []uint16{5432, 6379, 8080, 9090, 9443, 16789, 16790, 16791, 17000, 26789, 26790, 26791, 36789, 36790, 36791, 45995, 45996}
	if !slices.Equal(got, want) {
		t.Fatalf("ingressParkReservedPorts = %v, want %v", got, want)
	}

	// Nil h.conf and empty opts must not panic and must return nil.
	empty := &Hooks{}
	if gotEmpty := empty.ingressParkReservedPorts(agent.HookCfg{}, config.Agent{}); gotEmpty != nil {
		t.Fatalf("empty reserved ports = %v, want nil", gotEmpty)
	}
}

func TestOpenIngressParkRealSocketAvoidsReserved(t *testing.T) {
	reserved := []uint16{45995, 16789, 26789}
	ln, err := openIngressPark(plaintcp.Listen, reserved)
	if err != nil {
		t.Fatalf("openIngressPark: %v", err)
	}
	defer func() { _ = ln.Close() }()
	port := ingressParkListenerPort(ln)
	if port == 0 {
		t.Fatalf("real park listener bound port 0 (%v)", ln.Addr())
	}
	if slices.Contains(reserved, port) {
		t.Fatalf("real park listener claimed reserved port %d", port)
	}
}
