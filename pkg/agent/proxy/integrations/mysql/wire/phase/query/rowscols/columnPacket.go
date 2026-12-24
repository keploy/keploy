package rowscols

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

//ref: https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_com_query_response_text_resultset_column_definition.html

// columnFixedTailLen is the length of a column definition's fixed-length
// fields after its six length-encoded strings.
const columnFixedTailLen = 13

// DecodeColumn decodes the column definition packet b (with its 4-byte
// header) as the connection frames it: with MariaDB's extended type
// information after org_name when framing says so.
func DecodeColumn(_ context.Context, _ *zap.Logger, b []byte, framing mysql.MetadataFraming) (*mysql.ColumnDefinition41, int, error) {
	packet := &mysql.ColumnDefinition41{
		Header: mysql.Header{},
	}
	if len(b) < 4 {
		return nil, 0, fmt.Errorf("invalid column definition packet")
	}
	var pos = 0

	// Read packet header
	packet.Header.PayloadLength = utils.ReadUint24(b[pos : pos+3])
	packet.Header.SequenceID = uint8(b[pos+3])
	pos += 4

	//catalog
	catalog, _, n, err := utils.ReadLengthEncodedString(b[pos:])
	if err != nil {
		return nil, pos, err
	}
	packet.Catalog = string(catalog)
	pos += n

	//schema
	schema, _, n, err := utils.ReadLengthEncodedString(b[pos:])
	if err != nil {
		return nil, pos, err
	}
	packet.Schema = string(schema)
	pos += n

	//table
	table, _, n, err := utils.ReadLengthEncodedString(b[pos:])
	if err != nil {
		return nil, pos, err
	}
	packet.Table = string(table)
	pos += n

	//org_table
	orgTable, _, n, err := utils.ReadLengthEncodedString(b[pos:])
	if err != nil {
		return nil, pos, err
	}
	packet.OrgTable = string(orgTable)
	pos += n

	//name
	name, _, n, err := utils.ReadLengthEncodedString(b[pos:])
	if err != nil {
		return nil, pos, err
	}
	packet.Name = string(name)
	pos += n

	//org_name
	orgName, _, n, err := utils.ReadLengthEncodedString(b[pos:])
	if err != nil {
		return nil, pos, err
	}
	packet.OrgName = string(orgName)
	pos += n

	if framing.ExtendedMetadata() {
		ext, n, err := decodeExtendedMetadata(b[pos:])
		if err != nil {
			return nil, pos, err
		}
		packet.ExtendedMetadata = ext
		pos += n
	}

	// The fixed-length tail: [0x0c], character_set(2), column_length(4),
	// type(1), flags(2), decimals(1), filler(2). A column definition cut
	// short (misframed, or a capture hole) must fail here, not panic below:
	// a panic kills the recorder for the rest of its connection.
	if len(b)-pos < columnFixedTailLen {
		return nil, pos, fmt.Errorf("column definition truncated: %d of its %d fixed-length bytes present", max(len(b)-pos, 0), columnFixedTailLen)
	}

	// [0x0c], the length of the fixed-length fields. Anything else means the
	// fields before it were not where this decoder read them (a MariaDB
	// column definition read without its extended type information, or the
	// reverse): decoding on would shift every field after it.
	if b[pos] != 0x0c {
		return nil, pos, fmt.Errorf("column definition's fixed-length fields are not where they belong: 0x%02x where their length 0x0c is", b[pos])
	}
	packet.FixedLength = 0x0c
	pos++

	//character_set
	packet.CharacterSet = binary.LittleEndian.Uint16(b[pos:])
	pos += 2

	//column_length
	packet.ColumnLength = binary.LittleEndian.Uint32(b[pos:])
	pos += 4

	//type
	packet.Type = b[pos]
	pos++

	// flag
	packet.Flags = binary.LittleEndian.Uint16(b[pos:])
	pos += 2

	// decimals 1
	packet.Decimals = b[pos]
	pos++

	//filler [0x00][0x00]
	packet.Filler = b[pos : pos+2]
	pos += 2

	// If more data, the command was COM_FIELD_LIST: a default value follows.
	// pos counts the 4-byte header, PayloadLength does not. Only inspect len(b)
	// beyond PayloadLength when PayloadLength == MaxPacketPayload (a joined
	// multi-packet column), so concatenated buffers like [col][row][eof] never
	// bleed into DefaultValue and truncated definitions still fail cleanly.
	if packet.Header.PayloadLength > uint32(pos-4) || (packet.Header.PayloadLength == utils.MaxPacketPayload && len(b) > pos) {
		//length of default value lenenc-int
		defaultValueLength, _, n := utils.ReadLengthEncodedInteger(b[pos:])
		if n == 0 {
			return nil, pos, fmt.Errorf("column definition truncated before its default value's length")
		}
		pos += n

		if defaultValueLength > uint64(len(b)-pos) {
			return nil, pos, fmt.Errorf("column definition's default value (%d bytes) overruns the packet", defaultValueLength)
		}

		//default value string[$len]
		packet.DefaultValue = string(b[pos:(pos + int(defaultValueLength))])
		pos += int(defaultValueLength)
	}

	return packet, pos, nil
}

// decodeExtendedMetadata decodes a MariaDB column definition's extended type
// information at the start of b: a length-encoded length, then that many
// bytes of entries, each a one-byte kind and a length-encoded string. It
// returns the entries and the bytes read.
func decodeExtendedMetadata(b []byte) ([]mysql.ColumnExtendedMetadata, int, error) {
	size, _, n := utils.ReadLengthEncodedInteger(b)
	if n == 0 {
		return nil, 0, fmt.Errorf("column definition truncated before its extended type information")
	}
	if size > uint64(len(b)-n) {
		return nil, 0, fmt.Errorf("column definition's extended type information (%d bytes) overruns the packet", size)
	}
	block := b[n : n+int(size)]
	var ext []mysql.ColumnExtendedMetadata
	for len(block) > 0 {
		kind := block[0]
		value, _, m, err := utils.ReadLengthEncodedString(block[1:])
		if err != nil {
			return nil, 0, fmt.Errorf("column definition's extended type information does not decode: %w", err)
		}
		ext = append(ext, mysql.ColumnExtendedMetadata{Kind: kind, Value: string(value)})
		block = block[1+m:]
	}
	return ext, n + int(size), nil
}

// WriteColumn streams a single ColumnDefinition41 packet to w using its
// recorded Header.SequenceID, splitting payloads >= 16 MiB - 1 across
// sequential packets without mutating packet.
func WriteColumn(ctx context.Context, logger *zap.Logger, w io.Writer, packet *mysql.ColumnDefinition41, framing mysql.MetadataFraming) (byte, int64, error) {
	return WriteColumnWithSeq(ctx, logger, w, packet, packet.Header.SequenceID, framing)
}

// WriteColumnWithSeq streams a single ColumnDefinition41 packet to w starting
// at seq, splitting payloads >= MaxPacketPayload across sequential packets.
func WriteColumnWithSeq(_ context.Context, _ *zap.Logger, w io.Writer, packet *mysql.ColumnDefinition41, seq byte, framing mysql.MetadataFraming) (byte, int64, error) {
	strLen := func(s string) int64 {
		return int64(utils.LengthEncodedIntegerSize(uint64(len(s)))) + int64(len(s))
	}
	totalLen := strLen(packet.Catalog) +
		strLen(packet.Schema) +
		strLen(packet.Table) +
		strLen(packet.OrgTable) +
		strLen(packet.Name) +
		strLen(packet.OrgName)

	var extLen int64
	if framing.ExtendedMetadata() {
		for _, e := range packet.ExtendedMetadata {
			extLen += 1 + strLen(e.Value)
		}
		totalLen += int64(utils.LengthEncodedIntegerSize(uint64(extLen))) + extLen
	}
	totalLen += columnFixedTailLen
	if packet.DefaultValue != "" {
		totalLen += strLen(packet.DefaultValue)
	}

	pw := utils.NewPacketChunkWriter(w, totalLen, seq)
	writeStr := func(s, field string) error {
		if err := utils.WriteLengthEncodedStringTo(pw, s); err != nil {
			return fmt.Errorf("failed to write %s: %w", field, err)
		}
		return nil
	}
	if err := writeStr(packet.Catalog, "Catalog"); err != nil {
		return 0, 0, err
	}
	if err := writeStr(packet.Schema, "Schema"); err != nil {
		return 0, 0, err
	}
	if err := writeStr(packet.Table, "Table"); err != nil {
		return 0, 0, err
	}
	if err := writeStr(packet.OrgTable, "OrgTable"); err != nil {
		return 0, 0, err
	}
	if err := writeStr(packet.Name, "Name"); err != nil {
		return 0, 0, err
	}
	if err := writeStr(packet.OrgName, "OrgName"); err != nil {
		return 0, 0, err
	}
	if framing.ExtendedMetadata() {
		if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(extLen)); err != nil {
			return 0, 0, fmt.Errorf("failed to write extended type information's length: %w", err)
		}
		for _, e := range packet.ExtendedMetadata {
			if err := pw.WriteByte(e.Kind); err != nil {
				return 0, 0, fmt.Errorf("failed to write extended type information: %w", err)
			}
			if err := utils.WriteLengthEncodedStringTo(pw, e.Value); err != nil {
				return 0, 0, fmt.Errorf("failed to write extended type information: %w", err)
			}
		}
	}

	var tail [columnFixedTailLen]byte
	tail[0] = packet.FixedLength
	binary.LittleEndian.PutUint16(tail[1:3], packet.CharacterSet)
	binary.LittleEndian.PutUint32(tail[3:7], packet.ColumnLength)
	tail[7] = packet.Type
	binary.LittleEndian.PutUint16(tail[8:10], packet.Flags)
	tail[10] = packet.Decimals
	if len(packet.Filler) == 2 {
		tail[11] = packet.Filler[0]
		tail[12] = packet.Filler[1]
	}
	if _, err := pw.Write(tail[:]); err != nil {
		return 0, 0, fmt.Errorf("failed to write column fixed fields: %w", err)
	}
	if packet.DefaultValue != "" {
		if err := writeStr(packet.DefaultValue, "DefaultValue"); err != nil {
			return 0, 0, err
		}
	}
	return pw.Finish()
}

// EncodeColumn encodes packet as a column definition packet (with its 4-byte
// header) framed as the connection it is sent on negotiated: with its MariaDB
// extended type information when framing says so (an empty one where it has
// none), without it otherwise.
func EncodeColumn(ctx context.Context, logger *zap.Logger, packet *mysql.ColumnDefinition41, framing mysql.MetadataFraming) ([]byte, error) {
	var out bytes.Buffer
	if _, _, err := WriteColumn(ctx, logger, &out, packet, framing); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
