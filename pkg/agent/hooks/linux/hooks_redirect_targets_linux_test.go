//go:build linux

package linux

import (
	"context"
	"encoding/binary"
	"net"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.uber.org/zap"
)

func TestHooksRedirectTargets(t *testing.T) {
	lo4 := bindaddr.Loopback4()
	lo6 := bindaddr.Loopback6()
	bridgeIP, err := bindaddr.ParseSpecific("172.17.0.2")
	if err != nil {
		t.Fatal(err)
	}
	nativeV6, err := bindaddr.ParseSpecific("fd00::2")
	if err != nil {
		t.Fatal(err)
	}
	var v6Words [4]uint32
	v6Bytes := net.ParseIP("fd00::2").To16()
	for i := 0; i < 4; i++ {
		v6Words[i] = binary.BigEndian.Uint32(v6Bytes[i*4:])
	}

	t.Run("native loopback defaults", func(t *testing.T) {
		h := &Hooks{}
		got := h.RedirectTargets()
		wantProxy := []bindaddr.SpecificAddr{lo4}
		wantDNS := []bindaddr.SpecificAddr{lo4, lo6}
		if !reflect.DeepEqual(got.Proxy, wantProxy) {
			t.Fatalf("Proxy = %v, want %v", got.Proxy, wantProxy)
		}
		if !reflect.DeepEqual(got.DNS, wantDNS) {
			t.Fatalf("DNS = %v, want %v", got.DNS, wantDNS)
		}
		if !got.OptionalV6 {
			t.Fatalf("OptionalV6 = false, want true")
		}
	})

	t.Run("NewHooks before Load binds IPv4 loopback proxy only; native ::1 enables optional ::1 proxy listener", func(t *testing.T) {
		h := NewHooks(zap.NewNop(), &config.Config{})
		if got := h.ProxyIPv6(); got != "" {
			t.Fatalf("NewHooks().ProxyIPv6() = %q, want empty before resolveProxyInfo", got)
		}
		got := h.RedirectTargets()
		wantProxy := []bindaddr.SpecificAddr{lo4}
		wantDNS := []bindaddr.SpecificAddr{lo4, lo6}
		if !reflect.DeepEqual(got.Proxy, wantProxy) {
			t.Fatalf("Proxy = %v, want %v", got.Proxy, wantProxy)
		}
		if !reflect.DeepEqual(got.DNS, wantDNS) {
			t.Fatalf("DNS = %v, want %v", got.DNS, wantDNS)
		}
		if !got.OptionalV6 {
			t.Fatalf("OptionalV6 = false, want true")
		}
		// Once SetProxyLoopbackV6(true) publishes native ::1, ProxyIPv6 returns "::1" and
		// RedirectTargets adds ::1 to Proxy with OptionalV6=true so IPv6-disabled
		// hosts still tolerate ::1 bind unavailability.
		hLoop := &Hooks{proxyIP4: "127.0.0.1", proxyIP6: [4]uint32{0, 0, 0, 1}}
		if got := hLoop.ProxyIPv6(); got != "::1" {
			t.Fatalf("Hooks{proxyIP6: ::1}.ProxyIPv6() = %q, want \"::1\"", got)
		}
		gotLoop := hLoop.RedirectTargets()
		wantLoopProxy := []bindaddr.SpecificAddr{lo4, lo6}
		if !reflect.DeepEqual(gotLoop.Proxy, wantLoopProxy) {
			t.Fatalf("Hooks{proxyIP6: ::1}.RedirectTargets().Proxy = %v, want %v", gotLoop.Proxy, wantLoopProxy)
		}
		if !gotLoop.OptionalV6 {
			t.Fatalf("Hooks{proxyIP6: ::1}.RedirectTargets().OptionalV6 = false, want true")
		}
	})

	t.Run("docker bridge includes loopback and container IPv4", func(t *testing.T) {
		h := &Hooks{proxyIP4: "172.17.0.2"}
		got := h.RedirectTargets()
		wantProxy := []bindaddr.SpecificAddr{lo4, bridgeIP}
		wantDNS := []bindaddr.SpecificAddr{bridgeIP, lo6}
		if !reflect.DeepEqual(got.Proxy, wantProxy) {
			t.Fatalf("Proxy = %v, want %v", got.Proxy, wantProxy)
		}
		if !reflect.DeepEqual(got.DNS, wantDNS) {
			t.Fatalf("DNS = %v, want %v", got.DNS, wantDNS)
		}
		if !got.OptionalV6 {
			t.Fatalf("OptionalV6 = false, want true")
		}
	})

	t.Run("docker bridge with native IPv6 requires IPv6", func(t *testing.T) {
		h := &Hooks{proxyIP4: "172.17.0.2", proxyIP6: v6Words}
		got := h.RedirectTargets()
		wantProxy := []bindaddr.SpecificAddr{lo4, bridgeIP, nativeV6}
		wantDNS := []bindaddr.SpecificAddr{bridgeIP, nativeV6}
		if !reflect.DeepEqual(got.Proxy, wantProxy) {
			t.Fatalf("Proxy = %v, want %v", got.Proxy, wantProxy)
		}
		if !reflect.DeepEqual(got.DNS, wantDNS) {
			t.Fatalf("DNS = %v, want %v", got.DNS, wantDNS)
		}
		if got.OptionalV6 {
			t.Fatalf("OptionalV6 = true, want false for native IPv6")
		}
	})
}

func TestGetProxyInfoHostNetworkAndDaemonSet(t *testing.T) {
	origContainerAddresses := containerAddresses
	t.Cleanup(func() { containerAddresses = origContainerAddresses })
	containerAddresses = func() (net.IP, net.IP, error) {
		return net.ParseIP("172.17.0.2"), net.ParseIP("fd00::2"), nil
	}

	loIP4, err := IPv4ToUint32("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	bridgeIP4, err := IPv4ToUint32("172.17.0.2")
	if err != nil {
		t.Fatal(err)
	}
	loMapped6, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	bridgeMapped6, err := ToIPv4MappedIPv6("172.17.0.2")
	if err != nil {
		t.Fatal(err)
	}
	nativeBridge6 := nativeIPv6Words(net.ParseIP("fd00::2"))

	h := NewHooks(zap.NewNop(), &config.Config{})

	t.Run("dual-stack docker container uses container IPv4 and native container IPv6", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "")
		info, err := h.resolveProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789, EnableIPv6Redirect: true},
		}, agent.HookCfg{IsDocker: true})
		if err != nil {
			t.Fatalf("resolveProxyInfo: %v", err)
		}
		if info.IP4 != bridgeIP4 {
			t.Fatalf("IP4 = %#x, want container IP %#x", info.IP4, bridgeIP4)
		}
		if info.IP6 != nativeBridge6 {
			t.Fatalf("IP6 = %#x, want native container IPv6 %#x", info.IP6, nativeBridge6)
		}
		if h.wantLoopbackV6 {
			t.Fatal("wantLoopbackV6 = true in Docker mode, want false")
		}
	})

	t.Run("hostNetwork sidecar stays on 127.0.0.1 and v4-mapped ::ffff:127.0.0.1", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "1")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "")
		info, err := h.resolveProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789, EnableIPv6Redirect: true},
		}, agent.HookCfg{IsDocker: true})
		if err != nil {
			t.Fatalf("resolveProxyInfo: %v", err)
		}
		if info.IP4 != loIP4 {
			t.Fatalf("IP4 = %#x, want loopback %#x for hostNetwork sidecar", info.IP4, loIP4)
		}
		if info.IP6 != loMapped6 {
			t.Fatalf("IP6 = %#x, want v4-mapped loopback %#x for hostNetwork sidecar", info.IP6, loMapped6)
		}
		if h.wantLoopbackV6 {
			t.Fatal("wantLoopbackV6 = true for hostNetwork sidecar, want false")
		}
	})

	t.Run("DaemonSet with hostNetwork keeps IPv4-mapped node IP even when node has global IPv6", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "1")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "true")
		info, err := h.resolveProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789, EnableIPv6Redirect: true},
		}, agent.HookCfg{IsDocker: true})
		if err != nil {
			t.Fatalf("resolveProxyInfo: %v", err)
		}
		if info.IP4 != bridgeIP4 {
			t.Fatalf("IP4 = %#x, want container/node IP %#x for DaemonSet (never pod-local 127.0.0.1)", info.IP4, bridgeIP4)
		}
		if info.IP6 != bridgeMapped6 {
			t.Fatalf("IP6 = %#x, want v4-mapped %#x for DaemonSet (must not switch to node global IPv6)", info.IP6, bridgeMapped6)
		}
		if h.wantLoopbackV6 {
			t.Fatal("wantLoopbackV6 = true for DaemonSet, want false")
		}
	})

	t.Run("non-Docker host requests optional ::1 listener and promotes IPv6 only when bound", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "")
		hn := NewHooks(zap.NewNop(), &config.Config{})
		info, err := hn.resolveProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: false, ProxyPort: 16789, EnableIPv6Redirect: true},
		}, agent.HookCfg{IsDocker: false})
		if err != nil {
			t.Fatalf("resolveProxyInfo: %v", err)
		}
		if info.IP6 != loMapped6 {
			t.Fatalf("initial IP6 = %#x, want safe v4-mapped fallback %#x before ::1 binds", info.IP6, loMapped6)
		}
		rt := hn.RedirectTargets()
		wantProxy := []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
		if !reflect.DeepEqual(rt.Proxy, wantProxy) || !rt.OptionalV6 {
			t.Fatalf("RedirectTargets() = %+v, want Proxy=%v OptionalV6=true", rt, wantProxy)
		}
		if err := hn.SetProxyLoopbackV6(false); err != nil {
			t.Fatalf("SetProxyLoopbackV6(false): %v", err)
		}
		if got := hn.ProxyIPv6(); got != "" {
			t.Fatalf("ProxyIPv6() after unbound ::1 = %q, want empty", got)
		}
		rtAfter := hn.RedirectTargets()
		if !reflect.DeepEqual(rtAfter.Proxy, []bindaddr.SpecificAddr{bindaddr.Loopback4()}) {
			t.Fatalf("RedirectTargets().Proxy after unbound ::1 = %v, want [127.0.0.1]", rtAfter.Proxy)
		}
	})
}
