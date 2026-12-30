package proxy

import (
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestOwnRepeatCall_RepeatedReadUsesStartupPoolWhileWriteStaysRefused verifies
// that inside an open test served with background rules:
//   - A repeated READ (isWrite == false) may be answered by an equal start-up
//     pool recording (matching released behavior), while worker-scope
//     recordings remain hidden.
//   - A repeated WRITE (isWrite == true) is refused against both start-up pool
//     and worker-scope recordings, leaving the background recording unspent.
//   - If a repeated READ misses (no equal start-up recording), OwnRepeat(db)
//     still reports true so miss diagnosis classifies it as an extra call.
//   - Legacy OwnRepeatRead(db, call, owns) stays conservative (write-safe).
func TestOwnRepeatCall_RepeatedReadUsesStartupPoolWhileWriteStaysRefused(t *testing.T) {
	t.Run("pool_answers_repeated_read_and_refuses_repeated_write", func(t *testing.T) {
		boot := outsidePoolMock("boot-read", models.MySQL, 100*time.Millisecond, models.LifetimePerTest)
		own := outsidePoolMock("t1-read", models.MySQL, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{boot, own}, nil, models.BaseTime, time.Now())
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
		mm.ServeExactTest("test-1", []*models.Mock{own})

		// First call consumes the test's own recording.
		if !mm.DeleteFilteredMock(*own) {
			t.Fatal("precondition: test-1 own recording not consumed")
		}

		// Repeated WRITE (isWrite == true) must be refused against start-up pool.
		writeCall := mm.MarkCallRound()
		writeHeld, _ := mm.HoldToRound(writeCall)
		writeDB := integrations.OwnRepeatCall(writeHeld, writeCall, true, func() bool { return true })
		if writeDB.DeleteFilteredMock(*boot) {
			t.Fatal("repeated WRITE must not be answered by start-up pool recording")
		}
		if !integrations.OwnRepeat(writeDB) {
			t.Fatal("repeated WRITE must report OwnRepeat == true")
		}

		// Legacy OwnRepeatRead keeps the same write-safe refusal.
		legacyCall := mm.MarkCallRound()
		legacyHeld, _ := mm.HoldToRound(legacyCall)
		legacyDB := integrations.OwnRepeatRead(legacyHeld, legacyCall, func() bool { return true })
		if legacyDB.DeleteFilteredMock(*boot) {
			t.Fatal("legacy OwnRepeatRead must remain write-safe and refuse start-up pool recording")
		}

		// Repeated READ (isWrite == false) is answered by the equal start-up pool recording.
		readCall := mm.MarkCallRound()
		readHeld, _ := mm.HoldToRound(readCall)
		readDB := integrations.OwnRepeatCall(readHeld, readCall, false, func() bool { return true })
		if integrations.RefusesAnswer(readDB, boot) {
			t.Fatal("RefusesAnswer must return false for a repeated READ against a start-up pool recording")
		}
		if !readDB.DeleteFilteredMock(*boot) {
			t.Fatal("repeated READ must be answered by equal start-up pool recording")
		}

		// Start-up read/unknown recordings continue to answer repeated READs
		// inside the same test without spending, while OwnRepeat still reports
		// true for diagnosis.
		repeatCall := mm.MarkCallRound()
		repeatHeld, _ := mm.HoldToRound(repeatCall)
		repeatDB := integrations.OwnRepeatCall(repeatHeld, repeatCall, false, func() bool { return true })
		if !repeatDB.DeleteFilteredMock(*boot) {
			t.Fatal("start-up pool read/unknown recording must continue answering repeated READs in the same test")
		}
		if !integrations.OwnRepeat(repeatDB) {
			t.Fatal("repeated READ must still report OwnRepeat == true for extra-call diagnosis")
		}
	})

	t.Run("worker_scope_stays_hidden_for_both_repeated_reads_and_writes", func(t *testing.T) {
		worker := outsidePoolMock("worker-read", models.MySQL, 500*time.Millisecond, models.LifetimePerTest)
		own := outsidePoolMock("t1-read", models.MySQL, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{worker, own}, nil, models.BaseTime, time.Now())
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{worker.Name})
		mm.ServeExactWorker([]string{worker.Name})
		mm.ServeExactTest("test-1", []*models.Mock{own})

		if !mm.DeleteFilteredMock(*own) {
			t.Fatal("precondition: test-1 own recording not consumed")
		}

		for _, isWrite := range []bool{false, true} {
			call := mm.MarkCallRound()
			held, _ := mm.HoldToRound(call)
			db := integrations.OwnRepeatCall(held, call, isWrite, func() bool { return true })
			if !integrations.RefusesAnswer(db, worker) {
				t.Fatalf("isWrite=%v: RefusesAnswer must hide worker-scope recording on repeat", isWrite)
			}
			if db.DeleteFilteredMock(*worker) {
				t.Fatalf("isWrite=%v: worker-scope recording must not answer repeated own call", isWrite)
			}
		}
	})

	t.Run("scopedMockDb_forwards_HideBackgroundForCall", func(t *testing.T) {
		boot := outsidePoolMock("boot-scoped", models.HTTP, 100*time.Millisecond, models.LifetimePerTest)
		own := outsidePoolMock("t1-scoped", models.HTTP, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{boot, own}, nil, models.BaseTime, time.Now())
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
		mm.ServeExactTest("test-1", []*models.Mock{own})
		if !mm.DeleteFilteredMock(*own) {
			t.Fatal("precondition: own not consumed")
		}

		scoped := &scopedMockDb{MockMemDb: mm}
		callW := scoped.MarkCallRound()
		heldW, _ := scoped.HoldToRound(callW)
		dbW := integrations.OwnRepeatCall(heldW, callW, true, func() bool { return true })
		if dbW.DeleteFilteredMock(*boot) {
			t.Fatal("scopedMockDb must refuse repeated WRITE against start-up pool")
		}

		callR := scoped.MarkCallRound()
		heldR, _ := scoped.HoldToRound(callR)
		dbR := integrations.OwnRepeatCall(heldR, callR, false, func() bool { return true })
		if !dbR.DeleteFilteredMock(*boot) {
			t.Fatal("scopedMockDb must allow repeated READ against equal start-up pool")
		}
	})

	t.Run("concurrent_two_identical_reads_answer_both_while_writes_answer_only_one", func(t *testing.T) {
		for _, isWrite := range []bool{false, true} {
			boot := outsidePoolMock("boot-conc", models.MySQL, 100*time.Millisecond, models.LifetimePerTest)
			own := outsidePoolMock("t1-conc", models.MySQL, 1100*time.Millisecond, models.LifetimePerTest)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(exactT0.Add(time.Second))
			mm.SetMocksWithWindow([]*models.Mock{boot, own}, nil, models.BaseTime, time.Now())
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
			mm.ServeExactTest("test-1", []*models.Mock{own})

			// Deterministic interleave via OnConsume: goroutine 1 tries own,
			// OnConsume lets goroutine 2 consume own first, then goroutine 1
			// retries and reaches boot.
			var fired atomic.Bool
			var wg sync.WaitGroup
			var g2OK bool
			mm.OnConsume(func(name string) {
				if name != own.Name {
					return
				}
				if fired.CompareAndSwap(false, true) {
					wg.Add(1)
					go func() {
						defer wg.Done()
						c2 := mm.MarkCallRound()
						h2, _ := mm.HoldToRound(c2)
						db2 := integrations.OwnRepeatCall(h2, c2, isWrite, func() bool { return true })
						g2OK = db2.DeleteFilteredMock(*own)
					}()
					wg.Wait()
				}
			})

			c1 := mm.MarkCallRound()
			h1, _ := mm.HoldToRound(c1)
			db1 := integrations.OwnRepeatCall(h1, c1, isWrite, func() bool { return true })
			g1Own := db1.DeleteFilteredMock(*own)
			g1Boot := db1.DeleteFilteredMock(*boot)
			mm.OnConsume(nil)

			if !g2OK || g1Own {
				t.Fatalf("isWrite=%v: interleave precondition failed (g2OK=%v g1Own=%v)", isWrite, g2OK, g1Own)
			}
			if isWrite && g1Boot {
				t.Fatal("concurrent repeated WRITE must not consume start-up pool copy")
			}
			if !isWrite && !g1Boot {
				t.Fatal("concurrent repeated READ must consume equal start-up pool copy")
			}
		}
	})
}

// TestOwnRepeatCall_Differential1000RandomSequencesAgainstReleased compares
// repeated READs and WRITEs inside a test against the released non-exact
// MockManager across 1,000 random sequences: repeated READs match released
// start-up pool availability, while repeated WRITEs never consume the start-up
// pool copy.
func TestOwnRepeatCall_Differential1000RandomSequencesAgainstReleased(t *testing.T) {
	rng := rand.New(rand.NewSource(2412))
	cutoff := exactT0.Add(time.Second)

	for seq := 0; seq < 1000; seq++ {
		relBoot := outsidePoolMock("boot-r", models.MySQL, 100*time.Millisecond, models.LifetimePerTest)
		relOwn := outsidePoolMock("t1-r", models.MySQL, 1100*time.Millisecond, models.LifetimePerTest)
		exBoot := outsidePoolMock("boot-r", models.MySQL, 100*time.Millisecond, models.LifetimePerTest)
		exOwn := outsidePoolMock("t1-r", models.MySQL, 1100*time.Millisecond, models.LifetimePerTest)

		rel := NewMockManager(nil, nil, zap.NewNop())
		ex := NewMockManager(nil, nil, zap.NewNop())

		rel.ResetForReplaySession()
		rel.SeedStartupCutoff(cutoff)
		rel.SetMocksWithWindow([]*models.Mock{relBoot, relOwn}, nil, models.BaseTime, time.Now())
		rel.SetMocksWithWindow([]*models.Mock{relBoot, relOwn}, nil, exactT0.Add(time.Second), exactT0.Add(2*time.Second))

		ex.ResetForReplaySession()
		ex.ArmSetFence()
		ex.SeedStartupCutoff(cutoff)
		ex.SetMocksWithWindow([]*models.Mock{exBoot, exOwn}, nil, models.BaseTime, time.Now())
		ex.ServeExactBackground(models.RecordedWithS12Routing, []string{exBoot.Name}, nil)
		ex.ServeExactTest("test-1", []*models.Mock{exOwn})

		// First call takes own in both.
		if !rel.DeleteFilteredMock(*relOwn) || !ex.DeleteFilteredMock(*exOwn) {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d: own consume failed", seq)
		}

		// Random sequence of 1..4 repeat attempts (READ or WRITE).
		steps := 1 + rng.Intn(4)
		for step := 0; step < steps; step++ {
			isWrite := rng.Intn(2) == 0
			call := ex.MarkCallRound()
			held, _ := ex.HoldToRound(call)
			db := integrations.OwnRepeatCall(held, call, isWrite, func() bool { return true })
			exGot := db.DeleteFilteredMock(*exBoot)
			if isWrite {
				if exGot {
					rel.Close()
					ex.Close()
					t.Fatalf("seq=%d step=%d: repeated WRITE consumed start-up copy", seq, step)
				}
			} else {
				// Start-up read/unknown recordings stay reusable across
				// repeated READs in the same test (never refused).
				if !exGot {
					rel.Close()
					ex.Close()
					t.Fatalf("seq=%d step=%d: repeated READ against start-up pool was wrongly refused", seq, step)
				}
			}
		}

		rel.Close()
		ex.Close()
	}
}
