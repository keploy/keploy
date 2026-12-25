package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestBuildInboundTestRequestKnownSet_PureFramingExcluded(t *testing.T) {
	req := &models.TestRequest{
		Test: "test-pure-framing-headers",
		Parts: []models.TestRequestPart{
			{Name: "header.Content-Length", Recorded: "47", Sent: "47"},
			{Name: "header.Cf-Ray", Recorded: "1", Sent: "1"},
			{Name: "header.Upgrade-Insecure-Requests", Recorded: "1", Sent: "1"},
			{Name: "header.Sec-Fetch-Mode", Recorded: "cors", Sent: "cors"},
			{Name: "header.Sec-Fetch-Site", Recorded: "same-origin", Sent: "same-origin"},
			{Name: "header.Sec-Ch-Ua", Recorded: `"Chromium";v="120"`, Sent: `"Chromium";v="120"`},
			{Name: "header.Sec-Ch-Ua-Platform", Recorded: `"Linux"`, Sent: `"Linux"`},
			{Name: "header.Connection", Recorded: "keep-alive", Sent: "keep-alive"},
			{Name: "header.Keep-Alive", Recorded: "timeout=5", Sent: "timeout=5"},
			{Name: "header.Transfer-Encoding", Recorded: "chunked", Sent: "chunked"},
			{Name: "header.TE", Recorded: "trailers", Sent: "trailers"},
			{Name: "header.Trailer", Recorded: "Expires", Sent: "Expires"},
			{Name: "header.Accept-Encoding", Recorded: "gzip, br", Sent: "gzip, br"},
			{Name: "header.Upgrade", Recorded: "h2c", Sent: "h2c"},
			{Name: "header.DNT", Recorded: "1", Sent: "1"},
			{Name: "header.Priority", Recorded: "u=0, i", Sent: "u=0, i"},
			{Name: "header.Pragma", Recorded: "no-cache", Sent: "no-cache"},
			{Name: "header.Cache-Control", Recorded: "max-age=0", Sent: "max-age=0"},
			{Name: "header.Expect", Recorded: "100-continue", Sent: "100-continue"},
		},
	}

	ks := buildInboundTestRequestKnownSet(req)
	for _, excluded := range []string{
		"47",
		"1",
		"cors",
		"same-origin",
		"keep-alive",
		"chunked",
		"trailers",
		"gzip",
		"h2c",
		"no-cache",
		"100-continue",
	} {
		if ks.FromOutside(excluded) {
			t.Errorf("pure framing header value %q must NOT be in KnownSet", excluded)
		}
	}
}

func TestBuildInboundTestRequestKnownSet_ExpressAuditXForwardedForEndToEnd(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	m := &models.Mock{
		Name: "m-audit-insert",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://audit.local/events", Body: `{"client_ip":"203.0.113.5"}`},
			HTTPResp: &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
		},
	}
	if err := dm.Add(m); err != nil {
		t.Fatalf("dm.Add: %v", err)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeAll(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	p := &Proxy{logger: zap.NewNop()}
	p.setMockManager(mm)
	mm.ServeExactTest("test-express-audit-xff", []*models.Mock{m})
	p.SetInboundTestRequest(&models.TestRequest{
		Test: "test-express-audit-xff",
		Parts: []models.TestRequestPart{
			{Name: "header.Content-Length", Recorded: "47", Sent: "47"},
			{Name: "header.Cf-Ray", Recorded: "1", Sent: "1"},
			{Name: "header.Upgrade-Insecure-Requests", Recorded: "1", Sent: "1"},
			{Name: "header.Sec-Fetch-Mode", Recorded: "cors", Sent: "cors"},
			{Name: "header.X-Forwarded-For", Recorded: "203.0.113.5", Sent: "203.0.113.5"},
		},
	})

	opts := integrations.DynamicValOptions(mm, recAt)
	if opts.IndexIncomplete {
		t.Fatal("expected complete origin index")
	}
	if opts.IsKnownValue("47") {
		t.Fatal("Content-Length value 47 must NOT be known")
	}
	if opts.IsKnownValue("1") {
		t.Fatal("Cf-Ray / Upgrade-Insecure-Requests value 1 must NOT be known")
	}
	if opts.IsKnownValue("cors") {
		t.Fatal("Sec-Fetch-Mode value cors must NOT be known")
	}
	if !opts.IsKnownValue("203.0.113.5") {
		t.Fatal("X-Forwarded-For value 203.0.113.5 MUST stay in KnownSet")
	}

	// Express trust-proxy bug counter-row: recorded 203.0.113.5 from
	// X-Forwarded-For vs live 127.0.0.1 must stay refused as VerdictDifferent.
	v, _, msg := dynamicval.MatchFieldValueVerdict("client_ip", "203.0.113.5", "127.0.0.1", opts)
	if v != dynamicval.VerdictDifferent {
		t.Fatalf("MatchFieldValueVerdict(client_ip, 203.0.113.5, 127.0.0.1) = (%v, %q), want VerdictDifferent", v, msg)
	}
}

func TestBuildInboundTestRequestKnownSet_BusinessAuthHeadersAndPairsKept(t *testing.T) {
	req := &models.TestRequest{
		Test: "test-kept-headers",
		Parts: []models.TestRequestPart{
			{Name: "header.X-Forwarded-For", Recorded: "198.51.100.10", Sent: "198.51.100.10"},
			{Name: "header.X-Real-Ip", Recorded: "198.51.100.11", Sent: "198.51.100.11"},
			{Name: "header.Cf-Connecting-Ip", Recorded: "198.51.100.12", Sent: "198.51.100.12"},
			{Name: "header.Cf-Ipcountry", Recorded: "DE", Sent: "DE"},
			{Name: "header.Accept-Language", Recorded: "en-US", Sent: "en-US"},
			{Name: "header.Host", Recorded: "api.example.test", Sent: "api.example.test"},
			{Name: "header.X-Forwarded-Host", Recorded: "edge.example.test", Sent: "edge.example.test"},
			{Name: "header.Origin", Recorded: "https://app.example.test", Sent: "https://app.example.test"},
			{Name: "header.Referer", Recorded: "https://app.example.test/checkout", Sent: "https://app.example.test/checkout"},
			{Name: "header.User-Agent", Recorded: "AcmeClient/4.2", Sent: "AcmeClient/4.2"},
			{Name: "header.Authorization", Recorded: "Bearer tok_rec_abcdef1234567890", Sent: "Bearer tok_sent_fedcba0987654321"},
			{Name: "header.Cookie", Recorded: "sid=sess_rec_112233445566", Sent: "sid=sess_sent_665544332211"},
			{Name: "header.X-Api-Key", Recorded: "key_live_9876543210abcdef", Sent: "key_live_9876543210abcdef"},
			{Name: "header.X-Request-Id", Recorded: "req_rec_1111222233334444", Sent: "req_sent_5555666677778888"},
			{Name: "header.X-Correlation-Id", Recorded: "corr_9988776655443322", Sent: "corr_9988776655443322"},
			{Name: "header.X-Trace-Id", Recorded: "trace_abcdef0123456789", Sent: "trace_abcdef0123456789"},
			{Name: "header.Traceparent", Recorded: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", Sent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
			{Name: "header.X-Tenant-Id", Recorded: "tenant-acme-01", Sent: "tenant-beta-02"},
			{Name: "header.X-User-Id", Recorded: "usr_42424242", Sent: "usr_42424242"},
			{Name: "header.X-Custom-Region", Recorded: "eu-central-1", Sent: "eu-central-1"},
		},
	}

	ks := buildInboundTestRequestKnownSet(req)
	for _, kept := range []string{
		"198.51.100.10",
		"198.51.100.11",
		"198.51.100.12",
		"DE",
		"en-US",
		"api.example.test",
		"edge.example.test",
		"https://app.example.test",
		"https://app.example.test/checkout",
		"AcmeClient/4.2",
		"tok_rec_abcdef1234567890",
		"tok_sent_fedcba0987654321",
		"sess_rec_112233445566",
		"sess_sent_665544332211",
		"key_live_9876543210abcdef",
		"req_rec_1111222233334444",
		"req_sent_5555666677778888",
		"corr_9988776655443322",
		"trace_abcdef0123456789",
		"tenant-acme-01",
		"tenant-beta-02",
		"usr_42424242",
		"eu-central-1",
	} {
		if !ks.FromOutside(kept) {
			t.Errorf("kept header value %q MUST stay in KnownSet", kept)
		}
	}

	if !ks.HasInboundFieldPair("X-Request-Id", "req_rec_1111222233334444", "req_sent_5555666677778888") {
		t.Error("expected templated X-Request-Id recorded-to-sent pair in KnownSet")
	}
	if !ks.HasInboundFieldPair("X-Tenant-Id", "tenant-acme-01", "tenant-beta-02") {
		t.Error("expected templated X-Tenant-Id recorded-to-sent pair in KnownSet")
	}
	if !ks.HasInboundPair("tok_rec_abcdef1234567890", "tok_sent_fedcba0987654321") {
		t.Error("expected templated Authorization bearer token pair in KnownSet")
	}
}

func TestInboundHeaderFilter_TakeIncomingAndSetInboundTestRequestAgree(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	newProxyWithMM := func(t *testing.T, testName string) (*Proxy, *MockManager) {
		t.Helper()
		dm, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = dm.Close() })

		m := &models.Mock{
			Name: "m-ingress-check",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://audit.local/events", Body: `{"client_ip":"203.0.113.5"}`},
				HTTPResp: &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
			},
		}
		if err := dm.Add(m); err != nil {
			t.Fatalf("dm.Add: %v", err)
		}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return dm.RangeAll(visit)
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

		p := &Proxy{logger: zap.NewNop(), learnTracker: learn.NewTracker()}
		p.setMockManager(mm)
		mm.ServeExactTest(testName, []*models.Mock{m})
		return p, mm
	}

	// Path A: SetInboundTestRequest -> buildInboundTestRequestKnownSet
	pA, mmA := newProxyWithMM(t, "test-hdr-agree-a")
	pA.SetInboundTestRequest(&models.TestRequest{
		Test: "test-hdr-agree-a",
		Parts: []models.TestRequestPart{
			{Name: "header.Content-Length", Recorded: "47", Sent: "47"},
			{Name: "header.Cf-Ray", Recorded: "9a8b7c6d5e4f-SJC", Sent: "9a8b7c6d5e4f-SJC"},
			{Name: "header.Upgrade-Insecure-Requests", Recorded: "1", Sent: "1"},
			{Name: "header.Sec-Fetch-Mode", Recorded: "cors", Sent: "cors"},
			{Name: "header.Sec-Fetch-Site", Recorded: "same-origin", Sent: "same-origin"},
			{Name: "header.Cache-Control", Recorded: "no-cache", Sent: "no-cache"},
			{Name: "header.X-Forwarded-For", Recorded: "203.0.113.5", Sent: "203.0.113.5"},
			{Name: "header.Authorization", Recorded: "Bearer tok_ingress_abc123456", Sent: "Bearer tok_ingress_abc123456"},
			{Name: "header.X-Tenant-Id", Recorded: "tenant-acme-01", Sent: "tenant-acme-01"},
		},
	})
	optsA := integrations.DynamicValOptions(mmA, recAt)

	// Path B: TakeIncoming -> mergeInboundHTTPRequest
	pB, mmB := newProxyWithMM(t, "test-hdr-agree-b")
	pB.TakeIncoming(&models.HTTPReq{
		Method: "POST",
		URL:    "http://app.local/events",
		Header: map[string]string{
			"Content-Length":            "47",
			"Cf-Ray":                    "9a8b7c6d5e4f-SJC",
			"Upgrade-Insecure-Requests": "1",
			"Sec-Fetch-Mode":            "cors",
			"Sec-Fetch-Site":            "same-origin",
			"Cache-Control":             "no-cache",
			"X-Forwarded-For":           "203.0.113.5",
			"Authorization":             "Bearer tok_ingress_abc123456",
			"X-Tenant-Id":               "tenant-acme-01",
		},
	}, "", nil, now)
	optsB := integrations.DynamicValOptions(mmB, recAt)

	for _, excluded := range []string{"47", "1", "cors", "same-origin", "no-cache", "9a8b7c6d5e4f-SJC"} {
		if optsA.IsKnownValue(excluded) {
			t.Errorf("SetInboundTestRequest: framing value %q must NOT be known", excluded)
		}
		if optsB.IsKnownValue(excluded) {
			t.Errorf("TakeIncoming/mergeInboundHTTPRequest: framing value %q must NOT be known", excluded)
		}
		if optsA.IsKnownValue(excluded) != optsB.IsKnownValue(excluded) {
			t.Errorf("paths disagree on excluded value %q: SetInbound=%v TakeIncoming=%v",
				excluded, optsA.IsKnownValue(excluded), optsB.IsKnownValue(excluded))
		}
	}

	for _, pair := range []struct{ field, val string }{
		{"Content-Length", "47"},
		{"Cf-Ray", "9a8b7c6d5e4f-SJC"},
		{"Upgrade-Insecure-Requests", "1"},
		{"Sec-Fetch-Mode", "cors"},
		{"Sec-Fetch-Site", "same-origin"},
		{"Cache-Control", "no-cache"},
	} {
		if optsA.IsInboundFieldValue != nil && optsA.IsInboundFieldValue(pair.field, pair.val) {
			t.Errorf("SetInboundTestRequest: framing field (%q, %q) must NOT be known", pair.field, pair.val)
		}
		if optsB.IsInboundFieldValue != nil && optsB.IsInboundFieldValue(pair.field, pair.val) {
			t.Errorf("TakeIncoming/mergeInboundHTTPRequest: framing field (%q, %q) must NOT be known", pair.field, pair.val)
		}
	}

	for _, kept := range []string{"203.0.113.5", "tok_ingress_abc123456", "tenant-acme-01"} {
		if !optsA.IsKnownValue(kept) {
			t.Errorf("SetInboundTestRequest: kept value %q MUST be known", kept)
		}
		if !optsB.IsKnownValue(kept) {
			t.Errorf("TakeIncoming/mergeInboundHTTPRequest: kept value %q MUST be known", kept)
		}
		if optsA.IsKnownValue(kept) != optsB.IsKnownValue(kept) {
			t.Errorf("paths disagree on kept value %q: SetInbound=%v TakeIncoming=%v",
				kept, optsA.IsKnownValue(kept), optsB.IsKnownValue(kept))
		}
	}
}
