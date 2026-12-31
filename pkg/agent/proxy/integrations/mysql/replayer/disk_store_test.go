package replayer_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// openTestAfterHoldDB wraps a *proxy.MockManager so that HoldToRound creates
// the real heldScope in the pause view and then immediately runs onAfterHold
// (opening the next test) before matchCommand proceeds to giant-cohort
// detection and partitioned streaming.
type openTestAfterHoldDB struct {
	*proxy.MockManager
	fired       atomic.Bool
	onAfterHold func()
}

func (w *openTestAfterHoldDB) BaseMockDb() integrations.MockMemDb { return w.MockManager }

func (w *openTestAfterHoldDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	h, restaged := w.MockManager.HoldToRound(call)
	if w.onAfterHold != nil && w.fired.CompareAndSwap(false, true) {
		w.onAfterHold()
	}
	return h, restaged
}

// TestMySQLDiskStore_JOIN1_HeldPauseGiantStreamWhileNextTestOpens verifies that
// when a MySQL statement has >4,096 off-heap recordings (6,000 polls), a call
// held in the pause while the next test opens (and a call in pre-send mode
// while the next test is announced) streams through the call's readView rather
// than MockManager's raw open-test exactView, and that phase-2 deferred
// streaming aborts if setGen/publishGen changes between phase 1 and phase 2.
func TestMySQLDiskStore_JOIN1_HeldPauseGiantStreamWhileNextTestOpens(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recBase.Add(24 * time.Hour)

	const totalPolls = 6000
	pool := make([]*models.Mock, 0, totalPolls)
	for i := 1; i <= totalPolls; i++ {
		sqlText := fmt.Sprintf("SELECT val FROM poll_queue WHERE id = %d", i)
		pool = append(pool, mkDiskStoreQueryMock(
			fmt.Sprintf("poll-%04d", i), "shop", sqlText, fmt.Sprintf("poll-%04d", i),
			recBase.Add(time.Duration(i)*time.Millisecond),
		))
	}

	const targetSQL = "SELECT val FROM poll_queue WHERE id = 5999"
	const wantPayload = "poll-5999"
	ownMock := mkDiskStoreQueryMock("t2-own", "shop", "SELECT val FROM own_tbl WHERE id = 1", "t2-own", recBase.Add(2*time.Hour+time.Second))
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	// Extract window keys from an unrecorded id so EnsureWindowCohort does not
	// eagerly load any single exact-match mock into resident memory; all 6,000
	// polls stay off-heap under the masked giant cohort key.
	probeMock := mkDiskStoreQueryMock("probe", "shop", "SELECT val FROM poll_queue WHERE id = 999999", "probe", recBase)
	winKeys, _, _ := integrations.ExtractWindowKeys(probeMock)
	if len(winKeys) == 0 {
		t.Fatal("precondition: expected non-empty MySQL window keys")
	}

	t.Run("held_pause_6000_partitioned_stream_while_next_test_opens", func(t *testing.T) {
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)

		// Mark and hold the call in gap1 (pause view, pool without worker scope)
		// BEFORE opening test t2.
		heldDisk, _ := integrations.HoldToRound(pair.diskMM, integrations.MarkCallRound(pair.diskMM))
		pair.diskMM.ServeExactTest("t2", []*models.Mock{ownMock.DeepCopy()})

		if err := integrations.EnsureWindowCohort(heldDisk, models.MySQL, winKeys...); err != nil {
			t.Fatalf("EnsureWindowCohort: %v", err)
		}
		if !integrations.HasDeferredGiantCohort(heldDisk, models.MySQL, winKeys...) {
			t.Fatal("precondition: held pause call must see deferred giant cohort for 6,000 MySQL polls")
		}

		streamed := 0
		sawTarget := false
		err := integrations.StreamWindowOffHeapCohortPartitioned(
			heldDisk, models.MySQL, winKeys, 512,
			nil,
			func(chunk []*models.Mock) bool {
				streamed += len(chunk)
				for _, m := range chunk {
					if m != nil && m.Name == wantPayload {
						sawTarget = true
					}
				}
				return true
			},
			nil,
			nil,
		)
		if err != nil {
			t.Fatalf("StreamWindowOffHeapCohortPartitioned: %v", err)
		}
		if streamed != totalPolls || !sawTarget {
			t.Fatalf("JOIN-1: heldScope partitioned stream yielded %d/%d mocks (sawTarget=%v); fell through to open test view",
				streamed, totalPolls, sawTarget)
		}
	})

	t.Run("presend_6000_mysql_match_while_test_announced", func(t *testing.T) {
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)

		// Open t2 in pre-send mode (test announced, request not yet sent):
		// activeReadView() is preSendPool while raw exactView() is t2.
		pair.memMM.ServeExactTestPreSend("t2", []*models.Mock{ownMock.DeepCopy()}, nil, true, nil, pair.poolNames)
		pair.diskMM.ServeExactTestPreSend("t2", []*models.Mock{ownMock.DeepCopy()}, nil, true, nil, pair.poolNames)

		req := mkDiskStoreQueryReq(targetSQL)
		mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, pair.memMM, dc)
		if mErr != nil || !mOK || mResp == nil || mResp.Payload != wantPayload {
			t.Fatalf("memory pre-send baseline failed: ok=%v resp=%v miss=%s err=%v", mOK, mResp, mMiss, mErr)
		}
		dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, pair.diskMM, dc)
		if dErr != nil || !dOK || dResp == nil || dResp.Payload != wantPayload {
			t.Fatalf("JOIN-1: disk pre-send 6,000-poll match failed: ok=%v resp=%v miss=%s err=%v want=%q",
				dOK, dResp, dMiss, dErr, wantPayload)
		}
	})

	t.Run("reached_worker_6000_pause_held_while_next_test_opens", func(t *testing.T) {
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)
		pair.diskMM.ServeExactWorker(pair.poolNames)
		pair.memMM.ServeExactWorker(pair.poolNames)

		memWrap := &openTestAfterHoldDB{
			MockManager: pair.memMM,
			onAfterHold: func() { pair.memMM.ServeExactTest("t2", []*models.Mock{ownMock.DeepCopy()}) },
		}
		diskWrap := &openTestAfterHoldDB{
			MockManager: pair.diskMM,
			onAfterHold: func() { pair.diskMM.ServeExactTest("t2", []*models.Mock{ownMock.DeepCopy()}) },
		}

		req := mkDiskStoreQueryReq(targetSQL)
		mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, memWrap, dc)
		if mErr != nil || !mOK || mResp == nil || mResp.Payload != wantPayload {
			t.Fatalf("memory worker baseline failed: ok=%v resp=%v miss=%s err=%v", mOK, mResp, mMiss, mErr)
		}
		dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, diskWrap, dc)
		if dErr != nil || !dOK || dResp == nil || dResp.Payload != wantPayload {
			t.Fatalf("disk worker held-pause giant stream failed: ok=%v resp=%v miss=%s err=%v want=%q",
				dOK, dResp, dMiss, dErr, wantPayload)
		}
	})

	t.Run("phase2_generation_change_stops_stale_deferred_stream", func(t *testing.T) {
		pair := setupMySQLDiskVsMemoryBetweenTests(t, recBase, liveAt, pool)

		primarySeen := 0
		deferredSeen := 0
		err := integrations.StreamWindowOffHeapCohortPartitioned(
			pair.diskMM, models.MySQL, winKeys, 512,
			func(name string) bool { return true },
			func(chunk []*models.Mock) bool {
				primarySeen += len(chunk)
				return true
			},
			func() bool {
				// Simulate a set restage / learned-state reset between phase 1
				// and phase 2 (bumps setGen and publishGen).
				pair.pw.ResetAdmitted(pair.diskMM)
				pair.diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(3*time.Hour))
				return true
			},
			func(chunk []*models.Mock) bool {
				deferredSeen += len(chunk)
				return true
			},
		)
		if err != nil {
			t.Fatalf("StreamWindowOffHeapCohortPartitioned returned unexpected error: %v", err)
		}
		if primarySeen != 0 {
			t.Fatalf("precondition: expected 0 primary mocks when all deferred, got %d", primarySeen)
		}
		if deferredSeen != 0 {
			t.Fatalf("JOIN-2: phase 2 yielded %d stale deferred mocks after generation change between phase 1 and phase 2; want 0", deferredSeen)
		}
	})
}
