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
