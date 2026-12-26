package proxy

import (
	"net/http"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestStrictHTTP_Row156_OutsideWriteHostPortIsolation pins ROW 156 (hunt-appstart F2):
// a CI-renamed outside start write to localhost:8500 (recorded on consul.local:8500)
// with a changed body value must NOT be poisoned by a sidecar recording on a
// different port of localhost (e.g. localhost:3500 Dapr or localhost:4318 OTel),
// while a known other service at the exact same host:port stays refused.
func TestStrictHTTP_Row156_OutsideWriteHostPortIsolation(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	newOutsideMM := func(t *testing.T, mocks []*models.Mock, _ string) *MockManager {
		t.Helper()
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			names = append(names, m.Name)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mm.ResetForReplaySession()
		wireRecordedAllForTest(mm, mocks)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("f2dv_consul_renamed_to_localhost_8500_with_dapr_sidecar_localhost_3500", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mSidecar := makeDynHTTPMock("f2dv-dapr", http.MethodGet, "localhost:3500", "/v1.0/secrets/vault/db-password",
					"", "", `{"db-password":"from-the-sidecar"}`, t0.Add(time.Second))
				mConsul := makeDynHTTPMock("f2dv-consul", http.MethodPut, "consul.local:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop","Address":"10.2.0.4","Port":8096}`, `{}`, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mSidecar, mConsul}, "f2dv")

				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "localhost:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop","Address":"10.9.0.7","Port":8096}`, nil)
				if st != http.StatusOK || body != `{}` {
					t.Fatalf("ROW 156 f2dv (localhost:8500 renamed from consul.local:8500 with localhost:3500 sidecar): status=%d body=%q, want 200 {}", st, body)
				}
			})

			t.Run("f2v_consul_renamed_to_localhost_8500_with_otel_sidecar_localhost_4318", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mTraces := makeDynHTTPMock("f2v-traces", http.MethodPost, "localhost:4318", "/v1/traces",
					"application/json", `{"resourceSpans":[]}`, `{"partialSuccess":{}}`, t0.Add(time.Second))
				mConsul := makeDynHTTPMock("f2v-consul", http.MethodPut, "consul.local:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop","Address":"10.2.0.4","Port":8096}`, `{}`, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mTraces, mConsul}, "f2v")

				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "localhost:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop","Address":"10.9.0.7","Port":8096}`, nil)
				if st != http.StatusOK || body != `{}` {
					t.Fatalf("ROW 156 f2v (localhost:8500 renamed from consul.local:8500 with localhost:4318 traces): status=%d body=%q, want 200 {}", st, body)
				}
			})

			t.Run("f2_plain_word_change_localhost_8500_with_localhost_3500_sidecar", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mSidecar := makeDynHTTPMock("f2pw-dapr", http.MethodGet, "localhost:3500", "/v1.0/secrets/vault/db-password",
					"", "", `{"db-password":"from-the-sidecar"}`, t0.Add(time.Second))
				mConsul := makeDynHTTPMock("f2pw-consul", http.MethodPut, "consul.local:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop","Address":"10.2.0.4","Port":8096}`, `{}`, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mSidecar, mConsul}, "f2pw")

				st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "localhost:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop-ci","Address":"10.9.0.7","Port":8096}`, nil)
				if st != http.StatusOK || body != `{}` {
					t.Fatalf("ROW 156 plain-word change (localhost:8500 with localhost:3500 sidecar): status=%d body=%q, want 200 {}", st, body)
				}
			})

			t.Run("control_same_host_and_port_known_other_service_stays_refused", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mBill := makeDynHTTPMock("ctl-bill", http.MethodPost, "billing.local", "/v1/push",
					"application/json", `{"state":"open"}`, `{"svc":"billing"}`, t0.Add(time.Second))
				mAnal := makeDynHTTPMock("ctl-anal", http.MethodPost, "analytics.local", "/v1/other",
					"application/json", `{"state":"open"}`, `{"svc":"analytics"}`, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mBill, mAnal}, "ctl-same-hp")

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "analytics.local", "/v1/push",
					"application/json", `{"state":"closed"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("known same host:port analytics.local must stay refused 502: status=%d body=%q", st, b)
				}
			})

			t.Run("control_localhost_8500_known_on_same_port_stays_refused", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mConsul := makeDynHTTPMock("ctl-consul", http.MethodPut, "consul.local:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop","Address":"10.2.0.4","Port":8096}`, `{}`, t0.Add(time.Second))
				mOtherSamePort := makeDynHTTPMock("ctl-local-8500", http.MethodGet, "localhost:8500", "/v1/status/leader",
					"", "", `"127.0.0.1:8300"`, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mConsul, mOtherSamePort}, "ctl-local-8500")

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "localhost:8500", "/v1/agent/service/register",
					"application/json", `{"Name":"shop-ci","Address":"10.9.0.7","Port":8096}`, nil); st != http.StatusBadGateway {
					t.Fatalf("localhost:8500 already recorded on exact host:port must stay refused 502: status=%d body=%q", st, b)
				}
			})
		})
	}
}
