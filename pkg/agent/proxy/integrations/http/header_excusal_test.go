package http

import (
	"bufio"
	"context"
	"errors"
	"io"
	nethttp "net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

// stubOutgoingHeaderExcusalMatcher implements both envrewrite.RequestMatcher
// and envrewrite.OutgoingHeaderMatcher to test HTTP/1 outgoing header wiring
// and winning-mock-only AnswerHeaderExcused reporting without enterprise policy.
// It deliberately performs NO protect-list check so tests verify OSS
// envrewrite.MatchOutgoingHeader enforces models.IsProtectedHeader itself.
type stubOutgoingHeaderExcusalMatcher struct {
	stubEnvReqMatcher
}

func (stubOutgoingHeaderExcusalMatcher) MatchOutgoingHeader(headerName, recordedVal, liveVal string, inRec, inLive bool, mockMetadata map[string]string, rewrites []models.EnvRewrite) (envrewrite.HeaderExcusal, bool) {
	lh := strings.ToLower(headerName)
	// pod_identity_value: value substitution (both env and pod kinds).
	if inRec && inLive && recordedVal != liveVal {
		for _, rw := range rewrites {
			if rw.Recorded == recordedVal && rw.Replayed == liveVal {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "pod_identity_value",
					Reason: "substituted by " + rw.Key,
				}, true
			}
		}
	}
	// pod_identity_value emptied OR env_name_key recorded-only with mockMetadata.
	if inRec && !inLive {
		for _, rw := range rewrites {
			if rw.Recorded == recordedVal && rw.Replayed == "" {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "pod_identity_value",
					Reason: "recorded value emptied on replay (" + rw.Key + ")",
				}, true
			}
		}
		if mockMetadata["env_header_key"] == lh {
			return envrewrite.HeaderExcusal{
				Header: lh,
				Rule:   "env_name_key",
				Reason: "recorded-only header matched mock metadata env key",
			}, true
		}
	}
	// env_name_key: replay-only (!inRec && inLive), env kind only (never pod kind).
	if !inRec && inLive {
		for _, rw := range rewrites {
			if (rw.Kind == "" || rw.Kind == models.EnvRewriteKindEnv) && strings.EqualFold("x-"+strings.ReplaceAll(rw.Key, "_", "-"), lh) {
				return envrewrite.HeaderExcusal{
					Header: lh,
					Rule:   "env_name_key",
					Reason: "replay-only header matched env key " + rw.Key,
				}, true
			}
		}
	}
	return envrewrite.HeaderExcusal{}, false
}

// serveReportedWithRewrites is serveReportedWith attaching rewrites to ctx.
func serveReportedWithRewrites(t *testing.T, h *HTTP, db *mockMemDb, opts models.OutgoingOptions, rewrites []models.EnvRewrite, raw string) servedCall {
	t.Helper()
	var mu sync.Mutex
	var reports []*models.MockMismatchReport
	app, proxy := tcpPair(t)
	done := runDecode(t, proxy, func(ctx context.Context) error {
		ctx = models.WithEnvRewrites(ctx, rewrites)
		ctx = models.WithMockMismatchReporter(ctx, func(err error) {
			var withReport interface {
				MismatchReport() *models.MockMismatchReport
			}
			if errors.As(err, &withReport) {
				mu.Lock()
				reports = append(reports, withReport.MismatchReport())
				mu.Unlock()
			}
		})
		return h.decodeHTTP(ctx, []byte(raw), proxy, &models.ConditionalDstCfg{Addr: "127.0.0.1:1"}, db, opts)
	})
	_ = app.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatalf("the app got no answer: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("decodeHTTP did not return once the app closed its connection")
	}
	mu.Lock()
	defer mu.Unlock()
	return servedCall{status: resp.StatusCode, body: string(body), reports: slices.Clone(reports)}
}

func headerExcusedAnswers(c servedCall) []*models.MockMismatchReport {
	var out []*models.MockMismatchReport
	for _, r := range c.reports {
		if r.Answer == models.AnswerHeaderExcused {
			out = append(out, r)
		}
	}
	return out
}

// TestHTTP_WinningMockHeaderExcusalTrail_BothModes verifies pod_identity_value
// and env_name_key header excusal and winning-mock-only AnswerHeaderExcused
// reporting in both KEPLOY_PROVEN unset and KEPLOY_PROVEN=1:
//   - Winning mock excused by pod_identity_value / env_name_key emits EXACTLY 1
//     AnswerHeaderExcused report naming the header, rule, and reason, with zero
//     header values.
//   - Rejected candidate mock whose headers were excused (but failed on body/path)
//     emits ZERO AnswerHeaderExcused reports (both when another mock wins cleanly
//     and when the call misses).
func TestHTTP_WinningMockHeaderExcusalTrail_BothModes(t *testing.T) {
	envrewrite.Register(stubOutgoingHeaderExcusalMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "POD_NAME", Recorded: "secret-pod-prod-99", Replayed: "secret-pod-replay-77", Kind: models.EnvRewriteKindPod},
		{Key: "APP_HINT", Recorded: "secret-hint-prod", Replayed: "", Kind: models.EnvRewriteKindEnv},
		{Key: "ROUTING_CELL", Recorded: "cell-prod", Replayed: "cell-replay", Kind: models.EnvRewriteKindEnv},
	}

	for _, proven := range []bool{false, true} {
		mode := "proven_off"
		if proven {
			mode = "proven_on"
		}
		t.Run(mode, func(t *testing.T) {
			setProven(t, proven)

			t.Run("winning_mock_emits_single_audit_without_values", func(t *testing.T) {
				h := newHTTP()
				recRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: secret-pod-prod-99\r\n" +
					"X-App-Hint: secret-hint-prod\r\n" +
					"X-Meta-Flag: secret-meta-val\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"1"}`
				winMock := recordedAs(t, h, "mock-win", 1, recRaw, jsonAnswer(200, `{"ok":"win"}`), nil)
				winMock.Spec.Metadata = map[string]string{"env_header_key": "x-meta-flag"}

				// Also put an earlier rejected candidate whose headers are excused
				// but whose body differs so it cannot win.
				rejRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-App-Hint: secret-hint-prod\r\n" +
					"Content-Length: 17\r\n\r\n" +
					`{"order":"other"}`
				rejMock := recordedAs(t, h, "mock-rejected", 1, rejRaw, jsonAnswer(200, `{"ok":"rej"}`), nil)

				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rejMock, winMock}}

				liveRaw := "POST /v1/orders HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-Pod-Name: secret-pod-replay-77\r\n" +
					"X-Routing-Cell: cell-replay\r\n" +
					"Content-Length: 13\r\n\r\n" +
					`{"order":"1"}`

				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 200 || got.body != `{"ok":"win"}` {
					t.Fatalf("got status=%d body=%q, want 200 win", got.status, got.body)
				}
				ans := headerExcusedAnswers(got)
				if len(ans) != 1 {
					t.Fatalf("got %d AnswerHeaderExcused reports (%+v), want exactly 1", len(ans), ans)
				}
				r := ans[0]
				if r.ClosestMock != "mock-win" {
					t.Fatalf("ClosestMock = %q, want mock-win", r.ClosestMock)
				}
				// Zero header values may ever appear in Diff, Differs, or FieldReasons.
				for _, secret := range []string{"secret-pod-prod-99", "secret-pod-replay-77", "secret-hint-prod", "secret-meta-val", "cell-replay"} {
					if strings.Contains(r.Diff, secret) {
						t.Fatalf("header value %q leaked into Diff: %q", secret, r.Diff)
					}
					for _, fr := range r.FieldReasons {
						if strings.Contains(fr.Why, secret) || strings.Contains(fr.Field, secret) {
							t.Fatalf("header value %q leaked into FieldReason: %+v", secret, fr)
						}
					}
				}
				// Both proven_off and proven_on run strict matching (ExactMatching=true)
				// and report all four excused headers without leaking values.
				wantDiffers := []string{"header.x-app-hint", "header.x-meta-flag", "header.x-pod-name", "header.x-routing-cell"}
				if !slices.Equal(r.Differs, wantDiffers) {
					t.Fatalf("%s Differs = %v, want %v", mode, r.Differs, wantDiffers)
				}
			})

			t.Run("rejected_candidate_emits_zero_excusals_when_clean_mock_wins", func(t *testing.T) {
				h := newHTTP()
				rejRaw := "POST /v1/items HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-App-Hint: secret-hint-prod\r\n" +
					"Content-Length: 12\r\n\r\n" +
					`{"item":"A"}`
				rejMock := recordedAs(t, h, "mock-rejected", 1, rejRaw, jsonAnswer(200, `{"ok":"rej"}`), nil)

				cleanRaw := "POST /v1/items HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 12\r\n\r\n" +
					`{"item":"B"}`
				cleanMock := recordedAs(t, h, "mock-clean", 1, cleanRaw, jsonAnswer(200, `{"ok":"clean"}`), nil)

				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rejMock, cleanMock}}
				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, cleanRaw)
				if got.status != 200 || got.body != `{"ok":"clean"}` {
					t.Fatalf("got status=%d body=%q, want 200 clean", got.status, got.body)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("rejected candidate emitted spurious AnswerHeaderExcused reports: %+v", ans)
				}
			})

			t.Run("rejected_candidate_emits_zero_excusals_on_miss", func(t *testing.T) {
				h := newHTTP()
				rejRaw := "POST /v1/other HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"X-App-Hint: secret-hint-prod\r\n" +
					"Content-Length: 12\r\n\r\n" +
					`{"item":"A"}`
				rejMock := recordedAs(t, h, "mock-other-path", 1, rejRaw, jsonAnswer(200, `{"ok":"rej"}`), nil)

				liveRaw := "POST /v1/unmatched HTTP/1.1\r\n" +
					"Host: orders.local\r\n" +
					"Content-Type: application/json\r\n" +
					"Content-Length: 12\r\n\r\n" +
					`{"item":"B"}`

				db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rejMock}}
				got := serveReportedWithRewrites(t, h, db, models.OutgoingOptions{}, rewrites, liveRaw)
				if got.status != 502 {
					t.Fatalf("expected 502 miss, got status=%d body=%q", got.status, got.body)
				}
				if ans := headerExcusedAnswers(got); len(ans) != 0 {
					t.Fatalf("miss emitted spurious AnswerHeaderExcused reports: %+v", ans)
				}
			})
		})
	}
}

// TestStrictHeaderDiffs_ReplayOnlyAndGuardedPatterns verifies KEPLOY_PROVEN=1
// invariants on strictKnown.headerDiffs:
//   - !inRec (live-only header) is excused ONLY when OutgoingHeaderMatcher excuses
//     it (env_name_key), and refused otherwise (including with legacy RequestMatcher).
//   - Guarded regex noise patterns (headerPats) are NEVER bypassed by
//     absentOK or MatchOutgoingHeader for !inLive, !inRec, or value diffs.
func TestStrictHeaderDiffs_ReplayOnlyAndGuardedPatterns(t *testing.T) {
	setProven(t, true)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })

	rewrites := []models.EnvRewrite{
		{Key: "ROUTING_CELL", Recorded: "cell-prod", Replayed: "cell-replay", Kind: models.EnvRewriteKindEnv},
		{Key: "POD_NAME", Recorded: "pod-prod", Replayed: "pod-replay", Kind: models.EnvRewriteKindPod},
		{Key: "APP_HINT", Recorded: "hint-prod", Replayed: "", Kind: models.EnvRewriteKindEnv},
	}
	ctx := models.WithEnvRewrites(context.Background(), rewrites)
	h := newHTTP()
	mock := &models.Mock{Name: "mock-strict-hdr", Spec: models.MockSpec{Metadata: map[string]string{"env_header_key": "x-meta-flag"}}}

	// 1. With OutgoingHeaderMatcher: !inRec excused for env_name_key header, refused for unrelated live-only header.
	envrewrite.Register(stubOutgoingHeaderExcusalMatcher{}, nil)
	kOpen := newStrictKnown(mock, h.newStrictNoise(nil, nil, nil), nil)
	kOpen.envCtx = ctx

	diffs, excusals := kOpen.headerDiffsWithExcusals(
		map[string]string{"X-Stay": "ok"},
		nethttp.Header{"X-Stay": {"ok"}, "X-Routing-Cell": {"cell-replay"}},
		nil,
		nil,
	)
	if len(diffs) != 0 || len(excusals) != 1 || excusals[0].Header != "x-routing-cell" || excusals[0].Rule != "env_name_key" {
		t.Fatalf("!inRec env_name_key excused case: diffs=%+v excusals=%+v", diffs, excusals)
	}

	// Under the shared header rule, an extra live-only non-meaning header
	// ranks instead of refusing (with zero excusals), while an extra live-only
	// request-meaning header (X-Amz-Target) refuses with zero excusals.
	diffs, excusals = kOpen.headerDiffsWithExcusals(
		map[string]string{"X-Stay": "ok"},
		nethttp.Header{"X-Stay": {"ok"}, "X-Unexpected": {"extra"}},
		nil,
		nil,
	)
	if len(diffs) != 0 || len(excusals) != 0 {
		t.Fatalf("!inRec non-meaning live-only case: diffs=%+v excusals=%+v, want empty", diffs, excusals)
	}

	diffs, excusals = kOpen.headerDiffsWithExcusals(
		map[string]string{"X-Stay": "ok"},
		nethttp.Header{"X-Stay": {"ok"}, "X-Amz-Target": {"Orders.Create"}},
		nil,
		nil,
	)
	if len(diffs) != 1 || diffs[0].diff.Path != "header.x-amz-target" || len(excusals) != 0 {
		t.Fatalf("!inRec request-meaning live-only case: diffs=%+v excusals=%+v", diffs, excusals)
	}

	// 2. With legacy RequestMatcher only (no OutgoingHeaderMatcher): !inRec is
	// NEVER excused (zero excusals for non-meaning, refusal for request-meaning).
	envrewrite.Register(stubEnvReqMatcher{}, nil)
	diffs, excusals = kOpen.headerDiffsWithExcusals(
		map[string]string{"X-Stay": "ok"},
		nethttp.Header{"X-Stay": {"ok"}, "X-Routing-Cell": {"cell-replay"}},
		nil,
		nil,
	)
	if len(diffs) != 0 || len(excusals) != 0 {
		t.Fatalf("!inRec non-meaning with legacy matcher only must produce zero excusals: diffs=%+v excusals=%+v", diffs, excusals)
	}
	diffs, excusals = kOpen.headerDiffsWithExcusals(
		map[string]string{"X-Stay": "ok"},
		nethttp.Header{"X-Stay": {"ok"}, "X-Amz-Target": {"Orders.Create"}},
		nil,
		nil,
	)
	if len(diffs) != 1 || diffs[0].diff.Path != "header.x-amz-target" || len(excusals) != 0 {
		t.Fatalf("!inRec request-meaning with legacy matcher only must refuse: diffs=%+v excusals=%+v", diffs, excusals)
	}

	// 3. Guarded headerPats is NEVER bypassed by MatchOutgoingHeader (!inLive, !inRec, rv != lv).
	envrewrite.Register(stubOutgoingHeaderExcusalMatcher{}, nil)
	nGuard := h.newStrictNoise(map[string][]string{
		"X-App-Hint":     {"^hint-prod$"},
		"X-Routing-Cell": {"^cell-prod$"},
		"X-Pod-Name":     {"^pod-prod$"},
	}, nil, nil)
	kGuard := newStrictKnown(mock, nGuard, nil)
	kGuard.envCtx = ctx

	if diffs, exc := kGuard.headerDiffsWithExcusals(map[string]string{"X-App-Hint": "hint-prod"}, nethttp.Header{}, nil, nil); len(diffs) == 0 || len(exc) != 0 {
		t.Fatalf("guarded !inLive was wrongly bypassed: diffs=%+v exc=%+v", diffs, exc)
	}
	if diffs, exc := kGuard.headerDiffsWithExcusals(map[string]string{}, nethttp.Header{"X-Routing-Cell": {"cell-replay"}}, nil, nil); len(diffs) == 0 || len(exc) != 0 {
		t.Fatalf("guarded !inRec was wrongly bypassed: diffs=%+v exc=%+v", diffs, exc)
	}
	if diffs, exc := kGuard.headerDiffsWithExcusals(map[string]string{"X-Pod-Name": "pod-prod"}, nethttp.Header{"X-Pod-Name": {"pod-replay"}}, nil, nil); len(diffs) == 0 || len(exc) != 0 {
		t.Fatalf("guarded value diff was wrongly bypassed: diffs=%+v exc=%+v", diffs, exc)
	}
}

// TestStrictHeaderDiffs_GuardedPatternBlocksAbsentOKInBothModes pins that an
// explicit keploy.yml headerPats regex guard is NEVER overridden by absentOK
// (agent_headers) when the live header is absent, in both KEPLOY_PROVEN modes.
func TestStrictHeaderDiffs_GuardedPatternBlocksAbsentOKInBothModes(t *testing.T) {
	for _, proven := range []bool{false, true} {
		mode := "proven_off"
		if proven {
			mode = "proven_on"
		}
		t.Run(mode, func(t *testing.T) {
			setProven(t, proven)
			h := newHTTP()
			nGuard := h.newStrictNoise(map[string][]string{
				"X-Agent-Prop": {"^prop-val-1$"},
			}, nil, nil)
			mock := &models.Mock{
				Name: "mock-guarded-absent",
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Header: map[string]string{
							"X-Agent-Prop": "prop-val-1",
							"X-Agent-Open": "open-val-1",
						},
					},
				},
			}
			kGuard := newStrictKnown(mock, nGuard, nil)
			absentOK := func(key, recVal string) bool {
				return (key == "x-agent-prop" && recVal == "prop-val-1") ||
					(key == "x-agent-open" && recVal == "open-val-1")
			}

			// Guarded X-Agent-Prop absent live MUST fail even though absentOK allows it,
			// while unguarded X-Agent-Open IS excused by absentOK.
			diffs, exc := kGuard.headerDiffsWithExcusals(
				map[string]string{"X-Agent-Prop": "prop-val-1", "X-Agent-Open": "open-val-1"},
				nethttp.Header{},
				nil,
				absentOK,
			)
			if len(diffs) != 1 || diffs[0].diff.Path != "header.x-agent-prop" || len(exc) != 0 {
				t.Fatalf("expected guarded absent header to fail and unguarded to pass: diffs=%+v exc=%+v", diffs, exc)
			}

			// Audit trail helper must also skip guarded headerPats entries.
			trail := excusedAbsentHeadersForStrict(mock, nethttp.Header{}, nGuard.header, nGuard.headerPats, absentOK)
			if !slices.Equal(trail, []string{"x-agent-open"}) {
				t.Fatalf("excusedAbsentHeadersForStrict = %v, want [x-agent-open]", trail)
			}

			// Positive control: without headerPats guard, absentOK excuses X-Agent-Prop.
			kOpen := newStrictKnown(mock, h.newStrictNoise(nil, nil, nil), nil)
			if diffsOpen, _ := kOpen.headerDiffsWithExcusals(
				map[string]string{"X-Agent-Prop": "prop-val-1"},
				nethttp.Header{},
				nil,
				absentOK,
			); len(diffsOpen) != 0 {
				t.Fatalf("positive control unguarded absent header got unexpected diffs: %+v", diffsOpen)
			}
		})
	}
}
