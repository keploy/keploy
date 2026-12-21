package agent

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAgentDefaultConfig_UsesOnDiskPerTestMockStore verifies that an Agent
// constructed with config.New() (as `keploy agent` does without running CLI
// checkDeletedSettings) unconditionally enables the on-disk per-test mock
// store (DiskMocks) on both StoreMocksStream and BeginStoreMocks/CommitStoreMocks.
func TestAgentDefaultConfig_UsesOnDiskPerTestMockStore(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	defaultCfg := config.New()
	if !defaultCfg.Test.StrictMockWindow {
		t.Fatal("config.New().Test.StrictMockWindow = false, want true")
	}

	newDefaultAgent := func(t *testing.T, cfg *config.Config) *Agent {
		t.Helper()
		p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
		t.Cleanup(p.mm.Close)
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
		t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })
		return a
	}

	for _, tc := range []struct {
		name string
		cfg  func() *config.Config
	}{
		{
			name: "config_new_default",
			cfg:  func() *config.Config { return config.New() },
		},
		{
			name: "zero_strictMockWindow_still_spills_to_disk",
			cfg: func() *config.Config {
				c := config.New()
				c.Test.StrictMockWindow = false
				return c
			},
		},
	} {
		t.Run("StoreMocksStream/"+tc.name, func(t *testing.T) {
			a := newDefaultAgent(t, tc.cfg())
			streamMocksViaPipe(t, a, 2, 0,
				func(i int) *models.Mock {
					return makeLegacyMongoDataMock("pt-"+string(rune('a'+i)), i, 64, base)
				},
				nil,
			)
			st := loadStorage(t, a)
			if st.diskMocks == nil {
				t.Fatalf("StoreMocksStream (%s): expected on-disk per-test mock store (st.diskMocks != nil), got nil", tc.name)
			}
			if st.diskMocks.Len() != 2 {
				t.Fatalf("StoreMocksStream (%s): st.diskMocks.Len() = %d, want 2", tc.name, st.diskMocks.Len())
			}
		})

		t.Run("BeginStoreMocks/"+tc.name, func(t *testing.T) {
			a := newDefaultAgent(t, tc.cfg())
			filtered := []*models.Mock{
				makeLegacyMongoDataMock("pt-0", 0, 64, base),
				makeLegacyMongoDataMock("pt-1", 1, 64, base),
			}
			id, err := a.BeginStoreMocks(ctx, models.StoreMocksBeginReq{FilteredCount: len(filtered), UnfilteredCount: 0})
			if err != nil {
				t.Fatalf("BeginStoreMocks: %v", err)
			}
			hdr, dec := encodeBatch(t, 0, filtered)
			if _, err := a.StoreMocksBatch(ctx, id, 0, hdr, dec); err != nil {
				t.Fatalf("StoreMocksBatch: %v", err)
			}
			if err := a.CommitStoreMocks(ctx, id); err != nil {
				t.Fatalf("CommitStoreMocks: %v", err)
			}
			st := loadStorage(t, a)
			if st.diskMocks == nil {
				t.Fatalf("BeginStoreMocks (%s): expected on-disk per-test mock store (st.diskMocks != nil), got nil", tc.name)
			}
			if st.diskMocks.Len() != 2 {
				t.Fatalf("BeginStoreMocks (%s): st.diskMocks.Len() = %d, want 2", tc.name, st.diskMocks.Len())
			}
		})
	}
}
