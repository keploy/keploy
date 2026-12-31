package integrations

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func makeKafkaCounterWireMock(name string, corrID int, key, id, payloadField string, ts time.Time) *models.Mock {
	wire := fmt.Sprintf(`{"apiKey":0,"correlationId":%d,"topic":"events","key":%q,"id":%q,"payload":%q}`, corrID, key, id, payloadField)
	return &models.Mock{
		Kind: models.Kind("KafkaHookTest"),
		Name: name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			Metadata: map[string]string{
				"key":     key,
				"id":      id,
				"payload": payloadField,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: "utf-8", Data: wire},
					},
				},
			},
			ReqBodyNoise: map[string][]string{
				"key":     {"^.*$"},
				"body.id": {"^.*$"},
			},
		},
	}
}

func stripCorrelationIDHook(m *models.Mock) ([]byte, bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(m.Spec.GenericRequests[0].Message[0].Data), &obj); err != nil {
		return nil, false
	}
	delete(obj, "correlationId")
	b, err := json.Marshal(obj)
	if err != nil || len(b) == 0 {
		return nil, false
	}
	return b, true
}

// TestRegisterRequestHashPayload_TransportCounterHook verifies the optional
// per-protocol request-hash hook:
//  1. Default (unregistered): preserves verbatim wire hashing so incrementing
//     correlationId produces distinct hashes (no dedup).
//  2. Registered hook stripping only correlationId: byte-identical heartbeats
//     across pauses collapse to one occurrence so fresh live heartbeats serve.
//  3. Real field differences never collapse even with the hook registered:
//     repeating customer values with distinct payloads still refuse.
//  4. Returning (nil, false) or an empty slice falls back safely to default
//     hashing, and registration/unregistration invalidates cached summaries
//     cleanly under -race.
func TestRegisterRequestHashPayload_TransportCounterHook(t *testing.T) {
	const testKind = models.Kind("KafkaHookTest")
	t0 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	eqID := makeHighEntropyUUID(701)
	otherID := makeHighEntropyUUID(702)
	liveID := makeHighEntropyUUID(703)
	if !dynamicval.IsUUID(eqID) || !dynamicval.IsUUID(otherID) || !dynamicval.IsUUID(liveID) {
		t.Fatalf("test UUIDs must satisfy dynamicval.IsUUID")
	}

	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "key", Value: m.Spec.Metadata["key"]},
			{Field: "body.id", Value: m.Spec.Metadata["id"]},
		}
	}
	shapeKeyFn := func(m *models.Mock) string { return "produce:events" }

	// Two byte-identical heartbeats across 2 pauses differing ONLY by wire
	// correlationId (1 vs 2), plus a distinct otherID in pause 2.
	hb1 := makeKafkaCounterWireMock("kf-hb-1", 1, "heartbeat", eqID, "heartbeat-ok", t0.Add(2*time.Minute))
	hb2 := makeKafkaCounterWireMock("kf-hb-2", 2, "heartbeat", eqID, "heartbeat-ok", t0.Add(7*time.Minute))
	other := makeKafkaCounterWireMock("kf-other", 3, "heartbeat", otherID, "heartbeat-ok", t0.Add(7*time.Minute+time.Second))
	all := []*models.Mock{hb1, hb2, other}

	db := newWholeSetMemTestStore(1, true, time.Time{})
	db.setAll(all, nil, nil, all, true, time.Time{}, sched)

	live := []ClearIDEntry{
		{Field: "key", Value: "heartbeat"},
		{Field: "body.id", Value: liveID},
	}

	// 1. Default (no hook): correlationId 1 vs 2 hashes differently -> dedup
	// does not collapse hb1 & hb2 -> MayServe refuses liveID.
	h1Def, ok1Def := maskedMockRequestHash(hb1, extract(hb1))
	h2Def, ok2Def := maskedMockRequestHash(hb2, extract(hb2))
	if !ok1Def || !ok2Def || h1Def == h2Def {
		t.Fatalf("default hash without hook should differ on correlationId 1 vs 2: ok=(%v,%v) eq=%v", ok1Def, ok2Def, h1Def == h2Def)
	}
	if MayServe(MayServeConfig{DB: db, Kind: testKind, ShapeKey: shapeKeyFn, Extract: extract}, hb1, live) {
		t.Fatalf("default without hook: expected MayServe to refuse when correlationId prevents byte-equal dedup")
	}

	// 2. Register hook stripping only correlationId: hb1 & hb2 collapse to one
	// hash and cache key advances via reqHashGen -> liveID is served.
	prev := RegisterRequestHashPayload(testKind, stripCorrelationIDHook)
	t.Cleanup(func() {
		RegisterRequestHashPayload(testKind, prev)
	})
	h1Hook, ok1Hook := maskedMockRequestHash(hb1, extract(hb1))
	h2Hook, ok2Hook := maskedMockRequestHash(hb2, extract(hb2))
	if !ok1Hook || !ok2Hook || h1Hook != h2Hook {
		t.Fatalf("with hook: identical heartbeats differing only by correlationId must share hash: ok=(%v,%v) eq=%v", ok1Hook, ok2Hook, h1Hook == h2Hook)
	}
	if !MayServe(MayServeConfig{DB: db, Kind: testKind, ShapeKey: shapeKeyFn, Extract: extract}, hb1, live) {
		t.Fatalf("with hook: expected MayServe to serve fresh live heartbeat once correlationId-only duplicates collapse")
	}

	// 3. Real field differing (payload "order-A" vs "order-B") MUST NOT collapse
	// even with the hook registered -> repeating eqID across pauses still refuses!
	real1 := makeKafkaCounterWireMock("kf-real-1", 10, "heartbeat", eqID, "order-A", t0.Add(2*time.Minute))
	real2 := makeKafkaCounterWireMock("kf-real-2", 11, "heartbeat", eqID, "order-B", t0.Add(7*time.Minute))
	real3 := makeKafkaCounterWireMock("kf-real-3", 12, "heartbeat", otherID, "order-C", t0.Add(7*time.Minute+time.Second))
	hR1, okR1 := maskedMockRequestHash(real1, extract(real1))
	hR2, okR2 := maskedMockRequestHash(real2, extract(real2))
	if !okR1 || !okR2 || hR1 == hR2 {
		t.Fatalf("with hook: distinct real payload fields must NEVER share hash: ok=(%v,%v) eq=%v", okR1, okR2, hR1 == hR2)
	}
	dbReal := newWholeSetMemTestStore(2, true, time.Time{})
	dbReal.setAll([]*models.Mock{real1, real2, real3}, nil, nil, []*models.Mock{real1, real2, real3}, true, time.Time{}, sched)
	if MayServe(MayServeConfig{DB: dbReal, Kind: testKind, ShapeKey: shapeKeyFn, Extract: extract}, real1, live) {
		t.Fatalf("with hook: distinct real payloads repeating eqID across pauses MUST still refuse")
	}

	// 4. Empty slice or (nil, false) from hook falls back safely to default.
	RegisterRequestHashPayload(testKind, func(*models.Mock) ([]byte, bool) {
		return []byte{}, true
	})
	h1Empty, ok1Empty := maskedMockRequestHash(hb1, extract(hb1))
	h2Empty, ok2Empty := maskedMockRequestHash(hb2, extract(hb2))
	if !ok1Empty || !ok2Empty || h1Empty == h2Empty {
		t.Fatalf("empty payload from hook must fall back to default hashing (not collapse): ok=(%v,%v) eq=%v", ok1Empty, ok2Empty, h1Empty == h2Empty)
	}

	// 5. Clearing hook restores default behavior and invalidates cache.
	RegisterRequestHashPayload(testKind, nil)
	if MayServe(MayServeConfig{DB: db, Kind: testKind, ShapeKey: shapeKeyFn, Extract: extract}, hb1, live) {
		t.Fatalf("after clearing hook: expected default refusal to be restored immediately")
	}

	// 6. Concurrent register/unregister + MayServe under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if id == 0 {
					if i%2 == 0 {
						RegisterRequestHashPayload(testKind, stripCorrelationIDHook)
					} else {
						RegisterRequestHashPayload(testKind, nil)
					}
				} else {
					_ = MayServe(MayServeConfig{DB: db, Kind: testKind, ShapeKey: shapeKeyFn, Extract: extract}, hb1, live)
				}
			}
		}(g)
	}
	wg.Wait()
}
