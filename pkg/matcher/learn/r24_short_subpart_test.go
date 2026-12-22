package learn

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestR24_ShortSubPartDoesNotFalsePositiveOnMultiWordDrift verifies that 1-char
// and 2-char sub-parts of multi-word-changed values (e.g. random inet / cidr /
// interval / numeric / float values in pgtype-tour-postgres and Postgres
// Fuzzer) do not cause false-positive refusals against test headers
// (User-Agent), startup server_version, or unserved SQL rows, while whole
// 1-2 char values and single-word counter drifts still fail closed.
func TestR24_ShortSubPartDoesNotFalsePositiveOnMultiWordDrift(t *testing.T) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	run := func(rec, live string, earlier []Earlier, raw []Raw) Learned {
		t.Helper()
		const path = "bind.$1"
		got := ClassifyFollowing(
			clockedDrifts(),
			[]string{path},
			Shape{Leaves: map[string]Leaf{path: {Path: path, Noise: path, Type: String, Value: live}}},
			Shape{Leaves: map[string]Leaf{path: {Path: path, Noise: path, Type: String, Value: rec}}},
			base.Add(20*time.Millisecond),
			earlier,
			raw,
			nil,
			nil,
			nil,
		)
		if len(got) != 1 {
			t.Fatalf("got %d learned items (%+v), want 1", len(got), got)
		}
		return got[0]
	}

	t.Run("1-char sub-word in test User-Agent header is not a dataflow refusal", func(t *testing.T) {
		given := GivenRequest(&models.TestRequest{
			Test: "post-measurements-3",
			Parts: []models.TestRequestPart{
				{Name: "header.User-Agent", Recorded: "curl/8.5.1", Sent: "curl/8.5.1"},
			},
		})
		// Both recorded and live contain "1" at shifted positions (so the copy
		// rule cannot set "1" aside), matching the verbatim pgtype-tour-postgres
		// interval refusal.
		got := run("1.123.5", "9.456.1", []Earlier{given}, nil)
		if got.Kind != KindNoise {
			t.Fatalf("1-char sub-word against User-Agent: got %s (%q), want KindNoise", got.Kind, got.Why)
		}
	})

	t.Run("2-char sub-part in startup server_version is not a dataflow refusal", func(t *testing.T) {
		startupMock := &models.Mock{
			Name: "mock-4",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeSession,
					Session: &models.PostgresV3SessionSpec{
						ProtocolVersion:  "3.0",
						ServerVersion:    "16.4 (Debian 16.4-1.pgdg120+1)",
						ParameterStatus:  map[string]string{"server_version": "16.4 (Debian 16.4-1.pgdg120+1)"},
						BackendProcessID: 16,
						BackendSecretKey: 12345,
					},
				},
			},
		}
		raw := RawOf(startupMock, true).ServedAs(1).ServedAsRecorded()
		got := run("10.0.16.7", "10.1.99.8", nil, []Raw{raw})
		if got.Kind != KindNoise {
			t.Fatalf("2-char sub-part against startup server_version: got %s (%q), want KindNoise", got.Kind, got.Why)
		}
	})

	t.Run("2-char sub-part in unserved SQL row is not a false variable", func(t *testing.T) {
		rowMock := &models.Mock{
			Name: "mock-1190",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT a, b FROM fuzzer",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: "other"}, {Value: "42"}},
							},
						},
					},
				},
			},
		}
		raw := RawOf(rowMock, false)
		got := run("42.19", "87.63", nil, []Raw{raw})
		if got.Kind != KindNoise {
			t.Fatalf("2-char sub-part against unserved SQL row: got %s (%q), want KindNoise", got.Kind, got.Why)
		}
	})

	t.Run("whole 2-char value in startup still refuses fail-closed", func(t *testing.T) {
		startupMock := &models.Mock{
			Name: "mock-4",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeSession,
					Session: &models.PostgresV3SessionSpec{
						ProtocolVersion:  "3.0",
						ServerVersion:    "16.4 (Debian 16.4-1.pgdg120+1)",
						ParameterStatus:  map[string]string{"server_version": "16.4 (Debian 16.4-1.pgdg120+1)"},
						BackendProcessID: 16,
						BackendSecretKey: 12345,
					},
				},
			},
		}
		raw := RawOf(startupMock, true).ServedAs(1).ServedAsRecorded()
		got := run("16", "23", nil, []Raw{raw})
		if got.Kind != KindUnaccounted {
			t.Fatalf("whole 2-char value matching startup: got %s (%q), want KindUnaccounted", got.Kind, got.Why)
		}
	})

	t.Run("single-word counter drift in startup still refuses fail-closed", func(t *testing.T) {
		startupMock := &models.Mock{
			Name: "mock-4",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeSession,
					Session: &models.PostgresV3SessionSpec{
						ProtocolVersion:  "3.0",
						ServerVersion:    "16.4 (Debian 16.4-1.pgdg120+1)",
						ParameterStatus:  map[string]string{"server_version": "16.4 (Debian 16.4-1.pgdg120+1)"},
						BackendProcessID: 16,
						BackendSecretKey: 12345,
					},
				},
			},
		}
		raw := RawOf(startupMock, true).ServedAs(1).ServedAsRecorded()
		got := run("k-16", "k-23", nil, []Raw{raw})
		if got.Kind != KindUnaccounted {
			t.Fatalf("single-word counter drift matching startup: got %s (%q), want KindUnaccounted", got.Kind, got.Why)
		}
	})

	t.Run("multi-word Celery JSON with embedded timestamp does not false-positive on 2-char sub-word in earlier test", func(t *testing.T) {
		// Models doccano-postgres mock-55 bind.$4: a large Celery JSON payload
		// carrying multiple random UUID/task tokens AND an embedded timestamp,
		// where a 2-char sub-word ("7f") appears at shifted positions in both
		// runs (so follows.excusedGiven cannot excuse it) and collides by
		// chance with another test's served recording (givenWhyWith).
		recPayload := `{"body":"W1tdfSwge30sIHsiY2FsbGJhY2tzIjogbnVsbH1d","content-encoding":"utf-8","content-type":"application/json","headers":{"lang":"py","task":"data_import.celery_tasks.import_dataset","id":"a1b2c3d4-7f-4a11-9b22-112233445566","root_id":"e5f6a7b8-1234-4b22-8c33-665544332211","origin":"gen42@worker","stamped":"2026-12-22T10:00:00Z"},"properties":{"correlation_id":"a1b2c3d4-7f-4a11-9b22-112233445566","reply_to":"c9d8e7f6-5678-4c33-9d44-aabbccddeeff","delivery_tag":"99887766-1111-4d44-8e55-ffeeddccbbaa"}}`
		livePayload := `{"body":"W1tdfSwge30sIHsiY2FsbGJhY2tzIjogbnVsbH1d","content-encoding":"utf-8","content-type":"application/json","headers":{"lang":"py","task":"data_import.celery_tasks.import_dataset","id":"9988aabb-9c-4e55-8a66-778899001122","root_id":"ccddeeff-5678-4f66-9b77-221100998877","origin":"gen42@worker","stamped":"2026-12-22T10:05:17Z"},"properties":{"correlation_id":"9988aabb-9c-4e55-8a66-778899001122","reply_to":"11223344-7f-4a77-8c88-001122334455","delivery_tag":"55443322-3333-4b88-9d99-667788990011"}}`
		otherTestMock := &models.Mock{
			Name: "mock-1",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(-10 * time.Second),
				ResTimestampMock: base.Add(-9 * time.Second),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT token FROM auth_session",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: "prefix-7f-suffix"}},
							},
						},
					},
				},
			},
		}
		elsewhere := RawOf(otherTestMock, true).ServedAs(1).ServedAsRecorded().OfAnotherTest()
		got := run(recPayload, livePayload, nil, []Raw{elsewhere})
		if got.Kind != KindNoise {
			t.Fatalf("multi-word Celery JSON with embedded timestamp: got %s (%q), want KindNoise", got.Kind, got.Why)
		}
	})

	t.Run("whole-value timestamp still never suppressed by chanceShortSubPart", func(t *testing.T) {
		other := &models.Mock{
			Name: "mock-1",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(-10 * time.Second),
				ResTimestampMock: base.Add(-9 * time.Second),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT ts FROM schedule",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: "2026-12-22T10:00:00Z"}},
							},
						},
					},
				},
			},
		}
		elsewhere := RawOf(other, true).ServedAs(1).ServedAsRecorded().OfAnotherTest()
		got := run("2026-12-22T10:00:00Z", "2026-12-22T10:05:17Z", nil, []Raw{elsewhere})
		if got.Kind == KindNoise {
			t.Fatalf("whole-value timestamp must never be suppressed to KindNoise: got %s (%q)", got.Kind, got.Why)
		}
	})
}
