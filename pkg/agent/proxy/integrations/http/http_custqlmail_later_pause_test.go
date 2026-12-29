package http_test

import (
	"fmt"
	"net/http"
	"regexp"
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

// TestHTTP_CustQLMail_LaterPauseFastRefusal verifies that on a >256-recording
// JSON-array route with per-place PII-masked email values in the request body
// and a clear UUID customer identity field, calls asking for recorded customers
// from later pauses (between tests and with a test open, sequential and 200c)
// are refused in O(1) directly from clearOuterUUIDIdx with zero slow-path
// fallbacks, while visible-pause customers still serve their exact own row.
func TestHTTP_CustQLMail_LaterPauseFastRefusal(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveSameDay := base.Add(2 * time.Hour)
	const (
		urlFind   = "http://127.0.0.1:8097/own/find"
		recDay    = "2026-12-29"
		numPauses = 5
		perPause  = 60 // 300 outside recordings (>256)
		burstN    = 200
	)

	mkUUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-4444-4444-8444-%012x", prefix, i)
	}
	mkBody := func(reqUUID, custUUID, email string) string {
		return fmt.Sprintf(
			`{"request_id":%q,"customer":%q,"email":%q,"filters":[{"field":"created_at","op":"gte","value":%q},{"field":"status","op":"eq","value":"open"}]}`,
			reqUUID, custUUID, email, recDay,
		)
	}
	pauseTS := func(p, j int) time.Time {
		return base.Add(time.Duration((p-1)*60+45)*time.Second + time.Duration(j)*2*time.Millisecond)
	}

	buildMaskedMocks := func() []*models.Mock {
		outside := make([]*models.Mock, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				cust := mkUUID("30000001", seq)
				reqU := mkUUID("60000001", seq)
				fakeEmail := fmt.Sprintf("fake-%06d@redacted.example", seq)
				m := makeR5ProdMock(
					fmt.Sprintf("mail-out-p%d-%03d", p, j), http.MethodPost,
					urlFind, "", mkBody(reqU, cust, fakeEmail), "own-"+cust,
					pauseTS(p, j), false,
				)
				m.Spec.Metadata["keployPII"] = "1"
				m.Spec.Metadata["keployPIIFields"] = "email: body.email"
				m.Spec.Metadata["keployPIINoise"] = "1"
				m.Noise = []string{"^" + regexp.QuoteMeta(fakeEmail) + "$"}
				outside = append(outside, m)
			}
		}
		return outside
	}

	for _, openTest := range []bool{false, true} {
		stateName := "between"
		if openTest {
			stateName = "open"
		}
		t.Run(stateName, func(t *testing.T) {
			outside := buildMaskedMocks()
			// Pause 2 is current (between tc-2 and tc-3, or tc-2 open); pauses 3..5 are later pauses.
			mm := buildR5MultiPauseEnv(t, base, liveSameDay, numPauses, outside, nil, 2, openTest)
			h := httpparser.New(zap.NewNop())

			httpparser.ResetHTTPArrayRouteIndexStatsForTest()
			slowBefore := httpparser.HTTPShapeBucketSlowPathCount()

			// 1. Visible pause (pause 1 when open, pause 2 when between) recorded customers must answer 200.
			visPause := 2
			if openTest {
				visPause = 1
			}
			for j := 0; j < 5; j++ {
				seq := (visPause-1)*perPause + j + 1
				cust := mkUUID("30000001", seq)
				liveEmail := cust + "@shop-mail.com"
				want := "own-" + cust
				code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000001", seq), cust, liveEmail))
				if code != http.StatusOK || strings.TrimSpace(rb) != want {
					t.Fatalf("[%s] visible pause customer #%d want 200 %q, got code=%d mk=%q rb=%q",
						stateName, j, want, code, mk, strings.TrimSpace(rb))
				}
			}

			// 2. Later-pause recorded customers (pauses 3..5): 200 concurrent calls must ALL refuse 502 with 0 slow-path fallbacks.
			var refCnt, leakCnt atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for cid := 0; cid < burstN; cid++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					<-start
					p := 3 + (id % 3) // pauses 3, 4, 5 (all later than targetGap=2)
					j := id % perPause
					seq := (p-1)*perPause + j + 1
					cust := mkUUID("30000001", seq)
					liveEmail := cust + "@shop-mail.com"
					code, _, _ := sendR5HTTP(t, h, mm, http.MethodPost, urlFind, "", mkBody(mkUUID("65000002", id+1), cust, liveEmail))
					if code == http.StatusBadGateway {
						refCnt.Add(1)
					} else {
						leakCnt.Add(1)
					}
				}(cid)
			}
			close(start)
			wg.Wait()

			arrB, _, _ := httpparser.HTTPArrayRouteIndexStatsForTest()
			slow := httpparser.HTTPShapeBucketSlowPathCount() - slowBefore
			t.Logf("[%s] later-pause 200c: ref=%d leak=%d arrBuilds=%d slowPath=%d",
				stateName, refCnt.Load(), leakCnt.Load(), arrB, slow)
			if refCnt.Load() != burstN || leakCnt.Load() != 0 {
				t.Fatalf("[%s] later-pause 200c want ref=%d leak=0, got ref=%d leak=%d",
					stateName, burstN, refCnt.Load(), leakCnt.Load())
			}
			if arrB != 1 || slow != 0 {
				t.Fatalf("[%s] later-pause degraded to slow path: arrBuilds=%d slowPath=%d (want 1/0)",
					stateName, arrB, slow)
			}
		})
	}
}
