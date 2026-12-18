package mapdb

import (
	"context"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

func TestInsertPreservesPropagatedHeaderStamp(t *testing.T) {
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			db := NewWithFormat(zap.NewNop(), t.TempDir(), "", format)
			ctx := context.Background()

			stamp := &models.PropagatedHeaderStamp{
				Status:                models.PropagatedHeaderStampStatusStamped,
				StampedAt:             "2026-11-30T14:00:00Z",
				MarkedMocks:           5,
				UniversalAgentHeaders: []string{"elastic-apm-traceparent", "x-sampled"},
			}
			err := db.Insert(ctx, &models.Mapping{
				TestSetID:             "set-0",
				TestCases:             []models.MappedTestCase{{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-1"}}}},
				PropagatedHeaderStamp: stamp,
			})
			if err != nil {
				t.Fatalf("first Insert: %v", err)
			}

			// A subsequent Insert without a stamp (e.g. updating test or worker
			// entries) must preserve the persisted PropagatedHeaderStamp
			// including UniversalAgentHeaders.
			err = db.Insert(ctx, &models.Mapping{
				TestSetID: "set-0",
				TestCases: []models.MappedTestCase{{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2"}}}},
				Worker:    []models.MockEntry{{Name: "worker-1"}},
			})
			if err != nil {
				t.Fatalf("second Insert: %v", err)
			}

			got, err := db.GetMapping(ctx, "set-0")
			if err != nil {
				t.Fatalf("GetMapping: %v", err)
			}
			if got == nil || !reflect.DeepEqual(got.PropagatedHeaderStamp, stamp) {
				t.Fatalf("PropagatedHeaderStamp = %+v, want %+v", got.PropagatedHeaderStamp, stamp)
			}
		})
	}
}
