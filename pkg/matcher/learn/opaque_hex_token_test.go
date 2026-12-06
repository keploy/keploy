package learn

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestOpaqueHexTokensLearnedAsNoise verifies that opaque random hex tokens
// (such as a 24-hex session token bound to a PostgreSQL UPDATE or embedded in
// a prefixed SQL literal) are classified as noise even when one side happens
// by chance to base64-decode to non-ASCII UTF-8, hex-decode to ASCII with '%'
// or '\', hex-decode to ASCII containing a chance word from an earlier
// recording, or base32-decode to ASCII. Real hex-encoded and base64-encoded
// text (where both sides carry text or only the hex side is paired with a
// non-hex word) continues to be decoded and followed/refused as before.
func TestOpaqueHexTokensLearnedAsNoise(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 19, 23, 0, time.UTC)
	w := &Window{
		Rec: Span{From: now.Add(-50 * time.Millisecond), To: now, Began: now.Add(-60 * time.Millisecond)},
		F:   Span{From: now.Add(5 * time.Second), To: now.Add(5*time.Second + 50*time.Millisecond), Began: now.Add(5*time.Second - 10*time.Millisecond)},
	}
	earlierPayload := &models.Mock{
		Name: "mock-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now.Add(-20 * time.Millisecond),
			ResTimestampMock: now.Add(-15 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: "GET",
				URL:    "http://127.0.0.1:8080/health",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"standard_conforming_strings":"on","id":"A7K29QXM","count":7}`,
			},
		},
	}

	// Build a 24-char single-case hex string in [a-f2-7] whose base32 decode is
	// valid ASCII containing a backslash or chance word.
	b32Hex := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("on 7")))
	// Verify construction: find a 24-char [a-f2-7] run whose b32 decode is ASCII with '\' or "on".
	// "3b373b37..." -> decode directly to verify in test.
	_ = b32Hex
	var accidentalB32 string
	{
		// Construct 15 ASCII bytes whose base32 encoding uses only [a-f2-7].
		// Actually pick 24 chars from [a-f2-7] that base32-decode to ASCII containing '\\' or "on".
		// Wait: base32 of 5 bytes -> 8 chars. Let's encode 3 groups of 5 ASCII bytes that map to [a-f2-7].
		// In base32: A-F = 0..5 (00000..00101), 2-7 = 26..31 (11010..11111).
		// Wait: if we pick raw 24-char [a-f2-7] directly:
		// 5-bit values 26..31 (11010..11111) and 0..5 (00000..00101):
		// To get ASCII 0x20..0x7e in all 5 bytes from 8 base32 symbols:
		// e.g. byte0 = 011xxxxx -> sym0 = 01100..01111 (M-P, not in a-f2-7!).
		// Wait: sym0 in 00000..00101 -> byte0 in 0x00..0x2f (0x20..0x2f = ' '..'/' if sym0=4,5 = e,f!).
		// sym0=4(e) -> 00100_xxx = 0x20..0x27 (' '..'\''); sym0=5(f) -> 00101_xxx = 0x28..0x2f ('('..'/').
		// Check 8-char "f2f2f2f2": let's verify below with b32Decode!
		for _, cand := range []string{
			"ef2ef2ef2ef2ef2ef2ef2ef2",
			"fe2fe2fe2fe2fe2fe2fe2fe2",
		} {
			if b, ok := b32Decode(cand); ok && isASCIIText(b) {
				accidentalB32 = cand
				break
			}
		}
		if accidentalB32 == "" {
			// Directly synthesize 15 bytes whose base32 symbols are in [e,f,2..7] if needed.
			// sym0=5(00101), sym1=26(11010) -> b0 = 00101_110 = 0x2e ('.'), rem=10
			// sym2=5(00101), sym3=27(11011) -> b1 = 10_00101_1 = 0x8b (non-ASCII).
			// Instead sym0=5(00101), sym1=5(00101) -> b0 = 00101_001 = 0x29 (')'), rem=01
			// sym2=4(00100), sym3=4(00100) -> b1 = 01_00100_0 = 0x48 ('H'), rem=0100
			// sym4=4(00100) -> b2 = 0100_0010 = 0x42 ('B'), rem=0
			// sym5=5(00101), sym6=5(00101) -> b3 = 0_00101_00 = 0x14 (ctrl).
			// With sym4=5(00101) -> b2 = 0100_0010 = 0x42 ('B'), rem=1; sym5=4(00100), sym6=5(00101) -> b3 = 1_00100_00 = non-ASCII!
			// With rem=0, sym5=26(11010) -> b3 = 0_11010_xx = 0x68..0x6b ('h'..'k')!
			// sym6=26(11010), sym7=26(11010) -> b3 = 0_11010_11 = 0x6b ('k'), b4 = 010_11010 = 0x5a ('Z')!
			// Check "ffeed222":
			// sym0=5, sym1=5 -> b0=0x29 (')'), rem=01
			// sym2=4, sym3=4 -> b1=0x48 ('H'), rem=0100
			// sym4=4 -> b2=0x42 ('B'), rem=0
			// sym5=26('2'), sym6=26('2') -> b3=0x6b ('k'), rem=010
			// sym7=26('2') -> b4=0x5a ('Z')!
			// Wait: 'f'=5, 'e'=4, '2'=26 -> "ffeee222" repeated 3 times = 24 chars, all in [e,f,2] (valid lowercase hex AND valid base32)!
			cand := "ffeee222ffeee222ffeee222"
			if b, ok := b32Decode(cand); ok && isASCIIText(b) {
				// Also verify hex.DecodeString fails isASCIIText (0xff is non-ASCII!)
				hb, err := hex.DecodeString(cand)
				if err != nil || isASCIIText(hb) {
					t.Fatalf("unexpected hex ASCII for %q", cand)
				}
				// And include '%' (0x25): sym0=4(00100), sym1=26(11010) -> b0=00100_110=0x26('&');
				// sym0=4(00100), sym1=20 -> not hex. sym0=4(00100), sym1=26 -> 0x26.
				// What about '\\' (0x5c = 01011100): rem=010, sym7=28('4'=11100) -> b4=010_11100 = 0x5c ('\\')!
				cand = "ffeee224ffeee224ffeee224"
				if b2, ok2 := b32Decode(cand); !ok2 || !isASCIIText(b2) || !strings.Contains(string(b2), `\`) {
					t.Fatalf("bad synthesized b32 hex %q -> %q (%v)", cand, string(b2), ok2)
				}
				accidentalB32 = cand
			}
		}
	}

	b64JSON := func(tok string) string {
		return base64.StdEncoding.EncodeToString([]byte(`{"token":"` + tok + `"}`))
	}

	noiseCases := []struct {
		name      string
		rec, live string
	}{
		// Exact failing 24-hex tokens that accidentally base64-decode to non-ASCII UTF-8
		{"hex24_b64_false_decode_rec", "15c4b828d8ed3640a159dc2a", "308d84bb887f27ab6d7f94e9"},
		{"hex24_b64_false_decode_live", "1763f5ae0e6131effba0bb94", "b2171a00cc64b21904431597"},
		{"hex24_b64_false_decode_prefixed", "k-15c4b828d8ed3640a159dc2a", "k-308d84bb887f27ab6d7f94e9"},
		{"hex24_b64_false_decode_req_prefix", "REQ-15c4b828d8ed3640a159dc2a", "REQ-308d84bb887f27ab6d7f94e9"},
		{"hex24_b64_false_decode_key_prefix", "KEY-15c4b828d8ed3640a159dc2a", "KEY-308d84bb887f27ab6d7f94e9"},
		{"hex24_b64_false_decode_ref_prefix", "REF-15c4b828d8ed3640a159dc2a", "REF-308d84bb887f27ab6d7f94e9"},
		{"hex24_b64_false_decode_seq_prefix", "SEQ-15c4b828d8ed3640a159dc2a", "SEQ-308d84bb887f27ab6d7f94e9"},
		{"hex24_b64_false_decode_unaligned", "a/b/15c4b828d8ed3640a159dc2a", "c/308d84bb887f27ab6d7f94e9"},
		// Exact failing 24-hex token whose raw bytes happen to be ASCII with '\'
		{"hex24_hex_false_decode_backslash_live", "8ff693ab042ec7836a75df76", "6e29327c75506741620a5c51"},
		{"hex24_hex_false_decode_backslash_rec", "6e29327c75506741620a5c51", "8ff693ab042ec7836a75df76"},
		{"hex24_hex_false_decode_backslash_upper", "8FF693AB042EC7836A75DF76", "6E29327C75506741620A5C51"},
		{"hex24_hex_false_decode_prefixed", "k-8ff693ab042ec7836a75df76", "k-6e29327c75506741620a5c51"},
		{"hex24_hex_false_decode_0x_prefixed", "0x8ff693ab042ec7836a75df76", "0x6e29327c75506741620a5c51"},
		{"hex24_hex_false_decode_inside_b64_json", b64JSON("8ff693ab042ec7836a75df76"), b64JSON("6e29327c75506741620a5c51")},
		// Accidental ASCII hex decoding to chance words ("on", "7", "id") present in earlier mock
		{"hex24_hex_false_decode_chance_word", "8ff693ab042ec7836a75df76", hex.EncodeToString([]byte("on 7 id ok!!"))},
		// Accidental base32 decode of single-case binary hex containing '\'
		{"hex24_b32_false_decode_backslash", "8ff693ab042ec7836a75df76", accidentalB32},
		// All-digit even-length hex token paired with binary lowercase hex
		{"hex24_all_digits_paired_with_binary_hex", "012345678901234567890123", "6e29327c75506741620a5c51"},
		// Multi-line payload with wrapped base64 lines alongside an accidental-ASCII opaque hex token
		{
			"wrapped_multiline_with_opaque_hex_token",
			"SGVsbG8gd29ybGQg\nZnJvbSBrZXBsb3kh\ntok=8ff693ab042ec7836a75df76",
			"SGVsbG8gd29ybGQg\nZnJvbSBrZXBsb3kh\ntok=6e29327c75506741620a5c51",
		},
	}

	for _, proven := range []string{"", "1"} {
		mode := "proven_unset"
		if proven == "1" {
			mode = "proven_1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			for _, tc := range noiseCases {
				t.Run(tc.name, func(t *testing.T) {
					dc := NewDriftCache()
					dc.clientTests = true
					// Mirror pg-learn-e2e: an earlier test's recording served in an older
					// test holds common words like "on", "7", "id".
					raw := []Raw{dc.RawOf(earlierPayload, true).ServedAs(1).ServedAsRecorded().ServedInAnOlderTest()}
					rec := Shape{Leaves: map[string]Leaf{
						"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: tc.rec},
						"bind.$2": {Path: "bind.$2", Noise: "bind.$2", Type: String, Value: "7"},
					}}
					live := Shape{Leaves: map[string]Leaf{
						"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: tc.live},
						"bind.$2": {Path: "bind.$2", Noise: "bind.$2", Type: String, Value: "7"},
					}}
					out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, nil, raw, nil, w, nil)
					if len(out) != 1 || out[0].Kind != KindNoise {
						t.Fatalf("ClassifyFollowing(%q -> %q) = %+v; want KindNoise", tc.rec, tc.live, out)
					}
				})
			}

			// Helper building a non-vacuous Earlier with a populated Payload so
			// ClassifyFollowing actually follows the flowed value (not "no payload").
			makeEarlier := func(dc *DriftCache, recVal, liveVal string) []Earlier {
				recMock := &models.Mock{
					Name: "mock-1",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: now.Add(-20 * time.Millisecond),
						ResTimestampMock: now.Add(-15 * time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://127.0.0.1:8080/id"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + recVal + `"}`},
					},
				}
				liveMock := &models.Mock{
					Name: "mock-1",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: now.Add(-20 * time.Millisecond),
						ResTimestampMock: now.Add(-15 * time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://127.0.0.1:8080/id"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + liveVal + `"}`},
					},
				}
				return []Earlier{{
					Mock:    "mock-1",
					At:      now.Add(-20 * time.Millisecond),
					Own:     true,
					Payload: dc.RawOf(recMock, true).ServedAs(1).ServedLive(dc.RawOf(liveMock, true)),
					Seen: []Seen{{
						Leaf: Leaf{Path: "body.id", Type: String, Value: recVal},
						Live: liveVal,
					}},
				}}
			}

			// Soundness / negative guards: genuine encoded values MUST be followed (KindVariable),
			// never collapsed to KindNoise.
			t.Run("soundness_real_hex_flowed_id_still_followed", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				earlier := makeEarlier(dc, "A7K29QXM", "Zq81Lm0X")
				// Non-vacuity control: unrelated random binary hex against the same Earlier is KindNoise.
				ctrlRec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: "8ff693ab042ec7836a75df76"}}}
				ctrlLive := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: "308d84bb887f27ab6d7f94e9"}}}
				if ctrl := ClassifyFollowing(dc, []string{"bind.$1"}, ctrlLive, ctrlRec, now, earlier, nil, nil, w, nil); len(ctrl) != 1 || ctrl[0].Kind != KindNoise {
					t.Fatalf("non-vacuity control returned %+v; want KindNoise", ctrl)
				}
				r := hex.EncodeToString([]byte("A7K29QXM"))
				l := hex.EncodeToString([]byte("Zq81Lm0X"))
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindVariable || out[0].From.Mock != "mock-1" || out[0].From.Path != "body.id" {
					t.Fatalf("real hex-encoded flowed ID (%q -> %q) = %+v; want KindVariable from mock-1 body.id", r, l, out)
				}
			})

			t.Run("soundness_real_0x_hex_flowed_id_still_followed", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				earlier := makeEarlier(dc, "A7K29QXM", "Zq81Lm0X")
				r := "0x" + hex.EncodeToString([]byte("A7K29QXM"))
				l := "0x" + hex.EncodeToString([]byte("Zq81Lm0X"))
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindVariable || out[0].From.Mock != "mock-1" || out[0].From.Path != "body.id" {
					t.Fatalf("real 0x-hex flowed ID (%q -> %q) = %+v; want KindVariable from mock-1 body.id", r, l, out)
				}
			})

			t.Run("soundness_real_b64_ascii_in_hex_chars_still_followed", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				// base64("ow7sW4") == "b3c3c1c0", base64("kG7oW4") == "a0c3b1c0" (single-case hex!).
				r := base64.StdEncoding.EncodeToString([]byte("ow7sW4"))
				l := base64.StdEncoding.EncodeToString([]byte("kG7oW4"))
				if r != "b3c3c1c0" || l != "a0c3b1c0" {
					t.Fatalf("unexpected base64: %q, %q", r, l)
				}
				earlier := makeEarlier(dc, "ow7sW4", "kG7oW4")
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindVariable || out[0].From.Mock != "mock-1" || out[0].From.Path != "body.id" {
					t.Fatalf("real base64 ASCII in hex chars (%q -> %q) = %+v; want KindVariable from mock-1 body.id", r, l, out)
				}
			})

			t.Run("soundness_real_b32_ascii_in_hex_chars_still_followed", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				// base32(")HBkZ") == "FFEEE222", base32(")HBk[") == "FFEEE223" (lowercase in [a-f2-7]).
				r := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(")HBkZ")))
				l := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(")HBk[")))
				if r != "ffeee222" || l != "ffeee223" {
					t.Fatalf("unexpected base32: %q, %q", r, l)
				}
				earlier := makeEarlier(dc, ")HBkZ", ")HBk[")
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindVariable || out[0].From.Mock != "mock-1" || out[0].From.Path != "body.id" {
					t.Fatalf("real base32 ASCII in hex chars (%q -> %q) = %+v; want KindVariable from mock-1 body.id", r, l, out)
				}
			})

			t.Run("soundness_multislot_binary_hex_does_not_suppress_flowed_hex_slot", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				earlier := makeEarlier(dc, "A7K29QXM", "Zq81Lm0X")
				hRec := hex.EncodeToString([]byte("A7K29QXM"))
				hLive := hex.EncodeToString([]byte("Zq81Lm0X"))
				r := "sig1=" + hRec + "&sig2=8ff693ab042ec783&id=" + hRec
				l := "sig1=8ff693ab042ec783&sig2=" + hLive + "&id=" + hLive
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindVariable || out[0].From.Mock != "mock-1" || out[0].From.Path != "body.id" {
					t.Fatalf("multislot binary+flowed hex (%q -> %q) = %+v; want KindVariable from mock-1 body.id", r, l, out)
				}
			})

			t.Run("soundness_hex_paired_with_non_hex_still_refused", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				raw := []Raw{dc.RawOf(earlierPayload, true).ServedAs(1).ServedAsRecorded().ServedInAnOlderTest()}
				r := "user-" + hex.EncodeToString([]byte("A7K29QXM"))
				l := "user-anonymous"
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, nil, raw, nil, w, nil)
				if len(out) != 1 || out[0].Kind == KindNoise {
					t.Fatalf("hex-encoded flowed ID paired with non-hex (%q -> %q) became %+v; must not be KindNoise", r, l, out)
				}
			})

			t.Run("soundness_hex_ascii_backslash_paired_with_hex_utf8_text_still_refused", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				r := hex.EncodeToString([]byte(`bad\escape12`))
				l := hex.EncodeToString([]byte("привет"))
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, nil, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindUnaccounted {
					t.Fatalf("hex ASCII with backslash vs hex UTF-8 text (%q -> %q) became %+v; want KindUnaccounted", r, l, out)
				}
			})

			t.Run("soundness_real_base64_nonascii_still_refused", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				r := base64.StdEncoding.EncodeToString([]byte("понедельник"))
				l := base64.StdEncoding.EncodeToString([]byte("вторник"))
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, nil, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindUnaccounted || out[0].Why != encodedScriptWhy {
					t.Fatalf("real base64 non-ASCII (%q -> %q) = %+v; want KindUnaccounted with encodedScriptWhy", r, l, out)
				}
			})

			t.Run("soundness_single_case_hex_never_decodes_as_base64", func(t *testing.T) {
				for _, tok := range []string{"15c4b828d8ed3640a159dc2a", "b2171a00cc64b21904431597"} {
					if got, ok := decodeText(tok); ok {
						t.Fatalf("decodeText(%q) = %q, true; want false (single-case hex must not fall through to base64)", tok, got)
					}
				}
			})

			t.Run("soundness_mixed_case_b64_in_hex_chars_still_decodes", func(t *testing.T) {
				// base64("h!Zh!Z") == "aCFaaCFa" (mixed-case ASCII) and
				// base64("iдiд") == "adC0adC0" (mixed-case non-ASCII UTF-8):
				// both use only [0-9a-fA-F] but are mixed-case, NOT single-case hex.
				for _, want := range []struct {
					enc, plain string
				}{
					{"aCFaaCFa", "h!Zh!Z"},
					{"adC0adC0", "iдiд"},
				} {
					enc := base64.StdEncoding.EncodeToString([]byte(want.plain))
					if enc != want.enc {
						t.Fatalf("unexpected base64(%q): %q, want %q", want.plain, enc, want.enc)
					}
					got, ok := decodeText(enc)
					if !ok || got != want.plain {
						t.Fatalf("decodeText(%q) = %q, %v; want %q, true", enc, got, ok, want.plain)
					}
				}
			})
		})
	}
}

// TestOpaqueHexTokensStress200k verifies zero false refusals across 200,000
// deterministic random 24-hex token pairs (both raw and prefixed).
func TestOpaqueHexTokensStress200k(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 19, 23, 0, time.UTC)
	w := &Window{
		Rec: Span{From: now.Add(-50 * time.Millisecond), To: now, Began: now.Add(-60 * time.Millisecond)},
		F:   Span{From: now.Add(5 * time.Second), To: now.Add(5*time.Second + 50*time.Millisecond), Began: now.Add(5*time.Second - 10*time.Millisecond)},
	}
	earlierPayload := &models.Mock{
		Name: "mock-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now.Add(-20 * time.Millisecond),
			ResTimestampMock: now.Add(-15 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: "GET",
				URL:    "http://127.0.0.1:8080/health",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"standard_conforming_strings":"on","TimeZone":"UTC","server_version":"16.13","id":"deadbeef"}`,
			},
		},
	}
	rng := rand.New(rand.NewPCG(20261206, 15989))
	randHex := func() string {
		var b [12]byte
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return hex.EncodeToString(b[:])
	}
	dc := NewDriftCache()
	dc.clientTests = true
	raw := []Raw{dc.RawOf(earlierPayload, true).ServedAs(1).ServedAsRecorded().ServedInAnOlderTest()}
	for i := 0; i < 200000; i++ {
		if i%2000 == 0 {
			dc = NewDriftCache()
			dc.clientTests = true
			raw = []Raw{dc.RawOf(earlierPayload, true).ServedAs(1).ServedAsRecorded().ServedInAnOlderTest()}
		}
		rHex, lHex := randHex(), randHex()
		if i%2 == 1 {
			rHex, lHex = "k-"+rHex, "k-"+lHex
		}
		rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: rHex}}}
		live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: lHex}}}
		out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, nil, raw, nil, w, nil)
		if len(out) != 1 || out[0].Kind != KindNoise {
			t.Fatalf("iteration %d (%q -> %q): got %+v; want KindNoise", i, rHex, lHex, out)
		}
	}
}
