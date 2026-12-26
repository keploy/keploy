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
	outsideMock map[string]bool
	tracker     bool
}

func (s stubOutsideGuardDB) TrackerAhead() bool                  { return s.tracker }
func (s stubOutsideGuardDB) OutsideTestView() (bool, bool)       { return s.outsideView, true }
func (s stubOutsideGuardDB) InOpenTest() bool                    { return s.inTest }
func (s stubOutsideGuardDB) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return m != nil && s.outsideMock[m.Name]
}

func TestAllowOutsideRecordingChangedValue_Contract(t *testing.T) {
	outsideMk := &models.Mock{Name: "mock-outside", TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession}}
	ownMk := &models.Mock{Name: "mock-own", TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest}}

	inTestDB := stubOutsideGuardDB{
		outsideView: false,
		inTest:      true,
		outsideMock: map[string]bool{outsideMk.Name: true},
	}
	outsideDB := stubOutsideGuardDB{
		outsideView: true,
		inTest:      false,
		outsideMock: map[string]bool{outsideMk.Name: true},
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
		{"in_test_read_outside_unclear_refused", inTestDB, outsideMk, dynamicval.VerdictUnclear, false, false, nil, false},
		{"in_test_read_outside_different_refused", inTestDB, outsideMk, dynamicval.VerdictDifferent, false, false, nil, false},
		{"in_test_read_outside_app_minted_allowed", inTestDB, outsideMk, dynamicval.VerdictAppMinted, false, false, nil, true},
		{"in_test_read_outside_marked_noise_unclear_allowed", inTestDB, outsideMk, dynamicval.VerdictUnclear, true, false, nil, true},
		{"in_test_read_outside_marked_noise_different_allowed", inTestDB, outsideMk, dynamicval.VerdictDifferent, true, false, nil, true},
		{"in_test_read_own_unclear_allowed", inTestDB, ownMk, dynamicval.VerdictUnclear, false, false, nil, true},
		{"outside_test_read_outside_unclear_allowed", outsideDB, outsideMk, dynamicval.VerdictUnclear, false, false, nil, true},
		{"in_test_write_outside_default_policy_allowed", inTestDB, outsideMk, dynamicval.VerdictUnclear, false, true, nil, true},
		{"in_test_write_outside_refuse_policy_refused", inTestDB, outsideMk, dynamicval.VerdictUnclear, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteRefuse}, false},
		{"in_test_write_outside_refuse_policy_app_minted_allowed", inTestDB, outsideMk, dynamicval.VerdictAppMinted, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteRefuse}, true},
		{"in_test_write_outside_refuse_policy_marked_noise_allowed", inTestDB, outsideMk, dynamicval.VerdictUnclear, true, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteRefuse}, true},
		{"in_test_write_own_refuse_policy_allowed", inTestDB, ownMk, dynamicval.VerdictUnclear, false, true, []OutsideRecordingWritePolicy{OutsideRecordingWriteRefuse}, true},
		{"nil_db_allowed", nil, outsideMk, dynamicval.VerdictUnclear, false, false, nil, true},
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
