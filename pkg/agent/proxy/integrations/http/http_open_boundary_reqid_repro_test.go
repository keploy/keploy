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
	"go.uber.org/zap/zaptest/observer"
)

func TestHTTP_OpenBoundary_ReqID_200c_Repro(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
	)

	mkReqID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-3333-4333-8333-%012x", prefix, i)
	}
	mkBody := func(reqID, day string) string {
		return fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"status","op":"eq","value":"open"},{"field":"region","op":"eq","value":"eu"}],"from":%q}`, reqID, day)
	}

	buildEnvForOpenRace := func(t *testing.T, urlStr string, numPauses, perPause, targetGap, ownN int, consume models.ConsumeMode) (*proxy.MockManager, []string, []*models.Mock) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		wins := make([]models.TestWindow, 0, numPauses)
		tcMocks := make([][]*models.Mock, numPauses)
		for p := 0; p < numPauses; p++ {
			start := base.Add(time.Duration(p*60+20) * time.Second)
			end := base.Add(time.Duration(p*60+40) * time.Second)
			wins = append(wins, models.TestWindow{
				TestCase: fmt.Sprintf("tc-%d", p+1),
				Start:    start,
				End:      end,
			})
			seed := makeR5ProdMock(
				fmt.Sprintf("tc%d-seed", p+1), "GET", fmt.Sprintf("http://127.0.0.1:8097/tc/%d", p+1),
				"", "", fmt.Sprintf(`{"tc":%d}`, p+1), start.Add(5*time.Second), true,
			)
			if err := disk.Add(seed); err != nil {
				t.Fatal(err)
			}
			tcMocks[p] = append(tcMocks[p], seed)
		}
		for i := 0; i < ownN; i++ {
			start := base.Add(time.Duration((targetGap-1)*60+20) * time.Second)
			om := makeR5ProdMock(
				fmt.Sprintf("own-open-%d", i), http.MethodPost, urlStr, "",
				mkBody(mkReqID("10000009", i+1), recDay),
				fmt.Sprintf("own-%d", i),
				start.Add(time.Duration(i+1)*time.Second), true,
			)
			om.Spec.HTTPResp.Header = map[string]string{
				"Content-Type":   "text/plain",
				"Content-Length": fmt.Sprintf("%d", len(fmt.Sprintf("own-%d", i))),
			}
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
			tcMocks[targetGap-1] = append(tcMocks[targetGap-1], om)
		}

		poolNames := make([]string, 0, numPauses*perPause)
		for p := 1; p <= numPauses; p++ {
			pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			for j := 0; j < perPause; j++ {
				seq := (p-1)*perPause + j + 1
				m := makeR5ProdMock(
					fmt.Sprintf("reqidl-p%d-%04d", p, j),
					http.MethodPost, urlStr, "",
					mkBody(mkReqID("10000001", seq), recDay),
					"bg-open",
					pauseStart.Add(time.Duration(j)*time.Millisecond), false,
				)
				m.TestModeInfo.Consume = consume
				m.Spec.HTTPResp.Header = map[string]string{
					"Content-Type":   "text/plain",
					"Content-Length": "7",
				}
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, m.Name)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(base.Add(20 * time.Second))
		mm.SeedRecordedWindows(wins)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Duration(numPauses*60+120)*time.Second))
		mm.ServeExactWorker(poolNames)

		for p := 1; p < targetGap; p++ {
			mm.ServeExactTest(fmt.Sprintf("tc-%d", p), tcMocks[p-1])
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(fmt.Sprintf("gap-%d", p), poolNames)
		}
		return mm, poolNames, tcMocks[targetGap-1]
	}

	type scenario struct {
		name     string
		urlStr   string
		ownN     int
		consume  models.ConsumeMode
		openMode string // "already_open", "race_open", "race_presend_release"
		rounds   int
		callers  int
	}
	scenarios := []scenario{
		{
			name:     "already_open_cold_5own_search_underscore",
			urlStr:   "http://127.0.0.1:8097/v1/orders/_search",
			ownN:     5,
			consume:  models.ConsumeCursorSaturate,
			openMode: "already_open",
			rounds:   10,
			callers:  200,
		},
		{
			name:     "already_open_cold_5own_search_plain",
			urlStr:   "http://127.0.0.1:8097/v1/orders/search",
			ownN:     5,
			consume:  models.ConsumeCursorSaturate,
			openMode: "already_open",
			rounds:   10,
			callers:  200,
		},
		{
			name:     "race_pool_to_open_5own_search_underscore",
			urlStr:   "http://127.0.0.1:8097/v1/orders/_search",
			ownN:     5,
			consume:  models.ConsumeCursorSaturate,
			openMode: "race_open",
			rounds:   10,
			callers:  200,
		},
		{
			name:     "race_presend_release_5own_search_underscore",
			urlStr:   "http://127.0.0.1:8097/v1/orders/_search",
			ownN:     5,
			consume:  models.ConsumeCursorSaturate,
			openMode: "race_presend_release",
			rounds:   10,
			callers:  200,
		},
		{
			name:     "race_presend_release_0own_search_underscore",
			urlStr:   "http://127.0.0.1:8097/v1/orders/_search",
			ownN:     0,
			consume:  models.ConsumeCursorSaturate,
			openMode: "race_presend_release",
			rounds:   25,
			callers:  200,
		},
		{
			name:     "already_open_cold_0own_consume_once_search_underscore",
			urlStr:   "http://127.0.0.1:8097/v1/orders/_search",
			ownN:     0,
			consume:  0,
			openMode: "already_open",
			rounds:   10,
			callers:  200,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			totalCalls := 0
			totalRefused := 0
			for r := 0; r < sc.rounds; r++ {
				mm, _, openOwn := buildEnvForOpenRace(t, sc.urlStr, 6, 100, 4, sc.ownN, sc.consume)
				core, logs := observer.New(zap.WarnLevel)
				h := httpparser.New(zap.New(core))

				switch sc.openMode {
				case "already_open":
					mm.ServeExactTest("tc-4", openOwn)
				case "race_presend_release":
					mm.ServeExactTestPreSend("tc-4", openOwn, nil, false, nil, nil)
				}

				var wg sync.WaitGroup
				var okCnt, badCnt atomic.Int32
				firstBad := make(chan string, 5)
				start := make(chan struct{})

				switch sc.openMode {
				case "race_open":
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						mm.ServeExactTest("tc-4", openOwn)
					}()
				case "race_presend_release":
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						mm.ReleaseExactTest("tc-4", time.Now())
					}()
				}

				for i := 0; i < sc.callers; i++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						<-start
						c, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, sc.urlStr, "", mkBody(mkReqID("30000001", r*1000+cid+1), liveDay))
						if c == http.StatusOK && (rb == "bg-open" || len(rb) >= 4 && rb[:4] == "own-") {
							okCnt.Add(1)
						} else {
							badCnt.Add(1)
							select {
							case firstBad <- fmt.Sprintf("r=%d cid=%d code=%d mk=%q rb=%q", r, cid, c, mk, rb):
							default:
							}
						}
					}(i)
				}
				close(start)
				wg.Wait()
				totalCalls += sc.callers
				totalRefused += int(badCnt.Load())
				if badCnt.Load() > 0 {
					close(firstBad)
					for fb := range firstBad {
						t.Errorf("[%s] REFUSED: %s", sc.name, fb)
					}
					for _, entry := range logs.All()[:min(5, logs.Len())] {
						t.Logf("  warn: %s %v", entry.Message, entry.ContextMap())
					}
					break
				}
			}
			t.Logf("[%s] totalCalls=%d totalRefused=%d", sc.name, totalCalls, totalRefused)
		})
	}
}
