package http

import (
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestIsArbitraryCalendarDatePair_LargeBody_NoTimeParseAlloc(t *testing.T) {
	pad := strings.Repeat("the same words. ", 18750) // ~300 KB
	rec := pad + "request 1 call 1"
	live := pad + "request 57 call 2"
	opts := dynamicval.Options{
		RecordedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		Now:        time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC),
	}

	// Verify true positive still works for real YYYY-MM-DD arbitrary dates.
	if !isArbitraryCalendarDatePair("2020-01-15", "2020-02-20", opts) {
		t.Fatalf("expected arbitrary YYYY-MM-DD date pair to return true")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const iters = 20
	for i := 0; i < iters; i++ {
		if isArbitraryCalendarDatePair(rec, live, opts) {
			t.Fatalf("300KB non-date text must return false")
		}
	}
	runtime.ReadMemStats(&after)
	bytesPerCall := (after.TotalAlloc - before.TotalAlloc) / iters
	t.Logf("[300KB isArbitraryCalendarDatePair x%d] allocPerCall=%.1f KiB", iters, float64(bytesPerCall)/1024)
	if bytesPerCall > 1024 {
		t.Errorf("300KB isArbitraryCalendarDatePair allocated %.1f KiB/call (want <= 1 KiB/call)", float64(bytesPerCall)/1024)
	}
}

func TestBodyHasLoginOrSTSContextFast_ExactAndLargeBodyFast(t *testing.T) {
	keywords := []string{
		"grant_type", "client_secret", "refresh_token", "access_token",
		"id_token", "password", "assertion", "webidentitytoken",
		"assumerole", "sessiontoken", "token", "secret", "credential",
		"nonce", "csrf", "request_id", "requestid", "trace_id", "traceid",
	}
	for _, kw := range keywords {
		if !bodyHasLoginOrSTSContextFast(`{"k":"` + strings.ToUpper(kw) + `"}`) {
			t.Fatalf("expected keyword %q (upper) to match", kw)
		}
		if !bodyHasLoginOrSTSContextFast("x" + kw + "x") {
			t.Fatalf("expected embedded keyword %q to match", kw)
		}
	}
	if bodyHasLoginOrSTSContextFast("csrf") {
		t.Fatalf("expected <5-byte body to return false (parity)")
	}
	pad := strings.Repeat("the same words. ", 125000) // ~2 MB
	body := `{"id":"4ad4c893-0f2f-489c-b272-d0e286192da0","text":"` + pad + `request 1 call 1"}`
	t0 := time.Now()
	const iters = 5
	for i := 0; i < iters; i++ {
		if bodyHasLoginOrSTSContextFast(body) {
			t.Fatalf("unexpected match on non-login 2MB body")
		}
	}
	perCall := time.Since(t0) / iters
	t.Logf("[2MB bodyHasLoginOrSTSContextFast x%d] perCall=%v", iters, perCall)
	if perCall > 10*time.Millisecond {
		t.Errorf("2MB bodyHasLoginOrSTSContextFast took %v/call (want <= 10ms/call)", perCall)
	}
}

func mkLargeBodyNoiseMock(name string, idx int, recUUID, bodyText string, concurrent bool) *models.Mock {
	ts := time.Date(2026, 12, 25, 17, 5, 58, idx*1000, time.UTC)
	body := fmt.Sprintf(`{"id":%q,"text":%q}`, recUUID, bodyText)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "POST",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "/events",
				Header: map[string]string{
					"Content-Type": "application/json",
					"Host":         "127.0.0.1:8097",
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"value":"%d"}`, idx),
			},
			ReqBodyNoise:     map[string][]string{"body.id": {}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:         idx,
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
			Concurrent: concurrent,
		},
	}
}

func TestStrictFitsFast_ReqBodyNoiseLargeBody_O1IndexedAndCached(t *testing.T) {
	const total = 40
	pad := strings.Repeat("the same words. ", 18750) // ~300 KiB
	pool := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		uid := fmt.Sprintf("4ad4c893-0f2f-489c-b272-d0e28619%04x", i+1)
		text := fmt.Sprintf("%srequest %d call 1", pad, i+1)
		pool = append(pool, mkLargeBodyNoiseMock(fmt.Sprintf("mock-%d", i), i, uid, text, true))
	}

	db := newBucketTestSharedDb(pool, nil, nil)
	n := strictNoise{}
	ix1 := buildDynamicPoolBucketIndex(1, "", pool, n)
	liveBody := fmt.Sprintf(`{"id":"dc869dae-4c4b-4975-b24b-fdd9e540ca25","text":"%srequest 25 call 1"}`, pad)
	in := mkHourlyPerfReq("POST", "http://127.0.0.1:8097/events", map[string]string{"Content-Type": "application/json"}, liveBody)
	live := liveDestination(context.Background(), in)

	vBefore := strictVisits.Load()
	fits, err := strictFitsFast(context.Background(), in, live, pool, db, n, ix1)
	vAfter := strictVisits.Load()
	if err != nil {
		t.Fatalf("strictFitsFast err: %v", err)
	}
	if len(fits) != 1 || fits[0].Name != "mock-24" {
		t.Fatalf("strictFitsFast fits=%v, want [mock-24]", fits)
	}
	visited := vAfter - vBefore
	t.Logf("[300KiB ReqBodyNoise pool=%d] strictFitsFast visited=%d", total, visited)
	if visited > 2 {
		t.Errorf("strictFitsFast visited %d candidates (want <= 2 via ReqBodyNoise print index)", visited)
	}

	// Rebuilding the bucket index on the same recordings must reuse cached
	// >64KiB masked prints rather than re-hashing 40 x 300KiB from scratch.
	ix2 := buildDynamicPoolBucketIndex(2, "", pool, n)
	in2 := mkHourlyPerfReq("POST", "http://127.0.0.1:8097/events", map[string]string{"Content-Type": "application/json"}, liveBody)
	t0 := time.Now()
	fits2, err := strictFitsFast(context.Background(), in2, live, pool, db, n, ix2)
	rebuildElapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("strictFitsFast rebuild err: %v", err)
	}
	if len(fits2) != 1 || fits2[0].Name != "mock-24" {
		t.Fatalf("strictFitsFast rebuild fits=%v, want [mock-24]", fits2)
	}
	t.Logf("[300KiB ReqBodyNoise rebuild pool=%d] elapsed=%v", total, rebuildElapsed)
	if rebuildElapsed > 250*time.Millisecond {
		t.Errorf("rebuilt ReqBodyNoise print index took %v (want <= 250ms via >64KiB print cache)", rebuildElapsed)
	}
}

type largeBodyOriginDb struct {
	*bucketTestSharedDb
	snap *integrations.OriginIndexSnapshot
}

func (d *largeBodyOriginDb) PrebuiltOriginIndex() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
	return d.snap, integrations.PrebuiltOriginIndexReady
}

func TestStrictDynamicVal_ConcurrentUnbeatableStop_PreservesViewIndexTieBreak(t *testing.T) {
	const total = 30
	pad := strings.Repeat("the same words. ", 4500) // ~72 KiB (>64 KiB)
	targetText := pad + "request 15 call 1"
	pool := make([]*models.Mock, 0, total)
	originB := integrations.NewOriginIndexBuilder()
	for i := 0; i < total; i++ {
		uid := fmt.Sprintf("9eb5ec60-08ef-49e8-9c97-eacfe3ef%04x", i+1)
		text := fmt.Sprintf("%srequest %d call 1", pad, i+1)
		// Place two tied equal-leaf best candidates at ViewIndex 14 and 22 so
		// early-stop must evaluate both tied candidates and pick the earlier
		// ViewIndex (mock-14) while skipping the remaining worse candidates.
		if i == 14 || i == 22 {
			text = targetText
		}
		m := mkLargeBodyNoiseMock(fmt.Sprintf("mock-%d", i), i, uid, text, true)
		pool = append(pool, m)
		originB.AddMock(m, m.Name)
	}

	db := &largeBodyOriginDb{
		bucketTestSharedDb: newBucketTestSharedDb(pool, nil, nil),
		snap:               originB.Freeze(),
	}
	h := &HTTP{Logger: zap.NewNop()}
	liveBody := fmt.Sprintf(`{"id":"f071af8d-3ae4-4b2a-986f-a6248c790149","text":%q}`, targetText)
	in := mkHourlyPerfReq("POST", "/events", map[string]string{
		"Content-Type": "application/json",
		"Host":         "127.0.0.1:8097",
	}, liveBody)
	live := liveDestination(context.Background(), in)
	n := strictNoise{}

	jBefore := StrictDynamicJudgedCount()
	served, _, _, err := h.strictDynamicValServeMode(context.Background(), in, live, pool, db.OwnedByOpenTest, db, n, false, nil, nil, false, nil)
	jAfter := StrictDynamicJudgedCount()
	if err != nil {
		t.Fatalf("strictDynamicValServeMode err: %v", err)
	}
	if served == nil || served.Name != "mock-14" {
		got := "<nil>"
		if served != nil {
			got = served.Name
		}
		t.Fatalf("strictDynamicValServeMode served=%s, want mock-14 (earlier ViewIndex among tied best)", got)
	}
	judged := jAfter - jBefore
	t.Logf("[Concurrent 30-cand unbeatable stop] served=%s judged=%d", served.Name, judged)
	if judged > 5 {
		t.Errorf("strictDynamicValServeMode judged %d candidates (want <= 5 via concurrent unbeatable stop)", judged)
	}
}

// TestQ17_LargeBodyQuickPaths_SeededRandom_OnVsOffParity verifies ON-vs-OFF
// parity for every large-body quick path (exactPrintCandidates ReqBodyNoise
// indexing, >64KiB print caching, >=32KiB strictFitsFast routing, child string
// diff fast path, concurrent unbeatable stop, and 2..16 large-body ELB unlock)
// across pools of 10, 80 (>64), and 270 (>256), in both open-test and
// between-tests states, covering singleton routes, new pod/host names,
// app-made keys, moved dates, one masked recording beside unmasked ones,
// never-recorded customers, concurrent ties, and escaped/unescaped strings.
func TestQ17_LargeBodyQuickPaths_SeededRandom_OnVsOffParity(t *testing.T) {
	defer testDisableLargeBodyFastPaths.Store(false)

	rng := rand.New(rand.NewSource(20261229))
	padLarge := strings.Repeat("the same words. ", 2400) // ~38 KiB (>32 KiB)
	padSmall := "short payload text "

	randUUID := func() string {
		return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
			rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0x0fff, rng.Uint32()&0x0fff, rng.Uint64()&0xffffffffffff)
	}

	clonePool := func(src []*models.Mock) []*models.Mock {
		out := make([]*models.Mock, len(src))
		for i, m := range src {
			cp := *m
			if m.Spec.HTTPReq != nil {
				rq := *m.Spec.HTTPReq
				cp.Spec.HTTPReq = &rq
			}
			if m.Spec.HTTPResp != nil {
				rs := *m.Spec.HTTPResp
				cp.Spec.HTTPResp = &rs
			}
			out[i] = &cp
		}
		return out
	}

	buildMixedPool := func(poolSize int, outside bool) []*models.Mock {
		ts := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		lifetime := models.LifetimePerTest
		isFiltered := true
		if outside {
			lifetime = models.LifetimeSession
			isFiltered = false
		}
		mkMock := func(name string, idx int, method, path, body string, noise map[string][]string, concurrent bool) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":      "HTTP_CLIENT",
						"operation": method,
					},
					HTTPReq: &models.HTTPReq{
						Method: models.Method(method),
						URL:    path,
						Header: map[string]string{
							"Content-Type": "application/json",
							"Host":         "127.0.0.1:8097",
						},
						Body: body,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       fmt.Sprintf(`{"mock":%q}`, name),
					},
					ReqBodyNoise:     noise,
					ReqTimestampMock: ts.Add(time.Duration(idx) * time.Millisecond),
					ResTimestampMock: ts.Add(time.Duration(idx)*time.Millisecond + time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{
					ID:         idx,
					IsFiltered: isFiltered,
					Lifetime:   lifetime,
					Concurrent: concurrent,
				},
			}
		}

		pool := make([]*models.Mock, 0, poolSize)
		// 0: Singleton shape recorded ONCE (GET with query/body or POST /singleton).
		pool = append(pool, mkMock("mock-singleton", 0, "POST", "/singleton",
			fmt.Sprintf(`{"pod":"pod-rec-1","customer":"cust-single","text":"%ssingleton"}`, padLarge), nil, false))
		// 1: Singleton GET read with moved date and pod name.
		pool = append(pool, mkMock("mock-read-single", 1, "GET", "/daily?day=2026-12-25",
			fmt.Sprintf(`{"pod":"pod-rec-1","day":"2026-12-25","text":"%sdaily"}`, padSmall), nil, false))
		// 2: One masked recording beside unmasked recordings (customer-masked-2).
		pool = append(pool, mkMock("mock-masked-one", 2, "POST", "/orders",
			fmt.Sprintf(`{"id":%q,"customer":"cust-masked-2","day":"2026-12-25","pod":"pod-rec-1","text":"%smasked order"}`, randUUID(), padLarge),
			map[string][]string{"body.id": {}}, true))
		// 3: Escaped JSON string recording (contains quotes and newlines).
		pool = append(pool, mkMock("mock-escaped", 3, "POST", "/events",
			fmt.Sprintf(`{"id":%q,"text":"%sline1\n\"quoted\" escaped"}`, randUUID(), padLarge),
			map[string][]string{"body.id": {}}, true))
		// 4 & 5: Two tied concurrent recordings with identical text and distinct ViewIndex.
		tiedText := padLarge + "tied concurrent payload"
		pool = append(pool, mkMock("mock-tied-a", 4, "POST", "/events",
			fmt.Sprintf(`{"id":%q,"text":%q}`, randUUID(), tiedText),
			map[string][]string{"body.id": {}}, true))
		pool = append(pool, mkMock("mock-tied-b", 5, "POST", "/events",
			fmt.Sprintf(`{"id":%q,"text":%q}`, randUUID(), tiedText),
			map[string][]string{"body.id": {}}, true))
		// Remaining entries: mix of unmasked /orders, large masked /events, and date-bearing calls.
		for i := len(pool); i < poolSize; i++ {
			switch i % 3 {
			case 0:
				pool = append(pool, mkMock(fmt.Sprintf("mock-ev-%d", i), i, "POST", "/events",
					fmt.Sprintf(`{"id":%q,"text":"%sevent %d"}`, randUUID(), padLarge, i),
					map[string][]string{"body.id": {}}, true))
			case 1:
				pool = append(pool, mkMock(fmt.Sprintf("mock-ord-%d", i), i, "POST", "/orders",
					fmt.Sprintf(`{"id":%q,"customer":"cust-1","day":"2026-12-25","pod":"pod-rec-1","text":"%sorder %d"}`, randUUID(), padSmall, i),
					nil, i%2 == 0))
			default:
				pool = append(pool, mkMock(fmt.Sprintf("mock-date-%d", i), i, "POST", "/reports",
					fmt.Sprintf(`{"nonce":%q,"day":"2026-12-25","host":"node-rec-1","text":"%sreport %d"}`, randUUID(), padLarge, i),
					map[string][]string{"body.nonce": {}}, true))
			}
		}
		return pool
	}

	type probeCall struct {
		label  string
		method string
		path   string
		body   string
	}
	makeProbes := func(poolSize int) []probeCall {
		tiedText := padLarge + "tied concurrent payload"
		probes := []probeCall{
			// 1. Singleton recorded once + new pod name in another field.
			{"singleton_new_pod", "POST", "/singleton", fmt.Sprintf(`{"pod":"pod-live-99","customer":"cust-single","text":"%ssingleton"}`, padLarge)},
			// 2. Singleton GET read + moved date + new pod name.
			{"read_moved_date_new_pod", "GET", "/daily?day=2026-12-26", fmt.Sprintf(`{"pod":"pod-live-99","day":"2026-12-26","text":"%sdaily"}`, padSmall)},
			// 3. One masked recording beside unmasked ones (new app-made UUID + moved date).
			{"one_masked_cust2", "POST", "/orders", fmt.Sprintf(`{"id":%q,"customer":"cust-masked-2","day":"2026-12-25","pod":"pod-rec-1","text":"%smasked order"}`, randUUID(), padLarge)},
			// 4. Never-recorded customer on /orders.
			{"never_recorded_cust", "POST", "/orders", fmt.Sprintf(`{"id":%q,"customer":"cust-never-999","day":"2026-12-25","pod":"pod-rec-1","text":"%sorder 7"}`, randUUID(), padSmall)},
			// 5. Concurrent equal-leaf tie on large masked /events (must pick mock-tied-a).
			{"concurrent_tie_large", "POST", "/events", fmt.Sprintf(`{"id":%q,"text":%q}`, randUUID(), tiedText)},
			// 6. Escaped string on large masked /events.
			{"escaped_string_large", "POST", "/events", fmt.Sprintf(`{"id":%q,"text":"%sline1\n\"quoted\" escaped"}`, randUUID(), padLarge)},
			// 7. Moved date + new host name + new app-made nonce on /reports.
			{"moved_date_new_host", "POST", "/reports", fmt.Sprintf(`{"nonce":%q,"day":"2026-12-26","host":"node-live-7","text":"%sreport 8"}`, randUUID(), padLarge)},
			// 8. Non-matching escaped diff on large /events.
			{"escaped_diff_large", "POST", "/events", fmt.Sprintf(`{"id":%q,"text":"%sline1\n\"different\" escaped"}`, randUUID(), padLarge)},
		}
		// Add 12 seeded random calls targeting random recordings or unseen bodies.
		for k := 0; k < 12; k++ {
			idx := 6 + rng.Intn(max(1, poolSize-6))
			switch rng.Intn(4) {
			case 0:
				probes = append(probes, probeCall{
					fmt.Sprintf("rand_ev_%d", k), "POST", "/events",
					fmt.Sprintf(`{"id":%q,"text":"%sevent %d"}`, randUUID(), padLarge, idx-(idx%3)),
				})
			case 1:
				probes = append(probes, probeCall{
					fmt.Sprintf("rand_ord_%d", k), "POST", "/orders",
					fmt.Sprintf(`{"id":%q,"customer":"cust-1","day":"2026-12-25","pod":"pod-live-%d","text":"%sorder %d"}`, randUUID(), k, padSmall, idx),
				})
			case 2:
				probes = append(probes, probeCall{
					fmt.Sprintf("rand_unseen_%d", k), "POST", "/events",
					fmt.Sprintf(`{"id":%q,"text":"%sunseen-rand-%d"}`, randUUID(), padLarge, k),
				})
			default:
				probes = append(probes, probeCall{
					fmt.Sprintf("rand_rep_%d", k), "POST", "/reports",
					fmt.Sprintf(`{"nonce":%q,"day":"2026-12-26","host":"node-rec-1","text":"%sreport %d"}`, randUUID(), padLarge, idx),
				})
			}
		}
		return probes
	}

	runMode := func(pool []*models.Mock, outside bool, probe probeCall, disableFast bool) (servedName string, usedCount int) {
		testDisableLargeBodyFastPaths.Store(disableFast)
		cp := clonePool(pool)
		originB := integrations.NewOriginIndexBuilder()
		for _, m := range cp {
			originB.AddMock(m, m.Name)
		}
		var sharedDb *bucketTestSharedDb
		var ownFn func(*models.Mock) bool
		if outside {
			sharedDb = newBucketTestSharedDb(nil, nil, cp)
			ownFn = nil
		} else {
			sharedDb = newBucketTestSharedDb(cp, nil, nil)
			ownFn = sharedDb.OwnedByOpenTest
		}
		db := &largeBodyOriginDb{
			bucketTestSharedDb: sharedDb,
			snap:               originB.Freeze(),
		}
		h := &HTTP{Logger: zap.NewNop()}
		in := mkHourlyPerfReq(probe.method, probe.path, map[string]string{
			"Content-Type": "application/json",
			"Host":         "127.0.0.1:8097",
		}, probe.body)
		ctx := context.Background()
		if ownFn != nil {
			ctx = context.WithValue(ctx, ownedKey{}, ownFn)
		} else {
			ctx = context.WithValue(ctx, ownedKey{}, func(*models.Mock) bool { return false })
		}
		served, _, _, err := h.strictServeKnown(ctx, in, cp, cp, db, strictNoise{}, false, false, false, true)
		if err != nil {
			t.Fatalf("strictServeKnown(disableFast=%v, %s) err: %v", disableFast, probe.label, err)
		}
		if served != nil {
			servedName = served.Name
		}
		sharedDb.mu.Lock()
		usedCount = len(sharedDb.consumed)
		sharedDb.mu.Unlock()
		return servedName, usedCount
	}

	for _, poolSize := range []int{10, 80, 270} {
		for _, outside := range []bool{false, true} {
			stateName := "open"
			if outside {
				stateName = "between"
			}
			t.Run(fmt.Sprintf("pool_%d_%s", poolSize, stateName), func(t *testing.T) {
				pool := buildMixedPool(poolSize, outside)
				probes := makeProbes(poolSize)
				for _, p := range probes {
					onName, onUsed := runMode(pool, outside, p, false)
					offName, offUsed := runMode(pool, outside, p, true)
					if onName != offName || onUsed != offUsed {
						t.Fatalf("[pool=%d %s probe=%s] ON=(served=%q used=%d) != OFF=(served=%q used=%d)",
							poolSize, stateName, p.label, onName, onUsed, offName, offUsed)
					}
				}
			})
		}
	}
}
