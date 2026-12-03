package models

import (
	"fmt"
	"strings"
	"testing"
)

func TestIsProtectedAbsentHeader(t *testing.T) {
	protected := []string{
		"",
		"   ",
		"authorization",
		"Authorization",
		"  AUTHORIZATION  ",
		"proxy-authorization",
		"Proxy-Authorization",
		"cookie",
		"Cookie",
		"set-cookie",
		"Set-Cookie",
		"host",
		"Host",
		"content-type",
		"Content-Type",
		"content-length",
		"Content-Length",
		"content-encoding",
		"Content-Encoding",
		"transfer-encoding",
		"Transfer-Encoding",
		"etag",
		"Digest",
		"Content-Digest",
		"User-Agent",
		"Accept",
		"Origin",
		"Referer",
		"X-Forwarded-For",
		"Idempotency-Key",
		"X-Idempotency-Key",
		"X-Csrf-Token",
		"X-Xsrf-Token",
		"X-Api-Key",
		"Api-Key",
		"X-Auth-Token",
		"X-Access-Token",
		"X-Goog-Api-Key",
		"Www-Authenticate",
		"X-Forwarded-Authorization",
		"Soapaction",
		"X-Rpc-Method",
		"X-Session-Token",
		"X-Session-Id",
		"X-Client-Secret",
		"X-Refresh-Token",
		"X-Custom-Jwt",
		"X-Bearer-Hint",
		"X-Private-Key",
		"X-Password-Hash",
		"X-Signature-V1",
		"X-Credential-Ref",
		"x-amz-date",
		"X-Amz-Security-Token",
		"X-Amz-Content-Sha256",
		":authority",
		":method",
		":path",
		":scheme",
		":status",
		"keploy-test-id",
		"Keploy-Mock-Id",
		"keploy",
		"grpc-status",
		"Grpc-Encoding",
		"grpc-timeout",
	}
	for _, k := range protected {
		if !IsProtectedHeader(k) {
			t.Errorf("IsProtectedHeader(%q) = false, want true", k)
		}
		if !IsProtectedAbsentHeader(k) {
			t.Errorf("IsProtectedAbsentHeader(%q) = false, want true", k)
		}
	}

	allowed := []string{
		"x-tenant-id",
		"X-Tenant-Id",
		"x-route-chain",
		"Elastic-Apm-Traceparent",
		"x-sampled",
		"x-b3-traceid",
		"x-custom-amz-like",
		"x-grpc-custom",
		"x-keploy-like",
		"X-Pod-Name",
		"X-Region",
	}
	for _, k := range allowed {
		if IsProtectedHeader(k) {
			t.Errorf("IsProtectedHeader(%q) = true, want false", k)
		}
		if IsProtectedAbsentHeader(k) {
			t.Errorf("IsProtectedAbsentHeader(%q) = true, want false", k)
		}
	}
}

func TestShadowsProtectedHeader(t *testing.T) {
	for _, shadowing := range []string{
		"",
		"   ",
		"key",
		"token",
		"x-id",
		"auth",
		"host",
		"amz",
		"secret",
		"cookie",
	} {
		if !ShadowsProtectedHeader(shadowing, nil) {
			t.Errorf("ShadowsProtectedHeader(%q, nil) = false, want true", shadowing)
		}
	}
	if !ShadowsProtectedHeader("x-custom", []string{"X-Custom-Secret"}) {
		t.Error("expected peer protected header X-Custom-Secret to be shadowed by x-custom")
	}
	for _, safe := range []string{"x-route-chain", "x-trace-id", "x-pod-name", "x-region"} {
		if ShadowsProtectedHeader(safe, []string{"X-Api-Key", "Authorization", "X-Other"}) {
			t.Errorf("ShadowsProtectedHeader(%q, peers) = true, want false", safe)
		}
	}
}

func TestMockFilterParamsValidateAbsentAgentHeaders(t *testing.T) {
	// Empty params are always valid.
	if err := (MockFilterParams{}).ValidateAbsentAgentHeaders(); err != nil {
		t.Fatalf("empty params failed validation: %v", err)
	}

	// Valid payload across all three fields.
	valid := MockFilterParams{
		AbsentPropagatedHeaders: map[string]string{"X-Tenant-Id": "tenant-a"},
		AbsentHopMintedHeaders:  map[string]string{"X-Route-Chain": "edge-east"},
		AbsentMintedAgentKeys:   []string{"Elastic-Apm-Traceparent", "x-sampled"},
	}
	if err := valid.ValidateAbsentAgentHeaders(); err != nil {
		t.Fatalf("valid params failed validation: %v", err)
	}

	// Protected headers rejected in all three fields.
	for _, key := range []string{
		"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "Host",
		"Content-Type", "Content-Length", "Content-Encoding", "Transfer-Encoding",
		"X-Amz-Date", ":authority", "keploy-test-id", "grpc-status",
		"X-Api-Key", "X-Auth-Token", "X-Session-Token", "X-Client-Secret",
		"Idempotency-Key", "Www-Authenticate",
	} {
		if err := (MockFilterParams{AbsentPropagatedHeaders: map[string]string{key: "v"}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected protected propagated key %q to fail validation", key)
		}
		if err := (MockFilterParams{AbsentHopMintedHeaders: map[string]string{key: "v"}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected protected hop-minted key %q to fail validation", key)
		}
		if err := (MockFilterParams{AbsentMintedAgentKeys: []string{key}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected protected minted key %q to fail validation", key)
		}
	}

	// Malformed header names rejected.
	for _, bad := range []string{"", "   ", " x-a", "x-a ", "x a", "x-a\r\n", "x-a:b", strings.Repeat("a", MaxAbsentHeaderNameBytes+1)} {
		if err := (MockFilterParams{AbsentPropagatedHeaders: map[string]string{bad: "v"}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected malformed propagated key %q to fail validation", bad)
		}
		if err := (MockFilterParams{AbsentHopMintedHeaders: map[string]string{bad: "v"}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected malformed hop-minted key %q to fail validation", bad)
		}
		if err := (MockFilterParams{AbsentMintedAgentKeys: []string{bad}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected malformed minted key %q to fail validation", bad)
		}
	}

	// Empty, whitespace, control-char, or over-length map values rejected.
	for _, badVal := range []string{"", "   ", "val\r\n", "val\x00", strings.Repeat("v", MaxAbsentHeaderValueBytes+1)} {
		if err := (MockFilterParams{AbsentPropagatedHeaders: map[string]string{"x-tenant-id": badVal}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected invalid propagated value %q (len=%d) to fail validation", badVal[:min(len(badVal), 16)], len(badVal))
		}
		if err := (MockFilterParams{AbsentHopMintedHeaders: map[string]string{"x-route-chain": badVal}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected invalid hop-minted value %q (len=%d) to fail validation", badVal[:min(len(badVal), 16)], len(badVal))
		}
	}

	// Over-count rejected.
	tooMany := make([]string, MaxAbsentAgentHeaderCount+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("x-hdr-%d", i)
	}
	if err := (MockFilterParams{AbsentMintedAgentKeys: tooMany}).ValidateAbsentAgentHeaders(); err == nil {
		t.Fatal("expected over-count minted keys to fail validation")
	}

	// Over total byte budget rejected.
	bigMap := make(map[string]string)
	chunk := strings.Repeat("x", MaxAbsentHeaderValueBytes)
	for i := 0; i < (MaxAbsentTotalBytes/MaxAbsentHeaderValueBytes)+1; i++ {
		bigMap[fmt.Sprintf("x-big-%d", i)] = chunk
	}
	if err := (MockFilterParams{AbsentPropagatedHeaders: bigMap}).ValidateAbsentAgentHeaders(); err == nil {
		t.Fatal("expected over-total-size map to fail validation")
	}
}
