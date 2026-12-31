package http_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_R8d_NewPodName_QuickRefusalFallsThroughToExistingPath verifies that
// when a live HTTP/1.1 call carries a new pod/host name (or daily/app-made key)
// in a non-ID field alongside a recorded customer/entity ID, neither the scalar
// ShapeBucketIndex nor the array route index hard-refuses on key miss; both
// fall through to the existing strict/dynamicval path and answer identically
// to the released version (and fast-path-bypassed matcher), both between tests and open.
func TestHTTP_R8d_NewPodName_QuickRefusalFallsThroughToExistingPath(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(func() {
		provenswitch.Unpin()
		httpparser.SetCompareBypassFastPathsForTest(false)
	})

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pause1 := base.Add(45 * time.Second)
	liveNow := base.Add(15 * time.Minute)
	const (
		recPod  = "orders-api-7f8b9c4d5-abc12"
		livePod = "orders-api-7f8b9c4d5-xyz99"
		numOut  = 300
	)
	mkUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-4444-4444-8444-%012x", prefix, i)
	}

	for _, openTest := range []bool{false, true} {
		stateName := "between"
		if openTest {
			stateName = "open"
		}

		numPauses, targetGap := 1, 1
		ownAt := base.Add(25 * time.Second)
		if openTest {
			numPauses, targetGap = 2, 2
			ownAt = base.Add(85 * time.Second)
		}

		t.Run("scalar_new_pod_name_"+stateName, func(t *testing.T) {
			const urlStr = "http://127.0.0.1:8097/v1/profile/lookup"
			build := func() *proxy.MockManager {
				outside := make([]*models.Mock, 0, numOut)
				for i := 1; i <= numOut; i++ {
					uid := mkUID("61000001", i)
					body := fmt.Sprintf(`{"customer_id":%q,"pod":%q,"kind":"profile"}`, uid, recPod)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("sc-pod-%03d", i), http.MethodPost, urlStr, "",
						body, fmt.Sprintf(`{"customer":%q}`, uid),
						pause1.Add(time.Duration(i)*10*time.Millisecond), false,
					))
				}
				var own []*models.Mock
				if openTest {
					own = []*models.Mock{makeR5ProdMock(
						"sc-own-0", http.MethodPost, urlStr, "",
						fmt.Sprintf(`{"customer_id":%q,"pod":%q,"kind":"profile"}`, mkUID("61000099", 1), recPod),
						`{"customer":"own"}`, ownAt, true,
					)}
				}
				return buildR5MultiPauseEnv(t, base, liveNow, numPauses, outside, own, targetGap, openTest)
			}

			targetUID := mkUID("61000001", 42)
			liveBody := fmt.Sprintf(`{"customer_id":%q,"pod":%q,"kind":"profile"}`, targetUID, livePod)
			wantBody := fmt.Sprintf(`{"customer":%q}`, targetUID)

			httpparser.SetCompareBypassFastPathsForTest(false)
			codeOn, mkOn, bodyOn := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(true)
			codeOff, mkOff, bodyOff := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(false)

			if codeOn != codeOff || bodyOn != bodyOff || mkOn != mkOff {
				t.Fatalf("scalar new pod name (%s): ON != OFF: on=(%d,%s,%q) off=(%d,%s,%q)",
					stateName, codeOn, mkOn, bodyOn, codeOff, mkOff, bodyOff)
			}
			if openTest && (codeOn != http.StatusOK || bodyOn != wantBody) {
				t.Fatalf("scalar new pod name (%s): got (%d,%q), want (200,%q)", stateName, codeOn, bodyOn, wantBody)
			}
		})

		t.Run("scalar_new_pod_in_arbitrary_field_"+stateName, func(t *testing.T) {
			const urlStr = "http://127.0.0.1:8097/v1/profile/origin"
			build := func() *proxy.MockManager {
				outside := make([]*models.Mock, 0, numOut)
				for i := 1; i <= numOut; i++ {
					uid := mkUID("62000001", i)
					body := fmt.Sprintf(`{"customer_id":%q,"origin":%q,"kind":"profile"}`, uid, recPod)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("sc-orig-%03d", i), http.MethodPost, urlStr, "",
						body, fmt.Sprintf(`{"customer":%q}`, uid),
						pause1.Add(time.Duration(i)*10*time.Millisecond), false,
					))
				}
				var own []*models.Mock
				if openTest {
					own = []*models.Mock{makeR5ProdMock(
						"sc-orig-own-0", http.MethodPost, urlStr, "",
						fmt.Sprintf(`{"customer_id":%q,"origin":%q,"kind":"profile"}`, mkUID("62000099", 1), recPod),
						`{"customer":"own"}`, ownAt, true,
					)}
				}
				return buildR5MultiPauseEnv(t, base, liveNow, numPauses, outside, own, targetGap, openTest)
			}

			targetUID := mkUID("62000001", 42)
			liveBody := fmt.Sprintf(`{"customer_id":%q,"origin":%q,"kind":"profile"}`, targetUID, livePod)
			wantBody := fmt.Sprintf(`{"customer":%q}`, targetUID)

			httpparser.SetCompareBypassFastPathsForTest(false)
			codeOn, mkOn, bodyOn := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(true)
			codeOff, mkOff, bodyOff := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(false)

			if codeOn != http.StatusOK || bodyOn != wantBody || codeOn != codeOff || bodyOn != bodyOff || mkOn != mkOff {
				t.Fatalf("scalar new pod arbitrary field (%s): on=(%d,%s,%q) off=(%d,%s,%q) want=(200,%q)",
					stateName, codeOn, mkOn, bodyOn, codeOff, mkOff, bodyOff, wantBody)
			}
		})

		t.Run("array_new_pod_name_"+stateName, func(t *testing.T) {
			const urlStr = "http://127.0.0.1:8097/v1/batch/lookup"
			build := func() *proxy.MockManager {
				outside := make([]*models.Mock, 0, numOut)
				for i := 1; i <= numOut; i++ {
					uid := mkUID("63000001", i)
					body := fmt.Sprintf(`{"customer_id":%q,"pod":%q,"items":["alpha","beta"]}`, uid, recPod)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("arr-pod-%03d", i), http.MethodPost, urlStr, "",
						body, fmt.Sprintf(`{"customer":%q}`, uid),
						pause1.Add(time.Duration(i)*10*time.Millisecond), false,
					))
				}
				var own []*models.Mock
				if openTest {
					own = []*models.Mock{makeR5ProdMock(
						"arr-pod-own-0", http.MethodPost, urlStr, "",
						fmt.Sprintf(`{"customer_id":%q,"pod":%q,"items":["alpha","beta"]}`, mkUID("63000099", 1), recPod),
						`{"customer":"own"}`, ownAt, true,
					)}
				}
				return buildR5MultiPauseEnv(t, base, liveNow, numPauses, outside, own, targetGap, openTest)
			}

			targetUID := mkUID("63000001", 42)
			liveBody := fmt.Sprintf(`{"customer_id":%q,"pod":%q,"items":["alpha","beta"]}`, targetUID, livePod)
			wantBody := fmt.Sprintf(`{"customer":%q}`, targetUID)

			httpparser.SetCompareBypassFastPathsForTest(false)
			codeOn, mkOn, bodyOn := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(true)
			codeOff, mkOff, bodyOff := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(false)

			if codeOn != codeOff || bodyOn != bodyOff || mkOn != mkOff {
				t.Fatalf("array new pod name (%s): ON != OFF: on=(%d,%s,%q) off=(%d,%s,%q)",
					stateName, codeOn, mkOn, bodyOn, codeOff, mkOff, bodyOff)
			}
			if openTest && (codeOn != http.StatusOK || bodyOn != wantBody) {
				t.Fatalf("array new pod name (%s): got (%d,%q), want (200,%q)", stateName, codeOn, bodyOn, wantBody)
			}
		})

		t.Run("array_new_daily_key_"+stateName, func(t *testing.T) {
			const urlStr = "http://127.0.0.1:8097/v1/batch/daily"
			build := func() *proxy.MockManager {
				outside := make([]*models.Mock, 0, numOut)
				for i := 1; i <= numOut; i++ {
					uid := mkUID("64000001", i)
					body := fmt.Sprintf(`{"customer_id":%q,"cache_key":"daily-2026-12-28","items":["x","y"]}`, uid)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("arr-day-%03d", i), http.MethodPost, urlStr, "",
						body, fmt.Sprintf(`{"customer":%q}`, uid),
						pause1.Add(time.Duration(i)*10*time.Millisecond), false,
					))
				}
				var own []*models.Mock
				if openTest {
					own = []*models.Mock{makeR5ProdMock(
						"arr-day-own-0", http.MethodPost, urlStr, "",
						fmt.Sprintf(`{"customer_id":%q,"cache_key":"daily-2026-12-28","items":["x","y"]}`, mkUID("64000099", 1)),
						`{"customer":"own"}`, ownAt, true,
					)}
				}
				return buildR5MultiPauseEnv(t, base, liveNow, numPauses, outside, own, targetGap, openTest)
			}

			targetUID := mkUID("64000001", 42)
			liveBody := fmt.Sprintf(`{"customer_id":%q,"cache_key":"daily-2026-12-29","items":["x","y"]}`, targetUID)
			wantBody := fmt.Sprintf(`{"customer":%q}`, targetUID)

			httpparser.SetCompareBypassFastPathsForTest(false)
			codeOn, mkOn, bodyOn := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(true)
			codeOff, mkOff, bodyOff := sendR5HTTP(t, httpparser.New(zap.NewNop()), build(), http.MethodPost, urlStr, "", liveBody)
			httpparser.SetCompareBypassFastPathsForTest(false)

			if codeOn != http.StatusOK || bodyOn != wantBody || codeOn != codeOff || bodyOn != bodyOff || mkOn != mkOff {
				t.Fatalf("array new daily key (%s): on=(%d,%s,%q) off=(%d,%s,%q) want=(200,%q)",
					stateName, codeOn, mkOn, bodyOn, codeOff, mkOff, bodyOff, wantBody)
			}
		})
	}
}

// TestHTTP_R8d_TwentyUnmaskedPlusOneMasked_NeverFalseRefuses verifies that
// with 20 (and 300, exercising the >256 bucket/array index) unmasked writes of
// customer 1 plus 1 masked write of customer 2, customer 2's call is confirmed
// across memory and disk, between tests and open, plain field and multi-item
// list.
func TestHTTP_R8d_TwentyUnmaskedPlusOneMasked_NeverFalseRefuses(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pause1 := base.Add(45 * time.Second)
	liveNow := base.Add(15 * time.Minute)
	const (
		cust1 = "11111111-4444-4444-8444-000000000001"
		cust2 = "22222222-4444-4444-8444-000000000002"
	)

	for _, unmaskedCount := range []int{20, 300} {
		for _, useDisk := range []bool{false, true} {
			storeName := "mem"
			if useDisk {
				storeName = "disk"
			}
			for _, openTest := range []bool{false, true} {
				stateName := "between"
				if openTest {
					stateName = "open"
				}
				for _, isList := range []bool{false, true} {
					shapeName := "plain"
					if isList {
						shapeName = "list"
					}
					name := fmt.Sprintf("n%d_%s_%s_%s", unmaskedCount, storeName, shapeName, stateName)
					t.Run(name, func(t *testing.T) {
						urlStr := "http://127.0.0.1:8097/v1/masked/write-" + shapeName
						mkBody := func(cid string, seq int) string {
							if isList {
								return fmt.Sprintf(`{"ids":[%q,"item"],"seq":%d,"kind":"order"}`, cid, seq)
							}
							return fmt.Sprintf(`{"customer_id":%q,"seq":%d,"kind":"order"}`, cid, seq)
						}
						outside := make([]*models.Mock, 0, unmaskedCount+1)
						for i := 1; i <= unmaskedCount; i++ {
							outside = append(outside, makeR5ProdMock(
								fmt.Sprintf("c1-%03d", i), http.MethodPost, urlStr, "",
								mkBody(cust1, i), `{"ok":true,"cust":"c1"}`,
								pause1.Add(time.Duration(i)*10*time.Millisecond), false,
							))
						}
						maskedC2 := makeR5ProdMock(
							"c2-masked", http.MethodPost, urlStr, "",
							mkBody(cust2, 99), `{"ok":true,"cust":"c2"}`,
							pause1.Add(5*time.Second), false,
						)
						maskedC2.Spec.ReqBodyNoise = map[string][]string{"body.seq": nil}
						outside = append(outside, maskedC2)

						var own []*models.Mock
						if openTest {
							own = []*models.Mock{makeR5ProdMock(
								"own-c1", http.MethodPost, urlStr, "",
								mkBody(cust1, 1000), `{"ok":true,"cust":"own"}`,
								base.Add(25*time.Second), true,
							)}
						}

						var mm *proxy.MockManager
						if useDisk {
							mm = buildR5MultiPauseEnv(t, base, liveNow, 1, outside, own, 1, openTest)
						} else {
							mm = proxy.NewMockManager(nil, nil, zap.NewNop())
							t.Cleanup(mm.Close)
							mm.SetExactMatching(true)
							mm.SeedStartupCutoff(base.Add(20 * time.Second))
							wins := []models.TestWindow{{
								TestCase: "tc-1",
								Start:    base.Add(20 * time.Second),
								End:      base.Add(40 * time.Second),
							}}
							mm.SeedRecordedWindows(wins)
							mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
							mm.SetMocksWithWindow(own, outside, models.BaseTime, base.Add(180*time.Second))
							poolNames := make([]string, 0, len(outside))
							for _, om := range outside {
								poolNames = append(poolNames, om.Name)
							}
							mm.ServeExactWorker(poolNames)
							if openTest {
								mm.ServeExactTest("tc-1", own)
							} else {
								mm.ServeExactTest("tc-1", nil)
								mm.CloseActiveTestWindow()
								mm.ServeExactPool("gap-1", poolNames)
							}
						}

						h := httpparser.New(zap.NewNop())
						code, _, respBody := sendR5HTTP(t, h, mm, http.MethodPost, urlStr, "", mkBody(cust2, 777))
						if code != http.StatusOK || respBody != `{"ok":true,"cust":"c2"}` {
							t.Fatalf("20+1 masked (%s): got (%d, %q), want (200, {\"ok\":true,\"cust\":\"c2\"})", name, code, respBody)
						}
					})
				}
			}
		}
	}
}
