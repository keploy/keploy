package integrations

import (
	"sort"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type pinOne1722InboundStore struct {
	*ramOnlyEmptyRangerStore
	inIdx *dynamicval.KnownSet
}

func (s *pinOne1722InboundStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inIdx, false
}

func makePinOne1722Mock(name, keyVal string, extra map[string]string, ts time.Time) *models.Mock {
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

func extractPinOne1722Entries(m *models.Mock) []ClearIDEntry {
	if m == nil {
		return nil
	}
	out := make([]ClearIDEntry, 0, len(m.Spec.Metadata))
	if v, ok := m.Spec.Metadata["__key"]; ok {
		out = append(out, ClearIDEntry{Field: "__key", Value: v})
	}
	keys := make([]string, 0, len(m.Spec.Metadata))
	for k := range m.Spec.Metadata {
		if k == "__key" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, ClearIDEntry{Field: k, Value: m.Spec.Metadata[k]})
	}
	return out
}

// TestPinOne_EvalEmbeddedSiblingID is the table test covering every
// evalEmbeddedSiblingID / wrapped-field counter-example from the review:
//   - B1 (pause, open-test, multi-value live, 2-identical-single-customer):
//     dedupComplete / companion state must NEVER suppress the wrapped field's
//     own Step 2 refusal.
//   - B2 (BareReceiptWrite=true sparse companion): isRepeatValueAppMadePerStart
//     on a companion field must NEVER suppress the wrapped field's own Step 2.
//   - B3 (Step 1 wrapped InboundOrigin): a companion field matching Step 1 must
//     NEVER skip the wrapped field's own Step 1 origin check.
//   - Refuse-only invariant: evalEmbeddedSiblingID may still REFUSE when the
//     companion field itself repeats across pauses/tests.
func TestPinOne_EvalEmbeddedSiblingID(t *testing.T) {
	uA := "550e8400-e29b-41d4-a716-446655440000"
	uB := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
	uX := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	uC := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	for _, u := range []string{uA, uB, uX, uC} {
		if !dynamicval.IsUUID(u) {
			t.Fatalf("setup bug: %q must satisfy dynamicval.IsUUID", u)
		}
	}

	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	kind := models.Kind("Kafka")

	type mockRow struct {
		name  string
		key   string
		extra map[string]string
		ts    time.Time
		owned bool
		prior bool
	}
	rows := []struct {
		name             string
		gen              uint64
		outside          bool
		openStart        time.Time
		bareReceiptModes []bool
		shapeKey         string
		mocks            []mockRow
		candIdx          int
		live             []ClearIDEntry
		setupInbound     func(*dynamicval.KnownSet)
		wantAllowed      bool
	}{
		{
			name:             "B1a_pause_mismatched_companion_with_identical_pair",
			gen:              91001,
			outside:          true,
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b1a",
			mocks: []mockRow{
				{name: "b1a-p1", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(2 * time.Minute)},
				{name: "b1a-p2", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(2*time.Minute + time.Millisecond)},
				{name: "b1a-p3", key: "cust-" + uA, extra: map[string]string{"body.customer": uX, "body.action": "update"}, ts: t0.Add(7 * time.Minute)},
				{name: "b1a-p4", key: "cust-" + uB, extra: map[string]string{"body.customer": uB, "body.action": "read"}, ts: t0.Add(7*time.Minute + time.Second)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B1b_open_test_mismatched_companion_with_identical_pair",
			gen:              91002,
			outside:          false,
			openStart:        t0.Add(5 * time.Minute),
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b1b",
			mocks: []mockRow{
				{name: "b1b-earlier", key: "cust-" + uA, extra: map[string]string{"body.customer": uX, "body.action": "seed"}, ts: t0.Add(time.Second), prior: true},
				{name: "b1b-o1", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(5*time.Minute + time.Second), owned: true},
				{name: "b1b-o2", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(5*time.Minute + 2*time.Second), owned: true},
				{name: "b1b-o3", key: "cust-" + uA, extra: map[string]string{"body.customer": uX, "body.action": "update"}, ts: t0.Add(5*time.Minute + 3*time.Second), owned: true},
				{name: "b1b-o4", key: "cust-" + uB, extra: map[string]string{"body.customer": uB, "body.action": "read"}, ts: t0.Add(5*time.Minute + 4*time.Second), owned: true},
			},
			candIdx: 1,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B1c_pause_multi_value_live_companion_with_identical_pair",
			gen:              91003,
			outside:          true,
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b1c",
			mocks: []mockRow{
				{name: "b1c-p1", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(2 * time.Minute)},
				{name: "b1c-p2", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(2*time.Minute + time.Millisecond)},
				{name: "b1c-p3", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "update"}, ts: t0.Add(7 * time.Minute)},
				{name: "b1c-p4", key: "cust-" + uB, extra: map[string]string{"body.customer": uB, "body.action": "read"}, ts: t0.Add(7*time.Minute + time.Second)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.customer", Value: uA},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B1d_pause_two_identical_customer_plus_distinct_across_pauses_read",
			gen:              91004,
			outside:          true,
			bareReceiptModes: []bool{false},
			shapeKey:         "pinone:b1d",
			mocks: []mockRow{
				{name: "b1d-p1", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(2 * time.Minute)},
				{name: "b1d-p2", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(7 * time.Minute)},
				{name: "b1d-p3", key: "cust-" + uB, extra: map[string]string{"body.customer": uB, "body.action": "read"}, ts: t0.Add(7*time.Minute + time.Second)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B1e_open_test_identical_AAB_recorded_C_live_refused",
			gen:              91009,
			outside:          false,
			openStart:        t0.Add(5 * time.Minute),
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b1e",
			mocks: []mockRow{
				{name: "b1e-earlier", key: "cust-" + uB, extra: map[string]string{"body.customer": uB, "body.action": "seed"}, ts: t0.Add(time.Second), prior: true},
				{name: "b1e-o1", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(5*time.Minute + time.Second), owned: true},
				{name: "b1e-o2", key: "cust-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(5*time.Minute + 2*time.Second), owned: true},
				{name: "b1e-o3", key: "cust-" + uB, extra: map[string]string{"body.customer": uB, "body.action": "read"}, ts: t0.Add(5*time.Minute + 3*time.Second), owned: true},
			},
			candIdx: 1,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B1f_open_test_identical_AAB_wrapped_only_C_live_refused",
			gen:              91010,
			outside:          false,
			openStart:        t0.Add(5 * time.Minute),
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b1f",
			mocks: []mockRow{
				{name: "b1f-earlier", key: "cust-" + uB, extra: map[string]string{"body.action": "seed"}, ts: t0.Add(time.Second), prior: true},
				{name: "b1f-o1", key: "cust-" + uA, extra: map[string]string{"body.action": "read"}, ts: t0.Add(5*time.Minute + time.Second), owned: true},
				{name: "b1f-o2", key: "cust-" + uA, extra: map[string]string{"body.action": "read"}, ts: t0.Add(5*time.Minute + 2*time.Second), owned: true},
				{name: "b1f-o3", key: "cust-" + uB, extra: map[string]string{"body.action": "read"}, ts: t0.Add(5*time.Minute + 3*time.Second), owned: true},
			},
			candIdx: 1,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B2a_sparse_companion_3mock_mirror",
			gen:              91005,
			outside:          true,
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b2a",
			mocks: []mockRow{
				{name: "b2a-p1", key: "cust-" + uA, extra: map[string]string{"body.id": uA, "body.action": "read"}, ts: t0.Add(2 * time.Minute)},
				{name: "b2a-p2", key: "cust-" + uA, extra: map[string]string{"body.id": uA, "body.action": "update"}, ts: t0.Add(7 * time.Minute)},
				{name: "b2a-p3", key: "cust-" + uB, extra: map[string]string{"body.action": "read"}, ts: t0.Add(7*time.Minute + time.Second)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.id", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B2b_sparse_companion_appmade_two_repeating_uuids",
			gen:              91008,
			outside:          true,
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b2b",
			mocks: []mockRow{
				{name: "b2b-p1", key: "cust-" + uA, extra: map[string]string{"body.id": uA, "body.action": "read"}, ts: t0.Add(2 * time.Minute)},
				{name: "b2b-p2", key: "cust-" + uA, extra: map[string]string{"body.id": uA, "body.action": "update"}, ts: t0.Add(7 * time.Minute)},
				{name: "b2b-p3", key: "cust-" + uB, extra: map[string]string{"body.action": "read"}, ts: t0.Add(7*time.Minute + time.Second)},
				{name: "b2b-p4", key: "cust-" + uX, extra: map[string]string{"body.id": uX, "body.action": "read"}, ts: t0.Add(2*time.Minute + time.Second)},
				{name: "b2b-p5", key: "cust-" + uX, extra: map[string]string{"body.id": uX, "body.action": "update"}, ts: t0.Add(7*time.Minute + 2*time.Second)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.id", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
		{
			name:             "B3_step1_wrapped_inbound_origin_not_bypassed_by_rotated_token_companion",
			gen:              91006,
			outside:          true,
			bareReceiptModes: []bool{false, true},
			shapeKey:         "pinone:b3",
			mocks: []mockRow{
				{name: "b3-m1", key: "cust-" + uA, extra: map[string]string{"body.token": uA}, ts: t0.Add(2 * time.Minute)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "cust-" + uC},
				{Field: "body.token", Value: uC},
			},
			setupInbound: func(in *dynamicval.KnownSet) {
				in.AddInbound("cust-" + uA)
				in.AddTokenAnswer("http:POST:auth.example.com:/oauth/token", uA)
				in.AddTokenAnswer("http:POST:auth.example.com:/oauth/token", uC)
			},
			wantAllowed: false,
		},
		{
			name:             "refuse_only_companion_still_refuses_when_wrapped_unique",
			gen:              91007,
			outside:          true,
			bareReceiptModes: []bool{false},
			shapeKey:         "pinone:refuse-only",
			mocks: []mockRow{
				{name: "ro-p1", key: "req-" + uA, extra: map[string]string{"body.customer": uA, "body.action": "read"}, ts: t0.Add(2 * time.Minute)},
				{name: "ro-p2", key: "req-" + uB, extra: map[string]string{"body.customer": uA, "body.action": "update"}, ts: t0.Add(7 * time.Minute)},
				{name: "ro-p3", key: "req-" + uX, extra: map[string]string{"body.customer": uB, "body.action": "read"}, ts: t0.Add(7*time.Minute + time.Second)},
			},
			candIdx: 0,
			live: []ClearIDEntry{
				{Field: "__key", Value: "req-" + uC},
				{Field: "body.customer", Value: uC},
				{Field: "body.action", Value: "read"},
			},
			wantAllowed: false,
		},
	}

	for _, tc := range rows {
		for _, bare := range tc.bareReceiptModes {
			modeLabel := "bare_receipt_false"
			if bare {
				modeLabel = "bare_receipt_true"
			}
			t.Run(tc.name+"/"+modeLabel, func(t *testing.T) {
				all := make([]*models.Mock, 0, len(tc.mocks))
				var owned, prior, outside []*models.Mock
				for _, mr := range tc.mocks {
					m := makePinOne1722Mock(mr.name, mr.key, mr.extra, mr.ts)
					m.Kind = kind
					all = append(all, m)
					switch {
					case mr.owned:
						owned = append(owned, m)
					case mr.prior:
						prior = append(prior, m)
					default:
						outside = append(outside, m)
					}
				}
				gen := tc.gen
				if bare {
					gen += 1000
				}
				baseDB := newRAMOnlyEmptyRangerStore(gen, tc.outside, tc.openStart)
				if tc.outside {
					baseDB.restage(nil, nil, outside, true, time.Time{}, sched)
				} else {
					baseDB.restage(owned, prior, nil, false, tc.openStart, sched)
				}
				var db MockMemDb = baseDB
				if tc.setupInbound != nil {
					inIdx := dynamicval.NewKnownSet()
					tc.setupInbound(inIdx)
					inIdx.Freeze()
					db = &pinOne1722InboundStore{ramOnlyEmptyRangerStore: baseDB, inIdx: inIdx}
				}
				got := MayServe(MayServeConfig{
					DB:               db,
					Kind:             kind,
					ShapeMocks:       all,
					ShapeKey:         func(*models.Mock) string { return tc.shapeKey },
					Extract:          extractPinOne1722Entries,
					BareReceiptWrite: bare,
				}, all[tc.candIdx], tc.live)
				if got != tc.wantAllowed {
					t.Fatalf("%s (%s): MayServe got %v, want %v", tc.name, modeLabel, got, tc.wantAllowed)
				}
			})
		}
	}
}
