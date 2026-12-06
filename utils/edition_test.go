package utils

import (
	"net/http"
	"testing"
)

func TestCurrentEdition(t *testing.T) {
	orig := Edition
	t.Cleanup(func() { Edition = orig })

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "default oss", raw: DefaultEdition, want: "oss"},
		{name: "empty defaults to oss", raw: "", want: "oss"},
		{name: "whitespace defaults to oss", raw: " \t\n ", want: "oss"},
		{name: "downstream override normalized", raw: " Enterprise ", want: "enterprise"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			Edition = tc.raw
			if got := CurrentEdition(); got != tc.want {
				t.Fatalf("CurrentEdition() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatVersionWithEdition(t *testing.T) {
	cases := []struct {
		name    string
		version string
		edition string
		want    string
	}{
		{name: "oss release", version: "3.8.0", edition: "oss", want: "3.8.0+oss"},
		{name: "enterprise release", version: "3.10.0", edition: "enterprise", want: "3.10.0+enterprise"},
		{name: "dev build", version: DevVersion, edition: "oss", want: "3-dev+oss"},
		{name: "prerelease", version: "3.8.0-rc.1", edition: "oss", want: "3.8.0-rc.1+oss"},
		{name: "blank version stays empty", version: "  ", edition: "oss", want: ""},
		{name: "blank edition defaults to oss", version: "3.8.0", edition: "", want: "3.8.0+oss"},
		{name: "whitespace edition defaults to oss", version: "3.8.0", edition: " \t ", want: "3.8.0+oss"},
		{name: "uppercase and padded edition normalized", version: "3.8.0", edition: "  OSS  ", want: "3.8.0+oss"},
		{name: "mixed-case downstream edition normalized", version: "3.10.0", edition: "\tEnterprise\n", want: "3.10.0+enterprise"},
		{name: "existing build metadata gets dot identifier", version: "3.8.0+abc123", edition: "oss", want: "3.8.0+abc123.oss"},
		{name: "already tagged edition is idempotent", version: "3.8.0+oss", edition: "oss", want: "3.8.0+oss"},
		{name: "already tagged dot edition is idempotent", version: "3.8.0+abc123.OSS", edition: "oss", want: "3.8.0+abc123.OSS"},
		{name: "trailing plus without metadata", version: "3.8.0+", edition: "oss", want: "3.8.0+oss"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatVersionWithEdition(tc.version, tc.edition); got != tc.want {
				t.Fatalf("FormatVersionWithEdition(%q, %q) = %q, want %q", tc.version, tc.edition, got, tc.want)
			}
		})
	}
}

func TestVersionWithEditionReadsGlobals(t *testing.T) {
	origVer, origEd := Version, Edition
	t.Cleanup(func() {
		Version = origVer
		Edition = origEd
	})

	Version = "3.8.0"
	Edition = DefaultEdition
	if got := VersionWithEdition(); got != "3.8.0+oss" {
		t.Fatalf("VersionWithEdition() = %q, want %q", got, "3.8.0+oss")
	}

	Version = "3.10.0"
	Edition = "enterprise"
	if got := VersionWithEdition(); got != "3.10.0+enterprise" {
		t.Fatalf("VersionWithEdition() = %q, want %q", got, "3.10.0+enterprise")
	}
	if Version != "3.10.0" {
		t.Fatalf("Version mutated to %q, must remain pure semver", Version)
	}
}

func TestSetClientVersionHeaders(t *testing.T) {
	origVer, origEd := Version, Edition
	t.Cleanup(func() {
		Version = origVer
		Edition = origEd
	})

	// Nil header must be a safe no-op.
	SetClientVersionHeaders(nil)

	Version = "3.8.0"
	Edition = DefaultEdition
	h := make(http.Header)
	SetClientVersionHeaders(h)
	if got := h.Get(ClientVersionHeader); got != "3.8.0+oss" {
		t.Fatalf("%s = %q, want %q", ClientVersionHeader, got, "3.8.0+oss")
	}
	if got := h.Get(ClientTypeHeader); got != "oss-cli" {
		t.Fatalf("%s = %q, want %q", ClientTypeHeader, got, "oss-cli")
	}
	if got := h.Get(ClientEditionHeader); got != "oss" {
		t.Fatalf("%s = %q, want %q", ClientEditionHeader, got, "oss")
	}

	// Blank Version falls back to DevVersion with edition metadata.
	Version = ""
	Edition = "enterprise"
	h2 := make(http.Header)
	SetClientVersionHeaders(h2)
	if got := h2.Get(ClientVersionHeader); got != "3-dev+enterprise" {
		t.Fatalf("%s = %q, want %q", ClientVersionHeader, got, "3-dev+enterprise")
	}
	if got := h2.Get(ClientTypeHeader); got != "enterprise-cli" {
		t.Fatalf("%s = %q, want %q", ClientTypeHeader, got, "enterprise-cli")
	}
	if got := h2.Get(ClientEditionHeader); got != "enterprise" {
		t.Fatalf("%s = %q, want %q", ClientEditionHeader, got, "enterprise")
	}
}
