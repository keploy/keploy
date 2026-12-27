package proxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"testing"
	"time"

	httpParser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func sendMaskedURLOrderReq(t *testing.T, pool *MockManager, rawReq []byte) (int, string) {
	t.Helper()
	appConn, agentConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-masked-order")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-masked-order")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&httpParser.HTTP{Logger: zap.NewNop()}).MockOutgoing(ctx, agentConn,
			&models.ConditionalDstCfg{Addr: "10.0.0.10:443", Port: 443}, pool, models.OutgoingOptions{})
	}()
	defer func() {
		cancel()
		_ = appConn.Close()
		_ = agentConn.Close()
		<-done
	}()
	_ = appConn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := appConn.Write(rawReq); err != nil {
		t.Fatalf("write request: %v", err)
	}
	parsedReq, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(rawReq)))
	if err != nil {
		t.Fatalf("parse request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(appConn), parsedReq)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

func makeMaskedAddressMock(name, rawURL string, params map[string]string, maskedVal, body string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Noise:   []string{"^" + regexp.QuoteMeta(maskedVal) + "$"},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":      "Http",
				"type":      models.HTTPClient,
				"operation": "GET",
				"connID":    "0",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				URLParams:  params,
				Header:     map[string]string{"Host": "api.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(body)),
				},
				Body: body,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(10 * time.Millisecond),
		},
	}
}

func newMaskedAddressPool(t *testing.T, mocks []*models.Mock, base time.Time) *MockManager {
	t.Helper()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.SetFilteredMocksWithMappingWindow(mocks, nil, base, base.Add(5*time.Second))
	return mm
}

func TestCompareMaskedAddressValuesFirst(t *testing.T) {
	t.Cleanup(func() { httpParser.SetURLRedaction(nil) })

	const (
		key1 = "live_account1_key_alpha99"
		key2 = "live_account2_key_bravo88"
		key3 = "live_account3_key_charlie77"
		red1 = "masked_acct1_val_1122aabb"
		red2 = "masked_acct2_val_3344ccdd"
		u1   = "11111111-1111-4111-8111-111111111111"
		u2   = "22222222-2222-4222-8222-222222222222"
		uA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		uB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		ans1 = `{"account":"first"}`
		ans2 = `{"account":"second"}`
	)
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	httpParser.SetURLRedaction(func(site httpParser.URLRedactionSite, live string) (string, bool) {
		switch live {
		case key1:
			return red1, true
		case key2:
			return red2, true
		default:
			return "", false
		}
	})

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("query_masked_with_dynamic_param", func(t *testing.T) {
				for _, reverse := range []bool{false, true} {
					name := "order_1_2"
					if reverse {
						name = "order_2_1"
					}
					t.Run(name, func(t *testing.T) {
						m1 := makeMaskedAddressMock("q-1", "/kv?api_key="+red1+"&trace="+u1,
							map[string]string{"api_key": red1, "trace": u1}, red1, ans1, base.Add(100*time.Millisecond))
						m2 := makeMaskedAddressMock("q-2", "/kv?api_key="+red2+"&trace="+u2,
							map[string]string{"api_key": red2, "trace": u2}, red2, ans2, base.Add(200*time.Millisecond))
						mocks := []*models.Mock{m1, m2}
						if reverse {
							mocks = []*models.Mock{m2, m1}
						}
						mm := newMaskedAddressPool(t, mocks, base)

						req2 := []byte("GET /kv?api_key=" + key2 + "&trace=" + uA + " HTTP/1.1\r\nHost: api.internal\r\n\r\n")
						code2, body2 := sendMaskedURLOrderReq(t, mm, req2)
						if code2 != http.StatusOK || body2 != ans2 {
							t.Errorf("key2 with dynamic trace: status=%d body=%q, want 200 %s", code2, body2, ans2)
						}

						req1 := []byte("GET /kv?api_key=" + key1 + "&trace=" + uB + " HTTP/1.1\r\nHost: api.internal\r\n\r\n")
						code1, body1 := sendMaskedURLOrderReq(t, mm, req1)
						if code1 != http.StatusOK || body1 != ans1 {
							t.Errorf("key1 with dynamic trace: status=%d body=%q, want 200 %s", code1, body1, ans1)
						}
					})
				}
			})

			t.Run("path_masked_with_dynamic_segment", func(t *testing.T) {
				for _, reverse := range []bool{false, true} {
					name := "order_1_2"
					if reverse {
						name = "order_2_1"
					}
					t.Run(name, func(t *testing.T) {
						m1 := makeMaskedAddressMock("p-1", "/v1/accounts/"+red1+"/items/"+u1,
							nil, red1, ans1, base.Add(100*time.Millisecond))
						m2 := makeMaskedAddressMock("p-2", "/v1/accounts/"+red2+"/items/"+u2,
							nil, red2, ans2, base.Add(200*time.Millisecond))
						mocks := []*models.Mock{m1, m2}
						if reverse {
							mocks = []*models.Mock{m2, m1}
						}
						mm := newMaskedAddressPool(t, mocks, base)

						req2 := []byte("GET /v1/accounts/" + key2 + "/items/" + uA + " HTTP/1.1\r\nHost: api.internal\r\n\r\n")
						code2, body2 := sendMaskedURLOrderReq(t, mm, req2)
						if code2 != http.StatusOK || body2 != ans2 {
							t.Errorf("path key2 with dynamic segment: status=%d body=%q, want 200 %s", code2, body2, ans2)
						}

						req1 := []byte("GET /v1/accounts/" + key1 + "/items/" + uB + " HTTP/1.1\r\nHost: api.internal\r\n\r\n")
						code1, body1 := sendMaskedURLOrderReq(t, mm, req1)
						if code1 != http.StatusOK || body1 != ans1 {
							t.Errorf("path key1 with dynamic segment: status=%d body=%q, want 200 %s", code1, body1, ans1)
						}
					})
				}
			})

			t.Run("unrecorded_key_shipped_keeps_answering", func(t *testing.T) {
				if proven == "1" {
					return
				}
				m1 := makeMaskedAddressMock("u-1", "/kv?api_key="+red1,
					map[string]string{"api_key": red1}, red1, ans1, base.Add(100*time.Millisecond))
				mm := newMaskedAddressPool(t, []*models.Mock{m1}, base)
				req3 := []byte("GET /kv?api_key=" + key3 + " HTTP/1.1\r\nHost: api.internal\r\n\r\n")
				code3, _ := sendMaskedURLOrderReq(t, mm, req3)
				if code3 != http.StatusOK {
					t.Errorf("unrecorded live key in shipped mode must still answer (3.13.23 parity): got status=%d, want 200", code3)
				}
			})
		})
	}
}
