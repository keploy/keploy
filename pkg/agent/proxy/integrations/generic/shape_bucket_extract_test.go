package generic_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSRowRespUTF16(val string) []byte {
	u16 := utf16.Encode([]rune(val))
	body := make([]byte, 0, 6+len(u16)*2+3)
	body = append(body, 0x81, 0x01, 0x00, 0xd1, byte(len(u16)*2), 0x00)
	for _, w := range u16 {
		body = append(body, byte(w), byte(w>>8))
	}
	body = append(body, 0xfd, 0x00, 0x00)
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x04
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	copy(pkt[8:], body)
	return pkt
}

func buildTDSBatchPacket(sql string) []byte {
	u16 := utf16.Encode([]rune(sql))
	payload := make([]byte, len(u16)*2)
	for i, w := range u16 {
		payload[2*i] = byte(w)
		payload[2*i+1] = byte(w >> 8)
	}
	pkt := make([]byte, 8+len(payload))
	pkt[0] = 0x01
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	copy(pkt[8:], payload)
	return pkt
}

// TestGenericAndTDS_ShapeBucketExtractor_SlotClassificationTable proves for
// every Generic (plain text + JSON) and SQL Server (TDS RPC + SQL Batch)
// payload shape which extracted slot is SAFE, DATE, UUID, or UNSAFE, and which
// recordings stay Undecided (never refused).
func TestGenericAndTDS_ShapeBucketExtractor_SlotClassificationTable(t *testing.T) {
	uRec := "aaaaaaaa-1111-4111-8111-000000000001"
	uLive := "bbbbbbbb-1111-4111-8111-000000000002"
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}
	tdsReceipt := makeTDSReceiptBytes()

	type wantSlot struct {
		class  integrations.ShapeBucketSlotClass
		isNull bool
	}
	type row struct {
		name           string
		recReq         []byte
		recResp        []byte
		liveReq        []byte
		noise          []string
		wantLiveOK     bool
		wantIsWrite    bool
		wantUndecided  bool
		wantHasData    bool
		wantEchoesID   bool
		wantSameShape  bool
		wantSlotChecks []wantSlot
		blanked        bool
	}

	rows := []row{
		{
			name:          "text_read_number_and_date",
			recReq:        []byte("READ own 1500001 2026-12-27\n"),
			recResp:       []byte("own-1500001\n"),
			liveReq:       []byte("READ own 8900001 2026-12-28\n"),
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotDate},
			},
		},
		{
			name:          "text_write_number_and_date_echo",
			recReq:        []byte("WRITE log 1600001 2026-12-27\n"),
			recResp:       []byte("wrote-1600001\n"),
			liveReq:       []byte("WRITE log 8900001 2026-12-28\n"),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotDate},
			},
		},
		{
			name:          "text_read_uuid",
			recReq:        []byte("READ own " + uRec + "\n"),
			recResp:       []byte("own-" + uRec + "\n"),
			liveReq:       []byte("READ own " + uLive + "\n"),
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID},
			},
		},
		{
			name:          "text_write_uuid_bare_receipt",
			recReq:        []byte("WRITE log " + uRec + "\n"),
			recResp:       []byte("ok\n"),
			liveReq:       []byte("WRITE log " + uLive + "\n"),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   false,
			wantEchoesID:  false,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID},
			},
		},
		{
			name:          "text_write_uuid_with_measured_and_amount",
			recReq:        []byte("WRITE log id=" + uRec + " amount=49.50 latency_ms=12\n"),
			recResp:       []byte("ok\n"),
			liveReq:       []byte("WRITE log id=" + uLive + " amount=99.50 latency_ms=25\n"),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   false,
			wantEchoesID:  false,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID},
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotUnsafe},
			},
		},
		{
			name:          "json_read_email_date_null_measured",
			recReq:        []byte(`{"op":"read","table":"users","email":"a@b.com","day":"2026-12-27","opt":null,"latency_ms":14}`),
			recResp:       []byte(`{"user":"alice"}`),
			liveReq:       []byte(`{"op":"read","table":"users","email":"c@d.com","day":"2026-12-28","opt":null,"latency_ms":99}`),
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantHasData:   true,
			wantEchoesID:  false,
			wantSameShape: true,
			// Keys sorted: day, email, latency_ms, opt
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotDate},
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotUnsafe},
				{class: integrations.ShapeBucketSlotPlain, isNull: true},
			},
		},
		{
			name:          "json_write_uuid_echo_and_amount",
			recReq:        []byte(`{"op":"write","table":"orders","id":"` + uRec + `","amount":100}`),
			recResp:       []byte(`{"status":"created","id":"` + uRec + `"}`),
			liveReq:       []byte(`{"op":"write","table":"orders","id":"` + uLive + `","amount":250}`),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			// Keys sorted: amount, id
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotUUID},
			},
		},
		{
			name:          "tds_rpc_select_id_and_date",
			recReq:        buildTDSDatedSelectRPC("1500001", "2026-12-27"),
			recResp:       mkTDSPauseRowResp("row-1500001"),
			liveReq:       buildTDSDatedSelectRPC("8900001", "2026-12-28"),
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotDate},
			},
		},
		{
			name:          "tds_rpc_select_uuid_utf16_echo",
			recReq:        buildTDSUUIDSelectRPC(uRec),
			recResp:       buildTDSRowRespUTF16("row-" + uRec),
			liveReq:       buildTDSUUIDSelectRPC(uLive),
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID},
			},
		},
		{
			name:          "tds_rpc_insert_uuid_bare_receipt",
			recReq:        buildTDSUUIDInsertRPC(uRec),
			recResp:       tdsReceipt,
			liveReq:       buildTDSUUIDInsertRPC(uLive),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   false,
			wantEchoesID:  false,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID},
			},
		},
		{
			name: "tds_rpc_insert_uuid_plus_amount_bare_receipt",
			recReq: buildTDSPauseRPC(
				"INSERT INTO orders (id, amount) VALUES (@p1, @p2)",
				"@p1 nvarchar(64),@p2 nvarchar(32)",
				[]string{"@p1", "@p2"},
				[]string{uRec, "100"},
			),
			recResp: tdsReceipt,
			liveReq: buildTDSPauseRPC(
				"INSERT INTO orders (id, amount) VALUES (@p1, @p2)",
				"@p1 nvarchar(64),@p2 nvarchar(32)",
				[]string{"@p1", "@p2"},
				[]string{uLive, "250"},
			),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   false,
			wantEchoesID:  false,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID},
				{class: integrations.ShapeBucketSlotPlain},
			},
		},
		{
			name:          "tds_rpc_insert_bare_receipt_id_and_date",
			recReq:        buildTDSDatedInsertRPC("log-1600001", "2026-12-27"),
			recResp:       tdsReceipt,
			liveReq:       buildTDSDatedInsertRPC("log-8900001", "2026-12-28"),
			wantLiveOK:    true,
			wantIsWrite:   true,
			wantHasData:   false,
			wantEchoesID:  false,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUnsafe},
				{class: integrations.ShapeBucketSlotDate},
			},
		},
		{
			name:          "tds_batch_select_id_and_date",
			recReq:        buildTDSBatchPacket("SELECT value FROM own WHERE id = 1500001 AND created_at = '2026-12-27'"),
			recResp:       mkTDSPauseRowResp("row-1500001"),
			liveReq:       buildTDSBatchPacket("SELECT value FROM own WHERE id = 8900001 AND created_at = '2026-12-28'"),
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSameShape: true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain},
				{class: integrations.ShapeBucketSlotDate},
			},
		},
		{
			name:          "noisy_mock_marks_only_masked_slot_unsafe",
			recReq:        []byte("READ own 1500001 2026-12-27\n"),
			recResp:       []byte("own-1500001\n"),
			liveReq:       []byte("READ own 8900001 2026-12-28\n"),
			noise:         []string{"^1500001$"},
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantSameShape: true,
			wantUndecided: false,
			wantHasData:   true,
			wantEchoesID:  true,
			wantSlotChecks: []wantSlot{
				{class: integrations.ShapeBucketSlotUnsafe},
				{class: integrations.ShapeBucketSlotDate},
			},
		},
		{
			name:          "blanked_mock_is_undecided",
			recReq:        []byte("READ own 1500001 2026-12-27\n"),
			recResp:       []byte("own-1500001\n"),
			liveReq:       []byte("READ own 8900001 2026-12-28\n"),
			blanked:       true,
			wantLiveOK:    true,
			wantIsWrite:   false,
			wantUndecided: true,
			wantHasData:   true,
		},
		{
			name:          "opaque_binary_returns_not_ok_and_undecided",
			recReq:        []byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0x01, 0x02, 0x03},
			recResp:       []byte{0xca, 0xfe},
			liveReq:       []byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0x01, 0x02, 0x04},
			wantLiveOK:    false,
			wantUndecided: true,
			wantHasData:   true,
		},
		{
			name:          "login_frame_returns_not_ok_and_undecided",
			recReq:        []byte("AUTH user1 secret\n"),
			recResp:       []byte("ok\n"),
			liveReq:       []byte("AUTH user2 secret\n"),
			wantLiveOK:    false,
			wantUndecided: true,
			wantHasData:   false,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			live, ok := generic.ExtractGenericShapeBucketLive([][]byte{tc.liveReq}, tc.liveReq, nil, 0)
			if ok != tc.wantLiveOK {
				t.Fatalf("ExtractGenericShapeBucketLive ok=%v, want %v (shape=%q)", ok, tc.wantLiveOK, live.ShapeKey)
			}
			if ok && live.IsWrite != tc.wantIsWrite {
				t.Fatalf("live.IsWrite=%v, want %v", live.IsWrite, tc.wantIsWrite)
			}

			m := makeTDSGenericMock("rec-"+tc.name, tc.recReq, tc.recResp, recDay, meta, models.LifetimeSession)
			m.Noise = tc.noise
			if tc.blanked {
				if m.Spec.Metadata == nil {
					m.Spec.Metadata = map[string]string{}
				}
				m.Spec.Metadata["keployPII"] = "blanked"
			}
			ext := generic.ExtractGenericShapeBucketMock(m, live.ShapeKey)
			if ext.Undecided != tc.wantUndecided {
				t.Fatalf("ext.Undecided=%v, want %v", ext.Undecided, tc.wantUndecided)
			}
			if ext.AnswerHasData != tc.wantHasData {
				t.Fatalf("ext.AnswerHasData=%v, want %v", ext.AnswerHasData, tc.wantHasData)
			}
			if !tc.wantUndecided {
				gotEcho := ext.Flags&integrations.ShapeBucketRecEchoesID != 0
				if gotEcho != tc.wantEchoesID {
					t.Fatalf("ext.EchoesID=%v, want %v", gotEcho, tc.wantEchoesID)
				}
				if tc.wantSameShape && len(ext.Slots) != len(live.Slots) {
					t.Fatalf("slot count mismatch: rec=%d live=%d", len(ext.Slots), len(live.Slots))
				}
				if len(ext.Slots) != len(tc.wantSlotChecks) {
					t.Fatalf("len(ext.Slots)=%d, want %d: %+v", len(ext.Slots), len(tc.wantSlotChecks), ext.Slots)
				}
				for i, ws := range tc.wantSlotChecks {
					got := ext.Slots[i]
					if got.Class != ws.class {
						t.Errorf("slot[%d] (%s=%q) class=%v, want %v", i, got.FieldName, got.Value, got.Class, ws.class)
					}
					if got.IsNullOrAbsent != ws.isNull {
						t.Errorf("slot[%d] (%s) isNull=%v, want %v", i, got.FieldName, got.IsNullOrAbsent, ws.isNull)
					}
				}
			}
		})
	}
}

// TestGenericAndTDS_ShapeBucketIndex_EndToEndAllUUIDAndDateRules verifies the
// extracted Generic + SQL Server slots directly inside integrations.ShapeBucketIndex
// across every required view state (between tests vs test open) and UUID/date rule:
// - Read with new UUID: SAFE -> NeverRecorded in every state
// - Write with new UUID whose answer echoes ID ("wrote-<uuid>"): SAFE in every state
// - Write with new UUID + data answer in open test: SAFE -> NeverRecorded
// - Write with new UUID + bare receipt (all states) or non-echoing data between tests:
// UNSAFE -> ClaimNextOrdered serves present-pause recording once
// - Write with new UUID + second changed value (amount/email): second slot SAFE -> NeverRecorded
// - Date + safe ID: safe ID refuses O(1) without date work; matching safe ID orders by zone rank
func TestGenericAndTDS_ShapeBucketIndex_EndToEndAllUUIDAndDateRules(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	mkUUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-1111-4111-8111-%012d", prefix, i)
	}
	tdsReceipt := makeTDSReceiptBytes()

	type scenario struct {
		name              string
		openTest          bool
		recCount          int
		mkRec             func(i int) ([]byte, []byte)
		liveReq           []byte
		wantNeverRecorded bool
		wantUUIDUnsafe    bool
		wantClaimName     string
	}

	scenarios := []scenario{
		{
			name:     "generic_read_new_uuid_gap_safe_refused",
			openTest: false,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return []byte("READ own " + u + "\n"), []byte("own-" + u + "\n")
			},
			liveReq:           []byte("READ own " + mkUUID("bbbbbbbb", 1) + "\n"),
			wantNeverRecorded: true,
			wantUUIDUnsafe:    false,
		},
		{
			name:     "tds_read_new_uuid_open_unsafe_preserves_parser_answer",
			openTest: true,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return buildTDSUUIDSelectRPC(u), buildTDSRowRespUTF16("row-" + u)
			},
			liveReq:           buildTDSUUIDSelectRPC(mkUUID("bbbbbbbb", 1)),
			wantNeverRecorded: false,
			wantUUIDUnsafe:    true,
			wantClaimName:     "rec-0",
		},
		{
			name:     "generic_write_uuid_echo_id_gap_safe_refused",
			openTest: false,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return []byte("WRITE log " + u + "\n"), []byte("wrote-" + u + "\n")
			},
			liveReq:           []byte("WRITE log " + mkUUID("bbbbbbbb", 1) + "\n"),
			wantNeverRecorded: true,
			wantUUIDUnsafe:    false,
		},
		{
			name:     "generic_write_uuid_data_open_safe_refused",
			openTest: true,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return []byte("WRITE log " + u + "\n"), []byte(fmt.Sprintf("seq-%d\n", 100+i))
			},
			liveReq:           []byte("WRITE log " + mkUUID("bbbbbbbb", 1) + "\n"),
			wantNeverRecorded: true,
			wantUUIDUnsafe:    false,
		},
		{
			name:     "generic_write_uuid_non_echo_data_gap_unsafe_serves_present_pause",
			openTest: false,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return []byte("WRITE log " + u + "\n"), []byte(fmt.Sprintf("seq-%d\n", 100+i))
			},
			liveReq:           []byte("WRITE log " + mkUUID("bbbbbbbb", 1) + "\n"),
			wantNeverRecorded: false,
			wantUUIDUnsafe:    true,
			wantClaimName:     "rec-0",
		},
		{
			name:     "tds_write_uuid_bare_receipt_gap_unsafe_serves_present_pause",
			openTest: false,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSUUIDInsertRPC(mkUUID("aaaaaaaa", i)), tdsReceipt
			},
			liveReq:           buildTDSUUIDInsertRPC(mkUUID("bbbbbbbb", 1)),
			wantNeverRecorded: false,
			wantUUIDUnsafe:    true,
			wantClaimName:     "rec-0",
		},
		{
			name:     "tds_write_uuid_plus_changed_amount_gap_refused_by_amount",
			openTest: false,
			recCount: 8,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSPauseRPC(
					"INSERT INTO orders (id, amount) VALUES (@p1, @p2)",
					"@p1 nvarchar(64),@p2 nvarchar(32)",
					[]string{"@p1", "@p2"},
					[]string{mkUUID("aaaaaaaa", i), "100"},
				), tdsReceipt
			},
			liveReq: buildTDSPauseRPC(
				"INSERT INTO orders (id, amount) VALUES (@p1, @p2)",
				"@p1 nvarchar(64),@p2 nvarchar(32)",
				[]string{"@p1", "@p2"},
				[]string{mkUUID("bbbbbbbb", 1), "999"},
			),
			wantNeverRecorded: true,
			wantUUIDUnsafe:    true,
		},
		{
			name:     "generic_date_read_new_id_refused_o1",
			openTest: false,
			recCount: 16,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("READ own %d 2026-12-27\n", 1500000+i)),
					[]byte(fmt.Sprintf("own-%d\n", 1500000+i))
			},
			liveReq:           []byte("READ own 8900001 2026-12-28\n"),
			wantNeverRecorded: true,
		},
		{
			name:     "generic_date_read_known_id_matches_single_candidate",
			openTest: false,
			recCount: 16,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("READ own %d 2026-12-27\n", 1500000+i)),
					[]byte(fmt.Sprintf("own-%d\n", 1500000+i))
			},
			liveReq:           []byte("READ own 1500005 2026-12-28\n"),
			wantNeverRecorded: false,
			wantClaimName:     "rec-5",
		},
		{
			name:     "json_numeric_canonical_1_equals_1_0",
			openTest: false,
			recCount: 4,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf(`{"op":"read","table":"items","qty":%d.0}`, i+1)),
					[]byte(fmt.Sprintf(`{"item":%d}`, i+1))
			},
			liveReq:           []byte(`{"op":"read","table":"items","qty":2}`),
			wantNeverRecorded: false,
			wantClaimName:     "rec-1",
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			recs := make([]*models.Mock, sc.recCount)
			names := make([]string, sc.recCount)
			for i := 0; i < sc.recCount; i++ {
				req, resp := sc.mkRec(i)
				nm := fmt.Sprintf("rec-%d", i)
				recs[i] = makeTDSGenericMock(nm, req, resp, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
				names[i] = nm
			}
			t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true
			t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t2Own.TestModeInfo.IsFiltered = true

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			if sc.openTest {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, recs, models.BaseTime, liveDay.Add(time.Hour))
				mm.SetMocksWithWindow([]*models.Mock{t2Own}, recs, windows[1].Start, windows[1].End)
				mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, recs, models.BaseTime, liveDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)
			}

			live, ok := generic.ExtractGenericShapeBucketLive([][]byte{sc.liveReq}, sc.liveReq, nil, generic.GenericShapeBucketLoginHash(meta))
			if !ok {
				t.Fatalf("ExtractGenericShapeBucketLive failed")
			}
			idx, _, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), mm, integrations.ShapeBucketConfig{
				Kind:           models.GENERIC,
				SubKind:        205,
				IsWrite:        live.IsWrite,
				UUIDSafeInView: !sc.wantUUIDUnsafe,
				Shape:          live.ShapeKey,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range recs {
						if !visit(m) {
							return nil
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
					return generic.ExtractGenericShapeBucketMock(m, live.ShapeKey)
				},
			})
			if err != nil {
				t.Fatalf("GetOrBuildShapeBucketIndex err=%v", err)
			}
			if !idx.Complete {
				t.Fatalf("expected Complete=true")
			}
			for p, sl := range live.Slots {
				if sl.Class == integrations.ShapeBucketSlotUUID {
					// On Push #3, non-echo data-bearing writes keep UUID
					// posUnsafe=true in the shared staging-scoped index and
					// refuse unknown UUIDs in open tests via RefuseUnknownUUID.
					if (!sc.openTest || !live.IsWrite) && idx.PosUnsafe(p) != sc.wantUUIDUnsafe {
						t.Fatalf("slot[%d] UUID PosUnsafe=%v, want %v (UUIDSafeInView=%v)", p, idx.PosUnsafe(p), sc.wantUUIDUnsafe, idx.UUIDSafeInView)
					}
				}
			}

			curPause, _, hasPause := integrations.CurrentPauseIndex(mm)
			qOpts := integrations.ShapeBucketQueryOpts{
				Now:               liveDay,
				AppZone:           time.UTC,
				LoginHash:         live.LoginHash,
				CurPause:          curPause,
				HasCurPause:       hasPause,
				PresentPauseOnly:  !sc.openTest && live.IsWrite,
				RefuseUnknownUUID: sc.openTest && live.IsWrite && !sc.wantUUIDUnsafe,
			}
			res := idx.Query(live.Slots, qOpts)
			if res.UseSlowPath {
				t.Fatalf("unexpected UseSlowPath")
			}
			if res.NeverRecorded != sc.wantNeverRecorded {
				t.Fatalf("NeverRecorded=%v, want %v (cands=%v giant=%v)", res.NeverRecorded, sc.wantNeverRecorded, res.Candidates, res.GiantBucket)
			}
			if sc.wantClaimName != "" {
				if len(res.Candidates) == 0 {
					t.Fatalf("expected candidate %q, got none", sc.wantClaimName)
				}
				gotName := idx.RecName(res.Candidates[0])
				if gotName != sc.wantClaimName {
					t.Fatalf("first candidate=%q, want %q", gotName, sc.wantClaimName)
				}
			}
		})
	}
}

// TestGenericAndTDS_ShapeBucket_ChangedValueWithFittingDate_AllStatesRefused
// proves that a fitting calendar date NEVER excuses a second changed number or
// changed text field on either reads or writes, across all three states (app
// start, between tests, and test open), for both Generic and SQL Server (TDS).
func TestGenericAndTDS_ShapeBucket_ChangedValueWithFittingDate_AllStatesRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	const poolN = 24

	type pairCase struct {
		name  string
		mkRec func(i int) ([]byte, []byte)
		live  []byte
	}
	pairCases := []pairCase{
		{
			name: "generic_read_changed_number_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("READ own %d 2026-12-27\n", 1500000+i)),
					[]byte(fmt.Sprintf("own-%d\n", 1500000+i))
			},
			live: []byte("READ own 8900001 2026-12-28\n"),
		},
		{
			name: "generic_read_changed_text_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				tag := string([]byte{'a' + byte(i%26), 'a' + byte((i/26)%26)})
				return []byte("READ own user" + tag + "@example.com 2026-12-27\n"),
					[]byte("user" + tag + "\n")
			},
			live: []byte("READ own bob@other.com 2026-12-28\n"),
		},
		{
			name: "generic_write_changed_number_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("WRITE log %d 2026-12-27\n", 1600000+i)),
					[]byte(fmt.Sprintf("wrote-%d\n", 1600000+i))
			},
			live: []byte("WRITE log 8900001 2026-12-28\n"),
		},
		{
			name: "generic_write_changed_text_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				tag := string([]byte{'a' + byte(i%26), 'a' + byte((i/26)%26)})
				return []byte(`{"op":"write","table":"orders","email":"user` + tag + `@example.com","day":"2026-12-27"}`),
					[]byte(`{"status":"created"}`)
			},
			live: []byte(`{"op":"write","table":"orders","email":"mallory@other.com","day":"2026-12-28"}`),
		},
		{
			name: "tds_read_changed_number_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSBatchPacket(fmt.Sprintf("SELECT value FROM own WHERE id = %d AND created_at = '2026-12-27'", 1500000+i)),
					mkTDSPauseRowResp(fmt.Sprintf("row-%d", 1500000+i))
			},
			live: buildTDSBatchPacket("SELECT value FROM own WHERE id = 8900001 AND created_at = '2026-12-28'"),
		},
		{
			name: "tds_read_changed_text_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				tag := string([]byte{'a' + byte(i%26), 'a' + byte((i/26)%26)})
				return buildTDSDatedSelectRPC("acct"+tag, "2026-12-27"),
					mkTDSPauseRowResp("row-acct" + tag)
			},
			live: buildTDSDatedSelectRPC("neverrecorded", "2026-12-28"),
		},
		{
			name: "tds_write_changed_text_plus_date",
			mkRec: func(i int) ([]byte, []byte) {
				tag := string([]byte{'a' + byte(i%26), 'a' + byte((i/26)%26)})
				return buildTDSPauseRPC(
					"INSERT INTO orders (email, created_at) VALUES (@p1, @p2)",
					"@p1 nvarchar(64),@p2 nvarchar(32)",
					[]string{"@p1", "@p2"},
					[]string{"user" + tag + "@example.com", "2026-12-27"},
				), makeTDSReceiptBytes()
			},
			live: buildTDSPauseRPC(
				"INSERT INTO orders (email, created_at) VALUES (@p1, @p2)",
				"@p1 nvarchar(64),@p2 nvarchar(32)",
				[]string{"@p1", "@p2"},
				[]string{"unknown@other.com", "2026-12-28"},
			),
		},
	}

	states := []string{"app_start", "between_tests", "open_test"}
	for _, pc := range pairCases {
		for _, st := range states {
			t.Run(pc.name+"/"+st, func(t *testing.T) {
				bg := make([]*models.Mock, poolN)
				bgNames := make([]string, poolN)
				baseTS := recDay.Add(15 * time.Second)
				if st == "app_start" {
					baseTS = recDay.Add(1 * time.Second)
				}
				for i := 0; i < poolN; i++ {
					req, resp := pc.mkRec(i)
					nm := fmt.Sprintf("bg-p-%d", i)
					bg[i] = makeTDSGenericMock(nm, req, resp, baseTS.Add(time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
					bgNames[i] = nm
				}
				t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
				t1Own.TestModeInfo.IsFiltered = true
				t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
				t2Own.TestModeInfo.IsFiltered = true

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
				mm.SeedRecordedWindows(windows)
				switch st {
				case "app_start":
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
					mm.ServeExactPool("before-first", bgNames)
				case "between_tests":
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactPool("after-test-1", bgNames)
				case "open_test":
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
					mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
					mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				}

				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pc.live}, mm)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				// AD-44 (STOPPER YES): bare-receipt non-lock TDS writes at
				// app_start answer like v3.13.23; between_tests and open_test
				// stay refused.
				if pc.name == "tds_write_changed_text_plus_date" && st == "app_start" {
					if !ok {
						t.Fatalf("%s/%s: AD-44 bare-receipt app-start TDS write MUST answer", pc.name, st)
					}
					return
				}
				if ok {
					t.Fatalf("%s/%s: fitting date excused changed value, got answer %v (want refused)", pc.name, st, resp)
				}
			})
		}
	}
}

// TestGenericAndTDS_ShapeBucket_RecordedUUIDWithLaterDate_OwnRowWinsBothOrders
// verifies that when a recorded UUID is queried with a later date, the UUID's
// own recording beats another UUID's recording that has a better date rank in
// both recording orders.
func TestGenericAndTDS_ShapeBucket_RecordedUUIDWithLaterDate_OwnRowWinsBothOrders(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	uLive := "aaaaaaaa-1111-4111-8111-000000000042"
	uOther := "cccccccc-1111-4111-8111-000000000099"

	type orderCase struct {
		name      string
		mkOwnRec  func() ([]byte, []byte)
		mkOthRec  func() ([]byte, []byte)
		liveReq   []byte
		wantToken string
	}
	cases := []orderCase{
		{
			name: "generic_read_recorded_uuid_later_date",
			mkOwnRec: func() ([]byte, []byte) {
				return []byte("READ own " + uLive + " 2026-12-20\n"), []byte("own-" + uLive + "\n")
			},
			mkOthRec: func() ([]byte, []byte) {
				return []byte("READ own " + uOther + " 2026-12-27\n"), []byte("own-" + uOther + "\n")
			},
			liveReq:   []byte("READ own " + uLive + " 2026-12-28\n"),
			wantToken: uLive,
		},
		{
			name: "tds_read_recorded_uuid_later_date",
			mkOwnRec: func() ([]byte, []byte) {
				return buildTDSDatedSelectRPC(uLive, "2026-12-20"), mkTDSPauseRowResp("row-" + uLive)
			},
			mkOthRec: func() ([]byte, []byte) {
				return buildTDSDatedSelectRPC(uOther, "2026-12-27"), mkTDSPauseRowResp("row-" + uOther)
			},
			liveReq:   buildTDSDatedSelectRPC(uLive, "2026-12-28"),
			wantToken: uLive,
		},
	}

	for _, tc := range cases {
		for _, ownFirst := range []bool{true, false} {
			ordName := "other_first"
			if ownFirst {
				ordName = "own_first"
			}
			t.Run(tc.name+"/"+ordName, func(t *testing.T) {
				ownReq, ownResp := tc.mkOwnRec()
				othReq, othResp := tc.mkOthRec()
				mOwn := makeTDSGenericMock("rec-own", ownReq, ownResp, recDay.Add(15*time.Second), meta, models.LifetimeSession)
				mOth := makeTDSGenericMock("rec-oth", othReq, othResp, recDay.Add(16*time.Second), meta, models.LifetimeSession)

				var bg []*models.Mock
				var bgNames []string
				if ownFirst {
					bg = append(bg, mOwn, mOth)
					bgNames = append(bgNames, mOwn.Name, mOth.Name)
				} else {
					bg = append(bg, mOth, mOwn)
					bgNames = append(bgNames, mOth.Name, mOwn.Name)
				}
				// Pad to >= 16 recordings so the ShapeBucketIndex path runs.
				for i := 0; i < 18; i++ {
					uPad := fmt.Sprintf("dddddddd-1111-4111-8111-%012d", i)
					nm := fmt.Sprintf("rec-pad-%d", i)
					var pReq, pResp []byte
					if tc.name == "tds_read_recorded_uuid_later_date" {
						pReq, pResp = buildTDSDatedSelectRPC(uPad, "2026-12-27"), mkTDSPauseRowResp("row-"+uPad)
					} else {
						pReq, pResp = []byte("READ own "+uPad+" 2026-12-27\n"), []byte("own-"+uPad+"\n")
					}
					bg = append(bg, makeTDSGenericMock(nm, pReq, pResp, recDay.Add(17*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession))
					bgNames = append(bgNames, nm)
				}

				t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
				t1Own.TestModeInfo.IsFiltered = true
				t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
				t2Own.TestModeInfo.IsFiltered = true

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", bgNames)

				ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.liveReq}, mm)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok {
					got := decodeTDSPauseResp(resps)
					if len(got) == 0 && len(resps) > 0 && len(resps[0].Message) > 0 {
						got = resps[0].Message[0].Data
					}
					if !containsSubstring(got, tc.wantToken) {
						t.Fatalf("%s/%s: got another UUID's row %q, want %q or refused", tc.name, ordName, got, tc.wantToken)
					}
				}
			})
		}
	}
}

func containsSubstring(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestGenericAndTDS_ShapeBucket_EverydayWrite_UUIDPlusDate verifies that a
// write carrying both a new UUID and today's date behaves like a UUID-only
// write (bare receipt confirmed via cursor, third changed value refused).
func TestGenericAndTDS_ShapeBucket_EverydayWrite_UUIDPlusDate(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	tdsReceipt := makeTDSReceiptBytes()
	const poolN = 32

	bg := make([]*models.Mock, poolN)
	bgNames := make([]string, poolN)
	for i := 0; i < poolN; i++ {
		u := fmt.Sprintf("9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e%04x", i+1)
		req := buildTDSPauseRPC(
			"INSERT INTO orders (id, created_at, amount) VALUES (@p1, @p2, @p3)",
			"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
			[]string{"@p1", "@p2", "@p3"},
			[]string{u, "2026-12-27", "100"},
		)
		nm := fmt.Sprintf("bg-ev-%d", i)
		bg[i] = makeTDSGenericMock(nm, req, tdsReceipt, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
		bgNames[i] = nm
	}
	t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true
	t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t2Own.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, bg...))
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{t1Own})
	mm.ServeExactPool("after-test-1", bgNames)

	// New UUID + today's date + matching amount -> bare receipt confirmed.
	liveOK := buildTDSPauseRPC(
		"INSERT INTO orders (id, created_at, amount) VALUES (@p1, @p2, @p3)",
		"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
		[]string{"@p1", "@p2", "@p3"},
		[]string{"e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a61", "2026-12-28", "100"},
	)
	ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOK}, mm)
	if err != nil || !ok {
		t.Fatalf("everyday write (new UUID + today's date + same amount): ok=%v err=%v, want confirmed", ok, err)
	}

	// New UUID + today's date + changed third value (amount 999) -> refused.
	liveBad := buildTDSPauseRPC(
		"INSERT INTO orders (id, created_at, amount) VALUES (@p1, @p2, @p3)",
		"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
		[]string{"@p1", "@p2", "@p3"},
		[]string{"e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a62", "2026-12-28", "999"},
	)
	okBad, _, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveBad}, mm)
	if errBad != nil {
		t.Fatalf("unexpected err: %v", errBad)
	}
	if okBad {
		t.Fatalf("everyday write with changed third value (amount=999) must be refused")
	}

	// New UUID + never-recorded 2019 old date -> refused in both gap and open
	// states on BOTH small non-index pools (poolN=4) and indexed pools (poolN=32).
	for _, poolSz := range []int{4, 32} {
		for _, st := range []string{"between_tests", "open_test"} {
			t.Run(fmt.Sprintf("old_2019_date/pool_%d/%s", poolSz, st), func(t *testing.T) {
				subBg := bg[:poolSz]
				subNames := bgNames[:poolSz]
				mm2 := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm2.Close)
				mm2.SetExactMatching(true)
				mm2.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
				mm2.SeedRecordedWindows(windows)
				mm2.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, subBg, models.BaseTime, liveDay.Add(time.Hour))
				if st == "open_test" {
					mm2.SetMocksWithWindow([]*models.Mock{t2Own}, subBg, windows[1].Start, windows[1].End)
					mm2.ServeExactBackground(models.RecordedWithS12Routing, subNames, nil)
					mm2.ServeExactTest("test-2", []*models.Mock{t2Own})
				} else {
					mm2.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm2.ServeExactPool("after-test-1", subNames)
				}
				live2019 := buildTDSPauseRPC(
					"INSERT INTO orders (id, created_at, amount) VALUES (@p1, @p2, @p3)",
					"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
					[]string{"@p1", "@p2", "@p3"},
					[]string{"bbbbbbbb-1111-4111-8111-000000000003", "2019-01-15", "100"},
				)
				okOld, _, errOld := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live2019}, mm2)
				if errOld != nil {
					t.Fatalf("unexpected err: %v", errOld)
				}
				if okOld {
					t.Fatalf("pool=%d %s: new UUID + never-recorded 2019 date must be refused", poolSz, st)
				}
			})
		}
	}
}

// TestGenericAndTDS_ShapeBucket_PositiveListAndCrossPause verifies the eight
// extra value-plus-date cases (order-1001/order-1002 safe refusal; 12-hex
// container name, private IP, day_of_week 5/6, dated batch 202612270001, and
// sess:<uuid> unsafe/UUID classification; fixed birth date beside today's date;
// and a call recorded once in another pause not falsely marked NeverRecorded).
func TestGenericAndTDS_ShapeBucket_PositiveListAndCrossPause(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}

	// 1. Positive-list parity against dynamicval.MatchFieldValueVerdict:
	// every slot classified ShapeBucketSlotPlain MUST have MatchFieldValueVerdict
	// return VerdictDifferent on changed values; all non-Different families
	// (order-1001/1002, 12-hex, private IP, day_of_week 5/6, 202612270001,
	// sess:<uuid>, UUID containing YYYYMMDD, user1@example.com, thread labels,
	// comma-lists, bcrypt, 18-digit snowflakes, pid, client_port, expires_in,
	// otp, hour, month, FRIDAY, paths, compact timestamps, epoch floats) MUST
	// stay ShapeBucketSlotUnsafe or ShapeBucketSlotUUID (never Plain).
	type slotRow struct {
		name      string
		field     string
		recVal    string
		liveVal   string
		req       []byte
		wantClass integrations.ShapeBucketSlotClass
	}
	slotRows := []slotRow{
		{
			name:      "plain_number_is_safe",
			field:     "id",
			recVal:    "1500001",
			liveVal:   "8900001",
			req:       []byte(`{"op":"read","day":"2026-12-27","id":1500001}`),
			wantClass: integrations.ShapeBucketSlotPlain,
		},
		{
			name:      "plain_word_is_safe",
			field:     "region",
			recVal:    "EU",
			liveVal:   "US",
			req:       []byte(`{"op":"read","day":"2026-12-27","region":"EU"}`),
			wantClass: integrations.ShapeBucketSlotPlain,
		},
		{
			name:      "plain_alpha_email_is_safe",
			field:     "email",
			recVal:    "alice@example.com",
			liveVal:   "bob@example.com",
			req:       []byte(`{"op":"read","day":"2026-12-27","email":"alice@example.com"}`),
			wantClass: integrations.ShapeBucketSlotPlain,
		},
		{
			name:      "order_id_1001_unsafe_positive_list",
			field:     "order_id",
			recVal:    "order-1001",
			liveVal:   "order-1002",
			req:       []byte(`{"op":"read","day":"2026-12-27","order_id":"order-1001"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "container_12hex_unsafe",
			field:     "host",
			recVal:    "a1b2c3d4e5f6",
			liveVal:   "f6e5d4c3b2a1",
			req:       []byte(`{"op":"read","day":"2026-12-27","host":"a1b2c3d4e5f6"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "private_ip_unsafe",
			field:     "peer",
			recVal:    "10.0.1.5",
			liveVal:   "10.0.1.9",
			req:       []byte(`{"op":"read","day":"2026-12-27","peer":"10.0.1.5"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "day_of_week_unsafe",
			field:     "day_of_week",
			recVal:    "5",
			liveVal:   "6",
			req:       []byte(`{"op":"read","day":"2026-12-27","day_of_week":"5"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "dated_batch_number_unsafe",
			field:     "batch",
			recVal:    "202612270001",
			liveVal:   "202612280001",
			req:       []byte(`{"op":"read","day":"2026-12-27","batch":"202612270001"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "sess_prefixed_uuid_slot",
			field:     "tok",
			recVal:    "sess:aaaaaaaa-1111-4111-8111-000000000001",
			liveVal:   "sess:bbbbbbbb-1111-4111-8111-000000000002",
			req:       []byte(`{"op":"read","day":"2026-12-27","tok":"sess:aaaaaaaa-1111-4111-8111-000000000001"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "uuid_containing_yyyymmdd_stays_uuid_not_date",
			field:     "req_id",
			recVal:    "20261227-1111-4111-8111-000000000001",
			liveVal:   "20261228-1111-4111-8111-000000000002",
			req:       []byte(`{"op":"read","day":"2026-12-27","req_id":"20261227-1111-4111-8111-000000000001"}`),
			wantClass: integrations.ShapeBucketSlotUUID,
		},
		{
			name:      "numbered_email_unsafe",
			field:     "email",
			recVal:    "user1@example.com",
			liveVal:   "user2@example.com",
			req:       []byte(`{"op":"read","day":"2026-12-27","email":"user1@example.com"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "thread_pool_label_unsafe",
			field:     "worker",
			recVal:    "http-nio-8080-exec-1",
			liveVal:   "http-nio-8080-exec-2",
			req:       []byte(`{"op":"read","day":"2026-12-27","worker":"http-nio-8080-exec-1"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "comma_list_unsafe",
			field:     "ids",
			recVal:    "1,2,3",
			liveVal:   "3,2,1",
			req:       []byte(`{"op":"read","day":"2026-12-27","ids":"1,2,3"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "bcrypt_unsafe",
			field:     "hash",
			recVal:    "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy",
			liveVal:   "$2a$10$7EqJtq98hPqEX7fNZaFWoO5r4F9dJ8h4P2mK9lQ1sT3uV5wX7yZ9a",
			req:       []byte(`{"op":"read","day":"2026-12-27","hash":"$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "snowflake_18d_unsafe",
			field:     "sf",
			recVal:    "184467440737095516",
			liveVal:   "184467440737095599",
			req:       []byte(`{"op":"read","day":"2026-12-27","sf":"184467440737095516"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "pid_field_unsafe",
			field:     "pid",
			recVal:    "4210",
			liveVal:   "4211",
			req:       []byte(`{"op":"read","day":"2026-12-27","pid":4210}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "client_port_field_unsafe",
			field:     "client_port",
			recVal:    "51234",
			liveVal:   "51235",
			req:       []byte(`{"op":"read","day":"2026-12-27","client_port":51234}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "expires_in_field_unsafe",
			field:     "expires_in",
			recVal:    "3600",
			liveVal:   "3599",
			req:       []byte(`{"op":"read","day":"2026-12-27","expires_in":3600}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "otp_field_unsafe",
			field:     "otp",
			recVal:    "123456",
			liveVal:   "654321",
			req:       []byte(`{"op":"read","day":"2026-12-27","otp":"123456"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "weekday_name_unsafe",
			field:     "label",
			recVal:    "FRIDAY",
			liveVal:   "SATURDAY",
			req:       []byte(`{"op":"read","day":"2026-12-27","label":"FRIDAY"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "dated_download_path_unsafe",
			field:     "path",
			recVal:    "/downloads/INV-2026122701.pdf",
			liveVal:   "/downloads/INV-2026122801.pdf",
			req:       []byte(`{"op":"read","day":"2026-12-27","path":"/downloads/INV-2026122701.pdf"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
		{
			name:      "epoch_float_unsafe",
			field:     "ts",
			recVal:    "1798436000.123",
			liveVal:   "1798522400.456",
			req:       []byte(`{"op":"read","day":"2026-12-27","ts":"1798436000.123"}`),
			wantClass: integrations.ShapeBucketSlotUnsafe,
		},
	}
	judgeOpts := dynamicval.Options{RecordedAt: recDay, Now: liveDay, AppZone: time.UTC}
	for _, sr := range slotRows {
		t.Run(sr.name, func(t *testing.T) {
			live, ok := generic.ExtractGenericShapeBucketLive([][]byte{sr.req}, sr.req, nil, 0)
			if !ok || len(live.Slots) != 2 {
				t.Fatalf("Extract(%s): ok=%v len=%d, want ok=true len=2", sr.name, ok, len(live.Slots))
			}
			var gotSlot integrations.ShapeBucketSlot
			found := false
			for _, sl := range live.Slots {
				if sl.FieldName == sr.field {
					gotSlot = sl
					found = true
				}
			}
			if !found {
				t.Fatalf("%s: slot %q not found (slots=%+v)", sr.name, sr.field, live.Slots)
			}
			// Under the shared ShapeBucketIndex positive-list default, slots
			// may be extracted as ShapeBucketSlotPlain for preference/RefuseUnclear
			// hashing, while SafeDifferentBucketKeyWithOptions enforces D1 safety.
			_, safeDefault := dynamicval.SafeDifferentBucketKeyWithOptions(gotSlot.FieldName, gotSlot.Value, dynamicval.SafeDifferentKeyOptions{
				CaseInsensitive: gotSlot.CaseInsensitive,
			})
			isSafeByDefault := gotSlot.Class == integrations.ShapeBucketSlotPlain && safeDefault
			if sr.wantClass == integrations.ShapeBucketSlotUUID && gotSlot.Class != integrations.ShapeBucketSlotUUID {
				t.Fatalf("%s: slot %q class=%v, want UUID", sr.name, sr.field, gotSlot.Class)
			}
			if sr.wantClass == integrations.ShapeBucketSlotPlain && !isSafeByDefault {
				t.Fatalf("%s: slot %q class=%v safeDefault=%v, want default-safe Plain", sr.name, sr.field, gotSlot.Class, safeDefault)
			}
			if sr.wantClass == integrations.ShapeBucketSlotUnsafe && isSafeByDefault {
				t.Fatalf("%s: slot %q MUST NOT be default-safe (class=%v safeDefault=%v)", sr.name, sr.field, gotSlot.Class, safeDefault)
			}
			if isSafeByDefault {
				v, _, reason := dynamicval.MatchFieldValueVerdict(sr.field, sr.recVal, sr.liveVal, judgeOpts)
				if v != dynamicval.VerdictDifferent {
					t.Fatalf("%s: default-safe slot but MatchFieldValueVerdict(%q,%q,%q) = %v (%s), want VerdictDifferent",
						sr.name, sr.field, sr.recVal, sr.liveVal, v, reason)
				}
			}
		})
	}

	// 2. End-to-end: order-1001 vs order-1002 refused; fixed birth date beside
	// today's date answered when birth_date matches and refused when birth_date changes.
	const poolN = 24
	tdsReceipt := makeTDSReceiptBytes()
	t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true
	t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t2Own.TestModeInfo.IsFiltered = true

	t.Run("plain_id_1500001_vs_8900001_refused_via_positive_list", func(t *testing.T) {
		bg := make([]*models.Mock, poolN)
		bgNames := make([]string, poolN)
		for i := 0; i < poolN; i++ {
			nm := fmt.Sprintf("ord-%d", i)
			req := []byte(`{"op":"read","day":"2026-12-27","id":1500001}` + "\n")
			bg[i] = makeTDSGenericMock(nm, req, []byte(`{"id":1500001}`+"\n"), recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
			bgNames[i] = nm
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", bgNames)
		beforeQ := generic.GenericShapeBucketQueryCallsForTest()
		ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"op":"read","day":"2026-12-28","id":8900001}` + "\n")}, mm)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if ok {
			t.Fatalf("id=8900001 must be refused when only id=1500001 was recorded")
		}
		if afterQ := generic.GenericShapeBucketQueryCallsForTest(); afterQ <= beforeQ {
			t.Fatalf("ShapeBucketIndex.Query calls did not increment: before=%d after=%d", beforeQ, afterQ)
		}
	})

	t.Run("fixed_birth_date_beside_today", func(t *testing.T) {
		bg := make([]*models.Mock, poolN)
		bgNames := make([]string, poolN)
		for i := 0; i < poolN; i++ {
			nm := fmt.Sprintf("bday-%d", i)
			u := fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04x", i+1)
			req := buildTDSPauseRPC(
				"INSERT INTO profiles (id, birth_date, created_at) VALUES (@p1, @p2, @p3)",
				"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
				[]string{"@p1", "@p2", "@p3"},
				[]string{u, "1990-05-14", "2026-12-27"},
			)
			bg[i] = makeTDSGenericMock(nm, req, tdsReceipt, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
			bgNames[i] = nm
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", bgNames)

		sameBirth := buildTDSPauseRPC(
			"INSERT INTO profiles (id, birth_date, created_at) VALUES (@p1, @p2, @p3)",
			"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
			[]string{"@p1", "@p2", "@p3"},
			[]string{"7c9e6679-7425-40de-944b-e07fc1f90ae1", "1990-05-14", "2026-12-28"},
		)
		okSame, _, errSame := generic.FuzzyMatchForTest(ctx, logger, [][]byte{sameBirth}, mm)
		if errSame != nil || !okSame {
			t.Fatalf("unchanged fixed birth_date beside today's date must confirm: ok=%v err=%v", okSame, errSame)
		}
		diffBirth := buildTDSPauseRPC(
			"INSERT INTO profiles (id, birth_date, created_at) VALUES (@p1, @p2, @p3)",
			"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32)",
			[]string{"@p1", "@p2", "@p3"},
			[]string{"7c9e6679-7425-40de-944b-e07fc1f90ae2", "1991-06-20", "2026-12-28"},
		)
		okDiff, _, errDiff := generic.FuzzyMatchForTest(ctx, logger, [][]byte{diffBirth}, mm)
		if errDiff != nil {
			t.Fatalf("err: %v", errDiff)
		}
		if okDiff {
			t.Fatalf("changed fixed birth_date (1990-05-14 -> 1991-06-20) must be refused")
		}
	})

	t.Run("recorded_once_in_another_pause_not_never_recorded", func(t *testing.T) {
		// Record the bare-receipt write in pause 0 (before test-1) alongside 20
		// unrelated recordings so the pool exceeds genericShapeBucketMinPool.
		// Live call arrives in pause 1 (after test-1): index must NOT report
		// NeverRecorded (recording exists in pause 0).
		bg := make([]*models.Mock, 0, 22)
		bgNames := make([]string, 0, 22)
		reqP0 := buildTDSPauseRPC(
			"INSERT INTO cross_pause (id, created_at) VALUES (@p1, @p2)",
			"@p1 nvarchar(64),@p2 nvarchar(32)",
			[]string{"@p1", "@p2"},
			[]string{"9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21", "2026-12-27"},
		)
		bg = append(bg, makeTDSGenericMock("cp-p0-0", reqP0, tdsReceipt, recDay.Add(2*time.Second), meta, models.LifetimeSession))
		bgNames = append(bgNames, "cp-p0-0")
		for i := 0; i < 20; i++ {
			nm := fmt.Sprintf("cp-pad-%d", i)
			padReq := []byte(fmt.Sprintf("READ other %d\n", 1000+i))
			bg = append(bg, makeTDSGenericMock(nm, padReq, []byte("ok\n"), recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession))
			bgNames = append(bgNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", bgNames)

		liveP1 := buildTDSPauseRPC(
			"INSERT INTO cross_pause (id, created_at) VALUES (@p1, @p2)",
			"@p1 nvarchar(64),@p2 nvarchar(32)",
			[]string{"@p1", "@p2"},
			[]string{"e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60", "2026-12-28"},
		)
		okCP, _, errCP := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveP1}, mm)
		if errCP != nil || !okCP {
			t.Fatalf("bare-receipt write recorded in pause 0 must still be answered in pause 1 via shared pause rule: ok=%v err=%v", okCP, errCP)
		}
	})
}

// TestGenericAndTDS_ShapeBucket_1000Recordings_1cAnd200cCounted verifies the
// 1,000-recording everyday size for both 1 warm caller and 200 concurrent
// callers with bounded candidate visits.
func TestGenericAndTDS_ShapeBucket_1000Recordings_1cAnd200cCounted(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}

	const nRecs = 1000
	bg := make([]*models.Mock, nRecs)
	bgNames := make([]string, nRecs)
	for i := 0; i < nRecs; i++ {
		id := fmt.Sprintf("%d", 1500000+i)
		nm := fmt.Sprintf("r1k-%d", i)
		bg[i] = makeTDSGenericMock(
			nm,
			buildTDSDatedSelectRPC(id, "2026-12-27"),
			mkTDSPauseRowResp("own-"+id),
			recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond),
			meta,
			models.LifetimeSession,
		)
		bgNames[i] = nm
	}
	t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true
	t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t2Own.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
	mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
	mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})

	// Warm build on first call.
	warmReq := buildTDSDatedSelectRPC("8900000", "2026-12-28")
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{warmReq}, mm); err != nil || ok {
		t.Fatalf("warm call: ok=%v err=%v, want refused", ok, err)
	}

	// 1 warm caller must be O(1) visits and fast.
	generic.ResetCandidateVisitCounterForTest(true)
	t1Start := time.Now()
	ok1, _, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{buildTDSDatedSelectRPC("8900001", "2026-12-28")}, mm)
	wall1 := time.Since(t1Start)
	visits1 := generic.CandidateVisitCountForTest()
	generic.ResetCandidateVisitCounterForTest(false)
	if err1 != nil || ok1 {
		t.Fatalf("1c warm call: ok=%v err=%v, want refused", ok1, err1)
	}
	if visits1 > 50 {
		t.Fatalf("1c warm visits=%d > 50 on 1,000 recordings", visits1)
	}

	// 200 concurrent callers must stay bounded well under linear O(200 * 1000).
	const callers = 200
	generic.ResetCandidateVisitCounterForTest(true)
	t200Start := time.Now()
	var answered atomic.Int64
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		req := buildTDSDatedSelectRPC(fmt.Sprintf("%d", 8900100+i), "2026-12-28")
		go func(r []byte) {
			defer wg.Done()
			if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{r}, mm); err == nil && ok {
				answered.Add(1)
			}
		}(req)
	}
	wg.Wait()
	wall200 := time.Since(t200Start)
	visits200 := generic.CandidateVisitCountForTest()
	generic.ResetCandidateVisitCounterForTest(false)
	t.Logf("1000_RECS: 1c_warm=(visits=%d wall=%v) 200c=(answered=%d/200 visits=%d wall=%v)",
		visits1, wall1, answered.Load(), visits200, wall200)
	if answered.Load() != 0 {
		t.Fatalf("200c answered=%d, want 0/200", answered.Load())
	}
	if visits200 > 5000 {
		t.Fatalf("200c visits=%d > 5000 on 1,000 recordings", visits200)
	}
}

// TestTryGenericShapeBucketOpenRead_RefusedDoesNotPoisonAndKeepUnspent proves
// that per-caller refused mocks skip via ShapeBucketClaimSkipCaller without
// setting shared spentBits, and non-consuming presentOnly=false reads preserve
// spentBits via ShapeBucketClaimWonKeepUnspent.
func TestTryGenericShapeBucketOpenRead_RefusedDoesNotPoisonAndKeepUnspent(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}

	const poolN = 70
	bg := make([]*models.Mock, poolN)
	bgNames := make([]string, poolN)
	for i := 0; i < poolN; i++ {
		u := fmt.Sprintf("aaaaaaaa-4444-4444-8444-%012d", i)
		nm := fmt.Sprintf("bg-u-%02d", i)
		bg[i] = makeTDSGenericMock(
			nm,
			buildTDSBatchPacket("SELECT val FROM dbo.p1_uuid WHERE req_id = '"+u+"'"),
			buildTDSRowRespUTF16(fmt.Sprintf("val-%02d", i)),
			recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond),
			meta,
			models.LifetimeSession,
		)
		bgNames[i] = nm
	}
	t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1\n"), []byte("own-1\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true
	t2Own := makeTDSGenericMock("own-t2", []byte("READ own 2\n"), []byte("own-2\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t2Own.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
	mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
	mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})

	live1 := buildTDSBatchPacket("SELECT val FROM dbo.p1_uuid WHERE req_id = 'bbbbbbbb-4444-4444-8444-000000000001'")
	live2 := buildTDSBatchPacket("SELECT val FROM dbo.p1_uuid WHERE req_id = 'bbbbbbbb-4444-4444-8444-000000000002'")
	opts := dynamicval.Options{Now: liveDay, AppZone: time.UTC}

	// Caller 1 refuses bg[0] locally, with presentOnly=false (non-consuming).
	refused := map[any]struct{}{generic.GenericRefusedKeyForTest(bg[0]): {}}
	handled1, _, chosen1, _ := generic.TryGenericShapeBucketOpenReadForTest(ctx, mm, [][]byte{live1}, live1, bg, []*models.Mock{t2Own}, refused, opts, false)
	if !handled1 || chosen1 == nil {
		t.Fatalf("caller 1 (refused bg[0]): handled=%v chosen=%v, want bg[1]", handled1, chosen1)
	}
	if chosen1.Name == bg[0].Name {
		t.Fatalf("caller 1 must not win locally refused mock %q", bg[0].Name)
	}

	// Caller 2 has NO refusal on bg[0]: bg[0] must NOT have been poisoned in
	// shared spentBits by caller 1, so caller 2 must win bg[0].
	handled2, _, chosen2, _ := generic.TryGenericShapeBucketOpenReadForTest(ctx, mm, [][]byte{live2}, live2, bg, []*models.Mock{t2Own}, nil, opts, false)
	if !handled2 || chosen2 == nil || chosen2.Name != bg[0].Name {
		gotName := "<nil>"
		if chosen2 != nil {
			gotName = chosen2.Name
		}
		t.Fatalf("caller 2 must win unpoisoned %q, got handled=%v chosen=%q", bg[0].Name, handled2, gotName)
	}

	// Because presentOnly=false used ShapeBucketClaimWonKeepUnspent, a second
	// non-consuming call must still be able to win bg[0].
	handled3, _, chosen3, _ := generic.TryGenericShapeBucketOpenReadForTest(ctx, mm, [][]byte{live2}, live2, bg, []*models.Mock{t2Own}, nil, opts, false)
	if !handled3 || chosen3 == nil || chosen3.Name != bg[0].Name {
		gotName := "<nil>"
		if chosen3 != nil {
			gotName = chosen3.Name
		}
		t.Fatalf("repeatable presentOnly=false call must still win %q, got handled=%v chosen=%q", bg[0].Name, handled3, gotName)
	}
}
