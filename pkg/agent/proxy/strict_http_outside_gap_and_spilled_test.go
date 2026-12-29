package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_OutsideGapDiskSpilledNeighbourAndInsideGuard(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	makeSpilledHTTPMock := func(name, method, host, path, ct, reqBody, respBody string, hdrs map[string]string, ts time.Time, perTest bool) *models.Mock {
		m := makeDynHTTPMock(name, method, host, path, ct, reqBody, respBody, ts)
		for k, v := range hdrs {
			m.Spec.HTTPReq.Header[k] = v
		}
		if perTest {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		} else {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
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

	for _, proven := range []string{"", "1"} {
		modeName := "shipped_proven=0"
		if proven == "1" {
			modeName = "proven=1"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)

			// 1. Single recorded value outside tests: allowed for another value
			// ONLY before the first test AND while unused (except pure receipt
			// writes without data in the answer). Refused unrecorded calls must
			// never consume the recorded entry.
			t.Run("outside_gap_single_recorded_value_refused_both_orders", func(t *testing.T) {
				setupGap := func(t *testing.T, rec *models.Mock) *MockManager {
					t.Helper()
					rec.TestModeInfo.IsFiltered = false
					rec.TestModeInfo.Lifetime = models.LifetimeSession
					rec.TestModeInfo.LifetimeDerived = true
					rec.TestModeInfo.Consume = models.ConsumeReuse
					rec.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

					t1Own := makeDynHTTPMock("t1-health", http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
					t1Own.TestModeInfo.IsFiltered = true
					t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
					t1Own.TestModeInfo.LifetimeDerived = true
					t1Own.TestModeInfo.Consume = models.ConsumeCursorSaturate
					t1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "test-1", Start: t0.Add(1 * time.Second), End: t0.Add(4 * time.Second)},
						{TestCase: "test-2", Start: t0.Add(10 * time.Second), End: t0.Add(14 * time.Second)},
					})
					wireRecordedAllForTest(mm, []*models.Mock{rec, t1Own})
					mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{rec}, models.BaseTime, models.BaseTime)
					mm.ServeExactWorker([]string{rec.Name})
					mm.ServeExactPool(models.PoolKeyNone, []string{rec.Name})
					// Open and close test-1 so replay enters the ordinary gap between test-1 and test-2.
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactPool(models.PoolKeyNone, []string{rec.Name})
					return mm
				}

				// Subcase A: 7 asked first, then 9 in the ordinary gap -> 7 ok, 9 refused (502).
				hA := httpint.New(zap.NewNop())
				m7A := makeDynHTTPMock("item-7-a", http.MethodGet, "items.local", "/items/7", "", "", `{"id":7,"customer":"customer-07"}`, t0.Add(5*time.Second))
				mmA := setupGap(t, m7A)
				if st, b := sendRawHTTPWithHeaders(t, hA, mmA, http.MethodGet, "items.local", "/items/7", "", "", nil); st != http.StatusOK || !strings.Contains(b, "customer-07") {
					t.Fatalf("gap 7-first: recorded GET /items/7 failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hA, mmA, http.MethodGet, "items.local", "/items/9", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("gap 7-first: unrecorded GET /items/9 must be refused (502), got status=%d body=%q", st, b)
				}

				// Subcase B: 9 asked first, then 7 in the ordinary gap -> 9 refused (502) and 7 still answered (200).
				hB := httpint.New(zap.NewNop())
				m7B := makeDynHTTPMock("item-7-b", http.MethodGet, "items.local", "/items/7", "", "", `{"id":7,"customer":"customer-07"}`, t0.Add(5*time.Second))
				mmB := setupGap(t, m7B)
				if st, b := sendRawHTTPWithHeaders(t, hB, mmB, http.MethodGet, "items.local", "/items/9", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("gap 9-first: unrecorded GET /items/9 must be refused (502), got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hB, mmB, http.MethodGet, "items.local", "/items/7", "", "", nil); st != http.StatusOK || !strings.Contains(b, "customer-07") {
					t.Fatalf("gap 9-first: refused 9 must not consume 7; GET /items/7 got status=%d body=%q", st, b)
				}

				// Subcase C: before first test, after 7 is used, 9 must be refused (502).
				hC := httpint.New(zap.NewNop())
				m7C := makeDynHTTPMock("item-7-c", http.MethodGet, "items.local", "/items/7", "", "", `{"id":7,"customer":"customer-07"}`, t0.Add(-2*time.Second))
				m7C.TestModeInfo.IsFiltered = false
				m7C.TestModeInfo.Lifetime = models.LifetimeSession
				m7C.TestModeInfo.LifetimeDerived = true
				m7C.TestModeInfo.Consume = models.ConsumeReuse
				m7C.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
				mmC := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mmC.Close)
				mmC.SetExactMatching(true)
				mmC.SetAppClock(func(time.Time) (time.Time, bool) { return t0, true })
				mmC.ResetForReplaySession()
				mmC.ArmSetFence()
				mmC.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t0.Add(time.Minute), End: t0.Add(2 * time.Minute)}})
				wireRecordedAllForTest(mmC, []*models.Mock{m7C})
				mmC.SetMocksWithWindow(nil, []*models.Mock{m7C}, models.BaseTime, models.BaseTime)
				mmC.ServeExactWorker([]string{m7C.Name})
				mmC.ServeExactPool(models.PoolKeyNone, []string{m7C.Name})
				if st, b := sendRawHTTPWithHeaders(t, hC, mmC, http.MethodGet, "items.local", "/items/7", "", "", nil); st != http.StatusOK || !strings.Contains(b, "customer-07") {
					t.Fatalf("startup 7-first: recorded GET /items/7 failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hC, mmC, http.MethodGet, "items.local", "/items/9", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("startup 7-first: used GET /items/7 must not answer GET /items/9 (want 502), got status=%d body=%q", st, b)
				}

				// Subcase D: single unused write recording in the gap uses the
				// released choice on call 1, then refuses once used.
				hD := httpint.New(zap.NewNop())
				mDataW := makeDynHTTPMock("ord-w-7", http.MethodPost, "items.local", "/orders/7", "application/json", `{"qty":1}`, `{"orderId":700,"customer":"customer-07"}`, t0.Add(5*time.Second))
				mmD := setupGap(t, mDataW)
				if st, b := sendRawHTTPWithHeaders(t, hD, mmD, http.MethodPost, "items.local", "/orders/9", "application/json", `{"qty":1}`, nil); st != http.StatusOK || !strings.Contains(b, "700") {
					t.Fatalf("gap single unused write /orders/9 call 1 must use released choice (200), got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hD, mmD, http.MethodPost, "items.local", "/orders/9", "application/json", `{"qty":1}`, nil); st != http.StatusBadGateway {
					t.Fatalf("gap used data-bearing write /orders/9 call 2 must be refused (502), got status=%d body=%q", st, b)
				}
			})

			// 2. App-start exact disk lookup: exact recording on disk beats similar
			// staged RAM recording, unstated-lifetime pre-October recordings answer
			// at app start, and disk hits are marked used so pruning retains them.
			t.Run("app_start_exact_disk_beats_ram_unstated_lifetime_and_prune_keeps", func(t *testing.T) {
				h := httpint.New(zap.NewNop())

				mSim := makeDynHTTPMock("sim-user-10234", http.MethodGet, "users.local", "/users/10234", "", "", `{"user":10234,"tag":"SIM_RAM"}`, t0.Add(-3*time.Second))
				mSim.TestModeInfo.IsFiltered = false
				mSim.TestModeInfo.Lifetime = models.LifetimeSession
				mSim.TestModeInfo.LifetimeDerived = true
				mSim.TestModeInfo.Consume = models.ConsumeReuse
				mSim.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

				mExact := makeDynHTTPMock("exact-user-10235", http.MethodGet, "users.local", "/users/10235", "", "", `{"user":10235,"tag":"EXACT_DISK"}`, t0.Add(5*time.Second))
				mExact.TestModeInfo.IsFiltered = false
				mExact.TestModeInfo.Lifetime = models.LifetimeSession
				mExact.TestModeInfo.LifetimeDerived = true
				mExact.TestModeInfo.Consume = models.ConsumeReuse
				mExact.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

				disk, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatalf("NewDiskMocks: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				if err := disk.Add(mSim); err != nil {
					t.Fatalf("disk.Add(mSim): %v", err)
				}
				if err := disk.Add(mExact); err != nil {
					t.Fatalf("disk.Add(mExact): %v", err)
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0, true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedStartupCutoff(t0)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetMocksWithWindow(nil, []*models.Mock{mSim}, models.BaseTime, t0.Add(time.Hour))
				mm.ServeExactWorker([]string{mSim.Name})
				mm.ServeExactPool(models.PoolKeyNone, nil)

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "users.local", "/users/10235", "", "", nil); st != http.StatusOK || !strings.Contains(b, "EXACT_DISK") {
					t.Fatalf("app-start exact disk recording must beat similar RAM recording: status=%d body=%q", st, b)
				}
				consumed := consumedMockNames(mm)
				if !consumed[mExact.Name] {
					t.Fatalf("app-start exact disk hit %q must be recorded in GetConsumedMocks so pruning retains it (consumed=%v)", mExact.Name, consumed)
				}

				// Replay #2 keeping only consumed recordings.
				disk2, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatalf("NewDiskMocks(2): %v", err)
				}
				t.Cleanup(func() { _ = disk2.Close() })
				mExact2 := mExact.ShallowCopy()
				if err := disk2.Add(mExact2); err != nil {
					t.Fatalf("disk2.Add(mExact2): %v", err)
				}
				mm2 := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm2.Close)
				mm2.SetExactMatching(true)
				mm2.SetAppClock(func(time.Time) (time.Time, bool) { return t0, true })
				mm2.ResetForReplaySession()
				mm2.ArmSetFence()
				mm2.SeedStartupCutoff(t0)
				mm2.SetRecordedOfKind(disk2.RangeKind)
				mm2.SetRecordingSource(disk2.RangeKeys)
				mm2.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
				mm2.ServeExactPool(models.PoolKeyNone, nil)

				if st, b := sendRawHTTPWithHeaders(t, h, mm2, http.MethodGet, "users.local", "/users/10235", "", "", nil); st != http.StatusOK || !strings.Contains(b, "EXACT_DISK") {
					t.Fatalf("second replay after pruning must still serve retained disk recording: status=%d body=%q", st, b)
				}

				// Pre-v3.6.128 unstated-lifetime POST /oauth/token recorded only inside later tests on disk.
				hOld := httpint.New(zap.NewNop())
				mTok1 := makeDynHTTPMock("oauth-t5", http.MethodPost, "auth.local", "/oauth/token", "application/json", `{"grant":"client_credentials"}`, `{"access_token":"tok-1"}`, t0.Add(50*time.Second))
				mTok1.TestModeInfo.IsFiltered = false
				mTok1.TestModeInfo.Lifetime = 0
				mTok1.TestModeInfo.LifetimeDerived = false
				delete(mTok1.Spec.Metadata, "lifetime")
				mTok1.DeriveLifetime()
				if mTok1.StatesLifetime() {
					t.Fatal("precondition: legacy mock must not state lifetime")
				}

				mTok2 := makeDynHTTPMock("oauth-t90", http.MethodPost, "auth.local", "/oauth/token", "application/json", `{"grant":"client_credentials"}`, `{"access_token":"tok-2"}`, t0.Add(90*time.Second))
				mTok2.TestModeInfo.IsFiltered = false
				mTok2.TestModeInfo.Lifetime = 0
				mTok2.TestModeInfo.LifetimeDerived = false
				delete(mTok2.Spec.Metadata, "lifetime")
				mTok2.DeriveLifetime()
				if mTok2.StatesLifetime() {
					t.Fatal("precondition: legacy mock must not state lifetime")
				}

				diskOld, err := NewDiskMocks(zap.NewNop())
				if err != nil {
					t.Fatalf("NewDiskMocks(old): %v", err)
				}
				t.Cleanup(func() { _ = diskOld.Close() })
				if err := diskOld.Add(mTok1); err != nil {
					t.Fatalf("diskOld.Add(mTok1): %v", err)
				}
				if err := diskOld.Add(mTok2); err != nil {
					t.Fatalf("diskOld.Add(mTok2): %v", err)
				}
				mmOld := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mmOld.Close)
				mmOld.SetExactMatching(true)
				mmOld.SetAppClock(func(time.Time) (time.Time, bool) { return t0, true })
				mmOld.ResetForReplaySession()
				mmOld.ArmSetFence()
				mmOld.SeedStartupCutoff(t0)
				mmOld.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-5", Start: t0.Add(40 * time.Second), End: t0.Add(60 * time.Second)},
					{TestCase: "test-90", Start: t0.Add(80 * time.Second), End: t0.Add(100 * time.Second)},
				})
				mmOld.SetRecordedOfKind(diskOld.RangeKind)
				mmOld.SetRecordingSource(diskOld.RangeKeys)
				mmOld.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
				mmOld.ServeExactPool(models.PoolKeyNone, nil)

				if st, b := sendRawHTTPWithHeaders(t, hOld, mmOld, http.MethodPost, "auth.local", "/oauth/token", "application/json", `{"grant":"client_credentials"}`, nil); st != http.StatusOK || !strings.Contains(b, "tok-1") {
					t.Fatalf("unstated-lifetime app-start POST /oauth/token #1 must answer tok-1 (200), got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hOld, mmOld, http.MethodPost, "auth.local", "/oauth/token", "application/json", `{"grant":"client_credentials"}`, nil); st != http.StatusOK || !strings.Contains(b, "tok-2") {
					t.Fatalf("unstated-lifetime app-start POST /oauth/token #2 must answer tok-2 (200), got status=%d body=%q", st, b)
				}
				if !consumedMockNames(mmOld)[mTok1.Name] {
					t.Fatalf("unstated-lifetime app-start disk hit %q must be marked consumed for prune retention", mTok1.Name)
				}
			})

			// 3. Spilled responses (Spec.HTTPResp == nil, HasSpilledResponse() == true)
			// must hydrate on consumed-mock repeats, person isolation, and dynamic echoes.
			t.Run("spilled_consumed_responses_hydrate_for_repeat_person_and_echo", func(t *testing.T) {
				bigPad := strings.Repeat("x", 10*1024)

				// 3a: Repeated GraphQL read POST with spilled response inside an open test
				// (default strict mode repeats identical read-only POSTs via decode.go:807).
				if proven == "" {
					hGQL := httpint.New(zap.NewNop())
					gqlResp := fmt.Sprintf(`{"data":{"viewer":"alice","pad":%q}}`, bigPad)
					mGQL := makeSpilledHTTPMock("gql-spilled", http.MethodPost, "api.local", "/graphql", "application/json",
						`{"query":"{ viewer }"}`, gqlResp, nil, t0.Add(time.Second), true)
					mmGQL := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mmGQL.Close)
					mmGQL.SetExactMatching(true)
					mmGQL.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(2 * time.Second), true })
					mmGQL.ResetForReplaySession()
					mmGQL.ArmSetFence()
					wireRecordedAllForTest(mmGQL, []*models.Mock{mGQL})
					mmGQL.SetMocksWithWindow([]*models.Mock{mGQL}, nil, t0, t0.Add(10*time.Second))
					mmGQL.ServeExactTest("tc-gql", []*models.Mock{mGQL})

					if st, b := sendRawHTTPWithHeaders(t, hGQL, mmGQL, http.MethodPost, "api.local", "/graphql", "application/json", `{"query":"{ viewer }"}`, nil); st != http.StatusOK || !strings.Contains(b, `"viewer":"alice"`) {
						t.Fatalf("first spilled GraphQL POST failed: status=%d len=%d", st, len(b))
					}
					if st, b := sendRawHTTPWithHeaders(t, hGQL, mmGQL, http.MethodPost, "api.local", "/graphql", "application/json", `{"query":"{ viewer }"}`, nil); st != http.StatusOK || !strings.Contains(b, `"viewer":"alice"`) {
						t.Fatalf("repeated spilled GraphQL POST must hydrate and answer 200, got status=%d len=%d", st, len(b))
					}
				}

				// 3b: Alice + Bob GET /users/me spilled inside an open test (once both
				// logins are observed live): Alice repeat must hydrate and repeat Alice
				// and NEVER steal Bob's unused recording.
				hUsers := httpint.New(zap.NewNop())
				aliceJWT := makeNoonTestJWT("alice", 1900000001)
				bobJWT := makeNoonTestJWT("bob", 1900000001)
				mBobSetup := makeDynHTTPMock("bob-setup", http.MethodGet, "users.local", "/users/ping", "", "", `{"pong":"bob"}`, t0.Add(500*time.Millisecond))
				mBobSetup.Spec.HTTPReq.Header["Authorization"] = bobJWT
				mBobSetup.TestModeInfo.IsFiltered = true
				mBobSetup.TestModeInfo.Lifetime = models.LifetimePerTest
				mBobSetup.TestModeInfo.LifetimeDerived = true
				mBobSetup.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mBobSetup.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				mAlice := makeSpilledHTTPMock("me-alice", http.MethodGet, "users.local", "/users/me", "", "",
					fmt.Sprintf(`{"user":"alice","pad":%q}`, bigPad), map[string]string{"Authorization": aliceJWT}, t0.Add(time.Second), true)
				mBob := makeSpilledHTTPMock("me-bob", http.MethodGet, "users.local", "/users/me", "", "",
					fmt.Sprintf(`{"user":"bob","pad":%q}`, bigPad), map[string]string{"Authorization": bobJWT}, t0.Add(2*time.Second), true)
				mmUsers := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmUsers.Close)
				mmUsers.SetExactMatching(true)
				mmUsers.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(3 * time.Second), true })
				mmUsers.ResetForReplaySession()
				mmUsers.ArmSetFence()
				wireRecordedAllForTest(mmUsers, []*models.Mock{mBobSetup, mAlice, mBob})
				mmUsers.SetMocksWithWindow([]*models.Mock{mBobSetup, mAlice, mBob}, nil, models.BaseTime, t0.Add(10*time.Second))
				mmUsers.ServeExactTest("tc-users", []*models.Mock{mBobSetup, mAlice, mBob})

				if st, b := sendRawHTTPWithHeaders(t, hUsers, mmUsers, http.MethodGet, "users.local", "/users/ping", "", "", map[string]string{"Authorization": bobJWT}); st != http.StatusOK || !strings.Contains(b, "bob") {
					t.Fatalf("bob setup GET /users/ping failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hUsers, mmUsers, http.MethodGet, "users.local", "/users/me", "", "", map[string]string{"Authorization": aliceJWT}); st != http.StatusOK || !strings.Contains(b, `"user":"alice"`) {
					t.Fatalf("alice #1 spilled GET /users/me failed: status=%d len=%d", st, len(b))
				}
				stA2, bA2 := sendRawHTTPWithHeaders(t, hUsers, mmUsers, http.MethodGet, "users.local", "/users/me", "", "", map[string]string{"Authorization": aliceJWT})
				if strings.Contains(bA2, `"user":"bob"`) {
					t.Fatalf("alice #2 spilled GET /users/me stole bob's recording: status=%d", stA2)
				}
				if proven == "" && (stA2 != http.StatusOK || !strings.Contains(bA2, `"user":"alice"`)) {
					t.Fatalf("alice #2 spilled GET /users/me must repeat alice in default mode: status=%d hasAlice=%v", stA2, strings.Contains(bA2, `"user":"alice"`))
				}
				if proven == "1" && stA2 != http.StatusBadGateway {
					t.Fatalf("alice #2 unrecorded repeat without ReadMark in proven=1 must refuse (502, never steal bob): status=%d", stA2)
				}
				if st, b := sendRawHTTPWithHeaders(t, hUsers, mmUsers, http.MethodGet, "users.local", "/users/me", "", "", map[string]string{"Authorization": bobJWT}); st != http.StatusOK || !strings.Contains(b, `"user":"bob"`) {
					t.Fatalf("bob #1 spilled GET /users/me must still receive bob's intact recording: status=%d len=%d", st, len(b))
				}

				// 3c: Dynamic GET /items?reqId=<app-minted-uuid> with spilled response.
				hEcho := httpint.New(zap.NewNop())
				recUUID := "550e8400-e29b-41d4-a716-446655440000"
				liveUUID1 := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
				liveUUID2 := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
				mEcho := makeSpilledHTTPMock("echo-spilled", http.MethodGet, "items.local", "/items?reqId="+recUUID, "", "",
					fmt.Sprintf(`{"item":"spilled-dyn","pad":%q}`, bigPad), nil, t0.Add(time.Second), true)
				mEcho.Spec.HTTPReq.URLParams = map[string]string{"reqId": recUUID}
				mmEcho := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmEcho.Close)
				mmEcho.SetExactMatching(true)
				mmEcho.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(2 * time.Second), true })
				mmEcho.ResetForReplaySession()
				mmEcho.ArmSetFence()
				wireRecordedAllForTest(mmEcho, []*models.Mock{mEcho})
				mmEcho.SetMocksWithWindow([]*models.Mock{mEcho}, nil, models.BaseTime, t0.Add(10*time.Second))
				mmEcho.ServeExactTest("tc-echo", []*models.Mock{mEcho})

				if st, b := sendRawHTTPWithHeaders(t, hEcho, mmEcho, http.MethodGet, "items.local", "/items?reqId="+liveUUID1, "", "", nil); st != http.StatusOK || !strings.Contains(b, "spilled-dyn") {
					t.Fatalf("first dynamic spilled GET failed: status=%d hasItem=%v", st, strings.Contains(b, "spilled-dyn"))
				}
				if proven == "" {
					if st, b := sendRawHTTPWithHeaders(t, hEcho, mmEcho, http.MethodGet, "items.local", "/items?reqId="+liveUUID2, "", "", nil); st != http.StatusOK || !strings.Contains(b, "spilled-dyn") {
						t.Fatalf("repeated dynamic spilled GET must hydrate and serve 200: status=%d hasItem=%v", st, strings.Contains(b, "spilled-dyn"))
					}
				} else {
					if st, b := sendRawHTTPWithHeaders(t, hEcho, mmEcho, http.MethodGet, "items.local", "/items?reqId="+liveUUID1, "", "", nil); st != http.StatusOK || !strings.Contains(b, "spilled-dyn") {
						t.Fatalf("exact repeat of dynamic spilled GET in proven=1 must hydrate and serve 200: status=%d hasItem=%v", st, strings.Contains(b, "spilled-dyn"))
					}
				}
			})

			// 4. Message delivery outside tests must never repeat after being spent.
			t.Run("message_delivery_outside_never_repeats_after_spent", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				sqsBody := `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>msg-delivery-1</MessageId><ReceiptHandle>rh-1</ReceiptHandle><Body>order-1</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`
				mSQS := makeDynHTTPMock("sqs-recv-1", http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/x-www-form-urlencoded",
					"Action=ReceiveMessage&Version=2012-11-05", sqsBody, t0.Add(time.Second))
				mSQS.TestModeInfo.IsFiltered = false
				mSQS.TestModeInfo.Lifetime = models.LifetimePerTest
				mSQS.TestModeInfo.LifetimeDerived = true
				mSQS.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mSQS.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				if !models.IsMessageDelivery(mSQS) {
					t.Fatal("test fixture precondition: mSQS must satisfy models.IsMessageDelivery")
				}

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, []*models.Mock{mSQS})
				mm.SetMocksWithWindow(nil, []*models.Mock{mSQS}, models.BaseTime, models.BaseTime)
				mm.ServeExactPool(models.PoolKeyNone, []string{mSQS.Name})

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/x-www-form-urlencoded", "Action=ReceiveMessage&Version=2012-11-05", nil); st != http.StatusOK || !strings.Contains(b, "msg-delivery-1") {
					t.Fatalf("first ReceiveMessage must succeed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "sqs.us-east-1.amazonaws.com", "/", "application/x-www-form-urlencoded", "Action=ReceiveMessage&Version=2012-11-05", nil); st != http.StatusBadGateway {
					t.Fatalf("spent message delivery must never repeat (want 502), got status=%d body=%q", st, b)
				}
			})

			// 5. Mapping-file ownership: changed call in test-1 must never steal a
			// recording assigned to neighbour test-2, while test-2 keeps its own.
			t.Run("mapping_file_changed_call_never_steals_neighbour", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m1 := makeDynHTTPMock("map-t1-w1", http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"ord-1","val":"41"}`, `{"reply":"W1"}`, t0.Add(1*time.Second))
				m2 := makeDynHTTPMock("map-t2-w2", http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"ord-1","val":"42"}`, `{"reply":"W2"}`, t0.Add(2*time.Second))
				for _, m := range []*models.Mock{m1, m2} {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				}

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(10 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, []*models.Mock{m1, m2})
				mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, t0, t0.Add(10*time.Second))
				mm.SetPoolOwners(map[string]string{m1.Name: "test-1", m2.Name: "test-2"})
				mm.SetPoolTests(map[string][]string{"test-1": {m1.Name}, "test-2": {m2.Name}})
				mm.SetOwnersFromMappingFile(true)
				mm.ServeExactTestConcurrent("test-1", []*models.Mock{m1}, []*models.Mock{m1, m2})

				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"ord-1","val":"41"}`, nil); st != http.StatusOK || !strings.Contains(b, "W1") {
					t.Fatalf("test-1 own exact write failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"ord-1","val":"43"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("test-1 changed write must not steal neighbour test-2 mock (want 502), got status=%d body=%q", st, b)
				}

				mm.ServeExactTestConcurrent("test-2", []*models.Mock{m2}, []*models.Mock{m1, m2})
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"ord-1","val":"42"}`, nil); st != http.StatusOK || !strings.Contains(b, "W2") {
					t.Fatalf("test-2 own write after refusal must remain intact: status=%d body=%q", st, b)
				}

				// Static-dedup overlapping recordings: mappings.yaml lists both
				// r1 and r2 under test-1 (Concurrent). When test-2 opens, a
				// write differing only by an app-made UUID is NOT changed and
				// must be served; a write with a changed amount is skipped.
				const (
					recUUID1  = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
					recUUID2  = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
					liveUUID1 = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
					liveUUID2 = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
				)
				hDedup := httpint.New(zap.NewNop())
				r1 := makeDynHTTPMock("dedup-r1", http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"`+recUUID1+`","amount":100}`, `{"saved":"r1"}`, t0.Add(1*time.Second))
				r2 := makeDynHTTPMock("dedup-r2", http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"`+recUUID2+`","amount":100}`, `{"saved":"r2"}`, t0.Add(2*time.Second))
				for _, m := range []*models.Mock{r1, r2} {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.TestModeInfo.Concurrent = true
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				}
				mmD := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmD.Close)
				mmD.SetExactMatching(true)
				mmD.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(10 * time.Second), true })
				mmD.ResetForReplaySession()
				mmD.ArmSetFence()
				wireRecordedAllForTest(mmD, []*models.Mock{r1, r2})
				mmD.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, t0, t0.Add(10*time.Second))
				mmD.SetPoolOwners(map[string]string{r1.Name: "test-1", r2.Name: "test-1"})
				mmD.SetPoolTests(map[string][]string{"test-1": {r1.Name, r2.Name}, "test-2": nil})
				mmD.SetOwnersFromMappingFile(true)
				mmD.ServeExactTestConcurrent("test-2", nil, []*models.Mock{r1, r2})

				if st, b := sendRawHTTPWithHeaders(t, hDedup, mmD, http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"`+liveUUID1+`","amount":999}`, nil); st != http.StatusBadGateway {
					t.Fatalf("static-dedup test-2 changed amount must skip test-1 mock (want 502), got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hDedup, mmD, http.MethodPost, "orders.local", "/orders", "application/json", `{"id":"`+liveUUID2+`","amount":100}`, nil); st != http.StatusOK || !strings.Contains(b, "saved") {
					t.Fatalf("static-dedup test-2 app-made UUID with same amount must be served (want 200), got status=%d body=%q", st, b)
				}
			})

			// 6. Inside an open test, a call with an unproved changed value must
			// never receive a recording from outside every test (text id, numeric
			// id, or JSON body read; asked first unused or second after recorded id).
			t.Run("inside_test_changed_call_never_gets_outside_recording", func(t *testing.T) {
				setupInsideWithOutside := func(t *testing.T, bg *models.Mock) *MockManager {
					t.Helper()
					bg.TestModeInfo.IsFiltered = false
					bg.TestModeInfo.Lifetime = models.LifetimeSession
					bg.TestModeInfo.LifetimeDerived = true
					bg.TestModeInfo.Consume = models.ConsumeReuse
					bg.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

					t1Own := makeDynHTTPMock("t1-unrelated", http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
					t1Own.TestModeInfo.IsFiltered = true
					t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
					t1Own.TestModeInfo.LifetimeDerived = true
					t1Own.TestModeInfo.Consume = models.ConsumeCursorSaturate
					t1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SeedStartupCutoff(t0)
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "test-1", Start: t0.Add(1 * time.Second), End: t0.Add(4 * time.Second)},
					})
					wireRecordedAllForTest(mm, []*models.Mock{bg, t1Own})
					mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{bg}, models.BaseTime, t0.Add(4*time.Second))
					mm.ServeExactWorker([]string{bg.Name})
					mm.ServeExactPool(models.PoolKeyNone, []string{bg.Name})
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					return mm
				}

				// 6a: Numeric path ID outside recording (7), asked 9 first (unused) inside test-1.
				hNum1 := httpint.New(zap.NewNop())
				bgNum1 := makeDynHTTPMock("bg-acct-7-a", http.MethodGet, "acct.local", "/accounts/7", "", "", `{"acct":"BG_7"}`, t0.Add(-2*time.Second))
				mmNum1 := setupInsideWithOutside(t, bgNum1)
				if st, b := sendRawHTTPWithHeaders(t, hNum1, mmNum1, http.MethodGet, "acct.local", "/accounts/9", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("inside test-1 changed numeric path /accounts/9 (first/unused) must not get outside /accounts/7 (want 502): status=%d body=%q", st, b)
				}

				// 6b: Numeric path ID outside recording (7), asked 7 then 9 inside test-1.
				hNum2 := httpint.New(zap.NewNop())
				bgNum2 := makeDynHTTPMock("bg-acct-7-b", http.MethodGet, "acct.local", "/accounts/7", "", "", `{"acct":"BG_7"}`, t0.Add(-2*time.Second))
				mmNum2 := setupInsideWithOutside(t, bgNum2)
				if st, b := sendRawHTTPWithHeaders(t, hNum2, mmNum2, http.MethodGet, "acct.local", "/accounts/7", "", "", nil); st != http.StatusOK || !strings.Contains(b, "BG_7") {
					t.Fatalf("inside test-1 exact GET /accounts/7 failed: status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hNum2, mmNum2, http.MethodGet, "acct.local", "/accounts/9", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("inside test-1 changed numeric path /accounts/9 (second/used) must not get outside /accounts/7 (want 502): status=%d body=%q", st, b)
				}

				// 6c: JSON body read outside recording (U7), asked U11 first (unused) inside test-1.
				hBody := httpint.New(zap.NewNop())
				bgBody := makeDynHTTPMock("bg-search-u7", http.MethodPost, "acct.local", "/search", "application/json", `{"account":"U7"}`, `{"acct":"BG_U7"}`, t0.Add(-2*time.Second))
				mmBody := setupInsideWithOutside(t, bgBody)
				if st, b := sendRawHTTPWithHeaders(t, hBody, mmBody, http.MethodPost, "acct.local", "/search", "application/json", `{"account":"U11"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("inside test-1 changed JSON body read must not get outside recording (want 502): status=%d body=%q", st, b)
				}

				// 6d: Data-returning outside write (U7), asked U11 first inside test-1 -> must refuse.
				hWrite := httpint.New(zap.NewNop())
				bgWrite := makeDynHTTPMock("bg-write-u7", http.MethodPost, "acct.local", "/orders", "application/json", `{"account":"U7"}`, `{"orderId":101,"account":"U7"}`, t0.Add(-2*time.Second))
				mmWrite := setupInsideWithOutside(t, bgWrite)
				if st, b := sendRawHTTPWithHeaders(t, hWrite, mmWrite, http.MethodPost, "acct.local", "/orders", "application/json", `{"account":"U11"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("inside test-1 changed data-returning write must not get outside recording (want 502): status=%d body=%q", st, b)
				}

				// 6e: Status-only 201 outside write (POST /audit with body id U7),
				// asked U11 inside test-1 -> must refuse while exact U7 answers.
				hAudit := httpint.New(zap.NewNop())
				bgAudit := makeDynHTTPMock("bg-audit-u7", http.MethodPost, "acct.local", "/audit", "application/json", `{"id":"U7"}`, ``, t0.Add(-2*time.Second))
				bgAudit.Spec.HTTPResp.StatusCode = http.StatusCreated
				mmAudit := setupInsideWithOutside(t, bgAudit)
				if st, b := sendRawHTTPWithHeaders(t, hAudit, mmAudit, http.MethodPost, "acct.local", "/audit", "application/json", `{"id":"U11"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("inside test-1 changed status-only POST /audit must not get outside recording (want 502): status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hAudit, mmAudit, http.MethodPost, "acct.local", "/audit", "application/json", `{"id":"U7"}`, nil); st != http.StatusCreated {
					t.Fatalf("inside test-1 exact POST /audit U7 must still answer 201: status=%d body=%q", st, b)
				}
			})

			// 7. UUID as customer id in reads (path, query, and JSON body) against
			// outside recordings: refused in the ordinary gap and inside an open test
			// (both orders), while same customer with a fresh X-Request-Id header stays
			// answered.
			t.Run("uuid_customer_id_refused_in_gap_and_inside_test_x_request_id_allowed", func(t *testing.T) {
				const uuidA = "11111111-2222-4333-8444-555555555555"
				const uuidB = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
				const reqID1 = "99999999-8888-4777-8666-111111111111"
				const reqID2 = "77777777-6666-4555-8444-222222222222"

				setupOutsideRec := func(t *testing.T, rec *models.Mock, enterTest bool) *MockManager {
					t.Helper()
					rec.TestModeInfo.IsFiltered = false
					rec.TestModeInfo.Lifetime = models.LifetimeSession
					rec.TestModeInfo.LifetimeDerived = true
					rec.TestModeInfo.Consume = models.ConsumeReuse
					rec.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

					t1Own := makeDynHTTPMock("t1-own-health", http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
					t1Own.TestModeInfo.IsFiltered = true
					t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
					t1Own.TestModeInfo.LifetimeDerived = true
					t1Own.TestModeInfo.Consume = models.ConsumeCursorSaturate
					t1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SeedStartupCutoff(t0)
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "test-1", Start: t0.Add(1 * time.Second), End: t0.Add(4 * time.Second)},
						{TestCase: "test-2", Start: t0.Add(10 * time.Second), End: t0.Add(14 * time.Second)},
					})
					wireRecordedAllForTest(mm, []*models.Mock{rec, t1Own})
					mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{rec}, models.BaseTime, t0.Add(4*time.Second))
					mm.ServeExactWorker([]string{rec.Name})
					mm.ServeExactPool(models.PoolKeyNone, []string{rec.Name})
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					if !enterTest {
						mm.ServeExactPool(models.PoolKeyNone, []string{rec.Name})
					}
					return mm
				}

				for _, enterTest := range []bool{false, true} {
					phase := "gap"
					if enterTest {
						phase = "inside_test"
					}
					// Path UUID: /accounts/{uuid}
					// Between tests (gap), a changed READ with a new app-made UUID
					// answers as v3.13.23 does (with one notice); inside a test it
					// remains refused (502).
					hPath := httpint.New(zap.NewNop())
					mPath := makeDynHTTPMock("uuid-path-"+phase, http.MethodGet, "acct.local", "/accounts/"+uuidA, "", "", `{"balance":700}`, t0.Add(5*time.Second))
					mPath.Spec.HTTPReq.Header["X-Request-Id"] = reqID1
					mmPath := setupOutsideRec(t, mPath, enterTest)
					if st, b := sendRawHTTPWithHeaders(t, hPath, mmPath, http.MethodGet, "acct.local", "/accounts/"+uuidB, "", "", map[string]string{"X-Request-Id": reqID2}); enterTest {
						if st != http.StatusBadGateway {
							t.Fatalf("%s path UUID-B must be refused (502), got status=%d body=%q", phase, st, b)
						}
					} else if st != http.StatusOK || !strings.Contains(b, "700") {
						t.Fatalf("%s path UUID-B changed read between tests must answer 200 as released, got status=%d body=%q", phase, st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, hPath, mmPath, http.MethodGet, "acct.local", "/accounts/"+uuidA, "", "", map[string]string{"X-Request-Id": reqID2}); st != http.StatusOK || !strings.Contains(b, "700") {
						t.Fatalf("%s path UUID-A with fresh X-Request-Id must answer 200, got status=%d body=%q", phase, st, b)
					}

					// Query UUID: /accounts?id={uuid}
					hQuery := httpint.New(zap.NewNop())
					mQuery := makeDynHTTPMock("uuid-query-"+phase, http.MethodGet, "acct.local", "/accounts?id="+uuidA, "", "", `{"balance":700}`, t0.Add(5*time.Second))
					mQuery.Spec.HTTPReq.URLParams = map[string]string{"id": uuidA}
					mQuery.Spec.HTTPReq.Header["X-Request-Id"] = reqID1
					mmQuery := setupOutsideRec(t, mQuery, enterTest)
					if st, b := sendRawHTTPWithHeaders(t, hQuery, mmQuery, http.MethodGet, "acct.local", "/accounts?id="+uuidB, "", "", map[string]string{"X-Request-Id": reqID2}); enterTest {
						if st != http.StatusBadGateway {
							t.Fatalf("%s query UUID-B must be refused (502), got status=%d body=%q", phase, st, b)
						}
					} else if st != http.StatusOK || !strings.Contains(b, "700") {
						t.Fatalf("%s query UUID-B changed read between tests must answer 200 as released, got status=%d body=%q", phase, st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, hQuery, mmQuery, http.MethodGet, "acct.local", "/accounts?id="+uuidA, "", "", map[string]string{"X-Request-Id": reqID2}); st != http.StatusOK || !strings.Contains(b, "700") {
						t.Fatalf("%s query UUID-A with fresh X-Request-Id must answer 200, got status=%d body=%q", phase, st, b)
					}

					// Body UUID: POST /accounts/find {"id":"<uuid>"}
					hBody := httpint.New(zap.NewNop())
					mBody := makeDynHTTPMock("uuid-body-"+phase, http.MethodPost, "acct.local", "/accounts/find", "application/json", `{"id":"`+uuidA+`"}`, `{"balance":700}`, t0.Add(5*time.Second))
					mBody.Spec.HTTPReq.Header["X-Request-Id"] = reqID1
					mmBody := setupOutsideRec(t, mBody, enterTest)
					if st, b := sendRawHTTPWithHeaders(t, hBody, mmBody, http.MethodPost, "acct.local", "/accounts/find", "application/json", `{"id":"`+uuidB+`"}`, map[string]string{"X-Request-Id": reqID2}); st != http.StatusBadGateway {
						t.Fatalf("%s body UUID-B must be refused (502), got status=%d body=%q", phase, st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, hBody, mmBody, http.MethodPost, "acct.local", "/accounts/find", "application/json", `{"id":"`+uuidA+`"}`, map[string]string{"X-Request-Id": reqID2}); st != http.StatusOK || !strings.Contains(b, "700") {
						t.Fatalf("%s body UUID-A with fresh X-Request-Id must answer 200, got status=%d body=%q", phase, st, b)
					}
				}
			})

			// 8. Equal read always gets its own recording, whoever took it before:
			// inside a test with own unused recording mA (GET /orders/<uuidA>),
			// Call 1 (GET /orders/<uuidB>) consumes mA as a look-alike; Call 2
			// (equal GET /orders/<uuidA>) MUST still receive 200 mA in both modes.
			t.Run("equal_read_always_gets_own_recording_after_lookalike_claim", func(t *testing.T) {
				const uuidA = "11111111-2222-4333-8444-555555555555"
				const uuidB = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
				h := httpint.New(zap.NewNop())
				mA := makeDynHTTPMock("own-order-a", http.MethodGet, "orders.local", "/orders/"+uuidA, "", "", `{"order":"A-exact"}`, t0.Add(2*time.Second))
				mA.TestModeInfo.IsFiltered = true
				mA.TestModeInfo.Lifetime = models.LifetimePerTest
				mA.TestModeInfo.LifetimeDerived = true
				mA.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mA.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, []*models.Mock{mA})
				mm.SetMocksWithWindow([]*models.Mock{mA}, nil, models.BaseTime, t0.Add(10*time.Second))
				mm.ServeExactTest("tc-equal-after-claim", []*models.Mock{mA})

				// Call 1: B consumes own unused recording mA as app-made UUID.
				if st1, b1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "orders.local", "/orders/"+uuidB, "", "", nil); st1 != http.StatusOK || !strings.Contains(b1, "A-exact") {
					t.Fatalf("Call 1 (B on own unused mA) failed: status=%d body=%q", st1, b1)
				}
				// Call 2: exact equal recorded read A must still get mA in BOTH modes.
				if st2, b2 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "orders.local", "/orders/"+uuidA, "", "", nil); st2 != http.StatusOK || !strings.Contains(b2, "A-exact") {
					t.Fatalf("Call 2 (exact equal A after B consumed mA) must get mA (200), got status=%d body=%q", st2, b2)
				}

				// Data-bearing POST lookup: POST /accounts/find {"id":uuidB}
				// consumes own mPostA; exact POST /accounts/find {"id":uuidA}
				// must still receive 200 mPostA in both modes.
				hPost := httpint.New(zap.NewNop())
				mPostA := makeDynHTTPMock("own-post-find-a", http.MethodPost, "orders.local", "/accounts/find", "application/json", `{"id":"`+uuidA+`"}`, `{"account":"A-exact","balance":420}`, t0.Add(2*time.Second))
				mPostA.TestModeInfo.IsFiltered = true
				mPostA.TestModeInfo.Lifetime = models.LifetimePerTest
				mPostA.TestModeInfo.LifetimeDerived = true
				mPostA.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mPostA.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mmPost := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmPost.Close)
				mmPost.SetExactMatching(true)
				mmPost.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
				mmPost.ResetForReplaySession()
				mmPost.ArmSetFence()
				wireRecordedAllForTest(mmPost, []*models.Mock{mPostA})
				mmPost.SetMocksWithWindow([]*models.Mock{mPostA}, nil, models.BaseTime, t0.Add(10*time.Second))
				mmPost.ServeExactTest("tc-post-equal-after-claim", []*models.Mock{mPostA})

				if st1, b1 := sendRawHTTPWithHeaders(t, hPost, mmPost, http.MethodPost, "orders.local", "/accounts/find", "application/json", `{"id":"`+uuidB+`"}`, nil); st1 != http.StatusOK || !strings.Contains(b1, "A-exact") {
					t.Fatalf("POST Call 1 (B on own unused mPostA) failed: status=%d body=%q", st1, b1)
				}
				if st2, b2 := sendRawHTTPWithHeaders(t, hPost, mmPost, http.MethodPost, "orders.local", "/accounts/find", "application/json", `{"id":"`+uuidA+`"}`, nil); st2 != http.StatusOK || !strings.Contains(b2, "A-exact") {
					t.Fatalf("POST Call 2 (exact equal A after B consumed mPostA) must get mPostA (200), got status=%d body=%q", st2, b2)
				}
			})

			// 9. Outside second look must never guess across secret-redacted URL
			// recordings when no URLRedaction verifier is registered.
			t.Run("redacted_url_outside_refused_without_callback_in_proven", func(t *testing.T) {
				httpint.SetURLRedaction(nil)
				h := httpint.New(zap.NewNop())
				red1 := "KEPLOY_OBFUSCATED_111111111111"
				red2 := "KEPLOY_OBFUSCATED_222222222222"
				m1 := makeDynHTTPMock("red-u1", http.MethodGet, "api.internal", "/kv?api_secret="+red1, "", "", `{"user":"one"}`, t0.Add(100*time.Millisecond))
				m1.Spec.HTTPReq.URLParams = map[string]string{"api_secret": red1}
				m1.Noise = []string{"^" + red1 + "$"}
				m2 := makeDynHTTPMock("red-u2", http.MethodGet, "api.internal", "/kv?api_secret="+red2, "", "", `{"user":"two"}`, t0.Add(200*time.Millisecond))
				m2.Spec.HTTPReq.URLParams = map[string]string{"api_secret": red2}
				m2.Noise = []string{"^" + red2 + "$"}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, t0.Add(2*time.Hour))
				if proven == "1" {
					mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})
				} else {
					mm.SetFilteredMocksWithMappingWindow([]*models.Mock{m1, m2}, nil, t0, t0.Add(5*time.Second))
				}

				st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.internal", "/kv?api_secret=wiring_user2_sec_bravo88", "", "", nil)
				if proven == "1" {
					if st == http.StatusOK {
						t.Fatalf("proven=1 without URLRedaction callback must refuse redacted URL query (not 200), got status=%d body=%q", st, b)
					}
				} else if strings.Contains(b, `"user":"two"`) {
					t.Fatalf("default mode without URLRedaction callback must not disambiguate sec2 to m2, got status=%d body=%q", st, b)
				}
			})

			// 10. Own already-used recording inside a test must never answer an
			// unrecognized text or numeric id (/accounts/U11 after /accounts/U7
			// or /accounts/9 after /accounts/7), while the recorded id answers.
			t.Run("own_used_recording_refuses_changed_text_and_numeric_ids", func(t *testing.T) {
				for _, tcID := range []struct {
					name    string
					recPath string
					altPath string
					want    string
				}{
					{name: "text_U7_then_U11", recPath: "/accounts/U7", altPath: "/accounts/U11", want: `"acct":"U7"`},
					{name: "numeric_7_then_9", recPath: "/accounts/7", altPath: "/accounts/9", want: `"acct":"7"`},
				} {
					h := httpint.New(zap.NewNop())
					mOwn := makeDynHTTPMock("own-"+tcID.name, http.MethodGet, "acct.local", tcID.recPath, "", "", "{"+tcID.want+"}", t0.Add(2*time.Second))
					mOwn.TestModeInfo.IsFiltered = true
					mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
					mOwn.TestModeInfo.LifetimeDerived = true
					mOwn.TestModeInfo.Consume = models.ConsumeCursorSaturate
					mOwn.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					wireRecordedAllForTest(mm, []*models.Mock{mOwn})
					mm.SetMocksWithWindow([]*models.Mock{mOwn}, nil, models.BaseTime, t0.Add(10*time.Second))
					mm.ServeExactTest("tc-"+tcID.name, []*models.Mock{mOwn})

					if st1, b1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "acct.local", tcID.recPath, "", "", nil); st1 != http.StatusOK || !strings.Contains(b1, tcID.want) {
						t.Fatalf("%s: recorded %s failed: status=%d body=%q", tcID.name, tcID.recPath, st1, b1)
					}
					if st2, b2 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "acct.local", tcID.altPath, "", "", nil); st2 != http.StatusBadGateway {
						t.Fatalf("%s: unrecorded %s after used %s must refuse (502), got status=%d body=%q", tcID.name, tcID.altPath, tcID.recPath, st2, b2)
					}
				}
			})

			// 11. Legacy unstated-lifetime outside writes saturate on W2 in a
			// post-test gap rather than restarting back at W1.
			t.Run("legacy_no_lifetime_outside_writes_saturate_on_last_in_gap", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mkLegacyWrite := func(name, tag string, ts time.Time) *models.Mock {
					m := makeDynHTTPMock(name, http.MethodPost, "events.local", "/events", "application/json", `{"type":"ping"}`, `{"reply":"`+tag+`"}`, ts)
					delete(m.Spec.Metadata, models.MetadataLifetimeKey)
					m.Spec.Metadata["type"] = ""
					m.TestModeInfo = models.TestModeInfo{}
					m.DeriveLifetime()
					return m
				}
				w1 := mkLegacyWrite("legacy-w1", "W1", t0.Add(-2*time.Second))
				w2 := mkLegacyWrite("legacy-w2", "W2", t0.Add(-1*time.Second))
				t1Own := makeDynHTTPMock("t1-health-leg", http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
				t1Own.TestModeInfo.IsFiltered = true
				t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
				t1Own.TestModeInfo.LifetimeDerived = true
				t1Own.TestModeInfo.Consume = models.ConsumeCursorSaturate
				t1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(20 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, []*models.Mock{w1, w2, t1Own})
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{w1, w2}, models.BaseTime, models.BaseTime)
				mm.ServeExactWorker([]string{w1.Name, w2.Name})
				mm.ServeExactPool(models.PoolKeyNone, []string{w1.Name, w2.Name})

				// At app start: W1 -> W2 -> W2.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "events.local", "/events", "application/json", `{"type":"ping"}`, nil); st != http.StatusOK || !strings.Contains(b, "W1") {
					t.Fatalf("start #1 want W1, got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "events.local", "/events", "application/json", `{"type":"ping"}`, nil); st != http.StatusOK || !strings.Contains(b, "W2") {
					t.Fatalf("start #2 want W2, got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "events.local", "/events", "application/json", `{"type":"ping"}`, nil); st != http.StatusOK || !strings.Contains(b, "W2") {
					t.Fatalf("start #3 want W2 repeat, got status=%d body=%q", st, b)
				}

				// Open and close test-1 -> enter post-test gap: must still saturate on W2.
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool(models.PoolKeyNone, []string{w1.Name, w2.Name})
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "events.local", "/events", "application/json", `{"type":"ping"}`, nil); st != http.StatusOK || !strings.Contains(b, "W2") {
					t.Fatalf("gap equal write want W2 repeat (not W1), got status=%d body=%q", st, b)
				}
			})

			// 12. Masked address values inside an open test (masking installed):
			// - Two recorded keys both used live: each always gets its own answer.
			// - One recorded masked key + an unrecorded CI key (or two recorded
			//   masked keys + a third CI key), query or path: answered in shipped
			//   mode (with notice), refused only behind KEPLOY_PROVEN=1.
			t.Run("masked_address_values_inside_test_other_key_answered_two_keys_exact", func(t *testing.T) {
				const (
					key1   = "sk_live_alpha_1111111111"
					key2   = "sk_live_bravo_2222222222"
					key3   = "sk_live_ci_other_3333333"
					mask1  = "KEPLOY_OBF_ALPHA_111111"
					mask2  = "KEPLOY_OBF_BRAVO_222222"
					maskP1 = "KEPLOY_OBF_PATH_111111"
					maskP2 = "KEPLOY_OBF_PATH_222222"
				)
				httpint.SetURLRedaction(func(site httpint.URLRedactionSite, live string) (string, bool) {
					if site.Kind == httpint.URLRedactionQueryParam && site.Name == "api_secret" {
						switch live {
						case key1:
							return mask1, true
						case key2:
							return mask2, true
						}
					}
					if site.Kind == httpint.URLRedactionPathSegment {
						switch live {
						case key1:
							return maskP1, true
						case key2:
							return maskP2, true
						}
					}
					return "", false
				})
				t.Cleanup(func() { httpint.SetURLRedaction(nil) })

				mkMasked := func(name, urlPath, qVal, maskLit, body string, ts time.Time) *models.Mock {
					m := makeDynHTTPMock(name, http.MethodGet, "api.local", urlPath, "", "", body, ts)
					if qVal != "" {
						m.Spec.HTTPReq.URLParams = map[string]string{"api_secret": qVal}
					}
					m.Noise = []string{"^" + maskLit + "$"}
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					return m
				}

				stageTest := func(t *testing.T, id string, mocks []*models.Mock) *MockManager {
					t.Helper()
					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					wireRecordedAllForTest(mm, mocks)
					mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(10*time.Second))
					mm.ServeExactTest(id, mocks)
					return mm
				}

				countUncertainNotices := func(mm *MockManager) int {
					total := 0
					for _, cm := range mm.GetConsumedMocks() {
						if cm.UncertainAnswerCount > 0 {
							total += cm.UncertainAnswerCount
						} else {
							total += len(cm.UncertainAnswers)
						}
					}
					return total
				}

				// 12a: One masked query key recorded, unrecorded CI key live.
				hOneQ := httpint.New(zap.NewNop())
				mOneQ := mkMasked("masked-q-1", "/kv?api_secret="+mask1, mask1, mask1, `{"user":"one"}`, t0.Add(time.Second))
				mmOneQ := stageTest(t, "tc-masked-one-q", []*models.Mock{mOneQ})
				stQ, bQ := sendRawHTTPWithHeaders(t, hOneQ, mmOneQ, http.MethodGet, "api.local", "/kv?api_secret="+key3, "", "", nil)
				if proven == "" {
					if stQ != http.StatusOK || !strings.Contains(bQ, `"user":"one"`) {
						t.Fatalf("shipped other-key masked query must answer 200, got status=%d body=%q", stQ, bQ)
					}
					if n := countUncertainNotices(mmOneQ); n != 1 {
						t.Fatalf("shipped other-key masked query must emit 1 uncertain-answer notice, got %d", n)
					}
				} else if stQ != http.StatusBadGateway {
					t.Fatalf("proven=1 other-key masked query must refuse 502, got status=%d body=%q", stQ, bQ)
				}

				// 12b: One masked path key recorded, unrecorded CI key live.
				hOneP := httpint.New(zap.NewNop())
				mOneP := mkMasked("masked-p-1", "/keys/"+maskP1+"/info", "", maskP1, `{"user":"one"}`, t0.Add(time.Second))
				mmOneP := stageTest(t, "tc-masked-one-p", []*models.Mock{mOneP})
				stP, bP := sendRawHTTPWithHeaders(t, hOneP, mmOneP, http.MethodGet, "api.local", "/keys/"+key3+"/info", "", "", nil)
				if proven == "" {
					if stP != http.StatusOK || !strings.Contains(bP, `"user":"one"`) {
						t.Fatalf("shipped other-key masked path must answer 200, got status=%d body=%q", stP, bP)
					}
					if n := countUncertainNotices(mmOneP); n != 1 {
						t.Fatalf("shipped other-key masked path must emit 1 uncertain-answer notice, got %d", n)
					}
				} else if stP != http.StatusBadGateway {
					t.Fatalf("proven=1 other-key masked path must refuse 502, got status=%d body=%q", stP, bP)
				}

				// 12c: Two masked query keys recorded, both live in reverse order -> each gets its own.
				hTwoQ := httpint.New(zap.NewNop())
				mQ1 := mkMasked("masked-two-q1", "/kv?api_secret="+mask1, mask1, mask1, `{"user":"one"}`, t0.Add(time.Second))
				mQ2 := mkMasked("masked-two-q2", "/kv?api_secret="+mask2, mask2, mask2, `{"user":"two"}`, t0.Add(2*time.Second))
				mmTwoQ := stageTest(t, "tc-masked-two-q", []*models.Mock{mQ1, mQ2})
				if st, b := sendRawHTTPWithHeaders(t, hTwoQ, mmTwoQ, http.MethodGet, "api.local", "/kv?api_secret="+key2, "", "", nil); st != http.StatusOK || !strings.Contains(b, `"user":"two"`) {
					t.Fatalf("two-keys reverse order key2 want user two, got status=%d body=%q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, hTwoQ, mmTwoQ, http.MethodGet, "api.local", "/kv?api_secret="+key1, "", "", nil); st != http.StatusOK || !strings.Contains(b, `"user":"one"`) {
					t.Fatalf("two-keys reverse order key1 want user one, got status=%d body=%q", st, b)
				}
				if n := countUncertainNotices(mmTwoQ); n != 0 {
					t.Fatalf("verified two-keys masked matches must emit 0 uncertain-answer notices, got %d", n)
				}

				// 12d: Two masked query keys recorded, third unrecorded CI key live -> answered in shipped mode.
				hThird := httpint.New(zap.NewNop())
				mT1 := mkMasked("masked-third-q1", "/kv?api_secret="+mask1, mask1, mask1, `{"user":"one"}`, t0.Add(time.Second))
				mT2 := mkMasked("masked-third-q2", "/kv?api_secret="+mask2, mask2, mask2, `{"user":"two"}`, t0.Add(2*time.Second))
				mmThird := stageTest(t, "tc-masked-third-q", []*models.Mock{mT1, mT2})
				st3, b3 := sendRawHTTPWithHeaders(t, hThird, mmThird, http.MethodGet, "api.local", "/kv?api_secret="+key3, "", "", nil)
				if proven == "" {
					if st3 != http.StatusOK || !strings.Contains(b3, `"user":"one"`) {
						t.Fatalf("shipped two-keys-third masked query must answer user one, got status=%d body=%q", st3, b3)
					}
					if n := countUncertainNotices(mmThird); n != 1 {
						t.Fatalf("shipped two-keys-third masked query must emit 1 uncertain-answer notice, got %d", n)
					}
				} else if st3 != http.StatusBadGateway {
					t.Fatalf("proven=1 two-keys-third masked query must refuse 502, got status=%d body=%q", st3, b3)
				}

				// 12e: Outside tests (before first test and in post-test gap),
				// other-key masked query also answers in shipped mode with 1 notice and refuses in proven=1.
				for _, outsidePhase := range []string{"before_first_test", "between_tests_gap"} {
					hOut := httpint.New(zap.NewNop())
					mOut := mkMasked("masked-out-"+outsidePhase, "/kv?api_secret="+mask1, mask1, mask1, `{"user":"one"}`, t0.Add(-time.Second))
					mOut.TestModeInfo.IsFiltered = false
					mOut.TestModeInfo.Lifetime = models.LifetimeSession
					mOut.TestModeInfo.Consume = models.ConsumeReuse
					mOut.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					t1Other := makeDynHTTPMock("t1-other-"+outsidePhase, http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
					t1Other.TestModeInfo.IsFiltered = true
					t1Other.TestModeInfo.Lifetime = models.LifetimePerTest
					t1Other.TestModeInfo.LifetimeDerived = true
					t1Other.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mmOut := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mmOut.Close)
					mmOut.SetExactMatching(true)
					mmOut.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
					mmOut.ResetForReplaySession()
					mmOut.ArmSetFence()
					wireRecordedAllForTest(mmOut, []*models.Mock{mOut, t1Other})
					mmOut.SetMocksWithWindow([]*models.Mock{t1Other}, []*models.Mock{mOut}, models.BaseTime, t0.Add(10*time.Second))
					if outsidePhase == "between_tests_gap" {
						mmOut.ServeExactTest("tc-masked-gap", []*models.Mock{t1Other})
					}
					mmOut.ServeExactPool(models.PoolKeyNone, []string{mOut.Name})
					stO, bO := sendRawHTTPWithHeaders(t, hOut, mmOut, http.MethodGet, "api.local", "/kv?api_secret="+key3, "", "", nil)
					if proven == "" {
						if stO != http.StatusOK || !strings.Contains(bO, `"user":"one"`) {
							t.Fatalf("%s shipped other-key masked query must answer 200, got status=%d body=%q", outsidePhase, stO, bO)
						}
						if n := countUncertainNotices(mmOut); n != 1 {
							t.Fatalf("%s shipped other-key masked query must emit 1 uncertain-answer notice, got %d", outsidePhase, n)
						}
					} else if stO != http.StatusBadGateway {
						t.Fatalf("%s proven=1 other-key masked query must refuse 502, got status=%d body=%q", outsidePhase, stO, bO)
					}
				}

				// 12f: Outside PII-masked URL recording (keployPII metadata without
				// m.Noise verifier) must still answer with 1 uncertain-answer notice
				// outside tests, while cross-test borrowing of another test's
				// PII-masked recording on a changed URL remains blocked.
				for _, outsidePhase := range []string{"before_first_test", "between_tests_gap"} {
					hPII := httpint.New(zap.NewNop())
					mPII := makeDynHTTPMock("pii-out-"+outsidePhase, http.MethodGet, "api.local", "/users/REDACTED_EMAIL/profile", "", "", `{"profile":"ok"}`, t0.Add(-time.Second))
					mPII.Spec.Metadata["keployPII"] = "v1:hmac-sha256:test"
					mPII.Spec.Metadata["keployPIIFields"] = "email: request.url"
					mPII.TestModeInfo.IsFiltered = false
					mPII.TestModeInfo.Lifetime = models.LifetimeSession
					mPII.TestModeInfo.Consume = models.ConsumeReuse
					mPII.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					t1Other := makeDynHTTPMock("pii-t1-other-"+outsidePhase, http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
					t1Other.TestModeInfo.IsFiltered = true
					t1Other.TestModeInfo.Lifetime = models.LifetimePerTest
					t1Other.TestModeInfo.LifetimeDerived = true
					t1Other.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mmPII := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mmPII.Close)
					mmPII.SetExactMatching(true)
					mmPII.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
					mmPII.ResetForReplaySession()
					mmPII.ArmSetFence()
					wireRecordedAllForTest(mmPII, []*models.Mock{mPII, t1Other})
					mmPII.SetMocksWithWindow([]*models.Mock{t1Other}, []*models.Mock{mPII}, models.BaseTime, t0.Add(10*time.Second))
					if outsidePhase == "between_tests_gap" {
						mmPII.ServeExactTest("tc-pii-gap", []*models.Mock{t1Other})
					}
					mmPII.ServeExactPool(models.PoolKeyNone, []string{mPII.Name})
					stPII, bPII := sendRawHTTPWithHeaders(t, hPII, mmPII, http.MethodGet, "api.local", "/users/alice@example.com/profile", "", "", nil)
					if stPII != http.StatusOK || !strings.Contains(bPII, `"profile":"ok"`) {
						t.Fatalf("%s outside PII-masked recording must answer 200, got status=%d body=%q", outsidePhase, stPII, bPII)
					}
					if n := countUncertainNotices(mmPII); n != 1 {
						t.Fatalf("%s outside PII-masked recording must emit 1 uncertain-answer notice, got %d", outsidePhase, n)
					}
				}
				// Cross-test borrowing guard on PII-masked recording: test 2 must
				// not borrow test 1's PII-masked recording on a changed segment.
				hBorrowPII := httpint.New(zap.NewNop())
				mT1PII := makeDynHTTPMock("pii-t1-owned", http.MethodGet, "api.local", "/users/REDACTED_EMAIL/profile", "", "", `{"profile":"t1"}`, t0.Add(time.Second))
				mT1PII.Spec.Metadata["keployPII"] = "v1:hmac-sha256:test"
				mT1PII.Spec.Metadata["keployPIIFields"] = "email: request.url"
				mT1PII.TestModeInfo.IsFiltered = true
				mT1PII.TestModeInfo.Lifetime = models.LifetimePerTest
				mT1PII.TestModeInfo.LifetimeDerived = true
				mT1PII.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mT1PII.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				mT2Other := makeDynHTTPMock("pii-t2-other", http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(2*time.Second))
				mT2Other.TestModeInfo.IsFiltered = true
				mT2Other.TestModeInfo.Lifetime = models.LifetimePerTest
				mT2Other.TestModeInfo.LifetimeDerived = true
				mT2Other.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mmBorrowPII := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmBorrowPII.Close)
				mmBorrowPII.SetExactMatching(true)
				mmBorrowPII.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
				mmBorrowPII.ResetForReplaySession()
				mmBorrowPII.ArmSetFence()
				wireRecordedAllForTest(mmBorrowPII, []*models.Mock{mT1PII, mT2Other})
				mmBorrowPII.SetMocksWithWindow([]*models.Mock{mT1PII, mT2Other}, nil, models.BaseTime, t0.Add(10*time.Second))
				mmBorrowPII.SetPoolOwners(map[string]string{mT1PII.Name: "tc-pii-1", mT2Other.Name: "tc-pii-2"})
				mmBorrowPII.SetOwnersFromMappingFile(true)
				mmBorrowPII.ServeExactTest("tc-pii-2", []*models.Mock{mT2Other})
				stBP, bBP := sendRawHTTPWithHeaders(t, hBorrowPII, mmBorrowPII, http.MethodGet, "api.local", "/users/bob@example.com/profile", "", "", nil)
				if stBP != http.StatusBadGateway {
					t.Fatalf("cross-test borrow of another test's PII-masked recording must refuse 502, got status=%d body=%q", stBP, bBP)
				}
			})

			// 13. Customer UUID / >=10-digit numeric ID in a READ between tests
			// (Ruling HTTP B1 + short-number ruling):
			//  - Short numeric IDs (<10 digits, e.g. 7001 -> 8001) in query/body
			//    refuse 502 (matching v3.13.23's >=10-digit query rule).
			//  - Fresh UUID or >=10-digit customer/user ID when mA's own ID was
			//    NOT asked live and live ID is NOT known from another recording
			//    is answered as 3.13.23 (200 A) with one notice.
			//  - Refused (502) only if:
			//    (a) live ID is known from another recording in the set, OR
			//    (b) the recording's own ID was itself asked live in this replay.
			t.Run("outside_gap_query_uuid_refuses_second_customer_after_first", func(t *testing.T) {
				const uuidA = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
				const uuidB = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
				const uuidFresh1 = "11111111-2222-4333-8444-555555555555"
				const uuidFresh2 = "66666666-7777-4888-8999-aaaaaaaaaaaa"

				// Short numeric query ID (<10 digits: 7001 -> 8001) must refuse 502 (as v3.13.23).
				t.Run("before_first_test_short_numeric_id_refused", func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					mA := makeDynHTTPMock("gap-q-short-a", http.MethodGet, "api.local", "/account?customer_id=7001", "", "", `{"customer":"A"}`, t0.Add(3*time.Second))
					mA.Spec.HTTPReq.URLParams = map[string]string{"customer_id": "7001"}
					mA.TestModeInfo.IsFiltered = false
					mA.TestModeInfo.Lifetime = models.LifetimeSession
					mA.TestModeInfo.Consume = models.ConsumeReuse
					mA.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

					mT1 := makeDynHTTPMock("gap-q-short-t1", http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(time.Second))
					mT1.TestModeInfo.IsFiltered = true
					mT1.TestModeInfo.Lifetime = models.LifetimePerTest
					mT1.TestModeInfo.LifetimeDerived = true
					mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(proven == "1")
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					wireRecordedAllForTest(mm, []*models.Mock{mT1, mA})
					mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mA}, models.BaseTime, t0.Add(10*time.Second))
					mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name})

					st, body := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/account?customer_id=8001", "", "", nil)
					if st != http.StatusBadGateway {
						t.Fatalf("short numeric query 7001->8001 must refuse 502 (as v3.13.23), got status=%d body=%q", st, body)
					}
				})

				cases := []struct {
					name   string
					inGap  bool
					valA   string
					valB   string
					fresh1 string
					fresh2 string
				}{
					{name: "between_tests_gap_uuid", inGap: true, valA: uuidA, valB: uuidB, fresh1: uuidFresh1, fresh2: uuidFresh2},
					{name: "before_first_test_long_numeric_id", inGap: false, valA: "1000007001", valB: "1000009002", fresh1: "1000008001", fresh2: "1000008002"},
				}
				for _, tc := range cases {
					// Fresh IDs when mA's own ID was NOT asked live -> 200 A (as 3.13.23).
					t.Run(tc.name+"_fresh_answered", func(t *testing.T) {
						h := httpint.New(zap.NewNop())
						mA := makeDynHTTPMock("gap-q-fresh-a-"+tc.name, http.MethodGet, "api.local", "/account?customer_id="+tc.valA, "", "", `{"customer":"A"}`, t0.Add(3*time.Second))
						mA.Spec.HTTPReq.URLParams = map[string]string{"customer_id": tc.valA}
						mA.TestModeInfo.IsFiltered = false
						mA.TestModeInfo.Lifetime = models.LifetimeSession
						mA.TestModeInfo.Consume = models.ConsumeReuse
						mA.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

						mT1 := makeDynHTTPMock("gap-q-fresh-t1-"+tc.name, http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(time.Second))
						mT1.TestModeInfo.IsFiltered = true
						mT1.TestModeInfo.Lifetime = models.LifetimePerTest
						mT1.TestModeInfo.LifetimeDerived = true
						mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

						mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(proven == "1")
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
						mm.ResetForReplaySession()
						mm.ArmSetFence()
						wireRecordedAllForTest(mm, []*models.Mock{mT1, mA})
						mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mA}, models.BaseTime, t0.Add(10*time.Second))
						if tc.inGap {
							mm.ServeExactTest("tc-q-fresh-1", []*models.Mock{mT1})
						}
						mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name})

						st1, b1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/account?customer_id="+tc.fresh1, "", "", nil)
						if st1 != http.StatusOK || !strings.Contains(b1, `"customer":"A"`) {
							t.Fatalf("%s fresh1 want 200 A, got status=%d body=%q", tc.name, st1, b1)
						}
						st2, b2 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/account?customer_id="+tc.fresh2, "", "", nil)
						if st2 != http.StatusOK || !strings.Contains(b2, `"customer":"A"`) {
							t.Fatalf("%s fresh2 (own id never asked) want 200 A, got status=%d body=%q", tc.name, st2, b2)
						}
					})

					// Condition (a): live ID known from another recording -> 502 refused.
					t.Run(tc.name+"_known_other_recording_refused", func(t *testing.T) {
						h := httpint.New(zap.NewNop())
						mA := makeDynHTTPMock("gap-q-known-a-"+tc.name, http.MethodGet, "api.local", "/account?customer_id="+tc.valA, "", "", `{"customer":"A"}`, t0.Add(3*time.Second))
						mA.Spec.HTTPReq.URLParams = map[string]string{"customer_id": tc.valA}
						mA.TestModeInfo.IsFiltered = false
						mA.TestModeInfo.Lifetime = models.LifetimeSession
						mA.TestModeInfo.Consume = models.ConsumeReuse
						mA.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

						mOther := makeDynHTTPMock("gap-q-known-other-"+tc.name, http.MethodGet, "api.local", "/account?customer_id="+tc.valB, "", "", `{"customer":"B"}`, t0.Add(time.Second))
						mOther.Spec.HTTPReq.URLParams = map[string]string{"customer_id": tc.valB}
						mOther.TestModeInfo.IsFiltered = true
						mOther.TestModeInfo.Lifetime = models.LifetimePerTest
						mOther.TestModeInfo.LifetimeDerived = true
						mOther.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

						mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(proven == "1")
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
						mm.ResetForReplaySession()
						mm.ArmSetFence()
						wireRecordedAllForTest(mm, []*models.Mock{mOther, mA})
						if tc.inGap {
							mm.SetMocksWithWindow([]*models.Mock{mOther}, []*models.Mock{mA}, models.BaseTime, t0.Add(10*time.Second))
							mm.ServeExactTest("tc-q-known-1", []*models.Mock{mOther})
						} else {
							mm.SetMocksWithWindow(nil, []*models.Mock{mA}, models.BaseTime, t0.Add(10*time.Second))
						}
						mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name})

						stB, bB := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/account?customer_id="+tc.valB, "", "", nil)
						if stB != http.StatusBadGateway {
							t.Fatalf("%s live id known from another recording must refuse 502, got status=%d body=%q", tc.name, stB, bB)
						}
					})

					// Condition (b): recording's own ID asked live -> later different ID refused 502.
					t.Run(tc.name+"_own_id_asked_live_refuses_other", func(t *testing.T) {
						h := httpint.New(zap.NewNop())
						mA := makeDynHTTPMock("gap-q-uuid-a-"+tc.name, http.MethodGet, "api.local", "/account?customer_id="+tc.valA, "", "", `{"customer":"A"}`, t0.Add(3*time.Second))
						mA.Spec.HTTPReq.URLParams = map[string]string{"customer_id": tc.valA}
						mA.TestModeInfo.IsFiltered = false
						mA.TestModeInfo.Lifetime = models.LifetimeSession
						mA.TestModeInfo.Consume = models.ConsumeReuse
						mA.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

						mT1 := makeDynHTTPMock("gap-q-t1-"+tc.name, http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(time.Second))
						mT1.TestModeInfo.IsFiltered = true
						mT1.TestModeInfo.Lifetime = models.LifetimePerTest
						mT1.TestModeInfo.LifetimeDerived = true
						mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

						mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(proven == "1")
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
						mm.ResetForReplaySession()
						mm.ArmSetFence()
						wireRecordedAllForTest(mm, []*models.Mock{mT1, mA})
						mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mA}, models.BaseTime, t0.Add(10*time.Second))
						if tc.inGap {
							mm.ServeExactTest("tc-q-1", []*models.Mock{mT1})
						}
						mm.ServeExactPool(models.PoolKeyNone, []string{mA.Name})

						stA, bA := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/account?customer_id="+tc.valA, "", "", nil)
						if stA != http.StatusOK || !strings.Contains(bA, `"customer":"A"`) {
							t.Fatalf("%s recorded customer A want 200 A, got status=%d body=%q", tc.name, stA, bA)
						}
						stB, bB := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/account?customer_id="+tc.valB, "", "", nil)
						if stB != http.StatusBadGateway {
							t.Fatalf("%s after own id asked live, other customer B must refuse 502, got status=%d body=%q", tc.name, stB, bB)
						}
					})
				}
			})

			// 14. POST /find read with entity id and moving clock timestamp in
			// JSON body between tests: must pick the recording whose id matches
			// (whether echoed or non-echoed response), never another id's
			// recording, and refuse a never-recorded id.
			t.Run("outside_gap_post_find_body_id_and_time_picks_right_id", func(t *testing.T) {
				nowAt := t0.Add(90 * time.Second).UTC().Format("2006-01-02T15:04:05.000Z")
				recAt1 := t0.Add(-10 * time.Second).UTC().Format("2006-01-02T15:04:05.000Z")
				recAt2 := t0.Add(-5 * time.Second).UTC().Format("2006-01-02T15:04:05.000Z")

				for _, respMode := range []struct {
					name  string
					resp3 string
					resp7 string
				}{
					{name: "echoed", resp3: "own-1811003", resp7: "own-1811007"},
					{name: "non_echoed", resp3: `{"balance":300}`, resp7: `{"balance":700}`},
				} {
					h := httpint.New(zap.NewNop())
					m3 := makeDynHTTPMock("find-1811003-"+respMode.name, http.MethodPost, "api.local", "/find",
						"application/json", `{"id":1811003,"at":"`+recAt1+`"}`, respMode.resp3, t0.Add(-10*time.Second))
					m7 := makeDynHTTPMock("find-1811007-"+respMode.name, http.MethodPost, "api.local", "/find",
						"application/json", `{"id":1811007,"at":"`+recAt2+`"}`, respMode.resp7, t0.Add(-5*time.Second))
					for _, m := range []*models.Mock{m3, m7} {
						m.TestModeInfo.IsFiltered = false
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.Consume = models.ConsumeReuse
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					}
					mT1 := makeDynHTTPMock("find-t1-"+respMode.name, http.MethodGet, "svc.local", "/health", "", "", `{"ok":true}`, t0.Add(time.Second))
					mT1.TestModeInfo.IsFiltered = true
					mT1.TestModeInfo.Lifetime = models.LifetimePerTest
					mT1.TestModeInfo.LifetimeDerived = true
					mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(90 * time.Second), true })
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					wireRecordedAllForTest(mm, []*models.Mock{mT1, m3, m7})
					mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{m3, m7}, models.BaseTime, t0.Add(10*time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-find-1", Start: t0, End: t0.Add(5 * time.Second)}})
					mm.ServeExactTest("tc-find-1", []*models.Mock{mT1})
					mm.ServeExactPool(models.PoolKeyNone, []string{m3.Name, m7.Name})

					st7, b7 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/find",
						"application/json", `{"id":1811007,"at":"`+nowAt+`"}`, nil)
					if st7 != http.StatusOK || !strings.Contains(b7, respMode.resp7) {
						t.Fatalf("%s POST /find id=1811007 want 200 %q, got status=%d body=%q", respMode.name, respMode.resp7, st7, b7)
					}
					st99, b99 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/find",
						"application/json", `{"id":1811099,"at":"`+nowAt+`"}`, nil)
					if st99 != http.StatusBadGateway {
						t.Fatalf("%s POST /find unrecorded id=1811099 must refuse 502, got status=%d body=%q", respMode.name, st99, b99)
					}
				}
			})

			// 15. After a PII-masked answer inside an open test arms
			// ExactMatchingSuppressed, follow-up changed read, changed write,
			// and equal repeat within the open test must all answer cleanly.
			t.Run("after_masked_answer_open_test_changed_read_write_repeat", func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				mMask := makeDynHTTPMock("sup-mask", http.MethodGet, "api.local", "/me", "", "", `{"email":"REDACTED_EMAIL"}`, t0.Add(time.Second))
				mMask.Spec.Metadata["keployPII"] = "v1:hmac-sha256:test"
				mMask.Spec.Metadata["keployPIIFields"] = "email: response.body"
				mRead := makeDynHTTPMock("sup-read", http.MethodGet, "api.local", "/users/1001/profile", "", "", `{"role":"member"}`, t0.Add(2*time.Second))
				mWrite := makeDynHTTPMock("sup-write", http.MethodPost, "api.local", "/audit", "application/json", `{"actor":"REDACTED_EMAIL","op":"login"}`, `{"saved":true}`, t0.Add(3*time.Second))
				mRepeat := makeDynHTTPMock("sup-repeat", http.MethodGet, "api.local", "/flags", "", "", `{"beta":true}`, t0.Add(4*time.Second))
				mocks := []*models.Mock{mMask, mRead, mWrite, mRepeat}
				for _, m := range mocks {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				}

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(10*time.Second))
				mm.ServeExactTest("tc-after-masked", mocks)

				// 1) Serve the PII-masked answer -> exact matching stays armed, delivered fakes recorded.
				stM, bM := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me", "", "", nil)
				if stM != http.StatusOK || !strings.Contains(bM, "REDACTED_EMAIL") {
					t.Fatalf("masked answer want 200, got status=%d body=%q", stM, bM)
				}
				if mm.ExactMatchingSuppressed() || !mm.ExactMatchingArmed() {
					t.Fatalf("serving masked answer must keep ExactMatchingArmed=true and ExactMatchingSuppressed=false")
				}
				// 2) Changed read after masked answer (open test's own unused same-shape recording).
				stR, bR := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/users/2002/profile", "", "", nil)
				if stR != http.StatusOK || !strings.Contains(bR, `"role":"member"`) {
					t.Fatalf("changed read after masked answer want 200, got status=%d body=%q", stR, bR)
				}
				// 3) Changed write after masked answer (open test's own unused same-shape recording).
				stW, bW := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/audit", "application/json", `{"actor":"alice@example.com","op":"login"}`, nil)
				if stW != http.StatusOK || !strings.Contains(bW, `"saved":true`) {
					t.Fatalf("changed write after masked answer want 200, got status=%d body=%q", stW, bW)
				}
				// 4) Equal repeat after masked answer: first call answers 200; under
				// proven=1 (exact matching stays armed) a single recorded call is not
				// repeated, while shipped_proven=0 allows read repeats.
				for rep := 1; rep <= 2; rep++ {
					stE, bE := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/flags", "", "", nil)
					if rep == 2 && proven == "1" {
						if stE == http.StatusOK {
							t.Fatalf("proven=1 equal repeat #2 after single recorded call must refuse, got 200 body=%q", bE)
						}
						continue
					}
					if stE != http.StatusOK || !strings.Contains(bE, `"beta":true`) {
						t.Fatalf("equal repeat #%d after masked answer want 200, got status=%d body=%q", rep, stE, bE)
					}
				}
			})

			// 16. ISO-8601 timestamp in URL path between tests: GET /reports/<time>/<id>,
			// GET /reports/<time>, POST /claims/<time>, and POST /runs/<time> must
			// normalize the full timestamp segment in idKey so every pause matches
			// its own recording in O(1) without returning an earlier pause's answer.
			t.Run("outside_gap_iso_timestamp_in_path_reads_and_writes", func(t *testing.T) {
				var pool []*models.Mock
				for n := 1; n <= 3; n++ {
					rt := t0.Add(time.Duration(n) * 600 * time.Millisecond)
					at := rt.UTC().Format("2006-01-02T15:04:05.000Z")
					mPath := makeDynHTTPMock(fmt.Sprintf("iso-cpath-%d", n), http.MethodGet, "127.0.0.1:8097",
						fmt.Sprintf("/reports/%s/%d", at, 1815000+n), "", "", fmt.Sprintf("own-%d", 1815000+n), rt)
					mBare := makeDynHTTPMock(fmt.Sprintf("iso-cbare-%d", n), http.MethodGet, "127.0.0.1:8097",
						fmt.Sprintf("/reports/%s", at), "", "", fmt.Sprintf("own-%d", 1817000+n), rt)
					mClaim := makeDynHTTPMock(fmt.Sprintf("iso-cclaim-%d", n), http.MethodPost, "127.0.0.1:8097",
						fmt.Sprintf("/claims/%s", at), "application/json", fmt.Sprintf(`{"id":%d}`, 1816000+n), fmt.Sprintf("wrote-%d", 1816000+n), rt)
					mRun := makeDynHTTPMock(fmt.Sprintf("iso-crun-%d", n), http.MethodPost, "127.0.0.1:8097",
						fmt.Sprintf("/runs/%s", at), "application/json", `{}`, fmt.Sprintf("wrote-%d", 1818000+n), rt)
					for _, m := range []*models.Mock{mPath, mBare, mClaim, mRun} {
						m.TestModeInfo.IsFiltered = false
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.TestModeInfo.LifetimeDerived = true
						m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					}
					pool = append(pool, mPath, mBare, mClaim, mRun)
				}
				mT1 := makeDynHTTPMock("iso-tc1", http.MethodGet, "127.0.0.1:8097", "/own/1000001", "", "", "own-1000001", t0.Add(100*time.Millisecond))
				mT1.TestModeInfo.IsFiltered = true
				mT1.TestModeInfo.Lifetime = models.LifetimePerTest
				mT1.TestModeInfo.LifetimeDerived = true
				mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				liveBase := t0.Add(90 * time.Second)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				all := append([]*models.Mock{mT1}, pool...)
				wireRecordedAllForTest(mm, all)
				mm.SetMocksWithWindow([]*models.Mock{mT1}, pool, models.BaseTime, t0.Add(20*time.Second))
				mm.ServeExactTest("tc-iso-1", []*models.Mock{mT1})
				names := make([]string, len(pool))
				for i, m := range pool {
					names[i] = m.Name
				}
				mm.ServeExactPool(models.PoolKeyNone, names)

				h := httpint.New(zap.NewNop())
				for n := 1; n <= 3; n++ {
					at := liveBase.Add(time.Duration(n) * 600 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
					stP, bP := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/reports/%s/%d", at, 1815000+n), "", "", nil)
					if want := fmt.Sprintf("own-%d", 1815000+n); stP != http.StatusOK || !strings.Contains(bP, want) {
						t.Fatalf("n=%d c-path GET /reports/<t>/%d want 200 %q, got (%d, %q)", n, 1815000+n, want, stP, bP)
					}
					stB, bB := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/reports/%s", at), "", "", nil)
					if want := fmt.Sprintf("own-%d", 1817000+n); stB != http.StatusOK || !strings.Contains(bB, want) {
						t.Fatalf("n=%d c-bare GET /reports/<t> want 200 %q, got (%d, %q)", n, want, stB, bB)
					}
					stC, bC := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", fmt.Sprintf("/claims/%s", at), "application/json", fmt.Sprintf(`{"id":%d}`, 1816000+n), nil)
					if want := fmt.Sprintf("wrote-%d", 1816000+n); stC != http.StatusOK || !strings.Contains(bC, want) {
						t.Fatalf("n=%d c-path POST /claims/<t> want 200 %q, got (%d, %q)", n, want, stC, bC)
					}
					stR, bR := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", fmt.Sprintf("/runs/%s", at), "application/json", `{}`, nil)
					if want := fmt.Sprintf("wrote-%d", 1818000+n); stR != http.StatusOK || !strings.Contains(bR, want) {
						t.Fatalf("n=%d c-bare POST /runs/<t> want 200 %q, got (%d, %q)", n, want, stR, bR)
					}
				}
				// Never-recorded id on c-path must refuse 502.
				atMiss := liveBase.Add(4 * time.Second).UTC().Format("2006-01-02T15:04:05.000Z")
				stM, bM := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/reports/%s/1815099", atMiss), "", "", nil)
				if stM != http.StatusBadGateway {
					t.Fatalf("c-path never-recorded id 1815099 must refuse 502, got (%d, %q)", stM, bM)
				}
			})

			// 17. Immediate replay (<60s after recording) with moved timestamps in
			// body, query, and path between tests must match cleanly (not refuse
			// during the first 60s), while a non-shifted or unrelated jump stays
			// refused and emits time-only advice rather than "record again".
			t.Run("outside_gap_immediate_replay_under_60s_and_time_only_advice", func(t *testing.T) {
				for _, shift := range []time.Duration{5 * time.Second, 25 * time.Second, 55 * time.Second} {
					t.Run(fmt.Sprintf("shift_%ds", int(shift.Seconds())), func(t *testing.T) {
						var pool []*models.Mock
						for n := 1; n <= 4; n++ {
							rt := t0.Add(time.Duration(n) * 600 * time.Millisecond)
							at := rt.UTC().Format("2006-01-02T15:04:05.000Z")
							mBody := makeDynHTTPMock(fmt.Sprintf("imm-body-%d", n), http.MethodPost, "127.0.0.1:8097",
								"/find", "application/json", fmt.Sprintf(`{"id":%d,"at":"%s"}`, 1811000+n, at), fmt.Sprintf("own-%d", 1811000+n), rt)
							mQuery := makeDynHTTPMock(fmt.Sprintf("imm-query-%d", n), http.MethodGet, "127.0.0.1:8097",
								fmt.Sprintf("/items?id=%d&at=%s", 1813000+n, at), "", "", fmt.Sprintf("own-%d", 1813000+n), rt)
							mQuery.Spec.HTTPReq.URLParams = map[string]string{
								"id": fmt.Sprintf("%d", 1813000+n),
								"at": at,
							}
							mPath := makeDynHTTPMock(fmt.Sprintf("imm-path-%d", n), http.MethodGet, "127.0.0.1:8097",
								fmt.Sprintf("/reports/%s/%d", at, 1815000+n), "", "", fmt.Sprintf("own-%d", 1815000+n), rt)
							for _, m := range []*models.Mock{mBody, mQuery, mPath} {
								m.TestModeInfo.IsFiltered = false
								m.TestModeInfo.Lifetime = models.LifetimePerTest
								m.TestModeInfo.LifetimeDerived = true
								m.TestModeInfo.Consume = models.ConsumeCursorSaturate
								m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
							}
							pool = append(pool, mBody, mQuery, mPath)
						}
						mT1 := makeDynHTTPMock("imm-tc1", http.MethodGet, "127.0.0.1:8097", "/own/1000001", "", "", "own-1000001", t0.Add(100*time.Millisecond))
						mT1.TestModeInfo.IsFiltered = true
						mT1.TestModeInfo.Lifetime = models.LifetimePerTest
						mT1.TestModeInfo.LifetimeDerived = true
						mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

						mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						liveBase := t0.Add(shift)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
						mm.ResetForReplaySession()
						mm.ArmSetFence()
						all := append([]*models.Mock{mT1}, pool...)
						wireRecordedAllForTest(mm, all)
						mm.SetMocksWithWindow([]*models.Mock{mT1}, pool, models.BaseTime, t0.Add(20*time.Second))
						mm.ServeExactTest("tc-imm-1", []*models.Mock{mT1})
						names := make([]string, len(pool))
						for i, m := range pool {
							names[i] = m.Name
						}
						mm.ServeExactPool(models.PoolKeyNone, names)

						h := httpint.New(zap.NewNop())
						for n := 1; n <= 4; n++ {
							at := liveBase.Add(time.Duration(n) * 600 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
							stB, bB := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/find", "application/json", fmt.Sprintf(`{"id":%d,"at":"%s"}`, 1811000+n, at), nil)
							if want := fmt.Sprintf("own-%d", 1811000+n); stB != http.StatusOK || !strings.Contains(bB, want) {
								t.Fatalf("shift=%v n=%d body want 200 %q, got (%d, %q)", shift, n, want, stB, bB)
							}
							stQ, bQ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/items?id=%d&at=%s", 1813000+n, at), "", "", nil)
							if want := fmt.Sprintf("own-%d", 1813000+n); stQ != http.StatusOK || !strings.Contains(bQ, want) {
								t.Fatalf("shift=%v n=%d query want 200 %q, got (%d, %q)", shift, n, want, stQ, bQ)
							}
							stP, bP := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/reports/%s/%d", at, 1815000+n), "", "", nil)
							if want := fmt.Sprintf("own-%d", 1815000+n); stP != http.StatusOK || !strings.Contains(bP, want) {
								t.Fatalf("shift=%v n=%d path want 200 %q, got (%d, %q)", shift, n, want, stP, bP)
							}
						}
						// Unrelated +30m jump under a <60s clock shift must still refuse 502.
						badAt := liveBase.Add(30 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
						stBad, bBad := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/find", "application/json", fmt.Sprintf(`{"id":1811001,"at":"%s"}`, badAt), nil)
						if stBad != http.StatusBadGateway {
							t.Fatalf("shift=%v unrelated +30m timestamp must refuse 502, got (%d, %q)", shift, stBad, bBad)
						}
					})
				}

				// Verify time-only miss advice does not tell the user to record again.
				mTime := makeDynHTTPMock("imm-advice-1", http.MethodPost, "127.0.0.1:8097",
					"/find", "application/json", `{"id":1811001,"at":"2026-12-26T12:00:00.000Z"}`, "own-1811001", t0)
				mTime.TestModeInfo.IsFiltered = true
				mTime.TestModeInfo.Lifetime = models.LifetimePerTest
				mTime.TestModeInfo.LifetimeDerived = true
				mTime.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
				mmAdv := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mmAdv.Close)
				mmAdv.SetExactMatching(true)
				mmAdv.SetMockReplaySession(true)
				mmAdv.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Second), true })
				mmAdv.ResetForReplaySession()
				mmAdv.ArmSetFence()
				wireRecordedAllForTest(mmAdv, []*models.Mock{mTime})
				mmAdv.SetMocksWithWindow([]*models.Mock{mTime}, nil, t0.Add(-time.Second), t0.Add(time.Second))
				mmAdv.ServeExactTest("tc-adv-1", []*models.Mock{mTime})
				hAdv := httpint.New(zap.NewNop())
				rawAdv := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/find", "application/json", `{"id":1811001,"at":"2026-12-26T12:00:05.000Z"}`, nil)
				appConn, agentConn := net.Pipe()
				advCtx, advCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer advCancel()
				advDone := make(chan error, 1)
				go func() {
					advDone <- hAdv.MockOutgoing(advCtx, agentConn, &models.ConditionalDstCfg{}, mmAdv, models.OutgoingOptions{})
					_ = agentConn.Close()
				}()
				go func() {
					_, _ = appConn.Write(rawAdv)
				}()
				respAdv, respErr := http.ReadResponse(bufio.NewReader(appConn), nil)
				if respErr != nil {
					_ = appConn.Close()
					t.Fatalf("read advice response: %v (mockOutgoing: %v)", respErr, <-advDone)
				}
				_, _ = io.ReadAll(respAdv.Body)
				_ = respAdv.Body.Close()
				_ = appConn.Close()
				errAdv := <-advDone
				if errAdv == nil {
					t.Fatalf("expected MockReplay time-only miss error")
				}
				var repHolder interface {
					MismatchReport() *models.MockMismatchReport
				}
				if !errors.As(errAdv, &repHolder) || repHolder.MismatchReport() == nil {
					t.Fatalf("expected MismatchReport on error, got %v", errAdv)
				}
				rep := repHolder.MismatchReport()
				if !strings.Contains(rep.NextSteps, "only its time moved") {
					t.Fatalf("time-only miss NextSteps must mention only its time moved, got %q", rep.NextSteps)
				}
				lowSteps := strings.ToLower(rep.NextSteps)
				if strings.Contains(lowSteps, "record again") || strings.Contains(lowSteps, "record the test set again") {
					t.Fatalf("time-only miss NextSteps must not advise re-recording, got %q", rep.NextSteps)
				}
			})

			// 18. Mutating writes between tests carrying a fresh app-made UUID
			// (id, id + unchanged field, time, id + time) must answer 10/10 on
			// unused recordings in both modes, refuse when an unchanged field
			// drifts, and refuse once all data-bearing recordings are used.
			t.Run("outside_gap_app_made_uuid_write_all_four_shapes_and_exhaust_refuse", func(t *testing.T) {
				const nRecs = 10
				var pool []*models.Mock
				for i := 1; i <= nRecs; i++ {
					rt := t0.Add(time.Duration(i) * 500 * time.Millisecond)
					at := rt.UTC().Format("2006-01-02T15:04:05.000Z")
					recUUID := func(tag int) string {
						return deterministicTestUUIDv4(fmt.Sprintf("r255-rec-%d", tag), i)
					}
					mID := makeDynHTTPMock(fmt.Sprintf("w-id-%d", i), http.MethodPost, "127.0.0.1:8097",
						"/events/id", "application/json", fmt.Sprintf(`{"id":"%s"}`, recUUID(1)), fmt.Sprintf(`{"saved":"id-%d"}`, i), rt)
					mIDUnch := makeDynHTTPMock(fmt.Sprintf("w-idu-%d", i), http.MethodPost, "127.0.0.1:8097",
						"/events/id-unchanged", "application/json", fmt.Sprintf(`{"id":"%s","kind":"steady"}`, recUUID(2)), fmt.Sprintf(`{"saved":"idu-%d"}`, i), rt)
					mTime := makeDynHTTPMock(fmt.Sprintf("w-time-%d", i), http.MethodPost, "127.0.0.1:8097",
						"/events/time", "application/json", fmt.Sprintf(`{"at":"%s"}`, at), fmt.Sprintf(`{"saved":"time-%d"}`, i), rt)
					mIDTime := makeDynHTTPMock(fmt.Sprintf("w-idt-%d", i), http.MethodPost, "127.0.0.1:8097",
						"/events/id-time", "application/json", fmt.Sprintf(`{"id":"%s","at":"%s"}`, recUUID(4), at), fmt.Sprintf(`{"saved":"idt-%d"}`, i), rt)
					for _, m := range []*models.Mock{mID, mIDUnch, mTime, mIDTime} {
						m.TestModeInfo.IsFiltered = false
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
					}
					pool = append(pool, mID, mIDUnch, mTime, mIDTime)
				}
				mT1 := makeDynHTTPMock("w-tc1", http.MethodGet, "127.0.0.1:8097", "/health", "", "", `{"ok":true}`, t0.Add(100*time.Millisecond))
				mT1.TestModeInfo.IsFiltered = true
				mT1.TestModeInfo.Lifetime = models.LifetimePerTest
				mT1.TestModeInfo.LifetimeDerived = true
				mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				liveBase := t0.Add(25 * time.Second)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedStartupCutoff(t0.Add(-time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-w-1", Start: t0, End: t0.Add(200 * time.Millisecond)},
				})
				all := append([]*models.Mock{mT1}, pool...)
				wireRecordedAllForTest(mm, all)
				mm.SetMocksWithWindow([]*models.Mock{mT1}, pool, models.BaseTime, t0.Add(30*time.Second))
				mm.ServeExactTest("tc-w-1", []*models.Mock{mT1})
				names := make([]string, len(pool))
				for i, m := range pool {
					names[i] = m.Name
				}
				mm.ServeExactPool(models.PoolKeyNone, names)

				h := httpint.New(zap.NewNop())
				liveUUID := func(tag, i int) string {
					return deterministicTestUUIDv4(fmt.Sprintf("r255-live-%d", tag), i)
				}
				for i := 1; i <= nRecs; i++ {
					at := liveBase.Add(time.Duration(i) * 500 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events/id", "application/json", fmt.Sprintf(`{"id":"%s"}`, liveUUID(1, i)), nil); st != http.StatusOK || !strings.Contains(b, "id-") {
						t.Fatalf("i=%d id-only write want 200, got (%d, %q)", i, st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events/id-unchanged", "application/json", fmt.Sprintf(`{"id":"%s","kind":"steady"}`, liveUUID(2, i)), nil); st != http.StatusOK || !strings.Contains(b, "idu-") {
						t.Fatalf("i=%d id+unchanged write want 200, got (%d, %q)", i, st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events/time", "application/json", fmt.Sprintf(`{"at":"%s"}`, at), nil); st != http.StatusOK || !strings.Contains(b, "time-") {
						t.Fatalf("i=%d time-only write want 200, got (%d, %q)", i, st, b)
					}
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events/id-time", "application/json", fmt.Sprintf(`{"id":"%s","at":"%s"}`, liveUUID(4, i), at), nil); st != http.StatusOK || !strings.Contains(b, "idt-") {
						t.Fatalf("i=%d id+time write want 200, got (%d, %q)", i, st, b)
					}
				}
				// 11th call after all 10 data-bearing recordings are used must refuse 502.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events/id", "application/json", fmt.Sprintf(`{"id":"%s"}`, liveUUID(1, 99)), nil); st != http.StatusBadGateway {
					t.Fatalf("11th fresh UUID write after all 10 data-bearing recordings used must refuse 502, got (%d, %q)", st, b)
				}
				// Drifted non-UUID business field ("other" vs "steady") must refuse 502.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events/id-unchanged", "application/json", fmt.Sprintf(`{"id":"%s","kind":"other"}`, liveUUID(2, 99)), nil); st != http.StatusBadGateway {
					t.Fatalf("drifted unchanged field must refuse 502, got (%d, %q)", st, b)
				}
			})

			// 19. Time-only bare path GET /reports/<time> across 30 pauses under
			// <60s clock shift must serve each pause's own unserved recording
			// in recorded order (30/30) in both modes.
			t.Run("outside_gap_time_only_bare_path_30_pauses_unused_order", func(t *testing.T) {
				const nPauses = 30
				var pool []*models.Mock
				for n := 1; n <= nPauses; n++ {
					rt := t0.Add(time.Duration(n) * 400 * time.Millisecond)
					at := rt.UTC().Format("2006-01-02T15:04:05.000Z")
					m := makeDynHTTPMock(fmt.Sprintf("bare-ts-%02d", n), http.MethodGet, "127.0.0.1:8097",
						fmt.Sprintf("/reports/%s", at), "", "", fmt.Sprintf("pause-%02d", n), rt)
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
					m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
					pool = append(pool, m)
				}
				mT1 := makeDynHTTPMock("bare-tc1", http.MethodGet, "127.0.0.1:8097", "/own/1", "", "", "own-1", t0.Add(50*time.Millisecond))
				mT1.TestModeInfo.IsFiltered = true
				mT1.TestModeInfo.Lifetime = models.LifetimePerTest
				mT1.TestModeInfo.LifetimeDerived = true
				mT1.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				liveBase := t0.Add(15 * time.Second)
				var curNowUnixNano atomic.Int64
				curNowUnixNano.Store(liveBase.UnixNano())
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return time.Unix(0, curNowUnixNano.Load()).UTC(), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				all := append([]*models.Mock{mT1}, pool...)
				wireRecordedAllForTest(mm, all)
				mm.SetMocksWithWindow([]*models.Mock{mT1}, pool, models.BaseTime, t0.Add(30*time.Second))
				mm.ServeExactTest("tc-bare-1", []*models.Mock{mT1})
				names := make([]string, len(pool))
				for i, m := range pool {
					names[i] = m.Name
				}
				mm.ServeExactPool(models.PoolKeyNone, names)

				h := httpint.New(zap.NewNop())
				for n := 1; n <= nPauses; n++ {
					pauseNow := liveBase.Add(time.Duration(n) * 400 * time.Millisecond)
					curNowUnixNano.Store(pauseNow.UnixNano())
					at := pauseNow.UTC().Format("2006-01-02T15:04:05.000Z")
					st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/reports/%s", at), "", "", nil)
					want := fmt.Sprintf("pause-%02d", n)
					if st != http.StatusOK || !strings.Contains(b, want) {
						t.Fatalf("pause %d/%d GET /reports/<time> want 200 %q, got (%d, %q)", n, nPauses, want, st, b)
					}
				}
			})

			// 20. App-made UUIDs in URL path and query: at app start (2 UUID
			// paths, 1 already-used UUID path retry, 1 UUID in query) AND in
			// post-test gaps for mutating writes (PUT /audit/_doc/<uuid> with
			// flat non-UUID body, POST /events?id=<uuid>), tested with URL
			// redaction hook both OFF and ON.
			t.Run("app_made_uuid_in_url_path_and_query_startup_and_gap_write", func(t *testing.T) {
				for _, redact := range []bool{false, true} {
					name := "url_redact_off"
					if redact {
						name = "url_redact_on"
					}
					t.Run(name, func(t *testing.T) {
						if redact {
							httpint.SetURLRedaction(func(_ httpint.URLRedactionSite, _ string) (string, bool) {
								return "", false
							})
							t.Cleanup(func() { httpint.SetURLRedaction(nil) })
						} else {
							httpint.SetURLRedaction(nil)
						}

						// A. App start: two GET /products/_doc/<uuid> recordings,
						//    one already-used retry (3rd call), and one GET /products?id=<uuid>.
						uRec1 := deterministicTestUUIDv4("es-rec", 601)
						uRec2 := deterministicTestUUIDv4("es-rec", 602)
						uRecQ := deterministicTestUUIDv4("es-rec", 603)
						mDoc1 := makeDynHTTPMock("start-es-doc-1", http.MethodGet, "es.local", "/products/_doc/"+uRec1, "", "", `{"doc":"one"}`, t0.Add(-5*time.Second))
						mDoc2 := makeDynHTTPMock("start-es-doc-2", http.MethodGet, "es.local", "/products/_doc/"+uRec2, "", "", `{"doc":"two"}`, t0.Add(-4*time.Second))
						mQDoc := makeDynHTTPMock("start-es-qdoc", http.MethodGet, "es.local", "/products?id="+uRecQ, "", "", `{"qdoc":"ok"}`, t0.Add(-3*time.Second))
						mQDoc.Spec.HTTPReq.URLParams = map[string]string{"id": uRecQ}
						for _, m := range []*models.Mock{mDoc1, mDoc2, mQDoc} {
							m.TestModeInfo.IsFiltered = false
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						}
						mmStart := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
						t.Cleanup(mmStart.Close)
						mmStart.SetExactMatching(true)
						mmStart.SeedStartupCutoff(t0)
						mmStart.ResetForReplaySession()
						mmStart.ArmSetFence()
						startPool := []*models.Mock{mDoc1, mDoc2, mQDoc}
						wireRecordedAllForTest(mmStart, startPool)
						mmStart.SetMocksWithWindow(nil, startPool, models.BaseTime, t0.Add(10*time.Second))
						mmStart.ServeExactPool(models.PoolKeyNone, []string{mDoc1.Name, mDoc2.Name, mQDoc.Name})

						h := httpint.New(zap.NewNop())
						for i := 0; i < 3; i++ {
							liveU := deterministicTestUUIDv4("es-live", 700+i)
							st, b := sendRawHTTPWithHeaders(t, h, mmStart, http.MethodGet, "es.local", "/products/_doc/"+liveU, "", "", nil)
							if st != http.StatusOK || !strings.Contains(b, `"doc"`) {
								t.Fatalf("startup GET /products/_doc/<uuid> call %d want 200, got (%d, %q)", i+1, st, b)
							}
						}
						stQ, bQ := sendRawHTTPWithHeaders(t, h, mmStart, http.MethodGet, "es.local", "/products?id="+deterministicTestUUIDv4("es-live", 710), "", "", nil)
						if stQ != http.StatusOK || !strings.Contains(bQ, `"qdoc":"ok"`) {
							t.Fatalf("startup GET /products?id=<uuid> want 200, got (%d, %q)", stQ, bQ)
						}

						// B. Between tests (gap): PUT /audit/_doc/<new uuid> with flat
						//    non-UUID body + POST /events?id=<new uuid> with flat body.
						uPutRec := deterministicTestUUIDv4("es-gap-rec", 801)
						uPostQRec := deterministicTestUUIDv4("es-gap-rec", 802)
						mPut := makeDynHTTPMock("gap-put-uuid", http.MethodPut, "es.local", "/audit/_doc/"+uPutRec, "application/json", `{"status":"ok"}`, `{"result":"created"}`, t0.Add(2*time.Second))
						mPostQ := makeDynHTTPMock("gap-post-quuid", http.MethodPost, "es.local", "/events?id="+uPostQRec, "application/json", `{"status":"busy"}`, `{"saved":"evt"}`, t0.Add(3*time.Second))
						mPostQ.Spec.HTTPReq.URLParams = map[string]string{"id": uPostQRec}
						mOwn := makeDynHTTPMock("gap-own-1", http.MethodGet, "es.local", "/own/1", "", "", `{"own":1}`, t0.Add(500*time.Millisecond))
						mOwn.TestModeInfo.IsFiltered = true
						mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
						mOwn.TestModeInfo.LifetimeDerived = true
						for _, m := range []*models.Mock{mPut, mPostQ} {
							m.TestModeInfo.IsFiltered = false
							m.TestModeInfo.Lifetime = models.LifetimePerTest
							m.TestModeInfo.LifetimeDerived = true
							m.TestModeInfo.Consume = models.ConsumeCursorSaturate
						}
						mmGap := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
						t.Cleanup(mmGap.Close)
						mmGap.SetExactMatching(true)
						mmGap.ResetForReplaySession()
						mmGap.ArmSetFence()
						gapAll := []*models.Mock{mOwn, mPut, mPostQ}
						wireRecordedAllForTest(mmGap, gapAll)
						mmGap.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mPut, mPostQ}, models.BaseTime, t0.Add(10*time.Second))
						mmGap.ServeExactTest("tc-url-uuid-1", []*models.Mock{mOwn})
						mmGap.ServeExactPool(models.PoolKeyNone, []string{mPut.Name, mPostQ.Name})

						stPut, bPut := sendRawHTTPWithHeaders(t, h, mmGap, http.MethodPut, "es.local", "/audit/_doc/"+deterministicTestUUIDv4("es-gap-live", 851), "application/json", `{"status":"ok"}`, nil)
						if stPut != http.StatusOK || !strings.Contains(bPut, `"result":"created"`) {
							t.Fatalf("gap PUT /audit/_doc/<uuid> want 200, got (%d, %q)", stPut, bPut)
						}
						stPQ, bPQ := sendRawHTTPWithHeaders(t, h, mmGap, http.MethodPost, "es.local", "/events?id="+deterministicTestUUIDv4("es-gap-live", 852), "application/json", `{"status":"busy"}`, nil)
						if stPQ != http.StatusOK || !strings.Contains(bPQ, `"saved":"evt"`) {
							t.Fatalf("gap POST /events?id=<uuid> want 200, got (%d, %q)", stPQ, bPQ)
						}
					})
				}
			})
		})
	}
}
