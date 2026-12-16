//go:build linux

package linux

import (
	"encoding/binary"
	"net"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/utils/bindaddr"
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
