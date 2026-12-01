package mapdb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// SetTimezone persists models.Mapping.Timezone in YAML and JSON (with or
// without the proven switch), and section-specific rewrites (UpsertBatch,
// UpsertCases, UpsertBoots, UpsertWorker, MarkRecordedWith) as well as Insert
// callers that do not read a zone (incoming Timezone == "") preserve it.
// Explicit updates and clears go through SetTimezone (or Insert with an
// explicit non-empty Timezone).
func TestSetTimezoneSurvivesRewritesAndStartupOnlyInsert(t *testing.T) {
	for _, sw := range []string{"1", ""} {
		for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
			t.Run("switch="+sw+"/"+format.FileExtension(), func(t *testing.T) {
				t.Setenv(provenswitch.Env, sw)
				ctx := context.Background()
				db := NewWithFormat(zap.NewNop(), t.TempDir(), "mappings", format)
				if err := db.Insert(ctx, goldenMapping()); err != nil {
					t.Fatal(err)
				}
				if err := db.SetTimezone(ctx, "test-set-0", "Asia/Kolkata"); err != nil {
					t.Fatal(err)
				}
				if err := db.UpsertBatch(ctx, "test-set-0", map[string][]models.MockEntry{
					"post-url-1": {{Name: "mock-8", Kind: "Http"}},
				}); err != nil {
					t.Fatal(err)
				}
				if err := db.UpsertCases(ctx, "test-set-0", map[string]models.MappedTestCase{
					"post-url-1": {Dir: "pkg/a"},
				}, nil, nil); err != nil {
					t.Fatal(err)
				}
				if err := db.UpsertBoots(ctx, "test-set-0", []models.BootSpec{{Key: "app", Mocks: []models.MockEntry{}}}); err != nil {
					t.Fatal(err)
				}
				if err := db.UpsertWorker(ctx, "test-set-0", []models.MockEntry{{Name: "mock-w", Kind: "Http"}}); err != nil {
					t.Fatal(err)
				}
				if err := db.MarkRecordedWith(ctx, "test-set-0", "feature-x"); err != nil {
					t.Fatal(err)
				}
				// Startup-only Insert (replay.backfillStartupSection / StoreMappings
				// shape, incoming Timezone == "") keeps the existing recorded zone.
				if err := db.Insert(ctx, &models.Mapping{
					TestSetID: "test-set-0",
					Startup:   []models.MockEntry{{Name: "boot", Kind: "Http"}},
				}); err != nil {
					t.Fatal(err)
				}
				got, err := db.GetMapping(ctx, "test-set-0")
				if err != nil {
					t.Fatal(err)
				}
				if got.Timezone != "Asia/Kolkata" {
					t.Fatalf("timezone after startup-only Insert = %q; want Asia/Kolkata", got.Timezone)
				}
				// Insert with an explicit Timezone updates it.
				if err := db.Insert(ctx, &models.Mapping{
					TestSetID: "test-set-0",
					Timezone:  "UTC",
					TestCases: []models.MappedTestCase{{ID: "post-url-2", Mocks: []models.MockEntry{{Name: "mock-9", Kind: "Http"}}}},
				}); err != nil {
					t.Fatal(err)
				}
				got, err = db.GetMapping(ctx, "test-set-0")
				if err != nil {
					t.Fatal(err)
				}
				if got.Timezone != "UTC" {
					t.Fatalf("timezone after explicit Insert = %q; want UTC", got.Timezone)
				}
				// Explicit SetTimezone(ctx, id, "") clears it.
				if err := db.SetTimezone(ctx, "test-set-0", ""); err != nil {
					t.Fatal(err)
				}
				got, err = db.GetMapping(ctx, "test-set-0")
				if err != nil {
					t.Fatal(err)
				}
				if got.Timezone != "" {
					t.Fatalf("timezone after SetTimezone('') = %q; want empty", got.Timezone)
				}
			})
		}
	}
}

// Regression test matching replay.backfillStartupSection's shape (S1):
// a startup-only Insert with empty Timezone keeps an existing recorded zone,
// while an explicit SetTimezone(ctx, id, "") clears it.
func TestStartupOnlyInsertKeepsZoneAndSetTimezoneClears(t *testing.T) {
	ctx := context.Background()
	db := New(zap.NewNop(), t.TempDir(), "")
	tc := []models.MappedTestCase{{ID: "a", Mocks: []models.MockEntry{{Name: "m", Kind: "Http"}}}}
	if err := db.Insert(ctx, &models.Mapping{TestSetID: "s", Timezone: "Asia/Kolkata", TestCases: tc}); err != nil {
		t.Fatal(err)
	}
	if err := db.Insert(ctx, &models.Mapping{TestSetID: "s", Startup: []models.MockEntry{{Name: "boot", Kind: "Http"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetMapping(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "Asia/Kolkata" {
		t.Fatalf("startup-only Insert wiped recorded timezone: got %q, want Asia/Kolkata", got.Timezone)
	}
	if err := db.SetTimezone(ctx, "s", ""); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetMapping(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "" {
		t.Fatalf("SetTimezone('') failed to clear timezone: got %q, want empty", got.Timezone)
	}
}

// SetTimezone preserves hand-edited comments, is a no-op (leaves mtime
// untouched) when the file already carries the same timezone, removes the key
// when given "", works with the default file name, and refuses a missing set.
func TestSetTimezoneKeepsHandEditsNoOpAndRefusesMissingSet(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := NewWithFormat(zap.NewNop(), dir, "mappings", yaml.FormatYAML)
	if err := db.Insert(ctx, goldenMapping()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test-set-0", "mappings.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy/empty timezone omits the key completely.
	if strings.Contains(string(data), "timezone:") {
		t.Fatalf("empty timezone should be omitted:\n%s", data)
	}
	const note = "# hand-edited note"
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "test_set_id:", note+"\ntest_set_id:", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.SetTimezone(ctx, "test-set-0", "UTC"); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), note) {
		t.Errorf("SetTimezone dropped the hand-edited comment:\n%s", data)
	}
	if !strings.Contains(string(data), "timezone: UTC") {
		t.Errorf("SetTimezone wrote no timezone: UTC line:\n%s", data)
	}

	// No-op when unchanged: file mtime stays intact.
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := db.SetTimezone(ctx, "test-set-0", "UTC"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || !fi.ModTime().Equal(old) {
		t.Errorf("SetTimezone of unchanged timezone rewrote file: %v, %v", fi.ModTime(), err)
	}

	// Default file name (empty MapFileName).
	if err := New(zap.NewNop(), dir, "").SetTimezone(ctx, "test-set-0", "America/New_York"); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetMapping(ctx, "test-set-0"); err != nil || got.Timezone != "America/New_York" {
		t.Fatalf("SetTimezone with default file name: got %q, %v", got.Timezone, err)
	}

	// Empty timezone clears the key.
	if err := db.SetTimezone(ctx, "test-set-0", ""); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "timezone:") {
		t.Errorf("empty SetTimezone left timezone key:\n%s", data)
	}

	// Missing set is refused without creating a directory.
	if err := db.SetTimezone(ctx, "test-set-9", "UTC"); err == nil || !strings.Contains(err.Error(), "the set has no mappings file") {
		t.Errorf("SetTimezone on missing set = %v; want refusal", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "test-set-9")); err == nil {
		t.Error("SetTimezone created a directory for a missing set")
	}
}
