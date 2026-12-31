package dynamicval

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func phraseOpts(fieldName string, ks *KnownSet) Options {
	if ks == nil {
		ks = NewKnownSet()
		ks.Freeze()
	}
	return Options{
		FieldName:              fieldName,
		IsKnownValue:           ks.FromOutside,
		IsKnownRecordedValue:   ks.InRecordedSet,
		IsKnownWordOrPhrase:    ks.HasOutsideWordOrPhrase,
		IsKnownRecordedPhrase:  ks.HasRecordedPhrase,
		AnyKnownWordOrPhraseIn: ks.AnyOutsideWordOrPhraseIn,
	}
}

func assertGeneratedPhraseVerdict(t *testing.T, name string, isWrite bool, rec []string, live string, opts Options, want Verdict) {
	t.Helper()
	got, reason := MatchGeneratedPhraseColumnVerdict(isWrite, rec, live, opts)
	if got != want {
		t.Fatalf("%s: MatchGeneratedPhraseColumnVerdict = %v (reason=%q), want %v", name, got, reason, want)
	}
	if want == VerdictUnclear && reason == "" {
		t.Fatalf("%s: MatchGeneratedPhraseColumnVerdict returned VerdictUnclear with empty reason", name)
	}
	if want == VerdictDifferent && reason != "" {
		t.Fatalf("%s: MatchGeneratedPhraseColumnVerdict returned VerdictDifferent with non-empty reason %q", name, reason)
	}

	col := PrepareGeneratedPhraseColumn(rec, opts)
	gotPrep, reasonPrep := col.MatchLive(isWrite, live, opts)
	if gotPrep != want {
		t.Fatalf("%s: PrepareGeneratedPhraseColumn.MatchLive = %v (reason=%q), want %v", name, gotPrep, reasonPrep, want)
	}
	if gotPrep != got || reasonPrep != reason {
		t.Fatalf("%s: prepared/one-shot mismatch: prep=(%v,%q) vs oneshot=(%v,%q)", name, gotPrep, reasonPrep, got, reason)
	}
}

func makeDeterministicPhrases(count int, seed uint64) []string {
	adjs := []string{
		"Blue", "Red", "Green", "Amber", "Ivory", "Coral", "Slate", "Cedar",
		"Maple", "Silver", "Bronze", "Velvet", "Crisp", "Bright", "Calm", "Swift",
		"Solar", "Lunar", "Rustic", "Nordic", "Alpine", "Coastal", "Meadow", "Boreal",
	}
	mids := []string{
		"Garden", "Forest", "Harbor", "Canyon", "Valley", "Summit", "Orchard", "River",
		"Prairie", "Desert", "Island", "Timber", "Pebble", "Willow", "Birch", "Linen",
		"Cotton", "Granite", "Quartz", "Marble", "Copper", "Walnut", "Bamboo", "Studio",
	}
	nouns := []string{
		"Chair", "Table", "Lamp", "Desk", "Bench", "Stool", "Shelf", "Mirror",
		"Kettle", "Pitcher", "Lantern", "Basket", "Pillow", "Blanket", "Planter", "Cabinet",
		"Frame", "Tray", "Vessel", "Bowl", "Clock", "Stand", "Cradle", "Hammock",
	}
	out := make([]string, 0, count)
	seen := make(map[string]struct{}, count)
	s := seed
	for len(out) < count {
		s = s*6364136223846793005 + 1442695040888963407
		a := adjs[(s>>33)%uint64(len(adjs))]
		s = s*6364136223846793005 + 1442695040888963407
		m := mids[(s>>33)%uint64(len(mids))]
		s = s*6364136223846793005 + 1442695040888963407
		n := nouns[(s>>33)%uint64(len(nouns))]
		phrase := a + " " + m + " " + n
		if _, dup := seen[phrase]; dup {
			continue
		}
		seen[phrase] = struct{}{}
		out = append(out, phrase)
	}
	return out
}

func TestMatchGeneratedPhraseColumnVerdict_PositiveForms(t *testing.T) {
	t.Parallel()

	emptyKS := NewKnownSet()
	emptyKS.Freeze()

	sixThreeWord := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}
	sixTwoToFourWord := []string{
		"Blue Chair",
		"Red Velvet Sofa",
		"Bright Solar Desk Lamp",
		"Oak Table",
		"Warm Cedar Bench",
		"Crisp Linen Throw Pillow",
	}
	sixHyphenApostrophe := []string{
		"Eco-Friendly Oak Chair",
		"All-Season Patio Bench",
		"Heavy-Duty Steel Shelf",
		"Hand-Crafted Birch Table",
		"O'Connor Reading Lamp",
		"O\u2019Neill Study Desk",
	}
	sixUnicode := []string{
		"Caf\xc3\xa9 Noir Table",
		"Gr\xc3\xbcner Garten Stuhl",
		"Blauer Wald Tisch",
		"Rote Samt Lampe",
		"Heller Stein Spiegel",
		"Kleiner Holz Hocker",
	}

	rec10At90 := makeDeterministicPhrases(9, 101)
	rec10At90 = append(rec10At90, rec10At90[0])

	rec20At90 := makeDeterministicPhrases(18, 202)
	rec20At90 = append(rec20At90, rec20At90[0], rec20At90[1])

	rec2000At90 := makeDeterministicPhrases(1800, 303)
	for i := 0; i < 200; i++ {
		rec2000At90 = append(rec2000At90, rec2000At90[i])
	}

	sixWithShortPrepositions := []string{
		"Cup of Tea",
		"Box of Nails",
		"Jar of Honey",
		"Bag of Beans",
		"Pot of Herbs",
		"Tin of Mint",
	}
	shortWordKS := NewKnownSet()
	shortWordKS.AddInboundTokensFromText(`{"prep":"of","dir":"in"}`)
	shortWordKS.Freeze()

	// Both <6-byte AND >=6-byte JSON keys in an inbound request (including
	// passing the whole body to AddInbound like proxy.go:6362) MUST NOT poison
	// phrase words.
	jsonKeyKS := NewKnownSet()
	body := `{"table":1,"chair":2,"lamp":3,"garden_id":4,"silver":true,"coffee_maker":5}`
	jsonKeyKS.AddInbound(body)
	jsonKeyKS.AddInboundTokensFromText(body)
	jsonKeyKS.Freeze()

	// Large <=64 KiB JSON (~50 KB, <=512 leaves) must NOT poison phrase words
	// with JSON object keys like "garden", "silver", or "chair", and must NOT
	// trip the work-limit cut flag.
	var fiftyKBJSON strings.Builder
	fiftyKBJSON.WriteString(`{"garden":1,"silver":2,"table":3,"items":[`)
	for i := 0; i < 300; i++ {
		if i > 0 {
			fiftyKBJSON.WriteByte(',')
		}
		fmt.Fprintf(&fiftyKBJSON, `{"chair":"%s"}`, strings.Repeat("x", 150))
	}
	fiftyKBJSON.WriteString(`]}`)
	fiftyKBJSONKS := NewKnownSet()
	fiftyKBJSONKS.AddInboundTokensFromText(fiftyKBJSON.String())
	fiftyKBJSONKS.Freeze()

	// Recorded answer dates, RFC1123 timestamps, ISO timestamps, months, and
	// weekdays must never become known phrase words.
	dateAnsKS := NewKnownSet()
	dateAnsKS.AddAnswerScalar("Fri, 25 Dec 2026 10:00:00 GMT")
	dateAnsKS.AddAnswerScalar("2026-12-25T10:00:00Z")
	dateAnsKS.AddAnswerScalar("May")
	dateAnsKS.AddAnswerTokensFromText(`{"date":"Fri, 25 Dec 2026 10:00:00 GMT","month":"May","day":"Sun","ts":"2026-12-25T10:00:00Z"}`)
	dateAnsKS.Freeze()

	sixWithMaySun := []string{
		"May Sun Chair",
		"March Oak Table",
		"August Cedar Lamp",
		"Friday Harbor Desk",
		"Dec Meadow Bench",
		"Warm Birch Stool",
	}

	cases := []struct {
		name string
		rec  []string
		live string
		opts Options
	}{
		{
			name: "min_6_three_word_names",
			rec:  sixThreeWord,
			live: "Maple Forest Desk",
			opts: phraseOpts("product_name", emptyKS),
		},
		{
			name: "json_keys_short_and_long_do_not_poison_phrase_words",
			rec:  sixThreeWord,
			live: "Maple Forest Desk",
			opts: phraseOpts("product_name", jsonKeyKS),
		},
		{
			name: "fifty_kb_json_keys_do_not_poison_or_cut",
			rec:  sixThreeWord,
			live: "Maple Forest Desk",
			opts: phraseOpts("product_name", fiftyKBJSONKS),
		},
		{
			name: "recorded_answer_dates_months_weekdays_never_known",
			rec:  sixWithMaySun,
			live: "Sun May Lantern",
			opts: phraseOpts("product_name", dateAnsKS),
		},
		{
			name: "shared_app_minted_adjective_across_recordings_and_live",
			rec:  sixThreeWord,
			live: "Blue Cedar Table",
			opts: Options{
				FieldName:           "product_name",
				IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
				IsKnownRecordedValue: func(v string) bool {
					return v == "Blue" || v == "Cedar" || v == "Table" || v == "Blue Garden Chair"
				},
			},
		},
		{
			name: "mixed_2_3_4_word_phrases",
			rec:  sixTwoToFourWord,
			live: "Amber Harbor Desk",
			opts: phraseOpts("title", emptyKS),
		},
		{
			name: "two_word_live_in_three_word_column",
			rec:  sixThreeWord,
			live: "Ivory Stool",
			opts: phraseOpts("title", emptyKS),
		},
		{
			name: "four_word_live_in_three_word_column",
			rec:  sixThreeWord,
			live: "Nordic Birch Writing Desk",
			opts: phraseOpts("title", emptyKS),
		},
		{
			name: "hyphen_and_ascii_or_typographic_apostrophe_words",
			rec:  sixHyphenApostrophe,
			live: "Multi-Use Pine Cabinet",
			opts: phraseOpts("name", emptyKS),
		},
		{
			name: "unicode_letter_phrases",
			rec:  sixUnicode,
			live: "Gelber Fluss Stuhl",
			opts: phraseOpts("name", emptyKS),
		},
		{
			name: "10_recordings_9_distinct_exact_90pct",
			rec:  rec10At90,
			live: "Quiet Stone Lantern",
			opts: phraseOpts("name", emptyKS),
		},
		{
			name: "20_recordings_18_distinct_exact_90pct_allows_empty_field_name",
			rec:  rec20At90,
			live: "Quiet Stone Lantern",
			opts: phraseOpts("", emptyKS),
		},
		{
			name: "2000_recordings_1800_distinct_exact_90pct",
			rec:  rec2000At90,
			live: "Quiet Stone Lantern",
			opts: phraseOpts("name", emptyKS),
		},
		{
			name: "two_letter_known_word_does_not_disqualify",
			rec:  sixWithShortPrepositions,
			live: "Mug of Cocoa",
			opts: phraseOpts("name", shortWordKS),
		},
		{
			name: "repeat_at_index_0_and_1_at_10_recordings",
			rec:  append([]string{rec10At90[0]}, rec10At90[:9]...),
			live: "Quiet Stone Lantern",
			opts: phraseOpts("name", emptyKS),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertGeneratedPhraseVerdict(t, tc.name, true, tc.rec, tc.live, tc.opts, VerdictUnclear)
		})
	}
}

func TestMatchGeneratedPhraseColumnVerdict_CounterRowsAndRefusals(t *testing.T) {
	t.Parallel()

	emptyKS := NewKnownSet()
	emptyKS.Freeze()

	sixThreeWord := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}

	sixOrderEvents := []string{
		"Order Created",
		"Payment Received",
		"Order Packed",
		"Order Shipped",
		"Order Delivered",
		"Refund Issued",
	}

	rec9OneRepeat := makeDeterministicPhrases(8, 401)
	rec9OneRepeat = append(rec9OneRepeat, rec9OneRepeat[0])

	rec10TwoRepeats := makeDeterministicPhrases(8, 402)
	rec10TwoRepeats = append(rec10TwoRepeats, rec10TwoRepeats[0], rec10TwoRepeats[1])

	rec20Under90 := makeDeterministicPhrases(17, 403)
	rec20Under90 = append(rec20Under90, rec20Under90[0], rec20Under90[1], rec20Under90[2])

	rec10At90 := makeDeterministicPhrases(9, 404)
	rec10At90 = append(rec10At90, rec10At90[0])

	// 10 recordings with 6 distinct + 4 case-only variants (60% case-folded < 90%).
	rec10CaseFoldUnder90 := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
		"blue garden chair",
		"red velvet sofa",
		"oak dining table",
		"silver coffee maker",
	}

	overMax := strings.Repeat("a", 130) + " " + strings.Repeat("b", 130)

	cases := []struct {
		name    string
		isWrite bool
		rec     []string
		live    string
		opts    Options
	}{
		// Fail closed when IsKnownWordOrPhrase is nil.
		{
			name:    "nil_known_word_or_phrase_hook_fails_closed",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts:    Options{FieldName: "product_name"},
		},
		// Fixed status/event phrases (6..19 recordings): refused on enum field
		// names, empty field names, and positional placeholders ($1, ?, 0).
		{
			name:    "fixed_order_events_event_column_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("event", emptyKS),
		},
		{
			name:    "fixed_order_events_status_column_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("order_status", emptyKS),
		},
		{
			name:    "fixed_order_events_state_column_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("workflow_state", emptyKS),
		},
		{
			name:    "fixed_order_events_action_column_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("audit_action", emptyKS),
		},
		{
			name:    "fixed_order_events_event_name_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("event_name", emptyKS),
		},
		{
			name:    "fixed_order_events_eventName_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("eventName", emptyKS),
		},
		{
			name:    "fixed_order_events_status_text_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("status_text", emptyKS),
		},
		{
			name:    "fixed_order_events_event_title_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("event_title", emptyKS),
		},
		{
			name:    "fixed_order_events_empty_field_name_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("", emptyKS),
		},
		{
			name:    "fixed_order_events_positional_dollar1_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("$1", emptyKS),
		},
		{
			name:    "fixed_order_events_positional_qmark_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("?", emptyKS),
		},
		{
			name:    "fixed_order_events_positional_zero_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("0", emptyKS),
		},
		// Case-only change against a recorded phrase must stay refused.
		{
			name:    "case_only_change_ascii_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "blue garden chair",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "case_only_change_unicode_refused",
			isWrite: true,
			rec: []string{
				"Caf\xc3\xa9 Noir Table",
				"Gr\xc3\xbcner Garten Stuhl",
				"Blauer Wald Tisch",
				"Rote Samt Lampe",
				"Heller Stein Spiegel",
				"Kleiner Holz Hocker",
			},
			live: "caf\xc3\xa9 noir table",
			opts: phraseOpts("product_name", emptyKS),
		},
		// Writes only.
		{
			name:    "read_call_refused",
			isWrite: false,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		// Recording count < 6.
		{
			name:    "5_recordings_refused",
			isWrite: true,
			rec:     sixThreeWord[:5],
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "3_recordings_refused",
			isWrite: true,
			rec:     sixThreeWord[:3],
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "zero_recordings_refused",
			isWrite: true,
			rec:     nil,
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		// Distinctness < 90% and case-only duplicates.
		{
			name:    "6_recordings_1_repeat_refused",
			isWrite: true,
			rec:     append(append([]string{}, sixThreeWord[:5]...), sixThreeWord[0]),
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "9_recordings_1_repeat_88pct_refused",
			isWrite: true,
			rec:     rec9OneRepeat,
			live:    "Quiet Stone Lantern",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "10_recordings_2_repeats_80pct_refused",
			isWrite: true,
			rec:     rec10TwoRepeats,
			live:    "Quiet Stone Lantern",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "10_recordings_case_folded_60pct_under_90pct_refused",
			isWrite: true,
			rec:     rec10CaseFoldUnder90,
			live:    "Quiet Stone Lantern",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "20_recordings_17_distinct_85pct_refused",
			isWrite: true,
			rec:     rec20Under90,
			live:    "Quiet Stone Lantern",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "6_case_variants_of_two_phrases_refused",
			isWrite: true,
			rec: []string{
				"Blue Chair", "blue chair", "BLUE CHAIR",
				"Red Table", "red table", "RED TABLE",
			},
			live: "Oak Desk",
			opts: phraseOpts("product_name", emptyKS),
		},
		// Word count outside 2..4 & single-letter hyphen chains.
		{
			name:    "one_word_live_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Chair",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "five_word_live_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "The Quick Brown Fox Jumps",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "one_word_in_recorded_refused",
			isWrite: true,
			rec:     append(append([]string{}, sixThreeWord[:5]...), "Chair"),
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "five_words_in_recorded_refused",
			isWrite: true,
			rec:     append(append([]string{}, sixThreeWord[:5]...), "Very Large Oak Dining Table"),
			live:    "Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "single_letter_hyphen_chains_refused",
			isWrite: true,
			rec:     []string{"A-B-C D-E-F", "G-H-I J-K-L", "M-N-O P-Q-R", "S-T-U V-W-X", "A-C-E B-D-F", "G-I-K H-J-L"},
			live:    "X-Y-Z Q-R-S",
			opts:    phraseOpts("product_name", emptyKS),
		},
		// Digits, symbols, whitespace, over-long, tiny non-words.
		{
			name:    "digits_in_live_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Order 48213",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "digits_in_recorded_refused",
			isWrite: true,
			rec:     []string{"Order 1001", "Order 1002", "Order 1003", "Order 1004", "Order 1005", "Order 1006"},
			live:    "Order 1007",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "currency_amount_refused",
			isWrite: true,
			rec:     []string{"10 USD", "20 USD", "30 USD", "40 USD", "50 USD", "60 USD"},
			live:    "70 USD",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "email_or_symbol_in_live_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Alice alice@example.com",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "punctuation_in_live_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Blue Garden Chair!",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "leading_space_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    " Maple Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "double_space_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple  Forest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "newline_in_live_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple\nForest Desk",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "only_short_under_3_letter_words_refused",
			isWrite: true,
			rec:     []string{"aa bb", "cc dd", "ee ff", "gg hh", "ii jj", "kk ll"},
			live:    "mm nn",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "over_max_len_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    overMax,
			opts:    phraseOpts("product_name", emptyKS),
		},
		// Live equals recorded/repeated, incomplete index, denied field, clear counts.
		{
			name:    "live_equals_recorded_phrase_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Red Velvet Sofa",
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "live_equals_repeated_recorded_phrase_refused",
			isWrite: true,
			rec:     rec10At90,
			live:    rec10At90[0],
			opts:    phraseOpts("product_name", emptyKS),
		},
		{
			name:    "live_seen_clear_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts: Options{
				FieldName:           "product_name",
				IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
				SeenClear:           func(v string) bool { return v == "Maple Forest Desk" },
			},
		},
		{
			name:    "incomplete_index_fails_closed",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts: Options{
				FieldName:           "product_name",
				IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
				IndexIncomplete:     true,
			},
		},
		{
			name:    "denied_digest_field_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts:    phraseOpts("payload_checksum", emptyKS),
		},
		{
			name:    "bracketed_denied_digest_field_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts:    phraseOpts("payload[sha256][]", emptyKS),
		},
		{
			name:    "rec_clear_count_gt1_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts: Options{
				FieldName:           "product_name",
				IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
				RecClearCount: func(v string) int {
					if v == "Oak Dining Table" {
						return 2
					}
					return 1
				},
			},
		},
		{
			name:    "live_clear_count_gt1_refused",
			isWrite: true,
			rec:     sixThreeWord,
			live:    "Maple Forest Desk",
			opts: Options{
				FieldName:           "product_name",
				IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
				LiveClearCount: func(v string) int {
					if v == "Maple Forest Desk" {
						return 2
					}
					return 1
				},
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertGeneratedPhraseVerdict(t, tc.name, tc.isWrite, tc.rec, tc.live, tc.opts, VerdictDifferent)
		})
	}
}

// TestGeneratedPhraseColumn_RealInboundTokensAndMongoOrigin exercises the exact
// production ingestion paths (AddInbound + AddInboundTokensFromText with JSON
// bodies, URL paths with query params, prose with '=', real Keploy MongoDB
// SectionSingle envelopes, raw SQL INSERT literals, and interleaved
// Create-then-Select MergeMockOriginAt).
func TestGeneratedPhraseColumn_RealInboundTokensAndMongoOrigin(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("real_json_inbound_alice_smith_5byte_words_refused", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		body := `{"first_name":"Alice","last_name":"Smith"}`
		ks.AddInbound(body)
		ks.AddInboundTokensFromText(body)
		ks.Freeze()

		if ks.FromOutside("Alice") {
			t.Fatalf("expected FromOutside(\"Alice\") to stay false (6-byte floor preserved)")
		}
		if !ks.HasOutsideWordOrPhrase("Alice") || !ks.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("expected HasOutsideWordOrPhrase to index 5-byte JSON leaves Alice & Smith")
		}

		rec := []string{
			"Alice Smith",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
			"Henry Adams",
		}
		assertGeneratedPhraseVerdict(t, "alice_smith_joined", true, rec, "Smith Alice", phraseOpts("full_name", ks), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "alice_smith_changed_name", true, rec, "Grace Miller", phraseOpts("full_name", ks), VerdictDifferent)
	})

	t.Run("real_json_inbound_3byte_bob_lee_refused", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(`{"first":"Bob","last":"Lee"}`)
		ks.Freeze()

		rec := []string{
			"Bob Jones",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
			"Henry Adams",
		}
		assertGeneratedPhraseVerdict(t, "bob_3byte_word_refused", true, rec, "Grace Miller", phraseOpts("full_name", ks), VerdictDifferent)
	})

	t.Run("real_json_inbound_unicode_jose_garcia_refused", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("{\"first\":\"Jos\xc3\xa9\",\"last\":\"Garc\xc3\xada\"}")
		ks.Freeze()

		rec := []string{
			"Jos\xc3\xa9 Garc\xc3\xada",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
			"Henry Adams",
		}
		assertGeneratedPhraseVerdict(t, "unicode_jose_garcia_refused", true, rec, "Grace Miller", phraseOpts("full_name", ks), VerdictDifferent)
	})

	t.Run("real_json_inbound_whole_phrase_different_field_name_refused", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(`{"title":"Oak Desk"}`)
		ks.Freeze()

		rec := []string{
			"Oak Desk",
			"Red Velvet Sofa",
			"Blue Garden Chair",
			"Silver Coffee Maker",
			"Bright Solar Lamp",
			"Warm Cedar Bench",
		}
		assertGeneratedPhraseVerdict(t, "inbound_oak_desk_under_item_name_refused", true, rec, "Maple Forest Desk", phraseOpts("item_name", ks), VerdictDifferent)
	})

	t.Run("real_url_path_with_query_and_prose_with_equals", func(t *testing.T) {
		t.Parallel()
		urlKS := NewKnownSet()
		urlKS.AddInboundTokensFromText("/users/Alice/orders?page=1&last=Smith")
		urlKS.Freeze()

		rec := []string{
			"Blue Garden Chair",
			"Red Velvet Sofa",
			"Oak Dining Table",
			"Silver Coffee Maker",
			"Bright Solar Lamp",
			"Warm Cedar Bench",
		}
		assertGeneratedPhraseVerdict(t, "url_path_alice_refused", true, rec, "Alice Garden Lamp", phraseOpts("item_name", urlKS), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "url_query_smith_refused", true, rec, "Smith Garden Lamp", phraseOpts("item_name", urlKS), VerdictDifferent)

		methodURLKS := NewKnownSet()
		methodURLKS.AddInboundTokensFromText("GET /users/Alice/orders?page=1&last=Smith")
		methodURLKS.Freeze()
		assertGeneratedPhraseVerdict(t, "http_method_url_path_alice_refused", true, rec, "Alice Garden Lamp", phraseOpts("item_name", methodURLKS), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "http_method_url_query_smith_refused", true, rec, "Smith Garden Lamp", phraseOpts("item_name", methodURLKS), VerdictDifferent)

		proseKS := NewKnownSet()
		proseKS.AddInboundTokensFromText("User Alice Smith (id=42)")
		proseKS.Freeze()
		assertGeneratedPhraseVerdict(t, "prose_with_equals_alice_refused", true, rec, "Alice Garden Lamp", phraseOpts("item_name", proseKS), VerdictDifferent)

		// Non-JSON braced prose must still fall back to raw text indexing.
		bracedProseKS := NewKnownSet()
		bracedProseKS.AddInboundTokensFromText("{ user: Alice Smith }")
		bracedProseKS.Freeze()
		assertGeneratedPhraseVerdict(t, "non_json_braced_prose_alice_refused", true, rec, "Alice Garden Lamp", phraseOpts("item_name", bracedProseKS), VerdictDifferent)

		// English prose starting with Select / Update + apostrophes must NEVER
		// be misparsed as SQL single-quoted literals.
		for _, prose := range []string{
			"Select Alice's item or Bob's order",
			"Select Alice's item from Bob's store",
			"Update O'Brien's profile for Alice",
		} {
			pKS := NewKnownSet()
			pKS.AddInboundTokensFromText(prose)
			pKS.Freeze()
			if !pKS.HasOutsideWordOrPhrase("Alice") {
				t.Fatalf("prose %q dropped known word Alice", prose)
			}
			assertGeneratedPhraseVerdict(t, "prose_not_sql_"+prose, true, rec, "Alice Garden Lamp", phraseOpts("item_name", pKS), VerdictDifferent)
		}

		// JWT inside Authorization Bearer header and base64-JSON payload decode
		// string claims without indexing JSON keys or "Bearer".
		jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		jwtPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"42","name":"Alice Smith","chair":1}`))
		jwtKS := NewKnownSet()
		jwtKS.AddInboundFieldValue("Authorization", "Bearer "+jwtHdr+"."+jwtPay+".sig123456")
		jwtKS.Freeze()
		if !jwtKS.HasOutsideWordOrPhrase("Alice") || !jwtKS.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("JWT claims did not index Alice/Smith into outsidePhraseWordHashes")
		}
		if jwtKS.HasOutsideWordOrPhrase("chair") || jwtKS.HasOutsideWordOrPhrase("Bearer") {
			t.Fatalf("JWT JSON key or Bearer prefix leaked into outsidePhraseWordHashes")
		}
		assertGeneratedPhraseVerdict(t, "jwt_claim_alice_refused", true, rec, "Alice Garden Lamp", phraseOpts("item_name", jwtKS), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "jwt_non_claim_key_chair_allowed", true, rec, "Maple Forest Desk", phraseOpts("item_name", jwtKS), VerdictUnclear)

		// Standard padded base64-JSON tokens (both "=" and "==" trailing
		// padding, e.g. X-Endpoint-API-UserInfo) must not be misclassified as
		// form/KV strings before base64-JSON decoding runs.
		b64Pad2 := base64.StdEncoding.EncodeToString([]byte(`{"user":"Alice"}`)) // ends with "=="
		if !strings.HasSuffix(b64Pad2, "==") {
			t.Fatalf("expected == padding on %q", b64Pad2)
		}
		b64Pad1 := base64.StdEncoding.EncodeToString([]byte(`{"user":"Robert"}`)) // 17 bytes -> ends with single "="
		if !strings.HasSuffix(b64Pad1, "=") || strings.HasSuffix(b64Pad1, "==") {
			t.Fatalf("expected single = padding on %q", b64Pad1)
		}
		for _, tc := range []struct {
			name string
			tok  string
			word string
		}{
			{"pad2_double_eq", b64Pad2, "Alice"},
			{"pad1_single_eq", b64Pad1, "Robert"},
		} {
			ksIn := NewKnownSet()
			ksIn.AddInbound(tc.tok)
			ksIn.Freeze()
			if !ksIn.HasOutsideWordOrPhrase(tc.word) {
				t.Fatalf("%s AddInbound dropped %q", tc.name, tc.word)
			}
			ksFld := NewKnownSet()
			ksFld.AddInboundFieldValue("X-Endpoint-API-UserInfo", tc.tok)
			ksFld.Freeze()
			if !ksFld.HasOutsideWordOrPhrase(tc.word) {
				t.Fatalf("%s AddInboundFieldValue dropped %q", tc.name, tc.word)
			}
			ksTxt := NewKnownSet()
			ksTxt.AddInboundTokensFromText(tc.tok)
			ksTxt.Freeze()
			if !ksTxt.HasOutsideWordOrPhrase(tc.word) {
				t.Fatalf("%s AddInboundTokensFromText dropped %q", tc.name, tc.word)
			}
			assertGeneratedPhraseVerdict(t, tc.name+"_refused", true, rec, tc.word+" Garden Lamp", phraseOpts("item_name", ksTxt), VerdictDifferent)
		}

		// Multi-document NDJSON indexes every top-level JSON document, not only
		// the first object.
		ndjsonKS := NewKnownSet()
		ndjsonKS.AddInboundTokensFromText("{\"user\":\"Alice\"}\n{\"user\":\"Bob\"}\n")
		ndjsonKS.Freeze()
		if !ndjsonKS.HasOutsideWordOrPhrase("Alice") || !ndjsonKS.HasOutsideWordOrPhrase("Bob") {
			t.Fatalf("NDJSON dropped second document word Bob")
		}
		assertGeneratedPhraseVerdict(t, "ndjson_second_doc_bob_refused", true, rec, "Bob Garden Lamp", phraseOpts("item_name", ndjsonKS), VerdictDifferent)
	})

	t.Run("long_strings_nested_json_and_work_limits_fail_closed", func(t *testing.T) {
		t.Parallel()
		recNames := []string{
			"Alice Smith",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
			"Henry Adams",
		}
		recClean := []string{
			"Blue Garden Chair",
			"Red Velvet Sofa",
			"Oak Dining Table",
			"Silver Coffee Maker",
			"Bright Solar Lamp",
			"Warm Cedar Bench",
		}

		// Run A: GraphQL mutation string >256 bytes carrying inline user names
		// must index letter runs so joined full_name is refused.
		gqlQuery := `mutation CreateUserProfile { createUser(input: { firstName: "Alice", lastName: "Smith", ` +
			`department: "Operations", timezone: "UTC", locale: "en", newsletter: false, ` +
			`billingAddress: { lineOne: "100 Main", city: "Austin", postal: "78701" } }) { id fullName createdAt } }`
		if len(gqlQuery) <= MaxGeneratedPhraseLen {
			t.Fatalf("expected GraphQL query > %d bytes, got %d", MaxGeneratedPhraseLen, len(gqlQuery))
		}
		gqlBody := fmt.Sprintf(`{"query":%q}`, gqlQuery)
		gqlKS := NewKnownSet()
		gqlKS.AddInboundTokensFromText(gqlBody)
		gqlKS.Freeze()
		if !gqlKS.HasOutsideWordOrPhrase("Alice") || !gqlKS.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("GraphQL >256-byte query string dropped Alice/Smith")
		}
		assertGeneratedPhraseVerdict(t, "graphql_long_query_joined_name_refused", true, recNames, "Smith Alice", phraseOpts("full_name", gqlKS), VerdictDifferent)

		// Run B: Sign-up with >64 KiB base64 avatar before first_name/last_name
		// hits the 64 KiB cap -> sets phraseIndexCut -> MUST fail closed in all
		// entry points (one-shot, Prepare+MatchLive, Prepare+ForTest+MatchLive).
		photoBody := `{"avatar":"` + strings.Repeat("A", 70*1024) + `","first_name":"Alice","last_name":"Smith"}`
		photoKS := NewKnownSet()
		photoKS.AddInboundTokensFromText(photoBody)
		photoKS.Freeze()
		assertGeneratedPhraseVerdict(t, "over_64kib_avatar_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", photoKS), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "over_64kib_avatar_clean_col_fails_closed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", photoKS), VerdictDifferent)

		// Verify cut flag propagates through MergeOutsideFrom and MergeMockOriginAt.
		mergedOut := NewKnownSet()
		mergedOut.MergeOutsideFrom(photoKS)
		mergedOut.Freeze()
		assertGeneratedPhraseVerdict(t, "merged_outside_cut_fails_closed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", mergedOut), VerdictDifferent)

		ansCut := NewKnownSet()
		ansCut.AddAnswerTokensFromText(photoBody)
		setWithCutAns := NewKnownSet()
		setWithCutAns.MergeMockOriginAt(nil, ansCut, base.UnixNano(), base.UnixNano())
		setWithCutAns.Freeze()
		assertGeneratedPhraseVerdict(t, "merged_answer_cut_fails_closed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", setWithCutAns), VerdictDifferent)

		// Run C: SQS/SNS answer whose Body is JSON inside a JSON string (>256
		// bytes) walks the inner JSON (skipping inner keys like "chair") and
		// indexes "Alice"/"Smith".
		innerPayload := fmt.Sprintf(`{"chair":1,"table":2,"first_name":"Alice","last_name":"Smith","padding":"%s"}`, strings.Repeat("z", 240))
		sqsBody := fmt.Sprintf(`{"MessageId":"m1","Body":%q}`, innerPayload)
		sqsKS := NewKnownSet()
		sqsKS.AddAnswerTokensFromText(sqsBody)
		sqsKS.Freeze()
		if !sqsKS.HasOutsideWordOrPhrase("Alice") || !sqsKS.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("SQS/SNS nested JSON string dropped Alice/Smith")
		}
		if sqsKS.HasOutsideWordOrPhrase("chair") || sqsKS.HasOutsideWordOrPhrase("table") {
			t.Fatalf("SQS/SNS nested JSON keys leaked into outsidePhraseWordHashes")
		}
		assertGeneratedPhraseVerdict(t, "sqs_nested_json_alice_smith_refused", true, recNames, "Smith Alice", phraseOpts("full_name", sqsKS), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "sqs_nested_json_unrelated_phrase_allowed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", sqsKS), VerdictUnclear)

		// Name after 512th JSON string value hits the leaf cap -> fails closed.
		var manyLeaves strings.Builder
		manyLeaves.WriteString(`{"items":[`)
		for i := 0; i < 520; i++ {
			if i > 0 {
				manyLeaves.WriteByte(',')
			}
			fmt.Fprintf(&manyLeaves, `"v%d"`, i)
		}
		manyLeaves.WriteString(`],"first_name":"Alice","last_name":"Smith"}`)
		manyLeavesKS := NewKnownSet()
		manyLeavesKS.AddInboundTokensFromText(manyLeaves.String())
		manyLeavesKS.Freeze()
		assertGeneratedPhraseVerdict(t, "after_512_leaves_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", manyLeavesKS), VerdictDifferent)

		// JSON deeper than maxInboundFieldJSONDepth (8) hits depth cap -> fails closed.
		deepJSON := `{"a":{"b":{"c":{"d":{"e":{"f":{"g":{"h":{"i":{"first_name":"Alice"}}}}}}}}}}`
		deepKS := NewKnownSet()
		deepKS.AddInboundTokensFromText(deepJSON)
		deepKS.Freeze()
		assertGeneratedPhraseVerdict(t, "deep_json_past_depth_8_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", deepKS), VerdictDifferent)

		// >64 KiB numeric-prefix JSON hits 64 KiB cap -> fails closed.
		var bigNumJSON strings.Builder
		bigNumJSON.WriteString(`{"table":1,"nums":[`)
		for i := 0; i < 35000; i++ {
			if i > 0 {
				bigNumJSON.WriteByte(',')
			}
			bigNumJSON.WriteByte('1')
		}
		bigNumJSON.WriteString(`],"first_name":"Alice"}`)
		bigNumKS := NewKnownSet()
		bigNumKS.AddInboundTokensFromText(bigNumJSON.String())
		bigNumKS.Freeze()
		assertGeneratedPhraseVerdict(t, "over_64kib_numeric_prefix_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", bigNumKS), VerdictDifferent)

		// Exact 512 JSON string leaves (0 dropped) must stay UNCUT (not falsely
		// fail closed), while leaf #513 must fail closed.
		var exact512 strings.Builder
		exact512.WriteString(`{"items":[`)
		for i := 0; i < 512; i++ {
			if i > 0 {
				exact512.WriteByte(',')
			}
			fmt.Fprintf(&exact512, `"v%d"`, i)
		}
		exact512.WriteString(`]}`)
		exact512KS := NewKnownSet()
		exact512KS.AddInboundTokensFromText(exact512.String())
		exact512KS.Freeze()
		assertGeneratedPhraseVerdict(t, "exact_512_json_leaves_stays_uncut", true, recClean, "Maple Forest Desk", phraseOpts("product_name", exact512KS), VerdictUnclear)

		// 513-field form POST and 257 space-encoded-field form POST must mark
		// phraseIndexCut and fail closed instead of silently dropping Alice/Smith.
		var form513 strings.Builder
		for i := 0; i < 512; i++ {
			if i > 0 {
				form513.WriteByte('&')
			}
			fmt.Fprintf(&form513, "f%d=v%d", i, i)
		}
		form513.WriteString("&first_name=Alice&last_name=Smith")
		form513KS := NewKnownSet()
		form513KS.AddInboundTokensFromText(form513.String())
		form513KS.Freeze()
		assertGeneratedPhraseVerdict(t, "form_513_fields_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", form513KS), VerdictDifferent)

		var form257Space strings.Builder
		for i := 0; i < 257; i++ {
			if i > 0 {
				form257Space.WriteByte('&')
			}
			fmt.Fprintf(&form257Space, "item_%d=a+b", i)
		}
		form257Space.WriteString("&first_name=Alice&last_name=Smith")
		form257KS := NewKnownSet()
		form257KS.AddInboundTokensFromText(form257Space.String())
		form257KS.Freeze()
		assertGeneratedPhraseVerdict(t, "form_257_space_encoded_fields_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", form257KS), VerdictDifferent)

		// 513-literal bulk SQL INSERT must mark recordedPhraseCut and fail closed.
		var sql513 strings.Builder
		sql513.WriteString("INSERT INTO t (name) VALUES ")
		for i := 0; i < 512; i++ {
			if i > 0 {
				sql513.WriteByte(',')
			}
			fmt.Fprintf(&sql513, "('v%d')", i)
		}
		sql513.WriteString(",('Maple Forest Desk')")
		sql513Req := NewKnownSet()
		sql513Req.AddRequestTokensFromText(sql513.String())
		sql513Set := NewKnownSet()
		sql513Set.MergeMockOriginAt(sql513Req, nil, base.UnixNano(), base.UnixNano())
		sql513Set.Freeze()
		if !sql513Set.HasRecordedPhrase("Maple Forest Desk") {
			t.Fatalf("expected 513-literal SQL INSERT to mark recordedPhraseCut")
		}
		assertGeneratedPhraseVerdict(t, "sql_513_literals_fails_closed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", sql513Set), VerdictDifferent)

		// Plain text string leaf starting with "[10423]" inside JSON must NOT
		// lose "Alice Smith" or falsely cut unrelated columns.
		bracketSubjectKS := NewKnownSet()
		bracketSubjectKS.AddInboundTokensFromText(`{"subject":"[10423] Alice Smith"}`)
		bracketSubjectKS.Freeze()
		if !bracketSubjectKS.HasOutsideWordOrPhrase("Alice") || !bracketSubjectKS.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("bracket-prefixed JSON string leaf dropped Alice/Smith")
		}
		assertGeneratedPhraseVerdict(t, "bracket_subject_alice_smith_refused", true, recNames, "Smith Alice", phraseOpts("full_name", bracketSubjectKS), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "bracket_subject_unrelated_allowed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", bracketSubjectKS), VerdictUnclear)

		// Malformed top-level JSON (Python NaN) and malformed second NDJSON doc
		// must fail closed instead of dropping trailing fields.
		nanJSONKS := NewKnownSet()
		nanJSONKS.AddInboundTokensFromText(`{"first_name":"Alice","score":NaN,"last_name":"Smith"}`)
		nanJSONKS.Freeze()
		assertGeneratedPhraseVerdict(t, "malformed_nan_json_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", nanJSONKS), VerdictDifferent)

		badNDJSONKS := NewKnownSet()
		badNDJSONKS.AddInboundTokensFromText("{\"first_name\":\"Alice\"}\n{bad_json}\n")
		badNDJSONKS.Freeze()
		assertGeneratedPhraseVerdict(t, "malformed_second_ndjson_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", badNDJSONKS), VerdictDifferent)

		// >2048 words in plain text trips maxPhraseWordsPerText -> fails closed.
		var manyWords strings.Builder
		for i := 0; i < 2100; i++ {
			if i > 0 {
				manyWords.WriteByte(' ')
			}
			manyWords.WriteString("word")
		}
		manyWords.WriteString(" Alice Smith")
		manyWordsKS := NewKnownSet()
		manyWordsKS.AddInboundTokensFromText(manyWords.String())
		manyWordsKS.Freeze()
		assertGeneratedPhraseVerdict(t, "over_2048_words_fails_closed", true, recNames, "Smith Alice", phraseOpts("full_name", manyWordsKS), VerdictDifferent)

		// Invalid UTF-8 inside JSON (e.g. legacy Windows-1252 "Jos\xe9 Smith")
		// must still index surrounding ASCII words ("Smith") instead of
		// dropping the leaf.
		win1252KS := NewKnownSet()
		win1252KS.AddInboundTokensFromText("{\"customer\":\"Jos\xe9 Smith\"}")
		win1252KS.Freeze()
		if !win1252KS.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("Windows-1252 invalid UTF-8 JSON leaf dropped Smith")
		}
		assertGeneratedPhraseVerdict(t, "win1252_invalid_utf8_smith_refused", true, recNames, "Smith Alice", phraseOpts("full_name", win1252KS), VerdictDifferent)

		// Long answer timestamps up to maxTimestampLen (96 bytes), such as Node
		// Date.prototype.toString() and Java ZonedDateTime with [Region/Zone],
		// must be skipped as dates so "Standard", "Time", "New", and "York" do
		// not poison phrase words.
		longDateAnsKS := NewKnownSet()
		longDateAnsKS.AddAnswerScalar("Fri Dec 25 2026 01:05:00 GMT+0530 (India Standard Time)")
		longDateAnsKS.AddAnswerScalar("2026-12-25T10:15:30.123456789-05:00[America/New_York]")
		longDateAnsKS.AddAnswerTokensFromText(`{"nodeDate":"Fri Dec 25 2026 01:05:00 GMT+0530 (India Standard Time)","javaDate":"2026-12-25T10:15:30.123456789-05:00[America/New_York]"}`)
		longDateAnsKS.Freeze()
		for _, leaked := range []string{"India", "Standard", "Time", "America", "New", "York"} {
			if longDateAnsKS.HasOutsideWordOrPhrase(leaked) {
				t.Fatalf("long answer date word %q leaked into outsidePhraseWordHashes", leaked)
			}
		}
		assertGeneratedPhraseVerdict(t, "long_node_java_dates_do_not_poison_standard_new", true, recClean, "Standard New Desk", phraseOpts("product_name", longDateAnsKS), VerdictUnclear)

		// Direct oversized AddInboundFieldValue (>MaxJWTLen), paired long DB
		// cell (AddAnswerScalar + AddAnswerTokensFromText), and >64 KiB direct
		// AddInbound/AddAnswer/AddRequest calls index words or mark cut cleanly.
		bigFldKS := NewKnownSet()
		bigFldKS.AddInboundFieldValue("x-blob", strings.Repeat("x", MaxJWTLen+64)+" Alice")
		bigFldKS.Freeze()
		if !bigFldKS.HasOutsideWordOrPhrase("Alice") {
			t.Fatalf("oversized AddInboundFieldValue dropped Alice")
		}
		longCell := strings.Repeat("word ", 60) + "Alice"
		bigAnsKS := NewKnownSet()
		bigAnsKS.AddAnswerScalar(longCell)
		bigAnsKS.AddAnswerTokensFromText(longCell)
		bigAnsKS.Freeze()
		if !bigAnsKS.HasOutsideWordOrPhrase("Alice") {
			t.Fatalf("paired long DB cell dropped Alice")
		}
		over64DirectIn := NewKnownSet()
		over64DirectIn.AddInbound(photoBody)
		over64DirectIn.Freeze()
		assertGeneratedPhraseVerdict(t, "direct_add_inbound_over_64kib_fails_closed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", over64DirectIn), VerdictDifferent)
		over64DirectAns := NewKnownSet()
		over64DirectAns.AddAnswer(photoBody)
		over64DirectAns.Freeze()
		assertGeneratedPhraseVerdict(t, "direct_add_answer_over_64kib_fails_closed", true, recClean, "Maple Forest Desk", phraseOpts("product_name", over64DirectAns), VerdictDifferent)
		over64DirectReq := NewKnownSet()
		over64DirectReq.AddRequest(photoBody)
		over64DirectReq.Freeze()
		if !over64DirectReq.HasRecordedPhrase("Maple Forest Desk") {
			t.Fatalf("direct AddRequest >64KiB did not mark recordedPhraseCut")
		}

		// Reset clears both phraseIndexCut and recordedPhraseCut.
		resetKS := NewKnownSet()
		resetKS.AddInboundTokensFromText(photoBody)
		resetKS.AddRequestTokensFromText(photoBody)
		if !resetKS.HasOutsideWordOrPhrase("Maple") || !resetKS.HasRecordedPhrase("Maple Desk") {
			t.Fatalf("expected cut flags to fail closed before Reset")
		}
		resetKS.Reset()
		if resetKS.HasOutsideWordOrPhrase("Maple") || resetKS.HasRecordedPhrase("Maple Desk") {
			t.Fatalf("Reset did not clear phraseIndexCut / recordedPhraseCut")
		}
	})

	t.Run("real_keploy_mongo_section_single_and_sql_literal_and_create_select", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		recPhrases := []string{
			"Blue Garden Chair",
			"Red Velvet Sofa",
			"Oak Dining Table",
			"Silver Coffee Maker",
			"Bright Solar Lamp",
			"Warm Cedar Bench",
		}

		// Real Keploy MongoDB OP_MSG SectionSingle format (both msg: and
		// identifier/msgs: shapes), interleaved Create-then-Select.
		for i, p := range recPhrases {
			insStart := base.Add(time.Duration(2*i+1) * time.Second)
			insReq := NewKnownSet()
			insReq.AddRequestTokensFromText(fmt.Sprintf(`{ SectionSingle msg: {"insert":"items","documents":[{"name":%q}]} }`, p))
			insResp := NewKnownSet()
			insResp.AddAnswerTokensFromText(`{ SectionSingle msg: {"ok":1,"n":1} }`)
			ks.MergeMockOriginAt(insReq, insResp, insStart.UnixNano(), insStart.Add(10*time.Millisecond).UnixNano())

			selStart := base.Add(time.Duration(2*i+2) * time.Second)
			selReq := NewKnownSet()
			selReq.AddRequestTokensFromText(`{ SectionSingle msg: {"find":"items"} }`)
			selResp := NewKnownSet()
			selResp.AddAnswerTokensFromText(fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"name":%q}]}} }`, p))
			ks.MergeMockOriginAt(selReq, selResp, selStart.UnixNano(), selStart.Add(50*time.Millisecond).UnixNano())
		}

		// Real Mongo SectionSingle msg: (including a field whose value mentions
		// "msgs: [1,2]"), SectionSingle identifier/msgs:, and SectionSequence
		// identifier/objs: recordings from other calls.
		otherMsg := NewKnownSet()
		otherMsg.AddRequestTokensFromText(`{ SectionSingle msg: {"insert":"archive","documents":[{"name":"Other Desk Lamp","note":"msgs: [1,2]"}]} }`)
		ks.MergeMockOriginAt(otherMsg, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())

		otherMsgs := NewKnownSet()
		otherMsgs.AddRequestTokensFromText(`{ SectionSingle identifier: documents , msgs: [{"name":"Batch Floor Mirror"}] }`)
		ks.MergeMockOriginAt(otherMsgs, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())

		otherSeq := NewKnownSet()
		otherSeq.AddRequestTokensFromText(`{ SectionSequence identifier: documents , objs: [{"name":"Quiet Harbor Bench"}] }`)
		ks.MergeMockOriginAt(otherSeq, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())

		// Raw MySQL COM_QUERY INSERT (including leading trace comment) and
		// UPDATE with typed N'...' literal.
		sqlReq := NewKnownSet()
		sqlReq.AddRequestTokensFromText(`/*dddbs='x'*/ INSERT INTO products (name) VALUES ('Stored Pine Stool')`)
		ks.MergeMockOriginAt(sqlReq, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())

		sqlUpd := NewKnownSet()
		sqlUpd.AddRequestTokensFromText(`UPDATE products SET name = N'Carved Maple Shelf' WHERE id = 1`)
		ks.MergeMockOriginAt(sqlUpd, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())

		// Pre-existing answer (before any insert) with "Partner" and 3-byte scalar "Leo".
		ansReq := NewKnownSet()
		ansReq.AddRequestTokensFromText(`{ SectionSingle msg: {"find":"partners"} }`)
		ansResp := NewKnownSet()
		ansResp.AddAnswerTokensFromText(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"name":"Partner"}]}} }`)
		ansResp.AddAnswerScalar("Leo")
		ks.MergeMockOriginAt(ansReq, ansResp, base.UnixNano(), base.Add(5*time.Millisecond).UnixNano())
		ks.Freeze()

		// Confirm Mongo envelope/schema keys and SQL keywords/tables were NOT indexed.
		for _, leaked := range []string{"SectionSingle", "SectionSequence", "identifier", "documents", "cursor", "firstBatch", "products", "INSERT", "UPDATE"} {
			if ks.HasOutsideWordOrPhrase(leaked) {
				t.Fatalf("envelope/SQL token %q leaked into outsidePhraseWordHashes", leaked)
			}
		}

		// At base+1s (before the first SELECT at base+2s), app-generated
		// inserts are allowed while other recorded phrases and pre-existing
		// answers (Partner, Leo at base) stay refused.
		tBeforeSelect := base.Add(time.Second)
		opts := Options{
			FieldName:             "name",
			RecordedAt:            tBeforeSelect,
			IsKnownValue:          ks.FromOutside,
			IsKnownRecordedValue:  ks.InRecordedSet,
			IsKnownWordOrPhrase:   func(v string) bool { return ks.HasOutsideWordOrPhraseAt(v, tBeforeSelect) },
			IsKnownRecordedPhrase: ks.HasRecordedPhrase,
			AnyKnownWordOrPhraseIn: func(h []uint64) bool {
				return ks.AnyOutsideWordOrPhraseInAt(h, tBeforeSelect)
			},
		}
		assertGeneratedPhraseVerdict(t, "interleaved_mongo_fresh_live", true, recPhrases, "Maple Forest Desk", opts, VerdictUnclear)
		assertGeneratedPhraseVerdict(t, "mongo_section_single_msg_with_msgs_in_note_refused", true, recPhrases, "Other Desk Lamp", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "mongo_section_single_msgs_other_phrase_refused", true, recPhrases, "Batch Floor Mirror", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "mongo_section_sequence_objs_other_phrase_refused", true, recPhrases, "Quiet Harbor Bench", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "mysql_commented_insert_other_phrase_refused", true, recPhrases, "Stored Pine Stool", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "mysql_update_n_literal_other_phrase_refused", true, recPhrases, "Carved Maple Shelf", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "answer_word_partner_refused", true, recPhrases, "Partner Forest Desk", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "answer_3byte_scalar_leo_refused", true, recPhrases, "Leo Forest Desk", opts, VerdictDifferent)

		// At base+3s (AFTER the first SELECT at base+2s returned "Blue Garden
		// Chair"), querying the column fails closed because a phrase word was
		// answered before this write.
		tAfterSelect := base.Add(3 * time.Second)
		optsAfter := opts
		optsAfter.RecordedAt = tAfterSelect
		optsAfter.IsKnownWordOrPhrase = func(v string) bool { return ks.HasOutsideWordOrPhraseAt(v, tAfterSelect) }
		optsAfter.AnyKnownWordOrPhraseIn = func(h []uint64) bool { return ks.AnyOutsideWordOrPhraseInAt(h, tAfterSelect) }
		assertGeneratedPhraseVerdict(t, "after_select_refused", true, recPhrases, "Maple Forest Desk", optsAfter, VerdictDifferent)
	})
}

func TestGeneratedPhraseColumn_LateHookFallbackAndForTestParity(t *testing.T) {
	t.Parallel()

	emptyKS := NewKnownSet()
	emptyKS.Freeze()
	rec := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}

	// Direct AddInboundFieldValue populates outsidePhraseWordHashes so
	// HasOutsideWordOrPhrase / AnyOutsideWordOrPhraseIn catch it without
	// per-phrase SHA-256 hashing at ForTest / MatchLive time.
	directFieldKS := NewKnownSet()
	directFieldKS.AddInboundFieldValue("x-title", "Cedar")
	directFieldKS.Freeze()
	col := PrepareGeneratedPhraseColumn(rec, Options{
		FieldName:           "product_name",
		IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
	})
	if !col.Valid() {
		t.Fatalf("expected valid prepared column")
	}
	if tc := col.ForTest(phraseOpts("product_name", directFieldKS)); tc.Valid() {
		t.Fatalf("expected ForTest to invalidate column on direct AddInboundFieldValue word Cedar")
	}
	if v, _ := col.MatchLive(true, "Maple Cedar Desk", phraseOpts("product_name", directFieldKS)); v != VerdictDifferent {
		t.Fatalf("expected MatchLive to refuse direct AddInboundFieldValue word Cedar, got %v", v)
	}

	// Late RecClearCount > 1 on both normal and case-variant duplicate recorded
	// entries MUST stay in exact parity with MatchGeneratedPhraseColumnVerdict.
	if v, _ := col.MatchLive(true, "Maple Forest Desk", Options{
		FieldName:           "product_name",
		IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
		RecClearCount: func(s string) int {
			if s == "Oak Dining Table" {
				return 2
			}
			return 1
		},
	}); v != VerdictDifferent {
		t.Fatalf("expected late RecClearCount > 1 to refuse, got %v", v)
	}

	rec10CaseDup := []string{
		"Blue Garden Chair",
		"blue garden chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
		"Quiet Stone Lantern",
		"Fresh Pine Stool",
		"Amber Glass Vase",
	}
	caseDupCol := PrepareGeneratedPhraseColumn(rec10CaseDup, Options{
		FieldName:           "product_name",
		IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
	})
	if !caseDupCol.Valid() {
		t.Fatalf("expected 10-recording column with 1 case-variant repeat to be valid")
	}
	lateCaseOpts := Options{
		FieldName:           "product_name",
		IsKnownWordOrPhrase: emptyKS.HasOutsideWordOrPhrase,
		RecClearCount: func(s string) int {
			if s == "blue garden chair" {
				return 2
			}
			return 1
		},
	}
	if v, _ := MatchGeneratedPhraseColumnVerdict(true, rec10CaseDup, "Maple Forest Desk", lateCaseOpts); v != VerdictDifferent {
		t.Fatalf("one-shot verdict on case-variant RecClearCount = %v, want VerdictDifferent", v)
	}
	if v, _ := caseDupCol.MatchLive(true, "Maple Forest Desk", lateCaseOpts); v != VerdictDifferent {
		t.Fatalf("prepared MatchLive on late case-variant RecClearCount = %v, want VerdictDifferent", v)
	}
	if tc := caseDupCol.ForTest(lateCaseOpts); tc.Valid() {
		t.Fatalf("ForTest on late case-variant RecClearCount must invalidate column")
	}

	// MergeOutsideFrom preserves outsidePhraseWordHashes atomically.
	src := NewKnownSet()
	src.AddInboundTokensFromText(`{"first":"Bob"}`)
	src.Freeze()
	dst := NewKnownSet()
	dst.MergeOutsideFrom(src)
	dst.Freeze()
	if !dst.HasOutsideWordOrPhrase("Bob") {
		t.Fatalf("MergeOutsideFrom lost outsidePhraseWordHashes entry Bob")
	}

	// AddTokenAnswer is covered by AnyOutsideWordOrPhraseIn / ForTest parity.
	tokKS := NewKnownSet()
	tokKS.AddTokenAnswer("POST:/auth", "Velvet")
	tokKS.Freeze()
	tokCol := col.ForTest(phraseOpts("product_name", tokKS))
	if tokCol.Valid() {
		t.Fatalf("expected ForTest to invalidate column on AddTokenAnswer word Velvet")
	}

	var zero GeneratedPhraseColumn
	if zero.Valid() {
		t.Fatalf("zero GeneratedPhraseColumn must not be Valid")
	}
	if v, reason := zero.MatchLive(true, "Maple Forest Desk", phraseOpts("product_name", emptyKS)); v != VerdictDifferent || reason != "" {
		t.Fatalf("zero GeneratedPhraseColumn.MatchLive = (%v,%q), want (VerdictDifferent,\"\")", v, reason)
	}
}

func TestGeneratedPhraseColumn_SetWideForTestAnd2000x2000Speed(t *testing.T) {
	rec := makeDeterministicPhrases(2000, 9101)
	live := makeDeterministicPhrases(2000, 19101)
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

	// Whole-index build timing over 2,000 JSON recordings.
	idxStart := time.Now()
	setKS := NewKnownSet()
	for _, r := range rec {
		setKS.AddRequestTokensFromText(fmt.Sprintf(`{"name":%q}`, r))
	}
	setKS.Freeze()
	idxElapsed := time.Since(idxStart)
	if !raceDetectorEnabled && idxElapsed > 500*time.Millisecond {
		t.Fatalf("indexing 2000 JSON recordings took %v, want < 500ms", idxElapsed)
	}

	setOpts := phraseOpts("name", setKS)
	setCol := PrepareGeneratedPhraseColumn(rec, setOpts)
	if !setCol.Valid() {
		t.Fatalf("expected 2000-write set-wide phrase column to be valid")
	}

	cleanIn := NewKnownSet()
	cleanIn.AddInboundTokensFromText(`{"category":"Widget","ref":"99210"}`)
	cleanIn.AddInboundFieldValue("x-request-mode", "normal")
	cleanIn.Freeze()
	if !cleanIn.HasInboundFieldValues() {
		t.Fatalf("expected realistic inbound KnownSet to hold inbound field values")
	}
	cleanTestOpts := Options{
		FieldName:             "name",
		PhraseScopeOwner:      cleanIn,
		IsKnownValue:          func(v string) bool { return cleanIn.FromOutside(v) || setKS.FromOutside(v) },
		IsKnownRecordedValue:  setKS.InRecordedSet,
		IsKnownWordOrPhrase:   func(v string) bool { return cleanIn.HasOutsideWordOrPhrase(v) || setKS.HasOutsideWordOrPhrase(v) },
		IsKnownRecordedPhrase: setKS.HasRecordedPhrase,
		IsInboundFieldValue:   cleanIn.HasInboundFieldValue,
		AnyKnownWordOrPhraseIn: func(h []uint64) bool {
			return cleanIn.AnyOutsideWordOrPhraseIn(h) || setKS.AnyOutsideWordOrPhraseIn(h)
		},
	}

	poisonIn := NewKnownSet()
	poisonIn.AddInboundTokensFromText(`{"color":"Blue"}`)
	poisonIn.Freeze()
	poisonTestOpts := Options{
		FieldName:             "name",
		PhraseScopeOwner:      poisonIn,
		IsKnownValue:          func(v string) bool { return poisonIn.FromOutside(v) || setKS.FromOutside(v) },
		IsKnownRecordedValue:  setKS.InRecordedSet,
		IsKnownWordOrPhrase:   func(v string) bool { return poisonIn.HasOutsideWordOrPhrase(v) || setKS.HasOutsideWordOrPhrase(v) },
		IsKnownRecordedPhrase: setKS.HasRecordedPhrase,
		IsInboundFieldValue:   poisonIn.HasInboundFieldValue,
		AnyKnownWordOrPhraseIn: func(h []uint64) bool {
			return poisonIn.AnyOutsideWordOrPhraseIn(h) || setKS.AnyOutsideWordOrPhraseIn(h)
		},
	}

	// Specialize 2,000 times (simulating 2,000 open tests sharing 2,000
	// recordings) via ForTest - O(min(|inbound|, |recorded|)) per test.
	start := time.Now()
	var testCol GeneratedPhraseColumn
	for i := 0; i < 2000; i++ {
		testCol = setCol.ForTest(cleanTestOpts)
		if !testCol.Valid() {
			t.Fatalf("clean test %d unexpectedly invalidated", i)
		}
	}
	forTestElapsed := time.Since(start)
	if !raceDetectorEnabled && forTestElapsed > 500*time.Millisecond {
		t.Fatalf("2000x ForTest over 2000 recordings took %v, expected well under 500ms", forTestElapsed)
	}

	poisonCol := setCol.ForTest(poisonTestOpts)
	if poisonCol.Valid() {
		t.Fatalf("expected ForTest to invalidate column when inbound carries word Blue")
	}
	if v, _ := poisonCol.MatchLive(true, filteredLive[0], poisonTestOpts); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent for poisoned test column, got %v", v)
	}

	for i, l := range filteredLive {
		v, reason := testCol.MatchLive(true, l, cleanTestOpts)
		if v != VerdictUnclear || reason != GeneratedPhraseColumnReason {
			t.Fatalf("write %d (%s): got (%v,%q), want (VerdictUnclear,%q)", i, l, v, reason, GeneratedPhraseColumnReason)
		}
	}

	// Honest allocation checks with real KnownSet hooks (non-race).
	if !raceDetectorEnabled {
		allocsLower := testing.AllocsPerRun(100, func() {
			v, _ := testCol.MatchLive(true, "quiet stone lantern", cleanTestOpts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocsLower != 0 {
			t.Fatalf("MatchLive (lowercase + real KnownSet hooks) allocated %.1f times per call, want 0", allocsLower)
		}

		// TitleCase with real KnownSet hooks: only callKnownFn(IsKnownRecordedValue, live)
		// lowercases the whole uppercase live string (<= 1 alloc per call; word checks
		// via HasOutsideWordOrPhrase allocate 0 times even on TitleCase).
		allocsTitle := testing.AllocsPerRun(100, func() {
			v, _ := testCol.MatchLive(true, "Quiet Stone Lantern", cleanTestOpts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocsTitle > 1 {
			t.Fatalf("MatchLive (TitleCase + real KnownSet hooks) allocated %.1f times per call, want <= 1", allocsTitle)
		}

		allocsKS := testing.AllocsPerRun(100, func() {
			if setKS.HasOutsideWordOrPhrase("Jos\xc3\xa9 Garc\xc3\xada") {
				t.Fatalf("unexpected hit")
			}
		})
		if allocsKS != 0 {
			t.Fatalf("KnownSet.HasOutsideWordOrPhrase allocated %.1f times per call, want 0", allocsKS)
		}

		allocsForTest := testing.AllocsPerRun(100, func() {
			tc := setCol.ForTest(cleanTestOpts)
			if !tc.Valid() {
				t.Fatalf("expected valid")
			}
		})
		if allocsForTest != 0 {
			t.Fatalf("ForTest allocated %.1f times per call, want 0", allocsForTest)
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
				v, reason := testCol.MatchLive(true, filteredLive[idx], cleanTestOpts)
				if v != VerdictUnclear || reason != GeneratedPhraseColumnReason {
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

func makeRealistic50KBJSONBody() string {
	var b strings.Builder
	b.Grow(52 * 1024)
	b.WriteString(`{"order_id":"ord-99210","currency":"USD","items":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"sku":"SKU-%04d","qty":2,"note":"Standard warehouse line item batch %04d ready for dispatch without custom wrapping or extra inserts padding %s"}`,
			i, i, strings.Repeat("x", 90))
	}
	b.WriteString(`]}`)
	return b.String()
}

func BenchmarkKnownSet_AddInboundTokensFromText_50KB(b *testing.B) {
	body := makeRealistic50KBJSONBody()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(body)
		ks.Freeze()
	}
}

func BenchmarkKnownSet_AddInboundPlusTokens_50KB(b *testing.B) {
	body := makeRealistic50KBJSONBody()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks := NewKnownSet()
		ks.AddInbound(body)
		ks.AddInboundTokensFromText(body)
		ks.Freeze()
	}
}

func BenchmarkKnownSet_AddAnswerTokensFromText_50KB(b *testing.B) {
	body := makeRealistic50KBJSONBody()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks := NewKnownSet()
		ks.AddAnswerTokensFromText(body)
		ks.Freeze()
	}
}

func makeRealistic1MBJSONBody() string {
	var b strings.Builder
	b.Grow(1024*1024 + 4096)
	b.WriteString(`{"batch_id":"b-99210","items":[`)
	for i := 0; i < 4000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"%08x-9b4d-4e7a-8c1f-2d6e9a0b%04x","sku":"SKU-%05d","name":"Blue Garden Chair","note":"Standard warehouse line item batch %05d ready for dispatch padding %s"}`,
			i+1, i, i, i, strings.Repeat("x", 80))
	}
	b.WriteString(`]}`)
	return b.String()
}

func BenchmarkKnownSet_AddAnswerTokensFromText_1MB(b *testing.B) {
	body := makeRealistic1MBJSONBody()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks := NewKnownSet()
		ks.AddAnswerTokensFromText(body)
		ks.Freeze()
	}
}

func BenchmarkKnownSet_AddAnswer200Rows10Cols(b *testing.B) {
	rows := make([][10]string, 200)
	for r := 0; r < 200; r++ {
		rows[r] = [10]string{
			fmt.Sprintf("%08x-9b4d-4e7a-8c1f-2d6e9a0b%04x", r+1, r),
			fmt.Sprintf("SKU-%05d", r),
			"Blue Garden Chair",
			"2026-12-25T10:00:00Z",
			"USD",
			"199.99",
			"active",
			fmt.Sprintf("warehouse-%d", r%8),
			fmt.Sprintf("order-%06d", r),
			"Standard item note ready for dispatch",
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks := NewKnownSet()
		for r := range rows {
			for c := range rows[r] {
				ks.AddAnswerScalarAndTokens(rows[r][c])
			}
		}
		ks.Freeze()
	}
}

func BenchmarkKnownSet_AddAnswer10000SmallStrings(b *testing.B) {
	var sb strings.Builder
	sb.Grow(160 * 1024)
	for i := 0; i < 10000; i++ {
		fmt.Fprintf(&sb, "k%05d=val%05d ", i, i)
	}
	payload := sb.String()
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks := NewKnownSet()
		ks.AddAnswerTokensFromText(payload)
		ks.Freeze()
	}
}

func TestGeneratedPhraseColumn_OriginBoundariesAndFailClosed(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	products := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}

	t.Run("products_then_order_items_and_long_stream_start", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		// Tests 1..6 (t=1..6s): INSERT INTO products.
		for i, p := range products {
			ts := base.Add(time.Duration(i+1) * time.Second)
			req := NewKnownSet()
			req.AddRequestTokensFromText(fmt.Sprintf(`INSERT INTO products (name) VALUES (%q)`, p))
			resp := NewKnownSet()
			resp.AddAnswerTokensFromText(`{"ok":1}`)
			ks.MergeMockOriginAt(req, resp, ts.UnixNano(), ts.Add(10*time.Millisecond).UnixNano())
		}
		// Tests 7..12 (t=7..12s): SELECT returns the product name, then INSERT INTO order_items.
		for i, p := range products {
			selTS := base.Add(time.Duration(i+7) * time.Second)
			selReq := NewKnownSet()
			selReq.AddRequestTokensFromText(fmt.Sprintf(`SELECT name FROM products WHERE id = %d`, i+1))
			selResp := NewKnownSet()
			selResp.AddAnswerScalarAndTokens(p)
			ks.MergeMockOriginAt(selReq, selResp, selTS.UnixNano(), selTS.Add(5*time.Millisecond).UnixNano())

			insTS := selTS.Add(10 * time.Millisecond)
			insReq := NewKnownSet()
			insReq.AddRequestTokensFromText(fmt.Sprintf(`INSERT INTO order_items (product_name) VALUES (%q)`, p))
			ks.MergeMockOriginAt(insReq, nil, insTS.UnixNano(), insTS.Add(5*time.Millisecond).UnixNano())
		}
		// Long streaming answer started at t=20s, ended at t=60s carrying "Violet Maple Stool".
		streamStart := base.Add(20 * time.Second)
		streamEnd := base.Add(60 * time.Second)
		streamReq := NewKnownSet()
		streamReq.AddRequestTokensFromText(`{"topic":"catalog"}`)
		streamResp := NewKnownSet()
		streamResp.AddAnswerTokensFromText(`{"name":"Violet Maple Stool"}`)
		ks.MergeMockOriginAtStream(streamReq, streamResp, streamStart.UnixNano(), streamEnd.UnixNano(), true)
		ks.Freeze()

		makeOptsAt := func(field string, at time.Time) Options {
			return Options{
				FieldName:             field,
				RecordedAt:            at,
				IsKnownValue:          ks.FromOutside,
				IsKnownRecordedValue:  ks.InRecordedSet,
				IsKnownWordOrPhrase:   func(v string) bool { return ks.HasOutsideWordOrPhraseAt(v, at) },
				IsKnownRecordedPhrase: ks.HasRecordedPhrase,
				AnyKnownWordOrPhraseIn: func(h []uint64) bool {
					return ks.AnyOutsideWordOrPhraseInAt(h, at)
				},
			}
		}

		// Judging products write at t=6s (before SELECT at t=7s): allowed.
		assertGeneratedPhraseVerdict(t, "products_before_select", true, products, "Maple Forest Desk", makeOptsAt("name", base.Add(6*time.Second)), VerdictUnclear)

		// Judging order_items write at t=7.01s (after SELECT at t=7s): MUST refuse "Garden Furniture Set".
		assertGeneratedPhraseVerdict(t, "order_items_after_select", true, products, "Garden Furniture Set", makeOptsAt("product_name", base.Add(7*time.Second+10*time.Millisecond)), VerdictDifferent)

		// Judging a write mid-stream at t=25s (stream started at 20s, ended at 60s): MUST refuse.
		streamCol := append(append([]string{}, products[:5]...), "Violet Maple Stool")
		assertGeneratedPhraseVerdict(t, "mid_stream_write_refused", true, streamCol, "Fresh Pine Desk", makeOptsAt("product_name", base.Add(25*time.Second)), VerdictDifferent)

		// Judging with zero timestamp: fails closed.
		assertGeneratedPhraseVerdict(t, "zero_recorded_at_fails_closed", true, products, "Maple Forest Desk", makeOptsAt("name", time.Time{}), VerdictDifferent)

		// Untimed stream (isStream=true, reqOrder<=0, respOrder>0): fails closed.
		untimedStreamKS := NewKnownSet()
		usResp := NewKnownSet()
		usResp.AddAnswerTokensFromText(`{"name":"Violet Maple Stool"}`)
		untimedStreamKS.MergeMockOriginAtStream(nil, usResp, 0, base.Add(60*time.Second).UnixNano(), true)
		untimedStreamKS.Freeze()
		if !untimedStreamKS.HasOutsideWordOrPhraseAt("Violet", base.Add(5*time.Second)) {
			t.Fatalf("untimed stream (reqOrder<=0) must fail closed for earlier timestamps")
		}

		// Same open test: ForTest specialized at t1=6s, then MatchLive called
		// at t3=7.01s (after SELECT at t2=7s) or at zero RecordedAt MUST refuse
		// just like one-shot MatchGeneratedPhraseColumnVerdict.
		setCol := PrepareGeneratedPhraseColumn(products, makeOptsAt("name", base.Add(6*time.Second)))
		if !setCol.Valid() {
			t.Fatalf("expected products column valid at t=6s")
		}
		testCol := setCol.ForTest(makeOptsAt("name", base.Add(6*time.Second)))
		if !testCol.Valid() {
			t.Fatalf("expected ForTest valid at t=6s")
		}
		if v, _ := testCol.MatchLive(true, "Maple Forest Desk", makeOptsAt("name", base.Add(7*time.Second+10*time.Millisecond))); v != VerdictDifferent {
			t.Fatalf("MatchLive at later RecordedAt after mid-test SELECT = %v, want VerdictDifferent", v)
		}
		if v, _ := testCol.MatchLive(true, "Maple Forest Desk", makeOptsAt("name", time.Time{})); v != VerdictDifferent {
			t.Fatalf("MatchLive at zero RecordedAt = %v, want VerdictDifferent", v)
		}

		// Echoed-word answer with a 2-letter or date word ("Al Smith",
		// "May Smith" returned by GET /users?last=Smith): "Smith" is echoed,
		// so the whole-phrase hash MUST remain in phraseRespKeys and refuse.
		for _, echoedAns := range []string{"Al Smith", "May Smith"} {
			eks := NewKnownSet()
			eReq := NewKnownSet()
			eReq.AddRequestTokensFromText("GET /users?last=Smith")
			eResp := NewKnownSet()
			eResp.AddAnswerTokensFromText(fmt.Sprintf(`{"full_name":%q}`, echoedAns))
			t1 := base.Add(time.Second).UnixNano()
			eks.MergeMockOriginAt(eReq, eResp, t1, t1+1000)
			eks.Freeze()
			recEcho := []string{echoedAns, "Carol White", "David Brown", "Emma Clark", "Frank Lewis", "Henry Adams"}
			eOpts := Options{
				FieldName:             "buyer_name",
				RecordedAt:            base.Add(7 * time.Second),
				IsKnownValue:          eks.FromOutside,
				IsKnownRecordedValue:  eks.InRecordedSet,
				IsKnownWordOrPhrase:   func(v string) bool { return eks.HasOutsideWordOrPhraseAt(v, base.Add(7*time.Second)) },
				IsKnownRecordedPhrase: eks.HasRecordedPhrase,
				AnyKnownWordOrPhraseIn: func(h []uint64) bool {
					return eks.AnyOutsideWordOrPhraseInAt(h, base.Add(7*time.Second))
				},
			}
			assertGeneratedPhraseVerdict(t, "echoed_word_whole_phrase_"+echoedAns, true, recEcho, "Grace Miller", eOpts, VerdictDifferent)
		}
	})

	t.Run("skipped_bodies_refused_everywhere", func(t *testing.T) {
		t.Parallel()
		emptyKS := NewKnownSet()
		emptyKS.Freeze()
		opts := phraseOpts("product_name", emptyKS)
		opts.SkippedBodies = []string{"mock-catalogue-deflate"}

		if v, _ := MatchGeneratedPhraseColumnVerdict(true, products, "Maple Forest Desk", opts); v != VerdictDifferent {
			t.Fatalf("one-shot with SkippedBodies = %v, want VerdictDifferent", v)
		}
		if col := PrepareGeneratedPhraseColumn(products, opts); col.Valid() {
			t.Fatalf("Prepare with SkippedBodies must be invalid")
		}
		cleanCol := PrepareGeneratedPhraseColumn(products, phraseOpts("product_name", emptyKS))
		if !cleanCol.Valid() {
			t.Fatalf("expected clean prepared column")
		}
		if tc := cleanCol.ForTest(opts); tc.Valid() {
			t.Fatalf("ForTest with SkippedBodies must be invalid")
		}
		if v, _ := cleanCol.MatchLive(true, "Maple Forest Desk", opts); v != VerdictDifferent {
			t.Fatalf("MatchLive with SkippedBodies = %v, want VerdictDifferent", v)
		}
	})

	t.Run("form_keys_plus_dollar_space_nonascii_and_bad_escape", func(t *testing.T) {
		t.Parallel()
		joined := []string{
			"Alice Smith",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
			"Henry Adams",
		}
		cases := []struct {
			name string
			body string
			rec  []string
			live string
		}{
			{
				name: "plus_in_key",
				body: "csrf_token=ab12&First+Name=Alice&Last+Name=Smith",
				rec:  joined,
				live: "Smith Alice",
			},
			{
				name: "aspnet_encoded_dollar_key",
				body: "__VIEWSTATE=x&ctl00%24Main%24txtName=Alice+Smith",
				rec:  joined,
				live: "Smith Alice",
			},
			{
				name: "raw_dollar_key",
				body: "__VIEWSTATE=x&ctl00$Main$txtName=Alice+Smith",
				rec:  joined,
				live: "Smith Alice",
			},
			{
				name: "space_in_key",
				body: "First Name=Alice&Last Name=Smith",
				rec:  joined,
				live: "Smith Alice",
			},
			{
				name: "raw_non_ascii_value",
				body: "name=Jos\xc3\xa9+Garc\xc3\xada&x=1",
				rec:  []string{"Jos\xc3\xa9 Garc\xc3\xada", "Carol White", "David Brown", "Emma Clark", "Frank Lewis", "Henry Adams"},
				live: "Garc\xc3\xada Jos\xc3\xa9",
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ks := NewKnownSet()
				ks.AddInboundTokensFromText(tc.body)
				ks.Freeze()
				assertGeneratedPhraseVerdict(t, tc.name, true, tc.rec, tc.live, phraseOpts("full_name", ks), VerdictDifferent)
			})
		}

		// Malformed percent escape sets cut flag and fails closed.
		badEsc := NewKnownSet()
		badEsc.AddInboundTokensFromText("name=%ZZbad&x=1")
		badEsc.Freeze()
		if badEsc.PhraseCutReason() == "" {
			t.Fatalf("expected PhraseCutReason on malformed form escape")
		}
		assertGeneratedPhraseVerdict(t, "malformed_form_escape_cut", true, products, "Maple Forest Desk", phraseOpts("product_name", badEsc), VerdictDifferent)

		// Single-line XML/HTML with &amp;, pipe-delimited KV, and single-line
		// prose containing '=' and '&' MUST NOT lose names before '='.
		nonFormCases := []struct {
			name string
			body string
			rec  []string
			live string
		}{
			{
				name: "single_line_xml_with_amp_entity",
				body: `<item sku="A1"><brand>Black &amp; Decker</brand><model>Orbit Sander</model><unit code="EA"/></item>`,
				rec:  []string{"Orbit Sander", "Red Velvet Sofa", "Oak Dining Table", "Silver Coffee Maker", "Bright Solar Lamp", "Warm Cedar Bench"},
				live: "Decker Sander",
			},
			{
				name: "pipe_colon_kv",
				body: "first:Alice|last:Smith|id=42",
				rec:  joined,
				live: "Smith Alice",
			},
			{
				name: "prose_with_equals_and_amp",
				body: "User Alice Smith (id=42) & Bob Jones (id=43)",
				rec:  joined,
				live: "Grace Miller",
			},
			{
				name: "spaced_equals_and_amp",
				body: "Alice Smith = 10 & Bob Jones = 20",
				rec:  joined,
				live: "Grace Miller",
			},
			{
				name: "name_inside_bracketed_form_key",
				body: "seat[Alice+Smith]=12A&x=1",
				rec:  joined,
				live: "Smith Alice",
			},
			{
				name: "url_fragment_name",
				body: "https://app.example.com/#/users/Alice+Smith",
				rec:  joined,
				live: "Smith Alice",
			},
		}
		for _, tc := range nonFormCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ks := NewKnownSet()
				ks.AddInboundTokensFromText(tc.body)
				ks.Freeze()
				assertGeneratedPhraseVerdict(t, tc.name, true, tc.rec, tc.live, phraseOpts("name", ks), VerdictDifferent)
			})
		}

		// Set-Cookie response header with percent-encoded non-ASCII value
		// passed via AddAnswerScalarAndTokens MUST unescape and refuse.
		cookieKS := NewKnownSet()
		cookieKS.AddAnswerScalarAndTokens("user=Jos%C3%A9+Garc%C3%ADa; Path=/; HttpOnly")
		cookieKS.Freeze()
		cookieRec := []string{"Jos\xc3\xa9 Garc\xc3\xada", "Carol White", "David Brown", "Emma Clark", "Frank Lewis", "Henry Adams"}
		assertGeneratedPhraseVerdict(t, "set_cookie_percent_utf8_header", true, cookieRec, "Garc\xc3\xada Jos\xc3\xa9", phraseOpts("full_name", cookieKS), VerdictDifferent)
	})

	t.Run("json_object_keys_with_spaces", func(t *testing.T) {
		t.Parallel()
		seats := `{"seats":{"Alice Smith":"12A","Bob Jones":"12B"}}`
		passengers := []string{
			"Alice Smith",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
			"Henry Adams",
		}
		inKS := NewKnownSet()
		inKS.AddInboundTokensFromText(seats)
		inKS.Freeze()
		assertGeneratedPhraseVerdict(t, "inbound_seat_map_key", true, passengers, "Smith Alicia", phraseOpts("passenger_name", inKS), VerdictDifferent)

		ansKS := NewKnownSet()
		ansKS.AddAnswerTokensFromText(seats)
		ansKS.Freeze()
		assertGeneratedPhraseVerdict(t, "answer_seat_map_key", true, passengers, "Smith Alicia", phraseOpts("passenger_name", ansKS), VerdictDifferent)

		// Escaped JSON key with space (\u0020 or Unicode escape) is also indexed.
		escKS := NewKnownSet()
		escKS.AddInboundTokensFromText(`{"Jos\u00e9 Garc\u00eda":"12A","Alice\u0020Smith":"12B"}`)
		escKS.Freeze()
		if !escKS.HasOutsideWordOrPhrase("Jos\xc3\xa9") || !escKS.HasOutsideWordOrPhrase("Alice") {
			t.Fatalf("expected escaped JSON keys with spaces to be indexed")
		}

		// Space-less schema keys (garden_id, table, chair) remain unindexed.
		schemaKS := NewKnownSet()
		schemaKS.AddInboundTokensFromText(`{"garden_id":7,"table":1,"chair":2}`)
		schemaKS.Freeze()
		for _, k := range []string{"garden", "table", "chair"} {
			if schemaKS.HasOutsideWordOrPhrase(k) {
				t.Fatalf("space-less JSON key %q must not be indexed", k)
			}
		}
	})

	t.Run("binary_40byte_cache_answer_invalid_utf8", func(t *testing.T) {
		t.Parallel()
		// 40-byte binary cache answer with 0xff length byte before "Alice Smith".
		binAns := "\x00\x01\xfe\xffAlice Smith\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
		if len(binAns) != 40 {
			t.Fatalf("expected 40-byte payload, got %d", len(binAns))
		}
		ks := NewKnownSet()
		ks.AddAnswerScalarAndTokens(binAns)
		ks.Freeze()
		if !ks.HasOutsideWordOrPhrase("Alice") || !ks.HasOutsideWordOrPhrase("Smith") {
			t.Fatalf("invalid UTF-8 byte 0xff dropped words Alice/Smith from 40-byte cache answer")
		}
		rec := []string{"Alice Smith", "Carol White", "David Brown", "Emma Clark", "Frank Lewis", "Henry Adams"}
		assertGeneratedPhraseVerdict(t, "binary_cache_answer_refused", true, rec, "Smith Alicia", phraseOpts("cached_name", ks), VerdictDifferent)
	})

	t.Run("match_live_without_for_test_refuses", func(t *testing.T) {
		t.Parallel()
		emptyKS := NewKnownSet()
		emptyKS.Freeze()
		rec := []string{
			"Alice Smith",
			"Bob Jones",
			"Carol White",
			"David Brown",
			"Emma Clark",
			"Frank Lewis",
		}
		setCol := PrepareGeneratedPhraseColumn(rec, phraseOpts("full_name", emptyKS))
		if !setCol.Valid() {
			t.Fatalf("expected set-wide column to be valid")
		}

		openIn := NewKnownSet()
		openIn.AddInboundTokensFromText(`{"name":"Alice Smith"}`)
		openIn.Freeze()
		openOpts := phraseOpts("full_name", openIn)

		// One-shot refuses because recorded "Alice Smith" is in the open request.
		if v, _ := MatchGeneratedPhraseColumnVerdict(true, rec, "Grace Miller", openOpts); v != VerdictDifferent {
			t.Fatalf("one-shot = %v, want VerdictDifferent", v)
		}
		// MatchLive WITHOUT ForTest MUST also refuse (both with and without AnyKnownWordOrPhraseIn).
		if v, _ := setCol.MatchLive(true, "Grace Miller", openOpts); v != VerdictDifferent {
			t.Fatalf("setCol.MatchLive without ForTest = %v, want VerdictDifferent", v)
		}
		openOptsNoAny := openOpts
		openOptsNoAny.AnyKnownWordOrPhraseIn = nil
		if v, _ := setCol.MatchLive(true, "Grace Miller", openOptsNoAny); v != VerdictDifferent {
			t.Fatalf("setCol.MatchLive without ForTest (nil AnyKnownWordOrPhraseIn) = %v, want VerdictDifferent", v)
		}

		// Column specialized for clean test A MUST NOT skip recorded checks
		// when accidentally called with poisoned test B's options.
		cleanInA := NewKnownSet()
		cleanInA.AddInboundTokensFromText(`{"op":"list"}`)
		cleanInA.Freeze()
		optsA := phraseOpts("full_name", cleanInA)
		optsA.PhraseScopeOwner = cleanInA
		colA := setCol.ForTest(optsA)
		if !colA.Valid() {
			t.Fatalf("expected ForTest valid for clean test A")
		}
		optsB := openOpts
		optsB.PhraseScopeOwner = openIn
		if v, _ := colA.MatchLive(true, "Grace Miller", optsB); v != VerdictDifferent {
			t.Fatalf("colA.MatchLive with test B opts = %v, want VerdictDifferent", v)
		}

		// Cross-test MatchLive when test A checked RecClearCount and test B
		// has RecClearCount > 1 on a recorded phrase MUST also refuse.
		optsAWithClear := optsA
		optsAWithClear.RecClearCount = func(string) int { return 1 }
		colAWithClear := setCol.ForTest(optsAWithClear)
		if !colAWithClear.Valid() {
			t.Fatalf("expected ForTest valid for clean test A with RecClearCount=1")
		}
		cleanInB := NewKnownSet()
		cleanInB.AddInboundTokensFromText(`{"op":"other"}`)
		cleanInB.Freeze()
		optsBClear := phraseOpts("full_name", cleanInB)
		optsBClear.PhraseScopeOwner = cleanInB
		optsBClear.RecClearCount = func(s string) int {
			if s == "Alice Smith" {
				return 2
			}
			return 1
		}
		if v, _ := colAWithClear.MatchLive(true, "Grace Miller", optsBClear); v != VerdictDifferent {
			t.Fatalf("colAWithClear.MatchLive with test B RecClearCount>1 = %v, want VerdictDifferent", v)
		}

		// Direct caller omitting PhraseScopeOwner (nil) MUST still re-check
		// recorded phrases in MatchLive rather than skipping on nil == nil.
		optsANilOwner := phraseOpts("full_name", cleanInA)
		colANilOwner := setCol.ForTest(optsANilOwner)
		if !colANilOwner.Valid() {
			t.Fatalf("expected ForTest valid for clean test A (nil owner)")
		}
		optsBNilOwner := openOpts
		if v, _ := colANilOwner.MatchLive(true, "Grace Miller", optsBNilOwner); v != VerdictDifferent {
			t.Fatalf("colANilOwner.MatchLive with poisoned test B opts (nil owner) = %v, want VerdictDifferent", v)
		}

		// SetWidePhraseOnly options are accepted by Prepare but refused by
		// one-shot, ForTest, and MatchLive.
		setOnlyOpts := phraseOpts("full_name", emptyKS)
		setOnlyOpts.SetWidePhraseOnly = true
		if col := PrepareGeneratedPhraseColumn(rec, setOnlyOpts); !col.Valid() {
			t.Fatalf("expected Prepare to accept SetWidePhraseOnly options")
		}
		if v, _ := MatchGeneratedPhraseColumnVerdict(true, rec, "Grace Miller", setOnlyOpts); v != VerdictDifferent {
			t.Fatalf("one-shot with SetWidePhraseOnly = %v, want VerdictDifferent", v)
		}
		if tc := setCol.ForTest(setOnlyOpts); tc.Valid() {
			t.Fatalf("ForTest with SetWidePhraseOnly must be invalid")
		}
		if v, _ := setCol.MatchLive(true, "Grace Miller", setOnlyOpts); v != VerdictDifferent {
			t.Fatalf("MatchLive with SetWidePhraseOnly = %v, want VerdictDifferent", v)
		}
	})

	t.Run("whole_hash_only_for_candidate_phrases", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		req := NewKnownSet()
		req.AddRequestTokensFromText(`{"id":"550e8400-e29b-41d4-a716-446655440000","hex":"9f8e7d6c5b4a3f2e1d0c","num":"9921044","word":"Single","sentence":"This sentence has more than four words.","name":"Blue Garden Chair"}`)
		ks.MergeMockOriginAt(req, nil, base.UnixNano(), base.UnixNano())
		ks.Freeze()

		if !ks.HasRecordedPhrase("Blue Garden Chair") {
			t.Fatalf("expected valid 2-4 word candidate phrase in recordedPhraseHashes")
		}
		for _, nonCand := range []string{
			"550e8400-e29b-41d4-a716-446655440000",
			"9f8e7d6c5b4a3f2e1d0c",
			"9921044",
			"Single",
			"This sentence has more than four words.",
		} {
			if ks.HasRecordedPhrase(nonCand) {
				t.Fatalf("non-candidate %q should not be stored in recordedPhraseHashes", nonCand)
			}
		}
	})

	t.Run("under20_guard_additions_and_title_description_allowed", func(t *testing.T) {
		t.Parallel()
		emptyKS := NewKnownSet()
		emptyKS.Freeze()

		cities := []string{"New York", "Los Angeles", "San Francisco", "Las Vegas", "San Diego", "New Orleans"}
		assertGeneratedPhraseVerdict(t, "city_refused", true, cities, "Salt Lake City", phraseOpts("city", emptyKS), VerdictDifferent)

		msgs := []string{"User Created", "Order Placed", "Invoice Sent", "Payment Retried", "Account Locked", "Token Revoked"}
		assertGeneratedPhraseVerdict(t, "message_refused", true, msgs, "Payment Failed Now", phraseOpts("message", emptyKS), VerdictDifferent)

		for _, field := range []string{
			"city", "location", "destination", "message", "subject",
			"note", "label", "department", "job", "nationality", "language",
		} {
			assertGeneratedPhraseVerdict(t, "guard_"+field, true, products, "Maple Forest Desk", phraseOpts(field, emptyKS), VerdictDifferent)
		}

		// title and description MUST stay allowed at 6 recordings.
		for _, allowed := range []string{"title", "description"} {
			assertGeneratedPhraseVerdict(t, "allowed_"+allowed, true, products, "Maple Forest Desk", phraseOpts(allowed, emptyKS), VerdictUnclear)
		}
	})
}
