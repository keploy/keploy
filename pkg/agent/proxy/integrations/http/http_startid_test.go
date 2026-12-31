package http_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildStartIDHTTPMock(name, path, body, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
			Consume:         models.ConsumeReuse,
		},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":      "Http",
				"operation": "POST",
				"type":      "HTTP_CLIENT",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://api.internal" + path,
				Header: map[string]string{
					"Host":           "api.internal",
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(body)),
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    200,
				StatusMessage: "OK",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
	}
}

func TestHTTP_StartID_12Callers_MultiCustomer_ReadAndBareWrite(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	testStart := base.Add(10 * time.Second)
	testEnd := base.Add(20 * time.Second)
	const customers = 12

	var sess []*models.Mock
	for i := 0; i < customers; i++ {
		cust := fmt.Sprintf("tenant-%02d", i)
		ts := base.Add(time.Duration(i) * 20 * time.Millisecond)
		readBody := fmt.Sprintf(`{"customer":"%s","request_id":"11111111-1111-4111-8111-%012d"}`, cust, i)
		readResp := fmt.Sprintf(`{"customer":"%s","tier":"enterprise-%02d"}`, cust, i)
		sess = append(sess, buildStartIDHTTPMock(fmt.Sprintf("start-read-%02d", i), "/v1/config", readBody, readResp, ts))

		writeBody := fmt.Sprintf(`{"customer":"%s","event":"boot","request_id":"22222222-2222-4222-8222-%012d"}`, cust, i)
		sess = append(sess, buildStartIDHTTPMock(fmt.Sprintf("start-write-%02d", i), "/v1/boot-ack", writeBody, `{}`, ts.Add(10*time.Millisecond)))
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: testStart, End: testEnd},
	})
	mm.SetMocksWithWindow(nil, sess, models.BaseTime, testEnd.Add(time.Hour))

	h := httpparser.New(zap.NewNop())

	var wg sync.WaitGroup
	errCh := make(chan error, customers*2)
	for i := 0; i < customers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cust := fmt.Sprintf("tenant-%02d", id)
			c, s := net.Pipe()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, models.ClientConnectionIDKey, fmt.Sprintf("sid-c-%d", id))
			ctx = context.WithValue(ctx, models.DestConnectionIDKey, fmt.Sprintf("sid-d-%d", id))
			done := make(chan error, 1)
			go func() {
				done <- h.MockOutgoing(ctx, s, &models.ConditionalDstCfg{Addr: "api.internal:80"}, mm, models.OutgoingOptions{})
				_ = s.Close()
			}()
			br := bufio.NewReader(c)

			// 1. Read with new UUID: exact customer body must match.
			readBody := fmt.Sprintf(`{"customer":"%s","request_id":"aaaaaaaa-bbbb-4ccc-8ddd-%012d"}`, cust, 9000+id)
			wantRead := fmt.Sprintf(`{"customer":"%s","tier":"enterprise-%02d"}`, cust, id)
			rawRead := fmt.Sprintf("POST /v1/config HTTP/1.1\r\nHost: api.internal\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(readBody), readBody)
			if _, err := c.Write([]byte(rawRead)); err != nil {
				errCh <- fmt.Errorf("caller %d read write: %w", id, err)
				_ = c.Close()
				<-done
				return
			}
			respR, err := http.ReadResponse(br, nil)
			if err != nil {
				errCh <- fmt.Errorf("caller %d read resp: %w", id, err)
				_ = c.Close()
				<-done
				return
			}
			gotR, _ := io.ReadAll(respR.Body)
			_ = respR.Body.Close()
			if respR.StatusCode != 200 || string(bytes.TrimSpace(gotR)) != wantRead {
				errCh <- fmt.Errorf("caller %d read: got %d %q, want 200 %q", id, respR.StatusCode, string(gotR), wantRead)
			}

			// 2. Bare-receipt write with new UUID: must answer 200 {}.
			writeBody := fmt.Sprintf(`{"customer":"%s","event":"boot","request_id":"cccccccc-dddd-4eee-8fff-%012d"}`, cust, 9000+id)
			rawWrite := fmt.Sprintf("POST /v1/boot-ack HTTP/1.1\r\nHost: api.internal\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(writeBody), writeBody)
			if _, err := c.Write([]byte(rawWrite)); err != nil {
				errCh <- fmt.Errorf("caller %d write send: %w", id, err)
				_ = c.Close()
				<-done
				return
			}
			respW, err := http.ReadResponse(br, nil)
			if err != nil {
				errCh <- fmt.Errorf("caller %d write resp: %w", id, err)
				_ = c.Close()
				<-done
				return
			}
			gotW, _ := io.ReadAll(respW.Body)
			_ = respW.Body.Close()
			if respW.StatusCode != 200 || string(bytes.TrimSpace(gotW)) != `{}` {
				errCh <- fmt.Errorf("caller %d bare write: got %d %q, want 200 {}", id, respW.StatusCode, string(gotW))
			}

			_ = c.Close()
			<-done
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
