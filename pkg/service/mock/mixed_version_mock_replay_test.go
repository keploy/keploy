package mock

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type mockExactProberInstr struct {
	*composeInstr
	probes             int
	startupHealthReads int
	ackOnStoreMocks    bool
}

func (s *mockExactProberInstr) SupportsExactServing(_ context.Context) (bool, error) {
	s.probes++
	return false, errors.New("health probe must not be called when proven switch is off")
}

func (s *mockExactProberInstr) AgentVersion() string { return "v3.13.24" }

func (s *mockExactProberInstr) TakeStartupHealth() http.Header {
	s.startupHealthReads++
	return nil
}

func (s *mockExactProberInstr) AgentStoreMocksExactAck() bool {
	return s.ackOnStoreMocks
}

// TestMockReplayWithoutProvenSwitchSkipsExactProbeAndIgnoresMismatch verifies
// that when KEPLOY_PROVEN is off, keploy mock replay neither probes /agent/health
// for exact serving nor fails on StoreMocks exact-ack mismatch, and arms the
// pool with ExactMatching: false.
func TestMockReplayWithoutProvenSwitchSkipsExactProbeAndIgnoresMismatch(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	base := newInstr(t, agentUpFromSetup, false, models.AppError{})
	instr := &mockExactProberInstr{
		composeInstr:    base,
		ackOnStoreMocks: true,
	}
	db := loadedStubMockDB{
		filtered: []*models.Mock{
			{Name: "mock-1", Kind: models.HTTP},
		},
	}
	cfg := instrConfig(base, utils.Native, "true")
	cfg.Path = t.TempDir()
	svc := New(zap.NewNop(), instr, db, nil, nil, nil, cfg)

	err := svc.Replay(context.Background())
	require.NoError(t, err, "mock replay without proven switch must not probe or fail on mismatch")
	require.Equal(t, 0, instr.probes, "SupportsExactServing must not be called when proven switch is off")
	require.Equal(t, 0, instr.startupHealthReads, "TakeStartupHealth must not be called when proven switch is off")

	base.mu.Lock()
	staged := append([]models.MockFilterParams(nil), base.stagedParams...)
	base.mu.Unlock()
	require.Len(t, staged, 1)
	require.False(t, staged[0].ExactMatching)
	require.Nil(t, staged[0].Exact)
}
