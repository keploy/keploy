package generic

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type captureGenericUncertainDB struct {
	integrations.MockMemDb
	notices []models.UncertainAnswerNotice
}

func (c *captureGenericUncertainDB) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	c.notices = append(c.notices, n)
}

func TestUncertainAnswerGenericServeRedactsPositionalAndBinaryFields(t *testing.T) {
	db := &captureGenericUncertainDB{}

	// 1. Generic unclear serve with cassandra_execute / amqp_body / binary_body
	//    must emit a human-readable reason and NEVER attach unrelated bindings[0].
	noteGenericDynamicValServe(zap.NewNop(), db, "mock-cql-1", genericDynamicMatchOutcome{
		unclear:      true,
		unclearField: "cassandra_execute",
		bindings:     []genericDynamicBinding{{rec: "hunter2", live: "hunter3"}},
	})
	if len(db.notices) != 1 {
		t.Fatalf("expected 1 notice, got %d", len(db.notices))
	}
	got := db.notices[0]
	if got.Protocol != "generic" || got.MockName != "mock-cql-1" {
		t.Fatalf("unexpected notice metadata: %+v", got)
	}
	if got.Reason != "unclear changing request value" {
		t.Fatalf("expected human-readable reason, got %q", got.Reason)
	}
	if strings.Contains(got.Recorded, "hunter") || strings.Contains(got.Live, "hunter") {
		t.Fatalf("raw binding value leaked into generic notice: %+v", got)
	}

	// 2. Direct sanitization of Generic whole-frame / masked field names MUST redact raw secrets.
	for _, field := range []string{"cassandra_execute", "amqp_body", "binary_body", "masked_binary", "masked_piece", "cmd.args[1]", "payload"} {
		clean := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "generic",
			Kind:     "unclear_value",
			MockName: "mock-gen-2",
			Field:    field,
			Recorded: "hunter2",
			Live:     "hunter3",
			Reason:   "unclear changing request value",
		})
		if clean.Recorded != "(redacted)" || clean.Live != "(redacted)" {
			t.Fatalf("generic field %q must redact raw values to (redacted), got rec=%q live=%q", field, clean.Recorded, clean.Live)
		}
	}
}
