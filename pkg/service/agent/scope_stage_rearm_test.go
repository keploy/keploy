package agent

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestStageScope_ThenRearm_ServesSessionAndPinnedOverBudget runs the
// switch-off `keploy mock replay` staging (no worker pid) over an unfiltered
// set above the residency budget (a 256 KiB override standing in for a set
// larger than the host's budget): BaseTime arm, a test's scope begin and end
// (stageScope), then the
// pool armed once more for the same stored set (UpdateMockParams(BaseTime),
// as the mock replay arm step and the client's session replay of recorded
// mock params send it). Every session/config mock and every pinned mock must
// answer after the re-arm, as it did before the scope.
func TestStageScope_ThenRearm_ServesSessionAndPinnedOverBudget(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t.Setenv(proxyPkg.EnvMockResidentBudget, "256KiB")

	ctx := context.Background()
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &windowedScopeProxy{stageProxy: &stageProxy{mm: mm}}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	// 400 session mocks, each with a 2 KiB hex response of random bytes.
	const unfCount = 400
	padOf := func(i int) string {
		r := rand.New(rand.NewPCG(uint64(i)+1, 0x9e3779b97f4a7c15))
		b := make([]byte, 1<<10)
		for j := range b {
			b[j] = byte(r.Uint32())
		}
		return hex.EncodeToString(b)
	}
	streamMocksViaPipe(t, a, 2, unfCount,
		func(i int) *models.Mock {
			if i == 0 {
				return stageMock("own-1", "/own-1", stageT0.Add(10*time.Second))
			}
			return stageMock("own-2", "/own-2", stageT0.Add(20*time.Second))
		},
		func(i int) *models.Mock {
			switch i {
			case 0:
				m := stageSessionMock("pinned-cors", "/cors")
				m.Spec.HTTPReq.Method = models.Method("OPTIONS")
				return m
			case 1:
				m := makeScalePinnedKindMock("pinned-mongo", models.Mongo, stageT0.Add(-50*time.Second))
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				return m
			case 2:
				return stageSessionMock("sess-early", "/sess/early")
			case unfCount - 1:
				m := stageSessionMock("sess-late", "/sess/late")
				m.Spec.ReqTimestampMock = stageT0.Add(10 * time.Minute)
				m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(time.Millisecond)
				return m
			default:
				m := stageSessionMock(fmt.Sprintf("sess-%04d", i), fmt.Sprintf("/sess/%04d", i))
				m.Spec.HTTPResp.Body = padOf(i)
				m.Spec.ReqTimestampMock = stageT0.Add(time.Duration(i) * time.Second)
				m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(time.Millisecond)
				return m
			}
		},
	)

	arm := func(what string) {
		t.Helper()
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: models.BaseTime, BeforeTime: stageT0.Add(time.Hour),
		}); err != nil {
			t.Fatalf("%s UpdateMockParams(BaseTime): %v", what, err)
		}
	}
	servesAll := func(when string) {
		t.Helper()
		sess, err := mm.GetSessionMocks() //nolint:staticcheck // SA1019: the test reads the session tier the window keeps resident.
		if err != nil {
			t.Fatalf("GetSessionMocks %s: %v", when, err)
		}
		hasMongo := false
		for _, mk := range sess {
			if mk != nil && mk.Name == "pinned-mongo" {
				hasMongo = true
				break
			}
		}
		if !hasMongo {
			t.Fatalf("pinned-mongo missing from the session pool %s (session len=%d, window active=%v)", when, len(sess), mm.ActiveUnfilteredWindow() != nil)
		}
		if got, missed := callHTTPMethod(t, mm, "OPTIONS", "/cors"); missed || got != "pinned-cors" {
			t.Fatalf("pinned OPTIONS mock %s = (%q, missed=%v), want (\"pinned-cors\", false)", when, got, missed)
		}
		if got := answer(t, mm, "/sess/early"); got != "sess-early" {
			t.Fatalf("session mock /sess/early %s = %q, want \"sess-early\"", when, got)
		}
		if got := answer(t, mm, "/sess/late"); got != "sess-late" {
			t.Fatalf("session mock /sess/late %s = %q, want \"sess-late\"", when, got)
		}
	}

	arm("first")
	// origin/main stages this set whole (its window is mapping-only); a
	// windowed build must serve it the same, so the window's state is
	// reported, never required.
	t.Logf("unfiltered window active after the first arm: %v", mm.ActiveUnfilteredWindow() != nil)
	servesAll("after the first arm")

	if err := a.stageScope(ctx, []string{"own-1"}, true); err != nil {
		t.Fatalf("stageScope(open=true): %v", err)
	}
	if got := answer(t, mm, "/own-1"); got != "own-1" {
		t.Fatalf("open test's own mock = %q, want \"own-1\"", got)
	}
	if err := a.stageScope(ctx, nil, false); err != nil {
		t.Fatalf("stageScope(open=false): %v", err)
	}
	servesAll("after the scope ended")

	arm("second")
	servesAll("after re-arming the same set")
}
