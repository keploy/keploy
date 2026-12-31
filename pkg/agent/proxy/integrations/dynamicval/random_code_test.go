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
	hexUpper40 := makeDeterministicCodes("0123456789ABCDEF", 6, 38, 555)
	hexUpper40 = append(hexUpper40, "ABCDEF", "739104")
	base62_40 := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 6, 40, 606)

	maxLenRec := []string{
		strings.Repeat("A", MaxRandomCodeColumnLen),
		strings.Repeat("B", MaxRandomCodeColumnLen),
		strings.Repeat("C", MaxRandomCodeColumnLen),
		strings.Repeat("D", MaxRandomCodeColumnLen),
		strings.Repeat("E", MaxRandomCodeColumnLen),
		strings.Repeat("F", MaxRandomCodeColumnLen),
	}
	maxLenLive := strings.Repeat("G", MaxRandomCodeColumnLen)

	// 20 recordings with 18 distinct (90.0% >= 90%, 2 repeats): allowed.
	rec20At90Pct := makeDeterministicCodes("0123456789", 6, 18, 710)
	rec20At90Pct = append(rec20At90Pct, rec20At90Pct[0], rec20At90Pct[1])
	// 29 recordings with 27 distinct (93.1% >= 90%, 2 repeats): allowed.
	rec29At93Pct := makeDeterministicCodes("0123456789", 6, 27, 712)
	rec29At93Pct = append(rec29At93Pct, rec29At93Pct[0], rec29At93Pct[1])
	// 20 recordings with repeat at index 0 and 1 (19 distinct, 95%): allowed.
	rec20RepeatAt01 := makeDeterministicCodes("0123456789", 6, 19, 713)
	rec20RepeatAt01 = append([]string{rec20RepeatAt01[0]}, rec20RepeatAt01...)
	// 40 recordings with 36 distinct (90.0% >= 90%, 4 repeats): allowed.
	rec40At90Pct := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ", 6, 36, 715)
	for i := 0; i < 4; i++ {
		rec40At90Pct = append(rec40At90Pct, rec40At90Pct[i])
	}
	// 2,000 six-digit order_no recordings with 2 repeats (99.9%) and with
	// 200 repeats (exact 90.0% boundary): both allowed.
	rec2000TwoRepeats := makeDeterministicCodes("0123456789", 6, 1998, 720)
	rec2000TwoRepeats = append(rec2000TwoRepeats, rec2000TwoRepeats[0], rec2000TwoRepeats[1])
	rec2000At90Pct := makeDeterministicCodes("0123456789", 6, 1800, 730)
	for i := 0; i < 200; i++ {
		rec2000At90Pct = append(rec2000At90Pct, rec2000At90Pct[i])
	}

	cases := []struct {
		name      string
		fieldName string
		rec       []string
		live      string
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
			name: "40_inserts_hex_upper_mixed_live",
			rec:  hexUpper40,
			live: "DEAD01",
		},
		{
			name: "40_inserts_base62",
			rec:  base62_40,
			live: "z9Y8x7",
		},
		{
			name: "min_boundary_6_recordings_len_4_letters_only",
			rec:  []string{"XKQP", "BRTY", "LMNW", "DJFH", "QRST", "VXYZ"},
			live: "NPKM",
		},
		{
			name: "min_boundary_3_recordings_len_4_alnum",
			rec:  []string{"K7P2", "9B4M", "Z3W8"},
			live: "M4R8",
		},
		{
			name: "small_base62_nonhex_in_one_case_expands_both_cases",
			rec:  []string{"a1Z9", "b2Y8", "c3X7"},
			live: "z4A6",
		},
		{
			name: "letters_only_small_af_sample_allows_gz_live",
			rec:  []string{"ABCD", "BCDE", "CDEF", "DEFA", "EFAB", "FABC"},
			live: "GHIJ",
		},
		{
			name: "alnum_without_af_in_recorded_still_allows_af_live",
			rec:  []string{"G1H2", "J3K4", "M5N6"},
			live: "A7B8",
		},
		{
			name: "digits_here_and_letters_there_digits_live",
			rec:  []string{"K7P2QX", "GHIJKL", "123456"},
			live: "789012",
		},
		{
			name: "digits_here_and_letters_there_letters_live",
			rec:  []string{"GHIJKL", "123456", "234567"},
			live: "MNOPQR",
		},
		{
			name: "digits_here_and_letters_there_mixed_live",
			rec:  []string{"GHIJKL", "MNOPQR", "123456"},
			live: "A1B2C3",
		},
		{
			name: "max_len_boundary_256",
			rec:  maxLenRec,
			live: maxLenLive,
		},
		// >= 20 recordings: at least 90% distinct values allowed.
		{
			name:      "20_recordings_18_distinct_90pct_allowed_order_no",
			fieldName: "order_no",
			rec:       rec20At90Pct,
			live:      "000001",
		},
		{
			name:      "29_recordings_27_distinct_93pct_allowed_order_no",
			fieldName: "order_no",
			rec:       rec29At93Pct,
			live:      "000004",
		},
		{
			name:      "20_recordings_repeat_at_index_0_1_allowed_order_no",
			fieldName: "order_no",
			rec:       rec20RepeatAt01,
			live:      "000005",
		},
		{
			name: "40_recordings_36_distinct_90pct_allowed_letters_only",
			rec:  rec40At90Pct,
			live: "ZZZZZZ",
		},
		{
			name:      "2000_recordings_2_repeats_allowed_order_no",
			fieldName: "order_no",
			rec:       rec2000TwoRepeats,
			live:      "000002",
		},
		{
			name:      "2000_recordings_1800_distinct_exact_90pct_allowed_order_no",
			fieldName: "order_no",
			rec:       rec2000At90Pct,
			live:      "000003",
		},
		// Digits-on-both-sides allow-listed column/field names.
		{
			name:      "digits_both_sides_order_no",
			fieldName: "order_no",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_camel_orderNo",
			fieldName: "orderNo",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_invoice_nr",
			fieldName: "invoice_nr",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_tracking_num",
			fieldName: "tracking_num",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_order_number",
			fieldName: "orders.order_number",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_payment_ref",
			fieldName: "payment-ref",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_booking_reference",
			fieldName: "bookingReference",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_verify_code",
			fieldName: "`orders`.`verify_code`",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_otp",
			fieldName: "login_otp",
			rec:       []string{"4829", "1055", "7391"},
			live:      "6042",
		},
		{
			name:      "digits_both_sides_pin",
			fieldName: "card_pin",
			rec:       []string{"4829", "1055", "7391"},
			live:      "6042",
		},
		{
			name:      "digits_both_sides_serial",
			fieldName: "items[0].device_serial",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_bracketed_form_order_no",
			fieldName: "order[order_no]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_nested_bracketed_form_order_no",
			fieldName: "items[0][order_no]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_array_indexed_order_no",
			fieldName: "order_no[0]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_empty_array_suffix_serial",
			fieldName: "serial[]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_bracketed_form_and_index_order_no",
			fieldName: "order[order_no][0]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_sqlserver_bracket_order_no",
			fieldName: "[order_no]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_sqlserver_bracket_id",
			fieldName: "[id]",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_exact_id",
			fieldName: "id",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_quoted_id",
			fieldName: "`id`",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
		{
			name:      "digits_both_sides_uppercase_ID",
			fieldName: "ID",
			rec:       []string{"482913", "105577", "739104"},
			live:      "604281",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fn := tc.fieldName
			if fn == "" {
				fn = "code"
			}
			assertRandomCodeVerdict(t, tc.name, true, tc.rec, tc.live, Options{FieldName: fn}, VerdictUnclear)
		})
	}
}

func TestMatchRandomCodeColumnVerdict_CounterRowsAndRefusals(t *testing.T) {
	t.Parallel()

	overMaxRec := []string{
		strings.Repeat("A", MaxRandomCodeColumnLen+1),
		strings.Repeat("B", MaxRandomCodeColumnLen+1),
		strings.Repeat("C", MaxRandomCodeColumnLen+1),
		strings.Repeat("D", MaxRandomCodeColumnLen+1),
		strings.Repeat("E", MaxRandomCodeColumnLen+1),
		strings.Repeat("F", MaxRandomCodeColumnLen+1),
	}
	overMaxLive := strings.Repeat("G", MaxRandomCodeColumnLen+1)

	// Repeat-cap negative boundaries (< 20 -> all different; >= 20 -> >= 90%):
	// - 19 recordings with 1 repeat (below 20 -> 0 repeats allowed): refused.
	// - 20 recordings with 17 distinct (85% < 90%, 3 repeats): refused.
	// - 20 recordings with 1 value appearing 4 times (17 distinct, 3 repeats): refused.
	// - 29 recordings with 26 distinct (89.66% < 90%, 3 repeats): refused.
	// - 2,000 recordings with 1,799 distinct (89.95% < 90%, 201 repeats): refused.
	// - 20 recordings with 18 distinct where live equals a repeated value: refused.
	// - 20 recordings with 18 distinct where a repeated value is known: refused.
	rec19OneRepeat := makeDeterministicCodes("0123456789", 6, 18, 810)
	rec19OneRepeat = append(rec19OneRepeat, rec19OneRepeat[0])
	rec19LettersOneRepeat := makeDeterministicCodes("ABCDEFGHIJKLMNOPQRSTUVWXYZ", 6, 18, 815)
	rec19LettersOneRepeat = append(rec19LettersOneRepeat, rec19LettersOneRepeat[0])
	rec20Under90Pct := makeDeterministicCodes("0123456789", 6, 17, 820)
	rec20Under90Pct = append(rec20Under90Pct, rec20Under90Pct[0], rec20Under90Pct[1], rec20Under90Pct[2])
	rec20QuadRepeat := makeDeterministicCodes("0123456789", 6, 17, 825)
	rec20QuadRepeat = append(rec20QuadRepeat, rec20QuadRepeat[0], rec20QuadRepeat[0], rec20QuadRepeat[0])
	rec29Under90Pct := makeDeterministicCodes("0123456789", 6, 26, 828)
	rec29Under90Pct = append(rec29Under90Pct, rec29Under90Pct[0], rec29Under90Pct[1], rec29Under90Pct[2])
	rec2000Under90Pct := makeDeterministicCodes("0123456789", 6, 1799, 830)
	for i := 0; i < 201; i++ {
		rec2000Under90Pct = append(rec2000Under90Pct, rec2000Under90Pct[i])
	}
	rec20At90Pct := makeDeterministicCodes("0123456789", 6, 18, 840)
	rec20At90Pct = append(rec20At90Pct, rec20At90Pct[0], rec20At90Pct[1])

	sixLetters := []string{"XKQPMZ", "BRTYVN", "LMNWPQ", "QRSTUV", "WXYZAB", "CDEFGH"}

	cases := []struct {
		name    string
		isWrite bool
		rec     []string
		live    string
		opts    Options
	}{
		// Mandatory counter-rows for letters-only minimum (< 6 recordings).
		{
			name:    "counter_letters_only_3_statuses_open_done_paid_void_refused",
			isWrite: true,
			rec:     []string{"open", "done", "paid"},
			live:    "void",
		},
		{
			name:    "counter_letters_only_3_uppercase_statuses_refused",
			isWrite: true,
			rec:     []string{"ACTIVE", "PAUSED", "CLOSED"},
			live:    "LOCKED",
		},
		{
			name:    "counter_letters_only_5_recordings_refused",
			isWrite: true,
			rec:     []string{"open", "done", "paid", "sent", "held"},
			live:    "void",
		},
		{
			name:    "counter_letters_only_6_case_variants_of_two_words_refused",
			isWrite: true,
			rec:     []string{"OPEN", "open", "Open", "DONE", "done", "Done"},
			live:    "VOID",
		},

		// Mandatory counter-rows for repeats and < 20 / < 90% distinct thresholds.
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
			rec:     []string{"Alice", "Bob", "Charlie", "Diana", "Edward", "Fiona"},
			live:    "Grace",
		},
		{
			name:    "counter_titlecase_names_same_length_4",
			isWrite: true,
			rec:     []string{"John", "Mary", "Paul", "Mark", "Liam", "Noah"},
			live:    "Jane",
		},
		{
			name:    "counter_titlecase_names_same_length_5",
			isWrite: true,
			rec:     []string{"Alice", "Carol", "Diana", "Helen", "Julia", "Nadia"},
			live:    "Grace",
		},
		{
			name:    "counter_two_recordings_refused",
			isWrite: true,
			rec:     []string{"K7P2QX", "9B4M2L"},
			live:    "Z3W8RT",
		},
		{
			name:    "counter_one_recording_refused",
			isWrite: true,
			rec:     []string{"K7P2QX"},
			live:    "Z3W8RT",
		},
		{
			name:    "counter_zero_recordings_refused",
			isWrite: true,
			rec:     nil,
			live:    "Z3W8RT",
		},
		{
			name:    "counter_three_recordings_with_duplicate",
			isWrite: true,
			rec:     []string{"K7P2QX", "9B4M2L", "K7P2QX"},
			live:    "Z3W8RT",
		},
		{
			name:    "counter_19_recordings_1_repeat_refused",
			isWrite: true,
			rec:     rec19OneRepeat,
			live:    "000001",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "counter_19_letters_1_repeat_refused",
			isWrite: true,
			rec:     rec19LettersOneRepeat,
			live:    "ZZZZZZ",
		},
		{
			name:    "counter_20_recordings_17_distinct_under_90pct_refused",
			isWrite: true,
			rec:     rec20Under90Pct,
			live:    "000001",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "counter_20_recordings_quad_repeat_under_90pct_refused",
			isWrite: true,
			rec:     rec20QuadRepeat,
			live:    "000001",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "counter_29_recordings_26_distinct_under_90pct_refused",
			isWrite: true,
			rec:     rec29Under90Pct,
			live:    "000001",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "counter_2000_recordings_1799_distinct_under_90pct_refused",
			isWrite: true,
			rec:     rec2000Under90Pct,
			live:    "000001",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "counter_20_recordings_live_equals_repeated_value_refused",
			isWrite: true,
			rec:     rec20At90Pct,
			live:    rec20At90Pct[0],
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "counter_20_recordings_known_repeated_value_refused",
			isWrite: true,
			rec:     rec20At90Pct,
			live:    "000001",
			opts: Options{
				FieldName:    "order_no",
				IsKnownValue: func(v string) bool { return v == rec20At90Pct[0] },
			},
		},

		// Static-entity classes from dynamicval must stay refused.
		{
			name:    "static_entity_tenant_suffix_refused",
			isWrite: true,
			rec:     []string{"tenantA", "tenantB", "tenantC", "tenantD", "tenantE", "tenantF"},
			live:    "tenantG",
		},
		{
			name:    "static_entity_fiscal_quarter_refused",
			isWrite: true,
			rec:     []string{"2024Q1", "2024Q2", "2024Q3"},
			live:    "2024Q4",
		},
		{
			name:    "static_entity_version_token_refused",
			isWrite: true,
			rec:     []string{"v1rc1", "v1rc2", "v1rc3"},
			live:    "v1rc4",
		},

		// Mandatory counter-rows for digits-on-both-sides.
		{
			name:    "digits_counter_total_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "total"},
		},
		{
			name:    "digits_counter_amount_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "amount"},
		},
		{
			name:    "digits_counter_price_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "price"},
		},
		{
			name:    "digits_counter_qty_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "qty"},
		},
		{
			name:    "digits_counter_count_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "count"},
		},
		{
			name:    "digits_counter_balance_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "balance"},
		},
		{
			name:    "digits_counter_status_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "status"},
		},
		{
			name:    "digits_counter_customer_id_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "customer_id"},
		},
		{
			name:    "digits_counter_customerId_camel_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "customerId"},
		},
		{
			name:    "digits_counter_nested_customer_dot_id_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "customer.id"},
		},
		{
			name:    "digits_counter_bracketed_order_id_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "order[id]"},
		},
		{
			name:    "digits_counter_bracketed_order_customer_id_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "order[customer_id]"},
		},
		{
			name:    "digits_counter_delimiter_inside_brackets_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "total[x.code]"},
		},
		{
			name:    "digits_counter_unbalanced_brackets_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "order[order_no"},
		},
		{
			name:    "digits_counter_whitespace_in_brackets_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "serial[ ]"},
		},
		{
			name:    "digits_counter_underscore_id_refused",
			isWrite: true,
			rec:     []string{"1001", "2002", "3003"},
			live:    "4004",
			opts:    Options{FieldName: "_id"},
		},
		{
			name:    "digits_counter_unknown_empty_field_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: ""},
		},
		{
			name:    "digits_counter_positional_placeholder_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "$2"},
		},
		{
			name:    "digits_counter_trailing_digit_not_allowed_word",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "order_no_1"},
		},
		{
			name:    "digits_counter_substring_word_piano_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "piano"},
		},
		{
			name:    "digits_counter_substring_word_spin_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "spin"},
		},
		{
			name:    "digits_counter_order_no_known_recorded_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts: Options{
				FieldName:    "order_no",
				IsKnownValue: func(v string) bool { return v == "105577" },
			},
		},
		{
			name:    "digits_counter_order_no_only_2_recordings_refused",
			isWrite: true,
			rec:     []string{"482913", "105577"},
			live:    "604281",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "digits_counter_order_no_len_3_refused",
			isWrite: true,
			rec:     []string{"482", "105", "739"},
			live:    "604",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "digits_counter_order_no_read_refused",
			isWrite: false,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "digits_counter_order_no_letters_in_live_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "A04281",
			opts:    Options{FieldName: "order_no"},
		},
		{
			name:    "digits_counter_denied_digest_sha256_code_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "sha256_code"},
		},
		{
			name:    "digits_counter_bracketed_denied_digest_sha256_code_refused",
			isWrite: true,
			rec:     []string{"482913", "105577", "739104"},
			live:    "604281",
			opts:    Options{FieldName: "order[sha256_code]"},
		},
		{
			name:    "bracketed_denied_digest_payload_sha256_refused",
			isWrite: true,
			rec:     []string{"a1b2c3d4", "e5f60718", "9a0b1c2d"},
			live:    "3e4f5a6b",
			opts:    Options{FieldName: "payload[sha256]"},
		},
		{
			name:    "bracketed_empty_array_denied_digest_payload_sha256_refused",
			isWrite: true,
			rec:     []string{"a1b2c3d4", "e5f60718", "9a0b1c2d"},
			live:    "3e4f5a6b",
			opts:    Options{FieldName: "payload[sha256][]"},
		},

		// Writes-only enforcement.
		{
			name:    "read_call_always_refused",
			isWrite: false,
			rec:     sixLetters,
			live:    "DJFHKS",
		},

		// Length enforcement.
		{
			name:    "len_3_too_short",
			isWrite: true,
			rec:     []string{"A1B", "C2D", "E3F"},
			live:    "G4H",
		},
		{
			name:    "live_len_shorter_than_recorded",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHK",
		},
		{
			name:    "live_len_longer_than_recorded",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKSZ",
		},
		{
			name:    "over_max_len_refused",
			isWrite: true,
			rec:     overMaxRec,
			live:    overMaxLive,
		},

		// Alphabet mismatch (including hex-strict vs non-hex words) and non-alnum.
		{
			name:    "hex_lower_column_non_hex_word_active_refused",
			isWrite: true,
			rec:     []string{"a1b2c3", "d4e5f6", "9012ab"},
			live:    "active",
		},
		{
			name:    "hex_lower_column_non_hex_alnum_refused",
			isWrite: true,
			rec:     []string{"a1b2c3", "d4e5f6", "9012ab"},
			live:    "xyz999",
		},
		{
			name:    "hex_upper_column_non_hex_word_ACTIVE_refused",
			isWrite: true,
			rec:     []string{"A1B2C3", "D4E5F6", "9012AB"},
			live:    "ACTIVE",
		},
		{
			name:    "upper_column_lower_live_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "djfhks",
		},
		{
			name:    "lower_column_upper_live_refused",
			isWrite: true,
			rec:     []string{"xkqpmz", "brtyvn", "lmnwpq", "qrstuv", "wxyzab", "cdefgh"},
			live:    "DJFHKS",
		},
		{
			name:    "letters_only_column_alnum_live_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "K7P2QX",
		},
		{
			name:    "letters_only_column_digits_live_refused",
			isWrite: true,
			rec:     sixLetters,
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
			rec:     []string{"K7P-QX", "9B4-2L", "Z3W-RT"},
			live:    "M4R-Q1",
		},
		{
			name:    "underscore_in_live_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJF_KS",
		},
		{
			name:    "space_in_live_refused",
			isWrite: true,
			rec:     sixLetters,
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
			rec:     sixLetters,
			live:    "BRTYVN",
		},

		// Known-value, clear-count, incomplete index, denied field, and IBAN refusals.
		{
			name:    "known_recorded_value_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				IsKnownValue: func(v string) bool { return v == "BRTYVN" },
			},
		},
		{
			name:    "known_live_value_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				IsKnownValue: func(v string) bool { return v == "DJFHKS" },
			},
		},
		{
			name:    "known_live_in_other_recording_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				IsKnownRecordedValue: func(v string) bool { return v == "DJFHKS" },
			},
		},
		{
			name:    "live_seen_clear_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				SeenClear: func(v string) bool { return v == "DJFHKS" },
			},
		},
		{
			name:    "rec_clear_count_gt1_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				RecClearCount: func(v string) int {
					if v == "BRTYVN" {
						return 2
					}
					return 1
				},
			},
		},
		{
			name:    "live_clear_count_gt1_refused",
			isWrite: true,
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				LiveClearCount: func(v string) int {
					if v == "DJFHKS" {
						return 2
					}
					return 1
				},
			},
		},
		{
			name:    "inbound_field_value_on_recorded_refused",
			isWrite: true,
			rec:     sixLetters,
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
			rec:     sixLetters,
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
			rec:     sixLetters,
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
			rec:     sixLetters,
			live:    "DJFHKS",
			opts: Options{
				FieldName: "checksum",
			},
		},
		{
			name:    "denied_iban_field_refused",
			isWrite: true,
			rec:     sixLetters,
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

func TestLastIdentifierWordMatchesSplitIdentifierWords(t *testing.T) {
	t.Parallel()

	inputs := []string{
		"", "id", "ID", "order_no", "orderNo", "orderNO", "HTTPCode", "OTPCode",
		"XMLRef", "order-number", "customer_id", "customerId", "customerID",
		"order_no_1", "order_no2", "piano", "spin", "decode", "href", "_id",
		"order_no_", "__", "a1B2", "v2Ref", "ref_2", "deviceSerial",
	}
	for _, in := range inputs {
		words := splitIdentifierWords(in)
		want := ""
		if len(words) > 0 {
			want = words[len(words)-1]
		}
		got := strings.ToLower(lastIdentifierWord(in))
		if got != want {
			t.Fatalf("lastIdentifierWord(%q) = %q, want %q (words=%v)", in, got, want, words)
		}
	}
}

func TestRandomCodeColumn_KnownSetInterleavedCreateThenSelect(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	recCodes := []string{"XKQPMZ", "BRTYVN", "LMNWPQ", "K7P2QX"}

	// Interleaved Create-then-Select CRUD flow:
	//   t=1s INSERT #1 ('XKQPMZ') -> t=2s SELECT #1 returns 'XKQPMZ'
	//   t=3s INSERT #2 ('BRTYVN') -> t=4s SELECT #2 returns 'BRTYVN'
	//   t=5s INSERT #3 ('LMNWPQ') -> t=6s SELECT #3 returns 'LMNWPQ'
	//   t=7s INSERT #4 ('K7P2QX') -> t=8s SELECT #4 returns 'K7P2QX'
	// Each code was minted by the app in its INSERT BEFORE its SELECT, so
	// FromOutside is false while AnsweredBefore is true for later timestamps.
	// All four INSERT writes MUST still return VerdictUnclear even when the
	// caller passes opts.WasAnsweredBefore and each candidate's RecordedAt.
	for i, code := range recCodes {
		insStart := base.Add(time.Duration(2*i+1) * time.Second)
		insReq := NewKnownSet()
		insReq.AddRequest(code)
		insResp := NewKnownSet()
		insResp.AddAnswer("ok")
		ks.MergeMockOriginAt(insReq, insResp, insStart.UnixNano(), insStart.Add(10*time.Millisecond).UnixNano())

		selStart := base.Add(time.Duration(2*i+2) * time.Second)
		selReq := NewKnownSet()
		selReq.AddRequest("select_voucher")
		selResp := NewKnownSet()
		selResp.AddAnswer(code)
		ks.MergeMockOriginAt(selReq, selResp, selStart.UnixNano(), selStart.Add(50*time.Millisecond).UnixNano())
	}

	// Pre-existing answer value (arrived BEFORE any outgoing request) and
	// inbound value MUST disqualify any column containing them.
	ks.AddAnswer("ANSWR1")
	ks.AddInbound("INBND1")
	// Value from a different outgoing recording MUST be refused on live.
	otherReq := NewKnownSet()
	otherReq.AddRequest("OTHER9")
	ks.MergeMockOriginAt(otherReq, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())
	ks.Freeze()

	for i := range recCodes {
		opts := Options{
			FieldName:            "code",
			RecordedAt:           base.Add(time.Duration(2*i+1) * time.Second),
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}
		assertRandomCodeVerdict(t, fmt.Sprintf("interleaved_insert_%d_letters_live", i+1), true, recCodes, "DJFHKS", opts, VerdictUnclear)
		assertRandomCodeVerdict(t, fmt.Sprintf("interleaved_insert_%d_digits_live", i+1), true, recCodes, "847291", opts, VerdictUnclear)
	}

	optsLatest := Options{
		FieldName:            "code",
		RecordedAt:           base.Add(7 * time.Second),
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}
	assertRandomCodeVerdict(t, "live_same_as_recorded", true, recCodes, "XKQPMZ", optsLatest, VerdictDifferent)
	assertRandomCodeVerdict(t, "live_from_other_recording", true, recCodes, "OTHER9", optsLatest, VerdictDifferent)
	assertRandomCodeVerdict(t, "live_from_answer", true, recCodes, "ANSWR1", optsLatest, VerdictDifferent)
	assertRandomCodeVerdict(t, "live_from_inbound", true, recCodes, "INBND1", optsLatest, VerdictDifferent)
	assertRandomCodeVerdict(t, "recorded_contains_answer", true, []string{"XKQPMZ", "ANSWR1", "K7P2QX"}, "DJFHKS", optsLatest, VerdictDifferent)
	assertRandomCodeVerdict(t, "recorded_contains_inbound", true, []string{"XKQPMZ", "INBND1", "K7P2QX"}, "DJFHKS", optsLatest, VerdictDifferent)
}

func TestRandomCodeColumn_ShapeOnlyPrepAndPerTestIsolation(t *testing.T) {
	t.Parallel()

	sixLetters := []string{"XKQPMZ", "BRTYVN", "LMNWPQ", "QRSTUV", "WXYZAB", "CDEFGH"}

	// Shape-only preparation (no origin hooks at prepare time) must still
	// enforce origin hooks, field name changes, and incomplete index on MatchLive.
	col := PrepareRandomCodeColumn(sixLetters, Options{FieldName: "code"})
	if !col.Valid() {
		t.Fatalf("expected valid prepared column")
	}

	if v, _ := col.MatchLive(true, "DJFHKS", Options{
		FieldName:    "code",
		IsKnownValue: func(s string) bool { return s == "BRTYVN" },
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when live opts marks recorded value known, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{
		FieldName:           "voucher",
		IsInboundFieldValue: func(f, s string) bool { return f == "voucher" && s == "XKQPMZ" },
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when live opts marks recorded value inbound field value, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{
		FieldName: "code",
		RecClearCount: func(s string) int {
			if s == "LMNWPQ" {
				return 2
			}
			return 1
		},
	}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when live opts reports RecClearCount > 1, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{FieldName: "code", IndexIncomplete: true}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent on IndexIncomplete, got %v", v)
	}
	if v, _ := col.MatchLive(true, "DJFHKS", Options{FieldName: "sha256"}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent on denied field name, got %v", v)
	}

	// Digits-only column prepared with order_no must refuse if MatchLive is
	// called with a disallowed field name such as total or empty string.
	numCol := PrepareRandomCodeColumn([]string{"482913", "105577", "739104"}, Options{FieldName: "order_no"})
	if !numCol.Valid() {
		t.Fatalf("expected valid numeric order_no column")
	}
	if v, _ := numCol.MatchLive(true, "604281", Options{FieldName: "total"}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when MatchLive switches FieldName to total, got %v", v)
	}
	if v, _ := numCol.MatchLive(true, "604281", Options{FieldName: ""}); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent when MatchLive switches FieldName to empty, got %v", v)
	}

	// Separate per-test preparations (Test 1 vs Test 2 with different inbound
	// requests) must stay in exact parity with MatchRandomCodeColumnVerdict.
	optsTest1 := Options{
		FieldName:    "code",
		IsKnownValue: func(s string) bool { return s == "UNRELATED" },
	}
	optsTest2 := Options{
		FieldName:    "code",
		IsKnownValue: func(s string) bool { return s == "XKQPMZ" },
	}
	assertRandomCodeVerdict(t, "test1_unknown", true, sixLetters, "DJFHKS", optsTest1, VerdictUnclear)
	assertRandomCodeVerdict(t, "test2_inbound_known", true, sixLetters, "DJFHKS", optsTest2, VerdictDifferent)

	// Zero-value RandomCodeColumn is invalid and always refuses.
	var zero RandomCodeColumn
	if zero.Valid() {
		t.Fatalf("zero RandomCodeColumn must not be Valid")
	}
	if v, reason := zero.MatchLive(true, "DJFHKS", Options{}); v != VerdictDifferent || reason != "" {
		t.Fatalf("zero RandomCodeColumn.MatchLive = (%v,%q), want (VerdictDifferent,\"\")", v, reason)
	}
}

func TestRandomCodeColumn_2000WritesFastZeroAllocAndConcurrent(t *testing.T) {
	rec := makeDeterministicCodes("abcdefghijklmnopqrstuvwxyz0123456789", 6, 2000, 9001)
	live := makeDeterministicCodes("abcdefghijklmnopqrstuvwxyz0123456789", 6, 2000, 19001)
	recSet := make(map[string]struct{}, len(rec))
	for _, r := range rec {
		recSet[r] = struct{}{}
	}
	filteredLive := make([]string, 0, len(live))
	for _, l := range live {
		if _, dup := recSet[l]; !dup {
			filteredLive = append(filteredLive, l)
		}
	}

	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{
		FieldName:            "code",
		RecordedAt:           base,
		IsKnownValue:         func(string) bool { return false },
		IsKnownRecordedValue: func(v string) bool { _, ok := recSet[v]; return ok },
		WasAnsweredBefore:    func(string, time.Time) bool { return false },
	}
	col := PrepareRandomCodeColumn(rec, opts)
	if !col.Valid() {
		t.Fatalf("expected 2000-write column to be valid")
	}

	// Varying RecordedAt per candidate must NOT trigger any O(N) rescan.
	for i, l := range filteredLive {
		callOpts := opts
		callOpts.RecordedAt = base.Add(time.Duration(i+1) * time.Millisecond)
		v, reason := col.MatchLive(true, l, callOpts)
		if v != VerdictUnclear || reason != RandomCodeColumnReason {
			t.Fatalf("write %d (%s): got (%v,%q), want (VerdictUnclear,%q)", i, l, v, reason, RandomCodeColumnReason)
		}
	}

	if !raceDetectorEnabled {
		// Lowercase live value with non-nil hooks: MatchLive itself + callKnownFn
		// allocates 0 times per call.
		allocs := testing.AllocsPerRun(100, func() {
			v, _ := col.MatchLive(true, filteredLive[0], opts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocs != 0 {
			t.Fatalf("MatchLive (lowercase + hooks) allocated %.1f times per call, want 0", allocs)
		}

		// Uppercase live value with matching FieldName and nil hooks: MatchLive
		// allocates 0 times per call.
		upperOpts := Options{FieldName: "code"}
		upperCol := PrepareRandomCodeColumn([]string{"XKQPMZ", "BRTYVN", "LMNWPQ", "QRSTUV", "WXYZAB", "CDEFGH"}, upperOpts)
		allocsUpper := testing.AllocsPerRun(100, func() {
			v, _ := upperCol.MatchLive(true, "DJFHKS", upperOpts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocsUpper != 0 {
			t.Fatalf("MatchLive (uppercase) allocated %.1f times per call, want 0", allocsUpper)
		}

		// Numeric order_no column (including bracketed form field): MatchLive
		// and direct field-name parser both allocate 0 times per call.
		numOpts := Options{FieldName: "order[order_no]"}
		numCol := PrepareRandomCodeColumn([]string{"482913", "105577", "739104"}, numOpts)
		allocsNum := testing.AllocsPerRun(100, func() {
			v, _ := numCol.MatchLive(true, "604281", numOpts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocsNum != 0 {
			t.Fatalf("MatchLive (numeric order[order_no]) allocated %.1f times per call, want 0", allocsNum)
		}
		allocsField := testing.AllocsPerRun(100, func() {
			if !isAllowedNumericRandomCodeFieldName("order[order_no][]") {
				t.Fatalf("expected order[order_no][] to be allowed")
			}
		})
		if allocsField != 0 {
			t.Fatalf("isAllowedNumericRandomCodeFieldName allocated %.1f times per call, want 0", allocsField)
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
