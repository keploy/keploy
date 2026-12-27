package proxy

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeTestPoolHTTPMock(name, method, path, body string, ts time.Time) *models.Mock {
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
				Body:       "resp-" + name,
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func registerTestHTTPExtractor(t *testing.T) {
	t.Helper()
	if integrations.WindowKindEvictable(models.HTTP) {
		return
	}
	unreg := integrations.RegisterWindowKeyExtractor(models.HTTP, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil, true, 0
		}
		path := m.Spec.HTTPReq.URL
		if idx := strings.Index(path, "://"); idx >= 0 {
			rest := path[idx+3:]
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				path = rest[slash:]
			} else {
				path = "/"
			}
		}
		return []string{"P\x00" + string(m.Spec.HTTPReq.Method) + ":" + path}, false, 0
	})
	t.Cleanup(unreg)
}

func TestExactPoolWindow_OpenTestGateGapAdmitEvictAndReset(t *testing.T) {
	registerTestHTTPExtractor(t)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	boot := makeTestPoolHTTPMock("boot-0", "GET", "/boot", "", t0.Add(-time.Second))
	own := makeTestPoolHTTPMock("own-1", "GET", "/own/1", "", t0.Add(time.Second))
	require.NoError(t, disk.Add(boot))
	require.NoError(t, disk.Add(own))

	const poolN = 60
	poolNames := make([]string, 0, poolN)
	pad := strings.Repeat("p", 4096)
	for i := 0; i < poolN; i++ {
		nm := fmt.Sprintf("pool-%03d", i)
		mk := makeTestPoolHTTPMock(nm, "GET", fmt.Sprintf("/item/%d", i), pad, t0.Add(time.Duration(i+2)*time.Second))
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, nm)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	// Tight 128 KiB budget so admitting ~10 padded mocks triggers LRU eviction on next view swap.
	pw, err := NewExactPoolWindow(disk, 128<<10, poolNames, false, t0, zap.NewNop())
	require.NoError(t, err)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow([]*models.Mock{boot}, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	require.True(t, mm.WindowKindActive(models.HTTP))

	keyFor := func(method, path string) []string {
		ks, _, _ := integrations.ExtractWindowKeys(makeTestPoolHTTPMock("probe", method, path, "", t0))
		require.NotEmpty(t, ks)
		return ks
	}

	// Open a test where pool-000 is NOT a worker: EnsureWindowCohort must NOT admit it.
	mm.ServeExactTest("test-1", []*models.Mock{own})
	loadsBefore := disk.DiskLoads()
	end := mm.BeginWindowCall()
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("GET", "/item/0")[0]))
	end()
	require.Equal(t, loadsBefore, disk.DiskLoads(), "open test must not admit non-worker pool mock")

	// Also verify test-owned mock own-1 is never admitted via poolWin.
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("GET", "/own/1")[0]))
	require.Equal(t, loadsBefore, disk.DiskLoads(), "poolWin must never admit test-owned mock")

	// Return to gap: pool-000 MUST now admit cleanly and appear in OutsideTestPool.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("GET", "/item/0")[0]))
	require.Equal(t, loadsBefore+1, disk.DiskLoads(), "gap cohort lookup must decode only 1 matching mock")
	gapPool, _, ok := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok)
	found := false
	for _, m := range gapPool {
		if m != nil && m.Name == "pool-000" {
			found = true
			break
		}
	}
	require.True(t, found, "admitted pool-000 must appear in OutsideTestPool")

	// Admit enough mocks to exceed the 128 KiB budget.
	for i := 1; i < 20; i++ {
		require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("GET", fmt.Sprintf("/item/%d", i))[0]))
	}
	require.Greater(t, pw.residentBytesAtom.Load(), int64(128<<10))

	// While a call is in flight, boundary view swap MUST defer eviction.
	hold := mm.BeginWindowCall()
	mm.ServeExactTest("test-2", []*models.Mock{own})
	require.Greater(t, pw.residentBytesAtom.Load(), int64(128<<10), "in-flight guard must defer boundary eviction")
	hold()

	// Once in-flight == 0, the next boundary swap MUST evict back <= budget
	// and remove evicted names from st.admitted so Go GC can reclaim them.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	require.LessOrEqual(t, pw.residentBytesAtom.Load(), int64(128<<10), "boundary swap with inFlight==0 must evict back within budget")
	require.Greater(t, pw.evictCount.Load(), int64(0))
	if st := mm.exact.outside.cur.Load(); st != nil {
		_, stillAdmitted := st.admitted.Load("pool-000")
		require.False(t, stillAdmitted, "evicted mock pool-000 must be deleted from st.admitted")
	}

	// An evicted mock must re-admit cleanly when requested again.
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("GET", "/item/0")[0]))
	gapPool2, _, ok2 := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok2)
	found2 := false
	for _, m := range gapPool2 {
		if m != nil && m.Name == "pool-000" {
			found2 = true
			break
		}
	}
	require.True(t, found2, "evicted mock must re-admit cleanly on later lookup")

	// PinWindowKind loads all remaining pool mocks of HTTP.
	require.NoError(t, mm.PinWindowKind(models.HTTP, "test-urlNoise"))
	require.False(t, mm.WindowKindActive(models.HTTP))
	pinnedPool, _, okPin := mm.OutsideTestPool(models.HTTP)
	require.True(t, okPin)
	require.Len(t, pinnedPool, poolN, "PinWindowKind must materialize all pool mocks")

	// ResetForReplaySession must clear poolWin cleanly so Set 2 never sees Set 1.
	mm.ResetForReplaySession()
	require.Nil(t, mm.ActiveExactPoolWindow())
}

func TestExactPoolWindow_GiantCohortStreamAndAdmit(t *testing.T) {
	registerTestHTTPExtractor(t)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	const giantN = giantCohortThreshold + 50
	poolNames := make([]string, 0, giantN)
	for i := 0; i < giantN; i++ {
		nm := fmt.Sprintf("giant-%05d", i)
		mk := makeTestPoolHTTPMock(nm, "POST", "/own", fmt.Sprintf(`{"id":%d}`, i), t0.Add(time.Duration(i+1)*time.Millisecond))
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, nm)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, t0, zap.NewNop())
	require.NoError(t, err)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	postKeys, _, _ := integrations.ExtractWindowKeys(makeTestPoolHTTPMock("probe", "POST", "/own", `{"id":0}`, t0))
	require.NotEmpty(t, postKeys)
	exactPostKey := postKeys[0]

	loadsBefore := disk.DiskLoads()
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, exactPostKey))
	require.Equal(t, loadsBefore, disk.DiskLoads(), "giant cohort must defer with 0 decodes")
	require.True(t, mm.HasDeferredGiantCohort(models.HTTP, exactPostKey))

	var target *models.Mock
	wantName := fmt.Sprintf("giant-%05d", giantN-1)
	require.NoError(t, mm.StreamWindowOffHeapCohort(models.HTTP, []string{exactPostKey}, 512, func(chunk []*models.Mock) bool {
		for _, mk := range chunk {
			if mk != nil && mk.Name == wantName {
				target = mk
				return false
			}
		}
		return true
	}))
	require.NotNil(t, target, "giant cohort stream must reach last entry")
	require.NoError(t, mm.AdmitWindowMock(target))

	// Admitted giant-cohort winner must now appear in OutsideTestPool.
	pool, _, ok := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok)
	require.Len(t, pool, 1)
	require.Equal(t, wantName, pool[0].Name)
}

func TestExactPoolWindow_NonKeyPagedKindsAndDNS(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	t.Run("dns_stateless_admit_and_evict", func(t *testing.T) {
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const dnsN = 20
		poolNames := make([]string, 0, dnsN)
		for i := 0; i < dnsN; i++ {
			nm := fmt.Sprintf("dns-pool-%02d", i)
			host := fmt.Sprintf("svc-%d.internal.", i)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Name:    nm,
				Kind:    models.DNS,
				Spec: models.MockSpec{
					ReqTimestampMock: t0.Add(time.Duration(i+1) * time.Millisecond),
					ResTimestampMock: t0.Add(time.Duration(i+2) * time.Millisecond),
					DNSReq:           &models.DNSReq{Name: host, Qtype: 1, Qclass: 1},
					DNSResp:          &models.DNSResp{Answers: []string{"10.0.0.1"}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			require.NoError(t, disk.Add(mk))
			poolNames = append(poolNames, nm)
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		pw, err := NewExactPoolWindow(disk, 1, poolNames, false, t0, zap.NewNop())
		require.NoError(t, err)
		mm.SetExactPoolWindow(pw)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		loadsBefore := disk.DiskLoads()
		_, unf, err := mm.GetStatelessMocksWithErr(models.DNS, "svc-7.internal.")
		require.NoError(t, err)
		require.Equal(t, int64(1), disk.DiskLoads()-loadsBefore, "DNS pool lookup must decode only matching cohort")
		require.Len(t, unf, 1)
		require.Equal(t, "dns-pool-07", unf[0].Name)

		// Boundary swap with budget=1 must evict dns-pool-07 from startup, statelessUnfiltered, and st.admitted.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		require.Greater(t, pw.evictCount.Load(), int64(0))
		if st := mm.exact.outside.cur.Load(); st != nil {
			_, stillAdmitted := st.admitted.Load("dns-pool-07")
			require.False(t, stillAdmitted, "evicted DNS mock must be removed from st.admitted")
		}

		// Re-lookup must re-admit cleanly.
		_, unf2, err := mm.GetStatelessMocksWithErr(models.DNS, "svc-7.internal.")
		require.NoError(t, err)
		require.Len(t, unf2, 1)
		require.Equal(t, "dns-pool-07", unf2[0].Name)
	})

	t.Run("rearm_app_start_and_kept_learning_and_disjoint_id", func(t *testing.T) {
		registerTestHTTPExtractor(t)

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// Put eager boot mocks at globalIdx 0..2 and pool mocks at 3..12.
		// Eager boot mocks get tier-local IDs 0..2 while admitted pool mocks
		// get poolWindowIDBase + globalIdx so TreeDb.idIndex never collides.
		boot0 := makeTestPoolHTTPMock("boot-0", "GET", "/boot/0", "", t0.Add(-3*time.Second))
		boot1 := makeTestPoolHTTPMock("boot-1", "GET", "/boot/1", "", t0.Add(-2*time.Second))
		boot2 := makeTestPoolHTTPMock("boot-2", "GET", "/boot/2", "", t0.Add(-1*time.Second))
		require.NoError(t, disk.Add(boot0))
		require.NoError(t, disk.Add(boot1))
		require.NoError(t, disk.Add(boot2))

		poolNames := make([]string, 0, 10)
		for i := 0; i < 10; i++ {
			nm := fmt.Sprintf("rearm-pool-%02d", i)
			mk := makeTestPoolHTTPMock(nm, "GET", fmt.Sprintf("/rearm/%d", i), "", t0.Add(time.Duration(i+1)*time.Millisecond))
			require.NoError(t, disk.Add(mk))
			poolNames = append(poolNames, nm)
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, t0, zap.NewNop())
		require.NoError(t, err)
		mm.SetExactPoolWindow(pw)
		mm.SetMocksWithWindow([]*models.Mock{boot0, boot1, boot2}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		keyFor := func(path string) string {
			ks, _, _ := integrations.ExtractWindowKeys(makeTestPoolHTTPMock("probe", "GET", path, "", t0))
			require.NotEmpty(t, ks)
			return ks[0]
		}

		// Boot #1 admits rearm-pool-00.
		require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("/rearm/0")))
		p1, _, ok1 := mm.OutsideTestPool(models.HTTP)
		require.True(t, ok1)
		require.Equal(t, 4, len(p1), "boot #1 should have 3 eager boots + 1 admitted pool mock")

		// RearmAppStart rebuilds m.startup from startupInit and MUST reset
		// pw's caches so boot #2 re-admits rearm-pool-00 cleanly instead of
		// short-circuiting on stale completeKeys/resident.
		require.NoError(t, mm.RearmAppStart())
		require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("/rearm/0")))
		p2, _, ok2 := mm.OutsideTestPool(models.HTTP)
		require.True(t, ok2)
		foundRearm := false
		for _, mk := range p2 {
			if mk != nil && mk.Name == "rearm-pool-00" {
				foundRearm = true
				require.GreaterOrEqual(t, mk.TestModeInfo.ID, poolWindowIDBase, "admitted pool mock must use disjoint poolWindowIDBase")
			}
		}
		require.True(t, foundRearm, "boot #2 after RearmAppStart must re-admit rearm-pool-00")

		// ResetExactPoolWindowForKeptLearning must keep poolWin active and
		// drop only admitted mocks so retry cycles re-decode fresh copies
		// while preserving all 3 eager boot mocks in m.startup.
		mm.ResetExactPoolWindowForKeptLearning()
		require.NotNil(t, mm.ActiveExactPoolWindow())
		pAfterReset, _, okReset := mm.OutsideTestPool(models.HTTP)
		require.True(t, okReset)
		require.Len(t, pAfterReset, 3, "all 3 eager boot mocks must survive ResetExactPoolWindowForKeptLearning without idIndex collision")

		require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keyFor("/rearm/0")))
		pRetry, _, okRetry := mm.OutsideTestPool(models.HTTP)
		require.True(t, okRetry)
		require.Len(t, pRetry, 4, "retry cycle after ResetExactPoolWindowForKeptLearning must re-admit rearm-pool-00 cleanly")
	})

	t.Run("request_key_opt_in_kind_no_second_index", func(t *testing.T) {
		unregRK := models.RegisterRequestKeys(models.PostgresV3, func(m *models.Mock) []string {
			if m == nil {
				return nil
			}
			if h := m.Spec.Metadata["sql_hash"]; h != "" {
				return []string{"sql:" + h}
			}
			return nil
		})
		defer unregRK()
		unregOpt := integrations.RegisterExactPoolRequestKeyKind(models.PostgresV3)
		defer unregOpt()

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)

		const n = 30
		poolNames := make([]string, 0, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("pg-gap-%02d", i)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Name:    nm,
				Kind:    models.PostgresV3,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"sql_hash": fmt.Sprintf("h-%d", i)},
					ReqTimestampMock: t0.Add(time.Duration(i+1) * time.Millisecond),
					ResTimestampMock: t0.Add(time.Duration(i+2) * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			require.NoError(t, disk.Add(mk))
			poolNames = append(poolNames, nm)
		}
		// One keyless handshake mock must be loadable via LoadKeylessForKindsWithIdx.
		handshake := &models.Mock{
			Version: models.GetVersion(),
			Name:    "pg-handshake",
			Kind:    models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(-time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		require.NoError(t, disk.Add(handshake))
		require.NoError(t, disk.Flush())
		disk.Finalize()

		keyless, ovf, err := disk.LoadKeylessForKindsWithIdx(integrations.ExactPoolRequestKeyKind, 1024)
		require.NoError(t, err)
		require.False(t, ovf)
		require.Len(t, keyless, 1)
		require.Equal(t, "pg-handshake", keyless[0].Mock.Name)

		mm := NewMockManager(nil, nil, zap.NewNop())
		pw, err := NewExactPoolWindow(disk, 1, poolNames, false, t0, zap.NewNop())
		require.NoError(t, err)
		mm.SetExactPoolWindow(pw)
		mm.SetMocksWithWindow([]*models.Mock{keyless[0].Mock}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		require.True(t, mm.WindowKindActive(models.PostgresV3))

		// Never-recorded key decodes 0 mocks.
		loadsBefore := disk.DiskLoads()
		require.NoError(t, mm.EnsureWindowCohort(models.PostgresV3, "sql:never"))
		require.Equal(t, loadsBefore, disk.DiskLoads())

		// Matching key decodes exactly 1 mock via existing RequestKeys index.
		require.NoError(t, mm.EnsureWindowCohort(models.PostgresV3, "sql:h-17"))
		require.Equal(t, loadsBefore+1, disk.DiskLoads())
		pool, _, ok := mm.OutsideTestPool(models.PostgresV3)
		require.True(t, ok)
		var names []string
		for _, mk := range pool {
			if mk != nil {
				names = append(names, mk.Name)
			}
		}
		require.Contains(t, names, "pg-handshake")
		require.Contains(t, names, "pg-gap-17")
		require.NotContains(t, names, "pg-gap-00")

		// Boundary swap evicts pg-gap-17 back off-heap and clears st.admitted.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		require.Greater(t, pw.evictCount.Load(), int64(0))
		if st := mm.exact.outside.cur.Load(); st != nil {
			_, still := st.admitted.Load("pg-gap-17")
			require.False(t, still)
		}
	})
}

func TestExactPoolWindow_OpenTestDeclaredAndBgAdmittedWithZeroWorkers(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)

	t.Run("declared_session_calls_in_open_test", func(t *testing.T) {
		models.SetSessionCalls([]models.SessionCallRule{{Host: "127.0.0.1:8097", Path: "/session-cfg"}})
		t.Cleanup(func() { models.SetSessionCalls(nil) })

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(4 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		mk := makeTestPoolHTTPMock("declared-cfg-1", "GET", "/session-cfg", "", t0.Add(time.Second))
		require.NoError(t, disk.Add(mk))
		require.NoError(t, disk.Flush())
		disk.Finalize()

		poolNames := []string{"declared-cfg-1"}
		pw, err := NewExactPoolWindow(disk, 8<<20, poolNames, false, time.Time{}, zap.NewNop())
		require.NoError(t, err)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		own := makeTestPoolHTTPMock("own-t1", "GET", "/item", "", t0.Add(5*time.Second))
		mm.ServeExactTest("test-1", []*models.Mock{own})
		v := mm.exactView()
		require.NotNil(t, v)
		require.Equal(t, 0, v.workerCount())
		require.NotNil(t, v.declared)

		keys, pinned, _ := integrations.ExtractWindowKeys(mk)
		require.False(t, pinned)
		require.NotEmpty(t, keys)

		require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keys...))
		require.True(t, startupHasName(mm, "declared-cfg-1"), "declared sessionCall pool mock must be admitted inside open test with zero workers")
	})

	t.Run("background_pool_in_open_test", func(t *testing.T) {
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(4 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		mk := makeTestPoolHTTPMock("bg-poll-1", "GET", "/heartbeat", "", t0.Add(time.Second))
		require.NoError(t, disk.Add(mk))
		require.NoError(t, disk.Flush())
		disk.Finalize()

		poolNames := []string{"bg-poll-1"}
		pw, err := NewExactPoolWindow(disk, 8<<20, poolNames, false, time.Time{}, zap.NewNop())
		require.NoError(t, err)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		own := makeTestPoolHTTPMock("own-t2", "GET", "/item", "", t0.Add(5*time.Second))
		mm.ServeExactTest("test-2", []*models.Mock{own})
		v := mm.exactView()
		require.NotNil(t, v)
		require.Equal(t, 0, v.workerCount())
		require.NotNil(t, v.bg)

		keys, pinned, _ := integrations.ExtractWindowKeys(mk)
		require.False(t, pinned)
		require.NotEmpty(t, keys)

		require.NoError(t, mm.EnsureWindowCohort(models.HTTP, keys...))
		require.True(t, startupHasName(mm, "bg-poll-1"), "background pool mock must be admitted inside open test with zero workers")
	})
}

func TestExactPoolWindow_ConcurrentEnsureEvictAndDetachRace(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 4, 10, 0, 0, time.UTC)

	disk1, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk1.Close() })
	disk1.SetIndexBudget(4 << 20)
	disk1.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const n = 80
	pool1 := make([]string, 0, n)
	keys1 := make([]string, 0, n)
	for i := 0; i < n; i++ {
		nm := fmt.Sprintf("set1-mock-%03d", i)
		mk := makeTestPoolHTTPMock(nm, "GET", fmt.Sprintf("/r/%d", i), strings.Repeat("A", 1024), t0.Add(time.Duration(i+1)*time.Millisecond))
		require.NoError(t, disk1.Add(mk))
		pool1 = append(pool1, nm)
		if ks, pinned, _ := integrations.ExtractWindowKeys(mk); !pinned && len(ks) > 0 {
			keys1 = append(keys1, ks[0])
		}
	}
	require.NotEmpty(t, keys1)
	require.NoError(t, disk1.Flush())
	disk1.Finalize()

	// Tiny budget (4 KiB) forces frequent LRU evictions during parallel access.
	pw1, err := NewExactPoolWindow(disk1, 4<<10, pool1, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw1)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, pool1)

	var wg sync.WaitGroup
	started := make(chan struct{}, 6)
	// Parallel callers exercising EnsureCohort, StreamOffHeapCohort, and EvictOverBudget
	// while a set transition detaches pw1 and installs Set 2.
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				k := keys1[(id*7+i)%len(keys1)]
				end := pw1.BeginCall()
				if i == 0 {
					started <- struct{}{}
				}
				_ = pw1.EnsureCohort(mm, models.HTTP, k)
				_ = pw1.StreamOffHeapCohort(mm, models.HTTP, []string{k}, 8, func(_ []*models.Mock) bool { return true })
				end()
				pw1.EvictOverBudget(mm)
			}
		}(g)
	}

	// Wait until all 6 worker goroutines are actively in-flight before detaching
	// pw1 and staging Set 2, guaranteeing real overlap under -race.
	for g := 0; g < 6; g++ {
		<-started
	}
	set2Mock := makeTestPoolHTTPMock("set2-only", "GET", "/set2/ok", "", t0.Add(10*time.Second))
	mm.ResetForReplaySession()
	require.False(t, pw1.published.Load(), "ResetForReplaySession must unpublish detached ExactPoolWindow")
	mm.SetMocksWithWindow(nil, []*models.Mock{set2Mock}, models.BaseTime, t0.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"set2-only"})

	wg.Wait()

	// Verify zero Set 1 mocks leaked into Set 2's startup tree or outside admitted map.
	for _, nm := range pool1 {
		require.False(t, startupHasName(mm, nm), "detached set1 mock %s leaked into set2 startup tree", nm)
	}
	require.True(t, startupHasName(mm, "set2-only"))
}
