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
		require.Equal(t, "same template with different embedded dates", rDate)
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
	lengths := []int{1, 2, 7, 63, 64, 65, 127, 128, 129, 255, 256, 300}
	for _, n := range lengths {
		for trial := 0; trial < 10; trial++ {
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
			got := bitParallelLCS300(a, b)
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
