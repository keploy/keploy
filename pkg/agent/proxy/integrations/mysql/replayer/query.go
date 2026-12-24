package replayer

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/preparedstmt"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// simulateCommandPhase serves the client's commands from the mocks until the
// client leaves, or a command misses. dst is the upstream the client dialled,
// named in a miss's report ("" when unknown).
func simulateCommandPhase(ctx context.Context, logger *zap.Logger, clientConn net.Conn, dst string, mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext, opts models.OutgoingOptions) error {
	decodeCtx.SetDestPortFromAddr(dst)

	// Log initial mock state at the start of command phase
	total, cfg, data := mockDb.GetMySQLCounts()
	if wt := integrations.WindowTotalByKind(mockDb, models.MySQL); wt > total {
		total = wt
	}
	logger.Debug("Command phase starting",
		zap.Int("total_mysql_mocks", total),
		zap.Int("config_mocks", cfg),
		zap.Int("data_mocks_available", data))

	// Shared mock-noise engine for this connection's command phase, built from
	// MySQL's own declared adapter — as HTTP builds it from h.MockNoise()
	// (http/match.go) and as this package's drift engine does (schema_noise.go).
	// Building it here, rather than reading one injected on ctx, keeps the
	// replayer self-contained: a caller that drives it directly (not through the
	// proxy's injection) still gets noise detection instead of a silent nil engine.
	noiseEngine := mocknoise.New(mysqlNoiseAdapter{}, opts.NoiseDetection(), opts.NoiseStrict())

	// User request-body noise from test.globalNoise.requestBody — the same
	// DEDICATED request-matching bucket HTTP consumes (see http/decode.go for
	// why the response "body" bucket must not soften request matching).
	userBodyNoise := requestBodyNoise(opts.NoiseConfig)

	commandCount := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			commandCount++

			// Set a read deadline on the client connection while waiting for
			// the next command's initial 4-byte header. For a payload of
			// 64 KiB or more ReadCommandPacket clears the deadline once the
			// header arrives, so >= 16 MiB multi-packet commands never time
			// out mid-body.
			readTimeout := 2 * opts.SQLDelay
			if readTimeout < time.Second {
				readTimeout = 2 * time.Second
			}

			command, nextRespSeq, err := mysqlUtils.ReadCommandPacket(ctx, logger, clientConn, readTimeout)
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					// Idle wait: keep the connection open and continue polling
					time.Sleep(50 * time.Millisecond)
					continue
				}
				if err == io.EOF {
					logger.Debug("client closed the connection (EOF)")
				} else {
					utils.LogError(logger, err, "failed to read command packet from client")
				}
				return err
			}

			if ce := logger.Check(zap.DebugLevel, "Successfully read command from client"); ce != nil {
				ce.Write(zap.Int("command_count", commandCount),
					zap.Int("command_size_bytes", len(command)))
			}

			decodeCtx.LastRequestNextSeq = nextRespSeq
			decodeCtx.HasLastRequestNextSeq = true

			// Decode the command
			commandPkt, err := wire.DecodePayload(ctx, logger, command, clientConn, decodeCtx)
			if err != nil {
				if errors.Is(err, preparedstmt.ErrUnknownStatement) {
					// An EXECUTE of a statement this connection does not
					// know (never prepared, closed, or forgotten by an
					// earlier session reset): answered as the server answers
					// it, with ERR 1243, on a connection that stays open.
					if werr := answerUnknownStatement(ctx, logger, clientConn, command, decodeCtx); werr == nil {
						logger.Warn("COM_STMT_EXECUTE names a prepared statement this connection does not know; answered it with ERR 1243 as the server does", zap.Error(err))
						continue
					}
				}
				utils.LogError(logger, err, "failed to decode the MySQL packet from the client")
				return err
			}

			req := mysql.Request{
				PacketBundle: *commandPkt,
			}

			// Match the request with the mock
			resp, ok, miss, err := matchCommand(ctx, logger, req, mockDb, decodeCtx, noiseEngine, userBodyNoise)
			if err != nil {
				if err == io.EOF {
					logger.Debug("Connection closing due to EOF from matchCommand",
						zap.Int("commands_processed", commandCount),
						zap.String("request_type", req.Header.Type))
					return io.EOF
				}
				logger.Error("Connection closing due to match command error",
					zap.Error(err),
					zap.Int("commands_processed", commandCount),
					zap.String("request_type", req.Header.Type))
				utils.LogError(logger, err, "failed to match the command")
				return err
			}

			if !ok {
				// Build mismatch report for propagation
				if miss == nil {
					// Defensive: matchCommand always returns a miss alongside a
					// nil error. matchPhase is set explicitly so an unexpected
					// path cannot masquerade as an empty mock pool. It read no
					// pool's places, so it shows the command redacted whole.
					miss = &mockMiss{matchPhase: models.MatchPhaseExhausted, places: everyPlace}
				}
				// Report the STATEMENT, not the wire text. A Datadog DBM /
				// sqlcommenter comment runs to a couple of hundred bytes in front
				// of the SQL, so every truncation below would otherwise clip
				// inside it and the report would name no SQL at all — which is how
				// this class of miss gets read as "the mock was never recorded"
				// instead of "this query drifted".
				//
				// The comment stripper is applied to SQL ONLY, never to the
				// rendered bound parameters appended below: those are arbitrary
				// user data, and a value containing "#" or "-- " would have the
				// rest of the parameter list silently deleted from the report.
				actualQuery := miss.liveCommand(req.Message, decodeCtx)
				closestQuery := sqlStatementIdentity(miss.closestQuery)
				diff := ""
				if actualQuery != "" || closestQuery != "" {
					diff = fmt.Sprintf("actual: %s\nclosest: %s", truncate(actualQuery, 200), truncate(closestQuery, 200))
				}
				if miss.why != "" {
					diff = strings.TrimSpace(diff + "\n" + miss.why)
				}
				// Under schemaNoiseStrict a rejection is a drift verdict, not a
				// missing recording — say WHICH fields drifted (FieldDiffs) and
				// how to mark them, instead of the generic re-record hint.
				nextSteps := "Re-record mocks if the SQL query has changed."
				switch {
				case miss.nextSteps != "":
					nextSteps = miss.nextSteps
				case miss.strictRejected > 0:
					nextSteps = fmt.Sprintf("schema-noise strict rejected %d candidate mock(s): the listed request fields drifted outside configured/learned noise. Mark them under test.globalNoise.requestBody, run once with --schema-noise-detection to learn them, or re-record.", miss.strictRejected)
				}
				report := &models.MockMismatchReport{
					At:            time.Now(),
					Protocol:      "MySQL",
					ActualSummary: strings.TrimSpace(fmt.Sprintf("%s %s", req.Header.Type, truncate(actualQuery, 160))),
					Destination:   dst,
					ClosestMock:   miss.closestMock,
					Diff:          diff,
					FieldDiffs:    miss.fieldDiffs,
					NextSteps:     nextSteps,
					MatchPhase:    miss.matchPhase,
					// Both of these used to be left at their zero value while the
					// log printed them as if measured, so every MySQL miss
					// reported "match_phase":"" and "candidates":0 — indistinguishable
					// from an empty mock pool.
					CandidateCount: miss.candidateCount,
				}
				// The miss was decided where the command first read the
				// round: whether that read found a staging is told from it.
				integrations.StampMark(report, miss.call)
				if miss.extraCall > 0 {
					report.MissKind, report.Recorded = models.MissExtraCall, miss.extraCall
				}
				if miss.matchPhase == models.MatchPhaseNoMocks && !miss.restaged && miss.extraCall == 0 {
					// The pool held no data mock for the command phase to compare
					// against — at most handshake/config mocks survived the
					// lifetime filter, or the pool was empty. That is a
					// recording-side shortfall, not a content mismatch.
					//
					// This is asserted on the MEASURED phase, never on an empty
					// closest_mock: nothing scoring is the NORMAL shape of a query
					// that merely drifted from its recording, and reporting that as
					// a lost mock sends the reader hunting for the wrong bug.
					//
					// Nor is a command the replay staged a test set again under
					// (restaged): its matcher, held to its first read, read
					// nothing, and the miss says so.
					logger.Error("REPLAY-ORPHAN: TC failing — no data mock available for this query, so it was never recorded or was dropped at record time",
						zap.String("sql_query", liveCommandShape(req.Message, decodeCtx)),
						zap.String("request_type", req.Header.Type),
						zap.Int("commands_processed", commandCount),
						zap.String("hint", "check mappings.yaml: this test set has no MySQL data mock for the command phase — either the query was never recorded, or its mock was dropped at record time (teardown lag or memory pressure)"),
					)
				}
				baseErr := fmt.Errorf("error while simulating the command phase: %w", models.ErrNoMockMatched)
				missErr := models.NewMockMismatchError(baseErr, report)
				// next_step reuses the strict-aware guidance computed for the
				// mismatch report above — under schemaNoiseStrict the accurate
				// advice is "mark/learn the drifted fields", not "re-record".
				missFields := []zap.Field{
					zap.Int("commands_processed", commandCount),
					zap.String("request_type", req.Header.Type),
					zap.String("closest_mock", miss.closestMock),
					zap.Int("candidates", miss.candidateCount),
					zap.String("match_phase", miss.matchPhase),
					zap.Int("strict_rejected_candidates", miss.strictRejected),
					zap.String("next_step", nextSteps),
				}
				// The connection serves on after a miss: a statement the
				// client closed is forgotten whether or not its close matched.
				forgetClosedStatement(logger, commandPkt, decodeCtx)
				answered, err := answerMiss(ctx, logger, clientConn, req, decodeCtx, missErr)
				if !answered {
					logger.Error("Connection closing due to no matching mock found.", missFields...)
					return err
				}
				logger.Warn("No matching mock found for the command; answered it with a MySQL error and kept the connection open.", missFields...)
				continue
			}

			// The answer's kind, never the answer: it holds the recorded rows.
			if ce := logger.Check(zap.DebugLevel, "Matched the command with the mock"); ce != nil {
				ce.Write(zap.String("response_type", responseKind(resp)))
			}

			forgetClosedStatement(logger, commandPkt, decodeCtx)
			decodeCtx.ResetPreparedStatementsOnSessionReset(commandPkt, &resp.PacketBundle)

			// We could have just returned before matching the command for no response commands.
			// But we need to remove the corresponding mock from the mockDb for no response commands.
			if wire.IsNoResponseCommand(commandPkt.Header.Type) {
				// No response for COM_STMT_CLOSE and COM_STMT_SEND_LONG_DATA
				// Its type and size, not its bytes: a SEND_LONG_DATA's are a
				// bound value, a secret wherever a recording redacted one.
				if ce := logger.Check(zap.DebugLevel, "No response for the command"); ce != nil {
					ce.Write(zap.String("command_type", commandPkt.Header.Type), zap.Int("command_size_bytes", len(command)))
				}
				continue
			}

			// Stream the matched response row-by-row onto a pooled buffered
			// writer so large result sets and >= 16 MiB rows serve in O(1) memory.
			written, err := writeResponse(ctx, logger, clientConn, &resp.PacketBundle, decodeCtx)
			if err != nil {
				if ctx.Err() != nil {
					logger.Debug("context done while writing the response to the client", zap.Error(ctx.Err()))
					return ctx.Err()
				}
				// The encoder's errors quote recorded values (a row's
				// column it cannot write): withheld.
				err = utils.WithholdInput(err)
				logger.Error("Failed to write response to client",
					zap.Error(err),
					zap.String("request_type", req.Header.Type),
					zap.String("response_type", responseKind(resp)),
					zap.Int("commands_processed", commandCount))
				utils.LogError(logger, err, "failed to write the response to the client")
				return err
			}

			if ce := logger.Check(zap.DebugLevel, "successfully wrote the response to the client"); ce != nil {
				ce.Write(zap.Any("request", req.Header.Type),
					zap.String("response_type", resp.Header.Type),
					zap.Int64("response_size_bytes", written),
					zap.Int("commands_processed", commandCount))
			}

			// Check connection state after writing large response
			if written > 1000 {
				if ce := logger.Check(zap.DebugLevel, "Large response written, checking connection state"); ce != nil {
					ce.Write(zap.Int64("response_size_bytes", written),
						zap.String("request_type", req.Header.Type))
				}
			}

			if ce := logger.Check(zap.DebugLevel, "Response write completed, continuing to next iteration"); ce != nil {
				ce.Write(zap.Int("commands_processed", commandCount),
					zap.String("last_request", req.Header.Type))
			}
		}
	}
}

// responseWriterSize is the buffer each response is written through: large
// enough that a result set of many small rows goes out in few writes.
const responseWriterSize = 64 << 10

// responseWriters holds the buffered writers responses are written through.
// A connection takes one only while it writes a response and gives it back
// after the flush, so an idle connection holds no buffer: 500 idle pooled
// connections would otherwise pin 500 x 64 KiB.
var responseWriters = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, responseWriterSize) }}

// writeResponse writes packet's wire bytes to clientConn through a pooled
// buffered writer and flushes them. The writer goes back to the pool with
// no reference to clientConn and nothing buffered, whatever the result.
func writeResponse(ctx context.Context, logger *zap.Logger, clientConn net.Conn, packet *mysql.PacketBundle, decodeCtx *wire.DecodeContext) (int64, error) {
	bw := responseWriters.Get().(*bufio.Writer)
	bw.Reset(clientConn)
	n, err := wire.WriteEncoded(ctx, logger, bw, packet, clientConn, decodeCtx)
	if err == nil {
		err = bw.Flush()
	}
	bw.Reset(nil)
	responseWriters.Put(bw)
	return n, err
}

// ER_UNKNOWN_STMT_HANDLER: what a server answers a COM_STMT_EXECUTE that
// names a statement the connection does not know.
const (
	unknownStmtErrCode  uint16 = 1243
	unknownStmtErrState        = "HY000"
)

// answerUnknownStatement writes the server's ERR 1243 for the COM_STMT_EXECUTE
// command (the packet as read) that named an unknown statement.
func answerUnknownStatement(ctx context.Context, logger *zap.Logger, clientConn net.Conn, command []byte, decodeCtx *wire.DecodeContext) error {
	// command is the packet as read: its 4-byte header, the command byte,
	// then the statement id.
	var stmtID uint32
	if len(command) >= 9 {
		stmtID = binary.LittleEndian.Uint32(command[5:9])
	}
	errPkt := &mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: mysql.StatusToString(mysql.ERR), Header: &mysql.Header{SequenceID: decodeCtx.NextResponseSeq(nil)}},
		Message: &mysql.ERRPacket{
			Header:         mysql.ERR,
			ErrorCode:      unknownStmtErrCode,
			SQLStateMarker: "#",
			SQLState:       unknownStmtErrState,
			ErrorMessage:   fmt.Sprintf("Unknown prepared statement handler (%d) given to mysqld_stmt_execute", stmtID),
		},
	}
	_, err := writeResponse(ctx, logger, clientConn, errPkt, decodeCtx)
	return err
}

// requestBodyNoise is the requestBody bucket of the user's noise
// (test.globalNoise) as the matcher compares it: lowercased, root-relative
// (parameters.0.value), each entry with its patterns (an entry with
// patterns excuses a field only when the recorded and the live value each
// match one; one with none, whatever it holds). A key may also
// be written as a miss lists the field, with its leading "body."
// (body.parameters.0.value): a MySQL command's body has no field named
// body, so the prefix only ever names the body itself. Without it, the
// field a miss lists, copied as listed, changed nothing.
func requestBodyNoise(cfg map[string]map[string][]string) map[string][]string {
	bn, ok := cfg["requestbody"]
	if !ok {
		return nil
	}
	out := make(map[string][]string, len(bn))
	for k, v := range bn {
		out[strings.TrimPrefix(strings.ToLower(k), "body.")] = append([]string{}, v...)
	}
	return out
}

// forgetClosedStatement drops the prepared statement a COM_STMT_CLOSE closes
// from the connection's decode state. It runs once the close has been
// matched, or has missed: the matcher reads the statement's query to match
// the close.
func forgetClosedStatement(logger *zap.Logger, commandPkt *mysql.PacketBundle, decodeCtx *wire.DecodeContext) {
	if commandPkt.Header.Type != mysql.CommandStatusToString(mysql.COM_STMT_CLOSE) {
		return
	}
	closePacket, ok := commandPkt.Message.(*mysql.StmtClosePacket)
	if !ok {
		return
	}
	decodeCtx.ForgetPreparedStatement(closePacket.StatementID)
	if ce := logger.Check(zap.DebugLevel, "Cleaned up prepared statement"); ce != nil {
		ce.Write(zap.Uint32("StatementID", closePacket.StatementID))
	}
}

// The error a command with no matching mock is answered with:
// ER_SIGNAL_EXCEPTION (1644), SQLSTATE HY000 -- MySQL's standard unhandled
// user-defined exception for a single statement.
//
// Do not use 1105 (ER_UNKNOWN_ERROR): HikariCP's ProxyConnection.ERROR_CODES
// includes 1105, so every mock miss marks the pooled connection as broken and
// evicts/closes it. Keep SQLSTATE HY000 (not 45000): MariaDB Connector/J's
// ExceptionFactory maps class "HY" to a plain SQLException, whereas class "45"
// falls through to SQLTransientConnectionException and triggers
// fireConnectionErrorOccurred. With (1644, HY000), the statement fails as a
// plain SQLException / *mysql.MySQLError while the connection stays open and
// healthy in HikariCP, Alibaba Druid, Apache Commons DBCP2, Tomcat JDBC Pool,
// c3p0, and Go database/sql + go-sql-driver/mysql.
const (
	missErrCode    uint16 = 1644
	missErrState          = "HY000"
	missErrMessage        = "keploy: no recorded mock matches this command"
)

// answerMiss answers a command that matched no mock as a server answers a
// statement it cannot run: with an ERR packet, on a connection that stays
// open. It reports the miss first (models.ReportMockMismatch), so the miss is
// queued for the test that made it before the app can read the answer and
// end that test.
//
// Closing the connection instead, as the replay did, made one unmatched
// statement cost the app its connection. Inside a transaction the client may
// not reconnect, so every later statement of the request failed with it: a
// Rails request whose best-effort UPDATE drifted from its recording returned
// 500 (keploy/api-server#2514), and a pool such as Makara then blacklisted
// the connection for the requests after it.
//
// It returns answered false, and the miss as err, when the miss cannot be
// reported without returning it (no reporter on ctx): the connection ends as
// before, so no miss goes unreported. A command the client expects no answer
// to (COM_STMT_CLOSE, COM_STMT_SEND_LONG_DATA) is reported and left
// unanswered: an ERR packet there would be read as the answer to the client's
// next command. (COM_QUIT never misses: matchCommand ends the connection on
// it.)
// When the ERR packet cannot be written the connection ends: answered is
// false, and err is the miss marked reported (models.MismatchReported), so the
// proxy logs it and does not queue it a second time.
func answerMiss(ctx context.Context, logger *zap.Logger, clientConn net.Conn, req mysql.Request, decodeCtx *wire.DecodeContext, missErr error) (answered bool, err error) {
	if !models.ReportMockMismatch(ctx, missErr) {
		return false, missErr
	}
	if wire.IsNoResponseCommand(req.Header.Type) {
		return true, nil
	}
	// The answer's sequence id is one past the command's last packet (1 for
	// single-packet commands, 2+ after a >= 16 MiB multi-packet command).
	seq := decodeCtx.NextResponseSeq(&req.PacketBundle)
	errPkt := &mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: mysql.StatusToString(mysql.ERR), Header: &mysql.Header{SequenceID: seq}},
		Message: &mysql.ERRPacket{
			Header:         mysql.ERR,
			ErrorCode:      missErrCode,
			SQLStateMarker: "#",
			SQLState:       missErrState,
			ErrorMessage:   missErrMessage,
		},
	}
	if _, err = writeResponse(ctx, logger, clientConn, errPkt, decodeCtx); err != nil {
		logger.Debug("could not answer a command with no matching mock with an error", zap.Error(err))
		return false, models.MismatchReported{Err: missErr}
	}
	return true, nil
}
