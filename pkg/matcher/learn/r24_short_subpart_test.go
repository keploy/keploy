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
}
