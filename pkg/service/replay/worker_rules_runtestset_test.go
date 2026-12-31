package replay

import (
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// keploy test hands the agent the mocks a set's worker-mock rules marked (worker-scope
// entries keploy record marked models.WorkerRuleReason("jwks")) in the session
// pool, so whichever test reaches a cold process is answered by them; the
// test's other mocks stay in the per-test pool, and a worker entry without
// the mark is left where its test put it.
func TestRunTestSetStoresTheWorkerMocksAsSessionMocks(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		name := "the timestamp path"
		if mapped {
			name = "the mapping path"
		}
		t.Run(name, func(t *testing.T) { runStoresTheWorkerMocksAsSessionMocks(t, mapped) })
	}
}

func runStoresTheWorkerMocksAsSessionMocks(t *testing.T, mapped bool) {
	t.Setenv(provenswitch.Env, "")
	h := newPartialRunHarness(t, 2, 0)
	if mapped {
		h.mappings.onDisk = map[string][]models.MockEntry{"test-1": {{Name: "jwks-1"}, {Name: "own-1"}, {Name: "poll-1"}}}
	}
	perTest := func(name string) *models.Mock {
		return &models.Mock{Name: name, Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://idp/" + name}, HTTPResp: &models.HTTPResp{StatusCode: 200}},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true}}
	}
	h.mocks.filtered = []*models.Mock{perTest("jwks-1"), perTest("own-1"), perTest("poll-1")}
	h.replayer.mappingDB = &shMappingDB{prMappingDB: h.mappings, mapping: &models.Mapping{
		TestCases: []models.MappedTestCase{{ID: "test-1", Mocks: []models.MockEntry{{Name: "jwks-1"}, {Name: "own-1"}, {Name: "poll-1"}}}},
		Worker:    []models.MockEntry{{Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")}, {Name: "poll-1"}},
	}}
	h.run(t)

	h.instr.mu.Lock()
	filtered, unfiltered := h.instr.storedFiltered, h.instr.storedUnfiltered
	params := append([]models.MockFilterParams(nil), h.instr.allParams...)
	h.instr.mu.Unlock()
	// Under exact serving, non-delivery record.workerMocks entries are handed
	// to the exact view as reusable worker recordings even when a test also
	// lists them (and are not trapped in test-1's single-shot owned list), so
	// test-2 reaching a cold worker is answered on exact match too.
	if len(unfiltered) != 0 {
		t.Fatalf("session pool %v: want empty under exact serving", names(unfiltered))
	}
	if got := names(filtered); len(got) != 3 {
		t.Fatalf("per-test pool %v; want all 3 recorded mocks [jwks-1 own-1 poll-1]", got)
	}
	var stagedWorker []models.MockEntry
	var test1Owned []string
	for _, p := range params {
		if p.Exact != nil && p.Exact.Stage {
			stagedWorker = append(stagedWorker, p.Exact.Worker...)
		}
		if p.Exact != nil && p.Exact.Test == "test-1" {
			test1Owned = append(test1Owned, p.Exact.Owned...)
		}
	}
	var jwksEntry *models.MockEntry
	for i := range stagedWorker {
		if stagedWorker[i].Name == "jwks-1" {
			jwksEntry = &stagedWorker[i]
			break
		}
	}
	if jwksEntry == nil || !models.IsWorkerRuleEntry(*jwksEntry) || !jwksEntry.Optional || jwksEntry.Place != "" {
		t.Fatalf("exact staging worker %+v: want jwks-1 staged as optional reusable worker-rule entry with empty Place", stagedWorker)
	}
	if slices.Contains(test1Owned, "jwks-1") {
		t.Fatalf("exact test-1 owned %v: jwks-1 must be served via reusable worker scope, not trapped in test-1 owned", test1Owned)
	}
	if !slices.Contains(test1Owned, "own-1") || !slices.Contains(test1Owned, "poll-1") {
		t.Fatalf("exact test-1 owned %v: want own-1 and plain poll-1 owned by test-1", test1Owned)
	}
}

// TestRunTestSetCuratedBackgroundFailClosed verifies that RunTestSet promotes
// only read-only, non-delivery curated-background mocks to the session pool
// (with IsSessionMapped set), while failing closed on unmarked writes (e.g.
// HTTP POST) and broker message deliveries (e.g. Kafka Fetch with records) so
// they remain per-test in the filtered pool.
func TestRunTestSetCuratedBackgroundFailClosed(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		name := "the timestamp path"
		if mapped {
			name = "the mapping path"
		}
		t.Run(name, func(t *testing.T) { runCuratedBackgroundFailClosed(t, mapped) })
	}
}

func runCuratedBackgroundFailClosed(t *testing.T, mapped bool) {
	t.Setenv(provenswitch.Env, "")
	h := newPartialRunHarness(t, 2, 0)
	if mapped {
		h.mappings.onDisk = map[string][]models.MockEntry{
			"test-1": {
				{Name: "curated-get-1"},
				{Name: "curated-post-1"},
				{Name: "curated-kafka-fetch-1"},
				{Name: "own-1"},
			},
		}
	}
	roCurated := &models.Mock{
		Name: "curated-get-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://cfg/flags"},
			HTTPResp: &models.HTTPResp{StatusCode: 200},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	writeCurated := &models.Mock{
		Name: "curated-post-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &models.HTTPReq{Method: models.Method("POST"), URL: "http://orders/create"},
			HTTPResp: &models.HTTPResp{StatusCode: 201},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	kafkaDelivery := &models.Mock{
		Name: "curated-kafka-fetch-1",
		Kind: models.KAFKA,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			GenericRequests: []models.Payload{{
				Message: []models.OutputBinary{{Data: `{"header":{"apiKey":1,"apiVersion":11}}`}},
			}},
			GenericResponses: []models.Payload{{
				Message: []models.OutputBinary{{Data: `{"body":{"errorCode":0,"topics":[{"partitions":[{"errorCode":0,"recordBatches":[{"records":[{"value":"order-1"}]}]}]}]}}`}},
			}},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	if !models.IsMessageDelivery(kafkaDelivery) {
		t.Fatal("test fixture error: curated-kafka-fetch-1 must satisfy models.IsMessageDelivery")
	}
	own := &models.Mock{
		Name: "own-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://app/own"},
			HTTPResp: &models.HTTPResp{StatusCode: 200},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	h.mocks.filtered = []*models.Mock{roCurated, writeCurated, kafkaDelivery, own}
	h.replayer.mappingDB = &shMappingDB{prMappingDB: h.mappings, mapping: &models.Mapping{
		TestCases: []models.MappedTestCase{{
			ID: "test-1",
			Mocks: []models.MockEntry{
				{Name: "curated-get-1"},
				{Name: "curated-post-1"},
				{Name: "curated-kafka-fetch-1"},
				{Name: "own-1"},
			},
		}},
		Worker: []models.MockEntry{
			{Name: "curated-get-1", Rule: models.CuratedBackgroundRule},
			{Name: "curated-post-1", Rule: models.CuratedBackgroundRule},
			{Name: "curated-kafka-fetch-1", Rule: models.CuratedBackgroundRule},
		},
	}}
	h.run(t)

	h.instr.mu.Lock()
	filtered, unfiltered := h.instr.storedFiltered, h.instr.storedUnfiltered
	params := append([]models.MockFilterParams(nil), h.instr.allParams...)
	h.instr.mu.Unlock()

	// Under exact serving, only read-only non-delivery curated-background
	// mocks (curated-get-1) are promoted to reusable worker scope even when
	// dual-listed in test-1; unmarked writes (curated-post-1) and broker
	// message deliveries (curated-kafka-fetch-1) fail closed and remain owned
	// by test-1.
	if len(unfiltered) != 0 {
		t.Fatalf("session pool %v: want empty under exact serving", names(unfiltered))
	}
	if len(filtered) != 4 {
		t.Fatalf("per-test pool %v; want [curated-get-1 curated-post-1 curated-kafka-fetch-1 own-1]", names(filtered))
	}
	var stagedWorker []string
	var test1Owned []string
	for _, p := range params {
		if p.Exact != nil && p.Exact.Stage {
			for _, e := range p.Exact.Worker {
				stagedWorker = append(stagedWorker, e.Name)
			}
		}
		if p.Exact != nil && p.Exact.Test == "test-1" {
			test1Owned = append(test1Owned, p.Exact.Owned...)
		}
	}
	if !slices.Contains(stagedWorker, "curated-get-1") {
		t.Fatalf("exact staging worker %v: want read-only curated-get-1 promoted to reusable worker scope", stagedWorker)
	}
	if slices.Contains(test1Owned, "curated-get-1") {
		t.Fatalf("exact test-1 owned %v: curated-get-1 must be served via reusable worker scope", test1Owned)
	}
	for _, mustStayOwned := range []string{"curated-post-1", "curated-kafka-fetch-1", "own-1"} {
		if slices.Contains(stagedWorker, mustStayOwned) {
			t.Fatalf("exact staging worker %v wrongly promoted %s", stagedWorker, mustStayOwned)
		}
		if !slices.Contains(test1Owned, mustStayOwned) {
			t.Fatalf("exact test-1 owned %v missing fail-closed %s", test1Owned, mustStayOwned)
		}
	}
}

// A run that prunes unused mocks keeps the mocks a set's worker-mock rules marked, consumed
// or not: a run answers every cold process with the copy it reaches first, so
// the others go unconsumed, and the next run's cold processes need them.
func TestRunTestSetPruneKeepsTheWorkerMocks(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Test.RemoveUnusedMocks = true
	h.replayer.mappingDB = &shMappingDB{prMappingDB: h.mappings, mapping: &models.Mapping{
		TestCases: []models.MappedTestCase{{ID: "test-1", Mocks: []models.MockEntry{{Name: "jwks-1"}, {Name: "own-1"}}}},
		Worker:    []models.MockEntry{{Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")}, {Name: "jwks-2", Reason: models.WorkerRuleReason("jwks")}},
	}}
	h.run(t)

	h.mocks.mu.Lock()
	kept, calls := h.mocks.kept, h.mocks.updateCalls
	h.mocks.mu.Unlock()
	if calls != 1 {
		t.Fatalf("made %d prunes; want 1", calls)
	}
	for _, n := range []string{"jwks-1", "jwks-2"} {
		if _, ok := kept[n]; !ok {
			t.Fatalf("the prune's keep-set %v leaves out the worker mock %s", kept, n)
		}
	}
}

func names(ms []*models.Mock) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return out
}
