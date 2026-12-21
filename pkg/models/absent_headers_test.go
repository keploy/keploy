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
	// Literal table pinning ALL 4 prefixes, ALL 53 exact names, and ALL 19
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

func TestAbsentHeaderNamePolicyFailClosedAndRegistration(t *testing.T) {
	RegisterAbsentHeaderNamePolicy(nil)
	t.Cleanup(func() { RegisterAbsentHeaderNamePolicy(nil) })

	// Unregistered policy refuses every header name fail-closed.
	for _, hdr := range []string{"", "   ", ":authority", ":path", "X-Vendor-Span", "X-Apm-Span", "X-Access-Key", "Authorization", "Content-Type"} {
		if AllowsAbsentHeaderName(hdr, nil) {
			t.Errorf("AllowsAbsentHeaderName(%q, nil) with nil policy = true, want false", hdr)
		}
		if AllowsAbsentHeaderName(hdr, []string{"confirmed"}) {
			t.Errorf("AllowsAbsentHeaderName(%q, confirmed) with nil policy = true, want false", hdr)
		}
	}

	// Registered policy receives normalized lowercased name and raw entry values,
	// while empty names and HTTP/2 pseudo-headers remain refused fail-closed.
	var gotName string
	var gotVals []string
	RegisterAbsentHeaderNamePolicy(func(name string, vals []string) bool {
		gotName = name
		gotVals = slices.Clone(vals)
		return name != "x-access-key"
	})
	for _, alwaysDenied := range []string{"", "   ", ":authority", ":path", " :method "} {
		if AllowsAbsentHeaderName(alwaysDenied, []string{"any"}) {
			t.Errorf("AllowsAbsentHeaderName(%q) must always be false even with permissive policy", alwaysDenied)
		}
	}
	if !AllowsAbsentHeaderName("  X-Vendor-Span  ", []string{"v1"}) {
		t.Fatal("AllowsAbsentHeaderName(X-Vendor-Span) = false, want true under registered policy")
	}
	if gotName != "x-vendor-span" || !slices.Equal(gotVals, []string{"v1"}) {
		t.Fatalf("policy received (%q, %v), want (x-vendor-span, [v1])", gotName, gotVals)
	}
	if AllowsAbsentHeaderName("X-Access-Key", nil) {
		t.Fatal("AllowsAbsentHeaderName(X-Access-Key) = true, want false when policy denies it")
	}

	// Clearing the policy restores fail-closed refuse-all.
	RegisterAbsentHeaderNamePolicy(nil)
	if AllowsAbsentHeaderName("X-Vendor-Span", nil) {
		t.Fatal("AllowsAbsentHeaderName after nil reset = true, want false")
	}
}

func TestIsProtectedHeaderProtectsGRPCTraceBinAndLeavesShippedKeyHeaders(t *testing.T) {
	for _, protected := range []string{"grpc-trace-bin", "Grpc-Trace-Bin", "grpc-status", "grpc-message", "grpc-encoding", "grpc-timeout", "grpc-accept-encoding"} {
		if !IsProtectedHeader(protected) {
			t.Errorf("IsProtectedHeader(%q) = false, want true", protected)
		}
	}
	for _, shipped := range []string{"X-Config-Env-Status-Key", "X-Partition-Key", "X-Cache-Key", "Surrogate-Key"} {
		if IsProtectedHeader(shipped) {
			t.Errorf("IsProtectedHeader(%q) = true, want false (shipped Rules 1-3 / response header)", shipped)
		}
	}
	if err := (MockFilterParams{OpenTestID: "t-1", ExcusedAbsentHeaderNames: []string{"grpc-trace-bin"}}).ValidateAbsentAgentHeaders(); err == nil {
		t.Fatal("ValidateAbsentAgentHeaders must refuse grpc-trace-bin")
	}
}

func TestMockFilterParamsValidateExcusedAbsentHeaderNames(t *testing.T) {
	// With no policy registered, even ordinary names fail validation fail-closed.
	RegisterAbsentHeaderNamePolicy(nil)
	t.Cleanup(func() { RegisterAbsentHeaderNamePolicy(nil) })
	if err := (MockFilterParams{ExcusedAbsentHeaderNames: []string{"X-Vendor-Span"}}).ValidateAbsentAgentHeaders(); err == nil {
		t.Fatal("ValidateAbsentAgentHeaders must refuse ExcusedAbsentHeaderNames when no policy is registered")
	}

	RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return !IsProtectedHeader(name) && name != "x-access-key"
	})

	// Valid per-test list.
	valid := MockFilterParams{
		ExcusedAbsentHeaderNames: []string{"X-Vendor-Span", "x-vendor-trace"},
	}
	if !valid.HasAbsentAgentHeaders() {
		t.Fatal("HasAbsentAgentHeaders() = false when ExcusedAbsentHeaderNames is non-empty")
	}
	if err := valid.ValidateAbsentAgentHeaders(); err != nil {
		t.Fatalf("valid ExcusedAbsentHeaderNames failed validation: %v", err)
	}

	// Disallowed names (including X-Access-Key and protected names) refused.
	for _, key := range []string{
		"Authorization", "Cookie", "X-Api-Key", "X-Access-Key", "X-Session-Token",
		"Content-Type", "grpc-status", "grpc-trace-bin", ":authority", "keploy-test-id",
	} {
		if err := (MockFilterParams{ExcusedAbsentHeaderNames: []string{key}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected disallowed excused name %q to fail validation", key)
		}
	}

	// Malformed names refused.
	for _, bad := range []string{"", "   ", "bad name", "x-a:b", "x-a\r\n", strings.Repeat("a", MaxAbsentHeaderNameBytes+1)} {
		if err := (MockFilterParams{ExcusedAbsentHeaderNames: []string{bad}}).ValidateAbsentAgentHeaders(); err == nil {
			t.Errorf("expected malformed excused name %q to fail validation", bad)
		}
	}

	// Own 128-name cap (independent of Rule 1 count).
	atCap := make([]string, MaxAbsentAgentHeaderCount)
	for i := range atCap {
		atCap[i] = fmt.Sprintf("x-exc-%d", i)
	}
	combined := MockFilterParams{
		AbsentMintedAgentKeys:    []string{"x-minted-1", "x-minted-2"},
		ExcusedAbsentHeaderNames: atCap,
	}
	if err := combined.ValidateAbsentAgentHeaders(); err != nil {
		t.Fatalf("ExcusedAbsentHeaderNames at its own 128 cap should pass even alongside Rule 1 keys: %v", err)
	}
	overCap := append(slices.Clone(atCap), "x-exc-overflow")
	if err := (MockFilterParams{ExcusedAbsentHeaderNames: overCap}).ValidateAbsentAgentHeaders(); err == nil {
		t.Fatal("expected >128 ExcusedAbsentHeaderNames to fail validation")
	}
}

func TestMockFilterParamsValidateShapeAndDropProtected(t *testing.T) {
	t.Cleanup(func() { RegisterAbsentHeaderNamePolicy(nil) })

	// With no policy registered, all ExcusedAbsentHeaderNames are dropped
	// fail-closed while shipped Rule 1 headers stay governed by IsProtectedHeader.
	RegisterAbsentHeaderNamePolicy(nil)
	unreg := MockFilterParams{
		AbsentPropagatedHeaders:  map[string]string{"Authorization": "Bearer secret", "X-Partition-Key": "p-7"},
		ExcusedAbsentHeaderNames: []string{"X-Apm-Span", "X-Access-Key"},
	}
	unregDropped := unreg.DropProtectedAbsentAgentHeaders()
	if !slices.Equal(unregDropped, []string{"authorization", "x-access-key", "x-apm-span"}) {
		t.Fatalf("unregistered DropProtectedAbsentAgentHeaders() = %v, want [authorization x-access-key x-apm-span]", unregDropped)
	}
	if len(unreg.ExcusedAbsentHeaderNames) != 0 {
		t.Fatalf("unregistered ExcusedAbsentHeaderNames = %v, want empty", unreg.ExcusedAbsentHeaderNames)
	}
	if unreg.AbsentPropagatedHeaders["X-Partition-Key"] != "p-7" {
		t.Fatalf("Rule 1 X-Partition-Key unexpectedly dropped: %v", unreg.AbsentPropagatedHeaders)
	}

	// With a registered policy, allowed ExcusedAbsentHeaderNames are kept and
	// policy-denied names (such as X-Access-Key) are dropped without mutating
	// caller-owned maps or slices.
	RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return name == "x-apm-span"
	})
	inProp := map[string]string{"Authorization": "Bearer secret", "X-Partition-Key": "p-7", "X-Tenant-Id": "t-1"}
	inHop := map[string]string{"Cookie": "sid=1", "X-Route-Chain": "edge-a"}
	inMinted := []string{"X-Api-Key", "X-Sampled"}
	inExcused := []string{"X-Access-Key", "X-Apm-Span", "X-Other-Denied"}

	p := MockFilterParams{
		AbsentPropagatedHeaders:  inProp,
		AbsentHopMintedHeaders:   inHop,
		AbsentMintedAgentKeys:    inMinted,
		ExcusedAbsentHeaderNames: inExcused,
	}
	if err := p.ValidateAbsentAgentHeaderShape(); err != nil {
		t.Fatalf("ValidateAbsentAgentHeaderShape() rejected valid-token headers: %v", err)
	}
	dropped := p.DropProtectedAbsentAgentHeaders()
	wantDropped := []string{"authorization", "cookie", "x-access-key", "x-api-key", "x-other-denied"}
	if !slices.Equal(dropped, wantDropped) {
		t.Fatalf("DropProtectedAbsentAgentHeaders() = %v, want %v", dropped, wantDropped)
	}
	if len(p.AbsentPropagatedHeaders) != 2 || p.AbsentPropagatedHeaders["X-Tenant-Id"] != "t-1" || p.AbsentPropagatedHeaders["X-Partition-Key"] != "p-7" {
		t.Fatalf("AbsentPropagatedHeaders after drop = %v", p.AbsentPropagatedHeaders)
	}
	if len(p.AbsentHopMintedHeaders) != 1 || p.AbsentHopMintedHeaders["X-Route-Chain"] != "edge-a" {
		t.Fatalf("AbsentHopMintedHeaders after drop = %v", p.AbsentHopMintedHeaders)
	}
	if !slices.Equal(p.AbsentMintedAgentKeys, []string{"X-Sampled"}) {
		t.Fatalf("AbsentMintedAgentKeys after drop = %v", p.AbsentMintedAgentKeys)
	}
	if !slices.Equal(p.ExcusedAbsentHeaderNames, []string{"X-Apm-Span"}) {
		t.Fatalf("ExcusedAbsentHeaderNames after drop = %v", p.ExcusedAbsentHeaderNames)
	}
	// Caller-owned maps and slices must remain untouched.
	if _, ok := inProp["Authorization"]; !ok {
		t.Fatal("DropProtectedAbsentAgentHeaders mutated caller AbsentPropagatedHeaders map")
	}
	if _, ok := inHop["Cookie"]; !ok {
		t.Fatal("DropProtectedAbsentAgentHeaders mutated caller AbsentHopMintedHeaders map")
	}
	if len(inMinted) != 2 || inMinted[0] != "X-Api-Key" {
		t.Fatal("DropProtectedAbsentAgentHeaders mutated caller AbsentMintedAgentKeys slice")
	}
	if len(inExcused) != 3 || inExcused[0] != "X-Access-Key" {
		t.Fatal("DropProtectedAbsentAgentHeaders mutated caller ExcusedAbsentHeaderNames slice")
	}

	// Malformed names (including HTTP/2 pseudo-header ':authority') still fail shape validation.
	for _, bad := range []string{":authority", "", "   ", "bad name", "x-a:b", "x-a\r\n", strings.Repeat("a", MaxAbsentHeaderNameBytes+1)} {
		if err := (MockFilterParams{ExcusedAbsentHeaderNames: []string{bad}}).ValidateAbsentAgentHeaderShape(); err == nil {
			t.Errorf("ValidateAbsentAgentHeaderShape() accepted malformed name %q", bad)
		}
	}
}

func TestPresenceDiscriminatorDenyListAndTolerateFlag(t *testing.T) {
	denied := []string{
		"",
		"   ",
		"prefer",
		"Prefer",
		"api-version",
		"api_version",
		"API-Version",
		"x-api-version",
		"X-Api-Version",
		"x-ms-continuation",
		"X-MS-Continuation",
		"x-tenant-id",
		"tenant_id",
		"X-Tenant-ID",
		"x-http-method-override",
		"X-HTTP-Method-Override",
		"foo-continuation",
		"x-custom-continuation",
		"continuation",
		"x-continuation-key",
		"x-tenant-foo",
		"x-tenant",
		"my-tenant-bar",
		"tenant-id",
		"tenantid",
		"tenant",
	}
	// With no policy registered, IsPass1AbsentHeaderDenied refuses every header
	// name fail-closed (even ordinary telemetry headers).
	RegisterAbsentHeaderNamePolicy(nil)
	t.Cleanup(func() { RegisterAbsentHeaderNamePolicy(nil) })
	for _, h := range []string{"x-apm-span", "X-Datadog-Origin", "x-vendor-trace", "x-custom-telemetry"} {
		if !IsPass1AbsentHeaderDenied(h) {
			t.Errorf("IsPass1AbsentHeaderDenied(%q) with nil policy = false, want true", h)
		}
	}

	// Register a selective policy; presence discriminators and policy-denied
	// headers (including X-Access-Key) must still be denied while policy-allowed
	// non-discriminator headers are tolerated.
	RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return !IsProtectedHeader(name) && name != "x-access-key"
	})

	for _, h := range denied {
		if !IsPresenceDiscriminatorHeader(h) {
			t.Errorf("IsPresenceDiscriminatorHeader(%q) = false, want true", h)
		}
		if !IsPass1AbsentHeaderDenied(h) {
			t.Errorf("IsPass1AbsentHeaderDenied(%q) = false, want true", h)
		}
	}

	disallowed := []string{
		"Authorization",
		"Cookie",
		"X-Api-Key",
		"X-Access-Key",
		"keploy-test-id",
		"x-amz-date",
		"grpc-status",
		"grpc-trace-bin",
		":authority",
		"X-Hmac-Sha256",
		"X-Shopify-Hmac-Sha256",
		"Hmac",
	}
	for _, h := range disallowed {
		if !IsPass1AbsentHeaderDenied(h) {
			t.Errorf("IsPass1AbsentHeaderDenied(%q) = false, want true for disallowed header", h)
		}
	}

	allowed := []string{
		"x-apm-span",
		"X-Datadog-Origin",
		"x-vendor-trace",
		"x-custom-telemetry",
	}
	for _, h := range allowed {
		if IsPresenceDiscriminatorHeader(h) {
			t.Errorf("IsPresenceDiscriminatorHeader(%q) = true, want false", h)
		}
		if IsPass1AbsentHeaderDenied(h) {
			t.Errorf("IsPass1AbsentHeaderDenied(%q) = true, want false", h)
		}
	}

	if (MockFilterParams{}).HasAbsentAgentHeaders() {
		t.Fatal("zero MockFilterParams must have HasAbsentAgentHeaders() == false")
	}
	if !(MockFilterParams{TolerateAbsentHeaderKeys: true}).HasAbsentAgentHeaders() {
		t.Fatal("MockFilterParams{TolerateAbsentHeaderKeys: true} must have HasAbsentAgentHeaders() == true")
	}
	if AnsweredAsAnother(AnswerHeaderAbsentTolerated) {
		t.Fatalf("AnsweredAsAnother(%q) = true, want false", AnswerHeaderAbsentTolerated)
	}
	if (UnmatchedCall{Protocol: "HTTP", Answer: AnswerHeaderAbsentTolerated}).CountsAgainstTest() {
		t.Fatalf("AnswerHeaderAbsentTolerated must not count against its test")
	}
}
