package mockdb

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestPruneKeeps_GenericConfigLifetime(t *testing.T) {
	startupCutoff := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	pruneBefore := startupCutoff.Add(time.Hour)
	ordinary := startupCutoff.Add(time.Minute)
	windows := models.NewWindowSchedule([]models.TestWindow{
		{Start: startupCutoff.Add(-time.Minute), End: ordinary.Add(time.Millisecond)},
		{Start: pruneBefore, End: pruneBefore.Add(time.Minute)},
	})
	for _, tc := range []struct {
		name      string
		kind      models.Kind
		lifetime  string
		timestamp time.Time
		consumed  bool
		want      bool
	}{
		{"unused per-test", models.GENERIC, models.MetadataLifetimePerTest, ordinary, false, false},
		{"consumed per-test", models.GENERIC, models.MetadataLifetimePerTest, ordinary, true, true},
		{"startup per-test", models.GENERIC, models.MetadataLifetimePerTest, startupCutoff.Add(-time.Second), false, true},
		{"at startup cutoff", models.GENERIC, models.MetadataLifetimePerTest, startupCutoff, false, false},
		{"recorded after replay start", models.GENERIC, models.MetadataLifetimePerTest, pruneBefore.Add(time.Second), false, true},
		{"at replay start", models.GENERIC, models.MetadataLifetimePerTest, pruneBefore, false, false},
		{"missing request timestamp", models.GENERIC, models.MetadataLifetimePerTest, time.Time{}, false, true},
		{"between tests", models.GENERIC, models.MetadataLifetimePerTest, ordinary.Add(time.Second), false, true},
		{"session", models.GENERIC, models.MetadataLifetimeSession, ordinary, false, true},
		{"legacy config", models.GENERIC, "", ordinary, false, true},
		{"unknown lifetime", models.GENERIC, "unknown", ordinary, false, true},
		{"non-Generic config", models.HTTP, "", ordinary, false, true},
		{"non-Generic config stated per-test", models.HTTP, models.MetadataLifetimePerTest, ordinary, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &models.Mock{
				Name: "mock-0",
				Kind: tc.kind,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					ReqTimestampMock: tc.timestamp,
					ResTimestampMock: tc.timestamp.Add(time.Millisecond),
				},
			}
			if tc.lifetime != "" {
				mock.Spec.Metadata[models.MetadataLifetimeKey] = tc.lifetime
			}
			consumed := map[string]models.MockState{}
			if tc.consumed {
				consumed[mock.Name] = models.MockState{Name: mock.Name}
			}
			if got := pruneKeeps(mock, consumed, pruneBefore, startupCutoff, windows); got != tc.want {
				t.Errorf("pruneKeeps() = %t, want %t", got, tc.want)
			}
		})
	}
}

// OwnerOfSpan treats an absent or inverted end as a point. That is too
// little evidence to delete an exchange that a future replay might need.
func TestPruneKeeps_GenericIncompleteSpan(t *testing.T) {
	start := pruneT0.Add(time.Minute)
	windows := models.NewWindowSchedule([]models.TestWindow{{Start: pruneT0, End: start.Add(time.Minute)}})
	for _, end := range []time.Time{{}, start.Add(-time.Millisecond)} {
		mock := genericNoiseMock("mock-0")
		mock.Spec.Metadata = map[string]string{"type": "config", models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		mock.Spec.ReqTimestampMock, mock.Spec.ResTimestampMock = start, end
		if !pruneKeeps(mock, nil, start.Add(time.Hour), time.Time{}, windows) {
			t.Errorf("pruned exchange with request %v and response %v", start, end)
		}
	}
}
