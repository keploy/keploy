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

	// 1. Generic changed-value serve emits plain reason with next step and ZERO raw values.
	noteGenericDynamicValServe(zap.NewNop(), db, "mock-cql-1", genericDynamicMatchOutcome{
		unclear:      true,
		unclearField: "cassandra_execute",
		bindings:     []genericDynamicBinding{{rec: "hunter2", live: "hunter3"}},
	})
	if len(db.notices) != 1 {
		t.Fatalf("expected 1 notice, got %d", len(db.notices))
	}
	got := db.notices[0]
	if got.Protocol != "generic" || got.MockName != "mock-cql-1" || got.Kind != integrations.UncertainKindChangedValue {
		t.Fatalf("unexpected notice metadata: %+v", got)
	}
	if got.Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("expected plain user reason, got %q", got.Reason)
	}
	if got.Recorded != "" || got.Live != "" || strings.Contains(got.Reason, "hunter") {
		t.Fatalf("raw binding value leaked into generic notice: %+v", got)
	}

	// 2. Marked-field diff caller in Generic emits for partial marking or >=5-word text, with no raw values.
	noteGenericMarkedFieldDiff(db, &models.Mock{
		Name: "mock-gen-marked",
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{
				{Message: []models.OutputBinary{{Data: "Summarize the quarterly revenue report for Q4"}}},
			},
		},
	}, [][]byte{[]byte("Summarize the annual expense report for Q4")}, 5, 5)
	if len(db.notices) != 2 {
		t.Fatalf("expected marked-field notice from noteGenericMarkedFieldDiff, got %+v", db.notices)
	}
	if db.notices[1].Kind != integrations.UncertainKindMarkedFieldDiff ||
		db.notices[1].Reason != integrations.UncertainReasonMarkedLongText ||
		db.notices[1].Recorded != "" || db.notices[1].Live != "" {
		t.Fatalf("unexpected generic marked-field notice: %+v", db.notices[1])
	}
}
