package http_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func redactTestSecret(v string) string {
	sum := sha256.Sum256([]byte("test-url-secret:" + v))
	return "pv_sec_" + hex.EncodeToString(sum[:10])
}

func serveOneRedactedURLHTTP(t *testing.T, mm *proxy.MockManager, rawReq []byte) (int, string) {
	t.Helper()
	h := httpparser.New(zap.NewNop())
	client, server := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "redacted-url-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "redacted-url-d")

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "api.example.com:80"}, mm, models.OutgoingOptions{})
		_ = server.Close()
	}()

	if _, err := client.Write(rawReq); err != nil {
		t.Fatalf("write request: %v", err)
	}
	br := bufio.NewReader(client)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = client.Close()
		<-errCh
		return 0, ""
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = client.Close()
	<-errCh
	return resp.StatusCode, string(bytes.TrimSpace(body))
}

func mkSecretRedactedHTTPMock(name, target, secretStandIn, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Noise:   []string{"^" + regexp.QuoteMeta(secretStandIn) + "$"},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":      "Http",
				"operation": "GET",
				"type":      "HTTP_CLIENT",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://api.example.com" + target,
				Header: map[string]string{
					"Host": "api.example.com",
				},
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
			ResTimestampMock: ts.Add(10 * time.Millisecond),
		},
	}
}

func TestHTTP_RedactedURLSecretMissBeforeConsumptionBothModes(t *testing.T) {
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, live string) (string, bool) {
		if strings.HasPrefix(live, "sk_live_") || strings.HasPrefix(live, "user") {
			return redactTestSecret(live), true
		}
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	path1 := "sk_live_H1PathUserOneAlpha99"
	path2 := "sk_live_H1PathUserTwoBravo88"
	path3 := "sk_live_H1PathUnrecorded77"

	sec1 := "user1_h1_sec_alpha99"
	sec2 := "user2_h1_sec_bravo88"
	sec3 := "user3_h1_unrec_charlie77"

	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	for _, proven := range []bool{false, true} {
		modeName := "default"
		if proven {
			modeName = "proven"
		}
		t.Run(modeName, func(t *testing.T) {
			if proven {
				t.Setenv(provenswitch.Env, "1")
			} else {
				t.Setenv(provenswitch.Env, "")
			}

			t.Run("path_segment", func(t *testing.T) {
				s1 := redactTestSecret(path1)
				s2 := redactTestSecret(path2)
				m1 := mkSecretRedactedHTTPMock("h1-path-u1", "/v1/"+s1+"/profile", s1, `{"path":"one"}`, base.Add(100*time.Millisecond))
				m2 := mkSecretRedactedHTTPMock("h1-path-u2", "/v1/"+s2+"/profile", s2, `{"path":"two"}`, base.Add(200*time.Millisecond))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, base.Add(2*time.Hour))
				if proven {
					mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})
				} else {
					mm.SetFilteredMocksWithMappingWindow([]*models.Mock{m1, m2}, nil, base, base.Add(5*time.Second))
				}

				req1 := []byte(fmt.Sprintf("GET /v1/%s/profile HTTP/1.1\r\nHost: api.example.com\r\n\r\n", path1))
				req2 := []byte(fmt.Sprintf("GET /v1/%s/profile HTTP/1.1\r\nHost: api.example.com\r\n\r\n", path2))
				req3 := []byte(fmt.Sprintf("GET /v1/%s/profile HTTP/1.1\r\nHost: api.example.com\r\n\r\n", path3))

				if code, body := serveOneRedactedURLHTTP(t, mm, req3); code == 200 {
					t.Fatalf("unrecorded path secret before consumption (%s) got 200 %q, want miss", modeName, body)
				}
				if code, body := serveOneRedactedURLHTTP(t, mm, req2); code != 200 || body != `{"path":"two"}` {
					t.Fatalf("opposite-order path2 (%s): got %d %q, want 200 {\"path\":\"two\"}", modeName, code, body)
				}
				if code, body := serveOneRedactedURLHTTP(t, mm, req1); code != 200 || body != `{"path":"one"}` {
					t.Fatalf("opposite-order path1 (%s): got %d %q, want 200 {\"path\":\"one\"}", modeName, code, body)
				}
				if code, body := serveOneRedactedURLHTTP(t, mm, req3); code == 200 {
					t.Fatalf("unrecorded path secret after consumption (%s) got 200 %q, want miss", modeName, body)
				}
			})

			t.Run("query_param", func(t *testing.T) {
				s1 := redactTestSecret(sec1)
				s2 := redactTestSecret(sec2)
				m1 := mkSecretRedactedHTTPMock("h1-query-u1", "/kv?api_secret="+s1, s1, `{"user":"one"}`, base.Add(100*time.Millisecond))
				m1.Spec.HTTPReq.URLParams = map[string]string{"api_secret": s1}
				m2 := mkSecretRedactedHTTPMock("h1-query-u2", "/kv?api_secret="+s2, s2, `{"user":"two"}`, base.Add(200*time.Millisecond))
				m2.Spec.HTTPReq.URLParams = map[string]string{"api_secret": s2}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, base.Add(2*time.Hour))
				if proven {
					mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})
				} else {
					mm.SetFilteredMocksWithMappingWindow([]*models.Mock{m1, m2}, nil, base, base.Add(5*time.Second))
				}

				req1 := []byte(fmt.Sprintf("GET /kv?api_secret=%s HTTP/1.1\r\nHost: api.example.com\r\n\r\n", sec1))
				req2 := []byte(fmt.Sprintf("GET /kv?api_secret=%s HTTP/1.1\r\nHost: api.example.com\r\n\r\n", sec2))
				req3 := []byte(fmt.Sprintf("GET /kv?api_secret=%s HTTP/1.1\r\nHost: api.example.com\r\n\r\n", sec3))

				if code, body := serveOneRedactedURLHTTP(t, mm, req3); code == 200 {
					t.Fatalf("unrecorded query secret before consumption (%s) got 200 %q, want miss", modeName, body)
				}
				if code, body := serveOneRedactedURLHTTP(t, mm, req2); code != 200 || body != `{"user":"two"}` {
					t.Fatalf("opposite-order query2 (%s): got %d %q, want 200 {\"user\":\"two\"}", modeName, code, body)
				}
				if code, body := serveOneRedactedURLHTTP(t, mm, req1); code != 200 || body != `{"user":"one"}` {
					t.Fatalf("opposite-order query1 (%s): got %d %q, want 200 {\"user\":\"one\"}", modeName, code, body)
				}
				if code, body := serveOneRedactedURLHTTP(t, mm, req3); code == 200 {
					t.Fatalf("unrecorded query secret after consumption (%s) got 200 %q, want miss", modeName, body)
				}
			})
		})
	}
}
