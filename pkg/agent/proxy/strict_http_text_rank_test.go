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

func sendTextRankHTTP(
	t *testing.T,
	h integrations.Integrations,
	mm integrations.MockMemDb,
	method, host, urlPath, contentType, body string,
) (int, string) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString(method + " " + urlPath + " HTTP/1.1\r\n")
	sb.WriteString("Host: " + host + "\r\n")
	sb.WriteString("User-Agent: Go-http-client/1.1\r\n")
	if contentType != "" {
		sb.WriteString("Content-Type: " + contentType + "\r\n")
	}
	if len(body) > 0 {
		fmt.Fprintf(&sb, "Content-Length: %d\r\n", len(body))
	}
	sb.WriteString("\r\n")
	sb.WriteString(body)

	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = app.Write([]byte(sb.String()))
	}()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		<-writeDone
		t.Fatalf("read response: %v (mockOutgoing: %v)", err, <-done)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-writeDone
	<-done
	return resp.StatusCode, string(b)
}

func stageTextRankMM(t *testing.T, testID string, ownMocks []*models.Mock, recAt, replayNow time.Time, incomplete bool) *MockManager {
	t.Helper()
	if !incomplete {
		inbound := &models.TestRequest{
			Test:  testID,
			Parts: []models.TestRequestPart{{Name: "body", Recorded: `{"batch":"prompts"}`, Sent: `{"batch":"prompts"}`}},
		}
		mm := stageClockYAMLMM(t, testID, ownMocks, nil, recAt, replayNow, inbound)
		if opts := integrations.DynamicValOptions(mm, recAt); opts.IndexIncomplete {
			t.Fatalf("stageTextRankMM(%s): expected IndexIncomplete=false", testID)
		}
		return mm
	}
	loaded := roundTripMocksYAML(t, ownMocks)
	for _, m := range loaded {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.Consume = 0
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
	// Deliberately omit SetRecordedAll so the origin index is incomplete.
	mm.SetMocksWithWindow(loaded, nil, models.BaseTime, recAt.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testID, Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)}})
	mm.ServeExactTest(testID, loaded)
	if opts := integrations.DynamicValOptions(mm, recAt); !opts.IndexIncomplete {
		t.Fatalf("stageTextRankMM(%s): expected IndexIncomplete=true", testID)
	}
	return mm
}

func disableExactViewVerifyForSubtest(t *testing.T) {
	t.Helper()
	prev := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prev) })
}

func TestStrictHTTP_UnclearTextPromptRanking(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	for _, incomplete := range []bool{false, true} {
		idxLabel := "complete_index"
		if incomplete {
			idxLabel = "incomplete_index"
		}

		t.Run("two_prompts_reversed_"+idxLabel, func(t *testing.T) {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			m1 := makeDynHTTPMock("p1", http.MethodPost, "llm.local", "/v1/prompt", "application/json",
				`{"prompt":"Today is 2026-12-24 10:00:00. Summarize the quarterly revenue report for Europe."}`,
				`{"answer":"europe-revenue"}`, recAt)
			m2 := makeDynHTTPMock("p2", http.MethodPost, "llm.local", "/v1/prompt", "application/json",
				`{"prompt":"Today is 2026-12-24 10:00:01. Draft a deployment checklist for the Kubernetes cluster."}`,
				`{"answer":"k8s-checklist"}`, recAt.Add(time.Second))
			mm := stageTextRankMM(t, "tc-two-"+idxLabel, []*models.Mock{m1, m2}, recAt, replayNow, incomplete)

			st1, b1 := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/prompt", "application/json",
				`{"prompt":"Today is 2026-12-25 10:00:00. Draft a deployment checklist for the Kubernetes cluster."}`)
			if st1 != http.StatusOK || b1 != `{"answer":"k8s-checklist"}` {
				t.Fatalf("call 1 (P2 reversed): status=%d body=%q, want 200 k8s-checklist", st1, b1)
			}
			st2, b2 := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/prompt", "application/json",
				`{"prompt":"Today is 2026-12-25 10:00:01. Summarize the quarterly revenue report for Europe."}`)
			if st2 != http.StatusOK || b2 != `{"answer":"europe-revenue"}` {
				t.Fatalf("call 2 (P1 reversed): status=%d body=%q, want 200 europe-revenue", st2, b2)
			}
		})

		t.Run("same_template_one_word_changed_"+idxLabel, func(t *testing.T) {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			m1 := makeDynHTTPMock("blender", http.MethodPost, "llm.local", "/v1/describe", "application/json",
				`{"prompt":"Today is 2026-12-24 10:00:00. Write a short product description for the blender"}`,
				`{"product":"blender"}`, recAt)
			m2 := makeDynHTTPMock("toaster", http.MethodPost, "llm.local", "/v1/describe", "application/json",
				`{"prompt":"Today is 2026-12-24 10:00:01. Write a short product description for the toaster"}`,
				`{"product":"toaster"}`, recAt.Add(time.Second))
			mm := stageTextRankMM(t, "tc-oneword-"+idxLabel, []*models.Mock{m1, m2}, recAt, replayNow, incomplete)

			st1, b1 := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/describe", "application/json",
				`{"prompt":"Today is 2026-12-25 10:00:00. Write a short product description for the toaster"}`)
			if st1 != http.StatusOK || b1 != `{"product":"toaster"}` {
				t.Fatalf("call 1 (toaster): status=%d body=%q, want 200 toaster", st1, b1)
			}
			st2, b2 := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/describe", "application/json",
				`{"prompt":"Today is 2026-12-25 10:00:01. Write a short product description for the blender"}`)
			if st2 != http.StatusOK || b2 != `{"product":"blender"}` {
				t.Fatalf("call 2 (blender): status=%d body=%q, want 200 blender", st2, b2)
			}
		})

		t.Run("short_prompt_beats_2000_word_superset_"+idxLabel, func(t *testing.T) {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			shortWords := []string{"Today", "is", "Draft", "a", "deployment", "checklist", "for", "the", "Kubernetes", "cluster"}
			var longSB strings.Builder
			for i := 0; i < 2000; i++ {
				if i > 0 {
					longSB.WriteByte(' ')
				}
				if i%180 == 0 && i/180 < len(shortWords) {
					longSB.WriteString(shortWords[i/180])
				} else {
					fmt.Fprintf(&longSB, "archive%04d", i)
				}
			}
			mLong := makeDynHTTPMock("long-rec", http.MethodPost, "llm.local", "/v1/short", "application/json",
				fmt.Sprintf(`{"prompt":%q}`, longSB.String()),
				`{"answer":"long-2000"}`, recAt)
			mShort := makeDynHTTPMock("short-rec", http.MethodPost, "llm.local", "/v1/short", "application/json",
				`{"prompt":"Today is 2026-12-24 10:00:00. Draft a deployment checklist for the Kubernetes cluster."}`,
				`{"answer":"short-match"}`, recAt.Add(time.Second))
			mm := stageTextRankMM(t, "tc-short2000-"+idxLabel, []*models.Mock{mLong, mShort}, recAt, replayNow, incomplete)

			st, b := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/short", "application/json",
				`{"prompt":"Today is 2026-12-25 10:00:00. Draft a deployment checklist for the Kubernetes cluster."}`)
			if st != http.StatusOK || b != `{"answer":"short-match"}` {
				t.Fatalf("short vs 2000-word superset: status=%d body=%q, want 200 short-match", st, b)
			}
		})

		for _, bucketSize := range []int{17, 40, 70} {
			for _, withArray := range []bool{false, true} {
				if bucketSize != 70 && withArray {
					continue
				}
				pathKind := "fast_index"
				if withArray {
					pathKind = "dynamic_path"
				}
				name := fmt.Sprintf("bucket_%d_%s_%s", bucketSize, pathKind, idxLabel)
				t.Run(name, func(t *testing.T) {
					if !withArray {
						disableExactViewVerifyForSubtest(t)
					}
					core, _ := observer.New(zap.InfoLevel)
					h := httpint.New(zap.New(core))
					targetIdx := bucketSize - 2
					mocks := make([]*models.Mock, 0, bucketSize)
					adj := []string{"alpine", "nordic", "coastal", "desert", "valley", "harbor", "canyon", "meadow", "glacier", "tundra"}
					noun := []string{"turbine", "bridge", "beacon", "filter", "boiler", "sensor", "hopper", "gantry", "sluice", "dynamo"}
					makeBody := func(ts time.Time, idx int) string {
						topic := fmt.Sprintf("%s %s %s %s maintenance briefing",
							adj[idx%len(adj)], noun[(idx/len(adj))%len(noun)],
							adj[(idx*3+1)%len(adj)], noun[(idx*7+2)%len(noun)])
						a1 := byte('a' + (idx/26)%26)
						a2 := byte('a' + idx%26)
						uniqueWord1 := fmt.Sprintf("zone%c%c", a1, a2)
						uniqueWord2 := fmt.Sprintf("unit%c%c", a2, a1)
						prompt := fmt.Sprintf("Today is %s. Prepare a concise engineering briefing on %s %s %s.", ts.Format("2006-01-02 15:04:05"), topic, uniqueWord1, uniqueWord2)
						if withArray {
							return fmt.Sprintf(`{"tags":[],"prompt":%q}`, prompt)
						}
						return fmt.Sprintf(`{"prompt":%q}`, prompt)
					}
					for i := 0; i < bucketSize; i++ {
						ts := recAt.Add(time.Duration(i) * time.Second)
						mocks = append(mocks, makeDynHTTPMock(
							fmt.Sprintf("item-%d", i),
							http.MethodPost, "llm.local", "/v1/chat", "application/json",
							makeBody(ts, i),
							fmt.Sprintf(`{"idx":%d}`, i),
							ts,
						))
					}
					mm := stageTextRankMM(t, "tc-"+name, mocks, recAt, replayNow, incomplete)

					st, b := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/chat", "application/json",
						makeBody(replayNow, targetIdx))
					want := fmt.Sprintf(`{"idx":%d}`, targetIdx)
					if st != http.StatusOK || b != want {
						t.Fatalf("%s target=%d: status=%d body=%q, want 200 %s", name, targetIdx, st, b, want)
					}
				})
			}
		}
	}

	t.Run("case_insensitive_word_overlap", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("p1", http.MethodPost, "llm.local", "/v1/case", "application/json",
			`{"prompt":"Today is 2026-12-24 10:00:00. Summarize the quarterly revenue report for Europe."}`,
			`{"answer":"europe"}`, recAt)
		m2 := makeDynHTTPMock("p2", http.MethodPost, "llm.local", "/v1/case", "application/json",
			`{"prompt":"Today is 2026-12-24 10:00:01. Draft a deployment checklist for the Kubernetes cluster."}`,
			`{"answer":"k8s"}`, recAt.Add(time.Second))
		mm := stageTextRankMM(t, "tc-case", []*models.Mock{m1, m2}, recAt, replayNow, true)

		st, b := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/case", "application/json",
			`{"prompt":"TODAY IS 2026-12-25 10:00:00. DRAFT A DEPLOYMENT CHECKLIST FOR THE KUBERNETES CLUSTER."}`)
		if st != http.StatusOK || b != `{"answer":"k8s"}` {
			t.Fatalf("case-insensitive: status=%d body=%q, want 200 k8s", st, b)
		}
	})

	t.Run("plain_text_body_prompts_reversed", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("txt1", http.MethodPost, "llm.local", "/v1/plain", "text/plain",
			"On December 24, 2026 summarize the quarterly revenue report for Europe.",
			"europe-revenue", recAt)
		m2 := makeDynHTTPMock("txt2", http.MethodPost, "llm.local", "/v1/plain", "text/plain",
			"On December 24, 2026 draft a deployment checklist for the Kubernetes cluster.",
			"k8s-checklist", recAt.Add(time.Second))
		mm := stageTextRankMM(t, "tc-plain", []*models.Mock{m1, m2}, recAt, replayNow, false)

		st1, b1 := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/plain", "text/plain",
			"On December 25, 2026 draft a deployment checklist for the Kubernetes cluster.")
		if st1 != http.StatusOK || b1 != "k8s-checklist" {
			t.Fatalf("plain text call 1: status=%d body=%q, want 200 k8s-checklist", st1, b1)
		}
		st2, b2 := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/plain", "text/plain",
			"On December 25, 2026 summarize the quarterly revenue report for Europe.")
		if st2 != http.StatusOK || b2 != "europe-revenue" {
			t.Fatalf("plain text call 2: status=%d body=%q, want 200 europe-revenue", st2, b2)
		}
	})

	t.Run("short_prompt_beats_2000_word_superset_fast_index", func(t *testing.T) {
		disableExactViewVerifyForSubtest(t)
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		shortWords := []string{"Today", "is", "Draft", "a", "deployment", "checklist", "for", "the", "Kubernetes", "cluster"}
		var longSB strings.Builder
		for i := 0; i < 2000; i++ {
			if i > 0 {
				longSB.WriteByte(' ')
			}
			if i%180 == 0 && i/180 < len(shortWords) {
				longSB.WriteString(shortWords[i/180])
			} else {
				fmt.Fprintf(&longSB, "archive%04d", i)
			}
		}
		mocks := make([]*models.Mock, 0, 20)
		mocks = append(mocks, makeDynHTTPMock("long-rec", http.MethodPost, "llm.local", "/v1/short20", "application/json",
			fmt.Sprintf(`{"prompt":%q}`, longSB.String()),
			`{"answer":"long-2000"}`, recAt))
		for i := 1; i < 19; i++ {
			ts := recAt.Add(time.Duration(i) * time.Second)
			a1 := byte('a' + i%26)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("filler-%d", i), http.MethodPost, "llm.local", "/v1/short20", "application/json",
				fmt.Sprintf(`{"prompt":"Today is %s. Inspect bridge%c cable%c tension%c readings."}`, ts.Format("2006-01-02 15:04:05"), a1, a1, a1),
				fmt.Sprintf(`{"answer":"filler-%d"}`, i), ts))
		}
		mocks = append(mocks, makeDynHTTPMock("short-rec", http.MethodPost, "llm.local", "/v1/short20", "application/json",
			`{"prompt":"Today is 2026-12-24 10:00:19. Draft a deployment checklist for the Kubernetes cluster."}`,
			`{"answer":"short-match"}`, recAt.Add(19*time.Second)))
		mm := stageTextRankMM(t, "tc-short20", mocks, recAt, replayNow, true)

		st, b := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/short20", "application/json",
			`{"prompt":"Today is 2026-12-25 10:00:00. Draft a deployment checklist for the Kubernetes cluster."}`)
		if st != http.StatusOK || b != `{"answer":"short-match"}` {
			t.Fatalf("short vs 2000-word fast-index: status=%d body=%q, want 200 short-match", st, b)
		}
	})

	t.Run("plain_text_no_content_type_and_multipart_reversed", func(t *testing.T) {
		// Single-line plain text with empty Content-Type (no \n, not text/*).
		core1, _ := observer.New(zap.InfoLevel)
		h1 := httpint.New(zap.New(core1))
		p1 := makeDynHTTPMock("noct-1", http.MethodPost, "llm.local", "/v1/raw", "",
			"On December 24, 2026 summarize the quarterly revenue report for Europe.",
			"europe", recAt)
		p2 := makeDynHTTPMock("noct-2", http.MethodPost, "llm.local", "/v1/raw", "",
			"On December 24, 2026 draft a deployment checklist for the Kubernetes cluster.",
			"k8s", recAt.Add(time.Second))
		mm1 := stageTextRankMM(t, "tc-noct", []*models.Mock{p1, p2}, recAt, replayNow, false)
		st1, b1 := sendTextRankHTTP(t, h1, mm1, http.MethodPost, "llm.local", "/v1/raw", "",
			"On December 25, 2026 draft a deployment checklist for the Kubernetes cluster.")
		if st1 != http.StatusOK || b1 != "k8s" {
			t.Fatalf("empty Content-Type reversed: status=%d body=%q, want 200 k8s", st1, b1)
		}

		// Multipart form-data with multi-word text part reversed.
		core2, _ := observer.New(zap.InfoLevel)
		h2 := httpint.New(zap.New(core2))
		mpCT := "multipart/form-data; boundary=BOUND123"
		mpBody := func(prompt string) string {
			return "--BOUND123\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\n" + prompt + "\r\n--BOUND123--\r\n"
		}
		mp1 := makeDynHTTPMock("mp-1", http.MethodPost, "llm.local", "/v1/mp", mpCT,
			mpBody("Today is 2026-12-24 10:00:00. Summarize the quarterly revenue report for Europe."),
			"mp-europe", recAt)
		mp2 := makeDynHTTPMock("mp-2", http.MethodPost, "llm.local", "/v1/mp", mpCT,
			mpBody("Today is 2026-12-24 10:00:01. Draft a deployment checklist for the Kubernetes cluster."),
			"mp-k8s", recAt.Add(time.Second))
		mm2 := stageTextRankMM(t, "tc-mp", []*models.Mock{mp1, mp2}, recAt, replayNow, true)
		st2, b2 := sendTextRankHTTP(t, h2, mm2, http.MethodPost, "llm.local", "/v1/mp", mpCT,
			mpBody("Today is 2026-12-25 10:00:00. Draft a deployment checklist for the Kubernetes cluster."))
		if st2 != http.StatusOK || b2 != "mp-k8s" {
			t.Fatalf("multipart reversed: status=%d body=%q, want 200 mp-k8s", st2, b2)
		}
	})

	t.Run("llm_70_prompts_behind_1200_word_system_prompt", func(t *testing.T) {
		disableExactViewVerifyForSubtest(t)
		var sysSB strings.Builder
		for i := 0; i < 1200; i++ {
			if i > 0 {
				sysSB.WriteByte(' ')
			}
			fmt.Fprintf(&sysSB, "policyword%c%c", byte('a'+(i/26)%26), byte('a'+i%26))
		}
		sysPrompt := sysSB.String()
		for _, incomplete := range []bool{false, true} {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			mocks := make([]*models.Mock, 0, 70)
			makeChat := func(ts time.Time, idx int) string {
				a1 := byte('a' + (idx/26)%26)
				a2 := byte('a' + idx%26)
				userPrompt := fmt.Sprintf("Today is %s. Prepare a concise engineering briefing on site%c%c reactor%c%c valves.",
					ts.Format("2006-01-02 15:04:05"), a1, a2, a2, a1)
				return fmt.Sprintf(`{"system":%q,"prompt":%q}`, sysPrompt, userPrompt)
			}
			for i := 0; i < 70; i++ {
				ts := recAt.Add(time.Duration(i) * time.Second)
				mocks = append(mocks, makeDynHTTPMock(
					fmt.Sprintf("syschat-%d", i),
					http.MethodPost, "llm.local", "/v1/completions", "application/json",
					makeChat(ts, i),
					fmt.Sprintf(`{"idx":%d}`, i),
					ts,
				))
			}
			mm := stageTextRankMM(t, fmt.Sprintf("tc-sys70-%v", incomplete), mocks, recAt, replayNow, incomplete)
			st, b := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/completions", "application/json",
				makeChat(replayNow, 68))
			if st != http.StatusOK || b != `{"idx":68}` {
				t.Fatalf("70 prompts behind 1200-word system (incomplete=%v): status=%d body=%q, want 200 idx=68", incomplete, st, b)
			}
		}
	})

	t.Run("bracketed_log_dates_excluded_from_overlap", func(t *testing.T) {
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("log-1", http.MethodPost, "llm.local", "/v1/log", "application/json",
			`{"prompt":"[2026-12-24 10:00:00] Write a short product description for the blender"}`,
			`{"product":"blender"}`, recAt)
		m2 := makeDynHTTPMock("log-2", http.MethodPost, "llm.local", "/v1/log", "application/json",
			`{"prompt":"[2026-12-24 10:00:01] Write a short product description for the toaster"}`,
			`{"product":"toaster"}`, recAt.Add(time.Second))
		mm := stageTextRankMM(t, "tc-bracket-log", []*models.Mock{m1, m2}, recAt, replayNow, true)
		st, b := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/log", "application/json",
			`{"prompt":"[2026-12-25 10:00:00] Write a short product description for the toaster"}`)
		if st != http.StatusOK || b != `{"product":"toaster"}` {
			t.Fatalf("bracketed log date: status=%d body=%q, want 200 toaster", st, b)
		}
	})
}

func TestStrictHTTP_BulkNewProseWrites200And2000(t *testing.T) {
	disableExactViewVerifyForSubtest(t)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	englishVocab := []string{
		"the", "and", "for", "with", "from", "into", "over", "under", "after", "before",
		"harbor", "vessel", "cargo", "manifest", "weather", "channel", "beacon", "anchorage",
		"dispatch", "schedule", "terminal", "customs", "freight", "container", "crane", "berth",
		"captain", "crew", "engine", "turbine", "fuel", "ballast", "compass", "radar",
		"voyage", "route", "coastal", "tide", "current", "wind", "gust", "visibility",
		"inspection", "clearance", "loading", "unloading", "warehouse", "dockyard", "pilot", "tugboat",
		"ledger", "invoice", "tariff", "broker", "supplier", "carrier", "transit", "delivery",
	}
	loremVocab := []string{
		"lorem", "ipsum", "dolor", "sit", "amet", "consectetur", "adipiscing", "elit",
		"sed", "do", "eiusmod", "tempor", "incididunt", "ut", "labore", "et",
		"dolore", "magna", "aliqua", "enim", "ad", "minim", "veniam", "quis",
		"nostrud", "exercitation", "ullamco", "laboris", "nisi", "aliquip", "commodo", "consequat",
	}
	names := []string{
		"Alice", "Bruno", "Clara", "David", "Elena", "Felix", "Grace", "Henry",
		"Irene", "Jonas", "Klara", "Lucas", "Maren", "Nadia", "Oscar", "Petra",
	}
	cities := []string{
		"Oslo", "Bergen", "Hamburg", "Bremen", "Ghent", "Antwerp", "Bilbao", "Porto",
		"Genoa", "Trieste", "Gdansk", "Tallinn", "Malmo", "Aarhus", "Cork", "Bristol",
	}

	makeRandom := func(prefix string, idx int, words int) string {
		var sb strings.Builder
		for w := 0; w < words; w++ {
			if w > 0 {
				sb.WriteByte(' ')
			}
			v := (idx*131 + w*17) % 10000
			c1 := byte('a' + (v/676)%26)
			c2 := byte('a' + (v/26)%26)
			c3 := byte('a' + v%26)
			fmt.Fprintf(&sb, "%s%c%c%c", prefix, c1, c2, c3)
		}
		return sb.String()
	}
	makeVocab := func(vocab []string, seedOffset, idx, words int) string {
		var sb strings.Builder
		state := uint64(idx*2654435761 + seedOffset*1013904223 + 17)
		for w := 0; w < words; w++ {
			if w > 0 {
				sb.WriteByte(' ')
			}
			state = state*6364136223846793005 + 1442695040888963407
			sb.WriteString(vocab[int((state>>33)%uint64(len(vocab)))])
		}
		return sb.String()
	}
	makeOrderMail := func(orderBase, idx int) string {
		return fmt.Sprintf(
			"Shipment notice for customer %s in %s regarding order %d scheduled via regional depot with standard tracking confirmation.",
			names[(idx+orderBase)%len(names)],
			cities[(idx*3+orderBase)%len(cities)],
			orderBase+idx,
		)
	}

	shapes := []struct {
		name  string
		rec   func(i int) string
		live  func(i int) string
		count []int
	}{
		{
			name:  "random_letters",
			rec:   func(i int) string { return makeRandom("rec", i, 40) },
			live:  func(i int) string { return makeRandom("live", i, 40) },
			count: []int{200, 2000},
		},
		{
			name:  "real_english",
			rec:   func(i int) string { return makeVocab(englishVocab, 1, i, 40) },
			live:  func(i int) string { return makeVocab(englishVocab, 97, i, 40) },
			count: []int{200, 2000},
		},
		{
			name:  "lorem_ipsum",
			rec:   func(i int) string { return makeVocab(loremVocab, 3, i, 40) },
			live:  func(i int) string { return makeVocab(loremVocab, 193, i, 40) },
			count: []int{200, 2000},
		},
		{
			name:  "one_template_mails",
			rec:   func(i int) string { return makeOrderMail(10000, i) },
			live:  func(i int) string { return makeOrderMail(50000, i) },
			count: []int{200, 2000},
		},
	}

	for _, sh := range shapes {
		for _, count := range sh.count {
			t.Run(fmt.Sprintf("%s_%d", sh.name, count), func(t *testing.T) {
				core, _ := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				mocks := make([]*models.Mock, 0, count)
				for i := 0; i < count; i++ {
					ts := recAt.Add(time.Duration(i) * time.Millisecond)
					mocks = append(mocks, makeDynHTTPMock(
						fmt.Sprintf("note-%d", i),
						http.MethodPost, "notes.local", "/v1/notes", "application/json",
						fmt.Sprintf(`{"note":%q}`, sh.rec(i)),
						fmt.Sprintf(`{"saved":%d}`, i),
						ts,
					))
				}
				mm := stageTextRankMM(t, fmt.Sprintf("tc-bulk-%s-%d", sh.name, count), mocks, recAt, replayNow, false)

				seen := make(map[string]bool, count)
				start := time.Now()
				for i := 0; i < count; i++ {
					st, body := sendTextRankHTTP(t, h, mm, http.MethodPost, "notes.local", "/v1/notes", "application/json",
						fmt.Sprintf(`{"note":%q}`, sh.live(i)))
					if st != http.StatusOK {
						t.Fatalf("%s bulk write %d/%d refused: status=%d", sh.name, i, count, st)
					}
					if seen[body] {
						t.Fatalf("%s bulk write %d/%d duplicated response %q", sh.name, i, count, body)
					}
					seen[body] = true
				}
				t.Logf("bulk %s %d writes: 0 refused, 0 duplicate in %v", sh.name, count, time.Since(start))
			})
		}
	}
}

func TestStrictHTTP_TextRankShortPromptBeatsLongerSupersetsInFastIndex(t *testing.T) {
	disableExactViewVerifyForSubtest(t)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	// Build 19 long (100-word) supersets containing every non-date word of the
	// short live prompt, plus 1 concise recording at position 19 whose only
	// difference is an embedded date (VerdictUnclear). Because bucket text
	// lengths vary and every live word is ubiquitous across all 20 recordings
	// (maxTextWordHits == 0, liveHadUbiqTextWord == true), the fast index must
	// not stop on the first superset at pos 0.
	baseWords := "Today is summarize quarterly revenue forecast margin report"
	var padParts []string
	for w := 0; w < 90; w++ {
		padParts = append(padParts, fmt.Sprintf("context%03d", w))
	}
	longPad := strings.Join(padParts, " ")

	for _, incomplete := range []bool{false, true} {
		t.Run(fmt.Sprintf("incomplete_%v", incomplete), func(t *testing.T) {
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			mocks := make([]*models.Mock, 0, 20)
			for i := 0; i < 19; i++ {
				ts := recAt.Add(time.Duration(i) * time.Millisecond)
				recText := fmt.Sprintf("%s %s extra%02d", baseWords, longPad, i)
				mocks = append(mocks, makeDynHTTPMock(
					fmt.Sprintf("superset-%02d", i),
					http.MethodPost, "llm.local", "/v1/chat", "application/json",
					fmt.Sprintf(`{"prompt":%q}`, recText),
					fmt.Sprintf(`{"answer":"superset-%02d"}`, i),
					ts,
				))
			}
			mocks = append(mocks, makeDynHTTPMock(
				"short-target",
				http.MethodPost, "llm.local", "/v1/chat", "application/json",
				`{"prompt":"Today is 2026-12-24 10:00:00. Summarize quarterly revenue forecast margin report."}`,
				`{"answer":"short-target"}`,
				recAt.Add(19*time.Millisecond),
			))
			mm := stageTextRankMM(t, fmt.Sprintf("tc-b4-short-%v", incomplete), mocks, recAt, replayNow, incomplete)

			st, body := sendTextRankHTTP(t, h, mm, http.MethodPost, "llm.local", "/v1/chat", "application/json",
				`{"prompt":"Today is 2026-12-25 10:00:00. Summarize quarterly revenue forecast margin report."}`)
			if st != http.StatusOK || body != `{"answer":"short-target"}` {
				t.Fatalf("incomplete=%v: status=%d body=%q, want 200 short-target", incomplete, st, body)
			}
		})
	}
}
