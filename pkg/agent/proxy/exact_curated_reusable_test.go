package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeExactCuratedMock(name string, kind models.Kind, at time.Time, readOnly bool) *models.Mock {
	meta := map[string]string{"type": "mocks"}
	if readOnly {
		meta[models.MetadataCuratedReadOnlyKey] = "true"
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.IsFiltered = true
	return m
}

func makeKafkaFetchDeliveryMock(name string, at time.Time, stampReadOnly bool) *models.Mock {
	m := makeExactCuratedMock(name, models.KAFKA, at, stampReadOnly)
	m.Spec.GenericRequests = []models.Payload{{
		Message: []models.OutputBinary{{Data: `{"header":{"apiKey":1,"apiVersion":11}}`}},
	}}
	m.Spec.GenericResponses = []models.Payload{{
		Message: []models.OutputBinary{{Data: `{"body":{"errorCode":0,"topics":[{"partitions":[{"errorCode":0,"recordBatches":[{"records":[{"value":"order-1"}]}]}]}]}}`}},
	}}
	return m
}

func makeKafkaOffsetCommitMock(name string, at time.Time) *models.Mock {
	m := makeExactCuratedMock(name, models.KAFKA, at, false)
	m.Spec.GenericRequests = []models.Payload{{
		Message: []models.OutputBinary{{Data: `{"header":{"apiKey":8,"apiVersion":8},"body":{"groupId":"g1"}}`}},
	}}
	return m
}

func makeSQSDeliveryMock(name string, at time.Time, stampReadOnly bool) *models.Mock {
	m := makeExactCuratedMock(name, models.HTTP, at, stampReadOnly)
	m.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("POST"),
		URL:    "https://sqs.us-east-1.amazonaws.com/123456789012/orders",
		Header: map[string]string{"X-Amz-Target": "AmazonSQS.ReceiveMessage"},
	}
	m.Spec.HTTPResp = &models.HTTPResp{
		StatusCode: 200,
		Body:       `{"Messages":[{"MessageId":"m1","Body":"hello"}]}`,
	}
	return m
}

func TestExactServing_CuratedBackgroundReusableAcrossMultipleTests(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	curatedEvict := makeExactCuratedMock("curated-pgv3", models.PostgresV3, t0, true)
	curatedNonEvict := makeExactCuratedMock("curated-redis", models.Kind("Redis"), t0.Add(time.Second), true)
	oneShotWorker := makeExactCuratedMock("oneshot-worker", models.Mongo, t0.Add(2*time.Second), false)
	oneShotWorker.Spec.MongoRequests = []models.MongoRequest{{
		Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"insert":"orders","documents":[{"id":1}],"$db":"app"} }`}},
	}}
	delivWorker := makeKafkaFetchDeliveryMock("deliv-worker", t0.Add(2500*time.Millisecond), false)
	unreachedCurated := makeExactCuratedMock("unreached-curated", models.Mongo, t0.Add(3*time.Second), true)
	ownB := makeExactCuratedMock("own-b", models.HTTP, t0.Add(5*time.Second), false)
	ownC := makeExactCuratedMock("own-c", models.HTTP, t0.Add(10*time.Second), false)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{curatedEvict, curatedNonEvict, oneShotWorker, delivWorker, unreachedCurated, ownB, ownC},
		nil,
		models.BaseTime,
		time.Now(),
	)
	// unreached-curated is passed in reusable but NOT in names — must NOT leak.
	mm.ServeExactWorkerReusable(
		[]string{curatedEvict.Name, curatedNonEvict.Name, oneShotWorker.Name, delivWorker.Name},
		[]string{curatedEvict.Name, curatedNonEvict.Name, unreachedCurated.Name},
	)

	hasName := func(list []*models.Mock, name string) bool {
		for _, m := range list {
			if m != nil && m.Name == name {
				return true
			}
		}
		return false
	}

	// ---- Test B ----
	mm.ServeExactTest("test-b", []*models.Mock{ownB})
	fB, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("test-b GetFilteredMocks: %v", err)
	}
	if !hasName(fB, curatedEvict.Name) || !hasName(fB, curatedNonEvict.Name) || !hasName(fB, oneShotWorker.Name) {
		t.Fatalf("test-b missing expected worker mocks")
	}
	if hasName(fB, unreachedCurated.Name) {
		t.Fatalf("test-b saw unreached curated mock %s", unreachedCurated.Name)
	}

	// Consume all three in Test B: evicting door on curatedEvict + oneShotWorker,
	// non-evicting door on curatedNonEvict. Reusable curated mock consumes must
	// NOT bump RevisionByKind (otherwise parsers like PGv3/Mongo would rebuild
	// their entire index and re-decode big mocks on every request).
	revBeforePG := mm.RevisionByKind(models.PostgresV3)
	if !mm.DeleteFilteredMock(*curatedEvict) {
		t.Fatalf("test-b DeleteFilteredMock(curatedEvict) returned false")
	}
	if revAfterPG := mm.RevisionByKind(models.PostgresV3); revAfterPG != revBeforePG {
		t.Fatalf("reusable curated mock bumped RevisionByKind from %d to %d (would force index rebuild per request)", revBeforePG, revAfterPG)
	}
	revBeforeRedis := mm.RevisionByKind(models.Kind("Redis"))
	if !mm.MarkMockAsUsed(*curatedNonEvict) {
		t.Fatalf("test-b MarkMockAsUsed(curatedNonEvict) returned false")
	}
	if revAfterRedis := mm.RevisionByKind(models.Kind("Redis")); revAfterRedis != revBeforeRedis {
		t.Fatalf("reusable curated mock bumped Redis RevisionByKind from %d to %d", revBeforeRedis, revAfterRedis)
	}
	sRevBeforeMongo := mm.SessionRevisionByKind(models.Mongo)
	if !mm.DeleteFilteredMock(*oneShotWorker) {
		t.Fatalf("test-b DeleteFilteredMock(oneShotWorker) returned false")
	}
	if mm.DeleteFilteredMock(*oneShotWorker) {
		t.Fatalf("test-b second DeleteFilteredMock(oneShotWorker) wrongly succeeded")
	}
	if sRevAfterMongo := mm.SessionRevisionByKind(models.Mongo); sRevAfterMongo != sRevBeforeMongo {
		t.Fatalf("exact one-shot consume must not bump SessionRevisionByKind (%d -> %d)", sRevBeforeMongo, sRevAfterMongo)
	}
	if !mm.DeleteFilteredMock(*delivWorker) {
		t.Fatalf("test-b DeleteFilteredMock(delivWorker) returned false")
	}

	// ---- Test C: curated mocks remain reusable; oneShotWorker starts fresh
	// per test; delivWorker stays spent across tests. ----
	mm.ServeExactTest("test-c", []*models.Mock{ownC})
	fC, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("test-c GetFilteredMocks: %v", err)
	}
	if !hasName(fC, curatedEvict.Name) {
		t.Fatalf("test-c lost reusable curated mock %s after test-b consumed it", curatedEvict.Name)
	}
	if !hasName(fC, curatedNonEvict.Name) {
		t.Fatalf("test-c lost reusable curated mock %s after test-b used it", curatedNonEvict.Name)
	}
	if !hasName(fC, oneShotWorker.Name) {
		t.Fatalf("test-c lost per-test worker write mock %s", oneShotWorker.Name)
	}
	if hasName(fC, delivWorker.Name) {
		t.Fatalf("test-c still saw single-use delivery %s after test-b spent it", delivWorker.Name)
	}
	if !mm.DeleteFilteredMock(*curatedEvict) {
		t.Fatalf("test-c DeleteFilteredMock(curatedEvict) returned false")
	}
	if !mm.MarkMockAsUsed(*curatedNonEvict) {
		t.Fatalf("test-c MarkMockAsUsed(curatedNonEvict) returned false")
	}
	// Session tier read must also keep seeing both reusable curated mocks.
	sC, err := mm.GetSessionScopedMocks()
	if err != nil {
		t.Fatalf("test-c GetSessionScopedMocks: %v", err)
	}
	if !hasName(sC, curatedEvict.Name) || !hasName(sC, curatedNonEvict.Name) {
		t.Fatalf("test-c session tier lost reusable curated mocks")
	}
}

// TestExactServing_CuratedWritesAndDeliveriesFailClosedOneShot proves that even
// when listed in ServeExactWorkerReusable, curated HTTP POST, Postgres INSERT,
// MySQL writes, Kafka OffsetCommit, and Kafka Fetch / SQS ReceiveMessage
// deliveries fail closed to one-shot spending across test windows.
func TestExactServing_CuratedWritesAndDeliveriesFailClosedOneShot(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	readOnlyGET := makeExactCuratedMock("curated-ro-get", models.HTTP, t0, true)
	readOnlyGET.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "/api/config"}

	postWrite := makeExactCuratedMock("curated-post", models.HTTP, t0.Add(time.Second), false)
	postWrite.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("POST"), URL: "/api/orders"}

	pgInsert := makeExactCuratedMock("curated-pg-insert", models.PostgresV3, t0.Add(2*time.Second), false)
	pgInsert.Spec.PostgresV3 = &models.PostgresV3Spec{
		Type:  models.PostgresV3TypeQuery,
		Query: &models.PostgresV3QuerySpec{Class: "write", SQLNormalized: "INSERT INTO orders VALUES ($1)"},
	}

	mysqlWrite := makeExactCuratedMock("curated-mysql-write", models.MySQL, t0.Add(3*time.Second), false)
	mysqlWrite.Spec.MySQLRequests = []mysql.Request{{Message: &mysql.QueryPacket{Query: "INSERT INTO orders VALUES (1)"}}}
	kafkaCommit := makeKafkaOffsetCommitMock("curated-kafka-commit", t0.Add(4*time.Second))
	kafkaFetch := makeKafkaFetchDeliveryMock("curated-kafka-fetch", t0.Add(5*time.Second), true)
	sqsDelivery := makeSQSDeliveryMock("curated-sqs-recv", t0.Add(6*time.Second), true)
	own1 := makeExactCuratedMock("own-1", models.HTTP, t0.Add(10*time.Second), false)
	own2 := makeExactCuratedMock("own-2", models.HTTP, t0.Add(20*time.Second), false)

	if !models.IsMessageDelivery(kafkaFetch) || !models.IsMessageDelivery(sqsDelivery) {
		t.Fatal("test fixture error: broker deliveries must satisfy models.IsMessageDelivery")
	}

	writeMocks := []*models.Mock{postWrite, pgInsert, mysqlWrite, kafkaCommit}
	deliveryMocks := []*models.Mock{kafkaFetch, sqsDelivery}
	unsafeMocks := append(append([]*models.Mock(nil), writeMocks...), deliveryMocks...)
	allWorker := append([]*models.Mock{readOnlyGET}, unsafeMocks...)
	workerNames := make([]string, 0, len(allWorker))
	for _, mk := range allWorker {
		workerNames = append(workerNames, mk.Name)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(append(append([]*models.Mock(nil), allWorker...), own1, own2), nil, models.BaseTime, time.Now())
	// Pass every worker mock in reusable as well — OSS serve path MUST enforce
	// IsCuratedReadOnlyMock && !IsMessageDelivery and fail closed on the rest.
	mm.ServeExactWorkerReusable(workerNames, workerNames)

	// Window 1: readOnlyGET repeats; writes and deliveries answer once and
	// refuse a second equal consume in the same test.
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	if !mm.DeleteFilteredMock(*readOnlyGET) || !mm.DeleteFilteredMock(*readOnlyGET) {
		t.Fatal("test-1: expected read-only curated GET to repeat within test")
	}
	for _, mk := range unsafeMocks {
		if !mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-1: expected first one-shot consume of %s to succeed", mk.Name)
		}
		if mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-1: second equal consume of %s in the same test wrongly succeeded", mk.Name)
		}
	}

	// Window 2: readOnlyGET repeats; writes answer once per test (decision
	// per-test outside spending) and refuse a second; deliveries MUST remain spent across tests.
	mm.ServeExactTest("test-2", []*models.Mock{own2})
	if !mm.DeleteFilteredMock(*readOnlyGET) {
		t.Fatal("test-2: read-only curated GET must remain reusable across windows")
	}
	for _, mk := range writeMocks {
		if !mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-2: write mock %s did not start fresh in test-2", mk.Name)
		}
		if mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-2: write mock %s answered twice in test-2", mk.Name)
		}
	}
	for _, mk := range deliveryMocks {
		if mm.DeleteFilteredMock(*mk) {
			t.Fatalf("test-2: delivery mock %s was wrongly reused across windows", mk.Name)
		}
	}
}

// TestExactServing_SpendByKind_ReusableCuratedNotSpentAcrossStaging verifies
// that SpendByKind takes the reusable branch for read-only curated-background
// mocks (never spending them for the whole staging or bumping kind revisions),
// while still spending non-read-only writes and message deliveries one-shot.
func TestExactServing_SpendByKind_ReusableCuratedNotSpentAcrossStaging(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	readOnlyCurated := makeExactCuratedMock("curated-bykind-ro", models.HTTP, t0, true)
	readOnlyCurated.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "/flags"}
	writeCurated := makeExactCuratedMock("curated-bykind-post", models.HTTP, t0.Add(time.Second), false)
	writeCurated.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("POST"), URL: "/orders"}
	deliveryCurated := makeKafkaFetchDeliveryMock("curated-bykind-kafka-fetch", t0.Add(2*time.Second), true)
	own1 := makeExactCuratedMock("own-bk-1", models.HTTP, t0.Add(5*time.Second), false)
	own2 := makeExactCuratedMock("own-bk-2", models.HTTP, t0.Add(10*time.Second), false)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{readOnlyCurated, writeCurated, deliveryCurated, own1, own2},
		nil,
		models.BaseTime,
		time.Now(),
	)
	names := []string{readOnlyCurated.Name, writeCurated.Name, deliveryCurated.Name}
	mm.ServeExactBackground(models.RecordedWithS12Routing, nil, names)
	mm.ServeExactWorkerReusable(names, names)

	// Window 1: SpendByKind succeeds for all three; readOnlyCurated must not
	// bump HTTP RevisionByKind or spend itself for subsequent windows.
	mm.ServeExactTest("test-bk-1", []*models.Mock{own1})
	revBefore := mm.RevisionByKind(models.HTTP)
	if !mm.SpendByKind(readOnlyCurated) {
		t.Fatal("test-bk-1: SpendByKind(readOnlyCurated) returned false")
	}
	if revAfter := mm.RevisionByKind(models.HTTP); revAfter != revBefore {
		t.Fatalf("test-bk-1: reusable SpendByKind bumped HTTP RevisionByKind (%d -> %d)", revBefore, revAfter)
	}
	if !mm.SpendByKind(writeCurated) {
		t.Fatal("test-bk-1: SpendByKind(writeCurated) returned false on first use")
	}
	if mm.SpendByKind(writeCurated) {
		t.Fatal("test-bk-1: SpendByKind(writeCurated) wrongly succeeded twice in same test")
	}
	if !mm.SpendByKind(deliveryCurated) {
		t.Fatal("test-bk-1: SpendByKind(deliveryCurated) returned false on first use")
	}

	// Window 2: readOnlyCurated MUST still answer SpendByKind; writeCurated
	// starts fresh per test (once in test-bk-2, second refused); deliveryCurated
	// MUST stay spent across tests.
	mm.ServeExactTest("test-bk-2", []*models.Mock{own2})
	if !mm.SpendByKind(readOnlyCurated) {
		t.Fatal("test-bk-2: reusable curated mock was wrongly spent by SpendByKind in test-bk-1")
	}
	if !mm.SpendByKind(writeCurated) {
		t.Fatal("test-bk-2: write curated mock did not start fresh per test")
	}
	if mm.SpendByKind(writeCurated) {
		t.Fatal("test-bk-2: write curated mock answered twice in test-bk-2")
	}
	if mm.SpendByKind(deliveryCurated) {
		t.Fatal("test-bk-2: Kafka Fetch message delivery was wrongly reused by SpendByKind")
	}
}

// TestExactView_ReusableAndSpendPredicates pins the exact-view predicate
// invariants for spendsInTests and reusableInTests:
//   - reusable read-only worker mocks are NOT spent in test windows (and do not
//     trigger prepareOutside on non-evicting MarkMockAsUsed calls),
//   - reusableInTests is false outside test windows (windowed=false), and
//   - protocol-phase mocks never take the reusableInTests shortcut.
func TestExactView_ReusableAndSpendPredicates(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	readOnlyCurated := makeExactCuratedMock("curated-pred-ro", models.HTTP, t0, true)
	protoMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "proto-mongo-hello",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                            "config",
				models.MetadataCuratedReadOnlyKey: "true",
			},
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{Sections: []string{`{"hello":1,"$db":"admin"}`}},
			}},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}
	if !protoMock.IsProtocolPhase() {
		t.Fatal("test fixture error: protoMock must satisfy IsProtocolPhase")
	}
	own := makeExactCuratedMock("own-pred-1", models.HTTP, t0.Add(time.Second), false)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{readOnlyCurated, own}, []*models.Mock{protoMock}, models.BaseTime, time.Now())
	mm.ServeExactWorkerReusable([]string{readOnlyCurated.Name, protoMock.Name}, []string{readOnlyCurated.Name, protoMock.Name})
	mm.ServeExactTest("test-pred-1", []*models.Mock{own})

	v := mm.exactView()
	if v == nil {
		t.Fatal("expected active exactView")
	}
	if v.spendsInTests(readOnlyCurated, true) {
		t.Fatal("spendsInTests must return false for a read-only reusable curated mock")
	}
	if !v.reusableInTests(readOnlyCurated, true) {
		t.Fatal("reusableInTests must return true for a read-only reusable curated mock inside a test window")
	}
	if v.reusableInTests(readOnlyCurated, false) {
		t.Fatal("reusableInTests must return false outside a test window (windowed=false)")
	}
	if v.reusableInTests(protoMock, true) {
		t.Fatal("reusableInTests must return false for protocol-phase mocks")
	}

	// Non-evicting MarkMockAsUsed on a reusable curated mock inside a test
	// window must succeed WITHOUT building the outside snapshot (prepareOutside).
	if mm.exact.outside.cur.Load() != nil {
		t.Fatal("expected nil outside snapshot before MarkMockAsUsed")
	}
	if !mm.MarkMockAsUsed(*readOnlyCurated) {
		t.Fatal("MarkMockAsUsed(readOnlyCurated) returned false")
	}
	if mm.exact.outside.cur.Load() != nil {
		t.Fatal("MarkMockAsUsed on a reusable curated mock must not trigger prepareOutside")
	}

	// Evicting DeleteUnFilteredMock on a protocol-phase mock in reusableWorker
	// must NOT take the reusableInTests shortcut: it spends in v.spent on the
	// first call and refuses a second call within the same test window.
	if !mm.DeleteUnFilteredMock(*protoMock) {
		t.Fatal("first DeleteUnFilteredMock(protoMock) returned false")
	}
	if mm.DeleteUnFilteredMock(*protoMock) {
		t.Fatal("second DeleteUnFilteredMock(protoMock) in the same window must return false when protocol-phase bypasses reusableInTests")
	}
}
