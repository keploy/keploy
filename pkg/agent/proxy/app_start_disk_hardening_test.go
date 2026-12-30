package proxy

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func makeHTTPAppStartMock(name, path, respBody string, ts time.Time, lifetime models.Lifetime, explicitLifetime bool) *models.Mock {
	md := map[string]string{
		"type": "mocks",
	}
	if explicitLifetime {
		switch lifetime {
		case models.LifetimePerTest:
			md[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		case models.LifetimeSession:
			md[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: md,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://app.local" + path,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: lifetime,
		},
	}
}

func httpPathEquals(wantPath string) func(*models.Mock) bool {
	wantURL := "http://app.local" + wantPath
	return func(cand *models.Mock) bool {
		return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.URL == wantURL
	}
}

// TestFindExactAppStartDiskMock_A1_PerTestNonResidentDoesNotBlockRepeat proves
// that 4+ non-resident LifetimePerTest recordings matching the same request on
// disk never exhaust consume retries or hide the last used startup recording
// (reads and RepeatWriteAtStart writes return r1, r2, r3, r3, r3), and never
// hide an unused session-tier recording in a second store.
func TestFindExactAppStartDiskMock_A1_PerTestNonResidentDoesNotBlockRepeat(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name               string
		isRead             bool
		repeatWriteAtStart bool
	}{
		{name: "read_repeats_r3_past_5_pertest", isRead: true},
		{name: "write_repeat_at_start_repeats_r3_past_5_pertest", isRead: false, repeatWriteAtStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetSortByReqTime()

			var startMocks []*models.Mock
			for i := 1; i <= 3; i++ {
				m := makeHTTPAppStartMock(
					fmt.Sprintf("r%d", i),
					"/config",
					fmt.Sprintf("cfg-%d", i),
					t0.Add(time.Duration(i)*time.Millisecond),
					models.LifetimePerTest,
					true,
				)
				startMocks = append(startMocks, m)
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", m.Name, err)
				}
			}
			// 5 per-test recordings belonging to tests (NOT resident at start).
			for i := 1; i <= 5; i++ {
				m := makeHTTPAppStartMock(
					fmt.Sprintf("t%d", i),
					"/config",
					fmt.Sprintf("test-cfg-%d", i),
					t0.Add(time.Duration(10+i)*time.Second),
					models.LifetimePerTest,
					true,
				)
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", m.Name, err)
				}
			}
			disk.Finalize()

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(t0.Add(5 * time.Second))
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetMocksWithWindow(nil, startMocks, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{"r1", "r2", "r3"})

			keys := models.RequestKeys(startMocks[0])
			wantOrder := []string{"r1", "r2", "r3", "r3", "r3"}
			for i, want := range wantOrder {
				hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
					Kind:               models.HTTP,
					Keys:               keys,
					RequestKey:         "GET http://app.local/config",
					IsRead:             tc.isRead,
					RepeatWriteAtStart: tc.repeatWriteAtStart,
					Equal:              httpPathEquals("/config"),
				})
				if herr != nil {
					t.Fatalf("call %d err=%v, want %s", i+1, herr, want)
				}
				if hit == nil || hit.Name != want {
					got := "<nil>"
					if hit != nil {
						got = hit.Name
					}
					t.Fatalf("call %d got %s, want %s", i+1, got, want)
				}
			}
		})
	}

	t.Run("five_pertest_do_not_hide_session_recording_in_second_store", func(t *testing.T) {
		perTestDisk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget perTest: %v", err)
		}
		t.Cleanup(func() { _ = perTestDisk.Close() })
		perTestDisk.SetSortByReqTime()

		sessionDisk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget session: %v", err)
		}
		t.Cleanup(func() { _ = sessionDisk.Close() })
		sessionDisk.SetSortByReqTime()

		for i := 1; i <= 5; i++ {
			m := makeHTTPAppStartMock(
				fmt.Sprintf("pt-%d", i),
				"/bootstrap",
				fmt.Sprintf("pt-%d", i),
				t0.Add(time.Duration(i)*time.Second),
				models.LifetimePerTest,
				true,
			)
			if err := perTestDisk.Add(m); err != nil {
				t.Fatalf("perTestDisk.Add: %v", err)
			}
		}
		perTestDisk.Finalize()

		sess := makeHTTPAppStartMock(
			"sess-1",
			"/bootstrap",
			"sess-ok",
			t0.Add(20*time.Second),
			models.LifetimeSession,
			true,
		)
		if err := sessionDisk.Add(sess); err != nil {
			t.Fatalf("sessionDisk.Add: %v", err)
		}
		sessionDisk.Finalize()

		combinedKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
			stopped := false
			if err := perTestDisk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			}); err != nil || stopped {
				return err
			}
			return sessionDisk.RangeKeys(kind, keys, visit)
		}
		combinedKind := func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			stopped := false
			if err := perTestDisk.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			}); err != nil || stopped {
				return err
			}
			return sessionDisk.RangeKind(kind, visit)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0)
		mm.SetRecordedOfKind(combinedKind)
		mm.SetAppStartRecordingSource(combinedKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       models.HTTP,
			Keys:       models.RequestKeys(sess),
			RequestKey: "GET http://app.local/bootstrap",
			IsRead:     true,
			Equal:      httpPathEquals("/bootstrap"),
		})
		if herr != nil || hit == nil || hit.Name != "sess-1" {
			t.Fatalf("expected sess-1 past 5 per-test recordings, got (%v, %v)", hit, herr)
		}
	})
}

// TestFindExactAppStartDiskMock_B1_Concurrent50CallsGet50DistinctRecordings
// proves that 50 goroutines calling FindExactAppStartDiskMock at the same
// instant for 50 equal recordings receive 50 distinct recordings for both
// reads and writes, with zero double-claims.
func TestFindExactAppStartDiskMock_B1_Concurrent50CallsGet50DistinctRecordings(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, isRead := range []bool{true, false} {
		label := "read"
		if !isRead {
			label = "write"
		}
		t.Run(label, func(t *testing.T) {
			const n = 50
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetSortByReqTime()

			var sample *models.Mock
			for i := 0; i < n; i++ {
				m := makeHTTPAppStartMock(
					fmt.Sprintf("conc-%s-%02d", label, i),
					"/item",
					fmt.Sprintf("ans-%02d", i),
					t0.Add(time.Duration(i)*time.Millisecond),
					models.LifetimeSession,
					true,
				)
				if sample == nil {
					sample = m
				}
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			disk.Finalize()

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(t0)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, nil)

			keys := models.RequestKeys(sample)
			start := make(chan struct{})
			results := make([]string, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			wg.Add(n)
			for i := 0; i < n; i++ {
				go func(idx int) {
					defer wg.Done()
					<-start
					hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
						Kind:       models.HTTP,
						Keys:       keys,
						RequestKey: "GET http://app.local/item",
						IsRead:     isRead,
						Equal:      httpPathEquals("/item"),
					})
					errs[idx] = herr
					if hit != nil {
						results[idx] = hit.Name
					}
				}(i)
			}
			close(start)
			wg.Wait()

			seen := make(map[string]int, n)
			for i := 0; i < n; i++ {
				if errs[i] != nil {
					t.Fatalf("goroutine %d err=%v", i, errs[i])
				}
				if results[i] == "" {
					t.Fatalf("goroutine %d got nil hit", i)
				}
				seen[results[i]]++
			}
			if len(seen) != n {
				t.Fatalf("%s: got %d distinct recordings out of %d concurrent calls (want %d): %v", label, len(seen), n, n, seen)
			}

			// For a write without RepeatWriteAtStart, a 51st call must return nil.
			if !isRead {
				extra, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
					Kind:       models.HTTP,
					Keys:       keys,
					RequestKey: "GET http://app.local/item",
					IsRead:     false,
					Equal:      httpPathEquals("/item"),
				})
				if err != nil || extra != nil {
					t.Fatalf("51st write call after all 50 claimed: got (%v, %v), want (nil, nil)", extra, err)
				}
			}
		})
	}
}

// TestFindExactAppStartDiskMock_C1_ResetBetweenSetsNeverReadsSetAOrErrorsOnClosedStore
// proves that between ResetForReplaySession and set B staging, FindExactAppStartDiskMock
// never falls back to set A's ofKind.staged and never returns a "store closed" error.
func TestFindExactAppStartDiskMock_C1_ResetBetweenSetsNeverReadsSetAOrErrorsOnClosedStore(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	diskA, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	diskA.SetSortByReqTime()
	mA := makeHTTPAppStartMock("setA-boot-1", "/poll", "from-A", t0, models.LifetimeSession, true)
	if err := diskA.Add(mA); err != nil {
		t.Fatalf("diskA.Add: %v", err)
	}
	diskA.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(diskA.RangeKind)
	mm.SetAppStartRecordingSource(diskA.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Reset for set B (simulating MockOutgoing -> StoreMocks(close set A) -> stage set B).
	mm.ResetForReplaySession()

	// Before diskA.Close(): must NOT answer from set A via ofKind.staged fallback.
	if hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       models.RequestKeys(mA),
		RequestKey: "GET http://app.local/poll",
		IsRead:     true,
		Equal:      httpPathEquals("/poll"),
	}); herr != nil || hit != nil {
		t.Fatalf("between reset and close: got (%v, %v), want (nil, nil)", hit, herr)
	}

	// After diskA.Close(): must return (nil, nil), NEVER "disk mocks: store closed".
	_ = diskA.Close()
	if hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       models.RequestKeys(mA),
		RequestKey: "GET http://app.local/poll",
		IsRead:     true,
		Equal:      httpPathEquals("/poll"),
	}); herr != nil || hit != nil {
		t.Fatalf("after reset and close: got (%v, %v), want (nil, nil)", hit, herr)
	}

	// Also verify a closed store during an active set yields (nil, nil), not an error.
	diskClosed, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget closed: %v", err)
	}
	diskClosed.SetSortByReqTime()
	if err := diskClosed.Add(mA); err != nil {
		t.Fatalf("diskClosed.Add: %v", err)
	}
	diskClosed.Finalize()
	mm2 := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm2.Close)
	mm2.ResetForReplaySession()
	mm2.ArmSetFence()
	mm2.SeedStartupCutoff(t0)
	mm2.SetRecordedOfKind(diskClosed.RangeKind)
	mm2.SetAppStartRecordingSource(diskClosed.RangeKeys)
	mm2.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm2.ServeExactPool(models.PoolKeyNone, nil)
	_ = diskClosed.Close()

	if hit, herr := integrations.FindExactAppStartDiskMock(mm2, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       models.RequestKeys(mA),
		RequestKey: "GET http://app.local/poll",
		IsRead:     true,
		Equal:      httpPathEquals("/poll"),
	}); herr != nil || hit != nil {
		t.Fatalf("closed backing store: got (%v, %v), want (nil, nil)", hit, herr)
	}
}

// TestFindExactAppStartDiskMock_D2_ActiveUnfilteredWindowAdmitsDiskRecording
// proves that when a bounded UnfilteredWindow is active and a session-tier
// recording sits off-heap on unfilteredDisk (not resident in memory),
// FindExactAppStartDiskMock finds, admits, consumes, and repeats it cleanly.
func TestFindExactAppStartDiskMock_D2_ActiveUnfilteredWindowAdmitsDiskRecording(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()

	const total = 200
	pad := strings.Repeat("x", 2048)
	var target *models.Mock
	for i := 0; i < total; i++ {
		m := makeHTTPAppStartMock(
			fmt.Sprintf("win-rec-%04d", i),
			fmt.Sprintf("/resource/%04d", i),
			fmt.Sprintf("body-%04d-%s", i, pad),
			t0.Add(time.Duration(i)*time.Millisecond),
			models.LifetimeSession,
			false, // old recording without explicit lifetime metadata
		)
		if i == total-1 {
			target = m
		}
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	disk.Finalize()

	// Tight 64 KiB budget so only early recordings fit in the active window;
	// target (#199) is strictly off-heap on disk.
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}

	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	mm := NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetUnfilteredWindow(win)
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	if mm.activeUnfilteredWindow() == nil {
		t.Fatal("expected active UnfilteredWindow on MockManager")
	}
	// Confirm target is not already resident in memory.
	pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
	if !ok {
		t.Fatal("OutsideTestPool returned ok=false")
	}
	for _, m := range pool {
		if m != nil && m.Name == target.Name {
			t.Fatalf("test setup invalid: %s should be off-heap outside the 64 KiB window", target.Name)
		}
	}

	wantPath := fmt.Sprintf("/resource/%04d", total-1)
	hit1, err1 := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       models.RequestKeys(target),
		RequestKey: "GET http://app.local" + wantPath,
		IsRead:     true,
		Equal:      httpPathEquals(wantPath),
		Logger:     logger,
	})
	if err1 != nil || hit1 == nil || hit1.Name != target.Name {
		t.Fatalf("active window disk lookup call 1: got (%v, %v), want %s", hit1, err1, target.Name)
	}
	// Second read repeats the admitted hit cleanly.
	hit2, err2 := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       models.RequestKeys(target),
		RequestKey: "GET http://app.local" + wantPath,
		IsRead:     true,
		Equal:      httpPathEquals(wantPath),
		Logger:     logger,
	})
	if err2 != nil || hit2 == nil || hit2.Name != target.Name {
		t.Fatalf("active window disk lookup call 2: got (%v, %v), want %s", hit2, err2, target.Name)
	}
	if logs.Len() != 0 {
		t.Fatalf("active window lookup emitted %d warnings, want 0: %v", logs.Len(), logs.All())
	}
}

// TestFindExactAppStartDiskMock_E1_TwoLoginsSameQueryIsolated proves caller
// isolation when two logins/databases ask the same endpoint at app start and
// share coarse index keys: Equal and RequestKey keep answers and misses scoped
// per login/database.
func TestFindExactAppStartDiskMock_E1_TwoLoginsSameQueryIsolated(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()

	mkTenantRec := func(name, user, db, body string, at time.Time) *models.Mock {
		m := makeHTTPAppStartMock(name, "/whoami", body, at, models.LifetimeSession, true)
		m.Spec.Metadata["user"] = user
		m.Spec.Metadata["database"] = db
		return m
	}
	aliceRec := mkTenantRec("rec-alice", "alice", "db_a", "alice-row", t0)
	bobRec := mkTenantRec("rec-bob", "bob", "db_b", "bob-row", t0.Add(time.Millisecond))
	for _, m := range []*models.Mock{aliceRec, bobRec} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	keys := models.RequestKeys(aliceRec)
	equalFor := func(user, db string) func(*models.Mock) bool {
		return func(cand *models.Mock) bool {
			return httpPathEquals("/whoami")(cand) &&
				cand.Spec.Metadata["user"] == user &&
				cand.Spec.Metadata["database"] == db
		}
	}

	// Unrecorded tenant misses and memoizes ONLY for carol|db_c.
	if hit, err := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       keys,
		RequestKey: "carol|db_c|GET http://app.local/whoami",
		IsRead:     true,
		Equal:      equalFor("carol", "db_c"),
	}); err != nil || hit != nil {
		t.Fatalf("unrecorded login carol: got (%v, %v), want (nil, nil)", hit, err)
	}

	// Alice and Bob each receive strictly their own recording.
	hitAlice, errA := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       keys,
		RequestKey: "alice|db_a|GET http://app.local/whoami",
		IsRead:     true,
		Equal:      equalFor("alice", "db_a"),
	})
	if errA != nil || hitAlice == nil || hitAlice.Name != "rec-alice" {
		t.Fatalf("alice lookup: got (%v, %v), want rec-alice", hitAlice, errA)
	}
	hitBob, errB := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       keys,
		RequestKey: "bob|db_b|GET http://app.local/whoami",
		IsRead:     true,
		Equal:      equalFor("bob", "db_b"),
	})
	if errB != nil || hitBob == nil || hitBob.Name != "rec-bob" {
		t.Fatalf("bob lookup: got (%v, %v), want rec-bob", hitBob, errB)
	}
}

// TestFindExactAppStartDiskMock_D1_SingleDecodeOnFirstDiskHit proves that
// admitting a first-time disk-only hit decodes the recording exactly ONCE
// (never re-walking SetRecordedOfKind or re-decoding under the round lock).
func TestFindExactAppStartDiskMock_D1_SingleDecodeOnFirstDiskHit(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()

	var target *models.Mock
	for i := 0; i < 64; i++ {
		m := makeDiskGenericMock(
			fmt.Sprintf("d1-rec-%03d", i),
			fmt.Sprintf("GET d1-key-%03d", i),
			fmt.Sprintf("val-%03d", i),
			t0.Add(time.Duration(i)*time.Millisecond),
		)
		if i == 63 {
			target = m
		}
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()

	var keyDecodes int
	countingKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				keyDecodes++
				return load()
			})
		})
	}
	var ofKindWalks int
	countingKind := func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		ofKindWalks++
		return disk.RangeKind(kind, visit)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(countingKind)
	mm.SetAppStartRecordingSource(countingKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	wantReq := "GET d1-key-063"
	hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       models.RequestKeys(target),
		RequestKey: wantReq,
		IsRead:     true,
		Equal:      genericReqEquals(wantReq),
	})
	if herr != nil || hit == nil || hit.Name != target.Name {
		t.Fatalf("first disk hit: got (%v, %v), want %s", hit, herr, target.Name)
	}
	if keyDecodes != 1 {
		t.Fatalf("expected exactly 1 disk decode for first hit, got %d", keyDecodes)
	}
	if ofKindWalks != 0 {
		t.Fatalf("expected 0 unkeyed SetRecordedOfKind walks during admission, got %d", ofKindWalks)
	}
}

// TestFindExactAppStartDiskMock_F1_ZeroDecodesForNonResidentPerTest proves
// that RangeKeysSessionOnly skips non-resident LifetimePerTest recordings by
// compact metadata BEFORE decoding them (0 disk decodes across 500 per-test
// entries on poll #4, while still repeating resident r3).
func TestFindExactAppStartDiskMock_F1_ZeroDecodesForNonResidentPerTest(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(4 << 20)
	disk.SetSortByReqTime()

	var startMocks []*models.Mock
	for i := 1; i <= 3; i++ {
		m := makeDiskGenericMock(
			fmt.Sprintf("f1-r%d", i),
			"GET f1-cfg",
			fmt.Sprintf("cfg-%d", i),
			t0.Add(time.Duration(i)*time.Millisecond),
		)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		startMocks = append(startMocks, m)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add start: %v", err)
		}
	}
	for i := 0; i < 500; i++ {
		m := makeDiskGenericMock(
			fmt.Sprintf("f1-t%03d", i),
			"GET f1-cfg",
			fmt.Sprintf("test-%03d", i),
			t0.Add(time.Duration(10+i)*time.Second),
		)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add per-test: %v", err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(5 * time.Second))
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetAppStartRecordingSource(disk.RangeKeysSessionOnly)
	mm.SetMocksWithWindow(nil, startMocks, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"f1-r1", "f1-r2", "f1-r3"})

	keys := models.RequestKeys(startMocks[0])
	loadsBefore := disk.DiskLoads()
	for i, want := range []string{"f1-r1", "f1-r2", "f1-r3", "f1-r3", "f1-r3"} {
		hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
			Kind:       models.GENERIC,
			Keys:       keys,
			RequestKey: "GET f1-cfg",
			IsRead:     true,
			Equal:      genericReqEquals("GET f1-cfg"),
		})
		if herr != nil || hit == nil || hit.Name != want {
			t.Fatalf("call %d: got (%v, %v), want %s", i+1, hit, herr, want)
		}
	}
	if delta := disk.DiskLoads() - loadsBefore; delta != 0 {
		t.Fatalf("expected 0 disk decodes of 500 non-resident per-test entries, got %d", delta)
	}
}

// TestFindExactAppStartDiskMock_F2_RestartExactKeyClearsClaim proves that
// RestartExactKey clears appStartClaimed alongside keptBetween/between/spent
// so retried reads and writes start again from the first recording.
func TestFindExactAppStartDiskMock_F2_RestartExactKeyClearsClaim(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()

	m1 := makeDiskGenericMock("rk-1", "POST rk-w", "w1", t0)
	m2 := makeDiskGenericMock("rk-2", "POST rk-w", "w2", t0.Add(time.Millisecond))
	for _, m := range []*models.Mock{m1, m2} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	keys := models.RequestKeys(m1)
	lookup := integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       keys,
		RequestKey: "POST rk-w",
		IsRead:     false,
		Equal:      genericReqEquals("POST rk-w"),
	}
	for i, want := range []string{"rk-1", "rk-2"} {
		hit, herr := integrations.FindExactAppStartDiskMock(mm, lookup)
		if herr != nil || hit == nil || hit.Name != want {
			t.Fatalf("initial write %d: got (%v, %v), want %s", i+1, hit, herr, want)
		}
	}
	if hit, herr := integrations.FindExactAppStartDiskMock(mm, lookup); herr != nil || hit != nil {
		t.Fatalf("exhausted write before restart: got (%v, %v), want (nil, nil)", hit, herr)
	}

	// Restart key before first test: both recordings must be claimable again from rk-1.
	mm.RestartExactKey("pkg-a", []string{"rk-1", "rk-2"})
	for i, want := range []string{"rk-1", "rk-2"} {
		hit, herr := integrations.FindExactAppStartDiskMock(mm, lookup)
		if herr != nil || hit == nil || hit.Name != want {
			t.Fatalf("post-restart write %d: got (%v, %v), want %s", i+1, hit, herr, want)
		}
	}
}

// TestFindExactAppStartDiskMock_TwoRecordedBootsVisitInRecordedOrder proves
// that two recorded boots (r1 earlier, r2 later) are always visited in
// ascending recorded order (r1, r2) and repeat r2 -- both via the resident
// tail fallback and via SetAppStartDiskSource -- even when the startup tree
// hands them back in reverse order.
func TestFindExactAppStartDiskMock_TwoRecordedBootsVisitInRecordedOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, useDiskSrc := range []bool{false, true} {
		sub := "resident_tail_sorted"
		if useDiskSrc {
			sub = "disk_source_sorted"
		}
		t.Run(sub, func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(4 << 20)
			disk.SetSortByReqTime()

			r1 := makeDiskGenericMock("boot1-cfg", "GET boot-cfg", "v1", t0.Add(1*time.Millisecond))
			r2 := makeDiskGenericMock("boot2-cfg", "GET boot-cfg", "v2", t0.Add(5*time.Second))
			r1.TestModeInfo.Lifetime = models.LifetimePerTest
			r2.TestModeInfo.Lifetime = models.LifetimePerTest
			r1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			r2.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			if err := disk.Add(r2); err != nil {
				t.Fatalf("disk.Add r2: %v", err)
			}
			if err := disk.Add(r1); err != nil {
				t.Fatalf("disk.Add r1: %v", err)
			}
			disk.Finalize()

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(t0.Add(10 * time.Second))
			mm.SetRecordedOfKind(disk.RangeKind)
			if useDiskSrc {
				mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
					return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
						return visit(name, load)
					})
				}, true)
			} else {
				mm.SetAppStartRecordingSource(disk.RangeKeysSessionOnly)
			}
			// Pass r2 before r1 to ensure resident staging order cannot invert recorded order.
			mm.SetMocksWithWindow([]*models.Mock{r2, r1}, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{"boot2-cfg", "boot1-cfg"})

			keys := models.RequestKeys(r1)
			for i, want := range []string{"boot1-cfg", "boot2-cfg", "boot2-cfg"} {
				hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
					Kind:       models.GENERIC,
					Keys:       keys,
					RequestKey: "GET boot-cfg",
					IsRead:     true,
					Equal:      genericReqEquals("GET boot-cfg"),
				})
				if herr != nil || hit == nil || hit.Name != want {
					t.Fatalf("call %d: got (%v, %v), want %s", i+1, hit, herr, want)
				}
			}
		})
	}
}

// TestFindExactAppStartDiskMock_LargeResidentBetweenTestsAvoidsFullScan proves
// that when 20,000 between-tests recordings from diskMocks are resident in RAM
// and all recordings are indexed on disk (SetAppStartDiskSource allOnDisk=true),
// the first recorded and never-recorded app-start lookups resolve in O(1) via
// DiskMocks' key index + outsideState.lookupStaged with 0 disk decodes and
// without building a 20,000-entry resident key index.
func TestFindExactAppStartDiskMock_LargeResidentBetweenTestsAvoidsFullScan(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()

	const total = 20000
	resident := make([]*models.Mock, 0, total)
	poolNames := make([]string, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("bt-%05d", i)
		req := fmt.Sprintf("GET bt:%d", i)
		m := makeDiskGenericMock(name, req, fmt.Sprintf("val:%d", i), t0.Add(time.Duration(i+1)*time.Millisecond))
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %d: %v", i, err)
		}
		resident = append(resident, m)
		poolNames = append(poolNames, name)
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(10 * time.Millisecond))
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, resident, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	// Warm outsideState once (as OutsideTestPool does before any disk fallback)
	// so we measure FindExactAppStartDiskMock's own lookup cost cleanly.
	mm.prepareOutside()

	loadsBefore := disk.DiskLoads()
	start := time.Now()
	hit, herr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       models.RequestKeys(resident[0]),
		RequestKey: "GET bt:0",
		IsRead:     true,
		Equal:      genericReqEquals("GET bt:0"),
	})
	elapsed := time.Since(start)
	if herr != nil || hit == nil || hit.Name != "bt-00000" {
		t.Fatalf("first recorded call: got (%v, %v), want bt-00000", hit, herr)
	}
	if delta := disk.DiskLoads() - loadsBefore; delta != 0 {
		t.Fatalf("expected 0 disk decodes for resident hit, got %d", delta)
	}
	mm.exact.recorded.mu.Lock()
	resIdxBuilt := mm.exact.recorded.resIdx != nil
	mm.exact.recorded.mu.Unlock()
	if resIdxBuilt {
		t.Fatalf("expected allOnDisk fast path to skip building 20k resident key index")
	}
	// Never-recorded lookup also avoids scanning resident mocks or decoding disk.
	missStart := time.Now()
	miss, merr := integrations.FindExactAppStartDiskMock(mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{"GET never-recorded-key"},
		RequestKey: "GET never-recorded-key",
		IsRead:     true,
		Equal:      genericReqEquals("GET never-recorded-key"),
	})
	missElapsed := time.Since(missStart)
	if merr != nil || miss != nil {
		t.Fatalf("never-recorded call: got (%v, %v), want (nil, nil)", miss, merr)
	}
	if delta := disk.DiskLoads() - loadsBefore; delta != 0 {
		t.Fatalf("expected 0 disk decodes after miss, got %d", delta)
	}
	t.Logf("20k resident between-tests recorded=%v miss=%v (0 decodes, 0 resIdx)", elapsed, missElapsed)
}

// TestRangeRecordedSetByKeys_AndAppStart_EpochDriftAndCompleteSet proves:
//   - RangeRecordedSetByKeys returns usedIndex=false if stagingEpoch or
//     recordedSetGen drifts during the walk (L1);
//   - RangeAppStartByKeys returns usedIndex=false outside app start, if
//     outsideState is stale/nil on the fast path, or if stagingEpoch drifts
//     during the walk (L1);
//   - RangeRecordedSetByKeys still visits open-test owned and later-test
//     on-disk recordings even when SetAppStartDiskSource is wired with
//     allOnDisk=true for RangeAppStartByKeys.
func TestRangeRecordedSetByKeys_AndAppStart_EpochDriftAndCompleteSet(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m != nil && len(m.Spec.GenericRequests) > 0 {
			return []string{m.Spec.GenericRequests[0].Message[0].Data}
		}
		return nil
	}))
	diskListed(t, models.GENERIC)
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(4 << 20)

	t1Own := makeDiskGenericMock("t1-own", "GET k1", "v1", t0.Add(11*time.Second))
	t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
	t2Later := makeDiskGenericMock("t2-later", "GET k1", "v2", t0.Add(31*time.Second))
	t2Later.TestModeInfo.Lifetime = models.LifetimePerTest
	gapMock := makeDiskGenericMock("gap-1", "GET k1", "vg", t0.Add(21*time.Second))
	gapMock.TestModeInfo.Lifetime = models.LifetimeSession
	for _, m := range []*models.Mock{t1Own, gapMock, t2Later} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(5 * time.Second))
	mm.SetRecordedOfKind(disk.RangeKind)
	// Complete keyed source visits all entries; app-start disk source skips
	// non-resident per-test entries.
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, []*models.Mock{gapMock}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"gap-1"})

	// Open Test 1: RangeAppStartByKeys must report ErrNotAtAppStart (not at app
	// start), while RangeRecordedSetByKeys must visit ALL 3 recordings (t1-own,
	// gap-1, t2-later) and report usedIndex=true.
	mm.ServeExactTest("T1", []*models.Mock{t1Own})
	appUsed, appErr := integrations.RangeAppStartByKeys(mm, models.GENERIC, []string{"GET k1"}, func(string, func() (*models.Mock, error)) bool {
		return true
	})
	if appUsed || !errors.Is(appErr, integrations.ErrNotAtAppStart) {
		t.Fatalf("RangeAppStartByKeys inside open test: got (used=%v, err=%v), want (false, ErrNotAtAppStart)", appUsed, appErr)
	}

	var got []string
	fullUsed, fullErr := integrations.RangeRecordedSetByKeys(mm, models.GENERIC, []string{"GET k1"}, func(name string, load func() (*models.Mock, error)) bool {
		mk, lerr := load()
		if lerr != nil || mk == nil {
			t.Fatalf("load(%s): got (%v, %v)", name, mk, lerr)
		}
		got = append(got, name)
		return true
	})
	if fullErr != nil || !fullUsed {
		t.Fatalf("RangeRecordedSetByKeys inside open test: got (used=%v, err=%v), want (true, nil)", fullUsed, fullErr)
	}
	if len(got) != 3 {
		t.Fatalf("RangeRecordedSetByKeys visited %v, want all 3 [t1-own gap-1 t2-later]", got)
	}

	// L1: mid-walk stagingEpoch drift must force usedIndex=false on BOTH
	// RangeRecordedSetByKeys and RangeAppStartByKeys.
	driftUsed, driftErr := integrations.RangeRecordedSetByKeys(mm, models.GENERIC, []string{"GET k1"}, func(string, func() (*models.Mock, error)) bool {
		mm.stagingEpoch.Add(1)
		return true
	})
	if driftErr != nil || driftUsed {
		t.Fatalf("RangeRecordedSetByKeys after epoch drift: got (used=%v, err=%v), want (false, nil)", driftUsed, driftErr)
	}

	// Reset back to app start and test RangeAppStartByKeys epoch drift + nil outsideState.
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(5 * time.Second))
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, []*models.Mock{gapMock}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"gap-1"})

	appDriftUsed, appDriftErr := integrations.RangeAppStartByKeys(mm, models.GENERIC, []string{"GET k1"}, func(string, func() (*models.Mock, error)) bool {
		mm.stagingEpoch.Add(1)
		return true
	})
	if appDriftErr != nil || appDriftUsed {
		t.Fatalf("RangeAppStartByKeys after epoch drift: got (used=%v, err=%v), want (false, nil)", appDriftUsed, appDriftErr)
	}
}

// TestRangeRecordedSetByKeys_5000OwnCallsLinearVsUnkeyed proves that inside an
// open test with 5,000 own calls, 5,000 RangeRecordedSetByKeys lookups stay
// O(1) per lookup (never scanning v.owned per call) for BOTH disk-backed
// (allOnDisk=true: zero view key index built, live copies resolved via
// lookupLiveMockByName) AND non-disk/view-only (!allOnDisk: per-view key index
// built once via sync.Once), alongside the unkeyed RangeRecordedSet baseline.
func TestRangeRecordedSetByKeys_5000OwnCallsLinearVsUnkeyed(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m != nil && len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 {
			return []string{m.Spec.GenericRequests[0].Message[0].Data}
		}
		return nil
	}))
	diskListed(t, models.GENERIC)

	const numOwn = 5_000
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	owned := make([]*models.Mock, numOwn)
	for i := 0; i < numOwn; i++ {
		mk := makeDiskGenericMock(
			fmt.Sprintf("own-%05d", i),
			fmt.Sprintf("GET /api/v1/item/%05d", i),
			fmt.Sprintf(`{"id":%d}`, i),
			t0.Add(time.Duration(i)*time.Millisecond),
		)
		mk.TestModeInfo.Lifetime = models.LifetimePerTest
		owned[i] = mk
	}

	t.Run("disk_backed_allOnDisk", func(t *testing.T) {
		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		defer func() { _ = disk.Close() }()
		for _, mk := range owned {
			if err := disk.Add(mk); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, true)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("T-5k", owned)

		keyedStart := time.Now()
		for i := 0; i < numOwn; i++ {
			wantName := owned[i].Name
			key := fmt.Sprintf("GET /api/v1/item/%05d", i)
			found := ""
			used, rerr := integrations.RangeRecordedSetByKeys(mm, models.GENERIC, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr != nil || mk == nil {
					t.Fatalf("load(%s): %v", name, lerr)
				}
				found = mk.Name
				return false
			})
			if rerr != nil || !used || found != wantName {
				t.Fatalf("lookup %d: used=%v err=%v found=%q want=%q", i, used, rerr, found, wantName)
			}
		}
		keyedElapsed := time.Since(keyedStart)

		// Compare against a 20-call sample of unkeyed RangeRecordedSet (extrapolated to 5,000).
		const sampleN = 20
		unkeyedStart := time.Now()
		for i := 0; i < sampleN; i++ {
			wantName := owned[numOwn-1-i].Name
			found := ""
			whole, rerr := integrations.RangeRecordedSet(mm, models.GENERIC, func(name string, load func() (*models.Mock, error)) bool {
				if name != wantName {
					return true
				}
				mk, lerr := load()
				if lerr != nil || mk == nil {
					t.Fatalf("unkeyed load(%s): %v", name, lerr)
				}
				found = mk.Name
				return false
			})
			if rerr != nil || !whole || found != wantName {
				t.Fatalf("unkeyed sample %d: whole=%v err=%v found=%q", i, whole, rerr, found)
			}
		}
		unkeyedSampleElapsed := time.Since(unkeyedStart)
		unkeyedEst5000 := unkeyedSampleElapsed * (numOwn / sampleN)

		// Confirm allOnDisk=true built ZERO ownedKeyByKind on exactView.
		if v := mm.exact.view.Load(); v != nil && v.ownedKeyByKind != nil {
			t.Fatalf("expected allOnDisk=true to build no view ownedKeyByKind index")
		}
		t.Logf("5000 own calls (allOnDisk=true): 5000 keyed=%v vs unkeyed_est_5000=%v (sample20=%v)",
			keyedElapsed, unkeyedEst5000, unkeyedSampleElapsed)
	})

	t.Run("view_only_not_on_disk_indexed_once", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		// Empty source with allOnDisk=false: all 5,000 own recordings live ONLY in v.owned.
		mm.SetAppStartRecordingSource(func(models.Kind, []string, func(string, func() (*models.Mock, error)) bool) error {
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("T-5k-view-only", owned)

		keyedStart := time.Now()
		for i := 0; i < numOwn; i++ {
			wantName := owned[i].Name
			key := fmt.Sprintf("GET /api/v1/item/%05d", i)
			found := ""
			used, rerr := integrations.RangeRecordedSetByKeys(mm, models.GENERIC, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				if lerr != nil || mk == nil {
					t.Fatalf("load(%s): %v", name, lerr)
				}
				found = mk.Name
				return false
			})
			if rerr != nil || !used || found != wantName {
				t.Fatalf("view-only lookup %d: used=%v err=%v found=%q want=%q", i, used, rerr, found, wantName)
			}
		}
		keyedElapsed := time.Since(keyedStart)
		if v := mm.exact.view.Load(); v == nil || v.ownedKeyByKind == nil || v.ownedKeyByKind[models.GENERIC] == nil {
			t.Fatalf("expected !allOnDisk to build per-view ownedKeyByKind once")
		}
		t.Logf("5000 own calls (view-only, !allOnDisk): 5000 keyed=%v", keyedElapsed)
	})
}

type claimThenDriftWrapper struct {
	*MockManager
	drifted bool
}

func (w *claimThenDriftWrapper) RangeAppStartByKeys(_ integrations.MockMemDb, kind models.Kind, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return w.MockManager.rangeAppStartByKeys(kind, keys, visit)
}
func (w *claimThenDriftWrapper) RangeRecordedSet(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return w.MockManager.RangeRecordedSet(kind, visit)
}
func (w *claimThenDriftWrapper) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	claimed, firstUse, refused = w.MockManager.ClaimAppStartDiskMock(mk, unusedOnly)
	if claimed && !w.drifted {
		w.drifted = true
		// Advance stagingEpoch right after r1 is claimed so RangeAppStartByKeys's
		// post-walk drift check returns usedIndex=false.
		w.MockManager.stagingEpoch.Add(1)
	}
	return claimed, firstUse, refused
}

// TestFindExactAppStartDiskMock_NoFallbackWalkAfterClaimedHitOnEpochDrift
// proves that when stagingEpoch advances right after a write recording r1 is
// claimed, FindExactAppStartDiskMock returns r1 directly and NEVER runs a
// fallback RangeRecordedSet walk that could claim a second recording r2.
func TestFindExactAppStartDiskMock_NoFallbackWalkAfterClaimedHitOnEpochDrift(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m != nil && len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 {
			return []string{m.Spec.GenericRequests[0].Message[0].Data}
		}
		return nil
	}))
	diskListed(t, models.GENERIC)

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	r1 := makeDiskGenericMock("write-r1", "POST /api/init", `{"n":1}`, t0)
	r1.TestModeInfo.Lifetime = models.LifetimeSession
	r2 := makeDiskGenericMock("write-r2", "POST /api/init", `{"n":2}`, t0.Add(time.Second))
	r2.TestModeInfo.Lifetime = models.LifetimeSession

	disk, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = disk.Close() }()
	for _, mk := range []*models.Mock{r1, r2} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	var unkeyedWalks int
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(5 * time.Second))
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) error {
		unkeyedWalks++
		return disk.RangeKind(kind, visit)
	})
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, []*models.Mock{r1, r2}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"write-r1", "write-r2"})

	wrap := &claimThenDriftWrapper{MockManager: mm}
	hit, ferr := integrations.FindExactAppStartDiskMock(wrap, integrations.AppStartDiskLookup{
		Kind:   models.GENERIC,
		Keys:   []string{"POST /api/init"},
		IsRead: false,
		Equal:  func(*models.Mock) bool { return true },
	})
	if ferr != nil {
		t.Fatalf("FindExactAppStartDiskMock: %v", ferr)
	}
	if hit == nil || hit.Name != "write-r1" {
		t.Fatalf("got hit=%v, want write-r1", hit)
	}
	if !wrap.drifted {
		t.Fatal("expected epoch drift to fire right after claim")
	}
	if unkeyedWalks != 0 {
		t.Fatalf("expected 0 unkeyed fallback walks after claimedHit, got %d", unkeyedWalks)
	}
	if mm.MockSpent("write-r2") {
		t.Fatalf("write-r2 must NOT be claimed when write-r1 was already claimed before epoch drift")
	}
}

// lateStartupWrapper simulates a call marked before test 1 (BeforeFirstTest ==
// true, OutsideTestView == true) whose RangeAppStartByKeys runs right after
// test 1's view is installed on the underlying MockManager.
type lateStartupWrapper struct {
	*MockManager
	bootRound integrations.CallRound
}

func (l *lateStartupWrapper) OutsideTestView() bool { return true }
func (l *lateStartupWrapper) MarkCallRound() integrations.CallRound {
	return l.bootRound
}
func (l *lateStartupWrapper) RangeAppStartByKeys(_ integrations.MockMemDb, kind models.Kind, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return l.MockManager.rangeAppStartByKeys(kind, keys, visit)
}
func (l *lateStartupWrapper) RangeRecordedSet(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	return l.MockManager.RangeRecordedSet(kind, visit)
}

// TestFindExactAppStartDiskMock_LateStartupCallReturnsNilWithNoWalkOrWarning
// proves that a late start-up call (marked before test 1, looked up after test
// 1's view is installed) returns (nil, nil) directly with zero unkeyed
// RangeRecordedSet decodes and zero warnings.
func TestFindExactAppStartDiskMock_LateStartupCallReturnsNilWithNoWalkOrWarning(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m != nil && len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 {
			return []string{m.Spec.GenericRequests[0].Message[0].Data}
		}
		return nil
	}))
	diskListed(t, models.GENERIC)

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	bootMock := makeDiskGenericMock("boot-1", "GET /api/boot", `{"ok":true}`, t0)
	bootMock.TestModeInfo.Lifetime = models.LifetimeSession
	ownMock := makeDiskGenericMock("t1-own", "GET /api/t1", `{"t":1}`, t0.Add(10*time.Second))
	ownMock.TestModeInfo.Lifetime = models.LifetimePerTest

	disk, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = disk.Close() }()
	for _, mk := range []*models.Mock{bootMock, ownMock} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	var unkeyedWalks int
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)

	mm := NewMockManager(nil, nil, logger)
	defer mm.Close()
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(5 * time.Second))
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(string, func() (*models.Mock, error)) bool) error {
		unkeyedWalks++
		return disk.RangeKind(kind, visit)
	})
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SetMocksWithWindow(nil, []*models.Mock{bootMock}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-1"})
	// Capture the call round while still at app start, then open Test 1 before
	// the lookup executes.
	bootRound := mm.MarkCallRound()
	mm.ServeExactTest("T1", []*models.Mock{ownMock})

	hit, ferr := integrations.FindExactAppStartDiskMock(&lateStartupWrapper{MockManager: mm, bootRound: bootRound}, integrations.AppStartDiskLookup{
		Kind:   models.GENERIC,
		Keys:   []string{"GET /api/boot"},
		IsRead: true,
		Logger: logger,
		Equal:  func(*models.Mock) bool { return true },
	})
	if ferr != nil || hit != nil {
		t.Fatalf("late start-up call: got (%v, %v), want (nil, nil)", hit, ferr)
	}
	if unkeyedWalks != 0 {
		t.Fatalf("late start-up call ran %d unkeyed RangeRecordedSet walks, want 0", unkeyedWalks)
	}
	if logs.Len() != 0 {
		t.Fatalf("late start-up call emitted %d warnings, want 0: %v", logs.Len(), logs.All())
	}
}
