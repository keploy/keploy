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

	t.Run("NewHooks before Load binds IPv4 loopback proxy only never loopback ::1", func(t *testing.T) {
		h := NewHooks(zap.NewNop(), &config.Config{})
		if got := h.ProxyIPv6(); got != "" {
			t.Fatalf("NewHooks().ProxyIPv6() = %q, want empty (loopback ::1 is not a native pod IPv6 target)", got)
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
		// Even if proxyIP6 explicitly holds ::1, ProxyIPv6 must still treat
		// loopback as non-native so RedirectTargets does not add a ::1 proxy listener.
		hLoop := &Hooks{proxyIP4: "127.0.0.1", proxyIP6: [4]uint32{0, 0, 0, 1}}
		if got := hLoop.ProxyIPv6(); got != "" {
			t.Fatalf("Hooks{proxyIP6: ::1}.ProxyIPv6() = %q, want empty", got)
		}
		if got := hLoop.RedirectTargets(); !reflect.DeepEqual(got.Proxy, wantProxy) {
			t.Fatalf("Hooks{proxyIP6: ::1}.RedirectTargets().Proxy = %v, want %v", got.Proxy, wantProxy)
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
	origContainerAddress := containerAddress
	t.Cleanup(func() { containerAddress = origContainerAddress })
	containerAddress = func() (net.IP, error) {
		return net.ParseIP("172.17.0.2"), nil
	}

	loIP4, err := IPv4ToUint32("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	bridgeIP4, err := IPv4ToUint32("172.17.0.2")
	if err != nil {
		t.Fatal(err)
	}

	h := NewHooks(zap.NewNop(), &config.Config{})

	t.Run("docker bridge uses container IP", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "")
		info, err := h.GetProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789},
		}, agent.HookCfg{})
		if err != nil {
			t.Fatalf("GetProxyInfo: %v", err)
		}
		if info.IP4 != bridgeIP4 {
			t.Fatalf("IP4 = %#x, want container IP %#x", info.IP4, bridgeIP4)
		}
	})

	t.Run("hostNetwork sidecar uses loopback 127.0.0.1", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "1")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "")
		info, err := h.GetProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789},
		}, agent.HookCfg{})
		if err != nil {
			t.Fatalf("GetProxyInfo: %v", err)
		}
		if info.IP4 != loIP4 {
			t.Fatalf("IP4 = %#x, want loopback %#x for hostNetwork sidecar", info.IP4, loIP4)
		}
	})

	t.Run("DaemonSet with hostNetwork keeps node/container IP for cross-netns pods", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "1")
		t.Setenv("KEPLOY_DAEMONSET_ENABLED", "true")
		info, err := h.GetProxyInfo(context.Background(), config.Agent{
			SetupOptions: models.SetupOptions{IsDocker: true, ProxyPort: 16789},
		}, agent.HookCfg{})
		if err != nil {
			t.Fatalf("GetProxyInfo: %v", err)
		}
		if info.IP4 != bridgeIP4 {
			t.Fatalf("IP4 = %#x, want container/node IP %#x for DaemonSet (never pod-local 127.0.0.1)", info.IP4, bridgeIP4)
		}
	})
}
