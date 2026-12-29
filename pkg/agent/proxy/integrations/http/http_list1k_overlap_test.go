package http_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_List1k_OverlappingPerTestArrayPayload_ExactBodyTextMatch reproduces
// the real http-list1k workload: 300 per-test recordings parked on disk
// (WindowKindActive=true, workerMocks=0) with overlapping test windows,
// carrying a JSON array ("tags":[1,2]), a 1 KB distinguishing "text" field,
// and a new random "id" UUID. Both body1k (no array) and list1k (with array,
// with or without body.id noise) must match their exact "text" recording
// 300/300 with zero cross-request swaps.
func TestHTTP_List1k_OverlappingPerTestArrayPayload_ExactBodyTextMatch(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	pad := strings.Repeat("the same words. ", 62)
	baseT := time.Date(2026, 12, 25, 17, 6, 44, 0, time.UTC)

	for _, tc := range []struct {
		name          string
		addTags       bool
		withReqNoise  bool
		withNoise     bool
		withMixedText bool
	}{
		{name: "body1k_control", addTags: false, withReqNoise: false, withNoise: true},
		{name: "list1k_no_noise", addTags: true, withReqNoise: false, withNoise: false},
		{name: "list1k_req_body_noise", addTags: true, withReqNoise: true, withNoise: false},
		{name: "list1k_mock_noise_body_id", addTags: true, withReqNoise: false, withNoise: true},
		{name: "list1k_mixed_body_id_and_text_noise", addTags: true, withReqNoise: false, withNoise: false, withMixedText: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			mocks := make([]*models.Mock, 0, 300)
			idx := 0
			for batch := 0; batch < 10; batch++ {
				for callNum := 1; callNum <= 3; callNum++ {
					for offset := 1; offset <= 10; offset++ {
						reqNum := batch*10 + offset
						idx++
						uid := fmt.Sprintf("0dff81b2-e4e8-4662-803e-%012d", idx)
						tags := ""
						if tc.addTags {
							tags = `,"tags":[1,2]`
						}
						body := fmt.Sprintf(`{"id":"%s","text":"%srequest %d call %d"%s}`, uid, pad, reqNum, callNum, tags)
						m := makeR5ProdMock(
							fmt.Sprintf("mock-%d", idx-1),
							http.MethodPost, "http://127.0.0.1:8097/events", "",
							body,
							fmt.Sprintf(`{"value":"%d"}`, 300+reqNum*10+callNum),
							baseT.Add(time.Duration(idx)*time.Millisecond),
							true,
						)
						if tc.withReqNoise {
							m.Spec.ReqBodyNoise = map[string][]string{"body.id": nil}
						}
						if tc.withNoise {
							m.Noise = []string{"body.id"}
						}
						if tc.withMixedText {
							// Mirror real list1k recording noise distribution:
							// ~200 mocks carry [body.id, body.text], ~90 carry
							// [body.id], and ~10 carry no noise marks.
							if idx%30 == 0 {
								m.Noise = nil
							} else if idx%3 == 0 {
								m.Noise = []string{"body.id"}
							} else {
								m.Noise = []string{"body.id", "body.text"}
							}
						}
						if err := disk.Add(m); err != nil {
							t.Fatal(err)
						}
						mocks = append(mocks, m)
					}
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatal(err)
			}
			disk.Finalize()

			// Mount disk-backed windowed residency with 0 worker/outside mocks,
			// mirroring real keploy test ("per-test mocks parked on disk (windowed)").
			pw, err := proxy.NewExactPoolWindow(disk, 32<<20, nil, false, time.Time{}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}

			wins := make([]models.TestWindow, 100)
			for i := 0; i < 100; i++ {
				wins[i] = models.TestWindow{
					TestCase: fmt.Sprintf("get-list1k-%d", i+1),
					Start:    baseT.Add(time.Duration(i*3) * time.Millisecond),
					End:      baseT.Add(time.Duration(i*3+35) * time.Millisecond),
				}
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows(wins)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
			mm.SetMocksWithWindow(nil, nil, baseT.Add(-time.Second), baseT.Add(10*time.Second))

			h := httpparser.New(zap.NewNop())
			right, other, missed := 0, 0, 0
			var firstWrong []string
			callIdx := 0
			// Replay all 100 overlapping tests in a single connected overlap
			// component (300 mocks >= 257, matching real list1k where all 100
			// tests overlap and enter tryHTTPShapeBucketLookup at match.go:2473).
			for batch := 0; batch < 10; batch++ {
				for offset := 1; offset <= 10; offset++ {
					reqNum := batch*10 + offset
					mm.ServeExactTest(fmt.Sprintf("get-list1k-%d", reqNum), mocks)
					for callNum := 1; callNum <= 3; callNum++ {
						callIdx++
						liveUID := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", callIdx)
						tags := ""
						if tc.addTags {
							tags = `,"tags":[1,2]`
						}
						liveBody := fmt.Sprintf(`{"id":"%s","text":"%srequest %d call %d"%s}`, liveUID, pad, reqNum, callNum, tags)
						want := fmt.Sprintf(`{"value":"%d"}`, 300+reqNum*10+callNum)
						code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/events", "", liveBody)
						if code != 200 {
							missed++
							if len(firstWrong) < 5 {
								firstWrong = append(firstWrong, fmt.Sprintf("MISS r%dc%d code=%d rb=%q", reqNum, callNum, code, rb))
							}
							continue
						}
						if rb == want {
							right++
						} else {
							other++
							if len(firstWrong) < 5 {
								firstWrong = append(firstWrong, fmt.Sprintf("OTHER r%dc%d want=%s got=%s mock=%s", reqNum, callNum, want, rb, mk))
							}
						}
					}
					mm.CloseActiveTestWindow()
				}
			}
			t.Logf("%s: right=%d other=%d missed=%d firstWrong=%v", tc.name, right, other, missed, firstWrong)
			if right != 300 || other != 0 || missed != 0 {
				t.Fatalf("%s: got right=%d other=%d missed=%d (want 300/0/0); firstWrong=%v", tc.name, right, other, missed, firstWrong)
			}
		})
	}
}

// TestHTTP_List1k_InOrderArrayDoesNotBypassOneDoorRanking verifies that a
// marked recording carrying an in-order JSON array ("tags":[1,2]) does not
// bypass strictDynamicValServeModeCore one-door ranking via
// strictArrayOrderUniqueFits and steal a call whose distinguishing "text"
// field matches an unmarked recording literally (only differing on "id").
func TestHTTP_List1k_InOrderArrayDoesNotBypassOneDoorRanking(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)
	pad := strings.Repeat("the same words. ", 62)
	baseT := time.Date(2026, 12, 25, 17, 6, 44, 0, time.UTC)

	for _, tc := range []struct {
		name string
		tags string
	}{
		{name: "body1k", tags: ""},
		{name: "list1k", tags: `,"tags":[1,2]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mMarked := makeR5ProdMock("mock-13", http.MethodPost, "http://127.0.0.1:8097/events", "",
				`{"id":"0dff81b2-e4e8-4662-803e-000000000013","text":"`+pad+`request 9 call 2"`+tc.tags+`}`,
				`{"value":"314"}`, baseT.Add(13*time.Millisecond), true)
			mMarked.Spec.ReqBodyNoise = map[string][]string{"body.id": nil, "body.text": nil}
			mMarked.TestModeInfo.Concurrent = true

			mLiteral := makeR5ProdMock("mock-19", http.MethodPost, "http://127.0.0.1:8097/events", "",
				`{"id":"0dff81b2-e4e8-4662-803e-000000000019","text":"`+pad+`request 10 call 2"`+tc.tags+`}`,
				`{"value":"318"}`, baseT.Add(19*time.Millisecond), true)
			mLiteral.TestModeInfo.Concurrent = true

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(nil, nil, baseT.Add(-time.Second), baseT.Add(10*time.Second))
			mm.ServeExactTest("get-list1k-3", []*models.Mock{mMarked, mLiteral})

			h := httpparser.New(zap.NewNop())
			liveBody := `{"id":"aaaaaaaa-bbbb-4ccc-8ddd-000000000010","text":"` + pad + `request 10 call 2"` + tc.tags + `}`
			code, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/events", "", liveBody)
			if code != http.StatusOK || rb != `{"value":"318"}` {
				t.Fatalf("%s: want 200 {\"value\":\"318\"} (mock-19), got code=%d mock=%s body=%s", tc.name, code, mk, rb)
			}
		})
	}
}
