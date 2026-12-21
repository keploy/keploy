package docker

import (
	"testing"

	"go.uber.org/zap"
)

func TestCurrentDockerContext(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
	}{
		{"active context listed first", "colima\ttrue\ndefault\tfalse\n", "colima"},
		{"active context not listed first", "default\tfalse\ndesktop-linux\tfalse\ncolima\ttrue\n", "colima"},
		{"default context active", "default\ttrue\ncolima\tfalse\n", "default"},
		{"windows line endings", "default\tfalse\r\ncolima\ttrue\r\n", "colima"},
		{"no active context", "default\tfalse\ncolima\tfalse\n", ""},
		{"empty output", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := currentDockerContext([]byte(tt.out)); got != tt.want {
				t.Errorf("currentDockerContext(%q) = %q, want %q", tt.out, got, tt.want)
			}
		})
	}
}

func TestIsColimaContext(t *testing.T) {
	tests := map[string]bool{
		"colima":        true,
		"colima-dev":    true,
		"default":       false,
		"desktop-linux": false,
		"my-colima":     false,
		"colimaprofile": false,
		"":              false,
	}
	for name, want := range tests {
		if got := isColimaContext(name); got != want {
			t.Errorf("isColimaContext(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestAliasDockerContext(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    string
		wantErr bool
	}{
		{name: "current context", out: "default\tfalse\ncolima\ttrue\n", want: "colima"},
		{name: "listed but none current", out: "default\tfalse\ncolima\tfalse\n", want: ""},
		{name: "nothing listed", out: "", wantErr: true},
		{name: "only whitespace", out: "\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := aliasDockerContext(zap.NewNop(), []byte(tt.out))
			if (err != nil) != tt.wantErr {
				t.Fatalf("aliasDockerContext(%q) error = %v, wantErr %v", tt.out, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("aliasDockerContext(%q) = %q, want %q", tt.out, got, tt.want)
			}
		})
	}
}
