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
	usedMock    map[string]bool
	tracker     bool
}

func (s stubOutsideGuardDB) TrackerAhead() bool            { return s.tracker }
func (s stubOutsideGuardDB) OutsideTestView() (bool, bool) { return s.outsideView, true }
func (s stubOutsideGuardDB) InOpenTest() bool              { return s.inTest }
func (s stubOutsideGuardDB) BeforeFirstTest() bool         { return s.beforeFirst }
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
		{"in_test_write_outside_http_default_allowed", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, false, true, nil, true},
		{"in_test_write_outside_pg_default_refused", inTestDB, outsidePG, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_mysql_default_refused", inTestDB, outsideMySQL, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_redis_default_refused", inTestDB, outsideRedis, dynamicval.VerdictUnclear, false, true, nil, false},
		{"in_test_write_outside_pg_app_minted_allowed", inTestDB, outsidePG, dynamicval.VerdictAppMinted, false, true, nil, true},
		{"in_test_write_outside_pg_marked_noise_allowed", inTestDB, outsidePG, dynamicval.VerdictUnclear, true, true, nil, true},
		{"in_test_write_outside_http_refuse_override", inTestDB, outsideHTTP, dynamicval.VerdictUnclear, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteRefuse}, false},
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
