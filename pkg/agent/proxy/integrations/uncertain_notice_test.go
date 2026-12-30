package integrations

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestSanitizeUncertainAnswerNoticeDateOnlyAndNoPIIOrInternalWords(t *testing.T) {
	// Blocker 1: NO recorded or live value is ever printed except a pure
	// calendar date/time on a non-birth-date field. Email, phone, OTP, PIN,
	// person name, secrets, birth-date, and internal placeholders MUST ALL be
	// stripped to "".
	noValueCases := []struct {
		name     string
		field    string
		recorded string
		live     string
	}{
		{"email", "body.email", "user1@example.com", "user2@example.com"},
		{"phone", "body.phone", "+1-555-019-2834", "+1-555-019-9999"},
		{"otp", "body.otp", "483920", "128374"},
		{"pin", "body.pin", "1234", "9876"},
		{"person_name", "body.full_name", "Jane Doe", "John Smith"},
		{"ip_address", "body.client_ip", "203.0.113.42", "203.0.113.99"},
		{"birth_date_dob", "body.dob", "1990-05-14", "1991-06-15"},
		{"birth_date_DoB", "body.DoB", "1980-03-02", "1980-03-01"},
		{"birth_date_doB", "body.doB", "1980-03-02", "1980-03-01"},
		{"birth_date_patientDoB", "body.patientDoB", "1980-03-02", "1980-03-01"},
		{"birth_date_camel_patientDob", "body.patientDob", "1980-03-02", "1980-03-01"},
		{"birth_date_camel_customerDOB", "body.customerDOB", "1985-11-20", "1985-11-19"},
		{"birth_date_camel_userDob", "body.userDob", "1992-07-04", "1992-07-03"},
		{"birth_date_full", "body.user.birth_date", "1988-02-29", "1989-03-01"},
		{"jwt_token", "header.Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.aaaaaaaa.bbbbbbbb", "Bearer eyJhbGciOiJIUzI1NiJ9.cccccccc.dddddddd"},
		{"positional_password", "?", "hunter2", "hunter3"},
		{"internal_placeholder_unclear", "body.prompt", "unclear", "unclear"},
		{"internal_placeholder_presigned", "url.query", "presigned", "presigned"},
		{"internal_placeholder_reordered", "body.items", "reordered", "reordered"},
		{"bogus_month", "query.period", "1234-56", "2026-13"},
		{"bogus_week", "query.week", "2026-W00", "2026-W99"},
	}

	for _, tc := range noValueCases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				MockName: "mock-1",
				Field:    tc.field,
				Recorded: tc.recorded,
				Live:     tc.live,
				Reason:   "unclear dynamic request value",
			})
			if got.Recorded != "" || got.Live != "" {
				t.Fatalf("non-date or birth-date value MUST be omitted, got rec=%q live=%q", got.Recorded, got.Live)
			}
			for _, forbidden := range []string{tc.recorded, tc.live, "unclear", "presigned", "reordered"} {
				if forbidden != "" && (strings.Contains(strings.ToLower(got.Reason), strings.ToLower(forbidden)) ||
					strings.Contains(strings.ToLower(got.Kind), strings.ToLower(forbidden))) {
					t.Fatalf("forbidden token %q leaked into kind=%q reason=%q", forbidden, got.Kind, got.Reason)
				}
			}
		})
	}

	// Pure non-birth calendar dates and timestamps within 400 days ARE preserved.
	nowUTC := time.Now().UTC()
	dPrev := nowUTC.AddDate(0, 0, -1).Format("2006-01-02")
	dNow := nowUTC.Format("2006-01-02")
	mPrev := nowUTC.AddDate(0, -1, 0).Format("2006-01")
	mNow := nowUTC.Format("2006-01")
	yrPrev, wkPrev := nowUTC.AddDate(0, 0, -7).ISOWeek()
	yrNow, wkNow := nowUTC.ISOWeek()
	tsPrev := nowUTC.AddDate(0, 0, -1).Format(time.RFC3339)
	tsNow := nowUTC.Format(time.RFC3339)
	for _, tc := range []struct {
		field string
		rec   string
		live  string
	}{
		{"query.since", dPrev, dNow},
		{"query.month", mPrev, mNow},
		{"query.week", time.Date(yrPrev, 1, 1, 0, 0, 0, 0, time.UTC).Format("2006") + "-W" + string([]byte{byte('0' + wkPrev/10), byte('0' + wkPrev%10)}),
			time.Date(yrNow, 1, 1, 0, 0, 0, 0, time.UTC).Format("2006") + "-W" + string([]byte{byte('0' + wkNow/10), byte('0' + wkNow%10)})},
		{"body.created_at", tsPrev, tsNow},
	} {
		got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     UncertainKindDateChoice,
			Field:    tc.field,
			Recorded: tc.rec,
			Live:     tc.live,
			Reason:   "clock distance matched another recording",
		})
		if got.Recorded != tc.rec || got.Live != tc.live {
			t.Fatalf("pure non-birth date on %q must stay readable, got rec=%q live=%q", tc.field, got.Recorded, got.Live)
		}
		if got.Kind != UncertainKindDateChoice || got.Reason != UncertainReasonDateChoice {
			t.Fatalf("unexpected date kind/reason: kind=%q reason=%q", got.Kind, got.Reason)
		}
	}
}

func TestSanitizeUncertainFieldPathMapKeys(t *testing.T) {
	// INBOX 23:31 (1): map keys carrying emails, phone numbers, or long numbers
	// become "<key>" in the printed field path.
	cases := []struct {
		in        string
		want      string
		forbidden []string
	}{
		{
			in:        "body.recipients.jane.doe@acme.com.ref",
			want:      "body.recipients.<key>.ref",
			forbidden: []string{"jane", "doe", "acme.com", "@"},
		},
		{
			in:        "body.recipients.jane@mail.acme.com.ref",
			want:      "body.recipients.<key>.ref",
			forbidden: []string{"jane", "mail", "acme", "com", "@"},
		},
		{
			in:        `body.recipients["alice.smith@corp.io"].note`,
			want:      "body.recipients[<key>].note",
			forbidden: []string{"alice", "smith", "corp.io", "@"},
		},
		{
			in:        "body.phones.+1-555-019-2834.pin",
			want:      "body.phones.<key>.pin",
			forbidden: []string{"555", "2834"},
		},
		{
			in:        "body.phones.555.019.2834.pin",
			want:      "body.phones.<key>.pin",
			forbidden: []string{"555", "019", "2834"},
		},
		{
			in:        "body.clients.192.168.1.5.ref",
			want:      "body.clients.<key>.ref",
			forbidden: []string{"192", "168"},
		},
		{
			in:        "body.users.Jane Doe.ref",
			want:      "body.users.<key>.ref",
			forbidden: []string{"Jane", "Doe"},
		},
		{
			in:        "body[0].users.Jane Doe",
			want:      "body[0].users.<key>",
			forbidden: []string{"Jane", "Doe"},
		},
		{
			in:        "Jane Doe",
			want:      "<key>",
			forbidden: []string{"Jane", "Doe"},
		},
		{
			in:        "body.accounts.9876543210.status",
			want:      "body.accounts.<key>.status",
			forbidden: []string{"9876543210"},
		},
		{
			in:        "body.orders.550e8400-e29b-41d4-a716-446655440000.total",
			want:      "body.orders.<key>.total",
			forbidden: []string{"550e8400"},
		},
		{
			in:   "body.items[0].ref",
			want: "body.items[0].ref",
		},
	}

	for _, tc := range cases {
		got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     UncertainKindChangedValue,
			Field:    tc.in,
		})
		if got.Field != tc.want {
			t.Fatalf("sanitize field %q = %q, want %q", tc.in, got.Field, tc.want)
		}
		for _, bad := range tc.forbidden {
			if strings.Contains(got.Field, bad) {
				t.Fatalf("sanitized field %q still contains %q", got.Field, bad)
			}
		}
	}

	// MySQL SQL statements keep their query shape intact (including @vars).
	for _, sqlField := range []string{
		"SELECT name FROM users",
		"SELECT u.id, u.name FROM users u WHERE u.id = ?",
		"SET @rank := ?",
	} {
		got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "mysql",
			Kind:     UncertainKindChangedValue,
			Field:    sqlField,
		})
		if got.Field != sqlField {
			t.Fatalf("mysql SQL field %q mutated to %q", sqlField, got.Field)
		}
	}
}

func TestNoInternalReasonOrWordReachesUser(t *testing.T) {
	allowedReasons := map[string]bool{
		UncertainReasonDateChoice:        true,
		UncertainReasonMarkedLongText:    true,
		UncertainReasonUncomparedPayload: true,
		UncertainReasonChangingValue:     true,
	}
	allowedKinds := map[string]bool{
		UncertainKindDateChoice:        true,
		UncertainKindMarkedFieldDiff:   true,
		UncertainKindUncomparedPayload: true,
		UncertainKindChangedValue:      true,
	}

	internalInputs := []struct {
		kind   string
		reason string
	}{
		{"unclear_value", "unclear dynamic request value"},
		{"unclear_value", "origin index is incomplete"},
		{"unclear_value", "unordered_limit_exceeded"},
		{"unclear_value", "whole_masked_binary"},
		{"unclear_value", "presigned"},
		{"unclear_value", "reordered"},
		{"unclear_value", "KEPLOY_PROVEN strict fallback"},
		{"date_ambiguity", "clock distance matched another recording"},
		{"marked_field_diff", "served recording with differing noise-marked text (5 or more words)"},
		{"marked_field_diff", "served recording with differing noise-marked field (marked on part of recordings)"},
		{"uncompared_payload", "binary body differs, not compared"},
	}

	for _, in := range internalInputs {
		got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     in.kind,
			Field:    "body.ref",
			Recorded: "unclear",
			Live:     "presigned",
			Reason:   in.reason,
		})
		if !allowedKinds[got.Kind] {
			t.Fatalf("non-canonical kind %q from (%q,%q)", got.Kind, in.kind, in.reason)
		}
		if !allowedReasons[got.Reason] {
			t.Fatalf("non-canonical reason %q from (%q,%q)", got.Reason, in.kind, in.reason)
		}
		if !strings.Contains(got.Reason, "Check this field;") {
			t.Fatalf("reason %q missing user next-step guidance", got.Reason)
		}
		low := strings.ToLower(got.Kind + " " + got.Reason + " " + got.Recorded + " " + got.Live)
		for _, banned := range []string{"unclear", "presigned", "reordered", "origin index", "unordered_limit", "whole_masked", "proven"} {
			if strings.Contains(low, banned) {
				t.Fatalf("banned internal term %q leaked into %+v", banned, got)
			}
		}
	}
}

func TestMarkedFieldDiffNoticePartialVsAllAndLongText(t *testing.T) {
	// 1. Marked on ALL recordings of its kind (49/49) with a short ID/UUID/timestamp -> QUIET!
	for _, pair := range [][2]string{
		{"550e8400-e29b-41d4-a716-446655440000", "660e8400-e29b-41d4-a716-446655440001"},
		{"2026-12-24T10:00:00Z", "2026-12-25T10:00:00Z"},
		{"Thu, 25 Dec 2026 14:00:00 GMT", "Fri, 26 Dec 2026 14:00:00 GMT"},
		{"req-101", "req-202"},
	} {
		if emit, reason := ShouldEmitMarkedFieldDiffNotice(49, 49, pair[0], pair[1]); emit {
			t.Fatalf("all-marked short value %q -> %q must stay quiet, got reason=%q", pair[0], pair[1], reason)
		}
	}

	// 2. Short marked value stays quiet even when counts differ (partial-marking
	// notices are deferred; user-marked fields emit only for >=5-word text).
	if emit, reason := ShouldEmitMarkedFieldDiffNotice(49, 80, "user-101", "user-201"); emit {
		t.Fatalf("short marked value must stay quiet, got emit=%v reason=%q", emit, reason)
	}

	// 3. Marked on ALL recordings (80/80) BUT >=5 words (LLM prompt) -> NOTICE, field name ONLY!
	recDB := &captureMarkedNoticeDB{}
	if !RecordMarkedFieldDiffNotice(recDB, "http", "m-prompt", "body.prompt",
		"Summarize the quarterly revenue report for Q4",
		"Summarize the annual expense report for Q4",
		80, 80) {
		t.Fatalf("all-marked >=5-word text must emit notice")
	}
	if len(recDB.notices) != 1 {
		t.Fatalf("expected 1 notice, got %+v", recDB.notices)
	}
	got := recDB.notices[0]
	if got.Kind != UncertainKindMarkedFieldDiff || got.Reason != UncertainReasonMarkedLongText ||
		got.Field != "body.prompt" || got.Recorded != "" || got.Live != "" {
		t.Fatalf("marked-field notice must carry field name only (no raw prompt text): %+v", got)
	}

	// 4. All-marked short ID stays quiet via RecordMarkedFieldDiffNotice.
	recDB2 := &captureMarkedNoticeDB{}
	if RecordMarkedFieldDiffNotice(recDB2, "http", "m-all", "body.req_id", "id-1", "id-2", 50, 50) {
		t.Fatalf("RecordMarkedFieldDiffNotice must stay quiet when marked on all recordings for short ID")
	}
	if len(recDB2.notices) != 0 {
		t.Fatalf("expected 0 recorded notices for quiet case, got %+v", recDB2.notices)
	}
}

type captureMarkedNoticeDB struct {
	MockMemDb
	notices []models.UncertainAnswerNotice
}

func (c *captureMarkedNoticeDB) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	c.notices = append(c.notices, n)
}

func TestSanitizeUncertainDate400DayWindowAndNonEnglishBirthFields(t *testing.T) {
	recent := time.Now().UTC().Format("2006-01-02")
	recentPrev := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")

	// Non-English and dotted/digit-suffixed birth-date fields MUST drop even recent dates.
	for _, field := range []string{
		"body.geburtstag",
		"body.geburtsdatum",
		"body.d.o.b",
		"body.dob1",
		"body.fecha_nacimiento",
		"body.date_naissance",
	} {
		got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     UncertainKindChangedValue,
			Field:    field,
			Recorded: recentPrev,
			Live:     recent,
		})
		if got.Recorded != "" || got.Live != "" {
			t.Fatalf("birth-date field %q leaked values rec=%q live=%q", field, got.Recorded, got.Live)
		}
	}

	// Neutral field (e.g. property list) with an old/birth date >400 days away drops values,
	// including extreme dates >292 years ago (Go zero time / 1700-01-01) without duration overflow.
	for _, pair := range [][2]string{
		{"1990-05-12", "1985-03-02"},
		{"0001-01-01", "1700-01-01"},
		{"0001-01-01T00:00:00Z", "1699-12-31T23:59:59Z"},
	} {
		oldNeutral := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     UncertainKindChangedValue,
			Field:    "body.properties[0].value",
			Recorded: pair[0],
			Live:     pair[1],
		})
		if oldNeutral.Recorded != "" || oldNeutral.Live != "" {
			t.Fatalf("historical/extreme date %v on neutral field must be dropped (>400d): rec=%q live=%q", pair, oldNeutral.Recorded, oldNeutral.Live)
		}
		if oldNeutral.Field != "body.properties[0].value" {
			t.Fatalf("field name must stay intact: got %q", oldNeutral.Field)
		}
	}

	// Historical recording date within 400 days of the recording's own refTime stays readable,
	// while a birth date (>400 days from both recording and replay clock) is dropped.
	recClock := time.Date(2022, 5, 10, 12, 0, 0, 0, time.UTC)
	nearRec := SanitizeUncertainAnswerNoticeAt(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     UncertainKindChangedValue,
		Field:    "query.from",
		Recorded: "2022-05-01",
		Live:     "1990-05-12",
	}, []time.Time{recClock})
	if nearRec.Recorded != "2022-05-01" || nearRec.Live != "" {
		t.Fatalf("expected recorded within 400d of refTime kept and 1990 date dropped, got rec=%q live=%q", nearRec.Recorded, nearRec.Live)
	}

	// Recent non-birth date within 400 days of replay clock stays readable.
	nearNow := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     UncertainKindChangedValue,
		Field:    "query.from",
		Recorded: recentPrev,
		Live:     recent,
	})
	if nearNow.Recorded != recentPrev || nearNow.Live != recent {
		t.Fatalf("recent non-birth date must stay readable, got rec=%q live=%q", nearNow.Recorded, nearNow.Live)
	}
}

func TestOnlyExplicitDateChoiceUsesMatchedAnotherRecordingSentence(t *testing.T) {
	// Non-clock-distance date reasons (e.g. unrecognized date/time on a single
	// recording) MUST map to changed_value, never "matched another recording".
	for _, tc := range []struct {
		kind   string
		reason string
	}{
		{"unclear_value", "unrecognized date or time value"},
		{"date_ambiguity", "unrecognized date or time value"},
		{"date_fallback", "date or time differed"},
		{"", "clock distance matched another recording"},
	} {
		got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     tc.kind,
			Field:    "query.from",
			Reason:   tc.reason,
		})
		if got.Kind != UncertainKindChangedValue || got.Reason != UncertainReasonChangingValue {
			t.Fatalf("(%q,%q) must map to changed_value/ChangingValue, got kind=%q reason=%q", tc.kind, tc.reason, got.Kind, got.Reason)
		}
	}

	// Explicit UncertainKindDateChoice (from clock-distance override) keeps DateChoice.
	dc := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     UncertainKindDateChoice,
		Field:    "query.from",
		Reason:   "clock distance matched another recording",
	})
	if dc.Kind != UncertainKindDateChoice || dc.Reason != UncertainReasonDateChoice {
		t.Fatalf("explicit DateChoice must keep DateChoice sentence, got kind=%q reason=%q", dc.Kind, dc.Reason)
	}
}
