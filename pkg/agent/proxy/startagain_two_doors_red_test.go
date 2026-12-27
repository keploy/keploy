package proxy

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAppStartRedRow_StreamBackgroundRecordingsForKeysIn_BlocksTest1AndLaterPause
// verifies that StreamBackgroundRecordingsForKeysIn
// (pkg/agent/proxy/mockmanager.go:8258) does not offer Test 1's or Pause 1+'s
// timed per-test recordings while no test has opened yet (atAppStart), for
// HTTP/2 and gRPC (both single-caller and two concurrent callers at the same
// moment under -race), while keeping Pause 0 visible at app start and revealing
// Pause 1 once Test 1 ends.
func TestAppStartRedRow_StreamBackgroundRecordingsForKeysIn_BlocksTest1AndLaterPause(t *testing.T) {
	kinds := []struct {
		name string
		kind models.Kind
	}{
		{name: "http2", kind: models.HTTP2},
		{name: "grpc", kind: models.GRPC_EXPORT},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			const sharedKey = "start-door-shared-key"
			unregKeys := models.RegisterRequestKeys(tc.kind, func(m *models.Mock) []string {
				if m == nil || m.Kind != tc.kind {
					return nil
				}
				return []string{sharedKey}
			})
			t.Cleanup(unregKeys)
			unregPaged := integrations.RegisterExactPoolRequestKeyKind(tc.kind)
			t.Cleanup(unregPaged)

			cutoff := exactT0.Add(time.Second)
			p0Rec := startAgainMock("p0-bg-"+tc.name, tc.kind, 100*time.Millisecond, models.LifetimePerTest, nil)
			t1Rec := startAgainMock("t1-bg-"+tc.name, tc.kind, 1100*time.Millisecond, models.LifetimePerTest, nil)
			p1Rec := startAgainMock("p1-bg-"+tc.name, tc.kind, 1700*time.Millisecond, models.LifetimePerTest, nil)

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, mk := range []*models.Mock{p0Rec, t1Rec, p1Rec} {
				if err := disk.Add(mk); err != nil {
					t.Fatalf("disk.Add(%s): %v", mk.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			poolNames := []string{p0Rec.Name, t1Rec.Name, p1Rec.Name}
			pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, true, cutoff, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetExactPoolWindow(pw)
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
				{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
			})
			mm.SetExplicitWorkerStartupMocks(poolNames)
			mm.SeedBackgroundRecordings([]models.BackgroundRecording{
				{Mock: p0Rec, Startup: true},
				{Mock: t1Rec},
				{Mock: p1Rec},
			})
			mm.SetMocksWithWindow([]*models.Mock{p0Rec, t1Rec, p1Rec}, nil, models.BaseTime, exactT0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			collect := func(db integrations.MockMemDb, call integrations.CallRound) []*models.Mock {
				var got []*models.Mock
				integrations.StreamBackgroundRecordingsForKeysAt(context.Background(), db, call, tc.kind, []string{sharedKey}, 16, func(chunk []models.BackgroundRecording) bool {
					for _, rec := range chunk {
						if rec.Mock != nil {
							got = append(got, rec.Mock)
						}
					}
					return true
				})
				return got
			}

			// 1. Single caller at app start (direct MockManager + heldScope):
			//    Pause 0 stays visible; Test 1 and Pause 1 MUST NOT be offered.
			call := mm.MarkCallRound()
			got := collect(mm, call)
			assertContainsMock(t, "StreamBackgroundRecordingsForKeysIn(atAppStart)", got, p0Rec.Name)
			assertExcludesMock(t, "StreamBackgroundRecordingsForKeysIn(atAppStart)", got, t1Rec.Name)
			assertExcludesMock(t, "StreamBackgroundRecordingsForKeysIn(atAppStart)", got, p1Rec.Name)

			held, _ := mm.HoldToRound(call)
			gotHeld := collect(held, call)
			assertContainsMock(t, "heldScope.StreamBackgroundRecordingsForKeysIn(atAppStart)", gotHeld, p0Rec.Name)
			assertExcludesMock(t, "heldScope.StreamBackgroundRecordingsForKeysIn(atAppStart)", gotHeld, t1Rec.Name)
			assertExcludesMock(t, "heldScope.StreamBackgroundRecordingsForKeysIn(atAppStart)", gotHeld, p1Rec.Name)

			// 2. Two callers at the exact same moment (-race) at app start:
			//    neither may observe Test 1's or Pause 1's recording.
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			results := make([][]*models.Mock, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startCh
					results[idx] = collect(mm, mm.MarkCallRound())
				}(i)
			}
			close(startCh)
			wg.Wait()
			for i, res := range results {
				assertContainsMock(t, "concurrent StreamBackgroundRecordingsForKeysIn", res, p0Rec.Name)
				assertExcludesMock(t, "concurrent StreamBackgroundRecordingsForKeysIn", res, t1Rec.Name)
				assertExcludesMock(t, "concurrent StreamBackgroundRecordingsForKeysIn", res, p1Rec.Name)
				_ = i
			}

			// 3. After Test 1 runs and closes (Pause 1, atAppStart == false),
			//    Pause 1's background recording becomes visible cleanly.
			mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
			mm.ReleaseExactTest("test-1", time.Now())
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			gotPause1 := collect(mm, mm.MarkCallRound())
			assertContainsMock(t, "StreamBackgroundRecordingsForKeysIn(Pause 1)", gotPause1, p1Rec.Name)
		})
	}
}

// TestAppStartRedRow_RangeRecordedSet_BlocksLaterPauseAndTest1 verifies that
// rangeRecordedSet (pkg/agent/proxy/recorded_set.go)
// does not offer later-pause or Test 1 timed per-test recordings at app start
// across HTTP/1.1, Redis, ZooKeeper, Aerospike, HTTP/2, gRPC, and MongoDB
// (both single caller and two concurrent callers at the same moment under -race),
// while keeping Pause 0 visible at app start and revealing Pause 1 after Test 1.
func TestAppStartRedRow_RangeRecordedSet_BlocksLaterPauseAndTest1(t *testing.T) {
	const kindZooKeeper models.Kind = "ZooKeeper"
	kinds := []struct {
		name string
		kind models.Kind
	}{
		{name: "http1", kind: models.HTTP},
		{name: "redis", kind: models.REDIS},
		{name: "zookeeper", kind: kindZooKeeper},
		{name: "aerospike", kind: models.Aerospike},
		{name: "http2", kind: models.HTTP2},
		{name: "grpc", kind: models.GRPC_EXPORT},
		{name: "mongo", kind: models.Mongo},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			cutoff := exactT0.Add(time.Second)
			p0Rec := startAgainMock("p0-rs-"+tc.name, tc.kind, 100*time.Millisecond, models.LifetimePerTest, nil)
			t1Rec := startAgainMock("t1-rs-"+tc.name, tc.kind, 1100*time.Millisecond, models.LifetimePerTest, nil)
			p1Rec := startAgainMock("p1-rs-"+tc.name, tc.kind, 1700*time.Millisecond, models.LifetimePerTest, nil)
			// Disk-only later-pause recording not resident in the filtered tree.
			p1DiskRec := startAgainMock("p1-disk-rs-"+tc.name, tc.kind, 1750*time.Millisecond, models.LifetimePerTest, nil)

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			for _, mk := range []*models.Mock{p0Rec, t1Rec, p1Rec, p1DiskRec} {
				if err := disk.Add(mk); err != nil {
					t.Fatalf("disk.Add(%s): %v", mk.Name, err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
				{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
			})
			mm.SetMocksWithWindow([]*models.Mock{p0Rec, t1Rec, p1Rec}, nil, models.BaseTime, exactT0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{p0Rec.Name, p1Rec.Name, p1DiskRec.Name})

			collectRange := func(reqOnly bool, wantWhole bool) []*models.Mock {
				var got []*models.Mock
				var whole bool
				var rerr error
				visit := func(name string, load func() (*models.Mock, error)) bool {
					mk, lerr := load()
					if lerr != nil {
						t.Errorf("RangeRecordedSet(%s) load(%s): %v", tc.kind, name, lerr)
						return false
					}
					if mk != nil {
						got = append(got, mk)
					}
					return true
				}
				if reqOnly {
					whole, rerr = mm.RangeRecordedSetRequestsOnly(mm, tc.kind, visit)
				} else {
					whole, rerr = mm.RangeRecordedSet(tc.kind, visit)
				}
				if rerr != nil || whole != wantWhole {
					t.Fatalf("RangeRecordedSet(%s, reqOnly=%v): whole=%v wantWhole=%v err=%v", tc.kind, reqOnly, whole, wantWhole, rerr)
				}
				return got
			}

			// 1. Single caller at app start (both full and requestsOnly):
			//    Pause 0 stays visible; Test 1, resident Pause 1, and disk-only Pause 1 MUST NOT be offered,
			//    and whole MUST be false because later recordings were hidden.
			for _, reqOnly := range []bool{false, true} {
				got := collectRange(reqOnly, false)
				assertContainsMock(t, "RangeRecordedSet(atAppStart)", got, p0Rec.Name)
				assertExcludesMock(t, "RangeRecordedSet(atAppStart)", got, t1Rec.Name)
				assertExcludesMock(t, "RangeRecordedSet(atAppStart)", got, p1Rec.Name)
				assertExcludesMock(t, "RangeRecordedSet(atAppStart)", got, p1DiskRec.Name)
			}

			// 2. Two callers at the exact same moment (-race) at app start:
			//    neither may observe Test 1 or Pause 1 recordings.
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			results := make([][]*models.Mock, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startCh
					results[idx] = collectRange(idx == 1, false)
				}(i)
			}
			close(startCh)
			wg.Wait()
			for _, res := range results {
				assertContainsMock(t, "concurrent RangeRecordedSet", res, p0Rec.Name)
				assertExcludesMock(t, "concurrent RangeRecordedSet", res, t1Rec.Name)
				assertExcludesMock(t, "concurrent RangeRecordedSet", res, p1Rec.Name)
				assertExcludesMock(t, "concurrent RangeRecordedSet", res, p1DiskRec.Name)
			}

			// 3. After Test 1 runs and closes (Pause 1, atAppStart == false),
			//    Pause 1 recordings (resident and disk-only) are visible cleanly and whole=true.
			mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
			mm.ReleaseExactTest("test-1", time.Now())
			mm.ServeExactPool(models.PoolKeyNone, []string{p0Rec.Name, p1Rec.Name, p1DiskRec.Name})

			gotPause1 := collectRange(false, true)
			assertContainsMock(t, "RangeRecordedSet(Pause 1)", gotPause1, p1Rec.Name)
			assertContainsMock(t, "RangeRecordedSet(Pause 1)", gotPause1, p1DiskRec.Name)
		})
	}
}

// TestAppStartRedRow_TwoConcurrentCallersEqualStartReads verifies the
// concurrent two-caller start-read race: when Pause 0 holds two
// equal read recordings r1 and r2 with distinct answers and two callers arrive
// at the exact same moment (both reading the pool before either claims), one
// caller must win r1 while the loser's claim of r1 is refused so it re-reads
// and claims r2 (yielding {r1, r2}, never {r1, r1} with r2 left unused). Only a
// third later call, after no unused Pause 0 recording remains, repeats the
// start's own last answer -- never leaking Pause 1.
func TestAppStartRedRow_TwoConcurrentCallersEqualStartReads(t *testing.T) {
	cases := []struct {
		name  string
		kind  models.Kind
		makeM func(name string, off time.Duration) *models.Mock
	}{
		{
			name: "http1",
			kind: models.HTTP,
			makeM: func(name string, off time.Duration) *models.Mock {
				mk := startAgainMock(name, models.HTTP, off, models.LifetimePerTest, map[string]string{
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				})
				mk.Spec.HTTPReq = &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://cfg.internal/boot",
					Header: map[string]string{"Host": "cfg.internal"},
				}
				return mk
			},
		},
		{
			name: "mongo",
			kind: models.Mongo,
			makeM: func(name string, off time.Duration) *models.Mock {
				mk := startAgainMock(name, models.Mongo, off, models.LifetimePerTest, map[string]string{
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				})
				mk.Spec.MongoRequests = []models.MongoRequest{{
					Message: &models.MongoOpMessage{
						Sections: []string{`{"find":"cfg","filter":{"k":"boot"},"$db":"app"}`},
					},
				}}
				return mk
			},
		},
		{
			name: "mysql",
			kind: models.MySQL,
			makeM: func(name string, off time.Duration) *models.Mock {
				return startAgainMySQLQueryMock(name, "SELECT val FROM cfg WHERE k = 'boot'", off)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r1 := tc.makeM("p0-r1-"+tc.name, 100*time.Millisecond)
			r2 := tc.makeM("p0-r2-"+tc.name, 150*time.Millisecond)
			p1 := tc.makeM("p1-r3-"+tc.name, 1700*time.Millisecond)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(exactT0.Add(time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: exactT0.Add(time.Second), End: exactT0.Add(1500 * time.Millisecond)},
			})
			mm.SetMocksWithWindow([]*models.Mock{r1, r2, p1}, nil, models.BaseTime, exactT0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{r1.Name, r2.Name, p1.Name})

			// Hold both callers at a read barrier so both see r1 first before either claims,
			// then release them together to claim at the exact same moment.
			readDone := make(chan struct{}, 2)
			claimGo := make(chan struct{})
			claimed := make([]string, 2)
			var wg sync.WaitGroup
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					pool, _, ok := integrations.OutsideTestPool(mm, tc.kind)
					if !ok || len(pool) == 0 {
						t.Errorf("caller %d: empty OutsideTestPool", idx)
						readDone <- struct{}{}
						return
					}
					firstPick := pool[0]
					readDone <- struct{}{}
					<-claimGo
					if mm.DeleteFilteredMock(*firstPick) {
						claimed[idx] = firstPick.Name
						return
					}
					// Lost the race on firstPick: re-read the pool and take the next unused recording.
					pool2, _, ok2 := integrations.OutsideTestPool(mm, tc.kind)
					if !ok2 || len(pool2) == 0 {
						t.Errorf("caller %d: empty pool on retry", idx)
						return
					}
					for _, cand := range pool2 {
						if cand == nil || cand.Name == firstPick.Name {
							continue
						}
						if mm.DeleteFilteredMock(*cand) {
							claimed[idx] = cand.Name
							return
						}
					}
				}(i)
			}
			<-readDone
			<-readDone
			close(claimGo)
			wg.Wait()

			gotSet := map[string]bool{claimed[0]: true, claimed[1]: true}
			if !gotSet[r1.Name] || !gotSet[r2.Name] {
				t.Fatalf("two concurrent callers at app start got (%q, %q); want distinct {%q, %q} (loser must be refused on r1 and take r2)",
					claimed[0], claimed[1], r1.Name, r2.Name)
			}

			// Third later call after both r1 and r2 are used: repeats start's own answer, never p1.
			pool3, _, ok3 := integrations.OutsideTestPool(mm, tc.kind)
			if !ok3 || len(pool3) == 0 {
				t.Fatal("3rd later call: OutsideTestPool empty")
			}
			assertExcludesMock(t, "3rd later call OutsideTestPool", pool3, p1.Name)
			if !mm.DeleteFilteredMock(*pool3[len(pool3)-1]) {
				t.Fatalf("3rd later call failed to repeat start's own last answer %q", pool3[len(pool3)-1].Name)
			}
		})
	}
}
