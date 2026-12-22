package proxy

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestExactOwnRepeatReServe_HTTP verifies the consistent exact own-repeat
// re-serve rule for HTTP/1 under exact serving:
//   - An identical repeat of a mock already consumed by the SAME open test is
//     re-served (never stealing a background/pool mock or another test's mock).
//   - A non-identical extra call (different path, query, header, or body) is
//     NOT re-served and misses with 502.
//   - Once the open test closes or another test opens, the previous test's
//     consumed mock is NEVER re-served.
func TestExactOwnRepeatReServe_HTTP(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	p := startedDrainProxy(t, 20)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p.setMockManager(mm)
	t.Cleanup(func() { p.setMockManager(nil) })

	own := makeHTTPRespMock("m-own-1", "POST", "api.local", "/v1/items?k=1", map[string]string{"X-Req": "v1"}, `{"a":1}`, `{"from":"own"}`, nil, models.LifetimePerTest, t0.Add(time.Second))
	poolCopy := makeHTTPRespMock("m-pool-1", "POST", "api.local", "/v1/items?k=1", map[string]string{"X-Req": "v1"}, `{"a":1}`, `{"from":"pool"}`, nil, models.LifetimePerTest, t0)
	otherTest := makeHTTPRespMock("m-other-1", "POST", "api.local", "/v1/items?k=1", map[string]string{"X-Req": "v1"}, `{"a":1}`, `{"from":"other"}`, nil, models.LifetimePerTest, t0.Add(5*time.Second))

	mm.SetMocksWithWindow(nil, []*models.Mock{poolCopy, own, otherTest}, models.BaseTime, t0.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(500 * time.Millisecond), End: t0.Add(2 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(4 * time.Second), End: t0.Add(6 * time.Second)},
	})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{poolCopy.Name}, nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{poolCopy.Name})
	mm.ServeExactTest("test-1", []*models.Mock{roundMock(mm, own.Name)})
	p.ContinueTestErrorCapture()

	exactReq := "POST /v1/items?k=1 HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nX-Req: v1\r\nContent-Length: 7\r\n\r\n{\"a\":1}"
	// Call 1 consumes own.
	code1, body1 := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{}, exactReq)
	if code1 != http.StatusOK || body1 != `{"from":"own"}` {
		t.Fatalf("call 1 = (%d, %q), want (200, own)", code1, body1)
	}
	// Call 2 & 3: identical repeats of open test's own consumed mock -> re-served!
	for i := 2; i <= 3; i++ {
		code, body := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{}, exactReq)
		if code != http.StatusOK || body != `{"from":"own"}` {
			t.Fatalf("repeat call %d = (%d, %q), want (200, own)", i, code, body)
		}
	}
	if mm.MockSpent(poolCopy.Name) {
		t.Fatal("exact own-repeat stole the background pool copy")
	}

	// Non-identical extra calls (different body, query, header, path) MUST miss!
	nonIdentical := []struct {
		name string
		raw  string
	}{
		{"diff_body", "POST /v1/items?k=1 HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nX-Req: v1\r\nContent-Length: 7\r\n\r\n{\"a\":2}"},
		{"diff_query", "POST /v1/items?k=2 HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nX-Req: v1\r\nContent-Length: 7\r\n\r\n{\"a\":1}"},
		{"diff_header", "POST /v1/items?k=1 HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nX-Req: v2\r\nContent-Length: 7\r\n\r\n{\"a\":1}"},
		{"diff_path", "POST /v1/other?k=1 HTTP/1.1\r\nHost: api.local\r\nContent-Type: application/json\r\nX-Req: v1\r\nContent-Length: 7\r\n\r\n{\"a\":1}"},
	}
	for _, tc := range nonIdentical {
		t.Run(tc.name, func(t *testing.T) {
			code, _ := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{}, tc.raw)
			if code != http.StatusBadGateway {
				t.Fatalf("%s unexpectedly answered with %d, want 502", tc.name, code)
			}
		})
	}

	// Once test-2 opens with no owned mocks, test-1's consumed mock is NEVER
	// re-served (poolCopy answers instead, not own).
	mm.ServeExactTest("test-2", nil)
	codeT2, bodyT2 := r3SendVia(t, context.Background(), httpint.New(zap.NewNop()), p, mm, models.OutgoingOptions{}, exactReq)
	if codeT2 != http.StatusOK || bodyT2 != `{"from":"pool"}` {
		t.Fatalf("test-2 call = (%d, %q), want (200, pool) — test-1's consumed mock must not leak into test-2", codeT2, bodyT2)
	}
}

// TestExactOwnRepeatReServe_Generic verifies the consistent exact own-repeat
// re-serve rule for Generic TCP exchanges under exact serving.
func TestExactOwnRepeatReServe_Generic(t *testing.T) {
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	makeGen := func(name, req, resp string, at time.Time) *models.Mock {
		mk := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
		mk.TestModeInfo.Lifetime = models.LifetimePerTest
		mk.TestModeInfo.LifetimeDerived = true
		return mk
	}
	own := makeGen("gen-own", "PING-1\n", "PONG-OWN\n", t0.Add(time.Second))
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{own}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{roundMock(mm, own.Name)})

	sendGen := func(payload string) (string, error) {
		app, side := net.Pipe()
		defer func() { _ = app.Close() }()
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "1")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "2")
		errCh := make(chan error, 1)
		go func() {
			errCh <- generic.New(zap.NewNop()).MockOutgoing(ctx, side, &models.ConditionalDstCfg{Addr: "127.0.0.1", Port: 6379}, mm, models.OutgoingOptions{})
			_ = side.Close()
		}()
		if _, err := app.Write([]byte(payload)); err != nil {
			return "", err
		}
		_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 64)
		n, rerr := app.Read(buf)
		_ = app.Close()
		merr := <-errCh
		if n > 0 {
			return string(buf[:n]), nil
		}
		if merr != nil {
			return "", merr
		}
		return "", rerr
	}

	// Call 1 consumes gen-own.
	if got, err := sendGen("PING-1\n"); err != nil || got != "PONG-OWN\n" {
		t.Fatalf("call 1 = (%q, %v), want (PONG-OWN, nil)", got, err)
	}
	// Call 2: exact repeat of open test's consumed mock -> re-served!
	if got, err := sendGen("PING-1\n"); err != nil || got != "PONG-OWN\n" {
		t.Fatalf("repeat call 2 = (%q, %v), want (PONG-OWN, nil)", got, err)
	}
	// Call 3: non-identical exchange -> MUST miss!
	if got, err := sendGen("PING-2\n"); err == nil || got != "" {
		t.Fatalf("non-identical call = (%q, %v), want miss error", got, err)
	}
	// Once test-2 opens with no owned mocks, test-1's consumed mock is NOT re-served!
	mm.ServeExactTest("test-2", nil)
	if got, err := sendGen("PING-1\n"); err == nil || got != "" {
		t.Fatalf("test-2 call = (%q, %v), want miss (test-1 consumed mock must not leak)", got, err)
	}
}
