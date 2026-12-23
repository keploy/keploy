package http

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// R1: serving Fault{Kind: FaultTimeout, OpenAtStop: true} writes zero bytes
// and returns within 1s of the app's FIN, and within 1s of ctx cancellation.
func TestReplayOpenAtStop_HoldsWithNoBytesAndReturnsOnFINOrCancel(t *testing.T) {
	const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"

	for _, end := range []string{"app FIN", "ctx cancel"} {
		for _, proven := range []string{"", "1"} {
			t.Run(end+"/KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", proven)
				m := &models.Mock{
					Name: "mock-watch-open",
					Kind: models.HTTP,
					TestModeInfo: models.TestModeInfo{
						Lifetime: models.LifetimeSession,
					},
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{
							Method:     "GET",
							URL:        "http://cfg.example/v1/buckets/app?watch=true",
							URLParams:  map[string]string{"watch": "true"},
							ProtoMajor: 1,
							ProtoMinor: 1,
							Header:     map[string]string{"Host": "cfg.example"},
						},
						Fault: &models.Fault{
							Kind:       models.FaultTimeout,
							OpenAtStop: true,
							Observed:   "no answer by the recording's end",
						},
					},
				}

				app, proxy := tcpPair(t)
				t.Cleanup(func() { _ = app.Close() })
				if _, err := app.Write([]byte(watchReq)); err != nil {
					t.Fatal(err)
				}
				if _, err := readFullConn(proxy, len(watchReq)); err != nil {
					t.Fatal(err)
				}

				marks := newIdleMarks()
				ctx, cancel := context.WithCancel(integrations.WithRequestHolder(context.Background(), marks))
				t.Cleanup(cancel)

				core, logs := observer.New(zapcore.InfoLevel)
				db := &mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true}
				done := make(chan error, 1)
				go func() {
					err := (&HTTP{Logger: zap.New(core)}).decodeHTTP(ctx, []byte(watchReq), proxy, nil, db, models.OutgoingOptions{})
					_ = proxy.Close()
					done <- err
				}()

				got, err := readsThenNothing(app, "", 150*time.Millisecond)
				if got != "" || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("the app read %q, %v; want 0 bytes until its own deadline", got, err)
				}
				awaitServed(t, logs)

				switch end {
				case "app FIN":
					if err := app.(*net.TCPConn).CloseWrite(); err != nil {
						t.Fatal(err)
					}
				case "ctx cancel":
					cancel()
				}

				select {
				case derr := <-done:
					if end == "app FIN" && derr != nil {
						t.Fatalf("decodeHTTP = %v after app FIN, want nil", derr)
					}
					if end == "ctx cancel" && derr != nil && !errors.Is(derr, context.Canceled) {
						t.Fatalf("decodeHTTP = %v after ctx cancel, want nil or context.Canceled", derr)
					}
				case <-time.After(time.Second):
					t.Fatalf("decodeHTTP did not return within 1s of %s", end)
				}
			})
		}
	}
}

// R2: at decode level, an OpenAtStop mock never competes with an answered mock
// carrying the identical request (even when listed first). When only the
// OpenAtStop mock exists, the fallback holds the call with 0 bytes, marks it
// consumed (keeping it under --remove-unused-mocks), and allows a re-armed
// session-lifetime watch to match and hold again.
func TestDecodeHTTP_OpenAtStopFallbackNeverCompetesWithAnsweredMock(t *testing.T) {
	const statusReq = "GET /status HTTP/1.1\r\nHost: svc.example\r\n\r\n"

	makeOpenMock := func(name string, lifetime models.Lifetime) *models.Mock {
		return &models.Mock{
			Name:         name,
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:     "GET",
					URL:        "http://svc.example/status",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "svc.example"},
				},
				Fault: &models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					Observed:   "no answer by the recording's end",
				},
			},
		}
	}

	makeAnsweredMock := func(name string) *models.Mock {
		return &models.Mock{
			Name:         name,
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:     "GET",
					URL:        "http://svc.example/status",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "svc.example"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": "2"},
					Body:       "ok",
				},
			},
		}
	}

	for _, proven := range []string{"", "1"} {
		t.Run("answered wins over open-at-stop twin/KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			openMock := makeOpenMock("mock-open-first", models.LifetimeSession)
			answeredMock := makeAnsweredMock("mock-answered-second")
			// OpenAtStop is deliberately placed FIRST to prove it never shadows
			// the answered twin.
			db := &mockMemDb{
				mocks:                  []*models.Mock{openMock, answeredMock},
				updateUnFilteredReturn: true,
			}

			app, proxy := tcpPair(t)
			t.Cleanup(func() { _ = app.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			done := make(chan error, 1)
			go func() {
				err := (&HTTP{Logger: zap.NewNop()}).decodeHTTP(ctx, []byte(statusReq), proxy, nil, db, models.OutgoingOptions{})
				_ = proxy.Close()
				done <- err
			}()

			_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(app), nil)
			if err != nil {
				t.Fatalf("failed to read answered response: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || string(body) != "ok" {
				t.Fatalf("got %d %q (%v), want 200 \"ok\"", resp.StatusCode, string(body), err)
			}
			if db.updateUnFilteredMockOld != answeredMock {
				t.Fatalf("consumed mock = %v, want %s", db.updateUnFilteredMockOld, answeredMock.Name)
			}
			_ = app.Close()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("decodeHTTP did not return after client closed")
			}
		})

		t.Run("only open-at-stop mock holds, marks consumed, and re-arms/KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			openMock := makeOpenMock("mock-open-only", models.LifetimeSession)
			db := &mockMemDb{
				mocks:                  []*models.Mock{openMock},
				updateUnFilteredReturn: true,
			}
			h := &HTTP{Logger: zap.NewNop()}

			// First attempt + re-arm on a fresh connection.
			for attempt := 1; attempt <= 2; attempt++ {
				db.updateUnFilteredMockOld = nil
				core, logs := observer.New(zapcore.InfoLevel)
				h.Logger = zap.New(core)

				app, proxy := tcpPair(t)
				if _, err := app.Write([]byte(statusReq)); err != nil {
					t.Fatal(err)
				}
				if _, err := readFullConn(proxy, len(statusReq)); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() {
					err := h.decodeHTTP(ctx, []byte(statusReq), proxy, nil, db, models.OutgoingOptions{})
					_ = proxy.Close()
					done <- err
				}()

				got, err := readsThenNothing(app, "", 150*time.Millisecond)
				if got != "" || !errors.Is(err, os.ErrDeadlineExceeded) {
					cancel()
					_ = app.Close()
					t.Fatalf("attempt %d: app read %q, %v; want 0 bytes held", attempt, got, err)
				}
				awaitServed(t, logs)
				if db.updateUnFilteredMockOld != openMock {
					cancel()
					_ = app.Close()
					t.Fatalf("attempt %d: open-at-stop mock was not marked consumed (got %v)", attempt, db.updateUnFilteredMockOld)
				}
				_ = app.Close()
				select {
				case derr := <-done:
					if derr != nil {
						cancel()
						t.Fatalf("attempt %d: decodeHTTP = %v, want nil", attempt, derr)
					}
				case <-time.After(time.Second):
					cancel()
					t.Fatalf("attempt %d: decodeHTTP did not return within 1s of client close", attempt)
				}
				cancel()
			}
		})

		t.Run("per-test open-at-stop mock is marked consumed without eviction and re-arms/KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			openMock := makeOpenMock("mock-open-per-test", models.LifetimePerTest)
			db := &mockMemDb{
				mocks:                  []*models.Mock{openMock},
				updateUnFilteredReturn: true,
				deleteFilteredReturn:   true,
			}

			for attempt := 1; attempt <= 2; attempt++ {
				db.updateUnFilteredMockOld = nil
				db.deletedFiltered = nil
				app, proxy := tcpPair(t)
				if _, err := app.Write([]byte(statusReq)); err != nil {
					_ = app.Close()
					t.Fatal(err)
				}
				if _, err := readFullConn(proxy, len(statusReq)); err != nil {
					_ = app.Close()
					t.Fatal(err)
				}

				core, logs := observer.New(zapcore.InfoLevel)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() {
					err := (&HTTP{Logger: zap.New(core)}).decodeHTTP(ctx, []byte(statusReq), proxy, nil, db, models.OutgoingOptions{})
					_ = proxy.Close()
					done <- err
				}()

				got, err := readsThenNothing(app, "", 150*time.Millisecond)
				if got != "" || !errors.Is(err, os.ErrDeadlineExceeded) {
					cancel()
					_ = app.Close()
					t.Fatalf("attempt %d: app read %q, %v; want 0 bytes held", attempt, got, err)
				}
				awaitServed(t, logs)
				if db.deletedFiltered != nil {
					cancel()
					_ = app.Close()
					t.Fatalf("attempt %d: per-test open-at-stop mock was evicted via DeleteFilteredMock (re-arm would 502)", attempt)
				}
				if db.updateUnFilteredMockOld == nil || db.updateUnFilteredMockOld.Name != openMock.Name {
					cancel()
					_ = app.Close()
					t.Fatalf("attempt %d: per-test open-at-stop mock was not marked consumed (got %+v)", attempt, db.updateUnFilteredMockOld)
				}
				_ = app.Close()
				select {
				case derr := <-done:
					if derr != nil {
						cancel()
						t.Fatalf("attempt %d: decodeHTTP = %v, want nil", attempt, derr)
					}
				case <-time.After(time.Second):
					cancel()
					t.Fatalf("attempt %d: decodeHTTP did not return within 1s of client close", attempt)
				}
				cancel()
			}
		})
	}
}

// TestDecodeHTTP_AsyncLaneNeverSynthesizes204AndFallsThrough verifies that the
// HTTP async lane NEVER fabricates a synthetic 204 answer: when no recorded
// stream exists (or no epoch is in effect yet), Decide returns not-handled and
// decodeHTTP falls through to (a) any recorded answered mock, (b) a Part 1
// open_at_stop hold, or (c) the standard 502 miss paced by holdThrottle — while
// logging the per-connection lane decision (lane, conn_id, stream_present).
// An init watch answered at once in record (AnchorPos=0) is served at boot with
// its real 200 body and no 204.
func TestDecodeHTTP_AsyncLaneNeverSynthesizes204AndFallsThrough(t *testing.T) {
	const watchReq = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"

	newLaneEngine := func(h *HTTP, laneType string, throttleMs int, epochs []*models.Mock) *async.Engine {
		e := async.NewEngine(
			h.Logger,
			[]models.AsyncLane{{
				Name:       "config-watch",
				Type:       laneType,
				ThrottleMs: throttleMs,
				Match:      map[string]string{"pathRegex": "^/v1/buckets/.*$"},
				MatchQuery: map[string]string{"watch": "true"},
			}},
			map[string]async.AsyncParser{"http": h},
		)
		if len(epochs) > 0 {
			e.Load(epochs)
		}
		return e
	}

	assertLaneDecisionLog := func(t *testing.T, logs *observer.ObservedLogs, wantConnID string, wantStream bool, wantDecision string) {
		t.Helper()
		entries := logs.FilterMessage("async lane decision").All()
		if len(entries) == 0 {
			t.Fatalf("expected 'async lane decision' log, got none")
		}
		ctxMap := entries[0].ContextMap()
		if got, _ := ctxMap["lane"].(string); got != "config-watch" {
			t.Fatalf("log lane = %q, want config-watch", got)
		}
		if got, _ := ctxMap["conn_id"].(string); got != wantConnID {
			t.Fatalf("log conn_id = %q, want %q", got, wantConnID)
		}
		if got, _ := ctxMap["stream_present"].(bool); got != wantStream {
			t.Fatalf("log stream_present = %v, want %v", got, wantStream)
		}
		if got, _ := ctxMap["decision"].(string); got != wantDecision {
			t.Fatalf("log decision = %q, want %q", got, wantDecision)
		}
	}

	t.Run("(a) no stream falls through to recorded answered mock (no 204)", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			epochs       []*models.Mock
			wantStream   bool
			wantDecision string
		}{
			{
				name:         "no stream",
				epochs:       nil,
				wantStream:   false,
				wantDecision: "fallthrough_no_stream",
			},
			{
				name: "stream exists but no epoch effective at boot",
				epochs: []*models.Mock{{
					Kind: models.HTTP,
					Spec: models.MockSpec{
						Async:    &models.AsyncMeta{Lane: "config-watch", Seq: 1, AnchorPos: 2},
						HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://cfg.example/v1/buckets/app?watch=true"},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"version":2}`},
					},
				}},
				wantStream:   true,
				wantDecision: "fallthrough_no_epoch",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				core, logs := observer.New(zapcore.InfoLevel)
				h := &HTTP{Logger: zap.New(core)}
				h.SetAsyncEngine(newLaneEngine(h, "httpPoll", 10, tc.epochs))

				ansMock := &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.HTTP,
					Name:    "answered-watch",
					Spec: models.MockSpec{
						Metadata: map[string]string{"type": "HTTP_CLIENT"},
						HTTPReq: &models.HTTPReq{
							Method:     models.Method("GET"),
							ProtoMajor: 1, ProtoMinor: 1,
							URL:       "http://cfg.example/v1/buckets/app?watch=true",
							URLParams: map[string]string{"watch": "true"},
							Header:    map[string]string{"Host": "cfg.example"},
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200, StatusMessage: "OK",
							ProtoMajor: 1, ProtoMinor: 1,
							Header: map[string]string{"Content-Type": "application/json", "Content-Length": "13"},
							Body:   `{"version":1}`,
						},
					},
				}
				db := &mockMemDb{mocks: []*models.Mock{ansMock}, updateUnFilteredReturn: true}

				app, proxy := tcpPair(t)
				t.Cleanup(func() { _ = app.Close() })
				if _, err := app.Write([]byte(watchReq)); err != nil {
					t.Fatal(err)
				}
				if _, err := readFullConn(proxy, len(watchReq)); err != nil {
					t.Fatal(err)
				}

				ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-a")
				ctx, cancel := context.WithCancel(ctx)
				t.Cleanup(cancel)
				done := make(chan error, 1)
				go func() {
					err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, db, models.OutgoingOptions{})
					_ = proxy.Close()
					done <- err
				}()

				_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 512)
				n, err := app.Read(buf)
				if err != nil {
					t.Fatalf("read response: %v", err)
				}
				got := string(buf[:n])
				if !strings.Contains(got, "200 OK") || !strings.Contains(got, `{"version":1}`) {
					t.Fatalf("expected recorded 200 answer on fallthrough, got %q", got)
				}
				if strings.Contains(got, "204 No Content") {
					t.Fatalf("synthetic 204 must never be sent: %q", got)
				}
				assertLaneDecisionLog(t, logs, "conn-a", tc.wantStream, tc.wantDecision)
				_ = app.Close()
				<-done
			})
		}
	})

	t.Run("(b) no stream falls through to Part 1 open_at_stop hold", func(t *testing.T) {
		for _, end := range []string{"client close", "ctx cancel"} {
			t.Run(end, func(t *testing.T) {
				core, logs := observer.New(zapcore.InfoLevel)
				h := &HTTP{Logger: zap.New(core)}
				h.SetAsyncEngine(newLaneEngine(h, "httpPoll", 10, nil))

				openMock := &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.HTTP,
					Name:    "watch-open-at-stop",
					Spec: models.MockSpec{
						Metadata: map[string]string{"type": "HTTP_CLIENT"},
						HTTPReq: &models.HTTPReq{
							Method:     models.Method("GET"),
							ProtoMajor: 1, ProtoMinor: 1,
							URL:       "http://cfg.example/v1/buckets/app?watch=true",
							URLParams: map[string]string{"watch": "true"},
							Header:    map[string]string{"Host": "cfg.example"},
						},
						HTTPResp: &models.HTTPResp{},
						Fault:    &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"},
					},
				}
				db := &mockMemDb{mocks: []*models.Mock{openMock}, updateUnFilteredReturn: true}

				app, proxy := tcpPair(t)
				t.Cleanup(func() { _ = app.Close() })
				if _, err := app.Write([]byte(watchReq)); err != nil {
					t.Fatal(err)
				}
				if _, err := readFullConn(proxy, len(watchReq)); err != nil {
					t.Fatal(err)
				}

				ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-b")
				ctx, cancel := context.WithCancel(ctx)
				t.Cleanup(cancel)
				done := make(chan error, 1)
				go func() {
					err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, db, models.OutgoingOptions{})
					_ = proxy.Close()
					done <- err
				}()

				got, err := readsThenNothing(app, "", 150*time.Millisecond)
				if got != "" || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("app read %q, %v; want 0 bytes held via Part 1 open_at_stop (not 204)", got, err)
				}
				assertLaneDecisionLog(t, logs, "conn-b", false, "fallthrough_no_stream")

				if end == "client close" {
					_ = app.Close()
				} else {
					cancel()
				}
				select {
				case derr := <-done:
					if end == "client close" && derr != nil {
						t.Fatalf("decodeHTTP = %v after client close, want nil", derr)
					}
					if end == "ctx cancel" && derr != nil && !errors.Is(derr, context.Canceled) {
						t.Fatalf("decodeHTTP = %v after ctx cancel, want nil or context.Canceled", derr)
					}
				case <-time.After(time.Second):
					t.Fatalf("decodeHTTP did not return within 1s of %s", end)
				}
			})
		}
	})

	t.Run("(c) no stream and no mock falls through to paced 502 miss (never 204)", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		h.SetAsyncEngine(newLaneEngine(h, "httpPoll", 80, nil))

		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(watchReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(watchReq)); err != nil {
			t.Fatal(err)
		}

		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-c")
		ctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, &mockMemDb{}, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()

		_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, err := app.Read(buf)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("read 502 miss: %v", err)
		}
		got := string(buf[:n])
		if !strings.Contains(got, "502 Bad Gateway") {
			t.Fatalf("expected standard 502 miss on fallthrough, got %q", got)
		}
		if strings.Contains(got, "204 No Content") {
			t.Fatalf("synthetic 204 must never be sent: %q", got)
		}
		if elapsed < 60*time.Millisecond {
			t.Fatalf("poll fallthrough 502 must be paced by holdThrottle (~80ms), returned in %v", elapsed)
		}
		assertLaneDecisionLog(t, logs, "conn-c", false, "fallthrough_no_stream")
		_ = app.Close()
		<-done
	})

	t.Run("(d) init watch answered at once in record is served at boot with real 200 (no 204)", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		bootEpoch := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "init-watch-epoch-0",
			Spec: models.MockSpec{
				Async: &models.AsyncMeta{Lane: "config-watch", Seq: 1, AnchorPos: 0, Poll: true},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1, ProtoMinor: 1,
					URL:       "http://cfg.example/v1/buckets/app?watch=true",
					URLParams: map[string]string{"watch": "true"},
					Header:    map[string]string{"Host": "cfg.example"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200, StatusMessage: "OK",
					ProtoMajor: 1, ProtoMinor: 1,
					Header: map[string]string{"Content-Type": "application/json", "Content-Length": "18"},
					Body:   `{"boot":"initial"}`,
				},
			},
		}
		h.SetAsyncEngine(newLaneEngine(h, "httpPoll", 10, []*models.Mock{bootEpoch}))

		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(watchReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(watchReq)); err != nil {
			t.Fatal(err)
		}

		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "conn-d")
		ctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(watchReq), proxy, nil, &mockMemDb{}, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()

		_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, err := app.Read(buf)
		if err != nil {
			t.Fatalf("read boot epoch response: %v", err)
		}
		got := string(buf[:n])
		if !strings.Contains(got, "200 OK") || !strings.Contains(got, `{"boot":"initial"}`) {
			t.Fatalf("expected boot epoch 200 response, got %q", got)
		}
		if strings.Contains(got, "204 No Content") {
			t.Fatalf("synthetic 204 must never be sent: %q", got)
		}
		assertLaneDecisionLog(t, logs, "conn-d", true, "served")
		_ = app.Close()
		<-done
	})
}

// TestHTTP1RearmWithNewVersionIsHeld verifies that a re-armed HTTP/1 watch
// differing from an answered boot/session/per-test watch only in a version
// header (or query value) is held by its open-at-stop recording in both
// KEPLOY_PROVEN modes, while an answered recording of the identical version
// still wins.
func TestHTTP1RearmWithNewVersionIsHeld(t *testing.T) {
	type shape struct {
		name                 string
		ansURL, openURL, req string
		ansHdr, openHdr      map[string]string
		ansQ, openQ          map[string]string
	}
	shapes := []shape{
		{
			name:    "header-version",
			ansURL:  "http://cfg.example/v1/buckets/app?watch=true",
			openURL: "http://cfg.example/v1/buckets/app?watch=true",
			ansHdr:  map[string]string{"Host": "cfg.example", "X-Config-Bucket-Version": "1"},
			openHdr: map[string]string{"Host": "cfg.example", "X-Config-Bucket-Version": "2"},
			ansQ:    map[string]string{"watch": "true"},
			openQ:   map[string]string{"watch": "true"},
			req:     "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\nX-Config-Bucket-Version: 2\r\n\r\n",
		},
		{
			name:    "query-version",
			ansURL:  "http://cfg.example/v1/buckets/app?version=1&watch=true",
			openURL: "http://cfg.example/v1/buckets/app?version=2&watch=true",
			ansHdr:  map[string]string{"Host": "cfg.example"},
			openHdr: map[string]string{"Host": "cfg.example"},
			ansQ:    map[string]string{"version": "1", "watch": "true"},
			openQ:   map[string]string{"version": "2", "watch": "true"},
			req:     "GET /v1/buckets/app?version=2&watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n",
		},
	}

	for _, s := range shapes {
		for _, lifetime := range []models.Lifetime{models.LifetimeSession, models.LifetimePerTest} {
			for _, proven := range []string{"", "1"} {
				t.Run(s.name+"/"+string(lifetime)+"/KEPLOY_PROVEN="+proven, func(t *testing.T) {
					t.Setenv("KEPLOY_PROVEN", proven)
					ans := &models.Mock{
						Name:         "mock-watch-answered",
						Kind:         models.HTTP,
						TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "HTTP_CLIENT"},
							HTTPReq:  &models.HTTPReq{Method: "GET", URL: s.ansURL, URLParams: s.ansQ, ProtoMajor: 1, ProtoMinor: 1, Header: s.ansHdr},
							HTTPResp: &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Content-Length": "13"}, Body: `{"version":2}`},
						},
					}
					open := &models.Mock{
						Name:         "mock-watch-open",
						Kind:         models.HTTP,
						TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
						Spec: models.MockSpec{
							Metadata: map[string]string{"type": "HTTP_CLIENT"},
							HTTPReq:  &models.HTTPReq{Method: "GET", URL: s.openURL, URLParams: s.openQ, ProtoMajor: 1, ProtoMinor: 1, Header: s.openHdr},
							Fault:    &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"},
						},
					}
					db := &mockMemDb{mocks: []*models.Mock{ans, open}, updateUnFilteredReturn: true}
					app, proxy := tcpPair(t)
					if _, err := app.Write([]byte(s.req)); err != nil {
						t.Fatal(err)
					}
					if _, err := readFullConn(proxy, len(s.req)); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					done := make(chan error, 1)
					go func() {
						err := (&HTTP{Logger: zap.NewNop()}).decodeHTTP(ctx, []byte(s.req), proxy, nil, db, models.OutgoingOptions{})
						_ = proxy.Close()
						done <- err
					}()
					got, err := readsThenNothing(app, "", 800*time.Millisecond)
					_ = app.Close()
					cancel()
					select {
					case <-done:
					case <-time.After(2 * time.Second):
					}
					if got != "" || !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Fatalf("re-armed watch got %q (%v); want held (0 bytes) by open-at-stop recording", got, err)
					}
				})
			}
		}
	}

	// Control: when the live request matches the answered version (version 1),
	// the answered mock MUST still win over the version-2 open-at-stop recording.
	t.Run("answered-version-still-wins", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		const reqV1 = "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\nX-Config-Bucket-Version: 1\r\n\r\n"
		ans := &models.Mock{
			Name:         "mock-watch-answered",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT"},
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://cfg.example/v1/buckets/app?watch=true", URLParams: map[string]string{"watch": "true"}, ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Host": "cfg.example", "X-Config-Bucket-Version": "1"}},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Content-Length": "13"}, Body: `{"version":2}`},
			},
		}
		open := &models.Mock{
			Name:         "mock-watch-open",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT"},
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://cfg.example/v1/buckets/app?watch=true", URLParams: map[string]string{"watch": "true"}, ProtoMajor: 1, ProtoMinor: 1, Header: map[string]string{"Host": "cfg.example", "X-Config-Bucket-Version": "2"}},
				Fault:    &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"},
			},
		}
		db := &mockMemDb{mocks: []*models.Mock{ans, open}, updateUnFilteredReturn: true}
		app, proxy := tcpPair(t)
		if _, err := app.Write([]byte(reqV1)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(reqV1)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			err := (&HTTP{Logger: zap.NewNop()}).decodeHTTP(ctx, []byte(reqV1), proxy, nil, db, models.OutgoingOptions{})
			_ = proxy.Close()
			done <- err
		}()
		_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, err := app.Read(buf)
		_ = app.Close()
		cancel()
		<-done
		if err != nil || !strings.Contains(string(buf[:n]), "200 OK") {
			t.Fatalf("version-1 watch got (%q, %v), want 200 OK from answered mock", string(buf[:n]), err)
		}
	})
}
