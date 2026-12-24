package proxy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func outsideStatefulHTTPMock(name string, at time.Time, target, respBody string) *models.Mock {
	m := r3Mock(name, at, "GET", target, "", respBody)
	m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	m.DeriveLifetime()
	return m
}

// TestOutsideTestPool_RealHTTPParser_PollsAndScopedMockReplay verifies the
// keeping-door rule outside a test through the real HTTP parser and real
// MockManager:
//  1. Exact pool (app start and between tests): 3 recorded polls, 10 replay
//     polls -> all 10 answered 200 OK in recorded order with the last answer
//     repeating (v1, v2, v3, v3, ...).
//  2. Scoped mock replay (no exact view): 3 different answers to an identical
//     request outside a scope plus a 4th call -> answered in recorded order
//     ([], [u1], [u1,u2], [u1,u2]), never scrambled (1, 3, 2).
//  3. Scoped mock replay with 1 recording and 2 identical calls under a context
//     deadline -> both answered cleanly without spinning.
func TestOutsideTestPool_RealHTTPParser_PollsAndScopedMockReplay(t *testing.T) {
	t.Run("exact_pool_3_recorded_polls_10_replay_polls_repeat_last", func(t *testing.T) {
		p := startedDrainProxy(t, 100)
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		m1 := outsideStatefulHTTPMock("poll-1", base.Add(10*time.Millisecond), "/flags", `{"v":1}`)
		m2 := outsideStatefulHTTPMock("poll-2", base.Add(20*time.Millisecond), "/flags", `{"v":2}`)
		m3 := outsideStatefulHTTPMock("poll-3", base.Add(30*time.Millisecond), "/flags", `{"v":3}`)
		t1Rec := outsideStatefulHTTPMock("t1-rec", base.Add(2*time.Second), "/orders", `{"ok":true}`)

		if !m1.StatesLifetime() || m1.TestModeInfo.Consume != models.ConsumeCursorSaturate {
			t.Fatalf("precondition: expected StatesLifetime=true ConsumeCursorSaturate, got states=%v consume=%v", m1.StatesLifetime(), m1.TestModeInfo.Consume)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(base.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{m1, m2, m3, t1Rec}, nil, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{"poll-1", "poll-2", "poll-3"})
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		h := httpint.New(zap.NewNop())
		want := []string{
			`{"v":1}`, `{"v":2}`, `{"v":3}`,
			`{"v":3}`, `{"v":3}`, `{"v":3}`, `{"v":3}`, `{"v":3}`, `{"v":3}`, `{"v":3}`,
		}
		for i, wantBody := range want {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			code, body := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{}, httpGet("/flags"))
			cancel()
			if code != http.StatusOK || body != wantBody {
				t.Fatalf("poll %d: got (%d, %q); want (200, %q)", i+1, code, body, wantBody)
			}
		}
		if misses, _ := p.GetMockErrors(context.Background()); len(misses) != 0 {
			t.Fatalf("unexpected misses during 10 app-start polls: %+v", misses)
		}

		// Between tests (after test-1): extra polls in the gap also answer 200 OK
		// and repeat the last recorded value without 502s.
		mm.ServeExactTest("test-1", []*models.Mock{t1Rec})
		mm.ServeExactPool(models.PoolKeyNone, []string{"poll-1", "poll-2", "poll-3"})
		for i := 0; i < 4; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			code, body := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{}, httpGet("/flags"))
			cancel()
			if code != http.StatusOK || body != `{"v":3}` {
				t.Fatalf("gap poll %d: got (%d, %q); want (200, {\"v\":3})", i+1, code, body)
			}
		}
	})

	t.Run("scoped_mock_replay_3_answers_plus_4th_in_order_and_1_recording_2_calls_with_deadline", func(t *testing.T) {
		p := startedDrainProxy(t, 100)
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		u1 := outsideStatefulHTTPMock("users-1", base.Add(10*time.Millisecond), "/users", `[]`)
		u2 := outsideStatefulHTTPMock("users-2", base.Add(20*time.Millisecond), "/users", `["u1"]`)
		u3 := outsideStatefulHTTPMock("users-3", base.Add(30*time.Millisecond), "/users", `["u1","u2"]`)
		f1 := outsideStatefulHTTPMock("flag-single", base.Add(40*time.Millisecond), "/single-flag", `{"enabled":true}`)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{u1, u2, u3, f1}, models.BaseTime, base.Add(time.Hour))
		p.setMockManager(mm)
		t.Cleanup(func() { p.setMockManager(nil) })

		h := httpint.New(zap.NewNop())
		wantUsers := []string{`[]`, `["u1"]`, `["u1","u2"]`, `["u1","u2"]`}
		for i, wantBody := range wantUsers {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			code, body := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{}, httpGet("/users"))
			cancel()
			if code != http.StatusOK || body != wantBody {
				t.Fatalf("scoped /users call %d: got (%d, %q); want (200, %q)", i+1, code, body, wantBody)
			}
		}

		// 1 recording, 2 identical calls with a bounded deadline: both succeed
		// cleanly without spinning on a refused MarkMockAsUsed.
		for i := 0; i < 2; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			code, body := r3SendVia(t, ctx, h, p, mm, models.OutgoingOptions{}, httpGet("/single-flag"))
			cancel()
			if code != http.StatusOK || body != `{"enabled":true}` {
				t.Fatalf("scoped /single-flag call %d: got (%d, %q); want (200, {\"enabled\":true})", i+1, code, body)
			}
		}
	})

	t.Run("redis_style_outside_pool_cursor_and_gap_order_3_recorded_10_replayed", func(t *testing.T) {
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		mkRedis := func(name, val string, off time.Duration) *models.Mock {
			m := outsidePoolMock(name, models.REDIS, off, models.LifetimePerTest)
			m.Spec.Metadata["val"] = val
			m.Spec.ReqTimestampMock = base.Add(off)
			return m
		}

		// Exact pool (ServeExactPool): gapOrder places unused first, then repeats last.
		mmExact := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmExact.Close)
		mmExact.ResetForReplaySession()
		mmExact.ArmSetFence()
		mmExact.SeedStartupCutoff(base.Add(time.Second))
		r1 := mkRedis("redis-poll-1", "a", 10*time.Millisecond)
		r2 := mkRedis("redis-poll-2", "b", 20*time.Millisecond)
		r3 := mkRedis("redis-poll-3", "c", 30*time.Millisecond)
		mmExact.SetMocksWithWindow([]*models.Mock{r1, r2, r3}, nil, models.BaseTime, base.Add(time.Hour))
		mmExact.ServeExactPool(models.PoolKeyNone, []string{"redis-poll-1", "redis-poll-2", "redis-poll-3"})
		wantVals := []string{"a", "b", "c", "c", "c", "c", "c", "c", "c", "c"}
		for i, wantVal := range wantVals {
			pool, _, ok := integrations.OutsideTestPool(mmExact, models.REDIS)
			if !ok || len(pool) != 3 {
				t.Fatalf("exact redis poll %d: pool len=%d ok=%v; want 3, true", i+1, len(pool), ok)
			}
			if got := pool[0].Spec.Metadata["val"]; got != wantVal {
				t.Fatalf("exact redis poll %d: got %q; want %q", i+1, got, wantVal)
			}
			if !mmExact.MarkMockAsUsed(*pool[0]) {
				t.Fatalf("exact redis poll %d: MarkMockAsUsed refused", i+1)
			}
		}

		// Scoped mock replay (no exact view): unscopedOutsidePool orders unused
		// first and used last (latest first), so pool[0] advances a, b, c, c, ...
		// directly without any cursor or parser index.
		mmScoped := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmScoped.Close)
		mmScoped.ResetForReplaySession()
		mmScoped.SetExactMatching(true)
		mmScoped.SetScopedSuite(true)
		s1 := mkRedis("redis-s-1", "a", 10*time.Millisecond)
		s2 := mkRedis("redis-s-2", "b", 20*time.Millisecond)
		s3 := mkRedis("redis-s-3", "c", 30*time.Millisecond)
		mmScoped.SetMocksWithWindow(nil, []*models.Mock{s1, s2, s3}, models.BaseTime, base.Add(time.Hour))
		for i, wantVal := range wantVals {
			pool, _, ok := integrations.OutsideTestPool(mmScoped, models.REDIS)
			if !ok || len(pool) != 3 {
				t.Fatalf("scoped redis poll %d: pool len=%d ok=%v; want 3, true", i+1, len(pool), ok)
			}
			if got := pool[0].Spec.Metadata["val"]; got != wantVal {
				t.Fatalf("scoped redis poll %d: got %q (pool=%v); want %q", i+1, got, mockNamesOf(pool), wantVal)
			}
			if !mmScoped.MarkMockAsUsed(*pool[0]) {
				t.Fatalf("scoped redis poll %d: MarkMockAsUsed refused", i+1)
			}
		}
	})
}
