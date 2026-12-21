package mapdb

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

// Each move's Reason is written on the entry it moves or places as given: a
// move without one leaves the entry none.
func TestMoveToWorkerWritesEachMovesReason(t *testing.T) {
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(format.FileExtension(), func(t *testing.T) {
			db := NewWithFormat(zap.NewNop(), t.TempDir(), "mappings", format)
			m := goldenMapping()
			m.Worker[0].Reason = "mock-2 (SQS ReceiveMessage) was recorded before the first test. Undo: delete this line."
			m.Worker[1].Reason = "routed at record"
			if err := db.Insert(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			moved := "mock-6 (Mongo insert keploy.events) moved from post-url-1 to background. Undo: move this entry back under `tests[post-url-1].mock_entries`, without its `reason`."
			if _, err := db.MoveToWorker(context.Background(), "test-set-0", []models.MockEntry{
				{Name: "mock-6", Reason: moved}, // a test's entry moves, with its line
				{Name: "mock-2", Place: ""},     // a worker entry is placed, with no line
			}); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetMapping(context.Background(), "test-set-0")
			if err != nil {
				t.Fatal(err)
			}
			reasons := map[string]string{}
			for _, e := range got.Worker {
				reasons[e.Name] = e.Reason
			}
			if reasons["mock-6"] != moved {
				t.Errorf("mock-6's reason is %q; want the move's", reasons["mock-6"])
			}
			if reasons["mock-2"] != "" {
				t.Errorf("mock-2's reason is %q; a move without one leaves none", reasons["mock-2"])
			}
			if reasons["mock-5"] != "routed at record" {
				t.Errorf("mock-5, moved by nothing, has the reason %q; want its own", reasons["mock-5"])
			}
		})
	}
}
