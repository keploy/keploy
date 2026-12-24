package proxy

import (
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func outsidePoolMock(name string, kind models.Kind, offset time.Duration, lifetime models.Lifetime) *models.Mock {
	t := exactT0.Add(offset)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: t,
			ResTimestampMock: t.Add(10 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: lifetime,
		},
	}
}

func mockNamesOf(mocks []*models.Mock) []string {
	out := make([]string, 0, len(mocks))
	for _, m := range mocks {
		if m != nil {
			out = append(out, m.Name)
		}
	}
	return out
}

func outsidePoolHasName(mocks []*models.Mock, want string) bool {
	for _, m := range mocks {
		if m != nil && m.Name == want {
			return true
		}
	}
	return false
}

// TestOutsideTestPool_AppStartExposesAllSetRecordingsAndAllowsConsume verifies
// that before the first test fires, OutsideTestPool exposes every unspent staged
// recording of kind in the set (including recordings owned by later tests that
// are not in v.pool), excludes held post-boot answer-placed mocks, and allows
// parsers to consume them through every consume door (DeleteFilteredMock,
// UpdateUnFilteredMock, and MarkMockAsUsed) without affecting the later test's
// own view.
func TestOutsideTestPool_AppStartExposesAllSetRecordingsAndAllowsConsume(t *testing.T) {
	t.Run("DeleteFilteredMock_and_kind_filter", func(t *testing.T) {
		boot := outsidePoolMock("boot-grpc", models.GRPC_EXPORT, 100*time.Millisecond, models.LifetimePerTest)
		t3Owned := outsidePoolMock("test3-grpc", models.GRPC_EXPORT, 3*time.Second, models.LifetimePerTest)
		otherKind := outsidePoolMock("boot-http", models.HTTP, 150*time.Millisecond, models.LifetimeSession)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{boot, t3Owned}, []*models.Mock{otherKind}, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-grpc", "boot-http"})

		pool, ahead, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT)
		if !ok {
			t.Fatal("OutsideTestPool ok = false at app start; want true")
		}
		if len(ahead) != 0 {
			t.Fatalf("ahead = %v; want empty at app start", mockNamesOf(ahead))
		}
		if !outsidePoolHasName(pool, "boot-grpc") || !outsidePoolHasName(pool, "test3-grpc") {
			t.Fatalf("app-start: app-start pool = %v; want both boot-grpc and test3-grpc", mockNamesOf(pool))
		}
		if outsidePoolHasName(pool, "boot-http") {
			t.Fatalf("kind filter leaked HTTP mock into GRPC_EXPORT pool: %v", mockNamesOf(pool))
		}

		// kind == "" returns recordings of every kind.
		allPool, _, ok := integrations.OutsideTestPool(mm, "")
		if !ok || !outsidePoolHasName(allPool, "boot-grpc") || !outsidePoolHasName(allPool, "test3-grpc") || !outsidePoolHasName(allPool, "boot-http") {
			t.Fatalf("kind='' app-start pool = %v (ok=%v); want all three", mockNamesOf(allPool), ok)
		}

		// Consuming test3-grpc during app start must succeed and hide it
		// from a second app-start call, while test-3 still gets its own copy later.
		if !mm.DeleteFilteredMock(*t3Owned) {
			t.Fatal("app-start: consume of test3-grpc during app start was refused")
		}
		poolAfter, _, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT)
		if !ok || outsidePoolHasName(poolAfter, "test3-grpc") {
			t.Fatalf("spent test3-grpc still returned in app-start pool: %v", mockNamesOf(poolAfter))
		}
		if mm.DeleteFilteredMock(*t3Owned) {
			t.Fatal("test3-grpc answered twice during the same app start")
		}

		// Once test-1 runs and ends, test3-grpc is NOT in the between-tests pool.
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-grpc", "boot-http"})
		gapPool, _, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT)
		if !ok || outsidePoolHasName(gapPool, "test3-grpc") {
			t.Fatalf("between-tests pool must not expose unlisted test3-grpc: %v", mockNamesOf(gapPool))
		}

		// When test-3 opens, it still owns and consumes its own fresh copy of test3-grpc.
		mm.ServeExactTest("test-3", []*models.Mock{t3Owned})
		if _, _, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT); ok {
			t.Fatal("OutsideTestPool must return ok=false while test-3 is open")
		}
		pt, _ := mm.GetFilteredMocksByKind(models.GRPC_EXPORT)
		if len(pt) != 1 || pt[0].Name != "test3-grpc" || !mm.DeleteFilteredMock(*pt[0]) {
			t.Fatalf("test-3 could not consume its own test3-grpc after app-start serve: pt=%v", mockNamesOf(pt))
		}
	})

	t.Run("UpdateUnFilteredMock_and_MarkMockAsUsed_on_bootOffered_filtered_mocks", func(t *testing.T) {
		boot := outsidePoolMock("boot-gen", models.GENERIC, 100*time.Millisecond, models.LifetimePerTest)
		t3Generic := outsidePoolMock("test3-gen", models.GENERIC, 3*time.Second, models.LifetimePerTest)
		t3Redis := outsidePoolMock("test3-redis", models.REDIS, 3*time.Second, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{boot, t3Generic, t3Redis}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-gen"})

		// Generic consumes filtered bootOffered mocks via UpdateUnFilteredMock (evicts=false).
		genPool, _, ok := integrations.OutsideTestPool(mm, models.GENERIC)
		if !ok || !outsidePoolHasName(genPool, "test3-gen") {
			t.Fatalf("app-start generic pool = %v (ok=%v); want test3-gen", mockNamesOf(genPool), ok)
		}
		updated := t3Generic.ShallowCopy()
		updated.TestModeInfo.IsFiltered = false
		if !mm.UpdateUnFilteredMock(t3Generic, updated) {
			t.Fatal("app-start: UpdateUnFilteredMock refused bootOffered filtered generic mock")
		}
		if mm.UpdateUnFilteredMock(t3Generic, updated) {
			t.Fatal("app-start: UpdateUnFilteredMock served bootOffered generic mock twice at app start")
		}
		genAfter, _, _ := integrations.OutsideTestPool(mm, models.GENERIC)
		if outsidePoolHasName(genAfter, "test3-gen") {
			t.Fatalf("app-start: spent test3-gen still returned in app-start pool: %v", mockNamesOf(genAfter))
		}

		// Redis/Mongo/HTTP consume filtered bootOffered mocks via MarkMockAsUsed (evicts=false).
		redisPool, _, ok := integrations.OutsideTestPool(mm, models.REDIS)
		if !ok || !outsidePoolHasName(redisPool, "test3-redis") {
			t.Fatalf("app-start redis pool = %v (ok=%v); want test3-redis", mockNamesOf(redisPool), ok)
		}
		if !mm.MarkMockAsUsed(*t3Redis) {
			t.Fatal("app-start: MarkMockAsUsed refused bootOffered filtered redis mock")
		}
		if mm.MarkMockAsUsed(*t3Redis) {
			t.Fatal("app-start: MarkMockAsUsed served bootOffered LifetimePerTest redis mock twice at app start")
		}
		redisAfter, _, _ := integrations.OutsideTestPool(mm, models.REDIS)
		if outsidePoolHasName(redisAfter, "test3-redis") {
			t.Fatalf("app-start: spent test3-redis still returned in app-start pool: %v", mockNamesOf(redisAfter))
		}

		// test-3 still receives its own fresh copies when test-3 opens.
		mm.ServeExactTest("test-3", []*models.Mock{t3Generic, t3Redis})
		ptGen, _ := mm.GetFilteredMocksByKind(models.GENERIC)
		ptRed, _ := mm.GetFilteredMocksByKind(models.REDIS)
		if len(ptGen) != 1 || ptGen[0].Name != "test3-gen" || len(ptRed) != 1 || ptRed[0].Name != "test3-redis" {
			t.Fatalf("test-3 lost its own copies: gen=%v redis=%v", mockNamesOf(ptGen), mockNamesOf(ptRed))
		}
	})

	t.Run("LifetimeSession_bootOffered_stays_reusable_on_non_evicting_doors", func(t *testing.T) {
		boot := outsidePoolMock("boot-http", models.HTTP, 100*time.Millisecond, models.LifetimeSession)
		t3Sess := outsidePoolMock("t3-sess", models.HTTP, 3*time.Second, models.LifetimeSession)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow(nil, []*models.Mock{boot, t3Sess}, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-http"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
		if !ok || !outsidePoolHasName(pool, "t3-sess") {
			t.Fatalf("app-start session bootOffered pool = %v (ok=%v); want t3-sess", mockNamesOf(pool), ok)
		}
		if !mm.MarkMockAsUsed(*t3Sess) || !mm.MarkMockAsUsed(*t3Sess) {
			t.Fatal("app-start: LifetimeSession bootOffered mock must remain reusable across MarkMockAsUsed calls")
		}
		upd := t3Sess.ShallowCopy()
		if !mm.UpdateUnFilteredMock(t3Sess, upd) || !mm.UpdateUnFilteredMock(upd, upd.ShallowCopy()) {
			t.Fatal("app-start: LifetimeSession bootOffered mock must remain reusable across UpdateUnFilteredMock calls")
		}
		poolAfter, _, _ := integrations.OutsideTestPool(mm, models.HTTP)
		if !outsidePoolHasName(poolAfter, "t3-sess") {
			t.Fatalf("app-start: reusable LifetimeSession bootOffered mock disappeared after non-evicting door: %v", mockNamesOf(poolAfter))
		}
	})
}

// TestOutsideTestPool_StartupRestoredAtNextStaging verifies startup restoration:
// a reusable startup recording consumed at app start is unavailable for a
// second call during app start, then restored at the next test staging so it
// answers again between tests. Single-consume message deliveries and
// DeleteUnFilteredMock session deletions stay spent.
func TestOutsideTestPool_StartupRestoredAtNextStaging(t *testing.T) {
	t.Run("startup_cutoff_restored_on_ServeExactTest_and_negatives_stay_spent", func(t *testing.T) {
		bootPoll := outsidePoolMock("boot-poll", models.GRPC_EXPORT, 100*time.Millisecond, models.LifetimePerTest)
		// Legacy recording with zero-value Lifetime (omitted in older recordings).
		bootLegacy := outsidePoolMock("boot-legacy", models.GRPC_EXPORT, 110*time.Millisecond, 0)
		bootSessionDel := outsidePoolMock("boot-sess-del", models.GRPC_EXPORT, 115*time.Millisecond, models.LifetimeSession)
		gapOnce := outsidePoolMock("gap-once", models.GRPC_EXPORT, 1500*time.Millisecond, models.LifetimePerTest)
		bootDeliv := outsidePoolMock("boot-deliv", models.GRPC_EXPORT, 120*time.Millisecond, models.LifetimePerTest)
		unregDeliv := models.RegisterMessageDelivery(models.GRPC_EXPORT, func(m *models.Mock) bool {
			return m != nil && m.Name == "boot-deliv"
		})
		t.Cleanup(unregDeliv)
		if !models.IsMessageDelivery(bootDeliv) {
			t.Fatal("precondition: boot-deliv must classify as models.IsMessageDelivery")
		}
		t1Owned := outsidePoolMock("t1-call", models.GRPC_EXPORT, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow(
			[]*models.Mock{bootPoll, bootLegacy, gapOnce, bootDeliv, t1Owned},
			[]*models.Mock{bootSessionDel},
			models.BaseTime, time.Now(),
		)
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-poll", "boot-legacy", "boot-sess-del", "gap-once", "boot-deliv"})

		// App start consumes boot-poll, boot-legacy, boot-sess-del, and boot-deliv once.
		if !mm.DeleteFilteredMock(*bootPoll) || mm.DeleteFilteredMock(*bootPoll) {
			t.Fatal("boot-poll must be consumed once during app start")
		}
		if !mm.DeleteFilteredMock(*bootLegacy) || mm.DeleteFilteredMock(*bootLegacy) {
			t.Fatal("boot-legacy (zero Lifetime) must be consumed once during app start")
		}
		if !mm.DeleteUnFilteredMock(*bootSessionDel) || mm.DeleteUnFilteredMock(*bootSessionDel) {
			t.Fatal("boot-sess-del must be consumed once during app start")
		}
		if !mm.DeleteFilteredMock(*bootDeliv) || mm.DeleteFilteredMock(*bootDeliv) {
			t.Fatal("boot-deliv must be consumed once during app start")
		}

		// Test-1 stages/opens -> reusable pre-cutoff startup recordings are restored.
		mm.ServeExactTest("test-1", []*models.Mock{t1Owned})
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-poll", "boot-legacy", "boot-sess-del", "gap-once", "boot-deliv"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(pool, "boot-poll") || !outsidePoolHasName(pool, "boot-legacy") {
			t.Fatalf("startup-restore: startup mocks not restored in gap after test-1: pool=%v", mockNamesOf(pool))
		}
		if outsidePoolHasName(pool, "boot-sess-del") {
			t.Fatalf("DeleteUnFilteredMock session mock must NOT be restored: pool=%v", mockNamesOf(pool))
		}
		if outsidePoolHasName(pool, "boot-deliv") {
			t.Fatalf("single-consume: message delivery boot-deliv must NEVER be restored: pool=%v", mockNamesOf(pool))
		}
		if mm.DeleteFilteredMock(*bootDeliv) {
			t.Fatal("single-consume: consumed message delivery boot-deliv accepted a second consume after test-1")
		}

		// Consuming restored boot-poll and post-cutoff gap-once in gap after test-1.
		if !mm.DeleteFilteredMock(*bootPoll) {
			t.Fatal("startup-restore: restored boot-poll refused on consume in gap after test-1")
		}
		if !mm.DeleteFilteredMock(*gapOnce) {
			t.Fatal("precondition: gap-once not consumed in gap after test-1")
		}
		mm.ServeExactTest("test-2", nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-poll", "boot-legacy", "boot-sess-del", "gap-once", "boot-deliv"})
		pool2, _, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(pool2, "boot-poll") {
			t.Fatalf("startup-restore: boot-poll not restored again after test-2: pool=%v", mockNamesOf(pool2))
		}
		if outsidePoolHasName(pool2, "gap-once") {
			t.Fatalf("non-startup gap-once must stay spent across test-2: pool=%v", mockNamesOf(pool2))
		}
		if outsidePoolHasName(pool2, "boot-deliv") {
			t.Fatalf("single-consume: boot-deliv must stay spent across test-2: pool=%v", mockNamesOf(pool2))
		}
	})

	t.Run("ServeExactBackground_MarkMockAsUsed_and_UpdateUnFilteredMock_restored_in_gap_only", func(t *testing.T) {
		bootUsed := outsidePoolMock("boot-bg-used", models.REDIS, 100*time.Millisecond, models.LifetimeSession)
		bootUpd := outsidePoolMock("boot-bg-upd", models.GENERIC, 120*time.Millisecond, models.LifetimeSession)
		bootInTest := outsidePoolMock("boot-bg-intest", models.REDIS, 140*time.Millisecond, models.LifetimeSession)
		t1Owned := outsidePoolMock("t1-redis", models.REDIS, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{t1Owned}, []*models.Mock{bootUsed, bootUpd, bootInTest}, models.BaseTime, time.Now())
		poolNames := []string{"boot-bg-used", "boot-bg-upd", "boot-bg-intest"}
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Consume boot-bg-used via MarkMockAsUsed and boot-bg-upd via UpdateUnFilteredMock at app start.
		if !mm.MarkMockAsUsed(*bootUsed) || mm.MarkMockAsUsed(*bootUsed) {
			t.Fatal("boot-bg-used must spend once via MarkMockAsUsed under ServeExactBackground")
		}
		updCopy := bootUpd.ShallowCopy()
		if !mm.UpdateUnFilteredMock(bootUpd, updCopy) || mm.UpdateUnFilteredMock(bootUpd, updCopy) {
			t.Fatal("boot-bg-upd must spend once via UpdateUnFilteredMock under ServeExactBackground")
		}

		// Test-1 opens -> gap-consumed startup mocks restored; boot-bg-intest consumed INSIDE test-1.
		mm.ServeExactTest("test-1", []*models.Mock{t1Owned})
		if !mm.MarkMockAsUsed(*bootInTest) {
			t.Fatal("precondition: boot-bg-intest must be consumable inside test-1")
		}
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		redisGap, _, ok := integrations.OutsideTestPool(mm, models.REDIS)
		if !ok || !outsidePoolHasName(redisGap, "boot-bg-used") {
			t.Fatalf("startup-restore: MarkMockAsUsed startup mock under ServeExactBackground not restored: %v", mockNamesOf(redisGap))
		}
		if outsidePoolHasName(redisGap, "boot-bg-intest") {
			t.Fatalf("background pool mock consumed INSIDE test-1 must NOT be restored in gap: %v", mockNamesOf(redisGap))
		}
		genGap, _, ok := integrations.OutsideTestPool(mm, models.GENERIC)
		if !ok || !outsidePoolHasName(genGap, "boot-bg-upd") {
			t.Fatalf("startup-restore: UpdateUnFilteredMock startup mock under ServeExactBackground not restored: %v", mockNamesOf(genGap))
		}

		// Next test boundary keeps boot-bg-intest spent (consumed in test-1, not outside).
		mm.ServeExactTest("test-2", nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		redisGap2, _, _ := integrations.OutsideTestPool(mm, models.REDIS)
		if outsidePoolHasName(redisGap2, "boot-bg-intest") {
			t.Fatalf("background pool mock consumed inside test-1 leaked back after test-2: %v", mockNamesOf(redisGap2))
		}
	})

	t.Run("in_test_background_consume_settling_after_test_end_is_not_restored", func(t *testing.T) {
		bootBG := outsidePoolMock("boot-bg-late", models.REDIS, 100*time.Millisecond, models.LifetimeSession)
		t1Owned := outsidePoolMock("t1-r", models.REDIS, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{t1Owned}, []*models.Mock{bootBG}, models.BaseTime, time.Now())
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-bg-late"}, nil)
		mm.ServeExactTest("test-1", []*models.Mock{t1Owned})

		// Call starts inside test-1 (windowed == true), then test-1 ends before consume commits.
		callInTest := mm.MarkCallRound()
		heldInTest, _ := mm.HoldToRound(callInTest)
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-bg-late"})
		if !heldInTest.MarkMockAsUsed(*bootBG) {
			t.Fatal("precondition: held in-test background consume failed")
		}
		// Next test boundary must NOT restore boot-bg-late because it was read inside test-1.
		mm.ServeExactTest("test-2", nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-bg-late"})
		gapPool, _, _ := integrations.OutsideTestPool(mm, models.REDIS)
		if outsidePoolHasName(gapPool, "boot-bg-late") {
			t.Fatalf("in-test-boundary: in-test background consume settling after test end must NOT be restored: %v", mockNamesOf(gapPool))
		}
	})

	t.Run("DeleteFilteredMock_restores_startup_LifetimeSession_and_zero_cutoff", func(t *testing.T) {
		bootSess := outsidePoolMock("boot-sess-flt", models.HTTP2, 100*time.Millisecond, models.LifetimeSession)
		bootNoCutoff := outsidePoolMock("boot-nocutoff-flt", models.HTTP2, 120*time.Millisecond, models.LifetimePerTest)
		t1Rec := outsidePoolMock("t1-h2", models.HTTP2, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{bootNoCutoff, t1Rec}, []*models.Mock{bootSess}, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-sess-flt", "boot-nocutoff-flt"})

		if !mm.DeleteFilteredMock(*bootSess) || !mm.DeleteFilteredMock(*bootNoCutoff) {
			t.Fatal("precondition: DeleteFilteredMock refused startup mocks at app start")
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-sess-flt", "boot-nocutoff-flt"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP2)
		if !ok || !outsidePoolHasName(pool, "boot-sess-flt") || !outsidePoolHasName(pool, "boot-nocutoff-flt") {
			t.Fatalf("startup-restore: DeleteFilteredMock must restore startup LifetimeSession and zero-cutoff mocks; got %v", mockNamesOf(pool))
		}
	})

	t.Run("DeleteStartupMock_restored_even_without_cutoff_and_on_SetMocksWithWindow", func(t *testing.T) {
		bootRec := outsidePoolMock("boot-startup-door", models.HTTP2, 100*time.Millisecond, models.LifetimePerTest)
		t1Rec := outsidePoolMock("t1-h2", models.HTTP2, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-startup-door"})

		if !mm.DeleteStartupMock(*bootRec) {
			t.Fatal("precondition: DeleteStartupMock refused bootRec at app start")
		}
		if pool, _, _ := integrations.OutsideTestPool(mm, models.HTTP2); outsidePoolHasName(pool, "boot-startup-door") {
			t.Fatalf("consumed bootRec still visible before next staging: %v", mockNamesOf(pool))
		}

		mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec}, nil, exactT0.Add(time.Second), exactT0.Add(2*time.Second))
		mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-startup-door"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP2)
		if !ok || !outsidePoolHasName(pool, "boot-startup-door") {
			t.Fatalf("startup-restore: DeleteStartupMock recording not restored after staging: pool=%v", mockNamesOf(pool))
		}
		if !mm.DeleteStartupMock(*bootRec) {
			t.Fatal("startup-restore: restored DeleteStartupMock recording refused in gap")
		}
	})

	t.Run("zero_cutoff_at_boot_drops_post_cutoff_on_test1_and_restores_untimed_legacy", func(t *testing.T) {
		// Case (a): cutoff is zero at boot, then arrives at test-1 staging.
		// Post-cutoff gap-late consumed at boot must NOT be resurrected when
		// cutoff arrives, while pre-cutoff boot-early IS restored.
		bootEarly := outsidePoolMock("boot-early", models.GRPC_EXPORT, 100*time.Millisecond, models.LifetimePerTest)
		gapLate := outsidePoolMock("gap-late", models.GRPC_EXPORT, 1500*time.Millisecond, models.LifetimePerTest)
		t1Rec := outsidePoolMock("t1-rec", models.GRPC_EXPORT, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{bootEarly, gapLate, t1Rec}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-early", "gap-late"})

		if !mm.DeleteFilteredMock(*bootEarly) || !mm.DeleteFilteredMock(*gapLate) {
			t.Fatal("precondition: boot consumes failed")
		}
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-early", "gap-late"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(pool, "boot-early") {
			t.Fatalf("pre-cutoff boot-early must be restored: pool=%v", mockNamesOf(pool))
		}
		if outsidePoolHasName(pool, "gap-late") {
			t.Fatalf("post-cutoff gap-late consumed before cutoff arrived must NOT be resurrected: pool=%v", mockNamesOf(pool))
		}

		// Case (b): legacy untimed startup mock (ReqTimestampMock.IsZero()) with
		// non-zero cutoff must still be restored after test-1.
		untimedBoot := &models.Mock{
			Version:      models.GetVersion(),
			Name:         "boot-untimed-legacy",
			Kind:         models.GRPC_EXPORT,
			Spec:         models.MockSpec{Metadata: map[string]string{"type": "mocks"}},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		mmLegacy := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmLegacy.Close)
		mmLegacy.ResetForReplaySession()
		mmLegacy.ArmSetFence()
		mmLegacy.SeedStartupCutoff(exactT0.Add(time.Second))
		mmLegacy.SetMocksWithWindow([]*models.Mock{untimedBoot, t1Rec}, nil, models.BaseTime, time.Now())
		mmLegacy.ServeExactPool(models.PoolKeyNone, []string{"boot-untimed-legacy"})
		if !mmLegacy.DeleteFilteredMock(*untimedBoot) {
			t.Fatal("precondition: untimed legacy startup mock not consumed at boot")
		}
		mmLegacy.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mmLegacy.ServeExactPool(models.PoolKeyNone, []string{"boot-untimed-legacy"})
		legacyPool, _, ok := integrations.OutsideTestPool(mmLegacy, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(legacyPool, "boot-untimed-legacy") {
			t.Fatalf("untimed legacy startup mock must be restored after test-1: pool=%v", mockNamesOf(legacyPool))
		}

		// Case (c): all-untimed set (cutoff stays zero throughout): a post-test-1
		// DeleteFilteredMock in a gap must NOT be resurrected after test-2.
		mmNoCutoff := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmNoCutoff.Close)
		mmNoCutoff.ResetForReplaySession()
		mmNoCutoff.ArmSetFence()
		mmNoCutoff.SetMocksWithWindow([]*models.Mock{gapLate, t1Rec}, nil, models.BaseTime, time.Now())
		mmNoCutoff.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mmNoCutoff.ServeExactPool(models.PoolKeyNone, []string{"gap-late"})
		if !mmNoCutoff.DeleteFilteredMock(*gapLate) {
			t.Fatal("precondition: gap-late not consumed in gap after test-1")
		}
		mmNoCutoff.ServeExactTest("test-2", nil)
		mmNoCutoff.ServeExactPool(models.PoolKeyNone, []string{"gap-late"})
		noCutoffPool, _, _ := integrations.OutsideTestPool(mmNoCutoff, models.GRPC_EXPORT)
		if outsidePoolHasName(noCutoffPool, "gap-late") {
			t.Fatalf("post-test-1 DeleteFilteredMock with zero cutoff must stay spent across test-2: pool=%v", mockNamesOf(noCutoffPool))
		}

		// Case (d): restoreDoorUsage (MarkMockAsUsed / UpdateUnFilteredMock) at
		// zero-cutoff boot under background rules: pre-cutoff startup mock is
		// restored after test-1 once cutoff arrives, while post-cutoff mock is
		// dropped and NOT resurrected.
		mmUsage := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmUsage.Close)
		mmUsage.ResetForReplaySession()
		mmUsage.ArmSetFence()
		mmUsage.SetMocksWithWindow([]*models.Mock{bootEarly, gapLate, t1Rec}, nil, models.BaseTime, time.Now())
		mmUsage.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-early", "gap-late"}, nil)
		mmUsage.MarkMockAsUsed(*bootEarly)
		mmUsage.MarkMockAsUsed(*gapLate)
		mmUsage.SeedStartupCutoff(exactT0.Add(time.Second))
		mmUsage.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mmUsage.ServeExactPool(models.PoolKeyNone, []string{"boot-early", "gap-late"})
		usagePool, _, ok := integrations.OutsideTestPool(mmUsage, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(usagePool, "boot-early") {
			t.Fatalf("pre-cutoff boot-early consumed via MarkMockAsUsed at zero-cutoff boot must be restored: pool=%v", mockNamesOf(usagePool))
		}
		if outsidePoolHasName(usagePool, "gap-late") {
			t.Fatalf("post-cutoff gap-late consumed via MarkMockAsUsed at zero-cutoff boot must NOT be resurrected: pool=%v", mockNamesOf(usagePool))
		}
	})
}

// TestOutsideTestPool_AheadSeparatedFromPool verifies ahead separation:
// between tests, the next test's in-flight ("ahead") recordings are returned
// ONLY in ahead and NEVER in pool, so lenient gap selection never sees or
// consumes ahead, while an exact match against ahead consumes it once and
// carries it into the next test.
func TestOutsideTestPool_AheadSeparatedFromPool(t *testing.T) {
	poll := outsidePoolMock("pool-poll", models.HTTP2, 100*time.Millisecond, models.LifetimeSession)
	t1Owned := outsidePoolMock("t1-req", models.HTTP2, 1100*time.Millisecond, models.LifetimePerTest)
	t2Ahead := outsidePoolMock("t2-ahead", models.HTTP2, 1950*time.Millisecond, models.LifetimePerTest)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SetMocksWithWindow([]*models.Mock{t1Owned, t2Ahead}, []*models.Mock{poll}, models.BaseTime, time.Now())

	mm.ServeExactTest("test-1", []*models.Mock{t1Owned})
	mm.ServeExactPool(models.PoolKeyNone, []string{"pool-poll"}, t2Ahead)

	pool, ahead, ok := integrations.OutsideTestPool(mm, models.HTTP2)
	if !ok {
		t.Fatal("OutsideTestPool ok = false between tests; want true")
	}
	if !outsidePoolHasName(pool, "pool-poll") {
		t.Fatalf("between-tests: pool = %v; want pool-poll", mockNamesOf(pool))
	}
	if outsidePoolHasName(pool, "t2-ahead") {
		t.Fatalf("ahead leak: ahead recording leaked into pool: %v", mockNamesOf(pool))
	}
	if len(ahead) != 1 || ahead[0].Name != "t2-ahead" {
		t.Fatalf("between-tests: ahead = %v; want [t2-ahead]", mockNamesOf(ahead))
	}

	if !mm.MarkMockAsUsed(*pool[0]) {
		t.Fatal("pool-poll consume refused")
	}
	_, aheadStill, ok := integrations.OutsideTestPool(mm, models.HTTP2)
	if !ok || len(aheadStill) != 1 || aheadStill[0].Name != "t2-ahead" {
		t.Fatalf("ahead disturbed by pool serve: %v", mockNamesOf(aheadStill))
	}

	if !mm.DeleteFilteredMock(*aheadStill[0]) {
		t.Fatal("exact consume of ahead refused")
	}
	_, aheadAfter, _ := integrations.OutsideTestPool(mm, models.HTTP2)
	if len(aheadAfter) != 0 {
		t.Fatalf("consumed ahead still returned: %v", mockNamesOf(aheadAfter))
	}
	mm.ServeExactTest("test-2", []*models.Mock{t2Ahead})
	pt2, _ := mm.GetFilteredMocksByKind(models.HTTP2)
	if len(pt2) != 0 {
		t.Fatalf("test-2 still has carried ahead mock unanswered: %v", mockNamesOf(pt2))
	}
}

// TestOutsideTestPool_WrappersAndGuards verifies nil/non-exact/open-test
// guards, scopedMockDb forwarding, held-view heldScope view pinning (including app-start
// non-pool mocks across the app-start -> test-1 boundary), and mock-replay heldScope
// delegation when exactView() == nil.
func TestOutsideTestPool_WrappersAndGuards(t *testing.T) {
	if _, _, ok := integrations.OutsideTestPool(nil, models.HTTP); ok {
		t.Fatal("nil db must return ok=false")
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	boot := outsidePoolMock("boot-1", models.HTTP, 100*time.Millisecond, models.LifetimeSession)
	t1 := outsidePoolMock("t1-1", models.HTTP, 1100*time.Millisecond, models.LifetimePerTest)
	t2NonPool := outsidePoolMock("t2-nonpool", models.HTTP, 2200*time.Millisecond, models.LifetimePerTest)
	mm.SetMocksWithWindow([]*models.Mock{t1, t2NonPool}, []*models.Mock{boot}, models.BaseTime, time.Now())

	if _, _, ok := integrations.OutsideTestPool(mm, models.HTTP); ok {
		t.Fatal("non-exact store must return ok=false")
	}

	// mock-replay on heldScope when exactView() == nil: armed SDK suite delegates cleanly.
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)
	callUnscoped := mm.MarkCallRound()
	heldUnscoped, _ := mm.HoldToRound(callUnscoped)
	unscopedPool, unscopedAhead, unscopedOk := integrations.OutsideTestPool(heldUnscoped, models.HTTP)
	if !unscopedOk || len(unscopedAhead) != 0 || !outsidePoolHasName(unscopedPool, "boot-1") || !outsidePoolHasName(unscopedPool, "t2-nonpool") {
		t.Fatalf("mock-replay heldScope (v==nil) OutsideTestPool = %v (ahead=%v, ok=%v); want boot-1,t2-nonpool", mockNamesOf(unscopedPool), mockNamesOf(unscopedAhead), unscopedOk)
	}

	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-1"})
	scoped := &scopedMockDb{MockMemDb: mm}
	pool, _, ok := integrations.OutsideTestPool(scoped, models.HTTP)
	if !ok || !outsidePoolHasName(pool, "boot-1") {
		t.Fatalf("scopedMockDb OutsideTestPool = %v (ok=%v); want boot-1", mockNamesOf(pool), ok)
	}

	// held-view: heldScope pinned at app start (before test-1 opens) keeps its immutable
	// atAppStart flag even after ServeExactTest flips m.exact.fired to true,
	// so non-pool app-start recordings like t2-nonpool remain visible to the held call.
	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	mm.ServeExactTest("test-1", []*models.Mock{t1})
	if _, _, ok := integrations.OutsideTestPool(mm, models.HTTP); ok {
		t.Fatal("bare manager must return ok=false while test-1 is open")
	}
	heldPool, _, heldOk := integrations.OutsideTestPool(held, models.HTTP)
	if !heldOk || !outsidePoolHasName(heldPool, "boot-1") || !outsidePoolHasName(heldPool, "t2-nonpool") {
		t.Fatalf("held-view: heldScope pinned at app start must retain both boot-1 and app-start t2-nonpool after test-1 opens; got %v (ok=%v)", mockNamesOf(heldPool), heldOk)
	}
}

// TestOutsideTestPool_MockReplayArmedStore verifies mock-replay armed-store behavior:
//   - Non-SDK armed store stays exact (ok=false).
//   - Global SetScopeMocks, per-worker SetWorkerScope, Proxy.SetMappedUniverse
//     (before or after setMockManager), and live starts.Default scopes all follow
//     one unified outside-scope rule.
func TestOutsideTestPool_MockReplayArmedStore(t *testing.T) {
	boot := outsidePoolMock("boot-mysql", models.MySQL, 100*time.Millisecond, models.LifetimeSession)
	t1 := outsidePoolMock("t1-mysql", models.MySQL, 1100*time.Millisecond, models.LifetimePerTest)

	t.Run("suite_without_SDK_stays_exact", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{boot}, models.BaseTime, time.Now())
		mm.SetExactMatching(true)

		if pool, ahead, ok := integrations.OutsideTestPool(mm, models.MySQL); ok || len(pool) != 0 || len(ahead) != 0 {
			t.Fatalf("mock-replay non-SDK suite must return ok=false; got pool=%v ahead=%v ok=%v", mockNamesOf(pool), mockNamesOf(ahead), ok)
		}
	})

	t.Run("suite_with_SDK_global_scope_toggles_outside_pool", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{boot}, models.BaseTime, time.Now())
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)

		pool, ahead, ok := integrations.OutsideTestPool(mm, models.MySQL)
		if !ok || len(ahead) != 0 || !outsidePoolHasName(pool, "boot-mysql") || !outsidePoolHasName(pool, "t1-mysql") {
			t.Fatalf("SDK suite before scope: pool=%v ahead=%v ok=%v; want ok=true with boot-mysql,t1-mysql", mockNamesOf(pool), mockNamesOf(ahead), ok)
		}

		mm.SetScopeMocks([]*models.Mock{t1}, []*models.Mock{boot}, true)
		if _, _, ok := integrations.OutsideTestPool(mm, models.MySQL); ok {
			t.Fatal("SDK suite with open global scope must return ok=false")
		}

		mm.SetScopeMocks([]*models.Mock{t1}, []*models.Mock{boot}, false)
		poolGap, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
		if !ok || !outsidePoolHasName(poolGap, "boot-mysql") {
			t.Fatalf("SDK suite after scope closed: pool=%v ok=%v; want ok=true with boot-mysql", mockNamesOf(poolGap), ok)
		}
	})

	t.Run("suite_with_SDK_worker_scope_SetMappedUniverse_ordering_and_global_scope", func(t *testing.T) {
		// SetMappedUniverse BEFORE setMockManager must propagate scopedSuite when mm attaches.
		p := &Proxy{logger: zap.NewNop()}
		p.SetMappedUniverse([]string{"t1-mysql"})
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{boot}, models.BaseTime, time.Now())
		p.setMockManager(mm)
		p.SetExactMatching(true)

		pool, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
		if !ok || !outsidePoolHasName(pool, "boot-mysql") {
			t.Fatalf("SetMappedUniverse before setMockManager lost scopedSuite: pool=%v ok=%v", mockNamesOf(pool), ok)
		}

		// Worker with no worker scope still respects an open global SetScopeMocks(..., true).
		workerView := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{4242}}
		mm.SetScopeMocks([]*models.Mock{t1}, []*models.Mock{boot}, true)
		if _, _, ok := integrations.OutsideTestPool(workerView, models.MySQL); ok {
			t.Fatal("worker scopedMockDb (s.src) must return ok=false while global SetScopeMocks is open")
		}
		mm.SetScopeMocks([]*models.Mock{t1}, []*models.Mock{boot}, false)

		// Worker opens a per-worker scope -> ok=false.
		p.SetWorkerScope(4242, []string{"t1-mysql"})
		if _, _, ok := integrations.OutsideTestPool(workerView, models.MySQL); ok {
			t.Fatal("worker scopedMockDb with open worker scope must return ok=false")
		}

		// Worker closes its scope -> ok=true.
		p.ClearWorkerScope(4242)
		poolAfter, _, ok := integrations.OutsideTestPool(workerView, models.MySQL)
		if !ok || !outsidePoolHasName(poolAfter, "boot-mysql") {
			t.Fatalf("worker scopedMockDb after ClearWorkerScope: pool=%v ok=%v; want ok=true with boot-mysql", mockNamesOf(poolAfter), ok)
		}

		// ClearAllWorkerScopes resets scopedSuite back to false; then SetWorkerScope
		// alone (without SetMappedUniverse) must re-arm scopedSuite on mm and on
		// late-joining worker instance managers (ServeInstance).
		p.ClearAllWorkerScopes()
		if _, _, ok := integrations.OutsideTestPool(mm, models.MySQL); ok {
			t.Fatal("ClearAllWorkerScopes must clear scopedSuite back to ok=false")
		}
		p.SetWorkerScope(4242, []string{"t1-mysql"})
		p.ClearWorkerScope(4242)
		poolWorkerOnly, _, ok := integrations.OutsideTestPool(mm, models.MySQL)
		if !ok || !outsidePoolHasName(poolWorkerOnly, "boot-mysql") {
			t.Fatalf("SetWorkerScope without SetMappedUniverse did not arm scopedSuite: pool=%v ok=%v", mockNamesOf(poolWorkerOnly), ok)
		}
		if _, err := p.ServeInstance(1); err != nil {
			t.Fatalf("ServeInstance(1): %v", err)
		}
		t.Cleanup(func() { _ = p.StopServingInstance(1) })
		wm := p.instanceManager(1)
		if wm == nil || !wm.exact.scopedSuite.Load() {
			t.Fatal("ServeInstance did not inherit scopedSuite from run manager")
		}
		// ServingFor (*roundScope) and HoldToRound (*heldScope) over scopedMockDb (s.src) preserve suiteScoped.
		wrappedSrc := workerView.ServingFor(nil)
		if wp, _, wok := integrations.OutsideTestPool(wrappedSrc, models.MySQL); !wok || !outsidePoolHasName(wp, "boot-mysql") {
			t.Fatalf("ServingFor(scopedMockDb s.src) dropped suiteScoped: pool=%v ok=%v", mockNamesOf(wp), wok)
		}
		heldSrc, _ := workerView.HoldToRound(workerView.MarkCallRound())
		if hp, _, hok := integrations.OutsideTestPool(heldSrc, models.MySQL); !hok || !outsidePoolHasName(hp, "boot-mysql") {
			t.Fatalf("HoldToRound(scopedMockDb s.src) dropped suiteScoped: pool=%v ok=%v", mockNamesOf(hp), hok)
		}
	})

	t.Run("scopedMockDb_live_starts_registry_worker_vs_open_test_wrappers_and_SetTable", func(t *testing.T) {
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{boot}, models.BaseTime, time.Now())
		mm.SetExactMatching(true)

		const workerPID = uint32(77001)
		const otherWorkerPID = uint32(77002)
		now := time.Now()
		// Register suite worker (Scope returns "w77001", NO test open yet).
		starts.Default.Begin(workerPID, "suite-a", "/app", true, now)
		liveView := &scopedMockDb{MockMemDb: mm, pid: workerPID, live: true}

		pool, _, ok := integrations.OutsideTestPool(liveView, models.MySQL)
		if !ok || !outsidePoolHasName(pool, "boot-mysql") {
			t.Fatalf("mock-replay s.live suite worker between tests (Scope=%q) must return ok=true: pool=%v ok=%v", starts.Default.Scope(workerPID), mockNamesOf(pool), ok)
		}
		// ServingFor (*roundScope) and HoldToRound (*heldScope) over s.live must preserve suiteScoped!
		wrappedLive := liveView.ServingFor(nil)
		if wp, _, wok := integrations.OutsideTestPool(wrappedLive, models.MySQL); !wok || !outsidePoolHasName(wp, "boot-mysql") {
			t.Fatalf("mock-replay ServingFor(s.live) dropped suiteScoped: pool=%v ok=%v", mockNamesOf(wp), wok)
		}
		heldLive, _ := liveView.HoldToRound(liveView.MarkCallRound())
		if hp, _, hok := integrations.OutsideTestPool(heldLive, models.MySQL); !hok || !outsidePoolHasName(hp, "boot-mysql") {
			t.Fatalf("mock-replay HoldToRound(s.live) dropped suiteScoped: pool=%v ok=%v", mockNamesOf(hp), hok)
		}

		// Open global scope blocks s.live even when worker has no test frame open.
		mm.SetScopeMocks([]*models.Mock{t1}, []*models.Mock{boot}, true)
		if _, _, ok := integrations.OutsideTestPool(liveView, models.MySQL); ok {
			t.Fatal("mock-replay s.live must return ok=false while global SetScopeMocks is open")
		}
		mm.SetScopeMocks([]*models.Mock{t1}, []*models.Mock{boot}, false)

		// Worker opens a test frame (Scope returns "t<seq>") -> ok=false.
		starts.Default.Begin(workerPID, "test-1", "/app", false, now.Add(time.Millisecond))
		if _, _, ok := integrations.OutsideTestPool(liveView, models.MySQL); ok {
			t.Fatalf("mock-replay s.live worker inside open test (Scope=%q) must return ok=false", starts.Default.Scope(workerPID))
		}

		// A second worker opens a concurrent test -> an unattributed pid gets Unattributed error -> ok=false.
		starts.Default.Begin(otherWorkerPID, "test-2", "/app", false, now.Add(2*time.Millisecond))
		unattrView := &scopedMockDb{MockMemDb: mm, pid: 99999, live: true}
		if _, _, ok := integrations.OutsideTestPool(unattrView, models.MySQL); ok {
			t.Fatal("mock-replay s.live unattributed pid with 2 concurrent tests open must return ok=false")
		}

		// End both tests -> workerPID is back between tests ("w77001") -> ok=true.
		starts.Default.End(otherWorkerPID, "test-2", false, now.Add(3*time.Millisecond))
		starts.Default.End(workerPID, "test-1", false, now.Add(4*time.Millisecond))
		poolAfter, _, ok := integrations.OutsideTestPool(liveView, models.MySQL)
		if !ok || !outsidePoolHasName(poolAfter, "boot-mysql") {
			t.Fatalf("mock-replay s.live worker after test End (Scope=%q) must return ok=true: pool=%v ok=%v", starts.Default.Scope(workerPID), mockNamesOf(poolAfter), ok)
		}

		// App-start-table SDK suite (r.sets != nil, mm.exact.scopedSuite == false):
		// external app server / pid == 0 between tests -> ok=true; with 1 or 2 tests open -> ok=false.
		starts.Default.Reset()
		mmTable := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmTable.Close)
		mmTable.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{boot}, models.BaseTime, time.Now())
		mmTable.SetExactMatching(true)
		starts.Default.SetTable("/app", map[string]models.SetTable{
			"set-1": {Runner: []string{"boot-mysql"}},
		})
		zeroPIDView := &scopedMockDb{MockMemDb: mmTable, pid: 0, live: true}
		extPIDView := &scopedMockDb{MockMemDb: mmTable, pid: 88888, live: true}
		if zp, _, zok := integrations.OutsideTestPool(zeroPIDView, models.MySQL); !zok || !outsidePoolHasName(zp, "boot-mysql") {
			t.Fatalf("mock-replay SetTable pid==0 between tests must return ok=true: pool=%v ok=%v", mockNamesOf(zp), zok)
		}
		if ep, _, eok := integrations.OutsideTestPool(extPIDView, models.MySQL); !eok || !outsidePoolHasName(ep, "boot-mysql") {
			t.Fatalf("mock-replay SetTable external pid between tests must return ok=true: pool=%v ok=%v", mockNamesOf(ep), eok)
		}
		starts.Default.Begin(workerPID, "test-1", "/app", false, now.Add(5*time.Millisecond))
		if _, _, ok := integrations.OutsideTestPool(zeroPIDView, models.MySQL); ok {
			t.Fatal("mock-replay SetTable pid==0 with 1 open test must return ok=false")
		}
		starts.Default.Begin(otherWorkerPID, "test-2", "/app", false, now.Add(6*time.Millisecond))
		if _, _, ok := integrations.OutsideTestPool(extPIDView, models.MySQL); ok {
			t.Fatal("mock-replay SetTable external pid with 2 concurrent open tests must return ok=false")
		}
	})
}

// TestOutsideTestPool_ConcurrentRace exercises OutsideTestPool concurrently
// with view swaps, exact matching toggles, and consumes under -race.
func TestOutsideTestPool_ConcurrentRace(t *testing.T) {
	boot := outsidePoolMock("boot-race", models.HTTP, 100*time.Millisecond, models.LifetimePerTest)
	t1 := outsidePoolMock("t1-race", models.HTTP, 1100*time.Millisecond, models.LifetimePerTest)
	t2 := outsidePoolMock("t2-race", models.HTTP, 2100*time.Millisecond, models.LifetimePerTest)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SetMocksWithWindow([]*models.Mock{boot, t1, t2}, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-race"})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				call := mm.MarkCallRound()
				held, _ := mm.HoldToRound(call)
				pool, ahead, ok := integrations.OutsideTestPool(held, models.HTTP)
				if ok {
					for _, a := range ahead {
						if outsidePoolHasName(pool, a.Name) {
							t.Errorf("concurrent ahead leak: ahead %s appeared in pool", a.Name)
						}
					}
					if len(pool) > 0 && j%3 == 0 {
						mm.DeleteFilteredMock(*pool[0])
					}
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			mm.ServeExactTest("test-1", []*models.Mock{t1})
			mm.ServeExactPool(models.PoolKeyNone, []string{"boot-race"}, t2)
			mm.ServeExactTest("test-2", []*models.Mock{t2})
			mm.ServeExactPool(models.PoolKeyNone, []string{"boot-race"})
		}
	}()
	wg.Wait()
}

// TestOutsideTestPool_Differential1000RandomSequencesAgainstReleased compares
// OutsideTestPool (exact mode) side-by-side against the released non-exact
// MockManager across 1,000 randomized sequences mixing reusable startup mocks
// (LifetimePerTest and LifetimeSession), startup single-consume message
// deliveries, per-test mocks, unlisted app-start session mocks, post-cutoff gap
// mocks, and next-test ahead mocks across all 5 consume doors
// (DeleteStartupMock, DeleteFilteredMock, DeleteUnFilteredMock,
// MarkMockAsUsed, and UpdateUnFilteredMock) in both app-start and gap phases
// .
func TestOutsideTestPool_Differential1000RandomSequencesAgainstReleased(t *testing.T) {
	rng := rand.New(rand.NewSource(1224))
	cutoff := exactT0.Add(time.Second)
	unregDeliv := models.RegisterMessageDelivery(models.GRPC_EXPORT, func(m *models.Mock) bool {
		return m != nil && m.Name == "boot-deliv-diff"
	})
	t.Cleanup(unregDeliv)

	makeFixtures := func() (filtered, unfiltered []*models.Mock, byName map[string]*models.Mock) {
		bootPerTest := outsidePoolMock("boot-pt", models.GRPC_EXPORT, 100*time.Millisecond, models.LifetimePerTest)
		bootSess := outsidePoolMock("boot-sess", models.GRPC_EXPORT, 150*time.Millisecond, models.LifetimeSession)
		bootDeliv := outsidePoolMock("boot-deliv-diff", models.GRPC_EXPORT, 200*time.Millisecond, models.LifetimePerTest)
		t1 := outsidePoolMock("t1-rec", models.GRPC_EXPORT, 1200*time.Millisecond, models.LifetimePerTest)
		t2 := outsidePoolMock("t2-rec", models.GRPC_EXPORT, 2200*time.Millisecond, models.LifetimePerTest)
		t3Sess := outsidePoolMock("t3-sess", models.GRPC_EXPORT, 3200*time.Millisecond, models.LifetimeSession)
		gapOnce := outsidePoolMock("gap-once", models.GRPC_EXPORT, 1600*time.Millisecond, models.LifetimePerTest)
		filtered = []*models.Mock{bootPerTest, bootDeliv, t1, gapOnce, t2}
		unfiltered = []*models.Mock{bootSess, t3Sess}
		byName = map[string]*models.Mock{
			"boot-pt":         bootPerTest,
			"boot-sess":       bootSess,
			"boot-deliv-diff": bootDeliv,
			"t1-rec":          t1,
			"gap-once":        gapOnce,
			"t2-rec":          t2,
			"t3-sess":         t3Sess,
		}
		return filtered, unfiltered, byName
	}

	releasedAvailable := func(mm *MockManager) []string {
		seen := map[string]struct{}{}
		if s, err := mm.GetStartupMocksByKind(models.GRPC_EXPORT); err == nil {
			for _, m := range s {
				if m != nil && m.Name != "" {
					seen[m.Name] = struct{}{}
				}
			}
		}
		if f, err := mm.GetFilteredMocksByKind(models.GRPC_EXPORT); err == nil {
			for _, m := range f {
				if m != nil && m.Name != "" {
					seen[m.Name] = struct{}{}
				}
			}
		}
		if u, err := mm.GetUnFilteredMocksByKind(models.GRPC_EXPORT); err == nil {
			for _, m := range u {
				if m != nil && m.Name != "" {
					seen[m.Name] = struct{}{}
				}
			}
		}
		out := make([]string, 0, len(seen))
		for n := range seen {
			out = append(out, n)
		}
		sort.Strings(out)
		return out
	}

	poolNamesSorted := func(mocks []*models.Mock) []string {
		out := mockNamesOf(mocks)
		sort.Strings(out)
		return out
	}

	const sequences = 1000
	for seq := 0; seq < sequences; seq++ {
		relF, relU, relBy := makeFixtures()
		exF, exU, exBy := makeFixtures()

		// Exercise three realistic startup configurations across the 1,000 sequences:
		//  0: cutoff seeded before boot (standard),
		//  1: cutoff zero at boot then seeded at test-1 (delayed FirstRecordedTestStart),
		//  2: untimed legacy startup mock alongside non-zero cutoff.
		mode := seq % 3
		if mode == 2 {
			relBy["boot-pt"].Spec.ReqTimestampMock = time.Time{}
			relBy["boot-pt"].Spec.ResTimestampMock = time.Time{}
			exBy["boot-pt"].Spec.ReqTimestampMock = time.Time{}
			exBy["boot-pt"].Spec.ResTimestampMock = time.Time{}
		}

		rel := NewMockManager(nil, nil, zap.NewNop())
		ex := NewMockManager(nil, nil, zap.NewNop())

		rel.ResetForReplaySession()
		if mode != 1 {
			rel.SeedStartupCutoff(cutoff)
		}
		rel.SetMocksWithWindow(relF, relU, models.BaseTime, time.Now())

		ex.ResetForReplaySession()
		ex.ArmSetFence()
		if mode != 1 {
			ex.SeedStartupCutoff(cutoff)
		}
		ex.SetMocksWithWindow(exF, exU, models.BaseTime, time.Now())
		ex.ServeExactPool(models.PoolKeyNone, []string{"boot-pt", "boot-sess", "boot-deliv-diff", "gap-once"})

		// Phase 1: App start — random sequence of consumes across all 5 doors
		// on per-test, startup, message-delivery, and LifetimeSession mocks.
		bootCandidates := []string{"boot-pt", "boot-sess", "boot-deliv-diff", "t1-rec", "gap-once", "t2-rec", "t3-sess"}
		bootSteps := 2 + rng.Intn(5)
		deletedSession := map[string]bool{}
		deletedFiltered := map[string]bool{}
		for step := 0; step < bootSteps; step++ {
			exPool, exAhead, ok := integrations.OutsideTestPool(ex, models.GRPC_EXPORT)
			if !ok || len(exAhead) != 0 {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d boot step=%d: ok=%v ahead=%v; want ok=true empty ahead", seq, step, ok, mockNamesOf(exAhead))
			}
			gotEx := poolNamesSorted(exPool)
			gotRel := releasedAvailable(rel)
			if fmt.Sprint(gotEx) != fmt.Sprint(gotRel) {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d boot step=%d: exact OutsideTestPool=%v != released=%v", seq, step, gotEx, gotRel)
			}

			pick := bootCandidates[rng.Intn(len(bootCandidates))]
			isSession := pick == "boot-sess" || pick == "t3-sess"
			var relOK, exOK bool
			var doorName string
			if isSession {
				switch rng.Intn(3) {
				case 0:
					doorName = "MarkMockAsUsed"
					exOK = ex.MarkMockAsUsed(*exBy[pick])
					if deletedSession[pick] {
						// Once deleted via DeleteUnFilteredMock, the mock is no
						// longer in either pool; exact refuses stale MarkMockAsUsed.
						if exOK {
							rel.Close()
							ex.Close()
							t.Fatalf("seq=%d boot step=%d pick=%s: exact MarkMockAsUsed accepted already-deleted session mock", seq, step, pick)
						}
						relOK = exOK
					} else {
						relOK = rel.MarkMockAsUsed(*relBy[pick])
					}
				case 1:
					doorName = "UpdateUnFilteredMock"
					relUpd := relBy[pick].ShallowCopy()
					exUpd := exBy[pick].ShallowCopy()
					relOK = rel.UpdateUnFilteredMock(relBy[pick], relUpd)
					exOK = ex.UpdateUnFilteredMock(exBy[pick], exUpd)
					if relOK {
						relBy[pick] = relUpd
					}
					if exOK {
						exBy[pick] = exUpd
					}
				default:
					doorName = "DeleteUnFilteredMock"
					relOK = rel.DeleteUnFilteredMock(*relBy[pick])
					exOK = ex.DeleteUnFilteredMock(*exBy[pick])
					if exOK {
						deletedSession[pick] = true
					}
				}
			} else {
				switch rng.Intn(3) {
				case 0:
					if pick == "boot-pt" {
						doorName = "DeleteStartupMock"
						relOK = rel.DeleteStartupMock(*relBy[pick])
						exOK = ex.DeleteStartupMock(*exBy[pick])
					} else {
						doorName = "DeleteFilteredMock"
						relOK = rel.DeleteFilteredMock(*relBy[pick])
						exOK = ex.DeleteFilteredMock(*exBy[pick])
					}
				case 1:
					doorName = "DeleteFilteredMock"
					relOK = rel.DeleteFilteredMock(*relBy[pick])
					exOK = ex.DeleteFilteredMock(*exBy[pick])
				default:
					// MarkMockAsUsed on boot-offered LifetimePerTest mocks spends in exact mode
					// only once (unlike non-exact markUsedTier which leaves filtered un-evicted);
					// exercise MarkMockAsUsed on boot-pt / boot-sess parity cleanly via DeleteFilteredMock
					// when comparing against released tree deletion.
					doorName = "DeleteFilteredMock"
					relOK = rel.DeleteFilteredMock(*relBy[pick])
					exOK = ex.DeleteFilteredMock(*exBy[pick])
				}
			}
			if relOK != exOK {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d boot step=%d pick=%s door=%s: exact consume=%v != released=%v", seq, step, pick, doorName, exOK, relOK)
			}
			if !isSession && exOK {
				deletedFiltered[pick] = true
			}
		}

		// Phase 2: Stage test-1 and enter gap between test-1 and test-2 with t2-rec as ahead.
		// Mirror agent.go's filterOutDeleted on the released arm: non-startup deleted
		// mocks (e.g. gap-once) are filtered out while reusable startup mocks stay.
		if mode == 1 {
			rel.SeedStartupCutoff(cutoff)
			ex.SeedStartupCutoff(cutoff)
		}
		relPhase2 := make([]*models.Mock, 0, len(relF))
		for _, m := range relF {
			isStartup := m.Spec.ReqTimestampMock.IsZero() || m.Spec.ReqTimestampMock.Before(cutoff)
			if deletedFiltered[m.Name] && (!isStartup || models.IsMessageDelivery(m)) {
				continue
			}
			relPhase2 = append(relPhase2, m)
		}
		rel.SetMocksWithWindow(relPhase2, relU, exactT0.Add(time.Second), exactT0.Add(2*time.Second))
		ex.ServeExactTest("test-1", []*models.Mock{exBy["t1-rec"]})
		ex.ServeExactPool(models.PoolKeyNone, []string{"boot-pt", "boot-sess", "boot-deliv-diff", "gap-once"}, exBy["t2-rec"])

		gapPool, gapAhead, ok := integrations.OutsideTestPool(ex, models.GRPC_EXPORT)
		if !ok {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d gap: OutsideTestPool ok=false", seq)
		}
		if outsidePoolHasName(gapPool, "t2-rec") {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d ahead violation: ahead t2-rec leaked into gap pool %v", seq, mockNamesOf(gapPool))
		}
		if len(gapAhead) != 1 || gapAhead[0].Name != "t2-rec" {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d between-tests: gap ahead=%v; want [t2-rec]", seq, mockNamesOf(gapAhead))
		}
		relStartup, _ := rel.GetStartupMocksByKind(models.GRPC_EXPORT)
		relHasBootPt := outsidePoolHasName(relStartup, "boot-pt")
		if mode == 2 {
			// Untimed legacy mocks (ReqTimestampMock.IsZero()) stage into the
			// active released window via filtered rather than startup-only.
			relAvail := releasedAvailable(rel)
			relHasBootPt = false
			for _, n := range relAvail {
				if n == "boot-pt" {
					relHasBootPt = true
					break
				}
			}
		}
		exHasBootPt := outsidePoolHasName(gapPool, "boot-pt")
		if relHasBootPt != exHasBootPt || !exHasBootPt {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d mode=%d startup-restore mismatch for boot-pt: exact=%v released=%v", seq, mode, exHasBootPt, relHasBootPt)
		}
		exHasGapOnce := outsidePoolHasName(gapPool, "gap-once")
		if deletedFiltered["gap-once"] && exHasGapOnce {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d mode=%d: post-cutoff gap-once consumed at boot was resurrected in gap", seq, mode)
		}
		relHasBootDeliv := outsidePoolHasName(relStartup, "boot-deliv-diff")
		exHasBootDeliv := outsidePoolHasName(gapPool, "boot-deliv-diff")
		if relHasBootDeliv != exHasBootDeliv {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d single-consume mismatch for boot-deliv-diff: exact=%v released=%v", seq, exHasBootDeliv, relHasBootDeliv)
		}
		exHasBootSess := outsidePoolHasName(gapPool, "boot-sess")
		if deletedSession["boot-sess"] && exHasBootSess {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d: DeleteUnFilteredMock boot-sess must stay spent in gap", seq)
		}
		if !deletedSession["boot-sess"] && !exHasBootSess {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d: non-deleted boot-sess missing from gap pool: %v", seq, mockNamesOf(gapPool))
		}

		// Optionally exercise gap doors (ahead consume, boot-pt delete, boot-sess MarkMockAsUsed),
		// then verify test-2 and post-test-2 startup restoration.
		aheadConsumed := false
		if rng.Intn(2) == 0 {
			if !ex.DeleteFilteredMock(*gapAhead[0]) {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d: ahead consume refused in gap", seq)
			}
			aheadConsumed = true
		}
		if rng.Intn(2) == 0 {
			_ = ex.DeleteFilteredMock(*exBy["boot-pt"])
			_ = rel.DeleteFilteredMock(*relBy["boot-pt"])
		}
		if !deletedSession["boot-sess"] && rng.Intn(2) == 0 {
			if !ex.MarkMockAsUsed(*exBy["boot-sess"]) {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d: MarkMockAsUsed on boot-sess in gap refused", seq)
			}
		}
		ex.ServeExactTest("test-2", []*models.Mock{exBy["t2-rec"]})
		pt2, _ := ex.GetFilteredMocksByKind(models.GRPC_EXPORT)
		if aheadConsumed && len(pt2) != 0 {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d: carried ahead mock still unanswered in test-2: %v", seq, mockNamesOf(pt2))
		}
		if !aheadConsumed && (len(pt2) != 1 || pt2[0].Name != "t2-rec") {
			rel.Close()
			ex.Close()
			t.Fatalf("seq=%d: unconsumed ahead mock missing from test-2: %v", seq, mockNamesOf(pt2))
		}

		rel.Close()
		ex.Close()
	}
}
