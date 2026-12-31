package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestMayServe_Gap1185_MultiRecordBatchCountsPerWrite verifies that when one
// open-test batch recording carries two distinct writes for customer A
// ([A (req_id 1), A (req_id 2)]) beside a second recording for customer B
// ([B (req_id 3)]) and an earlier-test recording of A, ensureOpenOwnShapes
// counts per write rather than collapsing duplicate ClearIDEntry values per
// mock:
//   - unrecorded customer C is REFUSED on both recordings (never steals B),
//   - recorded A is allowed on batch-aa and refused on batch-b,
//   - recorded B is allowed on batch-b and refused on batch-aa,
//   - without an earlier test (single-test ownsess-), C stays allowed.
func TestMayServe_Gap1185_MultiRecordBatchCountsPerWrite(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	forms := []struct {
		name  string
		custA string
		custB string
		custC string
	}{
		{"num5", "cust-24567", "cust-99102", "cust-66666"},
		{"date_num", "cust-20261230-00014", "cust-20261230-00017", "cust-20261230-00019"},
		{"prefix_uuid", "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d", "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e", "cust-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"},
	}

	for i, form := range forms {
		form := form
		setGen := uint64(11850 + i)
		t.Run(form.name, func(t *testing.T) {
			prevA := makeMayServeMock("rb-t0-prev", base.Add(1*time.Minute), nil, map[string]string{"batch": "prev"}, nil)
			batchAA := makeMayServeMock("rb-t1-aa", openStart.Add(1*time.Second), nil, map[string]string{"batch": "aa"}, nil)
			batchB := makeMayServeMock("rb-t1-b", openStart.Add(2*time.Second), nil, map[string]string{"batch": "b"}, nil)

			extractBatch := func(m *models.Mock) []ClearIDEntry {
				if m == nil {
					return nil
				}
				switch m.Spec.Metadata["batch"] {
				case "prev":
					return []ClearIDEntry{
						{Field: "body.customer", Value: form.custA},
						{Field: "body.req_id", Value: "11111111-2222-4333-8444-555555555550"},
					}
				case "aa":
					return []ClearIDEntry{
						{Field: "body.customer", Value: form.custA},
						{Field: "body.req_id", Value: "11111111-2222-4333-8444-555555555551"},
						{Field: "body.customer", Value: form.custA},
						{Field: "body.req_id", Value: "11111111-2222-4333-8444-555555555552"},
					}
				case "b":
					return []ClearIDEntry{
						{Field: "body.customer", Value: form.custB},
						{Field: "body.req_id", Value: "11111111-2222-4333-8444-555555555553"},
					}
				default:
					return nil
				}
			}

			db := newMayServeTestStore(setGen, []*models.Mock{prevA, batchAA, batchB}, []*models.Mock{batchAA, batchB}, openStart, openEnd, nil)
			cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractBatch}

			liveC := []ClearIDEntry{
				{Field: "body.customer", Value: form.custC},
				{Field: "body.req_id", Value: "99999999-2222-4333-8444-555555555559"},
			}
			if MayServe(cfg, batchB, liveC) {
				t.Fatalf("%s: unrecorded C (%s) MUST be refused on rb-t1-b", form.name, form.custC)
			}
			if MayServe(cfg, batchAA, liveC) {
				t.Fatalf("%s: unrecorded C (%s) MUST be refused on rb-t1-aa", form.name, form.custC)
			}

			liveA := []ClearIDEntry{
				{Field: "body.customer", Value: form.custA},
				{Field: "body.req_id", Value: "88888888-2222-4333-8444-555555555558"},
			}
			if !MayServe(cfg, batchAA, liveA) {
				t.Fatalf("%s: recorded A (%s) MUST be allowed on rb-t1-aa", form.name, form.custA)
			}
			if MayServe(cfg, batchB, liveA) {
				t.Fatalf("%s: recorded A (%s) MUST be refused on rb-t1-b", form.name, form.custA)
			}

			liveB := []ClearIDEntry{
				{Field: "body.customer", Value: form.custB},
				{Field: "body.req_id", Value: "77777777-2222-4333-8444-555555555557"},
			}
			if !MayServe(cfg, batchB, liveB) {
				t.Fatalf("%s: recorded B (%s) MUST be allowed on rb-t1-b", form.name, form.custB)
			}
			if MayServe(cfg, batchAA, liveB) {
				t.Fatalf("%s: recorded B (%s) MUST be refused on rb-t1-aa", form.name, form.custB)
			}

			// Single-test control (no earlier test -> Step 2(c) false): stays allowed.
			dbSingle := newMayServeTestStore(setGen+100, []*models.Mock{batchAA, batchB}, []*models.Mock{batchAA, batchB}, openStart, openEnd, nil)
			cfgSingle := MayServeConfig{DB: dbSingle, Kind: models.HTTP, Extract: extractBatch}
			if !MayServe(cfgSingle, batchB, liveC) {
				t.Fatalf("%s: single-test batch without earlier test (ownsess-) MUST stay allowed", form.name)
			}
		})
	}
}
