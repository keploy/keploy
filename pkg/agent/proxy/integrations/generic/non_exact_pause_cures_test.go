package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSBatchBytes(sql string) []byte {
	allHeaders := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHeaders[0:4], 22)
	binary.LittleEndian.PutUint32(allHeaders[4:8], 18)
	binary.LittleEndian.PutUint16(allHeaders[8:10], 2)
	binary.LittleEndian.PutUint32(allHeaders[18:22], 1)

	u16 := utf16.Encode([]rune(sql))
	sqlBytes := make([]byte, len(u16)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(sqlBytes[i*2:], c)
	}
	payload := append(allHeaders, sqlBytes...)
	pkt := make([]byte, 8+len(payload))
	pkt[0] = 0x01 // SQL Batch
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 1
	copy(pkt[8:], payload)
	return pkt
}

func buildTDSNonExactTabularResp(val string) []byte {
	u16 := utf16.Encode([]rune(val))
	b := make([]byte, 8+len(u16)*2)
	b[0] = 0x04 // Tabular result
	b[1] = 0x01
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(b[8+i*2:], c)
	}
	return b
}

func mkTDSWriteMock(name, sql, respTag string, ts time.Time) *models.Mock {
	req := buildTDSBatchBytes(sql)
	resp := buildTDSNonExactTabularResp(respTag)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(req),
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(resp),
				}},
			}},
		},
	}
}

func mkMQTTBinMock(name string, ts time.Time, req, resp []byte) *models.Mock {
	var resPayloads []models.Payload
	if len(resp) > 0 {
		resPayloads = []models.Payload{{
			Origin: models.FromServer,
			Message: []models.OutputBinary{{
				Type: "binary",
				Data: base64.StdEncoding.EncodeToString(resp),
			}},
		}}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(req),
				}},
			}},
			GenericResponses: resPayloads,
		},
	}
}

func buildMQTTPublishPkt(hdr byte, topic string, pktID uint16, payload []byte) []byte {
	var body []byte
	body = append(body, byte(len(topic)>>8), byte(len(topic)))
	body = append(body, topic...)
	if (hdr>>1)&0x03 > 0 {
		body = append(body, byte(pktID>>8), byte(pktID))
	}
	body = append(body, payload...)
	var out []byte
	out = append(out, hdr)
	n := len(body)
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	out = append(out, body...)
	return out
}

func buildMQTTPubAckPkt(pktID uint16) []byte {
	return []byte{0x40, 0x02, byte(pktID >> 8), byte(pktID)}
}

func decodePayloadBytes(t *testing.T, payloads []models.Payload) []byte {
	t.Helper()
	var out []byte
	for _, p := range payloads {
		for _, m := range p.Message {
			if m.Type == "binary" {
				raw, err := base64.StdEncoding.DecodeString(m.Data)
				if err != nil {
					t.Fatalf("base64 decode failed: %v", err)
				}
				out = append(out, raw...)
			} else {
				out = append(out, []byte(m.Data)...)
			}
		}
	}
	return out
}

// slowPathMockManager wraps a real *proxy.MockManager while suppressing
// StagingGenerationByKind (returning 0) so fuzzyMatch takes the slow path
// (attempt == 1, GetSessionMocks) while still unwrapping to the real store via
// BaseMockDb. Used to prove differential parity between staged and slow paths.
type slowPathMockManager struct {
	*proxy.MockManager
}

func (w *slowPathMockManager) BaseMockDb() integrations.MockMemDb { return w.MockManager }
func (w *slowPathMockManager) StagingGenerationByKind(models.Kind) uint64 {
	return 0
}
func (w *slowPathMockManager) OutsideTestPool(models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	return nil, nil, false
}

// TestB1_ClosedWindowAsyncInWindowWriteServed_RealMockManager verifies that in
// default mode (ExactServing == false, ExactMatching == true), an async write
// recorded inside a test's window and replayed right after CloseActiveTestWindow
// is still value-matched and served, including when other tests also have
// data-carrying gap writes for the same table.
func TestB1_ClosedWindowAsyncInWindowWriteServed_RealMockManager(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-10 * time.Second)
	t2End := base.Add(-5 * time.Second)

	recTS := t1End.Add(-10 * time.Millisecond).Format(time.RFC3339)
	gapTS1 := t1Start.Add(-2 * time.Second).Format(time.RFC3339)
	gapTS2 := t1Start.Add(-1 * time.Second).Format(time.RFC3339)
	liveTS := base.Format(time.RFC3339)

	windows := []models.TestWindow{
		{Start: t1Start, End: t1End},
		{Start: t2Start, End: t2End},
	}

	t.Run("plain_async_in_window_insert", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm.SeedRecordedWindows(windows)

		inWinRec := mkTDSWriteMock(
			"audit-in-t1",
			fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('done', '%s')", recTS),
			"row-in-t1",
			t1End.Add(-10*time.Millisecond),
		)
		mm.SetMocksWithWindow(nil, []*models.Mock{inWinRec}, models.BaseTime, models.BaseTime)
		mm.SetMocksWithWindow(nil, []*models.Mock{inWinRec}, t1Start, t1End)
		mm.CloseActiveTestWindow()

		live := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('done', '%s')", liveTS))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("B1 plain: async in-window INSERT replayed after CloseActiveTestWindow MUST serve, got ok=%v err=%v", ok, err)
		}
		if !bytes.Equal(decodePayloadBytes(t, resp), buildTDSNonExactTabularResp("row-in-t1")) {
			t.Fatalf("B1 plain: wrong response payload served")
		}
	})

	t.Run("worse_variant_with_gap_data_inserts", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
		mm.SeedRecordedWindows(windows)

		gap1 := mkTDSWriteMock(
			"audit-gap-1",
			fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('done', '%s')", gapTS1),
			"row-gap-1-id-101",
			t1Start.Add(-2*time.Second),
		)
		gap2 := mkTDSWriteMock(
			"audit-gap-2",
			fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('done', '%s')", gapTS2),
			"row-gap-2-id-102",
			t1Start.Add(-1*time.Second),
		)
		inWinRec := mkTDSWriteMock(
			"audit-in-t1-unused",
			fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('done', '%s')", recTS),
			"row-in-t1-unused",
			t1End.Add(-10*time.Millisecond),
		)
		mm.SetMocksWithWindow(nil, []*models.Mock{gap1, gap2, inWinRec}, models.BaseTime, models.BaseTime)
		mm.SetMocksWithWindow(nil, []*models.Mock{gap1, gap2, inWinRec}, t1Start, t1End)
		mm.MarkMockAsUsed(*gap1)
		mm.MarkMockAsUsed(*gap2)
		mm.CloseActiveTestWindow()

		live := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('done', '%s')", liveTS))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("B1 worse variant: unused in-window INSERT MUST serve before gap guard refusal, got ok=%v err=%v", ok, err)
		}
		if !bytes.Equal(decodePayloadBytes(t, resp), buildTDSNonExactTabularResp("row-in-t1-unused")) {
			t.Fatalf("B1 worse variant: expected unused in-window response, got %q", string(decodePayloadBytes(t, resp)))
		}
	})

	// B1-rest worse variant: when test 1 closes with an UNUSED non-fitting
	// gap recording in the current pause AND a later test 2 recording, test 1's
	// late async write MUST get test 1's own recording first (leaving the gap
	// recording untouched), then the gap write gets its own gap recording, and
	// an extra gap write is refused without stealing test 2's recording.
	t.Run("worse_variant_unused_nonfitting_gap_in_current_pause", func(t *testing.T) {
		for _, slow := range []bool{false, true} {
			modeName := "staged"
			if slow {
				modeName = "slow"
			}
			t.Run(modeName, func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
				mm.SeedRecordedWindows(windows)

				gapUsed := mkTDSWriteMock(
					"audit-gap-earlier-used",
					fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('cache refreshed', '%s')", gapTS1),
					"row-gap-earlier-id-201",
					t1Start.Add(-2*time.Second),
				)
				gapCurUnused := mkTDSWriteMock(
					"audit-gap-cur-unused",
					fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('cleanup finished', '%s')", t1End.Add(2*time.Second).Format(time.RFC3339)),
					"row-gap-cur-id-202",
					t1End.Add(2*time.Second),
				)
				inT1 := mkTDSWriteMock(
					"audit-in-t1-order",
					fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('order created', '%s')", recTS),
					"row-in-t1-order-id-301",
					t1End.Add(-10*time.Millisecond),
				)
				inT2 := mkTDSWriteMock(
					"audit-in-t2-later",
					fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('cleanup finished', '%s')", t2Start.Add(time.Second).Format(time.RFC3339)),
					"row-in-t2-later-id-401",
					t2Start.Add(time.Second),
				)
				all := []*models.Mock{gapUsed, gapCurUnused, inT1, inT2}
				mm.SetMocksWithWindow(nil, all, models.BaseTime, models.BaseTime)
				mm.SetMocksWithWindow(nil, all, t1Start, t1End)
				mm.MarkMockAsUsed(*gapUsed)
				mm.CloseActiveTestWindow()

				var db integrations.MockMemDb = mm
				if slow {
					db = &slowPathMockManager{MockManager: mm}
				}

				liveOrder := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('order created', '%s')", liveTS))
				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveOrder}, db)
				if err1 != nil || !ok1 || !bytes.Equal(decodePayloadBytes(t, resp1), buildTDSNonExactTabularResp("row-in-t1-order-id-301")) {
					t.Fatalf("%s: late test-1 write MUST get its own recording, got ok=%v err=%v resp=%q", modeName, ok1, err1, string(decodePayloadBytes(t, resp1)))
				}
				liveCleanup := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_log(note, created_at) VALUES ('cleanup finished', '%s')", liveTS))
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCleanup}, db)
				if err2 != nil || !ok2 || !bytes.Equal(decodePayloadBytes(t, resp2), buildTDSNonExactTabularResp("row-gap-cur-id-202")) {
					t.Fatalf("%s: gap write MUST still get its own untouched gap recording, got ok=%v err=%v resp=%q", modeName, ok2, err2, string(decodePayloadBytes(t, resp2)))
				}
				ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCleanup}, db)
				if err3 == nil && ok3 {
					t.Fatalf("%s: extra gap write MUST be refused (never stealing test-2 recording), got resp=%q", modeName, string(decodePayloadBytes(t, resp3)))
				}
			})
		}
	})
}

// TestB2_OpenTestJoinedMQTTQoS1PublishWithGapTopic_M0AndM1 verifies that an
// open test's joined MQTT QoS 1 publish [P1, P2] -> [A1, A2] is NOT refused by
// the staged path when the same topic also has a gap/background publish, in
// both default mode (M0) and exact serving (M1).
func TestB2_OpenTestJoinedMQTTQoS1PublishWithGapTopic_M0AndM1(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1Start := now.Add(-10 * time.Second)
	t1End := now.Add(10 * time.Second)
	gapAt := t1Start.Add(-2 * time.Second)
	inWinAt := now

	q1Rec := buildMQTTPublishPkt(0x32, "orders/events", 11, []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"CREATED"}`))
	q2Rec := buildMQTTPublishPkt(0x32, "orders/events", 12, []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"PAID"}`))
	a1, a2 := buildMQTTPubAckPkt(11), buildMQTTPubAckPkt(12)
	gapRec := buildMQTTPublishPkt(0x32, "orders/events", 9, []byte(`{"id":"99999999-9999-4999-8999-999999999999","status":"EXPIRED"}`))
	gapAck := buildMQTTPubAckPkt(9)

	q1Live := buildMQTTPublishPkt(0x32, "orders/events", 21, []byte(`{"id":"aaaaaaaa-1111-4111-8111-111111111111","status":"CREATED"}`))
	q2Live := buildMQTTPublishPkt(0x32, "orders/events", 22, []byte(`{"id":"bbbbbbbb-2222-4222-8222-222222222222","status":"PAID"}`))
	extraBad := buildMQTTPublishPkt(0x32, "orders/events", 23, []byte(`{"id":"cccccccc-3333-4333-8333-333333333333","status":"REFUNDED"}`))

	for _, exactServing := range []bool{false, true} {
		name := "default_M0"
		if exactServing {
			name = "exact_M1"
		}
		t.Run(name, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
			mm.SeedRecordedWindows([]models.TestWindow{{Start: t1Start, End: t1End}})

			mJoined := mkMQTTBinMock("mqtt-qos1-joined", inWinAt, append(append([]byte(nil), q1Rec...), q2Rec...), append(append([]byte(nil), a1...), a2...))
			mGap := mkMQTTBinMock("mqtt-gap-expired", gapAt, gapRec, gapAck)
			if exactServing {
				mJoined.TestModeInfo.Lifetime = models.LifetimePerTest
				mGap.TestModeInfo.Lifetime = models.LifetimeSession
				mm.SetMocksWithWindowThreeTier([]*models.Mock{mJoined}, nil, []*models.Mock{mGap}, t1Start, t1End)
				mm.ServeExactTest("T-b2", []*models.Mock{mJoined})
			} else {
				// Default mode (ExactServing == false): pre-stage at BaseTime
				// just like real replay so SetEpoch > 0 and the staged path runs.
				mm.SetMocksWithWindow(nil, []*models.Mock{mJoined, mGap}, models.BaseTime, models.BaseTime)
				mm.SetMocksWithWindow(nil, []*models.Mock{mJoined, mGap}, t1Start, t1End)
			}

			ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q1Live}, mm)
			if err1 != nil || !ok1 || !bytes.Equal(decodePayloadBytes(t, resp1), a1) {
				t.Fatalf("%s: joined QoS 1 P1 MUST return A1, got ok=%v err=%v resp=%x want=%x", name, ok1, err1, decodePayloadBytes(t, resp1), a1)
			}
			ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q2Live}, mm)
			if err2 != nil || !ok2 || !bytes.Equal(decodePayloadBytes(t, resp2), a2) {
				t.Fatalf("%s: joined QoS 1 P2 MUST return A2, got ok=%v err=%v resp=%x want=%x", name, ok2, err2, decodePayloadBytes(t, resp2), a2)
			}
			okBad, _, errBad := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{extraBad}, mm)
			if errBad == nil && okBad {
				t.Fatalf("%s: extra changed publish after joined own consumed MUST be refused", name)
			}
		})
	}
}

// TestFA3_DefaultMode2000Writes_LeafIndexActiveFastPerCall proves that 2,000
// default-mode writes keep ownLeafHint active and cache outside-window
// ownership once per snapshot rather than recomputing per call.
func TestFA3_DefaultMode2000Writes_LeafIndexActiveFastPerCall(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1Start := now.Add(-10 * time.Second)
	t1End := now.Add(10 * time.Second)
	recTS := now.Add(-5 * time.Second).Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)

	const total = 2000
	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		sql := fmt.Sprintf("INSERT INTO orders_batch_%04d(sku, created_at) VALUES ('sku-%04d', '%s')", i, i, recTS)
		mocks[i] = mkTDSWriteMock(fmt.Sprintf("w-%04d", i), sql, fmt.Sprintf("r-%04d", i), now)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	mm.SeedRecordedWindows([]models.TestWindow{{Start: t1Start, End: t1End}})
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
	mm.SetMocksWithWindow(nil, mocks, t1Start, t1End)

	start := time.Now()
	for i := 0; i < 60; i++ {
		idx := (i * 31) % total
		live := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO orders_batch_%04d(sku, created_at) VALUES ('sku-%04d', '%s')", idx, idx, liveTS))
		ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
		if err != nil || !ok {
			t.Fatalf("write %d (idx=%d) failed: ok=%v err=%v", i, idx, ok, err)
		}
	}
	elapsed := time.Since(start)
	t.Logf("FA3 60 default-mode writes over %d mocks: %v (%v/call)", total, elapsed, elapsed/60)
	if elapsed > 10*time.Second {
		t.Fatalf("60 writes over 2,000 default-mode writes took %v (want leaf-indexed fast path)", elapsed)
	}
}

// TestFA4_ClosedWindowExtraCallRefused_IsolatedRedRow isolates the extra-call
// refusal assertion for closed-window outside writes carrying data so red-first
// proves refusal directly without an earlier assertion masking it.
func TestFA4_ClosedWindowExtraCallRefused_IsolatedRedRow(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-5 * time.Second)
	t2End := base.Add(5 * time.Second)
	p1At := t1Start.Add(-2 * time.Second)
	p2At := t1End.Add(2 * time.Second)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{Start: t1Start, End: t1End},
		{Start: t2Start, End: t2End},
	})
	p1 := mkTDSWriteMock("p1-extra", fmt.Sprintf("INSERT INTO v_more_one(tag, ts) VALUES ('same', '%s')", p1At.Format(time.RFC3339)), "row-id-1", p1At)
	p2 := mkTDSWriteMock("p2-extra", fmt.Sprintf("INSERT INTO v_more_one(tag, ts) VALUES ('same', '%s')", p2At.Format(time.RFC3339)), "row-id-2", p2At)
	mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2}, models.BaseTime, models.BaseTime)
	mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2}, t1Start, t1End)
	mm.MarkMockAsUsed(*p1)
	mm.MarkMockAsUsed(*p2)
	mm.CloseActiveTestWindow()

	liveExtra := buildTDSBatchBytes(fmt.Sprintf("INSERT INTO v_more_one(tag, ts) VALUES ('same', '%s')", base.Format(time.RFC3339)))
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExtra}, mm)
	if err == nil && ok {
		t.Fatalf("FA4: extra closed-window data-carrying write after all pause recordings used MUST be refused, got resp=%x", decodePayloadBytes(t, resp))
	}
}

// Test_StagedVsSlowPathParity_NonExactPauseGuard proves that the staged
// snapshot path (StagingGenerationByKind > 0) and the slow path
// (StagingGenerationByKind == 0 via slowPathMockManager) return identical
// serve/refuse decisions across B1, B2, and closed-window extra refusal.
func Test_StagedVsSlowPathParity_NonExactPauseGuard(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	t1Start := base.Add(-20 * time.Second)
	t1End := base.Add(-15 * time.Second)
	t2Start := base.Add(-5 * time.Second)
	t2End := base.Add(5 * time.Second)
	windows := []models.TestWindow{
		{Start: t1Start, End: t1End},
		{Start: t2Start, End: t2End},
	}

	type outcome struct {
		ok   bool
		resp []byte
	}
	runBoth := func(t *testing.T, scenario string, setup func() (*proxy.MockManager, [][]byte)) (outcome, outcome) {
		t.Helper()
		mmSnap, reqSnap := setup()
		t.Cleanup(mmSnap.Close)
		okS, respS, errS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), reqSnap, mmSnap)
		if errS != nil {
			t.Fatalf("%s staged err: %v", scenario, errS)
		}
		mmSlow, reqSlow := setup()
		t.Cleanup(mmSlow.Close)
		okL, respL, errL := generic.FuzzyMatchForTest(ctx, zap.NewNop(), reqSlow, &slowPathMockManager{MockManager: mmSlow})
		if errL != nil {
			t.Fatalf("%s slow err: %v", scenario, errL)
		}
		os := outcome{ok: okS, resp: decodePayloadBytes(t, respS)}
		ol := outcome{ok: okL, resp: decodePayloadBytes(t, respL)}
		if os.ok != ol.ok || !bytes.Equal(os.resp, ol.resp) {
			t.Fatalf("%s differential mismatch: staged=(ok=%v resp=%x) vs slow=(ok=%v resp=%x)", scenario, os.ok, os.resp, ol.ok, ol.resp)
		}
		return os, ol
	}

	t.Run("B1_async_in_window_after_close", func(t *testing.T) {
		recTS := t1End.Add(-10 * time.Millisecond).Format(time.RFC3339)
		liveTS := base.Format(time.RFC3339)
		os, _ := runBoth(t, "B1_plain", func() (*proxy.MockManager, [][]byte) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
			mm.SeedRecordedWindows(windows)
			rec := mkTDSWriteMock("q17-in-t1", fmt.Sprintf("INSERT INTO audit_q17(note, ts) VALUES ('ok', '%s')", recTS), "q17-r1", t1End.Add(-10*time.Millisecond))
			mm.SetMocksWithWindow(nil, []*models.Mock{rec}, models.BaseTime, models.BaseTime)
			mm.SetMocksWithWindow(nil, []*models.Mock{rec}, t1Start, t1End)
			mm.CloseActiveTestWindow()
			return mm, [][]byte{buildTDSBatchBytes(fmt.Sprintf("INSERT INTO audit_q17(note, ts) VALUES ('ok', '%s')", liveTS))}
		})
		if !os.ok {
			t.Fatalf("expected serve=true")
		}
	})

	t.Run("B2_mqtt_qos1_with_gap_topic", func(t *testing.T) {
		q1Rec := buildMQTTPublishPkt(0x32, "orders/events", 11, []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"CREATED"}`))
		q2Rec := buildMQTTPublishPkt(0x32, "orders/events", 12, []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"PAID"}`))
		a1, a2 := buildMQTTPubAckPkt(11), buildMQTTPubAckPkt(12)
		gapRec := buildMQTTPublishPkt(0x32, "orders/events", 9, []byte(`{"id":"99999999-9999-4999-8999-999999999999","status":"EXPIRED"}`))
		gapAck := buildMQTTPubAckPkt(9)
		q1Live := buildMQTTPublishPkt(0x32, "orders/events", 21, []byte(`{"id":"aaaaaaaa-1111-4111-8111-111111111111","status":"CREATED"}`))
		os, _ := runBoth(t, "B2_qos1", func() (*proxy.MockManager, [][]byte) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
			mm.SeedRecordedWindows(windows)
			mJ := mkMQTTBinMock("q17-j", t1Start.Add(time.Second), append(append([]byte(nil), q1Rec...), q2Rec...), append(append([]byte(nil), a1...), a2...))
			mG := mkMQTTBinMock("q17-g", t1Start.Add(-2*time.Second), gapRec, gapAck)
			mm.SetMocksWithWindow(nil, []*models.Mock{mJ, mG}, models.BaseTime, models.BaseTime)
			mm.SetMocksWithWindow(nil, []*models.Mock{mJ, mG}, t1Start, t1End)
			return mm, [][]byte{q1Live}
		})
		if !os.ok || !bytes.Equal(os.resp, a1) {
			t.Fatalf("expected serve=true resp=A1, got ok=%v resp=%x", os.ok, os.resp)
		}
	})

	t.Run("pause2_extra_refusal", func(t *testing.T) {
		p1At := t1Start.Add(-2 * time.Second)
		p2At := t1End.Add(2 * time.Second)
		os, _ := runBoth(t, "pause2_extra", func() (*proxy.MockManager, [][]byte) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return base, true })
			mm.SeedRecordedWindows(windows)
			p1 := mkTDSWriteMock("q17-p1", fmt.Sprintf("INSERT INTO v_more_one(tag, ts) VALUES ('same', '%s')", p1At.Format(time.RFC3339)), "row-id-1", p1At)
			p2 := mkTDSWriteMock("q17-p2", fmt.Sprintf("INSERT INTO v_more_one(tag, ts) VALUES ('same', '%s')", p2At.Format(time.RFC3339)), "row-id-2", p2At)
			mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2}, models.BaseTime, models.BaseTime)
			mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2}, t1Start, t1End)
			mm.MarkMockAsUsed(*p1)
			mm.MarkMockAsUsed(*p2)
			mm.CloseActiveTestWindow()
			return mm, [][]byte{buildTDSBatchBytes(fmt.Sprintf("INSERT INTO v_more_one(tag, ts) VALUES ('same', '%s')", base.Format(time.RFC3339)))}
		})
		if os.ok {
			t.Fatalf("expected refusal (ok=false), got ok=true")
		}
	})
}
