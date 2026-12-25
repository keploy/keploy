package http

import (
	"net/url"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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

	// 1. Non-date values (email, OTP, keepword) record field name only — never raw values.
	recordHTTPUncertainAnswer(db, "mock-email", dynamicMatchCandidate{
		fields:        []string{"body.email"},
		recVals:       []string{"user1@example.com"},
		liveVals:      []string{"user2@example.com"},
		anyUnclear:    true,
		unclearField:  "body.email",
		unclearReason: "unclear dynamic request value",
	}, "", "")

	// 2. Clock-distance pure date choice keeps pure non-birth date values.
	recordHTTPUncertainAnswer(db, "mock-date", dynamicMatchCandidate{
		fields:   []string{"query.date"},
		recVals:  []string{"2026-12-24"},
		liveVals: []string{"2026-12-25"},
	}, integrations.UncertainKindDateChoice, "clock distance matched another recording")

	// 3. Birth-date field NEVER prints date values.
	recordHTTPUncertainAnswer(db, "mock-dob", dynamicMatchCandidate{
		fields:   []string{"body.dob"},
		recVals:  []string{"1990-05-14"},
		liveVals: []string{"1991-06-15"},
	}, integrations.UncertainKindDateChoice, "clock distance matched another recording")

	// 4. Missing places wired: binary body, masked URL path, noise-detect marked field.
	h := &HTTP{}
	u, _ := url.Parse("https://api.example.com/upload")
	h.emitBinaryBodyNoticeOnce(db, &req{method: "PUT", url: u}, &models.Mock{Name: "mock-bin"})
	h.emitMaskedPathNoticeOnce(db, &req{method: "GET", url: u}, &models.Mock{Name: "mock-masked"})
	h.emitNoiseDetectNoticeOnce(db, &req{method: "POST", url: u}, &models.Mock{Name: "mock-nd"}, map[string][]string{"body.prompt": {}})

	if len(db.recorded) != 6 {
		t.Fatalf("len(recorded) = %d, want 6: %+v", len(db.recorded), db.recorded)
	}
	if db.recorded[0].Kind != integrations.UncertainKindChangedValue ||
		db.recorded[0].Field != "body.email" ||
		db.recorded[0].Recorded != "" || db.recorded[0].Live != "" ||
		db.recorded[0].Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("email notice must omit raw values and use plain reason: %+v", db.recorded[0])
	}
	if db.recorded[1].Kind != integrations.UncertainKindDateChoice ||
		db.recorded[1].Field != "query.date" ||
		db.recorded[1].Recorded != "2026-12-24" || db.recorded[1].Live != "2026-12-25" ||
		db.recorded[1].Reason != integrations.UncertainReasonDateChoice {
		t.Fatalf("unexpected date_choice notice: %+v", db.recorded[1])
	}
	if db.recorded[2].Recorded != "" || db.recorded[2].Live != "" {
		t.Fatalf("birth-date field must omit date values: %+v", db.recorded[2])
	}
	if db.recorded[3].Kind != integrations.UncertainKindUncomparedPayload || db.recorded[3].Field != "body" {
		t.Fatalf("binary body notice mismatch: %+v", db.recorded[3])
	}
	if db.recorded[4].Kind != integrations.UncertainKindUncomparedPayload || db.recorded[4].Field != "url" {
		t.Fatalf("masked path notice mismatch: %+v", db.recorded[4])
	}
	if db.recorded[5].Kind != integrations.UncertainKindMarkedFieldDiff || db.recorded[5].Field != "body.prompt" {
		t.Fatalf("noise-detect marked field notice mismatch: %+v", db.recorded[5])
	}
}
