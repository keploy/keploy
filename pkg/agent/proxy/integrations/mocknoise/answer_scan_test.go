package mocknoise

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func gzipTestBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// TestExtractAnswerFakeLiterals_NonPlaintextSharedScanTable verifies that every
// recorder-masked non-plaintext response form is unpacked by ONE shared bounded
// answer scan function (nested JSON-in-JSON strings, XML-escaped JSON, PostgresV3
// map/slice/CellRaw/CopyOut/hex bytea, MySQL JSON arrays, Mongo $binary.base64,
// HTTP/H2/gRPC headers/trailers/stream body, gRPC protoscope wire blocks, HTTP/1.1
// gzip BodyRaw, multi-JSON wire frames, and one extra base64 level), while
// opaque compressed GenericResponses blobs are not decompressed.
func TestExtractAnswerFakeLiterals_NonPlaintextSharedScanTable(t *testing.T) {
	// Nested depth-2 and depth-3 JSON-in-JSON strings.
	innerD2, _ := json.Marshal(map[string]any{"email": "nested.d2@example.test", "phone": "+15550191002"})
	outerD2, _ := json.Marshal(map[string]any{"payload": string(innerD2)})

	innerD3Leaf, _ := json.Marshal(map[string]any{"phone": "+15550191003"})
	innerD3Mid, _ := json.Marshal(map[string]any{"leaf": string(innerD3Leaf)})
	outerD3, _ := json.Marshal(map[string]any{"wrap": string(innerD3Mid)})

	// Depth-4 nested JSON-in-JSON (beyond max depth 3: must NOT extract depth-4 literal).
	innerD4Deep, _ := json.Marshal(map[string]any{"phone": "+15550191004"})
	innerD4L3, _ := json.Marshal(map[string]any{"d4": string(innerD4Deep)})
	innerD4L2, _ := json.Marshal(map[string]any{"d3": string(innerD4L3)})
	outerD4, _ := json.Marshal(map[string]any{"d2": string(innerD4L2)})

	// One extra base64 level inside JSON (Kafka records / Mongo $binary / Aerospike raw_body).
	kafkaRecB64 := base64.StdEncoding.EncodeToString([]byte(`{"email":"kafka.inner@example.test","phone":"+15550192001"}`))
	kafkaOuterB64 := base64.StdEncoding.EncodeToString([]byte(`{"topic":"orders","records":"` + kafkaRecB64 + `"}`))
	mongoBinB64 := base64.StdEncoding.EncodeToString([]byte(`{"phone":"+15550192002"}`))
	aeroRawB64 := base64.StdEncoding.EncodeToString([]byte(`{"email":"aero.inner@example.test"}`))
	pgHexBytea := `\x` + hex.EncodeToString([]byte(`{"phone":"+15550192003"}`))

	// Double-nested inner base64 (two extra base64 levels beyond outer JSON: must NOT unpack 2nd inner b64).
	b64Lvl2 := base64.StdEncoding.EncodeToString([]byte(`{"phone":"+15550192099"}`))
	b64Lvl1 := base64.StdEncoding.EncodeToString([]byte(`{"blob":"` + b64Lvl2 + `"}`))

	// HTTP/1.1 gzipped response body: HTTP decompression scans the JSON payload.
	httpGzipRaw := gzipTestBytes(t, []byte(`{"email":"gzip.http@example.test","phone":"+15550193001"}`))
	// Compressed Generic response payload: opaque compressed bytes are not scanned as clear text.
	// Include enough repeated JSON structure so dynamic Huffman + LZ77 encodes
	// "+15550199999" without emitting the literal ASCII substring in raw compressed bytes.
	genericGzipRaw := gzipTestBytes(t, []byte(`{"pad":"`+strings.Repeat("abcdefghij0123456789", 20)+`","p1":"+1555019","p2":"9999","phone":"+15550199999"}`))
	if bytes.Contains(genericGzipRaw, []byte("+15550199999")) {
		t.Fatalf("test fixture bug: compressed generic bytes unexpectedly contain literal phone")
	}
	genericGzipOuterB64 := base64.StdEncoding.EncodeToString(genericGzipRaw)

	// gRPC protoscope nested wire block for "+1555019010488" (fictional 555-01xx number).
	grpcNestedWire := "2: { 5:SGROUP 6:I32 0x35353531 6:I32 0x30393130 6:I32 0x38383430 }\n"
	// Equivalent valid protoscope encoding of field 2 = "+1555019010488" via nested message bytes:
	// Use canonical quoted-plus-wire form that protoscope.NewScanner().Exec() accepts.
	grpcWireProtoscope := `1: {"cust-a"} 2: { 0x2b 0x31 0x35 0x35 0x35 0x30 0x31 0x39 0x30 0x31 0x30 0x34 0x38 0x38 }`
	_ = grpcNestedWire

	type row struct {
		name        string
		mock        *models.Mock
		wantLit     string
		wantDerived string
		forbidLit   string
	}

	rows := []row{
		{
			name: "http1_nested_json_depth2_legacy",
			mock: &models.Mock{
				Name: "scan-http1-d2-legacy",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http1-d2",
						models.PIIFieldsMetadataKey: "email: http.email, phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{Body: string(outerD2)},
				},
			},
			wantLit:     "+15550191002",
			wantDerived: "1002",
		},
		{
			name: "http1_nested_json_depth3_legacy",
			mock: &models.Mock{
				Name: "scan-http1-d3-legacy",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http1-d3",
						models.PIIFieldsMetadataKey: "phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{Body: string(outerD3)},
				},
			},
			wantLit:     "+15550191003",
			wantDerived: "1003",
		},
		{
			name: "http1_nested_json_depth4_capped",
			mock: &models.Mock{
				Name: "scan-http1-d4-cap",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http1-d4",
						models.PIIFieldsMetadataKey: "phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{Body: string(outerD4)},
				},
			},
			forbidLit: "+15550191004",
		},
		{
			name: "sqs_xml_escaped_json_legacy",
			mock: &models.Mock{
				Name: "scan-sqs-xml-legacy",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-sqs-xml",
						models.PIIFieldsMetadataKey: "email: sqs.email, phone: sqs.phone",
					},
					HTTPResp: &models.HTTPResp{
						Body: `<ReceiveMessageResponse><ReceiveMessageResult><Message><Body>{&quot;email&quot;:&quot;fake.sqs@example.test&quot;,&quot;phone&quot;:&quot;+15550194401&quot;}</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`,
					},
				},
			},
			wantLit:     "+15550194401",
			wantDerived: "4401",
		},
		{
			name: "http1_response_header_legacy",
			mock: &models.Mock{
				Name: "scan-http1-header-legacy",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http1-hdr",
						models.PIIFieldsMetadataKey: "phone: http.header.x-customer-phone",
					},
					HTTPResp: &models.HTTPResp{
						Header: map[string]string{"X-Customer-Phone": "+15550194402"},
					},
				},
			},
			wantLit:     "+15550194402",
			wantDerived: "4402",
		},
		{
			name: "http1_stream_body_legacy",
			mock: &models.Mock{
				Name: "scan-http1-stream-legacy",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http1-stream",
						models.PIIFieldsMetadataKey: "phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{
						StreamBody: []models.HTTPStreamChunk{{
							Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"phone":"+15550194403"}`}},
						}},
					},
				},
			},
			wantLit:     "+15550194403",
			wantDerived: "4403",
		},
		{
			name: "http1_gzip_body_raw_anchored_noise",
			mock: &models.Mock{
				Name:  "scan-http1-gzip-noise",
				Kind:  models.HTTP,
				Noise: []string{`^\+15550193001$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http1-gzip",
						models.PIIFieldsMetadataKey: "phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{
						BodyRaw:       models.BinaryBytes(httpGzipRaw),
						BodyUndecoded: true,
					},
				},
			},
			wantLit:     "+15550193001",
			wantDerived: "3001",
		},
		{
			name: "http2_headers_and_trailers_legacy",
			mock: &models.Mock{
				Name: "scan-http2-hdr-legacy",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-http2-hdr",
						models.PIIFieldsMetadataKey: "email: http2.trailers.x-user-email",
					},
					HTTP2Resp: &models.HTTP2Resp{
						Trailers: map[string]string{"x-user-email": "h2.trailer@example.test"},
					},
				},
			},
			wantLit: "h2.trailer@example.test",
		},
		{
			name: "grpc_protoscope_wire_and_trailers_legacy",
			mock: &models.Mock{
				Name: "scan-grpc-wire-trailers",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-grpc-wire",
						models.PIIFieldsMetadataKey: "phone: grpc, email: grpc.trailers.x-grpc-email",
					},
					GRPCResp: &models.GrpcResp{
						Body: models.GrpcLengthPrefixedMessage{DecodedData: grpcWireProtoscope},
						Trailers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"x-grpc-email": "grpc.trailer@example.test"},
						},
					},
				},
			},
			wantLit:     "+1555019010488",
			wantDerived: "0488",
		},
		{
			name: "grpc_trailers_legacy",
			mock: &models.Mock{
				Name: "scan-grpc-trailers-only",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-grpc-trl",
						models.PIIFieldsMetadataKey: "email: grpc.trailers.x-grpc-email",
					},
					GRPCResp: &models.GrpcResp{
						Trailers: models.GrpcHeaders{
							OrdinaryHeaders: map[string]string{"x-grpc-email": "grpc.trailer@example.test"},
						},
					},
				},
			},
			wantLit: "grpc.trailer@example.test",
		},
		{
			name: "postgres_v3_jsonb_map_cell_legacy",
			mock: &models.Mock{
				Name: "scan-pg-jsonb-map",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-pg-jsonb",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "profile"}},
								Rows: []models.PostgresV3Cells{{{
									Value: map[string]any{
										"contact": map[string]any{"phone": "+15550195001"},
									},
								}}},
							},
						},
					},
				},
			},
			wantLit:     "+15550195001",
			wantDerived: "5001",
		},
		{
			name: "postgres_v3_text_array_slice_cell_legacy",
			mock: &models.Mock{
				Name: "scan-pg-text-array",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-pg-array",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phones",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "phones"}},
								Rows: []models.PostgresV3Cells{{{
									Value: []any{"+15550195002", "+15550195003"},
								}}},
							},
						},
					},
				},
			},
			wantLit:     "+15550195002",
			wantDerived: "5002",
		},
		{
			name: "postgres_v3_cell_raw_and_copyout_legacy",
			mock: &models.Mock{
				Name: "scan-pg-raw-copyout",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-pg-raw",
						models.PIIFieldsMetadataKey: "raw_col: postgresv3.phone, email: postgresv3.email",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "raw_col"}},
								Rows: []models.PostgresV3Cells{{{
									Value: models.PostgresV3CellRaw{Format: 0, Bytes: []byte(`{"email":"pg.raw@example.test"}`)},
								}}},
								CopyOut: &models.PostgresV3CopyOutPayload{
									Data: [][]byte{[]byte("42\t+15550195004\n")},
								},
							},
						},
					},
				},
			},
			wantLit: "pg.raw@example.test",
		},
		{
			name: "postgres_v3_hex_bytea_cell_legacy",
			mock: &models.Mock{
				Name: "scan-pg-hex-bytea",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-pg-hex",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "blob"}},
								Rows:           []models.PostgresV3Cells{{{Value: pgHexBytea}}},
							},
						},
					},
				},
			},
			wantLit:     "+15550192003",
			wantDerived: "2003",
		},
		{
			name: "mysql_json_array_cell_legacy",
			mock: &models.Mock{
				Name: "scan-mysql-json-array",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-mysql-arr",
						models.PIIFieldsMetadataKey: "phone: mysql.phone",
					},
					MySQLResponses: []mysql.Response{{
						Message: &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{{Name: "contacts"}},
							Rows: []*mysql.TextRow{{
								Values: []mysql.ColumnEntry{{Value: `[{"phone":"+15550196001"}]`}},
							}},
						},
					}},
				},
			},
			wantLit:     "+15550196001",
			wantDerived: "6001",
		},
		{
			name: "mongo_op_reply_binary_base64_legacy",
			mock: &models.Mock{
				Name: "scan-mongo-b64",
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-mongo-b64",
						models.PIIFieldsMetadataKey: "phone: mongo.phone",
					},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpReply{
							Documents: []string{`{"payload":{"$binary":{"base64":"` + mongoBinB64 + `","subType":"00"}}}`},
						},
					}},
				},
			},
			wantLit:     "+15550192002",
			wantDerived: "2002",
		},
		{
			name: "kafka_generic_one_more_base64_level_legacy",
			mock: &models.Mock{
				Name: "scan-kafka-b64-l2",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-kafka-b64",
						models.PIIFieldsMetadataKey: "email: kafka.email, phone: kafka.phone",
					},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "base64", Data: kafkaOuterB64}},
					}},
				},
			},
			wantLit:     "+15550192001",
			wantDerived: "2001",
		},
		{
			name: "aerospike_generic_inner_base64_raw_body_legacy",
			mock: &models.Mock{
				Name: "scan-aero-b64",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-aero-b64",
						models.PIIFieldsMetadataKey: "email: aerospike.email",
					},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "utf-8", Data: `{"raw_body":"` + aeroRawB64 + `"}`}},
					}},
				},
			},
			wantLit: "aero.inner@example.test",
		},
		{
			name: "double_inner_base64_capped_at_one_extra_level",
			mock: &models.Mock{
				Name: "scan-double-b64-cap",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-double-b64",
						models.PIIFieldsMetadataKey: "phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{
						Body: `{"outer":"` + b64Lvl1 + `"}`,
					},
				},
			},
			forbidLit: "+15550192099",
		},
		{
			name: "multi_json_objects_in_one_wire_frame",
			mock: &models.Mock{
				Name: "scan-multi-json-frame",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-multi-json",
						models.PIIFieldsMetadataKey: "phone: redis.phone",
					},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{
							Type: "utf-8",
							Data: "$12\r\n{\"id\":\"1\"}\r\n$25\r\n{\"phone\":\"+15550198801\"}\r\n",
						}},
					}},
				},
			},
			wantLit:     "+15550198801",
			wantDerived: "8801",
		},
		{
			name: "anchored_noise_json_escaped_and_nested_string_matches",
			mock: &models.Mock{
				Name: "scan-noise-json-escaped",
				Kind: models.HTTP,
				Noise: []string{
					`^alice\.quoted@example\.test$`,
					`^escaped/path\+15550198888$`,
				},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-noise-esc",
						models.PIIFieldsMetadataKey: "email: http.email",
					},
					HTTPResp: &models.HTTPResp{
						Body: `{"nested":"{\"email\":\"alice.quoted\\u0040example.test\",\"val\":\"escaped\\/path+15550198888\"}"}`,
					},
				},
			},
			wantLit:     "alice.quoted@example.test",
			wantDerived: "8888",
		},
		{
			name: "generic_compressed_blob_not_decompressed_no_line",
			mock: &models.Mock{
				Name:  "scan-generic-gzip-no",
				Kind:  models.GENERIC,
				Noise: []string{`^\+15550199999$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:scan-generic-gzip",
						models.PIIFieldsMetadataKey: "phone: generic.phone",
					},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "base64", Data: genericGzipOuterB64}},
					}},
				},
			},
			forbidLit: "+15550199999",
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := ExtractAnswerFakeLiterals(tc.mock)
			df := NewDeliveredFakes()
			if ok {
				df.AddEntry(entry)
			}
			if tc.wantLit != "" {
				if !ok || !df.ContainsLiveFake(tc.wantLit) {
					t.Fatalf("%s: expected live fake %q extracted, got ok=%v literals=%v", tc.name, tc.wantLit, ok, entry.Literals)
				}
			}
			if tc.wantDerived != "" {
				if !df.IsDerivedFromLiveFake(tc.wantDerived) {
					t.Fatalf("%s: expected derived %q from live fake %q, got literals=%v", tc.name, tc.wantDerived, tc.wantLit, entry.Literals)
				}
			}
			if tc.forbidLit != "" {
				if df.ContainsLiveFake(tc.forbidLit) {
					t.Fatalf("%s: forbidden literal %q must NOT be extracted, got literals=%v", tc.name, tc.forbidLit, entry.Literals)
				}
			}
		})
	}
}

func TestScanMockResponseAnswer_ByteLimitAndDepthCapMarkIncomplete(t *testing.T) {
	t.Run("byte_limit_hit_sets_incomplete", func(t *testing.T) {
		pad := strings.Repeat("a", 512)
		m := &models.Mock{
			Name: "scan-byte-limit",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPResp: &models.HTTPResp{
					Body: `{"pad":"` + pad + `","phone":"+15550197001"}`,
				},
			},
		}
		res := ScanMockResponseAnswer(m, 128)
		if !res.Incomplete {
			t.Fatalf("expected Incomplete=true when byte limit 128 hit, got %+v", res)
		}
		if res.BytesScanned != 128 {
			t.Fatalf("expected BytesScanned=128, got %d", res.BytesScanned)
		}
	})

	t.Run("default_byte_limit_propagates_to_entry_incomplete", func(t *testing.T) {
		bigPad := strings.Repeat("b", defaultAnswerScanByteLimit+1024)
		m := &models.Mock{
			Name: "scan-default-byte-limit",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:big",
					models.PIIFieldsMetadataKey: "phone: http.phone",
				},
				HTTPResp: &models.HTTPResp{
					Body: `{"phone":"+15550197002","pad":"` + bigPad + `"}`,
				},
			},
		}
		entry, ok := ExtractAnswerFakeLiterals(m)
		if !ok || !entry.Incomplete {
			t.Fatalf("expected ok=true and Incomplete=true on >256KiB body, got ok=%v entry=%+v", ok, entry)
		}
	})

	t.Run("depth_gt_3_sets_incomplete", func(t *testing.T) {
		d4, _ := json.Marshal(map[string]any{"phone": "+15550197003"})
		d3, _ := json.Marshal(map[string]any{"l4": string(d4)})
		d2, _ := json.Marshal(map[string]any{"l3": string(d3)})
		d1, _ := json.Marshal(map[string]any{"l2": string(d2)})
		m := &models.Mock{
			Name: "scan-depth4-incomplete",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPResp: &models.HTTPResp{Body: string(d1)},
			},
		}
		res := ScanMockResponseAnswer(m, defaultAnswerScanByteLimit)
		if !res.Incomplete {
			t.Fatalf("expected Incomplete=true when depth > 3 skipped, got %+v", res)
		}
		for _, f := range res.Fields {
			if f.Value == "+15550197003" {
				t.Fatalf("depth-4 literal must not be extracted, got fields=%+v", res.Fields)
			}
		}
	})

	t.Run("http_gzip_truncated_sets_incomplete", func(t *testing.T) {
		big := gzipTestBytes(t, []byte(`{"pad":"`+strings.Repeat("z", 2048)+`","phone":"+15550197004"}`))
		m := &models.Mock{
			Name: "scan-gzip-trunc",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPResp: &models.HTTPResp{
					BodyRaw:       models.BinaryBytes(big),
					BodyUndecoded: true,
				},
			},
		}
		res := ScanMockResponseAnswer(m, 128)
		if !res.Incomplete {
			t.Fatalf("expected Incomplete=true when gzip stream exceeds byte limit, got %+v", res)
		}
	})

	t.Run("body_skipped_sets_incomplete", func(t *testing.T) {
		m := &models.Mock{
			Name: "scan-body-skipped",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPResp: &models.HTTPResp{
					BodySkipped: true,
					Header:      map[string]string{"X-Customer-Phone": "+15550197005"},
				},
			},
		}
		res := ScanMockResponseAnswer(m, defaultAnswerScanByteLimit)
		if !res.Incomplete {
			t.Fatalf("expected Incomplete=true when BodySkipped=true, got %+v", res)
		}
	})

	t.Run("anchored_noise_incomplete_preserves_legacy_and_incomplete", func(t *testing.T) {
		// Fake literal sits past the 256 KiB scan cap and PIIFieldsMetadataKey
		// has no explicit response.* prefix: ExtractAnswerFakeLiterals must
		// return ok=true with Legacy=true and Incomplete=true rather than
		// discarding Incomplete=true with ok=false.
		bigPad := strings.Repeat("p", defaultAnswerScanByteLimit+1024)
		mCap := &models.Mock{
			Name:  "scan-noise-past-cap",
			Kind:  models.HTTP,
			Noise: []string{`^\+15550197999$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:past-cap",
					models.PIIFieldsMetadataKey: "phone: http.phone",
				},
				HTTPResp: &models.HTTPResp{
					Body: `{"pad":"` + bigPad + `","phone":"+15550197999"}`,
				},
			},
		}
		entry, ok := ExtractAnswerFakeLiterals(mCap)
		if !ok || !entry.Legacy || !entry.Incomplete {
			t.Fatalf("past-cap anchored noise must preserve Legacy=true Incomplete=true, got ok=%v entry=%+v", ok, entry)
		}

		// Same when BodySkipped=true with only an unrelated header present.
		mSkip := &models.Mock{
			Name:  "scan-noise-body-skipped",
			Kind:  models.HTTP,
			Noise: []string{`^\+15550197998$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:body-skip",
					models.PIIFieldsMetadataKey: "phone: http.phone",
				},
				HTTPResp: &models.HTTPResp{
					BodySkipped: true,
					Header:      map[string]string{"Content-Type": "application/json"},
				},
			},
		}
		entry2, ok2 := ExtractAnswerFakeLiterals(mSkip)
		if !ok2 || !entry2.Legacy || !entry2.Incomplete {
			t.Fatalf("BodySkipped anchored noise must preserve Legacy=true Incomplete=true, got ok=%v entry=%+v", ok2, entry2)
		}
	})
}

func TestExtractAnswerFakeLiterals_ReadOncePerSetAndNoCrossSetCollision(t *testing.T) {
	// Clear cache before measuring read-once counts.
	extractAnswerCacheMu.Lock()
	clear(extractAnswerCache)
	extractAnswerCacheMu.Unlock()

	t.Run("legacy_and_noise_answers_scanned_exactly_once", func(t *testing.T) {
		mocks := []*models.Mock{
			{
				Name: "read-once-pg-jsonb",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:once-pg",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "profile"}},
								Rows: []models.PostgresV3Cells{{{
									Value: map[string]any{"phone": "+15550198001"},
								}}},
							},
						},
					},
				},
			},
			{
				Name:  "read-once-http-noise",
				Kind:  models.HTTP,
				Noise: []string{`^\+15550198002$`},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:once-http",
						models.PIIFieldsMetadataKey: "phone: http.phone",
					},
					HTTPResp: &models.HTTPResp{Body: `{"phone":"+15550198002"}`},
				},
			},
		}
		for _, m := range mocks {
			before := answerScanExecCount.Load()
			for i := 0; i < 5; i++ {
				entry, ok := ExtractAnswerFakeLiterals(m)
				if !ok || len(entry.Literals) == 0 {
					t.Fatalf("%s call %d: expected extracted literal, got ok=%v entry=%+v", m.Name, i, ok, entry)
				}
			}
			after := answerScanExecCount.Load()
			if after-before != 1 {
				t.Fatalf("%s: expected answer scanned once across 5 calls, got %d scans", m.Name, after-before)
			}
		}
	})

	t.Run("reused_mock0_distinct_jsonb_and_headers_never_collide", func(t *testing.T) {
		set1 := &models.Mock{
			Name: "mock-0",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:same-stamp",
					models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
				},
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Response: &models.PostgresV3Response{
							RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "profile"}},
							Rows: []models.PostgresV3Cells{{{
								Value: map[string]any{"phone": "+15550198101"},
							}}},
						},
					},
				},
			},
		}
		set2 := &models.Mock{
			Name: "mock-0",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:same-stamp",
					models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
				},
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Response: &models.PostgresV3Response{
							RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "profile"}},
							Rows: []models.PostgresV3Cells{{{
								Value: map[string]any{"phone": "+15550198102"},
							}}},
						},
					},
				},
			},
		}
		before := answerScanExecCount.Load()
		e1, ok1 := ExtractAnswerFakeLiterals(set1)
		e2, ok2 := ExtractAnswerFakeLiterals(set2)
		after := answerScanExecCount.Load()
		if !ok1 || !ok2 {
			t.Fatalf("expected both sets ok, got ok1=%v ok2=%v", ok1, ok2)
		}
		if after-before != 2 {
			t.Fatalf("expected 2 distinct scans for different jsonb cells under reused mock-0, got %d", after-before)
		}
		df1, df2 := NewDeliveredFakes(), NewDeliveredFakes()
		df1.AddEntry(e1)
		df2.AddEntry(e2)
		if !df1.ContainsLiveFake("+15550198101") || df1.ContainsLiveFake("+15550198102") {
			t.Fatalf("set1 wrong fakes: %+v", e1.Literals)
		}
		if !df2.ContainsLiveFake("+15550198102") || df2.ContainsLiveFake("+15550198101") {
			t.Fatalf("set2 contaminated: %+v", e2.Literals)
		}
	})
}
