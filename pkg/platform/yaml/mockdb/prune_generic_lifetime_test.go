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
		{"missing request timestamp", models.GENERIC, models.MetadataLifetimePerTest, time.Time{}, false, false},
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
				},
			}
			if tc.lifetime != "" {
				mock.Spec.Metadata[models.MetadataLifetimeKey] = tc.lifetime
			}
			consumed := map[string]models.MockState{}
			if tc.consumed {
				consumed[mock.Name] = models.MockState{Name: mock.Name}
			}
			if got := pruneKeeps(mock, consumed, pruneBefore, startupCutoff); got != tc.want {
				t.Errorf("pruneKeeps() = %t, want %t", got, tc.want)
			}
		})
	}
}
