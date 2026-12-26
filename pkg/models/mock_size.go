package models

import (
	"math"
	"net"

	"github.com/jackc/pgx/v5/pgtype"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const maxEstimateValueDepth = 16

func addNonNegBytes(acc, delta int64) int64 {
	if delta <= 0 {
		return acc
	}
	if acc > math.MaxInt64-delta {
		return math.MaxInt64
	}
	return acc + delta
}

func estimateStringMapBytes(m map[string]string) int64 {
	var n int64
	for k, v := range m {
		n = addNonNegBytes(n, int64(16+len(k)+len(v)))
	}
	return n
}

func estimateStringSliceBytes(ss []string) int64 {
	var n int64
	for _, s := range ss {
		n = addNonNegBytes(n, int64(16+len(s)))
	}
	return n
}

func estimateAnyValueBytes(v any, depth int) int64 {
	if v == nil {
		return 0
	}
	if depth >= maxEstimateValueDepth {
		return 32
	}
	switch x := v.(type) {
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return 8
	case string:
		return int64(16 + len(x))
	case PostgresV3SafeString:
		return int64(16 + len(x))
	case []byte:
		return int64(24 + len(x))
	case net.HardwareAddr:
		return int64(24 + len(x))
	case PostgresV3CellRaw:
		return int64(32 + len(x.Bytes))
	case *PostgresV3CellRaw:
		if x == nil {
			return 0
		}
		return int64(32 + len(x.Bytes))
	case PostgresV3Cell:
		return estimateAnyValueBytes(x.Value, depth+1)
	case PostgresV3Cells:
		return estimatePostgresV3CellsBytes(x, depth+1)
	case []string:
		return addNonNegBytes(24, estimateStringSliceBytes(x))
	case []any:
		n := int64(24)
		for _, elem := range x {
			n = addNonNegBytes(n, 16)
			n = addNonNegBytes(n, estimateAnyValueBytes(elem, depth+1))
		}
		return n
	case map[string]any:
		n := int64(48)
		for k, val := range x {
			n = addNonNegBytes(n, int64(32+len(k)))
			n = addNonNegBytes(n, estimateAnyValueBytes(val, depth+1))
		}
		return n
	case pgtype.Numeric:
		n := int64(48)
		if x.Int != nil {
			n = addNonNegBytes(n, int64(len(x.Int.Bits())*8))
		}
		return n
	case pgtype.Bits:
		return int64(32 + len(x.Bytes))
	case pgtype.Hstore:
		n := int64(48)
		for k, val := range x {
			n = addNonNegBytes(n, int64(32+len(k)))
			if val != nil {
				n = addNonNegBytes(n, int64(16+len(*val)))
			}
		}
		return n
	case pgtype.TSVector:
		n := int64(32)
		for _, lex := range x.Lexemes {
			n = addNonNegBytes(n, int64(24+len(lex.Word)+len(lex.Positions)*4))
		}
		return n
	case pgtype.Path:
		return int64(32 + len(x.P)*16)
	case pgtype.Polygon:
		return int64(32 + len(x.P)*16)
	case pgtype.Range[any]:
		n := int64(48)
		n = addNonNegBytes(n, estimateAnyValueBytes(x.Lower, depth+1))
		n = addNonNegBytes(n, estimateAnyValueBytes(x.Upper, depth+1))
		return n
	case pgtype.Multirange[pgtype.Range[any]]:
		n := int64(24)
		for _, r := range x {
			n = addNonNegBytes(n, estimateAnyValueBytes(r, depth+1))
		}
		return n
	default:
		return 32
	}
}

func estimatePostgresV3CellsBytes(cells PostgresV3Cells, depth int) int64 {
	if depth > maxEstimateValueDepth {
		return 0
	}
	var n int64
	for _, cell := range cells {
		n = addNonNegBytes(n, 16)
		n = addNonNegBytes(n, estimateAnyValueBytes(cell.Value, depth+1))
	}
	return n
}

func estimatePostgresV3RowsBytes(rows []PostgresV3Cells, depth int) int64 {
	var n int64
	for _, row := range rows {
		n = addNonNegBytes(n, 24)
		n = addNonNegBytes(n, estimatePostgresV3CellsBytes(row, depth))
	}
	return n
}

func estimateMySQLColumnsBytes(cols []*mysql.ColumnDefinition41) int64 {
	var n int64
	for _, c := range cols {
		if c == nil {
			continue
		}
		n = addNonNegBytes(n, int64(128+len(c.Catalog)+len(c.Schema)+len(c.Table)+len(c.OrgTable)+len(c.Name)+len(c.OrgName)+len(c.Filler)+len(c.DefaultValue)))
		for _, em := range c.ExtendedMetadata {
			n = addNonNegBytes(n, int64(16+len(em.Value)))
		}
	}
	return n
}

func estimateMySQLColumnEntriesBytes(vals []mysql.ColumnEntry) int64 {
	var n int64
	for i := range vals {
		n = addNonNegBytes(n, int64(24+len(vals[i].Name)))
		n = addNonNegBytes(n, estimateAnyValueBytes(vals[i].Value, 0))
	}
	return n
}

func estimateMySQLParamsBytes(params []mysql.Parameter) int64 {
	var n int64
	for i := range params {
		n = addNonNegBytes(n, int64(24+len(params[i].Name)))
		n = addNonNegBytes(n, estimateAnyValueBytes(params[i].Value, 0))
	}
	return n
}

func estimateMySQLMessageBytes(msg any) int64 {
	if msg == nil {
		return 0
	}
	var n int64
	switch v := msg.(type) {
	case *mysql.TextResultSet:
		if v == nil {
			return 0
		}
		n = addNonNegBytes(n, estimateMySQLColumnsBytes(v.Columns))
		n = addNonNegBytes(n, int64(len(v.EOFAfterColumns)))
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			n = addNonNegBytes(n, 32)
			n = addNonNegBytes(n, estimateMySQLColumnEntriesBytes(row.Values))
		}
		if v.FinalResponse != nil {
			n = addNonNegBytes(n, int64(24+len(v.FinalResponse.Data)+len(v.FinalResponse.Type)))
		}
	case mysql.TextResultSet:
		return estimateMySQLMessageBytes(&v)
	case *mysql.BinaryProtocolResultSet:
		if v == nil {
			return 0
		}
		n = addNonNegBytes(n, estimateMySQLColumnsBytes(v.Columns))
		n = addNonNegBytes(n, int64(len(v.EOFAfterColumns)))
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			n = addNonNegBytes(n, int64(32+len(row.RowNullBuffer)))
			n = addNonNegBytes(n, estimateMySQLColumnEntriesBytes(row.Values))
		}
		if v.FinalResponse != nil {
			n = addNonNegBytes(n, int64(24+len(v.FinalResponse.Data)+len(v.FinalResponse.Type)))
		}
	case mysql.BinaryProtocolResultSet:
		return estimateMySQLMessageBytes(&v)
	case *mysql.QueryPacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Query)+len(v.NullBitmap)))
			n = addNonNegBytes(n, estimateMySQLParamsBytes(v.Parameters))
		}
	case mysql.QueryPacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.StmtPreparePacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Query)))
		}
	case mysql.StmtPreparePacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.StmtPrepareOkPacket:
		if v != nil {
			n = addNonNegBytes(n, estimateMySQLColumnsBytes(v.ParamDefs))
			n = addNonNegBytes(n, estimateMySQLColumnsBytes(v.ColumnDefs))
			n = addNonNegBytes(n, int64(len(v.EOFAfterParamDefs)+len(v.EOFAfterColumnDefs)))
		}
	case mysql.StmtPrepareOkPacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.StmtExecutePacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.NullBitmap)))
			n = addNonNegBytes(n, estimateMySQLParamsBytes(v.Parameters))
			n = addNonNegBytes(n, estimateMySQLParamsBytes(v.LegacyParameters))
		}
	case mysql.StmtExecutePacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.StmtSendLongDataPacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Data)))
		}
	case mysql.StmtSendLongDataPacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.GenericResponse:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Data)+len(v.Type)))
		}
	case mysql.GenericResponse:
		return estimateMySQLMessageBytes(&v)
	case *mysql.OKPacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Info)))
		}
	case mysql.OKPacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.ERRPacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.ErrorMessage)+len(v.SQLState)+len(v.SQLStateMarker)))
		}
	case mysql.ERRPacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.LocalInFileRequestPacket:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Filename)))
		}
	case mysql.LocalInFileRequestPacket:
		return estimateMySQLMessageBytes(&v)
	case *mysql.HandshakeV10Packet:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.ServerVersion)+len(v.AuthPluginData)))
		}
	case mysql.HandshakeV10Packet:
		return estimateMySQLMessageBytes(&v)
	case *mysql.HandshakeResponse41Packet:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Username)+len(v.AuthResponse)+len(v.Database)+len(v.AuthPluginName)))
			n = addNonNegBytes(n, estimateStringMapBytes(v.ConnectionAttributes))
		}
	case mysql.HandshakeResponse41Packet:
		return estimateMySQLMessageBytes(&v)
	}
	return n
}

func estimateMongoMessageBytes(msg any) int64 {
	var n int64 = 256
	switch v := msg.(type) {
	case *MongoOpMessage:
		if v != nil {
			for _, s := range v.Sections {
				n = addNonNegBytes(n, int64(len(s)))
			}
		}
	case MongoOpMessage:
		for _, s := range v.Sections {
			n = addNonNegBytes(n, int64(len(s)))
		}
	case *MongoOpReply:
		if v != nil {
			for _, d := range v.Documents {
				n = addNonNegBytes(n, int64(len(d)))
			}
		}
	case MongoOpReply:
		for _, d := range v.Documents {
			n = addNonNegBytes(n, int64(len(d)))
		}
	case *MongoOpQuery:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.FullCollectionName)+len(v.Query)+len(v.ReturnFieldsSelector)))
		}
	case MongoOpQuery:
		n = addNonNegBytes(n, int64(len(v.FullCollectionName)+len(v.Query)+len(v.ReturnFieldsSelector)))
	case *MongoOpInsert:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.FullCollectionName)))
			for _, d := range v.Documents {
				n = addNonNegBytes(n, int64(len(d)))
			}
		}
	case MongoOpInsert:
		n = addNonNegBytes(n, int64(len(v.FullCollectionName)))
		for _, d := range v.Documents {
			n = addNonNegBytes(n, int64(len(d)))
		}
	case *MongoOpUpdate:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.FullCollectionName)+len(v.Selector)+len(v.Update)))
		}
	case MongoOpUpdate:
		n = addNonNegBytes(n, int64(len(v.FullCollectionName)+len(v.Selector)+len(v.Update)))
	case *MongoOpDelete:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.FullCollectionName)+len(v.Selector)))
		}
	case MongoOpDelete:
		n = addNonNegBytes(n, int64(len(v.FullCollectionName)+len(v.Selector)))
	case *MongoOpGetMore:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.FullCollectionName)))
		}
	case MongoOpGetMore:
		n = addNonNegBytes(n, int64(len(v.FullCollectionName)))
	case *MongoOpKillCursors:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.CursorIDs))*8)
		}
	case MongoOpKillCursors:
		n = addNonNegBytes(n, int64(len(v.CursorIDs))*8)
	case *MongoOpCompressed:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.CompressedData)))
		}
	case MongoOpCompressed:
		n = addNonNegBytes(n, int64(len(v.CompressedData)))
	case *MongoOpUnknown:
		if v != nil {
			n = addNonNegBytes(n, int64(len(v.Data)))
		}
	case MongoOpUnknown:
		n = addNonNegBytes(n, int64(len(v.Data)))
	}
	return n
}

func estimatePostgresV3SpecBytes(pg3 *PostgresV3Spec) int64 {
	if pg3 == nil {
		return 0
	}
	var n int64
	if pg3.Data != nil {
		n = addNonNegBytes(n, int64(256+len(pg3.Data.Schema)+len(pg3.Data.Table)))
		n = addNonNegBytes(n, estimateStringSliceBytes(pg3.Data.PrimaryKey))
		n = addNonNegBytes(n, estimateStringSliceBytes(pg3.Data.Columns))
		n = addNonNegBytes(n, estimatePostgresV3RowsBytes(pg3.Data.Rows, 0))
	}
	if pg3.Query != nil {
		q := pg3.Query
		n = addNonNegBytes(n, int64(256+len(q.Class)+len(q.Lifetime)+len(q.SQLAstHash)+len(q.SQLNormalized)+len(q.InvocationID)+len(q.PrecedingTxState)))
		n = addNonNegBytes(n, estimateStringSliceBytes(q.Relations))
		n = addNonNegBytes(n, int64(len(q.ParamOIDs)*4+len(q.VolatilePositions)*8+len(q.BindFormats)*8+len(q.ResultFormats)*8))
		n = addNonNegBytes(n, estimatePostgresV3CellsBytes(q.BindValues, 0))
		n = addNonNegBytes(n, estimatePostgresV3CellsBytes(q.Literals, 0))
		if resp := q.Response; resp != nil {
			n = addNonNegBytes(n, int64(64+len(resp.CommandComplete)+len(resp.TimeZone)+len(resp.DateStyle)+len(resp.IntervalStyle)))
			for i := range resp.RowDescription {
				n = addNonNegBytes(n, int64(48+len(resp.RowDescription[i].Name)))
			}
			n = addNonNegBytes(n, estimatePostgresV3RowsBytes(resp.Rows, 0))
			if resp.Error != nil {
				n = addNonNegBytes(n, int64(64+len(resp.Error.Severity)+len(resp.Error.Code)+len(resp.Error.Message)+len(resp.Error.Detail)+len(resp.Error.Hint)))
			}
			if resp.CopyOut != nil {
				n = addNonNegBytes(n, int64(32+len(resp.CopyOut.ColumnFormatCodes)*2))
				for _, chunk := range resp.CopyOut.Data {
					n = addNonNegBytes(n, int64(24+len(chunk)))
				}
			}
			if resp.CopyIn != nil {
				n = addNonNegBytes(n, int64(32+len(resp.CopyIn.ColumnFormatCodes)*2))
			}
			for i := range resp.Notices {
				nt := &resp.Notices[i]
				n = addNonNegBytes(n, int64(48+len(nt.Severity)+len(nt.Code)+len(nt.Message)+len(nt.Detail)+len(nt.Hint)))
			}
			for i := range resp.Notifications {
				nf := &resp.Notifications[i]
				n = addNonNegBytes(n, int64(32+len(nf.Channel)+len(nf.Payload)))
			}
			if fc := resp.FunctionCall; fc != nil {
				n = addNonNegBytes(n, int64(48+len(fc.ArgFormats)*2))
				n = addNonNegBytes(n, estimatePostgresV3CellsBytes(fc.Args, 0))
				n = addNonNegBytes(n, estimateAnyValueBytes(fc.Result.Value, 0))
			}
		}
		if se := q.SideEffects; se != nil {
			n = addNonNegBytes(n, int64(64+len(se.TxTransition)))
			for i := range se.RowMutations {
				rm := &se.RowMutations[i]
				n = addNonNegBytes(n, int64(48+len(rm.Op)+len(rm.Schema)+len(rm.Table)))
				n = addNonNegBytes(n, estimateStringSliceBytes(rm.PK))
				n = addNonNegBytes(n, estimateStringMapBytes(rm.Columns))
			}
		}
	}
	if pg3.Session != nil {
		n = addNonNegBytes(n, 256)
	}
	if pg3.Catalog != nil {
		n = addNonNegBytes(n, 256)
	}
	if pg3.Generator != nil {
		n = addNonNegBytes(n, int64(256+len(pg3.Generator.Name)+len(pg3.Generator.Type)+len(pg3.Generator.Policy)))
		n = addNonNegBytes(n, estimateStringSliceBytes(pg3.Generator.RecordedValues))
	}
	return n
}

// HTTPResponsePayloadBytes returns the total payload byte length carried by r
// across Body, BodyRaw (binary/undecoded responses), Binary, and StreamBody.
// Shared by response-spill eligibility and ingest size accounting so binary or
// streamed HTTP responses are never charged without being eligible to spill.
func HTTPResponsePayloadBytes(r *HTTPResp) int {
	if r == nil {
		return 0
	}
	n := len(r.Body) + len(r.BodyRaw) + len(r.Binary)
	for i := range r.StreamBody {
		for j := range r.StreamBody[i].Data {
			n += len(r.StreamBody[i].Data[j].Key) + len(r.StreamBody[i].Data[j].Value)
		}
	}
	return n
}

// EstimateMockPayloadBytes returns a conservative, non-negative estimate of the
// in-memory/uncompressed payload and metadata bytes carried by m across every
// supported protocol (HTTP, HTTP2, gRPC, Mongo requests and responses, MySQL
// including PacketBundle.Message result-set rows and prepared parameters,
// PostgresV2, PostgresV3 including BindValues/Literals/Rows/JSONB/arrays/CopyOut,
// Generic/Redis/Kafka, DNS, and Metadata).
//
// Callers that need fixed per-mock envelope or struct overhead (for example
// batch sizing or resident fallback accounting) add their own constant on top
// of this shared payload estimate. Nil-safe: returns 0 for nil m.
func EstimateMockPayloadBytes(m *Mock) int64 {
	if m == nil {
		return 0
	}
	n := int64(len(m.Name))
	n = addNonNegBytes(n, estimateStringMapBytes(m.Spec.Metadata))

	if req := m.Spec.HTTPReq; req != nil {
		n = addNonNegBytes(n, int64(len(req.URL)+len(req.Body)+len(req.BodyRaw)+len(req.Binary)))
		n = addNonNegBytes(n, estimateStringMapBytes(req.Header))
		n = addNonNegBytes(n, estimateStringMapBytes(req.URLParams))
		for i := range req.Form {
			n = addNonNegBytes(n, int64(len(req.Form[i].Key)))
			for _, v := range req.Form[i].Values {
				n = addNonNegBytes(n, int64(len(v)))
			}
			for _, p := range req.Form[i].Paths {
				n = addNonNegBytes(n, int64(len(p)))
			}
			for _, fn := range req.Form[i].FileNames {
				n = addNonNegBytes(n, int64(len(fn)))
			}
			for _, fc := range req.Form[i].FileContents {
				n = addNonNegBytes(n, int64(len(fc)))
			}
		}
	}
	if resp := m.Spec.HTTPResp; resp != nil {
		n = addNonNegBytes(n, int64(len(resp.Body)+len(resp.BodyRaw)+len(resp.Binary)+len(resp.StatusMessage)))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Header))
		for i := range resp.StreamBody {
			for j := range resp.StreamBody[i].Data {
				n = addNonNegBytes(n, int64(16+len(resp.StreamBody[i].Data[j].Key)+len(resp.StreamBody[i].Data[j].Value)))
			}
		}
	}

	if req := m.Spec.HTTP2Req; req != nil {
		n = addNonNegBytes(n, int64(len(req.URL)+len(req.Authority)+len(req.Scheme)+len(req.Body)))
		n = addNonNegBytes(n, estimateStringMapBytes(req.Headers))
	}
	if resp := m.Spec.HTTP2Resp; resp != nil {
		n = addNonNegBytes(n, int64(len(resp.Body)))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Headers))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Trailers))
	}

	if req := m.Spec.GRPCReq; req != nil {
		n = addNonNegBytes(n, int64(len(req.Body.DecodedData)))
		n = addNonNegBytes(n, estimateStringMapBytes(req.Headers.PseudoHeaders))
		n = addNonNegBytes(n, estimateStringMapBytes(req.Headers.OrdinaryHeaders))
		for i := range req.AdditionalMessages {
			n = addNonNegBytes(n, int64(32+len(req.AdditionalMessages[i].DecodedData)))
		}
	}
	if resp := m.Spec.GRPCResp; resp != nil {
		n = addNonNegBytes(n, int64(len(resp.Body.DecodedData)))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Headers.PseudoHeaders))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Headers.OrdinaryHeaders))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Trailers.PseudoHeaders))
		n = addNonNegBytes(n, estimateStringMapBytes(resp.Trailers.OrdinaryHeaders))
		for i := range resp.AdditionalMessages {
			n = addNonNegBytes(n, int64(32+len(resp.AdditionalMessages[i].DecodedData)))
		}
	}

	for i := range m.Spec.MongoRequests {
		n = addNonNegBytes(n, estimateMongoMessageBytes(m.Spec.MongoRequests[i].Message))
	}
	for i := range m.Spec.MongoResponses {
		n = addNonNegBytes(n, estimateMongoMessageBytes(m.Spec.MongoResponses[i].Message))
	}

	for i := range m.Spec.GenericRequests {
		for j := range m.Spec.GenericRequests[i].Message {
			n = addNonNegBytes(n, int64(len(m.Spec.GenericRequests[i].Message[j].Type)+len(m.Spec.GenericRequests[i].Message[j].Data)))
		}
	}
	for i := range m.Spec.GenericResponses {
		for j := range m.Spec.GenericResponses[i].Message {
			n = addNonNegBytes(n, int64(len(m.Spec.GenericResponses[i].Message[j].Type)+len(m.Spec.GenericResponses[i].Message[j].Data)))
		}
	}

	for i := range m.Spec.MySQLRequests {
		n = addNonNegBytes(n, 256)
		var hdrLen int64
		if hdr := m.Spec.MySQLRequests[i].Header; hdr != nil && hdr.Header != nil {
			hdrLen = int64(hdr.Header.PayloadLength)
		}
		msgBytes := estimateMySQLMessageBytes(m.Spec.MySQLRequests[i].Message)
		n = addNonNegBytes(n, max(hdrLen, msgBytes))
		n = addNonNegBytes(n, estimateStringMapBytes(m.Spec.MySQLRequests[i].Meta))
	}
	for i := range m.Spec.MySQLResponses {
		n = addNonNegBytes(n, 256)
		var hdrLen int64
		if hdr := m.Spec.MySQLResponses[i].Header; hdr != nil && hdr.Header != nil {
			hdrLen = int64(hdr.Header.PayloadLength)
		}
		payloadBytes := max(
			int64(len(m.Spec.MySQLResponses[i].Payload)),
			hdrLen,
			estimateMySQLMessageBytes(m.Spec.MySQLResponses[i].Message),
		)
		n = addNonNegBytes(n, payloadBytes)
		n = addNonNegBytes(n, estimateStringMapBytes(m.Spec.MySQLResponses[i].Meta))
	}

	for i := range m.Spec.PostgresRequestsV2 {
		for j := range m.Spec.PostgresRequestsV2[i].Packets {
			p := &m.Spec.PostgresRequestsV2[i].Packets[j]
			n = addNonNegBytes(n, 256)
			if p.Header != nil && p.Header.Header != nil {
				n = addNonNegBytes(n, int64(p.Header.Header.PayloadLength))
			}
			n = addNonNegBytes(n, estimateStringMapBytes(p.Meta))
		}
	}
	for i := range m.Spec.PostgresResponsesV2 {
		n = addNonNegBytes(n, 256)
		var pktPayloadBytes int64
		for j := range m.Spec.PostgresResponsesV2[i].Packets {
			p := &m.Spec.PostgresResponsesV2[i].Packets[j]
			n = addNonNegBytes(n, 256)
			if p.Header != nil && p.Header.Header != nil {
				pktPayloadBytes = addNonNegBytes(pktPayloadBytes, int64(p.Header.Header.PayloadLength))
			}
			n = addNonNegBytes(n, estimateStringMapBytes(p.Meta))
		}
		n = addNonNegBytes(n, max(int64(len(m.Spec.PostgresResponsesV2[i].Payload)), pktPayloadBytes))
	}

	n = addNonNegBytes(n, estimatePostgresV3SpecBytes(m.Spec.PostgresV3))

	if m.Spec.DNSReq != nil {
		n = addNonNegBytes(n, int64(64+len(m.Spec.DNSReq.Name)))
	}
	if m.Spec.DNSResp != nil {
		n = addNonNegBytes(n, 64)
		for _, s := range m.Spec.DNSResp.Answers {
			n = addNonNegBytes(n, int64(16+len(s)))
		}
		for _, s := range m.Spec.DNSResp.Ns {
			n = addNonNegBytes(n, int64(16+len(s)))
		}
		for _, s := range m.Spec.DNSResp.Extra {
			n = addNonNegBytes(n, int64(16+len(s)))
		}
	}

	return n
}
