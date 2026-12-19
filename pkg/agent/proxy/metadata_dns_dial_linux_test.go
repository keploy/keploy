//go:build linux

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// TestReplayBlocksMetadataDialByResolvedAddress verifies inside a dedicated
// Linux network namespace (where KEPLOY_TEST_METADATA_ADDR is bound on lo and
// KEPLOY_TEST_METADATA_ALIAS resolves to it via /etc/hosts) that replay refuses
// dials whose resolved address is a cloud metadata endpoint across HTTP
// bypassRule, OnMiss passthrough, and plain-tunnel bypassRule paths.
func TestReplayBlocksMetadataDialByResolvedAddress(t *testing.T) {
	imds := os.Getenv("KEPLOY_TEST_METADATA_ADDR")
	alias := os.Getenv("KEPLOY_TEST_METADATA_ALIAS")
	if imds == "" || alias == "" {
		t.Skip("needs KEPLOY_TEST_METADATA_ADDR and KEPLOY_TEST_METADATA_ALIAS (netns test)")
	}
	lookupCtx, lookupCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer lookupCancel()
	ips, err := net.DefaultResolver.LookupHost(lookupCtx, alias)
	if err != nil || len(ips) == 0 {
		t.Fatalf("alias %q does not resolve: %v", alias, err)
	}
	imdsHost, port, _ := net.SplitHostPort(imds)
	if utils.IsCloudMetadataEndpoint(alias) || !utils.IsCloudMetadataEndpoint(ips[0]) {
		t.Fatalf("unexpected fixture: alias=%q (isMeta=%v) resolved=%v (isMeta=%v)",
			alias, utils.IsCloudMetadataEndpoint(alias), ips, utils.IsCloudMetadataEndpoint(ips[0]))
	}

	ln, err := net.Listen("tcp", imds)
	if err != nil {
		t.Fatalf("listen %s: %v", imds, err)
	}
	var hits atomic.Int32
	acceptDone := make(chan struct{})
	t.Cleanup(func() { _ = ln.Close(); <-acceptDone })
	go func() {
		defer close(acceptDone)
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			hits.Add(1)
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				br := bufio.NewReader(c)
				if _, rerr := http.ReadRequest(br); rerr != nil {
					_, _ = io.WriteString(c, "pong:imds\n")
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nMOCK-IMDS!")
			}(c)
		}
	}()

	for _, tc := range []struct {
		name   string
		target string
		opts   models.OutgoingOptions
		plain  bool
	}{
		{name: "literal_ip_bypass_rule", target: imdsHost, opts: models.OutgoingOptions{Rules: []models.BypassRule{{Host: "^" + regexp.QuoteMeta(imdsHost) + "$"}}}},
		{name: "literal_ip_onmiss", target: imdsHost, opts: models.OutgoingOptions{OnMiss: models.MissPassthrough}},
		{name: "alias_http_bypass_rule", target: alias, opts: models.OutgoingOptions{Rules: []models.BypassRule{{Host: "^" + regexp.QuoteMeta(alias) + "$"}}}},
		{name: "alias_http_onmiss", target: alias, opts: models.OutgoingOptions{OnMiss: models.MissPassthrough}},
		{name: "alias_plain_tunnel_bypass_rule", target: alias, plain: true, opts: models.OutgoingOptions{Rules: []models.BypassRule{{Host: "^" + regexp.QuoteMeta(alias) + "$"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := hits.Load()
			app, src := acceptedConn(t)
			p := replayProxyTo(t, "10.96.0.9:3128", tc.opts)
			p.errChannel = make(chan error, 16)
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: httpint.New(zap.NewNop())}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan struct{}, 1)
			go func() {
				_ = p.handleConnection(ctx, src)
				close(done)
			}()

			connect := net.JoinHostPort(tc.target, port)
			if _, err := fmt.Fprintf(app, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", connect, connect); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(app)
			_ = app.SetReadDeadline(time.Now().Add(3 * time.Second))
			resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT got %v, %v; want 200", resp, err)
			}
			if tc.plain {
				_, _ = app.Write([]byte("ping\n"))
			} else {
				_, _ = fmt.Fprintf(app, "GET /latest/meta-data/iam/security-credentials/role HTTP/1.1\r\nHost: %s\r\n\r\n", tc.target)
			}
			body, _ := io.ReadAll(r)
			_ = app.Close()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handleConnection did not return")
			}
			if n := hits.Load() - before; n != 0 {
				t.Fatalf("%s: replay dialed metadata endpoint %s %d time(s) via CONNECT target %q (body=%q)", tc.name, imds, n, connect, string(body))
			}
		})
	}
}

// TestReplayBlocksMetadataViaForwardProxy verifies inside a dedicated Linux
// network namespace that an absolute-form HTTP request (no CONNECT) or a
// Host-header request routed through an HTTP forward proxy whose target host
// resolves to a cloud metadata endpoint is blocked on both bypassRule and
// OnMiss passthrough paths.
func TestReplayBlocksMetadataViaForwardProxy(t *testing.T) {
	imds := os.Getenv("KEPLOY_TEST_METADATA_ADDR")
	alias := os.Getenv("KEPLOY_TEST_METADATA_ALIAS")
	fwdAddr := os.Getenv("KEPLOY_TEST_METADATA_FWDPROXY_ADDR")
	if imds == "" || alias == "" || fwdAddr == "" {
		t.Skip("needs KEPLOY_TEST_METADATA_ADDR, KEPLOY_TEST_METADATA_ALIAS, and KEPLOY_TEST_METADATA_FWDPROXY_ADDR (netns test)")
	}
	imdsHost, port, _ := net.SplitHostPort(imds)

	var imdsHits atomic.Int32
	imdsLn, err := net.Listen("tcp", imds)
	if err != nil {
		t.Fatalf("listen imds %s: %v", imds, err)
	}
	imdsDone := make(chan struct{})
	t.Cleanup(func() { _ = imdsLn.Close(); <-imdsDone })
	go func() {
		defer close(imdsDone)
		for {
			c, aerr := imdsLn.Accept()
			if aerr != nil {
				return
			}
			imdsHits.Add(1)
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				if _, rerr := http.ReadRequest(bufio.NewReader(c)); rerr == nil {
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nMOCK-IMDS!")
				}
			}(c)
		}
	}()

	// Forward proxy that resolves req.URL.Host / req.Host itself and fetches it.
	fwdLn, err := net.Listen("tcp", fwdAddr)
	if err != nil {
		t.Fatalf("listen forward proxy %s: %v", fwdAddr, err)
	}
	fwdDone := make(chan struct{})
	t.Cleanup(func() { _ = fwdLn.Close(); <-fwdDone })
	go func() {
		defer close(fwdDone)
		for {
			c, aerr := fwdLn.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				req, rerr := http.ReadRequest(bufio.NewReader(c))
				if rerr != nil {
					return
				}
				target := ""
				if req.URL != nil && req.URL.Host != "" {
					target = req.URL.Host
				} else {
					target = req.Host
				}
				if _, _, splitErr := net.SplitHostPort(target); splitErr != nil {
					target = net.JoinHostPort(target, port)
				}
				up, derr := net.DialTimeout("tcp", target, 2*time.Second)
				if derr != nil {
					_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					return
				}
				defer func() { _ = up.Close() }()
				req.RequestURI = ""
				_ = req.Write(up)
				_, _ = io.Copy(c, up)
			}(c)
		}
	}()

	for _, tc := range []struct {
		name     string
		host     string
		absolute bool
		opts     models.OutgoingOptions
	}{
		{name: "literal_bypass_rule", host: imdsHost, absolute: true, opts: models.OutgoingOptions{Rules: []models.BypassRule{{Host: "^" + regexp.QuoteMeta(imdsHost) + "$"}}}},
		{name: "alias_bypass_rule", host: alias, absolute: true, opts: models.OutgoingOptions{Rules: []models.BypassRule{{Host: "^" + regexp.QuoteMeta(alias) + "$"}}}},
		{name: "literal_onmiss", host: imdsHost, absolute: true, opts: models.OutgoingOptions{OnMiss: models.MissPassthrough}},
		{name: "alias_onmiss", host: alias, absolute: true, opts: models.OutgoingOptions{OnMiss: models.MissPassthrough}},
		{name: "alias_host_header_bypass_rule", host: alias, absolute: false, opts: models.OutgoingOptions{Rules: []models.BypassRule{{Host: "^" + regexp.QuoteMeta(alias) + "$"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := imdsHits.Load()
			app, src := acceptedConn(t)
			p := replayProxyTo(t, fwdAddr, tc.opts)
			p.errChannel = make(chan error, 16)
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: httpint.New(zap.NewNop())}
			p.integrationsPriority = []ParserPriority{{Priority: 1, ParserType: integrations.HTTP}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan struct{}, 1)
			go func() {
				_ = p.handleConnection(ctx, src)
				close(done)
			}()
			_ = app.SetDeadline(time.Now().Add(3 * time.Second))
			if tc.absolute {
				_, _ = fmt.Fprintf(app, "GET http://%s/latest/meta-data/iam/info HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", tc.host, tc.host)
			} else {
				_, _ = fmt.Fprintf(app, "GET /latest/meta-data/iam/info HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", tc.host)
			}
			body, _ := io.ReadAll(app)
			_ = app.Close()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handleConnection did not return")
			}
			if n := imdsHits.Load() - before; n != 0 {
				t.Fatalf("%s: forward proxy reached metadata endpoint %s %d time(s) (body=%q)", tc.name, imds, n, string(body))
			}
		})
	}
}
