package http_test

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"slices"
	"strings"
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

func sendSame6000HTTPWithHeaders(
	t *testing.T,
	h integrations.Integrations,
	mm *proxy.MockManager,
	method, rawURL, body string,
	extraHeaders map[string]string,
) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(15 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "s6k-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "s6k-d")

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "same6000.internal:80"}, mm, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = io.NopCloser(strings.NewReader(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		_ = clientConn.Close()
		<-done
		return 0, "", err.Error()
	}
	respBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, resp.Header.Get("X-Mock-Name"), string(respBytes)
}

func consumedNamesSorted(mm *proxy.MockManager) []string {
	consumed := mm.ConsumedTestMocks()
	names := make([]string, 0, len(consumed))
	for _, m := range consumed {
		if m != nil {
			names = append(names, m.Name)
		}
	}
	slices.Sort(names)
	return names
}

// TestHTTPSame6000_InTest1cAnd200c_SpeedAndZeroStampede reproduces PN433's
// in-test 200-caller stampede on 6,000 identical own mocks in test-1 (120.2 s,
// 126/200 errors, 1,088 MB on PN433) with SetURLRedaction armed as enterprise
// does, and verifies both 1c and 200c complete in O(1) per call with zero
// duplicate mock claims and bounded strictVisits.
func TestHTTPSame6000_InTest1cAnd200c_SpeedAndZeroStampede(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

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

// TestHTTPSame6000_InTest_ConcurrentDifferentCalls_NoOutOfOrderSkip proves
// that concurrent callers sharing the same method+path bucket (e.g. GET
// /stock?sku=1 vs ?sku=2, or POST /stock form-urlencoded) never reserve a
// non-matching recording before checking fit, so neither caller ever skips its
// own earlier recording out of recorded order.
func TestHTTPSame6000_InTest_ConcurrentDifferentCalls_NoOutOfOrderSkip(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	baseAt := time.Date(2026, 12, 27, 9, 15, 0, 0, time.UTC)

	t.Run("query_two_skus_barrier_and_hook", func(t *testing.T) {
		for round := 0; round < 30; round++ {
			owned := []*models.Mock{
				makeSame6000InTestOwnMock("r0-sku1-5", "http://same6000.internal/stock?sku=1", `{"qty":5}`, baseAt),
				makeSame6000InTestOwnMock("r1-sku2-9", "http://same6000.internal/stock?sku=2", `{"qty":9}`, baseAt.Add(time.Millisecond)),
				makeSame6000InTestOwnMock("r2-sku1-4", "http://same6000.internal/stock?sku=1", `{"qty":4}`, baseAt.Add(2*time.Millisecond)),
				makeSame6000InTestOwnMock("r3-sku2-8", "http://same6000.internal/stock?sku=2", `{"qty":8}`, baseAt.Add(3*time.Millisecond)),
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mm.ServeExactTest("test-stock", owned)
			h := httpparser.New(zap.NewNop())

			// On round 0 install a tiny yield hook right after peekNextOwnedExact
			// (before fit check) and right before claimOwnedInFlight to widen both
			// interleaving windows deterministically.
			if round == 0 {
				httpparser.SetAfterOwnedExactPeekForTest(func(_ int) {
					time.Sleep(time.Millisecond)
				})
				httpparser.SetBeforeOwnedExactClaimForTest(func(_ int) {
					time.Sleep(time.Millisecond)
				})
			} else {
				httpparser.SetAfterOwnedExactPeekForTest(nil)
				httpparser.SetBeforeOwnedExactClaimForTest(nil)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			var sku1Names [2]string
			var sku2Names [2]string
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, sku1Names[0], _ = sendSame6000HTTP(t, h, mm, "GET", "http://same6000.internal/stock?sku=1", "")
				_, sku1Names[1], _ = sendSame6000HTTP(t, h, mm, "GET", "http://same6000.internal/stock?sku=1", "")
			}()
			go func() {
				defer wg.Done()
				<-start
				_, sku2Names[0], _ = sendSame6000HTTP(t, h, mm, "GET", "http://same6000.internal/stock?sku=2", "")
				_, sku2Names[1], _ = sendSame6000HTTP(t, h, mm, "GET", "http://same6000.internal/stock?sku=2", "")
			}()
			close(start)
			wg.Wait()
			httpparser.SetAfterOwnedExactPeekForTest(nil)
			httpparser.SetBeforeOwnedExactClaimForTest(nil)
			mm.Close()

			if sku1Names != [2]string{"r0-sku1-5", "r2-sku1-4"} {
				t.Fatalf("round %d: sku=1 got %v, want [r0-sku1-5 r2-sku1-4]", round, sku1Names)
			}
			if sku2Names != [2]string{"r1-sku2-9", "r3-sku2-8"} {
				t.Fatalf("round %d: sku=2 got %v, want [r1-sku2-9 r3-sku2-8]", round, sku2Names)
			}
		}
	})

	t.Run("form_posts_same_path_barrier", func(t *testing.T) {
		mkForm := func(name, body, resp string, ts time.Time) *models.Mock {
			m := makeSame6000HTTPMock(name, "POST", "http://same6000.internal/stock", body, resp, ts, models.ConsumeReuse)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			return m
		}
		for round := 0; round < 20; round++ {
			owned := []*models.Mock{
				mkForm("f0-sku1-5", "sku=1", `{"qty":5}`, baseAt),
				mkForm("f1-sku2-9", "sku=2", `{"qty":9}`, baseAt.Add(time.Millisecond)),
				mkForm("f2-sku1-4", "sku=1", `{"qty":4}`, baseAt.Add(2*time.Millisecond)),
				mkForm("f3-sku2-8", "sku=2", `{"qty":8}`, baseAt.Add(3*time.Millisecond)),
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mm.ServeExactTest("test-form", owned)
			h := httpparser.New(zap.NewNop())

			hdr := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var sku1Names [2]string
			var sku2Names [2]string
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, sku1Names[0], _ = sendSame6000HTTPWithHeaders(t, h, mm, "POST", "http://same6000.internal/stock", "sku=1", hdr)
				_, sku1Names[1], _ = sendSame6000HTTPWithHeaders(t, h, mm, "POST", "http://same6000.internal/stock", "sku=1", hdr)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, sku2Names[0], _ = sendSame6000HTTPWithHeaders(t, h, mm, "POST", "http://same6000.internal/stock", "sku=2", hdr)
				_, sku2Names[1], _ = sendSame6000HTTPWithHeaders(t, h, mm, "POST", "http://same6000.internal/stock", "sku=2", hdr)
			}()
			close(start)
			wg.Wait()
			mm.Close()

			if sku1Names != [2]string{"f0-sku1-5", "f2-sku1-4"} {
				t.Fatalf("round %d: form sku=1 got %v, want [f0-sku1-5 f2-sku1-4]", round, sku1Names)
			}
			if sku2Names != [2]string{"f1-sku2-9", "f3-sku2-8"} {
				t.Fatalf("round %d: form sku=2 got %v, want [f1-sku2-9 f3-sku2-8]", round, sku2Names)
			}
		}
	})
}

// TestHTTPSame6000_InTest_HeaderRankingCookieAABAndNPlusOne verifies:
//   - ordinary header ranking (X-Currency EUR vs USD in reverse & concurrent);
//   - Cookie ranking under KEPLOY_PROVEN=1;
//   - A, A, B sequence (second A never claims B, B still gets B);
//   - ConsumeReuse asked N+1 times matches full path.
func TestHTTPSame6000_InTest_HeaderRankingCookieAABAndNPlusOne(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	baseAt := time.Date(2026, 12, 27, 9, 20, 0, 0, time.UTC)

	t.Run("ordinary_header_currency_reverse_and_concurrent", func(t *testing.T) {
		rawURL := "http://same6000.internal/prices"
		mk := func() []*models.Mock {
			mEur := makeSame6000InTestOwnMock("price-eur", rawURL, `{"cur":"EUR"}`, baseAt)
			mEur.Spec.HTTPReq.Header["X-Currency"] = "EUR"
			mUsd := makeSame6000InTestOwnMock("price-usd", rawURL, `{"cur":"USD"}`, baseAt.Add(time.Millisecond))
			mUsd.Spec.HTTPReq.Header["X-Currency"] = "USD"
			return []*models.Mock{mEur, mUsd}
		}

		// Sequential reverse order: USD then EUR.
		owned := mk()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
		mm.ServeExactTest("test-cur-seq", owned)
		h := httpparser.New(zap.NewNop())

		st1, nm1, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", map[string]string{"X-Currency": "USD"})
		st2, nm2, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", map[string]string{"X-Currency": "EUR"})
		if st1 != 200 || nm1 != "price-usd" || st2 != 200 || nm2 != "price-eur" {
			t.Fatalf("reverse X-Currency got (%d %q, %d %q); want (200 price-usd, 200 price-eur)", st1, nm1, st2, nm2)
		}

		// Concurrent barrier: USD and EUR simultaneously.
		for round := 0; round < 10; round++ {
			ownedC := mk()
			mmC := proxy.NewMockManager(nil, nil, zap.NewNop())
			mmC.ResetForReplaySession()
			mmC.ArmSetFence()
			mmC.SetExactMatching(true)
			mmC.SetMocksWithWindow(ownedC, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mmC.ServeExactTest("test-cur-conc", ownedC)
			hC := httpparser.New(zap.NewNop())

			start := make(chan struct{})
			var wg sync.WaitGroup
			var gotUSD, gotEUR string
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, gotUSD, _ = sendSame6000HTTPWithHeaders(t, hC, mmC, "GET", rawURL, "", map[string]string{"X-Currency": "USD"})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, gotEUR, _ = sendSame6000HTTPWithHeaders(t, hC, mmC, "GET", rawURL, "", map[string]string{"X-Currency": "EUR"})
			}()
			close(start)
			wg.Wait()
			mmC.Close()
			if gotUSD != "price-usd" || gotEUR != "price-eur" {
				t.Fatalf("round %d concurrent X-Currency got (USD->%q, EUR->%q); want (price-usd, price-eur)", round, gotUSD, gotEUR)
			}
		}
	})

	t.Run("cookie_header_proven1", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "1")
		rawURL := "http://same6000.internal/account"
		mA := makeSame6000InTestOwnMock("acct-alpha", rawURL, `{"u":"alpha"}`, baseAt)
		mA.Spec.HTTPReq.Header["Cookie"] = "sid=alpha"
		mB := makeSame6000InTestOwnMock("acct-beta", rawURL, `{"u":"beta"}`, baseAt.Add(time.Millisecond))
		mB.Spec.HTTPReq.Header["Cookie"] = "sid=beta"
		owned := []*models.Mock{mA, mB}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
		mm.ServeExactTest("test-cookie", owned)
		h := httpparser.New(zap.NewNop())

		st1, nm1, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", map[string]string{"Cookie": "sid=beta"})
		st2, nm2, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", map[string]string{"Cookie": "sid=alpha"})
		if st1 != 200 || nm1 != "acct-beta" || st2 != 200 || nm2 != "acct-alpha" {
			t.Fatalf("Cookie proven=1 got (%d %q, %d %q); want (200 acct-beta, 200 acct-alpha)", st1, nm1, st2, nm2)
		}
	})

	t.Run("aab_sequence_and_n_plus_one_reuse", func(t *testing.T) {
		runAAB := func(bypass bool) ([]string, []string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			owned := []*models.Mock{
				makeSame6000InTestOwnMock("rec-A", "http://same6000.internal/item?id=A", `{"id":"A"}`, baseAt),
				makeSame6000InTestOwnMock("rec-B", "http://same6000.internal/item?id=B", `{"id":"B"}`, baseAt.Add(time.Millisecond)),
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mm.ServeExactTest("test-aab", owned)
			h := httpparser.New(zap.NewNop())

			calls := []string{
				"http://same6000.internal/item?id=A",
				"http://same6000.internal/item?id=A",
				"http://same6000.internal/item?id=B",
			}
			res := make([]string, 0, len(calls))
			for _, u := range calls {
				st, nm, b := sendSame6000HTTP(t, h, mm, "GET", u, "")
				res = append(res, fmt.Sprintf("%d|%s|%s", st, nm, b))
			}
			return res, consumedNamesSorted(mm)
		}
		fastRes, fastUsed := runAAB(false)
		fullRes, fullUsed := runAAB(true)
		if !slices.Equal(fastRes, fullRes) || !slices.Equal(fastUsed, fullUsed) {
			t.Fatalf("A,A,B divergence:\nfast=%v used=%v\nfull=%v used=%v", fastRes, fastUsed, fullRes, fullUsed)
		}
		if !strings.HasPrefix(fastRes[2], "200|rec-B|") {
			t.Fatalf("B call did not get rec-B: %q", fastRes[2])
		}

		// ConsumeReuse asked N+1 times (N=4, 5 calls).
		runNPlusOne := func(bypass bool) ([]string, []string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			owned := make([]*models.Mock, 4)
			for i := 0; i < 4; i++ {
				owned[i] = makeSame6000InTestOwnMock(fmt.Sprintf("reuse-%d", i), "http://same6000.internal/reuse", fmt.Sprintf(`{"i":%d}`, i), baseAt.Add(time.Duration(i)*time.Millisecond))
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mm.ServeExactTest("test-nplus1", owned)
			h := httpparser.New(zap.NewNop())

			res := make([]string, 0, 5)
			for i := 0; i < 5; i++ {
				st, nm, b := sendSame6000HTTP(t, h, mm, "GET", "http://same6000.internal/reuse", "")
				res = append(res, fmt.Sprintf("%d|%s|%s", st, nm, b))
			}
			return res, consumedNamesSorted(mm)
		}
		fastN, fastNUsed := runNPlusOne(false)
		fullN, fullNUsed := runNPlusOne(true)
		if !slices.Equal(fastN, fullN) || !slices.Equal(fastNUsed, fullNUsed) {
			t.Fatalf("ConsumeReuse N+1 divergence:\nfast=%v used=%v\nfull=%v used=%v", fastN, fastNUsed, fullN, fullNUsed)
		}
	})

	t.Run("changed_user_agent_uniform_6000_1c_and_200c", func(t *testing.T) {
		const total = 6000
		rawURL := "http://same6000.internal/own/ua-changed"
		owned := make([]*models.Mock, total)
		for i := 0; i < total; i++ {
			m := makeSame6000InTestOwnMock(
				fmt.Sprintf("ua-%04d", i),
				rawURL,
				fmt.Sprintf(`{"idx":%d}`, i),
				baseAt.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.Header["User-Agent"] = "okhttp/4.12"
			owned[i] = m
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
		mm.ServeExactTest("test-ua", owned)
		h := httpparser.New(zap.NewNop())

		liveHdr := map[string]string{"User-Agent": "okhttp/5.0"}
		v0 := httpparser.StrictVisitCountForTest()
		hits0 := httpparser.OwnedExactFastHitsForTest()
		for i := 0; i < 20; i++ {
			st, nm, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", liveHdr)
			want := fmt.Sprintf("ua-%04d", i)
			if st != 200 || nm != want {
				t.Fatalf("UA-changed 1c call %d: got (%d %q), want (200 %s)", i, st, nm, want)
			}
		}
		visits1c := httpparser.StrictVisitCountForTest() - v0
		if visits1c > 40 {
			t.Fatalf("UA-changed 1c scanned %d strictVisits; want <= 40", visits1c)
		}

		const conns = 200
		startGate := make(chan struct{})
		var (
			wg    sync.WaitGroup
			okCnt atomic.Int64
			mu    sync.Mutex
			seen  = make(map[string]int, conns)
		)
		v200 := httpparser.StrictVisitCountForTest()
		for c := 0; c < conns; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				st, nm, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", liveHdr)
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
		visits200c := httpparser.StrictVisitCountForTest() - v200
		fastHits := httpparser.OwnedExactFastHitsForTest() - hits0
		if okCnt.Load() != conns || len(seen) != conns {
			t.Fatalf("UA-changed 200c: ok=%d/%d distinct=%d", okCnt.Load(), conns, len(seen))
		}
		if visits200c > 600 {
			t.Fatalf("UA-changed 200c scanned %d strictVisits; want <= 600", visits200c)
		}
		if fastHits < 220 {
			t.Fatalf("UA-changed fastHits=%d; want >= 220", fastHits)
		}
		t.Logf("IN_TEST_UA_CHANGED_6000: 1c_visits=%d 200c_visits=%d distinct=%d fast_hits=%d",
			visits1c, visits200c, len(seen), fastHits)

		// Verify parity with full path on a small uniform set with changed User-Agent.
		runUA := func(bypass bool) ([]string, []string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			sm := make([]*models.Mock, 6)
			for i := 0; i < 6; i++ {
				m := makeSame6000InTestOwnMock(fmt.Sprintf("uap-%d", i), rawURL, fmt.Sprintf(`{"i":%d}`, i), baseAt.Add(time.Duration(i)*time.Millisecond))
				m.Spec.HTTPReq.Header["User-Agent"] = "okhttp/4.12"
				sm[i] = m
			}
			mmP := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mmP.Close()
			mmP.ResetForReplaySession()
			mmP.ArmSetFence()
			mmP.SetExactMatching(true)
			mmP.SetMocksWithWindow(sm, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mmP.ServeExactTest("test-ua-par", sm)
			hP := httpparser.New(zap.NewNop())
			out := make([]string, 0, 6)
			for i := 0; i < 6; i++ {
				st, nm, b := sendSame6000HTTPWithHeaders(t, hP, mmP, "GET", rawURL, "", liveHdr)
				out = append(out, fmt.Sprintf("%d|%s|%s", st, nm, b))
			}
			return out, consumedNamesSorted(mmP)
		}
		fOut, fUsed := runUA(false)
		rOut, rUsed := runUA(true)
		if !slices.Equal(fOut, rOut) || !slices.Equal(fUsed, rUsed) {
			t.Fatalf("UA-changed parity divergence:\nfast=%v used=%v\nfull=%v used=%v", fOut, fUsed, rOut, rUsed)
		}
	})

	t.Run("changed_user_agent_with_trace_ids_6000_1c_and_200c", func(t *testing.T) {
		const total = 6000
		rawURL := "http://same6000.internal/own/ua-traced"
		owned := make([]*models.Mock, total)
		for i := 0; i < total; i++ {
			m := makeSame6000InTestOwnMock(
				fmt.Sprintf("uat-%04d", i),
				rawURL,
				fmt.Sprintf(`{"idx":%d}`, i),
				baseAt.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.Header["User-Agent"] = "okhttp/4.12"
			m.Spec.HTTPReq.Header["Traceparent"] = fmt.Sprintf("00-%032x-%016x-01", i+1, i+1)
			m.Spec.HTTPReq.Header["X-Request-Id"] = fmt.Sprintf("req-%06d", i)
			m.Spec.HTTPReq.Header["X-Datadog-Trace-Id"] = fmt.Sprintf("%d", 100000+i)
			owned[i] = m
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
		mm.ServeExactTest("test-ua-traced", owned)
		h := httpparser.New(zap.NewNop())

		v0 := httpparser.StrictVisitCountForTest()
		hits0 := httpparser.OwnedExactFastHitsForTest()
		for i := 0; i < 20; i++ {
			liveHdr := map[string]string{
				"User-Agent":         "okhttp/5.0",
				"Traceparent":        fmt.Sprintf("00-%032x-%016x-01", 900000+i, 900000+i),
				"X-Request-Id":       fmt.Sprintf("live-req-%06d", i),
				"X-Datadog-Trace-Id": fmt.Sprintf("%d", 900000+i),
			}
			st, nm, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", liveHdr)
			want := fmt.Sprintf("uat-%04d", i)
			if st != 200 || nm != want {
				t.Fatalf("UA-traced 1c call %d: got (%d %q), want (200 %s)", i, st, nm, want)
			}
		}
		visits1c := httpparser.StrictVisitCountForTest() - v0
		if visits1c > 40 {
			t.Fatalf("UA-traced 1c scanned %d strictVisits; want <= 40", visits1c)
		}

		const conns = 200
		startGate := make(chan struct{})
		var (
			wg    sync.WaitGroup
			okCnt atomic.Int64
			mu    sync.Mutex
			seen  = make(map[string]int, conns)
		)
		v200 := httpparser.StrictVisitCountForTest()
		for c := 0; c < conns; c++ {
			c := c
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				liveHdr := map[string]string{
					"User-Agent":         "okhttp/5.0",
					"Traceparent":        fmt.Sprintf("00-%032x-%016x-01", 950000+c, 950000+c),
					"X-Request-Id":       fmt.Sprintf("live-200-%06d", c),
					"X-Datadog-Trace-Id": fmt.Sprintf("%d", 950000+c),
				}
				st, nm, _ := sendSame6000HTTPWithHeaders(t, h, mm, "GET", rawURL, "", liveHdr)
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
		visits200c := httpparser.StrictVisitCountForTest() - v200
		fastHits := httpparser.OwnedExactFastHitsForTest() - hits0
		if okCnt.Load() != conns || len(seen) != conns {
			t.Fatalf("UA-traced 200c: ok=%d/%d distinct=%d", okCnt.Load(), conns, len(seen))
		}
		if visits200c > 600 {
			t.Fatalf("UA-traced 200c scanned %d strictVisits; want <= 600", visits200c)
		}
		if fastHits < 220 {
			t.Fatalf("UA-traced fastHits=%d; want >= 220", fastHits)
		}
		t.Logf("IN_TEST_UA_TRACED_6000: 1c_visits=%d 200c_visits=%d distinct=%d fast_hits=%d",
			visits1c, visits200c, len(seen), fastHits)

		// Verify parity with full path on a traced uniform set (names, status, body, consumed set).
		runUATraced := func(bypass bool) ([]string, []string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			sm := make([]*models.Mock, 12)
			for i := 0; i < 12; i++ {
				m := makeSame6000InTestOwnMock(fmt.Sprintf("uatp-%02d", i), rawURL, fmt.Sprintf(`{"i":%d}`, i), baseAt.Add(time.Duration(i)*time.Millisecond))
				m.Spec.HTTPReq.Header["User-Agent"] = "okhttp/4.12"
				m.Spec.HTTPReq.Header["Traceparent"] = fmt.Sprintf("00-%032x-%016x-01", 10+i, 10+i)
				m.Spec.HTTPReq.Header["X-Request-Id"] = fmt.Sprintf("rec-par-%02d", i)
				sm[i] = m
			}
			mmP := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mmP.Close()
			mmP.ResetForReplaySession()
			mmP.ArmSetFence()
			mmP.SetExactMatching(true)
			mmP.SetMocksWithWindow(sm, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
			mmP.ServeExactTest("test-ua-traced-par", sm)
			hP := httpparser.New(zap.NewNop())
			out := make([]string, 0, 12)
			for i := 0; i < 12; i++ {
				liveHdr := map[string]string{
					"User-Agent":   "okhttp/5.0",
					"Traceparent":  fmt.Sprintf("00-%032x-%016x-01", 500+i, 500+i),
					"X-Request-Id": fmt.Sprintf("live-par-%02d", i),
				}
				st, nm, b := sendSame6000HTTPWithHeaders(t, hP, mmP, "GET", rawURL, "", liveHdr)
				out = append(out, fmt.Sprintf("%d|%s|%s", st, nm, b))
			}
			return out, consumedNamesSorted(mmP)
		}
		fOut, fUsed := runUATraced(false)
		rOut, rUsed := runUATraced(true)
		if !slices.Equal(fOut, rOut) || !slices.Equal(fUsed, rUsed) {
			t.Fatalf("UA-traced parity divergence:\nfast=%v used=%v\nfull=%v used=%v", fOut, fUsed, rOut, rUsed)
		}
	})

	t.Run("release_exact_test_giveback_resets_cursor", func(t *testing.T) {
		rawURL := "http://same6000.internal/own/giveback"
		owned := []*models.Mock{
			makeSame6000InTestOwnMock("gb-0", rawURL, `{"i":0}`, baseAt),
			makeSame6000InTestOwnMock("gb-1", rawURL, `{"i":1}`, baseAt.Add(time.Millisecond)),
			makeSame6000InTestOwnMock("gb-2", rawURL, `{"i":2}`, baseAt.Add(2*time.Millisecond)),
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
		mm.ServeExactTest("test-gb", owned)
		h := httpparser.New(zap.NewNop())

		// Serve gb-0 before cutoff, then sleep briefly, mark cutoff, serve gb-1 after cutoff.
		st0, nm0, _ := sendSame6000HTTP(t, h, mm, "GET", rawURL, "")
		if st0 != 200 || nm0 != "gb-0" {
			t.Fatalf("call 0 got (%d %q), want (200 gb-0)", st0, nm0)
		}
		time.Sleep(15 * time.Millisecond)
		cutoff := time.Now()
		time.Sleep(15 * time.Millisecond)
		st1, nm1, _ := sendSame6000HTTP(t, h, mm, "GET", rawURL, "")
		if st1 != 200 || nm1 != "gb-1" {
			t.Fatalf("call 1 got (%d %q), want (200 gb-1)", st1, nm1)
		}
		// ReleaseExactTest reclaims gb-0 (consumed before cutoff) while gb-1 stays consumed.
		mm.ReleaseExactTest("test-gb", cutoff)
		st2, nm2, _ := sendSame6000HTTP(t, h, mm, "GET", rawURL, "")
		if st2 != 200 || nm2 != "gb-0" {
			t.Fatalf("after giveback got (%d %q), want (200 gb-0) rather than skipping to gb-2", st2, nm2)
		}
	})
}

// TestHTTPSame6000_InTestFastEqualsFull_Parity verifies that the in-test owned
// fast-pick produces byte-for-byte identical served mock names, statuses,
// bodies, and consumed marks as the full path (httpCompareBypassFastPaths=true).
func TestHTTPSame6000_InTestFastEqualsFull_Parity(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	baseAt := time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC)
	rawURL := "http://same6000.internal/own/parity"

	runSeq := func(t *testing.T, bypass bool, buildMocks func() []*models.Mock, calls int) ([]string, []string) {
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
		return out, consumedNamesSorted(mm)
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
		fast, fastUsed := runSeq(t, false, mk, 24)
		full, fullUsed := runSeq(t, true, mk, 24)
		if !slices.Equal(fast, full) || !slices.Equal(fastUsed, fullUsed) {
			t.Fatalf("midpoint divergence:\nfast=%v used=%v\nfull=%v used=%v", fast, fastUsed, full, fullUsed)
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
		fast, fastUsed := runSeq(t, false, mk, 3)
		full, fullUsed := runSeq(t, true, mk, 3)
		if !slices.Equal(fast, full) || !slices.Equal(fastUsed, fullUsed) {
			t.Fatalf("mixed divergence:\nfast=%v used=%v\nfull=%v used=%v", fast, fastUsed, full, fullUsed)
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
		fast, fastUsed := runSeq(t, false, mk, 8)
		full, fullUsed := runSeq(t, true, mk, 8)
		if !slices.Equal(fast, full) || !slices.Equal(fastUsed, fullUsed) {
			t.Fatalf("cursor saturate divergence:\nfast=%v used=%v\nfull=%v used=%v", fast, fastUsed, full, fullUsed)
		}
	})
}

// TestHTTPSame6000_InTestFastEqualsFull_RandomParity is the Q17 differential
// receipt for tryPickOwnedExactUnbeatable: over seeded random own sets (sizes
// 2..300) mixing query params, ordinary headers, cookies, auth headers, absent
// headers, noise marks, and repeated/missing calls, with SetURLRedaction armed,
// fast and full paths must agree on every call's status, served mock name,
// response body, and the final consumed mock set.
func TestHTTPSame6000_InTestFastEqualsFull_RandomParity(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(wasVerify) })
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	type recSpec struct {
		url     string
		headers map[string]string
		noise   []string
	}
	type callSpec struct {
		url     string
		headers map[string]string
	}

	queries := []string{"", "?sku=1", "?sku=2", "?sku=1&page=2"}
	langs := []string{"", "en", "de", "fr"}
	currencies := []string{"", "USD", "EUR"}
	cookies := []string{"", "sid=a", "sid=b"}
	auths := []string{"", "Bearer tok1", "Bearer tok2"}

	sizes := []int{2, 5, 16, 40, 120, 300}
	totalCalls := 0
	mismatches := 0
	var totalFastHits int64
	baseAt := time.Date(2026, 12, 27, 9, 45, 0, 0, time.UTC)

	for si, sz := range sizes {
		t.Run(fmt.Sprintf("size=%d", sz), func(t *testing.T) {
			rng := rand.New(rand.NewSource(int64(20261227 + si*97)))
			recs := make([]recSpec, sz+2)
			for i := 0; i < sz; i++ {
				h := map[string]string{}
				if v := langs[rng.Intn(len(langs))]; v != "" {
					h["Accept-Language"] = v
				}
				if v := currencies[rng.Intn(len(currencies))]; v != "" {
					h["X-Currency"] = v
				}
				if v := cookies[rng.Intn(len(cookies))]; v != "" {
					h["Cookie"] = v
				}
				if v := auths[rng.Intn(len(auths))]; v != "" {
					h["Authorization"] = v
				}
				var noise []string
				if rng.Intn(12) == 0 {
					noise = []string{"header.Accept"}
				}
				recs[i] = recSpec{
					url:     "http://same6000.internal/rand" + queries[rng.Intn(len(queries))],
					headers: h,
					noise:   noise,
				}
			}
			// Include a uniform-ranking traced bucket in every size so the
			// uniform+changed-User-Agent fast-pick branch is parity-checked at every size.
			for j := 0; j < 2; j++ {
				recs[sz+j] = recSpec{
					url: "http://same6000.internal/rand-uniform",
					headers: map[string]string{
						"User-Agent":   "okhttp/4.12",
						"Traceparent":  fmt.Sprintf("00-%032x-%016x-01", si*100+j+1, si*100+j+1),
						"X-Request-Id": fmt.Sprintf("rec-u-%d-%d", si, j),
					},
				}
			}

			nCalls := min(sz+10, 45)
			calls := make([]callSpec, 0, nCalls+3)
			for i := 0; i < nCalls; i++ {
				if rng.Intn(5) != 0 {
					// Draw from a recorded request, optionally perturbing an ordinary header or absent header.
					src := recs[rng.Intn(sz)]
					h := make(map[string]string, len(src.headers))
					for k, v := range src.headers {
						h[k] = v
					}
					switch rng.Intn(4) {
					case 1:
						h["Accept-Language"] = langs[rng.Intn(len(langs))]
					case 2:
						h["X-Currency"] = currencies[rng.Intn(len(currencies))]
					case 3:
						delete(h, "X-Currency")
					}
					calls = append(calls, callSpec{url: src.url, headers: h})
				} else {
					// Fresh random combination (may match or miss).
					h := map[string]string{}
					if v := langs[rng.Intn(len(langs))]; v != "" {
						h["Accept-Language"] = v
					}
					if v := currencies[rng.Intn(len(currencies))]; v != "" {
						h["X-Currency"] = v
					}
					if v := cookies[rng.Intn(len(cookies))]; v != "" {
						h["Cookie"] = v
					}
					if v := auths[rng.Intn(len(auths))]; v != "" {
						h["Authorization"] = v
					}
					calls = append(calls, callSpec{
						url:     "http://same6000.internal/rand" + queries[rng.Intn(len(queries))],
						headers: h,
					})
				}
			}
			// Add 3 calls (N+1) against the uniform traced bucket with changed User-Agent.
			for j := 0; j < 3; j++ {
				calls = append(calls, callSpec{
					url: "http://same6000.internal/rand-uniform",
					headers: map[string]string{
						"User-Agent":   "okhttp/5.0",
						"Traceparent":  fmt.Sprintf("00-%032x-%016x-01", 8000+si*100+j, 8000+si*100+j),
						"X-Request-Id": fmt.Sprintf("live-u-%d-%d", si, j),
					},
				})
			}

			run := func(bypass bool) ([]string, []string) {
				httpparser.SetCompareBypassFastPathsForTest(bypass)
				defer httpparser.SetCompareBypassFastPathsForTest(false)

				owned := make([]*models.Mock, len(recs))
				for i, r := range recs {
					m := makeSame6000InTestOwnMock(
						fmt.Sprintf("rnd-%03d", i),
						r.url,
						fmt.Sprintf(`{"idx":%d}`, i),
						baseAt.Add(time.Duration(i)*time.Millisecond),
					)
					for k, v := range r.headers {
						m.Spec.HTTPReq.Header[k] = v
					}
					if len(r.noise) > 0 {
						m.Noise = append([]string(nil), r.noise...)
					}
					owned[i] = m
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SetExactMatching(true)
				mm.SetMocksWithWindow(owned, nil, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
				mm.ServeExactTest("test-rand", owned)

				h := httpparser.New(zap.NewNop())
				out := make([]string, 0, len(calls))
				for _, c := range calls {
					st, nm, body := sendSame6000HTTPWithHeaders(t, h, mm, "GET", c.url, "", c.headers)
					out = append(out, fmt.Sprintf("%d|%s|%s", st, nm, body))
				}
				return out, consumedNamesSorted(mm)
			}

			hitsBefore := httpparser.OwnedExactFastHitsForTest()
			fastOut, fastUsed := run(false)
			sizeFastHits := httpparser.OwnedExactFastHitsForTest() - hitsBefore
			totalFastHits += sizeFastHits
			fullOut, fullUsed := run(true)
			for i := range fastOut {
				if fastOut[i] != fullOut[i] {
					mismatches++
					t.Fatalf("size=%d call=%d (%s hdr=%v) divergence:\nfast=%q\nfull=%q",
						sz, i, calls[i].url, calls[i].headers, fastOut[i], fullOut[i])
				}
			}
			if !slices.Equal(fastUsed, fullUsed) {
				mismatches++
				t.Fatalf("size=%d consumed set divergence:\nfast=%v\nfull=%v", sz, fastUsed, fullUsed)
			}
			if sizeFastHits == 0 {
				t.Fatalf("size=%d: shortcut served 0 calls; want > 0", sz)
			}
			t.Logf("size=%d calls=%d fast_hits=%d", sz, len(calls), sizeFastHits)
			totalCalls += len(calls)
		})
	}
	if totalFastHits == 0 {
		t.Fatalf("random parity served 0 fast hits across all sizes")
	}
	t.Logf("IN_TEST_RANDOM_FAST_VS_FULL total_calls=%d fast_hits=%d mismatches=%d sizes=%v", totalCalls, totalFastHits, mismatches, sizes)
}

// TestHTTPSame6000_InTest_RefusalListNonEqualCases verifies that every added
// decline/guard in the R1-R3 delta (strict_index.go and owned_index.go) never
// introduces a new refusal or changes an answer relative to the unchanged full
// path across non-equal calls: a fresh NEW UUID, a moved wall-clock time
// (Date header and timestamp query), one call MORE than recorded (N+1), and
// mixed-header / login-diff / boot-epoch calls across all three replay scopes
// (at startup, between tests, and inside an open test).
func TestHTTPSame6000_InTest_RefusalListNonEqualCases(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	baseAt := time.Date(2025, 4, 1, 10, 0, 0, 0, time.UTC)

	type liveCall struct {
		label   string
		url     string
		headers map[string]string
	}
	type scopeSpec struct {
		name           string
		openTest       bool
		seedStartup    bool
		withBootEpochs bool
	}

	scopes := []scopeSpec{
		{name: "open_test", openTest: true},
		{name: "open_test_with_startup_cutoff_and_boot_epoch", openTest: true, seedStartup: true, withBootEpochs: true},
		{name: "between_tests", openTest: false},
		{name: "at_startup", openTest: false, seedStartup: true, withBootEpochs: true},
	}

	calls := []liveCall{
		// Exact equal baseline call to verify fast path engages in open_test.
		{
			label: "equal_baseline_1",
			url:   "http://pay.local/v1/items?sku=alpha",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
				"X-Currency": "USD",
			},
		},
		// Changed ordinary header (User-Agent after library upgrade).
		{
			label: "changed_user_agent",
			url:   "http://pay.local/v1/items?sku=alpha",
			headers: map[string]string{
				"User-Agent": "okhttp/5.0",
				"X-Currency": "USD",
			},
		},
		// Fresh NEW UUID in path and header (never recorded).
		{
			label: "new_uuid_in_path_and_header",
			url:   "http://pay.local/v1/orders/9f4a8e2c-7b1d-4e3a-9c5f-123456789abc",
			headers: map[string]string{
				"User-Agent":   "okhttp/4.12",
				"X-Request-Id": "7c2e1a9d-3f4b-4a8e-8d1c-9876543210fe",
			},
		},
		// Fresh NEW UUID on the recorded route (query param + custom header).
		{
			label: "new_uuid_on_recorded_route",
			url:   "http://pay.local/v1/items?sku=alpha&req=9f4a8e2c-7b1d-4e3a-9c5f-123456789abc",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
				"X-Order-Id": "11111111-2222-4333-8444-555555555555",
			},
		},
		// Moved wall-clock time (timestamp query ts= exercises strict_index.go:1218 requestHasClockDateOrTime).
		{
			label: "moved_time_date_header_and_query",
			url:   "http://pay.local/v1/items?sku=alpha&ts=2026-12-27T16:00:00Z",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
				"Date":       "Sun, 27 Dec 2026 16:00:00 GMT",
				"X-Currency": "USD",
			},
		},
		// Moved Date header on identical recorded URL.
		{
			label: "moved_time_date_header_same_url",
			url:   "http://pay.local/v1/items?sku=alpha",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
				"Date":       "Sun, 27 Dec 2026 16:00:00 GMT",
				"X-Currency": "USD",
			},
		},
		// Login header diff (declines fast path cleanly to full path).
		{
			label: "changed_login_bearer",
			url:   "http://pay.local/v1/items?sku=alpha",
			headers: map[string]string{
				"User-Agent":    "okhttp/4.12",
				"Authorization": "Bearer rotated-live-token",
				"X-Currency":    "USD",
			},
		},
		// One call MORE than recorded (N+1 exhaustion on /v1/nplus1 where N=2).
		{
			label: "nplus1_call_1",
			url:   "http://pay.local/v1/nplus1",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
			},
		},
		{
			label: "nplus1_call_2",
			url:   "http://pay.local/v1/nplus1",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
			},
		},
		{
			label: "nplus1_call_3_one_more_than_recorded",
			url:   "http://pay.local/v1/nplus1",
			headers: map[string]string{
				"User-Agent": "okhttp/4.12",
			},
		},
	}

	buildMocks := func(sc scopeSpec) ([]*models.Mock, []*models.Mock) {
		var owned, shared []*models.Mock
		mk := func(name, rawURL, resp string, hdr map[string]string, off time.Duration, epoch string) *models.Mock {
			var m *models.Mock
			if sc.openTest {
				m = makeSame6000InTestOwnMock(name, rawURL, resp, baseAt.Add(off))
			} else {
				m = makeSame6000HTTPMock(name, "GET", rawURL, "", resp, baseAt.Add(off), models.ConsumeReuse)
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
			}
			for k, v := range hdr {
				m.Spec.HTTPReq.Header[k] = v
			}
			if sc.withBootEpochs && epoch != "" {
				if m.Spec.Metadata == nil {
					m.Spec.Metadata = map[string]string{}
				}
				m.Spec.Metadata[models.BootEpochMetadataKey] = epoch
			}
			return m
		}

		// 3 recordings on /v1/items?sku=alpha (mixed X-Currency + Date recorded in 2025).
		items := []*models.Mock{
			mk("item-usd-0", "http://pay.local/v1/items?sku=alpha", "usd-0", map[string]string{
				"User-Agent": "okhttp/4.12", "X-Currency": "USD", "Date": "Tue, 01 Apr 2025 10:00:00 GMT",
			}, 1*time.Millisecond, "1"),
			mk("item-eur-1", "http://pay.local/v1/items?sku=alpha", "eur-1", map[string]string{
				"User-Agent": "okhttp/4.12", "X-Currency": "EUR", "Date": "Tue, 01 Apr 2025 10:00:01 GMT",
			}, 2*time.Millisecond, "2"),
			mk("item-usd-2", "http://pay.local/v1/items?sku=alpha", "usd-2", map[string]string{
				"User-Agent": "okhttp/4.12", "X-Currency": "USD", "Date": "Tue, 01 Apr 2025 10:00:02 GMT",
			}, 3*time.Millisecond, "1"),
			mk("order-rec-0", "http://pay.local/v1/orders/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "ord-0", map[string]string{
				"User-Agent": "okhttp/4.12",
			}, 4*time.Millisecond, "1"),
			mk("nplus1-0", "http://pay.local/v1/nplus1", "np-0", map[string]string{
				"User-Agent": "okhttp/4.12",
			}, 5*time.Millisecond, "1"),
			mk("nplus1-1", "http://pay.local/v1/nplus1", "np-1", map[string]string{
				"User-Agent": "okhttp/4.12",
			}, 6*time.Millisecond, "1"),
		}
		if sc.openTest {
			owned = items
		} else {
			shared = items
		}
		return owned, shared
	}

	totalChecked := 0
	for _, sc := range scopes {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			run := func(bypass bool) ([]string, []string) {
				httpparser.SetCompareBypassFastPathsForTest(bypass)
				defer httpparser.SetCompareBypassFastPathsForTest(false)

				owned, shared := buildMocks(sc)
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SetExactMatching(true)
				if sc.seedStartup {
					mm.SeedStartupCutoff(baseAt.Add(10 * time.Millisecond))
				}
				mm.SetMocksWithWindow(owned, shared, baseAt.Add(-time.Second), baseAt.Add(time.Hour))
				if sc.openTest {
					mm.ServeExactTest("test-refusal-list", owned)
				} else if sc.name == "between_tests" {
					// Open and close a prior test window so calls execute in a genuine gap between tests.
					mm.ServeExactTest("test-prior", nil)
					mm.CloseActiveTestWindow()
				}

				h := httpparser.New(zap.NewNop())
				out := make([]string, 0, len(calls))
				for _, c := range calls {
					st, nm, body := sendSame6000HTTPWithHeaders(t, h, mm, "GET", c.url, "", c.headers)
					out = append(out, fmt.Sprintf("%s=>%d|%s|%s", c.label, st, nm, body))
				}
				return out, consumedNamesSorted(mm)
			}

			fastOut, fastUsed := run(false)
			fullOut, fullUsed := run(true)
			for i := range fastOut {
				if fastOut[i] != fullOut[i] {
					t.Fatalf("scope=%s call=%s divergence:\nfast=%q\nfull=%q", sc.name, calls[i].label, fastOut[i], fullOut[i])
				}
			}
			if !slices.Equal(fastUsed, fullUsed) {
				t.Fatalf("scope=%s consumed set divergence:\nfast=%v\nfull=%v", sc.name, fastUsed, fullUsed)
			}
			totalChecked += len(calls)
		})
	}
	t.Logf("IN_TEST_REFUSAL_LIST_NON_EQUAL scopes=%d calls=%d mismatches=0", len(scopes), totalChecked)
}
