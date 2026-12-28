package http_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"net"
	"net/http"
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
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(20 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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
		bodyReader = io.NopCloser(strings.NewReader(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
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

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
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
				// 2026-12-28 with new number 8900253 -> ShapeBucketIndex must
				// NOT refuse (same day), and M0 gap stays answered (3.13.23=200).
				dbSame, hSame := buildNumEnv(liveDay, liveNow.Add(-5*time.Minute))
				codeSame, _, bodySame := sendRealDoorHTTP(t, hSame, dbSame, http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/8900253?before=%s", liveDay), "")
				t.Logf("[%s] same-day new-number read: code=%d body=%q", modeName, codeSame, bodySame)
				if !mode && codeSame != http.StatusOK {
					t.Errorf("same-day new-number read in M0 gap MUST stay answered (3.13.23=200), got %d body=%q", codeSame, bodySame)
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
			expectAns: true, // 3.13.23 answers 200/200 on same-day plain-number gap reads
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
