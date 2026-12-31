package proxy

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGateA_RangeAppStartByKeysAndRequestsOnly_PreDecodeFilter verifies the
// shared pre-decode compact-metadata time filter across both
// RangeAppStartByKeys and RangeRecordedSetRequestsOnly with 3,300 pre-cutoff
// start + 26,700 post-cutoff later-pause recordings, covering:
//   - unlisted (0), partial (1), and complete (3,300) startup lists: zero
//     post-cutoff decodes, bounded start-only loads (and ~1 load on a narrow
//     key), incomplete start list never refuses;
//   - ClaimAppStartDiskMock admits pre-cutoff off-heap ExactPoolWindow
//     LifetimePerTest mocks and refuses post-cutoff ones;
//   - cutoff == 0 (no schedule): nothing skipped and appStartPreAdmit never
//     admits LifetimePerTest;
//   - RangeRecordedSetRequestsOnly at app start skips all 26,700 later-pause
//     recordings before decode AND returns whole=false (incomplete never
//     refuses), while outside app start visits all 30,000 with whole=true.
func TestGateA_RangeAppStartByKeysAndRequestsOnly_PreDecodeFilter(t *testing.T) {
	const (
		numStart = 3300
		numPause = 26700
		routeKey = "POST /own/find"
	)
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: w1Start, End: w1End},
	}

	unreg := models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		keys := []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
		if cust := m.Spec.Metadata["customer_key"]; cust != "" {
			keys = append(keys, "cust:"+cust)
		}
		return keys
	})
	defer unreg()

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		return []string{"P\x00" + string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}, false, 0
	})

	poolNames := make([]string, 0, numStart+numPause)
	startNames := make([]string, 0, numStart)
	mkMock := func(name, cust string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"customer_key":             cust,
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "/own/find",
					Header: map[string]string{"Host": "127.0.0.1:8097"},
					Body:   fmt.Sprintf(`{"customer":%q}`, cust),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       "own-" + cust,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
	}
	for i := 0; i < numStart; i++ {
		name := fmt.Sprintf("start-%05d", i)
		cust := fmt.Sprintf("cust-start-%05d", i)
		require.NoError(t, disk.Add(mkMock(name, cust, base.Add(time.Duration(i)*time.Millisecond))))
		startNames = append(startNames, name)
		poolNames = append(poolNames, name)
	}
	for i := 0; i < numPause; i++ {
		name := fmt.Sprintf("pause-%05d", i)
		cust := fmt.Sprintf("cust-pause-%05d", i)
		require.NoError(t, disk.Add(mkMock(name, cust, w1End.Add(time.Second+time.Duration(i)*time.Microsecond))))
		poolNames = append(poolNames, name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	wireMM := func(t *testing.T, withSchedule bool, startupList []string) *MockManager {
		t.Helper()
		cutoff := time.Time{}
		if withSchedule {
			cutoff = w1Start
		}
		pw, pwErr := NewExactPoolWindow(disk, 32<<20, poolNames, true, cutoff, zap.NewNop())
		require.NoError(t, pwErr)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		if withSchedule {
			mm.SeedStartupCutoff(w1Start)
			mm.SeedRecordedWindows(windows)
		}
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
		mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetAppStartDiskMetaSource(func(kind models.Kind, keys []string, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartFiltered(kind, keys, false, includeOffHeapPerTest, isResident, skipMeta, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, true)
		mm.SeedBackgroundRecordingsWithStartupOwned(nil, startupList)
		mm.SetExplicitWorkerStartupMocks(startupList)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, startupList, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	for _, tc := range []struct {
		name        string
		startupList []string
	}{
		{name: "unlisted_0", startupList: nil},
		{name: "partial_1", startupList: startNames[:1]},
		{name: "complete_3300", startupList: startNames},
	} {
		t.Run("RangeAppStartByKeys_"+tc.name, func(t *testing.T) {
			mm := wireMM(t, true, tc.startupList)

			// 1. Broad route key with new ID: visits ONLY the 3,300 pre-cutoff
			// start recordings and decodes ZERO of the 26,700 post-cutoff mocks.
			beforeBroad := disk.DiskLoads()
			visited := 0
			usedIdx, rErr := integrations.RangeAppStartByKeys(mm, models.HTTP, []string{routeKey}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lErr := load()
				require.NoError(t, lErr)
				require.NotNil(t, mk, "later-pause mock %q must be skipped before visit", name)
				require.True(t, mk.Spec.ReqTimestampMock.Before(w1Start), "visited post-cutoff mock %q", name)
				visited++
				return true
			})
			require.NoError(t, rErr)
			require.True(t, usedIdx)
			broadLoads := disk.DiskLoads() - beforeBroad
			require.Equal(t, numStart, visited, "incomplete startup list must still see all %d pre-cutoff start recordings", numStart)
			require.LessOrEqual(t, broadLoads, int64(numStart), "must never decode any of %d post-cutoff mocks", numPause)

			// 2. Narrow small key (one recorded customer): loads exactly 1 body
			// and ClaimAppStartDiskMock admits & claims it cleanly.
			beforeNarrow := disk.DiskLoads()
			var picked *models.Mock
			usedIdx, rErr = integrations.RangeAppStartByKeys(mm, models.HTTP, []string{"cust:cust-start-01234"}, func(_ string, load func() (*models.Mock, error)) bool {
				mk, lErr := load()
				require.NoError(t, lErr)
				picked = mk
				return false
			})
			require.NoError(t, rErr)
			require.True(t, usedIdx)
			require.NotNil(t, picked)
			require.Equal(t, "start-01234", picked.Name)
			require.LessOrEqual(t, disk.DiskLoads()-beforeNarrow, int64(1))

			claimed, firstUse, refused := mm.ClaimAppStartDiskMock(picked, true)
			require.True(t, claimed, "pre-cutoff off-heap ExactPoolWindow start mock must be admitted & claimed")
			require.True(t, firstUse)
			require.False(t, refused)

			// 3. Post-cutoff mock on a narrow key is skipped with 0 disk loads,
			// and ClaimAppStartDiskMock refuses a forged post-cutoff mock.
			beforePause := disk.DiskLoads()
			pauseVisited := 0
			usedIdx, rErr = integrations.RangeAppStartByKeys(mm, models.HTTP, []string{"cust:cust-pause-00010"}, func(_ string, load func() (*models.Mock, error)) bool {
				pauseVisited++
				_, _ = load()
				return true
			})
			require.NoError(t, rErr)
			require.True(t, usedIdx)
			require.Equal(t, 0, pauseVisited)
			require.Equal(t, int64(0), disk.DiskLoads()-beforePause)

			forgedPause := mkMock("pause-00010", "cust-pause-00010", w1End.Add(2*time.Second))
			claimed, _, refused = mm.ClaimAppStartDiskMock(forgedPause, true)
			require.False(t, claimed)
			require.True(t, refused)
		})
	}

	t.Run("RangeAppStartByKeys_cutoff_zero_skips_nothing_and_preAdmit_refuses_perTest", func(t *testing.T) {
		mm := wireMM(t, false, nil)
		visited := 0
		usedIdx, rErr := integrations.RangeAppStartByKeys(mm, models.HTTP, []string{"cust:cust-pause-00005"}, func(_ string, load func() (*models.Mock, error)) bool {
			mk, lErr := load()
			require.NoError(t, lErr)
			if mk != nil {
				visited++
			}
			return true
		})
		require.NoError(t, rErr)
		require.True(t, usedIdx)
		require.Equal(t, 1, visited, "cutoff==0 must not skip post-cutoff entries in metadata")

		start0 := mkMock("start-00000", "cust-start-00000", base)
		claimed, _, refused := mm.ClaimAppStartDiskMock(start0, true)
		require.False(t, claimed, "cutoff==0 must never admit LifetimePerTest in appStartPreAdmit")
		require.True(t, refused)
	})

	t.Run("RangeRecordedSetRequestsOnly_appStart_preDecode_vs_openTest_whole", func(t *testing.T) {
		mm := wireMM(t, true, nil)

		// At app start: skips all 26,700 post-cutoff mocks BEFORE decode AND
		// reports whole=false so incomplete-view callers never refuse.
		beforeStart := disk.DiskLoads()
		startVisited := 0
		whole, rErr := integrations.RangeRecordedSetRequestsOnly(mm, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
			mk, lErr := load()
			require.NoError(t, lErr)
			require.NotNil(t, mk, "later-pause mock %q must be skipped before visit", name)
			startVisited++
			return true
		})
		require.NoError(t, rErr)
		require.False(t, whole, "app-start filtered walk must still report whole=false (incomplete never refuses)")
		require.Equal(t, numStart, startVisited)
		require.LessOrEqual(t, disk.DiskLoads()-beforeStart, int64(numStart), "must decode 0 of %d post-cutoff mocks", numPause)

		// Once a test opens (!atAppStart): RangeRecordedSetRequestsOnly does
		// NOT filter globally -- visits all 30,000 recordings with whole=true.
		mm.ServeExactTest("test-1", nil)
		openVisited := 0
		whole, rErr = integrations.RangeRecordedSetRequestsOnly(mm, models.HTTP, func(_ string, _ func() (*models.Mock, error)) bool {
			openVisited++
			return true
		})
		require.NoError(t, rErr)
		require.True(t, whole, "outside app start, RangeRecordedSetRequestsOnly must remain whole=true")
		require.Equal(t, numStart+numPause, openVisited)
	})
}

// TestGateA_AppStartExempt_PreservedOnBothPreDecodeWalks verifies that
// compactDiskIndex.toDiskEntry restores appStartExempt (and startupDeclarable)
// so all four AppStartExempt post-cutoff LifetimePerTest categories
// (OpenAtStop fault, data-free SQS DeleteMessage ack, StagedAtStaging, and
// CarryOver) survive BOTH pre-decode app-start walks (RangeAppStartByKeys and
// RangeRecordedSet / RangeRecordedSetRequestsOnly), while plain post-cutoff
// LifetimePerTest recordings are still skipped before decode.
func TestGateA_AppStartExempt_PreservedOnBothPreDecodeWalks(t *testing.T) {
	unregStaged := models.RegisterStagingNeed(models.HTTP, models.StagingNeed{
		Use: models.StagingWithStartup,
		Match: func(m *models.Mock) bool {
			return m != nil && m.Name == "exempt-staged"
		},
	})
	t.Cleanup(unregStaged)
	unregCarry := models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
		return m != nil && m.Name == "exempt-carry"
	})
	t.Cleanup(unregCarry)

	t0 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := t0.Add(5 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	lateTs := w1End.Add(time.Second)

	mkLate := func(name string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     models.HTTPClient,
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: lateTs,
				ResTimestampMock: lateTs.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://exempt.internal/check",
					Header: map[string]string{"Host": "exempt.internal"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		}
		return m
	}

	openAtStop := mkLate("exempt-open-at-stop")
	openAtStop.Spec.Fault = &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}

	sqsAck := mkLate("exempt-sqs-ack")
	sqsAck.Spec.HTTPReq.Method = models.Method("POST")
	sqsAck.Spec.HTTPReq.Header["X-Amz-Target"] = "AmazonSQS.DeleteMessage"
	sqsAck.Spec.HTTPResp.Body = `{}`

	staged := mkLate("exempt-staged")
	carry := mkLate("exempt-carry")
	plainLate := mkLate("plain-late-pause")
	preStart := mkLate("pre-start-declarable")
	preStart.Spec.ReqTimestampMock = t0
	preStart.Spec.ResTimestampMock = t0.Add(time.Millisecond)

	all := []*models.Mock{preStart, openAtStop, sqsAck, staged, carry, plainLate}
	poolNames := make([]string, 0, len(all))
	for _, m := range all {
		poolNames = append(poolNames, m.Name)
	}

	unreg := models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	})
	defer unreg()

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		return []string{"P\x00" + string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}, false, 0
	})
	for _, m := range all {
		require.NoError(t, disk.Add(m))
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	// Verify startupDeclarable is restored via compact index lookup too.
	preMeta, okMeta, err := disk.LookupEntryMetaByName(preStart.Name)
	require.NoError(t, err)
	require.True(t, okMeta)
	require.True(t, preMeta.StartupDeclarable, "pre-start GET mock must preserve startupDeclarable through compactDiskIndex")

	pw, err := NewExactPoolWindow(disk, 8<<20, poolNames, true, w1Start, zap.NewNop())
	require.NoError(t, err)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(w1Start)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: w1Start, End: w1End}})
	mm.SetExactPoolWindow(pw)
	mm.SetAppStartDiskMetaSource(func(kind models.Kind, keys []string, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartFiltered(kind, keys, true, includeOffHeapPerTest, isResident, skipMeta, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	wantNames := []string{
		"pre-start-declarable",
		"exempt-open-at-stop",
		"exempt-sqs-ack",
		"exempt-staged",
		"exempt-carry",
	}

	// Walk 1: RangeAppStartByKeys (RangeKeysAppStartFiltered).
	var gotKeys []string
	walkKeys := append(models.RequestKeys(preStart), models.RequestKeys(sqsAck)...)
	usedKeyWalk, err := integrations.RangeAppStartByKeys(mm, models.HTTP, walkKeys, func(name string, load func() (*models.Mock, error)) bool {
		mk, lErr := load()
		require.NoError(t, lErr)
		if mk != nil {
			gotKeys = append(gotKeys, name)
		}
		return true
	})
	require.NoError(t, err)
	require.True(t, usedKeyWalk)
	require.ElementsMatch(t, wantNames, gotKeys, "all 4 AppStartExempt categories must survive RangeAppStartByKeys while plain-late-pause is skipped")

	// Walk 2: RangeRecordedSet and RangeRecordedSetRequestsOnly (RangeKindFiltered).
	for _, reqOnly := range []bool{false, true} {
		var gotKind []string
		var whole bool
		if reqOnly {
			whole, err = integrations.RangeRecordedSetRequestsOnly(mm, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
				mk, lErr := load()
				require.NoError(t, lErr)
				if mk != nil {
					gotKind = append(gotKind, name)
				}
				return true
			})
		} else {
			whole, err = integrations.RangeRecordedSet(mm, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
				mk, lErr := load()
				require.NoError(t, lErr)
				if mk != nil {
					gotKind = append(gotKind, name)
				}
				return true
			})
		}
		require.NoError(t, err)
		require.False(t, whole, "skipping plain-late-pause must report whole=false (reqOnly=%v)", reqOnly)
		require.ElementsMatch(t, wantNames, gotKind, "all 4 AppStartExempt categories must survive RangeKindFiltered (reqOnly=%v)", reqOnly)
	}
}
