package record

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type memWorkerMappingDB struct {
	worker []models.MockEntry
}

func (m *memWorkerMappingDB) Insert(_ context.Context, _ *models.Mapping) error {
	return nil
}
func (m *memWorkerMappingDB) Upsert(_ context.Context, _, _ string, _ []models.MockEntry) error {
	return nil
}
func (m *memWorkerMappingDB) UpsertBatch(_ context.Context, _ string, _ map[string][]models.MockEntry) error {
	return nil
}
func (m *memWorkerMappingDB) UpsertWorker(_ context.Context, _ string, _ []models.MockEntry) error {
	return nil
}
func (m *memWorkerMappingDB) Exists(_ context.Context, _ string) (bool, error) { return true, nil }
func (m *memWorkerMappingDB) AddToWorker(_ context.Context, _ string, entries []models.MockEntry) ([]string, error) {
	var added []string
	for _, e := range entries {
		m.worker = append(m.worker, e)
		added = append(added, e.Name)
	}
	return added, nil
}

func TestNewWorkerMarksDisabledUnderProvenSwitch(t *testing.T) {
	db := &memWorkerMappingDB{}
	if got := newWorkerMarks([]models.WorkerMockRule{{
		ID:    "ptw-reconcile-poll",
		Kind:  "Mongo",
		Match: map[string]string{"db": "api-server", "command": "findAndModify", "collection": "ptw_endpoints"},
	}}, db, zap.NewNop()); got != nil {
		t.Fatal("expected nil workerMarks in proven mode")
	}
}
