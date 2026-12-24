package preparedstmt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	intUtil "go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"

	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// COM_STMT_EXECUTE: https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_com_stmt_execute.html

// longDataParams names the parameters whose value was streamed ahead with
// COM_STMT_SEND_LONG_DATA and is therefore ABSENT from this packet, even
// though the null bitmap reports them as non-NULL. May be nil.
//
// boundTypes are the types (Type and Unsigned) of the statement's
// placeholders, from its last COM_STMT_EXECUTE on this connection that sent
// them (new_params_bind_flag 1); nil when none did. An EXECUTE with the flag 0
// sends no types, nor names: the server reads its values with those types,
// and so does this decoder. A client sends the flag 0 when the types did not
// change since, e.g. Connector/J re-executing a server-prepared statement
// without rebinding it, or Connector/J 5.1 rebinding it with the same types.
// A query attribute has no type to reuse: on the flag 0 the server takes only
// a NULL one.
// ErrUnknownStatement is why a COM_STMT_EXECUTE does not decode when it names
// a statement the connection does not know: never prepared on it, closed, or
// forgotten by a session reset before the last one. A server answers such an
// EXECUTE with ERR 1243 (ER_UNKNOWN_STMT_HANDLER) and keeps the connection.
var ErrUnknownStatement = errors.New("unknown prepared statement")

func DecodeStmtExecute(_ context.Context, logger *zap.Logger, data []byte, preparedStmts map[uint32]*mysql.StmtPrepareOkPacket, clientCapabilities uint32, longDataParams map[uint16]bool, boundTypes []mysql.Parameter) (*mysql.StmtExecutePacket, error) {
	if len(data) < 10 {
		return &mysql.StmtExecutePacket{}, fmt.Errorf("packet length too short for COM_STMT_EXECUTE")
	}

	pos := 0
	packet := &mysql.StmtExecutePacket{}

	// Read Status
	if pos+1 > len(data) {
		logger.Error("unexpected end of data while reading status", zap.Int("position", pos), zap.Int("data_length", len(data)))
		return nil, io.ErrUnexpectedEOF
	}
	// data[0] is COM_STMT_EXECUTE (0x17)
	packet.Status = data[pos]
	pos++

	// Read StatementID
	if pos+4 > len(data) {
		logger.Error("unexpected end of data while reading statement ID", zap.Int("position", pos), zap.Int("data_length", len(data)))
		return nil, io.ErrUnexpectedEOF
	}
	packet.StatementID = binary.LittleEndian.Uint32(data[pos : pos+4])
	pos += 4

	stmtPrepOk, ok := preparedStmts[packet.StatementID]
	if !ok && stmtPrepOk == nil {
		return nil, fmt.Errorf("prepared statement with ID %d not found: %w", packet.StatementID, ErrUnknownStatement)
	}

	// Read Flags
	if pos+1 > len(data) {
		logger.Error("unexpected end of data while reading flags", zap.Int("position", pos), zap.Int("data_length", len(data)))
		return nil, io.ErrUnexpectedEOF
	}
	packet.Flags = data[pos]
	pos++

	// Read IterationCount
	if pos+4 > len(data) {
		logger.Error("unexpected end of data while reading iteration count", zap.Int("position", pos), zap.Int("data_length", len(data)))
		return nil, io.ErrUnexpectedEOF
	}
	packet.IterationCount = binary.LittleEndian.Uint32(data[pos : pos+4])
	pos += 4

	// CLIENT_QUERY_ATTRIBUTES is negotiated and PARAMETER_COUNT_AVAILABLE flag is set:
	// mysql2 (Node.js) always takes this path against MySQL 8 — the wire layout
	// between iteration_count and the NULL bitmap is augmented with a
	// length-encoded parameter_count, and each declared parameter type is
	// followed by a length-encoded parameter_name string. See
	// https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_com_stmt_execute.html
	// (the CLIENT_QUERY_ATTRIBUTES branch).
	queryAttrsExtension := clientCapabilities&mysql.CLIENT_QUERY_ATTRIBUTES > 0 &&
		(packet.Flags&mysql.PARAMETER_COUNT_AVAILABLE > 0)

	if stmtPrepOk.NumParams > 0 || queryAttrsExtension {
		// Set the parameter count from the prepared statement by default.
		packet.ParameterCount = int(stmtPrepOk.NumParams)

		if queryAttrsExtension {
			// The wire carries a length-encoded parameter_count that overrides
			// stmtPrepOk.NumParams. mysql2 always sends this byte (typically 0
			// when num_params==0) and the decoder MUST advance past it,
			// otherwise it is mis-read as null_bitmap[0] downstream — that is
			// the root cause of the `value: /Q==` / `value: null` corruption
			// in mocks.yaml when recording mysql2 traffic.
			paramCount, isNull, n := utils.ReadLengthEncodedInteger(data[pos:])
			if isNull || n == 0 {
				logger.Error("unexpected end of data while reading length-encoded parameter_count", zap.Int("position", pos), zap.Int("data_length", len(data)))
				return nil, io.ErrUnexpectedEOF
			}
			pos += n
			packet.ParameterCount = int(paramCount)
		}

		if packet.ParameterCount == 0 {
			return packet, nil
		}
		// A count whose NULL bitmap the packet cannot hold is malformed: near
		// MaxInt64, (count+7)/8 below overflows negative and the slice panics,
		// and past MaxInt64 the count converts negative.
		if packet.ParameterCount < 0 || packet.ParameterCount > 8*(len(data)-pos) {
			logger.Error("unexpected end of data for the parameter count", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("parameter_count", packet.ParameterCount))
			return nil, io.ErrUnexpectedEOF
		}

		// Read Parameters only if there are any

		// Read NULL bitmap
		nullBitmapLength := (packet.ParameterCount + 7) / 8
		if pos+nullBitmapLength > len(data) {
			logger.Error("unexpected end of data while reading NULL bitmap", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("null_bitmap_length", nullBitmapLength))
			return nil, io.ErrUnexpectedEOF
		}
		packet.NullBitmap = data[pos : pos+nullBitmapLength]
		pos += int(nullBitmapLength)

		// Read NewParamsBindFlag
		if pos+1 > len(data) {
			logger.Error("unexpected end of data while reading NewParamsBindFlag", zap.Int("position", pos), zap.Int("data_length", len(data)))
			return nil, io.ErrUnexpectedEOF
		}
		packet.NewParamsBindFlag = data[pos]
		pos++

		// Initialize Parameters slice regardless of NewParamsBindFlag
		packet.Parameters = make([]mysql.Parameter, packet.ParameterCount)

		// Read Parameters if NewParamsBindFlag is set
		if packet.NewParamsBindFlag == 1 {
			for i := 0; i < packet.ParameterCount; i++ {
				if pos+2 > len(data) {
					logger.Error("unexpected end of data while reading parameter type", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("parameter_index", i))
					return nil, io.ErrUnexpectedEOF
				}
				packet.Parameters[i].Type = binary.LittleEndian.Uint16(data[pos : pos+2])
				packet.Parameters[i].Unsigned = (data[pos+1] & 0x80) != 0 // Check if the highest bit is set
				pos += 2

				if queryAttrsExtension {
					// Each parameter type is followed by a length-encoded
					// string parameter_name (usually empty when the binding
					// is positional, as in mysql2).
					nameLen, isNull, n := utils.ReadLengthEncodedInteger(data[pos:])
					if isNull || n == 0 {
						logger.Error("unexpected end of data while reading parameter_name length", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("parameter_index", i))
						return nil, io.ErrUnexpectedEOF
					}
					pos += n
					// Compared unconverted, as a value's length below.
					if nameLen > uint64(len(data)-pos) {
						logger.Error("unexpected end of data while reading parameter_name string", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("parameter_index", i), zap.Uint64("name_length", nameLen))
						return nil, io.ErrUnexpectedEOF
					}
					if nameLen > 0 {
						packet.Parameters[i].Name = string(data[pos : pos+int(nameLen)])
					}
					pos += int(nameLen)
				}
			}
		} else {
			// No types on the wire: the statement's last EXECUTE that sent
			// them gives them (see boundTypes). A value's width depends on
			// its type, so a value with no known type cannot be read (see
			// below). Reading every value as a string read a 4-byte INT's
			// first byte as a string length: the EXECUTE failed to decode,
			// and its exchange was left out of the recording, or decoded to
			// garbage.
			for i := 0; i < packet.ParameterCount; i++ {
				if i >= len(boundTypes) {
					// Only a NULL or long data may follow, or the read fails.
					packet.Parameters[i].Type = uint16(mysql.FieldTypeString)
					continue
				}
				packet.Parameters[i].Type = boundTypes[i].Type
				packet.Parameters[i].Unsigned = boundTypes[i].Unsigned
			}
		}

		if packet.NewParamsBindFlag != 1 {
			packet.LegacyParameters = legacyParameters(data[pos:], packet, longDataParams)
		}

		// Read Parameter Values
		for i := 0; i < packet.ParameterCount; i++ {
			// Check if this parameter is NULL according to the NULL bitmap
			byteIndex := i / 8
			bitIndex := i % 8
			if byteIndex < len(packet.NullBitmap) && (packet.NullBitmap[byteIndex]&(1<<bitIndex)) != 0 {
				// Parameter is NULL, set value to nil and continue
				packet.Parameters[i].Value = nil
				continue
			}

			// A parameter sent with COM_STMT_SEND_LONG_DATA has no value in
			// this packet — the server already holds it — but it is not NULL
			// either, so the bitmap check above does not catch it. Reading a
			// value here is what made every streamed-BLOB EXECUTE fail to
			// decode and vanish from the recording (#4262). The bytes live in
			// the SEND_LONG_DATA mock that precedes this one.
			if longDataParams[uint16(i)] {
				packet.Parameters[i].Value = nil
				continue
			}

			if packet.NewParamsBindFlag != 1 && i >= len(boundTypes) {
				if len(boundTypes) == 0 {
					return nil, fmt.Errorf("COM_STMT_EXECUTE of statement %d sends no parameter types (new_params_bind_flag 0), and no earlier EXECUTE of it on this connection sent them", packet.StatementID)
				}
				return nil, fmt.Errorf("COM_STMT_EXECUTE of statement %d sends no parameter types (new_params_bind_flag 0), and a value for its parameter %d, past the %d its placeholders' types are known for", packet.StatementID, i, len(boundTypes))
			}

			if pos >= len(data) {
				logger.Error("unexpected end of data while reading parameter value", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("parameter_index", i))
				return nil, io.ErrUnexpectedEOF
			}

			// Process Parameter based on its type
			param := &packet.Parameters[i]

			// Handle length-encoded values (only for types that require variable-length data)
			switch mysql.FieldType(param.Type) {
			case mysql.FieldTypeString, mysql.FieldTypeVarString, mysql.FieldTypeVarChar, mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB, mysql.FieldTypeJSON:
				// Read the length of the parameter value
				length, _, n := utils.ReadLengthEncodedInteger(data[pos:])
				pos += n
				// Compared unconverted: a malformed length past MaxInt64
				// turns negative as an int, and the slice below panics.
				if length > uint64(len(data)-pos) {
					logger.Error("unexpected end of data while reading length-encoded parameter value", zap.Int("position", pos), zap.Int("data_length", len(data)), zap.Int("parameter_index", i), zap.Uint64("length", length))
					return nil, io.ErrUnexpectedEOF
				}

				if intUtil.IsASCII(string(data[pos : pos+int(length)])) {
					param.Value = string(data[pos : pos+int(length)])
				} else {
					param.Value = intUtil.EncodeBase64(data[pos : pos+int(length)])
				}
				pos += int(length)
			case mysql.FieldTypeLong:
				if len(data[pos:]) < 4 {
					return nil, fmt.Errorf("malformed FieldTypeLong value")
				}
				if param.Unsigned {
					param.Value = uint32(binary.LittleEndian.Uint32(data[pos : pos+4]))
				} else {
					param.Value = int32(binary.LittleEndian.Uint32(data[pos : pos+4]))
				}
				pos += 4

			case mysql.FieldTypeTiny:
				if len(data[pos:]) < 1 {
					return nil, fmt.Errorf("malformed FieldTypeTiny value")
				}
				if param.Unsigned {
					param.Value = uint8(data[pos])
				} else {
					param.Value = int8(data[pos])
				}
				pos += 1

			case mysql.FieldTypeShort, mysql.FieldTypeYear:
				if len(data[pos:]) < 2 {
					return nil, fmt.Errorf("malformed FieldTypeShort value")
				}
				if param.Unsigned {
					param.Value = uint16(binary.LittleEndian.Uint16(data[pos : pos+2]))
				} else {
					param.Value = int16(binary.LittleEndian.Uint16(data[pos : pos+2]))
				}
				pos += 2

			case mysql.FieldTypeLongLong:
				if len(data[pos:]) < 8 {
					return nil, fmt.Errorf("malformed FieldTypeLongLong value")
				}
				if param.Unsigned {
					param.Value = uint64(binary.LittleEndian.Uint64(data[pos : pos+8]))
				} else {
					param.Value = int64(binary.LittleEndian.Uint64(data[pos : pos+8]))
				}
				pos += 8

			case mysql.FieldTypeFloat:
				if len(data[pos:]) < 4 {
					return nil, fmt.Errorf("malformed FieldTypeFloat value")
				}
				// IEEE-754 reinterpret, exactly as FieldTypeDouble below.
				param.Value = math.Float32frombits(binary.LittleEndian.Uint32(data[pos : pos+4]))
				pos += 4

			case mysql.FieldTypeDouble:
				if len(data[pos:]) < 8 {
					return nil, fmt.Errorf("malformed FieldTypeDouble value")
				}
				// IEEE-754 reinterpret, NOT a numeric cast — the wire
				// bytes encode the float's bit pattern. mysql2 binds
				// integer IDs (1, 2, 6, ...) as FieldTypeDouble; casting
				// uint64→float64 makes integer 6 read out as ~4.6e+18
				// (the uint64 of the IEEE-754 bits taken as a float).
				// The captured YAML then carries nonsense values and the
				// matcher can't tell IDs apart at COM_STMT_EXECUTE time.
				param.Value = math.Float64frombits(binary.LittleEndian.Uint64(data[pos : pos+8]))
				pos += 8

			// Fix: Added support for FieldTypeDate and FieldTypeNewDate.
			// Previously this would default to "unsupported parameter type".
			// Uses ParseBinaryDate to correctly decode the binary date format.
			case mysql.FieldTypeDate, mysql.FieldTypeNewDate:
				value, n, err := utils.ParseBinaryDate(data[pos:])
				if err != nil {
					return nil, err
				}
				param.Value = value
				pos += n

			// Fix: Added support for FieldTypeTimestamp and FieldTypeDateTime.
			// Uses ParseBinaryDateTime to correctly decode the binary datetime format.
			case mysql.FieldTypeTimestamp, mysql.FieldTypeDateTime:
				value, n, err := utils.ParseBinaryDateTime(data[pos:])
				if err != nil {
					return nil, err
				}
				param.Value = value
				pos += n

			// Fix: Added support for FieldTypeTime.
			// Uses ParseBinaryTime to correctly decode the binary time format.
			case mysql.FieldTypeTime:
				value, n, err := utils.ParseBinaryTime(data[pos:])
				if err != nil {
					return nil, err
				}
				param.Value = value
				pos += n
			default:
				return nil, fmt.Errorf("unsupported parameter type: %d", param.Type)
			}
		}
	}
	return packet, nil
}

// legacyParameters reads values, the parameter values of packet, an EXECUTE
// sent without its types, as a keploy older than the one that reads such a
// packet with its statement's types did (mysql.StmtExecutePacket's
// LegacyParameters): every value that is not NULL nor long data as a
// length-encoded string, kept as it is when ASCII and base64 otherwise, typed
// FieldTypeString. Nil when that read fails, as it failed then.
func legacyParameters(values []byte, packet *mysql.StmtExecutePacket, longDataParams map[uint16]bool) []mysql.Parameter {
	params := make([]mysql.Parameter, packet.ParameterCount)
	pos := 0
	for i := range params {
		params[i].Type = uint16(mysql.FieldTypeString)
		if byteIndex := i / 8; byteIndex < len(packet.NullBitmap) && packet.NullBitmap[byteIndex]&(1<<(i%8)) != 0 {
			continue
		}
		if longDataParams[uint16(i)] {
			continue
		}
		if pos >= len(values) {
			return nil
		}
		length, _, n := utils.ReadLengthEncodedInteger(values[pos:])
		pos += n
		// Compared unconverted: misread bytes can announce a length past
		// MaxInt64, which int() makes negative and the slice below panics on.
		// That keploy panicked there, and recorded nothing.
		if length > uint64(len(values)-pos) {
			return nil
		}
		v := values[pos : pos+int(length)]
		if intUtil.IsASCII(string(v)) {
			params[i].Value = string(v)
		} else {
			params[i].Value = intUtil.EncodeBase64(v)
		}
		pos += int(length)
	}
	return params
}
