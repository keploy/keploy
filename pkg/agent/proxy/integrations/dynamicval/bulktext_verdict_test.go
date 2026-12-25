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

		// Control: JSON number vs string delegates to scalar judge (no kind-only
		// refusal): hex4 digits-vs-letters stays VerdictUnclear, while plain
		// word or differing plain numbers stay VerdictDifferent.
		vTypeHex, _, msgTypeHex := MatchFieldValueVerdict("", `{"code":4829}`, `{"code":"a3f9"}`, noKnownOpts)
		require.Equal(t, VerdictUnclear, vTypeHex, "JSON number vs hex4 string must stay VerdictUnclear: %s", msgTypeHex)
		vTypeHexRev, _, msgTypeHexRev := MatchFieldValueVerdict("", `{"code":"a3f9"}`, `{"code":4829}`, noKnownOpts)
		require.Equal(t, VerdictUnclear, vTypeHexRev, "JSON hex4 string vs number must stay VerdictUnclear: %s", msgTypeHexRev)
		vTypeWord, _, msgTypeWord := MatchFieldValueVerdict("", `{"code":4829}`, `{"code":"hello"}`, noKnownOpts)
		require.Equal(t, VerdictDifferent, vTypeWord, "JSON number vs plain word string must stay VerdictDifferent: %s", msgTypeWord)
		vTypeNum, _, msgTypeNum := MatchFieldValueVerdict("", `{"amount":4829}`, `{"amount":"4830"}`, noKnownOpts)
		require.Equal(t, VerdictDifferent, vTypeNum, "JSON number vs differing numeric string must stay VerdictDifferent: %s", msgTypeNum)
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

func makeVocabText(seed uint64, vocabSize int, wordCount int) string {
	// Generate deterministic 6-10 letter ASCII words of exact vocabSize (e.g. 182).
	vocab := make([]string, vocabSize)
	syllables := []string{"al", "be", "cor", "del", "en", "for", "gar", "hel", "in", "jor", "kal", "lor", "mar", "nor", "op", "par", "qu", "rem", "sol", "ter", "ul", "val"}
	for i := 0; i < vocabSize; i++ {
		vocab[i] = syllables[i%len(syllables)] + syllables[(i*7+3)%len(syllables)] + syllables[(i*13+5)%len(syllables)]
	}
	var b strings.Builder
	b.Grow(wordCount * 8)
	x := seed
	for i := 0; i < wordCount; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b.WriteString(vocab[x%uint64(len(vocab))])
	}
	return b.String()
}

func makeLoremText(seed uint64, wordCount int) string {
	vocab := []string{
		"lorem", "ipsum", "dolor", "sit", "amet", "consectetur", "adipiscing", "elit",
		"sed", "do", "eiusmod", "tempor", "incididunt", "ut", "labore", "et",
		"dolore", "magna", "aliqua", "enim", "ad", "minim", "veniam", "quis",
		"nostrud", "exercitation", "ullamco", "laboris", "nisi", "aliquip", "ex", "ea",
		"commodo", "consequat", "duis", "aute", "irure", "in", "reprehenderit", "voluptate",
		"velit", "esse", "cillum", "eu", "fugiat", "nulla", "pariatur", "excepteur",
		"sint", "occaecat", "cupidatat", "non", "proident", "sunt", "culpa", "qui",
		"officia", "deserunt", "mollit", "anim", "id", "est", "laborum", "curabitur",
	}
	var b strings.Builder
	b.Grow(wordCount * 7)
	x := seed
	for i := 0; i < wordCount; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b.WriteString(vocab[x%uint64(len(vocab))])
	}
	return b.String()
}

func TestOrderedFreeTextLCSAndLettersOnlyKnown(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	recUUID := "550e8400-e29b-41d4-a716-446655440001"
	liveUUID := "661f9511-f3ac-42e5-b827-557766551111"
	knownVals := map[string]bool{
		"delivered":                   true,
		"processing":                  true,
		"customer":                    true,
		"merchant":                    true,
		"account":                     true,
		"482130":                      true,
		"ord-48213":                   true,
		"alice@acme.com":              true,
		"https://acme.com/inv/482130": true,
		recUUID:                       true,
	}
	opts := Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownValue: func(v string) bool {
			return knownVals[strings.ToLower(v)]
		},
	}

	// Rule 1: Inside a >= 5-word text, a letters-only word is never treated as
	// a known value regardless of length, while digit-bearing IDs, emails,
	// URLs, and UUIDs stay VerdictDifferent.
	t.Run("letters_only_word_never_known_in_5plus_word_text", func(t *testing.T) {
		unclearCases := []struct {
			name string
			rec  string
			live string
		}{
			{
				"same_len_known_delivered_word",
				"Order #9981 was delivered to the warehouse",
				"Order #9981 was processing at the warehouse",
			},
			{
				"same_len_known_customer_word",
				"Ticket #4412 assigned to customer today morning",
				"Ticket #4412 assigned to merchant today morning",
			},
			{
				"shifted_len_known_account_word",
				"Job #771 updated account profile for team alpha",
				"Job #771 updated billing workspace profile for team alpha",
			},
		}
		for _, tc := range unclearCases {
			v, _, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "%s must be VerdictUnclear: %s", tc.name, msg)
		}

		diffControls := []struct {
			name string
			rec  string
			live string
		}{
			{
				"digit_order_number_swapped",
				"Your order 482130 was delivered to the warehouse",
				"Your order 482140 was delivered to the warehouse",
			},
			{
				"prefixed_order_id_swapped",
				"Your order ORD-48213 was delivered to the warehouse",
				"Your order ORD-48214 was delivered to the warehouse",
			},
			{
				"email_swapped_in_text",
				"Confirmation sent to alice@acme.com for shipment #9981",
				"Confirmation sent to bob@acme.com for shipment #9981",
			},
			{
				"url_swapped_in_text",
				"Download invoice at https://acme.com/inv/482130 today",
				"Download invoice at https://acme.com/inv/482140 today",
			},
			{
				"uuid_swapped_in_text",
				"Trace " + recUUID + " completed for job #7",
				"Trace " + liveUUID + " completed for job #7",
			},
		}
		for _, tc := range diffControls {
			v, _, msg := MatchFieldValueVerdict("note", tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "%s must stay VerdictDifferent: %s", tc.name, msg)
		}
	})

	// Rule 2: Ordered LCS comparison (not a bag-of-words set and not strict
	// position-by-position).
	t.Run("ordered_lcs_scrambled_vs_shifted_template", func(t *testing.T) {
		// Same 16 words in reversed order (+ a known ID): bag-of-words overlap
		// is ~94%, but ordered LCS is 1/17 (< 50%) -> VerdictUnclear.
		fwdWords := []string{
			"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel",
			"india", "juliet", "kilo", "lima", "mike", "november", "oscar", "papa",
		}
		revWords := make([]string, len(fwdWords))
		for i := range fwdWords {
			revWords[i] = fwdWords[len(fwdWords)-1-i]
		}
		recRev := strings.Join(fwdWords, " ") + " ORD-48213"
		liveRev := strings.Join(revWords, " ") + " ORD-99999"
		vRev, _, msgRev := MatchFieldValueVerdict("body", recRev, liveRev, opts)
		require.Equal(t, VerdictUnclear, vRev, "reversed word list must be VerdictUnclear (ordered LCS < 50%%): %s", msgRev)

		// Two 5 KB lorem ipsum texts drawn from the same 64-word vocabulary in
		// different orders (bag-of-words overlap ~95%, ordered LCS < 50%) with
		// a known token at the end -> MUST be VerdictUnclear.
		recLorem := makeLoremText(1234567, 780) + " ORD-48213"
		liveLorem := makeLoremText(7654321, 780) + " ORD-99999"
		require.Greater(t, len(recLorem), 5000)
		require.Greater(t, len(liveLorem), 5000)
		vLorem, _, msgLorem := MatchFieldValueVerdict("body", recLorem, liveLorem, opts)
		require.Equal(t, VerdictUnclear, vLorem, "5KB differently ordered lorem texts must be VerdictUnclear: %s", msgLorem)

		// Longer name shifts all subsequent positions (position-by-position
		// would match only 1/11), but ordered LCS matches 8/11 (> 50%) -> NOT
		// differing free text -> swapped known order number stays VerdictDifferent.
		vShift, _, msgShift := MatchFieldValueVerdict(
			"message",
			"Dear Sir, your order 482130 is ready for pickup today",
			"Dear Alexandra Catherine, your order 482140 is ready for pickup today",
			opts,
		)
		require.Equal(t, VerdictDifferent, vShift, "shifted shared template with known order swap must stay VerdictDifferent: %s", msgShift)
	})

	// Regression guards: disallowed weak inbound pairs in whitespace text,
	// JSON-vs-prose and KV-vs-prose format mismatches with a known token, and
	// >128-byte texts with differing public caller IPs in key=value pairs must
	// all stay VerdictDifferent.
	t.Run("disallowed_weak_pair_format_mismatch_and_caller_ip_guards", func(t *testing.T) {
		// 1. Disallowed weak learned pair (< 6 bytes) in whitespace-separated
		// non-k=v text must NOT fall through the < 6-byte skip.
		weakOpts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownValue: func(v string) bool {
				return v == "100" || v == "200"
			},
			IsInboundPair: func(r, l string) bool {
				return r == "100" && l == "200"
			},
		}
		vWeak, _, msgWeak := MatchFieldValueVerdict("note", "amount: 100 #1", "amount: 200 #1", weakOpts)
		require.Equal(t, VerdictDifferent, vWeak, "disallowed weak pair in whitespace text must stay VerdictDifferent: %s", msgWeak)

		// 2. JSON-vs-prose and KV-vs-prose format mismatches with a known ID
		// must NOT be bypassed by differing-free-text short-circuit.
		recJSON := `{"order": "ORD-48213", "status": "paid", "region": "us", "tier": "pro", "note": "alpha beta"}`
		liveProse := "Completely different plain prose sentence without any matching json keys or order tokens at all"
		vJSONProse, _, msgJP := MatchFieldValueVerdict("payload", recJSON, liveProse, opts)
		require.Equal(t, VerdictDifferent, vJSONProse, "JSON-vs-prose with known token must stay VerdictDifferent: %s", msgJP)
		vProseJSON, _, msgPJ := MatchFieldValueVerdict("payload", liveProse, recJSON, opts)
		require.Equal(t, VerdictDifferent, vProseJSON, "prose-vs-JSON with known token must stay VerdictDifferent: %s", msgPJ)

		recKV := "order=ORD-48213 status=paid region=us tier=pro channel=web"
		vKVProse, _, msgKP := MatchFieldValueVerdict("payload", recKV, liveProse, opts)
		require.Equal(t, VerdictDifferent, vKVProse, "KV-vs-prose with known token must stay VerdictDifferent: %s", msgKP)
		vProseKV, _, msgPK := MatchFieldValueVerdict("payload", liveProse, recKV, opts)
		require.Equal(t, VerdictDifferent, vProseKV, "prose-vs-KV with known token must stay VerdictDifferent: %s", msgPK)

		// 3. >128-byte text with differing public caller IPs in key=value pairs
		// must still hit Step (3c) matchKeyValueCallerAddrText -> VerdictDifferent.
		padRec := "alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima mike november oscar papa quebec romeo sierra tango uniform victor "
		padLive := "zulu yankee xray whiskey victor uniform tango sierra romeo quebec papa oscar november mike lima kilo juliet india hotel golf foxtrot echo "
		recIP := padRec + "client=8.8.8.8"
		liveIP := padLive + "client=1.1.1.1"
		require.Greater(t, len(recIP), 128)
		require.Greater(t, len(liveIP), 128)
		vIP, _, msgIP := MatchFieldValueVerdict("log", recIP, liveIP, Options{RecordedAt: recAt, Now: now})
		require.Equal(t, VerdictDifferent, vIP, ">128B text with differing public caller IP in k=v must stay VerdictDifferent: %s", msgIP)
	})

	// Distinct ReasonMostlyDifferentText vs same-template-with-different-dates,
	// plus >600-word and >1200-word full-text (no truncation) guards.
	t.Run("reason_mostly_different_text_and_no_word_truncation", func(t *testing.T) {
		// Short (<=128B, Step 3d) and long (>128B, Step 2c) differing texts
		// both return ReasonMostlyDifferentText.
		vShort, _, rShort := MatchFieldValueVerdict("prompt",
			"Summarize quarterly revenue growth across northern stores",
			"Translate medical dosage charts into spoken French audio",
			opts,
		)
		require.Equal(t, VerdictUnclear, vShort)
		require.Equal(t, ReasonMostlyDifferentText, rShort)

		vLong, _, rLong := MatchFieldValueVerdict("prompt",
			makeLoremText(11111, 200),
			makeLoremText(22222, 200),
			opts,
		)
		require.Equal(t, VerdictUnclear, vLong)
		require.Equal(t, ReasonMostlyDifferentText, rLong)

		// Same template with different embedded dates returns its specific
		// reason, NOT ReasonMostlyDifferentText (so parsers can rank it above
		// unrelated differing prompts).
		vDate, _, rDate := MatchFieldValueVerdict("prompt",
			"Summarize quarterly revenue report generated on 2026-12-24 10:00:00 for board",
			"Summarize quarterly revenue report generated on 2026-12-25 11:00:00 for board",
			opts,
		)
		require.Equal(t, VerdictUnclear, vDate)
		require.Equal(t, ReasonSameTemplateDifferentEmbeddedDates, rDate)
		require.NotEqual(t, ReasonMostlyDifferentText, rDate)

		// >600 words and >1200 words (crossing the 1024-word stack threshold):
		// first 50/100 words differ, remaining 600/1150 words are identical
		// except a swapped known order ID in the tail -> MUST NOT truncate,
		// MUST NOT return ReasonMostlyDifferentText, MUST refuse as VerdictDifferent.
		for _, tc := range []struct {
			name       string
			diffHead   int
			sharedTail int
		}{
			{"over_600_words_tail_known_swap", 50, 600},
			{"over_1200_words_tail_known_swap", 100, 1150},
		} {
			headA := makeLoremText(33333, tc.diffHead)
			headB := makeLoremText(44444, tc.diffHead)
			sharedTail := makeLoremText(55555, tc.sharedTail)
			recFull := headA + " " + sharedTail + " ORD-48213"
			liveFull := headB + " " + sharedTail + " ORD-99999"
			vFull, _, rFull := MatchFieldValueVerdict("body", recFull, liveFull, opts)
			require.Equal(t, VerdictDifferent, vFull, "%s must refuse known tail swap (got reason=%q)", tc.name, rFull)
		}
	})

	// Shared-vocabulary (182-word) texts of 30 and 400 words + same-subject
	// English texts with 6+-letter words in IsKnownRecordedValue.
	t.Run("shared_182_vocab_and_same_subject_english_unclear", func(t *testing.T) {
		rec30 := makeVocabText(9001, 182, 30)
		live30 := makeVocabText(9002, 182, 30)
		rec400 := makeVocabText(9003, 182, 400)
		live400 := makeVocabText(9004, 182, 400)

		ksVocab := NewKnownSet()
		ksVocab.AddRequestTokensFromText(rec30)
		ksVocab.AddRequestTokensFromText(rec400)
		ksVocab.AddAnswerTokensFromText(rec30)
		ksVocab.AddAnswerTokensFromText(rec400)
		ksVocab.AddRequestTokensFromText("database latency replication failover checkpoint storage throughput partition")
		ksVocab.AddAnswerTokensFromText("database latency replication failover checkpoint storage throughput partition")
		ksVocab.Freeze()

		vocabOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksVocab.FromOutside,
			IsKnownRecordedValue: ksVocab.InRecordedSet,
		}

		v30, _, r30 := MatchFieldValueVerdict("body", rec30, live30, vocabOpts)
		require.Equal(t, VerdictUnclear, v30, "30-word 182-vocab pair must be VerdictUnclear: %s", r30)
		require.Equal(t, ReasonMostlyDifferentText, r30)

		v400, _, r400 := MatchFieldValueVerdict("body", rec400, live400, vocabOpts)
		require.Equal(t, VerdictUnclear, v400, "400-word 182-vocab pair must be VerdictUnclear: %s", r400)
		require.Equal(t, ReasonMostlyDifferentText, r400)

		// Two real English texts about the same subject sharing domain words
		// (database, latency, replication, failover, checkpoint, storage) in
		// different sentences with those 6+-letter words in IsKnownRecordedValue.
		recEng := "During peak load the database storage engine delayed checkpoint writes while replication lagged behind primary nodes causing higher tail latency before failover completed."
		liveEng := "Engineers tuned failover thresholds after storage throughput dropped and checkpoint compaction paused replication streams across every regional database shard under elevated latency."
		vEng, _, rEng := MatchFieldValueVerdict("summary", recEng, liveEng, vocabOpts)
		require.Equal(t, VerdictUnclear, vEng, "same-subject English texts with known domain words must be VerdictUnclear: %s", rEng)
	})

	// Long template mails (280 & 400 words) with 6 changed words (name at start,
	// known 8-digit order ID in middle, date at end), short recorded-only piece
	// exclusion (<= 9 chars), dates-never-known (even at 10 chars), and email /
	// phone refusal.
	t.Run("long_mail_unique_anchors_short_scope_dates_and_contacts", func(t *testing.T) {
		buildLongMail := func(totalWords int, name, orderID, items, city, dateStr string) string {
			head := fmt.Sprintf("Dear %s, thank you for your message.", name)
			mid := fmt.Sprintf("Your order %s has %s items and ships to %s with the next van.", orderID, items, city)
			tail := fmt.Sprintf("Delivery is scheduled for %s and needs no answer.", dateStr)
			used := len(strings.Fields(head)) + len(strings.Fields(mid)) + len(strings.Fields(tail))
			padN := totalWords - used
			if padN < 20 {
				padN = 20
			}
			// Unique-rich body prose (drawn from 400 distinct words so unique-anchor
			// scaling mirrors real natural-language mail paragraphs).
			padWords := make([]string, padN)
			for i := 0; i < padN; i++ {
				padWords[i] = fmt.Sprintf("clause%dterm", i+1)
			}
			half := padN / 2
			return head + " " + strings.Join(padWords[:half], " ") + " " + mid + " " + strings.Join(padWords[half:], " ") + " " + tail
		}

		// (a) 400-word mail & (b) 280-word mail: 6 words differ (name at start,
		// known 8-digit order ID in middle, date at end) -> MUST stay VerdictDifferent
		// when the 8-digit order ID is in IsKnownValue (open test request/answer).
		for _, size := range []int{280, 400} {
			recMail := buildLongMail(size, "Ada Lovelace", "48213377", "3", "London", "2026-12-28")
			liveMail := buildLongMail(size, "Alan Turing", "59930412", "7", "Berlin", "2027-01-03")
			ksOutside := NewKnownSet()
			ksOutside.AddInbound("48213377")
			ksOutside.AddInbound("59930412")
			ksOutside.Freeze()
			outsideOpts := Options{
				RecordedAt:           recAt,
				Now:                  now,
				IsKnownValue:         ksOutside.FromOutside,
				IsKnownRecordedValue: ksOutside.InRecordedSet,
			}
			v, _, msg := MatchFieldValueVerdict("mail", recMail, liveMail, outsideOpts)
			require.Equal(t, VerdictDifferent, v, "long %d-word mail with outside known 8-digit order ID must stay VerdictDifferent: %s", size, msg)
		}

		// (c) 6-digit random number in IsKnownRecordedValue ONLY (NOT in IsKnownValue)
		// inside a >= 5-word shipping mail -> MUST return VerdictUnclear.
		ksRecOnly := NewKnownSet()
		ksRecOnly.AddRequestScalar("482133")
		ksRecOnly.AddRequestScalar("599304")
		ksRecOnly.AddRequestScalar("2026-12-28")
		ksRecOnly.AddRequestScalar("28.12.2026")
		ksRecOnly.AddRequestScalar("12/28/2026")
		ksRecOnly.AddRequestScalar("2026/12/28")
		ksRecOnly.AddRequestScalar("20261228")
		ksRecOnly.AddRequestScalar("anna.smith@example.com")
		ksRecOnly.AddRequestScalar("peter.jones@example.com")
		ksRecOnly.AddRequestScalar("41555512345")
		ksRecOnly.AddRequestScalar("91987654321")
		ksRecOnly.Freeze()
		recOnlyOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksRecOnly.FromOutside,   // empty!
			IsKnownRecordedValue: ksRecOnly.InRecordedSet, // populated!
		}
		vShortRecOnly, _, msgShortRecOnly := MatchFieldValueVerdict(
			"mail",
			"Dear Ada, thank you for your order 482133 packed today with code a1b2c3d4e5f6.",
			"Dear Ada, thank you for your order 599304 packed today with code z9y8x7w6v5u4.",
			recOnlyOpts,
		)
		require.Equal(t, VerdictUnclear, vShortRecOnly, "6-digit number in IsKnownRecordedValue only must be VerdictUnclear: %s", msgShortRecOnly)

		// (d) 10-char and 8-char dates in KnownSet (even in IsKnownValue!) inside
		// a >= 5-word text -> MUST return VerdictUnclear.
		ksDates := NewKnownSet()
		for _, d := range []string{"2026-12-28", "28.12.2026", "12/28/2026", "2026/12/28", "20261228", "2027-01-03", "03.01.2027", "01/03/2027", "2027/01/03", "20270103"} {
			ksDates.AddInbound(d)
			ksDates.AddRequestScalar(d)
		}
		ksDates.Freeze()
		dateOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksDates.FromOutside,
			IsKnownRecordedValue: ksDates.InRecordedSet,
		}
		for _, pair := range [][2]string{
			{"2026-12-28", "2027-01-03"},
			{"28.12.2026", "03.01.2027"},
			{"12/28/2026", "01/03/2027"},
			{"2026/12/28", "2027/01/03"},
			{"20261228", "20270103"},
		} {
			vDate, _, msgDate := MatchFieldValueVerdict(
				"mail",
				"Parcel #4412 should reach you on "+pair[0]+" at the latest.",
				"Parcel #4412 should reach you on "+pair[1]+" at the latest.",
				dateOpts,
			)
			require.Equal(t, VerdictUnclear, vDate, "date %q vs %q inside >=5-word text must never be known: %s", pair[0], pair[1], msgDate)
		}

		// (e) Different customer e-mail or 11-digit phone number (from
		// IsKnownRecordedValue) inside a >= 5-word text -> MUST stay VerdictDifferent.
		vEmail, _, msgEmail := MatchFieldValueVerdict(
			"mail",
			"Parcel #4412 copy sent to anna.smith@example.com for pickup today.",
			"Parcel #4412 copy sent to peter.jones@example.com for pickup today.",
			recOnlyOpts,
		)
		require.Equal(t, VerdictDifferent, vEmail, "swapped recorded e-mail inside >=5-word text must stay VerdictDifferent: %s", msgEmail)

		vPhone, _, msgPhone := MatchFieldValueVerdict(
			"mail",
			"Parcel #4412 driver will call 41555512345 before arrival today.",
			"Parcel #4412 driver will call 91987654321 before arrival today.",
			recOnlyOpts,
		)
		require.Equal(t, VerdictDifferent, vPhone, "swapped recorded phone number inside >=5-word text must stay VerdictDifferent: %s", msgPhone)
	})
}

func TestBitParallelLCSMatchesExactDP(t *testing.T) {
	exactDP := func(a, b []uint64) int {
		prev := make([]int, len(b)+1)
		curr := make([]int, len(b)+1)
		for i := range a {
			curr[0] = 0
			for j := range b {
				if a[i] == b[j] {
					curr[j+1] = prev[j] + 1
				} else if prev[j+1] >= curr[j] {
					curr[j+1] = prev[j+1]
				} else {
					curr[j+1] = curr[j]
				}
			}
			prev, curr = curr, prev
		}
		return prev[len(b)]
	}
	x := uint64(0x9e3779b97f4a7c15)
	nextRand := func() uint64 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		return x
	}
	lengths := []int{1, 2, 7, 63, 64, 65, 127, 128, 129, 255, 256, 300, 511, 512, 513, 780, 1023, 1024}
	for _, n := range lengths {
		trials := 10
		if n > 512 {
			trials = 3
		}
		for trial := 0; trial < trials; trial++ {
			alpha := uint64(3 + (trial*7)%40)
			m := 1 + int(nextRand()%uint64(n))
			a := make([]uint64, m)
			b := make([]uint64, n)
			for i := range a {
				a[i] = 1 + (nextRand() % alpha)
			}
			for j := range b {
				b[j] = 1 + (nextRand() % alpha)
			}
			got := bitParallelLCS1024(a, b)
			want := exactDP(a, b)
			require.Equal(t, want, got, "mismatch for m=%d n=%d alpha=%d", m, n, alpha)
		}
	}
}

func BenchmarkOrderedFreeText5KBHex(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	ks.AddInbound("1")
	ks.AddInbound("9")
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	recText := makeBulkHexText(202, 78, "1")  // ~5.1 KB
	liveText := makeBulkHexText(101, 78, "9") // ~5.1 KB
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", recText, liveText, opts)
	}
}

func BenchmarkOrderedFreeText5KBLorem(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	ks.AddInbound("ORD-48213")
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	recText := makeLoremText(1234567, 780) + " ORD-48213"  // ~5.1 KB (>300 words -> anchor path)
	liveText := makeLoremText(7654321, 780) + " ORD-99999" // ~5.1 KB
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", recText, liveText, opts)
	}
}

func BenchmarkOrderedFreeText300WordsLorem(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	ks.AddInbound("ORD-48213")
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	recText := makeLoremText(1234567, 290) + " ORD-48213"  // ~2 KB (<=300 words -> exact DP path)
	liveText := makeLoremText(7654321, 290) + " ORD-99999" // ~2 KB
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", recText, liveText, opts)
	}
}

func BenchmarkOrderedFreeText400Words182Vocab(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	recText := makeVocabText(9003, 182, 400)
	liveText := makeVocabText(9004, 182, 400)
	ks := NewKnownSet()
	ks.AddRequestTokensFromText(recText)
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", recText, liveText, opts)
	}
}

func makeRepeatedLabelReport(seed int, lines int, orderID string) string {
	var b strings.Builder
	b.Grow(lines * 36)
	for i := 0; i < lines; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		itemID := fmt.Sprintf("SKU%04d", (seed*131+i*17)%9000+1000)
		if i == lines/2 && orderID != "" {
			itemID = orderID
		}
		fmt.Fprintf(&b, "item %s qty %d price %d EUR", itemID, (seed+i)%9+1, (seed*7+i*13)%90+10)
	}
	return b.String()
}

func makeRepeatedStructuredLog(seed int, lines int, orderID string) string {
	var b strings.Builder
	b.Grow(lines * 40)
	for i := 0; i < lines; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		reqID := fmt.Sprintf("req-%06d", (seed*257+i*19)%900000+100000)
		if i == lines/2 && orderID != "" {
			reqID = orderID
		}
		fmt.Fprintf(&b, "ts 2026-12-25T10:%02d:%02dZ id %s ok", i%60, (seed+i)%60, reqID)
	}
	return b.String()
}

func TestFreeTextClockTemplateFallbackAndExactLCSAndShortKnown(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// 1. One template, one changed word, embedded clock:
	//    own recording differing only in embedded date/time (SQL, RFC3339,
	//    fractional, dotted, slash, or prose dates) returns
	//    "same template with different embedded dates", while another
	//    recording differing in one non-date word ("blender" vs "toaster")
	//    returns "unrecognized changing value" and a completely different
	//    prompt returns ReasonMostlyDifferentText.
	t.Run("one_template_one_changed_word_with_clock", func(t *testing.T) {
		noKnownOpts := Options{RecordedAt: recAt, Now: now}
		dateShapes := []struct {
			name string
			rec  string
			live string
		}{
			{"sql_same_time", "2026-12-24 10:00:00", "2026-12-25 10:00:00"},
			{"sql_diff_time", "2026-12-24 14:02:11", "2026-12-25 15:09:47"},
			{"rfc3339_z", "2026-12-24T14:02:11Z", "2026-12-25T15:09:47Z"},
			{"rfc3339_frac_z", "2026-12-24T14:02:11.120Z", "2026-12-25T15:09:47.999Z"},
			{"dotted_dmy_time", "24.12.2026 14:02:11", "25.12.2026 15:09:47"},
			{"slash_mdy_time", "12/24/2026 14:02:11", "12/25/2026 15:09:47"},
			{"slash_ymd_time", "2026/12/24 14:02:11", "2026/12/25 15:09:47"},
			{"prose_month_d_y", "December 24, 2026", "December 25, 2026"},
			{"prose_abbr_d_y", "Dec 24, 2026", "Dec 25, 2026"},
			{"prose_d_abbr_y", "24 Dec 2026", "25 Dec 2026"},
			{"prose_weekday_month_d_y", "Thursday, December 24, 2026", "Friday, December 25, 2026"},
		}
		for _, ds := range dateShapes {
			recOwn := "Today is " + ds.rec + ". Write a short product description for the toaster"
			live := "Today is " + ds.live + ". Write a short product description for the toaster"
			vOwn, _, rOwn := MatchFieldValueVerdict("prompt", recOwn, live, noKnownOpts)
			require.Equal(t, VerdictUnclear, vOwn, "%s own template", ds.name)
			require.Equal(t, ReasonSameTemplateDifferentEmbeddedDates, rOwn, "%s own template reason", ds.name)
		}

		recWrong := "Today is 2026-12-24 14:02:11. Write a short product description for the blender"
		liveToaster := "Today is 2026-12-25 15:09:47. Write a short product description for the toaster"
		vWrong, _, rWrong := MatchFieldValueVerdict("prompt", recWrong, liveToaster, noKnownOpts)
		require.Equal(t, VerdictUnclear, vWrong)
		require.Equal(t, "unrecognized changing value", rWrong)

		recOtherPrompt := "Today is 2026-12-24 14:02:11. Summarize quarterly shipping revenue across northern depots"
		vOther, _, rOther := MatchFieldValueVerdict("prompt", recOtherPrompt, liveToaster, noKnownOpts)
		require.Equal(t, VerdictUnclear, vOther)
		require.Equal(t, ReasonMostlyDifferentText, rOther)
	})

	// 2. Repeated-label 700-word report and 500-word repeated log with swapped
	//    known order ID MUST stay VerdictDifferent (exact bit-parallel LCS up
	//    to 1024 words sees the >=50% ordered template match).
	t.Run("long_repeated_label_report_and_log_swapped_known_id", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("ORD-482130")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}

		// 100 lines * 7 words = 700 words ("item <id> qty <n> price <n> EUR").
		recReport := makeRepeatedLabelReport(11, 100, "ORD-482130")
		liveReport := makeRepeatedLabelReport(29, 100, "ORD-999999")
		vRep, _, msgRep := MatchFieldValueVerdict("report", recReport, liveReport, opts)
		require.Equal(t, VerdictDifferent, vRep, "700-word repeated-label report with swapped known ID must stay VerdictDifferent: %s", msgRep)

		// 100 lines * 5 words = 500 words repeated log.
		recLog := makeRepeatedStructuredLog(11, 100, "ORD-482130")
		liveLog := makeRepeatedStructuredLog(29, 100, "ORD-999999")
		vLog, _, msgLog := MatchFieldValueVerdict("log", recLog, liveLog, opts)
		require.Equal(t, VerdictDifferent, vLog, "500-word repeated log with swapped known ID must stay VerdictDifferent: %s", msgLog)
	})

	// 3. 200 randomized pairs of 350-word lorem64 texts MUST return 200/200
	//    VerdictUnclear (ReasonMostlyDifferentText), zero false refusals.
	t.Run("200_randomized_350_word_lorem64_pairs", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("ORD-48213")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		for i := 0; i < 200; i++ {
			rec := makeLoremText(uint64(10001+i*37), 350) + " ORD-48213"
			live := makeLoremText(uint64(90001+i*53), 350) + " ORD-99999"
			v, _, reason := MatchFieldValueVerdict("body", rec, live, opts)
			require.Equal(t, VerdictUnclear, v, "pair %d should be VerdictUnclear (reason=%q)", i, reason)
			require.Equal(t, ReasonMostlyDifferentText, reason, "pair %d reason", i)
		}
	})

	// 4. Keep <6-byte known floor inside text, while checking <6 ONLY on the
	//    known side (never skipping a >=6-byte known piece paired against a
	//    short unknown counterpart like "bob" or "99").
	t.Run("known_piece_vs_short_unknown_counterpart_and_6byte_floor", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("48213")
		ks.AddInbound("482130")
		ks.AddInbound("alice@acme.com")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}

		// <6-byte floor inside text stays VerdictUnclear (avoids false refusals
		// on short request quantities, ports, and header values).
		v5Floor, _, msg5Floor := MatchFieldValueVerdict(
			"message",
			"Your order 48213 is ready for pickup today",
			"Your order 48214 is ready for pickup today",
			opts,
		)
		require.Equal(t, VerdictUnclear, v5Floor, "<6-byte piece in text must stay VerdictUnclear: %s", msg5Floor)

		// >=6-byte known piece swapped against a short unknown counterpart ("bob" / "99")
		// MUST stay VerdictDifferent.
		vNumSwap, _, msgNumSwap := MatchFieldValueVerdict(
			"note",
			"Transfer 482130 to 99 today",
			"Transfer 99 to 482130 today",
			opts,
		)
		require.Equal(t, VerdictDifferent, vNumSwap, "swapped 6-digit known ID vs 99 must be VerdictDifferent: %s", msgNumSwap)

		vSwap, _, msgSwap := MatchFieldValueVerdict(
			"note",
			"Transfer from alice@acme.com to bob today",
			"Transfer from bob to alice@acme.com today",
			opts,
		)
		require.Equal(t, VerdictDifferent, vSwap, "swapped known email vs bob must be VerdictDifferent: %s", msgSwap)

		ksRecOnly := NewKnownSet()
		ksRecOnly.AddRequestScalar("alice@acme.com")
		ksRecOnly.Freeze()
		recOnlyOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksRecOnly.FromOutside,
			IsKnownRecordedValue: ksRecOnly.InRecordedSet,
		}
		vSwapRec, _, msgSwapRec := MatchFieldValueVerdict(
			"note",
			"Transfer from alice@acme.com to bob today",
			"Transfer from bob to alice@acme.com today",
			recOnlyOpts,
		)
		require.Equal(t, VerdictDifferent, vSwapRec, "swapped recorded email vs bob must be VerdictDifferent: %s", msgSwapRec)
	})

	// 5. Embedded datetimes and calendar periods in >=5-word text are never
	//    known (clock-independent), while phone numbers stay VerdictDifferent.
	t.Run("embedded_datetimes_calendar_periods_vs_phone_numbers", func(t *testing.T) {
		dateTokens := [][2]string{
			{"2026-12-28T10:20:30Z", "2026-12-29T11:25:40Z"},
			{"2026-12-28 10:20:30", "2026-12-29 11:25:40"},
			{"2026-12", "2027-01"},
			{"2026122810", "2026122911"},
			{"2026-Q4", "2027-Q1"},
			{"2026-W52", "2027-W01"},
		}
		ks := NewKnownSet()
		for _, p := range dateTokens {
			ks.AddInbound(p[0])
			ks.AddInbound(p[1])
			ks.AddRequestScalar(p[0])
			ks.AddRequestScalar(p[1])
		}
		ks.AddInbound("4155551234")
		ks.AddRequestScalar("4155551234")
		ks.AddInbound("+1-555-123-4567")
		ks.AddRequestScalar("+1-555-123-4567")
		ks.Freeze()

		// Test with clocks far away from the dates (clock-independent).
		farRecAt := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		farNow := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
		opts := Options{
			RecordedAt:           farRecAt,
			Now:                  farNow,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		for _, p := range dateTokens {
			rec := "Report #4412 generated at " + p[0] + " for team alpha today."
			live := "Report #4412 generated at " + p[1] + " for team beta today."
			v, _, msg := MatchFieldValueVerdict("note", rec, live, opts)
			require.Equal(t, VerdictUnclear, v, "date/period %q vs %q in >=5-word text must be VerdictUnclear: %s", p[0], p[1], msg)
		}

		// Control: 10-digit and formatted phone numbers stay VerdictDifferent.
		vPhone10, _, msgP10 := MatchFieldValueVerdict(
			"note",
			"Parcel #4412 driver will call 4155551234 before arrival today.",
			"Parcel #4412 driver will call 9195559876 before arrival today.",
			opts,
		)
		require.Equal(t, VerdictDifferent, vPhone10, "10-digit phone number must stay VerdictDifferent: %s", msgP10)

		vPhoneFmt, _, msgPFmt := MatchFieldValueVerdict(
			"note",
			"Parcel #4412 driver will call +1-555-123-4567 before arrival today.",
			"Parcel #4412 driver will call +1-555-987-6543 before arrival today.",
			opts,
		)
		require.Equal(t, VerdictDifferent, vPhoneFmt, "formatted phone number must stay VerdictDifferent: %s", msgPFmt)
	})

	// 6. Hyphenated letters-only word ("cost-effective") in KnownSet inside
	//    a >=5-word text is treated as letters-only and returns VerdictUnclear.
	t.Run("hyphenated_letters_only_word_unclear", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddRequestScalar("cost-effective")
		ks.AddInbound("cost-effective")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		v, _, msg := MatchFieldValueVerdict(
			"summary",
			"Plan #9981 provides a cost-effective option for regional depots.",
			"Plan #9981 provides a sustainable option for regional depots.",
			opts,
		)
		require.Equal(t, VerdictUnclear, v, "hyphenated letters-only word must not refuse in >=5-word text: %s", msg)
	})
}

func TestBulkText_SelfReview92_200And2000WritePools(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	runSequentialPool := func(t *testing.T, name string, recBodies, liveBodies []string, extraRecScalars []string) {
		t.Helper()
		require.Equal(t, len(recBodies), len(liveBodies))
		ks := NewKnownSet()
		ks.AddInbound("1")
		ks.AddInbound("9")
		for _, body := range recBodies {
			ks.AddRequestTokensFromText(body)
		}
		for _, sc := range extraRecScalars {
			ks.AddRequestScalar(sc)
		}
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		used := make([]bool, len(recBodies))
		wrong := 0
		refused := 0
		nextIdx := 0
		for i, live := range liveBodies {
			matched := -1
			for j := nextIdx; j < len(recBodies); j++ {
				if used[j] {
					continue
				}
				v, _, _ := MatchFieldValueVerdict("body", recBodies[j], live, opts)
				if v != VerdictDifferent {
					matched = j
					break
				}
			}
			if matched < 0 {
				refused++
				continue
			}
			used[matched] = true
			if matched != i {
				wrong++
			}
			for nextIdx < len(used) && used[nextIdx] {
				nextIdx++
			}
		}
		require.Zero(t, wrong, "%s: wrong=%d refused=%d", name, wrong, refused)
		require.Zero(t, refused, "%s: wrong=%d refused=%d", name, wrong, refused)
	}

	hexSeeds := []int{15, 31, 37}
	tails := []string{"1", "9", "a", "f", "12", "34"}

	// 1. 200 writes and 2,000 writes of random hex (3 fixed seeds: 15, 31, 37).
	for _, count := range []int{200, 2000} {
		for _, seed := range hexSeeds {
			t.Run(fmt.Sprintf("random_hex_%d_seed_%d", count, seed), func(t *testing.T) {
				rec := make([]string, count)
				live := make([]string, count)
				for i := 0; i < count; i++ {
					recWords := 18 + (seed+i)%12
					liveWords := 18 + (seed*3+i)%12
					rec[i] = makeBulkHexText(seed*10000+i, recWords, tails[(seed+i)%len(tails)])
					live[i] = makeBulkHexText((seed+100)*10000+i, liveWords, tails[(seed+i+1)%len(tails)])
				}
				runSequentialPool(t, fmt.Sprintf("hex_%d_seed_%d", count, seed), rec, live, nil)
			})
		}
	}

	// 2. 200 writes of real English prose (3 fixed seeds).
	englishBank := []string{
		"Harbor pilots guided freight vessels through thick coastal fog before sunrise.",
		"Engineers inspected turbine bearings after winter storms stressed the northern grid.",
		"Botanists cataloged alpine wildflowers growing along granite ridges above timberline.",
		"Archivists restored parchment maps showing medieval river crossings and toll bridges.",
		"Bakers shaped sourdough loaves while brass ovens warmed the cobblestone courtyard.",
		"Astronomers calibrated radio dishes to track faint pulsars near southern constellations.",
		"Carpenters planed cedar planks for acoustic panels inside the renovated concert hall.",
		"Geologists sampled volcanic basalt layers exposed along the arid canyon rim.",
		"Cartographers updated depth contours where shifting tides reshaped sandy barrier islands.",
		"Librarians indexed rare botanical illustrations donated by retired university faculty.",
		"Machinists milled titanium brackets to tight tolerances for satellite antenna mounts.",
		"Oceanographers deployed drifting buoys measuring salinity across deep subpolar currents.",
	}
	for _, seed := range hexSeeds {
		t.Run(fmt.Sprintf("english_prose_200_seed_%d", seed), func(t *testing.T) {
			rec := make([]string, 200)
			live := make([]string, 200)
			for i := 0; i < 200; i++ {
				a0 := englishBank[(seed+i*3)%len(englishBank)]
				a1 := englishBank[(seed+i*5+1)%len(englishBank)]
				b0 := englishBank[(seed*7+i*3+4)%len(englishBank)]
				b1 := englishBank[(seed*7+i*5+7)%len(englishBank)]
				rec[i] = fmt.Sprintf("Entry %d: %s %s", i+1, a0, a1)
				live[i] = fmt.Sprintf("Draft %d: %s %s", i+501, b0, b1)
			}
			runSequentialPool(t, fmt.Sprintf("english_200_seed_%d", seed), rec, live, nil)
		})
	}

	// 3. 200 writes of 182-word vocabulary lorem ipsum (3 fixed seeds).
	for _, seed := range hexSeeds {
		t.Run(fmt.Sprintf("vocab182_200_seed_%d", seed), func(t *testing.T) {
			rec := make([]string, 200)
			live := make([]string, 200)
			for i := 0; i < 200; i++ {
				rec[i] = makeVocabText(uint64(seed*10000+i+1), 182, 48)
				live[i] = makeVocabText(uint64((seed+50)*10000+i+1), 182, 48)
			}
			runSequentialPool(t, fmt.Sprintf("vocab182_200_seed_%d", seed), rec, live, nil)
		})
	}

	// 4. 200 writes of log-line templates (timestamp req-id level message, 3 fixed seeds).
	logMsgs := []string{
		"flushed write ahead buffer to disk",
		"rotated tls session ticket key",
		"rebalanced consumer group partitions",
		"completed background vacuum pass",
		"evicted expired cache entries",
		"synced replica offset with leader",
	}
	for _, seed := range hexSeeds {
		t.Run(fmt.Sprintf("log_template_200_seed_%d", seed), func(t *testing.T) {
			rec := make([]string, 200)
			live := make([]string, 200)
			for i := 0; i < 200; i++ {
				rec[i] = fmt.Sprintf("2026-12-24T10:%02d:%02dZ req-%06d INFO %s shard-%d",
					i%60, (seed+i)%60, 100000+seed*1000+i, logMsgs[(seed+i)%len(logMsgs)], i%8)
				live[i] = fmt.Sprintf("2026-12-25T11:%02d:%02dZ req-%06d INFO %s shard-%d",
					(i+7)%60, (seed*2+i)%60, 500000+seed*1000+i, logMsgs[(seed+i+2)%len(logMsgs)], (i+3)%8)
			}
			runSequentialPool(t, fmt.Sprintf("log_200_seed_%d", seed), rec, live, nil)
		})
	}

	// 5. 200 writes of shipping-mail templates with random 6-digit tracking
	//    numbers (in IsKnownRecordedValue) -> 0 wrong, 0 refused; plus
	//    counter-test with swapped known order numbers (IsKnownValue) -> refused.
	t.Run("shipping_mail_200_and_swapped_known_order_countertest", func(t *testing.T) {
		rec := make([]string, 200)
		live := make([]string, 200)
		recTracks := make([]string, 0, 400)
		for i := 0; i < 200; i++ {
			tRec := fmt.Sprintf("%06d", 400000+((i*7919+131)%500000))
			tLive := fmt.Sprintf("%06d", 400000+(((i+37)*6997+521)%500000))
			if tLive == tRec {
				tLive = fmt.Sprintf("%06d", 900000+i)
			}
			recTracks = append(recTracks, tRec, tLive)
			rec[i] = fmt.Sprintf("Hello customer, your parcel tracking %s left depot #%d on 2026-12-24.", tRec, 10+(i%5))
			live[i] = fmt.Sprintf("Hello customer, your parcel tracking %s left depot #%d on 2026-12-25.", tLive, 10+(i%5))
		}
		runSequentialPool(t, "shipping_mail_200", rec, live, recTracks)

		// Counter-test: when an outside-known order number differs between
		// recorded and live shipping mails, wrong slots MUST be refused
		// (VerdictDifferent) and only the own order's slot matches.
		const nOrders = 50
		orderRec := make([]string, nOrders)
		orderLive := make([]string, nOrders)
		ksOrder := NewKnownSet()
		for i := 0; i < nOrders; i++ {
			ord := fmt.Sprintf("%06d", 482100+i)
			tRec := fmt.Sprintf("%06d", 610000+i*17)
			tLive := fmt.Sprintf("%06d", 710000+i*19)
			ksOrder.AddInbound(ord)
			ksOrder.AddRequestScalar(tRec)
			ksOrder.AddRequestScalar(tLive)
			orderRec[i] = fmt.Sprintf("Hello customer, order %s parcel tracking %s left depot on 2026-12-24.", ord, tRec)
			orderLive[i] = fmt.Sprintf("Hello customer, order %s parcel tracking %s left depot on 2026-12-25.", ord, tLive)
		}
		ksOrder.Freeze()
		orderOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksOrder.FromOutside,
			IsKnownRecordedValue: ksOrder.InRecordedSet,
		}
		// Check shuffled arrival order: each live request must reject all wrong
		// order slots and accept its own slot.
		wrong := 0
		refused := 0
		for step := 0; step < nOrders; step++ {
			target := (step*17 + 11) % nOrders
			picked := -1
			for j := 0; j < nOrders; j++ {
				v, _, _ := MatchFieldValueVerdict("mail", orderRec[j], orderLive[target], orderOpts)
				if v != VerdictDifferent {
					if j != target {
						wrong++
					}
					picked = j
					break
				}
			}
			if picked < 0 {
				refused++
			}
		}
		require.Zero(t, wrong, "swapped known order number must never match wrong mail")
		require.Zero(t, refused, "own order mail with different 6-digit tracking must not refuse")
	})
}

func BenchmarkOrderedFreeText700WordRepeatedReport(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	ks.AddInbound("ORD-482130")
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	recText := makeRepeatedLabelReport(11, 100, "ORD-482130")
	liveText := makeRepeatedLabelReport(29, 100, "ORD-999999")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("report", recText, liveText, opts)
	}
}

func BenchmarkOrderedFreeText1024WordsLorem(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	ks.AddInbound("ORD-48213")
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	recText := makeLoremText(1234567, 1020) + " ORD-48213"
	liveText := makeLoremText(7654321, 1020) + " ORD-99999"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", recText, liveText, opts)
	}
}

func makeShippingMail420Words(customer, tracking, dateStr string) string {
	sentences := []string{
		"Thank you for choosing our regional parcel delivery service for your recent shipment.",
		"Our fulfillment team has completed final quality inspection at the central distribution center.",
		"The packaged items have been sealed with protective cushioning and barcode tracking labels.",
		"Weather conditions along the northern highway corridor remain clear for scheduled transit.",
		"Drivers scan every container at regional hubs to provide accurate arrival estimates.",
		"If nobody is available at the reception desk, the courier will leave a delivery notice.",
		"You may reschedule the drop-off window online up to two hours before local dispatch.",
		"Please inspect the outer carton upon arrival and report any visible transit damage promptly.",
		"Standard insurance coverage applies automatically to every verified domestic freight order.",
		"Customer support representatives are available throughout the week to assist with inquiries.",
		"Keep your reference details handy whenever contacting the local logistics dispatch desk.",
		"Return shipping labels can be printed from your account portal within thirty calendar days.",
	}
	var b strings.Builder
	b.Grow(3200)
	fmt.Fprintf(&b, "Hello %s, your parcel tracking %s left the sorting depot on %s. ", customer, tracking, dateStr)
	for rep := 0; rep < 2; rep++ {
		for _, s := range sentences {
			b.WriteString(s)
			b.WriteByte(' ')
		}
	}
	for i := 0; i < 6; i++ {
		b.WriteString(sentences[i])
		b.WriteByte(' ')
	}
	fmt.Fprintf(&b, "Final confirmation for tracking %s scheduled for %s.", tracking, dateStr)
	return b.String()
}

func TestWholeTextKnownMultiWordFreeText(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	rec1 := "Import finished for Anna, 12 rows written to the archive"
	rec2 := "Import finished for Anna, 47 rows written to the archive"
	rec3 := "Import finished for Anna, 12 rows written to the archive"
	live31 := "Import finished for Anna, 31 rows written to the archive"

	ks := NewKnownSet()
	for _, s := range []string{rec1, rec2, rec3} {
		ks.AddRequestScalar(s)
		ks.AddRequestTokensFromText(s)
	}
	ks.Freeze()

	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}

	// Exact-match callers short-circuit when rec == live; when judging live
	// against a differing recording (even when live equals ANOTHER recorded
	// text in IsKnownRecordedValue!), MatchFieldValueVerdict MUST return
	// VerdictUnclear, never VerdictDifferent.
	v12vs47, _, msg12vs47 := MatchFieldValueVerdict("message", rec2, rec1, opts)
	require.Equal(t, VerdictUnclear, v12vs47, "live rec1 vs remaining rec2 must not refuse: %s", msg12vs47)

	v47vs12, _, msg47vs12 := MatchFieldValueVerdict("message", rec1, rec2, opts)
	require.Equal(t, VerdictUnclear, v47vs12, "live rec2 vs rec1 must not refuse: %s", msg47vs12)

	v31vs12, _, msg31vs12 := MatchFieldValueVerdict("message", rec1, live31, opts)
	require.Equal(t, VerdictUnclear, v31vs12, "live 31 vs rec1 must not refuse: %s", msg31vs12)

	v31vs47, _, msg31vs47 := MatchFieldValueVerdict("message", rec2, live31, opts)
	require.Equal(t, VerdictUnclear, v31vs47, "live 31 vs rec2 must not refuse: %s", msg31vs47)

	// Pool check across recordings [12, 47, 12] and live calls [12, 47, 31, 12]:
	// every live call matches either by equality or VerdictUnclear (0 refusals).
	recordings := []string{rec1, rec2, rec3}
	liveCalls := []string{rec1, rec2, live31, rec1}
	for li, live := range liveCalls {
		for ri, rec := range recordings {
			if rec == live {
				continue
			}
			v, _, msg := MatchFieldValueVerdict("message", rec, live, opts)
			require.Equal(t, VerdictUnclear, v, "live[%d] vs rec[%d] must not refuse: %s", li, ri, msg)
		}
	}

	// Even when the whole 5+-word string is in IsKnownValue (e.g. echoed from
	// an earlier answer), whole-text known must not refuse; only pieces apply.
	ksOutside := NewKnownSet()
	ksOutside.AddInbound(rec1)
	ksOutside.AddInbound(rec2)
	ksOutside.Freeze()
	outsideOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksOutside.FromOutside,
		IsKnownRecordedValue: ksOutside.InRecordedSet,
	}
	vOut, _, msgOut := MatchFieldValueVerdict("message", rec2, rec1, outsideOpts)
	require.Equal(t, VerdictUnclear, vOut, "whole 5+-word text in IsKnownValue must not refuse as a whole: %s", msgOut)

	// Session log line variant.
	sess101 := "User Anna logged in from desktop session 101"
	sess405 := "User Anna logged in from desktop session 405"
	ksSess := NewKnownSet()
	ksSess.AddRequestScalar(sess101)
	ksSess.AddRequestScalar(sess405)
	ksSess.AddRequestTokensFromText(sess101)
	ksSess.AddRequestTokensFromText(sess405)
	ksSess.Freeze()
	sessOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksSess.FromOutside,
		IsKnownRecordedValue: ksSess.InRecordedSet,
	}
	vSessDiff, _, msgSessDiff := MatchFieldValueVerdict("line", sess101, sess405, sessOpts)
	require.Equal(t, VerdictUnclear, vSessDiff, "session line with whole text in IsKnownRecordedValue must not refuse: %s", msgSessDiff)

	// Control 1: pieces inside 5+-word text STILL refuse when a known >=6-byte
	// digit-bearing ID differs.
	ordRec := "Import finished for Anna, order 48213377 written to the archive"
	ordLive := "Import finished for Anna, order 59930412 written to the archive"
	ksOrd := NewKnownSet()
	ksOrd.AddInbound("48213377")
	ksOrd.AddRequestScalar(ordRec)
	ksOrd.AddRequestScalar(ordLive)
	ksOrd.Freeze()
	ordOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksOrd.FromOutside,
		IsKnownRecordedValue: ksOrd.InRecordedSet,
	}
	vOrd, _, msgOrd := MatchFieldValueVerdict("message", ordRec, ordLive, ordOpts)
	require.Equal(t, VerdictDifferent, vOrd, "swapped known 8-digit order ID piece must still refuse: %s", msgOrd)

	// Control 2: < 5-word text in IsKnownRecordedValue STILL refuses at Step 2.
	short1 := "Session 101 for Anna"
	short2 := "Session 405 for Anna"
	ksShort := NewKnownSet()
	ksShort.AddRequestScalar(short1)
	ksShort.AddRequestScalar(short2)
	ksShort.Freeze()
	shortOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksShort.FromOutside,
		IsKnownRecordedValue: ksShort.InRecordedSet,
	}
	vShort, _, msgShort := MatchFieldValueVerdict("line", short1, short2, shortOpts)
	require.Equal(t, VerdictDifferent, vShort, "<5-word text in IsKnownRecordedValue must still refuse: %s", msgShort)
}

func TestDateTemplateOver2KBAndJSClocksAnd12DigitOrderID(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	noKnownOpts := Options{RecordedAt: recAt, Now: now}

	t.Run("over_2kb_prompt_same_template_different_dates", func(t *testing.T) {
		doc := makeProseBody([]string{
			"Quarterly fulfillment metrics across northern warehouses improved steadily over recent cycles.",
			"Automated parcel sorting lines reduced average conveyor dwell time during peak volume hours.",
			"Regional dispatch teams coordinated overnight freight transfers between coastal depots.",
		}, 12)
		require.Greater(t, len(doc), 3000)

		recPrompt := "Today is 2026-12-24 10:00:00. Summarize: " + doc
		livePrompt := "Today is 2026-12-25 11:00:00. Summarize: " + doc
		v, _, reason := MatchFieldValueVerdict("prompt", recPrompt, livePrompt, noKnownOpts)
		require.Equal(t, VerdictUnclear, v)
		require.Equal(t, ReasonSameTemplateDifferentEmbeddedDates, reason, ">2KB prompt differing only in date must return date-template reason")

		// Control: 1 non-date word differs ("blender" vs "toaster") -> unrecognized changing value.
		vDiffWord, _, reasonDiffWord := MatchFieldValueVerdict(
			"prompt",
			recPrompt+" Highlight the blender.",
			livePrompt+" Highlight the toaster.",
			noKnownOpts,
		)
		require.Equal(t, VerdictUnclear, vDiffWord)
		require.Equal(t, "unrecognized changing value", reasonDiffWord)
	})

	t.Run("js_clock_formats_in_templates", func(t *testing.T) {
		jsDateShapes := []struct {
			name string
			rec  string
			live string
		}{
			{"locale_mdy_ampm", "12/24/2026, 9:15:00 AM", "12/25/2026, 10:32:11 AM"},
			{"locale_dmy_ampm_lower", "24/12/2026, 11:59:59 am", "25/12/2026, 2:05:09 pm"},
			{"js_tostring_gmt_offset", "Thu Dec 24 2026 09:15:00 GMT+0530", "Fri Dec 25 2026 10:32:11 GMT+0000"},
			{"js_tostring_full_utc", "Thu Dec 24 2026 09:15:00 GMT+0000 (Coordinated Universal Time)", "Fri Dec 25 2026 10:32:11 GMT+0000 (Coordinated Universal Time)"},
			{"js_tostring_short_utc", "Thu Dec 24 2026 09:15:00 UTC", "Fri Dec 25 2026 10:32:11 UTC"},
		}
		for _, ds := range jsDateShapes {
			rec := "Today is " + ds.rec + ". Write a short product description for the toaster"
			live := "Today is " + ds.live + ". Write a short product description for the toaster"
			v, _, reason := MatchFieldValueVerdict("prompt", rec, live, noKnownOpts)
			require.Equal(t, VerdictUnclear, v, "%s", ds.name)
			require.Equal(t, ReasonSameTemplateDifferentEmbeddedDates, reason, "%s must return date-template reason", ds.name)
		}

		// Controls: invalid dates, non-date "May I help", parenthesized non-TZ
		// words, and 1-word non-date diff must NEVER return date-template reason.
		_, _, rInvalid := MatchFieldValueVerdict(
			"prompt",
			"Today is May 50, 2026. Write a short product description for the toaster",
			"Today is May 51, 2026. Write a short product description for the toaster",
			noKnownOpts,
		)
		require.NotEqual(t, ReasonSameTemplateDifferentEmbeddedDates, rInvalid, "invalid calendar date May 50 must not match")

		_, _, rMayHelp := MatchFieldValueVerdict(
			"prompt",
			"May I help you choose a new blender today",
			"May I help you choose a new toaster today",
			noKnownOpts,
		)
		require.NotEqual(t, ReasonSameTemplateDifferentEmbeddedDates, rMayHelp, "non-date May I help must not match")

		vOneWord, _, rOneWord := MatchFieldValueVerdict(
			"prompt",
			"Today is 12/24/2026, 9:15:00 AM. Write a short product description for the blender",
			"Today is 12/25/2026, 10:32:11 AM. Write a short product description for the toaster",
			noKnownOpts,
		)
		require.Equal(t, VerdictUnclear, vOneWord)
		require.Equal(t, "unrecognized changing value", rOneWord)

		vParenWord, _, rParenWord := MatchFieldValueVerdict(
			"prompt",
			"Today is Thu Dec 24 2026 09:15:00 GMT+0000 (blender) write summary now",
			"Today is Fri Dec 25 2026 10:32:11 GMT+0000 (toaster) write summary now",
			noKnownOpts,
		)
		require.Equal(t, VerdictUnclear, vParenWord)
		require.Equal(t, "unrecognized changing value", rParenWord)
	})

	t.Run("compact_12digit_order_number_stays_known", func(t *testing.T) {
		// 12-digit date+counter order numbers (e.g. "202612240017") must NOT be
		// treated as dates in isDateTokenForTextKnown; swapping them refuses.
		ksOutside := NewKnownSet()
		ksOutside.AddInbound("202612240017")
		ksOutside.Freeze()
		optsOut := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksOutside.FromOutside,
			IsKnownRecordedValue: ksOutside.InRecordedSet,
		}
		vOut, _, msgOut := MatchFieldValueVerdict(
			"note",
			"Order 202612240017 confirmed for delivery to Anna today.",
			"Order 202612240018 confirmed for delivery to Anna today.",
			optsOut,
		)
		require.Equal(t, VerdictDifferent, vOut, "12-digit order number in IsKnownValue must refuse: %s", msgOut)

		ksRec := NewKnownSet()
		ksRec.AddRequestScalar("202612240017")
		ksRec.AddRequestScalar("202612240018")
		ksRec.Freeze()
		optsRec := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ksRec.FromOutside,
			IsKnownRecordedValue: ksRec.InRecordedSet,
		}
		vRec, _, msgRec := MatchFieldValueVerdict(
			"note",
			"Order 202612240017 confirmed for delivery to Anna today.",
			"Order 202612240018 confirmed for delivery to Anna today.",
			optsRec,
		)
		require.Equal(t, VerdictDifferent, vRec, "12-digit order number in IsKnownRecordedValue must refuse: %s", msgRec)
	})

	t.Run("over_1024_filtered_common_words_fallthrough", func(t *testing.T) {
		// Distinct first & last words plus a 1-word shift prevent equal
		// prefix/suffix trimming and positional shortcutting so >1,024 filtered
		// common words remain in the middle and genuinely hit the >1,024
		// fall-through to Step (4), where the swapped known order ID refuses.
		mid := makeLoremText(424242, 1080)
		rec := "startrec " + mid + " ORD-482130 endrec"
		live := "startlive shifted " + mid + " ORD-999999 endlive"

		ks := NewKnownSet()
		ks.AddInbound("ORD-482130")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		v, _, msg := MatchFieldValueVerdict("body", rec, live, opts)
		require.Equal(t, VerdictDifferent, v, ">1024 filtered common words must fall through to Step 4 and refuse known ID: %s", msg)
	})
}

func TestShortKnownRecDoesNotSuppressLongKnownLive(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	t.Run("kv_short_known_rec_vs_long_known_live", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("1")
		ks.AddInbound("482130")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		v, _, msg := MatchFieldValueVerdict("query", "from=1&to=482130", "from=482130&to=482130", opts)
		require.Equal(t, VerdictDifferent, v, "query short known rec vs long known live must refuse: %s", msg)
	})

	t.Run("whitespace_short_known_rec_vs_long_known_live", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("99")
		ks.AddInbound("482130")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		v, _, msg := MatchFieldValueVerdict("note", "Transfer 99 to 482130", "Transfer 482130 to 482130", opts)
		require.Equal(t, VerdictDifferent, v, "note short known rec vs long known live must refuse: %s", msg)
	})

	t.Run("kv_short_known_rec_vs_recorded_email_live_swapped", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("1")
		ks.AddRequestScalar("alice@acme.com")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		v, _, msg := MatchFieldValueVerdict("query", "from=1&to=alice@acme.com", "from=alice@acme.com&to=1", opts)
		require.Equal(t, VerdictDifferent, v, "query swapped short known vs recorded email must refuse: %s", msg)
	})

	t.Run("whitespace_short_known_rec_vs_recorded_email_live_swapped", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("bob")
		ks.AddRequestScalar("alice@acme.com")
		ks.Freeze()
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		v, _, msg := MatchFieldValueVerdict("note", "Transfer bob to alice@acme.com", "Transfer alice@acme.com to bob", opts)
		require.Equal(t, VerdictDifferent, v, "note swapped short known vs recorded email must refuse: %s", msg)
	})
}

func BenchmarkShippingMail420WordsMatchFieldValueVerdict(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	recMail := makeShippingMail420Words("Ada Lovelace", "482133", "2026-12-24")
	liveMail := makeShippingMail420Words("Alan Turing", "599304", "2026-12-25")
	ks := NewKnownSet()
	ks.AddRequestScalar("482133")
	ks.AddRequestScalar("599304")
	ks.AddRequestTokensFromText(recMail)
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("mail", recMail, liveMail, opts)
	}
}

func BenchmarkOrderedFreeText3KBPrompt(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	doc := makeProseBody([]string{
		"Quarterly fulfillment metrics across northern warehouses improved steadily over recent cycles.",
		"Automated parcel sorting lines reduced average conveyor dwell time during peak volume hours.",
		"Regional dispatch teams coordinated overnight freight transfers between coastal depots.",
	}, 12)
	recPrompt := "Today is 2026-12-24 10:00:00. Summarize: " + doc
	livePrompt := "Today is 2026-12-25 11:00:00. Summarize: " + doc
	opts := Options{RecordedAt: recAt, Now: now}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("prompt", recPrompt, livePrompt, opts)
	}
}

func BenchmarkOrderedFreeTextOver1024CommonWords(b *testing.B) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	mid := makeLoremText(424242, 1080)
	rec := "startrec " + mid + " ORD-482130 endrec"
	live := "startlive shifted " + mid + " ORD-999999 endlive"
	ks := NewKnownSet()
	ks.AddInbound("ORD-482130")
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MatchFieldValueVerdict("body", rec, live, opts)
	}
}

func TestOrderedCommonWordCount(t *testing.T) {
	// Equal multi-word text returns (words, words, true).
	p1 := "Today is 2026-12-24 10:00:00. Write a short product description for the toaster"
	cEq, mEq, okEq := OrderedCommonWordCount(p1, p1)
	require.True(t, okEq)
	require.Equal(t, 12, cEq)
	require.Equal(t, 12, mEq)

	// Same template differing only in embedded date/time vs 1-word diff
	// ("blender" vs "toaster") vs distinct prompt P2.
	live := "Today is 2026-12-25 11:00:00. Write a short product description for the toaster"
	pBlender := "Today is 2026-12-24 10:00:00. Write a short product description for the blender"
	pDistinct := "Today is 2026-12-24 10:00:00. Summarize quarterly shipping revenue across northern depots"

	cOwn, mOwn, okOwn := OrderedCommonWordCount(p1, live)
	cBlender, mBlender, okBlender := OrderedCommonWordCount(pBlender, live)
	cDistinct, mDistinct, okDistinct := OrderedCommonWordCount(pDistinct, live)
	require.True(t, okOwn)
	require.True(t, okBlender)
	require.True(t, okDistinct)
	require.Equal(t, 12, mOwn)
	require.Equal(t, 12, mBlender)
	require.Equal(t, 12, mDistinct)
	require.Equal(t, 10, cOwn)
	require.Equal(t, 9, cBlender)
	require.Equal(t, 2, cDistinct)
	require.Greater(t, cOwn, cBlender)
	require.Greater(t, cBlender, cDistinct)

	// 3 KB prompt differing only in clock vs 1-word diff at end.
	doc := makeProseBody([]string{
		"Quarterly fulfillment metrics across northern warehouses improved steadily over recent cycles.",
		"Automated parcel sorting lines reduced average conveyor dwell time during peak volume hours.",
		"Regional dispatch teams coordinated overnight freight transfers between coastal depots.",
	}, 12)
	require.Greater(t, len(doc), 3000)
	rec3K := "Today is 2026-12-24 10:00:00. Summarize: " + doc + " Focus on toaster."
	live3K := "Today is 2026-12-25 11:00:00. Summarize: " + doc + " Focus on toaster."
	wrong3K := "Today is 2026-12-24 10:00:00. Summarize: " + doc + " Focus on blender."
	c3KOwn, m3KOwn, ok3KOwn := OrderedCommonWordCount(rec3K, live3K)
	c3KWrong, m3KWrong, ok3KWrong := OrderedCommonWordCount(wrong3K, live3K)
	require.True(t, ok3KOwn)
	require.True(t, ok3KWrong)
	require.Equal(t, m3KOwn, m3KWrong)
	require.Equal(t, c3KWrong+1, c3KOwn)

	// > 1,024 filtered common words remaining after trimming prefix/suffix -> ok=false.
	mid := makeLoremText(424242, 1080)
	overA := "startrec " + mid + " endrec"
	overB := "startlive " + mid + " endlive"
	cOver, mOver, okOver := OrderedCommonWordCount(overA, overB)
	require.False(t, okOver)
	require.Zero(t, cOver)
	require.Zero(t, mOver)

	// Non-multi-word texts (<5 words, JSON, HTML, key=value) -> ok=false.
	for _, pair := range [][2]string{
		{"short four word text", "other four word text"},
		{`{"a":"one two three four five"}`, `{"a":"six seven eight nine ten"}`},
		{"<p>one two three four five</p>", "<p>six seven eight nine ten</p>"},
		{"a=1 b=2 c=3 d=4 e=5", "a=6 b=7 c=8 d=9 e=0"},
	} {
		_, _, ok := OrderedCommonWordCount(pair[0], pair[1])
		require.False(t, ok, "non-free-text %q vs %q must return ok=false", pair[0], pair[1])
	}
}
