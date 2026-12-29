package http_test

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_OpenTest_ReqID_ConcurrentMultiPause_5000Calls reproduces the exact
// 1-of-200 open-test refusal on POST list/search requests with a new outer
// request_id when multiple pauses hold matching recordings (preferCurPauseExact
// == true): Caller 1 wins wClaims.tryReserve and receives httpBucketNarrowed
// (RepeatableRead=false), while Callers 2..200 hit curSpent saturation and
// receive httpBucketNarrowedRepeatableRead, marking the same mock used before
// Caller 1 enters decideHTTPOutsidePauseForStrict -> OutsidePauseRefuse.
func TestHTTP_OpenTest_ReqID_ConcurrentMultiPause_5000Calls(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay     = "2026-12-28"
		liveDay    = "2026-12-29"
		targetItem = "10000000-52de-4bec-a304-a8c2ecaf000a"
	)

	mkReqID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-3333-4333-8333-%012x", prefix, i)
	}
	mkItemID := func(i int) string {
		return fmt.Sprintf("10000000-52de-4bec-a304-a8c2ecaf%04x", i)
	}
	mkBody := func(reqID, itemID, day string) string {
		return fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}],"from":%q}`, reqID, itemID, day)
	}

	cases := []struct {
		name    string
		urlStr  string
		kInCur  int
		consume models.ConsumeMode
		rounds  int
		callers int
	}{
		{
			name:    "post_search_k1_cur_pause_5000calls",
			urlStr:  "http://127.0.0.1:8097/v1/orders/_search",
			kInCur:  1,
			consume: models.ConsumeCursorSaturate,
			rounds:  25,
			callers: 200,
		},
		{
			name:    "post_search_k3_cur_pause_5000calls",
			urlStr:  "http://127.0.0.1:8097/v1/orders/_search",
			kInCur:  3,
			consume: models.ConsumeCursorSaturate,
			rounds:  25,
			callers: 200,
		},
		{
			name:    "post_plain_search_k1_cur_pause_5000calls",
			urlStr:  "http://127.0.0.1:8097/v1/orders/search",
			kInCur:  1,
			consume: models.ConsumeCursorSaturate,
			rounds:  25,
			callers: 200,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			totalCalls := 0
			totalRefused := 0
			for r := 0; r < tc.rounds; r++ {
				var outside []*models.Mock
				// 6 pauses: each pause has kInCur copies of targetItem plus
				// filler items so total > 256 (crosses ShapeBucket threshold).
				seq := 0
				for p := 1; p <= 6; p++ {
					pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
					for k := 0; k < tc.kInCur; k++ {
						seq++
						m := makeR5ProdMock(
							fmt.Sprintf("reqid-p%d-t%d", p, k),
							http.MethodPost, tc.urlStr, "",
							mkBody(mkReqID("10000001", seq), targetItem, recDay),
							fmt.Sprintf(`{"value":"p%d-k%d"}`, p, k),
							pauseStart.Add(time.Duration(k)*time.Millisecond), false,
						)
						m.TestModeInfo.Consume = tc.consume
						outside = append(outside, m)
					}
					for j := 0; j < 50; j++ {
						seq++
						m := makeR5ProdMock(
							fmt.Sprintf("reqid-p%d-f%03d", p, j),
							http.MethodPost, tc.urlStr, "",
							mkBody(mkReqID("10000002", seq), mkItemID(1000+p*100+j), recDay),
							fmt.Sprintf(`{"value":"fill-%d-%d"}`, p, j),
							pauseStart.Add(time.Duration(10+j)*time.Millisecond), false,
						)
						m.TestModeInfo.Consume = tc.consume
						outside = append(outside, m)
					}
				}

				mm := buildR5MultiPauseEnv(t, base, liveNow, 6, outside, nil, 4, true)
				h := httpparser.New(zap.NewNop())

				var wg sync.WaitGroup
				var okCnt, badCnt atomic.Int32
				firstBad := make(chan string, 4)
				start := make(chan struct{})
				for cid := 0; cid < tc.callers; cid++ {
					wg.Add(1)
					go func(id int) {
						defer wg.Done()
						<-start
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, tc.urlStr, "", mkBody(mkReqID("30000001", r*1000+id+1), targetItem, liveDay))
						validBody := false
						for k := 0; k < tc.kInCur; k++ {
							if rb == fmt.Sprintf(`{"value":"p3-k%d"}`, k) {
								validBody = true
								break
							}
						}
						if c == http.StatusOK && validBody {
							okCnt.Add(1)
						} else {
							badCnt.Add(1)
							select {
							case firstBad <- fmt.Sprintf("round=%d cid=%d code=%d mk=%q rb=%q", r, id, c, mk, rb):
							default:
							}
						}
					}(cid)
				}
				close(start)
				wg.Wait()

				totalCalls += tc.callers
				totalRefused += int(badCnt.Load())
				if badCnt.Load() > 0 {
					close(firstBad)
					for fb := range firstBad {
						t.Errorf("[%s] REFUSED (%d/%d in round %d): %s", tc.name, badCnt.Load(), tc.callers, r, fb)
					}
					break
				}
			}
			t.Logf("[%s] totalCalls=%d totalRefused=%d", tc.name, totalCalls, totalRefused)
		})
	}
}
