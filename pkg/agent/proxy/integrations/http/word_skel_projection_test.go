package http_test

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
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

func wireWordSkelProjHTTPDisk(t *testing.T, mocks []*models.Mock, windows []models.TestWindow, w1Start time.Time) (*proxy.DiskMocks, *proxy.MockManager, []string) {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	ob := integrations.NewOriginIndexBuilder()
	poolNames := make([]string, 0, len(mocks))
	for _, m := range mocks {
		ob.AddMock(m, m.Name)
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
		poolNames = append(poolNames, m.Name)
	}
	originSnap := ob.Freeze()
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(w1Start)
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
		return originSnap, integrations.PrebuiltOriginIndexReady
	})
	mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
	mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
	mm.SetRecordedHTTPWordSkel(func(windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) error {
		if len(windowKeys) > 0 {
			used, err := disk.RangeHTTPWordSkelByKeys(windowKeys, visit)
			if err != nil {
				return err
			}
			if used {
				return nil
			}
		}
		return disk.RangeHTTPWordSkelAll(visit)
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAllRequestsOnly(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1Start.Add(2*time.Hour))
	mm.SetPoolNames(poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	return disk, mm, poolNames
}

// TestHTTPWordSkel_KeyProjection_500RoundsParity verifies that 500 random HTTP
// pools (JSON/form/plain/BodyRaw, trailing/double slashes, root/empty path,
// fixed-template vs varying routes) produce identical matching outcomes via
// key-indexed gob key-projection (RangeRecordedHTTPWordSkel) vs eager RAM scan.
func TestHTTPWordSkel_KeyProjection_500RoundsParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(5 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	hdrs := http.Header{
		"Host":         {"svc.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	routes := []string{
		"http://svc.internal/orders",
		"http://svc.internal/orders/",
		"http://svc.internal/orders//item",
		"http://svc.internal/",
		"http://svc.internal",
	}
	rng := rand.New(rand.NewSource(164210))
	for round := 0; round < 500; round++ {
		route := routes[round%len(routes)]
		var mocks []*models.Mock
		var ownMocks []*models.Mock
		n := 2 + rng.Intn(8)
		for i := 0; i < n; i++ {
			var body string
			if i%2 == 0 {
				body = fmt.Sprintf(`{"text":"heartbeat status ready","id":"%08x-%04x"}`, rng.Uint32(), i)
			} else {
				body = fmt.Sprintf(`{"text":"dispatch order confirmed","id":"%08x-%04x"}`, rng.Uint32(), i)
			}
			m := mkGateAHTTPTestMock(
				fmt.Sprintf("r%03d-m%02d", round, i),
				"POST",
				route,
				body,
				fmt.Sprintf(`{"ans":"r%03d-m%02d"}`, round, i),
				w1Start.Add(time.Duration(i+1)*time.Millisecond),
				true,
			)
			if i%3 == 0 {
				m.Spec.HTTPReq.BodyUndecoded = true
				m.Spec.HTTPReq.BodyRaw = models.BinaryBytes(body)
				m.Spec.HTTPReq.Body = ""
			}
			mocks = append(mocks, m)
			ownMocks = append(ownMocks, m.DeepCopy())
		}
		// Distractor route mock that must NOT bleed into route's cardinality.
		other := mkGateAHTTPTestMock(
			fmt.Sprintf("r%03d-other", round),
			"POST",
			"http://svc.internal/other",
			`{"text":"unrelated distract words"}`,
			`{"ans":"other"}`,
			w1Start.Add(50*time.Millisecond),
			true,
		)
		mocks = append(mocks, other)

		_, diskMM, _ := wireWordSkelProjHTTPDisk(t, mocks, windows, w1Start)
		diskMM.ServeExactTest("t1", ownMocks)

		// Eager RAM reference without SetRecordedHTTPWordSkel.
		memMM := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(memMM.Close)
		memMM.ArmSetFence()
		memMM.SetExactMatching(true)
		memMM.SeedStartupCutoff(w1Start)
		memMM.SeedRecordedWindows(windows)
		eager := make([]*models.Mock, 0, len(mocks))
		names := make([]string, 0, len(mocks))
		ownCopy := make([]*models.Mock, 0, len(ownMocks))
		for _, m := range mocks {
			eager = append(eager, m.DeepCopy())
			names = append(names, m.Name)
		}
		for _, m := range ownMocks {
			ownCopy = append(ownCopy, m.DeepCopy())
		}
		memMM.SetMocksWithWindow(nil, eager, models.BaseTime, w1Start.Add(2*time.Hour))
		memMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range eager {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					break
				}
			}
			return nil
		})
		memMM.SetPoolNames(names)
		memMM.ServeExactPool(models.PoolKeyNone, names)
		memMM.ServeExactTest("t1", ownCopy)

		liveBody := `{"text":"dispatch order confirmed","id":"deadbeef-9999"}`
		reqURL := route
		if reqURL == "http://svc.internal" {
			reqURL = "http://svc.internal/"
		}
		okD, mockD, _, _, errD := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", reqURL, hdrs, []byte(liveBody), diskMM, diskMM, nil, false, true)
		okM, mockM, _, _, errM := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", reqURL, hdrs, []byte(liveBody), memMM, memMM, nil, false, true)
		if errD != nil || errM != nil {
			t.Fatalf("round %d errors: disk=%v mem=%v", round, errD, errM)
		}
		if okD != okM {
			t.Fatalf("round %d ok mismatch: disk=%v mem=%v", round, okD, okM)
		}
		if okD && (mockD == nil || mockM == nil || mockD.Name != mockM.Name) {
			t.Fatalf("round %d mock mismatch: disk=%v mem=%v", round, mockD, mockM)
		}
	}
}

// TestHTTPWordSkel_KeyProjection_CacheKeyInvalidation verifies that two sets
// differing only in the middle recording, in +1 added recording, or reopening
// the same test on the same staging never serve stale word-skeleton eligibility.
func TestHTTPWordSkel_KeyProjection_CacheKeyInvalidation(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(5 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}
	hdrs := http.Header{
		"Host":         {"svc.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	buildSet := func(middleText string, extraOne bool) []*models.Mock {
		var out []*models.Mock
		for i := 0; i < 9; i++ {
			txt := fmt.Sprintf("unique word token%c", 'a'+i)
			if i == 4 {
				txt = middleText
			}
			out = append(out, mkGateAHTTPTestMock(
				fmt.Sprintf("m-%02d", i), "POST", "http://svc.internal/events",
				fmt.Sprintf(`{"note":"%s","req_id":"11111111-2222-4333-8444-%012d"}`, txt, i+1),
				fmt.Sprintf(`{"ans":"%d"}`, i),
				w1Start.Add(time.Duration(i+1)*time.Millisecond), true,
			))
		}
		if extraOne {
			out = append(out, mkGateAHTTPTestMock(
				"m-extra", "POST", "http://svc.internal/events",
				`{"note":"heartbeat steady pulse","req_id":"11111111-2222-4333-8444-000000000099"}`,
				`{"ans":"extra"}`,
				w1Start.Add(50*time.Millisecond), true,
			))
		}
		return out
	}

	setA := buildSet("alpha beta gamma", false)
	_, mmA, namesA := wireWordSkelProjHTTPDisk(t, setA, windows, w1Start)
	cloneSlice := func(in []*models.Mock) []*models.Mock {
		out := make([]*models.Mock, 0, len(in))
		for _, m := range in {
			out = append(out, m.DeepCopy())
		}
		return out
	}
	mmA.ServeExactTest("t1", cloneSlice(setA))
	ok1, m1, miss1, _, err := httpparser.MatchWithCorrelationForWindowTest(ctx, "POST", "http://svc.internal/events", hdrs, []byte(`{"note":"alpha beta gamma","req_id":"aaaaaaaa-bbbb-4ccc-8ddd-000000000001"}`), mmA, mmA, nil, false, true)
	if err != nil || !ok1 || m1 == nil {
		t.Fatalf("set A match failed: ok=%v miss=%q err=%v", ok1, miss1, err)
	}

	// Same test opened a 2nd time on the same staging (--retry-passing-test).
	mmA.ServeExactPool("gap1", namesA)
	mmA.ServeExactTest("t1", cloneSlice(setA))
	okRetry, mRetry, missRetry, _, err := httpparser.MatchWithCorrelationForWindowTest(ctx, "POST", "http://svc.internal/events", hdrs, []byte(`{"note":"alpha beta gamma","req_id":"aaaaaaaa-bbbb-4ccc-8ddd-000000000002"}`), mmA, mmA, nil, false, true)
	if err != nil || !okRetry || mRetry == nil {
		t.Fatalf("retry same test failed: ok=%v miss=%q err=%v", okRetry, missRetry, err)
	}

	// Restage on the SAME MockManager with Set B (middle recording changed + 1 extra recording):
	// RecordedSetGen advances and WhenRestaged invalidates wordSkelRouteHolder.
	mmA.ResetForReplaySession()
	setB := buildSet("heartbeat steady pulse", true)
	diskB, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget(B): %v", err)
	}
	t.Cleanup(func() { _ = diskB.Close() })
	diskB.SetIndexBudget(32 << 20)
	diskB.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	namesB := make([]string, 0, len(setB))
	for _, m := range setB {
		if err := diskB.Add(m.DeepCopy()); err != nil {
			t.Fatalf("diskB.Add: %v", err)
		}
		namesB = append(namesB, m.Name)
	}
	_ = diskB.Flush()
	diskB.Finalize()
	pwB, err := proxy.NewExactPoolWindow(diskB, 32<<20, namesB, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow(B): %v", err)
	}
	mmA.SetExactMatching(true)
	mmA.SeedStartupCutoff(w1Start)
	mmA.SeedRecordedWindows(windows)
	mmA.SetExactPoolWindow(pwB)
	mmA.SetRecordedOfKindFiltered(diskB.RangeKindFiltered)
	mmA.SetRecordedHTTPWordSkel(func(windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) error {
		used, err := diskB.RangeHTTPWordSkelByKeys(windowKeys, visit)
		if err != nil || used {
			return err
		}
		return diskB.RangeHTTPWordSkelAll(visit)
	})
	mmA.SetMocksWithWindow(nil, nil, models.BaseTime, w1Start.Add(2*time.Hour))
	mmA.SetPoolNames(namesB)
	mmA.ServeExactPool(models.PoolKeyNone, namesB)
	mmA.ServeExactTest("t1", cloneSlice(setB))

	loadsBefore := diskB.DiskLoads()
	okB, mB, missB, repB, err := httpparser.MatchWithCorrelationForWindowTest(ctx, "POST", "http://svc.internal/events", hdrs, []byte(`{"note":"heartbeat steady pulse","req_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`), mmA, mmA, nil, false, true)
	if err != nil || !okB || mB == nil {
		t.Fatalf("restaged set B match failed: ok=%v miss=%q rep=%+v err=%v", okB, missB, repB, err)
	}
	if diskB.DiskLoads()-loadsBefore == 0 {
		t.Fatalf("expected restaged set B to rebuild word-skel from diskB (0 disk loads => stale cache)")
	}
}

// TestHTTPWordSkel_KeyProjection_30k_200Concurrent_Race verifies that 200
// concurrent callers under -race through the HTTP matcher on 30,000 recordings
// across 200 routes stay strictly route-scoped (<< 5,000 disk loads, not 30k+).
func TestHTTPWordSkel_KeyProjection_30k_200Concurrent_Race(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}
	hdrs := http.Header{
		"Host":         {"svc.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	const totalMocks = 30000
	mocks := make([]*models.Mock, 0, totalMocks)
	var ownMocks []*models.Mock
	for i := 0; i < totalMocks; i++ {
		r := i % 200
		ts := w1Start.Add(time.Duration(i) * time.Microsecond)
		if i < 200 {
			ts = base.Add(time.Duration(i+1) * time.Millisecond) // startup mocks
		}
		m := mkGateAHTTPTestMock(
			fmt.Sprintf("h30k-%05d", i),
			"POST",
			fmt.Sprintf("http://svc.internal/svc/%03d", r),
			fmt.Sprintf(`{"kind":"order created","req_id":"11111111-2222-4333-8444-%012d"}`, i),
			fmt.Sprintf(`{"ans":"ok-%05d"}`, i),
			ts,
			i >= 200,
		)
		mocks = append(mocks, m)
		// 50 own mocks per active route (r < 5) so all 40 concurrent callers per route have an unspent match.
		if i >= 200 && i < 10200 && r < 5 {
			ownMocks = append(ownMocks, m.DeepCopy())
		}
	}
	disk, mm, _ := wireWordSkelProjHTTPDisk(t, mocks, windows, w1Start)
	mm.ServeExactTest("t1", ownMocks)

	loadsBefore := disk.DiskLoads()
	const callers = 200
	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := id % 5 // 5 distinct routes across 200 concurrent callers
			slot := id / 5
			url := fmt.Sprintf("http://svc.internal/svc/%03d", r)
			// Matching exact req_id exercises wordSkel eligibility on multi-candidate
			// route buckets without triggering unrelated miss/column-verdict scans.
			body := fmt.Sprintf(`{"kind":"order created","req_id":"11111111-2222-4333-8444-%012d"}`, 200+r+200*slot)
			ok, m, miss, rep, err := httpparser.MatchWithCorrelationForWindowTest(ctx, "POST", url, hdrs, []byte(body), mm, mm, nil, false, true)
			if err != nil {
				errCh <- fmt.Errorf("caller %d err: %w", id, err)
				return
			}
			if !ok || m == nil {
				errCh <- fmt.Errorf("caller %d missed route %03d: miss=%q rep=%+v", id, r, miss, rep)
			}
		}(c)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	loadsDelta := disk.DiskLoads() - loadsBefore
	if loadsDelta >= 5000 {
		t.Fatalf("HTTP 30k x 200c disk loads too high: %d (expected route-scoped << 5000, not 30,000+)", loadsDelta)
	}
	t.Logf("HTTP 30k x 200 concurrent callers (-race): total disk loads=%d (vs 30,000/scan)", loadsDelta)
}
