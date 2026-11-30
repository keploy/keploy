package proxy

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestDeclaredBackgroundMissClassifier_ZeroRecordingsAndGuards(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	p := &Proxy{logger: zap.New(core), errChannel: make(chan error, 32)}
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		if r.Protocol != "MongoDB" {
			return ""
		}
		switch r.ActualSummary {
		case "listIndexes on uiTestSetJoins":
			return "ui-join-backfill-list-indexes"
		case "find on e2eRecs":
			return "e2e-pack-sweep"
		default:
			return ""
		}
	})

	p.BeginTestErrorCapture()

	// 1. Declared background calls with 0 recordings -> Background=true, BackgroundRule=<id>, CountsAgainstTest=false.
	declaredOrig := make([]*models.MockMismatchReport, 0, 2)
	for _, summary := range []string{"listIndexes on uiTestSetJoins", "find on e2eRecs"} {
		rep := &models.MockMismatchReport{
			Protocol:      "MongoDB",
			ActualSummary: summary,
			MatchPhase:    models.MatchPhaseNoMocks,
		}
		declaredOrig = append(declaredOrig, rep)
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, summary), rep), 0, 0, nil)
	}

	// 2. Undeclared call with 0 recordings -> Background=false, BackgroundRule="", CountsAgainstTest=true.
	undeclared := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on users",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: find on users", models.ErrNoMockMatched), undeclared), 0, 0, nil)

	// 3. Guards: TrailsOf, NotOwned, MissExtraCall, Answer, MatchPhaseNoRequest,
	// and already-Background must NEVER be overridden by the declared classifier.
	trails := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseNoMocks,
		TrailsOf:      "o::TestEarlier",
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: trails", models.ErrNoMockMatched), trails), 0, 0, nil)

	notOwned := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseBody,
		NotOwned:      true,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: notOwned", models.ErrNoMockMatched), notOwned), 0, 0, nil)

	extra := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseExhausted,
		MissKind:      models.MissExtraCall,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: extra", models.ErrNoMockMatched), extra), 0, 0, nil)

	answered := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseBody,
		Answer:        models.AnswerProvisional,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: answered", models.ErrNoMockMatched), answered), 0, 0, nil)

	noReq := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseNoRequest,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: noReq", models.ErrNoMockMatched), noReq), 0, 0, nil)

	alreadyBg := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseExhausted,
		Background:    true,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: alreadyBg", models.ErrNoMockMatched), alreadyBg), 0, 0, nil)

	got, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(got) != 9 {
		t.Fatalf("got %d misses, want 9: %+v", len(got), got)
	}

	// Declared zero-recording calls must be Background=true, carry their rule ID,
	// not count against the test, and never mutate the parser's original report.
	wantDeclared := []struct {
		summary string
		ruleID  string
	}{
		{"listIndexes on uiTestSetJoins", "ui-join-backfill-list-indexes"},
		{"find on e2eRecs", "e2e-pack-sweep"},
	}
	for i, w := range wantDeclared {
		if got[i].ActualSummary != w.summary {
			t.Fatalf("got[%d].ActualSummary = %q, want %q", i, got[i].ActualSummary, w.summary)
		}
		if !got[i].Background || got[i].BackgroundRule != w.ruleID || got[i].CountsAgainstTest() {
			t.Errorf("declared background %q: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want true, %q, false",
				w.summary, got[i].Background, got[i].BackgroundRule, got[i].CountsAgainstTest(), w.ruleID)
		}
		if declaredOrig[i].Background || declaredOrig[i].BackgroundRule != "" {
			t.Errorf("parser original report %d was mutated: Background=%v BackgroundRule=%q", i, declaredOrig[i].Background, declaredOrig[i].BackgroundRule)
		}
	}

	// Verify the mismatch log line includes background_rule for declared hits.
	loggedRules := map[string]bool{}
	for _, entry := range logs.All() {
		if entry.Message != "mock mismatch: no matching mock for outgoing call" {
			continue
		}
		if v, ok := entry.ContextMap()["background_rule"].(string); ok && v != "" {
			loggedRules[v] = true
		}
	}
	for _, w := range wantDeclared {
		if !loggedRules[w.ruleID] {
			t.Errorf("mismatch log missing background_rule=%q; logged=%v", w.ruleID, loggedRules)
		}
	}

	// Undeclared call must stay Background=false and count against test.
	if got[2].Background || got[2].BackgroundRule != "" || !got[2].CountsAgainstTest() {
		t.Errorf("undeclared %q: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
			got[2].ActualSummary, got[2].Background, got[2].BackgroundRule, got[2].CountsAgainstTest())
	}

	// Guards must never be marked Background=true.
	for idx, label := range map[int]string{3: "TrailsOf", 4: "NotOwned", 5: "MissExtraCall"} {
		if got[idx].Background || got[idx].BackgroundRule != "" || !got[idx].CountsAgainstTest() {
			t.Errorf("guarded (%s): Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
				label, got[idx].Background, got[idx].BackgroundRule, got[idx].CountsAgainstTest())
		}
	}
	// Answered call (idx 6) must never be stamped Background=true or BackgroundRule.
	if got[6].Background || got[6].BackgroundRule != "" || got[6].Answer != models.AnswerProvisional {
		t.Errorf("guarded (Answer): Background=%v BackgroundRule=%q Answer=%q; want false, \"\", %q",
			got[6].Background, got[6].BackgroundRule, got[6].Answer, models.AnswerProvisional)
	}
	// No-request close (idx 7) must never be stamped Background=true or BackgroundRule.
	if got[7].Background || got[7].BackgroundRule != "" || got[7].MatchPhase != models.MatchPhaseNoRequest {
		t.Errorf("guarded (MatchPhaseNoRequest): Background=%v BackgroundRule=%q MatchPhase=%q; want false, \"\", %q",
			got[7].Background, got[7].BackgroundRule, got[7].MatchPhase, models.MatchPhaseNoRequest)
	}
	// Already-Background (recording-matched, idx 8) keeps Background=true and BackgroundRule="".
	if !got[8].Background || got[8].BackgroundRule != "" {
		t.Errorf("already-Background: Background=%v BackgroundRule=%q; want true, \"\"",
			got[8].Background, got[8].BackgroundRule)
	}

	// Clearing the classifier restores default Background=false.
	p.SetBackgroundMissClassifier(nil)
	p.BeginTestErrorCapture()
	cleared := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "listIndexes on uiTestSetJoins",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: cleared", models.ErrNoMockMatched), cleared), 0, 0, nil)
	afterClear, err := p.GetMockErrors(context.Background())
	if err != nil || len(afterClear) != 1 {
		t.Fatalf("after clear: got %+v, err=%v; want 1", afterClear, err)
	}
	if afterClear[0].Background || afterClear[0].BackgroundRule != "" || !afterClear[0].CountsAgainstTest() {
		t.Errorf("after clearing classifier: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
			afterClear[0].Background, afterClear[0].BackgroundRule, afterClear[0].CountsAgainstTest())
	}
}

// TestDeclaredBackgroundMissClassifier_RowAAndSiblingBackgroundClosestMock
// proves Row A protection:
//   - A miss whose ClosestMock is the open test's own recording (not a
//     background recording, and not ClosestOnAnotherRoute) MUST NOT be classified
//     as declared background (CountsAgainstTest() == true).
//   - A miss whose ClosestMock is a background recording (e.g. a sibling worker
//     recording or an exhausted background recording) IS classified, keeps its
//     ClosestMock intact on the stamped report, and receives BackgroundRule.
//   - A miss with ClosestOnAnotherRoute == true (e.g. HTTP Levenshtein closest
//     on an unrelated route) IS classified.
//   - When the classifier returns "" but records a diagnostic note in NextSteps
//     (e.g. no request body for a where rule), the note propagates onto a copy
//     without mutating the parser's original report.
func TestDeclaredBackgroundMissClassifier_RowAAndSiblingBackgroundClosestMock(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	ownMock := &models.Mock{Name: "mock-own-1", Kind: models.Mongo}
	workerMock := &models.Mock{Name: "mock-worker-pat", Kind: models.Mongo}
	mm.SeedBackgroundRecordings([]models.BackgroundRecording{
		{Mock: workerMock, Startup: false},
	})
	mm.exact.view.Store(&exactView{
		test:  "pkg::TestOwn",
		owned: []*models.Mock{ownMock},
		index: map[string]int{ownMock.Name: 0},
	})

	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 32), mockManager: mm}
	var sawClosest []string
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		sawClosest = append(sawClosest, r.ClosestMock)
		if r.ActualSummary == "insert on janitor_leases" && r.ReceivedReq == "" {
			r.NextSteps = "declared rule ui-data-sweep-lease could not be checked: no request body"
			return ""
		}
		if r.Protocol == "MongoDB" {
			return "e2e-pack-sweep"
		}
		if r.Protocol == "HTTP" {
			return "http-health-bg"
		}
		return ""
	})

	p.BeginTestErrorCapture()

	// Row A: test's own drifted recording -> MUST NOT be classified.
	rowA := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on e2eRecs",
		MatchPhase:    models.MatchPhaseBody,
		ClosestMock:   "mock-own-1",
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: rowA", models.ErrNoMockMatched), rowA), 0, 0, nil)

	// Sibling/exhausted background recording as ClosestMock -> allowed, keeps ClosestMock.
	siblingBg := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "insert on janitor_leases",
		MatchPhase:    models.MatchPhaseBody,
		ClosestMock:   "mock-worker-pat",
		ReceivedReq:   `{"cmd":{"insert":"janitor_leases","$db":"api-server"}}`,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: siblingBg", models.ErrNoMockMatched), siblingBg), 0, 0, nil)

	// HTTP miss with ClosestOnAnotherRoute=true -> allowed.
	httpOther := &models.MockMismatchReport{
		Protocol:              "HTTP",
		ActualSummary:         "GET /healthz",
		Destination:           "localhost:8200",
		MatchPhase:            models.MatchPhaseBody,
		ClosestMock:           "mock-own-http",
		ClosestOnAnotherRoute: true,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: httpOther", models.ErrNoMockMatched), httpOther), 0, 0, nil)

	// Unchecked where rule (no body): classifier returns "" and sets diagnostic NextSteps.
	noBody := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "insert on janitor_leases",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: noBody", models.ErrNoMockMatched), noBody), 0, 0, nil)

	got, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d misses, want 4: %+v", len(got), got)
	}

	// Row A must NOT be classified.
	if got[0].Background || got[0].BackgroundRule != "" || !got[0].CountsAgainstTest() {
		t.Errorf("Row A (own ClosestMock=%q): Background=%v BackgroundRule=%q CountsAgainstTest=%v; want false, \"\", true",
			got[0].ClosestMock, got[0].Background, got[0].BackgroundRule, got[0].CountsAgainstTest())
	}

	// Sibling background recording IS classified, keeps ClosestMock, and classifier saw ClosestMock="".
	if !got[1].Background || got[1].BackgroundRule != "e2e-pack-sweep" || got[1].ClosestMock != "mock-worker-pat" || got[1].CountsAgainstTest() {
		t.Errorf("sibling background ClosestMock: Background=%v BackgroundRule=%q ClosestMock=%q CountsAgainstTest=%v; want true, e2e-pack-sweep, mock-worker-pat, false",
			got[1].Background, got[1].BackgroundRule, got[1].ClosestMock, got[1].CountsAgainstTest())
	}
	if len(sawClosest) < 1 || sawClosest[0] != "" {
		t.Errorf("classifier for sibling background saw ClosestMock=%q, want cleared \"\"", sawClosest)
	}

	// HTTP ClosestOnAnotherRoute IS classified.
	if !got[2].Background || got[2].BackgroundRule != "http-health-bg" || got[2].CountsAgainstTest() {
		t.Errorf("HTTP ClosestOnAnotherRoute: Background=%v BackgroundRule=%q CountsAgainstTest=%v; want true, http-health-bg, false",
			got[2].Background, got[2].BackgroundRule, got[2].CountsAgainstTest())
	}

	// No-body diagnostic propagates onto the miss without mutating the parser's original report.
	if got[3].Background || got[3].BackgroundRule != "" || !strings.Contains(got[3].NextSteps, "declared rule ui-data-sweep-lease could not be checked: no request body") {
		t.Errorf("no-body diagnostic: Background=%v BackgroundRule=%q NextSteps=%q", got[3].Background, got[3].BackgroundRule, got[3].NextSteps)
	}
	if noBody.NextSteps != "" {
		t.Errorf("parser original report NextSteps was mutated to %q", noBody.NextSteps)
	}
}

func TestDeclaredBackgroundMissClassifier_ConcurrentRace(t *testing.T) {
	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 128)}
	p.BeginTestErrorCapture()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			if i%2 == 0 {
				p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
					if r.ActualSummary == "listIndexes on uiTestSetJoins" {
						return "ui-join-backfill-list-indexes"
					}
					return ""
				})
			} else {
				p.SetBackgroundMissClassifier(nil)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 32; i++ {
			rep := &models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "listIndexes on uiTestSetJoins",
				MatchPhase:    models.MatchPhaseNoMocks,
			}
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: race", models.ErrNoMockMatched), rep), 0, 0, nil)
		}
	}()
	wg.Wait()
	if _, err := p.GetMockErrors(context.Background()); err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
}
