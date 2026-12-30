package replay

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// Under the proven switch, a test whose only misses are background misses
// (the same request as one of the set's background recordings) passes; one
// of its own misses beside them still fails it. A background miss made before
// the set's first test fails no set either.
func TestABackgroundMissFailsNoTestAndNoSet(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	poll := models.UnmatchedCall{Protocol: "Mongo", ActualSummary: "findAndModify ptw_endpoints", MatchPhase: models.MatchPhaseBody,
		Kind: models.MissExtraCall, Recorded: 1, Background: true}
	own := models.UnmatchedCall{Protocol: "Mongo", ActualSummary: "find users", MatchPhase: models.MatchPhaseBody, Kind: models.MissInTest}
	results := []models.TestResult{
		{TestCaseID: "only-background", Status: models.TestStatusPassed, FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{poll, poll}}},
		{TestCaseID: "own-miss", Status: models.TestStatusPassed, FailureInfo: models.FailureInfo{UnmatchedCalls: []models.UnmatchedCall{poll, own}}},
	}
	if failed := failTestsWithMisses(results); !reflect.DeepEqual(failed, []string{"own-miss"}) {
		t.Fatalf("failTestsWithMisses failed %v; want only the test with its own miss", failed)
	}
	if results[0].Status != models.TestStatusPassed || results[1].Status != models.TestStatusFailed {
		t.Fatalf("statuses %s, %s; want PASSED, FAILED", results[0].Status, results[1].Status)
	}
	if n := len(results[0].FailureInfo.UnmatchedCalls); n != 2 {
		t.Fatalf("the passing test lists %d background misses; want both kept, listed", n)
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
	if f := set.failing(); len(f) != 1 || f[0].Background || !f[0].BeforeSet {
		t.Fatalf("with KEPLOY_PROVEN=1, ownBefore fails the set (background does not): %+v", f)
	}
	if out := set.outside(true); len(out) != 1 || !out[0].Background {
		t.Fatalf("outside(true) = %+v; want only background BeforeSet call as notice", out)
	}
	set.take([]models.UnmatchedCall{bgLate, ownLate})
	if f := set.failing(); len(f) != 2 || f[0].Background || f[1].Background || !f[0].BeforeSet || !f[1].Late {
		t.Fatalf("with KEPLOY_PROVEN=1, failing = %+v; want ownBefore and ownLate (neither background)", f)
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

// The set's staging call names its background recordings, its mappings.yaml
// worker: and startup: mocks, and no per-test call does. A mock a
// worker-mock rule marked in the worker scope (models.WorkerRuleReason("jwks"))
// is not one: keploy test serves it to every test as a session mock
// (models.ServeAsSession), not as a background recording.
func TestTheStagingCallNamesTheSetsBackgroundRecordings(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	h.mocks.filtered = []*models.Mock{
		perTestMongoMock("poll-1"),
		perTestMongoMock("jwks-1"),
		perTestMongoMock("poll-2"),
		perTestMongoMock("boot-1"),
	}
	h.replayer.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
		Worker:  []models.MockEntry{{Name: "poll-1"}, {Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")}, {Name: "poll-2"}},
		Startup: []models.MockEntry{{Name: "boot-1"}},
	}}
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %q, want PASSED", status)
	}
	h.instr.mu.Lock()
	params := append([]models.MockFilterParams(nil), h.instr.allParams...)
	h.instr.mu.Unlock()
	staged := 0
	for _, p := range params {
		if !p.AfterTime.Equal(models.BaseTime) {
			if len(p.BackgroundMocks) != 0 {
				t.Fatalf("a per-test call named background recordings %v; they belong to the staging call", p.BackgroundMocks)
			}
			continue
		}
		staged++
		if want := []string{"poll-1", "poll-2", "boot-1"}; !reflect.DeepEqual(p.BackgroundMocks, want) {
			t.Fatalf("the staging call named %v; want %v", p.BackgroundMocks, want)
		}
		if want := []string{"boot-1"}; !reflect.DeepEqual(p.StartupMocks, want) {
			t.Fatalf("the staging call named plain startup mocks %v; want %v", p.StartupMocks, want)
		}
		if p.SessionCalls == nil || len(p.SessionCalls.Rules) != 0 {
			t.Fatalf("with no sessionCalls configured the staging call handed %+v; want empty non-nil DeclaredSessionCalls", p.SessionCalls)
		}
	}
	if staged != 1 {
		t.Fatalf("%d staging calls, want 1", staged)
	}
}

// A run's prune keeps the set's background recordings, consumed or not: no test
// owns one, so nothing else keeps it, and the next run reads a call's miss
// against it. Neither section's mock leaves, and a name of neither is not kept.
func TestThePruneKeepsTheSetsBackgroundRecordings(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	h.mocks.filtered = []*models.Mock{
		perTestMongoMock("poll-1"),
		perTestMongoMock("boot-1"),
	}
	h.replayer.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
		Worker:  []models.MockEntry{{Name: "poll-1"}},
		Startup: []models.MockEntry{{Name: "boot-1"}},
	}}
	h.replayer.config.Test.RemoveUnusedMocks = true
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %q, want PASSED", status)
	}
	if got := h.mocks.pruneCalls(); got != 1 {
		t.Fatalf("%d prunes, want 1", got)
	}
	kept := h.mocks.kept
	if _, ok := kept["poll-1"]; !ok {
		t.Fatalf("the prune's keep-set %v drops the worker: recording", kept)
	}
	if _, ok := kept["boot-1"]; !ok {
		t.Fatalf("the prune's keep-set %v drops the startup: recording", kept)
	}
	if len(kept) != 2 {
		t.Fatalf("the prune's keep-set %v holds more than the set's background recordings", kept)
	}
}

// A background recording a passing test consumed keeps what that run learned:
// keeping it does not replace its state.
func TestThePruneKeepsAConsumedBackgroundRecordingsState(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
		Worker: []models.MockEntry{{Name: "poll-1"}},
	}}
	h.replayer.hookImpl = prHooks{consumed: []models.MockState{{Name: "poll-1", ReqBodyNoise: map[string][]string{"filter.at": {}}}}}
	h.replayer.config.Test.RemoveUnusedMocks = true
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status %q, want PASSED", status)
	}
	if got := h.mocks.kept["poll-1"]; len(got.ReqBodyNoise) != 1 {
		t.Fatalf("the prune's keep-set holds %+v for the consumed recording; its learned noise is gone", got)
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
	r.exact = &exactPlan{worker: []models.MockEntry{{Name: "derived-bg-1"}}, stopsDerived: true}
	if all, _, derive := r.backgroundMocksOf(context.Background(), "s"); len(all) != 0 || !derive {
		t.Fatalf("stopsDerived with no mappings.yaml: all=%v derive=%v; want nil, true", all, derive)
	}
	rejected := &models.Mapping{
		Source:  models.MappingSourceKeployTest,
		Worker:  []models.MockEntry{{Name: "curated-timer", Rule: models.CuratedBackgroundRule}, {Name: "hand-worker"}},
		Startup: []models.MockEntry{{Name: "boot-startup"}, {Name: "test1-window-own"}},
	}
	rRejected := newReplayerWithMappingDB(&shMappingDB{prMappingDB: &prMappingDB{}, mapping: rejected})
	rRejected.exact = &exactPlan{
		owned:        map[string][]string{"test-1": {"test1-window-own"}},
		worker:       []models.MockEntry{{Name: "derived-bg-1"}},
		stopsDerived: true,
	}
	allRej, startupRej, deriveRej := rRejected.backgroundMocksOf(context.Background(), "s")
	wantAllRej := []string{"curated-timer", "hand-worker", "boot-startup"}
	if !reflect.DeepEqual(allRej, wantAllRej) || !reflect.DeepEqual(startupRej, []string{"boot-startup"}) || !deriveRej {
		t.Fatalf("stopsDerived with source:keploy-test mapping: all=%v startup=%v derive=%v; want %v, [boot-startup], true",
			allRej, startupRej, deriveRej, wantAllRej)
	}
	// Prune keep-set (backgroundMockNames) keeps explicit file worker/startup
	// entries without pinning unbounded derived outside-window mocks.
	if keep := rRejected.backgroundMockNames(context.Background(), "s"); !reflect.DeepEqual(keep, []string{"curated-timer", "hand-worker", "boot-startup"}) {
		t.Fatalf("backgroundMockNames on source:keploy-test = %v; want [curated-timer hand-worker boot-startup]", keep)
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
	t.Setenv(provenswitch.Env, "")
	if _, got, derive := r.backgroundMocksOf(ctx, "s"); got != nil || derive {
		t.Fatalf("switch off with explicit mappings.yaml: startup=%v derive=%v; want nil, false", got, derive)
	}
	if got := r.recordedSetShape(ctx, "s", nil).startup; got != nil {
		t.Fatalf("switch off: the staging call's shape names plain startup mocks %v", got)
	}
	t.Setenv(provenswitch.Env, "1")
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
		t.Setenv(provenswitch.Env, "")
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
	// With KEPLOY_PROVEN unset on an exact set (r.exact != nil), SessionCalls
	// still go to the agent; on a non-exact set (r.exact == nil, !instrument),
	// none are handed.
	t.Setenv(provenswitch.Env, "")
	if got := r.recordedSetShape(ctx, "s", nil).sessionCalls; got == nil || !reflect.DeepEqual(got.Rules, []models.SessionCallRule{rule}) {
		t.Fatalf("exact set with KEPLOY_PROVEN unset: the staging call's shape hands %+v; want %v", got, rule)
	}
	r.exact = nil
	if got := r.recordedSetShape(ctx, "s", nil).sessionCalls; got != nil {
		t.Fatalf("non-exact set: the staging call's shape hands %+v; want nil", got)
	}
}

// unreadableMappingDB is a mapping store whose mappings.yaml cannot be read.
type unreadableMappingDB struct{ *prMappingDB }

func (unreadableMappingDB) GetMapping(context.Context, string) (*models.Mapping, error) {
	return nil, errors.New("unreadable")
}

// End-to-end replay -> real agent (DiskMocks) -> real MockManager test: when
// mappings.yaml is absent and no exact plan is active, the replayer sets
// DeriveBackgroundFromWindows on the staging call, the agent derives outside-
// window recordings in two passes without retaining non-derived mocks, and the
// proxy's MockManager installs only those derived background recordings with
// their recorded spans. An explicit empty mappings.yaml seeds none.
func TestReplayWithoutMappingsYamlDerivesBackgroundRecordingsEndToEnd(t *testing.T) {
	mkAt := func(name string, ms int) *models.Mock {
		return &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    name,
			Kind:    models.HTTP2,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: attrAt(ms),
				ResTimestampMock: attrAt(ms + 1),
			},
		}
	}
	recording := []*models.Mock{
		mkAt("in-test-1", 1050),
		mkAt("poll-between", 1500),
		mkAt("in-test-2", 2050),
	}

	t.Run("no mappings.yaml derives outside-window background recordings", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.StrictMockWindow = true
		h.replayer.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil}
		h.replayer.mockDB = &allMocksDB{recording: recording}
		agent := newManagedAgent(t, h.instr)
		h.replayer.instrumentation = agent
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status %q, want PASSED", status)
		}
		got := agent.mm.BackgroundRecordings(models.HTTP2)
		if len(got) != 1 || got[0].Mock.Name != "poll-between" {
			t.Fatalf("MockManager.BackgroundRecordings(HTTP2) = %+v; want only poll-between", got)
		}
		if !got[0].From.Equal(attrAt(1050)) {
			t.Fatalf("derived poll-between From = %v; want %v (in-test-1)", got[0].From, attrAt(1050))
		}
	})

	t.Run("explicit empty mappings.yaml does not derive", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.StrictMockWindow = true
		h.replayer.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{}}
		h.replayer.mockDB = &allMocksDB{recording: recording}
		agent := newManagedAgent(t, h.instr)
		h.replayer.instrumentation = agent
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status %q, want PASSED", status)
		}
		if got := agent.mm.BackgroundRecordings(models.HTTP2); len(got) != 0 {
			t.Fatalf("explicit empty mappings.yaml seeded %+v; want none", got)
		}
	})
}

type allMocksDB struct {
	prMockDB
	recording []*models.Mock
}

func (m *allMocksDB) GetFilteredMocks(_ context.Context, _ string, _, _ time.Time, _, _ map[string]bool) ([]*models.Mock, error) {
	out := make([]*models.Mock, 0, len(m.recording))
	for _, mk := range m.recording {
		out = append(out, mk.DeepCopy())
	}
	return out, nil
}
