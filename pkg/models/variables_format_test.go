package models

import (
	"encoding/json"
	"testing"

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
