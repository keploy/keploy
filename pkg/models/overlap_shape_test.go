package models

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

type stubOverlapPayloadSource struct{}

func (stubOverlapPayloadSource) LoadPayload(context.Context, PayloadAt) (*Mock, error) {
	return nil, nil
}
func (stubOverlapPayloadSource) SetPayloadMutator(PayloadMutator) {}
func (stubOverlapPayloadSource) PayloadMutator() PayloadMutator   { return nil }

// TestOverlapKeys_FullAndSlimIdentical verifies that full mocks and slim
// on-disk entries produce the exact same 24-byte overlap keys and read-only
// class across protocols; pgx binary UUID (OID 2950) and 8-byte binary
// timestamptz (OID 1184) plus MySQL temporal parameter types normalize in
// shapeHash while keeping distinct exactHash; and 16-byte arbitrary values or
// keys like "shop-item-q000001q" are NEVER normalized as app-made.
func TestOverlapKeys_FullAndSlimIdentical(t *testing.T) {
	t1 := time.Date(2026, 12, 25, 10, 0, 1, 0, time.UTC)
	t2 := time.Date(2026, 12, 25, 10, 0, 2, 0, time.UTC)

	t.Run("pgx_binary_uuid_and_8byte_timestamptz_same_shape_distinct_exact", func(t *testing.T) {
		mk1 := &Mock{
			Kind: PostgresV3,
			Name: "pg-bin-1",
			Spec: MockSpec{
				ReqTimestampMock: t1,
				PostgresV3: &PostgresV3Spec{
					Type: PostgresV3TypeQuery,
					Query: &PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO audit(id, created_at, kind) VALUES ($1, $2, $3)",
						ParamOIDs:     []uint32{2950, 1184, 25},
						BindFormats:   []int{1, 1, 0},
						BindValues: PostgresV3Cells{
							{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}}},
							{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{0, 2, 232, 119, 140, 10, 20, 30}}},
							{Value: "click"},
						},
					},
				},
			},
		}
		mk2 := &Mock{
			Kind: PostgresV3,
			Name: "pg-bin-2",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				PostgresV3: &PostgresV3Spec{
					Type: PostgresV3TypeQuery,
					Query: &PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO audit(id, created_at, kind) VALUES ($1, $2, $3)",
						ParamOIDs:     []uint32{2950, 1184, 25},
						BindFormats:   []int{1, 1, 0},
						BindValues: PostgresV3Cells{
							{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}}},
							{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{0, 2, 232, 119, 141, 99, 88, 77}}},
							{Value: "click"},
						},
					},
				},
			},
		}
		mkOther := &Mock{
			Kind: PostgresV3,
			Name: "pg-bin-other",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				PostgresV3: &PostgresV3Spec{
					Type: PostgresV3TypeQuery,
					Query: &PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO audit(id, created_at, kind) VALUES ($1, $2, $3)",
						ParamOIDs:     []uint32{2950, 1184, 25},
						BindFormats:   []int{1, 1, 0},
						BindValues: PostgresV3Cells{
							{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}}},
							{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{0, 2, 232, 119, 141, 99, 88, 77}}},
							{Value: "refund"},
						},
					},
				},
			},
		}

		sh1, ex1, read1, ok1 := mk1.OverlapKeys()
		sh2, ex2, read2, ok2 := mk2.OverlapKeys()
		shOther, _, _, okOther := mkOther.OverlapKeys()
		if !ok1 || !ok2 || !okOther {
			t.Fatalf("expected ok=true, got %v %v %v", ok1, ok2, okOther)
		}
		if sh1 != sh2 || read1 || read2 {
			t.Fatalf("pgx binary uuid+timestamptz shape keys differ: %x vs %x (read %v,%v)", sh1, sh2, read1, read2)
		}
		if ex1 == ex2 {
			t.Fatalf("distinct pgx binary uuid+timestamptz calls must have distinct exactHash: %x", ex1)
		}
		if sh1 == shOther {
			t.Fatalf("distinct business value click vs refund collided in shapeHash: %x", sh1)
		}

		mk1.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: mk1.Name}, true)
		mk2.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: mk2.Name}, true)
		if mk1.Spec.PostgresV3 != nil || !mk1.PayloadOnDisk() {
			t.Fatal("slim mock retained PostgresV3 payload in memory")
		}
		ssh1, sex1, sRead1, sOk1 := mk1.OverlapKeys()
		ssh2, sex2, sRead2, sOk2 := mk2.OverlapKeys()
		if !sOk1 || !sOk2 || ssh1 != sh1 || sex1 != ex1 || ssh2 != sh2 || sex2 != ex2 || sRead1 != read1 || sRead2 != read2 {
			t.Fatalf("slim keys != full keys: slim1=(%x,%x,%v,%v) full1=(%x,%x,%v,%v)", ssh1, sex1, sRead1, sOk1, sh1, ex1, read1, ok1)
		}
	})

	t.Run("never_normalizes_16_bytes_or_word_shape_like_shop_item_keys", func(t *testing.T) {
		mkWord1 := &Mock{
			Kind: HTTP,
			Name: "w1",
			Spec: MockSpec{
				ReqTimestampMock: t1,
				HTTPReq:          &HTTPReq{Method: Method("GET"), URL: "http://shop.local/items/shop-item-q000001q"},
			},
		}
		mkWord2 := &Mock{
			Kind: HTTP,
			Name: "w2",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				HTTPReq:          &HTTPReq{Method: Method("GET"), URL: "http://shop.local/items/shop-item-q000002q"},
			},
		}
		wsh1, wex1, _, wok1 := mkWord1.OverlapKeys()
		wsh2, wex2, _, wok2 := mkWord2.OverlapKeys()
		if !wok1 || !wok2 || wsh1 == wsh2 || wex1 == wex2 {
			t.Fatalf("shop-item-q000001q and shop-item-q000002q must NOT share shape or exact key: (%x,%x) vs (%x,%x)", wsh1, wex1, wsh2, wex2)
		}

		// 16-byte raw PG bind param with OID 25 (TEXT, NOT OID 2950 UUID) must stay literal.
		mk16a := &Mock{
			Kind: PostgresV3,
			Name: "b16a",
			Spec: MockSpec{
				ReqTimestampMock: t1,
				PostgresV3: &PostgresV3Spec{
					Type: PostgresV3TypeQuery,
					Query: &PostgresV3QuerySpec{
						SQLNormalized: "SELECT * FROM items WHERE sku = $1",
						ParamOIDs:     []uint32{25},
						BindFormats:   []int{1},
						BindValues:    PostgresV3Cells{{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte("shop-item-000001")}}},
					},
				},
			},
		}
		mk16b := &Mock{
			Kind: PostgresV3,
			Name: "b16b",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				PostgresV3: &PostgresV3Spec{
					Type: PostgresV3TypeQuery,
					Query: &PostgresV3QuerySpec{
						SQLNormalized: "SELECT * FROM items WHERE sku = $1",
						ParamOIDs:     []uint32{25},
						BindFormats:   []int{1},
						BindValues:    PostgresV3Cells{{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte("shop-item-000002")}}},
					},
				},
			},
		}
		bsh1, bex1, _, bok1 := mk16a.OverlapKeys()
		bsh2, bex2, _, bok2 := mk16b.OverlapKeys()
		if !bok1 || !bok2 || bsh1 == bsh2 || bex1 == bex2 {
			t.Fatalf("16-byte non-UUID text params must NOT share shape or exact key: (%x,%x) vs (%x,%x)", bsh1, bex1, bsh2, bex2)
		}
	})

	t.Run("mysql_prepared_statement_temporal_types_and_yaml_map", func(t *testing.T) {
		mkTyped := &Mock{
			Kind: MySQL,
			Name: "my-1",
			Spec: MockSpec{
				ReqTimestampMock: t1,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
						Meta:   map[string]string{"query": "INSERT INTO ev(ts, note) VALUES (?, ?)"},
						Message: &mysql.StmtExecutePacket{
							StatementID: 1,
							Parameters: []mysql.Parameter{
								{Type: 7, Value: []byte{7, 234, 7, 12, 25, 10, 0, 1}},
								{Type: 254, Value: "same"},
							},
						},
					},
				}},
			},
		}
		mkYAMLMap := &Mock{
			Kind: MySQL,
			Name: "my-2",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
						Meta:   map[string]string{"query": "INSERT INTO ev(ts, note) VALUES (?, ?)"},
						Message: map[string]any{
							"statement_id": 42,
							"parameters": []any{
								map[string]any{"type": 12, "value": "2026-12-25 10:00:09"},
								map[string]any{"type": 254, "value": "same"},
							},
						},
					},
				}},
			},
		}
		sh1, ex1, _, ok1 := mkTyped.OverlapKeys()
		sh2, ex2, _, ok2 := mkYAMLMap.OverlapKeys()
		if !ok1 || !ok2 || sh1 != sh2 {
			t.Fatalf("MySQL typed vs YAML-map temporal params shape differ: (%x,%v) vs (%x,%v)", sh1, ok1, sh2, ok2)
		}
		if ex1 == ex2 {
			t.Fatalf("distinct MySQL temporal values must have distinct exactHash: %x", ex1)
		}
		mkTyped.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: mkTyped.Name}, true)
		if len(mkTyped.Spec.MySQLRequests) != 0 {
			t.Fatal("slim MySQL mock retained requests in memory")
		}
		ssh1, sex1, _, sok1 := mkTyped.OverlapKeys()
		if !sok1 || ssh1 != sh1 || sex1 != ex1 {
			t.Fatalf("slim MySQL keys (%x,%x) != full (%x,%x)", ssh1, sex1, sh1, ex1)
		}
	})

	t.Run("http_get_is_read_and_non_overlap_skips_key", func(t *testing.T) {
		mk := &Mock{
			Kind: HTTP,
			Name: "http-get-1",
			Spec: MockSpec{
				ReqTimestampMock: t1,
				HTTPReq:          &HTTPReq{Method: Method("GET"), URL: "http://svc.local/config"},
			},
		}
		fullShape, fullExact, fullRead, fullOK := mk.OverlapKeys()
		if !fullOK || !fullRead {
			t.Fatalf("HTTP GET OverlapKeys = (%x,%x,isRead=%v,ok=%v), want ok=true isRead=true", fullShape, fullExact, fullRead, fullOK)
		}
		mkSkip := mk.DeepCopy()
		mkSkip.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: mkSkip.Name}, false)
		if _, _, _, ok := mkSkip.OverlapKeys(); ok {
			t.Fatal("non-overlap slim mock should not compute overlap keys")
		}
		mk.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: mk.Name}, true)
		slimShape, slimExact, slimRead, slimOK := mk.OverlapKeys()
		if !slimOK || slimShape != fullShape || slimExact != fullExact || slimRead != fullRead {
			t.Fatalf("HTTP GET slim=(%x,%x,%v,%v) != full=(%x,%x,%v,%v)", slimShape, slimExact, slimRead, slimOK, fullShape, fullExact, fullRead, fullOK)
		}
	})

	t.Run("mongo_op_msg_strips_lsid_and_cluster_time_preserving_filter", func(t *testing.T) {
		mk1 := &Mock{
			Kind: Mongo,
			Name: "mg-1",
			Spec: MockSpec{
				ReqTimestampMock: t1,
				MongoRequests: []MongoRequest{{
					Header: &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app","lsid":{"id":{"$binary":{"base64":"AAAAAAAAAAAAAAAAAAAAAA==","subType":"04"}}},"$clusterTime":{"clusterTime":{"$timestamp":{"t":100,"i":1}}},"readConcern":{"afterClusterTime":{"$timestamp":{"t":100,"i":1}}}} }`},
					},
				}},
			},
		}
		mk2 := &Mock{
			Kind: Mongo,
			Name: "mg-2",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				MongoRequests: []MongoRequest{{
					Header: &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app","lsid":{"id":{"$binary":{"base64":"BBBBBBBBBBBBBBBBBBBBBB==","subType":"04"}}},"$clusterTime":{"clusterTime":{"$timestamp":{"t":200,"i":9}}},"$readPreference":{"mode":"primary"}} }`},
					},
				}},
			},
		}
		mkDiffFilter := &Mock{
			Kind: Mongo,
			Name: "mg-3",
			Spec: MockSpec{
				ReqTimestampMock: t2,
				MongoRequests: []MongoRequest{{
					Header: &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"shop-item-q000001q"},"$db":"app","lsid":{"id":{"$binary":{"base64":"BBBBBBBBBBBBBBBBBBBBBB==","subType":"04"}}}} }`},
					},
				}},
			},
		}
		sh1, ex1, read1, ok1 := mk1.OverlapKeys()
		sh2, ex2, read2, ok2 := mk2.OverlapKeys()
		sh3, ex3, _, ok3 := mkDiffFilter.OverlapKeys()
		if !ok1 || !ok2 || !ok3 {
			t.Fatalf("expected ok=true, got %v %v %v", ok1, ok2, ok3)
		}
		if sh1 != sh2 || ex1 != ex2 || !read1 || !read2 {
			t.Fatalf("same Mongo find across different lsid/$clusterTime must share BOTH shapeHash and exactHash: (%x,%x,%v) vs (%x,%x,%v)", sh1, ex1, read1, sh2, ex2, read2)
		}
		if sh1 == sh3 || ex1 == ex3 {
			t.Fatalf("distinct Mongo filter values must NOT collide: (%x,%x) vs (%x,%x)", sh1, ex1, sh3, ex3)
		}
		mk1.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: mk1.Name}, true)
		ssh1, sex1, sread1, sok1 := mk1.OverlapKeys()
		if !sok1 || ssh1 != sh1 || sex1 != ex1 || sread1 != read1 {
			t.Fatalf("slim Mongo keys (%x,%x,%v,%v) != full (%x,%x,%v,%v)", ssh1, sex1, sread1, sok1, sh1, ex1, read1, ok1)
		}
	})
}

// TestOverlapKeys_TwoEqualRequestsFromTwoConnections_AllProtocols verifies
// across every protocol that two equal requests from two different connections
// land in ONE exact+shape group (stripping per-connection/driver envelope
// fields, wire frame lengths, sequence/correlation/session/statement IDs, and
// signing headers/params), while distinct semantic fields (e.g. Mongo $db)
// stay separate.
func TestOverlapKeys_TwoEqualRequestsFromTwoConnections_AllProtocols(t *testing.T) {
	t1 := time.Date(2026, 12, 25, 1, 0, 1, 0, time.UTC)
	t2 := time.Date(2026, 12, 25, 1, 0, 2, 0, time.UTC)

	makeKafkaBinFrame := func(corrID uint32, clientID string, payload string) string {
		var buf []byte
		bodyLen := 2 + 2 + 4 + 2 + len(clientID) + len(payload)
		buf = binary.BigEndian.AppendUint32(buf, uint32(bodyLen))
		buf = binary.BigEndian.AppendUint16(buf, 0) // Produce
		buf = binary.BigEndian.AppendUint16(buf, 7) // v7
		buf = binary.BigEndian.AppendUint32(buf, corrID)
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(clientID)))
		buf = append(buf, clientID...)
		buf = append(buf, payload...)
		return base64.StdEncoding.EncodeToString(buf)
	}

	rows := []struct {
		name      string
		conn1     *Mock
		conn2     *Mock
		wantExact bool
	}{
		{
			name: "http_volatile_headers_omitted",
			conn1: &Mock{
				Kind: HTTP,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					HTTPReq: &HTTPReq{
						Method: Method("POST"),
						URL:    "http://api.local/orders?b=2&a=1",
						Header: map[string]string{"Date": "Fri, 25 Dec 2026 01:00:01 GMT", "X-Request-Id": "req-1"},
						Body:   `{"sku":"widget"}`,
					},
				},
			},
			conn2: &Mock{
				Kind: HTTP,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					HTTPReq: &HTTPReq{
						Method: Method("POST"),
						URL:    "http://api.local/orders?a=1&b=2",
						Header: map[string]string{"Date": "Fri, 25 Dec 2026 01:00:02 GMT", "X-Request-Id": "req-2"},
						Body:   `{"sku":"widget"}`,
					},
				},
			},
			wantExact: true,
		},
		{
			name: "sqs_signature_and_date_headers_and_form_omitted",
			conn1: &Mock{
				Kind: HTTP,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					HTTPReq: &HTTPReq{
						Method: Method("POST"),
						URL:    "https://sqs.us-east-1.amazonaws.com/123456/orders?X-Amz-Date=20261225T010001Z&X-Amz-Signature=sig111",
						Header: map[string]string{
							"Content-Type":  "application/x-www-form-urlencoded",
							"X-Amz-Date":    "20261225T010001Z",
							"Authorization": "AWS4-HMAC-SHA256 Signature=aaa",
						},
						Body: "Action=SendMessage&MessageBody=hello&Timestamp=2026-12-25T01%3A00%3A01Z&Signature=s1",
					},
				},
			},
			conn2: &Mock{
				Kind: HTTP,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					HTTPReq: &HTTPReq{
						Method: Method("POST"),
						URL:    "https://sqs.us-east-1.amazonaws.com/123456/orders?X-Amz-Date=20261225T010009Z&X-Amz-Signature=sig999",
						Header: map[string]string{
							"Content-Type":  "application/x-www-form-urlencoded",
							"X-Amz-Date":    "20261225T010009Z",
							"Authorization": "AWS4-HMAC-SHA256 Signature=bbb",
						},
						Body: "MessageBody=hello&Action=SendMessage&Timestamp=2026-12-25T01%3A00%3A09Z&Signature=s2",
					},
				},
			},
			wantExact: true,
		},
		{
			name: "http2_two_connections",
			conn1: &Mock{
				Kind: HTTP2,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					HTTP2Req: &HTTP2Req{
						Method:    Method("GET"),
						Authority: "svc.local",
						URL:       "/items?b=2&a=1",
						Headers:   map[string]string{"x-trace-id": "t1"},
					},
				},
			},
			conn2: &Mock{
				Kind: HTTP2,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					HTTP2Req: &HTTP2Req{
						Method:    Method("GET"),
						Authority: "svc.local",
						URL:       "/items?a=1&b=2",
						Headers:   map[string]string{"x-trace-id": "t2"},
					},
				},
			},
			wantExact: true,
		},
		{
			name: "grpc_metadata_omitted",
			conn1: &Mock{
				Kind: GRPC_EXPORT,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					GRPCReq: &GrpcReq{
						Headers: GrpcHeaders{
							PseudoHeaders:   map[string]string{":path": "/orders.OrderService/GetOrder"},
							OrdinaryHeaders: map[string]string{"x-request-id": "r1", "grpc-timeout": "5S"},
						},
						Body: GrpcLengthPrefixedMessage{DecodedData: `{"id":"42"}`},
					},
				},
			},
			conn2: &Mock{
				Kind: GRPC_EXPORT,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					GRPCReq: &GrpcReq{
						Headers: GrpcHeaders{
							PseudoHeaders:   map[string]string{":path": "/orders.OrderService/GetOrder"},
							OrdinaryHeaders: map[string]string{"x-request-id": "r2", "grpc-timeout": "10S"},
						},
						Body: GrpcLengthPrefixedMessage{DecodedData: `{"id":"42"}`},
					},
				},
			},
			wantExact: true,
		},
		{
			name: "postgres_v3_two_connections",
			conn1: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					PostgresV3: &PostgresV3Spec{
						Type: PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{
							SQLNormalized: "SELECT val FROM cfg WHERE k = $1",
							ParamOIDs:     []uint32{25},
							BindValues:    PostgresV3Cells{{Value: "tick"}},
							InvocationID:  "conn-1:1",
						},
					},
				},
			},
			conn2: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					PostgresV3: &PostgresV3Spec{
						Type: PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{
							SQLNormalized: "SELECT val FROM cfg WHERE k = $1",
							ParamOIDs:     []uint32{25},
							BindValues:    PostgresV3Cells{{Value: "tick"}},
							InvocationID:  "conn-2:9",
						},
					},
				},
			},
			wantExact: true,
		},
		{
			name: "mysql_statement_id_omitted",
			conn1: &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
							Meta:   map[string]string{"query": "SELECT val FROM cfg WHERE k = ?"},
							Message: &mysql.StmtExecutePacket{
								StatementID: 1,
								Parameters:  []mysql.Parameter{{Type: 254, Value: "tick"}},
							},
						},
					}},
				},
			},
			conn2: &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
							Meta:   map[string]string{"query": "SELECT val FROM cfg WHERE k = ?"},
							Message: &mysql.StmtExecutePacket{
								StatementID: 77,
								Parameters:  []mysql.Parameter{{Type: 254, Value: "tick"}},
							},
						},
					}},
				},
			},
			wantExact: true,
		},
		{
			name: "mongo_lsid_clusterTime_txnNumber_omitted_db_kept",
			conn1: &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					MongoRequests: []MongoRequest{{
						Header: &MongoHeader{Opcode: 2013},
						Message: &MongoOpMessage{
							Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app","lsid":{"id":{"$binary":{"base64":"AAAAAAAAAAAAAAAAAAAAAA==","subType":"04"}}},"$clusterTime":{"clusterTime":{"$timestamp":{"t":1,"i":1}}},"txnNumber":1,"maxTimeMS":1000} }`},
						},
					}},
				},
			},
			conn2: &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					MongoRequests: []MongoRequest{{
						Header: &MongoHeader{Opcode: 2013},
						Message: &MongoOpMessage{
							Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app","lsid":{"id":{"$binary":{"base64":"ZZZZZZZZZZZZZZZZZZZZZZ==","subType":"04"}}},"$clusterTime":{"clusterTime":{"$timestamp":{"t":9,"i":9}}},"txnNumber":8,"maxTimeMS":5000} }`},
						},
					}},
				},
			},
			wantExact: true,
		},
		{
			name: "kafka_json_client_id_and_correlation_id_omitted",
			conn1: &Mock{
				Kind: KAFKA,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Data: `{"header":{"apiKey":0,"apiVersion":7,"correlationId":1,"clientId":"producer-conn-1"},"body":{"topic":"events","value":"same"}}`}},
					}},
				},
			},
			conn2: &Mock{
				Kind: KAFKA,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Data: `{"header":{"apiKey":0,"apiVersion":7,"correlationId":99,"clientId":"producer-conn-2-longer"},"body":{"topic":"events","value":"same"}}`}},
					}},
				},
			},
			wantExact: true,
		},
		{
			name: "kafka_binary_frame_length_client_id_and_correlation_id_omitted",
			conn1: &Mock{
				Kind: KAFKA,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Type: "base64", Data: makeKafkaBinFrame(1, "c1", "topic-events-payload")}},
					}},
				},
			},
			conn2: &Mock{
				Kind: KAFKA,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Type: "base64", Data: makeKafkaBinFrame(42, "much-longer-client-id-conn2", "topic-events-payload")}},
					}},
				},
			},
			wantExact: true,
		},
		{
			name: "redis_resp_equal_get_two_connections",
			conn1: &Mock{
				Kind: REDIS,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Data: "*2\r\n$3\r\nGET\r\n$4\r\ntick\r\n"}},
					}},
				},
			},
			conn2: &Mock{
				Kind: REDIS,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Data: "*2\r\n$3\r\nGET\r\n$4\r\ntick\r\n"}},
					}},
				},
			},
			wantExact: true,
		},
		{
			name: "redis_resp_rpush_varying_wire_length_before_timestamp_same_shape",
			conn1: &Mock{
				Kind: REDIS,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Data: "*3\r\n$5\r\nRPUSH\r\n$5\r\nitems\r\n$20\r\n2026-12-25T10:00:00Z\r\n"}},
					}},
				},
			},
			conn2: &Mock{
				Kind: REDIS,
				Spec: MockSpec{
					ReqTimestampMock: t2,
					GenericRequests: []Payload{{
						Message: []OutputBinary{{Data: "*3\r\n$5\r\nRPUSH\r\n$5\r\nitems\r\n$27\r\n2026-12-25T10:00:01.123456Z\r\n"}},
					}},
				},
			},
			wantExact: false,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			sh1, ex1, _, ok1 := tc.conn1.OverlapKeys()
			sh2, ex2, _, ok2 := tc.conn2.OverlapKeys()
			if !ok1 || !ok2 {
				t.Fatalf("expected ok=true for both, got %v %v", ok1, ok2)
			}
			if sh1 != sh2 {
				t.Fatalf("shapeHash mismatch across two connections: %x vs %x", sh1, sh2)
			}
			if tc.wantExact && ex1 != ex2 {
				t.Fatalf("exactHash mismatch for equal request across two connections: %x vs %x", ex1, ex2)
			}
			if !tc.wantExact && ex1 == ex2 {
				t.Fatalf("distinct dynamic values should have distinct exactHash: %x", ex1)
			}
		})
	}

	// Verify Mongo $db stays significant (distinct $db must NOT merge).
	t.Run("mongo_distinct_db_stays_separate", func(t *testing.T) {
		mA := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{{
					Header:  &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app_a"} }`}},
				}},
			},
		}
		mB := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{{
					Header:  &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app_b"} }`}},
				}},
			},
		}
		shA, exA, _, okA := mA.OverlapKeys()
		shB, exB, _, okB := mB.OverlapKeys()
		if !okA || !okB || shA == shB || exA == exB {
			t.Fatalf("distinct Mongo $db collided: (%x,%x) vs (%x,%x)", shA, exA, shB, exB)
		}
	})

	// Verify Mongo document sequence ("{ SectionSingle identifier: documents, msgs: [...] }")
	// and BSON $oid / $date normalize in shapeHash while staying distinct in exactHash.
	t.Run("mongo_section_single_identifier_and_oid_same_shape_distinct_exact", func(t *testing.T) {
		m1 := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{{
					Header: &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{Sections: []string{
						`{ SectionSingle msg: {"insert":"items","ordered":true,"$db":"app","lsid":{"id":{"$binary":{"base64":"AAAAAAAAAAAAAAAAAAAAAA==","subType":"04"}}}} }`,
						`{ SectionSingle identifier: documents, msgs: [{"_id":{"$oid":"6588a0000000000000000001"},"created":{"$date":"2026-12-25T01:00:01Z"},"kind":"click"}] }`,
					}},
				}},
			},
		}
		m2 := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{{
					Header: &MongoHeader{Opcode: 2013},
					Message: &MongoOpMessage{Sections: []string{
						`{ SectionSingle msg: {"insert":"items","ordered":true,"$db":"app","lsid":{"id":{"$binary":{"base64":"BBBBBBBBBBBBBBBBBBBBBB==","subType":"04"}}}} }`,
						`{ SectionSingle identifier: documents, msgs: [{"_id":{"$oid":"6588a0000000000000000002"},"created":{"$date":"2026-12-25T01:00:09Z"},"kind":"click"}] }`,
					}},
				}},
			},
		}
		sh1, ex1, _, ok1 := m1.OverlapKeys()
		sh2, ex2, _, ok2 := m2.OverlapKeys()
		if !ok1 || !ok2 || sh1 != sh2 || ex1 == ex2 {
			t.Fatalf("Mongo SectionSingle identifier+$oid+$date: want same shape, distinct exact; got (%x,%x,%v) vs (%x,%x,%v)", sh1, ex1, ok1, sh2, ex2, ok2)
		}
	})
}

func TestOverlapKeys_EpochNearRecordingTime_ShapeNormalizedExactPreserved(t *testing.T) {
	t1 := time.Date(2026, 12, 25, 12, 0, 0, 20_000_000, time.UTC)
	t2 := time.Date(2026, 12, 25, 12, 0, 0, 80_000_000, time.UTC)

	t.Run("mysql_sql_epoch_ms_same_shape_distinct_exact", func(t *testing.T) {
		m1 := &Mock{
			Kind: MySQL,
			Spec: MockSpec{
				ReqTimestampMock: t1,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("SELECT COUNT(*) FROM seats WHERE show_id=7 AND hold_until < %d", t1.UnixMilli())},
					},
				}},
			},
		}
		m2 := &Mock{
			Kind: MySQL,
			Spec: MockSpec{
				ReqTimestampMock: t2,
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("SELECT COUNT(*) FROM seats WHERE show_id=7 AND hold_until < %d", t2.UnixMilli())},
					},
				}},
			},
		}
		sh1, ex1, _, ok1 := m1.OverlapKeys()
		sh2, ex2, _, ok2 := m2.OverlapKeys()
		if !ok1 || !ok2 || sh1 != sh2 || ex1 == ex2 {
			t.Fatalf("MySQL epoch-ms: want same shape, distinct exact; got (%x,%x,%v) vs (%x,%x,%v)", sh1, ex1, ok1, sh2, ex2, ok2)
		}
	})

	t.Run("http_json_epoch_s_ms_us_ns_float_same_shape_distinct_exact", func(t *testing.T) {
		mk := func(ts time.Time, body string) *Mock {
			return &Mock{
				Kind: HTTP,
				Spec: MockSpec{
					ReqTimestampMock: ts,
					HTTPReq: &HTTPReq{
						Method: "POST",
						URL:    "http://api.local/events",
						Header: map[string]string{"Host": "api.local"},
						Body:   body,
					},
				},
			}
		}
		cases := [][2]string{
			{fmt.Sprintf(`{"ts":%d}`, t1.Unix()), fmt.Sprintf(`{"ts":%d}`, t1.Add(5*time.Second).Unix())},
			{fmt.Sprintf(`{"ts":%d}`, t1.UnixMilli()), fmt.Sprintf(`{"ts":%d}`, t2.UnixMilli())},
			{fmt.Sprintf(`{"ts":%d}`, t1.UnixMicro()), fmt.Sprintf(`{"ts":%d}`, t2.UnixMicro())},
			{fmt.Sprintf(`{"ts":%d}`, t1.UnixNano()), fmt.Sprintf(`{"ts":%d}`, t2.UnixNano())},
			{fmt.Sprintf(`{"ts":%d.123456}`, t1.Unix()), fmt.Sprintf(`{"ts":%d.987654}`, t1.Add(2*time.Second).Unix())},
		}
		for i, pair := range cases {
			sh1, ex1, _, ok1 := mk(t1, pair[0]).OverlapKeys()
			sh2, ex2, _, ok2 := mk(t2, pair[1]).OverlapKeys()
			if !ok1 || !ok2 || sh1 != sh2 || ex1 == ex2 {
				t.Fatalf("case %d (%s vs %s): want same shape, distinct exact; got (%x,%x) vs (%x,%x)", i, pair[0], pair[1], sh1, ex1, sh2, ex2)
			}
		}
	})

	t.Run("mongo_json_number_epoch_ms_same_shape_distinct_exact", func(t *testing.T) {
		mk := func(ts time.Time) *Mock {
			return &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					ReqTimestampMock: ts,
					MongoRequests: []MongoRequest{{
						Header: &MongoHeader{Opcode: 2013},
						Message: &MongoOpMessage{Sections: []string{
							fmt.Sprintf(`{ SectionSingle msg: {"find":"seats","filter":{"show_id":7,"hold_until":{"$lt":%d}},"$db":"app"} }`, ts.UnixMilli()),
						}},
					}},
				},
			}
		}
		sh1, ex1, _, ok1 := mk(t1).OverlapKeys()
		sh2, ex2, _, ok2 := mk(t2).OverlapKeys()
		if !ok1 || !ok2 || sh1 != sh2 || ex1 == ex2 {
			t.Fatalf("Mongo epoch-ms json.Number: want same shape, distinct exact; got (%x,%x) vs (%x,%x)", sh1, ex1, sh2, ex2)
		}
	})

	t.Run("regular_ids_far_epochs_and_item_codes_stay_distinct", func(t *testing.T) {
		mk := func(body string) *Mock {
			return &Mock{
				Kind: HTTP,
				Spec: MockSpec{
					ReqTimestampMock: t1,
					HTTPReq: &HTTPReq{
						Method: "POST",
						URL:    "http://api.local/items",
						Header: map[string]string{"Host": "api.local"},
						Body:   body,
					},
				},
			}
		}
		pairs := [][2]string{
			{`{"show_id":7}`, `{"show_id":8}`},
			{`{"order_id":1000000001}`, `{"order_id":1000000002}`},
			{`{"ts":1700000000000}`, `{"ts":1700000000099}`}, // far from 2026-12-25
			{`{"code":"shop-item-q000001q"}`, `{"code":"shop-item-q000002q"}`},
		}
		for i, pair := range pairs {
			sh1, _, _, _ := mk(pair[0]).OverlapKeys()
			sh2, _, _, _ := mk(pair[1]).OverlapKeys()
			if sh1 == sh2 {
				t.Fatalf("pair %d (%s vs %s) unexpectedly collided in shapeHash", i, pair[0], pair[1])
			}
		}
	})

	t.Run("grpc_protoscope_guessed_message_uuid_and_timestamp", func(t *testing.T) {
		// Field 1 as plain UUID text vs a UUID whose bytes protoscope rendered
		// as a nested message (0x32 0x30 ... -> field 6 len 48) produce the
		// exact same shapeHash while keeping exactHash distinct.
		mkGRPC := func(ts time.Time, data string) *Mock {
			return &Mock{
				Kind: GRPC_EXPORT,
				Spec: MockSpec{
					ReqTimestampMock: ts,
					GRPCReq: &GrpcReq{
						Headers: GrpcHeaders{PseudoHeaders: map[string]string{":path": "/orders.OrderService/Create"}},
						Body:    GrpcLengthPrefixedMessage{DecodedData: data},
					},
				},
			}
		}
		// Standard text UUID vs protoscope-rendered nested message for the exact
		// ASCII UUID string "10000000-1000-4000-8000-000000000001" whose bytes
		// decode as valid protobuf fields (fixed64/fixed32/varint).
		asText := `1: {"00000000-0000-4000-8000-000000000001"}`
		asGuessedMsg := "1: {\n  6: 3256155514113896496i64\n  6: 3472328313357217840i64\n  5: 808464440i32\n  5: 808464432i32\n  6: 48\n  6: 48\n  6: 48\n  6: 49\n}"
		sh1, ex1, _, ok1 := mkGRPC(t1, asText).OverlapKeys()
		sh2, ex2, _, ok2 := mkGRPC(t2, asGuessedMsg).OverlapKeys()
		if !ok1 || !ok2 || sh1 != sh2 || ex1 == ex2 {
			t.Fatalf("gRPC protoscope text vs guessed nested msg: want same shape, distinct exact; got (%x,%x,%v) vs (%x,%x,%v)", sh1, ex1, ok1, sh2, ex2, ok2)
		}

		// google.protobuf.Timestamp (field 2 = nested {1: seconds, 2: nanos})
		// near recording time normalizes in shapeHash, stays distinct in exactHash.
		tsMsg1 := fmt.Sprintf("1: {\"order\"}\n2: {\n  1: %d\n  2: 123000000\n}\n", t1.Unix())
		tsMsg2 := fmt.Sprintf("1: {\"order\"}\n2: {\n  1: %d\n  2: 987000000\n}\n", t2.Unix())
		shT1, exT1, _, okT1 := mkGRPC(t1, tsMsg1).OverlapKeys()
		shT2, exT2, _, okT2 := mkGRPC(t2, tsMsg2).OverlapKeys()
		if !okT1 || !okT2 || shT1 != shT2 || exT1 == exT2 {
			t.Fatalf("gRPC google.protobuf.Timestamp: want same shape, distinct exact; got (%x,%x,%v) vs (%x,%x,%v)", shT1, exT1, okT1, shT2, exT2, okT2)
		}

		// Distinct plain string payloads stay distinct in shapeHash.
		shA, _, _, _ := mkGRPC(t1, `1: {"alpha"}`).OverlapKeys()
		shB, _, _, _ := mkGRPC(t1, `1: {"bravo"}`).OverlapKeys()
		if shA == shB {
			t.Fatalf("distinct gRPC strings collided in shapeHash: %x", shA)
		}
	})

	t.Run("overlap_keys_with_class_preserves_cursor_write_and_unknown_on_disk", func(t *testing.T) {
		rows := []struct {
			name     string
			mk       *Mock
			wantRead bool
			wantCls  OutsideCallClass
		}{
			{
				name: "mongo_getmore_cursor",
				mk: &Mock{
					Name: "m-getmore",
					Kind: Mongo,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						MongoRequests: []MongoRequest{{
							Header:  &MongoHeader{Opcode: 2013},
							Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"getMore":42,"collection":"orders","$db":"app"} }`}},
						}},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallCursor,
			},
			{
				name: "pg_fetch_cursor",
				mk: &Mock{
					Name: "m-fetch",
					Kind: PostgresV3,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						PostgresV3: &PostgresV3Spec{
							Type:  PostgresV3TypeQuery,
							Query: &PostgresV3QuerySpec{Class: "read", SQLNormalized: "FETCH 100 FROM c1"},
						},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallCursor,
			},
			{
				name: "pg_move_cursor",
				mk: &Mock{
					Name: "m-move",
					Kind: PostgresV3,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						PostgresV3: &PostgresV3Spec{
							Type:  PostgresV3TypeQuery,
							Query: &PostgresV3QuerySpec{Class: "read", SQLNormalized: "MOVE FORWARD 10 FROM c1"},
						},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallCursor,
			},
			{
				name: "pg_portal_suspended_multi_row_cursor",
				mk: &Mock{
					Name: "m-portal",
					Kind: PostgresV3,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						PostgresV3: &PostgresV3Spec{
							Type: PostgresV3TypeQuery,
							Query: &PostgresV3QuerySpec{
								Class:         "read",
								SQLNormalized: "SELECT id FROM big_table",
								Response: &PostgresV3Response{
									CommandComplete: "PORTAL_SUSPENDED",
									Rows:            []PostgresV3Cells{{{Value: "1"}}, {{Value: "2"}}},
								},
							},
						},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallCursor,
			},
			{
				name: "pg_portal_suspended_single_row_stays_read",
				mk: &Mock{
					Name: "m-portal-one-row",
					Kind: PostgresV3,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						PostgresV3: &PostgresV3Spec{
							Type: PostgresV3TypeQuery,
							Query: &PostgresV3QuerySpec{
								Class:         "read",
								SQLNormalized: "SELECT val FROM flags WHERE k = $1",
								Response: &PostgresV3Response{
									CommandComplete: "PORTAL_SUSPENDED",
									Rows:            []PostgresV3Cells{{{Value: "on"}}},
								},
							},
						},
					},
				},
				wantRead: true,
				wantCls:  OutsideCallRead,
			},
			{
				name: "pg_portal_suspended_insert_returning_stays_write",
				mk: &Mock{
					Name: "m-portal-insert-returning",
					Kind: PostgresV3,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						PostgresV3: &PostgresV3Spec{
							Type: PostgresV3TypeQuery,
							Query: &PostgresV3QuerySpec{
								Class:         "write",
								SQLNormalized: "INSERT INTO items(name) VALUES($1) RETURNING id",
								Response: &PostgresV3Response{
									CommandComplete: "PORTAL_SUSPENDED",
									Rows:            []PostgresV3Cells{{{Value: "1"}}, {{Value: "2"}}},
								},
							},
						},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallWrite,
			},
			{
				name: "pg_nextval_unknown",
				mk: &Mock{
					Name: "m-nextval",
					Kind: PostgresV3,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						PostgresV3: &PostgresV3Spec{
							Type:  PostgresV3TypeQuery,
							Query: &PostgresV3QuerySpec{Class: "app", SQLNormalized: "select nextval('hibernate_sequence')"},
						},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallUnknown,
			},
			{
				name: "http_post_poll_unknown",
				mk: &Mock{
					Name: "m-post-poll",
					Kind: HTTP,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						HTTPReq:          &HTTPReq{Method: Method("POST"), URL: "http://worker.local/jobs/status", Body: `{"job":"a"}`},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallUnknown,
			},
			{
				name: "redis_rpush_write",
				mk: &Mock{
					Name: "m-rpush",
					Kind: REDIS,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						GenericRequests:  []Payload{{Message: []OutputBinary{{Data: "*3\r\n$5\r\nRPUSH\r\n$5\r\nmarks\r\n$1\r\n0\r\n"}}}},
					},
				},
				wantRead: false,
				wantCls:  OutsideCallWrite,
			},
			{
				name: "redis_get_read",
				mk: &Mock{
					Name: "m-get",
					Kind: REDIS,
					Spec: MockSpec{
						ReqTimestampMock: t1,
						GenericRequests:  []Payload{{Message: []OutputBinary{{Data: "*2\r\n$3\r\nGET\r\n$5\r\nstock\r\n"}}}},
					},
				},
				wantRead: true,
				wantCls:  OutsideCallUnknown,
			},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				sh1, ex1, co1, rd1, cls1, ok1 := tc.mk.OverlapKeysWithClass()
				if !ok1 || rd1 != tc.wantRead || cls1 != tc.wantCls {
					t.Fatalf("in-memory OverlapKeysWithClass = (rd=%v cls=%v ok=%v), want (rd=%v cls=%v ok=true)", rd1, cls1, ok1, tc.wantRead, tc.wantCls)
				}
				slim := tc.mk.ShallowCopy()
				slim.LeavePayloadOnDiskForOverlap(stubOverlapPayloadSource{}, PayloadAt{Name: tc.mk.Name}, true)
				sh2, ex2, co2, rd2, cls2, ok2 := slim.OverlapKeysWithClass()
				if !ok2 || sh2 != sh1 || ex2 != ex1 || co2 != co1 || rd2 != rd1 || cls2 != cls1 {
					t.Fatalf("on-disk OverlapKeysWithClass = (%x,%x,%x,%v,%v,%v), want (%x,%x,%x,%v,%v,true)", sh2, ex2, co2, rd2, cls2, ok2, sh1, ex1, co1, rd1, cls1)
				}
			})
		}
	})
}
