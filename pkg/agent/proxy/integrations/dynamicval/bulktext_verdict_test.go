package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func makeBulkHexText(seed int, fullWords int, tail string) string {
	var b strings.Builder
	for i := 0; i < fullWords; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		// Deterministic 64-hex word per (seed, i) so distinct seeds share no words.
		fmt.Fprintf(&b, "%08x%08x%08x%08x%08x%08x%08x%08x",
			uint32(seed*97+i*13+1),
			uint32(seed*193+i*29+3),
			uint32(seed*389+i*53+7),
			uint32(seed*769+i*97+11),
			uint32(seed*1543+i*193+17),
			uint32(seed*3079+i*389+23),
			uint32(seed*6151+i*769+31),
			uint32(seed*12289+i*1543+37),
		)
	}
	if tail != "" {
		if fullWords > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(tail)
	}
	return b.String()
}

func makeProseBody(sentences []string, repeats int) string {
	var b strings.Builder
	for r := 0; r < repeats; r++ {
		for i, s := range sentences {
			if r > 0 || i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(s)
		}
	}
	return b.String()
}

func TestBulkTextAndHexCodeDigitsVsLetters_VerdictUnclear(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	knownVals := map[string]bool{
		"1":              true,
		"3":              true,
		"9":              true,
		"12":             true,
		"34":             true,
		"200":            true,
		"Alice":          true,
		"alice":          true,
		"customer-7":     true,
		"ORD-10001":      true,
		"ord-10001":      true,
		"alice@acme.com": true,
		"alice-001":      true,
	}
	baseOpts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return knownVals[v] || knownVals[strings.ToLower(v)]
		},
	}

	// Row 0: 2-5 KB multi-word hex text where recorded/live tails end in a
	// 1-char digit present in KnownSet (e.g. "1" or "9" from headers).
	t.Run("bulk_hex_text_same_and_shifted_length", func(t *testing.T) {
		liveText := makeBulkHexText(101, 48, "9") // ~3.1 KB
		recOwn := makeBulkHexText(202, 48, "1")   // same word count, ends in known "1"
		recOther := makeBulkHexText(303, 52, "e") // shifted length, ends in 1-char hex

		v1, _, msg1 := MatchFieldValueVerdict("body", recOwn, liveText, baseOpts)
		require.Equal(t, VerdictUnclear, v1, "same-len bulk hex text with known 1-char tail: %s", msg1)
		v1Rev, _, msg1Rev := MatchFieldValueVerdict("body", liveText, recOwn, baseOpts)
		require.Equal(t, VerdictUnclear, v1Rev, "same-len bulk hex text reverse: %s", msg1Rev)

		v2, _, msg2 := MatchFieldValueVerdict("body", recOther, liveText, baseOpts)
		require.Equal(t, VerdictUnclear, v2, "shifted-len bulk hex text: %s", msg2)
	})

	// Rows 1-4: 4-char and 8-char hex codes (digits-only vs hex with letters)
	// stay VerdictUnclear in both directions as unnamed columns, inside texts,
	// in paths, in keys, and in JSON strings.
	t.Run("hex_code_digits_vs_letters_unclear", func(t *testing.T) {
		noKnownOpts := Options{RecordedAt: recAt, Now: now}
		pairs := []struct {
			name string
			a    string
			b    string
		}{
			{"hex4_mixed", "4829", "a3f9"},
			{"hex4_all_hex_letters", "4829", "cafe"},
			{"hex8_mixed", "48291032", "9f3a2b1c"},
		}
		for _, p := range pairs {
			// Unnamed column, both directions.
			for _, dir := range [][2]string{{p.a, p.b}, {p.b, p.a}} {
				v, _, msg := MatchFieldValueVerdict("", dir[0], dir[1], noKnownOpts)
				require.Equal(t, VerdictUnclear, v, "%s unnamed %q vs %q: %s", p.name, dir[0], dir[1], msg)

				// Inside a text.
				vTxt, _, msgTxt := MatchFieldValueVerdict("", "ref "+dir[0]+" ok", "ref "+dir[1]+" ok", noKnownOpts)
				require.Equal(t, VerdictUnclear, vTxt, "%s in text %q vs %q: %s", p.name, dir[0], dir[1], msgTxt)

				// In a path.
				vPath, _, msgPath := MatchFieldValueVerdict("", "/codes/"+dir[0], "/codes/"+dir[1], noKnownOpts)
				require.Equal(t, VerdictUnclear, vPath, "%s in path %q vs %q: %s", p.name, dir[0], dir[1], msgPath)

				// In a delimited key.
				vKey, _, msgKey := MatchFieldValueVerdict("", "job-"+dir[0], "job-"+dir[1], noKnownOpts)
				require.Equal(t, VerdictUnclear, vKey, "%s in key %q vs %q: %s", p.name, dir[0], dir[1], msgKey)

				// In a JSON string value.
				vJSON, _, msgJSON := MatchFieldValueVerdict("", `{"code":"`+dir[0]+`"}`, `{"code":"`+dir[1]+`"}`, noKnownOpts)
				require.Equal(t, VerdictUnclear, vJSON, "%s in JSON string %q vs %q: %s", p.name, dir[0], dir[1], msgJSON)
			}
		}

		// Control: real JSON type difference (number vs string) stays VerdictDifferent.
		vType, _, msgType := MatchFieldValueVerdict("", `{"code":4829}`, `{"code":"a3f9"}`, noKnownOpts)
		require.Equal(t, VerdictDifferent, vType, "JSON number vs string must stay VerdictDifferent: %s", msgType)
		vTypeRev, _, msgTypeRev := MatchFieldValueVerdict("", `{"code":"a3f9"}`, `{"code":4829}`, noKnownOpts)
		require.Equal(t, VerdictDifferent, vTypeRev, "JSON string vs number must stay VerdictDifferent: %s", msgTypeRev)
	})

	// Rows 5-6: 1-char and 2-char last words in multi-word text where the digit
	// tail is in KnownSet stay VerdictUnclear (both 2-3 words and 4+ words).
	t.Run("short_last_word_in_multi_word_text_unclear", func(t *testing.T) {
		cases := []struct {
			name string
			rec  string
			live string
		}{
			{"1char_4words_1_vs_e", makeBulkHexText(11, 5, "1"), makeBulkHexText(22, 5, "e")},
			{"1char_4words_d_vs_3", makeBulkHexText(33, 5, "d"), makeBulkHexText(44, 5, "3")},
			{"1char_2words_1_vs_e", makeBulkHexText(11, 1, "1"), makeBulkHexText(22, 1, "e")},
			{"1char_2words_d_vs_3", makeBulkHexText(33, 1, "d"), makeBulkHexText(44, 1, "3")},
			{"2char_4words_12_vs_ef", makeBulkHexText(55, 5, "12"), makeBulkHexText(66, 5, "ef")},
			{"2char_4words_ab_vs_34", makeBulkHexText(77, 5, "ab"), makeBulkHexText(88, 5, "34")},
			{"2char_2words_12_vs_ef", makeBulkHexText(55, 1, "12"), makeBulkHexText(66, 1, "ef")},
			{"2char_2words_ab_vs_34", makeBulkHexText(77, 1, "ab"), makeBulkHexText(88, 1, "34")},
		}
		for _, tc := range cases {
			v, _, msg := MatchFieldValueVerdict("body", tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictUnclear, v, "%s: %s", tc.name, msg)
		}
	})

	// Row 7: Control - a live code that is a known recorded value stays VerdictDifferent.
	t.Run("known_live_code_stays_different", func(t *testing.T) {
		recKnown := map[string]bool{
			"a3f9":     true,
			"4829":     true,
			"9f3a2b1c": true,
		}
		knownRecOpts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownRecordedValue: func(v string) bool {
				return recKnown[strings.ToLower(v)]
			},
		}
		for _, tc := range []struct {
			rec  string
			live string
		}{
			{"4829", "a3f9"},
			{"cafe", "4829"},
			{"48291032", "9f3a2b1c"},
		} {
			v, _, msg := MatchFieldValueVerdict("", tc.rec, tc.live, knownRecOpts)
			require.Equal(t, VerdictDifferent, v, "known live %q vs %q must stay VerdictDifferent: %s", tc.rec, tc.live, msg)
		}
	})

	// Row 8: Natural multi-word prose sentences differing in most words stay
	// VerdictUnclear (< 1024 B and 2-5 KB), even when a known number or known
	// name happens to appear in one sentence.
	t.Run("differing_multi_word_prose_unclear", func(t *testing.T) {
		// Prose with known numbers ("1", "9", "200").
		recNumShort := "The quick brown fox jumped over 1 lazy dog near the quiet river bank"
		liveNumShort := "Yesterday morning several engineers deployed 9 fresh builds after 200 checks"
		v, _, msg := MatchFieldValueVerdict("note", recNumShort, liveNumShort, baseOpts)
		require.Equal(t, VerdictUnclear, v, "short prose with known numbers: %s", msg)

		// Prose with known name ("Alice" / "customer-7").
		recNameShort := "Alice reviewed the quarterly roadmap before sharing notes with design"
		liveNameShort := "Marcus updated customer-7 deployment schedules across regional clusters"
		v, _, msg = MatchFieldValueVerdict("note", recNameShort, liveNameShort, baseOpts)
		require.Equal(t, VerdictUnclear, v, "short prose with known name: %s", msg)

		// Plain prose with neither known numbers nor known names (< 1024 B).
		recPlainShort := "The morning train departed from the central station ahead of schedule"
		livePlainShort := "Heavy autumn rain flooded several narrow alleys near the old harbor"
		v, _, msg = MatchFieldValueVerdict("note", recPlainShort, livePlainShort, baseOpts)
		require.Equal(t, VerdictUnclear, v, "short plain prose: %s", msg)

		// Exact 5-word prose boundary: 3 of 5 words differ (> half) -> VerdictUnclear,
		// while 2 of 5 words differ (<= half) -> VerdictDifferent.
		vOverHalf, _, msgOverHalf := MatchFieldValueVerdict("note",
			"The red fox ran fast",
			"The blue fox jumped high",
			baseOpts,
		)
		require.Equal(t, VerdictUnclear, vOverHalf, "5 words with 3/5 differing must be VerdictUnclear: %s", msgOverHalf)
		vAtMostHalf, _, msgAtMostHalf := MatchFieldValueVerdict("note",
			"The red fox ran fast",
			"The blue fox ran slowly",
			baseOpts,
		)
		require.Equal(t, VerdictDifferent, vAtMostHalf, "5 words with 2/5 differing must stay VerdictDifferent: %s", msgAtMostHalf)

		// Long 2-5 KB natural prose differing in most words.
		recLong := makeProseBody([]string{
			"Alice walked along the quiet mountain ridge watching distant cedar forests.",
			"Bright lanterns flickered beside stone cottages while 1 cool breeze drifted south.",
			"Travelers packed brass compasses, woolen blankets, and hand drawn trail maps.",
		}, 12)
		liveLong := makeProseBody([]string{
			"Cargo vessels navigated narrow coastal channels under thick winter fog.",
			"Harbor pilots monitored 9 sonar beacons before guiding tankers past submerged reefs.",
			"Dockworkers prepared hydraulic cranes, steel cables, and refrigerated storage bays.",
		}, 12)
		require.Greater(t, len(recLong), 2000)
		require.Greater(t, len(liveLong), 2000)
		v, _, msg = MatchFieldValueVerdict("description", recLong, liveLong, baseOpts)
		require.Equal(t, VerdictUnclear, v, "long 2-5KB differing prose: %s", msg)
	})

	// Row 9: Shared-template guards - when surrounding words are equal and only
	// a known value differs (or structured keys / HTML mail / short 2-word names),
	// VerdictDifferent MUST be preserved.
	t.Run("shared_template_and_structured_guards_stay_different", func(t *testing.T) {
		guards := []struct {
			name  string
			field string
			rec   string
			live  string
		}{
			{
				"order_template_known_id",
				"message",
				"Order ORD-10001 confirmed for delivery",
				"Order ORD-10002 confirmed for delivery",
			},
			{
				"greeting_template_known_word",
				"message",
				"Hello Alice, your order is ready",
				"Hello Bob, your order is ready",
			},
			{
				"greeting_template_known_email",
				"message",
				"Hello alice@acme.com, your order is ready",
				"Hello bob@acme.com, your order is ready",
			},
			{
				"short_two_word_status_phrase",
				"status",
				"payment failed",
				"order shipped",
			},
			{
				"structured_colon_key_swapped",
				"key",
				"follow:alice:bob",
				"follow:bob:alice",
			},
			{
				"html_mail_swapped_known_url",
				"html",
				`<html><body><p>Click <a href="https://acme.com/u/alice-001">here</a> to confirm.</p></body></html>`,
				`<html><body><p>Click <a href="https://acme.com/u/bob-002">here</a> to confirm.</p></body></html>`,
			},
			{
				"short_two_word_person_name",
				"name",
				"Alice Smith",
				"Bob Jones",
			},
		}
		for _, tc := range guards {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts)
			require.Equal(t, VerdictDifferent, v, "%s must stay VerdictDifferent: %s", tc.name, msg)
		}
	})
}

func BenchmarkBulkTextMatchFieldValueVerdict(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	known := map[string]bool{"1": true, "9": true}
	opts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return known[v]
		},
	}
	recText := makeBulkHexText(202, 54, "1")  // ~3.5 KB
	liveText := makeBulkHexText(101, 54, "9") // ~3.5 KB
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", recText, liveText, opts)
	}
}
