package models

import (
	"fmt"
	"slices"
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

func TestProtectedHeaderCanonicalLiteralTable(t *testing.T) {
	// Literal table pinning ALL 4 prefixes, ALL 53 exact names, and ALL 18
	// sensitive substrings (no iterating over package variables).
	prefixExamples := []string{
		":path",
		"keploy-id",
		"grpc-status",
		"x-amz-date",
	}
	for _, hdr := range prefixExamples {
		if !IsProtectedHeader(hdr) {
			t.Errorf("prefix example IsProtectedHeader(%q) = false, want true", hdr)
		}
	}

	exactNamesLiteral := []string{
		"accept",
		"accept-charset",
		"accept-encoding",
		"accept-language",
		"api-key",
		"authorization",
		"cache-control",
		"connection",
		"content-digest",
		"content-disposition",
		"content-encoding",
		"content-language",
		"content-length",
		"content-location",
		"content-md5",
		"content-range",
		"content-type",
		"cookie",
		"digest",
		"etag",
		"expect",
		"host",
		"idempotency-key",
		"if-match",
		"if-modified-since",
		"if-none-match",
		"if-unmodified-since",
		"keep-alive",
		"origin",
		"pragma",
		"proxy-authorization",
		"range",
		"referer",
		"set-cookie",
		"soapaction",
		"te",
		"trailer",
		"transfer-encoding",
		"upgrade",
		"user-agent",
		"www-authenticate",
		"x-access-token",
		"x-api-key",
		"x-auth-token",
		"x-csrf-token",
		"x-forwarded-authorization",
		"x-forwarded-for",
		"x-forwarded-host",
		"x-forwarded-proto",
		"x-goog-api-key",
		"x-idempotency-key",
		"x-rpc-method",
		"x-xsrf-token",
	}
	if len(exactNamesLiteral) != 53 {
		t.Fatalf("literal exactNames table len = %d, want 53", len(exactNamesLiteral))
	}
	for _, hdr := range exactNamesLiteral {
		if !IsProtectedHeader(hdr) {
			t.Errorf("exact name IsProtectedHeader(%q) = false, want true", hdr)
		}
		if !IsProtectedHeader(strings.ToUpper(hdr)) {
			t.Errorf("uppercased exact name IsProtectedHeader(%q) = false, want true", strings.ToUpper(hdr))
		}
	}

	substringExamples := []string{
		"x-user-passwd",
		"x-custom-apikey",
		"x-custom-api-key",
		"x-custom-secret",
		"x-custom-password",
		"x-custom-credential",
		"x-custom-auth-token",
		"x-custom-access-token",
		"x-custom-private-key",
		"x-custom-private",
		"x-custom-session-token",
		"x-custom-cookie",
		"x-custom-token",
		"x-custom-auth",
		"x-custom-signature",
		"x-shopify-hmac-sha256",
		"x-custom-session",
		"x-custom-jwt",
		"x-custom-bearer",
	}
	if len(substringExamples) != 19 {
		t.Fatalf("literal substringExamples table len = %d, want 19", len(substringExamples))
	}
	for _, hdr := range substringExamples {
		if !IsProtectedHeader(hdr) {
			t.Errorf("substring example IsProtectedHeader(%q) = false, want true", hdr)
		}
	}

	negativeControls := []string{
		"x-request-id",
		"x-trace-id",
		"x-pod-name",
		"x-route-chain",
		"x-sampled",
	}
	for _, hdr := range negativeControls {
		if IsProtectedHeader(hdr) {
			t.Errorf("negative control IsProtectedHeader(%q) = true, want false", hdr)
		}
	}

	// Verify ProtectedHeaderSpecs() returns exact sorted canonical specs
	// (4, 53, 19) and defensive copies whose mutation has zero effect.
	wantPrefixes := []string{":", "grpc-", "keploy", "x-amz-"}
	wantSubstrings := []string{
		"access-token",
		"api-key",
		"apikey",
		"auth",
		"auth-token",
		"bearer",
		"cookie",
		"credential",
		"hmac",
		"jwt",
		"passwd",
		"password",
		"private",
		"private-key",
		"secret",
		"session",
		"session-token",
		"signature",
		"token",
	}

	gotPrefixes, gotExact, gotSubstrings := ProtectedHeaderSpecs()
	if len(gotPrefixes) != 4 || len(gotExact) != 53 || len(gotSubstrings) != 19 {
		t.Fatalf("ProtectedHeaderSpecs() lengths = (%d, %d, %d), want (4, 53, 19)", len(gotPrefixes), len(gotExact), len(gotSubstrings))
	}
	if !slices.Equal(gotPrefixes, wantPrefixes) {
		t.Fatalf("ProtectedHeaderSpecs prefixes = %v, want %v", gotPrefixes, wantPrefixes)
	}
	if !slices.Equal(gotExact, exactNamesLiteral) {
		t.Fatalf("ProtectedHeaderSpecs exactNames = %v, want %v", gotExact, exactNamesLiteral)
	}
	if !slices.Equal(gotSubstrings, wantSubstrings) {
		t.Fatalf("ProtectedHeaderSpecs sensitiveSubstrings = %v, want %v", gotSubstrings, wantSubstrings)
	}

	// Mutating returned slices MUST NOT affect IsProtectedHeader or future calls.
	gotPrefixes[0] = "x-request-"
	gotExact[0] = "x-request-id"
	gotSubstrings[0] = "request"
	if IsProtectedHeader("x-request-id") {
		t.Fatal("mutating ProtectedHeaderSpecs() return slices affected IsProtectedHeader")
	}
	gotPrefixes2, gotExact2, gotSubstrings2 := ProtectedHeaderSpecs()
	if !slices.Equal(gotPrefixes2, wantPrefixes) || !slices.Equal(gotExact2, exactNamesLiteral) || !slices.Equal(gotSubstrings2, wantSubstrings) {
		t.Fatal("mutating ProtectedHeaderSpecs() return slices affected subsequent calls")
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
		"X-Shopify-Hmac-Sha256", "Idempotency-Key", "Www-Authenticate",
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
