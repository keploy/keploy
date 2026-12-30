package proxy

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mockSliceNames(mocks []*models.Mock) []string {
	out := make([]string, len(mocks))
	for i, mk := range mocks {
		if mk != nil {
			out[i] = mk.Name
		}
	}
	return out
}

func equalMockSlices(a, b []*models.Mock) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAppStartEarlyStopFastEqualsFull_RandomParity proves across 2,000
// randomized datasets that BOTH the TreeDb app-start early-stop/cache
// (OutsideTestPool) AND the keyed app-start disk cache (RangeAppStartByKeys)
// produce the exact same mock slice (same pointers, same order) as the full
// walk under every combination of lifetimes, protocol-phase, OpenAtStop,
// declared session calls, carry-over, staged-at-staging, reusable worker
// mocks, untimed mocks, answer-placed mocks, inverted response timestamps,
// out-of-order SortOrder, held startup mocks, mid-start deletes/swaps,
// rulesGen flips, and concurrent readers.
func TestAppStartEarlyStopFastEqualsFull_RandomParity(t *testing.T) {
	t.Cleanup(func() {
		bootEarlyStopDisabled.Store(false)
		models.SetSessionCalls(nil)
	})

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	cutoff := base.Add(30 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(10 * time.Second)},
		{TestCase: "test-2", Start: cutoff.Add(20 * time.Second), End: cutoff.Add(30 * time.Second)},
	}
	kinds := []models.Kind{models.HTTP, models.PostgresV3, models.MySQL, models.GRPC_EXPORT}

	for seed := int64(1); seed <= 2000; seed++ {
		rng := rand.New(rand.NewSource(seed))
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		if seed%8 != 0 {
			mm.SeedRecordedWindows(windows)
		}

		// Exercise both pure monotonic trees (early-stop eligible) and mixed
		// trees (exemptions, out-of-order sort orders, untimed, inverted TS).
		pureMonotonic := seed%4 == 0
		useSessionCalls := !pureMonotonic && seed%7 == 0
		if useSessionCalls {
			models.SetSessionCalls([]models.SessionCallRule{{Host: "session.local"}})
		} else {
			models.SetSessionCalls(nil)
		}

		n := 12 + rng.Intn(40)
		var perTest, session, diskOnlySession []*models.Mock
		for i := 0; i < n; i++ {
			k := kinds[rng.Intn(len(kinds))]
			var reqT, resT time.Time
			if pureMonotonic {
				reqT = base.Add(time.Duration(i) * time.Second)
				resT = reqT.Add(5 * time.Millisecond)
			} else {
				switch rng.Intn(6) {
				case 0:
					reqT = base.Add(time.Duration(rng.Intn(25)) * time.Second)
					resT = reqT.Add(5 * time.Millisecond)
				case 1:
					reqT = cutoff.Add(time.Duration(rng.Intn(50)) * time.Second)
					resT = reqT.Add(5 * time.Millisecond)
				case 2:
					reqT = cutoff.Add(2 * time.Second)
					resT = cutoff.Add(-2 * time.Second)
				case 3:
					reqT = time.Time{}
					resT = time.Time{}
				case 4:
					reqT = cutoff
					resT = cutoff
				default:
					reqT = cutoff.Add(time.Duration(1+rng.Intn(20)) * time.Second)
					resT = time.Time{}
				}
			}

			mk := &models.Mock{
				Version: models.GetVersion(),
				Kind:    k,
				Name:    fmt.Sprintf("m-%d-%d", seed, i),
				Spec: models.MockSpec{
					ReqTimestampMock: reqT,
					ResTimestampMock: resT,
					Metadata:         map[string]string{"type": "mocks"},
				},
				TestModeInfo: models.TestModeInfo{
					LifetimeDerived: true,
				},
			}
			if k == models.HTTP {
				host := "api.local"
				if useSessionCalls && rng.Intn(5) == 0 {
					host = "session.local"
				}
				hdr := map[string]string{"Host": host}
				method := models.Method("GET")
				if (seed%11 == 0 || !pureMonotonic) && i == n-1 {
					method = models.Method("POST")
					hdr["X-Amz-Target"] = "AmazonSQS.DeleteMessage"
				}
				mk.Spec.HTTPReq = &models.HTTPReq{
					Method: method,
					URL:    fmt.Sprintf("http://%s/item/%d", host, i),
					Header: hdr,
				}
				mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: "ok"}
			}
			if !pureMonotonic {
				switch rng.Intn(12) {
				case 0:
					mk.Spec.Metadata["type"] = "config"
					mk.TestModeInfo.Lifetime = models.LifetimeSession
				case 1:
					mk.TestModeInfo.Lifetime = models.LifetimeConnection
				case 2:
					mk.TestModeInfo.Lifetime = models.LifetimePerTest
					mk.Spec.Fault = &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}
				default:
					mk.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				if rng.Intn(7) == 0 {
					mk.TestModeInfo.SortOrder = int64(rng.Intn(10))
				}
			} else {
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
			}
			if mk.TestModeInfo.Lifetime == models.LifetimePerTest {
				perTest = append(perTest, mk)
			} else if !pureMonotonic && rng.Intn(4) == 0 {
				diskOnlySession = append(diskOnlySession, mk)
			} else {
				session = append(session, mk)
			}
		}

		// Wire an allOnDisk AppStartDiskSource covering every resident + disk-only
		// mock so RangeAppStartByKeys parity is verified alongside OutsideTestPool.
		allDisk := make([]*models.Mock, 0, len(perTest)+len(session)+len(diskOnlySession))
		allDisk = append(allDisk, perTest...)
		allDisk = append(allDisk, session...)
		allDisk = append(allDisk, diskOnlySession...)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range allDisk {
				if kind != "" && mk.Kind != kind {
					continue
				}
				if mk.TestModeInfo.Lifetime == models.LifetimePerTest && (isResident == nil || !isResident(mk.Name)) {
					continue
				}
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					break
				}
			}
			return nil
		}, true)

		mm.SetMocksWithWindow(perTest, session, models.BaseTime, cutoff.Add(60*time.Second))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		if !pureMonotonic && seed%3 == 0 {
			if st := mm.startupTree(); st != nil {
				heldSet := make(map[*models.Mock]struct{})
				for _, mk := range mm.treeValues(st, "") {
					if rng.Intn(6) == 0 {
						heldSet[mk] = struct{}{}
					}
				}
				if len(heldSet) > 0 {
					st.hold(heldSet)
				}
			}
		}

		if !pureMonotonic && seed%9 == 0 {
			if v := mm.exactView(); v != nil {
				v.reusableWorkerRules = make(map[string]struct{})
				for i := 0; i < len(perTest); i += 9 {
					v.reusableWorkerRules[perTest[i].Name] = struct{}{}
				}
			}
		}

		collectRangeByKeys := func(k models.Kind) ([]*models.Mock, bool) {
			var out []*models.Mock
			used, err := integrations.RangeAppStartByKeys(mm, k, []string{"shared-sql-key"}, func(_ string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr == nil && mk != nil {
					out = append(out, mk)
				}
				return true
			})
			if err != nil {
				t.Fatalf("seed=%d kind=%q RangeAppStartByKeys err: %v", seed, k, err)
			}
			return out, used
		}

		checkAllKinds := func(step string, checkDisk bool) {
			t.Helper()
			checkKinds := []models.Kind{kinds[int(seed)%len(kinds)]}
			if seed%20 == 0 {
				checkKinds = append([]models.Kind{""}, kinds...)
			}
			for _, k := range checkKinds {
				bootEarlyStopDisabled.Store(false)
				fast1, _, ok1 := mm.OutsideTestPool(k)
				fast2, _, ok2 := mm.OutsideTestPool(k)
				bootEarlyStopDisabled.Store(true)
				full, _, okFull := mm.OutsideTestPool(k)
				bootEarlyStopDisabled.Store(false)
				if ok1 != okFull || ok2 != okFull {
					t.Fatalf("seed=%d step=%s kind=%q ok mismatch: fast1=%v fast2=%v full=%v", seed, step, k, ok1, ok2, okFull)
				}
				if !equalMockSlices(fast1, full) {
					t.Fatalf("seed=%d step=%s kind=%q OutsideTestPool fast1 != full:\nfast1=%v\nfull =%v", seed, step, k, mockSliceNames(fast1), mockSliceNames(full))
				}
				if !equalMockSlices(fast2, full) {
					t.Fatalf("seed=%d step=%s kind=%q OutsideTestPool fast2 != full:\nfast2=%v\nfull =%v", seed, step, k, mockSliceNames(fast2), mockSliceNames(full))
				}
				if checkDisk && k != "" {
					bootEarlyStopDisabled.Store(false)
					df1, du1 := collectRangeByKeys(k)
					df2, du2 := collectRangeByKeys(k)
					bootEarlyStopDisabled.Store(true)
					dfFull, duFull := collectRangeByKeys(k)
					bootEarlyStopDisabled.Store(false)
					if du1 != duFull || du2 != duFull {
						t.Fatalf("seed=%d step=%s kind=%q RangeAppStartByKeys used mismatch: %v %v %v", seed, step, k, du1, du2, duFull)
					}
					if !equalMockSlices(df1, dfFull) || !equalMockSlices(df2, dfFull) {
						t.Fatalf("seed=%d step=%s kind=%q RangeAppStartByKeys fast != full:\nfast1=%v\nfast2=%v\nfull =%v",
							seed, step, k, mockSliceNames(df1), mockSliceNames(df2), mockSliceNames(dfFull))
					}
				}
			}
		}

		checkAllKinds("initial", true)

		if seed%5 == 0 {
			if st := mm.startupTree(); st != nil {
				vals := mm.treeValues(st, "")
				if len(vals) > 0 {
					delTarget := vals[rng.Intn(len(vals))]
					st.deleteByName(delTarget.Name)
					checkAllKinds("after-delete", false)
				}
				vals = mm.treeValues(st, "")
				if len(vals) > 0 {
					swTarget := vals[rng.Intn(len(vals))]
					cp := *swTarget
					cp.Spec.ReqTimestampMock = base.Add(2 * time.Second)
					cp.Spec.ResTimestampMock = cp.Spec.ReqTimestampMock.Add(time.Millisecond)
					st.swapValue(swTarget.TestModeInfo, swTarget, &cp)
					checkAllKinds("after-swap", false)
				}
			}
		}

		if seed%25 == 0 {
			models.SetSessionCalls([]models.SessionCallRule{{Host: "api.local"}})
			checkAllKinds("after-rulesgen-change", true)
			models.SetSessionCalls(nil)
		}
		mm.Close()
	}

	// Verify early-stop and both cache hit counters fire on a monotonic tree.
	t.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(m *models.Mock) []string {
		if m == nil || m.Kind != models.PostgresV3 {
			return nil
		}
		return []string{"pg-q1"}
	}))
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(windows)
	all := make([]*models.Mock, 0, 500)
	allNames := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		reqT := base.Add(time.Duration(i) * time.Second)
		name := fmt.Sprintf("mono-%04d", i)
		allNames = append(allNames, name)
		all = append(all, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.PostgresV3,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: reqT,
				ResTimestampMock: reqT.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		})
	}
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range all {
			if isResident == nil || !isResident(mk.Name) {
				continue
			}
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	}, true)
	mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(600*time.Second))
	mm.ServeExactPool(models.PoolKeyNone, allNames)

	beforeEarly := bootEarlyStopHits.Load()
	beforeCache := bootCacheHits.Load()
	got1, _, _ := mm.OutsideTestPool(models.PostgresV3)
	afterEarly := bootEarlyStopHits.Load()
	got2, _, _ := mm.OutsideTestPool(models.PostgresV3)
	afterCache := bootCacheHits.Load()
	if len(got1) != 30 || len(got2) != 30 {
		t.Fatalf("expected 30 Pause-0 mocks before 30s cutoff, got %d / %d", len(got1), len(got2))
	}
	if afterEarly <= beforeEarly {
		t.Fatalf("expected bootEarlyStopHits to increment (before=%d after=%d)", beforeEarly, afterEarly)
	}
	if afterCache <= beforeCache {
		t.Fatalf("expected bootCacheHits to increment (before=%d after=%d)", beforeCache, afterCache)
	}

	beforeDiskCache := appStartDiskKeyCacheHits.Load()
	var diskGot1, diskGot2 []*models.Mock
	_, _ = integrations.RangeAppStartByKeys(mm, models.PostgresV3, []string{"pg-q1"}, func(_ string, load func() (*models.Mock, error)) bool {
		mk, _ := load()
		if mk != nil {
			diskGot1 = append(diskGot1, mk)
		}
		return false // early stop on first match, as FindExactAppStartDiskMock does
	})
	_, _ = integrations.RangeAppStartByKeys(mm, models.PostgresV3, []string{"pg-q1"}, func(_ string, load func() (*models.Mock, error)) bool {
		mk, _ := load()
		if mk != nil {
			diskGot2 = append(diskGot2, mk)
		}
		return false
	})
	afterDiskCache := appStartDiskKeyCacheHits.Load()
	if len(diskGot1) != 1 || len(diskGot2) != 1 || diskGot1[0] != diskGot2[0] {
		t.Fatalf("RangeAppStartByKeys early-stop mismatch: got1=%v got2=%v", mockSliceNames(diskGot1), mockSliceNames(diskGot2))
	}
	if afterDiskCache <= beforeDiskCache {
		t.Fatalf("expected appStartDiskKeyCacheHits to increment even when visit stops early (before=%d after=%d)", beforeDiskCache, afterDiskCache)
	}

	// Concurrent -race parity check across both OutsideTestPool and RangeAppStartByKeys.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if id%2 == 0 {
					_, _, _ = mm.OutsideTestPool(models.PostgresV3)
				} else {
					_, _ = integrations.RangeAppStartByKeys(mm, models.PostgresV3, []string{"pg-q1"}, func(_ string, load func() (*models.Mock, error)) bool {
						_, _ = load()
						return false
					})
				}
			}
		}(g)
	}
	if st := mm.startupTree(); st != nil {
		for i := 0; i < 10; i++ {
			st.deleteByName(fmt.Sprintf("mono-%04d", i))
		}
	}
	wg.Wait()
	bootEarlyStopDisabled.Store(false)
	fastEnd, _, _ := mm.OutsideTestPool(models.PostgresV3)
	bootEarlyStopDisabled.Store(true)
	fullEnd, _, _ := mm.OutsideTestPool(models.PostgresV3)
	bootEarlyStopDisabled.Store(false)
	if !equalMockSlices(fastEnd, fullEnd) {
		t.Fatalf("post-race fast != full: fast=%d full=%d", len(fastEnd), len(fullEnd))
	}
}

func benchmarkStartReadAtScale(b *testing.B, total int, disableEarlyStop bool) {
	b.Cleanup(func() { bootEarlyStopDisabled.Store(false) })
	bootEarlyStopDisabled.Store(disableEarlyStop)

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	cutoff := base.Add(200 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(60 * time.Second)},
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	b.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(windows)

	mocks := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		var reqT time.Time
		if i < 100 {
			reqT = base.Add(time.Duration(i) * time.Second)
		} else {
			reqT = cutoff.Add(time.Duration(i-100) * time.Millisecond)
		}
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    fmt.Sprintf("bench-%06d", i),
			Spec: models.MockSpec{
				ReqTimestampMock: reqT,
				ResTimestampMock: reqT.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		})
	}
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pool, _, ok := mm.OutsideTestPool(models.HTTP)
		if !ok || len(pool) != 100 {
			b.Fatalf("expected 100 Pause-0 mocks, got ok=%v len=%d", ok, len(pool))
		}
	}
}

func benchmarkRangeAppStartByKeysAtScale(b *testing.B, total int, disableEarlyStop bool) {
	b.Cleanup(func() { bootEarlyStopDisabled.Store(false) })
	bootEarlyStopDisabled.Store(disableEarlyStop)

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	cutoff := base.Add(200 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(60 * time.Second)},
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	b.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(windows)

	mocks := make([]*models.Mock, 0, total)
	names := make([]string, 0, total)
	for i := 0; i < total; i++ {
		var reqT time.Time
		if i < 100 {
			reqT = base.Add(time.Duration(i) * time.Second)
		} else {
			reqT = cutoff.Add(time.Duration(i-100) * time.Millisecond)
		}
		name := fmt.Sprintf("pg-%06d", i)
		names = append(names, name)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.PostgresV3,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: reqT,
				ResTimestampMock: reqT.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		})
	}
	// Model DiskMocks.rangeKeysAppStartTimed where all 30,000 mocks share the
	// same SQL hash key and 29,900 belong to Pause 1+.
	b.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(m *models.Mock) []string {
		if m == nil || m.Kind != models.PostgresV3 {
			return nil
		}
		return []string{"select-1"}
	}))
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range mocks {
			if isResident == nil || !isResident(mk.Name) {
				continue
			}
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	}, true)
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := 0
		used, err := integrations.RangeAppStartByKeys(mm, models.PostgresV3, []string{"select-1"}, func(_ string, load func() (*models.Mock, error)) bool {
			mk, _ := load()
			if mk != nil {
				got++
			}
			return true
		})
		if err != nil || !used || got != 100 {
			b.Fatalf("expected 100 Pause-0 mocks, got used=%v err=%v got=%d", used, err, got)
		}
	}
}

func BenchmarkStartReadEarlyStop_10k_Fast(b *testing.B)  { benchmarkStartReadAtScale(b, 10000, false) }
func BenchmarkStartReadEarlyStop_10k_Full(b *testing.B)  { benchmarkStartReadAtScale(b, 10000, true) }
func BenchmarkStartReadEarlyStop_100k_Fast(b *testing.B) { benchmarkStartReadAtScale(b, 100000, false) }
func BenchmarkStartReadEarlyStop_100k_Full(b *testing.B) { benchmarkStartReadAtScale(b, 100000, true) }
func BenchmarkRangeAppStartByKeysEarlyStop_30k_Fast(b *testing.B) {
	benchmarkRangeAppStartByKeysAtScale(b, 30000, false)
}
func BenchmarkRangeAppStartByKeysEarlyStop_30k_Full(b *testing.B) {
	benchmarkRangeAppStartByKeysAtScale(b, 30000, true)
}

// TestAppStartRangeByKeysEarlyStop_2000RandomParityAndOverflow verifies
// bit-for-bit equality between fast (cached + pre-filtered isResident) and
// full RangeAppStartByKeys across 2,000 randomized sets (including NUL-byte
// keys, Pause 0 / Test 1 / Pause 1+ mixes, session/protocol/reusable-worker
// exemptions, and early-stop visit callbacks), plus >4,096 overflow streaming.
func TestAppStartRangeByKeysEarlyStop_2000RandomParityAndOverflow(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(m *models.Mock) []string {
		if m == nil || m.Kind != models.PostgresV3 {
			return nil
		}
		return []string{"k"}
	}))

	rng := rand.New(rand.NewSource(2026122702))
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(30 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(10 * time.Second)},
	}

	collect := func(mm *MockManager, keys []string, stopAfter int) []string {
		var out []string
		used, err := integrations.RangeAppStartByKeys(mm, models.PostgresV3, keys, func(name string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			if lerr != nil {
				t.Fatalf("load %s: %v", name, lerr)
			}
			if mk != nil {
				out = append(out, mk.Name)
				if stopAfter > 0 && len(out) >= stopAfter {
					return false
				}
			}
			return true
		})
		if err != nil || !used {
			t.Fatalf("RangeAppStartByKeys(keys=%q): used=%v err=%v", keys, used, err)
		}
		return out
	}

	// 1. NUL-byte key collision proof: ["a\x00b"] vs ["a", "b"] MUST NEVER collide.
	t.Run("nul_key_no_collision", func(t *testing.T) {
		mAB := startAgainMock("pg-nul-ab", models.PostgresV3, 100*time.Millisecond, models.LifetimePerTest, nil)
		mA := startAgainMock("pg-nul-a", models.PostgresV3, 120*time.Millisecond, models.LifetimePerTest, nil)
		mB := startAgainMock("pg-nul-b", models.PostgresV3, 140*time.Millisecond, models.LifetimePerTest, nil)
		all := []*models.Mock{mAB, mA, mB}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			want := map[string]bool{}
			for _, k := range keys {
				want[k] = true
			}
			byKey := map[string]*models.Mock{"a\x00b": mAB, "a": mA, "b": mB}
			for k, mk := range byKey {
				if !want[k] || isResident == nil || !isResident(mk.Name) {
					continue
				}
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					break
				}
			}
			return nil
		}, true)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mAB.Name, mA.Name, mB.Name})

		gotSingle := collect(mm, []string{"a\x00b"}, 0)
		gotPair := collect(mm, []string{"a", "b"}, 0)
		if len(gotSingle) != 1 || gotSingle[0] != "pg-nul-ab" {
			t.Fatalf("single NUL key got %v; want [pg-nul-ab]", gotSingle)
		}
		if len(gotPair) != 2 {
			t.Fatalf("pair [a, b] collided with NUL key: got %v; want 2 mocks", gotPair)
		}
	})

	// 2. 2,000 randomized sets: fast == full across full & early-stop walks.
	const numSets = 2000
	for s := 0; s < numSets; s++ {
		n := 2 + rng.Intn(28)
		mocks := make([]*models.Mock, 0, n)
		names := make([]string, 0, n)
		var reusableNames []string
		for i := 0; i < n; i++ {
			off := time.Duration(rng.Intn(90)) * time.Second
			lt := models.LifetimePerTest
			meta := map[string]string{"type": "mocks"}
			switch rng.Intn(8) {
			case 0:
				lt = models.LifetimeSession
			case 1:
				lt = models.LifetimeConnection
			case 2:
				meta["type"] = "config"
			}
			mk := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    fmt.Sprintf("rk-%d-%03d", s, i),
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(off),
					ResTimestampMock: base.Add(off + time.Millisecond),
					Metadata:         meta,
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime:        lt,
					LifetimeDerived: true,
				},
			}
			if rng.Intn(10) == 0 {
				reusableNames = append(reusableNames, mk.Name)
			}
			mocks = append(mocks, mk)
			names = append(names, mk.Name)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range mocks {
				if mk.TestModeInfo.Lifetime == models.LifetimePerTest && (isResident == nil || !isResident(mk.Name)) {
					continue
				}
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					break
				}
			}
			return nil
		}, true)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(2*time.Hour))
		if len(reusableNames) > 0 {
			mm.ServeExactWorkerReusable(reusableNames, reusableNames)
		}
		mm.ServeExactPool(models.PoolKeyNone, names)

		stopAfter := 0
		if s%3 == 0 {
			stopAfter = 1
		}
		bootEarlyStopDisabled.Store(false)
		fast1 := collect(mm, []string{"k"}, stopAfter)
		fast2 := collect(mm, []string{"k"}, stopAfter)
		bootEarlyStopDisabled.Store(true)
		full := collect(mm, []string{"k"}, stopAfter)
		bootEarlyStopDisabled.Store(false)
		mm.Close()

		if len(fast1) != len(full) || len(fast2) != len(full) {
			t.Fatalf("set %d: len mismatch fast1=%d fast2=%d full=%d", s, len(fast1), len(fast2), len(full))
		}
		for i := range full {
			if fast1[i] != full[i] || fast2[i] != full[i] {
				t.Fatalf("set %d idx %d: fast1=%q fast2=%q full=%q", s, i, fast1[i], fast2[i], full[i])
			}
		}
	}

	// 3. Overflow streaming (> maxAppStartDiskKeySliceLen = 4096): must stream
	//    all 5,000 entries cleanly without caching and stop early when requested.
	t.Run("overflow_streaming_above_4096", func(t *testing.T) {
		const total = maxAppStartDiskKeySliceLen + 904 // 5,000
		mocks := make([]*models.Mock, 0, total)
		names := make([]string, 0, total)
		for i := 0; i < total; i++ {
			name := fmt.Sprintf("ovf-%05d", i)
			names = append(names, name)
			mocks = append(mocks, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    name,
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(time.Duration(i) * time.Microsecond),
					ResTimestampMock: base.Add(time.Duration(i)*time.Microsecond + time.Nanosecond),
					Metadata:         map[string]string{"type": "mocks"},
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime:        models.LifetimePerTest,
					LifetimeDerived: true,
				},
			})
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		var visitedDisk int
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			visitedDisk = 0
			for _, mk := range mocks {
				visitedDisk++
				if isResident == nil || !isResident(mk.Name) {
					continue
				}
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					break
				}
			}
			return nil
		}, true)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		gotAll := collect(mm, []string{"k"}, 0)
		if len(gotAll) != total {
			t.Fatalf("overflow full walk got %d; want %d", len(gotAll), total)
		}
		gotOne := collect(mm, []string{"k"}, 1)
		if len(gotOne) != 1 || gotOne[0] != "ovf-00000" {
			t.Fatalf("overflow early-stop got %v; want [ovf-00000]", gotOne)
		}
		if visitedDisk >= total {
			t.Fatalf("overflow early-stop did not stop streaming: visitedDisk=%d (total=%d)", visitedDisk, total)
		}
	})
}

func benchmarkStartPoolKind30kEq100(b *testing.B, kind models.Kind) {
	b.Helper()
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	mm := NewMockManager(nil, nil, zap.NewNop())
	b.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)},
	})

	const total = 30000
	mocks := make([]*models.Mock, 0, total)
	names := make([]string, 0, total)
	for i := 0; i < total; i++ {
		var reqT time.Time
		if i < 100 {
			reqT = base.Add(time.Duration(i) * time.Millisecond)
		} else {
			reqT = cutoff.Add(time.Duration(i-100) * time.Millisecond)
		}
		name := fmt.Sprintf("%s-%06d", kind, i)
		names = append(names, name)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    kind,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: reqT,
				ResTimestampMock: reqT.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		})
	}
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pool, _, ok := mm.OutsideTestPool(kind)
		if !ok || len(pool) != 100 {
			b.Fatalf("expected 100 Pause-0 mocks for %s, got ok=%v len=%d", kind, ok, len(pool))
		}
	}
}

func BenchmarkAppStart30kEq100_PG(b *testing.B) {
	benchmarkRangeAppStartByKeysAtScale(b, 30000, false)
}
func BenchmarkAppStart30kEq100_MongoDB(b *testing.B) { benchmarkStartPoolKind30kEq100(b, models.Mongo) }
func BenchmarkAppStart30kEq100_GRPC(b *testing.B) {
	benchmarkStartPoolKind30kEq100(b, models.GRPC_EXPORT)
}
func BenchmarkAppStart30kEq100_MySQL(b *testing.B) { benchmarkStartPoolKind30kEq100(b, models.MySQL) }

// TestAppStartEarlyStopDoesNotSkipPostCutoffSQSDeleteMessage proves that a
// post-cutoff data-free SQS DeleteMessage placed in a strictly monotonic tree
// marks bootHasExempt so early-stop never skips it while later-pause data
// recordings stay hidden.
func TestAppStartEarlyStopDoesNotSkipPostCutoffSQSDeleteMessage(t *testing.T) {
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)},
	})

	p0 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "http-p0",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/health"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			Metadata:         map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
	t1Data := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "http-t1-data",
		Spec: models.MockSpec{
			ReqTimestampMock: cutoff.Add(1 * time.Second),
			ResTimestampMock: cutoff.Add(1*time.Second + time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/secret"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "secret"},
			Metadata:         map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
	t1SQSDel := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "sqs-t1-delete",
		Spec: models.MockSpec{
			ReqTimestampMock: cutoff.Add(2 * time.Second),
			ResTimestampMock: cutoff.Add(2*time.Second + time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    "http://sqs.local/000000000000/q",
				Header: map[string]string{"X-Amz-Target": "AmazonSQS.DeleteMessage"},
				Body:   `{"QueueUrl":"http://sqs.local/000000000000/q","ReceiptHandle":"rh-1"}`,
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "{}"},
			Metadata: map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}

	mm.SetMocksWithWindow([]*models.Mock{p0, t1Data, t1SQSDel}, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name, t1Data.Name, t1SQSDel.Name})

	pool, _, ok := mm.OutsideTestPool(models.HTTP)
	if !ok {
		t.Fatal("OutsideTestPool returned ok=false")
	}
	names := mockSliceNames(pool)
	if len(names) != 2 || names[0] != p0.Name || names[1] != t1SQSDel.Name {
		t.Fatalf("expected [http-p0 sqs-t1-delete], got %v", names)
	}
}
