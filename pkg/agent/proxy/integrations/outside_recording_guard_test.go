package integrations

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type stubOutsideGuardDB struct {
	MockMemDb
	outsideView  bool
	inTest       bool
	beforeFirst  bool
	strictOptOut bool
	suppressed   bool
	outsideMock  map[string]bool
	ownMock      map[string]bool
	usedMock     map[string]bool
	tracker      bool
}

func (s stubOutsideGuardDB) TrackerAhead() bool            { return s.tracker }
func (s stubOutsideGuardDB) OutsideTestView() (bool, bool) { return s.outsideView, true }
func (s stubOutsideGuardDB) InOpenTest() bool              { return s.inTest }
func (s stubOutsideGuardDB) BeforeFirstTest() bool         { return s.beforeFirst }
func (s stubOutsideGuardDB) StrictMockWindowOptedOut() bool {
	return s.strictOptOut
}
func (s stubOutsideGuardDB) ExactMatchingSuppressed() bool {
	return s.suppressed
}
func (s stubOutsideGuardDB) OwnedByOpenTest(m *models.Mock) bool {
	if m == nil || !s.inTest {
		return false
	}
	if s.ownMock != nil {
		return s.ownMock[m.Name]
	}
	return !s.outsideMock[m.Name]
}
func (s stubOutsideGuardDB) IsOutsidePoolUsed(name string) bool {
	return s.usedMock[name]
}
func (s stubOutsideGuardDB) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return m != nil && s.outsideMock[m.Name]
}

func TestAllowSingleRecordedOutsideValue_Contract(t *testing.T) {
	mk := &models.Mock{Name: "mock-7", Kind: models.MySQL}
	mkOther := &models.Mock{Name: "mock-t3-other", Kind: models.MySQL, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	outsideSet := map[string]bool{mk.Name: true}
	bootUnused := stubOutsideGuardDB{outsideView: true, beforeFirst: true, outsideMock: outsideSet}
	bootUsed := stubOutsideGuardDB{outsideView: true, beforeFirst: true, outsideMock: outsideSet, usedMock: map[string]bool{mk.Name: true}}
	gapUnused := stubOutsideGuardDB{outsideView: true, beforeFirst: false, outsideMock: outsideSet}
	inTestUnused := stubOutsideGuardDB{outsideView: false, inTest: true, beforeFirst: false, outsideMock: outsideSet}
	trackerAhead := stubOutsideGuardDB{outsideView: true, beforeFirst: true, outsideMock: outsideSet, tracker: true}

	if !AllowSingleRecordedOutsideValue(bootUnused, mk) {
		t.Fatal("expected true before first test on unused outside recording")
	}
	if AllowSingleRecordedOutsideValue(bootUnused, mkOther) {
		t.Fatal("expected false before first test on another test's unused recording")
	}
	if AllowSingleRecordedOutsideValue(bootUnused, &models.Mock{Name: "", Kind: models.MySQL}) {
		t.Fatal("expected false for unnamed recording")
	}
	if AllowSingleRecordedOutsideValue(bootUsed, mk) {
		t.Fatal("expected false before first test once recording is used")
	}
	if AllowSingleRecordedOutsideValue(gapUnused, mk) {
		t.Fatal("expected false in ordinary gap after first test")
	}
	if AllowSingleRecordedOutsideValue(inTestUnused, mk) {
		t.Fatal("expected false inside an open test")
	}
	if AllowSingleRecordedOutsideValue(trackerAhead, mk) {
		t.Fatal("expected false when tracker is ahead")
	}
	if AllowSingleRecordedOutsideValue(nil, mk) || AllowSingleRecordedOutsideValue(bootUnused, nil) {
		t.Fatal("expected false on nil db or mock")
	}
}

func TestAllowOutsideRecordingChangedValueWithKind_Contract(t *testing.T) {
	outsideHTTP := &models.Mock{Name: "mock-outside-http", Kind: models.HTTP, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsidePG := &models.Mock{Name: "mock-outside-pg", Kind: models.PostgresV3, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	ownHTTP := &models.Mock{Name: "mock-own-http", Kind: models.HTTP, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}

	inTestDB := stubOutsideGuardDB{
		outsideView: false,
		inTest:      true,
		beforeFirst: false,
		outsideMock: map[string]bool{outsideHTTP.Name: true, outsidePG.Name: true},
	}
	gapDB := stubOutsideGuardDB{
		outsideView: true,
		inTest:      false,
		beforeFirst: false,
		outsideMock: map[string]bool{outsideHTTP.Name: true, outsidePG.Name: true},
	}
	bootDB := stubOutsideGuardDB{
		outsideView: true,
		inTest:      false,
		beforeFirst: true,
		outsideMock: map[string]bool{outsideHTTP.Name: true, outsidePG.Name: true},
	}

	refusedReadKinds := []dynamicval.Kind{
		dynamicval.KindUUID,
		dynamicval.KindULID,
		dynamicval.KindObjectID,
		dynamicval.KindKSUID,
		dynamicval.KindHexID,
		dynamicval.KindPrefixedID,
		dynamicval.KindOpaqueToken,
		dynamicval.KindBase64Token,
		dynamicval.KindJWT,
		dynamicval.KindSnowflake,
		dynamicval.KindID,
		dynamicval.KindMeasured,
		dynamicval.KindNone,
	}
	for _, k := range refusedReadKinds {
		if AllowOutsideRecordingChangedValueWithKind(inTestDB, outsideHTTP, dynamicval.VerdictAppMinted, k, false, false) {
			t.Fatalf("in-test read against outside recording must refuse app-minted kind=%q", k)
		}
		if AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictAppMinted, k, false, false) {
			t.Fatalf("between-tests gap read against outside recording must refuse app-minted kind=%q", k)
		}
		if !AllowOutsideRecordingChangedValueWithKind(bootDB, outsideHTTP, dynamicval.VerdictAppMinted, k, false, false) {
			t.Fatalf("before-first-test read must remain unchanged for kind=%q", k)
		}
		if !AllowOutsideRecordingChangedValueWithKind(inTestDB, ownHTTP, dynamicval.VerdictAppMinted, k, false, false) {
			t.Fatalf("in-test read against own recording must remain untouched for kind=%q", k)
		}
		if !AllowOutsideRecordingChangedValueWithKind(inTestDB, outsideHTTP, dynamicval.VerdictAppMinted, k, true, false) {
			t.Fatalf("in-test read with markedNoise must stay allowed for kind=%q", k)
		}
		if !AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictAppMinted, k, true, false) {
			t.Fatalf("gap read with markedNoise must stay allowed for kind=%q", k)
		}
		if !AllowOutsideRecordingChangedValueWithKind(inTestDB, outsidePG, dynamicval.VerdictAppMinted, k, false, true) {
			t.Fatalf("in-test status-only write must keep app-minted kind=%q allowed", k)
		}
		if !AllowOutsideRecordingChangedValueWithKind(gapDB, outsidePG, dynamicval.VerdictAppMinted, k, false, true) {
			t.Fatalf("gap status-only write must keep app-minted kind=%q allowed", k)
		}
	}

	// Moved timestamp stays allowed on reads both inside a test and in a gap.
	if !AllowOutsideRecordingChangedValueWithKind(inTestDB, outsideHTTP, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
		t.Fatal("in-test read against outside recording must keep KindTimestamp allowed")
	}
	if !AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
		t.Fatal("gap read against outside recording must keep KindTimestamp allowed")
	}

	// Non-app-minted verdicts still follow the outside-recording rules.
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, outsideHTTP, dynamicval.VerdictUnclear, dynamicval.KindTimestamp, false, false) {
		t.Fatal("in-test read with VerdictUnclear must still be refused even if kind is KindTimestamp")
	}
	if AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("gap read against outside recording must refuse VerdictUnclear")
	}
	if AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
		t.Fatal("gap read against outside recording must refuse VerdictDifferent")
	}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, outsidePG, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("in-test PG write with VerdictUnclear must still be refused by default policy")
	}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, outsideHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("in-test HTTP status-only write with VerdictUnclear must be refused by default policy")
	}
	if AllowOutsideRecordingChangedValueWithKind(gapDB, outsidePG, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("gap PG write with VerdictUnclear must be refused by default policy")
	}
	if AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
		t.Fatal("gap HTTP write with VerdictDifferent must be refused by default policy")
	}
	if !AllowOutsideRecordingChangedValueWithKind(bootDB, outsidePG, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("before-first-test write must stay allowed")
	}
	if !AllowOutsideRecordingChangedValueWithKind(gapDB, outsideHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true, OutsideRecordingWriteAllow) {
		t.Fatal("gap HTTP write with explicit OutsideRecordingWriteAllow override must be allowed")
	}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, outsideHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true, OutsideRecordingWriteRefuse) {
		t.Fatal("in-test HTTP write with explicit OutsideRecordingWriteRefuse override must be refused")
	}
	if !AllowOutsideRecordingChangedValueWithKind(nil, outsideHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("nil db must be allowed")
	}
	if !AllowOutsideRecordingChangedValueWithKind(inTestDB, nil, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("nil mock must be allowed")
	}

	// Own recording of the running test: allowed while unused; refused once
	// used for non-HTTP/1.1 protocols, while HTTP/1.1 stays allowed as the released version.
	ownPG := &models.Mock{Name: "mock-own-pg", Kind: models.PostgresV3, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	ownMySQL := &models.Mock{Name: "mock-own-mysql", Kind: models.MySQL, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	ownGRPC := &models.Mock{Name: "mock-own-grpc", Kind: models.GRPC_EXPORT, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	ownRedis := &models.Mock{Name: "mock-own-redis", Kind: models.REDIS, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	usedInTestDB := stubOutsideGuardDB{
		outsideView: false,
		inTest:      true,
		beforeFirst: false,
		usedMock: map[string]bool{
			ownHTTP.Name:  true,
			ownPG.Name:    true,
			ownMySQL.Name: true,
			ownGRPC.Name:  true,
			ownRedis.Name: true,
		},
	}
	for _, mk := range []*models.Mock{ownPG, ownMySQL, ownGRPC, ownRedis} {
		if !AllowOutsideRecordingChangedValueWithKind(inTestDB, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("unused own recording %s must stay allowed", mk.Kind)
		}
		if AllowOutsideRecordingChangedValueWithKind(usedInTestDB, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("used own recording %s must refuse changed-value read", mk.Kind)
		}
		if AllowOutsideRecordingChangedValueWithKind(usedInTestDB, mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("used own recording %s must refuse app-minted UUID read", mk.Kind)
		}
		if !AllowOutsideRecordingChangedValueWithKind(usedInTestDB, mk, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
			t.Fatalf("used own recording %s must still allow moved KindTimestamp", mk.Kind)
		}
		if !AllowOutsideRecordingChangedValueWithKind(usedInTestDB, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, true, false) {
			t.Fatalf("used own recording %s must still allow markedNoise", mk.Kind)
		}
	}
	if AllowOutsideRecordingChangedValueWithKind(usedInTestDB, ownHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("used own HTTP/1.1 recording must refuse non-app-minted changed read (e.g. U7 -> U11)")
	}
	if AllowOutsideRecordingChangedValueWithKind(usedInTestDB, ownHTTP, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
		t.Fatal("used own HTTP/1.1 recording must refuse VerdictDifferent read")
	}
	if !AllowOutsideRecordingChangedValueWithKind(usedInTestDB, ownHTTP, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("used own HTTP/1.1 recording must allow app-minted value (e.g. own new UUID)")
	}

	// ZooKeeper own unused recording: changed reads are refused (except
	// markedNoise or moved KindTimestamp), while own changed writes are
	// answered (matching the released version 15/15 on content changes; path mismatches
	// are passed as reads or refused by the parser).
	ownZK := &models.Mock{Name: "mock-own-zk", Kind: models.Kind("ZooKeeper"), TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("ZooKeeper own unused recording must refuse VerdictUnclear read")
	}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("ZooKeeper own unused recording must refuse app-minted UUID read")
	}
	if !AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("ZooKeeper own unused recording must allow own changed write")
	}
	if !AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
		t.Fatal("ZooKeeper own unused recording must keep moved KindTimestamp read allowed")
	}
	if !AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictUnclear, dynamicval.KindNone, true, false) {
		t.Fatal("ZooKeeper own unused recording must keep markedNoise allowed")
	}
	if !AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
		t.Fatal("ZooKeeper own unused status-only write with VerdictAppMinted must stay allowed")
	}

	// Recording owned by ANOTHER test (!own && !outside): refused in a gap AND
	// inside a different open test for both reads and writes, except marked
	// noise, moved KindTimestamp, or status-only VerdictAppMinted write.
	otherTestOwn := &models.Mock{Name: "mock-t2-own", Kind: models.PostgresV3, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	inT1WithOwnMap := stubOutsideGuardDB{
		outsideView: false,
		inTest:      true,
		ownMock:     map[string]bool{ownPG.Name: true},
		outsideMock: map[string]bool{outsidePG.Name: true},
	}
	for _, tc := range []struct {
		label string
		db    MockMemDb
	}{
		{"gap_after_t1_other_test_mock", gapDB},
		{"inside_t1_other_test_mock", inT1WithOwnMap},
	} {
		if AllowOutsideRecordingChangedValueWithKind(tc.db, otherTestOwn, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("%s: read with VerdictUnclear against another test's recording must be refused", tc.label)
		}
		if AllowOutsideRecordingChangedValueWithKind(tc.db, otherTestOwn, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: read with app-minted UUID against another test's recording must be refused", tc.label)
		}
		if AllowOutsideRecordingChangedValueWithKind(tc.db, otherTestOwn, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
			t.Fatalf("%s: non-app-minted write against another test's recording must be refused", tc.label)
		}
		if !AllowOutsideRecordingChangedValueWithKind(tc.db, otherTestOwn, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
			t.Fatalf("%s: moved KindTimestamp read must stay allowed", tc.label)
		}
		if !AllowOutsideRecordingChangedValueWithKind(tc.db, otherTestOwn, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
			t.Fatalf("%s: status-only write with VerdictAppMinted must stay allowed", tc.label)
		}
		if !AllowOutsideRecordingChangedValueWithKind(tc.db, otherTestOwn, dynamicval.VerdictUnclear, dynamicval.KindNone, true, false) {
			t.Fatalf("%s: markedNoise must stay allowed", tc.label)
		}
	}

	// Before first test: unused outside recordings stay allowed; used outside
	// recordings are refused for MySQL/gRPC/Postgres/Mongo and stay allowed
	// for Redis/HTTP/HTTP2/Generic (matching the released version).
	outsideMySQL := &models.Mock{Name: "mock-outside-mysql", Kind: models.MySQL, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideGRPC := &models.Mock{Name: "mock-outside-grpc", Kind: models.GRPC_EXPORT, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideMongo := &models.Mock{Name: "mock-outside-mongo", Kind: models.Mongo, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideRedis := &models.Mock{Name: "mock-outside-redis", Kind: models.REDIS, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideH2 := &models.Mock{Name: "mock-outside-h2", Kind: models.HTTP2, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideGeneric := &models.Mock{Name: "mock-outside-generic", Kind: models.GENERIC, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	bootUsedDB := stubOutsideGuardDB{
		outsideView: true,
		inTest:      false,
		beforeFirst: true,
		outsideMock: map[string]bool{
			outsidePG.Name:      true,
			outsideMySQL.Name:   true,
			outsideGRPC.Name:    true,
			outsideMongo.Name:   true,
			outsideRedis.Name:   true,
			outsideHTTP.Name:    true,
			outsideH2.Name:      true,
			outsideGeneric.Name: true,
		},
		usedMock: map[string]bool{
			outsidePG.Name:      true,
			outsideMySQL.Name:   true,
			outsideGRPC.Name:    true,
			outsideMongo.Name:   true,
			outsideRedis.Name:   true,
			outsideHTTP.Name:    true,
			outsideH2.Name:      true,
			outsideGeneric.Name: true,
		},
	}
	for _, mk := range []*models.Mock{outsidePG, outsideMySQL, outsideGRPC, outsideMongo} {
		if AllowOutsideRecordingChangedValueWithKind(bootUsedDB, mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("before-first-test used outside recording %s must refuse changed-value read", mk.Kind)
		}
		if AllowOutsideRecordingChangedValueWithKind(bootUsedDB, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("before-first-test used outside recording %s must refuse unclear read", mk.Kind)
		}
	}
	for _, mk := range []*models.Mock{outsideRedis, outsideHTTP, outsideH2, outsideGeneric} {
		if !AllowOutsideRecordingChangedValueWithKind(bootUsedDB, mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("before-first-test used outside recording %s must preserve the released version behavior", mk.Kind)
		}
	}

	// strictMockWindow: false opt-out bypasses the entrance completely so
	// legacy matching runs untouched across reads, writes, and single-value
	// outside checks.
	optOutInTestDB := inTestDB
	optOutInTestDB.strictOptOut = true
	if !AllowOutsideRecordingChangedValueWithKind(optOutInTestDB, outsidePG, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
		t.Fatal("strictMockWindow opt-out must bypass entrance for in-test outside read")
	}
	if !AllowOutsideRecordingChangedValueWithKind(optOutInTestDB, outsidePG, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
		t.Fatal("strictMockWindow opt-out must bypass entrance for in-test outside write")
	}
	if !AllowOutsideRecordingChangedValueWithKind(optOutInTestDB, otherTestOwn, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
		t.Fatal("strictMockWindow opt-out must bypass entrance for another test's recording")
	}
	if !AllowSingleRecordedOutsideValue(optOutInTestDB, outsidePG) {
		t.Fatal("strictMockWindow opt-out must bypass AllowSingleRecordedOutsideValue")
	}

	// Serving a masked answer NEVER disables exact matching or bypasses the
	// outside-recording guard (even if a legacy test double returns true from
	// ExactMatchingSuppressed).
	suppressedInTestDB := inTestDB
	suppressedInTestDB.suppressed = true
	if AllowOutsideRecordingChangedValueWithKind(suppressedInTestDB, outsidePG, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
		t.Fatal("ExactMatchingSuppressed must NOT bypass entrance for in-test outside read")
	}
	suppressedOtherTestDB := inT1WithOwnMap
	suppressedOtherTestDB.suppressed = true
	if AllowOutsideRecordingChangedValueWithKind(suppressedOtherTestDB, otherTestOwn, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
		t.Fatal("ExactMatchingSuppressed must NOT bypass entrance for another test's recording")
	}
	if AllowSingleRecordedOutsideValue(suppressedInTestDB, outsidePG) {
		t.Fatal("ExactMatchingSuppressed must NOT bypass AllowSingleRecordedOutsideValue")
	}

	// Strictly before the first test, another test's recording (!own && !outside)
	// stays refused for changed reads and non-app-minted writes (verified live
	// against the released version PostgreSQL 5/5 refusal), while moved KindTimestamp,
	// markedNoise, and status-only VerdictAppMinted writes stay allowed.
	testOwnedPG := &models.Mock{Name: "mock-t1-pg", Kind: models.PostgresV3, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	if AllowOutsideRecordingChangedValueWithKind(bootDB, testOwnedPG, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("before-first-test test-owned PG recording must refuse changed UUID read")
	}
	if AllowOutsideRecordingChangedValueWithKind(bootDB, testOwnedPG, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("before-first-test test-owned PG recording must refuse non-app-minted write")
	}
	if !AllowOutsideRecordingChangedValueWithKind(bootDB, testOwnedPG, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
		t.Fatal("before-first-test test-owned PG recording must keep KindTimestamp allowed")
	}
	if !AllowOutsideRecordingChangedValueWithKind(bootDB, testOwnedPG, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
		t.Fatal("before-first-test test-owned PG recording must keep VerdictAppMinted status-only write allowed")
	}
}

type nilEmbeddedMockMemDbStub struct {
	MockMemDb
}

func (nilEmbeddedMockMemDbStub) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{}
}

type windowSnapshotOnlyStubDB struct {
	MockMemDb
	ws      models.WindowSnapshot
	ownMock map[string]bool
}

func (s windowSnapshotOnlyStubDB) WindowSnapshot() models.WindowSnapshot { return s.ws }
func (s windowSnapshotOnlyStubDB) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && s.ownMock[m.Name]
}

func TestOutsideRecordingGuard_WindowSnapshotOnlyStubOwnsInOpenTest(t *testing.T) {
	ownMk := &models.Mock{
		Name:         "mock-own-pg",
		Kind:         models.PostgresV3,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	db := windowSnapshotOnlyStubDB{
		ws:      models.WindowSnapshot{Active: true, FirstTestFired: true},
		ownMock: map[string]bool{ownMk.Name: true},
	}
	if !AllowOutsideRecordingChangedValueWithKind(db, ownMk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("windowSnapshotOnlyStubDB with WindowSnapshot().Active=true must classify owned mock as own (not another test's)")
	}
	otherMk := &models.Mock{
		Name:         "mock-other-pg",
		Kind:         models.PostgresV3,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	if AllowOutsideRecordingChangedValueWithKind(db, otherMk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("windowSnapshotOnlyStubDB must still refuse unowned per-test recording on VerdictUnclear")
	}
}

func TestOutsideRecordingGuard_NilEmbeddedMockMemDbNeverPanics(t *testing.T) {
	db := nilEmbeddedMockMemDbStub{}
	mk := &models.Mock{
		Name:         "mock-nil-stub",
		Kind:         models.PostgresV3,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	_ = IsOutsideEveryTestRecording(db, mk)
	_ = IsRecordingUsed(db, mk)
	_ = AllowOutsideRecordingChangedValueWithKind(db, mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false)
	_ = AllowSingleRecordedOutsideValue(db, mk)
}

type bareActiveWindowStubDB struct {
	MockMemDb
}

func (bareActiveWindowStubDB) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{Active: true, FirstTestFired: true}
}

func TestOutsideRecordingGuard_BareWrapperWithoutOwnerCapabilitiesRefusesInTest(t *testing.T) {
	db := bareActiveWindowStubDB{}
	mk := &models.Mock{
		Name:         "mock-worker-other",
		Kind:         models.PostgresV3,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	if AllowOutsideRecordingChangedValueWithKind(db, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("bare wrapper without TestOwner/OutsideEveryTestRecordingChecker must refuse changed read inside open test")
	}
	if AllowOutsideRecordingChangedValueWithKind(db, mk, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("bare wrapper without TestOwner/OutsideEveryTestRecordingChecker must refuse changed write inside open test")
	}
}
