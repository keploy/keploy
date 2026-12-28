//go:build !windows

package utils

import (
	"os"
	"testing"
)

func TestParseSudoUID(t *testing.T) {
	tests := []struct {
		raw    string
		want   uint32
		wantOK bool
	}{
		{"", 0, false},
		{"   ", 0, false},
		{"0", 0, false},
		{"-1", 0, false},
		{"nobody", 0, false},
		{"2147483648", 0, false},
		{"4294967295", 0, false},
		{"1", 1, true},
		{"1001", 1001, true},
		{" 4242 \n", 4242, true},
		{"2147483647", 2147483647, true},
	}
	for _, tc := range tests {
		got, ok := ParseSudoUID(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("ParseSudoUID(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestParseSudoGID(t *testing.T) {
	tests := []struct {
		raw    string
		want   uint32
		wantOK bool
	}{
		{"", 0, false},
		{"   ", 0, false},
		{"-1", 0, false},
		{"nobody", 0, false},
		{"2147483648", 0, false},
		{"4294967295", 0, false},
		{"0", 0, true},
		{"1", 1, true},
		{"1001", 1001, true},
		{" 4242 \n", 4242, true},
		{"2147483647", 2147483647, true},
	}
	for _, tc := range tests {
		got, ok := ParseSudoGID(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("ParseSudoGID(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestIsOwnedByEffectiveOrSudoUser(t *testing.T) {
	euid := uint32(os.Geteuid())
	if !IsOwnedByEffectiveOrSudoUser(euid) {
		t.Fatalf("IsOwnedByEffectiveOrSudoUser(euid=%d) = false, want true", euid)
	}
	other := euid + 1
	if other == 0 {
		other = 1
	}
	t.Setenv("SUDO_UID", "")
	if IsOwnedByEffectiveOrSudoUser(other) {
		t.Fatalf("IsOwnedByEffectiveOrSudoUser(%d) = true with empty SUDO_UID, want false", other)
	}
	if euid != 0 {
		// Non-root must ignore SUDO_UID.
		t.Setenv("SUDO_UID", "4242")
		if IsOwnedByEffectiveOrSudoUser(4242) {
			t.Fatal("non-root process accepted SUDO_UID=4242, want false")
		}
	} else {
		// Root accepts matching SUDO_UID and refuses non-matching UIDs.
		t.Setenv("SUDO_UID", "4242")
		if !IsOwnedByEffectiveOrSudoUser(4242) {
			t.Fatal("root process refused matching SUDO_UID=4242, want true")
		}
		if IsOwnedByEffectiveOrSudoUser(4243) {
			t.Fatal("root process accepted non-matching uid 4243 under SUDO_UID=4242, want false")
		}
	}
}
