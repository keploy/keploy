package mock

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"gopkg.in/yaml.v3"
)

// The receipt lists a background miss no test's evidence lists, such as a
// call a keploy.yml kind: background rule classified outside every test
// with no recording of it, with the rule's ID; never one a test's evidence
// lists, one that counts against a test, or one keploy answered
// (enterprise#3702).
func TestBackgroundMissesListsThoseNoTestLists(t *testing.T) {
	at := time.Date(2026, 12, 8, 9, 37, 22, 0, time.UTC)
	outside := models.UnmatchedCall{
		Protocol: "HTTP", ActualSummary: "GET /bg/refresh", Destination: "127.0.0.1:18094",
		MatchPhase: models.MatchPhaseNoMocks, At: at, Kind: models.MissOutsideTest,
		Background: true, BackgroundRule: "cache-refresh",
	}
	inWindow := models.UnmatchedCall{
		Protocol: "HTTP", ActualSummary: "GET /bg/inside", Destination: "127.0.0.1:18094",
		MatchPhase: models.MatchPhaseNoMocks, At: at.Add(time.Second), Kind: models.MissInTest,
		Background: true, BackgroundRule: "inside-refresh",
	}
	counting := models.UnmatchedCall{
		Protocol: "HTTP", ActualSummary: "GET /user/9", Destination: "127.0.0.1:18094",
		MatchPhase: models.MatchPhaseNoMocks, At: at.Add(2 * time.Second), Kind: models.MissOutsideTest,
	}
	answered := models.UnmatchedCall{
		Protocol: "gRPC", ActualSummary: "/grpc.health.v1.Health/Watch", Destination: "127.0.0.1:18096",
		At: at.Add(3 * time.Second), Kind: models.MissOutsideTest, Background: true, Answer: "unrecorded_health_watch",
	}
	misses := []models.UnmatchedCall{outside, inWindow, counting, answered}
	tests := []TestReceipt{{Name: "inside::TestInside", Evidence: &models.ScopeEvidence{Background: []models.UnmatchedCall{inWindow.Sanitized()}}}}

	got := backgroundMisses(misses, tests)
	if len(got) != 1 || got[0].ActualSummary != outside.Sanitized().ActualSummary || got[0].BackgroundRule != "cache-refresh" {
		t.Fatalf("backgroundMisses = %+v, want only GET /bg/refresh, naming its rule cache-refresh", got)
	}
	if uncharged := unchargedMisses(misses); len(uncharged) != 1 || uncharged[0].ActualSummary != counting.Sanitized().ActualSummary {
		t.Fatalf("unchargedMisses = %+v, want only GET /user/{}, the miss that counts", uncharged)
	}
	// Without the test's evidence, its window's background miss is the
	// receipt's too: nothing else lists it.
	if all := backgroundMisses(misses, nil); len(all) != 2 {
		t.Fatalf("backgroundMisses with no test = %+v, want GET /bg/refresh and GET /bg/inside", all)
	}

	raw, err := yaml.Marshal(Receipt{BackgroundMisses: got})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"backgroundMisses:", "background: true", "background_rule: cache-refresh"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the receipt's file holds\n%s\nwant %q", raw, want)
		}
	}
}
