//go:build linux

package linux

import (
	"encoding/binary"
	"testing"

	"github.com/cilium/ebpf"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
)

// The proxy moved off a taken port (proxy.SetPortMover): the hooks that
// loaded redirect to the port they were given until they are told the new
// one, and are told by sending the kernel the agent info Load sent again,
// with only the proxy's and its DNS server's ports changed. Hooks that sent
// none (not loaded, or Load's send failed) say so and send nothing. As root: the agent info is a
// kernel map's.
func TestTheLoadedHooksAreToldTheProxysMovedPorts(t *testing.T) {
	m, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Array, KeySize: 4, ValueSize: uint32(binary.Size(structs.AgentInfo{})), MaxEntries: 1})
	if err != nil {
		t.Skipf("no kernel map for the agent info (needs root): %v", err)
	}
	defer func() { _ = m.Close() }()
	h := &Hooks{logger: zap.NewNop(), agentRegistrationMap: m}
	if err := h.SetProxyPorts(40001, 40002); err == nil {
		t.Fatal("hooks that sent no agent info took the proxy's ports")
	}
	var got structs.AgentInfo
	if err := m.Lookup(uint32(0), &got); err != nil {
		t.Fatal(err)
	}
	if got != (structs.AgentInfo{}) {
		t.Fatalf("hooks that sent no agent info sent the kernel %+v", got)
	}

	// A Load whose send failed sent the kernel nothing: no hooks to tell.
	wrong, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Array, KeySize: 4, ValueSize: uint32(binary.Size(structs.AgentInfo{})) + 8, MaxEntries: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wrong.Close() }()
	h.agentRegistrationMap = wrong
	if err := h.SendAgentInfo(structs.AgentInfo{DNSPort: 26789}); err == nil {
		t.Fatal("a send to a map of another value size succeeded")
	}
	h.agentRegistrationMap = m
	if err := h.SetProxyPorts(40001, 40002); err == nil {
		t.Fatal("hooks whose Load failed to send took the proxy's ports")
	}

	loaded := structs.AgentInfo{KeployAgentNsPid: 7, DNSPort: 26789, IsDocker: 1, Flags: structs.FlagProvenUDP, RecordingStartTime: 99,
		Proxy: structs.ProxyInfo{IP4: 0x7f000001, IP6: [4]uint32{0, 0, 0, 1}, Port: 16789}}
	if err := h.SendAgentInfo(loaded); err != nil {
		t.Fatal(err)
	}
	if err := h.SetProxyPorts(40001, 40002); err != nil {
		t.Fatalf("the loaded hooks: %v", err)
	}
	want := loaded
	want.Proxy.Port, want.DNSPort = 40001, 40002
	if err := m.Lookup(uint32(0), &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("the kernel holds %+v, want %+v: the moved ports, the rest as Load sent it", got, want)
	}

	// Under FlagObserveOnly, SetProxyPorts must keep DNSPort disabled (-1).
	obs := loaded
	obs.Flags |= structs.FlagObserveOnly
	obs.DNSPort = -1
	if err := h.SendAgentInfo(obs); err != nil {
		t.Fatal(err)
	}
	if err := h.SetProxyPorts(40003, 40004); err != nil {
		t.Fatalf("SetProxyPorts (observe-only): %v", err)
	}
	wantObs := obs
	wantObs.Proxy.Port = 40003
	wantObs.DNSPort = -1
	if err := m.Lookup(uint32(0), &got); err != nil {
		t.Fatal(err)
	}
	if got != wantObs {
		t.Fatalf("observe-only SetProxyPorts sent %+v, want %+v", got, wantObs)
	}
}

// SetProxyOptionalV6 publishes an optional native IPv6 address (::1 on
// non-Docker hosts, or a dual-stack container's native IPv6 address) into
// keploy_agent_registration_map ONLY once the proxy confirms it actually bound,
// keeping the IPv4-mapped fallback if IPv6 could not bind.
func TestSetProxyOptionalV6PublishesNativeIPv6OnlyWhenBound(t *testing.T) {
	m, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Array, KeySize: 4, ValueSize: uint32(binary.Size(structs.AgentInfo{})), MaxEntries: 1})
	if err != nil {
		t.Skipf("no kernel map for the agent info (needs root): %v", err)
	}
	defer func() { _ = m.Close() }()

	mapped, err := ToIPv4MappedIPv6("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	nativeLoop6 := [4]uint32{0, 0, 0, 1}

	h := &Hooks{
		logger:               zap.NewNop(),
		agentRegistrationMap: m,
		hasOptionalV6:        true,
		optionalNativeV6:     nativeLoop6,
		fallbackMappedV6:     mapped,
		proxyIP4:             "127.0.0.1",
		proxyIP6:             mapped,
	}
	initial := structs.AgentInfo{
		KeployAgentNsPid: 7,
		DNSPort:          26789,
		Proxy:            structs.ProxyInfo{IP4: 0x7f000001, IP6: mapped, Port: 16789},
	}
	if err := h.SendAgentInfo(initial); err != nil {
		t.Fatal(err)
	}

	// [::1] actually bound -> kernel receives native ::1 and subsequent SetProxyPorts preserves it.
	if err := h.SetProxyOptionalV6(true); err != nil {
		t.Fatalf("SetProxyOptionalV6(true): %v", err)
	}
	var got structs.AgentInfo
	if err := m.Lookup(uint32(0), &got); err != nil {
		t.Fatal(err)
	}
	if got.Proxy.IP6 != nativeLoop6 {
		t.Fatalf("kernel Proxy.IP6 after bound=true = %#x, want native ::1 %#x", got.Proxy.IP6, nativeLoop6)
	}
	if err := h.SetProxyPorts(17777, 27777); err != nil {
		t.Fatalf("SetProxyPorts after bound=true: %v", err)
	}
	if err := m.Lookup(uint32(0), &got); err != nil {
		t.Fatal(err)
	}
	if got.Proxy.IP6 != nativeLoop6 || got.Proxy.Port != 17777 {
		t.Fatalf("kernel Proxy after SetProxyPorts = %+v, want IP6=%#x Port=17777", got.Proxy, nativeLoop6)
	}

	// [::1] unavailable -> kernel stays on ::ffff:127.0.0.1 (never publishes dead ::1).
	h2 := &Hooks{
		logger:               zap.NewNop(),
		agentRegistrationMap: m,
		hasOptionalV6:        true,
		optionalNativeV6:     nativeLoop6,
		fallbackMappedV6:     mapped,
		proxyIP4:             "127.0.0.1",
		proxyIP6:             mapped,
	}
	if err := h2.SendAgentInfo(initial); err != nil {
		t.Fatal(err)
	}
	if err := h2.SetProxyOptionalV6(false); err != nil {
		t.Fatalf("SetProxyOptionalV6(false): %v", err)
	}
	if err := m.Lookup(uint32(0), &got); err != nil {
		t.Fatal(err)
	}
	if got.Proxy.IP6 != mapped {
		t.Fatalf("kernel Proxy.IP6 after bound=false = %#x, want fallback %#x", got.Proxy.IP6, mapped)
	}
}
