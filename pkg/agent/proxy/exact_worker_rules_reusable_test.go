package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestExactServing_WorkerRuleMockReusableAcrossTestsAndFailClosedOnDelivery
// verifies that user record.workerMocks entries staged through
// ServeExactWorkerReusableRules answer test-1, test-2, and test-3 without
// carrying MetadataCuratedReadOnlyKey, while broker message deliveries (Kafka
// Fetch with records, SQS ReceiveMessage with messages) fail closed to
// one-shot spending even if passed in ruleReusable, and curated-background
// mocks without the read-only marker still fail closed.
func TestExactServing_WorkerRuleMockReusableAcrossTestsAndFailClosedOnDelivery(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	// User record.workerMocks rule (no MetadataCuratedReadOnlyKey).
	jwks := makeExactCuratedMock("jwks-1", models.HTTP, t0, false)
	jwks.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "http://idp/.well-known/jwks.json"}
	jwks.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{"keys":[]}`}

	// Broker message deliveries must fail closed even if listed in ruleReusable.
	kafkaDel := makeKafkaFetchDeliveryMock("kafka-rule-del", t0.Add(time.Second), false)
	sqsDel := makeSQSDeliveryMock("sqs-rule-del", t0.Add(2*time.Second), false)

	// Unmarked curated-background write must still fail closed.
	curatedWrite := makeExactCuratedMock("curated-post-1", models.HTTP, t0.Add(3*time.Second), false)
	curatedWrite.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("POST"), URL: "http://deps/orders"}

	own1 := makeExactCuratedMock("own-1", models.HTTP, t0.Add(5*time.Second), false)
	own2 := makeExactCuratedMock("own-2", models.HTTP, t0.Add(10*time.Second), false)
	own3 := makeExactCuratedMock("own-3", models.HTTP, t0.Add(15*time.Second), false)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{jwks, kafkaDel, sqsDel, curatedWrite, own1, own2, own3},
		nil,
		models.BaseTime,
		time.Now(),
	)
	mm.ServeExactWorkerReusableRules(
		[]string{jwks.Name, kafkaDel.Name, sqsDel.Name, curatedWrite.Name},
		[]string{curatedWrite.Name},
		[]string{jwks.Name, kafkaDel.Name, sqsDel.Name},
	)

	hasName := func(list []*models.Mock, name string) bool {
		for _, m := range list {
			if m != nil && m.Name == name {
				return true
			}
		}
		return false
	}

	// test-1 consumes jwks, kafkaDel, sqsDel, curatedWrite.
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	f1, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("test-1 GetFilteredMocks: %v", err)
	}
	for _, n := range []string{jwks.Name, kafkaDel.Name, sqsDel.Name, curatedWrite.Name} {
		if !hasName(f1, n) {
			t.Fatalf("test-1 missing worker mock %s", n)
		}
	}
	for _, mk := range []*models.Mock{jwks, kafkaDel, sqsDel, curatedWrite} {
		if !mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-1 DeleteFilteredMock(%s) returned false", mk.Name)
		}
	}
	// Second equal write/delivery in test-1 must be refused, while jwks repeats.
	if !mm.DeleteFilteredMock(*jwks) {
		t.Fatalf("test-1 second DeleteFilteredMock(%s) returned false", jwks.Name)
	}
	for _, mk := range []*models.Mock{kafkaDel, sqsDel, curatedWrite} {
		if mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-1 second DeleteFilteredMock(%s) wrongly succeeded", mk.Name)
		}
	}

	// test-2 must still see jwks-1 (reusable worker-rule) and curatedWrite
	// (fresh once per test per test), while kafkaDel and sqsDel
	// MUST remain spent across tests (single-use deliveries).
	mm.ServeExactTest("test-2", []*models.Mock{own2})
	f2, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("test-2 GetFilteredMocks: %v", err)
	}
	if !hasName(f2, jwks.Name) {
		t.Fatalf("test-2 missing reusable worker-rule mock %s", jwks.Name)
	}
	if !hasName(f2, curatedWrite.Name) {
		t.Fatalf("test-2 missing per-test worker write mock %s", curatedWrite.Name)
	}
	for _, spent := range []string{kafkaDel.Name, sqsDel.Name} {
		if hasName(f2, spent) {
			t.Fatalf("test-2 still sees single-use delivery %s after test-1 consumed it", spent)
		}
	}
	if !mm.DeleteFilteredMock(*jwks) {
		t.Fatalf("test-2 DeleteFilteredMock(%s) returned false", jwks.Name)
	}
	if !mm.DeleteFilteredMock(*curatedWrite) || mm.DeleteFilteredMock(*curatedWrite) {
		t.Fatalf("test-2 curatedWrite must answer once and refuse second consume")
	}

	// test-3 must still see jwks-1 as well.
	mm.ServeExactTest("test-3", []*models.Mock{own3})
	f3, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("test-3 GetFilteredMocks: %v", err)
	}
	if !hasName(f3, jwks.Name) {
		t.Fatalf("test-3 missing reusable worker-rule mock %s", jwks.Name)
	}
}
