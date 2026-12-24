package agent

import (
	"bytes"
	"context"
	"encoding/gob"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type originWiringProxy struct {
	coreAgent.Proxy
	mm        *proxyPkg.MockManager
	inbound   *models.TestRequest
	appClock  func(time.Time) (time.Time, bool)
	recAllSet int
}

func (p *originWiringProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, s, e time.Time) error {
	p.mm.SetMocksWithWindow(f, u, s, e)
	return nil
}
func (p *originWiringProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}
func (p *originWiringProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mm.ServeExactTest(test, owned)
	return nil
}
func (p *originWiringProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}
func (p *originWiringProxy) ServeExactWorker(names []string) error {
	p.mm.ServeExactWorker(names)
	return nil
}
func (p *originWiringProxy) SetRecordedAll(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.recAllSet++
	p.mm.SetRecordedAll(src)
	return nil
}
func (p *originWiringProxy) SetInboundTestRequest(req *models.TestRequest) {
	p.inbound = req
	if req == nil {
		p.mm.ClearInboundOrigin()
		return
	}
	if req.Unread != "" {
		p.mm.SetInboundOrigin(nil, true)
		return
	}
	p.mm.SetInboundOrigin(nil, false)
}
func (p *originWiringProxy) SetAppClock(f func(time.Time) (time.Time, bool)) {
	p.appClock = f
	p.mm.SetAppClock(f)
}
func (p *originWiringProxy) InFlightChanged() <-chan struct{}               { return make(chan struct{}) }
func (p *originWiringProxy) InFlightPendingProgress(bool) map[uint64]uint64 { return nil }
func (p *originWiringProxy) InFlightState(bool) (int, []string)             { return 0, nil }
func (p *originWiringProxy) Accepted() (uint64, error)                      { return 0, nil }
func (p *originWiringProxy) WaitAccepted(context.Context, uint64) error     { return nil }
func (p *originWiringProxy) ListenDrops() (models.ListenDrops, error) {
	return models.ListenDrops{}, nil
}
func (p *originWiringProxy) WaitPairedBytes(context.Context, uint64) error { return nil }
func (p *originWiringProxy) PairedBytesProgress() uint64                   { return 0 }

// TestAgentOriginIndex_ResidentAndOnDiskCompleteSet proves that Agent wires
// SetRecordedAll on BOTH resident-only sets (StoreMocks) AND on-disk sets
// (StoreMocksStream with DiskMocks), so DynamicValOptions observes the complete
// staged set in exact mode either way, and forwards OpenTestRequest.
func TestAgentOriginIndex_ResidentAndOnDiskCompleteSet(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	resAns := "550e8400-e29b-41d4-a716-446655442001"
	resReq := "660e8400-e29b-41d4-a716-446655442001"
	diskAns := "550e8400-e29b-41d4-a716-446655442002"
	diskReq := "660e8400-e29b-41d4-a716-446655442002"

	mkRes := &models.Mock{
		Version: models.GetVersion(), Name: "res-1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/res", Body: `{"r":"` + resReq + `"}`},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"a":"` + resAns + `"}`},
		},
	}
	mkDisk := &models.Mock{
		Version: models.GetVersion(), Name: "disk-1", Kind: models.Mongo,
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
		Spec: models.MockSpec{
			Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{Sections: []string{`{"req":"` + diskReq + `"}`}},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{Sections: []string{`{"ans":"` + diskAns + `"}`}},
			}},
		},
	}

	// 1. Resident-only StoreMocks (zero DiskMocks).
	t.Run("resident-only set", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &originWiringProxy{mm: mm}
		cfg := &config.Config{}
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		if err := a.StoreMocks(ctx, []*models.Mock{mkRes}, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: time.Now(),
			Exact: &models.ExactServing{Stage: true, Pool: []string{"res-1"}},
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
		opts := integrations.DynamicValOptions(mm, recAt)
		if !opts.IsKnownValue(resAns) {
			t.Fatalf("resident-only staging missed answer %s (recAllSet=%d)", resAns, p.recAllSet)
		}
		if opts.IsKnownValue(resReq) {
			t.Fatalf("resident-only staging marked request-only %s as FromOutside", resReq)
		}
		if !opts.IsKnownRecordedValue(resReq) {
			t.Fatalf("resident-only staging missed request %s in InRecordedSet", resReq)
		}
	})

	// 2. On-disk StoreMocksStream (per-test mock parked in DiskMocks).
	t.Run("on-disk set", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &originWiringProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)

		var buf bytes.Buffer
		enc := gob.NewEncoder(&buf)
		if err := enc.Encode(mkDisk); err != nil {
			t.Fatalf("encode: %v", err)
		}
		if err := a.StoreMocksStream(ctx, models.MockStreamHeader{FilteredCount: 1}, gob.NewDecoder(&buf)); err != nil {
			t.Fatalf("StoreMocksStream: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: time.Now(),
			Exact: &models.ExactServing{Stage: true},
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
		opts := integrations.DynamicValOptions(mm, recAt)
		if !opts.IsKnownValue(diskAns) {
			t.Fatalf("on-disk staging missed DiskMocks Mongo answer %s", diskAns)
		}
		if opts.IsKnownValue(diskReq) {
			t.Fatalf("on-disk staging marked request-only %s as FromOutside", diskReq)
		}
		if !opts.IsKnownRecordedValue(diskReq) {
			t.Fatalf("on-disk staging missed request %s in InRecordedSet", diskReq)
		}
	})

	// 3. On-disk StoreMocksStream with spilled >= 16 KiB HTTP response.
	t.Run("on-disk spilled >=16 KiB HTTP mock", func(t *testing.T) {
		spilledAns := "550e8400-e29b-41d4-a716-446655442009"
		spilledReq := "660e8400-e29b-41d4-a716-446655442009"
		mkSpilled := &models.Mock{
			Version: models.GetVersion(), Name: "disk-spilled-http", Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			Spec: models.MockSpec{
				Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/big", Body: `{"r":"` + spilledReq + `"}`},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"pad":"` + strings.Repeat("p", 16*1024) + `","a":"` + spilledAns + `"}`},
			},
		}

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &originWiringProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)

		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(mkSpilled); err != nil {
			t.Fatalf("encode: %v", err)
		}
		if err := a.StoreMocksStream(ctx, models.MockStreamHeader{FilteredCount: 1}, gob.NewDecoder(&buf)); err != nil {
			t.Fatalf("StoreMocksStream: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: time.Now(),
			Exact: &models.ExactServing{Stage: true},
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
		opts := integrations.DynamicValOptions(mm, recAt)
		if !opts.IsKnownValue(spilledAns) {
			t.Fatalf("spilled >=16 KiB HTTP mock answer %s missed via Agent StoreMocksStream", spilledAns)
		}
		if opts.IsKnownValue(spilledReq) {
			t.Fatalf("spilled HTTP request-only %s marked FromOutside", spilledReq)
		}
		if !opts.IsKnownRecordedValue(spilledReq) {
			t.Fatalf("spilled HTTP request %s missed in InRecordedSet", spilledReq)
		}
	})

	// 4. Unnamed mocks at the same byte offset (0) in BOTH diskMocks
	// (filtered) AND unfilteredDisk must both be indexed without colliding.
	t.Run("cross-disk unnamed offset collision avoided", func(t *testing.T) {
		filtAns := "550e8400-e29b-41d4-a716-446655442011"
		unfiltAns := "550e8400-e29b-41d4-a716-446655442012"

		mkFilt := &models.Mock{
			Version: models.GetVersion(), Name: "", Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			Spec: models.MockSpec{
				Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/f"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"a":"` + filtAns + `"}`},
			},
		}
		mkUnfilt := &models.Mock{
			Version: models.GetVersion(), Name: "", Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection, IsFiltered: false},
			Spec: models.MockSpec{
				Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeConnection},
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/u"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"a":"` + unfiltAns + `"}`},
			},
		}

		dmFilt, err := proxyPkg.NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks(filtered): %v", err)
		}
		defer func() { _ = dmFilt.Close() }()
		if err := dmFilt.Add(mkFilt); err != nil {
			t.Fatalf("dmFilt.Add: %v", err)
		}

		dmUnfilt, err := proxyPkg.NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks(unfiltered): %v", err)
		}
		defer func() { _ = dmUnfilt.Close() }()
		if err := dmUnfilt.Add(mkUnfilt); err != nil {
			t.Fatalf("dmUnfilt.Add: %v", err)
		}

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		p := &originWiringProxy{mm: mm}
		cfg := &config.Config{}
		cfg.Test.StrictMockWindow = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)
		a.clientMocks.Store(uint64(0), &ClientMockStorage{
			diskMocks:      dmFilt,
			unfilteredDisk: dmUnfilt,
		})
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: time.Now(),
			Exact: &models.ExactServing{Stage: true},
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
		opts := integrations.DynamicValOptions(mm, recAt)
		if !opts.IsKnownValue(filtAns) {
			t.Fatalf("filtered unnamed mock answer %s missed", filtAns)
		}
		if !opts.IsKnownValue(unfiltAns) {
			t.Fatalf("unfiltered unnamed mock answer %s collided with filtered __disk_0", unfiltAns)
		}
	})
}
