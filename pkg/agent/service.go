package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

type Hooks interface {
	// AppInfo
	DestInfo
	// Load loads the hooks; what it leaves running goes on the errgroup ctx
	// carries (models.ErrGroupKey) and ends once ctx is cancelled. Load itself
	// must return without waiting for ctx to be cancelled: the agent's
	// teardown cancels it only once Load has returned (Agent.Hook). It runs as
	// teardown work while a stop waits for it, where its progress can be seen
	// (Linux, utils.TeardownProgressSeen; utils.BeginTeardownWork): what it
	// waits for on another goroutine must be teardown work of its own there.
	Load(ctx context.Context, cfg HookCfg, setupOpts config.Agent) error
	WatchBindEvents(ctx context.Context) (<-chan models.IngressEvent, error)
}

type HookCfg struct {
	Pid      uint32
	IsDocker bool
	Mode     models.Mode
	Rules    []models.BypassRule
	Port     uint32
}

// ProxyAddressReporter is the optional extension implemented by hooks that
// know the IPv4 address the application reaches the proxy at. The agent hands
// it to the proxy's DNS server, which answers with it for a name it has no
// recorded answer for.
//
// Optional in the same style as WindowedProxy: the agent type-asserts for it,
// and hooks that do not implement it keep the proxy's loopback default.
type ProxyAddressReporter interface {
	// ProxyIPv4 is only meaningful once Load has returned.
	ProxyIPv4() string
}

// ProxyIPv6AddressReporter is the optional extension implemented by hooks that
// know a native IPv6 address the application reaches the proxy at (single-stack
// IPv6 pods). Returns "" when the proxy has no native IPv6 address.
type ProxyIPv6AddressReporter interface {
	// ProxyIPv6 is only meaningful once Load has returned.
	ProxyIPv6() string
}

// ProxyPortsSetter is the optional extension implemented by hooks that can be
// told, once loaded, that the proxy listens on another port than the one they
// loaded with, or its DNS server does: the proxy moved off a port another
// socket held when it bound it (proxy.SetPortMover). Hooks without it keep a
// taken port a failed start.
type ProxyPortsSetter interface {
	SetProxyPorts(proxyPort, dnsPort uint32) error
}

// DNSMaxSlots is the maximum number of distinct UDP DNS nameservers that can
// receive dedicated slot ports per agent lifetime. Must match
// KEPLOY_DNS_MAX_SLOTS in keploy/ebpf headers/k_maps.h (verified by
// pkg/agent/hooks/linux/mirrors_test.go).
const DNSMaxSlots = 16

// DNSSlotPortsSetter is the optional extension implemented by hooks that route
// each distinct UDP DNS nameserver to its own dedicated slot port (slot 0 =
// main DNSPort on the exact redirect target, slots 1..15 = auxiliary ports
// over a fixed contiguous port range) so concurrent multi-nameserver queries
// on one shared UDP socket (e.g. Netty DnsNameResolver) never clobber each
// other's SNAT target while single-nameserver pods stay on DNSPort alone.
// Implementations MUST also implement DNSSlotFilterAttacher; otherwise the
// proxy refuses to open auxiliary slot listeners (fail closed).
type DNSSlotPortsSetter interface {
	SetDNSSlotPorts(v4Ports, v6Ports []uint32) error
	ClearDNSSlotPorts()
}

// DNSSlotFilterAttacher is implemented by hooks that attach a kernel socket
// filter (SO_ATTACH_BPF) inside ListenConfig.Control before bind() on every
// UDP DNS listener (slot 0 and auxiliary slots) so unsolicited peers are
// dropped silently in the kernel before reaching user space.
type DNSSlotFilterAttacher interface {
	AttachDNSSlotFilter(rc syscall.RawConn) error
}

// TCPDNSCreditVerifier is the optional extension implemented by hooks that
// record one-shot, timestamped TCP SYN credits (dns_tcp_credits) for
// redirected TCP DNS connections. The TCP DNS accept loop consumes the credit
// before serving any bytes and closes unsolicited or stale connections
// immediately (fail closed).
type TCPDNSCreditVerifier interface {
	ConsumeTCPDNSCredit(peer netip.AddrPort) (bool, error)
}

// PIDMapReporter is the optional extension implemented by hooks that count
// the inserts into their per-process maps the kernel refused, each of them a
// process they could not track (models.PIDMapRefusals). The agent
// type-asserts for it, as for ProxyAddressReporter; with hooks that do not
// implement it the agent answers "unknown"
// (models.ErrPIDMapRefusalsUnsupported), never "none refused".
type PIDMapReporter interface {
	// PIDMapRefusals is only meaningful once Load has returned.
	PIDMapRefusals(ctx context.Context) (models.PIDMapRefusals, error)
}

// CaptureLossReporter is the optional extension implemented by a proxy that
// counts the calls it intercepted and could not record or mock
// (models.CaptureLosses). The agent adds these counts to the hooks' own.
type CaptureLossReporter interface {
	CaptureLosses() models.CaptureLosses
}

// OwnedLoss is a capture loss counted after the end of the test that owned
// it (Test): bytes that test wrote to a connection, which its end could not
// wait for, and which were lost later, under another test. It is no capture
// loss of that other test's, and is in no count CaptureLosses reports.
//
// One with no Test and Open is a close of a connection of the test worker
// whose keploy instance is Worker (the kernel's stamp of the process that
// made the connection; 0, the one test process of a run of one, while it
// holds its claim: PairedBytesBeginner.PairedBytesOneProcess), which no
// other worker's test used. Epoch is that worker's test epoch as the proxy
// counted it (PairedBytesBeginner): the agent charges it to the test of that
// worker it began at that epoch alone, while that test is open. One counted
// in the worker's gap between tests, or under no open test, is the run's,
// charged to no test: never to the worker's next test, which did not exist
// when it was counted, and never to another worker's.
//
// Session is the agent's session the loss was made in (PairedBytesSessioner):
// a cut-short end's, the session that end was in; an Open one's, the session
// the proxy last moved bytes on its connection in (or accepted it in, with
// none moved). The agent charges a loss of an earlier session than the one
// open as it takes it to no run or test: it logs it, once, and drops it.
type OwnedLoss struct {
	Test    string
	Worker  uint32
	Epoch   uint64
	Open    bool
	Session uint64
	Loss    models.CaptureLoss
}

// OwnedLossTaker is the optional extension implemented by a proxy that tells
// the losses a cut-short end owned apart from the test open when they are
// counted (OwnedLoss). TakeOwnedLosses returns each once, oldest first.
type OwnedLossTaker interface {
	TakeOwnedLosses() []OwnedLoss
}

// MaxOwnedLosses bounds the owned losses a component keeps while nothing
// takes them (a run that never reads them): past it, one entry of the run's,
// naming no test and saying OwnedLossesPastTheBound, counts the rest.
const MaxOwnedLosses = 64

// OwnedLossesPastTheBound is the words of the entry that counts the owned
// losses past MaxOwnedLosses.
const OwnedLossesPastTheBound = "from connections each written in a test whose end could not wait for them"

type endOfKey struct{}

// endOf is the end a wait runs under (WithEndOf, WithEndOfWorker).
type endOf struct {
	test   string
	worker uint32
}

// WithEndOf is ctx carrying the test whose end waits under it: a wait of the
// proxy's that ends short of what it waited for leaves what it could not see
// reached marked as that test's (OwnedLoss). The test is of a run of one test
// process: every connection the wait had not seen reached is marked.
func WithEndOf(ctx context.Context, test string) context.Context {
	return context.WithValue(ctx, endOfKey{}, endOf{test: test})
}

// WithEndOfWorker is WithEndOf for a test of the test worker with keploy
// instance worker: a wait cut short marks only that worker's connections
// (the kernel's stamp of the process that made each). Another worker's bytes
// are not this test's, and stay the test open when their loss is counted.
// worker 0 is WithEndOf.
func WithEndOfWorker(ctx context.Context, test string, worker uint32) context.Context {
	return context.WithValue(ctx, endOfKey{}, endOf{test: test, worker: worker})
}

// EndOf is the test WithEndOf put in ctx: "" for none.
func EndOf(ctx context.Context) string {
	e, _ := ctx.Value(endOfKey{}).(endOf)
	return e.test
}

// EndWorkerOf is the worker WithEndOfWorker put in ctx: 0 for a test of a run
// of one test process, or for none.
func EndWorkerOf(ctx context.Context) uint32 {
	e, _ := ctx.Value(endOfKey{}).(endOf)
	return e.worker
}

// BetweenTestCases is what a keploy test call that serves the pool with no
// test case's view in force settles (WithEndOf): the gap between test
// cases, before the set's first or after one ended. Its bytes are marked
// with it, never with a test case that was verified.
const BetweenTestCases = "between test cases"

// WrittenIn says where the bytes an OwnedLoss's test owned were written:
// "in <test>", or "between test cases" for the gap's.
func WrittenIn(test string) string {
	if test == BetweenTestCases {
		return test
	}
	return "in " + test
}

// CaptureLossDrainer is the optional extension implemented by hooks whose
// counts of capture losses are fed by reports the kernel makes: before a read
// of them, DrainCaptureLosses waits until every report made before it has
// been counted, so a call the application made before the read is in it.
type CaptureLossDrainer interface {
	DrainCaptureLosses(ctx context.Context) error
}

type finalCaptureLossReadKey struct{}

// FinalCaptureLossReadQuery is the query parameter, set to "1", by which a
// final capture-loss read (WithFinalCaptureLossRead) reaches the agent over
// HTTP: GET /agent/capturelosses?final=1 and
// GET /agent/capturelosses/uncharged?final=1.
const FinalCaptureLossReadQuery = "final"

// WithFinalCaptureLossRead marks ctx as the final capture-loss read after the
// application has stopped and before the agent stops, so a CaptureLossDrainer
// can distinguish mid-run reads from the final drain (for example, to run a
// bounded barrier for processes still alive at stop).
//
// Final does not mean last: later non-final reads may follow (such as per-test
// reads while trailing frames drain after the stop), and capture may continue
// from processes still alive. Drainers must not treat a final read as the end
// of capture (do not stop background reclamation or close capture servers on
// it), and must decide each slot at most once so a repeated final read or a
// subsequent exit pass never double-names the same loss.
func WithFinalCaptureLossRead(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, finalCaptureLossReadKey{}, true)
}

// IsFinalCaptureLossRead reports whether ctx is marked as the final
// capture-loss read (WithFinalCaptureLossRead).
func IsFinalCaptureLossRead(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	final, _ := ctx.Value(finalCaptureLossReadKey{}).(bool)
	return final
}

// CaptureLossErrReporter is the optional extension implemented by hooks whose
// count of a capture loss could not start (under the proven switch): while
// CaptureLossesErr is not nil, what it would count is unknown, never 0, and
// the agent reads no capture losses.
type CaptureLossErrReporter interface {
	CaptureLossesErr() error
}

// ReadinessReporter is the optional extension implemented by hooks that can
// tell, under the proven switch, whether the application listens and whether
// its start is going on (models.AppReadiness). An error is "unknown", never
// "not ready".
type ReadinessReporter interface {
	AppReadiness(since uint64) (models.AppReadiness, error)
	MarkReadiness() (models.AppReadiness, error)
}

// ListenerCounter is what the hooks give the proxy so that the kernel counts,
// and numbers, the connections completed to the proxy's listener.
type ListenerCounter interface {
	// MarkProxyListener marks the proxy's listening socket, rc, as the one
	// whose connections the kernel counts. The mark is copied into every
	// socket the kernel creates for a connection to it, from the moment it
	// is set, so the proxy marks its socket before listen(): every
	// connection it can ever accept is then counted. The socket must be
	// plain TCP; an MPTCP one is refused, since the kernel creates its
	// connections' sockets from a TCP socket of its own that the mark never
	// reaches.
	MarkProxyListener(rc syscall.RawConn) error
	// ProxyConnPair is what the kernel left in the accepted connection rc's
	// socket as it counted it (ProxyConnPairing): its sequence number, and
	// the application connection it pairs with, with that one's original
	// destination. A connection with no number is an error.
	ProxyConnPair(rc syscall.RawConn) (ProxyConnPairing, error)
}

// AcceptedPeerPairer is the optional extension implemented by hooks that pair
// an accepted connection by the address it came from (macOS: the source port
// the shim pinned) rather than by what the kernel wrote into its socket. The
// proxy hands it the peer address accept() returned: a connection the
// application reset before the proxy took it still has that address, while
// its socket no longer answers getpeername. Hooks that do not implement it
// (Linux, whose kernel numbers the socket itself) are asked ProxyConnPair.
type AcceptedPeerPairer interface {
	// ProxyConnPairPeer is ProxyConnPair for the connection rc, accepted from
	// peer.
	ProxyConnPairPeer(rc syscall.RawConn, peer *net.TCPAddr) (ProxyConnPairing, error)
}

// ProxyConnPairing is an accepted connection of the proxy's marked listener,
// as the kernel counted it.
type ProxyConnPairing struct {
	// Seq is its number among the connections completed to the listener:
	// 1, 2, ...
	Seq uint64
	// AppSeq is the number of the application's connection it is the
	// proxy's side of, 0 when the kernel could tie it to none (not one of
	// the application's redirected connections, or one the proxy sees at
	// other addresses: a NAT between them).
	AppSeq uint64
	// Dst is that application connection's original destination, set with
	// AppSeq: where the connection is going, its own, whatever any other
	// connection on the same port was doing.
	Dst *NetworkAddress
}

// MaxInstanceID is the highest keploy instance id the kernel keeps (its
// instance_lost array holds ids 0 to MaxInstanceID; 0 is no instance).
const MaxInstanceID uint32 = 1023

// An instance value is what the kernel stamps a member's connection with:
// InstanceValue(id, generation), the id in its low 10 bits and, above them,
// the generation: how many times the agent gave the id before. No two claims
// get the same value, so a connection a gone worker's process made, which
// keeps its stamp after the instance ends, is never a later claim's of the
// same id.
const (
	instanceIDBits = 10
	// MaxInstanceGeneration is the highest generation a value carries.
	MaxInstanceGeneration uint32 = 1<<(32-instanceIDBits) - 1
)

// InstanceValue is the value of the generation-th claim of instance id.
func InstanceValue(id, generation uint32) uint32 {
	return generation<<instanceIDBits | id
}

// InstanceIDOf is the instance id of value v: the worker slot a person
// reads ("test worker N"), and the kernel's instance_lost key.
func InstanceIDOf(v uint32) uint32 {
	return v & MaxInstanceID
}

// InstanceLabel is how a message names the instance of value v: its id and,
// for a later claim of the id, which claim, so two claims of one id never
// read as the same worker.
func InstanceLabel(v uint32) string {
	id, gen := InstanceIDOf(v), v>>instanceIDBits
	if gen == 0 {
		return strconv.FormatUint(uint64(id), 10)
	}
	return fmt.Sprintf("%d (claim %d of that id)", id, uint64(gen)+1)
}

// ErrInstanceHeld is SetInstance's refusal of an id a process is still in:
// one that stayed in an ended instance, or that it forked as it ended. A
// process in it would stamp its new connections with the old value, so the
// id is not given again until the last such process exits.
var ErrInstanceHeld = errors.New("a process is still in this keploy instance")

// InstanceStamper is the optional extension implemented by hooks whose
// kernel programs stamp each redirected connection with the keploy instance
// of the process that made it (NetworkAddress.Instance). An instance is a
// test worker: the process given it and every process it forks from then on,
// each until it exits. The agent type-asserts for it; with hooks that do not
// implement it no connection is in an instance.
type InstanceStamper interface {
	// SetInstance puts the process tgid, by its kernel TGID, in the
	// instance of value v (InstanceValue: an id 1 to MaxInstanceID and its
	// generation), and with it every process it forks from now on; each
	// stamps its connections with v. It refuses an id a process is in,
	// whatever its generation (ErrInstanceHeld), a process already in an
	// instance, a process that is gone or a zombie, and hooks whose agent is
	// in a PID namespace of its own, which does not number processes by
	// their kernel TGIDs.
	SetInstance(tgid, v uint32) error
	// EndInstance takes every process out of the instance of value v (every
	// process in its id) and says how many were in it. A process the
	// instance forks while it ends may stay in it; SetInstance refuses the
	// id until that one exits.
	EndInstance(v uint32) (int, error)
	// InstanceLost is what the kernel could not put in the instance of
	// value v since SetInstance last gave its id.
	InstanceLost(v uint32) (InstanceLoss, error)
	// InstanceRefusal is why these hooks can give no process an instance,
	// the same for every process of the run, nil when they can: an agent in
	// a PID namespace of its own cannot, as SetInstance refuses.
	InstanceRefusal() error
}

// InstanceLoss counts the processes an instance forked that the kernel
// could not put in it (its membership map was full, or it could not read the
// new process), so their connections carry no instance.
type InstanceLoss struct {
	// Forks is how many, since SetInstance last gave the id.
	Forks uint64
	// LastTgid is the latest one's kernel TGID, 0 when it could not be read.
	LastTgid uint32
	// LastErr is the error the kernel gave it, a negative errno.
	LastErr int32
}

// ProxyConnsReporter is the optional extension implemented by hooks that
// count, in the kernel, the connections completed to the proxy's listener
// (models.ProxyConnCounts' Established). The agent type-asserts for it; with
// hooks that do not implement it the agent answers
// models.ErrProxyConnsUnsupported, "unknown".
type ProxyConnsReporter interface {
	ListenerCounter
	// ProxyConnsEstablished is the count of the connections completed to the
	// marked listener, the highest sequence number given. It only ever
	// grows, for the life of the hooks. It fails until a listener has been
	// marked.
	ProxyConnsEstablished(ctx context.Context) (uint64, error)
	// AppConnsEstablished is the count of the application's own connections
	// to the proxy (the ones keploy redirected) whose connect() has
	// returned, the highest number the kernel gave them. A connection is in
	// it before its final ACK reaches the proxy's side. It fails as
	// ProxyConnsEstablished does, and once the kernel had no room for one of
	// its events.
	AppConnsEstablished(ctx context.Context) (uint64, error)
	// AppConnsSettled is the highest n such that every application
	// connection numbered 1..n is resolved: paired with the proxy's side of
	// it (then counted by ProxyConnsEstablished), or lost (it closed, or its
	// port was reused, first: a capture loss).
	AppConnsSettled() (uint64, error)
	// WaitAppConnsSettled returns once AppConnsSettled() >= n, or with ctx's
	// error, or when the count is unknown. No deadline of its own.
	WaitAppConnsSettled(ctx context.Context, n uint64) error
}

// ShimReporter is the optional extension implemented by hooks whose
// interception is a library each process of the run loads (macOS's shim,
// which says HELLO from every process it arms in). Under the proven switch the
// agent asks it at each begin whether the test process carries the shim: one
// that does not is neither captured nor on the run's clock, and its tests are
// refused rather than judged. With hooks that do not implement it (Linux,
// whose kernel hooks see every process), nothing is asked.
type ShimReporter interface {
	// ShimArmed reports whether the program process pid runs now announced
	// keploy's shim, and, when timeFile is not "", that the shim reads the
	// clock of the run whose clock record timeFile is; why not, otherwise.
	// It never waits: the shim announces itself before the program's own
	// code runs, so a process that has begun a test has announced itself or
	// never will.
	ShimArmed(pid int, timeFile string) (bool, string)
	// ShimClaimedBy tells the hooks that process pid claimed the run: a
	// program the shim is not in is charged to the run's tests, or to the run
	// outside them, only when this test process or one of its descendants
	// started it, never when another process of the run did (the compiler or
	// git the test command's toolchain runs alongside the test process). The
	// agent tells it before it reads the counts the claim's first test is
	// counted from, while pid is alive and waits for its claim's answer. It
	// never waits.
	ShimClaimedBy(pid int)
}

// RunMemberReporter is the optional extension implemented by hooks that hold
// the run's processes themselves: Windows's, whose job object every process
// the run's command starts joins, with no breakaway, or a Docker-mode agent's
// container membership hook. A claim is the run's when its process descends
// from keploy's client. On Linux the client, as the run's child subreaper,
// adopts a process whose parent exited, so its chain stays whole; on Windows
// that process keeps its exited parent's number, which names no process or a
// later one, and descends from no one. In Docker mode the client runs in
// another pid namespace, so its pid names nothing in the agent's namespace.
// The agent then asks these hooks: a process they hold is the run's, wherever
// its chain was cut. With hooks that do not implement it, nothing is asked.
type RunMemberReporter interface {
	// HoldsInRun reports whether process pid, created at start (its
	// creation time as the agent read it for the claim: on Windows, FILETIME
	// ticks; on Linux, /proc/<pid>/stat field 22 ticks), is one of the run's
	// processes now. It never waits. It is also asked about the child a claim
	// names (models.InstanceReq.Child), which may have been created a moment
	// ago, suspended, and run nothing yet: it answers from the run's
	// membership itself, not from what the process has said or anything the
	// hooks have been told of it so far.
	HoldsInRun(pid int, start uint64) bool
}

// RunMemberContextReporter is the optional context-aware extension of
// RunMemberReporter, implemented by hooks whose membership check may perform a
// bounded wait for per-run registration (for example, a Docker-mode agent
// waiting briefly for its CLI to report the app container ID). When
// implemented, the agent calls HoldsInRunContext in place of HoldsInRun so the
// wait ends immediately if the claim request is cancelled. Implementations
// must fail closed on any error or context cancellation.
type RunMemberContextReporter interface {
	HoldsInRunContext(ctx context.Context, pid int, start uint64) bool
}

// CallerSocketReporter is the optional extension implemented by hooks that
// see, from inside each process, which process connected a socket and which
// sockets a process hands to another: Windows's shim. Windows's TCP tables
// name the process that created a socket, whichever process it was later
// given to (a child that inherited it, one it was duplicated into), so the
// process they name for a call to the agent is its sender only when these
// hooks say so. With hooks that do not implement it, nothing is asked.
type CallerSocketReporter interface {
	// CallerSocketWhy is "" when process pid, which the kernel's tables name
	// as the owner of the client socket at client connected to the agent at
	// server, is the process that sends on it; otherwise why keploy cannot
	// tell which process called. It may wait, bounded by the
	// implementation (Windows's: a process of the run that started just
	// now has a short grace to say what it holds, and the shim's report of
	// the socket a short time to arrive), and never longer.
	CallerSocketWhy(pid int, client, server netip.AddrPort) string
}

// AppSendCounter is the optional extension implemented by hooks that count,
// from inside the application's process, what it hands to each connection it
// made to the proxy: Windows's shim, where no table the agent may read as a
// standard user says how much an application socket has written. The proxy
// asks it for the bytes a test's end waits for (PairedBytesWaiter); with
// hooks that do not implement it, a proxy that needs it cannot count them.
type AppSendCounter interface {
	// AppSent is what the application had handed to its connection from
	// app to the proxy when it is read: done, every byte a send call
	// completed with (in the kernel's hands, on its way to the proxy);
	// started, every byte handed to a send call, never below what the
	// proxy's side can have received; pending, the send calls whose
	// outcome is not known yet (done counts none of them). It fails when
	// the counts cannot be told: no count is kept for the connection, its
	// process cannot be read, or another process may send on it. It may
	// wait, bounded as CallerSocketWhy is: the proxy asks it as it closes a
	// paired connection too, which holds that close, and no other, by as
	// much.
	AppSent(app netip.AddrPort) (done, started uint64, pending uint32, err error)
}

// ListenerCountTaker is the optional extension implemented by proxies that can
// have their listener counted by the hooks. The agent hands it the hooks
// (ListenerCounter) whenever they can count, switch or not, before
// StartProxy; the proxy then listens plain TCP, never MPTCP, marks its socket
// before listen(), and reads each accepted connection's sequence number and
// its pairing with the application's connection, which routes it.
type ListenerCountTaker interface {
	SetListenerCounter(c ListenerCounter)
}

// AcceptCounter is the optional extension implemented by proxies that keep
// the sequence numbers of the connections their marked listener accepts.
type AcceptCounter interface {
	// Accepted is the highest n such that every connection the kernel
	// numbered 1..n has been accepted. It fails when the listener is not
	// marked (the hooks could not mark it, it has no listener, nothing asked
	// it to), has closed, or a number could not be read: "unknown".
	Accepted() (uint64, error)
	// WaitAccepted returns once Accepted() >= n, or with ctx's error when
	// ctx ends first, or with Accepted's error, at once or when it comes.
	// It has no deadline of its own; each accept wakes it.
	WaitAccepted(ctx context.Context, n uint64) error
	// ListenDrops are the kernel's counts of what it dropped at the marked
	// listener (models.ListenDrops). It fails as Accepted does; its
	// namespace's count it cannot read is said in it (NetUnread), not failed.
	ListenDrops() (models.ListenDrops, error)
}

// ListenerDropsReader is an optional extension of AcceptCounter for proxies
// that can read only the listening socket's own drop count (e.g., Linux
// getsockopt SO_MEMINFO) without reading the network namespace's global
// counters (/proc/self/net/netstat). Intermediate looks during a settle only
// check that the listener and its counter are readable; the namespace count is
// read once at the end of the settle when the drop window closes.
type ListenerDropsReader interface {
	ListenerOwnDrops() (uint64, error)
}

// ProxyConnCounter is what the agent offers a test's begin and end: the
// connections to the proxy, numbered on both sides, and a wait for every call
// the application had started by a read to be in the proxy's hands. begin and
// end read ProxyConns, then WaitProxySettled(ctx, counts), then go on to the
// bytes and requests the proxy holds; a test during which the kernel dropped,
// at the proxy's listener, what can lose a connection (models.ListenDrops) is
// charged it as its own capture loss (CaptureLossListenerDropped: not
// judged), and an application connection lost before the proxy got it is a
// capture loss (CaptureLossAppConnLost).
//
// The counts only ever grow for the life of the agent process. An agent that
// cannot count answers an error wrapping models.ErrProxyConnsUnsupported
// ("unknown", never 0). ProxyConns is cheap (a few locked map lookups, a
// locked read and a getsockopt): a watchdog may call it at every wake-up to see
// the wait progress.
type ProxyConnCounter interface {
	ProxyConns(ctx context.Context) (models.ProxyConnCounts, error)
	// WaitProxySettled returns once every application connection counts
	// numbered (AppConns) is resolved, the proxy has accepted every
	// connection the kernel completed to it by then, and the proxy's side of
	// every live connection paired with one of those has received the bytes
	// the application had written to it (a pooled connection's call); or
	// with ctx's error. Connections made, and bytes written, after counts
	// was read cannot hold it back. No deadline of its own; it looks again at
	// each resolution, accept and arrival.
	WaitProxySettled(ctx context.Context, counts models.ProxyConnCounts) error
	// WaitProxyAccepted returns once the proxy has accepted every connection
	// the kernel numbered 1..n on its side, or with ctx's error.
	WaitProxyAccepted(ctx context.Context, n uint64) error
}

// InFlightReader is the optional extension of a proxy that tells, under the
// proven switch, whether a test's calls are still in its hands once every
// connection the kernel completed to it was accepted (the end count, design
// v14 §5.2): bytes an accepted connection holds unread, and, in a replay, a
// request read and not yet answered. It waits by events, never by a clock.
type InFlightReader interface {
	// InFlightChanged is closed at the next change of what InFlightState
	// reads: take it before reading.
	InFlightChanged() <-chan struct{}
	// InFlightPendingProgress is, for each connection that holds such work
	// now (an opaque id), a count of what moved its own work, for a watchdog:
	// a wait whose pending connections' counts do not move is stuck,
	// whatever moves elsewhere.
	InFlightPendingProgress(answers bool) map[uint64]uint64
	// InFlightState reads each accepted connection once, as one view:
	// pending is how many hold such work (answers counts unanswered
	// requests too: a replay, whose answers are the proxy's own work; not a
	// record, where a request waits for its real server); unknown names the
	// protocols of those, in a replay, whose parser reads ahead of its
	// answers and does not say which requests it holds
	// (integrations.RequestHolding), or says that for now it cannot tell
	// (integrations.MarkUnknown): whether they hold one cannot be told, so
	// a test's end is not verified. There is no separate count of either:
	// read apart, a connection whose parser ends a state it could not tell
	// between the two reads is seen neither busy nor unknown.
	InFlightState(answers bool) (pending int, unknown []string)
}

// InFlightScoper is the optional extension of an InFlightReader whose wait
// can be kept to the connections a settle began with (InFlightScope), so
// that an application that keeps calling cannot hold a test's end.
type InFlightScoper interface {
	// InFlightScope keeps the accepted connections now: once every
	// connection and byte a settle waits for is in the proxy's hands, the
	// connections that can hold its calls.
	InFlightScope() InFlightScope
}

// InFlightWindower is the optional extension of an InFlightScoper whose
// scopes can leave out the requests opened before a test's window began.
type InFlightWindower interface {
	// InFlightBeginWindow cuts, on every connection kept now, what its
	// socket has received: an InFlightScope cut from then on leaves out the
	// requests its parser held by the time its reads passed that cut (an
	// HTTP/2 or gRPC stream is held from its opening frame, so one opened
	// before the window began, still sending or not, is not the test's),
	// until the next InFlightBeginWindow.
	InFlightBeginWindow()
}

// InFlightWorkerScoper is the optional extension of an InFlightWindower that
// keeps each test worker's windows apart, by the keploy instance the kernel
// stamped each connection with (DestInfo.Instance): instance 0 is the run's,
// every connection, as InFlightScope and InFlightBeginWindow.
type InFlightWorkerScoper interface {
	// InFlightScopeOf is InFlightScope over the connections of instance's
	// processes, and those whose stamp the proxy has not read yet (which
	// may be its).
	InFlightScopeOf(instance uint32) InFlightScope
	// InFlightBeginWindowOf is InFlightBeginWindow on the connections of
	// instance's processes alone: another worker's requests stay its
	// window's.
	InFlightBeginWindowOf(instance uint32)
}

// InFlightScope is InFlightState and InFlightPendingProgress over the
// connections kept when it began, each with the bytes it had received then,
// until they are taken and, in a replay, answered: a connection accepted
// later never counts, nor bytes one receives later (the application's next
// call on it). unknown names every protocol whose parser, as its connection
// was seen done, could not say what it held.
//
// GiveUp is a settle's watchdog giving up on the connections it found stuck
// (PendingProgress's ids): the work each still holds is charged to that
// settle, with words, one per connection, saying what it held, and no later
// scope waits for it while its handler has not passed it. Behind names each
// connection a scope so left out that has received bytes since they were
// last charged (calls the application queued behind the lost work); its
// charge charges them.
type InFlightScope interface {
	State(answers bool) (pending int, unknown []string)
	PendingProgress(answers bool) map[uint64]uint64
	GiveUp(ids []uint64, answers bool) []string
	Behind() (conns []string, charge func())
}

// PairedBytesWaiter is the optional extension of a proxy that holds the
// connections the kernel paired with the application's (under the proven
// switch) and can wait for the bytes on them: WaitPairedBytes returns once
// the proxy's side of every such connection paired with an application
// connection numbered 1..appConns has received every byte the application had
// written to it when the wait began. Bytes that can no longer arrive (the
// connection was reset, or the proxy closed it, first) are a capture loss
// (models.CaptureLossAppBytesLost). No deadline of its own: each read the
// proxy makes on such a connection, and its close, wakes it; so do looks of
// its own at the orphaned socket of one the proxy closed while the
// application's FIN is still on its way to it, which nothing else wakes it
// for, and it answers unknown only once the agent could run for a hang
// budget with nothing it waits on moving. A proxy that cannot tell answers
// an error wrapping models.ErrProxyConnsUnsupported.
type PairedBytesWaiter interface {
	WaitPairedBytes(ctx context.Context, appConns uint64) error
	// PairedBytesProgress counts the waits' progress (a waited-for
	// connection received more, saw its orphan change state, or was
	// resolved), for a watchdog: it only ever grows.
	PairedBytesProgress() uint64
}

// PairedBytesSettler is the optional extension of a PairedBytesWaiter that
// is told when a settle that waited for the bytes on the paired connections
// is done (PairedBytesSettled), for the test worker whose keploy instance
// is worker (0: a run of one test process, every connection): by then the
// settle has had its connections' handlers take, and in a replay answer,
// the calls it waited for, and every byte the proxy moved on them since the
// wait began is the ending test's, never the next one's.
type PairedBytesSettler interface {
	PairedBytesSettled(worker uint32)
}

// PairedBytesBeginner is the optional extension of a PairedBytesSettler
// that keeps, for each test worker (its keploy instance), a test epoch: it
// moves at each begin of one of that worker's tests the agent tells it
// (PairedBytesBegun, which returns the epoch the test begins at) and at
// each end's mark, once the end's settle is done (PairedBytesSettled). A
// close of that worker's connection is stamped with the epoch as it is
// counted (OwnedLoss.Epoch): the begun test's while it is open and its end
// is settling, a newer one in the gap after it, which no test began at.
//
// PairedBytesOneProcess is told, on, as a run of one test process claims the
// session, before the claim reads the counts its first test counts from, and
// off as the session is reset: while on, a close of a connection of no
// worker's (keploy instance 0: that process's) is stamped with worker 0's
// test epoch as a worker's is (OwnedLoss.Open), and is in no count, so one
// counted in the gap between that process's tests is the run's, never its
// next test's. Turned on, it moves worker 0's epoch past every test's: a
// close counted between the claim and the first begin is the run's too.
// While off (keploy test's test cases, which the agent begins no test of,
// and a run of workers, whose instance 0 is no worker's) such a close is
// in the counts (CaptureLossReporter).
type PairedBytesBeginner interface {
	PairedBytesBegun(worker uint32) uint64
	PairedBytesOneProcess(on bool)
}

// PairedBytesSessioner is the optional extension of an OwnedLossTaker that is
// told, as the agent resets a session, the new session's number, and stamps
// each owned loss with the session it was made in (OwnedLoss.Session).
type PairedBytesSessioner interface {
	PairedBytesSession(session uint64)
}

// PairedBytesDrainer is the optional extension of an OwnedLossTaker that
// waits, as a session's last read of its losses asks once the application
// has stopped, until it has counted the close of every connection whose
// application end has ended or whose close it has begun: a loss of such a
// close is then in that read (counted, or owned), never in a later session's
// or set's. A connection the application holds open is not waited for. A
// close whose handler makes no progress for the proxy's bound is owned as the
// session's, not judged, naming where the connection went and the session,
// and the drain answers: the read then has it. It ends with ctx, with an
// error: the read is then not made.
type PairedBytesDrainer interface {
	PairedBytesDrain(ctx context.Context) error
}

// PairedBytesChecker is the proxy's account of whether it can count the bytes
// on its paired connections: nil while it can (PairedBytesWaiter's waits can
// be answered).
type PairedBytesChecker interface {
	PairedBytesErr() error
}

// CountingReporter says whether the kernel counted the calls waiting for the
// proxy when it came up (its listener marked, its own check of the count
// passed, and the bytes on its paired connections readable), and why, with
// the proven switch off, they stopped being counted since (a NAT'd
// connection), nil while they are.
type CountingReporter interface {
	CountedFromStart() bool
	// CountingLost is a channel closed once there is that reason, and the
	// reason.
	CountingLost() (<-chan struct{}, error)
}

type AuxiliaryProxyHook interface {
	// AfterStart runs once the proxy has started, ordered against
	// BeforeTeardown: a teardown that comes while it runs waits for it. Where
	// its progress can be seen (Linux, utils.TeardownProgressSeen) it runs as
	// teardown work (utils.BeginTeardownWork), and keeps the stopping agent
	// from being killed in its middle only while it makes progress on its own
	// goroutine -- what it waits for on another goroutine must be teardown
	// work of its own there. Elsewhere it is not teardown work, and a stop
	// that waits for it is killed for want of progress. It must return once
	// ctx is cancelled.
	AfterStart(ctx context.Context, proxy Proxy) error
}

// TeardownableProxyHook is an optional extension of AuxiliaryProxyHook. When
// the registered hook implements it, the proxy calls BeforeTeardown
// synchronously during shutdown — after the listeners/handlers have stopped
// and BEFORE the OS trust store is touched (TeardownNativeCA, which may fork
// update-ca-certificates). It runs inside the proxy's awaited start()
// goroutine, so it completes before the process exits.
//
// A hook that attaches uprobes in AfterStart MUST remove them here: an unjoined
// teardown that races process exit (or the update-ca-certificates fork) can be
// caught with a fatal signal pending, which makes the kernel's breakpoint
// removal return -EINTR and leak the uprobe (and the int3) into every process
// mapping the probed file. Running the teardown here removes that race.
//
// It is also called when the proxy fails to start after the CA install --
// its listener cannot bind -- and AfterStart has then not run, nor will: an
// implementation removes whatever it holds, and nothing more. It runs once,
// never before an AfterStart in flight has returned, and no AfterStart
// begins after it (the proxy orders the two).
//
// It runs as teardown work (utils.BeginTeardownWork). Where its progress can
// be seen (Linux, utils.TeardownProgressSeen), the stopping agent is kept
// from being killed in the middle of it only while it makes progress on its
// own goroutine: what it waits for on another goroutine -- a uprobe
// registration, say -- shows no progress of its, and must be teardown work of
// its own, begun on that goroutine. Elsewhere it counts as making progress
// until it returns.
//
// ctx is the proxy context, cancelled when shutdown is what triggers the call
// and possibly not when a failed start is, so an implementation that needs to
// make a context-bound call during teardown should derive a fresh one with
// context.WithoutCancel, and none should infer from ctx's state why it was
// called.
type TeardownableProxyHook interface {
	BeforeTeardown(ctx context.Context) error
}

// SetEndFilingProxy is an optional Proxy capability: FileAtSetEnd has the
// parsers file, in-band, the misses of the calls they hold for a test of the
// set (integrations.SetEndFiler), and returns once they are filed. The agent
// calls it at keploy test's read of a set's end (models.WithSetEndRead),
// before the misses are read. Its error says that read cannot take every such
// miss (a parser failed filing, or ctx is done): the read is then unread
// (models.ErrUnmatchedCallsUnread).
type SetEndFilingProxy interface {
	FileAtSetEnd(ctx context.Context) error
}

// Proxy listens on all available interfaces and forwards traffic to the destination.
//
// Proxy is the stable contract; window-aware methods live on the optional
// WindowedProxy interface below so adding them does not break third-party
// implementers. Callers should type-assert when they need windowing —
// see agent.go's UpdateMockParams for the canonical pattern.
type Proxy interface {
	StartProxy(ctx context.Context, opts ProxyOptions) error
	Record(ctx context.Context, mocks chan<- *models.Mock, opts models.OutgoingOptions) error
	Mock(ctx context.Context, opts models.OutgoingOptions) error
	SetMocks(ctx context.Context, filtered []*models.Mock, unFiltered []*models.Mock) error
	GetConsumedMocks(ctx context.Context) ([]models.MockState, error)
	GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error)
	MakeClientDeRegisterd(ctx context.Context) error
	GetErrorChannel() <-chan error
	// SetGracefulShutdown sets a flag to indicate the application is shutting down gracefully.
	// When this flag is set, connection errors will be logged as debug instead of error.
	SetGracefulShutdown(ctx context.Context) error
	Mapping(ctx context.Context, mappingCh chan models.TestMockMapping)
	GetDestInfo() DestInfo
	GetIntegrations() map[integrations.IntegrationType]integrations.Integrations
	GetSession() *Session
	// GetSessionFor returns the session that owns the connection from tgid.
	// With no resolver installed it returns the single session (the
	// single-app default); a multi-app composer installs a resolver via
	// SetSessionResolver to route per app.
	GetSessionFor(tgid uint32) *Session
	// SetSessionResolver installs a per-TGID session resolver (nil reverts
	// to single-session mode). The seam by which an external composer routes
	// per-app traffic without this package knowing what an "app" is.
	SetSessionResolver(fn func(tgid uint32) *Session)
	SetAuxiliaryHook(h AuxiliaryProxyHook)
	// Per-PID (worker-keyed) mock scoping for parallel test runners (Design A).
	// SetWorkerScope registers the per-test mock-name allowlist for a worker
	// PID; ClearWorkerScope drops it (on scope end / no mapping);
	// ClearAllWorkerScopes wipes every entry when a replay session starts. A
	// connection is attributed to a worker by walking its opener's PID up the
	// /proc tree, once, when it opens; what it sees then follows the nearest
	// registered worker on that chain, read by read.
	SetWorkerScope(pid uint32, names []string)
	// RefuseWorker refuses, until ClearWorkerScope or the worker's next
	// scope, every read of a connection the worker's process tree opens or
	// opened while registered, naming why keploy refused its test at its
	// begin.
	RefuseWorker(pid uint32, why string)
	ClearWorkerScope(pid uint32)
	ClearAllWorkerScopes()
	// SetMappedUniverse records the union of all tests' mapped mock names so a
	// scoped worker can keep genuinely-shared (unmapped) mocks while hiding
	// other tests' mocks.
	SetMappedUniverse(names []string)
}

// PcapStreamer is the optional extension implemented by proxies
// that broadcast captured packets to dynamic subscribers. Callers
// MUST type-assert from Proxy and gracefully fall back when the
// assertion fails — this keeps third-party Proxy implementations
// compiling without forcing them to implement packet capture.
//
// SubscribePcap registers w to receive every captured frame as a
// pcap byte stream (file header followed by one record per frame).
// flush, when non-nil, is invoked after each frame so chunked
// transports (HTTP) can push bytes immediately. The unsubscribe
// func MUST be called when the consumer is done — typically on the
// HTTP request context's cancellation.
//
// Why streaming, not pulling: the cluster live-recording use case
// has no defined "stop" — the recorder is always connected. A
// fetch-on-stop model would never deliver any bytes. Subscribers
// always receive a fresh pcap header and frames from then on, so
// disconnects do not corrupt the stream of any other consumer.
type PcapStreamer interface {
	SubscribePcap(w io.Writer, flush func()) (func(), error)
}

// WindowedProxy is the optional extension implemented by proxies that
// support per-test [req,res] window enforcement (Option-1 strict
// containment). Callers MUST type-assert from Proxy and gracefully
// fall back when the assertion fails — this keeps third-party Proxy
// implementations compiling without the extra methods.
//
//	if wp, ok := p.(WindowedProxy); ok {
//	    _ = wp.SetMocksWithWindow(ctx, f, u, start, end)
//	} else {
//	    _ = p.SetMocks(ctx, f, u)
//	}
//
// StartupCutoffSeeder is the optional extension implemented by proxies whose
// mock manager can be told the earliest RECORDED test start of the set being
// staged, before any test of that set has run.
//
// Optional in the same style as WindowedProxy: the agent type-asserts for it and
// simply does not seed when the assertion fails, so no existing proxy breaks and
// third-party proxies keep compiling. Not seeding leaves the cutoff derived from
// the fired windows, which is the pre-existing behaviour.
type StartupCutoffSeeder interface {
	SeedStartupCutoff(start time.Time)
}

// StatementCatalogSeeder is the optional extension implemented by proxies whose
// mock manager can hold the stored set's statement catalog (the first recorded
// mock of each statement the agent keeps on disk), describe-only, for the
// parsers' integrations.StatementCatalog capability. Optional in the same style
// as StartupCutoffSeeder: an agent whose proxy lacks it does not seed, and a
// statement prepared at app start that its recordings hold only inside tests
// is then described from what the parser may serve, as before.
type StatementCatalogSeeder interface {
	SeedStatementCatalog(mocks []*models.Mock)
}

// RecordedDestinationsSeeder is the optional extension implemented by proxies
// whose destination rules (the MySQL ports, the loopback ports a recording
// reached, the destinations recorded speaking HTTP/2) can be told the stored
// set's recorded destinations: the first mock of each that the agent keeps
// on disk. Optional in the same style as StatementCatalogSeeder: an agent
// whose proxy lacks it does not seed, and those rules then read only what is
// staged, as before.
type RecordedDestinationsSeeder interface {
	SeedRecordedDestinations(mocks []*models.Mock)
}

// RecordedHTTP1DestinationsSeeder is the optional extension implemented by
// proxies whose ALPN decision can be told the stored set's recorded HTTP/1
// destinations (first mock per host+port across the whole set) so an
// HTTP/1-only host on a port shared with HTTP/2 mocks stays on HTTP/1 across
// every window of the set.
type RecordedHTTP1DestinationsSeeder interface {
	SeedRecordedHTTP1Destinations(mocks []*models.Mock)
}

// RecordedWindowsSeeder is the optional extension implemented by proxies whose
// mock manager can be told the recorded window of every test of the set being
// staged (models.MockFilterParams.RecordedWindows). Optional in the same style
// as StartupCutoffSeeder: an agent whose proxy lacks it does not seed, and
// consumers then release everything at once, the pre-existing behaviour.
type RecordedWindowsSeeder interface {
	SeedRecordedWindows(ws []models.TestWindow)
}

// ConsumedRewindsSeeder is the optional extension implemented by proxies whose
// mock manager counts the passes a replay starts over its set
// (integrations.WindowRewindCounter): SeedConsumedRewinds hands it, before the
// call's window is set, how many times keploy test rewound the set's consumed
// history for a retry cycle (models.MockFilterParams.ConsumedRewinds), so a
// retry cycle that starts at the window the last one ended in starts a pass
// too, and starts a new pass of the manager's once-claims
// (integrations.MockMemDb.ClaimOnce), under exact serving as well. An agent
// whose proxy lacks it counts a pass only where a window start went back, as
// before, and its once-claims last the whole staging.
type ConsumedRewindsSeeder interface {
	SeedConsumedRewinds(n uint64)
}

// RunPlaceSeeder is the optional extension implemented by proxies that hold
// an answer's write until the replay's run reaches its recorded place
// (integrations.RunPlacer), for a replay that seeds no recorded windows
// (keploy mock replay with the proven switch off): SeedRunPlaceWindows gives
// the run's place the set's recorded test windows, and ReachRunTest moves it
// at each test's begin (open) and end. An agent whose proxy lacks it writes
// every answer at once, as before.
type RunPlaceSeeder interface {
	SeedRunPlaceWindows(ws []models.TestWindow)
	ReachRunTest(test string, open bool)
}

// RunSetEnder is the optional extension implemented by proxies that hold an
// answer's write until the replay's run reaches its recorded place
// (integrations.RunPlacer): EndRunSet moves the run's place to the set's
// end, at keploy test's read of a set's end (models.SetEndRead), before that
// read settles the application's calls, so the read settles and takes the
// calls the answers written then make. An agent whose proxy lacks it ends
// those holds at the next set's staging or at the store's close.
type RunSetEnder interface {
	EndRunSet()
}

// BackgroundRecordingsSeeder is the optional extension implemented by proxies
// whose mock manager can be handed the set's background recordings as it is
// staged (models.MockFilterParams.BackgroundMocks), read-only, each with its
// recorded span, for a parser to tell a miss is one more run of one of them
// (integrations.BackgroundRecordingReader). An agent whose proxy lacks it
// seeds nothing, and every miss stays its test's, as before. nil clears the
// previous set's.
type BackgroundRecordingsSeeder interface {
	SeedBackgroundRecordings(recs []models.BackgroundRecording)
}

// StatefulCursorResetter is the optional extension implemented by proxies whose
// mock manager keeps per-request cursors for stateful dependency replay (serving
// successive recorded responses in record order). The agent calls it once per
// test-set, on the staging call, so a stateful sequence replays from its first
// recorded response in each test-set rather than carrying a cursor across sets.
// Optional in the same style as StartupCutoffSeeder: a proxy that lacks it is a
// no-op (a proxy without stateful cursors has nothing to reset).
type StatefulCursorResetter interface {
	ResetStatefulCursors()
}

// VariableResetter is the optional extension implemented by proxies whose mock
// manager keeps the test variables a replay binds (package variables). Under
// the proven switch the agent calls it when a scope begins: on the staging call
// of a test-set, and at the begin of each test of keploy mock replay. A proxy
// that lacks it follows no variables, so it has none to forget.
type VariableResetter interface {
	ResetVariables()
}

// TestRequestTaker is the optional extension implemented by proxies whose
// learn step reads a keploy test case's own request (models.TestRequest): the
// agent hands it the request the filter that opens the test case carries,
// before the test case's mocks go live (nil: the filter carried none, as a
// keploy older than its agent sends it). Under the proven switch the learn
// step reads it as the test's earliest place. A proxy that lacks it
// reads none.
//
// BeginTestCaseCapture and ContinueTestCaseCapture open the capture window of
// a test keploy test opens, as BeginTestErrorCapture and
// ContinueTestErrorCapture do, and in the same step begin the learn step's
// test awaiting its request, which its opening filter brings: until
// TakeTestRequest gives it, a call that reads the test's places waits for it,
// so the learn step's verdict on a call does not hang on whether the call
// came before the filter or after it. The agent calls one as keploy test
// opens the test's capture window.
type TestRequestTaker interface {
	BeginTestCaseCapture()
	ContinueTestCaseCapture()
	TakeTestRequest(req *models.TestRequest)
}

// ActiveWindowCloser is the optional extension implemented by proxies that can
// close the currently active per-test mock window in non-exact mode as soon as
// a test's simulated request returns, emptying the per-test pool while keeping
// session/connection and startup pools intact so post-response tails cannot
// consume test N's mocks or bleed into test N+1.
type ActiveWindowCloser interface {
	CloseActiveTestWindow(testName string)
}

// AbsentPropagatedHeadersSetter is the optional extension implemented by
// proxies whose mock manager holds the open test's absent propagated header
// values (MockFilterParams.AbsentPropagatedHeaders). Every accepted filter call
// replaces the active map (installing nil whenever a filter opens no test).
type AbsentPropagatedHeadersSetter interface {
	SetOpenTestAbsentPropagated(headers map[string]string)
}

// AbsentAgentHeadersSetter is the optional extension implemented by proxies
// whose mock manager holds all three open-test absent agent-header excusal sets
// (propagated, hop-minted, and key-only minted agent keys) and replaces them
// atomically on every accepted filter call.
type AbsentAgentHeadersSetter interface {
	SetOpenTestAbsentAgentHeaders(propagated, hopMinted map[string]string, mintedKeys []string)
}

// AbsentHeaderNamesSetter is the optional extension implemented by proxies
// whose mock manager atomically installs the open test ID and per-test
// ExcusedAbsentHeaderNames alongside the Rule 1 absent agent-header sets.
// Kept separate from AbsentAgentHeadersSetter so existing enterprise proxies
// keep compiling without immediate changes.
type AbsentHeaderNamesSetter interface {
	SetOpenTestAbsentHeaderNames(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string)
}

// AbsentHeaderKeysToleratorSetter is the optional extension implemented by
// proxies whose mock manager atomically installs the open test's absent-header
// rules together with TolerateAbsentHeaderKeys (the Pass-1 guarded absent-key
// fallback tier). Kept separate from AbsentHeaderNamesSetter so existing
// proxies keep compiling without immediate changes.
type AbsentHeaderKeysToleratorSetter interface {
	SetOpenTestAbsentHeaderRules(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string, tolerateAbsentKeys bool)
}

// ExplicitWorkerStartupSetter is the optional extension implemented by proxies
// whose mock manager records the mock names explicitly listed in
// Mapping.Worker and Mapping.Startup on staging so the Pass-1 guarded
// absent-header fallback tier can admit them while excluding unnamed
// lifetime-less session mocks.
type ExplicitWorkerStartupSetter interface {
	SetExplicitWorkerStartupMocks(names []string)
}

// ExcusedAbsentHeaderNamesReader is the optional extension implemented by
// proxies whose mock manager records per-test-ID absent-header-name excusals
// (from the per-test list or the requestheader bucket) at excusal time.
type ExcusedAbsentHeaderNamesReader interface {
	DrainExcusedAbsentHeaderNames(testID string) []models.ExcusedAbsentHeader
}

// ClientTestsReader is the optional extension implemented by proxies whose
// learn step reads keploy mock's tests as a test harness's client tests
// (learn.Tracker.SetClientTests): ClientTests reports whether it does, which
// the agent of a keploy mock session answers the session's MockOutgoing
// with (models.ClientTestsReadHeader). A proxy that lacks it reads none so.
type ClientTestsReader interface {
	ClientTests() bool
}

// RecordedBeginTaker is the optional extension implemented by proxies whose
// learn step bounds a client test's calls by the test's begin: the agent
// gives it, as a keploy mock test begins and before the proxy opens the
// test, the instant the test began at in its recording (the one the test's
// begin moves the app's clock to), so the test's first call has a window
// on the app's clock in the recording too (learn.Tracker.RecordedBegin). A
// proxy that lacks it bounds no call so.
type RecordedBeginTaker interface {
	TakeRecordedBegin(at time.Time)
}

// ClientCasesTaker is the optional extension implemented by proxies whose
// learn step reads a client test's requests as places of its calls: the
// agent gives it, as a keploy mock test begins in the run's own window and
// after the proxy opened the test, the requests the test sent the
// application in its recording (models.ClientCase), which the requests of
// the test that reach the application this run pair with
// (learn.Tracker.SetCases, Incoming), and from which each request of the
// test that pairs with one binds the test's variables bound at it
// (models.ClientCase.Binds) before the application is given it. nil gives
// none: the requests that reach it from then give no place and bind
// nothing. A proxy that lacks it reads no client test's request.
type ClientCasesTaker interface {
	TakeClientCases(test string, cases []models.ClientCase)
}

// VariableBinder is the optional extension implemented by proxies that keep
// the test variables a replay binds: it begins a test's variables with the
// values its own request gave (false when it holds no table), and reads back
// what the test has bound.
type VariableBinder interface {
	StartVariables(given []models.VariableBinding) bool
	BoundVariables() ([]models.VariableBinding, bool)
}

// CarryOverPlanner is the optional extension implemented by proxies with a
// carry-over tier (models.RegisterCarryOver). For the window that starts at
// start it names the recorded-time range of registered per-test mocks the agent
// loads from its on-disk store beside the window's own mocks and passes in the
// filtered slice of the same SetMocksWithWindow call. ok is false when there is
// nothing to load. A proxy without it gets no lookahead load, the pre-existing
// behaviour.
type CarryOverPlanner interface {
	CarryOverLoadRange(start time.Time) (from, to time.Time, ok bool)
}

// InFlightPlanner is the optional extension of a proxy that knows the set's
// recorded test windows: for the test window that starts at start, the
// exclusive start of the gap before it. The agent loads, beside the window's
// own mocks, the per-test mocks sent in that gap and answered at or after
// start (models.WindowSchedule.InFlightInto): calls in flight when the test
// began, which are its. ok is false when there is no such gap. A proxy
// without it loads none, the pre-existing behaviour.
type InFlightPlanner interface {
	InFlightFrom(start time.Time) (from time.Time, ok bool)
}

// ExactServer is the optional extension of a proxy that serves each test its
// own mocks exactly, under the proven switch (design v14 §5.2): while a test
// is open, each of its test mocks answers at most one request, in recorded
// order, and the pool answers only protocol-phase requests; while none is,
// the current key's pool slice answers. It is the one visibility path there:
// the agent moves it at every begin and end, and nothing else narrows or
// widens what a parser is served.
// ExactWorkerServer is implemented by a proxy that serves a test set's worker
// scope under exact serving (models.Mapping.Worker): ServeExactWorker names the
// worker-scope mocks the set's run has reached the place of, cumulative. Each
// view installed after it (ServeExactTest, ServeExactPool) shows them, whether
// a test is open or not, after the open test's own; each answers at most one
// request in the staging.
type ExactWorkerServer interface {
	ServeExactWorker(names []string) error
}

// ExactWorkerSkippedServer is implemented by a proxy that serves, under
// exact serving, a worker scope part of which keploy mock replay moved there
// from the tests its gate skips (models.ScopeTableReq.SkippedReads):
// ServeExactWorkerSkipped is ServeExactWorker, with skipped those names of
// names. Each answers at most one request in the staging's windows, as the
// rest of the worker scope does, and also a request one more than the open
// test's own recordings of it, which the rest never answers.
type ExactWorkerSkippedServer interface {
	ServeExactWorkerSkipped(names, skipped []string) error
}

// ExactWorkerReusableServer is implemented by a proxy that serves, under exact
// serving, a worker scope part of which is read-only two-pass curated
// background mocks (models.CuratedBackgroundRule): ServeExactWorkerReusable is
// ServeExactWorker, with reusable those names of names that may answer any
// number of test windows in the staging without being spent on the first
// window's consume.
type ExactWorkerReusableServer interface {
	ServeExactWorkerReusable(names, reusable []string) error
}

// ExactWorkerRuleReusableServer extends ExactWorkerReusableServer to carry
// user record.workerMocks rule entries (models.IsWorkerRuleEntry) separately
// from curated-background entries: curated entries require the read-only
// curation marker and non-delivery, whereas user worker-rule entries require
// non-delivery only and still answer only exact matches.
type ExactWorkerRuleReusableServer interface {
	ServeExactWorkerReusableRules(names, curatedReusable, ruleReusable []string) error
}

// ExactWorkerAdder is implemented by a proxy that can append newly reached
// worker-scope mocks onto the current staging's cumulative worker list without
// rebuilding the previously reached entries.
type ExactWorkerAdder interface {
	AddExactWorker(names, curatedReusable, ruleReusable []string) error
}

// ExactBackgroundServer is implemented by a proxy that serves a test set's
// background (its worker scope and its pool) by the background rules under
// exact serving (models.RecordedWithS12Routing, replay.RegisterS12Serving):
// StageExactBackground opens each set's staging under the rules the set is
// served by, before the staging installs a view, so every view of the
// staging reads the set's rules; ServeExactBackground then names the set's
// pool and its whole worker scope, once its mocks are staged; any rules but
// the background rules are today's. A proxy that does not implement it serves every set by
// today's rules, and the agent says so to the replay
// (models.BackgroundRulesHeader), which then keeps today's checks.
type ExactBackgroundServer interface {
	StageExactBackground(rules string) error
	ServeExactBackground(rules string, pool, worker []string) error
}

// RecordedOfKindSetter is implemented by a proxy whose pairing (record's full
// round), and whose finder of a held call's unserved recordings
// (integrations.UnservedRecordingFinder), read, beside what is staged, the
// set's recordings of a kind the agent keeps on disk: a test's own are staged
// only as it opens. SetRecordedOfKind sets where (src visits the on-disk mocks
// of a kind, in recorded order, decoding one only as visit loads it; nil for
// none).
type RecordedOfKindSetter interface {
	SetRecordedOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error
}

// RecordedOfKindRequestsOnlySetter is implemented by a proxy that exposes an
// explicit opt-in request-only kind reader (leaving spilled response payloads
// elided on disk) for multi-recording proof/index scans.
type RecordedOfKindRequestsOnlySetter interface {
	SetRecordedOfKindRequestsOnly(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error
}

// RecordedAllSetter is implemented by a proxy whose origin index reads the
// complete staged test set across all kinds (both resident and on-disk mocks,
// each once by name, decoding on-disk mocks lazily via load; nil for none).
type RecordedAllSetter interface {
	SetRecordedAll(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error
}

// RecordedAllRequestsOnlySetter is implemented by a proxy that exposes an
// explicit opt-in request-only all-kind reader (leaving spilled response
// payloads elided on disk) for multi-recording index scans that hydrate one
// ShallowCopy at a time.
type RecordedAllRequestsOnlySetter interface {
	SetRecordedAllRequestsOnly(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error
}

// StatedKindsSetter is implemented by a proxy whose mock manager tracks which
// mock kinds in the current test set state metadata.lifetime, even when those
// mocks stay off-heap on DiskMocks during exact-staging subsetting.
type StatedKindsSetter interface {
	NoteStatedKinds(kinds map[models.Kind]bool) error
}

// PrebuiltOriginIndexSetter is implemented by a proxy that accepts a frozen
// set-wide origin index pre-built while recordings passed decoded through
// ingest, eliminating full-set disk scans on the first unknown call. Passing
// nil clears the pre-built source so the proxy falls back to RangeAllRecordedSet.
type PrebuiltOriginIndexSetter interface {
	SetPrebuiltOriginIndex(src func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState)) error
}

// InboundTestRequestSetter is implemented by a proxy that records the open
// test case's inbound request for exact-mode origin indexing (clearing it when
// req is nil).
type InboundTestRequestSetter interface {
	SetInboundTestRequest(req *models.TestRequest)
}

// RecordingTimesSetter is implemented by a proxy whose teardown bound under
// keploy mock replay (the calls a test process makes after its own last test)
// reads, beside what is staged, the times of the set's recordings the agent
// keeps on disk: a test's own are staged only as it opens, and the bound is
// the latest of them. SetRecordingTimes sets where (src visits every on-disk
// mock with its name, its place (models.PlaceOf), whether it is
// protocol-phase and its clock (models.Origin.Clock), decoding none; nil for
// none).
type RecordingTimesSetter interface {
	SetRecordingTimes(src func(visit func(name string, place time.Time, protocolPhase bool, clock string) bool) error) error
}

// RecordingSourceSetter is implemented by a proxy whose miss diagnosis under
// exact serving (a call that is a recording made elsewhere) can read, beside
// what is staged, the set's recordings the agent keeps on disk: a test's own
// are staged only as it opens, so a call made before its test would find
// none. SetRecordingSource sets where (src visits the on-disk mocks of a kind
// indexed under any of keys, models.RequestKeys, in recorded order, decoding
// one only as visit loads it; nil for none). For diagnosis only: nothing it
// reads is served.
type RecordingSourceSetter interface {
	SetRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error
}

// AppStartRecordingSourceSetter is implemented by a proxy whose exact
// app-start disk lookup (integrations.FindExactAppStartDiskMock) reads the
// staged set's on-disk mocks by request key (DiskMocks.RangeKeys) without
// enabling miss-diagnosis RecordingSource on non-exact replay paths or
// exposing the next set's source before staging commits.
type AppStartRecordingSourceSetter interface {
	SetAppStartRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error
}

// AppStartDiskSourceSetter is an optional extension of
// AppStartRecordingSourceSetter that supplies a residency-aware keyed disk
// source along with whether every recording of the staged set is indexed on
// disk (so huge resident sets avoid rebuilding a full-tree key index at app
// start while skipping non-resident per-test entries before decoding).
type AppStartDiskSourceSetter interface {
	SetAppStartDiskSource(src func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error, allStagedOnDisk bool) error
}

// RecordedBeforeSetter is implemented by a proxy whose learn step reads, as
// the earlier places of a pool recording, every recording of the staged set
// made before it (integrations.RecordedBeforeReader), the ones the agent keeps
// on disk too: a test's own are staged only as it opens. SetRecordedBefore
// sets where (src visits the on-disk mocks recorded before t, by request
// time, decoding one at a time; nil for none). Nothing it reads is served.
type RecordedBeforeSetter interface {
	SetRecordedBefore(src func(t time.Time, visit func(*models.Mock) bool) error) error
}

// RecordingKeeper is implemented by a proxy whose learn step keeps the
// staged set's recordings it reads from the agent's on-disk store decoded,
// within the set's learn budget (learn.Tracker.KeepRecording): the agent
// hands KeepRecording to the store (proxy.DiskMocks.SetRecordingKeeper), so
// its calls, each of which reads every recording of the set made before it,
// decode one once for the set, not once per call. Nothing it keeps is served.
type RecordingKeeper interface {
	KeepRecording(key string, size int64, decode func() (*models.Mock, error)) (*models.Mock, error)
}

// RecordingsReadableMarker is implemented by a proxy whose parsers read the
// whole staged set (integrations.SetFollower): MarkRecordingsReadable, called
// once the agent has set where the set's on-disk recordings are read, says they
// can all be read now.
type RecordingsReadableMarker interface {
	MarkRecordingsReadable() error
}

// LearnSetWarmer is implemented by a proxy whose learn step reads the staged
// set's recordings before its tests' calls do: WarmLearnSet, called once the
// set is staged and its on-disk recordings are set (RecordedBeforeSetter),
// starts that read in the background, in record's full round alone, and
// returns at once. Nothing it reads is served.
type LearnSetWarmer interface {
	WarmLearnSet() error
}

// LearnEndSetter is implemented by a proxy whose learn step a keploy test
// filter can end for the rest of a test set (models.MockFilterParams.
// LearnEnded): SetLearnEnded says whether it has ended. The agent sets it from
// every keploy test filter, before the filter's view goes live.
type LearnEndSetter interface {
	SetLearnEnded(ended bool) error
}

// LearnHolder is implemented by a proxy whose learn step can be held for a
// while and released, unlike LearnEndSetter's end, which lasts for the set:
// the agent holds it while a test of record's full round whose recording the
// round does not learn onto is open (models.OutgoingOptions.LearnTests).
type LearnHolder interface {
	SetLearnHeld(held bool) error
}

// KeptLearningSetter is implemented by a proxy that serves a test set's
// retry cycles the staged recordings (the pool's, the worker scope's) with
// what keploy record keeps of the set's first-cycle learning on them
// (models.MockFilterParams.Learned): SetKeptLearning puts it there, nil
// takes it off. The agent's own store carries it on the recordings it hands
// the proxy (a test's own); the staged ones are the proxy's.
type KeptLearningSetter interface {
	SetKeptLearning(l *learn.KeptLearning) error
}

type ExactServer interface {
	// ServeExactTest opens test, served exactly owned: its test mocks, in
	// recorded order. A test opened again starts with none answered.
	ServeExactTest(test string, owned []*models.Mock) error
	// ServeExactPool closes the open test, if any, and serves the pool
	// slice names of key between tests.
	ServeExactPool(key string, names []string) error
	// ExactTestOutcome is the latest test opened, open or ended, and which
	// of its test mocks have answered (in the order they did) and which have
	// not (in recorded order); final once the test stops being served. ok is
	// false when exact serving is off.
	ExactTestOutcome() (test string, consumed, unconsumed []string, ok bool)
}

// ExactTestPreSendReleaser is an optional ExactServer capability: it installs
// a test's view in a pre-send state (serving the ended test's leftovers and
// the pool until the test's request is about to be sent) and releases it with
// the request-send cutoff timestamp (reclaiming any owned recording taken
// before that cutoff).
type ExactTestPreSendReleaser interface {
	ServeExactTestPreSend(test string, owned, cands []*models.Mock, begin bool, given []models.VariableBinding, preSendKeep []string) error
	ReleaseExactTest(test string, notBefore time.Time) error
}

// ExactMatchingSetter is an optional Proxy capability: it arms or clears
// exact request matching on the proxy's mock manager without installing an
// exact view (used by keploy mock replay so parsers enforce exact matching
// while preserving scope and parallel-worker isolation), and returns the
// previous state.
type ExactMatchingSetter interface {
	SetExactMatching(on bool) bool
}

// StrictMockWindowOptOutSetter records whether the active test set opted out
// of strict mock-window containment (test.strictMockWindow: false or
// KEPLOY_STRICT_MOCK_WINDOW=0), so the shared outside-recording guard leaves
// legacy matching completely untouched.
type StrictMockWindowOptOutSetter interface {
	SetStrictMockWindowOptedOut(optedOut bool)
}

// MockModeSetter records whether the active agent session is running in
// keploy mock replay mode (config.Agent.MockMode == true) vs keploy test.
type MockModeSetter interface {
	SetMockMode(on bool)
}

// ExactSkippedReadsReader is an optional ExactServer capability:
// ExactTestSkippedReads is the latest test opened, open or ended, as
// ExactTestOutcome names it, and the reads of the tests the replay's gate
// skips, moved to the worker scope (ExactWorkerSkippedServer), that
// answered a call in its window, in the order they did; final once the test
// stops being served. A replay that never loads the skipped tests'
// recordings has no answer for those calls. test is "" when no test has
// been opened.
type ExactSkippedReadsReader interface {
	ExactTestSkippedReads() (test string, reads []string)
}

// ExactTestServedReader is an optional ExactServer capability: ExactTestServed
// is the test whose view is in force now, "" when none is (the pool is
// served: before a set's first test, or after a test ended). Unlike
// ExactTestOutcome, it never names a test that has ended.
type ExactTestServedReader interface {
	ExactTestServed() string
}

// ExactTestInstallReader is an optional ExactServer capability of a proxy
// whose parsers mark each call's round (models.MissMark): ExactTestInstalled
// is the staging and the round's boundary count the view in force was
// installed at, when it is test's view (ok false otherwise). A test's end
// tells by them whether a miss was marked before that test's view was
// installed, however late its call was decided.
type ExactTestInstallReader interface {
	ExactTestInstalled(test string) (epoch, bounds uint64, ok bool)
}

// ExactTestOpener is an optional ExactServer capability of a proxy that keeps
// the test variables a replay binds (VariableBinder): OpenExactTest opens test
// as ServeExactTest does, and begins its variables with given bound in the
// same step, so no call its mocks answer binds before them. Begun after the
// test opened, a call its own mock answers between the two binds in no scope
// of the test's: before a set's first test, in the run's, which every later
// test of the set reads.
type ExactTestOpener interface {
	OpenExactTest(test string, owned []*models.Mock, given []models.VariableBinding) error
}

// ExactTestGiver is an optional ExactServer capability of a proxy that keeps
// the test variables a replay binds: GiveExactTest binds b, a value the open
// test gave (POST /agent/scope/given), as a given variable of test's scope
// (variables.Table.Give). It refuses when test is not the test served, or
// when b's name is bound already.
type ExactTestGiver interface {
	GiveExactTest(test string, b models.VariableBinding) error
}

// ExactTestAnswerer is an optional ExactServer capability of a proxy that
// keeps the test variables a replay binds: AnswerAsRecordedAtOpen names, for
// the scope of test's variables to begin with as test opens next, the run's
// variables test receives from earlier tests only in answers
// (models.ScopeNeed.Answers), which this replay did not run before it. While
// one is not bound in that scope, its answer places are answered with its
// recorded value; a call that sends it at a request place misses as when
// nothing names it. The next call replaces them, and an open of another test
// drops them. A proxy that lacks it cannot answer them so: the agent sets the
// test aside instead.
type ExactTestAnswerer interface {
	AnswerAsRecordedAtOpen(test string, names []string) error
}

// AppClockSetter is an optional proxy capability: SetAppClock hands the
// proxy how to read the app's clock at a real instant, as the agent's hooks
// move it (a time-freeze; false where they cannot tell), so that the
// parsers' learn steps read a call's clock reads in its own window
// (learn.Tracker.CallWindow).
type AppClockSetter interface {
	SetAppClock(f func(real time.Time) (time.Time, bool))
}

// BackgroundClockSetter is an optional proxy capability: with the proven
// switch off, SetBackgroundClock hands the proxy how to read the app's clock
// at a real instant (false where the hooks cannot tell; nil for none), for
// the check that a call no recording answered is one more run of the set's
// background work alone (learn.CallSpanOf, learn.ServeClock). The learn
// step reads no clock with the switch off, and is handed none here.
type BackgroundClockSetter interface {
	SetBackgroundClock(f func(real time.Time) (time.Time, bool))
}

// AppClockRunSetter is an optional proxy capability, beside AppClockSetter:
// SetAppClockRun makes the learn step read, through f, the real instant
// from which the app's clock has run as one to a real instant, as the
// agent's hooks moved it (learn.Tracker.SetAppClockRun); nil for none.
type AppClockRunSetter interface {
	SetAppClockRun(f func(real time.Time) (time.Time, bool))
}

// AppClockShownSetter is an optional proxy capability, beside
// AppClockRunSetter: SetAppClockShown makes the background check read,
// through f, what the app's clock showed between two real instants, as the
// agent's hooks moved it (learn.Tracker.SetAppClockShown); nil for none.
type AppClockShownSetter interface {
	SetAppClockShown(f func(from, to time.Time) ([]learn.Span, bool))
}

// TestClockShownSetter is an optional proxy capability, beside
// AppClockShownSetter: SetTestClockShown makes the learn tracker read,
// through f, what the test process's patched clock showed between two real
// instants (learn.Tracker.SetTestClockShown); nil where the test binary does
// not run on keploy's patched clock.
type TestClockShownSetter interface {
	SetTestClockShown(f func(from, to time.Time) ([]learn.Span, bool))
}

// PoolNamesSetter is an optional ExactServer capability: SetPoolNames hands the
// proxy the names the replay's scope table puts in a pool slice, of every key,
// so that the parsers' learn steps can tell the pool's mocks from a test's
// where the replay sends no recorded test windows (keploy mock replay):
// integrations.PoolMembership. owners is, of the same table, the key of the
// test process whose tests list each mock ("" where no one key is known),
// which bounds each process's teardown, the calls it makes after its own last
// test. tests is the table itself (test ID -> the mocks it lists), which
// tells the run of a test's recording on no clock, and so the clock it
// bounds the teardown of.
type PoolNamesSetter interface {
	SetPoolNames(names []string, owners map[string]string, tests map[string][]string) error
}

// PoolTrailsSetter is implemented by a proxy whose learn step reads a
// worker-scope call that trails an earlier test in that test's scope
// (integrations.TrailedTests): SetPoolTrails installs, of keploy mock
// replay's scope table under the proven switch, the test each worker-scope
// recording trails (models.ScopeTableReq.Trails), with the table's tests
// (PoolNamesSetter).
type PoolTrailsSetter interface {
	SetPoolTrails(trails map[string]string) error
}

// PoolSeriesSetter is implemented by a proxy that serves a series of
// worker-scope recordings a declared rule placed: SetPoolSeries installs, of
// keploy mock replay's scope table under the proven switch, each series'
// recordings in placement order (models.ScopeTableReq.Series).
type PoolSeriesSetter interface {
	SetPoolSeries(series map[string][]string) error
}

// PoolOnceSetter is implemented by a proxy that serves a series of
// worker-scope recordings once in a run: SetPoolOnce installs, of keploy
// mock replay's scope table under the proven switch, the series whose
// recordings each answer once, in a window or between tests, and never
// again (models.ScopeTableReq.Once).
type PoolOnceSetter interface {
	SetPoolOnce(once []string) error
}

// PoolSourcesSetter is implemented by a proxy whose learn step decides a
// field by the source a rule declared in keploy.yml gives it
// (integrations.DeclaredSourcesOf): SetPoolSources installs, of keploy mock
// replay's scope table under the proven switch, by recording name, the
// sources of its request's fields (models.ScopeTableReq.Sources).
type PoolSourcesSetter interface {
	SetPoolSources(sources map[string][]models.DeclaredSource) error
}

// PoolTimeFormSetter is implemented by a proxy whose learn step can check a
// changed time by its form alone (the time default, learn.Input.TimeForm):
// SetPoolTimeForm installs, of keploy mock replay's scope table under the
// proven switch, whether it does (models.ScopeTableReq.TimeForm).
type PoolTimeFormSetter interface {
	SetPoolTimeForm(on bool) error
}

// SeriesRepeatReader is implemented by a proxy that serves the series
// SetPoolSeries installs: SeriesRepeats is, by series, how many calls in the
// current staging's tests its last-placed recording answered past the
// series' recorded count (models.MockStats.SeriesRepeats).
type SeriesRepeatReader interface {
	SeriesRepeats() (map[string]int64, error)
}

// ColdCacheEntry is lightweight per-key metadata for one recording read from
// disk or resident storage without decoding its body. Load decodes this single
// recording on demand and must not retain the decoded body in the store.
type ColdCacheEntry struct {
	Name         string
	RecordedAt   time.Time
	Key          string
	ColdExcluded bool
	Load         func() (*models.Mock, error)
}

// ColdCacheSource visits recordings of kind indexed under any of keys
// (models.RequestKeys) without decoding bodies; Load decodes a single
// recording on demand.
type ColdCacheSource func(kind models.Kind, keys []string, visit func(ColdCacheEntry) bool) error

// ColdCacheSourceSetter wires the set's key-indexed cold-cache metadata source
// onto the proxy (nil clears it).
type ColdCacheSourceSetter interface {
	SetColdCacheSource(src ColdCacheSource) error
}

// ColdCacheOwnersSetter installs the set's recording-to-test ownership map,
// test order, worker-scope recording names (excluded from cold-cache reads),
// and ordering mode (firstRecordedFirst=true for keploy mock replay, false for
// keploy test).
type ColdCacheOwnersSetter interface {
	SetColdCacheOwners(owners map[string]string, order []string, workers []string, firstRecordedFirst bool) error
}

// ColdCacheOwnersWithSourceSetter atomically installs the recording-to-test
// ownership map together with whether it came from an explicit mappings.yaml
// file rather than window-derived ownership.
type ColdCacheOwnersWithSourceSetter interface {
	SetColdCacheOwnersWithSource(owners map[string]string, order []string, workers []string, firstRecordedFirst bool, fromMappingFile bool) error
}

// MappingFileOwnersMarker marks whether the currently staged recording owner
// map came from an explicit mappings.yaml file rather than window-derived
// ownership.
type MappingFileOwnersMarker interface {
	SetOwnersFromMappingFile(fromFile bool) error
}

// ColdCacheProcessOwnersSetter installs per-recording process ownership
// (covering both test-owned and per-process pool/startup recordings) so
// ColdCacheReadPool isolates processes without cross-process leakage.
type ColdCacheProcessOwnersSetter interface {
	SetColdCacheProcessOwners(owners map[string]string) error
}

// ColdCacheStatsReader reads the unbounded set of recording names that
// answered cold-cache READs (for --remove-unused-mocks) and the deduplicated
// notices for the current set.
type ColdCacheStatsReader interface {
	ColdCacheStats() (served []string, notices []models.ColdCacheNotice, err error)
}

// ColdCacheCrossTestReader is an optional capability on a proxy reporting
// per-test cross-test cold-cache READ hits (ServingTest != OwnerTest) for the
// current set.
type ColdCacheCrossTestReader interface {
	ColdCacheCrossTestHits() ([]models.ColdCacheNotice, error)
}

// MockActivityReader is implemented by a proxy that reports a non-draining
// live snapshot of outbound mock activity for /agent/mock/stats: total mocks
// served (consumed), total mock misses observed (missed), and outbound calls
// currently in flight (inFlight) when inFlightCounted is true.
type MockActivityReader interface {
	MockActivity() (consumed, missed, inFlight int, inFlightCounted bool)
}

// ExactAheadServer is an optional ExactServer capability: ServeExactPoolAhead
// is ServeExactPool that also answers, while no test is open, the next test's
// mocks that were in flight when it began (ahead, models.ExactServing.Ahead),
// each at most once, as that test's: one answered so counts as answered when
// that test opens (ServeExactTest).
type ExactAheadServer interface {
	ServeExactPoolAhead(key string, names []string, ahead []*models.Mock) error
}

// ExactTrailingPoolServer is an optional ExactServer capability:
// ServeExactPoolWithTrailing serves the pool, ahead, and the ended test's
// trailing recordings in a separate list next to ahead so parsers never mix
// ended-test recordings into ahead or mark-based fallback.
type ExactTrailingPoolServer interface {
	ServeExactPoolWithTrailing(key string, names []string, ahead, trailing []*models.Mock) error
}

// ExactConcurrentServer is an optional ExactServer capability: it opens a test
// that shares recordings with the tests whose requests were open beside its
// own at record time (models.ExactServing.Concurrent, keploy record's full
// round): after owned, cands answer, each at most once in the staging, for
// whichever of those tests makes its call first, never required of the test,
// and never learned against (a parser's learn step refuses a call closest to
// one: another of those tests may have made it). OpenExactTestConcurrent opens
// it so and begins its variables with given bound in the same step, as
// ExactTestOpener does. An agent whose proxy has it says so on /storemocks
// (models.ExactConcurrentHeader).
type ExactConcurrentServer interface {
	ServeExactTestConcurrent(test string, owned, cands []*models.Mock) error
	OpenExactTestConcurrent(test string, owned, cands []*models.Mock, given []models.VariableBinding) error
}

// ExactKeyRestarter is an optional ExactServer capability: it starts a claim
// key's calls outside every test afresh, for a test process that claims the
// key again (a re-run is a new scope): the recordings of names, the key's
// pool slice, consumed outside every test answer again, and the key's
// stateful cursors start over.
type ExactKeyRestarter interface {
	RestartExactKey(key string, names []string) error
}

// InstanceServer is an optional ExactServer capability of a proxy that serves
// each test worker of a replay (the kernel's instance stamp on each of its
// connections, structs.DestInfo.Instance) from a mock manager of the
// worker's own, staged as the run's is: ServeInstance starts serving worker
// inst and returns how the agent serves its tests there (the ExactServer
// capabilities above, on inst's manager alone). From then until the next
// session, a connection from no worker, or from a worker that is not served
// (StopServingInstance, or never begun), is refused before anything answers
// it.
type InstanceServer interface {
	ServeInstance(inst uint32) (ExactServer, error)
	StopServingInstance(inst uint32) error
}

// TestWindowNoter is an optional Proxy capability: the agent tells it each
// test window it opens and closes (models.ScopeWindow.Seq), so its consumed
// read says, of each mock, every test window it answered in
// (models.MockState.AnsweredIn). A proxy without it reports none, and the
// agent gives its windows no Seq.
type TestWindowNoter interface {
	OpenTestWindow(seq uint64)
	CloseTestWindow(seq uint64)
}

// StartupPhaseEnder is an optional capability of a proxy: it is told that a
// test began (the agent's scope begin), so that its startup line counts no
// call of a test.
type StartupPhaseEnder interface {
	EndStartupPhase()
}

// ScopeStager is an optional Proxy capability: it stages the pool of a test
// of keploy mock replay that its harness began (open) or ended (!open) without
// a worker pid, with the proven switch off. Such a test is served the mocks
// its mapping names, so its window has no recorded-time bounds; it is open
// while the test runs. Between tests the pool is served as before the first
// test, less every per-test mock served while a test was open, which the
// proxy leaves out. A proxy without it is staged through WindowedProxy with
// the models.BaseTime sentinel, which opens no window, so its tier-aware
// parsers answer a test's calls from the startup tier, which then holds the
// test's mocks and the reusable tier.
type ScopeStager interface {
	SetScopeMocks(ctx context.Context, filtered, unFiltered []*models.Mock, open bool) error
}

// ScopeReplacedStager is an optional ScopeStager extension that receives the
// exact set of sources replaced by the open test's own derived mocks (computed
// before any other test's carry-over mocks are appended to filtered).
type ScopeReplacedStager interface {
	SetScopeMocksWithReplaced(ctx context.Context, filtered, unFiltered []*models.Mock, open bool, replaced map[string]struct{}) error
}

// ScopeOpenTestSetter is an optional Proxy capability that records the active
// test ID for a stageScope open/close cycle so tests with zero own recordings
// preserve their identity for cold-cache lookups.
type ScopeOpenTestSetter interface {
	SetScopeOpenTest(test string)
}

type WindowedProxy interface {
	// SetMocksWithWindow atomically replaces mocks AND publishes the active
	// outer-test [req,res] window.
	SetMocksWithWindow(ctx context.Context, filtered, unFiltered []*models.Mock, start, end time.Time) error
}

// WindowedTestOpener is an optional WindowedProxy capability of a proxy that
// keeps the test variables a replay binds (VariableBinder):
// OpenTestWithWindow stages a test's window as SetMocksWithWindow does, and
// begins the test's variables with given bound in the same step, as
// ExactTestOpener opens a test under exact serving.
type WindowedTestOpener interface {
	OpenTestWithWindow(ctx context.Context, filtered, unFiltered []*models.Mock, start, end time.Time, given []models.VariableBinding) error
}

// ErrUnfilteredNotRetained is returned by UnfilteredRetainingWindowedProxy
// methods when the proxy cannot safely retain its already-staged unfiltered
// tier under its staging lock (for example, a concurrent DeleteUnFilteredMock,
// ResetForReplaySession, worker manager invalidation, or lax session promotion
// raced after CanRetainUnfiltered). The proxy leaves its trees, window, and
// variable state untouched so the caller can fall back to full staging.
var ErrUnfilteredNotRetained = errors.New("unfiltered tier cannot be retained")

// UnfilteredRetainingWindowedProxy is an optional WindowedProxy extension that
// replaces the per-test and startup tiers for a new test window while keeping
// the already-staged unfiltered (session/connection) tier in place, avoiding
// reloading, copying, and rebuilding the unfiltered trees on every test when
// the unfiltered pool has not changed across windows.
type UnfilteredRetainingWindowedProxy interface {
	SetFilteredMocksWithWindow(ctx context.Context, filtered []*models.Mock, start, end time.Time) error
	OpenTestFilteredWithWindow(ctx context.Context, filtered []*models.Mock, start, end time.Time, given []models.VariableBinding) error
	CanRetainUnfiltered() bool
}

// MappingUnfilteredRetainingWindowedProxy is an optional extension of
// UnfilteredRetainingWindowedProxy for mapping-mode (pass-2) replay. It retains
// the already-staged unfiltered tier across tests and updates TestModeInfo.IsFiltered
// only for names leaving or joining mockMapping in O(|prev|+|next|), avoiding
// per-test LoadAll, whole-pool sorting, and unfiltered tree rebuilds.
type MappingUnfilteredRetainingWindowedProxy interface {
	UnfilteredRetainingWindowedProxy
	SetFilteredMocksWithMappingWindow(ctx context.Context, filtered []*models.Mock, mockMapping []string, start, end time.Time) error
	OpenTestFilteredWithMappingWindow(ctx context.Context, filtered []*models.Mock, mockMapping []string, start, end time.Time, given []models.VariableBinding) error
}

// ErrStartupNotRetained is returned by StartupRetainingWindowedProxy methods
// when the proxy cannot safely retain its already-staged startup tier under
// its staging lock (for example, a set boundary, cutoff change, or worker
// manager invalidation raced after CanRetainStartup). The proxy leaves its
// trees, window, and variable state untouched so the caller can fall back to
// reloading the startup band.
var ErrStartupNotRetained = errors.New("startup tier cannot be retained")

// StartupRetainingWindowedProxy is an optional WindowedProxy extension that
// retains the already-staged startup tier across per-test windows under strict
// timestamp filtering when firstWindowStart is unchanged, avoiding repeated
// disk.LoadBefore reads and startup tree rebuilds on every test.
type StartupRetainingWindowedProxy interface {
	CanRetainStartup(firstWindowStart time.Time, agentOwnsConsumed bool, clientConsumed map[string]models.MockState) bool
	SetMocksWithWindowRetainingStartup(ctx context.Context, filtered, unFiltered []*models.Mock, start, end time.Time, retainUnfiltered bool) error
	OpenTestWithWindowRetainingStartup(ctx context.Context, filtered, unFiltered []*models.Mock, start, end time.Time, given []models.VariableBinding, retainUnfiltered bool) error
}

// AsyncMockLoader is an optional Proxy capability. The agent hands the proxy
// the COMPLETE async-mock corpus exactly once (at mock-store time) so the
// async engine can build its per-lane ordered streams. Proxies without async
// support simply don't implement it.
type AsyncMockLoader interface {
	LoadAsyncMocks(mocks []*models.Mock)
}

// FirstWindowStartReader is an optional extension implemented by proxies
// that can report the earliest test window start observed by their
// underlying MockManager. Consumed by the agent's tier-aware
// strictMockWindow filter to distinguish startup-init mocks (req_ts <
// firstWindowStart) from stale previous-test mocks (firstWindowStart <=
// req_ts < currentStart). Returns the zero time before the first real
// test window has landed.
//
// Callers MUST type-assert from Proxy and gracefully fall back (zero
// time = "no cutoff known, keep legacy behaviour") when the assertion
// fails — keeps third-party Proxy implementations compiling without
// the extra method.
type FirstWindowStartReader interface {
	FirstTestWindowStart() time.Time
}

// ConsumedStateReader is implemented by proxies whose mock manager keeps a
// persistent (never-drained) per-name consumption map. It lets the agent apply
// filterOutDeleted from its OWN history instead of a copy the client re-sends
// every testcase — see models.MockFilterParams.AgentOwnsConsumed.
type ConsumedStateReader interface {
	GetPersistentConsumed() map[string]models.MockState
}

// LearnedElsewhereReader is an optional Proxy extension: what record's full
// round's learn step taught recordings from calls made in other windows than
// theirs, for learning only (integrations.LearnElsewhere), one state per
// recording. None of it is consumption: GetConsumedMocks never holds it.
type LearnedElsewhereReader interface {
	LearnedElsewhere() []models.MockState
}

type IncomingProxy interface {
	Start(ctx context.Context, opts models.IncomingOptions) chan *models.TestCase
}

// IncomingOptionsReader is the optional extension of an IncomingProxy that
// says what options the recorder last started ingress with (zero before
// Start), so a capture path other than the proxy's own can filter the same
// way.
type IncomingOptionsReader interface {
	IncomingOptions() models.IncomingOptions
}

// AppListenPorter is the optional extension of an IncomingProxy that knows
// which port the app's own socket listens on for one of the app's ports. While
// recording, keploy's ingress forwarder holds the app's port and the app
// listens on the port its bind was moved to.
type AppListenPorter interface {
	AppListenPort(orig uint16) (port uint16, ok bool)
}

type ProxyOptions struct {
	// DNSIPv4Addr is the proxy IP returned by the DNS server. default is loopback address
	DNSIPv4Addr string
	// DNSIPv6Addr is the proxy IP returned by the DNS server. default is loopback address
	DNSIPv6Addr string
}

type DestInfo interface {
	Get(ctx context.Context, srcPort uint16) (*NetworkAddress, error)
	Delete(ctx context.Context, srcPort uint16) error
}

// ConnDestInfo is the optional extension of a DestInfo that names a
// connection's original destination by the application's end of it, its
// address and port, as the proxy sees the connection's remote end. The Linux
// hooks key their redirects so: an IPv4 and an IPv6 connection on the same
// local port are two connections. The proxy prefers it; Get and Delete by
// source port alone remain for hooks whose shims key by port (darwin,
// windows).
type ConnDestInfo interface {
	GetForConn(ctx context.Context, app netip.AddrPort) (*NetworkAddress, error)
	DeleteForConn(ctx context.Context, app netip.AddrPort) error
}

// AppConnEnd is how the application released its end of a connection the
// hooks redirected to the proxy, as the kernel saw the release: by its
// process while the process ran (Exiting false), or as the process exited
// (Exiting true), with the signal that ended it (Signal): the one that
// killed it, or a stop signal (SIGHUP, SIGINT, SIGQUIT, SIGTERM) another
// process sent it that it handled before it exited; 0 for a process that
// exited on its own.
type AppConnEnd struct {
	Exiting bool
	Signal  uint32
}

// ConnEndInfo is the optional extension of a DestInfo that says how the
// application released its end of a redirected connection, named as
// ConnDestInfo names it, once the proxy has read that end. It forgets what it
// read. ok is false where it holds nothing for the connection: one whose end
// came before the application released it (a shutdown(2), or the proxy's end
// first), a record the kernel's LRU evicted, or hooks that make no such
// record. A client's end the proxy reads where its DestInfo is not a
// ConnEndInfo records no fault: nothing tells the application's giving up
// from its process's exit.
type ConnEndInfo interface {
	TakeAppConnEnd(app netip.AddrPort) (end AppConnEnd, ok bool)
}

// ErrConnectingSocketGone is GetForHandshake's error when the application's
// connecting socket no longer exists: it gave up on the connection.
var ErrConnectingSocketGone = errors.New("the application's connecting socket is gone")

// HandshakeDestInfo is a DestInfo that can name a redirected connection's
// original destination while its handshake with the proxy is still in flight:
// client is the application's end of the connection and proxy the proxy's,
// as the SYN carries them. Get can only answer once the handshake completes,
// which is too late for the proxy to make connect itself fail the way the
// destination failed it (see synhold).
type HandshakeDestInfo interface {
	// CheckHandshakeLookup reports whether GetForHandshake can work here.
	CheckHandshakeLookup(ctx context.Context) error
	GetForHandshake(ctx context.Context, client, proxy netip.AddrPort) (*NetworkAddress, error)
}

type TestBenchInfo interface {
	// SendKeployPids(key models.ModeKey, pid uint32) error
	// SendKeployPorts(key models.ModeKey, port uint32) error
}

type NetworkAddress struct {
	Version  uint32
	IPv4Addr uint32
	IPv6Addr [4]uint32
	Port     uint32
	// KernelPid is the source process's kernel (root-namespace) PID for this
	// outgoing connection, captured in-kernel by the eBPF redirect program. It
	// lets the mock-serve path attribute a call to the test worker that made it
	// (per-PID scoping for parallel runners). 0 when unavailable (non-eBPF
	// platforms / lookup miss) — callers must treat 0 as "unknown, no scope".
	KernelPid uint32
	// AgentNsPid is the same process's PID in the agent's own PID namespace,
	// by which the agent finds it in its /proc (structs.DestInfo.AgentNsPid):
	// KernelPid itself for an agent in the initial namespace, another number
	// for one in a container. 0 when the eBPF redirect did not name it there:
	// a process outside the agent's namespace (with KernelPid set), or none
	// known (KernelPid 0 too).
	AgentNsPid uint32
	// Instance is the keploy instance (a test worker's, InstanceStamper) the
	// source process was in when it connected, read by the kernel at the
	// connect: 0 for none, and always 0 on hooks that stamp none.
	Instance uint32
}

// Sessions provides a thread-safe store for Session objects, keyed by ID.
// Used by the hooks packages (linux, windows, others) to track client sessions.
type Sessions struct {
	sessions sync.Map
}

func NewSessions() *Sessions {
	return &Sessions{
		sessions: sync.Map{},
	}
}

func (s *Sessions) Get(id uint64) (*Session, bool) {
	v, ok := s.sessions.Load(id)
	if !ok {
		return nil, false
	}
	return v.(*Session), true
}

func (s *Sessions) Set(id uint64, session *Session) {
	s.sessions.Store(id, session)
}

func (s *Sessions) Delete(id uint64) {
	s.sessions.Delete(id)
}

type Session struct {
	ID   uint64
	Mode models.Mode
	TC   chan<- *models.TestCase
	MC   chan<- *models.Mock
	// LogKeys is the session's key for the path tags the lines about its
	// connections name their calls by (models.LogKeySession): the one the
	// context Record or Mock was given carries, drawn as the session began.
	// nil: the process's key.
	LogKeys *models.LogKeySession
	models.OutgoingOptions
}
