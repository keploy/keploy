package agent

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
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

type exactAbsentRulesOrderProxy struct {
	absentRulesOrderProxy
	settledProxy
	serveErr error
}

func (p *exactAbsentRulesOrderProxy) ServeExactTest(test string, _ []*models.Mock) error {
	p.events = append(p.events, "serve:"+test)
	return p.serveErr
}

func (p *exactAbsentRulesOrderProxy) ServeExactPool(_ string, _ []string) error {
	p.events = append(p.events, "pool")
	return nil
}

func (p *exactAbsentRulesOrderProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return "", nil, nil, true
}

var (
	_ coreAgent.ExactServer                     = (*exactAbsentRulesOrderProxy)(nil)
	_ coreAgent.AbsentHeaderKeysToleratorSetter = (*exactAbsentRulesOrderProxy)(nil)
)

// TestServeKeployTestExactly_AbsentHeaderRulesAndTolerateOrder verifies that
// serveKeployTestExactly clears prior absent-header rules before swapping to
// the test's exact view, installs TolerateAbsentHeaderKeys after the swap when
// KEPLOY_PROVEN is unset, never installs on swap failure, always forces
// tolerateAbsentKeys=false under KEPLOY_PROVEN=1, and clears on pool calls.
func TestServeKeployTestExactly_AbsentHeaderRulesAndTolerateOrder(t *testing.T) {
	t.Run("non_proven_clears_before_serve_and_installs_tolerate_after", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := &exactAbsentRulesOrderProxy{}
		a := &Agent{logger: zap.NewNop(), Proxy: p, Hooks: &countHooks{}}
		a.clientMocks.Store(uint64(0), &ClientMockStorage{})

		params := models.MockFilterParams{
			OpenTestID:               "test-1",
			AbsentPropagatedHeaders:  map[string]string{"x-prop-trace": "abc"},
			ExcusedAbsentHeaderNames: []string{"x-apm-span"},
			TolerateAbsentHeaderKeys: true,
			Exact:                    &models.ExactServing{Test: "test-1"},
		}
		if err := a.serveKeployTestExactly(context.Background(), params, nil); err != nil {
			t.Fatalf("serveKeployTestExactly: %v", err)
		}
		want := []string{"clear", "serve:test-1", "install:test-1"}
		if !slices.Equal(p.events, want) {
			t.Fatalf("event order = %v, want %v", p.events, want)
		}
		if p.lastTestID != "test-1" || !p.lastTolerateKey || p.lastPropagated["x-prop-trace"] != "abc" || !slices.Equal(p.lastExcused, []string{"x-apm-span"}) {
			t.Fatalf("unexpected installed rules: testID=%q tolerate=%v prop=%v excused=%v", p.lastTestID, p.lastTolerateKey, p.lastPropagated, p.lastExcused)
		}

		// Subsequent pool call clears absent-header rules and tolerance.
		poolParams := models.MockFilterParams{Exact: &models.ExactServing{}}
		if err := a.serveKeployTestExactly(context.Background(), poolParams, nil); err != nil {
			t.Fatalf("serveKeployTestExactly pool: %v", err)
		}
		if p.lastTolerateKey || p.lastTestID != "" {
			t.Fatalf("pool call did not clear absent-header rules: testID=%q tolerate=%v", p.lastTestID, p.lastTolerateKey)
		}
	})

	t.Run("serve_error_clears_and_never_installs", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		wantErr := errors.New("serve exact test failed")
		p := &exactAbsentRulesOrderProxy{serveErr: wantErr}
		a := &Agent{logger: zap.NewNop(), Proxy: p, Hooks: &countHooks{}}
		a.clientMocks.Store(uint64(0), &ClientMockStorage{})

		params := models.MockFilterParams{
			OpenTestID:               "test-2",
			TolerateAbsentHeaderKeys: true,
			Exact:                    &models.ExactServing{Test: "test-2"},
		}
		err := a.serveKeployTestExactly(context.Background(), params, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("serveKeployTestExactly err = %v, want %v", err, wantErr)
		}
		want := []string{"clear", "serve:test-2"}
		if !slices.Equal(p.events, want) {
			t.Fatalf("event order on error = %v, want %v", p.events, want)
		}
		if p.lastTolerateKey || p.lastTestID != "" {
			t.Fatalf("failed serve must not install rules: testID=%q tolerate=%v", p.lastTestID, p.lastTolerateKey)
		}
	})

	t.Run("proven_forces_tolerate_false", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		p := &exactAbsentRulesOrderProxy{}
		a := &Agent{logger: zap.NewNop(), Proxy: p, Hooks: &countHooks{}}
		a.clientMocks.Store(uint64(0), &ClientMockStorage{})

		params := models.MockFilterParams{
			OpenTestID:               "test-3",
			ExcusedAbsentHeaderNames: []string{"x-apm-span"},
			TolerateAbsentHeaderKeys: true,
			Exact:                    &models.ExactServing{Test: "test-3"},
		}
		if err := a.serveKeployTestExactly(context.Background(), params, nil); err != nil {
			t.Fatalf("serveKeployTestExactly (proven): %v", err)
		}
		if p.lastTolerateKey {
			t.Fatal("KEPLOY_PROVEN=1 must force tolerateAbsentKeys=false")
		}
		if p.lastTestID != "test-3" || !slices.Equal(p.lastExcused, []string{"x-apm-span"}) {
			t.Fatalf("unexpected rules under proven: testID=%q excused=%v", p.lastTestID, p.lastExcused)
		}
	})
}
