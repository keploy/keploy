package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func makeRealStoreHTTPMock(name, method, host, path string, hdrs map[string]string, reqBody, respBody string, at time.Time) *models.Mock {
	h := map[string]string{
		"Host":       host,
		"Connection": "close",
	}
	for k, v := range hdrs {
		h[k] = v
	}
	if reqBody != "" {
		h["Content-Length"] = strconv.Itoa(len(reqBody))
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + path,
				Header:     h,
				Body:       reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: http.StatusOK,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
		},
	}
}

func sendRealStoreHTTP(t *testing.T, parser integrations.Integrations, db integrations.MockMemDb, method, host, path string, hdrs map[string]string, body string) (int, string) {
	t.Helper()
	return sendRealStoreHTTPWithOpts(t, parser, db, models.OutgoingOptions{Mocking: true}, method, host, path, hdrs, body)
}

func sendRealStoreHTTPWithOpts(t *testing.T, parser integrations.Integrations, db integrations.MockMemDb, opts models.OutgoingOptions, method, host, path string, hdrs map[string]string, body string) (int, string) {
	t.Helper()
	return sendRealStoreHTTPWithCtx(t, t.Context(), parser, db, opts, method, host, path, hdrs, body)
}

func sendRealStoreHTTPWithCtx(t *testing.T, baseCtx context.Context, parser integrations.Integrations, db integrations.MockMemDb, opts models.OutgoingOptions, method, host, path string, hdrs map[string]string, body string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "2")

	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	done := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		opts.Mocking = true
		done <- parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Port: 80}, db, opts)
	}()

	var raw strings.Builder
	raw.WriteString(method)
	raw.WriteString(" ")
	raw.WriteString(path)
	raw.WriteString(" HTTP/1.1\r\n")
	raw.WriteString("Host: ")
	raw.WriteString(host)
	raw.WriteString("\r\n")
	for k, v := range hdrs {
		raw.WriteString(k)
		raw.WriteString(": ")
		raw.WriteString(v)
		raw.WriteString("\r\n")
	}
	if body != "" {
		raw.WriteString("Content-Length: ")
		raw.WriteString(strconv.Itoa(len(body)))
		raw.WriteString("\r\n")
	}
	raw.WriteString("Connection: close\r\n\r\n")
	raw.WriteString(body)

	if _, err := io.WriteString(clientConn, raw.String()); err != nil {
		_ = clientConn.Close()
		mockErr := <-done
		t.Fatalf("write HTTP request failed: %v (mockErr=%v)", err, mockErr)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		_ = clientConn.Close()
		mockErr := <-done
		t.Fatalf("read HTTP response failed: %v (mockErr=%v)", err, mockErr)
	}
	respBytes, _ := io.ReadAll(resp.Body)
	status := resp.StatusCode
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return status, string(respBytes)
}

func TestStrictHTTP_RealMockManagerServeExactTest(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("same_get_twice_sequential_and_refreshed_login_token", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		rec := makeRealStoreHTTPMock(
			"mock-cfg-1",
			http.MethodGet,
			"cfg.local",
			"/config",
			map[string]string{"Authorization": "Bearer rec-tok-1"},
			"",
			`{"feature":true}`,
			t0.Add(time.Second),
		)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-repeat-seq", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		s1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config",
			map[string]string{"Authorization": "Bearer live-tok-1"}, "")
		if s1 != http.StatusOK || b1 != `{"feature":true}` {
			t.Fatalf("call 1 got (%d, %q), want (200, feature=true)", s1, b1)
		}
		// Second identical call in the same test (exact view marked own mock
		// ConsumeReuse and already consumed it): must still be answered.
		s2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config",
			map[string]string{"Authorization": "Bearer live-tok-1"}, "")
		if s2 != http.StatusOK || b2 != `{"feature":true}` {
			t.Fatalf("call 2 sequential repeat got (%d, %q), want (200, feature=true)", s2, b2)
		}
		// Third call with a different login token must NOT cross-serve the first
		// user's consumed response (prevents cross-user repeat-GET leakage).
		s3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config",
			map[string]string{"Authorization": "Bearer live-tok-other-user"}, "")
		if s3 == http.StatusOK {
			t.Fatalf("call 3 different-token repeat must be refused, got (200, %q)", b3)
		}
	})

	t.Run("same_get_twice_parallel", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		rec := makeRealStoreHTTPMock(
			"mock-cfg-par",
			http.MethodGet,
			"cfg.local",
			"/config",
			nil,
			"",
			`{"parallel":"ok"}`,
			t0.Add(time.Second),
		)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-repeat-par", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		start := make(chan struct{})
		type res struct {
			status int
			body   string
		}
		results := make([]res, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config", nil, "")
				results[idx] = res{status: st, body: body}
			}(i)
		}
		close(start)
		wg.Wait()
		for i, r := range results {
			if r.status != http.StatusOK || r.body != `{"parallel":"ok"}` {
				t.Fatalf("parallel call %d got (%d, %q), want (200, parallel=ok)", i, r.status, r.body)
			}
		}
	})

	t.Run("changed_body_refused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		rec := makeRealStoreHTTPMock(
			"mock-post-1",
			http.MethodPost,
			"api.local",
			"/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"item":"book"}`,
			`{"id":1}`,
			t0.Add(time.Second),
		)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-repeat-diff", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		s1, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/v1/orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`)
		if s1 != http.StatusOK {
			t.Fatalf("first POST status = %d, want 200", s1)
		}
		s2, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/v1/orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"pen"}`)
		if s2 != http.StatusBadGateway {
			t.Fatalf("changed-body POST status = %d, want 502", s2)
		}
	})

	t.Run("sqs_receive_message_never_repeated", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		sqsBody := "Action=ReceiveMessage&QueueUrl=https%3A%2F%2Fsqs.us-east-1.amazonaws.com%2F123%2Fq&Version=2012-11-05"
		rec := makeRealStoreHTTPMock(
			"mock-sqs-recv",
			http.MethodPost,
			"sqs.us-east-1.amazonaws.com",
			"/",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			sqsBody,
			`<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>m-1</MessageId><Body>job</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`,
			t0.Add(time.Second),
		)
		rec.TestModeInfo.Lifetime = models.LifetimePerTest
		if !models.IsMessageDelivery(rec) {
			t.Fatal("precondition: SQS ReceiveMessage mock must report IsMessageDelivery() == true")
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-repeat-sqs", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		s1, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "sqs.us-east-1.amazonaws.com", "/",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, sqsBody)
		if s1 != http.StatusOK {
			t.Fatalf("first SQS ReceiveMessage status = %d, want 200", s1)
		}
		s2, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "sqs.us-east-1.amazonaws.com", "/",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, sqsBody)
		if s2 != http.StatusBadGateway {
			t.Fatalf("second SQS ReceiveMessage must never repeat: status = %d, want 502", s2)
		}
	})

	t.Run("proven_switch_on_keeps_extra_call_refusal", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		rec := makeRealStoreHTTPMock(
			"mock-cfg-proven",
			http.MethodGet,
			"cfg.local",
			"/config",
			nil,
			"",
			`{"proven":true}`,
			t0.Add(time.Second),
		)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-repeat-proven", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		s1, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config", nil, "")
		if s1 != http.StatusOK {
			t.Fatalf("first call status = %d, want 200", s1)
		}
		s2, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config", nil, "")
		if s2 != http.StatusBadGateway {
			t.Fatalf("strict proven second call status = %d, want 502", s2)
		}
	})
}

// scopedSDKOutsidePoolStore wraps a real *MockManager with the OutsideTestPool
// contract for scoped SDK mock-replay suites (returning ok=true when
// ExactMatching is armed with no open scope, ok=false inside an open test scope
// or when unscoped).
type scopedSDKOutsidePoolStore struct {
	*MockManager
	scopedSuite bool
}

func (s *scopedSDKOutsidePoolStore) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	if !s.scopedSuite || !s.ExactMatchingArmed() || s.scopeIsOpen() {
		return nil, nil, false
	}
	f, _ := s.GetFilteredMocks()
	st, _ := s.GetStartupMocks()
	u, _ := s.GetUnFilteredMocks()
	pool := make([]*models.Mock, 0, len(f)+len(st)+len(u))
	seen := make(map[*models.Mock]struct{}, len(f)+len(st)+len(u))
	appendKind := func(ms []*models.Mock) {
		for _, m := range ms {
			if m == nil || (kind != "" && m.Kind != kind) {
				continue
			}
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			pool = append(pool, m)
		}
	}
	appendKind(f)
	appendKind(st)
	appendKind(u)
	return pool, nil, true
}

func (s *scopedSDKOutsidePoolStore) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	held, moved := s.MockManager.HoldToRound(call)
	return &heldOutsidePoolWrap{MockMemDb: held, parent: s}, moved
}

type heldOutsidePoolWrap struct {
	integrations.MockMemDb
	parent *scopedSDKOutsidePoolStore
}

func (w *heldOutsidePoolWrap) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	if t, ok := w.MockMemDb.(integrations.TrackerAheadTeller); ok && t.TrackerAhead() {
		return nil, nil, false
	}
	return w.parent.OutsideTestPool(kind)
}

func (w *heldOutsidePoolWrap) OutsideTestView() (bool, bool) {
	if v, ok := w.MockMemDb.(integrations.OutsideTestViewer); ok {
		return v.OutsideTestView()
	}
	return false, false
}

func (w *heldOutsidePoolWrap) TrackerAhead() bool {
	if t, ok := w.MockMemDb.(integrations.TrackerAheadTeller); ok {
		return t.TrackerAhead()
	}
	return false
}

func (w *heldOutsidePoolWrap) ExactMatchingArmed() bool {
	return w.parent.ExactMatchingArmed()
}

func (w *heldOutsidePoolWrap) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	if lp, ok := w.MockMemDb.(integrations.HeaderPreferencePairStore); ok {
		return lp.HeaderPreferencePairs()
	}
	return w.parent.HeaderPreferencePairs()
}

func TestStrictHTTP_RealMockManagerMockReplayOutsideTestPool(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)

	t.Run("scoped_sdk_mock_replay_outside_scope_served_inside_scope_refused", func(t *testing.T) {
		bootRec := makeRealStoreHTTPMock(
			"mock-consul-reg",
			http.MethodPut,
			"consul.local",
			"/v1/agent/service/register",
			map[string]string{"Content-Type": "application/json"},
			`{"ID":"svc-11111111-1111-4111-8111-111111111111","Name":"orders"}`,
			`{"registered":true}`,
			t0,
		)
		inTestRec := makeRealStoreHTTPMock(
			"mock-in-test-post",
			http.MethodPost,
			"orders.local",
			"/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"22222222-2222-4222-8222-222222222222","item":"book"}`,
			`{"order":"ok"}`,
			t0.Add(time.Second),
		)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow([]*models.Mock{bootRec, inTestRec}, nil, models.BaseTime, t0.Add(time.Hour))

		store := &scopedSDKOutsidePoolStore{MockManager: mm, scopedSuite: true}
		parser := httpint.New(zap.NewNop())

		// Outside any test scope on a scoped SDK mock-replay suite:
		// OutsideTestPool returns ok=true so a startup registration with a new
		// instance ID is answered by released selection.
		stBoot, bodyBoot := sendRealStoreHTTP(t, parser, store, http.MethodPut, "consul.local", "/v1/agent/service/register",
			map[string]string{"Content-Type": "application/json"},
			`{"ID":"svc-99999999-9999-4999-8999-999999999999","Name":"orders"}`)
		if stBoot != http.StatusOK || bodyBoot != `{"registered":true}` {
			t.Fatalf("scoped mock replay outside scope got (%d, %q), want (200, registered=true)", stBoot, bodyBoot)
		}

		// Inside an open test scope: OutsideTestPool returns ok=false, so a
		// changed body is refused strictly (502).
		mm.SetScopeMocks([]*models.Mock{inTestRec}, nil, true)
		stIn, _ := sendRealStoreHTTP(t, parser, store, http.MethodPost, "orders.local", "/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"22222222-2222-4222-8222-222222222222","item":"pen"}`)
		if stIn != http.StatusBadGateway {
			t.Fatalf("scoped mock replay inside open scope with changed body got %d, want 502", stIn)
		}
		// Exact body inside the open test scope succeeds.
		stInExact, bodyInExact := sendRealStoreHTTP(t, parser, store, http.MethodPost, "orders.local", "/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"22222222-2222-4222-8222-222222222222","item":"book"}`)
		if stInExact != http.StatusOK || bodyInExact != `{"order":"ok"}` {
			t.Fatalf("scoped mock replay inside open scope exact call got (%d, %q), want (200, order=ok)", stInExact, bodyInExact)
		}
		mm.SetScopeMocks(nil, nil, false)
	})

	t.Run("outside_test_pool_consumes_spent_recordings_in_order", func(t *testing.T) {
		rec1 := makeRealStoreHTTPMock(
			"mock-seq-1",
			http.MethodPost,
			"seq.local",
			"/nextval",
			map[string]string{"Content-Type": "application/json"},
			`{"seq":"orders"}`,
			`{"val":1}`,
			t0,
		)
		rec2 := makeRealStoreHTTPMock(
			"mock-seq-51",
			http.MethodPost,
			"seq.local",
			"/nextval",
			map[string]string{"Content-Type": "application/json"},
			`{"seq":"orders"}`,
			`{"val":51}`,
			t0.Add(time.Second),
		)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow([]*models.Mock{rec1, rec2}, nil, models.BaseTime, t0.Add(time.Hour))

		store := &scopedSDKOutsidePoolStore{MockManager: mm, scopedSuite: true}
		parser := httpint.New(zap.NewNop())

		s1, b1 := sendRealStoreHTTP(t, parser, store, http.MethodPost, "seq.local", "/nextval",
			map[string]string{"Content-Type": "application/json"}, `{"seq":"orders"}`)
		if s1 != http.StatusOK || b1 != `{"val":1}` {
			t.Fatalf("first outside-test call got (%d, %q), want (200, val=1)", s1, b1)
		}
		s2, b2 := sendRealStoreHTTP(t, parser, store, http.MethodPost, "seq.local", "/nextval",
			map[string]string{"Content-Type": "application/json"}, `{"seq":"orders"}`)
		if s2 != http.StatusOK || b2 != `{"val":51}` {
			t.Fatalf("second outside-test call got (%d, %q), want (200, val=51) — spent mock must not repeat", s2, b2)
		}
	})

	t.Run("unscoped_mock_replay_without_sdk_stays_strict", func(t *testing.T) {
		rec := makeRealStoreHTTPMock(
			"mock-unscoped-post",
			http.MethodPost,
			"orders.local",
			"/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"old-id","item":"book"}`,
			`{"ok":true}`,
			t0,
		)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, models.BaseTime, t0.Add(time.Hour))

		parser := httpint.New(zap.NewNop())
		stDiff, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "orders.local", "/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"new-id","item":"book"}`)
		if stDiff != http.StatusBadGateway {
			t.Fatalf("unscoped mock replay changed body got %d, want 502", stDiff)
		}
		stExact, bodyExact := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "orders.local", "/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":"old-id","item":"book"}`)
		if stExact != http.StatusOK || bodyExact != `{"ok":true}` {
			t.Fatalf("unscoped mock replay exact body got (%d, %q), want (200, ok=true)", stExact, bodyExact)
		}
	})

	t.Run("tracker_ahead_never_treated_as_outside_test", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetExactMatching(true)
		store := &scopedSDKOutsidePoolStore{MockManager: mm, scopedSuite: true}
		held, _ := store.HoldToRound(mm.MarkCallRound().WithTrackerAhead(true))
		if integrations.OutsideTestView(held) {
			t.Fatal("OutsideTestView must be false when call was marked with TrackerAhead=true")
		}
		if _, _, ok := integrations.OutsideTestPool(held, models.HTTP); ok {
			t.Fatal("OutsideTestPool must return ok=false when call was marked with TrackerAhead=true")
		}
	})
}

func TestStrictHTTP_RealMockManagerLoginPreference(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 24, 10, 10, 0, 0, time.UTC)

	t.Run("own_recording_with_renewed_token_beats_worker_with_exact_token", func(t *testing.T) {
		workerRec := makeRealStoreHTTPMock(
			"mock-worker-rates-t1",
			http.MethodGet,
			"rates.local",
			"/rates",
			map[string]string{"Authorization": "Bearer T1"},
			"",
			`{"source":"worker-old"}`,
			t0,
		)
		workerRec.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		workerRec.TestModeInfo.IsFiltered = false

		ownRec := makeRealStoreHTTPMock(
			"mock-own-rates-t2",
			http.MethodGet,
			"rates.local",
			"/rates",
			map[string]string{"Authorization": "Bearer T2"},
			"",
			`{"source":"own-test"}`,
			t0.Add(2*time.Second),
		)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-rates", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)}})
		mm.SetMocksWithWindow([]*models.Mock{ownRec}, []*models.Mock{workerRec}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactWorker([]string{workerRec.Name})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-rates", []*models.Mock{ownRec})

		parser := httpint.New(zap.NewNop())
		// Live sends T1 (exact match to worker, renewed vs own T2): the test's
		// own recording MUST win over the worker recording.
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "rates.local", "/rates",
			map[string]string{"Authorization": "Bearer T1"}, "")
		if st != http.StatusOK || body != `{"source":"own-test"}` {
			t.Fatalf("own recording with T2 vs worker with T1 got (%d, %q), want (200, own-test)", st, body)
		}
	})

	t.Run("mock_replay_one_live_token_walks_two_recorded_tokens_in_order", func(t *testing.T) {
		rec1 := makeRealStoreHTTPMock(
			"mock-order-pending",
			http.MethodGet,
			"orders.local",
			"/orders/7",
			map[string]string{"Authorization": "Bearer rec-A1"},
			"",
			`{"status":"pending"}`,
			t0,
		)
		rec1.TestModeInfo.Consume = models.ConsumeCursorSaturate
		rec1.TestModeInfo.Lifetime = models.LifetimePerTest
		rec1.TestModeInfo.IsFiltered = false

		rec2 := makeRealStoreHTTPMock(
			"mock-order-paid",
			http.MethodGet,
			"orders.local",
			"/orders/7",
			map[string]string{"Authorization": "Bearer rec-A2"},
			"",
			`{"status":"paid"}`,
			t0.Add(2*time.Second),
		)
		rec2.TestModeInfo.Consume = models.ConsumeCursorSaturate
		rec2.TestModeInfo.Lifetime = models.LifetimePerTest
		rec2.TestModeInfo.IsFiltered = false

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{rec1, rec2}, models.BaseTime, t0.Add(time.Hour))

		parser := httpint.New(zap.NewNop())
		// Both GETs carry the same live token L (e.g. same-second JWT or
		// non-renewed token in short replay): call 1 gets pending, call 2
		// advances to paid, call 3 stays on paid (v3.8.9 saturation).
		s1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "orders.local", "/orders/7",
			map[string]string{"Authorization": "Bearer live-L"}, "")
		if s1 != http.StatusOK || b1 != `{"status":"pending"}` {
			t.Fatalf("call 1 got (%d, %q), want (200, pending)", s1, b1)
		}
		s2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "orders.local", "/orders/7",
			map[string]string{"Authorization": "Bearer live-L"}, "")
		if s2 != http.StatusOK || b2 != `{"status":"paid"}` {
			t.Fatalf("call 2 got (%d, %q), want (200, paid)", s2, b2)
		}
		s3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "orders.local", "/orders/7",
			map[string]string{"Authorization": "Bearer live-L"}, "")
		if s3 != http.StatusOK || b3 != `{"status":"paid"}` {
			t.Fatalf("call 3 saturation got (%d, %q), want (200, paid)", s3, b3)
		}
	})

	t.Run("mock_replay_three_recorded_tokens_four_fresh_calls_walks_and_saturates_last", func(t *testing.T) {
		var mocks []*models.Mock
		for i := 1; i <= 3; i++ {
			m := makeRealStoreHTTPMock(
				"mock-poll-"+strconv.Itoa(i),
				http.MethodGet,
				"poll.local",
				"/status",
				map[string]string{"Authorization": "Bearer rec-T" + strconv.Itoa(i)},
				"",
				`{"step":`+strconv.Itoa(i)+`}`,
				t0.Add(time.Duration(i)*time.Second),
			)
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = false
			mocks = append(mocks, m)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))

		parser := httpint.New(zap.NewNop())
		want := []string{`{"step":1}`, `{"step":2}`, `{"step":3}`, `{"step":3}`}
		for i, w := range want {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "poll.local", "/status",
				map[string]string{"Authorization": "Bearer live-L" + strconv.Itoa(i+1)}, "")
			if st != http.StatusOK || body != w {
				t.Fatalf("call %d got (%d, %q), want (200, %s)", i+1, st, body, w)
			}
		}
	})

	t.Run("two_users_stay_separate_in_exact_view_and_mock_replay", func(t *testing.T) {
		alice := makeRealStoreHTTPMock(
			"mock-user-alice",
			http.MethodGet,
			"profile.local",
			"/me",
			map[string]string{"Authorization": "Bearer rec-alice"},
			"",
			`{"user":"alice"}`,
			t0,
		)
		bob := makeRealStoreHTTPMock(
			"mock-user-bob",
			http.MethodGet,
			"profile.local",
			"/me",
			map[string]string{"Authorization": "Bearer rec-bob"},
			"",
			`{"user":"bob"}`,
			t0.Add(time.Second),
		)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{alice, bob}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-two-users", []*models.Mock{alice, bob})

		parser := httpint.New(zap.NewNop())
		sA, bA := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "profile.local", "/me",
			map[string]string{"Authorization": "Bearer live-alice"}, "")
		if sA != http.StatusOK || bA != `{"user":"alice"}` {
			t.Fatalf("alice got (%d, %q), want (200, alice)", sA, bA)
		}
		sB, bB := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "profile.local", "/me",
			map[string]string{"Authorization": "Bearer live-bob"}, "")
		if sB != http.StatusOK || bB != `{"user":"bob"}` {
			t.Fatalf("bob got (%d, %q), want (200, bob)", sB, bB)
		}
	})
}

// TestStrictHTTP_RealMockManager_OutsidePoolRevisionCacheZeroRebuilds verifies
// that outside-of-test HTTP matching caches the store's pool by
// OutsidePoolRevision(models.HTTP), builds the index once across 1,000
// start-up calls (never rebuilding on keeping-door consumes), orders by
// record time (so gap polls return 3,3,3,3 rather than reversing to 3,2,1,1),
// preserves the same-host-first rule, and drops its per-set cache on restage
// and Close.
func TestStrictHTTP_RealMockManager_OutsidePoolRevisionCacheZeroRebuilds(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	mkPoll := func(name, host, path, body string, off time.Duration) *models.Mock {
		m := makeRealStoreHTTPMock(name, http.MethodGet, host, path, nil, "", body, t0.Add(off))
		m.DeriveLifetime()
		return m
	}
	p1 := mkPoll("ot-poll-1", "flags.local", "/flags", `{"v":1}`, 10*time.Millisecond)
	p2 := mkPoll("ot-poll-2", "flags.local", "/flags", `{"v":2}`, 20*time.Millisecond)
	p3 := mkPoll("ot-poll-3", "flags.local", "/flags", `{"v":3}`, 30*time.Millisecond)
	hOther := mkPoll("ot-poll-other", "other.local", "/flags", `{"v":"other"}`, 5*time.Millisecond)
	// Also stage two delete-door (LifetimePerTest, non-cursor) recordings at
	// app start to prove filterOutsideBucket drops delete-door spends via
	// MockSpent without rebuilding the cached index or spinning on a spent mock.
	s1 := makeRealStoreHTTPMock("ot-single-1", http.MethodPost, "seq.local", "/init", nil, `{"step":1}`, `{"n":1}`, t0.Add(40*time.Millisecond))
	s1.TestModeInfo.Lifetime, s1.TestModeInfo.LifetimeDerived, s1.TestModeInfo.Consume = models.LifetimePerTest, true, models.ConsumeReuse
	s2 := makeRealStoreHTTPMock("ot-single-2", http.MethodPost, "seq.local", "/init", nil, `{"step":1}`, `{"n":2}`, t0.Add(50*time.Millisecond))
	s2.TestModeInfo.Lifetime, s2.TestModeInfo.LifetimeDerived, s2.TestModeInfo.Consume = models.LifetimePerTest, true, models.ConsumeReuse
	t1Rec := mkPoll("ot-t1-rec", "orders.local", "/orders", `{"ok":true}`, 2*time.Second)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(time.Second))
	mm.SetMocksWithWindow([]*models.Mock{hOther, p1, p2, p3, s1, s2, t1Rec}, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"ot-poll-other", "ot-poll-1", "ot-poll-2", "ot-poll-3", "ot-single-1", "ot-single-2"})

	parser := httpint.New(zap.NewNop())
	buildsBefore := httpint.OutsidePoolIndexBuildCount()

	if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "seq.local", "/init", nil, `{"step":1}`); st != http.StatusOK || body != `{"n":1}` {
		t.Fatalf("delete-door init call 1 got (%d, %q), want (200, n=1)", st, body)
	}
	if st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "seq.local", "/init", nil, `{"step":1}`); st != http.StatusOK || body != `{"n":2}` {
		t.Fatalf("delete-door init call 2 got (%d, %q), want (200, n=2)", st, body)
	}

	for i := 0; i < 1000; i++ {
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "flags.local", "/flags", nil, "")
		want := `{"v":3}`
		switch i {
		case 0:
			want = `{"v":1}`
		case 1:
			want = `{"v":2}`
		}
		if st != http.StatusOK || body != want {
			t.Fatalf("startup poll %d got (%d, %q), want (200, %s)", i+1, st, body, want)
		}
	}
	buildsAfterStart := httpint.OutsidePoolIndexBuildCount() - buildsBefore
	if buildsAfterStart != 1 {
		t.Fatalf("expected exactly 1 OutsidePoolIndex build across 1,000 start-up calls, got %d", buildsAfterStart)
	}
	if got := parser.(*httpint.HTTP).OutsidePoolCacheLen(); got != 1 {
		t.Fatalf("expected 1 cached outside-pool entry before restage, got %d", got)
	}

	// Open test-1 then return to gap pool: OutsidePoolRevision bumps once,
	// store hands gap pool newest-first, cached index sorts by record time and
	// gap polls repeat v:3, v:3, v:3, v:3 (never reversing to 3,2,1,1).
	mm.ServeExactTest("tc-gap", []*models.Mock{t1Rec})
	mm.ServeExactPool(models.PoolKeyNone, []string{"ot-poll-other", "ot-poll-1", "ot-poll-2", "ot-poll-3"})
	for i := 0; i < 4; i++ {
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "flags.local", "/flags", nil, "")
		if st != http.StatusOK || body != `{"v":3}` {
			t.Fatalf("gap poll %d got (%d, %q), want (200, {\"v\":3})", i+1, st, body)
		}
	}
	if gapBuilds := httpint.OutsidePoolIndexBuildCount() - buildsBefore; gapBuilds != 2 {
		t.Fatalf("expected 1 rebuild on gap pool view install (total 2 builds), got %d", gapBuilds)
	}

	// Restage for next test set must drop the cached outside-pool entry.
	mm.ResetForReplaySession()
	if got := parser.(*httpint.HTTP).OutsidePoolCacheLen(); got != 0 {
		t.Fatalf("expected outside-pool cache dropped after ResetForReplaySession, got %d entries", got)
	}
}

// TestStrictHTTP_RealMockManager_KeepingDoorNonCursorAndExpectContinue proves:
//  1. Outside-of-test keeping-door mocks with ConsumeReuse (type: config) and
//     non-exact-body heartbeats walk 1, 2, 3, 3, 3 at start and 3, 3, 3, 3 in
//     between-test gaps without rebuilding the OutsidePoolRevision index.
//  2. An Expect: 100-continue call outside a test does not clobber the
//     WhenRestaged release slot, so ResetForReplaySession drops the cache to 0.
func TestStrictHTTP_RealMockManager_KeepingDoorNonCursorAndExpectContinue(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	hbResp1 := `{"ok":true,"at":"2026-12-24T09:59:30Z"}`
	hbResp2 := `{"ok":true,"at":"2026-12-24T09:59:40Z"}`
	hbResp3 := `{"ok":true,"at":"2026-12-24T09:59:50Z"}`
	cfg1 := makeRealStoreHTTPMock("cfg-hb-1", http.MethodPost, "hb.local", "/heartbeat",
		map[string]string{"Content-Type": "application/json"}, `{"nonce":"aaaa-aaaa"}`, hbResp1, t0.Add(-30*time.Second))
	cfg1.Spec.HTTPResp.Header["X-Request-Id"] = "hb-req-1"
	cfg2 := makeRealStoreHTTPMock("cfg-hb-2", http.MethodPost, "hb.local", "/heartbeat",
		map[string]string{"Content-Type": "application/json"}, `{"nonce":"bbbb-bbbb"}`, hbResp2, t0.Add(-20*time.Second))
	cfg2.Spec.HTTPResp.Header["X-Request-Id"] = "hb-req-2"
	cfg3 := makeRealStoreHTTPMock("cfg-hb-3", http.MethodPost, "hb.local", "/heartbeat",
		map[string]string{"Content-Type": "application/json"}, `{"nonce":"cccc-cccc"}`, hbResp3, t0.Add(-10*time.Second))
	cfg3.Spec.HTTPResp.Header["X-Request-Id"] = "hb-req-3"
	for _, m := range []*models.Mock{cfg1, cfg2, cfg3} {
		m.Spec.Metadata["type"] = "mocks"
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		m.TestModeInfo.LifetimeDerived = false
		m.DeriveLifetime()
	}
	t1 := makeRealStoreHTTPMock("tc-hb-1", http.MethodGet, "app.local", "/work", nil, "", `{"work":1}`, t0.Add(5*time.Second))

	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{cfg1, cfg2, cfg3}, t0, t0.Add(20*time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-hb", Start: t0, End: t0.Add(20 * time.Second)}})
	// At app start, cfg-hb-1..3 are data-free heartbeats (answers differ only
	// in server timestamp and X-Request-Id receipt header) outside the
	// single-use pool list so MarkMockAsUsed takes consumeOutsideKeeping.
	mm.ServeExactPool(models.PoolKeyNone, nil)

	parser := httpint.New(zap.NewNop())
	// Non-exact-body heartbeat polls (changing live nonce, strictly equal
	// distance to all 3 recorded nonces) with DisableStatefulMocks=true skip
	// cursorPickForOutside yet still advance 1, 2, 3, 3, 3 at start via
	// outsidePoolEntry's keeping-door tracker.
	nonStatefulOpts := models.OutgoingOptions{DisableStatefulMocks: true}
	liveNonces := []string{"dddd-dddd", "eeee-eeee", "ffff-ffff", "gggg-gggg", "hhhh-hhhh"}
	for i, nonce := range liveNonces {
		liveBody := `{"nonce":"` + nonce + `"}`
		st, body := sendRealStoreHTTPWithOpts(t, parser, mm, nonStatefulOpts, http.MethodPost, "hb.local", "/heartbeat",
			map[string]string{"Content-Type": "application/json"}, liveBody)
		want := hbResp3
		switch i {
		case 0:
			want = hbResp1
		case 1:
			want = hbResp2
		}
		if st != http.StatusOK || body != want {
			t.Fatalf("startup heartbeat %d got (%d, %q), want (200, %s)", i+1, st, body, want)
		}
	}

	// Return to between-test gap: store hands cfg-hb-3,2,1 newest-first; gap
	// polls must repeat hbResp3 even with DisableStatefulMocks.
	mm.ServeExactTest("tc-hb", []*models.Mock{t1})
	mm.ServeExactPool(models.PoolKeyNone, []string{"cfg-hb-1", "cfg-hb-2", "cfg-hb-3"})
	gapNonces := []string{"iiii-iiii", "jjjj-jjjj", "kkkk-kkkk", "llll-llll"}
	for i, nonce := range gapNonces {
		liveBody := `{"nonce":"` + nonce + `"}`
		st, body := sendRealStoreHTTPWithOpts(t, parser, mm, nonStatefulOpts, http.MethodPost, "hb.local", "/heartbeat",
			map[string]string{"Content-Type": "application/json"}, liveBody)
		if st != http.StatusOK || body != hbResp3 {
			t.Fatalf("gap heartbeat %d got (%d, %q), want (200, %s)", i+1, st, body, hbResp3)
		}
	}

	// Send an Expect: 100-continue call outside a test, then verify
	// ResetForReplaySession still drops the outside-pool cache cleanly (0 leaked).
	_, _ = sendRealStoreHTTP(t, parser, mm, http.MethodPost, "hb.local", "/heartbeat",
		map[string]string{"Content-Type": "application/json", "Expect": "100-continue"}, `{"seq":999}`)
	mm.ResetForReplaySession()
	if got := parser.(*httpint.HTTP).OutsidePoolCacheLen(); got != 0 {
		t.Fatalf("expected outside-pool cache dropped after Expect: 100-continue + ResetForReplaySession, got %d", got)
	}
}

// TestStrictHTTP_RealMockManager_TwoHostsArrayOrderPIIMaskedAndYAML proves:
//  1. Two hosts recording the same path with JSON arrays or PII-masked paths do
//     not falsely collide as ambiguous: same host wins first.
//  2. YAML-round-tripped recordings (yaml.Marshal -> yaml.Unmarshal) behave
//     identically to in-memory fixtures for real MockManager strict matching.
func TestStrictHTTP_RealMockManager_TwoHostsArrayOrderPIIMaskedAndYAML(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	roundTripYAML := func(m *models.Mock) *models.Mock {
		raw, err := yaml.Marshal(m)
		if err != nil {
			t.Fatalf("yaml.Marshal(%s): %v", m.Name, err)
		}
		var out models.Mock
		if err := yaml.Unmarshal(raw, &out); err != nil {
			t.Fatalf("yaml.Unmarshal(%s): %v", m.Name, err)
		}
		out.TestModeInfo = m.TestModeInfo
		return &out
	}

	t.Run("two_hosts_json_array_order_same_host_wins", func(t *testing.T) {
		mAlpha := roundTripYAML(makeRealStoreHTTPMock("arr-alpha", http.MethodPost, "alpha.local", "/v1/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[1,2]}`, `{"host":"alpha"}`, t0))
		mBeta := roundTripYAML(makeRealStoreHTTPMock("arr-beta", http.MethodPost, "beta.local", "/v1/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[1,2]}`, `{"host":"beta"}`, t0.Add(time.Second)))

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{mAlpha, mBeta}, nil, t0.Add(-time.Second), t0.Add(10*time.Second))
		mm.ServeExactTest("tc-2host-arr", []*models.Mock{mAlpha, mBeta})

		parser := httpint.New(zap.NewNop())
		// Call beta.local FIRST even though alpha.local was recorded earlier:
		// same-host priority must pick arr-beta ahead of earlier arr-alpha.
		st2, body2 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "beta.local", "/v1/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[2,1]}`)
		if st2 != http.StatusOK || body2 != `{"host":"beta"}` {
			t.Fatalf("two-host JSON array reorder beta.local got (%d, %q), want (200, beta)", st2, body2)
		}
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "alpha.local", "/v1/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[2,1]}`)
		if st != http.StatusOK || body != `{"host":"alpha"}` {
			t.Fatalf("two-host JSON array reorder alpha.local got (%d, %q), want (200, alpha)", st, body)
		}
	})

	t.Run("two_hosts_pii_masked_path_same_host_wins", func(t *testing.T) {
		mAlpha := makeRealStoreHTTPMock("pii-alpha", http.MethodGet, "alpha.local", "/v1/orgs/rec-org-a/info", nil, "", `{"host":"alpha"}`, t0)
		mBeta := makeRealStoreHTTPMock("pii-beta", http.MethodGet, "beta.local", "/v1/orgs/rec-org-b/info", nil, "", `{"host":"beta"}`, t0.Add(time.Second))
		mAlpha.Spec.Metadata["keployPII"] = "v1:masked"
		mBeta.Spec.Metadata["keployPII"] = "v1:masked"
		mAlpha = roundTripYAML(mAlpha)
		mBeta = roundTripYAML(mBeta)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{mAlpha, mBeta}, nil, t0.Add(-time.Second), t0.Add(10*time.Second))
		mm.ServeExactTest("tc-2host-pii", []*models.Mock{mAlpha, mBeta})

		parser := httpint.New(zap.NewNop())
		// Call beta.local FIRST even though alpha.local was recorded earlier:
		// same-host priority must pick pii-beta ahead of earlier pii-alpha.
		st2, body2 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "beta.local", "/v1/orgs/live-org-88/info", nil, "")
		if st2 != http.StatusOK || body2 != `{"host":"beta"}` {
			t.Fatalf("two-host PII masked path beta.local got (%d, %q), want (200, beta)", st2, body2)
		}
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "alpha.local", "/v1/orgs/live-org-99/info", nil, "")
		if st != http.StatusOK || body != `{"host":"alpha"}` {
			t.Fatalf("two-host PII masked path alpha.local got (%d, %q), want (200, alpha)", st, body)
		}
	})
}

// TestStrictHTTP_RealMockManager_AbsentHeaderExcusalAndPolicyRefusal proves
// that under the shared request-meaning header rule:
//  1. A learned / requestheader-excused absent header is excused (200).
//  2. A neverExcuseHeaders / policy-denied absent header is still refused (502).
//  3. A RequestMeaningHeader (Content-Type) value mismatch is still refused (502).
func TestStrictHTTP_RealMockManager_AbsentHeaderExcusalAndPolicyRefusal(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)

	mk := makeRealStoreHTTPMock("absent-excused", http.MethodPost, "orders.local", "/v1/orders",
		map[string]string{"Content-Type": "application/json", "X-Vendor-Span": "span-1"}, `{"id":1}`, `{"ok":true}`, t0)
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t0.Add(-time.Second), t0.Add(10*time.Second))
	mm.ServeExactTest("tc-absent-excused", []*models.Mock{mk})
	mm.SetOpenTestAbsentHeaderNames("tc-absent-excused", nil, nil, nil, []string{"x-vendor-span"})

	parser := httpint.New(zap.NewNop())
	opts := models.OutgoingOptions{
		DisableAutoHeaderNoise: true,
		NoiseConfig: map[string]map[string][]string{
			"requestheader": {"x-vendor-span": {}},
		},
	}
	st, body := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "orders.local", "/v1/orders",
		map[string]string{"Content-Type": "application/json"}, `{"id":1}`)
	if st != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("learned/requestheader absent header must be excused: got (%d, %q), want (200, ok)", st, body)
	}

	// Policy-denied absent header (X-Access-Key) must still be refused 502.
	mkDenied := makeRealStoreHTTPMock("absent-denied", http.MethodPost, "orders.local", "/v1/orders",
		map[string]string{"Content-Type": "application/json", "X-Access-Key": "secret-key"}, `{"id":2}`, `{"ok":true}`, t0)
	mm2 := NewMockManager(nil, nil, zap.NewNop())
	defer mm2.Close()
	mm2.SetMocksWithWindow([]*models.Mock{mkDenied}, nil, t0.Add(-time.Second), t0.Add(10*time.Second))
	mm2.ServeExactTest("tc-absent-denied", []*models.Mock{mkDenied})
	mm2.SetOpenTestAbsentHeaderNames("tc-absent-denied", nil, nil, nil, []string{"x-access-key"})

	stDenied, _ := sendRealStoreHTTPWithOpts(t, parser, mm2, opts, http.MethodPost, "orders.local", "/v1/orders",
		map[string]string{"Content-Type": "application/json"}, `{"id":2}`)
	if stDenied != http.StatusBadGateway {
		t.Fatalf("policy-denied absent header must be refused 502, got %d", stDenied)
	}

	// RequestMeaningHeader (Content-Type) value mismatch must still be refused 502.
	mkCT := makeRealStoreHTTPMock("absent-ct", http.MethodPost, "orders.local", "/v1/orders",
		map[string]string{"Content-Type": "application/json"}, `{"id":3}`, `{"ok":true}`, t0)
	mm3 := NewMockManager(nil, nil, zap.NewNop())
	defer mm3.Close()
	mm3.SetMocksWithWindow([]*models.Mock{mkCT}, nil, t0.Add(-time.Second), t0.Add(10*time.Second))
	mm3.ServeExactTest("tc-absent-ct", []*models.Mock{mkCT})
	stCT, _ := sendRealStoreHTTPWithOpts(t, parser, mm3, opts, http.MethodPost, "orders.local", "/v1/orders",
		map[string]string{"Content-Type": "text/plain"}, `{"id":3}`)
	if stCT != http.StatusBadGateway {
		t.Fatalf("RequestMeaningHeader Content-Type mismatch must be refused 502, got %d", stCT)
	}
}

// TestStrictHTTP_RealMockManager_StrictIndexExtraLiveHeaderAndStartupBoot proves:
//  1. An unauthenticated recording recorded before an Authorization-matching
//     recording does NOT short-circuit strictIndexed and steal the live
//     authorized request.
//  2. Two unowned startup boot recordings (503 then 200 before StartupCutoff)
//     are NOT deduplicated by strictIndexed so preferLatestStartupBoot serves 200.
func TestStrictHTTP_RealMockManager_StrictIndexExtraLiveHeaderAndStartupBoot(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Exercise the production !verifying fast-path in strictIndexedAdmit
	// (KEPLOY_EXACT_VIEW_VERIFY is unset in production customer runs).
	verify := exactViewVerify.Load()
	exactViewVerify.Store(false)
	t.Cleanup(func() { exactViewVerify.Store(verify) })

	t.Run("unauthenticated_before_authorized_serves_authorized", func(t *testing.T) {
		mGuest := makeRealStoreHTTPMock("auth-guest", http.MethodGet, "api.local", "/v1/profile",
			map[string]string{"Accept": "application/json"}, "", `{"role":"guest"}`, t0)
		mAlice := makeRealStoreHTTPMock("auth-alice", http.MethodGet, "api.local", "/v1/profile",
			map[string]string{"Accept": "application/json", "Authorization": "Bearer alice-token"}, "", `{"role":"alice"}`, t0.Add(time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{mGuest, mAlice}, nil, t0.Add(-time.Second), t0.Add(10*time.Second))
		mm.ServeExactTest("tc-auth-order", []*models.Mock{mGuest, mAlice})

		parser := httpint.New(zap.NewNop())
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.local", "/v1/profile",
			map[string]string{"Accept": "application/json", "Authorization": "Bearer alice-token"}, "")
		if st != http.StatusOK || body != `{"role":"alice"}` {
			t.Fatalf("live authorized call must serve auth-alice, got (%d, %q)", st, body)
		}
	})

	t.Run("startup_boot_latest_wins_over_earlier_503", func(t *testing.T) {
		boot1 := makeRealStoreHTTPMock("boot-503", http.MethodGet, "boot.local", "/ready",
			map[string]string{"Accept": "application/json"}, "", `{"ready":false}`, t0.Add(-20*time.Second))
		boot1.Spec.HTTPResp.StatusCode = http.StatusServiceUnavailable
		boot1.Spec.HTTPResp.StatusMessage = "Service Unavailable"
		boot1.Spec.Metadata[models.BootEpochMetadataKey] = "1"
		boot2 := makeRealStoreHTTPMock("boot-200", http.MethodGet, "boot.local", "/ready",
			map[string]string{"Accept": "application/json"}, "", `{"ready":true}`, t0.Add(-10*time.Second))
		boot2.Spec.Metadata[models.BootEpochMetadataKey] = "2"
		for _, m := range []*models.Mock{boot1, boot2} {
			m.Spec.Metadata["type"] = "mocks"
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
			m.TestModeInfo.LifetimeDerived = false
			m.DeriveLifetime()
		}
		t1 := makeRealStoreHTTPMock("tc-boot-work", http.MethodGet, "app.local", "/work", nil, "", `{"ok":1}`, t0.Add(time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{boot1, boot2}, t0, t0.Add(20*time.Second))
		mm.SeedStartupCutoff(t0)
		mm.ServeExactTest("tc-boot", []*models.Mock{t1})

		parser := httpint.New(zap.NewNop())
		st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "boot.local", "/ready",
			map[string]string{"Accept": "application/json"}, "")
		if st != http.StatusOK || body != `{"ready":true}` {
			t.Fatalf("latest startup boot recording must win over earlier 503, got (%d, %q)", st, body)
		}
	})
}

// TestStrictHTTP_RealMockManager_PartialBootGapAndMultiTreeOrder proves:
//  1. Partial boot usage (only 1 of 3 polls consumed at app start) followed by
//     a test and a gap serves the remaining unused recordings 2, 3, 3 (never
//     marking unused recording 3 as used).
//  2. Unused recordings split across startup and filtered trees with
//     non-monotonic timestamps still walk 1, 2, 3, 3 in recorded order.
func TestStrictHTTP_RealMockManager_PartialBootGapAndMultiTreeOrder(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("partial_boot_one_used_gap_serves_remaining_unused", func(t *testing.T) {
		hbResp1 := `{"ok":true,"serverTime":"2026-12-24T09:59:30Z"}`
		hbResp2 := `{"ok":true,"serverTime":"2026-12-24T09:59:40Z"}`
		hbResp3 := `{"ok":true,"serverTime":"2026-12-24T09:59:50Z"}`
		p1 := makeRealStoreHTTPMock("pb-1", http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"550e8400-e29b-41d4-a716-446655440001"}`, hbResp1, t0.Add(-30*time.Second))
		p1.Spec.HTTPResp.Header["X-Request-Id"] = "pb-req-1"
		p2 := makeRealStoreHTTPMock("pb-2", http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"550e8400-e29b-41d4-a716-446655440002"}`, hbResp2, t0.Add(-20*time.Second))
		p2.Spec.HTTPResp.Header["X-Request-Id"] = "pb-req-2"
		p3 := makeRealStoreHTTPMock("pb-3", http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"550e8400-e29b-41d4-a716-446655440003"}`, hbResp3, t0.Add(-10*time.Second))
		p3.Spec.HTTPResp.Header["X-Request-Id"] = "pb-req-3"
		for _, m := range []*models.Mock{p1, p2, p3} {
			m.Spec.Metadata["type"] = "mocks"
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			m.DeriveLifetime()
		}
		t1 := makeRealStoreHTTPMock("pb-tc", http.MethodGet, "app.local", "/work", nil, "", `{"work":1}`, t0.Add(5*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{p1, p2, p3}, t0, t0.Add(20*time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-pb", Start: t0, End: t0.Add(20 * time.Second)}})
		mm.ServeExactPool(models.PoolKeyNone, nil)

		parser := httpint.New(zap.NewNop())
		opts := models.OutgoingOptions{DisableStatefulMocks: true}
		// Only 1 poll at app start -> uses pb-1.
		st, body := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"7c9e6679-7425-40de-944b-e07fc1f90ae1"}`)
		if st != http.StatusOK || body != hbResp1 {
			t.Fatalf("boot poll 1 got (%d, %q), want (200, %s)", st, body, hbResp1)
		}

		// Test runs, then gap opens with pb-2 and pb-3 STILL UNUSED.
		mm.ServeExactTest("tc-pb", []*models.Mock{t1})
		mm.ServeExactPool(models.PoolKeyNone, []string{"pb-1", "pb-2", "pb-3"})

		wants := []string{hbResp2, hbResp3, hbResp3}
		nonces := []string{
			"7c9e6679-7425-40de-944b-e07fc1f90ae2",
			"7c9e6679-7425-40de-944b-e07fc1f90ae3",
			"7c9e6679-7425-40de-944b-e07fc1f90ae4",
		}
		for i, want := range wants {
			st, body := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "hb.local", "/poll",
				map[string]string{"Content-Type": "application/json"}, `{"n":"`+nonces[i]+`"}`)
			if st != http.StatusOK || body != want {
				t.Fatalf("gap poll %d got (%d, %q), want (200, %s)", i+1, st, body, want)
			}
		}
	})

	t.Run("multi_tree_unsorted_unused_recordings_stay_ordered", func(t *testing.T) {
		m1 := makeRealStoreHTTPMock("mt-1", http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"aaaa"}`, `{"ack":1}`, t0.Add(1*time.Second))
		m2 := makeRealStoreHTTPMock("mt-2", http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"bbbb"}`, `{"ack":2}`, t0.Add(2*time.Second))
		m3 := makeRealStoreHTTPMock("mt-3", http.MethodPost, "hb.local", "/poll",
			map[string]string{"Content-Type": "application/json"}, `{"n":"cccc"}`, `{"ack":3}`, t0.Add(3*time.Second))
		for _, m := range []*models.Mock{m1, m2, m3} {
			m.Spec.Metadata["type"] = "mocks"
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			m.TestModeInfo.LifetimeDerived = false
			m.DeriveLifetime()
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		// Put m2 (T=2s) in unfiltered/startup tree and m1 (T=1s), m3 (T=3s) in
		// filtered tree so raw OutsideTestPool order is [m2, m1, m3].
		mm.SetMocksWithWindow([]*models.Mock{m1, m3}, []*models.Mock{m2}, t0, t0.Add(20*time.Second))
		mm.ServeExactPool(models.PoolKeyNone, nil)

		parser := httpint.New(zap.NewNop())
		opts := models.OutgoingOptions{DisableStatefulMocks: true}
		wants := []string{`{"ack":1}`, `{"ack":2}`, `{"ack":3}`, `{"ack":3}`}
		nonces := []string{"q111", "q222", "q333", "q444"}
		for i, want := range wants {
			st, body := sendRealStoreHTTPWithOpts(t, parser, mm, opts, http.MethodPost, "hb.local", "/poll",
				map[string]string{"Content-Type": "application/json"}, `{"n":"`+nonces[i]+`"}`)
			if st != http.StatusOK || body != want {
				t.Fatalf("multi-tree poll %d got (%d, %q), want (200, %s)", i+1, st, body, want)
			}
		}
	})
}

type fakeStartsProc struct {
	parent  map[uint32]uint32
	born    map[uint32]time.Time
	program map[uint32]string
}

func (f *fakeStartsProc) Parent(pid uint32) (uint32, bool) { p, ok := f.parent[pid]; return p, ok }
func (f *fakeStartsProc) Birth(pid uint32) (time.Time, bool) {
	b, ok := f.born[pid]
	return b, ok
}
func (f *fakeStartsProc) Program(pid uint32) string { return f.program[pid] }

type nonKeptOutsideRevDB struct {
	integrations.MockMemDb
	rev uint64
}

func (d *nonKeptOutsideRevDB) OutsidePoolRevision(models.Kind) uint64 { return d.rev }

func (d *nonKeptOutsideRevDB) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	return integrations.OutsideTestPool(d.MockMemDb, kind)
}

func (d *nonKeptOutsideRevDB) IsOutsideTest() bool {
	return integrations.IsOutsideTest(d.MockMemDb)
}

func (d *nonKeptOutsideRevDB) ExactMatchingArmed() bool {
	return integrations.ExactMatching(d.MockMemDb)
}

func (d *nonKeptOutsideRevDB) OutsideUsedBetween(name string) bool {
	return integrations.OutsideUsedBetween(d.MockMemDb, name)
}

func (d *nonKeptOutsideRevDB) WhenRestaged(slot any, release func()) {
	integrations.WhenRestaged(d.MockMemDb, slot, release)
}

// TestStrictHTTP_RealMockManager_TwoProcessesMockReplayNoMix proves:
//  1. Two processes (svc1#1 and svc2#1 in starts.Default) sending the same
//     HTTP call outside any open test through one real MockManager + one HTTP
//     parser NEVER mix answers in either order (svc1 then svc2, and svc2 then
//     svc1), both with kept revisions and when both views return DIFFERENT
//     non-kept revisions (!integrations.KeptGeneration(rev)).
//  2. Multiple scopedMockDb wrappers sharing one underlying MockManager each
//     register their own WhenRestaged release slot so restage / Close drops
//     OutsidePoolCacheLen() to 0 (no N-1 worker cache leak).
func TestStrictHTTP_RealMockManager_TwoProcessesMockReplayNoMix(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	for _, nonKept := range []bool{false, true} {
		for _, reverseOrder := range []bool{false, true} {
			name := "svc1_then_svc2"
			if reverseOrder {
				name = "svc2_then_svc1"
			}
			if nonKept {
				name += "_different_nonkept_revs"
			}
			t.Run(name, func(t *testing.T) {
				now := time.Now()
				fp := &fakeStartsProc{
					parent: map[uint32]uint32{
						9100: 1,
						9101: 9100,
						9102: 9100,
					},
					born: map[uint32]time.Time{
						9100: now.Add(-30 * time.Millisecond),
						9101: now.Add(-10 * time.Millisecond),
						9102: now.Add(-5 * time.Millisecond),
					},
					program: map[uint32]string{
						9100: "suite.test",
						9101: "svc1",
						9102: "svc2",
					},
				}
				prevStarts := starts.Default
				starts.Default = starts.New(fp, 0)
				t.Cleanup(func() { starts.Default = prevStarts })

				m1 := makeRealStoreHTTPMock("boot-svc1", http.MethodGet, "cfg.local", "/v1/bootstrap",
					map[string]string{"Accept": "application/json"}, "", `{"service":"svc1"}`, t0.Add(-20*time.Second))
				m2 := makeRealStoreHTTPMock("boot-svc2", http.MethodGet, "cfg.local", "/v1/bootstrap",
					map[string]string{"Accept": "application/json"}, "", `{"service":"svc2"}`, t0.Add(-10*time.Second))
				for _, m := range []*models.Mock{m1, m2} {
					m.Spec.Metadata["type"] = "config"
					m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
					m.TestModeInfo.LifetimeDerived = false
					m.DeriveLifetime()
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, t0, t0.Add(20*time.Second))
				mm.SetExactMatching(true)

				starts.Default.SetTable("/app", map[string]models.SetTable{
					"set-1": {
						Boots: map[string][]string{
							"svc1#1": {"boot-svc1"},
							"svc2#1": {"boot-svc2"},
						},
					},
				})
				starts.Default.Begin(9100, "set-1", "/app/set-1", true, now.Add(-20*time.Millisecond))

				var dbSvc1 integrations.MockMemDb = &scopedMockDb{MockMemDb: mm, live: true, pid: 9101}
				var dbSvc2 integrations.MockMemDb = &scopedMockDb{MockMemDb: mm, live: true, pid: 9102}
				if nonKept {
					dbSvc1 = &nonKeptOutsideRevDB{MockMemDb: dbSvc1, rev: integrations.ElsewhereGeneration + 100}
					dbSvc2 = &nonKeptOutsideRevDB{MockMemDb: dbSvc2, rev: integrations.ElsewhereGeneration + 200}
				}
				parser := httpint.New(zap.NewNop())

				type step struct {
					label string
					db    integrations.MockMemDb
					want  string
				}
				steps := []step{
					{"svc1", dbSvc1, `{"service":"svc1"}`},
					{"svc2", dbSvc2, `{"service":"svc2"}`},
					{"svc1-repeat", dbSvc1, `{"service":"svc1"}`},
					{"svc2-repeat", dbSvc2, `{"service":"svc2"}`},
				}
				if reverseOrder {
					steps = []step{
						{"svc2", dbSvc2, `{"service":"svc2"}`},
						{"svc1", dbSvc1, `{"service":"svc1"}`},
						{"svc2-repeat", dbSvc2, `{"service":"svc2"}`},
						{"svc1-repeat", dbSvc1, `{"service":"svc1"}`},
					}
				}
				for _, s := range steps {
					st, body := sendRealStoreHTTP(t, parser, s.db, http.MethodGet, "cfg.local", "/v1/bootstrap",
						map[string]string{"Accept": "application/json"}, "")
					if st != http.StatusOK || body != s.want {
						t.Fatalf("%s (%s): got (%d, %q), want (200, %s)", name, s.label, st, body, s.want)
					}
				}
				if nonKept {
					if got := parser.(*httpint.HTTP).OutsidePoolCacheLen(); got != 0 {
						t.Fatalf("%s: non-kept revision must keep nothing in outsidePoolCache, got %d", name, got)
					}
				}

				// Restage/ResetForReplaySession must drop EVERY worker entry (no
				// WhenRestaged slot collision leaving N-1 leaked caches).
				mm.ResetForReplaySession()
				if got := parser.(*httpint.HTTP).OutsidePoolCacheLen(); got != 0 {
					t.Fatalf("%s: expected OutsidePoolCacheLen()==0 after ResetForReplaySession across two scopedMockDb workers, got %d", name, got)
				}
			})
		}
	}

	// Uncached non-kept scoped replay: real MockManager + real scopedMockDb (non-kept
	// ElsewhereGeneration, no index allowed) serves 5 identical reads over
	// 3 keeping-door recordings as 1, 2, 3, 3, 3 with 0 cached entries.
	t.Run("uncached_nonkept_five_reads_over_three_recordings_serves_1_2_3_3_3", func(t *testing.T) {
		p1 := makeRealStoreHTTPMock("unc-1", http.MethodGet, "poll.local", "/v1/status",
			map[string]string{"Accept": "application/json"}, "", `{"seq":1}`, t0)
		p2 := makeRealStoreHTTPMock("unc-2", http.MethodGet, "poll.local", "/v1/status",
			map[string]string{"Accept": "application/json"}, "", `{"seq":2}`, t0.Add(time.Second))
		p3 := makeRealStoreHTTPMock("unc-3", http.MethodGet, "poll.local", "/v1/status",
			map[string]string{"Accept": "application/json"}, "", `{"seq":3}`, t0.Add(2*time.Second))
		for _, m := range []*models.Mock{p1, p2, p3} {
			m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
			m.TestModeInfo.LifetimeDerived = false
			m.DeriveLifetime()
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2, p3}, models.BaseTime, t0.Add(time.Hour))
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)

		db := &scopedMockDb{MockMemDb: mm, live: true, pid: 9201}
		if rev, ok := integrations.OutsidePoolRevision(db, models.HTTP); ok && integrations.KeptGeneration(rev) {
			t.Fatalf("scopedMockDb must return non-kept revision, got %d", rev)
		}
		parser := httpint.New(zap.NewNop())
		want := []string{`{"seq":1}`, `{"seq":2}`, `{"seq":3}`, `{"seq":3}`, `{"seq":3}`}
		for i, w := range want {
			st, body := sendRealStoreHTTP(t, parser, db, http.MethodGet, "poll.local", "/v1/status",
				map[string]string{"Accept": "application/json"}, "")
			if st != http.StatusOK || body != w {
				t.Fatalf("call %d: got (%d, %q), want (200, %s)", i+1, st, body, w)
			}
		}
		if got := parser.(*httpint.HTTP).OutsidePoolCacheLen(); got != 0 {
			t.Fatalf("non-kept uncached path must keep 0 entries in outsidePoolCache, got %d", got)
		}
	})
}

// TestStrictHTTP_RealMockManager_OwnRepeatReadBeforeStartupAndRerun proves the
// Own-repeat READ and test-rerun invariants through a real *MockManager:
//  1. With ServeExactTest ON (as keploy test runs): 4 identical GETs over 3
//     own recordings serve a1, a2, a3, a3 in default strict mode.
//  2. With ServeExactTest ON: own recording a1 + startup recording boot with
//     different answers serve a1, a1 (own repeat comes BEFORE startup band).
//  3. With ServeExactTest ON: a WRITE (POST) and a message delivery (SQS
//     ReceiveMessage) NEVER repeat (served once, then 502).
//  4. Test rerun (A, B, A again) resets per-test servedKey marks on restaging
//     so A's second run starts from a1, a2 (never backwards a3, a2).
func TestStrictHTTP_RealMockManager_OwnRepeatReadBeforeStartupAndRerun(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)

	makeOwnGET := func(name, body string, ts time.Time) *models.Mock {
		m := makeRealStoreHTTPMock(name, http.MethodGet, "api.local", "/counter",
			map[string]string{"Accept": "application/json"}, "", body, ts)
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		m.TestModeInfo.LifetimeDerived = false
		m.DeriveLifetime()
		return m
	}

	t.Run("serve_exact_test_four_reads_over_three_own_recordings", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		a1 := makeOwnGET("a1", `{"v":"a1"}`, t0.Add(time.Second))
		a2 := makeOwnGET("a2", `{"v":"a2"}`, t0.Add(2*time.Second))
		a3 := makeOwnGET("a3", `{"v":"a3"}`, t0.Add(3*time.Second))
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{a1, a2, a3}, nil, t0, t0.Add(time.Minute))
		mm.ServeExactTest("T1", []*models.Mock{a1, a2, a3})
		parser := httpint.New(zap.NewNop())
		want := []string{`{"v":"a1"}`, `{"v":"a2"}`, `{"v":"a3"}`, `{"v":"a3"}`}
		for i, w := range want {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.local", "/counter",
				map[string]string{"Accept": "application/json"}, "")
			if st != http.StatusOK || body != w {
				t.Fatalf("call %d: got (%d, %q), want (200, %s)", i+1, st, body, w)
			}
		}
	})

	t.Run("serve_exact_test_own_repeat_before_startup_band", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		boot := makeOwnGET("boot", `{"v":"boot"}`, t0)
		boot.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		boot.TestModeInfo.LifetimeDerived = false
		boot.DeriveLifetime()
		a1 := makeOwnGET("a1", `{"v":"a1"}`, t0.Add(time.Minute))
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		// Stage boot in startup/session tier so exactView offers it alongside T1's own a1.
		mm.SetMocksWithWindow([]*models.Mock{a1}, []*models.Mock{boot}, t0.Add(59*time.Second), t0.Add(70*time.Second))
		mm.ServeExactTest("T1", []*models.Mock{a1})
		parser := httpint.New(zap.NewNop())
		for i := 1; i <= 2; i++ {
			st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.local", "/counter",
				map[string]string{"Accept": "application/json"}, "")
			if st != http.StatusOK || body != `{"v":"a1"}` {
				t.Fatalf("call %d: got (%d, %q), want (200, a1) — own repeat must beat startup band", i, st, body)
			}
		}
	})

	t.Run("serve_exact_test_write_and_message_delivery_never_repeat", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		w1 := makeRealStoreHTTPMock("w1", http.MethodPost, "api.local", "/orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`, `{"id":"ord-1"}`, t0.Add(time.Second))
		w1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		w1.TestModeInfo.LifetimeDerived = false
		w1.DeriveLifetime()

		sqs := makeRealStoreHTTPMock("sqs1", http.MethodPost, "sqs.us-east-1.amazonaws.com", "/",
			map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AmazonSQS.ReceiveMessage"},
			`{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123/q"}`,
			`{"Messages":[{"MessageId":"m-1","Body":"hello"}]}`, t0.Add(2*time.Second))
		sqs.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		sqs.TestModeInfo.LifetimeDerived = false
		sqs.DeriveLifetime()
		if !models.IsMessageDelivery(sqs) {
			t.Fatalf("precondition: sqs mock must be classified as message delivery")
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{w1, sqs}, nil, t0, t0.Add(time.Minute))
		mm.ServeExactTest("T1", []*models.Mock{w1, sqs})
		parser := httpint.New(zap.NewNop())

		// Write POST: served once, second call MUST miss (502).
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`)
		if st1 != http.StatusOK || b1 != `{"id":"ord-1"}` {
			t.Fatalf("write call 1: got (%d, %q), want (200, ord-1)", st1, b1)
		}
		st2, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`)
		if st2 != http.StatusBadGateway {
			t.Fatalf("write call 2: got %d, want 502 (writes must never repeat)", st2)
		}

		// SQS message delivery: served once, second call MUST miss (502).
		st3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "sqs.us-east-1.amazonaws.com", "/",
			map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AmazonSQS.ReceiveMessage"},
			`{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123/q"}`)
		if st3 != http.StatusOK || !strings.Contains(b3, `"m-1"`) {
			t.Fatalf("sqs call 1: got (%d, %q), want (200, m-1)", st3, b3)
		}
		st4, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "sqs.us-east-1.amazonaws.com", "/",
			map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AmazonSQS.ReceiveMessage"},
			`{"QueueUrl":"https://sqs.us-east-1.amazonaws.com/123/q"}`)
		if st4 != http.StatusBadGateway {
			t.Fatalf("sqs call 2: got %d, want 502 (message deliveries must never repeat)", st4)
		}
	})

	t.Run("rerun_A_B_A_starts_from_a1_a2_not_mid_sequence", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		buildPool := func() []*models.Mock {
			return []*models.Mock{
				makeOwnGET("a1", `{"v":"a1"}`, t0),
				makeOwnGET("a2", `{"v":"a2"}`, t0.Add(time.Second)),
				makeOwnGET("a3", `{"v":"a3"}`, t0.Add(2*time.Second)),
				makeOwnGET("b1", `{"v":"b1"}`, t0.Add(time.Minute)),
				makeOwnGET("b2", `{"v":"b2"}`, t0.Add(time.Minute+time.Second)),
			}
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(buildPool(), nil, models.BaseTime, t0.Add(2*time.Minute))
		parser := httpint.New(zap.NewNop())
		runWindow := func(from time.Time, want []string) {
			t.Helper()
			mm.SetMocksWithWindow(buildPool(), nil, from.Add(-time.Second), from.Add(10*time.Second))
			for i, w := range want {
				st, body := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "api.local", "/counter",
					map[string]string{"Accept": "application/json"}, "")
				if st != http.StatusOK || body != w {
					t.Fatalf("window %v call %d: got (%d, %q), want (200, %s)", from, i+1, st, body, w)
				}
			}
		}
		// Run A (4 calls over 3 -> a1,a2,a3,a3), Run B (3 calls over 2 -> b1,b2,b2), Run A again -> a1,a2!
		runWindow(t0, []string{`{"v":"a1"}`, `{"v":"a2"}`, `{"v":"a3"}`, `{"v":"a3"}`})
		runWindow(t0.Add(time.Minute), []string{`{"v":"b1"}`, `{"v":"b2"}`, `{"v":"b2"}`})
		runWindow(t0, []string{`{"v":"a1"}`, `{"v":"a2"}`})
	})

	t.Run("two_host_own_consumed_never_preempts_same_host_startup", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		bootB := makeRealStoreHTTPMock("boot-b", http.MethodGet, "hostb.local", "/config",
			map[string]string{"Accept": "application/json"}, "", `{"host":"B"}`, t0)
		bootB.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		bootB.TestModeInfo.LifetimeDerived = false
		bootB.DeriveLifetime()

		ownA := makeRealStoreHTTPMock("own-a", http.MethodGet, "hosta.local", "/config",
			map[string]string{"Accept": "application/json"}, "", `{"host":"A"}`, t0.Add(time.Minute))
		ownA.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		ownA.TestModeInfo.LifetimeDerived = false
		ownA.DeriveLifetime()

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		// Stage bootB in startup/session tier so exactView offers it alongside T1's ownA.
		mm.SetMocksWithWindow([]*models.Mock{ownA}, []*models.Mock{bootB}, t0.Add(59*time.Second), t0.Add(70*time.Second))
		mm.ServeExactTest("T1", []*models.Mock{ownA})
		parser := httpint.New(zap.NewNop())

		// Call 1 to hostA consumes ownA.
		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "hosta.local", "/config",
			map[string]string{"Accept": "application/json"}, "")
		if st1 != http.StatusOK || b1 != `{"host":"A"}` {
			t.Fatalf("hostA call: got (%d, %q), want (200, host A)", st1, b1)
		}
		// Call 2 to hostB MUST serve exact same-host startup bootB (never cross-host ownA or 502).
		st2, b2 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "hostb.local", "/config",
			map[string]string{"Accept": "application/json"}, "")
		if st2 != http.StatusOK || b2 != `{"host":"B"}` {
			t.Fatalf("hostB call: got (%d, %q), want (200, host B)", st2, b2)
		}
	})

	t.Run("array_order_post_write_never_repeats_without_serve_exact_test", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		rec := makeRealStoreHTTPMock("ao-post-1", http.MethodPost, "api.local", "/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[1,2,3]}`, `{"ok":1}`, t0.Add(time.Second))
		rec.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		rec.TestModeInfo.LifetimeDerived = false
		rec.DeriveLifetime()

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, t0, t0.Add(time.Minute))
		parser := httpint.New(zap.NewNop())

		st1, b1 := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[3,1,2]}`)
		if st1 != http.StatusOK || b1 != `{"ok":1}` {
			t.Fatalf("call 1: got (%d, %q), want (200, ok:1)", st1, b1)
		}
		st2, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/batch",
			map[string]string{"Content-Type": "application/json"}, `{"ids":[3,1,2]}`)
		if st2 != http.StatusBadGateway {
			t.Fatalf("call 2: got %d, want 502 (POST write via strict_array_order must never repeat)", st2)
		}
	})

	t.Run("giant_strict_post_write_never_repeats_without_serve_exact_test", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		rec := makeRealStoreHTTPMock("giant-post-1", http.MethodPost, "api.local", "/giant-orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`, `{"ok":1}`, t0.Add(time.Second))
		rec.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		rec.TestModeInfo.LifetimeDerived = false
		rec.DeriveLifetime()

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, t0, t0.Add(time.Minute))
		mm.SetExactMatching(true)
		gdb := &giantCohortTestDB{MockManager: mm}
		parser := httpint.New(zap.NewNop())

		st1, b1 := sendRealStoreHTTP(t, parser, gdb, http.MethodPost, "api.local", "/giant-orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`)
		if st1 != http.StatusOK || b1 != `{"ok":1}` {
			t.Fatalf("call 1: got (%d, %q), want (200, ok:1)", st1, b1)
		}
		st2, _ := sendRealStoreHTTP(t, parser, gdb, http.MethodPost, "api.local", "/giant-orders",
			map[string]string{"Content-Type": "application/json"}, `{"item":"book"}`)
		if st2 != http.StatusBadGateway {
			t.Fatalf("call 2: got %d, want 502 (POST write via matchGiantStrict must never repeat)", st2)
		}
	})
}

// TestStrictHTTP_RealMockManager_LimitsAndGuardsAboveAndBelow verifies every
// size limit, work bound, and cache guard through the real HTTP wire decoder
// (httpint.MockOutgoing) and a real *MockManager with two tests staged,
// testing both below and above each bound with equal and really different
// values.
func TestStrictHTTP_RealMockManager_LimitsAndGuardsAboveAndBelow(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)

	stageTwoTests := func(t *testing.T, test1Mocks []*models.Mock) *MockManager {
		t.Helper()
		test2Mock := makeRealStoreHTTPMock("t2-guard", http.MethodGet, "api.local", "/t2-other",
			nil, "", `{"t":2}`, t0.Add(2*time.Minute))
		test2Mock.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		test2Mock.TestModeInfo.LifetimeDerived = false
		test2Mock.DeriveLifetime()

		all := append([]*models.Mock{}, test1Mocks...)
		all = append(all, test2Mock)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(all, nil, t0, t0.Add(time.Minute))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-2", Start: t0.Add(2 * time.Minute), End: t0.Add(3 * time.Minute)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("test-1", mm.StagedMocks())
		return mm
	}

	makePerTest := func(name, path, body, resp string, offset time.Duration) *models.Mock {
		m := makeRealStoreHTTPMock(name, http.MethodPost, "api.local", path,
			map[string]string{"Content-Type": "application/json"}, body, resp, t0.Add(offset))
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		m.TestModeInfo.LifetimeDerived = false
		m.DeriveLifetime()
		return m
	}

	t.Run("array_order_plain_bulk_objects_and_scalars_above_8192_nodes", func(t *testing.T) {
		buildBulkObjects := func(n int, reverse bool, mutateLast bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < n; i++ {
				idx := i
				if reverse {
					idx = n - 1 - i
				}
				if i > 0 {
					b.WriteByte(',')
				}
				price := idx * 10
				if mutateLast && idx == n-1 {
					price++
				}
				fmt.Fprintf(&b, `{"id":%d,"sku":"SKU-%04d","price":%d,"qty":%d,"tax":1,"cur":"USD","cat":"c%d","wh":"w1","flg":true,"tag":"t%d"}`,
					idx, idx, price, idx%5+1, idx%7, idx%3)
			}
			b.WriteString(`]}`)
			return b.String()
		}

		// 500 10-field objects (>10,000 JSON nodes): equal-reordered serves 200,
		// 1-byte business field diff refuses 502.
		rec := makePerTest("bulk-obj-500", "/bulk-obj", buildBulkObjects(500, false, false), `{"ok":"obj500"}`, time.Second)
		mm := stageTwoTests(t, []*models.Mock{rec})
		parser := httpint.New(zap.NewNop())

		stDiff, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/bulk-obj",
			map[string]string{"Content-Type": "application/json"}, buildBulkObjects(500, true, true))
		if stDiff != http.StatusBadGateway {
			t.Fatalf("500-object reordered with 1-field diff: got %d, want 502", stDiff)
		}
		stEq, bodyEq := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/bulk-obj",
			map[string]string{"Content-Type": "application/json"}, buildBulkObjects(500, true, false))
		if stEq != http.StatusOK || bodyEq != `{"ok":"obj500"}` {
			t.Fatalf("500-object reordered equal: got (%d, %q), want (200, ok:obj500)", stEq, bodyEq)
		}

		// 5,000 scalar IDs (>10,000 steps across rv+lv): equal-reordered serves 200,
		// 1-element diff refuses 502.
		buildScalars := func(n int, reverse bool, mutateLast bool) string {
			var b strings.Builder
			b.WriteString(`{"ids":[`)
			for i := 0; i < n; i++ {
				idx := i
				if reverse {
					idx = n - 1 - i
				}
				if i > 0 {
					b.WriteByte(',')
				}
				val := idx
				if mutateLast && idx == n-1 {
					val += 99999
				}
				fmt.Fprintf(&b, `%d`, val)
			}
			b.WriteString(`]}`)
			return b.String()
		}
		recS := makePerTest("bulk-scalar-5000", "/bulk-ids", buildScalars(5000, false, false), `{"ok":"ids5000"}`, 2*time.Second)
		mmS := stageTwoTests(t, []*models.Mock{recS})
		parserS := httpint.New(zap.NewNop())

		stSDiff, _ := sendRealStoreHTTP(t, parserS, mmS, http.MethodPost, "api.local", "/bulk-ids",
			map[string]string{"Content-Type": "application/json"}, buildScalars(5000, true, true))
		if stSDiff != http.StatusBadGateway {
			t.Fatalf("5000-scalar reordered with diff: got %d, want 502", stSDiff)
		}
		stSEq, bodySEq := sendRealStoreHTTP(t, parserS, mmS, http.MethodPost, "api.local", "/bulk-ids",
			map[string]string{"Content-Type": "application/json"}, buildScalars(5000, true, false))
		if stSEq != http.StatusOK || bodySEq != `{"ok":"ids5000"}` {
			t.Fatalf("5000-scalar reordered equal: got (%d, %q), want (200, ok:ids5000)", stSEq, bodySEq)
		}
	})

	t.Run("array_order_noisy_bipartite_below_and_above_8192_pairs", func(t *testing.T) {
		buildNoisyItems := func(n int, reverse bool, tsShift int, mutateBiz bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < n; i++ {
				idx := i
				if reverse {
					idx = n - 1 - i
				}
				if i > 0 {
					b.WriteByte(',')
				}
				sku := 1000 + idx
				if mutateBiz && idx == n-1 {
					sku = 999999
				}
				fmt.Fprintf(&b, `{"sku":%d,"ts":%d}`, sku, 1000+idx+tsShift)
			}
			b.WriteString(`]}`)
			return b.String()
		}

		for _, tc := range []struct {
			name string
			n    int
		}{
			{name: "below_8192_pairs_50", n: 50},
			{name: "above_8192_pairs_120", n: 120},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := makePerTest("noisy-"+tc.name, "/noisy-items", buildNoisyItems(tc.n, false, 0, false), `{"ok":"noisy"}`, time.Second)
				rec.Spec.ReqBodyNoise = map[string][]string{"body.items[].ts": {}}
				mm := stageTwoTests(t, []*models.Mock{rec})
				parser := httpint.New(zap.NewNop())

				stDiff, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/noisy-items",
					map[string]string{"Content-Type": "application/json"}, buildNoisyItems(tc.n, true, 50000, true))
				if stDiff != http.StatusBadGateway {
					t.Fatalf("%s changed business sku: got %d, want 502", tc.name, stDiff)
				}
				stEq, bodyEq := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/noisy-items",
					map[string]string{"Content-Type": "application/json"}, buildNoisyItems(tc.n, true, 50000, false))
				if stEq != http.StatusOK || bodyEq != `{"ok":"noisy"}` {
					t.Fatalf("%s equal reordered with noisy ts: got (%d, %q), want (200, ok:noisy)", tc.name, stEq, bodyEq)
				}
			})
		}

		t.Run("above_8192_learned_container_changed_keys_refused_and_redacted_scalar_served", func(t *testing.T) {
			// 120 items with learned container body.items[].meta: changed nested
			// key set in meta must STILL be refused (502), never silently served.
			buildMeta := func(reverse, mutateMetaKeys bool) string {
				var b strings.Builder
				b.WriteString(`{"items":[`)
				for i := 0; i < 120; i++ {
					idx := i
					if reverse {
						idx = 119 - i
					}
					if i > 0 {
						b.WriteByte(',')
					}
					if mutateMetaKeys && idx == 0 {
						fmt.Fprintf(&b, `{"sku":"SKU-%04d","meta":{"role":"admin","bypass":true}}`, idx)
					} else {
						fmt.Fprintf(&b, `{"sku":"SKU-%04d","meta":{"role":"viewer","limit":%d}}`, idx, idx)
					}
				}
				b.WriteString(`]}`)
				return b.String()
			}
			recMeta := makePerTest("noisy-meta-120", "/noisy-meta", buildMeta(false, false), `{"ok":"meta"}`, time.Second)
			recMeta.Spec.ReqBodyNoise = map[string][]string{"body.items[].meta": {}}
			mmMeta := stageTwoTests(t, []*models.Mock{recMeta})
			parserMeta := httpint.New(zap.NewNop())

			stBad, _ := sendRealStoreHTTP(t, parserMeta, mmMeta, http.MethodPost, "api.local", "/noisy-meta",
				map[string]string{"Content-Type": "application/json"}, buildMeta(true, true))
			if stBad != http.StatusBadGateway {
				t.Fatalf("120-item learned container with changed key set: got %d, want 502", stBad)
			}

			// 120 items with m.Noise-redacted secret scalar: equal business SKU
			// with different live secret serves 200; changed business SKU refuses 502.
			buildRedacted := func(reverse, liveSec, mutateBiz bool) string {
				var b strings.Builder
				b.WriteString(`{"items":[`)
				for i := 0; i < 120; i++ {
					idx := i
					if reverse {
						idx = 119 - i
					}
					if i > 0 {
						b.WriteByte(',')
					}
					sku := 1000 + idx
					if mutateBiz && idx == 119 {
						sku = 999999
					}
					sec := "REDACTED_TOK"
					if liveSec {
						sec = fmt.Sprintf("live-tok-%d", idx)
					}
					fmt.Fprintf(&b, `{"sku":%d,"tok":%q}`, sku, sec)
				}
				b.WriteString(`]}`)
				return b.String()
			}
			recRed := makePerTest("redacted-120", "/redacted-items", buildRedacted(false, false, false), `{"ok":"red120"}`, 2*time.Second)
			recRed.Noise = []string{"^REDACTED_TOK$"}
			mmRed := stageTwoTests(t, []*models.Mock{recRed})
			parserRed := httpint.New(zap.NewNop())

			stRedDiff, _ := sendRealStoreHTTP(t, parserRed, mmRed, http.MethodPost, "api.local", "/redacted-items",
				map[string]string{"Content-Type": "application/json"}, buildRedacted(true, true, true))
			if stRedDiff != http.StatusBadGateway {
				t.Fatalf("120-item redacted scalar with changed business sku: got %d, want 502", stRedDiff)
			}
			stRedEq, bodyRedEq := sendRealStoreHTTP(t, parserRed, mmRed, http.MethodPost, "api.local", "/redacted-items",
				map[string]string{"Content-Type": "application/json"}, buildRedacted(true, true, false))
			if stRedEq != http.StatusOK || bodyRedEq != `{"ok":"red120"}` {
				t.Fatalf("120-item redacted scalar equal business sku: got (%d, %q), want (200, ok:red120)", stRedEq, bodyRedEq)
			}
		})

		t.Run("above_8192_envrewrite_active_unrelated_and_rewritten_host", func(t *testing.T) {
			envrewrite.Register(permissiveOutgoingHeaderMatcher{}, nil)
			t.Cleanup(func() { envrewrite.Register(nil, nil) })
			envCtx := models.WithEnvRewrites(t.Context(), []models.EnvRewrite{
				{Key: "DB_HOST", Recorded: "db-rec.internal", Replayed: "db-live.internal"},
				{Key: "SVC_HOST", Recorded: "svc-rec.local", Replayed: "svc-live.local"},
			})

			buildEnvItems := func(reverse, liveHost, mutateBiz bool) string {
				var b strings.Builder
				b.WriteString(`{"items":[`)
				for i := 0; i < 120; i++ {
					idx := i
					if reverse {
						idx = 119 - i
					}
					if i > 0 {
						b.WriteByte(',')
					}
					sku := 1000 + idx
					if mutateBiz && idx == 119 {
						sku = 999999
					}
					hostVal := "svc-rec.local"
					if liveHost {
						hostVal = "svc-live.local"
					}
					fmt.Fprintf(&b, `{"sku":%d,"host":%q}`, sku, hostVal)
				}
				b.WriteString(`]}`)
				return b.String()
			}
			recEnv := makePerTest("env-120", "/env-items", buildEnvItems(false, false, false), `{"ok":"env120"}`, 3*time.Second)
			mmEnv := stageTwoTests(t, []*models.Mock{recEnv})
			parserEnv := httpint.New(zap.NewNop())

			stEnvDiff, _ := sendRealStoreHTTPWithCtx(t, envCtx, parserEnv, mmEnv, models.OutgoingOptions{Mocking: true},
				http.MethodPost, "api.local", "/env-items",
				map[string]string{"Content-Type": "application/json"}, buildEnvItems(true, true, true))
			if stEnvDiff != http.StatusBadGateway {
				t.Fatalf("120-item envrewrite with changed business sku: got %d, want 502", stEnvDiff)
			}
			stEnvEq, bodyEnvEq := sendRealStoreHTTPWithCtx(t, envCtx, parserEnv, mmEnv, models.OutgoingOptions{Mocking: true},
				http.MethodPost, "api.local", "/env-items",
				map[string]string{"Content-Type": "application/json"}, buildEnvItems(true, true, false))
			if stEnvEq != http.StatusOK || bodyEnvEq != `{"ok":"env120"}` {
				t.Fatalf("120-item envrewrite equal business sku: got (%d, %q), want (200, ok:env120)", stEnvEq, bodyEnvEq)
			}
		})
	})

	t.Run("masked_body_groups_below_8_and_above_9_with_response_noise", func(t *testing.T) {
		var mocks []*models.Mock
		for i := 1; i <= 9; i++ {
			body := fmt.Sprintf(`{"op":"op%d","n%d":"rec-%d","val":%d}`, i, i, i, 1000+i)
			m := makePerTest(fmt.Sprintf("mask-%d", i), "/rpc", body, fmt.Sprintf(`{"op":%d}`, i), time.Duration(i)*time.Second)
			m.Spec.ReqBodyNoise = map[string][]string{fmt.Sprintf("body.n%d", i): {}}
			// Attach response-only m.Noise to verify strictMaskedPrint keeps indexing.
			m.Noise = []string{"^tok-secret$"}
			mocks = append(mocks, m)
		}
		mm := stageTwoTests(t, mocks)
		parser := httpint.New(zap.NewNop())

		for _, idx := range []int{8, 9} {
			stDiff, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/rpc",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"op":"op%d","n%d":"live-%d","val":%d}`, idx, idx, idx, 999999+idx))
			if stDiff != http.StatusBadGateway {
				t.Fatalf("mask %d changed business val: got %d, want 502", idx, stDiff)
			}
			stEq, bodyEq := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/rpc",
				map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"op":"op%d","n%d":"live-%d","val":%d}`, idx, idx, idx, 1000+idx))
			want := fmt.Sprintf(`{"op":%d}`, idx)
			if stEq != http.StatusOK || bodyEq != want {
				t.Fatalf("mask %d equal with noisy field: got (%d, %q), want (200, %q)", idx, stEq, bodyEq, want)
			}
		}
	})

	t.Run("pooled_json_body_bytes_below_and_above_64KiB", func(t *testing.T) {
		makeSized := func(padLen int, tail string) string {
			return `{"pad":"` + strings.Repeat("a", padLen) + `","tail":"` + tail + `"}`
		}
		for _, tc := range []struct {
			name   string
			padLen int
		}{
			{name: "below_64KiB", padLen: 64*1024 - 128},
			{name: "above_64KiB", padLen: 64*1024 + 128},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := makePerTest("sz-"+tc.name, "/sized", makeSized(tc.padLen, "same"), `{"ok":"sz"}`, time.Second)
				mm := stageTwoTests(t, []*models.Mock{rec})
				parser := httpint.New(zap.NewNop())

				stDiff, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/sized",
					map[string]string{"Content-Type": "application/json"}, makeSized(tc.padLen, "diff"))
				if stDiff != http.StatusBadGateway {
					t.Fatalf("%s 1-byte end diff: got %d, want 502", tc.name, stDiff)
				}
				stEq, bodyEq := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/sized",
					map[string]string{"Content-Type": "application/json"}, makeSized(tc.padLen, "same"))
				if stEq != http.StatusOK || bodyEq != `{"ok":"sz"}` {
					t.Fatalf("%s equal: got (%d, %q), want (200, ok:sz)", tc.name, stEq, bodyEq)
				}
			})
		}
	})

	t.Run("nested_arrays_above_64_exact_reordered_and_diff", func(t *testing.T) {
		build65 := func(reorderLast bool, diffLast bool) string {
			var b strings.Builder
			b.WriteByte('{')
			for i := 1; i <= 65; i++ {
				if i > 1 {
					b.WriteByte(',')
				}
				switch {
				case i == 65 && diffLast:
					fmt.Fprintf(&b, `"a%d":[1,2,99]`, i)
				case i == 65 && reorderLast:
					fmt.Fprintf(&b, `"a%d":[3,1,2]`, i)
				default:
					fmt.Fprintf(&b, `"a%d":[1,2,3]`, i)
				}
			}
			b.WriteByte('}')
			return b.String()
		}

		rec := makePerTest("nested-65", "/nested65", build65(false, false), `{"ok":"n65"}`, time.Second)
		mm := stageTwoTests(t, []*models.Mock{rec})
		parser := httpint.New(zap.NewNop())

		stDiff, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/nested65",
			map[string]string{"Content-Type": "application/json"}, build65(false, true))
		if stDiff != http.StatusBadGateway {
			t.Fatalf("65 nested arrays 1-val diff: got %d, want 502", stDiff)
		}
		stReord, bodyReord := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.local", "/nested65",
			map[string]string{"Content-Type": "application/json"}, build65(true, false))
		if stReord != http.StatusOK || bodyReord != `{"ok":"n65"}` {
			t.Fatalf("65 nested arrays reordered #65: got (%d, %q), want (200, ok:n65)", stReord, bodyReord)
		}
	})
}
