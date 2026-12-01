package replay

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/templates"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// With no check result to name the place's capture, a template failure's
// logged next step still asks the developer before the expected value is
// edited (keploy/enterprise#3685): it never edits it on the agent's own
// reading. Mutation: put the fallback's old text back.
func TestLogTemplateFailuresFallbackAsksBeforeEditing(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	r := &Replayer{logger: zap.New(core)}
	r.logTemplateFailures("test-2", "set-0", []templates.Failure{{Where: "response body.id", Placeholder: "{{string .id}}", Why: "differs"}}, nil, false)
	if logs.Len() != 1 {
		t.Fatalf("logged %d lines, want 1", logs.Len())
	}
	next, _ := logs.All()[0].ContextMap()["next_step"].(string)
	const want = "ask the developer whether the change is intended, and only on their yes edit the expected value"
	if !strings.Contains(next, want) {
		t.Fatalf("next_step = %q, want it to contain %q", next, want)
	}
}
