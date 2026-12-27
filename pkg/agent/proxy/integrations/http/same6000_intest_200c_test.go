package http_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeSame6000InTestOwnMock(name, rawURL, respBody string, ts time.Time) *models.Mock {
	m := makeSame6000HTTPMock(name, "GET", rawURL, "", respBody, ts, models.ConsumeReuse)
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.LifetimeDerived = true
	return m
}

// TestHTTPSame6000_InTest1cAnd200c_SpeedAndZeroStampede reproduces PN433's
// in-test 200-caller stampede on 6,000 identical own mocks in test-1 (120.2 s,
// 126/200 errors, 1,088 MB on PN433) and verifies both 1c and 200c complete in
// O(1) per call with zero duplicate mock claims and bounded strictVisits.
func TestHTTPSame6000_InTest1cAnd200c_SpeedAndZeroStampede(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	const total = 6000
	baseAt := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	rawURL := "http://same6000.internal/own/1000001"

	for _, cacheSharedFirst := range []bool{false, true} {
		name := "cold_shared"
		if cacheSharedFirst {
			name = "warm_shared"
		}
		t.Run(name, func(t *testing.T) {
			owned := make([]*models.Mock, total)
			for i := 0; i < total; i++ {
				owned[i] = makeSame6000InTestOwnMock(
					fmt.Sprintf("own-%04d", i),
					rawURL,
					fmt.Sprintf(`{"val":"own-1000001","idx":%d}`, i),
					baseAt.Add(time.Duration(i)*time.Microsecond),
				)
			}
			// Include one shared background mock on another route so warm_shared
			// populates h.strictIx.shared before the 200-caller burst.
			bg := makeSame6000HTTPMock("bg-health", "GET", "http://same6000.internal/bg/ping", "", `{"ok":1}`, baseAt.Add(-time.Second), models.ConsumeReuse)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(owned, []*models.Mock{bg}, baseAt.Add(-2*time.Second), baseAt.Add(time.Hour))
			mm.ServeExactTest("test-1", owned)

			h := httpparser.New(zap.NewNop())

			if cacheSharedFirst {
				// Trigger one miss on another route so strictIndexedAdmit builds
				// and caches h.strictIx.shared before the 200-caller burst.
				_, _, _ = sendSame6000HTTP(t, h, mm, "GET", "http://same6000.internal/bg/warm-shared-cache", "")
			}

			// 1c: 20 sequential calls must hit own-0000..own-0019 in exact order
			// with O(1) visits per call.
			vBefore1c := httpparser.StrictVisitCountForTest()
			t1c := time.Now()
			for i := 0; i < 20; i++ {
				st, nm, _ := sendSame6000HTTP(t, h, mm, "GET", rawURL, "")
				want := fmt.Sprintf("own-%04d", i)
				if st != 200 || nm != want {
					t.Fatalf("1c call %d: status=%d mock=%q, want 200 %s", i, st, nm, want)
				}
			}
			dur1c := time.Since(t1c)
			visits1c := httpparser.StrictVisitCountForTest() - vBefore1c
			if visits1c > 40 {
				t.Fatalf("1c (20 calls on 6000 own mocks) scanned %d strictVisits (dur=%v); want <= 40", visits1c, dur1c)
			}

			// 200c: 200 concurrent callers firing simultaneously on a barrier.
			const conns = 200
			startGate := make(chan struct{})
			var (
				wg    sync.WaitGroup
				okCnt atomic.Int64
				mu    sync.Mutex
				seen  = make(map[string]int, conns)
			)
			vBefore200c := httpparser.StrictVisitCountForTest()
			t200c := time.Now()
			for c := 0; c < conns; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startGate
					st, nm, _ := sendSame6000HTTP(t, h, mm, "GET", rawURL, "")
					if st == 200 && nm != "" {
						okCnt.Add(1)
						mu.Lock()
						seen[nm]++
						mu.Unlock()
					}
				}()
			}
			close(startGate)
			wg.Wait()
			dur200c := time.Since(t200c)
			visits200c := httpparser.StrictVisitCountForTest() - vBefore200c

			if okCnt.Load() != conns {
				t.Fatalf("200c ok=%d/%d (dur=%v visits=%d)", okCnt.Load(), conns, dur200c, visits200c)
			}
			if len(seen) != conns {
				t.Fatalf("200c served only %d distinct mocks out of %d calls (duplicate claim!)", len(seen), conns)
			}
			if visits200c > 600 {
				t.Fatalf("200c (200 concurrent calls on 6000 own mocks) scanned %d strictVisits (dur=%v); want <= 600", visits200c, dur200c)
			}
			t.Logf("IN_TEST_SAME6000_%s: 1c(20)=%v (visits=%d) 200c=%v (visits=%d distinct=%d)",
				name, dur1c, visits1c, dur200c, visits200c, len(seen))
		})
	}
}

// TestHTTPSame6000_InTestFastEqualsFull_Parity verifies that the in-test owned
// fast-pick produces byte-for-byte identical served mock names, statuses, and
// bodies as the full path (httpCompareBypassFastPaths=true) across:
//   - sequential identical own recordings with a midpoint reply change;
//   - mixed own recordings where earlier mocks have different headers/noise/host;
//   - mixed ConsumeCursorSaturate own recordings (must fall back cleanly).
func TestHTTPSame6000_InTestFastEqualsFull_Parity(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	baseAt := time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC)
	rawURL := "http://same6000.internal/own/parity"

	runSeq := func(t *testing.T, bypass bool, buildMocks func() []*models.Mock, calls int) []string {
		t.Helper()
		httpparser.SetCompareBypassFastPathsForTest(bypass)
		defer httpparser.SetCompareBypassFastPathsForTest(false)

		owned := buildMocks()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
		mm.ServeExactTest("test-parity", owned)

		h := httpparser.New(zap.NewNop())
		out := make([]string, 0, calls)
		for i := 0; i < calls; i++ {
			st, nm, body := sendSame6000HTTP(t, h, mm, "GET", rawURL, "")
			out = append(out, fmt.Sprintf("%d|%s|%s", st, nm, body))
		}
		return out
	}

	t.Run("midpoint_reply_switch_24_own", func(t *testing.T) {
		mk := func() []*models.Mock {
			out := make([]*models.Mock, 24)
			for i := 0; i < 24; i++ {
				v := 0
				if i >= 12 {
					v = 1
				}
				out[i] = makeSame6000InTestOwnMock(
					fmt.Sprintf("m-%02d", i),
					rawURL,
					fmt.Sprintf(`{"v":%d,"i":%d}`, v, i),
					baseAt.Add(time.Duration(i)*time.Millisecond),
				)
			}
			return out
		}
		fast := runSeq(t, false, mk, 24)
		full := runSeq(t, true, mk, 24)
		for i := range fast {
			if fast[i] != full[i] {
				t.Fatalf("call %d divergence: fast=%q full=%q", i, fast[i], full[i])
			}
		}
	})

	t.Run("mixed_noise_and_different_header_own", func(t *testing.T) {
		mk := func() []*models.Mock {
			m0 := makeSame6000InTestOwnMock("m-other-hdr", rawURL, `{"from":"other-hdr"}`, baseAt)
			m0.Spec.HTTPReq.Header["X-Custom"] = "different"
			m1 := makeSame6000InTestOwnMock("m-noisy", rawURL, `{"from":"noisy"}`, baseAt.Add(time.Millisecond))
			m1.Noise = []string{"header.Accept"}
			m2 := makeSame6000InTestOwnMock("m-exact-1", rawURL, `{"from":"exact-1"}`, baseAt.Add(2*time.Millisecond))
			m3 := makeSame6000InTestOwnMock("m-exact-2", rawURL, `{"from":"exact-2"}`, baseAt.Add(3*time.Millisecond))
			return []*models.Mock{m0, m1, m2, m3}
		}
		fast := runSeq(t, false, mk, 3)
		full := runSeq(t, true, mk, 3)
		for i := range fast {
			if fast[i] != full[i] {
				t.Fatalf("call %d divergence: fast=%q full=%q", i, fast[i], full[i])
			}
		}
	})

	t.Run("consume_cursor_saturate_own_falls_back", func(t *testing.T) {
		mk := func() []*models.Mock {
			out := make([]*models.Mock, 6)
			for i := 0; i < 6; i++ {
				m := makeSame6000InTestOwnMock(
					fmt.Sprintf("cur-%02d", i),
					rawURL,
					fmt.Sprintf(`{"c":%d}`, i),
					baseAt.Add(time.Duration(i)*time.Millisecond),
				)
				m.TestModeInfo.Consume = models.ConsumeCursorSaturate
				out[i] = m
			}
			return out
		}
		fast := runSeq(t, false, mk, 8)
		full := runSeq(t, true, mk, 8)
		for i := range fast {
			if fast[i] != full[i] {
				t.Fatalf("call %d divergence: fast=%q full=%q", i, fast[i], full[i])
			}
		}
	})
}
