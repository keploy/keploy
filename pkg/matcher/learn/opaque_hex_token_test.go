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

	// "ffeee224ffeee224ffeee224" uses only [e,f,2,4], so it is both valid
	// lowercase hex (raw bytes 0xff 0xee ... are non-ASCII) and valid base32
	// (decoding to ASCII ")HBk\\)HBk\\)HBk\\" containing '\\').
	const accidentalB32 = "ffeee224ffeee224ffeee224"
	if hb, err := hex.DecodeString(accidentalB32); err != nil || isASCIIText(hb) {
		t.Fatalf("unexpected hex ASCII for %q: err=%v", accidentalB32, err)
	}
	if b, ok := b32Decode(accidentalB32); !ok || !isASCIIText(b) || !strings.Contains(string(b), `\`) {
		t.Fatalf("unexpected b32Decode(%q) = %q (%v)", accidentalB32, string(b), ok)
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
		{"hex24_hex_false_decode_slash_aligned", "s/8ff693ab042ec7836a75df76", "s/6e29327c75506741620a5c51"},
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

			t.Run("soundness_single_case_hex_rejects_non_ascii_base64", func(t *testing.T) {
				for _, tok := range []string{"15c4b828d8ed3640a159dc2a", "b2171a00cc64b21904431597"} {
					if got, ok := decodeText(tok); ok {
						t.Fatalf("decodeText(%q) = %q, true; want false (single-case hex must not fall through to non-ASCII base64)", tok, got)
					}
				}
			})

			// Pin the two documented fail-open cases where the generator or
			// encoding differs between record and replay so any future change
			// to this boundary is deliberate.
			t.Run("documented_fail_open_recorded_binary_hex_vs_live_hex_flowed_id", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				earlier := makeEarlier(dc, "A7K29QXM", "Zq81Lm0X")
				r := "8ff693ab042ec783"
				l := hex.EncodeToString([]byte("Zq81Lm0X"))
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindNoise {
					t.Fatalf("recorded binary hex vs live hex(flowed id) (%q -> %q) = %+v; want KindNoise", r, l, out)
				}
			})

			t.Run("documented_fail_open_recorded_hex_vs_live_b64_in_hex_chars", func(t *testing.T) {
				dc := NewDriftCache()
				dc.clientTests = true
				// base64("ow7sW4") == "b3c3c1c0" (lowercase hex chars whose raw hex bytes are non-ASCII).
				earlier := makeEarlier(dc, "A7K29QXM", "ow7sW4")
				r := hex.EncodeToString([]byte("A7K29QXM"))
				l := base64.StdEncoding.EncodeToString([]byte("ow7sW4"))
				if l != "b3c3c1c0" {
					t.Fatalf("unexpected base64: %q", l)
				}
				rec := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: r}}}
				live := Shape{Leaves: map[string]Leaf{"bind.$1": {Path: "bind.$1", Noise: "bind.$1", Type: String, Value: l}}}
				out := ClassifyFollowing(dc, []string{"bind.$1"}, live, rec, now, earlier, nil, nil, w, nil)
				if len(out) != 1 || out[0].Kind != KindNoise {
					t.Fatalf("recorded hex(flowed id) vs live hex-only base64(flowed id) (%q -> %q) = %+v; want KindNoise", r, l, out)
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
