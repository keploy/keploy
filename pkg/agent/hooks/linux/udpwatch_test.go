//go:build linux

package linux

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"go.keploy.io/server/v3/pkg/agent/hooks/structs"
	"go.uber.org/zap"
)

// Case 43: by default (matching v3.13.23 without KEPLOY_PROVEN), the UDP watch
// starts nothing and turns nothing on in the kernel: no programs attached, no
// FlagProvenUDP, no QUIC refusal, and no udp_reply capture loss.
func TestTheUDPWatchStaysOff(t *testing.T) {
	h := &Hooks{logger: zap.NewNop()}
	flags, err := h.startProvenUDP("/nonexistent-cgroup")
	if err != nil || flags != 0 {
		t.Fatalf("startProvenUDP = %#x, %v; want 0, nil", flags, err)
	}
	if flags&structs.FlagProvenUDP != 0 || h.udp != nil {
		t.Fatalf("UDP watch started unexpectedly: flags %#x, watch %v", flags, h.udp)
	}
	if got := h.udpLosses(); len(got) != 0 {
		t.Fatalf("UDP watch counted %+v while off", got)
	}
	if err := h.CaptureLossesErr(); err != nil {
		t.Fatalf("CaptureLossesErr = %v while off, want nil", err)
	}
}

// Case 43: unswitchedMaps (UDP and readiness watch maps) are shrunk to their
// minimum size at load (1 entry, or 1 page for ring buffers).
func TestTheUDPWatchsMapsCostNothing(t *testing.T) {
	spec, err := hookSpec()
	if err != nil {
		t.Fatal(err)
	}
	page := uint32(os.Getpagesize())
	for _, name := range unswitchedMaps {
		m, ok := spec.Maps[name]
		if !ok {
			t.Fatalf("the object has no %s map", name)
		}
		if m.Type == ebpf.RingBuf {
			if m.MaxEntries != page {
				t.Errorf("%s: MaxEntries = %d, want 1 page (%d)", name, m.MaxEntries, page)
			}
		} else if m.MaxEntries != 1 {
			t.Errorf("%s: MaxEntries = %d, want 1", name, m.MaxEntries)
		}
	}
}

// When enabled in a unit test, the watch needs the hooks' objects: with none
// loaded it fails, and turns nothing on.
func TestTheUDPWatchFailsWithoutItsObjectsUnderTheSwitch(t *testing.T) {
	orig := provenMonitorsEnabled
	provenMonitorsEnabled = true
	t.Cleanup(func() { provenMonitorsEnabled = orig })
	h := &Hooks{logger: zap.NewNop()}
	flags, err := h.startProvenUDP("/nonexistent-cgroup")
	if err == nil || flags != 0 || h.udp != nil {
		t.Fatalf("startProvenUDP with no objects under the switch = %#x, %v (watch %v); want 0 and an error", flags, err, h.udp)
	}
}

// A watch that cannot tell what it counted (an epoch it could not move on, a
// report it could not read) leaves the capture losses unknown, never 0.
func TestAUDPWatchFailureIsUnknownNeverZero(t *testing.T) {
	h := &Hooks{logger: zap.NewNop(), udp: &udpWatch{}}
	if err := h.CaptureLossesErr(); err != nil {
		t.Fatalf("a watch that has not failed: CaptureLossesErr = %v", err)
	}
	h.udp.fail(errors.New("a UDP reply report of 40 bytes"))
	if err := h.CaptureLossesErr(); err == nil || !strings.Contains(err.Error(), "40 bytes") {
		t.Fatalf("CaptureLossesErr = %v, want the watch's failure", err)
	}
}

// A report names what the kernel knows: the destination when it has one, a
// bound socket when it has none, and a datagram whose source it could not
// read.
func TestAUDPReportNamesWhatTheKernelKnows(t *testing.T) {
	w := &udpWatch{epoch: 2}
	to := udpDest{IPVersion: 4, IP4: 0x7f000001, Port: 9000}
	for _, c := range []struct {
		e    udpReplyEvent
		want string
	}{
		{udpReplyEvent{SrcPort: 9000, Dst: to, Epoch: 1}, "UDP to 127.0.0.1:9000 answered from port 9000"},
		{udpReplyEvent{SrcPort: 9000, Epoch: 1}, "UDP on a socket the application bound answered from port 9000"},
		{udpReplyEvent{Dst: to, Epoch: 1, Flags: udpSrcUnread}, "UDP to 127.0.0.1:9000 got a datagram from a source keploy could not read"},
		{udpReplyEvent{Epoch: 1, Flags: udpSrcUnread}, "UDP on a socket the application bound got a datagram from a source keploy could not read"},
	} {
		if got := w.handle(c.e); got != c.want {
			t.Errorf("handle(%+v) = %q, want %q", c.e, got, c.want)
		}
	}
	if l := w.losses.Snapshot(); len(l) != 1 || l[0].Count != 4 {
		t.Fatalf("losses %+v, want 4 udp_reply", l)
	}
}
