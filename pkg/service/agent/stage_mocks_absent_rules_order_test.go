package agent

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type absentRulesOrderProxy struct {
	coreAgent.Proxy
	events          []string
	swapErr         error
	lastTestID      string
	lastPropagated  map[string]string
	lastExcused     []string
	lastTolerateKey bool
}

func (p *absentRulesOrderProxy) SetMocksWithWindow(_ context.Context, _, _ []*models.Mock, _, _ time.Time) error {
	p.events = append(p.events, "swap")
	return p.swapErr
}

func (p *absentRulesOrderProxy) SetOpenTestAbsentHeaderRules(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string, tolerateAbsentKeys bool) {
	if testID == "" && len(propagated) == 0 && len(hopMinted) == 0 && len(mintedKeys) == 0 && len(excusedNames) == 0 && !tolerateAbsentKeys {
		p.events = append(p.events, "clear")
	} else {
		p.events = append(p.events, "install:"+testID)
	}
	p.lastTestID = testID
	p.lastPropagated = propagated
	p.lastExcused = slices.Clone(excusedNames)
	p.lastTolerateKey = tolerateAbsentKeys
}

var (
	_ coreAgent.WindowedProxy                   = (*absentRulesOrderProxy)(nil)
	_ coreAgent.AbsentHeaderKeysToleratorSetter = (*absentRulesOrderProxy)(nil)
)

// TestStageMocks_AbsentHeaderRulesOrder pins the absent-header rule install
// order in stageMocks: previous test absent-header rules and Pass-1 tolerance
// are cleared BEFORE swapping the test window, and incoming test rules are
// installed ONLY after the window swap succeeds.
func TestStageMocks_AbsentHeaderRulesOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	t.Run("test_open_clears_before_swap_and_installs_after", func(t *testing.T) {
		p := &absentRulesOrderProxy{}
		a := &Agent{logger: zap.NewNop(), Proxy: p}
		a.clientMocks.Store(uint64(0), &ClientMockStorage{})

		params := models.MockFilterParams{
			AfterTime:                t0,
			BeforeTime:               t0.Add(time.Second),
			OpenTestID:               "test-1",
			AbsentPropagatedHeaders:  map[string]string{"x-prop-trace": "abc"},
			ExcusedAbsentHeaderNames: []string{"x-apm-span"},
			TolerateAbsentHeaderKeys: true,
		}
		if !params.BeginsTestVariables() {
			t.Fatal("test-opening params must report BeginsTestVariables() == true")
		}
		if err := a.stageMocks(context.Background(), params, nil, nil); err != nil {
			t.Fatalf("stageMocks: %v", err)
		}
		want := []string{"clear", "swap", "install:test-1"}
		if !slices.Equal(p.events, want) {
			t.Fatalf("stageMocks event order = %v, want %v", p.events, want)
		}
		if p.lastTestID != "test-1" || !p.lastTolerateKey || p.lastPropagated["x-prop-trace"] != "abc" || !slices.Equal(p.lastExcused, []string{"x-apm-span"}) {
			t.Fatalf("unexpected installed rules: testID=%q tolerate=%v prop=%v excused=%v", p.lastTestID, p.lastTolerateKey, p.lastPropagated, p.lastExcused)
		}
	})

	t.Run("window_swap_failure_clears_and_never_installs", func(t *testing.T) {
		wantErr := errors.New("window swap failed")
		p := &absentRulesOrderProxy{swapErr: wantErr}
		a := &Agent{logger: zap.NewNop(), Proxy: p}
		a.clientMocks.Store(uint64(0), &ClientMockStorage{})

		params := models.MockFilterParams{
			AfterTime:                t0,
			BeforeTime:               t0.Add(time.Second),
			OpenTestID:               "test-2",
			AbsentPropagatedHeaders:  map[string]string{"x-prop-trace": "xyz"},
			ExcusedAbsentHeaderNames: []string{"x-apm-span"},
			TolerateAbsentHeaderKeys: true,
		}
		err := a.stageMocks(context.Background(), params, nil, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("stageMocks error = %v, want %v", err, wantErr)
		}
		want := []string{"clear", "swap"}
		if !slices.Equal(p.events, want) {
			t.Fatalf("stageMocks event order on swap failure = %v, want %v", p.events, want)
		}
		if p.lastTolerateKey || p.lastTestID != "" {
			t.Fatalf("failed stageMocks must not install incoming rules: testID=%q tolerate=%v", p.lastTestID, p.lastTolerateKey)
		}
	})

	t.Run("set_staging_clears_before_swap_without_install", func(t *testing.T) {
		p := &absentRulesOrderProxy{}
		a := &Agent{logger: zap.NewNop(), Proxy: p}
		a.clientMocks.Store(uint64(0), &ClientMockStorage{})

		params := models.MockFilterParams{
			AfterTime:  models.BaseTime,
			BeforeTime: t0,
		}
		if params.BeginsTestVariables() {
			t.Fatal("set-staging params must report BeginsTestVariables() == false")
		}
		if err := a.stageMocks(context.Background(), params, nil, nil); err != nil {
			t.Fatalf("stageMocks: %v", err)
		}
		want := []string{"clear", "swap"}
		if !slices.Equal(p.events, want) {
			t.Fatalf("set-staging event order = %v, want %v", p.events, want)
		}
	})
}
