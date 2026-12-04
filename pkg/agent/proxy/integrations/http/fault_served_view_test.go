package http

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// observedFaultDb wraps mockMemDb so every consume door (MarkMockAsUsed,
// UpdateUnFilteredMock, DeleteFilteredMock) invokes observe just like
// MockManager's servedObserver does under KEPLOY_PROVEN=1.
type observedFaultDb struct {
	mockMemDb
	observe func(*models.Mock)
}

func (d *observedFaultDb) MarkMockAsUsed(mock models.Mock) bool {
	if !d.mockMemDb.MarkMockAsUsed(mock) {
		return false
	}
	if d.observe != nil {
		cp := mock
		d.observe(&cp)
	}
	return true
}

func (d *observedFaultDb) UpdateUnFilteredMock(oldMock *models.Mock, newMock *models.Mock) bool {
	if !d.mockMemDb.UpdateUnFilteredMock(oldMock, newMock) {
		return false
	}
	if d.observe != nil {
		d.observe(newMock)
	}
	return true
}

func (d *observedFaultDb) DeleteFilteredMock(mock models.Mock) bool {
	if !d.mockMemDb.DeleteFilteredMock(mock) {
		return false
	}
	if d.observe != nil {
		cp := mock
		d.observe(&cp)
	}
	return true
}

// observedReadThroughDb mirrors MockManager.MatchReadThrough, which invokes
// observeServed via recordReadThroughHit on every read-through hit.
type observedReadThroughDb struct {
	observedFaultDb
	readThrough []*models.Mock
}

var _ integrations.ReadThroughMatcher = (*observedReadThroughDb)(nil)

func (d *observedReadThroughDb) MatchReadThrough(live *models.Mock) (*models.Mock, bool) {
	lk, ok := models.ReadThroughRequestKey(live)
	if !ok {
		return nil, false
	}
	for _, rt := range d.readThrough {
		if !models.IsReadThrough(rt) {
			continue
		}
		if rk, ok := models.ReadThroughKey(rt); ok && lk == rk {
			served := rt.DeepCopy()
			if d.observe != nil {
				d.observe(rt)
			}
			return served, true
		}
	}
	return nil, false
}

// observedVarDb mirrors MockManager's served observer for variable-pass
// consumes (DeleteFilteredMock / UpdateUnFilteredMock).
type observedVarDb struct {
	varDb
	observe func(*models.Mock)
}

func (d *observedVarDb) DeleteFilteredMock(m models.Mock) bool {
	if !d.varDb.DeleteFilteredMock(m) {
		return false
	}
	if d.observe != nil {
		cp := m
		d.observe(&cp)
	}
	return true
}

func (d *observedVarDb) UpdateUnFilteredMock(oldMock, newMock *models.Mock) bool {
	if !d.varDb.UpdateUnFilteredMock(oldMock, newMock) {
		return false
	}
	if d.observe != nil {
		d.observe(newMock)
	}
	return true
}

// Serving an HTTP fault mock (via the open-at-stop fallback during learn, via
// standard matching + serveFault, or via the async engine) or an async-engine
// recorded delivery must state its round-F view to the learn tracker (and, for
// async engine serves, register the serve alongside its view) before any
// blocking fault hold begins. Otherwise Order.ServedView treats the mock as
// unstated and poisons every subsequent learned call in the run.
func TestDecodeHTTPFaultAndAsyncServesStateTrackerView(t *testing.T) {
	const (
		recSig       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		asyncRecSig  = "1111111111111111111111111111111111111111111111111111111111111111"
		asyncLiveSig = "2222222222222222222222222222222222222222222222222222222222222222"
		otherSig     = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		unstated     = "where its adapter did not say what it gave the application there"
	)
	base := learnRecorded("ref", 0, "GET", "/", "", nil, "").Spec.ReqTimestampMock

	assertSubsequentLearnSucceeds := func(t *testing.T, tr *learn.Tracker, ctx context.Context, h *HTTP, n learnNoise, opts models.OutgoingOptions, liveVal string, served ...*models.Mock) {
		t.Helper()
		call := learnRecorded("mock-next", 5*time.Second, "POST", "/v1/orders", `{"sig":"`+recSig+`"}`, nil, `{"ok":true}`)
		db := &learnDb{perTest: []*models.Mock{call}, mockMemDb: mockMemDb{mocks: served}}
		got, miss, err := h.learnMatch(ctx, live("POST", "/v1/orders", `{"sig":"`+liveVal+`"}`, nil), db, n, opts)
		if err != nil {
			t.Fatalf("subsequent learnMatch err = %v", err)
		}
		if got == nil || miss != nil {
			t.Fatalf("subsequent learnMatch refused (served=%v miss=%+v); want learned cleanly without unstated-view poison", got, miss)
		}
	}

	t.Run("open_at_stop_fault_in_learn_round", func(t *testing.T) {
		h, n, opts := learnOn(t)
		const pollReq = "POST /v1/poll HTTP/1.1\r\nHost: queue.example\r\nContent-Length: 10\r\n\r\n{\"wait\":1}"
		m := &models.Mock{
			Name: "mock-poll-open",
			Kind: models.HTTP,
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     "POST",
					URL:        "http://queue.example/v1/poll",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "queue.example", "Content-Length": "10"},
					Body:       `{"wait":1}`,
				},
				Fault: &models.Fault{
					Kind:       models.FaultTimeout,
					OpenAtStop: true,
					Observed:   "no answer by the recording's end",
				},
			},
		}

		tr := learn.NewTracker()
		tr.Begin()
		marks := newIdleMarks()
		ctx, cancel := context.WithCancel(learn.WithTracker(integrations.WithRequestHolder(context.Background(), marks), tr))
		t.Cleanup(cancel)

		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(pollReq)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(pollReq)); err != nil {
			t.Fatal(err)
		}

		core, logs := observer.New(zapcore.InfoLevel)
		h.Logger = zap.New(core)
		db := &observedFaultDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
			observe:   tr.ServedMock,
		}
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(pollReq), proxy, nil, db, opts)
			_ = proxy.Close()
			done <- err
		}()

		got, rerr := readsThenNothing(app, "", 150*time.Millisecond)
		if got != "" || !errors.Is(rerr, os.ErrDeadlineExceeded) {
			t.Fatalf("app read %q, %v; want 0 bytes held open", got, rerr)
		}
		awaitServed(t, logs)

		// While the open-at-stop fault is still held open, subsequent learning
		// in the same run must see mock-poll-open's view stated (not poisoned).
		if first, last := tr.Placed().Order.Of(m); first == 0 || last == 0 {
			t.Fatalf("expected mock-poll-open to be marked served in tracker (span=%d..%d)", first, last)
		}
		assertSubsequentLearnSucceeds(t, tr, ctx, h, n, opts, otherSig, m)

		if err := app.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		select {
		case derr := <-done:
			if derr != nil {
				t.Fatalf("decodeHTTP after app FIN = %v, want nil", derr)
			}
		case <-time.After(time.Second):
			t.Fatal("decodeHTTP did not return within 1s after app FIN")
		}
		tr.End()
	})

	t.Run("regular_fault_served_via_match", func(t *testing.T) {
		h, n, learnOpts := learnOn(t)
		const reqWire = "GET /v1/events HTTP/1.1\r\nHost: queue.example\r\n\r\n"
		m := &models.Mock{
			Name:         "mock-fault-eof",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     "GET",
					URL:        "http://queue.example/v1/events",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "queue.example"},
				},
				Fault: &models.Fault{
					Kind:     models.FaultEOF,
					Observed: "upstream closed before headers",
				},
			},
		}

		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)

		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(reqWire)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(reqWire)); err != nil {
			t.Fatal(err)
		}

		db := &observedFaultDb{
			mockMemDb: mockMemDb{mocks: []*models.Mock{m}, updateUnFilteredReturn: true},
			observe:   tr.ServedMock,
		}
		if err := h.decodeHTTP(ctx, []byte(reqWire), proxy, nil, db, models.OutgoingOptions{}); err != nil {
			t.Fatalf("decodeHTTP fault EOF = %v, want nil", err)
		}
		_ = proxy.Close()
		tr.End()

		tr.Begin()
		assertSubsequentLearnSucceeds(t, tr, ctx, h, n, learnOpts, otherSig, m)
		tr.End()
	})

	t.Run("async_engine_fault_and_normal_deliveries", func(t *testing.T) {
		for _, withFault := range []bool{true, false} {
			name := "normal_delivery"
			if withFault {
				name = "fault_delivery"
			}
			t.Run(name, func(t *testing.T) {
				h, n, learnOpts := learnOn(t)
				const reqWire = "GET /v1/stream HTTP/1.1\r\nHost: queue.example\r\nX-Trace: " + asyncLiveSig + "\r\n\r\n"
				epoch := &models.Mock{
					Name:         "mock-async-" + name,
					Kind:         models.HTTP,
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
					Spec: models.MockSpec{
						Async:            &models.AsyncMeta{Lane: "stream-poll", Seq: 1, AnchorPos: 0},
						ReqTimestampMock: base,
						ResTimestampMock: base.Add(time.Millisecond),
						HTTPReq: &models.HTTPReq{
							Method:     "GET",
							URL:        "http://queue.example/v1/stream",
							ProtoMajor: 1,
							ProtoMinor: 1,
							Header:     map[string]string{"Host": "queue.example", "X-Trace": asyncRecSig},
						},
						HTTPResp: &models.HTTPResp{
							StatusCode: 200,
							ProtoMajor: 1,
							ProtoMinor: 1,
							Header:     map[string]string{"Content-Type": "application/json"},
							Body:       `{"items":[]}`,
						},
					},
				}
				if withFault {
					epoch.Spec.HTTPResp = &models.HTTPResp{}
					epoch.Spec.Fault = &models.Fault{
						Kind:     models.FaultEOF,
						Observed: "upstream closed before headers",
					}
				}
				eng := async.NewEngine(
					h.Logger,
					[]models.AsyncLane{{
						Name:       "stream-poll",
						Type:       "httpPoll",
						ThrottleMs: 10,
						Match:      map[string]string{"pathRegex": "^/v1/stream$"},
					}},
					map[string]async.AsyncParser{"http": h},
				)
				eng.Load([]*models.Mock{epoch})
				h.SetAsyncEngine(eng)

				tr := learn.NewTracker()
				tr.Begin()
				ctx := learn.WithTracker(context.Background(), tr)

				app, proxy := tcpPair(t)
				t.Cleanup(func() { _ = app.Close() })
				if _, err := app.Write([]byte(reqWire)); err != nil {
					t.Fatal(err)
				}
				if _, err := readFullConn(proxy, len(reqWire)); err != nil {
					t.Fatal(err)
				}

				done := make(chan error, 1)
				go func() {
					err := h.decodeHTTP(ctx, []byte(reqWire), proxy, nil, &mockMemDb{}, learnOpts)
					_ = proxy.Close()
					done <- err
				}()
				if !withFault {
					br := bufio.NewReader(app)
					respLine, err := br.ReadString('\n')
					if err != nil || !strings.Contains(respLine, "200") {
						t.Fatalf("async normal response line = %q, err = %v; want 200", respLine, err)
					}
					_ = app.Close()
				}
				select {
				case derr := <-done:
					if derr != nil {
						t.Fatalf("decodeHTTP async %s = %v, want nil", name, derr)
					}
				case <-time.After(time.Second):
					t.Fatalf("decodeHTTP async %s timed out", name)
				}

				// Verify the async serve was registered and stated with its live view.
				if first, last := tr.Placed().Order.Of(epoch); first == 0 || last == 0 {
					t.Fatalf("async %s: expected serve registered in tracker (span=%d..%d)", name, first, last)
				}
				tr.End()

				tr.Begin()
				assertSubsequentLearnSucceeds(t, tr, ctx, h, n, learnOpts, otherSig, epoch)
				tr.End()
			})
		}
	})

	t.Run("variable_mock_preserves_distinct_rendered_views", func(t *testing.T) {
		const (
			recUUID   = "11111111-1111-4111-8111-111111111111"
			liveUUID1 = "22222222-2222-4222-8222-222222222222"
			liveUUID2 = "33333333-3333-4333-8333-333333333333"
		)
		h, n, learnOpts := learnOn(t)
		m := &models.Mock{
			Name:         "mock-var-echo",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     "POST",
					URL:        "http://api.example/v1/echo",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "api.example", "Content-Type": "application/json"},
					Body:       `{"nonce":"` + recUUID + `"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"echo":"` + recUUID + `"}`,
				},
				Variables: models.MockVariables{
					"nonce": {
						Recorded: recUUID,
						Bind:     "body.nonce",
						Answer:   []string{"body.echo"},
						Echo:     true,
					},
				},
			},
		}

		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)
		db := &observedVarDb{
			varDb:   varDb{session: []*models.Mock{m}},
			observe: tr.ServedMock,
		}

		serveEcho := func(nonce string) {
			t.Helper()
			body := `{"nonce":"` + nonce + `"}`
			reqWire := fmt.Sprintf("POST /v1/echo HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			app, proxy := tcpPair(t)
			t.Cleanup(func() { _ = app.Close() })
			if _, err := app.Write([]byte(reqWire)); err != nil {
				t.Fatal(err)
			}
			if _, err := readFullConn(proxy, len(reqWire)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				err := h.decodeHTTP(ctx, []byte(reqWire), proxy, nil, db, models.OutgoingOptions{})
				_ = proxy.Close()
				done <- err
			}()
			if err := app.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			rawResp, err := io.ReadAll(app)
			if err != nil {
				t.Fatalf("read echoed response: %v", err)
			}
			if !strings.Contains(string(rawResp), nonce) {
				t.Fatalf("echoed response %q missing rendered nonce %q", string(rawResp), nonce)
			}
			select {
			case derr := <-done:
				if derr != nil {
					t.Fatalf("decodeHTTP echo serve = %v, want nil", derr)
				}
			case <-time.After(time.Second):
				t.Fatal("decodeHTTP echo serve timed out")
			}
		}

		serveEcho(liveUUID1)
		serveEcho(liveUUID2)

		// Unrelated call learns cleanly (proves both serves were stated 1:1).
		assertSubsequentLearnSucceeds(t, tr, ctx, h, n, learnOpts, otherSig, m)

		// A later call sending serve 2's rendered UUID must be refused naming
		// mock-var-echo: if both serves collided on recordedAnswerKey, serve 2's
		// rendered view would be dropped and this check would falsely learn.
		call := learnRecorded("mock-after-echo", 5*time.Second, "POST", "/v1/consume", `{"ref":"`+recSig+`"}`, nil, `{"ok":true}`)
		got, miss, err := h.learnMatch(ctx, live("POST", "/v1/consume", `{"ref":"`+liveUUID2+`"}`, nil), &learnDb{perTest: []*models.Mock{call}, mockMemDb: mockMemDb{mocks: []*models.Mock{m}}}, n, learnOpts)
		if err != nil {
			t.Fatalf("learnMatch after echo serves err = %v", err)
		}
		if got != nil || miss == nil || !strings.Contains(miss.res.Why, "mock-var-echo") {
			t.Fatalf("serve 2 rendered view was not preserved: served=%v miss=%+v; want refused naming mock-var-echo", got, miss)
		}
		tr.End()
	})

	t.Run("read_through_serve_states_view", func(t *testing.T) {
		h, n, learnOpts := learnOn(t)
		const reqWire = "GET /v1/flags HTTP/1.1\r\nHost: config.example\r\n\r\n"
		rt := &models.Mock{
			Version:      models.Version("api.keploy.io/v1beta2"),
			Name:         "mock-rt-flags",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                        "mocks",
					models.MetadataReadThroughKey: models.MetadataReadThroughValue,
				},
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     "GET",
					URL:        "http://config.example/v1/flags",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "config.example"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"enabled":true}`,
				},
			},
		}

		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)

		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(reqWire)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(reqWire)); err != nil {
			t.Fatal(err)
		}

		db := &observedReadThroughDb{
			observedFaultDb: observedFaultDb{observe: tr.ServedMock},
			readThrough:     []*models.Mock{rt},
		}
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(reqWire), proxy, nil, db, learnOpts)
			_ = proxy.Close()
			done <- err
		}()
		if err := app.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		rawResp, err := io.ReadAll(app)
		if err != nil {
			t.Fatalf("read read-through response: %v", err)
		}
		if !strings.Contains(string(rawResp), `"enabled":true`) {
			t.Fatalf("read-through response %q missing expected body", string(rawResp))
		}
		select {
		case derr := <-done:
			if derr != nil {
				t.Fatalf("decodeHTTP read-through = %v, want nil", derr)
			}
		case <-time.After(time.Second):
			t.Fatal("decodeHTTP read-through timed out")
		}

		if first, last := tr.Placed().Order.Of(rt); first == 0 || last == 0 {
			t.Fatalf("expected mock-rt-flags registered in tracker (span=%d..%d)", first, last)
		}
		assertSubsequentLearnSucceeds(t, tr, ctx, h, n, learnOpts, otherSig, rt)
		tr.End()
	})

	t.Run("full_round_variables_serve_states_view", func(t *testing.T) {
		const (
			varRecSig  = "4444444444444444444444444444444444444444444444444444444444444444"
			varLiveSig = "5555555555555555555555555555555555555555555555555555555555555555"
		)
		h, n, learnOpts := learnOn(t)
		m := &models.Mock{
			Name:         "mock-var-issue",
			Kind:         models.HTTP,
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     "POST",
					URL:        "http://api.example/v1/issue",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Host": "api.example", "Content-Type": "application/json"},
					Body:       `{"nonce":"` + varRecSig + `"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"issued":"` + varRecSig + `"}`,
				},
				Variables: models.MockVariables{
					"nonce": {
						Recorded: varRecSig,
						Bind:     "body.nonce",
						Answer:   []string{"body.issued"},
					},
				},
			},
		}

		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)

		body := `{"nonce":"` + varLiveSig + `"}`
		reqWire := fmt.Sprintf("POST /v1/issue HTTP/1.1\r\nHost: api.example\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		app, proxy := tcpPair(t)
		t.Cleanup(func() { _ = app.Close() })
		if _, err := app.Write([]byte(reqWire)); err != nil {
			t.Fatal(err)
		}
		if _, err := readFullConn(proxy, len(reqWire)); err != nil {
			t.Fatal(err)
		}

		db := &observedVarDb{
			varDb:   varDb{perTest: []*models.Mock{m}},
			observe: tr.ServedMock,
		}
		done := make(chan error, 1)
		go func() {
			err := h.decodeHTTP(ctx, []byte(reqWire), proxy, nil, db, learnOpts)
			_ = proxy.Close()
			done <- err
		}()
		if err := app.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		rawResp, err := io.ReadAll(app)
		if err != nil {
			t.Fatalf("read variable-pass response: %v", err)
		}
		if !strings.Contains(string(rawResp), varLiveSig) {
			t.Fatalf("variable-pass response %q missing rendered value %q", string(rawResp), varLiveSig)
		}
		select {
		case derr := <-done:
			if derr != nil {
				t.Fatalf("decodeHTTP fullRoundVariables = %v, want nil", derr)
			}
		case <-time.After(time.Second):
			t.Fatal("decodeHTTP fullRoundVariables timed out")
		}

		if first, last := tr.Placed().Order.Of(m); first == 0 || last == 0 {
			t.Fatalf("expected mock-var-issue registered in tracker (span=%d..%d)", first, last)
		}
		// Unrelated call learns cleanly (proves fullRoundVariables stated the view).
		assertSubsequentLearnSucceeds(t, tr, ctx, h, n, learnOpts, otherSig, m)

		// Later call echoing the rendered variable value must be refused naming
		// mock-var-issue (proves the rendered response view was stated).
		call := learnRecorded("mock-after-var", 5*time.Second, "POST", "/v1/consume", `{"ref":"`+recSig+`"}`, nil, `{"ok":true}`)
		got, miss, err := h.learnMatch(ctx, live("POST", "/v1/consume", `{"ref":"`+varLiveSig+`"}`, nil), &learnDb{perTest: []*models.Mock{call}, mockMemDb: mockMemDb{mocks: []*models.Mock{m}}}, n, learnOpts)
		if err != nil {
			t.Fatalf("learnMatch after variable-pass serve err = %v", err)
		}
		if got != nil || miss == nil || !strings.Contains(miss.res.Why, "mock-var-issue") {
			t.Fatalf("variable-pass rendered view was not stated: served=%v miss=%+v; want refused naming mock-var-issue", got, miss)
		}
		tr.End()
	})

	t.Run("fail_closed_unstated_mock_still_refuses", func(t *testing.T) {
		h, n, opts := learnOn(t)
		rawMock := learnRecorded("mock-unstated", time.Second, "POST", "/v1/poll", `{"wait":1}`, nil, `{}`)
		call := learnRecorded("mock-next", 2*time.Second, "POST", "/v1/orders", `{"sig":"`+recSig+`"}`, nil, `{"ok":true}`)
		tr := learn.NewTracker()
		ctx := learn.WithTracker(context.Background(), tr)
		tr.Begin()
		tr.ServedMock(rawMock) // served without stating view -> must stay fail-closed
		tr.End()
		tr.Begin()
		got, miss, err := h.learnMatch(ctx, live("POST", "/v1/orders", `{"sig":"`+otherSig+`"}`, nil), &learnDb{perTest: []*models.Mock{call}, mockMemDb: mockMemDb{mocks: []*models.Mock{rawMock}}}, n, opts)
		if err != nil {
			t.Fatal(err)
		}
		if got != nil || miss == nil || !strings.Contains(miss.res.Why, "mock-unstated") || !strings.Contains(miss.res.Why, unstated) {
			t.Fatalf("FALSE GREEN? unstated mock served=%v miss=%+v; want refused naming mock-unstated and %q", got, miss, unstated)
		}
		tr.End()
	})
}
