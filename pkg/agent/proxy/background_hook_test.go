package proxy

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestDeclaredBackgroundMissClassifier_ZeroRecordingsAndGuards(t *testing.T) {
	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 32)}
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) bool {
		return r.Protocol == "MongoDB" && (r.ActualSummary == "listIndexes on uiTestSetJoins" || r.ActualSummary == "find on e2eRecs")
	})

	p.BeginTestErrorCapture()

	// 1. Declared background calls with 0 recordings -> Background=true, CountsAgainstTest=false.
	for _, summary := range []string{"listIndexes on uiTestSetJoins", "find on e2eRecs"} {
		rep := &models.MockMismatchReport{
			Protocol:      "MongoDB",
			ActualSummary: summary,
			MatchPhase:    models.MatchPhaseNoMocks,
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: %s", models.ErrNoMockMatched, summary), rep), 0, 0, nil)
	}

	// 2. Undeclared call with 0 recordings -> Background=false, CountsAgainstTest=true.
	undeclared := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "find on users",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(fmt.Errorf("%w: find on users", models.ErrNoMockMatched), undeclared), 0, 0, nil)

	// 3. Guards: TrailsOf, NotOwned, MissExtraCall, and Answer must NEVER be overridden to Background=true.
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

	got, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("got %d misses, want 6: %+v", len(got), got)
	}

	// Declared zero-recording calls must be Background=true and not count against test.
	for i, wantSummary := range []string{"listIndexes on uiTestSetJoins", "find on e2eRecs"} {
		if got[i].ActualSummary != wantSummary {
			t.Fatalf("got[%d].ActualSummary = %q, want %q", i, got[i].ActualSummary, wantSummary)
		}
		if !got[i].Background || got[i].CountsAgainstTest() {
			t.Errorf("declared background %q: Background=%v CountsAgainstTest=%v; want true, false", wantSummary, got[i].Background, got[i].CountsAgainstTest())
		}
	}

	// Undeclared call must stay Background=false and count against test.
	if got[2].Background || !got[2].CountsAgainstTest() {
		t.Errorf("undeclared %q: Background=%v CountsAgainstTest=%v; want false, true", got[2].ActualSummary, got[2].Background, got[2].CountsAgainstTest())
	}

	// Guards must never be marked Background=true.
	for idx, label := range map[int]string{3: "TrailsOf", 4: "NotOwned", 5: "MissExtraCall"} {
		if got[idx].Background || !got[idx].CountsAgainstTest() {
			t.Errorf("guarded (%s): Background=%v CountsAgainstTest=%v; want false, true", label, got[idx].Background, got[idx].CountsAgainstTest())
		}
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
	if afterClear[0].Background || !afterClear[0].CountsAgainstTest() {
		t.Errorf("after clearing classifier: Background=%v CountsAgainstTest=%v; want false, true", afterClear[0].Background, afterClear[0].CountsAgainstTest())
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
				p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) bool {
					return r.ActualSummary == "listIndexes on uiTestSetJoins"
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
