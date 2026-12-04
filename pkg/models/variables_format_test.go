package models

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"gopkg.in/yaml.v3"
)

func TestIsUUIDv4(t *testing.T) {
	valid := []string{
		"fff805f2-e2c5-4c0e-a656-6ac238c8b5c9",
		"7a91c304-8b2d-4f19-8e01-2c4b8a7d6e5f",
		"7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f",
		"7a91c304-8b2d-4f19-ae01-2c4b8a7d6e5f",
		"7a91c304-8b2d-4f19-be01-2c4b8a7d6e5f",
		"7A91C304-8B2D-4F19-AE01-2C4B8A7D6E5F",
		"00000000-0000-4000-8000-000000000000",
	}
	for _, s := range valid {
		if !IsUUIDv4(s) {
			t.Errorf("IsUUIDv4(%q) = false; want true", s)
		}
	}
	invalid := []string{
		"",
		"not-a-uuid",
		"fff805f2-e2c5-4c0e-a656-6ac238c8b5c",   // 35 chars
		"fff805f2-e2c5-4c0e-a656-6ac238c8b5c90", // 37 chars
		"fff805f2-e2c5-1c0e-a656-6ac238c8b5c9",  // version 1
		"fff805f2-e2c5-5c0e-a656-6ac238c8b5c9",  // version 5
		"0199f1c4-8f40-7c3a-9b1e-2f6d3a4b5c6d",  // version 7
		"fff805f2-e2c5-4c0e-0656-6ac238c8b5c9",  // variant 0
		"fff805f2-e2c5-4c0e-7656-6ac238c8b5c9",  // variant 7
		"fff805f2-e2c5-4c0e-c656-6ac238c8b5c9",  // variant c
		"fff805f2-e2c5-4c0e-f656-6ac238c8b5c9",  // variant f
		"fff805f2_e2c5-4c0e-a656-6ac238c8b5c9",  // underscore instead of dash
		"ggg805f2-e2c5-4c0e-a656-6ac238c8b5c9",  // non-hex char
	}
	for _, s := range invalid {
		if IsUUIDv4(s) {
			t.Errorf("IsUUIDv4(%q) = true; want false", s)
		}
	}
}

func TestMockVariableFormatRoundTripAndMerge(t *testing.T) {
	orig := MockVariables{
		"appId": {
			Recorded: "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9",
			Bind:     "body.cmd.filter.appId",
			Format:   VariableFormatUUID4,
		},
	}

	// JSON round-trip.
	jb, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var fromJSON MockVariables
	if err := json.Unmarshal(jb, &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if fromJSON["appId"].Format != VariableFormatUUID4 {
		t.Fatalf("JSON Format = %q; want %q", fromJSON["appId"].Format, VariableFormatUUID4)
	}

	// YAML round-trip.
	yb, err := yaml.Marshal(orig)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	var fromYAML MockVariables
	if err := yaml.Unmarshal(yb, &fromYAML); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if fromYAML["appId"].Format != VariableFormatUUID4 {
		t.Fatalf("YAML Format = %q; want %q", fromYAML["appId"].Format, VariableFormatUUID4)
	}

	// BSON round-trip.
	bb, err := bson.Marshal(orig)
	if err != nil {
		t.Fatalf("bson.Marshal: %v", err)
	}
	var fromBSON MockVariables
	if err := bson.Unmarshal(bb, &fromBSON); err != nil {
		t.Fatalf("bson.Unmarshal: %v", err)
	}
	if fromBSON["appId"].Format != VariableFormatUUID4 {
		t.Fatalf("BSON Format = %q; want %q", fromBSON["appId"].Format, VariableFormatUUID4)
	}

	// MergeVariables preserves Format from bind side.
	useOnly := MockVariables{"appId": {Recorded: orig["appId"].Recorded, Use: []string{"body.cmd.filter._id"}}}
	merged := MergeVariables(useOnly, orig)
	if merged["appId"].Format != VariableFormatUUID4 || merged["appId"].Bind != "body.cmd.filter.appId" {
		t.Fatalf("MergeVariables = %+v; want Format=%q and Bind preserved", merged["appId"], VariableFormatUUID4)
	}
	if merged["appId"].Minted != nil {
		t.Fatalf("MergeVariables Minted = %+v; want nil", merged["appId"].Minted)
	}

	// MergeVariables preserves Format when both sides bind the same place
	// (e.g., cross-test run-* bind with empty Format merged with own bind),
	// regardless of argument order, keeps Minted on the existing bind (per
	// TestMergeVariablesKeepsAMintedMarkWithItsBind), and never leaves Bind
	// duplicated in Use/ByForm.
	bareBind := MockVariables{
		"appId": {
			Recorded: orig["appId"].Recorded,
			Bind:     "body.cmd.filter.appId",
			Use:      []string{"body.cmd.filter.appId", "body.cmd.filter._id"},
			ByForm:   map[string]ClockOffset{"body.cmd.filter.appId": {Res: time.Second}},
		},
	}
	withFormat := MockVariables{
		"appId": {
			Recorded: orig["appId"].Recorded,
			Bind:     "body.cmd.filter.appId",
			Format:   VariableFormatUUID4,
		},
	}
	for _, pair := range [][2]MockVariables{{bareBind, withFormat}, {withFormat, bareBind}} {
		got := MergeVariables(pair[0], pair[1])["appId"]
		if got.Format != VariableFormatUUID4 {
			t.Fatalf("MergeVariables lost Format across bind merge: %+v", got)
		}
		if len(got.Use) != 1 || got.Use[0] != "body.cmd.filter._id" {
			t.Fatalf("MergeVariables kept Bind inside Use: %+v", got.Use)
		}
		if len(got.ByForm) != 0 {
			t.Fatalf("MergeVariables kept Bind inside ByForm: %+v", got.ByForm)
		}
	}
}

func TestIsUUIDv4Base64(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"valid v4", "//gF8uLFTE6mVmrCOMi1yQ==", true},
		{"valid v4 variant 9", "epHDBIstTxmeASxLin1uXw==", true},
		{"v7 rejected", "AZnxxI9AfDqbfi9tOktcbQ==", false},
		{"variant 0 rejected", "//gF8uLFTE4GVmrCOMi1yQ==", false},
		{"wrong length", "//gF8uLF", false},
		{"canonical string rejected", "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9", false},
		{"invalid base64", "!!!!----====++++////@@@@", false},
	}
	for _, tc := range cases {
		if got := IsUUIDv4Base64(tc.in); got != tc.want {
			t.Errorf("%s: IsUUIDv4Base64(%q) = %v; want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestExtractAndContainsUUIDv4_EncodingsAndBounds(t *testing.T) {
	const (
		target    = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		targetHex = "7a91c3048b2d4f199e012c4b8a7d6e5f"
		targetUp  = "7A91C304-8B2D-4F19-9E01-2C4B8A7D6E5F"
		other     = "9e9d3bbb-4711-47d4-b6ac-ee2563308712"
		v7UUID    = "0199f1c4-8f40-7c3a-9b1e-2f6d3a4b5c6d"
		v7Hex     = "0199f1c48f407c3a9b1e2f6d3a4b5c6d"
	)
	raw, err := hex.DecodeString(targetHex)
	if err != nil {
		t.Fatal(err)
	}
	b64Std := base64.StdEncoding.EncodeToString(raw)

	// C# legacy byte order: first 3 fields little-endian.
	var cs [16]byte
	cs[0], cs[1], cs[2], cs[3] = raw[3], raw[2], raw[1], raw[0]
	cs[4], cs[5] = raw[5], raw[4]
	cs[6], cs[7] = raw[7], raw[6]
	copy(cs[8:], raw[8:])
	b64CS := base64.StdEncoding.EncodeToString(cs[:])

	// Java legacy byte order: two 8-byte halves reversed.
	var jv [16]byte
	for i := 0; i < 8; i++ {
		jv[i] = raw[7-i]
		jv[8+i] = raw[15-i]
	}
	b64Java := base64.StdEncoding.EncodeToString(jv[:])

	jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	jwtPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + target + `"}`))
	jwtTok := jwtHdr + "." + jwtPay + ".c2ln"

	jwtKidHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"` + target + `"}`))
	jwtKidPay := base64.RawURLEncoding.EncodeToString([]byte(`{"scope":"read"}`))
	jwtKidTok := jwtKidHdr + "." + jwtKidPay + ".c2ln"

	positives := []struct {
		name string
		text string
	}{
		{"dashed_lower", `{"id":"` + target + `"}`},
		{"dashed_upper", `{"id":"` + targetUp + `"}`},
		{"32hex_lower", `{"id":"` + targetHex + `"}`},
		{"32hex_upper", `{"id":"` + strings.ToUpper(targetHex) + `"}`},
		{"postgres_bytea_hex", `\x` + targetHex},
		{"single_percent_escaped", `https://example.test/r?next=%2Fitems%2F` + target + `%2Fview`},
		{"double_percent_escaped", `https://example.test/r?next=%252Fitems%252F` + target + `%252Fview`},
		{"percent_escaped_32hex", `https://example.test/r?next=%2Fitems%2F` + targetHex + `%2Fview`},
		{"json_unicode_escape_dashed", `"\u003ca href=\"/apps\"\u003e` + target + `\u003c/a\u003e"`},
		{"json_unicode_escape_32hex", `"\u003e` + targetHex + `\u003c"`},
		{"json_ampersand_escape", `"\u0026` + target + `"`},
		{"bson_v2_subtype_04", `{"_id":{"$binary":{"base64":"` + b64Std + `","subType":"04"}}}`},
		{"bson_v2_subtype_short4", `{"_id":{"$binary":{"base64":"` + b64Std + `","subType":"4"}}}`},
		{"bson_v1_subtype_04", `{"_id":{"$binary":"` + b64Std + `","$type":"04"}}`},
		{"bson_v2_subtype_03_std", `{"_id":{"$binary":{"base64":"` + b64Std + `","subType":"03"}}}`},
		{"bson_v2_subtype_short3_std", `{"_id":{"$binary":{"base64":"` + b64Std + `","subType":"3"}}}`},
		{"bson_v1_subtype_03_std", `{"_id":{"$binary":"` + b64Std + `","$type":"03"}}`},
		{"bson_v2_subtype_03_csharp", `{"_id":{"$binary":{"base64":"` + b64CS + `","subType":"03"}}}`},
		{"bson_v2_subtype_03_java", `{"_id":{"$binary":{"base64":"` + b64Java + `","subType":"03"}}}`},
		{"jwt_sub_claim", `{"access_token":"` + jwtTok + `"}`},
		{"jwt_kid_header", `{"access_token":"` + jwtKidTok + `"}`},
	}

	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractUUIDv4s(tc.text)
			found := false
			for _, u := range got {
				if u == target {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("ExtractUUIDv4s(%s) = %v; want to include %q", tc.name, got, target)
			}
			if !ContainsUUIDv4(tc.text, target) {
				t.Errorf("ContainsUUIDv4(%s, lower) = false; want true", tc.name)
			}
			if !ContainsUUIDv4(tc.text, targetUp) {
				t.Errorf("ContainsUUIDv4(%s, upper) = false; want true", tc.name)
			}
			if !ContainsUUIDv4(tc.text, b64Std) {
				t.Errorf("ContainsUUIDv4(%s, base64) = false; want true", tc.name)
			}
			if ContainsUUIDv4(tc.text, other) {
				t.Errorf("ContainsUUIDv4(%s, unrelated) = true; want false", tc.name)
			}
		})
	}

	negatives := []struct {
		name string
		text string
	}{
		{"hex_adjacent_dashed_left", "a" + target},
		{"hex_adjacent_dashed_right", target + "f"},
		{"longer_64hex_sha", targetHex + targetHex},
		{"v7_dashed", v7UUID},
		{"v7_32hex", v7Hex},
		{"bson_subtype_00_ignored", `{"_id":{"$binary":{"base64":"` + b64Std + `","subType":"00"}}}`},
		{"plain_text_no_uuid", `{"status":"ok","items":[1,2,3]}`},
	}
	for _, tc := range negatives {
		t.Run("negative_"+tc.name, func(t *testing.T) {
			if got := ExtractUUIDv4s(tc.text); len(got) != 0 {
				t.Errorf("ExtractUUIDv4s(%s) = %v; want nil/empty", tc.name, got)
			}
			if ContainsUUIDv4(tc.text, target) {
				t.Errorf("ContainsUUIDv4(%s) = true; want false", tc.name)
			}
		})
	}
}

func TestExtractUUIDv4s_LinearScalingAndBoundedEscapeWindow(t *testing.T) {
	t.Run("50000_distinct_uuids_linear", func(t *testing.T) {
		const n = 50000
		var b strings.Builder
		b.Grow(n * 42)
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, `{"id":"7a91c304-8b2d-4f19-9e01-%012x"}`, i)
		}
		payload := b.String()
		start := time.Now()
		got := ExtractUUIDv4s(payload)
		elapsed := time.Since(start)
		if len(got) != n {
			t.Fatalf("ExtractUUIDv4s returned %d ids; want %d", len(got), n)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("ExtractUUIDv4s(%d ids) took %v; expected linear-time scan well under 2s", n, elapsed)
		}
	})

	t.Run("64MiB_body_with_single_percent_escape_avoids_whole_body_copy", func(t *testing.T) {
		const target = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
		const size = 64 * 1024 * 1024
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = 'x'
		}
		esc := "%2F" + target + "%2F"
		copy(buf[size/2:], esc)
		body := string(buf)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got := ExtractUUIDv4s(body)
		runtime.ReadMemStats(&after)

		if len(got) != 1 || got[0] != target {
			t.Fatalf("ExtractUUIDv4s(64MiB escaped) = %v; want [%s]", got, target)
		}
		allocDelta := after.TotalAlloc - before.TotalAlloc
		if allocDelta > 4*1024*1024 {
			t.Fatalf("ExtractUUIDv4s(64MiB with one %%2F) allocated %d bytes; want bounded local decode window (<4 MiB)", allocDelta)
		}
	})
}
