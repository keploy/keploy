package log

import (
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestContentEnabledDefaultsFalse(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"no", false},
		{"off", false},
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{"yes", true},
		{"on", true},
		{" 1 ", true},
	} {
		t.Run("val="+tc.val, func(t *testing.T) {
			t.Setenv(ContentEnv, tc.val)
			if got := ContentEnabled(); got != tc.want {
				t.Fatalf("ContentEnabled() with %q = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func TestContentFieldsRedactByDefault(t *testing.T) {
	const secretPayload = `{"email":"alice@example.com","ssn":"123-45-6789"}`

	t.Run("default_redacted", func(t *testing.T) {
		t.Setenv(ContentEnv, "")
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		logger.Info("outgoing", ContentField("body", secretPayload), ContentBytesField("raw", []byte(secretPayload)))

		entries := logs.All()
		if len(entries) != 1 {
			t.Fatalf("entries = %d, want 1", len(entries))
		}
		ctx := entries[0].ContextMap()
		for _, k := range []string{"body", "raw"} {
			got, _ := ctx[k].(string)
			if strings.Contains(got, "alice@example.com") || strings.Contains(got, "123-45-6789") {
				t.Fatalf("field %q leaked raw payload when %s is unset: %q", k, ContentEnv, got)
			}
			if !strings.Contains(got, "redacted") || !strings.Contains(got, ContentEnv) {
				t.Fatalf("field %q = %q, want redacted summary naming %s", k, got, ContentEnv)
			}
		}
	})

	t.Run("enabled_includes_content", func(t *testing.T) {
		t.Setenv(ContentEnv, "1")
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		logger.Info("outgoing", ContentField("body", secretPayload), ContentBytesField("raw", []byte(secretPayload)))

		ctx := logs.All()[0].ContextMap()
		if got, _ := ctx["body"].(string); got != secretPayload {
			t.Fatalf("body = %q, want %q", got, secretPayload)
		}
		if got, ok := ctx["raw"].(string); !ok || got != secretPayload {
			t.Fatalf("raw = %#v, want %q", ctx["raw"], secretPayload)
		}
	})

	t.Run("empty_stays_empty", func(t *testing.T) {
		t.Setenv(ContentEnv, "")
		if got := RedactContent(""); got != "" {
			t.Fatalf("RedactContent(\"\") = %q, want empty", got)
		}
	})
}
