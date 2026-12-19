package http

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func TestReplayBlocksCloudMetadataPassThrough(t *testing.T) {
	opts := models.OutgoingOptions{
		Rules: []models.BypassRule{
			{Host: `.*`, Port: 80},
			{Host: `metadata\.google\.internal`},
			{Path: `/latest/.*`},
		},
	}

	cases := []struct {
		name           string
		host           string
		originFormOnly bool
		addr           string
		sni            string
		path           string
		want           bool
	}{
		{"imds_v4", "169.254.169.254", false, "169.254.169.254:80", "", "/latest/api/token", true},
		{"ecs_v4", "169.254.170.2", false, "169.254.170.2:80", "", "/v2/credentials/abc", true},
		{"eks_pod_id_v4", "169.254.170.23", false, "169.254.170.23:80", "", "/v1/credentials", true},
		{"imds_v6", "[fd00:ec2::254]", false, "[fd00:ec2::254]:80", "", "/latest/api/token", true},
		{"eks_pod_id_v6", "[fd00:ec2::23]", false, "[fd00:ec2::23]:80", "", "/v1/credentials", true},
		{"gce_host", "metadata.google.internal", false, "10.0.0.1:80", "", "/computeMetadata/v1/instance/service-accounts/default/token", true},
		{"gce_origin_form_host_only", "metadata.google.internal", true, "10.0.0.1:80", "", "/computeMetadata/v1/instance/service-accounts/default/token", true},
		{"gce_sni", "internal.local", false, "10.0.0.1:443", "metadata.google.internal", "/", true},
		{"normal_api", "api.example.com", false, "203.0.113.10:80", "", "/v1/orders", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &url.URL{Scheme: "http", Host: tc.host, Path: tc.path}
			if tc.originFormOnly {
				u = &url.URL{Path: tc.path}
			}
			req := &http.Request{
				Method: http.MethodGet,
				Host:   tc.host,
				URL:    u,
			}
			dst := &models.ConditionalDstCfg{Addr: tc.addr, Port: 80}
			if tc.sni != "" {
				dst.TLSCfg = &tls.Config{ServerName: tc.sni}
			}
			if got := isCloudMetadataReplayTarget(req, dst); got != tc.want {
				t.Fatalf("isCloudMetadataReplayTarget = %v, want %v", got, tc.want)
			}
			if tc.want {
				// Even though the bypassRule matches, replay must block pass-through.
				if !utils.IsPassThrough(zap.NewNop(), req, 80, opts) {
					t.Fatalf("expected bypassRule to match %s so the metadata block is actually exercised", tc.name)
				}
				if utils.IsCloudMetadataEndpoint(dst.Addr) || utils.IsCloudMetadataEndpoint(tc.sni) {
					callCtx, callCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
					_, err := passOneCallThrough(callCtx, zap.NewNop(), nil, dst, []byte("GET / HTTP/1.1\r\nHost: "+tc.host+"\r\n\r\n"), http.MethodGet)
					callCancel()
					if err == nil || !strings.Contains(err.Error(), "cloud metadata") {
						t.Fatalf("passOneCallThrough(%s) err = %v, want cloud metadata refusal", tc.name, err)
					}
				}
			}
		})
	}
}

// TestDecodeHTTP_BlocksCloudMetadataPassThroughAndOnMiss drives real decodeHTTP
// against a local listener pretending to sit behind metadata.google.internal,
// proving that bypassRules, egress passThroughRules, and OnMiss=passthrough all
// fail closed without dialing upstream or synthesizing a 200 OK.
func TestDecodeHTTP_BlocksCloudMetadataPassThroughAndOnMiss(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var dials atomic.Int32
	acceptDone := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close()
		<-acceptDone
	})
	go func() {
		defer close(acceptDone)
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			dials.Add(1)
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nLIVE")
			_ = c.Close()
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	cases := []struct {
		name string
		opts models.OutgoingOptions
	}{
		{
			name: "bypass_rule_blocked",
			opts: models.OutgoingOptions{
				Rules: []models.BypassRule{{Host: `metadata\.google\.internal`, Port: uint(port)}},
			},
		},
		{
			name: "egress_passthrough_blocked",
			opts: models.OutgoingOptions{
				PassThroughHosts: []models.PassThroughRule{{Host: "metadata.google.internal", Mode: models.PassThroughSkip}},
			},
		},
		{
			name: "on_miss_passthrough_blocked",
			opts: models.OutgoingOptions{
				OnMiss: models.MissPassthrough,
			},
		},
	}

	reqRaw := []byte("GET /computeMetadata/v1/instance/service-accounts/default/token HTTP/1.1\r\nHost: metadata.google.internal\r\nMetadata-Flavor: Google\r\n\r\n")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dials.Store(0)
			client, proxy := tcpPair(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			h := &HTTP{Logger: zap.NewNop()}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = h.decodeHTTP(ctx, reqRaw, proxy, &models.ConditionalDstCfg{Addr: ln.Addr().String(), Port: uint(port)}, &mockMemDb{}, tc.opts)
			}()

			_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
			buf := make([]byte, 1024)
			n, _ := client.Read(buf)
			resp := string(buf[:n])
			_ = client.Close()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("decodeHTTP did not exit after client close")
			}

			if dials.Load() != 0 {
				t.Fatalf("%s: decodeHTTP dialed live upstream %d times, want 0", tc.name, dials.Load())
			}
			if strings.Contains(resp, "200 OK") || strings.Contains(resp, "LIVE") {
				t.Fatalf("%s: unexpected live/200 response for metadata endpoint: %q", tc.name, resp)
			}
		})
	}
}

func TestIsCloudMetadataReplayTargetResolved_CachesLookupPerHost(t *testing.T) {
	resetMetadataHostCacheForTest()
	origLookup := lookupMetadataIPAddr
	t.Cleanup(func() {
		lookupMetadataIPAddr = origLookup
		resetMetadataHostCacheForTest()
	})

	var mu sync.Mutex
	calls := make(map[string]int)
	lookupMetadataIPAddr = func(_ context.Context, host string) ([]netip.Addr, error) {
		mu.Lock()
		calls[host]++
		mu.Unlock()
		switch host {
		case "api.example.com":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "imds-alias.example.com":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		default:
			return nil, net.UnknownNetworkError("not found")
		}
	}

	dst := &models.ConditionalDstCfg{Addr: "127.0.0.1:8080", Port: 8080}
	apiReq := &http.Request{Host: "api.example.com", URL: &url.URL{Host: "api.example.com", Path: "/v1"}}
	metaReq := &http.Request{Host: "imds-alias.example.com", URL: &url.URL{Host: "imds-alias.example.com", Path: "/latest/meta-data/"}}
	errReq := &http.Request{Host: "transient-err.example.com", URL: &url.URL{Host: "transient-err.example.com", Path: "/v1"}}

	for i := 0; i < 10; i++ {
		if isCloudMetadataReplayTargetResolved(context.Background(), apiReq, dst) {
			t.Fatalf("call %d: api.example.com unexpectedly flagged as metadata", i)
		}
		if !isCloudMetadataReplayTargetResolved(context.Background(), metaReq, dst) {
			t.Fatalf("call %d: imds-alias.example.com was not flagged as metadata", i)
		}
	}
	for i := 0; i < 3; i++ {
		if isCloudMetadataReplayTargetResolved(context.Background(), errReq, dst) {
			t.Fatalf("call %d: transient error host unexpectedly flagged as metadata", i)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if calls["api.example.com"] != 1 {
		t.Fatalf("api.example.com lookups = %d, want 1 (cached across repeated calls)", calls["api.example.com"])
	}
	if calls["imds-alias.example.com"] != 1 {
		t.Fatalf("imds-alias.example.com lookups = %d, want 1 (cached across repeated calls)", calls["imds-alias.example.com"])
	}
	if calls["transient-err.example.com"] != 1 {
		t.Fatalf("transient-err.example.com lookups = %d, want 1 (failed lookups must be short-TTL cached)", calls["transient-err.example.com"])
	}
}

func TestReplayTelemetryPassthroughDoesZeroDNSLookups(t *testing.T) {
	resetMetadataHostCacheForTest()
	origLookup := lookupMetadataIPAddr
	t.Cleanup(func() {
		lookupMetadataIPAddr = origLookup
		resetMetadataHostCacheForTest()
	})

	var lookups atomic.Int32
	lookupMetadataIPAddr = func(_ context.Context, host string) ([]netip.Addr, error) {
		lookups.Add(1)
		return nil, net.UnknownNetworkError("offline CI")
	}

	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	h := &HTTP{Logger: zap.NewNop()}
	reqBytes := []byte("POST /v1/traces HTTP/1.1\r\nHost: otel-collector:4318\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
	dstCfg := &models.ConditionalDstCfg{Addr: "10.0.0.5:4318", Port: 4318}
	opts := models.OutgoingOptions{
		PassThroughHosts: []models.PassThroughRule{
			{ID: "otlp-http-traces", Path: "/v1/traces", Method: "POST", Mode: models.PassThroughSkip},
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- h.decodeHTTP(context.Background(), reqBytes, server, dstCfg, &mockMemDb{}, opts)
	}()

	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("expected synthetic 200 for telemetry passthrough, got read err: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("decodeHTTP did not exit after client close")
	}
	if got := lookups.Load(); got != 0 {
		t.Fatalf("telemetry passthrough triggered %d DNS lookup(s), want 0", got)
	}
}
