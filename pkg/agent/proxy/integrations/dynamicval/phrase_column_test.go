package dynamicval

import (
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

	// JSON keys like "table" or "title" in the inbound request MUST NOT poison
	// phrase words in the product_name column.
	jsonKeyKS := NewKnownSet()
	jsonKeyKS.AddInboundTokensFromText(`{"table":1,"chair":2,"lamp":3}`)
	jsonKeyKS.Freeze()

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
			name: "json_keys_in_inbound_do_not_poison_phrase_words",
			rec:  sixThreeWord,
			live: "Maple Forest Desk",
			opts: phraseOpts("product_name", jsonKeyKS),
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
		// names AND on empty field names.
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
			name:    "fixed_order_events_empty_field_name_under_20_refused",
			isWrite: true,
			rec:     sixOrderEvents,
			live:    "Order Cancelled",
			opts:    phraseOpts("", emptyKS),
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
		// Word count outside 2..4.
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
		// Live equals recorded/repeated/other-recording, incomplete index, denied field, clear counts.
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
// production ingestion paths (AddInboundTokensFromText with JSON bodies,
// AddAnswerTokensFromText, AddRequestTokensFromText for MongoDB documents, and
// interleaved Create-then-Select MergeMockOriginAt) without stubbing
// IsKnownWordOrPhrase or calling AddInbound directly on individual words.
func TestGeneratedPhraseColumn_RealInboundTokensAndMongoOrigin(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// 1. Real JSON inbound request {"first_name":"Alice","last_name":"Smith"}
	// where both words are 5 bytes (< KnownSet's 6-byte FromOutside floor) and
	// the app joins them into SQL column full_name = "Alice Smith" (then bugs
	// to "Smith Alice" on replay).
	t.Run("real_json_inbound_alice_smith_5byte_words_refused", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(`{"first_name":"Alice","last_name":"Smith"}`)
		ks.Freeze()

		// Confirm general 6-byte FromOutside stays untouched for short words,
		// while HasOutsideWordOrPhrase catches both 5-byte words.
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

	// 2. Real JSON inbound request with 3-byte name {"first":"Bob","last":"Lee"}.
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

	// 3. Real JSON inbound request with non-ASCII Unicode name {"first":"Jose","last":"Garcia"} with accents.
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

	// 4. Real JSON inbound whole phrase under a DIFFERENT field name
	// ({"title":"Oak Desk"} written to column item_name).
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

	// 5. Real URL-encoded form body first_name=Alice&last_name=Smith&title=Oak+Desk.
	t.Run("real_form_urlencoded_inbound_refused", func(t *testing.T) {
		t.Parallel()
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("first_name=Bob&last_name=Smith&title=Oak+Desk")
		ks.Freeze()

		rec := []string{
			"Blue Garden Chair",
			"Red Velvet Sofa",
			"Silver Coffee Maker",
			"Bright Solar Lamp",
			"Warm Cedar Bench",
			"Maple Forest Table",
		}
		assertGeneratedPhraseVerdict(t, "form_live_known_phrase_refused", true, rec, "Oak Desk", phraseOpts("item_name", ks), VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "form_live_known_3char_word_refused", true, rec, "Bob Garden Lamp", phraseOpts("item_name", ks), VerdictDifferent)
	})

	// 6. Real MongoDB token-indexed documents via AddRequestTokensFromText &
	// AddAnswerTokensFromText, plus interleaved Create-then-Select CRUD flow.
	t.Run("real_mongo_token_indexed_and_interleaved_create_then_select", func(t *testing.T) {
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

		// Interleaved Create-then-Select: app mints each phrase in a Mongo
		// insert BEFORE a later find returns that phrase.
		for i, p := range recPhrases {
			insStart := base.Add(time.Duration(2*i+1) * time.Second)
			insReq := NewKnownSet()
			insReq.AddRequestTokensFromText(fmt.Sprintf(`{"insert":"items","documents":[{"name":%q}]}`, p))
			insResp := NewKnownSet()
			insResp.AddAnswerTokensFromText(`{"ok":1,"n":1}`)
			ks.MergeMockOriginAt(insReq, insResp, insStart.UnixNano(), insStart.Add(10*time.Millisecond).UnixNano())

			selStart := base.Add(time.Duration(2*i+2) * time.Second)
			selReq := NewKnownSet()
			selReq.AddRequestTokensFromText(`{"find":"items"}`)
			selResp := NewKnownSet()
			selResp.AddAnswerTokensFromText(fmt.Sprintf(`{"cursor":{"firstBatch":[{"name":%q}]}}`, p))
			ks.MergeMockOriginAt(selReq, selResp, selStart.UnixNano(), selStart.Add(50*time.Millisecond).UnixNano())
		}

		// A separate recorded Mongo insert carries "Other Desk Lamp" (token-indexed).
		otherReq := NewKnownSet()
		otherReq.AddRequestTokensFromText(`{"insert":"archive","documents":[{"name":"Other Desk Lamp"}]}`)
		ks.MergeMockOriginAt(otherReq, nil, base.Add(time.Second).UnixNano(), base.Add(time.Second).UnixNano())

		// A pre-existing answer (before any insert) carries "Partner" (7 bytes)
		// and short scalar "Leo" (3 bytes via AddAnswerScalar).
		ansReq := NewKnownSet()
		ansReq.AddRequestTokensFromText(`{"find":"partners"}`)
		ansResp := NewKnownSet()
		ansResp.AddAnswerTokensFromText(`{"name":"Partner"}`)
		ansResp.AddAnswerScalar("Leo")
		ks.MergeMockOriginAt(ansReq, ansResp, base.UnixNano(), base.Add(5*time.Millisecond).UnixNano())
		ks.Freeze()

		opts := phraseOpts("name", ks)
		// App-minted column with fresh unknown live phrase -> Unclear!
		assertGeneratedPhraseVerdict(t, "interleaved_mongo_fresh_live", true, recPhrases, "Maple Forest Desk", opts, VerdictUnclear)
		// Swapping live to another Mongo recording's whole phrase ("Other Desk Lamp") -> refused!
		assertGeneratedPhraseVerdict(t, "mongo_other_recording_phrase_refused", true, recPhrases, "Other Desk Lamp", opts, VerdictDifferent)
		// Live containing pre-existing answer word ("Partner" or 3-byte scalar "Leo") -> refused!
		assertGeneratedPhraseVerdict(t, "answer_word_partner_refused", true, recPhrases, "Partner Forest Desk", opts, VerdictDifferent)
		assertGeneratedPhraseVerdict(t, "answer_3byte_scalar_leo_refused", true, recPhrases, "Leo Forest Desk", opts, VerdictDifferent)
	})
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

	// Build a realistic set-wide KnownSet containing all 2,000 recorded outgoing
	// inserts (app-minted, so NOT in outsidePhraseWordHashes).
	setKS := NewKnownSet()
	for _, r := range rec {
		setKS.AddRequest(r)
	}
	setKS.Freeze()
	setOpts := phraseOpts("name", setKS)

	// Prepare ONCE set-wide.
	setCol := PrepareGeneratedPhraseColumn(rec, setOpts)
	if !setCol.Valid() {
		t.Fatalf("expected 2000-write set-wide phrase column to be valid")
	}

	// Simulate an unrelated open test (inbound has "Widget", "99210") vs a
	// poisoned open test (inbound has "Blue", which appears in recorded phrases).
	cleanIn := NewKnownSet()
	cleanIn.AddInboundTokensFromText(`{"category":"Widget","ref":"99210"}`)
	cleanIn.Freeze()
	cleanTestOpts := Options{
		FieldName:             "name",
		IsKnownValue:          func(v string) bool { return cleanIn.FromOutside(v) || setKS.FromOutside(v) },
		IsKnownRecordedValue:  setKS.InRecordedSet,
		IsKnownWordOrPhrase:   func(v string) bool { return cleanIn.HasOutsideWordOrPhrase(v) || setKS.HasOutsideWordOrPhrase(v) },
		IsKnownRecordedPhrase: setKS.HasRecordedPhrase,
		AnyKnownWordOrPhraseIn: func(h []uint64) bool {
			return cleanIn.AnyOutsideWordOrPhraseIn(h) || setKS.AnyOutsideWordOrPhraseIn(h)
		},
	}

	poisonIn := NewKnownSet()
	poisonIn.AddInboundTokensFromText(`{"color":"Blue"}`)
	poisonIn.Freeze()
	poisonTestOpts := Options{
		FieldName:             "name",
		IsKnownValue:          func(v string) bool { return poisonIn.FromOutside(v) || setKS.FromOutside(v) },
		IsKnownRecordedValue:  setKS.InRecordedSet,
		IsKnownWordOrPhrase:   func(v string) bool { return poisonIn.HasOutsideWordOrPhrase(v) || setKS.HasOutsideWordOrPhrase(v) },
		IsKnownRecordedPhrase: setKS.HasRecordedPhrase,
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

	// Poisoned inbound test MUST invalidate via ForTest in O(min(|inbound|,|recorded|)).
	poisonCol := setCol.ForTest(poisonTestOpts)
	if poisonCol.Valid() {
		t.Fatalf("expected ForTest to invalidate column when inbound carries word Blue")
	}
	if v, _ := poisonCol.MatchLive(true, filteredLive[0], poisonTestOpts); v != VerdictDifferent {
		t.Fatalf("expected VerdictDifferent for poisoned test column, got %v", v)
	}

	// Judge all 2,000 live writes against the clean test column.
	for i, l := range filteredLive {
		v, reason := testCol.MatchLive(true, l, cleanTestOpts)
		if v != VerdictUnclear || reason != GeneratedPhraseColumnReason {
			t.Fatalf("write %d (%s): got (%v,%q), want (VerdictUnclear,%q)", i, l, v, reason, GeneratedPhraseColumnReason)
		}
	}

	// Measure real KnownSet hook allocations honestly (non-race).
	if !raceDetectorEnabled {
		// Lowercase live phrase against real KnownSet hooks: 0 allocs!
		allocsLower := testing.AllocsPerRun(100, func() {
			v, _ := testCol.MatchLive(true, "quiet stone lantern", cleanTestOpts)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		if allocsLower != 0 {
			t.Fatalf("MatchLive (lowercase + real KnownSet hooks) allocated %.1f times per call, want 0", allocsLower)
		}

		// HasOutsideWordOrPhrase itself is 0 allocs even for TitleCase & Unicode!
		allocsKS := testing.AllocsPerRun(100, func() {
			if setKS.HasOutsideWordOrPhrase("Jos\xc3\xa9 Garc\xc3\xada") {
				t.Fatalf("unexpected hit")
			}
		})
		if allocsKS != 0 {
			t.Fatalf("KnownSet.HasOutsideWordOrPhrase allocated %.1f times per call, want 0", allocsKS)
		}

		// ForTest with AnyKnownWordOrPhraseIn is 0 allocs!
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
