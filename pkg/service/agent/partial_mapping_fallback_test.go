package agent

import (
	"context"
	"slices"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// startupCutoffProxy extends pacingProxy with startup-cutoff seeding so
// disk.LoadBefore(firstWindowStart) runs on the strict-window fallback path.
type startupCutoffProxy struct {
	pacingProxy
	cutoff time.Time
}

func (p *startupCutoffProxy) SeedStartupCutoff(t time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cutoff = t
}

func (p *startupCutoffProxy) FirstTestWindowStart() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cutoff
}

// Drives the real disk-backed Agent.UpdateMockParams path (LoadByNames vs
// LoadWindow+LoadBefore): a mapped test loads strictly by name, whereas an
// unmapped test (empty MockMapping, with UseMappingBased either false or true)
// falls back to its recorded time window + startup mocks — never empty or
// startup-only.
func TestUpdateMockParamsDiskFallbackForUnmappedTest(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	mk := func(name string, sec int) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.Mongo,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(time.Duration(sec) * time.Second),
				ResTimestampMock: t0.Add(time.Duration(sec)*time.Second + 100*time.Millisecond),
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			},
		}
	}

	disk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range []*models.Mock{
		mk("mock-boot", 1),
		mk("mock-1", 10),
		mk("mock-2", 20),
	} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	p := &startupCutoffProxy{}
	a := &Agent{logger: zap.NewNop(), Proxy: p}
	a.clientMocks.Store(uint64(0), &ClientMockStorage{diskMocks: disk})

	// Staging call seeds FirstRecordedTestStart = t0+10s.
	staging := models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(30 * time.Second),
		FirstRecordedTestStart: t0.Add(10 * time.Second),
		UseMappingBased:        true,
		StrictMockWindow:       true,
	}
	if err := a.UpdateMockParams(context.Background(), staging); err != nil {
		t.Fatalf("staging UpdateMockParams: %v", err)
	}

	gotNames := func() []string {
		p.mu.Lock()
		defer p.mu.Unlock()
		out := make([]string, 0, len(p.lastF))
		for _, m := range p.lastF {
			out = append(out, m.Name)
		}
		slices.Sort(out)
		return out
	}

	// Mapped test-2: LoadByNames serves mock-2 + mock-boot (never mock-1).
	mapped := models.MockFilterParams{
		AfterTime:        t0.Add(20 * time.Second),
		BeforeTime:       t0.Add(21 * time.Second),
		MockMapping:      []string{"mock-2", "mock-boot"},
		UseMappingBased:  true,
		StrictMockWindow: true,
	}
	if err := a.UpdateMockParams(context.Background(), mapped); err != nil {
		t.Fatalf("mapped UpdateMockParams: %v", err)
	}
	if got, want := gotNames(), []string{"mock-2", "mock-boot"}; !slices.Equal(got, want) {
		t.Fatalf("mapped test staged %v, want %v", got, want)
	}

	// Unmapped test-1: whether the caller clears UseMappingBased or leaves it
	// true with an empty MockMapping (ExactMapping=false), the agent loads
	// mock-1 from its recorded window plus mock-boot via LoadBefore.
	for _, tc := range []struct {
		name            string
		useMappingBased bool
	}{
		{name: "explicit_window_fallback", useMappingBased: false},
		{name: "legacy_empty_mapping_fallback", useMappingBased: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unmapped := models.MockFilterParams{
				AfterTime:        t0.Add(10 * time.Second),
				BeforeTime:       t0.Add(11 * time.Second),
				MockMapping:      nil,
				UseMappingBased:  tc.useMappingBased,
				StrictMockWindow: true,
			}
			if err := a.UpdateMockParams(context.Background(), unmapped); err != nil {
				t.Fatalf("unmapped UpdateMockParams: %v", err)
			}
			if got, want := gotNames(), []string{"mock-1", "mock-boot"}; !slices.Equal(got, want) {
				t.Fatalf("unmapped test staged %v, want %v (must include time-window mock, never startup-only)", got, want)
			}
		})
	}
}
