package consumer

import (
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestScoresForMocks_TiesAreBrokenDeterministically pins the winner when two
// candidates score the same. scoresForMocks keeps the first candidate that
// reaches the best score (the gate is strictly greater), so before the test
// sets and test names were walked in sorted order the winner - and the test
// named in a failing contract report - could change from run to run with Go's
// randomized map iteration. Lexicographic order makes the tie-break stable:
// the lowest test-set ID first, then the lowest test name.
func TestScoresForMocks_TiesAreBrokenDeterministically(t *testing.T) {
	s := &consumer{logger: zap.NewNop(), config: &config.Config{}}

	mock := arrayRootDoc("mock-users", map[string]string{"id": "integer", "name": "string"})
	testA := arrayRootDoc("test-a", map[string]string{"id": "integer", "name": "string"})
	testB := arrayRootDoc("test-b", map[string]string{"id": "integer", "name": "string"})

	// Enough runs that a random winner is almost certainly observed: with four
	// equally scoring candidates, a nondeterministic walk picks the expected
	// one only ~1/4 of the time, so 100 runs fail with probability 1 - 4^-100.
	const runs = 100
	for i := 0; i < runs; i++ {
		mockSet := map[string]models.SchemaInfo{}
		s.scoresForMocks([]*models.OpenAPI{mock}, mockSet,
			map[string]map[string]*models.OpenAPI{
				"test-set-1": {"test-a": testA, "test-b": testB},
				"test-set-0": {"test-b": testB, "test-a": testA},
			}, "mock-set-0")

		got := mockSet["mock-users"]
		if got.Score != 1.0 {
			t.Fatalf("run %d: score = %v, want 1", i, got.Score)
		}
		if got.TestSetID != "test-set-0" || got.Name != "test-a" {
			t.Fatalf("run %d: tied winner = (%s, %s), want (test-set-0, test-a): ties must resolve the same way on every run",
				i, got.TestSetID, got.Name)
		}
	}
}
