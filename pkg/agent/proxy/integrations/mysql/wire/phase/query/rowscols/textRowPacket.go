package rowscols

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

//ref: https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_com_query_response_text_resultset_row.html

func DecodeTextRow(_ context.Context, _ *zap.Logger, data []byte, columns []*mysql.ColumnDefinition41) (*mysql.TextRow, int, error) {
	if len(data) < 4 {
		return nil, 0, fmt.Errorf("text row packet too short: %d bytes", len(data))
	}
	offset := 0
	row := &mysql.TextRow{
		Header: mysql.Header{
			PayloadLength: utils.ReadUint24(data[offset : offset+3]),
			SequenceID:    data[offset+3],
		},
	}

	offset += 4

	for i, col := range columns {
		// A row cut short (misframed, or a capture hole) is an error, not a
		// panic: a panic kills the recorder for the rest of its connection.
		if offset >= len(data) {
			return nil, offset, fmt.Errorf("text row has %d of its %d values", i, len(columns))
		}
		dataLength := data[offset]
		if dataLength == 0xfb { // NULL
			row.Values = append(row.Values, mysql.ColumnEntry{
				Type:  mysql.FieldType(col.Type),
				Name:  col.Name,
				Value: nil,
			})
			offset++
			continue
		}

		value, _, n, err := utils.ReadLengthEncodedString(data[offset:])
		if err != nil {
			return nil, offset, fmt.Errorf("failed to read length-encoded string: %w", err)
		}
		row.Values = append(row.Values, mysql.ColumnEntry{
			Type:  mysql.FieldType(col.Type),
			Name:  col.Name,
			Value: string(value),
		})
		offset += n
	}

	return row, offset, nil
}

// rowscols/textRowPacket.go

// WriteTextRow streams row as one or more MySQL wire packets using its
// recorded SequenceID (splitting payloads >= 16 MiB - 1 across consecutive
// sequence IDs and emitting a trailing 0-byte packet on exact boundaries)
// directly to w without allocating a whole-row intermediate buffer.
func WriteTextRow(ctx context.Context, logger *zap.Logger, w io.Writer, row *mysql.TextRow, columns []*mysql.ColumnDefinition41) (byte, int64, error) {
	return WriteTextRowWithSeq(ctx, logger, w, row, columns, row.Header.SequenceID)
}

// WriteTextRowWithSeq streams a TextRow packet to w starting at seq, splitting
// payloads >= MaxPacketPayload across sequential packets without mutating row.
func WriteTextRowWithSeq(_ context.Context, logger *zap.Logger, w io.Writer, row *mysql.TextRow, columns []*mysql.ColumnDefinition41, seq byte) (byte, int64, error) {
	var totalLen int64
	var fallback map[int]string
	for i, col := range columns {
		var v interface{}
		if i < len(row.Values) {
			v = row.Values[i].Value
		} else {
			logger.Warn("text row has fewer values than columns; padding with NULL",
				zap.String("column", col.Name),
				zap.Int("column_index", i),
				zap.Int("row_values", len(row.Values)),
				zap.Int("columns", len(columns)))
		}
		switch x := v.(type) {
		case nil:
			totalLen++
		case string:
			totalLen += int64(utils.LengthEncodedIntegerSize(uint64(len(x)))) + int64(len(x))
		case []byte:
			totalLen += int64(utils.LengthEncodedIntegerSize(uint64(len(x)))) + int64(len(x))
		default:
			s := fmt.Sprint(x)
			if fallback == nil {
				fallback = make(map[int]string)
			}
			fallback[i] = s
			totalLen += int64(utils.LengthEncodedIntegerSize(uint64(len(s)))) + int64(len(s))
		}
	}

	pw := utils.NewPacketChunkWriter(w, totalLen, seq)
	for i := range columns {
		var v interface{}
		if i < len(row.Values) {
			v = row.Values[i].Value
		}
		switch x := v.(type) {
		case nil:
			if err := pw.WriteByte(0xfb); err != nil {
				return 0, 0, fmt.Errorf("failed to write NULL: %w", err)
			}
		case string:
			if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(len(x))); err != nil {
				return 0, 0, fmt.Errorf("failed to write lenenc string: %w", err)
			}
			if len(x) > 0 {
				if _, err := pw.WriteString(x); err != nil {
					return 0, 0, fmt.Errorf("failed to write lenenc string: %w", err)
				}
			}
		case []byte:
			if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(len(x))); err != nil {
				return 0, 0, fmt.Errorf("failed to write len for bytes: %w", err)
			}
			if len(x) > 0 {
				if _, err := pw.Write(x); err != nil {
					return 0, 0, fmt.Errorf("failed to write bytes: %w", err)
				}
			}
		default:
			s := fallback[i]
			if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(len(s))); err != nil {
				return 0, 0, fmt.Errorf("failed to write fallback string: %w", err)
			}
			if len(s) > 0 {
				if _, err := pw.WriteString(s); err != nil {
					return 0, 0, fmt.Errorf("failed to write fallback string: %w", err)
				}
			}
		}
	}

	return pw.Finish()
}

func EncodeTextRow(ctx context.Context, logger *zap.Logger, row *mysql.TextRow, columns []*mysql.ColumnDefinition41) ([]byte, error) {
	var out bytes.Buffer
	if _, _, err := WriteTextRow(ctx, logger, &out, row, columns); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
