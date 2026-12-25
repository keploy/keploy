package dynamicval

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func assertRandomCodeVerdict(t *testing.T, name string, isWrite bool, rec []string, live string, opts Options, want Verdict) {
	t.Helper()
	got, reason := MatchRandomCodeColumnVerdict(isWrite, rec, live, opts)
	if got != want {
		t.Fatalf("%s: MatchRandomCodeColumnVerdict = %v (reason=%q), want %v", name, got, reason, want)
	}
	if want == VerdictUnclear && reason == "" {
		t.Fatalf("%s: MatchRandomCodeColumnVerdict returned VerdictUnclear with empty reason", name)
	}
	if want == VerdictDifferent && reason != "" {
		t.Fatalf("%s: MatchRandomCodeColumnVerdict returned VerdictDifferent with non-empty reason %q", name, reason)
	}

	col := PrepareRandomCodeColumn(rec, opts)
	gotPrep, reasonPrep := col.MatchLive(isWrite, live, opts)
	if gotPrep != want {
		t.Fatalf("%s: PrepareRandomCodeColumn.MatchLive = %v (reason=%q), want %v", name, gotPrep, reasonPrep, want)
	}
	if gotPrep != got || reasonPrep != reason {
		t.Fatalf("%s: prepared/one-shot mismatch: prep=(%v,%q) vs oneshot=(%v,%q)", name, gotPrep, reasonPrep, got, reason)
	}
}

func makeDeterministicCodes(alphabet string, codeLen, count int, seed uint64) []string {
	out := make([]string, 0, count)
	seen := make(map[string]struct{}, count)
	s := seed
	n := uint64(len(alphabet))
	buf := make([]byte, codeLen)
	for len(out) < count {
		for i := 0; i < codeLen; i++ {
			s = s*6364136223846793005 + 1442695040888963407
			buf[i] = alphabet[(s>>33)%n]
		}
		code := string(buf)
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out
}

func TestMatchRandomCodeColumnVerdict_PositiveForms(t *testing.T) {
	t.Parallel()

	// 40 INSERTs with 6-character uppercase alphanumeric codes, explicitly
	// including all-letters and all-digits draws among the recorded values.
	alnumUpper40 := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 6, 38, 101)
	alnumUpper40 = append(alnumUpper40, "XKQPMZ", "847291")

	upper40 := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ", 6, 40, 202)
	lower40 := makeDeterministicCodes("abcdefghijklmnopqrstuvwxyz", 6, 40, 303)
	mixedLetters40 := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", 6, 40, 404)
	hexLower40 := makeDeterministicCodes("0123456789abcdef", 6, 38, 505)
	hexLower40 = append(hexLower40, "abcdef", "739104")
	base62_40 := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 6, 40, 606)

	maxLenRec := []string{
		strings.Repeat("A", MaxRandomCodeColumnLen),
		strings.Repeat("B", MaxRandomCodeColumnLen),
		strings.Repeat("C", MaxRandomCodeColumnLen),
	}
	maxLenLive := strings.Repeat("D", MaxRandomCodeColumnLen)

	cases := []struct {
		name string
		rec  []string
		live string
	}{
		{
			name: "40_inserts_alnum_upper_mixed_live",
			rec:  alnumUpper40,
			live: "M4R8Q1",
		},
		{
			name: "40_inserts_alnum_upper_letters_only_live",
			rec:  alnumUpper40,
			live: "DJFHKS",
		},
		{
			name: "40_inserts_alnum_upper_digits_only_live",
			rec:  alnumUpper40,
			live: "604281",
		},
		{
			name: "40_inserts_letters_upper_only",
			rec:  upper40,
			live: "DJFHKS",
		},
		{
			name: "40_inserts_letters_lower_only",
			rec:  lower40,
			live: "djfhks",
		},
		{
			name: "40_inserts_letters_mixed_case",
			rec:  mixedLetters40,
			live: "dJfHkS",
		},
		{
			name: "40_inserts_hex_lower_mixed_live",
			rec:  hexLower40,
			live: "dead01",
		},
		{
			name: "40_inserts_hex_lower_digits_only_live",
			rec:  hexLower40,
			live: "904821",
		},
		{
			name: "40_inserts_hex_lower_letters_only_live",
			rec:  hexLower40,
			live: "fedcba",
		},
		{
			name: "40_inserts_base62",
			rec:  base62_40,
			live: "z9Y8x7",
		},
		{
			name: "min_boundary_3_recordings_len_4_upper",
			rec:  []string{"XKQP", "BRTY", "LMNW"},
			live: "DJFH",
		},
		{
			name: "digits_here_and_letters_there_digits_live",
			rec:  []string{"ABCDEF", "GHIJKL", "123456"},
			live: "789012",
		},
		{
			name: "digits_here_and_letters_there_letters_live",
			rec:  []string{"ABCDEF", "123456", "234567"},
			live: "MNOPQR",
		},
		{
			name: "digits_here_and_letters_there_mixed_live",
			rec:  []string{"ABCDEF", "GHIJKL", "123456"},
			live: "A1B2C3",
		},
		{
			name: "max_len_boundary_256",
			rec:  maxLenRec,
			live: maxLenLive,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertRandomCodeVerdict(t, tc.name, true, tc.rec, tc.live, Options{FieldName: "code"}, VerdictUnclear)
		})
	}
}

func TestMatchRandomCodeColumnVerdict_CounterRowsAndRefusals(t *testing.T) {
	t.Parallel()

	overMaxRec := []string{
		strings.Repeat("A", MaxRandomCodeColumnLen+1),
		strings.Repeat("B", MaxRandomCodeColumnLen+1),
		strings.Repeat("C", MaxRandomCodeColumnLen+1),
	}
	overMaxLive := strings.Repeat("D", MaxRandomCodeColumnLen+1)

	cases := []struct {
		name    string
		isWrite bool
		rec     []string
		live    string
		opts    Options
	}{
		// Mandatory counter-rows.
		{
			name:    "counter_status_repeated_value",
			isWrite: true,
			rec:     []string{"ACTIVE", "PAUSED", "CLOSED", "ACTIVE"},
			live:    "LOCKED",
		},
		{
			name:    "counter_status_active_blocked_two_recordings_diff_len",
			isWrite: true,
			rec:     []string{"ACTIVE", "BLOCKED"},
			live:    "CLOSED",
		},
		{
			name:    "counter_status_active_blocked_three_recordings_diff_len",
			isWrite: true,
			rec:     []string{"ACTIVE", "BLOCKED", "CLOSED"},
			live:    "PAUSED",
		},
		{
			name:    "counter_names_different_lengths",
			isWrite: true,
			rec:     []string{"Alice", "Bob", "Charlie", "Diana"},
			live:    "Grace",
		},
		{
			name:    "counter_two_recordings_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN"},
			live:    "LMNWPQ",
		},
		{
			name:    "counter_one_recording_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ"},
			live:    "LMNWPQ",
		},
		{
			name:    "counter_zero_recordings_refused",
			isWrite: true,
			rec:     nil,
			live:    "LMNWPQ",
		},
		{
			name:    "counter_three_recordings_with_duplicate",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "XKQPMZ"},
			live:    "LMNWPQ",
		},
		{
			name:    "counter_many_recordings_with_late_duplicate",
			isWrite: true,
			rec:     append(makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ", 6, 20, 777), "AAAAAA", "AAAAAA"),
			live:    "ZZZZZZ",
		},

		// Writes-only enforcement.
		{
			name:    "read_call_always_refused",
			isWrite: false,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ", "QRSTUV"},
			live:    "DJFHKS",
		},

		// Length enforcement.
		{
			name:    "len_3_too_short",
			isWrite: true,
			rec:     []string{"ABC", "DEF", "GHI"},
			live:    "JKL",
		},
		{
			name:    "live_len_shorter_than_recorded",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHK",
		},
		{
			name:    "live_len_longer_than_recorded",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKSZ",
		},
		{
			name:    "over_max_len_refused",
			isWrite: true,
			rec:     overMaxRec,
			live:    overMaxLive,
		},

		// Pure-digit columns stay refused.
		{
			name:    "pure_digits_sequential_refused",
			isWrite: true,
			rec:     []string{"1001", "1002", "1003"},
			live:    "1004",
		},
		{
			name:    "pure_digits_6char_refused",
			isWrite: true,
			rec:     []string{"482910", "739104", "195823"},
			live:    "604281",
		},
		{
			name:    "pure_digits_compact_dates_refused",
			isWrite: true,
			rec:     []string{"20261223", "20261224", "20261225"},
			live:    "20261226",
		},
		{
			name:    "pure_digits_recorded_letters_live_refused",
			isWrite: true,
			rec:     []string{"482910", "739104", "195823"},
			live:    "XKQPMZ",
		},

		// Alphabet mismatch and non-alphanumeric rejection.
		{
			name:    "upper_column_lower_live_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "djfhks",
		},
		{
			name:    "lower_column_upper_live_refused",
			isWrite: true,
			rec:     []string{"xkqpmz", "brtyvn", "lmnwpq"},
			live:    "DJFHKS",
		},
		{
			name:    "letters_only_column_alnum_live_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "K7P2QX",
		},
		{
			name:    "letters_only_column_digits_live_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "847291",
		},
		{
			name:    "upper_alnum_column_lower_live_refused",
			isWrite: true,
			rec:     []string{"K7P2QX", "9B4M2L", "Z3W8RT"},
			live:    "k7p2qx",
		},
		{
			name:    "hyphen_in_recorded_refused",
			isWrite: true,
			rec:     []string{"XKQ-MZ", "BRT-VN", "LMN-PQ"},
			live:    "DJF-KS",
		},
		{
			name:    "underscore_in_live_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJF_KS",
		},
		{
			name:    "space_in_live_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJF KS",
		},
		{
			name:    "non_ascii_refused",
			isWrite: true,
			rec:     []string{"\xc3\xa4\xc3\xb6\xc3\xbc\xc3\x9f", "\xc3\xa9\xc3\xa8\xc3\xaa\xc3\xab", "\xc3\xa1\xc3\xa0\xc3\xa2\xc3\xa3"},
			live:    "\xc3\xb3\xc3\xb2\xc3\xb4\xc3\xb5",
		},

		// Live equals one of the recorded values (even without KnownSet).
		{
			name:    "live_equals_recorded_value_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "BRTYVN",
		},

		// Known-value, incomplete index, denied field, and IBAN refusals.
		{
			name:    "known_recorded_value_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				IsKnownValue: func(v string) bool { return v == "BRTYVN" },
			},
		},
		{
			name:    "known_live_value_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				IsKnownValue: func(v string) bool { return v == "DJFHKS" },
			},
		},
		{
			name:    "known_live_in_other_recording_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				IsKnownRecordedValue: func(v string) bool { return v == "DJFHKS" },
			},
		},
		{
			name:    "live_seen_clear_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				SeenClear: func(v string) bool { return v == "DJFHKS" },
			},
		},
		{
			name:    "answered_before_recorded_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				RecordedAt: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
				WasAnsweredBefore: func(v string, _ time.Time) bool {
					return v == "LMNWPQ"
				},
			},
		},
		{
			name:    "inbound_field_value_on_recorded_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				FieldName: "code",
				IsInboundFieldValue: func(field, v string) bool {
					return field == "code" && v == "XKQPMZ"
				},
			},
		},
		{
			name:    "inbound_field_value_on_live_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				FieldName: "code",
				IsInboundFieldValue: func(field, v string) bool {
					return field == "code" && v == "DJFHKS"
				},
			},
		},
		{
			name:    "incomplete_index_fails_closed",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				IndexIncomplete: true,
			},
		},
		{
			name:    "denied_digest_field_sha256_refused",
			isWrite: true,
			rec:     []string{"a1b2c3d4", "e5f60718", "9a0b1c2d"},
			live:    "3e4f5a6b",
			opts: Options{
				FieldName: "payload_sha256",
			},
		},
		{
			name:    "denied_digest_field_checksum_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				FieldName: "checksum",
			},
		},
		{
			name:    "denied_iban_field_refused",
			isWrite: true,
			rec:     []string{"XKQPMZ", "BRTYVN", "LMNWPQ"},
			live:    "DJFHKS",
			opts: Options{
				FieldName: "account_iban",
			},
		},
		{
			name:    "valid_ibans_in_unnamed_column_refused",
			isWrite: true,
			rec: []string{
				"DE89370400440532013000",
				"DE44500105175407324931",
				"DE27100777770209299700",
			},
			live: "DE02120300000000202051",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertRandomCodeVerdict(t, tc.name, tc.isWrite, tc.rec, tc.live, tc.opts, VerdictDifferent)
		})
	}
}

func TestRandomCodeColumn_KnownSetOriginIntegration(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	recCodes := []string{"XKQPMZ", "BRTYVN", "LMNWPQ", "K7P2QX"}

	// Simulate 4 recorded INSERTs where the app minted each code itself, then
	// a later SELECT that read those codes back (Create-then-Select).
	for i, code := range recCodes {
		req := NewKnownSet()
		req.AddRequest(code)
		resp := NewKnownSet()
		resp.AddAnswer("ok")
		ts := base.Add(time.Duration(i) * time.Second)
		ks.MergeMockOriginAt(req, resp, ts.UnixNano(), ts.Add(10*time.Millisecond).UnixNano())
	}
	selectReq := NewKnownSet()
	selectReq.AddRequest("select_vouchers")
	selectResp := NewKnownSet()
	for _, code := range recCodes {
		selectResp.AddAnswer(code)
	}
	selectStart := base.Add(20 * time.Second)
	ks.MergeMockOriginAt(selectReq, selectResp, selectStart.UnixNano(), selectStart.Add(50*time.Millisecond).UnixNano())

	// Also record a separate call with a known answer code and an inbound value.
	ks.AddAnswer("ANSWR1")
	ks.AddInbound("INBND1")
	// And another recorded outgoing request code from a different call.
	otherReq := NewKnownSet()
	otherReq.AddRequest("OTHER9")
	ks.MergeMockOriginAt(otherReq, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())
	ks.Freeze()

	optsAtInsert := Options{
		FieldName:            "code",
		RecordedAt:           base.Add(3 * time.Second),
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}

	// Fresh live code on INSERT (before the later SELECT): allowed as Unclear.
	assertRandomCodeVerdict(t, "fresh_insert_code", true, recCodes, "DJFHKS", optsAtInsert, VerdictUnclear)
	assertRandomCodeVerdict(t, "fresh_insert_digits_only_code", true, recCodes, "847291", optsAtInsert, VerdictUnclear)

	// Reusing an existing recorded code from this call OR another recorded call
	// OR a known answer/inbound value stays refused.
	assertRandomCodeVerdict(t, "live_same_as_recorded", true, recCodes, "XKQPMZ", optsAtInsert, VerdictDifferent)
	assertRandomCodeVerdict(t, "live_from_other_recording", true, recCodes, "OTHER9", optsAtInsert, VerdictDifferent)
	assertRandomCodeVerdict(t, "live_from_answer", true, recCodes, "ANSWR1", optsAtInsert, VerdictDifferent)
	assertRandomCodeVerdict(t, "live_from_inbound", true, recCodes, "INBND1", optsAtInsert, VerdictDifferent)

	// If any recorded value in the column came from an answer or inbound request,
	// the entire column is refused.
	assertRandomCodeVerdict(t, "recorded_contains_answer", true, []string{"XKQPMZ", "ANSWR1", "LMNWPQ"}, "DJFHKS", optsAtInsert, VerdictDifferent)
	assertRandomCodeVerdict(t, "recorded_contains_inbound", true, []string{"XKQPMZ", "INBND1", "LMNWPQ"}, "DJFHKS", optsAtInsert, VerdictDifferent)

	// A write recorded AFTER the SELECT returned those codes sees
	// WasAnsweredBefore == true and stays refused.
	optsAfterSelect := optsAtInsert
	optsAfterSelect.RecordedAt = base.Add(30 * time.Second)
	assertRandomCodeVerdict(t, "write_after_select_answered_before", true, recCodes, "DJFHKS", optsAfterSelect, VerdictDifferent)
}

func TestRandomCodeColumn_ShapeOnlyPrepStillEnforcesLiveOpts(t *testing.T) {
	t.Parallel()

	t1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(30 * time.Second)

	// Prepare shape-only (no origin hooks at prepare time).
	col := PrepareRandomCodeColumn([]string{"XKQPMZ", "BRTYVN", "LMNWPQ"}, Options{})
	if !col.Valid() {
		t.Fatalf("expected valid prepared column")
	}

	// Passing origin hooks at MatchLive time must still disqualify known
	// recorded values, answered-before recorded values, inbound field values,
	// incomplete index, and denied field names.
	if v, _ := col.MatchLive(true, "DJFHKS", Options{
		IsKnownValue: func(s string) bool { return s == "BRTYVN" },
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when live opts marks recorded value known, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{
		RecordedAt:        t2,
		WasAnsweredBefore: func(s string, _ time.Time) bool { return s == "LMNWPQ" },
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when live opts marks recorded value answered before, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{
		FieldName:           "voucher",
		IsInboundFieldValue: func(f, s string) bool { return f == "voucher" && s == "XKQPMZ" },
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when live opts marks recorded value inbound field value, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{IndexIncomplete: true}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent on IndexIncomplete, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{FieldName: "sha256"}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent on denied field name, got %v", v)
	}

	// Prepared with t1, then MatchLive called with later t2: must re-check
	// WasAnsweredBefore at t2.
	colAtT1 := PrepareRandomCodeColumn([]string{"XKQPMZ", "BRTYVN", "LMNWPQ"}, Options{
		RecordedAt: t1,
		WasAnsweredBefore: func(s string, at time.Time) bool {
			return s == "XKQPMZ" && !at.Before(t2)
		},
	})
	if !colAtT1.Valid() {
		t.Fatalf("expected valid column at t1")
	}
	if v, _ := colAtT1.MatchLive(true, "DJFHKS", Options{
		RecordedAt: t2,
		WasAnsweredBefore: func(s string, at time.Time) bool {
			return s == "XKQPMZ" && !at.Before(t2)
		},
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when MatchLive advances RecordedAt past answer time, got %v", v)
	}

	// Zero-value RandomCodeColumn is invalid and always refuses.
	var zero RandomCodeColumn
	if zero.Valid() {
		t.Fatalf("zero RandomCodeColumn must not be Valid")
	}
	if v, reason := zero.MatchLive(true, "DJFHKS", Options{}); v != VerdictDifferent || reason != "" {
		t.Fatalf("zero RandomCodeColumn.MatchLive = (%v,%q), want (VerdictDifferent,\"\")", v, reason)
	}
}

func TestRandomCodeColumn_2000WritesZeroAllocAndConcurrent(t *testing.T) {
	rec := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 6, 2000, 9001)
	live := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 6, 2000, 19001)
	recSet := make(map[string]struct{}, len(rec))
	for _, r := range rec {
		recSet[r] = struct{}{}
	}
	// Guarantee disjointness between live and rec for the test fixture.
	filteredLive := make([]string, 0, len(live))
	for _, l := range live {
		if _, dup := recSet[l]; !dup {
			filteredLive = append(filteredLive, l)
		}
	}

	opts := Options{
		FieldName:            "code",
		IsKnownValue:         func(string) bool { return false },
		IsKnownRecordedValue: func(v string) bool { _, ok := recSet[v]; return ok },
	}
	col := PrepareRandomCodeColumn(rec, opts)
	if !col.Valid() {
		t.Fatalf("expected 2000-write column to be valid")
	}

	for i, l := range filteredLive {
		v, reason := col.MatchLive(true, l, opts)
		if v != VerdictUnclear || reason != RandomCodeColumnReason {
			t.Fatalf("write %d (%s): got (%v,%q), want (VerdictUnclear,%q)", i, l, v, reason, RandomCodeColumnReason)
		}
	}

	if !raceDetectorEnabled {
		allocs := testing.AllocsPerRun(100, func() {
			v, _ := col.MatchLive(true, filteredLive[0], opts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocs != 0 {
			t.Fatalf("MatchLive allocated %.1f times per call, want 0", allocs)
		}
	}

	// Concurrent MatchLive under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				idx := (id*250 + i) % len(filteredLive)
				v, reason := col.MatchLive(true, filteredLive[idx], opts)
				if v != VerdictUnclear || reason != RandomCodeColumnReason {
					errCh <- fmt.Errorf("goroutine %d write %d: got (%v,%q)", id, idx, v, reason)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
