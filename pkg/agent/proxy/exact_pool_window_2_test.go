package proxy

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTestDiskWithPool(t *testing.T, mocks []*models.Mock) *DiskMocks {
	t.Helper()
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, mk := range mocks {
		require.NoError(t, disk.Add(mk))
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()
	return disk
}

func testHTTPWindowKey(t *testing.T, method, path string, ts time.Time) string {
	t.Helper()
	ks, _, _ := integrations.ExtractWindowKeys(makeTestPoolHTTPMock("probe", method, path, "", ts))
	require.NotEmpty(t, ks)
	return ks[0]
}

// TestExactPoolWindow_CallDuringStagingDoesNotLoseKey verifies that a
// background poll calling EnsureWindowCohort while a BaseTime staging (fresh
// set 2 or unfenced re-stage) is in progress never marks the key complete
// against the outgoing startup tree and drops its recordings for the new set.
func TestExactPoolWindow_CallDuringStagingDoesNotLoseKey(t *testing.T) {
	registerTestHTTPExtractor(t)
	const keyPath = "/poll/config"

	runMode := func(t *testing.T, fenced bool, freshWindow bool) {
		t0 := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
		winKey := testHTTPWindowKey(t, "GET", keyPath, t0)

		// Set 1 eager startup mocks (enough to widen the staging window).
		eagerMocks := make([]*models.Mock, 0, 400)
		for i := 0; i < 400; i++ {
			eagerMocks = append(eagerMocks, makeTestPoolHTTPMock(
				fmt.Sprintf("eager-%04d", i), "GET", fmt.Sprintf("/eager/%d", i),
				strings.Repeat("e", 256), t0.Add(time.Duration(i)*time.Millisecond),
			))
		}
		set1Poll := makeTestPoolHTTPMock("poll-key-mock", "GET", keyPath, "set1", t0.Add(time.Second))
		set2Poll := makeTestPoolHTTPMock("poll-key-mock", "GET", keyPath, "set2", t0.Add(2*time.Second))

		disk1 := buildTestDiskWithPool(t, []*models.Mock{set1Poll})
		disk2 := buildTestDiskWithPool(t, []*models.Mock{set2Poll})

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		// Stage set 1 first so m.startup holds set 1's tree.
		pw1, err := NewExactPoolWindow(disk1, 32<<20, []string{set1Poll.Name}, false, time.Time{}, zap.NewNop())
		require.NoError(t, err)
		mm.SetExactPoolWindow(pw1)
		mm.ServeExactPool(models.PoolKeyNone, []string{set1Poll.Name})
		mm.SetMocksWithWindow(eagerMocks, nil, models.BaseTime, time.Now().Add(time.Hour))

		// Repeatedly restage while concurrent pollers hammer EnsureWindowCohort
		// for winKey so a poll inevitably lands between window attach and
		// publishStartupLocked.
		for iter := 0; iter < 8; iter++ {
			var targetName string
			if freshWindow {
				if fenced {
					mm.ArmSetFence()
				}
				mm.ResetForReplaySession()
				pw2, pwErr := NewExactPoolWindow(disk2, 32<<20, []string{set2Poll.Name}, false, time.Time{}, zap.NewNop())
				require.NoError(t, pwErr)
				mm.SetExactPoolWindow(pw2)
				targetName = set2Poll.Name
			} else {
				targetName = set1Poll.Name
			}
			mm.ServeExactPool(models.PoolKeyNone, []string{targetName})

			var stop atomic.Bool
			var wg sync.WaitGroup
			for g := 0; g < 2; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for !stop.Load() {
						_ = integrations.EnsureWindowCohort(mm, models.HTTP, winKey)
					}
				}()
			}

			mm.SetMocksWithWindow(eagerMocks, nil, models.BaseTime, time.Now().Add(time.Hour))
			stop.Store(true)
			wg.Wait()

			// After staging completes, a fresh EnsureWindowCohort + pool read
			// MUST find targetName; it must never be stuck in completeKeys with
			// an empty startup tree.
			require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))
			pool, _, ok := mm.OutsideTestPool(models.HTTP)
			require.True(t, ok, "iter %d: OutsideTestPool must succeed", iter)
			found := false
			for _, mk := range pool {
				if mk != nil && mk.Name == targetName {
					found = true
					break
				}
			}
			require.True(t, found, "iter %d (fenced=%v freshWindow=%v): %s lost from startup tree after concurrent EnsureWindowCohort during staging", iter, fenced, freshWindow, targetName)
		}
	}

	t.Run("fresh_set_fenced", func(t *testing.T) { runMode(t, true, true) })
	t.Run("fresh_set_unfenced", func(t *testing.T) { runMode(t, false, true) })
	t.Run("same_window_unfenced_restage", func(t *testing.T) { runMode(t, false, false) })
}

// TestExactPoolWindow_PreSendPhaseLoadsAndServesPoolKey verifies that a
// background call arriving while an open test is in pre-send mode loads its
// outside-pool key against preSendPool (the view the call reads) instead of
// skipping it against the open test's raw view.
func TestExactPoolWindow_PreSendPhaseLoadsAndServesPoolKey(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)

	ownMock := makeTestPoolHTTPMock("own-t2", "GET", "/test2", "", t0.Add(time.Second))
	poolMockDirect := makeTestPoolHTTPMock("pool-presend-direct", "GET", "/bg/presend-direct", "ok", t0.Add(2*time.Second))
	poolMockHeld := makeTestPoolHTTPMock("pool-presend-held", "GET", "/bg/presend-held", "ok", t0.Add(3*time.Second))

	disk := buildTestDiskWithPool(t, []*models.Mock{ownMock, poolMockDirect, poolMockHeld})
	pw, err := NewExactPoolWindow(disk, 32<<20, []string{poolMockDirect.Name, poolMockHeld.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow([]*models.Mock{ownMock}, nil, models.BaseTime, time.Now().Add(time.Hour))

	// Open test-2 in pre-send mode with no worker/bg/declared mocks, carrying
	// the pause's pool in preSendPool.
	mm.ServeExactTestPreSend("test-2", []*models.Mock{ownMock}, nil, true, nil, []string{poolMockDirect.Name, poolMockHeld.Name})

	// 1. Direct MockManager call in pre-send mode.
	require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, testHTTPWindowKey(t, "GET", "/bg/presend-direct", t0)))
	pool, _, ok := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok, "pre-send direct OutsideTestPool should succeed")
	foundDirect := false
	for _, mk := range pool {
		if mk != nil && mk.Name == poolMockDirect.Name {
			foundDirect = true
			break
		}
	}
	require.True(t, foundDirect, "pre-send direct EnsureWindowCohort must admit %s", poolMockDirect.Name)

	// 2. Call held via MarkCallRound + HoldToRound in pre-send mode.
	held, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
	defer release()
	require.NoError(t, integrations.EnsureWindowCohort(held, models.HTTP, testHTTPWindowKey(t, "GET", "/bg/presend-held", t0)))
	poolHeld, _, okHeld := held.(integrations.OutsideTestPoolReader).OutsideTestPool(models.HTTP)
	require.True(t, okHeld, "pre-send held OutsideTestPool should succeed")
	foundHeld := false
	for _, mk := range poolHeld {
		if mk != nil && mk.Name == poolMockHeld.Name {
			foundHeld = true
			break
		}
	}
	require.True(t, foundHeld, "pre-send held EnsureWindowCohort must admit %s", poolMockHeld.Name)
}

// TestExactPoolWindow_CallMarkedBeforeTestOpenLoadsAfterTestOpen verifies that
// a call marked in a pause view (carrying g.readIn = pauseView) that reaches
// EnsureWindowCohort only after a test has opened still admits and reads the
// pause's outside-pool recording through heldScope (and scopedMockDb wrapping
// heldScope).
func TestExactPoolWindow_CallMarkedBeforeTestOpenLoadsAfterTestOpen(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)

	ownMock := makeTestPoolHTTPMock("own-t3", "GET", "/test3", "", t0.Add(time.Second))
	poolMock1 := makeTestPoolHTTPMock("pool-pause-1", "GET", "/bg/pause-1", "ok", t0.Add(2*time.Second))
	poolMock2 := makeTestPoolHTTPMock("pool-pause-2", "GET", "/bg/pause-2", "ok", t0.Add(3*time.Second))

	disk := buildTestDiskWithPool(t, []*models.Mock{ownMock, poolMock1, poolMock2})
	pw, err := NewExactPoolWindow(disk, 32<<20, []string{poolMock1.Name, poolMock2.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow([]*models.Mock{ownMock}, nil, models.BaseTime, time.Now().Add(time.Hour))

	// Pause view is active when calls 1 and 2 are marked.
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock1.Name, poolMock2.Name})
	call1 := integrations.MarkCallRound(mm)
	held1, rel1 := integrations.HoldToRound(mm, call1)
	defer rel1()

	call2 := integrations.MarkCallRound(mm)
	held2, rel2 := integrations.HoldToRound(mm, call2)
	defer rel2()
	scoped2 := &scopedMockDb{MockMemDb: held2}

	// Now test-3 opens (not pre-send; no worker/bg/declared mocks).
	mm.ServeExactTest("test-3", []*models.Mock{ownMock})

	// Call 1 (direct heldScope) reaches EnsureWindowCohort after test-3 opened.
	require.NoError(t, integrations.EnsureWindowCohort(held1, models.HTTP, testHTTPWindowKey(t, "GET", "/bg/pause-1", t0)))
	pool1, _, ok1 := held1.(integrations.OutsideTestPoolReader).OutsideTestPool(models.HTTP)
	require.True(t, ok1, "call 1 OutsideTestPool in held pause view must succeed")
	found1 := false
	for _, mk := range pool1 {
		if mk != nil && mk.Name == poolMock1.Name {
			found1 = true
			break
		}
	}
	require.True(t, found1, "call marked in pause and ensured after test open must admit %s", poolMock1.Name)

	// Call 2 (scopedMockDb wrapping heldScope) reaches EnsureWindowCohort after test-3 opened.
	require.NoError(t, integrations.EnsureWindowCohort(scoped2, models.HTTP, testHTTPWindowKey(t, "GET", "/bg/pause-2", t0)))
	pool2, _, ok2 := held2.(integrations.OutsideTestPoolReader).OutsideTestPool(models.HTTP)
	require.True(t, ok2, "call 2 OutsideTestPool in held pause view must succeed")
	found2 := false
	for _, mk := range pool2 {
		if mk != nil && mk.Name == poolMock2.Name {
			found2 = true
			break
		}
	}
	require.True(t, found2, "scopedMockDb->heldScope call marked in pause and ensured after test open must admit %s", poolMock2.Name)
}

// TestExactPoolWindow_PreSendAndHeldGiantStream verifies that giant-cohort
// detection and streaming (HasDeferredGiantCohort + StreamWindowOffHeapCohort)
// also honor preSendPool and heldScope.readView() when an open test has no
// worker/background visibility.
func TestExactPoolWindow_PreSendAndHeldGiantStream(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)

	const giantN = giantCohortThreshold + 5
	ownMock := makeTestPoolHTTPMock("own-giant", "GET", "/own-giant", "", t0.Add(time.Second))
	all := make([]*models.Mock, 0, giantN+1)
	all = append(all, ownMock)
	poolNames := make([]string, 0, giantN)
	for i := 0; i < giantN; i++ {
		nm := fmt.Sprintf("giant-pool-%04d", i)
		all = append(all, makeTestPoolHTTPMock(nm, "GET", "/bg/giant", "g", t0.Add(time.Duration(i+2)*time.Millisecond)))
		poolNames = append(poolNames, nm)
	}

	disk := buildTestDiskWithPool(t, all)
	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow([]*models.Mock{ownMock}, nil, models.BaseTime, time.Now().Add(time.Hour))

	giantKey := testHTTPWindowKey(t, "GET", "/bg/giant", t0)

	// Mark a call in pause view, then open a test (non-pre-send).
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	heldPause, relPause := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
	defer relPause()
	mm.ServeExactTest("test-giant-1", []*models.Mock{ownMock})

	require.NoError(t, integrations.EnsureWindowCohort(heldPause, models.HTTP, giantKey))
	require.True(t, integrations.HasDeferredGiantCohort(heldPause, models.HTTP, giantKey),
		"held pause call must see deferred giant cohort after test open")
	streamedHeld := 0
	require.NoError(t, integrations.StreamWindowOffHeapCohort(heldPause, models.HTTP, []string{giantKey}, 512, func(chunk []*models.Mock) bool {
		streamedHeld += len(chunk)
		return true
	}))
	require.Equal(t, giantN, streamedHeld, "held pause call must stream all %d giant-cohort mocks", giantN)

	// Now open a test in pre-send mode and verify direct MockManager sees and
	// streams the giant cohort via preSendPool.
	mm.ServeExactTestPreSend("test-giant-2", []*models.Mock{ownMock}, nil, true, nil, poolNames)
	require.True(t, integrations.HasDeferredGiantCohort(mm, models.HTTP, giantKey),
		"pre-send direct MockManager must see deferred giant cohort")
	streamedPre := 0
	require.NoError(t, integrations.StreamWindowOffHeapCohort(mm, models.HTTP, []string{giantKey}, 512, func(chunk []*models.Mock) bool {
		streamedPre += len(chunk)
		return true
	}))
	require.Equal(t, giantN, streamedPre, "pre-send direct MockManager must stream all %d giant-cohort mocks", giantN)
}

// TestExactPoolWindow_HookBetweenAttachAndPublishStartup deterministically
// invokes EnsureWindowCohort right before publishStartupLocked (during both a
// fresh set attach and an unfenced restage) and verifies that the key is never
// marked complete against the outgoing startup tree.
func TestExactPoolWindow_HookBetweenAttachAndPublishStartup(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	const keyPath = "/hook/poll"
	winKey := testHTTPWindowKey(t, "GET", keyPath, t0)

	poll1 := makeTestPoolHTTPMock("hook-poll-mock", "GET", keyPath, "set1", t0.Add(time.Second))
	poll2 := makeTestPoolHTTPMock("hook-poll-mock", "GET", keyPath, "set2", t0.Add(2*time.Second))
	disk1 := buildTestDiskWithPool(t, []*models.Mock{poll1})
	disk2 := buildTestDiskWithPool(t, []*models.Mock{poll2})

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	pw1, err := NewExactPoolWindow(disk1, 32<<20, []string{poll1.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)
	mm.SetExactPoolWindow(pw1)
	mm.ServeExactPool(models.PoolKeyNone, []string{poll1.Name})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))
	require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))

	// Stage set 2 with a deterministic hook firing right before
	// publishStartupLocked that attempts to load winKey.
	pw2, err := NewExactPoolWindow(disk2, 32<<20, []string{poll2.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)
	mm.ArmSetFence()
	mm.ResetForReplaySession()
	mm.SetExactPoolWindow(pw2)
	mm.ServeExactPool(models.PoolKeyNone, []string{poll2.Name})
	hookRan := false
	mm.beforePublishStartupHook = func() {
		hookRan = true
		require.False(t, pw2.published.Load(), "window must remain unpublished until publishStartupLocked")
		require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))
	}
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))
	mm.beforePublishStartupHook = nil
	require.True(t, hookRan)

	require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))
	pool, _, ok := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok)
	found := false
	for _, mk := range pool {
		if mk != nil && mk.Name == poll2.Name && mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == "set2" {
			found = true
			break
		}
	}
	require.True(t, found, "set 2 recording must be admitted after hook-triggered EnsureWindowCohort during staging")

	// Unfenced restage of the already-published pw2 with the same hook.
	hookRan = false
	mm.beforePublishStartupHook = func() {
		hookRan = true
		require.False(t, pw2.published.Load(), "window must be unpublished during unfenced restage rebuild")
		require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))
	}
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))
	mm.beforePublishStartupHook = nil
	require.True(t, hookRan)

	require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))
	pool2, _, ok2 := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok2)
	found2 := false
	for _, mk := range pool2 {
		if mk != nil && mk.Name == poll2.Name {
			found2 = true
			break
		}
	}
	require.True(t, found2, "restaged recording must be re-admitted after hook-triggered EnsureWindowCohort")
}

// TestExactPoolWindow_CallWaitingOnResetAdmittedStillLoadsCohort verifies that
// a call beginning while ResetAdmitted holds w.mu waits for the reset to finish
// and then loads its outside-pool cohort cleanly instead of returning nil on a
// pre-lock publishGen mismatch.
func TestExactPoolWindow_CallWaitingOnResetAdmittedStillLoadsCohort(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)

	pollMock := makeTestPoolHTTPMock("reset-wait-mock", "GET", "/reset/config", "ok", t0.Add(time.Second))
	disk := buildTestDiskWithPool(t, []*models.Mock{pollMock})
	pw, err := NewExactPoolWindow(disk, 32<<20, []string{pollMock.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{pollMock.Name})

	winKey := testHTTPWindowKey(t, "GET", "/reset/config", t0)
	require.NoError(t, integrations.EnsureWindowCohort(mm, models.HTTP, winKey))

	inReset := make(chan struct{})
	releaseReset := make(chan struct{})
	pw.beforeResetAdmittedBumpLockedHook = func() {
		close(inReset)
		<-releaseReset
	}

	resetDone := make(chan struct{})
	go func() {
		defer close(resetDone)
		mm.ResetExactPoolWindowForKeptLearning()
	}()
	<-inReset

	callDone := make(chan error, 1)
	go func() {
		end := integrations.BeginWindowCall(mm)
		defer end()
		callDone <- integrations.EnsureWindowCohort(mm, models.HTTP, winKey)
	}()

	// Wait briefly until the concurrent call enters BeginWindowCall (inFlight==1)
	// and blocks on w.mu before releasing ResetAdmitted.
	require.Eventually(t, func() bool {
		return pw.InFlight() == 1
	}, 2*time.Second, time.Millisecond)
	time.Sleep(15 * time.Millisecond)

	close(releaseReset)
	<-resetDone
	pw.beforeResetAdmittedBumpLockedHook = nil

	require.NoError(t, <-callDone)
	pool, _, ok := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok)
	found := false
	for _, mk := range pool {
		if mk != nil && mk.Name == pollMock.Name {
			found = true
			break
		}
	}
	require.True(t, found, "call waiting on ResetAdmitted must still load %s into OutsideTestPool", pollMock.Name)
}

// TestExactPoolWindow_RevisionBumpedBeforeKeyMarkedComplete verifies that
// EnsureCohortIn bumps OutsidePoolRevision before marking completeKeys (while
// w.mu is still held), so a second concurrent caller that observes the key as
// complete is guaranteed to observe revAfter > revBefore.
func TestExactPoolWindow_RevisionBumpedBeforeKeyMarkedComplete(t *testing.T) {
	registerTestHTTPExtractor(t)
	t0 := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	pollMock := makeTestPoolHTTPMock("rev-order-mock", "GET", "/rev/order", "ok", t0.Add(time.Second))
	disk := buildTestDiskWithPool(t, []*models.Mock{pollMock})

	pw, err := NewExactPoolWindow(disk, 32<<20, []string{pollMock.Name}, false, time.Time{}, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{pollMock.Name})

	winKey := testHTTPWindowKey(t, "GET", "/rev/order", t0)
	for round := 0; round < 50; round++ {
		pw.ResetAdmitted(mm)
		revBefore := mm.OutsidePoolRevision(models.HTTP)
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if e := integrations.EnsureWindowCohort(mm, models.HTTP, winKey); e != nil {
					errs <- e
					return
				}
				if revAfter := mm.OutsidePoolRevision(models.HTTP); revAfter == revBefore {
					errs <- fmt.Errorf("EnsureWindowCohort returned with unchanged revision %d after admitting %s", revAfter, pollMock.Name)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatalf("round %d: %v", round, e)
		}
	}
}
