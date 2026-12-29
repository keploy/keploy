package mocknoise

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
)

func TestHasMaskedRequestValues_AllProtocolKinds(t *testing.T) {
	const fakeEmail = "zqxk@wmbp.com"
	noisePat := "^" + regexp.QuoteMeta(fakeEmail) + "$"
	bareMeta := func() map[string]string {
		return map[string]string{PIIMetadataKey: "v1:9f86d081884c7d65"}
	}
	maskedMeta := func(fields string) map[string]string {
		return map[string]string{
			PIIMetadataKey:       "v1:9f86d081884c7d65",
			PIIFieldsMetadataKey: fields,
			PIINoiseMetadataKey:  "1",
		}
	}
	b64 := func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	}

	type pgV2Query struct {
		String string
	}

	cases := []struct {
		name      string
		bare      *models.Mock
		respOnly  *models.Mock
		reqMasked *models.Mock
	}{
		{
			name: "http",
			bare: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "https://api.example/users/1500001"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":1500001}`},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: response.body.email"),
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "https://api.example/users/1500001"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"id":1500001,"email":%q}`, fakeEmail)},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: request.body.email"),
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://api.example/users", Body: fmt.Sprintf(`{"email":%q}`, fakeEmail)},
					HTTPResp: &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
				},
			},
		},
		{
			name: "http2",
			bare: &models.Mock{
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata:  bareMeta(),
					HTTP2Req:  &models.HTTP2Req{Method: "GET", URL: "/v2/users/1500001", Authority: "api.example"},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"id":1500001}`},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata:  maskedMeta("email: http2.email"),
					HTTP2Req:  &models.HTTP2Req{Method: "GET", URL: "/v2/users/1500001", Authority: "api.example"},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: fmt.Sprintf(`{"email":%q}`, fakeEmail)},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata:  maskedMeta("email: http2.email"),
					HTTP2Req:  &models.HTTP2Req{Method: "POST", URL: "/v2/users?email=zqxk%40wmbp.com", Authority: "api.example"},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
		},
		{
			name: "grpc",
			bare: &models.Mock{
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GRPCReq:  &models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"customer_id":"1500001"}`}},
					GRPCResp: &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`}},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GRPC_EXPORT,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: grpc.email"),
					GRPCReq:  &models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"customer_id":"1500001"}`}},
					GRPCResp: &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: fmt.Sprintf(`{"email":%q}`, fakeEmail)}},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GRPC_EXPORT,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: grpc.email"),
					GRPCReq:  &models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: fmt.Sprintf(`{"email":%q}`, fakeEmail)}},
					GRPCResp: &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`}},
				},
			},
		},
		{
			name: "mysql_query_and_bind",
			bare: &models.Mock{
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id, email FROM users WHERE id = 1500001"}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.MySQL,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: mysql.email"),
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: int64(1500001)}}}}},
					},
					MySQLResponses: []mysql.Response{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "email", Value: fakeEmail}}}}}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.MySQL,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: mysql.email"),
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: fakeEmail}}}}},
					},
				},
			},
		},
		{
			name: "postgres_v3",
			bare: &models.Mock{
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id, email FROM users WHERE id = $1",
							BindValues:    models.PostgresV3Cells{models.NewValueCell(int64(1500001))},
						},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.PostgresV3,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: postgresv3.email"),
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id, email FROM users WHERE id = $1",
							BindValues:    models.PostgresV3Cells{models.NewValueCell(int64(1500001))},
							Response: &models.PostgresV3Response{
								Rows: []models.PostgresV3Cells{{models.NewValueCell(int64(1500001)), models.NewValueCell(fakeEmail)}},
							},
						},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.PostgresV3,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: postgresv3.email"),
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id FROM users WHERE email = $1",
							BindValues:    models.PostgresV3Cells{models.NewValueCell(fakeEmail)},
						},
					},
				},
			},
		},
		{
			name: "postgres_v2",
			bare: &models.Mock{
				Kind: models.PostgresV2,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					PostgresRequestsV2: []postgres.Request{
						{PacketBundle: postgres.PacketBundle{Packets: []postgres.Packet{{Message: pgV2Query{String: "SELECT email FROM users WHERE id = 1500001"}}}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.PostgresV2,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: postgresv2.email"),
					PostgresRequestsV2: []postgres.Request{
						{PacketBundle: postgres.PacketBundle{Packets: []postgres.Packet{{Message: pgV2Query{String: "SELECT email FROM users WHERE id = 1500001"}}}}},
					},
					PostgresResponsesV2: []postgres.Response{
						{Payload: fakeEmail},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.PostgresV2,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: postgresv2.email"),
					PostgresRequestsV2: []postgres.Request{
						{PacketBundle: postgres.PacketBundle{Packets: []postgres.Packet{{Message: pgV2Query{String: "INSERT INTO users(email) VALUES ('" + fakeEmail + "')"}}}}},
					},
				},
			},
		},
		{
			name: "mongo",
			bare: &models.Mock{
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					MongoRequests: []models.MongoRequest{
						{Message: &models.MongoOpMessage{Sections: []string{`{"find":"users","filter":{"customer_id":"1500001"}}`}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.Mongo,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: mongo.email"),
					MongoRequests: []models.MongoRequest{
						{Message: &models.MongoOpMessage{Sections: []string{`{"find":"users","filter":{"customer_id":"1500001"}}`}}},
					},
					MongoResponses: []models.MongoResponse{
						{Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{"cursor":{"firstBatch":[{"email":%q}]}}`, fakeEmail)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.Mongo,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: mongo.email"),
					MongoRequests: []models.MongoRequest{
						{Message: &models.MongoOpMessage{Sections: []string{fmt.Sprintf(`{"find":"users","filter":{"email":%q}}`, fakeEmail)}}},
					},
				},
			},
		},
		{
			name: "dns",
			bare: &models.Mock{
				Kind: models.DNS,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					DNSReq:   &models.DNSReq{Name: "users.internal."},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.DNS,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: dns.txt"),
					DNSReq:   &models.DNSReq{Name: "users.internal."},
					DNSResp:  &models.DNSResp{Answers: []string{fakeEmail}},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.DNS,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: dns.name"),
					DNSReq:   &models.DNSReq{Name: fakeEmail},
				},
			},
		},
		{
			name: "redis",
			bare: &models.Mock{
				Kind: models.REDIS,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: "*2\r\n$3\r\nGET\r\n$12\r\nuser:1500001\r\n"}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.REDIS,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: redis.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: "*2\r\n$3\r\nGET\r\n$12\r\nuser:1500001\r\n"}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: fmt.Sprintf("$%d\r\n%s\r\n", len(fakeEmail), fakeEmail)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.REDIS,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: redis.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: fmt.Sprintf("*3\r\n$3\r\nSET\r\n$12\r\nuser:1500001\r\n$%d\r\n%s\r\n", len(fakeEmail), fakeEmail)}}},
					},
				},
			},
		},
		{
			name: "kafka_with_rawBodyB64",
			bare: &models.Mock{
				Kind: models.KAFKA,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: fmt.Sprintf(`{"header":{"apiKey":0},"rawBodyB64":%q}`, b64("cust=1500001"))}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.KAFKA,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: kafka.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: fmt.Sprintf(`{"header":{"apiKey":1},"rawBodyB64":%q}`, b64("topic=users"))}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: fmt.Sprintf(`{"header":{"apiKey":1},"rawBodyB64":%q}`, b64("email="+fakeEmail))}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.KAFKA,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: kafka.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: fmt.Sprintf(`{"header":{"apiKey":0},"rawBodyB64":%q}`, b64("email="+fakeEmail))}}},
					},
				},
			},
		},
		{
			name: "aerospike_binary",
			bare: &models.Mock{
				Kind: models.Aerospike,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("AS_GET:1500001")}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.Aerospike,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: aerospike.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("AS_GET:1500001")}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("email=" + fakeEmail)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.Aerospike,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: aerospike.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("AS_PUT:1500001:" + fakeEmail)}}},
					},
				},
			},
		},
		{
			name: "generic",
			bare: &models.Mock{
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("GET cust:1500001")}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("GET cust:1500001")}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64(`{"email":"` + fakeEmail + `"}`)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64(`SET cust:1500001 {"email":"` + fakeEmail + `"}`)}}},
					},
				},
			},
		},
		{
			name: "sqlserver_tds_utf16le",
			bare: &models.Mock{
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: base64.StdEncoding.EncodeToString(encodeUTF16LE("SELECT email FROM users WHERE id=1500001"))}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: base64.StdEncoding.EncodeToString(encodeUTF16LE("SELECT email FROM users WHERE id=1500001"))}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: base64.StdEncoding.EncodeToString(encodeUTF16LE(fakeEmail))}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: base64.StdEncoding.EncodeToString(encodeUTF16LE("INSERT INTO users(email) VALUES (N'" + fakeEmail + "')"))}}},
					},
				},
			},
		},
		{
			name: "couchbase",
			bare: &models.Mock{
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("\x80\x00\x00\x0ccust:1500001")}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("\x80\x00\x00\x0ccust:1500001")}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64(`{"email":"` + fakeEmail + `"}`)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("\x80\x01\x00\x0ccust:1500001{\"email\":\"" + fakeEmail + "\"}")}}},
					},
				},
			},
		},
		{
			name: "memcached",
			bare: &models.Mock{
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: "get cust:1500001\r\n"}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: "get cust:1500001\r\n"}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: "VALUE cust:1500001 0 13\r\n" + fakeEmail + "\r\nEND\r\n"}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "String", Data: "set cust:1500001 0 0 13\r\n" + fakeEmail + "\r\n"}}},
					},
				},
			},
		},
		{
			name: "pulsar",
			bare: &models.Mock{
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("PULSAR_SEND:cust=1500001")}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("PULSAR_FLOW:cust=1500001")}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("PULSAR_MSG:" + fakeEmail)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("PULSAR_SEND:" + fakeEmail)}}},
					},
				},
			},
		},
		{
			name: "sqs_and_zookeeper",
			bare: &models.Mock{
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: bareMeta(),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("/leases/1500001")}}},
					},
				},
			},
			respOnly: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("/leases/1500001")}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64(fakeEmail)}}},
					},
				},
			},
			reqMasked: &models.Mock{
				Kind:  models.GENERIC,
				Noise: []string{noisePat},
				Spec: models.MockSpec{
					Metadata: maskedMeta("email: generic.email"),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "Base64", Data: b64("/leases/1500001:" + fakeEmail)}}},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if HasMaskedValues(tc.bare) {
				t.Fatalf("bare stamp: HasMaskedValues = true, want false")
			}
			if HasMaskedRequestValues(tc.bare) {
				t.Fatalf("bare stamp: HasMaskedRequestValues = true, want false")
			}
			if !HasMaskedValues(tc.respOnly) {
				t.Fatalf("response-only mask: HasMaskedValues = false, want true")
			}
			if HasMaskedRequestValues(tc.respOnly) {
				t.Fatalf("response-only mask: HasMaskedRequestValues = true, want false")
			}
			if !HasMaskedValues(tc.reqMasked) {
				t.Fatalf("request mask: HasMaskedValues = false, want true")
			}
			if !HasMaskedRequestValues(tc.reqMasked) {
				t.Fatalf("request mask: HasMaskedRequestValues = false, want true")
			}
		})
	}
}

func TestHasMaskedRequestValues_EdgeCases(t *testing.T) {
	cases := []struct {
		name string
		mock *models.Mock
		want bool
	}{
		{
			name: "nil mock",
			mock: nil,
			want: false,
		},
		{
			name: "blanked PII stamp is always treated as request masked",
			mock: &models.Mock{
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{PIIMetadataKey: PIIBlankedStamp},
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT 1"}}},
					},
				},
			},
			want: true,
		},
		{
			name: "legacy HTTP response-only keployPIIFields without Noise returns false",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: response.body.email, phone: response.header.x-phone",
					},
					HTTPReq: &models.HTTPReq{Method: "GET", URL: "https://api.example/users/1"},
				},
			},
			want: false,
		},
		{
			name: "legacy HTTP request keployPIIFields without Noise returns true",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: request.body.email",
					},
					HTTPReq: &models.HTTPReq{Method: "POST", URL: "https://api.example/users"},
				},
			},
			want: true,
		},
		{
			name: "legacy DB keployPIIFields without Noise is ambiguous and returns true",
			mock: &models.Mock{
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: mysql.email",
					},
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM users"}}},
					},
				},
			},
			want: true,
		},
		{
			name: "keployRedaction stamp without Noise is ambiguous and returns true",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{RedactionMetadataKey: "keyed-v1 kid-1"},
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "https://api.example/users/1"},
				},
			},
			want: true,
		},
		{
			name: "custom non-literal regex Noise matches compared request header",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^svc\.Op-[0-9]{4}$`},
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://api.example/items", Header: map[string]string{"X-Amz-Target": "svc.Op-1234"}},
					HTTPResp: &models.HTTPResp{StatusCode: 200},
				},
			},
			want: true,
		},
		{
			name: "HTTP masked Authorization Bearer header is not compared and returns false",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^masked-bearer-tok-999$`},
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "https://api.example/users/1500001",
						Header: map[string]string{
							"Authorization": "Bearer masked-bearer-tok-999",
							"X-Api-Key":     "masked-bearer-tok-999",
						},
					},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":1500001}`},
				},
			},
			want: false,
		},
		{
			name: "HTTP2 masked Authorization and X-Api-Key headers return false",
			mock: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{`^masked-h2-tok-777$`},
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method:    "GET",
						URL:       "/v2/users/1500001",
						Authority: "api.example",
						Headers: map[string]string{
							"authorization": "Bearer masked-h2-tok-777",
							"x-api-key":     "masked-h2-tok-777",
						},
					},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"id":1500001}`},
				},
			},
			want: false,
		},
		{
			name: "gRPC masked authorization ordinary header returns false",
			mock: &models.Mock{
				Kind:  models.GRPC_EXPORT,
				Noise: []string{`^masked-grpc-tok-555$`},
				Spec: models.MockSpec{
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders:   map[string]string{":path": "/users.Service/GetUser"},
							OrdinaryHeaders: map[string]string{"authorization": "Bearer masked-grpc-tok-555", "x-api-key": "masked-grpc-tok-555"},
						},
						Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"customer_id":"1500001"}`},
					},
					GRPCResp: &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`}},
				},
			},
			want: false,
		},
		{
			name: "HTTP masked Authorization plus masked body still returns true",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^masked-bearer-tok-999$`, `^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "https://api.example/users",
						Header: map[string]string{"Authorization": "Bearer masked-bearer-tok-999"},
						Body:   `{"email":"zqxk@wmbp.com"}`,
					},
					HTTPResp: &models.HTTPResp{StatusCode: 201},
				},
			},
			want: true,
		},
		{
			name: "legacy keployPIIFields uncompared request.header.authorization returns false",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "secret: request.header.authorization, email: response.body.email",
					},
					HTTPReq: &models.HTTPReq{Method: "GET", URL: "https://api.example/users/1"},
				},
			},
			want: false,
		},
		{
			name: "legacy keployPIIFields compared request.header.x-amz-target returns true",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "custom: request.header.x-amz-target",
					},
					HTTPReq: &models.HTTPReq{Method: "POST", URL: "https://api.example/"},
				},
			},
			want: true,
		},
		{
			name: "value-form MySQL control packet with answer-only mask returns false",
			mock: &models.Mock{
				Kind:  models.MySQL,
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: mysql.PingPacket{Command: 0x0e}}},
					},
					MySQLResponses: []mysql.Response{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "email", Value: "zqxk@wmbp.com"}}}}}}},
					},
				},
			},
			want: false,
		},
		{
			name: "Kafka multiple rawBodyB64 entries matches second entry",
			mock: &models.Mock{
				Kind:  models.KAFKA,
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{
							Type: "String",
							Data: `{"parts":[{"rawBodyB64":"Y2xlYW4="},{"rawBodyB64":"` + base64.StdEncoding.EncodeToString([]byte("email=zqxk@wmbp.com")) + `"}]}`,
						}}},
					},
				},
			},
			want: true,
		},
		{
			name: "custom non-literal regex Noise in response only returns false",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^tok-[0-9]{4}$`},
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "https://api.example/items"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"secret":"tok-1234"}`},
				},
			},
			want: false,
		},
		{
			name: "dropped numeric overflow fails closed",
			mock: &models.Mock{
				Kind:  models.MySQL,
				Noise: []string{"^2602970930$"},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:         "v1:abc",
						PIIFieldsMetadataKey:   "phone: mysql.phone",
						piiUnmaskedMetadataKey: "number-too-large-dropped",
					},
					MySQLRequests: []mysql.Request{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: int32(0)}}}}},
					},
				},
			},
			want: true,
		},
		{
			name: "postgres v3 numeric bind matches masked phone in Noise",
			mock: &models.Mock{
				Kind:  models.PostgresV3,
				Noise: []string{"^2602970930$"},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id FROM users WHERE phone = $1",
							BindValues:    models.PostgresV3Cells{models.NewValueCell(int64(2602970930))},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "postgres v3 data snapshot mock is response-only",
			mock: &models.Mock{
				Kind:  models.PostgresV3,
				Noise: []string{"^zqxk@wmbp\\.com$"},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: postgresv3.email",
						PIINoiseMetadataKey:  "1",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeData,
						Data: &models.PostgresV3DataSpec{
							Table: "users",
							Rows:  []models.PostgresV3Cells{{models.NewValueCell("zqxk@wmbp.com")}},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "postgres v3 redacted bind without Noise returns false (guards consult redacted-bind callback)",
			mock: &models.Mock{
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id FROM sessions WHERE token = $1",
							BindValues:    models.PostgresV3Cells{models.NewValueCell("obfuscated-secret-bind")},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "legacy PII writer without keployPIINoise marker and answer-only secret Noise returns true",
			mock: &models.Mock{
				Kind:  models.PostgresV3,
				Noise: []string{"^redacted-api-key$"},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: postgresv3.email",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id, email, api_key FROM users WHERE email = $1",
							BindValues:    models.PostgresV3Cells{models.NewValueCell("zqxk@wmbp.com")},
							Response: &models.PostgresV3Response{
								Rows: []models.PostgresV3Cells{{models.NewValueCell(int64(1)), models.NewValueCell("zqxk@wmbp.com"), models.NewValueCell("redacted-api-key")}},
							},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "HTTP2 percent-encoded form body matches decoded Noise fake",
			mock: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: http2.email",
						PIINoiseMetadataKey:  "1",
					},
					HTTP2Req:  &models.HTTP2Req{Method: "POST", URL: "/v1/messages", Body: "email=zqxk%40wmbp.com&note=hello"},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
			want: true,
		},
		{
			name: "HTTP2 plus-encoded form body matches decoded space in Noise fake",
			mock: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{`^Jane Doe$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "name: http2.name",
						PIINoiseMetadataKey:  "1",
					},
					HTTP2Req:  &models.HTTP2Req{Method: "POST", URL: "/v1/profile", Body: "name=Jane+Doe"},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
			want: true,
		},
		{
			name: "HTTP2 Authorization Basic base64 is uncompared header and returns false",
			mock: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: http2.email",
						PIINoiseMetadataKey:  "1",
					},
					HTTP2Req: &models.HTTP2Req{
						Method: "GET",
						URL:    "/rest/api/3/issue/100",
						Headers: map[string]string{
							"authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("zqxk@wmbp.com:tok")),
						},
					},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"id":"100"}`},
				},
			},
			want: false,
		},
		{
			name: "Basic auth base64 inside compared request body returns true",
			mock: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method: "POST",
						URL:    "/v1/proxy",
						Body:   `{"upstream_auth":"Basic ` + base64.StdEncoding.EncodeToString([]byte("zqxk@wmbp.com:tok")) + `"}`,
					},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
			want: true,
		},
		{
			name: "JSON escaped slash in request body matches unescaped Noise fake",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^ab/cd$`},
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://api.example/v1/items", Body: `{"secret":"ab\/cd"}`},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
			want: true,
		},
		{
			name: "JSON unicode escape u003d in request body matches unescaped Noise fake",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^tok-abc=$`},
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://api.example/v1/items", Body: `{"secret":"tok-abc\u003d"}`},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
			want: true,
		},
		{
			name: "Noise pattern unaccounted for in both request and response fails closed",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^unaccounted-secret-xyz$`},
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "https://api.example/items/1"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":1}`},
				},
			},
			want: true,
		},
		{
			name: "bare keployPII stamp with dropped request body returns true",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:         "v1:abc",
						piiUnmaskedMetadataKey: "body-unreadable-dropped",
					},
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://api.example/upload"},
					HTTPResp: &models.HTTPResp{StatusCode: 200},
				},
			},
			want: true,
		},
		{
			name: "bare keployPII stamp with response-only drop stays false",
			mock: &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:         "v1:abc",
						piiUnmaskedMetadataKey: "response-body-unmasked-dropped",
					},
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "https://api.example/items/1"},
					HTTPResp: &models.HTTPResp{StatusCode: 200},
				},
			},
			want: false,
		},
		{
			name: "default obfuscation HTTP1 Authorization Bearer anchored Noise returns false",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^Bearer kp_redacted_lookalike_9f8e7d6c5b4a$`},
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "https://api.example/v1/orders/query",
						Header: map[string]string{
							"Authorization": "Bearer kp_redacted_lookalike_9f8e7d6c5b4a",
							"Content-Type":  "application/json",
						},
						Body: `{"customer_id":"1500001"}`,
					},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"rows":[]}`},
				},
			},
			want: false,
		},
		{
			name: "default obfuscation HTTP2 Authorization Bearer anchored Noise returns false",
			mock: &models.Mock{
				Kind:  models.HTTP2,
				Noise: []string{`^Bearer kp_redacted_lookalike_9f8e7d6c5b4a$`},
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method:    "POST",
						URL:       "/v2/orders/query",
						Authority: "api.example",
						Headers: map[string]string{
							"authorization": "Bearer kp_redacted_lookalike_9f8e7d6c5b4a",
							"content-type":  "application/json",
						},
						Body: `{"customer_id":"1500001"}`,
					},
					HTTP2Resp: &models.HTTP2Resp{StatusCode: 200, Body: `{"rows":[]}`},
				},
			},
			want: false,
		},
		{
			name: "default obfuscation gRPC authorization Bearer anchored Noise returns false",
			mock: &models.Mock{
				Kind:  models.GRPC_EXPORT,
				Noise: []string{`^Bearer kp_redacted_lookalike_9f8e7d6c5b4a$`},
				Spec: models.MockSpec{
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{
							PseudoHeaders: map[string]string{":path": "/orders.Service/List"},
							OrdinaryHeaders: map[string]string{
								"authorization": "Bearer kp_redacted_lookalike_9f8e7d6c5b4a",
								"content-type":  "application/grpc",
							},
						},
						Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"customer_id":"1500001"}`},
					},
					GRPCResp: &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"rows":[]}`}},
				},
			},
			want: false,
		},
		{
			name: "compared tenant header X-Tenant with masked Noise returns true",
			mock: &models.Mock{
				Kind:  models.HTTP,
				Noise: []string{`^masked-tenant-01$`},
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "https://api.example/v1/items",
						Header: map[string]string{"X-Tenant": "masked-tenant-01"},
					},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
			want: true,
		},
		{
			name: "Pulsar json frame with base64 payloadData masked in request returns true",
			mock: &models.Mock{
				Kind:  models.Kind("Pulsar"),
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: pulsar.email",
						PIINoiseMetadataKey:  "1",
					},
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{
							Type: "json",
							Data: `{"type":"SEND","payloadData":"` + base64.StdEncoding.EncodeToString([]byte(`{"email":"zqxk@wmbp.com"}`)) + `","metadataData":"` + base64.StdEncoding.EncodeToString([]byte(`topic=orders`)) + `"}`,
						}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "json", Data: `{"type":"SEND_RECEIPT"}`}}},
					},
				},
			},
			want: true,
		},
		{
			name: "Pulsar json frame with base64 metadataData masked in request returns true",
			mock: &models.Mock{
				Kind:  models.Kind("Pulsar"),
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: pulsar.email",
						PIINoiseMetadataKey:  "1",
					},
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{
							Type: "json",
							Data: `{"type":"SEND","payloadData":"` + base64.StdEncoding.EncodeToString([]byte(`{"id":1}`)) + `","metadataData":"` + base64.StdEncoding.EncodeToString([]byte(`owner=zqxk@wmbp.com`)) + `"}`,
						}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{Type: "json", Data: `{"type":"SEND_RECEIPT"}`}}},
					},
				},
			},
			want: true,
		},
		{
			name: "Pulsar json frame with base64 payloadData masked in response only returns false",
			mock: &models.Mock{
				Kind:  models.Kind("Pulsar"),
				Noise: []string{`^zqxk@wmbp\.com$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						PIIMetadataKey:       "v1:abc",
						PIIFieldsMetadataKey: "email: pulsar.email",
						PIINoiseMetadataKey:  "1",
					},
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{
							Type: "json",
							Data: `{"type":"FLOW","payloadData":"` + base64.StdEncoding.EncodeToString([]byte(`{"customer_id":"1500001"}`)) + `"}`,
						}}},
					},
					GenericResponses: []models.Payload{
						{Message: []models.OutputBinary{{
							Type: "json",
							Data: `{"type":"MESSAGE","payloadData":"` + base64.StdEncoding.EncodeToString([]byte(`{"email":"zqxk@wmbp.com"}`)) + `"}`,
						}}},
					},
				},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasMaskedRequestValues(tc.mock); got != tc.want {
				t.Fatalf("HasMaskedRequestValues() = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("spilled response with unaccounted Noise fails closed", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.HTTP,
			Noise: []string{`^zqxk@wmbp\.com$`},
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "GET", URL: "https://api.example/users/1"},
			},
		}
		m.SetResponsePayloadHydrator(func() (models.SpilledResponse, error) {
			return models.SpilledResponse{}, nil
		})
		if !HasMaskedRequestValues(m) {
			t.Fatal("spilled response with unaccounted Noise must return true")
		}
	})

	t.Run("spilled response with Authorization-only Noise stays false", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.HTTP,
			Noise: []string{`^masked-bearer-tok-999$`},
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "GET",
					URL:    "https://api.example/users/1",
					Header: map[string]string{"Authorization": "Bearer masked-bearer-tok-999"},
				},
			},
		}
		m.SetResponsePayloadHydrator(func() (models.SpilledResponse, error) {
			return models.SpilledResponse{}, nil
		})
		if HasMaskedRequestValues(m) {
			t.Fatal("spilled response whose Noise is accounted for in Authorization header must return false")
		}
	})
}

// TestHasMaskedRequestValues_KindAwareResponseAndHeaderShortcut verifies that
// HasMaskedRequestValues treats "response.*" and uncompared "request.header.*"
// in keployPIIFields as non-request-side ONLY when m.Kind is explicitly HTTP/1.1
// ("Http"). On every other kind (and empty/missing kind ""), those labels can
// come from a masked request JSON body such as {"response":{"email":"..."}} and
// must fail closed (return true) unless keployPIINoise proves Mock.Noise covers
// all PII masks and Mock.Noise is accounted for solely outside compared request
// fields.
func TestHasMaskedRequestValues_KindAwareResponseAndHeaderShortcut(t *testing.T) {
	const respSecret = "resp-only-secret-9988"
	respNoise := []string{`^resp-only-secret-9988$`}

	type kindCase struct {
		name    string
		kind    models.Kind
		isHTTP1 bool
	}
	kinds := []kindCase{
		{"HTTP1", models.HTTP, true},
		{"EmptyKind", "", false},
		{"HTTP2", models.HTTP2, false},
		{"gRPC", models.GRPC_EXPORT, false},
		{"MySQL", models.MySQL, false},
		{"MongoDB", models.Mongo, false},
		{"PostgreSQL", models.PostgresV2, false},
		{"Redis", models.Kind("Redis"), false},
		{"Kafka", models.Kind("Kafka"), false},
		{"Pulsar", models.Kind("Pulsar"), false},
		{"SQS", models.Kind("SQS"), false},
		{"Generic", models.GENERIC, false},
		{"Memcached", models.Kind("Memcached"), false},
		{"Couchbase", models.Kind("Couchbase"), false},
		{"Aerospike", models.Kind("Aerospike"), false},
		{"ZooKeeper", models.Kind("ZooKeeper"), false},
	}

	fieldCases := []struct {
		name        string
		fields      string
		http1NonReq bool // true only for bare unprefixed response.* / uncompared request.header.*
	}{
		{"bare_response_email", "email: response.email", true},
		{"bare_response_body_email", "email: response.body.email", true},
		{"bare_uncompared_header", "secret: request.header.authorization", true},
		{"bare_resp_email", "email: resp.email", false},
		{"prefixed_http2_response", "email: http2.response.email", false},
		{"prefixed_redis_header", "secret: redis.request.header.authorization", false},
	}

	for _, kc := range kinds {
		for _, fc := range fieldCases {
			for _, withRespNoise := range []bool{false, true} {
				noiseTag := "no_noise"
				var noise []string
				if withRespNoise {
					noiseTag = "resp_noise_no_key"
					noise = respNoise
				}
				sub := kc.name + "/" + fc.name + "/" + noiseTag
				t.Run(sub, func(t *testing.T) {
					m := &models.Mock{
						Kind:  kc.kind,
						Name:  "hmrv-" + sub,
						Noise: noise,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								PIIMetadataKey:       "v1:legacy",
								PIIFieldsMetadataKey: fc.fields,
							},
							HTTPReq: &models.HTTPReq{
								Method: "POST",
								URL:    "https://api.example/check",
								Body:   `{"customer":"c-1","response":{"email":"fake@example.invalid"}}`,
							},
							HTTPResp: &models.HTTPResp{
								StatusCode: 200,
								Body:       `{"secret":"` + respSecret + `"}`,
							},
							GenericRequests: []models.Payload{{
								Message: []models.OutputBinary{{Type: "text", Data: `{"customer":"c-1","response":{"email":"fake@example.invalid"}}`}},
							}},
							GenericResponses: []models.Payload{{
								Message: []models.OutputBinary{{Type: "text", Data: `{"secret":"` + respSecret + `"}`}},
							}},
						},
					}
					wantFalse := kc.isHTTP1 && fc.http1NonReq
					got := HasMaskedRequestValues(m)
					if got != !wantFalse {
						t.Fatalf("%s: HasMaskedRequestValues()=%v, want %v", sub, got, !wantFalse)
					}
				})
			}
		}
	}

	// Positive control: non-HTTP/1 modern recording WITH keployPIINoise="1" and
	// Mock.Noise accounted for exclusively in the response still returns false.
	t.Run("non_http1_with_pii_noise_proof_and_response_only_noise_stays_false", func(t *testing.T) {
		m := &models.Mock{
			Kind:  models.MySQL,
			Name:  "mysql-modern-resp-only",
			Noise: []string{`^resp-only-fake@example\.invalid$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					PIIMetadataKey:       "v1:deadbeef",
					PIIFieldsMetadataKey: "email: response.email",
					PIINoiseMetadataKey:  "1",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.QueryPacket{Query: "SELECT email FROM users WHERE id = 1"},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "email", Value: "resp-only-fake@example.invalid"}}}}},
					},
				}},
			},
		}
		if HasMaskedRequestValues(m) {
			t.Fatalf("modern MySQL recording with keployPIINoise=1 and response-only Noise must return false")
		}
	})
}
