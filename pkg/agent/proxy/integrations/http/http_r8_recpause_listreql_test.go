package http_test

import (
	"fmt"
	"net/http"
	"runtime/debug"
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

func httpRecPauseRaceEnabled() bool {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "-race" && s.Value == "true" {
				return true
			}
		}
	}
	return false
}

// TestHTTP_R8_Open200cSpentOwnListReq_NoRepeat is the red-first 200-caller
// concurrent regression test for open-test spent-own list lookups:
//   - Test 4 is open with 5 own recordings on a dateless lookup POST route
//     ({"request_id":"<uuid>","filters":[{"field":"customer_id","value":"<uuid>"},{"field":"status","value":"open"}]})
//     alongside 300 outside recordings on real DiskMocks.
//   - Test 4's own first recording (own-0 / 1000004) has ALREADY been consumed
//     before the 200 concurrent callers arrive (so ConsumedInCallView holds own-0).
//   - 200 callers arrive AT ONCE with never-recorded customer_id UUIDs inside
//     the list and brand-new request_id UUIDs outside:
//   - own-0 (already used) MUST NEVER be served again (0 times),
//   - each remaining unused own recording (own-1..4) is served AT MOST ONCE
//     (4 distinct answers total, 0 duplicates),
//   - the other 196 callers MUST be refused 502 (0 outside steals),
//   - total wall time <= 3s.
func TestHTTP_R8_Open200cSpentOwnListReq_NoRepeat(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const urlStr = "http://127.0.0.1:8097/v1/orders/search"

	mkReqID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-1111-4111-8111-00000000%04x", prefix, i)
	}
	mkCustID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-2222-4222-8222-00000000%04x", prefix, i)
	}
	mkBody := func(reqID, custID string) string {
		return fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}]}`, reqID, custID)
	}

	var outside []*models.Mock
	for p := 1; p <= 6; p++ {
		pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
		for j := 0; j < 50; j++ {
			idx := (p-1)*50 + j + 1
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("listreq-out-p%d-%03d", p, j),
				http.MethodPost, urlStr, "",
				mkBody(mkReqID("aa000001", idx), mkCustID("bb000001", idx)),
				fmt.Sprintf(`{"value":"outside-%d"}`, idx),
				pauseStart.Add(time.Duration(j)*5*time.Millisecond), false,
			))
		}
	}

	own := make([]*models.Mock, 0, 5)
	for j := 0; j < 5; j++ {
		own = append(own, makeR5ProdMock(
			fmt.Sprintf("listreq-own-%d", j),
			http.MethodPost, urlStr, "",
			mkBody(mkReqID("cc000001", j+1), mkCustID("dd000001", j+1)),
			fmt.Sprintf(`{"value":"own-%d"}`, j),
			base.Add(3*60*time.Second+25*time.Second+time.Duration(j)*5*time.Millisecond), true,
		))
	}

	mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, own, 4, true)
	h := httpparser.New(zap.NewNop())

	// Step 1: Test 4's own call consumes own-0 (1000004) BEFORE the 200-caller burst.
	code0, mk0, rb0 := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("cc000001", 1), mkCustID("dd000001", 1)))
	if code0 != http.StatusOK || rb0 != `{"value":"own-0"}` {
		t.Fatalf("pre-consume own-0: want 200 own-0, got code=%d mk=%q rb=%q", code0, mk0, rb0)
	}

	// Step 2: 200 concurrent callers AT ONCE with never-recorded customer_id
	// inside the list and brand-new request_id outside.
	const N = 200
	var wg sync.WaitGroup
	var mu sync.Mutex
	seenOwn := make(map[string]int, 5)
	var refCnt, outsideCnt, spentOwn0Cnt, otherBadCnt atomic.Int32
	firstBad := make(chan string, 1)

	start := make(chan struct{})
	t0 := time.Now()
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(cid int) {
			defer wg.Done()
			<-start
			body := mkBody(mkReqID("ee000001", cid+1), mkCustID("ff000001", cid+1))
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", body)
			switch {
			case c == http.StatusBadGateway:
				refCnt.Add(1)
			case c == http.StatusOK && rb == `{"value":"own-0"}`:
				spentOwn0Cnt.Add(1)
				select {
				case firstBad <- fmt.Sprintf("cid=%d REPEATED SPENT own-0 mk=%q rb=%q", cid, mk, rb):
				default:
				}
			case c == http.StatusOK && strings.HasPrefix(rb, `{"value":"own-`):
				mu.Lock()
				seenOwn[rb]++
				mu.Unlock()
			case c == http.StatusOK && strings.HasPrefix(rb, `{"value":"outside-`):
				outsideCnt.Add(1)
				select {
				case firstBad <- fmt.Sprintf("cid=%d STOLE OUTSIDE mk=%q rb=%q", cid, mk, rb):
				default:
				}
			default:
				otherBadCnt.Add(1)
				select {
				case firstBad <- fmt.Sprintf("cid=%d unexpected code=%d mk=%q rb=%q", cid, c, mk, rb):
				default:
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	wall := time.Since(t0)

	totalOwn := 0
	dupOwn := 0
	for ans, cnt := range seenOwn {
		totalOwn += cnt
		if cnt > 1 {
			dupOwn += cnt - 1
			select {
			case firstBad <- fmt.Sprintf("DUPLICATE own answer %s served %dx", ans, cnt):
			default:
			}
		}
	}

	if spentOwn0Cnt.Load() > 0 || dupOwn > 0 || outsideCnt.Load() > 0 || otherBadCnt.Load() > 0 ||
		totalOwn != 4 || refCnt.Load() != N-4 {
		detail := ""
		select {
		case detail = <-firstBad:
		default:
		}
		t.Fatalf("200c spent-own listreq FAILED: want 4 distinct unused own + 196 refused (0 spent-own0, 0 dup, 0 outside); got own=%d (distinct=%d dup=%d) spent_own0=%d ref=%d outside=%d other=%d wall=%v detail=%s",
			totalOwn, len(seenOwn), dupOwn, spentOwn0Cnt.Load(), refCnt.Load(), outsideCnt.Load(), otherBadCnt.Load(), wall, detail)
	}
	maxWall := 3 * time.Second
	if httpRecPauseRaceEnabled() {
		maxWall = 20 * time.Second
	}
	if wall > maxWall {
		t.Fatalf("200c spent-own listreq too slow: wall=%v > %v", wall, maxWall)
	}
	t.Logf("200c spent-own listreq GREEN: distinct_own=%d ref=%d wall=%v", len(seenOwn), refCnt.Load(), wall)
}

// TestHTTP_R8_ReqIDL30k_RecPauseFast reproduces the 30,000-
// recording dated-list + new outer request_id lookup (10 pauses x
// 3,000 recordings on real DiskMocks, active at pause 3, 200 concurrent callers
// in both gap and open states) and verifies the recPause index eliminates the
// 200 x 9,000 earlier-pause hydration scan (<= 3s) while preserving POLLK=3
// present-pause saturation.
func TestHTTP_R8_ReqIDL30k_RecPauseFast(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
		urlStr  = "http://127.0.0.1:8097/v1/orders/_search"
	)
	mkReqID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-3333-4333-8333-%012x", prefix, i)
	}
	mkBody := func(reqID, day string) string {
		return fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"status","op":"eq","value":"open"},{"field":"region","op":"eq","value":"eu"}],"from":%q}`, reqID, day)
	}

	t.Run("30k_10pauses_200c_gap_and_open", func(t *testing.T) {
		const (
			numPauses  = 10
			perPause   = 3000
			targetGap  = 3
			numCallers = 200
		)
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				m := makeR5ProdMock(
					fmt.Sprintf("reqidl-p%d-%04d", p, j),
					http.MethodPost, urlStr, "",
					mkBody(mkReqID("10000001", seq), recDay),
					"own-open",
					pauseStart.Add(time.Duration(j)*time.Millisecond), false,
				)
				m.Spec.HTTPResp.Header = map[string]string{
					"Content-Type":   "text/plain",
					"Content-Length": "8",
				}
				outside = append(outside, m)
			}
		}

		for _, openTest := range []bool{false, true} {
			state := "gap"
			gapArg := targetGap
			if openTest {
				state = "open"
				gapArg = targetGap + 1
			}
			t.Run(state, func(t *testing.T) {
				mm := buildR5MultiPauseEnv(t, base, liveNow, numPauses, outside, nil, gapArg, openTest)
				h := httpparser.New(zap.NewNop())

				// Warm routeIdx once with 1 call (mirrors live replay where
				// changed@1x5 precedes changed@200x1).
				wc, wmk, wrb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("20000001", 1), liveDay))
				if wc != http.StatusOK || wrb != "own-open" {
					t.Fatalf("[%s warm] want 200 own-open, got code=%d mk=%q rb=%q", state, wc, wmk, wrb)
				}

				var wg sync.WaitGroup
				var okCnt, badCnt atomic.Int32
				firstBad := make(chan string, 1)
				start := make(chan struct{})
				t0 := time.Now()
				for i := 0; i < numCallers; i++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						<-start
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(mkReqID("30000001", cid+1), liveDay))
						if c == http.StatusOK && rb == "own-open" {
							okCnt.Add(1)
						} else {
							badCnt.Add(1)
							select {
							case firstBad <- fmt.Sprintf("cid=%d code=%d mk=%q rb=%q", cid, c, mk, rb):
							default:
							}
						}
					}(i)
				}
				close(start)
				wg.Wait()
				wall := time.Since(t0)

				if badCnt.Load() > 0 || okCnt.Load() != numCallers {
					detail := ""
					select {
					case detail = <-firstBad:
					default:
					}
					t.Fatalf("[%s 30k 200c] ok=%d bad=%d wall=%v first=%s", state, okCnt.Load(), badCnt.Load(), wall, detail)
				}
				t.Logf("[%s 30k 200c] ok=%d/200 wall=%v", state, okCnt.Load(), wall)
				maxWall := 3 * time.Second
				if httpRecPauseRaceEnabled() {
					maxWall = 30 * time.Second
				}
				if wall > maxWall {
					t.Fatalf("[%s 30k 200c] too slow: wall=%v > %v", state, wall, maxWall)
				}
			})
		}
	})

	t.Run("pollk3_present_pause_saturation_preserved", func(t *testing.T) {
		const pollURL = "http://127.0.0.1:8097/v1/orders/search"
		mkPollBody := func(day string) string {
			return fmt.Sprintf(`{"filters":[{"field":"status","op":"eq","value":"open"},{"field":"region","op":"eq","value":"eu"}],"from":%q}`, day)
		}
		var outside []*models.Mock
		for p := 1; p <= 6; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			count := 60
			if p == 3 {
				count = 3
			}
			for j := 0; j < count; j++ {
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("pollk3-p%d-%03d", p, j),
					http.MethodPost, pollURL, "",
					mkPollBody(recDay),
					fmt.Sprintf(`{"value":"p%d-%d"}`, p, j),
					pauseStart.Add(time.Duration(j)*5*time.Millisecond), false,
				))
			}
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, nil, 3, false)
		h := httpparser.New(zap.NewNop())

		want := []string{`{"value":"p3-0"}`, `{"value":"p3-1"}`, `{"value":"p3-2"}`, `{"value":"p3-2"}`, `{"value":"p3-2"}`}
		for i, w := range want {
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, pollURL, "", mkPollBody(liveDay))
			if c != http.StatusOK || rb != w {
				t.Fatalf("[pollk3 call %d] want 200 %s, got code=%d mk=%q rb=%q", i+1, w, c, mk, rb)
			}
		}
	})

	// Also verify moved date inside the JSON filter array with a brand-new outer
	// request_id UUID in gap state (collapsed array diff path).
	t.Run("date_inside_array_gap", func(t *testing.T) {
		const arrURL = "http://127.0.0.1:8097/v1/orders/filter"
		mkArrBody := func(reqID, day string) string {
			return fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"created_at","op":"gte","value":%q},{"field":"status","op":"eq","value":"open"}]}`, reqID, day)
		}
		var outside []*models.Mock
		for p := 1; p <= 6; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < 60; j++ {
				seq := (p-1)*60 + j + 1
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("arrdate-p%d-%03d", p, j),
					http.MethodPost, arrURL, "",
					mkArrBody(mkReqID("40000001", seq), recDay),
					fmt.Sprintf(`{"value":"p%d-%d"}`, p, j),
					pauseStart.Add(time.Duration(j)*5*time.Millisecond), false,
				))
			}
		}
		mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, nil, 3, false)
		h := httpparser.New(zap.NewNop())
		c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, arrURL, "", mkArrBody(mkReqID("50000001", 1), liveDay))
		if c != http.StatusOK || !strings.HasPrefix(rb, `{"value":"p3-`) {
			t.Fatalf("[date_inside_array_gap] want 200 p3-*, got code=%d mk=%q rb=%q", c, mk, rb)
		}
	})
}
