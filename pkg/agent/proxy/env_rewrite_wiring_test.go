package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type envRewriteProbe struct {
	ctxProbe
	saw chan []models.EnvRewrite
}

func (p envRewriteProbe) RecordOutgoing(ctx context.Context, _ *integrations.RecordSession) error {
	p.saw <- models.EnvRewritesOf(ctx)
	return nil
}

func (p envRewriteProbe) MockOutgoing(ctx context.Context, _ net.Conn, _ *models.ConditionalDstCfg, _ integrations.MockMemDb, _ models.OutgoingOptions) error {
	p.saw <- models.EnvRewritesOf(ctx)
	return nil
}

// TestProxyMockCarriesEnvRewritesToParserCtx verifies that Proxy.Mock stores
// session env rewrites from ctx and attaches them to every connection's parser
// ctx, and clears them on the next session without rewrites, in both
// KEPLOY_PROVEN modes.
func TestProxyMockCarriesEnvRewritesToParserCtx(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("proven=%v", on), func(t *testing.T) {
			if on {
				t.Setenv("KEPLOY_PROVEN", "1")
			} else {
				t.Setenv("KEPLOY_PROVEN", "")
			}
			upstream := keepAliveHTTPUpstream(t)
			cfg := config.New()
			cfg.Agent.Mode = models.MODE_TEST
			p := New(zap.NewNop(), fakeDestInfo{dest: ipv4Dest(t, upstream)}, cfg)
			probe := envRewriteProbe{saw: make(chan []models.EnvRewrite, 1)}
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{"probe": probe}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: "probe"}}
			opts := models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}
			rw := []models.EnvRewrite{{Key: "CLOUD_VPC", Recorded: "vpc-prod", Replayed: "vpc-replay"}}
			round := func(ctx context.Context) []models.EnvRewrite {
				_ = p.Mock(ctx, opts)
				app, src := acceptedConn(t)
				done := make(chan error, 1)
				go func() { done <- p.handleConnection(context.Background(), src) }()
				if _, err := io.WriteString(app, "GET /q HTTP/1.1\r\nHost: dependency\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				saw := awaitEvent(t, probe.saw, "parser handed the connection")
				_ = awaitEvent(t, done, "handleConnection returning")
				return saw
			}
			if got := round(models.WithEnvRewrites(context.Background(), rw)); !reflect.DeepEqual(got, rw) {
				t.Fatalf("auto-replay session: parser ctx carried %v, want %v", got, rw)
			}
			if got := round(context.Background()); got != nil {
				t.Fatalf("next session without rewrites: parser ctx still carried %v (leak)", got)
			}
		})
	}
}
