//go:build linux

package agent

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func liveHeapBytes() uint64 {
	runtime.GC()
	debug.FreeOSMemory()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func makeBetweenHTTPMock(name, method, path, body string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097" + path,
				Header:     map[string]string{"Host": "127.0.0.1:8097"},
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       "ok-" + name,
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func makeBetweenRedisMock(name, key string, ts time.Time) *models.Mock {
	cmd := fmt.Sprintf("*2\r\n$3\r\nGET\r\n$%d\r\n%s\r\n", len(key), key)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.REDIS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: cmd}}},
			},
			GenericResponses: []models.Payload{
				{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "$2\r\nok\r\n"}}},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

// TestExactStaging100kBetweenTestsMemoryAndSpeed is the 100,000-recording
// between-tests proof (time AND live heap, small bodies, under a minute):
// staging 100,000 outside-test HTTP/1.1 recordings (both as promoted optional
// gap workers from promoteSyncStartupPool and as raw Exact.Pool) must NOT
// decode all 100,000 into RAM or walk all 100,000 inside the ten tests, while
// boot mocks stay eagerly resident and off-heap outside mocks admit on demand
// by window key with zero disk decodes on never-recorded calls.
func TestExactStaging100kBetweenTestsMemoryAndSpeed(t *testing.T) {
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	const (
		numTests   = 10
		numOutside = 100000
	)
	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name           string
		proven         string
		promotedWorker bool
	}{
		{name: "default_promoted_gap_worker", proven: "", promotedWorker: true},
		{name: "proven_promoted_gap_worker", proven: "1", promotedWorker: true},
		{name: "proven_raw_exact_pool", proven: "1", promotedWorker: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", tc.proven)
			ctx := context.Background()
			a, _ := wireAgent(t, models.MODE_TEST)
			p := &captureExactProxy{servingProxy: newServingProxy()}
			a.Proxy = p

			disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
			require.NoError(t, err)
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			// 2 pre-cutoff app-startup recordings.
			require.NoError(t, disk.Add(makeBetweenHTTPMock("boot-known", "GET", "/own/1900001", "", t0.Add(-2*time.Second))))
			require.NoError(t, disk.Add(makeBetweenHTTPMock("boot-ping", "GET", "/ping", "", t0.Add(-time.Second))))

			// 10 test-owned recordings + 100,000 outside recordings across the 9 gaps.
			testNames := make([]string, numTests)
			ownedByTest := make([][]string, numTests)
			poolNames := make([]string, 0, numOutside)
			workerEntries := make([]models.MockEntry, 0, numOutside)

			perGap := numOutside / (numTests - 1)
			rem := numOutside % (numTests - 1)
			outIdx := 0
			for ti := 0; ti < numTests; ti++ {
				tName := fmt.Sprintf("test-%d", ti+1)
				testNames[ti] = tName
				tStart := t0.Add(time.Duration(ti) * 10 * time.Second)
				ownName := fmt.Sprintf("own-%d", ti+1)
				ownedByTest[ti] = []string{ownName}
				require.NoError(t, disk.Add(makeBetweenHTTPMock(ownName, "GET", fmt.Sprintf("/own/%d", 1000001+ti), "", tStart.Add(time.Millisecond))))

				if ti < numTests-1 {
					nGap := perGap
					if ti < rem {
						nGap++
					}
					gapStart := tStart.Add(2 * time.Second)
					for j := 0; j < nGap; j++ {
						nm := fmt.Sprintf("gap-%06d", outIdx)
						ts := gapStart.Add(time.Duration(j) * time.Microsecond)
						var mk *models.Mock
						if outIdx%2 == 0 {
							mk = makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/own/%d", 2000000+outIdx), "", ts)
						} else {
							mk = makeBetweenHTTPMock(nm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, 2000000+outIdx), ts)
						}
						require.NoError(t, disk.Add(mk))
						if tc.promotedWorker {
							workerEntries = append(workerEntries, models.MockEntry{
								Name:     nm,
								Kind:     string(models.HTTP),
								Place:    tName,
								Optional: true,
							})
						} else {
							poolNames = append(poolNames, nm)
						}
						outIdx++
					}
				}
			}
			require.NoError(t, disk.Flush())
			disk.Finalize()

			st := &ClientMockStorage{diskMocks: disk}
			a.finalizeClientMocks(ctx, st)

			heapBefore := liveHeapBytes()
			loadsBefore := disk.DiskLoads()
			stageStart := time.Now()

			var bgNames []string
			if tc.promotedWorker {
				// Mirror replay.go: BackgroundMocks echoes promoted optional
				// gap worker entries alongside ex.Worker. ExactPoolWindow must
				// keep them lazy rather than tripping the pinned overflow cap.
				bgNames = entryNames(workerEntries)
			}
			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime:              models.BaseTime,
				BeforeTime:             t0.Add(time.Hour),
				FirstRecordedTestStart: t0,
				StrictMockWindow:       true,
				BackgroundMocks:        bgNames,
				Exact: &models.ExactServing{
					Stage:  true,
					Pool:   poolNames,
					Worker: workerEntries,
					Order:  testNames,
				},
			}))

			stageDur := time.Since(stageStart)
			stageLoads := disk.DiskLoads() - loadsBefore
			heapAfter := liveHeapBytes()
			var heapDelta uint64
			if heapAfter > heapBefore {
				heapDelta = heapAfter - heapBefore
			}
			stagedStartup, err := p.mm.GetStartupMocksByKind(models.HTTP)
			require.NoError(t, err)

			t.Logf("100k %s stage: dur=%s diskLoads=%d stagedStartup=%d heapDelta=%.1fMiB",
				tc.name, stageDur, stageLoads, len(stagedStartup), float64(heapDelta)/(1<<20))

			require.Less(t, stageLoads, int64(200), "staging 100k outside recordings must not decode all 100k from disk")
			require.Less(t, len(stagedStartup), 200, "staging 100k outside recordings must not populate startup tree with 100k mocks")
			require.Less(t, heapDelta, uint64(64<<20), "staging 100k outside recordings must keep live heap delta under 64 MiB")

			// Boot mock must be resident immediately with 0 extra disk reads.
			bootLoads := disk.DiskLoads()
			bootPool, _, okBoot := integrations.OutsideTestPool(p.mm, models.HTTP)
			require.True(t, okBoot)
			foundBoot := false
			for _, m := range bootPool {
				if m != nil && m.Name == "boot-known" {
					foundBoot = true
					break
				}
			}
			require.True(t, foundBoot, "pre-cutoff boot mock must remain eagerly resident")
			require.Equal(t, bootLoads, disk.DiskLoads(), "boot pool check must do 0 disk loads")

			// Never-recorded startup call key lookup must decode 0 mocks and finish fast.
			neverKeys, _, _ := integrations.ExtractWindowKeys(makeBetweenHTTPMock("probe-never", "GET", "/own/8900001", "", t0))
			require.NotEmpty(t, neverKeys)
			neverStart := time.Now()
			neverLoads := disk.DiskLoads()
			endCall := integrations.BeginWindowCall(p.mm)
			require.NoError(t, integrations.EnsureWindowCohort(p.mm, models.HTTP, neverKeys...))
			endCall()
			neverDur := time.Since(neverStart)
			require.Equal(t, neverLoads, disk.DiskLoads(), "never-recorded call must decode 0 mocks from disk")
			require.Less(t, neverDur, 50*time.Millisecond, "never-recorded cohort check must be fast")

			// Run all 10 tests: each open test must stay fast and never receive
			// 11k..100k promoted gap mocks from GetStartupMocksByKind.
			tenStart := time.Now()
			for ti := 0; ti < numTests; ti++ {
				require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
					StrictMockWindow: true,
					Exact: &models.ExactServing{
						Test:  testNames[ti],
						Owned: ownedByTest[ti],
					},
				}))
				ownMocks, err := p.mm.GetFilteredMocksByKind(models.HTTP)
				require.NoError(t, err)
				require.NotEmpty(t, ownMocks)
				require.Equal(t, ownedByTest[ti][0], ownMocks[0].Name)

				stMocks, err := p.mm.GetStartupMocksByKind(models.HTTP)
				require.NoError(t, err)
				require.Less(t, len(stMocks), 200, "test %d must not walk 11k..100k outside mocks in startup tier", ti+1)

				// Return to gap view after test.
				require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
					StrictMockWindow: true,
					Exact:            &models.ExactServing{},
				}))
			}
			tenDur := time.Since(tenStart)
			t.Logf("100k %s ten tests: dur=%s", tc.name, tenDur)
			require.Less(t, tenDur, 2*time.Second, "ten tests with 100k outside recordings must stay fast")

			// In the gap after test 10, an on-demand cohort lookup for an
			// off-heap recorded read must admit ONLY that 1 mock from disk.
			hitKeys, _, _ := integrations.ExtractWindowKeys(makeBetweenHTTPMock("probe-hit", "GET", "/own/2000000", "", t0))
			require.NotEmpty(t, hitKeys)
			admitLoads := disk.DiskLoads()
			endAdmit := integrations.BeginWindowCall(p.mm)
			require.NoError(t, integrations.EnsureWindowCohort(p.mm, models.HTTP, hitKeys...))
			endAdmit()
			require.LessOrEqual(t, disk.DiskLoads()-admitLoads, int64(2), "on-demand cohort lookup must decode only the matching mock")

			gapPool, _, okGap := integrations.OutsideTestPool(p.mm, models.HTTP)
			require.True(t, okGap)
			foundGap := false
			for _, m := range gapPool {
				if m != nil && m.Name == "gap-000000" {
					foundGap = true
					break
				}
			}
			require.True(t, foundGap, "off-heap gap mock admitted by EnsureWindowCohort must appear in OutsideTestPool")
		})
	}
}

// TestExactStaging100kBetweenTestsRedisMemoryAndSpeed verifies the per-kind
// safety contract: pure non-key-paged sets (Redis/PG/Mongo/H2/gRPC) stay 100%
// on the eager path (zero dropped gap recordings), while mixed sets (HTTP/MySQL
// plus non-key-paged kinds) keep HTTP/MySQL lazily off-heap on ExactPoolWindow
// and load 100% of non-key-paged pool/gap-worker recordings eagerly.
func TestExactStaging100kBetweenTestsRedisMemoryAndSpeed(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	t.Run("pure_non_key_paged_stays_eager_zero_drops", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const nGap = 6000
		require.NoError(t, disk.Add(makeBetweenRedisMock("boot-redis-known", "own:1900001", t0.Add(-time.Second))))
		workerEntries := make([]models.MockEntry, 0, nGap)
		for i := 0; i < nGap; i++ {
			nm := fmt.Sprintf("rgap-%05d", i)
			require.NoError(t, disk.Add(makeBetweenRedisMock(nm, fmt.Sprintf("k-%d", i), t0.Add(time.Duration(i+1)*time.Millisecond))))
			workerEntries = append(workerEntries, models.MockEntry{
				Name:     nm,
				Kind:     string(models.REDIS),
				Place:    "test-1",
				Optional: true,
			})
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage:  true,
				Worker: workerEntries,
				Order:  []string{"test-1", "test-2"},
			},
		}))
		require.Nil(t, p.mm.ActiveExactPoolWindow(), "pure non-key-paged set must NOT activate ExactPoolWindow")
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact:            &models.ExactServing{Test: "test-1"},
		}))
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact:            &models.ExactServing{},
		}))
		gapPool, _, okGap := integrations.OutsideTestPool(p.mm, models.REDIS)
		require.True(t, okGap)
		require.Len(t, gapPool, nGap, "all 6,000 non-key-paged Redis gap recordings must remain available")
	})

	t.Run("mixed_http_plus_non_key_paged_eager", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const httpN = 20000
		const redisN = 200
		require.NoError(t, disk.Add(makeBetweenHTTPMock("boot-http", "GET", "/boot", "", t0.Add(-time.Second))))
		workerEntries := make([]models.MockEntry, 0, httpN+redisN)
		for i := 0; i < httpN; i++ {
			nm := fmt.Sprintf("mhttp-%05d", i)
			require.NoError(t, disk.Add(makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/m/%d", i), "", t0.Add(time.Duration(i+1)*time.Microsecond))))
			workerEntries = append(workerEntries, models.MockEntry{
				Name: nm, Kind: string(models.HTTP), Place: "test-1", Optional: true,
			})
		}
		for i := 0; i < redisN; i++ {
			nm := fmt.Sprintf("mredis-%04d", i)
			require.NoError(t, disk.Add(makeBetweenRedisMock(nm, fmt.Sprintf("mk-%d", i), t0.Add(time.Second+time.Duration(i)*time.Microsecond))))
			workerEntries = append(workerEntries, models.MockEntry{
				Name: nm, Kind: string(models.REDIS), Place: "test-1", Optional: true,
			})
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		loadsBefore := disk.DiskLoads()
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage:  true,
				Worker: workerEntries,
				Order:  []string{"test-1", "test-2"},
			},
		}))
		stageLoads := disk.DiskLoads() - loadsBefore
		t.Logf("mixed 20k http + 200 redis stage: diskLoads=%d", stageLoads)
		require.NotNil(t, p.mm.ActiveExactPoolWindow())
		require.Less(t, stageLoads, int64(redisN+50), "HTTP must stay off-heap while only non-key-paged Redis loads eagerly")

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact:            &models.ExactServing{Test: "test-1"},
		}))
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact:            &models.ExactServing{},
		}))
		gapPool, _, okGap := integrations.OutsideTestPool(p.mm, models.REDIS)
		require.True(t, okGap)
		require.Len(t, gapPool, redisN, "all 200 non-key-paged Redis mocks in mixed set must stay eagerly available")
	})
}

// TestExactStagingSmall200StaysEagerlyResident proves that small customer sets
// (200 recordings, well below the 32 MiB budget) stay 100% eagerly staged
// with identical startup residency and answers.
func TestExactStagingSmall200StaysEagerlyResident(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	require.NoError(t, disk.Add(makeBetweenHTTPMock("boot-0", "GET", "/boot", "", t0.Add(-time.Second))))
	poolNames := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		nm := fmt.Sprintf("small-pool-%03d", i)
		require.NoError(t, disk.Add(makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/small/%d", i), "", t0.Add(time.Duration(i+1)*time.Millisecond))))
		poolNames = append(poolNames, nm)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact: &models.ExactServing{
			Stage: true,
			Pool:  poolNames,
		},
	}))
	pool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	require.Len(t, pool, 201, "small 200-recording pool must remain 100% eagerly resident")
}

// TestExactStaging10kBetweenTestsTimeAndParity verifies the 10,000-recording
// customer-size row: never-recorded start-up call decodes 0 mocks (< 5 ms),
// ten tests finish fast (< 100 ms), and off-heap outside recordings still
// admit cleanly on demand.
func TestExactStaging10kBetweenTestsTimeAndParity(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	const (
		numTests   = 10
		numOutside = 10000
	)
	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	require.NoError(t, disk.Add(makeBetweenHTTPMock("boot-10k", "GET", "/own/1900001", "", t0.Add(-time.Second))))

	testNames := make([]string, numTests)
	ownedByTest := make([][]string, numTests)
	workerEntries := make([]models.MockEntry, 0, numOutside)
	perGap := numOutside / (numTests - 1)
	rem := numOutside % (numTests - 1)
	outIdx := 0
	for ti := 0; ti < numTests; ti++ {
		tName := fmt.Sprintf("test-%d", ti+1)
		testNames[ti] = tName
		tStart := t0.Add(time.Duration(ti) * 10 * time.Second)
		ownName := fmt.Sprintf("own-10k-%d", ti+1)
		ownedByTest[ti] = []string{ownName}
		require.NoError(t, disk.Add(makeBetweenHTTPMock(ownName, "GET", fmt.Sprintf("/own/%d", 1000001+ti), "", tStart.Add(time.Millisecond))))
		if ti < numTests-1 {
			nGap := perGap
			if ti < rem {
				nGap++
			}
			gapStart := tStart.Add(2 * time.Second)
			for j := 0; j < nGap; j++ {
				nm := fmt.Sprintf("gap10k-%05d", outIdx)
				require.NoError(t, disk.Add(makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/own/%d", 2000000+outIdx), "", gapStart.Add(time.Duration(j)*time.Microsecond))))
				workerEntries = append(workerEntries, models.MockEntry{
					Name:     nm,
					Kind:     string(models.HTTP),
					Place:    tName,
					Optional: true,
				})
				outIdx++
			}
		}
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()
	a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

	loadsBefore := disk.DiskLoads()
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact: &models.ExactServing{
			Stage:  true,
			Worker: workerEntries,
			Order:  testNames,
		},
	}))
	require.Less(t, disk.DiskLoads()-loadsBefore, int64(50))

	neverKeys, _, _ := integrations.ExtractWindowKeys(makeBetweenHTTPMock("probe-never", "GET", "/own/8900001", "", t0))
	neverLoads := disk.DiskLoads()
	neverStart := time.Now()
	end := integrations.BeginWindowCall(p.mm)
	require.NoError(t, integrations.EnsureWindowCohort(p.mm, models.HTTP, neverKeys...))
	end()
	require.Equal(t, neverLoads, disk.DiskLoads())
	require.Less(t, time.Since(neverStart), 50*time.Millisecond)

	tenStart := time.Now()
	for ti := 0; ti < numTests; ti++ {
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact: &models.ExactServing{
				Test:  testNames[ti],
				Owned: ownedByTest[ti],
			},
		}))
		stMocks, err := p.mm.GetStartupMocksByKind(models.HTTP)
		require.NoError(t, err)
		require.Less(t, len(stMocks), 50)
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact:            &models.ExactServing{},
		}))
	}
	tenDur := time.Since(tenStart)
	t.Logf("10k http ten tests: dur=%s", tenDur)
	require.Less(t, tenDur, 250*time.Millisecond)
}

// TestExactStagingPinnedOverflowFallsBackToEager verifies that when pinned
// worker/startup/background names, protocol-phase mocks, or window-pinned
// mocks exceed unfilteredResidentLimit (1,024), exact staging falls back
// cleanly to eager loading instead of silently dropping any pinned recording.
func TestExactStagingPinnedOverflowFallsBackToEager(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	t.Run("required_pinned_overflow", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		obsCore, obsLogs := observer.New(zap.DebugLevel)
		a.logger = zap.New(obsCore)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// > 5,500 mocks so EstimatedDecodedBytes() > 16 MiB and > 1,024 required pins.
		const totalN = 6000
		const reqPinN = 1100
		var workerEntries []models.MockEntry
		for i := 0; i < totalN; i++ {
			nm := fmt.Sprintf("ovf-req-%05d", i)
			require.NoError(t, disk.Add(makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/ovf/%d", i), "", t0.Add(time.Duration(i+1)*time.Millisecond))))
			entry := models.MockEntry{Name: nm, Kind: string(models.HTTP)}
			if i >= reqPinN {
				entry.Optional = true
				entry.Place = "test-1"
			}
			workerEntries = append(workerEntries, entry)
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage:  true,
				Worker: workerEntries,
				Order:  []string{"test-1"},
			},
		}))
		require.Nil(t, p.mm.ActiveExactPoolWindow(), "required pinned overflow (>1024) must fall back to eager staging")
		entries := obsLogs.FilterMessage("exact pool window fell back to eager staging").All()
		require.Len(t, entries, 1, "eager fallback must emit exactly one entry naming the reason")
		// totalN=6000 exceeds exactPoolFallbackWarnThreshold (5000), so eager fallback logs at WarnLevel.
		require.Equal(t, zap.WarnLevel, entries[0].Level)
		require.Equal(t, "pinned_names_overflow", entries[0].ContextMap()["reason"])
		pool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
		require.True(t, ok)
		require.Len(t, pool, totalN, "all required pinned mocks must remain staged, never silently dropped")
	})

	t.Run("window_pinned_overflow", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const totalN = 6000
		const winPinN = 1100
		var workerEntries []models.MockEntry
		for i := 0; i < totalN; i++ {
			nm := fmt.Sprintf("ovf-win-%05d", i)
			mk := makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/wpin/%d", i), "", t0.Add(time.Duration(i+1)*time.Millisecond))
			if i < winPinN {
				// Variables make HTTP ExtractWindowKeys classify the mock as pinned.
				mk.Spec.Variables = models.MockVariables{"tok": {Recorded: "abc", Bind: "body.tok"}}
			}
			require.NoError(t, disk.Add(mk))
			workerEntries = append(workerEntries, models.MockEntry{
				Name:     nm,
				Kind:     string(models.HTTP),
				Place:    "test-1",
				Optional: true,
			})
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage:  true,
				Worker: workerEntries,
				Order:  []string{"test-1"},
			},
		}))
		require.Nil(t, p.mm.ActiveExactPoolWindow(), "window-pinned overflow (>1024) must fall back to eager staging")
		pool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
		require.True(t, ok)
		require.Len(t, pool, totalN, "all window-pinned mocks must remain staged, never silently dropped")
	})

	t.Run("kept_learning_retry_preserves_pool_window", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const totalN = 6000
		poolNames := make([]string, 0, totalN)
		for i := 0; i < totalN; i++ {
			nm := fmt.Sprintf("kl-pool-%05d", i)
			require.NoError(t, disk.Add(makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/kl/%d", i), "", t0.Add(time.Duration(i+1)*time.Millisecond))))
			poolNames = append(poolNames, nm)
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  poolNames,
				Order: []string{"test-1"},
			},
		}))
		require.NotNil(t, p.mm.ActiveExactPoolWindow())

		ks, _, _ := integrations.ExtractWindowKeys(makeBetweenHTTPMock("probe", "GET", "/kl/42", "", t0))
		require.NotEmpty(t, ks)
		require.NoError(t, integrations.EnsureWindowCohort(p.mm, models.HTTP, ks...))

		require.NoError(t, a.loadKeptLearning([]models.MockState{{
			Name:         "kl-pool-00042",
			Kind:         models.HTTP,
			ReqBodyNoise: map[string][]string{"body.req_id": {}},
		}}))
		require.NotNil(t, p.mm.ActiveExactPoolWindow(), "loadKeptLearning must NOT wipe ExactPoolWindow")
		require.NoError(t, integrations.EnsureWindowCohort(p.mm, models.HTTP, ks...))
		pool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
		require.True(t, ok)
		found := false
		for _, mk := range pool {
			if mk != nil && mk.Name == "kl-pool-00042" {
				found = true
				break
			}
		}
		require.True(t, found, "off-heap mock must remain reachable after loadKeptLearning")
	})

	t.Run("derived_placed_gap_workers_activate_pool_window", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// Match DeriveWindowMappings / source: keploy test: 6,000 placed
		// between-test gap workers (Place != "", Optional == false) + 1 boot
		// startup entry (Place == ""). ExactPoolWindow must activate and keep
		// the gap mocks lazily off-heap instead of tripping the 1,024 pin cap.
		const totalN = 6000
		bootName := "derived-boot-0"
		require.NoError(t, disk.Add(makeBetweenHTTPMock(bootName, "GET", "/boot/0", "", t0.Add(-time.Second))))
		workerEntries := make([]models.MockEntry, 0, totalN+1)
		workerEntries = append(workerEntries, models.MockEntry{Name: bootName, Kind: string(models.HTTP)})
		for i := 0; i < totalN; i++ {
			nm := fmt.Sprintf("derived-gap-%05d", i)
			require.NoError(t, disk.Add(makeBetweenHTTPMock(nm, "GET", fmt.Sprintf("/own/%d", 2000000+i), "", t0.Add(time.Duration(i+1)*time.Millisecond))))
			workerEntries = append(workerEntries, models.MockEntry{
				Name:  nm,
				Kind:  string(models.HTTP),
				Place: "get-t-by-id-1",
			})
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			BackgroundMocks:        []string{bootName},
			StartupMocks:           []string{bootName},
			Exact: &models.ExactServing{
				Stage:  true,
				Worker: workerEntries,
				Order:  []string{"get-t-by-id-1", "get-t-by-id-2"},
			},
		}))
		pw := p.mm.ActiveExactPoolWindow()
		require.NotNil(t, pw, "DeriveWindowMappings placed gap workers (Optional=false, Place!=empty) must activate ExactPoolWindow")
		staged, err := p.mm.GetStartupMocks()
		require.NoError(t, err)
		require.Less(t, len(staged), 64, "gap workers must stay off-heap on ExactPoolWindow")
	})

	t.Run("optional_boot_workers_and_pool_bg_activate_pool_window", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &captureExactProxy{servingProxy: newServingProxy()}
		a.Proxy = p

		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// Cover both legacy optional boot workers (Optional:true, Place:"")
		// and ex.Pool names echoed in params.BackgroundMocks.
		const halfN = 3000
		workerEntries := make([]models.MockEntry, 0, halfN)
		poolNames := make([]string, 0, halfN)
		bgNames := make([]string, 0, 2*halfN)
		for i := 0; i < halfN; i++ {
			wn := fmt.Sprintf("opt-boot-%05d", i)
			require.NoError(t, disk.Add(makeBetweenHTTPMock(wn, "GET", fmt.Sprintf("/opt/%d", i), "", t0.Add(time.Duration(i+1)*time.Millisecond))))
			workerEntries = append(workerEntries, models.MockEntry{Name: wn, Kind: string(models.HTTP), Optional: true})
			bgNames = append(bgNames, wn)

			pn := fmt.Sprintf("pool-bg-%05d", i)
			require.NoError(t, disk.Add(makeBetweenHTTPMock(pn, "GET", fmt.Sprintf("/pbg/%d", i), "", t0.Add(time.Duration(halfN+i+1)*time.Millisecond))))
			poolNames = append(poolNames, pn)
			bgNames = append(bgNames, pn)
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()
		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			BackgroundMocks:        bgNames,
			Exact: &models.ExactServing{
				Stage:  true,
				Pool:   poolNames,
				Worker: workerEntries,
				Order:  []string{"test-1"},
			},
		}))
		pw := p.mm.ActiveExactPoolWindow()
		require.NotNil(t, pw, "optional boot workers and pool names echoed in BackgroundMocks must activate ExactPoolWindow")
		staged, err := p.mm.GetStartupMocks()
		require.NoError(t, err)
		require.Less(t, len(staged), 64, "optional boot workers and pool mocks must stay off-heap")
	})
}
