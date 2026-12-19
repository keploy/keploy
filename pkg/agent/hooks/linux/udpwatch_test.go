//go:build linux

package linux

import (
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// Under the switch the watch needs the hooks' objects: with none loaded it
// fails, and turns nothing on.
func TestTheUDPWatchFailsWithoutItsObjectsUnderTheSwitch(t *testing.T) {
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
