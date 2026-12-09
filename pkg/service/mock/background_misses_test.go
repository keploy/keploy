package mock

import (
	"fmt"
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

// A test's evidence holds the agent's copy of a background miss
// (models.UnmatchedCall.Sanitized), and the run's misses hold the copy the
// agent charged (Charged), which the receipt shapes again. A long SQL
// statement shapes again shorter once its shape was cut, so the receipt tells
// the two copies apart by the miss's identity (missIdentityOf), never by its
// shaped call: the test's own background miss is not listed again
// (enterprise#3702). Mutation: key the miss by its shaped call.
func TestBackgroundMissesMatchesAShapedAgainSQLCallsEvidence(t *testing.T) {
	cols := make([]string, 11)
	for i := range cols {
		cols[i] = fmt.Sprintf("`column_%02d`", i)
	}
	m := models.UnmatchedCall{
		Protocol: "MySQL", ActualSummary: "SELECT " + strings.Join(cols, ", ") + " FROM `users` WHERE `id` = 7", Destination: "db:3306",
		MatchPhase: models.MatchPhaseNoMocks, ClosestMock: "mock-2", At: time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC),
		Kind: models.MissInTest, Background: true, BackgroundRule: "warm-cache",
	}
	if once, again := m.Sanitized().ActualSummary, m.Charged().Sanitized().ActualSummary; once == again {
		t.Fatalf("premise: the statement's shape is the same shaped again (%q), so this test checks nothing", once)
	}
	tests := []TestReceipt{{Name: "o::TestA", Evidence: &models.ScopeEvidence{Background: []models.UnmatchedCall{m.Sanitized()}}}}
	if got := backgroundMisses([]models.UnmatchedCall{m.Charged()}, tests); len(got) != 0 {
		t.Fatalf("backgroundMisses = %+v, want none: o::TestA's evidence lists the call", got)
	}
}

// Background work repeats (a poller, a timer), so the receipt lists each call
// once, the first time it was made, with how many times the run made it
// (UnchargedMiss.Count), and stays readable however long the run. Two misses
// of one identity, one a test's evidence lists and one no test's does, leave
// the second listed: the evidence takes one miss each off the list, not every
// miss of its identity (enterprise#3702). Mutations: list each repeat, or
// count the evidence's identities as a set.
func TestBackgroundMissesListsEachCallOnceWithItsCount(t *testing.T) {
	at := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	poll := func(sec int) models.UnmatchedCall {
		return models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /bg/refresh", Destination: "127.0.0.1:18094",
			MatchPhase: models.MatchPhaseNoMocks, At: at.Add(time.Duration(sec) * time.Second), Kind: models.MissOutsideTest,
			Background: true, BackgroundRule: "cache-refresh", Source: &models.Origin{PID: 42, Comm: "calls.test", Cmdline: "calls.test -test.run x"}}
	}
	other := poll(9)
	other.ActualSummary = "GET /bg/warm"
	got := backgroundMisses([]models.UnmatchedCall{poll(1), poll(2), other, poll(3)}, nil)
	if len(got) != 2 || got[0].ActualSummary != "GET /bg/refresh" || got[0].Count != 3 || !got[0].At.Equal(at.Add(time.Second)) ||
		got[0].Process == nil || got[0].Process.Comm != "calls.test" || got[1].ActualSummary != "GET /bg/warm" || got[1].Count != 1 {
		t.Fatalf("backgroundMisses = %+v, want GET /bg/refresh once (first at +1s, count 3, its process) then GET /bg/warm once", got)
	}

	same := poll(5)
	tests := []TestReceipt{{Name: "o::TestA", Evidence: &models.ScopeEvidence{Background: []models.UnmatchedCall{same.Sanitized()}}}}
	if got := backgroundMisses([]models.UnmatchedCall{same.Charged(), same.Charged()}, tests); len(got) != 1 || got[0].Count != 1 {
		t.Fatalf("backgroundMisses = %+v, want the one miss of that instant no test's evidence lists", got)
	}
}
