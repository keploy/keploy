package http_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeStartupBootMock(name, method, rawURL string, status int, body string, epoch int, ts time.Time, lifetime models.Lifetime, consume models.ConsumeMode) *models.Mock {
	md := map[string]string{
		"type":                      "mocks",
		models.BootEpochMetadataKey: strconv.Itoa(epoch),
	}
	if lifetime == models.LifetimeSession {
		md["type"] = "config"
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: md,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: map[string]string{"Host": "config-service.internal", "Accept": "application/json"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       body,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        lifetime,
			LifetimeDerived: true,
			Consume:         consume,
		},
	}
	return m
}

// TestStartupBootEpoch_HTTPBothInstancesGetLastBoot200 is the red-first
// regression test for multi-boot startup recordings: two identical startup
// HTTP mocks where boot 0 answered 500 (crashed) and boot 1 answered 200
// (succeeded). Both the first app instance and a restarted app instance must
// receive 200 (never boot 0's 500), while a call recorded only in boot 0 still
// falls back to boot 0. Verified across both KEPLOY_PROVEN modes and across
// single-consume (POST), stateful cursor-saturate (GET), and session/config
// startup mocks.
func TestStartupBootEpoch_HTTPBothInstancesGetLastBoot200(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 57, 0, time.UTC)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	type variant struct {
		name      string
		method    string
		lifetime  models.Lifetime
		consume   models.ConsumeMode
		stageMode string // "three_tier", "initial_filtered", "initial_session"
		needRearm bool
	}
	variants := []variant{
		{
			name:      "three_tier_single_consume_post_with_rearm",
			method:    "POST",
			lifetime:  models.LifetimePerTest,
			consume:   models.ConsumeReuse,
			stageMode: "three_tier",
			needRearm: true,
		},
		{
			name:      "initial_staging_filtered_post_with_rearm",
			method:    "POST",
			lifetime:  models.LifetimePerTest,
			consume:   models.ConsumeReuse,
			stageMode: "initial_filtered",
			needRearm: true,
		},
		{
			name:      "session_cursor_saturate_get",
			method:    "GET",
			lifetime:  models.LifetimeSession,
			consume:   models.ConsumeCursorSaturate,
			stageMode: "initial_session",
			needRearm: false,
		},
		{
			name:      "session_config_get",
			method:    "GET",
			lifetime:  models.LifetimeSession,
			consume:   models.ConsumeReuse,
			stageMode: "initial_session",
			needRearm: false,
		},
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			for _, v := range variants {
				t.Run(v.name, func(t *testing.T) {
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(func() { mm.Close() })

					boot0Err := makeStartupBootMock(
						"mock-boot0-500", v.method, "http://config-service.internal/v1/bootstrap-config",
						500, `{"error":"internal"}`, 0, base, v.lifetime, v.consume,
					)
					boot0Only := makeStartupBootMock(
						"mock-boot0-only", "GET", "http://config-service.internal/cold-bootstrap",
						200, `{"cold":true}`, 0, base.Add(10*time.Millisecond), v.lifetime, v.consume,
					)
					boot1OK := makeStartupBootMock(
						"mock-boot1-200", v.method, "http://config-service.internal/v1/bootstrap-config",
						200, `{"version":42}`, 1, base.Add(2*time.Minute), v.lifetime, v.consume,
					)

					mocks := []*models.Mock{boot0Err, boot0Only, boot1OK}
					switch v.stageMode {
					case "three_tier":
						mm.SetMocksWithWindowThreeTier(nil, nil, mocks, models.BaseTime, base.Add(time.Hour))
					case "initial_filtered":
						mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
					case "initial_session":
						mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(time.Hour))
					default:
						t.Fatalf("unknown stageMode %q", v.stageMode)
					}

					// First app instance: must get boot 1's HTTP 200, never boot 0's 500.
					ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, v.method, "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
					if err1 != nil || !ok1 || got1 == nil {
						t.Fatalf("first instance match failed: ok=%v err=%v", ok1, err1)
					}
					if got1.Spec.HTTPResp.StatusCode != 200 || got1.Name != "mock-boot1-200" {
						t.Fatalf("first instance got %s (HTTP %d), want mock-boot1-200 (HTTP 200)", got1.Name, got1.Spec.HTTPResp.StatusCode)
					}

					// Fallback: call present only in boot 0 still matches boot 0.
					okFb, gotFb, _, _, errFb := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/cold-bootstrap", hdrs, nil, mm, mm, nil, true, true)
					if errFb != nil || !okFb || gotFb == nil || gotFb.Name != "mock-boot0-only" {
						t.Fatalf("boot 0 fallback failed: ok=%v got=%v err=%v", okFb, gotFb, errFb)
					}

					// Restarted app instance: re-arm if single-consume, or serve directly if reusable.
					if v.needRearm {
						if err := mm.RearmAppStart(); err != nil {
							t.Fatalf("RearmAppStart: %v", err)
						}
					}
					ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, v.method, "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
					if err2 != nil || !ok2 || got2 == nil {
						t.Fatalf("restarted instance match failed: ok=%v err=%v", ok2, err2)
					}
					if got2.Spec.HTTPResp.StatusCode != 200 || got2.Name != "mock-boot1-200" {
						t.Fatalf("restarted instance got %s (HTTP %d), want mock-boot1-200 (HTTP 200)", got2.Name, got2.Spec.HTTPResp.StatusCode)
					}
				})
			}
		})
	}
}

// TestStartupBootEpoch_StatefulCursorStaysWithinLastBoot verifies that when
// boot 0 recorded a 500 and boot 1 recorded two sequential 200 responses
// (v1 then v2) for the same stateful GET call, the cursor serves v1 -> v2 -> v2
// in both KEPLOY_PROVEN modes without ever pulling boot 0's 500 ahead of boot 1.
func TestStartupBootEpoch_StatefulCursorStaysWithinLastBoot(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 57, 0, time.UTC)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })

			boot0Err := makeStartupBootMock("boot0-500", "GET", "http://config-service.internal/cfg", 500, `{"v":0}`, 0, base, models.LifetimeSession, models.ConsumeCursorSaturate)
			boot1V1 := makeStartupBootMock("boot1-v1", "GET", "http://config-service.internal/cfg", 200, `{"v":1}`, 1, base.Add(1*time.Minute), models.LifetimeSession, models.ConsumeCursorSaturate)
			boot1V2 := makeStartupBootMock("boot1-v2", "GET", "http://config-service.internal/cfg", 200, `{"v":2}`, 1, base.Add(1*time.Minute+time.Second), models.LifetimeSession, models.ConsumeCursorSaturate)

			mm.SetMocksWithWindow(nil, []*models.Mock{boot0Err, boot1V1, boot1V2}, models.BaseTime, base.Add(time.Hour))

			wantSeq := []string{"boot1-v1", "boot1-v2", "boot1-v2"}
			for i, wantName := range wantSeq {
				ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/cfg", hdrs, nil, mm, mm, nil, true, true)
				if err != nil || !ok || got == nil {
					t.Fatalf("call %d failed: ok=%v err=%v", i+1, ok, err)
				}
				if got.Name != wantName || got.Spec.HTTPResp.StatusCode != 200 {
					t.Fatalf("call %d got %s (HTTP %d), want %s (HTTP 200)", i+1, got.Name, got.Spec.HTTPResp.StatusCode, wantName)
				}
			}
		})
	}
}

// TestStartupBootEpoch_CrossTierReclassedSessionBeatsPerTestBoot0 pins the
// cross-tier, cross-lifetime case where curation reclassed boot 1's good
// startup answer (G) to LifetimeSession (unfiltered) while boot 0's failing
// 500 stayed stated LifetimePerTest (filtered/startup). Both during initial
// staging (with and without RearmAppStart) and after test 1 opens (when
// transitionBootStartup separates startup from unfiltered), boot 1's
// reclassed 200 must beat boot 0's 500, boot-0-only calls must still fall
// back to boot 0, post-cutoff session mocks must not jump ahead of boot 1,
// and an open test's own mock must still beat startup mocks.
func TestStartupBootEpoch_CrossTierReclassedSessionBeatsPerTestBoot0(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 57, 0, time.UTC)
	bootCutoff := base.Add(3 * time.Minute)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SeedStartupCutoff(bootCutoff)

			// Boot 0 stated per-test cursor mock answering 500 (in filtered).
			boot0Err := makeStartupBootMock(
				"mock-boot0-500", "GET", "http://config-service.internal/v1/bootstrap-config",
				500, `{"error":"internal"}`, 0, base, models.LifetimePerTest, models.ConsumeCursorSaturate,
			)
			boot0Err.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest

			// Boot 0-only startup mock (no boot 1 twin; fallback must still find it).
			boot0Only := makeStartupBootMock(
				"mock-boot0-only", "GET", "http://config-service.internal/cold-bootstrap",
				200, `{"cold":true}`, 0, base.Add(5*time.Second), models.LifetimePerTest, models.ConsumeCursorSaturate,
			)
			boot0Only.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest

			// Boot 1 good answer reclassed by curation to LifetimeSession (in unfiltered,
			// recorded BEFORE bootCutoff).
			boot1Reclassed := makeStartupBootMock(
				"mock-boot1-reclassed-200", "GET", "http://config-service.internal/v1/bootstrap-config",
				200, `{"version":42}`, 1, base.Add(90*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
			)

			// Post-cutoff session mock with higher boot epoch 2: must NOT jump ahead
			// of pre-cutoff boot 1 startup mock.
			postCutoffBoot2 := makeStartupBootMock(
				"mock-postcutoff-boot2", "GET", "http://config-service.internal/v1/bootstrap-config",
				200, `{"version":999}`, 2, bootCutoff.Add(30*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
			)

			// Second startup URL with NO post-cutoff mock, verifying restart
			// WITHOUT RearmAppStart also keeps serving boot 1's 200 across tiers.
			boot0ReuseErr := makeStartupBootMock(
				"mock-boot0-reuse-500", "GET", "http://config-service.internal/v1/bootstrap-reuse",
				500, `{"error":"internal"}`, 0, base.Add(1*time.Second), models.LifetimePerTest, models.ConsumeCursorSaturate,
			)
			boot0ReuseErr.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			boot1ReuseOK := makeStartupBootMock(
				"mock-boot1-reuse-200", "GET", "http://config-service.internal/v1/bootstrap-reuse",
				200, `{"version":7}`, 1, base.Add(91*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
			)

			filtered := []*models.Mock{boot0Err, boot0Only, boot0ReuseErr}
			unfiltered := []*models.Mock{boot1Reclassed, postCutoffBoot2, boot1ReuseOK}

			// Initial BaseTime staging (pre-first-test boot).
			mm.SetMocksWithWindow(filtered, unfiltered, models.BaseTime, bootCutoff.Add(time.Hour))

			// 1. First instance gets boot 1's reclassed 200 across tiers & lifetimes
			// (postCutoffBoot2 does NOT jump ahead of pre-cutoff boot 1).
			ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
			if err1 != nil || !ok1 || got1 == nil {
				t.Fatalf("instance 1 failed: ok=%v err=%v", ok1, err1)
			}
			if got1.Name != "mock-boot1-reclassed-200" || got1.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("instance 1 got %s (HTTP %d), want mock-boot1-reclassed-200 (HTTP 200)", got1.Name, got1.Spec.HTTPResp.StatusCode)
			}

			// 2. Fallback: boot-0-only call still matches boot 0.
			okFb, gotFb, _, _, errFb := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/cold-bootstrap", hdrs, nil, mm, mm, nil, true, true)
			if errFb != nil || !okFb || gotFb == nil || gotFb.Name != "mock-boot0-only" {
				t.Fatalf("boot 0 fallback failed: ok=%v got=%v err=%v", okFb, gotFb, errFb)
			}

			// 3a. Restarted instance WITHOUT RearmAppStart saturates on boot 1's 200
			// when no post-cutoff stateful mock shares the URL.
			for attempt := 1; attempt <= 2; attempt++ {
				okR, gotR, _, _, errR := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-reuse", hdrs, nil, mm, mm, nil, true, true)
				if errR != nil || !okR || gotR == nil || gotR.Name != "mock-boot1-reuse-200" {
					t.Fatalf("reuse attempt %d (no rearm) got (%v, %v, %v), want mock-boot1-reuse-200", attempt, okR, gotR, errR)
				}
			}

			// 3b. When a post-cutoff session mock shares the stateful URL and no
			// RearmAppStart resets the cursor, the second call advances to the
			// post-cutoff mock (never falling back to boot 0's 500).
			ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
			if err2 != nil || !ok2 || got2 == nil {
				t.Fatalf("second stateful call failed: ok=%v err=%v", ok2, err2)
			}
			if got2.Name != "mock-postcutoff-boot2" || got2.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("second stateful call got %s (HTTP %d), want mock-postcutoff-boot2 (HTTP 200)", got2.Name, got2.Spec.HTTPResp.StatusCode)
			}

			// 4. Restarted instance WITH RearmAppStart (resets cursors & re-stages startup)
			// resets back to boot 1's 200.
			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("RearmAppStart: %v", err)
			}
			ok3, got3, _, _, err3 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
			if err3 != nil || !ok3 || got3 == nil {
				t.Fatalf("restart (with rearm) failed: ok=%v err=%v", ok3, err3)
			}
			if got3.Name != "mock-boot1-reclassed-200" || got3.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("restart (with rearm) got %s (HTTP %d), want mock-boot1-reclassed-200 (HTTP 200)", got3.Name, got3.Spec.HTTPResp.StatusCode)
			}

			// 5. After test 1 opens (transitionBootStartup keeps boot0ReuseErr in m.startup
			// while boot1ReuseOK lives only in m.unfiltered): cross-tier matching
			// must still prefer boot 1's reclassed 200 over boot 0's 500, while test 1's
			// own per-test recording on the EXACT SAME URL must still beat boot 1's
			// higher-epoch startup mock (owned open-test precedence).
			sharedBoot0 := makeStartupBootMock(
				"mock-shared-boot0-500", "GET", "http://config-service.internal/v1/shared-owned",
				500, `{"error":"boot0"}`, 0, base.Add(2*time.Second), models.LifetimePerTest, models.ConsumeReuse,
			)
			sharedBoot0.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			sharedBoot1 := makeStartupBootMock(
				"mock-shared-boot1-200", "GET", "http://config-service.internal/v1/shared-owned",
				200, `{"version":1}`, 1, base.Add(62*time.Second), models.LifetimeSession, models.ConsumeReuse,
			)
			test1Own := makeStartupBootMock(
				"mock-test1-own", "GET", "http://config-service.internal/v1/shared-owned",
				200, `{"own":true}`, 0, bootCutoff.Add(time.Second), models.LifetimePerTest, models.ConsumeReuse,
			)
			test1Own.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			mm.SetMocksWithWindow(
				[]*models.Mock{boot0Err, boot0Only, boot0ReuseErr, sharedBoot0, test1Own},
				append(unfiltered, sharedBoot1),
				bootCutoff,
				bootCutoff.Add(10*time.Second),
			)

			ok4, got4, _, _, err4 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-reuse", hdrs, nil, mm, mm, nil, true, true)
			if err4 != nil || !ok4 || got4 == nil {
				t.Fatalf("post-test1-open cross-tier match failed: ok=%v err=%v", ok4, err4)
			}
			if got4.Name != "mock-boot1-reuse-200" || got4.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("post-test1-open cross-tier got %s (HTTP %d), want mock-boot1-reuse-200 (HTTP 200)", got4.Name, got4.Spec.HTTPResp.StatusCode)
			}

			okOwn, gotOwn, _, _, errOwn := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/shared-owned", hdrs, nil, mm, mm, nil, true, true)
			if errOwn != nil || !okOwn || gotOwn == nil || gotOwn.Name != "mock-test1-own" {
				t.Fatalf("test 1 own mock on competing URL failed: ok=%v got=%v err=%v", okOwn, gotOwn, errOwn)
			}
		})
	}
}

// TestStartupBootEpoch_StatedPerTestCursorBothBootsAndRearm verifies that
// when both boot 0 (HTTP 500) and boot 1 (HTTP 200) retain stated per-test
// lifetime with cursor consumption (no reclassing), boot 1's 200 is served
// to the first instance, to a restart without RearmAppStart, and to a
// restart after RearmAppStart in both KEPLOY_PROVEN modes.
func TestStartupBootEpoch_StatedPerTestCursorBothBootsAndRearm(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 57, 0, time.UTC)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })

			boot0Err := makeStartupBootMock(
				"mock-boot0-500", "GET", "http://config-service.internal/v1/bootstrap-config",
				500, `{"error":"internal"}`, 0, base, models.LifetimePerTest, models.ConsumeCursorSaturate,
			)
			boot0Err.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			boot1OK := makeStartupBootMock(
				"mock-boot1-200", "GET", "http://config-service.internal/v1/bootstrap-config",
				200, `{"version":42}`, 1, base.Add(time.Minute), models.LifetimePerTest, models.ConsumeCursorSaturate,
			)
			boot1OK.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest

			mm.SetMocksWithWindow([]*models.Mock{boot0Err, boot1OK}, nil, models.BaseTime, base.Add(time.Hour))

			// Instance 1 -> boot 1 200 (marked used with no test open, not deleted).
			ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
			if err1 != nil || !ok1 || got1 == nil || got1.Name != "mock-boot1-200" || got1.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("instance 1 got (%v, %v, %v), want mock-boot1-200 (200)", ok1, got1, err1)
			}

			// Restart without RearmAppStart -> still boot 1 200.
			ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
			if err2 != nil || !ok2 || got2 == nil || got2.Name != "mock-boot1-200" || got2.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("restart (no rearm) got (%v, %v, %v), want mock-boot1-200 (200)", ok2, got2, err2)
			}

			// Restart with RearmAppStart -> still boot 1 200.
			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("RearmAppStart: %v", err)
			}
			ok3, got3, _, _, err3 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/bootstrap-config", hdrs, nil, mm, mm, nil, true, true)
			if err3 != nil || !ok3 || got3 == nil || got3.Name != "mock-boot1-200" || got3.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("restart (with rearm) got (%v, %v, %v), want mock-boot1-200 (200)", ok3, got3, err3)
			}
		})
	}
}

// TestStartupBootEpoch_ProvenVariableStartupMockPrefersLatestBoot verifies that
// under KEPLOY_PROVEN=1, startup HTTP mocks carrying Spec.Variables still
// prefer boot 1's reclassed session 200 over boot 0's per-test 500.
func TestStartupBootEpoch_ProvenVariableStartupMockPrefersLatestBoot(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 9, 11, 20, 0, 0, time.UTC)
	cutoff := base.Add(5 * time.Minute)
	ctx := context.Background()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SeedStartupCutoff(cutoff)

	boot0 := makeStartupBootMock(
		"boot0-var-500", "GET", "http://config-service.internal/v1/var-bootstrap",
		500, `{"err":"boot0"}`, 0, base, models.LifetimePerTest, models.ConsumeCursorSaturate,
	)
	boot0.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	boot0.Spec.HTTPReq.Header["X-Req-Id"] = "req-boot0"
	boot0.Spec.Variables = models.MockVariables{"reqId": {Recorded: "req-boot0", Bind: "header.X-Req-Id"}}

	boot1 := makeStartupBootMock(
		"boot1-var-200", "GET", "http://config-service.internal/v1/var-bootstrap",
		200, `{"ok":"boot1"}`, 1, base.Add(time.Minute), models.LifetimeSession, models.ConsumeCursorSaturate,
	)
	boot1.Spec.HTTPReq.Header["X-Req-Id"] = "req-boot1"
	boot1.Spec.Variables = models.MockVariables{"reqId": {Recorded: "req-boot1", Bind: "header.X-Req-Id"}}

	mm.SetMocksWithWindow([]*models.Mock{boot0}, []*models.Mock{boot1}, models.BaseTime, cutoff.Add(time.Hour))

	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}, "X-Req-Id": {"req-live-1"}}
	ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/var-bootstrap", hdrs, nil, mm, mm, nil, true, true)
	if err != nil || !ok || got == nil {
		t.Fatalf("variable startup match failed: ok=%v got=%v err=%v", ok, got, err)
	}
	if got.Name != "boot1-var-200" || got.Spec.HTTPResp.StatusCode != 200 {
		t.Fatalf("variable startup match got %s (HTTP %d), want boot1-var-200 (200)", got.Name, got.Spec.HTTPResp.StatusCode)
	}
}

// TestStartupBootEpoch_PostCutoffSessionCursorReachableAfterLatestBoot verifies
// that excluding boot 0's pre-cutoff 500 from stateful cursor groups never
// drops post-cutoff session mocks (whether untagged/epoch 0 or from a mid-test
// restart at epoch 2) in either KEPLOY_PROVEN mode.
func TestStartupBootEpoch_PostCutoffSessionCursorReachableAfterLatestBoot(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 25, 0, 0, time.UTC)
	cutoff := base.Add(5 * time.Minute)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SeedStartupCutoff(cutoff)

			boot0 := makeStartupBootMock(
				"boot0-500", "GET", "http://config-service.internal/v1/stateful-cfg",
				500, `{"v":0}`, 0, base, models.LifetimeSession, models.ConsumeCursorSaturate,
			)
			boot1 := makeStartupBootMock(
				"boot1-200", "GET", "http://config-service.internal/v1/stateful-cfg",
				200, `{"v":1}`, 1, base.Add(time.Minute), models.LifetimeSession, models.ConsumeCursorSaturate,
			)
			postUntagged := makeStartupBootMock(
				"post-untagged-200", "GET", "http://config-service.internal/v1/stateful-cfg",
				200, `{"v":2}`, 0, cutoff.Add(10*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
			)
			delete(postUntagged.Spec.Metadata, models.BootEpochMetadataKey)
			postBoot2 := makeStartupBootMock(
				"post-boot2-200", "GET", "http://config-service.internal/v1/stateful-cfg",
				200, `{"v":3}`, 2, cutoff.Add(30*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
			)

			mm.SetMocksWithWindow(nil, []*models.Mock{boot0, boot1, postUntagged, postBoot2}, models.BaseTime, cutoff.Add(time.Hour))

			// Call 1 (startup): boot 1's 200 (never boot 0's 500).
			ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/stateful-cfg", hdrs, nil, mm, mm, nil, true, true)
			if err1 != nil || !ok1 || got1 == nil || got1.Name != "boot1-200" {
				t.Fatalf("call 1 got (%v, %v, %v), want boot1-200", ok1, got1, err1)
			}

			// Open test 1 window: calls 2 & 3 must advance to post-untagged-200 then post-boot2-200.
			mm.SetMocksWithWindow(nil, []*models.Mock{boot0, boot1, postUntagged, postBoot2}, cutoff, cutoff.Add(time.Minute))
			ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/stateful-cfg", hdrs, nil, mm, mm, nil, true, true)
			if err2 != nil || !ok2 || got2 == nil || got2.Name != "post-untagged-200" {
				t.Fatalf("call 2 got (%v, %v, %v), want post-untagged-200", ok2, got2, err2)
			}
			ok3, got3, _, _, err3 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/stateful-cfg", hdrs, nil, mm, mm, nil, true, true)
			if err3 != nil || !ok3 || got3 == nil || got3.Name != "post-boot2-200" {
				t.Fatalf("call 3 got (%v, %v, %v), want post-boot2-200", ok3, got3, err3)
			}
		})
	}
}

// TestStartupBootEpoch_OwnedOpenTestCursorSpansRestartWithoutS12 verifies that
// even without background rules (!s12), an open test's own stateful cursor
// sequence spanning a container restart (epoch 0 -> epoch 1) serves both owned
// recordings in order.
func TestStartupBootEpoch_OwnedOpenTestCursorSpansRestartWithoutS12(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 9, 11, 28, 0, 0, time.UTC)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })

	// Stage own0 (epoch 0) and own1 (epoch 1) as cursor-saturating mocks owned
	// by the open test window (present in filtered so OwnedByOpenTest==true)
	// with LifetimeSession (also in unfiltered so UpdateUnFilteredMock retains
	// own0 on call 1 instead of deleting it from filtered). Without
	// ServeExactBackground (!s12) and wrapped with zeroCutoffMockDB
	// (StartupCutoffOf()==zero), call 2 sees fits=[own0, own1] with first=own0
	// (wantEpoch=0 => epochOK(own1)==false). Without the !s12
	// (own != nil && own(m)) exemption in statefulBand, own1 is dropped and
	// call 2 saturates on own0 instead of advancing to own1.
	own0 := makeStartupBootMock(
		"own-ep0", "GET", "http://config-service.internal/v1/own-seq",
		200, `{"step":1}`, 0, base.Add(1*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
	)
	own1 := makeStartupBootMock(
		"own-ep1", "GET", "http://config-service.internal/v1/own-seq",
		200, `{"step":2}`, 1, base.Add(2*time.Second), models.LifetimeSession, models.ConsumeCursorSaturate,
	)

	mm.SetMocksWithWindow([]*models.Mock{own0, own1}, []*models.Mock{own0, own1}, base, base.Add(10*time.Second))
	mm.SetExactMatching(true)
	wrapped := zeroCutoffMockDB{MockManager: mm}
	ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/own-seq", hdrs, nil, wrapped, wrapped, nil, true, true)
	if err1 != nil || !ok1 || got1 == nil || got1.Name != "own-ep0" {
		t.Fatalf("call 1 got (%v, %v, %v), want own-ep0", ok1, got1, err1)
	}
	ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/own-seq", hdrs, nil, wrapped, wrapped, nil, true, true)
	if err2 != nil || !ok2 || got2 == nil || got2.Name != "own-ep1" {
		t.Fatalf("call 2 got (%v, %v, %v), want own-ep1", ok2, got2, err2)
	}
}

// TestStartupBootEpoch_LaxPassesPreferLatestBoot exercises laxPasses under
// KEPLOY_PROVEN="" (where JSON body key-order differs from the recorded raw
// bytes so keyedExactBody misses and laxPasses must run) and verifies boot 1's
// 200 still beats boot 0's 500 across tiers.
func TestStartupBootEpoch_LaxPassesPreferLatestBoot(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 9, 11, 30, 0, 0, time.UTC)
	cutoff := base.Add(5 * time.Minute)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx := context.Background()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SeedStartupCutoff(cutoff)

	boot0 := makeStartupBootMock(
		"lax-boot0-500", "POST", "http://config-service.internal/v1/lax-boot",
		500, `{"err":"boot0"}`, 0, base, models.LifetimePerTest, models.ConsumeReuse,
	)
	boot0.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	boot0.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	boot0.Spec.HTTPReq.Body = `{"a":1,"b":2}`

	boot1 := makeStartupBootMock(
		"lax-boot1-200", "POST", "http://config-service.internal/v1/lax-boot",
		200, `{"ok":"boot1"}`, 1, base.Add(time.Minute), models.LifetimeSession, models.ConsumeReuse,
	)
	boot1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	boot1.Spec.HTTPReq.Body = `{"a":1,"b":2}`

	// Stage into test-open state so boot0 lives in m.startup while boot1 lives
	// in m.unfiltered; send semantically identical JSON with reordered keys so
	// keyedExactBody misses and laxPasses must rank schemaMatched.
	mm.SetMocksWithWindow([]*models.Mock{boot0}, []*models.Mock{boot1}, models.BaseTime, cutoff.Add(time.Hour))
	mm.SetMocksWithWindow([]*models.Mock{boot0}, []*models.Mock{boot1}, cutoff, cutoff.Add(time.Minute))

	ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/lax-boot", hdrs, []byte(`{"b":2,"a":1}`), mm, mm, nil, true, true)
	if err != nil || !ok || got == nil {
		t.Fatalf("laxPasses match failed: ok=%v got=%v err=%v", ok, got, err)
	}
	if got.Name != "lax-boot1-200" || got.Spec.HTTPResp.StatusCode != 200 {
		t.Fatalf("laxPasses got %s (HTTP %d), want lax-boot1-200 (200)", got.Name, got.Spec.HTTPResp.StatusCode)
	}
}

// TestStartupBootEpoch_S12BackgroundCursorPrefersLatestBoot verifies that under
// S12 background serving (ServeExactBackground), non-owned background cursor
// selection excludes boot 0's pre-cutoff 500 and serves boot 1's 200.
func TestStartupBootEpoch_S12BackgroundCursorPrefersLatestBoot(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 40, 0, 0, time.UTC)
	cutoff := base.Add(5 * time.Minute)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })

			boot0 := makeStartupBootMock(
				"s12-boot0-500", "GET", "http://config-service.internal/v1/s12-bg",
				500, `{"err":"boot0"}`, 0, base, models.LifetimeSession, models.ConsumeCursorSaturate,
			)
			boot1 := makeStartupBootMock(
				"s12-boot1-200", "GET", "http://config-service.internal/v1/s12-bg",
				200, `{"ok":"boot1"}`, 1, base.Add(time.Minute), models.LifetimeSession, models.ConsumeCursorSaturate,
			)
			mm.SeedStartupCutoff(cutoff)
			mm.SetMocksWithWindow(nil, []*models.Mock{boot0, boot1}, models.BaseTime, cutoff.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"s12-boot0-500", "s12-boot1-200"}, nil)
			mm.ServeExactTest("test-1", nil)

			ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/s12-bg", hdrs, nil, mm, mm, nil, true, true)
			if err != nil || !ok || got == nil {
				t.Fatalf("S12 background match failed: ok=%v got=%v err=%v", ok, got, err)
			}
			if got.Name != "s12-boot1-200" || got.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("S12 background got %s (HTTP %d), want s12-boot1-200 (200)", got.Name, got.Spec.HTTPResp.StatusCode)
			}
		})
	}
}

type zeroCutoffMockDB struct {
	*proxy.MockManager
}

func (zeroCutoffMockDB) StartupCutoff() time.Time { return time.Time{} }

// TestStartupBootEpoch_ZeroCutoffStillPrefersLatestBootCrossTier verifies that
// when no startup cutoff has been seeded (StartupCutoffOf == zero), cross-tier
// preferLatestStartupBoot still ranks boot 1's reclassed session 200 ahead of
// boot 0's per-test 500 in both KEPLOY_PROVEN modes.
func TestStartupBootEpoch_ZeroCutoffStillPrefersLatestBootCrossTier(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 45, 0, 0, time.UTC)
	cutoff := base.Add(5 * time.Minute)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })

			boot0 := makeStartupBootMock(
				"zero-cutoff-boot0-500", "GET", "http://config-service.internal/v1/zero-cutoff",
				500, `{"err":"boot0"}`, 0, base, models.LifetimePerTest, models.ConsumeReuse,
			)
			boot0.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			boot1 := makeStartupBootMock(
				"zero-cutoff-boot1-200", "GET", "http://config-service.internal/v1/zero-cutoff",
				200, `{"ok":"boot1"}`, 1, base.Add(time.Minute), models.LifetimeSession, models.ConsumeReuse,
			)
			// Stage across test-open so boot0 stays in m.startup while boot1 lives
			// in m.unfiltered, then present a store reporting StartupCutoff()==zero.
			mm.SeedStartupCutoff(cutoff)
			mm.SetMocksWithWindow([]*models.Mock{boot0}, []*models.Mock{boot1}, models.BaseTime, cutoff.Add(time.Hour))
			mm.SetMocksWithWindow([]*models.Mock{boot0}, []*models.Mock{boot1}, cutoff, cutoff.Add(time.Minute))

			wrapped := zeroCutoffMockDB{MockManager: mm}
			ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/zero-cutoff", hdrs, nil, wrapped, wrapped, nil, true, true)
			if err != nil || !ok || got == nil {
				t.Fatalf("zero-cutoff match failed: ok=%v got=%v err=%v", ok, got, err)
			}
			if got.Name != "zero-cutoff-boot1-200" || got.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("zero-cutoff got %s (HTTP %d), want zero-cutoff-boot1-200 (200)", got.Name, got.Spec.HTTPResp.StatusCode)
			}
		})
	}
}

// TestStartupBootEpoch_PreCutoffLatestBootBeatsPostCutoffNonCursor verifies
// with ConsumeReuse (non-cursor) mocks that pre-cutoff boot 1 stays ahead of
// both pre-cutoff boot 0 and a higher-epoch post-cutoff session recording.
func TestStartupBootEpoch_PreCutoffLatestBootBeatsPostCutoffNonCursor(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 50, 0, 0, time.UTC)
	cutoff := base.Add(5 * time.Minute)
	hdrs := http.Header{"Host": {"config-service.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedStartupCutoff(cutoff)

			boot0 := makeStartupBootMock("nc-boot0-500", "GET", "http://config-service.internal/v1/noncursor", 500, `{"v":0}`, 0, base.Add(1*time.Second), models.LifetimeSession, models.ConsumeReuse)
			boot1 := makeStartupBootMock("nc-boot1-200", "GET", "http://config-service.internal/v1/noncursor", 200, `{"v":1}`, 1, base.Add(10*time.Second), models.LifetimeSession, models.ConsumeReuse)
			post2 := makeStartupBootMock("nc-post-boot2", "GET", "http://config-service.internal/v1/noncursor", 200, `{"v":2}`, 2, cutoff.Add(30*time.Second), models.LifetimeSession, models.ConsumeReuse)

			mm.SetMocksWithWindow(nil, []*models.Mock{post2, boot0, boot1}, models.BaseTime, cutoff.Add(time.Hour))
			ok, got, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://config-service.internal/v1/noncursor", hdrs, nil, mm, mm, nil, true, true)
			if err != nil || !ok || got == nil {
				t.Fatalf("non-cursor pre-cutoff match failed: ok=%v got=%v err=%v", ok, got, err)
			}
			if got.Name != "nc-boot1-200" {
				t.Fatalf("non-cursor pre-cutoff match got %s, want nc-boot1-200", got.Name)
			}
		})
	}
}
