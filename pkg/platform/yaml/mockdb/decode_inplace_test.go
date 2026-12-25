package mockdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/testutil/heapbound"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/wiremessage"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func decodeDocLegacy(raw []byte, logger *zap.Logger, rewrite bool) ([]*models.Mock, string, models.Kind, error) {
	var parsed yaml.NetworkTrafficDoc
	if err := yamlLib.Unmarshal(raw, &parsed); err != nil {
		return nil, "", "", err
	}
	mocks, err := decodeMocks([]*yaml.NetworkTrafficDoc{&parsed}, logger, rewrite)
	if err != nil {
		return nil, parsed.Name, parsed.Kind, err
	}
	return mocks, parsed.Name, parsed.Kind, nil
}

func assertInPlaceMatchesLegacy(t *testing.T, label string, raw []byte) {
	t.Helper()
	wantMocks, wantName, wantKind, wantErr := decodeDocLegacy(raw, zap.NewNop(), false)
	if wantErr != nil {
		t.Fatalf("%s: legacy decode failed unexpectedly: %v", label, wantErr)
	}
	gotMocks, gotName, gotKind, handled, gotErr := decodeYAMLDocInPlace(raw, zap.NewNop(), false)
	if !handled {
		t.Fatalf("%s: expected handled=true, got fallback", label)
	}
	if gotErr != nil {
		t.Fatalf("%s: in-place decode error: %v", label, gotErr)
	}
	if gotName != wantName || gotKind != wantKind {
		t.Fatalf("%s: header = (%q, %q), want (%q, %q)", label, gotName, gotKind, wantName, wantKind)
	}
	if !reflect.DeepEqual(gotMocks, wantMocks) {
		require.Equal(t, wantMocks, gotMocks, "%s: decoded mocks mismatch", label)
	}
}

func encodeMockToYAMLBytes(t *testing.T, m *models.Mock) []byte {
	t.Helper()
	doc, err := EncodeMock(m, zap.NewNop())
	if err != nil {
		t.Fatalf("EncodeMock(%s %s): %v", m.Kind, m.Name, err)
	}
	b, err := yamlLib.Marshal(&doc)
	if err != nil {
		t.Fatalf("yaml.Marshal(%s %s): %v", m.Kind, m.Name, err)
	}
	return b
}

func TestDecodeYAMLDocInPlaceParityAllKinds(t *testing.T) {
	at := time.Date(2026, 10, 12, 9, 15, 30, 123456789, time.UTC)
	atIST := time.Date(2026, 10, 12, 14, 45, 30, 500000000, time.FixedZone("", 5*3600+30*60))
	tricky := "line one\nline two\twith a tab\n  indented: yes\n"
	headers := map[string]string{
		"X-Num":   "123",
		"X-Bool":  "true",
		"X-Null":  "null",
		"X-Space": " lead",
		"X-Utf8":  "h\u00e9llo \u2013 \u2713 \u65e5\u672c\u8a9e",
	}
	derivedBody := `{"declined":true}`

	// 1. Every document in the production MySQL capture corpus.
	t.Run("mysql_capture_starved_corpus", func(t *testing.T) {
		dir := filepath.Join("testdata")
		reader, err := yaml.NewMockReaderF(context.Background(), zap.NewNop(), dir, "mysql_capture_starved_mocks", yaml.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		idx := 0
		for {
			raw, err := reader.ReadNextDocumentBorrowed()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			assertInPlaceMatchesLegacy(t, fmt.Sprintf("corpus[%d]", idx), raw)
			idx++
		}
		if idx != 6 {
			t.Fatalf("read %d corpus docs, want 6", idx)
		}
	})

	// 2. Rich mocks across all 8 in-place kinds + envelope blocks.
	mocks := []*models.Mock{
		{
			Version:      models.GetVersion(),
			Kind:         models.HTTP,
			Name:         "mock-http-full",
			ConnectionID: "conn-1",
			Noise:        []string{"^tok-.*$"},
			Origin:       &models.Origin{Clock: "ktime:boot1.1", Comm: "app", Exe: "./app"},
			Spec: models.MockSpec{
				Metadata:     map[string]string{"type": "config", "operation": "POST"},
				ReqBodyNoise: map[string][]string{"body.id": {}},
				Async:        &models.AsyncMeta{Lane: "poll-1", Seq: 3, AnchorAfter: "test-1", AnchorPos: 1, Poll: true},
				Variables: models.MockVariables{
					"orderId": {
						Recorded: "ord-123",
						Bind:     "body.id",
						Use:      []string{"url.path[1]"},
						Answer:   []string{"body.id"},
						Echo:     true,
					},
				},
				Clocks: map[string]models.ClockOffset{
					"body.ts": {Min: -time.Second, Max: time.Second, Res: time.Millisecond, Zone: "UTC"},
				},
				Authored: &models.Authored{
					How:     models.AuthoredDerived,
					Reason:  "declined card",
					Source:  "test-1/mock-0",
					Request: "sha256:aaa",
					Answer:  "sha256:bbb",
					Delta: &models.AuthoredDelta{
						Status:     402,
						Body:       &derivedBody,
						Header:     map[string]string{"X-Reason": "declined"},
						DropHeader: []string{"X-Drop"},
					},
				},
				HTTPReq: &models.HTTPReq{
					Method:            "POST",
					ProtoMajor:        1,
					ProtoMinor:        1,
					URL:               "http://orders.shop/v1/items?a=1",
					URLParams:         map[string]string{"a": "1"},
					Header:            headers,
					Body:              tricky,
					BodyRaw:           models.BinaryBytes{0x00, 0x01, 0xff, 0xfe},
					BodyUndecoded:     true,
					BodyRef:           models.BodyRef{Path: "assets/req.bin", Size: 2048},
					Form:              []models.FormData{{Key: "k", Values: []string{"v1", "v2"}, Paths: []string{"p1"}}},
					HeaderLineLengths: models.HeaderLineLengths{"X-Multi": {3, 4}},
					RawFormBody:       true,
					Timestamp:         at,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode:        201,
					StatusMessage:     "Created",
					ProtoMajor:        1,
					ProtoMinor:        1,
					Header:            headers,
					Body:              "\x89PNG\r\n\x1a\n\xff\xfe", // non-UTF-8 -> !!binary
					BodySkipped:       false,
					BodySize:          10,
					HeaderLineLengths: models.HeaderLineLengths{"Set-Cookie": {5, 6}},
					Marks: &models.HTTPAnswerMarks{
						Head:   at,
						Writes: []models.HTTPAnswerWrite{{Offset: 10, TS: at.Add(2 * time.Millisecond)}},
					},
					Timestamp: atIST,
				},
				Created:          1790757774,
				ReqTimestampMock: at,
				ResTimestampMock: atIST,
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "mock-http-fault",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1, URL: "http://api/fail", Timestamp: at},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "part", Timestamp: at},
				ReqTimestampMock: at,
				ResTimestampMock: at,
				Fault:            &models.Fault{Kind: models.FaultTruncate, BodyBytes: 4, Observed: "unexpected EOF"},
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    "mock-http2",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config"},
				HTTP2Req: &models.HTTP2Req{
					Method:    "POST",
					URL:       "/v2/events",
					Authority: "api.internal:443",
					Scheme:    "https",
					Headers:   headers,
					Body:      `{"ok":true}`,
					Timestamp: at,
				},
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 200,
					Headers:    headers,
					Body:       tricky,
					Trailers:   map[string]string{"x-trailer": "done"},
					Timestamp:  at,
				},
				Created:          1790757775,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.GRPC_EXPORT,
			Name:    "mock-grpc-stream",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":method": "POST", ":path": "/svc.Echo/Bidi"},
						OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
					},
					Body: models.GrpcLengthPrefixedMessage{CompressionFlag: 0, MessageLength: 5, DecodedData: "hello", Seq: 1},
					AdditionalMessages: []models.GrpcLengthPrefixedMessage{
						{CompressionFlag: 1, MessageLength: 5, DecodedData: "world", Seq: 3},
					},
					Timestamp: at,
				},
				GRPCResp: &models.GrpcResp{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":status": "200"},
						OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
					},
					Body: models.GrpcLengthPrefixedMessage{CompressionFlag: 0, MessageLength: 2, DecodedData: "ok", Seq: 2},
					AdditionalMessages: []models.GrpcLengthPrefixedMessage{
						{CompressionFlag: 0, MessageLength: 4, DecodedData: "done", Seq: 4},
					},
					BodySkipped:     true,
					BodySize:        999,
					OmittedMessages: 2,
					Trailers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"grpc-status": "0"},
					},
					Timestamp: at.Add(time.Millisecond),
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.DNS,
			Name:    "mock-dns",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				DNSReq:           &models.DNSReq{Name: "db.internal.", Qtype: 1, Qclass: 1},
				DNSResp:          &models.DNSResp{Rcode: 0, Authoritative: true, RecursionAvailable: true, Answers: []string{"db.internal. 60 IN A 10.0.0.5"}, Ns: []string{}, Extra: []string{}},
				ReqTimestampMock: at,
				ResTimestampMock: at,
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.DNS,
			Name:    "mock-dns-nil-meta",
		},
		{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "mock-generic",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: "AAEC/w=="}, {Type: "utf-8", Data: tricky}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "0123"}}}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Second),
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "mock-mysql-binary-and-stmts",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
							Meta:   map[string]string{"phase": "cmd"},
							Message: &mysql.StmtPreparePacket{
								Command: 0x16,
								Query:   "SELECT id, big, ratio, note FROM t WHERE id = ?",
							},
						},
					},
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 20, SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
							Message: &mysql.StmtExecutePacket{
								Status:            0x17,
								StatementID:       7,
								Flags:             0,
								IterationCount:    1,
								ParameterCount:    2,
								NullBitmap:        []byte{0, 1},
								NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: 8, Unsigned: true, Name: "p1", Value: uint64(18446744073709551615)},
									{Type: 253, Unsigned: false, Name: "p2", Value: "1.2.3"},
								},
							},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 12, SequenceID: 1}, Type: mysql.COM_STMT_PREPARE_OK},
							Message: &mysql.StmtPrepareOkPacket{
								Status:               0,
								StatementID:          7,
								NumColumns:           1,
								NumParams:            1,
								WarningAvailable:     true,
								WarningCount:         0,
								MetaFollowsAvailable: true,
								MetaFollows:          1,
								ColumnDefs: []*mysql.ColumnDefinition41{
									{
										Header:           mysql.Header{PayloadLength: 32, SequenceID: 2},
										Catalog:          "def",
										Schema:           "app",
										Table:            "t",
										Name:             "big",
										ExtendedMetadata: []mysql.ColumnExtendedMetadata{{Kind: 1, Value: "json"}},
										CharacterSet:     33,
										ColumnLength:     20,
										Type:             8,
										Filler:           []byte{0, 0},
									},
								},
								EOFAfterColumnDefs: []byte{0xfe, 0, 0, 2, 0},
							},
						},
					},
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64, SequenceID: 1}, Type: string(mysql.Binary)},
							Message: &mysql.BinaryProtocolResultSet{
								ColumnCount:     5,
								EOFAfterColumns: []byte{0xfe, 0, 0, 2, 0},
								Rows: []*mysql.BinaryRow{
									{
										Header:        mysql.Header{PayloadLength: 40, SequenceID: 3},
										OkAfterRow:    true,
										RowNullBuffer: []byte{0, 4},
										Values: []mysql.ColumnEntry{
											{Type: 8, Name: "big", Value: uint64(18446744073709551615), Unsigned: true},
											{Type: 8, Name: "neg", Value: -42, Unsigned: false},
											{Type: 5, Name: "ratio", Value: 3.14159, Unsigned: false},
											{Type: 253, Name: "empty_null", Value: nil},
											{Type: 253, Name: "flag_str", Value: true},
										},
									},
								},
								FinalResponse: &mysql.GenericResponse{Type: "EOF", Data: []byte{0xfe, 0, 0, 2, 0}},
							},
						},
					},
				},
				Created:          1790757776,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.Mongo,
			Name:    "mock-mongo",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				MongoRequests: []models.MongoRequest{
					{
						Header:    &models.MongoHeader{Length: 100, RequestID: 1, ResponseTo: 0, Opcode: wiremessage.OpMsg},
						Message:   &models.MongoOpMessage{FlagBits: 0, Sections: []string{`{find: "orders", filter: {id: 1}}`}, Checksum: 0},
						ReadDelay: 5,
					},
					{
						Header: &models.MongoHeader{Length: 64, RequestID: 2, ResponseTo: 0, Opcode: wiremessage.OpQuery}, //nolint:staticcheck // test legacy Mongo OpQuery decoding
						Message: &models.MongoOpQuery{
							Flags:                4,
							FullCollectionName:   "admin.$cmd",
							NumberToSkip:         0,
							NumberToReturn:       -1,
							Query:                `{ismaster: 1}`,
							ReturnFieldsSelector: "",
						},
					},
				},
				MongoResponses: []models.MongoResponse{
					{
						Header:    &models.MongoHeader{Length: 120, RequestID: 10, ResponseTo: 1, Opcode: wiremessage.OpMsg},
						Message:   &models.MongoOpMessage{FlagBits: 0, Sections: []string{`{ok: 1, cursor: {firstBatch: [{id: 1}]}}`}, Checksum: 0},
						ReadDelay: 2,
					},
					{
						Header: &models.MongoHeader{Length: 80, RequestID: 11, ResponseTo: 2, Opcode: wiremessage.OpReply},
						Message: &models.MongoOpReply{
							ResponseFlags:  8,
							CursorID:       0,
							StartingFrom:   0,
							NumberReturned: 1,
							Documents:      []string{`{ismaster: true}`},
						},
					},
				},
				Created:          1790757777,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.PostgresV2,
			Name:    "mock-pgv2",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
				PostgresRequestsV2: []postgres.Request{
					{
						PacketBundle: postgres.PacketBundle{
							Packets: []postgres.Packet{
								{
									Header:  &postgres.PacketInfo{Header: &postgres.Header{PayloadLength: 24, PacketID: "Q"}, Type: "Query"},
									Message: map[string]any{"query": "SELECT 1", "params": []any{1, "two", true, nil, 2.5}},
									Meta:    map[string]string{"dir": "req"},
								},
							},
						},
					},
				},
				PostgresResponsesV2: []postgres.Response{
					{
						PacketBundle: postgres.PacketBundle{
							Packets: []postgres.Packet{
								{
									Header:  &postgres.PacketInfo{Header: &postgres.Header{PayloadLength: 30, PacketID: "D"}, Type: "DataRow"},
									Message: map[string]any{"rows": []any{map[string]any{"id": 1, "big": uint64(18446744073709551615)}}},
								},
							},
						},
					},
				},
				Created:          1790757778,
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		},
	}

	for _, m := range mocks {
		t.Run(string(m.Kind)+"/"+m.Name, func(t *testing.T) {
			raw := encodeMockToYAMLBytes(t, m)
			assertInPlaceMatchesLegacy(t, m.Name, raw)
		})
	}

	// 3. Handcrafted YAML edge cases that MUST stay on the in-place path and match yaml.v3.
	handcrafted := []struct {
		name string
		raw  string
	}{
		{
			name: "legacy_noise_sequence_and_extra_unknown_field",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-legacy-noise
noise:
  - "^secret-.*"
extra_future_field:
  nested: [1, 2, 3]
spec:
  metadata: {}
  req:
    method: GET
    url: http://example.com/
    header: {}
    body: ""
    timestamp: 2026-10-12T09:15:30+00:00
  resp:
    status_code: 200
    header: {}
    body: "null"
    timestamp: 2026-10-12T09:15:30-00:00
`,
		},
		{
			name: "mysql_packet_missing_message_and_unknown_type",
			raw: `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-mysql-missing-msg
spec:
  metadata:
    type: mocks
  requests:
    - header:
        header:
          payload_length: 1
          sequence_id: 0
        packet_type: COM_PING
    - header:
        header:
          payload_length: 1
          sequence_id: 0
        packet_type: UNKNOWN_FUTURE_PKT
      message:
        ignored: [1, 2]
  responses: []
`,
		},
		{
			name: "http_binary_bodyraw_sequence",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-http-binseq
spec:
  metadata: {}
  req:
    method: POST
    url: http://example.com/bin
    body_raw: [1, 2, 255]
    body_undecoded: true
  resp:
    status_code: 200
    body: ""
`,
		},
	}
	for _, tc := range handcrafted {
		t.Run("handcrafted/"+tc.name, func(t *testing.T) {
			assertInPlaceMatchesLegacy(t, tc.name, []byte(tc.raw))
		})
	}
}

func TestDecodeYAMLDocInPlaceFallbacks(t *testing.T) {
	// Register a custom MockYAMLMapper kind to verify fallback.
	const customKind models.Kind = "CustomInPlaceFallbackTest"
	RegisterMockYAMLMapper(customKind, MockYAMLMapper{
		Encode: func(mock *models.Mock, doc *yaml.NetworkTrafficDoc) error { return nil },
		Decode: func(doc *yaml.NetworkTrafficDoc, mock *models.Mock) error { return nil },
	})

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "custom_mapper",
			raw:  "version: api.keploy.io/v1beta1\nkind: CustomInPlaceFallbackTest\nname: mock-c\nspec: {}\n",
		},
		{
			name: "connection_failure",
			raw:  "version: api.keploy.io/v1beta1\nkind: ConnectionFailure\nname: mock-cf\nspec:\n  address: 127.0.0.1:9999\n  phase: dial\n  outcome: refused\n",
		},
		{
			name: "postgres_v3",
			raw:  "version: api.keploy.io/v1beta1\nkind: PostgresV3\nname: mock-pg3\nspec:\n  postgresV3:\n    type: query\n",
		},
		{
			name: "streaming_http_body_nested_map",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-nested
spec:
  metadata: {}
  req:
    method: GET
    url: http://api/events
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: "2026-10-12T09:15:30Z"
        data:
          event: message
          data:
            nested: 1
`,
		},
		{
			name: "anchor_and_alias",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-anchor
spec:
  metadata: &m
    type: config
  req:
    method: GET
    url: http://api/a
    header: *m
  resp:
    status_code: 200
    body: ok
`,
		},
		{
			name: "merge_key",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-merge
spec:
  metadata:
    <<: {type: config}
  req:
    method: GET
    url: http://api/a
  resp:
    status_code: 200
    body: ok
`,
		},
		{
			name: "spec_before_kind",
			raw: `version: api.keploy.io/v1beta1
name: mock-order
spec:
  metadata: {}
  req:
    method: GET
    url: http://api/a
  resp:
    status_code: 200
    body: ok
kind: Http
`,
		},
		{
			name: "mysql_message_before_header",
			raw: `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-mysql-order
spec:
  metadata: {}
  requests:
    - message:
        command: 3
        query: SELECT 1
      header:
        header:
          payload_length: 9
          sequence_id: 0
        packet_type: COM_QUERY
  responses: []
`,
		},
		{
			name: "mongo_message_before_header",
			raw: `version: api.keploy.io/v1beta1
kind: Mongo
name: mock-mongo-order
spec:
  metadata: {}
  requests:
    - message:
        flagBits: 0
        sections: ['{ping: 1}']
        checksum: 0
      header:
        length: 32
        requestId: 1
        responseTo: 0
        Opcode: 2013
  responses: []
`,
		},
		{
			name: "duplicate_top_level_key",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-1\nname: mock-2\nspec: {}\n",
		},
		{
			name: "duplicate_spec_key",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-1\nspec:\n  created: 1\n  created: 2\n",
		},
		{
			name: "duplicate_map_key",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-1\nspec:\n  metadata:\n    a: '1'\n    a: '2'\n",
		},
		{
			name: "fault_on_non_fault_kind",
			raw:  "version: api.keploy.io/v1beta1\nkind: DNS\nname: mock-dns-fault\nspec:\n  fault:\n    kind: reset\n",
		},
		{
			name: "signed_yaml_inf_in_mysql_any",
			raw: `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-mysql-inf
spec:
  metadata: {}
  requests: []
  responses:
    - header:
        header:
          payload_length: 10
          sequence_id: 1
        packet_type: TextResultSet
      message:
        columnCount: 1
        rows:
          - header:
              payload_length: 5
              sequence_id: 2
            values:
              - type: 5
                name: v
                value: +.inf
`,
		},
		{
			name: "null_elem_string_slice",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-null-str-slice
spec:
  req:
    method: POST
    form:
      - key: k
        values:
          - a
          - null
`,
		},
		{
			name: "null_elem_int_slice",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-null-int-slice
spec:
  req:
    method: GET
    header_line_lengths:
      X-A:
        - 1
        - null
`,
		},
		{
			name: "null_elem_byte_slice",
			raw: `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-null-byte-slice
spec:
  requests:
    - header:
        header:
          payload_length: 10
          sequence_id: 1
        packet_type: HandshakeResponse41
      message:
        auth_response:
          - 1
          - null
`,
		},
		{
			name: "null_elem_form_data_slice",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-null-form
spec:
  req:
    method: POST
    form:
      - null
`,
		},
		{
			name: "null_elem_answer_write_slice",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-null-write
spec:
  resp:
    status_code: 200
    marks:
      writes:
        - null
`,
		},
		{
			name: "null_elem_grpc_msg_slice",
			raw: `version: api.keploy.io/v1beta1
kind: gRPC
name: mock-null-grpc
spec:
  grpcReq:
    body:
      decoded_data: ok
  grpcResp:
    additional_messages:
      - null
`,
		},
		{
			name: "null_elem_generic_payload_slice",
			raw: `version: api.keploy.io/v1beta1
kind: Generic
name: mock-null-generic
spec:
  genericrequests:
    - null
`,
		},
		{
			name: "null_elem_postgres_v2_packets",
			raw: `version: api.keploy.io/v1beta1
kind: PostgresV2
name: mock-null-pg2
spec:
  requests:
    - message:
        packets:
          - null
`,
		},
		{
			name: "null_elem_postgres_v2_requests",
			raw: `version: api.keploy.io/v1beta1
kind: PostgresV2
name: mock-null-pg2-req
spec:
  requests:
    - null
`,
		},
		{
			name: "short_byte_array_23",
			raw: `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-short-filler
spec:
  requests:
    - header:
        header:
          payload_length: 32
          sequence_id: 1
        packet_type: SSLRequest
      message:
        capability_flags: 1
        max_packet_size: 1024
        character_set: 33
        filler: [1, 2, 3]
`,
		},
		{
			name: "null_elem_byte_array_23",
			raw: `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-null-filler
spec:
  requests:
    - header:
        header:
          payload_length: 32
          sequence_id: 1
        packet_type: SSLRequest
      message:
        capability_flags: 1
        max_packet_size: 1024
        character_set: 33
        filler: [null, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]
`,
		},
		{
			name: "non_string_plain_map_key_int_in_any",
			raw: `version: api.keploy.io/v1beta1
kind: PostgresV2
name: mock-pg2-int-key
spec:
  requests:
    - message:
        packets:
          - header:
              type: Query
            message:
              123: value
`,
		},
		{
			name: "non_string_plain_map_key_bool_in_any",
			raw: `version: api.keploy.io/v1beta1
kind: PostgresV2
name: mock-pg2-bool-key
spec:
  requests:
    - message:
        packets:
          - header:
              type: Query
            message:
              true: value
`,
		},
		{
			name: "timestamp_lowercase_z",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-ts-z\nspec:\n  reqTimestampMock: 2026-10-12T10:00:00z\n",
		},
		{
			name: "timestamp_quoted_lowercase_t",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-ts-qt\nspec:\n  reqTimestampMock: \"2026-10-12t10:00:00Z\"\n",
		},
		{
			name: "timestamp_explicit_str_lowercase_t",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-ts-strt\nspec:\n  reqTimestampMock: !!str 2026-10-12t10:00:00Z\n",
		},
		{
			name: "explicit_int_tag_on_string",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-tag-str\nspec:\n  req:\n    method: GET\n    body: !!int 42\n",
		},
		{
			name: "explicit_float_tag_in_any",
			raw: `version: api.keploy.io/v1beta1
kind: PostgresV2
name: mock-pg2-float-tag
spec:
  requests:
    - message:
        packets:
          - header:
              type: Query
            message:
              val: !!float 1_000.5
`,
		},
		{
			name: "explicit_non_map_tag_on_mapping",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-tag-map\nspec:\n  metadata: !custom\n    a: b\n",
		},
		{
			name: "explicit_non_seq_tag_on_sequence",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-tag-seq\nspec:\n  req:\n    method: POST\n    form: !custom []\n",
		},
		{
			name: "explicit_null_tag_with_non_null_scalar",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-null-str\nspec:\n  req:\n    method: !!null GET\n",
		},
		{
			name: "explicit_null_tag_with_non_null_binary_bytes",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-null-bin\nspec:\n  req:\n    method: GET\n    body_raw: !!null foo\n",
		},
		{
			name: "explicit_null_tag_with_non_null_subnode",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-null-sub\nauthored: !!null foo\nspec:\n  req:\n    method: GET\n",
		},
		{
			name: "explicit_binary_tag_with_embedded_space",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-bin-space\nspec:\n  req:\n    method: GET\n    body: !!binary \"YWJj ZGVm\"\n",
		},
		{
			name: "explicit_plus_uint64_above_maxint64",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-plus-u64\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: GET\n    proto_major: 1\n    proto_minor: 1\n  resp:\n    status_code: 200\n  created: +9223372036854775808\n",
		},
		{
			name: "plain_scalar_line_comment_followed_by_tab_comment",
			raw:  "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-tab-comment\nspec:\n  metadata:\n    a:\n      foo # comment 1\n\t# comment 2\n    b: bar\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, handled, err := decodeYAMLDocInPlace([]byte(tc.raw), zap.NewNop(), false)
			if handled || err != nil {
				t.Fatalf("%s: expected fallback (handled=false, err=nil), got handled=%v err=%v", tc.name, handled, err)
			}
			// End-to-end decodeDocBytes must match legacy decodeDocLegacy.
			gotDoc, gotReadErr, gotDecErr := decodeDocBytes([]byte(tc.raw), yaml.FormatYAML, false, 0, 1, zap.NewNop(), false, false)
			wantMocks, wantName, wantKind, wantErr := decodeDocLegacy([]byte(tc.raw), zap.NewNop(), false)
			if wantErr != nil {
				if gotReadErr == nil && gotDecErr == nil {
					t.Fatalf("%s: expected error %v from decodeDocBytes, got nil", tc.name, wantErr)
				}
				return
			}
			if gotReadErr != nil || gotDecErr != nil {
				t.Fatalf("%s: unexpected decodeDocBytes error: read=%v dec=%v", tc.name, gotReadErr, gotDecErr)
			}
			if gotDoc.name != wantName || gotDoc.kind != wantKind || !reflect.DeepEqual(gotDoc.mocks, wantMocks) {
				t.Fatalf("%s: fallback decodeDocBytes mismatch", tc.name)
			}
		})
	}
}

// TestDecodeYAMLDocInPlaceStructTagCoverage walks the YAML struct tags of all
// eight in-place decoded spec types using reflection, populates non-zero
// values for every tagged field, marshals via yaml.v3, and asserts that
// decodeYAMLDocInPlace decodes the resulting document in place (handled=true)
// with byte-for-byte deep equality against yaml.v3 + decodeMocks. Any future
// field added to a spec struct without updating decode_inplace.go fails here.
func TestDecodeYAMLDocInPlaceStructTagCoverage(t *testing.T) {
	at := time.Date(2026, 10, 12, 11, 22, 33, 444555666, time.UTC)

	var populate func(v reflect.Value, depth int)
	populate = func(v reflect.Value, depth int) {
		if depth > 6 || !v.CanSet() {
			return
		}
		switch v.Type() {
		case reflect.TypeOf(time.Time{}):
			v.Set(reflect.ValueOf(at))
			return
		case reflect.TypeOf(models.BinaryBytes(nil)):
			v.Set(reflect.ValueOf(models.BinaryBytes("bin-payload")))
			return
		case reflect.TypeOf(yamlLib.Node{}):
			return
		}
		switch v.Kind() {
		case reflect.String:
			v.SetString("val-str")
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			v.SetInt(7)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			v.SetUint(9)
		case reflect.Float32, reflect.Float64:
			v.SetFloat(1.5)
		case reflect.Pointer:
			elem := reflect.New(v.Type().Elem())
			populate(elem.Elem(), depth+1)
			v.Set(elem)
		case reflect.Slice:
			if v.Type().Elem().Kind() == reflect.Uint8 {
				v.SetBytes([]byte("raw-bytes"))
				return
			}
			sl := reflect.MakeSlice(v.Type(), 1, 1)
			populate(sl.Index(0), depth+1)
			v.Set(sl)
		case reflect.Array:
			for i := 0; i < v.Len(); i++ {
				populate(v.Index(i), depth+1)
			}
		case reflect.Map:
			if v.Type().Key().Kind() != reflect.String {
				return
			}
			m := reflect.MakeMapWithSize(v.Type(), 1)
			elem := reflect.New(v.Type().Elem()).Elem()
			populate(elem, depth+1)
			keyVal := reflect.New(v.Type().Key()).Elem()
			keyVal.SetString("k1")
			m.SetMapIndex(keyVal, elem)
			v.Set(m)
		case reflect.Struct:
			tpe := v.Type()
			for i := 0; i < tpe.NumField(); i++ {
				sf := tpe.Field(i)
				if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("yaml")
				if tag == "-" {
					continue
				}
				// Skip interface-typed fields (wire-protocol concrete messages
				// are covered by dedicated per-kind parity tests).
				if sf.Type.Kind() == reflect.Interface {
					continue
				}
				// Skip fields that intentionally delegate non-empty values to
				// yaml.v3 (StreamBody, Fault, Raw, Assertions, Objects).
				if sf.Name == "StreamBody" || sf.Name == "Fault" || sf.Name == "Raw" || sf.Name == "Assertions" || sf.Name == "Objects" {
					continue
				}
				populate(v.Field(i), depth+1)
			}
		}
	}

	mysqlSpec := &mysql.Spec{}
	mongoSpec := &models.MongoSpec{}
	pg2Spec := &postgres.Spec{}
	specs := []struct {
		kind  models.Kind
		spec  any
		setup func()
	}{
		{models.HTTP, &models.HTTPSchema{}, nil},
		{models.HTTP2, &models.HTTP2Schema{}, nil},
		{models.GRPC_EXPORT, &models.GrpcSpec{}, nil},
		{models.DNS, &models.DNSSchema{}, nil},
		{models.GENERIC, &models.GenericSchema{}, nil},
		{models.MySQL, mysqlSpec, func() {
			// Wire-message payload decoding is covered by MySQL parity tests;
			// clear Requests/Response after reflection checks the Spec fields
			// so unknown packet_type "val-str" does not trigger fallback.
			mysqlSpec.Requests = nil
			mysqlSpec.Response = nil
		}},
		{models.Mongo, mongoSpec, func() {
			mongoSpec.Requests = nil
			mongoSpec.Response = nil
		}},
		{models.PostgresV2, pg2Spec, func() {
			pg2Spec.Requests = nil
			pg2Spec.Response = nil
		}},
	}

	for _, tc := range specs {
		t.Run(string(tc.kind), func(t *testing.T) {
			populate(reflect.ValueOf(tc.spec).Elem(), 0)
			if tc.setup != nil {
				tc.setup()
			}
			// Keep metadata type valid and avoid streaming/unknown fields.
			var specNode yamlLib.Node
			if err := specNode.Encode(tc.spec); err != nil {
				t.Fatalf("encode spec: %v", err)
			}
			doc := yaml.NetworkTrafficDoc{
				Version:      models.GetVersion(),
				Kind:         tc.kind,
				Name:         "mock-reflect-" + string(tc.kind),
				Spec:         specNode,
				ConnectionID: "conn-1",
				Start:        at.Format(time.RFC3339Nano),
				Origin:       &models.Origin{Clock: "proxy:1"},
			}
			raw, err := yamlLib.Marshal(&doc)
			if err != nil {
				t.Fatalf("marshal doc: %v", err)
			}
			gotMocks, gotName, gotKind, handled, gotErr := decodeYAMLDocInPlace(raw, zap.NewNop(), false)
			if !handled || gotErr != nil {
				t.Fatalf("%s: expected handled=true err=nil, got handled=%v err=%v\nYAML:\n%s", tc.kind, handled, gotErr, string(raw))
			}
			wantMocks, wantName, wantKind, wantErr := decodeDocLegacy(raw, zap.NewNop(), false)
			if wantErr != nil {
				t.Fatalf("%s: legacy decode error: %v", tc.kind, wantErr)
			}
			if gotName != wantName || gotKind != wantKind {
				t.Fatalf("%s: header mismatch got (%q,%q) want (%q,%q)", tc.kind, gotName, gotKind, wantName, wantKind)
			}
			if !reflect.DeepEqual(gotMocks, wantMocks) {
				t.Fatalf("%s: decoded mock mismatch vs yaml.v3:\ngot:  %#v\nwant: %#v", tc.kind, gotMocks, wantMocks)
			}
		})
	}
}

// TestYAMLStreamFastScanParity exercises large block, double-quoted,
// single-quoted, and plain scalars crossing multiple 8 KiB yamlstream buffers
// (including escapes, quotes, colons, flow delimiters, and multibyte UTF-8)
// and verifies byte-for-byte parity with yaml.v3.
func TestYAMLStreamFastScanParity(t *testing.T) {
	at := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	blockBody := strings.Repeat("line-0123456789-abcdef: [x,y] {a:b} \u00e9\u65e5\n", 1200) // ~45 KiB
	quotedBody := strings.Repeat(`{"key":"value with \"quotes\" and \\slash\\ and \t tab \u2713"},`, 600)
	singleBody := strings.Repeat("it''s a single-quoted 'chunk' with colons: and spaces ", 600)
	plainBody := strings.Repeat("plain-token-0123456789-abcdef_", 500) // ~15 KiB plain scalar

	for _, tc := range []struct {
		name string
		body string
	}{
		{"block_45k", blockBody},
		{"double_quoted_40k", quotedBody},
		{"single_quoted_32k", singleBody},
		{"plain_15k", plainBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "mock-" + tc.name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks"},
					HTTPReq: &models.HTTPReq{
						Method:     "POST",
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        "http://api.local/v1/items?a=1&b=2",
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       tc.body,
						Timestamp:  at,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/plain"},
						Body:       tc.body,
						Timestamp:  at,
					},
					ReqTimestampMock: at,
					ResTimestampMock: at,
				},
			}
			doc, err := EncodeMock(m, zap.NewNop())
			if err != nil {
				t.Fatalf("EncodeMock: %v", err)
			}
			raw, err := yamlLib.Marshal(doc)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			gotMocks, _, _, handled, gotErr := decodeYAMLDocInPlace(raw, zap.NewNop(), false)
			if !handled || gotErr != nil {
				t.Fatalf("in-place decode: handled=%v err=%v", handled, gotErr)
			}
			wantMocks, _, _, wantErr := decodeDocLegacy(raw, zap.NewNop(), false)
			if wantErr != nil {
				t.Fatalf("legacy decode: %v", wantErr)
			}
			if !reflect.DeepEqual(gotMocks, wantMocks) {
				t.Fatalf("decoded mock mismatch for %s", tc.name)
			}
		})
	}
}

func TestDecodeYAMLDocToNetworkTrafficDocParity(t *testing.T) {
	at := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	in := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "pg-parity-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "class": "APP"},
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Class:         "APP",
					Lifetime:      "perTest",
					SQLAstHash:    "sha256:abcd",
					SQLNormalized: "SELECT id, score, active, note, payload, raw_bin, created_at FROM orders WHERE id = $1",
					ParamOIDs:     []uint32{20},
					InvocationID:  "0:1",
					BindValues:    models.PostgresV3Cells{models.NewValueCell(int64(42))},
					BindFormats:   []int{1},
					ResultFormats: []int{0, 0, 0, 0, 0, 1, 0},
					Response: &models.PostgresV3Response{
						RowDescription: []models.PostgresV3ColumnDescriptor{
							{Name: "id", TypeOID: 20, TypeSize: 8, TypeMod: -1},
							{Name: "score", TypeOID: 701, TypeSize: 8, TypeMod: -1},
							{Name: "active", TypeOID: 16, TypeSize: 1, TypeMod: -1},
							{Name: "note", TypeOID: 25, TypeSize: -1, TypeMod: -1},
							{Name: "payload", TypeOID: 25, TypeSize: -1, TypeMod: -1},
							{Name: "raw_bin", TypeOID: 17, TypeSize: -1, TypeMod: -1},
							{Name: "created_at", TypeOID: 1184, TypeSize: 8, TypeMod: -1},
						},
						Rows: []models.PostgresV3Cells{{
							models.NewValueCell(int64(42)),
							models.NewValueCell(float64(3.25)),
							models.NewValueCell(true),
							{},
							models.NewValueCell(`{"hello":"world"}`),
							models.NewValueCell([]byte{0xde, 0xad, 0xbe, 0xef}),
							models.NewValueCell(at),
						}},
						CommandComplete: "SELECT 1",
					},
				},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at,
		},
	}

	doc, err := EncodeMock(in, zap.NewNop())
	if err != nil {
		t.Fatalf("EncodeMock: %v", err)
	}
	pgYAML, err := yamlLib.Marshal(doc)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}

	fastDoc, ok := decodeYAMLDocToNetworkTrafficDoc(pgYAML)
	if !ok || fastDoc == nil {
		t.Fatalf("expected decodeYAMLDocToNetworkTrafficDoc ok=true for PostgresV3")
	}
	gotMocks, err := decodeMocks([]*yaml.NetworkTrafficDoc{fastDoc}, zap.NewNop(), false)
	if err != nil {
		t.Fatalf("decodeMocks(fastDoc): %v", err)
	}
	wantMocks, _, _, err := decodeDocLegacy(pgYAML, zap.NewNop(), false)
	if err != nil {
		t.Fatalf("decodeDocLegacy: %v", err)
	}
	if !reflect.DeepEqual(gotMocks, wantMocks) {
		t.Fatalf("PostgresV3 decode mismatch:\ngot:  %#v\nwant: %#v", gotMocks, wantMocks)
	}
	// Verify plain integer cell retained exact int64 Go type (not widened/narrowed to int).
	if _, ok := gotMocks[0].Spec.PostgresV3.Query.BindValues[0].Value.(int64); !ok {
		t.Fatalf("BindValues[0] type = %T, want int64", gotMocks[0].Spec.PostgresV3.Query.BindValues[0].Value)
	}
	if _, ok := gotMocks[0].Spec.PostgresV3.Query.Response.Rows[0][0].Value.(int64); !ok {
		t.Fatalf("Rows[0][0] type = %T, want int64", gotMocks[0].Spec.PostgresV3.Query.Response.Rows[0][0].Value)
	}

	// Duplicate keys inside spec must return ok=false so yaml.v3 raises its error.
	dupSpec := "version: api.keploy.io/v1beta1\nkind: PostgresV3\nname: pg-dup\nspec:\n  postgresV3:\n    type: query\n    type: session\n"
	if _, ok := decodeYAMLDocToNetworkTrafficDoc([]byte(dupSpec)); ok {
		t.Fatalf("expected duplicate spec key to fall back to yaml.v3")
	}
}

func TestMockReaderBorrowedUTF8OffsetsAndLongLines(t *testing.T) {
	dir := t.TempDir()
	// Long line > 256 KiB (exceeds bufio.Reader buffer) + multibyte UTF-8 characters.
	longVal := strings.Repeat("\u65e5\u672c\u8a9e\u2713\u00e9", 40000) // ~440 KiB UTF-8, ~200K runes
	doc1 := fmt.Sprintf("version: api.keploy.io/v1beta1\nkind: Http\nname: mock-0\nspec:\n  req:\n    body: %q\n", longVal)
	doc2 := "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-1\nspec:\n  req:\n    body: short-\u2713\n"
	content := "# header comment\n" + doc1 + "---\n" + doc2

	path := filepath.Join(dir, "mocks.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := yaml.NewMockReaderF(context.Background(), zap.NewNop(), dir, "mocks", yaml.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	want := []string{doc1, doc2}
	for i, w := range want {
		got, err := r.ReadNextDocumentBorrowed()
		if err != nil {
			t.Fatalf("doc %d: %v", i, err)
		}
		if string(got) != w {
			t.Fatalf("doc %d length = %d, want %d", i, len(got), len(w))
		}
		off := r.DocOffset()
		if gotSlice := content[off : off+int64(len(got))]; gotSlice != w {
			t.Fatalf("doc %d: byte offset %d mismatch", i, off)
		}
	}
	if _, err := r.ReadNextDocumentBorrowed(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

// TestIndexTestSetMocksInPlaceHeapBound verifies that indexing a ~24 MiB YAML
// mock file via IndexTestSetMocks (MockReader borrowed buffer + one-pass
// decodeYAMLDocInPlace + LeavePayloadOnDisk) keeps live heap bounded well below
// the raw file size, rather than retaining decoded payloads or yaml.Node trees.
func TestIndexTestSetMocksInPlaceHeapBound(t *testing.T) {
	dir := t.TempDir()
	set := "set-heap"
	setDir := filepath.Join(dir, set)
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const (
		numMocks = 500
		bodySize = 48 << 10 // 48 KiB per mock -> ~24 MiB YAML file
	)
	body := strings.Repeat("abcdefghij0123456789", bodySize/20)
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)

	var f bytes.Buffer
	for i := 0; i < numMocks; i++ {
		if i > 0 {
			f.WriteString("---\n")
		}
		fmt.Fprintf(&f, "version: api.keploy.io/v1beta1\nkind: Http\nname: mock-%d\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: POST\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local/items/%d\n    header:\n      Content-Type: application/json\n    body: %q\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: application/json\n    body: %q\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
			i, i, "req", at.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano),
			body, at.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano),
			at.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano),
			at.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano),
		)
	}
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), f.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	// Release builder buffer before taking baseline heap snapshot.
	f = bytes.Buffer{}

	ys := New(zap.NewNop(), dir, "mocks")
	ys.NoIndexCache = true

	before := heapbound.Sample()
	setMocks, err := ys.IndexTestSetMocks(context.Background(), set, models.BaseTime, time.Now(), nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks: %v", err)
	}
	after := heapbound.Sample()

	allIndexed := append(append([]*models.Mock(nil), setMocks.Filtered...), setMocks.Unfiltered...)
	if len(allIndexed) != numMocks {
		t.Fatalf("indexed %d mocks (filtered=%d unfiltered=%d), want %d", len(allIndexed), len(setMocks.Filtered), len(setMocks.Unfiltered), numMocks)
	}
	for _, m := range allIndexed {
		if !m.PayloadOnDisk() {
			t.Fatalf("mock %q payload not left on disk", m.Name)
		}
	}

	t.Logf("IndexTestSetMocks 24MiB YAML: live_delta=%s large_delta=%s (before=%s after=%s)",
		heapbound.FormatBytes(heapbound.Delta(before.LiveBytes, after.LiveBytes)),
		heapbound.FormatBytes(heapbound.Delta(before.LargeLiveBytes, after.LargeLiveBytes)),
		heapbound.FormatBytes(before.LiveBytes),
		heapbound.FormatBytes(after.LiveBytes))

	// Raw file is ~24 MiB; indexed entries hold no bodies and must stay well
	// under 12 MiB live heap delta (and large-object live delta < 4 MiB).
	heapbound.AssertDelta(t, "IndexTestSetMocks 24MiB YAML", before.LiveBytes, after.LiveBytes, 12<<20)
	heapbound.AssertDelta(t, "IndexTestSetMocks 24MiB YAML large objects", before.LargeLiveBytes, after.LargeLiveBytes, 4<<20)

	// Spot-check round-trip reload via PayloadSource.LoadPayloadBatch.
	resolved, readBack, err := models.WithPayloads(context.Background(), allIndexed[:5])
	if err != nil {
		t.Fatalf("WithPayloads: %v", err)
	}
	if readBack != 5 || len(resolved) != 5 {
		t.Fatalf("WithPayloads readBack=%d len=%d, want 5", readBack, len(resolved))
	}
	for i, m := range resolved {
		if m.Spec.HTTPResp == nil || m.Spec.HTTPResp.Body != body {
			t.Fatalf("reloaded mock %d body mismatch", i)
		}
	}
}

// -- Before / After Benchmarks (-benchmem) ------------------------------------

func benchmarkDecodePair(b *testing.B, raw []byte) {
	nop := zap.NewNop()
	b.Run("Legacy", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(raw)))
		for i := 0; i < b.N; i++ {
			mocks, _, _, err := decodeDocLegacy(raw, nop, false)
			if err != nil || len(mocks) != 1 {
				b.Fatalf("legacy decode: mocks=%d err=%v", len(mocks), err)
			}
		}
	})
	b.Run("InPlace", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(raw)))
		for i := 0; i < b.N; i++ {
			mocks, _, _, handled, err := decodeYAMLDocInPlace(raw, nop, false)
			if err != nil || !handled || len(mocks) != 1 {
				b.Fatalf("in-place decode: handled=%v mocks=%d err=%v", handled, len(mocks), err)
			}
		}
	})
}

func BenchmarkDecodeYAMLDoc_HTTP(b *testing.B) {
	at := time.Date(2026, 10, 12, 9, 15, 30, 0, time.UTC)
	body := strings.Repeat(`{"id":12345,"name":"widget","active":true},`, 250) // ~11 KiB
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mock-http-bench",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method:     "POST",
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://orders.shop/v1/batch",
				Header:     map[string]string{"Content-Type": "application/json", "Accept": "application/json", "X-Request-Id": "req-999"},
				Body:       `{"limit":250}`,
				Timestamp:  at,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store"},
				Body:       "[" + body + "]",
				Timestamp:  at,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at,
		},
	}
	doc, err := EncodeMock(m, zap.NewNop())
	if err != nil {
		b.Fatal(err)
	}
	raw, err := yamlLib.Marshal(&doc)
	if err != nil {
		b.Fatal(err)
	}
	benchmarkDecodePair(b, raw)
}

func BenchmarkDecodeYAMLDoc_MySQL(b *testing.B) {
	// Production-shape 20-row TextResultSet from testdata/mysql_capture_starved_mocks.yaml.
	reader, err := yaml.NewMockReaderF(context.Background(), zap.NewNop(), "testdata", "mysql_capture_starved_mocks", yaml.FormatYAML)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	var rowsRaw []byte
	for {
		raw, err := reader.ReadNextDocument()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			b.Fatal(err)
		}
		if bytes.Contains(raw, []byte("TextResultSet")) {
			rowsRaw = raw
			break
		}
	}
	if len(rowsRaw) == 0 {
		b.Fatal("TextResultSet doc not found in testdata/mysql_capture_starved_mocks.yaml")
	}
	benchmarkDecodePair(b, rowsRaw)
}

func BenchmarkDecodeYAMLDoc_Mongo(b *testing.B) {
	at := time.Date(2026, 10, 12, 9, 15, 30, 0, time.UTC)
	docStr := strings.Repeat(`{"k":"value","n":42},`, 100)
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "mock-mongo-bench",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			MongoRequests: []models.MongoRequest{
				{
					Header:  &models.MongoHeader{Length: 100, RequestID: 1, Opcode: wiremessage.OpMsg},
					Message: &models.MongoOpMessage{FlagBits: 0, Sections: []string{`{find: "items", limit: 100}`}},
				},
			},
			MongoResponses: []models.MongoResponse{
				{
					Header:  &models.MongoHeader{Length: 4096, RequestID: 2, ResponseTo: 1, Opcode: wiremessage.OpMsg},
					Message: &models.MongoOpMessage{FlagBits: 0, Sections: []string{"{ok: 1, batch: [" + docStr + "]}"}},
				},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at,
		},
	}
	doc, err := EncodeMock(m, zap.NewNop())
	if err != nil {
		b.Fatal(err)
	}
	raw, err := yamlLib.Marshal(&doc)
	if err != nil {
		b.Fatal(err)
	}
	benchmarkDecodePair(b, raw)
}

func BenchmarkDecodeYAMLDoc_PostgresV2(b *testing.B) {
	at := time.Date(2026, 10, 12, 9, 15, 30, 0, time.UTC)
	pkts := make([]postgres.Packet, 20)
	for i := range pkts {
		pkts[i] = postgres.Packet{
			Header:  &postgres.PacketInfo{Header: &postgres.Header{PayloadLength: 64, PacketID: "D"}, Type: "DataRow"},
			Message: map[string]any{"row": i, "name": "item-value", "ok": true, "score": 98.5},
		}
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV2,
		Name:    "mock-pg2-bench",
		Spec: models.MockSpec{
			Metadata:            map[string]string{"type": "mocks"},
			PostgresRequestsV2:  []postgres.Request{{PacketBundle: postgres.PacketBundle{Packets: pkts[:1]}}},
			PostgresResponsesV2: []postgres.Response{{PacketBundle: postgres.PacketBundle{Packets: pkts}}},
			ReqTimestampMock:    at,
			ResTimestampMock:    at,
		},
	}
	doc, err := EncodeMock(m, zap.NewNop())
	if err != nil {
		b.Fatal(err)
	}
	raw, err := yamlLib.Marshal(&doc)
	if err != nil {
		b.Fatal(err)
	}
	benchmarkDecodePair(b, raw)
}

// TestDecodeYAMLDocInPlace_StreamedHTTPBodies verifies that SSE and raw
// streaming HTTP response bodies decode in place without fallback and match
// yaml.v3 DecodeMocks identically.
func TestDecodeYAMLDocInPlace_StreamedHTTPBodies(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "sse-frames-header-before-body",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-1
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    header:
      Accept: text/event-stream
    body: ""
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: 2026-10-12T10:00:00.1Z
        data:
          event: update
          id: "1"
          data: '{"seq":1}'
      - ts: 2026-10-12T10:00:00.2Z
        data:
          event: update
          data: line-a
          data: line-b
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`,
		},
		{
			name: "sse-frames-body-before-header",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-2
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    body:
      - ts: 2026-10-12T10:00:00.1Z
        data:
          data: hello
    header:
      Content-Type: text/event-stream; charset=utf-8
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`,
		},
		{
			name: "raw-ndjson-scalar-data",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-ndjson-1
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/stream
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: application/x-ndjson
    body:
      - ts: 2026-10-12T10:00:00.1Z
        data: '{"chunk":1}'
      - ts: 2026-10-12T10:00:00.2Z
        data:
          raw: '{"chunk":2}'
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`,
		},
		{
			name: "lowercase-t-chunk-ts-parity",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-lower-t
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: 2026-10-12t10:00:00Z
        data:
          data: lower-t
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`,
		},
		{
			name: "zero-time-with-offset-chunk-ts-parity",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-zero-ts
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: 0001-01-01T00:00:00+00:00
        data:
          data: zero-offset
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`,
		},
		{
			name: "single-digit-hour-chunk-ts-parity",
			raw: `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-1digit-hour
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: 2026-10-12T9:00:00Z
        data:
          data: one-digit-hour
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, _, handled, err := decodeYAMLDocInPlace([]byte(tc.raw), zap.NewNop(), false)
			if err != nil {
				t.Fatalf("decodeYAMLDocInPlace: %v", err)
			}
			if !handled {
				t.Fatalf("expected streamed HTTP body %s to decode in place without fallback", tc.name)
			}
			var doc yaml.NetworkTrafficDoc
			if err := yamlLib.Unmarshal([]byte(tc.raw), &doc); err != nil {
				t.Fatalf("yaml.v3 Unmarshal: %v", err)
			}
			want, err := decodeMocks([]*yaml.NetworkTrafficDoc{&doc}, zap.NewNop(), false)
			if err != nil {
				t.Fatalf("decodeMocks: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("streamed HTTP mismatch:\ngot:  %#v\nwant: %#v", got[0].Spec.HTTPResp, want[0].Spec.HTTPResp)
			}
			if tc.name == "lowercase-t-chunk-ts-parity" && !got[0].Spec.HTTPResp.StreamBody[0].TS.IsZero() {
				t.Fatalf("expected lowercase-t chunk TS to be zero, got %v", got[0].Spec.HTTPResp.StreamBody[0].TS)
			}
			if tc.name == "zero-time-with-offset-chunk-ts-parity" && got[0].Spec.HTTPResp.StreamBody[0].TS != (time.Time{}) {
				t.Fatalf("expected zero-time chunk TS to equal time.Time{}, got %#v", got[0].Spec.HTTPResp.StreamBody[0].TS)
			}
		})
	}

	t.Run("duplicate-ts-and-data-fallback", func(t *testing.T) {
		dupTSRaw := `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-dup-ts
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: 2026-10-12T10:00:00.1Z
        ts: 0001-01-01T00:00:00+00:00
        data:
          data: dup-ts
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`
		_, _, _, handled, err := decodeYAMLDocInPlace([]byte(dupTSRaw), zap.NewNop(), false)
		if err != nil {
			t.Fatalf("decodeYAMLDocInPlace duplicate ts unexpected err: %v", err)
		}
		if handled {
			t.Fatal("expected duplicate ts key in stream chunk to fall back to yaml.v3")
		}
		var doc yaml.NetworkTrafficDoc
		if err := yamlLib.Unmarshal([]byte(dupTSRaw), &doc); err != nil {
			t.Fatalf("yaml.v3 Unmarshal duplicate ts: %v", err)
		}
		want, err := decodeMocks([]*yaml.NetworkTrafficDoc{&doc}, zap.NewNop(), false)
		if err != nil {
			t.Fatalf("decodeMocks duplicate ts: %v", err)
		}
		expectedTS, _ := time.Parse(time.RFC3339Nano, "2026-10-12T10:00:00.1Z")
		if !want[0].Spec.HTTPResp.StreamBody[0].TS.Equal(expectedTS) {
			t.Fatalf("expected fallback duplicate ts to keep first non-zero ts %v, got %v", expectedTS, want[0].Spec.HTTPResp.StreamBody[0].TS)
		}

		dupDataRaw := `version: api.keploy.io/v1beta1
kind: Http
name: mock-sse-dup-data
spec:
  metadata:
    type: mocks
  req:
    method: GET
    proto_major: 1
    proto_minor: 1
    url: http://api.local/events
    timestamp: 2026-10-12T10:00:00Z
  resp:
    status_code: 200
    header:
      Content-Type: text/event-stream
    body:
      - ts: 2026-10-12T10:00:00.1Z
        data:
          data: first
        data:
          data: second
    timestamp: 2026-10-12T10:00:00.3Z
  reqTimestampMock: 2026-10-12T10:00:00Z
  resTimestampMock: 2026-10-12T10:00:00.3Z
`
		_, _, _, handled, err = decodeYAMLDocInPlace([]byte(dupDataRaw), zap.NewNop(), false)
		if err != nil {
			t.Fatalf("decodeYAMLDocInPlace duplicate data unexpected err: %v", err)
		}
		if handled {
			t.Fatal("expected duplicate data key in stream chunk to fall back to yaml.v3")
		}
	})
}

// TestDecodeYAMLDocInPlace_MySQLPlainDates verifies that MySQL TextResultSet
// rows containing YAML plain dates and space-separated datetimes decode in
// place without late fallback and match yaml.v3 DecodeMocks identically.
func TestDecodeYAMLDocInPlace_MySQLPlainDates(t *testing.T) {
	raw := `version: api.keploy.io/v1beta1
kind: MySQL
name: mock-mysql-dates
spec:
  metadata:
    type: mocks
    operation: COM_QUERY
  requests:
    - header:
        header:
          payload_length: 20
          sequence_id: 0
        packet_type: COM_QUERY
      message:
        command: 3
        query: SELECT d FROM events
  responses:
    - header:
        header:
          payload_length: 1
          sequence_id: 1
        packet_type: TextResultSet
      message:
        columnCount: 10
        rows:
          - header:
              payload_length: 120
              sequence_id: 2
            values:
              - type: 10
                name: d1
                value: 2026-10-12
              - type: 10
                name: d2
                value: 2026-1-2
              - type: 12
                name: d3
                value: 2026-10-12 10:20:30
              - type: 12
                name: d4
                value: 2026-10-12 10:20:30.123456
              - type: 12
                name: d5
                value: 2026-10-12t10:20:30Z
              - type: 253
                name: d6
                value: 2026-02-30
              - type: 253
                name: d7
                value: 2026-not-a-date
              - type: 10
                name: d8
                value: 0000-01-01
              - type: 10
                name: d9
                value: 2024-02-29
              - type: 253
                name: d10
                value: 2023-02-29
  reqtimestampmock: 2026-10-12T10:00:00Z
  restimestampmock: 2026-10-12T10:00:01Z
`
	got, _, _, handled, err := decodeYAMLDocInPlace([]byte(raw), zap.NewNop(), false)
	if err != nil {
		t.Fatalf("decodeYAMLDocInPlace: %v", err)
	}
	if !handled {
		t.Fatal("expected MySQL mock with plain dates to decode in place without fallback")
	}
	rs, ok := got[0].Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
	if !ok || rs == nil || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 10 {
		t.Fatalf("unexpected decoded MySQL TextResultSet: %#v", got[0].Spec.MySQLResponses[0].Message)
	}
	if _, ok := rs.Rows[0].Values[0].Value.(time.Time); !ok {
		t.Fatalf("expected plain date d1 to decode as time.Time, got %T", rs.Rows[0].Values[0].Value)
	}
	var doc yaml.NetworkTrafficDoc
	if err := yamlLib.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("yaml.v3 Unmarshal: %v", err)
	}
	want, err := decodeMocks([]*yaml.NetworkTrafficDoc{&doc}, zap.NewNop(), false)
	if err != nil {
		t.Fatalf("decodeMocks: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MySQL plain-date mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}
}
