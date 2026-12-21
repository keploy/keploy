package http_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestPass1AbsentHeaderFallback_GiantCoarseKeepsStrictFirst verifies that on
// the giant coarse-cohort path (>4096 recordings sharing the dynamic-id shape,
// Failure Mode A), strict SchemaMatch including coarse autoURLDynamic still
// runs before the Pass-1 absent-header-key fallback — matching both the
// resident arm and the flag-OFF giant arm — and that the deferred fallback
// still serves the resident exact recording when coarse dynamic-id finds no
// strict survivor.
func TestPass1AbsentHeaderFallback_GiantCoarseKeepsStrictFirst(t *testing.T) {
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return !models.IsProtectedHeader(name)
	})
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	t.Run("coarse_dynamic_id_beats_fallback", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 4300)
		for i := 0; i < 80; i++ {
			pool = append(pool, makeHTTPWindowMock(fmt.Sprintf("pad-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond)))
		}
		for i := 0; i < 4200; i++ {
			pool = append(pool, makeHTTPWindowMock(fmt.Sprintf("acc-g-%05d", i), "GET", fmt.Sprintf("http://api.internal/users/%d", 100000+i), `{"from":"dyn"}`, base.Add(time.Hour+time.Duration(i+1)*time.Millisecond)))
		}
		winStart, winEnd := base.Add(3*time.Hour), base.Add(3*time.Hour+time.Second)
		own := func() *models.Mock {
			m := makeHTTPWindowMock("own-777", "GET", "http://api.internal/users/777", `{"from":"own"}`, winStart.Add(100*time.Millisecond))
			m.Spec.HTTPReq.Header["X-Trace-Flag"] = "1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = models.ConsumeReuse
			return m
		}
		type res struct {
			ok   bool
			name string
		}
		run := func(tolerate bool) (unl, gnt res, resident int) {
			unlim, winMM, win := buildExpectRefusedWindowPair(t, base, pool, winStart, winEnd, 64<<10)
			unlim.SetFilteredMocksWithMappingWindow([]*models.Mock{own()}, nil, winStart, winEnd)
			winMM.SetFilteredMocksWithMappingWindow([]*models.Mock{own()}, nil, winStart, winEnd)
			unlim.SetOpenTestAbsentHeaderRules("t-777", nil, nil, nil, nil, tolerate)
			winMM.SetOpenTestAbsentHeaderRules("t-777", nil, nil, nil, nil, tolerate)
			if unlim.TolerateAbsentHeaderKeys() != tolerate || winMM.TolerateAbsentHeaderKeys() != tolerate {
				t.Fatalf("tolerance not installed (%v): unlim=%v win=%v", tolerate, unlim.TolerateAbsentHeaderKeys(), winMM.TolerateAbsentHeaderKeys())
			}
			hdrs := func() http.Header { return http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}} }
			uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/users/777", hdrs(), nil, unlim, unlim, nil, true, false)
			gOk, gStub, _, _, gErr := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/users/777", hdrs(), nil, winMM, winMM, nil, true, false)
			if uErr != nil || gErr != nil {
				t.Fatalf("errs: %v %v", uErr, gErr)
			}
			nm := func(m *models.Mock) string {
				if m == nil {
					return "<nil>"
				}
				return m.Name
			}
			return res{uOk, nm(uStub)}, res{gOk, nm(gStub)}, win.Stats().ResidentMocks
		}
		offU, offG, resOff := run(false)
		onU, onG, resOn := run(true)
		if resOff >= 4200 || resOn >= 4200 {
			t.Fatalf("coarse cohort was admitted: test did not reach giant path (resOff=%d resOn=%d)", resOff, resOn)
		}
		if !offU.ok || !offG.ok || !onU.ok {
			t.Fatalf("expected strict dynamic-id pass to serve (off resident=%+v, off giant=%+v, on resident=%+v)", offU, offG, onU)
		}
		if offU.name != offG.name {
			t.Errorf("flag OFF: resident arm served %q, giant arm served %q", offU.name, offG.name)
		}
		if onG.name != onU.name {
			t.Errorf("flag ON: giant arm served %q, resident arm served %q (strict-first broken on giant path)", onG.name, onU.name)
		}
		if onG.name != offG.name {
			t.Errorf("flag ON changed strictly served call on giant path: off=%q on=%q", offG.name, onG.name)
		}
	})

	t.Run("deferred_fallback_serves_when_coarse_dynamic_id_misses", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 4300)
		for i := 0; i < 80; i++ {
			pool = append(pool, makeHTTPWindowMock(fmt.Sprintf("pad-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond)))
		}
		// Coarse cohort shares /users/{id} shape, but every recording requires
		// X-Coarse-Only so strict coarse dynamic-ID matching misses with phase schema.
		for i := 0; i < 4200; i++ {
			m := makeHTTPWindowMock(fmt.Sprintf("acc-g-%05d", i), "GET", fmt.Sprintf("http://api.internal/users/%d", 100000+i), `{"from":"dyn"}`, base.Add(time.Hour+time.Duration(i+1)*time.Millisecond))
			m.Spec.HTTPReq.Header["X-Coarse-Only"] = "1"
			pool = append(pool, m)
		}
		winStart, winEnd := base.Add(3*time.Hour), base.Add(3*time.Hour+time.Second)
		own := makeHTTPWindowMock("own-777", "GET", "http://api.internal/users/777", `{"from":"own"}`, winStart.Add(100*time.Millisecond))
		own.Spec.HTTPReq.Header["X-Trace-Flag"] = "1"
		own.TestModeInfo.Lifetime = models.LifetimePerTest
		own.TestModeInfo.Consume = models.ConsumeReuse

		_, winMM, win := buildExpectRefusedWindowPair(t, base, pool, winStart, winEnd, 64<<10)
		winMM.SetFilteredMocksWithMappingWindow([]*models.Mock{own}, nil, winStart, winEnd)
		winMM.SetOpenTestAbsentHeaderRules("t-777-fb", nil, nil, nil, nil, true)
		if win.Stats().ResidentMocks >= 4200 {
			t.Fatalf("coarse cohort was admitted: test did not reach giant path (%d)", win.Stats().ResidentMocks)
		}

		hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
		gOk, gStub, _, _, gErr := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/users/777", hdrs, nil, winMM, winMM, nil, true, false)
		if gErr != nil {
			t.Fatalf("match err: %v", gErr)
		}
		if !gOk || gStub == nil || gStub.Name != "own-777" {
			t.Fatalf("deferred Pass-1 fallback on giant Failure Mode A: got ok=%v stub=%v, want own-777", gOk, gStub)
		}
	})
}
