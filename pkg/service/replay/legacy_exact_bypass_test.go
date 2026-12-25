package replay

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestLegacyExactBypass_PlanIsolationLaxStagingAndVerdicts(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	kinds := []models.Kind{
		models.Kind("Couchbase"),
		models.Kind("Memcached"),
		models.Kind("HBase"),
		models.Kind("CustomUnknownProto"),
	}

	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			mStartup := &models.Mock{
				Version: models.GetVersion(),
				Name:    "mock-bypass-startup",
				Kind:    kind,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(-5 * time.Second),
					ResTimestampMock: t0.Add(-5*time.Second + 5*time.Millisecond),
				},
			}
			mBypass1 := &models.Mock{
				Version: models.GetVersion(),
				Name:    "mock-bypass-1",
				Kind:    kind,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				},
			}
			mBypass2 := &models.Mock{
				Version: models.GetVersion(),
				Name:    "mock-bypass-2",
				Kind:    kind,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(2 * time.Second),
					ResTimestampMock: t0.Add(2*time.Second + 5*time.Millisecond),
				},
			}
			mHTTP := &models.Mock{
				Version: models.GetVersion(),
				Name:    "mock-http-1",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(1 * time.Second),
					ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				},
			}

			mappings := map[string][]models.MockEntry{
				"test-1": {
					{Name: mHTTP.Name, Kind: string(models.HTTP)},
					{Name: mBypass1.Name, Kind: string(kind)},
				},
				"test-2": {
					{Name: mBypass2.Name, Kind: string(kind)},
				},
			}
			stored := []*models.Mock{mStartup, mHTTP, mBypass1, mBypass2}

			// Default strictMockWindow=true (Run A): only unowned startup/session bypass mocks
			// land in plan.pool; owned per-test bypass mocks stay scoped to their owning test.
			plan := newExactPlan(mappings, nil, stored)
			if !plan.isOwnedByTest("test-1", mBypass1.Name) || !plan.isOwnedByTest("test-2", mBypass2.Name) {
				t.Fatalf("expected bypass mocks owned by their respective tests")
			}
			inPool := make(map[string]bool, len(plan.pool))
			for _, n := range plan.pool {
				inPool[n] = true
			}
			if !inPool[mStartup.Name] {
				t.Fatalf("expected unowned startup bypass mock %s in plan.pool", mStartup.Name)
			}
			if inPool[mBypass1.Name] || inPool[mBypass2.Name] {
				t.Fatalf("default strictMockWindow=true must NOT put owned bypass mocks into plan.pool (pool=%v)", plan.pool)
			}
			if inPool[mHTTP.Name] {
				t.Fatalf("strict HTTP mock %s must NOT be in plan.pool when owned by test-1", mHTTP.Name)
			}

			// Explicit strictMockWindow=false (lax mode): stageLaxBypassMocks adds all bypass mocks
			// into plan.pool while leaving strict HTTP mocks untouched.
			plan.stageLaxBypassMocks(stored)
			inLaxPool := make(map[string]bool, len(plan.pool))
			for _, n := range plan.pool {
				inLaxPool[n] = true
			}
			if !inLaxPool[mBypass1.Name] || !inLaxPool[mBypass2.Name] {
				t.Fatalf("lax stageLaxBypassMocks must add bypass mocks to plan.pool, got %v", plan.pool)
			}
			if inLaxPool[mHTTP.Name] {
				t.Fatalf("stageLaxBypassMocks must NOT add strict HTTP mock %s to plan.pool", mHTTP.Name)
			}

			// Verdicts: a miss for a non-strict kind / unlisted protocol returns 0 even if
			// a custom mock populated callKey in lookup, while strict HTTP still returns 1.
			callsBypass := []models.UnmatchedCall{{
				Protocol:    string(kind),
				ClosestMock: mBypass1.Name,
				MatchPhase:  models.MatchPhaseBody,
				Differs:     []string{"body.value"},
			}}
			callsHTTP := []models.UnmatchedCall{{
				Protocol:    "HTTP",
				ClosestMock: mHTTP.Name,
				MatchPhase:  models.MatchPhaseBody,
				Differs:     []string{"body.value"},
			}}
			lookup := map[string]mockDisplayInfo{
				mBypass1.Name: {protocol: string(kind), callKey: "http|GET|/custom"},
				mHTTP.Name:    {protocol: string(models.HTTP), callKey: "http|GET|/orders"},
			}
			if got := recordedValueMismatchCountWith(plan, "test-1", callsBypass, func(string) bool { return false }, lookup); got != 0 {
				t.Fatalf("recordedValueMismatchCountWith(%s) = %d, want 0", kind, got)
			}
			if got := recordedValueMismatchCountWith(plan, "test-1", callsHTTP, func(string) bool { return false }, lookup); got != 1 {
				t.Fatalf("recordedValueMismatchCountWith(HTTP) = %d, want 1", got)
			}
		})
	}
}
