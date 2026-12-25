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
		t3Redis1 := outsidePoolMock("test3-redis-1", models.REDIS, 3*time.Second, models.LifetimePerTest)
		t3Redis2 := outsidePoolMock("test3-redis-2", models.REDIS, 3100*time.Millisecond, models.LifetimePerTest)
		t3Redis3 := outsidePoolMock("test3-redis-3", models.REDIS, 3200*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{boot, t3Generic, t3Redis1, t3Redis2, t3Redis3}, nil, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-gen"})

		// Keeping door UpdateUnFilteredMock never refuses and never removes
		// non-delivery recordings outside a test; used recordings stay in the
		// pool after unused ones so extra polls repeat the last answer.
		genPool, _, ok := integrations.OutsideTestPool(mm, models.GENERIC)
		if !ok || !outsidePoolHasName(genPool, "test3-gen") {
			t.Fatalf("app-start generic pool = %v (ok=%v); want test3-gen", mockNamesOf(genPool), ok)
		}
		updated := t3Generic.ShallowCopy()
		updated.TestModeInfo.IsFiltered = false
		if !mm.UpdateUnFilteredMock(t3Generic, updated) {
			t.Fatal("app-start: UpdateUnFilteredMock refused bootOffered filtered generic mock")
		}
		if !mm.UpdateUnFilteredMock(updated, updated.ShallowCopy()) {
			t.Fatal("app-start: repeat UpdateUnFilteredMock outside a test must not refuse")
		}
		genAfter, _, _ := integrations.OutsideTestPool(mm, models.GENERIC)
		if !outsidePoolHasName(genAfter, "test3-gen") {
			t.Fatalf("app-start: keeping-door test3-gen disappeared from app-start pool: %v", mockNamesOf(genAfter))
		}

		// Keeping door MarkMockAsUsed walks 3 recorded polls in recorded order
		// and then repeats the last answer across 10 total polls (1, 2, 3, 3, ...).
		wantSeq := []string{
			"test3-redis-1", "test3-redis-2", "test3-redis-3",
			"test3-redis-3", "test3-redis-3", "test3-redis-3",
			"test3-redis-3", "test3-redis-3", "test3-redis-3", "test3-redis-3",
		}
		for poll := 0; poll < len(wantSeq); poll++ {
			redisPool, _, ok := integrations.OutsideTestPool(mm, models.REDIS)
			if !ok || len(redisPool) != 3 {
				t.Fatalf("poll %d: redis pool = %v (ok=%v); want 3 mocks", poll, mockNamesOf(redisPool), ok)
			}
			if redisPool[0].Name != wantSeq[poll] {
				t.Fatalf("poll %d: first candidate = %s (pool=%v); want %s", poll, redisPool[0].Name, mockNamesOf(redisPool), wantSeq[poll])
			}
			if !mm.MarkMockAsUsed(*redisPool[0]) {
				t.Fatalf("poll %d: MarkMockAsUsed(%s) refused outside a test", poll, redisPool[0].Name)
			}
		}

		// test-3 still receives its own fresh copies when test-3 opens.
		mm.ServeExactTest("test-3", []*models.Mock{t3Generic, t3Redis1})
		ptGen, _ := mm.GetFilteredMocksByKind(models.GENERIC)
		ptRed, _ := mm.GetFilteredMocksByKind(models.REDIS)
		if len(ptGen) != 1 || ptGen[0].Name != "test3-gen" || len(ptRed) != 1 || ptRed[0].Name != "test3-redis-1" {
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

	t.Run("ServeExactBackground_spendsAsPool_stays_spent_across_test1_even_with_cutoff", func(t *testing.T) {
		bootUsed := outsidePoolMock("boot-bg-used", models.REDIS, 100*time.Millisecond, models.LifetimeSession)
		bootUpd := outsidePoolMock("boot-bg-upd", models.GENERIC, 120*time.Millisecond, models.LifetimeSession)
		bootInTest := outsidePoolMock("boot-bg-intest", models.HTTP, 140*time.Millisecond, models.LifetimeSession)
		bootInTest.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("POST"), URL: "http://deps/orders"}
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

		// Test-1 opens -> background-routed (spendsAsPool) mocks consumed at
		// app start stay spent in the gap even with SeedStartupCutoff, while
		// an ordinary write consumed inside test-1 spends in test-1's per-test
		// view (refusing a second consume in test-1) without spending the gap.
		mm.ServeExactTest("test-1", []*models.Mock{t1Owned})
		if !mm.MarkMockAsUsed(*bootInTest) {
			t.Fatal("precondition: boot-bg-intest must be consumable inside test-1")
		}
		if mm.MarkMockAsUsed(*bootInTest) {
			t.Fatal("boot-bg-intest must refuse a second consume inside test-1")
		}
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		redisGap, _, _ := integrations.OutsideTestPool(mm, models.REDIS)
		if outsidePoolHasName(redisGap, "boot-bg-used") {
			t.Fatalf("background-routed MarkMockAsUsed pool mock must stay spent across test-1: %v", mockNamesOf(redisGap))
		}
		genGap, _, _ := integrations.OutsideTestPool(mm, models.GENERIC)
		if outsidePoolHasName(genGap, "boot-bg-upd") {
			t.Fatalf("background-routed UpdateUnFilteredMock pool mock must stay spent across test-1: %v", mockNamesOf(genGap))
		}

		// Next test boundary keeps the app-start spent mock spent in the gap.
		mm.ServeExactTest("test-2", nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		redisGap2, _, _ := integrations.OutsideTestPool(mm, models.REDIS)
		if outsidePoolHasName(redisGap2, "boot-bg-used") {
			t.Fatalf("app-start spent background pool mock leaked back after test-2: %v", mockNamesOf(redisGap2))
		}
	})

	t.Run("in_test_background_consume_settling_after_test_end_is_not_restored", func(t *testing.T) {
		bootBG := outsidePoolMock("boot-bg-late", models.HTTP, 100*time.Millisecond, models.LifetimeSession)
		bootBG.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("POST"), URL: "http://deps/orders"}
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
		heldInTest2, _ := mm.HoldToRound(callInTest)
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-bg-late"})
		if !heldInTest.MarkMockAsUsed(*bootBG) {
			t.Fatal("precondition: held in-test background consume failed")
		}
		// A second held call read in test-1 sees test-1's per-test spend and is refused.
		if heldInTest2.MarkMockAsUsed(*bootBG) {
			t.Fatal("second held in-test background consume wrongly succeeded")
		}
		// Next test starts fresh per test.
		mm.ServeExactTest("test-2", nil)
		if !mm.MarkMockAsUsed(*bootBG) || mm.MarkMockAsUsed(*bootBG) {
			t.Fatal("test-2 must get boot-bg-late fresh once and refuse second")
		}
	})

	t.Run("DeleteFilteredMock_restores_startup_LifetimeSession_and_LifetimePerTest", func(t *testing.T) {
		bootSess := outsidePoolMock("boot-sess-flt", models.HTTP2, 100*time.Millisecond, models.LifetimeSession)
		bootPerTest := outsidePoolMock("boot-pertest-flt", models.HTTP2, 120*time.Millisecond, models.LifetimePerTest)
		t1Rec := outsidePoolMock("t1-h2", models.HTTP2, 1100*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{bootPerTest, t1Rec}, []*models.Mock{bootSess}, models.BaseTime, time.Now())
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-sess-flt", "boot-pertest-flt"})

		if !mm.DeleteFilteredMock(*bootSess) || !mm.DeleteFilteredMock(*bootPerTest) {
			t.Fatal("precondition: DeleteFilteredMock refused startup mocks at app start")
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-sess-flt", "boot-pertest-flt"})

		pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP2)
		if !ok || !outsidePoolHasName(pool, "boot-sess-flt") || !outsidePoolHasName(pool, "boot-pertest-flt") {
			t.Fatalf("startup-restore: DeleteFilteredMock must restore startup LifetimeSession and LifetimePerTest mocks; got %v", mockNamesOf(pool))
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

		// Case (d): keeping door MarkMockAsUsed at zero-cutoff boot (non-
		// background-routed set) never removes recordings from OutsideTestPool:
		// unused recordings stay first and used recordings repeat in reverse
		// recorded order (latest first), while under background routing
		// (spendsAsPool, Case (e)) a background-pool mock still spends once.
		mmUsage := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmUsage.Close)
		mmUsage.ResetForReplaySession()
		mmUsage.ArmSetFence()
		mmUsage.SetMocksWithWindow([]*models.Mock{bootEarly, gapLate, t1Rec}, nil, models.BaseTime, time.Now())
		mmUsage.ServeExactPool(models.PoolKeyNone, []string{"boot-early", "gap-late"})
		if !mmUsage.MarkMockAsUsed(*bootEarly) || !mmUsage.MarkMockAsUsed(*bootEarly) {
			t.Fatal("precondition: keeping-door MarkMockAsUsed at boot must never refuse")
		}
		midPool, _, ok := integrations.OutsideTestPool(mmUsage, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(midPool, "boot-early") || !outsidePoolHasName(midPool, "gap-late") {
			t.Fatalf("keeping-door mocks must stay in OutsideTestPool: pool=%v", mockNamesOf(midPool))
		}
		// Unused gap-late must precede used boot-early.
		if midPool[0].Name != "gap-late" {
			t.Fatalf("unused mock must precede used mock in OutsideTestPool: pool=%v", mockNamesOf(midPool))
		}
		mmUsage.SeedStartupCutoff(exactT0.Add(time.Second))
		mmUsage.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mmUsage.ServeExactPool(models.PoolKeyNone, []string{"boot-early", "gap-late"})
		usagePool, _, ok := integrations.OutsideTestPool(mmUsage, models.GRPC_EXPORT)
		if !ok || !outsidePoolHasName(usagePool, "boot-early") || !outsidePoolHasName(usagePool, "gap-late") {
			t.Fatalf("keeping-door pool mocks must remain available in gap: pool=%v", mockNamesOf(usagePool))
		}

		// Case (e): background-routed pool mock consumed at boot (both with
		// zero cutoff and with SeedStartupCutoff set) stays spent across test-1.
		for _, withCutoff := range []bool{false, true} {
			mmBg := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmBg.Close)
			mmBg.ResetForReplaySession()
			mmBg.ArmSetFence()
			if withCutoff {
				mmBg.SeedStartupCutoff(exactT0.Add(time.Second))
			}
			mmBg.SetMocksWithWindow([]*models.Mock{bootEarly, t1Rec}, nil, models.BaseTime, time.Now())
			mmBg.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-early"}, nil)
			mmBg.ServeExactPool(models.PoolKeyNone, []string{"boot-early"})
			if !mmBg.MarkMockAsUsed(*bootEarly) {
				t.Fatalf("withCutoff=%v: precondition background-routed MarkMockAsUsed failed", withCutoff)
			}
			mmBg.ServeExactTest("test-1", []*models.Mock{t1Rec})
			mmBg.ServeExactPool(models.PoolKeyNone, []string{"boot-early"})
			bgPool, _, _ := integrations.OutsideTestPool(mmBg, models.GRPC_EXPORT)
			if outsidePoolHasName(bgPool, "boot-early") {
				t.Fatalf("withCutoff=%v: background-routed pool mock consumed at boot must stay spent: pool=%v", withCutoff, mockNamesOf(bgPool))
			}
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
	repeatHits := 0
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
		bootSteps := 8 + rng.Intn(6)
		deletedSession := map[string]bool{}
		deletedFiltered := map[string]bool{}
		usedByKeep := map[string]bool{}
		// Tier + timestamp order of boot candidates returned by outsideTestPoolIn:
		// startup/filtered in timestamp order, then unfiltered in timestamp order.
		// Once every remaining candidate has been used via a keeping door, outsidePoolOrder
		// repeats the latest-timestamp remaining candidate first.
		poolOrder := []string{"boot-pt", "boot-deliv-diff", "t1-rec", "gap-once", "t2-rec", "boot-sess", "t3-sess"}
		latestOrder := []string{"t3-sess", "t2-rec", "gap-once", "t1-rec", "boot-deliv-diff", "boot-sess", "boot-pt"}
		nextExpected := func() (string, bool) {
			for _, name := range poolOrder {
				if deletedSession[name] || deletedFiltered[name] || usedByKeep[name] {
					continue
				}
				return name, false
			}
			for _, name := range latestOrder {
				if deletedSession[name] || deletedFiltered[name] {
					continue
				}
				return name, true
			}
			return "", false
		}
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
			wantNext, repeated := nextExpected()
			if repeated {
				repeatHits++
			}
			gotNext := ""
			if len(exPool) > 0 {
				gotNext = exPool[0].Name
			}
			if gotNext != wantNext {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d boot step=%d: next answer exPool[0]=%q != expected %q (repeated=%v pool=%v)", seq, step, gotNext, wantNext, repeated, mockNamesOf(exPool))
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
						if exOK {
							usedByKeep[pick] = true
						}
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
						usedByKeep[pick] = true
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
				var deleted bool
				if pick == "boot-deliv-diff" {
					// Message deliveries stay single-use on delete doors in both modes.
					doorName = "DeleteFilteredMock"
					relOK = rel.DeleteFilteredMock(*relBy[pick])
					exOK = ex.DeleteFilteredMock(*exBy[pick])
					deleted = exOK
				} else {
					switch rng.Intn(4) {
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
						deleted = exOK
					case 1:
						doorName = "DeleteFilteredMock"
						relOK = rel.DeleteFilteredMock(*relBy[pick])
						exOK = ex.DeleteFilteredMock(*exBy[pick])
						deleted = exOK
					case 2:
						doorName = "MarkMockAsUsed"
						exOK = ex.MarkMockAsUsed(*exBy[pick])
						if deletedFiltered[pick] {
							// Once deleted by a delete door, exact refuses stale MarkMockAsUsed.
							if exOK {
								rel.Close()
								ex.Close()
								t.Fatalf("seq=%d boot step=%d pick=%s: exact MarkMockAsUsed accepted already-deleted per-test mock", seq, step, pick)
							}
							relOK = exOK
						} else {
							relOK = rel.MarkMockAsUsed(*relBy[pick])
							if exOK {
								usedByKeep[pick] = true
							}
						}
					default:
						// Call UpdateUnFilteredMock directly on the per-test recording.
						// Intentional difference from released: released returns false
						// for a mock absent from unfiltered, whereas exact accepts
						// unspent staged mocks outside a test and refuses already-deleted ones.
						doorName = "UpdateUnFilteredMock"
						relUpd := relBy[pick].ShallowCopy()
						exUpd := exBy[pick].ShallowCopy()
						relOK = rel.UpdateUnFilteredMock(relBy[pick], relUpd)
						exOK = ex.UpdateUnFilteredMock(exBy[pick], exUpd)
						if relOK {
							rel.Close()
							ex.Close()
							t.Fatalf("seq=%d boot step=%d pick=%s: released UpdateUnFilteredMock unexpectedly accepted per-test mock", seq, step, pick)
						}
						wantExOK := !deletedFiltered[pick]
						if exOK != wantExOK {
							rel.Close()
							ex.Close()
							t.Fatalf("seq=%d boot step=%d pick=%s: exact UpdateUnFilteredMock=%v; want %v", seq, step, pick, exOK, wantExOK)
						}
						if exOK {
							exBy[pick] = exUpd
							usedByKeep[pick] = true
						}
						relOK = exOK
					}
				}
				if deleted {
					deletedFiltered[pick] = true
				}
			}
			if relOK != exOK {
				rel.Close()
				ex.Close()
				t.Fatalf("seq=%d boot step=%d pick=%s door=%s: exact consume=%v != released=%v", seq, step, pick, doorName, exOK, relOK)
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
	if repeatHits == 0 {
		t.Fatal("differential test never reached repeat-last-answer branch (latestOrder); increase bootSteps")
	}
}

// TestOutsideTestPool_ConsumedPerTestMockNotReoffered_NextvalSequence verifies
// with the real MockManager that a repeated startup sequence (such as
// "SELECT nextval" recorded with [1, 51]) answers:
//   - MarkMockAsUsed (keeping door): [1, 51, 51, 51] — unused first in
//     recorded order, then repeating the last answer without refusing.
//   - DeleteFilteredMock (delete door): [1, 51] single-use, then restored at
//     the next staging boundary.
//   - ScopedMockReplay_MarkMockAsUsed: keeping door preserves the group in
//     recorded order so the released cursor walks [1, 51, 51, 51].
func TestOutsideTestPool_ConsumedPerTestMockNotReoffered_NextvalSequence(t *testing.T) {
	for _, door := range []string{"MarkMockAsUsed", "DeleteFilteredMock", "ScopedMockReplay_MarkMockAsUsed"} {
		t.Run(door, func(t *testing.T) {
			nextval1 := outsidePoolMock("nextval-1", models.PostgresV3, 100*time.Millisecond, models.LifetimePerTest)
			nextval51 := outsidePoolMock("nextval-51", models.PostgresV3, 200*time.Millisecond, models.LifetimePerTest)
			t1Rec := outsidePoolMock("t1-rec", models.PostgresV3, 1500*time.Millisecond, models.LifetimePerTest)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()

			if door == "ScopedMockReplay_MarkMockAsUsed" {
				mm.SetExactMatching(true)
				mm.SetScopedSuite(true)
				mm.SetMocksWithWindow([]*models.Mock{nextval1, nextval51, t1Rec}, nil, models.BaseTime, time.Now())

				// unscopedOutsidePool orders unused recordings first and used
				// recordings last (latest first), so picking the first matching
				// recording yields [nextval-1, nextval-51, nextval-51, nextval-51]
				// without any cursor or parser index.
				want := []string{"nextval-1", "nextval-51", "nextval-51", "nextval-51"}
				for call := 0; call < len(want); call++ {
					pool, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
					if !ok || len(pool) < 2 {
						t.Fatalf("call %d pool=%v ok=%v; want >=2 mocks", call, mockNamesOf(pool), ok)
					}
					var picked *models.Mock
					for _, mk := range pool {
						if mk.Name == "nextval-1" || mk.Name == "nextval-51" {
							picked = mk
							break
						}
					}
					if picked == nil || picked.Name != want[call] {
						t.Fatalf("call %d first matching nextval = %v (pool=%v); want %s", call, picked, mockNamesOf(pool), want[call])
					}
					if !mm.MarkMockAsUsed(*picked) {
						t.Fatalf("call %d MarkMockAsUsed(%s) failed", call, picked.Name)
					}
				}
				return
			}

			mm.ArmSetFence()
			mm.SeedStartupCutoff(exactT0.Add(time.Second))
			mm.SetMocksWithWindow([]*models.Mock{nextval1, nextval51, t1Rec}, nil, models.BaseTime, time.Now())
			mm.ServeExactPool(models.PoolKeyNone, []string{"nextval-1", "nextval-51"})

			rev0, hasRev := integrations.OutsidePoolRevision(mm, models.PostgresV3)
			if !hasRev || rev0 == 0 {
				t.Fatalf("OutsidePoolRevision = (%d, %v); want non-zero, true", rev0, hasRev)
			}

			if door == "MarkMockAsUsed" {
				// Keeping door: unused matching recordings first in recorded order,
				// then repeats the last matching answer [1, 51, 51, 51] while
				// unrelated unused mocks (t1-rec) remain untouched.
				want := []string{"nextval-1", "nextval-51", "nextval-51", "nextval-51"}
				for call := 0; call < len(want); call++ {
					pool, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
					if !ok || len(pool) < 2 {
						t.Fatalf("call %d pool=%v ok=%v; want >=2 mocks", call, mockNamesOf(pool), ok)
					}
					var picked *models.Mock
					for _, mk := range pool {
						if mk.Name == "nextval-1" || mk.Name == "nextval-51" {
							picked = mk
							break
						}
					}
					if picked == nil || picked.Name != want[call] {
						t.Fatalf("call %d first matching nextval = %v (pool=%v); want %s", call, picked, mockNamesOf(pool), want[call])
					}
					if !mm.MarkMockAsUsed(*picked) {
						t.Fatalf("call %d MarkMockAsUsed(%s) refused", call, picked.Name)
					}
					if revNow, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3); revNow != rev0 {
						t.Fatalf("call %d OutsidePoolRevision bumped on keeping consume (%d -> %d)", call, rev0, revNow)
					}
				}
				return
			}

			// Delete door: single-use [1, 51] then restored at next staging boundary.
			pool1, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !ok || len(pool1) < 2 || pool1[0].Name != "nextval-1" || pool1[1].Name != "nextval-51" {
				t.Fatalf("call 1 pool=%v ok=%v; want nextval-1 then nextval-51 first", mockNamesOf(pool1), ok)
			}
			if !mm.DeleteFilteredMock(*pool1[0]) {
				t.Fatal("call 1 DeleteFilteredMock failed")
			}
			if revAfter1, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3); revAfter1 != rev0 {
				t.Fatalf("OutsidePoolRevision bumped on consume (%d -> %d); must stay constant", rev0, revAfter1)
			}
			pool2, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !ok || outsidePoolHasName(pool2, "nextval-1") || len(pool2) < 1 || pool2[0].Name != "nextval-51" {
				t.Fatalf("call 2 pool=%v ok=%v; want nextval-1 gone and nextval-51 first", mockNamesOf(pool2), ok)
			}
			if !mm.DeleteFilteredMock(*pool2[0]) {
				t.Fatal("call 2 DeleteFilteredMock failed")
			}
			pool3, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !ok || outsidePoolHasName(pool3, "nextval-1") || outsidePoolHasName(pool3, "nextval-51") {
				t.Fatalf("call 3 pool=%v ok=%v; want both nextval recordings spent", mockNamesOf(pool3), ok)
			}

			// Next staging boundary restores startup-band [nextval-1, nextval-51] AND bumps PostgresV3 revision.
			mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
			mm.ServeExactPool(models.PoolKeyNone, []string{"nextval-1", "nextval-51"})
			revAfterRestore, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
			if revAfterRestore <= rev0 {
				t.Fatalf("OutsidePoolRevision after staging/restore = %d; want > %d", revAfterRestore, rev0)
			}
			poolRestored, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
			if !ok || len(poolRestored) != 2 || !outsidePoolHasName(poolRestored, "nextval-1") || !outsidePoolHasName(poolRestored, "nextval-51") {
				t.Fatalf("restored pool=%v ok=%v; want both nextval-1 and nextval-51 restored", mockNamesOf(poolRestored), ok)
			}
		})
	}
}

// TestOutsidePoolRevision_StableAcross1000BootConsumesAndBumpsOnAddOrRestore
// seeds 1,000 startup LifetimePerTest recordings into the real MockManager and
// proves that:
//   - Consuming all 1,000 recordings outside a test (mix of DeleteFilteredMock
//     and MarkMockAsUsed) leaves OutsidePoolRevision strictly unchanged (0
//     index rebuilds), while every consumed recording is immediately omitted
//     from OutsideTestPool / reported by MockSpent.
//   - Staging/adding recordings or restoring startup recordings strictly
//     advances OutsidePoolRevision, and heldScope / scopedMockDb forward it.
func TestOutsidePoolRevision_StableAcross1000BootConsumesAndBumpsOnAddOrRestore(t *testing.T) {
	const N = 1000
	mocks := make([]*models.Mock, N+1)
	names := make([]string, N)
	for i := 0; i < N; i++ {
		name := fmt.Sprintf("boot-row-%04d", i)
		names[i] = name
		mocks[i] = outsidePoolMock(name, models.PostgresV3, time.Duration(i+1)*time.Microsecond, models.LifetimePerTest)
	}
	t1Rec := outsidePoolMock("t1-rec", models.PostgresV3, 2*time.Second, models.LifetimePerTest)
	mocks[N] = t1Rec

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, names)

	revBoot, ok := integrations.OutsidePoolRevision(mm, models.PostgresV3)
	if !ok || revBoot == 0 {
		t.Fatalf("initial OutsidePoolRevision = (%d, %v); want >0, true", revBoot, ok)
	}

	// Verify heldScope and scopedMockDb forward the exact same revision.
	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	if hRev, hOK := integrations.OutsidePoolRevision(held, models.PostgresV3); !hOK || hRev != revBoot {
		t.Fatalf("heldScope OutsidePoolRevision = (%d, %v); want (%d, true)", hRev, hOK, revBoot)
	}
	scoped := &scopedMockDb{MockMemDb: mm}
	if sRev, sOK := integrations.OutsidePoolRevision(scoped, models.PostgresV3); !sOK || sRev != revBoot {
		t.Fatalf("scopedMockDb OutsidePoolRevision = (%d, %v); want (%d, true)", sRev, sOK, revBoot)
	}

	// Build a single parser-style index once at revBoot, then consume all 1,000
	// boot recordings alternating DeleteFilteredMock and MarkMockAsUsed.
	// At app start, OutsideTestPool returns all staged mocks (1,000 boot rows + t1-rec).
	pool, _, poolOK := integrations.OutsideTestPool(mm, models.PostgresV3)
	if !poolOK || len(pool) != N+1 {
		t.Fatalf("initial boot pool len=%d ok=%v; want %d, true", len(pool), poolOK, N+1)
	}
	rebuilds := 0
	for i := 0; i < N; i++ {
		if !mm.DeleteFilteredMock(*pool[i]) {
			t.Fatalf("row %d DeleteFilteredMock failed", i)
		}
		if !mm.MockSpent(pool[i].Name) {
			t.Fatalf("row %d (%s) not reported spent immediately after delete", i, pool[i].Name)
		}
		curRev, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
		if curRev != revBoot {
			rebuilds++
		}
	}
	if rebuilds != 0 {
		t.Fatalf("OutsidePoolRevision changed %d times across %d boot consumes; want 0", rebuilds, N)
	}

	// Per-kind isolation: bumping PostgresV3 revision (as UnfilteredWindow or
	// kind-scoped startup restore does) MUST NOT advance HTTP's revision, while
	// OutsidePoolRevision("") (global + all kinds) MUST advance.
	httpRevBefore, _ := integrations.OutsidePoolRevision(mm, models.HTTP)
	pgRevBefore, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
	allRevBefore, _ := integrations.OutsidePoolRevision(mm, "")
	mm.bumpOutsidePoolRevisionKind(models.PostgresV3)
	httpRevAfter, _ := integrations.OutsidePoolRevision(mm, models.HTTP)
	pgRevAfter, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
	allRevAfter, _ := integrations.OutsidePoolRevision(mm, "")
	if pgRevAfter <= pgRevBefore {
		t.Fatalf("PostgresV3 OutsidePoolRevision did not bump: %d -> %d", pgRevBefore, pgRevAfter)
	}
	if httpRevAfter != httpRevBefore {
		t.Fatalf("HTTP OutsidePoolRevision bumped on PostgresV3 kind event: %d -> %d; want unchanged", httpRevBefore, httpRevAfter)
	}
	if allRevAfter <= allRevBefore {
		t.Fatalf("all-kind OutsidePoolRevision(\"\") did not bump on PostgresV3 kind event: %d -> %d", allRevBefore, allRevAfter)
	}

	afterPool, _, afterOK := integrations.OutsideTestPool(mm, models.PostgresV3)
	if !afterOK || len(afterPool) != 1 || afterPool[0].Name != "t1-rec" {
		t.Fatalf("boot pool after 1,000 consumes has len=%d ok=%v; want only [t1-rec]", len(afterPool), afterOK)
	}

	// Verify O(restored) lastStagingSpend index: restoring 1,000 startup rows
	// emits exact TakeRestored entries pointing at each TakeSpent index without
	// scanning the take log.
	mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
	mm.ServeExactPool(models.PoolKeyNone, names)
	mm.exact.round.mu.Lock()
	remSpend := len(mm.exact.round.log.lastStagingSpend)
	mm.exact.round.mu.Unlock()
	if remSpend != 0 {
		t.Fatalf("lastStagingSpend still has %d entries after restoring all %d startup takes; want 0", remSpend, N)
	}
	revAfterTest1, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
	if revAfterTest1 <= revBoot {
		t.Fatalf("OutsidePoolRevision after restore = %d; want > %d", revAfterTest1, revBoot)
	}
	restoredPool, _, restoredOK := integrations.OutsideTestPool(mm, models.PostgresV3)
	if !restoredOK || len(restoredPool) != N {
		t.Fatalf("restored pool len=%d ok=%v; want %d, true", len(restoredPool), restoredOK, N)
	}

	// Staging a new set MUST bump revision again.
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, time.Now())
	revAfterAdd, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
	if revAfterAdd <= revAfterTest1 {
		t.Fatalf("OutsidePoolRevision after SetMocksWithWindow = %d; want > %d", revAfterAdd, revAfterTest1)
	}
}

// TestOutsideTestPool_ScopedMockReplay_AtomicSingleServeAndRevision verifies:
//   - In scoped mock replay (no exact view), the three delete doors and
//     message deliveries are single-use (second call refused, MockSpent and
//     Spent report true, and every read door omits the spent recording).
//   - The two keeping doors (MarkMockAsUsed, UpdateUnFilteredMock) on ordinary
//     recordings never refuse and never set unscopedSpent, leaving the pool in
//     recorded order for the released cursor.
//   - Worker scope transitions on scopedMockDb (both worker-allow src and live
//     starts.Default registry) advance OutsidePoolRevision while individual
//     consumes do not.
func TestOutsideTestPool_ScopedMockReplay_AtomicSingleServeAndRevision(t *testing.T) {
	t.Run("delete_doors_and_delivery_single_use_hidden_from_all_reads", func(t *testing.T) {
		for _, door := range []string{"DeleteFilteredMock", "DeleteStartupMock", "DeleteUnFilteredMock", "Delivery_MarkMockAsUsed"} {
			t.Run(door, func(t *testing.T) {
				r1 := outsidePoolMock("boot-seq-1", models.PostgresV3, 100*time.Millisecond, models.LifetimePerTest)
				r2 := outsidePoolMock("boot-seq-51", models.PostgresV3, 200*time.Millisecond, models.LifetimePerTest)
				r1.Spec.Metadata["nextval"] = "1"
				r2.Spec.Metadata["nextval"] = "51"
				if door == "Delivery_MarkMockAsUsed" {
					unreg := models.RegisterMessageDelivery(models.PostgresV3, func(m *models.Mock) bool {
						return m != nil && (m.Name == "boot-seq-1" || m.Name == "boot-seq-51")
					})
					t.Cleanup(unreg)
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				revOff, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
				mm.SetExactMatching(true)
				revMatch, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
				if revMatch <= revOff {
					t.Fatalf("SetExactMatching(true) did not bump OutsidePoolRevision: %d -> %d", revOff, revMatch)
				}
				mm.SetScopedSuite(true)
				revScoped, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
				if revScoped <= revMatch {
					t.Fatalf("SetScopedSuite(true) did not bump OutsidePoolRevision: %d -> %d", revMatch, revScoped)
				}
				mm.SetMocksWithWindow(nil, []*models.Mock{r1, r2}, models.BaseTime, time.Now())

				rev0, ok := integrations.OutsidePoolRevision(mm, models.PostgresV3)
				if !ok || rev0 == 0 {
					t.Fatalf("initial OutsidePoolRevision = (%d, %v)", rev0, ok)
				}
				pool1, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
				if !ok || len(pool1) != 2 {
					t.Fatalf("initial pool len=%d ok=%v; want 2, true", len(pool1), ok)
				}

				consume := func(mk *models.Mock) bool {
					switch door {
					case "DeleteFilteredMock":
						return mm.DeleteFilteredMock(*mk)
					case "DeleteStartupMock":
						return mm.DeleteStartupMock(*mk)
					case "DeleteUnFilteredMock":
						return mm.DeleteUnFilteredMock(*mk)
					default:
						return mm.MarkMockAsUsed(*mk)
					}
				}
				if !consume(pool1[0]) {
					t.Fatalf("first %s on %s failed", door, pool1[0].Name)
				}
				if consume(pool1[0]) {
					t.Fatalf("second %s on already-spent %s succeeded; must refuse", door, pool1[0].Name)
				}
				if !mm.MockSpent(pool1[0].Name) || !mm.Spent(pool1[0]) {
					t.Fatalf("MockSpent/Spent(%s) = (%v, %v); want (true, true)", pool1[0].Name, mm.MockSpent(pool1[0].Name), mm.Spent(pool1[0]))
				}
				// Every read door must omit what the door refused.
				sessAll, _ := mm.GetSessionMocks()
				if outsidePoolHasName(sessAll, pool1[0].Name) {
					t.Fatalf("GetSessionMocks still offered refused mock %s: %v", pool1[0].Name, mockNamesOf(sessAll))
				}
				unfByKind, _ := mm.GetUnFilteredMocksByKind(models.PostgresV3)
				if outsidePoolHasName(unfByKind, pool1[0].Name) {
					t.Fatalf("GetUnFilteredMocksByKind still offered refused mock %s: %v", pool1[0].Name, mockNamesOf(unfByKind))
				}
				heldCall := mm.MarkCallRound()
				heldView, _ := mm.HoldToRound(heldCall)
				if sg, okSG := heldView.(integrations.StagingGenerations); !okSG || !sg.MockSpent(pool1[0].Name) {
					t.Fatalf("heldScope.MockSpent(%s) = (ok=%v); want true after %s with v==nil", pool1[0].Name, okSG, door)
				}
				if rev1, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3); rev1 != rev0 {
					t.Fatalf("OutsidePoolRevision changed on %s: %d -> %d", door, rev0, rev1)
				}
				pool2, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
				if !ok || len(pool2) != 1 || pool2[0].Spec.Metadata["nextval"] != "51" {
					t.Fatalf("second pool = %v (ok=%v); want only [boot-seq-51]", mockNamesOf(pool2), ok)
				}
				if !consume(pool2[0]) || consume(pool2[0]) {
					t.Fatalf("second recording %s must succeed once and refuse repeat", door)
				}
			})
		}
	})

	t.Run("keeping_doors_never_refuse_and_preserve_group_for_cursor", func(t *testing.T) {
		for _, door := range []string{"MarkMockAsUsed", "UpdateUnFilteredMock"} {
			t.Run(door, func(t *testing.T) {
				r1 := outsidePoolMock("boot-seq-1", models.PostgresV3, 100*time.Millisecond, models.LifetimePerTest)
				r2 := outsidePoolMock("boot-seq-2", models.PostgresV3, 200*time.Millisecond, models.LifetimePerTest)
				r3 := outsidePoolMock("boot-seq-3", models.PostgresV3, 300*time.Millisecond, models.LifetimePerTest)

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SetExactMatching(true)
				mm.SetScopedSuite(true)
				mm.SetMocksWithWindow(nil, []*models.Mock{r1, r2, r3}, models.BaseTime, time.Now())

				rev0, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
				want := []string{"boot-seq-1", "boot-seq-2", "boot-seq-3", "boot-seq-3", "boot-seq-3"}
				for step := 0; step < len(want); step++ {
					pool, _, ok := integrations.OutsideTestPool(mm, models.PostgresV3)
					if !ok || len(pool) != 3 {
						t.Fatalf("step %d pool=%v ok=%v; want 3 mocks", step, mockNamesOf(pool), ok)
					}
					if pool[0].Name != want[step] {
						t.Fatalf("step %d pool[0]=%s (full=%v); want %s", step, pool[0].Name, mockNamesOf(pool), want[step])
					}
					if door == "MarkMockAsUsed" {
						if !mm.MarkMockAsUsed(*pool[0]) {
							t.Fatalf("step %d MarkMockAsUsed refused", step)
						}
					} else {
						upd := pool[0].ShallowCopy()
						if !mm.UpdateUnFilteredMock(pool[0], upd) {
							t.Fatalf("step %d UpdateUnFilteredMock refused", step)
						}
					}
					if mm.MockSpent(pool[0].Name) || mm.Spent(pool[0]) {
						t.Fatalf("step %d keeping door %s marked %s spent", step, door, pool[0].Name)
					}
					if revNow, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3); revNow != rev0 {
						t.Fatalf("step %d keeping door %s bumped OutsidePoolRevision", step, door)
					}
				}
			})
		}
	})

	t.Run("scopedMockDb_per_process_and_per_worker_return_ElsewhereGeneration", func(t *testing.T) {
		r1 := outsidePoolMock("boot-live-1", models.PostgresV3, 100*time.Millisecond, models.LifetimePerTest)
		r2 := outsidePoolMock("boot-live-2", models.PostgresV3, 150*time.Millisecond, models.LifetimePerTest)
		t1 := outsidePoolMock("t1-owned", models.PostgresV3, 200*time.Millisecond, models.LifetimePerTest)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow([]*models.Mock{r1, r2, t1}, nil, models.BaseTime, time.Now())

		// Allow-list scopedMockDb backed by Proxy (parallel test workers):
		// must return distinct per-view non-kept values (>= ElsewhereGeneration)
		// that stay identical across repeated reads of one view, while two
		// parallel worker views receive distinct non-kept values.
		p := &Proxy{}
		p.SetMappedUniverse([]string{"t1-owned"})
		scopedSrc := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{4242}, born: p.scopeSeq}
		scopedSrc2 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{4243}, born: p.scopeSeq}
		revSrc0, ok := integrations.OutsidePoolRevision(scopedSrc, models.PostgresV3)
		if !ok || revSrc0 < integrations.ElsewhereGeneration || integrations.KeptGeneration(revSrc0) {
			t.Fatalf("scopedSrc rev=(%d, %v); want non-kept >= ElsewhereGeneration", revSrc0, ok)
		}
		if revSrcAgain, _ := integrations.OutsidePoolRevision(scopedSrc, models.PostgresV3); revSrcAgain != revSrc0 {
			t.Fatalf("two reads of one scopedSrc view differed: %d vs %d", revSrc0, revSrcAgain)
		}
		revSrcOther, _ := integrations.OutsidePoolRevision(scopedSrc2, models.PostgresV3)
		if integrations.KeptGeneration(revSrcOther) || revSrcOther == revSrc0 {
			t.Fatalf("distinct worker views collided or kept: w1=%d w2=%d", revSrc0, revSrcOther)
		}
		// Keeping door never refuses outside test; delete door spends once.
		if !scopedSrc.MarkMockAsUsed(*r1) || !scopedSrc.MarkMockAsUsed(*r1) {
			t.Fatal("scopedSrc keeping MarkMockAsUsed outside test must not refuse")
		}
		if !scopedSrc.DeleteFilteredMock(*r1) {
			t.Fatal("scopedSrc DeleteFilteredMock outside test failed")
		}
		if scopedSrc.DeleteFilteredMock(*r1) {
			t.Fatal("scopedSrc repeat DeleteFilteredMock outside test must refuse")
		}
		if !scopedSrc.MockSpent(r1.Name) {
			t.Fatal("scopedSrc MockSpent must report true after delete outside test")
		}
		p.SetWorkerScope(4242, []string{"t1-owned"})
		if revIn, _ := integrations.OutsidePoolRevision(scopedSrc, models.PostgresV3); revIn != revSrc0 || integrations.KeptGeneration(revIn) {
			t.Fatalf("scopedSrc in-test rev=%d; want same non-kept %d", revIn, revSrc0)
		}
		p.ClearWorkerScope(4242)

		// Live starts.Default scopedMockDb (per-process mock replay):
		// bind two real process PIDs (svc1#1, svc2#1) through starts.Default
		// and p.scopedFor on the same real MockManager, exercising BOTH call
		// orders (svc1->svc2 and svc2->svc1). Each view must return a fixed
		// per-view non-kept value (two reads of one view match; svc1 != svc2)
		// and OutsideTestPool must return only each process's own boot mock.
		tBoot := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
		fp := &startsFakeProc{
			parent:  map[uint32]uint32{100: 1, 101: 100, 102: 100},
			birth:   map[uint32]time.Time{100: tBoot, 101: tBoot.Add(10 * time.Millisecond), 102: tBoot.Add(20 * time.Millisecond)},
			program: map[uint32]string{100: "app.test", 101: "svc1", 102: "svc2"},
		}
		prevStarts := starts.Default
		starts.Default = starts.New(fp, 0)
		t.Cleanup(func() { starts.Default = prevStarts })
		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"set-1": {
				Boots: map[string][]string{
					"svc1#1": {"boot-live-1"},
					"svc2#1": {"boot-live-2"},
				},
				Tests: map[string][]models.Owned{"test-1": {{Name: "t1-owned"}}},
			},
		})
		starts.Default.Begin(100, "set-1", "/suite/set-1", true, tBoot.Add(5*time.Millisecond))

		// Use a fresh MockManager for the two-process live test so r1 is unspent.
		mmLive := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmLive.Close)
		mmLive.ResetForReplaySession()
		mmLive.SetExactMatching(true)
		mmLive.SetScopedSuite(true)
		mmLive.SetMocksWithWindow([]*models.Mock{r1.ShallowCopy(), r2.ShallowCopy(), t1.ShallowCopy()}, nil, models.BaseTime, time.Now())

		pLive := &Proxy{}
		scopedSvc1 := pLive.scopedFor(101, mmLive)
		scopedSvc2 := pLive.scopedFor(102, mmLive)
		revSvc1A, ok1 := integrations.OutsidePoolRevision(scopedSvc1, models.PostgresV3)
		revSvc1B, _ := integrations.OutsidePoolRevision(scopedSvc1, models.PostgresV3)
		revSvc2A, ok2 := integrations.OutsidePoolRevision(scopedSvc2, models.PostgresV3)
		revSvc2B, _ := integrations.OutsidePoolRevision(scopedSvc2, models.PostgresV3)
		if !ok1 || !ok2 || integrations.KeptGeneration(revSvc1A) || integrations.KeptGeneration(revSvc2A) {
			t.Fatalf("live scopedFor rev must be non-kept: svc1=(%d,%v) svc2=(%d,%v)", revSvc1A, ok1, revSvc2A, ok2)
		}
		if revSvc1A != revSvc1B || revSvc2A != revSvc2B {
			t.Fatalf("two reads of one live view differed: svc1 %d vs %d, svc2 %d vs %d", revSvc1A, revSvc1B, revSvc2A, revSvc2B)
		}
		if revSvc1A == revSvc2A {
			t.Fatalf("svc1 and svc2 returned identical non-kept rev %d; want distinct per view", revSvc1A)
		}
		for _, order := range [][]struct {
			name string
			db   integrations.MockMemDb
			want string
		}{
			{{"svc1", scopedSvc1, "boot-live-1"}, {"svc2", scopedSvc2, "boot-live-2"}},
			{{"svc2", scopedSvc2, "boot-live-2"}, {"svc1", scopedSvc1, "boot-live-1"}},
		} {
			for _, step := range order {
				pool, _, okPool := integrations.OutsideTestPool(step.db, models.PostgresV3)
				if !okPool || len(pool) != 1 || pool[0].Name != step.want {
					t.Fatalf("%s OutsideTestPool = (ok=%v names=%v); want [%s]", step.name, okPool, mockNamesOf(pool), step.want)
				}
			}
		}

		// When ExactServing is active (passThrough == true, normal keploy test),
		// scopedMockDb passes through to mm's KeptGeneration revision directly.
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-live-1", "boot-live-2"})
		mmLive.ServeExactPool(models.PoolKeyNone, []string{"boot-live-1", "boot-live-2"})
		wantExactRev, _ := integrations.OutsidePoolRevision(mm, models.PostgresV3)
		if !integrations.KeptGeneration(wantExactRev) {
			t.Fatalf("mm exact rev=%d; want KeptGeneration", wantExactRev)
		}
		if got, _ := integrations.OutsidePoolRevision(scopedSrc, models.PostgresV3); got != wantExactRev {
			t.Fatalf("passThrough scopedSrc rev=%d; want %d", got, wantExactRev)
		}
		wantLiveExactRev, _ := integrations.OutsidePoolRevision(mmLive, models.PostgresV3)
		if got, _ := integrations.OutsidePoolRevision(scopedSvc1, models.PostgresV3); got != wantLiveExactRev {
			t.Fatalf("passThrough scopedSvc1 rev=%d; want %d", got, wantLiveExactRev)
		}
	})

	t.Run("scopedFor_ExactServing_1000_startup_calls_one_build", func(t *testing.T) {
		const N = 1000
		mocks := make([]*models.Mock, N)
		names := make([]string, N)
		for i := 0; i < N; i++ {
			name := fmt.Sprintf("scoped-exact-boot-%04d", i)
			names[i] = name
			mocks[i] = outsidePoolMock(name, models.HTTP, time.Duration(i+1)*time.Microsecond, models.LifetimeSession)
		}

		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)
		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"set-1": {Boots: map[string][]string{"svc1#1": names}},
		})

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())

		// Exercise BOTH a pre-exact scopedFor view (which enters passThrough
		// once ServeExactPool activates ExactServing) and a post-exact
		// scopedFor view (opened after ExactServing is active).
		p := &Proxy{}
		preView := p.scopedFor(7777, mm)
		if revPre, _ := integrations.OutsidePoolRevision(preView, models.HTTP); integrations.KeptGeneration(revPre) {
			t.Fatalf("pre-exact live scopedFor rev=%d; want non-kept ElsewhereGeneration", revPre)
		}

		mm.ServeExactPool(models.PoolKeyNone, names)
		postView := p.scopedFor(7777, mm)

		for _, tc := range []struct {
			name string
			view integrations.MockMemDb
		}{
			{"pre_exact_scopedFor_passThrough", preView},
			{"post_exact_scopedFor_direct", postView},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pool, _, ok := integrations.OutsideTestPool(tc.view, models.HTTP)
				if !ok || len(pool) != N {
					t.Fatalf("OutsideTestPool len=%d ok=%v; want %d, true", len(pool), ok, N)
				}
				rev0, ok := integrations.OutsidePoolRevision(tc.view, models.HTTP)
				if !ok || rev0 == 0 || !integrations.KeptGeneration(rev0) {
					t.Fatalf("OutsidePoolRevision = (%d, %v); want KeptGeneration", rev0, ok)
				}
				builds := 1
				lastRev := rev0
				for i := 0; i < N; i++ {
					if !tc.view.MarkMockAsUsed(*pool[i]) {
						t.Fatalf("call %d MarkMockAsUsed failed", i)
					}
					if r, _ := integrations.OutsidePoolRevision(tc.view, models.HTTP); r != lastRev {
						builds++
						lastRev = r
					}
				}
				if builds != 1 {
					t.Fatalf("%s rebuilt index %d times over %d startup calls (rev %d->%d); want 1", tc.name, builds, N, rev0, lastRev)
				}
			})
		}
	})
}

// TestOutsideTestPool_StaleUpdateUnFilteredMockAcrossSetsRefused verifies that
// a recording read during set 1 and passed to UpdateUnFilteredMock after set 2
// is staged with the same mock name is refused (false) and does not mark set
// 2's recording as used.
func TestOutsideTestPool_StaleUpdateUnFilteredMockAcrossSetsRefused(t *testing.T) {
	set1Mock := outsidePoolMock("shared-boot-1", models.HTTP, 100*time.Millisecond, models.LifetimeSession)
	set2Mock := outsidePoolMock("shared-boot-1", models.HTTP, 500*time.Millisecond, models.LifetimeSession)
	set2Other := outsidePoolMock("shared-boot-2", models.HTTP, 600*time.Millisecond, models.LifetimeSession)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))

	// Stage set 1 and read shared-boot-1 outside a test.
	mm.SetMocksWithWindow(nil, []*models.Mock{set1Mock}, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{"shared-boot-1"})
	pool1, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
	if !ok || len(pool1) != 1 {
		t.Fatalf("set 1 pool = %v (ok=%v); want [shared-boot-1]", mockNamesOf(pool1), ok)
	}
	staleFromSet1 := pool1[0]

	// Stage set 2 with the same name ("shared-boot-1") and install its pool view.
	mm.SetMocksWithWindow(nil, []*models.Mock{set2Mock, set2Other}, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, []string{"shared-boot-1", "shared-boot-2"})

	// UpdateUnFilteredMock with set 1's copy (even with StagedSet zeroed, Kind mismatch,
	// or LifetimePerTest fallback) MUST be refused without flagging or mutating set 2.
	if mm.UpdateUnFilteredMock(staleFromSet1, staleFromSet1.ShallowCopy()) {
		t.Fatal("UpdateUnFilteredMock accepted stale mock from set 1 after set 2 staged the same name")
	}
	staleNoGen := staleFromSet1.ShallowCopy()
	staleNoGen.TestModeInfo.StagedSet = 0
	if mm.UpdateUnFilteredMock(staleNoGen, staleNoGen.ShallowCopy()) {
		t.Fatal("UpdateUnFilteredMock accepted timestamp-stale mock from set 1 (StagedSet=0)")
	}
	stalePerTest := staleNoGen.ShallowCopy()
	stalePerTest.TestModeInfo.Lifetime = models.LifetimePerTest
	if mm.UpdateUnFilteredMock(stalePerTest, stalePerTest.ShallowCopy()) {
		t.Fatal("UpdateUnFilteredMock accepted stale LifetimePerTest mock from set 1 (StagedSet=0)")
	}
	staleKind := set2Mock.ShallowCopy()
	staleKind.TestModeInfo.StagedSet = 0
	staleKind.Kind = models.GRPC_EXPORT
	if mm.UpdateUnFilteredMock(staleKind, staleKind.ShallowCopy()) {
		t.Fatal("UpdateUnFilteredMock accepted Kind-mismatched mock (equal timestamps)")
	}
	if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
		t.Fatalf("refused stale updates flagged consumed mocks: %+v", consumed)
	}
	if hits := mm.SessionMockHitCounts()["shared-boot-1"]; hits != 0 {
		t.Fatalf("refused stale updates counted %d session hits; want 0", hits)
	}
	// Set 2's shared-boot-1 must remain unused and first in recorded order.
	pool2, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
	if !ok || len(pool2) != 2 || pool2[0].Name != "shared-boot-1" {
		t.Fatalf("set 2 pool = %v (ok=%v); want [shared-boot-1 shared-boot-2]", mockNamesOf(pool2), ok)
	}
}

// TestOutsideTestPool_KeepingUsesNeverMoveStagingGenerationOver1000Calls
// verifies that 1,000 start-up keeping-door uses (MarkMockAsUsed and no-op
// UpdateUnFilteredMock) never advance StagingGeneration,
// StagingGenerationByKind, or OutsidePoolRevision, so a parser indexing the
// outside pool builds its index exactly once. It also verifies that 1,000
// SortOrder-bumping UpdateUnFilteredMock calls keep OutsidePoolRevision flat.
func TestOutsideTestPool_KeepingUsesNeverMoveStagingGenerationOver1000Calls(t *testing.T) {
	const N = 1000
	mocks := make([]*models.Mock, N)
	names := make([]string, N)
	for i := 0; i < N; i++ {
		name := fmt.Sprintf("boot-keep-%04d", i)
		names[i] = name
		mocks[i] = outsidePoolMock(name, models.HTTP, time.Duration(i+1)*time.Microsecond, models.LifetimeSession)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, names)

	pool, _, ok := integrations.OutsideTestPool(mm, models.HTTP)
	if !ok || len(pool) != N {
		t.Fatalf("initial pool len=%d ok=%v; want %d, true", len(pool), ok, N)
	}
	stageGen0 := mm.StagingGeneration()
	kindGen0 := mm.StagingGenerationByKind(models.HTTP)
	outRev0, _ := integrations.OutsidePoolRevision(mm, models.HTTP)
	rev0 := mm.Revision()
	kindRev0 := mm.RevisionByKind(models.HTTP)
	sessRev0 := mm.SessionRevisionByKind(models.HTTP)

	indexBuilds := 1
	lastStageGen, lastKindGen, lastOutRev := stageGen0, kindGen0, outRev0
	for i := 0; i < N; i++ {
		if i%2 == 0 {
			if !mm.MarkMockAsUsed(*pool[i]) {
				t.Fatalf("call %d MarkMockAsUsed failed", i)
			}
		} else {
			upd := pool[i].ShallowCopy()
			if !mm.UpdateUnFilteredMock(pool[i], upd) {
				t.Fatalf("call %d UpdateUnFilteredMock failed", i)
			}
		}
		sg := mm.StagingGeneration()
		kg := mm.StagingGenerationByKind(models.HTTP)
		or, _ := integrations.OutsidePoolRevision(mm, models.HTTP)
		if sg != lastStageGen || kg != lastKindGen || or != lastOutRev {
			indexBuilds++
			lastStageGen, lastKindGen, lastOutRev = sg, kg, or
		}
	}
	if indexBuilds != 1 {
		t.Fatalf("parser index rebuilt %d times across %d keeping-door startup calls (stageGen %d->%d, kindGen %d->%d, outRev %d->%d); want 1",
			indexBuilds, N, stageGen0, mm.StagingGeneration(), kindGen0, mm.StagingGenerationByKind(models.HTTP), outRev0, lastOutRev)
	}
	if mm.Revision() <= rev0 || mm.RevisionByKind(models.HTTP) <= kindRev0 || mm.SessionRevisionByKind(models.HTTP) <= sessRev0 {
		t.Fatalf("revisions must still advance across keeping uses: rev %d->%d kindRev %d->%d sessRev %d->%d",
			rev0, mm.Revision(), kindRev0, mm.RevisionByKind(models.HTTP), sessRev0, mm.SessionRevisionByKind(models.HTTP))
	}

	// SortOrder-bumping UpdateUnFilteredMock mutates GetSessionMocks order
	// (so StagingGeneration moves in lockstep) while OutsidePoolRevision stays
	// completely flat across 1,000 calls.
	outRevSortBuilds := 1
	lastOutRev = outRev0
	for i := 0; i < N; i++ {
		upd := pool[i].ShallowCopy()
		upd.TestModeInfo.SortOrder += int64(i + 1)
		if !mm.UpdateUnFilteredMock(pool[i], upd) {
			t.Fatalf("sort-bump call %d UpdateUnFilteredMock failed", i)
		}
		pool[i] = upd
		if or, _ := integrations.OutsidePoolRevision(mm, models.HTTP); or != lastOutRev {
			outRevSortBuilds++
			lastOutRev = or
		}
	}
	if outRevSortBuilds != 1 {
		t.Fatalf("OutsidePoolRevision rebuilt %d times across %d SortOrder-bumping UpdateUnFilteredMock calls; want 1", outRevSortBuilds, N)
	}
}

// TestOutsideTestPool_GetSessionMocksUpdateUnFilteredMockAdvances12333 proves
// that parsers reading GetSessionMocks() and calling UpdateUnFilteredMock with
// bumped SortOrder (Generic, MySQL, HTTP ConsumeReuse) outside a test advance
// through 3 recordings in recorded order and repeat the last answer
// (m1, m2, m3, m3, m3 — never stuck on m1, m1, m1 and never wrapping to m1)
// at app start (models.BaseTime, both LifetimeSession and LifetimePerTest) as
// well as between tests, while keeping OutsidePoolRevision completely flat.
func TestOutsideTestPool_GetSessionMocksUpdateUnFilteredMockAdvances12333(t *testing.T) {
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	mk := func(name string, off time.Duration, sortOrd int64, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(off),
				ResTimestampMock: t0.Add(off + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
				SortOrder:  sortOrd,
			},
		}
	}

	for _, provenEnv := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+provenEnv, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", provenEnv)
			cases := []struct {
				name      string
				lifetime  models.Lifetime
				windowBeg time.Time
				windowEnd time.Time
			}{
				{"app_start_BaseTime_LifetimeSession", models.LifetimeSession, models.BaseTime, t0.Add(time.Hour)},
				{"app_start_BaseTime_LifetimePerTest", models.LifetimePerTest, models.BaseTime, t0.Add(time.Hour)},
				{"between_tests_LifetimeSession", models.LifetimeSession, t0.Add(time.Second), t0.Add(time.Hour)},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					m1 := mk("sess-1", 1*time.Millisecond, 1, tc.lifetime)
					m2 := mk("sess-2", 2*time.Millisecond, 2, tc.lifetime)
					m3 := mk("sess-3", 3*time.Millisecond, 3, tc.lifetime)

					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.ResetForReplaySession()
					if tc.lifetime == models.LifetimePerTest {
						mm.SetMocksWithWindow([]*models.Mock{m1, m2, m3}, nil, tc.windowBeg, tc.windowEnd)
					} else {
						mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, tc.windowBeg, tc.windowEnd)
					}
					mm.ServeExactPool(models.PoolKeyNone, []string{"sess-1", "sess-2", "sess-3"})

					out0, _ := integrations.OutsidePoolRevision(mm, models.GENERIC)
					want := []string{"sess-1", "sess-2", "sess-3", "sess-3", "sess-3"}
					var genAfter3 uint64
					for i, w := range want {
						mocks, err := mm.GetSessionMocks()
						if err != nil || len(mocks) != 3 {
							t.Fatalf("call %d GetSessionMocks = (%d, %v); want 3, nil", i+1, len(mocks), err)
						}
						got := mocks[0]
						if got.Name != w {
							t.Fatalf("call %d got %s (order=%s,%s,%s); want %s", i+1, got.Name, mocks[0].Name, mocks[1].Name, mocks[2].Name, w)
						}
						upd := *got
						maxSort := mocks[0].TestModeInfo.SortOrder
						for _, x := range mocks[1:] {
							if x.TestModeInfo.SortOrder > maxSort {
								maxSort = x.TestModeInfo.SortOrder
							}
						}
						upd.TestModeInfo.SortOrder = maxSort + 1
						if !mm.UpdateUnFilteredMock(got, &upd) {
							t.Fatalf("call %d UpdateUnFilteredMock(%s) returned false", i+1, got.Name)
						}
						if outNow, _ := integrations.OutsidePoolRevision(mm, models.GENERIC); outNow != out0 {
							t.Fatalf("call %d moved OutsidePoolRevision: %d->%d", i+1, out0, outNow)
						}
						if tc.lifetime == models.LifetimePerTest {
							if i == 2 {
								genAfter3 = mm.StagingGeneration()
							} else if i > 2 && mm.StagingGeneration() != genAfter3 {
								t.Fatalf("LifetimePerTest fallback call %d moved StagingGeneration after all mocks already in st.between: %d->%d", i+1, genAfter3, mm.StagingGeneration())
							}
						}
					}
					// OutsideTestPool also returns sess-3 first (repeat-last).
					pool, _, ok := integrations.OutsideTestPool(mm, models.GENERIC)
					if !ok || len(pool) != 3 || pool[0].Name != "sess-3" {
						t.Fatalf("OutsideTestPool after 5 uses = (ok=%v len=%d first=%v); want ok=true len=3 first=sess-3", ok, len(pool), pool)
					}
				})
			}
		})
	}
}

type startsFakeProc struct {
	parent  map[uint32]uint32
	birth   map[uint32]time.Time
	program map[uint32]string
}

func (f *startsFakeProc) Parent(pid uint32) (uint32, bool)   { p, ok := f.parent[pid]; return p, ok }
func (f *startsFakeProc) Birth(pid uint32) (time.Time, bool) { b, ok := f.birth[pid]; return b, ok }
func (f *startsFakeProc) Program(pid uint32) string          { return f.program[pid] }

type zeroRevOutsideWrap struct {
	integrations.MockMemDb
}

func (z *zeroRevOutsideWrap) OutsideTestPool(kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	return integrations.OutsideTestPool(z.MockMemDb, kind)
}

func (z *zeroRevOutsideWrap) OutsidePoolRevision(models.Kind) uint64 { return 0 }

// TestOutsideTestPool_UnscopedUsedLastOrdering_AllDoorsAndScopedViews verifies
// that unscopedOutsidePool orders unused recordings first (in recorded order)
// and used recordings last (latest first) across all keeping doors, keeps all
// delete doors and message deliveries single-use, clears on set reset/restage,
// and delivers 1,2,3,3,3 independently on two scoped process views with both
// non-kept revisions and revision 0.
func TestOutsideTestPool_UnscopedUsedLastOrdering_AllDoorsAndScopedViews(t *testing.T) {
	t.Run("keeping_doors_12333_and_reset_clears", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			door    string
			equalTS bool
		}{
			{"MarkMockAsUsed_distinct_ts", "MarkMockAsUsed", false},
			{"MarkMockAsUsed_equal_ts", "MarkMockAsUsed", true},
			{"UpdateUnFilteredMock_noop_copy", "UpdateUnFilteredMock_noop", false},
			{"UpdateUnFilteredMock_bump_sort", "UpdateUnFilteredMock_sort", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d1, d2, d3 := 100*time.Millisecond, 200*time.Millisecond, 300*time.Millisecond
				if tc.equalTS {
					d2, d3 = d1, d1
				}
				m1 := outsidePoolMock("u-1", models.REDIS, d1, models.LifetimeSession)
				m2 := outsidePoolMock("u-2", models.REDIS, d2, models.LifetimeSession)
				m3 := outsidePoolMock("u-3", models.REDIS, d3, models.LifetimeSession)
				m1.TestModeInfo.SortOrder = 1
				m2.TestModeInfo.SortOrder = 2
				m3.TestModeInfo.SortOrder = 3

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SetExactMatching(true)
				mm.SetScopedSuite(true)
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, time.Now())

				want := []string{"u-1", "u-2", "u-3", "u-3", "u-3"}
				run5 := func(round string) {
					for i, w := range want {
						pool, _, ok := integrations.OutsideTestPool(mm, models.REDIS)
						if !ok || len(pool) != 3 {
							t.Fatalf("%s step %d pool=(%v, %v); want len=3", round, i+1, mockNamesOf(pool), ok)
						}
						if pool[0].Name != w {
							t.Fatalf("%s step %d pool[0]=%s (full=%v); want %s", round, i+1, pool[0].Name, mockNamesOf(pool), w)
						}
						switch tc.door {
						case "MarkMockAsUsed":
							if !mm.MarkMockAsUsed(*pool[0]) {
								t.Fatalf("%s step %d MarkMockAsUsed(%s) returned false", round, i+1, pool[0].Name)
							}
						case "UpdateUnFilteredMock_noop":
							if !mm.UpdateUnFilteredMock(pool[0], pool[0].ShallowCopy()) {
								t.Fatalf("%s step %d UpdateUnFilteredMock(%s) returned false", round, i+1, pool[0].Name)
							}
						case "UpdateUnFilteredMock_sort":
							upd := pool[0].ShallowCopy()
							upd.TestModeInfo.SortOrder = int64(10 + i)
							if !mm.UpdateUnFilteredMock(pool[0], upd) {
								t.Fatalf("%s step %d UpdateUnFilteredMock(%s) returned false", round, i+1, pool[0].Name)
							}
						}
					}
				}
				run5("set1")

				// Next set / reset clears unscopedKeptUsed so 1,2,3,3,3 starts fresh.
				mm.ResetForReplaySession()
				mm.SetExactMatching(true)
				mm.SetScopedSuite(true)
				r1 := outsidePoolMock("u-1", models.REDIS, d1, models.LifetimeSession)
				r2 := outsidePoolMock("u-2", models.REDIS, d2, models.LifetimeSession)
				r3 := outsidePoolMock("u-3", models.REDIS, d3, models.LifetimeSession)
				r1.TestModeInfo.SortOrder = 1
				r2.TestModeInfo.SortOrder = 2
				r3.TestModeInfo.SortOrder = 3
				mm.SetMocksWithWindow(nil, []*models.Mock{r1, r2, r3}, models.BaseTime, time.Now())
				run5("set2")
			})
		}
	})

	t.Run("delete_doors_and_message_delivery_stay_single_use", func(t *testing.T) {
		for _, door := range []string{"DeleteFilteredMock", "DeleteUnFilteredMock", "DeleteStartupMock", "DeliveryMarkMockAsUsed"} {
			t.Run(door, func(t *testing.T) {
				m1 := outsidePoolMock("d-1", models.REDIS, 100*time.Millisecond, models.LifetimePerTest)
				m2 := outsidePoolMock("d-2", models.REDIS, 200*time.Millisecond, models.LifetimePerTest)
				m3 := outsidePoolMock("d-3", models.REDIS, 300*time.Millisecond, models.LifetimePerTest)
				if door == "DeliveryMarkMockAsUsed" {
					unreg := models.RegisterMessageDelivery(models.REDIS, func(m *models.Mock) bool {
						return m != nil && (m.Name == "d-1" || m.Name == "d-2" || m.Name == "d-3")
					})
					t.Cleanup(unreg)
				}
				kind := m1.Kind
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SetExactMatching(true)
				mm.SetScopedSuite(true)
				if door == "DeleteFilteredMock" {
					mm.SetMocksWithWindow([]*models.Mock{m1, m2, m3}, nil, models.BaseTime, time.Now())
				} else {
					mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, time.Now())
				}

				for i, want := range []string{"d-1", "d-2", "d-3"} {
					pool, _, ok := integrations.OutsideTestPool(mm, kind)
					if !ok || len(pool) != 3-i || pool[0].Name != want {
						t.Fatalf("step %d pool=(%v, %v); want len=%d first=%s", i+1, mockNamesOf(pool), ok, 3-i, want)
					}
					var consumed bool
					switch door {
					case "DeleteFilteredMock":
						consumed = mm.DeleteFilteredMock(*pool[0])
					case "DeleteUnFilteredMock":
						consumed = mm.DeleteUnFilteredMock(*pool[0])
					case "DeleteStartupMock":
						consumed = mm.DeleteStartupMock(*pool[0])
					case "DeliveryMarkMockAsUsed":
						consumed = mm.MarkMockAsUsed(*pool[0])
					}
					if !consumed {
						t.Fatalf("step %d %s(%s) returned false", i+1, door, pool[0].Name)
					}
				}
				if pool, _, ok := integrations.OutsideTestPool(mm, kind); !ok || len(pool) != 0 {
					t.Fatalf("after consuming all 3 via %s: pool=(%v, %v); want empty", door, mockNamesOf(pool), ok)
				}
			})
		}
	})

	t.Run("two_scoped_views_non_kept_and_rev0_12333_independently", func(t *testing.T) {
		t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
		fp := &startsFakeProc{
			parent:  map[uint32]uint32{100: 1, 101: 100, 102: 100},
			birth:   map[uint32]time.Time{100: t0, 101: t0.Add(10 * time.Millisecond), 102: t0.Add(20 * time.Millisecond)},
			program: map[uint32]string{100: "app.test", 101: "svc1", 102: "svc2"},
		}
		prev := starts.Default
		starts.Default = starts.New(fp, 0)
		t.Cleanup(func() { starts.Default = prev })
		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"e2e/app": {
				Boots: map[string][]string{
					"svc1#1": {"s1-1", "s1-2", "s1-3"},
					"svc2#1": {"s2-1", "s2-2", "s2-3"},
				},
			},
		})
		starts.Default.Begin(100, "e2e/app", "/suite/e2e/app", true, t0.Add(5*time.Millisecond))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{
			outsidePoolMock("s1-1", models.REDIS, 100*time.Millisecond, models.LifetimeSession),
			outsidePoolMock("s1-2", models.REDIS, 200*time.Millisecond, models.LifetimeSession),
			outsidePoolMock("s1-3", models.REDIS, 300*time.Millisecond, models.LifetimeSession),
			outsidePoolMock("s2-1", models.REDIS, 150*time.Millisecond, models.LifetimeSession),
			outsidePoolMock("s2-2", models.REDIS, 250*time.Millisecond, models.LifetimeSession),
			outsidePoolMock("s2-3", models.REDIS, 350*time.Millisecond, models.LifetimeSession),
		}, models.BaseTime, time.Now())

		p := &Proxy{}
		v1 := p.scopedFor(101, mm)
		v2 := &zeroRevOutsideWrap{MockMemDb: p.scopedFor(102, mm)}

		rev1, _ := integrations.OutsidePoolRevision(v1, models.REDIS)
		if rev1 < integrations.ElsewhereGeneration || integrations.KeptGeneration(rev1) {
			t.Fatalf("v1 rev=%d; want non-kept >= ElsewhereGeneration", rev1)
		}
		if rev2, _ := integrations.OutsidePoolRevision(v2, models.REDIS); rev2 != 0 {
			t.Fatalf("v2 rev=%d; want 0", rev2)
		}

		want1 := []string{"s1-1", "s1-2", "s1-3", "s1-3", "s1-3"}
		want2 := []string{"s2-1", "s2-2", "s2-3", "s2-3", "s2-3"}
		for i := 0; i < 5; i++ {
			p1, _, ok1 := integrations.OutsideTestPool(v1, models.REDIS)
			if !ok1 || len(p1) != 3 || p1[0].Name != want1[i] {
				t.Fatalf("svc1 step %d pool=(%v, %v); want first=%s", i+1, mockNamesOf(p1), ok1, want1[i])
			}
			if !v1.MarkMockAsUsed(*p1[0]) {
				t.Fatalf("svc1 step %d MarkMockAsUsed(%s) returned false", i+1, p1[0].Name)
			}
			p2, _, ok2 := integrations.OutsideTestPool(v2, models.REDIS)
			if !ok2 || len(p2) != 3 || p2[0].Name != want2[i] {
				t.Fatalf("svc2 step %d pool=(%v, %v); want first=%s", i+1, mockNamesOf(p2), ok2, want2[i])
			}
			if !v2.MarkMockAsUsed(*p2[0]) {
				t.Fatalf("svc2 step %d MarkMockAsUsed(%s) returned false", i+1, p2[0].Name)
			}
		}
	})
}
