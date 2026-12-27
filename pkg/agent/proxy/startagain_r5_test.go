package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestAppStartRangeRecordedSetByKeysReportsPartialWhenHidden reproduces SA-B1:
// at app start, RangeRecordedSetByKeys hides later-pause / Test-1 per-test
// recordings matching keys, so it MUST return usedIndex=false (partial) rather
// than claiming a complete keyed snapshot -- in both resident and disk modes.
func TestAppStartRangeRecordedSetByKeysReportsPartialWhenHidden(t *testing.T) {
	const testKind = models.Kind("startagain-r5-keyed")
	const keyTenantB = "#db:tenant_b"
	t.Cleanup(models.RegisterRequestKeys(testKind, func(m *models.Mock) []string {
		if m == nil || m.Kind != testKind || m.Spec.Metadata == nil {
			return nil
		}
		if k := m.Spec.Metadata["r5_key"]; k != "" {
			return []string{k}
		}
		return nil
	}))

	for _, mode := range []string{"resident", "disk"} {
		t.Run(mode, func(t *testing.T) {
			cutoff := exactT0.Add(time.Second)
			p0A := startAgainMock("p0-tenant-a", testKind, 100*time.Millisecond, models.LifetimePerTest, map[string]string{
				"r5_key": "#db:tenant_a",
			})
			t1B := startAgainMock("t1-tenant-b", testKind, 1200*time.Millisecond, models.LifetimePerTest, map[string]string{
				"r5_key": keyTenantB,
			})
			all := []*models.Mock{p0A, t1B}

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
			})
			mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != testKind {
					return nil
				}
				want := map[string]bool{}
				for _, k := range keys {
					want[k] = true
				}
				for _, mk := range all {
					if want[mk.Spec.Metadata["r5_key"]] {
						cur := mk
						if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
							break
						}
					}
				}
				return nil
			})
			if mode == "resident" {
				mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
			} else {
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, exactT0.Add(time.Hour))
			}
			mm.ServeExactPool(models.PoolKeyNone, []string{p0A.Name})

			check := func(label string, db integrations.MockMemDb) {
				var seen []string
				usedIdx, err := integrations.RangeRecordedSetByKeys(db, testKind, []string{keyTenantB}, func(name string, load func() (*models.Mock, error)) bool {
					mk, lerr := load()
					if lerr != nil {
						t.Fatalf("%s load %s: %v", label, name, lerr)
					}
					if mk != nil {
						seen = append(seen, mk.Name)
					}
					return true
				})
				if err != nil {
					t.Fatalf("%s RangeRecordedSetByKeys err: %v", label, err)
				}
				if len(seen) != 0 {
					t.Fatalf("%s RangeRecordedSetByKeys leaked hidden Test 1 mock: %v", label, seen)
				}
				if usedIdx {
					t.Fatalf("%s RangeRecordedSetByKeys returned usedIndex=true after hiding Test 1 mock %q; MUST return usedIndex=false", label, t1B.Name)
				}
			}

			check("MockManager", mm)
			call := mm.MarkCallRound()
			held, rel := mm.HoldToRound(call)
			defer rel()
			check("heldScope", held)
		})
	}
}

// TestAppStartInPoolNameOnlyProbeHidesLaterPause reproduces F1's store side:
// calling InPool with a name-only stub (&models.Mock{Name: name}) at app start
// MUST resolve the real staged recording and return (false, true) for a
// later-pause per-test recording, in both resident and disk modes.
func TestAppStartInPoolNameOnlyProbeHidesLaterPause(t *testing.T) {
	for _, onDisk := range []bool{false, true} {
		label := "memory"
		if onDisk {
			label = "disk"
		}
		t.Run(label, func(t *testing.T) {
			cutoff := exactT0.Add(time.Second)
			p0 := startAgainMock("f1-p0-cfg", models.GRPC_EXPORT, 100*time.Millisecond, models.LifetimePerTest, nil)
			p1 := startAgainMock("f1-p1-cfg", models.GRPC_EXPORT, 1700*time.Millisecond, models.LifetimePerTest, nil)
			poolNames := []string{p0.Name, p1.Name}

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
			})
			mm.SetPoolNames(poolNames)

			if onDisk {
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(8 << 20)
				for _, mk := range []*models.Mock{p0, p1} {
					if err := disk.Add(mk); err != nil {
						t.Fatalf("disk.Add(%s): %v", mk.Name, err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, true, cutoff, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, exactT0.Add(time.Hour))
			} else {
				mm.SetMocksWithWindow([]*models.Mock{p0, p1}, nil, models.BaseTime, exactT0.Add(time.Hour))
			}
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			// Name-only probe for Pause 0 must stay in pool.
			if inP0, known0 := mm.InPool(&models.Mock{Name: p0.Name}); !known0 || !inP0 {
				t.Fatalf("InPool(name-only %s) = (%v, %v); want (true, true)", p0.Name, inP0, known0)
			}
			// Name-only probe for Pause 1 must be hidden at app start.
			if inP1, known1 := mm.InPool(&models.Mock{Name: p1.Name}); !known1 || inP1 {
				t.Fatalf("InPool(name-only %s) = (%v, %v); want (false, true) at app start", p1.Name, inP1, known1)
			}
			call := mm.MarkCallRound()
			held, rel := mm.HoldToRound(call)
			defer rel()
			if inP1, known1 := integrations.InPool(held, &models.Mock{Name: p1.Name}); !known1 || inP1 {
				t.Fatalf("held.InPool(name-only %s) = (%v, %v); want (false, true) at app start", p1.Name, inP1, known1)
			}
		})
	}
}

// TestAppStartRepeatedReadDoesNotGrowTakeLog reproduces L2:
// repeating the same Pause-0 health read 200 times at app start via a delete
// door MUST NOT append 200 duplicate TakeSpent entries to the take log.
func TestAppStartRepeatedReadDoesNotGrowTakeLog(t *testing.T) {
	cutoff := exactT0.Add(time.Second)
	p0 := startAgainMySQLQueryMock("l2-p0-health", "SELECT 1", 100*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(cutoff)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetMocksWithWindow([]*models.Mock{p0}, nil, models.BaseTime, exactT0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name})

	const polls = 200
	for i := 0; i < polls; i++ {
		call := mm.MarkCallRound()
		held, rel := mm.HoldToRound(call)
		_, _, _ = integrations.OutsideTestPool(held, models.MySQL)
		if !held.DeleteFilteredMock(*p0) {
			rel()
			t.Fatalf("poll %d: DeleteFilteredMock(%s) refused", i, p0.Name)
		}
		rel()
	}

	mm.lockRound()
	nTakes := len(mm.logLocked().takes)
	taken := mm.logLocked().taken[p0.Name]
	mm.exact.round.mu.Unlock()

	if !taken {
		t.Fatalf("expected %s to remain marked in take log", p0.Name)
	}
	if nTakes != 1 {
		t.Fatalf("take log grew on app-start repeats: got %d entries across %d polls (want 1)", nTakes, polls)
	}
}

// TestAppStartRangeAllRecordedSetByKeysSeesFullSetAcrossAllWrappers verifies
// that RangeAllRecordedSetByKeys hides nothing at app start across
// MockManager, heldScope, roundScope, and scopedMockDb (in both resident and
// disk modes), while RangeRecordedSetByKeys hides later-pause recordings and
// reports usedIndex=false.
func TestAppStartRangeAllRecordedSetByKeysSeesFullSetAcrossAllWrappers(t *testing.T) {
	const testKind = models.Kind("startagain-r5-all-keyed")
	const keyShared = "#db:shared"
	t.Cleanup(models.RegisterRequestKeys(testKind, func(m *models.Mock) []string {
		if m == nil || m.Kind != testKind {
			return nil
		}
		return []string{keyShared}
	}))

	for _, mode := range []string{"resident", "disk"} {
		t.Run(mode, func(t *testing.T) {
			cutoff := exactT0.Add(time.Second)
			p0 := startAgainMock("allk-p0", testKind, 100*time.Millisecond, models.LifetimePerTest, nil)
			t1 := startAgainMock("allk-t1", testKind, 1200*time.Millisecond, models.LifetimePerTest, nil)
			p1 := startAgainMock("allk-p1", testKind, 1700*time.Millisecond, models.LifetimePerTest, nil)
			all := []*models.Mock{p0, t1, p1}

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
			})
			mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				if kind != testKind {
					return nil
				}
				for _, mk := range all {
					cur := mk
					if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
						break
					}
				}
				return nil
			})
			if mode == "resident" {
				mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
			} else {
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, exactT0.Add(time.Hour))
			}
			mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name, p1.Name})

			call := mm.MarkCallRound()
			held, rel := mm.HoldToRound(call)
			defer rel()
			rs := mm.WithinRound(integrations.RoundAt{Epoch: call.Epoch()})
			sc := &scopedMockDb{MockMemDb: mm}

			wrappers := []struct {
				name string
				db   integrations.MockMemDb
			}{
				{"MockManager", mm},
				{"heldScope", held},
				{"roundScope", rs},
				{"scopedMockDb", sc},
			}
			for _, w := range wrappers {
				// Knowing door: RangeAllRecordedSetByKeys sees ALL 3 mocks and returns usedIndex=true.
				var gotAll []string
				usedAll, err := integrations.RangeAllRecordedSetByKeys(w.db, testKind, []string{keyShared}, func(name string, load func() (*models.Mock, error)) bool {
					mk, lerr := load()
					if lerr != nil {
						t.Fatalf("%s RangeAllRecordedSetByKeys load %s: %v", w.name, name, lerr)
					}
					if mk != nil {
						gotAll = append(gotAll, mk.Name)
					}
					return true
				})
				if err != nil || !usedAll || len(gotAll) != 3 {
					t.Fatalf("%s RangeAllRecordedSetByKeys = (used=%v, err=%v, got=%v); want used=true and 3 mocks", w.name, usedAll, err, gotAll)
				}

				// Filtered door: RangeRecordedSetByKeys sees only p0 and returns usedIndex=false.
				var gotFilt []string
				usedFilt, err := integrations.RangeRecordedSetByKeys(w.db, testKind, []string{keyShared}, func(name string, load func() (*models.Mock, error)) bool {
					mk, lerr := load()
					if lerr != nil {
						t.Fatalf("%s RangeRecordedSetByKeys load %s: %v", w.name, name, lerr)
					}
					if mk != nil {
						gotFilt = append(gotFilt, mk.Name)
					}
					return true
				})
				if err != nil || usedFilt || len(gotFilt) != 1 || gotFilt[0] != p0.Name {
					t.Fatalf("%s RangeRecordedSetByKeys = (used=%v, err=%v, got=%v); want used=false and [%s]", w.name, usedFilt, err, gotFilt, p0.Name)
				}
			}
		})
	}
}

// TestAppStartRoundScopeForwardsAppStartInterfaces verifies that roundScope
// forwards RangeRecordedSetForAppStart (returning scannedToEnd=true on a clean
// scan even when later mocks are hidden) and IsAppStartHidden (including
// name-only probes).
func TestAppStartRoundScopeForwardsAppStartInterfaces(t *testing.T) {
	cutoff := exactT0.Add(time.Second)
	p0 := startAgainMock("rs-p0", models.GENERIC, 100*time.Millisecond, models.LifetimePerTest, nil)
	p1 := startAgainMock("rs-p1", models.GENERIC, 1700*time.Millisecond, models.LifetimePerTest, nil)
	all := []*models.Mock{p0, p1}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(cutoff)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
	})
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.GENERIC {
			return nil
		}
		for _, mk := range all {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(all, nil, models.BaseTime, exactT0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{p0.Name, p1.Name})

	call := mm.MarkCallRound()
	rs := mm.WithinRound(integrations.RoundAt{Epoch: call.Epoch()})

	var got []string
	scanned, err := integrations.RangeRecordedSetForAppStart(rs, models.GENERIC, func(name string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil {
			t.Fatalf("load %s: %v", name, lerr)
		}
		if mk != nil {
			got = append(got, mk.Name)
		}
		return true
	})
	if err != nil || !scanned || len(got) != 1 || got[0] != p0.Name {
		t.Fatalf("roundScope RangeRecordedSetForAppStart = (scanned=%v, err=%v, got=%v); want scanned=true and [%s]", scanned, err, got, p0.Name)
	}
	if integrations.IsAppStartHidden(rs, p0) {
		t.Fatalf("roundScope IsAppStartHidden(%s) = true; want false", p0.Name)
	}
	if !integrations.IsAppStartHidden(rs, p1) {
		t.Fatalf("roundScope IsAppStartHidden(%s) = false; want true", p1.Name)
	}
	if !integrations.IsAppStartHidden(rs, &models.Mock{Name: p1.Name}) {
		t.Fatalf("roundScope IsAppStartHidden(name-only %s) = false; want true", p1.Name)
	}
}

// TestAppStartSQSDeleteMessageNoDataAckNeverHiddenOrRefused verifies S12 (a):
// an AWS SQS DeleteMessage recording (both JSON X-Amz-Target and Query/XML
// Action=DeleteMessage) recorded during/after a later test window carries no
// application data, so it is NEVER hidden at app start across OutsideTestPool,
// InPool, IsAppStartHidden, RangeRecordedSet, and consume doors, and repeats
// cleanly on extra app-start calls while PurgeQueue still refuses extra writes.
func TestAppStartSQSDeleteMessageNoDataAckNeverHiddenOrRefused(t *testing.T) {
	cutoff := exactT0.Add(time.Second)

	makeDeleteJSON := func(name string, off time.Duration) *models.Mock {
		mk := startAgainMock(name, models.HTTP, off, models.LifetimePerTest, map[string]string{
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		mk.Spec.HTTPReq = &models.HTTPReq{
			Method: models.Method("POST"),
			URL:    "https://sqs.us-east-1.amazonaws.com/",
			Header: map[string]string{
				"Host":         "sqs.us-east-1.amazonaws.com",
				"X-Amz-Target": "AmazonSQS.DeleteMessage",
			},
			Body: `{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/000000000000/orders","ReceiptHandle":"rh-1"}`,
		}
		mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `{}`}
		return mk
	}
	makeDeleteQuery := func(name string, off time.Duration) *models.Mock {
		mk := startAgainMock(name, models.HTTP, off, models.LifetimePerTest, map[string]string{
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		})
		mk.Spec.HTTPReq = &models.HTTPReq{
			Method: models.Method("POST"),
			URL:    "https://sqs.us-east-1.amazonaws.com/000000000000/orders",
			Header: map[string]string{"Host": "sqs.us-east-1.amazonaws.com"},
			Body:   "Action=DeleteMessage&QueueUrl=https%3A%2F%2Fsqs.us-east-1.amazonaws.com%2F000000000000%2Forders&ReceiptHandle=rh-2&Version=2012-11-05",
		}
		mk.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: `<DeleteMessageResponse/>`}
		return mk
	}

	for _, mode := range []string{"worker_scope", "pool_only"} {
		t.Run(mode, func(t *testing.T) {
			// Simulate S12 (a): mock-6 recorded during/after post-url-2 (post-cutoff),
			// asked at app start before post-url-1.
			delJSON := makeDeleteJSON("mock-6-json", 2200*time.Millisecond)
			delQuery := makeDeleteQuery("mock-7-query", 2300*time.Millisecond)
			dataReadT2 := startAgainHTTPMock("t2-data-get", "GET", "/orders/2", "", `{"id":2}`, 2250*time.Millisecond, nil)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(cutoff)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "post-url-1", Start: cutoff, End: exactT0.Add(1500 * time.Millisecond)},
				{TestCase: "post-url-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(2500 * time.Millisecond)},
			})
			poolNames := []string{delJSON.Name, delQuery.Name}
			mm.SetPoolNames(poolNames)
			mm.SetMocksWithWindow([]*models.Mock{delJSON, delQuery, dataReadT2}, nil, models.BaseTime, exactT0.Add(time.Hour))
			if mode == "worker_scope" {
				mm.ServeExactWorkerReusable(poolNames, poolNames)
			}
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
			if !ok {
				t.Fatal("OutsideTestPool(HTTP) ok=false at app start")
			}
			assertContainsMock(t, "OutsideTestPool(HTTP)", pool, delJSON.Name)
			assertContainsMock(t, "OutsideTestPool(HTTP)", pool, delQuery.Name)
			assertExcludesMock(t, "OutsideTestPool(HTTP)", pool, dataReadT2.Name)

			for _, mk := range []*models.Mock{delJSON, delQuery} {
				if integrations.IsAppStartHidden(mm, mk) {
					t.Fatalf("IsAppStartHidden(%s) = true; no-data SQS DeleteMessage must never be hidden at app start", mk.Name)
				}
				if inP, known := mm.InPool(&models.Mock{Name: mk.Name}); !known || !inP {
					t.Fatalf("InPool(name-only %s) = (%v, %v); want (true, true)", mk.Name, inP, known)
				}
				// Serve twice at app start (first use + repeat) -> both MUST succeed.
				for attempt := 1; attempt <= 2; attempt++ {
					call := mm.MarkCallRound()
					held, rel := mm.HoldToRound(call)
					_, _, _ = integrations.OutsideTestPool(held, models.HTTP)
					served := held.DeleteFilteredMock(*mk)
					rel()
					if !served {
						t.Fatalf("app-start DeleteFilteredMock(%s) attempt %d refused; want served", mk.Name, attempt)
					}
				}
			}
		})
	}
}
