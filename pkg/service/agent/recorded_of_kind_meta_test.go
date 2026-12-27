package agent

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubGlobalMetaProxy struct {
	coreAgent.Proxy
	mu   sync.Mutex
	meta map[models.Kind]any
}

func (s *stubGlobalMetaProxy) SetRecordedSetGlobalMeta(meta map[models.Kind]any) error {
	s.mu.Lock()
	s.meta = meta
	s.mu.Unlock()
	return nil
}

func (s *stubGlobalMetaProxy) get(k models.Kind) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meta == nil {
		return nil
	}
	return s.meta[k]
}

func makeAgentHTTPMock(name, method, rawURL, host string, ts time.Time, life models.Lifetime) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header:     map[string]string{"Host": host},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
				Header:     map[string]string{"Content-Length": "11"},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: life},
	}
}

func TestAgentPropagateGlobalPoolMeta_TwoStoresResidentAndOverflowRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)

	newDisk := func() *proxyPkg.DiskMocks {
		d, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		d.SetIndexBudget(16 << 20)
		d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		return d
	}

	// 1. Overflow per-test disk (>4,096 distinct path groups) + session disk +
	//    resident filtered & unfiltered mocks -> propagateGlobalPoolMeta MUST
	//    merge all 4 sources without panicking and stay race-free under concurrent calls.
	diskPT := newDisk()
	for i := 0; i < 4097; i++ {
		m := makeAgentHTTPMock(
			fmt.Sprintf("pt-%d", i),
			"GET",
			fmt.Sprintf("http://catalog.internal/products/sku-alpha-%d/price", i),
			"catalog.internal",
			base.Add(time.Duration(i)*time.Millisecond),
			models.LifetimePerTest,
		)
		if err := diskPT.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := diskPT.Flush(); err != nil {
		t.Fatal(err)
	}
	diskPT.Finalize()

	diskSess := newDisk()
	if err := diskSess.Add(makeAgentHTTPMock("sess-1", "GET", "http://audit.internal/health", "audit.internal", base, models.LifetimeSession)); err != nil {
		t.Fatal(err)
	}
	if err := diskSess.Flush(); err != nil {
		t.Fatal(err)
	}
	diskSess.Finalize()

	resFiltered := []*models.Mock{makeAgentHTTPMock("res-pt-1", "GET", "http://billing.internal/charge", "billing.internal", base.Add(time.Second), models.LifetimePerTest)}
	resUnfiltered := []*models.Mock{makeAgentHTTPMock("res-sess-1", "GET", "http://config.internal/flags", "config.internal", base, models.LifetimeSession)}

	a := &Agent{}
	p := &stubGlobalMetaProxy{}
	a.Proxy = p
	storage := &ClientMockStorage{
		diskMocks:      diskPT,
		unfilteredDisk: diskSess,
		filtered:       resFiltered,
		unfiltered:     resUnfiltered,
	}
	a.clientMocks.Store(uint64(0), storage)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.propagateGlobalPoolMeta()
		}()
	}
	wg.Wait()

	if got := p.get(models.HTTP); got == nil {
		t.Fatalf("expected non-nil merged HTTP metadata after propagateGlobalPoolMeta")
	}
}

func TestAgentMergeCost30kTwoStores(t *testing.T) {
	if os.Getenv("RUN_HTTP_30K_PROFILE") == "" {
		t.Skip("set RUN_HTTP_30K_PROFILE=1 to measure 30k two-store merge cost")
	}
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	newDisk := func() *proxyPkg.DiskMocks {
		d, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		d.SetIndexBudget(32 << 20)
		d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		return d
	}
	diskPT := newDisk()
	diskSess := newDisk()
	for i := 0; i < 25000; i++ {
		if err := diskPT.Add(makeAgentHTTPMock(fmt.Sprintf("pt-%d", i), "GET", fmt.Sprintf("http://api.internal/v1/items/%d", i+1), "api.internal", base.Add(time.Duration(i)*time.Millisecond), models.LifetimePerTest)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5000; i++ {
		if err := diskSess.Add(makeAgentHTTPMock(fmt.Sprintf("sess-%d", i), "GET", fmt.Sprintf("http://audit.internal/v1/events/%d", i+1), "audit.internal", base.Add(time.Duration(i)*time.Millisecond), models.LifetimeSession)); err != nil {
			t.Fatal(err)
		}
	}
	if err := diskPT.Flush(); err != nil {
		t.Fatal(err)
	}
	diskPT.Finalize()
	if err := diskSess.Flush(); err != nil {
		t.Fatal(err)
	}
	diskSess.Finalize()

	runtime.GC()
	var bMem, aMem runtime.MemStats
	runtime.ReadMemStats(&bMem)
	t0 := time.Now()
	merged := proxyPkg.MergeDiskStoresGlobalPoolMeta([]*proxyPkg.DiskMocks{diskPT, diskSess})
	dur := time.Since(t0)
	runtime.GC()
	runtime.ReadMemStats(&aMem)
	var heapDeltaMB float64
	if aMem.HeapAlloc > bMem.HeapAlloc {
		heapDeltaMB = float64(aMem.HeapAlloc-bMem.HeapAlloc) / (1024 * 1024)
	}
	if merged[models.HTTP] == nil {
		t.Fatalf("expected non-nil merged HTTP meta")
	}
	t.Logf("MERGE_COST_30K dur=%v heapDelta=%.2fMiB ptLen=%d sessLen=%d", dur, heapDeltaMB, diskPT.Len(), diskSess.Len())
}
