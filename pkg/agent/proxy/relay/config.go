package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
)

// Default values for Config fields. Exposed so callers can reference
// them when they want to scale relative to defaults.
const (
	// DefaultPerConnCap is the default soft cap on parser-owned
	// buffered bytes per connection, in bytes. Sized to comfortably
	// hold a single large query response (postgres SELECT against a
	// table whose rows carry 96 KB+ blobs returns ~10 MB per query;
	// 8 MiB tripped per_conn_cap drops on real /batch workloads — see
	// keploy/integrations#188). 64 MiB gives ~6× headroom over the
	// pathological large-blob case while keeping per-connection
	// memory bounded.
	DefaultPerConnCap int64 = 64 * 1024 * 1024 // 64 MiB

	// DefaultTeeChanBuf is the default capacity of the internal tee
	// channel. The staging channel (and the FakeConn-facing out channel)
	// hold one Chunk per slot; with DefaultForwardBuf=32 KiB this means
	// the channel cap × 32 KiB bounds the in-flight bytes the parser
	// can lag behind by before pushes start dropping with reason
	// "channel_full". 64 was too small for postgres queries returning
	// large blobs (e.g. 100 rows × 96 KB = ~10 MB per query maps to
	// ~300 chunks; the 64-slot channel filled almost immediately and
	// the recorder lost ~95% of the response, marking the mock
	// incomplete — see keploy/integrations#188 for the concurrent
	// simple-Query repro). Bumped to 1024 (≈32 MiB max staging per
	// direction) so the parser has enough room to absorb a realistic
	// large-result-set response without dropping. PerConnCap remains
	// the byte-budget enforcer for memory bounds.
	DefaultTeeChanBuf = 1024

	// DefaultConsumerStallGrace is how long the tee waits for a parser that
	// has stopped draining before giving up on the chunks it still holds.
	//
	// It bounds STALLED time, not elapsed time: the wait ends the moment the
	// parser takes anything at all, so an arbitrarily slow parser still
	// receives every chunk. And it is time the process could RUN, not wall
	// time (utils/stall): a starved process's parser cannot read either.
	// It only elapses when the parser frees nothing at all for this long,
	// which is taken as "gone" — the whole remaining queue is then abandoned
	// at once and reported, rather than the wait being re-entered per chunk.
	//
	// Exposed as [Config.ConsumerStallGrace] rather than fixed in the tee so
	// the owner picks the policy, the way net/http's Server.Shutdown takes
	// its deadline from the caller's context.
	DefaultConsumerStallGrace = 2 * time.Second

	// DefaultForwardBuf is the size of the per-iteration Read/Write
	// scratch buffer used by the forwarder goroutines.
	DefaultForwardBuf = 32 * 1024 // 32 KiB

	// DefaultHalfCloseGrace bounds how long the surviving direction may
	// sit IDLE after its peer half-closed. See [Config.HalfCloseGrace].
	//
	// Because the bound is on idle time and not on total time, it only
	// has to cover the gap before a peer STARTS answering, never the
	// length of the answer: a response that streams for ten minutes
	// re-arms the window on every chunk. 10s is generous for
	// "connection accepted, request complete, first byte not yet sent"
	// while keeping the worst case — a peer that goes silent and never
	// closes — short enough that a busy proxy is not holding file
	// descriptors and tee buffers for half a minute per connection.
	DefaultHalfCloseGrace = 10 * time.Second

	// DefaultClientHoldCap bounds how many client bytes a
	// [Config.HoldClientWrites] hold may accumulate before the relay
	// gives up on the hold and releases it — see [Config.ClientHoldCap]
	// for why the breach is handled by releasing rather than by
	// dropping the connection.
	//
	// The window a hold covers is one client message: the parser is
	// deciding, off the first chunk, whether this connection upgrades
	// to TLS. MySQL's SSLRequest is 36 bytes and its plaintext
	// HandshakeResponse is a few hundred, so 256 KiB is roughly three
	// orders of magnitude of headroom over the real traffic while
	// still bounding what one connection can pin in memory.
	DefaultClientHoldCap int64 = 256 * 1024 // 256 KiB

	// defaultDestEndDrain is how long the client's forwarder keeps
	// reading after the destination's FIN has been forwarded to the
	// client, re-armed by every chunk it reads. See
	// [Config.destEndDrain].
	defaultDestEndDrain = 250 * time.Millisecond
)

// TLSUpgradeFn performs a TLS handshake on a real net.Conn and returns
// the upgraded connection. The relay calls this once for the
// destination side and once for the client side in response to a
// [directive.KindUpgradeTLS] directive. The returned net.Conn replaces
// the relay's pointer to the original, so subsequent forwarder reads
// and writes operate on the TLS-wrapped stream.
//
// isClient=true indicates keploy is the TLS client for this side
// (i.e. handshaking against the real destination server). isClient=false
// indicates keploy is the TLS server (i.e. presenting the MITM cert to
// the real client).
//
// cfg is the *tls.Config chosen by the parser via [directive.UpgradeTLS].
// Implementations may ignore cfg on the client side and instead invoke
// a helper such as pkg/agent/proxy/tls.HandleTLSConnection which
// synthesises a cert per-ClientHello.
type TLSUpgradeFn func(ctx context.Context, conn net.Conn, isClient bool, cfg *tls.Config) (net.Conn, error)

// Config tunes a Relay. All fields are optional. Zero values resolve
// to the documented defaults at [New] time.
type Config struct {
	// Logger receives diagnostic messages. Nil is safe; a no-op
	// logger is substituted.
	Logger *zap.Logger

	// OnCaptureLoss, when set, is told of each call the relay could not
	// capture: today a TLS upgrade (STARTTLS, Postgres SSLRequest) it could
	// not make, after which the connection is not parsed. kind, what and the
	// hosts what names are as for models.CaptureLoss (captureloss.Counter's
	// Add). Nil is safe. An upgrade it refused for want of an upgrader
	// (ErrNoTLSUpgrader) is told of only once the client's bytes go through
	// raw after it: on the directive processor if they had, else on the
	// client's forwarder as it reads the first of them, before it writes them
	// on (so it must not block). A client that sends nothing more after its
	// request lost nothing, and it is not told of at all. An upgrade the relay
	// never handled because the connection ended first, upgrader or none, is
	// told of by the same rule (SettleUnhandledDirectives).
	OnCaptureLoss func(kind models.CaptureLossKind, what string, hosts ...models.LossHost)

	// OnClientHandshakeFailed, when set, is handed the error of a
	// client-side TLS upgrade that failed in its handshake (TLSUpgradeFn
	// with isClient=false), in place of the STARTTLS loss OnCaptureLoss is
	// told of: it is a client-side handshake with keploy's proxy like any
	// other, which the proxy tells apart -- a client that hung up, one that
	// abandoned it once keploy's certificate was out, one that rejected
	// the certificate -- rather than an upgrade keploy could not make. Not
	// called once ctx is done. Nil keeps the STARTTLS loss.
	OnClientHandshakeFailed func(ctx context.Context, err error)

	// PerConnCap is the soft cap on parser-owned buffered bytes.
	// When the number of bytes currently sitting in the tee channel
	// (i.e. read from the socket but not yet consumed by the parser)
	// plus the incoming chunk size would exceed this, the tee is
	// dropped and OnMarkMockIncomplete is called with "per_conn_cap".
	// The forward itself still proceeds.
	//
	// Zero (or negative) resolves to DefaultPerConnCap.
	PerConnCap int64

	// TeeChanBuf is the capacity of the internal tee channel. When
	// the channel is full the tee is dropped with reason
	// "channel_full". Zero resolves to DefaultTeeChanBuf.
	TeeChanBuf int

	// ConsumerStallGrace bounds how long the tee waits on a parser that has
	// stopped draining before abandoning the chunks it still holds. Zero
	// resolves to [DefaultConsumerStallGrace]. See that constant for why the
	// bound is on stalled time rather than total teardown time.
	//
	// The default suits every workload we have measured: the bound is only
	// consulted AFTER close(), on a connection whose parser has stopped
	// draining a full out channel, so waiting longer rarely recovers
	// anything — the parser is usually not coming back. It is a field
	// rather than a package constant so the owner picks the policy, in the
	// spirit of net/http's Server.Shutdown taking its deadline from the
	// caller: tests shorten it, and operators can override it through
	// config.Record.RecordBuffer.ConsumerStallGrace (keploy.yml), the
	// hidden --consumer-stall-grace flag, or
	// KEPLOY_RECORD_CONSUMER_STALL_GRACE. Values GREATER THAN ZERO are
	// clamped to a safe range by clampConsumerStallGrace in
	// pkg/agent/proxy/proxy.go; zero and negative are passed through
	// untouched so the default above applies.
	ConsumerStallGrace time.Duration
	// stallClock measures ConsumerStallGrace (stall.Meter); nil is the
	// process's own runnable clock. Tests set it to drive the window.
	stallClock stall.Clock
	// readClock is the clock a forwarder takes a chunk's read stamp from
	// when its socket reports none (nil: time.Now). Tests set it to see the
	// forwarder's hand at the moment the stamp is taken.
	readClock func() time.Time
	// beforeTee, when set, runs on a forwarder after it has written a chunk
	// on and before it tees it. Tests set it to hold one direction's tee
	// back, so the other direction's later capture is teed first.
	beforeTee func(fakeconn.Direction)

	// ReaderLag, when positive, delivers each captured chunk to its parser
	// no earlier than this long after the relay read it: the parser then runs
	// that far behind the traffic, as a starved agent's does, while the
	// application's bytes are forwarded as fast as ever. It exists to make
	// capture lag deterministic in end-to-end tests (the proxy sets it from
	// KEPLOY_DEBUG_PARSER_LAG); zero, the default, adds nothing.
	ReaderLag time.Duration

	// ForwardBuf is the size of the per-iteration scratch buffer
	// used by forwarder Reads. Zero resolves to DefaultForwardBuf.
	ForwardBuf int

	// TLSUpgradeFn performs TLS handshakes in response to
	// KindUpgradeTLS directives. If nil, a KindUpgradeTLS directive
	// is acked with OK=false and a wrapped ErrNoTLSUpgrader (unless
	// ProbePreambleWithoutTLSUpgrade is set and the directive requests a
	// destination preamble that declines TLS).
	TLSUpgradeFn TLSUpgradeFn

	// ProbePreambleWithoutTLSUpgrade, when true alongside a nil TLSUpgradeFn,
	// runs Step 1's destination preamble exchange before refusing the TLS
	// upgrade with ErrNoTLSUpgrader. Set only by no-CA record mode so a
	// Postgres server that declines TLS ('N') continues in cleartext and is
	// recorded, while a server that accepts TLS ('S') is refused and passed
	// through raw. When false (the default), a nil TLSUpgradeFn refuses
	// immediately before touching the destination socket.
	ProbePreambleWithoutTLSUpgrade bool

	// ClientTLSFirst swaps the order of the two handshakes performed for a
	// KindUpgradeTLS directive: client side first, destination side second.
	//
	// Default (false) is destination-first, which is what every release before
	// upstream verification existed did, and it stays the default so the
	// overwhelmingly common path keeps its exact wire timing.
	//
	// It is set only when record.upstreamTls.verify is on, and only because of
	// what the two handshakes KNOW. keploy learns the hostname the application
	// intended — its SNI — by terminating the CLIENT side; on the destination
	// side all it has is the IP:port eBPF reported. Verifying a hostname-
	// addressed upstream against that IP fails against a DNS-SAN-only
	// certificate, the supervisor falls through to raw passthrough, and the
	// mock is dropped with only a Debug log. Running the client handshake
	// first makes the real ServerName available to the destination dial.
	//
	// Safe in both orders: neither handshake depends on the other. Keploy is
	// the TLS server for one and the TLS client for the other, over two
	// separate sockets, and Step 1 has already exchanged whatever preamble
	// the protocol needs before the client sends its ClientHello (Postgres'
	// 'S'; MySQL sends its ClientHello straight after SSLRequest). Both conns
	// are still published atomically after BOTH succeed, so the failure of
	// either leaves the relay's published pointers exactly as it found them.
	//
	// It does change one thing, and only inside the opt-in: what a dest-side
	// handshake FAILURE costs. Destination-first, keploy has not touched the
	// client socket yet, so the supervisor's FallthroughToPassthrough can
	// still relay the client's withheld ClientHello to the real server and
	// the application's connection survives with its mock dropped.
	// Client-first, keploy has already terminated TLS with the application,
	// so there is no cleartext stream left to pass through and the connection
	// is closed instead. That is the honest outcome of asking keploy to
	// authenticate an upstream that does not authenticate: it is LOUD rather
	// than a silently missing mock, it matches what the application's own
	// strict TLS config would have done, and it is reachable only when the
	// operator has explicitly set record.upstreamTls.verify. With the flag at
	// its default the field is false and none of this applies.
	ClientTLSFirst bool

	// RealCertHook, if non-nil, is invoked after the V2 relay path
	// completes the upstream TLS handshake (handleUpgradeTLS), with
	// the source-port-derived connID and the DER bytes of the real
	// upstream leaf certificate. Wired by the agent to
	// cbshim.RegisterReal so the channel-binding shim can pair this
	// real cert with the MITM cert minted by CertForClient.
	//
	// Symmetric to the dialPostgresSSLUpstream → cb.RegisterReal call
	// for the legacy direct-dial postgres path; this is the
	// equivalent for the V3 parser path that drives upstream TLS
	// through the supervisor relay instead.
	RealCertHook func(connID string, realCertDER []byte, sigAlgo x509.SignatureAlgorithm)

	// BumpActivity is invoked after every successful forward. The
	// supervisor's activity watchdog uses this to distinguish "parser
	// hung with traffic still flowing" from "whole connection is
	// idle". Nil is safe.
	BumpActivity func()

	// OnCarried is told of each chunk the forwarder hands to the tee, on
	// that forwarder, or, for destination chunks written to a client after
	// its FIN, which wait for the client's answer (client_took.go), on the
	// goroutine that settles them, in order and before any later chunk of
	// that direction: its direction, when it was read (Chunk.ReadAt), and
	// whether the tee took it. through is the position just past the chunk
	// in its direction's stream, in the offsets fakeconn.FakeConn counts
	// what its reader is done with in (Consumed, ReadThrough): the reader
	// has taken the whole chunk once those reach it. When the tee refused
	// the chunk, through is where the stream already stood (the chunk moved
	// nothing). That is what tells a chunk the parser read from one it never
	// did, once the parser has stopped reading; the order in which the relay
	// and the parser get to a chunk does not (the parser can read a chunk
	// before the relay is done with it). A chunk the forwarder only stashes
	// across a pause, with no push, is not told of, nor is a destination
	// chunk the client refused (ClientStopped). It runs under the client
	// hold's lock on that path, and under the relay's own lock as it settles
	// chunks that waited, so it must not block or call back into the relay.
	// Nil is safe.
	OnCarried func(dir fakeconn.Direction, at time.Time, teed bool, through int64)

	// OnMarkMockIncomplete is invoked whenever the relay drops a
	// tee chunk (per-connection cap, desync, pause) or processes a
	// KindAbortMock directive. The reason string is the same value
	// the supervisor will record in telemetry. Nil is safe.
	OnMarkMockIncomplete func(reason string)

	// OnCaptureDesync is invoked at most once per direction, the first time
	// a chunk is dropped on that tee. It returns whether the hole costs the
	// owner's recording anything, and the tee warns of the hole only then. An
	// owner whose recording is stopping loses nothing at a hole: the
	// connection is torn down with the recording. Nil is safe, and every
	// hole is warned of.
	//
	// It is NOT a louder OnMarkMockIncomplete. That one is per-mock and the
	// next mock emitted takes it (Session.EmitMock); this one reports
	// that the connection's byte stream now has a hole, which no later mock
	// recovers from. Downstream parsers frame by length prefix, so after a
	// hole the next header is read mid-body and every subsequent frame on
	// the connection is garbage — the connection keeps carrying user traffic
	// perfectly while producing zero further mocks, and the test cases
	// recorded against it replay as match_phase=no_mocks.
	//
	// The expected implementation suppresses the test cases recorded while
	// the connection carries traffic from here on, instead of shipping them
	// mock-less (syncMock.UnrecordedConn). A parser that cannot re-align
	// (ParserCanResyncAfterGap false) is no longer fed, so the connection has
	// stopped being recorded; one that can re-aligns at some later message,
	// but when is known only once it gets there, possibly a full queue behind
	// the traffic, by when the test cases in between have been streamed.
	//
	// It is called first, on the forwarder's goroutine as the chunk is lost,
	// before the tee refuses anything after the hole, logs it, or ends a
	// stream at it (EndAtHole): an owner that stops the connection's
	// recording here stops it at the hole, before its parser can learn of
	// it. It must not block.
	OnCaptureDesync func(reason string) bool

	// OnClientChunkTeed is invoked after each successful tee of a
	// client-to-dest chunk into the parser's FakeConn. Callers wire
	// this to the supervisor's MarkPendingWork so the activity
	// watchdog can distinguish "parser has no work" (connection is
	// idle between requests) from "parser has a request in flight
	// but isn't emitting a mock" (hang candidate). Nil is safe.
	OnClientChunkTeed func()

	// PreDispatchPause, when true, makes [Relay.Run] install a pause
	// barrier BEFORE spawning the forwarder goroutines and switches
	// the forwarders into pre-dispatch mode for the duration of the
	// pause. Pre-dispatch mode differs from the standard pause in two
	// ways:
	//
	//  1. The pre-Read pause check is bypassed so the very first Read
	//     on each direction proceeds. Without this, the forwarders
	//     would park immediately at the top of their loop and the
	//     parser would never see the first chunk on its FakeConn
	//     (the tee is downstream of the Read), deadlocking on the
	//     parser's first read.
	//
	//  2. The post-Read pause check tees the chunk to the parser's
	//     FakeConn AND stashes the payload, instead of stashing only.
	//     The parser sees the bytes while the real-peer Write is
	//     deferred; the parser can inspect, decide, and release the
	//     pause via [directive.ResumePreDispatch] (which drains the
	//     stash to the real peer) or escalate to a full TLS upgrade
	//     via [directive.UpgradeTLS] (which consumes the stash
	//     directly).
	//
	// The exact use case is the Postgres SSL preamble race documented
	// in keploy/enterprise#2012: the V2 forwarder reads + writes
	// continuously, so by the time the parser sees SSLRequest on its
	// FakeConn the server may already have replied with 'S' and the
	// client may already have started its TLS ClientHello. Holding
	// writes on the destination→client direction until the parser has
	// inspected the first chunk closes the race deterministically.
	//
	// Default false preserves today's behaviour for parsers that have
	// not opted in. Most V2 parsers (http, mysql, mongo) do not need
	// pre-dispatch pause and would deadlock if they didn't issue a
	// ResumePreDispatch on entry — recordViaSupervisor only sets
	// this when the parser implements an opt-in capability method.
	PreDispatchPause bool

	// HalfCloseGrace bounds how long the relay keeps copying the
	// surviving direction after one side has half-closed (sent FIN
	// while still able to receive). Zero resolves to
	// [DefaultHalfCloseGrace]; negative disables half-close entirely and
	// restores the original behaviour of tearing both directions down
	// on the first EOF.
	//
	// A clean EOF from one side means "I have finished writing", not
	// "this connection is over". A client that does shutdown(SHUT_WR)
	// and then reads the reply — Node's socket.end(data), Python's
	// sock.shutdown(SHUT_WR), any request/EOF/response protocol — loses
	// that reply if the relay closes the other direction, and the
	// application sees its connection end before the answer arrives.
	//
	// The bound exists because the opposite risk is real too: a peer
	// that answers with neither data nor a FIN would leave the
	// surviving forwarder parked in Read forever. That is the ~60s hang
	// the unconditional teardown originally prevented, and this keeps
	// that protection while giving a well-behaved peer room to answer.
	//
	// It measures IDLE time, not total time. A total bound would cut a
	// slow response off mid-body — and silently, since the caller closes
	// the client socket once Run returns, so an EOF-delimited protocol
	// reads a truncated body as a complete one. Every forwarded chunk
	// re-arms the window.
	//
	// The destination ending first is bounded more tightly: nothing the
	// client sends after the destination's FIN can be answered, so the
	// client's direction only drains what is already on its way and ends
	// at its first quiet read (destEndDrain) rather than parking for this
	// grace.
	//
	// Operators reach it exactly like its siblings in
	// config.RecordBuffer: record.recordBuffer.halfCloseGrace in
	// keploy.yml or the hidden --half-close-grace flag.
	HalfCloseGrace time.Duration

	// HoldClientWrites, when true, stops the client→destination
	// forwarder from writing to the real destination. Bytes are still
	// read and still teed to the parser's FakeConn; only the
	// destination Write is deferred. The hold stays up until the
	// parser ends it with [directive.ReleaseClient] (which flushes
	// everything held, in read order) or [directive.UpgradeTLS] (which
	// flushes [directive.UpgradeTLSParams.ClientFlushBytes] and leaves
	// the rest to the client-side handshake).
	//
	// This exists because [PreDispatchPause] cannot express MySQL's
	// CLIENT_SSL upgrade, for two reasons:
	//
	//  1. It is all-or-nothing in TIME. The pre-dispatch pause parks
	//     the forwarders at the first chunk and ends at dispatch; the
	//     MySQL decision point is later, after the server's greeting
	//     has already round-tripped through both directions.
	//
	//  2. It is all-or-nothing in BYTES. Its TLS flush is takeStashed,
	//     the whole stash. MySQL needs a split: the 36-byte SSLRequest
	//     must reach the server (or it never switches to TLS) and the
	//     ClientHello immediately behind it must not (keploy terminates
	//     that handshake itself). Those two routinely arrive in a
	//     single read, so the split has to be by byte count.
	//
	// Without a hold, the C2D forwarder keeps running while the parser
	// decides and forwards whatever the client wrote next. That is not
	// a lost recording, it is a corrupted connection: the real server
	// parses the ClientHello as MySQL protocol, and keploy's own
	// destination handshake then runs against a desynchronised socket.
	//
	// The hold is directional. Destination→client forwarding is
	// untouched, which is what lets a server-speaks-first protocol
	// deliver its greeting while the client's reply is held.
	//
	// Default false. A parser that does not arm this sees today's
	// behaviour exactly; a parser that arms it and then never sends a
	// releasing directive wedges the connection until teardown, so the
	// dispatcher only sets it for parsers that opt in via a capability
	// method.
	HoldClientWrites bool

	// ClientHoldCap bounds the bytes a [HoldClientWrites] hold may
	// accumulate. Zero resolves to [DefaultClientHoldCap]; negative
	// disables the bound.
	//
	// On breach the relay releases the hold — flushing what it held
	// and resuming normal forwarding — rather than dropping the
	// connection, and reports "client_hold_cap" through
	// [OnMarkMockIncomplete].
	//
	// Releasing is the right failure mode because of what a breach
	// actually means. The hold covers one decision by the parser, over
	// a message measured in hundreds of bytes; reaching 256 KiB means
	// the parser is not going to answer. The client is by then blocked
	// waiting for a server reply that cannot come, because its request
	// is sitting in our stash. Flushing unwedges it: in the common
	// no-TLS case the session simply proceeds, and the only casualty
	// is the recording. Dropping the connection would take the user's
	// application down to protect a mock, which inverts the priority
	// the relay holds everywhere else — the forward path is not
	// allowed to lose to the capture path.
	ClientHoldCap int64

	// ParserCanResyncAfterGap tells the tees whether the parser on the other
	// end can re-anchor its framer after a HOLE in capture. Set by the
	// dispatcher from the parser's optional
	// [integrations.GapResyncCapable] capability.
	//
	// The default is FALSE, and that is the load-bearing choice.
	//
	// When a tee desyncs — a chunk lost to [DropPerConnCap] — the
	// connection's captured byte stream has a hole in it. The tee already says so in its own words: it logs "capture
	// dropped a chunk" at Warn (once per direction) and fires
	// [Config.OnCaptureDesync] so the owner can suppress the test cases
	// recorded over the hole. Until now it then kept pushing anyway, and a
	// length-prefix framer reading from the wrong offset does not merely
	// produce nothing: postgres read four bytes of misread row data as a
	// uint32 length and attempted a multi-gigabyte allocation.
	//
	// So false stops the feed for every parser that has not claimed
	// otherwise. Yes, that changes today's behaviour for every non-mongo
	// parser — deliberately. What it gives up is the theoretical chance that
	// a parser recovers by luck; what those parsers actually produce after a
	// hole is garbage frames, and the honest accounting is that this
	// connection's recording ended when the tee said it did. Defaulting the
	// other way would mean a parser has to know about this mechanism to be
	// protected by it, which inverts the safety: a third-party parser that
	// never heard of the capability is precisely the one least likely to
	// have a resync path.
	//
	// True is for parsers that genuinely re-anchor and therefore NEED the
	// post-hole bytes to do it — mongo/v2 detects the SeqNo discontinuity
	// and content-scans for the next validated message header. Cutting its
	// feed would strand it desynced forever, which is a regression, not a
	// fix.
	//
	// Either way the FORWARD path is untouched: the relay writes every byte
	// to the real peer before it ever offers the chunk to a tee.
	ParserCanResyncAfterGap bool

	// EndAtHole, when set and ParserCanResyncAfterGap is false, ends a
	// direction at its hole: once a tee has desynced and delivered every
	// chunk it queued before the hole, it ends its FakeConn (io.EOF), and
	// calls EndAtHole first, with the direction and the reason the chunk was
	// lost ([DropPerConnCap]). The caller wires it to
	// supervisor.Session.MarkEndedAtHole, so the parser that reaches the end
	// learns it is the hole's and not the connection's. The tee then marks
	// no mock incomplete (OnMarkMockIncomplete) for the lost chunk, nor for
	// the chunks it refuses after it ([DropDesynced]): the parser learns of
	// the hole where it is, and a mark would void whichever mock it emits
	// next, one from before the hole. OnCaptureDesync fires as before.
	//
	// Nil (the default) keeps a desynced direction's FakeConn open, fed
	// nothing, until the connection ends. Only a parser that reads each
	// direction to its own end, and tells a hole's end from the
	// connection's, may have it set ([integrations.EndAtHoleCapable]): one
	// that does not would record what the hole cut as though the connection
	// had closed there. The forward path is untouched either way, and so is
	// the relay when the parser returns: a parser's return never ends it.
	EndAtHole func(dir fakeconn.Direction, reason string)

	// ClientStopped, when set, is told once, at the first destination chunk
	// the client did not take (client_took.go): the chunk was written once a
	// look found the client's FIN at the proxy's socket, and the connection
	// then closed with nothing acknowledged since that look, as it does for a
	// client that closed its socket. The destination's stream ends there:
	// that chunk and every one after it is forwarded but not teed. It is
	// told on the goroutine that waited for the client's answer. The caller
	// wires it to supervisor.Session.MarkEndedWhereClientStopped, so a parser
	// that reaches the end of the stream in the middle of a message knows the
	// client stopped taking it there, and the destination did not cut it
	// short. It is called before the stream ends, and must not block. Nil is
	// safe.
	ClientStopped func()

	// ClientEndedBeforeDest, when set, is told once, on the destination's
	// forwarder, when a look at the client's socket, taken as that forwarder
	// reads the destination's end (its FIN or its reset), once PeerEnded is
	// told of it and before the relay forwards it to the client, finds the
	// client had ended its side by then: its FIN in, or the connection
	// closed (its reset) (client_took.go). The client ended its side before
	// the destination's end reached it, whichever of the two ends the
	// forwarders read, and so told PeerEnded of, first: on a busy host the
	// destination's forwarder can read a close the destination made on its
	// own before the client's forwarder reads a FIN that came first. A
	// client's end that comes after this look comes after the
	// destination's end was told, so PeerEnded is told of it second. It is
	// not told where the client's socket cannot be asked (off Linux, or a
	// client connection that is no TCP socket). The proxy wires it to
	// supervisor.Session.MarkClientEndedBeforeDest, so the HTTP recorder
	// judges such a call by the client's own end, never by the order the
	// two ends were read in. It is called before the stream ends, and must
	// not block. Nil is safe: no look is taken.
	ClientEndedBeforeDest func()

	// PeerEnded, when set, is told once per direction, as that direction's
	// read finds its peer ended its side: a FIN (reset false) or a reset
	// (reset true; the read failed with ECONNRESET). It is told on that
	// direction's forwarder, before the relay forwards the end to the other
	// side, so a side whose end answers the first one's is told after it,
	// and before the stream ends. An end the relay makes itself (the
	// context's, a pause, the other forwarder's teardown) and a write that
	// fails are not a peer's end, and are not told. The proxy wires it to
	// its peerEndMarker, which marks the end on the supervisor.Session
	// (MarkPeerEndedBy), so a parser whose stream ended with a call
	// unanswered knows which side ended it, and how (the HTTP recorder
	// records the upstream's fault, or the client giving up, unless the end
	// records no fault). It must not block. Nil is safe.
	PeerEnded func(dir fakeconn.Direction, reset bool)

	// ClientEndError, when set, is told at most once, as the relay ends and
	// before the streams end, of the error the client's socket gave after
	// the relay's last read of it and last write to it: the error a write
	// to the client failed with, or else the error the socket holds then
	// (SO_ERROR). It is what PeerEnded cannot say: a client that sent its
	// FIN and then reset the bytes that reached it after (client_end.go).
	// Not told when there is none, or where the client's socket cannot be
	// asked and no write to it failed. The proxy wires it to
	// supervisor.Session.MarkClientEndError. It must not block. Nil is
	// safe: the relay does not look.
	ClientEndError func(err error)

	// destEndDrain bounds how long the client's forwarder keeps reading
	// after the destination's FIN has been forwarded to the client,
	// re-armed by every chunk it reads: the destination has ended, so
	// nothing the client sends can be answered, and the only reason to
	// read on is to capture a request already on its way. It is what
	// keeps an idle pooled connection from being held for the whole
	// [Config.HalfCloseGrace] (or, before half-close, the application's
	// own read timeout) once the destination has closed. Zero resolves
	// to [defaultDestEndDrain]. Unexported: it exists so tests can widen
	// the window, not as an operator knob.
	destEndDrain time.Duration
}

// withDefaults returns a copy of cfg with zero-valued optional fields
// replaced by documented defaults. It never mutates the caller's Config.
func (c Config) withDefaults() Config {
	out := c
	if out.Logger == nil {
		out.Logger = zap.NewNop()
	}
	if out.PerConnCap <= 0 {
		out.PerConnCap = DefaultPerConnCap
	}
	if out.TeeChanBuf <= 0 {
		out.TeeChanBuf = DefaultTeeChanBuf
	}
	if out.ForwardBuf <= 0 {
		out.ForwardBuf = DefaultForwardBuf
	}
	// == 0, not <= 0: a negative HalfCloseGrace is the documented way to
	// opt out of half-close, so it must survive default resolution.
	if out.HalfCloseGrace == 0 {
		out.HalfCloseGrace = DefaultHalfCloseGrace
	}
	// == 0, not <= 0: a negative ClientHoldCap is the documented way to
	// disable the bound, so it must survive default resolution.
	if out.ClientHoldCap == 0 {
		out.ClientHoldCap = DefaultClientHoldCap
	}
	if out.destEndDrain <= 0 {
		out.destEndDrain = defaultDestEndDrain
	}
	if out.ConsumerStallGrace <= 0 {
		out.ConsumerStallGrace = DefaultConsumerStallGrace
	}
	// The two client-direction brakes are alternatives, not layers, and
	// the conflict is resolved HERE rather than in run() because run()
	// installs the pre-dispatch pause barrier before it could act on
	// the flag — clearing preDispatchActive afterwards leaves that
	// barrier up with nothing to release it, and both forwarders park
	// forever on a connection whose greeting never reaches the client.
	//
	// The hold wins. Pre-dispatch routes the client's first chunk
	// through the pause stash, which bypasses the hold's byte
	// accounting entirely (ClientHoldCap silently stops being
	// enforced), and its resume handler acks OK while leaving the hold
	// armed. See [HoldClientWrites].
	if out.HoldClientWrites && out.PreDispatchPause {
		out.PreDispatchPause = false
		out.Logger.Error("relay: HoldClientWrites and PreDispatchPause are mutually exclusive; ignoring PreDispatchPause",
			zap.String("next_step", "a parser should implement WantsClientWriteHold or WantsPreDispatchPause, never both — the hold subsumes pre-dispatch for the client direction"),
		)
	}
	if out.BumpActivity == nil {
		out.BumpActivity = func() {}
	}
	if out.OnCarried == nil {
		out.OnCarried = func(fakeconn.Direction, time.Time, bool, int64) {}
	}
	if out.OnMarkMockIncomplete == nil {
		out.OnMarkMockIncomplete = func(string) {}
	}
	return out
}
