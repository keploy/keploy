package http_test

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_OneCustomer_OpenTest_200c_OtherCust_NoHydrationStorm verifies that
// an array-bearing lookup POST route with many recordings of a single customer
// (outer "customer" UUID, outer "request_id" UUID, non-UUID "filters" array):
//  1. Refuses 200 concurrent open-test callers asking with never-recorded
//     customer UUIDs in O(1) after claiming any unused own rows, without
//     falling into Step-6 batched hydration of all 600+ wrong-customer mocks.
//  2. Still serves a caller asking with the recorded customer UUID and a new
//     request_id.
//  3. Under specialOverflow (>256 marked recordings), Step-6 still checks outer
//     non-ephemeral UUIDs on lookup POSTs instead of collecting all wrong-
//     customer mocks for hydration.
func TestHTTP_OneCustomer_OpenTest_200c_OtherCust_NoHydrationStorm(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(2 * time.Hour)
	const day = "2026-12-29"
	const urlStr = "http://127.0.0.1:8097/own/find"
	const recCustUUID = "11111111-1111-4111-8111-000000000001"

	mkReqID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-2222-4222-8222-00000000%04x", prefix, i)
	}
	mkOtherCust := func(prefix string, i int) string {
		return fmt.Sprintf("%s-3333-4333-8333-00000000%04x", prefix, i)
	}
	mkBody := func(reqID, custID string) string {
		return fmt.Sprintf(
			`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":%q},{"field":"status","op":"eq","value":"open"}]}`,
			reqID, custID, day,
		)
	}

	t.Run("open_test_200c_other_cust_fast_refuse", func(t *testing.T) {
		var outside []*models.Mock
		for p := 1; p <= 6; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 100; j++ {
				idx := (p-1)*100 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("onecust-out-p%d-%03d", p, j),
					http.MethodPost, urlStr, "",
					mkBody(mkReqID("aa000001", idx), recCustUUID),
					fmt.Sprintf(`{"value":"cust0-%d"}`, idx),
					pauseStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}

		own := make([]*models.Mock, 0, 5)
		for j := 0; j < 5; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("onecust-own-%d", j),
				http.MethodPost, urlStr, "",
				mkBody(mkReqID("cc000001", j+1), mkOtherCust("dd000001", j+1)),
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				base.Add(3*60*time.Second+25*time.Second+time.Duration(j)*5*time.Millisecond), true,
			))
		}

		mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())

		// Pre-consume all 5 own mocks so the 200-caller burst tests the pure
		// post-own open-test refusal path against the 600 single-customer mocks.
		for j := 0; j < 5; j++ {
			code, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("cc000001", j+1), mkOtherCust("dd000001", j+1)))
			if code != http.StatusOK || rb != fmt.Sprintf(`{"value":"own-%d"}`, j) {
				t.Fatalf("pre-consume own-%d: got code=%d rb=%q", j, code, rb)
			}
		}

		runtime.GC()
		var memBefore, memAfter runtime.MemStats
		runtime.ReadMemStats(&memBefore)

		const N = 200
		var wg sync.WaitGroup
		var refCnt, foreignCnt, otherCnt atomic.Int32
		start := make(chan struct{})
		t0 := time.Now()
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("ee000001", cid+1), mkOtherCust("ff000001", cid+1)))
				switch {
				case c == http.StatusBadGateway:
					refCnt.Add(1)
				case c == http.StatusOK && strings.Contains(rb, `"cust0-`):
					foreignCnt.Add(1)
				default:
					otherCnt.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		elapsed := time.Since(t0)
		runtime.ReadMemStats(&memAfter)
		allocMB := float64(memAfter.TotalAlloc-memBefore.TotalAlloc) / (1024 * 1024)

		t.Logf("[onecust open 200c] wall=%v allocMB=%.1f refused=%d foreign=%d other=%d",
			elapsed, allocMB, refCnt.Load(), foreignCnt.Load(), otherCnt.Load())

		if refCnt.Load() != N || foreignCnt.Load() != 0 || otherCnt.Load() != 0 {
			t.Fatalf("verdict mismatch: refused=%d foreign=%d other=%d (want %d/0/0)",
				refCnt.Load(), foreignCnt.Load(), otherCnt.Load(), N)
		}
		maxWall := 2 * time.Second
		maxAllocMB := 1500.0
		if httpRecPauseRaceEnabled() {
			maxWall = 8 * time.Second
			maxAllocMB = 3000.0
		}
		if elapsed > maxWall {
			t.Errorf("200c open-test one-customer refusal took %v (want <= %v)", elapsed, maxWall)
		}
		if allocMB > maxAllocMB {
			t.Errorf("200c open-test one-customer refusal allocated %.1f MB (want <= %.1f MB)", allocMB, maxAllocMB)
		}

		// Counter-row: recorded customer UUID with a brand-new request_id MUST
		// still be served (never falsely refused by the outer-UUID guard).
		cRec, _, rbRec := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("ee000099", 999), recCustUUID))
		if cRec != http.StatusOK || !strings.Contains(rbRec, `"cust0-`) {
			t.Fatalf("recorded customer with new request_id must still be served: got code=%d rb=%q", cRec, rbRec)
		}
	})

	t.Run("open_test_special_overflow_step6_rejects_outer_cust_uuid", func(t *testing.T) {
		var outside []*models.Mock
		for p := 1; p <= 6; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 100; j++ {
				idx := (p-1)*100 + j + 1
				m := makeR5ProdMock(
					fmt.Sprintf("onecust-ovf-p%d-%03d", p, j),
					http.MethodPost, urlStr, "",
					mkBody(mkReqID("aa100001", idx), recCustUUID),
					fmt.Sprintf(`{"value":"cust0-%d"}`, idx),
					pauseStart.Add(time.Duration(j)*2*time.Millisecond), false,
				)
				// Mark >256 mocks so routeIdx.specialOverflow is true, forcing Step 6.
				if idx <= 270 {
					m.Spec.ReqBodyNoise = map[string][]string{"body.request_id": nil}
				}
				outside = append(outside, m)
			}
		}

		mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, nil, 4, true)
		h := httpparser.New(zap.NewNop())

		runtime.GC()
		var memBefore, memAfter runtime.MemStats
		runtime.ReadMemStats(&memBefore)

		const N = 30
		var wg sync.WaitGroup
		var refCnt, badCnt atomic.Int32
		start := make(chan struct{})
		t0 := time.Now()
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				c, _, _ := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("ee100001", cid+1), mkOtherCust("ff100001", cid+1)))
				if c == http.StatusBadGateway {
					refCnt.Add(1)
				} else {
					badCnt.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		elapsed := time.Since(t0)
		runtime.ReadMemStats(&memAfter)
		allocMB := float64(memAfter.TotalAlloc-memBefore.TotalAlloc) / (1024 * 1024)

		t.Logf("[onecust overflow Step-6 30c] wall=%v allocMB=%.1f refused=%d bad=%d",
			elapsed, allocMB, refCnt.Load(), badCnt.Load())
		if refCnt.Load() != N || badCnt.Load() != 0 {
			t.Fatalf("overflow Step-6 verdict mismatch: refused=%d bad=%d (want %d/0)", refCnt.Load(), badCnt.Load(), N)
		}
		maxAllocMB := 350.0
		if httpRecPauseRaceEnabled() {
			maxAllocMB = 700.0
		}
		if allocMB > maxAllocMB {
			t.Errorf("overflow Step-6 30c allocated %.1f MB (want <= %.1f MB)", allocMB, maxAllocMB)
		}
	})

	t.Run("open_test_unspent_own5_claimed_once_each_before_refusal", func(t *testing.T) {
		var outside []*models.Mock
		for p := 1; p <= 6; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 60; j++ {
				idx := (p-1)*60 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("onecust-ownfirst-out-p%d-%03d", p, j),
					http.MethodPost, urlStr, "",
					mkBody(mkReqID("aa200001", idx), recCustUUID),
					fmt.Sprintf(`{"value":"cust0-%d"}`, idx),
					pauseStart.Add(time.Duration(j)*2*time.Millisecond), false,
				))
			}
		}

		own := make([]*models.Mock, 0, 5)
		for j := 0; j < 5; j++ {
			own = append(own, makeR5ProdMock(
				fmt.Sprintf("onecust-ownfirst-own-%d", j),
				http.MethodPost, urlStr, "",
				mkBody(mkReqID("cc200001", j+1), mkOtherCust("dd200001", j+1)),
				fmt.Sprintf(`{"value":"own-%d"}`, j),
				base.Add(3*60*time.Second+25*time.Second+time.Duration(j)*5*time.Millisecond), true,
			))
		}

		mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, own, 4, true)
		h := httpparser.New(zap.NewNop())

		const N = 200
		var wg sync.WaitGroup
		var mu sync.Mutex
		seenOwn := make(map[string]int, 5)
		var refCnt, foreignCnt, otherCnt atomic.Int32
		start := make(chan struct{})
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(cid int) {
				defer wg.Done()
				<-start
				c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("ee200001", cid+1), mkOtherCust("ff200001", cid+1)))
				switch {
				case c == http.StatusBadGateway:
					refCnt.Add(1)
				case c == http.StatusOK && strings.HasPrefix(rb, `{"value":"own-`):
					mu.Lock()
					seenOwn[rb]++
					mu.Unlock()
				case c == http.StatusOK && strings.Contains(rb, `"cust0-`):
					foreignCnt.Add(1)
				default:
					otherCnt.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if len(seenOwn) != 5 || refCnt.Load() != N-5 || foreignCnt.Load() != 0 || otherCnt.Load() != 0 {
			t.Fatalf("unspent-own-5 burst mismatch: distinctOwn=%d (%v) refused=%d foreign=%d other=%d (want 5/%d/0/0)",
				len(seenOwn), seenOwn, refCnt.Load(), foreignCnt.Load(), otherCnt.Load(), N-5)
		}
		for ans, cnt := range seenOwn {
			if cnt != 1 {
				t.Fatalf("own answer %q served %d times (want 1)", ans, cnt)
			}
		}
	})
}
