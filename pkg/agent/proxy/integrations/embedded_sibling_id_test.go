package integrations

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func makeEmbeddedSiblingMock(name, keyVal string, extra map[string]string, ts time.Time) *models.Mock {
	md := map[string]string{"__key": keyVal}
	noise := map[string][]string{"__key": {"^.*$"}}
	keys := make([]string, 0, len(extra))
	for k, v := range extra {
		md[k] = v
		noise[k] = []string{"^.*$"}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var wire strings.Builder
	wire.WriteString("__key=")
	wire.WriteString(keyVal)
	for _, k := range keys {
		wire.WriteByte('|')
		wire.WriteString(k)
		wire.WriteByte('=')
		wire.WriteString(extra[k])
	}
	return &models.Mock{
		Kind: models.Kind("Kafka"),
		Name: name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			Metadata:         md,
			ReqBodyNoise:     noise,
			GenericRequests: []models.Payload{
				{
					Message: []models.OutputBinary{
						{Type: "utf-8", Data: wire.String()},
					},
				},
			},
		},
	}
}

func extractEmbeddedSiblingEntries(m *models.Mock) []ClearIDEntry {
	if m == nil {
		return nil
	}
	// Emit deterministic order: __key first, then body.id, body.customer, action, etc.
	order := []string{"__key", "body.id", "body.customer", "body.action"}
	out := make([]ClearIDEntry, 0, len(m.Spec.Metadata))
	seen := make(map[string]bool, len(order))
	for _, k := range order {
		if v, ok := m.Spec.Metadata[k]; ok && v != "" {
			out = append(out, ClearIDEntry{Field: k, Value: v})
			seen[k] = true
		}
	}
	for k, v := range m.Spec.Metadata {
		if !seen[k] && v != "" {
			out = append(out, ClearIDEntry{Field: k, Value: v})
		}
	}
	return out
}

// TestMayServe_EmbeddedUUIDSiblingDelegation covers embedded-UUID sibling
// delegation with all eight guards (exact wrapper equality, exact bare-ID on
// both sides, unmasked/non-user-noise companion only, Step 1 + Step 2 without
// the open-test bare-UUID skip, and multi-companion fail-closed).
func TestMayServe_EmbeddedUUIDSiblingDelegation(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	openStart := t0.Add(10 * time.Minute)
	kind := models.Kind("Kafka")
	shapeKeyFn := func(*models.Mock) string { return "produce:events" }

	uA := "550e8400-e29b-41d4-a716-446655440000"
	uB := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
	uC := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	uX := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	for _, u := range []string{uA, uB, uC, uX} {
		if !dynamicval.IsUUID(u) {
			t.Fatalf("test setup bug: %q must satisfy dynamicval.IsUUID", u)
		}
	}

	// Row 1 (FIRST): open test with cust-uA, cust-uA, cust-uB (and uA in an
	// earlier test) -> live cust-uC with companion body.customer=uC MUST be
	// refused (Step 2 runs on the sibling WITHOUT the bare-UUID skip).
	t.Run("open_test_cust_uA_uA_uB_to_uC_refused_without_bare_uuid_skip", func(t *testing.T) {
		db := newRAMOnlyEmptyRangerStore(1, false, openStart)
		earlier := makeEmbeddedSiblingMock("k-earlier-a", "cust-"+uA, map[string]string{
			"body.customer": uA,
			"body.action":   "seed",
		}, t0.Add(time.Second))
		own1 := makeEmbeddedSiblingMock("k-own-a1", "cust-"+uA, map[string]string{
			"body.customer": uA,
			"body.action":   "read",
		}, openStart.Add(time.Second))
		own2 := makeEmbeddedSiblingMock("k-own-a2", "cust-"+uA, map[string]string{
			"body.customer": uA,
			"body.action":   "update",
		}, openStart.Add(2*time.Second))
		own3 := makeEmbeddedSiblingMock("k-own-b1", "cust-"+uB, map[string]string{
			"body.customer": uB,
			"body.action":   "read",
		}, openStart.Add(3*time.Second))
		owned := []*models.Mock{own1, own2, own3}
		all := []*models.Mock{earlier, own1, own2, own3}
		db.restage(owned, []*models.Mock{earlier}, nil, false, openStart, nil)

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, own1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
			{Field: "body.action", Value: "read"},
		}) {
			t.Fatalf("open-test: expected cust-uC with repeating body.customer (uA,uA,uB + earlier uA) to be REFUSED; got served (bare-UUID skip leaked?)")
		}

		// Same row in pause mode (uA across 2 pauses, uB in pause 2 -> live uC).
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		dbPause := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		p1 := makeEmbeddedSiblingMock("k-p1-a", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("k-p2-a", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "update"}, t0.Add(7*time.Minute))
		p3 := makeEmbeddedSiblingMock("k-p2-b", "cust-"+uB, map[string]string{"body.customer": uB, "body.action": "read"}, t0.Add(7*time.Minute+time.Second))
		pauseAll := []*models.Mock{p1, p2, p3}
		dbPause.restage(nil, nil, pauseAll, true, time.Time{}, sched)

		if MayServe(MayServeConfig{
			DB:         dbPause,
			Kind:       kind,
			ShapeMocks: pauseAll,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, p1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
			{Field: "body.action", Value: "read"},
		}) {
			t.Fatalf("pause: expected cust-uC with repeating body.customer across 2 pauses to be REFUSED; got served")
		}
	})

	// Row 2: Companion field NEVER excuses a repeating wrapped key without
	// bare-receipt dedup (even when 297 byte-identical + 603 distinct carry
	// matching body.id); wrapped __key always runs its own Step 1 and Step 2.
	t.Run("companion_never_excuses_repeating_wrapped_key_open_and_pause", func(t *testing.T) {
		eqID := "a8098c1a-f86e-4da0-bd17-001122334455"
		liveID := "c9bf9e57-1685-4c89-bafb-ff5af830be8a"
		if !dynamicval.IsUUID(eqID) || !dynamicval.IsUUID(liveID) {
			t.Fatalf("test setup bug: eqID/liveID must satisfy dynamicval.IsUUID")
		}

		// Pause mode (across 2 pauses, 297 byte-identical eqID + 603 distinct).
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		dbPause := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		pauseMocks := make([]*models.Mock, 0, 900)
		for i := 0; i < 297; i++ {
			ts := t0.Add(2*time.Minute + time.Duration(i)*time.Millisecond)
			if i%2 == 1 {
				ts = t0.Add(7*time.Minute + time.Duration(i)*time.Millisecond)
			}
			pauseMocks = append(pauseMocks, makeEmbeddedSiblingMock(
				fmt.Sprintf("k-eq-%d", i), "own-"+eqID, map[string]string{"body.id": eqID}, ts,
			))
		}
		for i := 0; i < 603; i++ {
			cid := fmt.Sprintf("d290f1ee-6c54-4b01-90e6-d701748f%04x", i+1)
			ts := t0.Add(2*time.Minute + time.Duration(300+i)*time.Millisecond)
			pauseMocks = append(pauseMocks, makeEmbeddedSiblingMock(
				fmt.Sprintf("k-uniq-%d", i), "own-"+cid, map[string]string{"body.id": cid}, ts,
			))
		}
		dbPause.restage(nil, nil, pauseMocks, true, time.Time{}, sched)

		if MayServe(MayServeConfig{
			DB:         dbPause,
			Kind:       kind,
			ShapeMocks: pauseMocks,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, pauseMocks[0], []ClearIDEntry{
			{Field: "__key", Value: "own-" + liveID},
			{Field: "body.id", Value: liveID},
		}) {
			t.Fatalf("pause own-U + body.id=U without bare-receipt dedup: companion must NOT excuse; want MayServe=false")
		}

		// Open-test mode with earlier test carrying eqID too.
		dbOpen := newRAMOnlyEmptyRangerStore(1, false, openStart)
		earlier := makeEmbeddedSiblingMock("k-open-earlier", "own-"+eqID, map[string]string{"body.id": eqID}, t0.Add(time.Second))
		openMocks := make([]*models.Mock, 0, 900)
		for i := 0; i < 297; i++ {
			openMocks = append(openMocks, makeEmbeddedSiblingMock(
				fmt.Sprintf("k-oeq-%d", i), "own-"+eqID, map[string]string{"body.id": eqID},
				openStart.Add(time.Duration(i+1)*time.Millisecond),
			))
		}
		for i := 0; i < 603; i++ {
			cid := fmt.Sprintf("e390f1ee-6c54-4b01-90e6-d701748f%04x", i+1)
			openMocks = append(openMocks, makeEmbeddedSiblingMock(
				fmt.Sprintf("k-ouniq-%d", i), "own-"+cid, map[string]string{"body.id": cid},
				openStart.Add(time.Duration(300+i)*time.Millisecond),
			))
		}
		allOpen := append([]*models.Mock{earlier}, openMocks...)
		dbOpen.restage(openMocks, []*models.Mock{earlier}, nil, false, openStart, nil)

		if MayServe(MayServeConfig{
			DB:         dbOpen,
			Kind:       kind,
			ShapeMocks: allOpen,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, openMocks[0], []ClearIDEntry{
			{Field: "__key", Value: "own-" + liveID},
			{Field: "body.id", Value: liveID},
		}) {
			t.Fatalf("open-test own-U + body.id=U without bare-receipt dedup: companion must NOT excuse; want MayServe=false")
		}
	})

	// Row 3: cust-U with body.customer=U where U came from outside (Step 1
	// origin) and live carries another customer -> MUST be refused.
	t.Run("cust_u_with_body_customer_origin_from_outside_refused", func(t *testing.T) {
		db := newRAMOnlyEmptyRangerStore(1, false, openStart)
		rec := makeEmbeddedSiblingMock("k-orig-1", "cust-"+uA, map[string]string{"body.customer": uA}, openStart.Add(time.Second))
		db.restage([]*models.Mock{rec}, nil, nil, false, openStart, nil)

		ks := dynamicval.NewKnownSet()
		ks.Add(uA)
		originWrap := &originTestStoreWrap{ramOnlyEmptyRangerStore: db, origin: ks}

		if MayServe(MayServeConfig{
			DB:         originWrap,
			Kind:       kind,
			ShapeMocks: []*models.Mock{rec},
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, rec, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
		}) {
			t.Fatalf("origin cust-uA -> live cust-uC: expected REFUSED via sibling Step 1 origin; got served")
		}
	})

	// Row 4: cust-U standing ALONE (no sibling field) -> unchanged (REFUSED).
	t.Run("cust_u_alone_without_sibling_refused", func(t *testing.T) {
		db := newRAMOnlyEmptyRangerStore(1, false, openStart)
		earlier := makeEmbeddedSiblingMock("k-alone-e", "cust-"+uA, nil, t0.Add(time.Second))
		own1 := makeEmbeddedSiblingMock("k-alone-1", "cust-"+uA, map[string]string{"body.action": "a"}, openStart.Add(time.Second))
		own2 := makeEmbeddedSiblingMock("k-alone-2", "cust-"+uA, map[string]string{"body.action": "b"}, openStart.Add(2*time.Second))
		own3 := makeEmbeddedSiblingMock("k-alone-3", "cust-"+uB, map[string]string{"body.action": "a"}, openStart.Add(3*time.Second))
		owned := []*models.Mock{own1, own2, own3}
		all := []*models.Mock{earlier, own1, own2, own3}
		db.restage(owned, []*models.Mock{earlier}, nil, false, openStart, nil)

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, own1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.action", Value: "a"},
		}) {
			t.Fatalf("cust-U alone: expected REFUSED; got served")
		}
	})

	// Row 5: own-R recorded with body.id=R, live own-X with body.id=L (X != L)
	// MUST NOT delegate and MUST be refused when raw repeats.
	t.Run("own_r_recorded_live_own_x_with_body_id_l_mismatch_refused", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		p1 := makeEmbeddedSiblingMock("k-mis-1", "own-"+uA, map[string]string{"body.id": uA}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("k-mis-2", "own-"+uA, map[string]string{"body.id": uA}, t0.Add(7*time.Minute))
		p3 := makeEmbeddedSiblingMock("k-mis-3", "own-"+uB, map[string]string{"body.id": uB}, t0.Add(7*time.Minute+time.Second))
		all := []*models.Mock{p1, p2, p3}
		db.restage(nil, nil, all, true, time.Time{}, sched)

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, p1, []ClearIDEntry{
			{Field: "__key", Value: "own-" + uX},
			{Field: "body.id", Value: uC}, // X != C!
		}) {
			t.Fatalf("live own-X with body.id=C (X!=C): expected REFUSED; got served")
		}
	})

	// Row 6: Wrapper prefix/suffix mismatch (own-R vs admin-L, own-R vs own_L,
	// /a/R/b vs /a/b/L) MUST be refused.
	t.Run("wrapper_prefix_suffix_mismatch_refused", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		p1 := makeEmbeddedSiblingMock("k-wrap-1", "own-"+uA, map[string]string{"body.id": uA}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("k-wrap-2", "own-"+uA, map[string]string{"body.id": uA}, t0.Add(7*time.Minute))
		p3 := makeEmbeddedSiblingMock("k-wrap-3", "own-"+uB, map[string]string{"body.id": uB}, t0.Add(7*time.Minute+time.Second))
		all := []*models.Mock{p1, p2, p3}
		db.restage(nil, nil, all, true, time.Time{}, sched)

		for _, liveKey := range []string{"admin-" + uC, "own_" + uC, "/a/" + uC + "/b"} {
			if MayServe(MayServeConfig{
				DB:         db,
				Kind:       kind,
				ShapeMocks: all,
				ShapeKey:   shapeKeyFn,
				Extract:    extractEmbeddedSiblingEntries,
			}, p1, []ClearIDEntry{
				{Field: "__key", Value: liveKey},
				{Field: "body.id", Value: uC},
			}) {
				t.Fatalf("wrapper mismatch own-R -> %s: expected REFUSED; got served", liveKey)
			}
		}
	})

	// Row 7: Masked or user-noise sibling NEVER excuses unmasked prefixed key.
	t.Run("masked_or_user_noise_sibling_never_excuses_unmasked_key", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		p1 := makeEmbeddedSiblingMock("k-mask-1", "cust-"+uA, map[string]string{"body.customer": uA}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("k-mask-2", "cust-"+uA, map[string]string{"body.customer": uA}, t0.Add(7*time.Minute))
		p3 := makeEmbeddedSiblingMock("k-mask-3", "cust-"+uB, map[string]string{"body.customer": uB}, t0.Add(7*time.Minute+time.Second))
		all := []*models.Mock{p1, p2, p3}
		db.restage(nil, nil, all, true, time.Time{}, sched)

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
			IsUserNoisePlace: func(field string) bool {
				return field == "body.customer"
			},
		}, p1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
		}) {
			t.Fatalf("user-noise sibling body.customer must NOT excuse unmasked __key cust-uC; got served")
		}
	})

	// Row 8: Multi-companion fail-closed -- if one sibling (body.id) would allow
	// and another sibling (body.customer) refuses, refusal wins.
	t.Run("multi_companion_fail_closed_any_refusing_sibling_wins", func(t *testing.T) {
		db := newRAMOnlyEmptyRangerStore(1, false, openStart)
		// body.id is all-distinct (would allow), while body.customer repeats uA
		// across 2 non-byte-identical calls + earlier test (MUST refuse).
		earlier := makeEmbeddedSiblingMock("k-mc-e", "cust-"+uA, map[string]string{
			"body.id":       uA,
			"body.customer": uA,
			"body.action":   "seed",
		}, t0.Add(time.Second))
		own1 := makeEmbeddedSiblingMock("k-mc-1", "cust-"+uA, map[string]string{
			"body.id":       uA,
			"body.customer": uA,
			"body.action":   "read",
		}, openStart.Add(time.Second))
		own2 := makeEmbeddedSiblingMock("k-mc-2", "cust-"+uA, map[string]string{
			"body.id":       uX, // body.id does NOT repeat uA!
			"body.customer": uA, // body.customer DOES repeat uA!
			"body.action":   "update",
		}, openStart.Add(2*time.Second))
		own3 := makeEmbeddedSiblingMock("k-mc-3", "cust-"+uB, map[string]string{
			"body.id":       uB,
			"body.customer": uB,
			"body.action":   "read",
		}, openStart.Add(3*time.Second))
		owned := []*models.Mock{own1, own2, own3}
		all := []*models.Mock{earlier, own1, own2, own3}
		db.restage(owned, []*models.Mock{earlier}, nil, false, openStart, nil)

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, own1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.id", Value: uC},
			{Field: "body.customer", Value: uC},
			{Field: "body.action", Value: "read"},
		}) {
			t.Fatalf("multi-companion: body.customer refuses while body.id allows; refusal MUST win")
		}
	})

	// Row 9: Path/header embedded UUIDs -- repeating wrapped path refuses both
	// same-suffix and changed-suffix (companion never excuses).
	t.Run("path_and_header_embedded_uuid_repeating_refused_same_and_changed_suffix", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		})
		db := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		m1 := makeEmbeddedSiblingMock("k-path-1", "/orders/"+uA+"/items", map[string]string{"body.id": uA}, t0.Add(2*time.Minute))
		m2 := makeEmbeddedSiblingMock("k-path-2", "/orders/"+uA+"/items", map[string]string{"body.id": uA}, t0.Add(7*time.Minute))
		m3 := makeEmbeddedSiblingMock("k-path-3", "/orders/"+uB+"/items", map[string]string{"body.id": uB}, t0.Add(7*time.Minute+time.Second))
		all := []*models.Mock{m1, m2, m3}
		db.restage(nil, nil, all, true, time.Time{}, sched)

		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, m1, []ClearIDEntry{
			{Field: "__key", Value: "/orders/" + uC + "/items"},
			{Field: "body.id", Value: uC},
		}) {
			t.Fatalf("repeating /orders/<uuid>/items without bare-receipt dedup: companion must NOT excuse; expected MayServe=false")
		}
		if MayServe(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   shapeKeyFn,
			Extract:    extractEmbeddedSiblingEntries,
		}, m1, []ClearIDEntry{
			{Field: "__key", Value: "/orders/" + uC + "/audit"},
			{Field: "body.id", Value: uC},
		}) {
			t.Fatalf("different path suffix /audit vs /items: expected MayServe=false")
		}
	})
}

type originTestStoreWrap struct {
	*ramOnlyEmptyRangerStore
	origin *dynamicval.KnownSet
}

func (w *originTestStoreWrap) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return w.origin, false
}

// TestMayServe_EmbeddedUUIDSiblingDelegation_Step1WrappedAndSparseStep2 verifies
// that sibling delegation never bypasses Step 1 origin refusal on the wrapped
// field itself (when InboundOrigin stores only the wrapped value) and never
// bypasses Step 2 refusal on \x00raw:<field> when the companion field is sparse
// or did not deduplicate byte-identical requests.
func TestMayServe_EmbeddedUUIDSiblingDelegation_Step1WrappedAndSparseStep2(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	kind := models.Kind("Memcached")
	shapeKeyFn := func(*models.Mock) string { return "shape:sib-guard" }
	uA := "550e8400-e29b-41d4-a716-446655440000"
	uB := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
	uC := "f47ac10b-58cc-4372-a567-0e02b2c3d479"

	t.Run("step1_wrapped_inbound_origin_refuses_stranger", func(t *testing.T) {
		inIdx := dynamicval.NewKnownSet()
		inIdx.AddInbound("cust-" + uA)
		inIdx.Freeze()
		rec := makeEmbeddedSiblingMock("s1-wrap", "cust-"+uA, map[string]string{"body.customer": uA}, t0.Add(2*time.Minute))
		rec.Kind = kind
		mocks := []*models.Mock{rec}
		baseDB := newRAMOnlyEmptyRangerStore(88001, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &originTestStoreWrap{ramOnlyEmptyRangerStore: baseDB, origin: inIdx}
		if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries}, rec, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
		}) {
			t.Fatalf("wrapped InboundOrigin cust-uA -> live cust-uC MUST be refused")
		}
	})

	t.Run("step1_wrapped_inbound_pair_still_allows_paired_live", func(t *testing.T) {
		inIdx := dynamicval.NewKnownSet()
		inIdx.AddInbound("cust-" + uA)
		inIdx.AddInboundPair("cust-"+uA, "cust-"+uC)
		inIdx.Freeze()
		rec := makeEmbeddedSiblingMock("s1-wrap-pair", "cust-"+uA, map[string]string{"body.customer": uA}, t0.Add(2*time.Minute))
		rec.Kind = kind
		mocks := []*models.Mock{rec}
		baseDB := newRAMOnlyEmptyRangerStore(88002, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &originTestStoreWrap{ramOnlyEmptyRangerStore: baseDB, origin: inIdx}
		if !MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries}, rec, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
		}) {
			t.Fatalf("paired wrapped InboundOrigin cust-uA -> cust-uC MUST be allowed")
		}
	})

	t.Run("step2_sparse_companion_in_pause_refuses_stranger", func(t *testing.T) {
		p1 := makeEmbeddedSiblingMock("sp-p1", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("sp-p2", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "update"}, t0.Add(7*time.Minute))
		p3 := makeEmbeddedSiblingMock("sp-p3", "cust-"+uB, map[string]string{"body.action": "read"}, t0.Add(7*time.Minute+time.Second))
		p1.Kind, p2.Kind, p3.Kind = kind, kind, kind
		mocks := []*models.Mock{p1, p2, p3}
		baseDB := newRAMOnlyEmptyRangerStore(88003, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		if MayServe(MayServeConfig{DB: baseDB, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries}, p1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
			{Field: "body.action", Value: "read"},
		}) {
			t.Fatalf("sparse companion (p3 omits body.customer): cust-uC MUST be refused")
		}
	})

	t.Run("step2_sparse_companion_in_open_test_refuses_stranger", func(t *testing.T) {
		openStart := t0.Add(10 * time.Minute)
		earlier := makeEmbeddedSiblingMock("sp-early", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "seed"}, t0.Add(time.Second))
		o1 := makeEmbeddedSiblingMock("sp-o1", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, openStart.Add(time.Second))
		o2 := makeEmbeddedSiblingMock("sp-o2", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "update"}, openStart.Add(2*time.Second))
		o3 := makeEmbeddedSiblingMock("sp-o3", "cust-"+uB, map[string]string{"body.action": "read"}, openStart.Add(3*time.Second))
		earlier.Kind, o1.Kind, o2.Kind, o3.Kind = kind, kind, kind, kind
		owned := []*models.Mock{o1, o2, o3}
		all := []*models.Mock{earlier, o1, o2, o3}
		baseDB := newRAMOnlyEmptyRangerStore(88004, false, openStart)
		baseDB.restage(owned, []*models.Mock{earlier}, nil, false, openStart, nil)
		if MayServe(MayServeConfig{DB: baseDB, Kind: kind, ShapeMocks: all, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries}, o1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.customer", Value: uC},
			{Field: "body.action", Value: "read"},
		}) {
			t.Fatalf("sparse companion in open test: cust-uC MUST be refused")
		}
	})

	t.Run("mismatched_companion_with_byte_identical_pair_pause_refuses", func(t *testing.T) {
		uX := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		p1 := makeEmbeddedSiblingMock("mm-p1", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("mm-p2", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, t0.Add(2*time.Minute+time.Millisecond))
		p3 := makeEmbeddedSiblingMock("mm-p3", "cust-"+uA, map[string]string{"body.customer": uX, "body.action": "update"}, t0.Add(7*time.Minute))
		p4 := makeEmbeddedSiblingMock("mm-p4", "cust-"+uB, map[string]string{"body.customer": uB, "body.action": "read"}, t0.Add(7*time.Minute+time.Second))
		p1.Kind, p2.Kind, p3.Kind, p4.Kind = kind, kind, kind, kind
		mocks := []*models.Mock{p1, p2, p3, p4}
		baseDB := newRAMOnlyEmptyRangerStore(88005, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		for _, bare := range []bool{false, true} {
			if MayServe(MayServeConfig{DB: baseDB, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries, BareReceiptWrite: bare}, p1, []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			}) {
				t.Fatalf("mismatched companion w/ byte-identical pair (bare=%v): cust-uC MUST be refused", bare)
			}
		}
	})

	t.Run("sparse_companion_bare_receipt_write_refuses", func(t *testing.T) {
		p1 := makeEmbeddedSiblingMock("sb-p1", "cust-"+uA, map[string]string{"body.id": uA, "body.action": "read"}, t0.Add(2*time.Minute))
		p2 := makeEmbeddedSiblingMock("sb-p2", "cust-"+uA, map[string]string{"body.id": uA, "body.action": "update"}, t0.Add(7*time.Minute))
		p3 := makeEmbeddedSiblingMock("sb-p3", "cust-"+uB, map[string]string{"body.action": "read"}, t0.Add(7*time.Minute+time.Second))
		p1.Kind, p2.Kind, p3.Kind = kind, kind, kind
		mocks := []*models.Mock{p1, p2, p3}
		baseDB := newRAMOnlyEmptyRangerStore(88006, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		if MayServe(MayServeConfig{DB: baseDB, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries, BareReceiptWrite: true}, p1, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.id", Value: uC},
			{Field: "body.action", Value: "read"},
		}) {
			t.Fatalf("sparse companion with BareReceiptWrite=true: cust-uC MUST be refused")
		}
	})

	t.Run("step1_rotated_credential_companion_never_bypasses_unpaired_wrapped_origin", func(t *testing.T) {
		inIdx := dynamicval.NewKnownSet()
		inIdx.AddInbound("cust-" + uA)
		inIdx.AddTokenAnswer("POST /oauth/token", uA)
		inIdx.AddTokenAnswer("POST /oauth/token", uC)
		inIdx.Freeze()
		rec := makeEmbeddedSiblingMock("s1-rot-comp", "cust-"+uA, map[string]string{"body.access_token": uA}, t0.Add(2*time.Minute))
		rec.Kind = kind
		mocks := []*models.Mock{rec}
		baseDB := newRAMOnlyEmptyRangerStore(88007, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &originTestStoreWrap{ramOnlyEmptyRangerStore: baseDB, origin: inIdx}
		if MayServe(MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extractEmbeddedSiblingEntries}, rec, []ClearIDEntry{
			{Field: "__key", Value: "cust-" + uC},
			{Field: "body.access_token", Value: uC},
		}) {
			t.Fatalf("rotated credential companion body.access_token MUST NOT bypass unpaired wrapped InboundOrigin cust-uA -> cust-uC")
		}
	})

	t.Run("inside_test_byte_identical_A_A_B_refuses_C", func(t *testing.T) {
		openStart := t0.Add(10 * time.Minute)
		earlier := makeEmbeddedSiblingMock("it-early", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, t0.Add(time.Second))
		o1 := makeEmbeddedSiblingMock("it-o1", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, openStart.Add(time.Second))
		o2 := makeEmbeddedSiblingMock("it-o2", "cust-"+uA, map[string]string{"body.customer": uA, "body.action": "read"}, openStart.Add(2*time.Second))
		o3 := makeEmbeddedSiblingMock("it-o3", "cust-"+uB, map[string]string{"body.customer": uB, "body.action": "read"}, openStart.Add(3*time.Second))
		earlier.Kind, o1.Kind, o2.Kind, o3.Kind = kind, kind, kind, kind
		owned := []*models.Mock{o1, o2, o3}
		all := []*models.Mock{earlier, o1, o2, o3}
		for _, bare := range []bool{false, true} {
			gen := uint64(88008)
			if bare {
				gen = 88009
			}
			baseDB := newRAMOnlyEmptyRangerStore(gen, false, openStart)
			baseDB.restage(owned, []*models.Mock{earlier}, nil, false, openStart, nil)
			if MayServe(MayServeConfig{
				DB:               baseDB,
				Kind:             kind,
				ShapeMocks:       all,
				ShapeKey:         shapeKeyFn,
				Extract:          extractEmbeddedSiblingEntries,
				BareReceiptWrite: bare,
			}, o1, []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			}) {
				t.Fatalf("inside-test byte-identical A, A, B -> live C (bare=%v): MUST be refused", bare)
			}
		}
	})
}
