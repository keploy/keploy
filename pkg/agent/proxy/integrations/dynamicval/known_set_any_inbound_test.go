package dynamicval

import (
	"fmt"
	"strings"
	"testing"
)

func TestKnownSet_HasAnyInboundFieldValue(t *testing.T) {
	t.Run("query_from_goa_to_leh_cross_field_and_unrelated_column", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("/trips?from=Goa&to=Leh")

		check := func(phase string, s *KnownSet) {
			// Short values (< 6 chars) must NOT pollute FromOutside (ordinary matching unchanged).
			for _, tok := range []string{"Goa", "Leh", "trips"} {
				if s.FromOutside(tok) {
					t.Fatalf("%s: short token %q must NOT be marked FromOutside", phase, tok)
				}
			}
			// Same-field lookup still rejects wrong field name (ordinary matching unchanged).
			if s.HasInboundFieldValue("dest_city", "Leh") || s.HasInboundFieldValue("from", "Leh") {
				t.Fatalf("%s: HasInboundFieldValue must stay scoped to same field name", phase)
			}
			// Learning veto: HasAnyInboundFieldValue catches to=Leh under dest_city AND from!
			if !s.HasAnyInboundFieldValue("Leh") || !s.HasAnyInboundFieldValue("leh") {
				t.Fatalf("%s: HasAnyInboundFieldValue(Leh) = false, want true", phase)
			}
			if !s.HasAnyInboundFieldValue("Goa") {
				t.Fatalf("%s: HasAnyInboundFieldValue(Goa) = false, want true", phase)
			}
			if !s.HasAnyInboundFieldValue("trips") {
				t.Fatalf("%s: HasAnyInboundFieldValue(trips) from URL path = false, want true", phase)
			}
			// Substrings (< 6 chars) and values that did NOT arrive must stay false!
			for _, absent := range []string{"Le", "eh", "Go", "rip", "Del", "BLR", "8307"} {
				if s.HasAnyInboundFieldValue(absent) {
					t.Fatalf("%s: HasAnyInboundFieldValue(%q) = true, want false", phase, absent)
				}
			}
		}

		check("mutable", ks)
		ks.Freeze()
		check("frozen", ks)
	})

	t.Run("json_body_short_values_and_no_subword_match", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(`{"from":"Goa","to":"Leh","count":1,"flag":true,"zero":0,"note":"celebrate","req_id":"a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"}`)
		ks.Freeze()

		// Whole values from JSON (including 1, 0, true - no exception list) hit.
		for _, present := range []string{"Goa", "Leh", "1", "0", "true", "celebrate", "a3f8c21e9b4d4e7a8c1f2d6e9a0b4c11"} {
			if !ks.HasAnyInboundFieldValue(present) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = false, want true", present)
			}
		}
		// Parts of words ("rat" inside "celebrate", "ebr", "Le") and absent values stay false.
		for _, absent := range []string{"rat", "ebr", "cel", "Le", "false", "2", "Del", "from", "to"} {
			if ks.HasAnyInboundFieldValue(absent) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = true, want false (sub-word or absent)", absent)
			}
		}
		// Ordinary matching FromOutside stays untouched for <6-char values.
		for _, short := range []string{"Goa", "Leh", "1", "0", "true"} {
			if ks.FromOutside(short) {
				t.Fatalf("FromOutside(%q) = true, want false", short)
			}
		}
	})

	t.Run("top_level_json_array_and_url_path_segments", func(t *testing.T) {
		ksArr := NewKnownSet()
		ksArr.AddInboundTokensFromText(`["Goa","Leh",42,true]`)
		ksArr.Freeze()
		for _, present := range []string{"Goa", "Leh", "42", "true"} {
			if !ksArr.HasAnyInboundFieldValue(present) {
				t.Fatalf("top-level array: HasAnyInboundFieldValue(%q) = false, want true", present)
			}
		}
		if ksArr.HasAnyInboundFieldValue("99") || ksArr.HasAnyInboundFieldValue("Le") {
			t.Fatal("top-level array: unexpected hit for absent or sub-word value")
		}

		ksURL := NewKnownSet()
		ksURL.AddInboundTokensFromText("https://api.example.com/v1/cities/Leh/42?mode=fast")
		ksURL.Freeze()
		for _, present := range []string{"v1", "cities", "Leh", "42", "fast"} {
			if !ksURL.HasAnyInboundFieldValue(present) {
				t.Fatalf("URL path: HasAnyInboundFieldValue(%q) = false, want true", present)
			}
		}
		if ksURL.HasAnyInboundFieldValue("cit") || ksURL.HasAnyInboundFieldValue("Del") {
			t.Fatal("URL path: unexpected hit for sub-word or absent value")
		}
	})

	t.Run("grpc_protoscope_different_field_numbers_and_nested", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("1: 42\n2: {\"Leh\"}\n3: 8307i32\n4: {\n  1: \"Goa\"\n  2: -7i64\n}\n5: `deadbeef`\n")
		ks.Freeze()

		for _, present := range []string{"42", "Leh", "8307", "Goa", "-7"} {
			if !ks.HasAnyInboundFieldValue(present) {
				t.Fatalf("gRPC protoscope: HasAnyInboundFieldValue(%q) = false, want true", present)
			}
		}
		for _, absent := range []string{"1", "2", "3", "4", "99", "Le", "deadbeef", "Del"} {
			if ks.HasAnyInboundFieldValue(absent) {
				t.Fatalf("gRPC protoscope: HasAnyInboundFieldValue(%q) = true, want false", absent)
			}
		}
		// Clock time inside plain text must not be misparsed as protoscope.
		ksClock := NewKnownSet()
		ksClock.AddInboundTokensFromText("10:30:00")
		ksClock.Freeze()
		if ksClock.HasAnyInboundFieldValue("30") || ksClock.HasAnyInboundFieldValue("00") {
			t.Fatal("clock time 10:30:00 must not emit protoscope sub-fields")
		}
	})

	t.Run("merge_reset_freeze_and_recorded_set_isolation", func(t *testing.T) {
		inb := NewKnownSet()
		inb.AddInboundFieldValue("to", "Leh")
		inb.AddInbound("42")
		inb.Freeze()

		// Writes after Freeze are ignored.
		inb.AddInboundFieldValue("city", "Del")
		if inb.HasAnyInboundFieldValue("Del") {
			t.Fatal("writes after Freeze must be ignored")
		}

		// MergeOutsideFrom preserves HasAnyInboundFieldValue across mutable & frozen merges.
		merged := NewKnownSet()
		merged.MergeOutsideFrom(inb)
		if !merged.HasAnyInboundFieldValue("Leh") || !merged.HasAnyInboundFieldValue("42") {
			t.Fatal("mutable MergeOutsideFrom lost HasAnyInboundFieldValue")
		}
		merged.Freeze()
		if !merged.HasAnyInboundFieldValue("Leh") || !merged.HasAnyInboundFieldValue("42") {
			t.Fatal("frozen MergeOutsideFrom lost HasAnyInboundFieldValue")
		}

		// Reset clears inboundAnyValues.
		mut := NewKnownSet()
		mut.AddInboundFieldValue("to", "Leh")
		mut.Reset()
		if mut.HasAnyInboundFieldValue("Leh") {
			t.Fatal("Reset must clear inboundAnyValues")
		}

		// Recorded mocks (AddRequest / AddAnswer / AddRecorded) must NEVER populate
		// HasAnyInboundFieldValue (strictly open test's own inbound request only).
		rec := NewKnownSet()
		rec.AddRequest("Leh")
		rec.AddAnswer("Goa")
		rec.AddRecorded("mock-1", "42")
		rec.Freeze()
		for _, v := range []string{"Leh", "Goa", "42"} {
			if rec.HasAnyInboundFieldValue(v) {
				t.Fatalf("recorded mock value %q leaked into HasAnyInboundFieldValue", v)
			}
		}
	})

	t.Run("json_keys_excluded_multiline_protoscope_and_cap_enforced", func(t *testing.T) {
		ks := NewKnownSet()
		raw := `{"destination":"Goa","status":"ok","customer_name":"Ria"}`
		ks.AddInbound(raw)
		ks.AddInboundTokensFromText(raw)
		ks.Freeze()
		for _, val := range []string{"Goa", "ok", "Ria"} {
			if !ks.HasAnyInboundFieldValue(val) {
				t.Fatalf("JSON value %q missing from HasAnyInboundFieldValue", val)
			}
		}
		for _, key := range []string{"destination", "status", "customer_name"} {
			if ks.HasAnyInboundFieldValue(key) {
				t.Fatalf("JSON key %q leaked into HasAnyInboundFieldValue", key)
			}
		}

		ksProto := NewKnownSet()
		ksProto.AddInboundTokensFromText("2: {\n  \"Leh\"\n}\n3: 8307\n")
		ksProto.Freeze()
		if !ksProto.HasAnyInboundFieldValue("Leh") || !ksProto.HasAnyInboundFieldValue("8307") {
			t.Fatal("multiline protoscope value missing from HasAnyInboundFieldValue")
		}

		// Hard cap on inboundAnyValues even when AddInbound is called repeatedly.
		ksCap := NewKnownSet()
		for i := 0; i < maxInboundAnyValuesCap+500; i++ {
			ksCap.AddInbound(fmt.Sprintf("v-%06d", i))
		}
		ksCap.Freeze()
		if len(ksCap.frozenInboundAnyValues) > maxInboundAnyValuesCap {
			t.Fatalf("frozenInboundAnyValues len=%d exceeds cap %d", len(ksCap.frozenInboundAnyValues), maxInboundAnyValuesCap)
		}
		if !ksCap.HasAnyInboundFieldValue("unseen-after-cap") {
			t.Fatal("truncated cap set must fail closed (return true)")
		}
	})
}

func TestKnownSet_HasAnyInboundFieldValue_TruncatedFailClosed(t *testing.T) {
	t.Run("over_4096_values_limit", func(t *testing.T) {
		var exact strings.Builder
		exact.WriteByte('{')
		for i := 0; i < maxInboundFieldValuesBudget; i++ {
			if i > 0 {
				exact.WriteByte(',')
			}
			fmt.Fprintf(&exact, `"k%d":"v%d"`, i, i)
		}
		exact.WriteByte('}')
		ksExact := NewKnownSet()
		ksExact.AddInboundTokensFromText(exact.String())
		ksExact.Freeze()
		if ksExact.HasAnyInboundFieldValue("never-sent-999") {
			t.Fatal("exact 4096 values must not mark truncated")
		}

		var over strings.Builder
		over.WriteByte('{')
		for i := 0; i <= maxInboundFieldValuesBudget; i++ {
			if i > 0 {
				over.WriteByte(',')
			}
			fmt.Fprintf(&over, `"k%d":"v%d"`, i, i)
		}
		over.WriteByte('}')
		ksOver := NewKnownSet()
		ksOver.AddInboundTokensFromText(over.String())
		if !ksOver.HasAnyInboundFieldValue("never-sent-999") {
			t.Fatal("mutable >4096 values must fail closed (return true)")
		}
		ksOver.Freeze()
		if !ksOver.HasAnyInboundFieldValue("never-sent-999") {
			t.Fatal("frozen >4096 values must fail closed (return true)")
		}
	})

	t.Run("over_512kb_text_and_json_limit", func(t *testing.T) {
		// >512 KiB JSON body
		var bigJSON strings.Builder
		bigJSON.WriteString(`{"items":[`)
		for i := 0; bigJSON.Len() <= maxInboundFieldJSONBytes+64; i++ {
			if i > 0 {
				bigJSON.WriteByte(',')
			}
			fmt.Fprintf(&bigJSON, `{"a":"v%05d"}`, i)
		}
		bigJSON.WriteString(`]}`)
		ksJSON := NewKnownSet()
		ksJSON.AddInboundTokensFromText(bigJSON.String())
		ksJSON.Freeze()
		if !ksJSON.HasAnyInboundFieldValue("never-sent-json") {
			t.Fatal(">512 KiB JSON body must fail closed (return true)")
		}

		// >512 KiB plain KV text
		bigText := strings.Repeat("k=v&", (maxInboundFieldTextBytes/4)+32)
		ksText := NewKnownSet()
		ksText.AddInboundTokensFromText(bigText)
		ksText.Freeze()
		if !ksText.HasAnyInboundFieldValue("never-sent-text") {
			t.Fatal(">512 KiB text must fail closed (return true)")
		}
	})

	t.Run("over_max_jwt_len_value", func(t *testing.T) {
		huge := strings.Repeat("a", MaxJWTLen+1)

		ksDirect := NewKnownSet()
		ksDirect.AddInbound(huge)
		ksDirect.Freeze()
		if !ksDirect.HasAnyInboundFieldValue("never-sent-direct") {
			t.Fatal("AddInbound(>MaxJWTLen) must fail closed (return true)")
		}

		ksField := NewKnownSet()
		ksField.AddInboundFieldValue("note", huge)
		ksField.Freeze()
		if !ksField.HasAnyInboundFieldValue("never-sent-field") {
			t.Fatal("AddInboundFieldValue(>MaxJWTLen) must fail closed (return true)")
		}

		ksJSON := NewKnownSet()
		ksJSON.AddInboundTokensFromText(`{"blob":"` + huge + `","to":"Leh"}`)
		ksJSON.Freeze()
		if !ksJSON.HasAnyInboundFieldValue("never-sent-json-val") {
			t.Fatal("JSON value >MaxJWTLen must fail closed (return true)")
		}
	})

	t.Run("over_json_depth_limit", func(t *testing.T) {
		deep := strings.Repeat(`{"a":`, maxInboundFieldJSONDepth+2) + `"Leh"` + strings.Repeat(`}`, maxInboundFieldJSONDepth+2)
		ksDeep := NewKnownSet()
		ksDeep.AddInboundTokensFromText(deep)
		ksDeep.Freeze()
		if !ksDeep.HasAnyInboundFieldValue("never-sent-deep") {
			t.Fatal("JSON depth >8 must fail closed (return true)")
		}
	})

	t.Run("survives_freeze_merge_and_clears_on_reset", func(t *testing.T) {
		huge := strings.Repeat("z", MaxJWTLen+1)

		// Mutable source -> MergeOutsideFrom -> Freeze
		srcMut := NewKnownSet()
		srcMut.AddInboundFieldValue("blob", huge)
		dstFromMut := NewKnownSet()
		dstFromMut.MergeOutsideFrom(srcMut)
		if !dstFromMut.HasAnyInboundFieldValue("unseen") {
			t.Fatal("mutable MergeOutsideFrom lost truncated mark")
		}
		dstFromMut.Freeze()
		if !dstFromMut.HasAnyInboundFieldValue("unseen") {
			t.Fatal("Freeze after mutable MergeOutsideFrom lost truncated mark")
		}

		// Frozen source -> MergeOutsideFrom -> Freeze
		srcMut.Freeze()
		dstFromFrozen := NewKnownSet()
		dstFromFrozen.MergeOutsideFrom(srcMut)
		if !dstFromFrozen.HasAnyInboundFieldValue("unseen") {
			t.Fatal("frozen MergeOutsideFrom lost truncated mark")
		}
		dstFromFrozen.Freeze()
		if !dstFromFrozen.HasAnyInboundFieldValue("unseen") {
			t.Fatal("Freeze after frozen MergeOutsideFrom lost truncated mark")
		}

		// Merge that exceeds maxInboundAnyValuesCap marks destination truncated
		half := NewKnownSet()
		for i := 0; i < maxInboundFieldValuesBudget+10; i++ {
			half.AddInbound(fmt.Sprintf("h1-%05d", i))
		}
		half.Freeze()
		dstCap := NewKnownSet()
		for i := 0; i < maxInboundFieldValuesBudget+10; i++ {
			dstCap.AddInbound(fmt.Sprintf("h2-%05d", i))
		}
		dstCap.MergeOutsideFrom(half)
		dstCap.Freeze()
		if !dstCap.HasAnyInboundFieldValue("unseen-merge-cap") {
			t.Fatal("MergeOutsideFrom exceeding cap must mark destination truncated")
		}

		// Reset clears truncated mark on a mutable set
		mut := NewKnownSet()
		mut.AddInboundFieldValue("blob", huge)
		if !mut.HasAnyInboundFieldValue("unseen") {
			t.Fatal("premise: truncated mutable set must return true")
		}
		mut.Reset()
		if mut.HasAnyInboundFieldValue("unseen") {
			t.Fatal("Reset must clear truncated mark on mutable set")
		}
		// Empty/whitespace val stays false even on truncated set
		if !srcMut.HasAnyInboundFieldValue("x") || srcMut.HasAnyInboundFieldValue("") || srcMut.HasAnyInboundFieldValue("   ") {
			t.Fatal("empty/whitespace val must stay false on truncated set")
		}
	})
}

func BenchmarkInboundKnownSet_BuildFreeze(b *testing.B) {
	const jsonBody = `{"order_id":"550e8400-e29b-41d4-a716-446655440003","from":"Goa","to":"Leh","amount":8307,"currency":"INR","active":true,"note":"celebrate delivery"}`
	const urlPath = "/v1/trips/42?from=Goa&to=Leh&limit=10"
	const grpcBody = "1: {\"Goa\"}\n2: {\"Leh\"}\n3: 8307\n4: 42i32\n"

	b.Run("http_json_and_url", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ks := NewKnownSet()
			ks.AddInbound(urlPath)
			ks.AddInboundTokensFromText(urlPath)
			ks.AddInbound(jsonBody)
			ks.AddInboundTokensFromText(jsonBody)
			ks.AddInboundFieldValue("x-region", "IN")
			ks.Freeze()
		}
	})

	b.Run("grpc_protoscope", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ks := NewKnownSet()
			ks.AddInbound(grpcBody)
			ks.AddInboundTokensFromText(grpcBody)
			ks.Freeze()
		}
	})

	var big strings.Builder
	big.WriteByte('{')
	for i := 0; i < 500; i++ {
		if i > 0 {
			big.WriteByte(',')
		}
		fmt.Fprintf(&big, `"f%d":"v%d"`, i, i)
	}
	big.WriteByte('}')
	bigJSON := big.String()
	b.Run("large_500_fields_json", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ks := NewKnownSet()
			ks.AddInboundTokensFromText(bigJSON)
			ks.Freeze()
		}
	})

	b.Run("recorded_set_100_mocks", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ks := NewKnownSet()
			for j := 0; j < 100; j++ {
				ks.AddRequestTokensFromText(jsonBody)
				ks.AddAnswerTokensFromText(jsonBody)
			}
			ks.Freeze()
		}
	})
}
