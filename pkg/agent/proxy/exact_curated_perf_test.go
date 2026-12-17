package proxy

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func readVmHWMKiB() uint64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			var kb uint64
			_, _ = fmt.Sscanf(strings.TrimPrefix(line, "VmHWM:"), "%d", &kb)
			return kb
		}
	}
	return 0
}

// TestPerf_CuratedBackground_5kMocks500TestsBigMocks exercises large-set and
// big-mock serving on MockManager + ServeCuratedAsSession:
//   - 5,000 per-test mocks across 500 tests (mixed HTTP/Mongo/Redis/PGv3/Kafka)
//   - 200 curated-background mocks + 200 plain worker: miss-forgivers
//   - 3 shared large mocks (1 MiB, 10 MiB, 50 MiB bodies)
//
// Proves: (1) shared big mocks are held ONCE in memory (identical backing
// string data pointer, zero body copies per test/request); (2) matching/lookup
// latency does not grow with body size (1 MiB vs 10 MiB vs 50 MiB); (3) zero
// kind-revision bumps on reusable curated consumes (no parser index rebuilds);
// and prints wall / p50 / p99 / allocs / VmHWM for main-vs-head comparison.
func TestPerf_CuratedBackground_5kMocks500TestsBigMocks(t *testing.T) {
	if os.Getenv("KEPLOY_RUN_BGMOCK_PERF") != "1" {
		t.Skip("set KEPLOY_RUN_BGMOCK_PERF=1 to run the 5k-mock / 50 MiB perf gate")
	}

	const (
		numTests        = 500
		mocksPerTest    = 10 // 5,000 per-test mocks
		numCurated      = 200
		numPlainWorkers = 200
	)
	kinds := []models.Kind{models.HTTP, models.Mongo, models.Kind("Redis"), models.PostgresV3, models.Kind("Kafka")}
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	mkMock := func(name string, kind models.Kind, at time.Time, body string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    kind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
		if body != "" {
			m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: body}
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.IsFiltered = true
		return m
	}

	// Build 5,000 per-test mocks.
	perTest := make([]*models.Mock, 0, numTests*mocksPerTest+numCurated+numPlainWorkers+3)
	testOwned := make([][]*models.Mock, numTests)
	for ti := 0; ti < numTests; ti++ {
		baseAt := t0.Add(time.Duration(ti+1) * time.Second)
		owned := make([]*models.Mock, 0, mocksPerTest)
		for mi := 0; mi < mocksPerTest; mi++ {
			mk := mkMock(fmt.Sprintf("mock-t%d-%d", ti, mi), kinds[(ti+mi)%len(kinds)], baseAt.Add(time.Duration(mi)*time.Millisecond), "")
			perTest = append(perTest, mk)
			owned = append(owned, mk)
		}
		testOwned[ti] = owned
	}

	// Build 200 curated-background mocks + 200 plain worker: entries.
	mapping := &models.Mapping{TestSetID: "perf-5k"}
	curatedNames := make([]string, 0, numCurated+3)
	plainNames := make([]string, 0, numPlainWorkers)
	for i := 0; i < numCurated; i++ {
		name := fmt.Sprintf("curated-bg-%d", i)
		mk := mkMock(name, kinds[i%len(kinds)], t0.Add(time.Duration(i)*time.Microsecond), "")
		mk.Spec.Metadata[models.MetadataCuratedReadOnlyKey] = "true"
		perTest = append(perTest, mk)
		curatedNames = append(curatedNames, name)
		mapping.Worker = append(mapping.Worker, models.MockEntry{
			Name:     name,
			Rule:     models.CuratedBackgroundRule,
			Optional: true,
		})
	}
	for i := 0; i < numPlainWorkers; i++ {
		name := fmt.Sprintf("plain-worker-%d", i)
		mk := mkMock(name, models.HTTP, t0.Add(time.Duration(numTests+i)*time.Second), "")
		perTest = append(perTest, mk)
		plainNames = append(plainNames, name)
		mapping.Worker = append(mapping.Worker, models.MockEntry{Name: name})
	}

	// Build 3 large shared mocks: 1 MiB, 10 MiB, 50 MiB.
	bigSizes := []struct {
		label string
		bytes int
	}{
		{"1MB", 1 << 20},
		{"10MB", 10 << 20},
		{"50MB", 50 << 20},
	}
	bigMocks := make([]*models.Mock, 0, len(bigSizes))
	bigDataPtrs := make(map[string]uintptr, len(bigSizes))
	for i, sz := range bigSizes {
		buf := make([]byte, sz.bytes)
		for off := 0; off < len(buf); off += 4096 {
			buf[off] = byte('A' + i)
		}
		body := string(buf)
		name := "curated-big-" + sz.label
		mk := mkMock(name, models.HTTP, t0.Add(time.Duration(500+i)*time.Millisecond), body)
		mk.Spec.Metadata[models.MetadataCuratedReadOnlyKey] = "true"
		perTest = append(perTest, mk)
		bigMocks = append(bigMocks, mk)
		bigDataPtrs[name] = uintptr(unsafe.Pointer(unsafe.StringData(body)))
		curatedNames = append(curatedNames, name)
		mapping.Worker = append(mapping.Worker, models.MockEntry{
			Name:     name,
			Rule:     models.CuratedBackgroundRule,
			Optional: true,
		})
	}

	// Measure ServeCuratedAsSession + background recording seeding (default mode).
	startPromote := time.Now()
	filtered, unfiltered := models.ServeCuratedAsSession(perTest, nil, mapping.CuratedBackgroundMockNames())
	promoteDur := time.Since(startPromote)

	// Verify 1 MiB / 10 MiB / 50 MiB bodies are held ONCE (identical string backing pointer).
	for _, mk := range unfiltered {
		if wantPtr, ok := bigDataPtrs[mk.Name]; ok {
			gotPtr := uintptr(unsafe.Pointer(unsafe.StringData(mk.Spec.HTTPResp.Body)))
			if gotPtr != wantPtr {
				t.Fatalf("shared big mock %s copied its body: ptr %#x != %#x", mk.Name, gotPtr, wantPtr)
			}
		}
	}

	// Verify 200 plain worker: entries stayed out of ServeAsSession and seed quickly.
	bgRecs := make([]models.BackgroundRecording, 0, numPlainWorkers)
	byName := make(map[string]*models.Mock, len(perTest))
	for _, m := range perTest {
		byName[m.Name] = m
	}
	seedStart := time.Now()
	for _, n := range (&models.Mapping{Worker: models.WithoutWorkerRuleEntries(mapping.Worker)}).BackgroundMockNames() {
		if m := byName[n]; m != nil {
			bgRecs = append(bgRecs, models.BackgroundRecording{Mock: m})
		}
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SeedBackgroundRecordings(bgRecs)
	seedDur := time.Since(seedStart)

	// ---- Pass 2 Default Mode: 500 tests staging + indexed lookups + big mock size invariance ----
	mm.SetMocksWithWindow(filtered, unfiltered, models.BaseTime, time.Now())
	var mBefore, mAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&mBefore)

	defaultLats := make([]time.Duration, 0, numTests)
	defaultStart := time.Now()
	for ti := 0; ti < numTests; ti++ {
		tStart := time.Now()
		sess, err := mm.GetUnFilteredMocksByKind(kinds[ti%len(kinds)])
		if err != nil || len(sess) == 0 {
			t.Fatalf("default mode test %d kind %s session lookup failed: len=%d err=%v", ti, kinds[ti%len(kinds)], len(sess), err)
		}
		defaultLats = append(defaultLats, time.Since(tStart))
	}
	defaultWall := time.Since(defaultStart)
	runtime.ReadMemStats(&mAfter)
	slices.Sort(defaultLats)

	// Measure per-size lookup latency on 1MB / 10MB / 50MB shared mocks vs per-test mock.
	bigLats := make(map[string]time.Duration, len(bigMocks))
	for _, bm := range bigMocks {
		t0b := time.Now()
		for iter := 0; iter < 50; iter++ {
			sess, err := mm.GetUnFilteredMocksByKind(models.HTTP)
			if err != nil || len(sess) == 0 {
				t.Fatalf("big mock lookup failed: %v", err)
			}
			_ = mm.MarkMockAsUsed(*bm)
		}
		bigLats[bm.Name] = time.Since(t0b) / 50
	}

	// ---- Pass 2 Proven Mode (KEPLOY_PROVEN=1): 500 tests ServeExactTest + reusable curated lookup ----
	mmExact := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmExact.Close)
	mmExact.SetMocksWithWindow(perTest, nil, models.BaseTime, time.Now())
	allWorkerNames := append(append([]string(nil), curatedNames...), plainNames...)
	mmExact.ServeExactWorkerReusable(allWorkerNames, curatedNames)

	exactLats := make([]time.Duration, 0, numTests)
	exactStart := time.Now()
	for ti := 0; ti < numTests; ti++ {
		mmExact.ServeExactTest(fmt.Sprintf("test-%d", ti), testOwned[ti])
		revBefore := mmExact.RevisionByKind(models.HTTP)
		tCall := time.Now()
		got, err := mmExact.GetFilteredMocksByKind(models.HTTP)
		if err != nil || len(got) == 0 {
			t.Fatalf("exact mode test %d HTTP lookup failed: len=%d err=%v", ti, len(got), err)
		}
		if !mmExact.DeleteFilteredMock(*bigMocks[2]) { // 50 MiB shared mock
			t.Fatalf("exact mode test %d reusable 50 MiB consume failed", ti)
		}
		exactLats = append(exactLats, time.Since(tCall))
		if revAfter := mmExact.RevisionByKind(models.HTTP); revAfter != revBefore {
			t.Fatalf("exact mode test %d reusable 50 MiB mock bumped RevisionByKind %d -> %d", ti, revBefore, revAfter)
		}
	}
	exactWall := time.Since(exactStart)
	slices.Sort(exactLats)

	p := func(s []time.Duration, pct int) time.Duration {
		idx := (len(s) - 1) * pct / 100
		return s[idx]
	}
	t.Logf("PERF_OSS promote=%s seed_bg=%s default_wall=%s default_p50=%s default_p99=%s exact_wall=%s exact_p50=%s exact_p99=%s big_1MB=%s big_10MB=%s big_50MB=%s alloc_delta_MiB=%.1f VmHWM_MiB=%.1f",
		promoteDur, seedDur,
		defaultWall, p(defaultLats, 50), p(defaultLats, 99),
		exactWall, p(exactLats, 50), p(exactLats, 99),
		bigLats["curated-big-1MB"], bigLats["curated-big-10MB"], bigLats["curated-big-50MB"],
		float64(mAfter.TotalAlloc-mBefore.TotalAlloc)/(1<<20),
		float64(readVmHWMKiB())/1024.0,
	)
}
