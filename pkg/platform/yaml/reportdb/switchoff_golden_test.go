package reportdb

import (
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// goldenMisses are calls no mock answered, as the agent reports them.
func goldenMisses() []models.UnmatchedCall {
	at := time.Date(2026, 10, 22, 9, 0, 2, 0, time.UTC)
	return []models.UnmatchedCall{
		{Protocol: "MongoDB", ActualSummary: "insert keploy.events", Destination: "mongo:27017", ClosestMock: "mock-6",
			MatchPhase: "body", CandidateCount: 2, NotOwned: true, RecordedIn: "post-url-1", At: at, Kind: models.MissInTest,
			Differs: []string{"body.documents[0]._id"}, Reason: models.MissRequestChanged},
		{Protocol: "HTTP", ActualSummary: "GET /health", Destination: "localhost:9000", At: at.Add(time.Second),
			Kind: models.MissOutsideTest, BeforeSet: true},
	}
}

// goldenReport is a set's report: a passed test, a failed one with misses,
// and the set's own unclaimed call.
func goldenReport() models.TestReport {
	misses := goldenMisses()
	return models.TestReport{
		Version: models.GetVersion(), Name: "test-set-0-report", Status: string(models.TestSetStatusFailed),
		Success: 1, Failure: 1, Total: 2, TestSet: "test-set-0", CreatedAt: 1792659600, TimeTaken: "1.5s", Proven: true,
		Tests: []models.TestResult{
			{Kind: models.HTTP, Name: "test-set-0", Status: models.TestStatusPassed, Started: 1792659601, Completed: 1792659602,
				TestCaseID: "post-url-0", TimeTaken: "20ms"},
			{Kind: models.HTTP, Name: "test-set-0", Status: models.TestStatusFailed, Started: 1792659602, Completed: 1792659603,
				TestCaseID: "post-url-1", TimeTaken: "21ms",
				FailureInfo: models.FailureInfo{Risk: models.High, UnmatchedCalls: misses[:1]}},
		},
		UnclaimedCalls: misses[1:],
	}
}
