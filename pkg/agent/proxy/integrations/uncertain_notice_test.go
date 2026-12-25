package integrations

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
)

func TestUncertainAnswerSanitizeSecretsAndTruncation(t *testing.T) {
	longJWT := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." +
		strings.Repeat("a", 180) + "." + strings.Repeat("b", 180)
	longBearer := "Bearer " + longJWT
	longPEM := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("MIIEOWIBAAKCAQEA", 30) + "\n-----END RSA PRIVATE KEY-----"
	awsKey := "AKIAIOSFODNN7EXAMPLE"
	secretPast256 := strings.Repeat("safe-prefix-", 30) + " " + longJWT

	cases := []struct {
		name     string
		in       models.UncertainAnswerNotice
		wantRec  string
		wantLive string
	}{
		{
			name: "authorization bearer header over 256 bytes",
			in: models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				Field:    "header.Authorization",
				Recorded: longBearer,
				Live:     longBearer,
				Reason:   "unclear header value",
			},
			wantRec:  mismatch.ValueRedacted,
			wantLive: mismatch.ValueRedacted,
		},
		{
			name: "api_key query param",
			in: models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				Field:    "query.api_key",
				Recorded: "rec-short-val",
				Live:     "live-short-val",
				Reason:   "unclear query param",
			},
			wantRec:  mismatch.ValueRedacted,
			wantLive: mismatch.ValueRedacted,
		},
		{
			name: "password body field",
			in: models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				Field:    "body.user.password",
				Recorded: "hunter2",
				Live:     "hunter3",
				Reason:   "unclear body field",
			},
			wantRec:  mismatch.ValueRedacted,
			wantLive: mismatch.ValueRedacted,
		},
		{
			name: "aws key in non-sensitive field",
			in: models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				Field:    "body.reference",
				Recorded: awsKey,
				Live:     "AKIAZZZZZZZZZZZZZZZZ",
				Reason:   "unclear value",
			},
			wantRec:  mismatch.ValueRedacted,
			wantLive: mismatch.ValueRedacted,
		},
		{
			name: "jwt over 256 bytes in non-sensitive field",
			in: models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				Field:    "body.payload",
				Recorded: longJWT,
				Live:     secretPast256,
				Reason:   "unclear value",
			},
			wantRec:  mismatch.ValueRedacted,
			wantLive: mismatch.ValueRedacted,
		},
		{
			name: "pem private key over 256 bytes in non-sensitive field",
			in: models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     "unclear_value",
				Field:    "body.blob",
				Recorded: longPEM,
				Live:     longPEM,
				Reason:   "unclear value",
			},
			wantRec:  mismatch.ValueRedacted,
			wantLive: mismatch.ValueRedacted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeUncertainAnswerNotice(tc.in)
			if got.Recorded != tc.wantRec {
				t.Fatalf("Recorded = %q, want %q", got.Recorded, tc.wantRec)
			}
			if got.Live != tc.wantLive {
				t.Fatalf("Live = %q, want %q", got.Live, tc.wantLive)
			}
			if strings.Contains(got.Recorded, "eyJ") || strings.Contains(got.Live, "eyJ") ||
				strings.Contains(got.Recorded, "AKIA") || strings.Contains(got.Live, "AKIA") ||
				strings.Contains(got.Recorded, "PRIVATE KEY") || strings.Contains(got.Live, "PRIVATE KEY") ||
				strings.Contains(got.Recorded, "hunter") || strings.Contains(got.Live, "hunter") {
				t.Fatalf("secret material leaked in sanitized notice: %+v", got)
			}
		})
	}

	// Non-sensitive long value is truncated safely to <= 256 bytes without corruption.
	longBenign := strings.Repeat("mailordernew-", 40)
	got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     "unclear_value",
		MockName: "mock-1",
		Field:    "body.keepword",
		Recorded: "keepword-recorded\nline2",
		Live:     longBenign,
		Reason:   "unclear dynamic request value",
	})
	if got.Recorded != "keepword-recorded line2" {
		t.Fatalf("Recorded = %q, want single-line normalized value", got.Recorded)
	}
	if len(got.Live) > maxUncertainNoticeValueLen {
		t.Fatalf("len(Live) = %d, want <= %d", len(got.Live), maxUncertainNoticeValueLen)
	}
	if !strings.HasSuffix(got.Live, "...") {
		t.Fatalf("truncated Live = %q, want ... suffix", got.Live)
	}
}

func TestUncertainAnswerPositionalPasswordsAndRedactedPlaces(t *testing.T) {
	// Blocker 5 red tests: positional MySQL parameters ("UPDATE users SET password=?")
	// and Generic Redis commands ("AUTH hunter2") have no sensitive key name and
	// plain passwords match no secret-value regex; they MUST still redact to "(redacted)".
	positionalCases := []struct {
		name     string
		protocol string
		field    string
		recorded string
		live     string
	}{
		{"mysql_question_mark", "mysql", "?", "hunter2", "hunter3"},
		{"mysql_arg_bracket", "mysql", "arg[0]", "hunter2", "hunter3"},
		{"mysql_param_1", "mysql", "param_1", "hunter2", "hunter3"},
		{"pg_dollar_1", "postgres", "$1", "hunter2", "hunter3"},
		{"generic_redis_auth_arg", "generic", "cmd.args[1]", "hunter2", "hunter3"},
		{"generic_payload", "generic", "payload", "AUTH hunter2", "AUTH hunter3"},
		{"empty_field", "generic", "", "hunter2", "hunter3"},
	}
	for _, tc := range positionalCases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
				Protocol: tc.protocol,
				Kind:     "unclear_value",
				MockName: "mock-pos-1",
				Field:    tc.field,
				Recorded: tc.recorded,
				Live:     tc.live,
				Reason:   "unclear dynamic value",
			})
			if got.Recorded != mismatch.ValueRedacted || got.Live != mismatch.ValueRedacted {
				t.Fatalf("positional password MUST redact to %q: got rec=%q live=%q", mismatch.ValueRedacted, got.Recorded, got.Live)
			}
			if strings.Contains(got.Recorded, "hunter") || strings.Contains(got.Live, "hunter") {
				t.Fatalf("raw positional password leaked: %+v", got)
			}
		})
	}

	// Positional field carrying an unambiguous typed date IS preserved (non-secret),
	// whereas bogus digit strings ("1234-56", "2026-W99") MUST still redact.
	dateGot := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     "date_choice",
		Field:    "param_1",
		Recorded: "2026-12-24",
		Live:     "2026-12-25",
		Reason:   "date choice",
	})
	if dateGot.Recorded != "2026-12-24" || dateGot.Live != "2026-12-25" {
		t.Fatalf("verified date on positional param must stay readable: got %+v", dateGot)
	}
	for _, bogus := range []string{"1234-56", "2026-00", "2026-13", "2026-W00", "2026-W99"} {
		bogusGot := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
			Protocol: "mysql",
			Kind:     "unclear_value",
			Field:    "param_1",
			Recorded: bogus,
			Live:     bogus,
			Reason:   "unclear changing request value",
		})
		if bogusGot.Recorded != mismatch.ValueRedacted || bogusGot.Live != mismatch.ValueRedacted {
			t.Fatalf("bogus date-like string %q on positional param must redact, got %+v", bogus, bogusGot)
		}
	}

	// Extra recording redactor (e.g. mock.Noise / HTTP redactedPlaces) redacts
	// even on a real non-sensitive field name.
	noiseRedactor := mismatch.ValueRedactor(func(v string) bool {
		return strings.HasPrefix(v, "corp-")
	})
	redactedByPlace := SanitizeUncertainAnswerNoticeWithRedactors(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     "unclear_value",
		Field:    "query.note",
		Recorded: "corp-12345",
		Live:     "corp-67890",
		Reason:   "unclear value",
	}, noiseRedactor)
	if redactedByPlace.Recorded != mismatch.ValueRedacted || redactedByPlace.Live != mismatch.ValueRedacted {
		t.Fatalf("recording redactor must redact matching values: got %+v", redactedByPlace)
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

	// 2. Marked on only PART of the marked recordings of its kind (49/80) -> NOTICE!
	if emit, reason := ShouldEmitMarkedFieldDiffNotice(49, 80, "user-101", "user-201"); !emit || reason != MarkedFieldDiffReasonPartial {
		t.Fatalf("partial-marked field must emit partial notice: emit=%v reason=%q", emit, reason)
	}

	// 3. Marked on ALL recordings (80/80) BUT >=5 words (LLM prompt) -> NOTICE!
	if emit, reason := ShouldEmitMarkedFieldDiffNotice(80, 80, "Summarize the quarterly revenue report for Q4", "Summarize the annual expense report for Q4"); !emit || reason != MarkedFieldDiffReasonLongText {
		t.Fatalf("all-marked >=5-word text must emit long-text notice: emit=%v reason=%q", emit, reason)
	}

	// 4. Secret field name still redacts values when emitting a marked-field notice.
	got := SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     UncertainKindMarkedFieldDiff,
		MockName: "m-1",
		Field:    "body.api_token",
		Recorded: "tok-old-secret",
		Live:     "tok-new-secret",
		Reason:   MarkedFieldDiffReasonPartial,
	})
	if got.Recorded != mismatch.ValueRedacted || got.Live != mismatch.ValueRedacted {
		t.Fatalf("secret-named marked field must still redact values: %+v", got)
	}

	// 5. Direct RecordMarkedFieldDiffNotice end-to-end check (partial -> emits, all-marked short -> quiet).
	recDB := &captureMarkedNoticeDB{}
	if RecordMarkedFieldDiffNotice(recDB, "http", "m-all", "body.req_id", "id-1", "id-2", 50, 50) {
		t.Fatalf("RecordMarkedFieldDiffNotice must stay quiet when marked on all recordings for short ID")
	}
	if len(recDB.notices) != 0 {
		t.Fatalf("expected 0 recorded notices for quiet case, got %+v", recDB.notices)
	}
	if !RecordMarkedFieldDiffNotice(recDB, "http", "m-part", "body.user", "user-101", "user-201", 49, 80) {
		t.Fatalf("RecordMarkedFieldDiffNotice must emit when marked on only part of recordings")
	}
	if len(recDB.notices) != 1 || recDB.notices[0].Kind != UncertainKindMarkedFieldDiff ||
		recDB.notices[0].Reason != MarkedFieldDiffReasonPartial || recDB.notices[0].Field != "body.user" {
		t.Fatalf("unexpected recorded marked-field notice: %+v", recDB.notices)
	}
}

type captureMarkedNoticeDB struct {
	MockMemDb
	notices []models.UncertainAnswerNotice
}

func (c *captureMarkedNoticeDB) RecordUncertainAnswer(n models.UncertainAnswerNotice) {
	c.notices = append(c.notices, n)
}
