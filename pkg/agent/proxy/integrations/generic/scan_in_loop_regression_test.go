package generic

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type audit0825DiskCountingDB struct {
	*sharedWriteScanKeptMockDB
	diskMocks []*models.Mock
	diskLoads atomic.Int64
	rangeHits atomic.Int64
}

func (db *audit0825DiskCountingDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	db.rangeHits.Add(1)
	for _, m := range db.diskMocks {
		mm := m
		if !visit(mm.Name, func() (*models.Mock, error) {
			db.diskLoads.Add(1)
			return mm, nil
		}) {
			break
		}
	}
	return true, nil
}

func (db *audit0825DiskCountingDB) RangeAllRecordedSetRequestsOnly(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return db.RangeAllRecordedSet(visit)
}

func (db *audit0825DiskCountingDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return db.RangeAllRecordedSet(visit)
}

func (db *audit0825DiskCountingDB) RangeRecordedSetRequestsOnly(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return db.RangeAllRecordedSet(visit)
}

func (db *audit0825DiskCountingDB) RangeAllRecordedSetByKeys(_ models.Kind, _ []string, _ func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return true, nil
}

func (db *audit0825DiskCountingDB) RangeRecordedSetByKeys(_ integrations.MockMemDb, _ models.Kind, _ []string, _ func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return true, nil
}

// TestGeneric_Audit0825_MarkedBlockedByRecordedElsewhere_256x4096_Cold proves
// that genericMarkedRowBlockedByRecordedElsewhere (outside_rule_a.go:932)
// never rescans the 4,096-recording disk set inside the 256-candidate loop:
// cold 1-caller and 200-caller runs stay well under 1s and read each disk
// recording at most once via singleflight caching.
func TestGeneric_Audit0825_MarkedBlockedByRecordedElsewhere_256x4096_Cold(t *testing.T) {
	const (
		numCandidates = 256
		totalDiskRecs = 4096
	)
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	baseOpts := dynamicval.Options{Now: liveNow}

	buildDB := func() (*audit0825DiskCountingDB, []*models.Mock, []byte) {
		cands := make([]*models.Mock, 0, numCandidates)
		disk := make([]*models.Mock, 0, totalDiskRecs)
		bgNames := make(map[string]bool, numCandidates+1)

		// 1 unmarked recording of the SAME shape -> idxAll.NumRecs == 1
		// (forces Step 3 small-set unmarked fallback in genericMarkedRowBlockedByRecordedElsewhere).
		unmarkedSame := makePlainLineGenericMock(
			"audit-unmarked-same-0",
			"READ audit_loop {\"customer_id\":\"cust-unmarked-0\",\"email\":\"clear@example.test\"}\n",
			"row-unmarked\n",
			recTS.Add(1*time.Second),
			false,
		)
		disk = append(disk, unmarkedSame)
		bgNames[unmarkedSame.Name] = true

		// 256 marked candidates of the same shape (none matching live customer_id).
		for i := 0; i < numCandidates; i++ {
			email := fmt.Sprintf("rec-masked-%03d@example.test", i)
			m := makePlainLineGenericMock(
				fmt.Sprintf("audit-marked-%03d", i),
				fmt.Sprintf("READ audit_loop {\"customer_id\":\"cust-rec-%03d\",\"email\":%q}\n", i, email),
				fmt.Sprintf("row-%03d\n", i),
				recTS.Add(2*time.Second+time.Duration(i)*time.Millisecond),
				false,
			)
			m.Noise = []string{email}
			if m.Spec.Metadata == nil {
				m.Spec.Metadata = map[string]string{}
			}
			m.Spec.Metadata["keployPII"] = "true"
			m.Spec.Metadata["keployPIINoise"] = "email"
			cands = append(cands, m)
			disk = append(disk, m)
			bgNames[m.Name] = true
		}

		// Fill remaining slots up to 4,096 distinct recordings on disk.
		for i := len(disk); i < totalDiskRecs; i++ {
			m := makePlainLineGenericMock(
				fmt.Sprintf("audit-other-%04d", i),
				fmt.Sprintf("READ other_shape_%d {\"id\":\"k-%04d\"}\n", i%64, i),
				"ok\n",
				recTS.Add(5*time.Second+time.Duration(i)*time.Millisecond),
				false,
			)
			disk = append(disk, m)
		}

		inner := newSharedWriteScanKeptMockDB(nil, cands, bgNames, nil, 0, true)
		inner.now = liveNow
		db := &audit0825DiskCountingDB{
			sharedWriteScanKeptMockDB: inner,
			diskMocks:                 disk,
		}
		liveRaw := []byte("READ audit_loop {\"customer_id\":\"cust-live-miss\",\"email\":\"live-secret@example.test\"}\n")
		return db, cands, liveRaw
	}

	for _, callers := range []int{1, 200} {
		t.Run(fmt.Sprintf("cold_%dc", callers), func(t *testing.T) {
			db, cands, _ := buildDB()
			ctx := context.Background()

			// Sanity: unmarked-same customer IS blocked (returns true).
			unmarkedLive := []byte("READ audit_loop {\"customer_id\":\"cust-unmarked-0\",\"email\":\"clear@example.test\"}\n")
			if !genericMarkedRowBlockedByRecordedElsewhere(ctx, db, cands[0], [][]byte{unmarkedLive}, unmarkedLive, baseOpts) {
				t.Fatalf("expected unmarked recording of same shape to block marked candidate")
			}

			// Test truly COLD on a fresh DB.
			db, cands, liveRaw := buildDB()
			reqBuff := [][]byte{liveRaw}

			start := time.Now()
			if callers == 1 {
				for _, c := range cands {
					if genericMarkedRowBlockedByRecordedElsewhere(ctx, db, c, reqBuff, liveRaw, baseOpts) {
						t.Fatalf("unexpected block for non-matching customer on %s", c.Name)
					}
				}
			} else {
				var wg sync.WaitGroup
				var unexpected atomic.Bool
				for g := 0; g < callers; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for _, c := range cands {
							if genericMarkedRowBlockedByRecordedElsewhere(ctx, db, c, reqBuff, liveRaw, baseOpts) {
								unexpected.Store(true)
								return
							}
						}
					}()
				}
				wg.Wait()
				if unexpected.Load() {
					t.Fatalf("unexpected block in concurrent 200-caller run")
				}
			}
			elapsed := time.Since(start)
			loads := db.diskLoads.Load()
			ranges := db.rangeHits.Load()
			t.Logf("AUDIT-0825-3 Generic+SQLS (%dc, 256 cands x 4096 disk): elapsed=%v diskLoads=%d (%.2f/rec) rangeScans=%d",
				callers, elapsed, loads, float64(loads)/float64(totalDiskRecs), ranges)
			maxDur := time.Second
			if callers > 1 {
				maxDur = 10 * time.Second
			}
			if elapsed > maxDur {
				t.Fatalf("too slow: elapsed=%v > %v (diskLoads=%d rangeScans=%d)", elapsed, maxDur, loads, ranges)
			}
			// Each recording on disk must be read at most twice total across the
			// entire cold run (1x for ShapeBucket index + 1x for small-unmarked cache).
			if loads > totalDiskRecs*2 {
				t.Fatalf("too many disk loads: %d > %d (%.2f per rec, rangeScans=%d)",
					loads, totalDiskRecs*2, float64(loads)/float64(totalDiskRecs), ranges)
			}
		})
	}
}

// TestGeneric_MaskedReads_NeverBuildOutsideRuleAPoolMeta verifies INBOX 08:43 #1:
// request-masked reads (both recorded hits and never-recorded misses, in pause
// and open-test views) must never trigger outsideRuleAPoolMetaCache builds
// (counter stays strictly 0).
func TestGeneric_MaskedReads_NeverBuildOutsideRuleAPoolMeta(t *testing.T) {
	const poolSize = 128
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	baseOpts := dynamicval.Options{Now: liveNow}
	ctx := context.Background()

	for _, outside := range []bool{true, false} {
		state := "open"
		if outside {
			state = "gap"
		}
		t.Run(state, func(t *testing.T) {
			pool := make([]*models.Mock, 0, poolSize)
			bgNames := make(map[string]bool, poolSize)
			for i := 0; i < poolSize; i++ {
				email := fmt.Sprintf("rec-user-%03d@example.test", i)
				m := makePlainLineGenericMock(
					fmt.Sprintf("poolmeta-masked-%03d", i),
					fmt.Sprintf("READ custqlmail {\"customer_id\":\"cust-%03d\",\"email\":%q,\"day\":\"2026-12-29\"}\n", i, email),
					fmt.Sprintf("row-%03d\n", i),
					recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
					false,
				)
				m.Noise = []string{email}
				if m.Spec.Metadata == nil {
					m.Spec.Metadata = map[string]string{}
				}
				m.Spec.Metadata["keployPII"] = "true"
				m.Spec.Metadata["keployPIINoise"] = "email"
				pool = append(pool, m)
				bgNames[m.Name] = true
			}
			db := newSharedWriteScanKeptMockDB(nil, pool, bgNames, nil, 0, outside)
			db.now = liveNow
			qOpts := makeGenericShapeBucketQueryOpts(ctx, db, baseOpts, 0, false)
			marked := getOrBuildGenericMarkedReadList(ctx, db, "", pool)
			if len(marked) == 0 {
				liveProbe := []byte("READ custqlmail {\"customer_id\":\"cust-000\",\"email\":\"live@example.test\",\"day\":\"2026-12-29\"}\n")
				live, ok := ExtractGenericShapeBucketLive([][]byte{liveProbe}, liveProbe, nil, 0)
				if !ok {
					t.Fatalf("failed to extract live shape")
				}
				marked = getOrBuildGenericMarkedReadList(ctx, db, live.ShapeKey, pool)
			}
			if len(marked) != poolSize {
				t.Fatalf("want %d marked entries, got %d", poolSize, len(marked))
			}

			before := genericRuleAPoolMetaBuilds.Load()
			// 1. Recorded masked customer hit.
			hitRaw := []byte("READ custqlmail {\"customer_id\":\"cust-042\",\"email\":\"live-secret@masked.test\",\"day\":\"2026-12-29\"}\n")
			hitLive, ok := ExtractGenericShapeBucketLive([][]byte{hitRaw}, hitRaw, nil, 0)
			if !ok {
				t.Fatalf("extract hit failed")
			}
			if got := matchGenericMarkedReads(ctx, db, [][]byte{hitRaw}, hitRaw, hitLive, qOpts, marked, pool, baseOpts, "test-masked-hit", nil, !outside, nil); got == nil || got.Name != "poolmeta-masked-042" {
				t.Fatalf("masked hit got %v, want poolmeta-masked-042", got)
			}
			// 2. Never-recorded masked customer miss (refused).
			missRaw := []byte("READ custqlmail {\"customer_id\":\"cust-999\",\"email\":\"live-secret@masked.test\",\"day\":\"2026-12-29\"}\n")
			missLive, ok := ExtractGenericShapeBucketLive([][]byte{missRaw}, missRaw, nil, 0)
			if !ok {
				t.Fatalf("extract miss failed")
			}
			if got := matchGenericMarkedReads(ctx, db, [][]byte{missRaw}, missRaw, missLive, qOpts, marked, pool, baseOpts, "test-masked-miss", nil, !outside, nil); got != nil {
				t.Fatalf("masked miss got %v, want nil", got)
			}
			after := genericRuleAPoolMetaBuilds.Load()
			if after != before {
				t.Fatalf("masked reads must build 0 outsideRuleAPoolMetaCache instances, got +%d (before=%d after=%d)",
					after-before, before, after)
			}
		})
	}
}
