package proxy

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func findConsumedStateByName(states []models.MockState, name string) (models.MockState, bool) {
	for _, st := range states {
		if st.Name == name {
			return st, true
		}
	}
	return models.MockState{}, false
}

func TestExactConsumePathsPreserveAutoLearnedNoiseStamp(t *testing.T) {
	makeOwned := func(name string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}

	t.Run("noteExactReusableUsedRelaxed", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		mk := mocknoise.CloneWithLearnedNoise(makeOwned("reusable-1"), map[string][]string{"body.region": {}})
		mm.noteExactReusableUsedRelaxed(mk, false, "")

		st, ok := findConsumedStateByName(mm.GetConsumedMocks(), "reusable-1")
		if !ok {
			t.Fatalf("expected consumed state for reusable-1")
		}
		if st.AutoLearnedNoise != "body.region" {
			t.Fatalf("AutoLearnedNoise = %q, want %q", st.AutoLearnedNoise, "body.region")
		}
		if _, ok := st.ReqBodyNoise["body.region"]; !ok {
			t.Fatalf("expected ReqBodyNoise[body.region], got %v", st.ReqBodyNoise)
		}
	})

	t.Run("noteExactServedRelaxed", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		owned := makeOwned("served-1")
		served := mocknoise.CloneWithLearnedNoise(owned, map[string][]string{"body.region": {}})
		mm.noteExactServedRelaxed(owned, served, false, "")

		st, ok := findConsumedStateByName(mm.GetConsumedMocks(), "served-1")
		if !ok {
			t.Fatalf("expected consumed state for served-1")
		}
		if st.AutoLearnedNoise != "body.region" {
			t.Fatalf("AutoLearnedNoise = %q, want %q", st.AutoLearnedNoise, "body.region")
		}
		if _, ok := st.ReqBodyNoise["body.region"]; !ok {
			t.Fatalf("expected ReqBodyNoise[body.region], got %v", st.ReqBodyNoise)
		}
	})

	t.Run("noteExactCarryOverServed", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		taken := makeOwned("carry-1")
		served := mocknoise.CloneWithLearnedNoise(taken, map[string][]string{"body.region": {}})
		mm.noteExactCarryOverServed(taken, served, true, false, "")

		st, ok := findConsumedStateByName(mm.GetConsumedMocks(), "carry-1")
		if !ok {
			t.Fatalf("expected consumed state for carry-1")
		}
		if st.AutoLearnedNoise != "body.region" {
			t.Fatalf("AutoLearnedNoise = %q, want %q", st.AutoLearnedNoise, "body.region")
		}
		if _, ok := st.ReqBodyNoise["body.region"]; !ok {
			t.Fatalf("expected ReqBodyNoise[body.region], got %v", st.ReqBodyNoise)
		}
	})

	t.Run("mockStateDeleted", func(t *testing.T) {
		mk := mocknoise.CloneWithLearnedNoise(makeOwned("deleted-1"), map[string][]string{"body.region": {}})
		st := mockStateDeleted(mk)
		if st.AutoLearnedNoise != "body.region" {
			t.Fatalf("AutoLearnedNoise = %q, want %q", st.AutoLearnedNoise, "body.region")
		}
	})
}
