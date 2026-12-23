package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	httpParser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTPDecodeOpenAtStopThroughRealMockManager drives the HTTP replay parser
// against a real MockManager (which implements PerTestKeyRanger and
// SessionKeyReader) holding an OpenAtStop mock in both per-test and
// startup/session tiers across both KEPLOY_PROVEN modes, proving the O(1)
// openAtStopIndex presence gate admits the fallback and holds the watch
// instead of returning 502.
func TestHTTPDecodeOpenAtStopThroughRealMockManager(t *testing.T) {
	for _, tier := range []string{"per-test", "session"} {
		for _, proven := range []string{"0", "1"} {
			t.Run(tier+"/proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				now := time.Now()
				openMock := &models.Mock{
					Version: models.GetVersion(),
					Name:    "open-watch-" + tier,
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"name": "Http",
							"type": "Http",
						},
						ReqTimestampMock: now,
						ResTimestampMock: now,
						HTTPReq: &models.HTTPReq{
							Method:     models.Method("GET"),
							ProtoMajor: 1,
							ProtoMinor: 1,
							URL:        "http://cfg.example/v1/buckets/app?watch=true",
							URLParams:  map[string]string{"watch": "true"},
							Header:     map[string]string{"Host": "cfg.example"},
						},
						Fault: &models.Fault{
							Kind:       models.FaultTimeout,
							OpenAtStop: true,
						},
					},
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				if tier == "per-test" {
					openMock.TestModeInfo.Lifetime = models.LifetimePerTest
					mm.SetMocksWithWindow([]*models.Mock{openMock}, nil, models.BaseTime, now.Add(time.Hour))
				} else {
					openMock.TestModeInfo.Lifetime = models.LifetimeSession
					mm.SetMocksWithWindow(nil, []*models.Mock{openMock}, models.BaseTime, now.Add(time.Hour))
				}

				cConn, pConn := net.Pipe()
				t.Cleanup(func() { _ = cConn.Close(); _ = pConn.Close() })

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				parser := httpParser.New(zap.NewNop())
				done := make(chan error, 1)
				go func() {
					done <- parser.MockOutgoing(ctx, pConn, &models.ConditionalDstCfg{Addr: "cfg.example", Port: 80}, mm, models.OutgoingOptions{})
				}()

				rawReq := "GET /v1/buckets/app?watch=true HTTP/1.1\r\nHost: cfg.example\r\n\r\n"
				if _, err := io.WriteString(cConn, rawReq); err != nil {
					t.Fatalf("write request: %v", err)
				}

				respCh := make(chan *http.Response, 1)
				errCh := make(chan error, 1)
				go func() {
					r, rerr := http.ReadResponse(bufio.NewReader(cConn), nil)
					if rerr != nil {
						errCh <- rerr
						return
					}
					respCh <- r
				}()

				select {
				case r := <-respCh:
					_ = r.Body.Close()
					t.Fatalf("open-at-stop watch over real MockManager answered HTTP %d, want hold", r.StatusCode)
				case err := <-errCh:
					t.Fatalf("open-at-stop watch over real MockManager closed early: %v", err)
				case <-time.After(250 * time.Millisecond):
					// Held cleanly without writing 502 or closing!
				}

				cancel()
				_ = cConn.Close()
				_ = pConn.Close()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("MockOutgoing did not exit after cancel")
				}
			})
		}
	}
}
