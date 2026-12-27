package proxy

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAppStartDiskKeyCache_AdmittedAndEvictedInvalidation proves [cinet] B1:
// mutating outsideState.admitted via notePoolWindowAdmitted /
// forgetPoolWindowAdmitted invalidates diskKeyCache immediately so:
// (a) a pre-cutoff per-test mock admitted after an earlier cached miss becomes
// visible on the very next RangeAppStartByKeys call, and
// (b) an evicted mock's cached resLoad closure is dropped immediately instead
// of pinning the evicted payload or still serving it as resident.
func TestAppStartDiskKeyCache_AdmittedAndEvictedInvalidation(t *testing.T) {
	t.Cleanup(func() { bootEarlyStopDisabled.Store(false) })
	t.Cleanup(models.RegisterAnswerPlaced(models.PostgresV3, func(*models.Mock) bool { return false }))
	t.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(mk *models.Mock) []string {
		if mk != nil && mk.Spec.Metadata != nil {
			if k := mk.Spec.Metadata["pg_key"]; k != "" {
				return []string{k}
			}
		}
		return nil
	}))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)}}

	lateAdmit := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "pg-p0-late-admit",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(time.Second + time.Millisecond),
			Metadata:         map[string]string{"type": "mocks", "pg_key": "k-admit"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(wins)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.PostgresV3 {
			return nil
		}
		if isResident != nil && isResident(lateAdmit.Name) {
			cur := lateAdmit
			visit(cur.Name, func() (*models.Mock, error) { return cur, nil })
		}
		return nil
	}, true)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{lateAdmit.Name})

	collect := func() []string {
		var got []string
		used, err := mm.RangeAppStartByKeys(mm, models.PostgresV3, []string{"k-admit"}, func(name string, load func() (*models.Mock, error)) bool {
			mk, lerr := load()
			require.NoError(t, lerr)
			if mk != nil {
				got = append(got, mk.Name)
			}
			return true
		})
		require.NoError(t, err)
		require.True(t, used)
		return got
	}

	// Call 1: before admission, lateAdmit is not resident -> caches empty list.
	require.Empty(t, collect(), "before admission lateAdmit should not be returned")

	// Admit lateAdmit into outsideState.admitted via ExactPoolWindow hook.
	mm.notePoolWindowAdmitted([]treeBatchEntry{{mk: lateAdmit}})

	// Call 2: diskKeyCache must be invalidated so lateAdmit is now visible.
	require.Equal(t, []string{lateAdmit.Name}, collect(),
		"admitting lateAdmit must invalidate cached miss in diskKeyCache")

	// Evict lateAdmit from outsideState.admitted.
	mm.forgetPoolWindowAdmitted([]string{lateAdmit.Name})

	// Call 3: diskKeyCache must drop the evicted resLoad entry immediately.
	require.Empty(t, collect(),
		"evicting lateAdmit must invalidate cached resLoad entry in diskKeyCache")
}

// TestAppStartEarlyStopFiresWithEnterpriseHooksActive proves cc2 strict Fix
// Along 1: registering StagingWithStartup (HTTP/2) and CarryOver (Pulsar)
// globally no longer disables TreeDb app-start early-stop on trees that contain
// no matching exempt recordings, while trees that DO contain an exempt
// post-cutoff recording still return it without early-stopping past it.
func TestAppStartEarlyStopFiresWithEnterpriseHooksActive(t *testing.T) {
	t.Cleanup(func() { bootEarlyStopDisabled.Store(false) })
	t.Cleanup(models.RegisterStagingNeed(models.HTTP2, models.StagingNeed{
		Use: models.StagingWithStartup,
		Match: func(mk *models.Mock) bool {
			return mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["h2_boot"] == "1"
		},
	}))
	t.Cleanup(models.RegisterCarryOver(models.Kind("Pulsar"), func(mk *models.Mock) bool {
		return mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["pulsar_send"] == "1"
	}))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)}}

	// 1. Non-exempt MongoDB tree (30,000 mocks): early-stop MUST fire even
	// though HTTP/2 StagingWithStartup and Pulsar CarryOver are registered.
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(wins)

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
		nm := fmt.Sprintf("mongo-ent-%06d", i)
		names = append(names, nm)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.Mongo,
			Name:    nm,
			Spec: models.MockSpec{
				ReqTimestampMock: reqT,
				ResTimestampMock: reqT.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		})
	}
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	hitsBefore := bootEarlyStopHits.Load()
	pool, _, ok := mm.OutsideTestPool(models.Mongo)
	require.True(t, ok)
	require.Len(t, pool, 100)
	require.Greater(t, bootEarlyStopHits.Load(), hitsBefore,
		"early-stop must fire on non-exempt trees even when HTTP/2 StagingWithStartup and Pulsar CarryOver are registered")

	// 2. HTTP/2 tree containing a post-cutoff StagingWithStartup mock MUST NOT
	// skip that exempt mock.
	mmH2 := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmH2.Close)
	mmH2.ResetForReplaySession()
	mmH2.ArmSetFence()
	mmH2.SeedRecordedWindows(wins)

	h2P0 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP2,
		Name:    "h2-p0",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(time.Second + time.Millisecond),
			Metadata:         map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
	h2Later := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP2,
		Name:    "h2-later-hidden",
		Spec: models.MockSpec{
			ReqTimestampMock: cutoff.Add(time.Second),
			ResTimestampMock: cutoff.Add(time.Second + time.Millisecond),
			Metadata:         map[string]string{"type": "mocks"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
	h2Exempt := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP2,
		Name:    "h2-post-cutoff-staged",
		Spec: models.MockSpec{
			ReqTimestampMock: cutoff.Add(2 * time.Second),
			ResTimestampMock: cutoff.Add(2*time.Second + time.Millisecond),
			Metadata:         map[string]string{"type": "mocks", "h2_boot": "1"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
	mmH2.SetMocksWithWindow([]*models.Mock{h2P0, h2Later, h2Exempt}, nil, models.BaseTime, cutoff.Add(time.Hour))
	mmH2.ServeExactPool(models.PoolKeyNone, []string{h2P0.Name, h2Later.Name, h2Exempt.Name})

	h2Pool, _, h2OK := mmH2.OutsideTestPool(models.HTTP2)
	require.True(t, h2OK)
	require.Equal(t, []string{h2P0.Name, h2Exempt.Name}, mockSliceNames(h2Pool))
}

// TestAppStartDiskKeyCache_RealDiskMocksRandomParityAndAAB proves cc2 strict
// Fix Along 3 (Q17 + Q20): real DiskMocks + FindExactAppStartDiskMock with
// interleaved claims yields identical match name, refusal, and consumed state
// with diskKeyCache enabled vs disabled across randomized sequences and an
// explicit A, A, B row for both reads and refused database writes.
func TestAppStartDiskKeyCache_RealDiskMocksRandomParityAndAAB(t *testing.T) {
	t.Cleanup(func() { bootEarlyStopDisabled.Store(false) })
	t.Cleanup(models.RegisterAnswerPlaced(models.PostgresV3, func(*models.Mock) bool { return false }))
	t.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(mk *models.Mock) []string {
		if mk != nil && mk.Spec.Metadata != nil {
			if k := mk.Spec.Metadata["pg_key"]; k != "" {
				return []string{k}
			}
		}
		return nil
	}))
	t.Cleanup(models.RegisterWriteKind(models.PostgresV3, func(mk *models.Mock) (string, bool) {
		if mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["op"] == "write" {
			return "pg_write", true
		}
		return "", false
	}))
	t.Cleanup(models.RegisterReadKind(models.PostgresV3, func(mk *models.Mock) bool {
		return mk != nil && mk.Spec.Metadata != nil && mk.Spec.Metadata["op"] == "read"
	}))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(30 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(10 * time.Second)}}

	runDiskSeq := func(t *testing.T, disableFast bool, mocks []*models.Mock, queries []struct {
		key        string
		body       string
		unusedOnly bool
	}) []string {
		t.Helper()
		bootEarlyStopDisabled.Store(disableFast)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		defer func() { _ = disk.Close() }()
		disk.SetIndexBudget(8 << 20)
		var resident []*models.Mock
		var names []string
		for _, mk := range mocks {
			cp := *mk
			if mk.Spec.Metadata != nil {
				cp.Spec.Metadata = make(map[string]string, len(mk.Spec.Metadata))
				for k, v := range mk.Spec.Metadata {
					cp.Spec.Metadata[k] = v
				}
			}
			require.NoError(t, disk.Add(&cp))
			names = append(names, cp.Name)
			if cp.TestModeInfo.Lifetime == models.LifetimePerTest {
				resident = append(resident, &cp)
			}
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(wins)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, true)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(resident, nil, models.BaseTime, cutoff.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		results := make([]string, 0, len(queries))
		for _, q := range queries {
			qBody := q.body
			mk, lerr := integrations.FindExactAppStartDiskMock(
				mm,
				integrations.AppStartDiskLookup{
					Kind:   models.PostgresV3,
					Keys:   []string{q.key},
					IsRead: !q.unusedOnly,
					Equal: func(cand *models.Mock) bool {
						return cand != nil && cand.Spec.Metadata != nil && cand.Spec.Metadata["body"] == qBody
					},
				},
			)
			require.NoError(t, lerr)
			if mk == nil {
				results = append(results, "REFUSED")
				continue
			}
			results = append(results, mk.Name)
		}
		return results
	}

	// 1. Explicit A, A, B row for both reads (1, 1, 2) and refused PG writes (1, REFUSED, 2).
	for _, op := range []string{"read", "write"} {
		t.Run("AAB_"+op, func(t *testing.T) {
			d1 := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    "d1-" + op,
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(time.Second),
					ResTimestampMock: base.Add(time.Second + time.Millisecond),
					Metadata:         map[string]string{"type": "mocks", "pg_key": "k-aab", "body": "A", "op": op},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
			}
			d2 := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    "d2-" + op,
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(2 * time.Second),
					ResTimestampMock: base.Add(2*time.Second + time.Millisecond),
					Metadata:         map[string]string{"type": "mocks", "pg_key": "k-aab", "body": "B", "op": op},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
			}
			queries := []struct {
				key        string
				body       string
				unusedOnly bool
			}{
				{key: "k-aab", body: "A", unusedOnly: op == "write"},
				{key: "k-aab", body: "A", unusedOnly: op == "write"},
				{key: "k-aab", body: "B", unusedOnly: op == "write"},
			}
			fastRes := runDiskSeq(t, false, []*models.Mock{d1, d2}, queries)
			fullRes := runDiskSeq(t, true, []*models.Mock{d1, d2}, queries)
			require.Equal(t, fullRes, fastRes, "fast disk cache must match full disk walk on A, A, B")
			if op == "read" {
				require.Equal(t, []string{d1.Name, d1.Name, d2.Name}, fastRes)
			} else {
				require.Equal(t, []string{d1.Name, "REFUSED", d2.Name}, fastRes)
			}
		})
	}

	// 2. 60 randomized real-DiskMocks sequences with interleaved claims (mixed
	// LifetimeSession + LifetimePerTest, pre- and post-cutoff, reads + writes).
	for seed := int64(1); seed <= 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		n := 6 + rng.Intn(14)
		mocks := make([]*models.Mock, 0, n)
		keys := []string{"k0", "k1", "k2"}
		bodies := []string{"b0", "b1", "b2"}
		for i := 0; i < n; i++ {
			k := keys[rng.Intn(len(keys))]
			b := bodies[rng.Intn(len(bodies))]
			op := "read"
			if rng.Intn(3) == 0 {
				op = "write"
			}
			life := models.LifetimeSession
			if rng.Intn(2) == 0 {
				life = models.LifetimePerTest
			}
			ts := base.Add(time.Duration(i+1) * time.Second)
			if rng.Intn(3) == 0 {
				ts = cutoff.Add(time.Duration(i+1) * time.Second)
			}
			mocks = append(mocks, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    fmt.Sprintf("rnd-%d-%02d", seed, i),
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					Metadata:         map[string]string{"type": "mocks", "pg_key": k, "body": b, "op": op},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: life, LifetimeDerived: true},
			})
		}
		var queries []struct {
			key        string
			body       string
			unusedOnly bool
		}
		for q := 0; q < 15; q++ {
			queries = append(queries, struct {
				key        string
				body       string
				unusedOnly bool
			}{
				key:        keys[rng.Intn(len(keys))],
				body:       bodies[rng.Intn(len(bodies))],
				unusedOnly: rng.Intn(3) == 0,
			})
		}
		fastRes := runDiskSeq(t, false, mocks, queries)
		fullRes := runDiskSeq(t, true, mocks, queries)
		require.Equal(t, fullRes, fastRes, "seed=%d real-DiskMocks fast != full", seed)
	}
}
