package mock

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type loadedStubMockDB struct {
	stubMockDB
	filtered   []*models.Mock
	unfiltered []*models.Mock
}

func (db loadedStubMockDB) GetFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return db.filtered, nil
}

func (db loadedStubMockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return db.unfiltered, nil
}

// TestMockReplayWithoutProvenSwitchDoesNotArmExactMatching verifies that when
// the proven switch is off, keploy mock replay stages the recorded pool without
// arming ExactMatching or an exactView, preserving released matching behaviour.
func TestMockReplayWithoutProvenSwitchDoesNotArmExactMatching(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	instr := newInstr(t, agentUpFromSetup, false, models.AppError{})
	db := loadedStubMockDB{
		filtered: []*models.Mock{
			{Name: "mock-1", Kind: models.HTTP},
			{Name: "mock-2", Kind: models.MySQL},
		},
		unfiltered: []*models.Mock{
			{Name: "mock-0", Kind: models.HTTP},
		},
	}
	cfg := instrConfig(instr, utils.Native, "true")
	cfg.Path = t.TempDir()
	svc := New(zap.NewNop(), instr, db, nil, nil, nil, cfg)

	err := svc.Replay(context.Background())
	require.NoError(t, err, "unmapped mock set must replay without refusal")

	instr.mu.Lock()
	staged := append([]models.MockFilterParams(nil), instr.stagedParams...)
	instr.mu.Unlock()
	require.Len(t, staged, 1, "UpdateMockParams must be called once to arm the pool")
	require.False(t, staged[0].ExactMatching, "mock replay without proven switch must not arm ExactMatching")
	require.Nil(t, staged[0].Exact, "mock replay must not install a single-worker exactView")
}
