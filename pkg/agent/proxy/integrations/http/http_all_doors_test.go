package http_test

import (
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_R8d_AllDoors_RandomFastEqualsFull is the differential seeded random
// differential parity test comparing HTTP/1.1 quick paths ON
// (bypass=false) against OFF (bypass=true) across EVERY door added in this
// branch:
//   - scalar reads (GET query + POST lookup), scalar bare-receipt writes,
//   - array lookups (ordered & reordered JSON lists), array writes,
//   - between-tests background AND open-test states,
//   - pool sizes >64 (80) AND >256 (300) on disk,
//   - mix containing: a shape recorded ONCE, a new pod/host name, an app-made
//     key (daily key / request_id), a moved calendar date, one noise-marked
//     recording, and a never-recorded customer UUID.
//
// For every call in the seeded sequence, ON and OFF must produce the EXACT
// same HTTP status, response body, served mock name, and used-recording set.
func TestHTTP_R8d_AllDoors_RandomFastEqualsFull(t *testing.T) {
	provenswitch.Pin(false)
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		provenswitch.Unpin()
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetCompareBypassFastPathsForTest(false)
	})

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	const (
		recDay   = "2026-12-28"
		liveDay  = "2026-12-29"
		recPod   = "orders-api-7f8b9c4d5-abc12"
		livePod  = "orders-api-7f8b9c4d5-xyz99"
		recHost  = "http://127.0.0.1:8097"
		oncePath = "/v1/q17/once"
	)
	mkUID := func(prefix string, i int) string {
		return fmt.Sprintf("%s-4444-4444-8444-%012x", prefix, i)
	}

	type q17Call struct {
		label  string
		method string
		url    string
		body   string
	}

	buildEnvAndCalls := func(t *testing.T, seed int64, poolSize int, openTest bool) (*proxy.MockManager, []string, []q17Call) {
		t.Helper()
		rng := rand.New(rand.NewSource(seed))
		outside := make([]*models.Mock, 0, poolSize*4+16)
		allNames := make([]string, 0, poolSize*4+32)

		addOut := func(m *models.Mock) {
			outside = append(outside, m)
			allNames = append(allNames, m.Name)
		}

		// Door 1: Scalar GET read (>64 or >256) with dated param + 1 masked row.
		pause1 := base.Add(45 * time.Second)
		scGetMarked := makeR5ProdMock(
			"sc-get-marked", http.MethodGet,
			fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s&nonce=%s", recHost, mkUID("71000090", 1), recDay, mkUID("aaaaaaaa", 1)), "", "",
			`{"door":"get","marked":true}`,
			pause1.Add(1*time.Millisecond), false,
		)
		scGetMarked.Spec.ReqBodyNoise = map[string][]string{"url.query.nonce": nil}
		addOut(scGetMarked)
		for i := 1; i <= poolSize; i++ {
			uid := mkUID("71000001", i)
			addOut(makeR5ProdMock(
				fmt.Sprintf("sc-get-%03d", i), http.MethodGet,
				fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s", recHost, uid, recDay), "", "",
				fmt.Sprintf(`{"door":"get","id":%q}`, uid),
				pause1.Add(time.Duration(i+1)*2*time.Millisecond), false,
			))
		}

		// Door 2: Scalar POST lookup with pod name + customer ID (>64 or >256).
		for i := 1; i <= poolSize; i++ {
			uid := mkUID("72000001", i)
			addOut(makeR5ProdMock(
				fmt.Sprintf("sc-lkp-%03d", i), http.MethodPost,
				recHost+"/v1/q17/profile/lookup", "",
				fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, uid, recPod, recDay),
				fmt.Sprintf(`{"door":"sc-lkp","id":%q}`, uid),
				pause1.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}

		// Door 3: Scalar POST bare-receipt write (>64 or >256) with 1 masked row.
		for i := 1; i <= poolSize; i++ {
			uid := mkUID("73000001", i)
			addOut(makeR5ProdMock(
				fmt.Sprintf("sc-wr-%03d", i), http.MethodPost,
				recHost+"/v1/q17/events", "",
				fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit"}`, uid, recDay),
				`{"ok":true}`,
				pause1.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}
		scWrMarked := makeR5ProdMock(
			"sc-wr-marked", http.MethodPost,
			recHost+"/v1/q17/events", "",
			fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit","seq":10}`, mkUID("73000090", 1), recDay),
			`{"ok":true,"marked":"wr"}`,
			pause1.Add(6*time.Second), false,
		)
		scWrMarked.Spec.ReqBodyNoise = map[string][]string{"body.seq": nil}
		addOut(scWrMarked)

		// Door 4: Array POST lookup with pod + daily key + list (>64 or >256) + 1 masked row.
		for i := 1; i <= poolSize; i++ {
			uid := mkUID("74000001", i)
			addOut(makeR5ProdMock(
				fmt.Sprintf("arr-lkp-%03d", i), http.MethodPost,
				recHost+"/v1/q17/batch/lookup", "",
				fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, uid, recPod, recDay),
				fmt.Sprintf(`{"door":"arr-lkp","id":%q}`, uid),
				pause1.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}
		arrMarked := makeR5ProdMock(
			"arr-lkp-marked", http.MethodPost,
			recHost+"/v1/q17/batch/lookup", "",
			fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["m1","m2"],"seq":7}`, mkUID("74000090", 1), recPod, recDay),
			`{"door":"arr-lkp","marked":true}`,
			pause1.Add(7*time.Second), false,
		)
		arrMarked.Spec.ReqBodyNoise = map[string][]string{"body.seq": nil}
		addOut(arrMarked)

		// Door 5: Array POST write (>64 or >256).
		for i := 1; i <= poolSize; i++ {
			uid := mkUID("75000001", i)
			addOut(makeR5ProdMock(
				fmt.Sprintf("arr-wr-%03d", i), http.MethodPost,
				recHost+"/v1/q17/batch/save", "",
				fmt.Sprintf(`{"ids":[%q,"extra"],"day":%q,"kind":"save"}`, uid, recDay),
				`{"saved":true}`,
				pause1.Add(time.Duration(i)*2*time.Millisecond), false,
			))
		}

		// Shape recorded ONCE (both scalar GET and array POST).
		addOut(makeR5ProdMock(
			"once-get-0", http.MethodGet,
			fmt.Sprintf("%s%s?id=%s", recHost, oncePath, mkUID("76000001", 1)), "", "",
			`{"once":"get"}`, pause1.Add(8*time.Second), false,
		))
		addOut(makeR5ProdMock(
			"once-arr-0", http.MethodPost,
			recHost+oncePath+"/arr", "",
			fmt.Sprintf(`{"customer_id":%q,"items":["only","one"]}`, mkUID("76000002", 1)),
			`{"once":"arr"}`, pause1.Add(9*time.Second), false,
		))

		var own []*models.Mock
		numPauses, targetGap := 1, 1
		if openTest {
			numPauses, targetGap = 2, 2
			tOwn := base.Add(85 * time.Second)
			for j := 1; j <= 3; j++ {
				m1 := makeR5ProdMock(
					fmt.Sprintf("own-sc-%d", j), http.MethodPost,
					recHost+"/v1/q17/profile/lookup", "",
					fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("79000001", j), recPod, recDay),
					fmt.Sprintf(`{"door":"own-sc","j":%d}`, j), tOwn.Add(time.Duration(j)*time.Millisecond), true,
				)
				m2 := makeR5ProdMock(
					fmt.Sprintf("own-arr-%d", j), http.MethodPost,
					recHost+"/v1/q17/batch/lookup", "",
					fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, mkUID("79000002", j), recPod, recDay),
					fmt.Sprintf(`{"door":"own-arr","j":%d}`, j), tOwn.Add(time.Duration(j+10)*time.Millisecond), true,
				)
				own = append(own, m1, m2)
				allNames = append(allNames, m1.Name, m2.Name)
			}
		}

		mm := buildR5MultiPauseEnv(t, base, liveNow, numPauses, outside, own, targetGap, openTest)

		// Build deterministic shuffled call mix hitting every door and edge case.
		g1 := 1 + rng.Intn(poolSize)
		g2 := 1 + rng.Intn(poolSize)
		calls := []q17Call{
			// Recorded scalar GET (exact + moved date + masked + never-recorded).
			{label: "sc_get_exact", method: http.MethodGet, url: fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s", recHost, mkUID("71000001", g1), recDay)},
			{label: "sc_get_moved_date", method: http.MethodGet, url: fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s", recHost, mkUID("71000001", g2), liveDay)},
			{label: "sc_get_marked", method: http.MethodGet, url: fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s&nonce=%s", recHost, mkUID("71000090", 1), recDay, mkUID("bbbbbbbb", 2))},
			{label: "sc_get_never_rec", method: http.MethodGet, url: fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s", recHost, mkUID("99000001", 1), liveDay)},

			// Scalar POST lookup: recorded, new pod name, moved date, never-recorded.
			{label: "sc_lkp_exact", method: http.MethodPost, url: recHost + "/v1/q17/profile/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("72000001", 1+rng.Intn(poolSize)), recPod, recDay)},
			{label: "sc_lkp_new_pod", method: http.MethodPost, url: recHost + "/v1/q17/profile/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("72000001", 1+rng.Intn(poolSize)), livePod, recDay)},
			{label: "sc_lkp_moved_date", method: http.MethodPost, url: recHost + "/v1/q17/profile/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("72000001", 1+rng.Intn(poolSize)), recPod, liveDay)},
			{label: "sc_lkp_never_rec", method: http.MethodPost, url: recHost + "/v1/q17/profile/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("99000002", 1), recPod, liveDay)},

			// Scalar POST write: recorded, moved date, masked, never-recorded.
			{label: "sc_wr_exact", method: http.MethodPost, url: recHost + "/v1/q17/events", body: fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit"}`, mkUID("73000001", 1+rng.Intn(poolSize)), recDay)},
			{label: "sc_wr_moved_date", method: http.MethodPost, url: recHost + "/v1/q17/events", body: fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit"}`, mkUID("73000001", 1+rng.Intn(poolSize)), liveDay)},
			{label: "sc_wr_marked", method: http.MethodPost, url: recHost + "/v1/q17/events", body: fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit","seq":555}`, mkUID("73000090", 1), recDay)},
			{label: "sc_wr_never_rec", method: http.MethodPost, url: recHost + "/v1/q17/events", body: fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit"}`, mkUID("99000003", 1), liveDay)},

			// Array POST lookup: recorded, reordered list, new pod name, app-made daily key, masked, never-recorded.
			{label: "arr_lkp_exact", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, mkUID("74000001", 1+rng.Intn(poolSize)), recPod, recDay)},
			{label: "arr_lkp_reordered", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["b","a"]}`, mkUID("74000001", 1+rng.Intn(poolSize)), recPod, recDay)},
			{label: "arr_lkp_new_pod", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, mkUID("74000001", 1+rng.Intn(poolSize)), livePod, recDay)},
			{label: "arr_lkp_daily_key", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, mkUID("74000001", 1+rng.Intn(poolSize)), recPod, liveDay)},
			{label: "arr_lkp_marked", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["m1","m2"],"seq":888}`, mkUID("74000090", 1), recPod, recDay)},
			{label: "arr_lkp_never_rec", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, mkUID("99000004", 1), recPod, liveDay)},

			// Array POST write: recorded, reordered list, never-recorded.
			{label: "arr_wr_exact", method: http.MethodPost, url: recHost + "/v1/q17/batch/save", body: fmt.Sprintf(`{"ids":[%q,"extra"],"day":%q,"kind":"save"}`, mkUID("75000001", 1+rng.Intn(poolSize)), recDay)},
			{label: "arr_wr_reordered", method: http.MethodPost, url: recHost + "/v1/q17/batch/save", body: fmt.Sprintf(`{"ids":["extra",%q],"day":%q,"kind":"save"}`, mkUID("75000001", 1+rng.Intn(poolSize)), recDay)},
			{label: "arr_wr_never_rec", method: http.MethodPost, url: recHost + "/v1/q17/batch/save", body: fmt.Sprintf(`{"ids":[%q,"extra"],"day":%q,"kind":"save"}`, mkUID("99000005", 1), liveDay)},

			// Shapes recorded ONCE.
			{label: "once_get_hit", method: http.MethodGet, url: fmt.Sprintf("%s%s?id=%s", recHost, oncePath, mkUID("76000001", 1))},
			{label: "once_get_miss", method: http.MethodGet, url: fmt.Sprintf("%s%s?id=%s", recHost, oncePath, mkUID("99000006", 1))},
			{label: "once_arr_hit", method: http.MethodPost, url: recHost + oncePath + "/arr", body: fmt.Sprintf(`{"customer_id":%q,"items":["one","only"]}`, mkUID("76000002", 1))},
			{label: "once_arr_miss", method: http.MethodPost, url: recHost + oncePath + "/arr", body: fmt.Sprintf(`{"customer_id":%q,"items":["one","only"]}`, mkUID("99000007", 1))},
		}
		if openTest {
			calls = append(calls,
				q17Call{label: "open_own_sc", method: http.MethodPost, url: recHost + "/v1/q17/profile/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("79000001", 2), recPod, recDay)},
				q17Call{label: "open_own_arr", method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":["a","b"]}`, mkUID("79000002", 2), recPod, recDay)},
			)
		}
		// Add seeded random extra draws across all doors.
		for k := 0; k < 20; k++ {
			idx := 1 + rng.Intn(poolSize)
			switch rng.Intn(5) {
			case 0:
				calls = append(calls, q17Call{label: fmt.Sprintf("rnd_get_%d", k), method: http.MethodGet, url: fmt.Sprintf("%s/v1/q17/item?id=%s&day=%s", recHost, mkUID("71000001", idx), recDay)})
			case 1:
				pod := recPod
				if rng.Intn(2) == 0 {
					pod = livePod
				}
				calls = append(calls, q17Call{label: fmt.Sprintf("rnd_sclkp_%d", k), method: http.MethodPost, url: recHost + "/v1/q17/profile/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"day":%q}`, mkUID("72000001", idx), pod, recDay)})
			case 2:
				calls = append(calls, q17Call{label: fmt.Sprintf("rnd_scwr_%d", k), method: http.MethodPost, url: recHost + "/v1/q17/events", body: fmt.Sprintf(`{"customer_id":%q,"day":%q,"kind":"audit"}`, mkUID("73000001", idx), recDay)})
			case 3:
				items := `["a","b"]`
				if rng.Intn(2) == 0 {
					items = `["b","a"]`
				}
				pod := recPod
				if rng.Intn(3) == 0 {
					pod = livePod
				}
				calls = append(calls, q17Call{label: fmt.Sprintf("rnd_arrlkp_%d", k), method: http.MethodPost, url: recHost + "/v1/q17/batch/lookup", body: fmt.Sprintf(`{"customer_id":%q,"pod":%q,"cache_key":"daily-%s","items":%s}`, mkUID("74000001", idx), pod, recDay, items)})
			case 4:
				calls = append(calls, q17Call{label: fmt.Sprintf("rnd_arrwr_%d", k), method: http.MethodPost, url: recHost + "/v1/q17/batch/save", body: fmt.Sprintf(`{"ids":[%q,"extra"],"day":%q,"kind":"save"}`, mkUID("75000001", idx), recDay)})
			}
		}
		rng.Shuffle(len(calls), func(i, j int) { calls[i], calls[j] = calls[j], calls[i] })
		sort.Strings(allNames)
		return mm, allNames, calls
	}

	usedSet := func(mm *proxy.MockManager, names []string) map[string]bool {
		out := make(map[string]bool)
		for _, n := range names {
			if integrations.IsRecordingUsed(mm, &models.Mock{Name: n}) {
				out[n] = true
			}
		}
		return out
	}

	for _, poolSize := range []int{80, 300} {
		for _, openTest := range []bool{false, true} {
			state := "between"
			if openTest {
				state = "open"
			}
			subName := fmt.Sprintf("pool%d_%s", poolSize, state)
			t.Run(subName, func(t *testing.T) {
				seed := int64(20261229*1000 + poolSize)
				if openTest {
					seed += 17
				}
				mmOn, namesOn, calls := buildEnvAndCalls(t, seed, poolSize, openTest)
				mmOff, namesOff, _ := buildEnvAndCalls(t, seed, poolSize, openTest)
				hOn := httpparser.New(zap.NewNop())
				hOff := httpparser.New(zap.NewNop())

				// Allowed ON-vs-OFF difference: ONLY a refusal where the released version
				// also refuses (none expected here unless explicitly named).
				allowed31323Refusals := map[string]bool{}

				for i, c := range calls {
					httpparser.SetCompareBypassFastPathsForTest(false)
					codeOn, mkOn, bodyOn := sendR5HTTP(t, hOn, mmOn, c.method, c.url, "", c.body)

					httpparser.SetCompareBypassFastPathsForTest(true)
					codeOff, mkOff, bodyOff := sendR5HTTP(t, hOff, mmOff, c.method, c.url, "", c.body)

					httpparser.SetCompareBypassFastPathsForTest(false)

					if codeOn != codeOff || bodyOn != bodyOff || mkOn != mkOff {
						if codeOn == http.StatusBadGateway && allowed31323Refusals[c.label] {
							continue
						}
						t.Fatalf("%s step %d (%s): ON=(%d, mock=%q, body=%q) != OFF=(%d, mock=%q, body=%q)",
							subName, i, c.label, codeOn, mkOn, bodyOn, codeOff, mkOff, bodyOff)
					}
				}

				uOn := usedSet(mmOn, namesOn)
				uOff := usedSet(mmOff, namesOff)
				if len(uOn) != len(uOff) {
					var onlyOn, onlyOff []string
					for k := range uOn {
						if !uOff[k] {
							onlyOn = append(onlyOn, k)
						}
					}
					for k := range uOff {
						if !uOn[k] {
							onlyOff = append(onlyOff, k)
						}
					}
					t.Fatalf("%s used-set size mismatch: ON=%d OFF=%d onlyOn=%v onlyOff=%v", subName, len(uOn), len(uOff), onlyOn, onlyOff)
				}
				for k := range uOn {
					if !uOff[k] {
						t.Fatalf("%s mock %q used in ON but not in OFF", subName, k)
					}
				}
			})
		}
	}
}
