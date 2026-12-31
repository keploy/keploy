package proxy

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeOutsidePauseHTTPMock(name, path, reqBody, respBody string, at time.Time) *models.Mock {
	mk := makeRealStoreHTTPMock(
		name,
		http.MethodPost,
		"api.pause.local",
		path,
		map[string]string{"Content-Type": "application/json"},
		reqBody,
		respBody,
		at,
	)
	mk.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	mk.TestModeInfo.IsFiltered = false
	mk.TestModeInfo.Lifetime = models.LifetimeSession
	mk.TestModeInfo.Consume = models.ConsumeCursorSaturate
	return mk
}

func makeOutsidePauseTestMock(name, path, respBody string, at time.Time) *models.Mock {
	return makeRealStoreHTTPMock(
		name,
		http.MethodGet,
		"api.pause.local",
		path,
		nil,
		"",
		respBody,
		at,
	)
}

func uuidFor(group, idx int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("http-outside-pause-uuid-%d-%d", group, idx)))
	sum[6] = (sum[6] & 0x0f) | 0x40 // UUID version 4
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func setupOutsidePauseStore(t *testing.T, windows []models.TestWindow, perTest, pool []*models.Mock) (*MockManager, []string) {
	t.Helper()
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	all := make([]*models.Mock, 0, len(perTest)+len(pool))
	all = append(all, perTest...)
	all = append(all, pool...)
	wireRecordedAllForTest(mm, all)
	mm.SetMocksWithWindow(perTest, pool, models.BaseTime, windows[len(windows)-1].End.Add(time.Hour))
	mm.SeedRecordedWindows(windows)
	names := make([]string, 0, len(pool))
	for _, m := range pool {
		names = append(names, m.Name)
	}
	return mm, names
}

func TestHTTPOutsidePause_EightPerPauseWithStartup(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		name := "default"
		if proven == "1" {
			name = "proven"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
			windows := []models.TestWindow{
				{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(30 * time.Second)},
				{TestCase: "test-2", Start: base.Add(50 * time.Second), End: base.Add(60 * time.Second)},
				{TestCase: "test-3", Start: base.Add(80 * time.Second), End: base.Add(90 * time.Second)},
			}
			var perTest, pool []*models.Mock
			for i, w := range windows {
				perTest = append(perTest, makeOutsidePauseTestMock(fmt.Sprintf("t%d-own", i+1), fmt.Sprintf("/test/%d", i+1), fmt.Sprintf(`{"t":%d}`, i+1), w.Start.Add(time.Second)))
			}
			// Pause 0 (start-up): 8 writes
			for i := 1; i <= 8; i++ {
				pool = append(pool, makeOutsidePauseHTTPMock(
					fmt.Sprintf("boot-%d", i),
					"/write",
					fmt.Sprintf(`{"id":%q,"name":"fixed"}`, uuidFor(0, i)),
					fmt.Sprintf(`{"seq":"boot-%d"}`, i),
					base.Add(time.Duration(i)*time.Second),
				))
			}
			// Pauses 1, 2, 3: 8 writes each
			pauseStarts := []time.Duration{32 * time.Second, 62 * time.Second, 92 * time.Second}
			for pIdx, off := range pauseStarts {
				p := pIdx + 1
				for i := 1; i <= 8; i++ {
					pool = append(pool, makeOutsidePauseHTTPMock(
						fmt.Sprintf("p%d-%d", p, i),
						"/write",
						fmt.Sprintf(`{"id":%q,"name":"fixed"}`, uuidFor(p, i)),
						fmt.Sprintf(`{"seq":"p%d-%d"}`, p, i),
						base.Add(off+time.Duration(i)*time.Second),
					))
				}
			}

			mm, poolNames := setupOutsidePauseStore(t, windows, perTest, pool)
			parser := httpint.New(zap.NewNop())

			// Pause 0 (start-up): 8 calls with new UUIDs.
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			seen := map[string]bool{}
			for i := 1; i <= 8; i++ {
				liveBody := fmt.Sprintf(`{"id":%q,"name":"fixed"}`, uuidFor(100, i))
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/write",
					map[string]string{"Content-Type": "application/json"}, liveBody)
				want := fmt.Sprintf(`{"seq":"boot-%d"}`, i)
				if st != http.StatusOK || body != want {
					t.Fatalf("pause 0 call %d: got (%d, %q), want (200, %q)", i, st, body, want)
				}
				if seen[body] {
					t.Fatalf("pause 0 call %d: duplicate answer %q", i, body)
				}
				seen[body] = true
			}

			// Run test-1 -> Pause 1, test-2 -> Pause 2, test-3 -> Pause 3.
			for p := 1; p <= 3; p++ {
				mm.ServeExactTest(fmt.Sprintf("test-%d", p), []*models.Mock{perTest[p-1]})
				mm.ServeExactPoolWithTrailing(fmt.Sprintf("p%d", p), poolNames, nil, nil)
				for i := 1; i <= 8; i++ {
					liveBody := fmt.Sprintf(`{"id":%q,"name":"fixed"}`, uuidFor(100+p, i))
					st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/write",
						map[string]string{"Content-Type": "application/json"}, liveBody)
					want := fmt.Sprintf(`{"seq":"p%d-%d"}`, p, i)
					if st != http.StatusOK || body != want {
						t.Fatalf("pause %d call %d: got (%d, %q), want (200, %q)", p, i, st, body, want)
					}
					if seen[body] {
						t.Fatalf("pause %d call %d: duplicate answer %q", p, i, body)
					}
					seen[body] = true
				}
			}
		})
	}
}

func TestHTTPOutsidePause_EarlierPauseUnusedRefusesTicksOffAndAllowsEqual(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		name := "default"
		if proven == "1" {
			name = "proven"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
			windows := []models.TestWindow{
				{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
				{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
			}
			t1 := makeOutsidePauseTestMock("t1-own", "/t/1", `{"t":1}`, base.Add(11*time.Second))
			t2 := makeOutsidePauseTestMock("t2-own", "/t/2", `{"t":2}`, base.Add(31*time.Second))

			p1Rec1 := fmt.Sprintf(`{"id":%q}`, uuidFor(1, 1))
			p1Rec2 := fmt.Sprintf(`{"id":%q}`, uuidFor(1, 2))
			p1Rec3 := fmt.Sprintf(`{"id":%q}`, uuidFor(1, 3))
			pool := []*models.Mock{
				makeOutsidePauseHTTPMock("p1-1", "/events", p1Rec1, `{"seq":"p1-1"}`, base.Add(18*time.Second)),
				makeOutsidePauseHTTPMock("p1-2", "/events", p1Rec2, `{"seq":"p1-2"}`, base.Add(20*time.Second)),
				makeOutsidePauseHTTPMock("p1-3", "/events", p1Rec3, `{"seq":"p1-3"}`, base.Add(22*time.Second)),
				makeOutsidePauseHTTPMock("p2-1", "/events", fmt.Sprintf(`{"id":%q}`, uuidFor(2, 1)), `{"seq":"p2-1"}`, base.Add(40*time.Second)),
				makeOutsidePauseHTTPMock("p2-2", "/events", fmt.Sprintf(`{"id":%q}`, uuidFor(2, 2)), `{"seq":"p2-2"}`, base.Add(42*time.Second)),
			}

			mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
			parser := httpint.New(zap.NewNop())

			// Pause 1: ask only 1 of 3.
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			mm.ServeExactTest("test-1", []*models.Mock{t1})
			mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(201, 1)))
			if st != http.StatusOK || body != `{"seq":"p1-1"}` {
				t.Fatalf("pause 1 call 1: got (%d, %q), want (200, p1-1)", st, body)
			}

			// Move to Pause 2 with p1-2 and p1-3 still unused.
			mm.ServeExactTest("test-2", []*models.Mock{t2})
			mm.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)

			// Call 1 in Pause 2 (changed): refused and ticks off p1-2.
			st, body = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(202, 1)))
			if st == http.StatusOK {
				t.Fatalf("pause 2 call 1 (p1-2 unused): unexpectedly answered %q, want refusal", body)
			}
			if !integrations.IsTickedOffForChangedOutsideCalls(mm, nil, "p1-2") {
				t.Fatalf("expected p1-2 to be ticked off for changed calls")
			}

			// An EQUAL call for the ticked-off p1-2 recording MUST still succeed.
			stEq, bodyEq := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
				map[string]string{"Content-Type": "application/json"}, p1Rec2)
			if stEq != http.StatusOK || bodyEq != `{"seq":"p1-2"}` {
				t.Fatalf("equal call for ticked-off p1-2: got (%d, %q), want (200, p1-2)", stEq, bodyEq)
			}

			// Call 2 in Pause 2 (changed): p1-3 still unused -> refused and ticks off p1-3.
			st, body = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(202, 2)))
			if st == http.StatusOK {
				t.Fatalf("pause 2 call 2 (p1-3 unused): unexpectedly answered %q, want refusal", body)
			}
			if !integrations.IsTickedOffForChangedOutsideCalls(mm, nil, "p1-3") {
				t.Fatalf("expected p1-3 to be ticked off for changed calls")
			}

			// Call 3 in Pause 2 (changed): earlier pause drained -> serves p2-1!
			st, body = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/events",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(202, 3)))
			if st != http.StatusOK || body != `{"seq":"p2-1"}` {
				t.Fatalf("pause 2 call 3 after earlier drained: got (%d, %q), want (200, p2-1)", st, body)
			}
		})
	}
}

func TestHTTPOutsidePause_ExtraCallsSingleRecordingAndMarkedNeverReused(t *testing.T) {
	t.Run("extra_calls_refused_never_reused_or_stolen_from_future", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("p1-1", "/orders", fmt.Sprintf(`{"id":%q}`, uuidFor(1, 1)), `{"order":1}`, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("p1-2", "/orders", fmt.Sprintf(`{"id":%q}`, uuidFor(1, 2)), `{"order":2}`, base.Add(20*time.Second)),
			makeOutsidePauseHTTPMock("p2-1", "/orders", fmt.Sprintf(`{"id":%q}`, uuidFor(2, 1)), `{"order":3}`, base.Add(40*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		for i, want := range []string{`{"order":1}`, `{"order":2}`} {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(301, i+1)))
			if st != http.StatusOK || body != want {
				t.Fatalf("call %d: got (%d, %q), want (200, %q)", i+1, st, body, want)
			}
		}
		// Calls 3 & 4 exceed Pause 1's 2 recordings: MUST refuse (never reuse p1-1/p1-2, never steal p2-1).
		for extra := 3; extra <= 4; extra++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(301, extra)))
			if st == http.StatusOK {
				t.Fatalf("extra call %d: unexpectedly answered %q, want refusal", extra, body)
			}
		}
	})

	t.Run("single_recording_with_data_asked_three_times", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("solo-1", "/solo", fmt.Sprintf(`{"id":%q}`, uuidFor(1, 1)), `{"created_id":"ord-100"}`, base.Add(18*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		st1, body1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/solo",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(401, 1)))
		if st1 != http.StatusOK || body1 != `{"created_id":"ord-100"}` {
			t.Fatalf("call 1: got (%d, %q), want (200, ord-100)", st1, body1)
		}
		for extra := 2; extra <= 3; extra++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/solo",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(401, extra)))
			if st == http.StatusOK {
				t.Fatalf("single-recording extra call %d: unexpectedly reused %q, want refusal", extra, body)
			}
		}
	})

	t.Run("marked_field_with_data_never_reused_on_extra_calls", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		m1 := makeOutsidePauseHTTPMock("mk-1", "/marked", `{"tag":"rec-a","fixed":"x"}`, `{"created_id":"m-1"}`, base.Add(18*time.Second))
		m2 := makeOutsidePauseHTTPMock("mk-2", "/marked", `{"tag":"rec-b","fixed":"x"}`, `{"created_id":"m-2"}`, base.Add(20*time.Second))
		m1.Spec.ReqBodyNoise = map[string][]string{"body.tag": {""}}
		m2.Spec.ReqBodyNoise = map[string][]string{"body.tag": {""}}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{m1, m2})
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		opts := models.OutgoingOptions{
			Mocking: true,
			NoiseConfig: map[string]map[string][]string{
				"body": {"body.tag": {".*"}},
			},
		}
		st1, b1 := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "api.pause.local", "/marked",
			map[string]string{"Content-Type": "application/json"}, `{"tag":"live-1","fixed":"x"}`)
		st2, b2 := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "api.pause.local", "/marked",
			map[string]string{"Content-Type": "application/json"}, `{"tag":"live-2","fixed":"x"}`)
		if st1 != http.StatusOK || b1 != `{"created_id":"m-1"}` || st2 != http.StatusOK || b2 != `{"created_id":"m-2"}` {
			t.Fatalf("first two marked calls got (%d,%q) (%d,%q), want m-1 then m-2", st1, b1, st2, b2)
		}
		st3, b3 := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "api.pause.local", "/marked",
			map[string]string{"Content-Type": "application/json"}, `{"tag":"live-3","fixed":"x"}`)
		if st3 == http.StatusOK {
			t.Fatalf("marked extra call 3 unexpectedly reused %q, want refusal", b3)
		}
	})

	t.Run("list_order_with_data_present_pause_only_and_never_reused", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("list-p1-1", "/batch", `{"items":["a","b"],"fixed":"x"}`, `{"batch":"p1-1"}`, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("list-p1-2", "/batch", `{"items":["a","b"],"fixed":"x"}`, `{"batch":"p1-2"}`, base.Add(20*time.Second)),
			makeOutsidePauseHTTPMock("list-p2-1", "/batch", `{"items":["a","b"],"fixed":"x"}`, `{"batch":"p2-1"}`, base.Add(40*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		// Ask only 1 of 2 in Pause 1 with reordered list.
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/batch",
			map[string]string{"Content-Type": "application/json"}, `{"items":["b","a"],"fixed":"x"}`)
		if st1 != http.StatusOK || b1 != `{"batch":"p1-1"}` {
			t.Fatalf("list-order pause 1 call 1 got (%d,%q), want p1-1", st1, b1)
		}
		// Move to Pause 2 (list-p1-2 unused in Pause 1): must get Pause 2's own list-p2-1, never Pause 1's list-p1-2!
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		mm.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
		st2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/batch",
			map[string]string{"Content-Type": "application/json"}, `{"items":["b","a"],"fixed":"x"}`)
		if st2 != http.StatusOK || b2 != `{"batch":"p2-1"}` {
			t.Fatalf("list-order pause 2 call 1 got (%d,%q), want p2-1 (never p1-2)", st2, b2)
		}
		// Extra call in Pause 2: must refuse (never reuse p2-1, never steal p1-2).
		st3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/batch",
			map[string]string{"Content-Type": "application/json"}, `{"items":["b","a"],"fixed":"x"}`)
		if st3 == http.StatusOK {
			t.Fatalf("list-order pause 2 extra call unexpectedly answered %q, want refusal", b3)
		}
	})
}

func TestHTTPOutsidePause_TimeOnlyWriteDataVsHeartbeat(t *testing.T) {
	recBase := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recBase.Add(30 * time.Second), End: recBase.Add(35 * time.Second)},
	}

	t.Run("time_only_with_data_obeys_pause_and_no_reuse", func(t *testing.T) {
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, recBase.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, recBase.Add(31*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("ts-p1-1", "/tick",
				fmt.Sprintf(`{"ts":%q}`, recBase.Add(18*time.Second).Format(time.RFC3339)),
				fmt.Sprintf(`{"seq":1,"at":%q}`, recBase.Add(18*time.Second).Format(time.RFC3339)),
				recBase.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("ts-p2-1", "/tick",
				fmt.Sprintf(`{"ts":%q}`, recBase.Add(40*time.Second).Format(time.RFC3339)),
				fmt.Sprintf(`{"seq":2,"at":%q}`, recBase.Add(40*time.Second).Format(time.RFC3339)),
				recBase.Add(40*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(18 * time.Second), true })
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		liveBody1 := fmt.Sprintf(`{"ts":%q}`, liveNow.Add(18*time.Second).Format(time.RFC3339))
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/tick",
			map[string]string{"Content-Type": "application/json"}, liveBody1)
		if st1 != http.StatusOK || !strings.Contains(b1, `"seq":1`) {
			t.Fatalf("pause 1 time-only data write call 1 got (%d, %q), want seq:1", st1, b1)
		}
		// N+1 in Pause 1 MUST refuse (never reuse ts-p1-1, never steal ts-p2-1).
		liveBody2 := fmt.Sprintf(`{"ts":%q}`, liveNow.Add(19*time.Second).Format(time.RFC3339))
		st2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/tick",
			map[string]string{"Content-Type": "application/json"}, liveBody2)
		if st2 == http.StatusOK {
			t.Fatalf("pause 1 time-only data write extra call unexpectedly answered %q, want refusal", b2)
		}
	})

	t.Run("time_only_heartbeat_without_data_answered_n_plus_1", func(t *testing.T) {
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, recBase.Add(11*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMockWithHeaders("hb-1", "/report",
				fmt.Sprintf(`{"ts":%q}`, recBase.Add(18*time.Second).Format(time.RFC3339)),
				fmt.Sprintf(`{"ok":true,"at":%q}`, recBase.Add(18*time.Second).Format(time.RFC3339)),
				map[string]string{"X-Request-Id": "hb-req-001", "Server-Timing": "app;dur=1.1"},
				recBase.Add(18*time.Second)),
			makeOutsidePauseHTTPMockWithHeaders("hb-2", "/report",
				fmt.Sprintf(`{"ts":%q}`, recBase.Add(20*time.Second).Format(time.RFC3339)),
				fmt.Sprintf(`{"ok":true,"at":%q}`, recBase.Add(20*time.Second).Format(time.RFC3339)),
				map[string]string{"X-Request-Id": "hb-req-002", "Server-Timing": "app;dur=2.2"},
				recBase.Add(20*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows[:1], []*models.Mock{t1}, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(18 * time.Second), true })
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		for i := 1; i <= 4; i++ {
			liveBody := fmt.Sprintf(`{"ts":%q}`, liveNow.Add(time.Duration(17+i)*time.Second).Format(time.RFC3339))
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/report",
				map[string]string{"Content-Type": "application/json"}, liveBody)
			if st != http.StatusOK || !strings.Contains(body, `"ok":true`) {
				t.Fatalf("heartbeat call %d got (%d, %q), want 200 ok:true", i, st, body)
			}
		}
	})
}

func TestHTTPOutsidePause_StartupOnlyShapeRefusedInPause1(t *testing.T) {
	for _, usedAtStart := range []bool{true, false} {
		label := "unused_at_start"
		if usedAtStart {
			label = "used_at_start"
		}
		t.Run(label, func(t *testing.T) {
			base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
			windows := []models.TestWindow{
				{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			}
			t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
			pool := []*models.Mock{
				makeOutsidePauseHTTPMock("boot-only-1", "/bootonly", fmt.Sprintf(`{"id":%q}`, uuidFor(0, 1)), `{"boot":1}`, base.Add(2*time.Second)),
				makeOutsidePauseHTTPMock("boot-only-2", "/bootonly", fmt.Sprintf(`{"id":%q}`, uuidFor(0, 2)), `{"boot":2}`, base.Add(4*time.Second)),
			}
			mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
			parser := httpint.New(zap.NewNop())

			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			if usedAtStart {
				for i := 1; i <= 2; i++ {
					st, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/bootonly",
						map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(500, i)))
					if st != http.StatusOK {
						t.Fatalf("start-up call %d failed: status=%d", i, st)
					}
				}
			}
			mm.ServeExactTest("test-1", []*models.Mock{t1})
			mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

			// Pause 1+: shape recorded ONLY at start-up MUST be refused every time.
			for i := 1; i <= 3; i++ {
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/bootonly",
					map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(501, i)))
				if st == http.StatusOK {
					t.Fatalf("pause 1 call %d on startup-only shape unexpectedly answered %q, want refusal", i, body)
				}
			}
		})
	}
}

func TestHTTPOutsidePause_LateBackgroundInNextTestAndPlainNumberRefused(t *testing.T) {
	t.Run("late_pause1_write_during_test2_gets_pause1_never_pause2", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("p1-1", "/bg", fmt.Sprintf(`{"ts":%q}`, base.Add(18*time.Second).Format(time.RFC3339Nano)), `{"seq":"p1-1"}`, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("p1-2", "/bg", fmt.Sprintf(`{"ts":%q}`, base.Add(20*time.Second).Format(time.RFC3339Nano)), `{"seq":"p1-2"}`, base.Add(20*time.Second)),
			makeOutsidePauseHTTPMock("p2-1", "/bg", fmt.Sprintf(`{"ts":%q}`, base.Add(40*time.Second).Format(time.RFC3339Nano)), `{"seq":"p2-1"}`, base.Add(40*time.Second)),
			makeOutsidePauseHTTPMock("p1-uuid-1", "/bg-uuid", fmt.Sprintf(`{"id":%q}`, uuidFor(1, 1)), `{"seq":"u1"}`, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("p1-uuid-2", "/bg-uuid", fmt.Sprintf(`{"id":%q}`, uuidFor(1, 2)), `{"seq":"u2"}`, base.Add(20*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		mm.ServeExactWorker(poolNames)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		// Open test-2: CurrentPauseIndex(mm) == 1 (the pause just before test-2).
		mm.ServeExactTest("test-2", []*models.Mock{t2})

		// Late time-only writes from Pause 1 during open test-2 get p1-1, p1-2,
		// then refuse without stealing Pause 2's p2-1.
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/bg",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"ts":%q}`, now.Format(time.RFC3339Nano)))
		st2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/bg",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"ts":%q}`, now.Add(time.Second).Format(time.RFC3339Nano)))
		if st1 != http.StatusOK || b1 != `{"seq":"p1-1"}` || st2 != http.StatusOK || b2 != `{"seq":"p1-2"}` {
			t.Fatalf("late Pause 1 time-only calls during test-2 got (%d,%q) (%d,%q), want p1-1 then p1-2", st1, b1, st2, b2)
		}
		// 3rd late call MUST refuse and NEVER steal Pause 2's p2-1.
		st3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/bg",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"ts":%q}`, now.Add(2*time.Second).Format(time.RFC3339Nano)))
		if st3 == http.StatusOK {
			t.Fatalf("3rd late call during test-2 unexpectedly answered %q, want refusal", b3)
		}
		// Inside an open test, a new app-made UUID on a data-carrying write is
		// refused by DecideInOpenTestOutsideChangedCall (nothing ticked off).
		stU, bU := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/bg-uuid",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(601, 1)))
		if stU == http.StatusOK {
			t.Fatalf("open-test data-carrying UUID write must refuse, got (%d, %q)", stU, bU)
		}
	})

	t.Run("never_recorded_plain_number_refused", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("num-1", "/num", `{"id":7}`, `{"res":7}`, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("num-2", "/num", `{"id":9}`, `{"res":9}`, base.Add(20*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/num",
			map[string]string{"Content-Type": "application/json"}, `{"id":90210}`)
		if st == http.StatusOK {
			t.Fatalf("never-recorded plain number 90210 unexpectedly answered %q, want refusal", body)
		}
	})
}

func TestHTTPOutsidePause_ConcurrentUnderRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	}
	t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
	const N = 8
	pool := make([]*models.Mock, 0, N)
	for i := 1; i <= N; i++ {
		pool = append(pool, makeOutsidePauseHTTPMock(
			fmt.Sprintf("conc-%d", i),
			"/conc",
			fmt.Sprintf(`{"id":%q}`, uuidFor(7, i)),
			fmt.Sprintf(`{"seq":%d}`, i),
			base.Add(time.Duration(16+i)*time.Second),
		))
	}
	mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
	parser := httpint.New(zap.NewNop())

	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.ServeExactTest("test-1", []*models.Mock{t1})
	mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		answered = map[string]int{}
		refused  int
	)
	// Fire N+4 concurrent calls: at most N answered, every answer unique, >=4 refused.
	for i := 1; i <= N+4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/conc",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(700, idx)))
			mu.Lock()
			defer mu.Unlock()
			if st == http.StatusOK {
				answered[body]++
			} else {
				refused++
			}
		}(i)
	}
	wg.Wait()
	for body, cnt := range answered {
		if cnt != 1 {
			t.Fatalf("concurrent duplicate serve: %q served %d times", body, cnt)
		}
	}
	if len(answered) != N || refused != 4 {
		t.Fatalf("concurrent outside pause: answered=%d (want %d), refused=%d (want 4)", len(answered), N, refused)
	}
}

func makeOutsidePauseHTTPMockWithHeaders(name, path, reqBody, respBody string, respHeaders map[string]string, at time.Time) *models.Mock {
	m := makeOutsidePauseHTTPMock(name, path, reqBody, respBody, at)
	for k, v := range respHeaders {
		m.Spec.HTTPResp.Header[k] = v
	}
	return m
}

func TestHTTPOutsidePause_HeartbeatReceiptHeaderVsDifferingBody(t *testing.T) {
	t.Run("hbhead_receipt_header_only_answers_in_order_and_repeats_4th", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMockWithHeaders("hb-1", "/heartbeat",
				`{"ts":"2026-12-27T10:00:18Z","seq":"aaaa-1111"}`, `{"ok":true}`,
				map[string]string{"X-Request-Id": "req-001", "Server-Timing": "app;dur=1.2"}, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMockWithHeaders("hb-2", "/heartbeat",
				`{"ts":"2026-12-27T10:00:19Z","seq":"bbbb-2222"}`, `{"ok":true}`,
				map[string]string{"X-Request-Id": "req-002", "Server-Timing": "app;dur=2.4"}, base.Add(19*time.Second)),
			makeOutsidePauseHTTPMockWithHeaders("hb-3", "/heartbeat",
				`{"ts":"2026-12-27T10:00:20Z","seq":"cccc-3333"}`, `{"ok":true}`,
				map[string]string{"X-Request-Id": "req-003", "Server-Timing": "app;dur=3.6"}, base.Add(20*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		for i := 1; i <= 4; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/heartbeat",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"ts":"2026-12-27T10:00:%02dZ","seq":"zzzz-999%d"}`, 20+i, i))
			if st != http.StatusOK || body != `{"ok":true}` {
				t.Fatalf("hbhead call %d got (%d, %q), want (200, {\"ok\":true})", i, st, body)
			}
		}
	})

	t.Run("hbbody_differing_body_serves_in_order_and_refuses_4th", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMockWithHeaders("hbb-1", "/hbdata",
				fmt.Sprintf(`{"ts":%q}`, base.Add(18*time.Second).Format(time.RFC3339)), `{"ok":true,"tick":1}`,
				map[string]string{"X-Request-Id": "req-101"}, base.Add(18*time.Second)),
			makeOutsidePauseHTTPMockWithHeaders("hbb-2", "/hbdata",
				fmt.Sprintf(`{"ts":%q}`, base.Add(19*time.Second).Format(time.RFC3339)), `{"ok":true,"tick":2}`,
				map[string]string{"X-Request-Id": "req-102"}, base.Add(19*time.Second)),
			makeOutsidePauseHTTPMockWithHeaders("hbb-3", "/hbdata",
				fmt.Sprintf(`{"ts":%q}`, base.Add(20*time.Second).Format(time.RFC3339)), `{"ok":true,"tick":3}`,
				map[string]string{"X-Request-Id": "req-103"}, base.Add(20*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		for i := 1; i <= 3; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/hbdata",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"ts":%q}`, now.Add(time.Duration(i)*time.Second).Format(time.RFC3339)))
			want := fmt.Sprintf(`{"ok":true,"tick":%d}`, i)
			if st != http.StatusOK || body != want {
				t.Fatalf("hbbody call %d got (%d, %q), want (200, %q)", i, st, body, want)
			}
		}
		st4, b4 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/hbdata",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"ts":%q}`, now.Add(4*time.Second).Format(time.RFC3339)))
		if st4 == http.StatusOK {
			t.Fatalf("hbbody 4th call unexpectedly answered %q, want refusal", b4)
		}
	})

	t.Run("get_hbhead_and_get_hbbody_enforce_receipt_vs_data", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		makeGet := func(name, path, respBody, reqID string, at time.Time) *models.Mock {
			m := makeOutsidePauseHTTPMockWithHeaders(name, path, "", respBody, map[string]string{"X-Request-Id": reqID}, at)
			m.Spec.HTTPReq.Method = models.Method(http.MethodGet)
			delete(m.Spec.HTTPReq.Header, "Content-Type")
			return m
		}
		pool := []*models.Mock{
			makeGet("ghbh-1", "/ping?ts="+base.Add(18*time.Second).Format(time.RFC3339), `{"ok":true}`, "r-1", base.Add(18*time.Second)),
			makeGet("ghbh-2", "/ping?ts="+base.Add(19*time.Second).Format(time.RFC3339), `{"ok":true}`, "r-2", base.Add(19*time.Second)),
			makeGet("ghbb-1", "/poll?ts="+base.Add(18*time.Second).Format(time.RFC3339), `{"ok":true,"n":1}`, "r-3", base.Add(18*time.Second)),
			makeGet("ghbb-2", "/poll?ts="+base.Add(19*time.Second).Format(time.RFC3339), `{"ok":true,"n":2}`, "r-4", base.Add(19*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		// GET hbhead: 3 calls all answer 200 {"ok":true}.
		for i := 1; i <= 3; i++ {
			p := "/ping?ts=" + now.Add(time.Duration(i)*time.Second).Format(time.RFC3339)
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", p, nil, "")
			if st != http.StatusOK || body != `{"ok":true}` {
				t.Fatalf("GET hbhead call %d got (%d, %q), want (200, {\"ok\":true})", i, st, body)
			}
		}
		// GET hbbody: calls 1..2 answer {"ok":true,"n":1..2} via DecideOutsideChangedCall;
		// call 3 (GET read with app-made timestamp diff) answers as the released version does
		// with one notice (repeating the last eligible recording).
		for i := 1; i <= 2; i++ {
			p := "/poll?ts=" + now.Add(time.Duration(i)*time.Second).Format(time.RFC3339)
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local", p, nil, "")
			want := fmt.Sprintf(`{"ok":true,"n":%d}`, i)
			if st != http.StatusOK || body != want {
				t.Fatalf("GET hbbody call %d got (%d, %q), want (200, %q)", i, st, body, want)
			}
		}
		st3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
			"/poll?ts="+now.Add(3*time.Second).Format(time.RFC3339), nil, "")
		if st3 != http.StatusOK || b3 != `{"ok":true,"n":2}` {
			t.Fatalf("GET hbbody 3rd call got (%d, %q), want (200, {\"ok\":true,\"n\":2}) as released read fallback", st3, b3)
		}
	})
}

func makeTestAssertionJWT(sub, jti string, iat int64, sig string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`{"iss":"svc-app","sub":%q,"aud":"https://api.pause.local/token","jti":%q,"iat":%d,"exp":%d}`,
		sub, jti, iat, iat+300,
	)))
	sigEnc := base64.RawURLEncoding.EncodeToString([]byte(sig))
	return hdr + "." + pay + "." + sigEnc
}

func TestHTTPOutsidePause_LoginTokenRenewal(t *testing.T) {
	makeTokenMock := func(name, assertion, respToken string, at time.Time, marked bool) *models.Mock {
		body := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + assertion
		m := makeOutsidePauseHTTPMock(name, "/token", body, fmt.Sprintf(`{"access_token":%q}`, respToken), at)
		m.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"client_assertion": {}}
		}
		return m
	}

	for _, marked := range []bool{false, true} {
		subName := "unmarked_client_assertion"
		if marked {
			subName = "marked_client_assertion"
		}
		t.Run(subName, func(t *testing.T) {
			base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
			windows := []models.TestWindow{
				{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			}
			t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
			jwt1 := makeTestAssertionJWT("worker-svc", "jti-aaaa-1111", 1700000100, "sig-1111111111111111")
			jwt2 := makeTestAssertionJWT("worker-svc", "jti-bbbb-2222", 1700000200, "sig-2222222222222222")
			jwt3 := makeTestAssertionJWT("worker-svc", "jti-cccc-3333", 1700000300, "sig-3333333333333333")
			pool := []*models.Mock{
				makeTokenMock("tok-1", jwt1, "tok-1", base.Add(18*time.Second), marked),
				makeTokenMock("tok-2", jwt2, "tok-2", base.Add(19*time.Second), marked),
				makeTokenMock("tok-3", jwt3, "tok-3", base.Add(20*time.Second), marked),
			}
			mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
			parser := httpint.New(zap.NewNop())

			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			mm.ServeExactTest("test-1", []*models.Mock{t1})
			mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

			// Deliberately make live call 1 closest in Levenshtein distance to jwt3
			// so fuzzy likeness would jump to tok-3 if not blocked!
			liveAsserts := []string{
				makeTestAssertionJWT("worker-svc", "jti-cccc-333X", 1700000301, "sig-333333333333333X"),
				makeTestAssertionJWT("worker-svc", "jti-cccc-333Y", 1700000302, "sig-333333333333333Y"),
				makeTestAssertionJWT("worker-svc", "jti-bbbb-222X", 1700000201, "sig-222222222222222X"),
				makeTestAssertionJWT("worker-svc", "jti-dddd-4444", 1700000400, "sig-4444444444444444"),
			}
			wantTokens := []string{"tok-1", "tok-2", "tok-3", "tok-3"}
			for i, assertion := range liveAsserts {
				liveBody := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + assertion
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
					map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveBody)
				want := fmt.Sprintf(`{"access_token":%q}`, wantTokens[i])
				if st != http.StatusOK || body != want {
					t.Fatalf("token call %d got (%d, %q), want (200, %q)", i+1, st, body, want)
				}
			}
		})
	}

	t.Run("concurrent_unmarked_tokens_under_race", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeTokenMock("ctok-1", makeTestAssertionJWT("worker-svc", "jti-c1", 1700000100, "sig-c1111111111"), "ctok-1", base.Add(18*time.Second), false),
			makeTokenMock("ctok-2", makeTestAssertionJWT("worker-svc", "jti-c2", 1700000200, "sig-c2222222222"), "ctok-2", base.Add(19*time.Second), false),
			makeTokenMock("ctok-3", makeTestAssertionJWT("worker-svc", "jti-c3", 1700000300, "sig-c3333333333"), "ctok-3", base.Add(20*time.Second), false),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			answered = map[string]int{}
		)
		for i := 1; i <= 3; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				a := makeTestAssertionJWT("worker-svc", fmt.Sprintf("jti-c3-live-%d", idx), int64(1700000300+idx), fmt.Sprintf("sig-c333333333%d", idx))
				liveBody := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + a
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
					map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveBody)
				if st != http.StatusOK {
					t.Errorf("concurrent token %d failed: status=%d body=%q", idx, st, body)
					return
				}
				mu.Lock()
				answered[body]++
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		if len(answered) != 3 {
			t.Fatalf("concurrent /token got %d distinct tokens (%v), want 3 distinct", len(answered), answered)
		}
		for tok, cnt := range answered {
			if cnt != 1 {
				t.Fatalf("concurrent /token served %q %d times, want 1", tok, cnt)
			}
		}
	})

	t.Run("startup_pause0_tokens_in_order_and_never_steals_pause1", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeTokenMock("boot-tok-1", makeTestAssertionJWT("worker-svc", "jti-b1", 1700000001, "sig-b1111111"), "boot-tok-1", base.Add(1*time.Second), false),
			makeTokenMock("boot-tok-2", makeTestAssertionJWT("worker-svc", "jti-b2", 1700000002, "sig-b2222222"), "boot-tok-2", base.Add(2*time.Second), false),
			makeTokenMock("boot-tok-3", makeTestAssertionJWT("worker-svc", "jti-b3", 1700000003, "sig-b3333333"), "boot-tok-3", base.Add(3*time.Second), false),
			makeTokenMock("p1-tok-1", makeTestAssertionJWT("worker-svc", "jti-p1", 1700000018, "sig-p1111111"), "p1-tok-1", base.Add(18*time.Second), false),
			makeTokenMock("p1-tok-2", makeTestAssertionJWT("worker-svc", "jti-p2", 1700000019, "sig-p2222222"), "p1-tok-2", base.Add(19*time.Second), false),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		// Pause 0 (app start): 4 token calls must get boot-tok-1, 2, 3, 3 (never p1-tok-1).
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		bootAsserts := []string{
			makeTestAssertionJWT("worker-svc", "jti-p2-live", 1700000119, "sig-p222222X"),
			makeTestAssertionJWT("worker-svc", "jti-p1-live", 1700000118, "sig-p111111X"),
			makeTestAssertionJWT("worker-svc", "jti-b3-live", 1700000103, "sig-b333333X"),
			makeTestAssertionJWT("worker-svc", "jti-b4-live", 1700000104, "sig-b444444X"),
		}
		wantBoot := []string{"boot-tok-1", "boot-tok-2", "boot-tok-3", "boot-tok-3"}
		for i, a := range bootAsserts {
			liveBody := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + a
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
				map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveBody)
			want := fmt.Sprintf(`{"access_token":%q}`, wantBoot[i])
			if st != http.StatusOK || body != want {
				t.Fatalf("pause-0 token call %d got (%d, %q), want (200, %q)", i+1, st, body, want)
			}
		}

		// Pause 1: 3 token calls must get p1-tok-1, p1-tok-2, p1-tok-2.
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)
		wantP1 := []string{"p1-tok-1", "p1-tok-2", "p1-tok-2"}
		for i, wantTok := range wantP1 {
			a := makeTestAssertionJWT("worker-svc", fmt.Sprintf("jti-p1-live-%d", i), int64(1700000200+i), fmt.Sprintf("sig-z%d", i))
			liveBody := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + a
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
				map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveBody)
			want := fmt.Sprintf(`{"access_token":%q}`, wantTok)
			if st != http.StatusOK || body != want {
				t.Fatalf("pause-1 token call %d got (%d, %q), want (200, %q)", i+1, st, body, want)
			}
		}
	})

	t.Run("startup_pause0_with_no_boot_tokens_refuses_never_steals_pause1", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeTokenMock("p1-tok-1", makeTestAssertionJWT("worker-svc", "jti-p1", 1700000018, "sig-p1111111"), "p1-tok-1", base.Add(18*time.Second), false),
			makeTokenMock("p1-tok-2", makeTestAssertionJWT("worker-svc", "jti-p2", 1700000019, "sig-p2222222"), "p1-tok-2", base.Add(19*time.Second), false),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		a := makeTestAssertionJWT("worker-svc", "jti-new-1", 1700000300, "sig-new1111")
		liveBody := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + a
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveBody)
		if st == http.StatusOK {
			t.Fatalf("startup pause-0 /token with no pause-0 recordings unexpectedly stole pause-1 token %q, want refusal", body)
		}
	})

	t.Run("different_subject_on_token_is_refused", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		pool := []*models.Mock{
			makeTokenMock("tok-1", makeTestAssertionJWT("worker-svc", "jti-1", 1700000018, "sig-1111111"), "tok-1", base.Add(18*time.Second), false),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		a := makeTestAssertionJWT("other-tenant-svc", "jti-evil", 1700000300, "sig-evil111")
		liveBody := "grant_type=client_credentials&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + a
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, liveBody)
		if st == http.StatusOK {
			t.Fatalf("different JWT subject unexpectedly answered %q, want refusal", body)
		}
	})
}

func TestHTTPOutsidePause_TwoSetsSameMockNamesResetOnRestage(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	}
	makeSet := func(tag string, idBase int) ([]*models.Mock, []*models.Mock) {
		t1 := makeOutsidePauseTestMock("t1", "/t/1", fmt.Sprintf(`{"set":%q}`, tag), base.Add(11*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("boot-1", "/setboot", fmt.Sprintf(`{"id":%q}`, uuidFor(idBase, 0)), fmt.Sprintf(`{"set":%q,"boot":1}`, tag), base.Add(2*time.Second)),
			makeOutsidePauseHTTPMock("mock-1", "/setwrite", fmt.Sprintf(`{"id":%q}`, uuidFor(idBase, 1)), fmt.Sprintf(`{"set":%q,"n":1}`, tag), base.Add(18*time.Second)),
			makeOutsidePauseHTTPMock("mock-2", "/setwrite", fmt.Sprintf(`{"id":%q}`, uuidFor(idBase, 2)), fmt.Sprintf(`{"set":%q,"n":2}`, tag), base.Add(19*time.Second)),
			makeOutsidePauseHTTPMock("mock-3", "/setwrite", fmt.Sprintf(`{"id":%q}`, uuidFor(idBase, 3)), fmt.Sprintf(`{"set":%q,"n":3}`, tag), base.Add(20*time.Second)),
		}
		return []*models.Mock{t1}, pool
	}

	// Stage 3 consecutive sets on the SAME MockManager with the EXACT SAME
	// mock names (boot-1, mock-1, mock-2, mock-3), reserving in Pause 0 AND
	// Pause 1 of every set so one-shot WhenRestaged bugs across Set 1 -> Set 2
	// -> Set 3 are caught deterministically.
	set1Test, set1Pool := makeSet("s1", 10)
	mm, _ := setupOutsidePauseStore(t, windows, set1Test, set1Pool)
	parser := httpint.New(zap.NewNop())
	allNames := []string{"boot-1", "mock-1", "mock-2", "mock-3"}

	runSet := func(setNum int, tag string, idBase int, restage bool) {
		t.Helper()
		tMocks, pMocks := set1Test, set1Pool
		if restage {
			tMocks, pMocks = makeSet(tag, idBase)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetMocksWithWindow(tMocks, pMocks, models.BaseTime, windows[len(windows)-1].End.Add(time.Hour))
			mm.SeedRecordedWindows(windows)
		}
		mm.ServeExactPool(models.PoolKeyNone, allNames)
		// Reserve boot-1 in Pause 0 (before test-1 restage fires).
		stB, bodyB := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/setboot",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(idBase+100, 0)))
		wantB := fmt.Sprintf(`{"set":%q,"boot":1}`, tag)
		if stB != http.StatusOK || bodyB != wantB {
			t.Fatalf("set %d boot call got (%d, %q), want (200, %q)", setNum, stB, bodyB, wantB)
		}
		mm.ServeExactTest("test-1", tMocks)
		mm.ServeExactPoolWithTrailing("p1", allNames, nil, nil)

		for i := 1; i <= 3; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/setwrite",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(idBase+100, i)))
			want := fmt.Sprintf(`{"set":%q,"n":%d}`, tag, i)
			if st != http.StatusOK || body != want {
				t.Fatalf("set %d call %d got (%d, %q), want (200, %q)", setNum, i, st, body, want)
			}
		}
		if st4, b4 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/setwrite",
			map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"id":%q}`, uuidFor(idBase+100, 4))); st4 == http.StatusOK {
			t.Fatalf("set %d 4th call unexpectedly answered %q, want refusal", setNum, b4)
		}
	}

	runSet(1, "s1", 10, false)
	runSet(2, "s2", 20, true)
	runSet(3, "s3", 30, true)
}

func TestHTTPOutsidePause_MultiIdentityAndOpaqueLoginFallback(t *testing.T) {
	t.Run("aws_sts_two_roles_swapped_at_startup", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
		makeSTS := func(name, roleArn, sess, creds string, at time.Time) *models.Mock {
			body := fmt.Sprintf("Action=AssumeRole&Version=2011-06-15&RoleArn=%s&RoleSessionName=%s", roleArn, sess)
			m := makeOutsidePauseHTTPMock(name, "/", body, fmt.Sprintf(`{"creds":%q}`, creds), at)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
			return m
		}
		pool := []*models.Mock{
			makeSTS("sts-role-a", "arn:aws:iam::111111111111:role/role-a", "sess-20261227-100001", "creds-A", base.Add(1*time.Second)),
			makeSTS("sts-role-b", "arn:aws:iam::111111111111:role/role-b", "sess-20261227-100002", "creds-B", base.Add(2*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Replay arrives in swapped order: Role B first, then Role A.
		// Each role must receive its own credentials, never the other's.
		bodyB := "Action=AssumeRole&Version=2011-06-15&RoleArn=arn:aws:iam::111111111111:role/role-b&RoleSessionName=sess-20261227-120002"
		stB, respB := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, bodyB)
		if stB != http.StatusOK || respB != `{"creds":"creds-B"}` {
			t.Fatalf("swapped Role B first got (%d, %q), want (200, {\"creds\":\"creds-B\"})", stB, respB)
		}
		bodyA := "Action=AssumeRole&Version=2011-06-15&RoleArn=arn:aws:iam::111111111111:role/role-a&RoleSessionName=sess-20261227-120001"
		stA, respA := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, bodyA)
		if stA != http.StatusOK || respA != `{"creds":"creds-A"}` {
			t.Fatalf("swapped Role A second got (%d, %q), want (200, {\"creds\":\"creds-A\"})", stA, respA)
		}
	})

	t.Run("two_scope_opaque_client_secret_at_startup_not_refused", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
		makeOAuth := func(name, secret, scope, tok string, at time.Time) *models.Mock {
			body := fmt.Sprintf("grant_type=client_credentials&client_id=app-1&client_secret=%s&scope=%s", secret, scope)
			m := makeOutsidePauseHTTPMock(name, "/token", body, fmt.Sprintf(`{"access_token":%q}`, tok), at)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
			return m
		}
		pool := []*models.Mock{
			makeOAuth("oauth-read", "rec-secret-alpha-1111", "orders.read", "tok-read", base.Add(1*time.Second)),
			makeOAuth("oauth-write", "rec-secret-alpha-1111", "orders.write", "tok-write", base.Add(2*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Replay uses a rotated CI client_secret across both scopes (unmasked):
		// neither scope may be hard-refused.
		stR, bR := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			"grant_type=client_credentials&client_id=app-1&client_secret=ci-rotated-secret-9999&scope=orders.read")
		if stR != http.StatusOK || bR != `{"access_token":"tok-read"}` {
			t.Fatalf("opaque secret orders.read got (%d, %q), want (200, tok-read)", stR, bR)
		}
		stW, bW := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/token",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			"grant_type=client_credentials&client_id=app-1&client_secret=ci-rotated-secret-9999&scope=orders.write")
		if stW != http.StatusOK || bW != `{"access_token":"tok-write"}` {
			t.Fatalf("opaque secret orders.write got (%d, %q), want (200, tok-write)", stW, bW)
		}
	})

	t.Run("login_with_changed_otp_at_startup_not_refused", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
		pool := []*models.Mock{
			makeOutsidePauseHTTPMock("login-otp-1", "/login", `{"username":"svc","otp":"111222"}`, `{"session":"s1"}`, base.Add(1*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/login",
			map[string]string{"Content-Type": "application/json"}, `{"username":"svc","otp":"999888"}`)
		if st != http.StatusOK || body != `{"session":"s1"}` {
			t.Fatalf("/login with changed otp got (%d, %q), want (200, {\"session\":\"s1\"})", st, body)
		}
	})
}

func TestHTTPOutsidePause_FourRowsNotedListNumsAndOneOK(t *testing.T) {
	t.Run("noted_value_regex_noise_enforces_pause_and_no_reuse", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		mkNoted := func(name, trace, resp string, at time.Time) *models.Mock {
			m := makeOutsidePauseHTTPMock(name, "/v_more_noted", fmt.Sprintf(`{"worker":"mailer","trace":%q}`, trace), resp, at)
			m.Noise = []string{"^nz-[a-z]+$"}
			m.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
			return m
		}
		pool := []*models.Mock{
			mkNoted("noted-p1-1", "nz-aaaaaaaaaaaa", "row-1", base.Add(18*time.Second)),
			mkNoted("noted-p1-2", "nz-bbbbbbbbbbbb", "row-2", base.Add(19*time.Second)),
			mkNoted("noted-p2-1", "nz-cccccccccccc", "row-3", base.Add(38*time.Second)),
			mkNoted("noted-p2-2", "nz-dddddddddddd", "row-4", base.Add(39*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		// Pause 1: 2 recorded calls must get row-1, row-2; 3rd extra call MUST
		// be refused (never repeat row-1 and never steal Pause 2's row-3).
		for i, tr := range []string{"nz-liveaaaaaaaa", "nz-livebbbbbbbb"} {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_noted",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"worker":"mailer","trace":%q}`, tr))
			want := fmt.Sprintf("row-%d", i+1)
			if st != http.StatusOK || body != want {
				t.Fatalf("pause 1 noted call %d got (%d, %q), want (200, %q)", i+1, st, body, want)
			}
		}
		if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_noted",
			map[string]string{"Content-Type": "application/json"}, `{"worker":"mailer","trace":"nz-livecccccccc"}`); st == http.StatusOK {
			t.Fatalf("pause 1 extra noted call unexpectedly answered %q, want refusal", body)
		}

		// Pause 2: 2 recorded calls must get row-3, row-4 (never Pause 1);
		// 3rd extra call must be refused.
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		mm.ServeExactPoolWithTrailing("p2", poolNames, nil, nil)
		for i, tr := range []string{"nz-livedddddddd", "nz-liveeeeeeeee"} {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_noted",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"worker":"mailer","trace":%q}`, tr))
			want := fmt.Sprintf("row-%d", i+3)
			if st != http.StatusOK || body != want {
				t.Fatalf("pause 2 noted call %d got (%d, %q), want (200, %q)", i+1, st, body, want)
			}
		}
		if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_noted",
			map[string]string{"Content-Type": "application/json"}, `{"worker":"mailer","trace":"nz-liveffffffff"}`); st == http.StatusOK {
			t.Fatalf("pause 2 extra noted call unexpectedly answered %q, want refusal", body)
		}
	})

	t.Run("list_array_order_in_open_test_enforces_pause_and_no_reuse", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
			{TestCase: "test-3", Start: base.Add(50 * time.Second), End: base.Add(55 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		t3 := makeOutsidePauseTestMock("t3", "/t/3", `{"t":3}`, base.Add(51*time.Second))
		mkList := func(name, resp string, at time.Time) *models.Mock {
			m := makeOutsidePauseHTTPMock(name, "/v_more_list", `{"worker":"mailer","tags":["mail","push","sms"]}`, resp, at)
			m.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
			return m
		}
		pool := []*models.Mock{
			mkList("list-p1-1", "row-1", base.Add(18*time.Second)),
			mkList("list-p1-2", "row-2", base.Add(19*time.Second)),
			mkList("list-p2-1", "row-3", base.Add(38*time.Second)),
			mkList("list-p2-2", "row-4", base.Add(39*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2, t3}, pool)
		parser := httpint.New(zap.NewNop())

		// Simulate NOT held: test-1 runs, then test-2 opens while Pause 1's
		// reordered list writes arrive. Pause 1 calls MUST get row-1, row-2
		// (never Pause 2's row-3/row-4) and extra call 3 MUST be refused.
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactTest("test-2", []*models.Mock{t2})

		reordered := `{"worker":"mailer","tags":["sms","mail","push"]}`
		for i := 1; i <= 2; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_list",
				map[string]string{"Content-Type": "application/json"}, reordered)
			want := fmt.Sprintf("row-%d", i)
			if st != http.StatusOK || body != want {
				t.Fatalf("open-test pause 1 list call %d got (%d, %q), want (200, %q)", i, st, body, want)
			}
		}
		if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_list",
			map[string]string{"Content-Type": "application/json"}, reordered); st == http.StatusOK {
			t.Fatalf("open-test pause 1 extra list call unexpectedly answered %q, want refusal", body)
		}

		// Now test-3 opens while Pause 2's list writes arrive: must get row-3, row-4
		// and refuse call 3 (never repeat or take Pause 1).
		mm.ServeExactTest("test-3", []*models.Mock{t3})
		for i := 3; i <= 4; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_list",
				map[string]string{"Content-Type": "application/json"}, reordered)
			want := fmt.Sprintf("row-%d", i)
			if st != http.StatusOK || body != want {
				t.Fatalf("open-test pause 2 list call %d got (%d, %q), want (200, %q)", i-2, st, body, want)
			}
		}
		if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_list",
			map[string]string{"Content-Type": "application/json"}, reordered); st == http.StatusOK {
			t.Fatalf("open-test pause 2 extra list call unexpectedly answered %q, want refusal", body)
		}
	})

	t.Run("startup_nums_unrecorded_qty_first_never_steals_recorded_eight", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(31*time.Second))
		pool := make([]*models.Mock, 0, 8)
		for i := 1; i <= 8; i++ {
			ts := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
			m := makeOutsidePauseHTTPMock(
				fmt.Sprintf("nums-boot-%d", i),
				"/v_more_nums",
				fmt.Sprintf(`{"worker":"mailer","ts":%q,"qty":9}`, ts),
				fmt.Sprintf("row-%d", i),
				base.Add(time.Duration(i)*time.Second),
			)
			m.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
			pool = append(pool, m)
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, pool)
		parser := httpint.New(zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Unrecorded qty=90219 arrives FIRST at startup (just like more.go nums):
		// non-consuming second look answers it as the released version does WITHOUT using up
		// any recording, so all 8 recorded qty=9 calls (including j=8) still get
		// their own recordings row-1..row-8.
		if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_nums",
			map[string]string{"Content-Type": "application/json"},
			fmt.Sprintf(`{"worker":"mailer","ts":%q,"qty":90219}`, now.Format(time.RFC3339Nano))); st != http.StatusOK || body != "row-1" {
			t.Fatalf("startup unrecorded qty=90219 got (%d, %q), want (200, \"row-1\") via non-consuming second look", st, body)
		}
		for i := 1; i <= 8; i++ {
			ts := now.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano)
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_nums",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"worker":"mailer","ts":%q,"qty":9}`, ts))
			want := fmt.Sprintf("row-%d", i)
			if st != http.StatusOK || body != want {
				t.Fatalf("startup recorded qty=9 call %d got (%d, %q), want (200, %q)", i, st, body, want)
			}
		}
	})

	t.Run("oneok_single_plain_ok_repeats_in_pause", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-2 * time.Hour)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		m := makeOutsidePauseHTTPMock("oneok-p1-1", "/v_more_oneok",
			fmt.Sprintf(`{"worker":"mailer-alpha","ts":%q}`, base.Add(18*time.Second).Format(time.RFC3339Nano)),
			"ok", base.Add(18*time.Second))
		m.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1}, []*models.Mock{m})
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		for i := 1; i <= 3; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_oneok",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"worker":"mailer-alpha","ts":%q}`, now.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano)))
			if st != http.StatusOK || body != "ok" {
				t.Fatalf("oneok call %d got (%d, %q), want (200, \"ok\")", i, st, body)
			}
		}
	})

	t.Run("bare_unmarked_in_open_test_never_steals_later_pause", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(11*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(31*time.Second))
		mkBare := func(name, trace, resp string, at time.Time) *models.Mock {
			m := makeOutsidePauseHTTPMock(name, "/v_more_bare", fmt.Sprintf(`{"worker":"mailer","trace":%q}`, trace), resp, at)
			m.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
			return m
		}
		pool := []*models.Mock{
			mkBare("bare-p1-1", "nz-aaaaaaaaaaaa", "row-1", base.Add(18*time.Second)),
			mkBare("bare-p1-2", "nz-bbbbbbbbbbbb", "row-2", base.Add(19*time.Second)),
			mkBare("bare-p2-1", "nz-cccccccccccc", "row-3", base.Add(38*time.Second)),
			mkBare("bare-p2-2", "nz-dddddddddddd", "row-4", base.Add(39*time.Second)),
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactTest("test-2", []*models.Mock{t2})

		for _, tr := range []string{"nz-liveaaaaaaaa", "nz-livebbbbbbbb", "nz-livecccccccc"} {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/v_more_bare",
				map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"worker":"mailer","trace":%q}`, tr))
			if st == http.StatusOK && (body == "row-3" || body == "row-4") {
				t.Fatalf("open-test bare call unexpectedly stole later pause answer %q", body)
			}
		}
	})

	t.Run("changed_read_between_tests_uuid_and_counter_answered_as_released", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		windows := []models.TestWindow{
			{TestCase: "test-1", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
			{TestCase: "test-2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
		}
		t1 := makeOutsidePauseTestMock("t1", "/t/1", `{"t":1}`, base.Add(21*time.Second))
		t2 := makeOutsidePauseTestMock("t2", "/t/2", `{"t":2}`, base.Add(41*time.Second))
		mkRead := func(name, path, resp string, at time.Time) *models.Mock {
			m := makeRealStoreHTTPMock(name, http.MethodGet, "api.pause.local", path, nil, "", resp, at)
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
			return m
		}
		var pool []*models.Mock
		// rdu1: 1 startup recording with UUID
		pool = append(pool, mkRead("rdu1-1", "/v_more_rdu1?lang=en&req_id="+uuidFor(700, 1), "row-1", base.Add(1*time.Second)))
		// rdu6: 6 startup recordings with UUIDs
		for i := 1; i <= 6; i++ {
			pool = append(pool, mkRead(fmt.Sprintf("rdu6-%d", i), "/v_more_rdu6?lang=en&req_id="+uuidFor(710, i), fmt.Sprintf("row-%d", i), base.Add(time.Duration(i)*time.Second)))
		}
		// rdc1: 1 startup recording with counter
		pool = append(pool, mkRead("rdc1-1", "/v_more_rdc1?lang=en&after_seq=101", "row-1", base.Add(1*time.Second)))
		// rdc6: 6 startup recordings with counters
		for i := 1; i <= 6; i++ {
			pool = append(pool, mkRead(fmt.Sprintf("rdc6-%d", i), fmt.Sprintf("/v_more_rdc6?lang=en&after_seq=%d", 100+i), fmt.Sprintf("row-%d", i), base.Add(time.Duration(i)*time.Second)))
		}
		mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1, t2}, pool)
		parser := httpint.New(zap.NewNop())

		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPoolWithTrailing("p1", poolNames, nil, nil)

		// Ask each 8 times in Pause 1 (HELD gap, exceeding both 1 and 6 startup
		// recordings) AND 4 times while test-2 is open (NOT held): every changed
		// READ with a new UUID (rdu1/rdu6) MUST be answered (200) just like
		// the released version (30/30 HELD, 27/27 NOT held), while rdc1/rdc6 short counter
		// (101 vs 50011) matches the released version (0/30).
		for i := 1; i <= 8; i++ {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
				"/v_more_rdu1?lang=en&req_id="+uuidFor(800, i), nil, "")
			if st != http.StatusOK || b != "row-1" {
				t.Fatalf("HELD rdu1 call %d got (%d, %q), want (200, \"row-1\")", i, st, b)
			}
			st, b = sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
				"/v_more_rdu6?lang=en&req_id="+uuidFor(810, i), nil, "")
			if st != http.StatusOK || !strings.HasPrefix(b, "row-") {
				t.Fatalf("HELD rdu6 call %d got (%d, %q), want (200, row-*)", i, st, b)
			}
		}
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		for i := 1; i <= 4; i++ {
			st, b := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
				"/v_more_rdu1?lang=en&req_id="+uuidFor(820, i), nil, "")
			if st != http.StatusOK || b != "row-1" {
				t.Fatalf("NOT-held open-test rdu1 call %d got (%d, %q), want (200, \"row-1\")", i, st, b)
			}
			st, b = sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.pause.local",
				"/v_more_rdu6?lang=en&req_id="+uuidFor(830, i), nil, "")
			if st != http.StatusOK || !strings.HasPrefix(b, "row-") {
				t.Fatalf("NOT-held open-test rdu6 call %d got (%d, %q), want (200, row-*)", i, st, b)
			}
		}
	})
}
