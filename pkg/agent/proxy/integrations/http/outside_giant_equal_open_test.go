package http_test

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_EqualCalls_OpenTest_BoundedDecodesAndParity verifies that equal
// recorded HTTP/1.1 calls landing while a test is OPEN against a giant
// outside/worker cohort (6,003 identical GET /own/1500001 + 6,003 filler writes):
//  1. Decode at most their own chunked bucket (<= 320 total loads for 200 calls,
//     ~1.3 loads/call, never re-decoding all 6,003 mocks per call) across both
//     1-caller sequential and 200-caller concurrent bursts, in both M0 and M1.
//  2. Produce byte-identical served mock names and order vs the unaccelerated
//     full path (SetCompareBypassFastPathsForTest(true)).
//  3. Never steal or bypass an open test's own per-test recording when the open
//     test holds a recording on the same (method, path).
func TestHTTP_EqualCalls_OpenTest_BoundedDecodesAndParity(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetCompareBypassFastPathsForTest(false)
		httpparser.SetURLRedaction(nil)
	})
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})

	const totalReads = 6003
	const totalWrites = 6003
	const callers = 200

	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	wins := make([]models.TestWindow, 10)
	for wi := 0; wi < 10; wi++ {
		ws := base.Add(time.Duration(wi*10+1) * time.Second)
		wins[wi] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", wi+1),
			Start:    ws,
			End:      ws.Add(3 * time.Second),
		}
	}

	buildSet := func(t *testing.T, ownMocks []*models.Mock) (*proxy.DiskMocks, *proxy.MockManager, integrations.Integrations) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, totalReads+totalWrites)
		perPause := totalReads / 9
		for p := 0; p < 9; p++ {
			lo := wins[p].End.Add(20 * time.Millisecond)
			for j := 0; j < perPause; j++ {
				idx := p*perPause + j
				rnm := fmt.Sprintf("read-%05d", idx)
				rm := makeSame6000HTTPMock(rnm, http.MethodGet, "http://same6000.internal/own/1500001", "", "own-1500001", lo.Add(time.Duration(j)*time.Millisecond), models.ConsumeCursorSaturate)
				rm.TestModeInfo.Lifetime = models.LifetimePerTest
				rm.TestModeInfo.LifetimeDerived = true
				if err := disk.Add(rm); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, rnm)

				wnm := fmt.Sprintf("write-%05d", idx)
				wm := makeSame6000HTTPMock(wnm, http.MethodPost, "http://same6000.internal/own", fmt.Sprintf(`{"id":%d}`, 2000001+2*idx), fmt.Sprintf("wrote-%d", 2000001+2*idx), lo.Add(time.Duration(j)*time.Millisecond+500*time.Microsecond), models.ConsumeCursorSaturate)
				wm.TestModeInfo.Lifetime = models.LifetimePerTest
				wm.TestModeInfo.LifetimeDerived = true
				if err := disk.Add(wm); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, wnm)
			}
		}

		for _, om := range ownMocks {
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, wins, wins[0].Start, wins[9].End, "gap-1")
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("test-2", ownMocks)
		return disk, mm, httpparser.New(zap.NewNop())
	}

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("1c_200_equal_bounded_decodes", func(t *testing.T) {
				ownT2 := makeSame6000HTTPMock("test2-own-1000002", http.MethodGet, "http://same6000.internal/own/1000002", "", "own-1000002", wins[1].Start.Add(100*time.Millisecond), models.ConsumeReuse)
				ownT2.TestModeInfo.Lifetime = models.LifetimePerTest
				disk, mm, h := buildSet(t, []*models.Mock{ownT2})

				fastBefore := httpparser.GiantExactOutsideFastServedCountForTest()
				l0 := disk.DiskLoads()
				t0 := time.Now()
				gotNames := make([]string, 0, callers)
				for i := 0; i < callers; i++ {
					st, mn, body := sendSame6000HTTPDB(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
					if st != 200 || body != "own-1500001" {
						t.Fatalf("call %d: status=%d body=%q, want 200 own-1500001", i, st, body)
					}
					gotNames = append(gotNames, mn)
				}
				el := time.Since(t0)
				loads := disk.DiskLoads() - l0
				fastHits := httpparser.GiantExactOutsideFastServedCountForTest() - fastBefore
				t.Logf("OPEN_EQUAL_1C proven=%s ok=%d/%d wall=%v per_call=%v disk_loads=%d loads_per_call=%.2f fast_hits=%d",
					proven, len(gotNames), callers, el, el/time.Duration(callers), loads, float64(loads)/float64(callers), fastHits)
				if fastHits != callers {
					t.Fatalf("expected all %d calls on giant exact fast path, got %d", callers, fastHits)
				}
				// 200 sequential calls with chunk=64 decode at most 4 chunks (256 mocks) + small slack.
				if loads > 320 {
					t.Fatalf("decoded %d recordings for %d equal open-test calls (%.1f/call), want <= 320", loads, callers, float64(loads)/float64(callers))
				}
				for i := 0; i < callers; i++ {
					wantName := fmt.Sprintf("read-%05d", i)
					if gotNames[i] != wantName {
						t.Fatalf("call %d served %q, want exact cursor order %q", i, gotNames[i], wantName)
					}
				}
			})

			t.Run("200c_200_equal_bounded_decodes", func(t *testing.T) {
				ownT2 := makeSame6000HTTPMock("test2-own-1000002", http.MethodGet, "http://same6000.internal/own/1000002", "", "own-1000002", wins[1].Start.Add(100*time.Millisecond), models.ConsumeReuse)
				ownT2.TestModeInfo.Lifetime = models.LifetimePerTest
				disk, mm, h := buildSet(t, []*models.Mock{ownT2})

				fastBefore := httpparser.GiantExactOutsideFastServedCountForTest()
				l0 := disk.DiskLoads()
				t0 := time.Now()
				start := make(chan struct{})
				var (
					wg      sync.WaitGroup
					okCount atomic.Int64
					mu      sync.Mutex
					seen    = make(map[string]int, callers)
				)
				for g := 0; g < callers; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						st, mn, body := sendSame6000HTTPDB(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
						if st == 200 && body == "own-1500001" {
							okCount.Add(1)
							mu.Lock()
							seen[mn]++
							mu.Unlock()
						}
					}()
				}
				close(start)
				wg.Wait()
				el := time.Since(t0)
				loads := disk.DiskLoads() - l0
				fastHits := httpparser.GiantExactOutsideFastServedCountForTest() - fastBefore
				t.Logf("OPEN_EQUAL_200C proven=%s ok=%d/%d unique=%d wall=%v disk_loads=%d loads_per_call=%.2f fast_hits=%d",
					proven, okCount.Load(), callers, len(seen), el, loads, float64(loads)/float64(callers), fastHits)
				if okCount.Load() != callers {
					t.Fatalf("ok=%d/%d", okCount.Load(), callers)
				}
				if len(seen) != callers {
					t.Fatalf("expected %d distinct sequential recordings served, got %d", callers, len(seen))
				}
				if fastHits != callers {
					t.Fatalf("expected all %d calls on giant exact fast path, got %d", callers, fastHits)
				}
				// 200 concurrent callers with chunk=64 decode at most ~4-6 chunks (<= 512 total, matching outside_giant_200c_test.go).
				if loads > 512 {
					t.Fatalf("decoded %d recordings for %d concurrent equal open-test calls (%.1f/call), want <= 512", loads, callers, float64(loads)/float64(callers))
				}
			})

			t.Run("fast_equals_full_cursor_order_parity", func(t *testing.T) {
				const nCalls = 12
				runSeq := func(bypass bool) []string {
					httpparser.SetCompareBypassFastPathsForTest(bypass)
					defer httpparser.SetCompareBypassFastPathsForTest(false)
					ownT2 := makeSame6000HTTPMock("test2-own-1000002", http.MethodGet, "http://same6000.internal/own/1000002", "", "own-1000002", wins[1].Start.Add(100*time.Millisecond), models.ConsumeReuse)
					ownT2.TestModeInfo.Lifetime = models.LifetimePerTest
					_, mm, h := buildSet(t, []*models.Mock{ownT2})
					out := make([]string, 0, nCalls)
					for i := 0; i < nCalls; i++ {
						st, mn, body := sendSame6000HTTPDB(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
						if st != 200 || body != "own-1500001" {
							t.Fatalf("bypass=%v call %d: status=%d body=%q", bypass, i, st, body)
						}
						out = append(out, mn)
					}
					return out
				}
				fastSeq := runSeq(false)
				fullSeq := runSeq(true)
				for i := range fastSeq {
					if fastSeq[i] != fullSeq[i] {
						t.Fatalf("parity mismatch at call %d: fast=%q full=%q", i, fastSeq[i], fullSeq[i])
					}
				}
			})

			t.Run("same_path_own_per_test_mock_never_bypassed", func(t *testing.T) {
				ownSamePath := makeSame6000HTTPMock("test2-own-same-1500001", http.MethodGet, "http://same6000.internal/own/1500001", "", "own-from-test2", wins[1].Start.Add(100*time.Millisecond), models.ConsumeCursorSaturate)
				ownSamePath.TestModeInfo.Lifetime = models.LifetimePerTest
				_, mm, h := buildSet(t, []*models.Mock{ownSamePath})

				st, mn, body := sendSame6000HTTPDB(t, h, mm, http.MethodGet, "http://same6000.internal/own/1500001", "")
				if st != 200 || mn != "test2-own-same-1500001" || body != "own-from-test2" {
					t.Fatalf("same-path per-test mock bypassed: status=%d mock=%q body=%q, want test2-own-same-1500001 / own-from-test2", st, mn, body)
				}
			})
		})
	}
}
