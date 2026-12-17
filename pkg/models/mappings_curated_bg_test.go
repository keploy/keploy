package models

import (
	"fmt"
	"reflect"
	"testing"
)

func TestIsCuratedReadOnlyMock_ExactTrue(t *testing.T) {
	cases := []struct {
		name string
		mock *Mock
		want bool
	}{
		{name: "nil mock", mock: nil, want: false},
		{name: "no metadata", mock: &Mock{Name: "m"}, want: false},
		{name: "exact true", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: "true"}}}, want: true},
		{name: "uppercase TRUE rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: "TRUE"}}}, want: false},
		{name: "mixed case True rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: "True"}}}, want: false},
		{name: "whitespace padded true rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: " true "}}}, want: false},
		{name: "whitespace padded uppercase rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: " TRUE "}}}, want: false},
		{name: "false rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: "false"}}}, want: false},
		{name: "empty rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: ""}}}, want: false},
		{name: "numeric 1 rejected", mock: &Mock{Name: "m", Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: "1"}}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCuratedReadOnlyMock(tc.mock); got != tc.want {
				t.Fatalf("IsCuratedReadOnlyMock() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSessionWorkerMockNames_IncludesCuratedBackgroundOnlyWithRuleMarks(t *testing.T) {
	m := &Mapping{
		TestSetID: "test-set-curated",
		Worker: []MockEntry{
			{Name: "plain-poller"},
			{Name: "rule-jwks", Reason: WorkerRuleReason("r-jwks")},
			{Name: "curated-mongo", Rule: CuratedBackgroundRule, Reason: "curated-background: reclassed from filtered pass-1 case", Optional: true},
			{Name: "curated-mongo", Rule: CuratedBackgroundRule, Optional: true}, // duplicate name
			{Name: "declared-bg", Rule: "custom-rule", Reason: "routed"},
			{Name: "", Rule: CuratedBackgroundRule},
		},
	}

	got := m.SessionWorkerMockNames()
	want := []string{"rule-jwks", "curated-mongo"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SessionWorkerMockNames() = %v, want %v", got, want)
	}

	if gotCurated := m.CuratedBackgroundMockNames(); !reflect.DeepEqual(gotCurated, []string{"curated-mongo"}) {
		t.Fatalf("CuratedBackgroundMockNames() = %v, want [curated-mongo]", gotCurated)
	}

	// WorkerRuleMockNames must remain strictly user worker-rule: marks so
	// prune exemptions and proven-mode filtering stay unchanged.
	if gotRules := m.WorkerRuleMockNames(); !reflect.DeepEqual(gotRules, []string{"rule-jwks"}) {
		t.Fatalf("WorkerRuleMockNames() = %v, want [rule-jwks]", gotRules)
	}

	// WithoutWorkerRuleEntries must keep curated-background and plain entries
	// so KEPLOY_PROVEN=1 still stages them into ExactServing.Worker.
	without := WithoutWorkerRuleEntries(m.Worker)
	var withoutNames []string
	for _, e := range without {
		if e.Name != "" {
			withoutNames = append(withoutNames, e.Name)
		}
	}
	wantWithout := []string{"plain-poller", "curated-mongo", "curated-mongo", "declared-bg"}
	if !reflect.DeepEqual(withoutNames, wantWithout) {
		t.Fatalf("WithoutWorkerRuleEntries names = %v, want %v", withoutNames, wantWithout)
	}
}

func TestServeCuratedAsSession_AcrossNonLegacyKinds(t *testing.T) {
	kinds := []Kind{HTTP, Mongo, Kind("Redis"), PostgresV3, Kind("Kafka"), GRPC_EXPORT}
	var filtered []*Mock
	var workerEntries []MockEntry
	for _, k := range kinds {
		name := "curated-" + string(k)
		mk := &Mock{
			Name: name,
			Kind: k,
			Spec: MockSpec{Metadata: map[string]string{
				"type":                     "mocks",
				MetadataCuratedReadOnlyKey: "true",
			}},
		}
		mk.TestModeInfo.Lifetime = LifetimePerTest
		mk.TestModeInfo.LifetimeDerived = true
		mk.TestModeInfo.IsFiltered = true
		filtered = append(filtered, mk)
		workerEntries = append(workerEntries, MockEntry{
			Name:     name,
			Rule:     CuratedBackgroundRule,
			Reason:   "curated-background: reclassed from filtered pass-1 case",
			Optional: true,
		})
	}
	// Plus an unrelated per-test mock that must stay filtered.
	own := &Mock{Name: "own-test-b", Kind: Mongo, Spec: MockSpec{Metadata: map[string]string{"type": "mocks"}}}
	own.TestModeInfo.Lifetime = LifetimePerTest
	own.TestModeInfo.LifetimeDerived = true
	own.TestModeInfo.IsFiltered = true
	filtered = append(filtered, own)

	m := &Mapping{TestSetID: "test-set-curated", Worker: workerEntries}
	gotFiltered, gotUnfiltered := ServeWorkerScopeAsSession(filtered, nil, m.WorkerRuleMockNames(), m.CuratedBackgroundMockNames())

	if len(gotFiltered) != 1 || gotFiltered[0].Name != "own-test-b" {
		t.Fatalf("remaining filtered = %d (want only own-test-b)", len(gotFiltered))
	}
	if len(gotUnfiltered) != len(kinds) {
		t.Fatalf("promoted unfiltered = %d, want %d", len(gotUnfiltered), len(kinds))
	}
	for _, mk := range gotUnfiltered {
		if mk.TestModeInfo.Lifetime != LifetimeSession || !mk.TestModeInfo.LifetimeDerived || mk.TestModeInfo.IsFiltered || !mk.TestModeInfo.IsSessionMapped {
			t.Fatalf("promoted mock %s has Lifetime=%v Derived=%v IsFiltered=%v IsSessionMapped=%v; want session/true/false/true",
				mk.Name, mk.TestModeInfo.Lifetime, mk.TestModeInfo.LifetimeDerived, mk.TestModeInfo.IsFiltered, mk.TestModeInfo.IsSessionMapped)
		}
		if mk.IsProtocolPhase() {
			t.Fatalf("promoted mock %s must stay data-plane (IsProtocolPhase()==false)", mk.Name)
		}
	}
}

// TestServeCuratedAsSession_FailClosedForWritesAndMessageDeliveries verifies
// that curated-background entries only promote to session when the mock carries
// the read-only curation marker and is not a broker message delivery. Curated
// HTTP POST, SQL INSERT, MySQL writes, Kafka OffsetCommit, and Kafka Fetch /
// SQS ReceiveMessage deliveries (even if carrying the read-only marker) fail
// closed and remain per-test.
func TestServeCuratedAsSession_FailClosedForWritesAndMessageDeliveries(t *testing.T) {
	curatedReadOnlyGET := &Mock{
		Name: "curated-get-1",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks", MetadataCuratedReadOnlyKey: "true"},
			HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "/api/config"},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	curatedPOST := &Mock{
		Name: "curated-post-1",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &HTTPReq{Method: Method("POST"), URL: "/api/orders"},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	curatedPGInsert := &Mock{
		Name: "curated-pg-insert-1",
		Kind: PostgresV3,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			PostgresV3: &PostgresV3Spec{
				Type:  PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{Class: "write", SQLNormalized: "INSERT INTO orders VALUES ($1)"},
			},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	curatedMySQLWrite := &Mock{
		Name:         "curated-mysql-write-1",
		Kind:         MySQL,
		Spec:         MockSpec{Metadata: map[string]string{"type": "mocks"}},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	curatedKafkaOffsetCommit := &Mock{
		Name: "curated-kafka-commit-1",
		Kind: KAFKA,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericRequests: []Payload{{
				Message: []OutputBinary{{Data: `{"header":{"apiKey":8,"apiVersion":8},"body":{"groupId":"g1"}}`}},
			}},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	// Broker message deliveries MUST fail closed even if stamped with the
	// read-only metadata marker.
	curatedKafkaFetchDelivery := &Mock{
		Name: "curated-kafka-fetch-1",
		Kind: KAFKA,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks", MetadataCuratedReadOnlyKey: "true"},
			GenericRequests: []Payload{{
				Message: []OutputBinary{{Data: `{"header":{"apiKey":1,"apiVersion":11}}`}},
			}},
			GenericResponses: []Payload{{
				Message: []OutputBinary{{Data: `{"body":{"errorCode":0,"topics":[{"partitions":[{"errorCode":0,"recordBatches":[{"records":[{"value":"order-1"}]}]}]}]}}`}},
			}},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	curatedSQSDelivery := &Mock{
		Name: "curated-sqs-recv-1",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks", MetadataCuratedReadOnlyKey: "true"},
			HTTPReq: &HTTPReq{
				Method: Method("POST"),
				URL:    "https://sqs.us-east-1.amazonaws.com/123456789012/orders",
				Header: map[string]string{"X-Amz-Target": "AmazonSQS.ReceiveMessage"},
			},
			HTTPResp: &HTTPResp{
				StatusCode: 200,
				Body:       `{"Messages":[{"MessageId":"m1","Body":"hello"}]}`,
			},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	// A user worker-rule entry continues promoting unconditionally.
	userWorkerRule := &Mock{
		Name: "rule-jwks-1",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "/.well-known/jwks.json"},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
	}
	// An unfiltered mock without the read-only marker named in curated must
	// remain untouched (not marked IsSessionMapped).
	unfilteredWrite := &Mock{
		Name:         "unf-curated-write",
		Kind:         HTTP,
		Spec:         MockSpec{Metadata: map[string]string{"type": "config"}},
		TestModeInfo: TestModeInfo{Lifetime: LifetimeSession, LifetimeDerived: true},
	}

	if !IsMessageDelivery(curatedKafkaFetchDelivery) {
		t.Fatal("test fixture error: curatedKafkaFetchDelivery must satisfy IsMessageDelivery")
	}
	if !IsMessageDelivery(curatedSQSDelivery) {
		t.Fatal("test fixture error: curatedSQSDelivery must satisfy IsMessageDelivery")
	}

	m := &Mapping{
		TestSetID: "test-set-fail-closed",
		Worker: []MockEntry{
			{Name: "curated-get-1", Rule: CuratedBackgroundRule},
			{Name: "curated-post-1", Rule: CuratedBackgroundRule},
			{Name: "curated-pg-insert-1", Rule: CuratedBackgroundRule},
			{Name: "curated-mysql-write-1", Rule: CuratedBackgroundRule},
			{Name: "curated-kafka-commit-1", Rule: CuratedBackgroundRule},
			{Name: "curated-kafka-fetch-1", Rule: CuratedBackgroundRule},
			{Name: "curated-sqs-recv-1", Rule: CuratedBackgroundRule},
			{Name: "unf-curated-write", Rule: CuratedBackgroundRule},
			{Name: "rule-jwks-1", Reason: WorkerRuleReason("jwks")},
		},
	}

	filteredIn := []*Mock{
		curatedReadOnlyGET,
		curatedPOST,
		curatedPGInsert,
		curatedMySQLWrite,
		curatedKafkaOffsetCommit,
		curatedKafkaFetchDelivery,
		curatedSQSDelivery,
		userWorkerRule,
	}
	gotFiltered, gotUnfiltered := ServeWorkerScopeAsSession(filteredIn, []*Mock{unfilteredWrite}, m.WorkerRuleMockNames(), m.CuratedBackgroundMockNames())

	keptNames := map[string]*Mock{}
	for _, mk := range gotFiltered {
		keptNames[mk.Name] = mk
	}
	for _, wantKept := range []string{
		"curated-post-1",
		"curated-pg-insert-1",
		"curated-mysql-write-1",
		"curated-kafka-commit-1",
		"curated-kafka-fetch-1",
		"curated-sqs-recv-1",
	} {
		mk := keptNames[wantKept]
		if mk == nil {
			t.Fatalf("non-read-only or delivery curated mock %s was wrongly promoted out of filtered", wantKept)
		}
		if mk.TestModeInfo.Lifetime != LifetimePerTest || mk.TestModeInfo.IsSessionMapped {
			t.Fatalf("kept mock %s mutated: Lifetime=%v IsSessionMapped=%v", wantKept, mk.TestModeInfo.Lifetime, mk.TestModeInfo.IsSessionMapped)
		}
	}

	unfByName := map[string]*Mock{}
	for _, mk := range gotUnfiltered {
		unfByName[mk.Name] = mk
	}
	if len(gotUnfiltered) != 3 {
		t.Fatalf("got %d unfiltered mocks, want 3 (unfilteredWrite, rule-jwks-1, curated-get-1)", len(gotUnfiltered))
	}
	for _, wantPromoted := range []string{"curated-get-1", "rule-jwks-1"} {
		mk := unfByName[wantPromoted]
		if mk == nil || mk.TestModeInfo.Lifetime != LifetimeSession || !mk.TestModeInfo.IsSessionMapped {
			t.Fatalf("expected %s promoted to session with IsSessionMapped=true, got %+v", wantPromoted, mk)
		}
	}
	if unfByName["unf-curated-write"].TestModeInfo.IsSessionMapped {
		t.Fatal("unfiltered mock lacking read-only marker must not gain IsSessionMapped via ServeCuratedAsSession")
	}
}

// TestServeAsSession_PreservesLifetimeConnectionAndMarksUnfiltered verifies
// that ServeAsSession and ServeCuratedAsSession never rewrite Lifetime on
// LifetimeConnection mocks while still marking IsSessionMapped=true on matching
// mocks already resident in unfiltered.
func TestServeAsSession_PreservesLifetimeConnectionAndMarksUnfiltered(t *testing.T) {
	connMock := &Mock{
		Name: "pg-prepare-conn",
		Kind: PostgresV3,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":                     "connection",
				"connID":                   "conn-42",
				MetadataCuratedReadOnlyKey: "true",
			},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimeConnection, LifetimeDerived: true},
	}
	sessMock := &Mock{
		Name: "http-already-session",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				MetadataCuratedReadOnlyKey: "true",
			},
		},
		TestModeInfo: TestModeInfo{Lifetime: LifetimeSession, LifetimeDerived: true},
	}
	otherUnf := &Mock{
		Name:         "untouched-session",
		Kind:         HTTP,
		Spec:         MockSpec{Metadata: map[string]string{"type": "config"}},
		TestModeInfo: TestModeInfo{Lifetime: LifetimeSession, LifetimeDerived: true},
	}

	t.Run("ServeAsSession", func(t *testing.T) {
		_, unf := ServeAsSession(nil, []*Mock{connMock, sessMock, otherUnf}, []string{connMock.Name, sessMock.Name})
		if len(unf) != 3 {
			t.Fatalf("len(unf) = %d, want 3", len(unf))
		}
		if unf[0].TestModeInfo.Lifetime != LifetimeConnection {
			t.Fatalf("ServeAsSession rewrote LifetimeConnection to %v", unf[0].TestModeInfo.Lifetime)
		}
		if !unf[0].TestModeInfo.IsSessionMapped {
			t.Fatal("ServeAsSession did not set IsSessionMapped on LifetimeConnection mock in unfiltered")
		}
		if unf[0] == connMock || connMock.TestModeInfo.IsSessionMapped {
			t.Fatal("ServeAsSession mutated original LifetimeConnection mock in place")
		}
		if unf[1].TestModeInfo.Lifetime != LifetimeSession || !unf[1].TestModeInfo.IsSessionMapped {
			t.Fatalf("ServeAsSession did not mark existing LifetimeSession mock IsSessionMapped: %+v", unf[1].TestModeInfo)
		}
		if unf[2].TestModeInfo.IsSessionMapped {
			t.Fatal("unrelated unfiltered mock gained IsSessionMapped")
		}
	})

	t.Run("ServeCuratedAsSession", func(t *testing.T) {
		_, unf := ServeCuratedAsSession(nil, []*Mock{connMock, sessMock, otherUnf}, []string{connMock.Name, sessMock.Name})
		if unf[0].TestModeInfo.Lifetime != LifetimeConnection || !unf[0].TestModeInfo.IsSessionMapped {
			t.Fatalf("ServeCuratedAsSession conn mock = %+v, want LifetimeConnection + IsSessionMapped=true", unf[0].TestModeInfo)
		}
		if unf[1].TestModeInfo.Lifetime != LifetimeSession || !unf[1].TestModeInfo.IsSessionMapped {
			t.Fatalf("ServeCuratedAsSession session mock = %+v, want LifetimeSession + IsSessionMapped=true", unf[1].TestModeInfo)
		}
	})
}

// TestServeAsSession_BigMockBodyHeldOnce pins that promoting a large (10 MiB+)
// mock via ServeCuratedAsSession never copies its response body — the promoted
// entry shares the exact same backing pointer/string memory.
func TestServeAsSession_BigMockBodyHeldOnce(t *testing.T) {
	const bodySize = 10 << 20 // 10 MiB
	bigBuf := make([]byte, bodySize)
	for i := 0; i < len(bigBuf); i += 4096 {
		bigBuf[i] = 'X'
	}
	bigResp := &HTTPResp{StatusCode: 200, Body: string(bigBuf)}
	orig := &Mock{
		Name: "curated-big-10mb",
		Kind: HTTP,
		Spec: MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				MetadataCuratedReadOnlyKey: "true",
			},
			HTTPResp: bigResp,
		},
	}
	orig.TestModeInfo.Lifetime = LifetimePerTest
	orig.TestModeInfo.LifetimeDerived = true
	orig.TestModeInfo.IsFiltered = true

	m := &Mapping{
		TestSetID: "test-set-big",
		Worker:    []MockEntry{{Name: orig.Name, Rule: CuratedBackgroundRule, Optional: true}},
	}
	_, unfiltered := ServeCuratedAsSession([]*Mock{orig}, nil, m.CuratedBackgroundMockNames())
	if len(unfiltered) != 1 {
		t.Fatalf("expected 1 promoted mock, got %d", len(unfiltered))
	}
	if unfiltered[0].Spec.HTTPResp != bigResp {
		t.Fatalf("ServeCuratedAsSession copied HTTPResp struct instead of sharing the single in-memory body")
	}
}

func BenchmarkMergeStartupMockNames(b *testing.B) {
	perTest := []MockEntry{{Name: "own-1"}, {Name: "own-2"}, {Name: "own-3"}}
	for _, sCount := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("S=%d", sCount), func(b *testing.B) {
			startup := make([]string, sCount)
			for i := 0; i < sCount; i++ {
				startup[i] = fmt.Sprintf("boot-%d", i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got := MergeStartupMockNames(perTest, startup)
				if len(got) != len(perTest)+sCount {
					b.Fatalf("len=%d", len(got))
				}
			}
		})
	}
}
