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

func TestIsStrongOutsideFieldValue(t *testing.T) {
	raw16 := string([]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	raw16RFC4122 := string([]byte{'a', 'b', 'c', 'd', 'e', 'f', 0x40, 'h', 0x80, 'j', 'k', 'l', 'm', 'n', 'o', 'p'})

	cases := []struct {
		name string
		val  string
		want bool
	}{
		{"uuid_lower", "11111111-1111-4111-8111-111111111111", true},
		{"uuid_upper", "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", true},
		{"raw_16_bytes", raw16, true},
		{"raw_16_bytes_rfc4122", raw16RFC4122, true},
		{"hex_16_chars", "0123456789abcdef", true},
		{"hex_24_chars", "0a1b2c3d4e5f60718293a4b5", true},
		{"hex_0x_prefix_16_digits", "0x0123456789012345", true},
		{"short_hex_8_chars", "deadbeef", false},
		{"short_hex_15_chars", "deadbeef0123456", false},
		{"small_number", "1", false},
		{"epoch_micros_16_digits", "1735291200000000", false},
		{"plain_word", "mailer", false},
		{"plain_word_16_ascii_chars", "production-shard", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		if got := isStrongOutsideFieldValue(tc.val); got != tc.want {
			t.Errorf("isStrongOutsideFieldValue(%s=%q) = %v, want %v", tc.name, tc.val, got, tc.want)
		}
	}
}

func TestFilterOutsideFieldOwners_Table(t *testing.T) {
	type recCand struct {
		name     string
		fields   map[string]string
		servable bool
	}

	raw16A := string([]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	raw16B := string([]byte{0xff, 0xee, 0xdd, 0xcc, 0xbb, 0xaa, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22, 0x11, 0x00})

	const (
		uuidA    = "11111111-1111-4111-8111-111111111111"
		uuidB    = "22222222-2222-4222-8222-222222222222"
		uuidX    = "33333333-3333-4333-8333-333333333333"
		uuidY    = "44444444-4444-4444-8444-444444444444"
		uuidNew  = "99999999-9999-4999-8999-999999999999"
		hexA     = "0a1b2c3d4e5f60718293a4b5"
		hexB     = "f0e1d2c3b4a5968778695a4b"
		recTimeA = "2026-12-26T10:00:00Z"
		recTimeB = "2026-12-26T10:01:00Z"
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
			name: "counterexample_1_one_rec_per_worker_busy_idle_not_decided",
			cands: []recCand{
				{name: "w1", servable: true, fields: map[string]string{"w": "1", "state": "busy"}},
				{name: "w2", servable: true, fields: map[string]string{"w": "2", "state": "busy"}},
				{name: "w3", servable: true, fields: map[string]string{"w": "3", "state": "idle"}},
			},
			liveFields:  map[string]string{"w": "3", "state": "busy"},
			wantFits:    []bool{true, true, true},
			wantDecided: false,
		},
		{
			name: "counterexample_2_earlier_pause_used_counter_never_blocks_present_pause",
			cands: []recCand{
				{name: "p1_n4", servable: false, fields: map[string]string{"n": "4"}},
				{name: "p1_n5", servable: false, fields: map[string]string{"n": "5"}},
				{name: "p2_n6", servable: true, fields: map[string]string{"n": "6"}},
				{name: "p2_n7", servable: true, fields: map[string]string{"n": "7"}},
			},
			liveFields:  map[string]string{"n": "5"},
			wantFits:    []bool{true, true, true, true},
			wantDecided: false,
		},
		{
			name: "partition_1_2_both_servable",
			cands: []recCand{
				{name: "p1", servable: true, fields: map[string]string{"partition": "1", "ts": recTimeA}},
				{name: "p2", servable: true, fields: map[string]string{"partition": "2", "ts": recTimeB}},
			},
			liveFields:  map[string]string{"partition": "2", "ts": "2026-12-27T10:01:00Z"},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{false, true},
			wantDecided: true,
		},
		{
			name: "constant_uuid_both_servable",
			cands: []recCand{
				{name: "tA", servable: true, fields: map[string]string{"tenant_id": uuidA, "ts": recTimeA}},
				{name: "tB", servable: true, fields: map[string]string{"tenant_id": uuidB, "ts": recTimeB}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "ts": "2026-12-27T10:00:00Z"},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{true, false},
			wantDecided: true,
		},
		{
			name: "constant_uuid_own_used_up_excludes_other_tenant",
			cands: []recCand{
				{name: "tA1", servable: false, fields: map[string]string{"tenant_id": uuidA, "jobs": "1"}},
				{name: "tA2", servable: false, fields: map[string]string{"tenant_id": uuidA, "jobs": "2"}},
				{name: "tB1", servable: true, fields: map[string]string{"tenant_id": uuidB, "jobs": "3"}},
				{name: "tB2", servable: true, fields: map[string]string{"tenant_id": uuidB, "jobs": "4"}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "jobs": "3"},
			wantFits:    []bool{true, true, false, false},
			wantDecided: true,
		},
		{
			name: "raw_16_bytes_own_used_up_excludes_other_worker",
			cands: []recCand{
				{name: "bA", servable: false, fields: map[string]string{"digest": raw16A}},
				{name: "bB", servable: true, fields: map[string]string{"digest": raw16B}},
			},
			liveFields:  map[string]string{"digest": raw16A},
			wantFits:    []bool{true, false},
			wantDecided: true,
		},
		{
			name: "hex_id_24_own_used_up_excludes_other_worker",
			cands: []recCand{
				{name: "hA", servable: false, fields: map[string]string{"shard_hex": hexA}},
				{name: "hB", servable: true, fields: map[string]string{"shard_hex": hexB}},
			},
			liveFields:  map[string]string{"shard_hex": hexA},
			wantFits:    []bool{true, false},
			wantDecided: true,
		},
		{
			name: "short_hex_is_weak_used_owner_does_not_exclude_servable",
			cands: []recCand{
				{name: "sA", servable: false, fields: map[string]string{"tag": "deadbeef"}},
				{name: "sB", servable: true, fields: map[string]string{"tag": "cafebabe"}},
			},
			liveFields:  map[string]string{"tag": "deadbeef"},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "plain_word_orders_among_servable",
			cands: []recCand{
				{name: "wA", servable: true, fields: map[string]string{"worker": "mailer", "seq": "1"}},
				{name: "wB", servable: true, fields: map[string]string{"worker": "billing", "seq": "2"}},
			},
			liveFields:  map[string]string{"worker": "mailer", "seq": "99"},
			wantFits:    []bool{true, false},
			wantDecided: true,
		},
		{
			name: "two_strong_owners_contradict_not_decided",
			cands: []recCand{
				{name: "c1", servable: true, fields: map[string]string{"tenant_id": uuidA, "trace_id": uuidX}},
				{name: "c2", servable: true, fields: map[string]string{"tenant_id": uuidB, "trace_id": uuidY}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "trace_id": uuidY},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "strong_narrows_and_weak_contradiction_preserves_strong",
			cands: []recCand{
				{name: "a1", servable: true, fields: map[string]string{"tenant_id": uuidA, "partition": "1", "jobs": "1"}},
				{name: "a2", servable: true, fields: map[string]string{"tenant_id": uuidA, "partition": "2", "jobs": "2"}},
				{name: "b1", servable: true, fields: map[string]string{"tenant_id": uuidB, "partition": "1", "jobs": "2"}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "partition": "1", "jobs": "2"},
			wantFits:    []bool{true, true, false},
			wantDecided: true,
		},
		{
			name: "strong_and_weak_both_narrow_together",
			cands: []recCand{
				{name: "a1", servable: true, fields: map[string]string{"tenant_id": uuidA, "partition": "1", "jobs": "1"}},
				{name: "a2", servable: true, fields: map[string]string{"tenant_id": uuidA, "partition": "2", "jobs": "2"}},
				{name: "b1", servable: true, fields: map[string]string{"tenant_id": uuidB, "partition": "2", "jobs": "3"}},
			},
			liveFields:  map[string]string{"tenant_id": uuidA, "partition": "2", "jobs": "99"},
			wantFits:    []bool{false, true, false},
			wantDecided: true,
		},
		{
			name: "moved_time_exempt_even_on_coincident_value",
			cands: []recCand{
				{name: "m1", servable: true, fields: map[string]string{"worker": "mailer", "ts": recTimeA}},
				{name: "m2", servable: true, fields: map[string]string{"worker": "mailer", "ts": recTimeB}},
			},
			liveFields:  map[string]string{"worker": "mailer", "ts": recTimeA},
			exempt:      func(p string) bool { return p == "ts" },
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "new_id_nobody_has_does_not_exclude",
			cands: []recCand{
				{name: "j1", servable: true, fields: map[string]string{"job_id": uuidA}},
				{name: "j2", servable: true, fields: map[string]string{"job_id": uuidB}},
			},
			liveFields:  map[string]string{"job_id": uuidNew},
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "marked_field_exempt_does_not_exclude",
			cands: []recCand{
				{name: "mk1", servable: true, fields: map[string]string{"trace_id": uuidA, "worker": "mailer"}},
				{name: "mk2", servable: true, fields: map[string]string{"trace_id": uuidB, "worker": "mailer"}},
			},
			liveFields:  map[string]string{"trace_id": uuidA, "worker": "mailer"},
			exempt:      func(p string) bool { return p == "trace_id" },
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "receipt_field_exempt_does_not_exclude",
			cands: []recCand{
				{name: "rc1", servable: true, fields: map[string]string{"etag": hexA, "key": "cfg"}},
				{name: "rc2", servable: true, fields: map[string]string{"etag": hexB, "key": "cfg"}},
			},
			liveFields:  map[string]string{"etag": hexA, "key": "cfg"},
			exempt:      func(p string) bool { return p == "etag" },
			wantFits:    []bool{true, true},
			wantDecided: false,
		},
		{
			name: "value_equal_in_two_recordings_both_fit_third_excluded",
			cands: []recCand{
				{name: "a1", servable: true, fields: map[string]string{"partition": "1", "seq": "10"}},
				{name: "b1", servable: true, fields: map[string]string{"partition": "2", "seq": "11"}},
				{name: "a2", servable: true, fields: map[string]string{"partition": "1", "seq": "12"}},
			},
			liveFields:  map[string]string{"partition": "1", "seq": "99"},
			wantFits:    []bool{true, false, true},
			wantDecided: true,
		},
		{
			name: "single_candidate_always_fits_without_reading",
			cands: []recCand{
				{name: "only", servable: true, fields: map[string]string{"partition": "1"}},
			},
			liveFields:  map[string]string{"partition": "2"},
			wantFits:    []bool{true},
			wantDecided: false,
		},
		{
			name: "parser_pre_filtered_non_fitting_worker_excluded_upstream",
			cands: []recCand{
				{name: "mailer1", servable: true, fields: map[string]string{"worker": "mailer", "jobs": "1"}},
				{name: "mailer2", servable: true, fields: map[string]string{"worker": "mailer", "jobs": "2"}},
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
				func(c recCand) bool { return c.servable },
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

func TestFilterOutsideFieldOwners_PartitionJobsAllOrders(t *testing.T) {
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

	valueAt := func(c recCand, path string) (string, bool) {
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
	allServable := func(recCand) bool { return true }

	for _, withTime := range []bool{false, true} {
		for pi, perm := range perms {
			ordered := make([]recCand, len(perm))
			wantOwn := make([]bool, len(perm))
			for i, idx := range perm {
				ordered[i] = base[idx]
				wantOwn[i] = base[idx].partition == "1"
			}
			var exempt func(string) bool
			if withTime {
				exempt = func(p string) bool { return p == "ts" }
			}

			// Overlapping counter {partition: 1, jobs: 3}: weak owners contradict ->
			// not decided (never decides the other worker's recordings).
			liveOverlap := map[string]string{"partition": "1", "jobs": "3"}
			if withTime {
				liveOverlap["ts"] = "2026-12-27T10:05:00Z"
			}
			gotOv, decOv := FilterOutsideFieldOwners(ordered, valueAt, allServable, liveOverlap, exempt)
			if decOv {
				// If ever decided, it could only be the own partition, never the other's.
				if !slices.Equal(gotOv, wantOwn) {
					t.Fatalf("overlap withTime=%v perm#%d (%v): decided wrong set %v, want own %v or not-decided",
						withTime, pi, perm, gotOv, wantOwn)
				}
			} else if !slices.Equal(gotOv, []bool{true, true, true, true}) {
				t.Fatalf("overlap not-decided must return all-true, got %v", gotOv)
			}

			// Fresh counter {partition: 1, jobs: 99}: decides own partition 1 in all 24 orders.
			liveFresh := map[string]string{"partition": "1", "jobs": "99"}
			if withTime {
				liveFresh["ts"] = "2026-12-27T10:06:00Z"
			}
			gotFr, decFr := FilterOutsideFieldOwners(ordered, valueAt, allServable, liveFresh, exempt)
			if !decFr || !slices.Equal(gotFr, wantOwn) {
				t.Fatalf("fresh withTime=%v perm#%d (%v): got (%v, %v), want (%v, true)",
					withTime, pi, perm, gotFr, decFr, wantOwn)
			}
		}
	}
}

func TestFilterOutsideFieldOwners_EndToEndWithDecideOutsideChangedCall(t *testing.T) {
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

	// Row A: Two tenants with constant UUIDs (STRONG): B, A, A, B -> each gets
	// its own, and once tenant A's recordings are used up, another call for
	// tenant A is REFUSED (tenant B's unused recording is NOT served).
	t.Run("two_tenants_constant_uuid_own_used_up_other_not_served", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 0, true, true)
		cohort := []stagedRec{
			{
				mk:     makeKindDataMock("uuid-a1", base.Add(1*time.Second), `{"tenant":"A","n":1}`),
				fields: map[string]string{"tenant_id": uuidA, "ts": base.Add(1 * time.Second).Format(time.RFC3339), "jobs": "1"},
			},
			{
				mk:     makeKindDataMock("uuid-b1", base.Add(2*time.Second), `{"tenant":"B","n":1}`),
				fields: map[string]string{"tenant_id": uuidB, "ts": base.Add(2 * time.Second).Format(time.RFC3339), "jobs": "3"},
			},
			{
				mk:     makeKindDataMock("uuid-a2", base.Add(3*time.Second), `{"tenant":"A","n":2}`),
				fields: map[string]string{"tenant_id": uuidA, "ts": base.Add(3 * time.Second).Format(time.RFC3339), "jobs": "2"},
			},
			{
				mk:     makeKindDataMock("uuid-b2", base.Add(4*time.Second), `{"tenant":"B","n":2}`),
				fields: map[string]string{"tenant_id": uuidB, "ts": base.Add(4 * time.Second).Format(time.RFC3339), "jobs": "4"},
			},
		}
		used := make(map[string]bool)

		// Exhaust A completely while B still has unused b2, then send a 3rd A:
		// B's unused b2 MUST NOT be served (between tests: FallbackReleased
		// with Mock==nil; in open test: Refuse).
		steps := []struct {
			tenant        string
			jobs          string
			wantMock      string
			wantNotServed bool
			wantRefuse    bool
		}{
			{tenant: uuidB, jobs: "1", wantMock: "uuid-b1"},
			{tenant: uuidA, jobs: "3", wantMock: "uuid-a1"},
			{tenant: uuidA, jobs: "4", wantMock: "uuid-a2"},
			{tenant: uuidA, jobs: "5", wantNotServed: true}, // A exhausted while b2 unused -> NEVER serve b2!
			{tenant: uuidB, jobs: "2", wantMock: "uuid-b2"},
			{tenant: uuidB, jobs: "6", wantRefuse: true},
		}
		for stepIdx, st := range steps {
			live := map[string]string{
				"tenant_id": st.tenant,
				"ts":        base.Add(24*time.Hour + time.Duration(stepIdx)*time.Second).Format(time.RFC3339),
				"jobs":      st.jobs,
			}
			fits, decided := FilterOutsideFieldOwners(
				cohort,
				func(c stagedRec, path string) (string, bool) { v, ok := c.fields[path]; return v, ok },
				func(c stagedRec) bool { return !used[c.mk.Name] },
				live,
				func(p string) bool { return p == "ts" },
			)
			fitByName := make(map[string]bool, len(cohort))
			for i, c := range cohort {
				fitByName[c.mk.Name] = !decided || fits[i]
			}
			req := OutsideChangedCallRequest[stagedRec]{
				ShapeKey: "twoid:uuid",
				Diffs: []OutsideWriteDiff{{
					Verdict: dynamicval.VerdictAppMinted,
					Kind:    dynamicval.KindTimestamp,
				}},
				MockOf: func(c stagedRec) *models.Mock { return c.mk },
				Fits:   func(c stagedRec) bool { return fitByName[c.mk.Name] },
				IsUsed: func(c stagedRec) bool { return used[c.mk.Name] },
			}
			dec := DecideOutsideChangedCall(db, req, cohort)
			if st.wantNotServed {
				if !decided || fitByName["uuid-b1"] || fitByName["uuid-b2"] {
					t.Fatalf("step %d: tenant B must be excluded by strong UUID filter (decided=%v fitByName=%v)", stepIdx, decided, fitByName)
				}
				if dec.Action == OutsidePauseServe || dec.Mock != nil {
					t.Fatalf("step %d: must NOT serve tenant B's unused recording, got %+v", stepIdx, dec)
				}
				// In an open test, DecideInOpenTestOutsideChangedCall refuses outright.
				openDB := newStubOutsideWriteDB(sched, 1, false, true)
				openDec := DecideInOpenTestOutsideChangedCall(openDB, req, cohort)
				if openDec.Action != OutsidePauseRefuse || openDec.Mock != nil {
					t.Fatalf("step %d (open test): want Refuse, got %+v", stepIdx, openDec)
				}
				continue
			}
			if st.wantRefuse {
				if dec.Action != OutsidePauseRefuse {
					t.Fatalf("step %d: want Refuse after all used, got %+v", stepIdx, dec)
				}
				continue
			}
			if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != st.wantMock {
				t.Fatalf("step %d: want Serve(%s), got action=%v mock=%v", stepIdx, st.wantMock, dec.Action, dec.Mock)
			}
			used[dec.Mock.Name] = true
		}
	})

	// Row B: Two workers with numbers (WEAK) in swapped order B, A, A, B -> each
	// gets its own while unused; known limit B (v3.13.25) when own numeric worker
	// is exhausted while another has unused recordings -> next unused as 3.13.23.
	t.Run("two_workers_numbers_swapped_order_BAAB", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 0, true, true)
		cohort := []stagedRec{
			{
				mk:     makeKindDataMock("part-a1", base.Add(1*time.Second), `{"worker":"A","n":1}`),
				fields: map[string]string{"partition": "1", "ts": base.Add(1 * time.Second).Format(time.RFC3339), "jobs": "1"},
			},
			{
				mk:     makeKindDataMock("part-b1", base.Add(2*time.Second), `{"worker":"B","n":1}`),
				fields: map[string]string{"partition": "2", "ts": base.Add(2 * time.Second).Format(time.RFC3339), "jobs": "2"},
			},
			{
				mk:     makeKindDataMock("part-a2", base.Add(3*time.Second), `{"worker":"A","n":2}`),
				fields: map[string]string{"partition": "1", "ts": base.Add(3 * time.Second).Format(time.RFC3339), "jobs": "3"},
			},
			{
				mk:     makeKindDataMock("part-b2", base.Add(4*time.Second), `{"worker":"B","n":2}`),
				fields: map[string]string{"partition": "2", "ts": base.Add(4 * time.Second).Format(time.RFC3339), "jobs": "4"},
			},
		}
		used := make(map[string]bool)

		steps := []struct {
			part     string
			jobs     string
			wantMock string
			wantRef  bool
		}{
			{part: "2", jobs: "90", wantMock: "part-b1"},
			{part: "1", jobs: "91", wantMock: "part-a1"},
			{part: "1", jobs: "92", wantMock: "part-a2"},
			{part: "2", jobs: "93", wantMock: "part-b2"},
			{part: "1", jobs: "94", wantRef: true},
		}
		for stepIdx, st := range steps {
			live := map[string]string{
				"partition": st.part,
				"ts":        base.Add(24*time.Hour + time.Duration(stepIdx)*time.Second).Format(time.RFC3339),
				"jobs":      st.jobs,
			}
			fits, decided := FilterOutsideFieldOwners(
				cohort,
				func(c stagedRec, path string) (string, bool) { v, ok := c.fields[path]; return v, ok },
				func(c stagedRec) bool { return !used[c.mk.Name] },
				live,
				func(p string) bool { return p == "ts" },
			)
			fitByName := make(map[string]bool, len(cohort))
			for i, c := range cohort {
				fitByName[c.mk.Name] = !decided || fits[i]
			}
			dec := DecideOutsideChangedCall(db, OutsideChangedCallRequest[stagedRec]{
				ShapeKey: "twoid:part",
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
					t.Fatalf("step %d: want Refuse after all used, got %+v", stepIdx, dec)
				}
				continue
			}
			if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != st.wantMock {
				t.Fatalf("step %d: want Serve(%s), got action=%v mock=%v", stepIdx, st.wantMock, dec.Action, dec.Mock)
			}
			used[dec.Mock.Name] = true
		}
	})

	// Row C: Counter-example 2 end-to-end: ONE worker, counter n=1..5 in pause 0
	// (used), n=6..10 in pause 1 (unused); replay sends n=5 in pause 1 ->
	// answered with pause 1's earliest unused recording (n=6), never refused.
	t.Run("one_worker_pause1_used_counter_repeated_in_pause2_answers", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 2, true, true) // reached=2 -> pause 1 (after t1 ended)
		cohort := make([]stagedRec, 0, 10)
		used := make(map[string]bool)
		for i := 1; i <= 5; i++ {
			name := fmt.Sprintf("p0-n%d", i)
			cohort = append(cohort, stagedRec{
				mk:     makeKindDataMock(name, base.Add(time.Duration(i)*time.Second), fmt.Sprintf(`{"n":%d}`, i)),
				fields: map[string]string{"n": strconv.Itoa(i)},
			})
			used[name] = true
		}
		for i := 6; i <= 10; i++ {
			name := fmt.Sprintf("p1-n%d", i)
			cohort = append(cohort, stagedRec{
				mk:     makeKindDataMock(name, base.Add(time.Duration(15+i)*time.Second), fmt.Sprintf(`{"n":%d}`, i)),
				fields: map[string]string{"n": strconv.Itoa(i)},
			})
		}

		curPause, wSched, hasSched := CurrentPauseIndex(db)
		servable := func(c stagedRec) bool {
			if used[c.mk.Name] {
				return false
			}
			if hasSched {
				if recPause, placed := RecordingPauseIndex(wSched, c.mk); placed && recPause != curPause {
					return false
				}
			}
			return true
		}
		fits, decided := FilterOutsideFieldOwners(
			cohort,
			func(c stagedRec, path string) (string, bool) { v, ok := c.fields[path]; return v, ok },
			servable,
			map[string]string{"n": "5"},
			nil,
		)
		if decided {
			t.Fatalf("expected decided=false when only earlier-pause used recording has n=5, got fits=%v", fits)
		}
		dec := DecideOutsideChangedCall(db, OutsideChangedCallRequest[stagedRec]{
			ShapeKey: "counter:n",
			Diffs: []OutsideWriteDiff{{
				Verdict: dynamicval.VerdictUnclear,
			}},
			MockOf: func(c stagedRec) *models.Mock { return c.mk },
			Fits:   func(c stagedRec) bool { return true },
			IsUsed: func(c stagedRec) bool { return used[c.mk.Name] },
		}, cohort)
		if dec.Action != OutsidePauseServe || dec.Mock == nil || dec.Mock.Name != "p1-n6" {
			t.Fatalf("pause 2 call with n=5 must serve earliest unused pause 2 recording p1-n6, got action=%v mock=%v", dec.Action, dec.Mock)
		}
	})
}

func TestFilterOutsideFieldOwners_WideFieldsOver64AndEdgeCases(t *testing.T) {
	if got, dec := FilterOutsideFieldOwners[int](nil, nil, nil, map[string]string{"a": "1"}, nil); got != nil || dec {
		t.Fatalf("empty candidates: got (%v, %v), want (nil, false)", got, dec)
	}
	if got, dec := FilterOutsideFieldOwners([]int{1, 2}, nil, nil, map[string]string{"a": "1"}, nil); !slices.Equal(got, []bool{true, true}) || dec {
		t.Fatalf("nil valueAt: got (%v, %v), want ([true true], false)", got, dec)
	}
	if got, dec := FilterOutsideFieldOwners(
		[]int{1, 2},
		func(int, string) (string, bool) {
			t.Fatal("must not read when all liveFields exempt")
			return "", false
		},
		nil,
		map[string]string{"ts": "now"},
		func(p string) bool { return p == "ts" },
	); !slices.Equal(got, []bool{true, true}) || dec {
		t.Fatalf("all exempt: got (%v, %v), want ([true true], false)", got, dec)
	}

	// Wide path (> 64 active live fields) for both STRONG and WEAK tiers.
	const (
		uuidA = "11111111-1111-4111-8111-111111111111"
		uuidB = "22222222-2222-4222-8222-222222222222"
	)
	type wideRec struct {
		tenant    string
		partition string
		servable  bool
	}
	cands := []wideRec{
		{tenant: uuidA, partition: "1", servable: true},
		{tenant: uuidA, partition: "2", servable: true},
		{tenant: uuidB, partition: "2", servable: true},
	}
	live := make(map[string]string, 140)
	for i := 0; i < 66; i++ {
		live[fmt.Sprintf("w%02d", i)] = "common"
		live[fmt.Sprintf("s%02d", i)] = "deadbeefcafebabe0011223344556677"
	}
	live["tenant"] = uuidA
	live["partition"] = "2"

	got, dec := FilterOutsideFieldOwners(
		cands,
		func(c wideRec, path string) (string, bool) {
			switch path {
			case "tenant":
				return c.tenant, true
			case "partition":
				return c.partition, true
			default:
				if len(path) > 0 && path[0] == 's' {
					return "deadbeefcafebabe0011223344556677", true
				}
				return "common", true
			}
		},
		func(c wideRec) bool { return c.servable },
		live,
		nil,
	)
	want := []bool{false, true, false}
	if !dec || !slices.Equal(got, want) {
		t.Fatalf("wide (>64 fields in both tiers): got (%v, %v), want (%v, true)", got, dec, want)
	}
}

func TestFilterOutsideFieldOwners_Scale11000Recordings200ChangedWritesBudget(t *testing.T) {
	const (
		nRecordings = 11000
		nCalls      = 200
		uuidA       = "11111111-1111-4111-8111-111111111111"
		uuidB       = "22222222-2222-4222-8222-222222222222"
	)
	type rec struct {
		tenant    string
		partition string
		jobs      string
		ts        string
	}
	cands := make([]rec, nRecordings)
	for i := 0; i < nRecordings; i++ {
		p := "1"
		u := uuidA
		if i%2 == 1 {
			p = "2"
			u = uuidB
		}
		cands[i] = rec{
			tenant:    u,
			partition: p,
			jobs:      strconv.Itoa(i + 1),
			ts:        "2026-12-26T10:00:00Z",
		}
	}
	valueAt := func(c rec, path string) (string, bool) {
		switch path {
		case "tenant":
			return c.tenant, true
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
	servableAll := func(rec) bool { return true }
	exempt := func(p string) bool { return p == "ts" }

	for _, mode := range []struct {
		name      string
		makeLive  func(i int) map[string]string
		wantExact bool
	}{
		{
			name: "weak_partition_and_counter",
			makeLive: func(i int) map[string]string {
				p := "1"
				if i%2 == 1 {
					p = "2"
				}
				return map[string]string{
					"partition": p,
					"jobs":      strconv.Itoa(nRecordings + 1000 + i),
					"ts":        "2026-12-27T10:00:00Z",
				}
			},
			wantExact: true,
		},
		{
			name: "strong_uuid_and_overlapping_counter",
			makeLive: func(i int) map[string]string {
				u := uuidA
				if i%2 == 1 {
					u = uuidB
				}
				// Even when jobs collides with the OTHER tenant's counter,
				// STRONG narrows to own tenant and WEAK never excludes own tenant.
				return map[string]string{
					"tenant": u,
					"jobs":   strconv.Itoa(i + 2),
					"ts":     "2026-12-27T10:00:00Z",
				}
			},
			wantExact: true,
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			calls := make([]map[string]string, nCalls)
			for i := 0; i < nCalls; i++ {
				calls[i] = mode.makeLive(i)
			}

			var (
				valueReads      int
				exemptReads     int
				servableChecks  int
				countingValueAt = func(c rec, path string) (string, bool) {
					valueReads++
					if path == "ts" {
						exemptReads++
					}
					return valueAt(c, path)
				}
				countingServable = func(c rec) bool {
					servableChecks++
					return servableAll(c)
				}
			)

			filtKept := 0
			for i := 0; i < nCalls; i++ {
				fits, decided := FilterOutsideFieldOwners(cands, countingValueAt, countingServable, calls[i], exempt)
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
			if filtKept != nCalls*(nRecordings/2) {
				t.Fatalf("unexpected kept count: filt=%d, want %d", filtKept, nCalls*(nRecordings/2))
			}

			// Deterministic linear work and allocation bounds (no wall-clock budget):
			// - Exempt field ("ts") must never be read.
			// - Field reads per call stay bounded by the 2 non-exempt fields * N
			//   candidates (linear O(N), never quadratic or repeated scans).
			// - Servable checks per call stay bounded by 2 * N candidates.
			// - Allocations per call stay O(1) in N (never allocating per recording).
			readsPerCall := valueReads / nCalls
			servablePerCall := servableChecks / nCalls
			allocsPerCall := testing.AllocsPerRun(5, func() {
				fits, decided := FilterOutsideFieldOwners(cands, valueAt, servableAll, calls[0], exempt)
				if !decided || len(fits) != nRecordings {
					t.Fatalf("alloc probe: decided=%v len=%d", decided, len(fits))
				}
			})
			t.Logf("%s (11000 recs x 200 writes): reads/call=%d exemptReads=%d servable/call=%d allocs/call=%.1f (race=%v)",
				mode.name, readsPerCall, exemptReads, servablePerCall, allocsPerCall, outsideFieldOwnersRaceDetectorOn())

			if exemptReads != 0 {
				t.Fatalf("%s read exempt field %d times, want 0", mode.name, exemptReads)
			}
			if maxReads := 3 * nRecordings; readsPerCall > maxReads {
				t.Fatalf("%s reads/call=%d exceeds linear bound %d (3*N)", mode.name, readsPerCall, maxReads)
			}
			if maxServable := 2 * nRecordings; servablePerCall > maxServable {
				t.Fatalf("%s servable/call=%d exceeds linear bound %d (2*N)", mode.name, servablePerCall, maxServable)
			}
			if allocsPerCall > 32 {
				t.Fatalf("%s allocs/call=%.1f exceeds O(1) bound <= 32 (must not allocate per recording)", mode.name, allocsPerCall)
			}
		})
	}
}

func TestIsOutsideOwnerClockValue(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recThreeMonthsAgo := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	ist := time.FixedZone("IST", 5*3600+30*60)
	nowIST := now.In(ist)

	cases := []struct {
		name string
		val  string
		ref  time.Time
		want bool
	}{
		// 10-digit Unix seconds
		{name: "10_digit_near", val: strconv.FormatInt(now.Add(5*time.Minute).Unix(), 10), ref: now, want: true},
		{name: "10_digit_far_past_acct_id", val: "1002003004", ref: now, want: false},
		{name: "10_digit_far_future_acct_id", val: "1987654321", ref: now, want: false},
		{name: "10_digit_float_near", val: strconv.FormatInt(now.Unix(), 10) + ".123456", ref: now, want: true},
		{name: "10_digit_float_far", val: "1987654321.123", ref: now, want: false},

		// 13-digit Unix milliseconds
		{name: "13_digit_near", val: strconv.FormatInt(now.Add(-2*time.Hour).UnixMilli(), 10), ref: now, want: true},
		{name: "13_digit_far_acct_id", val: "1500000001000", ref: now, want: false},
		{name: "13_digit_far_future_acct_id", val: "1987654321000", ref: now, want: false},

		// 16-digit Unix microseconds
		{name: "16_digit_near", val: strconv.FormatInt(now.Add(30*time.Second).UnixMicro(), 10), ref: now, want: true},
		{name: "16_digit_far", val: "1500000001000000", ref: now, want: false},

		// 19-digit Unix nanoseconds / Snowflake IDs
		{name: "19_digit_near", val: strconv.FormatInt(now.Add(-10*time.Second).UnixNano(), 10), ref: now, want: true},
		{name: "19_digit_far_snowflake", val: "2141234567890123456", ref: now, want: false},

		// Compact YYYYMMDD
		{name: "yyyymmdd_near", val: "20261227", ref: now, want: true},
		{name: "yyyymmdd_far_jan", val: "20260114", ref: now, want: false},
		{name: "yyyymmdd_birthday", val: "19900515", ref: now, want: false},

		// ISO-8601 / RFC3339 with and without timezone
		{name: "iso_utc_near", val: "2026-12-27T10:05:00Z", ref: now, want: true},
		{name: "iso_nano_offset_near", val: "2026-12-27T15:30:05.123456789+05:30", ref: now, want: true},
		{name: "iso_offset_far", val: "2026-10-01T10:00:00-07:00", ref: now, want: false},
		{name: "iso_no_zone_near_utc", val: "2026-12-27T10:00:05", ref: now, want: true},
		{name: "iso_no_zone_near_local", val: "2026-12-27 15:30:00.250", ref: nowIST, want: true},
		{name: "iso_no_zone_near_local_only", val: "2026-12-29 14:30:00", ref: nowIST, want: true},
		{name: "iso_no_zone_far", val: "2026-11-15T10:00:00", ref: now, want: false},
		{name: "sql_date_near", val: "2026-12-27", ref: now, want: true},
		{name: "http_rfc1123_near", val: "Sun, 27 Dec 2026 10:00:00 GMT", ref: now, want: true},
		{name: "http_rfc1123_far", val: "Sun, 27 Sep 2026 10:00:00 GMT", ref: now, want: false},

		// UUIDs (including date-prefixed UUID) and prefixed IDs
		{name: "uuid_standard", val: "c9f4b2a1-7e3d-4c8b-9a51-2f6e8d4c1b73", ref: now, want: false},
		{name: "uuid_date_prefixed", val: "20261227-1234-4abc-9def-0123456789ab", ref: now, want: false},
		{name: "prefixed_acct_far", val: "acct-1987654321", ref: now, want: false},
		{name: "prefixed_acct_near_epoch", val: "acct-" + strconv.FormatInt(now.Unix(), 10), ref: now, want: false},

		// Birthday and 1-year expiry
		{name: "birthday_iso", val: "1990-05-15", ref: now, want: false},
		{name: "expiry_one_year_ahead_iso", val: "2027-12-27T10:00:00Z", ref: now, want: false},
		{name: "expiry_one_year_ahead_date", val: "2027-12-27", ref: now, want: false},

		// Three-month-old recording checked against its own reference vs live clock
		{name: "three_month_old_rec_against_rec_clock", val: "2026-09-27T10:00:05Z", ref: recThreeMonthsAgo, want: true},
		{name: "three_month_old_rec_epoch_against_rec_clock", val: strconv.FormatInt(recThreeMonthsAgo.Add(time.Minute).Unix(), 10), ref: recThreeMonthsAgo, want: true},
		{name: "three_month_old_rec_against_live_clock", val: "2026-09-27T10:00:05Z", ref: now, want: false},
		{name: "live_value_against_three_month_old_rec_clock", val: "2026-12-27T10:00:05Z", ref: recThreeMonthsAgo, want: false},
		{name: "far_acct_id_against_three_month_old_rec_clock", val: "1987654321", ref: recThreeMonthsAgo, want: false},

		// Zero reference time = never a clock
		{name: "zero_ref_iso", val: "2026-12-27T10:00:00Z", ref: time.Time{}, want: false},
		{name: "zero_ref_epoch", val: strconv.FormatInt(now.Unix(), 10), ref: time.Time{}, want: false},
		{name: "zero_ref_yyyymmdd", val: "20261227", ref: time.Time{}, want: false},

		// Exact 48h boundaries
		{name: "boundary_plus_48h_exact", val: now.Add(48 * time.Hour).Format(time.RFC3339), ref: now, want: true},
		{name: "boundary_plus_48h_plus_1s", val: now.Add(48*time.Hour + time.Second).Format(time.RFC3339), ref: now, want: false},
		{name: "boundary_minus_48h_exact", val: now.Add(-48 * time.Hour).Format(time.RFC3339), ref: now, want: true},
		{name: "boundary_minus_48h_minus_1s", val: now.Add(-48*time.Hour - time.Second).Format(time.RFC3339), ref: now, want: false},

		// Very old dates (>292 years before ref, where time.Time.Sub saturates)
		// and 8-digit account numbers that parse as distant calendar days.
		{name: "old_yyyymmdd_12121212", val: "12121212", ref: now, want: false},
		{name: "old_yyyymmdd_10101010", val: "10101010", ref: now, want: false},
		{name: "old_yyyymmdd_17011231", val: "17011231", ref: now, want: false},
		{name: "old_yyyymmdd_10000101", val: "10000101", ref: now, want: false},
		{name: "old_yyyymmdd_10000102", val: "10000102", ref: now, want: false},
		{name: "old_iso_zero_time", val: "0001-01-01T00:00:00Z", ref: now, want: false},
		{name: "old_sql_zero_date", val: "0001-01-01", ref: now, want: false},
		{name: "old_sql_mysql_min_date", val: "1000-01-01", ref: now, want: false},
		{name: "far_future_iso_9999", val: "9999-12-31T23:59:59Z", ref: now, want: false},
		{name: "far_future_yyyymmdd_99991231", val: "99991231", ref: now, want: false},

		// Non-clock edge values
		{name: "empty", val: "", ref: now, want: false},
		{name: "small_number", val: "42", ref: now, want: false},
		{name: "leading_zero_10_digits", val: "0123456789", ref: now, want: false},
		{name: "plain_word", val: "worker-alpha", ref: now, want: false},
		{name: "trailing_garbage", val: "2026-12-27T10:00:00Z extra", ref: now, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsOutsideOwnerClockValue(tc.val, tc.ref); got != tc.want {
				t.Fatalf("IsOutsideOwnerClockValue(%q, %v) = %v, want %v", tc.val, tc.ref, got, tc.want)
			}
		})
	}
}

func TestIsOutsideOwnerClockValue_AllValidYYYYMMDD(t *testing.T) {
	ref := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	lo := ref.Add(-48 * time.Hour)
	hi := ref.Add(48 * time.Hour)

	var buf [8]byte
	trueCount := 0
	for day := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC); day.Year() <= 9999; day = day.AddDate(0, 0, 1) {
		y, m, d := day.Date()
		buf[0] = byte('0' + y/1000)
		buf[1] = byte('0' + (y/100)%10)
		buf[2] = byte('0' + (y/10)%10)
		buf[3] = byte('0' + y%10)
		buf[4] = byte('0' + int(m)/10)
		buf[5] = byte('0' + int(m)%10)
		buf[6] = byte('0' + d/10)
		buf[7] = byte('0' + d%10)
		s := string(buf[:])
		want := y >= 1000 && !day.Before(lo) && !day.After(hi)
		got := IsOutsideOwnerClockValue(s, ref)
		if got != want {
			t.Fatalf("IsOutsideOwnerClockValue(%q, %v) = %v, want %v", s, ref, got, want)
		}
		if got {
			trueCount++
		}
		if y == 9999 && m == time.December && d == 31 {
			break
		}
	}
	// With ref = 2026-12-27T10:00:00Z, lo = 2026-12-25T10:00:00Z, hi = 2026-12-29T10:00:00Z:
	// midnight UTC days inside [lo, hi] are 2026-12-26, 2026-12-27, 2026-12-28, 2026-12-29 (4 days).
	if trueCount != 4 {
		t.Fatalf("expected exactly 4 valid YYYYMMDD days within 48h of %v, got %d", ref, trueCount)
	}
}

func TestFilterOutsideFieldOwners_OldYYYYMMDDAccountIDSwappedOrder(t *testing.T) {
	type recCand struct {
		name     string
		fields   map[string]string
		servable bool
	}
	ref := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	cands := []recCand{
		{
			name:     "acct-10000101",
			servable: true,
			fields: map[string]string{
				"customerId": "10000101",
				"requestId":  "11111111-2222-4333-8444-555555555551",
			},
		},
		{
			name:     "acct-10000102",
			servable: true,
			fields: map[string]string{
				"customerId": "10000102",
				"requestId":  "11111111-2222-4333-8444-555555555552",
			},
		},
	}
	live := map[string]string{
		"customerId": "10000102",
		"requestId":  "99999999-8888-4777-8666-555555555559",
	}
	fits, decided := FilterOutsideFieldOwners(
		cands,
		func(c recCand, path string) (string, bool) {
			v, ok := c.fields[path]
			return v, ok
		},
		func(c recCand) bool { return c.servable },
		live,
		func(path string) bool {
			return IsOutsideOwnerClockValue(live[path], ref)
		},
	)
	if !decided {
		t.Fatalf("expected decided=true for swapped-order 10000102, got decided=false fits=%v", fits)
	}
	if !slices.Equal(fits, []bool{false, true}) {
		t.Fatalf("expected fits=[false true] (only acct-10000102), got %v", fits)
	}
}

func TestOutsideOwnerTierStream_ParityWithFilterOutsideFieldOwners(t *testing.T) {
	type recCand struct {
		fields   map[string]string
		servable bool
	}
	const (
		uuidA = "11111111-1111-4111-8111-111111111111"
		uuidB = "22222222-2222-4222-8222-222222222222"
		uuidX = "33333333-3333-4333-8333-333333333333"
		uuidY = "44444444-4444-4444-8444-444444444444"
		uuidZ = "99999999-9999-4999-8999-999999999999"
	)

	evalStream := func(cands []recCand, live map[string]string) ([]bool, bool) {
		n := len(cands)
		if n == 0 {
			return nil, false
		}
		if n == 1 || len(live) == 0 {
			return allTrueSlice(n), false
		}
		strongFields, weakFields := SplitOutsideOwnerFields(live, nil)
		matches := func(c recCand, req []OutsideOwnerField) bool {
			for _, f := range req {
				if v, ok := c.fields[f.Path]; !ok || v != f.Val {
					return false
				}
			}
			return true
		}

		strongStream := NewOutsideOwnerTierStream(strongFields)
		weakStream := NewOutsideOwnerTierStream(weakFields)
		for _, c := range cands {
			valFn := func(p string) (string, bool) {
				v, ok := c.fields[p]
				return v, ok
			}
			strongStream.Observe(valFn)
			if c.servable {
				weakStream.Observe(valFn)
			}
		}
		if strongStream.Contradicted() {
			return allTrueSlice(n), false
		}
		reqStrong, strongDecided := strongStream.RequiredFields()
		fits := allTrueSlice(n)
		if strongDecided {
			for i, c := range cands {
				if !matches(c, reqStrong) {
					fits[i] = false
				}
			}
			// Re-evaluate weak only over strong-surviving servable candidates.
			weakStream = NewOutsideOwnerTierStream(weakFields)
			for i, c := range cands {
				if fits[i] && c.servable {
					weakStream.Observe(func(p string) (string, bool) {
						v, ok := c.fields[p]
						return v, ok
					})
				}
			}
		}
		reqWeak, weakDecided := weakStream.RequiredFields()
		if weakDecided {
			for i, c := range cands {
				if fits[i] && c.servable && !matches(c, reqWeak) {
					fits[i] = false
				}
			}
		}
		return fits, strongDecided || weakDecided
	}

	cases := []struct {
		name  string
		cands []recCand
		live  map[string]string
	}{
		{
			name: "weak_exhausted_serves_next_unused",
			cands: []recCand{
				{servable: false, fields: map[string]string{"worker_no": "3", "run_id": uuidA}},
				{servable: true, fields: map[string]string{"worker_no": "4", "run_id": uuidB}},
				{servable: true, fields: map[string]string{"worker_no": "5", "run_id": uuidX}},
			},
			live: map[string]string{"worker_no": "3", "run_id": uuidZ},
		},
		{
			name: "weak_available_orders_first",
			cands: []recCand{
				{servable: true, fields: map[string]string{"worker_no": "4", "run_id": uuidB}},
				{servable: true, fields: map[string]string{"worker_no": "3", "run_id": uuidA}},
			},
			live: map[string]string{"worker_no": "3", "run_id": uuidZ},
		},
		{
			name: "weak_contradiction_eu_1_us_7_live_eu_7",
			cands: []recCand{
				{servable: true, fields: map[string]string{"region": "eu", "shard": "1"}},
				{servable: true, fields: map[string]string{"region": "us", "shard": "7"}},
			},
			live: map[string]string{"region": "eu", "shard": "7"},
		},
		{
			name: "weak_contradiction_resolved_by_third_candidate",
			cands: []recCand{
				{servable: true, fields: map[string]string{"region": "eu", "shard": "1"}},
				{servable: true, fields: map[string]string{"region": "us", "shard": "7"}},
				{servable: true, fields: map[string]string{"region": "eu", "shard": "7"}},
			},
			live: map[string]string{"region": "eu", "shard": "7"},
		},
		{
			name: "strong_used_blocks_other_unused",
			cands: []recCand{
				{servable: false, fields: map[string]string{"user_id": uuidA, "worker_no": "3"}},
				{servable: true, fields: map[string]string{"user_id": uuidB, "worker_no": "3"}},
			},
			live: map[string]string{"user_id": uuidA, "worker_no": "3"},
		},
		{
			name: "strong_contradiction_skips_weak_too",
			cands: []recCand{
				{servable: true, fields: map[string]string{"a": uuidA, "b": uuidX, "region": "eu"}},
				{servable: true, fields: map[string]string{"a": uuidB, "b": uuidY, "region": "us"}},
			},
			live: map[string]string{"a": uuidA, "b": uuidY, "region": "eu"},
		},
		{
			name: "strong_narrows_then_weak_orders_survivors",
			cands: []recCand{
				{servable: true, fields: map[string]string{"user_id": uuidA, "worker_no": "1"}},
				{servable: true, fields: map[string]string{"user_id": uuidA, "worker_no": "3"}},
				{servable: true, fields: map[string]string{"user_id": uuidB, "worker_no": "3"}},
			},
			live: map[string]string{"user_id": uuidA, "worker_no": "3"},
		},
		{
			name: "strong_narrows_then_weak_contradiction_keeps_strong",
			cands: []recCand{
				{servable: true, fields: map[string]string{"user_id": uuidA, "region": "eu", "shard": "1"}},
				{servable: true, fields: map[string]string{"user_id": uuidA, "region": "us", "shard": "7"}},
				{servable: true, fields: map[string]string{"user_id": uuidB, "region": "eu", "shard": "7"}},
			},
			live: map[string]string{"user_id": uuidA, "region": "eu", "shard": "7"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantFits, wantDecided := FilterOutsideFieldOwners(
				tc.cands,
				func(c recCand, p string) (string, bool) {
					v, ok := c.fields[p]
					return v, ok
				},
				func(c recCand) bool { return c.servable },
				tc.live,
				nil,
			)
			gotFits, gotDecided := evalStream(tc.cands, tc.live)
			if gotDecided != wantDecided || !slices.Equal(gotFits, wantFits) {
				t.Fatalf("stream mismatch: got=(decided=%v fits=%v), want=(decided=%v fits=%v)",
					gotDecided, gotFits, wantDecided, wantFits)
			}
		})
	}

	t.Run("multi_word_over_64_fields", func(t *testing.T) {
		live := make(map[string]string, 80)
		c0 := recCand{servable: true, fields: make(map[string]string, 80)}
		c1 := recCand{servable: true, fields: make(map[string]string, 80)}
		for i := 0; i < 80; i++ {
			k := fmt.Sprintf("f%03d", i)
			live[k] = fmt.Sprintf("v%d", i)
			c0.fields[k] = "other"
			c1.fields[k] = "other"
		}
		c1.fields["f075"] = live["f075"]
		cands := []recCand{c0, c1}
		wantFits, wantDecided := FilterOutsideFieldOwners(
			cands,
			func(c recCand, p string) (string, bool) { v, ok := c.fields[p]; return v, ok },
			func(c recCand) bool { return c.servable },
			live,
			nil,
		)
		gotFits, gotDecided := evalStream(cands, live)
		if !wantDecided || gotDecided != wantDecided || !slices.Equal(gotFits, wantFits) {
			t.Fatalf("multi-word mismatch: got=(%v,%v), want=(%v,%v)", gotDecided, gotFits, wantDecided, wantFits)
		}
	})
}
