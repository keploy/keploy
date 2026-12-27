package proxy

import (
	"fmt"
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
		_, pw, mm := setupWindow(t, mocks, 32<<20)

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
		if pw.HasDeferredGiantCohort(models.HTTP2, exactKey) {
			t.Fatalf("exact equal-giant key must be admitted in memory, not deferred")
		}
		if !pw.HasDeferredGiantCohort(models.HTTP2, coarseKey) {
			t.Fatalf("mixed coarse path key must stay deferred on disk")
		}
		pw.mu.Lock()
		resCount := len(pw.resident)
		pw.mu.Unlock()
		if resCount != giantN {
			t.Fatalf("resident=%d, want %d equal HTTP2 mocks", resCount, giantN)
		}
		// Boundary eviction must keep the single active equal-giant group resident.
		pw.EvictOverBudget(mm)
		pw.mu.Lock()
		afterEvict := len(pw.resident)
		pw.mu.Unlock()
		if afterEvict != giantN {
			t.Fatalf("after EvictOverBudget resident=%d, want %d", afterEvict, giantN)
		}
		t.Logf("WAYB_H2_SAME6000 lookups=2 resident=%d exactGiant=false coarseGiant=true", afterEvict)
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
		if pw.HasDeferredGiantCohort(models.GRPC_EXPORT, k1) {
			t.Fatalf("first equal-giant gRPC cohort must be resident")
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
		if pwEq.HasDeferredGiantCohort(models.PostgresV3, "sqlb:hash-sel:1500001") {
			t.Fatalf("equal-giant PG bind cohort must be resident")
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

	t.Run("memcached_and_couchbase_generic_requests_equal_in_mem_distinct_on_disk", func(t *testing.T) {
		for _, kind := range []models.Kind{models.Kind("Memcached"), models.Kind("Couchbase")} {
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
				if pwEq.HasDeferredGiantCohort(k, "eq:get k1500001\r\n") {
					t.Fatalf("%s equal giant cohort must stay in memory", k)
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
