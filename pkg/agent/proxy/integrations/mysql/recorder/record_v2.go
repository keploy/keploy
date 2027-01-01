// Package recorder records MySQL traffic from keploy's V2 chunk streams.
package recorder

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// RecordV2 is the V2 record path for MySQL. It consumes the supervisor
// Session's FakeConns (ClientStream and DestStream) and uses the
// directive channel for the CLIENT_SSL TLS upgrade. The relay is the
// sole writer to real peers; the parser never writes.
//
// The mocks it emits:
//   - A "config" mock carrying the handshake + auth exchange.
//     Recorded once at the start of the connection.
//   - A "mocks" mock per command-response pair, or a "connection" mock
//     for COM_STMT_PREPARE (prepared-statement setup is connection-
//     scoped so executes can still find it across test windows).
//
// Metadata: type, requestOperation,
// responseOperation, connID, and destAddr (when present).
//
// Timestamps:
//   - ReqTimestampMock: the FakeConn's LastReadTime() captured right
//     after the command packet finished reading. This is the ReadAt
//     of the chunk that delivered the command bytes.
//   - ResTimestampMock: the FakeConn's LastReadTime() captured right
//     after the server's final response packet finished reading. This
//     is the ReadAt of the chunk that delivered the last response byte.
//
// TLS upgrade:
//   - Parser detects an SSLRequest on ClientStream (CLIENT_SSL bit set
//     AND packet body length == 32, which is the short-form SSLRequest).
//   - Records the pre-TLS prelude mock.
//   - Sends directive.UpgradeTLS on sess.Directives with dest and client
//     TLS configs derived from sess.Opts.
//   - Blocks on sess.Acks until the relay answers, the relay ends, or the
//     parser ends (untilParserEnds: not the recording's stop). On
//     OK==true, subsequent chunks from ClientStream/DestStream are
//     plaintext; reads the re-sent HandshakeResponse41 and continues.
//   - On OK==false while the recording runs, returns the err without a
//     mark on the incomplete-mock flag (no mock is emitted after it to
//     take one); the supervisor leaves out the rest of the connection.
//   - An upgrade the relay fails at the recording's stop, or never
//     answers because it ended (it closes Acks), ends the capture at the
//     SSLRequest: RecordV2 returns nil and says nothing. Past the
//     SSLRequest the capture holds TLS records only, which no recorder
//     reads. An upgrade the relay never answered is charged by the proxy
//     (relay.SettleUnhandledDirectives) if the client's bytes went
//     through raw after the SSLRequest.
//
// Each command starts where Session.NextRequest finds it, and RecordV2 ends
// with Session.EndExchanges, however it ends: server bytes captured before the
// connection's first command (the answer to one in flight when the capture of
// a pooled connection began) are reported once, though it never reads the
// server's stream past them (a pool that sends COM_QUIT and closes).
func RecordV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session) error {
	if sess == nil {
		return errors.New("recorder: nil supervisor session")
	}
	defer sess.EndExchanges()
	if logger == nil {
		logger = sess.Logger
	}

	decodeCtx := &wire.DecodeContext{
		Mode:               models.MODE_RECORD,
		LastOp:             wire.NewLastOpMap(),
		ServerGreetings:    wire.NewGreetings(),
		PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
	}

	// The DecodeContext's internal maps key by net.Conn pointer. We use
	// the ClientStream FakeConn as the stable key for the duration of
	// the connection (pre- and post-TLS on the V2 path, since the relay
	// owns the real socket swap). After TLS upgrade we deliberately
	// re-key to a fresh *net.Conn sentinel so the post-TLS auth
	// exchange decodes with a clean LastOp.
	clientKey := sess.ClientStream
	var clientKeyNetConn net.Conn = clientKey
	decodeCtx.LastOp.Store(clientKeyNetConn, wire.RESET)

	// Post-TLS mode: this is a decrypted (uprobe) tls-* stream. Its server
	// greeting was sent in plaintext BEFORE the TLS handshake and captured on
	// the separate raw stream (stashed in TLSHandshakeStore) — there is none to
	// read off DestStream here. Route to the post-TLS handshake, which pops the
	// stashed greeting instead of reading it, then falls into the normal V2
	// command loop. (handleInitialHandshakeV2 reads the greeting off
	// DestStream, so it would misparse this stream.)
	postTLS := false
	if v, ok := ctx.Value(models.PostTLSModeKey).(bool); ok && v {
		postTLS = true
	}

	var handshake v2HandshakeResult
	var err error
	if postTLS {
		handshake, err = handlePostTLSHandshakeV2(ctx, logger, sess, decodeCtx, &clientKeyNetConn)
	} else {
		handshake, err = handleInitialHandshakeV2(ctx, logger, sess, decodeCtx, &clientKeyNetConn)
	}
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
			logger.Debug("EOF during MySQL V2 initial handshake")
			return nil
		}
		// Joined mid-stream (connection opened before recording started, e.g.
		// a pre-warmed pool): the server greeting was never captured, so the
		// connection is un-decodable. Skip it gracefully rather than failing
		// the capture. See wire.ErrServerGreetingNotFound.
		if errors.Is(err, wire.ErrServerGreetingNotFound) {
			logger.Warn("skipping MySQL connection joined mid-stream: no server greeting was captured, so it cannot be recorded. This connection was opened before recording started (e.g. a pre-warmed connection pool). To capture it, restart the application after starting the recording so its connections are re-established and captured from the greeting.")
			return nil
		}
		if ctx.Err() != nil {
			if !sess.RecordingStopping() {
				return ctx.Err()
			}
			// The recording's stop. The handshake was captured before it and
			// read on after it (a TLS connection's greeting is fetched then
			// too, and the relay's answer to a directive waited for:
			// untilParserEnds). Only two ends leave the connection out
			// with nothing said here: its streams' (returned above) and the
			// parser's own (parserEnded: its retirement, whose loss the
			// supervisor tells). Every other failure leaves it out: counted,
			// named, and spanned from its first client packet where that is
			// known (Session.ReportStoppedOn), as the exchange a lost frame
			// is in. A context's end inside err decides nothing: a fetch that
			// hit its own dial bound carries one, and is a failed fetch.
			// Before, the stop made those silent.
			if !parserEnded(ctx, sess) {
				sess.ReportStoppedOn(models.MySQL, handshake.firstCmdAt, leftOutReason(err))
			}
			return ctx.Err()
		}
		if errors.Is(err, ErrFramingLost) {
			// A first command of 16 MiB or more on a connection joined
			// mid-stream continued with a packet out of sequence: client bytes
			// were lost. Its exchange is the one the recording stops in
			// (leaveOutInFlight), from where the command began
			// (firstCmdAt), and the loss is logged as every other framing
			// loss is.
			warnFramingLost(logger, sess, "V2: mysql client packet out of sequence; the connection is no longer recorded", err)
			return leaveOutInFlight(sess, handshake.firstCmdAt, err)
		}
		utils.LogError(logger, err, "V2: failed to handle initial mysql handshake")
		return err
	}

	// A connection joined mid-stream, whose first captured client packet was a
	// command: its hold is released (handleInitialHandshakeV2), and nothing of
	// it is recorded. Past this point there is no handshake to decode and no
	// config mock for replay to match the connection by.
	if handshake.joinedCommand {
		return nil
	}

	if !handshake.skipConfigMock {
		emitMockV2(ctx, sess, handshake.req, handshake.resp, "config", handshake.requestOperation, handshake.responseOperation, handshake.reqTimestamp, handshake.resTimestamp)
	}

	// Observe-only pre-TLS handshake was stored for the decrypted stream's
	// post-TLS stitch; the rest of THIS raw stream is encrypted TLS records
	// (not decodable command traffic), so stop here.
	if handshake.preTLSStored {
		logger.Debug("V2: pre-TLS handshake stored; raw stream ends here, post-TLS capture continues on the decrypted tls-* stream")
		return nil
	}

	// The relay did not upgrade the connection, and that loses nothing
	// captured (performTLSUpgradeV2): what the stream holds past the
	// SSLRequest is TLS records no recorder reads, so the capture ends here.
	if handshake.notUpgraded {
		logger.Debug("V2: the relay did not upgrade the connection to TLS; its capture ends at the SSLRequest")
		return nil
	}

	if err := handleCommandsV2(ctx, logger, sess, decodeCtx, clientKeyNetConn, handshake.firstCmd, handshake.firstCmdRespSeq, handshake.resTimestamp); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	return nil
}

// v2HandshakeResult is what a V2 handshake read. It holds no TLS conn
// pointers: the relay owns those.
type v2HandshakeResult struct {
	req               []mysql.Request
	resp              []mysql.Response
	requestOperation  string
	responseOperation string
	reqTimestamp      time.Time
	resTimestamp      time.Time
	skipConfigMock    bool
	// preTLSStored is set when the observe-only (SkipTLSMITM) path has
	// pushed the pre-TLS server greeting + SSLRequest into
	// TLSHandshakeStore and handed the post-TLS continuation off to the
	// decrypted (tls-*) stream's handlePostTLSHandshakeV2. The caller must
	// stop after the handshake: the remaining bytes on THIS raw stream
	// are opaque TLS records, not decodable MySQL command traffic.
	preTLSStored bool
	// notUpgraded is set when the relay did not upgrade the connection to
	// TLS and that loses nothing captured (performTLSUpgradeV2). The caller
	// must stop after the handshake, recording nothing: past the SSLRequest
	// the capture holds TLS records only.
	notUpgraded bool
	// joinedCommand is set when the client's first captured packet was a
	// command (sequence id 0) rather than a handshake response: the
	// connection was authenticated before the capture began (a pooled
	// connection joined mid-stream). Its client write hold was released,
	// and the caller must stop after the handshake, recording nothing: the
	// upstream this proxy dialled is a new connection that never
	// authenticated the client, so there is no handshake to record and no
	// config mock for replay to match the connection by.
	joinedCommand bool
	// firstCmd carries a command-phase packet that the post-TLS handshake
	// (handlePostTLSHandshakeV2) had to read off ClientStream to distinguish a
	// fresh connection (HandshakeResponse41, seq>=1) from a pre-warmed pool
	// connection joined mid-stream (a command, seq==0). On the seq==0 path
	// there is no auth exchange to consume, so the already-read command is
	// handed to handleCommandsV2 as its first packet instead of being lost.
	firstCmd []byte
	// firstCmdRespSeq is the sequence id firstCmd's response starts at: 1, or
	// more when the command continued over several packets (packetChain).
	firstCmdRespSeq byte
	// firstCmdAt is when the first client packet the post-TLS handshake reads
	// began: the capture time of the chunk Session.NextRequest found it in.
	// Set before the packet is read, so it is there when reading it fails:
	// when a continuation of it was lost, the exchange the recording stops in
	// began there, not at the chunk read after the loss.
	firstCmdAt time.Time
}

// joinedMidStreamWarn is said once (rate-limited, through warnLimited) for a
// connection joined mid-stream whose first captured client packet is a
// command: it was authenticated before the capture began, so this recording
// cannot hold its handshake.
const joinedMidStreamWarn = "skipping MySQL connection joined mid-stream: its first captured client packet is a command (sequence id 0), not a handshake response, so it was authenticated before recording started (e.g. a pre-warmed connection pool)"

// wantsClientTLS reports whether pkt, a client packet read whole (header
// included), is a MySQL SSLRequest: the short form, a 32-byte body, with
// CLIENT_SSL set. That is the shape the handshake decoder turns into
// mysql.SSLRequestPacket (DecodeHandshakeResponse), and the only client packet
// the relay's client write hold is for: it is followed, with no server turn, by
// a TLS ClientHello that must not reach the server.
func wantsClientTLS(pkt []byte) bool {
	if len(pkt) != 4+32 {
		return false
	}
	return binary.LittleEndian.Uint32(pkt[4:8])&mysql.CLIENT_SSL != 0
}

// handleInitialHandshakeV2 walks the MySQL connection phase on the V2
// path: server greeting → client response (possibly SSLRequest) →
// optional TLS upgrade via directive → re-sent HandshakeResponse41 →
// auth exchange. Returns the accumulated request/response bundles plus
// request/response timestamps sampled from chunk ReadAt times.
func handleInitialHandshakeV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKeyPtr *net.Conn) (v2HandshakeResult, error) {
	res := v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}

	clientKey := *clientKeyPtr

	// A relay that holds the client's writes (Session.ClientWritesHeld) does
	// not let the server see the client's bytes until this parser releases
	// them. Read the client's first packet before the greeting then: on a
	// connection that was authenticated before the capture began (a
	// pre-warmed pool's, joined mid-stream) that packet is the next COMMAND,
	// not a handshake response, and the greeting it would wait for was sent
	// long before the capture started. Waiting for that greeting while the
	// command is held deadlocks the application: it waits for the answer, the
	// server never gets the command, and the pooled connection stays checked
	// out until the supervisor retires the parser (the hang budget) or the
	// pool gives up on it (HikariCP's "Connection is not available").
	//
	// A command is told from a handshake response by its sequence id:
	// HandshakeResponse41 and SSLRequest answer the greeting (sequence 0)
	// with sequence 1, while every command starts at 0. A held command is
	// released to the server and the connection's recording ends here, as a
	// connection joined mid-stream's does when no greeting was captured: the
	// upstream this proxy dialled is a new connection that never
	// authenticated the client, so there is no handshake to record and no
	// config mock to replay it with.
	var clientFirst []byte
	holdReleased := false
	if sess.ClientWritesHeld {
		var err error
		clientFirst, err = readPacket(logger, sess.ClientStream)
		if err != nil {
			return res, fmt.Errorf("read client handshake response: %w", err)
		}
		if len(clientFirst) >= 4 && clientFirst[3] == 0 {
			if err := releaseClientHoldV2(ctx, logger, sess); err != nil {
				return res, err
			}
			warnLimited(logger, sess, joinedMidStreamWarn, nil,
				"the client's bytes were released to the server, so user traffic is unaffected, and this connection's queries are not recorded. To capture it, restart the application after starting the recording so its connections are re-established and captured from the greeting")
			res.skipConfigMock = true
			res.joinedCommand = true
			return res, nil
		}
		// The hold is only for the CLIENT_SSL handshake: an SSLRequest and
		// the ClientHello behind it, which keploy terminates itself. A client
		// whose first packet is anything else is not starting TLS here, so
		// its bytes may go to the server now, before the greeting is read:
		// otherwise a connection whose greeting the capture missed (joined
		// mid-handshake) keeps the application waiting behind a hold that
		// nothing releases until the parser is retired.
		if !wantsClientTLS(clientFirst) {
			if err := releaseClientHoldV2(ctx, logger, sess); err != nil {
				return res, err
			}
			holdReleased = true
		}
	}

	// Read HandshakeV10 from DestStream.
	handshake, err := readPacket(logger, sess.DestStream)
	if err != nil {
		return res, fmt.Errorf("read server greeting: %w", err)
	}

	// The request timestamp of the config mock is the time the server
	// greeting arrived. Must be chunk-derived: LastReadTime
	// is non-zero because ReadPacketBuffer above succeeded, which
	// guarantees at least one chunk was consumed from the FakeConn.
	res.reqTimestamp = sess.DestStream.LastReadTime()

	handshakePkt, err := wire.DecodePayload(ctx, logger, handshake, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("decode server greeting: %w", err)
	}
	res.requestOperation = handshakePkt.Header.Type
	var serverID string
	if greeting, ok := handshakePkt.Message.(*mysql.HandshakeV10Packet); ok {
		decodeCtx.ServerCaps = greeting.CapabilityFlags
		decodeCtx.ServerMariaDBCaps = greeting.MariaDBCapabilities
		decodeCtx.ServerGreetings.Store(clientKey, greeting)
		serverID = greetingServerIdentity(greeting)
		// A live greeting is the freshest word on what this server is, for any
		// later connection to it that has to borrow one (see
		// fetchServerGreetingShared). No-op without a handshake store.
		rememberServerGreeting(ctx, sess.Opts, handshake, serverID)
	}
	pluginName, err := wire.GetPluginName(handshakePkt.Message)
	if err != nil {
		return res, fmt.Errorf("get initial plugin name: %w", err)
	}
	decodeCtx.PluginName = pluginName

	res.resp = append(res.resp, mysql.Response{PacketBundle: *handshakePkt})

	// Read the client's first response: HandshakeResponse41 OR
	// SSLRequest (short form). On a held connection it was read before the
	// greeting (see above), to tell a joined connection's command from it.
	if clientFirst == nil {
		clientFirst, err = readPacket(logger, sess.ClientStream)
		if err != nil {
			return res, fmt.Errorf("read client handshake response: %w", err)
		}
	}
	clientFirstPkt, err := wire.DecodePayload(ctx, logger, clientFirst, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("decode client handshake response: %w", err)
	}
	decodeCtx.ClientCaps = decodeCtx.ClientCapabilities
	res.req = append(res.req, mysql.Request{PacketBundle: *clientFirstPkt})

	if decodeCtx.UseSSL {
		// Observe-only capture (proxyless): there is no relay
		// that can perform a real TLS handshake for us, so we cannot
		// (and must not) send a KindUpgradeTLS directive — the
		// observe-only supervisor would reject it ("proxyless observe-only
		// capture cannot perform a TLS upgrade"), abort this stream, and
		// the pre-TLS greeting would never be stored.
		//
		// Instead, push the
		// raw server greeting + SSLRequest into TLSHandshakeStore keyed by
		// dest port, so the separately-captured, uprobe-decrypted tls-*
		// stream's handlePostTLSHandshakeV2 can pop it and reconstruct the
		// decode context for the post-TLS auth + command phase. The
		// remaining bytes on THIS raw stream are encrypted TLS records, so
		// we stop after storing (preTLSStored) rather than continuing into
		// the command phase.
		//
		// SkipTLSMITM here means "observe-only capture: there is no MITM
		// relay to drive the TLS upgrade with". In that mode the greeting +
		// SSLRequest arrived in plaintext on this raw stream and the post-TLS
		// phase is lifted separately by the uprobe (tls-*) stream, so we
		// stash the handshake and stop. When a relay IS present (SkipTLSMITM
		// is false) control falls through to the directive-based upgrade
		// below instead.
		if sess.Opts.SkipTLSMITM {
			if err := storePreTLSHandshakeV2(ctx, logger, sess, handshake, clientFirst, res.reqTimestamp, serverID); err != nil {
				return res, err
			}
			res.skipConfigMock = true
			res.preTLSStored = true
			return res, nil
		}

		// len(clientFirst) is the exact width of the SSLRequest packet
		// we just consumed, and it is what the relay forwards upstream
		// before handshaking. It has to be a measured count rather than
		// a constant: the relay is holding the client's writes, and the
		// SSLRequest and the ClientHello behind it frequently arrive in
		// one read, so "forward the SSLRequest and nothing else" can
		// only be expressed as a byte count. See
		// relay.Config.HoldClientWrites.
		// Zero when nothing is held: the relay ignores the count in
		// that case, but passing the real width would misreport what
		// the directive actually did.
		clientFlush := 0
		if sess.ClientWritesHeld {
			clientFlush = len(clientFirst)
		}
		upgraded, err := performTLSUpgradeV2(ctx, logger, sess, clientFlush)
		if err != nil {
			// No mark on the incomplete-mock flag: the recorder returns,
			// and no mock is emitted after it to take one. The supervisor
			// falls through on the error and leaves out the rest of the
			// connection.
			return res, err
		}
		if !upgraded {
			res.skipConfigMock = true
			res.notUpgraded = true
			return res, nil
		}

		// After TLS upgrade, the relay is writing plaintext into our
		// FakeConns. The client will re-send HandshakeResponse41 with
		// credentials. Reset the decode LastOp so the next decode
		// treats the new HandshakeResponse41 as a fresh handshake.
		//
		// We also swap the clientKey pointer to a fresh sentinel so
		// decode state stored under the old key does not bleed
		// in. The existing maps (LastOp, ServerGreetings) are keyed by
		// net.Conn pointer; we store under the new sentinel.
		newKey := newSentinelConn()
		decodeCtx.LastOp.Store(newKey, mysql.HandshakeV10)
		if sg, ok := decodeCtx.ServerGreetings.Load(clientKey); ok {
			decodeCtx.ServerGreetings.Store(newKey, sg)
		}
		*clientKeyPtr = newKey
		clientKey = newKey

		// Read post-TLS HandshakeResponse41.
		hr41Buf, err := readPacket(logger, sess.ClientStream)
		if err != nil {
			return res, fmt.Errorf("read post-TLS handshake response: %w", err)
		}
		hr41Pkt, err := wire.DecodePayload(ctx, logger, hr41Buf, clientKey, decodeCtx)
		if err != nil {
			return res, fmt.Errorf("decode post-TLS handshake response: %w", err)
		}
		decodeCtx.ClientCaps = decodeCtx.ClientCapabilities
		res.req = append(res.req, mysql.Request{PacketBundle: *hr41Pkt})
	} else if sess.ClientWritesHeld && !holdReleased {
		// No TLS: the client authenticated in cleartext, so the hold
		// the relay armed for this connection has to come off before
		// anything else can happen. Nothing we have read so far has
		// reached the server — that is the point of the hold — so the
		// auth decider read below would block forever on a reply to a
		// request the server never received.
		//
		// Gated on ClientWritesHeld rather than sent unconditionally:
		// the release costs an ack round-trip, and on every path with
		// no relay behind it (observe-only proxyless capture, unit
		// harnesses) there is no one to answer it.
		if err := releaseClientHoldV2(ctx, logger, sess); err != nil {
			// No mark, as for a failed TLS upgrade above.
			return res, err
		}
	}

	// Auth decider: AuthSwitchRequest / AuthMoreData / OK / ERR.
	authData, err := readPacket(logger, sess.DestStream)
	if err != nil {
		return res, fmt.Errorf("read auth data from server: %w", err)
	}
	authDecider, err := wire.DecodePayload(ctx, logger, authData, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("decode auth data from server: %w", err)
	}

	if _, ok := authDecider.Message.(*mysql.AuthSwitchRequestPacket); ok {
		res.resp = append(res.resp, mysql.Response{PacketBundle: *authDecider})
		pkt := authDecider.Message.(*mysql.AuthSwitchRequestPacket)
		decodeCtx.PluginName = pkt.PluginName

		switchResp, err := readPacket(logger, sess.ClientStream)
		if err != nil {
			return res, fmt.Errorf("read auth switch response: %w", err)
		}
		switchPkt, err := mysqlUtils.BytesToMySQLPacket(switchResp)
		if err != nil {
			return res, fmt.Errorf("parse auth switch response: %w", err)
		}
		res.req = append(res.req, mysqlUtils.ClientAuthData(switchPkt, mysql.AuthSwithResponse))

		authData, err = readPacket(logger, sess.DestStream)
		if err != nil {
			return res, fmt.Errorf("read auth data after switch: %w", err)
		}
		authDecider, err = wire.DecodePayload(ctx, logger, authData, clientKey, decodeCtx)
		if err != nil {
			return res, fmt.Errorf("decode auth data after switch: %w", err)
		}
	}

	// Consume the auth decider (AuthMoreData/OK/ERR) and any follow-ups.
	authRes, err := handleAuthV2(ctx, logger, sess, decodeCtx, clientKey, authDecider)
	if err != nil {
		return res, err
	}
	res.req = append(res.req, authRes.req...)
	res.resp = append(res.resp, authRes.resp...)
	res.responseOperation = authRes.responseOperation

	// The response timestamp is the time the last response packet
	// arrived at the relay — sampled from DestStream's chunk time.
	res.resTimestamp = sess.DestStream.LastReadTime()

	return res, nil
}

// handlePostTLSHandshakeV2 is the V2 handshake for a decrypted (uprobe) tls-*
// stream. Unlike handleInitialHandshakeV2 it does NOT read the server greeting
// off DestStream — on this stream there is none, because the greeting was sent
// in plaintext before the TLS handshake and captured on the separate raw
// stream, which stashed it in TLSHandshakeStore (the same stash
// handleInitialHandshakeV2/storePreTLSHandshakeV2 produces on the raw side).
// It pops that greeting, seeds the decode context identically, reads the
// post-TLS HandshakeResponse41 + auth off the decrypted streams, and returns a
// config mock. handleCommandsV2 then records the command phase exactly as for
// plaintext MySQL.
//
// The command phase is V2's structured per-direction reader, which reads the
// client command and then the server response in wire order, so it needs no
// merge of the two directions by capture time and no res>=req timestamp
// clamp.
func handlePostTLSHandshakeV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKeyPtr *net.Conn) (res v2HandshakeResult, err error) {
	res = v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}
	clientKey := *clientKeyPtr

	// 1. Pop the pre-TLS server greeting (+ SSLRequest) from TLSHandshakeStore:
	//    the raw leg queued it under the destination port's key (port:3306),
	//    tagged with its connection (see resolvePreTLSGreeting).
	dstPort := uint16(0)
	if sess.Opts.DstCfg != nil {
		dstPort = uint16(sess.Opts.DstCfg.Port)
	}
	hsStore, _ := ctx.Value(models.TLSHandshakeStoreKey).(*models.TLSHandshakeStore)
	if hsStore == nil {
		return res, fmt.Errorf("post-TLS V2: PostTLSModeKey is set but TLSHandshakeStore is missing from the context — the SSL/GoTLS reader callback must set models.TLSHandshakeStoreKey (same store the pre-TLS raw stream pushes the greeting into) before dispatching the decrypted tls-* stream")
	}
	// Read the first client packet BEFORE resolving the greeting: its sequence
	// number decides whether there is a greeting worth waiting for. seq>=1 is
	// a HandshakeResponse41, a fresh connection captured from its auth exchange.
	// seq==0 is a command on a pooled connection that was authenticated before
	// capture began (joined mid-stream). The client's bytes are buffered on
	// ClientStream, so reading them first costs nothing, and a stream whose own
	// bytes never arrive now fails here, before it can take a greeting from the
	// shared port FIFO that a live connection needs.
	// A command of 16 MiB or more continues over several packets: they are
	// joined here, as handleCommandsV2 joins every later command, and its
	// response starts at the sequence id after the last of them.
	// It starts where Session.NextRequest finds it, as every later command
	// does: what the server sent before it was captured (the answer to a
	// command in flight when a pooled connection's capture began) is not its
	// answer.
	var firstChain packetChain
	first, err := sess.NextRequest(models.MySQL, false)
	var firstBuf []byte
	if err == nil {
		res.firstCmdAt = first.ReadAt
		firstBuf, err = readPacketChecked(logger, sess.ClientStream, firstChain.take)
	}
	if err != nil {
		return res, fmt.Errorf("post-TLS V2: read first client packet: %w", err)
	}
	if len(firstBuf) < 4 {
		return res, fmt.Errorf("post-TLS V2: first client packet too short (%d bytes)", len(firstBuf))
	}
	firstReadAt := sess.ClientStream.LastReadTime()
	joinedMidStream := firstBuf[3] == 0

	// The raw leg's push rides the SAME capture as this decrypted stream, so
	// under CPU pressure it can land arbitrarily late — a short fixed timeout
	// here converted that lateness into total capture loss (the CI "served but
	// NOT recorded" shortfall). For a fresh connection resolvePreTLSGreeting
	// waits (bounded by the parser's teardown, not the recording's stop, and by
	// the store TTL) for this connection's own
	// greeting, but falls back FAST to the port's last-greeting cache when the
	// raw leg was genuinely dropped — so a dropped leg does not stall the whole
	// overall window and push the COM_QUERY decode past the CI (2a) gate. A
	// connection that joined mid-stream does not wait at all: see
	// resolvePreTLSGreeting.
	entry, taker, source := resolvePreTLSGreeting(ctx, sess, hsStore, models.HandshakeOwnerOf(sess.Opts), dstPort, sess.Opts.PassThroughScope, sess.Opts.NetNS, sess.Opts.DstCfg, joinedMidStream)
	// A greetingShared entry came off the port's queue without being provably
	// this connection's (the capture layer could not name its connection on one
	// of the legs), so it may be another stream's, which draws from the same
	// queue. Popping is destructive. If this stream then fails before producing
	// a mock, the greeting it consumed is gone and a LIVE connection that
	// needed it is starved — silent decode loss, which is what made this a
	// "served but not recorded" shortfall rather than an error. Put an unused
	// entry back, with the owner it was pushed with, so the rightful owner
	// still gets it; PushFor broadcasts the store's cond, so a sibling already
	// blocked in resolvePreTLSGreeting wakes immediately.
	//
	// Restore-if-UNUSED, not restore-if-error: the direct-fetch branch below
	// discards a payload-less entry and can then SUCCEED, which must still give
	// the entry back. sharedAdopted tracks that directly.
	//
	// The restored entry is stripped of ReqTimestamp. Push re-stamps pushedAt,
	// so a restored entry is rejuvenated rather than expiring, and it comes back
	// as greetingShared — for which staleEntry is false — so keeping the
	// timestamp would stamp a DEAD connection's capture time onto a live
	// connection's config mock. Config mocks are identified by Name+Kind+
	// ReqTimestampMock (treedb.sameMock) and ordered by it, so that is a replay
	// break. A zero ReqTimestamp makes the next consumer sample its
	// own first client read, which is exactly what the direct-fetch path does.
	sharedAdopted := false
	sharedUndecodable := false
	if source == greetingShared {
		sharedKey := models.HandshakeStoreKey("", dstPort)
		sharedEntry := entry
		sharedEntry.ReqTimestamp = time.Time{}
		defer func() {
			// Kept only when this stream both adopted the entry AND produced a
			// mock from it. Anything else — never adopted (direct-fetch branch),
			// or adopted then failed — leaves a live connection starved.
			if sharedAdopted && err == nil {
				return
			}
			// An entry whose greeting does not decode is garbage, and Push
			// re-stamps pushedAt, so putting it back would make it immortal and
			// trip every later stream to this port. Drop it — the connection it
			// belonged to could not have used it either.
			// Only when the failure was THIS entry's own greeting. On the
			// direct-fetch branch the buffer that failed to decode is the
			// FETCHED greeting, not the shared entry, so dropping it on that
			// basis would discard an untouched entry someone else needs.
			if sharedAdopted && sharedUndecodable {
				return
			}
			hsStore.PushFor(sharedKey, taker, sharedEntry)
			logger.Debug("post-TLS V2: returned an unused shared greeting to the port FIFO",
				zap.Uint16("dstPort", dstPort), zap.Error(err))
		}()
	}
	staleEntry := source == greetingCached
	var greetingBuf []byte
	if source != greetingNone && len(entry.RespPackets) > 0 {
		greetingBuf = entry.RespPackets[0]
		// Adopted: this stream owns the entry from here. It goes back only if
		// the stream fails before producing a mock (the defer above).
		sharedAdopted = true
		if staleEntry {
			// The raw leg was genuinely lost (its capture event dropped by a
			// full ringbuf, or delayed past the store TTL). Greetings for the
			// same destination are reusable for stitching: capabilities,
			// protocol version and auth plugin are per-server, and the
			// per-connection salt is never verified on the record or replay
			// path (the replayer skips AuthResponse comparison — see
			// replayer/match.go). Reuse the most recent greeting (+SSLRequest)
			// another connection pushed for this port instead of losing the
			// whole command phase.
			logger.Debug("post-TLS V2: raw-leg greeting lost; falling back to the last cached greeting for this port",
				zap.Uint16("dstPort", dstPort))
		}
	} else {
		// The pre-TLS handshake was never captured (connection opened before
		// interception started) and no greeting is cached for the port. Fetch
		// the greeting directly — once per destination, not
		// once per connection, and remembered for the next one (see
		// fetchServerGreetingShared: every fetch is an aborted handshake the
		// server counts against the dialling host). fetchServerGreeting refuses
		// fabricated destinations (see models.ConditionalDstCfg.AddrFabricated),
		// so this cannot dial an address the capture layer merely invented.
		// The recording's stop does not refuse it (untilParserEnds): this
		// connection was captured before the stop, and the greeting is all its
		// capture lacks. The fetch reads the greeting and hangs up, bounded by
		// its own dial and read limits; the parser's end cuts it short.
		var gErr error
		fetchCtx, endFetch := untilParserEnds(ctx, sess)
		greetingBuf, gErr = fetchServerGreetingShared(fetchCtx, logger, hsStore, sess.Opts)
		endFetch()
		if gErr != nil {
			return res, fmt.Errorf("post-TLS V2: no greeting in store (key port %d) and direct fetch failed: %w", dstPort, gErr)
		}
		// A directly-fetched greeting carries no stashed SSLRequest or
		// timestamp; make downstream treat it as such.
		entry = models.TLSHandshakeEntry{}
		staleEntry = false
		source = greetingNone
	}

	// Config-mock request timestamp = when the greeting arrived (stashed on the
	// raw stream). Zero when we fell back to a direct fetch; sampled from the
	// first client read below in that case.
	res.reqTimestamp = entry.ReqTimestamp
	if staleEntry {
		// The cached entry belongs to an EARLIER connection; its timestamp
		// would backdate this mock. Sample from the first client read below.
		res.reqTimestamp = time.Time{}
	}

	// 2. Decode the greeting and seed the decode context.
	greetingPkt, err := wire.DecodePayload(ctx, logger, greetingBuf, clientKey, decodeCtx)
	if err != nil {
		sharedUndecodable = true
		return res, fmt.Errorf("post-TLS V2: decode stored greeting: %w", err)
	}
	sg, isHS := greetingPkt.Message.(*mysql.HandshakeV10Packet)
	if !isHS {
		sharedUndecodable = true
		return res, fmt.Errorf("post-TLS V2: stored greeting is not HandshakeV10")
	}
	decodeCtx.ServerCaps = sg.CapabilityFlags
	decodeCtx.ServerMariaDBCaps = sg.MariaDBCapabilities
	decodeCtx.ServerGreetings.Store(clientKey, sg)
	decodeCtx.LastOp.Store(clientKey, mysql.HandshakeV10)
	decodeCtx.UseSSL = true
	pluginName, err := wire.GetPluginName(greetingPkt.Message)
	if err != nil {
		return res, fmt.Errorf("post-TLS V2: get plugin name: %w", err)
	}
	decodeCtx.PluginName = pluginName
	res.requestOperation = greetingPkt.Header.Type
	res.resp = append(res.resp, mysql.Response{PacketBundle: *greetingPkt})

	// 3. Prepend the stored SSLRequest so the config mock matches the hosted
	//    shape (req: [SSLRequest, HandshakeResponse41, ...]). It MUST decode
	//    before the HandshakeResponse41 below, while LastOp is still
	//    HandshakeV10.
	var sslReqPkt *mysql.PacketBundle
	if source != greetingNone && len(entry.ReqPackets) > 0 {
		if pkt, sErr := wire.DecodePayload(ctx, logger, entry.ReqPackets[0], clientKey, decodeCtx); sErr == nil {
			sslReqPkt = pkt
			res.req = append(res.req, mysql.Request{PacketBundle: *pkt})
		} else {
			logger.Debug("post-TLS V2: decode stored SSLRequest failed; config mock will omit it", zap.Error(sErr))
		}
	}

	// 4. The first client packet, read above: seq>=1 = HandshakeResponse41
	//    (fresh connection captured from the start); seq==0 = a command on a
	//    pre-warmed pool connection joined mid-stream (already authed).
	if res.reqTimestamp.IsZero() {
		res.reqTimestamp = firstReadAt
	}

	if joinedMidStream {
		// seq==0: existing connection, already authenticated. No HandshakeResponse41
		// and no auth exchange to consume. Emit the config mock from the stored
		// greeting + SSLRequest, and hand the command back to handleCommandsV2 as
		// its first packet. Mark the active database unknown fail-closed until
		// an explicit COM_INIT_DB or USE establishes it.
		decodeCtx.DatabaseUnknown = true
		logger.Debug("post-TLS V2: existing connection detected (seq=0), skipping auth; entering command phase",
			zap.Uint16("dstPort", dstPort))
		if caps, mariaDBCaps, ok := ownClientCaps(source, sslReqPkt); ok {
			// The connection's own SSLRequest: a client sends the same
			// capability flags in its HandshakeResponse41, and the config mock
			// declares them (buildSyntheticPostTLSConfig), so the connection is
			// framed by them and nothing is assumed.
			decodeCtx.ClientCaps = caps
			decodeCtx.ClientCapabilities = caps
			decodeCtx.ClientMariaDBCaps = mariaDBCaps
		} else {
			// No SSLRequest that is provably this connection's: assume a modern
			// client (every supported driver negotiates CLIENT_DEPRECATE_EOF),
			// and let the first packet that tells settle it (FramingAssumed).
			decodeCtx.ClientCaps = wire.CLIENT_DEPRECATE_EOF
			decodeCtx.ClientCapabilities = wire.CLIENT_DEPRECATE_EOF
			decodeCtx.FramingAssumed = true
		}
		// firstBuf is a COMMAND, not a handshake response — but LastOp is still
		// HandshakeV10 from the greeting seed above, and DecodePayload treats
		// LastOp==HandshakeV10 as "expect HandshakeResponse41/SSLRequest". Reset
		// it so handleCommandsV2 decodes firstCmd as a command.
		decodeCtx.LastOp.Store(clientKey, wire.RESET)
		res.responseOperation = greetingPkt.Header.Type
		// The replayer matches a connection by finding a HandshakeResponse41 in
		// the config mock's requests[0]/[1] — but a seq==0 connection had no HR41
		// captured. Synthesize one (+ auth) from the stored SSLRequest so this
		// config mock is replay-matchable. Without a stored SSLRequest we fall back to
		// the greeting-only config (best-effort; will not match at replay).
		if sslReqPkt != nil {
			reqs, resps, respOp, sErr := buildSyntheticPostTLSConfig(ctx, logger, decodeCtx, greetingPkt, sslReqPkt)
			if sErr != nil {
				logger.Debug("post-TLS V2: synthesize seq==0 config mock failed; emitting greeting-only config", zap.Error(sErr))
			} else {
				res.req = reqs
				res.resp = resps
				res.requestOperation = sslReqPkt.Header.Type
				res.responseOperation = respOp
			}
		}
		res.firstCmd, res.firstCmdRespSeq = firstBuf, firstChain.next
		res.resTimestamp = res.reqTimestamp
		return res, nil
	}

	// seq>=1: HandshakeResponse41. Decoding it populates ClientCapabilities.
	hr41Pkt, err := wire.DecodePayload(ctx, logger, firstBuf, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("post-TLS V2: decode HandshakeResponse41: %w", err)
	}
	decodeCtx.ClientCaps = decodeCtx.ClientCapabilities
	res.req = append(res.req, mysql.Request{PacketBundle: *hr41Pkt})

	// 5. Auth exchange off DestStream — reuse the same decider + AuthSwitch +
	//    handleAuthV2 flow as handleInitialHandshakeV2.
	authData, err := readPacket(logger, sess.DestStream)
	if err != nil {
		return res, fmt.Errorf("post-TLS V2: read auth data from server: %w", err)
	}
	authDecider, err := wire.DecodePayload(ctx, logger, authData, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("post-TLS V2: decode auth data from server: %w", err)
	}
	if asr, isSwitch := authDecider.Message.(*mysql.AuthSwitchRequestPacket); isSwitch {
		res.resp = append(res.resp, mysql.Response{PacketBundle: *authDecider})
		decodeCtx.PluginName = asr.PluginName

		switchResp, sErr := readPacket(logger, sess.ClientStream)
		if sErr != nil {
			return res, fmt.Errorf("post-TLS V2: read auth switch response: %w", sErr)
		}
		switchPkt, pErr := mysqlUtils.BytesToMySQLPacket(switchResp)
		if pErr != nil {
			return res, fmt.Errorf("post-TLS V2: parse auth switch response: %w", pErr)
		}
		res.req = append(res.req, mysqlUtils.ClientAuthData(switchPkt, mysql.AuthSwithResponse))

		authData, err = readPacket(logger, sess.DestStream)
		if err != nil {
			return res, fmt.Errorf("post-TLS V2: read auth data after switch: %w", err)
		}
		authDecider, err = wire.DecodePayload(ctx, logger, authData, clientKey, decodeCtx)
		if err != nil {
			return res, fmt.Errorf("post-TLS V2: decode auth data after switch: %w", err)
		}
	}

	authRes, err := handleAuthV2(ctx, logger, sess, decodeCtx, clientKey, authDecider)
	if err != nil {
		return res, err
	}
	res.req = append(res.req, authRes.req...)
	res.resp = append(res.resp, authRes.resp...)
	res.responseOperation = authRes.responseOperation
	res.resTimestamp = sess.DestStream.LastReadTime()

	// Clamp res>=req for the config mock. Unlike the normal V2 handshake — where
	// req (greeting) and res (auth) are read sequentially off the SAME DestStream
	// so res>=req always holds — this post-TLS config mock crosses two captures:
	// req is the pre-TLS greeting time stamped on the RAW stream (entry.ReqTimestamp)
	// while res is the post-TLS auth time on the DECRYPTED stream. Chronologically
	// the greeting precedes the auth, but if those cross-stream timestamps ever
	// invert, the replay-load filters (filterByTimeStamp / MockManager) would drop
	// this LifetimeSession config mock and break connection setup at replay. Pin it.
	if res.resTimestamp.Before(res.reqTimestamp) {
		res.resTimestamp = res.reqTimestamp
	}
	return res, nil
}

func handleAuthV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn, authPkt *mysql.PacketBundle) (v2HandshakeResult, error) {
	res := v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}
	switch mysql.AuthPluginName(decodeCtx.PluginName) {
	case mysql.Native:
		res.resp = append(res.resp, mysql.Response{PacketBundle: *authPkt})
		res.responseOperation = authPkt.Header.Type
		return res, nil
	case mysql.CachingSha2:
		return handleCachingSha2PasswordV2(ctx, logger, sess, decodeCtx, clientKey, authPkt)
	case mysql.Sha256:
		return res, fmt.Errorf("Sha256 Password authentication is not supported")
	default:
		// Some drivers receive an OK/ERR directly — treat as terminal.
		switch authPkt.Message.(type) {
		case *mysql.OKPacket, *mysql.ERRPacket:
			res.resp = append(res.resp, mysql.Response{PacketBundle: *authPkt})
			res.responseOperation = authPkt.Header.Type
			return res, nil
		}
		return res, fmt.Errorf("unsupported authentication plugin: %s", decodeCtx.PluginName)
	}
}

func handleCachingSha2PasswordV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn, authPkt *mysql.PacketBundle) (v2HandshakeResult, error) {
	res := v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}

	// Fast-path: server may have sent an OK directly (no full auth
	// needed).
	if _, ok := authPkt.Message.(*mysql.OKPacket); ok {
		res.resp = append(res.resp, mysql.Response{PacketBundle: *authPkt})
		res.responseOperation = authPkt.Header.Type
		return res, nil
	}

	authMorePkt, ok := authPkt.Message.(*mysql.AuthMoreDataPacket)
	if !ok {
		return res, fmt.Errorf("invalid packet type for caching sha2 password mechanism, expected AuthMoreDataPacket, got %T", authPkt.Message)
	}

	authMechanism, err := wire.GetCachingSha2PasswordMechanism(authMorePkt.Data[0])
	if err != nil {
		return res, fmt.Errorf("get caching sha2 password mechanism: %w", err)
	}
	authMorePkt.Data = authMechanism
	res.resp = append(res.resp, mysql.Response{PacketBundle: *authPkt})

	mech, err := wire.StringToCachingSha2PasswordMechanism(authMechanism)
	if err != nil {
		return res, fmt.Errorf("convert caching sha2 password mechanism: %w", err)
	}

	var follow v2HandshakeResult
	switch mech {
	case mysql.PerformFullAuthentication:
		follow, err = handleFullAuthV2(ctx, logger, sess, decodeCtx, clientKey)
		if err != nil {
			return res, fmt.Errorf("caching sha2 password full auth: %w", err)
		}
	case mysql.FastAuthSuccess:
		follow, err = handleFastAuthSuccessV2(ctx, logger, sess, decodeCtx, clientKey)
		if err != nil {
			return res, fmt.Errorf("caching sha2 password fast auth success: %w", err)
		}
	}
	res.req = append(res.req, follow.req...)
	res.resp = append(res.resp, follow.resp...)
	res.responseOperation = follow.responseOperation
	return res, nil
}

func handleFastAuthSuccessV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn) (v2HandshakeResult, error) {
	res := v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}
	finalResp, err := readPacket(logger, sess.DestStream)
	if err != nil {
		return res, fmt.Errorf("read final auth response: %w", err)
	}
	finalPkt, err := wire.DecodePayload(ctx, logger, finalResp, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("decode final auth response: %w", err)
	}
	res.resp = append(res.resp, mysql.Response{PacketBundle: *finalPkt})
	res.responseOperation = finalPkt.Header.Type
	return res, nil
}

func handleFullAuthV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn) (v2HandshakeResult, error) {
	res := v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}

	if decodeCtx.UseSSL {
		// Plain password path: client sends the password in the clear
		// over the already-established TLS channel.
		return handlePlainPasswordV2(ctx, logger, sess, decodeCtx, clientKey)
	}

	// The client asks for the server's public key, or, holding the key
	// already, sends its password encrypted with it at once
	// (mysqlUtils.IsPublicKeyRequest).
	encPassBuf, err := readPacket(logger, sess.ClientStream)
	if err != nil {
		return res, fmt.Errorf("read public key request or encrypted password: %w", err)
	}
	if mysqlUtils.IsPublicKeyRequest(encPassBuf) {
		pubKeyReqPkt, err := wire.DecodePayload(ctx, logger, encPassBuf, clientKey, decodeCtx)
		if err != nil {
			return res, fmt.Errorf("decode public key request: %w", err)
		}
		res.req = append(res.req, mysql.Request{PacketBundle: *pubKeyReqPkt})

		// Server sends public key.
		pubKey, err := readPacket(logger, sess.DestStream)
		if err != nil {
			return res, fmt.Errorf("read public key response: %w", err)
		}
		pubKeyPkt, err := wire.DecodePayload(ctx, logger, pubKey, clientKey, decodeCtx)
		if err != nil {
			return res, fmt.Errorf("decode public key response: %w", err)
		}
		pubKeyPkt.Meta = map[string]string{"auth operation": "public key response"}
		res.resp = append(res.resp, mysql.Response{PacketBundle: *pubKeyPkt})

		// Client sends encrypted password.
		encPassBuf, err = readPacket(logger, sess.ClientStream)
		if err != nil {
			return res, fmt.Errorf("read encrypted password: %w", err)
		}
	}
	encPass, err := mysqlUtils.BytesToMySQLPacket(encPassBuf)
	if err != nil {
		return res, fmt.Errorf("parse encrypted password: %w", err)
	}
	res.req = append(res.req, mysqlUtils.ClientAuthData(encPass, mysql.EncryptedPassword))

	// Final OK/ERR from server.
	finalBuf, err := readPacket(logger, sess.DestStream)
	if err != nil {
		return res, fmt.Errorf("read final auth response: %w", err)
	}
	finalPkt, err := wire.DecodePayload(ctx, logger, finalBuf, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("decode final auth response: %w", err)
	}
	res.resp = append(res.resp, mysql.Response{PacketBundle: *finalPkt})
	res.responseOperation = finalPkt.Header.Type
	return res, nil
}

func handlePlainPasswordV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn) (v2HandshakeResult, error) {
	res := v2HandshakeResult{
		req:  make([]mysql.Request, 0),
		resp: make([]mysql.Response, 0),
	}
	plainBuf, err := readPacket(logger, sess.ClientStream)
	if err != nil {
		return res, fmt.Errorf("read plain password: %w", err)
	}
	plainPkt, err := mysqlUtils.BytesToMySQLPacket(plainBuf)
	if err != nil {
		return res, fmt.Errorf("parse plain password: %w", err)
	}
	// The password is recorded by its length only (mysqlUtils.ClientAuthData).
	res.req = append(res.req, mysqlUtils.ClientAuthData(plainPkt, mysql.PlainPassword))
	finalBuf, err := readPacket(logger, sess.DestStream)
	if err != nil {
		return res, fmt.Errorf("read final auth response (plain): %w", err)
	}
	finalPkt, err := wire.DecodePayload(ctx, logger, finalBuf, clientKey, decodeCtx)
	if err != nil {
		return res, fmt.Errorf("decode final auth response (plain): %w", err)
	}
	res.resp = append(res.resp, mysql.Response{PacketBundle: *finalPkt})
	res.responseOperation = finalPkt.Header.Type
	return res, nil
}

// mysqlPostTLSStashWaitDefault is the OVERALL upper bound on how long
// resolvePreTLSGreeting waits for a pre-TLS greeting when it has NO cached
// greeting to fall back on (the first connection to a destination port, or one
// where every sibling connection's raw leg was also dropped). 30s deliberately
// matches the store's own unconsumed-entry TTL: an entry older than that is
// pruned anyway, so waiting longer can only be serviced by entries pushed
// DURING the wait — which the loop already catches. It still bounds teardown
// when the raw leg was genuinely dropped. Override with
// KEPLOY_MYSQL_POSTTLS_STASH_WAIT_MS (0 = single immediate check, no blocking).
const mysqlPostTLSStashWaitDefault = 30 * time.Second

// mysqlPostTLSStashPrimaryDefault is the SHORT primary bound: how long
// resolvePreTLSGreeting waits for THIS connection's own raw leg before, if a
// reusable greeting is already cached for the port, falling back to it rather
// than blocking out the full overall window.
//
// CI (2a) observed the raw leg landing >5s late under CPU pressure, so 8s
// comfortably absorbs that observed lateness — a merely-late own leg is still
// preferred and stitched with its real per-connection salt+timestamp — while
// leaving ~22s of the 30s "served but NOT recorded" decode gate as headroom for
// the COM_QUERY to decode AFTER the greeting is resolved. The load-bearing
// property: a genuinely-DROPPED raw leg whose port already has a cached greeting
// reaches that cache at ~8s, NOT ~30s, so the command phase records well inside
// the gate under the exact CPU pressure this fix targets. It is capped at the
// overall bound, so a small KEPLOY_MYSQL_POSTTLS_STASH_WAIT_MS (tests, or 0)
// collapses both bounds to a single short phase. Override the primary bound
// itself with KEPLOY_MYSQL_POSTTLS_STASH_PRIMARY_MS.
const mysqlPostTLSStashPrimaryDefault = 8 * time.Second

// mysqlPostTLSStashPollSlice is the per-blocking-PopWait slice inside
// resolvePreTLSGreeting's loop. The loop re-checks ctx (and the primary/overall
// deadlines) between slices, so this is the worst-case reaction time to context
// cancellation. A push wakes the blocked PopWait immediately, so it does NOT
// delay the success path.
const mysqlPostTLSStashPollSlice = 500 * time.Millisecond

// postTLSStashWaitHookKey is the context key of a func() that
// resolvePreTLSGreeting calls each time it is about to wait on the port's
// queue: every take with a non-zero wait, never one that only looks. Only
// this package's tests set it (the key is unexported). A test counts its calls
// to prove an event, not a duration: that a joined connection never waited,
// that a cache fallback past the primary bound waited at most the one slice
// that bound cuts short, or that a cancel ended the wait within its slice. A
// test can also act from the hook: push the raw leg, or cancel, once the
// recorder is waiting, so what it injects is ordered after the wait began, not
// timed from when the test began. Carried by the context, it
// reaches only the recording that test drives, never one another test left
// running.
type postTLSStashWaitHookKey struct{}

func mysqlPostTLSStashWait() time.Duration {
	if v := os.Getenv("KEPLOY_MYSQL_POSTTLS_STASH_WAIT_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms >= 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return mysqlPostTLSStashWaitDefault
}

// mysqlPostTLSStashPrimary returns the primary (fast-fallback) bound, never
// longer than the overall bound.
func mysqlPostTLSStashPrimary(overall time.Duration) time.Duration {
	primary := mysqlPostTLSStashPrimaryDefault
	if v := os.Getenv("KEPLOY_MYSQL_POSTTLS_STASH_PRIMARY_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms >= 0 {
			primary = time.Duration(ms) * time.Millisecond
		}
	}
	if primary > overall {
		return overall
	}
	return primary
}

// preTLSGreetingSource records where resolvePreTLSGreeting obtained the greeting.
type preTLSGreetingSource int

const (
	// greetingNone: nothing available within the bounds — the caller must fetch
	// the greeting directly or abort cleanly.
	greetingNone preTLSGreetingSource = iota
	// greetingOwn: this connection's own raw-leg stash: the entry its raw leg
	// pushed under the same connection identity (models.HandshakeOwner.Is).
	// Carries the real per-connection salt + request timestamp.
	greetingOwn
	// greetingShared: an entry taken from the port's queue (e.g. "port:3306")
	// that is not provably this connection's: one leg or the other carried no
	// connection identity, so the store could only rule out other known
	// connections and other processes, and gave the oldest that remained. The
	// queue is shared by every stream to the port. Consuming it is destructive
	// — every other decrypted stream waiting on that port may be competing for
	// it — so a caller that fails before producing a mock MUST put it back
	// (handlePostTLSHandshakeV2 does, via a defer on sharedAdopted). Otherwise
	// a stream that pops one and then errors silently starves a live
	// connection of the greeting it needed, which is decode loss with no
	// diagnostic.
	greetingShared
	// greetingCached: another connection's most-recent greeting for the port,
	// from the non-consuming last-greeting cache. Reusable for stitching
	// (capabilities/plugin are per-server; the salt is never verified — see
	// replayer/match.go), but its per-connection metadata (the timestamp) must
	// NOT leak into this mock.
	greetingCached
)

// parserEnded reports whether ctx ended with the parser itself: its teardown
// while the recording runs (a hang, a panic, the memory cap), or, at the
// recording's stop, its retirement (Session.Retired). The recording's stop alone
// ends ctx too, but not the parser: it reads on what was captured before the
// stop, and what that needs, a TLS connection's greeting, is still worth
// waiting for and fetching.
func parserEnded(ctx context.Context, sess *supervisor.Session) bool {
	if ctx.Err() == nil {
		return false
	}
	if !sess.RecordingStopping() {
		return true
	}
	select {
	case <-sess.Retired():
		return true
	default:
		return false
	}
}

// untilParserEnds is ctx, with its values, for what the parser waits on from
// outside its capture (the server's greeting it fetches, the relay's answer to
// a handshake directive): it ends when the parser does (parserEnded), not at
// the recording's stop. The caller calls the returned
// func once it is done with it. A parser that has ended already gets a ctx
// that has ended: the end ctx had is not left to a goroutine to pass on while
// the fetch dials.
func untilParserEnds(ctx context.Context, sess *supervisor.Session) (context.Context, context.CancelFunc) {
	fetch, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if parserEnded(ctx, sess) {
		cancel()
		return fetch, cancel
	}
	stop := context.AfterFunc(ctx, func() {
		// Only the stop waits for the retirement. A teardown while the
		// recording runs is the parser's end itself and ends the wait at
		// once. At the stop the wait lasts until the retirement or done():
		// a session no supervisor runs has no retirement (Retired is nil),
		// so its wait lasts until done(). No recording session is one:
		// only proxy_v2.go sets RecordingDone, always for a session
		// Supervisor.Run runs.
		if sess.RecordingStopping() {
			select {
			case <-sess.Retired():
			case <-fetch.Done():
			}
		}
		cancel()
	})
	return fetch, func() {
		stop()
		cancel()
	}
}

// resolvePreTLSGreeting obtains the pre-TLS greeting (+SSLRequest) for a
// decrypted tls-* stream, and the owner the stashed entry was pushed with. It
// prefers THIS connection's own raw-leg stash, but a genuinely-dropped raw leg
// must NOT block the full overall window before using a reusable cached
// greeting — that stall could push the COM_QUERY decode past the CI (2a) 30s
// "served but NOT recorded" gate. So the wait is two-phase:
//
//   - up to `primary` (short): wait for this connection's own entry, waking the
//     instant a Push arrives (the store broadcasts its cond). A merely-late own
//     leg is absorbed here and stitched with its real salt+timestamp.
//   - once `primary` elapses AND a greeting is cached for the destination: use
//     the cache immediately (the dropped-leg fast path).
//   - only when nothing is cached yet (the first connection to the port, or
//     every sibling leg also dropped) keep waiting for the own entry up to
//     `overall`, since nothing better can serve this connection. The caller
//     then consults the per-server memo, and only then dials.
//
// The parser's end (parserEnded: its teardown while the recording runs, a
// hang, a panic, the memory cap, or its retirement at the stop) cuts any wait
// short within one poll slice. The recording's stop alone, which cancels ctx
// too, does not: the raw leg's greeting was captured before the stop as this
// stream's bytes were, and its parser reads what was captured to its stream's
// end and pushes the greeting then, so the wait goes on to its bounds, or until
// the supervisor retires this parser (Session.Retired), from when nothing it
// records is kept. On a final miss it returns greetingNone so the caller can
// fetchServerGreetingShared / abort cleanly.
//
// Every raw leg pushes its entry once, under the destination port's key,
// tagged with the connection identity the capture layer gave it (owner; see
// models.HandshakeOwner). The store hands this stream its own entry when both
// legs carry the same identity. Without one on either leg it hands the oldest
// entry this stream may take: never another known connection's, never another
// known process's.
//
// joinedMidStream (the stream's first decrypted client packet had seq==0) skips
// the wait entirely: it returns this connection's own entry or a cached
// greeting, and otherwise greetingNone at once. That signal is a fact about
// THIS connection, not a guess about timing: a HandshakeResponse41 is always
// the first thing a client sends after its TLS handshake, so a first decrypted
// packet that is a command proves the session was authenticated before capture
// of its plaintext began. A pooled connection opened before the recording is
// exactly that, and its greeting went over the wire before its authentication.
// Waiting cannot improve on what is already here, because what a wait delivers
// is only ever useful to an auth exchange:
//
//   - The wait exists so a FRESH connection gets its own raw leg: the
//     SSLRequest that precedes its HandshakeResponse41 in the config mock, and
//     its real timestamp. A joined connection has no auth exchange on this
//     stream to stitch them to. Its config mock is synthesized
//     (buildSyntheticPostTLSConfig) from any SSLRequest of the same client,
//     and a borrowed greeting's timestamp is never used: it is timed from its
//     first command.
//   - What its commands need from a greeting are the server's capability flags
//     and auth plugin, which every greeting of the same server carries. The
//     salt is never verified on the record or replay path.
//
// A joined connection takes from the port's queue ONLY an entry that is
// provably its own: anything else there may be a fresh connection's own leg
// that it has not reached yet. Otherwise it borrows the app-scoped cache (and,
// in the caller, the per-server memo), which cannot hand it another server's
// greeting. Main waited out the stash bound (30s default) per pooled
// connection at every recording start, and took every entry that landed on the
// port meanwhile.
func resolvePreTLSGreeting(ctx context.Context, sess *supervisor.Session, hsStore *models.TLSHandshakeStore, owner models.HandshakeOwner, dstPort uint16, scope, netNS string, dst *models.ConditionalDstCfg, joinedMidStream bool) (models.TLSHandshakeEntry, models.HandshakeOwner, preTLSGreetingSource) {
	portKey := models.HandshakeStoreKey("", dstPort)
	// The cross-connection fallback has TWO keys. One names the destination: the
	// fields it lets us reuse (capability flags, protocol version, auth plugin)
	// are per-server, so an entry is only reusable for the same server. The key
	// combines the app/session scope with the address so that a shared
	// DaemonSet store cannot serve one app's greeting to another.
	lastKey := lastGreetingKey(scope, netNS, dst)
	// The decrypted leg's address is frequently a capture-layer stand-in, which
	// can never match what the raw leg wrote. The port is agreed between the two
	// legs, so it is the key that actually bridges them here.
	lastPortKey := models.HandshakeLastPortKey(scope, dstPort)
	// The port key exists ONLY for a leg that cannot identify its own server. If
	// this leg's destination was genuinely resolved, a key that names no server
	// must never be allowed to answer for it: the latch cannot save us here,
	// because it only trips once the OTHER server's raw leg writes the key, and
	// by construction that has not happened — that is precisely why the fallback
	// was reached. Without this gate a fully-resolved connection is stitched with
	// another server's capability flags and auth plugin, turning a missing mock
	// into a WRONG one, which is strictly worse.
	// NOTE ON REACHABILITY: AddrFabricated has NO producer in this repository —
	// every assignment is in a _test.go. It is set by the out-of-tree proxyless
	// capture layer (enterprise pkg/agent/proxy, routeEgressToParser, which
	// propagates its destInfoResult.Fabricated into DstCfg.AddrFabricated) when
	// it could not resolve a decrypted TLS leg's destination and had to
	// substitute a stand-in. So in a plain OSS/sidecar deployment this gate is
	// always false and the port key never answers; the path below is exercised
	// only under that capture layer, and OSS tests must set the flag by hand.
	// This is stated because "a mechanism with no in-tree caller" is exactly the
	// defect being fixed here — RememberLast had one, in a path the proxyless
	// flow never ran — and it should not be rediscovered by accident.
	if dst != nil && dst.Addr != "" && !dst.AddrFabricated {
		lastPortKey = ""
	}

	overall := mysqlPostTLSStashWait()
	primary := mysqlPostTLSStashPrimary(overall)
	start := time.Now()
	overallDeadline := start.Add(overall)
	primaryDeadline := start.Add(primary)

	// cachedGreeting returns the port's last-greeting cache entry, if usable.
	// Every entry here was CAPTURED by a raw leg (it carries the SSLRequest): a
	// greeting fetched from the server is remembered per server instead
	// (fetchServerGreetingShared), and is consulted only where the fetch would
	// be, after the overall wait.
	cachedGreeting := func() (models.TLSHandshakeEntry, bool) {
		usable := func(c models.TLSHandshakeEntry) bool { return len(c.RespPackets) > 0 }
		// A latched port key is POSITIVE proof that this scope+port serves more
		// than one server. Falling through to the address key would then quietly
		// answer from the shared placeholder bucket — which carries no identity
		// at all — after the guarded key just told us reuse is unsafe. Decline
		// outright instead; a missing mock beats one stitched from a server we
		// have already proven is not necessarily this connection's.
		// Port key FIRST, and the latch check and the read must be ONE
		// acquisition of the store lock. It is the only one of the two with a
		// runtime guard: RememberLastForPort tags every entry with the
		// destination that produced it and latches the key unusable once a
		// second server appears. The address key has no such guard, and on this
		// path the reader's address is usually a capture-layer stand-in, so
		// "dst:<scope>|127.0.0.1:3306" is a shared bucket that any unresolved
		// connection in the scope can land in — consulting it first would let it
		// shadow the guarded answer.
		//
		// Composing IsAmbiguous with Last is NOT equivalent: another connection's
		// raw leg can latch the key between the two calls, Last then reports a
		// plain miss, and control falls through to that unguarded address bucket
		// after the guard just proved reuse unsafe. LastForPort answers both
		// under one lock.
		if lastPortKey != "" {
			c, ok, ambiguous := hsStore.LastForPort(lastPortKey)
			if ambiguous {
				// POSITIVE proof this scope+port serves more than one server.
				// A missing mock beats one stitched from a server we have already
				// proven is not necessarily this connection's.
				return models.TLSHandshakeEntry{}, false
			}
			if ok && usable(c) {
				return c, true
			}
		}
		if lastKey != "" {
			if c, ok := hsStore.Last(lastKey); ok && usable(c) {
				return c, true
			}
		}
		return models.TLSHandshakeEntry{}, false
	}

	// take pops, within wait, this connection's own entry or (unless ownOnly)
	// one it may take, and classifies it.
	take := func(ownOnly bool, wait time.Duration) (models.TLSHandshakeEntry, models.HandshakeOwner, preTLSGreetingSource) {
		if wait > 0 {
			if hook, ok := ctx.Value(postTLSStashWaitHookKey{}).(func()); ok {
				hook()
			}
		}
		entry, taker, ok := hsStore.PopWaitFor(portKey, owner, ownOnly, wait)
		switch {
		case !ok:
			return models.TLSHandshakeEntry{}, models.HandshakeOwner{}, greetingNone
		case owner.Is(taker):
			return entry, taker, greetingOwn
		default:
			return entry, taker, greetingShared
		}
	}

	if joinedMidStream {
		// Only an entry provably its own; see above.
		if owner.Conn != "" {
			if entry, taker, src := take(true, 0); src != greetingNone {
				return entry, taker, src
			}
		}
		if entry, ok := cachedGreeting(); ok {
			return entry, models.HandshakeOwner{}, greetingCached
		}
		return models.TLSHandshakeEntry{}, models.HandshakeOwner{}, greetingNone
	}

	for {
		// 1. This connection's own entry is always preferred.
		if entry, taker, src := take(false, 0); src != greetingNone {
			return entry, taker, src
		}
		now := time.Now()
		// 2. Past the primary bound, a cached greeting is good enough — take it
		//    rather than blocking out the full overall window (the dropped-leg
		//    fast path that keeps the decode inside the CI gate).
		if !now.Before(primaryDeadline) {
			if entry, ok := cachedGreeting(); ok {
				return entry, models.HandshakeOwner{}, greetingCached
			}
		}
		// 3. Overall bound / the parser's end. Not the recording's stop: the
		//    raw leg's parser still pushes what was captured before it.
		if !now.Before(overallDeadline) || parserEnded(ctx, sess) {
			break
		}
		// 4. Block on the port's queue, waking the moment a Push broadcasts the
		//    cond. Bound the slice by the next deadline so the cache is
		//    re-checked promptly at the primary boundary.
		nextEval := overallDeadline
		if now.Before(primaryDeadline) && primaryDeadline.Before(nextEval) {
			nextEval = primaryDeadline
		}
		slice := mysqlPostTLSStashPollSlice
		if d := time.Until(nextEval); d < slice {
			slice = d
		}
		if slice <= 0 {
			continue
		}
		if entry, taker, src := take(false, slice); src != greetingNone {
			return entry, taker, src
		}
	}

	// Final miss on the own entry: the cache is the last resort before a direct
	// fetch (it may have been populated by a sibling during the overall wait).
	if entry, ok := cachedGreeting(); ok {
		return entry, models.HandshakeOwner{}, greetingCached
	}
	return models.TLSHandshakeEntry{}, models.HandshakeOwner{}, greetingNone
}

// greetingServerIdentity fingerprints the SERVER-STABLE parts of a HandshakeV10
// greeting: protocol version, server version, capability flags, default charset
// and auth plugin. These are exactly the fields a borrowed greeting contributes
// to a config mock (ServerCaps drives DeprecateEOF and result-set parsing;
// PluginName drives auth-flow selection), so two greetings with the same
// fingerprint are interchangeable for stitching no matter which address or
// connection they arrived on.
//
// The per-connection fields — connection id, auth-plugin-data salt, status flags
// — are deliberately excluded: they differ on every connection to the SAME
// server, and none of them is verified on the record or replay path (the
// replayer skips AuthResponse comparison precisely because it is salt-derived).
// Including them would make every connection look like a different server.
//
// It is computed for every recorded handshake (rememberServerGreeting), so it is
// built by appending rather than with fmt, which cost most of that call. The
// text is "v<proto>|<version>|caps=<caps>|cs=<charset>|<plugin>".
func greetingServerIdentity(g *mysql.HandshakeV10Packet) string {
	if g == nil {
		return ""
	}
	b := make([]byte, 0, 40+len(g.ServerVersion)+len(g.AuthPluginName))
	b = append(b, 'v')
	b = strconv.AppendUint(b, uint64(g.ProtocolVersion), 10)
	b = append(b, '|')
	b = append(b, g.ServerVersion...)
	b = append(b, "|caps="...)
	b = strconv.AppendUint(b, uint64(g.CapabilityFlags), 10)
	b = append(b, "|cs="...)
	b = strconv.AppendUint(b, uint64(g.CharacterSet), 10)
	b = append(b, '|')
	b = append(b, g.AuthPluginName...)
	return string(b)
}

// storePreTLSHandshakeV2 pushes the pre-TLS MySQL server greeting and the
// client SSLRequest into the shared TLSHandshakeStore so the decrypted
// (uprobe) tls-* stream's handlePostTLSHandshakeV2 can recover them. It
// stores ONCE under the
// destination port's key (port:3306), tagged with the connection's identity
// (models.HandshakeOwnerOf), because the raw observe-only stream and the
// decrypted uprobe stream reach the recorder as different streams, and the
// identity the capture layer gives both is what pairs them.
func storePreTLSHandshakeV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, greeting, sslRequest []byte, reqTimestamp time.Time, serverID string) error {
	hsStore, ok := ctx.Value(models.TLSHandshakeStoreKey).(*models.TLSHandshakeStore)
	if !ok || hsStore == nil {
		return fmt.Errorf("SkipTLSMITM requires TLSHandshakeStore in context for MySQL handshake reconstruction")
	}
	dstPort := uint16(0)
	if sess.Opts.DstCfg != nil {
		dstPort = uint16(sess.Opts.DstCfg.Port)
	}
	hsEntry := models.TLSHandshakeEntry{
		RespPackets:  [][]byte{greeting},
		ReqPackets:   [][]byte{sslRequest},
		ReqTimestamp: reqTimestamp,
	}
	portKey := models.HandshakeStoreKey("", dstPort)
	hsStore.PushFor(portKey, models.HandshakeOwnerOf(sess.Opts), hsEntry)
	// Seed the last-greeting cache too. Push/PopWait entries are CONSUMED, so a
	// connection whose own raw leg never produced one — a pooled connection
	// reused long after its handshake, or a leg the ringbuf dropped under load —
	// finds both keys above empty and has nothing left to stitch with. That is
	// what resolvePreTLSGreeting's cachedGreeting fallback exists for, but until
	// now nothing on this path ever wrote it: the only RememberLast caller was
	// a pre-V2 handshake reader, which the proxyless V2 flow never ran.
	// The fallback was therefore dead code on every proxyless MySQL-over-TLS
	// recording, and the command phase of such a connection was dropped outright
	// (the "served but NOT recorded" capture shortfall).
	//
	// Both keys are written because the two legs disagree about the address: the
	// decrypted leg's destination is often unresolvable, so it presents a
	// synthesized stand-in and could never match an address-keyed entry. See
	// models.HandshakeLastPortKey.
	scope := sess.Opts.PassThroughScope
	hsStore.RememberLast(lastGreetingKey(scope, sess.Opts.NetNS, sess.Opts.DstCfg), hsEntry)
	// The port-scoped copy is tagged with the SERVER's identity, taken from the
	// greeting itself rather than from the address it arrived from. Address is
	// the wrong identity here: in Kubernetes the same logical MySQL gets a new
	// pod IP on every rollout, and a Service with several endpoints hands out a
	// different IP per connection, so an address-tagged latch would fire on two
	// connections to the SAME server and permanently disable the fallback in the
	// environment it exists for. The greeting fingerprint is stable across those
	// and captures exactly the fields a borrower reuses, so it latches only when
	// reuse would genuinely be unsafe.
	hsStore.RememberLastForPort(models.HandshakeLastPortKey(scope, dstPort), serverID, hsEntry)
	logger.Debug("V2: pushed pre-TLS MySQL greeting + SSLRequest to TLSHandshakeStore for post-TLS stitch",
		zap.String("portKey", portKey),
		zap.String("connKey", sess.Opts.ConnKey),
		zap.String("connProc", sess.Opts.ConnProc),
		zap.String("scope", scope),
		zap.Uint16("dstPort", dstPort))
	return nil
}

// releaseClientHoldV2 ends the relay's client write hold for a
// connection that turned out not to use TLS, delivering the client's
// HandshakeResponse41 to the real server.
//
// Sending it unconditionally is safe and deliberate. When no hold was
// armed — a proxyless observe-only capture, or a relay built before
// this capability existed — the relay refuses the directive and we
// carry on: there is nothing held, so there is nothing to deliver, and
// the connection was never blocked in the first place. Treating that
// refusal as fatal would make the parser's correctness depend on how
// the relay beneath it was configured.
//
// The recording's stop does not end the wait for the relay, only the
// parser's end does (untilParserEnds): a handshake read at the stop was
// captured before it, under the hold, so the server has seen nothing of
// it, and the relay's answer, or its end, decides, then the streams' end.
// A relay that ends unanswered has ended both streams and flushed the
// hold first (relay.Run), so the handshake reads on to its streams' end.
func releaseClientHoldV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session) error {
	wait, done := untilParserEnds(ctx, sess)
	defer done()
	select {
	case <-wait.Done():
		return ctx.Err()
	case sess.Directives <- directive.ReleaseClient("mysql plaintext handshake"):
	}

	select {
	case <-wait.Done():
		return ctx.Err()
	case ack, ok := <-sess.Acks:
		if !ok {
			logger.Debug("V2: the relay ended before it acked the client-hold release; reading on to the streams' end")
			return nil
		}
		if !ack.OK {
			logger.Debug("V2: relay declined the client-hold release; assuming no hold was armed",
				zap.Error(ack.Err))
		}
		return nil
	}
}

// performTLSUpgradeV2 builds TLS configs from the session options and
// sends a KindUpgradeTLS directive on sess.Directives, blocking on the
// ack. It reports whether the relay upgraded the connection. An upgrade
// that did not happen is an error when it loses what the connection
// carries next: the relay failed it while the recording runs. It is false
// with no error when it loses nothing captured: past the SSLRequest the
// capture holds TLS records only, which no recorder reads, and nothing
// the connection carries next is recorded, because the relay has ended
// (it ends both streams, then closes Acks: relay.Run) or because the
// recording has stopped (Session.RecordingStopping) when the relay fails
// it. An upgrade the relay ended without answering is the proxy's to
// charge, if the client's bytes went through raw after the request
// (relay.SettleUnhandledDirectives).
//
// The recording's stop does not end the wait for the relay, only the
// parser's end does (untilParserEnds), as for releaseClientHoldV2.
func performTLSUpgradeV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, clientFlushBytes int) (bool, error) {
	destCfg := buildDestTLSConfigV2(sess)
	clientCfg := buildClientTLSConfigV2(sess)

	logger.Debug("V2: sending mysql client_ssl upgrade directive",
		zap.Bool("destCfg", destCfg != nil),
		zap.Bool("clientCfg", clientCfg != nil),
		zap.Int("clientFlushBytes", clientFlushBytes))

	d := directive.UpgradeTLS(destCfg, clientCfg, "mysql client_ssl")
	d.TLS.ClientFlushBytes = clientFlushBytes

	wait, done := untilParserEnds(ctx, sess)
	defer done()
	select {
	case <-wait.Done():
		return false, ctx.Err()
	case sess.Directives <- d:
	}

	select {
	case <-wait.Done():
		return false, ctx.Err()
	case ack, ok := <-sess.Acks:
		if !ok {
			logger.Debug("V2: the relay ended before it acked the TLS upgrade")
			return false, nil
		}
		if !ack.OK {
			if sess.RecordingStopping() {
				logger.Debug("V2: the relay failed the TLS upgrade at the recording's stop", zap.Error(ack.Err))
				return false, nil
			}
			if ack.Err != nil {
				return false, fmt.Errorf("tls upgrade: %w", ack.Err)
			}
			return false, errors.New("tls upgrade rejected by relay")
		}
		return true, nil
	}
}

// buildDestTLSConfigV2 constructs the TLS client config used by the
// relay when dialing TLS to the real upstream MySQL server.
//
// ServerName is a BEST-EFFORT default only. It is derived from the
// destination address (host portion of host:port in Opts.DstCfg.Addr),
// which the proxy always sets to the `ip:port` eBPF reported — never
// the hostname the application dialled. That is the right value when
// the app itself dialled by IP and the upstream cert carries an IP
// SAN, and the wrong one for every hostname DSN. It is not the last
// word: proxy.newProxyTLSUpgradeFn overrides it with the SNI the
// application actually sent whenever verification is on.
//
// This config sets NO InsecureSkipVerify, and that is deliberate —
// the decision does not belong here. proxy.newProxyTLSUpgradeFn owns
// it for every V2 parser: it clones this config and sets
// InsecureSkipVerify = !record.upstreamTls.verify, which is OFF by
// default. So by default keploy does NOT authenticate the upstream —
// a recording proxy must never be stricter than the app it records,
// and a MySQL client on tls=skip-verify chose not to authenticate its
// own upstream.
//
// If verification IS turned on and the upstream's cert does not
// verify, the relay's TLS handshake fails and the supervisor falls
// through to raw passthrough — the application's connection continues
// but the mock is dropped. To record against a private-CA or
// self-signed upstream, point record.upstreamTls.caCert at the CA PEM
// (resolved on the AGENT's filesystem — bind-mount it for docker/k8s
// runs); installing the cert in the system trust store is NOT what
// makes this work, since with verification off no chain is ever built.
func buildDestTLSConfigV2(sess *supervisor.Session) *tls.Config {
	var serverName string
	if sess.Opts.DstCfg != nil {
		addr := sess.Opts.DstCfg.Addr
		if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
			serverName = host
		} else if addr != "" {
			serverName = addr
		}
	}
	return &tls.Config{
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS12,
		KeyLogWriter: pTls.KeyLogWriter(),
	}
}

// buildClientTLSConfigV2 returns a non-nil placeholder TLS config to
// request a client-side TLS upgrade via the relay. The actual cert
// presented to the client is picked by the relay's injected
// TLSUpgradeFn (pTls.HandleTLSConnection), which already owns the
// keploy MITM cert chain; we just need a non-nil config to signal
// "yes, upgrade the client side".
func buildClientTLSConfigV2(_ *supervisor.Session) *tls.Config {
	return &tls.Config{}
}

// ---- Command phase ---------------------------------------------------

// handleCommandsV2 drives the MySQL command phase on the V2 path. Each
// iteration:
//  1. Reads one command packet from ClientStream, from where
//     Session.NextRequest finds it: its response is what the server sent
//     after the command was captured.
//  2. Emits a no-response mock for COM_STMT_CLOSE / COM_STMT_SEND_LONG_DATA.
//  3. Otherwise, collects the server's response (single OK/ERR packet
//     or a multi-packet result set / prepare OK), decodes it, and emits
//     one mock.
//
// A PREPARE whose response leaves an assumed framing open is held, with the
// no-response mocks after it, until the next response settles the framing
// (heldPrepare); the client is read on meanwhile.
//
// Exits cleanly on io.EOF / fakeconn.ErrClosed from either stream. It loses
// the framing of an exchange the moment it can no longer tell where the
// connection's packets begin and end: a response packet out of sequence, a
// response head, definition or row that does not decode, or a command whose
// response it cannot size. Each of those used to be skipped, which left the
// rest of a response on the server stream to be paired with the next command.
// Now the exchange is left out, and the recording goes on from the client's
// next command and the server's answer to it (fail): the rest of the response
// is skipped. A client that pipelines its commands, or lost framing of the
// client's own stream, cannot be realigned: it exits with ErrFramingLost.
//
// handshakeEnd is when the handshake's last packet arrived: the first command
// was sent after it.
func handleCommandsV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn, firstCmd []byte, firstCmdRespSeq byte, handshakeEnd time.Time) (retErr error) {
	// held is a PREPARE whose response left an assumed framing open, held
	// until the next response settles it (heldPrepare).
	var held *heldPrepare
	// taken is the exchange taken up after a response left out, held until
	// the capture's order confirms its answer (takenUp).
	var taken *takenUp
	// overlap holds exchanges whose responses ended strictly after a
	// subsequent client command was captured, until capture-order equilibrium
	// confirms genuine pipelining or a missing/shifted response discards them.
	var overlap overlapHold
	var inResp bool
	var inRespReqTs time.Time
	var checkOverlapResponseErr func(reqTs time.Time, err error) (bool, error)
	// walk follows the server stream's packet headers, through every byte that
	// leaves it, to prove a re-align's cut (packetWalk). It is anchored at the
	// top of the loop once a server byte was read (the handshake's, or an
	// answer read whole): until then, on a stream joined mid-connection,
	// nothing shows where a packet starts, and bytes the floor dropped
	// (Session.NextRequest) are not read.
	walk := &packetWalk{}
	// shadowWalk holds a copy of walk's un-reanchored mid-packet state across
	// a hook-miss re-anchor proof exchange and the first recorded exchange
	// after it, providing 2-exchange defense-in-depth against 1- and
	// 2-exchange corrupted-header split tails where the un-reanchored walk
	// lands back on a packet boundary at the end of those responses. (On every
	// spec-compliant zero-byte-loss MySQL server, faultMidPacket is identically
	// false so neither reanchoring nor shadowWalk ever runs.)
	var shadowWalk packetWalk
	// cutUnproven: nothing proved where the answer to the exchange the last
	// re-align left out starts (it was taken up at a cut, fail, or a held
	// PREPARE's settle faulted at it), so the next cut is proven only by a
	// walk that starts at that answer's own start.
	var cutUnproven bool
	sess.DestStream.Tap(func(b []byte) {
		walk.feed(b)
		if shadowWalk.on {
			shadowWalk.feed(b)
		}
	})
	defer sess.DestStream.Tap(nil)
	connLoss := newConnLossTracker()
	sess.ClientStream.OnChunk(connLoss.observe)
	sess.DestStream.OnChunk(connLoss.observe)
	defer func() {
		sess.ClientStream.OnChunk(nil)
		sess.DestStream.OnChunk(nil)
	}()
	defer func() {
		if inResp && overlap.active() && retErr != nil && checkOverlapResponseErr != nil {
			if handled, oerr := checkOverlapResponseErr(inRespReqTs, retErr); handled {
				retErr = oerr
			}
		}
		if overlap.active() {
			overlap.discard(sess, time.Time{})
		}
		sess.ClientStream.HoldFrom(time.Time{})
		if taken != nil && taken.read {
			// Its answer was read; the recording ended before anything
			// confirmed it.
			if taken.emit != nil {
				leaveOut(sess, taken.reqTs, taken.resTs, notRecorded("the recording ended before the next answer confirmed the answer taken up after a response left out"))
			}
			taken.flush()
		}
		if held != nil {
			held.leaveOut(sess, decodeCtx, notRecorded("the connection's recording ended before a packet settled the %s response's framing", held.what))
		}
	}()
	// carry is the first packet of the response about to be read, read by
	// settleHeld to settle a held PREPARE; carrySeq is its chunk's ConnSeq.
	var carry []byte
	var carrySeq uint32
	// settleHeld settles a held PREPARE with the first packet of the response
	// to cmd, which starts at respFirst, before that response is read. The
	// PREPARE is recorded, or left out, by the time it returns.
	settleHeld := func(cmd, respFirst byte, peekSeq uint32) error {
		if held == nil {
			return nil
		}
		h := held
		held = nil
		first, err := h.settle(ctx, logger, sess, decodeCtx, cmd, respFirst)
		carry = first
		if first != nil {
			carrySeq = peekSeq
		} else {
			carrySeq = 0
		}
		if err == nil && first == nil {
			// The PREPARE's EOF: the answer starts after it. After a fault,
			// the walk is marked again where the answer may start (the
			// command loop's settle fault).
			walk.mark(respFirst)
		}
		return err
	}
	// lastHookLoss tracks the cumulative capture-hook loss count captured at
	// connection start (or read once at command-phase entry when no baseline
	// was attached) and raised once a hook-loss realign completes. Consulted
	// only when a re-align cut fails (never at the overlap hold cap, which
	// uses per-connection loss evidence only), so healthy exchanges pay zero
	// per-exchange overhead.
	// lossResync stays armed only while realignAnswer advances past
	// errReadPastCommand to the clean chunk boundary (and retires as soon as
	// the packet walk re-anchors or serverRealign clears), bounding relaxation
	// strictly to the affected fault.
	lastHookLoss := initialHookLoss(ctx, sess)
	lossResync := false
	hadPerConnResync := false
	var resyncLossMark uint64
	isPositivelyLossless := func() bool {
		if sess.HasCaptureLoss() || lossResync || hadPerConnResync || connLoss.hasDestSeqNoHole() {
			return false
		}
		if sess.IsLosslessRelay() {
			return true
		}
		return connLoss.isByteOffsetLossless()
	}
	hasNewHookLoss := func() bool {
		if lossResync {
			return true
		}
		if now := currentHookLoss(ctx, sess); now > lastHookLoss {
			lossResync, resyncLossMark = true, now
			return true
		}
		return false
	}
	retireLossResync := func() {
		if lossResync {
			if resyncLossMark > lastHookLoss {
				lastHookLoss = resyncLossMark
			}
			lossResync = false
		}
	}
	checkOverlapResponseErr = func(reqTs time.Time, err error) (bool, error) {
		if err == nil || !overlap.active() {
			return false, err
		}
		if isContextCancelled(ctx, err) {
			overlap.discard(sess, reqTs)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return true, err
			}
			return true, ctx.Err()
		}
		if errors.Is(err, errServerDropped) {
			stopTs, n := overlap.discard(sess, reqTs)
			desyncErr := found("V2: mysql whole response missing before server disconnect", framingLost("the server dropped the connection after %d exchange(s) whose responses overlapped later commands (a response may have been dropped)", n))
			reportFault(logger, sess, desyncErr, false)
			return true, leaveOutInFlight(sess, stopTs, desyncErr)
		}
		if streamEndedNotServerDrop(err) {
			stopTs, n := overlap.discard(sess, reqTs)
			desyncErr := found("V2: mysql whole response missing; responses shifted against commands", framingLost("the server's stream ended with no response for a command after %d exchange(s) whose responses overlapped later commands (a whole response was dropped)", n))
			reportFault(logger, sess, desyncErr, false)
			return true, leaveOutInFlight(sess, stopTs, desyncErr)
		}
		stopTs, n := overlap.discard(sess, reqTs)
		desyncErr := found("V2: mysql whole response missing; responses shifted against commands", framingLost("response framing fault (%v) after %d exchange(s) whose responses overlapped later commands (a response was dropped or truncated across responses)", err, n))
		reportFault(logger, sess, desyncErr, false)
		return true, leaveOutInFlight(sess, stopTs, desyncErr)
	}
	stopResponseMismatch := func(reqTs time.Time, why string) error {
		stopTs := reqTs
		if overlap.active() {
			stopTs, _ = overlap.discard(sess, reqTs)
		}
		desyncErr := found("V2: mysql response does not match command; a whole response may have been dropped", framingLost("%s", why))
		reportFault(logger, sess, desyncErr, false)
		return leaveOutInFlight(sess, stopTs, desyncErr)
	}
	enforceOverlapCap := func(reqTs time.Time, onStop func()) error {
		countOver, bytesOver := overlap.exceedsCap()
		if !countOver && !bytesOver {
			return nil
		}
		if isPositivelyLossless() {
			overlap.evictToCap(sess)
			return nil
		}
		if onStop != nil {
			onStop()
		}
		heldBytes := overlap.bufferedBytes
		stopTs, n := overlap.discard(sess, reqTs)
		cause := "capture could not be proven lossless"
		if sess.HasCaptureLoss() || lossResync || hadPerConnResync || connLoss.hasDestSeqNoHole() || connLoss.hasConfirmedByteGap() {
			cause = "per-connection capture loss"
		}
		var desyncErr error
		if countOver {
			desyncErr = found("V2: mysql overlap hold count bound reached ("+cause+")", framingLost("%d consecutive exchanges had responses overlapping later commands without draining to equilibrium (%s)", n, cause))
		} else {
			desyncErr = found("V2: mysql overlap hold byte bound reached ("+cause+")", framingLost("%d consecutive overlapping exchanges (%d bytes) exceeded the overlap hold byte bound without draining to equilibrium (%s)", n, heldBytes, cause))
		}
		reportFault(logger, sess, desyncErr, false)
		return leaveOutInFlight(sess, stopTs, desyncErr)
	}
	recordOrHold := func(reqTs time.Time, cmdLast, respStart uint32, heldBytes int64, emit func()) error {
		respEnd := sess.DestStream.LastReadConnSeq()
		if respEnd == 0 {
			respEnd = respStart
		}
		if !overlap.active() && !reqTs.IsZero() {
			// Hold the capture watermark across any settle wait inside
			// shouldHoldForOverlap and until emit completes so
			// ClientStream.Waiting() inside PeekOrStop never lets the
			// relay advance passedThrough before the mock is emitted.
			sess.ClientStream.HoldFrom(reqTs)
		}
		if shouldHoldForOverlap(sess, cmdLast, respEnd) {
			overlap.holdAnswered(sess, reqTs, respEnd, heldBytes, emit)
			return enforceOverlapCap(reqTs, nil)
		}
		overlap.flushThen(sess, emit)
		return nil
	}
	// lastEnd is when the last exchange handled ended (its command or its
	// response, whichever was read later), or the handshake did: client bytes
	// lost before the next command were sent after it.
	lastEnd := handshakeEnd
	// After a response that could not be framed was left out (fail), the
	// recording goes on from the client's next command (clientRealign:
	// nextCommandAfterFault) and from the server's answer to the next command
	// it answers (serverRealign: realignAnswer). The rest of the response
	// stays queued in the capture until then, under the capture's own bound
	// per connection; past it the capture loses bytes as it does for any
	// parser behind its connection, and counts what the connection carries
	// from there as not recorded.
	//
	// The server's stream is cut at that command by capture number, by the
	// floor every command sets, this one included (Session.NextRequest): it
	// drops what was captured before the command, the rest of the response
	// left out (answerStartsAfter), and never by capture time, so a clock too
	// coarse to order the command and the answers around it cuts as a fine
	// one does. Where the server's stream starts, before the recorder has
	// read a byte of it (a first command whose response it finds it cannot
	// frame at once), the floor's run there holds what was captured before
	// the first command, and ends at the first byte captured after it: an
	// answer in flight when the capture joined the connection is reported once
	// all the same, over its own bytes (Session.NextRequest), and the response
	// is the exchange left out here.
	clientRealign, serverRealign := false, false
	// lastAnswerSeq is the capture number (fakeconn.Chunk.ConnSeq) of the
	// chunk the last byte of the last answer read came in. pipelined: the
	// capture's order proved that the client once sent a command before that
	// byte reached the capture (its first chunk was numbered before), so its
	// answers cannot be told to start after their commands, and a response of
	// its that cannot be framed cannot be realigned. Only the numbers prove
	// it, never the capture times: a clock that stamps a command alike with
	// the answer before it, or a chunk with no stamp, says nothing of which
	// came first, and a client taken for pipelining on it lost the rest of its
	// connection's recording at the first response it could not frame.
	var lastAnswerSeq uint32
	var faultStraddleFirst, faultStraddleLast uint32
	faultMidPacket := false
	pipelined := false
	// malformed holds the capture numbers of the chunks the commands without
	// an answer that did not decode began in, since the last command the
	// server answers, in the order sent: a server may answer each of them
	// (answeredIfMalformed), and the next command it answers tells whether it
	// did (takeMalformedAnswers).
	var malformed []uint32
	// stopIn stops the recording at the command read at reqTs, for err. The
	// exchange taken up, t (nil when none), is left out: the exchange the
	// recording stops in is t's when t has a mock, which spans this command
	// too. The mocks queued behind t do not depend on its answer.
	stopIn := func(t *takenUp, reqTs time.Time, err error) error {
		shadowWalk.on = false
		stopTs := reqTs
		if overlap.active() {
			stopTs, _ = overlap.discard(sess, stopTs)
		}
		if t != nil {
			if t.emit != nil && (stopTs.IsZero() || t.reqTs.Before(stopTs)) {
				stopTs = t.reqTs
			}
			t.flush()
		}
		inResp = false
		reportFault(logger, sess, err, false)
		return leaveOutInFlight(sess, stopTs, err)
	}
	stopUnconfirmed := func(t *takenUp, reqTs time.Time, why string) error {
		return stopIn(t, reqTs, found("V2: mysql answer taken up after a response left out is not confirmed", framingLost("the answer to the command taken up after a response left out is not confirmed: %s", why)))
	}
	confirmTaken := func(t *takenUp, confirmAt uint32, pipelined bool, next fakeconn.Chunk, nextErr error, shadowStillMid bool) string {
		if why := t.confirm(confirmAt, pipelined, next, nextErr); why != "" {
			return why
		}
		if t.checkShadow && !shadowStillMid {
			return "the un-reanchored packet walk reached a packet boundary at the end of the response, so it may be the tail of the exchange left out rather than a new answer"
		}
		return ""
	}
	// fail handles an exchange whose command was read at reqTs and whose
	// response could not be handled (err). A stream or a recording that ended
	// stops in no exchange (leaveOutInFlight). Lost framing leaves the
	// exchange out alone, from its command to the last byte of its answer read
	// (the test case that sent the command is recorded over that), and the
	// recording goes on from the next command: fail returns nil. The exchange
	// is counted as every exchange the recorder leaves out is (leaveOut),
	// beside reportFault's line for it, and nothing stamps the connection's
	// stop for it: the connection goes on being recorded. Any other error, or
	// lost framing of a pipelining client's response, stops the recording in
	// the exchange (leaveOutInFlight).
	fail := func(reqTs time.Time, err error, seq *packetSeq) error {
		if err == nil {
			return nil
		}
		if handled, oerr := checkOverlapResponseErr(reqTs, err); handled {
			inResp = false
			return oerr
		}
		if streamEnded(err) {
			return err
		}
		realign := errors.Is(err, ErrFramingLost) && !pipelined
		// The fault is a command's the server answers (one it does not answer
		// is left out where it is read), so the exchange taken up, if any, is
		// this one: the next command the server answers confirms the one
		// before it or stops the recording first. A PREPARE held for its
		// framing was settled at this command, before its answer was touched.
		//
		// The next cut checks where the walk since this exchange's mark
		// starts only when this exchange was taken up at a cut: with none of
		// its answer read, nothing proved that cut, and the tail of the
		// response left out before it may come next (packetWalk.cut).
		// Otherwise the answer before was read whole, and what comes next is
		// this exchange's own.
		cutUnproven = taken != nil
		if t := taken; t != nil {
			taken = nil
			shadowWalk.on = false
			if t.reanchoring || walk.startedOff(t.first) {
				// The first packet read where the answer to the command taken
				// up should start is not at the sequence id that answer starts
				// at (or this exchange was proving a hook-miss re-anchor): what
				// the re-align took for its start is not proven to be
				// (takenUp). No second re-align.
				realign = false
				err = found("V2: mysql answer taken up after a response left out does not frame", framingLost("the answer to the command taken up after a response left out is not confirmed (%v)", err))
			}
			// Otherwise its first packet is where its answer starts, so the
			// walk proved the cut, and the fault is that answer's own
			// framing; or not a packet of it was read, and the fault is the
			// command's (one whose answer the recorder cannot frame), which
			// says nothing of where its answer starts. Either way it is left
			// out alone as any such, and the command after it is taken up in
			// its place.
		}
		if !realign {
			reportFault(logger, sess, err, false)
			return leaveOutInFlight(sess, reqTs, err)
		}
		carry = nil
		if seq != nil {
			faultStraddleFirst, faultStraddleLast = seq.straddleFirst, seq.straddleLast
			faultMidPacket = walk.midPacket()
		} else {
			faultStraddleFirst, faultStraddleLast = 0, 0
			faultMidPacket = false
		}
		decodeCtx.LastOp.Store(clientKey, wire.RESET)
		decodeCtx.MarkDatabaseUnknown()
		leaveOut(sess, reqTs, later(reqTs, sess.DestStream.LastReadTime()), leftOutAlone(err))
		reportFault(logger, sess, err, true)
		lastEnd = later(lastEnd, reqTs)
		clientRealign, serverRealign = true, true
		return nil
	}
	// realignAnswer puts the server's stream at the start of the answer to the
	// command read at reqTs, after a response left out (fail): what the server
	// sent before that command was captured is the rest of the response left
	// out, which the command's floor drops (answerStartsAfter). A stream that
	// cannot be cut there stops the recording, as lost framing does — unless
	// BOTH per-connection framing-loss evidence AND a new kernel-skipped hook
	// call are present, and even then a hook-loss signal only ever justifies
	// leaving exchanges out (never taking an exchange up):
	//   - when an anchored packetWalk already lost packet-boundary sync inside
	//     a response-packet read (faultMidPacket, set ONLY when seq != nil and
	//     a header sequence-id rejection left walk mid-packet — impossible on a
	//     zero-byte-loss spec-compliant MySQL server), AND bytes already read
	//     crossed into this command's answer (errReadPastCommand) via a single
	//     straddling response packet (faultStraddleFirst < cmdFirst <=
	//     faultStraddleLast), leave this exchange out, reset packetWalk's
	//     exchange mark with cutUnproven=true, and keep advancing;
	//   - when faultMidPacket is true and packetWalk is still mid-packet at the
	//     clean chunk boundary (walk.midPacket()), save the un-reanchored walk
	//     in shadowWalk, retire lossResync, and full-protocol-frame this
	//     command's response as a non-emitting re-anchor proof exchange
	//     (reanchoring=true): it NEVER emits a mock, any framing fault stops
	//     closed, walk re-anchors at the top of the loop once the response is
	//     read whole, and confirmation at the next command requires both capture
	//     order (0 leftover bytes) and shadowWalk still mid-packet (2-exchange
	//     defense-in-depth against 1- and 2-exchange corrupted-header split
	//     tails, checked on both the re-anchor exchange and the first recorded
	//     exchange after it).
	skipUnderHookLoss := func(reqTs time.Time, cmdBuf []byte, reason, warnMsg string, err error, nextStep string) {
		leaveOut(sess, reqTs, later(reqTs, sess.DestStream.LastReadTime()), fmt.Errorf("%s", reason))
		warnLimited(logger, sess, warnMsg, err, nextStep)
		clearSkippedCommandState(decodeCtx, clientKey, cmdBuf)
		malformed = nil
		lastEnd = later(lastEnd, reqTs)
		clientRealign = true
	}
	realignAnswer := func(reqTs time.Time, cmdFirst, cmdLast uint32, respFirst byte, cmdBuf []byte) (bool, bool, error) {
		before := sess.DestStream.Consumed()
		err := answerStartsAfter(sess, cmdFirst, cmdLast)
		straddled := cmdFirst != 0 &&
			faultStraddleFirst != 0 &&
			(fakeconn.Chunk{ConnSeq: faultStraddleFirst}).CapturedBefore(cmdFirst) &&
			!(fakeconn.Chunk{ConnSeq: faultStraddleLast}).CapturedBefore(cmdFirst)
		if errors.Is(err, errReadPastCommand) &&
			faultMidPacket &&
			straddled &&
			hasNewHookLoss() {
			hadPerConnResync = true
			skipUnderHookLoss(reqTs, cmdBuf,
				"its answer was already read into after a capture hook miss; it is left out alone, and the connection's recording goes on from a later command",
				"V2: mysql exchange left out while resyncing after a capture hook miss; the connection's recording goes on from a later command",
				err,
				"user traffic is unaffected. The previous response crossed into this command's answer after a kernel-skipped capture hook; the test cases recorded over this exchange are left out of the recording, and the connection's later queries are recorded")
			walk.mark(respFirst)
			cutUnproven = true
			return true, false, nil
		}
		if err == nil {
			if why := walk.cut(respFirst, cutUnproven); why != "" {
				if faultMidPacket && walk.midPacket() && hasNewHookLoss() {
					hadPerConnResync = true
					shadowWalk = *walk
					serverRealign = false
					faultStraddleFirst, faultStraddleLast = 0, 0
					faultMidPacket = false
					retireLossResync()
					warnLimited(logger, sess,
						"V2: mysql exchange left out to re-anchor packet walk after a capture hook miss; the connection's recording goes on from a later command",
						fmt.Errorf("the server's packets do not show the response left out ended at the cut: %s", why),
						"user traffic is unaffected. The packet walk lost boundary after a kernel-skipped capture hook; this exchange's response is framed to prove the boundary and left out so the connection's later queries are recorded")
					return false, true, nil
				}
				err = fmt.Errorf("the server's packets do not show the response left out ended at the cut: %s", why)
			}
		}
		if err != nil {
			if streamEnded(err) {
				return false, false, err
			}
			err = framingLost("the answer to the command after a response left out cannot be found on the server's stream: %v", err)
			warnFramingLost(logger, sess, "V2: mysql response framing lost; the connection is no longer recorded", err)
			return false, false, leaveOutInFlight(sess, reqTs, err)
		}
		serverRealign = false
		faultStraddleFirst, faultStraddleLast = 0, 0
		faultMidPacket = false
		retireLossResync()
		logger.Debug("V2: skipped the rest of a mysql response left out; the recording goes on from the next command",
			zap.String("connID", sess.ClientConnID), zap.Int64("skippedBytes", sess.DestStream.Consumed()-before))
		return false, false, nil
	}
	// The loop does not end on the context's end: at the recording's stop a
	// recorder behind its capture still holds commands and answers the relay
	// captured before it, and records every one it reads whole. Its streams
	// end the loop (the relay ends them once it has handed on what it
	// captured, and the supervisor's abort closes them), and its reads
	// (readPacket, readPacketChecked) take no context, so none ends on the
	// stop and none waits on the network. A loop that returned on the
	// context's end lost those exchanges with nothing recording, leaving out
	// or reporting them.
	for {
		inResp = false
		if !serverRealign {
			lastAnswerSeq = sess.DestStream.LastReadConnSeq()
			// Every server byte read so far was read in whole packets, and
			// the last exchange's without a fault. None read yet (a stream
			// joined mid-connection, its commands so far without an answer)
			// shows no boundary.
			if lastAnswerSeq != 0 {
				walk.anchor()
			}
		}
		if taken != nil && !taken.read {
			// The exchange taken up was handled (recorded and held, or left
			// out) without a fault: its answer ended at the last byte read.
			taken.read = true
		}
		var cmdBuf []byte
		var err error
		// first is the chunk the command starts in (none for the command the
		// handshake read).
		var first fakeconn.Chunk
		// The sequence id the response starts at: 1, or more after a command
		// that continued over several packets.
		var respFirst byte
		joined := false
		if firstCmd != nil {
			// A command the post-TLS handshake pre-read off ClientStream to
			// distinguish HandshakeResponse41 from a mid-stream command (see
			// v2HandshakeResult.firstCmd). Consume it once, then fall back to
			// reading the stream normally. It is a command by construction
			// (the handshake hands one over only when its sequence id is 0).
			cmdBuf, respFirst, firstCmd = firstCmd, firstCmdRespSeq, nil
			joined = continues(cmdBuf)
		} else if clientRealign {
			clientRealign = false
			cmdBuf, respFirst, joined, first, err = nextCommandAfterFault(ctx, logger, sess, walk)
			if err != nil {
				if errors.Is(err, ErrFramingLost) {
					warnFramingLost(logger, sess, "V2: mysql client stream cannot be taken up after a response left out; the connection is no longer recorded", err)
					// The command it could not take up was sent after the
					// exchange left out: its exchange is the one the recording
					// stops in (leaveOutInFlight), from then, as for client
					// bytes lost.
					return leaveOutInFlight(sess, lastEnd, err)
				}
				return err
			}
		} else {
			var cs commandSeq
			// While a PREPARE is held, the server's bytes after its
			// definitions are still its own (heldPrepare), and while an
			// exchange taken up is held, what the server sent next is what
			// confirms it or not (takenUp.confirm), and while a command
			// without an answer that did not decode is unanswered, an ERR
			// the server sent to it is its own (takeMalformedAnswers): the
			// floor stays below all three. A re-align's cut is the floor's
			// (answerStartsAfter): it drops such an ERR with the rest of the
			// response left out.
			if first, err = sess.NextRequest(models.MySQL, held != nil || taken != nil || len(malformed) > 0 && !serverRealign); err == nil {
				cmdBuf, err = readPacketChecked(logger, sess.ClientStream, cs.take)
			}
			respFirst, joined = cs.next, cs.joined
			if err != nil {
				if taken != nil && streamEnded(err) {
					// The client's stream ended with the exchange taken up
					// held: no command after it, so nothing confirms it
					// (takenUp.confirm). It is left out, and a PREPARE held
					// for its framing besides (heldPrepare.end does not
					// confirm it).
					t := taken
					taken = nil
					why := notRecorded("the answer taken up after a response left out is not confirmed: the client's stream ended with no command after it whose answer would confirm it")
					if t.emit != nil {
						leaveOut(sess, t.reqTs, t.resTs, why)
					}
					if h := held; h != nil {
						held = nil
						h.leaveOut(sess, decodeCtx, why)
					}
					t.flush()
				}
				if held != nil && (errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed)) {
					// The client's stream ended with a PREPARE held: what the
					// server sent after it is all on its stream, and an ERR
					// 1835 to a command without an answer that did not decode
					// after it is that command's answer. At the recording's
					// stop too: the relay ends both streams once it has
					// handed on what it captured before the stop.
					h := held
					held = nil
					if endErr := h.end(ctx, logger, sess, decodeCtx, malformed); endErr != nil {
						if overlap.active() {
							if isContextCancelled(ctx, endErr) {
								overlap.discard(sess, lastEnd)
								if errors.Is(endErr, context.Canceled) || errors.Is(endErr, context.DeadlineExceeded) {
									return endErr
								}
								return ctx.Err()
							}
							stopTs, _ := overlap.discard(sess, lastEnd)
							reportFault(logger, sess, endErr, false)
							return leaveOutInFlight(sess, stopTs, endErr)
						}
						reportFault(logger, sess, endErr, false)
						return endErr
					}
				}
				if overlap.active() && streamEndedCleanly(ctx, err) && len(malformed) == 0 {
					overlap.flush(sess)
				}
				if errors.Is(err, ErrFramingLost) {
					stopTs := lastEnd
					if overlap.active() {
						stopTs, _ = overlap.discard(sess, lastEnd)
					}
					warnFramingLost(logger, sess, "V2: mysql client packet out of sequence; the connection is no longer recorded", err)
					// The command whose bytes were lost was sent after the
					// last exchange (or the handshake) ended: its exchange
					// is the one the recording stops in (leaveOutInFlight),
					// from then.
					return leaveOutInFlight(sess, stopTs, err)
				}
				return err
			}
			if !serverRealign && lastAnswerSeq != 0 && first.CapturedBefore(lastAnswerSeq) {
				// Captured before the last byte of the answer before it:
				// sent before the client could have read that answer whole.
				// No answer read yet (lastAnswerSeq 0) is none to compare
				// with. The command the handshake read is the first, and
				// the one taken up after a response left out comes while
				// the server's stream is realigned (serverRealign).
				pipelined = true
			}
		}
		// Chunk-derived timestamp: a ReadPacketBuffer has succeeded (either the
		// prefetch read in the handshake, or the read just above), so at least
		// one chunk has been consumed and LastReadTime is set.
		reqTs := sess.ClientStream.LastReadTime()
		cmdLast := sess.ClientStream.LastReadConnSeq()
		if overlap.active() && held == nil && len(malformed) == 0 && first.ConnSeq != 0 && !first.CapturedBefore(overlap.maxRespEnd) {
			overlap.flush(sess)
		}
		var respStartSeq uint32
		overlapHandled := false
		if answers(cmdBuf) {
			// t is the exchange taken up, confirmed at this command, the next
			// one the server answers, or the recording stops (takenUp).
			t := taken
			taken = nil
			// next is where the server's next bytes start: the answer after the
			// one taken up, or the ERR to a command before this one that did not
			// decode. It is peeked before a held PREPARE is settled, so it is
			// where the packet settle hands on (carry), if any, starts, and
			// peeked again when no packet is handed on: past what settle read,
			// if anything. A second peek with nothing read since finds the same
			// bytes.
			var next fakeconn.Chunk
			var nextErr error
			shadowStillMid := shadowWalk.midPacket()
			if serverRealign {
				// t is nil: an exchange taken up is confirmed or left out
				// before the next re-align.
				skipped, reanchoring, err := realignAnswer(reqTs, first.ConnSeq, sess.ClientStream.LastReadConnSeq(), respFirst, cmdBuf)
				if err != nil {
					return err
				}
				if skipped {
					continue
				}
				taken = &takenUp{reqTs: reqTs, first: respFirst, reanchoring: reanchoring, checkShadow: reanchoring}
				walk.mark(respFirst)
			} else if err := func() error {
				// settled: a PREPARE held for its framing is settled here.
				settled := held != nil
				// An end of the stream is read again by what reads on.
				next, nextErr = sess.DestStream.Peek()
				if t != nil && held != nil {
					// The PREPARE taken up, held for its framing: what settles
					// it is read before the exchange is confirmed, and the mock
					// it records waits for that.
					t.holdPrepare(held)
				}
				// The server's next bytes start its answer, after the EOF of
				// a PREPARE held for its framing if the server sent one. So a
				// held PREPARE is settled here, before the answer is read or
				// left out (settleHeld marks the walk again after its EOF):
				// the walk takes the bytes after the mark for the answer's,
				// and a fault that left the exchange out with the PREPARE
				// unsettled had it take the EOF for a packet of the answer
				// left out, and pass a re-align's cut where that answer had
				// not begun. The EOF is the PREPARE's own answer's last
				// packet, not the server's next bytes after the exchange
				// taken up: judged as those, it stopped a client that framed
				// with EOFs at every PREPARE taken up.
				walk.mark(respFirst)
				if err := settleHeld(commandByte(cmdBuf), respFirst, next.ConnSeq); err != nil {
					if handled, oerr := checkOverlapResponseErr(reqTs, err); handled {
						overlapHandled = true
						return oerr
					}
					return err
				}
				if settled && overlap.active() && held == nil && len(malformed) == 0 && first.ConnSeq != 0 && !first.CapturedBefore(overlap.maxRespEnd) {
					overlap.flush(sess)
				}
				if settled && t == nil && len(malformed) == 0 {
					// The PREPARE is settled, and nothing else keeps the floor
					// below this command (Session.NextRequest's answerUnread):
					// what the server sent before it was captured answers no
					// command sent after it, as the floor rules for every
					// command, so the floor is set here (Session.FloorAt). A
					// packet settle hands on that was captured before this
					// command is such a packet: no EOF came before it, so the
					// PREPARE's framing is settled all the same, and it is
					// dropped with the rest. Read as this command's answer, an
					// ERR the server sent unasked at sequence id 1 recorded it
					// with that ERR. While an exchange taken up is held, the
					// server's next bytes are judged first (takenUp.confirm)
					// and stop the recording when they were captured before
					// this command; while the server may still answer a
					// command without an answer that did not decode,
					// takeMalformedAnswers judges them and sets the floor.
					if carry != nil && next.CapturedBefore(first.ConnSeq) {
						logger.Debug("V2: dropped a server packet captured before the client's next command, after a PREPARE held for its framing: it answers no command sent after it",
							zap.String("connID", sess.ClientConnID), zap.Uint32("firstConnSeq", next.ConnSeq), zap.Int("bytes", len(carry)))
						carry = nil
						carrySeq = 0
					}
					sess.FloorAt(first.ConnSeq)
				}
				if carry == nil {
					// No packet is handed on: the server's next bytes start
					// past what settle read, if anything (the PREPARE's EOF,
					// or a packet dropped above).
					carrySeq = 0
					next, nextErr = sess.DestStream.Peek()
				}
				return nil
			}(); err != nil {
				if t != nil {
					if t.reanchoring {
						return stopIn(t, reqTs, err)
					}
					// The PREPARE taken up is left out (heldPrepare.settle),
					// or recorded as the server dropped the connection after
					// it: only then is there a mock to confirm. The packet it
					// read is no proof of either, and the re-align that the
					// fault takes up next (fail) proves its own cut.
					if t.emit != nil {
						if why := confirmTaken(t, first.ConnSeq, pipelined, next, nextErr, shadowStillMid); why != "" {
							return stopUnconfirmed(t, reqTs, why)
						}
					}
					t.release()
				}
				// After settle's framing fault (an EOF it could not tell, or a
				// packet that is neither the PREPARE's EOF nor this answer's
				// first), the ERRs a server sent to the commands
				// without an answer before this one that did not decode, and
				// any packet it sent before this command was captured (the rest
				// of the PREPARE's response among them), come next, before this
				// command's answer, and are no packets of it: walked as its,
				// they had the re-align's cut pass where none of that answer
				// had come, and a client that sent its next command before that
				// answer had the command recorded with it; cut off with that
				// answer, they stopped a client that waited for it, which main
				// records. So they are taken off the stream as at every command
				// the server answers (takeMalformedAnswers, which sets the
				// floor at this command), and the walk starts the answer after
				// them.
				//
				// proven: an ERR 1835 the server sent to one of those commands
				// was captured before this command. The server answers in
				// order, so the whole of the PREPARE's response, sent before
				// that ERR, was captured before this command too, and the
				// floor at this command leaves only this command's answer on
				// the stream: the first packet read there is its first, even
				// one off its sequence, a packet of the answer left out as at
				// any command, and the next cut is proven as at any response
				// left out. Walked from after that packet, a client that
				// waited for an answer of that one packet was stopped at the
				// cut, where main records the rest. With none taken, the
				// PREPARE's response may go on past this command (a client
				// that sent it before that response ended), so nothing proves
				// where this command's answer starts, and the packet a fault
				// of that read stopped at is no proof either: the walk starts
				// after it.
				//
				// Where settle read into what the server sent after this command
				// was captured (the chunk it read last was), every byte captured
				// before the command has left the server's stream, which holds a
				// direction's chunks in the order they were captured: the floor
				// has nothing to drop, and no ERR 1835 captured before the
				// command is left to take, so nothing proves the cut. And the
				// packet settle read may have been the whole of this command's
				// answer (an EOF it could not tell, from a server that sent one
				// to a client that negotiated CLIENT_DEPRECATE_EOF), so the
				// server's next bytes may come only after the client's next
				// command the server answers. Waited for here, they stalled the
				// parser with the client's bytes unread (a command without an
				// answer among them, which the client sends and then idles), and
				// a connection that sat idle so was retired as hung, its whole
				// recording lost. So nothing is read there, and the walk starts
				// the answer where the stream is. While a command without an
				// answer that did not decode is unanswered, the server's next
				// packet may be the ERR 1835 to it, captured after this command,
				// which cannot be told from this command's own answer
				// (takeMalformedAnswers): the walk is told (markUnjudged), and the
				// next cut is refused when the first packet it walked is one.
				// Where settle read nothing captured after the command, none of
				// its answer was read, and the reads below wait for it, as at
				// every command the server answers.
				if overlapHandled {
					return err
				}
				proven := false
				if last := sess.DestStream.LastReadConnSeq(); errors.Is(err, ErrFramingLost) && (last == 0 || !(fakeconn.Chunk{ConnSeq: last}).CapturedBefore(first.ConnSeq)) {
					sess.FloorAt(first.ConnSeq)
					if len(malformed) > 0 {
						walk.markUnjudged(respFirst)
					} else {
						walk.mark(respFirst)
					}
				} else if errors.Is(err, ErrFramingLost) {
					took, why, merr := takeMalformedAnswers(ctx, logger, sess, malformed, first.ConnSeq, respFirst, mysql.CommandStatusToString(commandByte(cmdBuf)), fakeconn.Chunk{}, &carry)
					malformed = nil
					if why != "" {
						return stopIn(nil, reqTs, found("V2: mysql ERR to a command without an answer cannot be told from the next answer", framingLost("%s", why)))
					}
					if merr != nil {
						// Nothing is handed on (carry) after a fault.
						err = merr
					}
					// The walk is marked again where the answer starts: at the
					// packet handed on, which is its first, or before the next
					// packet, which will be. Where reading that first packet
					// faulted, it was walked, and is a packet of the answer
					// left out when proven: the walk keeps it after the mark
					// it had, and a proven cut asks only where the walk since
					// that mark ended (packetWalk.cut). Unproven, the walk
					// starts after it.
					proven = took > 0
					switch {
					case proven && merr != nil:
					case carry != nil:
						walk.markAt(carry[3])
					default:
						_, _ = sess.DestStream.Peek()
						walk.mark(respFirst)
					}
				}
				malformed = nil
				if err := fail(reqTs, err, nil); err != nil {
					return err
				}
				// Unless proven, nothing proves where this command's answer
				// starts: settle read a packet that is neither the held
				// PREPARE's EOF nor that answer's first, or one that may be
				// either. So the next cut is proven only by a walk that starts
				// at that answer's own start (packetWalk.cut).
				cutUnproven = !proven
				continue
			}
			// The ERRs a server sent to the commands without an answer before
			// this one that did not decode (answeredIfMalformed).
			confirmAt := first.ConnSeq
			if len(malformed) > 0 {
				took, why, err := takeMalformedAnswers(ctx, logger, sess, malformed, first.ConnSeq, respFirst, mysql.CommandStatusToString(commandByte(cmdBuf)), next, &carry)
				if took > 0 {
					// The ERR, captured after the first of them, was its
					// answer: the server answered after it.
					confirmAt = malformed[0]
				}
				malformed = nil
				if why != "" {
					stop := found("V2: mysql ERR to a command without an answer cannot be told from the next answer", framingLost("%s", why))
					return stopIn(t, reqTs, stop)
				}
				if err != nil {
					if t != nil {
						if why := confirmTaken(t, confirmAt, pipelined, next, nextErr, shadowStillMid); why != "" {
							return stopUnconfirmed(t, reqTs, why)
						}
						t.release()
						shadowWalk.on = false
					}
					if err := fail(reqTs, err, nil); err != nil {
						return err
					}
					continue
				}
			}
			if t != nil {
				if why := confirmTaken(t, confirmAt, pipelined, next, nextErr, shadowStillMid); why != "" {
					return stopUnconfirmed(t, reqTs, why)
				}
				t.release()
				if t.reanchoring {
					// Keep shadowWalk alive across the first recorded exchange
					// too as 2-exchange defense-in-depth against 1- and
					// 2-exchange corrupted-header split tails.
					taken = &takenUp{reqTs: reqTs, first: respFirst, checkShadow: true}
				} else {
					shadowWalk.on = false
				}
			}
			// The server's stream is at this command's answer: what settle,
			// the ERRs to commands without an answer and the floor took off it
			// before that answer are no part of it, so the walk starts the
			// answer here. The floor drops what it drops as the next chunk is
			// waited for (Peek; an end of the stream is read again by what
			// reads on), so the walk is marked once that is done, or at the
			// answer's first packet when it was read (carry). Walked as the
			// answer's, a packet the server sent unasked at sequence id 1,
			// captured before this command, had the cut after an answer the
			// recorder cannot frame, none of it captured before the client's
			// next command, pass as though a packet of that answer came before
			// it (packetWalk.cut), and that next command was recorded with
			// this one's answer.
			if carry != nil {
				if carrySeq == 0 {
					carrySeq = sess.DestStream.LastReadConnSeq()
				}
				respStartSeq = carrySeq
				carrySeq = 0
				walk.markAt(carry[3])
			} else {
				if respChunk, peekErr := sess.DestStream.Peek(); peekErr == nil {
					respStartSeq = respChunk.ConnSeq
				}
				walk.mark(respFirst)
			}
			inResp, inRespReqTs = true, reqTs
		}

		cmdPkt, err := wire.DecodePayload(ctx, logger, cmdBuf, clientKey, decodeCtx)
		if err != nil {
			// Its response is on the server stream all the same: skipping the
			// command paired the next one with it. A query's or an execute's
			// response describes itself (OK, ERR, or a result set with its own
			// column definitions), so it is framed and the exchange left out;
			// any other's cannot be, and the recording stops.
			if !answers(cmdBuf) {
				// A command its client expects no answer to: it is left out
				// alone, and both streams are read on from where they are.
				// Re-aligning here cut the server's stream at the next
				// command where no response was left out, and a walk with no
				// answer read since the handshake stopped the connection at
				// that cut. A server may answer it all the same, for it does
				// not parse (answeredIfMalformed): whether it did is told at
				// the next command the server answers (takeMalformedAnswers),
				// and until then the floor stays below what the server sent.
				lastEnd = reqTs
				leaveOut(sess, reqTs, reqTs, fmt.Errorf("a %s that does not decode: %w", mysql.CommandStatusToString(cmdBuf[4]), err))
				if answeredIfMalformed(cmdBuf[4]) {
					if overlap.active() {
						stopTs, n := overlap.discard(sess, reqTs)
						desyncErr := found("V2: mysql malformed no-response command arrived while earlier responses overlapped later commands", framingLost("malformed %s arrived after %d exchange(s) whose responses overlapped later commands (an earlier response may have been dropped and answered by its ERR 1835)", mysql.CommandStatusToString(cmdBuf[4]), n))
						reportFault(logger, sess, desyncErr, false)
						return leaveOutInFlight(sess, stopTs, desyncErr)
					}
					malformed = append(malformed, first.ConnSeq)
				}
				continue
			}
			if len(cmdBuf) > 4 && (cmdBuf[4] == mysql.COM_QUERY || cmdBuf[4] == mysql.COM_STMT_EXECUTE) {
				op := cmdBuf[4]
				decodeCtx.LastOp.Store(clientKey, op)
				seq := responseSeq(mysql.CommandStatusToString(op), respFirst)
				_, resTs, rerr := collectResponseV2(ctx, logger, sess, decodeCtx, clientKey, op, &seq, &carry)
				decodeCtx.LastOp.Store(clientKey, wire.RESET)
				if rerr != nil && !errors.Is(rerr, errNotRecorded) {
					if err := fail(reqTs, rerr, &seq); err != nil {
						return err
					}
					continue
				}
				if op == mysql.COM_QUERY {
					decodeCtx.MarkDatabaseUnknown()
				}
				leaveOut(sess, reqTs, resTs, fmt.Errorf("a %s that does not decode: %w", mysql.CommandStatusToString(op), err))
				lastEnd = later(reqTs, resTs)
				inResp = false
				if taken == nil {
					if oerr := recordOrHold(reqTs, cmdLast, respStartSeq, 0, nil); oerr != nil {
						return oerr
					}
				}
				continue
			}
			err = found("V2: failed to decode mysql command", framingLost("a command that does not decode (%v), whose response it cannot frame", err))
			if err := fail(reqTs, err, nil); err != nil {
				return err
			}
			continue
		}

		stampStatementQuery(decodeCtx, cmdPkt)

		// No-response commands: emit immediately with empty response.
		// Response timestamp is
		// the command arrival time since no server response exists.
		if wire.IsNoResponseCommand(cmdPkt.Header.Type) {
			lastEnd = reqTs
			if joined {
				// COM_STMT_SEND_LONG_DATA can carry 16 MiB or more.
				leaveOut(sess, reqTs, reqTs, oversizedNotRecorded(cmdPkt.Header.Type, "command"))
				continue
			}
			currentDB := decodeCtx.Database
			currentDBUnknown := decodeCtx.DatabaseUnknown
			emit := func() {
				emitMockV2WithDB(ctx, sess, []mysql.Request{{PacketBundle: *cmdPkt}}, nil, "mocks",
					cmdPkt.Header.Type, "NO Response Packet", reqTs, reqTs, currentDB, currentDBUnknown)
			}
			if held != nil && !overlap.active() {
				// Recorded behind the PREPARE, in the order sent.
				held.queue(sess, emit)
				continue
			}
			if overlap.active() {
				// Recorded behind the held overlap chain, in the order sent.
				overlap.queueNoResp(sess, reqTs, int64(len(cmdBuf))+heldExchangeOverhead, emit)
				if oerr := enforceOverlapCap(reqTs, nil); oerr != nil {
					return oerr
				}
				continue
			}
			if taken != nil {
				// Recorded behind the exchange taken up, in the order sent.
				taken.queue(sess, emit)
				continue
			}
			emit()
			continue
		}
		if strings.HasPrefix(cmdPkt.Header.Type, "0x") {
			// A command this recorder has no decoder for. It has a response
			// (every command but the no-response ones above does): recording
			// the command as answering nothing paired the next command with
			// its response. One whose reply is a single packet is framed and
			// left out, and so is a cursor's COM_STMT_FETCH, whose reply
			// frames itself; any other's reply cannot be framed.
			if cmdBuf[4] == comStmtFetch {
				seq := responseSeq("COM_STMT_FETCH", respFirst)
				if err := frameFetchReply(ctx, logger, sess, decodeCtx, &seq, &carry); err != nil {
					if err := fail(reqTs, err, &seq); err != nil {
						return err
					}
					continue
				}
				decodeCtx.LastOp.Store(clientKey, wire.RESET)
				resTs := sess.DestStream.LastReadTime()
				lastEnd = later(reqTs, resTs)
				leaveOut(sess, reqTs, resTs, notRecorded("the replayer cannot serve a cursor's COM_STMT_FETCH"))
				inResp = false
				if taken == nil {
					if oerr := recordOrHold(reqTs, cmdLast, respStartSeq, 0, nil); oerr != nil {
						return oerr
					}
				}
				continue
			}
			shape, known := singlePacketReply[cmdBuf[4]]
			if !known {
				err := found("V2: unsupported mysql command", framingLost("command %s, whose response it cannot frame", cmdPkt.Header.Type))
				if err := fail(reqTs, err, nil); err != nil {
					return err
				}
				continue
			}
			seq := responseSeq(cmdPkt.Header.Type, respFirst)
			reply, err := firstResponsePacket(ctx, logger, sess, &seq, &carry)
			if err != nil {
				if err := fail(reqTs, err, &seq); err != nil {
					return err
				}
				continue
			}
			if len(reply) < 5 || !shape(reply[4]) {
				err := framingLostAt(logger, sess, "command %s answered with a packet that is not its reply", cmdPkt.Header.Type)
				if err := fail(reqTs, err, &seq); err != nil {
					return err
				}
				continue
			}
			decodeCtx.LastOp.Store(clientKey, wire.RESET)
			resTs := sess.DestStream.LastReadTime()
			lastEnd = later(reqTs, resTs)
			leaveOut(sess, reqTs, resTs, fmt.Errorf("command %s has no decoder", cmdPkt.Header.Type))
			inResp = false
			if taken == nil {
				if oerr := recordOrHold(reqTs, cmdLast, respStartSeq, 0, nil); oerr != nil {
					return oerr
				}
			}
			continue
		}

		// Load lastOp for response shape.
		lastOp, _ := decodeCtx.LastOp.Load(clientKey)

		respBytesBefore := sess.DestStream.Consumed()
		carryBytes := int64(len(carry))
		seq := responseSeq(cmdPkt.Header.Type, respFirst)
		respBundle, resTs, err := collectResponseV2(ctx, logger, sess, decodeCtx, clientKey, lastOp, &seq, &carry)
		if err == nil && (joined || seq.oversized) {
			// Framed, so the connection's recording goes on; not replayable,
			// so the exchange is left out.
			what := "command"
			if !joined {
				what = "response packet"
			}
			err = oversizedNotRecorded(cmdPkt.Header.Type, what)
		}
		if errors.Is(err, errNotRecorded) {
			if respBundle != nil {
				sp, _ := respBundle.Message.(*mysql.StmtPrepareOkPacket)
				forgetPrepared(decodeCtx, sp)
			}
			if decodeCtx.MayChangeDatabase(cmdPkt) {
				decodeCtx.MarkDatabaseUnknown()
			}
			decodeCtx.LastOp.Store(clientKey, wire.RESET)
			leaveOut(sess, reqTs, resTs, err)
			lastEnd = later(reqTs, resTs)
			inResp = false
			if taken == nil {
				if oerr := recordOrHold(reqTs, cmdLast, respStartSeq, 0, nil); oerr != nil {
					return oerr
				}
			}
			continue
		}
		if err != nil {
			if err := fail(reqTs, err, &seq); err != nil {
				return err
			}
			continue
		}
		inResp = false
		if why := responseImpossibleForCommand(decodeCtx, cmdPkt, respBundle); why != "" {
			if respBundle != nil {
				sp, _ := respBundle.Message.(*mysql.StmtPrepareOkPacket)
				forgetPrepared(decodeCtx, sp)
			}
			return stopResponseMismatch(reqTs, why)
		}
		lastEnd = later(reqTs, resTs)
		rememberPrepared(decodeCtx, cmdPkt, respBundle)
		currentDB := decodeCtx.Database
		currentDBUnknown := decodeCtx.DatabaseUnknown
		decodeCtx.UpdateDatabaseFromCommand(cmdPkt, respBundle)

		mockType := "mocks"
		if cmdPkt.Header.Type == mysql.CommandStatusToString(mysql.COM_STMT_PREPARE) {
			mockType = "connection"
		}

		record := func(resTs time.Time) {
			emitMockV2WithDB(ctx, sess,
				[]mysql.Request{{PacketBundle: *cmdPkt}},
				[]mysql.Response{{PacketBundle: *respBundle}},
				mockType,
				cmdPkt.Header.Type,
				respBundle.Header.Type,
				reqTs, resTs, currentDB, currentDBUnknown)
		}
		if taken != nil && taken.reanchoring {
			// A re-anchor proof exchange never records a mock under a hook-loss
			// signal: once confirmed, it is left out cleanly as an orphan span.
			record = func(resTs time.Time) {
				leaveOut(sess, reqTs, resTs, fmt.Errorf("its response was framed to re-anchor packet walk after a capture hook miss; it is left out alone, and the connection's recording goes on from its next command"))
			}
		}
		respWireBytes := sess.DestStream.Consumed() - respBytesBefore
		if respWireBytes < 0 {
			respWireBytes = 0
		}
		heldBytes := int64(len(cmdBuf)) + respWireBytes + carryBytes + heldExchangeOverhead
		if sp, ok := respBundle.Message.(*mysql.StmtPrepareOkPacket); ok && leavesFramingOpen(decodeCtx, sp) {
			// Its response is read whole: holding it is no pending work. The
			// EOF after its definitions, if the server sent one, was captured
			// before the client's next command: the floor stays below it
			// while the PREPARE is held (Session.NextRequest's answerUnread).
			recFn := record
			respEnd := sess.DestStream.LastReadConnSeq()
			if respEnd == 0 {
				respEnd = respStartSeq
			}
			holdOverlap := overlap.active()
			if !holdOverlap && taken == nil {
				if !reqTs.IsZero() {
					sess.ClientStream.HoldFrom(reqTs)
				}
				holdOverlap = shouldHoldForOverlap(sess, cmdLast, respEnd)
				if !holdOverlap {
					sess.ClientStream.HoldFrom(time.Time{})
				}
			}
			if taken == nil && holdOverlap {
				slot := overlap.reservePrepare(sess, reqTs, respEnd, heldBytes)
				if oerr := enforceOverlapCap(reqTs, func() { forgetPrepared(decodeCtx, sp) }); oerr != nil {
					return oerr
				}
				recFn = func(rt time.Time) {
					slot(func() { record(rt) })
				}
			}
			held = &heldPrepare{what: seq.what, sp: sp, eofSeq: seq.next, reqTs: reqTs, resTs: resTs, record: recFn}
			clearPending(sess)
			continue
		}
		if taken != nil {
			// The exchange taken up after a response left out: held until the
			// next answer confirms it (takenUp).
			taken.emit, taken.resTs = func() { record(resTs) }, resTs
			clearPending(sess)
			continue
		}
		if oerr := recordOrHold(reqTs, cmdLast, respStartSeq, heldBytes, func() { record(resTs) }); oerr != nil {
			return oerr
		}
	}
}

// collectResponseV2 reads the response to the current command. It
// returns the assembled response bundle and the timestamp of the last
// chunk that arrived. Single-packet responses (OK/ERR) are returned as
// decoded. Multi-packet responses (result sets, stmt-prepare ok) are
// assembled packet by packet.
//
// Every packet's sequence id is checked (packetSeq), and a head that does not
// decode ends the recording with ErrFramingLost: it never returns a nil bundle
// for the caller to skip, because the rest of a skipped response is still on
// the stream.
func collectResponseV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, clientKey net.Conn, lastOp byte, seq *packetSeq, carry *[]byte) (*mysql.PacketBundle, time.Time, error) {
	command := seq.what
	firstBuf, err := firstResponsePacket(ctx, logger, sess, seq, carry)
	if err != nil {
		return nil, sess.DestStream.LastReadTime(), err
	}
	firstPkt, err := wire.DecodePayload(ctx, logger, firstBuf, clientKey, decodeCtx)
	if err != nil {
		err = found("V2: failed to decode mysql response head", framingLost("the %s response's first packet does not decode: %v", command, err))
		return nil, sess.DestStream.LastReadTime(), err
	}

	// Simple single-packet case: OK/ERR. An OK that says more results follow
	// is the first of several (the last result of a CALL is one).
	if firstPkt.Header.Type == mysql.StatusToString(mysql.OK) {
		if okMoreResults(firstBuf) {
			return nil, sess.DestStream.LastReadTime(), moreResults(ctx, logger, sess, decodeCtx, seq, command)
		}
		return firstPkt, sess.DestStream.LastReadTime(), nil
	}
	if firstPkt.Header.Type == mysql.StatusToString(mysql.ERR) {
		return firstPkt, sess.DestStream.LastReadTime(), nil
	}

	// Multi-packet dispatch keyed on lastOp (the command just issued).
	switch lastOp {
	case mysql.COM_QUERY:
		rs, ok := firstPkt.Message.(*mysql.TextResultSet)
		if !ok {
			return nil, sess.DestStream.LastReadTime(), notAResponseHead(logger, sess, command, firstPkt)
		}
		ts, err := assembleTextResultSetV2(ctx, logger, sess, decodeCtx, firstPkt, rs, seq)
		if err != nil {
			return nil, ts, err
		}
		decodeCtx.LastOp.Store(clientKey, wire.RESET)
		if rs.FinalResponse != nil && terminatorMoreResults(rs.FinalResponse.Data) {
			return nil, ts, moreResults(ctx, logger, sess, decodeCtx, seq, command)
		}
		return firstPkt, ts, nil

	case mysql.COM_STMT_EXECUTE:
		rs, ok := firstPkt.Message.(*mysql.BinaryProtocolResultSet)
		if !ok {
			return nil, sess.DestStream.LastReadTime(), notAResponseHead(logger, sess, command, firstPkt)
		}
		ts, err := assembleBinaryResultSetV2(ctx, logger, sess, decodeCtx, firstPkt, rs, seq)
		if err != nil {
			return nil, ts, err
		}
		decodeCtx.LastOp.Store(clientKey, wire.RESET)
		if rs.FinalResponse != nil && terminatorMoreResults(rs.FinalResponse.Data) {
			return nil, ts, moreResults(ctx, logger, sess, decodeCtx, seq, command)
		}
		return firstPkt, ts, nil

	case mysql.COM_STMT_PREPARE:
		sp, ok := firstPkt.Message.(*mysql.StmtPrepareOkPacket)
		if !ok {
			return nil, sess.DestStream.LastReadTime(), notAResponseHead(logger, sess, command, firstPkt)
		}
		ts, err := assembleStmtPrepareV2(ctx, logger, sess, decodeCtx, sp, seq)
		if err != nil {
			forgetPrepared(decodeCtx, sp)
			return nil, ts, err
		}
		decodeCtx.LastOp.Store(clientKey, mysql.OK)
		return firstPkt, ts, nil

	case mysql.COM_STATISTICS, mysql.COM_DEBUG:
		// Answered with one packet that is neither OK nor ERR: a string, an
		// EOF.
		return firstPkt, sess.DestStream.LastReadTime(), nil

	default:
		// Every other command is answered with OK or ERR. Anything else is the
		// start of an exchange this recorder does not follow (the auth
		// exchange inside COM_CHANGE_USER): recorded as the whole answer, it
		// would be a mock short of its reply.
		return nil, sess.DestStream.LastReadTime(), notAResponseHead(logger, sess, command, firstPkt)
	}
}

// moreResults reads the rest of a response whose result (the one just read)
// says more results follow: each result after it, to the one that does not, or
// to an ERR. It frames them with the sequence ids checked, and reports the
// exchange as not recorded: a mock holds one result, so a CALL's or a
// multi-statement query's would replay a different answer than the server
// gave.
func moreResults(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, seq *packetSeq, command string) error {
	for {
		head, err := readResponsePacket(ctx, logger, sess, seq, "head of a further result")
		if err != nil {
			return err
		}
		if len(head) < 5 {
			return framingLostAt(logger, sess, "the head of a further result of the %s response is empty", command)
		}
		switch head[4] {
		case mysql.ERR:
			return notRecorded("the %s response holds more than one result", command)
		case mysql.OK:
			if !okMoreResults(head) {
				return notRecorded("the %s response holds more than one result", command)
			}
			continue
		case mysql.EOF, mysql.LocalInFile:
			return framingLostAt(logger, sess, "a %#x packet where a further result of the %s response must start", head[4], command)
		}
		// The head is the result's column count, framed as the connection
		// negotiated: under MariaDB's metadata cache the count is followed by
		// its metadata-follows byte (rowscols.DecodeColumnCount), and a result
		// without its definitions cannot be framed by reading them.
		framing := decodeCtx.MetadataFraming()
		cols, isNull, n := mysqlUtils.ReadLengthEncodedInteger(head[4:])
		size := 4 + n
		if framing.MetadataFollows() {
			size++
		}
		if isNull || n == 0 || size != len(head) || cols == 0 {
			return framingLostAt(logger, sess, "the head of a further result of the %s response is not a column count", command)
		}
		if _, err := rowscols.DecodeColumnCount(ctx, logger, head[4:], framing); err != nil {
			return framingLostAt(logger, sess, "the head of a further result of the %s response: %v", command, err)
		}
		for i := uint64(0); i < cols; i++ {
			if _, err := readResponsePacket(ctx, logger, sess, seq, "column definition"); err != nil {
				return err
			}
		}
		_, pending, err := afterDefinitions(ctx, logger, sess, decodeCtx, seq)
		if err != nil {
			return err
		}
		for {
			row, err := nextPacket(ctx, logger, sess, seq, &pending, "row")
			if err != nil {
				return err
			}
			if rowIsAnError(row) {
				return notRecorded("the %s response holds more than one result", command)
			}
			if mysqlUtils.IsResultSetTerminator(row, decodeCtx.DeprecateEOF()) {
				if err := terminatorFits(logger, sess, decodeCtx, row, command); err != nil {
					return err
				}
				if terminatorMoreResults(row) {
					break
				}
				return notRecorded("the %s response holds more than one result", command)
			}
		}
	}
}

// framingLostAt is framingLost found in a response (found), logged where what
// follows from it is decided (reportFault).
func framingLostAt(logger *zap.Logger, sess *supervisor.Session, format string, args ...any) error {
	return found("V2: mysql response framing lost", framingLost(format, args...))
}

// undecodable is the lost framing a definition or a row that does not decode
// shows. Its header's sequence id checked out, so it is lost framing all the
// same: a header misread out of row data that passed the check by chance (1 in
// 256), or a packet short of the bytes a hole took. It is reported as framing
// loss is (ErrFramingLost, logged at WARN, rate-limited), not as an error of
// the integration.
func undecodable(logger *zap.Logger, sess *supervisor.Session, seq *packetSeq, part string, n any, err error) error {
	return framingLostAt(logger, sess, "%s %v of the %s response does not decode: %v", part, n, seq.what, err)
}

// terminatorFits checks a result set's terminator against the framing the
// connection negotiated. Under CLIENT_DEPRECATE_EOF the terminator is an OK
// packet (at least 7 bytes), never a legacy 5-byte EOF: seeing one means the
// client did not negotiate it (a connection joined mid-stream, whose framing
// was assumed), and that EOF is the one that ends the column definitions, not
// the rows.
func terminatorFits(logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, buf []byte, command string) error {
	if decodeCtx.DeprecateEOF() && mysqlUtils.IsEOFPacket(buf) {
		return framingLostAt(logger, sess, "a legacy EOF in the rows of the %s response, on a connection framed for CLIENT_DEPRECATE_EOF", command)
	}
	return nil
}

// notAResponseHead is the lost framing of a response whose first packet is
// neither OK, ERR nor the head of the response its command gets (an EOF
// where a result set must start): the packet belongs to something else.
func notAResponseHead(logger *zap.Logger, sess *supervisor.Session, command string, head *mysql.PacketBundle) error {
	return found("V2: failed to decode mysql response head", framingLost("the %s response starts with a %s packet", command, head.Header.Type))
}

// readResponsePacket reads the next packet of a response off DestStream,
// refusing it on its header when its sequence id is not the next one (see
// packetSeq), before waiting for the payload that header claims.
func readResponsePacket(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, seq *packetSeq, part string) ([]byte, error) {
	var pktStart uint32
	if p, perr := sess.DestStream.Peek(); perr == nil {
		pktStart = p.ConnSeq
	}
	buf, err := readPacketChecked(logger, sess.DestStream, func(header []byte) error {
		return seq.take(header, part)
	})
	seq.recordStraddle(pktStart, sess.DestStream.LastReadConnSeq())
	if err != nil {
		if errors.Is(err, ErrFramingLost) {
			err = found("V2: mysql response packet out of sequence", err)
		}
		return nil, err
	}
	return buf, nil
}

// readEOFPacket reads the EOF packet that, without CLIENT_DEPRECATE_EOF, ends
// a run of column (or parameter) definitions. Any other packet there means the
// definitions were not where this recorder read them.
func readEOFPacket(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, seq *packetSeq, part string) ([]byte, error) {
	buf, err := readResponsePacket(ctx, logger, sess, seq, part)
	if err != nil {
		return nil, err
	}
	if !mysqlUtils.IsEOFPacket(buf) {
		return nil, framingLostAt(logger, sess, "the %s of the %s response is not an EOF packet", part, seq.what)
	}
	return buf, nil
}

func assembleTextResultSetV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, headPkt *mysql.PacketBundle, rs *mysql.TextResultSet, seq *packetSeq) (time.Time, error) {
	ts := sess.DestStream.LastReadTime()
	// Read column definitions.
	for i := uint64(0); i < rs.ColumnCount; i++ {
		buf, err := readResponsePacket(ctx, logger, sess, seq, "column definition")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		col, _, err := rowscols.DecodeColumn(ctx, logger, buf, decodeCtx.MetadataFraming())
		if err != nil {
			return ts, undecodable(logger, sess, seq, "column definition", i, err)
		}
		rs.Columns = append(rs.Columns, col)
	}

	// EOF after columns unless CLIENT_DEPRECATE_EOF.
	eofBuf, pending, err := afterDefinitions(ctx, logger, sess, decodeCtx, seq)
	if err != nil {
		return ts, err
	}
	ts = sess.DestStream.LastReadTime()
	rs.EOFAfterColumns = eofBuf

	// Rows until terminator.
	for {
		buf, err := nextPacket(ctx, logger, sess, seq, &pending, "row")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		if mysqlUtils.IsResultSetTerminator(buf, decodeCtx.DeprecateEOF()) {
			if err := terminatorFits(logger, sess, decodeCtx, buf, seq.what); err != nil {
				return ts, err
			}
			respType := mysql.StatusToString(mysql.EOF)
			if decodeCtx.DeprecateEOF() && mysqlUtils.IsOKReplacingEOF(buf) {
				respType = mysql.StatusToString(mysql.OK)
			}
			rs.FinalResponse = &mysql.GenericResponse{Data: buf, Type: respType}
			// Preserve the wire Header the initial DecodePayload set;
			// only the bundle Header needs the result-set type set.
			headPkt.Header.Type = string(mysql.Text)
			return ts, nil
		}
		if rowIsAnError(buf) {
			return ts, notRecorded("the %s response ends with an error after %d rows", seq.what, len(rs.Rows))
		}
		row, _, err := rowscols.DecodeTextRow(ctx, logger, buf, rs.Columns)
		if err != nil {
			// Not skipped: a mock without this row replays a different
			// answer than the server gave. The error retires the parser, and
			// the supervisor names the test cases the connection leaves out.
			return ts, undecodable(logger, sess, seq, "row", len(rs.Rows), err)
		}
		rs.Rows = append(rs.Rows, row)
	}
}

func assembleBinaryResultSetV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, headPkt *mysql.PacketBundle, rs *mysql.BinaryProtocolResultSet, seq *packetSeq) (time.Time, error) {
	ts := sess.DestStream.LastReadTime()
	for i := uint64(0); i < rs.ColumnCount; i++ {
		buf, err := readResponsePacket(ctx, logger, sess, seq, "column definition")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		col, _, err := rowscols.DecodeColumn(ctx, logger, buf, decodeCtx.MetadataFraming())
		if err != nil {
			return ts, undecodable(logger, sess, seq, "column definition", i, err)
		}
		rs.Columns = append(rs.Columns, col)
	}
	eofBuf, pending, err := afterDefinitions(ctx, logger, sess, decodeCtx, seq)
	if err != nil {
		return ts, err
	}
	ts = sess.DestStream.LastReadTime()
	rs.EOFAfterColumns = eofBuf
	if opensCursor(eofBuf) {
		// The execute opened a cursor: its rows stay on the server until the
		// client asks for them (COM_STMT_FETCH), and the response ends here.
		// Recorded as it is, with no rows and nothing after the EOF, it replays
		// what the server answered.
		headPkt.Header.Type = string(mysql.Binary)
		return ts, nil
	}
	for {
		buf, err := nextPacket(ctx, logger, sess, seq, &pending, "row")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		if mysqlUtils.IsResultSetTerminator(buf, decodeCtx.DeprecateEOF()) {
			if err := terminatorFits(logger, sess, decodeCtx, buf, seq.what); err != nil {
				return ts, err
			}
			respType := mysql.StatusToString(mysql.EOF)
			if decodeCtx.DeprecateEOF() && mysqlUtils.IsOKReplacingEOF(buf) {
				respType = mysql.StatusToString(mysql.OK)
			}
			rs.FinalResponse = &mysql.GenericResponse{Data: buf, Type: respType}
			headPkt.Header.Type = string(mysql.Binary)
			return ts, nil
		}
		if rowIsAnError(buf) {
			return ts, notRecorded("the %s response ends with an error after %d rows", seq.what, len(rs.Rows))
		}
		row, _, err := rowscols.DecodeBinaryRow(ctx, logger, buf, rs.Columns)
		if err != nil {
			// Not skipped, for the reason given in assembleTextResultSetV2.
			return ts, undecodable(logger, sess, seq, "row", len(rs.Rows), err)
		}
		rs.Rows = append(rs.Rows, row)
	}
}

func assembleStmtPrepareV2(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, sp *mysql.StmtPrepareOkPacket, seq *packetSeq) (time.Time, error) {
	ts := sess.DestStream.LastReadTime()
	// With one run of definitions and the framing only assumed, what follows
	// the run is its EOF or the next command's answer: the response ends with
	// the run, and the caller holds the PREPARE until the next response
	// settles it (heldPrepare).
	open := leavesFramingOpen(decodeCtx, sp)
	// Param defs.
	for i := uint16(0); i < sp.NumParams; i++ {
		buf, err := readResponsePacket(ctx, logger, sess, seq, "parameter definition")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		col, _, err := rowscols.DecodeColumn(ctx, logger, buf, decodeCtx.MetadataFraming())
		if err != nil {
			return ts, undecodable(logger, sess, seq, "parameter definition", i, err)
		}
		sp.ParamDefs = append(sp.ParamDefs, col)
	}
	var pending []byte
	if sp.NumParams > 0 && !open {
		eofBuf, next, err := afterDefinitions(ctx, logger, sess, decodeCtx, seq)
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		sp.EOFAfterParamDefs, pending = eofBuf, next
	}
	// Column defs.
	for i := uint16(0); i < sp.NumColumns; i++ {
		buf, err := nextPacket(ctx, logger, sess, seq, &pending, "column definition")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		col, _, err := rowscols.DecodeColumn(ctx, logger, buf, decodeCtx.MetadataFraming())
		if err != nil {
			return ts, undecodable(logger, sess, seq, "column definition", i, err)
		}
		sp.ColumnDefs = append(sp.ColumnDefs, col)
	}
	if sp.NumColumns > 0 && !decodeCtx.DeprecateEOF() {
		buf, err := readEOFPacket(ctx, logger, sess, seq, "packet after the column definitions")
		if err != nil {
			return ts, err
		}
		ts = sess.DestStream.LastReadTime()
		sp.EOFAfterColumnDefs = buf
	}
	return ts, nil
}

// afterDefinitions reads what ends a run of definitions. With EOF framing that
// is an EOF packet (eof). Under CLIENT_DEPRECATE_EOF it is nothing. When the
// framing is only assumed (DecodeContext.FramingAssumed), the next packet
// settles it: a legacy EOF means the client never negotiated
// CLIENT_DEPRECATE_EOF, and the connection is framed with EOFs from here (eof);
// anything else is the first packet after the definitions under
// CLIENT_DEPRECATE_EOF, handed back to be read next (pending).
func afterDefinitions(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, seq *packetSeq) (eof, pending []byte, err error) {
	if !decodeCtx.DeprecateEOF() {
		eof, err = readEOFPacket(ctx, logger, sess, seq, "packet after the definitions")
		return eof, nil, err
	}
	if !decodeCtx.FramingAssumed {
		return nil, nil, nil
	}
	buf, err := readResponsePacket(ctx, logger, sess, seq, "packet after the definitions")
	if err != nil {
		return nil, nil, err
	}
	decodeCtx.FramingAssumed = false
	if mysqlUtils.IsEOFPacket(buf) {
		decodeCtx.ClientCaps &^= wire.CLIENT_DEPRECATE_EOF
		decodeCtx.ClientCapabilities &^= wire.CLIENT_DEPRECATE_EOF
		return buf, nil, nil
	}
	return nil, buf, nil
}

// nextPacket is the packet a pending read handed back (afterDefinitions), or
// the next one off the stream.
func nextPacket(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, seq *packetSeq, pending *[]byte, part string) ([]byte, error) {
	if buf := *pending; buf != nil {
		*pending = nil
		return buf, nil
	}
	return readResponsePacket(ctx, logger, sess, seq, part)
}

// answeredWhenRead is when an exchange whose command's bytes were read at
// reqTs was answered, its response's bytes read at resTs: no earlier than
// reqTs. What orders a connection's two directions is the capture's
// numbering (fakeconn.Chunk.ConnSeq), which the recorder reads a response
// after its command by, never the chunks' times: a producer stamps each
// direction as it reads it, and its stamps need not agree with that order, so
// a response's chunk can carry a time before its command's. A mock stamped so
// is answered before it was asked: a replay without
// KEPLOY_PROVEN leaves it out, and the session says so as it records it. The
// stamps follow the order the bytes were read in, as the end of an exchange
// the command loop keeps (lastEnd) does. The handshake's mocks are stamped
// from the server's stream alone, which has one order.
func answeredWhenRead(reqTs, resTs time.Time) time.Time {
	return later(reqTs, resTs)
}

// emitMockV2 builds a models.Mock (metadata, kind, spec) and hands it to the
// supervisor Session via EmitMock so the session's post-record hook chain and
// incomplete-mock gate run consistently. Timestamps come from chunk ReadAt
// stamps, never from time.Now(). They follow the order the exchange's bytes
// were read in (answeredWhenRead).
func emitMockV2(ctx context.Context, sess *supervisor.Session, requests []mysql.Request, responses []mysql.Response, mockType, reqOp, respOp string, reqTs, resTs time.Time) {
	emitMockV2WithDB(ctx, sess, requests, responses, mockType, reqOp, respOp, reqTs, resTs, "", false)
}

const serverStatusInTrans uint16 = 0x0001

// mysqlResponsesInTx reports whether any response packet in responses carries
// SERVER_STATUS_IN_TRANS (0x0001) on its status flags (OK, EOF, or a result
// set's EOF / OK-replacing-EOF terminator).
func mysqlResponsesInTx(responses []mysql.Response) bool {
	for _, r := range responses {
		switch msg := r.Message.(type) {
		case *mysql.OKPacket:
			if msg != nil && msg.StatusFlags&serverStatusInTrans != 0 {
				return true
			}
		case *mysql.EOFPacket:
			if msg != nil && msg.StatusFlags&serverStatusInTrans != 0 {
				return true
			}
		case *mysql.TextResultSet:
			if msg != nil && terminatorStatusInTx(msg.FinalResponse) {
				return true
			}
		case *mysql.BinaryProtocolResultSet:
			if msg != nil && terminatorStatusInTx(msg.FinalResponse) {
				return true
			}
		}
	}
	return false
}

func terminatorStatusInTx(t *mysql.GenericResponse) bool {
	if t == nil {
		return false
	}
	status, ok := mysqlUtils.TerminatorStatus(t.Data)
	return ok && status&serverStatusInTrans != 0
}

func emitMockV2WithDB(ctx context.Context, sess *supervisor.Session, requests []mysql.Request, responses []mysql.Response, mockType, reqOp, respOp string, reqTs, resTs time.Time, database string, databaseUnknown bool) {
	if at := answeredWhenRead(reqTs, resTs); !at.Equal(resTs) {
		// Said, so a stamping bug that inverts a mock stays findable: the
		// session's warning of a mock answered before it was asked no longer
		// fires for one this moves.
		if sess.Logger != nil {
			sess.Logger.Debug("V2: a response stamped before its command was read is stamped answered when the command was read",
				zap.String("connID", sess.ClientConnID), zap.String("command", reqOp),
				zap.Time("commandRead", reqTs), zap.Time("responseStamped", resTs))
		}
		resTs = at
	}
	meta := map[string]string{
		"type":              mockType,
		"requestOperation":  reqOp,
		"responseOperation": respOp,
		"connID":            sess.ClientConnID,
	}
	if sess.Opts.DstCfg != nil {
		if sess.Opts.DstCfg.Addr != "" {
			meta["destAddr"] = sess.Opts.DstCfg.Addr
		}
		if port := wire.DestPortFromCfg(sess.Opts.DstCfg); port != "" {
			meta["destPort"] = port
		}
	}
	if databaseUnknown {
		meta["databaseUnknown"] = "true"
	} else if db := strings.TrimSpace(database); db != "" {
		meta["database"] = db
	}
	if mysqlResponsesInTx(responses) {
		meta["inTx"] = "true"
	}

	// The lifetime the mock is stated (statedLifetime), beside the type tag,
	// and stamped in memory.
	stated := statedLifetime(mockType, reqOp, requests)
	meta[models.MetadataLifetimeKey] = stated
	lifetime := lifetimeOf(stated, meta["connID"])
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    mockType,
		Spec: models.MockSpec{
			Metadata:         meta,
			MySQLRequests:    requests,
			MySQLResponses:   responses,
			Created:          time.Now().Unix(),
			ReqTimestampMock: reqTs,
			ResTimestampMock: resTs,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        lifetime,
			LifetimeDerived: true,
		},
	}

	emitV2(sess, m)
	// Note: EmitMock takes the incomplete flag when it drops a partial
	// mock, clearing it unless the session was retired for a hang, whose
	// mark stays set (see supervisor.Session.EmitMock). On the healthy-
	// emit path the flag should already be false. We deliberately do
	// NOT call MarkMockComplete here because the relay may have set
	// the flag for memory-guard reasons we must respect.
	_ = ctx
}

// leftOutRefusedAtStop is the reason the session leaves out a mock it refused
// as its context ended (supervisor.LeftOutRefusedAtStop).
const leftOutRefusedAtStop = supervisor.LeftOutRefusedAtStop

// emitV2 hands the session m, the mock of an exchange read whole, whether or
// not the session's context (Session.Ctx) has ended. Through the sync-mock
// manager, as the agent records (RouteMocksViaSyncMock), it is always
// EmitMockOnShutdown: there it differs from EmitMock only in skipping
// EmitMock's look at the context, which comes after the post-record hooks, so
// a recording's stop that came while the hooks ran would refuse a mock
// captured before the stop, which the supervisor's stop waits for the
// recorder to record. Straight to the session's channel: EmitMock while the
// context lasts, EmitMockOnShutdown once it has ended, as at the recording's
// stop, where EmitMock refuses every mock. A mock EmitMock refuses all the
// same, as the context ends between the check and its own, is left out and
// said so by EmitMock itself (supervisor.LeftOutRefusedAtStop), not dropped:
// EmitMock refuses a mock only for its context's end.
func emitV2(sess *supervisor.Session, m *models.Mock) {
	if c := sess.Ctx; sess.RouteMocksViaSyncMock || (c != nil && c.Err() != nil) {
		_ = sess.EmitMockOnShutdown(m)
		return
	}
	if err := sess.EmitMock(m); err != nil {
		if sess.Logger != nil {
			sess.Logger.Debug("V2: the session refused a mock as its context ended", zap.Error(err))
		}
	}
}

// readPacket reads one packet from one of the session's streams. It takes no
// context: a read of a stream ends on the stream's end (io.EOF once the relay
// has handed on what it captured, fakeconn.ErrClosed at the supervisor's
// abort), never on the recording's stop and never on the network, so at the
// stop the recorder reads what its capture holds. The packet helpers it wraps
// (mysqlUtils.ReadPacketBuffer and ReadPacketBufferChecked) return a
// context's error before every read, and a recording that handed them the
// recording's context lost what the relay captured before the stop. Every
// read of a session's stream goes through readPacket or readPacketChecked,
// so no read can be handed that context.
func readPacket(logger *zap.Logger, stream *fakeconn.FakeConn) ([]byte, error) {
	return mysqlUtils.ReadPacketBuffer(context.Background(), logger, stream)
}

// readPacketChecked is readPacket for a packet read as the protocol frames it
// (mysqlUtils.ReadPacketBufferChecked): check sees every header before its
// payload is read.
func readPacketChecked(logger *zap.Logger, stream *fakeconn.FakeConn, check func(header []byte) error) ([]byte, error) {
	return mysqlUtils.ReadPacketBufferChecked(context.Background(), logger, stream, check)
}

// sentinelConn is a zero-behaviour net.Conn used only as a map key in
// DecodeContext after a TLS upgrade, when we need a fresh identity
// distinct from the pre-TLS FakeConn pointer. It never reads or
// writes; any call panics in a way the parser never exercises.
type sentinelConn struct{}

func newSentinelConn() net.Conn {
	return &sentinelConn{}
}

func (*sentinelConn) Read(_ []byte) (int, error)         { return 0, io.EOF }
func (*sentinelConn) Write(_ []byte) (int, error)        { return 0, io.ErrClosedPipe }
func (*sentinelConn) Close() error                       { return nil }
func (*sentinelConn) LocalAddr() net.Addr                { return sentinelAddr{} }
func (*sentinelConn) RemoteAddr() net.Addr               { return sentinelAddr{} }
func (*sentinelConn) SetDeadline(_ time.Time) error      { return nil }
func (*sentinelConn) SetReadDeadline(_ time.Time) error  { return nil }
func (*sentinelConn) SetWriteDeadline(_ time.Time) error { return nil }

type sentinelAddr struct{}

func (sentinelAddr) Network() string { return "mysql-v2-sentinel" }
func (sentinelAddr) String() string  { return "mysql-v2-sentinel" }
