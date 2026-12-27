package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func sendStartHerdHTTPWithErr(
	t *testing.T,
	h integrations.Integrations,
	db integrations.MockMemDb,
	method, rawURL, dstAddr, body string,
	extraHeaders map[string]string,
) (int, string, string, error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(15 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "sh-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "sh-d")

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: dstAddr}, db, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = io.NopCloser(strings.NewReader(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		_ = clientConn.Close()
		mockErr := <-done
		return 0, "", err.Error(), mockErr
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	mockErr := <-done
	return resp.StatusCode, resp.Header.Get("X-Mock-Name"), string(respBody), mockErr
}

func sendStartHerdHTTP(
	t *testing.T,
	h integrations.Integrations,
	db integrations.MockMemDb,
	method, rawURL, dstAddr, body string,
	extraHeaders map[string]string,
) (int, string, string) {
	t.Helper()
	st, mn, bodyOut, _ := sendStartHerdHTTPWithErr(t, h, db, method, rawURL, dstAddr, body, extraHeaders)
	return st, mn, bodyOut
}

func makeStartHerdHTTPMock(name, method, rawURL, host, reqBody, respBody string, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"lifetime": "session",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Body:   reqBody,
				Header: map[string]string{
					"Host":   host,
					"Accept": "application/json",
				},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: http.StatusOK,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
					"X-Mock-Name":    name,
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
			Consume:         models.ConsumeReuse,
		},
	}
	return m
}

// TestHTTPStartHerdMiss_CoalescingAndSafety proves HTTP/1.1 start-herd miss
// wiring on 7d56bfc82d satisfies all LATER-5 requirements:
//   - 200 concurrent identical unrecorded calls outside a test run ~1 probe
//     (not 200) and all receive clean miss (502) without scanning the pool 200x.
//   - Distinct CallShapes (different path, host, header, body, query) never
//     share misses across each other.
//   - Late staging / pool update invalidates cached miss immediately so the
//     newly staged recording answers on the very next call.
//   - Inside an open test, misses are NEVER shared across callers.
//   - Recorded response delay is NEVER held inside the RunStartHerdMiss probe.
func TestHTTPStartHerdMiss_CoalescingAndSafety(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetURLRedaction(nil)
	})

	t.Run("200_equal_cold_miss_coalesces_to_one_probe", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		mocks := make([]*models.Mock, 0, 128)
		poolNames := make([]string, 0, 128)
		for i := 0; i < 128; i++ {
			nm := fmt.Sprintf("rec-%03d", i)
			mocks = append(mocks, makeStartHerdHTTPMock(nm, http.MethodGet, fmt.Sprintf("http://herd.internal/recorded/%d", i), "herd.internal", "", `{"ok":true}`, base.Add(time.Duration(i+1)*time.Millisecond)))
			poolNames = append(poolNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)
		h := httpparser.New(zap.NewNop())

		const callers = 200
		p0 := httpparser.HTTPStartHerdProbeCount()
		start := make(chan struct{})
		var (
			wg     sync.WaitGroup
			misses atomic.Int64
			other  atomic.Int64
		)
		for g := 0; g < callers; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, _, _ := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://herd.internal/never-recorded/health", "herd.internal:80", "", nil)
				if st == http.StatusBadGateway {
					misses.Add(1)
				} else {
					other.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		probes := httpparser.HTTPStartHerdProbeCount() - p0
		t.Logf("START_HERD_200_EQUAL callers=%d probes=%d misses=%d other=%d", callers, probes, misses.Load(), other.Load())
		if misses.Load() != callers || other.Load() != 0 {
			t.Fatalf("want %d 502 misses and 0 other, got misses=%d other=%d", callers, misses.Load(), other.Load())
		}
		if probes < 1 || probes > 4 {
			t.Fatalf("expected 200 identical cold misses to coalesce into ~1 probe (<=4), got probes=%d", probes)
		}

		// Second burst of 50 identical misses hits the cached miss with 0 new probes.
		p1 := httpparser.HTTPStartHerdProbeCount()
		for g := 0; g < 50; g++ {
			st, _, _ := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://herd.internal/never-recorded/health", "herd.internal:80", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("second burst call %d status=%d, want 502", g, st)
			}
		}
		if got := httpparser.HTTPStartHerdProbeCount() - p1; got != 0 {
			t.Fatalf("cached cold miss burst ran %d probes, want 0", got)
		}

		// Late restage adds the previously missing recording: next call MUST hit it immediately.
		added := makeStartHerdHTTPMock("late-health", http.MethodGet, "http://herd.internal/never-recorded/health", "herd.internal", "", `{"ready":1}`, base.Add(time.Minute))
		mocks2 := append(mocks, added)
		pool2 := append(poolNames, "late-health")
		mm.SetMocksWithWindow(nil, mocks2, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", pool2)
		st, mn, body := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://herd.internal/never-recorded/health", "herd.internal:80", "", nil)
		if st != http.StatusOK || mn != "late-health" || body != `{"ready":1}` {
			t.Fatalf("after restage want 200/late-health, got st=%d mn=%q body=%q", st, mn, body)
		}
	})

	t.Run("distinct_host_header_query_body_never_share_miss", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		// Record only for host-b + X-Tenant-Id: tenant-2 + query k=2.
		rec := makeStartHerdHTTPMock("only-b-t2", http.MethodGet, "http://host-b.internal/items?k=2", "host-b.internal", "", `{"tenant":2}`, base.Add(time.Millisecond))
		rec.Spec.HTTPReq.Header["X-Tenant-Id"] = "tenant-2"

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, []*models.Mock{rec}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", []string{"only-b-t2"})
		h := httpparser.New(zap.NewNop())

		// Miss on host-a / tenant-1 / k=1 must NOT poison host-b / tenant-2 / k=2.
		st, _, _ := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://host-a.internal/items?k=1", "host-a.internal:80", "", map[string]string{"X-Tenant-Id": "tenant-1"})
		if st != http.StatusBadGateway {
			t.Fatalf("expected miss for host-a/tenant-1, got %d", st)
		}
		st, mn, body := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://host-b.internal/items?k=2", "host-b.internal:80", "", map[string]string{"X-Tenant-Id": "tenant-2"})
		if st != http.StatusOK || mn != "only-b-t2" || body != `{"tenant":2}` {
			t.Fatalf("recorded host-b/tenant-2/k=2 must not share host-a miss: st=%d mn=%q body=%q", st, mn, body)
		}
	})

	t.Run("inside_open_test_never_shares_miss", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(1 * time.Minute)
		testEnd := base.Add(2 * time.Minute)

		rec := makeStartHerdHTTPMock("test-rec-0", http.MethodGet, "http://herd.internal/in-test-other", "herd.internal", "", `{"ok":1}`, testStart.Add(time.Millisecond))
		rec.TestModeInfo.Lifetime = models.LifetimePerTest
		rec.Spec.Metadata["lifetime"] = "per-test"

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, testStart, testEnd)
		mm.ServeExactTest("test-1", []*models.Mock{rec})
		h := httpparser.New(zap.NewNop())

		p0 := httpparser.HTTPStartHerdProbeCount()
		for i := 0; i < 3; i++ {
			st, _, _ := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://herd.internal/missing-in-test", "herd.internal:80", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("call %d want 502, got %d", i, st)
			}
		}
		if got := httpparser.HTTPStartHerdProbeCount() - p0; got != 0 {
			t.Fatalf("inside open test must not enter start-herd coalescing, got probes=%d", got)
		}
	})

	t.Run("recorded_delay_not_held_inside_probe", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		// Recording with a 250 ms recorded response delay.
		rec := makeStartHerdHTTPMock("slow-rec", http.MethodGet, "http://herd.internal/slow", "herd.internal", "", `{"slow":1}`, base.Add(time.Millisecond))
		rec.Spec.ResTimestampMock = rec.Spec.ReqTimestampMock.Add(250 * time.Millisecond)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, []*models.Mock{rec}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", []string{"slow-rec"})
		h := httpparser.New(zap.NewNop())

		// Launch 10 concurrent callers to the same slow recording; if recorded
		// delay ran inside the serialized probe, 10 callers would take >1.5s.
		// Because delay runs strictly AFTER RunStartHerdMiss returns, all 10
		// sleep in parallel and complete close to 250ms.
		t0 := time.Now()
		var wg sync.WaitGroup
		var oks atomic.Int64
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, mn, _ := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://herd.internal/slow", "herd.internal:80", "", nil)
				if st == http.StatusOK && mn == "slow-rec" {
					oks.Add(1)
				}
			}()
		}
		wg.Wait()
		wall := time.Since(t0)
		t.Logf("SLOW_RECORDING_PARALLEL_DELAY wall=%v oks=%d", wall, oks.Load())
		if oks.Load() != 10 {
			t.Fatalf("want 10 OK answers, got %d", oks.Load())
		}
		if wall > 1200*time.Millisecond {
			t.Fatalf("recorded delay appears serialized inside probe: wall=%v (want << 1.2s)", wall)
		}
	})

	t.Run("strict_refusal_is_do_not_share", func(t *testing.T) {
		// LATER-5 point #1: when recordings match the route but are refused by
		// ambiguity or strict mismatch (where consuming one could turn a miss
		// into a hit), the probe MUST return StartHerdNothingThereDoNotShare so
		// it is never cached across calls (both M0 and M1).
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		// Two recordings with different redacted query URLs and different responses
		// matching the same live request at equal redaction tier (1 slot each):
		// errAmbiguousRedactedURL -> 502 in both M0 and M1 -> DoNotShare.
		httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, live string) (string, bool) {
			switch live {
			case "alpha":
				return "RED_A", true
			case "bravo":
				return "RED_B", true
			}
			return "", false
		})
		defer httpparser.SetURLRedaction(nil)

		rec1 := makeStartHerdHTTPMock("amb-rec-1", http.MethodGet, "http://herd.internal/v1/x?a=RED_A&b=bravo", "herd.internal", "", `{"v":1}`, base.Add(1*time.Millisecond))
		rec1.Spec.HTTPReq.URLParams = map[string]string{"a": "RED_A", "b": "bravo"}
		rec1.Noise = []string{"^RED_A$"}
		rec2 := makeStartHerdHTTPMock("amb-rec-2", http.MethodGet, "http://herd.internal/v1/x?a=alpha&b=RED_B", "herd.internal", "", `{"v":2}`, base.Add(2*time.Millisecond))
		rec2.Spec.HTTPReq.URLParams = map[string]string{"a": "alpha", "b": "RED_B"}
		rec2.Noise = []string{"^RED_B$"}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, []*models.Mock{rec1, rec2}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", []string{"amb-rec-1", "amb-rec-2"})
		h := httpparser.New(zap.NewNop())

		p0 := httpparser.HTTPStartHerdProbeCount()
		for i := 0; i < 3; i++ {
			st, _, _ := sendStartHerdHTTP(t, h, mm, http.MethodGet, "http://herd.internal/v1/x?a=alpha&b=bravo", "herd.internal:80", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("call %d want 502 ambiguous refusal, got %d", i, st)
			}
		}
		// Because ambiguous refusal returns DoNotShare, all 3 calls must run
		// their own probe (never cached as a shared miss).
		if got := httpparser.HTTPStartHerdProbeCount() - p0; got != 3 {
			t.Fatalf("ambiguous refusal must return DoNotShare (3 probes for 3 calls), got probes=%d", got)
		}
	})

	t.Run("body_and_header_boundary_never_collide", func(t *testing.T) {
		// LATER-5 points #6 & #7: length-prefixed CallShape prevents header or
		// body separator collisions from sharing misses across distinct calls.
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		rec := makeStartHerdHTTPMock("hdr-rec", http.MethodPost, "http://herd.internal/check", "herd.internal", `{"v":2}`, `{"matched":2}`, base.Add(time.Millisecond))
		rec.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		rec.Spec.HTTPReq.Header["X-A"] = "foo"
		rec.Spec.HTTPReq.Header["X-B"] = "bar"

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, []*models.Mock{rec}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", []string{"hdr-rec"})
		h := httpparser.New(zap.NewNop())

		// Unrecorded call with pipe/colon characters in X-A and different body.
		st, _, _ := sendStartHerdHTTP(t, h, mm, http.MethodPost, "http://herd.internal/check", "herd.internal:80", `{"v":1}`, map[string]string{"X-A": "foo|1:X-B:bar"})
		if st != http.StatusBadGateway {
			t.Fatalf("expected 502 for unrecorded boundary call, got %d", st)
		}
		// Recorded call with clean X-A=foo, X-B=bar, body={"v":2} MUST hit.
		st, mn, body := sendStartHerdHTTP(t, h, mm, http.MethodPost, "http://herd.internal/check", "herd.internal:80", `{"v":2}`, map[string]string{"X-A": "foo", "X-B": "bar"})
		if st != http.StatusOK || mn != "hdr-rec" || body != `{"matched":2}` {
			t.Fatalf("expected 200/hdr-rec, got st=%d mn=%q body=%q", st, mn, body)
		}
	})

	t.Run("shared_miss_follower_report_not_false_no_mocks", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		mocks := make([]*models.Mock, 0, 128)
		poolNames := make([]string, 0, 128)
		for i := 0; i < 128; i++ {
			nm := fmt.Sprintf("boot-rec-%03d", i)
			mocks = append(mocks, makeStartHerdHTTPMock(nm, http.MethodGet, fmt.Sprintf("http://herd.internal/api/item/%d", i), "herd.internal", "", `{"ok":true}`, base.Add(time.Duration(i+1)*time.Millisecond)))
			poolNames = append(poolNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)
		counted := &scanCountStartHerdDB{MockManager: mm}
		h := httpparser.New(zap.NewNop())

		// Burst 1: 20 concurrent calls to unrecorded /health (1 leader + followers).
		const callers = 20
		reports := make([]*models.MockMismatchReport, callers)
		statuses := make([]int, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				st, _, _, mockErr := sendStartHerdHTTPWithErr(t, h, counted, http.MethodGet, "http://herd.internal/health", "herd.internal:80", "", nil)
				statuses[idx] = st
				var mr interface {
					MismatchReport() *models.MockMismatchReport
				}
				if errors.As(mockErr, &mr) && mr != nil {
					reports[idx] = mr.MismatchReport()
				}
			}(i)
		}
		close(start)
		wg.Wait()

		for i := 0; i < callers; i++ {
			if statuses[i] != http.StatusBadGateway {
				t.Fatalf("burst1 caller %d status=%d, want 502", i, statuses[i])
			}
			r := reports[i]
			if r == nil {
				t.Fatalf("burst1 caller %d missing MockMismatchReport", i)
			}
			if r.MatchPhase == models.MatchPhaseNoMocks {
				t.Fatalf("burst1 caller %d reported false MatchPhaseNoMocks while 128 HTTP recordings exist", i)
			}
			if strings.Contains(r.NextSteps, "No recorded mocks were available") {
				t.Fatalf("burst1 caller %d got misleading no-mocks NextSteps: %q", i, r.NextSteps)
			}
			if r.CandidateCount <= 0 {
				t.Fatalf("burst1 caller %d got CandidateCount=%d, want >0", i, r.CandidateCount)
			}
		}

		// Burst 2: 10 sequential cached followers (0 new probes, 0 store scans)
		// must carry accurate phase, candidate count, and truthful advice.
		pBefore := httpparser.HTTPStartHerdProbeCount()
		scansBefore := counted.scans.Load()
		for i := 0; i < 10; i++ {
			st, _, _, mockErr := sendStartHerdHTTPWithErr(t, h, counted, http.MethodGet, "http://herd.internal/health", "herd.internal:80", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("burst2 follower %d status=%d, want 502", i, st)
			}
			var mr interface {
				MismatchReport() *models.MockMismatchReport
			}
			if !errors.As(mockErr, &mr) || mr == nil || mr.MismatchReport() == nil {
				t.Fatalf("burst2 follower %d missing MockMismatchReport (err=%v)", i, mockErr)
			}
			r := mr.MismatchReport()
			if r.MatchPhase == models.MatchPhaseNoMocks {
				t.Fatalf("burst2 follower %d reported false MatchPhaseNoMocks", i)
			}
			if strings.Contains(r.NextSteps, "No recorded mocks were available") {
				t.Fatalf("burst2 follower %d got false no-mocks NextSteps: %q", i, r.NextSteps)
			}
			if !strings.Contains(r.NextSteps, "same as an earlier miss") {
				t.Fatalf("burst2 follower %d NextSteps=%q missing shared-miss explanation", i, r.NextSteps)
			}
			if r.CandidateCount != 128 {
				t.Fatalf("burst2 follower %d CandidateCount=%d, want 128", i, r.CandidateCount)
			}
		}
		followerScans := counted.scans.Load() - scansBefore
		t.Logf("FOLLOWER_CACHED_BURST callers=10 probes=%d store_scans=%d", httpparser.HTTPStartHerdProbeCount()-pBefore, followerScans)
		if got := httpparser.HTTPStartHerdProbeCount() - pBefore; got != 0 {
			t.Fatalf("burst2 cached followers ran %d probes, want 0", got)
		}
		if followerScans != 0 {
			t.Fatalf("burst2 cached followers ran %d store scans, want 0", followerScans)
		}
	})

	t.Run("disk_read_error_is_do_not_share", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		other := makeStartHerdHTTPMock("other-rec", http.MethodGet, "http://herd.internal/other", "herd.internal", "", `{"other":1}`, base.Add(time.Millisecond))
		diskOnly := makeStartHerdHTTPMock("disk-only-rec", http.MethodGet, "http://herd.internal/from-disk", "herd.internal", "", `{"disk":1}`, base.Add(2*time.Millisecond))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, []*models.Mock{other}, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", []string{"other-rec"})

		wrapped := &diskErrStartHerdDB{
			MockManager: mm,
			diskMock:    diskOnly,
		}
		wrapped.failDisk.Store(true)
		h := httpparser.New(zap.NewNop())

		// Call 1: disk range returns an I/O error -> must mark DoNotShare (502,
		// not cached), never StartHerdNothingThere.
		p0 := httpparser.HTTPStartHerdProbeCount()
		st1, _, _ := sendStartHerdHTTP(t, h, wrapped, http.MethodGet, "http://herd.internal/from-disk", "herd.internal:80", "", nil)
		if st1 != http.StatusBadGateway {
			t.Fatalf("call 1 during disk I/O error want 502, got %d", st1)
		}
		if wrapped.errCount.Load() == 0 {
			t.Fatalf("call 1 did not hit disk range error path")
		}
		if got := httpparser.HTTPStartHerdProbeCount() - p0; got != 1 {
			t.Fatalf("call 1 want 1 probe, got %d", got)
		}

		// Call 2 (identical request, no restage): disk I/O recovers; because
		// call 1 returned DoNotShare, call 2 MUST re-probe and serve disk-only-rec.
		wrapped.failDisk.Store(false)
		st2, mn2, body2 := sendStartHerdHTTP(t, h, wrapped, http.MethodGet, "http://herd.internal/from-disk", "herd.internal:80", "", nil)
		if st2 != http.StatusOK || mn2 != "disk-only-rec" || body2 != `{"disk":1}` {
			t.Fatalf("call 2 after disk error recovery want 200/disk-only-rec, got st=%d mn=%q body=%q (probes=%d)", st2, mn2, body2, httpparser.HTTPStartHerdProbeCount()-p0)
		}
		if got := httpparser.HTTPStartHerdProbeCount() - p0; got != 2 {
			t.Fatalf("call 2 must run fresh probe after DoNotShare disk error (want 2 total probes, got %d)", got)
		}
	})

	t.Run("slow_leader_scan_coalesces", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		mocks := make([]*models.Mock, 0, 64)
		poolNames := make([]string, 0, 64)
		for i := 0; i < 64; i++ {
			nm := fmt.Sprintf("slow-pool-%02d", i)
			mocks = append(mocks, makeStartHerdHTTPMock(nm, http.MethodGet, fmt.Sprintf("http://herd.internal/s/%d", i), "herd.internal", "", `{"ok":1}`, base.Add(time.Duration(i+1)*time.Millisecond)))
			poolNames = append(poolNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)

		slowDB := &slowScanStartHerdDB{MockManager: mm, delay: 400 * time.Millisecond}
		h := httpparser.New(zap.NewNop())

		const callers = 25
		p0 := httpparser.HTTPStartHerdProbeCount()
		start := make(chan struct{})
		tStart := time.Now()
		var (
			wg     sync.WaitGroup
			misses atomic.Int64
		)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, _, _ := sendStartHerdHTTP(t, h, slowDB, http.MethodGet, "http://herd.internal/slow-unrec", "herd.internal:80", "", nil)
				if st == http.StatusBadGateway {
					misses.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(tStart)
		probes := httpparser.HTTPStartHerdProbeCount() - p0
		t.Logf("SLOW_LEADER_COALESCE callers=%d probes=%d misses=%d wall=%v", callers, probes, misses.Load(), wall)
		if !slowDB.slept.Load() || wall < 350*time.Millisecond {
			t.Fatalf("slow leader scan did not exercise 400ms wait (slept=%v wall=%v)", slowDB.slept.Load(), wall)
		}
		if misses.Load() != callers {
			t.Fatalf("want %d 502 misses, got %d", callers, misses.Load())
		}
		if probes < 1 || probes > 2 {
			t.Fatalf("slow-leader wait cap must coalesce %d callers during 400ms scan into ~1 probe (<=2), got %d", callers, probes)
		}
	})
}

type scanCountStartHerdDB struct {
	*proxy.MockManager
	scans atomic.Int64
}

func (c *scanCountStartHerdDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, restaged := c.MockManager.HoldToRound(call)
	return c, restaged
}

func (c *scanCountStartHerdDB) GetFilteredMocks() ([]*models.Mock, error) {
	c.scans.Add(1)
	return c.MockManager.GetFilteredMocks()
}

func (c *scanCountStartHerdDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	c.scans.Add(1)
	return c.MockManager.GetUnFilteredMocks()
}

func (c *scanCountStartHerdDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	c.scans.Add(1)
	return c.MockManager.RangeRecordedSet(kind, visit)
}

func (c *scanCountStartHerdDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	c.scans.Add(1)
	return c.MockManager.RangeAllRecordedSet(visit)
}

type diskErrStartHerdDB struct {
	*proxy.MockManager
	diskMock *models.Mock
	failDisk atomic.Bool
	errCount atomic.Int32
}

func (d *diskErrStartHerdDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, restaged := d.MockManager.HoldToRound(call)
	return d, restaged
}

func (d *diskErrStartHerdDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind == models.HTTP {
		if d.failDisk.Load() {
			d.errCount.Add(1)
			return true, errors.New("simulated disk io error")
		}
		if d.diskMock != nil {
			if !visit(d.diskMock.Name, func() (*models.Mock, error) { return d.diskMock, nil }) {
				return true, nil
			}
		}
	}
	return d.MockManager.RangeRecordedSet(kind, visit)
}

func (d *diskErrStartHerdDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if d.failDisk.Load() {
		d.errCount.Add(1)
		return true, errors.New("simulated disk io error")
	}
	if d.diskMock != nil {
		if !visit(d.diskMock.Name, func() (*models.Mock, error) { return d.diskMock, nil }) {
			return true, nil
		}
	}
	return d.MockManager.RangeAllRecordedSet(visit)
}

type slowScanStartHerdDB struct {
	*proxy.MockManager
	delay time.Duration
	once  sync.Once
	slept atomic.Bool
}

func (s *slowScanStartHerdDB) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	_, restaged := s.MockManager.HoldToRound(call)
	return s, restaged
}

func (s *slowScanStartHerdDB) triggerDelay() {
	s.once.Do(func() {
		s.slept.Store(true)
		time.Sleep(s.delay)
	})
}

func (s *slowScanStartHerdDB) GetFilteredMocks() ([]*models.Mock, error) {
	s.triggerDelay()
	return s.MockManager.GetFilteredMocks()
}

func (s *slowScanStartHerdDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	s.triggerDelay()
	return s.MockManager.GetUnFilteredMocks()
}

func (s *slowScanStartHerdDB) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind == models.HTTP {
		s.triggerDelay()
	}
	return s.MockManager.RangeRecordedSet(kind, visit)
}

func consumedAndPoolSnapshot(t *testing.T, mm *proxy.MockManager) (consumed []string, filtered []string, unfiltered []string) {
	t.Helper()
	for _, st := range mm.GetConsumedMocks() {
		consumed = append(consumed, fmt.Sprintf("%s:%s", st.Name, st.Usage))
	}
	sort.Strings(consumed)
	f, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("GetFilteredMocks: %v", err)
	}
	for _, m := range f {
		if m != nil {
			filtered = append(filtered, m.Name)
		}
	}
	sort.Strings(filtered)
	u, err := mm.GetUnFilteredMocks()
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	for _, m := range u {
		if m != nil {
			unfiltered = append(unfiltered, m.Name)
		}
	}
	sort.Strings(unfiltered)
	return consumed, filtered, unfiltered
}

// TestHTTPStartHerdMiss_SeededFastEqualsFull is a seeded differential
// test comparing the shared start-herd path against the unshared full path
// through MockOutgoing on two identical MockManager stores in both M0 and M1.
// Covers app start, two open tests, two inter-test gaps, recorded reads and
// writes, repeated cold misses, new UUIDs in path, changed JSON bodies, late
// batch restages, and explicit A, A, B call triplets, asserting identical
// status, matched recording name, response body, and consumed/used mock sets
// at every step.
func TestHTTPStartHerdMiss_SeededFastEqualsFull(t *testing.T) {
	wasVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() {
		integrations.ExactViewVerify.Store(wasVerify)
		httpparser.SetURLRedaction(nil)
	})

	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	t1Start := base.Add(10 * time.Minute)
	t1End := t1Start.Add(2 * time.Minute)
	t2Start := t1End.Add(5 * time.Minute)
	t2End := t2Start.Add(2 * time.Minute)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	}

	makeInitialMocks := func() ([]*models.Mock, []*models.Mock, []*models.Mock) {
		mkWrite := func(name, rawURL, reqBody, respBody string, ts time.Time) *models.Mock {
			m := makeStartHerdHTTPMock(name, http.MethodPost, rawURL, "herd.internal", reqBody, respBody, ts)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			return m
		}
		mkPerTest := func(name, method, rawURL, reqBody, respBody string, ts time.Time) *models.Mock {
			m := makeStartHerdHTTPMock(name, method, rawURL, "herd.internal", reqBody, respBody, ts)
			if reqBody != "" {
				m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			}
			m.Spec.Metadata["lifetime"] = "per-test"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			return m
		}

		// Outside-of-test pool (app start + gap 1 + gap 2).
		pool := []*models.Mock{
			makeStartHerdHTTPMock("boot-cfg", http.MethodGet, "http://herd.internal/config", "herd.internal", "", `{"cfg":1}`, base.Add(1*time.Millisecond)),
			makeStartHerdHTTPMock("boot-flags", http.MethodGet, "http://herd.internal/flags?env=prod", "herd.internal", "", `{"flags":"on"}`, base.Add(2*time.Millisecond)),
			mkWrite("boot-reg-a1", "http://herd.internal/register", `{"worker":"A","seq":1}`, `{"reg":"A1"}`, base.Add(3*time.Millisecond)),
			mkWrite("boot-reg-a2", "http://herd.internal/register", `{"worker":"A","seq":1}`, `{"reg":"A2"}`, base.Add(4*time.Millisecond)),
			mkWrite("boot-reg-b1", "http://herd.internal/register", `{"worker":"B","seq":2}`, `{"reg":"B1"}`, base.Add(5*time.Millisecond)),
			makeStartHerdHTTPMock("boot-uuid-1", http.MethodGet, "http://herd.internal/orders/11111111-1111-4111-8111-111111111111", "herd.internal", "", `{"order":1}`, base.Add(6*time.Millisecond)),
			mkWrite("gap1-ev-a1", "http://herd.internal/events", `{"tenant":"tA","kind":"ping"}`, `{"ev":"A1"}`, t1End.Add(1*time.Second)),
			mkWrite("gap1-ev-a2", "http://herd.internal/events", `{"tenant":"tA","kind":"ping"}`, `{"ev":"A2"}`, t1End.Add(2*time.Second)),
			mkWrite("gap1-ev-b1", "http://herd.internal/events", `{"tenant":"tB","kind":"ping"}`, `{"ev":"B1"}`, t1End.Add(3*time.Second)),
			makeStartHerdHTTPMock("gap2-status", http.MethodGet, "http://herd.internal/status", "herd.internal", "", `{"alive":true}`, t2End.Add(1*time.Second)),
		}
		t1Mocks := []*models.Mock{
			mkPerTest("t1-get-1", http.MethodGet, "http://herd.internal/users/42", "", `{"id":42}`, t1Start.Add(1*time.Second)),
			mkPerTest("t1-post-1", http.MethodPost, "http://herd.internal/users", `{"name":"alice"}`, `{"created":1}`, t1Start.Add(2*time.Second)),
		}
		t2Mocks := []*models.Mock{
			mkPerTest("t2-get-1", http.MethodGet, "http://herd.internal/users/99", "", `{"id":99}`, t2Start.Add(1*time.Second)),
			mkPerTest("t2-post-1", http.MethodPost, "http://herd.internal/orders", `{"item":"book"}`, `{"order_id":99}`, t2Start.Add(2*time.Second)),
		}
		return pool, t1Mocks, t2Mocks
	}

	poolS, t1S, t2S := makeInitialMocks()
	poolF, t1F, t2F := makeInitialMocks()

	mmShared := proxy.NewMockManager(nil, nil, zap.NewNop())
	mmFull := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmShared.Close)
	t.Cleanup(mmFull.Close)
	mmShared.SeedRecordedWindows(windows)
	mmFull.SeedRecordedWindows(windows)

	hShared := httpparser.New(zap.NewNop())
	hFull := httpparser.New(zap.NewNop())
	httpparser.SetStartHerdDisabledForTest(hFull, true)

	poolNames := func(ms []*models.Mock) []string {
		ns := make([]string, 0, len(ms))
		for _, m := range ms {
			ns = append(ns, m.Name)
		}
		return ns
	}

	stageGap := func(gapKey string, sPool, fPool []*models.Mock) {
		mmShared.SetMocksWithWindow(nil, sPool, models.BaseTime, t2End.Add(time.Hour))
		mmShared.ServeExactPool(gapKey, poolNames(sPool))
		mmFull.SetMocksWithWindow(nil, fPool, models.BaseTime, t2End.Add(time.Hour))
		mmFull.ServeExactPool(gapKey, poolNames(fPool))
	}
	stageTest := func(tc string, start, end time.Time, sFilt, fFilt []*models.Mock) {
		mmShared.SetMocksWithWindow(sFilt, poolS, start, end)
		mmShared.ServeExactTest(tc, sFilt)
		mmFull.SetMocksWithWindow(fFilt, poolF, start, end)
		mmFull.ServeExactTest(tc, fFilt)
	}

	type httpCall struct {
		label   string
		method  string
		url     string
		body    string
		headers map[string]string
	}

	stepCount := 0
	verifyStep := func(phase string, c httpCall) {
		stepCount++
		stS, mnS, bodyS := sendStartHerdHTTP(t, hShared, mmShared, c.method, c.url, "herd.internal:80", c.body, c.headers)
		stF, mnF, bodyF := sendStartHerdHTTP(t, hFull, mmFull, c.method, c.url, "herd.internal:80", c.body, c.headers)
		if stS != stF || mnS != mnF || bodyS != bodyF {
			t.Fatalf("step %d (%s/%s %s %s): shared=(st=%d mn=%q body=%q) != full=(st=%d mn=%q body=%q)",
				stepCount, phase, c.label, c.method, c.url, stS, mnS, bodyS, stF, mnF, bodyF)
		}
		cS, fS, uS := consumedAndPoolSnapshot(t, mmShared)
		cF, fF, uF := consumedAndPoolSnapshot(t, mmFull)
		if !reflect.DeepEqual(cS, cF) || !reflect.DeepEqual(fS, fF) || !reflect.DeepEqual(uS, uF) {
			t.Fatalf("step %d (%s/%s) store state diverged:\n  consumed: shared=%v full=%v\n  filtered: shared=%v full=%v\n  unfiltered: shared=%v full=%v",
				stepCount, phase, c.label, cS, cF, fS, fF, uS, uF)
		}
	}

	rng := rand.New(rand.NewSource(20261227))
	uuids := []string{
		"11111111-1111-4111-8111-111111111111",
		"22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333",
	}

	pStart := httpparser.HTTPStartHerdProbeCount()

	// Phase 1: App Start (gap-0) - A,A,B triplet + random reads/writes/misses/UUIDs/changed bodies + late restage.
	stageGap("gap-0", poolS, poolF)
	verifyStep("start", httpCall{"aab-A1", http.MethodPost, "http://herd.internal/register", `{"worker":"A","seq":1}`, nil})
	verifyStep("start", httpCall{"aab-A2", http.MethodPost, "http://herd.internal/register", `{"worker":"A","seq":1}`, nil})
	verifyStep("start", httpCall{"aab-B1", http.MethodPost, "http://herd.internal/register", `{"worker":"B","seq":2}`, nil})

	startPoolCalls := []httpCall{
		{"rec-cfg", http.MethodGet, "http://herd.internal/config", "", nil},
		{"rec-flags", http.MethodGet, "http://herd.internal/flags?env=prod", "", nil},
		{"unrec-health", http.MethodGet, "http://herd.internal/unrec/health", "", nil},
		{"unrec-metrics", http.MethodGet, "http://herd.internal/unrec/metrics", "", nil},
		{"changed-body", http.MethodPost, "http://herd.internal/register", `{"worker":"C","seq":99}`, nil},
		{"rec-uuid", http.MethodGet, "http://herd.internal/orders/" + uuids[0], "", nil},
		{"new-uuid-1", http.MethodGet, "http://herd.internal/orders/" + uuids[1], "", nil},
		{"new-uuid-2", http.MethodGet, "http://herd.internal/orders/" + uuids[2], "", nil},
		{"late-target", http.MethodGet, "http://herd.internal/late/boot-ready", "", nil},
		{"hdr-var", http.MethodGet, "http://herd.internal/unrec/health", "", map[string]string{"X-Req-Kind": "probe"}},
	}
	for i := 0; i < 35; i++ {
		verifyStep("start-rand", startPoolCalls[rng.Intn(len(startPoolCalls))])
	}
	// Late batch restage adds /late/boot-ready during app start.
	poolS = append(poolS, makeStartHerdHTTPMock("late-boot-ready", http.MethodGet, "http://herd.internal/late/boot-ready", "herd.internal", "", `{"ready":true}`, base.Add(30*time.Second)))
	poolF = append(poolF, makeStartHerdHTTPMock("late-boot-ready", http.MethodGet, "http://herd.internal/late/boot-ready", "herd.internal", "", `{"ready":true}`, base.Add(30*time.Second)))
	stageGap("gap-0", poolS, poolF)
	verifyStep("start-late", httpCall{"late-hit", http.MethodGet, "http://herd.internal/late/boot-ready", "", nil})
	verifyStep("start-late", httpCall{"unrec-after-restage", http.MethodGet, "http://herd.internal/unrec/health", "", nil})

	// Phase 2: Open Test 1 (sharing MUST be inactive -> 0 probes).
	stageTest("test-1", t1Start, t1End, t1S, t1F)
	pBeforeT1 := httpparser.HTTPStartHerdProbeCount()
	t1Calls := []httpCall{
		{"t1-get", http.MethodGet, "http://herd.internal/users/42", "", nil},
		{"t1-post", http.MethodPost, "http://herd.internal/users", `{"name":"alice"}`, nil},
		{"t1-miss-1", http.MethodGet, "http://herd.internal/unrec/health", "", nil},
		{"t1-miss-2", http.MethodGet, "http://herd.internal/unrec/health", "", nil},
		{"t1-changed", http.MethodPost, "http://herd.internal/users", `{"name":"bob"}`, nil},
	}
	for _, c := range t1Calls {
		verifyStep("test-1", c)
	}
	if got := httpparser.HTTPStartHerdProbeCount() - pBeforeT1; got != 0 {
		t.Fatalf("open test-1 ran %d herd probes, want 0", got)
	}

	// Phase 3: Gap 1 (between test-1 and test-2) - A,A,B + random mix + late restage.
	stageGap("gap-1", poolS, poolF)
	verifyStep("gap-1", httpCall{"aab-A1", http.MethodPost, "http://herd.internal/events", `{"tenant":"tA","kind":"ping"}`, nil})
	verifyStep("gap-1", httpCall{"aab-A2", http.MethodPost, "http://herd.internal/events", `{"tenant":"tA","kind":"ping"}`, nil})
	verifyStep("gap-1", httpCall{"aab-B1", http.MethodPost, "http://herd.internal/events", `{"tenant":"tB","kind":"ping"}`, nil})

	gap1Calls := []httpCall{
		{"unrec-gap1", http.MethodGet, "http://herd.internal/unrec/gap1", "", nil},
		{"unrec-health", http.MethodGet, "http://herd.internal/unrec/health", "", nil},
		{"rec-cfg", http.MethodGet, "http://herd.internal/config", "", nil},
		{"changed-ev", http.MethodPost, "http://herd.internal/events", `{"tenant":"tC","kind":"ping"}`, nil},
		{"new-uuid", http.MethodGet, "http://herd.internal/orders/" + uuids[1], "", nil},
		{"late-gap1", http.MethodGet, "http://herd.internal/late/gap1-ready", "", nil},
	}
	for i := 0; i < 30; i++ {
		verifyStep("gap-1-rand", gap1Calls[rng.Intn(len(gap1Calls))])
	}
	poolS = append(poolS, makeStartHerdHTTPMock("late-gap1-ready", http.MethodGet, "http://herd.internal/late/gap1-ready", "herd.internal", "", `{"gap1":true}`, t1End.Add(30*time.Second)))
	poolF = append(poolF, makeStartHerdHTTPMock("late-gap1-ready", http.MethodGet, "http://herd.internal/late/gap1-ready", "herd.internal", "", `{"gap1":true}`, t1End.Add(30*time.Second)))
	stageGap("gap-1", poolS, poolF)
	verifyStep("gap-1-late", httpCall{"late-gap1-hit", http.MethodGet, "http://herd.internal/late/gap1-ready", "", nil})

	// Phase 4: Open Test 2 (0 probes).
	stageTest("test-2", t2Start, t2End, t2S, t2F)
	pBeforeT2 := httpparser.HTTPStartHerdProbeCount()
	verifyStep("test-2", httpCall{"t2-get", http.MethodGet, "http://herd.internal/users/99", "", nil})
	verifyStep("test-2", httpCall{"t2-post", http.MethodPost, "http://herd.internal/orders", `{"item":"book"}`, nil})
	verifyStep("test-2", httpCall{"t2-miss", http.MethodGet, "http://herd.internal/unrec/gap1", "", nil})
	if got := httpparser.HTTPStartHerdProbeCount() - pBeforeT2; got != 0 {
		t.Fatalf("open test-2 ran %d herd probes, want 0", got)
	}

	// Phase 5: Gap 2 (after test-2) - random mix including repeated misses & changed bodies.
	stageGap("gap-2", poolS, poolF)
	gap2Calls := []httpCall{
		{"rec-status", http.MethodGet, "http://herd.internal/status", "", nil},
		{"unrec-gap2", http.MethodGet, "http://herd.internal/unrec/gap2", "", nil},
		{"unrec-health", http.MethodGet, "http://herd.internal/unrec/health", "", nil},
		{"changed-body", http.MethodPost, "http://herd.internal/orders", `{"item":"pen"}`, nil},
		{"new-uuid-2", http.MethodGet, "http://herd.internal/orders/" + uuids[2], "", nil},
	}
	for i := 0; i < 25; i++ {
		verifyStep("gap-2-rand", gap2Calls[rng.Intn(len(gap2Calls))])
	}

	totalProbes := httpparser.HTTPStartHerdProbeCount() - pStart
	t.Logf("SEEDED_FAST_EQUALS_FULL steps=%d total_shared_probes=%d", stepCount, totalProbes)
	if totalProbes == 0 {
		t.Fatalf("expected shared start-herd probes to run during outside-of-test phases, got 0")
	}
	if totalProbes >= int64(stepCount) {
		t.Fatalf("expected repeated cold misses to coalesce (probes %d < steps %d)", totalProbes, stepCount)
	}
}
