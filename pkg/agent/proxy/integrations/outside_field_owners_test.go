package integrations

import (
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestFilterOutsideFieldOwners_Table(t *testing.T) {
	type recCand struct {
		name   string
		fields map[string]string
	}

	raw16A := string([]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	raw16B := string([]byte{0xff, 0xee, 0xdd, 0xcc, 0xbb, 0xaa, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22, 0x11, 0x00})

	const (
		uuidA    = "11111111-1111-4111-8111-111111111111"
		uuidB    = "22222222-2222-4222-8222-222222222222"
		uuidNew  = "99999999-9999-4999-8999-999999999999"
		hexA     = "0a1b2c3d4e5f60718293a4b5"
		hexB     = "f0e1d2c3b4a5968778695a4b"
		recTimeA = "2026-12-26T10:00:00Z"
		recTimeB = "2026-12-26T10:01:00Z"
	)

	cases := []struct {
		name       string
		cands      []recCand
		liveFields map[string]string
		exempt     func(string) bool
		wantFits   []bool
	}{
		{
			name: "partition_1_2",
			cands: []recCand{
				{name: "p1", fields: map[string]string{"partition": "1", "ts": recTimeA}},
				{name: "p2", fields: map[string]string{"partition": "2", "ts": recTimeB}},
			},
			liveFields: map[string]string{"partition": "2", "ts": "2026-12-27T10:01:00Z"},
			exempt:     func(p string) bool { return p == "ts" },
			wantFits:   []bool{false, true},
		},
		{
			name: "constant_uuid",
			cands: []recCand{
				{name: "tA", fields: map[string]string{"tenant_id": uuidA, "ts": recTimeA}},
				{name: "tB", fields: map[string]string{"tenant_id": uuidB, "ts": recTimeB}},
			},
			liveFields: map[string]string{"tenant_id": uuidA, "ts": "2026-12-27T10:00:00Z"},
			exempt:     func(p string) bool { return p == "ts" },
			wantFits:   []bool{true, false},
		},
		{
			name: "hex_id",
			cands: []recCand{
				{name: "hA", fields: map[string]string{"shard_hex": hexA}},
				{name: "hB", fields: map[string]string{"shard_hex": hexB}},
			},
			liveFields: map[string]string{"shard_hex": hexB},
			wantFits:   []bool{false, true},
		},
		{
			name: "raw_16_bytes",
			cands: []recCand{
				{name: "bA", fields: map[string]string{"digest": raw16A}},
				{name: "bB", fields: map[string]string{"digest": raw16B}},
			},
			liveFields: map[string]string{"digest": raw16B},
			wantFits:   []bool{false, true},
		},
		{
			name: "plain_word",
			cands: []recCand{
				{name: "wA", fields: map[string]string{"worker": "mailer", "seq": "1"}},
				{name: "wB", fields: map[string]string{"worker": "billing", "seq": "2"}},
			},
			liveFields: map[string]string{"worker": "mailer", "seq": "99"},
			wantFits:   []bool{true, false},
		},
		{
			name: "moved_time_exempt_even_on_coincident_value",
			cands: []recCand{
				{name: "m1", fields: map[string]string{"worker": "mailer", "ts": recTimeA}},
				{name: "m2", fields: map[string]string{"worker": "mailer", "ts": recTimeB}},
			},
			liveFields: map[string]string{"worker": "mailer", "ts": recTimeA},
			exempt:     func(p string) bool { return p == "ts" },
			wantFits:   []bool{true, true},
		},
		{
			name: "new_id_nobody_has_does_not_exclude",
			cands: []recCand{
				{name: "j1", fields: map[string]string{"job_id": uuidA}},
				{name: "j2", fields: map[string]string{"job_id": uuidB}},
			},
			liveFields: map[string]string{"job_id": uuidNew},
			wantFits:   []bool{true, true},
		},
		{
			name: "marked_field_exempt_does_not_exclude",
			cands: []recCand{
				{name: "mk1", fields: map[string]string{"trace_id": "trace-1", "worker": "mailer"}},
				{name: "mk2", fields: map[string]string{"trace_id": "trace-2", "worker": "mailer"}},
			},
			liveFields: map[string]string{"trace_id": "trace-1", "worker": "mailer"},
			exempt:     func(p string) bool { return p == "trace_id" },
			wantFits:   []bool{true, true},
		},
		{
			name: "receipt_field_exempt_does_not_exclude",
			cands: []recCand{
				{name: "rc1", fields: map[string]string{"etag": "v1", "key": "cfg"}},
				{name: "rc2", fields: map[string]string{"etag": "v2", "key": "cfg"}},
			},
			liveFields: map[string]string{"etag": "v1", "key": "cfg"},
			exempt:     func(p string) bool { return p == "etag" },
			wantFits:   []bool{true, true},
		},
		{
			name: "value_equal_in_two_recordings_both_fit_third_excluded",
			cands: []recCand{
				{name: "a1", fields: map[string]string{"partition": "1", "seq": "10"}},
				{name: "b1", fields: map[string]string{"partition": "2", "seq": "11"}},
				{name: "a2", fields: map[string]string{"partition": "1", "seq": "12"}},
			},
			liveFields: map[string]string{"partition": "1", "seq": "99"},
			wantFits:   []bool{true, false, true},
		},
		{
			name: "single_candidate_always_fits",
			cands: []recCand{
				{name: "only", fields: map[string]string{"partition": "1"}},
			},
			liveFields: map[string]string{"partition": "2"},
			wantFits:   []bool{true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			readCounts := make([]int, len(tc.cands))
			byName := make(map[string]int, len(tc.cands))
			for i, c := range tc.cands {
				byName[c.name] = i
			}
			got := FilterOutsideFieldOwners(
				tc.cands,
				func(c recCand) map[string]string {
					readCounts[byName[c.name]]++
					return c.fields
				},
				tc.liveFields,
				tc.exempt,
			)
			if !slices.Equal(got, tc.wantFits) {
				t.Fatalf("FilterOutsideFieldOwners(%s) = %v, want %v", tc.name, got, tc.wantFits)
			}
			maxExpectedReads := 1
			if len(tc.cands) <= 1 {
				maxExpectedReads = 0
			}
			for i, cnt := range readCounts {
				if cnt > maxExpectedReads {
					t.Fatalf("candidate %d (%s) fieldsOf called %d times, want <= %d", i, tc.cands[i].name, cnt, maxExpectedReads)
				}
			}
		})
	}
}

func TestFilterOutsideFieldOwners_OrderBAAB_WithDecideOutsideChangedCall(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	const (
		uuidA = "aaaaaaaa-1111-4111-8111-111111111111"
		uuidB = "bbbbbbbb-2222-4222-8222-222222222222"
	)

	type stagedRec struct {
		mk     *models.Mock
		fields map[string]string
	}

	for _, mode := range []struct {
		name  string
		key   string
		valA  string
		valB  string
		shape string
	}{
		{name: "partition_1_2", key: "partition", valA: "1", valB: "2", shape: "twoid:part"},
		{name: "constant_uuid", key: "tenant_id", valA: uuidA, valB: uuidB, shape: "twoid:uuid"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			db := newStubOutsideWriteDB(sched, 0, true, true)
			cohort := []stagedRec{
				{
					mk:     makeKindDataMock(mode.name+"-a1", base.Add(1*time.Second), `{"worker":"A","n":1}`),
					fields: map[string]string{mode.key: mode.valA, "ts": base.Add(1 * time.Second).Format(time.RFC3339), "seq": "1"},
				},
				{
					mk:     makeKindDataMock(mode.name+"-b1", base.Add(2*time.Second), `{"worker":"B","n":1}`),
					fields: map[string]string{mode.key: mode.valB, "ts": base.Add(2 * time.Second).Format(time.RFC3339), "seq": "2"},
				},
				{
					mk:     makeKindDataMock(mode.name+"-a2", base.Add(3*time.Second), `{"worker":"A","n":2}`),
					fields: map[string]string{mode.key: mode.valA, "ts": base.Add(3 * time.Second).Format(time.RFC3339), "seq": "3"},
				},
				{
					mk:     makeKindDataMock(mode.name+"-b2", base.Add(4*time.Second), `{"worker":"B","n":2}`),
					fields: map[string]string{mode.key: mode.valB, "ts": base.Add(4 * time.Second).Format(time.RFC3339), "seq": "4"},
				},
			}
			used := make(map[string]bool)

			// Call order: B, A, A, B (plus 1 extra A and 1 extra B that must refuse).
			steps := []struct {
				val      string
				wantMock string
				wantRef  bool
			}{
				{val: mode.valB, wantMock: mode.name + "-b1"},
				{val: mode.valA, wantMock: mode.name + "-a1"},
				{val: mode.valA, wantMock: mode.name + "-a2"},
				{val: mode.valB, wantMock: mode.name + "-b2"},
				{val: mode.valA, wantRef: true},
				{val: mode.valB, wantRef: true},
			}

			for stepIdx, st := range steps {
				reads := make(map[string]int, len(cohort))
				live := map[string]string{
					mode.key: st.val,
					"ts":     base.Add(24*time.Hour + time.Duration(stepIdx)*time.Second).Format(time.RFC3339),
					"seq":    "900" + string(rune('0'+stepIdx)),
				}
				fits := FilterOutsideFieldOwners(
					cohort,
					func(c stagedRec) map[string]string {
						reads[c.mk.Name]++
						return c.fields
					},
					live,
					func(p string) bool { return p == "ts" },
				)
				for _, c := range cohort {
					if reads[c.mk.Name] != 1 {
						t.Fatalf("step %d: candidate %s read %d times, want 1", stepIdx, c.mk.Name, reads[c.mk.Name])
					}
				}
				fitByName := make(map[string]bool, len(cohort))
				for i, c := range cohort {
					fitByName[c.mk.Name] = fits[i]
				}
				dec := DecideOutsideChangedCall(db, OutsideChangedCallRequest[stagedRec]{
					ShapeKey: mode.shape,
					Diffs: []OutsideWriteDiff{{
						Verdict: dynamicval.VerdictAppMinted,
						Kind:    dynamicval.KindTimestamp,
					}},
					MockOf: func(c stagedRec) *models.Mock { return c.mk },
					Fits:   func(c stagedRec) bool { return fitByName[c.mk.Name] },
					IsUsed: func(c stagedRec) bool { return used[c.mk.Name] },
				}, cohort)
				if st.wantRef {
					if dec.Action != OutsidePauseRefuse {
						t.Fatalf("step %d (%s): want Refuse, got %+v", stepIdx, st.val, dec)
					}
					continue
				}
				if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != st.wantMock {
					t.Fatalf("step %d (%s): want Serve(%s), got action=%v mock=%v", stepIdx, st.val, st.wantMock, dec.Action, dec.Mock)
				}
				used[dec.Mock.Name] = true
			}
		})
	}
}

func TestFilterOutsideFieldOwners_LinearSingleReadAndEdgeCases(t *testing.T) {
	if got := FilterOutsideFieldOwners[int](nil, nil, map[string]string{"a": "1"}, nil); got != nil {
		t.Fatalf("empty candidates: got %v, want nil", got)
	}
	if got := FilterOutsideFieldOwners([]int{1, 2}, nil, map[string]string{"a": "1"}, nil); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("nil fieldsOf: got %v, want [true true]", got)
	}
	if got := FilterOutsideFieldOwners([]int{1, 2}, func(int) map[string]string { t.Fatal("must not read when all liveFields exempt"); return nil }, map[string]string{"ts": "now"}, func(p string) bool { return p == "ts" }); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("all exempt: got %v, want [true true]", got)
	}

	const n = 2000
	cands := make([]int, n)
	reads := make([]int, n)
	for i := range cands {
		cands[i] = i
	}
	got := FilterOutsideFieldOwners(
		cands,
		func(i int) map[string]string {
			reads[i]++
			if i%2 == 0 {
				return map[string]string{"partition": "1", "ts": "old"}
			}
			return map[string]string{"partition": "2", "ts": "old"}
		},
		map[string]string{"partition": "2", "ts": "new"},
		func(p string) bool { return p == "ts" },
	)
	if len(got) != n {
		t.Fatalf("len(got) = %d, want %d", len(got), n)
	}
	for i := 0; i < n; i++ {
		if reads[i] != 1 {
			t.Fatalf("candidate %d read %d times, want 1", i, reads[i])
		}
		want := i%2 == 1
		if got[i] != want {
			t.Fatalf("got[%d] = %v, want %v", i, got[i], want)
		}
	}
}
