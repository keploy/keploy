package proxy

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestInboundHeaderDays_BuildInboundTestRequestKnownSet(t *testing.T) {
	cookieCases := []struct {
		name      string
		value     string
		wantField string
		wantVal   string
	}{
		{
			name:      "cloudflare_clearance",
			value:     "cf_clearance=abc-1798189200-1.2.1.1",
			wantField: "cf_clearance",
			wantVal:   "abc-1798189200-1.2.1.1",
		},
		{
			name:      "wordpress_logged_in_percent_encoded",
			value:     "wordpress_logged_in=alice%7C1798189200%7Ctok",
			wantField: "wordpress_logged_in",
			wantVal:   "alice|1798189200|tok",
		},
		{
			name:      "ga_and_session_ts",
			value:     "_ga=GA1.1.123456.1798189200; _session_ts=1798189200",
			wantField: "_session_ts",
			wantVal:   "1798189200",
		},
		{
			name:      "express_cookie_session_base64_json",
			value:     "session=eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0",
			wantField: "session",
			wantVal:   "eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0",
		},
	}

	for _, tc := range cookieCases {
		t.Run("cookie_"+tc.name, func(t *testing.T) {
			req := &models.TestRequest{
				Test: "test-hdr-cookie",
				Parts: []models.TestRequestPart{
					{Name: "header.Cookie", Recorded: tc.value, Sent: tc.value},
				},
			}
			ks := buildInboundTestRequestKnownSet(req)
			if ks.HasInboundDay(2026, 12, 25) {
				t.Fatalf("header.Cookie %q must not populate inbound day 2026-12-25", tc.value)
			}
			if !ks.FromOutside(tc.value) {
				t.Fatalf("FromOutside(%q) = false, want true", tc.value)
			}
			if !ks.HasInboundFieldValue("Cookie", tc.value) {
				t.Fatalf("HasInboundFieldValue(Cookie, %q) = false, want true", tc.value)
			}
			if !ks.HasAnyInboundFieldValue(tc.value) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = false, want true", tc.value)
			}
			if !ks.HasInboundFieldValue(tc.wantField, tc.wantVal) {
				t.Fatalf("HasInboundFieldValue(%q, %q) = false, want true", tc.wantField, tc.wantVal)
			}
		})
	}

	authCases := []struct {
		name      string
		value     string
		wantField string
		wantVal   string
	}{
		{
			name:      "http_signature_created_expires",
			value:     `Signature keyId="k1",algorithm="hs2019",created=1798189200,expires=1798275600`,
			wantField: "keyId",
			wantVal:   "k1",
		},
		{
			name:      "hawk_ts",
			value:     `Hawk id="1", ts="1798189200", nonce="abc12345", mac="mac987654"`,
			wantField: "nonce",
			wantVal:   "abc12345",
		},
	}

	for _, tc := range authCases {
		t.Run("authorization_"+tc.name, func(t *testing.T) {
			req := &models.TestRequest{
				Test: "test-hdr-auth",
				Parts: []models.TestRequestPart{
					{Name: "header.Authorization", Recorded: tc.value, Sent: tc.value},
				},
			}
			ks := buildInboundTestRequestKnownSet(req)
			if ks.HasInboundDay(2026, 12, 25) || ks.HasInboundDay(2026, 12, 26) {
				t.Fatalf("header.Authorization %q must not populate inbound day 2026-12-25 or 2026-12-26", tc.value)
			}
			if !ks.FromOutside(tc.value) {
				t.Fatalf("FromOutside(%q) = false, want true", tc.value)
			}
			if !ks.HasInboundFieldValue("Authorization", tc.value) {
				t.Fatalf("HasInboundFieldValue(Authorization, %q) = false, want true", tc.value)
			}
			if !ks.HasAnyInboundFieldValue(tc.value) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = false, want true", tc.value)
			}
			if !ks.HasInboundFieldValue(tc.wantField, tc.wantVal) {
				t.Fatalf("HasInboundFieldValue(%q, %q) = false, want true", tc.wantField, tc.wantVal)
			}
		})
	}

	t.Run("query_and_body_epochs_still_populate_inbound_day", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			parts []models.TestRequestPart
		}{
			{
				name: "query_at",
				parts: []models.TestRequestPart{
					{Name: "header.Cookie", Recorded: "_ga=GA1.1.123456.1798275600", Sent: "_ga=GA1.1.123456.1798275600"},
					{Name: "query.at", Recorded: "1798228800", Sent: "1798228800"},
				},
			},
			{
				name: "json_body_at",
				parts: []models.TestRequestPart{
					{Name: "header.Authorization", Recorded: `Hawk id="1", ts="1798275600"`, Sent: `Hawk id="1", ts="1798275600"`},
					{Name: "body", Recorded: `{"at":1798228800}`, Sent: `{"at":1798228800}`},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ks := buildInboundTestRequestKnownSet(&models.TestRequest{Test: "test-body-query", Parts: tc.parts})
				if !ks.HasInboundDay(2026, 12, 25) {
					t.Fatalf("%s: expected query/body epoch 1798228800 to populate 2026-12-25", tc.name)
				}
				if ks.HasInboundDay(2026, 12, 26) {
					t.Fatalf("%s: auth/cookie header epoch 1798275600 must not populate 2026-12-26", tc.name)
				}
			})
		}
	})
}

func TestInboundHeaderDays_MergeInboundHTTPRequest(t *testing.T) {
	cases := []struct {
		name      string
		hdrName   string
		value     string
		wantField string
		wantVal   string
	}{
		{
			name:      "cookie_cf_clearance",
			hdrName:   "Cookie",
			value:     "cf_clearance=abc-1798189200-1.2.1.1",
			wantField: "cf_clearance",
			wantVal:   "abc-1798189200-1.2.1.1",
		},
		{
			name:      "cookie_wordpress",
			hdrName:   "Cookie",
			value:     "wordpress_logged_in=alice%7C1798189200%7Ctok",
			wantField: "wordpress_logged_in",
			wantVal:   "alice|1798189200|tok",
		},
		{
			name:      "cookie_ga_session_ts",
			hdrName:   "Cookie",
			value:     "_ga=GA1.1.123456.1798189200; _session_ts=1798189200",
			wantField: "_session_ts",
			wantVal:   "1798189200",
		},
		{
			name:      "cookie_express_base64_json",
			hdrName:   "Cookie",
			value:     "session=eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0",
			wantField: "session",
			wantVal:   "eyJ1c2VyIjoiYSIsImlhdCI6MTc5ODE4OTIwMH0",
		},
		{
			name:      "auth_http_signature",
			hdrName:   "Authorization",
			value:     `Signature keyId="k1",algorithm="hs2019",created=1798189200,expires=1798275600`,
			wantField: "keyId",
			wantVal:   "k1",
		},
		{
			name:      "auth_hawk",
			hdrName:   "Authorization",
			value:     `Hawk id="1", ts="1798189200", nonce="abc12345", mac="mac987654"`,
			wantField: "nonce",
			wantVal:   "abc12345",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p := &Proxy{logger: zap.NewNop()}
			p.setMockManager(mm)

			p.mergeInboundHTTPRequest(&models.HTTPReq{
				Method: "GET",
				URL:    "/orders",
				Header: map[string]string{
					tc.hdrName: tc.value,
				},
			}, "")

			inb, unread := integrations.InboundOriginOf(mm)
			if unread || inb == nil {
				t.Fatalf("InboundOriginOf = (%v, %v), want non-nil and unread=false", inb, unread)
			}
			if inb.HasInboundDay(2026, 12, 25) || inb.HasInboundDay(2026, 12, 26) {
				t.Fatalf("mergeInboundHTTPRequest %s=%q must not populate inbound day 2026-12-25 or 2026-12-26", tc.hdrName, tc.value)
			}
			if !inb.FromOutside(tc.value) {
				t.Fatalf("FromOutside(%q) = false, want true", tc.value)
			}
			if !inb.HasInboundFieldValue(tc.hdrName, tc.value) {
				t.Fatalf("HasInboundFieldValue(%q, %q) = false, want true", tc.hdrName, tc.value)
			}
			if !inb.HasAnyInboundFieldValue(tc.value) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = false, want true", tc.value)
			}
			if !inb.HasInboundFieldValue(tc.wantField, tc.wantVal) {
				t.Fatalf("HasInboundFieldValue(%q, %q) = false, want true", tc.wantField, tc.wantVal)
			}
		})
	}

	t.Run("query_and_body_epochs_preserved_alongside_headers", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			req  *models.HTTPReq
		}{
			{
				name: "url_params_at",
				req: &models.HTTPReq{
					Method:    "GET",
					URL:       "/orders?at=1798228800",
					URLParams: map[string]string{"at": "1798228800"},
					Header:    map[string]string{"Cookie": "_ga=GA1.1.123456.1798275600"},
				},
			},
			{
				name: "json_body_at",
				req: &models.HTTPReq{
					Method: "POST",
					URL:    "/orders",
					Header: map[string]string{"Authorization": `Hawk id="1", ts="1798275600"`},
					Body:   `{"at":1798228800}`,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p := &Proxy{logger: zap.NewNop()}
				p.setMockManager(mm)

				p.mergeInboundHTTPRequest(tc.req, "")
				inb, unread := integrations.InboundOriginOf(mm)
				if unread || inb == nil {
					t.Fatalf("InboundOriginOf = (%v, %v), want non-nil and unread=false", inb, unread)
				}
				if !inb.HasInboundDay(2026, 12, 25) {
					t.Fatalf("%s: expected query/body epoch 1798228800 to populate 2026-12-25", tc.name)
				}
				if inb.HasInboundDay(2026, 12, 26) {
					t.Fatalf("%s: auth/cookie header epoch 1798275600 must not populate 2026-12-26", tc.name)
				}
			})
		}
	})
}

func TestInboundHeaderDays_AuthSigTracingClockAndShortHeader(t *testing.T) {
	headers := []struct {
		name    string
		hdrName string
		value   string
	}{
		{"cookie_optanon_iso", "Cookie", "OptanonAlertBoxClosed=2026-12-25T10:00:00.000Z"},
		{"auth_aws_sigv4", "Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/s3/aws4_request"},
		{"x_amz_date", "X-Amz-Date", "20261225T090000Z"},
		{"x_slack_ts", "X-Slack-Request-Timestamp", "1798189200"},
		{"stripe_sig", "Stripe-Signature", "t=1798189200,v1=abc123456"},
		{"tracestate_nr", "tracestate", "33@nr=0-0-1-1-abc-def-1-1-1798189200123"},
		{"x_request_start", "X-Request-Start", "t=1798189200"},
		{"custom_epoch_hdr", "X-Custom-Epoch", "1798228800"},
	}

	for _, tc := range headers {
		t.Run("test_request_"+tc.name, func(t *testing.T) {
			ks := buildInboundTestRequestKnownSet(&models.TestRequest{
				Test: "test-hdr-no-day",
				Parts: []models.TestRequestPart{
					{Name: "header." + tc.hdrName, Recorded: tc.value, Sent: tc.value},
				},
			})
			if ks.HasInboundDay(2026, 12, 25) || ks.HasInboundDay(2026, 12, 26) {
				t.Fatalf("header.%s=%q must not populate inbound day 2026-12-25 or 2026-12-26", tc.hdrName, tc.value)
			}
			if !ks.HasInboundFieldValue(tc.hdrName, tc.value) {
				t.Fatalf("HasInboundFieldValue(%q, %q) = false, want true", tc.hdrName, tc.value)
			}
		})

		t.Run("merge_http_"+tc.name, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			p := &Proxy{logger: zap.NewNop()}
			p.setMockManager(mm)
			p.mergeInboundHTTPRequest(&models.HTTPReq{
				Method: "GET",
				URL:    "/orders",
				Header: map[string]string{tc.hdrName: tc.value, "DNT": "1"},
			}, "")
			inb, unread := integrations.InboundOriginOf(mm)
			if unread || inb == nil {
				t.Fatalf("InboundOriginOf = (%v, %v), want non-nil and unread=false", inb, unread)
			}
			if inb.HasInboundDay(2026, 12, 25) || inb.HasInboundDay(2026, 12, 26) {
				t.Fatalf("mergeInboundHTTPRequest %s=%q must not populate inbound day 2026-12-25 or 2026-12-26", tc.hdrName, tc.value)
			}
			if inb.FromOutside("1") {
				t.Fatal("mergeInboundHTTPRequest DNT=1 must not pollute global FromOutside")
			}
			if !inb.HasInboundFieldValue("DNT", "1") || !inb.HasAnyInboundFieldValue("1") {
				t.Fatal("mergeInboundHTTPRequest DNT=1 must preserve field and any-value indexing")
			}
		})
	}
}
