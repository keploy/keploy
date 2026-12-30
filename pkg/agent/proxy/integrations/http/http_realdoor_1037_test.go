package http_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func kitUWDKey(id int) string {
	h := []byte(fmt.Sprintf("%x", md5.Sum([]byte(strconv.Itoa(id)))))
	h[12], h[16] = '4', 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}

var realDoorConnSeq atomic.Int64

func sendRealDoorHTTP(t *testing.T, h integrations.Integrations, db integrations.MockMemDb, method, rawURL, body string) (int, string, string) {
	return sendRealDoorHTTPWithHeaders(t, h, db, method, rawURL, body, nil)
}

func sendRealDoorHTTPWithHeaders(t *testing.T, h integrations.Integrations, db integrations.MockMemDb, method, rawURL, body string, headers map[string]string) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(45 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cid := realDoorConnSeq.Add(1)
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, fmt.Sprintf("rd1037-c-%d", cid))
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, fmt.Sprintf("rd1037-d-%d", cid))

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, db, models.OutgoingOptions{})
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
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		_ = clientConn.Close()
		<-done
		return 0, "", err.Error()
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, resp.Header.Get("X-Mock-Name"), string(respBody)
}

// TestHTTP_RealDoor_KitUWD_BetweenTestsAndOpen reproduces kit-uwd's exact
// outside recording set (1 startup GET 1900001 + 1,998 GET 1500001 across 9
// pauses + 4,005 distinct GET 3000001+j + 6,003 distinct POST /own writes)
// through the real MockOutgoing/decodeHTTP door (default OutgoingOptions{}
// where DisableMockCorrelation=false -> mockCorrelation=true).
func TestHTTP_RealDoor_KitUWD_BetweenTestsAndOpen(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"

	uuid1900001 := kitUWDKey(1900001) // 679ca37c-dcf8-4c78-a3e0-fb675dad0b83
	uuid1500001 := kitUWDKey(1500001) // 9a452baa-9c13-4a87-a691-34291aeb2bf0

	makeGet := func(name string, u string, ts time.Time, perTest bool) *models.Mock {
		rawURL := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", u, recDay)
		m := makeHTTPWindowMock(name, http.MethodGet, rawURL, "own-"+u, ts)
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
		m.Spec.HTTPReq.URLParams = map[string]string{"before": recDay}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": strconv.Itoa(len("own-" + u)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = perTest
		if perTest {
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		} else {
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}
	makePost := func(name string, u string, ts time.Time) *models.Mock {
		m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own", "wrote-"+u, ts)
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1", "Content-Type": "application/json"}
		m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":"%s","made":"%s"}`, u, recDay)
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": strconv.Itoa(len("wrote-" + u)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}

	buildEnv := func(t *testing.T, openTest bool) (*countingHTTPWindowDB, integrations.Integrations) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var poolNames []string
		addPool := func(m *models.Mock) {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}

		// 1 startup read (1900001) BEFORE test 1
		addPool(makeGet("startup-1900001", uuid1900001, recAt.Add(5*time.Second), false))

		// 10 test windows (T1..T10)
		windows := make([]models.TestWindow, 10)
		var tc1, tc2 *models.Mock
		for ti := 0; ti < 10; ti++ {
			tStart := recAt.Add(time.Duration(20+ti*100) * time.Second)
			tEnd := tStart.Add(20 * time.Second)
			windows[ti] = models.TestWindow{TestCase: fmt.Sprintf("tc-%d", ti+1), Start: tStart, End: tEnd}
			own := makeGet(fmt.Sprintf("tc%d-own", ti+1), kitUWDKey(1000001+ti), tStart.Add(5*time.Second), true)
			if err := disk.Add(own); err != nil {
				t.Fatal(err)
			}
			switch ti {
			case 0:
				tc1 = own
			case 1:
				tc2 = own
			}
		}

		// 9 pauses between T1..T10: 222 same (1500001) + 445 other reads + 667 writes per pause
		// Total: 1,998 same + 4,005 other = 6,003 GET /own/{id} (coarseGiant), 6,003 POST /own (exactGiant)
		seq := 0
		for p := 0; p < 9; p++ {
			lo := windows[p].End.Add(1 * time.Second)
			for j := 0; j < 222; j++ {
				seq++
				addPool(makeGet(fmt.Sprintf("same-%05d", seq), uuid1500001, lo.Add(time.Duration(j)*time.Millisecond), false))
			}
			for j := 0; j < 445; j++ {
				seq++
				addPool(makeGet(fmt.Sprintf("other-%05d", seq), kitUWDKey(3000001+p*445+j), lo.Add(time.Duration(300+j)*time.Millisecond), false))
			}
			for j := 0; j < 667; j++ {
				seq++
				addPool(makePost(fmt.Sprintf("write-%05d", seq), kitUWDKey(2000001+2*(p*667+j)), lo.Add(time.Duration(800+j)*time.Millisecond)))
			}
		}

		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		// Use a small resident window budget (64 KiB) so same-00001..01998
		// start off-heap on disk just like the 12,000-recording real run.
		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(1200*time.Second))
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-0", poolNames)
		if openTest {
			mm.ServeExactTest("tc-2", []*models.Mock{tc2})
		}
		return &countingHTTPWindowDB{MockManager: mm}, httpparser.New(zap.NewNop())
	}

	for _, mode := range []bool{false, true} {
		modeName := "M0"
		if mode {
			modeName = "M1"
		}
		t.Run(modeName, func(t *testing.T) {
			provenswitch.Pin(mode)
			t.Cleanup(provenswitch.Unpin)

			t.Run("gap_a_read_new_uuid_and_today_date_refused", func(t *testing.T) {
				db, h := buildEnv(t, false)
				db.resetCounts()
				q0 := httpparser.HTTPShapeBucketQueryCount()
				newU := kitUWDKey(8900201)
				t0 := time.Now()
				code, _, body := sendRealDoorHTTP(t, h, db, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", newU, liveDay), "")
				qDelta := httpparser.HTTPShapeBucketQueryCount() - q0
				t.Logf("[%s] gap(a) code=%d body=%q elapsed=%s queries=%d streams=%d visited=%d", modeName, code, body, time.Since(t0), qDelta, db.streamCalls.Load(), db.mocksVisited.Load())
				if code == http.StatusOK {
					t.Errorf("gap(a) MUST refuse new UUID + today date, got 200 body=%q", body)
				}
				if qDelta == 0 {
					t.Errorf("gap(a) expected ShapeBucketIndex.Query > 0 through real MockOutgoing door, got 0")
				}
			})

			t.Run("gap_b_read_recorded_uuid_and_today_date_200c_never_1900001", func(t *testing.T) {
				db, h := buildEnv(t, false)
				db.resetCounts()
				q0 := httpparser.HTTPShapeBucketQueryCount()
				const callers = 200
				var (
					wg      sync.WaitGroup
					mu      sync.Mutex
					gotBody = map[string]int{}
				)
				t0 := time.Now()
				urlStr := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uuid1500001, liveDay)
				for i := 0; i < callers; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						code, _, body := sendRealDoorHTTP(t, h, db, http.MethodGet, urlStr, "")
						key := fmt.Sprintf("%d:%s", code, body)
						mu.Lock()
						gotBody[key]++
						mu.Unlock()
					}()
				}
				wg.Wait()
				qDelta := httpparser.HTTPShapeBucketQueryCount() - q0
				t.Logf("[%s] gap(b) 200c got=%v elapsed=%s queries=%d streams=%d visited=%d", modeName, gotBody, time.Since(t0), qDelta, db.streamCalls.Load(), db.mocksVisited.Load())
				wantKey := fmt.Sprintf("200:own-%s", uuid1500001)
				if gotBody[wantKey] != callers {
					t.Errorf("gap(b) want %d=%s, got %v", callers, wantKey, gotBody)
				}
				if qDelta < callers {
					t.Errorf("gap(b) expected ShapeBucketIndex.Query >= %d, got %d", callers, qDelta)
				}
			})

			t.Run("gap_c_write_new_uuid_and_today_date_refused_zero_walk", func(t *testing.T) {
				db, h := buildEnv(t, false)
				db.resetCounts()
				q0 := httpparser.HTTPShapeBucketQueryCount()
				newU := kitUWDKey(8900301)
				bodyIn := fmt.Sprintf(`{"id":"%s","made":"%s"}`, newU, liveDay)
				t0 := time.Now()
				code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", bodyIn)
				q1 := httpparser.HTTPShapeBucketQueryCount() - q0
				t.Logf("[%s] gap(c) write #1 code=%d body=%q elapsed=%s queries=%d streams=%d visited=%d", modeName, code, body, time.Since(t0), q1, db.streamCalls.Load(), db.mocksVisited.Load())
				if code == http.StatusOK {
					t.Errorf("gap(c) MUST refuse never-recorded write, got 200 body=%q", body)
				}
				if q1 == 0 {
					t.Errorf("gap(c) #1 expected ShapeBucketIndex.Query > 0, got 0")
				}
				// Second caller must hit the cached ShapeBucketIndex with 0 extra disk streams.
				db.resetCounts()
				q0 = httpparser.HTTPShapeBucketQueryCount()
				newU2 := kitUWDKey(8900302)
				bodyIn2 := fmt.Sprintf(`{"id":"%s","made":"%s"}`, newU2, liveDay)
				t1 := time.Now()
				code2, _, body2 := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", bodyIn2)
				q2 := httpparser.HTTPShapeBucketQueryCount() - q0
				t.Logf("[%s] gap(c) write #2 code=%d body=%q elapsed=%s queries=%d streams=%d visited=%d", modeName, code2, body2, time.Since(t1), q2, db.streamCalls.Load(), db.mocksVisited.Load())
				if code2 == http.StatusOK {
					t.Errorf("gap(c) #2 MUST refuse, got 200 body=%q", body2)
				}
				if q2 == 0 {
					t.Errorf("gap(c) #2 expected ShapeBucketIndex.Query > 0, got 0")
				}
				if db.mocksVisited.Load() != 0 {
					t.Errorf("gap(c) #2 walked %d off-heap mocks (index was bypassed!)", db.mocksVisited.Load())
				}
			})
			t.Run("open_c_write_new_uuid_and_today_date_refused_zero_walk", func(t *testing.T) {
				db, h := buildEnv(t, true)
				db.resetCounts()
				q0 := httpparser.HTTPShapeBucketQueryCount()
				newU := kitUWDKey(8900401)
				bodyIn := fmt.Sprintf(`{"id":"%s","made":"%s"}`, newU, liveDay)
				t0 := time.Now()
				code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", bodyIn)
				q1 := httpparser.HTTPShapeBucketQueryCount() - q0
				t.Logf("[%s] open(c) write #1 code=%d body=%q elapsed=%s queries=%d streams=%d visited=%d", modeName, code, body, time.Since(t0), q1, db.streamCalls.Load(), db.mocksVisited.Load())
				if code == http.StatusOK {
					t.Errorf("open(c) #1 MUST refuse never-recorded write, got 200 body=%q", body)
				}
				if q1 == 0 {
					t.Errorf("open(c) #1 expected ShapeBucketIndex.Query > 0, got 0")
				}
				db.resetCounts()
				q0 = httpparser.HTTPShapeBucketQueryCount()
				newU2 := kitUWDKey(8900402)
				bodyIn2 := fmt.Sprintf(`{"id":"%s","made":"%s"}`, newU2, liveDay)
				t1 := time.Now()
				code2, _, body2 := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", bodyIn2)
				q2 := httpparser.HTTPShapeBucketQueryCount() - q0
				t.Logf("[%s] open(c) write #2 code=%d body=%q elapsed=%s queries=%d streams=%d visited=%d", modeName, code2, body2, time.Since(t1), q2, db.streamCalls.Load(), db.mocksVisited.Load())
				if code2 == http.StatusOK {
					t.Errorf("open(c) #2 MUST refuse, got 200 body=%q", body2)
				}
				if q2 == 0 {
					t.Errorf("open(c) #2 expected ShapeBucketIndex.Query > 0, got 0")
				}
				if db.mocksVisited.Load() != 0 {
					t.Errorf("open(c) #2 walked %d off-heap mocks (index was bypassed!)", db.mocksVisited.Load())
				}
			})

			t.Run("gap_d_sameday_vs_nextday_new_number_read_side_by_side", func(t *testing.T) {
				// Same day (date equal, only new number): HTTP/1.1 answers
				// matching 3.13.23. Next day (date changed + new number):
				// HTTP/1.1 refuses, matching 3.13.23.
				buildNumEnv := func(recDate string, recTime time.Time) (*countingHTTPWindowDB, integrations.Integrations) {
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(16 << 20)
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					var pNames []string
					mkNumGet := func(name string, num int, ts time.Time, perTest bool) *models.Mock {
						u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?before=%s", num, recDate)
						m := makeHTTPWindowMock(name, http.MethodGet, u, fmt.Sprintf("own-%d", num), ts)
						m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
						m.Spec.HTTPReq.URLParams = map[string]string{"before": recDate}
						m.Spec.HTTPResp.Header = map[string]string{
							"Content-Type":   "text/plain",
							"Content-Length": strconv.Itoa(len(fmt.Sprintf("own-%d", num))),
						}
						m.TestModeInfo.IsFiltered = perTest
						m.TestModeInfo.LifetimeDerived = true
						if perTest {
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
							m.TestModeInfo.Lifetime = models.LifetimePerTest
						} else {
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.Consume = models.ConsumeReuse
						}
						return m
					}
					tc1 := mkNumGet("tc1-own", 1000001, recTime.Add(25*time.Second), true)
					if err := disk.Add(tc1); err != nil {
						t.Fatal(err)
					}
					for i := 0; i < 1; i++ {
						m := mkNumGet(fmt.Sprintf("num-%03d", i), 1500001, recTime.Add(50*time.Second+time.Duration(i)*time.Millisecond), false)
						if err := disk.Add(m); err != nil {
							t.Fatal(err)
						}
						pNames = append(pNames, m.Name)
					}
					if err := disk.Flush(); err != nil {
						t.Fatal(err)
					}
					disk.Finalize()
					pw, err := proxy.NewExactPoolWindow(disk, 32<<20, pNames, false, time.Time{}, zap.NewNop())
					if err != nil {
						t.Fatal(err)
					}
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(mode)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.ResetForReplaySession()
					mm.SeedStartupCutoff(recTime.Add(15 * time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: recTime.Add(20 * time.Second), End: recTime.Add(40 * time.Second)},
						{TestCase: "tc-2", Start: recTime.Add(200 * time.Second), End: recTime.Add(220 * time.Second)},
					})
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, recTime.Add(300*time.Second))
					mm.ServeExactTest("tc-1", []*models.Mock{tc1})
					mm.CloseActiveTestWindow()
					mm.ServeExactPool("gap-0", pNames)
					return &countingHTTPWindowDB{MockManager: mm}, httpparser.New(zap.NewNop())
				}

				// Same day: recorded 2026-12-28 (sole recorded ID), live
				// 2026-12-28 with new plain number 8900253 -> REFUSED (502).
				dbSame, hSame := buildNumEnv(liveDay, liveNow.Add(-5*time.Minute))
				codeSame, _, bodySame := sendRealDoorHTTP(t, hSame, dbSame, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/8900253?before=%s", liveDay), "")
				t.Logf("[%s] same-day new-number read: code=%d body=%q", modeName, codeSame, bodySame)
				if codeSame == http.StatusOK {
					t.Errorf("same-day new-number read in gap MUST refuse, got 200 body=%q", bodySame)
				}

				// Next day: recorded 2026-12-27, live 2026-12-28 with new number 8900253 -> REFUSED (502)
				dbNext, hNext := buildNumEnv(recDay, recAt)
				codeNext, _, bodyNext := sendRealDoorHTTP(t, hNext, dbNext, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/8900253?before=%s", liveDay), "")
				t.Logf("[%s] next-day new-number read: code=%d body=%q", modeName, codeNext, bodyNext)
				if codeNext == http.StatusOK {
					t.Errorf("next-day new-number read MUST refuse (3.13.23=refused), got 200 body=%q", bodyNext)
				}
			})

			t.Run("request_id_equal_answers_1c_and_200c_both_states", func(t *testing.T) {
				for _, openTest := range []bool{false, true} {
					stateName := "gap"
					if openTest {
						stateName = "open"
					}
					t.Run(stateName, func(t *testing.T) {
						disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = disk.Close() })
						disk.SetIndexBudget(16 << 20)
						disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
						var pNames []string
						tc1 := makeGet("tc1-own", kitUWDKey(1000001), recAt.Add(25*time.Second), true)
						tc2 := makeGet("tc2-own", kitUWDKey(1000002), recAt.Add(125*time.Second), true)
						for _, om := range []*models.Mock{tc1, tc2} {
							if err := disk.Add(om); err != nil {
								t.Fatal(err)
							}
						}
						for i := 0; i < 4200; i++ {
							rid := kitUWDKey(4000001 + i)
							m := makeHTTPWindowMock(
								fmt.Sprintf("settings-%05d", i),
								http.MethodGet,
								fmt.Sprintf("http://127.0.0.1:8097/own/settings?request_id=%s", rid),
								`{"theme":"light","region":"global"}`,
								recAt.Add(50*time.Second+time.Duration(i)*time.Microsecond),
							)
							m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
							m.Spec.HTTPReq.URLParams = map[string]string{"request_id": rid}
							m.Spec.HTTPResp.Header = map[string]string{
								"Content-Type":   "application/json",
								"Content-Length": strconv.Itoa(len(`{"theme":"light","region":"global"}`)),
							}
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.IsFiltered = false
							m.TestModeInfo.Consume = models.ConsumeReuse
							if err := disk.Add(m); err != nil {
								t.Fatal(err)
							}
							pNames = append(pNames, m.Name)
						}
						if err := disk.Flush(); err != nil {
							t.Fatal(err)
						}
						disk.Finalize()
						pw, err := proxy.NewExactPoolWindow(disk, 32<<20, pNames, false, time.Time{}, zap.NewNop())
						if err != nil {
							t.Fatal(err)
						}
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
							{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
						})
						mm.SetExactPoolWindow(pw)
						mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
						mm.SetRecordedOfKind(disk.RangeKind)
						mm.SetRecordingSource(disk.RangeKeys)
						mm.SetRecordedAll(disk.RangeAll)
						mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
						mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
						mm.ServeExactWorker(pNames)
						mm.ServeExactTest("tc-1", []*models.Mock{tc1})
						mm.CloseActiveTestWindow()
						mm.ServeExactPool("gap-0", pNames)
						if openTest {
							mm.ServeExactTest("tc-2", []*models.Mock{tc2})
						}
						h := httpparser.New(zap.NewNop())

						// 1 caller first (builds index once)
						q0 := httpparser.HTTPShapeBucketQueryCount()
						c1, _, b1 := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/settings?request_id=%s", kitUWDKey(9100001)), "")
						if c1 != http.StatusOK || b1 != `{"theme":"light","region":"global"}` {
							t.Fatalf("[%s/%s] 1c request_id want 200 settings, got %d %q", modeName, stateName, c1, b1)
						}
						// 200 concurrent callers with distinct new request_id UUIDs
						const callers = 200
						var (
							wg   sync.WaitGroup
							mu   sync.Mutex
							okN  int
							badN int
						)
						t0 := time.Now()
						for i := 0; i < callers; i++ {
							wg.Add(1)
							go func(idx int) {
								defer wg.Done()
								code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/settings?request_id=%s", kitUWDKey(9200001+idx)), "")
								mu.Lock()
								if code == http.StatusOK && body == `{"theme":"light","region":"global"}` {
									okN++
								} else {
									badN++
								}
								mu.Unlock()
							}(i)
						}
						wg.Wait()
						qDelta := httpparser.HTTPShapeBucketQueryCount() - q0
						t.Logf("[%s/%s] request_id 200c ok=%d bad=%d elapsed=%s queries=%d", modeName, stateName, okN, badN, time.Since(t0), qDelta)
						if okN != callers {
							t.Errorf("[%s/%s] request_id 200c want 200/200 ok, got ok=%d bad=%d", modeName, stateName, okN, badN)
						}
						if qDelta < callers {
							t.Errorf("[%s/%s] request_id expected queries >= %d, got %d", modeName, stateName, callers, qDelta)
						}
					})
				}
			})

			t.Run("uuid_date_third_value_amount_mail_weekday_writes_refused", func(t *testing.T) {
				for _, openTest := range []bool{false, true} {
					stateName := "gap"
					if openTest {
						stateName = "open"
					}
					t.Run(stateName, func(t *testing.T) {
						disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = disk.Close() })
						disk.SetIndexBudget(16 << 20)
						disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
						var pNames []string
						tc1 := makeGet("tc1-own", kitUWDKey(1000001), recAt.Add(25*time.Second), true)
						tc2 := makeGet("tc2-own", kitUWDKey(1000002), recAt.Add(125*time.Second), true)
						for _, om := range []*models.Mock{tc1, tc2} {
							if err := disk.Add(om); err != nil {
								t.Fatal(err)
							}
						}
						for i := 0; i < 120; i++ {
							u := kitUWDKey(5000001 + i)
							respBody := fmt.Sprintf(`{"seq":%d}`, 7100001+i)
							m := makeHTTPWindowMock(
								fmt.Sprintf("rich-%03d", i),
								http.MethodPost,
								"http://127.0.0.1:8097/rich",
								respBody,
								recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond),
							)
							m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1", "Content-Type": "application/json"}
							m.Spec.HTTPReq.Body = fmt.Sprintf(`{"id":"%s","made":"%s","amount":%d,"mail":"user%d@example.com","day_of_week":5}`, u, recDay, 100+i, i)
							m.Spec.HTTPResp.Header = map[string]string{
								"Content-Type":   "application/json",
								"Content-Length": strconv.Itoa(len(respBody)),
							}
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.IsFiltered = false
							m.TestModeInfo.Consume = models.ConsumeReuse
							if err := disk.Add(m); err != nil {
								t.Fatal(err)
							}
							pNames = append(pNames, m.Name)
						}
						if err := disk.Flush(); err != nil {
							t.Fatal(err)
						}
						disk.Finalize()
						pw, err := proxy.NewExactPoolWindow(disk, 32<<20, pNames, false, time.Time{}, zap.NewNop())
						if err != nil {
							t.Fatal(err)
						}
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
							{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
						})
						mm.SetExactPoolWindow(pw)
						mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
						mm.SetRecordedOfKind(disk.RangeKind)
						mm.SetRecordingSource(disk.RangeKeys)
						mm.SetRecordedAll(disk.RangeAll)
						mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
						mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
						mm.ServeExactWorker(pNames)
						mm.ServeExactTest("tc-1", []*models.Mock{tc1})
						mm.CloseActiveTestWindow()
						mm.ServeExactPool("gap-0", pNames)
						if openTest {
							mm.ServeExactTest("tc-2", []*models.Mock{tc2})
						}
						h := httpparser.New(zap.NewNop())

						cases := []struct {
							name string
							body string
						}{
							{"new_amount", fmt.Sprintf(`{"id":"%s","made":"%s","amount":99999,"mail":"user0@example.com","day_of_week":5}`, kitUWDKey(9300001), liveDay)},
							{"new_mail", fmt.Sprintf(`{"id":"%s","made":"%s","amount":100,"mail":"stranger@example.com","day_of_week":5}`, kitUWDKey(9300002), liveDay)},
							{"new_weekday", fmt.Sprintf(`{"id":"%s","made":"%s","amount":100,"mail":"user0@example.com","day_of_week":6}`, kitUWDKey(9300003), liveDay)},
						}
						for _, tc := range cases {
							code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/rich", tc.body)
							t.Logf("[%s/%s] %s code=%d resp=%q", modeName, stateName, tc.name, code, resp)
							if code == http.StatusOK {
								t.Errorf("[%s/%s] %s MUST refuse write with 3rd changed value, got 200 %q", modeName, stateName, tc.name, resp)
							}
						}
					})
				}
			})

			t.Run("non_minted_ids_bare_receipt_writes_refused_sameday_and_nextday", func(t *testing.T) {
				for _, openTest := range []bool{false, true} {
					stateName := "gap"
					if openTest {
						stateName = "open"
					}
					t.Run(stateName, func(t *testing.T) {
						disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = disk.Close() })
						disk.SetIndexBudget(16 << 20)
						disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
						var pNames []string
						tc1 := makeGet("tc1-own", kitUWDKey(1000001), recAt.Add(25*time.Second), true)
						tc2 := makeGet("tc2-own", kitUWDKey(1000002), recAt.Add(125*time.Second), true)
						for _, om := range []*models.Mock{tc1, tc2} {
							if err := disk.Add(om); err != nil {
								t.Fatal(err)
							}
						}
						recBodies := []string{
							fmt.Sprintf(`{"id":"order-1500001","made":"%s"}`, recDay),
							fmt.Sprintf(`{"id":"deadbeef1234","made":"%s"}`, recDay),
							fmt.Sprintf(`{"id":"10.0.1.5","made":"%s"}`, recDay),
							fmt.Sprintf(`{"id":"sess:%s","made":"%s"}`, kitUWDKey(6000001), recDay),
							fmt.Sprintf(`{"id":"202612270001","made":"%s"}`, recDay),
						}
						for i, rb := range recBodies {
							respB := `{"ok":true}`
							m := makeHTTPWindowMock(
								fmt.Sprintf("bare-%02d", i),
								http.MethodPost,
								"http://127.0.0.1:8097/bare",
								respB,
								recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond),
							)
							m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1", "Content-Type": "application/json"}
							m.Spec.HTTPReq.Body = rb
							m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(respB))}
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.IsFiltered = false
							m.TestModeInfo.Consume = models.ConsumeReuse
							if err := disk.Add(m); err != nil {
								t.Fatal(err)
							}
							pNames = append(pNames, m.Name)
						}
						if err := disk.Flush(); err != nil {
							t.Fatal(err)
						}
						disk.Finalize()
						pw, err := proxy.NewExactPoolWindow(disk, 32<<20, pNames, false, time.Time{}, zap.NewNop())
						if err != nil {
							t.Fatal(err)
						}
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(mode)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
							{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
						})
						mm.SetExactPoolWindow(pw)
						mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
						mm.SetRecordedOfKind(disk.RangeKind)
						mm.SetRecordingSource(disk.RangeKeys)
						mm.SetRecordedAll(disk.RangeAll)
						mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
						mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
						mm.ServeExactWorker(pNames)
						mm.ServeExactTest("tc-1", []*models.Mock{tc1})
						mm.CloseActiveTestWindow()
						mm.ServeExactPool("gap-0", pNames)
						if openTest {
							mm.ServeExactTest("tc-2", []*models.Mock{tc2})
						}
						h := httpparser.New(zap.NewNop())

						liveCases := []struct {
							name string
							body string
						}{
							{"order_sameday", fmt.Sprintf(`{"id":"order-8900100","made":"%s"}`, recDay)},
							{"order_nextday", fmt.Sprintf(`{"id":"order-8900100","made":"%s"}`, liveDay)},
							{"hex12_sameday", fmt.Sprintf(`{"id":"cafebabe9999","made":"%s"}`, recDay)},
							{"hex12_nextday", fmt.Sprintf(`{"id":"cafebabe9999","made":"%s"}`, liveDay)},
							{"privip_sameday", fmt.Sprintf(`{"id":"10.0.9.99","made":"%s"}`, recDay)},
							{"sess_nextday", fmt.Sprintf(`{"id":"sess:%s","made":"%s"}`, kitUWDKey(6000999), liveDay)},
							{"batch_sameday", fmt.Sprintf(`{"id":"202612280001","made":"%s"}`, recDay)},
						}
						for _, lc := range liveCases {
							code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/bare", lc.body)
							t.Logf("[%s/%s] bare %s code=%d resp=%q", modeName, stateName, lc.name, code, resp)
							if code == http.StatusOK {
								t.Errorf("[%s/%s] bare %s MUST refuse non-minted ID write, got 200 %q", modeName, stateName, lc.name, resp)
							}
						}
					})
				}
			})
		})
	}
}

// TestHTTP_RealDoor_SelfCell_200Callers_12kRecs_PlainAndHex12 runs the early
// 200-caller, 12,000-recording, same-day, between-tests self-cell for BOTH
// plain numbers AND 12-hex digits (reads and writes), logging Query calls,
// slow-path calls, refusal counts, and wall time.
func TestHTTP_RealDoor_SelfCell_200Callers_12kRecs_PlainAndHex12(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 12k-recording 200-caller self-cell in -short")
	}
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sameDay := "2026-12-27"
	const totalRecs = 12000
	const callers = 200

	type cellSpec struct {
		name      string
		isWrite   bool
		openTest  bool
		queryMode bool
		expectQ   bool
		expectAns bool
		recID     func(i int) string
		liveID    func(c int) string
	}
	cells := []cellSpec{
		{
			name:      "gap_plain_number_read",
			isWrite:   false,
			expectQ:   true,
			expectAns: false, // never-recorded plain-number gap reads are refused 0/200
			recID:     func(i int) string { return strconv.Itoa(1500001 + i) },
			liveID:    func(c int) string { return strconv.Itoa(8900100 + c) },
		},
		{
			name:    "gap_plain_number_write",
			isWrite: true,
			expectQ: true,
			recID:   func(i int) string { return strconv.Itoa(1500001 + i) },
			liveID:  func(c int) string { return strconv.Itoa(8900100 + c) },
		},
		{
			name:    "gap_hex12_path_read",
			isWrite: false,
			expectQ: false, // 12-hex path segments do not collapse into coarse giant key; O(1) exact miss
			recID:   func(i int) string { return fmt.Sprintf("deadbe%06x", 1+i) },
			liveID:  func(c int) string { return fmt.Sprintf("cafeba%06x", 1+c) },
		},
		{
			name:      "gap_hex12_query_read",
			isWrite:   false,
			queryMode: true,
			expectQ:   true,
			recID:     func(i int) string { return fmt.Sprintf("deadbe%06x", 1+i) },
			liveID:    func(c int) string { return fmt.Sprintf("cafeba%06x", 1+c) },
		},
		{
			name:    "gap_hex12_write",
			isWrite: true,
			expectQ: true,
			recID:   func(i int) string { return fmt.Sprintf("deadbe%06x", 1+i) },
			liveID:  func(c int) string { return fmt.Sprintf("cafeba%06x", 1+c) },
		},
		{
			name:     "open_plain_number_path_read",
			isWrite:  false,
			openTest: true,
			expectQ:  false, // exact-path miss with open test refuses in O(1) before coarse walk
			recID:    func(i int) string { return strconv.Itoa(1500001 + i) },
			liveID:   func(c int) string { return strconv.Itoa(8900100 + c) },
		},
		{
			name:      "open_plain_number_query_read",
			isWrite:   false,
			openTest:  true,
			queryMode: true,
			expectQ:   true,
			recID:     func(i int) string { return strconv.Itoa(1500001 + i) },
			liveID:    func(c int) string { return strconv.Itoa(8900100 + c) },
		},
		{
			name:     "open_plain_number_write",
			isWrite:  true,
			openTest: true,
			expectQ:  true,
			recID:    func(i int) string { return strconv.Itoa(1500001 + i) },
			liveID:   func(c int) string { return strconv.Itoa(8900100 + c) },
		},
	}

	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	for _, cs := range cells {
		t.Run(cs.name, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc/1", "own-tc1", recAt.Add(25*time.Second))
			tc1.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
			tc1.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": "7"}
			tc1.TestModeInfo.IsFiltered = true
			tc1.TestModeInfo.LifetimeDerived = true
			tc1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			tc1.TestModeInfo.Lifetime = models.LifetimePerTest
			if err := disk.Add(tc1); err != nil {
				t.Fatal(err)
			}
			tc2 := makeHTTPWindowMock("tc2-own", http.MethodGet, "http://127.0.0.1:8097/tc/2", "own-tc2", recAt.Add(205*time.Second))
			tc2.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
			tc2.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": "7"}
			tc2.TestModeInfo.IsFiltered = true
			tc2.TestModeInfo.LifetimeDerived = true
			tc2.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			tc2.TestModeInfo.Lifetime = models.LifetimePerTest
			if err := disk.Add(tc2); err != nil {
				t.Fatal(err)
			}

			pNames := make([]string, 0, totalRecs)
			for i := 0; i < totalRecs; i++ {
				id := cs.recID(i)
				var m *models.Mock
				ts := recAt.Add(50*time.Second + time.Duration(i)*time.Microsecond)
				if cs.isWrite {
					rb := fmt.Sprintf(`{"id":%q,"made":%q}`, id, sameDay)
					respB := `{"ok":true}`
					m = makeHTTPWindowMock(fmt.Sprintf("w-%05d", i), http.MethodPost, "http://127.0.0.1:8097/bare", respB, ts)
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1", "Content-Type": "application/json"}
					m.Spec.HTTPReq.Body = rb
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(respB))}
				} else if cs.queryMode {
					u := fmt.Sprintf("http://127.0.0.1:8097/own?id=%s&before=%s", id, sameDay)
					respB := "own-" + id
					m = makeHTTPWindowMock(fmt.Sprintf("rq-%05d", i), http.MethodGet, u, respB, ts)
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
					m.Spec.HTTPReq.URLParams = map[string]string{"id": id, "before": sameDay}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(respB))}
				} else {
					u := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", id, sameDay)
					respB := "own-" + id
					m = makeHTTPWindowMock(fmt.Sprintf("r-%05d", i), http.MethodGet, u, respB, ts)
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
					m.Spec.HTTPReq.URLParams = map[string]string{"before": sameDay}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(respB))}
				}
				m.TestModeInfo.IsFiltered = false
				m.TestModeInfo.LifetimeDerived = true
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.Consume = models.ConsumeReuse
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				pNames = append(pNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 64<<20, pNames, false, time.Time{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(false)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Hour), true })
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
				{TestCase: "tc-2", Start: recAt.Add(200 * time.Second), End: recAt.Add(220 * time.Second)},
			})
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
			mm.ServeExactWorker(pNames)
			mm.ServeExactTest("tc-1", []*models.Mock{tc1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("gap-0", pNames)
			if cs.openTest {
				mm.ServeExactTest("tc-2", []*models.Mock{tc2})
			}

			db := &countingHTTPWindowDB{MockManager: mm}
			h := httpparser.New(zap.NewNop())

			// Unknown HTTP verb check (must never repeat recording 1).
			if cs.name == "gap_plain_number_read" {
				codeUnk, _, bodyUnk := sendRealDoorHTTP(t, h, db, "PURGE", "http://127.0.0.1:8097/own/1500001?before="+sameDay, "")
				if codeUnk == http.StatusOK {
					t.Errorf("unknown HTTP verb PURGE MUST refuse, got 200 %q", bodyUnk)
				}
			}

			httpparser.ResetHTTPShapeBucketCounters()
			db.resetCounts()
			var okCount, refCount atomic.Int64
			var wg sync.WaitGroup
			t0 := time.Now()
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					id := cs.liveID(idx)
					var code int
					if cs.isWrite {
						bodyIn := fmt.Sprintf(`{"id":%q,"made":%q}`, id, sameDay)
						code, _, _ = sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/bare", bodyIn)
					} else if cs.queryMode {
						u := fmt.Sprintf("http://127.0.0.1:8097/own?id=%s&before=%s", id, sameDay)
						code, _, _ = sendRealDoorHTTP(t, h, db, http.MethodGet, u, "")
					} else {
						u := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", id, sameDay)
						code, _, _ = sendRealDoorHTTP(t, h, db, http.MethodGet, u, "")
					}
					if code == http.StatusOK {
						okCount.Add(1)
					} else {
						refCount.Add(1)
					}
				}(c)
			}
			wg.Wait()
			elapsed := time.Since(t0)
			qCalls := httpparser.HTTPShapeBucketQueryCount()
			slowCalls := httpparser.HTTPShapeBucketSlowPathCount()
			t.Logf("SELFCELL %s: 200c/12k recs wall=%s refused=%d answered=%d query_calls=%d slow_path_calls=%d disk_streams=%d mocks_visited=%d",
				cs.name, elapsed, refCount.Load(), okCount.Load(), qCalls, slowCalls, db.streamCalls.Load(), db.mocksVisited.Load())
			if cs.expectAns {
				if okCount.Load() != callers {
					t.Errorf("%s: want %d/200 answered (matching 3.13.23), got %d/200", cs.name, callers, okCount.Load())
				}
			} else if okCount.Load() != 0 {
				t.Errorf("%s: want 0/200 answered, got %d/200", cs.name, okCount.Load())
			}
			if cs.expectQ && qCalls < callers {
				t.Errorf("%s: want query_calls >= %d, got %d", cs.name, callers, qCalls)
			}
			if slowCalls != 0 {
				t.Errorf("%s: want slow_path_calls == 0, got %d", cs.name, slowCalls)
			}
		})
	}
}

// TestHTTP_RealDoor_1150_EqualRecordedGET_200Concurrent_FiveRounds proves
// Equal GET concurrent callers making the exact same
// recorded GET at once, across 5 rounds, in BOTH states (gap and open test),
// on BOTH same day and next day, and in BOTH M0 (KEPLOY_PROVEN unset) and M1,
// must answer 200/200 on every single round without ever refusing or exhausting
// repeatable read recordings.
func TestHTTP_RealDoor_1150_EqualRecordedGET_200Concurrent_FiveRounds(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	uuid1500001 := kitUWDKey(1500001)
	uuid1900001 := kitUWDKey(1900001)

	makeGet := func(name, u string, ts time.Time, perTest bool) *models.Mock {
		rawURL := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", u, recDay)
		m := makeHTTPWindowMock(name, http.MethodGet, rawURL, "own-"+u, ts)
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
		m.Spec.HTTPReq.URLParams = map[string]string{"before": recDay}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": strconv.Itoa(len("own-" + u)),
		}
		// Match real keploy record HTTP GET mocks: LifetimePerTest (unfiltered
		// when recorded outside every test, filtered when inside a test).
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = perTest
		return m
	}

	buildEnv := func(t *testing.T, liveNow time.Time, openTest bool, m0RealUnset bool) (*countingHTTPWindowDB, integrations.Integrations) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var poolNames []string
		var ramOutside []*models.Mock
		addPool := func(m *models.Mock) {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
			if len(ramOutside) < 256 {
				ramOutside = append(ramOutside, m)
			}
		}

		addPool(makeGet("startup-1900001", uuid1900001, recAt.Add(5*time.Second), false))

		windows := make([]models.TestWindow, 10)
		var tc1, tc2 *models.Mock
		for ti := 0; ti < 10; ti++ {
			tStart := recAt.Add(time.Duration(20+ti*100) * time.Second)
			tEnd := tStart.Add(20 * time.Second)
			windows[ti] = models.TestWindow{TestCase: fmt.Sprintf("tc-%d", ti+1), Start: tStart, End: tEnd}
			own := makeGet(fmt.Sprintf("tc%d-own", ti+1), kitUWDKey(1000001+ti), tStart.Add(5*time.Second), true)
			if err := disk.Add(own); err != nil {
				t.Fatal(err)
			}
			switch ti {
			case 0:
				tc1 = own
			case 1:
				tc2 = own
			}
		}

		// 9 pauses: 222 copies of same (1500001) + 445 distinct others per pause
		// = 6,003 GET /own/{id} (coarseGiant) so equal GET hits GiantBucket.
		seq := 0
		for p := 0; p < 9; p++ {
			lo := windows[p].End.Add(1 * time.Second)
			for j := 0; j < 222; j++ {
				seq++
				addPool(makeGet(fmt.Sprintf("same-%05d", seq), uuid1500001, lo.Add(time.Duration(j)*time.Millisecond), false))
			}
			for j := 0; j < 445; j++ {
				seq++
				addPool(makeGet(fmt.Sprintf("other-%05d", seq), kitUWDKey(3000001+p*445+j), lo.Add(time.Duration(300+j)*time.Millisecond), false))
			}
		}

		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		// Use a small resident window budget (64 KiB) so same-00001..01998
		// start off-heap on disk just like the 12,000-recording real run.
		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(1200*time.Second))
		if !m0RealUnset {
			mm.SetExactMatching(true)
			mm.ServeExactWorker(poolNames)
			mm.ServeExactTest("tc-1", []*models.Mock{tc1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("gap-0", poolNames)
			if openTest {
				mm.ServeExactTest("tc-2", []*models.Mock{tc2})
			}
		} else {
			mm.SetExactMatching(false)
			mm.SetMocksWithWindow([]*models.Mock{tc1}, ramOutside, windows[0].Start, windows[0].End)
			mm.CloseActiveTestWindow()
			mm.SetMocksWithWindow(nil, ramOutside, models.BaseTime, recAt.Add(1200*time.Second))
			if openTest {
				mm.SetMocksWithWindow([]*models.Mock{tc2}, ramOutside, windows[1].Start, windows[1].End)
			}
		}
		return &countingHTTPWindowDB{MockManager: mm}, httpparser.New(zap.NewNop())
	}

	type dayCase struct {
		name    string
		liveNow time.Time
	}
	days := []dayCase{
		{name: "same_day", liveNow: recAt.Add(2 * time.Hour)},
		{name: "next_day", liveNow: recAt.Add(24 * time.Hour)},
	}
	states := []struct {
		name     string
		openTest bool
	}{
		{name: "gap", openTest: false},
		{name: "open", openTest: true},
	}
	modes := []struct {
		name        string
		proven      bool
		m0RealUnset bool
	}{
		{name: "M0_exactpool", proven: false, m0RealUnset: false},
		{name: "M0_real_unset", proven: false, m0RealUnset: true},
		{name: "M1", proven: true, m0RealUnset: false},
	}

	urlStr := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uuid1500001, recDay)
	wantBody := "own-" + uuid1500001

	for _, md := range modes {
		t.Run(md.name, func(t *testing.T) {
			provenswitch.Pin(md.proven)
			t.Cleanup(provenswitch.Unpin)
			for _, dy := range days {
				for _, st := range states {
					cellName := dy.name + "_" + st.name
					t.Run(cellName, func(t *testing.T) {
						db, h := buildEnv(t, dy.liveNow, st.openTest, md.m0RealUnset)
						for round := 1; round <= 5; round++ {
							db.resetCounts()
							q0 := httpparser.HTTPShapeBucketQueryCount()
							const callers = 200
							var (
								wg   sync.WaitGroup
								mu   sync.Mutex
								hits = map[string]int{}
							)
							t0 := time.Now()
							for c := 0; c < callers; c++ {
								wg.Add(1)
								go func() {
									defer wg.Done()
									code, _, body := sendRealDoorHTTP(t, h, db, http.MethodGet, urlStr, "")
									k := fmt.Sprintf("%d:%s", code, body)
									mu.Lock()
									hits[k]++
									mu.Unlock()
								}()
							}
							wg.Wait()
							qDelta := httpparser.HTTPShapeBucketQueryCount() - q0
							wantKey := "200:" + wantBody
							gotRight := hits[wantKey]
							t.Logf("[%s/%s] round %d/5: right=%d/200 hits=%v wall=%s queries=%d streams=%d",
								md.name, cellName, round, gotRight, hits, time.Since(t0), qDelta, db.streamCalls.Load())
							if gotRight != callers {
								t.Fatalf("[%s/%s] round %d/5: want %d/200 %s, got %v",
									md.name, cellName, round, callers, wantKey, hits)
							}
							if !md.m0RealUnset && qDelta < callers {
								t.Fatalf("[%s/%s] round %d/5: want ShapeBucketIndex queries >= %d, got %d",
									md.name, cellName, round, callers, qDelta)
							}
						}
					})
				}
			}
		})
	}
}

// TestHTTP_RealDoor_AppStart_BootUUIDRead_DefaultFlags proves app-start boot UUID read parity,
// 11:47 #2, and SELF-REVIEW 208: at app start (BeforeFirstTest == true), an
// app reading with a fresh boot-minted UUID under default flags (UUIDSafeInView
// == false) stays answered in BOTH M0 (KEPLOY_PROVEN unset) and M1.
func TestHTTP_RealDoor_AppStart_BootUUIDRead_DefaultFlags(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(24 * time.Hour)
	recDay := "2026-12-27"

	for _, proven := range []bool{false, true} {
		modeName := "M0"
		if proven {
			modeName = "M1"
		}
		t.Run(modeName, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			mocks := make([]*models.Mock, 0, 128)
			poolNames := make([]string, 0, 128)
			for i := 0; i < 128; i++ {
				u := kitUWDKey(4100000 + i)
				rawURL := fmt.Sprintf("http://127.0.0.1:8097/boot/%s?before=%s", u, recDay)
				m := makeHTTPWindowMock(fmt.Sprintf("boot-%04d", i), http.MethodGet, rawURL, "boot-ok", recAt.Add(time.Duration(i+1)*time.Millisecond))
				m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
				m.Spec.HTTPReq.URLParams = map[string]string{"before": recDay}
				m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": "7"}
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				m.TestModeInfo.IsFiltered = false
				m.TestModeInfo.Consume = models.ConsumeReuse
				mocks = append(mocks, m)
				poolNames = append(poolNames, m.Name)
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(proven)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(15*time.Second))
			if proven {
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
			}

			h := httpparser.New(zap.NewNop())
			freshBootUUID := kitUWDKey(9999001)
			urlStr := fmt.Sprintf("http://127.0.0.1:8097/boot/%s?before=%s", freshBootUUID, recDay)
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, urlStr, "")
			t.Logf("[%s] app_start boot-UUID read: code=%d body=%q", modeName, code, body)
			if code != http.StatusOK || body != "boot-ok" {
				t.Fatalf("[%s] app_start boot-UUID read must stay answered under default flags, got code=%d body=%q", modeName, code, body)
			}
		})
	}
}

// TestHTTP_RealDoor_WeekdayRead_FastRefusal_BothStates verifies that reads
// differing only in day_of_week / weekday refuse 200/200 via ShapeBucketIndex
// ProbeSlotValuePresence in O(log N) in BOTH gap and open states (curing the
// 7.7s | 24.6s slow walk reported on http-wired-9cd9effb).
func TestHTTP_RealDoor_WeekdayRead_FastRefusal_BothStates(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sameDay := "2026-12-27"

	for _, openTest := range []bool{false, true} {
		stateName := "gap"
		if openTest {
			stateName = "open"
		}
		t.Run(stateName, func(t *testing.T) {
			provenswitch.Pin(false)
			t.Cleanup(provenswitch.Unpin)

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			var poolNames []string
			windows := make([]models.TestWindow, 10)
			var tc1, tc2 *models.Mock
			for ti := 0; ti < 10; ti++ {
				tStart := recAt.Add(time.Duration(20+ti*100) * time.Second)
				tEnd := tStart.Add(20 * time.Second)
				windows[ti] = models.TestWindow{TestCase: fmt.Sprintf("tc-%d", ti+1), Start: tStart, End: tEnd}
				own := makeHTTPWindowMock(fmt.Sprintf("tc%d-own", ti+1), http.MethodGet,
					fmt.Sprintf("http://127.0.0.1:8097/other/%d", ti+1), "own", tStart.Add(5*time.Second))
				own.TestModeInfo.IsFiltered = true
				own.TestModeInfo.Lifetime = models.LifetimePerTest
				own.TestModeInfo.LifetimeDerived = true
				if err := disk.Add(own); err != nil {
					t.Fatal(err)
				}
				switch ti {
				case 0:
					tc1 = own
				case 1:
					tc2 = own
				}
			}
			for i := 0; i < 6003; i++ {
				p := i % 9
				ts := windows[p].End.Add(time.Duration(1000+i) * time.Millisecond)
				rawURL := fmt.Sprintf("http://127.0.0.1:8097/schedule?day_of_week=5&before=%s", sameDay)
				m := makeHTTPWindowMock(fmt.Sprintf("wd-%05d", i+1), http.MethodGet, rawURL, fmt.Sprintf("sched-%d", i+1), ts)
				m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
				m.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": "5", "before": sameDay}
				m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(fmt.Sprintf("sched-%d", i+1)))}
				m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.LifetimeDerived = true
				m.TestModeInfo.IsFiltered = false
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()
			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, poolNames, false, time.Time{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(2 * time.Hour), true })
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
			mm.SeedRecordedWindows(windows)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(1200*time.Second))
			mm.ServeExactWorker(poolNames)
			mm.ServeExactTest("tc-1", []*models.Mock{tc1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("gap-0", poolNames)
			if openTest {
				mm.ServeExactTest("tc-2", []*models.Mock{tc2})
			}

			db := &countingHTTPWindowDB{MockManager: mm}
			h := httpparser.New(zap.NewNop())
			httpparser.ResetHTTPShapeBucketCounters()
			const callers = 200
			var (
				wg       sync.WaitGroup
				refCount atomic.Int64
				okCount  atomic.Int64
			)
			t0 := time.Now()
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodGet,
						fmt.Sprintf("http://127.0.0.1:8097/schedule?day_of_week=6&before=%s", sameDay), "")
					if code == http.StatusOK {
						okCount.Add(1)
					} else {
						refCount.Add(1)
					}
				}()
			}
			wg.Wait()
			elapsed := time.Since(t0)
			t.Logf("WEEKDAY READ %s: wall=%s refused=%d answered=%d queries=%d slow=%d",
				stateName, elapsed, refCount.Load(), okCount.Load(), httpparser.HTTPShapeBucketQueryCount(), httpparser.HTTPShapeBucketSlowPathCount())
			if okCount.Load() != 0 || refCount.Load() != callers {
				t.Fatalf("weekday read %s want 200 refused, got ok=%d ref=%d", stateName, okCount.Load(), refCount.Load())
			}
			if httpparser.HTTPShapeBucketSlowPathCount() != 0 {
				t.Fatalf("weekday read %s want slow_path_calls=0, got %d", stateName, httpparser.HTTPShapeBucketSlowPathCount())
			}
		})
	}
}

// TestHTTP_RealDoor_1204_JSONRPC_RootID_And_UnsafeIDPos proves JSON-RPC root id safety:
// (1) JSON-RPC root body.id beside "jsonrpc" is classified ShapeBucketSlotUnsafe
// so a write carrying a new JSON-RPC correlation id between tests is NOT refused;
// (2) when an entity ID position is unsafe/mixed in ShapeBucketIndex, the fast
// read path never hands a single uncompared foreign recording to match.go.
func TestHTTP_RealDoor_1204_JSONRPC_RootID_And_UnsafeIDPos(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(2 * time.Hour)

	t.Run("jsonrpc_root_id_not_refused_in_gap", func(t *testing.T) {
		provenswitch.Pin(false)
		t.Cleanup(provenswitch.Unpin)

		mocks := make([]*models.Mock, 0, 80)
		poolNames := make([]string, 0, 80)
		for i := 0; i < 80; i++ {
			ts := recAt.Add(50*time.Second + time.Duration(i)*time.Millisecond)
			reqBody := fmt.Sprintf(`{"jsonrpc":"2.0","method":"ledger.ping","params":{"region":"us"},"id":%d}`, 100+i)
			respBody := `{"jsonrpc":"2.0","result":{"ok":true},"id":100}`
			m := makeHTTPWindowMock(fmt.Sprintf("rpc-%03d", i), http.MethodPost, "http://127.0.0.1:8097/rpc", respBody, ts)
			m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json"}
			m.Spec.HTTPReq.Body = reqBody
			m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(respBody))}
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Consume = models.ConsumeReuse
			mocks = append(mocks, m)
			poolNames = append(poolNames, m.Name)
		}
		tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
		})
		allRecs := append([]*models.Mock{tc1}, mocks...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRecs {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		h := httpparser.New(zap.NewNop())
		// New JSON-RPC correlation id=999999 must NOT be refused by ShapeBucketIndex.
		liveBody := `{"jsonrpc":"2.0","method":"ledger.ping","params":{"region":"us"},"id":999999}`
		httpparser.ResetHTTPShapeBucketCounters()
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/rpc", liveBody)
		t.Logf("jsonrpc new id gap write: code=%d body=%q queries=%d", code, body, httpparser.HTTPShapeBucketQueryCount())
		if code != http.StatusOK {
			t.Fatalf("JSON-RPC root id write between tests must NOT be refused, got code=%d body=%q", code, body)
		}
	})

	t.Run("unsafe_id_pos_never_hands_uncompared_foreign_recording", func(t *testing.T) {
		provenswitch.Pin(false)
		t.Cleanup(provenswitch.Unpin)

		// Mixed column: 150 copies of foreign id "alpha-foreign" + 150 copies of
		// target id "beta-target" + 1 "N/A" mixed token so the ID position is
		// unsafe/mixed in ShapeBucketIndex. Live call asks for "beta-target"
		// and MUST receive "ans-beta-target", never uncompared "alpha-foreign".
		mocks := make([]*models.Mock, 0, 305)
		poolNames := make([]string, 0, 305)
		addRec := func(name, idVal, ans string, offset int) {
			ts := recAt.Add(50*time.Second + time.Duration(offset)*time.Millisecond)
			u := fmt.Sprintf("http://127.0.0.1:8097/mixed?key=%s&before=2026-12-27", idVal)
			m := makeHTTPWindowMock(name, http.MethodGet, u, ans, ts)
			m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
			m.Spec.HTTPReq.URLParams = map[string]string{"key": idVal, "before": "2026-12-27"}
			m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(ans))}
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.IsFiltered = false
			mocks = append(mocks, m)
			poolNames = append(poolNames, m.Name)
		}
		for i := 0; i < 150; i++ {
			addRec(fmt.Sprintf("foreign-%03d", i), "alpha-foreign", "ans-alpha-foreign", i)
		}
		addRec("mixed-na", "N/A", "ans-na", 150)
		for i := 0; i < 150; i++ {
			addRec(fmt.Sprintf("target-%03d", i), "beta-target", "ans-beta-target", 151+i)
		}
		tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
		})
		allRecs := append([]*models.Mock{tc1}, mocks...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRecs {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		h := httpparser.New(zap.NewNop())
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/mixed?key=beta-target&before=2026-12-27", "")
		t.Logf("unsafe id pos lookup: code=%d body=%q", code, body)
		if code != http.StatusOK || body != "ans-beta-target" {
			t.Fatalf("unsafe ID pos must serve own ans-beta-target (never uncompared foreign), got code=%d body=%q", code, body)
		}
	})
}

// TestHTTP_RealDoor_1203_DataEchoWrite_NonMintedIDs_Refused_BothStates proves
// Writes with a new 12-hex, order-N, or plain number whose
// recorded answer carries data echoing the ID are refused 200/200 in BOTH gap
// and open states.
func TestHTTP_RealDoor_1203_DataEchoWrite_NonMintedIDs_Refused_BothStates(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sameDay := "2026-12-27"
	kinds := []struct {
		name   string
		recID  func(i int) string
		liveID func(c int) string
	}{
		{
			name:   "hex12_data_echo",
			recID:  func(i int) string { return fmt.Sprintf("%012x", 0xabc100000+i) },
			liveID: func(c int) string { return fmt.Sprintf("%012x", 0xdef900000+c) },
		},
		{
			name:   "order_n_data_echo",
			recID:  func(i int) string { return fmt.Sprintf("order-%d", 2000001+i) },
			liveID: func(c int) string { return fmt.Sprintf("order-%d", 8900001+c) },
		},
		{
			name:   "plain_num_data_echo",
			recID:  func(i int) string { return strconv.Itoa(2000001 + i) },
			liveID: func(c int) string { return strconv.Itoa(8900001 + c) },
		},
	}

	for _, kd := range kinds {
		for _, openTest := range []bool{false, true} {
			stName := "gap"
			if openTest {
				stName = "open"
			}
			t.Run(kd.name+"_"+stName, func(t *testing.T) {
				provenswitch.Pin(false)
				t.Cleanup(provenswitch.Unpin)

				mocks := make([]*models.Mock, 0, 96)
				poolNames := make([]string, 0, 96)
				for i := 0; i < 96; i++ {
					id := kd.recID(i)
					ts := recAt.Add(50*time.Second + time.Duration(i)*time.Millisecond)
					reqBody := fmt.Sprintf(`{"id":%q,"made":%q}`, id, sameDay)
					respBody := fmt.Sprintf(`{"wrote":%q}`, id)
					m := makeHTTPWindowMock(fmt.Sprintf("de-%03d", i), http.MethodPost, "http://127.0.0.1:8097/echo-write", respBody, ts)
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json"}
					m.Spec.HTTPReq.Body = reqBody
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(respBody))}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					mocks = append(mocks, m)
					poolNames = append(poolNames, m.Name)
				}
				tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				tc2 := makeHTTPWindowMock("tc2-own", http.MethodGet, "http://127.0.0.1:8097/tc2", "ok", recAt.Add(125*time.Second))
				tc2.TestModeInfo.IsFiltered = true
				tc2.TestModeInfo.Lifetime = models.LifetimePerTest
				tc2.TestModeInfo.LifetimeDerived = true

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(2 * time.Hour), true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
					{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
				})
				allRecs := append([]*models.Mock{tc1, tc2}, mocks...)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range allRecs {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
				mm.ServeExactTest("tc-1", []*models.Mock{tc1})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				if openTest {
					mm.ServeExactTest("tc-2", []*models.Mock{tc2})
				}

				h := httpparser.New(zap.NewNop())
				const callers = 200
				var (
					wg      sync.WaitGroup
					okCount atomic.Int64
				)
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						bodyIn := fmt.Sprintf(`{"id":%q,"made":%q}`, kd.liveID(idx), sameDay)
						code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/echo-write", bodyIn)
						if code == http.StatusOK {
							okCount.Add(1)
						}
					}(c)
				}
				wg.Wait()
				if okCount.Load() != 0 {
					t.Fatalf("%s/%s: data-echo write must refuse 200/200, got %d answered", kd.name, stName, okCount.Load())
				}
			})
		}
	}
}

// TestHTTP_RealDoor_1214_AppStartIndexBuild_ThenPause2Value_Answered proves
// When the first ShapeBucketIndex build runs at app start
// (before test-1), Stream reads the WHOLE staged set (RangeAllRecordedSetByKeys),
// never the app-start filtered view, so a value recorded ONLY in pause 2 is
// indexed and answered with pause 2's own row when asked in pause 2 (never
// falsely refused as NeverRecorded).
func TestHTTP_RealDoor_1214_AppStartIndexBuild_ThenPause2Value_Answered(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	startupID := "order-10001"
	pause2OnlyID := "order-90002"

	makeOrderGet := func(name, orderID string, ts time.Time, perTest bool) *models.Mock {
		rawURL := fmt.Sprintf("http://127.0.0.1:8097/orders?id=%s&day=%s", orderID, recDay)
		m := makeHTTPWindowMock(name, http.MethodGet, rawURL, "row-"+orderID, ts)
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"}
		m.Spec.HTTPReq.URLParams = map[string]string{"id": orderID, "day": recDay}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": strconv.Itoa(len("row-" + orderID)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = perTest
		return m
	}

	for _, proven := range []bool{false, true} {
		mode := "M0"
		if proven {
			mode = "M1"
		}
		t.Run(mode, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			var poolNames []string
			var startupNames []string
			// 4,200 app-start mocks (coarseGiant > 4096) so the first index
			// build triggers at app start before test-1 on the off-heap disk path.
			for i := 0; i < 4200; i++ {
				id := startupID
				if i > 0 {
					id = fmt.Sprintf("order-%05d", 10001+i)
				}
				m := makeOrderGet(fmt.Sprintf("boot-%04d", i), id, recAt.Add(time.Duration(i+1)*time.Microsecond), false)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, m.Name)
				startupNames = append(startupNames, m.Name)
			}

			w1 := models.TestWindow{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)}
			w2 := models.TestWindow{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)}
			tc1 := makeOrderGet("tc1-own", "order-70001", w1.Start.Add(5*time.Second), true)
			tc2 := makeOrderGet("tc2-own", "order-70002", w2.Start.Add(5*time.Second), true)
			for _, om := range []*models.Mock{tc1, tc2} {
				if err := disk.Add(om); err != nil {
					t.Fatal(err)
				}
			}

			// Pause-2-ONLY value recorded AFTER tc-2.
			p2 := makeOrderGet("pause2-only", pause2OnlyID, w2.End.Add(5*time.Second), false)
			if err := disk.Add(p2); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, p2.Name)

			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, poolNames, false, time.Time{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(2 * time.Hour), true })
			mm.ResetForReplaySession()
			mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{w1, w2})
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(300*time.Second))
			mm.SetExactMatching(true)
			mm.ServeExactWorker(poolNames)
			// App-start view holds only startup mocks (pause-2 mock hidden in view).
			mm.ServeExactPool("startup", startupNames)

			h := httpparser.New(zap.NewNop())
			q0 := httpparser.HTTPShapeBucketQueryCount()
			// Step 1: first index call at app start (builds ShapeBucketIndex).
			bootCode, _, bootBody := sendRealDoorHTTP(t, h, mm, http.MethodGet,
				fmt.Sprintf("http://127.0.0.1:8097/orders?id=%s&day=%s", startupID, recDay), "")
			if bootCode != http.StatusOK || bootBody != "row-"+startupID {
				t.Fatalf("%s app-start call = (%d, %q), want (200, %q)", mode, bootCode, bootBody, "row-"+startupID)
			}

			// Step 2: run tc-1, pause-1, tc-2, then enter pause-2.
			mm.ServeExactTest("tc-1", []*models.Mock{tc1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("pause-1", poolNames)
			mm.ServeExactTest("tc-2", []*models.Mock{tc2})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("pause-2", poolNames)

			// Step 3: ask in pause 2 for the value recorded ONLY in pause 2.
			p2Code, _, p2Body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
				fmt.Sprintf("http://127.0.0.1:8097/orders?id=%s&day=%s", pause2OnlyID, recDay), "")
			if p2Code != http.StatusOK || p2Body != "row-"+pause2OnlyID {
				t.Fatalf("%s pause-2-only call after app-start index build = (%d, %q), want (200, %q)", mode, p2Code, p2Body, "row-"+pause2OnlyID)
			}
			if gotQ := httpparser.HTTPShapeBucketQueryCount() - q0; gotQ < 2 {
				t.Fatalf("%s expected ShapeBucketIndex queries >= 2 (app-start + pause-2), got %d", mode, gotQ)
			}
		})
	}
}

// TestHTTP_RealDoor_1234_LockRenewalOpen_PlainNumStep5_AndWeekdayWrite proves
// Open-test ShedLock renewal, plain-number gap reads, and weekday writes in both M0 (KEPLOY_PROVEN unset) and M1
// (KEPLOY_PROVEN=1):
//  1. Open-test ShedLock renewal with ONLY locked_by pod name new and clock
//     values AS RECORDED is answered for both <256 (60) and >256 (600) recs.
//  2. Same-day plain-number read between tests (>256 recs) answers at once
//     with the first recording by order (app-start).
//  3. Bare-receipt write with a new day_of_week is refused (12:25 (a)).
func TestHTTP_RealDoor_1234_LockRenewalOpen_PlainNumStep5_AndWeekdayWrite(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	liveNow := time.Date(2026, 12, 28, 10, 5, 0, 0, time.UTC)

	makePost := func(name, body, resp string, ts time.Time) *models.Mock {
		m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own", resp, ts)
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":           "127.0.0.1:8097",
			"Content-Type":   "application/json",
			"Content-Length": strconv.Itoa(len(body)),
		}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": strconv.Itoa(len(resp)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = false
		return m
	}

	makeGet := func(name string, id int, ts time.Time) *models.Mock {
		u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?made=%s", id, recDay)
		resp := fmt.Sprintf("own-%d", id)
		m := makeHTTPWindowMock(name, http.MethodGet, u, resp, ts)
		m.Spec.HTTPReq.URLParams = map[string]string{"made": recDay}
		m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": strconv.Itoa(len(resp)),
		}
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = false
		return m
	}

	setupMM := func(t *testing.T, mocks []*models.Mock, appNow time.Time, openTest bool) (*proxy.MockManager, []string) {
		t.Helper()
		tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		poolNames := make([]string, 0, len(mocks))
		for _, m := range mocks {
			poolNames = append(poolNames, m.Name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return appNow, true })
		mm.ResetForReplaySession()
		mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
		})
		allRecs := append([]*models.Mock{tc1}, mocks...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRecs {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		if !openTest {
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
		} else {
			mm.ServeExactWorker(poolNames)
		}
		return mm, poolNames
	}

	for _, proven := range []bool{false, true} {
		mode := "M0"
		if proven {
			mode = "M1"
		}
		t.Run(mode, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			// 1. Open-test ShedLock renewal with ONLY pod name
			//    new and clock values AS RECORDED (<256 and >256 recs).
			for _, nRecs := range []int{60, 600} {
				t.Run(fmt.Sprintf("shedlock_open_sameclock_%d", nRecs), func(t *testing.T) {
					mocks := make([]*models.Mock, 0, nRecs)
					for i := 0; i < nRecs; i++ {
						body := fmt.Sprintf(`{"name":"job1","lock_until":"2026-12-27 10:06:00.000","locked_at":"2026-12-27 10:05:00.000","locked_by":"worker-rec%04d-abcde"}`, i)
						mocks = append(mocks, makePost(fmt.Sprintf("hb-%04d", i), body, `{"ok":true}`, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
					}
					mm, _ := setupMM(t, mocks, recAt.Add(25*time.Second), true)
					h := httpparser.New(zap.NewNop())
					liveBody := `{"name":"job1","lock_until":"2026-12-27 10:06:00.000","locked_at":"2026-12-27 10:05:00.000","locked_by":"worker-newpod99-f0123"}`
					code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
					if code != http.StatusOK || body != `{"ok":true}` {
						t.Fatalf("%s shedlock (%d recs) open-test pod-only renewal = (%d, %q), want (200, ok)", mode, nRecs, code, body)
					}
				})
			}

			// 2. Never-recorded plain-number read between tests stays refused
			//    identically in both small (<=256) and big (>256) cohorts
			//    (v3.13.23 M0 answered wrong customer recording own-1900001 for /own/9900001; M1 refused).
			for _, nRecs := range []int{40, 320} {
				t.Run(fmt.Sprintf("plain_num_gap_sameday_refused_%d", nRecs), func(t *testing.T) {
					mocks := make([]*models.Mock, 0, nRecs)
					mocks = append(mocks, makeGet("boot-1900001", 1900001, recAt.Add(5*time.Second)))
					for i := 0; i < nRecs-1; i++ {
						mocks = append(mocks, makeGet(fmt.Sprintf("gap-%04d", i), 1500001+i, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
					}
					mm, _ := setupMM(t, mocks, recAt.Add(55*time.Second), false)
					h := httpparser.New(zap.NewNop())
					code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/9900001?made=%s", recDay), "")
					if code == http.StatusOK {
						t.Fatalf("%s plain-num sameday gap read (%d recs) must be refused, got (%d, %q)", mode, nRecs, code, body)
					}
				})
			}

			// 3. Bare-receipt write with new weekday is refused.
			t.Run("weekday_write_refused", func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 300)
				for i := 0; i < 300; i++ {
					body := fmt.Sprintf(`{"id":"11111111-2222-4333-8444-%012d","day_of_week":5,"made":"%s"}`, i+1, recDay)
					mocks = append(mocks, makePost(fmt.Sprintf("dow-%04d", i), body, `{"ok":true}`, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
				}
				mm, _ := setupMM(t, mocks, liveNow, false)
				h := httpparser.New(zap.NewNop())
				liveBody := fmt.Sprintf(`{"id":"99999999-2222-4333-8444-000000000001","day_of_week":6,"made":"%s"}`, liveDay)
				code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
				if code == http.StatusOK {
					t.Fatalf("%s weekday write must be refused, got code=%d body=%q", mode, code, body)
				}
			})

			// 4. Read with recorded id + moved date + fitting
			//    weekday returns own row in both gap and open states.
			for _, openState := range []bool{false, true} {
				stName := "gap"
				if openState {
					stName = "open"
				}
				t.Run("weekday_read_fits_date_"+stName, func(t *testing.T) {
					mocks := make([]*models.Mock, 0, 300)
					for i := 0; i < 300; i++ {
						id := 1500001
						if i > 20 {
							id = 3000001 + i
						}
						u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?day_of_week=7&before=%s", id, recDay)
						resp := fmt.Sprintf("own-%d", id)
						m := makeHTTPWindowMock(fmt.Sprintf("dowfit-%04d", i), http.MethodGet, u, resp, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond))
						m.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": "7", "before": recDay}
						m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
						m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(resp))}
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						m.TestModeInfo.IsFiltered = false
						mocks = append(mocks, m)
					}
					mm, _ := setupMM(t, mocks, liveNow, openState)
					h := httpparser.New(zap.NewNop())
					code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=1&before=%s", liveDay), "")
					if code != http.StatusOK || body != "own-1500001" {
						t.Fatalf("%s weekday_read_fits_date_%s = (%d, %q), want (200, own-1500001)", mode, stName, code, body)
					}
				})
			}

			// 5. Non-fitting weekday reads (same recorded date, mismatched
			//    weekday even when opts.Now matches) MUST be refused.
			t.Run("weekday_read_without_moved_date_refused", func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 20)
				for i := 0; i < 20; i++ {
					u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?day_of_week=7&before=%s", 1500001+i, recDay)
					resp := fmt.Sprintf("own-%d", 1500001+i)
					m := makeHTTPWindowMock(fmt.Sprintf("dow-nodate-%02d", i), http.MethodGet, u, resp, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": "7", "before": recDay}
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(resp))}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					mocks = append(mocks, m)
				}
				mm, _ := setupMM(t, mocks, liveNow, false)
				h := httpparser.New(zap.NewNop())
				code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=1&before=%s", recDay), "")
				if code == http.StatusOK {
					t.Fatalf("%s same-day mismatched weekday read must be refused, got (200, %q)", mode, body)
				}
			})

			// 6. Never-recorded lock name MUST be refused in EVERY state
			//    (app start, gap, open) on both small and >256 sets.
			for _, nRecs := range []int{8, 300} {
				for _, phase := range []string{"start", "gap", "open"} {
					t.Run(fmt.Sprintf("wrong_lock_name_refused_%d_%s", nRecs, phase), func(t *testing.T) {
						mocks := make([]*models.Mock, 0, nRecs)
						for i := 0; i < nRecs; i++ {
							body := fmt.Sprintf(`{"name":"job1","lock_until":"2026-12-27 10:06:00.000","locked_at":"2026-12-27 10:05:00.000","locked_by":"worker-rec%04d-abcde"}`, i)
							m := makeHTTPWindowMock(fmt.Sprintf("lk-%04d", i), http.MethodPost, "http://127.0.0.1:8097/shedlock/renew", `{"ok":true}`, recAt.Add(5*time.Second+time.Duration(i)*time.Millisecond))
							m.Spec.HTTPReq.Body = body
							m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
							m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.IsFiltered = false
							mocks = append(mocks, m)
						}
						tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
						tc1.TestModeInfo.IsFiltered = true
						tc1.TestModeInfo.Lifetime = models.LifetimePerTest
						tc1.TestModeInfo.LifetimeDerived = true
						poolNames := make([]string, 0, len(mocks))
						for _, m := range mocks {
							poolNames = append(poolNames, m.Name)
						}
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(25 * time.Second), true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
						})
						allRecs := append([]*models.Mock{tc1}, mocks...)
						mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
							for _, m := range allRecs {
								mc := m
								if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
									return nil
								}
							}
							return nil
						})
						mm.SetMocksWithWindow([]*models.Mock{tc1}, mocks, models.BaseTime, recAt.Add(300*time.Second))
						switch phase {
						case "start":
							mm.ServeExactPool(models.PoolKeyNone, poolNames)
						case "gap":
							mm.ServeExactTest("tc-1", []*models.Mock{tc1})
							mm.CloseActiveTestWindow()
							mm.ServeExactPool(models.PoolKeyNone, poolNames)
						case "open":
							mm.ServeExactTest("tc-1", []*models.Mock{tc1})
							mm.ServeExactWorker(poolNames)
						}
						h := httpparser.New(zap.NewNop())
						liveBody := `{"name":"job9","lock_until":"2026-12-27 10:06:00.000","locked_at":"2026-12-27 10:05:00.000","locked_by":"worker-newpod99-f0123"}`
						code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/shedlock/renew", liveBody)
						if code == http.StatusOK {
							t.Fatalf("%s wrong lock name (%d recs, %s) must be refused, got (200, %q)", mode, nRecs, phase, body)
						}
					})
				}
			}

			// 7. Cross-test bare-receipt write with non-admitted fields MUST be
			//    refused (never bypass AllowOutsideRecordingChangedValueWithKind).
			t.Run("cross_test_bare_write_refused", func(t *testing.T) {
				otherTestMock := makePost("other-tc-w", `{"name":"order-100","amount":"50.00"}`, `{"ok":true}`, recAt.Add(125*time.Second))
				otherTestMock.TestModeInfo.IsFiltered = true
				otherTestMock.TestModeInfo.Lifetime = models.LifetimePerTest
				otherTestMock.TestModeInfo.LifetimeDerived = true
				mm, _ := setupMM(t, []*models.Mock{otherTestMock}, recAt.Add(25*time.Second), true)
				h := httpparser.New(zap.NewNop())
				code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", `{"name":"order-999","amount":"99.00"}`)
				if code == http.StatusOK {
					t.Fatalf("%s cross-test bare write must be refused, got (200, %q)", mode, body)
				}
			})

			// 8. Giant bare-receipt write skips a non-fitting rec 0 (different
			//    login) via MaxLooks:64 instead of stopping on the first miss.
			t.Run("giant_write_skips_other_login_rec0", func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 300)
				for i := 0; i < 300; i++ {
					body := fmt.Sprintf(`{"name":"job1","lock_until":"2026-12-27 10:06:00.000","locked_at":"2026-12-27 10:05:00.000","locked_by":"worker-rec%04d-abcde"}`, i)
					m := makePost(fmt.Sprintf("lg-%04d", i), body, `{"ok":true}`, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond))
					if i == 0 {
						m.Spec.HTTPReq.Header["Authorization"] = "Bearer other-user-token"
					} else {
						m.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-user-token"
					}
					mocks = append(mocks, m)
				}
				mm, _ := setupMM(t, mocks, recAt.Add(55*time.Second), false)
				h := httpparser.New(zap.NewNop())
				liveBody := `{"name":"job1","lock_until":"2026-12-27 10:06:00.000","locked_at":"2026-12-27 10:05:00.000","locked_by":"worker-newpod99-f0123"}`
				code, _, body := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", liveBody, map[string]string{
					"Authorization": "Bearer alice-user-token",
				})
				if code != http.StatusOK || body != `{"ok":true}` {
					t.Fatalf("%s giant write should skip rec0 other login and match rec1, got (%d, %q)", mode, code, body)
				}
			})

			// 9. Lock renewal speed (592 recs): PUT /locks/job1 body (clock+pod)
			//    + POST /locks/job2/renew address fast refusal.
			t.Run("lock_592_speed_and_address_refusal", func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 592*2)
				for i := 0; i < 592; i++ {
					ts := recAt.Add(50*time.Second + time.Duration(i)*40*time.Millisecond)
					la := ts.Format("2006-01-02 15:04:05.000")
					lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
					body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-5c8d7f9b4-m7n2p"}`, lu, la)
					m := makeHTTPWindowMock(fmt.Sprintf("lb-%04d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json"}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					mocks = append(mocks, m)
				}
				for i := 0; i < 592; i++ {
					ts := recAt.Add(50*time.Second + time.Duration(i)*40*time.Millisecond)
					la := ts.Format("2006-01-02 15:04:05.000")
					lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
					u := fmt.Sprintf("http://127.0.0.1:8097/locks/job2/renew?lock_until=%s&locked_at=%s&locked_by=shop-5c8d7f9b4-m7n2p",
						url.QueryEscape(lu), url.QueryEscape(la))
					m := makeHTTPWindowMock(fmt.Sprintf("la-%04d", i), http.MethodPost, u, `{"ok":true}`, ts)
					m.Spec.HTTPReq.URLParams = map[string]string{"lock_until": lu, "locked_at": la, "locked_by": "shop-5c8d7f9b4-m7n2p"}
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					mocks = append(mocks, m)
				}
				mm, _ := setupMM(t, mocks, liveNow, false)
				h := httpparser.New(zap.NewNop())
				laLive := liveNow.Format("2006-01-02 15:04:05.000")
				luLive := liveNow.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
				liveBody := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`, luLive, laLive)
				t0 := time.Now()
				for i := 0; i < 10; i++ {
					code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", liveBody)
					if code != http.StatusOK || resp != `{"ok":true}` {
						t.Fatalf("%s body clock+pod call %d = (%d, %q), want (200, ok)", mode, i, code, resp)
					}
				}
				bodyDur := time.Since(t0)
				addrURL := fmt.Sprintf("http://127.0.0.1:8097/locks/job2/renew?lock_until=%s&locked_at=%s&locked_by=shop-7d9f6c5b8-x2k4q",
					url.QueryEscape(luLive), url.QueryEscape(laLive))
				t1 := time.Now()
				for i := 0; i < 10; i++ {
					code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodPost, addrURL, "")
					if code == http.StatusOK {
						t.Fatalf("%s address clock+pod call %d must be refused, got 200", mode, i)
					}
				}
				addrDur := time.Since(t1)
				t.Logf("%s lock_592: 10 body calls=%v (avg %v), 10 address refusals=%v (avg %v)", mode, bodyDur, bodyDur/10, addrDur, addrDur/10)
			})

			// 9. Frozen clock (+/-30s, +/-5s) on PUT /locks/job1 with new pod
			//    passes on both small (50) and big (592) sets in gap and open.
			for _, nRecs := range []int{50, 592} {
				for _, openTest := range []bool{false, true} {
					state := "gap"
					if openTest {
						state = "open"
					}
					t.Run(fmt.Sprintf("frozen_clock_lock_%d_%s", nRecs, state), func(t *testing.T) {
						mocks := make([]*models.Mock, 0, nRecs)
						for i := 0; i < nRecs; i++ {
							ts := recAt.Add(50*time.Second + time.Duration(i)*40*time.Millisecond)
							la := ts.Format("2006-01-02 15:04:05.000")
							lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
							body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-5c8d7f9b4-m7n2p"}`, lu, la)
							m := makeHTTPWindowMock(fmt.Sprintf("fl-%04d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
							m.Spec.HTTPReq.Body = body
							m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
							m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.IsFiltered = false
							mocks = append(mocks, m)
						}
						mm, _ := setupMM(t, mocks, liveNow, openTest)
						h := httpparser.New(zap.NewNop())
						for _, delta := range []time.Duration{-30 * time.Second, -5 * time.Second, 5 * time.Second, 30 * time.Second} {
							frz := recAt.Add(55*time.Second + delta)
							la := frz.Format("2006-01-02 15:04:05.000")
							lu := frz.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
							liveBody := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`, lu, la)
							code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", liveBody)
							if code != http.StatusOK || resp != `{"ok":true}` {
								t.Fatalf("%s frozen_clock (%d recs, %s, delta=%v) = (%d, %q), want (200, ok)", mode, nRecs, state, delta, code, resp)
							}
						}
					})
				}
			}

			// 10. App-start ordinary multi-key write (2 recorded keys, 3rd key
			//     called at app start) stays answered as v3.13.23.
			t.Run("app_start_ordinary_multi_key_write_answered", func(t *testing.T) {
				mocks := []*models.Mock{
					makePost("boot-ord-1", `{"item":"alpha","qty":1}`, `{"ok":true}`, recAt.Add(3*time.Second)),
					makePost("boot-ord-2", `{"item":"beta","qty":2}`, `{"ok":true}`, recAt.Add(6*time.Second)),
				}
				tc1 := makeHTTPWindowMock("tc1-own", http.MethodGet, "http://127.0.0.1:8097/tc1", "ok", recAt.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				poolNames := []string{"boot-ord-1", "boot-ord-2"}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(300*time.Second))
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				h := httpparser.New(zap.NewNop())
				code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", `{"item":"gamma","qty":3}`)
				if code != http.StatusOK || resp != `{"ok":true}` {
					t.Fatalf("%s app-start ordinary 3rd-key write = (%d, %q), want (200, ok)", mode, code, resp)
				}
			})

			// 10b. Ordinary business endpoint PUT /leases/42 without lock
			//      owner/time fields is never mistaken for a lock renewal.
			t.Run("ordinary_leases_path_not_treated_as_lock", func(t *testing.T) {
				b1 := `{"unit":"apt-41","rent":1200}`
				m1 := makeHTTPWindowMock("lease-1", http.MethodPut, "http://127.0.0.1:8097/leases/41", `{"ok":true}`, recAt.Add(3*time.Second))
				m1.Spec.HTTPReq.Body = b1
				m1.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(b1))}
				m1.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
				m1.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				m1.TestModeInfo.Lifetime = models.LifetimeSession
				m1.TestModeInfo.LifetimeDerived = true
				m1.TestModeInfo.IsFiltered = false
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{m1}, models.BaseTime, recAt.Add(300*time.Second))
				mm.ServeExactPool(models.PoolKeyNone, []string{"lease-1"})
				h := httpparser.New(zap.NewNop())
				code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/leases/42", `{"unit":"apt-42","rent":1500}`)
				if code != http.StatusOK || resp != `{"ok":true}` {
					t.Fatalf("%s PUT /leases/42 ordinary business write at app start = (%d, %q), want (200, ok)", mode, code, resp)
				}
			})

			// 11. Open-test ownlock speed (635 body + 635 url + 6 per-test):
			//     job9 refused O(1) and job1 answered via own then outside index.
			t.Run("ownlock_open_635_speed", func(t *testing.T) {
				var perTest, session []*models.Mock
				for i := 0; i < 6; i++ {
					ts := recAt.Add(22*time.Second + time.Duration(i)*20*time.Millisecond)
					la := ts.Format("2006-01-02 15:04:05.000")
					lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
					body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-5c8d7f9b4-m7n2p"}`, lu, la)
					mb := makeHTTPWindowMock(fmt.Sprintf("in-b-%d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
					mb.Spec.HTTPReq.Body = body
					mb.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
					mb.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					mb.TestModeInfo.IsFiltered = true
					mb.TestModeInfo.Lifetime = models.LifetimePerTest
					mb.TestModeInfo.LifetimeDerived = true
					perTest = append(perTest, mb)
				}
				for i := 0; i < 629; i++ {
					ts := recAt.Add(50*time.Second + time.Duration(i)*40*time.Millisecond)
					la := ts.Format("2006-01-02 15:04:05.000")
					lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
					body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-5c8d7f9b4-m7n2p"}`, lu, la)
					mb := makeHTTPWindowMock(fmt.Sprintf("out-b-%04d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
					mb.Spec.HTTPReq.Body = body
					mb.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
					mb.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					mb.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					mb.TestModeInfo.Lifetime = models.LifetimeSession
					mb.TestModeInfo.LifetimeDerived = true
					mb.TestModeInfo.IsFiltered = false
					session = append(session, mb)

					u := fmt.Sprintf("http://127.0.0.1:8097/locks/job2/renew?lock_until=%s&locked_at=%s&locked_by=shop-5c8d7f9b4-m7n2p",
						url.QueryEscape(lu), url.QueryEscape(la))
					mu := makeHTTPWindowMock(fmt.Sprintf("out-u-%04d", i), http.MethodPost, u, `{"ok":true}`, ts)
					mu.Spec.HTTPReq.URLParams = map[string]string{"lock_until": lu, "locked_at": la, "locked_by": "shop-5c8d7f9b4-m7n2p"}
					mu.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
					mu.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					mu.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					mu.TestModeInfo.Lifetime = models.LifetimeSession
					mu.TestModeInfo.LifetimeDerived = true
					mu.TestModeInfo.IsFiltered = false
					session = append(session, mu)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
					{TestCase: "tc-2", Start: recAt.Add(120 * time.Second), End: recAt.Add(140 * time.Second)},
				})
				all := append(append([]*models.Mock{}, perTest...), session...)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range all {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(perTest, session, models.BaseTime, recAt.Add(300*time.Second))
				mm.ServeExactTest("tc-1", perTest)
				var poolNames []string
				for _, m := range session {
					poolNames = append(poolNames, m.Name)
				}
				mm.ServeExactWorker(poolNames)

				h := httpparser.New(zap.NewNop())
				laLive := liveNow.Format("2006-01-02 15:04:05.000")
				luLive := liveNow.Add(60 * time.Second).Format("2006-01-02 15:04:05.000")
				liveBody := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`, luLive, laLive)

				t0 := time.Now()
				for i := 0; i < 20; i++ {
					code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job9", liveBody)
					if code == http.StatusOK {
						t.Fatalf("%s ownlock job9 call %d must be refused, got 200", mode, i)
					}
				}
				dOther := time.Since(t0)

				t1 := time.Now()
				for i := 0; i < 20; i++ {
					callTS := liveNow.Add(time.Duration(i) * 40 * time.Millisecond)
					callBody := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`,
						callTS.Add(60*time.Second).Format("2006-01-02 15:04:05.000"),
						callTS.Format("2006-01-02 15:04:05.000"))
					code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", callBody)
					if code != http.StatusOK || resp != `{"ok":true}` {
						t.Fatalf("%s ownlock job1 call %d = (%d, %q), want (200, ok)", mode, i, code, resp)
					}
				}
				dAll := time.Since(t1)
				t.Logf("%s ownlock_635 open: 20 job9 refusals=%v (avg %v), 20 job1 renewals=%v (avg %v)", mode, dOther, dOther/20, dAll, dAll/20)
			})

			// 13. Same bare-receipt statement twice in the same second with a
			//     test open (whole-second app clock): answered both times
			//     (whether multiple recordings exist or only one own recording).
			t.Run("same_statement_twice_same_second_open", func(t *testing.T) {
				ts0 := recAt.Add(22 * time.Second)
				makeOwnLock := func(name string, ts time.Time) *models.Mock {
					la := ts.Format("2006-01-02 15:04:05")
					lu := ts.Add(60 * time.Second).Format("2006-01-02 15:04:05")
					body := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-5c8d7f9b4-m7n2p"}`, lu, la)
					m := makeHTTPWindowMock(name, http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = true
					return m
				}
				for _, ownCount := range []int{1, 6} {
					t.Run(fmt.Sprintf("own_%d", ownCount), func(t *testing.T) {
						perTest := make([]*models.Mock, 0, ownCount)
						for i := 0; i < ownCount; i++ {
							perTest = append(perTest, makeOwnLock(fmt.Sprintf("own-dup-%02d", i), ts0.Add(time.Duration(i)*time.Second)))
						}
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
						})
						mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
							for _, m := range perTest {
								mc := m
								if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
									return nil
								}
							}
							return nil
						})
						mm.SetMocksWithWindow(perTest, nil, models.BaseTime, recAt.Add(300*time.Second))
						mm.ServeExactTest("tc-1", perTest)
						h := httpparser.New(zap.NewNop())
						sameSecBody := fmt.Sprintf(`{"lock_until":%q,"locked_at":%q,"locked_by":"shop-7d9f6c5b8-x2k4q"}`,
							liveNow.Add(60*time.Second).Format("2006-01-02 15:04:05"),
							liveNow.Format("2006-01-02 15:04:05"))
						for call := 0; call < 2; call++ {
							code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", sameSecBody)
							if code != http.StatusOK || resp != `{"ok":true}` {
								t.Fatalf("%s own_%d same-second call %d = (%d, %q), want (200, ok)", mode, ownCount, call, code, resp)
							}
						}
					})
				}
			})

			// 14. Ordinary business routes carrying "owner_id" or "holder" in
			//     their JSON body must NOT be classified as distributed locks.
			t.Run("non_lock_owner_holder_routes_not_treated_as_lock", func(t *testing.T) {
				cases := []struct {
					name string
					path string
					rec  string
					live string
				}{
					{"orders_owner_id", "/orders", `{"owner_id":"u1","item":"book"}`, `{"owner_id":"u2","item":"book"}`},
					{"accounts_holder", "/accounts", `{"holder":"Alice","tier":"gold"}`, `{"holder":"Bob","tier":"gold"}`},
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						mocks := make([]*models.Mock, 0, 2)
						for i := 0; i < 2; i++ {
							m := makeHTTPWindowMock(fmt.Sprintf("biz-%d", i), http.MethodPost, "http://127.0.0.1:8097"+tc.path, `{"ok":true}`, recAt.Add(time.Duration(i+1)*time.Second))
							m.Spec.HTTPReq.Body = tc.rec
							m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(tc.rec))}
							m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
							m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.IsFiltered = false
							mocks = append(mocks, m)
						}
						mm := proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.ResetForReplaySession()
						mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
						})
						mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
							for _, m := range mocks {
								mc := m
								if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
									return nil
								}
							}
							return nil
						})
						mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(300*time.Second))
						h := httpparser.New(zap.NewNop())
						code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097"+tc.path, tc.live)
						if code != http.StatusOK || resp != `{"ok":true}` {
							t.Fatalf("%s %s at app start = (%d, %q), want (200, ok)", mode, tc.name, code, resp)
						}
					})
				}
			})

			// 15. Lock renewals with learned ReqBodyNoise (body.locked_by) and
			//     header.Date response noise stay cleanly indexed in both gap
			//     and open states (clock+pod, frozen+30.5s, pod-only answered;
			//     never-recorded job9 refused).
			for _, openState := range []bool{false, true} {
				stName := "gap"
				if openState {
					stName = "open"
				}
				t.Run("rc_hb_learned_noise_"+stName, func(t *testing.T) {
					recTS := recAt.Add(50 * time.Second)
					mocks := make([]*models.Mock, 0, 320)
					for i := 0; i < 320; i++ {
						body := fmt.Sprintf(`{"lock_until":"%s","locked_at":"%s","locked_by":"worker-%08x-%05x"}`,
							recTS.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
							recTS.Format("2006-01-02 15:04:05.000"),
							i+1, i+17)
						m := makeHTTPWindowMock(fmt.Sprintf("rchb-%04d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, recTS.Add(time.Duration(i)*time.Millisecond))
						m.Spec.HTTPReq.Body = body
						m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
						m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
						m.Noise = []string{"header.Date"}
						m.Spec.ReqBodyNoise = map[string][]string{"body.locked_by": {}}
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						m.TestModeInfo.IsFiltered = false
						mocks = append(mocks, m)
					}
					mm, _ := setupMM(t, mocks, liveNow, openState)
					h := httpparser.New(zap.NewNop())

					cases := []struct {
						name   string
						path   string
						at     time.Time
						wantOK bool
					}{
						{"changedw", "/locks/job1", liveNow, true},
						{"changedfrozen", "/locks/job1", recTS.Add(30*time.Second + 500*time.Millisecond), true},
						{"changedpod", "/locks/job1", recTS, true},
						{"changedother", "/locks/job9", liveNow, false},
					}
					for _, tc := range cases {
						body := fmt.Sprintf(`{"lock_until":"%s","locked_at":"%s","locked_by":"worker-deadbeef-99999"}`,
							tc.at.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
							tc.at.Format("2006-01-02 15:04:05.000"))
						code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097"+tc.path, body)
						if tc.wantOK && (code != http.StatusOK || resp != `{"ok":true}`) {
							t.Fatalf("%s rc_hb_%s_%s = (%d, %q), want (200, ok)", mode, stName, tc.name, code, resp)
						}
						if !tc.wantOK && code == http.StatusOK {
							t.Fatalf("%s rc_hb_%s_%s must be refused, got (%d, %q)", mode, stName, tc.name, code, resp)
						}
					}
				})
			}

			// 16. Open test with own mock on same path (/own/1500001?day_of_week=5)
			//     must still refuse live day_of_week=6 cleanly via ShapeBucketIndex
			//     without falling back to a full outside walk.
			t.Run("weekday_read_other_open_with_own_exact_path", func(t *testing.T) {
				ownU := fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=5&before=%s", recDay)
				ownM := makeHTTPWindowMock("own-dow-5", http.MethodGet, ownU, "own-1500001", recAt.Add(25*time.Second))
				ownM.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": "5", "before": recDay}
				ownM.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
				ownM.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": "11"}
				ownM.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				ownM.TestModeInfo.Lifetime = models.LifetimePerTest
				ownM.TestModeInfo.LifetimeDerived = true
				ownM.TestModeInfo.IsFiltered = true

				outMocks := make([]*models.Mock, 0, 300)
				for i := 0; i < 300; i++ {
					id := 1500001 + i
					u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?day_of_week=5&before=%s", id, recDay)
					resp := fmt.Sprintf("own-%d", id)
					m := makeHTTPWindowMock(fmt.Sprintf("out-dow-%04d", i), http.MethodGet, u, resp, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": "5", "before": recDay}
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(resp))}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					outMocks = append(outMocks, m)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(55 * time.Second), true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
				})
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range outMocks {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{ownM}, outMocks, models.BaseTime, recAt.Add(300*time.Second))
				mm.ServeExactTest("tc-1", []*models.Mock{ownM})
				h := httpparser.New(zap.NewNop())
				code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=6&before=%s", recDay), "")
				if code == http.StatusOK {
					t.Fatalf("%s weekday other open with own exact path must be refused, got (%d, %q)", mode, code, body)
				}
			})

			// 17. UUID + far-past date (2019-03-04) write refused identically in
			//     small (<=256) and big (>256) cohorts in both gap and open states.
			for _, nRecs := range []int{40, 320} {
				for _, openState := range []bool{false, true} {
					stName := "gap"
					if openState {
						stName = "open"
					}
					t.Run(fmt.Sprintf("uuid_2019_write_refused_%d_%s", nRecs, stName), func(t *testing.T) {
						mocks := make([]*models.Mock, 0, nRecs)
						for i := 0; i < nRecs; i++ {
							body := fmt.Sprintf(`{"id":"11111111-2222-4333-8444-%012d","made":"%s"}`, i+1, recDay)
							mocks = append(mocks, makePost(fmt.Sprintf("uwd-%04d", i), body, `{"ok":true}`, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
						}
						mm, _ := setupMM(t, mocks, liveNow, openState)
						h := httpparser.New(zap.NewNop())
						liveBody := `{"id":"99999999-2222-4333-8444-000000000001","made":"2019-03-04"}`
						code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own", liveBody)
						if code == http.StatusOK {
							t.Fatalf("%s uuid_2019_write (%d, %s) must be refused, got (%d, %q)", mode, nRecs, stName, code, resp)
						}
					})
				}
			}

			// 18. Matched giant (>256) recorded weekday read and matched giant
			//     recorded data/echo-ID write MUST be answered (never refused
			//     before ClaimNextOrderedDetailed), while non-recorded weekday
			//     and new-ID echo write remain refused.
			t.Run("matched_giant_weekday_read_and_echo_write_answered", func(t *testing.T) {
				dowMocks := make([]*models.Mock, 0, 300)
				for i := 0; i < 300; i++ {
					u := fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=5&before=%s", recDay)
					m := makeHTTPWindowMock(fmt.Sprintf("gdow-%04d", i), http.MethodGet, u, "own-1500001", recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.URLParams = map[string]string{"day_of_week": "5", "before": recDay}
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					dowMocks = append(dowMocks, m)
				}
				mmDow, _ := setupMM(t, dowMocks, recAt.Add(55*time.Second), false)
				h := httpparser.New(zap.NewNop())
				code, _, body := sendRealDoorHTTP(t, h, mmDow, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=5&before=%s", recDay), "")
				if code != http.StatusOK || body != "own-1500001" {
					t.Fatalf("%s matched giant recorded weekday read = (%d, %q), want (200, own-1500001)", mode, code, body)
				}
				code, _, body = sendRealDoorHTTP(t, h, mmDow, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/1500001?day_of_week=6&before=%s", recDay), "")
				if code == http.StatusOK {
					t.Fatalf("%s unrecorded giant weekday read must be refused, got (%d, %q)", mode, code, body)
				}

				echoMocks := make([]*models.Mock, 0, 300)
				for i := 0; i < 300; i++ {
					b := fmt.Sprintf(`{"id":"11111111-2222-4333-8444-000000000001","made":"%s"}`, recDay)
					echoMocks = append(echoMocks, makePost(fmt.Sprintf("gecho-%04d", i), b, `wrote-11111111-2222-4333-8444-000000000001`, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond)))
				}
				mmEcho, _ := setupMM(t, echoMocks, recAt.Add(55*time.Second), false)
				recBody := fmt.Sprintf(`{"id":"11111111-2222-4333-8444-000000000001","made":"%s"}`, recDay)
				code, _, body = sendRealDoorHTTP(t, h, mmEcho, http.MethodPost, "http://127.0.0.1:8097/own", recBody)
				if code != http.StatusOK || body != "wrote-11111111-2222-4333-8444-000000000001" {
					t.Fatalf("%s matched giant recorded echo-ID write = (%d, %q), want (200, wrote-1111...)", mode, code, body)
				}
				newBody := fmt.Sprintf(`{"id":"99999999-2222-4333-8444-000000000099","made":"%s"}`, recDay)
				code, _, body = sendRealDoorHTTP(t, h, mmEcho, http.MethodPost, "http://127.0.0.1:8097/own", newBody)
				if code == http.StatusOK {
					t.Fatalf("%s new-UUID giant echo-ID write must be refused, got (%d, %q)", mode, code, body)
				}
			})

			// 19. Outside-every-test PUT /locks/job1 mocks recorded with
			//     lifetime: perTest (IsFiltered == true, matching keploy-A)
			//     must be indexed and served (clock+pod, frozen+30.5s,
			//     pod-only answered; job9 refused).
			t.Run("rc_hb_pertest_outside_gap", func(t *testing.T) {
				recTS := recAt.Add(50 * time.Second)
				mocks := make([]*models.Mock, 0, 320)
				for i := 0; i < 320; i++ {
					body := fmt.Sprintf(`{"lock_until":"%s","locked_at":"%s","locked_by":"worker-%08x-%05x"}`,
						recTS.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
						recTS.Format("2006-01-02 15:04:05.000"),
						i+1, i+17)
					m := makeHTTPWindowMock(fmt.Sprintf("rchbp-%04d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, recTS.Add(time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = true
					mocks = append(mocks, m)
				}
				mm, _ := setupMM(t, mocks, liveNow, false)
				h := httpparser.New(zap.NewNop())
				for _, tc := range []struct {
					name   string
					path   string
					at     time.Time
					wantOK bool
				}{
					{"changedw", "/locks/job1", liveNow, true},
					{"changedfrozen", "/locks/job1", recTS.Add(30*time.Second + 500*time.Millisecond), true},
					{"changedpod", "/locks/job1", recTS, true},
					{"changedother", "/locks/job9", liveNow, false},
				} {
					body := fmt.Sprintf(`{"lock_until":"%s","locked_at":"%s","locked_by":"worker-deadbeef-99999"}`,
						tc.at.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
						tc.at.Format("2006-01-02 15:04:05.000"))
					code, _, resp := sendRealDoorHTTP(t, h, mm, http.MethodPut, "http://127.0.0.1:8097"+tc.path, body)
					if tc.wantOK && (code != http.StatusOK || resp != `{"ok":true}`) {
						t.Fatalf("%s rc_hb_pertest_gap_%s = (%d, %q), want (200, ok)", mode, tc.name, code, resp)
					}
					if !tc.wantOK && code == http.StatusOK {
						t.Fatalf("%s rc_hb_pertest_gap_%s must be refused, got (%d, %q)", mode, tc.name, code, resp)
					}
				}
			})

			// 20. Small-set (<256) recorded UUID and recorded number with
			//     moved date + fitting weekday MUST stay answered in BOTH gap
			//     and open states (including whole-query strictDiff paths).
			for _, openState := range []bool{false, true} {
				stName := "gap"
				if openState {
					stName = "open"
				}
				t.Run("small_set_fitting_weekday_recorded_uuid_and_num_"+stName, func(t *testing.T) {
					recUUID := "11111111-2222-4333-8444-000000000001"
					mocks := make([]*models.Mock, 0, 24)
					for i := 0; i < 12; i++ {
						id := recUUID
						if i > 0 {
							id = fmt.Sprintf("11111111-2222-4333-8444-%012d", i+10)
						}
						u := fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s&day_of_week=7", id, recDay)
						resp := "own-" + id
						m := makeHTTPWindowMock(fmt.Sprintf("smfitu-%02d", i), http.MethodGet, u, resp, recAt.Add(50*time.Second+time.Duration(i)*time.Millisecond))
						m.Spec.HTTPReq.URLParams = map[string]string{"before": recDay, "day_of_week": "7"}
						m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
						m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(resp))}
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						m.TestModeInfo.IsFiltered = false
						mocks = append(mocks, m)
					}
					for i := 0; i < 12; i++ {
						num := 1500001 + i
						u := fmt.Sprintf("http://127.0.0.1:8097/own/%d?before=%s&day_of_week=7", num, recDay)
						resp := fmt.Sprintf("own-%d", num)
						m := makeHTTPWindowMock(fmt.Sprintf("smfitn-%02d", i), http.MethodGet, u, resp, recAt.Add(60*time.Second+time.Duration(i)*time.Millisecond))
						m.Spec.HTTPReq.URLParams = map[string]string{"before": recDay, "day_of_week": "7"}
						m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
						m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "text/plain", "Content-Length": strconv.Itoa(len(resp))}
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						m.TestModeInfo.IsFiltered = false
						mocks = append(mocks, m)
					}
					mm, _ := setupMM(t, mocks, liveNow, openState)
					h := httpparser.New(zap.NewNop())
					code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s&day_of_week=1", recUUID, liveDay), "")
					if code != http.StatusOK || body != "own-"+recUUID {
						t.Fatalf("%s small fitting weekday recorded UUID (%s) = (%d, %q), want (200, own-%s)", mode, stName, code, body, recUUID)
					}
					code, _, body = sendRealDoorHTTP(t, h, mm, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/1500001?before=%s&day_of_week=1", liveDay), "")
					if code != http.StatusOK || body != "own-1500001" {
						t.Fatalf("%s small fitting weekday recorded num (%s) = (%d, %q), want (200, own-1500001)", mode, stName, code, body)
					}
				})
			}

			// 21. Giant bare-receipt write with new UUID + unrecorded weekday
			//     (misfit or fitting) + moved date must fail closed in O(1) via
			//     ShapeBucketQueryNeverRecorded with zero disk hydrations while
			//     a write carrying the recorded weekday stays answered.
			t.Run("giant_bare_write_new_weekday_never_recorded_zero_hydrate", func(t *testing.T) {
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

				var poolNames []string
				windows := make([]models.TestWindow, 10)
				var tc1 *models.Mock
				for ti := 0; ti < 10; ti++ {
					tStart := recAt.Add(time.Duration(20+ti*100) * time.Second)
					tEnd := tStart.Add(20 * time.Second)
					windows[ti] = models.TestWindow{TestCase: fmt.Sprintf("tc-%d", ti+1), Start: tStart, End: tEnd}
					own := makeHTTPWindowMock(fmt.Sprintf("tc%d-own", ti+1), http.MethodGet,
						fmt.Sprintf("http://127.0.0.1:8097/other/%d", ti+1), "own", tStart.Add(5*time.Second))
					own.TestModeInfo.IsFiltered = true
					own.TestModeInfo.Lifetime = models.LifetimePerTest
					own.TestModeInfo.LifetimeDerived = true
					if err := disk.Add(own); err != nil {
						t.Fatal(err)
					}
					if ti == 0 {
						tc1 = own
					}
				}
				for i := 0; i < 600; i++ {
					p := i % 9
					ts := windows[p].End.Add(time.Duration(1000+i) * time.Millisecond)
					uid := fmt.Sprintf("3f2b8c10-7d4e-4a9b-8c21-5e6f7a8b%04x", i+1)
					reqBody := fmt.Sprintf(`{"id":"%s","day_of_week":5,"made":"%s"}`, uid, recDay)
					respBody := `{"ok":true}`
					m := makeHTTPWindowMock(fmt.Sprintf("ow-%04d", i+1), http.MethodPost, "http://127.0.0.1:8097/own", respBody, ts)
					m.Spec.HTTPReq.Body = reqBody
					m.Spec.HTTPReq.Header = map[string]string{
						"Host":           "127.0.0.1:8097",
						"Content-Type":   "application/json",
						"Content-Length": strconv.Itoa(len(reqBody)),
					}
					m.Spec.HTTPResp.Header = map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": strconv.Itoa(len(respBody)),
					}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = false
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
					poolNames = append(poolNames, m.Name)
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, poolNames, false, time.Time{}, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(recAt.Add(15 * time.Second))
				mm.SeedRecordedWindows(windows)
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, recAt.Add(1200*time.Second))
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("tc-1", []*models.Mock{tc1})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool("gap-0", poolNames)

				db := &countingHTTPWindowDB{MockManager: mm}
				h := httpparser.New(zap.NewNop())
				httpparser.ResetHTTPShapeBucketCounters()

				// 1. Misfit weekday write (day_of_week=6) and fitting weekday
				//    write (day_of_week=1) must both be refused via
				//    ShapeBucketQueryNeverRecorded with zero slow path and zero
				//    off-heap cohort walks.
				for _, dowVal := range []int{6, 1} {
					body := fmt.Sprintf(`{"id":"99999999-7d4e-4a9b-8c21-5e6f7a8b000%d","day_of_week":%d,"made":"%s"}`, dowVal, dowVal, liveDay)
					code, _, resp := sendRealDoorHTTPWithHeaders(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", body,
						map[string]string{"Content-Type": "application/json"})
					if code == http.StatusOK {
						t.Fatalf("%s giant bare write day_of_week=%d must be refused, got (%d, %q)", mode, dowVal, code, resp)
					}
				}
				if got := httpparser.HTTPShapeBucketQueryCount(); got != 2 {
					t.Fatalf("%s giant bare write new weekday queryCalls=%d, want 2", mode, got)
				}
				if got := httpparser.HTTPShapeBucketSlowPathCount(); got != 0 {
					t.Fatalf("%s giant bare write new weekday slowPath=%d, want 0", mode, got)
				}
				if got := db.streamCalls.Load(); got != 0 {
					t.Fatalf("%s giant bare write new weekday off-heap streamCalls=%d, want 0", mode, got)
				}

				// 2. Recorded weekday write (day_of_week=5) with new UUID +
				//    moved date stays answered via ShapeBucketIndex.
				okBody := fmt.Sprintf(`{"id":"99999999-7d4e-4a9b-8c21-5e6f7a8b0099","day_of_week":5,"made":"%s"}`, liveDay)
				code, _, resp := sendRealDoorHTTPWithHeaders(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own", okBody,
					map[string]string{"Content-Type": "application/json"})
				if code != http.StatusOK || resp != `{"ok":true}` {
					t.Fatalf("%s giant bare write recorded day_of_week=5 = (%d, %q), want (200, ok)", mode, code, resp)
				}
				if got := httpparser.HTTPShapeBucketQueryCount(); got != 3 {
					t.Fatalf("%s giant bare write recorded day_of_week=5 queryCalls=%d, want 3", mode, got)
				}
			})

			// 22. Open-test concurrent lock renewals past the visible pre-test
			//     outside pause count (e.g. 200 concurrent callers vs fewer
			//     visible pre-test renewals + later-pause renewals refused by
			//     RefusesAnswer) must all succeed cleanly via the wrap cache
			//     while another lock name stays refused.
			t.Run("rc_hb_open_200_concurrent_past_visible_wraps_cleanly", func(t *testing.T) {
				var mocks []*models.Mock
				// 20 outside renewals before tc-2 (visible in tc-2) + 80 in
				// pauses after tc-2 (refused by RefusesAnswer in tc-2).
				for i := 0; i < 20; i++ {
					ts := recAt.Add(time.Duration(45+i) * time.Second)
					body := fmt.Sprintf(`{"name":"job1","lock_until":"%s","locked_at":"%s","locked_by":"pod-rec-%d"}`,
						ts.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
						ts.Format("2006-01-02 15:04:05.000"), i)
					m := makeHTTPWindowMock(fmt.Sprintf("hbw-pre-%02d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = true
					mocks = append(mocks, m)
				}
				for i := 0; i < 80; i++ {
					ts := recAt.Add(time.Duration(250+i) * time.Second)
					body := fmt.Sprintf(`{"name":"job1","lock_until":"%s","locked_at":"%s","locked_by":"pod-later-%d"}`,
						ts.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
						ts.Format("2006-01-02 15:04:05.000"), i)
					m := makeHTTPWindowMock(fmt.Sprintf("hbw-post-%02d", i), http.MethodPut, "http://127.0.0.1:8097/locks/job1", `{"ok":true}`, ts)
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097", "Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
					m.Spec.HTTPResp.Header = map[string]string{"Content-Type": "application/json", "Content-Length": "11"}
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.IsFiltered = true
					mocks = append(mocks, m)
				}
				mm, poolNames := setupMM(t, mocks, liveNow, true)
				mm.CloseActiveTestWindow()
				mm.ServeExactTest("tc-2", nil)
				mm.ServeExactWorker(poolNames)
				h := httpparser.New(zap.NewNop())

				const callers = 80
				var (
					wg  sync.WaitGroup
					okN atomic.Int64
				)
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						at := liveNow.Add(time.Duration(cid) * time.Millisecond)
						body := fmt.Sprintf(`{"name":"job1","lock_until":"%s","locked_at":"%s","locked_by":"pod-live-%d"}`,
							at.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
							at.Format("2006-01-02 15:04:05.000"), cid)
						code, _, resp := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job1", body,
							map[string]string{"Content-Type": "application/json"})
						if code == http.StatusOK && resp == `{"ok":true}` {
							okN.Add(1)
						}
					}(c)
				}
				wg.Wait()
				if got := okN.Load(); got != callers {
					t.Fatalf("%s rc_hb_open_concurrent_wrap answered %d/%d, want %d/%d", mode, got, callers, callers, callers)
				}
				// Wrong lock name must still be refused.
				badBody := fmt.Sprintf(`{"name":"job9","lock_until":"%s","locked_at":"%s","locked_by":"pod-live-bad"}`,
					liveNow.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
					liveNow.Format("2006-01-02 15:04:05.000"))
				if code, _, resp := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodPut, "http://127.0.0.1:8097/locks/job9", badBody,
					map[string]string{"Content-Type": "application/json"}); code == http.StatusOK {
					t.Fatalf("%s rc_hb_open_concurrent_wrap wrong lock job9 must be refused, got (%d, %q)", mode, code, resp)
				}
			})
		})
	}
}
