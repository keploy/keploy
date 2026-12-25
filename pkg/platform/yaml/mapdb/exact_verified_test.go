package mapdb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestExactVerified_InsertEntryOverAndListEditors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := New(zap.NewNop(), dir, "mappings")

	e1 := []models.MockEntry{{Name: "mock-1", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.010Z"}}
	e2 := []models.MockEntry{{Name: "mock-2", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.020Z"}}
	d1 := models.ExactVerifiedDigest(e1)
	d2 := models.ExactVerifiedDigest(e2)

	// Initial Insert writes marks on both test-1 and test-2.
	if err := db.Insert(ctx, &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		Source:    models.MappingSourceKeployTest,
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: e1, ExactVerified: d1},
			{ID: "test-2", Mocks: e2, ExactVerified: d2},
		},
	}); err != nil {
		t.Fatalf("initial Insert: %v", err)
	}

	got, err := db.GetMapping(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetMapping: %v", err)
	}
	byID := func(m *models.Mapping) map[string]models.MappedTestCase {
		res := make(map[string]models.MappedTestCase, len(m.TestCases))
		for _, tc := range m.TestCases {
			res[tc.ID] = tc
		}
		return res
	}
	if m := byID(got); m["test-1"].ExactVerified != d1 || m["test-2"].ExactVerified != d2 {
		t.Fatalf("after initial Insert: got t1=%q t2=%q, want %q %q", m["test-1"].ExactVerified, m["test-2"].ExactVerified, d1, d2)
	}

	// Rewriting test-1 with ExactVerified="" MUST clear test-1's mark while
	// leaving untouched test-2's mark intact.
	e1New := []models.MockEntry{{Name: "mock-1b", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.015Z"}}
	if err := db.Insert(ctx, &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		Source:    models.MappingSourceKeployTest,
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: e1New, ExactVerified: ""},
		},
	}); err != nil {
		t.Fatalf("unmarked rewrite Insert: %v", err)
	}
	got, err = db.GetMapping(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetMapping after rewrite: %v", err)
	}
	if m := byID(got); m["test-1"].ExactVerified != "" || m["test-2"].ExactVerified != d2 {
		t.Fatalf("after unmarked rewrite of test-1: got t1=%q t2=%q, want \"\" and %q", m["test-1"].ExactVerified, m["test-2"].ExactVerified, d2)
	}

	// UpsertBatch clears ExactVerified on modified test-2.
	if err := db.UpsertBatch(ctx, "test-set-0", map[string][]models.MockEntry{
		"test-2": {{Name: "mock-2b", Kind: "Http", ReqTimestampMock: "2026-12-25T10:00:00.025Z"}},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	got, err = db.GetMapping(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetMapping after UpsertBatch: %v", err)
	}
	if m := byID(got); m["test-2"].ExactVerified != "" {
		t.Fatalf("UpsertBatch failed to clear test-2 ExactVerified: got %q", m["test-2"].ExactVerified)
	}

	// Restore mark on test-1, then verify UpsertCases clears it.
	d1New := models.ExactVerifiedDigest(e1New)
	if err := db.Insert(ctx, &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		Source:    models.MappingSourceKeployTest,
		TestCases: []models.MappedTestCase{{ID: "test-1", Mocks: e1New, ExactVerified: d1New}},
	}); err != nil {
		t.Fatalf("restore Insert: %v", err)
	}
	if err := db.UpsertCases(ctx, "test-set-0", map[string]models.MappedTestCase{
		"test-1": {ID: "test-1", Cases: []string{"case-a"}},
	}, nil, nil); err != nil {
		t.Fatalf("UpsertCases: %v", err)
	}
	got, err = db.GetMapping(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetMapping after UpsertCases: %v", err)
	}
	if m := byID(got); m["test-1"].ExactVerified != "" {
		t.Fatalf("UpsertCases failed to clear test-1 ExactVerified: got %q", m["test-1"].ExactVerified)
	}

	// Restore mark on test-1, then verify MoveToWorker (placeWorker) clears it.
	if err := db.Insert(ctx, &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		Source:    models.MappingSourceKeployTest,
		TestCases: []models.MappedTestCase{{ID: "test-1", Mocks: e1New, ExactVerified: d1New}},
	}); err != nil {
		t.Fatalf("restore before MoveToWorker: %v", err)
	}
	moved, err := db.MoveToWorker(ctx, "test-set-0", []models.MockEntry{{Name: "mock-1b", Place: "test-1"}})
	if err != nil || len(moved) != 1 {
		t.Fatalf("MoveToWorker: moved=%v err=%v", moved, err)
	}
	got, err = db.GetMapping(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetMapping after MoveToWorker: %v", err)
	}
	if m := byID(got); m["test-1"].ExactVerified != "" {
		t.Fatalf("MoveToWorker failed to clear test-1 ExactVerified: got %q", m["test-1"].ExactVerified)
	}

	// Simulate an older keploy rewriting mock_entries while preserving an
	// unknown exact_verified key verbatim: the digest no longer matches.
	rawPath := filepath.Join(dir, "test-set-0", "mappings.yaml")
	staleDoc := map[string]any{
		"version":     string(models.V1Beta1),
		"kind":        models.MappingKind,
		"test_set_id": "test-set-0",
		"source":      models.MappingSourceKeployTest,
		"tests": []map[string]any{
			{
				"id":             "test-1",
				"exact_verified": d1,
				"mock_entries": []map[string]any{
					{"name": "mock-replaced", "kind": "Http", "reqTimestampMock": "2026-12-25T10:00:00.099Z"},
				},
			},
		},
	}
	rawBytes, err := yaml.Marshal(staleDoc)
	if err != nil {
		t.Fatalf("yaml.Marshal staleDoc: %v", err)
	}
	if err := os.WriteFile(rawPath, rawBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err = db.GetMapping(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetMapping stale: %v", err)
	}
	tc1 := byID(got)["test-1"]
	if tc1.ExactVerified == models.ExactVerifiedDigest(tc1.Mocks) {
		t.Fatalf("stale exact_verified %q unexpectedly matched rewritten mocks %+v", tc1.ExactVerified, tc1.Mocks)
	}
}
