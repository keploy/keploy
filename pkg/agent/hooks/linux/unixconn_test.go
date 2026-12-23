//go:build linux

package linux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/unix"

	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent/bpfsafety"
	"go.keploy.io/server/v3/pkg/models"
)

func unixEvent(kind uint32, p string, ino uint64) unixConnectEvent {
	e := unixConnectEvent{Kind: kind, PeerIno: ino}
	b := []byte(p)
	if len(p) > 0 && p[0] == '@' {
		b = append([]byte{0}, p[1:]...)
	}
	copy(e.Path[:], b)
	e.PathLen = uint32(len(b))
	return e
}

// The allow-list (decision 20): name services, syslog and journald, D-Bus,
// X11 and Wayland; nothing else. Not the Docker daemon: an application that
// drives Docker has a real dependency there.
func TestUnixAllowlist(t *testing.T) {
	for _, p := range []string{
		"/var/run/nscd/socket", "/run/nscd/socket", "/var/lib/sss/pipes/nss",
		"/run/systemd/resolve/io.systemd.Resolve", "/run/systemd/resolve/io.systemd.Resolve.Monitor",
		"/run/systemd/userdb/io.systemd.Home", "/run/avahi-daemon/socket",
		"/dev/log", "/run/systemd/journal/socket", "/run/systemd/journal/stdout",
		"/run/dbus/system_bus_socket", "/run/user/1000/bus", "@/tmp/dbus-AbCdEf",
		"/tmp/.X11-unix/X0", "@/tmp/.X11-unix/X1", "/run/user/1000/wayland-0",
	} {
		if !unixAllowed(p) {
			t.Errorf("%s is not allowed, want it allowed", p)
		}
	}
	for _, p := range []string{
		"/var/run/postgresql/.s.PGSQL.5432", "/var/run/mysqld/mysqld.sock", "/tmp/redis.sock",
		"@keploy-test", "/run/user/1000/bus/x", "", "/var/run/docker.sock.bak",
		"/var/run/docker.sock", "/run/docker.sock", "/run/user/1000/docker.sock",
	} {
		if unixAllowed(p) {
			t.Errorf("%q is allowed, want it reported", p)
		}
	}
}

// A report is counted unless allowlisted, or a datagram peer a member holds;
// an abstract name reads as "@name"; the lost reports add to the count.
func TestUnixConnectJudge(t *testing.T) {
	u := &unixConn{known: map[uint64]bool{}}
	none := func(uint32) bool { return false }
	if u.judge(unixEvent(1, "/run/systemd/journal/socket", 0), none) {
		t.Fatal("an allowlisted socket was counted")
	}
	if !u.judge(unixEvent(1, "/var/run/postgresql/.s.PGSQL.5432", 0), none) {
		t.Fatal("libpq's socket was not counted")
	}
	if !u.judge(unixEvent(1, "@abstract-dep", 0), none) {
		t.Fatal("an abstract name was not counted")
	}

	// A datagram peer this process holds: owned by a member when this process
	// is one, not otherwise.
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	self := uint32(os.Getpid())
	isSelf := func(tgid uint32) bool { return tgid == self }
	if u.judge(unixEvent(unixConnectDgram, "/tmp/app.dgram", st.Ino), isSelf) {
		t.Fatalf("a datagram socket a member (pid %d) holds was counted", self)
	}
	u2 := &unixConn{known: map[uint64]bool{}}
	if !u2.judge(unixEvent(unixConnectDgram, "/tmp/other.dgram", st.Ino), none) {
		t.Fatal("a datagram socket no member holds was not counted")
	}

	got := u.snapshot()
	if len(got) != 1 || got[0].Kind != models.CaptureLossUnixSocket || got[0].Count != 2 || got[0].What != "@abstract-dep" {
		t.Fatalf("snapshot %+v, want 2 unix_socket losses, the latest @abstract-dep", got)
	}
}

// Case 43: by default (matching v3.13.23 without KEPLOY_PROVEN), the AF_UNIX
// report never loads, attaches, or warns, so Unix sockets do not mark tests
// NOT JUDGED and no unixconn BTF/fexit memory is spent.
func TestTheUnixReportStaysUnloaded(t *testing.T) {
	was := loadUnixConnFn
	called := false
	loadUnixConnFn = func(*zap.Logger, *bpfObjects) (*unixConn, error) {
		called = true
		return nil, errors.New("should not be called")
	}
	t.Cleanup(func() { loadUnixConnFn = was })
	h := &Hooks{logger: zap.NewNop()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.startUnixConn(ctx)
	if called || h.unix != nil {
		t.Fatalf("unixconn started unexpectedly: called=%v unix=%+v", called, h.unix)
	}
	if err := h.CaptureLossesErr(); err != nil {
		t.Fatalf("CaptureLossesErr = %v, want nil", err)
	}
}

// A kernel that loads the report neither way: keploy cannot see Unix-socket
// calls there, and does not support them anyway, so it says so once and
// judges every test as it would without the report: no unix_unseen, no
// unknown count. (The fallback loading, and a detected call marking its
// test, are the integration tests'.)
func TestAUnixReportThatCannotLoadIsOneWarnAndJudgesAsBefore(t *testing.T) {
	orig := provenMonitorsEnabled
	provenMonitorsEnabled = true
	t.Cleanup(func() { provenMonitorsEnabled = orig })
	was := loadUnixConnFn
	loadUnixConnFn = func(*zap.Logger, *bpfObjects) (*unixConn, error) {
		return nil, errors.New("load the unixconn object: the verifier refused it")
	}
	t.Cleanup(func() { loadUnixConnFn = was })
	core, logs := observer.New(zapcore.WarnLevel)
	h := &Hooks{logger: zap.New(core)}
	h.startUnixConn(context.Background())
	warns := logs.All()
	if len(warns) != 1 || !strings.Contains(warns[0].Message, "Unix sockets are not supported") ||
		!strings.Contains(fmt.Sprint(warns[0].ContextMap()["error"]), "verifier refused") {
		t.Fatalf("logged %+v, want one WARN that keploy could not load its Unix-socket report, naming the error", warns)
	}
	if got := h.CaptureLosses(); len(got) != 0 {
		t.Fatalf("the capture losses %+v, want none: every test is judged as without the report", got)
	}
	if err := h.CaptureLossesErr(); err != nil {
		t.Fatalf("CaptureLossesErr = %v, want nil", err)
	}
}

// A report that stopped once loaded is unknown, never 0: a standing
// unix_unseen.
func TestAUnixReportThatStoppedLeavesEveryTestNotJudged(t *testing.T) {
	// A report that stopped (a ring keploy cannot read on), with what it
	// counted before.
	d := newReportDrain()
	d.stop(errors.New("ring broken"))
	h := &Hooks{logger: zap.NewNop(), unix: &unixConn{drain: d}}
	got := h.unixLosses()
	if len(got) != 1 || got[0].Kind != models.CaptureLossUnixUnseen || !strings.Contains(got[0].What, "ring broken") {
		t.Fatalf("a stopped report's losses %+v, want one unix_unseen naming why", got)
	}
	// One keploy closed is no loss.
	d = newReportDrain()
	d.stop(errReportClosed)
	h = &Hooks{logger: zap.NewNop(), unix: &unixConn{drain: d}}
	if got = h.unixLosses(); len(got) != 0 {
		t.Fatalf("a report keploy closed: %+v, want none", got)
	}
}

// The reports with no peer (a datagram sent to an address, and every report
// of the syscall tracepoints) are excused only by who is bound to the path,
// found through /proc/net/unix: a member of the application, or keploy's
// agent. No one bound there, or a path the kernel could not read, is counted:
// unknown is never safe.
func TestUnixReportsWithNoPeerAreJudgedByWhoIsBoundToThePath(t *testing.T) {
	dir := testnet.SocketDir(t)
	sock := dir + "/dep.sock"
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: sock}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	self := uint32(os.Getpid())
	none := func(uint32) bool { return false }
	isSelf := func(tgid uint32) bool { return tgid == self }

	for _, kind := range []uint32{unixSendDgram, unixSyscallConnect, unixSyscallSend} {
		if (&unixConn{known: map[uint64]bool{}}).judge(unixEvent(kind, sock, 0), isSelf) {
			t.Errorf("kind %d: a path a member is bound to was counted", kind)
		}
		if !(&unixConn{known: map[uint64]bool{}}).judge(unixEvent(kind, sock, 0), none) {
			t.Errorf("kind %d: a path no member is bound to was not counted", kind)
		}
		if (&unixConn{known: map[uint64]bool{}, self: self}).judge(unixEvent(kind, sock, 0), none) {
			t.Errorf("kind %d: a path keploy's agent is bound to was counted", kind)
		}
		if !(&unixConn{known: map[uint64]bool{}}).judge(unixEvent(kind, dir+"/nobody.sock", 0), isSelf) {
			t.Errorf("kind %d: a path no one is bound to was not counted", kind)
		}
		if (&unixConn{known: map[uint64]bool{}}).judge(unixEvent(kind, "/dev/log", 0), none) {
			t.Errorf("kind %d: an allow-listed path was counted", kind)
		}
	}
	unread := unixEvent(unixSyscallConnect, "", 0)
	unread.Flags = unixPathUnread
	u := &unixConn{known: map[uint64]bool{}}
	if !u.judge(unread, isSelf) {
		t.Fatal("a path the kernel could not read was not counted")
	}
	if got := u.snapshot(); len(got) != 1 || got[0].What != "an address keploy could not read" {
		t.Fatalf("snapshot %+v, want the unread address named", got)
	}
}

func TestUnixFexitAttachTargetUsesKernelAttachTo(t *testing.T) {
	spec, err := loadUnixconn()
	if err != nil {
		t.Fatalf("loadUnixconn: %v", err)
	}
	want := map[string]string{
		"k_unix_stream_connect": "unix_stream_connect",
		"k_unix_dgram_connect":  "unix_dgram_connect",
		"k_unix_dgram_sendmsg":  "unix_dgram_sendmsg",
	}
	for _, progName := range unixFexitPrograms {
		got := unixFexitAttachTarget(spec, progName)
		if got != want[progName] {
			t.Fatalf("unixFexitAttachTarget(spec, %q) = %q, want %q (must pass real kernel AttachTo symbol, not prog name)", progName, got, want[progName])
		}
	}
	clearBPFMapAllKeys(nil) // nil-safe
}

func TestUnixFallbackReasonForAnchorUnpinned(t *testing.T) {
	why := "attach k_unix_stream_connect: " + bpfsafety.ErrAnchorUnpinned.Error() + ": refusing to attach tracing program"
	got := unixFallbackReason(why)
	if strings.Contains(got, "has no BPF trampoline") {
		t.Fatalf("unixFallbackReason(%q) = %q, must not claim kernel lacks BPF trampolines", why, got)
	}
	if !strings.Contains(got, "trampoline anchor not pinned") || !strings.Contains(got, "withheld for this run") {
		t.Fatalf("unixFallbackReason(%q) = %q, want clear anchor-unpinned fallback reason", why, got)
	}
}
