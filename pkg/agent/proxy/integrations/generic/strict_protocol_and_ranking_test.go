package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	yamlmockdb "go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func buildAMQPFrameStrict(ft byte, ch uint16, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	out[0] = ft
	binary.BigEndian.PutUint16(out[1:3], ch)
	binary.BigEndian.PutUint32(out[3:7], uint32(len(payload)))
	copy(out[7:], payload)
	out[7+len(payload)] = 0xce
	return out
}

func buildAMQPHeartbeat() []byte {
	return []byte{0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xce}
}

func buildAMQPPublishFull(ch uint16, exchange, routingKey string, corrID string, body []byte) []byte {
	// Method frame: basic.publish (60, 40)
	var mp []byte
	mp = binary.BigEndian.AppendUint16(mp, 60)
	mp = binary.BigEndian.AppendUint16(mp, 40)
	mp = binary.BigEndian.AppendUint16(mp, 0) // ticket
	mp = append(mp, byte(len(exchange)))
	mp = append(mp, exchange...)
	mp = append(mp, byte(len(routingKey)))
	mp = append(mp, routingKey...)
	mp = append(mp, 0) // flags

	// Content header frame (class 60, weight 0, bodySize, properties)
	var hp []byte
	hp = binary.BigEndian.AppendUint16(hp, 60)
	hp = binary.BigEndian.AppendUint16(hp, 0)
	hp = binary.BigEndian.AppendUint64(hp, uint64(len(body)))
	if corrID != "" {
		hp = binary.BigEndian.AppendUint16(hp, 1<<10) // correlation-id bit
		hp = append(hp, byte(len(corrID)))
		hp = append(hp, corrID...)
	} else {
		hp = binary.BigEndian.AppendUint16(hp, 0)
	}

	var out []byte
	out = append(out, buildAMQPFrameStrict(1, ch, mp)...)
	out = append(out, buildAMQPFrameStrict(2, ch, hp)...)
	out = append(out, buildAMQPFrameStrict(3, ch, body)...)
	return out
}

func buildAMQPConfirmSelect(ch uint16) []byte {
	var mp []byte
	mp = binary.BigEndian.AppendUint16(mp, 85)
	mp = binary.BigEndian.AppendUint16(mp, 10)
	mp = append(mp, 0) // nowait=false
	return buildAMQPFrameStrict(1, ch, mp)
}

func buildAMQPBasicAckReply(ch uint16, deliveryTag uint64) []byte {
	var mp []byte
	mp = binary.BigEndian.AppendUint16(mp, 60)
	mp = binary.BigEndian.AppendUint16(mp, 80)
	mp = binary.BigEndian.AppendUint64(mp, deliveryTag)
	mp = append(mp, 0)
	return buildAMQPFrameStrict(1, ch, mp)
}

func buildCQLFrame(ver byte, streamID int16, opcode byte, body []byte) []byte {
	out := make([]byte, 9+len(body))
	out[0] = ver
	out[1] = 0
	binary.BigEndian.PutUint16(out[2:4], uint16(streamID))
	out[4] = opcode
	binary.BigEndian.PutUint32(out[5:9], uint32(len(body)))
	copy(out[9:], body)
	return out
}

func buildCQLQueryBody(query string) []byte {
	var b []byte
	b = binary.BigEndian.AppendUint32(b, uint32(len(query)))
	b = append(b, query...)
	b = binary.BigEndian.AppendUint16(b, 0x0001) // consistency ONE
	b = append(b, 0x00)                          // flags
	return b
}

func wrapCassandraV5Segment(inner []byte, crc24 uint32, crc32Val uint32) []byte {
	// 6-byte header: 17-bit length + bit 17 is_self_contained=1 + 24-bit CRC24.
	hdr24 := uint32(len(inner)&0x1ffff) | (1 << 17)
	out := make([]byte, 6+len(inner)+4)
	out[0] = byte(hdr24)
	out[1] = byte(hdr24 >> 8)
	out[2] = byte(hdr24 >> 16)
	out[3] = byte(crc24)
	out[4] = byte(crc24 >> 8)
	out[5] = byte(crc24 >> 16)
	copy(out[6:], inner)
	binary.LittleEndian.PutUint32(out[6+len(inner):], crc32Val)
	return out
}

func buildCQLStartupBody(kv [][2]string) []byte {
	var b []byte
	b = binary.BigEndian.AppendUint16(b, uint16(len(kv)))
	for _, pair := range kv {
		b = binary.BigEndian.AppendUint16(b, uint16(len(pair[0])))
		b = append(b, pair[0]...)
		b = binary.BigEndian.AppendUint16(b, uint16(len(pair[1])))
		b = append(b, pair[1]...)
	}
	return b
}

func buildLDAPRequest(msgID byte, opTag byte, body []byte) []byte {
	op := append([]byte{opTag, byte(len(body))}, body...)
	id := []byte{0x02, 0x01, msgID}
	inner := append(id, op...)
	return append([]byte{0x30, byte(len(inner))}, inner...)
}

func buildBoltRun(cypher string) []byte {
	var payload []byte
	payload = append(payload, 0xb3, 0x10) // struct(3), RUN tag 0x10
	if len(cypher) <= 15 {
		payload = append(payload, byte(0x80|len(cypher)))
	} else {
		payload = append(payload, 0xd0, byte(len(cypher)))
	}
	payload = append(payload, cypher...)
	payload = append(payload, 0xa0, 0xa0) // empty params, empty extra
	// Wrap in Bolt chunked framing: [uint16 len][payload][0x00 0x00]
	out := make([]byte, 2+len(payload)+2)
	binary.BigEndian.PutUint16(out[0:2], uint16(len(payload)))
	copy(out[2:], payload)
	return out
}

func decodeMockRespBytes(t *testing.T, resp []models.Payload) []byte {
	t.Helper()
	var out []byte
	for _, p := range resp {
		if len(p.Message) != 1 {
			continue
		}
		if p.Message[0].Type == models.String {
			out = append(out, p.Message[0].Data...)
		} else {
			dec, err := base64.StdEncoding.DecodeString(p.Message[0].Data)
			if err != nil {
				t.Fatalf("decode response base64: %v", err)
			}
			out = append(out, dec...)
		}
	}
	return out
}

// TestGenericStrict_LastDoorFallback verifies the last-door fallback:
// Refuses when the released version picks a recording that judgeGenericPair refuses on
//
//	  the closed list (e.g. USD vs EUR with >0.9 Jaccard).
//	- Never resurrects a spent own write or another test's recording.
//
// Serves with one notice when the released version picks an unused recording and
//
//	judgeGenericPair gives no closed-list refusal.
func TestGenericStrict_LastDoorFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// 1. High-Jaccard (>0.94) closed-list diff MUST stay refused even at Last Door.
	recJSON := `{"op":"charge","merchant":"acme-store-prod-01","region":"us-east-1","customer":"cust-987654","item":"widget-deluxe-pack","currency":"USD","amount":4999}`
	liveDiff := `{"op":"charge","merchant":"acme-store-prod-01","region":"us-east-1","customer":"cust-987654","item":"widget-deluxe-pack","currency":"EUR","amount":4999}`
	mm := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("charge-usd", []byte(recJSON), []byte(`{"ok":true}`), models.LifetimePerTest, true, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveDiff)}, mm); err != nil || ok {
		t.Fatalf("Last Door MUST keep closed-list currency refusal: ok=%v err=%v", ok, err)
	}

	// 2. A byte-equal bare-receipt write ("OK") confirms on repeat, while a
	//    spent data-bearing own write ("ID=42") MUST NOT be resurrected by Last Door.
	mmWrite := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("write-once", `SET order:1 pending`, `OK`, models.LifetimePerTest, true, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`SET order:1 pending`)}, mmWrite); err != nil || !ok {
		t.Fatalf("first bare write must serve: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`SET order:1 pending`)}, mmWrite); err != nil || !ok {
		t.Fatalf("second byte-equal bare write (OK) MUST confirm (10:08): ok=%v err=%v", ok, err)
	}
	mmWriteData := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("write-once-data", `SET order:1 pending`, `ID=42`, models.LifetimePerTest, true, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`SET order:1 pending`)}, mmWriteData); err != nil || !ok {
		t.Fatalf("first data write must serve: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`SET order:1 pending`)}, mmWriteData); err != nil || ok {
		t.Fatalf("second spent data write (ID=42) MUST refuse (Last Door must never serve spent data write): ok=%v err=%v", ok, err)
	}

	// 3. Another test's recording MUST NOT be served by Last Door.
	ownT1 := mkGenericTextMock("t1-only", `{"op":"fetch_users","scope":"alpha"}`, `pong-t1`, models.LifetimePerTest, true, yesterday)
	ownT2 := mkGenericTextMock("t2-only", `{"op":"delete_orders","scope":"beta"}`, `pong-t2`, models.LifetimePerTest, true, yesterday.Add(time.Second))
	mmTwo := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmTwo.Close()
	mmTwo.SetMocksWithWindow([]*models.Mock{ownT1, ownT2}, nil, models.BaseTime, now.Add(time.Hour))
	mmTwo.ServeExactTest("T1", []*models.Mock{ownT1})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"delete_orders","scope":"beta"}`)}, mmTwo); err != nil || ok {
		t.Fatalf("Last Door MUST NOT serve T2's recording inside T1: ok=%v err=%v", ok, err)
	}

	// 4. Positive Last Door check: a 2-piece recording with a masked piece 0
	//    and literal piece 1 whose live piece 0 is multi-word non-command prose
	//  is declined by Pass 1 exact, Pass 2 masked, and Door (d), yet the released version
	//    findExactMatch(..., false) selects it and judgeMockRefusedByClosedList
	//    sees no closed-list refusal -> Last Door serves it with ONE Info notice.
	recLegacy := mkGenericTextMock("legacy-two-piece", "SECRET_TOKEN_ABC", "legacy-ok", models.LifetimePerTest, true, yesterday)
	recLegacy.Spec.GenericRequests = append(recLegacy.Spec.GenericRequests, models.Payload{
		Origin:  models.FromClient,
		Message: []models.OutputBinary{{Type: models.String, Data: "frame-v1"}},
	})
	recLegacy.Noise = []string{"^SECRET_TOKEN_ABC$"}
	mmLD := setupExactGenericMM(t, []*models.Mock{recLegacy})
	ldCore, ldLogs := observer.New(zapcore.InfoLevel)
	okLD, respLD, errLD := generic.FuzzyMatchForTest(ctx, zap.New(ldCore), [][]byte{[]byte("two words token"), []byte("frame-v1")}, mmLD)
	if errLD != nil || !okLD || string(decodeMockRespBytes(t, respLD)) != "legacy-ok" {
		t.Fatalf("Last Door positive rescue failed: ok=%v got=%q err=%v", okLD, string(decodeMockRespBytes(t, respLD)), errLD)
	}
	ldNotices := 0
	for _, e := range ldLogs.All() {
		if strings.Contains(e.Message, "served via last-door fallback") {
			ldNotices++
		}
	}
	if ldNotices != 1 {
		t.Fatalf("Last Door positive rescue want 1 Info notice, got %d", ldNotices)
	}
}

// TestGenericStrict_RabbitMQNoConfirmsAndHeartbeats verifies unconfirmed AMQP
// publishes and heartbeats:
//   - Pure AMQP heartbeat never needs a recording and returns 8-byte heartbeat.
//   - Live [P1] matches recorded [P1, hb], [hb, P1], and [P1, P2, P3] (each
//     recorded publish once, ignoring channel number).
//   - Three tests with 1 publish each against coalesced [P1, P2, P3] all serve.
//   - Exhausted no-confirm publish emits 1 notice and keeps connection open.
//   - Closed-list diff against an unconsumed recorded publish still refuses.
func TestGenericStrict_RabbitMQNoConfirmsAndHeartbeats(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// 1. Pure heartbeat needs ZERO recordings.
	mmEmpty := setupExactGenericMM(t, nil)
	hb := buildAMQPHeartbeat()
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{hb}, mmEmpty)
	if err != nil || !ok {
		t.Fatalf("pure AMQP heartbeat must serve with zero recordings: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(decodeMockRespBytes(t, resp), hb) {
		t.Fatalf("pure AMQP heartbeat must return 8-byte AMQP heartbeat, got %x", decodeMockRespBytes(t, resp))
	}

	// 2. Live [P1] matches recorded [P1, hb] and [hb, P1] even on another channel.
	p1Rec := buildAMQPPublishFull(1, "orders", "order.created", "11111111-1111-4111-8111-111111111111", []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"new"}`))
	p1Live := buildAMQPPublishFull(3, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1","status":"new"}`))
	for _, tc := range []struct {
		name string
		rec  []byte
	}{
		{"P1_then_hb", append(append([]byte(nil), p1Rec...), hb...)},
		{"hb_then_P1", append(append([]byte(nil), hb...), p1Rec...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("pub-"+tc.name, tc.rec, hb, models.LifetimePerTest, true, yesterday),
			})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p1Live}, mm); err != nil || !ok {
				t.Fatalf("live [P1] must match recorded %s: ok=%v err=%v", tc.name, ok, err)
			}
		})
	}

	// 2b. Answered AMQP RPC (queue.declare -> queue.declare-ok) with recorded
	//     leading heartbeat MUST match live [queue.declare] via matchAMQP091Frames.
	var qdPayload []byte
	qdPayload = binary.BigEndian.AppendUint16(qdPayload, 50) // queue class
	qdPayload = binary.BigEndian.AppendUint16(qdPayload, 10) // declare method
	qdPayload = binary.BigEndian.AppendUint16(qdPayload, 0)  // ticket
	qdPayload = append(qdPayload, byte(len("orders-q")))
	qdPayload = append(qdPayload, "orders-q"...)
	qdPayload = append(qdPayload, 0, 0, 0, 0, 0) // flags + empty args table
	qdFrame := buildAMQPFrameStrict(1, 1, qdPayload)
	var qdOKPayload []byte
	qdOKPayload = binary.BigEndian.AppendUint16(qdOKPayload, 50)
	qdOKPayload = binary.BigEndian.AppendUint16(qdOKPayload, 11)
	qdOKPayload = append(qdOKPayload, byte(len("orders-q")))
	qdOKPayload = append(qdOKPayload, "orders-q"...)
	qdOKPayload = binary.BigEndian.AppendUint32(qdOKPayload, 0)
	qdOKPayload = binary.BigEndian.AppendUint32(qdOKPayload, 1)
	qdOKFrame := buildAMQPFrameStrict(1, 1, qdOKPayload)
	mmRPC := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("amqp-hb-qd", append(append([]byte(nil), hb...), qdFrame...), qdOKFrame, models.LifetimePerTest, true, yesterday),
	})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{qdFrame}, mmRPC); err != nil || !ok || !bytes.Equal(decodeMockRespBytes(t, resp), qdOKFrame) {
		t.Fatalf("live [queue.declare] must match recorded [hb, queue.declare]: ok=%v err=%v", ok, err)
	}

	// 3. Coalesced [P1, P2, P3] recorded in background/session -> 3 tests x 1 publish each,
	//    then 4th publish (none left) emits 1 notice and keeps connection open.
	p2Rec := buildAMQPPublishFull(1, "orders", "order.updated", "22222222-2222-4222-8222-222222222222", []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"paid"}`))
	p3Rec := buildAMQPPublishFull(1, "orders", "order.shipped", "33333333-3333-4333-8333-333333333333", []byte(`{"id":"33333333-3333-4333-8333-333333333333","status":"sent"}`))
	coalesced := append(append(append([]byte(nil), p1Rec...), p2Rec...), p3Rec...)

	pubMock := mkGenericBinaryMock("rabbit-coalesced-p123", coalesced, hb, models.LifetimeSession, false, yesterday)
	pubMock.Spec.Metadata["type"] = "config"
	rpcMock := mkGenericTextMock("after-publish-rpc", `{"op":"health"}`, `{"ok":true}`, models.LifetimeSession, false, yesterday.Add(time.Second))
	rpcMock.Spec.Metadata["type"] = "config"

	mm3 := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm3.Close()
	mm3.SetMocksWithWindow(nil, []*models.Mock{pubMock, rpcMock}, models.BaseTime, now.Add(time.Hour))
	mm3.ServeExactBackground(models.RecordedWithS12Routing, []string{pubMock.Name, rpcMock.Name}, nil)
	mm3.ServeExactPool(models.PoolKeyNone, []string{pubMock.Name, rpcMock.Name})

	p2Live := buildAMQPPublishFull(2, "orders", "order.updated", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2","status":"paid"}`))
	p3Live := buildAMQPPublishFull(5, "orders", "order.shipped", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3","status":"sent"}`))
	p4Live := buildAMQPPublishFull(5, "orders", "order.extra", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa4", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa4","status":"extra"}`))

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	for i, live := range [][]byte{p1Live, p2Live, p3Live} {
		mm3.ServeExactTest(fmt.Sprintf("T-rabbit-%d", i+1), nil)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm3); err != nil || !ok {
			t.Fatalf("test %d publish failed against coalesced [P1,P2,P3]: ok=%v err=%v", i+1, ok, err)
		}
	}

	// 4. Exhausted publish on real net.Pipe() through MockOutgoing keeps connection open!
	mm3.ServeExactTest("T-rabbit-4-exhausted", nil)
	connCtx := context.WithValue(context.WithValue(ctx, models.ClientConnectionIDKey, "1"), models.DestConnectionIDKey, "1")
	clientConn, serverConn := net.Pipe()
	p := generic.New(logger)
	done := make(chan error, 1)
	go func() {
		done <- p.MockOutgoing(connCtx, serverConn, &models.ConditionalDstCfg{Port: 5672}, mm3, models.OutgoingOptions{})
	}()
	// Send exhausted P4 publish (no reply expected), then heartbeat (8-byte reply proves conn STILL OPEN!).
	if _, err := clientConn.Write(p4Live); err != nil {
		t.Fatalf("write p4Live: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, err := clientConn.Write(hb); err != nil {
		t.Fatalf("write hb after exhausted publish: %v", err)
	}
	_ = clientConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	gotHB := make([]byte, 8)
	if _, err := clientConn.Read(gotHB); err != nil {
		t.Fatalf("connection closed after exhausted AMQP publish (expected open conn + heartbeat reply): %v", err)
	}
	if !bytes.Equal(gotHB, hb) {
		t.Fatalf("expected heartbeat reply %x, got %x", hb, gotHB)
	}
	_ = clientConn.Close()
	_ = serverConn.Close()
	<-done

	exhaustNotices := 0
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "no-confirm publish/ack had no remaining recorded publish") {
			exhaustNotices++
		}
	}
	if exhaustNotices != 1 {
		t.Fatalf("expected 1 Info notice for exhausted AMQP publish, got %d", exhaustNotices)
	}

	// 5. Negative control: unconsumed own publish with SAME (exchange="orders",
	//    routing_key="order.created") and changed body ("status":"cancelled")
	//    MUST REFUSE; an unrelated leftover publish (different exchange or
	//    routing key) on an unconfirmed channel keeps the connection open with
	//    one notice.
	pOtherRoute := buildAMQPPublishFull(1, "billing", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa9", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa9","status":"new"}`))
	pBadBody := buildAMQPPublishFull(1, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa9", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa9","status":"cancelled"}`))
	mmRef := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("pub-orders", p1Rec, hb, models.LifetimePerTest, true, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pBadBody}, mmRef); err != nil || ok {
		t.Fatalf("changed AMQP body business word against same-route unconsumed publish MUST refuse: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pOtherRoute}, mmRef); err != nil || !ok {
		t.Fatalf("unconfirmed publish with unrelated leftover publish MUST keep connection open: ok=%v err=%v", ok, err)
	}

	// 6. Confirmed channel: after confirm.select on channel 1, an unrecorded
	//    publish on channel 1 MUST miss/refuse (not trigger no-confirm keep-open).
	confirmReq := buildAMQPConfirmSelect(1)
	confirmOk := buildAMQPFrameStrict(1, 1, []byte{0x00, 0x55, 0x00, 0x0b}) // confirm.select-ok (85, 11)
	mmConf := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("confirm-sel", confirmReq, confirmOk, models.LifetimePerTest, true, yesterday),
	})
	connCtx2 := context.WithValue(context.WithValue(ctx, models.ClientConnectionIDKey, "2"), models.DestConnectionIDKey, "2")
	c2, s2 := net.Pipe()
	p2 := generic.New(zap.NewNop())
	done2 := make(chan error, 1)
	go func() {
		done2 <- p2.MockOutgoing(connCtx2, s2, &models.ConditionalDstCfg{Port: 5672}, mmConf, models.OutgoingOptions{})
	}()
	if _, err := c2.Write(confirmReq); err != nil {
		t.Fatalf("write confirm.select: %v", err)
	}
	_ = c2.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	gotConf := make([]byte, len(confirmOk))
	if _, err := c2.Read(gotConf); err != nil {
		t.Fatalf("read confirm.select-ok: %v", err)
	}
	// Now publish on confirmed channel 1 with no publish mock -> MUST return error!
	pOnConfirmed := buildAMQPPublishFull(1, "orders", "order.created", "", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa8"}`))
	_, _ = c2.Write(pOnConfirmed)
	select {
	case err := <-done2:
		if err == nil {
			t.Fatal("publish on confirmed channel with no recording MUST fail with mismatch error, got nil")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("confirmed-channel publish should have returned mismatch error instead of keeping conn open")
	}
	_ = c2.Close()
	_ = s2.Close()
}

// TestGenericStrict_JSONIntReachesDynamicVal verifies that generic delegates
// all JSON integer fields (including 6-digit integers and host.processId) to
// dynamicval with their real field name while business quantities still refuse.
func TestGenericStrict_JSONIntReachesDynamicVal(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// Business quantity 1 vs 2 still refuses with dynamicval_different on field "qty".
	kind, reason, place := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"op":"order","qty":1,"host":{"processId":1234}}`),
		[]byte(`{"op":"order","qty":2,"host":{"processId":1234}}`),
		opts,
	)
	if kind != "different" || reason != "dynamicval_different" || place != "qty" {
		t.Fatalf("qty 1 vs 2 want different/dynamicval_different/qty, got %s/%s/%s", kind, reason, place)
	}

	// Non-vacuous proof that the 6-digit plain-integer fast path is gone:
	// hook opts.IsKnownValue (invoked by dynamicval at entry) and verify
	// dynamicval actually receives both 6-digit integers with
	// fieldName="processId". Restoring a pre-dynamicval 6-digit plain-int fast
	// path skips opts.IsKnownValue and fails this test immediately.
	seenByJudge := make(map[string]bool)
	optsHook := dynamicval.Options{
		RecordedAt: yesterday,
		Now:        now,
		IsKnownValue: func(v string) bool {
			seenByJudge[v] = true
			return false
		},
	}
	kPid, _, placePid := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"messageId":"11111111-1111-4111-8111-111111111111","host":{"processId":104218,"machineName":"app-1"}}`),
		[]byte(`{"messageId":"22222222-2222-4222-8222-222222222222","host":{"processId":209914,"machineName":"app-1"}}`),
		optsHook,
	)
	if !seenByJudge["104218"] || !seenByJudge["209914"] {
		t.Fatalf("6-digit JSON integer host.processId MUST reach dynamicval (seen=%v)", seenByJudge)
	}
	if kPid == "different" && placePid != "processId" {
		t.Fatalf("host.processId delegation must pass fieldName=processId, got kind=%s place=%s", kPid, placePid)
	}
}

// TestGenericStrict_Oversized2MiBBinaryRankingAndRefusals verifies oversized
// payload handling: >2 MiB binary fits rank after every normal fit and refuse
// text vs binary, AMQP vs non-AMQP, and binary opcode mismatches.
func TestGenericStrict_Oversized2MiBBinaryRankingAndRefusals(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	smallRec := append([]byte{0x01, 0x01, 0x00, 0x40, 0x00, 0x00, 0x01, 0x00}, bytes.Repeat([]byte{0xaa, 0xbb}, 28)...)
	smallLive := append([]byte(nil), smallRec...)
	smallLive[len(smallLive)-1] ^= 0x01

	bigRec := make([]byte, 3*1024*1024)
	bigRec[0], bigRec[1] = 0x01, 0x01
	binary.BigEndian.PutUint16(bigRec[2:4], 4096)
	for i := 8; i < len(bigRec); i++ {
		bigRec[i] = byte((i*31 + 7) & 0xff)
	}
	bigLive := append([]byte(nil), bigRec...)
	bigLive[len(bigLive)-1] ^= 0xff

	for _, bigFirst := range []bool{true, false} {
		name := "small_first"
		if bigFirst {
			name = "big_3mib_first"
		}
		t.Run(name, func(t *testing.T) {
			mSmall := mkGenericBinaryMock("small-tds", smallRec, []byte("small-ans"), models.LifetimePerTest, true, yesterday)
			mBig := mkGenericBinaryMock("big-3mib-tds", bigRec, []byte("big-ans"), models.LifetimePerTest, true, yesterday.Add(time.Second))
			mocks := []*models.Mock{mSmall, mBig}
			if bigFirst {
				mocks = []*models.Mock{mBig, mSmall}
			}
			mm := setupExactGenericMM(t, mocks)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{smallLive}, mm)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "small-ans" {
				t.Fatalf("order=%s: small live call MUST pick small-ans (never stolen by 3MiB): ok=%v got=%q err=%v", name, ok, string(decodeMockRespBytes(t, resp)), err)
			}
			ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bigLive}, mm)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "big-ans" {
				t.Fatalf("order=%s: 3MiB live call MUST pick big-ans: ok=%v got=%q err=%v", name, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		})
	}

	// Refusals on >2 MiB payloads: text vs binary, AMQP vs non-AMQP, binary opcode diff.
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}
	bigText := bytes.Repeat([]byte("A"), 2*1024*1024+128)
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, bigText, bigRec, opts); k != "different" {
		t.Fatalf("oversized text vs binary MUST refuse, got %s", k)
	}
	bigAMQP := buildAMQPPublishFull(1, "ex", "rk", "", make([]byte, 2*1024*1024+64))
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, bigAMQP, bigRec, opts); k != "different" {
		t.Fatalf("oversized AMQP vs non-AMQP MUST refuse, got %s", k)
	}
	bigTDS1 := append([]byte(nil), bigRec...)
	bigTDS3 := append([]byte(nil), bigRec...)
	bigTDS3[0] = 0x03 // TDS RPC vs SQLBatch
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, bigTDS1, bigTDS3, opts); k != "different" {
		t.Fatalf("oversized TDS packet type 0x01 vs 0x03 MUST refuse, got %s", k)
	}
}

// TestGenericStrict_AMQPChannelOrderAndResponseRewrite verifies:
//   - Prefer same channel among equal fits (ch=1 before ch=2).
//   - Accept other channel when same channel is not present, AND rewrite only
//     answer frames on the changed request channel (preserving ch=0 and other
//     channels such as a consumer's basic.deliver).
func TestGenericStrict_AMQPChannelOrderAndResponseRewrite(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	recCh2 := buildAMQPPublishFull(2, "orders", "order.created", "22222222-2222-4222-8222-222222222222", []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"ok"}`))
	recCh1 := buildAMQPPublishFull(1, "orders", "order.created", "11111111-1111-4111-8111-111111111111", []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"ok"}`))
	ackCh2 := buildAMQPBasicAckReply(2, 200)
	ackCh1 := buildAMQPBasicAckReply(1, 100)

	// Recorded ch=2 FIRST, ch=1 SECOND; live arrives on ch=1 -> prefers ch=1 first!
	mCh2 := mkGenericBinaryMock("pub-ch2", recCh2, ackCh2, models.LifetimePerTest, true, yesterday)
	mCh1 := mkGenericBinaryMock("pub-ch1", recCh1, ackCh1, models.LifetimePerTest, true, yesterday.Add(time.Second))
	mm := setupExactGenericMM(t, []*models.Mock{mCh2, mCh1})

	live1 := buildAMQPPublishFull(1, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1","status":"ok"}`))
	ok, resp1, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live1}, mm)
	if err != nil || !ok {
		t.Fatalf("call 1 on ch=1 failed: ok=%v err=%v", ok, err)
	}
	b1 := decodeMockRespBytes(t, resp1)
	if gotCh := binary.BigEndian.Uint16(b1[1:3]); gotCh != 1 {
		t.Fatalf("call 1 want ch=1, got ch=%d", gotCh)
	}
	if gotTag := binary.BigEndian.Uint64(b1[11:19]); gotTag != 100 {
		t.Fatalf("call 1 should prefer recorded ch=1 (deliveryTag=100), got tag=%d", gotTag)
	}

	// Second live call ALSO on ch=1: only recorded ch=2 remains -> MUST serve AND rewrite channel to 1!
	live2 := buildAMQPPublishFull(1, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2","status":"ok"}`))
	ok, resp2, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live2}, mm)
	if err != nil || !ok {
		t.Fatalf("call 2 on ch=1 against recorded ch=2 MUST serve: ok=%v err=%v", ok, err)
	}
	b2 := decodeMockRespBytes(t, resp2)
	if gotCh := binary.BigEndian.Uint16(b2[1:3]); gotCh != 1 {
		t.Fatalf("answer served from ch=2 recording MUST carry live channel 1, got ch=%d", gotCh)
	}
	if gotTag := binary.BigEndian.Uint64(b2[11:19]); gotTag != 200 {
		t.Fatalf("call 2 should come from mCh2 (deliveryTag=200), got tag=%d", gotTag)
	}
	// Stored mock mCh2 must remain unmodified (still ch=2).
	origBytes, _ := base64.StdEncoding.DecodeString(mCh2.Spec.GenericResponses[0].Message[0].Data)
	if binary.BigEndian.Uint16(origBytes[1:3]) != 2 {
		t.Fatalf("stored mock mCh2 was mutated!")
	}
}

// TestGenericStrict_AccentedUTF8AndUUIDWindows verifies:
//   - 6-byte accented UTF-8 words (French Payée/Reçue, Fermé/Livré, Spanish
//     Niños/Señor, Portuguese Verão, German Schön) are NEVER misread as 8-byte
//     microsecond epoch timestamps (single recording & two in reversed order).
//   - Accented JSON/AMQP pairs (quantité 5/6, número 7/8, año 2026/2025,
//     Fermé/Livré) are REFUSED (never matched as unclear 16-byte UUID windows).
func TestGenericStrict_AccentedUTF8AndUUIDWindows(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 6-byte accented UTF-8 words preceded by 0x00 0x06 length prefix in
	// a binary Cassandra-like bound-value frame (NOT near the 2-hour clock).
	mkBoundWordFrame := func(word string) []byte {
		if len(word) != 6 {
			t.Fatalf("word %q must be 6 UTF-8 bytes, got %d", word, len(word))
		}
		var b []byte
		b = append(b, 0x04, 0x00, 0x00, 0x01, 0x0a) // CQL v4 EXECUTE header
		body := append([]byte{0x00, 0x04, 0xde, 0xad, 0xbe, 0xef, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x06}, []byte(word)...)
		b = binary.BigEndian.AppendUint32(b, uint32(len(body)))
		b = append(b, body...)
		return b
	}

	utf8Pairs := [][2]string{
		{"Payée", "Reçue"},
		{"Fermé", "Livré"},
		{"Niños", "Señor"},
		{"Verão", "Botão"},
		{"Schön", "Böser"},
	}

	for _, pair := range utf8Pairs {
		t.Run("UTF8_"+pair[0]+"_vs_"+pair[1], func(t *testing.T) {
			fA := mkBoundWordFrame(pair[0])
			fB := mkBoundWordFrame(pair[1])
			kind, _, _ := generic.JudgeGenericPairForTest(ctx, fA, fB, opts)
			if kind == "app_made" {
				t.Fatalf("%q vs %q MUST NOT be served as app_made binary timestamp", pair[0], pair[1])
			}
			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("rec-A", fA, []byte("ans-"+pair[0]), models.LifetimePerTest, true, yesterday),
				mkGenericBinaryMock("rec-B", fB, []byte("ans-"+pair[1]), models.LifetimePerTest, true, yesterday.Add(time.Second)),
			})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{fB}, mm)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ans-"+pair[1] {
				t.Fatalf("reversed order for %q: ok=%v got=%q err=%v", pair[1], ok, string(decodeMockRespBytes(t, resp)), err)
			}
		})
	}

	accentedPairs := []struct {
		name string
		rec  string
		live string
	}{
		{"quantite_5_vs_6", `{"quantité":5,"sku":"A1"}`, `{"quantité":6,"sku":"A1"}`},
		{"numero_7_vs_8", `{"número":7,"sku":"A1"}`, `{"número":8,"sku":"A1"}`},
		{"ano_2026_vs_2025", `{"año":2026,"sku":"A1"}`, `{"año":2025,"sku":"A1"}`},
		{"ferme_vs_livre", `{"statut":"Fermé","sku":"A1"}`, `{"statut":"Livré","sku":"A1"}`},
	}
	for _, tc := range accentedPairs {
		t.Run("Accented_"+tc.name, func(t *testing.T) {
			recWire := buildAMQPPublishFull(1, "orders", "order.event", "", []byte(tc.rec))
			liveWire := buildAMQPPublishFull(1, "orders", "order.event", "", []byte(tc.live))
			if k, _, _ := generic.JudgeGenericPairForTest(ctx, recWire, liveWire, opts); k != "different" {
				t.Fatalf("AMQP %s MUST refuse, got %s", tc.name, k)
			}
			binRec := append([]byte{0x00, 0x01, 0x02, 0x03}, []byte(tc.rec)...)
			binLive := append([]byte{0x00, 0x01, 0x02, 0x03}, []byte(tc.live)...)
			if k, _, _ := generic.JudgeGenericPairForTest(ctx, binRec, binLive, opts); k != "different" {
				t.Fatalf("binary-prefixed %s MUST refuse (not unclear UUID), got %s", tc.name, k)
			}
		})
	}
}

// TestGenericStrict_ProtocolRulesAndRanking verifies CQL STARTUP map order,
// Cassandra v5 parallel ranking, binary reads repeat, start-up repeat, SMTP
// angle brackets, command token count, whole-masked binary ranking, tie-back
// ID preference, oversized prefix reuse, and paged response exclusion.
func TestGenericStrict_ProtocolRulesAndRanking(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 1. CQL STARTUP unordered map (gocql).
	t.Run("CQL_STARTUP_unordered", func(t *testing.T) {
		rec := buildCQLFrame(0x04, 1, 0x01, buildCQLStartupBody([][2]string{
			{"CQL_VERSION", "3.0.0"},
			{"DRIVER_NAME", "gocql"},
		}))
		liveReordered := buildCQLFrame(0x04, 2, 0x01, buildCQLStartupBody([][2]string{
			{"DRIVER_NAME", "gocql"},
			{"CQL_VERSION", "3.0.0"},
		}))
		liveDiffComp := buildCQLFrame(0x04, 2, 0x01, buildCQLStartupBody([][2]string{
			{"CQL_VERSION", "3.0.0"},
			{"COMPRESSION", "lz4"},
		}))
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, rec, liveReordered, opts); k == "different" {
			t.Fatalf("CQL STARTUP reordered map MUST serve, got %s", k)
		}
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, rec, liveDiffComp, opts); k != "different" {
			t.Fatalf("CQL STARTUP different keys MUST refuse, got %s", k)
		}
	})

	// 2. Cassandra v5 parallel queries ranked by similarity (q(2), q(1) reversed).
	t.Run("Cassandra_v5_parallel_similarity", func(t *testing.T) {
		q1Rec := wrapCassandraV5Segment(buildCQLFrame(0x05, 1, 0x07, buildCQLQueryBody("SELECT * FROM users WHERE tenant = 'alpha-org' AND id = 1001")), 0x112233, 0xaabbcc01)
		q2Rec := wrapCassandraV5Segment(buildCQLFrame(0x05, 2, 0x07, buildCQLQueryBody("SELECT * FROM orders WHERE region = 'eu-west-2' AND code = 2002")), 0x445566, 0xaabbcc02)
		// Replay in reversed order with different stream IDs & CRCs.
		q2Live := wrapCassandraV5Segment(buildCQLFrame(0x05, 10, 0x07, buildCQLQueryBody("SELECT * FROM orders WHERE region = 'eu-west-2' AND code = 2002")), 0x778899, 0xdeadbe02)
		q1Live := wrapCassandraV5Segment(buildCQLFrame(0x05, 11, 0x07, buildCQLQueryBody("SELECT * FROM users WHERE tenant = 'alpha-org' AND id = 1001")), 0xabcdef, 0xdeadbe01)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cql-v5-q1", q1Rec, []byte("row-q1"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("cql-v5-q2", q2Rec, []byte("row-q2"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		ok, r2, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q2Live}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, r2)) != "row-q2" {
			t.Fatalf("Cassandra v5 q2Live want row-q2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, r2)), err)
		}
		ok, r1, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q1Live}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, r1)) != "row-q1" {
			t.Fatalf("Cassandra v5 q1Live want row-q1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, r1)), err)
		}
	})

	// 3. Binary reads repeat on Door (b) (LDAP Search, CQL SELECT/OPTIONS/PREPARE, memcached binary get, Bolt MATCH).
	t.Run("Binary_reads_repeat", func(t *testing.T) {
		mcGet := make([]byte, 28)
		mcGet[0] = 0x80
		mcGet[1] = 0x00 // Get
		binary.BigEndian.PutUint16(mcGet[2:4], 4)
		copy(mcGet[24:], "key1")

		reads := []struct {
			name string
			wire []byte
		}{
			{"ldap_search", buildLDAPRequest(1, 0x63, []byte{0x04, 0x04, 'd', 'c', '=', 'a'})},
			{"cql_select", buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM items"))},
			{"cql_options", buildCQLFrame(0x04, 1, 0x05, nil)},
			{"cql_prepare", buildCQLFrame(0x04, 1, 0x09, buildCQLQueryBody("SELECT id FROM items WHERE id=?"))},
			{"memcached_bin_get", mcGet},
			{"bolt_match_read", buildBoltRun("MATCH (u:User) RETURN u.id")},
		}
		for _, tc := range reads {
			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("rd-"+tc.name, tc.wire, []byte("ok-"+tc.name), models.LifetimePerTest, true, yesterday),
			})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.wire}, mm); err != nil || !ok {
				t.Fatalf("%s call 1 failed: ok=%v err=%v", tc.name, ok, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.wire}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ok-"+tc.name {
				t.Fatalf("%s repeat call 2 MUST serve: ok=%v got=%q err=%v", tc.name, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}

		// Bolt write MATCH ... DELETE with a bare receipt ("deleted") confirms
		// on byte-equal repeat, while a spent data-bearing Bolt write ("ID=42")
		// MUST refuse on repeat!
		boltDel := buildBoltRun("MATCH (u:User) DELETE u")
		mmBoltW := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bolt-del", boltDel, []byte("deleted"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltDel}, mmBoltW); !ok {
			t.Fatal("bolt delete bare call 1 failed")
		}
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltDel}, mmBoltW); !ok {
			t.Fatal("bolt delete bare receipt repeat call 2 MUST confirm (10:08)")
		}
		mmBoltWData := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bolt-del-data", boltDel, []byte("ID=42"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltDel}, mmBoltWData); !ok {
			t.Fatal("bolt delete data call 1 failed")
		}
		if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltDel}, mmBoltWData); ok {
			t.Fatal("bolt delete spent data write (ID=42) repeat call 2 MUST refuse")
		}
	})

	// 4. Start-up recording repeated across tests 1, 2, and 3 -> served ALL 3 times.
	t.Run("Startup_repeat_3_tests", func(t *testing.T) {
		boot := mkGenericTextMock("boot-cfg", `{"op":"fetch_schema","v":1}`, `{"schema":"v1"}`, models.LifetimeSession, false, yesterday)
		boot.Spec.Metadata["type"] = "config"
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{boot}, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{boot.Name})
		for i := 1; i <= 3; i++ {
			mm.ServeExactTest(fmt.Sprintf("T-startup-%d", i), nil)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"fetch_schema","v":1}`)}, mm)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != `{"schema":"v1"}` {
				t.Fatalf("test %d MUST serve start-up recording: ok=%v got=%q err=%v", i, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}
	})

	// 5. SMTP <address> refused for RCPT TO and MAIL FROM.
	t.Run("SMTP_angle_brackets", func(t *testing.T) {
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte("RCPT TO:<alice@example.com>\r\n"), []byte("RCPT TO:<bob@example.com>\r\n"), opts); k != "different" {
			t.Fatalf("RCPT TO alice vs bob MUST refuse, got %s", k)
		}
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte("MAIL FROM:<alice@example.com>\r\n"), []byte("MAIL FROM:<bob@example.com>\r\n"), opts); k != "different" {
			t.Fatalf("MAIL FROM alice vs bob MUST refuse, got %s", k)
		}
	})

	// 6. Different token count after same plain command = refused; free text = Unclear.
	t.Run("Command_token_count", func(t *testing.T) {
		if k, r, _ := generic.JudgeGenericPairForTest(ctx, []byte("get a\r\n"), []byte("get a b\r\n"), opts); k != "different" || r != "item_count" {
			t.Fatalf("'get a' vs 'get a b' MUST refuse with item_count, got %s/%s", k, r)
		}
		if k, r, _ := generic.JudgeGenericPairForTest(ctx, []byte("get a\r\n"), []byte("get\r\n"), opts); k != "different" || r != "item_count" {
			t.Fatalf("'get a' vs 'get' MUST refuse with item_count, got %s/%s", k, r)
		}
		if k, r, _ := generic.JudgeGenericPairForTest(ctx, []byte("PUB orders.created 5\r\n"), []byte("PUB orders.created INBOX.1 5\r\n"), opts); k != "different" || r != "item_count" {
			t.Fatalf("NATS PUB reply subject added MUST refuse with item_count, got %s/%s", k, r)
		}
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte("Hello friendly world today.\n"), []byte("Hello world.\n"), opts); k == "different" {
			t.Fatalf("free text MUST remain Unclear, got %s", k)
		}
	})

	// 7. Whole-masked binary piece treated as Unclear and ranked LAST.
	t.Run("Whole_masked_binary_ranked_last", func(t *testing.T) {
		secretBin := []byte{0x01, 0x02, 0x03, 0x04, 0xde, 0xad, 0xbe, 0xef}
		secretB64 := base64.StdEncoding.EncodeToString(secretBin)
		maskedMock := mkGenericBinaryMock("masked-bin", secretBin, []byte("masked-ans"), models.LifetimePerTest, true, yesterday)
		maskedMock.Noise = []string{secretB64}

		normalRec := `{"op":"ping","id":"11111111-1111-4111-8111-111111111111"}`
		normalMock := mkGenericTextMock("normal-json", normalRec, "normal-ans", models.LifetimePerTest, true, yesterday.Add(time.Second))

		mm := setupExactGenericMM(t, []*models.Mock{maskedMock, normalMock})
		liveJSON := `{"op":"ping","id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"}`
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveJSON)}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "normal-ans" {
			t.Fatalf("whole-masked binary MUST rank last behind normal fit: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	// 8. Prefer same Cassandra stream ID / LDAP message ID among equal fits.
	t.Run("Prefer_same_stream_and_ldap_id", func(t *testing.T) {
		qStream9 := buildCQLFrame(0x04, 9, 0x07, buildCQLQueryBody("SELECT * FROM t WHERE ts = '2026-12-23T10:00:00Z'"))
		qStream7 := buildCQLFrame(0x04, 7, 0x07, buildCQLQueryBody("SELECT * FROM t WHERE ts = '2026-12-23T10:00:01Z'"))
		qLive7 := buildCQLFrame(0x04, 7, 0x07, buildCQLQueryBody("SELECT * FROM t WHERE ts = '2026-12-25T10:00:00Z'"))
		mmCQL := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cql-s9", qStream9, []byte("ans-s9"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("cql-s7", qStream7, []byte("ans-s7"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{qLive7}, mmCQL)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ans-s7" {
			t.Fatalf("CQL stream ID 7 preference failed: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		ldap9 := buildLDAPRequest(9, 0x63, []byte("(whenChanged>=20261223100000.0Z)"))
		ldap4 := buildLDAPRequest(4, 0x63, []byte("(whenChanged>=20261223100001.0Z)"))
		ldapLive4 := buildLDAPRequest(4, 0x63, []byte("(whenChanged>=20261225100000.0Z)"))
		mmLDAP := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("ldap-9", ldap9, []byte("ldap-ans-9"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("ldap-4", ldap4, []byte("ldap-ans-4"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldapLive4}, mmLDAP)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ldap-ans-4" {
			t.Fatalf("LDAP message ID 4 preference failed: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	// 9. 1 x 3 MiB call vs 10,000 recordings parses live prefix once and finishes quickly.
	t.Run("Oversized_3mib_vs_10000_recordings", func(t *testing.T) {
		const n = 10000
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n-1; i++ {
			req := fmt.Sprintf(`{"op":"small","idx":%d}`, i)
			mocks = append(mocks, mkGenericTextMock(fmt.Sprintf("sm-%05d", i), req, "ok", models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Microsecond)))
		}
		bigPrefix := `{"op":"upload","id":"11111111-1111-4111-8111-111111111111","blob":"`
		bigPayload := make([]byte, 3*1024*1024)
		copy(bigPayload, bigPrefix)
		for i := len(bigPrefix); i < len(bigPayload)-2; i++ {
			bigPayload[i] = 'x'
		}
		bigPayload[len(bigPayload)-2] = '"'
		bigPayload[len(bigPayload)-1] = '}'
		mocks = append(mocks, mkGenericBinaryMock("big-upload", bigPayload, []byte("uploaded"), models.LifetimePerTest, true, yesterday.Add(time.Second)))

		liveBig := append([]byte(nil), bigPayload...)
		copy(liveBig[21:57], "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1")

		mm := setupExactGenericMM(t, mocks)
		start := time.Now()
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBig}, mm)
		dur := time.Since(start)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "uploaded" {
			t.Fatalf("3MiB vs 10k failed: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		t.Logf("OVERSIZED_3MIB_VS_10000_MS=%.2f", float64(dur.Microseconds())/1000.0)
	})

	// 10. 1 own + 1,000 background look-alikes serves own & bg fast.
	t.Run("Background_1000_lookalikes_timing", func(t *testing.T) {
		const nBg = 1000
		own := mkGenericTextMock("own-async", fmt.Sprintf(`{"op":"publish","ts":"%s","queue":"jobs"}`, yesterday.UTC().Format(time.RFC3339)), "own-ok", models.LifetimePerTest, true, yesterday)
		bgMocks := make([]*models.Mock, 0, nBg)
		bgNames := make([]string, 0, nBg)
		for i := 0; i < nBg; i++ {
			name := fmt.Sprintf("bg-la-%04d", i)
			ts := yesterday.Add(-time.Hour + time.Duration(i)*time.Second).UTC().Format(time.RFC3339)
			req := fmt.Sprintf(`{"op":"publish","ts":"%s","queue":"jobs"}`, ts)
			m := mkGenericTextMock(name, req, fmt.Sprintf("bg-ok-%d", i), models.LifetimePerTest, false, yesterday.Add(-time.Hour+time.Duration(i)*time.Millisecond))
			bgMocks = append(bgMocks, m)
			bgNames = append(bgNames, name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{own}, bgMocks, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, bgNames)
		mm.ServeExactTest("T-bg-1k", []*models.Mock{own})

		start := time.Now()
		ok, r1, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"publish","ts":"%s","queue":"jobs"}`, now.Add(time.Second).UTC().Format(time.RFC3339)))}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, r1)) != "own-ok" {
			t.Fatalf("1k bg call 1 want own-ok: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, r1)), err)
		}
		ok, r2, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"publish","ts":"%s","queue":"jobs"}`, now.Add(2*time.Second).UTC().Format(time.RFC3339)))}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, r2)) != "bg-ok-0" {
			t.Fatalf("1k bg call 2 want bg-ok-0: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, r2)), err)
		}
		dur := time.Since(start)
		t.Logf("BG_1000_LOOKALIKES_2CALLS_MS=%.2f", float64(dur.Microseconds())/1000.0)
	})

	// 11. Non-ASCII plain words refuse & refused probes leave zero trace.
	t.Run("NonASCII_refusal_and_zero_trace_probe", func(t *testing.T) {
		if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(`{"drink":"café"}`), []byte(`{"drink":"thé"}`), opts); k != "different" {
			t.Fatalf("non-ASCII café vs thé MUST refuse, got %s", k)
		}
		rec := mkGenericTextMock("probe-rec", `{"id":"11111111-1111-4111-8111-111111111111","status":"paid"}`, "ok", models.LifetimePerTest, true, yesterday)
		mm := setupExactGenericMM(t, []*models.Mock{rec})
		core, logs := observer.New(zapcore.InfoLevel)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1","status":"void"}`)}, mm); err != nil || ok {
			t.Fatalf("refused probe must return ok=false: ok=%v err=%v", ok, err)
		}
		if got := generic.DynamicEchoBoundCountForTest(mm); got != 0 {
			t.Fatalf("refused probe leaked %d bindings", got)
		}
		if logs.Len() != 0 {
			t.Fatalf("refused probe emitted %d Info logs", logs.Len())
		}
	})

	// 12. Every leaf reaches dynamicval & paged Cassandra responses are not lent.
	t.Run("Leaf_reaches_judge_and_no_paged_loan", func(t *testing.T) {
		if k, _, place := generic.JudgeGenericPairForTest(ctx, []byte(`{"duration_ms":12}`), []byte(`{"duration_ms":12.5}`), opts); k == "different" && place != "duration_ms" {
			t.Fatalf("12 vs 12.5 must reach judge with field duration_ms, got %s/%s", k, place)
		}
		if k, _, place := generic.JudgeGenericPairForTest(ctx, []byte(`{"note":""}`), []byte(`{"note":"hello"}`), opts); k == "different" && place != "note" {
			t.Fatalf("empty text vs text must reach judge with field note, got %s/%s", k, place)
		}
		if k, _, place := generic.JudgeGenericPairForTest(ctx, []byte(`{"created_at":"2026-12-23T10:00:00Z"}`), []byte(`{"created_at":1798192800}`), opts); k == "different" && place != "created_at" {
			t.Fatalf("mixed scalar kind must reach judge with field created_at, got %s/%s", k, place)
		}

		cqlReq := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT * FROM catalog"))
		mkCQLRowsResp := func(flags uint32) []byte {
			var body []byte
			body = binary.BigEndian.AppendUint32(body, 0x0002)
			body = binary.BigEndian.AppendUint32(body, flags)
			body = binary.BigEndian.AppendUint32(body, 1)
			out := make([]byte, 9+len(body))
			out[0] = 0x84
			out[4] = 0x08
			binary.BigEndian.PutUint32(out[5:9], uint32(len(body)))
			copy(out[9:], body)
			return out
		}
		pagedBg := mkGenericBinaryMock("bg-cql-paged", cqlReq, mkCQLRowsResp(0x0002), models.LifetimeSession, false, yesterday)
		mmPaged := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmPaged.Close()
		mmPaged.SetMocksWithWindow(nil, []*models.Mock{pagedBg}, models.BaseTime, now.Add(time.Hour))
		mmPaged.ServeExactBackground(models.RecordedWithS12Routing, []string{pagedBg.Name}, nil)
		mmPaged.ServeExactPool(models.PoolKeyNone, []string{pagedBg.Name})
		mmPaged.ServeExactTest("T-paged", nil)
		pagedCore, pagedLogs := observer.New(zapcore.InfoLevel)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(pagedCore), [][]byte{cqlReq}, mmPaged); err != nil || !ok {
			t.Fatalf("unused paged Cassandra RESULT:ROWS MUST be lent once from background: ok=%v err=%v", ok, err)
		}
		if pagedLogs.Len() != 1 {
			t.Fatalf("paged background loan MUST emit 1 Info notice, got %d", pagedLogs.Len())
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlReq}, mmPaged); err != nil || ok {
			t.Fatalf("spent paged Cassandra RESULT:ROWS MUST NOT repeat forever from background: ok=%v err=%v", ok, err)
		}

		wholeBg := mkGenericBinaryMock("bg-cql-whole", cqlReq, mkCQLRowsResp(0x0000), models.LifetimeSession, false, yesterday)
		mmWhole := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmWhole.Close()
		mmWhole.SetMocksWithWindow(nil, []*models.Mock{wholeBg}, models.BaseTime, now.Add(time.Hour))
		mmWhole.ServeExactBackground(models.RecordedWithS12Routing, []string{wholeBg.Name}, nil)
		mmWhole.ServeExactPool(models.PoolKeyNone, []string{wholeBg.Name})
		mmWhole.ServeExactTest("T-whole", nil)
		for i := 1; i <= 2; i++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlReq}, mmWhole); err != nil || !ok {
				t.Fatalf("complete Cassandra RESULT:ROWS call %d MUST be lent and repeatable from background: ok=%v err=%v", i, ok, err)
			}
		}
	})
}

func buildAMQPBasicDeliverFrame(ch uint16, consumerTag string, deliveryTag uint64) []byte {
	var mp []byte
	mp = binary.BigEndian.AppendUint16(mp, 60) // class Basic
	mp = binary.BigEndian.AppendUint16(mp, 60) // method Deliver
	mp = append(mp, byte(len(consumerTag)))
	mp = append(mp, consumerTag...)
	mp = binary.BigEndian.AppendUint64(mp, deliveryTag)
	mp = append(mp, 0x00, 0x00, 0x00) // redelivered=0, exchange="", routing_key=""
	return buildAMQPFrameStrict(1, ch, mp)
}

func buildAMQPChannelCloseFrame(ch uint16) []byte {
	var mp []byte
	mp = binary.BigEndian.AppendUint16(mp, 20) // class Channel
	mp = binary.BigEndian.AppendUint16(mp, 40) // method Close
	mp = binary.BigEndian.AppendUint16(mp, 200)
	mp = append(mp, 0x00) // reply-text ""
	mp = binary.BigEndian.AppendUint16(mp, 0)
	mp = binary.BigEndian.AppendUint16(mp, 0)
	return buildAMQPFrameStrict(1, ch, mp)
}

func buildAMQPPublishWithUserID(ch uint16, exchange, routingKey, userID string, body []byte) []byte {
	var mp []byte
	mp = binary.BigEndian.AppendUint16(mp, 60)
	mp = binary.BigEndian.AppendUint16(mp, 40)
	mp = binary.BigEndian.AppendUint16(mp, 0)
	mp = append(mp, byte(len(exchange)))
	mp = append(mp, exchange...)
	mp = append(mp, byte(len(routingKey)))
	mp = append(mp, routingKey...)
	mp = append(mp, 0)

	var props []byte
	var flags uint16 = (1 << 15) | (1 << 4) // content-type + user-id
	ct := "application/json"
	props = append(props, byte(len(ct)))
	props = append(props, ct...)
	props = append(props, byte(len(userID)))
	props = append(props, userID...)

	var hp []byte
	hp = binary.BigEndian.AppendUint16(hp, 60)
	hp = binary.BigEndian.AppendUint16(hp, 0)
	hp = binary.BigEndian.AppendUint64(hp, uint64(len(body)))
	hp = binary.BigEndian.AppendUint16(hp, flags)
	hp = append(hp, props...)

	var out []byte
	out = append(out, buildAMQPFrameStrict(1, ch, mp)...)
	out = append(out, buildAMQPFrameStrict(2, ch, hp)...)
	if len(body) > 0 {
		out = append(out, buildAMQPFrameStrict(3, ch, body)...)
	}
	return out
}

func buildTDSUTF16Packet(pktType byte, sql string) []byte {
	var utf16 []byte
	for i := 0; i < len(sql); i++ {
		utf16 = append(utf16, sql[i], 0x00)
	}
	totalLen := 8 + len(utf16)
	out := make([]byte, totalLen)
	out[0] = pktType
	out[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(out[2:4], uint16(totalLen))
	copy(out[8:], utf16)
	return out
}

func encodePackStreamStr(s string) []byte {
	if len(s) <= 15 {
		return append([]byte{byte(0x80 | len(s))}, s...)
	}
	if len(s) <= 255 {
		return append([]byte{0xd0, byte(len(s))}, s...)
	}
	var out []byte
	out = append(out, 0xd1)
	out = binary.BigEndian.AppendUint16(out, uint16(len(s)))
	return append(out, s...)
}

func buildBoltChunkedMessage(msg []byte) []byte {
	var out []byte
	out = binary.BigEndian.AppendUint16(out, uint16(len(msg)))
	out = append(out, msg...)
	out = append(out, 0x00, 0x00)
	return out
}

func buildBoltRunWithParams(cypher string, kv [][2]string) []byte {
	var msg []byte
	msg = append(msg, 0xb3, 0x10) // struct(3), RUN(0x10)
	msg = append(msg, encodePackStreamStr(cypher)...)
	msg = append(msg, byte(0xa0|len(kv))) // tiny map
	for _, pair := range kv {
		msg = append(msg, encodePackStreamStr(pair[0])...)
		msg = append(msg, encodePackStreamStr(pair[1])...)
	}
	msg = append(msg, 0xa0) // empty extra map
	return buildBoltChunkedMessage(msg)
}

func buildBoltLogonWithParams(kv [][2]string) []byte {
	var msg []byte
	msg = append(msg, 0xb1, 0x6a) // struct(1), LOGON(0x6a)
	msg = append(msg, byte(0xa0|len(kv)))
	for _, pair := range kv {
		msg = append(msg, encodePackStreamStr(pair[0])...)
		msg = append(msg, encodePackStreamStr(pair[1])...)
	}
	return buildBoltChunkedMessage(msg)
}

// TestGenericStrict_AMQPNoConfirmLeftoverPublishesAndRepeatedEqual verifies:
//   - Spring/Celery no-confirm publishes when unrelated publishes remain left
//     over (e.g. [P1,P2] recorded in test 1, [P3,P4] in test 2, test 2 sends P2)
//     keep the connection open with one notice instead of closing it.
//   - Repeated equal unconfirmed publish after [P, hb] does not close at Door (b).
//   - Coalesced live [P1, P2, P3] matches 3 single recorded publishes.
//   - Concurrent unconfirmed publishes consume each recorded unit once (-race).
//   - Pipelined [publish(confirmed ch=1), channel.close(ch=1)] keeps ch=1 confirmed.
func TestGenericStrict_AMQPNoConfirmLeftoverPublishesAndRepeatedEqual(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	hb := buildAMQPHeartbeat()

	// 1. Leftover unrelated publishes in test 2: [P3(order.paid), P4(order.shipped)]
	//    are left in test 2, live test 2 sends P2(order.created) -> MUST keep open!
	p2 := buildAMQPPublishFull(1, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2","kind":"created"}`))
	p3 := buildAMQPPublishFull(1, "orders", "order.paid", "33333333-3333-4333-8333-333333333333", []byte(`{"id":"33333333-3333-4333-8333-333333333333","kind":"paid"}`))
	p4 := buildAMQPPublishFull(1, "orders", "order.shipped", "44444444-4444-4444-8444-444444444444", []byte(`{"id":"44444444-4444-4444-8444-444444444444","kind":"shipped"}`))
	merged34 := append(append([]byte(nil), p3...), p4...)
	core, logs := observer.New(zapcore.InfoLevel)
	mmLeft := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("test2-p34", merged34, hb, models.LifetimePerTest, true, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{p2}, mmLeft); err != nil || !ok {
		t.Fatalf("unconfirmed P2 with unrelated leftover [P3,P4] MUST keep connection open: ok=%v err=%v", ok, err)
	}
	if logs.Len() == 0 {
		t.Fatal("expected one Info notice for unmatched unconfirmed publish with unrelated leftovers")
	}

	// 2. Repeated equal unconfirmed publish [P] after [P] is consumed MUST NOT
	//    be rejected at Door (b) and close the net.Pipe() connection!
	pFixed := buildAMQPPublishFull(1, "orders", "order.ping", "", []byte(`{"kind":"ping"}`))
	mmRep := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("pub-fixed-once", pFixed, hb, models.LifetimePerTest, true, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pFixed}, mmRep); err != nil || !ok {
		t.Fatalf("first fixed publish must succeed: ok=%v err=%v", ok, err)
	}
	// Second identical live publish hits Door (b), yet MUST stay open (exhausted)!
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pFixed}, mmRep); err != nil || !ok {
		t.Fatalf("repeated equal unconfirmed publish MUST NOT close at Door (b): ok=%v err=%v", ok, err)
	}

	// 3. Reverse direction: 3 single recorded publishes, 1 coalesced live [P1, P2, P3].
	r1 := buildAMQPPublishFull(1, "orders", "r.1", "11111111-1111-4111-8111-111111111111", []byte(`{"id":"11111111-1111-4111-8111-111111111111","k":"1"}`))
	r2 := buildAMQPPublishFull(1, "orders", "r.2", "22222222-2222-4222-8222-222222222222", []byte(`{"id":"22222222-2222-4222-8222-222222222222","k":"2"}`))
	r3 := buildAMQPPublishFull(1, "orders", "r.3", "33333333-3333-4333-8333-333333333333", []byte(`{"id":"33333333-3333-4333-8333-333333333333","k":"3"}`))
	l1 := buildAMQPPublishFull(2, "orders", "r.1", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1","k":"1"}`))
	l2 := buildAMQPPublishFull(2, "orders", "r.2", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2","k":"2"}`))
	l3 := buildAMQPPublishFull(2, "orders", "r.3", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3","k":"3"}`))
	liveCoalesced := append(append(append([]byte(nil), l1...), l2...), l3...)
	mmRev := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("single-1", r1, hb, models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("single-2", r2, hb, models.LifetimePerTest, true, yesterday.Add(time.Second)),
		mkGenericBinaryMock("single-3", r3, hb, models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCoalesced}, mmRev); err != nil || !ok {
		t.Fatalf("coalesced live [P1,P2,P3] vs 3 single recorded publishes must serve: ok=%v err=%v", ok, err)
	}

	// 4. Concurrent unconfirmed publishes against [P1, P2] under -race.
	mmConc := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("conc-p12", append(append([]byte(nil), r1...), r2...), hb, models.LifetimePerTest, true, yesterday),
	})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, live := range [][]byte{l1, l2} {
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{payload}, mmConc); err != nil || !ok {
				errs <- fmt.Errorf("concurrent publish failed: ok=%v err=%v", ok, err)
			}
		}(live)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 5. Pipelined [publish(confirmed ch=1), channel.close(ch=1)] after confirm.select:
	//    channel.close in the tail MUST NOT clear confirm state before the publish is matched.
	confirmReq := buildAMQPConfirmSelect(1)
	confirmOk := buildAMQPFrameStrict(1, 1, []byte{0x00, 0x55, 0x00, 0x0b})
	chCloseReq := buildAMQPChannelCloseFrame(1)
	chCloseOk := buildAMQPFrameStrict(1, 1, []byte{0x00, 0x14, 0x00, 0x29})
	mmPipe := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("pipe-confirm", confirmReq, confirmOk, models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("pipe-close", chCloseReq, chCloseOk, models.LifetimePerTest, true, yesterday.Add(time.Second)),
	})
	connCtx := context.WithValue(context.WithValue(ctx, models.ClientConnectionIDKey, "3"), models.DestConnectionIDKey, "3")
	cConn, sConn := net.Pipe()
	pr := generic.New(zap.NewNop())
	done := make(chan error, 1)
	go func() {
		done <- pr.MockOutgoing(connCtx, sConn, &models.ConditionalDstCfg{Port: 5672}, mmPipe, models.OutgoingOptions{})
	}()
	if _, err := cConn.Write(confirmReq); err != nil {
		t.Fatalf("write confirmReq: %v", err)
	}
	_ = cConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, len(confirmOk))
	if _, err := cConn.Read(buf); err != nil {
		t.Fatalf("read confirmOk: %v", err)
	}
	// Send unrecorded publish + channel.close in ONE write on confirmed ch=1 -> MUST error (refused)!
	pipelined := append(append([]byte(nil), pFixed...), chCloseReq...)
	_, _ = cConn.Write(pipelined)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pipelined unrecorded publish + channel.close on confirmed channel MUST refuse, got nil")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("pipelined confirmed publish + channel.close should have returned mismatch error")
	}
	_ = cConn.Close()
	_ = sConn.Close()
}

// TestGenericStrict_AMQPHeartbeatRecordedDeliveryFirst verifies that a recorded
// [heartbeat] -> [heartbeat, basic.deliver M] delivers M first instead of being
// hijacked by the bare heartbeat fallback, while an unrecorded heartbeat still
// returns an 8-byte AMQP heartbeat.
func TestGenericStrict_AMQPHeartbeatRecordedDeliveryFirst(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	hb := buildAMQPHeartbeat()
	deliver := buildAMQPBasicDeliverFrame(1, "ctag-1", 42)
	hbPlusDeliver := append(append([]byte(nil), hb...), deliver...)

	mm := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("hb-with-deliver", hb, hbPlusDeliver, models.LifetimePerTest, true, yesterday),
	})
	// Call 1: MUST return recorded [heartbeat, basic.deliver M]!
	ok, resp1, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{hb}, mm)
	if err != nil || !ok {
		t.Fatalf("recorded heartbeat with delivery failed: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(decodeMockRespBytes(t, resp1), hbPlusDeliver) {
		t.Fatalf("recorded heartbeat MUST deliver server push M; got %x want %x", decodeMockRespBytes(t, resp1), hbPlusDeliver)
	}
	// Call 2: no recorded heartbeat left -> falls back to bare 8-byte heartbeat!
	ok, resp2, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{hb}, mm)
	if err != nil || !ok {
		t.Fatalf("unrecorded heartbeat fallback failed: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(decodeMockRespBytes(t, resp2), hb) {
		t.Fatalf("unrecorded heartbeat fallback want 8-byte heartbeat, got %x", decodeMockRespBytes(t, resp2))
	}
}

// TestGenericStrict_LargeBinarySetExactHighestSimilarity verifies that with
// >32 similar binary recordings (e.g. 40 SQL Server UTF-16 queries or 40
// Cassandra v5 parallel queries), every candidate is ranked and the exact
// highest-similarity recording wins (never stopping early at index 0).
func TestGenericStrict_LargeBinarySetExactHighestSimilarity(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// 1. 40 SQL Server UTF-16 SELECT queries differing in user_id and expires_at.
	const n = 40
	tdsMocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		sql := fmt.Sprintf("SELECT id, name, balance FROM dbo.accounts WHERE user_id = @p1 AND tenant = 'acme-corp' AND tag = 'USR-%04d-ACCT' AND expires_at > '2026-12-23T10:%02d:00Z'", i+1, i%60)
		tdsMocks[i] = mkGenericBinaryMock(
			fmt.Sprintf("tds-q-%02d", i+1),
			buildTDSUTF16Packet(0x01, sql),
			[]byte(fmt.Sprintf("rows-user-%02d", i+1)),
			models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Millisecond),
		)
	}
	mmTDS := setupExactGenericMM(t, tdsMocks)
	// Replay user 40 FIRST with a new expires_at timestamp -> MUST pick rows-user-40!
	liveSQL40 := "SELECT id, name, balance FROM dbo.accounts WHERE user_id = @p1 AND tenant = 'acme-corp' AND tag = 'USR-0040-ACCT' AND expires_at > '2026-12-25T10:39:00Z'"
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildTDSUTF16Packet(0x01, liveSQL40)}, mmTDS)
	if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "rows-user-40" {
		t.Fatalf("40-query UTF-16 TDS out-of-order replay want rows-user-40, got ok=%v resp=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 2. 40 Cassandra v5 parallel queries replayed reversed -> q(40) MUST pick row-40.
	cqlMocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		q := wrapCassandraV5Segment(buildCQLFrame(0x05, int16(i+1), 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT sku, qty FROM inv WHERE part = 'P-%03d'", i+1))), uint32(0x1000+i), uint32(0x2000+i))
		cqlMocks[i] = mkGenericBinaryMock(
			fmt.Sprintf("cql5-q-%02d", i+1),
			q,
			[]byte(fmt.Sprintf("cql5-row-%02d", i+1)),
			models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Millisecond),
		)
	}
	mmCQL := setupExactGenericMM(t, cqlMocks)
	liveQ40 := wrapCassandraV5Segment(buildCQLFrame(0x05, 99, 0x07, buildCQLQueryBody("SELECT sku, qty FROM inv WHERE part = 'P-040'")), 0x9999, 0xaaaa)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQ40}, mmCQL)
	if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "cql5-row-40" {
		t.Fatalf("40-query Cassandra v5 reversed want cql5-row-40, got ok=%v resp=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
}

// TestGenericStrict_AMQPChannelRewritePreservesOtherChannels verifies that
// rewriting a changed AMQP publisher channel leaves answer frames belonging to
// other channels (such as a consumer's basic.deliver on channel 1) untouched.
func TestGenericStrict_AMQPChannelRewritePreservesOtherChannels(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	recPubCh2 := buildAMQPPublishFull(2, "orders", "order.created", "11111111-1111-4111-8111-111111111111", []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"new"}`))
	deliverCh1 := buildAMQPBasicDeliverFrame(1, "listener-1", 7)
	ackCh2 := buildAMQPBasicAckReply(2, 11)
	combinedResp := append(append([]byte(nil), deliverCh1...), ackCh2...)

	// Case A: live publish on SAME channel 2 with new order ID -> deliver stays ch1, ack stays ch2!
	mmSame := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("pub-ch2-mixed", recPubCh2, combinedResp, models.LifetimePerTest, true, yesterday),
	})
	liveCh2 := buildAMQPPublishFull(2, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1","status":"new"}`))
	ok, respA, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCh2}, mmSame)
	if err != nil || !ok {
		t.Fatalf("live on ch2 failed: ok=%v err=%v", ok, err)
	}
	rawA := decodeMockRespBytes(t, respA)
	if chDel := binary.BigEndian.Uint16(rawA[1:3]); chDel != 1 {
		t.Fatalf("same-channel live: basic.deliver MUST stay on ch1, got ch=%d", chDel)
	}
	ackOff := len(deliverCh1)
	if chAck := binary.BigEndian.Uint16(rawA[ackOff+1 : ackOff+3]); chAck != 2 {
		t.Fatalf("same-channel live: basic.ack MUST stay on ch2, got ch=%d", chAck)
	}

	// Case B: live publish moved to channel 3 -> deliver MUST stay ch1, ONLY ack rewritten ch2->ch3!
	mmMoved := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("pub-ch2-mixed-moved", recPubCh2, combinedResp, models.LifetimePerTest, true, yesterday),
	})
	liveCh3 := buildAMQPPublishFull(3, "orders", "order.created", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2","status":"new"}`))
	ok, respB, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCh3}, mmMoved)
	if err != nil || !ok {
		t.Fatalf("live on ch3 failed: ok=%v err=%v", ok, err)
	}
	rawB := decodeMockRespBytes(t, respB)
	if chDel := binary.BigEndian.Uint16(rawB[1:3]); chDel != 1 {
		t.Fatalf("moved-channel live: basic.deliver MUST stay on ch1, got ch=%d", chDel)
	}
	if chAck := binary.BigEndian.Uint16(rawB[ackOff+1 : ackOff+3]); chAck != 3 {
		t.Fatalf("moved-channel live: basic.ack MUST be rewritten to ch3, got ch=%d", chAck)
	}
}

// TestGenericStrict_UnorderedBinaryMapsBoltAndProtobuf verifies unordered map
// matching in Neo4j Bolt PackStream (RUN & LOGON) and Go protobuf
// map<string,string> payloads while still refusing changed business values.
func TestGenericStrict_UnorderedBinaryMapsBoltAndProtobuf(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 1. Neo4j Bolt RUN with 3 parameters in different Go map iteration order.
	cypher := "MERGE (o:Order {id:$id}) SET o.status=$status, o.customer=$customer"
	boltRec := buildBoltRunWithParams(cypher, [][2]string{
		{"id", "11111111-1111-4111-8111-111111111111"},
		{"status", "PAID"},
		{"customer", "acme"},
	})
	boltReordered := buildBoltRunWithParams(cypher, [][2]string{
		{"customer", "acme"},
		{"id", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"},
		{"status", "PAID"},
	})
	boltChanged := buildBoltRunWithParams(cypher, [][2]string{
		{"customer", "acme"},
		{"id", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"},
		{"status", "CANCELLED"},
	})
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, boltRec, boltReordered, opts); k == "different" {
		t.Fatalf("Bolt RUN with reordered map params MUST serve, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, boltRec, boltChanged, opts); k != "different" {
		t.Fatalf("Bolt RUN with status PAID->CANCELLED MUST refuse, got %s", k)
	}

	// 2. Neo4j Bolt LOGON with reordered auth map.
	logonRec := buildBoltLogonWithParams([][2]string{
		{"scheme", "basic"},
		{"principal", "neo4j"},
		{"credentials", "secret"},
	})
	logonReordered := buildBoltLogonWithParams([][2]string{
		{"credentials", "secret"},
		{"scheme", "basic"},
		{"principal", "neo4j"},
	})
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, logonRec, logonReordered, opts); k == "different" {
		t.Fatalf("Bolt LOGON with reordered map MUST serve, got %s", k)
	}

	// 3. Go protobuf map<string,string> in binary frame (or AMQP body) written
	//    in random map iteration order -> serves; changed value -> refuses.
	mkProtoMap := func(entries [][2]string) []byte {
		var out []byte
		for _, e := range entries {
			var entry []byte
			entry = append(entry, 0x0a, byte(len(e[0])))
			entry = append(entry, e[0]...)
			entry = append(entry, 0x12, byte(len(e[1])))
			entry = append(entry, e[1]...)
			out = append(out, 0x0a, byte(len(entry)))
			out = append(out, entry...)
		}
		return out
	}
	pbRec := mkProtoMap([][2]string{{"env", "prod"}, {"region", "us-east-1"}, {"tier", "gold"}})
	pbReord := mkProtoMap([][2]string{{"tier", "gold"}, {"env", "prod"}, {"region", "us-east-1"}})
	pbBad := mkProtoMap([][2]string{{"tier", "bronze"}, {"env", "prod"}, {"region", "us-east-1"}})
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, pbRec, pbReord, opts); k == "different" {
		t.Fatalf("protobuf map<string,string> in another order MUST serve, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, pbRec, pbBad, opts); k != "different" {
		t.Fatalf("protobuf map<string,string> with tier gold->bronze MUST refuse, got %s", k)
	}

	// 4. Bolt PackStream float64 (0xc1) amount 19.99 -> 100.00 MUST refuse.
	mkBoltFloat := func(amount float64) []byte {
		var msg []byte
		msg = append(msg, 0xb3, 0x10)
		msg = append(msg, encodePackStreamStr("CREATE (p:Payment {amount:$amount})")...)
		msg = append(msg, 0xa1) // map(1)
		msg = append(msg, encodePackStreamStr("amount")...)
		msg = append(msg, 0xc1)
		msg = binary.BigEndian.AppendUint64(msg, math.Float64bits(amount))
		msg = append(msg, 0xa0)
		return buildBoltChunkedMessage(msg)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, mkBoltFloat(19.99), mkBoltFloat(100.00), opts); k != "different" {
		t.Fatalf("Bolt PackStream float64 19.99->100.00 MUST refuse, got %s", k)
	}

	// 5. Flat unkeyed binary swap Transfer{from:alice, to:bob} vs {from:bob, to:alice} MUST refuse.
	trAB := []byte{0x01, 0x00, 0x05, 'a', 'l', 'i', 'c', 'e', 0x02, 0x00, 0x03, 'b', 'o', 'b', 'b', 'y'}
	trBA := []byte{0x01, 0x00, 0x05, 'b', 'o', 'b', 'b', 'y', 0x02, 0x00, 0x03, 'a', 'l', 'i', 'c', 'e'}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, trAB, trBA, opts); k != "different" {
		t.Fatalf("swapped positional binary runs alice<->bobby MUST refuse, got %s", k)
	}
}

// TestGenericStrict_GluedAMQPAndLDAPMessages verifies that coalesced
// multi-unit AMQP requests (two confirmed publishes or mixed answered +
// no-confirm publishes) and coalesced LDAP BER messages are split, matched in
// order, and return their concatenated responses.
func TestGenericStrict_GluedAMQPAndLDAPMessages(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// 1. Two confirmed publishes glued within 10ms with new IDs.
	p1Rec := buildAMQPPublishFull(1, "orders", "order.1", "11111111-1111-4111-8111-111111111111", []byte(`{"id":"11111111-1111-4111-8111-111111111111","step":"1"}`))
	p2Rec := buildAMQPPublishFull(1, "orders", "order.2", "22222222-2222-4222-8222-222222222222", []byte(`{"id":"22222222-2222-4222-8222-222222222222","step":"2"}`))
	ack1 := buildAMQPBasicAckReply(1, 1)
	ack2 := buildAMQPBasicAckReply(1, 2)

	p1Live := buildAMQPPublishFull(1, "orders", "order.1", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1","step":"1"}`))
	p2Live := buildAMQPPublishFull(1, "orders", "order.2", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2", []byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2","step":"2"}`))
	gluedAMQP := append(append([]byte(nil), p1Live...), p2Live...)

	mmAMQP := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("conf-p1", p1Rec, ack1, models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("conf-p2", p2Rec, ack2, models.LifetimePerTest, true, yesterday.Add(time.Second)),
	})
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{gluedAMQP}, mmAMQP)
	if err != nil || !ok {
		t.Fatalf("glued confirmed AMQP [P1',P2'] MUST serve: ok=%v err=%v", ok, err)
	}
	wantJoined := append(append([]byte(nil), ack1...), ack2...)
	if !bytes.Equal(decodeMockRespBytes(t, resp), wantJoined) {
		t.Fatalf("glued confirmed AMQP response want [ack1,ack2], got %x", decodeMockRespBytes(t, resp))
	}

	// 2. Mixed glued: [P1]->[deliver], [P2,hb]->[hb], live [P1', P2'].
	hb := buildAMQPHeartbeat()
	deliv := buildAMQPBasicDeliverFrame(1, "c1", 9)
	mmMix := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("mix-p1", p1Rec, deliv, models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("mix-p2", append(append([]byte(nil), p2Rec...), hb...), hb, models.LifetimePerTest, true, yesterday.Add(time.Second)),
	})
	if ok, respMix, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{gluedAMQP}, mmMix); err != nil || !ok || !bytes.HasPrefix(decodeMockRespBytes(t, respMix), deliv) {
		t.Fatalf("glued mixed [P1->deliver, P2->hb] MUST serve: ok=%v err=%v", ok, err)
	}

	// 3. Glued LDAP SearchRequests [Search1, Search2] -> [Res1, Res2].
	l1Rec := buildLDAPRequest(1, 0x63, []byte("(whenChanged>=20261223100000.0Z)"))
	l2Rec := buildLDAPRequest(2, 0x63, []byte("(cn=alice)"))
	l1Live := buildLDAPRequest(1, 0x63, []byte("(whenChanged>=20261225100000.0Z)"))
	l2Live := buildLDAPRequest(2, 0x63, []byte("(cn=alice)"))
	gluedLDAP := append(append([]byte(nil), l1Live...), l2Live...)
	mmLDAP := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("ldap-1", l1Rec, []byte("R1"), models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("ldap-2", l2Rec, []byte("R2"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
	})
	ok, respLDAP, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{gluedLDAP}, mmLDAP)
	if err != nil || !ok || string(decodeMockRespBytes(t, respLDAP)) != "R1R2" {
		t.Fatalf("glued LDAP [Search1,Search2] want R1R2, got ok=%v resp=%q err=%v", ok, string(decodeMockRespBytes(t, respLDAP)), err)
	}
}

// TestGenericStrict_LargeOrderedJSONArrayRefusesChangedAmount verifies that in
// an ordered JSON list >64 rows (e.g. 100 rows) where all IDs are new and one
// amount changed, the changed amount is REFUSED rather than turning Unclear,
// while 100 rows with all new IDs (or genuinely reordered rows) still serve.
func TestGenericStrict_LargeOrderedJSONArrayRefusesChangedAmount(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	buildList := func(idPrefix string, mutateIdx int, reverse bool) []byte {
		var sb strings.Builder
		sb.WriteString(`{"items":[`)
		for k := 0; k < 100; k++ {
			i := k
			if reverse {
				i = 99 - k
			}
			if k > 0 {
				sb.WriteByte(',')
			}
			amt := 100 + i
			if i == mutateIdx {
				amt = 999999
			}
			fmt.Fprintf(&sb, `{"id":"%s-1111-4111-8111-%012d","sku":"SKU-%03d","amount":%d}`, idPrefix, i+1, i+1, amt)
		}
		sb.WriteString(`]}`)
		return []byte(sb.String())
	}

	rec := buildList("11111111", -1, false)
	liveAllNewIDs := buildList("aaaaaaaa", -1, false)
	liveOneAmountChanged := buildList("aaaaaaaa", 73, false)
	liveReversed := buildList("aaaaaaaa", -1, true)

	if k, _, _ := generic.JudgeGenericPairForTest(ctx, rec, liveAllNewIDs, opts); k == "different" {
		t.Fatalf("100-row list with all new IDs MUST serve, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, rec, liveOneAmountChanged, opts); k != "different" {
		t.Fatalf("100-row ordered list with all new IDs + 1 changed amount MUST refuse, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, rec, liveReversed, opts); k == "different" {
		t.Fatalf("100-row genuinely reordered list MUST serve, got %s", k)
	}

	// Partial swap in a 100-item static/dynamic array ([0..97, 99, 98]) MUST serve!
	var sbRec, sbSwap strings.Builder
	sbRec.WriteString(`{"nums":[`)
	sbSwap.WriteString(`{"nums":[`)
	for i := 0; i < 100; i++ {
		if i > 0 {
			sbRec.WriteByte(',')
			sbSwap.WriteByte(',')
		}
		fmt.Fprintf(&sbRec, `"item-%03d"`, i)
		j := i
		switch i {
		case 98:
			j = 99
		case 99:
			j = 98
		}
		fmt.Fprintf(&sbSwap, `"item-%03d"`, j)
	}
	sbRec.WriteString(`]}`)
	sbSwap.WriteString(`]}`)
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(sbRec.String()), []byte(sbSwap.String()), opts); k == "different" {
		t.Fatalf("100-row array with 2 swapped elements MUST serve, got %s", k)
	}
}

// TestGenericStrict_ProtocolReadsUserIDAndPagedFlags verifies TDS UTF-16
// SELECT read repeat, AMQP user_id dynamic login handling, SQL-comment-prefixed
// plain-text SELECT repeat, and CQL TRACING / COMPRESS paged flags.
func TestGenericStrict_ProtocolReadsUserIDAndPagedFlags(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 1. SQL Server TDS UTF-16 SELECT repeats; TDS UTF-16 INSERT refuses repeat.
	tdsSel := buildTDSUTF16Packet(0x01, "SELECT id, name FROM users WHERE id = 1")
	mmSel := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("tds-sel", tdsSel, []byte("tds-rows"), models.LifetimePerTest, true, yesterday),
	})
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsSel}, mmSel); !ok {
		t.Fatal("TDS SELECT call 1 must match")
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsSel}, mmSel); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "tds-rows" {
		t.Fatalf("TDS SELECT repeat call 2 MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	tdsIns := buildTDSUTF16Packet(0x01, "INSERT INTO users (name) VALUES ('alice')")
	mmIns := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("tds-ins", tdsIns, []byte("tds-ok"), models.LifetimePerTest, true, yesterday),
	})
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsIns}, mmIns); !ok {
		t.Fatal("TDS INSERT call 1 must match")
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsIns}, mmIns); ok {
		t.Fatal("TDS INSERT repeat call 2 MUST refuse")
	}

	// 2. AMQP user_id is judged dynamically (not refused as a meaning header).
	pubU1 := buildAMQPPublishWithUserID(1, "orders", "order.ev", "ci-user-1", []byte(`{"ok":true}`))
	pubU2 := buildAMQPPublishWithUserID(1, "orders", "order.ev", "ci-user-2", []byte(`{"ok":true}`))
	if k, r, _ := generic.JudgeGenericPairForTest(ctx, pubU1, pubU2, opts); k == "different" && r == "meaning_header" {
		t.Fatalf("AMQP user_id must NOT be refused as meaning_header, got %s/%s", k, r)
	}

	// 3. Plain-text SQL with leading /*traceparent=...*/ comment repeats as read.
	txtSel := []byte("/*traceparent=00-1234-5678-01*/ SELECT * FROM orders WHERE id = 1")
	mmTxt := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("comment-sel", string(txtSel), "row-1", models.LifetimePerTest, true, yesterday),
	})
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{txtSel}, mmTxt); !ok {
		t.Fatal("commented SELECT call 1 must match")
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{txtSel}, mmTxt); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "row-1" {
		t.Fatalf("commented SELECT repeat call 2 MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 4. CQL RESULT:ROWS with TRACING flag (0x02) + Has_more_pages blocked from
	//    bg loan; COMPRESS flag (0x01) lent when in doubt.
	cqlReq := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT * FROM events"))
	var tracedBody []byte
	tracedBody = append(tracedBody, make([]byte, 16)...) // 16-byte tracing UUID
	tracedBody = binary.BigEndian.AppendUint32(tracedBody, 0x0002)
	tracedBody = binary.BigEndian.AppendUint32(tracedBody, 0x0002) // Has_more_pages
	tracedBody = binary.BigEndian.AppendUint32(tracedBody, 1)
	tracedResp := make([]byte, 9+len(tracedBody))
	tracedResp[0] = 0x84
	tracedResp[1] = 0x02 // TRACING
	tracedResp[4] = 0x08 // RESULT
	binary.BigEndian.PutUint32(tracedResp[5:9], uint32(len(tracedBody)))
	copy(tracedResp[9:], tracedBody)
	bgTraced := mkGenericBinaryMock("bg-cql-traced-paged", cqlReq, tracedResp, models.LifetimeSession, false, yesterday)
	mmTraced := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmTraced.Close()
	mmTraced.SetMocksWithWindow(nil, []*models.Mock{bgTraced}, models.BaseTime, now.Add(time.Hour))
	mmTraced.ServeExactBackground(models.RecordedWithS12Routing, []string{bgTraced.Name}, nil)
	mmTraced.ServeExactPool(models.PoolKeyNone, []string{bgTraced.Name})
	mmTraced.ServeExactTest("T-traced-paged", nil)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlReq}, mmTraced); err != nil || !ok {
		t.Fatalf("unused traced paged CQL response MUST be lent once from background: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlReq}, mmTraced); err != nil || ok {
		t.Fatalf("spent traced paged CQL response MUST NOT repeat forever from background: ok=%v err=%v", ok, err)
	}

	compResp := append([]byte(nil), tracedResp...)
	compResp[1] = 0x01 // COMPRESS (uninspectable -> lend & repeat when in doubt)
	bgComp := mkGenericBinaryMock("bg-cql-compressed", cqlReq, compResp, models.LifetimeSession, false, yesterday)
	mmComp := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmComp.Close()
	mmComp.SetMocksWithWindow(nil, []*models.Mock{bgComp}, models.BaseTime, now.Add(time.Hour))
	mmComp.ServeExactBackground(models.RecordedWithS12Routing, []string{bgComp.Name}, nil)
	mmComp.ServeExactPool(models.PoolKeyNone, []string{bgComp.Name})
	mmComp.ServeExactTest("T-comp-lend", nil)
	for i := 1; i <= 2; i++ {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlReq}, mmComp); err != nil || !ok {
			t.Fatalf("compressed CQL response call %d MUST be lent when in doubt: ok=%v err=%v", i, ok, err)
		}
	}
}

// TestGenericStrict_StagedSnapshotMultiScopeAndMaskedOrder verifies:
//   - Two scopes on the same root MockManager never collide or poison each
//     other's staged snapshot in either call order.
//   - Masked Pass 2 preserves exact recorded order across piece indices and
//     supports TCP-coalesced chunks.
//   - Fast-path Door (d) ranks merged filtered + ownUnf identically to slow path.
func TestGenericStrict_StagedSnapshotMultiScopeAndMaskedOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// 1. Two-process scopedMockDb snapshot isolation on the same root MockManager in both orders.
	for _, svc2First := range []bool{false, true} {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		m1 := mkGenericTextMock("svc1-m", `{"op":"ping"}`, "ans-svc1", models.LifetimePerTest, false, yesterday)
		m2 := mkGenericTextMock("svc2-m", `{"op":"ping"}`, "ans-svc2", models.LifetimePerTest, false, yesterday.Add(time.Second))
		all := []*models.Mock{m1.DeepCopy(), m2.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, now.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}
		p.SetMappedUniverse([]string{"svc1-m", "svc2-m"})
		p.SetWorkerScope(101, []string{"svc1-m"})
		p.SetWorkerScope(102, []string{"svc2-m"})
		db1 := p.WorkerViewForTest(101, mm)
		db2 := p.WorkerViewForTest(102, mm)
		if !svc2First {
			ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"ping"}`)}, db1)
			ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"ping"}`)}, db2)
			if err1 != nil || !ok1 || string(decodeMockRespBytes(t, r1)) != "ans-svc1" {
				t.Fatalf("svc1-first db1 want ans-svc1, got ok=%v resp=%q err=%v", ok1, string(decodeMockRespBytes(t, r1)), err1)
			}
			if err2 != nil || !ok2 || string(decodeMockRespBytes(t, r2)) != "ans-svc2" {
				t.Fatalf("svc1-first db2 want ans-svc2, got ok=%v resp=%q err=%v", ok2, string(decodeMockRespBytes(t, r2)), err2)
			}
		} else {
			ok2, r2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"ping"}`)}, db2)
			ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"ping"}`)}, db1)
			if err2 != nil || !ok2 || string(decodeMockRespBytes(t, r2)) != "ans-svc2" {
				t.Fatalf("svc2-first db2 want ans-svc2, got ok=%v resp=%q err=%v", ok2, string(decodeMockRespBytes(t, r2)), err2)
			}
			if err1 != nil || !ok1 || string(decodeMockRespBytes(t, r1)) != "ans-svc1" {
				t.Fatalf("svc2-first db1 want ans-svc1, got ok=%v resp=%q err=%v", ok1, string(decodeMockRespBytes(t, r1)), err1)
			}
		}
		mm.Close()
	}

	// 2. Masked Pass 2 recorded order ([noisy, literalB] 1st vs [literalA, noisy] 2nd)
	//    AND TCP coalescing (2 recorded pieces vs 1 coalesced live chunk).
	mkTwoPiece := func(name, p0, p1 string, noise []string, resp string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Noise:   noise,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				GenericRequests: []models.Payload{
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: p0}}},
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: p1}}},
				},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
	}
	mFirst := mkTwoPiece("mask-1st", "SECRET_A", "BODY_SHARED", []string{"^SECRET_A$"}, "first-ans", yesterday)
	mSecond := mkTwoPiece("mask-2nd", "LIVE_TOK", "SECRET_B", []string{"^SECRET_B$"}, "second-ans", yesterday.Add(time.Second))
	mmOrd := setupExactGenericMM(t, []*models.Mock{mFirst, mSecond})
	// Live has ["LIVE_TOK", "BODY_SHARED"]: matches BOTH mFirst (idx=1 literal) and mSecond (idx=0 literal).
	// Recorded order MUST return mFirst ("first-ans") first!
	ok, respOrd, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("LIVE_TOK"), []byte("BODY_SHARED")}, mmOrd)
	if err != nil || !ok || string(decodeMockRespBytes(t, respOrd)) != "first-ans" {
		t.Fatalf("masked Pass 2 MUST preserve recorded order (want first-ans): ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, respOrd)), err)
	}

	// TCP coalescing: 2 recorded pieces ["SECRET_A", "BODY_SHARED"] matched by 1 coalesced live chunk!
	mCoal := mkTwoPiece("mask-coal", "SECRET_A", "BODY_SHARED", []string{"^SECRET_A$"}, "coal-ans", yesterday)
	mmCoal := setupExactGenericMM(t, []*models.Mock{mCoal})
	ok, respCoal, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("NEW_TOK_123BODY_SHARED")}, mmCoal)
	if err != nil || !ok || string(decodeMockRespBytes(t, respCoal)) != "coal-ans" {
		t.Fatalf("TCP-coalesced masked exchange MUST match Pass 2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, respCoal)), err)
	}

	// 3. Fast-path Door (d) cross-tier ranking across filtered + ownUnf:
	//    whole-masked binary in filtered MUST NOT steal from normal app-made fit in ownUnf.
	secretBin := []byte{0x01, 0x02, 0x03, 0x04, 0xde, 0xad, 0xbe, 0xef}
	maskedFilt := mkGenericBinaryMock("filt-whole-masked", secretBin, []byte("wrong-filt-masked"), models.LifetimePerTest, true, yesterday)
	maskedFilt.Noise = []string{base64.StdEncoding.EncodeToString(secretBin)}
	normalOwnUnf := mkGenericTextMock("own-unf-normal", `{"op":"sync","id":"11111111-1111-4111-8111-111111111111"}`, "right-own-unf", models.LifetimePerTest, false, yesterday.Add(time.Second))
	mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmCross.Close()
	mmCross.SetMocksWithWindow([]*models.Mock{maskedFilt}, []*models.Mock{normalOwnUnf}, models.BaseTime, now.Add(time.Hour))
	mmCross.ServeExactTest("T-cross-tier", []*models.Mock{maskedFilt, normalOwnUnf})
	ok, respCross, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"sync","id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"}`)}, mmCross)
	if err != nil || !ok || string(decodeMockRespBytes(t, respCross)) != "right-own-unf" {
		t.Fatalf("fast-path Door (d) MUST rank ownUnf normal fit above filtered whole-masked binary: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, respCross)), err)
	}
}

// TestGenericStrict_URLFragmentUserinfoMaskedAndDateLeaves verifies that URL
// fragments, URL userinfo, masked empty values, and calendar date format
// differences all reach dynamicval rather than refusing with raw != checks.
func TestGenericStrict_URLFragmentUserinfoMaskedAndDateLeaves(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 1. URL #fragment with dynamic UUID token serves; static fragment change refuses.
	if k, _, _ := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"link":"https://app.example.com/reset#11111111-1111-4111-8111-111111111111"}`),
		[]byte(`{"link":"https://app.example.com/reset#aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"}`),
		opts,
	); k == "different" {
		t.Fatalf("URL #fragment with dynamic UUID MUST serve, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"link":"https://app.example.com/docs#intro"}`),
		[]byte(`{"link":"https://app.example.com/docs#billing"}`),
		opts,
	); k != "different" {
		t.Fatalf("URL #fragment with static word diff MUST refuse, got %s", k)
	}

	// 2. URL userinfo with dynamic token serves; static userinfo diff refuses.
	if k, _, _ := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"hook":"https://11111111-1111-4111-8111-111111111111@hooks.example.com/cb"}`),
		[]byte(`{"hook":"https://aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1@hooks.example.com/cb"}`),
		opts,
	); k == "different" {
		t.Fatalf("URL userinfo with dynamic UUID MUST serve, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"hook":"https://alice@hooks.example.com/cb"}`),
		[]byte(`{"hook":"https://bob@hooks.example.com/cb"}`),
		opts,
	); k != "different" {
		t.Fatalf("URL userinfo with static diff MUST refuse, got %s", k)
	}

	// 3. Calendar date separator mismatch reaches dynamicval (unclear under IndexIncomplete).
	optsInc := dynamicval.Options{RecordedAt: yesterday, Now: now, IndexIncomplete: true}
	if k, _, _ := generic.JudgeGenericPairForTest(
		ctx,
		[]byte(`{"path":"/logs/2026-12-23/app.log"}`),
		[]byte(`{"path":"/logs/2026.12.25/app.log"}`),
		optsInc,
	); k == "different" {
		t.Fatalf("calendar date separator mismatch must reach dynamicval (want unclear under IndexIncomplete), got %s", k)
	}

	// 4. Java Jackson date/datetime number arrays [YYYY,M,D,h,m,s] delegate to
	//    dynamicval as ISO-8601 (live dates return app_made; known test dates refuse).
	recDateArr := fmt.Sprintf(`{"createdAt":[%d,%d,%d,%d,%d,%d]}`, yesterday.Year(), int(yesterday.Month()), yesterday.Day(), yesterday.Hour(), yesterday.Minute(), yesterday.Second())
	liveDateArr := fmt.Sprintf(`{"createdAt":[%d,%d,%d,%d,%d,%d]}`, now.Year(), int(now.Month()), now.Day(), now.Hour(), now.Minute(), now.Second())
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(recDateArr), []byte(liveDateArr), opts); k != "app_made" {
		t.Fatalf("Java [YYYY,M,D,h,m,s] datetime array MUST return app_made, got %s", k)
	}
	optsKnownDate := dynamicval.Options{
		RecordedAt: yesterday,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return v == "1990-05-14" || v == "1985-03-22"
		},
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(`{"birthDate":[1990,5,14]}`), []byte(`{"birthDate":[1985,3,22]}`), optsKnownDate); k != "different" {
		t.Fatalf("known test birthDate array [1990,5,14] vs [1985,3,22] MUST refuse, got %s", k)
	}
	// Cross-length Jackson LocalDateTime arrays (5 vs 6 vs 7 elements) serve;
	// LocalDate (3) vs LocalDateTime (6) refuses.
	recZeroSec := yesterday.Truncate(time.Minute)
	liveHalfMin := now.Truncate(time.Minute).Add(30 * time.Second)
	optsCross := dynamicval.Options{RecordedAt: recZeroSec, Now: liveHalfMin}
	recDate5 := fmt.Sprintf(`{"createdAt":[%d,%d,%d,%d,%d]}`, recZeroSec.Year(), int(recZeroSec.Month()), recZeroSec.Day(), recZeroSec.Hour(), recZeroSec.Minute())
	liveDate6 := fmt.Sprintf(`{"createdAt":[%d,%d,%d,%d,%d,%d]}`, liveHalfMin.Year(), int(liveHalfMin.Month()), liveHalfMin.Day(), liveHalfMin.Hour(), liveHalfMin.Minute(), liveHalfMin.Second())
	liveDate7 := fmt.Sprintf(`{"createdAt":[%d,%d,%d,%d,%d,%d,123456000]}`, liveHalfMin.Year(), int(liveHalfMin.Month()), liveHalfMin.Day(), liveHalfMin.Hour(), liveHalfMin.Minute(), liveHalfMin.Second())
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(recDate5), []byte(liveDate6), optsCross); k != "app_made" {
		t.Fatalf("Jackson 5-elem vs 6-elem LocalDateTime array MUST serve, got %s", k)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(recDate5), []byte(liveDate7), optsCross); k != "app_made" {
		t.Fatalf("Jackson 5-elem vs 7-elem LocalDateTime array MUST serve, got %s", k)
	}
	recDate3 := fmt.Sprintf(`{"createdAt":[%d,%d,%d]}`, recZeroSec.Year(), int(recZeroSec.Month()), recZeroSec.Day())
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(recDate3), []byte(liveDate6), optsCross); k != "different" {
		t.Fatalf("LocalDate (3) vs LocalDateTime (6) MUST refuse, got %s", k)
	}
}

// TestGenericStrict_LargeSetParityRechunkedMaskAndBoundJSONKeys verifies:
//   - Under IndexIncomplete in >32-mock sets, a later exact-semantic JSON key
//     reorder fit strictly outranks an earlier unclear dynamic-UUID fit.
//   - Same-piece-count (>=2) TCP-rechunked masked requests preserve exact
//     recorded order in fast-path pickMasked.
//   - Echo-bound dynamic JSON object keys and underscore/dash-embedded tokens
//     are detected by liveReferencesBoundValue in >32-mock sets.
func TestGenericStrict_LargeSetParityRechunkedMaskAndBoundJSONKeys(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// 1. >32-mock set with IndexIncomplete: Mock #0 has a different UUID
	//    (unclear under IndexIncomplete), while Mock #35 has the exact live
	//    UUID with reordered JSON object keys (exact-semantic -> orderedAppFits).
	//    Mock #35 MUST win!
	liveUUID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa35"
	mocksInc := make([]*models.Mock, 36)
	mocksInc[0] = mkGenericTextMock("inc-00", `{"a":1,"b":2,"id":"11111111-1111-4111-8111-111111111100"}`, "wrong-unclear-0", models.LifetimePerTest, false, yesterday)
	for i := 1; i < 35; i++ {
		mocksInc[i] = mkGenericTextMock(fmt.Sprintf("inc-%02d", i), fmt.Sprintf(`{"other":%d}`, i), fmt.Sprintf("other-%02d", i), models.LifetimePerTest, false, yesterday.Add(time.Duration(i)*time.Millisecond))
	}
	mocksInc[35] = mkGenericTextMock("inc-35", `{"b":2,"a":1,"id":"`+liveUUID+`"}`, "right-exact-35", models.LifetimePerTest, false, yesterday.Add(35*time.Millisecond))
	// Omit SetRecordedAll so opts.IndexIncomplete == true.
	mmInc := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmInc.Close()
	mmInc.SetExactMatching(true)
	mmInc.SetMocksWithWindow(nil, mocksInc, models.BaseTime, now.Add(time.Hour))
	mmInc.ServeExactTest("T-inc-large", mocksInc)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"a":1,"b":2,"id":"` + liveUUID + `"}`)}, mmInc); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "right-exact-35" {
		t.Fatalf("IndexIncomplete >32 set MUST rank exact-semantic #35 over unclear #0: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 2. Same-piece-count (2 pieces) TCP-rechunked masked request:
	//    M0 recorded as ["AUTH ", "SECRET123"], M1 recorded as ["AU", "TH SECRET999"].
	//    Live arrives as ["AU", "TH SECRET777"] -> misses literal exact on both,
	//    M1 hits byPiece["AU"], and pickMasked MUST scan `all` and pick M0 first!
	m0 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "mask-rechunk-0",
		Noise:   []string{"SECRET[0-9]+"},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: yesterday,
			ResTimestampMock: yesterday.Add(time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "AUTH "}}},
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "SECRET123"}}},
			},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "first-m0"}}}},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	m1 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "mask-rechunk-1",
		Noise:   []string{"SECRET[0-9]+"},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: yesterday.Add(time.Second),
			ResTimestampMock: yesterday.Add(time.Second + time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "AU"}}},
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "TH SECRET999"}}},
			},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "second-m1"}}}},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	mmMask := setupExactGenericMM(t, []*models.Mock{m0, m1})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("AU"), []byte("TH SECRET777")}, mmMask); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "first-m0" {
		t.Fatalf("same-piece-count TCP-rechunked masked call MUST pick M0 in recorded order: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 3. >32-mock set with echo-bound dynamic JSON object key:
	//    Call 1 binds recID -> liveID. Call 2 uses {"<liveID>":"ok"} as a JSON
	//    object key. Mock #35 has {"<recID>":"ok"} while Mock #1 has an unbound
	//    UUID key -> Mock #35 MUST win via liveReferencesBoundValue!
	recBind := "550e8400-e29b-41d4-a716-446655440099"
	liveBind := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb99"
	mocksKey := make([]*models.Mock, 36)
	mocksKey[0] = mkGenericTextMock("key-bind-00", `{"op":"create","id":"`+recBind+`"}`, "created", models.LifetimePerTest, false, yesterday)
	mocksKey[1] = mkGenericTextMock("key-other-01", `{"6ba7b810-9dad-41d1-80b4-00c04fd43001":"ok"}`, "wrong-unbound-01", models.LifetimePerTest, false, yesterday.Add(time.Millisecond))
	for i := 2; i < 35; i++ {
		mocksKey[i] = mkGenericTextMock(fmt.Sprintf("key-pad-%02d", i), fmt.Sprintf(`{"pad":%d}`, i), fmt.Sprintf("pad-%02d", i), models.LifetimePerTest, false, yesterday.Add(time.Duration(i)*time.Millisecond))
	}
	mocksKey[35] = mkGenericTextMock("key-bound-35", `{"`+recBind+`":"ok"}`, "right-bound-35", models.LifetimePerTest, false, yesterday.Add(35*time.Millisecond))
	mmKey := setupExactGenericMM(t, mocksKey)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"create","id":"` + liveBind + `"}`)}, mmKey); err != nil || !ok {
		t.Fatalf("bind call failed: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"` + liveBind + `":"ok"}`)}, mmKey); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "right-bound-35" {
		t.Fatalf(">32-mock set MUST prefer echo-bound JSON object key at #35 over unbound #1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 4. Quoted/SQL-embedded bound token in >32-mock set: live sends
	//    `SELECT * FROM orders WHERE id='<liveBind>'` -> #35 MUST win over #1!
	mocksSQL := make([]*models.Mock, 36)
	mocksSQL[0] = mkGenericTextMock("sql-bind-00", `{"op":"create","id":"`+recBind+`"}`, "created", models.LifetimePerTest, false, yesterday)
	mocksSQL[1] = mkGenericTextMock("sql-other-01", "SELECT * FROM orders WHERE id='6ba7b810-9dad-41d1-80b4-00c04fd43001'", "wrong-sql-01", models.LifetimePerTest, false, yesterday.Add(time.Millisecond))
	for i := 2; i < 35; i++ {
		mocksSQL[i] = mkGenericTextMock(fmt.Sprintf("sql-pad-%02d", i), fmt.Sprintf(`{"pad":%d}`, i), fmt.Sprintf("pad-%02d", i), models.LifetimePerTest, false, yesterday.Add(time.Duration(i)*time.Millisecond))
	}
	mocksSQL[35] = mkGenericTextMock("sql-bound-35", "SELECT * FROM orders WHERE id='"+recBind+"'", "right-sql-35", models.LifetimePerTest, false, yesterday.Add(35*time.Millisecond))
	mmSQL := setupExactGenericMM(t, mocksSQL)
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"create","id":"` + liveBind + `"}`)}, mmSQL); err != nil || !ok {
		t.Fatalf("sql bind call failed: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT * FROM orders WHERE id='" + liveBind + "'")}, mmSQL); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "right-sql-35" {
		t.Fatalf(">32-mock set MUST prefer echo-bound quoted SQL token at #35 over unbound #1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 5. Top-level cross-length Jackson LocalDateTime JSON array (5 vs 6 elems)
	//    must NOT be dropped by the top-level jsonLen pre-filter.
	recZ := yesterday.Truncate(time.Minute)
	liveH := now
	if liveH.Second() == 0 {
		liveH = liveH.Add(-time.Second)
	}
	topRec := fmt.Sprintf("[%d,%d,%d,%d,%d]", recZ.Year(), int(recZ.Month()), recZ.Day(), recZ.Hour(), recZ.Minute())
	topLive := fmt.Sprintf("[%d,%d,%d,%d,%d,%d]", liveH.Year(), int(liveH.Month()), liveH.Day(), liveH.Hour(), liveH.Minute(), liveH.Second())
	mmTopArr := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("top-date-5", topRec, "top-date-ok", models.LifetimePerTest, false, recZ),
	})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(topLive)}, mmTopArr); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "top-date-ok" {
		t.Fatalf("top-level 5-vs-6 Jackson date array MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 6. Bolt PackStream reordered list after an earlier dynamic sibling field
	//    where one list element is known from outside (WasAnsweredBefore): equal
	//    elements MUST still be stripped first so the known element is never
	//    stolen by the dynamic element.
	encPS := func(s string) []byte {
		if len(s) <= 15 {
			return append([]byte{byte(0x80 | len(s))}, s...)
		}
		return append([]byte{0xd0, byte(len(s))}, s...)
	}
	buildBoltWithReqAndList := func(reqID string, list []string) []byte {
		var p []byte
		p = append(p, 0xb3, 0x10) // struct(3), RUN
		p = append(p, encPS("MATCH (n) RETURN n")...)
		p = append(p, 0xa2) // map(2): "a_reqId", "b_ids"
		p = append(p, encPS("a_reqId")...)
		p = append(p, encPS(reqID)...)
		p = append(p, encPS("b_ids")...)
		p = append(p, byte(0x90|len(list))) // list(len)
		for _, item := range list {
			p = append(p, encPS(item)...)
		}
		p = append(p, 0xa0) // extra
		out := make([]byte, 2+len(p)+2)
		binary.BigEndian.PutUint16(out[0:2], uint16(len(p)))
		copy(out[2:], p)
		return out
	}
	knownID := "6ba7b810-9dad-41d1-80b4-00c04fd43077"
	appID := "550e8400-e29b-41d4-a716-446655440077"
	recBolt := buildBoltWithReqAndList("550e8400-e29b-41d4-a716-446655440011", []string{appID, knownID})
	liveBolt := buildBoltWithReqAndList("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb11", []string{knownID, appID})
	optsBolt := dynamicval.Options{
		RecordedAt: yesterday,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return v == knownID
		},
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, recBolt, liveBolt, optsBolt); k == "different" {
		t.Fatalf("Bolt PackStream reordered list with known item after dynamic sibling MUST serve, got %s", k)
	}
}

// TestGenericStrict_BoltTemporalProtobufBatchAndLargeBoltLists verifies:
//   - Neo4j Bolt PackStream temporal structs (tags D, T, t, d, F, f, I, i, E)
//     are converted to ISO strings and judged whole (nanoseconds and day counts
//     are never refused as plain numbers; known fixed dates still refuse).
//   - Protobuf repeated {1: string id; 2: string name} batches with new UUIDs
//     per run are NOT misclassified as map<string,string> missing keys.
//   - Bolt PackStream lists >64 items strip equal rows with no cap (70 equal
//     shuffled rows serve; 70 rows with 1 changed stock refuse; 70 all-new-ID
//     rows return unclear rather than refusing on size limit), and Bolt maps
//     with dynamic keys serve cleanly.
func TestGenericStrict_BoltTemporalProtobufBatchAndLargeBoltLists(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	encStr := func(s string) []byte {
		if len(s) <= 15 {
			return append([]byte{byte(0x80 | len(s))}, s...)
		}
		if len(s) <= 255 {
			return append([]byte{0xd0, byte(len(s))}, s...)
		}
		var b []byte
		b = append(b, 0xd1)
		b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
		return append(b, s...)
	}
	encInt := func(v int64) []byte {
		if v >= -16 && v <= 127 {
			return []byte{byte(v)}
		}
		if v >= -128 && v <= 127 {
			return []byte{0xc8, byte(v)}
		}
		if v >= -32768 && v <= 32767 {
			return binary.BigEndian.AppendUint16([]byte{0xc9}, uint16(v))
		}
		if v >= -2147483648 && v <= 2147483647 {
			return binary.BigEndian.AppendUint32([]byte{0xca}, uint32(v))
		}
		return binary.BigEndian.AppendUint64([]byte{0xcb}, uint64(v))
	}
	wrapBolt := func(payload []byte) []byte {
		var out []byte
		for off := 0; off < len(payload); {
			n := len(payload) - off
			if n > 0x7fff {
				n = 0x7fff
			}
			out = binary.BigEndian.AppendUint16(out, uint16(n))
			out = append(out, payload[off:off+n]...)
			off += n
		}
		return append(out, 0x00, 0x00)
	}
	buildBoltRunWithParam := func(paramKey string, paramVal []byte) []byte {
		var p []byte
		p = append(p, 0xb3, 0x10)
		p = append(p, encStr("CREATE (e:Event {ts: $val})")...)
		p = append(p, 0xa1)
		p = append(p, encStr(paramKey)...)
		p = append(p, paramVal...)
		p = append(p, 0xa0)
		return wrapBolt(p)
	}
	encStruct := func(tag byte, fields ...[]byte) []byte {
		p := []byte{byte(0xb0 | len(fields)), tag}
		for _, f := range fields {
			p = append(p, f...)
		}
		return p
	}

	// 1. All Neo4j Bolt temporal struct tags: D, T, t, d, F, f, I, i, E.
	recDays := yesterday.Unix() / 86400
	liveDays := now.Unix() / 86400
	recNS := int64(yesterday.Hour()*3600+yesterday.Minute()*60+yesterday.Second())*1e9 + 123456789
	liveNS := int64(now.Hour()*3600+now.Minute()*60+now.Second())*1e9 + 987654321
	tzOff := int64(19800) // +05:30

	temporalCases := []struct {
		name string
		rec  []byte
		live []byte
	}{
		{"Date_D", encStruct('D', encInt(recDays)), encStruct('D', encInt(liveDays))},
		{"Time_T", encStruct('T', encInt(recNS), encInt(0)), encStruct('T', encInt(liveNS), encInt(0))},
		{"LocalTime_t", encStruct('t', encInt(recNS)), encStruct('t', encInt(liveNS))},
		{"LocalDateTime_d", encStruct('d', encInt(yesterday.Unix()), encInt(123456789)), encStruct('d', encInt(now.Unix()), encInt(987654321))},
		{"DateTimeOffset_F", encStruct('F', encInt(yesterday.Unix()+tzOff), encInt(123456789), encInt(tzOff)), encStruct('F', encInt(now.Unix()+tzOff), encInt(987654321), encInt(tzOff))},
		{"DateTimeZone_f", encStruct('f', encInt(yesterday.Unix()), encInt(123456789), encStr("UTC")), encStruct('f', encInt(now.Unix()), encInt(987654321), encStr("UTC"))},
		{"DateTimeOffsetUTC_I", encStruct('I', encInt(yesterday.Unix()), encInt(123456789), encInt(tzOff)), encStruct('I', encInt(now.Unix()), encInt(987654321), encInt(tzOff))},
		{"DateTimeZoneUTC_i", encStruct('i', encInt(yesterday.Unix()), encInt(123456789), encStr("UTC")), encStruct('i', encInt(now.Unix()), encInt(987654321), encStr("UTC"))},
		{"Duration_E", encStruct('E', encInt(0), encInt(0), encInt(1), encInt(123456789)), encStruct('E', encInt(0), encInt(0), encInt(1), encInt(987654321))},
	}
	for _, tc := range temporalCases {
		t.Run(tc.name, func(t *testing.T) {
			recMsg := buildBoltRunWithParam("createdAt", tc.rec)
			liveMsg := buildBoltRunWithParam("createdAt", tc.live)
			if k, _, r := generic.JudgeGenericPairForTest(ctx, recMsg, liveMsg, opts); k == "different" {
				t.Fatalf("Bolt temporal %s MUST NOT refuse (got different, reason=%q)", tc.name, r)
			}
		})
	}
	// Negative control: known fixed Date 'D' (1990-05-14 vs 1985-03-22) MUST refuse.
	optsKnownDate := dynamicval.Options{
		RecordedAt: yesterday,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return v == "1990-05-14" || v == "1985-03-22"
		},
	}
	d1990 := time.Date(1990, 5, 14, 0, 0, 0, 0, time.UTC).Unix() / 86400
	d1985 := time.Date(1985, 3, 22, 0, 0, 0, 0, time.UTC).Unix() / 86400
	if k, r, p := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("birthDate", encStruct('D', encInt(d1990))), buildBoltRunWithParam("birthDate", encStruct('D', encInt(d1985))), optsKnownDate); k != "different" {
		t.Fatalf("known fixed Bolt Date 'D' diff MUST refuse, got %s (reason=%q place=%q)", k, r, p)
	}

	// 2. Protobuf Batch{repeated Line} with Line{string id=1; string name=2} and new UUIDs.
	encProtoLine := func(id, name string) []byte {
		var entry []byte
		entry = append(entry, 0x0a, byte(len(id)))
		entry = append(entry, id...)
		entry = append(entry, 0x12, byte(len(name)))
		entry = append(entry, name...)
		var out []byte
		out = append(out, 0x0a, byte(len(entry)))
		out = append(out, entry...)
		return out
	}
	var pbRec, pbLive []byte
	pbRec = append(pbRec, encProtoLine("550e8400-e29b-41d4-a716-446655440001", "widget-alpha-production-item-001")...)
	pbRec = append(pbRec, encProtoLine("550e8400-e29b-41d4-a716-446655440002", "widget-beta-production-item-002")...)
	pbRec = append(pbRec, encProtoLine("550e8400-e29b-41d4-a716-446655440003", "widget-gamma-production-item-003")...)
	pbLive = append(pbLive, encProtoLine("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb01", "widget-alpha-production-item-001")...)
	pbLive = append(pbLive, encProtoLine("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb02", "widget-beta-production-item-002")...)
	pbLive = append(pbLive, encProtoLine("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb03", "widget-gamma-production-item-003")...)
	if k, _, r := generic.JudgeGenericPairForTest(ctx, pbRec, pbLive, opts); k == "different" {
		t.Fatalf("protobuf Batch{repeated Line} with new UUIDs MUST serve, got different (reason=%q)", r)
	}

	// 3. Bolt PackStream >64-item UNWIND $rows list:
	//    (a) 70 equal rows reversed -> MUST serve (equal rows stripped with no 64 cap)
	//    (b) 70 rows with 1 changed stock (5 -> 7) -> MUST refuse
	//    (c) 70 rows with all new UUIDs reversed -> MUST return unclear (never refuse on size limit)
	encRowMap := func(id string, stock int64) []byte {
		var m []byte
		m = append(m, 0xa2)
		m = append(m, encStr("id")...)
		m = append(m, encStr(id)...)
		m = append(m, encStr("stock")...)
		m = append(m, encInt(stock)...)
		return m
	}
	encList := func(items [][]byte) []byte {
		var b []byte
		b = append(b, 0xd4, byte(len(items))) // list8
		for _, it := range items {
			b = append(b, it...)
		}
		return b
	}
	const nRows = 70
	recItems := make([][]byte, nRows)
	revItems := make([][]byte, nRows)
	badItems := make([][]byte, nRows)
	newIDItems := make([][]byte, nRows)
	for i := 0; i < nRows; i++ {
		recItems[i] = encRowMap(fmt.Sprintf("prod-%03d", i), int64(i+5))
		revItems[nRows-1-i] = encRowMap(fmt.Sprintf("prod-%03d", i), int64(i+5))
		st := int64(i + 5)
		if i == 35 {
			st = 9999
		}
		badItems[nRows-1-i] = encRowMap(fmt.Sprintf("prod-%03d", i), st)
		newIDItems[nRows-1-i] = encRowMap(fmt.Sprintf("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04x", i+1), int64(i+5))
	}
	recItemsUUID := make([][]byte, nRows)
	for i := 0; i < nRows; i++ {
		recItemsUUID[i] = encRowMap(fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04x", i+1), int64(i+5))
	}
	if k, _, r := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("rows", encList(recItems)), buildBoltRunWithParam("rows", encList(revItems)), opts); k == "different" {
		t.Fatalf("Bolt 70-row reordered equal list MUST serve, got different (reason=%q)", r)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("rows", encList(recItems)), buildBoltRunWithParam("rows", encList(badItems)), opts); k != "different" {
		t.Fatalf("Bolt 70-row list with 1 changed stock MUST refuse, got %s", k)
	}
	if k, _, r := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("rows", encList(recItemsUUID)), buildBoltRunWithParam("rows", encList(newIDItems)), opts); k == "different" {
		t.Fatalf("Bolt 70-row list with all new UUIDs MUST NOT refuse on size limit, got different (reason=%q)", r)
	}
	// Same-order 70-row list with ALL 70 new UUIDs and 1 changed stock MUST refuse (not Unclear).
	sameOrderBadUUID := make([][]byte, nRows)
	for i := 0; i < nRows; i++ {
		st := int64(i + 5)
		if i == 42 {
			st = 9999
		}
		sameOrderBadUUID[i] = encRowMap(fmt.Sprintf("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04x", i+1), st)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("rows", encList(recItemsUUID)), buildBoltRunWithParam("rows", encList(sameOrderBadUUID)), opts); k != "different" {
		t.Fatalf("Bolt 70-row same-order all-new-UUID list with 1 changed stock MUST refuse, got %s", k)
	}
	// Same-order 70-row list with ALL 70 new UUIDs and 2 changed stocks MUST also refuse.
	sameOrderTwoBadUUID := make([][]byte, nRows)
	for i := 0; i < nRows; i++ {
		st := int64(i + 5)
		if i == 10 {
			st = 8888
		}
		if i == 42 {
			st = 9999
		}
		sameOrderTwoBadUUID[i] = encRowMap(fmt.Sprintf("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04x", i+1), st)
	}
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("rows", encList(recItemsUUID)), buildBoltRunWithParam("rows", encList(sameOrderTwoBadUUID)), opts); k != "different" {
		t.Fatalf("Bolt 70-row same-order all-new-UUID list with 2 changed stocks MUST refuse, got %s", k)
	}
	// Same-order 70-row list with ALL 70 new UUIDs and a valid 2-row swap (10 <-> 42) MUST serve (no poisoned bindings).
	sameOrderSwapUUID := make([][]byte, nRows)
	for i := 0; i < nRows; i++ {
		sameOrderSwapUUID[i] = encRowMap(fmt.Sprintf("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04x", i+1), int64(i+5))
	}
	sameOrderSwapUUID[10], sameOrderSwapUUID[42] = sameOrderSwapUUID[42], sameOrderSwapUUID[10]
	if k, _, r := generic.JudgeGenericPairForTest(ctx, buildBoltRunWithParam("rows", encList(recItemsUUID)), buildBoltRunWithParam("rows", encList(sameOrderSwapUUID)), opts); k == "different" {
		t.Fatalf("Bolt 70-row all-new-UUID 2-row swap MUST serve, got different (reason=%q)", r)
	}
	// Top-level Bolt ROUTE (0x66 == 'f') for another database MUST refuse (never treated as temporal tag 'f').
	buildBoltRoute := func(dbName string) []byte {
		var p []byte
		p = append(p, 0xb3, 0x66) // struct(3), ROUTE 0x66
		p = append(p, 0xa0)       // routing context
		p = append(p, 0x90)       // bookmarks
		p = append(p, 0xa1)       // extra map
		p = append(p, encStr("db")...)
		p = append(p, encStr(dbName)...)
		return wrapBolt(p)
	}
	// Top-level Bolt ROUTE (0x66 == 'f') for a renamed CI database serves with
	// notice ("unclear", never treated as temporal tag 'f' / app_made), while
	// exact-matching db ranks first when multiple DBs are recorded.
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, buildBoltRoute("sales"), buildBoltRoute("billing"), opts); k != "unclear" {
		t.Fatalf("Bolt top-level ROUTE (0x66) for renamed db must return unclear (notice), got %s", k)
	}
}

// TestGenericStrict_AMQPSplitHandshakesDynamicReadsAndCypher verifies:
//   - Confirmed AMQP recording holding [P1, P2] -> [ack 2] serves live [P1] then [P2].
//   - Repeated Bolt handshake & TDS PreLogin in one test serve.
//   - Repeated Cassandra SELECT with new client timestamp (and EXECUTE of prepared
//     SELECT) repeats its own recorded answer.
//   - Cypher RETURN -> DELETE, User -> Order, LIMIT 10 -> 100, and CQL SELECT ->
//     DELETE with different word count all refuse cleanly.
//   - Door (b) nextOwn rewrites AMQP response channel.
func TestGenericStrict_AMQPSplitHandshakesDynamicReadsAndCypher(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 1. Confirmed AMQP recording [P1, P2] -> [ack 2] replayed as [P1] then [P2].
	p1Rec := buildAMQPPublishFull(1, "orders", "order.created", "550e8400-e29b-41d4-a716-446655440001", []byte(`{"id":"550e8400-e29b-41d4-a716-446655440001","sku":"A"}`))
	p2Rec := buildAMQPPublishFull(1, "orders", "order.created", "550e8400-e29b-41d4-a716-446655440002", []byte(`{"id":"550e8400-e29b-41d4-a716-446655440002","sku":"B"}`))
	p1Live := buildAMQPPublishFull(4, "orders", "order.created", "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb01", []byte(`{"id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb01","sku":"A"}`))
	p2Live := buildAMQPPublishFull(4, "orders", "order.created", "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb02", []byte(`{"id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb02","sku":"B"}`))
	ackRec := buildAMQPBasicAckReply(1, 2)
	recCoalesced := append(append([]byte(nil), p1Rec...), p2Rec...)
	mmAMQP := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("amqp-p1p2-ack", recCoalesced, ackRec, models.LifetimePerTest, false, yesterday),
	})
	ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p1Live}, mmAMQP)
	if err1 != nil || !ok1 || binary.BigEndian.Uint16(decodeMockRespBytes(t, resp1)[1:3]) != 4 {
		t.Fatalf("live [P1] against recorded [P1,P2]->ack MUST serve on ch=4: ok=%v err=%v", ok1, err1)
	}
	ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p2Live}, mmAMQP)
	if err2 != nil || !ok2 || binary.BigEndian.Uint16(decodeMockRespBytes(t, resp2)[1:3]) != 4 {
		t.Fatalf("live [P2] against recorded [P1,P2]->ack MUST serve on ch=4: ok=%v err=%v", ok2, err2)
	}

	// 2. Repeated Bolt magic handshake and TDS PreLogin in one test both serve.
	boltMagic := []byte{0x60, 0x60, 0xb0, 0x17, 0x00, 0x00, 0x04, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	mmBoltHS := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("bolt-hs", boltMagic, []byte{0x00, 0x00, 0x04, 0x04}, models.LifetimePerTest, false, yesterday),
	})
	for i := 1; i <= 2; i++ {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltMagic}, mmBoltHS); err != nil || !ok {
			t.Fatalf("Bolt handshake call %d MUST serve: ok=%v err=%v", i, ok, err)
		}
	}
	tdsPreLogin := []byte{0x12, 0x01, 0x00, 0x0c, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0xff}
	mmTDS := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("tds-prelogin", tdsPreLogin, []byte{0x04, 0x01, 0x00, 0x08, 0x00, 0x00, 0x01, 0x00}, models.LifetimePerTest, false, yesterday),
	})
	for i := 1; i <= 2; i++ {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tdsPreLogin}, mmTDS); err != nil || !ok {
			t.Fatalf("TDS PreLogin call %d MUST serve: ok=%v err=%v", i, ok, err)
		}
	}
	// Non-TDS binary/protobuf write starting with 0x12 must NOT repeat once spent.
	pbWrite := []byte{0x12, 0x09, 0x00, 0x08, 0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03}
	mmPBWrite := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("pb-write-1", pbWrite, []byte("pb-ack"), models.LifetimePerTest, false, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pbWrite}, mmPBWrite); err != nil || !ok {
		t.Fatalf("protobuf write call 1 MUST serve: ok=%v err=%v", ok, err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pbWrite}, mmPBWrite); ok {
		t.Fatalf("spent non-TDS protobuf write starting with 0x12 MUST NOT repeat")
	}

	// 3. Repeated Cassandra SELECT with fresh client timestamp on calls 1, 2, 3,
	//    plus echo-bound disambiguation when re-reading Order A after Order B.
	buildCQLQueryTS := func(query string, tsMicros uint64) []byte {
		var body []byte
		body = binary.BigEndian.AppendUint32(body, uint32(len(query)))
		body = append(body, query...)
		body = append(body, 0x00, 0x01, 0x20)
		body = binary.BigEndian.AppendUint64(body, tsMicros)
		return buildCQLFrame(0x04, 1, 0x07, body)
	}
	cqlSel := "SELECT id, name FROM accounts WHERE tenant = 'acme'"
	recCQL := buildCQLQueryTS(cqlSel, uint64(yesterday.UnixMicro()))
	mmCQL := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("cql-sel-1", recCQL, []byte("cql-rows-ok"), models.LifetimePerTest, false, yesterday),
	})
	for i := 0; i < 3; i++ {
		liveCQL := buildCQLQueryTS(cqlSel, uint64(now.Add(time.Duration(i)*time.Millisecond).UnixMicro()))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCQL}, mmCQL); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "cql-rows-ok" {
			t.Fatalf("Cassandra SELECT repeat %d with fresh timestamp MUST serve: ok=%v got=%q err=%v", i+1, ok, string(decodeMockRespBytes(t, resp)), err)
		}
	}
	recIDA := "550e8400-e29b-41d4-a716-4466554400aa"
	recIDB := "550e8400-e29b-41d4-a716-4466554400bb"
	liveIDA := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcbaa"
	liveIDB := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcbbb"
	mmCQLEcho := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("cql-read-a", buildCQLQueryTS("SELECT * FROM orders WHERE id = '"+recIDA+"'", uint64(yesterday.UnixMicro())), []byte("order-A"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("cql-read-b", buildCQLQueryTS("SELECT * FROM orders WHERE id = '"+recIDB+"'", uint64(yesterday.Add(time.Second).UnixMicro())), []byte("order-B"), models.LifetimePerTest, false, yesterday),
	})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildCQLQueryTS("SELECT * FROM orders WHERE id = '"+liveIDA+"'", uint64(now.UnixMicro()))}, mmCQLEcho); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "order-A" {
		t.Fatalf("first read of Order A MUST serve order-A: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildCQLQueryTS("SELECT * FROM orders WHERE id = '"+liveIDB+"'", uint64(now.Add(time.Millisecond).UnixMicro()))}, mmCQLEcho); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "order-B" {
		t.Fatalf("first read of Order B MUST serve order-B: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildCQLQueryTS("SELECT * FROM orders WHERE id = '"+liveIDA+"'", uint64(now.Add(2*time.Millisecond).UnixMicro()))}, mmCQLEcho); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "order-A" {
		t.Fatalf("re-reading Order A after Order B with fresh timestamp MUST serve order-A (echo-bound), got %q (ok=%v err=%v)", string(decodeMockRespBytes(t, resp)), ok, err)
	}

	// 3b. Prepared CQL SELECT -> RESULT:PREPARED -> 2x EXECUTE repeat with fresh timestamp.
	prepID := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}
	var prepReqBody []byte
	prepReqBody = binary.BigEndian.AppendUint32(prepReqBody, uint32(len(cqlSel)))
	prepReqBody = append(prepReqBody, cqlSel...)
	prepReq := buildCQLFrame(0x04, 1, 0x09, prepReqBody)
	var prepRespBody []byte
	prepRespBody = binary.BigEndian.AppendUint32(prepRespBody, 4) // PREPARED
	prepRespBody = binary.BigEndian.AppendUint16(prepRespBody, uint16(len(prepID)))
	prepRespBody = append(prepRespBody, prepID...)
	prepResp := buildCQLFrame(0x84, 1, 0x08, prepRespBody)
	buildCQLExecTS := func(tsMicros uint64) []byte {
		var body []byte
		body = binary.BigEndian.AppendUint16(body, uint16(len(prepID)))
		body = append(body, prepID...)
		body = append(body, 0x00, 0x01, 0x20)
		body = binary.BigEndian.AppendUint64(body, tsMicros)
		return buildCQLFrame(0x04, 2, 0x0a, body)
	}
	recExec := buildCQLExecTS(uint64(yesterday.UnixMicro()))
	mmCQLExec := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("cql-prep-1", prepReq, prepResp, models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("cql-exec-1", recExec, []byte("cql-exec-rows-ok"), models.LifetimePerTest, false, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepReq}, mmCQLExec); err != nil || !ok {
		t.Fatalf("CQL PREPARE SELECT MUST serve: ok=%v err=%v", ok, err)
	}
	for i := 0; i < 2; i++ {
		liveExec := buildCQLExecTS(uint64(now.Add(time.Duration(i) * time.Millisecond).UnixMicro()))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExec}, mmCQLExec); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "cql-exec-rows-ok" {
			t.Fatalf("CQL EXECUTE prepared SELECT repeat %d MUST serve: ok=%v got=%q err=%v", i+1, ok, string(decodeMockRespBytes(t, resp)), err)
		}
	}

	// 3c. Startup PREPARE SELECT + test executes getProduct(1) and getProduct(2)
	//     with changing stream IDs & timestamps: calls 1, 1, 2 MUST serve prod-1,
	//     prod-1, prod-2 (never prod-2 on the 2nd call for 1).
	buildCQLExecArgTS := func(streamID int16, argVal uint32, tsMicros uint64) []byte {
		var body []byte
		body = binary.BigEndian.AppendUint16(body, uint16(len(prepID)))
		body = append(body, prepID...)
		body = append(body, 0x00, 0x01, 0x21) // consistency ONE, flags = VALUES(0x01) | TIMESTAMP(0x20)
		body = binary.BigEndian.AppendUint16(body, 1)
		body = binary.BigEndian.AppendUint32(body, 4)
		body = binary.BigEndian.AppendUint32(body, argVal)
		body = binary.BigEndian.AppendUint64(body, tsMicros)
		return buildCQLFrame(0x04, streamID, 0x0a, body)
	}
	startupPrepMock := mkGenericBinaryMock("cql-startup-prep", prepReq, prepResp, models.LifetimeSession, false, yesterday)
	execProd1Rec := mkGenericBinaryMock("cql-exec-prod1", buildCQLExecArgTS(1, 1, uint64(yesterday.UnixMicro())), []byte("prod-1"), models.LifetimePerTest, false, yesterday)
	execProd2Rec := mkGenericBinaryMock("cql-exec-prod2", buildCQLExecArgTS(2, 2, uint64(yesterday.Add(time.Second).UnixMicro())), []byte("prod-2"), models.LifetimePerTest, false, yesterday)
	mmStartupExec := setupExactGenericMM(t, []*models.Mock{startupPrepMock, execProd1Rec, execProd2Rec})
	for step, want := range []struct {
		arg    uint32
		stream int16
		resp   string
	}{
		{1, 10, "prod-1"},
		{1, 11, "prod-1"},
		{2, 12, "prod-2"},
	} {
		live := buildCQLExecArgTS(want.stream, want.arg, uint64(now.Add(time.Duration(step)*time.Millisecond).UnixMicro()))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmStartupExec)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != want.resp {
			t.Fatalf("startup PREPARE step %d (arg=%d) want %q, got %q (ok=%v err=%v)", step+1, want.arg, want.resp, string(decodeMockRespBytes(t, resp)), ok, err)
		}
	}

	// 3d. Cross-test PREPARE SELECT: recorded in test 1, test 2 repeats EXECUTE twice.
	mmCross := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmCross.Close)
	mmCross.SetExactMatching(true)
	t1Prep := mkGenericBinaryMock("t1-prep", prepReq, prepResp, models.LifetimePerTest, false, yesterday)
	t2Exec := mkGenericBinaryMock("t2-exec", buildCQLExecArgTS(1, 7, uint64(yesterday.UnixMicro())), []byte("prod-7"), models.LifetimePerTest, false, yesterday)
	allCross := []*models.Mock{t1Prep, t2Exec}
	mmCross.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allCross {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mmCross.SetMocksWithWindow(nil, []*models.Mock{t2Exec}, models.BaseTime, time.Now().Add(time.Hour))
	mmCross.ServeExactTest("test-2", []*models.Mock{t2Exec})
	for i := 0; i < 2; i++ {
		live := buildCQLExecArgTS(int16(20+i), 7, uint64(now.Add(time.Duration(i)*time.Millisecond).UnixMicro()))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmCross)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "prod-7" {
			t.Fatalf("cross-test PREPARE repeat %d want prod-7, got %q (ok=%v err=%v)", i+1, string(decodeMockRespBytes(t, resp)), ok, err)
		}
	}

	// 3e. AMQP glued [publish, channel.close] -> [close-ok] replayed separately:
	//     publish must NOT receive close-ok; channel.close receives close-ok.
	chCloseReq := buildAMQPChannelCloseFrame(1)
	chCloseOK := buildAMQPFrameStrict(1, 1, []byte{0x00, 20, 0x00, 41})
	gluedPubClose := append(append([]byte(nil), p1Rec...), chCloseReq...)
	mmCloseSplit := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("amqp-pub-close", gluedPubClose, chCloseOK, models.LifetimePerTest, false, yesterday),
	})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p1Live}, mmCloseSplit); err != nil || !ok || len(resp) != 0 {
		t.Fatalf("non-last publish of [publish,channel.close]->[close-ok] MUST NOT receive close-ok: ok=%v respLen=%d err=%v", ok, len(resp), err)
	}
	chCloseLive := buildAMQPChannelCloseFrame(4)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{chCloseLive}, mmCloseSplit); err != nil || !ok || len(resp) == 0 {
		t.Fatalf("final channel.close of [publish,channel.close]->[close-ok] MUST receive close-ok: ok=%v respLen=%d err=%v", ok, len(resp), err)
	}

	// 3f. AMQP basic.get and JSON {"action":"auth"} MUST NOT repeat once spent.
	basicGetReq := buildAMQPFrameStrict(1, 1, []byte{0x00, 60, 0x00, 70, 0x00, 0x00, 0x01, 'q', 0x01})
	mmBasicGet := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("amqp-basic-get", basicGetReq, []byte("get-ok-msg"), models.LifetimePerTest, false, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{basicGetReq}, mmBasicGet); err != nil || !ok {
		t.Fatalf("AMQP basic.get call 1 MUST serve: ok=%v err=%v", ok, err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{basicGetReq}, mmBasicGet); ok {
		t.Fatalf("AMQP basic.get call 2 MUST NOT re-deliver spent message")
	}
	payAuth := []byte(`{"action":"auth","amount":100}`)
	mmPayAuth := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("pay-auth-1", string(payAuth), `{"ok":true}`, models.LifetimePerTest, false, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{payAuth}, mmPayAuth); err != nil || !ok {
		t.Fatalf("JSON payment auth call 1 MUST serve: ok=%v err=%v", ok, err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{payAuth}, mmPayAuth); ok {
		t.Fatalf("JSON payment auth call 2 MUST NOT repeat once spent")
	}

	// 4. Cypher RUN command/label/limit refusals + dynamic UUID literal serve + CQL SELECT -> DELETE different word count.
	cypherCases := [][2]string{
		{"MATCH (u:User {id:$id}) RETURN u", "MATCH (u:User {id:$id}) DELETE u"},
		{"MATCH (u:User {id:$id}) RETURN u", "MATCH (u:Order {id:$id}) RETURN u"},
		{"MATCH (u:User) RETURN u LIMIT 10", "MATCH (u:User) RETURN u LIMIT 100"},
		{"MATCH (o:Order {status:'PAID'}) RETURN o", "MATCH (o:Order {status:'CANCELLED'}) RETURN o"},
	}
	for _, pair := range cypherCases {
		if k, r, p := generic.JudgeGenericPairForTest(ctx, buildBoltRun(pair[0]), buildBoltRun(pair[1]), opts); k != "different" {
			t.Fatalf("Cypher diff %q -> %q MUST refuse, got %s (reason=%q place=%q)", pair[0], pair[1], k, r, p)
		}
	}
	if k, _, r := generic.JudgeGenericPairForTest(
		ctx,
		buildBoltRun("MATCH (u:User {id:'550e8400-e29b-41d4-a716-446655440001'}) RETURN u"),
		buildBoltRun("MATCH (u:User {id:'9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb01'}) RETURN u"),
		opts,
	); k == "different" {
		t.Fatalf("Cypher dynamic UUID literal MUST serve, got different (reason=%q)", r)
	}
	cqlSelShort := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT * FROM users"))
	cqlDelLong := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("DELETE FROM users WHERE id = 1"))
	if k, _, _ := generic.JudgeGenericPairForTest(ctx, cqlSelShort, cqlDelLong, opts); k != "different" {
		t.Fatalf("CQL SELECT -> DELETE with different word count MUST refuse, got %s", k)
	}
}

// TestGenericStrict_ColdCacheReadPoolAndNeo4jReadTx verifies:
//   - ColdCacheReadPool serves cross-test AMQP handshake/setup (channel-rewritten)
//     and LDAP searches (message-ID normalized) while refusing writes and
//     strictly isolating two different users/credentials.
//   - Cassandra EXECUTE with RESULT:ROWS (without recorded PREPARE) repeats.
//   - Neo4j read transactions (BEGIN mode=r, RETURN 1, COMMIT) repeat while
//     write RUN stays refused; BEGIN differing bookmark counts return unclear.
//   - Dalli 4 memcached meta-get (`mg`) and LDAP Compare (0x6e) repeat cleanly.
func TestGenericStrict_ColdCacheReadPoolAndNeo4jReadTx(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	// 1. ColdCacheReadPool cross-test reads/handshakes + write refusal + two-user isolation.
	amqpChOpen1 := buildAMQPFrameStrict(1, 1, []byte{0x00, 20, 0x00, 10, 0x00})
	amqpChOpenOK1 := buildAMQPFrameStrict(1, 1, []byte{0x00, 20, 0x00, 11, 0x00, 0x00, 0x00, 0x00})
	amqpChOpen4 := buildAMQPFrameStrict(1, 4, []byte{0x00, 20, 0x00, 10, 0x00})
	ldapSearch1 := buildLDAPRequest(1, 0x63, []byte("dc=example,dc=com"))
	ldapSearch9 := buildLDAPRequest(9, 0x63, []byte("dc=example,dc=com"))
	ldapBindAlice := buildLDAPRequest(1, 0x60, []byte("cn=alice,pw=secretA"))
	ldapBindBob := buildLDAPRequest(2, 0x60, []byte("cn=bob,pw=secretB"))
	t1Write := mkGenericTextMock("t1-write", `{"op":"create","item":"alpha"}`, `{"created":1}`, models.LifetimePerTest, true, yesterday)
	t1UserA := mkGenericTextMock("t1-user-alice", `{"op":"lookup","user":"alice","token":"tok-alice"}`, `{"owner":"alice"}`, models.LifetimePerTest, true, yesterday)
	t1AMQP := mkGenericBinaryMock("t1-amqp-chopen", amqpChOpen1, amqpChOpenOK1, models.LifetimePerTest, false, yesterday)
	t1LDAP := mkGenericBinaryMock("t1-ldap-search", ldapSearch1, []byte("ldap-search-ok"), models.LifetimePerTest, false, yesterday)
	t1Bind := mkGenericBinaryMock("t1-ldap-bind-alice", ldapBindAlice, []byte("bind-alice-ok"), models.LifetimePerTest, false, yesterday)
	t2Own := mkGenericTextMock("t2-own", `{"op":"get","k":"own"}`, `{"ok":1}`, models.LifetimePerTest, true, yesterday.Add(time.Second))

	allCold := []*models.Mock{t1AMQP, t1LDAP, t1Bind, t1Write, t1UserA, t2Own}
	mmCold := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmCold.Close)
	mmCold.SetExactMatching(true)
	mmCold.SetColdCacheOwners(map[string]string{
		t1AMQP.Name:  "T1",
		t1LDAP.Name:  "T1",
		t1Bind.Name:  "T1",
		t1Write.Name: "T1",
		t1UserA.Name: "T1",
		t2Own.Name:   "T2",
	}, []string{"T1", "T2"}, nil, false)
	mmCold.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allCold {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mmCold.SetMocksWithWindow(nil, allCold, models.BaseTime, now.Add(time.Hour))
	mmCold.ServeExactTest("T2", []*models.Mock{t2Own})

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{amqpChOpen4}, mmCold); err != nil || !ok || binary.BigEndian.Uint16(decodeMockRespBytes(t, resp)[1:3]) != 4 {
		t.Fatalf("cross-test AMQP channel.open via ColdCacheReadPool MUST serve on ch=4: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldapSearch9}, mmCold); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ldap-search-ok" {
		t.Fatalf("cross-test LDAP search via ColdCacheReadPool MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"create","item":"alpha"}`)}, mmCold); ok {
		t.Fatalf("cross-test WRITE MUST NEVER be served from ColdCacheReadPool")
	}
	// Two-user auth/credential isolation (ColdCacheReadPool contract Rule 3).
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"lookup","user":"bob","token":"tok-bob"}`)}, mmCold); ok {
		t.Fatalf("two-user isolation: User B JSON lookup MUST NEVER get User A's cold-cache answer")
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldapBindBob}, mmCold); ok {
		t.Fatalf("two-user isolation: User B LDAP Bind MUST NEVER get User A's cold-cache answer")
	}

	// 2. Cassandra EXECUTE with large (>4 KiB) RESULT:ROWS (NO recorded PREPARE in set) repeats cleanly.
	prepID := []byte{0xca, 0xfe, 0xba, 0xbe, 0x01, 0x02, 0x03, 0x04}
	buildExec := func(stream int16, tsMicros uint64) []byte {
		var body []byte
		body = binary.BigEndian.AppendUint16(body, uint16(len(prepID)))
		body = append(body, prepID...)
		body = append(body, 0x00, 0x01, 0x20)
		body = binary.BigEndian.AppendUint64(body, tsMicros)
		return buildCQLFrame(0x04, stream, 0x0a, body)
	}
	var rowsBody []byte
	rowsBody = binary.BigEndian.AppendUint32(rowsBody, 0x0002) // RESULT:ROWS
	rowsBody = binary.BigEndian.AppendUint32(rowsBody, 0x0000) // flags = complete
	rowsBody = binary.BigEndian.AppendUint32(rowsBody, 1)
	rowsBody = append(rowsBody, bytes.Repeat([]byte("row-payload-data"), 400)...) // >6 KiB response
	rowsResp := buildCQLFrame(0x84, 1, 0x08, rowsBody)
	mmNoPrep := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("cql-exec-noprep", buildExec(1, uint64(yesterday.UnixMicro())), rowsResp, models.LifetimePerTest, false, yesterday),
	})
	for i := 0; i < 2; i++ {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildExec(int16(10+i), uint64(now.Add(time.Duration(i)*time.Millisecond).UnixMicro()))}, mmNoPrep); err != nil || !ok {
			t.Fatalf("Cassandra EXECUTE->RESULT:ROWS without recorded PREPARE call %d MUST serve: ok=%v err=%v", i+1, ok, err)
		}
	}

	// 3. Neo4j read transaction (BEGIN mode="r", RUN "RETURN 1", COMMIT) repeats 2x;
	//    write RUN refuses repeat; BEGIN differing bookmark counts return unclear.
	buildBoltBegin := func(mode string, bookmarks ...string) []byte {
		var p []byte
		if len(bookmarks) == 0 {
			p = append(p, 0xb1, 0x11, 0xa1)
			p = append(p, encodePackStreamStr("mode")...)
			p = append(p, encodePackStreamStr(mode)...)
		} else {
			p = append(p, 0xb1, 0x11, 0xa2)
			p = append(p, encodePackStreamStr("mode")...)
			p = append(p, encodePackStreamStr(mode)...)
			p = append(p, encodePackStreamStr("bookmarks")...)
			p = append(p, byte(0x90|len(bookmarks)))
			for _, bm := range bookmarks {
				p = append(p, encodePackStreamStr(bm)...)
			}
		}
		return buildBoltChunkedMessage(p)
	}
	boltBeginRead := buildBoltBegin("r")
	boltRunRet1 := buildBoltRun("RETURN 1")
	boltCommit := buildBoltChunkedMessage([]byte{0xb0, 0x12})
	boltWriteRun := buildBoltRun("CREATE (n:Item {name:'x'})")
	mmBoltTx := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("bolt-begin-r", boltBeginRead, []byte("ok-begin"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("bolt-run-ret1", boltRunRet1, []byte("ok-ret1"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("bolt-commit", boltCommit, []byte("ok-commit"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("bolt-write", boltWriteRun, []byte("ok-write"), models.LifetimePerTest, false, yesterday),
	})
	for round := 1; round <= 2; round++ {
		for _, step := range []struct {
			name string
			req  []byte
		}{
			{"BEGIN(r)", boltBeginRead},
			{"RUN(RETURN 1)", boltRunRet1},
			{"COMMIT", boltCommit},
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{step.req}, mmBoltTx); err != nil || !ok {
				t.Fatalf("Neo4j read tx round %d %s MUST serve: ok=%v err=%v", round, step.name, ok, err)
			}
		}
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltWriteRun}, mmBoltTx); err != nil || !ok {
		t.Fatalf("Neo4j write RUN call 1 MUST serve: ok=%v err=%v", ok, err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltWriteRun}, mmBoltTx); ok {
		t.Fatalf("Neo4j write RUN call 2 MUST refuse repeat")
	}
	if k, _, r := generic.JudgeGenericPairForTest(ctx, buildBoltBegin("r", "bm:1"), buildBoltBegin("r", "bm:1", "bm:2"), opts); k == "different" {
		t.Fatalf("Neo4j BEGIN differing bookmark count MUST NOT refuse, got different (reason=%q)", r)
	}

	// 4. Dalli 4 memcached meta-get (`mg`), LDAP Compare (0x6e), and MQTT PINGREQ repeat cleanly.
	mgReq := []byte("mg session:key v\r\n")
	ldapCmp := buildLDAPRequest(1, 0x6e, []byte("cn=alice,dc=example,dc=com"))
	mqttPing := []byte{0xc0, 0x00}
	mmMiscReads := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("dalli-mg", string(mgReq), "VA 2\r\nok\r\n", models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("ldap-cmp", ldapCmp, []byte("cmp-true"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("mqtt-ping", mqttPing, []byte{0xd0, 0x00}, models.LifetimePerTest, false, yesterday),
	})
	for i := 1; i <= 2; i++ {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mgReq}, mmMiscReads); err != nil || !ok {
			t.Fatalf("Dalli mg call %d MUST serve: ok=%v err=%v", i, ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldapCmp}, mmMiscReads); err != nil || !ok {
			t.Fatalf("LDAP Compare call %d MUST serve: ok=%v err=%v", i, ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mqttPing}, mmMiscReads); err != nil || !ok {
			t.Fatalf("MQTT PINGREQ call %d MUST serve: ok=%v err=%v", i, ok, err)
		}
	}

	// 5. Fixed-clock 13:00 UTC 3-date read: recorded D, D-1, D-2,
	//    replayed one day later as D+1, D, D-1 MUST return 1, 2, 3 (never 1, 1, 2
	//    or 1, 2, 2).
	fixedRec := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
	fixedNow := fixedRec.Add(24 * time.Hour)
	mkDayRead := func(day string) []byte {
		return []byte(fmt.Sprintf(`{"op":"select","day":"%s"}`, day))
	}
	mmDates := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmDates.Close)
	mmDates.SetExactMatching(true)
	mmDates.SetAppClock(func(time.Time) (time.Time, bool) { return fixedNow, true })
	dateMocks := []*models.Mock{
		mkGenericTextMock("day-d", string(mkDayRead("2026-12-24")), "rows-1", models.LifetimePerTest, true, fixedRec),
		mkGenericTextMock("day-d-1", string(mkDayRead("2026-12-23")), "rows-2", models.LifetimePerTest, true, fixedRec.Add(time.Second)),
		mkGenericTextMock("day-d-2", string(mkDayRead("2026-12-22")), "rows-3", models.LifetimePerTest, true, fixedRec.Add(2*time.Second)),
	}
	mmDates.SetMocksWithWindow(nil, dateMocks, models.BaseTime, fixedNow.Add(time.Hour))
	mmDates.ServeExactTest("T-dates", dateMocks)
	for step, tc := range []struct {
		day  string
		want string
	}{
		{"2026-12-25", "rows-1"},
		{"2026-12-24", "rows-2"},
		{"2026-12-23", "rows-3"},
	} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkDayRead(tc.day)}, mmDates)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != tc.want {
			t.Fatalf("fixed-clock 13:00 UTC 3-date read step %d (%s) want %s, got %q (ok=%v err=%v)", step+1, tc.day, tc.want, string(decodeMockRespBytes(t, resp)), ok, err)
		}
	}

	// 6. ColdCacheReadPool: Spring AMQP start-ok with changing connection_name
	//    (bad password refused), confirm.select, queue.bind, reordered CQL
	//    STARTUP, and Cassandra prepared SELECT for product 7 served BEFORE
	//    Test 2's own unused Unclear look-alike for product 9.
	recStartOK := buildAMQPStartOKWire([]amqpTestHeaderEntry{
		{key: "product", kind: 'S', val: []byte("RabbitMQ")},
		{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#4e7095ac:0")},
	}, "PLAIN", "\x00guest\x00guest", "en_US")
	liveStartOK := buildAMQPStartOKWire([]amqpTestHeaderEntry{
		{key: "product", kind: 'S', val: []byte("RabbitMQ")},
		{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#9f12ab:1")},
	}, "PLAIN", "\x00guest\x00guest", "en_US")
	liveStartOKBadUser := buildAMQPStartOKWire([]amqpTestHeaderEntry{
		{key: "product", kind: 'S', val: []byte("RabbitMQ")},
		{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#9f12ab:1")},
	}, "PLAIN", "\x00other\x00secret", "en_US")
	confirmSel1 := buildAMQPConfirmSelect(1)
	confirmSel4 := buildAMQPConfirmSelect(4)
	queueBind1 := buildAMQPFrameStrict(1, 1, []byte{0x00, 50, 0x00, 20, 0x00, 0x00, 0x01, 'q', 0x01, 'e', 0x01, 'k', 0x00, 0x00, 0x00, 0x00, 0x00})
	queueBind4 := buildAMQPFrameStrict(1, 4, []byte{0x00, 50, 0x00, 20, 0x00, 0x00, 0x01, 'q', 0x01, 'e', 0x01, 'k', 0x00, 0x00, 0x00, 0x00, 0x00})
	cqlStartupA := buildCQLFrame(0x04, 1, 0x01, buildCQLStartupBody([][2]string{{"CQL_VERSION", "3.0.0"}, {"DRIVER_NAME", "gocql"}}))
	cqlStartupB := buildCQLFrame(0x04, 3, 0x01, buildCQLStartupBody([][2]string{{"DRIVER_NAME", "gocql"}, {"CQL_VERSION", "3.0.0"}}))
	buildExecArg := func(stream int16, arg uint32, tsMicros uint64) []byte {
		var body []byte
		body = binary.BigEndian.AppendUint16(body, uint16(len(prepID)))
		body = append(body, prepID...)
		body = append(body, 0x00, 0x01, 0x21)
		body = binary.BigEndian.AppendUint16(body, 1)
		body = binary.BigEndian.AppendUint32(body, 4)
		body = binary.BigEndian.AppendUint32(body, arg)
		body = binary.BigEndian.AppendUint64(body, tsMicros)
		return buildCQLFrame(0x04, stream, 0x0a, body)
	}
	var rowsProd7, rowsProd9 []byte
	rowsProd7 = binary.BigEndian.AppendUint32(rowsProd7, 0x0002)
	rowsProd7 = binary.BigEndian.AppendUint32(rowsProd7, 0x0000)
	rowsProd7 = binary.BigEndian.AppendUint32(rowsProd7, 1)
	rowsProd7 = append(rowsProd7, []byte("prod-7-row")...)
	rowsProd9 = binary.BigEndian.AppendUint32(rowsProd9, 0x0002)
	rowsProd9 = binary.BigEndian.AppendUint32(rowsProd9, 0x0000)
	rowsProd9 = binary.BigEndian.AppendUint32(rowsProd9, 1)
	rowsProd9 = append(rowsProd9, []byte("prod-9-row")...)
	respProd7 := buildCQLFrame(0x84, 1, 0x08, rowsProd7)
	respProd9 := buildCQLFrame(0x84, 2, 0x08, rowsProd9)

	t1StartOK := mkGenericBinaryMock("t1-start-ok", recStartOK, []byte("tune-ok"), models.LifetimePerTest, false, yesterday)
	t1Confirm := mkGenericBinaryMock("t1-confirm-sel", confirmSel1, buildAMQPFrameStrict(1, 1, []byte{0x00, 85, 0x00, 11}), models.LifetimePerTest, false, yesterday)
	t1QBind := mkGenericBinaryMock("t1-qbind", queueBind1, buildAMQPFrameStrict(1, 1, []byte{0x00, 50, 0x00, 21}), models.LifetimePerTest, false, yesterday)
	t1Startup := mkGenericBinaryMock("t1-cql-startup", cqlStartupA, []byte("cql-ready"), models.LifetimePerTest, false, yesterday)
	t1ExecProd7 := mkGenericBinaryMock("t1-cql-prod7", buildExecArg(1, 7, uint64(yesterday.UnixMicro())), respProd7, models.LifetimePerTest, false, yesterday)
	t2OwnProd9 := mkGenericBinaryMock("t2-own-prod9", buildExecArg(2, 9, uint64(yesterday.Add(time.Second).UnixMicro())), respProd9, models.LifetimePerTest, false, yesterday.Add(time.Second))
	allCold2 := []*models.Mock{t1StartOK, t1Confirm, t1QBind, t1Startup, t1ExecProd7, t2OwnProd9}
	mmCold2 := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmCold2.Close)
	mmCold2.SetExactMatching(true)
	mmCold2.SetColdCacheOwners(map[string]string{
		t1StartOK.Name:   "T1",
		t1Confirm.Name:   "T1",
		t1QBind.Name:     "T1",
		t1Startup.Name:   "T1",
		t1ExecProd7.Name: "T1",
		t2OwnProd9.Name:  "T2",
	}, []string{"T1", "T2"}, nil, false)
	mmCold2.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allCold2 {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mmCold2.SetMocksWithWindow(nil, allCold2, models.BaseTime, now.Add(time.Hour))
	mmCold2.ServeExactTest("T2", []*models.Mock{t2OwnProd9})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStartOK}, mmCold2); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "tune-ok" {
		t.Fatalf("cross-test Spring AMQP start-ok with new connection_name MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStartOKBadUser}, mmCold2); ok {
		t.Fatalf("cross-test Spring AMQP start-ok with different credentials MUST refuse")
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{confirmSel4}, mmCold2); err != nil || !ok || binary.BigEndian.Uint16(decodeMockRespBytes(t, resp)[1:3]) != 4 {
		t.Fatalf("cross-test AMQP confirm.select MUST serve on ch=4: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{queueBind4}, mmCold2); err != nil || !ok || binary.BigEndian.Uint16(decodeMockRespBytes(t, resp)[1:3]) != 4 {
		t.Fatalf("cross-test AMQP queue.bind MUST serve on ch=4: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlStartupB}, mmCold2); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "cql-ready" {
		t.Fatalf("cross-test reordered CQL STARTUP MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	// Product 7 in Test 2 (while Test 2 owns unused Product 9) MUST get Product 7 from T1 ColdCache, NOT Product 9!
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildExecArg(7, 7, uint64(now.UnixMicro()))}, mmCold2); err != nil || !ok || !bytes.Contains(decodeMockRespBytes(t, resp), []byte("prod-7-row")) {
		t.Fatalf("cross-test Cassandra product 7 MUST get prod-7 from ColdCache before unused look-alike prod-9: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}
	// And Test 2's own Product 9 is STILL untouched and answers Product 9 next!
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildExecArg(8, 9, uint64(now.Add(time.Millisecond).UnixMicro()))}, mmCold2); err != nil || !ok || !bytes.Contains(decodeMockRespBytes(t, resp), []byte("prod-9-row")) {
		t.Fatalf("Test 2 own product 9 MUST still serve prod-9: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
	}

	// 7. Neo4j CALL { ... } read subquery repeats; CALL { CREATE ... } and CALL proc() stay non-reads.
	cypherSubRead := buildBoltRun("MATCH (p:Person) CALL { WITH p MATCH (p)-[:KNOWS]->(f) RETURN count(f) AS n } RETURN p, n")
	cypherSubWrite := buildBoltRun("MATCH (p:Person) CALL { WITH p CREATE (l:Audit) } RETURN p")
	cypherProc := buildBoltRun("MATCH (p:Person) CALL apoc.do.something(p) YIELD value RETURN value")
	mmSub := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("bolt-sub-read", cypherSubRead, []byte("sub-rows"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("bolt-sub-write", cypherSubWrite, []byte("sub-w"), models.LifetimePerTest, false, yesterday),
		mkGenericBinaryMock("bolt-proc", cypherProc, []byte("proc-w"), models.LifetimePerTest, false, yesterday),
	})
	for i := 1; i <= 2; i++ {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cypherSubRead}, mmSub); err != nil || !ok {
			t.Fatalf("Neo4j CALL { } read subquery call %d MUST serve: ok=%v err=%v", i, ok, err)
		}
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cypherSubWrite}, mmSub); !ok {
		t.Fatal("CALL { CREATE } call 1 must match")
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cypherSubWrite}, mmSub); ok {
		t.Fatal("CALL { CREATE } call 2 MUST refuse repeat")
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cypherProc}, mmSub); !ok {
		t.Fatal("CALL proc call 1 must match")
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cypherProc}, mmSub); ok {
		t.Fatal("CALL proc call 2 MUST refuse repeat")
	}

	// 8. Cassandra LWT INSERT ... IF NOT EXISTS returning RESULT:ROWS with [applied] MUST NOT repeat.
	var lwtBody []byte
	lwtBody = binary.BigEndian.AppendUint32(lwtBody, 0x0002) // RESULT:ROWS
	lwtBody = binary.BigEndian.AppendUint32(lwtBody, 0x0001) // GLOBAL_TABLES_SPEC
	lwtBody = binary.BigEndian.AppendUint32(lwtBody, 1)      // 1 col
	lwtBody = append(lwtBody, 0x00, 0x02, 'k', 's', 0x00, 0x01, 't')
	lwtBody = append(lwtBody, 0x00, 0x09)
	lwtBody = append(lwtBody, "[applied]"...)
	lwtResp := buildCQLFrame(0x84, 1, 0x08, lwtBody)
	lwtPrepID := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	buildLWTExec := func(stream int16, tsMicros uint64) []byte {
		var b []byte
		b = binary.BigEndian.AppendUint16(b, uint16(len(lwtPrepID)))
		b = append(b, lwtPrepID...)
		b = append(b, 0x00, 0x01, 0x20)
		b = binary.BigEndian.AppendUint64(b, tsMicros)
		return buildCQLFrame(0x04, stream, 0x0a, b)
	}
	lwtRec := buildLWTExec(1, uint64(yesterday.UnixMicro()))
	mmLWT := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("cql-lwt-write", lwtRec, lwtResp, models.LifetimePerTest, false, yesterday),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lwtRec}, mmLWT); err != nil || !ok {
		t.Fatalf("LWT call 1 MUST serve: ok=%v err=%v", ok, err)
	}
	if ok, _, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lwtRec}, mmLWT); ok {
		t.Fatalf("LWT INSERT IF NOT EXISTS returning [applied] MUST NOT repeat as a read")
	}
}

// TestGenericStrict_KnownValueRealMocksYAML proves the real mocks.yaml ->
// shipped yamlmockdb -> DiskMocks (0-byte budget slim spill) -> MockManager
// loading path for:
//  1. Two values X and Y recorded once outside a test (mix-0/mix-1,
//     UUIDs, emails, names), asked X X X Y Y Y and X Y X Y -> never another
//     value's answer;
//  2. A value recorded only in Test 1 asked in Test 2 (while Test 2
//     has its own unused look-alike Y2) -> returns Test 1's answer, never Y2's;
//  3. Repeated read outside a test asked 3 times through mocks.yaml;
//  4. Legacy recording (LifetimeUnknown, no
//     lifetime metadata) with app's own new UUID + now(), one request at a time.
func TestGenericStrict_KnownValueRealMocksYAML(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	dir := t.TempDir()

	// Write a real mocks.yaml via the shipped yaml mockdb writer.
	ymdb := yamlmockdb.New(zap.NewNop(), dir, "mocks")
	type kvPair struct {
		label string
		reqX  string
		ansX  string
		reqY  string
		ansY  string
	}
	pairs := []kvPair{
		{
			label: "short_word_number",
			reqX:  `{"op":"read","key":"mix-0"}`, ansX: "ans-mix-0",
			reqY: `{"op":"read","key":"mix-1"}`, ansY: "ans-mix-1",
		},
		{
			label: "uuid",
			reqX:  `{"op":"read","id":"550e8400-e29b-41d4-a716-446655440001"}`, ansX: "ans-uuid-X",
			reqY: `{"op":"read","id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}`, ansY: "ans-uuid-Y",
		},
		{
			label: "email",
			reqX:  `{"op":"read","email":"alice@example.com"}`, ansX: "ans-alice",
			reqY: `{"op":"read","email":"bob@example.com"}`, ansY: "ans-bob",
		},
		{
			label: "name",
			reqX:  `{"op":"read","name":"Elena"}`, ansX: "ans-elena",
			reqY: `{"op":"read","name":"Marco"}`, ansY: "ans-marco",
		},
	}

	ts := yesterday
	nextTS := func() time.Time {
		ts = ts.Add(time.Second)
		return ts
	}
	var bgNames []string
	var t2Names []string
	owners := map[string]string{}

	// 1. Outside-test (background/startup) recordings: X and Y once each.
	for _, p := range pairs {
		mx := mkGenericTextMock("bg-"+p.label+"-x", p.reqX, p.ansX, models.LifetimeSession, false, nextTS())
		my := mkGenericTextMock("bg-"+p.label+"-y", p.reqY, p.ansY, models.LifetimeSession, false, nextTS())
		if err := ymdb.InsertMock(ctx, mx, "test-set-0"); err != nil {
			t.Fatalf("InsertMock %s: %v", mx.Name, err)
		}
		if err := ymdb.InsertMock(ctx, my, "test-set-0"); err != nil {
			t.Fatalf("InsertMock %s: %v", my.Name, err)
		}
		bgNames = append(bgNames, mx.Name, my.Name)
	}

	// 2. Test 1 records X1, Test 2 records Y2 (distinct prefixes so they don't
	//    collide with bg pairs above).
	t1Pairs := []kvPair{
		{
			label: "t-short",
			reqX:  `{"op":"lookup","tag":"mix-0"}`, ansX: "t1-mix-0",
			reqY: `{"op":"lookup","tag":"mix-1"}`, ansY: "t2-mix-1",
		},
		{
			label: "t-uuid",
			reqX:  `{"op":"lookup","order_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`, ansX: "t1-uuid-X",
			reqY: `{"op":"lookup","order_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}`, ansY: "t2-uuid-Y",
		},
		{
			label: "t-email",
			reqX:  `{"op":"lookup","email":"carol@example.com"}`, ansX: "t1-carol",
			reqY: `{"op":"lookup","email":"dave@example.com"}`, ansY: "t2-dave",
		},
		{
			label: "t-name",
			reqX:  `{"op":"lookup","name":"Nadia"}`, ansX: "t1-nadia",
			reqY: `{"op":"lookup","name":"Omar"}`, ansY: "t2-omar",
		},
	}
	for _, p := range t1Pairs {
		m1 := mkGenericTextMock("t1-"+p.label, p.reqX, p.ansX, models.LifetimePerTest, true, nextTS())
		m2 := mkGenericTextMock("t2-"+p.label, p.reqY, p.ansY, models.LifetimePerTest, true, nextTS())
		if err := ymdb.InsertMock(ctx, m1, "test-set-0"); err != nil {
			t.Fatalf("InsertMock %s: %v", m1.Name, err)
		}
		if err := ymdb.InsertMock(ctx, m2, "test-set-0"); err != nil {
			t.Fatalf("InsertMock %s: %v", m2.Name, err)
		}
		t2Names = append(t2Names, m2.Name)
		owners[m1.Name] = "test-1"
		owners[m2.Name] = "test-2"
	}

	// 3. Legacy mode recording (no lifetime metadata / LifetimeUnknown):
	//    app sends its own new UUID + now(), one request at a time.
	var legacyNames []string
	for i := 0; i < 5; i++ {
		recReq := fmt.Sprintf(`{"op":"create_item","id":"550e8400-e29b-41d4-a716-44665544%04d","created_at":"%s","kind":"widget"}`, i, yesterday.Add(time.Duration(i)*time.Second).Format(time.RFC3339))
		m := mkGenericTextMock(fmt.Sprintf("legacy-v31323-%d", i), recReq, fmt.Sprintf("legacy-ans-%d", i), models.Lifetime(0), false, nextTS())
		delete(m.Spec.Metadata, models.MetadataLifetimeKey)
		if err := ymdb.InsertMock(ctx, m, "test-set-0"); err != nil {
			t.Fatalf("InsertMock %s: %v", m.Name, err)
		}
		legacyNames = append(legacyNames, m.Name)
		owners[m.Name] = "test-legacy"
	}

	// Read ALL mocks back from the real mocks.yaml via shipped yaml mockdb.
	unfilteredLoaded, err := ymdb.GetUnFilteredMocks(ctx, "test-set-0", models.BaseTime, now.Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	filteredLoaded, err := ymdb.GetFilteredMocks(ctx, "test-set-0", models.BaseTime, now.Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("GetFilteredMocks: %v", err)
	}
	allLoaded := make([]*models.Mock, 0, len(unfilteredLoaded)+len(filteredLoaded))
	allLoaded = append(allLoaded, unfilteredLoaded...)
	allLoaded = append(allLoaded, filteredLoaded...)
	byName := make(map[string]*models.Mock, len(allLoaded))
	for _, m := range allLoaded {
		byName[m.Name] = m
	}

	// Spill ALL loaded mocks into DiskMocks with 0-byte memory budget (slim).
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	for _, m := range allLoaded {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %s: %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	bgMocks := make([]*models.Mock, 0, len(bgNames))
	for _, n := range bgNames {
		bgMocks = append(bgMocks, byName[n])
	}
	t2Mocks := make([]*models.Mock, 0, len(t2Names))
	for _, n := range t2Names {
		t2Mocks = append(t2Mocks, byName[n])
	}
	legacyMocks := make([]*models.Mock, 0, len(legacyNames))
	for _, n := range legacyNames {
		legacyMocks = append(legacyMocks, byName[n])
	}

	// Helper to run X X X Y Y Y and X Y X Y on fresh MockManager loaded from mocks.yaml.
	runOutsideOrder := func(t *testing.T, seqName string, order []bool) {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		bgCopy := make([]*models.Mock, len(bgMocks))
		for i, m := range bgMocks {
			bgCopy[i] = m.DeepCopy()
		}
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(owners, []string{"test-1", "test-2", "test-legacy"}, bgNames, false)
		mm.SetMocksWithWindow(nil, bgCopy, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		mm.ServeExactTest("test-outside-reads", nil)

		for _, p := range pairs {
			for step, askX := range order {
				req, want := p.reqY, p.ansY
				if askX {
					req, want = p.reqX, p.ansX
				}
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(req)}, mm)
				got := string(decodeMockRespBytes(t, resp))
				if err != nil || !ok || got != want {
					t.Fatalf("%s/%s step %d (askX=%v): ok=%v got=%q want=%q err=%v", seqName, p.label, step+1, askX, ok, got, want, err)
				}
			}
		}
	}
	t.Run("outside_XXXYYY", func(t *testing.T) {
		runOutsideOrder(t, "XXXYYY", []bool{true, true, true, false, false, false})
	})
	t.Run("outside_XYXY", func(t *testing.T) {
		runOutsideOrder(t, "XYXY", []bool{true, false, true, false})
	})

	// Test 1's value asked in Test 2 (while Test 2 has its own unused Y2):
	// MUST return Test 1's answer, NEVER Test 2's Y2 answer.
	t.Run("test1_value_asked_in_test2_never_gets_test2_row", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		t2Copy := make([]*models.Mock, len(t2Mocks))
		for i, m := range t2Mocks {
			t2Copy[i] = m.DeepCopy()
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allLoaded {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(owners, []string{"test-1", "test-2", "test-legacy"}, bgNames, false)
		mm.SetMocksWithWindow(t2Copy, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("test-2", t2Copy)

		for _, p := range t1Pairs {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(p.reqX)}, mm)
			got := string(decodeMockRespBytes(t, resp))
			if err != nil || !ok || got != p.ansX {
				t.Fatalf("test-2 asking test-1 %s (%s): ok=%v got=%q want=%q err=%v (must never serve %q)", p.label, p.reqX, ok, got, p.ansX, err, p.ansY)
			}
		}
	})

	// Legacy mode recordings: own new UUID + now, one request at a time -> all pass.
	t.Run("legacy_v31323_own_uuid_and_now_one_by_one", func(t *testing.T) {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		legCopy := make([]*models.Mock, len(legacyMocks))
		for i, m := range legacyMocks {
			legCopy[i] = m.DeepCopy()
		}
		mm.SetMocksWithWindow(nil, legCopy, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("test-legacy", legCopy)
		for i := 0; i < len(legCopy); i++ {
			liveReq := fmt.Sprintf(`{"op":"create_item","id":"99999999-e29b-41d4-a716-44665544%04d","created_at":"%s","kind":"widget"}`, i, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveReq)}, mm)
			got := string(decodeMockRespBytes(t, resp))
			want := fmt.Sprintf("legacy-ans-%d", i)
			if err != nil || !ok || got != want {
				t.Fatalf("legacy the released version call %d: ok=%v got=%q want=%q err=%v", i, ok, got, want, err)
			}
		}
	})

	// Point 82 & 83: caller address 10.x -> 127.0.0.1 serves; SELECT ... FOR UPDATE
	// SKIP LOCKED queue dequeue MUST NOT repeat (never hand out the same job twice).
	t.Run("caller_ip_10x_to_loopback_and_skip_locked_never_repeats", func(t *testing.T) {
		mIP := mkGenericTextMock("caller-ip", `{"op":"fetch","client_ip":"http://10.42.0.17:8080/cb","tenant":"acme"}`, "ip-ok", models.LifetimePerTest, true, yesterday)
		mDeq := mkGenericTextMock("queue-dequeue", "SELECT id, payload FROM jobs WHERE status = 'pending' FOR UPDATE SKIP LOCKED", "job-42", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{mIP, mDeq})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"fetch","client_ip":"http://127.0.0.1:8080/cb","tenant":"acme"}`)}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ip-ok" {
			t.Fatalf("caller IP 10.x -> 127.0.0.1 MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT id, payload FROM jobs WHERE status = 'pending' FOR UPDATE SKIP LOCKED")}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "job-42" {
			t.Fatalf("FOR UPDATE SKIP LOCKED call 1 MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SELECT id, payload FROM jobs WHERE status = 'pending' FOR UPDATE SKIP LOCKED")}, mm); err != nil || ok {
			t.Fatalf("FOR UPDATE SKIP LOCKED call 2 MUST refuse (queue dequeue must never repeat): ok=%v err=%v", ok, err)
		}
	})
}

// TestGenericStrict_FinalBlockersN1N2WalkB1F1 covers:
//  1. generic-N1: two tests each recording dates D, D-1, D-2 replayed 1 day
//     later at 13:00 UTC (D+1, D, D-1) -> Test 2 gets T2-1, T2-2, T2-3 (never
//     Test 1's D rows on call 2);
//  2. generic-N2: leftover unconfirmed AMQP publish with an unused
//     basic.ack -> basic.deliver recording keeps the connection open;
//  3. walk-B1: Cassandra QUERY & EXECUTE (v4 & v5) with one new UUID recorded
//     twice (NEW, PAID) and replayed 3 times with fresh timestamps -> NEW, PAID, PAID;
//  4. generic-F1: >4 KiB Cassandra v4 EXECUTE repeated with new stream ID & timestamp;
//  5. walk-F1 (USE): CQL USE keyspace treated as repeatable handshake.
func TestGenericStrict_FinalBlockersN1N2WalkB1F1(t *testing.T) {
	ctx := context.Background()

	// 1. generic-N1: 2-test 3-date replay at fixed clock 13:00 UTC.
	t.Run("N1_two_test_dates_at_1300UTC", func(t *testing.T) {
		recNow := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
		liveNow := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
		mkDateBolt := func(day string) []byte {
			return buildBoltRunWithParams("MATCH (o:Order) WHERE o.day = $day AND o.tenant = 'acme-corp-dashboard-metrics-service-v2' RETURN o.id, o.total, o.status, o.created_at", [][2]string{{"day", day}})
		}
		t1D0 := mkGenericBinaryMock("t1-d0", mkDateBolt("2026-12-24"), []byte("T1-D0"), models.LifetimePerTest, true, recNow)
		t1D1 := mkGenericBinaryMock("t1-d1", mkDateBolt("2026-12-23"), []byte("T1-D1"), models.LifetimePerTest, true, recNow.Add(time.Second))
		t1D2 := mkGenericBinaryMock("t1-d2", mkDateBolt("2026-12-22"), []byte("T1-D2"), models.LifetimePerTest, true, recNow.Add(2*time.Second))
		t2D0 := mkGenericBinaryMock("t2-d0", mkDateBolt("2026-12-24"), []byte("T2-1"), models.LifetimePerTest, true, recNow.Add(10*time.Second))
		t2D1 := mkGenericBinaryMock("t2-d1", mkDateBolt("2026-12-23"), []byte("T2-2"), models.LifetimePerTest, true, recNow.Add(11*time.Second))
		t2D2 := mkGenericBinaryMock("t2-d2", mkDateBolt("2026-12-22"), []byte("T2-3"), models.LifetimePerTest, true, recNow.Add(12*time.Second))

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = disk.Close() }()
		for _, m := range []*models.Mock{t1D0, t1D1, t1D2, t2D0, t2D1, t2D2} {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		_ = disk.Flush()
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(map[string]string{
			"t1-d0": "test-1", "t1-d1": "test-1", "t1-d2": "test-1",
			"t2-d0": "test-2", "t2-d1": "test-2", "t2-d2": "test-2",
		}, []string{"test-1", "test-2"}, nil, false)
		mm.SetMocksWithWindow([]*models.Mock{t2D0, t2D1, t2D2}, nil, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactTest("test-2", []*models.Mock{t2D0, t2D1, t2D2})

		for _, tc := range []struct{ day, want string }{
			{"2026-12-25", "T2-1"},
			{"2026-12-24", "T2-2"},
			{"2026-12-23", "T2-3"},
		} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkDateBolt(tc.day)}, mm)
			got := string(decodeMockRespBytes(t, resp))
			if err != nil || !ok || got != tc.want {
				t.Fatalf("N1 live day=%s: ok=%v got=%q want=%q err=%v", tc.day, ok, got, tc.want, err)
			}
		}
	})

	// 2. generic-N2: leftover unconfirmed AMQP publish with unused basic.ack -> basic.deliver.
	t.Run("N2_amqp_leftover_publish_with_unused_ack_deliver", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.Add(-24 * time.Hour)
		ackReq := buildAMQPBasicAckReply(1, 7)
		deliverResp := buildAMQPBasicDeliverFrame(1, "ctag-1", 8)
		unusedAck := mkGenericBinaryMock("ack-deliver", ackReq, deliverResp, models.LifetimePerTest, true, yesterday)
		leftoverPub := buildAMQPPublishFull(1, "events", "order.created", "corr-live", []byte(`{"event":"created"}`))
		mm := setupExactGenericMM(t, []*models.Mock{unusedAck})
		ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{leftoverPub}, mm)
		if err != nil || !ok {
			t.Fatalf("N2 leftover AMQP publish with unused ack->deliver MUST stay open: ok=%v err=%v", ok, err)
		}
	})

	// 3. walk-B1: Cassandra QUERY & EXECUTE (v4 & v5) recorded twice (NEW, PAID)
	//    on UUID u, replayed 3 times on new UUID v with fresh timestamps -> NEW, PAID, PAID.
	t.Run("walkB1_cql_query_and_execute_v4_v5_point20", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.Add(-24 * time.Hour)
		recUUID := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x47, 0x88, 0x89, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
		liveUUID := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x41, 0x22, 0x93, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x02}
		prepID := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}

		buildExecFrame := func(ver byte, stream int16, uuid16 []byte, tsMicros uint64) []byte {
			var b []byte
			b = binary.BigEndian.AppendUint16(b, uint16(len(prepID)))
			b = append(b, prepID...)
			if ver == 0x05 {
				b = binary.BigEndian.AppendUint16(b, 0) // empty result_metadata_id
			}
			b = append(b, 0x00, 0x01) // consistency ONE
			if ver == 0x05 {
				b = binary.BigEndian.AppendUint32(b, 0x00000021) // VALUES | WITH_DEFAULT_TIMESTAMP
			} else {
				b = append(b, 0x21) // VALUES | WITH_DEFAULT_TIMESTAMP
			}
			b = binary.BigEndian.AppendUint16(b, 1) // 1 value
			b = binary.BigEndian.AppendUint32(b, uint32(len(uuid16)))
			b = append(b, uuid16...)
			b = binary.BigEndian.AppendUint64(b, tsMicros)
			frame := buildCQLFrame(ver, stream, 0x0a, b)
			if ver == 0x05 {
				// Wrap in self-contained v5 uncompressed segment (6-byte header + 4-byte trailer).
				hdr := make([]byte, 6)
				pLen := uint32(len(frame)) | (1 << 17) // self-contained bit
				hdr[0] = byte(pLen)
				hdr[1] = byte(pLen >> 8)
				hdr[2] = byte(pLen >> 16)
				seg := append(hdr, frame...)
				seg = append(seg, 0, 0, 0, 0)
				return seg
			}
			return frame
		}
		buildQueryWithUUID := func(ver byte, stream int16, uuid16 []byte, tsMicros uint64) []byte {
			q := "SELECT id, status, total FROM orders WHERE id = ?"
			var b []byte
			b = binary.BigEndian.AppendUint32(b, uint32(len(q)))
			b = append(b, q...)
			b = append(b, 0x00, 0x01)
			if ver == 0x05 {
				b = binary.BigEndian.AppendUint32(b, 0x00000021)
			} else {
				b = append(b, 0x21)
			}
			b = binary.BigEndian.AppendUint16(b, 1)
			b = binary.BigEndian.AppendUint32(b, uint32(len(uuid16)))
			b = append(b, uuid16...)
			b = binary.BigEndian.AppendUint64(b, tsMicros)
			return buildCQLFrame(ver, stream, 0x07, b)
		}
		mkRowsResp := func(tag string) []byte {
			var rb []byte
			rb = binary.BigEndian.AppendUint32(rb, 0x0002) // RESULT:ROWS
			rb = binary.BigEndian.AppendUint32(rb, 0x0001)
			rb = binary.BigEndian.AppendUint32(rb, 1)
			rb = append(rb, 0x00, 0x02, 'k', 's', 0x00, 0x06, 'o', 'r', 'd', 'e', 'r', 's')
			rb = append(rb, 0x00, 0x06, 's', 't', 'a', 't', 'u', 's', 0x00, 0x0d)
			rb = binary.BigEndian.AppendUint32(rb, 1)
			rb = binary.BigEndian.AppendUint32(rb, uint32(len(tag)))
			rb = append(rb, tag...)
			return buildCQLFrame(0x84, 1, 0x08, rb)
		}

		for _, tc := range []struct {
			name string
			mk   func(stream int16, u []byte, ts uint64) []byte
		}{
			{"v4_EXECUTE", func(s int16, u []byte, ts uint64) []byte { return buildExecFrame(0x04, s, u, ts) }},
			{"v5_EXECUTE", func(s int16, u []byte, ts uint64) []byte { return buildExecFrame(0x05, s, u, ts) }},
			{"v4_QUERY", func(s int16, u []byte, ts uint64) []byte { return buildQueryWithUUID(0x04, s, u, ts) }},
			{"v5_QUERY", func(s int16, u []byte, ts uint64) []byte { return buildQueryWithUUID(0x05, s, u, ts) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r1 := mkGenericBinaryMock("cql-1", tc.mk(1, recUUID, uint64(yesterday.UnixMicro())), mkRowsResp("NEW"), models.LifetimePerTest, true, yesterday)
				r2 := mkGenericBinaryMock("cql-2", tc.mk(2, recUUID, uint64(yesterday.Add(2*time.Second).UnixMicro())), mkRowsResp("PAID"), models.LifetimePerTest, true, yesterday.Add(2*time.Second))
				mm := setupExactGenericMM(t, []*models.Mock{r1, r2})
				wants := []string{"NEW", "PAID", "PAID"}
				for i, want := range wants {
					live := tc.mk(int16(10+i), liveUUID, uint64(now.Add(time.Duration(i)*time.Second).UnixMicro()))
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
					got := string(decodeMockRespBytes(t, resp))
					if err != nil || !ok || !strings.Contains(got, want) {
						t.Fatalf("%s call %d: ok=%v got=%q want contains %q err=%v", tc.name, i+1, ok, got, want, err)
					}
				}
			})
		}
	})

	// 4. generic-F1: >4 KiB Cassandra v4 EXECUTE repeated with new stream ID & timestamp.
	t.Run("F1_cql_v4_execute_over_4kb_repeat", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.Add(-24 * time.Hour)
		prepID := []byte{0xca, 0xfe, 0xba, 0xbe, 0x01, 0x02, 0x03, 0x04}
		buildBigExec := func(stream int16, tsMicros uint64) []byte {
			var b []byte
			b = binary.BigEndian.AppendUint16(b, uint16(len(prepID)))
			b = append(b, prepID...)
			b = append(b, 0x00, 0x01, 0x21)
			const nVals = 250
			b = binary.BigEndian.AppendUint16(b, nVals)
			for i := 0; i < nVals; i++ {
				b = binary.BigEndian.AppendUint32(b, 16)
				b = append(b, byte(i), 0x11, 0x22, 0x33, 0x44, 0x55, 0x46, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, byte(i^0xff))
			}
			b = binary.BigEndian.AppendUint64(b, tsMicros)
			return buildCQLFrame(0x04, stream, 0x0a, b)
		}
		var rb []byte
		rb = binary.BigEndian.AppendUint32(rb, 0x0002)
		rb = binary.BigEndian.AppendUint32(rb, 0x0001)
		rb = binary.BigEndian.AppendUint32(rb, 1)
		rb = append(rb, 0x00, 0x02, 'k', 's', 0x00, 0x01, 't', 0x00, 0x02, 'i', 'd', 0x00, 0x0d)
		bigResp := buildCQLFrame(0x84, 1, 0x08, rb)
		rec := buildBigExec(1, uint64(yesterday.UnixMicro()))
		if len(rec) <= 4096 {
			t.Fatalf("test fixture must exceed 4096 bytes, got %d", len(rec))
		}
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("big-exec", rec, bigResp, models.LifetimePerTest, true, yesterday),
		})
		for i := 1; i <= 2; i++ {
			live := buildBigExec(int16(20+i), uint64(now.Add(time.Duration(i)*time.Second).UnixMicro()))
			ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			if err != nil || !ok {
				t.Fatalf("F1 >4KB CQL EXECUTE call %d MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})

	// 5. walk-F1 (USE): CQL USE keyspace treated as repeatable handshake.
	t.Run("walkF1_cql_use_keyspace_repeats", func(t *testing.T) {
		yesterday := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
		useFrame := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("USE shop"))
		useResp := buildCQLFrame(0x84, 1, 0x08, []byte{0x00, 0x00, 0x00, 0x03, 0x00, 0x04, 's', 'h', 'o', 'p'})
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cql-use-shop", useFrame, useResp, models.LifetimePerTest, true, yesterday),
		})
		for i := 1; i <= 2; i++ {
			ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{useFrame}, mm)
			if err != nil || !ok {
				t.Fatalf("CQL USE shop call %d MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})
}

// TestGenericStrict_B1OwnNormalizedReadBeforeColdCacheAndBg proves B1:
// a test's own unused (and already-answered) normalized read (e.g. CQL SELECT
// with fresh client timestamp and stream ID) ALWAYS beats start-up/background
// and cross-test ColdCacheReadPool recordings:
//  1. Two tests record the same SELECT with answers A and B: Test 2 gets B;
//  2. Test 2 records "read -> B1, update, read -> B2" while Test 1 has A:
//     Test 2 gets B1 then B2 then B2;
//  3. Start-up SELECT without lifetime tag (already spent) vs Test 2's own
//     unused SELECT: Test 2's own wins first, then repeats Test 2's own.
func TestGenericStrict_B1OwnNormalizedReadBeforeColdCacheAndBg(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const longSQL = "SELECT order_id, customer_id, status, currency, total_cents, created_at, updated_at, warehouse_code, shipping_tier FROM production_orders_ledger WHERE tenant_id = 'acme-global-store' AND archived = false"
	buildCQLSelectWithTS := func(stream int16, tsMicros uint64) []byte {
		var b []byte
		b = binary.BigEndian.AppendUint32(b, uint32(len(longSQL)))
		b = append(b, longSQL...)
		b = append(b, 0x00, 0x01, 0x20) // consistency ONE, flag WITH_DEFAULT_TIMESTAMP
		b = binary.BigEndian.AppendUint64(b, tsMicros)
		return buildCQLFrame(0x04, stream, 0x07, b)
	}
	mkRowsResp := func(tag string) []byte {
		var rb []byte
		rb = binary.BigEndian.AppendUint32(rb, 0x0002)
		rb = binary.BigEndian.AppendUint32(rb, 0x0001)
		rb = binary.BigEndian.AppendUint32(rb, 1)
		rb = append(rb, 0x00, 0x02, 'k', 's', 0x00, 0x06, 'o', 'r', 'd', 'e', 'r', 's')
		rb = append(rb, 0x00, 0x04, 'r', 'o', 'w', 's', 0x00, 0x0d)
		rb = binary.BigEndian.AppendUint32(rb, 1)
		rb = binary.BigEndian.AppendUint32(rb, uint32(len(tag)))
		rb = append(rb, tag...)
		return buildCQLFrame(0x84, 1, 0x08, rb)
	}

	// Row 1: Two tests record the same SELECT (answers A vs B) -> Test 2 gets B.
	t.Run("two_tests_same_select_own_wins", func(t *testing.T) {
		mT1 := mkGenericBinaryMock("t1-orders", buildCQLSelectWithTS(1, uint64(yesterday.UnixMicro())), mkRowsResp("TWO-ROWS-T1"), models.LifetimePerTest, true, yesterday)
		mT2 := mkGenericBinaryMock("t2-orders", buildCQLSelectWithTS(2, uint64(yesterday.Add(5*time.Second).UnixMicro())), mkRowsResp("THREE-ROWS-T2"), models.LifetimePerTest, true, yesterday.Add(5*time.Second))

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = disk.Close() }()
		for _, m := range []*models.Mock{mT1, mT2} {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		_ = disk.Flush()
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all1 := []*models.Mock{mT1.DeepCopy(), mT2.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all1 {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(map[string]string{
			"t1-orders": "test-1",
			"t2-orders": "test-2",
		}, []string{"test-1", "test-2"}, nil, false)
		mm.SetMocksWithWindow([]*models.Mock{mT2}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("test-2", []*models.Mock{mT2})

		live := buildCQLSelectWithTS(9, uint64(now.UnixMicro()))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
		got := string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || !strings.Contains(got, "THREE-ROWS-T2") {
			t.Fatalf("Row 1 Test 2 own SELECT: ok=%v got=%q want contains THREE-ROWS-T2 (not TWO-ROWS-T1) err=%v", ok, got, err)
		}
	})

	// Row 2: Test 2 records read -> B1, update, read -> B2 while Test 1 has A:
	// Test 2 gets B1, then B2, then B2 (repeats its own latest answer, never Test 1's A).
	t.Run("read_update_read_in_test2", func(t *testing.T) {
		mT1 := mkGenericBinaryMock("t1-read", buildCQLSelectWithTS(1, uint64(yesterday.UnixMicro())), mkRowsResp("ANS-T1-A"), models.LifetimePerTest, true, yesterday)
		mT2First := mkGenericBinaryMock("t2-read-1", buildCQLSelectWithTS(2, uint64(yesterday.Add(5*time.Second).UnixMicro())), mkRowsResp("ANS-T2-B1"), models.LifetimePerTest, true, yesterday.Add(5*time.Second))
		mT2Second := mkGenericBinaryMock("t2-read-2", buildCQLSelectWithTS(3, uint64(yesterday.Add(7*time.Second).UnixMicro())), mkRowsResp("ANS-T2-B2"), models.LifetimePerTest, true, yesterday.Add(7*time.Second))

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		defer func() { _ = disk.Close() }()
		for _, m := range []*models.Mock{mT1, mT2First, mT2Second} {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		_ = disk.Flush()
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all2 := []*models.Mock{mT1.DeepCopy(), mT2First.DeepCopy(), mT2Second.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all2 {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetColdCacheSource(disk.RangeKeysMeta)
		mm.SetColdCacheOwners(map[string]string{
			"t1-read":   "test-1",
			"t2-read-1": "test-2",
			"t2-read-2": "test-2",
		}, []string{"test-1", "test-2"}, nil, false)
		mm.SetMocksWithWindow([]*models.Mock{mT2First, mT2Second}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("test-2", []*models.Mock{mT2First, mT2Second})

		for i, want := range []string{"ANS-T2-B1", "ANS-T2-B2", "ANS-T2-B2"} {
			live := buildCQLSelectWithTS(int16(10+i), uint64(now.Add(time.Duration(i)*time.Second).UnixMicro()))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			got := string(decodeMockRespBytes(t, resp))
			if err != nil || !ok || !strings.Contains(got, want) {
				t.Fatalf("Row 2 call %d: ok=%v got=%q want contains %s err=%v", i+1, ok, got, want, err)
			}
		}
	})

	// Row 3: Start-up SELECT without lifetime tag (already spent) vs Test 2's
	// own unused SELECT -> Test 2's own wins first, and repeats Test 2's own
	// (never preempted by the spent start-up recording).
	t.Run("startup_without_lifetime_tag_own_wins", func(t *testing.T) {
		mBoot := mkGenericBinaryMock("boot-select", buildCQLSelectWithTS(1, uint64(yesterday.UnixMicro())), mkRowsResp("ANS-BOOT"), models.Lifetime(0), false, yesterday)
		delete(mBoot.Spec.Metadata, models.MetadataLifetimeKey)
		mOwn := mkGenericBinaryMock("own-select", buildCQLSelectWithTS(2, uint64(yesterday.Add(5*time.Second).UnixMicro())), mkRowsResp("ANS-OWN-T2"), models.LifetimePerTest, true, yesterday.Add(5*time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all3 := []*models.Mock{mBoot.DeepCopy(), mOwn.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all3 {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBoot}, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-select"}, nil)

		// First consume mBoot in Test 1 (which has no own recordings), placing
		// mBoot into SpentBackground.
		mm.ServeExactTest("test-1", nil)
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildCQLSelectWithTS(5, uint64(now.UnixMicro()))}, mm)
		if err1 != nil || !ok1 || !strings.Contains(string(decodeMockRespBytes(t, resp1)), "ANS-BOOT") {
			t.Fatalf("Test 1 startup spend: ok=%v got=%q err=%v", ok1, string(decodeMockRespBytes(t, resp1)), err1)
		}

		// Now open Test 2 which HAS its own unused SELECT (ANS-OWN-T2).
		mm.ServeExactTest("test-2", []*models.Mock{mOwn})
		for i := 1; i <= 2; i++ {
			live := buildCQLSelectWithTS(int16(20+i), uint64(now.Add(time.Duration(i)*time.Second).UnixMicro()))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			got := string(decodeMockRespBytes(t, resp))
			if err != nil || !ok || !strings.Contains(got, "ANS-OWN-T2") {
				t.Fatalf("Row 3 Test 2 call %d: ok=%v got=%q want contains ANS-OWN-T2 (not ANS-BOOT) err=%v", i, ok, got, err)
			}
		}
	})

	// Row 4: LDAP dynamic read-modify-read with incrementing messageIDs and a
	// fresh UUID in the filter must advance through unused own recordings
	// (PENDING -> ACTIVE -> ACTIVE) instead of repeating the first stale answer.
	t.Run("ldap_dynamic_read_modify_read_advances_to_next_own", func(t *testing.T) {
		recUUID := "11111111-1111-4111-8111-111111111111"
		liveUUID := "22222222-2222-4222-8222-222222222222"
		mPending := mkGenericBinaryMock("ldap-read-1", buildLDAPRequest(1, 0x63, []byte("(uid="+recUUID+")")), []byte("LDAP-PENDING"), models.LifetimePerTest, true, yesterday)
		mActive := mkGenericBinaryMock("ldap-read-2", buildLDAPRequest(3, 0x63, []byte("(uid="+recUUID+")")), []byte("LDAP-ACTIVE"), models.LifetimePerTest, true, yesterday.Add(2*time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{mPending, mActive}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
		mm.ServeExactTest("test-ldap-rmr", []*models.Mock{mPending, mActive})

		calls := []struct {
			msgID byte
			want  string
		}{
			{10, "LDAP-PENDING"},
			{12, "LDAP-ACTIVE"},
			{14, "LDAP-ACTIVE"},
		}
		for i, tc := range calls {
			live := buildLDAPRequest(tc.msgID, 0x63, []byte("(uid="+liveUUID+")"))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			got := string(decodeMockRespBytes(t, resp))
			if err != nil || !ok || got != tc.want {
				t.Fatalf("Row 4 LDAP call %d (msgID=%d): ok=%v got=%q want=%q err=%v", i+1, tc.msgID, ok, got, tc.want, err)
			}
		}
	})

	// Row 5: Two equal CQL SELECTs recorded on streams 128 and 192 and
	// replayed with fresh timestamps in reverse order (192 then 128) must each
	// receive the answer carrying the live stream ID on fast path, slow path,
	// and unused background recordings.
	t.Run("cql_same_select_prefers_same_stream_fast_slow_and_bg", func(t *testing.T) {
		mkRowsRespOnStream := func(stream int16, tag string) []byte {
			var rb []byte
			rb = binary.BigEndian.AppendUint32(rb, 0x0002)
			rb = binary.BigEndian.AppendUint32(rb, 0x0001)
			rb = binary.BigEndian.AppendUint32(rb, 1)
			rb = append(rb, 0x00, 0x02, 'k', 's', 0x00, 0x06, 'o', 'r', 'd', 'e', 'r', 's')
			rb = append(rb, 0x00, 0x04, 'r', 'o', 'w', 's', 0x00, 0x0d)
			rb = binary.BigEndian.AppendUint32(rb, 1)
			rb = binary.BigEndian.AppendUint32(rb, uint32(len(tag)))
			rb = append(rb, tag...)
			return buildCQLFrame(0x84, stream, 0x08, rb)
		}
		runCase := func(t *testing.T, useSlowPath bool, inBg bool) {
			t.Helper()
			lt := models.LifetimePerTest
			if inBg {
				lt = models.LifetimeSession
			}
			m128 := mkGenericBinaryMock("cql-s128", buildCQLSelectWithTS(128, uint64(yesterday.UnixMicro())), mkRowsRespOnStream(128, "ROW-128"), lt, !inBg, yesterday)
			m192 := mkGenericBinaryMock("cql-s192", buildCQLSelectWithTS(192, uint64(yesterday.Add(time.Second).UnixMicro())), mkRowsRespOnStream(192, "ROW-192"), lt, !inBg, yesterday.Add(time.Second))

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			all := []*models.Mock{m128.DeepCopy(), m192.DeepCopy()}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			if inBg {
				mm.SetMocksWithWindow(nil, []*models.Mock{m128, m192}, models.BaseTime, now.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"cql-s128", "cql-s192"}, nil)
				mm.ServeExactTest("test-bg-streams", nil)
			} else {
				mm.SetMocksWithWindow([]*models.Mock{m128, m192}, nil, models.BaseTime, now.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
				mm.ServeExactTest("test-own-streams", []*models.Mock{m128, m192})
			}

			var db integrations.MockMemDb = mm
			if useSlowPath {
				db = slowPathOnlyMM{MockManager: mm}
			}

			for i, wantStream := range []int16{192, 128} {
				live := buildCQLSelectWithTS(wantStream, uint64(now.Add(time.Duration(i)*time.Second).UnixMicro()))
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, db)
				rawResp := decodeMockRespBytes(t, resp)
				if err != nil || !ok || len(rawResp) < 4 {
					t.Fatalf("call %d (stream %d): ok=%v len=%d err=%v", i+1, wantStream, ok, len(rawResp), err)
				}
				gotStream := int16(binary.BigEndian.Uint16(rawResp[2:4]))
				if gotStream != wantStream {
					t.Fatalf("call %d: got response stream %d, want live stream %d", i+1, gotStream, wantStream)
				}
			}
		}

		t.Run("fast_path_own", func(t *testing.T) { runCase(t, false, false) })
		t.Run("slow_path_own", func(t *testing.T) { runCase(t, true, false) })
		t.Run("fast_path_unused_bg", func(t *testing.T) { runCase(t, false, true) })
		t.Run("slow_path_unused_bg", func(t *testing.T) { runCase(t, true, true) })
	})
}

// slowPathOnlyMM wraps *proxy.MockManager preserving all exact/dynamicval
// store interfaces while returning 0 for StagingGeneration so fuzzyMatch takes
// its non-staged slow path.
type slowPathOnlyMM struct {
	*proxy.MockManager
}

func (slowPathOnlyMM) StagingGeneration() uint64                  { return 0 }
func (slowPathOnlyMM) StagingGenerationByKind(models.Kind) uint64 { return 0 }

// TestGenericStrict_WalkG1G2TextNumbersAndContentLength proves:
//  1. G1: CQL text assignments (`SET duration_ms = 132`, `WHERE hour_bucket = 490734`)
//     pass the real column name left of `=` to the judge (never empty field name).
//  2. G2: Unnamed positional byte-count numbers in text wire commands (beanstalkd
//     `put 1024 0 60 187` -> `186`) are marked Unclear (served with notice) when
//     unknown, while known recorded numbers still refuse.
//  3. CQL `LIMIT 10` -> `LIMIT 100` and `OFFSET 10` -> `OFFSET 20` stay refused
//     with field name `limit`/`offset`.
//  4. SIP/wire `Content-Length: 187` -> `186` is marked Unclear (served with notice).
func TestGenericStrict_WalkG1G2TextNumbersAndContentLength(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	opts := dynamicval.Options{
		RecordedAt: now.Add(-24 * time.Hour),
		Now:        now,
	}

	t.Run("G1_cql_equals_passes_column_name", func(t *testing.T) {
		recUpd := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("UPDATE requests SET duration_ms = 132 WHERE id = 'req-fixed'"))
		liveUpd := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("UPDATE requests SET duration_ms = 147 WHERE id = 'req-fixed'"))
		if k, reason, place := generic.JudgeGenericPairForTest(ctx, recUpd, liveUpd, opts); k == "different" {
			t.Fatalf("CQL SET duration_ms = 132 -> 147 must NOT refuse, got %s/%s/%q", k, reason, place)
		}

		recHour := opts.RecordedAt.UTC().Unix() / 3600
		liveHour := opts.Now.UTC().Unix() / 3600
		recSel := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM hourly_stats WHERE hour_bucket = %d AND tenant = 'acme'", recHour)))
		liveSel := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM hourly_stats WHERE hour_bucket = %d AND tenant = 'acme'", liveHour)))
		if k, reason, place := generic.JudgeGenericPairForTest(ctx, recSel, liveSel, opts); k == "different" {
			t.Fatalf("CQL WHERE hour_bucket = %d -> %d must NOT refuse, got %s/%s/%q", recHour, liveHour, k, reason, place)
		}

		// Same clock distance (2 hours earlier on both clocks) must also serve.
		recSelDist := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM hourly_stats WHERE hour_bucket = %d AND tenant = 'acme'", recHour-2)))
		liveSelDist := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM hourly_stats WHERE hour_bucket = %d AND tenant = 'acme'", liveHour-2)))
		if k, reason, place := generic.JudgeGenericPairForTest(ctx, recSelDist, liveSelDist, opts); k == "different" {
			t.Fatalf("CQL WHERE hour_bucket same-distance %d -> %d must NOT refuse, got %s/%s/%q", recHour-2, liveHour-2, k, reason, place)
		}

		// Wrong clock distance on hour_bucket must STILL refuse.
		liveSelBad := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM hourly_stats WHERE hour_bucket = %d AND tenant = 'acme'", liveHour+5)))
		if k, _, place := generic.JudgeGenericPairForTest(ctx, recSel, liveSelBad, opts); k != "different" || place != "hour_bucket" {
			t.Fatalf("CQL WHERE hour_bucket wrong distance must refuse with hour_bucket, got %s/%q", k, place)
		}

		// 8-digit epoch minute under a "minute" field name must also serve.
		recMin := opts.RecordedAt.UTC().Unix() / 60
		liveMin := opts.Now.UTC().Unix() / 60
		recMinSel := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM minute_stats WHERE minute_bucket = %d AND tenant = 'acme'", recMin)))
		liveMinSel := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody(fmt.Sprintf("SELECT total FROM minute_stats WHERE minute_bucket = %d AND tenant = 'acme'", liveMin)))
		if k, reason, place := generic.JudgeGenericPairForTest(ctx, recMinSel, liveMinSel, opts); k == "different" {
			t.Fatalf("CQL WHERE minute_bucket = %d -> %d must NOT refuse, got %s/%s/%q", recMin, liveMin, k, reason, place)
		}

		recLim := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM orders WHERE tenant = 'acme' LIMIT 10"))
		liveLim := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM orders WHERE tenant = 'acme' LIMIT 100"))
		if k, _, place := generic.JudgeGenericPairForTest(ctx, recLim, liveLim, opts); k != "different" || place != "limit" {
			t.Fatalf("CQL LIMIT 10 -> 100 must refuse with field limit, got %s/%q", k, place)
		}

		recOff := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM orders WHERE tenant = 'acme' OFFSET 10"))
		liveOff := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM orders WHERE tenant = 'acme' OFFSET 20"))
		if k, _, place := generic.JudgeGenericPairForTest(ctx, recOff, liveOff, opts); k != "different" || place != "offset" {
			t.Fatalf("CQL OFFSET 10 -> 20 must refuse with field offset, got %s/%q", k, place)
		}

		// Table-qualified quoted columns (e.g. `t`.`status` = 1 -> 2) must
		// still extract the column name and refuse, never falling into unnamed.
		recQual := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM orders WHERE `t`.`status` = 1"))
		liveQual := buildCQLFrame(0x04, 1, 0x07, buildCQLQueryBody("SELECT id FROM orders WHERE `t`.`status` = 2"))
		if k, _, place := generic.JudgeGenericPairForTest(ctx, recQual, liveQual, opts); k != "different" || place != "status" {
			t.Fatalf("qualified quoted `t`.`status` = 1 -> 2 must refuse with field status, got %s/%q", k, place)
		}
	})

	t.Run("G2_beanstalkd_put_byte_count_unclear", func(t *testing.T) {
		recPut := []byte("put 1024 0 60 187\r\n{\"job\":\"sync\",\"at\":\"2026-12-24T10:00:00.120Z\"}\r\n")
		livePut := []byte("put 1024 0 60 186\r\n{\"job\":\"sync\",\"at\":\"2026-12-25T10:00:00.12Z\"}\r\n")
		k, reason, place := generic.JudgeGenericPairForTest(ctx, recPut, livePut, opts)
		if k == "different" {
			t.Fatalf("beanstalkd put 187 -> 186 must serve as unclear, got refused (%s/%s/%s)", k, reason, place)
		}

		// Known value (IsKnownValue on rTok, IsKnownRecordedValue on lTok, or
		// SeenClear on lTok) must STILL refuse.
		knownValOpts := opts
		knownValOpts.IsKnownValue = func(v string) bool { return v == "187" }
		if kk, _, _ := generic.JudgeGenericPairForTest(ctx, recPut, livePut, knownValOpts); kk != "different" {
			t.Fatalf("IsKnownValue positional number 187 -> 186 must still refuse, got %s", kk)
		}
		knownRecLiveOpts := opts
		knownRecLiveOpts.IsKnownRecordedValue = func(v string) bool { return v == "186" }
		if kk, _, _ := generic.JudgeGenericPairForTest(ctx, recPut, livePut, knownRecLiveOpts); kk != "different" {
			t.Fatalf("IsKnownRecordedValue on live 186 must still refuse, got %s", kk)
		}

		// >=6-digit rTok present ONLY in IsKnownRecordedValue (because rTok is
		// in the recorded outgoing request itself) must still serve as unclear.
		recBig := []byte("put 1024 0 60 100187\r\n{\"job\":\"sync\",\"at\":\"2026-12-24T10:00:00.120Z\"}\r\n")
		liveBig := []byte("put 1024 0 60 100186\r\n{\"job\":\"sync\",\"at\":\"2026-12-25T10:00:00.12Z\"}\r\n")
		recSelfOnlyOpts := opts
		recSelfOnlyOpts.IsKnownRecordedValue = func(v string) bool { return v == "100187" }
		if kk, rr, pp := generic.JudgeGenericPairForTest(ctx, recBig, liveBig, recSelfOnlyOpts); kk == "different" {
			t.Fatalf("rTok-only IsKnownRecordedValue(100187) must NOT refuse 100187 -> 100186, got %s/%s/%s", kk, rr, pp)
		}

		// Positional epoch timestamp must remain AppMade (not downgraded to Unclear).
		recEpoch := fmt.Sprintf("ZADD scores %d item\r\n", opts.RecordedAt.Unix())
		liveEpoch := fmt.Sprintf("ZADD scores %d item\r\n", opts.Now.Unix())
		if ke, _, _ := generic.JudgeGenericPairForTest(ctx, []byte(recEpoch), []byte(liveEpoch), opts); ke != "app_made" {
			t.Fatalf("positional epoch timestamp must stay app_made, got %q", ke)
		}
	})

	t.Run("ContentLength_header_change_unclear", func(t *testing.T) {
		recSIP := []byte("INVITE sip:bob@example.com SIP/2.0\r\nContent-Length: 187\r\n\r\n")
		liveSIP := []byte("INVITE sip:bob@example.com SIP/2.0\r\nContent-Length: 186\r\n\r\n")
		k, reason, place := generic.JudgeGenericPairForTest(ctx, recSIP, liveSIP, opts)
		if k == "different" {
			t.Fatalf("SIP Content-Length 187 -> 186 must serve as unclear, got refused (%s/%s/%s)", k, reason, place)
		}
	})

	t.Run("FastPath_reusable_bg_repeats_3x_without_stealing_own_lookalike", func(t *testing.T) {
		yesterday := now.Add(-24 * time.Hour)
		bgReq := `{"op":"lookup","key":"session-11111111-1111-4111-8111-111111111111"}`
		ownLookalikeReq := `{"op":"lookup","key":"session-22222222-2222-4222-8222-222222222222"}`
		mBg := mkGenericTextMock("bg-reusable", bgReq, "BG-ANS", models.LifetimeSession, false, yesterday)
		mOwn := mkGenericTextMock("own-lookalike", ownLookalikeReq, "OWN-LOOKALIKE", models.LifetimePerTest, true, yesterday.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{mBg.DeepCopy(), mOwn.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBg}, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mBg.Name}, nil)
		mm.ServeExactTest("T-bg-repeat-fast", []*models.Mock{mOwn})

		// Three exact calls to bgReq must all return BG-ANS (never falling
		// through to Door (d) to steal mOwn's OWN-LOOKALIKE).
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bgReq)}, mm)
			got := string(decodeMockRespBytes(t, resp))
			if err != nil || !ok || got != "BG-ANS" {
				t.Fatalf("call %d to exact bgReq: ok=%v got=%q want=BG-ANS err=%v", i, ok, got, err)
			}
		}
		// mOwn must still be unconsumed and serve its own exact call.
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(ownLookalikeReq)}, mm)
		got := string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || got != "OWN-LOOKALIKE" {
			t.Fatalf("own lookalike call after 3x bg repeats: ok=%v got=%q want=OWN-LOOKALIKE err=%v", ok, got, err)
		}
	})
}

func makeVariedProsePayload(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "Sentence %04d describes order fulfillment warehouse aisle %d bin %d sku-%04d notes. ", i, i%37, i%91, i*13+7)
	}
	s := b.String()
	if len(s) > n {
		s = s[:n]
	}
	return s
}

func TestGenericStrict_FewerUnclearLeavesAndEndDifferingLongText(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	t.Run("TwoUnclearFits_CompleteIndex_FewerUnclearLeavesWinsThenRecordedOrder", func(t *testing.T) {
		prose5KB := makeVariedProsePayload(5 * 1024)
		// Under a complete index, both a positional plain number (when the live
		// number was never recorded) and a Content-Length numeric diff are
		// verdictUnclear. Recording 0 differs in 2 unclear leaves (100187->100188
		// and Content-Length 42->43); Recording 1 differs in only 1 unclear leaf
		// (100189->100188; Content-Length 43 matches exactly) -> Recording 1 MUST
		// win even though Recording 0 is earlier in recorded order.
		rec0 := fmt.Sprintf("PUT 100187\r\nContent-Length: 42\r\n\r\n%s", prose5KB)
		rec1 := fmt.Sprintf("PUT 100189\r\nContent-Length: 43\r\n\r\n%s", prose5KB)
		live1 := fmt.Sprintf("PUT 100188\r\nContent-Length: 43\r\n\r\n%s", prose5KB)
		liveTie := fmt.Sprintf("PUT 100195\r\nContent-Length: 44\r\n\r\n%s", prose5KB)

		m0 := mkGenericTextMock("unc-0", rec0, "ANS-0", models.LifetimePerTest, true, yesterday)
		m1 := mkGenericTextMock("unc-1", rec1, "ANS-1", models.LifetimePerTest, true, yesterday.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{m0.DeepCopy(), m1.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m0, m1}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T-fewer-unclear", []*models.Mock{m0, m1})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live1)}, mm)
		got := string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || got != "ANS-1" {
			t.Fatalf("fewer unclear leaves (1 vs 2): ok=%v got=%q want=ANS-1 err=%v", ok, got, err)
		}

		// Tied unclear count (both 2 unclear leaves): recorded order wins (m0).
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		m0b := mkGenericTextMock("unc-tie-0", rec0, "ANS-0", models.LifetimePerTest, true, yesterday)
		m1b := mkGenericTextMock("unc-tie-1", rec1, "ANS-1", models.LifetimePerTest, true, yesterday.Add(time.Second))
		all2 := []*models.Mock{m0b.DeepCopy(), m1b.DeepCopy()}
		mm2.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all2 {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm2.SetMocksWithWindow([]*models.Mock{m0b, m1b}, nil, models.BaseTime, now.Add(time.Hour))
		mm2.ServeExactTest("T-tie-unclear", []*models.Mock{m0b, m1b})

		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveTie)}, mm2)
		got = string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || got != "ANS-0" {
			t.Fatalf("tied unclear leaves (2 vs 2) must preserve recorded order: ok=%v got=%q want=ANS-0 err=%v", ok, got, err)
		}
	})

	t.Run("AllMasked_IndexIncomplete_Over32_DoesNotStopEarlyOnMoreUnclear", func(t *testing.T) {
		prose5KB := makeVariedProsePayload(5 * 1024)
		const n = 40
		mocks := make([]*models.Mock, n)
		targetTrace := "bbbb9999-9999-4999-8999-000000000035"
		for i := 0; i < n; i++ {
			recReqID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
			recTraceID := fmt.Sprintf("aaaa1111-1111-4111-8111-%012d", i+1)
			if i == 35 {
				recTraceID = targetTrace
			}
			body := fmt.Sprintf(`{"req_id":"%s","trace_id":"%s","text":"%s"}`, recReqID, recTraceID, prose5KB)
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("mask-unc-%02d", i),
				Kind: models.GENERIC,
				TestModeInfo: models.TestModeInfo{
					IsFiltered: true,
				},
				Noise: []string{`^\[REDACTED\]$`},
				Spec: models.MockSpec{
					ReqTimestampMock: yesterday.Add(time.Duration(i) * time.Second),
					GenericRequests: []models.Payload{
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "[REDACTED]"}}},
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(body))}}},
					},
					GenericResponses: []models.Payload{
						{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ANS-%02d", i)}}},
					},
				},
			}
		}
		// Omit SetRecordedAll so baseOpts.IndexIncomplete == true.
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T-mask-inc-35", mocks)

		liveBody := fmt.Sprintf(`{"req_id":"99999999-9999-4999-8999-000000000099","trace_id":"%s","text":"%s"}`, targetTrace, prose5KB)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("Bearer_live_tok"), []byte(liveBody)}, mm)
		got := string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || got != "ANS-35" {
			t.Fatalf("allMasked+IndexIncomplete >32 must NOT early-break on mock 0 (2 unclear) over mock 35 (1 unclear): ok=%v got=%q want=ANS-35 err=%v", ok, got, err)
		}
	})

	t.Run("EndDifferingLongText_1KB_5KB_10x10_And_200RightLast", func(t *testing.T) {
		runBatch := func(label string, payloadLen int, asBase64 bool) {
			prefix := makeVariedProsePayload(payloadLen - 16)
			right := 0
			total := 0
			for batch := 0; batch < 10; batch++ {
				mocks := make([]*models.Mock, 10)
				liveReqs := make([][]byte, 10)
				wantAns := make([]string, 10)
				for i := 0; i < 10; i++ {
					recID := fmt.Sprintf("11111111-1111-4111-8111-%012d", batch*100+i+1)
					liveID := fmt.Sprintf("22222222-2222-4222-8222-%012d", batch*100+i+1)
					txt := fmt.Sprintf("%s-TAIL-ITEM-%04d", prefix, i)
					recReq := fmt.Sprintf(`{"id":"%s","text":"%s"}`, recID, txt)
					liveReq := fmt.Sprintf(`{"id":"%s","text":"%s"}`, liveID, txt)
					ans := fmt.Sprintf("ANS-%02d-%02d", batch, i)
					if asBase64 {
						mocks[i] = &models.Mock{
							Name: fmt.Sprintf("lt-%s-%d-%d", label, batch, i),
							Kind: models.GENERIC,
							TestModeInfo: models.TestModeInfo{
								IsFiltered: true,
							},
							Spec: models.MockSpec{
								ReqTimestampMock: yesterday.Add(time.Duration(i) * time.Second),
								GenericRequests: []models.Payload{{
									Origin:  models.FromClient,
									Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(recReq))}},
								}},
								GenericResponses: []models.Payload{{
									Origin:  models.FromServer,
									Message: []models.OutputBinary{{Type: models.String, Data: ans}},
								}},
							},
						}
					} else {
						mocks[i] = mkGenericTextMock(fmt.Sprintf("lt-%s-%d-%d", label, batch, i), recReq, ans, models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Second))
					}
					liveReqs[i] = []byte(liveReq)
					wantAns[i] = ans
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				all := make([]*models.Mock, len(mocks))
				for i, m := range mocks {
					all[i] = m.DeepCopy()
				}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range all {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, now.Add(time.Hour))
				mm.ServeExactTest(fmt.Sprintf("T-%s-%d", label, batch), mocks)
				order := []int{9, 7, 5, 3, 1, 8, 6, 4, 2, 0}
				for _, idx := range order {
					total++
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveReqs[idx]}, mm)
					if err == nil && ok && string(decodeMockRespBytes(t, resp)) == wantAns[idx] {
						right++
					}
				}
				mm.Close()
			}
			if right != total {
				t.Fatalf("%s: got %d/%d right, want %d/%d", label, right, total, total, total)
			}
			t.Logf("%s: %d/%d RIGHT", label, right, total)
		}
		runBatch("1KB_JSON_STR", 1024, false)
		runBatch("5KB_JSON_STR", 5*1024, false)
		runBatch("1KB_JSON_B64", 1024, true)
		runBatch("5KB_JSON_B64", 5*1024, true)

		// 200 recordings, 5 KB end-differing prose, right one LAST (index 199).
		const n = 200
		prefix := makeVariedProsePayload(5*1024 - 16)
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			recID := fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
			txt := fmt.Sprintf("%s-TAIL-ITEM-%04d", prefix, i)
			mocks[i] = mkGenericTextMock(fmt.Sprintf("lt200-%03d", i), fmt.Sprintf(`{"id":"%s","text":"%s"}`, recID, txt), fmt.Sprintf("ANS200-%03d", i), models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Second))
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := make([]*models.Mock, n)
		for i, m := range mocks {
			all[i] = m.DeepCopy()
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T-200-last", mocks)
		liveLast := []byte(fmt.Sprintf(`{"id":"44444444-4444-4444-8444-000000000199","text":"%s-TAIL-ITEM-%04d"}`, prefix, 199))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLast}, mm)
		got := string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || got != "ANS200-199" {
			t.Fatalf("200-recording right-one-last 5KB text: ok=%v got=%q want=ANS200-199 err=%v", ok, got, err)
		}
		t.Logf("5KB_200_RIGHT_LAST: PASS got=%q", got)
	})

	t.Run("R27_OversizedText_PartialSwapRollback_And_BinaryEpochNarrowGuard", func(t *testing.T) {
		// 1. Oversized (>2 MiB) text mock carries unclearCount >= 1 (here 2:
		//    100189->100188 + size_limit_exceeded) so even when FIRST in recorded
		//    order it does NOT beat a normal 1-unclear-leaf mock.
		big := strings.Repeat("a", 2*1024*1024+64)
		mOver := mkGenericTextMock("over-2m", "PUT 100189\r\nContent-Length: 43\r\n\r\n"+big, "OVER-ANS", models.LifetimePerTest, true, yesterday)
		mNorm := mkGenericTextMock("norm-1unc", "PUT 100187\r\nContent-Length: 43\r\n\r\n"+big[:256], "NORM-ANS", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mmOv := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmOv.Close()
		allOv := []*models.Mock{mOver.DeepCopy(), mNorm.DeepCopy()}
		mmOv.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allOv {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmOv.SetMocksWithWindow([]*models.Mock{mOver, mNorm}, nil, models.BaseTime, now.Add(time.Hour))
		mmOv.ServeExactTest("T-r27-oversized-text", []*models.Mock{mOver, mNorm})
		liveNorm := []byte("PUT 100188\r\nContent-Length: 43\r\n\r\n" + big[:256])
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveNorm}, mmOv)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "NORM-ANS" {
			t.Fatalf("normal 1-unclear mock must beat earlier >2MiB text mock: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 2. >64-item JSON array partial swap where refused positional elements
		//    touch an unclear sibling key must roll back elemProbe so the clean
		//    swapped app-made match beats an earlier unclear mock!
		buildArr := func(swapLastTwo bool, uuidPrefix string, tailItem int) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < 66; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				idx := i
				if swapLastTwo && i == 64 {
					idx = 65
				} else if swapLastTwo && i == 65 {
					idx = 64
				}
				fmt.Fprintf(&b, `{"id":"%s-%012d","k":"item-%02d"}`, uuidPrefix, idx+1, idx)
			}
			fmt.Fprintf(&b, `],"seq":%d}`, tailItem)
			return b.String()
		}
		// Mock 0: exact order, seq differs (refused if known) or under IndexIncomplete has 2 unclear;
		// Mock 1: last two items swapped, clean app-made UUIDs -> MUST win!
		recArr0 := buildArr(false, "11111111-1111-4111-8111", 1001)
		recArr1 := buildArr(true, "22222222-2222-4222-8222", 1001)
		liveArr := buildArr(false, "99999999-9999-4999-8999", 1001)
		mArr0 := mkGenericTextMock("arr-0", recArr0, "ARR-0", models.LifetimePerTest, true, yesterday)
		mArr1 := mkGenericTextMock("arr-1", recArr1, "ARR-1", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mmArr := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmArr.Close()
		allArr := []*models.Mock{mArr0.DeepCopy(), mArr1.DeepCopy()}
		mmArr.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allArr {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmArr.SetMocksWithWindow([]*models.Mock{mArr1}, nil, models.BaseTime, now.Add(time.Hour))
		mmArr.ServeExactTest("T-r27-arr66-swap", []*models.Mock{mArr1})
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveArr)}, mmArr)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ARR-1" {
			t.Fatalf(">64-item JSON array partial swap must serve cleanly: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 3. >32 single-run binary mocks with 8-byte binary epoch prefix: an
		//    APP-MADE fit outside the exact-run narrow bucket (epoch prefix +
		//    UUID inside text run) MUST beat an UNCLEAR fit inside the bucket!
		const nBin = 36
		binMocks := make([]*models.Mock, nBin)
		recEpoch := make([]byte, 8)
		binary.BigEndian.PutUint64(recEpoch, uint64(yesterday.UnixMilli()))
		liveEpoch := make([]byte, 8)
		binary.BigEndian.PutUint64(liveEpoch, uint64(now.UnixMilli()))
		badPrefix := []byte{0xff, 0xfe, 0x00, 0x01, 0xaa, 0xbb, 0xcc, 0xdd, 0x00}
		liveRun := fmt.Sprintf(`{"ts":"%s","op":"sync-order"}`, now.Format(time.RFC3339))
		for i := 0; i < nBin; i++ {
			var raw []byte
			switch i {
			case 0:
				// Exact same text run as live, non-epoch binary prefix -> UNCLEAR.
				raw = append(append([]byte(nil), badPrefix...), []byte(liveRun)...)
			case 35:
				// Valid 8-byte binary epoch prefix + 0x00 delimiter + text run with
				// recorded timestamp -> APP-MADE (must beat earlier UNCLEAR mock 0).
				recRun := fmt.Sprintf(`{"ts":"%s","op":"sync-order"}`, yesterday.Format(time.RFC3339))
				raw = append(append(append([]byte(nil), recEpoch...), 0x00), []byte(recRun)...)
			default:
				otherRun := fmt.Sprintf(`{"ts":"%s","op":"other-%03d"}`, yesterday.Format(time.RFC3339), i)
				raw = append(append(append([]byte(nil), recEpoch...), 0x00), []byte(otherRun)...)
			}
			binMocks[i] = &models.Mock{
				Name: fmt.Sprintf("bin-epoch-%02d", i),
				Kind: models.GENERIC,
				TestModeInfo: models.TestModeInfo{
					IsFiltered: true,
				},
				Spec: models.MockSpec{
					ReqTimestampMock: yesterday.Add(time.Duration(i) * time.Second),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(raw)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("BIN-%02d", i)}},
					}},
				},
			}
		}
		mmBin := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmBin.Close()
		allBin := make([]*models.Mock, nBin)
		for i, m := range binMocks {
			allBin[i] = m.DeepCopy()
		}
		mmBin.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allBin {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmBin.SetMocksWithWindow(binMocks, nil, models.BaseTime, now.Add(time.Hour))
		mmBin.ServeExactTest("T-r27-bin-epoch-narrow", binMocks)
		liveBin := append(append(append([]byte(nil), liveEpoch...), 0x00), []byte(liveRun)...)
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBin}, mmBin)
		gotBin := string(decodeMockRespBytes(t, resp))
		if err != nil || !ok || gotBin != "BIN-35" {
			t.Fatalf("single-run binary with 8-byte epoch prefix MUST prefer APP-MADE BIN-35 over UNCLEAR BIN-00 in narrowSlice: ok=%v got=%q err=%v", ok, gotBin, err)
		}
	})
}

func TestGenericStrict_LongJSONListLinearScaling(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	buildBatch := func(nRows int, uuidPrefix string) string {
		var b strings.Builder
		b.Grow(nRows * 96)
		b.WriteString(`{"rows":[`)
		for i := 0; i < nRows; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":"%s-%012d","type":"order.created","sku":"SKU-%05d","qty":2}`, uuidPrefix, i+1, i)
		}
		b.WriteString(`]}`)
		return b.String()
	}

	measure := func(nRows int) time.Duration {
		recBody := buildBatch(nRows, "11111111-1111-4111-8111")
		liveBody := []byte(buildBatch(nRows, "99999999-9999-4999-8999"))
		m := mkGenericTextMock(fmt.Sprintf("long-list-%d", nRows), recBody, fmt.Sprintf("OK-%d", nRows), models.LifetimePerTest, true, yesterday)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{m.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, x := range all {
				cp := x.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest(fmt.Sprintf("T-long-list-%d", nRows), []*models.Mock{m})

		start := time.Now()
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBody}, mm)
		dur := time.Since(start)
		want := fmt.Sprintf("OK-%d", nRows)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != want {
			t.Fatalf("long JSON list (%d rows): ok=%v got=%q want=%q err=%v", nRows, ok, string(decodeMockRespBytes(t, resp)), want, err)
		}
		return dur
	}

	// Warm up once, then compare 1,500 vs 3,000 rows (median of 3 runs each).
	_ = measure(200)
	median3 := func(nRows int) time.Duration {
		d := [3]time.Duration{measure(nRows), measure(nRows), measure(nRows)}
		if d[0] > d[1] {
			d[0], d[1] = d[1], d[0]
		}
		if d[1] > d[2] {
			d[1], d[2] = d[2], d[1]
		}
		if d[0] > d[1] {
			d[0], d[1] = d[1], d[0]
		}
		return d[1]
	}
	d1500 := median3(1500)
	d3000 := median3(3000)
	ratio := float64(d3000) / float64(max(d1500, time.Microsecond))
	t.Logf("LONG_JSON_LIST_SCALING: 1500_rows=%v 3000_rows=%v ratio=%.2fx", d1500, d3000, ratio)
	if ratio > 3.2 {
		t.Fatalf("long JSON list scaling looks quadratic: 1500=%v 3000=%v ratio=%.2fx (want linear ~2x, <=3.2x)", d1500, d3000, ratio)
	}
}

func TestGenericStrict_WalkB1B2TextWeekdayMonthAMPMTimezone(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	runPair := func(name, recReq, liveReq string, wantServe bool, rAt, lNow time.Time) {
		t.Helper()
		m := mkGenericTextMock("wb-"+name, recReq, "OK-"+name, models.LifetimePerTest, true, rAt)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{m.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, x := range all {
				cp := x.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T-wb-"+name, []*models.Mock{m})
		_ = lNow
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveReq)}, mm)
		if wantServe {
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OK-"+name {
				t.Fatalf("%s: want SERVE OK-%s, got ok=%v got=%q err=%v", name, name, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		} else {
			if ok {
				t.Fatalf("%s: want REFUSE, got SERVE %q", name, string(decodeMockRespBytes(t, resp)))
			}
		}
	}

	// B1: Weekday and month at start of plain text line (e.g. Spring/syslog AMQP body).
	recWD := yesterday.Format("Mon Jan 02 15:04:05") + " UTC " + fmt.Sprintf("%d order 17 shipped", yesterday.Year())
	liveWD := now.Format("Mon Jan 02 15:04:05") + " UTC " + fmt.Sprintf("%d order 17 shipped", now.Year())
	runPair("B1_weekday_first_word", recWD, liveWD, true, yesterday, now)

	lastMonth := now.AddDate(0, -1, 0)
	recMo := lastMonth.Format("Jan 02 15:04:05") + " order 17 shipped"
	liveMo := now.Format("Jan 02 15:04:05") + " order 17 shipped"
	runPair("B1_month_first_word", recMo, liveMo, true, lastMonth, now)
	// Also test Dec->Jan across a year boundary with explicit live clock in Jan.
	decRec := mkGenericTextMock("wb-dec-jan", "Dec 24 10:00:00 order 17 shipped", "OK-dec-jan", models.LifetimePerTest, true, recAt)
	janNow := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	if idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, []*models.Mock{decRec}, [][]byte{[]byte("Jan 02 10:00:00 order 17 shipped")}, dynamicval.Options{Now: janNow}); idx != 0 {
		t.Fatalf("B1_month_first_word_Dec_to_Jan: want idx=0, got %d", idx)
	}
	_ = liveNow

	// B2: AM->PM and IST->UTC timezone after time-of-day inside text line.
	runPair("B2_ampm_after_time",
		"Order 17 placed at 12/24/2026 10:00:00 AM",
		"Order 17 placed at 12/25/2026 3:10:22 PM",
		true, yesterday, now)
	runPair("B2_tz_ist_to_utc",
		"hello "+yesterday.Format("Mon Jan 02 15:04:05")+" IST "+fmt.Sprintf("%d", yesterday.Year()),
		"hello "+now.Format("Mon Jan 02 15:04:05")+" UTC "+fmt.Sprintf("%d", now.Year()),
		true, yesterday, now)
	runPair("B2_ampm_then_tz",
		"Order 17 placed at 12/24/2026 10:00:00 AM IST",
		"Order 17 placed at 12/25/2026 3:10:22 PM UTC",
		true, yesterday, now)

	// Negative guards: distinct commands & business words MUST stay refused.
	runPair("Neg_GET_vs_SET", "GET /users/17", "SET /users/17", false, yesterday, now)
	runPair("Neg_paid_vs_void", "order 17 paid", "order 17 void", false, yesterday, now)
}

func TestGenericStrict_DateOrderDecision1225(t *testing.T) {
	ctx := context.Background()

	// Helper running generic.FindDynamicValMatchOutcomeForTest / FuzzyMatch with
	// an explicit replay clock via dynamicval.Options{Now: liveClock}.
	// We test both 08:00 UTC and 12:00 UTC clocks across nights2 and nights7
	// (+1d and +3d), read and write, bare dates and with new UUIDs, fixed
	// business date, same-day 100 days, and inbound-known date.
	for _, replayHour := range []int{8, 12} {
		for _, shiftDays := range []int{1, 3} {
			for _, nNights := range []int{2, 7} {
				name := fmt.Sprintf("nights%d_shift%dd_clock%02dUTC", nNights, shiftDays, replayHour)
				t.Run(name, func(t *testing.T) {
					recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
					liveClock := time.Date(2026, 12, 24+shiftDays, replayHour, 0, 0, 0, time.UTC)

					// Record N nights: day+1..day+N with distinct UUIDs (writes).
					mocks := make([]*models.Mock, nNights)
					for k := 1; k <= nNights; k++ {
						d := recBase.AddDate(0, 0, k).Format("2006-01-02")
						req := fmt.Sprintf(`{"op":"book_night","id":"11111111-1111-4111-8111-%012d","checkin":"%s"}`, k, d)
						mocks[k-1] = mkGenericTextMock(fmt.Sprintf("night-%d", k), req, fmt.Sprintf("NIGHT-%d", k), models.LifetimePerTest, true, recBase.Add(time.Duration(k)*time.Second))
					}
					// Replay asks for night 1..N shifted by +shiftDays in recorded order
					// (consuming each matched recording as real replay does). Each night k
					// MUST get NIGHT-k (earliest unserved fit under Version 3), NEVER the
					// later raw-equal wrong night!
					for k := 1; k <= nNights; k++ {
						liveDate := liveClock.AddDate(0, 0, k).Format("2006-01-02")
						liveReq := []byte(fmt.Sprintf(`{"op":"book_night","id":"99999999-9999-4999-8999-%012d","checkin":"%s"}`, k, liveDate))
						opts := dynamicval.Options{Now: liveClock}
						rem := mocks[k-1:]
						idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, rem, [][]byte{liveReq}, opts)
						if idx != 0 {
							t.Fatalf("%s night %d (liveDate=%s): got rem idx=%d (%s), want rem idx=0 (NIGHT-%d)",
								name, k, liveDate, idx, func() string {
									if idx >= 0 && idx < len(rem) {
										return rem[idx].Name
									}
									return "NONE"
								}(), k)
						}
					}

					// Bare-date (no UUID) read/write: Pass 1 literal exact must NOT steal
					// from earliest unserved same-clock-distance when clock moved.
					bareMocks := make([]*models.Mock, nNights)
					for k := 1; k <= nNights; k++ {
						d := recBase.AddDate(0, 0, k).Format("2006-01-02")
						req := fmt.Sprintf(`{"op":"rate_lookup","checkin":"%s"}`, d)
						bareMocks[k-1] = mkGenericTextMock(fmt.Sprintf("bare-%d", k), req, fmt.Sprintf("BARE-%d", k), models.LifetimePerTest, true, recBase.Add(time.Duration(k)*time.Second))
					}
					for k := 1; k <= nNights; k++ {
						liveDate := liveClock.AddDate(0, 0, k).Format("2006-01-02")
						liveReq := []byte(fmt.Sprintf(`{"op":"rate_lookup","checkin":"%s"}`, liveDate))
						opts := dynamicval.Options{Now: liveClock}
						rem := bareMocks[k-1:]
						idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, rem, [][]byte{liveReq}, opts)
						if idx != 0 {
							t.Fatalf("%s bare night %d (liveDate=%s): got rem idx=%d, want 0", name, k, liveDate, idx)
						}
					}
				})
			}
		}
	}

	t.Run("FixedBusinessDate_Replay1DayLater_EqualWins", func(t *testing.T) {
		recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		liveClock := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
		m0 := mkGenericTextMock("biz-0", `{"op":"tax","id":"11111111-1111-4111-8111-000000000001","effective":"2020-01-15"}`, "BIZ-0", models.LifetimePerTest, true, recBase)
		m1 := mkGenericTextMock("biz-1", `{"op":"tax","id":"11111111-1111-4111-8111-000000000002","effective":"2020-06-01"}`, "BIZ-1", models.LifetimePerTest, true, recBase.Add(time.Second))
		live := []byte(`{"op":"tax","id":"99999999-9999-4999-8999-000000000001","effective":"2020-01-15"}`)
		idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, []*models.Mock{m1, m0}, [][]byte{live}, dynamicval.Options{Now: liveClock})
		if idx != 1 {
			t.Fatalf("fixed business date must pick equal m0 (idx 1), got idx=%d", idx)
		}
	})

	t.Run("SameDay_100DifferentDays_EqualWins", func(t *testing.T) {
		recBase := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
		liveClock := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		mocks := make([]*models.Mock, 100)
		for i := 0; i < 100; i++ {
			d := recBase.AddDate(0, 0, i+1).Format("2006-01-02")
			mocks[i] = mkGenericTextMock(fmt.Sprintf("d-%03d", i), fmt.Sprintf(`{"op":"cal","id":"11111111-1111-4111-8111-%012d","day":"%s"}`, i+1, d), fmt.Sprintf("D-%03d", i), models.LifetimePerTest, true, recBase.Add(time.Duration(i)*time.Second))
		}
		targetDay := recBase.AddDate(0, 0, 74).Format("2006-01-02")
		live := []byte(fmt.Sprintf(`{"op":"cal","id":"99999999-9999-4999-8999-000000000074","day":"%s"}`, targetDay))
		idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, mocks, [][]byte{live}, dynamicval.Options{Now: liveClock})
		if idx != 73 {
			t.Fatalf("same-day 100 days must pick equal idx=73, got idx=%d", idx)
		}
	})

	t.Run("DateFromInboundRequest_Replay1DayLater_EqualWins", func(t *testing.T) {
		recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		liveClock := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
		m0 := mkGenericTextMock("inb-0", `{"op":"book","id":"11111111-1111-4111-8111-000000000001","checkin":"2026-12-25"}`, "INB-0", models.LifetimePerTest, true, recBase)
		m1 := mkGenericTextMock("inb-1", `{"op":"book","id":"11111111-1111-4111-8111-000000000002","checkin":"2026-12-26"}`, "INB-1", models.LifetimePerTest, true, recBase.Add(time.Second))
		// Live asks for 2026-12-26, which came from THIS test's own inbound request!
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("2026-12-26")
		ks.Freeze()
		opts := dynamicval.Options{
			Now:                  liveClock,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		live := []byte(`{"op":"book","id":"99999999-9999-4999-8999-000000000002","checkin":"2026-12-26"}`)
		idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, []*models.Mock{m0, m1}, [][]byte{live}, opts)
		if idx != 1 {
			t.Fatalf("inbound-known date 2026-12-26 must pick equal m1 (idx=1), got idx=%d", idx)
		}
	})

	t.Run("MovingSevenNights_EndToEnd_InTest_Pass1BareDateAndUUID", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.AddDate(0, 0, -1)
		// 7 bare-date (no UUID) calls recorded yesterday: Pass 1 literal exact
		// MUST defer on clock shift so live day+1..day+7 match nights 1..7.
		mocks := make([]*models.Mock, 7)
		for k := 1; k <= 7; k++ {
			d := yesterday.AddDate(0, 0, k).Format("2006-01-02")
			req := fmt.Sprintf(`{"op":"rate_lookup","checkin":"%s"}`, d)
			mocks[k-1] = mkGenericTextMock(fmt.Sprintf("e2e-bare-%d", k), req, fmt.Sprintf("E2E-BARE-%d", k), models.LifetimePerTest, true, yesterday.Add(time.Duration(k)*time.Second))
		}
		mm := setupExactGenericMM(t, mocks)
		for k := 1; k <= 7; k++ {
			liveDate := now.AddDate(0, 0, k).Format("2006-01-02")
			live := []byte(fmt.Sprintf(`{"op":"rate_lookup","checkin":"%s"}`, liveDate))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			if err != nil || !ok {
				t.Fatalf("in-test bare night %d (liveDate=%s): ok=%v err=%v", k, liveDate, ok, err)
			}
			got := string(decodeMockRespBytes(t, resp))
			want := fmt.Sprintf("E2E-BARE-%d", k)
			if got != want {
				t.Fatalf("in-test bare night %d (liveDate=%s): got %q, want %q", k, liveDate, got, want)
			}
		}
	})

	t.Run("OutsideTest_Moving7Nights_NightsFix_And_NightsFixEqRound1", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.AddDate(0, 0, -1)

		setupOutside := func(mocks []*models.Mock) *proxy.MockManager {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			all := make([]*models.Mock, len(mocks))
			for i, m := range mocks {
				all[i] = m.DeepCopy()
			}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, now.Add(time.Hour))
			names := make([]string, 0, len(mocks))
			for _, m := range mocks {
				names = append(names, m.Name)
			}
			// App-start pool view puts MockManager in exact OutsideTestView before the first test.
			mm.ServeExactPool(models.PoolKeyNone, names)
			return mm
		}

		// A. Outside a test: 7 moving nights (+1d, new UUID) -> N1..N7.
		moving := make([]*models.Mock, 7)
		for k := 1; k <= 7; k++ {
			d := yesterday.AddDate(0, 0, k).Format("2006-01-02")
			req := fmt.Sprintf(`GET /rates/%s?req=11111111-1111-4111-8111-%012d`, d, k)
			moving[k-1] = mkGenericTextMock(fmt.Sprintf("out-mov-%d", k), req, fmt.Sprintf("OUT-MOV-%d", k), models.LifetimeSession, false, yesterday.Add(time.Duration(k)*time.Second))
		}
		mmMov := setupOutside(moving)
		for k := 1; k <= 7; k++ {
			liveDate := now.AddDate(0, 0, k).Format("2006-01-02")
			live := []byte(fmt.Sprintf(`GET /rates/%s?req=99999999-9999-4999-8999-%012d`, liveDate, k))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmMov)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != fmt.Sprintf("OUT-MOV-%d", k) {
				t.Fatalf("outside moving night %d: ok=%v got=%q err=%v", k, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}

		// B. Outside a test: nightsfix (7 fixed consecutive dates near today,
		// new UUID each, asked in order, +1d) -> F1..F7 (already-served F1 does
		// not beat unserved equal F2!).
		fixedUUID := make([]*models.Mock, 7)
		for k := 1; k <= 7; k++ {
			d := yesterday.AddDate(0, 0, k).Format("2006-01-02")
			req := fmt.Sprintf(`GET /fixed/%s?req=22222222-2222-4222-8222-%012d`, d, k)
			fixedUUID[k-1] = mkGenericTextMock(fmt.Sprintf("out-fix-%d", k), req, fmt.Sprintf("OUT-FIX-%d", k), models.LifetimeSession, false, yesterday.Add(time.Duration(k)*time.Second))
		}
		mmFix := setupOutside(fixedUUID)
		for k := 1; k <= 7; k++ {
			d := yesterday.AddDate(0, 0, k).Format("2006-01-02")
			live := []byte(fmt.Sprintf(`GET /fixed/%s?req=88888888-8888-4888-8888-%012d`, d, k))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmFix)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != fmt.Sprintf("OUT-FIX-%d", k) {
				t.Fatalf("outside nightsfix k=%d (date=%s): ok=%v got=%q err=%v", k, d, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}

		// C. Outside a test: nightsfixeq round 1 (7 fixed consecutive dates,
		// NO UUID, asked in order, +1d) -> F1..F7 (already-served F1 does not
		// beat unserved equal F2).
		fixedEq := make([]*models.Mock, 7)
		for k := 1; k <= 7; k++ {
			d := yesterday.AddDate(0, 0, k).Format("2006-01-02")
			req := fmt.Sprintf(`GET /fixedeq/%s`, d)
			fixedEq[k-1] = mkGenericTextMock(fmt.Sprintf("out-fixeq-%d", k), req, fmt.Sprintf("OUT-FIXEQ-%d", k), models.LifetimeSession, false, yesterday.Add(time.Duration(k)*time.Second))
		}
		mmFixEq := setupOutside(fixedEq)
		for k := 1; k <= 7; k++ {
			d := yesterday.AddDate(0, 0, k).Format("2006-01-02")
			live := []byte(fmt.Sprintf(`GET /fixedeq/%s`, d))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmFixEq)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != fmt.Sprintf("OUT-FIXEQ-%d", k) {
				t.Fatalf("outside nightsfixeq round1 k=%d (date=%s): ok=%v got=%q err=%v", k, d, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}
	})

	t.Run("R33_BinaryFrameWithDate_NoOpaqueUnclear_And_ColdCacheNeverStealsOwnExact", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.AddDate(0, 0, -1)

		// 1. Equal binary wire frame (non-UTF8 protobuf-like header + ISO date)
		// deferred from Pass 1 on clock shift MUST match cleanly WITHOUT
		// emitting a bogus binary_frame_diff Info notice, and MUST beat a
		// wrong-date binary frame!
		binFixed := append([]byte{0x08, 0x96, 0x01, 0xff, 0xfe, 0x12, 0x15}, []byte("checkin=2020-01-15")...)
		binOther := append([]byte{0x08, 0x96, 0x01, 0xff, 0xfe, 0x12, 0x15}, []byte("checkin=2020-06-01")...)
		mOther := mkGenericBinaryMock("bin-other", binOther, []byte("BIN-OTHER"), models.LifetimePerTest, true, yesterday)
		mFixed := mkGenericBinaryMock("bin-fixed", binFixed, []byte("BIN-FIXED"), models.LifetimePerTest, true, yesterday.Add(time.Second))
		core, logs := observer.New(zapcore.DebugLevel)
		mmBin := setupExactGenericMM(t, []*models.Mock{mOther, mFixed})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{binFixed}, mmBin)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "BIN-FIXED" {
			t.Fatalf("equal binary frame with date: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		for _, entry := range logs.FilterLevelExact(zapcore.InfoLevel).All() {
			if strings.Contains(entry.Message, "unclear") || strings.Contains(entry.Message, "binary_frame_diff") {
				t.Fatalf("equal binary frame with date MUST NOT emit unclear/binary_frame_diff notice: %q", entry.Message)
			}
		}

		// 2. ColdCacheReadPool MUST NEVER steal a test's own literal-exact
		// date recording deferred from Pass 1 on clock shift!
		fixedReq := "GET /fixed/2020-01-15"
		t1Mock := mkGenericTextMock("cc-t1", fixedReq, "T1-STALE", models.LifetimePerTest, true, yesterday)
		t2Mock := mkGenericTextMock("cc-t2", fixedReq, "T2-OWN", models.LifetimePerTest, true, yesterday.Add(5*time.Second))
		mmCC := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmCC.Close()
		all := []*models.Mock{t1Mock.DeepCopy(), t2Mock.DeepCopy()}
		mmCC.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmCC.SetMocksWithWindow([]*models.Mock{t2Mock}, nil, models.BaseTime, now.Add(time.Hour))
		mmCC.ServeExactTest("T2-cold-cache", []*models.Mock{t2Mock})
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fixedReq)}, mmCC)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "T2-OWN" {
			t.Fatalf("ColdCacheReadPool MUST NOT steal T2 own literal-exact date mock: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 3. Equal binary frames with two fixed dates OUTSIDE a test too.
		mmBinOut := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmBinOut.Close()
		outBin1 := mkGenericBinaryMock("out-bin-1", binFixed, []byte("OUT-BIN-1"), models.LifetimeSession, false, yesterday)
		outBin2 := mkGenericBinaryMock("out-bin-2", binOther, []byte("OUT-BIN-2"), models.LifetimeSession, false, yesterday.Add(time.Second))
		allOut := []*models.Mock{outBin1.DeepCopy(), outBin2.DeepCopy()}
		mmBinOut.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allOut {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmBinOut.SetMocksWithWindow(nil, []*models.Mock{outBin1, outBin2}, models.BaseTime, now.Add(time.Hour))
		mmBinOut.ServeExactTest("", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{binFixed}, mmBinOut); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OUT-BIN-1" {
			t.Fatalf("outside binary fixed 1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{binOther}, mmBinOut); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OUT-BIN-2" {
			t.Fatalf("outside binary fixed 2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 4. walk B1: outside a test on a later day, when a scheduled/start-up
		// call has BOTH a date AND a changed count (e.g. orders 17 -> 18) that
		// the strict judge refuses, outside-test MUST fall through to released
		// selection (similarity > 0.4) instead of refusing and closing conn!
		schedRec := fmt.Sprintf(`{"job":"settle","service":"billing-worker","region":"us-east-1","ranAt":"%sT10:00:00Z","orders":17}`, yesterday.Format("2006-01-02"))
		schedLive := fmt.Sprintf(`{"job":"settle","service":"billing-worker","region":"us-east-1","ranAt":"%sT10:00:00Z","orders":18}`, now.Format("2006-01-02"))
		schedMock := mkGenericBinaryMock("out-sched-1", []byte(schedRec), []byte("ACK-SCHED"), models.LifetimeSession, false, yesterday)
		mmSched := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmSched.Close()
		allSched := []*models.Mock{schedMock.DeepCopy()}
		mmSched.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allSched {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmSched.SetMocksWithWindow(nil, []*models.Mock{schedMock}, models.BaseTime, now.Add(time.Hour))
		mmSched.ServeExactTest("", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(schedLive)}, mmSched); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ACK-SCHED" {
			t.Fatalf("walk B1 outside scheduled call with changed count must fall through to released selection: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("Version3_DescendingFixedDates_PageDate_PageToday_And_RepeatedDatedWrite", func(t *testing.T) {
		for _, replayHour := range []int{8, 12} {
			recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			liveClock := time.Date(2026, 12, 25, replayHour, 0, 0, 0, time.UTC)

			// A. Descending fixed dates in colon-prefixed text memcached keys
			// ("get rates:2026-12-20", "-19", "-18", Blocker 2): each call
			// must get its own day (Version 3: equal & same-distance tie,
			// fitting dates do not count as equal leaves, earliest unserved wins).
			descDates := []string{"2026-12-20", "2026-12-19", "2026-12-18"}
			descMocks := make([]*models.Mock, len(descDates))
			for i, d := range descDates {
				descMocks[i] = mkGenericTextMock(fmt.Sprintf("desc-%d", i), "get rates:"+d, fmt.Sprintf("DESC-%s", d), models.LifetimePerTest, true, recBase.Add(time.Duration(i)*time.Second))
			}
			for i, d := range descDates {
				rem := descMocks[i:]
				idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, rem, [][]byte{[]byte("get rates:" + d)}, dynamicval.Options{Now: liveClock})
				if idx != 0 {
					t.Fatalf("clock=%02dUTC descending rates:%s got rem idx=%d, want 0", replayHour, d, idx)
				}
			}

			// B. pagetoday (today, yesterday, 2 days ago moving +1d): each page
			// gets its own recording at 08:00 and 12:00 UTC.
			pageMocks := make([]*models.Mock, 3)
			for i := 0; i < 3; i++ {
				d := recBase.AddDate(0, 0, -i).Format("2006-01-02")
				pageMocks[i] = mkGenericTextMock(fmt.Sprintf("pt-%d", i), fmt.Sprintf(`{"op":"page","day":"%s"}`, d), fmt.Sprintf("PT-%d", i), models.LifetimePerTest, true, recBase.Add(time.Duration(i)*time.Second))
			}
			for i := 0; i < 3; i++ {
				ld := liveClock.AddDate(0, 0, -i).Format("2006-01-02")
				rem := pageMocks[i:]
				idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, rem, [][]byte{[]byte(fmt.Sprintf(`{"op":"page","day":"%s"}`, ld))}, dynamicval.Options{Now: liveClock})
				if idx != 0 {
					t.Fatalf("clock=%02dUTC pagetoday page %d (live=%s) got rem idx=%d, want 0", replayHour, i, ld, idx)
				}
			}
		}

		// C. End-to-end FuzzyMatch: descending fixed dates (memcache text) +
		// repeated dated write (d1, d1, d2) MUST refuse the duplicate d1 write!
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.AddDate(0, 0, -1)
		d3 := yesterday.AddDate(0, 0, -2).Format("2006-01-02")
		d2 := yesterday.AddDate(0, 0, -3).Format("2006-01-02")
		d1 := yesterday.AddDate(0, 0, -4).Format("2006-01-02")
		mmDesc := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("e2e-desc-1", "get rates:"+d3, "R3", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("e2e-desc-2", "get rates:"+d2, "R2", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("e2e-desc-3", "get rates:"+d1, "R1", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		for _, tc := range []struct{ d, want string }{{d3, "R3"}, {d2, "R2"}, {d1, "R1"}} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("get rates:" + tc.d)}, mmDesc)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != tc.want {
				t.Fatalf("e2e descending get rates:%s: ok=%v got=%q want=%q err=%v", tc.d, ok, string(decodeMockRespBytes(t, resp)), tc.want, err)
			}
		}

		// Repeated dated write (w1=yesterday+1, w2=yesterday+2): second identical
		// w1 write MUST refuse cleanly (Door b behavior preserved from ef4af998a8).
		w1 := yesterday.AddDate(0, 0, 1).Format("2006-01-02")
		w2 := yesterday.AddDate(0, 0, 2).Format("2006-01-02")
		mmRepW := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("repw-1", "SET rate:"+w1+" 100", "OK-1", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("repw-2", "SET rate:"+w2+" 100", "OK-2", models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET rate:" + w1 + " 100")}, mmRepW); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OK-1" {
			t.Fatalf("first dated write w1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET rate:" + w1 + " 100")}, mmRepW); err != nil || ok {
			t.Fatalf("repeated dated write w1 MUST refuse (never steal w2 even when SameClockDistance is true): ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET rate:" + w2 + " 100")}, mmRepW); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OK-2" {
			t.Fatalf("third dated write w2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// Cross-second recorded -> same-second replayed full-timestamp writes
		// MUST still both serve cleanly (Door b allows app-minted timestamps).
		tsRec1 := now.Add(-2 * time.Minute)
		tsRec2 := tsRec1.Add(time.Second)
		liveTS := now.Format(time.RFC3339)
		mmCrossSec := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("csec-1", fmt.Sprintf(`{"op":"audit","createdAt":"%s"}`, tsRec1.Format(time.RFC3339)), "AUDIT-1", models.LifetimePerTest, true, tsRec1),
			mkGenericTextMock("csec-2", fmt.Sprintf(`{"op":"audit","createdAt":"%s"}`, tsRec2.Format(time.RFC3339)), "AUDIT-2", models.LifetimePerTest, true, tsRec2),
		})
		liveAudit := []byte(fmt.Sprintf(`{"op":"audit","createdAt":"%s"}`, liveTS))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveAudit}, mmCrossSec); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "AUDIT-1" {
			t.Fatalf("cross-second timestamp write 1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveAudit}, mmCrossSec); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "AUDIT-2" {
			t.Fatalf("cross-second timestamp write 2 (same live second): ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("R34_BinaryBareDate_AMQP_Bolt_MovingNights_And_LargePoolEarlyStop", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		now := recAt.AddDate(0, 0, 1)
		opts := dynamicval.Options{RecordedAt: recAt, Now: now}

		// 1. Binary bare-date moving nights: Recording 0 (2026-12-24, SameClockDistance)
		// MUST beat Recording 1 (2026-12-25, byte-equal) for live 2026-12-25.
		mkBinFrame := func(name, payload, resp string, ts time.Time) *models.Mock {
			raw := append([]byte{0x80, 0x00, 0x00, byte(len(payload)), 0x00, 0x00, 0x00, 0x00}, []byte(payload)...)
			return mkGenericBinaryMock(name, raw, []byte(resp), models.LifetimePerTest, true, ts)
		}
		binMocks := []*models.Mock{
			mkBinFrame("bin-n1", "checkin=2026-12-24", "N1", recAt),
			mkBinFrame("bin-n2", "checkin=2026-12-25", "N2", recAt.Add(time.Second)),
		}
		liveBin1 := append([]byte{0x80, 0x00, 0x00, byte(len("checkin=2026-12-25")), 0x00, 0x00, 0x00, 0x00}, []byte("checkin=2026-12-25")...)
		if got := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, binMocks, [][]byte{liveBin1}, opts); got != 0 {
			t.Fatalf("binary bare-date moving night 1: got idx=%d want 0 (N1)", got)
		}

		// 2. AMQP 0-9-1 moving nights: byte-equal Recording 1 MUST NOT inflate
		// equalLeafCount from exchange/routing-key/content-type text runs.
		amqpN1 := buildAMQPPublishFull(1, "rates", "lookup", "", []byte(`{"op":"rate","day":"2026-12-24"}`))
		amqpN2 := buildAMQPPublishFull(1, "rates", "lookup", "", []byte(`{"op":"rate","day":"2026-12-25"}`))
		amqpLive1 := buildAMQPPublishFull(1, "rates", "lookup", "", []byte(`{"op":"rate","day":"2026-12-25"}`))
		amqpMocks := []*models.Mock{
			mkGenericBinaryMock("amqp-n1", amqpN1, []byte("ACK-N1"), models.LifetimePerTest, true, recAt),
			mkGenericBinaryMock("amqp-n2", amqpN2, []byte("ACK-N2"), models.LifetimePerTest, true, recAt.Add(time.Second)),
		}
		if got := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, amqpMocks, [][]byte{amqpLive1}, opts); got != 0 {
			t.Fatalf("AMQP moving night 1 (byte-equal to N2): got idx=%d want 0 (N1)", got)
		}

		// 3. Bolt PackStream moving nights: byte-equal Recording 1 MUST NOT inflate
		// equalLeafCount from map key text runs.
		boltN1 := buildBoltRunWithParams("MATCH (r:Rate) WHERE r.day = $checkin RETURN r", [][2]string{{"checkin", "2026-12-24"}})
		boltN2 := buildBoltRunWithParams("MATCH (r:Rate) WHERE r.day = $checkin RETURN r", [][2]string{{"checkin", "2026-12-25"}})
		boltMocks := []*models.Mock{
			mkGenericBinaryMock("bolt-n1", boltN1, []byte("BOLT-N1"), models.LifetimePerTest, true, recAt),
			mkGenericBinaryMock("bolt-n2", boltN2, []byte("BOLT-N2"), models.LifetimePerTest, true, recAt.Add(time.Second)),
		}
		if got := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, boltMocks, [][]byte{boltN2}, opts); got != 0 {
			t.Fatalf("Bolt moving night 1 (byte-equal to N2): got idx=%d want 0 (N1)", got)
		}

		// 4. Large (>32) pool with colon-key inbound-known date: early-stop MUST
		// NOT stop at Candidate 0 before reaching Candidate 35 matching inbound date.
		inboundOpts := dynamicval.Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: func(s string) bool { return s == "2026-12-25" },
		}
		largeMocks := make([]*models.Mock, 40)
		for i := 0; i < 40; i++ {
			d := "2026-12-24"
			if i == 35 {
				d = "2026-12-25"
			}
			largeMocks[i] = mkGenericTextMock(fmt.Sprintf("lg-%02d", i), "rates:"+d, fmt.Sprintf("R-%02d", i), models.LifetimePerTest, true, recAt.Add(time.Duration(i)*time.Millisecond))
		}
		if got := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, largeMocks, [][]byte{[]byte("rates:2026-12-25")}, inboundOpts); got != 35 {
			t.Fatalf("large (>32) pool colon-key inbound date: got idx=%d want 35", got)
		}
	})

	t.Run("CC2_EpochRepeatWrite_AMQPTimestamp_SameDatePlusTS_And_STXETXBinaryJSON", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.AddDate(0, 0, -1)

		// 1. Point 15 repeat write with Unix epoch seconds in JSON (:01 and :02
		// recorded, same live second twice -> MUST serve 1, 2).
		ep1 := yesterday.Unix() + 1
		ep2 := yesterday.Unix() + 2
		epLive := now.Unix()
		mmEpoch := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("ep-1", fmt.Sprintf(`{"event":"stock_changed","sku":"A1","ts":%d}`, ep1), "EP-1", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("ep-2", fmt.Sprintf(`{"event":"stock_changed","sku":"A1","ts":%d}`, ep2), "EP-2", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		liveEp := []byte(fmt.Sprintf(`{"event":"stock_changed","sku":"A1","ts":%d}`, epLive))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveEp}, mmEpoch); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "EP-1" {
			t.Fatalf("epoch repeat write 1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveEp}, mmEpoch); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "EP-2" {
			t.Fatalf("epoch repeat write 2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 2. AMQP 0-9-1 publish with timestamp property (bit 1<<6) recorded at
		// :01 and :02, same live second twice -> MUST serve 1, 2.
		buildAMQPWithTS := func(ts uint64) []byte {
			var mp []byte
			mp = binary.BigEndian.AppendUint16(mp, 60)
			mp = binary.BigEndian.AppendUint16(mp, 40)
			mp = binary.BigEndian.AppendUint16(mp, 0)
			mp = append(mp, byte(len("orders")))
			mp = append(mp, "orders"...)
			mp = append(mp, byte(len("stock")))
			mp = append(mp, "stock"...)
			mp = append(mp, 0)
			body := []byte(`{"event":"stock_changed","sku":"A1"}`)
			var hp []byte
			hp = binary.BigEndian.AppendUint16(hp, 60)
			hp = binary.BigEndian.AppendUint16(hp, 0)
			hp = binary.BigEndian.AppendUint64(hp, uint64(len(body)))
			hp = binary.BigEndian.AppendUint16(hp, 1<<6) // timestamp property
			hp = binary.BigEndian.AppendUint64(hp, ts)
			var out []byte
			out = append(out, buildAMQPFrameStrict(1, 1, mp)...)
			out = append(out, buildAMQPFrameStrict(2, 1, hp)...)
			out = append(out, buildAMQPFrameStrict(3, 1, body)...)
			return out
		}
		mmAMQPTs := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqpts-1", buildAMQPWithTS(uint64(ep1)), []byte("ACK-1"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericBinaryMock("amqpts-2", buildAMQPWithTS(uint64(ep2)), []byte("ACK-2"), models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		liveAMQPTs := buildAMQPWithTS(uint64(epLive))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveAMQPTs}, mmAMQPTs); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ACK-1" {
			t.Fatalf("AMQP timestamp repeat write 1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveAMQPTs}, mmAMQPTs); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ACK-2" {
			t.Fatalf("AMQP timestamp repeat write 2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 3. Today's plain date beside a full timestamp, recorded at :01 and :02
		// yesterday, replayed today in same live second -> MUST serve 1, 2.
		yDay := yesterday.Format("2006-01-02")
		nDay := now.Format("2006-01-02")
		mmDateTS := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("dts-1", fmt.Sprintf(`{"day":"%s","ts":"%s"}`, yDay, yesterday.Add(time.Second).Format(time.RFC3339)), "DTS-1", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("dts-2", fmt.Sprintf(`{"day":"%s","ts":"%s"}`, yDay, yesterday.Add(2*time.Second).Format(time.RFC3339)), "DTS-2", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		liveDateTS := []byte(fmt.Sprintf(`{"day":"%s","ts":"%s"}`, nDay, now.Format(time.RFC3339)))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDateTS}, mmDateTS); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "DTS-1" {
			t.Fatalf("same-day+timestamp repeat write 1: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDateTS}, mmDateTS); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "DTS-2" {
			t.Fatalf("same-day+timestamp repeat write 2: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// 4. STX/ETX binary JSON frames (0x02 {json} 0x03) with fixed dates
		// (ascending and descending) on next day, inside and outside a test:
		// MUST serve 1, 2 with ZERO json_unknown_type notices!
		mkSTX := func(day string) []byte {
			b := []byte{0x02, 0xff}
			b = append(b, []byte(fmt.Sprintf(`{"op":"rate","day":"%s"}`, day))...)
			return append(b, 0x03)
		}
		for _, tc := range []struct {
			label string
			d1    string
			d2    string
		}{
			{"ascending", "2026-01-15", "2026-06-01"},
			{"descending", "2026-12-20", "2026-12-19"},
		} {
			f1, f2 := mkSTX(tc.d1), mkSTX(tc.d2)
			core, logs := observer.New(zapcore.InfoLevel)
			obsLog := zap.New(core)
			// Inside a test
			mmIn := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("stx-in-1", f1, []byte("STX-1"), models.LifetimePerTest, true, yesterday),
				mkGenericBinaryMock("stx-in-2", f2, []byte("STX-2"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
			})
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, obsLog, [][]byte{f1}, mmIn); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "STX-1" {
				t.Fatalf("STX/ETX %s inside 1: ok=%v got=%q err=%v", tc.label, ok, string(decodeMockRespBytes(t, resp)), err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, obsLog, [][]byte{f2}, mmIn); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "STX-2" {
				t.Fatalf("STX/ETX %s inside 2: ok=%v got=%q err=%v", tc.label, ok, string(decodeMockRespBytes(t, resp)), err)
			}
			for _, e := range logs.All() {
				if strings.Contains(e.Message, "json_unknown_type") || strings.Contains(fmt.Sprint(e.ContextMap()), "json_unknown_type") {
					t.Fatalf("STX/ETX %s emitted json_unknown_type notice: %v %v", tc.label, e.Message, e.ContextMap())
				}
			}

			// Outside a test
			out1 := mkGenericBinaryMock("stx-out-1", f1, []byte("OUT-STX-1"), models.LifetimeSession, false, yesterday)
			out2 := mkGenericBinaryMock("stx-out-2", f2, []byte("OUT-STX-2"), models.LifetimeSession, false, yesterday.Add(time.Second))
			mmOut := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mmOut.Close()
			allOut := []*models.Mock{out1.DeepCopy(), out2.DeepCopy()}
			mmOut.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range allOut {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mmOut.SetMocksWithWindow(nil, []*models.Mock{out1, out2}, models.BaseTime, now.Add(time.Hour))
			mmOut.ServeExactTest("", nil)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{f1}, mmOut); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OUT-STX-1" {
				t.Fatalf("STX/ETX %s outside 1: ok=%v got=%q err=%v", tc.label, ok, string(decodeMockRespBytes(t, resp)), err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{f2}, mmOut); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "OUT-STX-2" {
				t.Fatalf("STX/ETX %s outside 2: ok=%v got=%q err=%v", tc.label, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}
	})

	t.Run("WalkB1_CassandraV4AndV5_ExecuteDescendingFixedDatesAndMovingNights", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		yesterday := now.AddDate(0, 0, -1)
		prepID := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}

		buildExecWithKey := func(ver byte, stream int16, key string, tsMicros uint64) []byte {
			var b []byte
			b = binary.BigEndian.AppendUint16(b, uint16(len(prepID)))
			b = append(b, prepID...)
			if ver == 0x05 {
				b = binary.BigEndian.AppendUint16(b, 0)
			}
			b = append(b, 0x00, 0x01)
			if ver == 0x05 {
				b = binary.BigEndian.AppendUint32(b, 0x00000021)
			} else {
				b = append(b, 0x21)
			}
			b = binary.BigEndian.AppendUint16(b, 1)
			b = binary.BigEndian.AppendUint32(b, uint32(len(key)))
			b = append(b, key...)
			b = binary.BigEndian.AppendUint64(b, tsMicros)
			frame := buildCQLFrame(ver, stream, 0x0a, b)
			if ver == 0x05 {
				hdr := make([]byte, 6)
				pLen := uint32(len(frame)) | (1 << 17)
				hdr[0] = byte(pLen)
				hdr[1] = byte(pLen >> 8)
				hdr[2] = byte(pLen >> 16)
				seg := append(hdr, frame...)
				return append(seg, 0, 0, 0, 0)
			}
			return frame
		}

		for _, ver := range []byte{0x04, 0x05} {
			verLabel := fmt.Sprintf("v%d", ver)
			// 1. Descending fixed dates ("EUR:2026-12-20", "-19", "-18"), constant
			// stream ID = 1, fresh 8-byte client timestamps, +1 UTC day, inside
			// and outside a test: ALL 3 MUST return their own rows!
			recTS := uint64(yesterday.UnixMicro())
			liveTS := uint64(now.UnixMicro())
			keys := []string{"EUR:2026-12-20", "EUR:2026-12-19", "EUR:2026-12-18"}
			wants := []string{"ROWS-20", "ROWS-19", "ROWS-18"}

			// Inside a test
			inMocks := make([]*models.Mock, 3)
			for i, k := range keys {
				inMocks[i] = mkGenericBinaryMock(
					fmt.Sprintf("cql-%s-in-%d", verLabel, i),
					buildExecWithKey(ver, 1, k, recTS+uint64(i)*1000),
					[]byte(wants[i]),
					models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Second),
				)
			}
			mmIn := setupExactGenericMM(t, inMocks)
			for i, k := range keys {
				live := buildExecWithKey(ver, 1, k, liveTS+uint64(i)*1000)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmIn)
				if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != wants[i] {
					t.Fatalf("CQL %s descending fixed inside [%d] %s: ok=%v got=%q want=%q err=%v", verLabel, i, k, ok, string(decodeMockRespBytes(t, resp)), wants[i], err)
				}
			}

			// Outside a test
			outMocks := make([]*models.Mock, 3)
			allOut := make([]*models.Mock, 3)
			for i, k := range keys {
				m := mkGenericBinaryMock(
					fmt.Sprintf("cql-%s-out-%d", verLabel, i),
					buildExecWithKey(ver, 1, k, recTS+uint64(i)*1000),
					[]byte(wants[i]),
					models.LifetimeSession, false, yesterday.Add(time.Duration(i)*time.Second),
				)
				outMocks[i] = m
				allOut[i] = m.DeepCopy()
			}
			mmOut := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mmOut.Close()
			mmOut.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range allOut {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			mmOut.SetMocksWithWindow(nil, outMocks, models.BaseTime, now.Add(time.Hour))
			mmOut.ServeExactTest("", nil)
			for i, k := range keys {
				live := buildExecWithKey(ver, 1, k, liveTS+uint64(i)*1000)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mmOut)
				if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != wants[i] {
					t.Fatalf("CQL %s descending fixed outside [%d] %s: ok=%v got=%q want=%q err=%v", verLabel, i, k, ok, string(decodeMockRespBytes(t, resp)), wants[i], err)
				}
			}

			// 2. Direct dynamicval moving nights on CQL v4/v5 frames (normalized
			// read door stays ungated; moving nights are verified at the
			// dynamicval ranking layer).
			movRecs := make([]*models.Mock, 3)
			for i := 0; i < 3; i++ {
				k := "EUR:" + yesterday.AddDate(0, 0, i).Format("2006-01-02")
				movRecs[i] = mkGenericBinaryMock(
					fmt.Sprintf("cql-%s-mov-%d", verLabel, i),
					buildExecWithKey(ver, 1, k, recTS+uint64(i)*1000),
					[]byte(fmt.Sprintf("NIGHT-%d", i+1)),
					models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Second),
				)
			}
			optsMov := dynamicval.Options{RecordedAt: yesterday, Now: now}
			rem := append([]*models.Mock(nil), movRecs...)
			for i := 0; i < 3; i++ {
				k := "EUR:" + now.AddDate(0, 0, i).Format("2006-01-02")
				live := buildExecWithKey(ver, 1, k, liveTS+uint64(i)*1000)
				idx := generic.FindDynamicValMatchIndexWithOptsForTest(ctx, rem, [][]byte{live}, optsMov)
				if idx != 0 {
					t.Fatalf("CQL %s moving night [%d] %s: got idx=%d want 0", verLabel, i, k, idx)
				}
				rem = append(rem[:idx], rem[idx+1:]...)
			}
		}
	})
}

func TestGenericStrict_LargeUTF8BinaryEdgesReadsAndBoltBookmarks(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("Oversized3MBChineseJSON_CutInsideUTF8Char", func(t *testing.T) {
		// Build a >2 MiB Chinese JSON document where adding 1 digit to the id
		// shifts byte 65536 to cut inside a 3-byte UTF-8 character on one side
		// and between characters on the other.
		chunk := strings.Repeat("中文测", 350000) // ~3.15 MiB UTF-8
		recPrefix := `{"id":"100000000000000000","body":"`
		livePrefix := `{"id":"1000000000000000001","body":"`
		// Align so byte 65536 lands cleanly on rec and mid-char on live (or vice versa).
		for pad := 0; pad < 3; pad++ {
			p := strings.Repeat("a", pad)
			recDoc := []byte(recPrefix + p + chunk + `"}`)
			liveDoc := []byte(livePrefix + p + chunk + `"}`)
			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock(fmt.Sprintf("utf8-cn-%d", pad), recDoc, []byte("CN-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
			})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveDoc}, mm)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "CN-OK" {
				t.Fatalf("pad=%d 3MB Chinese JSON cut mid-char MUST serve: ok=%v got=%q err=%v", pad, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}
	})

	t.Run("BinaryEdgeBytesBesidePlainText", func(t *testing.T) {
		// Case 1: MQTT QoS 1 publish with packet ID 0x1201 vs 0x6b01 ('k') right after topic "orders"
		mkMQTTPublish := func(pktID uint16, payload string) []byte {
			topic := "orders"
			var body []byte
			body = binary.BigEndian.AppendUint16(body, uint16(len(topic)))
			body = append(body, topic...)
			body = binary.BigEndian.AppendUint16(body, pktID)
			body = append(body, payload...)
			out := []byte{0x32, byte(len(body))}
			return append(out, body...)
		}
		recMQTT := mkMQTTPublish(0x1201, `{"item":"book","qty":2}`)
		liveMQTT := mkMQTTPublish(0x6b01, `{"item":"book","qty":2}`)
		mmMQTT := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("edge-mqtt-1", recMQTT, []byte{0x40, 0x02, 0x12, 0x01}, models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMQTT}, mmMQTT); err != nil || !ok {
			t.Fatalf("MQTT packet id 0x1201 vs 0x6b01 MUST serve: ok=%v err=%v", ok, err)
		}

		// Case 2: Text + 4-byte CRC32 where live CRC's first byte is 'k' (0x6b): "paid" vs "paidk"
		recCRC := append([]byte{0x00, 0x04}, []byte("paid")...)
		recCRC = append(recCRC, 0x12, 0x34, 0x56, 0x78)
		liveCRC := append([]byte{0x00, 0x04}, []byte("paid")...)
		liveCRC = append(liveCRC, 0x6b, 0x99, 0xaa, 0xbb)
		mmCRC := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("edge-crc-1", recCRC, []byte("CRC-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCRC}, mmCRC); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "CRC-OK" {
			t.Fatalf("text+CRC32 ('paid' vs 'paidk') MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// Case 3: 4-byte counter before command: 0x00000001+"GETORDER" vs 0x00000041("A")+"GETORDER"
		recCtr := append([]byte{0x00, 0x00, 0x00, 0x01}, []byte("GETORDER")...)
		liveCtr := append([]byte{0x00, 0x00, 0x00, 0x41}, []byte("GETORDER")...)
		mmCtr := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("edge-ctr-1", recCtr, []byte("CTR-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCtr}, mmCtr); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "CTR-OK" {
			t.Fatalf("4-byte counter before command MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// Counter-row: genuine word change in binary frame ("paid" vs "void" with same framing) MUST still refuse!
		recBad := append([]byte{0x00, 0x04}, []byte("paid")...)
		recBad = append(recBad, 0x00, 0x01)
		liveBad := append([]byte{0x00, 0x04}, []byte("void")...)
		liveBad = append(liveBad, 0x00, 0x01)
		mmBad := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("edge-bad-1", recBad, []byte("BAD"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBad}, mmBad); err != nil || ok {
			t.Fatalf("genuine word change 'paid' vs 'void' MUST refuse: ok=%v err=%v", ok, err)
		}
	})

	t.Run("EqualReadsOver4096BytesRepeat", func(t *testing.T) {
		// 1. 6 KB Bolt MATCH RUN with 120 UUIDs in $ids asked twice with 1 recording
		var bigIDs strings.Builder
		for i := 0; i < 120; i++ {
			if i > 0 {
				bigIDs.WriteByte(',')
			}
			fmt.Fprintf(&bigIDs, "550e8400-e29b-41d4-a716-%012d", i)
		}
		bolt6K := buildBoltRunWithParams("MATCH (u:User) WHERE u.id IN $ids RETURN u", [][2]string{{"ids", bigIDs.String()}})
		if len(bolt6K) <= 4096 {
			t.Fatalf("expected >4096B Bolt read, got %d", len(bolt6K))
		}
		mmBolt := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("read-bolt-6k", bolt6K, []byte("BOLT-6K-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		for call := 1; call <= 2; call++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bolt6K}, mmBolt); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "BOLT-6K-OK" {
				t.Fatalf("6KB Bolt MATCH repeat call %d MUST serve: ok=%v got=%q err=%v", call, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}

		// 2. 6 KB LDAP SearchRequest (tag 0x63) asked twice with 1 recording
		filter := strings.Repeat("(uid=user0123456789abcdef0123456789)", 180) // >6 KB
		searchBody := append([]byte{0x04, 0x02, 'd', 'c'}, []byte(filter)...)
		var ldapOp []byte
		ldapOp = append(ldapOp, 0x63, 0x82, byte(len(searchBody)>>8), byte(len(searchBody)))
		ldapOp = append(ldapOp, searchBody...)
		msgID := []byte{0x02, 0x01, 0x01}
		seqContent := append(msgID, ldapOp...)
		var ldap6K []byte
		ldap6K = append(ldap6K, 0x30, 0x82, byte(len(seqContent)>>8), byte(len(seqContent)))
		ldap6K = append(ldap6K, seqContent...)
		if len(ldap6K) <= 4096 {
			t.Fatalf("expected >4096B LDAP read, got %d", len(ldap6K))
		}
		mmLDAP := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("read-ldap-6k", ldap6K, []byte("LDAP-6K-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		for call := 1; call <= 2; call++ {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldap6K}, mmLDAP); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "LDAP-6K-OK" {
				t.Fatalf("6KB LDAP search repeat call %d MUST serve: ok=%v got=%q err=%v", call, ok, string(decodeMockRespBytes(t, resp)), err)
			}
		}

		// 3. 6 KB JSON read {"op":"get",...} AND >64 KB JSON read asked twice with 1 recording
		for _, sz := range []int{6000, 70000} {
			jsonRead := []byte(fmt.Sprintf(`{"op":"get","ids":"%s"}`, strings.Repeat("x", sz)))
			mmJSON := setupExactGenericMM(t, []*models.Mock{
				mkGenericTextMock(fmt.Sprintf("read-json-%d", sz), string(jsonRead), "JSON-READ-OK", models.LifetimePerTest, true, now.Add(-time.Minute)),
			})
			for call := 1; call <= 2; call++ {
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{jsonRead}, mmJSON); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "JSON-READ-OK" {
					t.Fatalf("%dB JSON read repeat call %d MUST serve: ok=%v got=%q err=%v", sz, call, ok, string(decodeMockRespBytes(t, resp)), err)
				}
			}
		}
	})

	t.Run("BoltBookmarksPresenceAbsenceIsUnclearNotDifferent", func(t *testing.T) {
		buildBoltBegin := func(extra [][2]string) []byte {
			var body []byte
			body = append(body, 0xb1, 0x11) // struct(1), tag BEGIN (0x11)
			body = append(body, byte(0xa0+len(extra)))
			for _, p := range extra {
				body = append(body, byte(0x80+len(p[0])))
				body = append(body, p[0]...)
				body = append(body, byte(0x80+len(p[1])))
				body = append(body, p[1]...)
			}
			return buildBoltChunkedMessage(body)
		}
		noBM := buildBoltBegin([][2]string{{"mode", "r"}})
		withBM := buildBoltBegin([][2]string{{"mode", "r"}, {"bookmarks", "FB:kcwQ1234"}})
		// 1. Recording has bookmarks, live omits bookmarks -> MUST serve (Unclear, not Different)
		mm1 := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bolt-bm-1", withBM, []byte("BM-1"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{noBM}, mm1); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "BM-1" {
			t.Fatalf("recorded bookmarks vs live no bookmarks MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		// 2. Recording omits bookmarks, live has bookmarks -> MUST serve (Unclear, not Different)
		mm2 := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bolt-bm-2", noBM, []byte("BM-2"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{withBM}, mm2); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "BM-2" {
			t.Fatalf("recorded no bookmarks vs live bookmarks MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		// 3. Counter-row: missing non-bookmark key ("db") MUST still refuse!
		withDB := buildBoltBegin([][2]string{{"mode", "r"}, {"db", "tenant_a"}})
		mm3 := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bolt-db-refuse", withDB, []byte("DB-BAD"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{noBM}, mm3); err != nil || ok {
			t.Fatalf("missing non-bookmark key 'db' MUST still refuse: ok=%v err=%v", ok, err)
		}
	})

	t.Run("LargeLDAPRepeatWithIncrementedMsgID", func(t *testing.T) {
		buildLDAP6K := func(msgID byte) []byte {
			filter := bytes.Repeat([]byte("a"), 6100)
			inner := append([]byte{0x63, 0x82, byte(len(filter) >> 8), byte(len(filter))}, filter...)
			body := append([]byte{0x02, 0x01, msgID}, inner...)
			return append([]byte{0x30, 0x82, byte(len(body) >> 8), byte(len(body))}, body...)
		}
		ldap1 := buildLDAP6K(1)
		ldap2 := buildLDAP6K(2)
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("read-ldap-6k-msgid", ldap1, []byte("LDAP-MSGID-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldap1}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "LDAP-MSGID-OK" {
			t.Fatalf("first 6KB LDAP failed: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{ldap2}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "LDAP-MSGID-OK" {
			t.Fatalf("repeated 6KB LDAP with incremented msgID MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("LargeBoltRepeatWithBookmarks", func(t *testing.T) {
		encStr := func(s string) []byte {
			n := len(s)
			switch {
			case n < 16:
				return append([]byte{byte(0x80 | n)}, s...)
			case n <= 0xff:
				return append([]byte{0xd0, byte(n)}, s...)
			default:
				return append([]byte{0xd1, byte(n >> 8), byte(n)}, s...)
			}
		}
		buildBoltRun := func(cypher, code string, withBM bool) []byte {
			var body []byte
			body = append(body, 0xb3, 0x10) // RUN
			body = append(body, encStr(cypher)...)
			body = append(body, 0xa1) // params map(1)
			body = append(body, encStr("code")...)
			body = append(body, encStr(code)...)
			if withBM {
				body = append(body, 0xa2) // extra map(2)
				body = append(body, encStr("db")...)
				body = append(body, encStr("neo4j")...)
				body = append(body, encStr("bookmarks")...)
				body = append(body, 0x91) // list(1)
				body = append(body, encStr("FB:kcwQ9876")...)
			} else {
				body = append(body, 0xa1) // extra map(1)
				body = append(body, encStr("db")...)
				body = append(body, encStr("neo4j")...)
			}
			return buildBoltChunkedMessage(body)
		}
		bigCode := strings.Repeat("c", 6000)
		cypher := "MATCH (i:Item {code: $code}) RETURN i.val"
		bolt1 := buildBoltRun(cypher, bigCode, false)
		bolt2 := buildBoltRun(cypher, bigCode, true)
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bolt-6k-bm", bolt1, []byte("BOLT-6K-OK"), models.LifetimePerTest, true, now.Add(-time.Minute)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bolt1}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "BOLT-6K-OK" {
			t.Fatalf("first 6KB Bolt read failed: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bolt2}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "BOLT-6K-OK" {
			t.Fatalf("repeated 6KB Bolt read with bookmarks MUST serve: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("BoltBulkText200And2000WithBookmarks_FastEarlyStop", func(t *testing.T) {
		encStr := func(s string) []byte {
			n := len(s)
			switch {
			case n < 16:
				return append([]byte{byte(0x80 | n)}, s...)
			case n <= 0xff:
				return append([]byte{0xd0, byte(n)}, s...)
			default:
				return append([]byte{0xd1, byte(n >> 8), byte(n)}, s...)
			}
		}
		buildBoltWrite := func(bodyText, ts, bm string) []byte {
			var body []byte
			body = append(body, 0xb3, 0x10)
			body = append(body, encStr("CREATE (n:Note {body: $body, created_at: $ts}) RETURN n")...)
			body = append(body, 0xa2)
			body = append(body, encStr("body")...)
			body = append(body, encStr(bodyText)...)
			body = append(body, encStr("ts")...)
			body = append(body, encStr(ts)...)
			if bm != "" {
				body = append(body, 0xa2)
				body = append(body, encStr("db")...)
				body = append(body, encStr("neo4j")...)
				body = append(body, encStr("bookmarks")...)
				body = append(body, 0x91)
				body = append(body, encStr(bm)...)
			} else {
				body = append(body, 0xa1)
				body = append(body, encStr("db")...)
				body = append(body, encStr("neo4j")...)
			}
			return buildBoltChunkedMessage(body)
		}
		for _, n := range []int{200, 2000} {
			loopNow := time.Now().UTC().Truncate(time.Second)
			recAt := loopNow.Add(-5 * time.Minute)
			recTS := recAt.Format(time.RFC3339)
			liveTS := loopNow.Format(time.RFC3339)
			mocks := make([]*models.Mock, n)
			calls := make([][][]byte, n)
			for i := 0; i < n; i++ {
				recText := strings.Repeat("ordinary calm prose words without any identifiers ", 60) // ~3 KB
				liveText := strings.Repeat("completely fresh narrative text without identifiers ", 60)
				recF := buildBoltWrite(recText, recTS, "")
				liveF := buildBoltWrite(liveText, liveTS, fmt.Sprintf("FB:kcwQ%04d", i))
				mocks[i] = mkGenericBinaryMock(fmt.Sprintf("bolt-bt-%d-%04d", n, i), recF, []byte(fmt.Sprintf("ok-%04d", i)), models.LifetimePerTest, false, recAt.Add(time.Duration(i)*time.Millisecond))
				calls[i] = [][]byte{liveF}
			}
			mm := setupExactGenericMM(t, mocks)
			t0 := time.Now()
			for i, c := range calls {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), c, mm)
				if err != nil || !ok {
					t.Fatalf("n=%d call %d failed: ok=%v err=%v", n, i, ok, err)
				}
				want := fmt.Sprintf("ok-%04d", i)
				if got := string(decodeMockRespBytes(t, resp)); got != want {
					t.Fatalf("n=%d call %d wrong answer: got %q want %q", n, i, got, want)
				}
			}
			elapsed := time.Since(t0)
			perCallMS := float64(elapsed.Microseconds()) / 1000.0 / float64(n)
			t.Logf("BOLT_BULKTEXT n=%d served=%d/wrong=0 total=%v per_call_ms=%.3f", n, n, elapsed, perCallMS)
		}
	})

	t.Run("BoltBulkOver10sDrift_SameRecordedPayloadKeepsRecordedOrder", func(t *testing.T) {
		encStr := func(s string) []byte {
			n := len(s)
			switch {
			case n < 16:
				return append([]byte{byte(0x80 | n)}, s...)
			case n <= 0xff:
				return append([]byte{0xd0, byte(n)}, s...)
			default:
				return append([]byte{0xd1, byte(n >> 8), byte(n)}, s...)
			}
		}
		buildBoltWrite := func(bodyText, ts, bm string) []byte {
			var body []byte
			body = append(body, 0xb3, 0x10)
			body = append(body, encStr("CREATE (n:Note {body: $body, created_at: $ts}) RETURN n")...)
			body = append(body, 0xa2)
			body = append(body, encStr("body")...)
			body = append(body, encStr(bodyText)...)
			body = append(body, encStr("ts")...)
			body = append(body, encStr(ts)...)
			if bm != "" {
				body = append(body, 0xa2)
				body = append(body, encStr("db")...)
				body = append(body, encStr("neo4j")...)
				body = append(body, encStr("bookmarks")...)
				body = append(body, 0x91)
				body = append(body, encStr(bm)...)
			} else {
				body = append(body, 0xa1)
				body = append(body, encStr("db")...)
				body = append(body, encStr("neo4j")...)
			}
			return buildBoltChunkedMessage(body)
		}
		recText := strings.Repeat("ordinary calm prose words without any identifiers ", 60)
		diffText := strings.Repeat("completely fresh narrative text without identifiers ", 60)

		// Simulate a bulk run stamping one timestamp 11s..12s before replay call arrival
		// while 20 identical recorded payloads are spaced 200ms apart (0ms..3800ms):
		// mocks[0..4] sit >10s from live clock distance while mocks[10..19] sit <=10s.
		staleNow := time.Now().UTC().Truncate(time.Second).Add(-11 * time.Second)
		recAt := staleNow.Add(-5 * time.Minute)
		recTS := recAt.Format(time.RFC3339)
		liveTS := staleNow.Format(time.RFC3339)
		recF := buildBoltWrite(recText, recTS, "")

		for _, tc := range []struct {
			name     string
			liveText string
		}{
			{"same_body_ordered_fit", recText},
			{"diff_prose_unclear_fit", diffText},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks := make([]*models.Mock, 20)
				for i := 0; i < len(mocks); i++ {
					mocks[i] = mkGenericBinaryMock(
						fmt.Sprintf("bolt-drift-%s-%02d", tc.name, i),
						recF,
						[]byte(fmt.Sprintf("ok-%02d", i)),
						models.LifetimePerTest,
						false,
						recAt.Add(time.Duration(i)*200*time.Millisecond),
					)
				}
				liveF := buildBoltWrite(tc.liveText, liveTS, "FB:kcwQ0000")
				mm := setupExactGenericMM(t, mocks)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveF}, mm)
				if err != nil || !ok {
					t.Fatalf("%s: expected serve, got ok=%v err=%v", tc.name, ok, err)
				}
				if got := string(decodeMockRespBytes(t, resp)); got != "ok-00" {
					t.Fatalf("%s: expected earliest identical recording ok-00, got %q", tc.name, got)
				}
			})
		}

		// Earlier unrelated recording ahead of identical bulk recordings must not
		// disable earliest-identical-payload selection for the bulk cohort.
		unrelatedRecF := buildBoltWrite(strings.Repeat("distinct unrelated preliminary prose entry without identifiers ", 60), recTS, "")
		for _, tc := range []struct {
			name     string
			liveText string
		}{
			{"unrelated_prefix_same_body_ordered_fit", recText},
			{"unrelated_prefix_diff_prose_unclear_fit", diffText},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mocks := make([]*models.Mock, 21)
				mocks[0] = mkGenericBinaryMock(
					fmt.Sprintf("bolt-drift-%s-unrelated-00", tc.name),
					unrelatedRecF,
					[]byte("unrelated-00"),
					models.LifetimePerTest,
					false,
					recAt,
				)
				for i := 1; i < len(mocks); i++ {
					mocks[i] = mkGenericBinaryMock(
						fmt.Sprintf("bolt-drift-%s-%02d", tc.name, i),
						recF,
						[]byte(fmt.Sprintf("ok-%02d", i)),
						models.LifetimePerTest,
						false,
						recAt.Add(time.Duration(i)*200*time.Millisecond),
					)
				}
				liveF := buildBoltWrite(tc.liveText, liveTS, "FB:kcwQ0001")
				mm := setupExactGenericMM(t, mocks)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveF}, mm)
				if err != nil || !ok {
					t.Fatalf("%s: expected serve, got ok=%v err=%v", tc.name, ok, err)
				}
				if got := string(decodeMockRespBytes(t, resp)); got != "ok-01" {
					t.Fatalf("%s: expected earliest identical bulk recording ok-01, got %q", tc.name, got)
				}
			})
		}

		// Overlapping tests A and B with a mapping file and identical recorded
		// payloads: B's recording is earlier and sits >10s from live clock while
		// A's recording sits <=10s. Test A must not steal B's recording when
		// promoting from unclearFits on either app-fit path (single or multi);
		// A gets its own and B gets its own.
		for _, tc := range []struct {
			name        string
			extraOwnRec bool
		}{
			{"overlapping_mapped_tests_single_app_fit", false},
			{"overlapping_mapped_tests_multi_app_fit", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recB := mkGenericBinaryMock("bolt-overlap-rec-b", recF, []byte("resp-B"), models.LifetimePerTest, true, recAt)
				recB.TestModeInfo.Concurrent = true
				recA1 := mkGenericBinaryMock("bolt-overlap-rec-a1", recF, []byte("resp-A1"), models.LifetimePerTest, true, recAt.Add(3*time.Second))
				recA1.TestModeInfo.Concurrent = true
				owners := map[string]string{
					recB.Name:  "test-B",
					recA1.Name: "test-A",
				}
				allMocks := []*models.Mock{recB, recA1}
				if tc.extraOwnRec {
					recA2 := mkGenericBinaryMock("bolt-overlap-rec-a2", recF, []byte("resp-A2"), models.LifetimePerTest, true, recAt.Add(3200*time.Millisecond))
					recA2.TestModeInfo.Concurrent = true
					owners[recA2.Name] = "test-A"
					allMocks = append(allMocks, recA2)
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range allMocks {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetColdCacheOwnersWithSource(owners, nil, nil, false, true)
				mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, time.Now().Add(time.Hour))
				mm.ServeExactTestConcurrent("test-A", nil, allMocks)

				liveF := buildBoltWrite(recText, liveTS, "FB:kcwQ0002")
				okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveF}, mm)
				if errA != nil || !okA {
					t.Fatalf("%s: test A expected serve, got ok=%v err=%v", tc.name, okA, errA)
				}
				if gotA := string(decodeMockRespBytes(t, respA)); gotA != "resp-A1" {
					t.Fatalf("%s: test A must get its own resp-A1, not borrowed %q", tc.name, gotA)
				}

				// Now open test B with its own recording: B must still get resp-B.
				mm.ServeExactTest("test-B", []*models.Mock{recB})
				okB, respB, errB := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveF}, mm)
				if errB != nil || !okB {
					t.Fatalf("%s: test B expected serve, got ok=%v err=%v", tc.name, okB, errB)
				}
				if gotB := string(decodeMockRespBytes(t, respB)); gotB != "resp-B" {
					t.Fatalf("%s: test B must get its own resp-B, got %q", tc.name, gotB)
				}
			})
		}

		// Negative control: when an earlier unused recording carries a genuinely
		// different recorded timestamp (wrong clock distance), same-clock-distance
		// ranking still picks the recording at the matching clock distance.
		t.Run("distinct_recorded_timestamps_keep_same_clock_distance_preference", func(t *testing.T) {
			freshNow := time.Now().UTC().Truncate(time.Second)
			freshRecAt := freshNow.Add(-5 * time.Minute)
			wrongRecF := buildBoltWrite(recText, freshRecAt.Add(-time.Hour).Format(time.RFC3339), "")
			rightRecF := buildBoltWrite(recText, freshRecAt.Format(time.RFC3339), "")
			liveF := buildBoltWrite(recText, freshNow.Format(time.RFC3339), "FB:kcwQ0001")
			mocks := []*models.Mock{
				mkGenericBinaryMock("bolt-diff-ts-wrong", wrongRecF, []byte("wrong-offset"), models.LifetimePerTest, false, freshRecAt),
				mkGenericBinaryMock("bolt-diff-ts-right", rightRecF, []byte("right-offset"), models.LifetimePerTest, false, freshRecAt.Add(200*time.Millisecond)),
			}
			mm := setupExactGenericMM(t, mocks)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveF}, mm)
			if err != nil || !ok {
				t.Fatalf("distinct recorded timestamps: expected serve, got ok=%v err=%v", ok, err)
			}
			if got := string(decodeMockRespBytes(t, resp)); got != "right-offset" {
				t.Fatalf("distinct recorded timestamps: expected right-offset, got %q", got)
			}
		})
	})
}

func TestGenericStrict_NoiseMarkedFieldsCountInRanking(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	mkNoisyJSON := func(name, req, resp string, noise []string, ts time.Time) *models.Mock {
		m := mkGenericTextMock(name, req, resp, models.LifetimePerTest, true, ts)
		m.Noise = noise
		return m
	}

	t.Run("MarkedTimeDecidesBySameClockDistance", func(t *testing.T) {
		// Recording 0 has a marked timestamp 1 hour before RecordedAt;
		// Recording 1 has a marked timestamp at RecordedAt (0s offset).
		// Live call arrives with timestamp at Now (0s offset) -> Recording 1 MUST win.
		tsWrongOffset := yesterday.Add(-time.Hour).Format(time.RFC3339)
		tsSameOffset := yesterday.Format(time.RFC3339)
		tsLive := now.Format(time.RFC3339)
		noisePat := []string{`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`}

		m0 := mkNoisyJSON("noise-ts-wrong", fmt.Sprintf(`{"item":"pen","ts":"%s"}`, tsWrongOffset), "wrong-offset", noisePat, yesterday)
		m1 := mkNoisyJSON("noise-ts-right", fmt.Sprintf(`{"item":"pen","ts":"%s"}`, tsSameOffset), "same-offset", noisePat, yesterday.Add(time.Millisecond))
		mm := setupExactGenericMM(t, []*models.Mock{m0, m1})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"item":"pen","ts":"%s"}`, tsLive))}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "same-offset" {
			t.Fatalf("marked timestamp at same clock distance MUST win: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("MarkedDifferingFieldStillDoesNotRefuse", func(t *testing.T) {
		m0 := mkNoisyJSON("noise-word-1", `{"status":"paid","qty":2}`, "served-noisy", []string{`^paid$`}, yesterday)
		mm := setupExactGenericMM(t, []*models.Mock{m0})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"status":"void","qty":2}`)}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "served-noisy" {
			t.Fatalf("marked differing field MUST still serve (never refuse): ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("EqualMarkedFieldBeatsDifferingMarkedField", func(t *testing.T) {
		m0 := mkNoisyJSON("noise-diff", `{"status":"paid","qty":2}`, "wrong-diff", []string{`^(paid|void)$`}, yesterday)
		m1 := mkNoisyJSON("noise-eq", `{"status":"void","qty":2}`, "right-equal", []string{`^(paid|void)$`}, yesterday.Add(time.Millisecond))
		mm := setupExactGenericMM(t, []*models.Mock{m0, m1})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"status":"void","qty":2}`)}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "right-equal" {
			t.Fatalf("equal marked field MUST outrank differing marked field: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("AllMarkedUsesRankingThenRecordedOrder", func(t *testing.T) {
		// When every field is marked and all fields differ equally, recorded order decides.
		m0 := mkNoisyJSON("all-mark-0", `{"a":"alpha","b":"beta"}`, "first-order", []string{`.*`}, yesterday)
		m1 := mkNoisyJSON("all-mark-1", `{"a":"gamma","b":"delta"}`, "second-order", []string{`.*`}, yesterday.Add(time.Millisecond))
		mm := setupExactGenericMM(t, []*models.Mock{m0, m1})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"a":"omega","b":"sigma"}`)}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "first-order" {
			t.Fatalf("all-marked equal tie MUST preserve recorded order: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}

		// When all fields are marked and recording 1 shares an equal leaf, recording 1 wins.
		m2 := mkNoisyJSON("all-mark-2", `{"a":"alpha","b":"beta"}`, "wrong-0", []string{`.*`}, yesterday)
		m3 := mkNoisyJSON("all-mark-3", `{"a":"omega","b":"delta"}`, "right-1", []string{`.*`}, yesterday.Add(time.Millisecond))
		mm2 := setupExactGenericMM(t, []*models.Mock{m2, m3})

		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"a":"omega","b":"sigma"}`)}, mm2)
		if err2 != nil || !ok2 || string(decodeMockRespBytes(t, resp2)) != "right-1" {
			t.Fatalf("all-marked recording with equal leaf MUST win: ok=%v got=%q err=%v", ok2, string(decodeMockRespBytes(t, resp2)), err2)
		}
	})

	t.Run("MixedMarkedAndUnmarkedRanksUnmarkedWinner", func(t *testing.T) {
		m0 := mkNoisyJSON("marked-diff", `{"status":"paid","qty":2}`, "wrong-marked", []string{`^paid$`}, yesterday)
		m1 := mkGenericTextMock("unmarked-eq", `{"status":"void","qty":2}`, "right-unmarked", models.LifetimePerTest, true, yesterday.Add(time.Millisecond))
		mm := setupExactGenericMM(t, []*models.Mock{m0, m1})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"status":"void","qty":2}`)}, mm)
		if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "right-unmarked" {
			t.Fatalf("unmarked equal recording MUST outrank earlier differing marked recording: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("TwentyCallsMixedThreeUnmarkedSeventeenMarked", func(t *testing.T) {
		// 20 equal-shape calls with new UUID + current timestamp, where 3 of
		// the 20 recordings carry no noise marks (indices 0, 5, 11) and 17 are
		// marked on id+at. Every call MUST get its own recording in order
		// (20/20 right, 0 shifted, 0 refused).
		const n = 20
		unmarked := map[int]bool{0: true, 5: true, 11: true}
		noisePat := []string{
			`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`,
			`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`,
		}
		mocks := make([]*models.Mock, n)
		calls := make([][][]byte, n)
		for i := 0; i < n; i++ {
			recTS := yesterday.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
			liveTS := now.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
			recBody := fmt.Sprintf(`{"op":"job","id":"550e8400-e29b-41d4-a716-44665544%04d","at":"%s"}`, i, recTS)
			liveBody := fmt.Sprintf(`{"op":"job","id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04d","at":"%s"}`, i, liveTS)
			if unmarked[i] {
				mocks[i] = mkGenericTextMock(fmt.Sprintf("mix-%02d", i), recBody, fmt.Sprintf("ans-%02d", i), models.LifetimePerTest, false, yesterday.Add(time.Duration(i)*time.Second))
			} else {
				mocks[i] = mkNoisyJSON(fmt.Sprintf("mix-%02d", i), recBody, fmt.Sprintf("ans-%02d", i), noisePat, yesterday.Add(time.Duration(i)*time.Second))
				mocks[i].TestModeInfo.IsFiltered = false
			}
			calls[i] = [][]byte{[]byte(liveBody)}
		}
		mm := setupExactGenericMM(t, mocks)
		for i, c := range calls {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), c, mm)
			want := fmt.Sprintf("ans-%02d", i)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != want {
				t.Fatalf("call %d got ok=%v resp=%q want %q err=%v", i, ok, string(decodeMockRespBytes(t, resp)), want, err)
			}
		}
	})

	t.Run("TenOverlappingBusinessFieldMarkedAll10And7Of10", func(t *testing.T) {
		// 10 overlapping requests of one kind carrying a fresh UUID, shifted
		// timestamp, and a business field ("acct") whose value uniquely names
		// its own recording. Marked on all 10 recordings, then on 7 of 10:
		// every request MUST get its own recording (10/10 right) even when
		// replayed in scrambled order.
		const n = 10
		order := []int{9, 2, 7, 0, 5, 8, 1, 6, 3, 4}
		for _, markCount := range []int{10, 7} {
			mocks := make([]*models.Mock, n)
			calls := make([][][]byte, n)
			for i := 0; i < n; i++ {
				recTS := yesterday.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
				liveTS := now.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
				biz := fmt.Sprintf("acct-%02d", i)
				recBody := fmt.Sprintf(`{"op":"order","id":"550e8400-e29b-41d4-a716-44665544%04d","at":"%s","acct":"%s"}`, i, recTS, biz)
				liveBody := fmt.Sprintf(`{"op":"order","id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04d","at":"%s","acct":"%s"}`, i, liveTS, biz)
				if i < markCount {
					mocks[i] = mkNoisyJSON(fmt.Sprintf("biz-%d-%02d", markCount, i), recBody, fmt.Sprintf("biz-ans-%02d", i), []string{`^acct-[0-9]{2}$`}, yesterday.Add(time.Duration(i)*time.Second))
				} else {
					mocks[i] = mkGenericTextMock(fmt.Sprintf("biz-%d-%02d", markCount, i), recBody, fmt.Sprintf("biz-ans-%02d", i), models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Second))
				}
				calls[i] = [][]byte{[]byte(liveBody)}
			}
			mm := setupExactGenericMM(t, mocks)
			for _, idx := range order {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), calls[idx], mm)
				want := fmt.Sprintf("biz-ans-%02d", idx)
				if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != want {
					t.Fatalf("markCount=%d idx=%d got ok=%v resp=%q want %q err=%v", markCount, idx, ok, string(decodeMockRespBytes(t, resp)), want, err)
				}
			}
		}
	})
}

func TestGenericStrict_CassandraEpochPhantomASCIIWithWideOffsetDelta(t *testing.T) {
	ctx := context.Background()
	// Exact timestamp bytes 0x00066376092563c0 contain printable ASCII "cv\t%c".
	// With recOffset=+5m and liveOffset=+45m (delta=40m > 10s tolerance),
	// phantom ASCII runs inside the 8-byte binary epoch must be dropped so the
	// frame is judged Unclear rather than falsely refused as a changed word.
	liveMicros := uint64(0x00066376092563c0)
	liveTS := time.UnixMicro(int64(liveMicros)).UTC()
	now := liveTS.Add(-45 * time.Minute)
	yesterday := now.Add(-24 * time.Hour)
	recTS := yesterday.Add(5 * time.Minute)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	rec := buildCassandraQueryWire("SELECT * FROM orders WHERE status = 'paid'", uint64(recTS.UnixMicro()))
	live := buildCassandraQueryWire("SELECT * FROM orders WHERE status = 'paid'", liveMicros)
	kind, reason, place := generic.JudgeGenericPairForTest(ctx, rec, live, opts)
	if kind == "different" {
		t.Fatalf("Cassandra binary epoch with printable ASCII bytes and wide offset delta must not refuse: kind=%q reason=%q place=%q", kind, reason, place)
	}
}

func TestGenericStrict_MQTTPublishJSONChangeDateAndProseOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	buildMQTTQoS0Publish := func(topic, payload string) []byte {
		var body []byte
		body = binary.BigEndian.AppendUint16(body, uint16(len(topic)))
		body = append(body, topic...)
		body = append(body, payload...)
		out := []byte{0x30}
		rem := len(body)
		for {
			b := byte(rem % 128)
			rem /= 128
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		return append(out, body...)
	}

	t.Run("ChangedBusinessFieldOrKnownAccountInQoS0JSONRefuses", func(t *testing.T) {
		rec := buildMQTTQoS0Publish("req/chg-mut-1", `{"op":"check","account":"acct-1001","region":"us-east-1","status":"active"}`)

		// 1. Changed status word inside MQTT QoS0 JSON after >8B topic MUST refuse.
		liveStatus := buildMQTTQoS0Publish("req/chg-mut-1", `{"op":"check","account":"acct-1001","region":"us-east-1","status":"suspended"}`)
		mmStatus := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("mqtt-chg-status", rec, []byte("ack-1"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStatus}, mmStatus); err != nil || ok {
			t.Fatalf("changed status active->suspended in MQTT QoS0 JSON MUST refuse: ok=%v err=%v", ok, err)
		}

		// 2. Changed cloud region inside MQTT QoS0 JSON after >8B topic MUST refuse.
		liveRegion := buildMQTTQoS0Publish("req/chg-mut-1", `{"op":"check","account":"acct-1001","region":"eu-west-1","status":"active"}`)
		mmRegion := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("mqtt-chg-region", rec, []byte("ack-1"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveRegion}, mmRegion); err != nil || ok {
			t.Fatalf("changed region us-east-1->eu-west-1 in MQTT QoS0 JSON MUST refuse: ok=%v err=%v", ok, err)
		}

		// 3. Changed known account ("acct-1001" present in inbound HTTP request)
		//    inside MQTT QoS0 JSON after >8B topic MUST refuse.
		liveAcct := buildMQTTQoS0Publish("req/chg-mut-1", `{"op":"check","account":"acct-9001","region":"us-east-1","status":"active"}`)
		optsKnown := dynamicval.Options{
			RecordedAt: yesterday,
			Now:        now,
			IsKnownValue: func(v string) bool {
				return v == "acct-1001" || v == "acct-9001"
			},
		}
		if kind, reason, _ := generic.JudgeGenericPairForTest(ctx, rec, liveAcct, optsKnown); kind != "different" {
			t.Fatalf("changed known account acct-1001->acct-9001 in MQTT QoS0 JSON MUST refuse: kind=%q reason=%q", kind, reason)
		}
	})

	t.Run("ShiftedDateInTopicAndJSONServesRightSlot", func(t *testing.T) {
		recTodayDate := yesterday.Format("2006-01-02")
		recYestDate := yesterday.Add(-24 * time.Hour).Format("2006-01-02")
		liveTodayDate := now.Format("2006-01-02")
		liveYestDate := yesterday.Format("2006-01-02")

		recToday := buildMQTTQoS0Publish("req/gdate/today/"+recTodayDate+"/u-1", fmt.Sprintf(`{"kind":"today","date":"%s","user":"user-1"}`, recTodayDate))
		recYest := buildMQTTQoS0Publish("req/gdate/yesterday/"+recYestDate+"/u-1", fmt.Sprintf(`{"kind":"yesterday","date":"%s","user":"user-1"}`, recYestDate))
		liveToday := buildMQTTQoS0Publish("req/gdate/today/"+liveTodayDate+"/u-1", fmt.Sprintf(`{"kind":"today","date":"%s","user":"user-1"}`, liveTodayDate))
		liveYest := buildMQTTQoS0Publish("req/gdate/yesterday/"+liveYestDate+"/u-1", fmt.Sprintf(`{"kind":"yesterday","date":"%s","user":"user-1"}`, liveYestDate))

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("mqtt-date-today", recToday, []byte("ack-today"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("mqtt-date-yest", recYest, []byte("ack-yest"), models.LifetimePerTest, true, yesterday.Add(time.Millisecond)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveToday}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ack-today" {
			t.Fatalf("MQTT QoS0 shifted today date MUST serve ack-today: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveYest}, mm); err != nil || !ok || string(decodeMockRespBytes(t, resp)) != "ack-yest" {
			t.Fatalf("MQTT QoS0 shifted yesterday date MUST serve ack-yest: ok=%v got=%q err=%v", ok, string(decodeMockRespBytes(t, resp)), err)
		}
	})

	t.Run("ProsePayloadsServeInExactRecordedOrderPerTopic", func(t *testing.T) {
		const n = 20
		mocks := make([]*models.Mock, 0, n*2)
		proseCalls := make([][][]byte, n)
		loremCalls := make([][][]byte, n)
		for i := 0; i < n; i++ {
			recProse := buildMQTTQoS0Publish("req/text/prose", strings.Repeat("ordinary calm prose words alpha beta gamma ", 10)+fmt.Sprintf("tail %d", i))
			recLorem := buildMQTTQoS0Publish("req/text/lorem", strings.Repeat("lorem ipsum dolor sit amet consectetur ", 10)+fmt.Sprintf("part %d", i))
			mocks = append(mocks,
				mkGenericBinaryMock(fmt.Sprintf("mqtt-prose-%02d", i), recProse, []byte(fmt.Sprintf("prose-%02d", i)), models.LifetimePerTest, false, yesterday.Add(time.Duration(i*2)*time.Millisecond)),
				mkGenericBinaryMock(fmt.Sprintf("mqtt-lorem-%02d", i), recLorem, []byte(fmt.Sprintf("lorem-%02d", i)), models.LifetimePerTest, false, yesterday.Add(time.Duration(i*2+1)*time.Millisecond)),
			)
			proseCalls[i] = [][]byte{buildMQTTQoS0Publish("req/text/prose", strings.Repeat("fresh narrative sentences velvet quartz orchid ", 10)+fmt.Sprintf("run %d", i))}
			loremCalls[i] = [][]byte{buildMQTTQoS0Publish("req/text/lorem", strings.Repeat("totally brand new latin style paragraph words ", 10)+fmt.Sprintf("run %d", i))}
		}
		mm := setupExactGenericMM(t, mocks)
		for i := 0; i < n; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), proseCalls[i], mm)
			want := fmt.Sprintf("prose-%02d", i)
			if err != nil || !ok || string(decodeMockRespBytes(t, resp)) != want {
				t.Fatalf("prose call %d got ok=%v resp=%q want %q err=%v", i, ok, string(decodeMockRespBytes(t, resp)), want, err)
			}
			ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), loremCalls[i], mm)
			want2 := fmt.Sprintf("lorem-%02d", i)
			if err2 != nil || !ok2 || string(decodeMockRespBytes(t, resp2)) != want2 {
				t.Fatalf("lorem call %d got ok=%v resp=%q want %q err=%v", i, ok2, string(decodeMockRespBytes(t, resp2)), want2, err2)
			}
		}
	})
}
