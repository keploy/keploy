package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_OutsideRepeatEnvScopeDiskStreamAndSpilledPerson(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	newOutsideMM := func(t *testing.T, mocks []*models.Mock) *MockManager {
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
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(2 * time.Minute), End: t0.Add(3 * time.Minute)},
		})
		wireRecordedAllForTest(mm, mocks)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	for _, proven := range []string{"", "1"} {
		modeName := "shipped_proven=0"
		if proven == "1" {
			modeName = "proven=1"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)

			t.Run("repeated_jsonrpc_and_notify_keep_own_operation_with_real_mockmanager", func(t *testing.T) {
				h := httpint.New(zap.NewNop())

				// JSON-RPC: eth_blockNumber (id 1) + eth_getBalance (id 2).
				mBlock := makeDynHTTPMock("rpc-block", http.MethodPost, "rpc.local", "/",
					"application/json",
					`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`,
					`{"jsonrpc":"2.0","id":1,"result":"0x10"}`, t0.Add(time.Second))
				mBal := makeDynHTTPMock("rpc-bal", http.MethodPost, "rpc.local", "/",
					"application/json",
					`{"jsonrpc":"2.0","method":"eth_getBalance","params":["0xabc","latest"],"id":2}`,
					`{"jsonrpc":"2.0","id":2,"result":"0x999"}`, t0.Add(2*time.Second))
				mmRPC := newOutsideMM(t, []*models.Mock{mBlock, mBal})

				if st, b := sendRawHTTPWithHeaders(t, h, mmRPC, http.MethodPost, "rpc.local", "/",
					"application/json",
					`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`, nil); st != http.StatusOK || !strings.Contains(b, `"0x10"`) {
					t.Fatalf("first eth_blockNumber failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mmRPC, http.MethodPost, "rpc.local", "/",
					"application/json",
					`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":3}`, nil); st != http.StatusOK || !strings.Contains(b, `"0x10"`) {
					t.Fatalf("repeated eth_blockNumber must get block answer, not eth_getBalance: status=%d body=%q", st, b)
				}

				// Notify: channel=ops + channel=billing.
				mOps := makeDynHTTPMock("notify-ops", http.MethodPost, "notify.local", "/v1/notify",
					"application/json",
					`{"channel":"ops","text":"boot-1"}`,
					`{"ack":"ops"}`, t0.Add(time.Second))
				mBilling := makeDynHTTPMock("notify-billing", http.MethodPost, "notify.local", "/v1/notify",
					"application/json",
					`{"channel":"billing","text":"invoice-1"}`,
					`{"ack":"billing"}`, t0.Add(2*time.Second))
				mmNotify := newOutsideMM(t, []*models.Mock{mOps, mBilling})

				if st, b := sendRawHTTPWithHeaders(t, h, mmNotify, http.MethodPost, "notify.local", "/v1/notify",
					"application/json",
					`{"channel":"ops","text":"boot-1"}`, nil); st != http.StatusOK || b != `{"ack":"ops"}` {
					t.Fatalf("first ops notify failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mmNotify, http.MethodPost, "notify.local", "/v1/notify",
					"application/json",
					`{"channel":"ops","text":"boot-2"}`, nil); st != http.StatusOK || b != `{"ack":"ops"}` {
					t.Fatalf("repeated ops notify must get ops answer, not billing: status=%d body=%q", st, b)
				}
			})

			t.Run("env_service_namespace_guarded_in_test_and_multi_env_allowed_single_env_outside", func(t *testing.T) {
				h := httpint.New(zap.NewNop())

				// 1. Inside an open test: renamed env/service/namespace stays strictly refused.
				mInTest := makeDynHTTPMock("intest-env", http.MethodPost, "events.local", "/v1/events",
					"application/json", `{"env":"prod","service":"billing-prod","msg":"hi"}`, `{"ok":1}`, t0.Add(time.Second))
				mInTest.TestModeInfo.IsFiltered = true
				mInTest.TestModeInfo.Lifetime = models.LifetimePerTest
				mInTest.TestModeInfo.LifetimeDerived = true
				mInTest.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mInTest.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				mmIn := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmIn.Close)
				mmIn.SetExactMatching(true)
				mmIn.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(2 * time.Second), true })
				mmIn.ResetForReplaySession()
				mmIn.ArmSetFence()
				mmIn.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t0, End: t0.Add(10 * time.Second)},
				})
				wireRecordedAllForTest(mmIn, []*models.Mock{mInTest})
				mmIn.SetMocksWithWindow([]*models.Mock{mInTest}, nil, models.BaseTime, t0.Add(time.Hour))
				mmIn.ServeExactTest("tc-1", []*models.Mock{mInTest})
				if st, b := sendRawHTTPWithHeaders(t, h, mmIn, http.MethodPost, "events.local", "/v1/events",
					"application/json", `{"env":"ci","service":"billing-ci","msg":"hi"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("in-test renamed env/service must stay refused (502): status=%d body=%q", st, b)
				}

				// 2. Outside single-env route: N+1 renamed env=ci continues answering 204.
				mLog1 := makeDynHTTPMock("log-1", http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"prod","msg":"boot-1"}`, "", t0.Add(time.Second))
				mLog1.Spec.HTTPResp.StatusCode = http.StatusNoContent
				mLog2 := makeDynHTTPMock("log-2", http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"prod","msg":"boot-2"}`, "", t0.Add(2*time.Second))
				mLog2.Spec.HTTPResp.StatusCode = http.StatusNoContent
				mmSingle := newOutsideMM(t, []*models.Mock{mLog1, mLog2})
				for i := 1; i <= 4; i++ {
					body := fmt.Sprintf(`{"env":"ci","msg":"ci-%d"}`, i)
					if st, b := sendRawHTTPWithHeaders(t, h, mmSingle, http.MethodPost, "logs.local", "/v1/ingest",
						"application/json", body, nil); st != http.StatusNoContent {
						t.Fatalf("outside single-env renamed env=ci call %d must answer 204: status=%d body=%q", i, st, b)
					}
				}

				// 3. Outside multi-env route (both prod and stage recorded): unseen env=ci MUST be refused.
				mProd := makeDynHTTPMock("multi-prod", http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"prod","msg":"p1"}`, "", t0.Add(time.Second))
				mProd.Spec.HTTPResp.StatusCode = http.StatusNoContent
				mStage := makeDynHTTPMock("multi-stage", http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"stage","msg":"s1"}`, "", t0.Add(2*time.Second))
				mStage.Spec.HTTPResp.StatusCode = http.StatusNoContent
				mmMulti := newOutsideMM(t, []*models.Mock{mProd, mStage})
				if st, _ := sendRawHTTPWithHeaders(t, h, mmMulti, http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"prod","msg":"p1"}`, nil); st != http.StatusNoContent {
					t.Fatalf("multi-env prod exact failed: %d", st)
				}
				if st, _ := sendRawHTTPWithHeaders(t, h, mmMulti, http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"stage","msg":"s1"}`, nil); st != http.StatusNoContent {
					t.Fatalf("multi-env stage exact failed: %d", st)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mmMulti, http.MethodPost, "logs.local", "/v1/ingest",
					"application/json", `{"env":"ci","msg":"c1"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("outside multi-env route must refuse unseen env=ci (502): status=%d body=%q", st, b)
				}
			})

			t.Run("app_start_miss_streams_recorded_set_in_shipped_mode", func(t *testing.T) {
				h := httpint.New(zap.NewNop())

				// Case A: 1 boot mock staged + un-staged startup mock on disk.
				mBoot := makeDynHTTPMock("boot-ping", http.MethodGet, "svc.local", "/v1/ping",
					"", "", `{"pong":true}`, t0.Add(time.Second))
				mBoot.TestModeInfo.IsFiltered = false
				mBoot.TestModeInfo.Lifetime = models.LifetimeSession
				mBoot.TestModeInfo.LifetimeDerived = true
				mBoot.TestModeInfo.Consume = models.ConsumeReuse
				mBoot.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

				mDiskStartup := makeDynHTTPMock("disk-cfg", http.MethodGet, "svc.local", "/v1/config",
					"", "", `{"cfg":"from-disk-startup"}`, t0.Add(2*time.Second))
				mDiskStartup.TestModeInfo.IsFiltered = false
				mDiskStartup.TestModeInfo.Lifetime = models.LifetimeSession
				mDiskStartup.TestModeInfo.LifetimeDerived = true
				mDiskStartup.TestModeInfo.Consume = models.ConsumeReuse
				mDiskStartup.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

				// Case B: 1 boot mock staged + call recorded only inside test-1 on disk.
				mTest1 := makeDynHTTPMock("t1-meta", http.MethodGet, "svc.local", "/v1/meta",
					"", "", `{"meta":"from-test1-disk"}`, t0.Add(10*time.Second))
				mTest1.TestModeInfo.IsFiltered = true
				mTest1.TestModeInfo.Lifetime = models.LifetimePerTest
				mTest1.TestModeInfo.LifetimeDerived = true
				mTest1.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mTest1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: t0.Add(8 * time.Second), End: t0.Add(15 * time.Second)},
				})
				wireRecordedAllForTest(mm, []*models.Mock{mBoot, mDiskStartup, mTest1})
				mm.SetMocksWithWindow(nil, []*models.Mock{mBoot}, models.BaseTime, models.BaseTime)
				mm.ServeExactPool(models.PoolKeyNone, []string{mBoot.Name})

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "svc.local", "/v1/config",
					"", "", nil); st != http.StatusOK || b != `{"cfg":"from-disk-startup"}` {
					t.Fatalf("app-start miss must stream un-staged startup mock from disk (200): status=%d body=%q", st, b)
				}
				// Case B: 1 boot mock staged + call recorded only inside test-1 on disk.
				// App-start fencing keeps test-1's per-test recording invisible during app start
				// because it had no app-start fence; the start rule forbids offering any
				// test-1 or later-pause per-test recording before the first test opens (502).
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "svc.local", "/v1/meta",
					"", "", nil); st != http.StatusBadGateway {
					t.Fatalf("app-start miss must refuse test-1 per-test mock from disk under start rule (502): status=%d body=%q", st, b)
				}
				// After test-1 has opened and closed (between tests), disk
				// streaming still locates test-1's mock.
				mm.ServeExactTest("test-1", []*models.Mock{mTest1})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool(models.PoolKeyNone, []string{mBoot.Name})
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "svc.local", "/v1/meta",
					"", "", nil); st != http.StatusOK || b != `{"meta":"from-test1-disk"}` {
					t.Fatalf("between-tests miss must stream test-1 mock from disk (200): status=%d body=%q", st, b)
				}
			})

			t.Run("spilled_response_person_scan_keeps_users_isolated", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				bigAlice := fmt.Sprintf(`{"user":"alice","pad":%q}`, strings.Repeat("a", 12*1024))
				bigBob := fmt.Sprintf(`{"user":"bob","pad":%q}`, strings.Repeat("b", 12*1024))

				makeSpilled := func(name, sub, body, respBody string, ts time.Time) *models.Mock {
					m := makeDynHTTPMock(name, http.MethodPost, "users.local", "/v1/sync",
						"application/json", body, respBody, ts)
					m.Spec.HTTPReq.Header["Authorization"] = makeNoonTestJWT(sub, 1900000001)
					m.Spec.HTTPResp = nil
					m.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
						return &models.HTTPResp{
							StatusCode: http.StatusOK,
							Header: map[string]string{
								"Content-Type":   "application/json",
								"Content-Length": fmt.Sprintf("%d", len(respBody)),
							},
							Body: respBody,
						}, nil, nil
					})
					m.MarkPooled()
					return m
				}
				mAlice := makeSpilled("sync-alice", "alice", `{"seq":1}`, bigAlice, t0.Add(time.Second))
				mBob := makeSpilled("sync-bob", "bob", `{"seq":1}`, bigBob, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mAlice, mBob})

				// Serve both exact first so both are used.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "users.local", "/v1/sync",
					"application/json", `{"seq":1}`, map[string]string{"Authorization": makeNoonTestJWT("alice", 1900000001)}); st != http.StatusOK || !strings.Contains(b, `"alice"`) {
					t.Fatalf("alice exact failed: status=%d len=%d", st, len(b))
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "users.local", "/v1/sync",
					"application/json", `{"seq":1}`, map[string]string{"Authorization": makeNoonTestJWT("bob", 1900000001)}); st != http.StatusOK || !strings.Contains(b, `"bob"`) {
					t.Fatalf("bob exact failed: status=%d len=%d", st, len(b))
				}
				// Repeat changed write as bob: must get bob's spilled response, never alice's.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "users.local", "/v1/sync",
					"application/json", `{"seq":2}`, map[string]string{"Authorization": makeNoonTestJWT("bob", 1900000999)}); st != http.StatusOK || !strings.Contains(b, `"bob"`) {
					t.Fatalf("bob repeated spilled write must get bob's response, never alice's: status=%d hasBob=%v hasAlice=%v",
						st, strings.Contains(b, `"bob"`), strings.Contains(b, `"alice"`))
				}
				// Unseen third user charlie on two-user route: must be refused (502).
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "users.local", "/v1/sync",
					"application/json", `{"seq":3}`, map[string]string{"Authorization": makeNoonTestJWT("charlie", 1900000999)}); st != http.StatusBadGateway {
					t.Fatalf("unseen user charlie on two-user spilled route must be refused (502): status=%d len=%d", st, len(b))
				}
			})

			t.Run("outside_read_query_date_moves_with_clock_refuses_wrong_date", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m1 := makeDynHTTPMock("poll-1", http.MethodGet, "runs.local", "/runs?date=2026-12-26",
					"", "", `{"status":"pending","step":1}`, t0.Add(time.Second))
				m2 := makeDynHTTPMock("poll-2", http.MethodGet, "runs.local", "/runs?date=2026-12-26",
					"", "", `{"status":"pending","step":2}`, t0.Add(2*time.Second))
				m3 := makeDynHTTPMock("poll-3", http.MethodGet, "runs.local", "/runs?date=2026-12-26",
					"", "", `{"status":"ready","step":3}`, t0.Add(3*time.Second))
				mocks := []*models.Mock{m1, m2, m3}
				names := make([]string, 0, len(mocks))
				for _, m := range mocks {
					m.Spec.HTTPReq.URLParams = map[string]string{"date": "2026-12-26"}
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
				// Replay one day later: 2026-12-27.
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(24 * time.Hour), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
				})
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
				mm.ServeExactPool(models.PoolKeyNone, names)

				// Wrong non-date query value must be refused (502).
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "runs.local", "/runs?date=other",
					"", "", nil); st != http.StatusBadGateway {
					t.Fatalf("wrong non-date query value outside test must be refused (502): status=%d body=%q", st, b)
				}
				// Today's date (+1 day) advances through the 3 recorded polls to ready.
				wantBodies := []string{
					`{"status":"pending","step":1}`,
					`{"status":"pending","step":2}`,
					`{"status":"ready","step":3}`,
				}
				for i, want := range wantBodies {
					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "runs.local", "/runs?date=2026-12-27",
						"", "", nil)
					if st != http.StatusOK || b != want {
						t.Fatalf("poll %d for today query date: status=%d body=%q, want 200 %s", i+1, st, b, want)
					}
				}

				// Under ServeExactPool without recorded windows, non-date query value
				// is refused (502) while today's date (+1 day) still advances.
				mmPool := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mmPool.Close)
				mmPool.SetExactMatching(true)
				mmPool.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(24 * time.Hour), true })
				mmPool.ResetForReplaySession()
				mmPool.ArmSetFence()
				wireRecordedAllForTest(mmPool, mocks)
				mmPool.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
				mmPool.ServeExactPool(models.PoolKeyNone, names)
				if st, b := sendRawHTTPWithHeaders(t, h, mmPool, http.MethodGet, "runs.local", "/runs?date=other",
					"", "", nil); st != http.StatusBadGateway {
					t.Fatalf("wrong non-date query value on exact pool must be refused (502): status=%d body=%q", st, b)
				}
				for i, want := range wantBodies {
					st, b := sendRawHTTPWithHeaders(t, h, mmPool, http.MethodGet, "runs.local", "/runs?date=2026-12-27",
						"", "", nil)
					if st != http.StatusOK || b != want {
						t.Fatalf("exact-pool poll %d for today query date: status=%d body=%q, want 200 %s", i+1, st, b, want)
					}
				}
			})

			t.Run("service_nested_uuids_and_timestamps_answered_in_both_modes", func(t *testing.T) {
				h := httpint.New(zap.NewNop())

				// Consul Catalog().Register style: two start-up PUTs with fresh UUIDs
				// nested inside a "Service" object.
				mReg1 := makeDynHTTPMock("consul-reg-1", http.MethodPut, "consul.local", "/v1/catalog/register",
					"application/json", `{"Node":"n1","Service":{"ID":"11111111-1111-4111-8111-111111111111","Service":"orders","Port":8080}}`,
					`true`, t0.Add(time.Second))
				mReg2 := makeDynHTTPMock("consul-reg-2", http.MethodPut, "consul.local", "/v1/catalog/register",
					"application/json", `{"Node":"n1","Service":{"ID":"22222222-2222-4222-8222-222222222222","Service":"orders","Port":9090}}`,
					`true`, t0.Add(2*time.Second))
				mmReg := newOutsideMM(t, []*models.Mock{mReg1, mReg2})

				for i, liveBody := range []string{
					`{"Node":"n1","Service":{"ID":"33333333-3333-4333-8333-333333333333","Service":"orders","Port":8080}}`,
					`{"Node":"n1","Service":{"ID":"44444444-4444-4444-8444-444444444444","Service":"orders","Port":9090}}`,
				} {
					if st, b := sendRawHTTPWithHeaders(t, h, mmReg, http.MethodPut, "consul.local", "/v1/catalog/register",
						"application/json", liveBody, nil); st != http.StatusOK || b != `true` {
						t.Fatalf("consul register %d with fresh nested Service.ID UUID must be answered (200): status=%d body=%q", i+1, st, b)
					}
				}

				// Heartbeat with fresh timestamps nested inside a "service" object,
				// plus dynamic UUIDs directly at a leaf "service" field.
				mHb1 := makeDynHTTPMock("hb-1", http.MethodPost, "hb.local", "/v1/heartbeat",
					"application/json", `{"service":{"name":"orders","started_at":"2026-12-26T10:00:01Z"}}`,
					`{"ok":true}`, t0.Add(time.Second))
				mHb2 := makeDynHTTPMock("hb-2", http.MethodPost, "hb.local", "/v1/heartbeat",
					"application/json", `{"service":{"name":"orders","started_at":"2026-12-26T10:00:02Z"}}`,
					`{"ok":true}`, t0.Add(2*time.Second))
				mmHb := newOutsideMM(t, []*models.Mock{mHb1, mHb2})
				for i, liveBody := range []string{
					`{"service":{"name":"orders","started_at":"2026-12-26T10:00:31Z"}}`,
					`{"service":{"name":"orders","started_at":"2026-12-26T10:00:32Z"}}`,
				} {
					if st, b := sendRawHTTPWithHeaders(t, h, mmHb, http.MethodPost, "hb.local", "/v1/heartbeat",
						"application/json", liveBody, nil); st != http.StatusOK || b != `{"ok":true}` {
						t.Fatalf("heartbeat %d with fresh nested service.started_at must be answered (200): status=%d body=%q", i+1, st, b)
					}
				}

				mLeaf1 := makeDynHTTPMock("leaf-svc-1", http.MethodPost, "hb.local", "/v1/instance",
					"application/json", `{"service":"11111111-1111-4111-8111-111111111111","kind":"boot"}`,
					`{"ok":true}`, t0.Add(time.Second))
				mLeaf2 := makeDynHTTPMock("leaf-svc-2", http.MethodPost, "hb.local", "/v1/instance",
					"application/json", `{"service":"22222222-2222-4222-8222-222222222222","kind":"boot"}`,
					`{"ok":true}`, t0.Add(2*time.Second))
				mmLeaf := newOutsideMM(t, []*models.Mock{mLeaf1, mLeaf2})
				if st, b := sendRawHTTPWithHeaders(t, h, mmLeaf, http.MethodPost, "hb.local", "/v1/instance",
					"application/json", `{"service":"55555555-5555-4555-8555-555555555555","kind":"boot"}`, nil); st != http.StatusOK || b != `{"ok":true}` {
					t.Fatalf("leaf service field with app-made UUID must be answered (200): status=%d body=%q", st, b)
				}
			})

			t.Run("equal_writes_at_start_repeat_last_even_with_id", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m1 := makeDynHTTPMock("seqw-1", http.MethodPost, "api.local", "/v1/items",
					"application/json", `{"item":"alpha"}`, `{"id":1}`, t0.Add(time.Second))
				m2 := makeDynHTTPMock("seqw-2", http.MethodPost, "api.local", "/v1/items",
					"application/json", `{"item":"alpha"}`, `{"id":2}`, t0.Add(2*time.Second))
				for _, m := range []*models.Mock{m1, m2} {
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
				})
				wireRecordedAllForTest(mm, []*models.Mock{m1, m2})
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, models.BaseTime)
				mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})
				for i, want := range []string{`{"id":1}`, `{"id":2}`, `{"id":2}`} {
					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/items",
						"application/json", `{"item":"alpha"}`, nil)
					if st != http.StatusOK || b != want {
						t.Fatalf("equal start write #%d: status=%d body=%q, want 200 %s", i+1, st, b, want)
					}
				}
			})

			t.Run("repeated_notify_with_bot_id_stays_on_own_channel", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mOps := makeDynHTTPMock("slack-ops", http.MethodPost, "slack.local", "/api/chat.postMessage",
					"application/json", `{"channel":"ops","text":"boot-1"}`,
					`{"ok":true,"channel":"ops","message":{"bot_id":"B01OPS"}}`, t0.Add(time.Second))
				mBill := makeDynHTTPMock("slack-billing", http.MethodPost, "slack.local", "/api/chat.postMessage",
					"application/json", `{"channel":"billing","text":"invoice-1"}`,
					`{"ok":true,"channel":"billing","message":{"bot_id":"B02BILL"}}`, t0.Add(2*time.Second))
				mm := newOutsideMM(t, []*models.Mock{mOps, mBill})

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "slack.local", "/api/chat.postMessage",
					"application/json", `{"channel":"ops","text":"boot-1"}`, nil); st != http.StatusOK || !strings.Contains(b, `"ops"`) {
					t.Fatalf("first ops notify failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "slack.local", "/api/chat.postMessage",
					"application/json", `{"channel":"ops","text":"boot-2"}`, nil); st != http.StatusOK || !strings.Contains(b, `"ops"`) || strings.Contains(b, `"billing"`) {
					t.Fatalf("second ops notify with bot_id in answer must stay on ops, never billing: status=%d body=%q", st, b)
				}
			})
		})
	}
}
