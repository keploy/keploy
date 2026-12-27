package integrations

import (
	"fmt"
	"runtime/debug"
	"slices"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func outsideFieldOwnersRaceDetectorOn() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range info.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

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
		recTimeC = "2026-12-26T10:02:00Z"
		recTimeD = "2026-12-26T10:03:00Z"
	)

	cases := []struct {
		name        string
		cands       []recCand
		liveFields  map[string]string
		exempt      func(string) bool
		wantFits    []bool
		wantDecided bool
	}{
		{
			name: "partition_1_2",
			cands: []recCand{
				{name: "p1", fields: map[string]string{"partition": "1", "ts": recTimeA}},
				{name: "p2", fields: map[string]string{"partition": "2", "ts": recTimeB}},
			},
			liveFields:  map[string]string{"partition": "2", "ts": "2026-12-27T10:01:00Z"},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{false, true},
			wantDecided: true,
		},
		{
			name: "constant_uuid",
			cands: []recCand{
				{name: "tA", fields: map[string]string{"tenant_id": uuidA, "ts": recTimeA}},
				{name: "tB", fields: map[string]string{"tenant_id": uuidB, "ts": recTimeB}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "ts": "2026-12-27T10:00:00Z"},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{true, false},
			wantDecided: true,
		},
		{
			name: "constant_uuid_with_overlapping_counter",
			cands: []recCand{
				{name: "uA1", fields: map[string]string{"tenant_id": uuidA, "jobs": "1", "ts": recTimeA}},
				{name: "uA2", fields: map[string]string{"tenant_id": uuidA, "jobs": "2", "ts": recTimeB}},
				{name: "uB3", fields: map[string]string{"tenant_id": uuidB, "jobs": "3", "ts": recTimeC}},
				{name: "uB4", fields: map[string]string{"tenant_id": uuidB, "jobs": "4", "ts": recTimeD}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "jobs": "3", "ts": "2026-12-27T10:05:00Z"},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{true, true, false, false},
			wantDecided: true,
		},
		{
			name: "hex_id",
			cands: []recCand{
				{name: "hA", fields: map[string]string{"shard_hex": hexA}},
				{name: "hB", fields: map[string]string{"shard_hex": hexB}},
			},
			liveFields:  map[string]string{"shard_hex": hexB},
			wantFits:    []bool{false, true},
			wantDecided: true,
		},
		{
			name: "raw_16_bytes",
			cands: []recCand{
				{name: "bA", fields: map[string]string{"digest": raw16A}},
				{name: "bB", fields: map[string]string{"digest": raw16B}},
			},
			liveFields:  map[string]string{"digest": raw16B},
			wantFits:    []bool{false, true},
			wantDecided: true,
		},
		{
			name: "plain_word",
			cands: []recCand{
				{name: "wA", fields: map[string]string{"worker": "mailer", "seq": "1"}},
				{name: "wB", fields: map[string]string{"worker": "billing", "seq": "2"}},
			},
			liveFields:  map[string]string{"worker": "mailer", "seq": "99"},
			wantFits:    []bool{true, false},
			wantDecided: true,
		},
		{
			name: "moved_time_exempt_even_on_coincident_value",
			cands: []recCand{
				{name: "m1", fields: map[string]string{"worker": "mailer", "ts": recTimeA}},
				{name: "m2", fields: map[string]string{"worker": "mailer", "ts": recTimeB}},
			},
			liveFields:  map[string]string{"worker": "mailer", "ts": recTimeA},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "new_id_nobody_has_does_not_exclude",
			cands: []recCand{
				{name: "j1", fields: map[string]string{"job_id": uuidA}},
				{name: "j2", fields: map[string]string{"job_id": uuidB}},
			},
			liveFields:  map[string]string{"job_id": uuidNew},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "marked_field_exempt_does_not_exclude",
			cands: []recCand{
				{name: "mk1", fields: map[string]string{"trace_id": "trace-1", "worker": "mailer"}},
				{name: "mk2", fields: map[string]string{"trace_id": "trace-2", "worker": "mailer"}},
			},
			liveFields:  map[string]string{"trace_id": "trace-1", "worker": "mailer"},
			exempt:      func(p string) bool { return p == "trace_id" },
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "receipt_field_exempt_does_not_exclude",
			cands: []recCand{
				{name: "rc1", fields: map[string]string{"etag": "v1", "key": "cfg"}},
				{name: "rc2", fields: map[string]string{"etag": "v2", "key": "cfg"}},
			},
			liveFields:  map[string]string{"etag": "v1", "key": "cfg"},
			exempt:      func(p string) bool { return p == "etag" },
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "value_equal_in_two_recordings_both_fit_third_excluded",
			cands: []recCand{
				{name: "a1", fields: map[string]string{"partition": "1", "seq": "10"}},
				{name: "b1", fields: map[string]string{"partition": "2", "seq": "11"}},
				{name: "a2", fields: map[string]string{"partition": "1", "seq": "12"}},
			},
			liveFields:  map[string]string{"partition": "1", "seq": "99"},
			wantFits:    []bool{true, false, true},
			wantDecided: true,
		},
		{
			name: "single_candidate_always_fits_without_reading",
			cands: []recCand{
				{name: "only", fields: map[string]string{"partition": "1"}},
			},
			liveFields:  map[string]string{"partition": "2"},
			wantFits:    []bool{true},
			wantDecided: false,
		},
		{
			name: "overlapping_counter_with_moving_time_exempt",
			cands: []recCand{
				{name: "p1_j1", fields: map[string]string{"partition": "1", "jobs": "1", "ts": recTimeA}},
				{name: "p1_j2", fields: map[string]string{"partition": "1", "jobs": "2", "ts": recTimeB}},
				{name: "p2_j3", fields: map[string]string{"partition": "2", "jobs": "3", "ts": recTimeC}},
				{name: "p2_j4", fields: map[string]string{"partition": "2", "jobs": "4", "ts": recTimeD}},
			},
			liveFields:  map[string]string{"partition": "1", "jobs": "3", "ts": "2026-12-27T10:00:00Z"},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{true, true, false, false},
			wantDecided: true,
		},
		{
			name: "overlapping_counter_with_unexempt_moving_time_coinciding_p2",
			cands: []recCand{
				{name: "p1_j1", fields: map[string]string{"partition": "1", "jobs": "1", "ts": recTimeA}},
				{name: "p1_j2", fields: map[string]string{"partition": "1", "jobs": "2", "ts": recTimeB}},
				{name: "p2_j3", fields: map[string]string{"partition": "2", "jobs": "3", "ts": recTimeC}},
				{name: "p2_j4", fields: map[string]string{"partition": "2", "jobs": "4", "ts": recTimeD}},
			},
			liveFields:  map[string]string{"partition": "1", "jobs": "3", "ts": recTimeC},
			wantFits:    []bool{true, true, false, false},
			wantDecided: true,
		},
		{
			name: "A_A_B_overlapping_counter_live_A_hits_B_counter",
			cands: []recCand{
				{name: "a1", fields: map[string]string{"partition": "1", "jobs": "1"}},
				{name: "a2", fields: map[string]string{"partition": "1", "jobs": "2"}},
				{name: "b1", fields: map[string]string{"partition": "2", "jobs": "3"}},
			},
			liveFields:  map[string]string{"partition": "1", "jobs": "3"},
			wantFits:    []bool{true, true, false},
			wantDecided: true,
		},
		{
			name: "A_A_B_overlapping_counter_live_B_hits_A_counter",
			cands: []recCand{
				{name: "a1", fields: map[string]string{"partition": "1", "jobs": "1"}},
				{name: "a2", fields: map[string]string{"partition": "1", "jobs": "2"}},
				{name: "b1", fields: map[string]string{"partition": "2", "jobs": "3"}},
			},
			liveFields:  map[string]string{"partition": "2", "jobs": "1"},
			wantFits:    []bool{false, false, true},
			wantDecided: true,
		},
		{
			name: "A_A_B_duplicate_counter_abstain_never_refuses",
			cands: []recCand{
				{name: "a1", fields: map[string]string{"partition": "1", "jobs": "1"}},
				{name: "a2", fields: map[string]string{"partition": "1", "jobs": "2"}},
				{name: "b1", fields: map[string]string{"partition": "2", "jobs": "2"}},
			},
			liveFields:  map[string]string{"partition": "2", "jobs": "1"},
			wantFits:    []bool{true, true, true},
			wantDecided: false,
		},
		{
			name: "one_recording_per_worker_overlapping_counter_not_decided",
			cands: []recCand{
				{name: "p1", fields: map[string]string{"partition": "1", "jobs": "1"}},
				{name: "p2", fields: map[string]string{"partition": "2", "jobs": "2"}},
			},
			liveFields:  map[string]string{"partition": "1", "jobs": "2"},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "one_recording_per_worker_overlapping_counter_with_shared_const_not_decided",
			cands: []recCand{
				{name: "p1", fields: map[string]string{"env": "prod", "partition": "1", "jobs": "1"}},
				{name: "p2", fields: map[string]string{"env": "prod", "partition": "2", "jobs": "2"}},
			},
			liveFields:  map[string]string{"env": "prod", "partition": "1", "jobs": "2"},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "parser_pre_filtered_non_fitting_worker_excluded_upstream",
			cands: []recCand{
				// Only recordings that already fit by the parser's own rules
				// (worker=mailer) enter the filter; another worker's recording
				// carrying jobs=3 is excluded upstream and never owns jobs=3.
				{name: "mailer1", fields: map[string]string{"worker": "mailer", "jobs": "1"}},
				{name: "mailer2", fields: map[string]string{"worker": "mailer", "jobs": "2"}},
			},
			liveFields:  map[string]string{"worker": "mailer", "jobs": "3"},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queriedPaths := make(map[string]int)
			got, decided := FilterOutsideFieldOwners(
				tc.cands,
				func(c recCand, path string) (string, bool) {
					queriedPaths[path]++
					v, ok := c.fields[path]
					return v, ok
				},
				tc.liveFields,
				tc.exempt,
			)
			if decided != tc.wantDecided {
				t.Fatalf("FilterOutsideFieldOwners(%s) decided=%v, want %v (fits=%v)", tc.name, decided, tc.wantDecided, got)
			}
			if !slices.Equal(got, tc.wantFits) {
				t.Fatalf("FilterOutsideFieldOwners(%s) fits=%v, want %v", tc.name, got, tc.wantFits)
			}
			if len(tc.cands) < 2 && len(queriedPaths) > 0 {
				t.Fatalf("valueAt called for len(cands)=%d: %v", len(tc.cands), queriedPaths)
			}
			for p := range queriedPaths {
				if _, inLive := tc.liveFields[p]; !inLive {
					t.Fatalf("valueAt queried non-live path %q", p)
				}
				if tc.exempt != nil && tc.exempt(p) {
					t.Fatalf("valueAt queried exempt path %q", p)
				}
			}
		})
	}
}

func TestFilterOutsideFieldOwners_OverlappingCounterAllOrders(t *testing.T) {
	type recCand struct {
		partition string
		jobs      string
		ts        string
	}
	base := []recCand{
		{partition: "1", jobs: "1", ts: "2026-12-26T10:00:00Z"},
		{partition: "1", jobs: "2", ts: "2026-12-26T10:01:00Z"},
		{partition: "2", jobs: "3", ts: "2026-12-26T10:02:00Z"},
		{partition: "2", jobs: "4", ts: "2026-12-26T10:03:00Z"},
	}

	// Generate all 24 permutations of the 4 recordings.
	var perms [][]int
	var permute func([]int, int)
	permute = func(a []int, k int) {
		if k == len(a) {
			cp := make([]int, len(a))
			copy(cp, a)
			perms = append(perms, cp)
			return
		}
		for i := k; i < len(a); i++ {
			a[k], a[i] = a[i], a[k]
			permute(a, k+1)
			a[k], a[i] = a[i], a[k]
		}
	}
	permute([]int{0, 1, 2, 3}, 0)
	if len(perms) != 24 {
		t.Fatalf("expected 24 permutations, got %d", len(perms))
	}

	for _, withTime := range []bool{false, true} {
		for pi, perm := range perms {
			ordered := make([]recCand, len(perm))
			wantFits := make([]bool, len(perm))
			for i, idx := range perm {
				ordered[i] = base[idx]
				wantFits[i] = base[idx].partition == "1"
			}
			live := map[string]string{"partition": "1", "jobs": "3"}
			var exempt func(string) bool
			if withTime {
				live["ts"] = "2026-12-27T10:05:00Z"
				exempt = func(p string) bool { return p == "ts" }
			}
			got, decided := FilterOutsideFieldOwners(
				ordered,
				func(c recCand, path string) (string, bool) {
					switch path {
					case "partition":
						return c.partition, true
					case "jobs":
						return c.jobs, true
					case "ts":
						return c.ts, true
					default:
						return "", false
					}
				},
				live,
				exempt,
			)
			if !decided || !slices.Equal(got, wantFits) {
				t.Fatalf("withTime=%v perm#%d (%v): got=(%v, %v), want=(%v, true)",
					withTime, pi, perm, got, decided, wantFits)
			}
		}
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
			// Recorded: A has jobs 1, 2; B has jobs 3, 4.
			cohort := []stagedRec{
				{
					mk:     makeKindDataMock(mode.name+"-a1", base.Add(1*time.Second), `{"worker":"A","n":1}`),
					fields: map[string]string{mode.key: mode.valA, "ts": base.Add(1 * time.Second).Format(time.RFC3339), "jobs": "1"},
				},
				{
					mk:     makeKindDataMock(mode.name+"-b1", base.Add(2*time.Second), `{"worker":"B","n":1}`),
					fields: map[string]string{mode.key: mode.valB, "ts": base.Add(2 * time.Second).Format(time.RFC3339), "jobs": "3"},
				},
				{
					mk:     makeKindDataMock(mode.name+"-a2", base.Add(3*time.Second), `{"worker":"A","n":2}`),
					fields: map[string]string{mode.key: mode.valA, "ts": base.Add(3 * time.Second).Format(time.RFC3339), "jobs": "2"},
				},
				{
					mk:     makeKindDataMock(mode.name+"-b2", base.Add(4*time.Second), `{"worker":"B","n":2}`),
					fields: map[string]string{mode.key: mode.valB, "ts": base.Add(4 * time.Second).Format(time.RFC3339), "jobs": "4"},
				},
			}
			used := make(map[string]bool)

			// Call order: B, A, A, B with counters that overlap the OTHER
			// worker's recorded counter values (B sends jobs=1, A sends jobs=3),
			// plus 1 extra A and 1 extra B that must refuse.
			steps := []struct {
				val      string
				jobs     string
				wantMock string
				wantRef  bool
			}{
				{val: mode.valB, jobs: "1", wantMock: mode.name + "-b1"},
				{val: mode.valA, jobs: "3", wantMock: mode.name + "-a1"},
				{val: mode.valA, jobs: "4", wantMock: mode.name + "-a2"},
				{val: mode.valB, jobs: "2", wantMock: mode.name + "-b2"},
				{val: mode.valA, jobs: "3", wantRef: true},
				{val: mode.valB, jobs: "1", wantRef: true},
			}

			for stepIdx, st := range steps {
				live := map[string]string{
					mode.key: st.val,
					"ts":     base.Add(24*time.Hour + time.Duration(stepIdx)*time.Second).Format(time.RFC3339),
					"jobs":   st.jobs,
				}
				fits, decided := FilterOutsideFieldOwners(
					cohort,
					func(c stagedRec, path string) (string, bool) {
						v, ok := c.fields[path]
						return v, ok
					},
					live,
					func(p string) bool { return p == "ts" },
				)
				if !decided {
					t.Fatalf("step %d (%s): expected decided=true, got false", stepIdx, st.val)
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

func TestFilterOutsideFieldOwners_WideFieldsOver64AndEdgeCases(t *testing.T) {
	if got, dec := FilterOutsideFieldOwners[int](nil, nil, map[string]string{"a": "1"}, nil); got != nil || dec {
		t.Fatalf("empty candidates: got (%v, %v), want (nil, false)", got, dec)
	}
	if got, dec := FilterOutsideFieldOwners([]int{1, 2}, nil, map[string]string{"a": "1"}, nil); !slices.Equal(got, []bool{true, true}) || dec {
		t.Fatalf("nil valueAt: got (%v, %v), want ([true true], false)", got, dec)
	}
	if got, dec := FilterOutsideFieldOwners(
		[]int{1, 2},
		func(int, string) (string, bool) {
			t.Fatal("must not read when all liveFields exempt")
			return "", false
		},
		map[string]string{"ts": "now"},
		func(p string) bool { return p == "ts" },
	); !slices.Equal(got, []bool{true, true}) || dec {
		t.Fatalf("all exempt: got (%v, %v), want ([true true], false)", got, dec)
	}

	// Wide path (> 64 active live fields): verify Pass 1 and Pass 2 fallback.
	type wideRec struct {
		partition string
		jobs      string
	}
	cands := []wideRec{
		{partition: "1", jobs: "1"},
		{partition: "1", jobs: "2"},
		{partition: "2", jobs: "3"},
		{partition: "2", jobs: "4"},
	}
	live := make(map[string]string, 70)
	for i := 0; i < 68; i++ {
		live[fmt.Sprintf("k%02d", i)] = "common"
	}
	live["partition"] = "1"
	live["jobs"] = "3"

	got, dec := FilterOutsideFieldOwners(
		cands,
		func(c wideRec, path string) (string, bool) {
			switch path {
			case "partition":
				return c.partition, true
			case "jobs":
				return c.jobs, true
			default:
				return "common", true
			}
		},
		live,
		nil,
	)
	want := []bool{true, true, false, false}
	if !dec || !slices.Equal(got, want) {
		t.Fatalf("wide (>64 fields) Pass 2: got (%v, %v), want (%v, true)", got, dec, want)
	}
}

func TestFilterOutsideFieldOwners_Scale11000Recordings200ChangedWritesBudget(t *testing.T) {
	const (
		nRecordings = 11000
		nCalls      = 200
	)
	type rec struct {
		partition string
		jobs      string
		ts        string
	}
	cands := make([]rec, nRecordings)
	for i := 0; i < nRecordings; i++ {
		p := "1"
		if i%2 == 1 {
			p = "2"
		}
		cands[i] = rec{
			partition: p,
			jobs:      strconv.Itoa(i + 1),
			ts:        "2026-12-26T10:00:00Z",
		}
	}
	valueAt := func(c rec, path string) (string, bool) {
		switch path {
		case "partition":
			return c.partition, true
		case "jobs":
			return c.jobs, true
		case "ts":
			return c.ts, true
		default:
			return "", false
		}
	}
	exempt := func(p string) bool { return p == "ts" }

	calls := make([]map[string]string, nCalls)
	for i := 0; i < nCalls; i++ {
		p := "1"
		if i%2 == 1 {
			p = "2"
		}
		calls[i] = map[string]string{
			"partition": p,
			"jobs":      strconv.Itoa(nRecordings + 1000 + i),
			"ts":        "2026-12-27T10:00:00Z",
		}
	}

	// Baseline without the owner filter (plain scan over candidates).
	baseStart := time.Now()
	baseKept := 0
	for i := 0; i < nCalls; i++ {
		for j := range cands {
			if cands[j].partition != "" {
				baseKept++
			}
		}
	}
	baseDur := time.Since(baseStart)

	// With FilterOutsideFieldOwners (200 changed writes at 11,000 recordings).
	filtStart := time.Now()
	filtKept := 0
	for i := 0; i < nCalls; i++ {
		fits, decided := FilterOutsideFieldOwners(cands, valueAt, calls[i], exempt)
		if !decided {
			t.Fatalf("call %d: expected decided=true", i)
		}
		wantParity := i % 2
		for j, ok := range fits {
			if ok != (j%2 == wantParity) {
				t.Fatalf("call %d cand %d: got %v, want %v", i, j, ok, j%2 == wantParity)
			}
			if ok {
				filtKept++
			}
		}
	}
	filtDur := time.Since(filtStart)
	if baseKept == 0 || filtKept != nCalls*(nRecordings/2) {
		t.Fatalf("unexpected kept counts: base=%d filt=%d", baseKept, filtKept)
	}

	basePerCall := baseDur / nCalls
	filtPerCall := filtDur / nCalls
	deltaPerCall := filtPerCall - basePerCall
	t.Logf("11000 recs x 200 changed writes: baseline=%v/call with_filter=%v/call delta=%v/call (race=%v)",
		basePerCall, filtPerCall, deltaPerCall, outsideFieldOwnersRaceDetectorOn())

	if !outsideFieldOwnersRaceDetectorOn() && deltaPerCall > 200*time.Microsecond {
		t.Fatalf("owner filter overhead %v/call exceeds 200us budget (baseline=%v/call with_filter=%v/call)",
			deltaPerCall, basePerCall, filtPerCall)
	}
}
