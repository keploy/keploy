package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestMayServe_OptionalShapeKey verifies that a parser (such as ZooKeeper with
// dynamic znode paths in meta["path"]) can supply its own shape key via
// MayServeConfig.ShapeKey without changing the shared default shape key for
// any other protocol.
func TestMayServe_OptionalShapeKey(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	mkZK := func(name string, ts time.Time, path, cust string) *models.Mock {
		return &models.Mock{
			Kind: models.Kind("ZooKeeper"),
			Name: name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"op":          "getData",
					"path":        path,
					"kv:customer": cust,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}
	mP := mkZK("zk-prev", base.Add(time.Minute), "/orders/d2/cust-24567", "cust-24567")
	m1 := mkZK("zk-o1", openStart.Add(time.Second), "/orders/d2/cust-24567", "cust-24567")
	m2 := mkZK("zk-o2", openStart.Add(2*time.Second), "/orders/d2/cust-24567", "cust-24567")
	m3 := mkZK("zk-o3", openStart.Add(3*time.Second), "/orders/d2/cust-88888", "cust-88888")
	db := newMayServeTestStore(435, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)

	// Default (nil ShapeKey): meta["path"] stays raw (shared line untouched).
	cfgDefault := MayServeConfig{DB: db, Kind: models.Kind("ZooKeeper"), Extract: extractMayServeTestEntries}
	if !MayServe(cfgDefault, m1, []ClearIDEntry{{Field: "customer", Value: "cust-99999"}}) {
		t.Fatalf("default nil ShapeKey must keep meta[path] raw (separate shapes)")
	}

	// Parser-supplied ShapeKey: groups dynamic znode paths into one shape -> refuses stranger.
	cfgCustom := MayServeConfig{
		DB:      db,
		Kind:    models.Kind("ZooKeeper"),
		Extract: extractMayServeTestEntries,
		ShapeKey: func(m *models.Mock) string {
			if m == nil {
				return ""
			}
			return "zk|getData|/orders/d2/{id}"
		},
	}
	if MayServe(cfgCustom, m1, []ClearIDEntry{{Field: "customer", Value: "cust-99999"}}) {
		t.Fatalf("custom ShapeKey grouping dynamic znode paths MUST refuse stranger cust-99999")
	}
	if !MayServe(cfgCustom, m1, []ClearIDEntry{{Field: "customer", Value: "cust-24567"}}) {
		t.Fatalf("custom ShapeKey must allow recorded cust-24567")
	}
}

// TestMayServe_BareReceiptRepeatValue_HbeatTwoVsCustUUID verifies that when a
// parser opts into BareReceiptWrite (the parsers using repeat_value_rule.go:
// MySQL, Redis, ZooKeeper, Kafka start, Memcached), MayServe delegates to
// dynamicval.ClassifyRepeatValueSummary / IsAppMadePerStartValue so:
//   - two-pod-heartbeat (2 pods, each repeating its own bare UUID across start+pause) is CONFIRMED,
//   - hbeatmix (repeating pod + singleton UUID) is REFUSED,
//   - cust-UUID (prefixed non-app-made format) is REFUSED even with BareReceiptWrite=true,
//   - data-bearing answers (BareReceiptWrite=false) stay REFUSED.
func TestMayServe_BareReceiptRepeatValue_HbeatTwoVsCustUUID(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	p1 := base.Add(12 * time.Minute)
	p2 := base.Add(35 * time.Minute)
	openStart := base.Add(20 * time.Minute)
	openEnd := base.Add(30 * time.Minute)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: base.Add(5 * time.Minute), End: base.Add(10 * time.Minute)},
		{TestCase: "t2", Start: openStart, End: openEnd},
	})

	const (
		pod1UUID = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		pod2UUID = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		pod3UUID = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
		custA    = "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		custB    = "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		custC    = "cust-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
	)

	// two-pod-heartbeat: 2 pods, each repeating its own bare UUID in start + pause (0 singletons).
	hb1a := makeMayServeMock("hb-1a", base.Add(time.Second), map[string]string{"body.pod": pod1UUID, "body.req_id": "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d501"}, nil, nil)
	hb2a := makeMayServeMock("hb-2a", base.Add(2*time.Second), map[string]string{"body.pod": pod2UUID, "body.req_id": "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d502"}, nil, nil)
	hb1b := makeMayServeMock("hb-1b", p1.Add(time.Second), map[string]string{"body.pod": pod1UUID, "body.req_id": "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d503"}, nil, nil)
	hb2b := makeMayServeMock("hb-2b", p2.Add(time.Second), map[string]string{"body.pod": pod2UUID, "body.req_id": "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d504"}, nil, nil)

	dbHbeat := newMayServeTestStore(450, []*models.Mock{hb1a, hb2a, hb1b, hb2b}, nil, time.Time{}, time.Time{}, nil)
	dbHbeat.outside = true
	dbHbeat.sched = sched
	cfgBare := MayServeConfig{DB: dbHbeat, Kind: models.HTTP, Extract: extractMayServeTestEntries, BareReceiptWrite: true}
	if !MayServe(cfgBare, hb1b, []ClearIDEntry{{Field: "body.pod", Value: pod3UUID}, {Field: "body.req_id", Value: "e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b"}}) {
		t.Fatalf("two-pod-heartbeat bare-receipt heartbeat (every pod UUID >=2) MUST be confirmed")
	}
	// Non-app-made live value on two-pod-heartbeat shape stays refused.
	if MayServe(cfgBare, hb1b, []ClearIDEntry{{Field: "body.pod", Value: "stranger-acct"}, {Field: "body.req_id", Value: "e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b"}}) {
		t.Fatalf("non-app-made live value on two-pod-heartbeat shape MUST be refused")
	}
	// Data-bearing answer (BareReceiptWrite=false) stays refused.
	cfgData := MayServeConfig{DB: dbHbeat, Kind: models.HTTP, Extract: extractMayServeTestEntries, BareReceiptWrite: false}
	if MayServe(cfgData, hb1b, []ClearIDEntry{{Field: "body.pod", Value: pod3UUID}, {Field: "body.req_id", Value: "e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b"}}) {
		t.Fatalf("data-bearing answer (BareReceiptWrite=false) MUST NOT use bare-receipt repeat-value exemption")
	}

	// hbeatmix: pod1 repeats across pauses, pod2 is a singleton -> RepeatValueCustomerRef -> REFUSED.
	dbMix := newMayServeTestStore(451, []*models.Mock{hb1a, hb1b, hb2a}, nil, time.Time{}, time.Time{}, nil)
	dbMix.outside = true
	dbMix.sched = sched
	cfgMix := MayServeConfig{DB: dbMix, Kind: models.HTTP, Extract: extractMayServeTestEntries, BareReceiptWrite: true}
	if MayServe(cfgMix, hb1b, []ClearIDEntry{{Field: "body.pod", Value: pod3UUID}, {Field: "body.req_id", Value: "e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b"}}) {
		t.Fatalf("hbeatmix (singleton present) MUST remain refused even with BareReceiptWrite=true")
	}

	// cust-UUID: prefixed format fails IsAppMadePerStartValue -> REFUSED even with BareReceiptWrite=true.
	c1a := makeMayServeMock("cu-1a", base.Add(time.Second), map[string]string{"body.customer": custA}, nil, nil)
	c2a := makeMayServeMock("cu-2a", base.Add(2*time.Second), map[string]string{"body.customer": custB}, nil, nil)
	c1b := makeMayServeMock("cu-1b", p1.Add(time.Second), map[string]string{"body.customer": custA}, nil, nil)
	c2b := makeMayServeMock("cu-2b", p2.Add(time.Second), map[string]string{"body.customer": custB}, nil, nil)
	dbCust := newMayServeTestStore(452, []*models.Mock{c1a, c2a, c1b, c2b}, nil, time.Time{}, time.Time{}, nil)
	dbCust.outside = true
	dbCust.sched = sched
	cfgCust := MayServeConfig{DB: dbCust, Kind: models.HTTP, Extract: extractMayServeTestEntries, BareReceiptWrite: true}
	if MayServe(cfgCust, c1b, []ClearIDEntry{{Field: "body.customer", Value: custC}}) {
		t.Fatalf("cust-UUID stranger C MUST remain refused even when BareReceiptWrite=true and every customer repeated >=2")
	}
}
