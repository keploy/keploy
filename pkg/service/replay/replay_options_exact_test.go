package replay

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	httpMatch "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestReplayOptions_WorkerRuleMockServesTest2ExactOnlyEndToEnd drives the real
// Replayer -> Agent -> MockManager -> HTTP MockOutgoing wire parser for a
// dual-listed record.workerMocks recording (GET /jwks listed under both test-1
// and worker:): test-1 AND test-2 both get HTTP 200 with the exact recorded
// body, a 1-byte-changed call (GET /jwks?v=2) is refused, and a message-delivery
// worker-rule mock fails closed (never reused in test-2).
func TestReplayOptions_WorkerRuleMockServesTest2ExactOnlyEndToEnd(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	jwksMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "jwks-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "HTTP_CLIENT", "lifetime": models.MetadataLifetimePerTest},
			ReqTimestampMock: t0.Add(1 * time.Second),
			ResTimestampMock: t0.Add(1100 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "/.well-known/jwks.json",
				Header:     map[string]string{"Host": "idp.internal", "Connection": "close"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"keys":[{"kid":"k1"}]}`,
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	kafkaDelivery := &models.Mock{
		Version: models.GetVersion(),
		Name:    "kafka-rule-del",
		Kind:    models.KAFKA,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: t0.Add(1200 * time.Millisecond),
			ResTimestampMock: t0.Add(1300 * time.Millisecond),
			GenericRequests: []models.Payload{{
				Message: []models.OutputBinary{{Data: `{"header":{"apiKey":1,"apiVersion":11}}`}},
			}},
			GenericResponses: []models.Payload{{
				Message: []models.OutputBinary{{Data: `{"body":{"errorCode":0,"topics":[{"partitions":[{"errorCode":0,"recordBatches":[{"records":[{"value":"msg-1"}]}]}]}]}}`}},
			}},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	if !models.IsMessageDelivery(kafkaDelivery) {
		t.Fatal("fixture error: kafka-rule-del must satisfy models.IsMessageDelivery")
	}
	own1 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "own-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: t0.Add(1500 * time.Millisecond),
			ResTimestampMock: t0.Add(1600 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://svc.internal/t1",
				Header:     map[string]string{"Host": "svc.internal"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "t1"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}

	h := newPartialRunHarness(t, 2, 0)
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestCases: []models.MappedTestCase{{
				ID: "test-1",
				Mocks: []models.MockEntry{
					{Name: "jwks-1"},
					{Name: "kafka-rule-del"},
					{Name: "own-1"},
				},
			}},
			Worker: []models.MockEntry{
				{Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")},
				{Name: "kafka-rule-del", Reason: models.WorkerRuleReason("kafka")},
			},
		},
	}
	mappings, workerScope, _, _, _, err := h.replayer.provenMappingsOf(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("provenMappingsOf: %v", err)
	}
	allMocks := []*models.Mock{jwksMock, kafkaDelivery, own1}
	plan := newExactPlanWithExcluded(mappings, workerScope, nil, allMocks)
	if !slices.Contains(plan.owned["test-1"], "kafka-rule-del") {
		t.Fatalf("test-1 owned %v must retain fail-closed message delivery kafka-rule-del", plan.owned["test-1"])
	}
	if slices.Contains(plan.owned["test-1"], "jwks-1") {
		t.Fatalf("test-1 owned %v must not trap reusable jwks-1", plan.owned["test-1"])
	}
	if len(plan.staged()) != 1 || plan.staged()[0].Name != "jwks-1" {
		t.Fatalf("staged worker = %+v; want only [jwks-1]", plan.staged())
	}

	// Wire real Agent + MockManager via newExactManagedAgent and stage via UpdateMockParams.
	ag := newExactManagedAgent(t, h.instr)
	if err := ag.MockOutgoing(ctx, models.OutgoingOptions{StartsTestSet: true}); err != nil {
		t.Fatalf("MockOutgoing: %v", err)
	}
	if err := ag.StoreMocks(ctx, allMocks, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}
	if err := ag.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		UseMappingBased:        true,
		Exact: &models.ExactServing{
			Stage:  true,
			Pool:   plan.pool,
			Worker: plan.staged(),
		},
	}); err != nil {
		t.Fatalf("stage UpdateMockParams: %v", err)
	}

	httpInt := httpMatch.New(zap.NewNop())
	callHTTP := func(rawPath string) (int, string, error) {
		cConn, sConn := net.Pipe()
		defer func() { _ = cConn.Close() }()
		done := make(chan error, 1)
		go func() {
			defer func() { _ = sConn.Close() }()
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			done <- httpInt.MockOutgoing(callCtx, sConn, &models.ConditionalDstCfg{Addr: "idp.internal:80", Port: 80}, ag.mm, models.OutgoingOptions{})
		}()
		rawReq := "GET " + rawPath + " HTTP/1.1\r\nHost: idp.internal\r\nConnection: close\r\n\r\n"
		if _, werr := io.WriteString(cConn, rawReq); werr != nil {
			return 0, "", werr
		}
		_ = cConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, rerr := http.ReadResponse(bufio.NewReader(cConn), nil)
		if rerr != nil {
			_ = cConn.Close()
			<-done
			return 0, "", rerr
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = cConn.Close()
		<-done
		return resp.StatusCode, string(body), nil
	}

	// test-1 opens -> GET /.well-known/jwks.json answers 200; 1-byte-changed call misses (not 200).
	if err := ag.UpdateMockParams(ctx, models.MockFilterParams{
		OpenTestID: "test-1",
		Exact:      &models.ExactServing{Test: "test-1", Owned: plan.owned["test-1"]},
	}); err != nil {
		t.Fatalf("open test-1: %v", err)
	}
	if code, body, cerr := callHTTP("/.well-known/jwks.json"); cerr != nil || code != 200 || !strings.Contains(body, `"kid":"k1"`) {
		t.Fatalf("test-1 GET /jwks: code=%d body=%q err=%v; want 200 with k1", code, body, cerr)
	}
	if code, body, cerr := callHTTP("/.well-known/jwks.json?v=2"); cerr == nil && code == 200 {
		t.Fatalf("test-1 drifted GET /jwks?v=2 wrongly answered 200: %q", body)
	}
	if !ag.mm.DeleteFilteredMock(*kafkaDelivery) {
		t.Fatalf("test-1 DeleteFilteredMock(kafka-rule-del) returned false")
	}

	// Back to pool, then test-2 opens (owns nothing) -> GET /.well-known/jwks.json STILL answers 200!
	if err := ag.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}); err != nil {
		t.Fatalf("pool after test-1: %v", err)
	}
	if err := ag.UpdateMockParams(ctx, models.MockFilterParams{
		OpenTestID: "test-2",
		Exact:      &models.ExactServing{Test: "test-2"},
	}); err != nil {
		t.Fatalf("open test-2: %v", err)
	}
	if code, body, cerr := callHTTP("/.well-known/jwks.json"); cerr != nil || code != 200 || !strings.Contains(body, `"kid":"k1"`) {
		t.Fatalf("test-2 GET /jwks: code=%d body=%q err=%v; want 200 with k1 reused across tests", code, body, cerr)
	}
	if code, body, cerr := callHTTP("/.well-known/jwks.json?v=2"); cerr == nil && code == 200 {
		t.Fatalf("test-2 drifted GET /jwks?v=2 wrongly answered 200: %q", body)
	}
	f2, err := ag.mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("test-2 GetFilteredMocks: %v", err)
	}
	for _, m := range f2 {
		if m != nil && m.Name == "kafka-rule-del" {
			t.Fatalf("test-2 wrongly sees message delivery kafka-rule-del")
		}
	}
}

// TestReplayOptions_NoProvenLogsWhenSwitchUnset verifies that users who leave
// the staging switch unset receive zero switch-name log lines from s12Serves,
// windowOwnershipOf, or noteOwnsNothing.
func TestReplayOptions_NoProvenLogsWhenSwitchUnset(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	core, logs := observer.New(zap.InfoLevel)
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.logger = zap.New(core)
	pinWindows(h)
	// No mocks at all -> triggers s12Serves (unmarked), windowOwnershipOf (no
	// mappings.yaml), AND noteOwnsNothing (ownsTestMocks=false).
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, provenswitch.Env) {
			t.Fatalf("unexpected %s log line with switch unset: %q", provenswitch.Env, entry.Message)
		}
	}
}

// TestReplayOptions_SourceKeployTestKeepsCuratedAndHandWorkerInRunTestSet
// verifies end-to-end through RunTestSet that a mappings.yaml written by
// keploy test (source: keploy-test) rejects its test entries (falling back to
// test windows) while keeping its curated and hand-added worker: entries plus
// derived outside-window background mocks in both the staging BackgroundMocks
// and exactPlan.Worker (never trapped in a test window's owned list).
func TestReplayOptions_SourceKeployTestKeepsCuratedAndHandWorkerInRunTestSet(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	curatedTimer := &models.Mock{
		Name: "curated-timer",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: attrAt(1010), // inside test-1's window
			ResTimestampMock: attrAt(1020),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://cfg/poll"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	handBg := httpAt("hand-bg", 1030)   // inside test-1's window, hand-added to worker:
	outsideBg := httpAt("outside", 500) // outside all test windows -> derived
	own1 := httpAt("own-1", 1040)       // inside test-1's window, mistakenly listed in startup:
	h.mocks.filtered = []*models.Mock{outsideBg, curatedTimer, handBg, own1}
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			Source: models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				// Stale/wrong test entry that must be rejected in favour of windows.
				{ID: "test-2", Mocks: []models.MockEntry{{Name: "own-1"}}},
			},
			Worker: []models.MockEntry{
				{Name: "curated-timer", Rule: models.CuratedBackgroundRule},
				{Name: "hand-bg"},
			},
			Startup: []models.MockEntry{
				{Name: "own-1"},
			},
		},
	}
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	h.instr.mu.Lock()
	params := append([]models.MockFilterParams(nil), h.instr.allParams...)
	h.instr.mu.Unlock()
	var staged *models.MockFilterParams
	var test1Owned, test2Owned []string
	for i := range params {
		p := &params[i]
		if p.Exact != nil && p.Exact.Stage {
			staged = p
		}
		if p.Exact != nil && p.Exact.Test == "test-1" {
			test1Owned = append(test1Owned, p.Exact.Owned...)
		}
		if p.Exact != nil && p.Exact.Test == "test-2" {
			test2Owned = append(test2Owned, p.Exact.Owned...)
		}
	}
	if staged == nil {
		t.Fatal("missing exact staging call")
	}
	// Stale test-2 mapping rejected: own-1 belongs to test-1 from its window.
	if !slices.Contains(test1Owned, "own-1") || slices.Contains(test2Owned, "own-1") {
		t.Fatalf("window ownership wrong: test1=%v test2=%v (want own-1 in test-1 only)", test1Owned, test2Owned)
	}
	// curated-timer and hand-bg must stay in exact worker scope, never trapped in test-1.
	for _, wantWorker := range []string{"curated-timer", "hand-bg"} {
		if slices.Contains(test1Owned, wantWorker) {
			t.Fatalf("%s must stay in worker scope, not trapped in test-1=%v", wantWorker, test1Owned)
		}
		var inExactWorker bool
		for _, w := range staged.Exact.Worker {
			if w.Name == wantWorker {
				inExactWorker = true
				break
			}
		}
		if !inExactWorker {
			t.Fatalf("staged.Exact.Worker = %+v; missing %q", staged.Exact.Worker, wantWorker)
		}
	}
	// BackgroundMocks keeps only explicit file entries (curated-timer, hand-bg)
	// while outside-window recordings are derived by the agent under its cap
	// (DeriveBackgroundFromWindows + AppendDerivedBackground), and window-owned
	// own-1 is excluded.
	for _, wantBg := range []string{"curated-timer", "hand-bg"} {
		if !slices.Contains(staged.BackgroundMocks, wantBg) {
			t.Fatalf("staged.BackgroundMocks = %v; missing %q", staged.BackgroundMocks, wantBg)
		}
	}
	if slices.Contains(staged.BackgroundMocks, "outside") {
		t.Fatalf("staged.BackgroundMocks = %v must not inline derived outside-window mocks", staged.BackgroundMocks)
	}
	if !staged.DeriveBackgroundFromWindows || !staged.AppendDerivedBackground {
		t.Fatalf("staged derive flags = (%v, %v); want (true, true)", staged.DeriveBackgroundFromWindows, staged.AppendDerivedBackground)
	}
	if slices.Contains(staged.BackgroundMocks, "own-1") {
		t.Fatalf("staged.BackgroundMocks = %v wrongly includes window-owned own-1", staged.BackgroundMocks)
	}
}

type pruningMockDB struct {
	*prMockDB
}

func (m *pruningMockDB) GetFilteredMocks(ctx context.Context, testSetID string, after, before time.Time, mocksThatHaveMappings, mocksWeNeed map[string]bool) ([]*models.Mock, error) {
	all, err := m.prMockDB.GetFilteredMocks(ctx, testSetID, after, before, mocksThatHaveMappings, mocksWeNeed)
	if err != nil {
		return nil, err
	}
	kept := make([]*models.Mock, 0, len(all))
	for _, mk := range all {
		if mocksThatHaveMappings[mk.Name] && !mocksWeNeed[mk.Name] {
			continue
		}
		kept = append(kept, mk)
	}
	return kept, nil
}

// TestReplayOptions_SelectedTestsKeepsDualListedWorkerAndCuratedMocks verifies
// that --selected-tests test-2 does not prune dual-listed record.workerMocks
// or curated-background recordings that mappings.yaml also lists under test-1.
func TestReplayOptions_SelectedTestsKeepsDualListedWorkerAndCuratedMocks(t *testing.T) {
	setSwitch(t, false)
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	h.replayer.config.Test.SelectedTests = map[string][]string{"test-set-0": {"test-2"}}

	jwks := httpAt("jwks-1", 1010)
	curated := &models.Mock{
		Name: "curated-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: attrAt(1015),
			ResTimestampMock: attrAt(1020),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://cfg/read"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	own1 := httpAt("own-1", 1030)
	own2 := httpAt("own-2", 2010)
	h.mocks.filtered = []*models.Mock{jwks, curated, own1, own2}
	h.replayer.mockDB = &pruningMockDB{prMockDB: h.mocks}
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: []models.MockEntry{{Name: "jwks-1"}, {Name: "curated-1"}, {Name: "own-1"}}},
				{ID: "test-2", Mocks: []models.MockEntry{{Name: "own-2"}}},
			},
			Worker: []models.MockEntry{
				{Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")},
				{Name: "curated-1", Rule: models.CuratedBackgroundRule},
			},
		},
	}
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	h.instr.mu.Lock()
	params := append([]models.MockFilterParams(nil), h.instr.allParams...)
	h.instr.mu.Unlock()
	var staged *models.MockFilterParams
	for i := range params {
		if params[i].Exact != nil && params[i].Exact.Stage {
			staged = &params[i]
		}
	}
	if staged == nil {
		t.Fatal("missing exact staging call")
	}
	var gotWorker []string
	for _, w := range staged.Exact.Worker {
		gotWorker = append(gotWorker, w.Name)
	}
	for _, want := range []string{"jwks-1", "curated-1"} {
		if !slices.Contains(gotWorker, want) {
			t.Fatalf("staged worker = %v; --selected-tests test-2 pruned dual-listed %q", gotWorker, want)
		}
	}
}

// TestReplayOptions_DeclaredSessionCallsAndStartupMocksFollowPerSetExact verifies
// that recordedSetShape hands DeclaredSessionCalls and plain StartupMocks based
// on the per-set exact decision (even with the staging switch unset) and omits
// both on non-exact sets.
func TestReplayOptions_DeclaredSessionCallsAndStartupMocksFollowPerSetExact(t *testing.T) {
	setSwitch(t, false)
	models.SetSessionCalls([]models.SessionCallRule{{Host: "idp.internal", Path: "/.well-known/jwks.json"}})
	t.Cleanup(func() { models.SetSessionCalls(nil) })

	db := &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			Startup: []models.MockEntry{{Name: "boot-1"}},
		},
	}
	rExact := newReplayerWithMappingDB(db)
	rExact.exact = &exactPlan{}
	shapeExact := rExact.recordedSetShape(context.Background(), "s", nil)
	if shapeExact.sessionCalls == nil || len(shapeExact.sessionCalls.Rules) != 1 || shapeExact.sessionCalls.Rules[0].Host != "idp.internal" {
		t.Fatalf("exact set sessionCalls = %+v; want idp.internal with the staging switch unset", shapeExact.sessionCalls)
	}
	if !slices.Equal(shapeExact.startup, []string{"boot-1"}) {
		t.Fatalf("exact set startup = %v; want [boot-1]", shapeExact.startup)
	}

	rLegacy := newReplayerWithMappingDB(db)
	shapeLegacy := rLegacy.recordedSetShape(context.Background(), "s", nil)
	if shapeLegacy.sessionCalls != nil {
		t.Fatalf("non-exact set sessionCalls = %+v; want nil", shapeLegacy.sessionCalls)
	}
	if shapeLegacy.startup != nil {
		t.Fatalf("non-exact set startup = %v; want nil", shapeLegacy.startup)
	}
}

type updateCapturingMockDB struct {
	*prMockDB
	updatedConsumed map[string]models.MockState
	updateCalls     int
}

func (m *updateCapturingMockDB) UpdateMocks(_ context.Context, _ string, mockNames map[string]models.MockState, _, _ time.Time) error {
	m.updateCalls++
	m.updatedConsumed = make(map[string]models.MockState, len(mockNames))
	for k, v := range mockNames {
		m.updatedConsumed[k] = v
	}
	return nil
}

// TestReplayOptions_DisableMappingRemoveUnusedMocksPreservesMappingBackground
// verifies that --disable-mapping combined with --remove-unused-mocks still
// preserves unconsumed mappings.yaml worker: (curated-background, hand-added,
// worker-rule) and post-cutoff startup: mocks from deletion.
func TestReplayOptions_DisableMappingRemoveUnusedMocksPreservesMappingBackground(t *testing.T) {
	setSwitch(t, false)
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	h.replayer.config.DisableMapping = true
	h.replayer.config.Test.RemoveUnusedMocks = true

	curatedPoll := httpAt("curated-poll-1", 2010)
	handBg := httpAt("hand-bg-1", 2020)
	workerRule := httpAt("rule-bg-1", 2030)
	postStartup := httpAt("startup-post-1", 2040)
	h.mocks.filtered = []*models.Mock{curatedPoll, handBg, workerRule, postStartup}
	capDB := &updateCapturingMockDB{prMockDB: h.mocks}
	h.replayer.mockDB = capDB
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			Worker: []models.MockEntry{
				{Name: "curated-poll-1", Rule: models.CuratedBackgroundRule},
				{Name: "hand-bg-1"},
				{Name: "rule-bg-1", Reason: models.WorkerRuleReason("jwks")},
			},
			Startup: []models.MockEntry{
				{Name: "startup-post-1"},
			},
		},
	}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	if capDB.updateCalls != 1 {
		t.Fatalf("UpdateMocks called %d times; want 1", capDB.updateCalls)
	}
	for _, wantKeep := range []string{"curated-poll-1", "hand-bg-1", "rule-bg-1", "startup-post-1"} {
		if _, ok := capDB.updatedConsumed[wantKeep]; !ok {
			t.Fatalf("UpdateMocks keep-set %v dropped %q under --disable-mapping --remove-unused-mocks", capDB.updatedConsumed, wantKeep)
		}
	}
}

// TestReplayOptions_UnreadableOrMissingMappingDoesNotArmDepAssertionWhenSwitchUnset
// verifies that with the staging switch unset and --assert-dependencies enabled,
// a missing, unreadable, or disabled mappings.yaml does not arm per-test
// dependency assertions on window guesses: tests still pass and an
// inert-assertion warning is emitted once.
func TestReplayOptions_UnreadableOrMissingMappingDoesNotArmDepAssertionWhenSwitchUnset(t *testing.T) {
	for _, tc := range []struct {
		name           string
		db             MappingDB
		disableMapping bool
	}{
		{name: "missing", db: &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil}},
		{name: "unreadable", db: unreadableMappingDB{&prMappingDB{}}},
		{
			name:           "disableMapping",
			disableMapping: true,
			db: &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					Source: models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: "test-1", Mocks: []models.MockEntry{{Name: "window-mock-1"}}},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setSwitch(t, false)
			core, logs := observer.New(zap.WarnLevel)
			h := newPartialRunHarness(t, 1, 0)
			h.replayer.logger = zap.New(core)
			h.replayer.config.Test.AssertDependencies = true
			h.replayer.config.DisableMapping = tc.disableMapping
			pinWindows(h)

			// An unconsumed per-test mock recorded inside test-1's window would
			// fail test-1 under --assert-dependencies if depAssertionValid were
			// armed on window-derived guesses.
			unconsumed := httpAt("window-mock-1", 1025)
			unconsumed.TestModeInfo.Lifetime = models.LifetimePerTest
			unconsumed.TestModeInfo.LifetimeDerived = true
			h.mocks.filtered = []*models.Mock{unconsumed}
			h.replayer.mappingDB = tc.db

			if status := h.run(t); status != models.TestSetStatusPassed {
				t.Fatalf("%s mappings.yaml with --assert-dependencies: status = %q; want PASSED", tc.name, status)
			}
			if len(h.report.results) != 1 || h.report.results[0].Status != models.TestStatusPassed {
				t.Fatalf("%s mappings.yaml result = %+v; want 1 PASSED test", tc.name, h.report.results)
			}
			var inertWarns int
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, "assert-dependencies") || strings.Contains(entry.Message, "dependency assertion") {
					inertWarns++
				}
			}
			if inertWarns != 1 {
				t.Fatalf("%s mappings.yaml emitted %d inert-assertion warnings; want 1 (logs=%v)", tc.name, inertWarns, logs.All())
			}
		})
	}
}

// TestReplayOptions_AssertDependenciesArmedForKeployTestMapping verifies that
// on a set whose mappings.yaml was written by 'keploy test', --assert-dependencies
// stays armed against the file's own tests: lists (matching v3.8.9) while
// serving still uses recorded windows:
//   - unconsumed listed mock -> FAILED;
//   - every listed mock consumed -> PASSED;
//   - run 1 creates source: keploy test mappings.yaml, run 2 with
//     --assert-dependencies drops a listed call -> FAILED.
func TestReplayOptions_AssertDependenciesArmedForKeployTestMapping(t *testing.T) {
	t.Run("source-keploy-test-unconsumed-fails", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.AssertDependencies = true
		pinWindows(h)

		unconsumed := httpAt("window-mock-1", 1025)
		unconsumed.TestModeInfo.Lifetime = models.LifetimePerTest
		unconsumed.TestModeInfo.LifetimeDerived = true
		h.mocks.filtered = []*models.Mock{unconsumed}
		h.replayer.mappingDB = &roundTripMappingDB{
			shMappingDB: &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					Source: models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: "test-1", Mocks: []models.MockEntry{{Name: "window-mock-1", Kind: string(models.HTTP)}}},
					},
				},
			},
		}

		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("source: keploy test with unconsumed listed mock: status = %q; want FAILED", status)
		}
		if len(h.report.results) != 1 || h.report.results[0].Status != models.TestStatusFailed {
			t.Fatalf("result = %+v; want 1 FAILED test", h.report.results)
		}
	})

	t.Run("source-keploy-test-uses-file-tests-list-not-window-list", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.AssertDependencies = true
		pinWindows(h)

		// Mock timestamp (500) is outside test-1's window [1000,1100], so
		// window ownership puts it outside test-1, while the file's tests:
		// section lists it under test-1. --assert-dependencies must assert
		// against the file's own tests: list (matching v3.8.9).
		fileListed := httpAt("file-listed-outside-window", 500)
		fileListed.TestModeInfo.Lifetime = models.LifetimePerTest
		fileListed.TestModeInfo.LifetimeDerived = true
		h.mocks.filtered = []*models.Mock{fileListed}
		h.replayer.mappingDB = &roundTripMappingDB{
			shMappingDB: &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					Source: models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: "test-1", Mocks: []models.MockEntry{{Name: "file-listed-outside-window", Kind: string(models.HTTP)}}},
					},
				},
			},
		}

		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("source: keploy test file-listed unconsumed mock: status = %q; want FAILED", status)
		}
		if len(h.report.results) != 1 || h.report.results[0].Status != models.TestStatusFailed {
			t.Fatalf("result = %+v; want 1 FAILED test", h.report.results)
		}
	})

	t.Run("source-keploy-test-every-listed-mock-used-passes", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.config.Test.AssertDependencies = true
		pinWindows(h)

		used := httpAt("window-mock-1", 1025)
		used.TestModeInfo.Lifetime = models.LifetimePerTest
		used.TestModeInfo.LifetimeDerived = true
		h.mocks.filtered = []*models.Mock{used}
		h.replayer.mappingDB = &roundTripMappingDB{
			shMappingDB: &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					Source: models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: "test-1", Mocks: []models.MockEntry{{Name: "window-mock-1", Kind: string(models.HTTP)}}},
					},
				},
			},
		}
		var calls int
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				calls++
				if calls == 2 {
					return []models.MockState{{Name: "window-mock-1", Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true}}
				}
				return nil
			},
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("source: keploy test with every listed mock used: status = %q; want PASSED", status)
		}
		if len(h.report.results) != 1 || h.report.results[0].Status != models.TestStatusPassed {
			t.Fatalf("result = %+v; want 1 PASSED test", h.report.results)
		}
	})

	t.Run("two-run-write-keploy-test-then-assert-drops-call-fails", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		m := httpAt("window-mock-1", 1025)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		h.mocks.filtered = []*models.Mock{m}
		store := &roundTripMappingDB{shMappingDB: &shMappingDB{prMappingDB: &prMappingDB{}}}
		h.replayer.mappingDB = store

		// Run 1: default keploy test consumes window-mock-1 and creates
		// mappings.yaml with source: keploy test.
		var run1Calls int
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				run1Calls++
				if run1Calls == 2 {
					return []models.MockState{{Name: "window-mock-1", Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true}}
				}
				return nil
			},
		}
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("run 1 status = %q; want PASSED", status)
		}
		if store.mapping == nil || store.mapping.Source != models.MappingSourceKeployTest {
			t.Fatalf("run 1 did not write source: keploy test mapping; got %+v", store.mapping)
		}

		// Run 2: --assert-dependencies with the written file; app drops the call.
		h.replayer.config.Test.AssertDependencies = true
		h.replayer.hookImpl = prHooks{}
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("run 2 with --assert-dependencies and dropped call: status = %q; want FAILED", status)
		}
	})
}

type roundTripMappingDB struct {
	*shMappingDB
}

func (db *roundTripMappingDB) Insert(ctx context.Context, mapping *models.Mapping) error {
	db.mapping = mapping
	return db.prMappingDB.Insert(ctx, mapping)
}

func (db *roundTripMappingDB) Exists(context.Context, string) (bool, error) {
	return db.mapping != nil, nil
}

func (db *roundTripMappingDB) Get(_ context.Context, _ string) (map[string][]models.MockEntry, bool, error) {
	if db.mapping == nil {
		return nil, false, nil
	}
	out := make(map[string][]models.MockEntry, len(db.mapping.TestCases))
	for _, tc := range db.mapping.TestCases {
		out[tc.ID] = tc.Mocks
	}
	return out, len(out) > 0, nil
}

// TestReplayOptions_RemoveUnusedMocksPreservesDualListedPlainWorkerEntry
// verifies that --remove-unused-mocks keeps every worker: and startup: name
// written in mappings.yaml even when a test also lists a plain worker entry
// under tests: (and the entry goes unconsumed during the passing run).
func TestReplayOptions_RemoveUnusedMocksPreservesDualListedPlainWorkerEntry(t *testing.T) {
	setSwitch(t, false)
	h := newPartialRunHarness(t, 2, 0)
	pinWindows(h)
	h.replayer.config.Test.RemoveUnusedMocks = true

	dualWorker := httpAt("plain-worker-dual", 1025)
	dualWorker.TestModeInfo.Lifetime = models.LifetimePerTest
	dualWorker.TestModeInfo.LifetimeDerived = true
	postStartup := httpAt("startup-dual", 2040)
	h.mocks.filtered = []*models.Mock{dualWorker, postStartup}
	capDB := &updateCapturingMockDB{prMockDB: h.mocks}
	h.replayer.mockDB = capDB
	h.replayer.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: []models.MockEntry{{Name: "plain-worker-dual"}}},
				{ID: "test-2"},
			},
			Worker: []models.MockEntry{
				{Name: "plain-worker-dual"},
			},
			Startup: []models.MockEntry{
				{Name: "startup-dual"},
			},
		},
	}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	if capDB.updateCalls != 1 {
		t.Fatalf("UpdateMocks called %d times; want 1", capDB.updateCalls)
	}
	for _, wantKeep := range []string{"plain-worker-dual", "startup-dual"} {
		if _, ok := capDB.updatedConsumed[wantKeep]; !ok {
			t.Fatalf("UpdateMocks keep-set %v dropped %q", capDB.updatedConsumed, wantKeep)
		}
	}

	// Unreadable mappings.yaml must fail closed and skip pruning (0 deletions)
	// rather than dropping unverified worker:/startup: entries.
	t.Run("unreadable-mapping-skips-prune", func(t *testing.T) {
		setSwitch(t, false)
		hErr := newPartialRunHarness(t, 1, 0)
		hErr.replayer.config.Test.RemoveUnusedMocks = true
		pinWindows(hErr)
		capErrDB := &updateCapturingMockDB{prMockDB: hErr.mocks}
		hErr.replayer.mockDB = capErrDB
		hErr.replayer.mappingDB = unreadableMappingDB{&prMappingDB{}}
		hErr.mocks.filtered = []*models.Mock{httpAt("kept-on-read-err", 1025)}
		if status := hErr.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q; want PASSED", status)
		}
		if capErrDB.updateCalls != 0 {
			t.Fatalf("UpdateMocks called %d times on unreadable mappings.yaml; want 0 (fail closed)", capErrDB.updateCalls)
		}
	})
}

// TestReplayOptions_WorkerOnlyMappingsKeepsWorkerAndCuratedEntries verifies
// that a mappings.yaml with only worker: entries (no tests:) keeps its
// worker-rule and curated-background entries while still omitting drift moves.
func TestReplayOptions_WorkerOnlyMappingsKeepsWorkerAndCuratedEntries(t *testing.T) {
	r := newReplayerWithMappingDB(&shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			Worker: []models.MockEntry{
				{Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")},
				{Name: "curated-1", Rule: models.CuratedBackgroundRule},
				{Name: "hand-plain"},
				{Name: "drift-move-1", Drift: true, Owner: "test-1"},
				{Name: "owner-only", Owner: "test-1"},
			},
		},
	})
	_, worker, _, _, _, err := r.provenMappingsOf(context.Background(), "set-1")
	if err != nil {
		t.Fatalf("provenMappingsOf: %v", err)
	}
	got := make([]string, 0, len(worker))
	for _, e := range worker {
		got = append(got, e.Name)
	}
	want := []string{"jwks-1", "curated-1", "hand-plain"}
	if !slices.Equal(got, want) {
		t.Fatalf("worker-only mappings.yaml worker = %v; want %v (drift/owned moves must be omitted)", got, want)
	}
}

// TestReplayOptions_HandEditedKeployTestMappingLogsOnePlainWarning verifies
// that when a user hand-edits tests: in a source: keploy test mappings.yaml so
// it disagrees with the recorded test windows, keploy logs one plain warning
// per set explaining that tests: was not used for serving ownership and how to
// make hand edits count.
func TestReplayOptions_HandEditedKeployTestMappingLogsOnePlainWarning(t *testing.T) {
	setSwitch(t, false)
	core, logs := observer.New(zap.WarnLevel)
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.logger = zap.New(core)
	pinWindows(h)

	mInTest1 := httpAt("mock-in-t1", 1025)
	mInTest1.TestModeInfo.Lifetime = models.LifetimePerTest
	mInTest1.TestModeInfo.LifetimeDerived = true
	h.mocks.filtered = []*models.Mock{mInTest1}
	// Hand-edited: user moved mock-in-t1 from test-1 to test-2 while leaving
	// source: keploy test intact.
	h.replayer.mappingDB = &roundTripMappingDB{
		shMappingDB: &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				Source: models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: "test-1"},
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-in-t1"}}},
				},
			},
		},
	}

	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("status = %q; want PASSED", status)
	}
	var editWarns int
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "hand edits in its tests:") && strings.Contains(entry.Message, "source: keploy test") {
			editWarns++
		}
	}
	if editWarns != 1 {
		t.Fatalf("emitted %d hand-edit warnings; want 1 (logs=%v)", editWarns, logs.All())
	}

	// Negative check: when source: keploy test matches recorded windows, stay silent.
	t.Run("matching-keploy-test-stays-silent", func(t *testing.T) {
		setSwitch(t, false)
		coreMatch, logsMatch := observer.New(zap.WarnLevel)
		hMatch := newPartialRunHarness(t, 2, 0)
		hMatch.replayer.logger = zap.New(coreMatch)
		pinWindows(hMatch)
		mMatch := httpAt("mock-in-t1", 1025)
		mMatch.TestModeInfo.Lifetime = models.LifetimePerTest
		mMatch.TestModeInfo.LifetimeDerived = true
		hMatch.mocks.filtered = []*models.Mock{mMatch}
		hMatch.replayer.mappingDB = &roundTripMappingDB{
			shMappingDB: &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					Source: models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-in-t1"}}},
						{ID: "test-2"},
					},
				},
			},
		}
		if status := hMatch.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q; want PASSED", status)
		}
		for _, entry := range logsMatch.All() {
			if strings.Contains(entry.Message, "hand edits in its tests:") {
				t.Fatalf("unexpected hand-edit warning when file matches windows: %s", entry.Message)
			}
		}
	})
}
