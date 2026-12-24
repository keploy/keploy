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
			`<ReceiveMessageResponse><ReceiveMessageResult/></ReceiveMessageResponse>`,
			t0.Add(time.Second),
		)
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
