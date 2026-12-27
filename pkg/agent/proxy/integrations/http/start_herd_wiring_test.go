package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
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

func sendStartHerdHTTP(
	t *testing.T,
	h integrations.Integrations,
	db integrations.MockMemDb,
	method, rawURL, dstAddr, body string,
	extraHeaders map[string]string,
) (int, string, string) {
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
		<-done
		return 0, "", err.Error()
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, resp.Header.Get("X-Mock-Name"), string(respBody)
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
}
