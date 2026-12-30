package http_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_AnsweredRecordingAlwaysInGetConsumedMocks verifies that every HTTP
// recording answered via the shape bucket index, ordered claim window, or
// shared fallback is recorded on the real store's GetConsumedMocks drain so
// unused-mock pruning never deletes a served recording.
func TestHTTP_AnsweredRecordingAlwaysInGetConsumedMocks(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	makeMock := func(name, method, rawURL, reqBody, resp string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, method, rawURL, resp, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host": "127.0.0.1:8097",
		}
		if reqBody != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		}
		m.Spec.HTTPReq.Body = reqBody
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": fmt.Sprintf("%d", len(resp)),
		}
		if perTest {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		} else {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}

	cases := []struct {
		name         string
		cohortN      int
		openTest     bool
		isWrite      bool
		callers      int
		wantServe    int
		wantConsumed int
	}{
		{name: "small_between_read_1c", cohortN: 80, openTest: false, isWrite: false, callers: 1, wantServe: 1},
		{name: "small_between_read_200c", cohortN: 80, openTest: false, isWrite: false, callers: 200, wantServe: 200},
		{name: "small_open_read_1c", cohortN: 80, openTest: true, isWrite: false, callers: 1, wantServe: 1},
		{name: "small_open_read_200c", cohortN: 80, openTest: true, isWrite: false, callers: 200, wantServe: 200},
		{name: "big_between_read_1c", cohortN: 400, openTest: false, isWrite: false, callers: 1, wantServe: 1},
		{name: "big_between_read_200c", cohortN: 400, openTest: false, isWrite: false, callers: 200, wantServe: 200},
		{name: "big_open_read_1c", cohortN: 400, openTest: true, isWrite: false, callers: 1, wantServe: 1},
		{name: "big_open_read_200c", cohortN: 400, openTest: true, isWrite: false, callers: 200, wantServe: 200},
		{name: "small_between_write_1c", cohortN: 80, openTest: false, isWrite: true, callers: 1, wantServe: 1, wantConsumed: 1},
		{name: "small_between_write_200c", cohortN: 80, openTest: false, isWrite: true, callers: 200, wantServe: 200, wantConsumed: 80},
		{name: "big_between_write_1c", cohortN: 400, openTest: false, isWrite: true, callers: 1, wantServe: 1, wantConsumed: 1},
		{name: "big_between_write_200c", cohortN: 400, openTest: false, isWrite: true, callers: 200, wantServe: 200, wantConsumed: 200},
		{name: "big_open_write_own_1c", cohortN: 400, openTest: true, isWrite: true, callers: 1, wantServe: 1, wantConsumed: 1},
		{name: "big_open_write_own_200c", cohortN: 400, openTest: true, isWrite: true, callers: 200, wantServe: 5, wantConsumed: 5},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			tc1 := makeHTTPWindowMock("tc1-seed", "GET", "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
			tc1.TestModeInfo.IsFiltered = true
			tc1.TestModeInfo.Lifetime = models.LifetimePerTest
			tc1.TestModeInfo.LifetimeDerived = true
			if err := disk.Add(tc1); err != nil {
				t.Fatal(err)
			}

			poolNames := make([]string, 0, tc.cohortN)
			var tc2Own []*models.Mock
			if tc.isWrite {
				for i := 0; i < tc.cohortN; i++ {
					ts := base.Add(45*time.Second + time.Duration(i)*time.Millisecond)
					id := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
					var m *models.Mock
					if tc.openTest {
						m = makeMock(
							fmt.Sprintf("out-w-%04d", i),
							http.MethodPost,
							"http://127.0.0.1:8097/api/write",
							fmt.Sprintf(`{"id":"%s","day":"2026-12-27"}`, id),
							fmt.Sprintf(`{"id":"%s","row":"out-w-%04d"}`, id, i),
							ts,
							false,
						)
					} else {
						m = makeMock(
							fmt.Sprintf("out-w-%04d", i),
							http.MethodPost,
							"http://127.0.0.1:8097/api/write",
							fmt.Sprintf(`{"id":"%s","day":"2026-12-27"}`, id),
							`{"ok":true}`,
							ts,
							false,
						)
					}
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
					poolNames = append(poolNames, m.Name)
				}
				if tc.openTest {
					for i := 0; i < 5; i++ {
						ts := base.Add(125*time.Second + time.Duration(i)*time.Second)
						id := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-00c04f%06x", i+1)
						om := makeMock(
							fmt.Sprintf("own-w-%04d", i),
							http.MethodPost,
							"http://127.0.0.1:8097/api/write",
							fmt.Sprintf(`{"id":"%s","day":"2026-12-27"}`, id),
							fmt.Sprintf(`{"id":"%s","row":"own-w-%04d"}`, id, i),
							ts,
							true,
						)
						if err := disk.Add(om); err != nil {
							t.Fatal(err)
						}
						tc2Own = append(tc2Own, om)
					}
				}
			} else {
				for i := 0; i < tc.cohortN; i++ {
					ts := base.Add(45*time.Second + time.Duration(i)*time.Millisecond)
					id := fmt.Sprintf("3f2504e0-4f89-41d3-9a0c-0305e8%06x", i+1)
					m := makeMock(
						fmt.Sprintf("out-r-%04d", i),
						http.MethodGet,
						fmt.Sprintf("http://127.0.0.1:8097/api/item?id=%s&day=2026-12-27", id),
						"",
						fmt.Sprintf(`{"row":"out-r-%04d"}`, i),
						ts,
						false,
					)
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
					poolNames = append(poolNames, m.Name)
				}
				if tc.openTest {
					id := "4c9e6679-7425-40de-944b-e07fc1000001"
					om := makeMock(
						"own-r-0000",
						http.MethodGet,
						fmt.Sprintf("http://127.0.0.1:8097/api/item?id=%s&day=2026-12-27", id),
						"",
						`{"row":"own-r-0000"}`,
						base.Add(125*time.Second),
						true,
					)
					if err := disk.Add(om); err != nil {
						t.Fatal(err)
					}
					tc2Own = append(tc2Own, om)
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
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
			mm.ServeExactWorker(poolNames)
			mm.ServeExactTest("tc-1", []*models.Mock{tc1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("gap-1", poolNames)
			if tc.openTest {
				mm.ServeExactTest("tc-2", tc2Own)
			}

			parser := httpparser.New(zap.NewNop())
			var (
				wg        sync.WaitGroup
				mu        sync.Mutex
				served    int
				servedRow = make(map[string]int)
			)
			for i := 0; i < tc.callers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					var (
						status int
						body   string
					)
					if tc.isWrite {
						liveID := fmt.Sprintf("7c9e6679-7425-40de-944b-e07fc1%06x", idx+1)
						reqBody := fmt.Sprintf(`{"id":"%s","day":"2026-12-28"}`, liveID)
						status, _, body = sendRealDoorHTTP(t, parser, mm, http.MethodPost, "http://127.0.0.1:8097/api/write", reqBody)
					} else {
						recIdx := idx % tc.cohortN
						id := fmt.Sprintf("3f2504e0-4f89-41d3-9a0c-0305e8%06x", recIdx+1)
						rawURL := fmt.Sprintf("http://127.0.0.1:8097/api/item?id=%s&day=2026-12-28", id)
						status, _, body = sendRealDoorHTTP(t, parser, mm, http.MethodGet, rawURL, "")
					}
					if status == http.StatusOK {
						mu.Lock()
						served++
						servedRow[strings.TrimSpace(body)]++
						mu.Unlock()
					}
				}(i)
			}
			wg.Wait()

			if served != tc.wantServe {
				t.Fatalf("served=%d want=%d", served, tc.wantServe)
			}
			consumed := mm.GetConsumedMocks()
			consumedSet := make(map[string]bool, len(consumed))
			for _, st := range consumed {
				if st.Name != "" {
					consumedSet[st.Name] = true
				}
			}
			if len(consumedSet) == 0 {
				t.Fatalf("GetConsumedMocks returned 0 entries after %d served responses", served)
			}
			if tc.isWrite {
				if len(consumedSet) < tc.wantConsumed {
					t.Fatalf("GetConsumedMocks listed %d unique mocks, want >= %d", len(consumedSet), tc.wantConsumed)
				}
			} else {
				for rowBody := range servedRow {
					const prefix = `{"row":"`
					if strings.HasPrefix(rowBody, prefix) && strings.HasSuffix(rowBody, `"}`) {
						name := strings.TrimSuffix(strings.TrimPrefix(rowBody, prefix), `"}`)
						if !consumedSet[name] {
							t.Fatalf("served recording %q missing from GetConsumedMocks (len=%d)", name, len(consumedSet))
						}
					}
				}
			}
		})
	}
}
