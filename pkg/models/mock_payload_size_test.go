package models

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
)

func TestEstimateMockPayloadBytes_AllProtocolsAndNilSafety(t *testing.T) {
	require.Equal(t, int64(0), EstimateMockPayloadBytes(nil))
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(&Mock{}), int64(0))

	// Nil typed pointers inside Mongo/PostgresV3 interfaces must not panic.
	nilPointers := &Mock{
		Spec: MockSpec{
			PostgresV3: &PostgresV3Spec{},
			MongoRequests: []MongoRequest{
				{Message: (*MongoOpMessage)(nil)},
				{Message: (*MongoOpReply)(nil)},
				{Message: (*MongoOpQuery)(nil)},
				{Message: (*MongoOpInsert)(nil)},
				{Message: (*MongoOpUpdate)(nil)},
				{Message: (*MongoOpDelete)(nil)},
				{Message: (*MongoOpGetMore)(nil)},
				{Message: (*MongoOpKillCursors)(nil)},
				{Message: (*MongoOpCompressed)(nil)},
				{Message: (*MongoOpUnknown)(nil)},
			},
		},
	}
	require.Greater(t, EstimateMockPayloadBytes(nilPointers), int64(0))

	// HTTP req/resp + headers + metadata
	httpMock := &Mock{
		Name: "http-1",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{"m": strings.Repeat("A", 64*1024)},
			HTTPReq:  &HTTPReq{URL: "http://svc/x", Body: strings.Repeat("B", 32*1024), Header: map[string]string{"H": strings.Repeat("C", 32*1024)}},
			HTTPResp: &HTTPResp{Body: strings.Repeat("D", 32*1024), Header: map[string]string{"R": strings.Repeat("E", 32*1024)}},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(httpMock), int64(192*1024))

	// HTTP2 req/resp + headers/trailers
	h2Mock := &Mock{
		Kind: HTTP2,
		Spec: MockSpec{
			HTTP2Req:  &HTTP2Req{URL: "/h2", Body: strings.Repeat("1", 64*1024), Headers: map[string]string{"x": strings.Repeat("2", 16*1024)}},
			HTTP2Resp: &HTTP2Resp{Body: strings.Repeat("3", 64*1024), Trailers: map[string]string{"t": strings.Repeat("4", 16*1024)}},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(h2Mock), int64(160*1024))

	// gRPC req/resp + trailers + streaming additional messages
	grpcMock := &Mock{
		Kind: GRPC_EXPORT,
		Spec: MockSpec{
			GRPCReq: &GrpcReq{
				Headers:            GrpcHeaders{OrdinaryHeaders: map[string]string{"k": strings.Repeat("g", 16*1024)}},
				AdditionalMessages: []GrpcLengthPrefixedMessage{{DecodedData: strings.Repeat("q", 32*1024)}},
			},
			GRPCResp: &GrpcResp{
				Trailers:           GrpcHeaders{OrdinaryHeaders: map[string]string{"tr": strings.Repeat("t", 16*1024)}},
				AdditionalMessages: []GrpcLengthPrefixedMessage{{DecodedData: strings.Repeat("r", 64*1024)}},
			},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(grpcMock), int64(128*1024))

	// Mongo: BOTH MongoRequests (e.g. insertMany) AND MongoResponses
	mongoReqBig := &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoRequests: []MongoRequest{
				{Message: &MongoOpMessage{Sections: []string{strings.Repeat("I", 256*1024)}}},
			},
			MongoResponses: []MongoResponse{
				{Message: &MongoOpMessage{Sections: []string{`{"ok":1}`}}},
			},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(mongoReqBig), int64(256*1024))

	mongoRespBig := &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoResponses: []MongoResponse{
				{Message: &MongoOpReply{Documents: []string{strings.Repeat("R", 128*1024)}}},
			},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(mongoRespBig), int64(128*1024))

	// MySQL, PostgresV2, PostgresV3, Generic, DNS
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(&Mock{
		Kind: MySQL,
		Spec: MockSpec{
			MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Meta: map[string]string{"q": strings.Repeat("S", 32*1024)}}}},
			MySQLResponses: []mysql.Response{{Payload: strings.Repeat("M", 64*1024)}},
		},
	}), int64(96*1024))

	require.GreaterOrEqual(t, EstimateMockPayloadBytes(&Mock{
		Kind: PostgresV2,
		Spec: MockSpec{
			PostgresResponsesV2: []postgres.Response{{Payload: strings.Repeat("P", 128*1024)}},
		},
	}), int64(128*1024))

	require.GreaterOrEqual(t, EstimateMockPayloadBytes(&Mock{
		Kind: PostgresV3,
		Spec: MockSpec{
			PostgresV3: &PostgresV3Spec{
				Type: PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{
					SQLNormalized: "SELECT 1",
					Response: &PostgresV3Response{
						Rows: []PostgresV3Cells{{{Value: strings.Repeat("V", 64*1024)}}},
					},
				},
			},
		},
	}), int64(64*1024))

	require.GreaterOrEqual(t, EstimateMockPayloadBytes(&Mock{
		Kind: GENERIC,
		Spec: MockSpec{
			GenericRequests:  []Payload{{Message: []OutputBinary{{Data: strings.Repeat("K", 32*1024)}}}},
			GenericResponses: []Payload{{Message: []OutputBinary{{Data: strings.Repeat("G", 64*1024)}}}},
		},
	}), int64(96*1024))

	require.GreaterOrEqual(t, EstimateMockPayloadBytes(&Mock{
		Kind: DNS,
		Spec: MockSpec{
			DNSReq:  &DNSReq{Name: "svc.internal."},
			DNSResp: &DNSResp{Answers: []string{strings.Repeat("D", 16*1024)}},
		},
	}), int64(16*1024))
}

// TestEstimateMockPayloadBytes_RealMySQLRowsAndPostgresV3ComplexValues verifies
// that MySQL PacketBundle.Message result-set rows (TextResultSet &
// BinaryProtocolResultSet) and prepared parameters, as well as PostgresV3
// BindValues, Literals, JSONB maps, ARRAY slices, raw OID cells, and CopyOut
// chunks are counted by their real in-memory payload size rather than relying
// on hand-filled legacy Payload strings.
func TestEstimateMockPayloadBytes_RealMySQLRowsAndPostgresV3ComplexValues(t *testing.T) {
	// Real MySQL TextResultSet (Payload="" as produced by the MySQL recorder;
	// all row bytes live in PacketBundle.Message.(*mysql.TextResultSet).Rows).
	mysqlTextRows := make([]*mysql.TextRow, 32)
	for i := range mysqlTextRows {
		mysqlTextRows[i] = &mysql.TextRow{
			Values: []mysql.ColumnEntry{
				{Name: "id", Value: int64(i + 1)},
				{Name: "payload", Value: strings.Repeat("r", 4*1024)},
			},
		}
	}
	mysqlTextMock := &Mock{
		Kind: MySQL,
		Spec: MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "SELECT id, payload FROM items WHERE tag = '" + strings.Repeat("q", 8*1024) + "'"},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{
						ColumnCount: 2,
						Columns: []*mysql.ColumnDefinition41{
							{Table: "items", Name: "id"},
							{Table: "items", Name: "payload"},
						},
						Rows: mysqlTextRows,
					},
				},
			}},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(mysqlTextMock), int64(32*4*1024+8*1024),
		"MySQL TextResultSet.Rows and QueryPacket.Query must be counted even when legacy Payload is empty")

	// Real MySQL BinaryProtocolResultSet + StmtExecutePacket parameters.
	mysqlBinRows := make([]*mysql.BinaryRow, 16)
	for i := range mysqlBinRows {
		mysqlBinRows[i] = &mysql.BinaryRow{
			Values: []mysql.ColumnEntry{
				{Name: "blob", Value: []byte(strings.Repeat("b", 4*1024))},
			},
		}
	}
	mysqlBinMock := &Mock{
		Kind: MySQL,
		Spec: MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.StmtExecutePacket{
						Parameters: []mysql.Parameter{
							{Name: "p1", Value: strings.Repeat("p", 16*1024)},
						},
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.BinaryProtocolResultSet{
						ColumnCount: 1,
						Rows:        mysqlBinRows,
					},
				},
			}},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(mysqlBinMock), int64(16*4*1024+16*1024),
		"MySQL BinaryProtocolResultSet.Rows and StmtExecutePacket.Parameters must be counted")

	// Real PostgresV3 BindValues, Literals, JSONB (map[string]any), ARRAY ([]any),
	// PostgresV3CellRaw, and CopyOut chunks.
	bigJSONB := map[string]any{
		"doc": strings.Repeat("j", 32*1024),
		"nested": map[string]any{
			"items": []any{strings.Repeat("a", 16*1024), strings.Repeat("b", 16*1024)},
		},
	}
	bigArray := []any{strings.Repeat("x", 16*1024), []byte(strings.Repeat("y", 16*1024))}
	pg3Mock := &Mock{
		Kind: PostgresV3,
		Spec: MockSpec{
			PostgresV3: &PostgresV3Spec{
				Type: PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{
					SQLNormalized: "INSERT INTO events (meta, tags, raw) VALUES ($1, $2, $3) RETURNING meta",
					BindValues: PostgresV3Cells{
						{Value: bigJSONB},
						{Value: bigArray},
						{Value: PostgresV3CellRaw{Bytes: []byte(strings.Repeat("z", 16*1024))}},
					},
					Literals: PostgresV3Cells{
						{Value: strings.Repeat("L", 16*1024)},
					},
					Response: &PostgresV3Response{
						Rows: []PostgresV3Cells{
							{{Value: map[string]any{"echo": strings.Repeat("e", 32*1024)}}},
						},
						CopyOut: &PostgresV3CopyOutPayload{
							Data: [][]byte{[]byte(strings.Repeat("c", 32*1024))},
						},
					},
				},
			},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(pg3Mock), int64((64+32+16+16+32+32)*1024),
		"PostgresV3 BindValues, Literals, JSONB maps, ARRAY slices, CellRaw, and CopyOut must all be counted")

	// Value-type Mongo messages (not just pointer types) must also be counted.
	valMongo := &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoResponses: []MongoResponse{
				{Message: MongoOpMessage{Sections: []string{strings.Repeat("M", 24*1024)}}},
				{Message: MongoOpReply{Documents: []string{strings.Repeat("R", 16*1024)}}},
				{Message: MongoOpUnknown{Data: []byte(strings.Repeat("U", 12*1024))}},
			},
		},
	}
	require.GreaterOrEqual(t, EstimateMockPayloadBytes(valMongo), int64(52*1024),
		"value-type Mongo messages must be counted accurately")
}

// TestEstimateMockPayloadBytes_NoDoubleCountingMySQLPostgresV2MongoCompressed
// verifies that realistic MySQL (COM_QUERY + TextResultSet with Header
// PayloadLength and Payload), PostgresV2 (Payload + Packets Header
// PayloadLength), and MongoOpCompressed (CompressedData + UncompressedSize)
// mocks are not inflated 2x-3x by summing redundant representations.
func TestEstimateMockPayloadBytes_NoDoubleCountingMySQLPostgresV2MongoCompressed(t *testing.T) {
	const sz = 64 * 1024

	// Realistic MySQL COM_QUERY request + TextResultSet response where Header
	// PayloadLength, legacy Payload, and decoded Message all represent the
	// same ~64 KiB payload.
	queryStr := "SELECT * FROM items WHERE blob = '" + strings.Repeat("q", sz) + "'"
	rowVal := strings.Repeat("r", sz)
	mysqlMock := &Mock{
		Kind: MySQL,
		Spec: MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: uint32(len(queryStr) + 1)},
						Type:   "COM_QUERY",
					},
					Message: &mysql.QueryPacket{Query: queryStr},
				},
			}},
			MySQLResponses: []mysql.Response{{
				Payload: rowVal,
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: uint32(len(rowVal))},
						Type:   "TextResultSet",
					},
					Message: &mysql.TextResultSet{
						ColumnCount: 1,
						Columns:     []*mysql.ColumnDefinition41{{Table: "items", Name: "blob"}},
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{{Name: "blob", Value: rowVal}},
						}},
					},
				},
			}},
		},
	}
	mysqlEst := EstimateMockPayloadBytes(mysqlMock)
	require.GreaterOrEqual(t, mysqlEst, int64(2*sz), "MySQL request + response payload must be counted")
	require.Less(t, mysqlEst, int64(2*sz+16*1024),
		"MySQL Header.PayloadLength, Payload, and Message must not be double/triple-counted (got %d)", mysqlEst)

	// Realistic PostgresV2 response with both legacy Payload and packet
	// Header.PayloadLength populated for the same ~64 KiB response.
	pgPayload := strings.Repeat("p", sz)
	pg2Mock := &Mock{
		Kind: PostgresV2,
		Spec: MockSpec{
			PostgresResponsesV2: []postgres.Response{{
				Payload: pgPayload,
				PacketBundle: postgres.PacketBundle{
					Packets: []postgres.Packet{
						{Header: &postgres.PacketInfo{Header: &postgres.Header{PayloadLength: uint32(sz / 2)}}},
						{Header: &postgres.PacketInfo{Header: &postgres.Header{PayloadLength: uint32(sz / 2)}}},
					},
				},
			}},
		},
	}
	pg2Est := EstimateMockPayloadBytes(pg2Mock)
	require.GreaterOrEqual(t, pg2Est, int64(sz), "PostgresV2 response payload must be counted")
	require.Less(t, pg2Est, int64(sz+8*1024),
		"PostgresV2 Payload and Packet Header.PayloadLength must not be double-counted (got %d)", pg2Est)

	// MongoOpCompressed (both pointer and value): only CompressedData resides
	// in RAM; UncompressedSize is a 4-byte integer field and must not be charged.
	compBytes := make([]byte, 8*1024)
	mongoPtr := &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoResponses: []MongoResponse{{
				Message: &MongoOpCompressed{
					UncompressedSize: 256 * 1024,
					CompressedData:   compBytes,
				},
			}},
		},
	}
	mongoVal := &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoResponses: []MongoResponse{{
				Message: MongoOpCompressed{
					UncompressedSize: 256 * 1024,
					CompressedData:   compBytes,
				},
			}},
		},
	}
	for _, tc := range []struct {
		name string
		m    *Mock
	}{{"ptr", mongoPtr}, {"val", mongoVal}} {
		est := EstimateMockPayloadBytes(tc.m)
		require.GreaterOrEqual(t, est, int64(len(compBytes)), "%s: CompressedData must be counted", tc.name)
		require.Less(t, est, int64(len(compBytes)+4*1024),
			"%s: MongoOpCompressed must not charge UncompressedSize (got %d)", tc.name, est)
	}
}

func TestEstimateMockPayloadBytes_PostgresV3ScalarCellSizing(t *testing.T) {
	// 1,000 rows x 4 scalar cells (int64, int32, float64, bool) = 4,000 cells.
	// Each cell charges 16 B (PostgresV3Cell interface header) + 8 B (scalar) = 24 B,
	// avoiding the 48 B/cell over-count from the generic fallback.
	rows := make([]PostgresV3Cells, 1000)
	for i := range rows {
		rows[i] = PostgresV3Cells{
			{Value: int64(i)},
			{Value: int32(i)},
			{Value: float64(i) * 1.5},
			{Value: i%2 == 0},
		}
	}
	m := &Mock{
		Kind: PostgresV3,
		Spec: MockSpec{
			PostgresV3: &PostgresV3Spec{
				Type: PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{
					SQLNormalized: "SELECT a, b, c, d FROM nums",
					Response:      &PostgresV3Response{Rows: rows},
				},
			},
		},
	}
	est := EstimateMockPayloadBytes(m)
	// 4,000 * 24 B = 96,000 B + 1,000 * 24 B row headers = 120,000 B + ~350 B overhead.
	// Old 48 B/cell estimate would be ~216,350 B.
	require.GreaterOrEqual(t, est, int64(115_000), "scalar PostgresV3 cells must still be counted")
	require.Less(t, est, int64(130_000), "scalar PostgresV3 cells must charge ~24 B/cell, not 48 B/cell (got %d)", est)
}
