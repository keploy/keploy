package replay

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Outgoing mock misses are reported in FailureInfo.UnmatchedCalls and never
// flip a passing test's verdict in T1 (keploy test); background misses before
// the set's first test fail no set either.
func TestABackgroundMissFailsNoTestAndNoSet(t *testing.T) {
	poll := models.UnmatchedCall{Protocol: "Mongo", ActualSummary: "findAndModify ptw_endpoints", MatchPhase: models.MatchPhaseBody,
		Kind: models.MissExtraCall, Recorded: 1, Background: true}
	own := models.UnmatchedCall{Protocol: "Mongo", ActualSummary: "find users", MatchPhase: models.MatchPhaseBody, Kind: models.MissInTest}
	results := []models.TestResult{
		{TestCaseID: "only-background", Status: models.TestStatusPassed, FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{poll, poll}}},
		{TestCaseID: "own-miss", Status: models.TestStatusPassed, FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{poll, own}}},
	}
	if results[0].Status != models.TestStatusPassed || results[1].Status != models.TestStatusPassed {
		t.Fatalf("statuses %s, %s; want PASSED, PASSED", results[0].Status, results[1].Status)
	}
	if n := len(results[0].FailureInfo.UnmatchedCalls); n != 2 {
		t.Fatalf("the passing test lists %d background misses; want both kept, listed", n)
	}
	if n := len(results[1].FailureInfo.UnmatchedCalls); n != 2 {
		t.Fatalf("the passing test with own miss lists %d misses; want both kept, listed", n)
	}

	var set setCalls
	before := poll
	before.Kind, before.Recorded, before.BeforeSet = models.MissOutsideTest, 0, true
	ownBefore := own
	ownBefore.Kind, ownBefore.BeforeSet = models.MissOutsideTest, true
	ownLate := own
	ownLate.Kind, ownLate.Late, ownLate.MadeIn = models.MissInTest, true, "test-1"
	bgLate := poll
	bgLate.Kind, bgLate.Late, bgLate.MadeIn = models.MissInTest, true, "test-1"
	if rest := set.take([]models.UnmatchedCall{before}); len(rest) != 0 {
		t.Fatalf("the set's background call stayed with the test: %+v", rest)
	}
	if f := set.failing(); len(f) != 0 {
		t.Fatalf("a background call before the set's first test fails the set: %+v", f)
	}
	set.take([]models.UnmatchedCall{ownBefore})
	if f := set.failing(); len(f) != 0 {
		t.Fatalf("a call before the set's first test must be notice-only, not failing: %+v", f)
	}
	if out := set.outside(true); len(out) != 2 {
		t.Fatalf("outside(true) = %+v; want both BeforeSet calls reported as notices", out)
	}
	set.take([]models.UnmatchedCall{bgLate, ownLate})
	if f := set.failing(); len(f) != 1 || f[0].Background || !f[0].Late {
		t.Fatalf("late in-test call: failing %+v; want only ownLate (not background)", f)
	}
}

// The run's mismatch store keeps the mark of a miss the agent read, so a
// green run's table leaves a background miss out as it leaves out every miss
// that counts against no test.
func TestTheMismatchStoreKeepsTheBackgroundMark(t *testing.T) {
	s := NewTestFailureStore()
	s.AddUnmatchedCallForTest("set-0", "test-1", models.UnmatchedCall{Protocol: "Mongo", ActualSummary: "findAndModify ptw_endpoints", Background: true})
	s.AddUnmatchedCallForTest("set-0", "test-1", models.UnmatchedCall{Protocol: "Mongo", ActualSummary: "find users"})
	got := s.GetFailures()
	if len(got) != 2 || !got[0].MismatchReport.Background || got[0].MismatchReport.CountsAgainstTest() ||
		got[1].MismatchReport.Background || !got[1].MismatchReport.CountsAgainstTest() {
		t.Fatalf("the store's reports lost or invented the mark: %+v, %+v", got[0].MismatchReport, got[1].MismatchReport)
	}
}

// The background recordings are the file's worker: and startup: mocks; under
// the proven switch the worker scope is the one the run serves (a stale move
// returned to its test is that test's again). A store that reads only the
// startup section names those; one that cannot read the file names none.
func TestTheBackgroundRecordingsAreTheWorkerScopeTheRunServes(t *testing.T) {
	mapping := &models.Mapping{Worker: []models.MockEntry{{Name: "poll-1"}, {Name: "moved-back"}}, Startup: []models.MockEntry{{Name: "boot-1"}}}
	r := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: mapping})
	if got, want := r.backgroundMockNames(context.Background(), "s"), []string{"poll-1", "moved-back", "boot-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("switch off: %v, want %v", got, want)
	}
	r.exact = &exactPlan{worker: []models.MockEntry{{Name: "poll-1"}}}
	if got, want := r.backgroundMockNames(context.Background(), "s"), []string{"poll-1", "boot-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("switch on: %v, want %v", got, want)
	}
	r = newReplayerWithMappingDB(&fakeMappingDB{startup: mapping.Startup})
	if got, want := r.backgroundMockNames(context.Background(), "s"), []string{"boot-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a startup-only store: %v, want %v", got, want)
	}
	r = newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}})
	r.exact = &exactPlan{worker: []models.MockEntry{{Name: "poll-1"}}}
	if got, want := r.backgroundMockNames(context.Background(), "s"), []string{"poll-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("switch on, no file: %v, want the served worker scope %v", got, want)
	}
	for _, db := range []MappingDB{&fakeMappingDB{startupErr: errors.New("unreadable")}, unreadableMappingDB{&prMappingDB{}}} {
		r = newReplayerWithMappingDB(db)
		r.exact = &exactPlan{worker: []models.MockEntry{{Name: "poll-1"}}}
		if got := r.backgroundMockNames(context.Background(), "s"); got != nil {
			t.Fatalf("an unreadable file (%T) named %v", db, got)
		}
	}
	if got := (&Replayer{logger: zap.NewNop()}).backgroundMockNames(context.Background(), "s"); got != nil {
		t.Fatalf("no mapping store named %v", got)
	}
}

// Under the proven switch keploy test's staging call names, of the set's
// background, its plain startup: mocks (models.MockFilterParams.StartupMocks,
// recordedSetShape): its startup: mocks in no worker: entry of the file (a
// worker-mock rule's too) and not in the worker scope the run serves, each
// once. A test's call identical to one is the test's own. With the switch off
// it names none. Mutation: name a covered startup: mock plain, name one
// twice, name any with the switch off, or leave them out of the shape.
func TestTheStagingCallNamesThePlainStartupMocksUnderTheSwitch(t *testing.T) {
	ctx := context.Background()
	mapping := &models.Mapping{
		Worker:  []models.MockEntry{{Name: "poll-1"}, {Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")}, {Name: "both-1"}},
		Startup: []models.MockEntry{{Name: "boot-1"}, {Name: "jwks-1"}, {Name: "both-1"}, {Name: "served-1"}, {Name: "boot-1"}, {Name: "boot-2"}},
	}
	r := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: mapping})
	if _, got, derive := r.backgroundMocksOf(ctx, "s"); !reflect.DeepEqual(got, []string{"boot-1", "served-1", "boot-2"}) || derive {
		t.Fatalf("without exact plan, explicit mappings.yaml: startup=%v derive=%v; want [boot-1 served-1 boot-2], false", got, derive)
	}
	if got := r.recordedSetShape(ctx, "s", nil).startup; !reflect.DeepEqual(got, []string{"boot-1", "served-1", "boot-2"}) {
		t.Fatalf("without exact plan: the staging call's shape names plain startup mocks %v; want [boot-1 served-1 boot-2]", got)
	}
	r.exact = &exactPlan{worker: []models.MockEntry{{Name: "poll-1"}, {Name: "served-1"}}}
	all, got, derive := r.backgroundMocksOf(ctx, "s")
	if derive {
		t.Fatalf("switch on with exact plan: derive=true; want false")
	}
	if want := []string{"boot-1", "boot-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("switch on: plain startup mocks %v, want %v", got, want)
	}
	if want := r.backgroundMockNames(ctx, "s"); !reflect.DeepEqual(all, want) {
		t.Fatalf("switch on: the background %v differs from backgroundMockNames' %v", all, want)
	}
	shape := r.recordedSetShape(ctx, "s", nil)
	if got, want := shape.startup, []string{"boot-1", "boot-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("switch on: the staging call's shape names %v, want %v", got, want)
	}

	// DeriveBackgroundFromWindows is set ONLY when GetMapping finds no
	// mappings.yaml (nil, nil) and no exact plan exists; an explicit empty
	// mappings.yaml or an exact plan keeps derive=false.
	t.Run("deriveBackgroundFromWindows gate", func(t *testing.T) {
		rNoFile := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil})
		if all, _, derive := rNoFile.backgroundMocksOf(ctx, "s"); len(all) != 0 || !derive {
			t.Fatalf("no mappings.yaml, no exact plan: all=%v derive=%v; want nil, true", all, derive)
		}
		if !rNoFile.recordedSetShape(ctx, "s", nil).deriveBackground {
			t.Fatalf("no mappings.yaml: recordedSetShape.deriveBackground=false; want true")
		}
		rEmptyFile := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{}})
		if _, _, derive := rEmptyFile.backgroundMocksOf(ctx, "s"); derive {
			t.Fatalf("explicit empty mappings.yaml: derive=true; want false")
		}
		rNoFile.exact = &exactPlan{}
		if _, _, derive := rNoFile.backgroundMocksOf(ctx, "s"); derive {
			t.Fatalf("exact plan present with no mappings.yaml: derive=true; want false")
		}
	})

	// The staging call carries them to the agent.
	f := &rearmInstr{}
	sender := newRearmReplayer(f)
	if err := sender.SendMockFilterParamsToAgent(ctx, []string{}, models.BaseTime, time.Now(), nil, nil, false, shape, nil); err != nil {
		t.Fatalf("send failed: %v", err)
	}
	f.mu.Lock()
	p := f.lastParams
	f.mu.Unlock()
	if want := []string{"boot-1", "boot-2"}; !reflect.DeepEqual(p.StartupMocks, want) {
		t.Fatalf("the staging call sent plain startup mocks %v, want %v", p.StartupMocks, want)
	}
	// And the session calls keploy.yaml declares, none an empty declaration:
	// an agent container reads no keploy.yaml.
	if p.SessionCalls == nil || len(p.SessionCalls.Rules) != 0 {
		t.Fatalf("none declared: the staging call sent %+v; want an empty declaration", p.SessionCalls)
	}
	t.Cleanup(func() { models.SetSessionCalls(nil) })
	rule := models.SessionCallRule{Host: "rates.example.com", Method: "GET", PathPrefix: "/rates"}
	models.SetSessionCalls([]models.SessionCallRule{rule})
	shape = r.recordedSetShape(ctx, "s", nil)
	if err := sender.SendMockFilterParamsToAgent(ctx, []string{}, models.BaseTime, time.Now(), nil, nil, false, shape, nil); err != nil {
		t.Fatalf("send failed: %v", err)
	}
	f.mu.Lock()
	p = f.lastParams
	f.mu.Unlock()
	if p.SessionCalls == nil || !reflect.DeepEqual(p.SessionCalls.Rules, []models.SessionCallRule{rule}) {
		t.Fatalf("the staging call sent %+v; want the declared session call", p.SessionCalls)
	}
}

// unreadableMappingDB is a mapping store whose mappings.yaml cannot be read.
type unreadableMappingDB struct{ *prMappingDB }

func (unreadableMappingDB) GetMapping(context.Context, string) (*models.Mapping, error) {
	return nil, errors.New("unreadable")
}
