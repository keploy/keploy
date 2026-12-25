package replay

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestSetProtocolsAllOff(t *testing.T) {
	mk := func(name string, kind models.Kind) *models.Mock {
		return &models.Mock{Name: name, Kind: kind}
	}

	// Empty set -> false (keep existing empty-set exact-serving behavior).
	if setProtocolsAllOff(nil, nil, nil, nil, nil) {
		t.Fatal("empty set reported all-protocols-off")
	}

	// Pure OFF sets (including MySQL and DNS mocks) -> true.
	for _, kind := range []models.Kind{
		models.MySQL, models.Mongo, models.PostgresV3, models.PostgresV2, models.REDIS,
		models.GRPC_EXPORT, models.HTTP2, models.KAFKA, models.Kind("Pulsar"),
	} {
		if !setProtocolsAllOff(nil, []*models.Mock{mk("m1", kind), mk("dns1", models.DNS)}, nil, nil, nil) {
			t.Errorf("pure OFF set (%s) = false, want true", kind)
		}
	}

	// Pure ON sets -> false.
	for _, kind := range []models.Kind{
		models.HTTP, models.GENERIC, models.Kind("ZooKeeper"), models.Aerospike,
	} {
		if setProtocolsAllOff(nil, []*models.Mock{mk("m1", kind)}, nil, nil, nil) {
			t.Errorf("pure ON set (%s) = true, want false", kind)
		}
	}

	// Mixed set (ON + OFF) -> false (exact serving stays active for ON mocks).
	if setProtocolsAllOff(nil, []*models.Mock{mk("h1", models.HTTP), mk("p1", models.PostgresV3)}, nil, nil, nil) {
		t.Fatal("mixed set (HTTP + PostgresV3) reported all-protocols-off")
	}

	// SQS stored as Kind HTTP with classifier registered -> classified as sqs (OFF).
	models.RegisterMockProtocolClassifier(models.HTTP, func(m *models.Mock) string {
		if m != nil && m.Spec.Metadata["x-test-sqs"] == "1" {
			return provenswitch.ProtocolSQS
		}
		return ""
	})
	sqsMock := &models.Mock{
		Name: "sqs-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{Metadata: map[string]string{"x-test-sqs": "1"}},
	}
	if !setProtocolsAllOff(nil, []*models.Mock{sqsMock}, nil, nil, nil) {
		t.Fatal("SQS-on-HTTP set = false, want true")
	}
	// Plain HTTP mock is unaffected by the SQS classifier.
	if setProtocolsAllOff(nil, []*models.Mock{mk("http-1", models.HTTP)}, nil, nil, nil) {
		t.Fatal("plain HTTP set after SQS classifier = true, want false")
	}
}

func TestExactPlanAndVerdictsExcludeOffProtocolsInMixedSet(t *testing.T) {
	base := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	httpMock := &models.Mock{
		Name: "http-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
			HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders", Body: `{"id":1}`},
		},
	}
	mongoMock := &models.Mock{
		Name: "mongo-1",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
	}
	pgPoolMock := &models.Mock{
		Name: "pg-pool-1",
		Kind: models.PostgresV3,
	}

	mappings := map[string][]models.MockEntry{
		"test-1": {
			{Name: "http-1", Kind: string(models.HTTP)},
			{Name: "mongo-1", Kind: string(models.Mongo)},
		},
	}
	plan := newExactPlanWithExcluded(mappings, nil, nil, []*models.Mock{httpMock, mongoMock, pgPoolMock})
	if !plan.hasLegacyMocks {
		t.Fatal("mixed-set exactPlan.hasLegacyMocks = false, want true")
	}
	owned := plan.owned["test-1"]
	if len(owned) != 1 || owned[0] != "http-1" {
		t.Fatalf("mixed-set owned[test-1] = %v, want [http-1] (mongo-1 must be excluded)", owned)
	}
	for _, n := range plan.pool {
		if n == "pg-pool-1" || n == "mongo-1" {
			t.Fatalf("OFF-protocol mock %q leaked into exactPlan.pool", n)
		}
	}

	// Counterpart strict verdicts skip OFF-protocol calls while evaluating ON calls.
	lookup := map[string]mockDisplayInfo{
		"http-1":  {protocol: string(models.HTTP), exactProtocol: provenswitch.ProtocolHTTP, callKey: "http|POST|http://svc/orders"},
		"mongo-1": {protocol: string(models.Mongo), exactProtocol: provenswitch.ProtocolMongo, callKey: "mongo|orders|find"},
	}
	mongoCall := models.UnmatchedCall{
		Protocol:    "Mongo",
		ClosestMock: "mongo-1",
		MatchPhase:  models.MatchPhaseVariable,
	}
	if got := callProtocolExactMatching(mongoCall, lookup); got {
		t.Fatalf("callProtocolExactMatching(Mongo) = true, want false")
	}
	httpCall := models.UnmatchedCall{
		Protocol:    "Http",
		ClosestMock: "http-1",
		MatchPhase:  models.MatchPhaseVariable,
	}
	if got := callProtocolExactMatching(httpCall, lookup); !got {
		t.Fatalf("callProtocolExactMatching(HTTP) = false, want true")
	}
	// Verify recordedValueMismatchCountWithCtx ignores mongoCall even if owned.
	plan.owned["test-1"] = []string{"http-1", "mongo-1"}
	plan.ownedSet["test-1"] = map[string]bool{"http-1": true, "mongo-1": true}
	if cnt := recordedValueMismatchCountWithCtx(context.Background(), plan, "test-1", []models.UnmatchedCall{mongoCall}, func(string) bool { return false }, lookup); cnt != 0 {
		t.Fatalf("OFF-protocol Mongo call triggered strict counterpart failure count=%d, want 0", cnt)
	}
	if cnt := recordedValueMismatchCountWithCtx(context.Background(), plan, "test-1", []models.UnmatchedCall{httpCall}, func(string) bool { return false }, lookup); cnt != 1 {
		t.Fatalf("ON-protocol HTTP call strict counterpart failure count=%d, want 1", cnt)
	}
}

type stubConcurrentExactInst struct {
	Instrumentation
}

func (stubConcurrentExactInst) ServesConcurrent() bool { return true }

func TestMixedOverlappingTests49bExcludesOffProtocol(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	tc1 := &models.TestCase{
		Name: "test-1",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:    models.Method("GET"),
			URL:       "http://app/a",
			Timestamp: base.Add(1 * time.Second),
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Timestamp:  base.Add(6 * time.Second),
		},
	}
	tc2 := &models.TestCase{
		Name: "test-2",
		Kind: models.HTTP,
		HTTPReq: models.HTTPReq{
			Method:    models.Method("GET"),
			URL:       "http://app/b",
			Timestamp: base.Add(3 * time.Second),
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Timestamp:  base.Add(8 * time.Second),
		},
	}
	httpOverlap := &models.Mock{
		Name: "http-overlap-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(4 * time.Second),
			ResTimestampMock: base.Add(5 * time.Second),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/items"},
		},
	}
	mongoOverlap := &models.Mock{
		Name: "mongo-overlap-1",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(4 * time.Second),
			ResTimestampMock: base.Add(5 * time.Second),
		},
	}
	mappings := map[string][]models.MockEntry{
		"test-1": {
			{Name: "http-overlap-1", Kind: string(models.HTTP)},
			{Name: "mongo-overlap-1", Kind: string(models.Mongo)},
		},
		"test-2": {},
	}
	plan := newExactPlanWithExcluded(mappings, nil, nil, []*models.Mock{httpOverlap, mongoOverlap})
	plan.noteTestWindows([]*models.TestCase{tc1, tc2})
	if !plan.hasLegacyMocks {
		t.Fatal("overlapping mixed set must record hasLegacyMocks=true")
	}
	if _, ok := plan.testWindows["test-1"]; !ok {
		t.Fatal("mixed set missing test-1 recorded window for legacy OFF protocol")
	}
	if _, ok := plan.testWindows["test-2"]; !ok {
		t.Fatal("mixed set missing test-2 recorded window for legacy OFF protocol")
	}

	r := &Replayer{
		exact:           plan,
		instrumentation: stubConcurrentExactInst{},
	}
	r.planOverlapCandidates("test-set-mixed", []*models.TestCase{tc1, tc2}, nil, true, []*models.Mock{httpOverlap, mongoOverlap})
	if plan.overlap == nil {
		t.Fatal("expected 49b overlapPlan to be built for ON-protocol HTTP in overlapping mixed set")
	}
	if !plan.isOverlapShared("http-overlap-1") {
		t.Fatal("ON-protocol http-overlap-1 must be included in 49b overlap plan")
	}
	if plan.isOverlapShared("mongo-overlap-1") {
		t.Fatal("OFF-protocol mongo-overlap-1 must NEVER be included in 49b overlap plan")
	}
}
