package dynamicval

import (
	"encoding/base64"
	"math/rand"
	"testing"
)

func TestEvaluateWireBase64UTF8Pair_DualReadingTable(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	eval := func(r, l string) (Verdict, string) {
		v, _, reason := MatchFieldValueVerdict("region", r, l, Options{})
		return v, reason
	}

	// 1. Equal in either reading (raw or decoded) => VerdictAppMinted.
	for _, tc := range []struct {
		name      string
		rec, live string
	}{
		{"raw_word_equal", "zado", "zado"},
		{"b64_equal_both", enc("M\u00fcnchen"), enc("M\u00fcnchen")},
		{"b64_vs_utf8_equal", enc("M\u00fcnchen"), "M\u00fcnchen"},
		{"utf8_vs_b64_equal", "M\u00fcnchen", enc("M\u00fcnchen")},
		{"b64_3byte_cjk_equal", enc("\u5f20"), "\u5f20"},
	} {
		t.Run("equal_"+tc.name, func(t *testing.T) {
			if v, r := EvaluateWireBase64UTF8Pair(tc.rec, tc.live, eval); v != VerdictAppMinted {
				t.Fatalf("%s (%q vs %q): want VerdictAppMinted, got %v (%q)", tc.name, tc.rec, tc.live, v, r)
			}
		})
	}

	// 2. Word/word in both directions => VerdictDifferent.
	for _, tc := range []struct {
		name      string
		rec, live string
	}{
		{"zado_to_shipped", "zado", "shipped"},
		{"shipped_to_zado", "shipped", "zado"},
		{"zape_to_shipped", "zape", "shipped"},
		{"shipped_to_zape", "shipped", "zape"},
		{"zado_to_zape", "zado", "zape"},
		{"Idea_to_shipped", "Idea", "shipped"},
		{"shipped_to_Idea", "shipped", "Idea"},
		{"Isabella_to_shipped", "Isabella", "shipped"},
		{"shipped_to_Isabella", "shipped", "Isabella"},
		{"b64_munchen_to_zado", enc("M\u00fcnchen"), "zado"},
		{"zado_to_b64_munchen", "zado", enc("M\u00fcnchen")},
	} {
		t.Run("word_word_"+tc.name, func(t *testing.T) {
			if v, r := EvaluateWireBase64UTF8Pair(tc.rec, tc.live, eval); v != VerdictDifferent {
				t.Fatalf("%s (%q vs %q): want VerdictDifferent, got %v (%q)", tc.name, tc.rec, tc.live, v, r)
			}
		})
	}

	// 3. Code/code in both directions => not VerdictDifferent (matches raw code/code),
	// including adversarial 4-char/8-char codes that accidentally decode to letters.
	for _, tc := range []struct {
		name      string
		rec, live string
	}{
		{"1KI6_to_7QX2", "1KI6", "7QX2"},
		{"7QX2_to_1KI6", "7QX2", "1KI6"},
		{"546V_to_8R3T", "546V", "8R3T"},
		{"8R3T_to_546V", "8R3T", "546V"},
		{"IE9TYNKL_to_QW4HZ7MB", "IE9TYNKL", "QW4HZ7MB"},
		{"QW4HZ7MB_to_IE9TYNKL", "QW4HZ7MB", "IE9TYNKL"},
		{"L9GXPE1D_to_T2VKR8JC", "L9GXPE1D", "T2VKR8JC"},
		{"T2VKR8JC_to_L9GXPE1D", "T2VKR8JC", "L9GXPE1D"},
		{"SNS7P3VR_to_HX5N9DGY", "SNS7P3VR", "HX5N9DGY"},
		{"HX5N9DGY_to_SNS7P3VR", "HX5N9DGY", "SNS7P3VR"},
		{"zado_to_7qx2", "zado", "7qx2"},
		{"7qx2_to_zado", "7qx2", "zado"},
		{"546V_to_ABCD", "546V", "ABCD"},
		{"ABCD_to_546V", "ABCD", "546V"},
		{"R9OU_to_ABCD", "R9OU", "ABCD"},
		{"ABCD_to_R9OU", "ABCD", "R9OU"},
		{"1LR3_to_ABCD", "1LR3", "ABCD"},
		{"w5x1_to_abcd", "w5x1", "abcd"},
		{"R8SM_to_ABCD", "R8SM", "ABCD"},
		{"3454_to_ABCD_hex", "3454", "ABCD"},
		{"2415_to_ABCD_hex", "2415", "ABCD"},
		{"5YSN57KN_to_ABCDEFGH", "5YSN57KN", "ABCDEFGH"},
	} {
		t.Run("code_code_"+tc.name, func(t *testing.T) {
			if v, r := EvaluateWireBase64UTF8Pair(tc.rec, tc.live, eval); v == VerdictDifferent {
				t.Fatalf("%s (%q vs %q): code/code must NOT be VerdictDifferent, got %v (%q)", tc.name, tc.rec, tc.live, v, r)
			}
		})
	}

	// 4. Code/word & word/code: accidental base64 decoding matches raw code verdict.
	rawCW, _ := eval("7QX2", "shipped")
	rawWC, _ := eval("shipped", "7QX2")
	for _, code := range []string{"1KI6", "546V", "R9OU", "1LR3", "w5x1", "IE9TYNKL", "L9GXPE1D", "SNS7P3VR", "5YSN57KN", "WNCGUE5G"} {
		t.Run("code_word_"+code, func(t *testing.T) {
			if v, _ := EvaluateWireBase64UTF8Pair(code, "shipped", eval); v != rawCW {
				t.Fatalf("%s -> shipped: got %v, want raw verdict %v", code, v, rawCW)
			}
		})
		t.Run("word_code_"+code, func(t *testing.T) {
			if v, _ := EvaluateWireBase64UTF8Pair("shipped", code, eval); v != rawWC {
				t.Fatalf("shipped -> %s: got %v, want raw verdict %v", code, v, rawWC)
			}
		})
	}

	// 5. Real base64 text on both sides and on one side (including spaces, hyphens, underscores).
	for _, tc := range []struct {
		name      string
		rec, live string
		want      Verdict
	}{
		{"both_b64_changed", enc("M\u00fcnchen"), enc("Z\u00fcrich"), VerdictDifferent},
		{"both_b64_changed_rev", enc("Z\u00fcrich"), enc("M\u00fcnchen"), VerdictDifferent},
		{"both_b64_new_uuid", enc("M\u00fcnchen:550e8400-e29b-41d4-a716-446655440001"), enc("M\u00fcnchen:7c9e6679-7425-40de-944b-e07fc1f90ae1"), VerdictAppMinted},
		{"one_b64_munchen_to_berlin", enc("M\u00fcnchen"), "Berlin", VerdictDifferent},
		{"one_b64_berlin_to_munchen", "Berlin", enc("M\u00fcnchen"), VerdictDifferent},
		{"one_b64_jose_to_jose", enc("Jos\u00e9"), "Jose", VerdictDifferent},
		{"one_b64_sao_paulo_to_new_york", enc("S\u00e3o Paulo"), "New York", VerdictDifferent},
		{"one_b64_munchen_nord_to_berlin_mitte", enc("M\u00fcnchen-Nord"), "Berlin-Mitte", VerdictDifferent},
		{"one_b64_cafe_latte_to_green_tea", enc("caf\u00e9_latte"), "green_tea", VerdictDifferent},
	} {
		t.Run("real_b64_"+tc.name, func(t *testing.T) {
			if v, r := EvaluateWireBase64UTF8Pair(tc.rec, tc.live, eval); v != tc.want {
				t.Fatalf("%s: want %v, got %v (%q)", tc.name, tc.want, v, r)
			}
		})
	}

	// 6. WireBase64UTF8Display keeps ASCII words/codes raw and decodes real wire base64.
	if got := WireBase64UTF8Display("zado"); got != "zado" {
		t.Fatalf("WireBase64UTF8Display(zado): got %q, want zado", got)
	}
	if got := WireBase64UTF8Display("Isabella"); got != "Isabella" {
		t.Fatalf("WireBase64UTF8Display(Isabella): got %q, want Isabella", got)
	}
	if got := WireBase64UTF8Display("IE9TYNKL"); got != "IE9TYNKL" {
		t.Fatalf("WireBase64UTF8Display(IE9TYNKL): got %q, want IE9TYNKL", got)
	}
	if got := WireBase64UTF8Display(enc("M\u00fcnchen")); got != "M\u00fcnchen" {
		t.Fatalf("WireBase64UTF8Display(Munchen): got %q, want M\u00fcnchen", got)
	}
	if got := WireBase64UTF8Display(enc("\u00d6")); got != "\u00d6" {
		t.Fatalf("WireBase64UTF8Display(O-umlaut): got %q, want \u00d6", got)
	}
}

func TestEvaluateWireBase64UTF8Pair_RandomCodesParity500(t *testing.T) {
	eval := func(r, l string) (Verdict, string) {
		v, _, reason := MatchFieldValueVerdict("code", r, l, Options{})
		return v, reason
	}
	rng := rand.New(rand.NewSource(20261230))
	gen := func(alphabet string, n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	suites := []struct {
		name     string
		alphabet string
		length   int
		rounds   int
	}{
		{"upper36_4", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 4, 500},
		{"lower36_4", "abcdefghijklmnopqrstuvwxyz0123456789", 4, 500},
		{"hex_4", "0123456789ABCDEF", 4, 500},
		{"base62_4", "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 4, 500},
		{"upper36_8", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 8, 500},
		{"lower36_8", "abcdefghijklmnopqrstuvwxyz0123456789", 8, 500},
		{"hex_8", "0123456789ABCDEF", 8, 500},
		{"base62_8", "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 8, 500},
	}
	for _, s := range suites {
		t.Run(s.name, func(t *testing.T) {
			for i := 0; i < s.rounds; i++ {
				a := gen(s.alphabet, s.length)
				b := gen(s.alphabet, s.length)
				if a == b {
					continue
				}
				wantV, _ := eval(a, b)
				gotV, gotR := EvaluateWireBase64UTF8Pair(a, b, eval)
				if gotV != wantV {
					t.Fatalf("%s round %d (%q -> %q): got %v (%q), want raw %v", s.name, i, a, b, gotV, gotR, wantV)
				}
				wantCW, _ := eval(a, "shipped")
				gotCW, gotCWR := EvaluateWireBase64UTF8Pair(a, "shipped", eval)
				if gotCW != wantCW {
					t.Fatalf("%s round %d (%q -> shipped): got %v (%q), want raw %v", s.name, i, a, gotCW, gotCWR, wantCW)
				}
			}
		})
	}
}
