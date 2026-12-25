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

	noticeMySQLUnclearOnce(zap.NewNop(), db, "mysql-mock-1", "param_1", "origin index is incomplete", "UPDATE users SET password=?")
	noticeMySQLSpentReadFallbackOnce(zap.NewNop(), db, "mysql-mock-2", "SELECT * FROM orders WHERE id = ?")
	if len(db.notices) != 2 {
		t.Fatalf("expected 2 notices from MySQL helpers, got %d: %+v", len(db.notices), db.notices)
	}
	got := db.notices[0]
	if got.Protocol != "mysql" || got.Kind != integrations.UncertainKindChangedValue || got.MockName != "mysql-mock-1" {
		t.Fatalf("unexpected MySQL notice: %+v", got)
	}
	if got.Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("expected plain user reason (no internal words), got %q", got.Reason)
	}
	if strings.Contains(got.Reason, "origin index") {
		t.Fatalf("internal reason leaked: %q", got.Reason)
	}
	if db.notices[1].MockName != "mysql-mock-2" || db.notices[1].Kind != integrations.UncertainKindChangedValue {
		t.Fatalf("unexpected spent-read fallback notice: %+v", db.notices[1])
	}

	// Non-date positional values (password, email, OTP) are always omitted.
	clean := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     "unclear_value",
		MockName: "mysql-1",
		Field:    "?",
		Recorded: "hunter2",
		Live:     "hunter3",
		Reason:   "unordered_limit_exceeded",
	})
	if clean.Recorded != "" || clean.Live != "" || strings.Contains(clean.Reason, "unordered_limit") {
		t.Fatalf("MySQL notice leaked raw value or internal reason: %+v", clean)
	}
}
