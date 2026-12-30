package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func sendOneDoorHTTP(
	t *testing.T,
	h integrations.Integrations,
	mm integrations.MockMemDb,
	method, host, urlPath, contentType, body string,
	extraHeaders map[string]string,
	opts models.OutgoingOptions,
) (int, string) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString(method + " " + urlPath + " HTTP/1.1\r\n")
	sb.WriteString("Host: " + host + "\r\n")
	sb.WriteString("User-Agent: Go-http-client/1.1\r\n")
	if contentType != "" {
		sb.WriteString("Content-Type: " + contentType + "\r\n")
	}
	for k, v := range extraHeaders {
		sb.WriteString(k + ": " + v + "\r\n")
	}
	if len(body) > 0 {
		fmt.Fprintf(&sb, "Content-Length: %d\r\n", len(body))
	}
	sb.WriteString("\r\n")
	sb.WriteString(body)

	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, opts)
		_ = agent.Close()
	}()
	go func() {
		_, _ = app.Write([]byte(sb.String()))
	}()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		t.Fatalf("read response: %v (mockOutgoing: %v)", err, <-done)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-done
	return resp.StatusCode, string(b)
}

func TestStrictHTTP_OneDoorMarkedAndUnmarked(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	t.Run("nested_two_tests_both_recordings_marked_outer_runs_first", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		// Inner test [t+2s, t+4s] recorded its call at t+3s (earlier).
		// Outer test [t+0s, t+10s] recorded its call at t+8s (later).
		// Both recordings carry learned marks on body.id and body.at.
		innerRec := makeDynHTTPMock("rec-inner", http.MethodPost, "api.local", "/jobs", "application/json",
			`{"id":"11111111-1111-4111-8111-111111111111","at":"2026-12-24T10:00:03Z","kind":"sync"}`,
			`{"owner":"inner"}`, recAt.Add(3*time.Second))
		innerRec.Spec.ReqBodyNoise = map[string][]string{"body.id": {}, "body.at": {}}

		outerRec := makeDynHTTPMock("rec-outer", http.MethodPost, "api.local", "/jobs", "application/json",
			`{"id":"22222222-2222-4222-8222-222222222222","at":"2026-12-24T10:00:08Z","kind":"sync"}`,
			`{"owner":"outer"}`, recAt.Add(8*time.Second))
		outerRec.Spec.ReqBodyNoise = map[string][]string{"body.id": {}, "body.at": {}}

		loaded := roundTripMocksYAML(t, []*models.Mock{innerRec, outerRec})
		for _, m := range loaded {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = 0
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range loaded {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		// Stage both recordings in the overlapping outer window [t+0s, t+10s];
		// the plan owns rec-outer for the outer test and rec-inner for inner.
		mm.SetMocksWithWindow(loaded, nil, recAt, recAt.Add(10*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-outer", Start: recAt, End: recAt.Add(10 * time.Second)},
			{TestCase: "tc-inner", Start: recAt.Add(2 * time.Second), End: recAt.Add(4 * time.Second)},
		})
		mm.ServeExactTest("tc-outer", []*models.Mock{loaded[1]})

		st1, b1 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/jobs", "application/json",
			`{"id":"99999999-9999-4999-8999-999999999999","at":"2026-12-25T10:00:08Z","kind":"sync"}`,
			nil, models.OutgoingOptions{})
		if st1 != http.StatusOK || b1 != `{"owner":"outer"}` {
			t.Fatalf("outer test first: status=%d body=%q, want 200 outer", st1, b1)
		}

		mm.ServeExactTest("tc-inner", []*models.Mock{loaded[0]})
		st2, b2 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/jobs", "application/json",
			`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","at":"2026-12-25T10:00:03Z","kind":"sync"}`,
			nil, models.OutgoingOptions{})
		if st2 != http.StatusOK || b2 != `{"owner":"inner"}` {
			t.Fatalf("inner test second: status=%d body=%q, want 200 inner", st2, b2)
		}
	})

	t.Run("twenty_calls_mixed_3_unmarked_17_marked", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		unmarkedIdx := map[int]bool{0: true, 5: true, 11: true}
		mocks := make([]*models.Mock, 0, 20)
		for i := 0; i < 20; i++ {
			ts := recAt.Add(time.Duration(i) * time.Second)
			id := fmt.Sprintf("10000000-0000-4000-8000-%012d", i+1)
			m := makeDynHTTPMock(
				fmt.Sprintf("job-%02d", i),
				http.MethodPost, "api.local", "/jobs", "application/json",
				fmt.Sprintf(`{"id":%q,"at":%q,"kind":"poll","tag":"r%d"}`, id, ts.Format(time.RFC3339), i),
				fmt.Sprintf(`{"job":%d}`, i),
				ts,
			)
			if !unmarkedIdx[i] {
				m.Spec.ReqBodyNoise = map[string][]string{"body.id": {}, "body.at": {}, "body.tag": {}}
			}
			mocks = append(mocks, m)
		}
		mm := stageClockYAMLMM(t, "tc-mixed-20", mocks, nil, recAt, replayNow, nil)

		for i := 0; i < 20; i++ {
			ts := replayNow.Add(time.Duration(i) * time.Second)
			liveID := fmt.Sprintf("20000000-0000-4000-8000-%012d", i+101)
			st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/jobs", "application/json",
				fmt.Sprintf(`{"id":%q,"at":%q,"kind":"poll","tag":"live%d"}`, liveID, ts.Format(time.RFC3339), i),
				nil, models.OutgoingOptions{})
			want := fmt.Sprintf(`{"job":%d}`, i)
			if st != http.StatusOK || b != want {
				t.Fatalf("call %d/20: status=%d body=%q, want 200 %s", i, st, b, want)
			}
		}
	})

	t.Run("marked_field_equal_wins_and_new_value_served", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("gql-1", http.MethodPost, "api.local", "/graphql", "application/json",
			`{"query":"{ user }","variables":{"user":"alice"}}`, `{"user":"alice"}`, recAt)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.variables.user": {}}
		m2 := makeDynHTTPMock("gql-2", http.MethodPost, "api.local", "/graphql", "application/json",
			`{"query":"{ user }","variables":{"user":"bob"}}`, `{"user":"bob"}`, recAt.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.variables.user": {}}
		mm := stageClockYAMLMM(t, "tc-gql", []*models.Mock{m1, m2}, nil, recAt, recAt.Add(5*time.Second), nil)

		st1, b1 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/graphql", "application/json",
			`{"query":"{ user }","variables":{"user":"bob"}}`, nil, models.OutgoingOptions{})
		if st1 != http.StatusOK || b1 != `{"user":"bob"}` {
			t.Fatalf("live=bob: status=%d body=%q, want 200 bob", st1, b1)
		}
		st2, b2 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/graphql", "application/json",
			`{"query":"{ user }","variables":{"user":"charlie"}}`, nil, models.OutgoingOptions{})
		if st2 != http.StatusOK || b2 != `{"user":"alice"}` {
			t.Fatalf("live=charlie: status=%d body=%q, want 200 alice", st2, b2)
		}
	})

	t.Run("unmarked_field_changed_refused_vs_partially_marked_served", func(t *testing.T) {
		// 1. user marked nowhere -> strictly refused.
		core1, _ := observer.New(zap.InfoLevel)
		h1 := httpint.New(zap.New(core1))
		u1 := makeDynHTTPMock("u1", http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"alice","item":"book"}`, `{"ok":1}`, recAt)
		u2 := makeDynHTTPMock("u2", http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"bob","item":"book"}`, `{"ok":2}`, recAt.Add(time.Second))
		mm1 := stageClockYAMLMM(t, "tc-unmarked-refuse", []*models.Mock{u1, u2}, nil, recAt, replayNow, nil)

		stRef, _ := sendOneDoorHTTP(t, h1, mm1, http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"charlie","item":"book"}`, nil, models.OutgoingOptions{})
		if stRef != http.StatusBadGateway {
			t.Fatalf("unmarked user changed: status=%d, want 502 refused", stRef)
		}

		// 2. user marked on 1 of 2 recordings -> both calls served, even after marked one is consumed.
		core2, _ := observer.New(zap.InfoLevel)
		h2 := httpint.New(zap.New(core2))
		p1 := makeDynHTTPMock("p1", http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"alice","item":"book"}`, `{"ok":1}`, recAt)
		p1.Spec.ReqBodyNoise = map[string][]string{"body.user": {}}
		p2 := makeDynHTTPMock("p2", http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"bob","item":"book"}`, `{"ok":2}`, recAt.Add(time.Second))
		mm2 := stageClockYAMLMM(t, "tc-partial-mark", []*models.Mock{p1, p2}, nil, recAt, replayNow, nil)

		stA, bA := sendOneDoorHTTP(t, h2, mm2, http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"charlie","item":"book"}`, nil, models.OutgoingOptions{})
		if stA != http.StatusOK || bA != `{"ok":1}` {
			t.Fatalf("call 1 (partial mark): status=%d body=%q, want 200 ok=1", stA, bA)
		}
		stB, bB := sendOneDoorHTTP(t, h2, mm2, http.MethodPost, "api.local", "/orders", "application/json",
			`{"user":"dave","item":"book"}`, nil, models.OutgoingOptions{})
		if stB != http.StatusOK || bB != `{"ok":2}` {
			t.Fatalf("call 2 (remaining unmarked): status=%d body=%q, want 200 ok=2", stB, bB)
		}
	})

	t.Run("global_header_noise_equal_wins_and_new_served", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("hdr-1", http.MethodGet, "shop.local", "/items", "", "", `{"region":"us"}`, recAt)
		m1.Spec.HTTPReq.Header["X-Region"] = "us"
		m2 := makeDynHTTPMock("hdr-2", http.MethodGet, "shop.local", "/items", "", "", `{"region":"eu"}`, recAt.Add(time.Second))
		m2.Spec.HTTPReq.Header["X-Region"] = "eu"
		mm := stageClockYAMLMM(t, "tc-hdr-noise", []*models.Mock{m1, m2}, nil, recAt, recAt.Add(5*time.Second), nil)
		opts := models.OutgoingOptions{
			NoiseConfig: map[string]map[string][]string{
				"header": {"X-Region": {}},
			},
		}

		st1, b1 := sendOneDoorHTTP(t, h, mm, http.MethodGet, "shop.local", "/items", "", "",
			map[string]string{"X-Region": "eu"}, opts)
		if st1 != http.StatusOK || b1 != `{"region":"eu"}` {
			t.Fatalf("live=eu: status=%d body=%q, want 200 eu", st1, b1)
		}
		st2, b2 := sendOneDoorHTTP(t, h, mm, http.MethodGet, "shop.local", "/items", "", "",
			map[string]string{"X-Region": "ap"}, opts)
		if st2 != http.StatusOK || b2 != `{"region":"us"}` {
			t.Fatalf("live=ap: status=%d body=%q, want 200 us", st2, b2)
		}
	})

	t.Run("marked_date_clock_distance", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("date-prev", http.MethodPost, "api.local", "/report", "application/json",
			`{"day":"2026-12-23","scope":"daily"}`, `{"which":"yesterday"}`, recAt)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.day": {}}
		m2 := makeDynHTTPMock("date-today", http.MethodPost, "api.local", "/report", "application/json",
			`{"day":"2026-12-24","scope":"daily"}`, `{"which":"today"}`, recAt.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.day": {}}
		mm := stageClockYAMLMM(t, "tc-marked-date", []*models.Mock{m1, m2}, nil, recAt, replayNow, nil)

		st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/report", "application/json",
			`{"day":"2026-12-25","scope":"daily"}`, nil, models.OutgoingOptions{})
		if st != http.StatusOK || b != `{"which":"today"}` {
			t.Fatalf("marked date clock distance: status=%d body=%q, want 200 today", st, b)
		}
	})

	for _, markedCount := range []int{10, 7} {
		t.Run(fmt.Sprintf("ten_overlapping_marked_%d_of_10_fewest_diffs_wins", markedCount), func(t *testing.T) {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			mocks := make([]*models.Mock, 0, 10)
			for i := 0; i < 10; i++ {
				ts := recAt.Add(time.Duration(i*10) * time.Millisecond)
				id := fmt.Sprintf("30000000-0000-4000-8000-%012d", i+1)
				m := makeDynHTTPMock(
					fmt.Sprintf("llm-%02d", i),
					http.MethodPost, "llm.local", "/v1/chat", "application/json",
					fmt.Sprintf(`{"id":%q,"at":%q,"messages":[{"role":"user","content":"answer-case-%d"}]}`,
						id, ts.Format(time.RFC3339Nano), i),
					fmt.Sprintf(`{"reply":%d}`, i),
					ts,
				)
				if i < markedCount {
					m.Spec.ReqBodyNoise = map[string][]string{
						"body.id":                 {},
						"body.at":                 {},
						"body.messages[].content": {},
					}
				}
				mocks = append(mocks, m)
			}
			loaded := roundTripMocksYAML(t, mocks)
			for _, m := range loaded {
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.Consume = 0
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range loaded {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(loaded, nil, recAt, recAt.Add(time.Second))
			wins := make([]models.TestWindow, 10)
			for i := 0; i < 10; i++ {
				wins[i] = models.TestWindow{
					TestCase: fmt.Sprintf("tc-llm-%d", i),
					Start:    recAt,
					End:      recAt.Add(time.Second),
				}
			}
			mm.SeedRecordedWindows(wins)

			// Replay in reversed order with wrong owner staged first alongside
			// the full overlapping concurrent pool so fewest differing values
			// (marked fields counted) MUST decide 10/10 ahead of owner.
			for k := 9; k >= 0; k-- {
				wrongOwnerIdx := (k + 1) % 10
				mm.ServeExactTestConcurrent(fmt.Sprintf("tc-llm-%d", k), []*models.Mock{loaded[wrongOwnerIdx]}, loaded)
				liveID := fmt.Sprintf("40000000-0000-4000-8000-%012d", k+101)
				liveTS := replayNow.Add(time.Duration(k*10) * time.Millisecond)
				st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/chat", "application/json",
					fmt.Sprintf(`{"id":%q,"at":%q,"messages":[{"role":"user","content":"answer-case-%d"}]}`,
						liveID, liveTS.Format(time.RFC3339Nano), k),
					nil, models.OutgoingOptions{})
				want := fmt.Sprintf(`{"reply":%d}`, k)
				if st != http.StatusOK || b != want {
					t.Fatalf("marked %d/10 call k=%d: status=%d body=%q, want 200 %s", markedCount, k, st, b, want)
				}
			}
		})
	}

	t.Run("url_redaction_armed_marked_vs_unmarked_overlap_identical", func(t *testing.T) {
		httpint.SetURLRedaction(func(_ httpint.URLRedactionSite, _ string) (string, bool) {
			return "", false
		})
		t.Cleanup(func() { httpint.SetURLRedaction(nil) })

		runCase := func(withMarks bool) (string, string) {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			m0 := makeDynHTTPMock("mock-0", http.MethodPost, "127.0.0.1:8097", "/events", "application/json",
				`{"id":"c00f49da-9d2a-4c09-b7f4-d0cb1f275e97","made":"2026-12-25T13:59:10.409477187Z"}`,
				`{"value":"1"}`, recAt.Add(411*time.Millisecond))
			if withMarks {
				m0.Spec.ReqBodyNoise = map[string][]string{"body.id": {}, "body.made": {}}
			}
			m1 := makeDynHTTPMock("mock-1", http.MethodPost, "127.0.0.1:8097", "/events", "application/json",
				`{"id":"dc10e8d4-40af-4abc-a934-17d6b77311a3","made":"2026-12-25T13:59:10.447594838Z"}`,
				`{"value":"2"}`, recAt.Add(447*time.Millisecond))

			loaded := roundTripMocksYAML(t, []*models.Mock{m0, m1})
			for _, m := range loaded {
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.Lifetime = models.LifetimePerTest
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
			mm.SetMocksWithWindow(loaded, nil, recAt, recAt.Add(time.Second))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "post-pair-2", Start: recAt.Add(354 * time.Millisecond), End: recAt.Add(459 * time.Millisecond)},
				{TestCase: "post-pair-1", Start: recAt.Add(378 * time.Millisecond), End: recAt.Add(443 * time.Millisecond)},
			})

			// Overlap plan places post-pair-2's planned recording (mock-1) first.
			mm.ServeExactTestConcurrent("post-pair-2", nil, []*models.Mock{loaded[1], loaded[0]})
			st1, b1 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events", "application/json",
				`{"id":"99999999-0000-4000-8000-000000000001","made":"2026-12-25T15:30:00.000000001Z"}`,
				nil, models.OutgoingOptions{})
			if st1 != http.StatusOK {
				t.Fatalf("withMarks=%v post-pair-2 status=%d body=%q", withMarks, st1, b1)
			}

			mm.ServeExactTestConcurrent("post-pair-1", nil, []*models.Mock{loaded[0], loaded[1]})
			st2, b2 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events", "application/json",
				`{"id":"99999999-0000-4000-8000-000000000002","made":"2026-12-25T15:30:00.000000002Z"}`,
				nil, models.OutgoingOptions{})
			if st2 != http.StatusOK {
				t.Fatalf("withMarks=%v post-pair-1 status=%d body=%q", withMarks, st2, b2)
			}
			return b1, b2
		}

		m1, m2 := runCase(true)
		u1, u2 := runCase(false)
		if m1 != `{"value":"2"}` || m2 != `{"value":"1"}` {
			t.Fatalf("with marks: got (%q, %q), want (value:2, value:1)", m1, m2)
		}
		if m1 != u1 || m2 != u2 {
			t.Fatalf("marked (%q, %q) != unmarked (%q, %q)", m1, m2, u1, u2)
		}
	})

	t.Run("missing_vs_differing_marked_id_counts_one_each", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		mMissingID := makeDynHTTPMock("m-missing-id", http.MethodPost, "api.local", "/items", "application/json",
			`{"user":"bob"}`, `{"pick":"missing-id-wrong-user"}`, recAt)
		mMissingID.Spec.ReqBodyNoise = map[string][]string{"body.id": {}, "body.user": {}}
		mDiffID := makeDynHTTPMock("m-diff-id", http.MethodPost, "api.local", "/items", "application/json",
			`{"id":"50000000-0000-4000-8000-000000000001","user":"alice"}`, `{"pick":"diff-id-same-user"}`, recAt.Add(time.Second))
		mDiffID.Spec.ReqBodyNoise = map[string][]string{"body.id": {}, "body.user": {}}
		mm := stageClockYAMLMM(t, "tc-missing-id", []*models.Mock{mMissingID, mDiffID}, nil, recAt, replayNow, nil)

		st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/items", "application/json",
			`{"id":"60000000-0000-4000-8000-000000000099","user":"alice"}`, nil, models.OutgoingOptions{})
		if st != http.StatusOK || b != `{"pick":"diff-id-same-user"}` {
			t.Fatalf("missing vs diff marked ID: status=%d body=%q, want 200 diff-id-same-user", st, b)
		}
	})

	t.Run("orders_selection_second_call_same_second_never_steals_out_of_window_peer", func(t *testing.T) {
		for _, withMarks := range []bool{false, true} {
			name := "unmarked"
			if withMarks {
				name = "marked"
			}
			t.Run(name, func(t *testing.T) {
				core, _ := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				t3Start := time.Date(2026, 12, 25, 10, 29, 41, 880_000_000, time.UTC)
				t3End := time.Date(2026, 12, 25, 10, 29, 41, 982_000_000, time.UTC)
				t4Start := time.Date(2026, 12, 25, 10, 29, 41, 915_000_000, time.UTC)
				t4End := time.Date(2026, 12, 25, 10, 29, 42, 137_000_000, time.UTC)
				liveNow := time.Date(2026, 12, 25, 15, 50, 0, 100_000_000, time.UTC)

				// Unselected peer post-orders-3 recorded mock-3 (at: ...581) BEFORE
				// post-orders-4 opened. Selected post-orders-4 recorded mock-4
				// (at: ...581) and mock-5 (at: ...582) inside its window.
				m3 := makeDynHTTPMock("mock-3", http.MethodPost, "127.0.0.1:8097", "/marks", "application/json",
					`{"at":1798194581}`, `{"value":"4"}`, t3Start.Add(11*time.Millisecond))
				m4 := makeDynHTTPMock("mock-4", http.MethodPost, "127.0.0.1:8097", "/marks", "application/json",
					`{"at":1798194581}`, `{"value":"5"}`, t4Start.Add(31*time.Millisecond))
				m5 := makeDynHTTPMock("mock-5", http.MethodPost, "127.0.0.1:8097", "/marks", "application/json",
					`{"at":1798194582}`, `{"value":"6"}`, t4Start.Add(170*time.Millisecond))
				if withMarks {
					for _, m := range []*models.Mock{m3, m4, m5} {
						m.Spec.ReqBodyNoise = map[string][]string{"body.at": {}}
					}
				}
				loaded := roundTripMocksYAML(t, []*models.Mock{m3, m4, m5})
				for _, m := range loaded {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "post-orders-3", Start: t3Start, End: t3End},
					{TestCase: "post-orders-4", Start: t4Start, End: t4End},
				})
				mm.SetMocksWithWindow(loaded, nil, t4Start, t4End)
				// Overlap pool for post-orders-4: its two in-window mocks plus
				// unselected peer's out-of-window mock-3.
				mm.ServeExactTestConcurrent("post-orders-4", nil, []*models.Mock{loaded[1], loaded[2], loaded[0]})

				liveBody := fmt.Sprintf(`{"at":%d}`, liveNow.Unix())
				st1, b1 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/marks", "application/json", liveBody, nil, models.OutgoingOptions{})
				if st1 != http.StatusOK || b1 != `{"value":"5"}` {
					t.Fatalf("call 1: status=%d body=%q, want 200 value:5", st1, b1)
				}
				// Call 2 arrives in the exact same live second: must serve
				// in-window mock-5 (value:6), never steal out-of-window mock-3 (value:4).
				st2, b2 := sendOneDoorHTTP(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/marks", "application/json", liveBody, nil, models.OutgoingOptions{})
				if st2 != http.StatusOK || b2 != `{"value":"6"}` {
					t.Fatalf("call 2: status=%d body=%q, want 200 value:6 (in-window)", st2, b2)
				}
			})
		}
	})
}
