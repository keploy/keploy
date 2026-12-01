package mapdb

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestMappingCoverageRoundTripAndPreservation(t *testing.T) {
	ctx := context.Background()

	// Complete (empty) coverage omits the field on YAML and JSON wire formats.
	complete := &models.Mapping{
		Version:   "api.keploy.io/v1beta1",
		Kind:      models.MappingKind,
		TestSetID: "set-complete",
		TestCases: []models.MappedTestCase{{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-1"}}}},
	}
	if complete.IsPartial() {
		t.Fatal("complete mapping must not report IsPartial")
	}
	if rawYAML, err := yaml.Marshal(complete); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(rawYAML), "coverage") {
		t.Fatalf("empty Coverage must be omitted from YAML, got:\n%s", rawYAML)
	}
	if rawJSON, err := json.Marshal(complete); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(rawJSON), "coverage") {
		t.Fatalf("empty Coverage must be omitted from JSON, got: %s", rawJSON)
	}

	// Partial coverage round-trips through YAML, JSON, and mapdb Insert / UpsertBatch.
	partial := &models.Mapping{
		Version:   "api.keploy.io/v1beta1",
		Kind:      models.MappingKind,
		TestSetID: "set-partial",
		Coverage:  models.MappingCoveragePartial,
		TestCases: []models.MappedTestCase{{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2"}}}},
	}
	if !partial.IsPartial() {
		t.Fatal("partial mapping must report IsPartial")
	}
	var fromJSON models.Mapping
	if raw, err := json.Marshal(partial); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(raw, &fromJSON); err != nil {
		t.Fatal(err)
	} else if !fromJSON.IsPartial() || fromJSON.Coverage != models.MappingCoveragePartial {
		t.Fatalf("JSON round-trip lost Coverage: got %q", fromJSON.Coverage)
	}

	root := t.TempDir()
	db := New(zap.NewNop(), root, "")
	if err := db.Insert(ctx, partial); err != nil {
		t.Fatalf("Insert partial mapping: %v", err)
	}
	diskBytes, err := os.ReadFile(filepath.Join(root, "set-partial", "mappings.yaml"))
	if err != nil {
		t.Fatalf("read mappings.yaml: %v", err)
	}
	if !strings.Contains(string(diskBytes), "coverage: partial") {
		t.Fatalf("mappings.yaml missing coverage: partial:\n%s", diskBytes)
	}

	readBack := func(step string) {
		t.Helper()
		got, err := db.GetMapping(ctx, "set-partial")
		if err != nil {
			t.Fatalf("%s: GetMapping: %v", step, err)
		}
		if got == nil || !got.IsPartial() {
			t.Fatalf("%s: got Coverage=%q, want %q", step, got.Coverage, models.MappingCoveragePartial)
		}
	}
	readBack("after Insert")

	// Startup-only Insert (e.g. backfillStartupMapping) must keep coverage: partial.
	if err := db.Insert(ctx, &models.Mapping{
		TestSetID: "set-partial",
		Startup:   []models.MockEntry{{Name: "mock-boot", Kind: string(models.HTTP)}},
	}); err != nil {
		t.Fatalf("startup backfill Insert: %v", err)
	}
	readBack("after startup-only Insert")

	// UpsertBatch mutating test cases in place must also keep coverage: partial.
	if err := db.UpsertBatch(ctx, "set-partial", map[string][]models.MockEntry{
		"test-3": {{Name: "mock-3", Kind: string(models.HTTP)}},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	readBack("after UpsertBatch")
}
