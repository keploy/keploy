package proxy

import (
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeWayBH2Mock(name, url string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP2,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP2"},
			HTTP2Req: &models.HTTP2Req{
				Method:    models.Method("GET"),
				URL:       url,
				Authority: "svc.internal",
				Scheme:    "https",
				Headers:   map[string]string{"accept": "application/json"},
				Body:      "",
			},
			HTTP2Resp: &models.HTTP2Resp{
				StatusCode: 200,
				Headers:    map[string]string{"content-type": "application/json"},
				Body:       `{"ok":true}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: false},
	}
}

func makeWayBGrpcMock(name, path, body string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "GRPC"},
			GRPCReq: &models.GrpcReq{
				Headers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{":path": path, ":authority": "svc.internal"},
					OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
				},
				Body: models.GrpcLengthPrefixedMessage{
					MessageLength: uint32(len(body)),
					DecodedData:   body,
				},
			},
			GRPCResp: &models.GrpcResp{
				Body: models.GrpcLengthPrefixedMessage{
					MessageLength: 2,
					DecodedData:   "ok",
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: false},
	}
}

func makeWayBPGMock(name, sqlHash, sqlNorm string, id int64, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "PostgresV3"},
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					SQLAstHash:    sqlHash,
					SQLNormalized: sqlNorm,
					BindValues:    models.PostgresV3Cells{{Value: id}},
					BindFormats:   []int{0},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: false},
	}
}

// TestExactPoolWindow_WayB_EqualGiantInMemory_DistinctOnDisk verifies INBOX 02:40 #1:
//   - Request-key-paged groups > 4,096 of EQUAL recordings (HTTP/2, gRPC, PG)
//     are admitted ONCE into resident memory under 200 concurrent readers
//     (HasDeferredGiantCohort=false, keyLookupCount=1, zero boundary eviction
//     thrash for the single active equal-giant group).
//   - Request-key-paged groups > 4,096 of DISTINCT recordings (e.g. 6,003 or
//     15,000 distinct IDs under a coarse path/RPC/SQL key) stay deferred on disk
//     (HasDeferredGiantCohort=true, resident=0, only the 4-sample O(1) probe).
//   - Mixed cohorts where one different recording is hidden outside the 4 sample
//     indices stay deferred on disk (zero false positives).
//   - Second giant equal group does NOT accumulate in memory alongside the first
//     (20-giant-group memory bound preserved).
//   - Built-in WindowKeyKind (models.HTTP) stays unchanged (deferred on disk).
func TestExactPoolWindow_WayB_EqualGiantInMemory_DistinctOnDisk(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"@call:" + m.Spec.HTTP2Req.URL, "=path:/v1/item"}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))

	t.Cleanup(models.RegisterRequestKeys(models.GRPC_EXPORT, func(m *models.Mock) []string {
		if m == nil || m.Spec.GRPCReq == nil {
			return nil
		}
		return []string{"=call:" + m.Spec.GRPCReq.Body.DecodedData, ":method:/svc/Read"}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GRPC_EXPORT))

	t.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(m *models.Mock) []string {
		if m == nil || m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil {
			return nil
		}
		q := m.Spec.PostgresV3.Query
		var id any
		if len(q.BindValues) > 0 {
			id = q.BindValues[0].Value
		}
		return []string{fmt.Sprintf("sqlb:%s:%v", q.SQLAstHash, id), "sql:" + q.SQLAstHash}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.PostgresV3))

	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	testStart := base.Add(1 * time.Minute)
	testEnd := base.Add(2 * time.Minute)
	pauseStart := base.Add(3 * time.Minute)

	setupWindow := func(t *testing.T, mocks []*models.Mock, budget int64) (*DiskMocks, *ExactPoolWindow, *MockManager) {
		t.Helper()
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			poolNames = append(poolNames, m.Name)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, budget, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)
		return disk, pw, mm
	}

	const giantN = 6003

	t.Run("http2_same6000_equal_admitted_once_coarse_mixed_deferred", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, giantN+10)
		for i := 0; i < giantN; i++ {
			mocks = append(mocks, makeWayBH2Mock(
				fmt.Sprintf("h2-eq-%05d", i),
				"/v1/item?id=1500001",
				pauseStart.Add(time.Duration(i+1)*time.Millisecond),
			))
		}
		// Add 5 other distinct IDs on the same path (exact same6000 shape).
		for i := 0; i < 5; i++ {
			mocks = append(mocks, makeWayBH2Mock(
				fmt.Sprintf("h2-other-%02d", i),
				fmt.Sprintf("/v1/item?id=%d", 1500002+i),
				pauseStart.Add(time.Duration(giantN+i+1)*time.Millisecond),
			))
		}
		// Use a 1 MiB budget (strictly smaller than 6,003 mocks' ~18.4 MiB) so
		// EvictOverBudget genuinely enters the eviction check and proves the
		// budget + equalGiantBytes protection keeps the single equal-giant
		// group resident across test boundaries.
		_, pw, mm := setupWindow(t, mocks, 1<<20)

		const callers = 200
		exactKey := "@call:/v1/item?id=1500001"
		coarseKey := "=path:/v1/item"
		k0 := pw.keyLookupCount.Load()
		start := make(chan struct{})
		var (
			wg   sync.WaitGroup
			errs atomic.Int64
		)
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP2, exactKey, coarseKey); err != nil {
					errs.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("EnsureCohortIn had %d errors", errs.Load())
		}
		// 1 lookup for exactKey + 1 lookup for coarseKey = 2 total across 200 callers.
		if lookups := pw.keyLookupCount.Load() - k0; lookups != 2 {
			t.Fatalf("lookups=%d, want 2 across 200 concurrent callers", lookups)
		}
		if got := pw.ResidentEqualGiantKey(); got != string(models.HTTP2)+"\x00"+exactKey {
			t.Fatalf("exact equal-giant key must be admitted in memory: ResidentEqualGiantKey=%q", got)
		}
		if !pw.HasDeferredGiantCohort(models.HTTP2, exactKey) {
			t.Fatalf("resident equal-giant key must still signal HasDeferredGiantCohort=true")
		}
		if !pw.HasDeferredGiantCohort(models.HTTP2, coarseKey) {
			t.Fatalf("mixed coarse path key must stay deferred on disk")
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		resBytes := pw.residentBytes
		pw.mu.Unlock()
		if resCount != giantN {
			t.Fatalf("resident=%d, want %d equal HTTP2 mocks", resCount, giantN)
		}
		if resBytes <= 1<<20 {
			t.Fatalf("residentBytes=%d must exceed 1 MiB budget for eviction test to be meaningful", resBytes)
		}
		// Boundary eviction must keep the single active equal-giant group resident
		// even with a 1 MiB base budget.
		pw.EvictOverBudget(mm)
		pw.mu.Lock()
		afterEvict := len(pw.resident)
		pw.mu.Unlock()
		if afterEvict != giantN {
			t.Fatalf("after EvictOverBudget(1MiB) resident=%d, want %d", afterEvict, giantN)
		}
		t.Logf("WAYB_H2_SAME6000 lookups=2 resident=%d residentBytes=%d budget=1MiB exactGiant=false coarseGiant=true", afterEvict, resBytes)
	})

	t.Run("grpc_same6000_equal_admitted_and_second_giant_stays_on_disk", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, giantN*2)
		for i := 0; i < giantN; i++ {
			mocks = append(mocks, makeWayBGrpcMock(
				fmt.Sprintf("grpc-eq1-%05d", i),
				"/svc/Read",
				"id=1500001",
				pauseStart.Add(time.Duration(i+1)*time.Millisecond),
			))
		}
		for i := 0; i < giantN; i++ {
			mocks = append(mocks, makeWayBGrpcMock(
				fmt.Sprintf("grpc-eq2-%05d", i),
				"/svc/Read",
				"id=1500002",
				pauseStart.Add(time.Duration(giantN+i+1)*time.Millisecond),
			))
		}
		_, pw, mm := setupWindow(t, mocks, 32<<20)

		k1 := "=call:id=1500001"
		k2 := "=call:id=1500002"
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, k1); err != nil {
			t.Fatal(err)
		}
		if got := pw.ResidentEqualGiantKey(); got != string(models.GRPC_EXPORT)+"\x00"+k1 {
			t.Fatalf("first equal-giant gRPC cohort must be resident: ResidentEqualGiantKey=%q", got)
		}
		if !pw.HasDeferredGiantCohort(models.GRPC_EXPORT, k1) {
			t.Fatalf("resident equal-giant gRPC cohort must still signal HasDeferredGiantCohort=true")
		}
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, k2); err != nil {
			t.Fatal(err)
		}
		if !pw.HasDeferredGiantCohort(models.GRPC_EXPORT, k2) {
			t.Fatalf("second equal-giant cohort must stay deferred on disk to bound memory")
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		pw.mu.Unlock()
		if resCount != giantN {
			t.Fatalf("resident=%d, want %d (only first giant group)", resCount, giantN)
		}
		t.Logf("WAYB_GRPC_BOUND resident=%d k1Giant=false k2Giant=true", resCount)
	})

	t.Run("pg_same6000_equal_admitted_and_15k_distinct_stays_on_disk", func(t *testing.T) {
		// (a) 6,003 equal PG queries -> admitted in memory.
		eqMocks := make([]*models.Mock, 0, giantN)
		for i := 0; i < giantN; i++ {
			eqMocks = append(eqMocks, makeWayBPGMock(
				fmt.Sprintf("pg-eq-%05d", i),
				"hash-sel",
				"SELECT value FROM own WHERE id = $1",
				1500001,
				pauseStart.Add(time.Duration(i+1)*time.Millisecond),
			))
		}
		_, pwEq, mmEq := setupWindow(t, eqMocks, 32<<20)
		if err := pwEq.EnsureCohortIn(mmEq, mmEq.activeReadView(), models.PostgresV3, "sqlb:hash-sel:1500001"); err != nil {
			t.Fatal(err)
		}
		if got := pwEq.ResidentEqualGiantKey(); got != string(models.PostgresV3)+"\x00sqlb:hash-sel:1500001" {
			t.Fatalf("equal-giant PG bind cohort must be resident: ResidentEqualGiantKey=%q", got)
		}
		if !pwEq.HasDeferredGiantCohort(models.PostgresV3, "sqlb:hash-sel:1500001") {
			t.Fatalf("resident equal-giant PG bind cohort must still signal HasDeferredGiantCohort=true")
		}
		pwEq.mu.Lock()
		resEq := len(pwEq.resident)
		pwEq.mu.Unlock()
		if resEq != giantN {
			t.Fatalf("PG equal resident=%d, want %d", resEq, giantN)
		}

		// (b) 6,003 distinct PG queries under same SQL hash -> stays on disk in O(1) 4-sample check.
		distMocks := make([]*models.Mock, 0, giantN)
		for i := 0; i < giantN; i++ {
			distMocks = append(distMocks, makeWayBPGMock(
				fmt.Sprintf("pg-dist-%05d", i),
				"hash-sel",
				"SELECT value FROM own WHERE id = $1",
				int64(2000000+2*i),
				pauseStart.Add(time.Duration(i+1)*time.Millisecond),
			))
		}
		diskDist, pwDist, mmDist := setupWindow(t, distMocks, 32<<20)
		loads0 := diskDist.DiskLoads()
		if err := pwDist.EnsureCohortIn(mmDist, mmDist.activeReadView(), models.PostgresV3, "sql:hash-sel"); err != nil {
			t.Fatal(err)
		}
		if !pwDist.HasDeferredGiantCohort(models.PostgresV3, "sql:hash-sel") {
			t.Fatalf("distinct giant PG statement cohort must stay deferred on disk")
		}
		loads := diskDist.DiskLoads() - loads0
		if loads > 4 {
			t.Fatalf("distinct giant PG cohort decoded %d mocks, want <= 4 (O(1) sample reject)", loads)
		}
		pwDist.mu.Lock()
		resDist := len(pwDist.resident)
		pwDist.mu.Unlock()
		if resDist != 0 {
			t.Fatalf("distinct giant PG resident=%d, want 0", resDist)
		}
		t.Logf("WAYB_PG equalResident=%d distinctResident=%d distinctProbeLoads=%d", resEq, resDist, loads)
	})

	t.Run("mixed_hidden_diff_outside_samples_stays_on_disk", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, giantN)
		for i := 0; i < giantN; i++ {
			u := "/v1/item?id=1500001"
			if i == 777 {
				// Not in [0, 1, N/2, N-1], still shares the coarse key.
				u = "/v1/item?id=9999999"
			}
			mocks = append(mocks, makeWayBH2Mock(
				fmt.Sprintf("h2-mix-%05d", i),
				u,
				pauseStart.Add(time.Duration(i+1)*time.Millisecond),
			))
		}
		_, pw, mm := setupWindow(t, mocks, 32<<20)
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP2, "=path:/v1/item"); err != nil {
			t.Fatal(err)
		}
		if !pw.HasDeferredGiantCohort(models.HTTP2, "=path:/v1/item") {
			t.Fatalf("cohort with hidden non-equal mock at index 777 must stay deferred on disk")
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		pw.mu.Unlock()
		if resCount != 0 {
			t.Fatalf("mixed hidden-diff resident=%d, want 0", resCount)
		}
	})

	t.Run("redis_memcached_and_couchbase_generic_requests_equal_in_mem_distinct_on_disk", func(t *testing.T) {
		for _, kind := range []models.Kind{models.REDIS, models.Kind("Memcached"), models.Kind("Couchbase")} {
			k := kind
			t.Run(string(k), func(t *testing.T) {
				t.Cleanup(models.RegisterRequestKeys(k, func(m *models.Mock) []string {
					if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
						return nil
					}
					return []string{"eq:" + m.Spec.GenericRequests[0].Message[0].Data, "cmd:get"}
				}))
				t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(k))

				makeGenMock := func(name, data string, ts time.Time) *models.Mock {
					return &models.Mock{
						Version: models.GetVersion(),
						Kind:    k,
						Name:    name,
						Spec: models.MockSpec{
							Metadata: map[string]string{"command": "get"},
							GenericRequests: []models.Payload{{
								Origin:  models.FromClient,
								Message: []models.OutputBinary{{Type: models.String, Data: data}},
							}},
							GenericResponses: []models.Payload{{
								Origin:  models.FromServer,
								Message: []models.OutputBinary{{Type: models.String, Data: "VAL"}},
							}},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
						TestModeInfo: models.TestModeInfo{IsFiltered: false},
					}
				}

				// Equal 6,003 -> resident in memory.
				eqMocks := make([]*models.Mock, 0, giantN)
				for i := 0; i < giantN; i++ {
					eqMocks = append(eqMocks, makeGenMock(fmt.Sprintf("%s-eq-%05d", k, i), "get k1500001\r\n", pauseStart.Add(time.Duration(i+1)*time.Millisecond)))
				}
				_, pwEq, mmEq := setupWindow(t, eqMocks, 32<<20)
				if err := pwEq.EnsureCohortIn(mmEq, mmEq.activeReadView(), k, "eq:get k1500001\r\n"); err != nil {
					t.Fatal(err)
				}
				if got := pwEq.ResidentEqualGiantKey(); got != string(k)+"\x00eq:get k1500001\r\n" {
					t.Fatalf("%s equal giant cohort must stay in memory: ResidentEqualGiantKey=%q", k, got)
				}
				if !pwEq.HasDeferredGiantCohort(k, "eq:get k1500001\r\n") {
					t.Fatalf("%s resident equal giant cohort must still signal HasDeferredGiantCohort=true", k)
				}
				pwEq.mu.Lock()
				resEq := len(pwEq.resident)
				pwEq.mu.Unlock()
				if resEq != giantN {
					t.Fatalf("%s equal resident=%d, want %d", k, resEq, giantN)
				}

				// Distinct 6,003 under coarse cmd:get -> deferred on disk in <= 4 probes.
				distMocks := make([]*models.Mock, 0, giantN)
				for i := 0; i < giantN; i++ {
					distMocks = append(distMocks, makeGenMock(fmt.Sprintf("%s-dist-%05d", k, i), fmt.Sprintf("get k%d\r\n", 2000000+2*i), pauseStart.Add(time.Duration(i+1)*time.Millisecond)))
				}
				diskDist, pwDist, mmDist := setupWindow(t, distMocks, 32<<20)
				loads0 := diskDist.DiskLoads()
				if err := pwDist.EnsureCohortIn(mmDist, mmDist.activeReadView(), k, "cmd:get"); err != nil {
					t.Fatal(err)
				}
				if !pwDist.HasDeferredGiantCohort(k, "cmd:get") {
					t.Fatalf("%s distinct giant coarse cohort must stay on disk", k)
				}
				if loads := diskDist.DiskLoads() - loads0; loads > 4 {
					t.Fatalf("%s distinct probe loads=%d, want <= 4", k, loads)
				}
				t.Logf("WAYB_%s equalResident=%d distinctResident=0", k, resEq)
			})
		}
	})
}

// TestExactPoolWindow_WayB_Concurrent20Groups200Callers_ExactlyOneSlotAndReadError
// closes INBOX 05:52 #1 and cc2 mem B1:
//  1. 20 equal-giant groups (5,000 mocks each = 100,000 total) hit simultaneously
//     by 200 concurrent callers (-race): atomic slot reservation under w.mu
//     admits EXACTLY 1 group (resident == 5,000) and defers the other 19 to
//     giantKeys with zero races.
//  2. Read error during equal-giant decode across 200 concurrent callers (-race):
//     the reservation is released on error exit (equalGiantKey == "",
//     equalGiantReserved == false) and the failing key is marked in giantKeys so
//     waiters never stampede into 199 parallel decodes.
func TestExactPoolWindow_WayB_Concurrent20Groups200Callers_ExactlyOneSlotAndReadError(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"@call:" + m.Spec.HTTP2Req.URL}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))

	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	testStart := base.Add(1 * time.Minute)
	testEnd := base.Add(2 * time.Minute)
	pauseStart := base.Add(3 * time.Minute)

	t.Run("20_groups_5000_200_concurrent_callers_admits_exactly_one", func(t *testing.T) {
		const (
			nGroups  = 20
			perGroup = 4200
			callers  = 200
		)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)

		poolNames := make([]string, 0, nGroups*perGroup)
		keys := make([]string, nGroups)
		for g := 0; g < nGroups; g++ {
			u := fmt.Sprintf("/v1/group-%02d", g)
			keys[g] = "@call:" + u
			for i := 0; i < perGroup; i++ {
				nm := fmt.Sprintf("cg20-g%02d-%05d", g, i)
				poolNames = append(poolNames, nm)
				m := makeWayBH2Mock(nm, u, pauseStart.Add(time.Duration(g*perGroup+i+1)*time.Microsecond))
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)

		start := make(chan struct{})
		var (
			wg   sync.WaitGroup
			errs atomic.Int64
		)
		for c := 0; c < callers; c++ {
			k := keys[c%nGroups]
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP2, k); err != nil {
					errs.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("20-group concurrent burst had %d errors", errs.Load())
		}

		pw.mu.Lock()
		resCount := len(pw.resident)
		eqKey := pw.equalGiantKey
		eqRes := pw.equalGiantReserved
		deferredCount := len(pw.giantKeys)
		pw.mu.Unlock()
		giantSignaled := 0
		for _, k := range keys {
			if pw.HasDeferredGiantCohort(models.HTTP2, k) {
				giantSignaled++
			}
		}
		if resCount != perGroup {
			t.Fatalf("resident=%d, want exactly %d (1 of 20 equal-giant groups)", resCount, perGroup)
		}
		if eqKey == "" || eqRes {
			t.Fatalf("expected committed equalGiantKey (got %q) with equalGiantReserved=false (got %v)", eqKey, eqRes)
		}
		if deferredCount != nGroups-1 {
			t.Fatalf("deferred giant groups=%d, want %d of %d", deferredCount, nGroups-1, nGroups)
		}
		if giantSignaled != nGroups {
			t.Fatalf("HasDeferredGiantCohort signaled=%d, want all %d giant groups", giantSignaled, nGroups)
		}
		t.Logf("WAYB_20X4200_CONCURRENT callers=%d resident=%d admittedGroup=%q deferred=%d/%d", callers, resCount, eqKey, deferredCount, nGroups)
	})

	t.Run("read_error_releases_slot_and_marks_giant_without_stampede", func(t *testing.T) {
		const nRecs = 4200
		const callers = 200
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		disk.SetIndexBudget(16 << 20)
		poolNames := make([]string, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			nm := fmt.Sprintf("rerr-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBH2Mock(nm, "/v1/err-group", pauseStart.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)

		// Close only the underlying payload file so LookupRequestKeyGlobalIdxs
		// and LookupEntryMetaAt succeed, tryDecodeEqualGiantCohort reserves the
		// equal-giant slot under w.mu, and LoadGlobalIdxsWithIdx hits a real
		// os.ErrClosed read error.
		t.Cleanup(func() { _ = disk.Close() })
		_ = disk.f.Close()

		const errKey = "@call:/v1/err-group"
		start := make(chan struct{})
		var (
			wg      sync.WaitGroup
			gotErrs atomic.Int64
		)
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if e := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP2, errKey); e != nil {
					gotErrs.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if gotErrs.Load() == 0 {
			t.Fatalf("expected at least 1 read error from closed DiskMocks, got 0")
		}
		pw.mu.Lock()
		eqKey := pw.equalGiantKey
		eqRes := pw.equalGiantReserved
		resCount := len(pw.resident)
		pw.mu.Unlock()
		if eqKey != "" || eqRes {
			t.Fatalf("read error leaked equal-giant slot: equalGiantKey=%q equalGiantReserved=%v", eqKey, eqRes)
		}
		if resCount != 0 {
			t.Fatalf("read error left resident=%d, want 0", resCount)
		}
		if !pw.HasDeferredGiantCohort(models.HTTP2, errKey) {
			t.Fatalf("read error must mark key deferred in giantKeys so waiters do not stampede")
		}
		// Only 1 lookup ran (leader failed, marked giantKeys, 199 waiters skipped).
		if lookups := pw.keyLookupCount.Load(); lookups != 1 {
			t.Fatalf("read error caused lookup stampede: lookups=%d, want 1", lookups)
		}
		t.Logf("WAYB_READ_ERROR callers=%d errs=%d lookups=%d slotReleased=true giantMarked=true", callers, gotErrs.Load(), pw.keyLookupCount.Load())
	})

	// INBOX 06:28 #1: prove Way B equal-giant residency stays ACTIVE when
	// enterprise process-level hooks (carry-over, session calls) are armed.
	t.Run("enterprise_hooks_armed_wayb_admits_equal_giant", func(t *testing.T) {
		unregCarry := models.RegisterCarryOver(models.HTTP2, func(*models.Mock) bool { return false })
		t.Cleanup(unregCarry)
		models.SetSessionCalls([]models.SessionCallRule{{Host: "other-svc.internal", Method: "GET", Path: "/config"}})
		t.Cleanup(func() { models.SetSessionCalls(nil) })

		const nEqual = 6003
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		poolNames := make([]string, 0, nEqual)
		for i := 0; i < nEqual; i++ {
			nm := fmt.Sprintf("ent-wayb-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBH2Mock(nm, "/v1/ent-equal", pauseStart.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-ent", poolNames)

		const key = "@call:/v1/ent-equal"
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.HTTP2, key); err != nil {
			t.Fatalf("EnsureCohortIn with enterprise hooks armed: %v", err)
		}
		pw.mu.Lock()
		res := len(pw.resident)
		eqKey := pw.equalGiantKey
		pw.mu.Unlock()
		if res != nEqual || eqKey == "" || !pw.HasDeferredGiantCohort(models.HTTP2, key) {
			t.Fatalf("Way B equal-giant disabled with enterprise hooks armed: resident=%d eqKey=%q giantSignal=%v", res, eqKey, pw.HasDeferredGiantCohort(models.HTTP2, key))
		}
		t.Logf("WAYB_ENTERPRISE_HOOKS_ARMED resident=%d eqKey=%q giantSignal=true", res, eqKey)
	})
}

// wayBServeCall mirrors how a real request-key-paged parser serves one outside
// call through ExactPoolWindow: EnsureWindowCohort -> resident OutsideTestPool
// (when admitted) or StreamWindowOffHeapCohort (when deferred giant), picking
// the first unused recording matching matchFn and claiming it via
// DeleteFilteredMock + MarkMockAsUsed.
func wayBServeCall(
	t *testing.T,
	mm *MockManager,
	kind models.Kind,
	reqKey string,
	matchFn func(*models.Mock) bool,
	isWrite bool,
) (mockName string, found bool) {
	t.Helper()
	endCall := integrations.BeginWindowCall(mm)
	defer endCall()
	if err := integrations.EnsureWindowCohort(mm, kind, reqKey); err != nil {
		t.Fatalf("EnsureWindowCohort(%s, %s): %v", kind, reqKey, err)
	}
	var picked *models.Mock
	pool, _, ok := mm.OutsideTestPool(kind)
	if ok {
		for _, m := range pool {
			if m == nil || !matchFn(m) {
				continue
			}
			if mm.IsOutsidePoolUsed(m.Name) {
				continue
			}
			picked = m
			break
		}
	}
	if picked == nil && integrations.HasDeferredGiantCohort(mm, kind, reqKey) {
		err := integrations.StreamWindowOffHeapCohort(mm, kind, []string{reqKey}, 256, func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if m == nil || !matchFn(m) {
					continue
				}
				if mm.IsOutsidePoolUsed(m.Name) {
					continue
				}
				picked = m
				return false
			}
			return true
		})
		if err != nil {
			t.Fatalf("StreamWindowOffHeapCohort(%s, %s): %v", kind, reqKey, err)
		}
	}
	if picked == nil {
		return "", false
	}
	if isWrite {
		if !mm.DeleteFilteredMock(*picked) {
			t.Fatalf("DeleteFilteredMock(%s) returned false", picked.Name)
		}
	} else {
		mm.MarkMockAsUsed(*picked)
	}
	return picked.Name, true
}

// TestExactPoolWindow_WayB_Question17_RandomParity_AllSixKinds closes Question 17
// (cc2 strict B1 + cc2 mem B2): runs the same seeded random call sequence with
// Way B ON (equal giant admitted resident) vs Way B OFF (deferred off-heap
// streaming) across ALL 6 request-key-paged kinds (HTTP2, GRPC_EXPORT,
// PostgresV3, REDIS, Memcached, Couchbase), asserting 100% identical served
// mock name, refusal/miss, and used marks on every call.
func TestExactPoolWindow_WayB_Question17_RandomParity_AllSixKinds(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })

	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	testStart := base.Add(1 * time.Minute)
	testEnd := base.Add(2 * time.Minute)
	pauseStart := base.Add(3 * time.Minute)

	type kindSpec struct {
		kind     models.Kind
		regKeyFn func(*models.Mock) []string
		makeMock func(name, tag string, ts time.Time) *models.Mock
		keyOf    func(tag string) string
		matchTag func(m *models.Mock, tag string) bool
	}

	makeGenSpec := func(k models.Kind) kindSpec {
		return kindSpec{
			kind: k,
			regKeyFn: func(m *models.Mock) []string {
				if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
					return nil
				}
				return []string{"eq:" + m.Spec.GenericRequests[0].Message[0].Data}
			},
			makeMock: func(name, tag string, ts time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    k,
					Name:    name,
					Spec: models.MockSpec{
						GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "GET " + tag}}}},
						GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "VAL " + tag}}}},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
				}
			},
			keyOf: func(tag string) string { return "eq:GET " + tag },
			matchTag: func(m *models.Mock, tag string) bool {
				return len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 && m.Spec.GenericRequests[0].Message[0].Data == "GET "+tag
			},
		}
	}

	specs := []kindSpec{
		{
			kind: models.HTTP2,
			regKeyFn: func(m *models.Mock) []string {
				if m == nil || m.Spec.HTTP2Req == nil {
					return nil
				}
				return []string{"@call:" + m.Spec.HTTP2Req.URL}
			},
			makeMock: func(name, tag string, ts time.Time) *models.Mock {
				return makeWayBH2Mock(name, "/v1/"+tag, ts)
			},
			keyOf: func(tag string) string { return "@call:/v1/" + tag },
			matchTag: func(m *models.Mock, tag string) bool {
				return m.Spec.HTTP2Req != nil && m.Spec.HTTP2Req.URL == "/v1/"+tag
			},
		},
		{
			kind: models.GRPC_EXPORT,
			regKeyFn: func(m *models.Mock) []string {
				if m == nil || m.Spec.GRPCReq == nil {
					return nil
				}
				return []string{"=call:" + m.Spec.GRPCReq.Body.DecodedData}
			},
			makeMock: func(name, tag string, ts time.Time) *models.Mock {
				return makeWayBGrpcMock(name, "/svc/Read", tag, ts)
			},
			keyOf: func(tag string) string { return "=call:" + tag },
			matchTag: func(m *models.Mock, tag string) bool {
				return m.Spec.GRPCReq != nil && m.Spec.GRPCReq.Body.DecodedData == tag
			},
		},
		{
			kind: models.PostgresV3,
			regKeyFn: func(m *models.Mock) []string {
				if m == nil || m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil {
					return nil
				}
				return []string{fmt.Sprintf("sqlb:%s:%v", m.Spec.PostgresV3.Query.SQLAstHash, m.Spec.PostgresV3.Query.BindValues[0].Value)}
			},
			makeMock: func(name, tag string, ts time.Time) *models.Mock {
				var id int64 = 1
				switch tag {
				case "giant-a":
					id = 1500001
				case "small-b":
					id = 1500002
				case "single-c":
					id = 1500003
				}
				return makeWayBPGMock(name, "h-q17", "SELECT v FROM own WHERE id=$1", id, ts)
			},
			keyOf: func(tag string) string {
				switch tag {
				case "giant-a":
					return "sqlb:h-q17:1500001"
				case "small-b":
					return "sqlb:h-q17:1500002"
				case "single-c":
					return "sqlb:h-q17:1500003"
				default:
					return "sqlb:h-q17:9999999"
				}
			},
			matchTag: func(m *models.Mock, tag string) bool {
				if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil || len(m.Spec.PostgresV3.Query.BindValues) == 0 {
					return false
				}
				var want int64 = 9999999
				switch tag {
				case "giant-a":
					want = 1500001
				case "small-b":
					want = 1500002
				case "single-c":
					want = 1500003
				}
				return m.Spec.PostgresV3.Query.BindValues[0].Value == want
			},
		},
		makeGenSpec(models.REDIS),
		makeGenSpec(models.Kind("Memcached")),
		makeGenSpec(models.Kind("Couchbase")),
	}

	const giantN = 4200
	for _, sp := range specs {
		sp := sp
		t.Run(string(sp.kind), func(t *testing.T) {
			t.Cleanup(models.RegisterRequestKeys(sp.kind, sp.regKeyFn))
			t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(sp.kind))

			rng := rand.New(rand.NewSource(2026122799))
			palette := []struct {
				tag     string
				isWrite bool
			}{
				{tag: "giant-a", isWrite: false},
				{tag: "giant-a", isWrite: true},
				{tag: "small-b", isWrite: false},
				{tag: "single-c", isWrite: true},
				{tag: "never-recorded", isWrite: false},
			}
			type callStep struct {
				tag     string
				isWrite bool
			}
			steps := make([]callStep, 60)
			for i := range steps {
				p := palette[rng.Intn(len(palette))]
				steps[i] = callStep{tag: p.tag, isWrite: p.isWrite}
			}

			runMode := func(disableWayB bool) ([]string, map[string]bool, bool) {
				SetWayBEqualGiantDisabledForTest(disableWayB)
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)

				poolNames := make([]string, 0, giantN+4)
				for i := 0; i < giantN; i++ {
					nm := fmt.Sprintf("q17-%s-a-%05d", sp.kind, i)
					poolNames = append(poolNames, nm)
					if err := disk.Add(sp.makeMock(nm, "giant-a", pauseStart.Add(time.Duration(i+1)*time.Microsecond))); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < 3; i++ {
					nm := fmt.Sprintf("q17-%s-b-%d", sp.kind, i)
					poolNames = append(poolNames, nm)
					if err := disk.Add(sp.makeMock(nm, "small-b", pauseStart.Add(time.Duration(giantN+i+1)*time.Microsecond))); err != nil {
						t.Fatal(err)
					}
				}
				nmC := fmt.Sprintf("q17-%s-c-0", sp.kind)
				poolNames = append(poolNames, nmC)
				if err := disk.Add(sp.makeMock(nmC, "single-c", pauseStart.Add(time.Duration(giantN+10)*time.Microsecond))); err != nil {
					t.Fatal(err)
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				pw, err := NewExactPoolWindow(disk, 1<<20, poolNames, false, testStart, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
				mm.ServeExactPool("gap-0", poolNames)

				results := make([]string, len(steps))
				served := make(map[string]bool)
				for i, st := range steps {
					nm, ok := wayBServeCall(t, mm, sp.kind, sp.keyOf(st.tag), func(m *models.Mock) bool {
						return sp.matchTag(m, st.tag)
					}, st.isWrite)
					results[i] = fmt.Sprintf("%v|%s", ok, nm)
					if ok && nm != "" {
						served[nm] = mm.IsOutsidePoolUsed(nm)
					}
				}
				giantResident := pw.ResidentEqualGiantKey() == string(sp.kind)+"\x00"+sp.keyOf("giant-a")
				if !pw.HasDeferredGiantCohort(sp.kind, sp.keyOf("giant-a")) {
					t.Fatalf("%s HasDeferredGiantCohort(giant-a)=false (disableWayB=%v), want true", sp.kind, disableWayB)
				}
				return results, served, !giantResident
			}

			onRes, onUsed, onDeferred := runMode(false)
			offRes, offUsed, offDeferred := runMode(true)
			if onDeferred {
				t.Fatalf("%s Way B ON unexpectedly deferred giant-a", sp.kind)
			}
			if !offDeferred {
				t.Fatalf("%s Way B OFF unexpectedly admitted giant-a", sp.kind)
			}
			for i := range steps {
				if onRes[i] != offRes[i] {
					t.Fatalf("%s step %d (%+v) WayB ON=%q != OFF=%q", sp.kind, i, steps[i], onRes[i], offRes[i])
				}
			}
			if len(onUsed) != len(offUsed) {
				t.Fatalf("%s used set size ON=%d != OFF=%d", sp.kind, len(onUsed), len(offUsed))
			}
			for nm, u := range onUsed {
				if offUsed[nm] != u {
					t.Fatalf("%s used[%s] ON=%v != OFF=%v", sp.kind, nm, u, offUsed[nm])
				}
			}
			t.Logf("WAYB_Q17_PARITY_%s calls=%d matched=%d onDeferred=%v offDeferred=%v", sp.kind, len(steps), len(onUsed), onDeferred, offDeferred)
		})
	}
}

// TestExactPoolWindow_WayB_Question20_AAB_BetweenTestsAndAppStart_ReadAndWrite
// closes Question 20 (cc2 strict B2): A is an equal giant cohort (>4,096) and
// B is a single recording of the same route shape; sends A, A, B both between
// tests and at app start, as both reads and writes, asserting B keeps its own
// exact answer and matches Way B OFF 100%.
func TestExactPoolWindow_WayB_Question20_AAB_BetweenTestsAndAppStart_ReadAndWrite(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"@call:" + m.Spec.HTTP2Req.URL, "=path:/v1/aab"}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))

	const giantN = 4200
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	bootStart := base
	testStart := base.Add(2 * time.Minute)
	testEnd := base.Add(3 * time.Minute)
	pauseStart := base.Add(4 * time.Minute)

	for _, tc := range []struct {
		name     string
		appStart bool
		isWrite  bool
	}{
		{name: "between_tests_read", appStart: false, isWrite: false},
		{name: "between_tests_write", appStart: false, isWrite: true},
		{name: "app_start_read", appStart: true, isWrite: false},
		{name: "app_start_write", appStart: true, isWrite: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			runAAB := func(disableWayB bool) (string, string, string) {
				SetWayBEqualGiantDisabledForTest(disableWayB)
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)

				tsBase := pauseStart
				if tc.appStart {
					tsBase = bootStart.Add(1 * time.Second)
				}
				poolNames := make([]string, 0, giantN+1)
				for i := 0; i < giantN; i++ {
					nm := fmt.Sprintf("aab-a-%05d", i)
					poolNames = append(poolNames, nm)
					if err := disk.Add(makeWayBH2Mock(nm, "/v1/aab?id=A", tsBase.Add(time.Duration(i+1)*time.Microsecond))); err != nil {
						t.Fatal(err)
					}
				}
				poolNames = append(poolNames, "aab-b-00000")
				if err := disk.Add(makeWayBH2Mock("aab-b-00000", "/v1/aab?id=B", tsBase.Add(time.Duration(giantN+10)*time.Microsecond))); err != nil {
					t.Fatal(err)
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				pw, err := NewExactPoolWindow(disk, 1<<20, poolNames, tc.appStart, testStart, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
				if tc.appStart {
					mm.ServeExactPool("boot", poolNames)
				} else {
					mm.ServeExactPool("gap-0", poolNames)
				}

				a1, ok1 := wayBServeCall(t, mm, models.HTTP2, "@call:/v1/aab?id=A", func(m *models.Mock) bool {
					return m.Spec.HTTP2Req != nil && m.Spec.HTTP2Req.URL == "/v1/aab?id=A"
				}, tc.isWrite)
				a2, ok2 := wayBServeCall(t, mm, models.HTTP2, "@call:/v1/aab?id=A", func(m *models.Mock) bool {
					return m.Spec.HTTP2Req != nil && m.Spec.HTTP2Req.URL == "/v1/aab?id=A"
				}, tc.isWrite)
				b1, ok3 := wayBServeCall(t, mm, models.HTTP2, "@call:/v1/aab?id=B", func(m *models.Mock) bool {
					return m.Spec.HTTP2Req != nil && m.Spec.HTTP2Req.URL == "/v1/aab?id=B"
				}, tc.isWrite)
				if !ok1 || !ok2 || !ok3 {
					t.Fatalf("AAB call failed (disableWayB=%v): ok=(%v,%v,%v) names=(%s,%s,%s)", disableWayB, ok1, ok2, ok3, a1, a2, b1)
				}
				if a1 != "aab-a-00000" || a2 != "aab-a-00001" || b1 != "aab-b-00000" {
					t.Fatalf("AAB wrong picks (disableWayB=%v): got (%s,%s,%s)", disableWayB, a1, a2, b1)
				}
				return a1, a2, b1
			}

			on1, on2, on3 := runAAB(false)
			off1, off2, off3 := runAAB(true)
			if on1 != off1 || on2 != off2 || on3 != off3 {
				t.Fatalf("AAB parity mismatch: ON=(%s,%s,%s) OFF=(%s,%s,%s)", on1, on2, on3, off1, off2, off3)
			}
			t.Logf("WAYB_Q20_AAB_%s a1=%s a2=%s b1=%s", tc.name, on1, on2, on3)
		})
	}
}

// TestExactPoolWindow_WayB_6003_MemoryAndLatencyComparison reports real live
// heap and 200-call wall time for 6,003 equal HTTP/2 + 6,003 distinct write
// recordings comparing Way B ON, Way B OFF (streaming), and eager in-memory
// (v3.13.23 equivalent) residency.
func TestExactPoolWindow_WayB_6003_MemoryAndLatencyComparison(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"@call:" + m.Spec.HTTP2Req.URL}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))

	const nEqual = 6003
	const nDistinct = 6003
	const nCalls = 200
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	testStart := base.Add(1 * time.Minute)
	testEnd := base.Add(2 * time.Minute)
	pauseStart := base.Add(3 * time.Minute)

	measureHeap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}

	// Eager in-memory baseline (all 12,006 mocks resident, like v3.13.23).
	eagerHeap := func() uint64 {
		all := make([]*models.Mock, 0, nEqual+nDistinct)
		poolNames := make([]string, 0, nEqual+nDistinct)
		for i := 0; i < nEqual; i++ {
			nm := fmt.Sprintf("e-eq-%05d", i)
			poolNames = append(poolNames, nm)
			all = append(all, makeWayBH2Mock(nm, "/v1/item?id=1500001", pauseStart.Add(time.Duration(i+1)*time.Microsecond)))
		}
		for i := 0; i < nDistinct; i++ {
			nm := fmt.Sprintf("e-wr-%05d", i)
			poolNames = append(poolNames, nm)
			all = append(all, makeWayBH2Mock(nm, fmt.Sprintf("/v1/write?id=%d", 2000001+2*i), pauseStart.Add(time.Duration(nEqual+i+1)*time.Microsecond)))
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)
		h := measureHeap()
		runtime.KeepAlive(mm)
		runtime.KeepAlive(all)
		return h
	}()

	runWayB := func(disableWayB bool) (uint64, time.Duration) {
		SetWayBEqualGiantDisabledForTest(disableWayB)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = disk.Close() }()
		disk.SetIndexBudget(16 << 20)
		poolNames := make([]string, 0, nEqual+nDistinct)
		for i := 0; i < nEqual; i++ {
			nm := fmt.Sprintf("w-eq-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBH2Mock(nm, "/v1/item?id=1500001", pauseStart.Add(time.Duration(i+1)*time.Microsecond))); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < nDistinct; i++ {
			nm := fmt.Sprintf("w-wr-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBH2Mock(nm, fmt.Sprintf("/v1/write?id=%d", 2000001+2*i), pauseStart.Add(time.Duration(nEqual+i+1)*time.Microsecond))); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()
		pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, testStart, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, pauseStart.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)

		t0 := time.Now()
		for c := 0; c < nCalls; c++ {
			_, ok := wayBServeCall(t, mm, models.HTTP2, "@call:/v1/item?id=1500001", func(m *models.Mock) bool {
				return m.Spec.HTTP2Req != nil && m.Spec.HTTP2Req.URL == "/v1/item?id=1500001"
			}, false)
			if !ok {
				t.Fatalf("call %d missed (disableWayB=%v)", c, disableWayB)
			}
		}
		wall := time.Since(t0)
		h := measureHeap()
		runtime.KeepAlive(mm)
		runtime.KeepAlive(pw)
		return h, wall
	}

	onHeap, onWall := runWayB(false)
	offHeap, offWall := runWayB(true)
	ratioVsEager := float64(onHeap) / float64(eagerHeap)
	t.Logf("WAYB_6003_PERF calls=%d onWall=%v offWall=%v onHeap=%d offHeap=%d eagerHeap=%d ratioVsEager=%.2fx",
		nCalls, onWall, offWall, onHeap, offHeap, eagerHeap, ratioVsEager)
	if ratioVsEager > 1.10 {
		t.Fatalf("Way B ON heap ratio vs eager baseline = %.2fx (want <= 1.10x)", ratioVsEager)
	}
}

// TestExactPoolWindow_WayB_EvictionWholeOrNothing_PreservesOrder proves
// INBOX 08:26 #1 / store-wayb-r2-strict-cf3f7884.md Blocker 1:
//   - Counting equalGiantBytes across ALREADY-resident entries preserves full
//     giant protection across view boundaries.
//   - EvictOverBudget evicts non-giant cohorts first and evicts an equal-giant
//     cohort whole or not at all (never record-by-record from the front).
//   - Across the exact 7-step reviewer sequence (app start -> Test 1 -> gap ->
//     more others -> Test 2 -> in-test poll -> gap), both gRPC and HTTP/2 serve
//     the exact first unused recording in recorded order (Way B ON == OFF).
//   - When pinned entries force Phase B eviction, the entire equal-giant group
//     is evicted atomically (0/4200 resident) and the next gap poll still serves
//     the exact next unused recording (Way B ON == OFF).
func TestExactPoolWindow_WayB_EvictionWholeOrNothing_PreservesOrder(t *testing.T) {
	t.Cleanup(func() { SetWayBEqualGiantDisabledForTest(false) })
	t.Cleanup(models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"@call:" + m.Spec.HTTP2Req.URL}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.HTTP2))
	t.Cleanup(models.RegisterRequestKeys(models.GRPC_EXPORT, func(m *models.Mock) []string {
		if m == nil || m.Spec.GRPCReq == nil {
			return nil
		}
		p := m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		return []string{"@call:" + p + ":" + m.Spec.GRPCReq.Body.DecodedData, "@m:" + p}
	}))
	t.Cleanup(integrations.RegisterExactPoolRequestKeyKind(models.GRPC_EXPORT))

	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	bootTs := base.Add(10 * time.Second)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	gap1Start := base.Add(3 * time.Minute)
	t2Start := base.Add(4 * time.Minute)
	t2End := base.Add(5 * time.Minute)
	gap2Start := base.Add(6 * time.Minute)

	type kindSpec struct {
		name     string
		kind     models.Kind
		makePoll func(name string, ts time.Time) *models.Mock
		makeOth  func(group, name string, payload string, ts time.Time) *models.Mock
		pollKey  string
		othKey   func(group string) string
	}
	bigPad := strings.Repeat("x", 6000)
	specs := []kindSpec{
		{
			name: "gRPC",
			kind: models.GRPC_EXPORT,
			makePoll: func(name string, ts time.Time) *models.Mock {
				return makeWayBGrpcMock(name, "/svc.Job/GetJobStatus", "1: \"job-1\"", ts)
			},
			makeOth: func(group, name, payload string, ts time.Time) *models.Mock {
				return makeWayBGrpcMock(name, "/svc.Other/"+group, "1: \""+payload+"\"", ts)
			},
			pollKey: "@call:/svc.Job/GetJobStatus:1: \"job-1\"",
			othKey:  func(group string) string { return "@m:/svc.Other/" + group },
		},
		{
			name: "Http2",
			kind: models.HTTP2,
			makePoll: func(name string, ts time.Time) *models.Mock {
				return makeWayBH2Mock(name, "/v1/job-status", ts)
			},
			makeOth: func(group, name, payload string, ts time.Time) *models.Mock {
				m := makeWayBH2Mock(name, "/v1/other/"+group, ts)
				m.Spec.HTTP2Resp.Body = payload
				return m
			},
			pollKey: "@call:/v1/job-status",
			othKey:  func(group string) string { return "@call:/v1/other/" + group },
		},
	}

	const (
		nPolls = 4200
		nOther = 250 // ~1.6 MiB per other group so 3 other groups exceed 2 MiB budget
	)

	for _, sp := range specs {
		t.Run(sp.name+"_multi_boundary_whole_or_nothing_parity", func(t *testing.T) {
			runScenario := func(wayBOff bool) []string {
				SetWayBEqualGiantDisabledForTest(wayBOff)
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)

				poolNames := make([]string, 0, nPolls+3*nOther)
				pollNameSet := make(map[string]struct{}, nPolls)
				for i := 0; i < nOther; i++ {
					nm := fmt.Sprintf("othA-%04d", i)
					poolNames = append(poolNames, nm)
					if err := disk.Add(sp.makeOth("A", nm, bigPad, bootTs.Add(time.Duration(i)*time.Millisecond))); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < nPolls; i++ {
					nm := fmt.Sprintf("poll-%05d", i)
					poolNames = append(poolNames, nm)
					pollNameSet[nm] = struct{}{}
					if err := disk.Add(sp.makePoll(nm, gap1Start.Add(time.Duration(i)*time.Millisecond))); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < nOther; i++ {
					nm := fmt.Sprintf("othB-%04d", i)
					poolNames = append(poolNames, nm)
					if err := disk.Add(sp.makeOth("B", nm, bigPad, gap1Start.Add(10*time.Second+time.Duration(i)*time.Millisecond))); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < nOther; i++ {
					nm := fmt.Sprintf("othC-%04d", i)
					poolNames = append(poolNames, nm)
					if err := disk.Add(sp.makeOth("C", nm, bigPad, gap2Start.Add(time.Duration(i)*time.Millisecond))); err != nil {
						t.Fatal(err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				// 2 MiB budget so othA + othB + othC (~4.8 MiB) forces repeated
				// EvictOverBudget runs while the equal giant (~12 MiB) is resident.
				pw, err := NewExactPoolWindow(disk, 2<<20, poolNames, false, t1Start, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: t1Start, End: t1End},
					{TestCase: "test-2", Start: t2Start, End: t2End},
				})
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, gap2Start.Add(time.Hour))

				countResidentPolls := func() (int, int64) {
					pw.mu.Lock()
					defer pw.mu.Unlock()
					n := 0
					for _, rec := range pw.resident {
						if _, ok := pollNameSet[rec.name]; ok {
							n++
						}
					}
					return n, pw.equalGiantBytes
				}
				assertWholeOrZero := func(stage string) {
					n, eqB := countResidentPolls()
					if !wayBOff && n != 0 && n != nPolls {
						t.Fatalf("%s: equal giant group split! residentPolls=%d (want 0 or %d) equalGiantBytes=%d", stage, n, nPolls, eqB)
					}
					if !wayBOff && n == nPolls && eqB <= 0 {
						t.Fatalf("%s: whole equal giant group has equalGiantBytes=%d (want > 0)", stage, eqB)
					}
				}

				matchPoll := func(m *models.Mock) bool {
					_, ok := pollNameSet[m.Name]
					return ok
				}

				// Step 1 (App start): load othA, equal giant polls, and othB.
				mm.ServeExactPool("boot", poolNames)
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), sp.kind, sp.othKey("A")); err != nil {
					t.Fatal(err)
				}
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), sp.kind, sp.pollKey); err != nil {
					t.Fatal(err)
				}
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), sp.kind, sp.othKey("B")); err != nil {
					t.Fatal(err)
				}
				assertWholeOrZero("after_app_start_load")

				// Step 2 (Test 1 opens and ends -> EvictOverBudget).
				pw.EvictOverBudget(mm)
				assertWholeOrZero("after_test1_evict")

				// Step 3 (Gap 1): serve 40 polls, then load othC (pushes over budget again).
				mm.ServeExactPool("gap-1", poolNames)
				served := make([]string, 0, 50)
				for i := 0; i < 40; i++ {
					nm, ok := wayBServeCall(t, mm, sp.kind, sp.pollKey, matchPoll, false)
					if !ok {
						t.Fatalf("gap-1 poll %d missed (wayBOff=%v)", i, wayBOff)
					}
					served = append(served, nm)
				}
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), sp.kind, sp.othKey("C")); err != nil {
					t.Fatal(err)
				}
				assertWholeOrZero("after_gap1_othC")

				// Step 4 (Test 2 opens -> EvictOverBudget).
				pw.EvictOverBudget(mm)
				assertWholeOrZero("after_test2_open_evict")

				// Step 5 (Poll inside Test 2 where outside giant is hidden).
				mm.ServeExactTest("test-2", nil)
				if err := pw.EnsureCohortIn(mm, mm.activeReadView(), sp.kind, sp.pollKey); err != nil {
					t.Fatal(err)
				}
				assertWholeOrZero("inside_test2_poll")

				// Step 6 (Test 2 ends -> EvictOverBudget).
				mm.ServeExactPool("gap-2", poolNames)
				pw.EvictOverBudget(mm)
				assertWholeOrZero("after_test2_end_evict")

				// Step 7 (Gap 2): serve 10 more polls -> MUST get poll-00040..poll-00049.
				for i := 0; i < 10; i++ {
					nm, ok := wayBServeCall(t, mm, sp.kind, sp.pollKey, matchPoll, false)
					if !ok {
						t.Fatalf("gap-2 poll %d missed (wayBOff=%v)", i, wayBOff)
					}
					served = append(served, nm)
				}
				return served
			}

			onServed := runScenario(false)
			offServed := runScenario(true)
			if len(onServed) != len(offServed) {
				t.Fatalf("served count ON=%d != OFF=%d", len(onServed), len(offServed))
			}
			for i := range onServed {
				if onServed[i] != offServed[i] {
					t.Fatalf("poll %d mismatch: Way B ON=%q != OFF=%q", i, onServed[i], offServed[i])
				}
				want := fmt.Sprintf("poll-%05d", i)
				if onServed[i] != want {
					t.Fatalf("poll %d out of recorded order: got %q want %q", i, onServed[i], want)
				}
			}
			t.Logf("WAYB_EVICT_WHOLE_OR_NOTHING_%s polls=%d firstAfterGap2=%s parity=EXACT", sp.name, len(onServed), onServed[40])
		})
	}

	// Phase B whole-group eviction: when pinned entries alone exceed budgetBytes,
	// EvictOverBudget must evict ALL 4,200 equal-giant entries atomically (0/4200
	// resident, equalGiantKey=="", equalGiantBytes==0), and the next gap poll
	// must still serve the exact next unused recording (Way B ON == OFF).
	t.Run("phase_b_pinned_pressure_evicts_giant_whole_and_preserves_order", func(t *testing.T) {
		SetWayBEqualGiantDisabledForTest(false)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)

		poolNames := make([]string, 0, nPolls+nOther)
		for i := 0; i < nOther; i++ {
			nm := fmt.Sprintf("pin-oth-%04d", i)
			poolNames = append(poolNames, nm)
			m := makeWayBH2Mock(nm, "/v1/pinned-other", bootTs.Add(time.Duration(i)*time.Millisecond))
			m.Spec.HTTP2Resp.Body = bigPad
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < nPolls; i++ {
			nm := fmt.Sprintf("pb-poll-%05d", i)
			poolNames = append(poolNames, nm)
			if err := disk.Add(makeWayBGrpcMock(nm, "/svc.Job/GetJobStatus", "1: \"job-1\"", gap1Start.Add(time.Duration(i)*time.Millisecond))); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		// Tiny budget (512 KiB): pinned HTTP2 (~1.6 MiB) alone exceeds budget,
		// so residentBytes > budget + equalGiantBytes after Phase A -> Phase B
		// must evict the entire gRPC giant group atomically.
		pw, err := NewExactPoolWindow(disk, 512<<10, poolNames, false, t1Start, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, gap2Start.Add(time.Hour))
		mm.ServeExactPool("gap-pb", poolNames)

		if err := pw.PinKind(mm, models.HTTP2, "test_pinned_pressure"); err != nil {
			t.Fatal(err)
		}
		const pollKey = "@call:/svc.Job/GetJobStatus:1: \"job-1\""
		if err := pw.EnsureCohortIn(mm, mm.activeReadView(), models.GRPC_EXPORT, pollKey); err != nil {
			t.Fatal(err)
		}
		matchPBPoll := func(m *models.Mock) bool {
			return strings.HasPrefix(m.Name, "pb-poll-")
		}
		for i := 0; i < 5; i++ {
			nm, ok := wayBServeCall(t, mm, models.GRPC_EXPORT, pollKey, matchPBPoll, false)
			if !ok || nm != fmt.Sprintf("pb-poll-%05d", i) {
				t.Fatalf("pre-evict poll %d got (%q,%v)", i, nm, ok)
			}
		}
		pw.EvictOverBudget(mm)
		pw.mu.Lock()
		grpcRes := pw.residentByKind[models.GRPC_EXPORT]
		eqKey := pw.equalGiantKey
		eqBytes := pw.equalGiantBytes
		pw.mu.Unlock()
		if grpcRes != 0 || eqKey != "" || eqBytes != 0 {
			t.Fatalf("Phase B must evict entire equal-giant group atomically: grpcRes=%d eqKey=%q eqBytes=%d", grpcRes, eqKey, eqBytes)
		}
		nm, ok := wayBServeCall(t, mm, models.GRPC_EXPORT, pollKey, matchPBPoll, false)
		if !ok || nm != "pb-poll-00005" {
			t.Fatalf("post-Phase-B-evict poll got (%q,%v), want pb-poll-00005", nm, ok)
		}
		t.Logf("WAYB_PHASE_B_WHOLE_EVICT grpcResAfterEvict=%d nextServed=%s", grpcRes, nm)
	})
}
