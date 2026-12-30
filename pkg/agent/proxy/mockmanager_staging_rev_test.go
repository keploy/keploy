package proxy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func registerTestMySQLWindowExtractor(t *testing.T) {
	t.Helper()
	if integrations.WindowKindEvictable(models.MySQL) {
		return
	}
	unreg := integrations.RegisterWindowKeyExtractor(models.MySQL, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || len(m.Spec.MySQLRequests) == 0 {
			return nil, true, 0
		}
		if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil && strings.TrimSpace(qp.Query) != "" {
			return []string{"Q\x00" + strings.TrimSpace(qp.Query)}, false, 1
		}
		return nil, true, 0
	})
	t.Cleanup(unreg)
}

func makeTestMySQLMock(name, query string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "mocks",
			},
			MySQLRequests: []mysql.Request{
				{
					Header: &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{
						Command: 0x03,
						Query:   query,
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimeSession,
			IsFiltered: false,
		},
	}
}

// TestMockManager_MySQLCohortLoadDuringStagingAdvancesRevisionByKind verifies
// that raising the staging counter during SetMocksWithWindow keeps
// OutsidePoolRevision and OutsidePoolStructuralRevision at RestagedGeneration
// while RevisionByKind continues to reflect real cohort loads (matching
// mysql/replayer/match.go's revBefore != revAfter check after
// EnsureWindowCohort).
func TestMockManager_MySQLCohortLoadDuringStagingAdvancesRevisionByKind(t *testing.T) {
	registerTestMySQLWindowExtractor(t)
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	const sqlQuery = "SELECT val FROM staging_rev_items WHERE id = 42"
	rec := makeTestMySQLMock("mysql-staging-cohort-rec", sqlQuery, t0.Add(time.Second))
	winKeys, _, _ := integrations.ExtractWindowKeys(rec)
	require.NotEmpty(t, winKeys)
	winKey := winKeys[0]

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	require.NoError(t, disk.Add(rec))
	// Add enough later-timestamp MySQL mocks to exceed the 32 KiB window budget
	// so rec is genuinely off-heap when test 1 slides to t0+180s.
	pad := strings.Repeat("p", 1024)
	for i := 0; i < 220; i++ {
		filler := makeTestMySQLMock(
			fmt.Sprintf("mysql-filler-%03d", i),
			fmt.Sprintf("SELECT '%s' FROM filler WHERE k = %d", pad, i),
			t0.Add(time.Duration(20+i)*time.Second),
		)
		require.NoError(t, disk.Add(filler))
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	uw, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	require.NoError(t, err)
	mm.SetUnfilteredWindow(uw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	// Stage test 1 around t0+180s so startupBandCutoff is set and rec (at t0+1s)
	// is evicted off-heap while uw stays published.
	mm.SetMocksWithWindow(nil, nil, t0.Add(180*time.Second), t0.Add(190*time.Second))

	uw.mu.Lock()
	_, recResidentBefore := uw.residentByName[rec.Name]
	uw.mu.Unlock()
	require.False(t, recResidentBefore, "precondition: target MySQL recording must start off-heap")

	hookRan := false
	mm.beforePublishStartupHook = func() {
		hookRan = true

		outBefore, okOut := integrations.OutsidePoolRevision(mm, models.MySQL)
		require.True(t, okOut)
		require.Equal(t, integrations.RestagedGeneration, outBefore,
			"OutsidePoolRevision must report RestagedGeneration while staging is in progress")
		require.Equal(t, integrations.RestagedGeneration, mm.OutsidePoolStructuralRevision(models.MySQL),
			"OutsidePoolStructuralRevision must report RestagedGeneration while staging is in progress")

		revBefore := mm.RevisionByKind(models.MySQL)
		require.True(t, integrations.KeptGeneration(revBefore),
			"RevisionByKind must stay a real revision (not RestagedGeneration=%d) during staging, got %d",
			integrations.RestagedGeneration, revBefore)

		require.NoError(t, integrations.EnsureWindowCohort(mm, models.MySQL, winKey))

		revAfter := mm.RevisionByKind(models.MySQL)
		require.True(t, integrations.KeptGeneration(revAfter),
			"RevisionByKind after cohort load must stay a real kept revision, got %d", revAfter)
		require.NotEqual(t, revBefore, revAfter,
			"MySQL cohort load during staging must advance RevisionByKind so match.go retries the newly loaded recording")
		require.Greater(t, revAfter, revBefore)

		outAfter, _ := integrations.OutsidePoolRevision(mm, models.MySQL)
		require.Equal(t, integrations.RestagedGeneration, outAfter,
			"OutsidePoolRevision must remain RestagedGeneration until staging finishes")
	}

	// Stage test 2 while retaining the published startup + UnfilteredWindow so
	// EnsureWindowCohort loads the off-heap MySQL cohort mid-staging.
	require.NoError(t, mm.SetMocksWithWindowRetainingStartup(nil, nil, t0.Add(195*time.Second), t0.Add(205*time.Second), true))
	mm.beforePublishStartupHook = nil
	require.True(t, hookRan)

	// Confirm the loaded MySQL mock is resident in unfiltered mocks.
	unfiltered, err := mm.GetUnFilteredMocks()
	require.NoError(t, err)
	found := false
	for _, mk := range unfiltered {
		if mk != nil && mk.Name == rec.Name {
			found = true
			break
		}
	}
	require.True(t, found, "MySQL cohort recording loaded during staging must be resident")

	// Outside of staging, OutsidePoolRevision and OutsidePoolStructuralRevision
	// return real kept revisions, while outsidePoolSwapping still forces
	// RevisionByKind to RestagedGeneration (exact faab800e57 semantics).
	outPost, okPost := integrations.OutsidePoolRevision(mm, models.MySQL)
	require.True(t, okPost)
	require.True(t, integrations.KeptGeneration(outPost))
	require.True(t, integrations.KeptGeneration(mm.OutsidePoolStructuralRevision(models.MySQL)))

	mm.outsidePoolSwapping.Add(1)
	require.Equal(t, integrations.RestagedGeneration, mm.RevisionByKind(models.MySQL))
	require.Equal(t, integrations.RestagedGeneration, mm.OutsidePoolRevision(models.MySQL))
	require.Equal(t, integrations.RestagedGeneration, mm.OutsidePoolStructuralRevision(models.MySQL))
	mm.outsidePoolSwapping.Add(-1)
	require.True(t, integrations.KeptGeneration(mm.RevisionByKind(models.MySQL)))
}

// TestMockManager_ShapeBucketBuildPausedInBeforePublishStartupNotCached
// verifies that a ShapeBucketIndex build running while SetMocksWithWindow is
// paused in beforePublishStartupHook observes OutsidePoolRevision ==
// RestagedGeneration, returns Complete=false without caching an unpublished or
// outgoing snapshot under the new set's key, and lets the post-staging build
// cache the real set-2 index.
func TestMockManager_ShapeBucketBuildPausedInBeforePublishStartupNotCached(t *testing.T) {
	registerTestMySQLWindowExtractor(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)

	rec1 := makeTestMySQLMock("set1-rec", "SELECT v FROM items WHERE id = 'k1'", t0.Add(time.Second))
	rec2 := makeTestMySQLMock("set2-rec", "SELECT v FROM items WHERE id = 'k2'", t0.Add(2*time.Second))
	disk1 := buildTestDiskWithPool(t, []*models.Mock{rec1})
	disk2 := buildTestDiskWithPool(t, []*models.Mock{rec2})

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	pw1, err := NewExactPoolWindow(disk1, 32<<20, []string{rec1.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)
	mm.SetExactPoolWindow(pw1)
	mm.ServeExactPool(models.PoolKeyNone, []string{rec1.Name})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))

	makeCfg := func(recs []*models.Mock) integrations.ShapeBucketConfig {
		return integrations.ShapeBucketConfig{
			Kind:    models.MySQL,
			SubKind: 1,
			IsWrite: false,
			Shape:   "SELECT v FROM items WHERE id = ?",
			ViewTag: "before-publish-hook",
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, mk := range recs {
					if !visit(mk) {
						return nil
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				val := ""
				if m != nil && len(m.Spec.MySQLRequests) > 0 {
					if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil {
						val = qp.Query
					}
				}
				return integrations.ShapeBucketExtracted{
					Slots: []integrations.ShapeBucketSlot{
						{FieldName: "id", Value: val, Class: integrations.ShapeBucketSlotPlain},
					},
				}
			},
		}
	}

	// Stage set 2 with beforePublishStartupHook running after StagingEpoch and
	// RecordedSetGen already advanced for set 2, while pw2 is still unpublished.
	pw2, err := NewExactPoolWindow(disk2, 32<<20, []string{rec2.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)
	mm.ArmSetFence()
	mm.ResetForReplaySession()
	mm.SetExactPoolWindow(pw2)
	mm.ServeExactPool(models.PoolKeyNone, []string{rec2.Name})

	hookRan := false
	mm.beforePublishStartupHook = func() {
		hookRan = true
		require.False(t, pw2.published.Load(), "pw2 must remain unpublished in beforePublishStartupHook")

		// A build triggered in beforePublishStartupHook reads the outgoing /
		// unpublished pool (empty here). Without the staging counter,
		// OutsidePoolRevision would look stable and GetOrBuildShapeBucketIndex
		// would return Complete=true and cache the empty index under set 2's key.
		idx, fromCache, buildErr := integrations.GetOrBuildShapeBucketIndex(ctx, mm, makeCfg(nil))
		require.NoError(t, buildErr)
		require.False(t, fromCache, "mid-staging build must not hit cache")
		require.NotNil(t, idx)
		require.False(t, idx.Complete,
			"ShapeBucketIndex build paused in beforePublishStartupHook must return Complete=false and never cache an unpublished snapshot")

		require.Equal(t, integrations.RestagedGeneration, mm.OutsidePoolRevision(models.MySQL),
			"OutsidePoolRevision must be RestagedGeneration in beforePublishStartupHook")
		require.Equal(t, integrations.RestagedGeneration, mm.OutsidePoolStructuralRevision(models.MySQL),
			"OutsidePoolStructuralRevision must be RestagedGeneration in beforePublishStartupHook")
	}

	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.beforePublishStartupHook = nil
	require.True(t, hookRan)

	// After SetMocksWithWindow finishes, the first post-staging build must miss
	// the cache and populate the real set-2 index.
	idx2, fromCache2, err2 := integrations.GetOrBuildShapeBucketIndex(ctx, mm, makeCfg([]*models.Mock{rec2}))
	require.NoError(t, err2)
	require.False(t, fromCache2, "first post-staging build must not reuse anything cached during staging")
	require.NotNil(t, idx2)
	require.True(t, idx2.Complete)
	require.Equal(t, 1, idx2.NumRecs)
	require.Equal(t, rec2.Name, idx2.RecName(0))

	idx3, fromCache3, err3 := integrations.GetOrBuildShapeBucketIndex(ctx, mm, makeCfg([]*models.Mock{rec2}))
	require.NoError(t, err3)
	require.True(t, fromCache3)
	require.Same(t, idx2, idx3)
}
