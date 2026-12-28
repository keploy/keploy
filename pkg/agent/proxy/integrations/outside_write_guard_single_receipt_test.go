package integrations

import (
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func buildTDSTabularPacket(payload []byte) []byte {
	pktLen := 8 + len(payload)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x04
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
	copy(pkt[8:], payload)
	return pkt
}

func TestSingleRecordingReceiptOnlyClassification(t *testing.T) {
	base := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(5 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(25 * time.Second), End: base.Add(35 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true) // pause 1 (after test-1)
	timeDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}

	// Real SQL Server TDS 0x04 receipt-only (ResetConnection ENVCHANGE + DONEINPROC + RETURNSTATUS + DONEPROC)
	tdsDoneReceipt := buildTDSTabularPacket([]byte{
		0xe3, 0x03, 0x00, 0x12, 0x00, 0x00,
		0xff, 0x11, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x79, 0x00, 0x00, 0x00, 0x00,
		0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	})
	// Real SQL Server TDS 0x04 data-bearing (COLMETADATA 1 col + ROW + DONE)
	tdsRowData := buildTDSTabularPacket([]byte{
		0xe3, 0x03, 0x00, 0x12, 0x00, 0x00,
		0x81, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x09, 0x00, 0x38, 0x01, 'n', 0x00,
		0xd1, 0x01, 0x00, 0x00, 0x00,
		0xff, 0x11, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	})
	// TDS ERROR token (0xAA) must fail safe as non-receipt.
	tdsError := buildTDSTabularPacket([]byte{
		0xaa, 0x06, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x10,
		0xfe, 0x02, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	})
	// TDS sp_prepexec zeroed @handle RETURNVALUE (0xAC) + DONE -> receipt-only.
	tdsZeroedHandleReceipt := buildTDSTabularPacket([]byte{
		0xac, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x38, 0x00, 0x00, 0x00, 0x00,
		0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	})
	// TDS non-zero RETURNVALUE (0xAC) carrying an output value -> data-bearing.
	tdsNonZeroReturnVal := buildTDSTabularPacket([]byte{
		0xac, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x38, 0x05, 0x00, 0x00, 0x00,
		0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	})

	t.Run("bytes_protocols", func(t *testing.T) {
		cases := []struct {
			name string
			kind OutsideAnswerKind
			ans  []byte
			want bool
		}{
			{"mssql_done_receipt", OutsideAnswerKindGeneric, tdsDoneReceipt, true},
			{"mssql_prepexec_zeroed_handle_receipt", OutsideAnswerKindGeneric, tdsZeroedHandleReceipt, true},
			{"mssql_nonzero_return_value_data", OutsideAnswerKindGeneric, tdsNonZeroReturnVal, false},
			{"mssql_output_row_data", OutsideAnswerKindGeneric, tdsRowData, false},
			{"mssql_error_token", OutsideAnswerKindGeneric, tdsError, false},
			{"generic_plain_ok", OutsideAnswerKindGeneric, []byte("+OK\r\n"), true},
			{"generic_wrote_id_data", OutsideAnswerKindGeneric, []byte("wrote-1600001\n"), false},
			{"generic_json_data", OutsideAnswerKindGeneric, []byte(`{"id":42}`), false},
			{"mqtt_puback_receipt", OutsideAnswerKindGeneric, []byte{0x40, 0x02, 0x00, 0x01}, true},
			{"stomp_receipt", OutsideAnswerKindGeneric, []byte("RECEIPT\nreceipt-id:r1\n\n\x00"), true},
			{"cql_result_void", OutsideAnswerKindGeneric, []byte{0x84, 0x00, 0x00, 0x01, 0x08, 0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x00, 0x01}, true},
			{"bolt_success_empty", OutsideAnswerKindGeneric, []byte{0x00, 0x03, 0xb1, 0x70, 0xa0, 0x00, 0x00}, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{
					Name: "single-bytes-" + tc.name,
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: base.Add(16 * time.Second),
						GenericResponses: []models.Payload{{
							Message: []models.OutputBinary{{
								Type: "base64",
								Data: base64.StdEncoding.EncodeToString(tc.ans),
							}},
						}},
					},
				}
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:    "single-bytes:" + tc.name,
					AnswerKind:  tc.kind,
					Diffs:       timeDiff,
					MockOf:      func(c *models.Mock) *models.Mock { return c },
					Fits:        func(*models.Mock) bool { return true },
					AnswerBytes: func(*models.Mock) []byte { return tc.ans },
				}
				dec := DecideOutsideChangedCall(db, req, []*models.Mock{m})
				if dec.Action != OutsidePauseFallbackReleased || dec.AnswersHasData {
					t.Fatalf("%s: Action=%v AnswersHasData=%v, want FallbackReleased(false)", tc.name, dec.Action, dec.AnswersHasData)
				}
				if dec.SingleAnswerReceiptOnly != tc.want {
					t.Fatalf("%s: SingleAnswerReceiptOnly=%v, want %v", tc.name, dec.SingleAnswerReceiptOnly, tc.want)
				}
			})
		}
	})

	t.Run("fields_protocols", func(t *testing.T) {
		cases := []struct {
			name   string
			kind   OutsideAnswerKind
			fields map[string]any
			want   bool
		}{
			{
				name:   "couchbase_empty_store_receipt",
				kind:   OutsideAnswerKindCouchbase,
				fields: map[string]any{"magic": byte(0x81), "opcode": byte(0x01), "status": uint16(0), "cas": uint64(1001), "opaque": uint32(1), "vbucket_uuid": uint64(99), "seqno": uint64(5), "key": []byte{}, "body": []byte{}},
				want:   true,
			},
			{
				name:   "couchbase_counter_body_data",
				kind:   OutsideAnswerKindCouchbase,
				fields: map[string]any{"magic": byte(0x81), "opcode": byte(0x05), "status": uint16(0), "cas": uint64(1001), "opaque": uint32(1), "key": []byte{}, "body": []byte{0, 0, 0, 0, 0, 0, 0, 7}},
				want:   false,
			},
			{
				name:   "memcached_binary_store_receipt",
				kind:   OutsideAnswerKindMemcached,
				fields: map[string]any{"magic": byte(0x81), "opcode": byte(0x01), "status": uint16(0), "cas": uint64(2001), "opaque": uint32(2), "extras": []byte{}, "key": []byte{}, "body": []byte{}},
				want:   true,
			},
			{
				name:   "memcached_text_stored_receipt",
				kind:   OutsideAnswerKindMemcached,
				fields: map[string]any{"body": []byte("STORED\r\n")},
				want:   true,
			},
			{
				name:   "memcached_text_counter_data",
				kind:   OutsideAnswerKindMemcached,
				fields: map[string]any{"body": []byte("42\r\n")},
				want:   false,
			},
			{
				name: "kafka_produce_receipt",
				kind: OutsideAnswerKindKafka,
				fields: map[string]any{
					"correlation_id": int32(7),
					"response": map[string]any{
						"throttle_time_ms": int32(0),
						"responses": []any{
							map[string]any{
								"name": "orders",
								"partitions": []any{
									map[string]any{"index": int32(0), "error_code": int16(0), "base_offset": int64(1001), "log_append_time": int64(-1)},
								},
							},
						},
					},
				},
				want: true,
			},
			{
				name: "kafka_produce_error_data",
				kind: OutsideAnswerKindKafka,
				fields: map[string]any{
					"correlation_id": int32(7),
					"response": map[string]any{
						"responses": []any{
							map[string]any{
								"name": "orders",
								"partitions": []any{
									map[string]any{"index": int32(0), "error_code": int16(3), "base_offset": int64(-1)},
								},
							},
						},
					},
				},
				want: false,
			},
			{
				name: "kafka_init_producer_id_data",
				kind: OutsideAnswerKindKafka,
				fields: map[string]any{
					"correlation_id": int32(8),
					"response":       map[string]any{"error_code": int16(0), "producer_id": int64(77), "producer_epoch": int16(0)},
				},
				want: false,
			},
			{
				name: "pulsar_send_receipt",
				kind: OutsideAnswerKindPulsar,
				fields: map[string]any{
					"command_type": "SEND_RECEIPT",
					"sequence_id":  uint64(1),
					"command": map[string]any{
						"producer_id": uint64(1),
						"sequence_id": uint64(1),
						"message_id":  map[string]any{"ledger_id": uint64(10), "entry_id": uint64(1)},
					},
				},
				want: true,
			},
			{
				name: "pulsar_payload_data",
				kind: OutsideAnswerKindPulsar,
				fields: map[string]any{
					"command_type": "MESSAGE",
					"payload":      map[string]any{"has_payload": true, "payload_data": "aGVsbG8="},
				},
				want: false,
			},
			{
				name:   "nil_fields_fails_safe",
				kind:   OutsideAnswerKindCouchbase,
				fields: nil,
				want:   false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := makeGenericMock("single-fields-"+tc.name, base.Add(16*time.Second), "ack")
				req := OutsideChangedCallRequest[*models.Mock]{
					ShapeKey:     "single-fields:" + tc.name,
					AnswerKind:   tc.kind,
					Diffs:        timeDiff,
					MockOf:       func(c *models.Mock) *models.Mock { return c },
					Fits:         func(*models.Mock) bool { return true },
					AnswerFields: func(*models.Mock) map[string]any { return tc.fields },
				}
				dec := DecideOutsideChangedCall(db, req, []*models.Mock{m})
				if dec.Action != OutsidePauseFallbackReleased || dec.AnswersHasData {
					t.Fatalf("%s: Action=%v AnswersHasData=%v, want FallbackReleased(false)", tc.name, dec.Action, dec.AnswersHasData)
				}
				if dec.SingleAnswerReceiptOnly != tc.want {
					t.Fatalf("%s: SingleAnswerReceiptOnly=%v, want %v", tc.name, dec.SingleAnswerReceiptOnly, tc.want)
				}
			})
		}
	})
}
