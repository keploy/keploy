package replayer

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type captureMySQLUncertainDB struct {
	integrations.MockMemDb
	notices []models.UncertainAnswerNotice
}

func (c *captureMySQLUncertainDB) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	c.notices = append(c.notices, n)
}

func TestUncertainAnswerMySQLServeAndPositionalPasswordRedaction(t *testing.T) {
	db := &captureMySQLUncertainDB{}

	noticeMySQLUnclearOnce(zap.NewNop(), db, "mysql-mock-1", "param_1", "", "UPDATE users SET password=?")
	if len(db.notices) != 1 {
		t.Fatalf("expected 1 notice from noticeMySQLUnclearOnce, got %d", len(db.notices))
	}
	got := db.notices[0]
	if got.Protocol != "mysql" || got.Kind != "unclear_value" || got.MockName != "mysql-mock-1" {
		t.Fatalf("unexpected MySQL notice: %+v", got)
	}
	if got.Reason != "unclear changing request value" {
		t.Fatalf("expected human-readable reason, got %q", got.Reason)
	}

	// Positional MySQL password ("UPDATE users SET password=?" -> "hunter2") MUST redact.
	clean := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     "unclear_value",
		MockName: "mysql-1",
		Field:    "?",
		Recorded: "hunter2",
		Live:     "hunter3",
		Reason:   "unclear changing request value",
	})
	if clean.Recorded != "(redacted)" || clean.Live != "(redacted)" ||
		strings.Contains(clean.Recorded, "hunter") || strings.Contains(clean.Live, "hunter") {
		t.Fatalf("positional MySQL password leaked: %+v", clean)
	}
}
