package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
)

type recordingUncertainMockDb struct {
	integrations.MockMemDb
	recorded []models.UncertainAnswerNotice
}

func (r *recordingUncertainMockDb) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	r.recorded = append(r.recorded, n)
}

func TestUncertainAnswerHTTPHelperRecording(t *testing.T) {
	db := &recordingUncertainMockDb{}

	// keepword / mailordernew-style unclear serve
	recordHTTPUncertainAnswer(db, "mock-keepword", dynamicMatchCandidate{
		fields:        []string{"body.keepword"},
		recVals:       []string{"mailorderold"},
		liveVals:      []string{"mailordernew"},
		anyUnclear:    true,
		unclearField:  "body.keepword",
		unclearReason: "unclear dynamic request value",
	}, "", "")

	// clock-distance date choice
	recordHTTPUncertainAnswer(db, "mock-date", dynamicMatchCandidate{
		fields:   []string{"query.date"},
		recVals:  []string{"2026-12-24"},
		liveVals: []string{"2026-12-25"},
	}, "date_choice", "clock distance matched another recording instead of an equal date or time from an earlier day")

	// sensitive field gets redacted before storage
	recordHTTPUncertainAnswer(db, "mock-auth", dynamicMatchCandidate{
		fields:        []string{"header.Authorization"},
		recVals:       []string{"Bearer eyJhbGciOiJIUzI1NiJ9.aaaaaaaa.bbbbbbbb"},
		liveVals:      []string{"Bearer eyJhbGciOiJIUzI1NiJ9.cccccccc.dddddddd"},
		anyUnclear:    true,
		unclearField:  "header.Authorization",
		unclearReason: "unclear header value",
	}, "", "")

	if len(db.recorded) != 3 {
		t.Fatalf("len(recorded) = %d, want 3", len(db.recorded))
	}
	if db.recorded[0].Kind != "unclear_value" ||
		db.recorded[0].Field != "body.keepword" ||
		db.recorded[0].Recorded != "mailorderold" ||
		db.recorded[0].Live != "mailordernew" {
		t.Fatalf("unexpected unclear notice: %+v", db.recorded[0])
	}
	if db.recorded[1].Kind != "date_choice" ||
		db.recorded[1].Field != "query.date" ||
		db.recorded[1].Recorded != "2026-12-24" ||
		db.recorded[1].Live != "2026-12-25" {
		t.Fatalf("unexpected date_choice notice: %+v", db.recorded[1])
	}
	if db.recorded[2].Recorded != mismatch.ValueRedacted || db.recorded[2].Live != mismatch.ValueRedacted {
		t.Fatalf("expected redacted auth values, got %+v", db.recorded[2])
	}
}
