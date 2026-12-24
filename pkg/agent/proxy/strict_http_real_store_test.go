package proxy

import (
	"bufio"
	"context"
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
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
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
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "2")

	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		_ = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Port: 80}, db, models.OutgoingOptions{
			Mocking: true,
		})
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
		<-done
		t.Fatalf("write HTTP request failed: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		_ = clientConn.Close()
		<-done
		t.Fatalf("read HTTP response failed: %v", err)
	}
	respBytes, _ := io.ReadAll(resp.Body)
	status := resp.StatusCode
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return status, string(respBytes)
}

func TestStrictHTTP_S6_RealMockManagerServeExactTest(t *testing.T) {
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
		mm.ServeExactTest("tc-s6-seq", []*models.Mock{rec})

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
		// Third identical call with a refreshed login token must also answer.
		s3, b3 := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config",
			map[string]string{"Authorization": "Bearer live-tok-refreshed"}, "")
		if s3 != http.StatusOK || b3 != `{"feature":true}` {
			t.Fatalf("call 3 refreshed-token repeat got (%d, %q), want (200, feature=true)", s3, b3)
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
		mm.ServeExactTest("tc-s6-par", []*models.Mock{rec})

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
		mm.ServeExactTest("tc-s6-diff", []*models.Mock{rec})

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
		mm.ServeExactTest("tc-s6-sqs", []*models.Mock{rec})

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
		mm.ServeExactTest("tc-s6-proven", []*models.Mock{rec})

		parser := httpint.New(zap.NewNop())
		s1, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config", nil, "")
		if s1 != http.StatusOK {
			t.Fatalf("first call status = %d, want 200", s1)
		}
		s2, _ := sendRealStoreHTTP(t, parser, mm, http.MethodGet, "cfg.local", "/config", nil, "")
		if s2 != http.StatusBadGateway {
			t.Fatalf("KEPLOY_PROVEN=1 second call status = %d, want 502", s2)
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

func (w *heldOutsidePoolWrap) LoginHeaderPairs() *models.LoginHeaderPairs {
	if lp, ok := w.MockMemDb.(integrations.LoginHeaderPairStore); ok {
		return lp.LoginHeaderPairs()
	}
	return w.parent.LoginHeaderPairs()
}

func TestStrictHTTP_S19_RealMockManagerMockReplayOutsideTestPool(t *testing.T) {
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
			`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","item":"book"}`)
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

func TestStrictHTTP_S15_RealMockManagerLoginPreference(t *testing.T) {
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
