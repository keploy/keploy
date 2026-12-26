// Package wire provides encoding and decoding operation of MySQL packets.
package wire

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase"
	connection "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/preparedstmt"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/utility"

	itgUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// ErrServerGreetingNotFound is returned when a packet is decoded on a
// connection for which no server greeting (HandshakeV10) was ever captured.
// The greeting carries the server capability flags every later packet is
// decoded against, so without it the connection is un-decodable. In practice
// this means recording joined the connection mid-stream — it was opened before
// recording started, e.g. a pre-warmed JDBC connection pool. Callers should
// treat it as a signal to skip that connection, not as a hard error.
var ErrServerGreetingNotFound = errors.New("server Greetings not found")

// ErrNoLastStatement is returned for a COM_STMT_EXECUTE of LastStatement on a
// connection with no statement prepared last: the server refuses it (ERR 1243).
var ErrNoLastStatement = errors.New("no statement was prepared last")

// DecodePayload is used to decode mysql packets that don't consist of multiple packets within them, because we are reading per packet.
func DecodePayload(ctx context.Context, logger *zap.Logger, data []byte, clientConn net.Conn, decodeCtx *DecodeContext) (*mysql.PacketBundle, error) {
	//Parse the data into mysql header and payload
	packet, err := utils.BytesToMySQLPacket(data)
	if err != nil {
		return &mysql.PacketBundle{}, fmt.Errorf("failed to parse MySQL packet: %w", err)
	}

	if len(packet.Payload) < 1 {
		return &mysql.PacketBundle{}, fmt.Errorf("invalid packet, payload is empty")
	}

	lastOp, ok := decodeCtx.LastOp.Load(clientConn)
	if !ok {
		logger.Debug("Last operation not found in DecodePayload")
		lastOp = 0x00
	}

	if (lastOp == mysql.COM_QUERY || lastOp == mysql.COM_STMT_EXECUTE) && decodeCtx.Mode == models.MODE_RECORD {
		return handleQueryStmtResponse(ctx, logger, packet, clientConn, lastOp, decodeCtx)
	}

	parsedPacket, err := decodePacket(ctx, logger, packet, clientConn, lastOp, decodeCtx)
	if err != nil {
		return &mysql.PacketBundle{}, fmt.Errorf("failed to decode packet: %w", err)
	}

	return parsedPacket, nil
}

func handleQueryStmtResponse(ctx context.Context, logger *zap.Logger, packet mysql.Packet, clientConn net.Conn, lastOp byte, decodeCtx *DecodeContext) (*mysql.PacketBundle, error) {
	//Get the Header & payload of the packet
	header := packet.Header
	payload := packet.Payload

	parsedPacket := &mysql.PacketBundle{
		Header: &mysql.PacketInfo{
			Header: &header,
		},
	}

	payloadType := payload[0]

	sg, ok := decodeCtx.ServerGreetings.Load(clientConn)
	if !ok {
		return parsedPacket, ErrServerGreetingNotFound
	}

	switch payloadType {
	case mysql.OK:
		pkt, err := phase.DecodeOk(ctx, payload, sg.CapabilityFlags)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode OK packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.StatusToString(mysql.OK), clientConn, RESET, decodeCtx)

	case mysql.ERR:

		pkt, err := phase.DecodeERR(ctx, payload, sg.CapabilityFlags)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode ERR packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.StatusToString(mysql.ERR), clientConn, RESET, decodeCtx)

	case mysql.EOF:
		pkt, err := phase.DecodeEOF(ctx, payload, sg.CapabilityFlags)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode EOF packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.StatusToString(mysql.EOF), clientConn, RESET, decodeCtx)

	case mysql.LocalInFile:
		parsedPacket.Header.Type = "LocalInFile"
		decodeCtx.LastOp.Store(clientConn, RESET) //reset the last operation
		return parsedPacket, fmt.Errorf("LocalInFile not supported")
	default:
		//If the packet is not OK, ERR, EOF or LocalInFile, then it is a result set
		var pktType string
		var rowType query.RowType
		if lastOp == mysql.COM_STMT_EXECUTE {
			rowType = query.Binary
			pktType = string(mysql.Binary)
		} else {
			rowType = query.Text
			pktType = string(mysql.Text)
		}

		pkt, err := query.DecodeResultSetMetadata(ctx, logger, payload, rowType, decodeCtx.MetadataFraming())
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode result set: %w", err)
		}

		// Do not change the last operation if the packet is a result set, it will be changed when the result set is fully received
		setPacketInfo(ctx, parsedPacket, pkt, pktType, clientConn, lastOp, decodeCtx)
	}

	return parsedPacket, nil
}

func decodePacket(ctx context.Context, logger *zap.Logger, packet mysql.Packet, clientConn net.Conn, lastOp byte, decodeCtx *DecodeContext) (*mysql.PacketBundle, error) {
	//Get the Header & payload of the packet
	header := packet.Header
	payload := packet.Payload

	parsedPacket := &mysql.PacketBundle{
		Header: &mysql.PacketInfo{
			Header: &header,
		},
	}

	payloadType := payload[0]

	var sg *mysql.HandshakeV10Packet
	var ok bool
	// No need to find the server greetings in the map if the payload is HandshakeV10 because it is the first packet and going to be stored in the map
	if payloadType != mysql.HandshakeV10 {
		sg, ok = decodeCtx.ServerGreetings.Load(clientConn)
		if !ok {
			return parsedPacket, ErrServerGreetingNotFound
		}
	}

	// Handle handshakeResponse41 separately, because its status is not defined and can be changed with the client capabilities.
	if lastOp == mysql.HandshakeV10 {
		pkt, err := connection.DecodeHandshakeResponse(ctx, logger, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode HandshakeResponse41 packet: %w", err)
		}

		var pktType string
		switch pkt := pkt.(type) {
		case *mysql.HandshakeResponse41Packet:
			// Store the client capabilities and initial database to use later
			decodeCtx.ClientCapabilities = pkt.CapabilityFlags
			decodeCtx.ClientMariaDBCaps = pkt.MariaDBCapabilities()
			if db := strings.TrimSpace(pkt.Database); db != "" {
				decodeCtx.Database = db
			}

			// Its auth response is the client's credential, or derived
			// from it: the password in clear under mysql_clear_password
			// (PAM, LDAP, cloud IAM tokens), otherwise a scramble the
			// greeting's salt, which a recording keeps, opens to a
			// dictionary attack. Nothing reads it (replay matches a
			// HandshakeResponse41 without it, as it is salt-dependent),
			// so a decoded one keeps only its length, as zero bytes, and
			// a recording never holds the credential. It is a new slice:
			// the decoded one points into the caller's buffer, the bytes
			// the client sent, which decoding never changes.
			if len(pkt.AuthResponse) > 0 {
				pkt.AuthResponse = make([]byte, len(pkt.AuthResponse))
			}

			pktType = mysql.HandshakeResponse41
			// A login opens with the client's capability flags, not with a
			// command byte, so nothing of it may be kept as the last
			// operation: with the low byte 0x0a the next packet would be
			// taken for a login again, with 0x03 for a query's response.
			lastOp = RESET
		case *mysql.SSLRequestPacket:
			// Store the client capabilities to use it later
			decodeCtx.ClientCapabilities = pkt.CapabilityFlags

			pktType = mysql.SSLRequest
			decodeCtx.UseSSL = true
			logger.Debug("SSL Request packet detected")
			// Don't change the last operation if the packet is an SSL Request
		}

		setPacketInfo(ctx, parsedPacket, pkt, pktType, clientConn, lastOp, decodeCtx)

		return parsedPacket, nil
	}

	switch {
	// generic response packets
	case payloadType == mysql.EOF && len(payload) == 5: //assuming that the payload is always 5 bytes
		pkt, err := phase.DecodeEOF(ctx, payload, sg.CapabilityFlags)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode EOF packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.StatusToString(mysql.EOF), clientConn, mysql.EOF, decodeCtx)

	case payloadType == mysql.ERR:
		pkt, err := phase.DecodeERR(ctx, payload, sg.CapabilityFlags)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode ERR packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.StatusToString(mysql.ERR), clientConn, mysql.ERR, decodeCtx)

	case payloadType == mysql.OK:
		if lastOp == mysql.COM_STMT_PREPARE {
			pkt, err := preparedstmt.DecodePrepareOk(ctx, logger, payload, sg.CapabilityFlags)
			if err != nil {
				return parsedPacket, fmt.Errorf("failed to decode COM_STMT_PREPARE_OK packet: %w", err)
			}

			// Do not change the last operation if the packet is a prepared statement, it will be changed when the prepared statement is fully received
			setPacketInfo(ctx, parsedPacket, pkt, "COM_STMT_PREPARE_OK", clientConn, lastOp, decodeCtx)
			// Store the prepared statement to use it later
			decodeCtx.PreparedStatements[pkt.StatementID] = pkt
			decodeCtx.Prepared(pkt.StatementID)

		} else {
			pkt, err := phase.DecodeOk(ctx, payload, sg.CapabilityFlags)
			if err != nil {
				return parsedPacket, fmt.Errorf("failed to decode OK packet: %w", err)
			}

			setPacketInfo(ctx, parsedPacket, pkt, mysql.StatusToString(mysql.OK), clientConn, mysql.OK, decodeCtx)
		}

		// auth packets
	case payloadType == 0x01:
		if len(payload) == 1 {
			pkt := &mysql.QuitPacket{
				Command: payloadType,
			}
			setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_QUIT), clientConn, mysql.COM_QUIT, decodeCtx)
		} else {
			//otherwise it is a AuthMoreData packet
			pkt, err := connection.DecodeAuthMoreData(ctx, payload)
			if err != nil {
				return parsedPacket, fmt.Errorf("failed to decode AuthMoreData packet: %w", err)
			}
			setPacketInfo(ctx, parsedPacket, pkt, mysql.AuthStatusToString(mysql.AuthMoreData), clientConn, mysql.AuthMoreData, decodeCtx)
		}
	case payloadType == mysql.AuthSwitchRequest && len(payload) > 5: //conflicting with EOF packet, assuming that the payload is always greater than 5 bytes
		pkt, err := connection.DecodeAuthSwitchRequest(ctx, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode AuthSwitchRequest packet: %w", err)
		}
		setPacketInfo(ctx, parsedPacket, pkt, mysql.AuthStatusToString(mysql.AuthSwitchRequest), clientConn, mysql.AuthSwitchRequest, decodeCtx)

	case payloadType == 0x02:
		// 0x02 is ambiguous: it can be COM_INIT_DB or auth-related (AuthNextFactor / request public key).
		// Resolve based on the last observed auth phase.
		if lastOp == mysql.AuthMoreData || lastOp == mysql.AuthSwitchRequest || lastOp == mysql.HandshakeV10 || lastOp == mysql.AuthNextFactor {
			if len(payload) == 1 {
				logger.Debug(("Request public key detected"))
				setPacketInfo(ctx, parsedPacket, "request_public_key", mysql.CachingSha2PasswordToString(mysql.RequestPublicKey), clientConn, byte(mysql.RequestPublicKey), decodeCtx)
			} else {
				pkt, err := connection.DecodeAuthNextFactor(ctx, payload)
				if err != nil {
					return parsedPacket, fmt.Errorf("failed to decode AuthNextFactor packet: %w", err)
				}
				logger.Debug("AuthNextFactor packet not supported, further flow can be affected")
				setPacketInfo(ctx, parsedPacket, pkt, mysql.AuthStatusToString(mysql.AuthNextFactor), clientConn, mysql.AuthNextFactor, decodeCtx)
			}
		} else {
			pkt, err := utility.DecodeInitDb(ctx, payload)
			if err != nil {
				return parsedPacket, fmt.Errorf("failed to decode COM_INIT_DB packet: %w", err)
			}

			setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_INIT_DB), clientConn, mysql.COM_INIT_DB, decodeCtx)
		}
	case payloadType == mysql.HandshakeV10:
		pkt, err := connection.DecodeHandshakeV10(ctx, logger, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode HandshakeV10 packet: %w", err)
		}
		// Store the server greetings to use it later
		decodeCtx.ServerGreetings.Store(clientConn, pkt)
		setPacketInfo(ctx, parsedPacket, pkt, mysql.AuthStatusToString(mysql.HandshakeV10), clientConn, mysql.HandshakeV10, decodeCtx)

		// utility packets
	case payloadType == mysql.COM_QUIT:
		pkt := &mysql.QuitPacket{
			Command: payloadType,
		}
		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_QUIT), clientConn, mysql.COM_QUIT, decodeCtx)
	case payloadType == mysql.COM_STATISTICS:
		pkt := &mysql.StatisticsPacket{
			Command: payloadType,
		}
		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_STATISTICS), clientConn, mysql.COM_STATISTICS, decodeCtx)

	case payloadType == mysql.COM_DEBUG:
		pkt := &mysql.DebugPacket{
			Command: payloadType,
		}
		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_DEBUG), clientConn, mysql.COM_DEBUG, decodeCtx)

	case payloadType == mysql.COM_PING:
		pkt := &mysql.PingPacket{
			Command: payloadType,
		}
		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_PING), clientConn, mysql.COM_PING, decodeCtx)

	case payloadType == mysql.COM_CHANGE_USER:
		pkt := &mysql.ChangeUserPacket{
			Command: payloadType,
		}
		logger.Debug("COM_CHANGE_USER packet not supported, further flow can be affected")
		decodeCtx.ForgetLastStatement()
		decodeCtx.ForgetAllColumns()
		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_CHANGE_USER), clientConn, mysql.COM_CHANGE_USER, decodeCtx)

	case payloadType == mysql.COM_RESET_CONNECTION:
		pkt := &mysql.ResetConnectionPacket{
			Command: payloadType,
		}
		decodeCtx.ForgetLastStatement()
		decodeCtx.ForgetAllColumns()

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_RESET_CONNECTION), clientConn, mysql.COM_RESET_CONNECTION, decodeCtx)

	// case payloadType == mysql.COM_SET_OPTION:
	// 	logger.Debug("COM_SET_OPTION packet", zap.Any("Type", payloadType))
	// 	pkt, err := utility.DecodeSetOption(ctx, payload)
	// 	if err != nil {
	// 		return parsedPacket, fmt.Errorf("failed to decode COM_SET_OPTION packet: %w", err)
	// 	}

	// 	setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_SET_OPTION), mysql.COM_SET_OPTION, decodeCtx)

	// command packets
	case payloadType == mysql.COM_QUERY:

		// The older keploy's reading is read only at replay, to match what
		// it recorded.
		pkt, err := query.DecodeQuery(ctx, logger, payload, decodeCtx.ClientCapabilities, decodeCtx.Mode == models.MODE_TEST)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode COM_QUERY packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_QUERY), clientConn, mysql.COM_QUERY, decodeCtx)

	case payloadType == mysql.COM_STMT_PREPARE:
		decodeCtx.ForgetLastStatement()

		pkt, err := preparedstmt.DecodeStmtPrepare(ctx, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode COM_STMT_PREPARE packet: %w", err)
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_STMT_PREPARE), clientConn, mysql.COM_STMT_PREPARE, decodeCtx)

	case payloadType == mysql.COM_STMT_EXECUTE:
		named := stmtIDFromExecute(payload)
		stmtID := decodeCtx.StatementID(named)
		longData := decodeCtx.LongDataParams[stmtID]
		if len(payload) >= 10 {
			// Execution consumes any long-data parameters buffered for this
			// statement even if decoding the rest of the packet fails (e.g. an
			// unsupported parameter type), because the connection keeps
			// recording subsequent commands on the same statement.
			delete(decodeCtx.LongDataParams, stmtID)
		}
		prepared := decodeCtx.PreparedStatements
		if sp := prepared[stmtID]; sp != nil && named != stmtID {
			prepared = map[uint32]*mysql.StmtPrepareOkPacket{named: sp}
		}
		pkt, err := preparedstmt.DecodeStmtExecute(ctx, logger, payload, prepared, decodeCtx.ClientCapabilities, longData, decodeCtx.StmtParamTypes[stmtID])
		if err != nil {
			// Decoding failed (for example an unsupported parameter type such
			// as NEWDECIMAL on new_params_bind_flag=1). The server may have
			// replaced the statement's bound parameter types, so discard the
			// previously remembered ones rather than misdecoding a subsequent
			// flag=0 EXECUTE with stale types.
			if len(payload) >= 10 {
				delete(decodeCtx.StmtParamTypes, stmtID)
			}
			if stmtID == LastStatement {
				err = fmt.Errorf("%w: %w", ErrNoLastStatement, err)
			}
			return parsedPacket, fmt.Errorf("failed to decode COM_STMT_EXECUTE packet: %w", err)
		}
		pkt.StatementID = stmtID
		if pkt.NewParamsBindFlag == 1 {
			decodeCtx.rememberParamTypes(stmtID, pkt.Parameters)
		}
		if decodeCtx.Mode != models.MODE_TEST {
			// Read only to match an older keploy's recording at replay.
			pkt.LegacyParameters = nil
		}

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE), clientConn, mysql.COM_STMT_EXECUTE, decodeCtx)

	// case payloadType == mysql.COM_STMT_FETCH:
	case payloadType == mysql.COM_STMT_CLOSE:
		pkt, err := preparedstmt.DecoderStmtClose(ctx, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode COM_STMT_CLOSE packet: %w", err)
		}
		pkt.StatementID = decodeCtx.StatementID(pkt.StatementID)
		// The statement is gone, and its ID may name another one later.
		decodeCtx.closed(pkt.StatementID)
		delete(decodeCtx.StmtParamTypes, pkt.StatementID)
		delete(decodeCtx.LongDataParams, pkt.StatementID)

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_STMT_CLOSE), clientConn, mysql.COM_STMT_CLOSE, decodeCtx)

	case payloadType == mysql.COM_STMT_RESET:
		pkt, err := preparedstmt.DecodeStmtReset(ctx, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode COM_STMT_RESET packet: %w", err)
		}

		pkt.StatementID = decodeCtx.StatementID(pkt.StatementID)
		// COM_STMT_RESET discards any long data buffered on the server, so
		// drop our record of it too — otherwise the next EXECUTE would skip a
		// parameter whose value is genuinely in the payload.
		delete(decodeCtx.LongDataParams, pkt.StatementID)

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_STMT_RESET), clientConn, mysql.COM_STMT_RESET, decodeCtx)

	case payloadType == mysql.COM_STMT_SEND_LONG_DATA:
		pkt, err := preparedstmt.DecodeStmtSendLongData(ctx, payload)
		if err != nil {
			return parsedPacket, fmt.Errorf("failed to decode COM_STMT_SEND_LONG_DATA packet: %w", err)
		}

		pkt.StatementID = decodeCtx.StatementID(pkt.StatementID)
		// Remember that this parameter's value travelled out of band, so the
		// following COM_STMT_EXECUTE knows not to look for it in its payload.
		if decodeCtx.LongDataParams == nil {
			decodeCtx.LongDataParams = make(map[uint32]map[uint16]bool)
		}
		if decodeCtx.LongDataParams[pkt.StatementID] == nil {
			decodeCtx.LongDataParams[pkt.StatementID] = make(map[uint16]bool)
		}
		decodeCtx.LongDataParams[pkt.StatementID][pkt.ParameterID] = true

		setPacketInfo(ctx, parsedPacket, pkt, mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA), clientConn, mysql.COM_STMT_SEND_LONG_DATA, decodeCtx)
	default:
		// Its size, never its bytes: an unknown command can carry a
		// credential (COM_REGISTER_SLAVE's password) or data.
		logger.Debug("Unknown packet type", zap.String("PacketType", fmt.Sprintf("%#x", payloadType)), zap.Int("payload_bytes", len(payload)), zap.Any("last operation", lastOp))
		setPacketInfo(ctx, parsedPacket, itgUtils.EncodeBase64(payload), fmt.Sprintf("%#x", payloadType), clientConn, RESET, decodeCtx)
	}

	return parsedPacket, nil
}

// stmtIDFromExecute peeks the statement id out of a COM_STMT_EXECUTE payload
// so the caller can look up which of its parameters arrived earlier via
// COM_STMT_SEND_LONG_DATA. Returns 0 for a payload too short to carry one,
// which simply means "no long data recorded".
func stmtIDFromExecute(payload []byte) uint32 {
	if len(payload) < 5 {
		return 0
	}
	return binary.LittleEndian.Uint32(payload[1:5])
}
