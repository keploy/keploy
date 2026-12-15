//go:build linux

package linux

import (
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.uber.org/zap"
)

// TestAttachDNSHooks_ObserveOnlySkipsAllDNSHooks verifies that in observe-only
// mode (AgentInfoCustomizer setting FlagObserveOnly -> agent.IsObserveOnly())
// none of the five DNS redirect/credit cgroup hooks (udp4Sendmsg, udp4Recvmsg,
// udp6Sendmsg, udp6Recvmsg, dnsEgress) are attached, while normal mode (nil or
// non-observe-only customizer) attaches all five.
func TestAttachDNSHooks_ObserveOnlySkipsAllDNSHooks(t *testing.T) {
	t.Run("observe_only_attaches_none", func(t *testing.T) {
		prev := agent.AgentInfoCustomizer
		t.Cleanup(func() { agent.AgentInfoCustomizer = prev })
		agent.AgentInfoCustomizer = func(info *structs.AgentInfo) {
			info.Flags |= structs.FlagObserveOnly
		}

		h := NewHooks(zap.NewNop(), &config.Config{})
		var attached []ebpf.AttachType
		attach := func(opts link.CgroupOptions) (link.Link, error) {
			attached = append(attached, opts.Attach)
			return &fakeLink{}, nil
		}
		if err := h.attachDNSHooks("/sys/fs/cgroup", bpfObjects{}, attach); err != nil {
			t.Fatalf("attachDNSHooks(observe-only): %v", err)
		}
		if len(attached) != 0 {
			t.Fatalf("observe-only attached %v, want none", attached)
		}
		if h.udp4Sendmsg != nil || h.udp4Recvmsg != nil || h.udp6Sendmsg != nil || h.udp6Recvmsg != nil || h.dnsEgress != nil {
			t.Fatalf("expected all DNS links nil in observe-only mode")
		}
	})

	t.Run("normal_mode_attaches_all_five", func(t *testing.T) {
		prev := agent.AgentInfoCustomizer
		t.Cleanup(func() { agent.AgentInfoCustomizer = prev })
		agent.AgentInfoCustomizer = nil

		h := NewHooks(zap.NewNop(), &config.Config{})
		var attached []ebpf.AttachType
		attach := func(opts link.CgroupOptions) (link.Link, error) {
			attached = append(attached, opts.Attach)
			return &fakeLink{}, nil
		}
		if err := h.attachDNSHooks("/sys/fs/cgroup", bpfObjects{}, attach); err != nil {
			t.Fatalf("attachDNSHooks(normal): %v", err)
		}
		want := []ebpf.AttachType{
			ebpf.AttachCGroupUDP4Sendmsg,
			ebpf.AttachCGroupUDP4Recvmsg,
			ebpf.AttachCGroupUDP6Sendmsg,
			ebpf.AttachCGroupUDP6Recvmsg,
			ebpf.AttachCGroupInetEgress,
		}
		if len(attached) != len(want) {
			t.Fatalf("attached %v, want %v", attached, want)
		}
		for i := range want {
			if attached[i] != want[i] {
				t.Fatalf("attached[%d]=%v, want %v", i, attached[i], want[i])
			}
		}
		if h.udp4Sendmsg == nil || h.udp4Recvmsg == nil || h.udp6Sendmsg == nil || h.udp6Recvmsg == nil || h.dnsEgress == nil {
			t.Fatalf("expected all 5 DNS links populated in normal mode")
		}
	})
}

// TestSendFinalAgentInfo_ObserveOnlyDisablesDNSPort verifies that when
// AgentInfoCustomizer sets FlagObserveOnly, sendFinalAgentInfo forces
// AgentInfo.DNSPort = -1 before writing to the BPF agent registration map so
// BPF DNS hooks never redirect port-53 traffic in observe-only mode.
func TestSendFinalAgentInfo_ObserveOnlyDisablesDNSPort(t *testing.T) {
	prev := agent.AgentInfoCustomizer
	t.Cleanup(func() { agent.AgentInfoCustomizer = prev })

	agent.AgentInfoCustomizer = func(info *structs.AgentInfo) {
		info.Flags |= structs.FlagObserveOnly
	}

	h := NewHooks(zap.NewNop(), &config.Config{})
	var gotStart, gotSent structs.AgentInfo
	err := h.sendFinalAgentInfo(
		structs.AgentInfo{KeployAgentNsPid: 42, DNSPort: 26789},
		func(info *structs.AgentInfo) error {
			gotStart = *info
			return nil
		},
		func(info structs.AgentInfo) error {
			gotSent = info
			return nil
		},
	)
	if err != nil {
		t.Fatalf("sendFinalAgentInfo: %v", err)
	}
	if gotStart.DNSPort != -1 {
		t.Errorf("start callback saw DNSPort=%d, want -1 in observe-only mode", gotStart.DNSPort)
	}
	if gotSent.DNSPort != -1 {
		t.Errorf("sent AgentInfo.DNSPort=%d, want -1 in observe-only mode", gotSent.DNSPort)
	}
	if gotSent.Flags&structs.FlagObserveOnly == 0 {
		t.Errorf("sent AgentInfo.Flags=%#x missing FlagObserveOnly", gotSent.Flags)
	}
}
