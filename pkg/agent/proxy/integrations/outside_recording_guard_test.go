package integrations

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type stubOutsideGuardDB struct {
	MockMemDb
	outsideView bool
	inTest      bool
	beforeFirst bool
	outsideMock map[string]bool
	ownMock     map[string]bool
	usedMock    map[string]bool
	tracker     bool
}

func (s stubOutsideGuardDB) TrackerAhead() bool            { return s.tracker }
func (s stubOutsideGuardDB) OutsideTestView() (bool, bool) { return s.outsideView, true }
func (s stubOutsideGuardDB) InOpenTest() bool              { return s.inTest }
func (s stubOutsideGuardDB) BeforeFirstTest() bool         { return s.beforeFirst }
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

func TestAllowOutsideRecordingChangedValue_Contract(t *testing.T) {
	outsideHTTP := &models.Mock{Name: "mock-outside-http", Kind: models.HTTP, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsidePG := &models.Mock{Name: "mock-outside-pg", Kind: models.PostgresV3, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideMySQL := &models.Mock{Name: "mock-outside-mysql", Kind: models.MySQL, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideRedis := &models.Mock{Name: "mock-outside-redis", Kind: models.REDIS, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	ownMk := &models.Mock{Name: "mock-own", Kind: models.PostgresV3, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}

	inTestDB := stubOutsideGuardDB{
		outsideView: false,
		inTest:      true,
		outsideMock: map[string]bool{
			outsideHTTP.Name:  true,
			outsidePG.Name:    true,
			outsideMySQL.Name: true,
			outsideRedis.Name: true,
		},
	}
	outsideDB := stubOutsideGuardDB{
		outsideView: true,
		inTest:      false,
		outsideMock: map[string]bool{outsideHTTP.Name: true, outsidePG.Name: true},
	}

	cases := []struct {
		name        string
		db          MockMemDb
		mk          *models.Mock
		verdict     dynamicval.Verdict
		markedNoise bool
		isWrite     bool
		policy      []OutsideRecordingWritePolicy
		want        bool
	}{
		{"in_test_read_outside_unclear_refused", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, false, false, nil, false},
		{"in_test_read_outside_different_refused", inTestDB, outsideHTTP, dynamicval.VerdictDifferent, false, false, nil, false},
		{"in_test_read_outside_app_minted_allowed", inTestDB, outsideHTTP, dynamicval.VerdictAppMinted, false, false, nil, true},
		{"in_test_read_outside_marked_noise_unclear_allowed", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, true, false, nil, true},
		{"in_test_read_outside_marked_noise_different_allowed", inTestDB, outsideHTTP, dynamicval.VerdictDifferent, true, false, nil, true},
		{"in_test_read_own_unclear_allowed", inTestDB, ownMk, dynamicval.VerdictUnclear, false, false, nil, true},
		{"outside_test_read_outside_unclear_allowed", outsideDB, outsideHTTP, dynamicval.VerdictUnclear, false, false, nil, true},
		{"in_test_write_outside_http_default_refused", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_pg_default_refused", inTestDB, outsidePG, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_mysql_default_refused", inTestDB, outsideMySQL, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_redis_default_refused", inTestDB, outsideRedis, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_pg_app_minted_allowed", inTestDB, outsidePG, dynamicval.VerdictAppMinted, false, true, nil, true},
		{"in_test_write_outside_pg_marked_noise_allowed", inTestDB, outsidePG, dynamicval.VerdictUnclear, true, true, nil, true},
		{"in_test_write_outside_http_refuse_override", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteRefuse}, false},
		{"in_test_write_outside_http_allow_override", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteAllow}, true},
		{"in_test_write_outside_pg_allow_override", inTestDB, outsidePG, dynamicval.VerdictUnclear, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteAllow}, true},
		{"in_test_write_own_pg_allowed", inTestDB, ownMk, dynamicval.VerdictUnclear, false, true, nil, true},
		{"nil_db_allowed", nil, outsideHTTP, dynamicval.VerdictUnclear, false, false, nil, true},
		{"nil_mock_allowed", inTestDB, nil, dynamicval.VerdictUnclear, false, false, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AllowOutsideRecordingChangedValue(tc.db, tc.mk, tc.verdict, tc.markedNoise, tc.isWrite, tc.policy...); got != tc.want {
				t.Fatalf("AllowOutsideRecordingChangedValue = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAllowSingleRecordedOutsideValue_Contract(t *testing.T) {
	mk := &models.Mock{Name: "mock-7", Kind: models.MySQL}
	bootUnused := stubOutsideGuardDB{outsideView: true, beforeFirst: true}
	bootUsed := stubOutsideGuardDB{outsideView: true, beforeFirst: true, usedMock: map[string]bool{mk.Name: true}}
	gapUnused := stubOutsideGuardDB{outsideView: true, beforeFirst: false}
	inTestUnused := stubOutsideGuardDB{outsideView: false, inTest: true, beforeFirst: false}
	trackerAhead := stubOutsideGuardDB{outsideView: true, beforeFirst: true, tracker: true}

	if !AllowSingleRecordedOutsideValue(bootUnused, mk) {
		t.Fatal("expected true before first test on unused recording")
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

	// Own recording of the running test: allowed while unused; refused once
	// used for non-HTTP/1.1 protocols, while HTTP/1.1 stays allowed as v3.13.23.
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

	// ZooKeeper own unused recording with a changed value is refused (except
	// markedNoise, moved KindTimestamp, or status-only app-minted write).
	ownZK := &models.Mock{Name: "mock-own-zk", Kind: models.Kind("ZooKeeper"), TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("ZooKeeper own unused recording must refuse VerdictUnclear read")
	}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("ZooKeeper own unused recording must refuse app-minted UUID read")
	}
	if AllowOutsideRecordingChangedValueWithKind(inTestDB, ownZK, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("ZooKeeper own unused recording must refuse non-app-minted write")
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
	// for Redis/HTTP/HTTP2 (matching v3.13.23).
	outsideMySQL := &models.Mock{Name: "mock-outside-mysql", Kind: models.MySQL, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideGRPC := &models.Mock{Name: "mock-outside-grpc", Kind: models.GRPC_EXPORT, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideMongo := &models.Mock{Name: "mock-outside-mongo", Kind: models.Mongo, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideRedis := &models.Mock{Name: "mock-outside-redis", Kind: models.REDIS, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	outsideH2 := &models.Mock{Name: "mock-outside-h2", Kind: models.HTTP2, TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	bootUsedDB := stubOutsideGuardDB{
		outsideView: true,
		inTest:      false,
		beforeFirst: true,
		outsideMock: map[string]bool{
			outsidePG.Name:    true,
			outsideMySQL.Name: true,
			outsideGRPC.Name:  true,
			outsideMongo.Name: true,
			outsideRedis.Name: true,
			outsideHTTP.Name:  true,
			outsideH2.Name:    true,
		},
		usedMock: map[string]bool{
			outsidePG.Name:    true,
			outsideMySQL.Name: true,
			outsideGRPC.Name:  true,
			outsideMongo.Name: true,
			outsideRedis.Name: true,
			outsideHTTP.Name:  true,
			outsideH2.Name:    true,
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
	for _, mk := range []*models.Mock{outsideRedis, outsideHTTP, outsideH2} {
		if !AllowOutsideRecordingChangedValueWithKind(bootUsedDB, mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("before-first-test used outside recording %s must preserve v3.13.23 behavior", mk.Kind)
		}
	}
}

type nilEmbeddedMockMemDbStub struct {
	MockMemDb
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
	_ = AllowOutsideRecordingChangedValue(db, mk, dynamicval.VerdictUnclear, false, false)
	_ = AllowOutsideRecordingChangedValueWithKind(db, mk, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false)
	_ = AllowSingleRecordedOutsideValue(db, mk)
}
