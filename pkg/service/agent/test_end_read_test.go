package agent

import (
	"context"
	"slices"
	"sync"
	"testing"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// settlingTestEndProxy is settlingSetEndProxy noting, in order, the run's
// test ends and begins it is told too.
type settlingTestEndProxy struct {
	settlingSetEndProxy
}

func (p settlingTestEndProxy) SeedRunPlaceWindows([]models.TestWindow) {}

func (p settlingTestEndProxy) ReachRunTest(test string, open bool) {
	if open {
		*p.did = append(*p.did, "begin "+test)
		return
	}
	*p.did = append(*p.did, "end "+test)
}

// A test's end read ends its test before the read settles the application's
// calls, as the set's end read ends the set, with the proven switch on or
// off: an answer held for the gap after the test is written, and the settle
// waits for the calls it makes. A read that names no test ends none.
func TestGetMockErrors_ATestsEndReadEndsItsTestBeforeTheSettle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proven string
		ctx    context.Context
		want   []string
	}{
		{"switch on, test's end", "1", models.WithTestEndRead(context.Background(), "test-1"), []string{"end test-1", "settle", "read"}},
		{"switch on, unmarked", "1", context.Background(), []string{"settle", "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = tc.proven
			a, h, p := settleAgent()
			a.config = config.New()
			a.config.Agent.Mode = models.MODE_TEST
			h.established = 1
			p.set(1, 0)
			var did []string
			a.Proxy = settlingTestEndProxy{settlingSetEndProxy{settleProxy: p, once: &sync.Once{}, did: &did}}
			if _, err := a.GetMockErrors(tc.ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(did, tc.want) {
				t.Fatalf("did %v, want %v", did, tc.want)
			}
		})
	}
}

// consumedSetEndProxy notes, in order, the run's set end and the read of
// what was consumed.
type consumedSetEndProxy struct {
	*stageProxy
	did *[]string
}

func (p consumedSetEndProxy) EndRunSet() {
	*p.did = append(*p.did, "set end")
	p.stageProxy.EndRunSet()
}

func (p consumedSetEndProxy) SeedRecordedWindows(ws []models.TestWindow) {
	p.mm.SeedRecordedWindows(ws)
}

func (p consumedSetEndProxy) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	*p.did = append(*p.did, "consumed")
	return nil, nil
}

// The read of what was consumed after a set's last test (keploy test with
// the proven switch off) ends the run's set before it reads, once marked as
// the set's end; unmarked, as every other such read is, it ends nothing.
func TestGetConsumedMocks_ASetEndReadEndsTheSetFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"unmarked", context.Background(), []string{"consumed"}},
		{"the set's end", models.WithSetEndRead(context.Background()), []string{"set end", "consumed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var did []string
			a := &Agent{logger: zap.NewNop(), Proxy: consumedSetEndProxy{stageProxy: &stageProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}, did: &did}}
			if _, err := a.GetConsumedMocks(tc.ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(did, tc.want) {
				t.Fatalf("did %v, want %v", did, tc.want)
			}
		})
	}
}
