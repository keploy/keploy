package replay

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
)

type ownMappingHooks struct {
	prHooks
	setup   []models.MockState
	pending []models.MockState
	drained bool
}

func (h *ownMappingHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	if suffix, ok := strings.CutPrefix(tc.Name, "test-"); ok {
		h.pending = []models.MockState{{Name: "mock-own-" + suffix, Kind: models.HTTP}}
	}
	return h.prHooks.SimulateRequest(ctx, tc, testSetID)
}

func (h *ownMappingHooks) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	if !h.drained {
		h.drained = true
		return h.setup, nil
	}
	out := h.pending
	h.pending = nil
	return out, nil
}

// TestRunTestSetLeavesARecordedJSONMappingAlone: a replay leaves a recorded
// test set's mappings.json as it was (in either storage format) and never
// creates a sibling mappings.yaml beside it.
func TestRunTestSetLeavesARecordedJSONMappingAlone(t *testing.T) {
	session := []models.MockState{{Name: "mock-session", Kind: models.HTTP, Lifetime: models.LifetimeSession}}
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format)+" replay", func(t *testing.T) {
			h := newPartialRunHarness(t, 4, 0)
			h.replayer.hookImpl = &ownMappingHooks{setup: session}
			dir := h.replayer.config.Path

			recorded := make(map[string][]models.MockEntry, 4)
			for i := 1; i <= 4; i++ {
				recorded[fmt.Sprintf("test-%d", i)] = []models.MockEntry{{Name: fmt.Sprintf("mock-own-%d", i), Kind: string(models.HTTP)}}
			}
			if err := mapdb.NewWithFormat(zap.NewNop(), dir, "mappings", yaml.FormatJSON).
				UpsertBatch(context.Background(), "test-set-0", recorded); err != nil {
				t.Fatalf("recording the mappings: %v", err)
			}
			jsonFile := filepath.Join(dir, "test-set-0", "mappings.json")
			if _, err := os.Stat(jsonFile); err != nil {
				t.Fatalf("precondition: no mappings.json was recorded: %v", err)
			}

			h.replayer.mappingDB = mapdb.NewWithFormat(zap.NewNop(), dir, "mappings", format)
			if status := h.run(t); status != models.TestSetStatusPassed {
				t.Fatalf("precondition: want a passing run, got %q", status)
			}

			if _, err := os.Stat(filepath.Join(dir, "test-set-0", "mappings.yaml")); !os.IsNotExist(err) {
				t.Fatalf("the run wrote a mappings.yaml beside the recorded mappings.json (stat err: %v)", err)
			}
			reader := mapdb.NewWithFormat(zap.NewNop(), dir, "mappings", yaml.FormatJSON)
			after, _, err := reader.Get(context.Background(), "test-set-0")
			if err != nil {
				t.Fatalf("reading mappings.json after the run: %v", err)
			}
			if !reflect.DeepEqual(after, recorded) {
				raw, _ := os.ReadFile(jsonFile)
				t.Fatalf("a default %s replay replaced the recorded test entries of mappings.json\nrecorded: %v\nafter the run:\n%s", format, recorded, raw)
			}
			startup, err := reader.GetStartup(context.Background(), "test-set-0")
			if err != nil || len(startup) != 0 {
				t.Fatalf("want replay to leave mappings.json startup section untouched, got %+v (err %v)", startup, err)
			}
		})
	}
}
