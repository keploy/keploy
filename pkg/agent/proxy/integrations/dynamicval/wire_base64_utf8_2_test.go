package dynamicval

import (
	"encoding/base64"
	"math/rand"
	"strings"
	"sync"
	"testing"
)

func TestWireBase64UTF8(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	evalRegion := func(r, l string) (Verdict, string) {
		v, _, reason := MatchFieldValueVerdict("region", r, l, Options{})
		return v, reason
	}
	evalCode := func(r, l string) (Verdict, string) {
		v, _, reason := MatchFieldValueVerdict("code", r, l, Options{})
		return v, reason
	}

	// B1: Real MySQL wire base64-encoded non-ASCII UTF-8 strings that must still
	// be decoded and refused as VerdictDifferent (regression vs unconditional decode).
	b1Cases := []struct {
		name string
		rec  string
		live string
	}{
		// Unpadded 4-char (3-byte) non-ASCII UTF-8.
		{"b1_4char_cjk_zhang_vs_li", enc("\u5f20"), enc("\u674e")},
		{"b1_munchen_vs_4char_cjk_zhang", enc("M\u00fcnchen"), enc("\u5f20")},
		// Unpadded >=8-char UTF-8 with currency symbols.
		{"b1_currency_eur_100_vs_200", enc("\u20ac100"), enc("\u20ac200")},
		{"b1_currency_gbp_1000_vs_2000", enc("\u00a31000"), enc("\u00a32000")},
		{"b1_currency_jpy_1000_vs_2000", enc("\u00a51000"), enc("\u00a52000")},
		// Unpadded >=8-char mixed-script UTF-8.
		{"b1_mixed_hangul_latin", enc("\uc11c\uc6b8abc"), enc("\ubd80\uc0b0abc")},
		{"b1_mixed_han_latin", enc("\u6771\u4eacabc"), enc("\u5927\u962aabc")},
		// Unpadded >=8-char single-case base64 of real non-ASCII UTF-8.
		{"b1_single_case_upper_han", "5L2A5L2A", "5L2B5L2B"},
		{"b1_single_case_lower_vs_mixed_cjk", enc("\u5f20\u5f20"), enc("\u674e\u674e")},
	}
	for _, tc := range b1Cases {
		t.Run(tc.name, func(t *testing.T) {
			if v, r := EvaluateWireBase64UTF8Pair(tc.rec, tc.live, evalRegion); v != VerdictDifferent {
				t.Fatalf("%s (%q vs %q): want VerdictDifferent, got %v (%q)", tc.name, tc.rec, tc.live, v, r)
			}
		})
	}

	// B2: 8-char base62 one-sided code-vs-word parity against raw.
	b2Cases := []struct {
		name string
		rec  string
		live string
	}{
		{"b2_base62_8_d8WIxa9x_vs_shipped", "d8WIxa9x", "shipped"},
	}
	for _, tc := range b2Cases {
		t.Run(tc.name, func(t *testing.T) {
			wantV, _ := evalCode(tc.rec, tc.live)
			gotV, gotR := EvaluateWireBase64UTF8Pair(tc.rec, tc.live, evalCode)
			if gotV != wantV {
				t.Fatalf("%s (%q vs %q): got %v (%q), want raw verdict %v", tc.name, tc.rec, tc.live, gotV, gotR, wantV)
			}
		})
	}

	t.Run("b2_base62_8_random_parity_500", func(t *testing.T) {
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
		rng := rand.New(rand.NewSource(20261230))
		gen := func(n int) string {
			b := make([]byte, n)
			for i := range b {
				b[i] = alphabet[rng.Intn(len(alphabet))]
			}
			return string(b)
		}
		for i := 0; i < 500; i++ {
			a := gen(8)
			b := gen(8)
			if a == b {
				continue
			}
			wantV, _ := evalCode(a, b)
			if gotV, gotR := EvaluateWireBase64UTF8Pair(a, b, evalCode); gotV != wantV {
				t.Fatalf("base62_8 round %d (%q -> %q): got %v (%q), want raw %v", i, a, b, gotV, gotR, wantV)
			}
		}
	})

	// B3: Canonical base64-encoded non-ASCII UTF-8 JSON between 64 KiB and 1 MiB
	// must still decode and match its raw UTF-8 counterpart.
	t.Run("b3_large_70kib_non_ascii_json_decoded_up_to_1mib", func(t *testing.T) {
		pad := strings.Repeat("a", 54*1024)
		rawJSON := `{"city":"M` + "\u00fc" + `nchen","pad":"` + pad + `"}`
		b64 := enc(rawJSON)
		if len(b64) <= 64*1024 || len(b64) > 1<<20 {
			t.Fatalf("test fixture bug: len(b64)=%d must be in (64 KiB, 1 MiB]", len(b64))
		}
		dec, ok := DecodeStoredNonASCIIUTF8Base64(b64)
		if !ok || dec != rawJSON {
			t.Fatalf("DecodeStoredNonASCIIUTF8Base64(len=%d): ok=%v eq=%v, want ok=true equal", len(b64), ok, dec == rawJSON)
		}
		if v, r := EvaluateWireBase64UTF8Pair(b64, rawJSON, evalRegion); v != VerdictAppMinted {
			t.Fatalf("EvaluateWireBase64UTF8Pair(70KiB b64 vs raw): want VerdictAppMinted, got %v (%q)", v, r)
		}
	})

	// Concurrent 200-caller race check on EvaluateWireBase64UTF8Pair.
	t.Run("concurrent_200_callers_race_safe", func(t *testing.T) {
		const callers = 200
		var wg sync.WaitGroup
		errCh := make(chan error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				if v, _ := EvaluateWireBase64UTF8Pair("zado", "shipped", evalRegion); v != VerdictDifferent {
					errCh <- errRaceMismatch("zado->shipped", v)
					return
				}
				if v, _ := EvaluateWireBase64UTF8Pair(enc("M\u00fcnchen"), "M\u00fcnchen", evalRegion); v != VerdictAppMinted {
					errCh <- errRaceMismatch("munchen equal", v)
					return
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

type raceMismatchErr string

func (e raceMismatchErr) Error() string { return string(e) }

func errRaceMismatch(label string, got Verdict) error {
	return raceMismatchErr(label + ": unexpected verdict " + got.String())
}
