package integrations

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestOpenOwnShapesCache_6DParity_UUIDsAndShapeKey verifies cached vs uncached
// parity for Commit 6D additions to openOwnShapesCache:
//   - raw-prefixed UUID keys (cust-<uuid>, req-<uuid>, bare UUID, K8s pods)
//   - custom MayServeConfig.ShapeKey / SetShapeKey (shapeKeyPC isolation across
//     two distinct shape-key functions on the same store)
//   - multi-write batch recordings (:1185) and concurrent callers + restages.
func TestOpenOwnShapesCache_6DParity_UUIDsAndShapeKey(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	const (
		uA1 = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		uA2 = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		uB1 = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
		uC1 = "d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f8a"
	)

	extractBatch := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		var out []ClearIDEntry
		if c := m.Spec.Metadata["kv:body.customer"]; c != "" {
			out = append(out, ClearIDEntry{Field: "body.customer", Value: c})
		}
		if c2 := m.Spec.Metadata["kv:body.customer2"]; c2 != "" {
			out = append(out, ClearIDEntry{Field: "body.customer", Value: c2})
		}
		if r := m.Spec.Metadata["kv:body.req_id"]; r != "" {
			out = append(out, ClearIDEntry{Field: "body.req_id", Value: r})
		}
		return out
	}

	shapeKeyByRoute := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "route:" + m.Spec.Metadata["route"]
	}
	shapeKeyByOp := func(m *models.Mock) string {
		if m == nil {
			return ""
		}
		return "op:" + m.Spec.Metadata["op_group"]
	}

	type liveCase struct {
		name string
		ents []ClearIDEntry
	}

	rng := rand.New(rand.NewSource(2026123064))
	custPool := []string{
		"cust-" + uA1,
		"cust-" + uB1,
		"cust-" + uC1,
		"vip-" + uC1,
		"req-" + uA1,
		"req-" + uB1,
		"req-" + uC1,
		"web-6b8d2f4g9h-z7w4n",
		"web-9f4e3d2c1b-m8n9p",
		uA1,
		uA2,
		uB1,
		uC1,
		"cust-99999",
	}

	for round := 0; round < 16; round++ {
		var all []*models.Mock
		var own []*models.Mock

		// Earlier test recordings before openStart.
		for i := 0; i < 6; i++ {
			route := fmt.Sprintf("/r%d", i%2)
			opGroup := fmt.Sprintf("g%d", i%3)
			cVal := custPool[rng.Intn(len(custPool))]
			m := makeMayServeMock(
				fmt.Sprintf("prev-%d-%d", round, i),
				base.Add(time.Duration(i+1)*time.Second),
				map[string]string{
					"body.customer": cVal,
					"body.req_id":   fmt.Sprintf("e5f6a7b8-c9d0-4e1f-9a2b-%012x", 0x10a000+round*100+i),
				},
				map[string]string{"route": route, "op_group": opGroup},
				nil,
			)
			all = append(all, m)
		}

		// Open-test own recordings (including occasional multi-write batch mock).
		for i := 0; i < 10; i++ {
			route := fmt.Sprintf("/r%d", i%2)
			opGroup := fmt.Sprintf("g%d", i%3)
			kv := map[string]string{
				"body.customer": custPool[rng.Intn(len(custPool))],
				"body.req_id":   fmt.Sprintf("f6a7b8c9-d0e1-4f2a-8b3c-%012x", 0x20b000+round*100+i),
			}
			if i%4 == 0 {
				kv["body.customer2"] = custPool[rng.Intn(len(custPool))]
			}
			m := makeMayServeMock(
				fmt.Sprintf("own-%d-%d", round, i),
				openStart.Add(time.Duration(i+1)*time.Second),
				kv,
				map[string]string{"route": route, "op_group": opGroup},
				nil,
			)
			all = append(all, m)
			own = append(own, m)
		}

		cachedDB := newMayServeTestStore(uint64(7000+round), all, own, openStart, openEnd, nil)
		// Uncached counterpart refuses Keep so openOwnShapesCache is never used.
		uncachedDB := &noKeepMayServeStore{mayServeTestStore: newMayServeTestStore(uint64(7100+round), all, own, openStart, openEnd, nil)}

		shapeFns := []struct {
			name string
			fn   func(*models.Mock) string
		}{
			{name: "default", fn: nil},
			{name: "route", fn: shapeKeyByRoute},
			{name: "op_group", fn: shapeKeyByOp},
		}

		lives := []liveCase{
			{name: "custC", ents: []ClearIDEntry{{Field: "body.customer", Value: "cust-" + uC1}, {Field: "body.req_id", Value: uA2}}},
			{name: "vipC", ents: []ClearIDEntry{{Field: "body.customer", Value: "vip-" + uC1}, {Field: "body.req_id", Value: uA2}}},
			{name: "nonUUID", ents: []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}, {Field: "body.req_id", Value: uA2}}},
			{name: "k8sPod", ents: []ClearIDEntry{{Field: "body.customer", Value: "web-7c6d5e4f3a-k2m3n"}, {Field: "body.req_id", Value: uA2}}},
			{name: "bareUUID", ents: []ClearIDEntry{{Field: "body.customer", Value: uC1}, {Field: "body.req_id", Value: uA2}}},
		}

		for _, sf := range shapeFns {
			cfgCached := MayServeConfig{DB: cachedDB, Kind: models.HTTP, Extract: extractBatch, ShapeKey: sf.fn}
			cfgUncached := MayServeConfig{DB: uncachedDB, Kind: models.HTTP, Extract: extractBatch, ShapeKey: sf.fn}
			for _, cand := range own[:4] {
				for _, lc := range lives {
					gotCached := MayServe(cfgCached, cand, lc.ents)
					gotUncached := MayServe(cfgUncached, cand, lc.ents)
					if gotCached != gotUncached {
						t.Fatalf("round=%d shape=%s cand=%s live=%s: cached=%v != uncached=%v",
							round, sf.name, cand.Name, lc.name, gotCached, gotUncached)
					}
				}
			}
		}
	}

	// Concurrent callers across both ShapeKey functions + concurrent restages under -race.
	t.Run("concurrent_shapeKey_and_restage_race", func(t *testing.T) {
		mPrev := makeMayServeMock("race-prev", base.Add(time.Second), map[string]string{"body.customer": "cust-" + uA1}, map[string]string{"route": "/r0", "op_group": "g0"}, nil)
		m1 := makeMayServeMock("race-1", openStart.Add(time.Second), map[string]string{"body.customer": "cust-" + uA1}, map[string]string{"route": "/r0", "op_group": "g0"}, nil)
		m2 := makeMayServeMock("race-2", openStart.Add(2*time.Second), map[string]string{"body.customer": "cust-" + uA1}, map[string]string{"route": "/r0", "op_group": "g0"}, nil)
		m3 := makeMayServeMock("race-3", openStart.Add(3*time.Second), map[string]string{"body.customer": "cust-" + uB1}, map[string]string{"route": "/r0", "op_group": "g1"}, nil)
		all := []*models.Mock{mPrev, m1, m2, m3}
		own := []*models.Mock{m1, m2, m3}
		db := newMayServeTestStore(7500, all, own, openStart, openEnd, nil)
		liveC := []ClearIDEntry{{Field: "body.customer", Value: "cust-" + uC1}}

		// Under shapeKeyByRoute all 3 own mocks share /r0 -> C refused; under shapeKeyByOp g0 has only cust-uA1 -> C served.
		if MayServe(MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractBatch, ShapeKey: shapeKeyByRoute}, m1, liveC) {
			t.Fatalf("shapeKeyByRoute: custC must be refused when /r0 has repeating custA + custB")
		}
		if !MayServe(MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractBatch, ShapeKey: shapeKeyByOp}, m1, liveC) {
			t.Fatalf("shapeKeyByOp: custC must be served when g0 has only custA (shapeKeyPC cache isolation)")
		}

		var wg sync.WaitGroup
		var stop atomic.Bool
		for g := 0; g < 8; g++ {
			sk := shapeKeyByRoute
			if g%2 == 1 {
				sk = shapeKeyByOp
			}
			wg.Add(1)
			go func(fn func(*models.Mock) string) {
				defer wg.Done()
				cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractBatch, ShapeKey: fn}
				for !stop.Load() {
					_ = MayServe(cfg, m1, liveC)
				}
			}(sk)
		}
		for r := 0; r < 6; r++ {
			db.triggerRestage(uint64(7501+r), all, own, map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true}, nil)
		}
		stop.Store(true)
		wg.Wait()
	})
}

type noKeepMayServeStore struct {
	*mayServeTestStore
}

func (s *noKeepMayServeStore) Keep(slot any, init func() any) (any, bool) {
	if _, isOpenOwn := slot.(openOwnShapesCacheSlot); isOpenOwn {
		return nil, false
	}
	return s.mayServeTestStore.Keep(slot, init)
}
